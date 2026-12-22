package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mixaill76/n8n-sandlock-service/internal/api/config"
	"github.com/mixaill76/n8n-sandlock-service/internal/api/store"
	"github.com/mixaill76/n8n-sandlock-service/internal/metrics"
)

func TestGatewayHandlesSandboxList(t *testing.T) {
	s, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer s.Close()

	router, err := NewGatewayRouter(s, &config.APIConfig{
		APIKeys:      map[string]struct{}{"public-key": {}},
		MaxFileBytes: 1024,
	}, &fakeSandboxControl{}, metrics.NewAPIRecorder(false), NewActivityRecorder(s, nil), WithRunnerTransport(testRunnerTransport(t)))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/sandboxes", nil)
	req.Header.Set("X-Api-Key", "public-key")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected %d, got %d", http.StatusOK, rr.Code)
	}

	// Should return empty array for new database
	expected := `[]`
	if strings.TrimSpace(rr.Body.String()) != expected {
		t.Fatalf("expected %s, got %s", expected, rr.Body.String())
	}
}

// The archive route has no size limit of its own, only the body cap.
func TestGatewayCapsArchiveBody(t *testing.T) {
	var received atomic.Int64
	newTestRunnerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		received.Add(n)
		w.WriteHeader(http.StatusOK)
	}))

	router, s := newTestGateway(t, "admin-key")
	sid := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	if err := s.Create(&store.SandboxRecord{
		ID: sid, Status: "running", CreatedAt: 1, LastActiveAt: 1,
		TenantID: store.AdminTenantID,
		Kind:     store.KindGeneral,
	}); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/sandboxes/"+sid+"/files/archive?path=/tmp", strings.NewReader(strings.Repeat("x", 2048)))
	req.Header.Set("X-Api-Key", "admin-key")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected %d, got %d body=%s", http.StatusBadRequest, rr.Code, rr.Body.String())
	}
	if n := received.Load(); n > 1024 {
		t.Fatalf("runner received %d bytes, past the 1024-byte cap", n)
	}
}

func TestGatewayRejectsMissingPublicAPIKey(t *testing.T) {
	s, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer s.Close()

	router, err := NewGatewayRouter(s, &config.APIConfig{
		APIKeys:      map[string]struct{}{"public-key": {}},
		MaxFileBytes: 1024,
	}, &fakeSandboxControl{}, metrics.NewAPIRecorder(false), NewActivityRecorder(s, nil), WithRunnerTransport(testRunnerTransport(t)))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/sandboxes", nil)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected %d, got %d", http.StatusUnauthorized, rr.Code)
	}
}

