//go:build !linux

package clock

// synced: other systems (development machines) keep their own time.
func synced() bool { return true }
