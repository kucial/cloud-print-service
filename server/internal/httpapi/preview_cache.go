package httpapi

import (
	"container/list"
	"context"
	"crypto/sha256"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kucial/cloud-print-service/pkg/render"
)

const (
	previewMaxEntries = 100
	previewMaxBytes   = 16 << 20
	previewTTL        = 5 * time.Minute
)

// One cache per configured renderer. Replacing the renderer or font library
// starts a new namespace. Keys never hold the submitted ZPL or bearer token.
type previewKey struct {
	client, role string
	digest       [sha256.Size]byte
	opts         render.Options
}

type previewEntry struct {
	key     previewKey
	image   render.Image
	size    int
	expires time.Time
	timer   *time.Timer
}

type previewCall struct {
	done     chan struct{}
	img      render.Image
	err      error
	canceled bool
}

type previewCache struct {
	renderer render.Renderer
	mu       sync.Mutex
	entries  map[previewKey]*list.Element
	lru      list.List
	bytes    int
	pending  map[previewKey]*previewCall
}

func newPreviewCache(r render.Renderer) *previewCache {
	return &previewCache{
		renderer: r,
		entries:  make(map[previewKey]*list.Element),
		pending:  make(map[previewKey]*previewCall),
	}
}

// Release old entries and timers immediately on renderer replacement.
// An in-flight request can finish, but cannot repopulate this cache.
func (c *previewCache) retire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, elem := range c.entries {
		c.remove(elem)
	}
	c.entries = nil
}

// Avoid allocating a second full copy of labels with inline graphics or fonts.
func previewDigest(zpl string) [sha256.Size]byte {
	const chunk = 4096
	if len(zpl) <= chunk {
		return sha256.Sum256([]byte(zpl))
	}
	h := sha256.New()
	var buf [chunk]byte
	for len(zpl) > 0 {
		n := copy(buf[:], zpl)
		h.Write(buf[:n])
		zpl = zpl[n:]
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum
}

func (c *previewCache) render(ctx context.Context, zpl string, opts render.Options) (render.Image, error) {
	client := ClientFrom(ctx)
	opts = opts.WithDefaults()
	key := previewKey{client.ID, client.Role, previewDigest(zpl), opts}
	for {
		if err := ctx.Err(); err != nil {
			return render.Image{}, err
		}
		c.mu.Lock()
		if elem := c.entries[key]; elem != nil {
			entry := elem.Value.(*previewEntry)
			if time.Now().Before(entry.expires) {
				c.lru.MoveToFront(elem)
				img := entry.image
				c.mu.Unlock()
				img.DurationMS = 0
				return img, nil
			}
			c.remove(elem)
		}
		if call := c.pending[key]; call != nil {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return render.Image{}, ctx.Err()
			case <-call.done:
				// A canceled owner must not cancel an independent caller.
				if call.canceled {
					continue
				}
				return call.img, call.err
			}
		}
		call := &previewCall{done: make(chan struct{}), canceled: true}
		c.pending[key] = call
		c.mu.Unlock()

		return c.run(ctx, key, call, zpl)
	}
}

func (c *previewCache) run(ctx context.Context, key previewKey, call *previewCall, zpl string) (render.Image, error) {
	// Always release waiters, even if a renderer panics and net/http
	// recovers the request. Only the owning request can cancel its render.
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.pending, key)
		close(call.done)
		if c.entries != nil && !call.canceled && call.err == nil {
			c.store(key, call.img)
		}
	}()
	img, err := c.renderer.Render(ctx, zpl, key.opts)
	if err := ctx.Err(); err != nil {
		return render.Image{}, err
	}
	if err == nil && !render.HasFontLibrary(c.renderer) {
		if fw := render.UnregisteredFontWarnings(zpl); len(fw) > 0 {
			img.Warnings = append(fw, img.Warnings...)
		}
	}
	img.Source = ""
	call.img, call.err, call.canceled = img, err, false
	return img, err
}

// store and remove run under mu. Keep only the encoded result and response
// metadata. A short slice can otherwise pin a much larger renderer buffer.
func (c *previewCache) store(key previewKey, img render.Image) {
	size := len(img.Data) + len(img.Font) + len(img.Backend) + len(img.ContentType) +
		len(img.Format) + len(key.opts.Format) + len(key.client) + len(key.role)
	for _, warning := range img.Warnings {
		size += len(warning) + 16
	}
	if len(img.Data) == 0 || size > previewMaxBytes {
		return
	}
	for c.lru.Len() >= previewMaxEntries || c.bytes+size > previewMaxBytes {
		c.remove(c.lru.Back())
	}
	data := make([]byte, len(img.Data))
	copy(data, img.Data)
	img.Data = data
	img.Warnings = slices.Clone(img.Warnings)
	for i, warning := range img.Warnings {
		img.Warnings[i] = strings.Clone(warning)
	}
	entry := &previewEntry{key: key, image: img, size: size, expires: time.Now().Add(previewTTL)}
	elem := c.lru.PushFront(entry)
	c.entries[key] = elem
	c.bytes += size
	// Expire even on idle servers. A timer racing eviction must not evict
	// a newer render under the same key.
	entry.timer = time.AfterFunc(previewTTL, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.entries[key] == elem {
			c.remove(elem)
		}
	})
}

func (c *previewCache) remove(elem *list.Element) {
	entry := elem.Value.(*previewEntry)
	entry.timer.Stop()
	c.bytes -= entry.size
	delete(c.entries, entry.key)
	c.lru.Remove(elem)
}
