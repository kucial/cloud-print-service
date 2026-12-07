package escpos

import (
	"bytes"
	"strings"
	"testing"
)

func TestCode128LengthClampedTo255(t *testing.T) {
	longData := strings.Repeat("A", 300)
	out := New().Code128(longData, 60).Bytes()

	// Locate GS k 73 <len>
	prefix := []byte{0x1d, 'k', 73}
	idx := bytes.Index(out, prefix)
	if idx < 0 {
		t.Fatalf("GS k 73 command not found in %x", out)
	}
	if idx+len(prefix) >= len(out) {
		t.Fatalf("missing length byte after GS k 73")
	}
	gotLen := int(out[idx+len(prefix)])
	payload := out[idx+len(prefix)+1:]
	if gotLen != 255 {
		t.Fatalf("length byte = %d, want 255", gotLen)
	}
	if len(payload) != 255 {
		t.Fatalf("payload len = %d, want 255", len(payload))
	}
	if !bytes.HasPrefix(payload, []byte("{B")) {
		t.Fatalf("payload missing code set B prefix: %q", payload[:2])
	}
}

func TestCode128ShortPayload(t *testing.T) {
	out := New().Code128("12345", 50).Bytes()
	prefix := []byte{0x1d, 'k', 73}
	idx := bytes.Index(out, prefix)
	if idx < 0 {
		t.Fatalf("GS k 73 command not found in %x", out)
	}
	gotLen := int(out[idx+len(prefix)])
	payload := string(out[idx+len(prefix)+1:])
	if gotLen != 7 || payload != "{B12345" {
		t.Fatalf("got len=%d payload=%q, want 7 / {B12345", gotLen, payload)
	}
}
