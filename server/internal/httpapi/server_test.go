package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kucial/cloud-print-service/pkg/render"
	"github.com/kucial/cloud-print-service/server/internal/domain"
	"github.com/kucial/cloud-print-service/server/internal/fleet"
	"github.com/kucial/cloud-print-service/server/internal/job"
	"github.com/kucial/cloud-print-service/server/internal/observ"
	"github.com/kucial/cloud-print-service/server/internal/store"
	"github.com/kucial/cloud-print-service/server/internal/token"
)

const (
	erpKey = "test-erp-key-0000000001"
	opsKey = "test-ops-key-0000000001"
	wmsKey = "test-wms-key-0000000001"
)

func newTestServer(t *testing.T, specs ...domain.Printer) *httptest.Server {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := observ.NewBus()
	mgr, err := fleet.NewManager(specs, log, b, fleet.ManagerOpts{PollInterval: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	store := store.NewMemoryStore()
	met := observ.NewMetrics()
	svc := job.NewService(job.Config{QueueSize: 10, MaxAttempts: 2, ConfirmTimeout: 200 * time.Millisecond, TrackTimeout: 2 * time.Second,
		BaseBackoff: time.Millisecond, MaxPayloadSize: 4096}, store, mgr, b, log, met)
	t.Cleanup(svc.Stop)
	if err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	tok := token.NewService(token.NewMemoryStore(), time.Hour)
	auth := NewAuth(map[string]KeySpec{
		erpKey: {ClientID: "erp", Role: "client"},
		wmsKey: {ClientID: "wms", Role: "client"},
		opsKey: {ClientID: "ops", Role: "admin"},
	}, tok, 0, 0, met)
	s := New(mgr, svc, b, auth, tok, log, met, 50, 4096)
	s.SetWebConfig(WebConfig{Enabled: true})
	s.SetRenderer(render.NewZebrash())
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts
}

// httpServer is the subset of httptest.Server the panel tests use.
type httpServer = httptest.Server

// newTestServerWith builds a server with a custom panel configuration.
func newTestServerWith(t *testing.T, web WebConfig, specs ...domain.Printer) *httpServer {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := observ.NewBus()
	mgr, err := fleet.NewManager(specs, log, b, fleet.ManagerOpts{PollInterval: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	store := store.NewMemoryStore()
	svc := job.NewService(job.Config{QueueSize: 10, MaxAttempts: 1, ConfirmTimeout: 100 * time.Millisecond, TrackTimeout: 2 * time.Second,
		MaxPayloadSize: 4096}, store, mgr, b, log, observ.NewMetrics())
	t.Cleanup(svc.Stop)
	tok := token.NewService(token.NewMemoryStore(), time.Hour)
	auth := NewAuth(map[string]KeySpec{
		erpKey: {ClientID: "erp", Role: "client"},
		opsKey: {ClientID: "ops", Role: "admin"},
	}, tok, 0, 0, observ.NewMetrics())
	s := New(mgr, svc, b, auth, tok, log, observ.NewMetrics(), 50, 4096)
	s.SetWebConfig(web)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func newTestServerWithPayloadLimit(t *testing.T, maxPayload int64, specs ...domain.Printer) *httpServer {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := observ.NewBus()
	mgr, err := fleet.NewManager(specs, log, b, fleet.ManagerOpts{PollInterval: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	store := store.NewMemoryStore()
	svc := job.NewService(job.Config{QueueSize: 10, MaxAttempts: 1, ConfirmTimeout: 100 * time.Millisecond, TrackTimeout: 2 * time.Second,
		MaxPayloadSize: maxPayload}, store, mgr, b, log, observ.NewMetrics())
	t.Cleanup(svc.Stop)
	tok := token.NewService(token.NewMemoryStore(), time.Hour)
	auth := NewAuth(map[string]KeySpec{
		erpKey: {ClientID: "erp", Role: "client"},
		opsKey: {ClientID: "ops", Role: "admin"},
	}, tok, 0, 0, observ.NewMetrics())
	s := New(mgr, svc, b, auth, tok, log, observ.NewMetrics(), 50, maxPayload)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts
}

// newTestServerNoRenderer mimics a build where no render engine is available.
func newTestServerNoRenderer(t *testing.T) *httpServer {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := observ.NewBus()
	mgr, err := fleet.NewManager(nil, log, b, fleet.ManagerOpts{PollInterval: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	svc := job.NewService(job.Config{QueueSize: 1, MaxAttempts: 1}, store.NewMemoryStore(), mgr, b, log, observ.NewMetrics())
	t.Cleanup(svc.Stop)
	tok := token.NewService(token.NewMemoryStore(), time.Hour)
	auth := NewAuth(map[string]KeySpec{opsKey: {ClientID: "ops", Role: "admin"}}, tok, 0, 0, observ.NewMetrics())
	s := New(mgr, svc, b, auth, tok, log, observ.NewMetrics(), 50, 4096)
	s.SetWebConfig(WebConfig{Enabled: true})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

func mockSpec(id string, cfg *domain.MockCfg) domain.Printer {
	return domain.Printer{PrinterID: id, Name: id, Site: "wh1", Model: "mock", Driver: "mock",
		Host: "127.0.0.1", Port: 9100, Enabled: true, Mock: cfg}
}

func do(t *testing.T, ts *httptest.Server, method, path, key, body string) (*http.Response, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, ts.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	raw, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(raw, &out)
	return resp, out
}

func TestRequiresAuth(t *testing.T) {
	ts := newTestServer(t, mockSpec("p1", &domain.MockCfg{State: "idle"}))
	resp, _ := do(t, ts, "GET", "/api/v1/printers", "", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	// Ops endpoints stay open (no business data).
	resp, _ = do(t, ts, "GET", "/healthz", "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz status = %d, want 200", resp.StatusCode)
	}
}

func TestAdminOnlyRoutes(t *testing.T) {
	ts := newTestServer(t, mockSpec("p1", &domain.MockCfg{State: "idle"}))
	resp, body := do(t, ts, "POST", "/api/v1/printers/p1/test", erpKey, "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d (%v), want 403 for a client key", resp.StatusCode, body)
	}
	resp, _ = do(t, ts, "POST", "/api/v1/printers/p1/test", opsKey, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("admin test print: status = %d, want 202", resp.StatusCode)
	}
}

func TestBulkStatusEndpoint(t *testing.T) {
	ts := newTestServer(t,
		mockSpec("ok1", &domain.MockCfg{State: "idle"}),
		mockSpec("low1", &domain.MockCfg{State: "media_low"}),
		mockSpec("out1", &domain.MockCfg{State: "media_out"}),
	)
	// Status is normally filled by the background poller; force one pass.
	resp, _ := do(t, ts, "POST", "/api/v1/printers/probe", opsKey, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("probe status = %d", resp.StatusCode)
	}
	resp, body := do(t, ts, "GET", "/api/v1/printers/status", erpKey, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	items := body["items"].([]any)
	if len(items) != 3 {
		t.Fatalf("want 3 printers in one round trip, got %d", len(items))
	}
	if body["usable"].(float64) != 2 {
		t.Fatalf("usable = %v, want 2 (media_low is usable, media_out is not)", body["usable"])
	}
	// Filtered bulk read.
	_, body = do(t, ts, "GET", "/api/v1/printers/status?ids=out1", erpKey, "")
	if len(body["items"].([]any)) != 1 {
		t.Fatalf("ids filter broken: %v", body["items"])
	}
	// usable=false filter is what a WMS dashboard uses to raise an alarm.
	_, body = do(t, ts, "GET", "/api/v1/printers?usable=false", erpKey, "")
	if len(body["items"].([]any)) != 1 {
		t.Fatalf("usable filter broken: %v", body["items"])
	}
}

func TestUpdatePrinterAttributesAndPaperSizeMM(t *testing.T) {
	ts := newTestServer(t, mockSpec("p1", &domain.MockCfg{State: "idle"}))

	patchPayload := `{
		"paper_size": "100x150mm",
		"dpi": 203,
		"cjk_font": "SIMSUN.FNT",
		"orientation": "normal",
		"print_direction": "top_first"
	}`

	resp, body := do(t, ts, "PATCH", "/api/v1/printers/p1", opsKey, patchPayload)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /api/v1/printers/p1 failed: %d (%v)", resp.StatusCode, body)
	}

	if body["paper_size"] != "100x150mm" {
		t.Errorf("expected paper_size 100x150mm, got %v", body["paper_size"])
	}
	if body["dpi"].(float64) != 203 {
		t.Errorf("expected dpi 203, got %v", body["dpi"])
	}
	if body["dpmm"].(float64) != 8 {
		t.Errorf("expected dpmm 8, got %v", body["dpmm"])
	}
	if body["media_width_mm"].(float64) != 100 || body["media_height_mm"].(float64) != 150 {
		t.Errorf("expected 100x150mm, got %vx%v", body["media_width_mm"], body["media_height_mm"])
	}
	if body["cjk_supported"] != true {
		t.Errorf("expected cjk_supported true")
	}
	if body["cjk_font"] != "SIMSUN.FNT" {
		t.Errorf("expected cjk_font SIMSUN.FNT, got %v", body["cjk_font"])
	}
	if body["orientation"] != "normal" || body["media_orientation"] != "normal" {
		t.Errorf("expected normal orientation, got %v / %v", body["orientation"], body["media_orientation"])
	}
	if body["print_direction"] != "top_first" {
		t.Errorf("expected print_direction top_first, got %v", body["print_direction"])
	}

	// Filter by mm paper size
	_, body = do(t, ts, "GET", "/api/v1/printers/status?paper_size=100x150mm", erpKey, "")
	items := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("expected 1 printer matching 100x150mm, got %d", len(items))
	}

	// Filter by bare mm paper size
	_, body = do(t, ts, "GET", "/api/v1/printers/status?paper_size=100x150", erpKey, "")
	items = body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("expected 1 printer matching 100x150, got %d", len(items))
	}
}

func TestTokenPrintJobs(t *testing.T) {
	ts := newTestServer(t, mockSpec("p1", &domain.MockCfg{State: "idle"}))
	const path = "/api/v1/admin/tokens"
	issue := func() (string, string) {
		t.Helper()
		resp, out := do(t, ts, "POST", path, opsKey, `{"client_id":"erp"}`)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("issue: %v", out)
		}
		return out["id"].(string), out["token"].(string)
	}
	id, key := issue()
	otherID, otherKey := issue()
	const first = `{"printer_id":"p1","external_id":"a","zpl":"^XA^FDhello^FS^XZ","copies":3}`
	const batch = `{"items":[` + first + `,
		{"printer_id":"ghost","external_id":"bad","zpl":"^XA^XZ"},
		{"printer_id":"p1","external_id":"b","zpl":"^XA^XZ"},
		{"printer_id":"p1","external_id":"c","zpl":"^XA^XZ"}]}`
	for _, tc := range []struct {
		path, secret, body string
		status             int
	}{
		{"/api/v1/jobs", key, first, 202},
		{"/api/v1/jobs", otherKey, first, 200},
		{"/api/v1/jobs/batch", key, batch, 202},
		{"/api/v1/jobs/batch", key, batch, 202},
	} {
		if resp, out := do(t, ts, "POST", tc.path, tc.secret, tc.body); resp.StatusCode != tc.status {
			t.Fatalf("%s: %d %v", tc.path, resp.StatusCode, out)
		}
	}
	_, list := do(t, ts, "GET", path, opsKey, "")
	counts := map[string]any{}
	for _, entry := range list["items"].([]any) {
		item := entry.(map[string]any)
		counts[item["id"].(string)] = item["print_jobs"]
	}
	if counts[id] != float64(3) || counts[otherID] != float64(0) {
		t.Fatalf("want three new jobs on first token only, got %v", counts)
	}
}

func TestSubmitAndReplay(t *testing.T) {
	ts := newTestServer(t, mockSpec("p1", &domain.MockCfg{State: "idle"}))
	payload := `{"printer_id":"p1","external_id":"OK-1","zpl":"^XA^FDhello^FS^XZ","biz_ref":"OK-1"}`

	resp, body := do(t, ts, "POST", "/api/v1/jobs", erpKey, payload)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d (%v), want 202", resp.StatusCode, body)
	}
	jobID := body["job_id"].(string)
	if body["replayed"] != false {
		t.Fatalf("first submit must not be a replay: %v", body)
	}

	// A blind ERP retry must not print a second label.
	resp, body = do(t, ts, "POST", "/api/v1/jobs", erpKey, payload)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("replay status = %d, want 200", resp.StatusCode)
	}
	if body["job_id"] != jobID || body["replayed"] != true {
		t.Fatalf("replay must return the same job_id with replayed=true: %v", body)
	}

	// Same external_id, different payload -> 409.
	_, body = do(t, ts, "POST", "/api/v1/jobs", erpKey,
		`{"printer_id":"p1","external_id":"OK-1","zpl":"^XA^FDother^FS^XZ"}`)
	if body["error"].(map[string]any)["code"] != "idempotency_conflict" {
		t.Fatalf("expected idempotency_conflict, got %v", body)
	}

	// The idle-only mock leaves the outcome unconfirmed.
	deadline := time.Now().Add(3 * time.Second)
	var state string
	for time.Now().Before(deadline) {
		_, b := do(t, ts, "GET", "/api/v1/jobs/"+jobID, erpKey, "")
		state = b["state"].(string)
		if state == "sent_unknown" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if state != "sent_unknown" {
		t.Fatalf("job state = %s, want sent_unknown", state)
	}
}

func TestSubmitErrorCodes(t *testing.T) {
	ts := newTestServer(t,
		mockSpec("p1", &domain.MockCfg{State: "idle"}),
		domain.Printer{PrinterID: "disabled1", Name: "off", Site: "wh1", Driver: "mock", Host: "h", Enabled: false, Mock: &domain.MockCfg{State: "idle"}},
	)
	cases := []struct {
		name, body, code, reason string
		status                   int
	}{
		{"unknown printer", `{"printer_id":"ghost","external_id":"a","zpl":"^XA^XZ"}`, "printer_not_found", "", 404},
		{"disabled printer", `{"printer_id":"disabled1","external_id":"b","zpl":"^XA^XZ"}`, "printer_disabled", "", 409},
		{"no external id", `{"printer_id":"p1","zpl":"^XA^XZ"}`, "invalid_request", "missing_external_id", 422},
		{"empty payload", `{"printer_id":"p1","external_id":"c","zpl":""}`, "invalid_request", "missing_payload", 422},
		{"bad copies", `{"printer_id":"p1","external_id":"d","zpl":"^XA^XZ","copies":9999}`, "invalid_request", "invalid_copies", 422},
		{"bad base64", `{"printer_id":"p1","external_id":"e","payload_base64":"!!!"}`, "invalid_request", "invalid_base64", 422},
		{"both payloads", `{"printer_id":"p1","external_id":"f","zpl":"^XA^XZ","payload_base64":"WA=="}`, "invalid_request", "duplicate_payload", 422},
		{"unknown field", `{"printer_id":"p1","external_id":"g","zpl":"^XA^XZ","oops":1}`, "invalid_request", "", 422},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := do(t, ts, "POST", "/api/v1/jobs", erpKey, tc.body)
			if resp.StatusCode != tc.status {
				t.Fatalf("status = %d (%v), want %d", resp.StatusCode, body, tc.status)
			}
			errObj := body["error"].(map[string]any)
			got := errObj["code"]
			if got != tc.code {
				t.Fatalf("code = %v, want %v", got, tc.code)
			}
			if tc.reason != "" {
				if errObj["reason"] != tc.reason {
					t.Fatalf("reason = %v, want %v", errObj["reason"], tc.reason)
				}
			}
		})
	}
}

func TestPayloadTooLarge(t *testing.T) {
	ts := newTestServer(t, mockSpec("p1", &domain.MockCfg{State: "idle"}))
	big := strings.Repeat("x", 5000)
	_, body := do(t, ts, "POST", "/api/v1/jobs", erpKey,
		`{"printer_id":"p1","external_id":"big","zpl":"`+big+`"}`)
	if body["error"].(map[string]any)["code"] != "invalid_request" {
		t.Fatalf("expected invalid_request for oversized payload, got %v", body)
	}
	if body["error"].(map[string]any)["reason"] != "payload_too_large" {
		t.Fatalf("expected reason payload_too_large, got %v", body)
	}
}

func TestLargeFontPayloadAndCopies(t *testing.T) {
	// Server with 32MB payload limit
	ts := newTestServerWithPayloadLimit(t, 32<<20, mockSpec("p1", &domain.MockCfg{State: "idle"}))

	// 1. 200 copies should be accepted with default limit 1000
	resp, body := do(t, ts, "POST", "/api/v1/jobs", erpKey,
		`{"printer_id":"p1","external_id":"copies-200","zpl":"^XA^FD200^FS^XZ","copies":200}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 200 copies accepted (202), got %d (%v)", resp.StatusCode, body)
	}

	// 2. Large font payload (1.5 MB simulated TrueType font download data)
	// Must be accepted without being rejected by the old 1MB ceiling.
	fontData := strings.Repeat("A", 1500000)
	rawResp, rawBody := do(t, ts, "POST", "/api/v1/jobs", erpKey,
		`{"printer_id":"p1","external_id":"font-ttf-1","zpl":"~DYE:SIMSUN.TTF,P,T,`+fontData+`"}`)
	if rawResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 1.5MB font payload accepted, got %d (%v)", rawResp.StatusCode, rawBody)
	}
}

func TestResolveSentUnknown(t *testing.T) {
	ts := newTestServer(t, mockSpec("p1", &domain.MockCfg{State: "idle"}))

	// A steady idle status cannot confirm printing.
	resp, body := do(t, ts, "POST", "/api/v1/jobs", erpKey,
		`{"printer_id":"p1","external_id":"resolve-1","zpl":"^XA^FDtest^FS^XZ"}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("submit failed: %v", body)
	}
	jobID := body["job_id"].(string)

	j := waitJobState(t, ts, erpKey, jobID, "sent_unknown")
	if j["state_detail"] == "" {
		t.Errorf("expected state_detail to be populated on job")
	}

	// Only an explicit manual resolution can mark this job printed.
	resolveResp, rBody := do(t, ts, "POST", "/api/v1/jobs/"+jobID+"/resolve", opsKey,
		`{"resolution":"printed","note":"checked output"}`)
	if resolveResp.StatusCode != http.StatusOK || rBody["state"] != "printed" {
		t.Fatalf("manual verification: %d %v", resolveResp.StatusCode, rBody)
	}
	resolveResp, rBody = do(t, ts, "POST", "/api/v1/jobs/"+jobID+"/resolve", opsKey,
		`{"resolution":"printed","note":"already printed"}`)
	if resolveResp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 resolving non-sent_unknown job, got %d (%v)", resolveResp.StatusCode, rBody)
	}
}

func TestRawDispatch(t *testing.T) {
	ts := newTestServer(t, mockSpec("p1", &domain.MockCfg{State: "idle"}))
	req, _ := http.NewRequest("POST", ts.URL+"/api/v1/jobs/raw?printer_id=p1&external_id=raw-1", bytes.NewReader([]byte("^XA^FDraw^FS^XZ")))
	req.Header.Set("Authorization", "Bearer "+erpKey)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d: %s", resp.StatusCode, raw)
	}
}

func TestBatchDispatchIsPerItem(t *testing.T) {
	ts := newTestServer(t, mockSpec("p1", &domain.MockCfg{State: "idle"}))
	body := `{"items":[
		{"printer_id":"p1","external_id":"b-1","zpl":"^XA^FD1^FS^XZ"},
		{"printer_id":"ghost","external_id":"b-2","zpl":"^XA^FD2^FS^XZ"},
		{"printer_id":"p1","external_id":"b-3","zpl":"^XA^FD3^FS^XZ"}]}`
	resp, out := do(t, ts, "POST", "/api/v1/jobs/batch", erpKey, body)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d (%v)", resp.StatusCode, out)
	}
	if out["accepted"].(float64) != 2 || out["rejected"].(float64) != 1 {
		t.Fatalf("accepted/rejected wrong: %v", out)
	}
	items := out["items"].([]any)
	if items[1].(map[string]any)["accepted"] != false {
		t.Fatalf("item 1 should be rejected: %v", items[1])
	}
}

