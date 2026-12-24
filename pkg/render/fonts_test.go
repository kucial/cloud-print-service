package render

import (
	"bytes"
	"context"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/goregular"
)

// makeLargeTTF returns a valid TrueType font byte slice padded past sizeBytes (e.g. > 3 MB)
// so tests exercise the >3 MB :Z64: ~DU path without committing a multi-megabyte fixture.
func makeLargeTTF(base []byte, sizeBytes int) []byte {
	if len(base) >= sizeBytes {
		return base
	}
	out := make([]byte, sizeBytes)
	copy(out, base)
	return out
}

func TestFontLibraryLargeTTFOver3MB(t *testing.T) {
	const fourMB = 4 * 1024 * 1024
	largeTTF := makeLargeTTF(goregular.TTF, fourMB+12345)

	fontPath := filepath.Join(t.TempDir(), "NotoSansCJKsc-Regular.ttf")
	if err := os.WriteFile(fontPath, largeTTF, 0o600); err != nil {
		t.Fatalf("write temp font: %v", err)
	}

	lib, err := NewFontLibrary([]FontSpec{
		{
			ID:           "noto-sans-cjk-sc",
			Label:        "Noto Sans CJK SC",
			Path:         fontPath,
			PrinterNames: []string{"E:NOTOSANS.TTF"},
		},
	}, "noto-sans-cjk-sc")
	if err != nil {
		t.Fatalf("NewFontLibrary (>3MB TTF): %v", err)
	}
	if lib.Len() != 1 {
		t.Fatalf("lib.Len() = %d, want 1", lib.Len())
	}

	r := WithFonts(NewZebrash(), lib)
	zpl := "^XA^CW1,E:NOTOSANS.TTF^FO40,40^A1N,36,36^FDHello 4MB Font^FS^XZ"
	img, err := r.Render(context.Background(), zpl, Options{
		WidthMM:  50,
		HeightMM: 30,
		DPMM:     8,
	})
	if err != nil {
		t.Fatalf("Render with >3MB font failed: %v", err)
	}
	if img.Font != "noto-sans-cjk-sc" {
		t.Errorf("img.Font = %q, want noto-sans-cjk-sc", img.Font)
	}
	if img.Source != zpl {
		t.Errorf("img.Source should preserve original ZPL without injected ~DU")
	}
	decoded, err := png.Decode(bytes.NewReader(img.Data))
	if err != nil {
		t.Fatalf("output is not a valid PNG: %v", err)
	}
	if decoded.Bounds().Dx() != 400 || decoded.Bounds().Dy() != 240 {
		t.Errorf("dimensions = %dx%d, want 400x240", decoded.Bounds().Dx(), decoded.Bounds().Dy())
	}
}

