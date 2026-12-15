package main

import "golang.org/x/sys/unix"

// pin loads the whole program into memory and keeps it there, so it keeps
// running after the USB stick it was read from is pulled out.
func pin() error { return unix.Mlockall(unix.MCL_CURRENT | unix.MCL_FUTURE) }

// hardRestart restarts without systemd, whose files may have gone with the
// stick. The new disk was synced by the installer; the stick's own state
// doesn't matter any more.
func hardRestart() error {
	unix.Sync()
	return unix.Reboot(unix.LINUX_REBOOT_CMD_RESTART)
}

// hardPowerOff powers off without systemd.
func hardPowerOff() error {
	unix.Sync()
	return unix.Reboot(unix.LINUX_REBOOT_CMD_POWER_OFF)
}
