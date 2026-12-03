package inprocess

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func serve(t *testing.T, handler http.Handler) (*Listener, *http.Client) {
	t.Helper()
	listener := NewListener()
	server := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(listener) }()
	client := &http.Client{Transport: &http.Transport{DialContext: listener.Dial}}
	t.Cleanup(func() {
		client.CloseIdleConnections()
		_ = server.Close()
		_ = listener.Close()
	})
	return listener, client
}

func TestRequestReachesHandler(t *testing.T) {
	_, client := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%s %s %s", r.Method, r.URL.Path, body)
	}))
	response, err := client.Post("http://runner.local/sandboxes/1/files", "text/plain", strings.NewReader("data"))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if string(body) != "POST /sandboxes/1/files data" {
		t.Fatalf("body = %q", body)
	}
}

func TestResponseStreams(t *testing.T) {
	release := make(chan struct{})
	_, client := serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "second\n")
	}))
	response, err := client.Get("http://runner.local/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	buffer := make([]byte, 6)
	// The first part arrives while the handler still runs.
	if _, err := io.ReadFull(response.Body, buffer); err != nil || string(buffer) != "first\n" {
		t.Fatalf("first part = %q, %v", buffer, err)
	}
	close(release)
	rest, _ := io.ReadAll(response.Body)
	if string(rest) != "second\n" {
		t.Fatalf("rest = %q", rest)
	}
}

func TestDialAfterCloseFails(t *testing.T) {
	listener := NewListener()
	_ = listener.Close()
	if _, err := listener.Dial(context.Background(), "", ""); !errors.Is(err, ErrClosed) {
		t.Fatalf("Dial = %v", err)
	}
	if _, err := listener.Accept(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Accept = %v", err)
	}
}

func TestDialStopsWithContext(t *testing.T) {
	listener := NewListener()
	defer listener.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	// Nothing accepts, so the dial waits for the context.
	if _, err := listener.Dial(ctx, "", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Dial = %v", err)
	}
}
