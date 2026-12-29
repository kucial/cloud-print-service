// Package rasteropts defines ZPL text rasterization options shared by the
// server and the renderer without linking the font engine into the queue.
package rasteropts

import "fmt"

// Options distinguishes omitted fields from explicit zeroes in JSON.
type Options struct {
	Supersampling *int    `json:"supersampling,omitempty"`
	Threshold     *int    `json:"threshold,omitempty"`
	Hinting       *string `json:"hinting,omitempty"`
}

// Settings applies to a single render. Its zero value selects the original
// one-sample renderer and the midpoint coverage cutoff.
type Settings struct {
	Supersampling int    `json:"supersampling"`
	Threshold     int    `json:"threshold"`
	Hinting       string `json:"hinting"`
}

func (s Settings) With(o *Options) (Settings, error) {
	if s == (Settings{}) {
		s = Settings{Supersampling: 1, Threshold: 128, Hinting: "none"}
	}
	if o != nil {
		if o.Supersampling != nil {
			s.Supersampling = *o.Supersampling
		}
		if o.Threshold != nil {
			s.Threshold = *o.Threshold
		}
		if o.Hinting != nil {
			s.Hinting = *o.Hinting
		}
	}
	switch s.Supersampling {
	case 1, 2, 4:
	default:
		return Settings{}, fmt.Errorf("rasterize.supersampling must be 1, 2 or 4")
	}
	if s.Threshold < 1 || s.Threshold > 255 {
		return Settings{}, fmt.Errorf("rasterize.threshold must be between 1 and 255")
	}
	switch s.Hinting {
	case "none", "vertical", "full", "truetype":
	default:
		return Settings{}, fmt.Errorf("rasterize.hinting must be none, vertical, full or truetype")
	}
	return s, nil
}
