package render

import (
	"context"
	"encoding/hex"
	"fmt"
	"image"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kucial/cloud-print-service/pkg/render/rasteropts"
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
	return l.FontSampleWithSettings(id, text, size, rasteropts.Settings{})
}

// FontSampleWithSettings applies the same coverage rules as business labels.
func (l *FontLibrary) FontSampleWithSettings(id, text string, size int, settings rasteropts.Settings) (string, int, int, error) {
	settings, err := settings.With(nil)
	if err != nil {
		return "", 0, 0, err
	}
	if l == nil || l.byID[id] == nil {
		return "", 0, 0, fmt.Errorf("unknown raster font %q", id)
	}
	budget := rasterBudget{pixels: maxRasterPixels, settings: settings}
	return l.byID[id].graphic(text, size, size, &budget)
}

const maxRasterPixels = 16 << 20

type rasterBudget struct {
	settings rasteropts.Settings
	pixels   int
	fields   int
}

func (b *rasterBudget) reserveField() error {
	if b.fields >= 4096 {
		return fmt.Errorf("too many rasterized fields")
	}
	b.fields++
	return nil
}

// Keep measurement, wrapping and glyph origins in printer dots. Only the
// outline drawing surface is supersampled.
type textFace struct {
	font.Face
	high               font.Face
	ascent, lineHeight int
}

func (f *textFace) Close() error {
	if f.high != nil {
		f.high.Close()
	}
	return f.Face.Close()
}

// rasterFace uses a per-field face (opentype faces have mutable glyph buffers).
// The font size and horizontal scale are expressed in printhead dots.
func (f *loadedFont) rasterFace(text string, h, w int, opts rasteropts.Settings) (*textFace, error) {
	if f.face == nil {
		return nil, fmt.Errorf("font %q unavailable for rasterization", f.id)
	}
	if h < 1 || h > 1024 || w < 1 || w > 1024 || len(text) > 4096 ||
		!utf8.ValidString(text) || strings.ContainsAny(text, "\r\n\t") {
		return nil, fmt.Errorf("invalid raster text or dimensions for %q", f.id)
	}
	// Read the unrounded metrics so all hinted modes have the same baseline.
	metrics, err := f.face.Metrics(nil, fixed.I(h), font.HintingNone)
	if err != nil {
		return nil, err
	}
	if opts.Hinting == "truetype" {
		return f.instructionFace(text, h, opts.Supersampling, metrics)
	}
	hint := font.HintingNone
	if opts.Hinting == "full" {
		hint = font.HintingFull
	}
	face, err := opentype.NewFace(f.face, &opentype.FaceOptions{Size: float64(h), DPI: 72, Hinting: hint})
	if err != nil {
		return nil, err
	}
	for _, r := range text {
		if _, ok := face.GlyphAdvance(r); !ok {
			face.Close()
			return nil, fmt.Errorf("font %q has no glyph for %U", f.id, r)
		}
	}
	result := &textFace{Face: face, ascent: metrics.Ascent.Ceil(), lineHeight: metrics.Height.Ceil()}
	if opts.Hinting == "vertical" || opts.Hinting == "full" {
		result.ascent = metrics.Ascent.Round()
		result.lineHeight = metrics.Height.Round()
	}
	if opts.Supersampling > 1 {
		result.high, err = opentype.NewFace(f.face, &opentype.FaceOptions{Size: float64(h * opts.Supersampling), DPI: 72})
		if err != nil {
			face.Close()
			return nil, err
		}
	}
	return result, nil
}

func (f *loadedFont) graphic(text string, h, w int, budget *rasterBudget) (string, int, int, error) {
	face, err := f.rasterFace(text, h, w, budget.settings)
	if err != nil {
		return "", 0, 0, err
	}
	defer face.Close()
	mask, err := textMask(face, text, h, w, budget)
	if err != nil {
		return "", 0, 0, err
	}
	return encodeMask(mask), (mask.Rect.Dx() + 7) / 8 * 8, mask.Rect.Dy(), nil
}

func scaledWidth(sw, h, w int) int {
	return int((int64(sw)*int64(w) + int64(h) - 1) / int64(h))
}

func textMask(face *textFace, text string, h, w int, budget *rasterBudget) (*image.Alpha, error) {
	b, _ := font.BoundString(face, text)
	x0 := min(0, b.Min.X.Floor())
	y0 := min(-face.ascent, b.Min.Y.Floor())
	sw := max(1, b.Max.X.Ceil()-x0)
	sh := max(1, b.Max.Y.Ceil()-y0)
	dw := scaledWidth(sw, h, w)
	n := budget.settings.Supersampling
	if max(sw, dw, sh) > 16384 || max(sw*n*n, dw) > budget.pixels/sh {
		return nil, fmt.Errorf("rasterized text exceeds pixel budget")
	}
	budget.pixels -= max(sw*n*n, dw) * sh
	mask := image.NewAlpha(image.Rect(0, 0, sw*n, sh*n))
	d := font.Drawer{Dst: mask, Src: image.Opaque, Face: face, Dot: fixed.P(-x0, -y0)}
	if n == 1 {
		d.DrawString(text)
	} else {
		d.Face = face.high
		d.Dot.Y *= fixed.Int26_6(n)
		pen, prev := d.Dot.X, rune(-1)
		for _, r := range text {
			if prev >= 0 {
				pen += face.Kern(prev, r)
			}
			d.Dot.X = pen * fixed.Int26_6(n)
			d.DrawString(string(r))
			advance, _ := face.GlyphAdvance(r)
			pen += advance
			prev = r
		}
		mask = averageCoverage(mask, n)
	}
	if dw != sw {
		scaled := image.NewAlpha(image.Rect(0, 0, dw, sh))
		draw.BiLinear.Scale(scaled, scaled.Bounds(), mask, mask.Bounds(), draw.Src, nil)
		mask = scaled
	}
	// Apply the cutoff just once so ^FB alignment and ^GF agree on visible ink.
	for i, coverage := range mask.Pix {
		if int(coverage) < budget.settings.Threshold {
			mask.Pix[i] = 0
		}
	}
	return mask, nil
}

