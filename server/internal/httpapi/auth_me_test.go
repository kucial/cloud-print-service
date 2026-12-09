package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kucial/cloud-print-service/server/internal/fleet"
	"github.com/kucial/cloud-print-service/server/internal/job"
	"github.com/kucial/cloud-print-service/server/internal/observ"
	"github.com/kucial/cloud-print-service/server/internal/store"
	"github.com/kucial/cloud-print-service/server/internal/token"
)

func TestAuthMe(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := observ.NewBus()
	mgr, err := fleet.NewManager(nil, log, b, fleet.ManagerOpts{PollInterval: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	met := observ.NewMetrics()
	svc := job.NewService(job.Config{QueueSize: 4, MaxAttempts: 1, MaxPayloadSize: 4096}, store.NewMemoryStore(), mgr, b, log, met)
	tok := token.NewService(token.NewMemoryStore(), time.Hour)
	auth := NewAuth(map[string]KeySpec{
		opsKey: {ClientID: "ops", Role: "admin"},
	}, tok, 0, 0, met)
	s := New(mgr, svc, b, auth, tok, log, met, 50, 4096)
	h := s.Handler()

	call := func(bearer string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/v1/auth/me", nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	// 1. Missing token -> 401
	if code, _ := call(""); code != http.StatusUnauthorized {
		t.Fatalf("missing token: status=%d, want 401", code)
	}

	// 2. Static bootstrap key -> never_expires=true, expires_at=nil
	code, out := call(opsKey)
	if code != http.StatusOK {
		t.Fatalf("bootstrap key: status=%d body=%v", code, out)
	}
	if out["client_id"] != "ops" || out["role"] != "admin" || out["kind"] != token.KindBootstrap || out["never_expires"] != true || out["expires_at"] != nil {
		t.Fatalf("unexpected bootstrap /auth/me: %v", out)
	}

	// 3. Expiring client token -> never_expires=false, expires_at set, expires_in_seconds > 0
	expTok, expSecret, err := tok.Issue(context.Background(), token.IssueRequest{
		ClientID: "erp",
		Role:     "client",
		TTL:      24 * time.Hour,
		Note:     "erp-prod",
	})
	if err != nil {
		t.Fatal(err)
	}
	code, out = call(expSecret)
	if code != http.StatusOK {
		t.Fatalf("expiring token: status=%d body=%v", code, out)
	}
	if out["client_id"] != "erp" || out["role"] != "client" || out["token_id"] != expTok.ID || out["never_expires"] != false || out["expires_at"] == nil {
		t.Fatalf("unexpected expiring /auth/me: %v", out)
	}
	rem, _ := out["expires_in_seconds"].(float64)
	if rem <= 0 || rem > float64((24*time.Hour).Seconds()) {
		t.Fatalf("unexpected expires_in_seconds=%v", rem)
	}

	// 4. Unlimited client token -> never_expires=true, expires_at=nil, no expires_in_seconds
	_, foreverSecret, err := tok.Issue(context.Background(), token.IssueRequest{
		ClientID: "wms",
		Role:     "client",
		NoExpiry: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	code, out = call(foreverSecret)
	if code != http.StatusOK {
		t.Fatalf("unlimited token: status=%d body=%v", code, out)
	}
	if out["client_id"] != "wms" || out["never_expires"] != true || out["expires_at"] != nil {
		t.Fatalf("unexpected unlimited /auth/me: %v", out)
	}
	if _, hasRem := out["expires_in_seconds"]; hasRem {
		t.Fatalf("unlimited token should omit expires_in_seconds, got %v", out["expires_in_seconds"])
	}
}

func TestAgentTokenRefreshAndAck(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := observ.NewBus()
	mgr, err := fleet.NewManager(nil, log, b, fleet.ManagerOpts{PollInterval: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	met := observ.NewMetrics()
	svc := job.NewService(job.Config{QueueSize: 4, MaxAttempts: 1, MaxPayloadSize: 4096}, store.NewMemoryStore(), mgr, b, log, met)
	tok := token.NewService(token.NewMemoryStore(), time.Hour)
	auth := NewAuth(map[string]KeySpec{
		opsKey: {ClientID: "ops", Role: "admin"},
	}, tok, 0, 0, met)
	s := New(mgr, svc, b, auth, tok, log, met, 50, 4096)
	s.SetAgents(fleet.NewAgentRegistry(mgr.Registry(), mgr, log))
	h := s.Handler()

	call := func(method, path, bearer, body string) (int, map[string]any) {
		t.Helper()
		var r io.Reader
		if body != "" {
			r = bytes.NewBufferString(body)
		}
		req := httptest.NewRequest(method, path, r)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	// Bootstrap agent token cannot call /agents/token/refresh.
	_, bootSecret, err := tok.Issue(context.Background(), token.IssueRequest{
		ClientID: "agent:pc1", Role: token.RoleClient, Kind: token.KindAgentBootstrap, AgentID: "pc1", TTL: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := call("POST", "/api/v1/agents/token/refresh", bootSecret, ""); code != http.StatusForbidden {
		t.Fatalf("bootstrap refresh: status=%d, want 403", code)
	}

	// Issue a durable agent token for pc1 and another for pc2.
	oldTok, oldSecret, err := tok.Issue(context.Background(), token.IssueRequest{
		ClientID: "agent:pc1", Role: token.RoleClient, Kind: token.KindAgent, AgentID: "pc1", TTL: 48 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, pc2Secret, err := tok.Issue(context.Background(), token.IssueRequest{
		ClientID: "agent:pc2", Role: token.RoleClient, Kind: token.KindAgent, AgentID: "pc2", TTL: 48 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Refresh mints a new token while keeping the old token active until acked.
	code, out := call("POST", "/api/v1/agents/token/refresh", oldSecret, "")
	if code != http.StatusOK {
		t.Fatalf("refresh: status=%d body=%v", code, out)
	}
	newSecret, _ := out["token"].(string)
	oldID, _ := out["old_token_id"].(string)
	if newSecret == "" || oldID != oldTok.ID || out["expires_at"] == nil {
		t.Fatalf("unexpected refresh response: %v", out)
	}
	if code, _ := call("GET", "/api/v1/auth/me", oldSecret, ""); code != http.StatusOK {
		t.Fatalf("old token should still work before ack, got %d", code)
	}

	// Another agent cannot ack pc1's old token.
	if code, _ := call("POST", "/api/v1/agents/token/ack", pc2Secret, `{"old_token_id":"`+oldID+`"}`); code != http.StatusForbidden {
		t.Fatalf("cross-agent ack: status=%d, want 403", code)
	}

	// Old token cannot retire itself.
	if code, _ := call("POST", "/api/v1/agents/token/ack", oldSecret, `{"old_token_id":"`+oldID+`"}`); code != http.StatusConflict {
		t.Fatalf("self-retire ack: status=%d, want 409", code)
	}

	// New token acks and retires the old token.
	if code, out := call("POST", "/api/v1/agents/token/ack", newSecret, `{"old_token_id":"`+oldID+`"}`); code != http.StatusOK {
		t.Fatalf("ack with new token: status=%d body=%v", code, out)
	}
	if code, _ := call("GET", "/api/v1/auth/me", oldSecret, ""); code != http.StatusUnauthorized {
		t.Fatalf("old token should be revoked after ack, got %d", code)
	}
	if code, me := call("GET", "/api/v1/auth/me", newSecret, ""); code != http.StatusOK || me["client_id"] != "agent:pc1" {
		t.Fatalf("new token should work after ack: status=%d body=%v", code, me)
	}
}
