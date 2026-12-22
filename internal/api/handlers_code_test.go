package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mixaill76/n8n-sandlock-service/internal/api/config"
	"github.com/mixaill76/n8n-sandlock-service/internal/api/store"
	"github.com/mixaill76/n8n-sandlock-service/internal/metrics"
	runnerruntime "github.com/mixaill76/n8n-sandlock-service/internal/runner/runtime"
)

const codeCreateBody = `{"name":"scope-1","runtime":"n8n-js","runtimeVersion":"2.42.0","maxConcurrency":2,"memoryMb":1024,"idleTimeoutMs":30000,"maxAgeMs":60000}`

func postCreateCodeSandbox(t *testing.T, router http.Handler, apiKey, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/code/sandboxes", strings.NewReader(body))
	req.Header.Set("X-Api-Key", apiKey)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

func decodeCodeSandbox(t *testing.T, rr *httptest.ResponseRecorder) codeSandboxResponse {
	t.Helper()
	var resp codeSandboxResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode %q: %v", rr.Body.String(), err)
	}
	return resp
}

func TestCreateCodeSandboxIsIdempotentOnName(t *testing.T) {
	fake := &fakeSandboxControl{}
	router, s, _ := newIdleTestGateway(t, "admin-key", fake)
	tenant := mintTenantKey(t, router, `{"name":"code"}`)

	rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
	if rr.Code != http.StatusCreated {
		t.Fatalf("first create: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusCreated)
	}
	first := decodeCodeSandbox(t, rr)
	if !first.Created || first.Name != "scope-1" || first.State != "ready" || !isValidUUID(first.ID) {
		t.Fatalf("first create response = %+v", first)
	}

	rec := mustGet(t, s, first.ID)
	if rec.Kind != store.KindCode || rec.Name != "scope-1" || rec.TenantID != tenant.Tenant.ID ||
		!rec.Ephemeral || rec.Egress != "none" || rec.OptionsHash == "" ||
		rec.IdleTimeoutMs != 30000 || rec.MaxAgeMs != 60000 || rec.DrainingSince != 0 {
		t.Fatalf("stored record = %+v", rec)
	}
	sent := fake.createOptions[0]
	if sent.Egress != runnerruntime.EgressNone || sent.CodeOpts == nil {
		t.Fatalf("create options = %+v, want egress none and code options", sent)
	}
	wantCode := runnerruntime.CodeOptions{Runtime: "n8n-js", MemoryMB: 1024, MaxConcurrency: 2}
	if *sent.CodeOpts != wantCode {
		t.Fatalf("code options = %+v, want %+v", *sent.CodeOpts, wantCode)
	}

	rr = postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
	if rr.Code != http.StatusOK {
		t.Fatalf("repeated create: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusOK)
	}
	if again := decodeCodeSandbox(t, rr); again.ID != first.ID || again.Created {
		t.Fatalf("repeated create response = %+v, want id %s and created false", again, first.ID)
	}
	if n := fake.creates(); n != 1 {
		t.Fatalf("runner creates = %d, want 1", n)
	}
}

func TestCreateCodeSandboxOtherSettingsConflict(t *testing.T) {
	router, _, _ := newIdleTestGateway(t, "admin-key", &fakeSandboxControl{})
	tenant := mintTenantKey(t, router, `{"name":"code"}`)

	if rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody); rr.Code != http.StatusCreated {
		t.Fatalf("create: got %d body=%s", rr.Code, rr.Body.String())
	}
	for _, body := range []string{
		strings.Replace(codeCreateBody, `"maxConcurrency":2`, `"maxConcurrency":3`, 1),
		strings.Replace(codeCreateBody, `"n8n-js"`, `"n8n-python"`, 1),
		strings.Replace(codeCreateBody, `"2.42.0"`, `"2.43.0"`, 1),
		strings.Replace(codeCreateBody, `"memoryMb":1024`, `"memoryMb":2048`, 1),
		strings.Replace(codeCreateBody, `,"idleTimeoutMs":30000`, ``, 1),
		strings.Replace(codeCreateBody, `,"maxAgeMs":60000`, ``, 1),
	} {
		rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, body)
		if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), reasonSettingsMismatch) {
			t.Fatalf("create %s: got %d body=%s, want %d %s", body, rr.Code, rr.Body.String(), http.StatusConflict, reasonSettingsMismatch)
		}
	}
}

