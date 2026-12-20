package main

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"image"
	"image/color"
	stddraw "image/draw"
	"image/png"
	"math"

	xdraw "golang.org/x/image/draw"
)

// Supplied Windows tray assets, with 16/20/24/32 px entries for shell scaling.
//
//go:embed tray-icons/connected.ico
var trayConnectedICO []byte

//go:embed tray-icons/disconnected.ico
var trayDisconnectedICO []byte

//go:embed tray-icons/warning.ico
var trayWarningICO []byte

//go:embed tray-icons/paused.ico
var trayPausedICO []byte

//go:embed tray-icons/settings.ico
var traySettingsICO []byte

//go:embed tray-icons/default.ico
var trayDefaultICO []byte

// Tray icon colours by phase, the same as the dots in the panel.
var phaseColors = map[string]color.NRGBA{
	phaseConnected:  {0x34, 0xc7, 0x59, 0xff},
	phaseStarting:   {0xff, 0x9f, 0x0a, 0xff},
	phaseNoPrinters: {0xff, 0x9f, 0x0a, 0xff},
	phaseAuthError:  {0xff, 0x3b, 0x30, 0xff},
	phaseError:      {0xff, 0x3b, 0x30, 0xff},
	phaseBlocked:    {0xff, 0x3b, 0x30, 0xff},
	phaseNeedsSetup: {0x8e, 0x8e, 0x93, 0xff},
}

// iconPNG is the tray icon for macOS and Linux.
func iconPNG(phase string) []byte {
	var buf bytes.Buffer
	_ = png.Encode(&buf, printerIcon(64, phase))
	return buf.Bytes()
}

// iconICO returns the supplied Windows tray asset for the current agent phase.
func iconICO(phase string) []byte {
	var asset []byte
	switch phase {
	case phaseConnected:
		asset = trayConnectedICO
	case phaseAuthError, phaseError:
		asset = trayDisconnectedICO
	case phaseStarting, phaseNoPrinters:
		asset = trayWarningICO
	case phaseBlocked:
		asset = trayPausedICO
	case phaseNeedsSetup:
		asset = traySettingsICO
	default:
		asset = trayDefaultICO
	}
	return append([]byte(nil), asset...)
}

// dib encodes img as an icon image: BITMAPINFOHEADER (double height, for the mask),
// bottom-up BGRA pixels, then an all-zero AND mask (alpha does the masking).
func dib(img *image.NRGBA) []byte {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	maskRow := ((w + 31) / 32) * 4
	var buf bytes.Buffer
	le := binary.LittleEndian
	_ = binary.Write(&buf, le, struct {
		Size                  uint32
		Width, Height         int32
		Planes, BitCount      uint16
		Compression, Image    uint32
		XPels, YPels          int32
		ClrUsed, ClrImportant uint32
	}{40, int32(w), int32(2 * h), 1, 32, 0, uint32(w*h*4 + maskRow*h), 0, 0, 0, 0})
	for y := h - 1; y >= 0; y-- {
		for x := 0; x < w; x++ {
			c := img.NRGBAAt(x, y)
			buf.Write([]byte{c.B, c.G, c.R, c.A})
		}
	}
	buf.Write(make([]byte, maskRow*h))
	return buf.Bytes()
}

func colorFor(phase string) color.NRGBA {
	if c, ok := phaseColors[phase]; ok {
		return c
	}
	return phaseColors[phaseNeedsSetup]
}

func markerColor(phase string) color.NRGBA {
	switch phase {
	case phaseConnected:
		return color.NRGBA{0x34, 0xc7, 0x59, 0xff}
	case phaseAuthError, phaseError:
		return color.NRGBA{0xff, 0x3b, 0x30, 0xff}
	case phaseStarting, phaseNoPrinters:
		return color.NRGBA{0xff, 0x9f, 0x0a, 0xff}
	default:
		return color.NRGBA{0x8e, 0x8e, 0x93, 0xff}
	}
}

