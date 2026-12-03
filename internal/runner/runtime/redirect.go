// This file holds what every runner client that talks to a sandbox daemon
// shares.

package runtime

import (
	"context"
	"net"
	"net/http"
)

// UseDaemonDialer makes every runner client connect to daemons with dial. A
// runtime whose daemons do not listen on TCP sets it one time, before the
// runner serves.
func UseDaemonDialer(dial func(ctx context.Context, network, address string) (net.Conn, error)) {
	NoProxyTransport.DialContext = dial
}

// RefuseRedirect is the CheckRedirect of every runner client that talks to a
// sandbox daemon. The daemon runs inside the sandbox, so its answers are
// untrusted: following a redirect would let the guest point the runner, and on
// a 307 or 308 the request body, at anything the runner can reach. The caller
// gets the 3xx itself instead.
func RefuseRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// NoProxyTransport is the Transport of every runner client that talks to a
// sandbox daemon over TCP: http.DefaultTransport without its proxy from the
// environment, which would otherwise get the daemon traffic in clear.
var NoProxyTransport = newNoProxyTransport()

func newNoProxyTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return transport
}
