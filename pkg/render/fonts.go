package render

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/golang/freetype/truetype"
	"golang.org/x/image/font/opentype"
)

// FontSpec configures a single preview font backed by a local TrueType (.ttf) file.
type FontSpec struct {
	ID           string
	Label        string
	Path         string
	PrinterNames []string
}

// InMemoryFont describes a preview font whose TrueType bytes are already in memory.
type InMemoryFont struct {
	ID           string
	Label        string
	PrinterNames []string
	Data         []byte
}

type loadedFont struct {
	id              string
	label           string
	face            *opentype.Font
	instructionFont func() (*truetype.Font, error)
	rawSize         int
	z64Data         string // ":Z64:<base64(zlib(ttf))>:<crc16>"
	matchKeys       map[string]bool
}

// FontLibrary holds loaded preview fonts pre-encoded as ZPL :Z64: payloads so that
// TrueType fonts larger than 3 MB bypass zebrash's 3 MB plain-hex ~DU size limit.
type FontLibrary struct {
	order       []*loadedFont
	byID        map[string]*loadedFont
	byName      map[string]*loadedFont
	defaultFont *loadedFont
}

// NewFontLibrary loads and validates TrueType fonts from disk and pre-encodes them as
// ZPL :Z64: payloads. Fonts larger than 3 MB are supported without size capping.
func NewFontLibrary(specs []FontSpec, defaultFontID string) (*FontLibrary, error) {
	lib := &FontLibrary{
		byID:   make(map[string]*loadedFont, len(specs)),
		byName: make(map[string]*loadedFont),
	}
	for i, s := range specs {
		id := strings.TrimSpace(s.ID)
		if id == "" {
			return nil, fmt.Errorf("render.fonts[%d]: id is required", i)
		}
		if _, dup := lib.byID[id]; dup {
			return nil, fmt.Errorf("render.fonts[%d]: duplicate font id %q", i, id)
		}
		path := strings.TrimSpace(s.Path)
		if path == "" {
			return nil, fmt.Errorf("render.fonts[%d] (%s): path is required", i, id)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("render.fonts[%d] (%s): read %s: %w", i, id, path, err)
		}
		lf, err := newLoadedFont(id, s.Label, s.PrinterNames, data)
		if err != nil {
			return nil, fmt.Errorf("render.fonts[%d] (%s): %w", i, id, err)
		}
		lib.add(lf)
	}
	if def := strings.TrimSpace(defaultFontID); def != "" {
		lf, ok := lib.byID[def]
		if !ok {
			return nil, fmt.Errorf("render.default_font %q does not match any configured font", def)
		}
		lib.defaultFont = lf
	}
	return lib, nil
}

// NewFontLibraryFromBytes builds a FontLibrary from in-memory TrueType font bytes
// (useful in tests and callers that embed font data).
func NewFontLibraryFromBytes(fonts []InMemoryFont, defaultFontID string) (*FontLibrary, error) {
	lib := &FontLibrary{
		byID:   make(map[string]*loadedFont, len(fonts)),
		byName: make(map[string]*loadedFont),
	}
	for i, f := range fonts {
		id := strings.TrimSpace(f.ID)
		if id == "" {
			return nil, fmt.Errorf("font[%d]: id is required", i)
		}
		if _, dup := lib.byID[id]; dup {
			return nil, fmt.Errorf("font[%d]: duplicate font id %q", i, id)
		}
		lf, err := newLoadedFont(id, f.Label, f.PrinterNames, f.Data)
		if err != nil {
			return nil, fmt.Errorf("font[%d] (%s): %w", i, id, err)
		}
		lib.add(lf)
	}
	if def := strings.TrimSpace(defaultFontID); def != "" {
		lf, ok := lib.byID[def]
		if !ok {
			return nil, fmt.Errorf("default_font %q does not match any configured font", def)
		}
		lib.defaultFont = lf
	}
	return lib, nil
}

// Len returns the number of loaded preview fonts.
func (l *FontLibrary) Len() int {
	if l == nil {
		return 0
	}
	return len(l.order)
}

func (l *FontLibrary) add(lf *loadedFont) {
	l.order = append(l.order, lf)
	l.byID[lf.id] = lf
	for key := range lf.matchKeys {
		if _, exists := l.byName[key]; !exists {
			l.byName[key] = lf
		}
	}
}