func TestCreateCodeSandboxNamesArePerTenant(t *testing.T) {
	router, _, _ := newIdleTestGateway(t, "admin-key", &fakeSandboxControl{})
	a := mintTenantKey(t, router, `{"name":"a"}`)
	b := mintTenantKey(t, router, `{"name":"b"}`)

	rrA := postCreateCodeSandbox(t, router, a.Key.APIKey, codeCreateBody)
	rrB := postCreateCodeSandbox(t, router, b.Key.APIKey, codeCreateBody)
	if rrA.Code != http.StatusCreated || rrB.Code != http.StatusCreated {
		t.Fatalf("creates: got %d and %d, want %d for both", rrA.Code, rrB.Code, http.StatusCreated)
	}
	if decodeCodeSandbox(t, rrA).ID == decodeCodeSandbox(t, rrB).ID {
		t.Fatal("two tenants got the same sandbox for one name")
	}
}

func TestCreateCodeSandboxRejectsInvalidRequests(t *testing.T) {
	fake := &fakeSandboxControl{}
	router, _, _ := newIdleTestGateway(t, "admin-key", fake)
	tenant := mintTenantKey(t, router, `{"name":"code"}`)

	for name, body := range map[string]string{
		"empty":             ``,
		"not json":          `nope`,
		"trailing data":     codeCreateBody + `{}`,
		"unknown field":     strings.Replace(codeCreateBody, `{`, `{"labels":{"scopeKey":"w:1"},`, 1),
		"no name":           strings.Replace(codeCreateBody, `"name":"scope-1",`, ``, 1),
		"bad name":          strings.Replace(codeCreateBody, `"scope-1"`, `"a/b"`, 1),
		"long name":         strings.Replace(codeCreateBody, `"scope-1"`, `"`+strings.Repeat("a", 129)+`"`, 1),
		"dot name":          strings.Replace(codeCreateBody, `"scope-1"`, `"."`, 1),
		"dot dot name":      strings.Replace(codeCreateBody, `"scope-1"`, `".."`, 1),
		"bad runtime":       strings.Replace(codeCreateBody, `"n8n-js"`, `"bash"`, 1),
		"no version":        strings.Replace(codeCreateBody, `"2.42.0"`, `""`, 1),
		"bad version":       strings.Replace(codeCreateBody, `"2.42.0"`, `"2 42"`, 1),
		"no maxConcurrency": strings.Replace(codeCreateBody, `"maxConcurrency":2,`, ``, 1),
		"negative memory":   strings.Replace(codeCreateBody, `"memoryMb":1024`, `"memoryMb":-1`, 1),
		"under min memory":  strings.Replace(codeCreateBody, `"memoryMb":1024`, `"memoryMb":63`, 1),
		"negative idle":     strings.Replace(codeCreateBody, `"idleTimeoutMs":30000`, `"idleTimeoutMs":-1`, 1),
		"negative max age":  strings.Replace(codeCreateBody, `"maxAgeMs":60000`, `"maxAgeMs":-1`, 1),
	} {
		if rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, body); rr.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d body=%s, want %d", name, rr.Code, rr.Body.String(), http.StatusBadRequest)
		}
	}
	if n := fake.creates(); n != 0 {
		t.Fatalf("runner creates = %d, want 0", n)
	}
}