func TestGatewayMetricsEndpointEnabledBypassesAuth(t *testing.T) {
	s, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer s.Close()

	router, err := NewGatewayRouter(s, &config.APIConfig{
		APIKeys:      map[string]struct{}{"public-key": {}},
		MaxFileBytes: 1024,
	}, &fakeSandboxControl{}, metrics.NewAPIRecorder(true), NewActivityRecorder(s, nil), WithRunnerTransport(testRunnerTransport(t)))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}

	// Warm-up: an authenticated request so HTTPMiddleware records a series.
	// Scrapes only emit families that have at least one observed series.
	warm := httptest.NewRequest(http.MethodGet, "/sandboxes", nil)
	warm.Header.Set("X-Api-Key", "public-key")
	router.ServeHTTP(httptest.NewRecorder(), warm)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected %d, got %d (body: %s)", http.StatusOK, rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{
		"sandbox_http_requests_total",
		`role="api"`,
		`route="/sandboxes"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics body missing %q", want)
		}
	}
}

// A public path with another method is refused before auth and metrics run, so
// the caller-chosen method is logged but never becomes a series.
func TestGatewayRejectsOtherMethodsOnPublicPaths(t *testing.T) {
	logs := captureLogs(t)
	s, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer s.Close()

	router, err := NewGatewayRouter(s, &config.APIConfig{
		APIKeys:      map[string]struct{}{"public-key": {}},
		MaxFileBytes: 1024,
	}, &fakeSandboxControl{}, metrics.NewAPIRecorder(true), NewActivityRecorder(s, nil), WithRunnerTransport(testRunnerTransport(t)))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}

	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/healthz", nil),
		httptest.NewRequest("FOO", "/metrics", nil),
	} {
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: status = %d, want %d", req.Method, req.URL.Path, rr.Code, http.StatusMethodNotAllowed)
		}
		if got := rr.Header().Get("Allow"); got != "GET, HEAD" {
			t.Errorf("%s %s: Allow = %q, want %q", req.Method, req.URL.Path, got, "GET, HEAD")
		}
	}

	head := httptest.NewRecorder()
	router.ServeHTTP(head, httptest.NewRequest(http.MethodHead, "/healthz", nil))
	if head.Code != http.StatusOK {
		t.Errorf("HEAD /healthz: status = %d, want %d", head.Code, http.StatusOK)
	}

	var logged []string
	for _, e := range logs() {
		logged = append(logged, fmt.Sprintf("%v %v %v", e["method"], e["path"], e["status"]))
	}
	if want := []string{"POST /healthz 405", "FOO /metrics 405"}; !slices.Equal(logged, want) {
		t.Errorf("logged requests = %q, want %q", logged, want)
	}

	scrape := httptest.NewRecorder()
	router.ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := scrape.Body.String()
	if !strings.Contains(body, `route="/healthz",status="200"`) {
		t.Errorf("metrics body missing the HEAD /healthz series:\n%s", body)
	}
	for _, unwanted := range []string{`route="unmatched"`, `method="FOO"`, `method="other"`, `method="POST"`} {
		if strings.Contains(body, unwanted) {
			t.Errorf("metrics body contains %q", unwanted)
		}
	}
}

func TestGatewayMetricsEndpointDisabledReturns404(t *testing.T) {
	s, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer s.Close()

	router, err := NewGatewayRouter(s, &config.APIConfig{
		APIKeys:      map[string]struct{}{"public-key": {}},
		MaxFileBytes: 1024,
	}, &fakeSandboxControl{}, metrics.NewAPIRecorder(false), NewActivityRecorder(s, nil), WithRunnerTransport(testRunnerTransport(t)))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("X-Api-Key", "public-key")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected %d, got %d", http.StatusNotFound, rr.Code)
	}
}

func TestGatewayServesCodeSandboxesOnlyWhenEnabled(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			s, err := store.New(":memory:")
			if err != nil {
				t.Fatalf("create store: %v", err)
			}
			defer s.Close()

			router, err := NewGatewayRouter(s, &config.APIConfig{
				APIKeys:              map[string]struct{}{"public-key": {}},
				MaxFileBytes:         1024,
				CodeSandboxesEnabled: enabled,
			}, &fakeSandboxControl{}, metrics.NewAPIRecorder(false), NewActivityRecorder(s, nil), WithRunnerTransport(testRunnerTransport(t)))
			if err != nil {
				t.Fatalf("create gateway router: %v", err)
			}

			// An invalid body or id gets 400 from the handler, so 404 means no route.
			for _, route := range []struct{ method, path string }{
				{http.MethodPost, "/code/sandboxes"},
				{http.MethodPost, "/code/sandboxes/not-a-uuid/tasks"},
				{http.MethodDelete, "/code/sandboxes/not-a-uuid"},
				{http.MethodDelete, "/code/sandboxes/names/not*a*name"},
				{http.MethodDelete, "/code/sandboxes/not-a-uuid/tasks/t_1"},
				{http.MethodGet, "/code/sandboxes/not-a-uuid/tasks/t_1/outputs/result.json"},
			} {
				req := httptest.NewRequest(route.method, route.path, strings.NewReader("{}"))
				req.Header.Set("X-Api-Key", "public-key")
				rr := httptest.NewRecorder()
				router.ServeHTTP(rr, req)

				want := http.StatusNotFound
				if enabled {
					want = http.StatusBadRequest
				}
				if rr.Code != want {
					t.Fatalf("%s %s: expected %d, got %d: %s", route.method, route.path, want, rr.Code, rr.Body.String())
				}
			}
		})
	}
}

func TestGatewayOmitsMetricsWhenOnDedicatedListener(t *testing.T) {
	s, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer s.Close()

	router, err := NewGatewayRouter(s, &config.APIConfig{
		APIKeys:           map[string]struct{}{"public-key": {}},
		MaxFileBytes:      1024,
		ListenAddr:        ":8080",
		MetricsListenAddr: ":9100",
	}, &fakeSandboxControl{}, metrics.NewAPIRecorder(true), NewActivityRecorder(s, nil), WithRunnerTransport(testRunnerTransport(t)))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("X-Api-Key", "public-key")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("/metrics: expected %d, got %d", http.StatusNotFound, rr.Code)
	}

	// The rest of the gateway is untouched.
	list := httptest.NewRequest(http.MethodGet, "/sandboxes", nil)
	list.Header.Set("X-Api-Key", "public-key")
	listRR := httptest.NewRecorder()
	router.ServeHTTP(listRR, list)

	if listRR.Code != http.StatusOK {
		t.Fatalf("/sandboxes: expected %d, got %d", http.StatusOK, listRR.Code)
	}
}

// runnerAddressByTest maps the name of a test to the address of its stand-in
// runner.
var runnerAddressByTest sync.Map

// newTestRunnerServer starts a stand-in for the HTTP handler of the runner.
// The routers of the test and of its parent tests reach it.
func newTestRunnerServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	for name := t.Name(); ; {
		runnerAddressByTest.Store(name, server.Listener.Addr().String())
		parent, _, isSubtest := cutLast(name, "/")
		if !isSubtest {
			break
		}
		name = parent
	}
	return server
}

// testRunnerTransport dials the stand-in runner of the test or of one of its
// parent tests. The test can start the runner after the router.
func testRunnerTransport(t *testing.T) http.RoundTripper {
	t.Helper()
	testName := t.Name()
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			for name := testName; ; {
				if address, ok := runnerAddressByTest.Load(name); ok {
					return (&net.Dialer{}).DialContext(ctx, network, address.(string))
				}
				parent, _, isSubtest := cutLast(name, "/")
				if !isSubtest {
					return nil, errors.New("the test has no stand-in runner")
				}
				name = parent
			}
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	return transport
}

// cutLast cuts text at the last separator.
func cutLast(text, separator string) (before, after string, found bool) {
	index := strings.LastIndex(text, separator)
	if index < 0 {
		return text, "", false
	}
	return text[:index], text[index+len(separator):], true
}

// Without a transport the proxy would use the default one, which takes a
// proxy from the environment and looks up the runner in DNS.
func TestGatewayRouterNeedsARunnerTransport(t *testing.T) {
	s, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	cfg := &config.APIConfig{APIKeys: map[string]struct{}{"admin-key": {}}}
	if _, err := NewGatewayRouter(s, cfg, &fakeSandboxControl{}, metrics.NewAPIRecorder(false), NewActivityRecorder(s, nil)); err == nil {
		t.Fatal("NewGatewayRouter() accepted a router with no runner transport")
	}
	if _, err := NewGatewayRouter(s, cfg, nil, metrics.NewAPIRecorder(false), NewActivityRecorder(s, nil), WithRunnerTransport(testRunnerTransport(t))); err == nil {
		t.Fatal("NewGatewayRouter() accepted a router with no sandbox control")
	}
}