func newLoadedFont(id, label string, printerNames []string, data []byte) (*loadedFont, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("empty font data")
	}
	z64, err := encodeZ64(data)
	if err != nil {
		return nil, fmt.Errorf("encode z64: %w", err)
	}
	// Validate using zebrash's own ~DU parser so unsupported formats (.otf/.ttc/.fnt)
	// fail loudly at startup rather than at preview time.
	probe := fmt.Sprintf("~DUR:VALIDATE.TTF,%d,%s^XA^XZ", len(data), z64)
	if _, err := parseZebrash(probe); err != nil {
		return nil, fmt.Errorf("invalid TrueType font (only .ttf is supported): %w", err)
	}

	keys := make(map[string]bool)
	for _, raw := range printerNames {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		keys[strings.ToUpper(trimmed)] = true
		keys[normalizePrinterFontPath(trimmed)] = true
	}

	// A preview-compatible font that opentype cannot parse remains usable
	// for native previews. Never silently substitute another face on print.
	face, _ := opentype.Parse(data)
	if label == "" {
		label = id
	}
	return &loadedFont{
		face: face, label: label,
		// Only operator-registered files can supply hint programs. Keep the
		// interpreter optional for fonts supported by the preview engine alone.
		instructionFont: sync.OnceValues(func() (*truetype.Font, error) { return truetype.Parse(data) }),
		id:              id,
		rawSize:         len(data),
		z64Data:         z64,
		matchKeys:       keys,
	}, nil
}

// PrepareZPL inspects the ZPL for custom printer font references (^CW and ^A@) and
// prepends ~DU :Z64: commands for any referenced fonts not already embedded via ~DU.
// Each referenced printer font path is matched against configured printer_names,
// falling back to default_font when unmatched. Unmatched references produce warnings
// so callers and operators can see when a referenced font is not registered.
func (l *FontLibrary) PrepareZPL(zpl string) (resolvedZPL, usedFonts string, warnings []string) {
	refs, embedded := scanZPLFonts(zpl)
	if len(refs) == 0 {
		return zpl, "", nil
	}

	var prefix strings.Builder
	rewrites := make(map[string]string)
	resolved := make(map[string]string)
	var used []string
	injected := make(map[string]string)

	for _, rawPath := range refs {
		normPath := normalizePrinterFontPath(rawPath)
		if embedded[normPath] || embedded[strings.ToUpper(rawPath)] {
			continue
		}
		if path, ok := resolved[normPath]; ok {
			if path != "" && rawPath != path {
				rewrites[rawPath] = path
			}
			continue
		}

		var chosen *loadedFont
		if l != nil && len(l.order) > 0 {
			chosen = l.matchPrinterName(rawPath, normPath)
		}
		if chosen == nil {
			if l != nil && l.defaultFont != nil {
				chosen = l.defaultFont
				warnings = append(warnings, fmt.Sprintf("preview font %s not registered; fell back to %q", normPath, chosen.id))
			} else {
				warnings = append(warnings, fmt.Sprintf("preview font %s not registered; configure render.fonts (using built-in Latin fallback)", normPath))
				resolved[normPath] = ""
				continue
			}
		}

		// Several printer names (including fallback names) can refer to
		// one multi-MB TTF. Download it once and point all aliases at it.
		path, ok := injected[chosen.id]
		if !ok {
			path = normPath
			injected[chosen.id] = path
			used = append(used, chosen.id)
			fmt.Fprintf(&prefix, "~DU%s,%d,", path, chosen.rawSize)
			prefix.WriteString(chosen.z64Data)
		}
		resolved[normPath] = path
		if rawPath != path {
			rewrites[rawPath] = path
		}
	}

	if prefix.Len() == 0 {
		return zpl, "", warnings
	}

	body := zpl
	if len(rewrites) > 0 {
		body = rewriteZPLFontPaths(body, rewrites)
	}
	return prefix.String() + body, strings.Join(used, ","), warnings
}