// Admin keys share the admin pseudo-tenant, whose names are its own.
func TestCreateCodeSandboxWithAdminKey(t *testing.T) {
	router, s, _ := newIdleTestGateway(t, "admin-key", &fakeSandboxControl{})
	tenant := mintTenantKey(t, router, `{"name":"code"}`)

	rr := postCreateCodeSandbox(t, router, "admin-key", codeCreateBody)
	if rr.Code != http.StatusCreated {
		t.Fatalf("admin create: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusCreated)
	}
	adminID := decodeCodeSandbox(t, rr).ID
	if rec := mustGet(t, s, adminID); rec.TenantID != store.AdminTenantID || rec.Kind != store.KindCode {
		t.Fatalf("stored record = %+v, want an admin-owned code sandbox", rec)
	}
	if rr := postCreateCodeSandbox(t, router, "admin-key", codeCreateBody); rr.Code != http.StatusOK || decodeCodeSandbox(t, rr).ID != adminID {
		t.Fatalf("repeated admin create: got %d body=%s, want %d with id %s", rr.Code, rr.Body.String(), http.StatusOK, adminID)
	}
	rr = postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
	if rr.Code != http.StatusCreated || decodeCodeSandbox(t, rr).ID == adminID {
		t.Fatalf("tenant create of the admin's name: got %d body=%s, want %d with its own sandbox", rr.Code, rr.Body.String(), http.StatusCreated)
	}
}

func TestCreateCodeSandboxRejectsUnknownKey(t *testing.T) {
	router, _, _ := newIdleTestGateway(t, "admin-key", &fakeSandboxControl{})
	if rr := postCreateCodeSandbox(t, router, "wrong-key", codeCreateBody); rr.Code != http.StatusUnauthorized {
		t.Fatalf("unknown key create: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusUnauthorized)
	}
}

func TestCreateCodeSandboxRunnerNotReady(t *testing.T) {
	router, _ := newTestGateway(t, "admin-key")
	tenant := mintTenantKey(t, router, `{"name":"code"}`)
	rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), reasonNoCapacity) || rr.Header().Get("Retry-After") == "" {
		t.Fatalf("create: got %d body=%s, want %d %s with Retry-After", rr.Code, rr.Body.String(), http.StatusServiceUnavailable, reasonNoCapacity)
	}
}

func TestCreateCodeSandboxCountsAgainstQuota(t *testing.T) {
	router, _, _ := newIdleTestGateway(t, "admin-key", &fakeSandboxControl{})
	tenant := mintTenantKey(t, router, `{"name":"capped","max_sandboxes":1}`)

	if rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody); rr.Code != http.StatusCreated {
		t.Fatalf("create: got %d body=%s", rr.Code, rr.Body.String())
	}
	// The current sandbox of a name is returned at quota.
	if rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody); rr.Code != http.StatusOK {
		t.Fatalf("repeated create at quota: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusOK)
	}
	other := strings.Replace(codeCreateBody, `"scope-1"`, `"scope-2"`, 1)
	if rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, other); rr.Code != http.StatusForbidden {
		t.Fatalf("create of another name at quota: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusForbidden)
	}
}

// A runner refuses a code sandbox before it creates anything, so nothing is
// rolled back or stored.
func TestCreateCodeSandboxRunnerRefusals(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		wantCode int
	}{
		{name: "code sandboxes disabled", err: runnerruntime.ErrCodeSandboxesUnsupported, wantCode: http.StatusBadGateway},
		{name: "memory over the runner maximum", err: fmt.Errorf("%w: memory over the maximum", runnerruntime.ErrInvalidCreateRequest), wantCode: http.StatusBadRequest},
		{name: "runner not ready", err: fmt.Errorf("%w: probe failed", runnerruntime.ErrRuntimeNotReady), wantCode: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeSandboxControl{createErr: tc.err}
			router, s, _ := newIdleTestGateway(t, "admin-key", fake)
			tenant := mintTenantKey(t, router, `{"name":"code"}`)

			rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
			if rr.Code != tc.wantCode {
				t.Fatalf("create: got %d body=%s, want %d", rr.Code, rr.Body.String(), tc.wantCode)
			}
			if _, deleted := fake.calls(); len(deleted) != 0 {
				t.Fatalf("runner deletes = %v, want none", deleted)
			}
			if stored, _ := s.List(store.SandboxFilter{Kinds: []store.Kind{store.KindCode}, TenantID: tenant.Tenant.ID}); len(stored) != 0 {
				t.Fatalf("stored %d sandboxes, want none", len(stored))
			}
		})
	}
}

