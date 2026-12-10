package driver

import (
	"strconv"
	"strings"
)

// ApplyOffsetZPL shifts every ^FOx,y[,z] and ^FTx,y[,z] field-origin command in a ZPL
// document by (dxDots, dyDots), clamping coordinates at >= 0.
//
// This applies print offsets purely in software without sending ^LT/^LS/^JUS to the
// printer, so the printer's own NVRAM configuration (and any other system sharing the
// printer) stays untouched. Field data (^FD...^FS) and graphic payloads (^GF...) are
// passed through verbatim.
func ApplyOffsetZPL(zpl string, dxDots, dyDots int) string {
	if (dxDots == 0 && dyDots == 0) || zpl == "" {
		return zpl
	}
	var out strings.Builder
	out.Grow(len(zpl) + 32)
	i := 0
	for i < len(zpl) {
		if zpl[i] != '^' || i+2 >= len(zpl) {
			out.WriteByte(zpl[i])
			i++
			continue
		}
		c1 := toUpperASCII(zpl[i+1])
		c2 := toUpperASCII(zpl[i+2])

		// Never rewrite inside ^FD...^FS field data.
		if c1 == 'F' && c2 == 'D' {
			end := findNextZPLCmd(zpl, i+3, 'F', 'S')
			if end < 0 {
				out.WriteString(zpl[i:])
				return out.String()
			}
			out.WriteString(zpl[i:end])
			i = end
			continue
		}

		// Never rewrite inside ^GF graphic data: skip to next '^' or '~'.
		if c1 == 'G' && c2 == 'F' {
			next := i + 3
			for next < len(zpl) && zpl[next] != '^' && zpl[next] != '~' {
				next++
			}
			out.WriteString(zpl[i:next])
			i = next
			continue
		}

		if c1 == 'F' && (c2 == 'O' || c2 == 'T') {
			j := i + 3
			x, xEnd, hasX := parseIntToken(zpl, j)
			if hasX && xEnd < len(zpl) && zpl[xEnd] == ',' {
				y, yEnd, hasY := parseIntToken(zpl, xEnd+1)
				if hasY {
					nx := x + dxDots
					ny := y + dyDots
					// When a ^FOx,y^GBw,h[,t[,c[,r]]]^FS box shifts across x<0 or y<0,
					// clip its geometry against (0,0) instead of clamping its origin to 0
					// (which would leave the opposite edges unshifted and pile up ticks at 0).
					if c2 == 'O' && (nx < 0 || ny < 0) {
						if clipped, nextIdx, ok := tryClipGraphicBox(zpl, yEnd, nx, ny); ok {
							out.WriteString(clipped)
							i = nextIdx
							continue
						}
					}
					if nx < 0 {
						nx = 0
					}
					if ny < 0 {
						ny = 0
					}
					out.WriteString(zpl[i : i+3])
					out.WriteString(strconv.Itoa(nx))
					out.WriteByte(',')
					out.WriteString(strconv.Itoa(ny))
					i = yEnd
					continue
				}
			}
		}

		out.WriteByte(zpl[i])
		i++
	}
	return out.String()
}

func toUpperASCII(b byte) byte {
	if b >= 'a' && b <= 'z' {
		return b - 'a' + 'A'
	}
	return b
}

func parseIntToken(s string, start int) (val, end int, ok bool) {
	i := start
	for i < len(s) && s[i] == ' ' {
		i++
	}
	numStart := i
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	digitStart := i
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == digitStart {
		return 0, start, false
	}
	n, err := strconv.Atoi(s[numStart:i])
	if err != nil {
		return 0, start, false
	}
	return n, i, true
}

func findNextZPLCmd(s string, start int, c1, c2 byte) int {
	for i := start; i+2 < len(s); i++ {
		if s[i] == '^' && toUpperASCII(s[i+1]) == c1 && toUpperASCII(s[i+2]) == c2 {
			return i
		}
	}
	return -1
}