// UnregisteredFontWarnings returns warnings for any ^CW/^A@ custom font paths in zpl
// that are not embedded inline via ~DU, for use when no FontLibrary is configured.
func UnregisteredFontWarnings(zpl string) []string {
	var nilLib *FontLibrary
	_, _, warnings := nilLib.PrepareZPL(zpl)
	return warnings
}

type fontAware interface {
	hasFontLibrary() bool
}

// HasFontLibrary reports whether r is wrapped with a FontLibrary via WithFonts.
func HasFontLibrary(r Renderer) bool {
	fa, ok := r.(fontAware)
	return ok && fa.hasFontLibrary()
}

func (l *FontLibrary) matchPrinterName(rawPath, normPath string) *loadedFont {
	if lf, ok := l.byName[normPath]; ok {
		return lf
	}
	if lf, ok := l.byName[strings.ToUpper(rawPath)]; ok {
		return lf
	}
	return nil
}

// WithFonts wraps a Renderer so it automatically injects matching/fallback preview
// fonts into ZPL before rendering.
func WithFonts(r Renderer, lib *FontLibrary) Renderer {
	if r == nil || lib == nil {
		return r
	}
	return &fontRenderer{inner: r, lib: lib}
}

type fontRenderer struct {
	inner Renderer
	lib   *FontLibrary
}

func (f *fontRenderer) Name() string { return f.inner.Name() }

func (f *fontRenderer) hasFontLibrary() bool { return true }

func (f *fontRenderer) Render(ctx context.Context, zpl string, opts Options) (Image, error) {
	if err := ctx.Err(); err != nil {
		return Image{}, err
	}
	resolvedZPL, usedFonts, warnings := f.lib.PrepareZPL(zpl)
	img, err := f.inner.Render(ctx, resolvedZPL, opts)
	if err != nil {
		return Image{}, err
	}
	// Keep Source as the caller's original ZPL without the injected multi-MB ~DU payload.
	img.Source = zpl
	if usedFonts != "" {
		img.Font = usedFonts
	}
	if len(warnings) > 0 {
		img.Warnings = append(warnings, img.Warnings...)
	}
	return img, nil
}

// encodeZ64 encodes raw font bytes into ZPL's :Z64:<base64(zlib(data))>:<crc16> format.
// Using :Z64: bypasses zebrash's 3 MB plain-hex ~DU size limit.
func encodeZ64(data []byte) (string, error) {
	var compressed bytes.Buffer
	zw, err := zlib.NewWriterLevel(&compressed, zlib.BestSpeed)
	if err != nil {
		return "", err
	}
	if _, err := zw.Write(data); err != nil {
		_ = zw.Close()
		return "", err
	}
	if err := zw.Close(); err != nil {
		return "", err
	}
	b64 := base64.StdEncoding.EncodeToString(compressed.Bytes())
	crc := crc16CCITT([]byte(b64))
	return fmt.Sprintf(":Z64:%s:%04X", b64, crc), nil
}