// Errors other than the runner refusals can hold runner details, such as a
// path, so the client gets a generic message.
func TestCodePlacementErrorHidesRunnerDetails(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{name: "runner error", err: fmt.Errorf("failed to create container: %w", errors.New("start the daemon /var/lib/sandbox/sandboxes/x"))},
		{name: "runner not ready", err: errRunnerNotReady, want: errRunnerNotReady},
		{name: "runner at capacity", err: errRunnerAtCapacity, want: errRunnerAtCapacity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := codePlacementError(tc.err)
			if tc.want != nil {
				if !errors.Is(got, tc.want) {
					t.Fatalf("codePlacementError() = %v, want %v", got, tc.want)
				}
				return
			}
			var cerr *codeCreateError
			if !errors.As(got, &cerr) || cerr.code != http.StatusInternalServerError || cerr.msg != "failed to create sandbox" {
				t.Fatalf("codePlacementError() = %#v, want the generic 500", got)
			}
		})
	}
}

// A save that errored may still have saved the row. Its runner sandbox is kept
// when the row is there, so the name never points to a deleted sandbox, and
// deleted when it is not.
func TestCreateCodeSandboxReconcilesUnclearSave(t *testing.T) {
	for _, tc := range []struct {
		name        string
		save        bool
		wantCode    int
		wantDeletes int
	}{
		{name: "saved, reply lost", save: true, wantCode: http.StatusCreated},
		{name: "not saved", wantCode: http.StatusInternalServerError, wantDeletes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeSandboxControl{}
			router, s := newCodeTestGateway(t, fake, func(s store.SandboxStore) store.SandboxStore {
				return createErrStore{SandboxStore: s, save: tc.save, err: errors.New("connection reset")}
			})
			tenant := mintTenantKey(t, router, `{"name":"code"}`)

			rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
			if rr.Code != tc.wantCode {
				t.Fatalf("create: got %d body=%s, want %d", rr.Code, rr.Body.String(), tc.wantCode)
			}
			if _, deleted := fake.calls(); len(deleted) != tc.wantDeletes {
				t.Fatalf("runner deletes = %v, want %d", deleted, tc.wantDeletes)
			}
			stored, err := s.List(store.SandboxFilter{Kinds: []store.Kind{store.KindCode}, TenantID: tenant.Tenant.ID})
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if tc.save != (len(stored) == 1) {
				t.Fatalf("stored = %v, want a row only when it was saved", stored)
			}
		})
	}
}

// A name whose sandbox is past its idle window gets a new sandbox, and the old
// one is deleted.
func TestCreateCodeSandboxReplacesIdleSandbox(t *testing.T) {
	fake := &fakeSandboxControl{}
	router, s, cfg := newIdleTestGateway(t, "admin-key", fake)
	tenant := mintTenantKey(t, router, `{"name":"code"}`)

	rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create: got %d body=%s", rr.Code, rr.Body.String())
	}
	old := mustGet(t, s, decodeCodeSandbox(t, rr).ID)
	if err := s.Delete(old.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	old.LastActiveAt = time.Now().Add(-2 * cfg.IdleStopAfter).Unix()
	if err := s.Create(old); err != nil {
		t.Fatalf("re-create: %v", err)
	}

	rr = postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create after idle: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusCreated)
	}
	if id := decodeCodeSandbox(t, rr).ID; id == old.ID {
		t.Fatal("got the idle sandbox back")
	}
	if _, deleted := fake.calls(); len(deleted) != 1 || deleted[0] != old.ID {
		t.Fatalf("runner deletes = %v, want [%s]", deleted, old.ID)
	}
	if mustGet(t, s, old.ID) != nil {
		t.Fatal("idle sandbox still stored")
	}
}

// newCodeTestGateway is newIdleTestGateway with its store wrapped by wrap.
func newCodeTestGateway(t *testing.T, fake *fakeSandboxControl, wrap func(store.SandboxStore) store.SandboxStore) (http.Handler, store.SandboxStore) {
	t.Helper()
	s := newSweepStore(t)
	cfg := idleSweepConfig()
	cfg.APIKeys = map[string]struct{}{"admin-key": {}}
	cfg.MaxFileBytes = 1024
	cfg.DefaultMaxSandboxes = 50
	router, err := NewGatewayRouter(wrap(s), cfg, fake, metrics.NewAPIRecorder(false), NewActivityRecorder(s, nil), WithRunnerTransport(testRunnerTransport(t)))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}
	return router, s
}

