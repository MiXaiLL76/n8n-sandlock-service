// Package inprocess connects an HTTP client to an HTTP server in the same
// process, with no socket. The API uses it to reach the runner: a listener
// on a port would be reachable for the sandboxes, which share the network of
// the service.
package inprocess

import (
	"context"
	"errors"
	"net"
	"sync"
)

// ErrClosed is returned by Accept and Dial after Close.
var ErrClosed = errors.New("inprocess: listener closed")

// Listener is a net.Listener whose connections come from Dial.
type Listener struct {
	connections chan net.Conn
	closeOnce   sync.Once
	closed      chan struct{}
}

// NewListener returns a listener that is ready for Accept and Dial.
func NewListener() *Listener {
	return &Listener{connections: make(chan net.Conn), closed: make(chan struct{})}
}

// Accept waits for the next Dial.
func (l *Listener) Accept() (net.Conn, error) {
	select {
	case connection := <-l.connections:
		return connection, nil
	case <-l.closed:
		return nil, ErrClosed
	}
}

// Close stops Accept and Dial. Open connections stay open.
func (l *Listener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

// Addr returns a placeholder address.
func (l *Listener) Addr() net.Addr { return address{} }

// Dial connects to the server that accepts on the listener. It has the
// signature of the DialContext of an http.Transport; the network and the
// address are not used.
func (l *Listener) Dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.connections <- server:
		return client, nil
	case <-l.closed:
	case <-ctx.Done():
	}
	_ = client.Close()
	_ = server.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, ErrClosed
}

type address struct{}

func (address) Network() string { return "inprocess" }

func (address) String() string { return "inprocess" }