// printerIcon follows the tray reference with a blue printer tile and a small
// state marker. It is rendered at 4x and reduced for readable 16 px and 32 px
// taskbar assets.
func printerIcon(size int, phase string) *image.NRGBA {
	s := size * 4
	img := image.NewNRGBA(image.Rect(0, 0, s, s))
	fillRounded(img, image.Rect(s/16, s/16, s-s/16, s-s/16), float64(s)/6, color.NRGBA{0x0a, 0x5f, 0xb8, 0xff})
	fillRounded(img, image.Rect(s*22/100, s*35/100, s*78/100, s*72/100), float64(s)/12, color.NRGBA{0xf8, 0xfb, 0xff, 0xff})
	fillRounded(img, image.Rect(s*34/100, s*17/100, s*66/100, s*38/100), float64(s)/20, color.NRGBA{0xff, 0xff, 0xff, 0xff})
	fillRounded(img, image.Rect(s*31/100, s*67/100, s*69/100, s*88/100), float64(s)/24, color.NRGBA{0xff, 0xff, 0xff, 0xff})
	fillIconRect(img, image.Rect(s*39/100, s*74/100, s*61/100, s*78/100), color.NRGBA{0x4b, 0x9b, 0xdc, 0xff})
	fillIconRect(img, image.Rect(s*37/100, s*81/100, s*63/100, s*85/100), color.NRGBA{0x4b, 0x9b, 0xdc, 0xff})

	cx, cy, radius := s*78/100, s*78/100, s*17/100
	fillCircle(img, cx, cy, radius+maxInt(2, s/80), color.NRGBA{0xff, 0xff, 0xff, 0xff})
	fillCircle(img, cx, cy, radius, markerColor(phase))
	switch phase {
	case phaseConnected:
		drawCheck(img, cx, cy, radius)
	case phaseAuthError, phaseError:
		drawX(img, cx, cy, radius)
	case phaseStarting, phaseNoPrinters:
		drawBang(img, cx, cy, radius)
	default:
		drawPause(img, cx, cy, radius)
	}
	out := image.NewNRGBA(image.Rect(0, 0, size, size))
	xdraw.CatmullRom.Scale(out, out.Bounds(), img, img.Bounds(), xdraw.Over, nil)
	return out
}

func fillIconRect(img *image.NRGBA, r image.Rectangle, c color.NRGBA) {
	stddraw.Draw(img, r, &image.Uniform{C: c}, image.Point{}, stddraw.Src)
}

func fillRounded(img *image.NRGBA, r image.Rectangle, radius float64, c color.NRGBA) {
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			dx := math.Max(math.Max(float64(r.Min.X+int(radius)-x), 0), math.Max(float64(x-(r.Max.X-int(radius)-1)), 0))
			dy := math.Max(math.Max(float64(r.Min.Y+int(radius)-y), 0), math.Max(float64(y-(r.Max.Y-int(radius)-1)), 0))
			if dx*dx+dy*dy <= radius*radius {
				img.SetNRGBA(x, y, c)
			}
		}
	}
}

func fillCircle(img *image.NRGBA, cx, cy int, radius int, c color.NRGBA) {
	r2 := radius * radius
	for y := cy - radius; y <= cy+radius; y++ {
		for x := cx - radius; x <= cx+radius; x++ {
			if (x-cx)*(x-cx)+(y-cy)*(y-cy) <= r2 {
				if image.Pt(x, y).In(img.Bounds()) {
					img.SetNRGBA(x, y, c)
				}
			}
		}
	}
}

func drawCheck(img *image.NRGBA, cx, cy, radius int) {
	line(img, cx-radius/2, cy, cx-radius/8, cy+radius/3, color.NRGBA{0xff, 0xff, 0xff, 0xff}, maxInt(2, radius/5))
	line(img, cx-radius/8, cy+radius/3, cx+radius/2, cy-radius/2, color.NRGBA{0xff, 0xff, 0xff, 0xff}, maxInt(2, radius/5))
}

func drawX(img *image.NRGBA, cx, cy, radius int) {
	line(img, cx-radius/2, cy-radius/2, cx+radius/2, cy+radius/2, color.NRGBA{0xff, 0xff, 0xff, 0xff}, maxInt(2, radius/5))
	line(img, cx+radius/2, cy-radius/2, cx-radius/2, cy+radius/2, color.NRGBA{0xff, 0xff, 0xff, 0xff}, maxInt(2, radius/5))
}

func drawBang(img *image.NRGBA, cx, cy, radius int) {
	line(img, cx, cy-radius/2, cx, cy+radius/6, color.NRGBA{0xff, 0xff, 0xff, 0xff}, maxInt(2, radius/5))
	fillCircle(img, cx, cy+radius/2, maxInt(2, radius/7), color.NRGBA{0xff, 0xff, 0xff, 0xff})
}

func drawPause(img *image.NRGBA, cx, cy, radius int) {
	fillIconRect(img, image.Rect(cx-radius/3, cy-radius/2, cx-radius/10, cy+radius/2), color.NRGBA{0xff, 0xff, 0xff, 0xff})
	fillIconRect(img, image.Rect(cx+radius/10, cy-radius/2, cx+radius/3, cy+radius/2), color.NRGBA{0xff, 0xff, 0xff, 0xff})
}

func line(img *image.NRGBA, x0, y0, x1, y1 int, c color.NRGBA, width int) {
	steps := maxInt(absInt(x1-x0), absInt(y1-y0))
	for i := 0; i <= steps; i++ {
		x := x0 + (x1-x0)*i/maxInt(1, steps)
		y := y0 + (y1-y0)*i/maxInt(1, steps)
		fillCircle(img, x, y, width/2, c)
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