// crc16CCITT computes CRC-16/XMODEM (poly 0x1021, init 0x0000) used by Zebra :Z64:.
func crc16CCITT(data []byte) uint16 {
	var crc uint16
	for _, b := range data {
		crc ^= uint16(b) << 8
		for i := 0; i < 8; i++ {
			if crc&0x8000 != 0 {
				crc = (crc << 1) ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// normalizePrinterFontPath normalizes a ZPL printer font path to the form zebrash's ~DU
// parser expects: uppercase valid device (default E:) and .TTF/.FNT extension (default .TTF).
func normalizePrinterFontPath(path string) string {
	p := strings.TrimSpace(path)
	if p == "" {
		return ""
	}
	dev := "E"
	name := p
	if idx := strings.IndexByte(p, ':'); idx >= 0 {
		d := strings.ToUpper(strings.TrimSpace(p[:idx]))
		switch d {
		case "R", "E", "B", "A", "Z":
			dev = d
		}
		name = strings.TrimSpace(p[idx+1:])
	}
	name = strings.ToUpper(name)
	if dot := strings.LastIndexByte(name, '.'); dot >= 0 {
		ext := name[dot+1:]
		if ext != "TTF" && ext != "FNT" {
			name = name[:dot] + ".TTF"
		}
	} else {
		name += ".TTF"
	}
	return dev + ":" + name
}

// scanZPLFonts extracts custom font paths referenced by ^CW and ^A@ commands, plus any
// font paths already embedded inline via ~DU. Field data (^FD/^FV ... ^FS) is skipped.
func scanZPLFonts(zpl string) (refs []string, embedded map[string]bool) {
	embedded = make(map[string]bool)
	seenRef := make(map[string]bool)

	inFieldData := false
	for i := 0; i < len(zpl); {
		if zpl[i] != '^' && zpl[i] != '~' {
			i++
			continue
		}
		end := i + 1
		for end < len(zpl) && zpl[end] != '^' && zpl[end] != '~' {
			end++
		}
		cmd := zpl[i:end]
		i = end

		upperPrefix := ""
		if len(cmd) >= 3 {
			upperPrefix = strings.ToUpper(cmd[:3])
		}
		if inFieldData {
			if upperPrefix == "^FS" {
				inFieldData = false
			}
			continue
		}
		if upperPrefix == "^FD" || upperPrefix == "^FV" {
			inFieldData = true
			continue
		}

		switch upperPrefix {
		case "~DU":
			rest := strings.TrimSpace(cmd[3:])
			parts := strings.SplitN(rest, ",", 3)
			if len(parts) > 0 {
				p := cleanZPLToken(parts[0])
				if p != "" {
					embedded[strings.ToUpper(p)] = true
					embedded[normalizePrinterFontPath(p)] = true
				}
			}
		case "^CW":
			rest := cmd[3:]
			parts := strings.SplitN(rest, ",", 2)
			if len(parts) == 2 {
				p := cleanZPLToken(parts[1])
				if p != "" && !seenRef[p] {
					seenRef[p] = true
					refs = append(refs, p)
				}
			}
		case "^A@":
			rest := cmd[3:]
			parts := strings.SplitN(rest, ",", 4)
			if len(parts) == 4 {
				p := cleanZPLToken(parts[3])
				if p != "" && !seenRef[p] {
					seenRef[p] = true
					refs = append(refs, p)
				}
			}
		}
	}
	return refs, embedded
}

func cleanZPLToken(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, "\t", "")
	return strings.TrimSpace(s)
}

// rewriteZPLFontPaths replaces non-canonical font paths in ^CW and ^A@ commands so
// zebrash's case-sensitive StoredFonts lookup matches the normalized ~DU path.
func rewriteZPLFontPaths(zpl string, rewrites map[string]string) string {
	var out strings.Builder
	out.Grow(len(zpl))
	inFieldData := false

	for i := 0; i < len(zpl); {
		if zpl[i] != '^' && zpl[i] != '~' {
			out.WriteByte(zpl[i])
			i++
			continue
		}
		end := i + 1
		for end < len(zpl) && zpl[end] != '^' && zpl[end] != '~' {
			end++
		}
		cmd := zpl[i:end]
		i = end

		upperPrefix := ""
		if len(cmd) >= 3 {
			upperPrefix = strings.ToUpper(cmd[:3])
		}
		if inFieldData {
			if upperPrefix == "^FS" {
				inFieldData = false
			}
			out.WriteString(cmd)
			continue
		}
		if upperPrefix == "^FD" || upperPrefix == "^FV" {
			inFieldData = true
			out.WriteString(cmd)
			continue
		}

		switch upperPrefix {
		case "^CW":
			parts := strings.SplitN(cmd[3:], ",", 2)
			if len(parts) == 2 {
				raw := cleanZPLToken(parts[1])
				if norm, ok := rewrites[raw]; ok {
					out.WriteString(cmd[:3])
					out.WriteString(parts[0])
					out.WriteByte(',')
					out.WriteString(norm)
					continue
				}
			}
		case "^A@":
			parts := strings.SplitN(cmd[3:], ",", 4)
			if len(parts) == 4 {
				raw := cleanZPLToken(parts[3])
				if norm, ok := rewrites[raw]; ok {
					out.WriteString(cmd[:3])
					out.WriteString(parts[0])
					out.WriteByte(',')
					out.WriteString(parts[1])
					out.WriteByte(',')
					out.WriteString(parts[2])
					out.WriteByte(',')
					out.WriteString(norm)
					continue
				}
			}
		}
		out.WriteString(cmd)
	}
	return out.String()
}
