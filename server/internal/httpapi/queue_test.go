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
	"github.com/kucial/cloud-print-service/server/internal/domain"
	"github.com/kucial/cloud-print-service/server/internal/fleet"
	"github.com/kucial/cloud-print-service/server/internal/job"
	"github.com/kucial/cloud-print-service/server/internal/observ"
	"github.com/kucial/cloud-print-service/server/internal/store"
	"github.com/kucial/cloud-print-service/server/internal/token"
)

func queueHarness(t *testing.T) (*Server, *job.Service, string) {
	return queueHarnessConfig(t, job.Config{QueueTTL: time.Minute})
}

func queueHarnessConfig(t *testing.T, cfg job.Config) (*Server, *job.Service, string) {
	t.Helper()
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	bus := observ.NewBus()
	met := observ.NewMetrics()
	mgr, err := fleet.NewManager(nil, log, bus, fleet.ManagerOpts{PollInterval: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	svc := job.NewService(cfg, store.NewMemoryStore(), mgr, bus, log, met)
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
			if sync(agentapi.QueueSync{Claim: j.ID})["granted"] != nil {
				t.Fatal("duplicate grant")
			}
			call("POST", cancel, opsKey, nil, 409)
			sync(agentapi.QueueSync{Results: []agentapi.QueueReceipt{{ID: j.ID, State: "spooled", JobID: 12}}})
			if call("GET", base+"/"+j.ID, opsKey, nil, 200)["state"] != "spooled" {
				t.Fatal("missing receipt")
			}
		}
	}
	items := call("GET", "/api/v1/admin/tokens", opsKey, nil, 200)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["print_jobs"] != float64(1) {
		t.Fatalf("only the single dispatch grant should count: %v", items)
	}
}

func TestLocalQueueDirectUSBReceipt(t *testing.T) {
	ctx := context.Background()
	s, svc, key := queueHarness(t)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	reg := agentapi.RegisterRequest{AgentID: "pc", AgentAddr: "127.0.0.1", Printers: []agentapi.Printer{{
		PrinterID: "usb1", Driver: printer.DriverZebra, Host: "127.0.0.1", Port: 0, LocalQueue: true,
		Kind: printer.KindLabel, Formats: []printer.Format{printer.FormatZPL},
	}}}
	body, _ := json.Marshal(reg)
	if resp, out := do(t, ts, "POST", agentapi.PathRegister, key, string(body)); resp.StatusCode != 200 {
		t.Fatal(out)
	}
	ag, ok := s.agents.Get("pc")
	if !ok || !ag.LocalQueue || len(ag.Printers) != 1 {
		t.Fatalf("agent registration: %+v", ag)
	}
	post := func(in agentapi.QueueSync, status int) agentapi.QueueDecision {
		t.Helper()
		in.AgentID, in.PrinterID = "pc", "usb1"
		if in.Capacity == 0 && len(in.Pending) == 0 && in.Claim == "" && len(in.Results) == 0 {
			in.Capacity = 4096
		}
		b, _ := json.Marshal(in)
		resp, out := do(t, ts, "POST", agentapi.QueuePath, key, string(b))
		if resp.StatusCode != status {
			t.Fatalf("queue sync: %d %v", resp.StatusCode, out)
		}
		var decision agentapi.QueueDecision
		if len(out) > 0 {
			raw, _ := json.Marshal(out)
			if err := json.Unmarshal(raw, &decision); err != nil {
				t.Fatal(err)
			}
		}
		return decision
	}
	for i, tc := range []struct {
		state     string
		uncertain bool
	}{{"printed", false}, {"sent_unknown", true}} {
		j, _, err := svc.Submit(ctx, job.SubmitRequest{PrinterID: "usb1", ExternalID: "direct-" + string(rune('a'+i)),
			ClientID: "erp", Format: "zpl", Payload: []byte("^XA^FDhello^FS^XZ")})
		if err != nil {
			t.Fatal(err)
		}
		d := post(agentapi.QueueSync{}, 200).Delivery
		if d == nil || d.ID != j.ID {
			t.Fatalf("delivery: %+v", d)
		}
		post(agentapi.QueueSync{Pending: []string{j.ID}}, 200)
		if got := post(agentapi.QueueSync{Claim: j.ID}, 200); got.Granted != j.ID {
			t.Fatalf("grant: %+v", got)
		}
		decision := post(agentapi.QueueSync{Results: []agentapi.QueueReceipt{{ID: j.ID, State: tc.state}}}, 200)
		if len(decision.Ack) != 1 || decision.Ack[0] != j.ID {
			t.Fatalf("ack: %+v", decision)
		}
		got, err := svc.Get(ctx, "erp", j.ID)
		if err != nil || got.State != domain.JobState(tc.state) || got.SpoolerJobID != 0 ||
			got.SubmissionUncertain != tc.uncertain || got.SentAt == nil || got.FinishedAt == nil {
			t.Fatalf("state %s: %+v err=%v", tc.state, got, err)
		}
	}
}