// Average each n×n square before reducing the image to one bit per dot.
func averageCoverage(src *image.Alpha, n int) *image.Alpha {
	dst := image.NewAlpha(image.Rect(0, 0, src.Rect.Dx()/n, src.Rect.Dy()/n))
	for y := range dst.Rect.Dy() {
		for x := range dst.Rect.Dx() {
			sum := 0
			for row := range n {
				i := (y*n+row)*src.Stride + x*n
				for _, v := range src.Pix[i : i+n] {
					sum += int(v)
				}
			}
			dst.Pix[y*dst.Stride+x] = byte((sum + n*n/2) / (n * n))
		}
	}
	return dst
}

func encodeMask(mask *image.Alpha) string {
	dw, sh := mask.Rect.Dx(), mask.Rect.Dy()
	stride := (dw + 7) / 8
	bits := make([]byte, stride*sh)
	for y := range sh {
		for x := range dw {
			if mask.Pix[y*mask.Stride+x] != 0 {
				bits[y*stride+x/8] |= 0x80 >> uint(x%8)
			}
		}
	}
	return fmt.Sprintf("^GFA,%d,%d,%d,%s^FS", len(bits), len(bits), stride, strings.ToUpper(hex.EncodeToString(bits)))
}

// Rasterize replaces explicit custom text fields, including ^FB blocks. Copy
// untouched spans from the original input, including barcode data and graphics.
// Never use the preview fallback font or inject a ~DU download in print data.
func (l *FontLibrary) Rasterize(ctx context.Context, zpl string) (string, error) {
	return l.RasterizeWithSettings(ctx, zpl, rasteropts.Settings{})
}

// RasterizeWithSettings uses the supplied settings for this label only.
func (l *FontLibrary) RasterizeWithSettings(ctx context.Context, zpl string, settings rasteropts.Settings) (string, error) {
	settings, err := settings.With(nil)
	if err != nil {
		return "", err
	}
	if l.Len() == 0 {
		return "", fmt.Errorf("no render.fonts configured for rasterization")
	}
	var out strings.Builder
	var aliases [256]*loadedFont
	embedded := map[string]bool{}
	var target *loadedFont
	var height, width, from int
	var unsupported, utf bool
	// Delay removing field commands until the font is known. ^FO, ^FB and
	// ^A may appear in different orders, including before an unregistered font.
	type command struct {
		start, end int
		name       string
	}
	var commands []command
	var origin, block command
	flush := func(matched bool) {
		for _, c := range commands {
			if matched || c.name == "^CW" {
				out.WriteString(zpl[from:c.start])
				from = c.end
			}
		}
		commands = commands[:0]
		origin, block = command{}, command{}
		unsupported = false
	}
	budget := rasterBudget{pixels: maxRasterPixels, settings: settings}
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
				if cmd != "^FD" || origin.name == "" || unsupported {
					return "", fmt.Errorf("font %q requires simple ^FO and ^FD text", target.id)
				}
				text := zpl[i:end]
				if !utf && len(text) != utf8.RuneCountInString(text) {
					return "", fmt.Errorf("non-ASCII raster text requires ^CI28")
				}
				if err := budget.reserveField(); err != nil {
					return "", err
				}
				args := strings.TrimSpace(zpl[origin.start+3 : origin.end])
				x, y, ok := strings.Cut(args, ",")
				left, ex := strconv.ParseUint(x, 10, 31)
				top, ey := strconv.ParseUint(y, 10, 31)
				if !ok || ex != nil || ey != nil {
					return "", fmt.Errorf("invalid raster ^FO origin")
				}
				var graphic string
				var err error
				if block.name != "" {
					params := strings.TrimSpace(zpl[block.start+3 : block.end])
					graphic, err = target.blockGraphic(ctx, text, height, width, int(left), int(top), params, &budget)
				} else {
					graphic, _, _, err = target.graphic(text, height, width, &budget)
					graphic = zpl[origin.start:origin.end] + graphic
				}
				if err != nil {
					return "", err
				}
				flush(true)
				out.WriteString(zpl[from:pos])
				out.WriteString(graphic)
				from = end + 3
				target = nil
			} else {
				flush(false)
			}
			i = end + 3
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
		if target != nil && cmd != "^FO" && cmd != "^FB" {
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
			flush(false)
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
				if len(commands) == 0 {
					out.WriteString(zpl[from:pos])
					from = end
				} else {
					commands = append(commands, command{pos, end, cmd})
				}
			}
		case "^CF":
			if len(args) > 0 && aliases[args[0]] != nil {
				return "", fmt.Errorf("rasterized fonts require an explicit ^A field")
			}
		case "^FT", "^FH", "^FN", "^FR", "^SN", "^TB":
			unsupported = true
		case "^FO", "^FB":
			slot := &origin
			if cmd == "^FB" {
				slot = &block
			}
			if slot.name != "" {
				unsupported = true
				continue
			}
			*slot = command{pos, end, cmd}
			commands = append(commands, *slot)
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
			commands = append(commands, command{pos, end, cmd})
		}
	}
	if target != nil {
		return "", fmt.Errorf("incomplete custom text field")
	}
	flush(false)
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
