package render

import (
	"context"
	"encoding/hex"
	"fmt"
	"image"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// FontInfo is safe to expose to operators. Paths and font programs stay local.
type FontInfo struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

func (l *FontLibrary) RasterFonts() []FontInfo {
	fonts := []FontInfo{}
	if l != nil {
		for _, f := range l.order {
			if f.face != nil {
				fonts = append(fonts, FontInfo{f.id, f.label})
			}
		}
	}
	return fonts
}

// FontSample creates one graphic for the alignment label, independently of
// printer file names and any native CJK diagnostic on the same label.
func (l *FontLibrary) FontSample(id, text string, size int) (string, int, int, error) {
	if l == nil || l.byID[id] == nil {
		return "", 0, 0, fmt.Errorf("unknown raster font %q", id)
	}
	budget := maxRasterPixels
	return l.byID[id].graphic(text, size, size, &budget)
}

const maxRasterPixels = 16 << 20

// graphic uses a per-field face (opentype faces have mutable glyph buffers).
// The font size and horizontal scale are expressed in printhead dots.
func (f *loadedFont) graphic(text string, h, w int, budget *int) (string, int, int, error) {
	if f.face == nil {
		return "", 0, 0, fmt.Errorf("font %q unavailable for rasterization", f.id)
	}
	if h < 1 || h > 1024 || w < 1 || w > 1024 || len(text) > 4096 || !utf8.ValidString(text) || strings.ContainsAny(text, "\r\n\t") {
		return "", 0, 0, fmt.Errorf("invalid raster text or dimensions for %q", f.id)
	}
	face, err := opentype.NewFace(f.face, &opentype.FaceOptions{Size: float64(h), DPI: 72})
	if err != nil {
		return "", 0, 0, err
	}
	defer face.Close()
	for _, r := range text {
		if _, ok := face.GlyphAdvance(r); !ok {
			return "", 0, 0, fmt.Errorf("font %q has no glyph for %U", f.id, r)
		}
	}
	b, _ := font.BoundString(face, text)
	x0 := min(0, b.Min.X.Floor())
	y0 := min(-face.Metrics().Ascent.Ceil(), b.Min.Y.Floor())
	sw := max(1, b.Max.X.Ceil()-x0)
	sh := max(1, b.Max.Y.Ceil()-y0)
	dw := int((int64(sw)*int64(w) + int64(h) - 1) / int64(h))
	if max(sw, dw, sh) > 16384 || max(sw, dw) > *budget/sh {
		return "", 0, 0, fmt.Errorf("rasterized text exceeds pixel budget")
	}
	*budget -= max(sw, dw) * sh
	mask := image.NewAlpha(image.Rect(0, 0, sw, sh))
	d := font.Drawer{Dst: mask, Src: image.Opaque, Face: face, Dot: fixed.P(-x0, -y0)}
	d.DrawString(text)
	if dw != sw {
		scaled := image.NewAlpha(image.Rect(0, 0, dw, sh))
		draw.BiLinear.Scale(scaled, scaled.Bounds(), mask, mask.Bounds(), draw.Src, nil)
		mask = scaled
	}
	stride := (dw + 7) / 8
	bits := make([]byte, stride*sh)
	for y := range sh {
		for x := range dw {
			if mask.Pix[y*mask.Stride+x] >= 128 {
				bits[y*stride+x/8] |= 0x80 >> uint(x%8)
			}
		}
	}
	return fmt.Sprintf("^GFA,%d,%d,%d,%s^FS", len(bits), len(bits), stride, strings.ToUpper(hex.EncodeToString(bits))), stride * 8, sh, nil
}

// Rasterize replaces only explicit single-line custom text fields. Copy
// untouched spans from the original input, including barcode data and graphics.
// Never use the preview fallback font or inject a ~DU download in print data.
func (l *FontLibrary) Rasterize(ctx context.Context, zpl string) (string, error) {
	if l.Len() == 0 {
		return "", fmt.Errorf("no render.fonts configured for rasterization")
	}
	var out strings.Builder
	var aliases [256]*loadedFont
	embedded := map[string]bool{}
	var target *loadedFont
	var height, width, from, start int
	var origin, unsupported, utf bool
	budget := maxRasterPixels
	fields := 0
	for i := 0; i < len(zpl); {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		pos := strings.IndexAny(zpl[i:], "^~")
		if pos < 0 {
			break
		}
		pos += i
		if pos+3 > len(zpl) {
			break
		}
		cmd := strings.ToUpper(zpl[pos : pos+3])
		i = pos + 3
		if cmd == "^FD" || cmd == "^FV" || cmd == "^FX" {
			end := fieldEnd(zpl, i)
			if end < 0 {
				return "", fmt.Errorf("unterminated %s field", cmd)
			}
			if target != nil {
				if cmd != "^FD" || !origin || unsupported {
					return "", fmt.Errorf("font %q requires simple ^FO and ^FD text", target.id)
				}
				text := zpl[i:end]
				if !utf && len(text) != utf8.RuneCountInString(text) {
					return "", fmt.Errorf("non-ASCII raster text requires ^CI28")
				}
				fields++
				if fields > 4096 {
					return "", fmt.Errorf("too many rasterized fields")
				}
				g, _, _, err := target.graphic(text, height, width, &budget)
				if err != nil {
					return "", err
				}
				out.WriteString(zpl[from:start])
				out.WriteString(g)
				from = end + 3
				target = nil
			}
			i = end + 3
			origin, unsupported = false, false
			continue
		}
		end := strings.IndexAny(zpl[i:], "^~")
		if end < 0 {
			end = len(zpl)
		} else {
			end += i
		}
		args := strings.TrimSpace(zpl[i:end])
		i = end
		if target != nil && cmd != "^FO" {
			return "", fmt.Errorf("unsupported %s in rasterized field for %q", cmd, target.id)
		}
		switch cmd {
		case "^CC", "~CC", "^CT", "~CT", "^CD", "~CD", "~DB", "~DT", "~DY":
			return "", fmt.Errorf("%s is unsupported in rasterize mode", cmd)
		case "^GF":
			if len(args) == 0 || (args[0] != 'A' && args[0] != 'a') {
				return "", fmt.Errorf("binary ^GF is unsupported in rasterize mode")
			}
		case "^XA", "^XZ", "^FS":
			origin, unsupported = false, false
		case "^CI":
			utf = args == "28"
		case "~DU":
			path, _, _ := strings.Cut(args, ",")
			embedded[normalizePrinterFontPath(path)] = true
		case "^CW":
			slot, path, ok := strings.Cut(args, ",")
			if !ok || len(slot) != 1 {
				return "", fmt.Errorf("invalid ^CW alias")
			}
			aliases[slot[0]] = l.rasterMatch(path, embedded)
			if aliases[slot[0]] != nil {
				out.WriteString(zpl[from:pos])
				from = end
			}
		case "^CF":
			if len(args) > 0 && aliases[args[0]] != nil {
				return "", fmt.Errorf("rasterized fonts require an explicit ^A field")
			}
		case "^FT", "^FB", "^FH", "^FN", "^FR", "^SN", "^TB":
			unsupported = true
		case "^FO":
			x, y, ok := strings.Cut(args, ",")
			_, ex := strconv.ParseUint(x, 10, 31)
			_, ey := strconv.ParseUint(y, 10, 31)
			origin = ok && ex == nil && ey == nil
			if target != nil {
				// ^A before ^FO is also valid. Retain the origin.
				out.WriteString(zpl[from:start])
				out.WriteString(zpl[pos:end])
				from, start = end, end
			}
		default:
			// A barcode has its own ^FD data. A later custom ^A command
			// must never turn those bytes into a text graphic.
			if strings.HasPrefix(cmd, "^B") && cmd != "^BY" {
				unsupported = true
			}
			if !strings.HasPrefix(cmd, "^A") {
				continue
			}
			parts := strings.SplitN(args, ",", 4)
			target = aliases[cmd[2]]
			if cmd == "^A@" && len(parts) == 4 {
				target = l.rasterMatch(parts[3], embedded)
			}
			if target == nil {
				continue
			}
			if len(parts) < 2 || !strings.EqualFold(parts[0], "N") || (cmd != "^A@" && len(parts) > 3) {
				return "", fmt.Errorf("font %q requires normal orientation and explicit size", target.id)
			}
			height, _ = strconv.Atoi(parts[1])
			width = height
			if len(parts) >= 3 && parts[2] != "" && parts[2] != "0" {
				width, _ = strconv.Atoi(parts[2])
			}
			start = pos
		}
	}
	if target != nil {
		return "", fmt.Errorf("incomplete custom text field")
	}
	if from == 0 {
		return zpl, nil
	}
	out.WriteString(zpl[from:])
	return out.String(), nil
}

func (l *FontLibrary) rasterMatch(path string, embedded map[string]bool) *loadedFont {
	norm := normalizePrinterFontPath(path)
	if embedded[norm] {
		return nil
	}
	return l.matchPrinterName(strings.TrimSpace(path), norm)
}

func fieldEnd(s string, i int) int {
	for i+3 <= len(s) {
		p := strings.IndexByte(s[i:], '^')
		if p < 0 {
			break
		}
		i += p
		if i+3 <= len(s) && strings.EqualFold(s[i:i+3], "^FS") {
			return i
		}
		i++
	}
	return -1
}