// getTenantCountingStore counts GetTenant calls, which a tenant's create makes
// once before it joins the creates of its name.
type getTenantCountingStore struct {
	store.SandboxStore
	calls *atomic.Int32
}

func (s getTenantCountingStore) GetTenant(id string) (*store.Tenant, error) {
	s.calls.Add(1)
	return s.SandboxStore.GetTenant(id)
}

// Concurrent creates of one name on one API pod share one runner create.
func TestCreateCodeSandboxConcurrentCreatesShareOneSandbox(t *testing.T) {
	const creates = 8
	var calls atomic.Int32
	allStarted := make(chan struct{})
	// The first runner create, and so the save, waits until every create has
	// got past its tenant lookup, so none can find the sandbox already saved
	// instead of joining the shared create.
	fake := &fakeSandboxControl{createHook: func(context.Context) {
		select {
		case <-allStarted:
		case <-time.After(10 * time.Second):
		}
	}}
	router, _ := newCodeTestGateway(t, fake, func(s store.SandboxStore) store.SandboxStore {
		return getTenantCountingStore{SandboxStore: s, calls: &calls}
	})
	tenant := mintTenantKey(t, router, `{"name":"code"}`)
	calls.Store(0)

	responses := make([]*httptest.ResponseRecorder, creates)
	var wg sync.WaitGroup
	for i := range creates {
		wg.Go(func() { responses[i] = postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody) })
	}
	waitFor(t, "every create to look up its tenant", func() bool { return calls.Load() >= creates })
	close(allStarted)
	wg.Wait()

	assertOneSandboxForName(t, responses)
	if n := fake.creates(); n != 1 {
		t.Fatalf("runner creates = %d, want 1", n)
	}
}

