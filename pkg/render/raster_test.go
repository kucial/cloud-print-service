package render

import (
	"strings"
	"testing"

	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/goregular"
)

func rasterLibrary(t *testing.T) *FontLibrary {
	t.Helper()
	l, err := NewFontLibraryFromBytes([]InMemoryFont{
		{ID: "arial", Label: "Arial", PrinterNames: []string{"E:ARIAL.TTF"}, Data: goregular.TTF},
		{ID: "tahoma", Label: "Tahoma", PrinterNames: []string{"E:TAHOMA.TTF"}, Data: gobold.TTF},
	}, "arial")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestRasterizeMixed(t *testing.T) {
	l := rasterLibrary(t)
	const sample = "China,USA.123"
	const native = "^FXignore ^CW1,E:ARIAL.TTF^FS^FO20,110^A0N,22,22^FD^CW1,E:ARIAL.TTF^FS^FO20,150^BCN,72^FD1234^FS^FO20,230^BQN,2,3^FDMA,CPS^FS^FO0,0^GFA,1,1,1,FF^FS^FO20,300^A@N,24,24,E:UNKNOWN.TTF^FDNative^FS"
	const in = "^XA^CI28^CW1,E:TAHOMA.TTF^FO20,20^A@N,30,30,e:arial^FD" + sample + "^FS^A1N,30,30^FO20,60^FD" + sample + "^FS" + native + "^XZ"
	got, err := l.Rasterize(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	a, _, _, err := l.FontSample("arial", sample, 30)
	if err != nil {
		t.Fatal(err)
	}
	b, _, _, err := l.FontSample("tahoma", sample, 30)
	if err != nil {
		t.Fatal(err)
	}
	if a == b || got != "^XA^CI28^FO20,20"+a+"^FO20,60"+b+native+"^XZ" {
		t.Fatal("incorrect font mapping or native fields changed")
	}
	embedded := "~DUE:ARIAL.TTF,2,0000^XA^CW1,E:ARIAL.TTF^FO1,2^A1N,30,30^FDNative^FS^XZ"
	if out, err := l.Rasterize(t.Context(), embedded); err != nil || out != embedded {
		t.Fatalf("inline font changed: %q %v", out, err)
	}
}

func TestRasterizeInvalid(t *testing.T) {
	l := rasterLibrary(t)
	const f = "^A@N,30,30,E:ARIAL.TTF"
	for _, field := range []string{
		"^FO0,0^BCN,40" + f + "^FD1234^FS",
		"^FT10,10" + f + "^FDtest^FS",
		"^FO0,0" + f + "^FB300,1,0,X^FDtest^FS",
		"^FO0,0" + f + "^FD漢^FS",
		"^FO0,0^A@R,20,30,E:ARIAL.TTF^FDtest^FS",
		"^FO0,0" + f + "^FDincomplete",
		"^FO0,0^A@N,100000,25,E:ARIAL.TTF^FDtest^FS",
		"^FO0,0" + f + "^FD" + strings.Repeat("W", 1000) + "^FS",
	} {
		if _, err := l.Rasterize(t.Context(), "^XA^CI28"+field+"^XZ"); err == nil {
			t.Errorf("expected rejection for %.50s", field)
		}
	}
}