// tryClipGraphicBox checks whether zpl[afterY:] is immediately followed by
// ^GBw,h[,t[,c[,r]]]^FS (with optional whitespace), and if so returns the ZPL
// fragment clipped to x >= 0, y >= 0 along with the index right after ^FS.
func tryClipGraphicBox(zpl string, afterY, nx, ny int) (string, int, bool) {
	pos := skipSpaces(zpl, afterY)
	// Do not clip if ^FO has a non-zero justification parameter (3rd arg).
	if pos < len(zpl) && zpl[pos] == ',' {
		z, zEnd, hasZ := parseIntToken(zpl, pos+1)
		if !hasZ || z != 0 {
			return "", 0, false
		}
		pos = skipSpaces(zpl, zEnd)
	}
	if pos+3 > len(zpl) || zpl[pos] != '^' || toUpperASCII(zpl[pos+1]) != 'G' || toUpperASCII(zpl[pos+2]) != 'B' {
		return "", 0, false
	}
	paramStart := pos + 3
	paramEnd := paramStart
	for paramEnd < len(zpl) && zpl[paramEnd] != '^' && zpl[paramEnd] != '~' {
		paramEnd++
	}
	fsPos := paramEnd
	if fsPos+3 > len(zpl) || zpl[fsPos] != '^' || toUpperASCII(zpl[fsPos+1]) != 'F' || toUpperASCII(zpl[fsPos+2]) != 'S' {
		return "", 0, false
	}
	nextIdx := fsPos + 3

	// Parse ^GBw,h,t,c,r (all parameters optional per ZPL spec).
	parts := strings.Split(strings.TrimSpace(zpl[paramStart:paramEnd]), ",")
	parseOptInt := func(idx, def int) (int, bool) {
		if idx >= len(parts) {
			return def, true
		}
		s := strings.TrimSpace(parts[idx])
		if s == "" {
			return def, true
		}
		v, err := strconv.Atoi(s)
		if err != nil {
			return 0, false
		}
		return v, true
	}
	t, ok := parseOptInt(2, 1)
	if !ok || t < 1 {
		t = 1
	}
	w, ok := parseOptInt(0, t)
	if !ok {
		return "", 0, false
	}
	h, ok := parseOptInt(1, t)
	if !ok {
		return "", 0, false
	}
	color := ""
	if len(parts) > 3 {
		c := strings.ToUpper(strings.TrimSpace(parts[3]))
		if c == "W" {
			color = ",W"
		}
	}

	// Per ZPL spec, effective box width and height are at least the border thickness.
	ew := max(w, t)
	eh := max(h, t)
	if nx+ew <= 0 || ny+eh <= 0 {
		return "", nextIdx, true
	}

	var b strings.Builder
	emitRect := func(rx, ry, rw, rh int) {
		if rw <= 0 || rh <= 0 {
			return
		}
		cx := max(0, rx)
		cy := max(0, ry)
		cw := rx + rw - cx
		ch := ry + rh - cy
		if cw <= 0 || ch <= 0 {
			return
		}
		ft := min(cw, ch)
		b.WriteString("^FO")
		b.WriteString(strconv.Itoa(cx))
		b.WriteByte(',')
		b.WriteString(strconv.Itoa(cy))
		b.WriteString("^GB")
		b.WriteString(strconv.Itoa(cw))
		b.WriteByte(',')
		b.WriteString(strconv.Itoa(ch))
		b.WriteByte(',')
		b.WriteString(strconv.Itoa(ft))
		b.WriteString(color)
		b.WriteString("^FS")
	}

	if t*2 >= ew || t*2 >= eh {
		// Solid filled box / line.
		emitRect(nx, ny, ew, eh)
	} else {
		// Hollow box: decompose into 4 non-overlapping edges so off-canvas edges disappear
		// instead of piling up at x=0 or y=0.
		emitRect(nx, ny, ew, t)            // top
		emitRect(nx, ny+eh-t, ew, t)       // bottom
		emitRect(nx, ny+t, t, eh-2*t)      // left
		emitRect(nx+ew-t, ny+t, t, eh-2*t) // right
	}
	return b.String(), nextIdx, true
}

func skipSpaces(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	return i
}
