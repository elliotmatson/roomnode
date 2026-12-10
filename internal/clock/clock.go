// Package clock says whether the system clock can be trusted for
// schedules.
package clock

import (
	"os"
	"path/filepath"
	"sync"
	"time"
)

// floor is a time every real clock is past: a clock before it was never set.
var floor = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// Trusted returns a check that the clock is right: synced by NTP now, or
// synced once before on this device (so the hardware clock has kept it)
// and past floor. The first sync is remembered in stateDir, so a room
// without internet still follows its schedule after a reboot; only a room
// whose clock has never been set doesn't.
func Trusted(stateDir string) func() bool {
	marker := filepath.Join(stateDir, "clock-synced")
	var mu sync.Mutex
	known := false
	return func() bool {
		mu.Lock()
		defer mu.Unlock()
		if synced() {
			if !known {
				if _, err := os.Stat(marker); err != nil {
					os.WriteFile(marker, nil, 0o644)
				}
				known = true
			}
			return true
		}
		if !known {
			_, err := os.Stat(marker)
			known = err == nil
		}
		return known && time.Now().After(floor)
	}
}
