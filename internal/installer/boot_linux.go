package installer

import "golang.org/x/sys/unix"

// BootDisk is the disk the running system's root filesystem is on.
func BootDisk() (string, error) {
	var st unix.Stat_t
	if err := unix.Stat("/", &st); err != nil {
		return "", err
	}
	return DiskOfDevice(unix.Major(uint64(st.Dev)), unix.Minor(uint64(st.Dev)))
}
