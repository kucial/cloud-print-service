package render

import (
	"encoding/hex"
	"fmt"
	"image"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Inspect the actual monochrome output, including byte padding. A non-byte
// aligned width exposes shifts caused by using the encoded stride as the width.
func inkRects(t *testing.T, zpl string) []image.Rectangle {
	t.Helper()
	var rows []image.Rectangle
	re := regexp.MustCompile(`\^FO(\d+),(\d+)\^GFA,\d+,\d+,(\d+),([A-F0-9]+)\^FS`)
	for _, g := range re.FindAllStringSubmatch(zpl, -1) {
		x, _ := strconv.Atoi(g[1])
		y, _ := strconv.Atoi(g[2])
		stride, _ := strconv.Atoi(g[3])
		bits, err := hex.DecodeString(g[4])
		if err != nil {
			t.Fatal(err)
		}
		var r image.Rectangle
		for i, b := range bits {
			for j := range 8 {
				if b&(128>>j) != 0 {
					left, top := x+(i%stride)*8+j, y+i/stride
					r = r.Union(image.Rect(left, top, left+1, top+1))
				}
			}
		}
		rows = append(rows, r)
	}
	return rows
}

func TestRasterizeBlockAlignments(t *testing.T) {
	l := rasterLibrary(t)
	const plain = "^FO7,8^A0N,20,20^FB300,1,0,R^FDPrinter^FS^FO1,2^A@N,24,24,E:OTHER.TTF^FB100,1,0,C^FDNative^FS^FO10,20^BCN,40^FD1234^FS"
	for _, f := range []string{"^A@N,29,29,E:ARIAL.TTF", "^A1N,37,24"} {
		for _, align := range []string{"L", "C", "R", "J", ""} {
			fo := "^FO31,23"
			fb := "^FB301,1,0," + align + ",0"
			var want string
			for _, field := range []string{fo + f + fb, fo + fb + f, f + fo + fb, f + fb + fo, fb + fo + f} {
				in := "^XA^CI28^CW1,E:TAHOMA.TTF" + field + "^FDChina,USA.123^FS" + plain + "^XZ"
				got, err := l.Rasterize(t.Context(), in)
				if err != nil || !strings.HasSuffix(got, plain+"^XZ") || strings.Count(got, "^FB") != 2 || strings.Contains(got, "^CW") {
					t.Fatalf("%s: %v, %.60s", field, err, got)
				}
				if want != "" && got != want {
					t.Fatal("command order changed output", field)
				}
				want = got
			}
			rows := inkRects(t, want)
			if len(rows) != 1 {
				t.Fatal(rows)
			}
			r := rows[0]
			left := 31
			if align == "C" {
				left += (301 - r.Dx()) / 2
			}
			if align == "R" {
				left += 301 - r.Dx()
			}
			if r.Min.X != left || r.Empty() {
				t.Fatal(f, align, r, left)
			}
		}
	}
}

func TestRasterizeBlockLines(t *testing.T) {
	l := rasterLibrary(t)
	run := func(fb, text string) []image.Rectangle {
		t.Helper()
		out, err := l.Rasterize(t.Context(), "^XA^CI28^FO10,20^A@N,23,23,E:ARIAL.TTF^FB"+fb+"^FD"+text+"^FS^XZ")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, "^FB") || strings.Contains(out, "^FD") {
			t.Fatal("block leaked")
		}
		return inkRects(t, out)
	}
	rows := run("211,3,5,J,21", `One two three\&Four five\&Last\&`)
	if len(rows) != 3 || rows[0].Min.X != 10 || rows[0].Max.X != 221 || rows[1].Min.X != 31 || rows[1].Max.X != 221 || rows[2].Min.X != 31 || rows[2].Max.X >= 221 {
		t.Fatal(rows)
	}
	a := run("170,2,0,R", `Hello\&Hello`)
	b := run("170,2,-4,r", `Hello\&Hello`)
	if len(a) != 2 || len(b) != 2 || a[0].Max.X != 180 || a[1].Max.X != 180 || a[1].Min.Y-b[1].Min.Y != 4 {
		t.Fatal(a, b)
	}
	wrapped := run("141,4,1,J", "One two three four five six")
	if len(wrapped) < 2 || wrapped[0].Max.X != 151 || wrapped[len(wrapped)-1].Min.X != 10 {
		t.Fatal(wrapped)
	}
	if rows := run("70,10", strings.Repeat("é", 12)); len(rows) < 2 {
		t.Fatal(rows)
	}
	if rows := run("150,,,C", "Hello\r\nWorld"); len(rows) != 1 {
		t.Fatal(rows)
	}
}

func TestRasterizeBlockRejectsOverflow(t *testing.T) {
	l := rasterLibrary(t)
	for _, fb := range []string{"", "-1", "0", "16385", "200,0", "200,10000", "200,1,10000", "200,1,0,LR", "200,1,0,C,200", "200,1,0,L,0,0", "200^FB100", "1", "40,1", "50,8,-999", "200,1,0,R^FH"} {
		zpl := fmt.Sprintf("^XA^FO0,10^A@N,24,24,E:ARIAL.TTF^FB%s^FDHello world^FS^XZ", fb)
		if out, err := l.Rasterize(t.Context(), zpl); err == nil || out != "" {
			t.Errorf("accepted invalid block %q", fb)
		}
	}
}

func TestRasterizeBlockBudget(t *testing.T) {
	l := rasterLibrary(t)
	// A line of a multiline block consumes the same budget as a standalone field.
	for _, budget := range []rasterBudget{{pixels: maxRasterPixels, fields: 4096}, {pixels: 1}} {
		budget.settings.Supersampling = 1
		if out, err := l.byID["arial"].blockGraphic(t.Context(), `One two\&Three`, 24, 24, 0, 0, "300,2,0,J", &budget); err == nil || out != "" {
			t.Fatal("exceeded block budget")
		}
	}
}

func TestRasterizeBlockScope(t *testing.T) {
	l := rasterLibrary(t)
	const native = "^FO10,10^FB200,1,0,R^A@N,22,22,E:PRINTER.TTF^FDNative^FS"
	const single = "^FO10,60^A@N,22,22,E:ARIAL.TTF^FDTest^FS"
	got, err := l.Rasterize(t.Context(), "^XA"+native+single+"^XZ")
	g, _, _, sampleErr := l.FontSample("arial", "Test", 22)
	if err != nil || sampleErr != nil || got != "^XA"+native+"^FO10,60"+g+"^XZ" {
		t.Fatal("native block affected a later field", err, sampleErr)
	}
}
