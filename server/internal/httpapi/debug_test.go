package httpapi

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/kucial/cloud-print-service/server/internal/domain"
)

func TestDebugSummaryAndObservability(t *testing.T) {
	spec := mockSpec("p1", &domain.MockCfg{})
	spec.Name = "Pack 1"
	spec.DeviceID1284 = "MFG:Zebra;MDL:GK888t;"
	ts := newTestServer(t, spec)

	// Non-admin must be rejected with 403.
	if res, _ := do(t, ts, "GET", "/api/v1/admin/debug/summary", wmsKey, ""); res.StatusCode != http.StatusForbidden {
		t.Fatalf("debug summary must be admin-only, got %d", res.StatusCode)
	}

	// Admin gets redacted summary + X-Request-ID echo.
	req, _ := http.NewRequest("GET", ts.URL+"/api/v1/admin/debug/summary?include_metrics=1", nil)
	req.Header.Set("Authorization", "Bearer "+opsKey)
	req.Header.Set("X-Request-ID", "trace-abc-123")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("debug summary status = %d, want 200", res.StatusCode)
	}
	if got := res.Header.Get("X-Request-ID"); got != "trace-abc-123" {
		t.Fatalf("X-Request-ID = %q, want trace-abc-123", got)
	}
	raw, _ := io.ReadAll(res.Body)
	body := string(raw)
	for _, want := range []string{`"version"`, `"runtime"`, `"store"`, `"MFG:Zebra;MDL:GK888t;"`, `"metrics"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("debug summary missing %s in: %s", want, body)
		}
	}

	// /metrics includes build info, runtime, and store gauges.
	mres, err := http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer mres.Body.Close()
	mraw, _ := io.ReadAll(mres.Body)
	mtxt := string(mraw)
	for _, want := range []string{"cps_build_info", "cps_go_goroutines", "cps_go_mem_alloc_bytes", "cps_store_jobs_total", "cps_store_size_bytes"} {
		if !strings.Contains(mtxt, want) {
			t.Fatalf("/metrics missing %s", want)
		}
	}
}

func TestRequestIDGeneratedWhenAbsent(t *testing.T) {
	ts := newTestServer(t, mockSpec("p1", &domain.MockCfg{}))
	res, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if id := res.Header.Get("X-Request-ID"); !strings.HasPrefix(id, "req_") {
		t.Fatalf("expected generated X-Request-ID with req_ prefix, got %q", id)
	}
}
