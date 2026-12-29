package render

import (
	"encoding/hex"
	"math/bits"
	"strings"
	"testing"

	"github.com/kucial/cloud-print-service/pkg/render/rasteropts"
)

func TestRasterSettings(t *testing.T) {
	lib := rasterLibrary(t)
	const text = "China,USA.123"
	const native = "^FO10,80^BCN,40^FD1234^FS^FO10,160^BQN,2,3^FDMA,CPS^FS^XZ"
	const zpl = "^XA^FO10,10^A@N,23,23,E:ARIAL.TTF^FD" + text + "^FS" + native
	original, err := lib.Rasterize(t.Context(), zpl)
	if err != nil {
		t.Fatal(err)
	}
	var previous string
	for _, n := range []int{1, 2, 4} {
		last := 1 << 30
		for _, threshold := range []int{60, 128, 210} {
			settings := rasteropts.Settings{Supersampling: n, Threshold: threshold, Hinting: "none"}
			graphic, _, _, err := lib.FontSampleWithSettings("arial", text, 23, settings)
			if err != nil {
				t.Fatal(err)
			}
			got, err := lib.RasterizeWithSettings(t.Context(), zpl, settings)
			if err != nil || got != "^XA^FO10,10"+graphic+native {
				t.Fatal("sample and label differ", err)
			}
			if threshold == 128 {
				if n == 1 && got != original {
					t.Fatal("default output changed")
				}
				if got == previous {
					t.Fatal("supersampling had no effect", n)
				}
				previous = got
			}
			data, err := hex.DecodeString(strings.TrimSuffix(strings.Split(graphic, ",")[4], "^FS"))
			if err != nil {
				t.Fatal(err)
			}
			ink := 0
			for _, b := range data {
				ink += bits.OnesCount8(b)
			}
			if ink == 0 || ink >= last {
				t.Fatalf("%dx threshold %d ink %d after %d", n, threshold, ink, last)
			}
			last = ink

			block, err := lib.RasterizeWithSettings(t.Context(), "^XA^FO10,10^A@N,23,18,E:ARIAL.TTF^FB301,1,0,R^FD"+text+"^FS^XZ", settings)
			rects := inkRects(t, block)
			if err != nil || len(rects) != 1 || rects[0].Max.X != 311 {
				t.Fatalf("right alignment %v: %v %v", settings, rects, err)
			}
		}
	}
}

func TestRasterHintingAndBudget(t *testing.T) {
	lib := rasterLibrary(t)
	s := rasteropts.Settings{Supersampling: 2, Threshold: 128, Hinting: "none"}
	vertical, full := false, false
	for size := 12; size <= 26; size++ {
		draw := func(hint string) string {
			s.Hinting = hint
			g, _, _, err := lib.FontSampleWithSettings("arial", "China,USA.123", size, s)
			if err != nil {
				t.Fatal(err)
			}
			return g
		}
		s.Hinting = "vertical"
		vf, err := lib.byID["arial"].rasterFace("A", size, size, s)
		if err != nil {
			t.Fatal(err)
		}
		s.Hinting = "full"
		ff, err := lib.byID["arial"].rasterFace("A", size, size, s)
		if err != nil {
			t.Fatal(err)
		}
		if vf.ascent != ff.ascent || vf.lineHeight != ff.lineHeight {
			t.Fatal("inconsistent vertical metrics", size)
		}
		vf.Close()
		ff.Close()
		v := draw("vertical")
		vertical = vertical || v != draw("none")
		full = full || v != draw("full")
	}
	if !vertical || !full {
		t.Fatal("missing metric rounding", vertical, full)
	}
	s.Supersampling = 4
	if _, _, _, err := lib.FontSampleWithSettings("arial", "China,USA.123", 512, s); err == nil || !strings.Contains(err.Error(), "pixel budget") {
		t.Fatal("supersampled area was not charged", err)
	}
}
