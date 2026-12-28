package httpapi

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kucial/cloud-print-service/pkg/printer"
	"github.com/kucial/cloud-print-service/server/internal/fleet"
)

// The test label is an alignment target, not a greeting: printed on the real roll it
// shows at a glance whether the print sits on the label, and by how much it is off.
//
//   - a border inset 1 mm from every edge: a missing or clipped side means the print is
//     offset towards that side
//   - mm rulers along the top and left edges, starting at the label edge: the first
//     visible tick is how many mm were cut off — multiply by dots/mm for ^LT / ^LS
//   - a centre crosshair, size/dpi and configured CPS offsets, to check centring and scale
//   - samples of built-in ZPL fonts, independent of the printer's file listing
//   - a line of Chinese when the printer has a CJK font, to check it prints (blanks
//     or boxes mean the font or its encoding table is missing)
//   - a QR code (printer id + print time) and a Code 128 barcode (print time as
//     MMDDHHMM), to check both scan — the printed digits say what the barcode should read

// testLabelEPL emits one small label without changing media or printer settings.
// Only fixed ASCII and digits enter the command stream.
func testLabelEPL(now time.Time) []byte {
	return []byte(fmt.Sprintf("\nN\nA16,16,0,2,1,1,N,\"CPS TEST EPL\"\nA16,48,0,1,1,1,N,\"%s UTC\"\nP1\n", now.UTC().Format("20060102 150405")))
}

type testLabelGeometry struct {
	WidthMM, HeightMM    float64
	DPMM                 float64
	Source               string // declared | printer | default
	OffsetXMM, OffsetYMM float64
}

// testLabelCJK is the font the CJK line uses; Setup maps it to font slot 1.
type testLabelCJK struct {
	Font  string // device-qualified, e.g. E:SIMSUN.FNT; "" when the printer has none
	Setup string
	Note  string // why there is no CJK line, when Font is ""
}

// testLabelFont picks the CJK font: the declared one if the printer has it, else the
// printer's best CJK font (^HW).
func testLabelFont(ctx context.Context, p *fleet.Printer) testLabelCJK {
	qctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	raw, err := p.HostDirectory(qctx)
	cancel()
	if err != nil {
		return testLabelCJK{Note: "font list unavailable"}
	}
	files := printer.ParseHostDirectory(raw)
	if want := p.Spec().CJKFont; want != "" {
		if f, ok := printer.FindFile(files, want); ok {
			return testLabelCJK{Font: f.Name, Setup: printer.CJKFieldPrefix(f, files)}
		}
		return testLabelCJK{Note: "declared " + want + " not installed"}
	}
	if cjk := printer.CJKFonts(files); len(cjk) > 0 {
		return testLabelCJK{Font: cjk[0].Name, Setup: printer.CJKFieldPrefix(cjk[0], files)}
	}
	return testLabelCJK{Note: "no CJK font on printer"}
}

// testLabelSize picks the media to draw for: what the fleet declares, else what the
// printer reports (^HH), else 4x6in.
func testLabelSize(ctx context.Context, p *fleet.Printer) testLabelGeometry {
	spec := p.Spec()
	g := testLabelGeometry{
		WidthMM: spec.MediaWidthMM, HeightMM: spec.MediaHeightMM, DPMM: spec.DPMM, Source: "declared",
		OffsetXMM: spec.OffsetXMM, OffsetYMM: spec.OffsetYMM,
	}
	if g.DPMM <= 0 && spec.DPI > 0 {
		g.DPMM = float64(spec.DPI) / 25.4
	}
	if g.WidthMM <= 0 || g.HeightMM <= 0 || g.DPMM <= 0 {
		qctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		raw, err := p.HostConfig(qctx)
		cancel()
		if c, ok := printer.ParseHostConfig(raw); err == nil && ok && c.DPMM > 0 {
			if g.DPMM <= 0 {
				g.DPMM = c.DPMM
			}
			if g.WidthMM <= 0 || g.HeightMM <= 0 {
				// Label length from ^HH is the pitch (label + gap); a typical gap is ~2 mm.
				g.WidthMM, g.HeightMM, g.Source = c.PrintWidthMM, c.LabelLengthMM-2, "printer"
			}
		}
	}
	if g.DPMM <= 0 {
		g.DPMM = 8
	}
	if g.WidthMM <= 0 || g.HeightMM <= 0 {
		g.WidthMM, g.HeightMM, g.Source = 101.6, 152.4, "default"
	}
	return g
}

