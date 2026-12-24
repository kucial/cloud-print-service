package httpapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kucial/cloud-print-service/pkg/render"
)

type countingRenderer struct{ calls atomic.Int32 }

func (r *countingRenderer) Name() string { return "counting" }
func (r *countingRenderer) Render(_ context.Context, zpl string, opts render.Options) (render.Image, error) {
	r.calls.Add(1)
	if zpl == "fail" {
		return render.Image{}, errors.New("render failed")
	}
	return render.Image{
		Data: []byte("result"), Source: zpl, Format: opts.Format, Backend: r.Name(),
		ContentType: render.ContentTypeFor(opts.Format), DurationMS: 12, Font: "test", Warnings: []string{"warning"},
	}, nil
}

func TestPreviewCacheHTTP(t *testing.T) {
	r := &countingRenderer{}
	ts := newTestServerWithRenderer(t, r)
	for _, tc := range []struct {
		key, path, body string
		want            int32
	}{
		{opsKey, "/api/v1/admin/preview", `{"zpl":"x"}`, 1},
		{opsKey, "/api/v1/preview", `{"zpl":"x","paper_size":"4x6","dpi":203,"format":"png"}`, 1},
		{erpKey, "/api/v1/preview", `{"zpl":"x"}`, 2},
		{erpKey, "/api/v1/preview", `{"zpl":"x","grayscale":true}`, 3},
		{erpKey, "/api/v1/preview", `{"zpl":"x","format":"svg"}`, 4},
		{erpKey, "/api/v1/preview", `{"zpl":"x","dpi":300}`, 5},
		{erpKey, "/api/v1/preview", `{"zpl":"x","upright":true}`, 6},
		{erpKey, "/api/v1/preview", `{"zpl":"y"}`, 7},
	} {
		resp, _ := postWithKey(t, ts, tc.key, tc.path, tc.body)
		if resp.StatusCode != http.StatusOK || string(readAll(t, resp)) != "result" ||
			resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("X-Render-Font") != "test" ||
			resp.Header.Get("X-Render-Warnings") != "warning" || r.calls.Load() != tc.want {
			t.Fatalf("%s: calls=%d want %d, HTTP %d, %v", tc.body, r.calls.Load(), tc.want, resp.StatusCode, resp.Header)
		}
	}
}

func TestPreviewCacheLRUAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &countingRenderer{}
		cache := newPreviewCache(r)
		entries := func() int {
			cache.mu.Lock()
			defer cache.mu.Unlock()
			if cache.lru.Len() != len(cache.entries) || (len(cache.entries) == 0 && cache.bytes != 0) {
				t.Fatal("cache accounting mismatch")
			}
			return len(cache.entries)
		}
		get := func(i int) {
			t.Helper()
			img, err := cache.render(t.Context(), fmt.Sprint(i), render.Options{})
			if err != nil || img.Source != "" || string(img.Data) != "result" {
				t.Fatalf("result %d: %+v %v", i, img, err)
			}
		}
		for i := range previewMaxEntries {
			get(i)
		}
		time.Sleep(previewTTL - time.Second)
		get(0)
		get(previewMaxEntries)
		get(0)
		get(1)
		if r.calls.Load() != previewMaxEntries+2 || entries() != previewMaxEntries {
			t.Fatalf("LRU calls=%d entries=%d", r.calls.Load(), entries())
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if entries() != 2 {
			t.Fatalf("hits must not extend TTL: %d entries", entries())
		}
		time.Sleep(previewTTL)
		synctest.Wait()
		if entries() != 0 {
			t.Fatal("idle cache retained expired previews")
		}
		for range 2 {
			if _, err := cache.render(t.Context(), "fail", render.Options{}); err == nil {
				t.Fatal("missing render error")
			}
		}
		if entries() != 0 || r.calls.Load() != previewMaxEntries+4 {
			t.Fatal("cached a failure")
		}
	})
}

func TestPreviewCacheByteLimit(t *testing.T) {
	c := newPreviewCache(&countingRenderer{})
	c.mu.Lock()
	defer c.mu.Unlock()
	a, b := previewKey{client: "a"}, previewKey{client: "b"}
	buf := make([]byte, previewMaxBytes+1)
	c.store(a, render.Image{Data: buf[:4]})
	if cap(c.entries[a].Value.(*previewEntry).image.Data) >= len(buf) {
		t.Fatal("cache pinned the original backing array")
	}
	c.store(b, render.Image{Data: buf})
	if len(c.entries) != 1 || c.entries[a] == nil {
		t.Fatal("oversized image evicted existing entries")
	}
	c.store(b, render.Image{Data: buf[:previewMaxBytes-1]})
	if len(c.entries) != 1 || c.entries[b] == nil || c.bytes > previewMaxBytes {
		t.Fatal("byte budget exceeded")
	}
	c.remove(c.lru.Back())
}

func TestPreviewCacheConcurrentRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := blockingPreview{started: make(chan struct{}, 3), release: make(chan struct{})}
		c := newPreviewCache(b)
		run := func(ctx context.Context) <-chan error {
			done := make(chan error, 1)
			go func() { _, err := c.render(ctx, "shared", render.Options{}); done <- err }()
			return done
		}
		first := run(t.Context())
		<-b.started
		second := run(t.Context())
		ctx, cancel := context.WithCancel(t.Context())
		third := run(ctx)
		synctest.Wait()
		cancel()
		if !errors.Is(<-third, context.Canceled) {
			t.Fatal("waiting request did not cancel")
		}
		close(b.release)
		if <-first != nil || <-second != nil || len(b.started) != 0 {
			t.Fatal("identical requests did not share the render")
		}
	})
}

func TestPreviewCacheRendererReplacement(t *testing.T) {
	s := New(nil, nil, nil, nil, nil, nil, nil, 0, 4096)
	r := &countingRenderer{}
	s.SetRenderer(r)
	first := s.previews.Load()
	if _, err := first.render(t.Context(), "label", render.Options{}); err != nil {
		t.Fatal(err)
	}
	s.SetRenderer(r)
	if _, err := s.previews.Load().render(t.Context(), "label", render.Options{}); err != nil {
		t.Fatal(err)
	}
	first.mu.Lock()
	defer first.mu.Unlock()
	if r.calls.Load() != 2 || first.bytes != 0 || first.lru.Len() != 0 {
		t.Fatal("renderer replacement must invalidate cached images")
	}
}

func BenchmarkPreviewCache(b *testing.B) {
	const zpl = "^XA^FO40,40^A0N,50,50^FDSKU-12345^FS^FO40,160^BCN,120,Y,N,N^FD123456789012^FS^XZ"
	for _, cached := range []bool{false, true} {
		b.Run(fmt.Sprintf("cached=%t", cached), func(b *testing.B) {
			r := render.NewZebrash()
			draw := r.Render
			if cached {
				c := newPreviewCache(r)
				defer c.retire()
				draw = c.render
			}
			ctx := b.Context()
			if _, err := draw(ctx, zpl, render.Options{}); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := draw(ctx, zpl, render.Options{}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestPreviewDigest(t *testing.T) {
	for _, size := range []int{0, 4096, 4097, 150000} {
		label := strings.Repeat("a", size)
		if previewDigest(label) != sha256.Sum256([]byte(label)) {
			t.Fatalf("digest mismatch at %d bytes", size)
		}
	}
}
