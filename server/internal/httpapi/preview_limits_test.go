package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kucial/cloud-print-service/pkg/render"
)

type blockingPreview struct {
	started chan struct{}
	release chan struct{}
}

func (b blockingPreview) Name() string { return "blocking" }
func (b blockingPreview) Render(ctx context.Context, _ string, _ render.Options) (render.Image, error) {
	b.started <- struct{}{}
	select {
	case <-b.release:
		return render.Image{ContentType: "image/png", Data: []byte("ok")}, nil
	case <-ctx.Done():
		return render.Image{}, ctx.Err()
	}
}

func TestPreviewSharedConcurrencyLimit(t *testing.T) {
	s := New(nil, nil, nil, nil, nil, nil, nil, 0, 4096)
	b := blockingPreview{started: make(chan struct{}, 2), release: make(chan struct{})}
	s.SetRenderer(b)
	request := func(path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.previewZPL(w, httptest.NewRequest("POST", path, strings.NewReader(body)))
		return w
	}
	const body = `{"zpl":"^XA^FDx^FS^XZ"}`
	done := make(chan int, 2)
	for _, req := range []struct{ path, payload string }{
		{"/api/v1/preview", body},
		{"/api/v1/admin/preview", `{"zpl":"^XA^FDy^FS^XZ"}`},
	} {
		go func() { done <- request(req.path, req.payload).Code }()
		select {
		case <-b.started:
		case code := <-done:
			t.Fatalf("preview exited early with HTTP %d", code)
		}
	}
	// Even malformed JSON must be rejected before the decoder reads it.
	busy := request("/api/v1/preview", "{")
	close(b.release)
	if busy.Code != http.StatusTooManyRequests || busy.Header().Get("Retry-After") != "1" ||
		!strings.Contains(busy.Body.String(), "preview_busy") {
		t.Fatalf("busy = %d %s", busy.Code, busy.Body)
	}
	for range 2 {
		if code := <-done; code != http.StatusOK {
			t.Fatalf("active preview = %d", code)
		}
	}
	if code := request("/api/v1/admin/preview", body).Code; code != http.StatusOK {
		t.Fatalf("slot not released: %d", code)
	}
}

func TestPreviewLimitsAfterPaperAndDPIResolution(t *testing.T) {
	ts := newTestServer(t)
	resp, out := postWithKey(t, ts, erpKey, "/api/v1/preview",
		`{"zpl":"^XA^FDx^FS^XZ","paper_size":"a4","dpi":600}`)
	if resp.StatusCode != http.StatusUnprocessableEntity || out["error"].(map[string]any)["code"] != "invalid_request" {
		t.Fatalf("large paper = %d %v", resp.StatusCode, out)
	}
}
