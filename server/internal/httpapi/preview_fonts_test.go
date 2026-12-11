package httpapi

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/goregular"

	"github.com/kucial/cloud-print-service/pkg/render"
	"github.com/kucial/cloud-print-service/server/internal/fleet"
	"github.com/kucial/cloud-print-service/server/internal/job"
	"github.com/kucial/cloud-print-service/server/internal/observ"
	"github.com/kucial/cloud-print-service/server/internal/store"
	"github.com/kucial/cloud-print-service/server/internal/token"
)

func newTestServerWithRenderer(t *testing.T, r render.Renderer) *httpServer {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := observ.NewBus()
	met := observ.NewMetrics()
	mgr, err := fleet.NewManager(nil, log, b, fleet.ManagerOpts{PollInterval: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	st := store.NewMemoryStore()
	svc := job.NewService(job.Config{
		QueueSize: 10, MaxAttempts: 1, ConfirmTimeout: 100 * time.Millisecond, TrackTimeout: 2 * time.Second,
		MaxPayloadSize: 4096,
	}, st, mgr, b, log, met)
	t.Cleanup(svc.Stop)
	if err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	tok := token.NewService(token.NewMemoryStore(), time.Hour)
	auth := NewAuth(map[string]KeySpec{
		erpKey: {ClientID: "erp", Role: "client"},
		opsKey: {ClientID: "ops", Role: "admin"},
	}, tok, 0, 0, met)
	s := New(mgr, svc, b, auth, tok, log, met, 50, 4096)
	if r != nil {
		s.SetRenderer(r)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func TestPreviewServerFontLoadingOver3MB(t *testing.T) {
	// Pad the regular font past 3 MB to prove >3 MB fonts work end-to-end over HTTP.
	largeTTF := make([]byte, 4*1024*1024+1024)
	copy(largeTTF, goregular.TTF)
	largePath := filepath.Join(t.TempDir(), "NotoSansCJKsc-Regular.ttf")
	if err := os.WriteFile(largePath, largeTTF, 0o600); err != nil {
		t.Fatal(err)
	}
	boldPath := filepath.Join(t.TempDir(), "GoBold.ttf")
	if err := os.WriteFile(boldPath, gobold.TTF, 0o600); err != nil {
		t.Fatal(err)
	}

	lib, err := render.NewFontLibrary([]render.FontSpec{
		{
			ID:           "noto-sans-cjk-sc",
			Label:        "Noto Sans CJK SC",
			Path:         largePath,
			PrinterNames: []string{"E:NOTOSANS.TTF"},
		},
		{
			ID:           "go-bold",
			Label:        "Go Bold",
			Path:         boldPath,
			PrinterNames: []string{"E:BOLD.TTF"},
		},
	}, "noto-sans-cjk-sc")
	if err != nil {
		t.Fatalf("NewFontLibrary: %v", err)
	}

	ts := newTestServerWithRenderer(t, render.WithFonts(render.NewZebrash(), lib))

	// 1. Matches ^CW printer font name against printer_names (>3 MB font).
	resp, _ := postWithKey(t, ts, erpKey, "/api/v1/preview",
		`{"zpl":"^XA^CW1,E:NOTOSANS.TTF^FO20,20^A1N,30,30^FDhello^FS^XZ","width_mm":50,"height_mm":30,"dpmm":8}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("matched preview = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Render-Font"); got != "noto-sans-cjk-sc" {
		t.Errorf("X-Render-Font = %q, want noto-sans-cjk-sc", got)
	}
	body := readAll(t, resp)
	if len(body) < 100 || !strings.HasPrefix(string(body[:4]), "\x89PNG") {
		t.Error("preview body is not a PNG")
	}

	// 2. Unmatched ^CW falls back to default_font and emits a warning.
	resp, _ = postWithKey(t, ts, erpKey, "/api/v1/preview",
		`{"zpl":"^XA^CW1,E:UNKNOWN.TTF^FO20,20^A1N,30,30^FDhello^FS^XZ","width_mm":50,"height_mm":30,"dpmm":8}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("fallback preview = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Render-Font"); got != "noto-sans-cjk-sc" {
		t.Errorf("X-Render-Font = %q, want noto-sans-cjk-sc", got)
	}
	if w := resp.Header.Get("X-Render-Warnings"); !strings.Contains(w, "E:UNKNOWN.TTF") {
		t.Errorf("X-Render-Warnings = %q, want mention of E:UNKNOWN.TTF", w)
	}
	_ = readAll(t, resp)

	// 3. Multiple custom fonts on one label resolve independently with no warnings.
	resp, _ = postWithKey(t, ts, erpKey, "/api/v1/preview",
		`{"zpl":"^XA^CW1,E:NOTOSANS.TTF^CW2,E:BOLD.TTF^FO20,20^A1N,30,30^FDone^FS^FO20,60^A2N,30,30^FDtwo^FS^XZ","width_mm":50,"height_mm":30,"dpmm":8}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("multi-font preview = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Render-Font"); got != "noto-sans-cjk-sc,go-bold" {
		t.Errorf("X-Render-Font = %q, want noto-sans-cjk-sc,go-bold", got)
	}
	if w := resp.Header.Get("X-Render-Warnings"); w != "" {
		t.Errorf("X-Render-Warnings = %q, want empty", w)
	}
	_ = readAll(t, resp)

	// 4. Renderer with no fonts registered warns when ZPL references an unregistered ^CW font.
	noFonts := newTestServerWithRenderer(t, render.NewZebrash())
	resp, _ = postWithKey(t, noFonts, erpKey, "/api/v1/preview",
		`{"zpl":"^XA^CW1,E:MISSING.TTF^FO20,20^A1N,30,30^FDhello^FS^XZ","width_mm":50,"height_mm":30,"dpmm":8}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("no-fonts preview = %d, want 200", resp.StatusCode)
	}
	if w := resp.Header.Get("X-Render-Warnings"); !strings.Contains(w, "E:MISSING.TTF") {
		t.Errorf("X-Render-Warnings = %q, want mention of E:MISSING.TTF", w)
	}
	_ = readAll(t, resp)
}
