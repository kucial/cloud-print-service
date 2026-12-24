package virtual

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kucial/cloud-print-service/pkg/render"
)

type galleryRenderer func(context.Context, string) []byte

func (galleryRenderer) Name() string { return "test" }
func (f galleryRenderer) Render(ctx context.Context, zpl string, _ render.Options) (render.Image, error) {
	return render.Image{Data: f(ctx, zpl), Format: "png", Backend: f.Name()}, nil
}

func galleryPrinter(t *testing.T, dir string, f galleryRenderer) *Printer {
	t.Helper()
	p := New("test", Opts{PrintDuration: time.Millisecond})
	if err := p.EnableRendering(t.Context(), RenderOpts{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	p.renderer = f
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestGalleryImageLimit(t *testing.T) {
	for _, disk := range []bool{false, true} {
		t.Run(fmt.Sprintf("disk=%t", disk), func(t *testing.T) {
			dir := ""
			if disk {
				dir = t.TempDir()
			}
			p := galleryPrinter(t, dir, func(_ context.Context, s string) []byte { return []byte(s) })
			const first = "^XA^PQ3^FDfirst^FS^XZ"
			p.recordLabel(first)
			p.wg.Wait()
			before := p.Snapshot()
			for i := range maxGalleryImages {
				p.recordLabel(fmt.Sprintf("^XA^FD%d^FS^XZ", i))
			}
			p.wg.Wait()
			if len(p.images) != maxGalleryImages || p.images[3] != nil || p.LabelCount() != maxGalleryImages+3 {
				t.Fatal("gallery limit or label count incorrect")
			}
			if !before.LabelList[0].Image.Available || p.Labels()[0].Image.Available != disk {
				t.Fatal("incorrect availability in snapshots")
			}
			data, ct, ok := p.Image(3)
			if ok != disk || disk && (string(data) != first || ct != "image/png") {
				t.Fatal("evicted preview or disk fallback incorrect")
			}
			if _, _, ok := p.Image(maxGalleryImages + 3); !ok {
				t.Fatal("newest image missing")
			}
			p.Reset()
			if _, _, ok := p.Image(3); ok || p.imageBytes != 0 || len(p.images) != 0 || len(p.imageOrder) != 0 {
				t.Fatal("reset left images accessible")
			}
		})
	}
}

func TestGalleryByteLimit(t *testing.T) {
	p := New("test", Opts{})
	buf := make([]byte, maxGalleryBytes+1)
	for i, size := range []int{4, maxGalleryBytes, maxGalleryBytes + 1} {
		p.labels = append(p.labels, Label{Index: i + 1, Image: &Preview{Available: true}})
		p.keepImage(i, buf[:size])
		if p.imageBytes > maxGalleryBytes {
			t.Fatal("gallery byte budget exceeded")
		}
	}
	if len(p.images) != 1 || len(p.images[2]) != maxGalleryBytes || p.labels[0].Image.Available || p.labels[2].Image.Available {
		t.Fatal("oversized image displaced a valid preview")
	}
}

func TestGalleryResetDuringRender(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	p := galleryPrinter(t, "", func(ctx context.Context, s string) []byte {
		if s == "old" {
			close(started)
			<-release
		}
		return []byte(s)
	})
	p.recordLabel("old")
	<-started
	p.recordLabel("queued")
	p.Reset()
	p.recordLabel("new")
	close(release)
	p.wg.Wait()
	data, _, ok := p.Image(1)
	if !ok || string(data) != "new" || len(p.images) != 1 || p.imageBytes != 3 || p.LabelCount() != 1 {
		t.Fatalf("stale preview after reset: %q, bytes=%d", data, p.imageBytes)
	}
}
