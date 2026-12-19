package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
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

func TestPanelDualZPL(t *testing.T) {
	s, svc, key := queueHarness(t)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	reg := agentapi.RegisterRequest{AgentID: "pc", AgentAddr: "127.0.0.1", Printers: []agentapi.Printer{{PrinterID: "gk", Driver: printer.DriverWinSpool, Host: "127.0.0.1", LocalQueue: true, Kind: printer.KindLabel, Formats: []printer.Format{printer.FormatZPL, printer.FormatEPL}, MediaWidthMM: 60, MediaHeightMM: 40, DPI: 203}}}
	b, _ := json.Marshal(reg)
	if resp, out := do(t, ts, "POST", agentapi.PathRegister, key, string(b)); resp.StatusCode != 200 {
		t.Fatal(out)
	}
	resp, out := do(t, ts, "POST", "/api/v1/printers/gk/test", opsKey, "")
	if resp.StatusCode != 202 {
		t.Fatal(out)
	}
	id := out["job_id"].(string)
	j, err := svc.Get(context.Background(), "ops", id)
	if err != nil || j.Format != printer.FormatZPL || !strings.Contains(j.Payload, "^PW480^LL320") || strings.Count(j.Payload, "^XA") != 1 || strings.Count(j.Payload, "^XZ") != 1 || strings.Contains(j.Payload, "^PQ") {
		t.Fatalf("unexpected test label %v %v", out, err)
	}
	if resp, status := do(t, ts, "GET", "/api/v1/jobs/"+id, opsKey, ""); resp.StatusCode != 200 || status["job_id"] != id {
		t.Fatal(status)
	}
}

func TestPanelEPLDispatch(t *testing.T) {
	s, svc, key := queueHarness(t)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	reg := agentapi.RegisterRequest{AgentID: "pc", AgentAddr: "127.0.0.1", Printers: []agentapi.Printer{{PrinterID: "gk", Driver: printer.DriverWinSpool, Host: "127.0.0.1", LocalQueue: true, Kind: printer.KindLabel, Formats: []printer.Format{printer.FormatEPL}}}}
	post := func(path, secret string, v any, status int) map[string]any {
		t.Helper()
		b, _ := json.Marshal(v)
		resp, out := do(t, ts, "POST", path, secret, string(b))
		if resp.StatusCode != status {
			t.Fatalf("%s: %d %v", path, resp.StatusCode, out)
		}
		return out
	}
	post(agentapi.PathRegister, key, reg, 200)
	const path = "/api/v1/printers/gk/test?external_id=one-test"
	post(path, erpKey, nil, 403)
	first := post(path, opsKey, nil, 202)
	id := first["job_id"].(string)
	if post(path, opsKey, nil, 202)["job_id"] != id {
		t.Fatal("duplicate job")
	}
	j, err := svc.Get(context.Background(), "ops", id)
	if err != nil || j.Format != printer.FormatEPL || !strings.HasPrefix(j.Payload, "\nN\n") || !strings.HasSuffix(j.Payload, "\nP1\n") || strings.Count(j.Payload, "\nP") != 1 || strings.Contains(j.Payload, "^XA") {
		t.Fatal("invalid EPL test", j, err)
	}
	sync := func(in agentapi.QueueSync) agentapi.QueueDecision {
		in.AgentID = "pc"
		in.PrinterID = "gk"
		in.Capacity = 4096
		raw, _ := json.Marshal(post(agentapi.QueuePath, key, in, 200))
		var out agentapi.QueueDecision
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	d := sync(agentapi.QueueSync{}).Delivery
	if d == nil || d.ID != id || d.Format != "epl" || !bytes.Equal(d.Data, []byte(j.Payload)) {
		t.Fatal(d)
	}
	sync(agentapi.QueueSync{Pending: []string{id}})
	if sync(agentapi.QueueSync{Claim: id}).Granted != id {
		t.Fatal("missing dispatch grant")
	}
	sync(agentapi.QueueSync{Results: []agentapi.QueueReceipt{{ID: id, State: "spooled", JobID: 77}}})
	resp, got := do(t, ts, "GET", "/api/v1/jobs/"+id, opsKey, "")
	if resp.StatusCode != 200 || got["state"] != "spooled" || got["spooler_job_id"] != float64(77) {
		t.Fatal(got)
	}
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