// Concurrent creates of one name on two API pods both reach a runner. The one
// saved second deletes its runner sandbox and returns the one saved first.
func TestCreateCodeSandboxConcurrentCreatesAcrossPods(t *testing.T) {
	var arrived atomic.Int32
	bothArrived := make(chan struct{})
	fake := &fakeSandboxControl{createHook: func(context.Context) {
		if arrived.Add(1) == 2 {
			close(bothArrived)
		}
		select {
		case <-bothArrived:
		case <-time.After(10 * time.Second):
		}
	}}
	routers, s, _ := newIdleTestGatewayPods(t, "admin-key", fake, 2)
	tenant := mintTenantKey(t, routers[0], `{"name":"code"}`)

	responses := make([]*httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	for i := range responses {
		wg.Go(func() { responses[i] = postCreateCodeSandbox(t, routers[i], tenant.Key.APIKey, codeCreateBody) })
	}
	wg.Wait()

	id := assertOneSandboxForName(t, responses)
	if n := fake.creates(); n != 2 {
		t.Fatalf("runner creates = %d, want 2", n)
	}
	_, deleted := fake.calls()
	if len(deleted) != 1 || deleted[0] == id {
		t.Fatalf("runner deletes = %v, want the losing create, not %s", deleted, id)
	}
	if stored, _ := s.List(store.SandboxFilter{Kinds: []store.Kind{store.KindCode}, TenantID: tenant.Tenant.ID}); len(stored) != 1 || stored[0].ID != id {
		t.Fatalf("stored = %v, want only %s", stored, id)
	}
}

// assertOneSandboxForName checks that responses are one 201 and otherwise 200,
// all for the same sandbox, and returns its id.
func assertOneSandboxForName(t *testing.T, responses []*httptest.ResponseRecorder) string {
	t.Helper()
	id := ""
	created := 0
	for _, rr := range responses {
		switch rr.Code {
		case http.StatusCreated:
			created++
		case http.StatusOK:
		default:
			t.Fatalf("create: got %d body=%s", rr.Code, rr.Body.String())
		}
		resp := decodeCodeSandbox(t, rr)
		if resp.Created != (rr.Code == http.StatusCreated) {
			t.Fatalf("created = %v with status %d", resp.Created, rr.Code)
		}
		if id == "" {
			id = resp.ID
		} else if resp.ID != id {
			t.Fatalf("creates got sandboxes %s and %s", id, resp.ID)
		}
	}
	if created != 1 {
		t.Fatalf("%d creates answered 201, want 1", created)
	}
	return id
}

func TestCreateCodeSandboxLimits(t *testing.T) {
	limits := func(cfg *config.APIConfig) {
		cfg.CodeMaxConcurrency = 4
		cfg.CodeMaxMemoryMB = 512
		cfg.CodeMaxIdleTimeout = 45500*time.Millisecond + 900*time.Microsecond
	}
	body := func(maxConcurrency, memoryMb, idleTimeoutMs string) string {
		replaced := strings.Replace(codeCreateBody, `"maxConcurrency":2`, `"maxConcurrency":`+maxConcurrency, 1)
		replaced = strings.Replace(replaced, `"memoryMb":1024`, `"memoryMb":`+memoryMb, 1)
		return strings.Replace(replaced, `"idleTimeoutMs":30000`, `"idleTimeoutMs":`+idleTimeoutMs, 1)
	}

	for name, test := range map[string]struct {
		body string
		want string
	}{
		"maxConcurrency over the maximum": {body("5", "512", "45500"), "invalid maxConcurrency: must be at most 4"},
		"memoryMb over the maximum":       {body("4", "513", "45500"), "invalid memoryMb: must be at most 512"},
		"idleTimeoutMs over the maximum":  {body("4", "512", "45501"), "invalid idleTimeoutMs: must be at most 45500"},
	} {
		fake := &fakeSandboxControl{}
		router, _, cfg := newIdleTestGateway(t, "admin-key", fake)
		limits(cfg)
		rr := postCreateCodeSandbox(t, router, "admin-key", test.body)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), test.want) {
			t.Errorf("%s: got %d body=%s, want %d %q", name, rr.Code, rr.Body.String(), http.StatusBadRequest, test.want)
		}
		if n := fake.creates(); n != 0 {
			t.Errorf("%s: runner creates = %d, want 0", name, n)
		}
	}

	router, _, cfg := newIdleTestGateway(t, "admin-key", &fakeSandboxControl{})
	limits(cfg)
	// The lanes and the memory are those of the request. The idle window is
	// the one of the service.
	want := codeSandboxLimits{MaxConcurrency: 4, MemoryMb: 512, IdleTimeoutMs: cfg.IdleStopAfter.Milliseconds()}
	for _, wantCode := range []int{http.StatusCreated, http.StatusOK} {
		rr := postCreateCodeSandbox(t, router, "admin-key", body("4", "512", "45500"))
		if rr.Code != wantCode || decodeCodeSandbox(t, rr).Limits != want {
			t.Fatalf("create at the maximums: got %d body=%s, want %d with limits %+v", rr.Code, rr.Body.String(), wantCode, want)
		}
	}
}

// A maximum applies when a sandbox is created. A maximum lowered later does
// not refuse the current sandbox of a name.
func TestCreateCodeSandboxKeepsSandboxAboveALoweredMaximum(t *testing.T) {
	fake := &fakeSandboxControl{}
	router, _, cfg := newIdleTestGateway(t, "admin-key", fake)

	rr := postCreateCodeSandbox(t, router, "admin-key", codeCreateBody)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusCreated)
	}
	id := decodeCodeSandbox(t, rr).ID
	cfg.CodeMaxMemoryMB = 512

	rr = postCreateCodeSandbox(t, router, "admin-key", codeCreateBody)
	if rr.Code != http.StatusOK || decodeCodeSandbox(t, rr).ID != id {
		t.Fatalf("repeated create: got %d body=%s, want %d with id %s", rr.Code, rr.Body.String(), http.StatusOK, id)
	}
	rr = postCreateCodeSandbox(t, router, "admin-key", strings.Replace(codeCreateBody, `"scope-1"`, `"scope-2"`, 1))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("create of another name: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusBadRequest)
	}
	if n := fake.creates(); n != 1 {
		t.Fatalf("runner creates = %d, want 1", n)
	}
}
