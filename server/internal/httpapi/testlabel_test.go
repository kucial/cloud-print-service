package httpapi

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kucial/cloud-print-service/pkg/render"
	"github.com/kucial/cloud-print-service/server/internal/fleet"
)

// The alignment label must fit the media exactly and render cleanly. Set
// CPS_TESTLABEL_PNG=/path.png to look at it.
func TestAlignmentLabelRendersAtMediaSize(t *testing.T) {
	for _, g := range []testLabelGeometry{
		{WidthMM: 60, HeightMM: 40, DPMM: 8, Source: "declared"},
		{WidthMM: 101.6, HeightMM: 152.4, DPMM: 12, Source: "default"},
	} {
		zpl := testLabelZPL("GK888t (USB)", "mac-usb-19J152400112", g, testLabelCJK{Font: "E:SIMSUN.FNT",
			Setup: "^CW1,E:SIMSUN.FNT^CI28^SEE:GB18030.DAT"}, time.Date(2026, 10, 12, 23, 0, 0, 0, time.UTC))
		if !strings.Contains(zpl, "^BQN,2,") || !strings.Contains(zpl, "^BCN,") {
			t.Fatalf("no QR code or barcode: %s", zpl)
		}
		if !strings.Contains(zpl, "^FDCPS offset (mm)  X+0  Y+0^FS") {
			t.Fatal("the alignment label must show zero offsets too")
		}
		if !strings.Contains(zpl, "^CW1,E:SIMSUN.FNT^CI28^SEE:GB18030.DAT") || !strings.Contains(zpl, "中文") {
			t.Fatalf("no CJK line: %s", zpl)
		}
		if len(zpl) > 4096 {
			t.Fatalf("%gx%g: test label is %d bytes; keep it small enough for tight payload limits", g.WidthMM, g.HeightMM, len(zpl))
		}
		if !strings.Contains(zpl, "^GB") || !strings.HasPrefix(zpl, "^XA") || !strings.HasSuffix(zpl, "^XZ") {
			t.Fatalf("not a bordered label: %s", zpl)
		}
		img, err := render.NewZebrash().Render(context.Background(), zpl, render.Options{
			WidthMM: g.WidthMM, HeightMM: g.HeightMM, DPMM: int(g.DPMM), Upright: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		wantW, wantH := int(g.WidthMM*g.DPMM+0.5), int(g.HeightMM*g.DPMM+0.5)
		near := func(a, b int) bool { return a-b <= 1 && b-a <= 1 } // renderer truncates, we round
		if !near(img.WidthDots, wantW) || !near(img.HeightDots, wantH) {
			t.Fatalf("%gx%g: rendered %dx%d dots, want %dx%d", g.WidthMM, g.HeightMM, img.WidthDots, img.HeightDots, wantW, wantH)
		}
		if p := os.Getenv("CPS_TESTLABEL_PNG"); p != "" && g.WidthMM == 60 {
			_ = os.WriteFile(p, img.Data, 0o644)
		}
	}
}

func TestAlignmentLabelShowsAppliedOffsets(t *testing.T) {
	s, svc, _ := queueHarness(t)
	p := mockSpec("offset", nil)
	p.MediaWidthMM, p.MediaHeightMM, p.DPMM = 64, 47, 12
	p.OffsetXMM, p.OffsetYMM = -1.5, 0.5
	if err := s.mgr.Registry().Upsert(fleet.SourceConfig, "", p); err != nil {
		t.Fatal(err)
	}
	if err := s.mgr.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	resp, out := do(t, ts, "POST", "/api/v1/printers/offset/test", opsKey, "")
	if resp.StatusCode != 202 {
		t.Fatal(out)
	}
	j, err := svc.Get(t.Context(), "ops", out["job_id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(j.Payload, "^FDCPS offset (mm)  X-1.5  Y+0.5^FS") {
		t.Error("missing configured CPS offsets")
	}
	// The horizontal arm starts at (348,282) before the (-18,+6) dot shift.
	if !strings.Contains(j.Payload, "^FO330,288^GB72,1,2^FS") {
		t.Error("crosshair did not shift by the printed offsets exactly once")
	}
}

func TestAlignmentLabelIgnoresPriorBarcodeHeight(t *testing.T) {
	g := testLabelGeometry{WidthMM: 64, HeightMM: 47, DPMM: 300 / 25.4, Source: "declared"}
	zpl := testLabelZPL("ZDesigner 105SL 300DPI", "win-usb-19J152400112", g,
		testLabelCJK{Note: "font list unavailable"}, time.Date(2026, 12, 28, 3, 51, 20, 0, time.UTC))
	// A 29-module QR at five dots per module shares the barcode's centre
	// at x=576.5. Reducing it must leave the bars at their original height.
	if !strings.Contains(zpl, "^FO504,50^BQN,2,5") || !strings.Contains(zpl, "^FO458,255^BCN,") {
		t.Fatal("expected a 145-dot QR centred over the stationary barcode")
	}
	renderLabel := func(label string) []byte {
		t.Helper()
		img, err := render.NewZebrash().Render(t.Context(), label, render.Options{
			WidthMM: g.WidthMM, HeightMM: g.HeightMM, DPMM: 12, Upright: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return img.Data
	}
	// Seed the virtual printer with a tall barcode default. Without a reset
	// this moves the QR down 160 dots from its ^FO, into the Code 128 bars.
	seeded := strings.Replace(zpl, "^XA", "^XA^BY3,3,160", 1)
	if !bytes.Equal(renderLabel(zpl), renderLabel(seeded)) {
		t.Fatal("prior ^BY height changed the alignment label")
	}
}

func TestAlignmentLabelCode128QuietZones(t *testing.T) {
	for _, tc := range []struct{ width, height, dpmm, module int }{
		{64, 47, 12, 3},
		{60, 40, 8, 2},
		{50, 30, 8, 1},
		{32, 30, 8, 0},
	} {
		g := testLabelGeometry{WidthMM: float64(tc.width), HeightMM: float64(tc.height), DPMM: float64(tc.dpmm)}
		now := time.Date(2026, 12, 28, 5, 39, 57, 0, time.UTC)
		zpl := testLabelZPL("ZDesigner 105SL", "win-usb-19J152400112", g, testLabelCJK{}, now)
		before, _, ok := strings.Cut(zpl, "^BCN,")
		if tc.module == 0 {
			if ok || !strings.Contains(zpl, "^BQN,") {
				t.Fatal("too narrow for Code 128 quiet zones: expected only the QR code")
			}
			continue
		}
		var x, y, height int
		if !ok {
			t.Fatalf("%d mm: missing Code 128 with %d-dot modules", tc.width, tc.module)
		}
		if _, err := fmt.Sscanf(zpl[strings.LastIndex(before, "^FO"):], "^FO%d,%d^BCN,%d", &x, &y, &height); err != nil {
			t.Fatal(err)
		}
		// The preview automatically packs digit pairs even when a printer
		// doesn't. Require an explicit start C and a separate caption.
		field := fmt.Sprintf("^BY%d,3,10^FO%d,%d^BCN,%d,N,N,N,N^FD>;12280539^FS", tc.module, x, y, height)
		if !strings.Contains(zpl, field) || !strings.Contains(zpl, "^FD12280539^FS") {
			t.Fatalf("%d mm: expected explicit Code 128 C and matching digits", tc.width)
		}
		img, err := render.NewZebrash().Render(t.Context(), zpl, render.Options{
			WidthMM: g.WidthMM, HeightMM: g.HeightMM, DPMM: tc.dpmm, Upright: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		label, err := png.Decode(bytes.NewReader(img.Data))
		if err != nil {
			t.Fatal(err)
		}
		// Check every scan line from the first and last bar out to 10 modules.
		for row := y; row < y+height; row++ {
			for i := 0; i <= 10*tc.module; i++ {
				for _, col := range []int{x - i, x + 79*tc.module - 1 + i} {
					r, _, _, _ := label.At(col, row).RGBA()
					if (r == 0) != (i == 0) {
						t.Fatalf("%d mm: unexpected ink or missing bar at (%d,%d), %d dots from edge", tc.width, col, row, i)
					}
				}
			}
		}
		if tc.width == 64 {
			// The 105SL printed its default interpretation line over font G.
			// The longer sample puts font E first below the barcode.
			ocrField := regexp.MustCompile(`\^FO\d+,(\d+)\^AEN,`).FindStringSubmatch(zpl)
			var sampleY int
			if ocrField == nil {
				t.Fatal("missing OCR sample below the barcode")
			}
			if _, err := fmt.Sscanf(ocrField[1], "%d", &sampleY); err != nil {
				t.Fatal(err)
			}
			first, last := label.Bounds().Max.X, -1
			for row := y + height; row < sampleY; row++ {
				for col := x; col < x+79*tc.module; col++ {
					if r, _, _, _ := label.At(col, row).RGBA(); r == 0 {
						if row >= sampleY-tc.dpmm {
							t.Fatalf("caption too close to font samples at (%d,%d)", col, row)
						}
						first, last = min(first, col), max(last, col)
					}
				}
			}
			center := x + 79*tc.module/2
			if mid := (first + last) / 2; first >= last || mid < center-2 || mid > center+2 {
				t.Errorf("missing or off-center caption: ink spans %d..%d", first, last)
			}
		}
	}
}

func TestAlignmentLabelBuiltInFonts(t *testing.T) {
	sample := regexp.MustCompile(`\^A([0-9A-Z])N,\d+,\d+\^FDChina,USA\.123\^FS`)
	for _, tc := range []struct {
		g    testLabelGeometry
		cjk  testLabelCJK
		want string
	}{
		{testLabelGeometry{WidthMM: 64, HeightMM: 47, DPMM: 300 / 25.4}, testLabelCJK{Note: "font list unavailable"}, "0ABCDEFHG"},
		{testLabelGeometry{WidthMM: 64, HeightMM: 47, DPMM: 300 / 25.4}, testLabelCJK{Font: "E:SIMSUN.FNT"}, "0ABCDEFH"},
		{testLabelGeometry{WidthMM: 60, HeightMM: 40, DPMM: 8}, testLabelCJK{}, "0ABCDF"},
		{testLabelGeometry{WidthMM: 60, HeightMM: 40, DPMM: 8}, testLabelCJK{Font: "E:SIMSUN.FNT"}, "0ABC"},
		{testLabelGeometry{WidthMM: 50, HeightMM: 30, DPMM: 8}, testLabelCJK{}, ""},
	} {
		zpl := testLabelZPL("printer", "win-usb-19J152400112", tc.g, tc.cjk, time.Now())
		var got string
		for _, match := range sample.FindAllStringSubmatch(zpl, -1) {
			got += match[1]
		}
		if got != tc.want || strings.Contains(zpl, "^FDBuilt-in fonts^FS") != (tc.want != "") {
			t.Errorf("%gx%g: got fonts %q, want %q with matching heading", tc.g.WidthMM, tc.g.HeightMM, got, tc.want)
		}
	}
}

func TestZPLTextCannotBreakOutOfAField(t *testing.T) {
	if got := zplText("a^XZ~JA"); strings.ContainsAny(got, "^~") {
		t.Fatalf("control characters survived: %q", got)
	}
}

func TestAlignmentLabelUsesSpaceForSymbolsWithoutCJK(t *testing.T) {
	g := testLabelGeometry{WidthMM: 64, HeightMM: 47, DPMM: 300 / 25.4}
	cjk := testLabelCJK{Note: "font list unavailable"}
	zpl := testLabelZPL("p", "win-usb-19J152400112", g, cjk, time.Now())
	if strings.Contains(zpl, "^A1") || strings.Contains(zpl, "CJK") || strings.Contains(zpl, cjk.Note) {
		t.Fatal("label printed a CJK field without a font")
	}
	for _, symbol := range []string{"A", "B", "C"} {
		if !strings.Contains(zpl, "^GSN,24,24^FD"+symbol+"^FS") {
			t.Errorf("missing GS symbol %s", symbol)
		}
	}
}

func TestQRModules(t *testing.T) {
	for n, want := range map[int]int{14: 21, 15: 25, 39: 29, 42: 29, 43: 33, 106: 41} {
		if got := qrModules(n); got != want {
			t.Errorf("qrModules(%d) = %d, want %d", n, got, want)
		}
	}
}
