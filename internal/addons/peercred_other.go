//go:build !linux && !darwin

package addons

import (
	"errors"
	"io/fs"
	"net"
)

// peerUID is unsupported here, so every peer is refused.
func peerUID(net.Conn) (int, error) {
	return -1, errors.New("peer credentials not supported on this OS")
}

func fileOwner(fs.FileInfo) (int, bool) { return -1, false }
