//go:build !linux

// This file stands in for peer_linux.go on systems where no sandbox runs.

package sandlock

import (
	"errors"
	"net"
)

var errPeerUnsupported = errors.New("peer credentials are available on Linux only")

// peerProcessID fails: only Linux has the credentials of a socket peer.
func peerProcessID(net.Conn) (int, error) { return 0, errPeerUnsupported }
