package sources

import (
	"path/filepath"
	"testing"
)

type nopSwitch struct{}

func (nopSwitch) Show(Source) error { return nil }
func (nopSwitch) Restart() error    { return nil }

func TestRememberSource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source")
	m := NewManager(nopSwitch{})
	if got := m.Remember(path); got != "" {
		t.Fatalf("fresh: %q", got)
	}
	if err := m.Select("Web"); err != nil {
		t.Fatal(err)
	}
	if m.Select("nope") == nil {
		t.Fatal("unknown source accepted")
	}
	// After a restart the choice is still there.
	if got := NewManager(nopSwitch{}).Remember(path); got != "Web" {
		t.Fatalf("after restart: %q", got)
	}
}