func TestFontLibraryAutoMatchMultiFontAndFallback(t *testing.T) {
	lib, err := NewFontLibraryFromBytes([]InMemoryFont{
		{
			ID:           "regular",
			Label:        "Go Regular",
			PrinterNames: []string{"E:REG.TTF"},
			Data:         goregular.TTF,
		},
		{
			ID:           "bold",
			Label:        "Go Bold",
			PrinterNames: []string{"E:BOLD.TTF"},
			Data:         gobold.TTF,
		},
	}, "regular")
	if err != nil {
		t.Fatalf("NewFontLibraryFromBytes: %v", err)
	}

	// 1. Exact ^CW match selects bold with no warnings.
	zplBold := "^XA^CW1,E:BOLD.TTF^FO20,20^A1N,30,30^FDHi^FS^XZ"
	resolved, used, warns := lib.PrepareZPL(zplBold)
	if used != "bold" || len(warns) != 0 {
		t.Fatalf("exact match: used=%q warns=%v, want bold []", used, warns)
	}
	if !strings.HasPrefix(resolved, "~DUE:BOLD.TTF,") {
		t.Errorf("expected ~DUE:BOLD.TTF prefix, got %q", resolved[:min(40, len(resolved))])
	}

	// 2. Multiple custom fonts on one label resolve independently.
	zplMulti := "^XA^CW1,E:REG.TTF^CW2,E:BOLD.TTF^FO20,20^A1N,30,30^FDReg^FS^FO20,60^A2N,30,30^FDBold^FS^XZ"
	resolved, used, warns = lib.PrepareZPL(zplMulti)
	if used != "regular,bold" || len(warns) != 0 {
		t.Fatalf("multi font: used=%q warns=%v, want regular,bold []", used, warns)
	}
	if !strings.Contains(resolved, "~DUE:REG.TTF,") || !strings.Contains(resolved, "~DUE:BOLD.TTF,") {
		t.Errorf("expected both ~DUE:REG.TTF and ~DUE:BOLD.TTF to be injected")
	}

	// 3. Case-insensitive / missing-extension ^CW normalizes and matches.
	zplLower := "^XA^CW1,e:bold^FO20,20^A1N,30,30^FDHi^FS^XZ"
	resolved, used, warns = lib.PrepareZPL(zplLower)
	if used != "bold" || len(warns) != 0 {
		t.Fatalf("normalized match: used=%q warns=%v, want bold []", used, warns)
	}
	if !strings.Contains(resolved, "^CW1,E:BOLD.TTF") {
		t.Errorf("expected ^CW path rewrite to E:BOLD.TTF")
	}

	// 4. Unmatched ^CW falls back to default_font ("regular") and warns.
	zplUnknown := "^XA^CW1,E:UNKNOWN.TTF^FO20,20^A1N,30,30^FDHi^FS^XZ"
	resolved, used, warns = lib.PrepareZPL(zplUnknown)
	if used != "regular" || len(warns) != 1 || !strings.Contains(warns[0], "E:UNKNOWN.TTF") {
		t.Fatalf("fallback match: used=%q warns=%v, want regular + E:UNKNOWN.TTF warning", used, warns)
	}
	if !strings.HasPrefix(resolved, "~DUE:UNKNOWN.TTF,") {
		t.Errorf("expected ~DUE:UNKNOWN.TTF prefix, got %q", resolved[:min(40, len(resolved))])
	}

	// 5. ^A@ direct font path reference is also resolved.
	zplAt := "^XA^FO20,20^A@N,30,30,E:BOLD.TTF^FDHi^FS^XZ"
	resolved, used, warns = lib.PrepareZPL(zplAt)
	if used != "bold" || len(warns) != 0 {
		t.Fatalf("^A@ match: used=%q warns=%v, want bold []", used, warns)
	}
	if !strings.HasPrefix(resolved, "~DUE:BOLD.TTF,") {
		t.Errorf("expected ~DUE:BOLD.TTF prefix for ^A@")
	}

	// 6. Inline ~DU is not overwritten and produces no warnings.
	zplInline := "~DUE:BOLD.TTF,4,00000000^XA^CW1,E:BOLD.TTF^FO20,20^A1N,30,30^FDHi^FS^XZ"
	resolved, used, warns = lib.PrepareZPL(zplInline)
	if resolved != zplInline || used != "" || len(warns) != 0 {
		t.Errorf("inline ~DU should not be overridden: used=%q warns=%v", used, warns)
	}

	// 7. ^CW text inside ^FD field data is ignored.
	zplFieldData := "^XA^FO20,20^A0N,30,30^FD^CW1,E:BOLD.TTF^FS^XZ"
	resolved, used, warns = lib.PrepareZPL(zplFieldData)
	if resolved != zplFieldData || used != "" || len(warns) != 0 {
		t.Errorf("^CW inside ^FD must be ignored: used=%q warns=%v", used, warns)
	}

	// 8. No fonts registered at all warns on unregistered ^CW references.
	unreg := UnregisteredFontWarnings(zplUnknown)
	if len(unreg) != 1 || !strings.Contains(unreg[0], "E:UNKNOWN.TTF") {
		t.Errorf("UnregisteredFontWarnings = %v, want warning for E:UNKNOWN.TTF", unreg)
	}
}

func TestFontLibraryRejectsInvalidTTF(t *testing.T) {
	_, err := NewFontLibraryFromBytes([]InMemoryFont{
		{
			ID:           "bad",
			Label:        "Not A TTF",
			PrinterNames: []string{"E:BAD.TTF"},
			Data:         []byte("not a valid truetype font file"),
		},
	}, "")
	if err == nil {
		t.Fatal("expected error for invalid TTF data")
	}
}

func TestFontAliasesShareOneDownload(t *testing.T) {
	lib, err := NewFontLibraryFromBytes([]InMemoryFont{{
		ID: "regular", Data: goregular.TTF, PrinterNames: []string{"E:REG.TTF", "E:ALIAS.TTF"},
	}}, "regular")
	if err != nil {
		t.Fatal(err)
	}
	zpl := "^XA^CW1,E:REG.TTF^CW2,e:alias^CW3,E:UNKNOWN.TTF" +
		"^A@N,30,30,E:ALIAS.TTF^FDHello^FS^XZ"
	got, used, warnings := lib.PrepareZPL(zpl)
	if strings.Count(got, "~DU") != 1 || used != "regular" || len(warnings) != 1 ||
		!strings.Contains(warnings[0], "E:UNKNOWN.TTF") {
		t.Fatalf("downloads=%d used=%q warnings=%v", strings.Count(got, "~DU"), used, warnings)
	}
	_, body, _ := strings.Cut(got, "^XA")
	if body != "^CW1,E:REG.TTF^CW2,E:REG.TTF^CW3,E:REG.TTF^A@N,30,30,E:REG.TTF^FDHello^FS^XZ" {
		t.Fatalf("incorrect alias rewrites: %s", body)
	}
}
