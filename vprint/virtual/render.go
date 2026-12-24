package virtual

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/kucial/cloud-print-service/pkg/render"
)

// RenderOpts configures label previews.
type RenderOpts struct {
	// Backend selects the renderer: auto|zebrash|labelize (see render.Pick).
	Backend string
	// LabelizeURL enables the optional labelize microservice backend.
	LabelizeURL string
	// Dir writes each rendered label as <dir>/<id>_NNNN.png. Empty = memory only.
	Dir string
	// Options override label geometry (mm, dpmm, grayscale).
	Options render.Options
	// Timeout bounds one render; rendering never delays the print itself.
	Timeout time.Duration
}

// EnableRendering turns on ZPL -> image previews for received labels.
func (p *Printer) EnableRendering(ctx context.Context, o RenderOpts) error {
	if o.Timeout <= 0 {
		o.Timeout = 8 * time.Second
	}
	r, err := render.Pick(o.Backend, o.LabelizeURL)
	if err != nil {
		return err
	}
	o.Options = o.Options.WithDefaults()
	if o.Dir != "" {
		if err := os.MkdirAll(o.Dir, 0o755); err != nil {
			return fmt.Errorf("render dir: %w", err)
		}
	}
	p.mu.Lock()
	if !p.renderOn {
		p.renderNext = len(p.labels)
	}
	p.renderer = r
	p.renderOn = true
	p.renderDir = o.Dir
	p.renderSize = o.Options
	p.renderTimeout = o.Timeout
	p.mu.Unlock()
	return nil
}

// DisableRendering stops producing previews; existing ones stay browsable.
func (p *Printer) DisableRendering() {
	p.mu.Lock()
	p.renderOn = false
	p.mu.Unlock()
}

// RendererName reports the active backend ("none" when disabled).
func (p *Printer) RendererName() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.renderOn || p.renderer == nil {
		return "none"
	}
	return p.renderer.Name()
}

const (
	maxGalleryImages = 100
	maxGalleryBytes  = 16 << 20
)

// Image returns the encoded preview. Saved images remain available on disk
// even after eviction. Never hold the printer lock during file reads.
func (p *Printer) Image(index int) ([]byte, string, bool) {
	p.mu.Lock()
	pos, ok := slices.BinarySearchFunc(p.labels, index, func(l Label, i int) int { return cmp.Compare(l.Index, i) })
	if !ok || p.labels[pos].Image == nil || !p.labels[pos].Image.Available {
		p.mu.Unlock()
		return nil, "", false
	}
	pv := p.labels[pos].Image
	data := p.images[index]
	p.mu.Unlock()
	if data == nil {
		file, err := os.Open(pv.File)
		if err != nil {
			return nil, "", false
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() != int64(pv.Bytes) {
			return nil, "", false
		}
		data = make([]byte, pv.Bytes)
		if _, err := io.ReadFull(file, data); err != nil {
			return nil, "", false
		}
	}
	return data, render.ContentTypeFor(pv.Format), true
}

// One worker walks the existing label history, keeping bursts off the print
// path without spawning a renderer or copying ZPL for each queued label.
func (p *Printer) renderPending() {
	defer p.wg.Done()
	p.mu.Lock()
	for p.renderOn && !p.closed && p.renderNext < len(p.labels) {
		pos, epoch := p.renderNext, p.renderEpoch
		p.renderNext++
		label := p.labels[pos]
		r, opts, dir := p.renderer, p.renderSize, p.renderDir
		var stem string
		if dir != "" {
			stem = p.renderNameLocked()
		}
		ctx, cancel := context.WithTimeout(context.Background(), p.renderTimeout)
		p.renderCancel = cancel
		p.mu.Unlock()

		img, err := r.Render(ctx, label.ZPL, opts)
		cancel()
		pv := &Preview{Format: opts.Format}
		if err != nil {
			pv.Error = err.Error()
		} else {
			pv.Available = true
			pv.Format = img.Format
			pv.Backend = img.Backend
			pv.WidthDots, pv.HeightDots = img.WidthDots, img.HeightDots
			pv.DurationMS, pv.Bytes = img.DurationMS, len(img.Data)
			pv.Warnings = img.Warnings
			if dir != "" {
				name := filepath.Join(dir, fmt.Sprintf("%s_%04d.%s", stem, label.Index, img.Format))
				p.mu.Lock()
				current := epoch == p.renderEpoch
				p.mu.Unlock()
				if current && os.WriteFile(name, img.Data, 0o644) == nil {
					pv.File = name
				}
			}
			// Compact the buffer outside the printer lock.
			if len(img.Data) <= maxGalleryBytes && cap(img.Data) > len(img.Data) {
				buf := make([]byte, len(img.Data))
				copy(buf, img.Data)
				img.Data = buf
			}
		}
		p.mu.Lock()
		p.renderCancel = nil
		if epoch != p.renderEpoch {
			continue // Reset may already have reused this label index.
		}
		p.labels[pos].Image = pv
		if err == nil {
			p.keepImage(pos, img.Data)
		}
	}
	p.rendering = false
	p.mu.Unlock()
}

// keepImage runs under p.mu. Positions, unlike label indices, are contiguous
// even when one ZPL format prints multiple copies.
func (p *Printer) keepImage(pos int, data []byte) {
	if len(data) > maxGalleryBytes {
		p.evictImage(pos)
		return
	}
	for len(p.imageOrder) >= maxGalleryImages || p.imageBytes+len(data) > maxGalleryBytes {
		p.evictImage(p.imageOrder[0])
		p.imageOrder = p.imageOrder[1:]
	}
	if p.images == nil {
		p.images = make(map[int][]byte)
	}
	p.images[p.labels[pos].Index] = data
	p.imageOrder = append(p.imageOrder, pos)
	p.imageBytes += len(data)
}

func (p *Printer) evictImage(pos int) {
	label := &p.labels[pos]
	p.imageBytes -= len(p.images[label.Index])
	delete(p.images, label.Index)
	if label.Image.File == "" {
		// Snapshots can still point at the old Preview. Replace it atomically.
		label.Image = &Preview{Format: label.Image.Format, Error: "Preview evicted from memory"}
	}
}

// renderNameLocked is the filesystem-friendly stem for rendered filenames: the printer id
// when we have one (a bind address like "::" is useless as a name).
func (p *Printer) renderNameLocked() string {
	if name := sanitize(p.renderSize.Label); name != "" {
		return name
	}
	if p.ID != "" {
		return sanitize(p.ID)
	}
	h, _, err := net.SplitHostPort(p.addr)
	if err != nil || h == "" {
		return "printer"
	}
	return sanitize(h)
}

func sanitize(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '.':
			out = append(out, c)
		default:
			out = append(out, '_')
		}
	}
	return string(out)
}