func TestQueueGrantAndOfflineRecovery(t *testing.T) {
	s, svc, key := queueHarness(t)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	post := func(path string, body any, status int) map[string]any {
		t.Helper()
		b, _ := json.Marshal(body)
		resp, out := do(t, ts, "POST", path, key, string(b))
		if resp.StatusCode != status {
			t.Fatalf("status %d want %d: %v", resp.StatusCode, status, out)
		}
		return out
	}
	reg := agentapi.RegisterRequest{AgentID: "pc", AgentAddr: "127.0.0.1", Printers: []agentapi.Printer{{PrinterID: "usb", Driver: printer.DriverZebra, LocalQueue: true}}}
	post(agentapi.PathRegister, reg, 200)
	submit := func(ext string) string {
		j, _, err := svc.Submit(t.Context(), job.SubmitRequest{ClientID: "erp", PrinterID: "usb", ExternalID: ext, Format: "zpl", Payload: []byte("^XA^XZ")})
		if err != nil {
			t.Fatal(err)
		}
		return j.ID
	}
	first, second := submit("one"), submit("two")
	in := agentapi.QueueSync{AgentID: "pc", PrinterID: "usb", Capacity: 4096, Pending: []string{first}}
	post(agentapi.QueuePath, in, 200)
	in.Pending = nil
	in.Claim = first
	reg.Printers[0].Driver = printer.DriverWinSpool
	post(agentapi.PathRegister, reg, 200)
	if got := post(agentapi.QueuePath, in, 200); got["granted"] != nil || got["delivery"] != nil {
		t.Fatalf("USB jobs crossed over to the spooler: %v", got)
	}
	reg.Printers[0].Driver = printer.DriverZebra
	post(agentapi.PathRegister, reg, 200)
	if got := post(agentapi.QueuePath, in, 200); got["granted"] != first || got["delivery"] != nil {
		t.Fatal(got)
	}
	in.Claim = ""
	in.Pending = []string{second}
	post(agentapi.QueuePath, in, 200)
	if _, err := svc.CancelLocal(t.Context(), "pc", second, "admin", ""); err != nil {
		t.Fatal(err)
	}
	reg.Printers = nil
	reg.LocalQueue = true
	post(agentapi.PathRegister, reg, 200)
	if agent, ok := s.agents.Get("pc"); !ok || !agent.LocalQueue || len(agent.Printers) != 0 {
		t.Fatalf("offline queue unavailable for administration: %+v", agent)
	}
	in.Pending = nil
	post(agentapi.QueuePath, in, 409)
	in.Capacity = 0
	in.Claim = second
	post(agentapi.QueuePath, in, 409)
	in.Claim = ""
	in.Results = []agentapi.QueueReceipt{{ID: first, State: "sent_unknown"}}
	if got := post(agentapi.QueuePath, in, 200); got["ack"] == nil || got["cancel"] == nil || got["granted"] != nil || got["delivery"] != nil {
		t.Fatal(got)
	}
	in.Results = []agentapi.QueueReceipt{{ID: second, State: "cancelled"}}
	post(agentapi.QueuePath, in, 200)
	for id, want := range map[string]domain.JobState{first: domain.JobSentUnknown, second: domain.JobCancelled} {
		j, err := svc.Get(t.Context(), "erp", id)
		if err != nil || j.State != want {
			t.Fatal(j, err)
		}
	}
}

func TestSpoolerObservations(t *testing.T) {
	s, svc, key := queueHarness(t)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	j := &domain.Job{PrinterID: "p", ClientID: "erp", QueueAgent: "pc", WindowsSpooler: true, State: domain.JobDispatching, Attempts: 1}
	if err := svc.Store().CreateJob(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	if err := svc.LocalReceipt(t.Context(), "pc", "p", j.ID, domain.JobSpooled, 42); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/jobs/" + j.ID
	update := agentapi.SpoolerUpdate{ID: j.ID, AgentID: "pc", PrinterID: "p", JobID: 42, Status: "printing"}
	post := func(u agentapi.SpoolerUpdate, secret string, want int) {
		t.Helper()
		b, _ := json.Marshal(u)
		if resp, out := do(t, ts, "POST", agentapi.SpoolerStatusPath, secret, string(b)); resp.StatusCode != want {
			t.Fatal(resp.StatusCode, out)
		}
	}
	post(update, opsKey, 403)
	post(update, erpKey, 403)
	bad := update
	bad.AgentID = "other"
	post(bad, key, 403)
	bad = update
	bad.PrinterID = "other"
	post(bad, key, 409)
	bad = update
	bad.JobID = 43
	post(bad, key, 409)
	bad = update
	bad.Status = "printed"
	post(bad, key, 422)
	events, stop := s.bus.Subscribe(4)
	defer stop()
	post(update, key, 204)
	post(update, key, 204)
	select {
	case ev := <-events:
		fields := ev.Data.(map[string]any)
		if ev.Topic != "job.spooler" || fields["client_id"] != "erp" || fields["job_id"] != j.ID || len(events) > 0 {
			t.Fatal(ev)
		}
	case <-time.After(time.Second):
		t.Fatal("no status event")
	}
	_, got := do(t, ts, "GET", path, erpKey, "")
	if got["spooler_status"] != "printing" || got["spooler_updated_at"] == nil || got["state"] != "spooled" {
		t.Fatal(got)
	}
	update.Status = "completed"
	post(update, key, 204)
	_, page := do(t, ts, "GET", "/api/v1/jobs?scope=visible", opsKey, "")
	listed := page["items"].([]any)[0].(map[string]any)
	if listed["state"] != "spooled" || listed["spooler_status"] != "completed" || listed["finished_at"] != got["finished_at"] {
		t.Fatal(listed)
	}
	bad = update
	bad.Status = "printing"
	post(bad, key, 409)
	if resp, out := do(t, ts, "POST", path+"/resolve", opsKey, `{"resolution":"printed","note":"checked output"}`); resp.StatusCode != 200 || out["state"] != "printed" || out["spooler_status"] != "completed" {
		t.Fatal(resp.StatusCode, out)
	}
	post(update, key, 409)
	if err := svc.LocalReceipt(t.Context(), "pc", "p", j.ID, domain.JobSpooled, 42); err != nil {
		t.Fatal(err)
	}
	if resp, _ := do(t, ts, "POST", path+"/resolve", erpKey, `{"resolution":"failed"}`); resp.StatusCode != 422 {
		t.Fatal("double resolution")
	}
}
