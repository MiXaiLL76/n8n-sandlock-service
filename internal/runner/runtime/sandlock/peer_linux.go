// This file reads the process ID of the listener of a Unix socket on Linux.

package sandlock

import (
	"errors"
	"fmt"
	"net"

	"golang.org/x/sys/unix"
)

var errNotUnixConnection = errors.New("not a Unix socket connection")

// peerProcessID returns the ID of the process that listens on the other end
// of connection. The kernel records it when the listener starts to listen, so
// the peer cannot choose it.
func peerProcessID(connection net.Conn) (int, error) {
	unixConnection, ok := connection.(*net.UnixConn)
	if !ok {
		return 0, errNotUnixConnection
	}
	raw, err := unixConnection.SyscallConn()
	if err != nil {
		return 0, err
	}
	var credentials *unix.Ucred
	var errOption error
	if err := raw.Control(func(descriptor uintptr) {
		credentials, errOption = unix.GetsockoptUcred(int(descriptor), unix.SOL_SOCKET, unix.SO_PEERCRED) //nolint:gosec // A file descriptor fits in an int.
	}); err != nil {
		return 0, err
	}
	if errOption != nil {
		return 0, fmt.Errorf("read peer credentials: %w", errOption)
	}
	return int(credentials.Pid), nil
}
