package daemonlisten

import (
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

func startTokenListener(t *testing.T, token string) *tokenListener {
	t.Helper()
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := newTokenListener(inner, token)
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func dialWith(t *testing.T, listener *tokenListener, preamble string) net.Conn {
	t.Helper()
	connection, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	if _, err := io.WriteString(connection, preamble); err != nil {
		t.Fatal(err)
	}
	return connection
}

func TestTokenListenerAcceptsTheToken(t *testing.T) {
	listener := startTokenListener(t, "secret")
	client := dialWith(t, listener, "secret\nhello")
	server, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	// The bytes after the token reach the server.
	buffer := make([]byte, 5)
	if _, err := io.ReadFull(server, buffer); err != nil || string(buffer) != "hello" {
		t.Fatalf("read %q, %v", buffer, err)
	}
	_ = client.Close()
}

func TestTokenListenerDropsOtherConnections(t *testing.T) {
	listener := startTokenListener(t, "secret")
	for _, preamble := range []string{"wrong!\n", "secret ", "secre", "GET / HTTP/1.1\r\n"} {
		client := dialWith(t, listener, preamble)
		_ = client.(*net.TCPConn).CloseWrite()
		// The listener closes a connection without the token, so the read
		// ends, with an end of file or with a reset. A read that waits until
		// the deadline shows a connection that stays open.
		_ = client.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.ReadAll(client); errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("preamble %q: the connection was not closed", preamble)
		}
	}
	// A good connection still gets through after the bad ones.
	dialWith(t, listener, "secret\n")
	accepted := make(chan error, 1)
	go func() {
		connection, err := listener.Accept()
		if err == nil {
			_ = connection.Close()
		}
		accepted <- err
	}()
	select {
	case err := <-accepted:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the connection with the token was not accepted")
	}
}

func TestTokenListenerAcceptEndsOnClose(t *testing.T) {
	listener := startTokenListener(t, "secret")
	_ = listener.Close()
	if _, err := listener.Accept(); err == nil {
		t.Fatal("Accept returned a connection after Close")
	}
}
