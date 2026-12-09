// Package daemonlisten opens the listener of a daemon that runs in a
// sandbox: the sandbox daemon and the code daemon.
package daemonlisten

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"strings"
)

// UnixAddrPrefix marks a listen address that is the path of a Unix socket.
const UnixAddrPrefix = "unix:"

// IsUnix reports whether listenAddr is the path of a Unix socket.
func IsUnix(listenAddr string) bool {
	return strings.HasPrefix(listenAddr, UnixAddrPrefix)
}

// Listen opens a TCP listener, or a Unix socket for an address that starts
// with UnixAddrPrefix. A socket file left by an earlier daemon is replaced.
func Listen(listenAddr string) (net.Listener, error) {
	path, isUnix := strings.CutPrefix(listenAddr, UnixAddrPrefix)
	if !isUnix {
		return net.Listen("tcp", listenAddr)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	// Only the user of the service connects.
	if err := os.Chmod(path, 0o600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}
