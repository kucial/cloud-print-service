package render

import (
	"fmt"
	"image"
	"image/draw"
	"slices"

	"github.com/golang/freetype/truetype"
	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
)

// Run the font program at the printer's grid size, once per distinct glyph
// in the field. Running it at the supersampled size would fit the outlines
// to sub-dots and lose the intended stem widths at print resolution.
func (f *loadedFont) instructionFace(text string, h, n int, metrics font.Metrics) (face *textFace, err error) {
	// The legacy interpreter can panic on unsupported or malformed font data.
	// Reject the field instead of queuing a label with missing characters.
	defer func() {
		if recover() != nil {
			face = nil
			err = fmt.Errorf("font %q: invalid TrueType instruction data", f.id)
		}
	}()
	tt, err := f.instructionFont()
	if err != nil {
		return nil, fmt.Errorf("font %q: TrueType parsing: %w", f.id, err)
	}
	base := &gridFace{tt: tt, em: fixed.I(h), metrics: metrics, glyphs: make(map[rune]gridGlyph), scale: 1}
	var buf truetype.GlyphBuf
	points := 0
	for _, r := range text {
		if _, ok := base.glyphs[r]; ok {
			continue
		}
		idx := tt.Index(r)
		if idx == 0 {
			return nil, fmt.Errorf("font %q has no glyph for %U", f.id, r)
		}
		if err := buf.Load(tt, base.em, idx, font.HintingFull); err != nil {
			return nil, fmt.Errorf("font %q: TrueType hinting for %U: %w", f.id, r, err)
		}
		points += len(buf.Points)
		if points > 1<<20 {
			return nil, fmt.Errorf("font %q: too many TrueType outline points", f.id)
		}
		b := buf.Bounds
		base.glyphs[r] = gridGlyph{
			index: idx, advance: buf.AdvanceWidth,
			bounds: fixed.Rectangle26_6{Min: fixed.Point26_6{X: b.Min.X, Y: -b.Max.Y}, Max: fixed.Point26_6{X: b.Max.X, Y: -b.Min.Y}},
			points: slices.Clone(buf.Points), ends: slices.Clone(buf.Ends),
		}
	}
	face = &textFace{Face: base, ascent: metrics.Ascent.Round(), lineHeight: metrics.Height.Round()}
	if n > 1 {
		high := *base
		high.scale = fixed.Int26_6(n)
		face.high = &high
	}
	return face, nil
}

type gridGlyph struct {
	index   truetype.Index
	advance fixed.Int26_6
	bounds  fixed.Rectangle26_6
	points  []truetype.Point
	ends    []int
}

// Both sizes share immutable outlines, with separate per-field drawing buffers.
type gridFace struct {
	tt        *truetype.Font
	em, scale fixed.Int26_6
	metrics   font.Metrics
	glyphs    map[rune]gridGlyph
	rast      vector.Rasterizer
	mask      image.Alpha
}

func (f *gridFace) Close() error          { return nil }
func (f *gridFace) Metrics() font.Metrics { return f.metrics }
func (f *gridFace) Kern(a, b rune) fixed.Int26_6 {
	return fixed.I(f.tt.Kern(f.em, f.glyphs[a].index, f.glyphs[b].index).Round()) * f.scale
}
func (f *gridFace) GlyphAdvance(r rune) (fixed.Int26_6, bool) {
	g, ok := f.glyphs[r]
	return g.advance * f.scale, ok
}
func (f *gridFace) GlyphBounds(r rune) (fixed.Rectangle26_6, fixed.Int26_6, bool) {
	g, ok := f.glyphs[r]
	b := g.bounds
	b.Min.X *= f.scale
	b.Min.Y *= f.scale
	b.Max.X *= f.scale
	b.Max.Y *= f.scale
	return b, g.advance * f.scale, ok
}

func (f *gridFace) Glyph(dot fixed.Point26_6, r rune) (image.Rectangle, image.Image, image.Point, fixed.Int26_6, bool) {
	b, advance, ok := f.GlyphBounds(r)
	if !ok || b.Empty() {
		return image.Rectangle{}, nil, image.Point{}, advance, ok
	}
	b = b.Add(dot)
	dr := image.Rect(b.Min.X.Floor(), b.Min.Y.Floor(), b.Max.X.Ceil(), b.Max.Y.Ceil())
	w, h := dr.Dx(), dr.Dy()
	f.rast.Reset(w, h)
	f.rast.DrawOp = draw.Src
	g := f.glyphs[r]
	start := 0
	offset := dot.Sub(fixed.P(dr.Min.X, dr.Min.Y))
	for _, end := range g.ends {
		f.contour(g.points[start:end], offset)
		start = end
	}
	if cap(f.mask.Pix) < w*h {
		f.mask.Pix = make([]byte, w*h)
	}
	f.mask.Pix = f.mask.Pix[:w*h]
	f.mask.Rect = image.Rect(0, 0, w, h)
	f.mask.Stride = w
	f.rast.Draw(&f.mask, f.mask.Rect, image.Opaque, image.Point{})
	return dr, &f.mask, image.Point{}, advance, true
}

// TrueType contours are closed quadratic paths. Adjacent off-curve
// controls imply an on-curve midpoint, including across the closing edge.
func (f *gridFace) contour(points []truetype.Point, offset fixed.Point26_6) {
	if len(points) == 0 {
		return
	}
	xy := func(p truetype.Point) (float32, float32) {
		return float32(p.X*f.scale+offset.X) / 64, float32(offset.Y-p.Y*f.scale) / 64
	}
	first, last := points[0], points[len(points)-1]
	x, y := xy(first)
	switch {
	case first.Flags&1 != 0:
		points = points[1:]
	case last.Flags&1 != 0:
		x, y = xy(last)
		points = points[:len(points)-1]
	default:
		lx, ly := xy(last)
		x, y = (x+lx)/2, (y+ly)/2
	}
	f.rast.MoveTo(x, y)
	var cx, cy float32
	control := false
	for _, p := range points {
		px, py := xy(p)
		if p.Flags&1 == 0 {
			if control {
				f.rast.QuadTo(cx, cy, (cx+px)/2, (cy+py)/2)
			}
			cx, cy, control = px, py, true
		} else if control {
			f.rast.QuadTo(cx, cy, px, py)
			control = false
		} else {
			f.rast.LineTo(px, py)
		}
	}
	if control {
		f.rast.QuadTo(cx, cy, x, y)
	}
	f.rast.ClosePath()
}