func TestTenantIsolationOverHTTP(t *testing.T) {
	ts := newTestServer(t, mockSpec("p1", &domain.MockCfg{State: "idle"}))
	_, body := do(t, ts, "POST", "/api/v1/jobs", erpKey,
		`{"printer_id":"p1","external_id":"iso","zpl":"^XA^FDx^FS^XZ"}`)
	id := body["job_id"].(string)

	resp, _ := do(t, ts, "GET", "/api/v1/jobs/"+id, wmsKey, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-tenant GET status = %d, want 404 (never leak existence)", resp.StatusCode)
	}
	resp, _ = do(t, ts, "POST", "/api/v1/jobs/"+id+"/cancel", wmsKey, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-tenant cancel status = %d, want 404", resp.StatusCode)
	}
	// And the job list is scoped too.
	_, list := do(t, ts, "GET", "/api/v1/jobs", wmsKey, "")
	if list["count"].(float64) != 0 {
		t.Fatalf("wms must not see erp jobs: %v", list)
	}
}

func TestSSEEvents(t *testing.T) {
	ts := newTestServer(t, mockSpec("p1", &domain.MockCfg{State: "idle"}))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/v1/events?topics=job.state&printer_ids=p1", nil)
	req.Header.Set("Authorization", "Bearer "+erpKey)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q", ct)
	}

	go func() {
		time.Sleep(50 * time.Millisecond)
		do(t, ts, "POST", "/api/v1/jobs", erpKey, `{"printer_id":"p1","external_id":"sse-1","zpl":"^XA^FDs^FS^XZ"}`)
	}()

	sc := bufio.NewScanner(resp.Body)
	sawState := false
	for sc.Scan() && time.Now().Before(ctxDeadline(ctx)) {
		line := sc.Text()
		if strings.HasPrefix(line, "event: job.state") {
			sawState = true
			break
		}
	}
	if !sawState {
		t.Fatal("did not receive a job.state SSE event")
	}
}

