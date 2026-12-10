package driver

import "testing"

func TestApplyOffsetZPL(t *testing.T) {
	in := "^XA^FO20,40^A0N,30,30^FDText ^FO1,2 stays^FS^FT100,200,1^FDHello^FS^FO5,5^GB50,50,2^FS^XZ"

	// Zero offset is a no-op.
	if got := ApplyOffsetZPL(in, 0, 0); got != in {
		t.Fatalf("zero offset modified ZPL: %s", got)
	}

	// Positive shift.
	got := ApplyOffsetZPL(in, 12, 24)
	want := "^XA^FO32,64^A0N,30,30^FDText ^FO1,2 stays^FS^FT112,224,1^FDHello^FS^FO17,29^GB50,50,2^FS^XZ"
	if got != want {
		t.Fatalf("positive shift:\n got: %s\nwant: %s", got, want)
	}

	// Negative shift: hollow ^GB50,50,2 at (5,5) shifted by (-10,-15) -> (-5,-10)
	// Top (y=-10..-8) and left (x=-5..-3) are off-canvas; bottom (x=0..45, y=38..40)
	// and right (x=43..45, y=0..38) remain visible.
	got = ApplyOffsetZPL(in, -10, -15)
	want = "^XA^FO10,25^A0N,30,30^FDText ^FO1,2 stays^FS^FT90,185,1^FDHello^FS^FO0,38^GB45,2,2^FS^FO43,0^GB2,38,2^FS^XZ"
	if got != want {
		t.Fatalf("negative shift:\n got: %s\nwant: %s", got, want)
	}
}

func TestApplyOffsetZPLClipGraphicBox(t *testing.T) {
	// Ruler tick completely shifted off-canvas is dropped instead of piling up at x=0.
	tick := "^XA^FO8,0^GB1,20,2^FS^XZ"
	if got := ApplyOffsetZPL(tick, -16, 0); got != "^XA^XZ" {
		t.Fatalf("off-canvas tick:\n got: %s\nwant: ^XA^XZ", got)
	}

	// Horizontal line partially shifted off-canvas clips cleanly on the left.
	line := "^XA^FO10,50^GB40,1,2^FS^XZ"
	if got := ApplyOffsetZPL(line, -25, 0); got != "^XA^FO0,50^GB25,2,2^FS^XZ" {
		t.Fatalf("clipped line:\n got: %s\nwant: ^XA^FO0,50^GB25,2,2^FS^XZ", got)
	}

	// Border rectangle shifted left only: top/bottom clip on left, left edge dropped, right edge moves full dx.
	border := "^XA^FO8,8^GB797,1203,3^FS^XZ"
	got := ApplyOffsetZPL(border, -160, 0)
	want := "^XA^FO0,8^GB645,3,3^FS^FO0,1208^GB645,3,3^FS^FO642,11^GB3,1197,3^FS^XZ"
	if got != want {
		t.Fatalf("clipped border:\n got: %s\nwant: %s", got, want)
	}
}
