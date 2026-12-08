package qr

import (
	"strings"
	"testing"
)

// The encoder's output was checked against Apple's CoreImage QR detector
// for texts of 1 to 170 bytes (versions 1 to 9). These tests pin structure.
func TestEncodeStructure(t *testing.T) {
	for _, tc := range []struct {
		text string
		ver  int
	}{{"A", 1}, {"http://10.0.42.146/", 2}, {strings.Repeat("x", 120), 7}, {strings.Repeat("y", 180), 9}} {
		c, err := Encode(tc.text)
		if err != nil {
			t.Fatal(err)
		}
		if c.Version != tc.ver || c.Size != 17+4*tc.ver {
			t.Errorf("%d bytes: version %d size %d", len(tc.text), c.Version, c.Size)
		}
		// Finder pattern corners and the dark module.
		for _, p := range [][2]int{{0, 0}, {c.Size - 1, 0}, {0, c.Size - 1}, {8, c.Size - 8}} {
			if !c.Dark(p[0], p[1]) {
				t.Errorf("module %v should be dark", p)
			}
		}
		if !strings.HasPrefix(c.SVG(), "<svg") {
			t.Error("svg")
		}
	}
	if _, err := Encode(strings.Repeat("z", 200)); err != ErrTooLong {
		t.Fatal(err)
	}
}