func ctxDeadline(ctx context.Context) time.Time {
	if d, ok := ctx.Deadline(); ok {
		return d
	}
	return time.Now().Add(time.Second)
}

func TestMetricsEndpoint(t *testing.T) {
	ts := newTestServer(t, mockSpec("p1", &domain.MockCfg{State: "idle"}))
	do(t, ts, "POST", "/api/v1/jobs", erpKey, `{"printer_id":"p1","external_id":"m-1","zpl":"^XA^FDx^FS^XZ"}`)
	resp, err := ts.Client().Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	for _, want := range []string{"cps_jobs_total", "cps_queue_depth", "cps_printer_usable"} {
		if !bytes.Contains(raw, []byte(want)) {
			t.Fatalf("metric %s missing from:\n%s", want, raw)
		}
	}
}

func TestReadyzReflectsPrinterCount(t *testing.T) {
	ts := newTestServer(t)
	resp, _ := do(t, ts, "GET", "/readyz", "", "")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 when no printers are configured", resp.StatusCode)
	}
}

func TestSubmitJobWithPageCopies(t *testing.T) {
	ts := newTestServer(t, mockSpec("p1", &domain.MockCfg{State: "idle"}))

	// Submit a 2-page job with page_copies: [4, 1]
	body := `{
		"printer_id": "p1",
		"external_id": "api-tail-01",
		"zpl": "^XA^FDBox 12^FS^XZ^XA^FDTail 2^FS^XZ",
		"page_copies": [4, 1]
	}`
	resp, reply := do(t, ts, "POST", "/api/v1/jobs", erpKey, body)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %+v", resp.StatusCode, reply)
	}
	jobID, ok := reply["job_id"].(string)
	if !ok || jobID == "" {
		t.Fatalf("missing job_id: %+v", reply)
	}

	// Fetch job details: verify copies == 5 and page_copies == [4, 1]
	getResp, getReply := do(t, ts, "GET", "/api/v1/jobs/"+jobID, erpKey, "")
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("get job failed: %d, %+v", getResp.StatusCode, getReply)
	}
	if copies, _ := getReply["copies"].(float64); copies != 5 {
		t.Fatalf("expected job copies == 5, got %v", copies)
	}
	pc, ok := getReply["page_copies"].([]any)
	if !ok || len(pc) != 2 || pc[0].(float64) != 4 || pc[1].(float64) != 1 {
		t.Fatalf("unexpected page_copies: %+v", getReply["page_copies"])
	}
}

