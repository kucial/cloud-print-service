package render

import (
	"errors"
	"strings"
	"testing"

	"github.com/golang/freetype/truetype"
	"github.com/kucial/cloud-print-service/pkg/render/rasteropts"
	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
)

// The Go Regular test font contains hint programs. A change to Y coordinates
// within a glyph distinguishes instruction execution from spacing changes.
func TestTrueTypeGrid(t *testing.T) {
	f := rasterLibrary(t).byID["arial"]
	tt, err := f.instructionFont()
	if err != nil {
		t.Fatal(err)
	}
	var plain, hinted truetype.GlyphBuf
	for buf, hint := range map[*truetype.GlyphBuf]font.Hinting{&plain: font.HintingNone, &hinted: font.HintingFull} {
		if err := buf.Load(tt, fixed.I(28), tt.Index('h'), hint); err != nil {
			t.Fatal(err)
		}
	}
	if plain.Points[1].Y == hinted.Points[1].Y {
		t.Fatal("test glyph has no vertical hint")
	}
	for _, n := range []int{1, 2, 4} {
		opts := rasteropts.Settings{Supersampling: n, Threshold: 110, Hinting: "truetype"}
		face, err := f.rasterFace("hh", 28, 28, opts)
		if err != nil {
			t.Fatal(err)
		}
		g := face.Face.(*gridFace).glyphs['h']
		if g.points[1].Y != hinted.Points[1].Y || g.advance != hinted.AdvanceWidth {
			t.Fatal("expected hinted outline and advance", n)
		}
		if n > 1 {
			high := face.high.(*gridFace)
			_, advance, ok := high.GlyphBounds('h')
			if !ok || high.glyphs['h'].points[1].Y != g.points[1].Y || advance != fixed.Int26_6(n)*g.advance {
				t.Fatal("hinting changed with supersampling", n)
			}
		}
		face.Close()
	}
}

func TestTrueTypeRasterize(t *testing.T) {
	lib := rasterLibrary(t)
	const native = "^FO10,180^BCN,40^FD1234^FS^FO300,30^A@N,28,28,E:OTHER.TTF^FDNative^FS^XZ"
	const label = "^XA^CI28^FO10,20^A@N,28,28,E:ARIAL.TTF^FB210,2,0,R^FDChina,USA.123 Café^FS" + native
	for _, n := range []int{1, 2, 4} {
		s := rasteropts.Settings{Supersampling: n, Threshold: 110, Hinting: "truetype"}
		got, err := lib.RasterizeWithSettings(t.Context(), label, s)
		if err != nil || !strings.HasSuffix(got, native) {
			t.Fatal("unexpected label", err)
		}
		rects := inkRects(t, got)
		if len(rects) != 2 || rects[0].Max.X != 220 || rects[1].Max.X != 220 || rects[0].Max.Y >= rects[1].Min.Y {
			t.Fatal(n, rects)
		}
		sample, w, h, err := lib.FontSampleWithSettings("arial", "China,USA.123", 28, s)
		if err != nil || w <= 0 || h <= 0 {
			t.Fatal("sample", n, err)
		}
		// ^FB trims bearings, so compare the visible dots before byte padding.
		ref := inkRects(t, "^FO0,0"+sample)
		if len(ref) != 1 || ref[0].Size() != rects[0].Size() {
			t.Fatal("unexpected first line", n, ref, rects)
		}
	}
}

func TestTrueTypeErrors(t *testing.T) {
	lib := rasterLibrary(t)
	s := rasteropts.Settings{Supersampling: 1, Threshold: 128, Hinting: "truetype"}
	const label = "^XA^FO10,20^A@N,28,28,E:ARIAL.TTF^FDChina^FS^XZ"
	if _, _, _, err := lib.FontSampleWithSettings("arial", "\U0010FFFF", 28, s); err == nil {
		t.Fatal("accepted missing glyph")
	}
	if _, _, _, err := lib.FontSampleWithSettings("arial", "China,USA.123", 1024, rasteropts.Settings{Supersampling: 4, Threshold: 128, Hinting: "truetype"}); err == nil || !strings.Contains(err.Error(), "pixel budget") {
		t.Fatal("oversized mask", err)
	}
	for _, load := range []func() (*truetype.Font, error){
		func() (*truetype.Font, error) { return nil, errors.New("unsupported") },
		func() (*truetype.Font, error) { panic("malformed") },
	} {
		lib.byID["arial"].instructionFont = load
		if out, err := lib.RasterizeWithSettings(t.Context(), label, s); err == nil || out != "" {
			t.Fatal("invalid font accepted")
		}
		if _, err := lib.Rasterize(t.Context(), label); err != nil {
			t.Fatal("ordinary rasterization broke", err)
		}
	}
}