func testLabelZPL(name, printerID string, g testLabelGeometry, cjk testLabelCJK, now time.Time) string {
	d := func(mm float64) int { return int(mm*g.DPMM + 0.5) }
	w, h := d(g.WidthMM), d(g.HeightMM)
	m := d(1) // border inset
	short := min(w, h)
	// Cap text on large stock so the ruler numbers stay clear of each other.
	fs := max(min(short/14, d(3.3)), 16)
	small := max(fs*2/3, 14)

	var b strings.Builder
	f := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	f("^XA^CI28^PW%d^LL%d^LH0,0", w, h)

	// Border, 1 mm in from every edge.
	const border = 3
	f("^FO%d,%d^GB%d,%d,%d^FS", m, m, w-2*m, h-2*m, border)

	// Rulers from the label edge: a tick per mm, longer every 5 mm, numbered every 5.
	tick := func(mm int) int {
		if mm%5 == 0 {
			return d(2.5)
		}
		return d(1.2)
	}
	// Offsets are a few mm, so 20 mm of ruler is plenty and keeps the label small.
	rulerX, rulerY := min(g.WidthMM*0.6, 20), min(g.HeightMM*0.6, 20)
	for mm := 0; float64(mm) <= rulerX; mm++ {
		x := d(float64(mm))
		f("^FO%d,0^GB1,%d,2^FS", x, tick(mm))
		if mm%5 == 0 && mm > 0 {
			f("^FO%d,%d^A0N,%d,%d^FD%d^FS", x-small/4, d(2.8), small, small*3/4, mm)
		}
	}
	for mm := 0; float64(mm) <= rulerY; mm++ {
		y := d(float64(mm))
		f("^FO0,%d^GB%d,1,2^FS", y, tick(mm))
		if mm%5 == 0 && mm > 0 {
			f("^FO%d,%d^A0N,%d,%d^FD%d^FS", d(2.8), y-small/3, small, small*3/4, mm)
		}
	}

	// Centre crosshair.
	cx, cy, arm := w/2, h/2, d(3)
	f("^FO%d,%d^GB%d,1,2^FS", cx-arm, cy, 2*arm)
	f("^FO%d,%d^GB1,%d,2^FS", cx, cy-arm, 2*arm)

	// Start the printer details just below the top ruler.
	tx, infoY := d(7), d(6.5)
	infoH, gap := max(13, small*5/6), max(3, d(0.65))
	// Show the configured values only. Job submission applies the shift once.
	for _, line := range []string{
		zplText(name),
		fmt.Sprintf("%g x %g mm  %d dpi (%s)", g.WidthMM, g.HeightMM, printer.DPIFromDPMM(g.DPMM), g.Source),
		fmt.Sprintf("CPS offset (mm)  X%+g  Y%+g", g.OffsetXMM, g.OffsetYMM),
		now.Format("2006-01-02 15:04:05"),
	} {
		f("^FO%d,%d^A0N,%d,%d^FD%s^FS", tx, infoY, infoH, infoH, line)
		infoY += infoH + gap
	}

	// Eight digits in Code 128 C take four data symbols, start, checksum and
	// stop. Fit both 10-module quiet zones between the crosshair and inner border.
	const barModules, quietModules = (4+3)*11 + 2, 10
	innerRight := w - m - border
	barSpace := innerRight - (cx + arm)
	maxModule := barSpace / (barModules + 2*quietModules)

	// With ^FO, ^BY's height shifts the QR down (Zebra KB 000015142). Set it
	// to the power-up value before ^BQ so a previous job can't move the QR.
	const qrYOffset = 10
	f("^BY2,3,%d", qrYOffset)
	qrData := "CPS " + zplText(printerID) + " " + now.Format("20060102150405")
	// Centre the smaller QR over Code 128 without moving the barcode or samples.
	modules := qrModules(len(qrData))
	slotMag := max(2, short/90)
	qrMag := max(2, slotMag-1)
	slotTop, slotSide := m+d(2), modules*slotMag
	qrSide := modules * qrMag
	qx := cx + arm + (barSpace-qrSide)/2
	qy := slotTop + (slotSide-qrSide)/2
	f("^FO%d,%d^BQN,2,%d^FDMA,%s^FS", qx, qy, qrMag, qrData)
	// Start the second sample column below the codes, including the digits.
	codeBottom := slotTop + qrYOffset + slotSide + d(3)
	if maxModule > 0 {
		by := min(max(2, w/240), 10, maxModule)
		barW := barModules * by
		barX := cx + arm + (barSpace-barW)/2
		barH := max(40, h/8)
		digits := now.Format("01021504")
		// Force Code 128 C (>;) so the printer uses the same four digit
		// pairs as the width calculation, even without automatic packing.
		f("^BY%d,3,10^FO%d,%d^BCN,%d,N,N,N,N^FD>;%s^FS", by, barX, codeBottom, barH, digits)
		// Firmware-selected interpretation fonts can run into the samples.
		// Centre a separate, explicitly sized line under the bars.
		digitH := min(small, barW/5)
		digitY := codeBottom + barH + d(0.5)
		f("^FO%d,%d^A0N,%d,%d^FB%d,1,0,C,0^FD%s^FS", barX, digitY, digitH, digitH, barW, digits)
		codeBottom = digitY + digitH + d(1)
	}

	// Keep the CJK diagnostic in the API response when there's no font to print.
	cjkH := max(fs, 24)
	cy2 := h - m - d(2) - cjkH
	sampleBottom := h - d(2)
	if cjk.Font != "" {
		sampleBottom = cy2 - small - 6
	}
	secondX := cx - arm - d(1)
	sampleRight := min(secondX-d(0.5), qx-4*qrMag)
	secondTop := max(cy+arm+d(1), codeBottom)
	writeFontSamples(&b, [2]fontColumn{
		{tx, infoY - gap, sampleRight},
		{secondX, secondTop, w - d(2)},
	}, sampleBottom, g.DPMM)

	// CJK setup comes last so the ASCII fields above are unaffected.
	if cjk.Font != "" {
		f("^FO%d,%d^A0N,%d,%d^FDCJK %s^FS", tx, sampleBottom, small, small, cjk.Font)
		f("%s^FO%d,%d^A1N,%d,%d^FD中文测试 简体 繁體^FS", cjk.Setup, tx, cy2, cjkH, cjkH)
	}
	f("^XZ")
	return b.String()
}

