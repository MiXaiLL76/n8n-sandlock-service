package codedaemon

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestTokenReplacesTheClientSourceGuard(t *testing.T) {
	d := New(Config{Token: "secret"})
	// A connection on a Unix socket has no client address.
	for _, addr := range []string{"127.0.0.1:123", "@", ""} {
		r := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		r.RemoteAddr = addr
		w := httptest.NewRecorder()
		d.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Errorf("health from %q: status = %d", addr, w.Code)
		}
	}
}

func TestUnixSocketNeedsAToken(t *testing.T) {
	t.Setenv("CODE_DAEMON_LISTEN_ADDR", "unix:/run/daemon.sock")
	if _, err := LoadConfig(); err == nil {
		t.Error("a Unix socket without a token was accepted")
	}
	t.Setenv("CODE_DAEMON_TOKEN", "secret")
	cfg, err := LoadConfig()
	if err != nil || cfg.Token != "secret" {
		t.Errorf("config = %+v, %v", cfg, err)
	}
}

func TestDaemonServesOnlyConnectionsWithTheToken(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "daemon.sock")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- New(Config{ListenAddr: "unix:" + socket, Token: "secret"}).Run(ctx) }()

	healthStatus := func(preamble string) (int, error) {
		client := &http.Client{
			Timeout: 2 * time.Second,
			Transport: &http.Transport{
				DisableKeepAlives: true,
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var dialer net.Dialer
					connection, err := dialer.DialContext(ctx, "unix", socket)
					if err != nil {
						return nil, err
					}
					if _, err := io.WriteString(connection, preamble); err != nil {
						_ = connection.Close()
						return nil, err
					}
					return connection, nil
				},
			},
		}
		res, err := client.Get("http://daemon/healthz")
		if err != nil {
			return 0, err
		}
		defer res.Body.Close()
		return res.StatusCode, nil
	}

	// The daemon opens the socket a short time after Run starts.
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, err := healthStatus("secret\n")
		if err == nil && status == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("health with the token: status %d, %v", status, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, preamble := range []string{"", "wrong!\n"} {
		if status, err := healthStatus(preamble); err == nil {
			t.Errorf("preamble %q: the daemon answered with status %d", preamble, status)
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
