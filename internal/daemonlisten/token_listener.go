// This file makes the daemon accept only connections that start with its
// token.
//
// The socket of the daemon is in a directory that its sandbox can write, and
// all sandboxes have the same user. Without the token a process of another
// sandbox that reaches the socket could use the daemon.

package daemonlisten

import (
	"crypto/subtle"
	"io"
	"net"
	"sync"
	"time"
)

// tokenTimeout is how long a new connection has to send the token.
const tokenTimeout = 5 * time.Second

// tokenListener gives out the connections of the inner listener that sent
// the token and a line end as their first bytes.
type tokenListener struct {
	inner    net.Listener
	token    []byte
	accepted chan net.Conn

	closeOnce sync.Once
	closed    chan struct{}
	// errAccept is why the inner listener stopped. It is set before closed
	// closes.
	errAccept error
}

// WithToken wraps inner. Close of the result also closes inner.
func WithToken(inner net.Listener, token string) net.Listener {
	return newTokenListener(inner, token)
}

func newTokenListener(inner net.Listener, token string) *tokenListener {
	listener := &tokenListener{
		inner:    inner,
		token:    []byte(token),
		accepted: make(chan net.Conn),
		closed:   make(chan struct{}),
	}
	go listener.acceptLoop()
	return listener
}

func (l *tokenListener) acceptLoop() {
	for {
		connection, err := l.inner.Accept()
		if err != nil {
			l.closeOnce.Do(func() {
				l.errAccept = err
				close(l.closed)
			})
			return
		}
		// Each check has its own goroutine, so a slow client does not hold
		// the others.
		go l.check(connection)
	}
}

func (l *tokenListener) check(connection net.Conn) {
	received := make([]byte, len(l.token)+1)
	_ = connection.SetReadDeadline(time.Now().Add(tokenTimeout))
	_, err := io.ReadFull(connection, received)
	tokenMatches := subtle.ConstantTimeCompare(received[:len(l.token)], l.token) == 1
	if err != nil || !tokenMatches || received[len(l.token)] != '\n' {
		_ = connection.Close()
		return
	}
	_ = connection.SetReadDeadline(time.Time{})
	select {
	case l.accepted <- connection:
	case <-l.closed:
		_ = connection.Close()
	}
}

func (l *tokenListener) Accept() (net.Conn, error) {
	select {
	case connection := <-l.accepted:
		return connection, nil
	case <-l.closed:
		if l.errAccept != nil {
			return nil, l.errAccept
		}
		return nil, net.ErrClosed
	}
}

func (l *tokenListener) Close() error {
	err := l.inner.Close()
	l.closeOnce.Do(func() { close(l.closed) })
	return err
}

func (l *tokenListener) Addr() net.Addr { return l.inner.Addr() }