func TestBulkJobStatusQuery(t *testing.T) {
	ts := newTestServer(t, mockSpec("p1", &domain.MockCfg{State: "idle"}))

	// Submit 3 jobs
	_, r1 := do(t, ts, "POST", "/api/v1/jobs", erpKey, `{"printer_id":"p1","external_id":"bulk-1","zpl":"^XA^FD1^FS^XZ"}`)
	_, r2 := do(t, ts, "POST", "/api/v1/jobs", erpKey, `{"printer_id":"p1","external_id":"bulk-2","zpl":"^XA^FD2^FS^XZ"}`)
	_, r3 := do(t, ts, "POST", "/api/v1/jobs", erpKey, `{"printer_id":"p1","external_id":"bulk-3","zpl":"^XA^FD3^FS^XZ"}`)
	id1, id2, id3 := r1["job_id"].(string), r2["job_id"].(string), r3["job_id"].(string)

	// 1. GET /jobs?ids=id1,id2,id3
	resp, body := do(t, ts, "GET", "/api/v1/jobs?ids="+id1+","+id2+","+id3, erpKey, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	items := body["items"].([]any)
	if len(items) != 3 {
		t.Fatalf("expected 3 jobs, got %d", len(items))
	}
	if body["summary"] == nil {
		t.Fatalf("expected summary in response")
	}

	// 2. GET /jobs/status?ids=id1,id2
	resp, body = do(t, ts, "GET", "/api/v1/jobs/status?ids="+id1+","+id2, erpKey, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	items = body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("expected 2 jobs, got %d", len(items))
	}

	// 3. POST /jobs/status with JSON body
	postBody := fmt.Sprintf(`{"ids":["%s"]}`, id2)
	resp, body = do(t, ts, "POST", "/api/v1/jobs/status", erpKey, postBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	items = body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("expected 1 job, got %d", len(items))
	}
	if items[0].(map[string]any)["job_id"] != id2 {
		t.Fatalf("expected job_id %s, got %v", id2, items[0].(map[string]any)["job_id"])
	}
}

func TestPanelJobHistory(t *testing.T) {
	ts := newTestServer(t, mockSpec("p1", &domain.MockCfg{State: "idle"}))
	const list = "/api/v1/jobs"
	const visible = list + "?scope=visible"
	submit := func(key, id string) string {
		resp, out := do(t, ts, "POST", list, key, fmt.Sprintf(`{"printer_id":"p1","external_id":"%s","zpl":"^XA^FDtest^FS^XZ"}`, id))
		if resp.StatusCode != 202 {
			t.Fatal(out)
		}
		return out["job_id"].(string)
	}
	erp := submit(erpKey, "ERP-123")
	submit(wmsKey, "WMS-123")
	submit(opsKey, "test")
	check := func(key, path string, status int) map[string]any {
		t.Helper()
		resp, out := do(t, ts, "GET", path, key, "")
		if resp.StatusCode != status {
			t.Fatalf("%s: got %d want %d: %v", path, resp.StatusCode, status, out)
		}
		return out
	}
	if out := check(opsKey, list, 200); out["count"] != float64(1) {
		t.Fatal("default scope changed", out)
	}
	page := check(opsKey, visible+"&limit=2", 200)
	if page["count"] != float64(2) || len(page["client_ids"].([]any)) != 3 || page["viewer_client_id"] != "ops" {
		t.Fatal(page)
	}
	submit(opsKey, "new")
	older := check(opsKey, visible+"&limit=2&before="+page["next_before"].(string), 200)
	if older["count"] != float64(1) || older["next_before"] != nil || older["items"].([]any)[0].(map[string]any)["job_id"] != erp {
		t.Fatal(older)
	}
	filtered := check(opsKey, visible+"&client_id=erp&q=erp-12&printer_id=p1", 200)
	if filtered["count"] != float64(1) || filtered["items"].([]any)[0].(map[string]any)["job_id"] != erp {
		t.Fatal(filtered)
	}
	client := check(wmsKey, visible, 200)
	if client["count"] != float64(1) || client["client_ids"] != nil || client["items"].([]any)[0].(map[string]any)["client_id"] != "wms" {
		t.Fatal("business client leaked other jobs", client)
	}
	check(wmsKey, visible+"&client_id=erp", 403)
	check(opsKey, visible+"&ids="+erp, 422)
	attempts := list + "/" + erp + "/attempts"
	check(opsKey, attempts, 404)
	check(opsKey, attempts+"?scope=visible", 200)
	check(wmsKey, attempts+"?scope=visible", 404)
	if resp, _ := do(t, ts, "POST", list+"/"+erp+"/cancel?scope=visible", opsKey, ""); resp.StatusCode != 404 {
		t.Fatalf("cross-client cancellation returned %d", resp.StatusCode)
	}
}
