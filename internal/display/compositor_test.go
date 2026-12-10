package display

import "testing"

// Commands that set an opacity ask for a repaint (sway 1.10 doesn't draw a
// borderless window's new opacity by itself, issue #1); others don't. With
// no sway to talk to, the command fails but the repaint is still asked for.
func TestSwayRepaintsAfterOpacity(t *testing.T) {
	n := 0
	s := &Sway{RuntimeDir: t.TempDir(), Repaint: func() error { n++; return nil }}
	s.Run("workspace rn-idle")
	if n != 0 {
		t.Fatalf("repainted %d times for a workspace switch", n)
	}
	s.Run("[con_id=7] opacity 0.50; workspace rn-web")
	if n != 1 {
		t.Fatalf("repainted %d times after an opacity change, want 1", n)
	}
}
