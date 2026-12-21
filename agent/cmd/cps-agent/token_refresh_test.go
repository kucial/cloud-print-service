package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResp(status int, body any) *http.Response {
	b, _ := json.Marshal(body)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(string(b))),
	}
}

func TestRegistrationWithoutPrintersExchangesBootstrapAndHeartbeats(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "agent.json")
	a := &agent{
		cfgPath: path, log: quiet,
		cfg: Config{ServerURL: "http://localhost", AgentID: "pc", Token: "bootstrap", PollSecs: 1},
		cli: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == agentapi.PathRegister {
				var req agentapi.RegisterRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Printers == nil || len(req.Printers) != 0 {
					t.Fatalf("expected an empty inventory: %+v, %v", req, err)
				}
				if r.Header.Get("Authorization") == "Bearer bootstrap" {
					return jsonResp(http.StatusOK, agentapi.RegisterResponse{Token: "durable"}), nil
				}
			}
			if r.Header.Get("Authorization") != "Bearer durable" {
				t.Fatal("credential was not exchanged")
			}
			if r.URL.Path == agentapi.PathHeartbeat {
				cancel()
			}
			return jsonResp(http.StatusOK, struct{}{}), nil
		})},
	}
	a.registerAndHeartbeat(ctx, a.rescan)
	cfg, err := loadConfig(path)
	if err != nil || cfg.Token != "durable" {
		t.Fatalf("durable credential not persisted: %v", err)
	}
	if st := a.Snapshot(); st.LastHeartbeat == nil || st.Phase != phaseNoPrinters {
		t.Fatalf("unexpected state: %+v", st)
	}
}

func TestAgentMaybeRefreshToken(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "agent.json")
	cfg := Config{
		ServerURL: "http://cps.local",
		AgentID:   "pc1",
		Site:      "wh1",
		Token:     "tok_old_secret",
	}
	if err := cfg.save(cfgPath); err != nil {
		t.Fatal(err)
	}

	var refreshedCalled, registeredWithNew, ackedWithNew bool
	var ackedOldID string
	expiresSoon := int64((5 * 24 * time.Hour).Seconds())
	expiresFar := int64((200 * 24 * time.Hour).Seconds())
	currentExpires := expiresFar

	cli := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			auth := r.Header.Get("Authorization")
			switch r.URL.Path {
			case agentapi.PathAuthMe:
				return jsonResp(http.StatusOK, agentapi.AuthMeResponse{
					ClientID:         "agent:pc1",
					Role:             "client",
					Kind:             "agent",
					TokenID:          "tok_1",
					NeverExpires:     false,
					ExpiresInSeconds: currentExpires,
				}), nil
			case agentapi.PathTokenRefresh:
				if auth != "Bearer tok_old_secret" {
					return jsonResp(http.StatusUnauthorized, map[string]string{"error": "bad token"}), nil
				}
				refreshedCalled = true
				exp := time.Now().UTC().Add(365 * 24 * time.Hour)
				return jsonResp(http.StatusOK, agentapi.TokenRefreshResponse{
					Token:      "tok_new_secret",
					TokenID:    "tok_2",
					OldTokenID: "tok_1",
					ExpiresAt:  &exp,
				}), nil
			case agentapi.PathRegister:
				registeredWithNew = auth == "Bearer tok_new_secret"
				return jsonResp(http.StatusOK, agentapi.RegisterResponse{}), nil
			case agentapi.PathTokenAck:
				ackedWithNew = (auth == "Bearer tok_new_secret")
				var req agentapi.TokenAckRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				ackedOldID = req.OldTokenID
				return jsonResp(http.StatusOK, map[string]any{"ok": true}), nil
			default:
				return jsonResp(http.StatusNotFound, nil), nil
			}
		}),
	}

	a := &agent{
		cfg:      cfg,
		printers: map[string]*localPrinter{"p1": {Printer: agentapi.Printer{PrinterID: "p1"}}},
		cfgPath:  cfgPath,
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		cli:      cli,
	}

	if a.dispatchToken() != "" {
		t.Fatal("listener enabled before registration")
	}
	// 1. Far from expiry -> no refresh
	if err := a.maybeRefreshToken(context.Background(), 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if refreshedCalled || a.token() != "tok_old_secret" {
		t.Fatalf("should not refresh when 200d left: refreshed=%v token=%q", refreshedCalled, a.token())
	}

	// 2. Within 30d -> refreshes, saves atomically to agent.json, and acks with the new token
	currentExpires = expiresSoon
	if err := a.maybeRefreshToken(context.Background(), 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if !refreshedCalled || a.token() != "tok_new_secret" {
		t.Fatalf("expected refresh to tok_new_secret: refreshed=%v token=%q", refreshedCalled, a.token())
	}
	if !registeredWithNew || a.dispatchToken() != "tok_new_secret" {
		t.Fatal("listener key did not rotate with registration")
	}
	a.setStatus(phaseAuthError, nil)
	if a.dispatchToken() != "" {
		t.Fatal("listener still accepts a rejected credential")
	}
	if !ackedWithNew || ackedOldID != "tok_1" {
		t.Fatalf("expected ack with new token for tok_1: ackedWithNew=%v oldID=%q", ackedWithNew, ackedOldID)
	}
	loaded, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Token != "tok_new_secret" {
		t.Fatalf("on-disk config token = %q, want tok_new_secret", loaded.Token)
	}
}
