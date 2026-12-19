package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/pkg/printer"
	"github.com/kucial/cloud-print-service/server/internal/fleet"
	"github.com/kucial/cloud-print-service/server/internal/job"
	"github.com/kucial/cloud-print-service/server/internal/observ"
	"github.com/kucial/cloud-print-service/server/internal/store"
	"github.com/kucial/cloud-print-service/server/internal/token"
)

func queueHarness(t *testing.T) (*Server, *job.Service, string) {
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	bus := observ.NewBus()
	met := observ.NewMetrics()
	mgr, err := fleet.NewManager(nil, log, bus, fleet.ManagerOpts{PollInterval: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	svc := job.NewService(job.Config{QueueTTL: time.Minute}, store.NewMemoryStore(), mgr, bus, log, met)
	t.Cleanup(svc.Stop)
	tokens := token.NewService(token.NewMemoryStore(), time.Hour)
	_, key, err := tokens.Issue(ctx, token.IssueRequest{ClientID: "agent:pc", AgentID: "pc", Kind: token.KindAgent, Role: token.RoleClient, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	auth := NewAuth(map[string]KeySpec{opsKey: {ClientID: "ops", Role: "admin"}, erpKey: {ClientID: "erp", Role: "client"}}, tokens, 0, 0, met)
	s := New(mgr, svc, bus, auth, tokens, log, met, 50, 4096)
	s.SetAgents(fleet.NewAgentRegistry(mgr.Registry(), mgr, nil))
	return s, svc, key
}

func TestAgentQueueHTTP(t *testing.T) {
	ctx := context.Background()
	s, svc, key := queueHarness(t)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	call := func(method, path, secret string, data any, status int) map[string]any {
		t.Helper()
		body := ""
		if data != nil {
			b, _ := json.Marshal(data)
			body = string(b)
		}
		resp, out := do(t, ts, method, path, secret, body)
		if resp.StatusCode != status {
			t.Fatalf("%s status %d expected %d: %v", path, resp.StatusCode, status, out)
		}
		return out
	}
	call("POST", agentapi.PathRegister, key, agentapi.RegisterRequest{AgentID: "pc", AgentAddr: "127.0.0.1", Printers: []agentapi.Printer{{PrinterID: "p", Driver: printer.DriverWinSpool, Host: "127.0.0.1", LocalQueue: true, Formats: []printer.Format{printer.FormatEPL}}}}, 200)
	const base = "/api/v1/admin/agents/pc/queue"
	call("GET", base, erpKey, nil, 403)
	call("GET", base, key, nil, 403)
	call("POST", agentapi.QueuePath, key, agentapi.QueueSync{AgentID: "other", PrinterID: "p"}, 403)
	if call("POST", base+"/pause", opsKey, nil, 200)["paused"] != true {
		t.Fatal("pause")
	}
	sync := func(in agentapi.QueueSync) map[string]any {
		in.AgentID = "pc"
		in.PrinterID = "p"
		return call("POST", agentapi.QueuePath, key, in, 200)
	}
	for _, ext := range []string{"a", "b"} {
		j, _, err := svc.Submit(ctx, job.SubmitRequest{PrinterID: "p", ExternalID: ext, ClientID: "erp", Format: "epl", Payload: []byte("N\nP1\n")})
		if err != nil {
			t.Fatal(err)
		}
		out := sync(agentapi.QueueSync{Capacity: 100})
		d, ok := out["delivery"].(map[string]any)
		if !ok || d["job_id"] != j.ID {
			t.Fatal(out, j)
		}
		in := agentapi.QueueSync{Pending: []string{j.ID}}
		sync(in)
		sync(in)
		if sync(agentapi.QueueSync{Claim: j.ID})["granted"] != nil {
			t.Fatal("paused grant")
		}
		if call("GET", base+"/stats", opsKey, nil, 200)["count"] != float64(1) {
			t.Fatal("stats")
		}
		cancel := base + "/" + j.ID + "/cancel"
		if ext == "a" {
			call("POST", cancel, opsKey, map[string]string{"reason": "test"}, 202)
			if sync(agentapi.QueueSync{Claim: j.ID})["cancel"] == nil {
				t.Fatal("missing cancellation")
			}
			sync(agentapi.QueueSync{Results: []agentapi.QueueReceipt{{ID: j.ID, State: "cancelled"}}})
			call("POST", cancel, opsKey, nil, 200)
		} else {
			call("POST", base+"/resume", opsKey, nil, 200)
			if sync(agentapi.QueueSync{Claim: j.ID})["granted"] != j.ID {
				t.Fatal("no grant")
			}
			call("POST", cancel, opsKey, nil, 409)
			sync(agentapi.QueueSync{Results: []agentapi.QueueReceipt{{ID: j.ID, State: "spooled", JobID: 12}}})
			if call("GET", base+"/"+j.ID, opsKey, nil, 200)["state"] != "spooled" {
				t.Fatal("missing receipt")
			}
		}
	}
}
