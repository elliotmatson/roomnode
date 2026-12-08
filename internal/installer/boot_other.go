//go:build !linux

package installer

import "errors"

// BootDisk is only implemented on Linux.
func BootDisk() (string, error) { return "", errors.New("installer: Linux only") }