type fontColumn struct{ x, y, right int }

// Bitmap fonts scale in whole multiples of their native dot matrices.
func writeFontSamples(b *strings.Builder, cols [2]fontColumn, bottom int, dpmm float64) {
	const sample = "China,USA.123"
	size := max(12, int(2*dpmm+0.5))
	gap := max(3, size/6)
	indent := size + gap
	left := &cols[0]
	// Font 0 is proportional. Allow two thirds of the requested width per character.
	cell := (left.right - left.x - indent) / len(sample)
	textW := min(size, cell*3/2)
	if textW < 10 || left.right-left.x < 7*size || bottom-left.y < 2*size+5*gap {
		return
	}
	fmt.Fprintf(b, "^FO%d,%d^A0N,%d,%d^FDBuilt-in fonts^FS", left.x, left.y+size/2, size, size)
	left.y += size + size/2 + gap

	type fontSample struct {
		id         string
		h, w, cell int // cell includes inter-character spacing
	}
	// The native OCR matrices depend on the printhead resolution.
	ocrB := fontSample{"E", 28, 15, 20}
	ocrA := fontSample{"H", 21, 13, 19}
	if dpmm >= 10 {
		ocrB = fontSample{"E", 41, 20, 26}
		ocrA = fontSample{"H", 30, 19, 28}
	}
	// G needs a full row at its native size. Reserve it only when both
	// OCR samples still fit below the barcode.
	const gHeight, gWidth = 60, len(sample) * 48
	gX := min(left.x, cols[1].right-indent-gWidth-size)
	showG := gX >= size && bottom-cols[1].y >= gHeight+ocrB.h+ocrA.h+2*gap
	if showG {
		bottom -= gHeight
	}
	for _, font := range []fontSample{
		{"0", size, textW, cell},
		{"A", 9, 5, 6},
		{"B", 11, 7, 9},
		{"C", 18, 10, 12},
		{"D", 18, 10, 12},
		ocrB,
		{"F", 26, 13, 16},
		ocrA,
		{"GS", 24, 24, 24},
	} {
		scale := max(1, (size+font.h/2)/font.h)
		width := len(sample) * font.cell
		if font.id == "GS" {
			width = 5 * font.h // three symbols with a one-symbol gap between them
		}
		for i := range cols {
			col := &cols[i]
			sampleX := col.x + indent
			if font.id == "GS" {
				sampleX += gap // two-letter font ID
			}
			fit := min(scale, (col.right-sampleX)/width)
			height := font.h * fit
			row := max(size, height)
			if fit < 1 || col.y+row+gap > bottom {
				continue
			}
			fmt.Fprintf(b, "^FO%d,%d^A0N,%d,%d^FD%s^FS", col.x, col.y+(row-size)/2, size, size, font.id)
			y := col.y + (row-height)/2
			if font.id == "GS" {
				// ^GS takes one symbol per field: registered, copyright, trademark.
				for j, symbol := range "ABC" {
					fmt.Fprintf(b, "^FO%d,%d^GSN,%d,%d^FD%c^FS", sampleX+j*2*height, y, height, height, symbol)
				}
			} else {
				fmt.Fprintf(b, "^FO%d,%d^A%sN,%d,%d^FD%s^FS", sampleX, y, font.id, height, font.w*fit, sample)
			}
			col.y += row + gap
			break
		}
	}
	if showG {
		y := max(cols[0].y, cols[1].y)
		fmt.Fprintf(b, "^FO%d,%d^A0N,%d,%d^FDG^FS", gX, y+(gHeight-size)/2, size, size)
		fmt.Fprintf(b, "^FO%d,%d^AGN,%d,40^FD%s^FS", gX+indent, y, gHeight, sample)
	}
}

// qrModules is the side, in modules, of the smallest QR code holding n bytes at error
// correction M (the "MA" in ^FD): versions 1–6 hold 14, 26, 42, 62, 84, 106 bytes.
func qrModules(n int) int {
	for v, limit := range []int{14, 26, 42, 62, 84, 106} {
		if n <= limit {
			return 17 + 4*(v+1)
		}
	}
	return 17 + 4*7
}

// zplText keeps field data from closing its own field.
func zplText(s string) string {
	return strings.NewReplacer("^", " ", "~", " ").Replace(s)
}
