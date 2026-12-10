package clock

import "golang.org/x/sys/unix"

// synced reports whether the kernel's clock is NTP-synchronized (what
// timedatectl calls "System clock synchronized").
func synced() bool {
	var tx unix.Timex
	state, err := unix.Adjtimex(&tx)
	return err == nil && state != unix.TIME_ERROR && tx.Status&unix.STA_UNSYNC == 0
}
