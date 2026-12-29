package render

import (
	"context"
	"fmt"
	"image"
	"strconv"
	"strings"

	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
)

// ^FBwidth,maxLines,extraLineSpacing,justification,hangingIndent.
type fieldBlock struct {
	width, lines, spacing, indent int
	align                         string
}

func parseFieldBlock(args string) (fieldBlock, error) {
	b := fieldBlock{lines: 1, align: "L"}
	parts := strings.SplitN(args, ",", 6)
	if len(parts) > 5 {
		return b, fmt.Errorf("too many ^FB parameters")
	}
	for i, s := range parts {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if i == 3 {
			b.align = strings.ToUpper(s)
			if len(b.align) != 1 || !strings.Contains("LCRJ", b.align) {
				return b, fmt.Errorf("invalid ^FB alignment %q", s)
			}
			continue
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return b, fmt.Errorf("invalid ^FB number %q", s)
		}
		switch i {
		case 0:
			b.width = n
		case 1:
			b.lines = n
		case 2:
			b.spacing = n
		case 4:
			b.indent = n
		}
	}
	if b.width < 1 || b.width > 16384 || b.lines < 1 || b.lines > 9999 ||
		b.spacing < -9999 || b.spacing > 9999 || b.indent < 0 || b.indent > 9999 || b.indent >= b.width {
		return b, fmt.Errorf("invalid ^FB dimensions, line count, spacing or indent")
	}
	return b, nil
}

// Track the same kerned glyph bounds as textMask, without measuring every
// growing prefix again. Break long identifiers only at rune boundaries.
func fitLine(face font.Face, s string, h, w, limit int) (line, rest string, err error) {
	var advance, left, right fixed.Int26_6
	prev := rune(-1)
	lastSpace := -1
	for i, r := range s {
		if r == ' ' {
			lastSpace = i
		}
		if prev >= 0 {
			advance += face.Kern(prev, r)
		}
		bounds, a, _ := face.GlyphBounds(r)
		if !bounds.Empty() {
			left = min(left, advance+bounds.Min.X)
			right = max(right, advance+bounds.Max.X)
			if scaledWidth(right.Ceil()-left.Floor(), h, w) > limit {
				if lastSpace > 0 {
					i = lastSpace
				}
				if i == 0 {
					return "", "", fmt.Errorf("glyph does not fit ^FB width")
				}
				return strings.TrimRight(s[:i], " "), strings.TrimLeft(s[i:], " "), nil
			}
		}
		advance += a
		prev = r
	}
	return s, "", nil
}

// Align visible dots, excluding side bearings and the byte padding added by ^GF.
func trimInk(m *image.Alpha) *image.Alpha {
	left, right := m.Rect.Dx(), 0
	for y := range m.Rect.Dy() {
		for x := range m.Rect.Dx() {
			if m.Pix[y*m.Stride+x] != 0 {
				left = min(left, x)
				right = max(right, x+1)
			}
		}
	}
	if left >= right {
		return m
	}
	return m.SubImage(image.Rect(left, 0, right, m.Rect.Dy())).(*image.Alpha)
}

// The last line of a justified block stays left aligned. Other lines use
// whole-dot gaps with the rounding remainder distributed across the line.
func blockMask(face *textFace, line string, h, w, limit int, justify bool, budget *rasterBudget) (*image.Alpha, error) {
	if !justify || !strings.Contains(line, " ") {
		m, err := textMask(face, line, h, w, budget)
		if err != nil {
			return nil, err
		}
		return trimInk(m), nil
	}
	var words []*image.Alpha
	height, space := 0, limit
	for word := range strings.SplitSeq(line, " ") {
		if word == "" {
			continue
		}
		m, err := textMask(face, word, h, w, budget)
		if err != nil {
			return nil, err
		}
		m = trimInk(m)
		space -= m.Rect.Dx()
		height = max(height, m.Rect.Dy())
		words = append(words, m)
	}
	if len(words) < 2 {
		return nil, fmt.Errorf("invalid justified line")
	}
	if space < 0 || limit > budget.pixels/height {
		return nil, fmt.Errorf("justified ^FB exceeds width or pixel budget")
	}
	budget.pixels -= limit * height
	m := image.NewAlpha(image.Rect(0, 0, limit, height))
	x := 0
	for i, word := range words {
		start := x + i*space/(len(words)-1)
		for y := range word.Rect.Dy() {
			copy(m.Pix[y*m.Stride+start:], word.Pix[y*word.Stride:y*word.Stride+word.Rect.Dx()])
		}
		x += word.Rect.Dx()
	}
	return m, nil
}

var blockEscapes = strings.NewReplacer("\r", "", "\n", "", `\\`, `\`, `\&`, "\n")

func (f *loadedFont) blockGraphic(ctx context.Context, text string, h, w, x, y int, args string, budget *rasterBudget) (string, error) {
	b, err := parseFieldBlock(args)
	if err != nil {
		return "", err
	}
	if len(text) > 4096 || x > 32000 || y > 32000 {
		return "", fmt.Errorf("invalid ^FB text length or origin")
	}
	text = strings.TrimSuffix(blockEscapes.Replace(text), "\n")
	face, err := f.rasterFace(strings.ReplaceAll(text, "\n", " "), h, w, budget.settings)
	if err != nil {
		return "", err
	}
	defer face.Close()
	step := face.lineHeight + b.spacing
	var out strings.Builder
	row := 0
	paragraphs := strings.Split(text, "\n")
	for i, paragraph := range paragraphs {
		rest := strings.Trim(paragraph, " ")
		for {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if row >= b.lines {
				return "", fmt.Errorf("text exceeds ^FB limit of %d lines", b.lines)
			}
			indent := 0
			if row > 0 {
				if err := budget.reserveField(); err != nil {
					return "", err
				}
				if step <= 0 || y+step > 32000 {
					return "", fmt.Errorf("invalid ^FB row position")
				}
				y += step
				indent = b.indent
			}
			row++
			available := b.width - indent
			line, tail, err := fitLine(face, rest, h, w, available)
			if err != nil {
				return "", err
			}
			if line != "" {
				justify := b.align == "J" && (tail != "" || i < len(paragraphs)-1)
				mask, err := blockMask(face, line, h, w, available, justify, budget)
				if err != nil {
					return "", err
				}
				if mask.Rect.Dx() > available {
					return "", fmt.Errorf("rendered text exceeds ^FB width")
				}
				left := x + indent
				switch b.align {
				case "C":
					left += (available - mask.Rect.Dx()) / 2
				case "R":
					left += available - mask.Rect.Dx()
				}
				if left > 32000 {
					return "", fmt.Errorf("invalid ^FB column position")
				}
				fmt.Fprintf(&out, "^FO%d,%d%s", left, y, encodeMask(mask))
			}
			if tail == "" {
				break
			}
			rest = tail
		}
	}
	return out.String(), nil
}
