package clock

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTrustedRemembersSync(t *testing.T) {
	dir := t.TempDir()
	if synced() {
		if !Trusted(dir)() {
			t.Fatal("synced clock not trusted")
		}
		if _, err := os.Stat(filepath.Join(dir, "clock-synced")); err != nil {
			t.Fatal("first sync not remembered")
		}
		return
	}
	// An unsynced clock is trusted only once a sync was remembered.
	if Trusted(dir)() {
		t.Fatal("never-synced clock trusted")
	}
	os.WriteFile(filepath.Join(dir, "clock-synced"), nil, 0o644)
	if !Trusted(dir)() {
		t.Fatal("remembered sync ignored")
	}
}
