package api

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mixaill76/n8n-sandlock-service/internal/api/config"
	"github.com/mixaill76/n8n-sandlock-service/internal/api/registry"
	"github.com/mixaill76/n8n-sandlock-service/internal/api/store"
	runnerruntime "github.com/mixaill76/n8n-sandlock-service/internal/runner/runtime"
)

// fakeSandboxControl stands in for the runner and records which lifecycle
// calls reached it.
type fakeSandboxControl struct {
	mu        sync.Mutex
	stopped   []string
	deleted   []string
	deleteErr error
	// The sandbox that deleteErr is for. Empty for every sandbox.
	deleteErrSandboxID string
	// The options of every create, in order.
	createOptions []runnerruntime.CreateOptions
	// Returned by every create when set, after recording it.
	createErr error
	// Run at the start of the call when set.
	createHook func(ctx context.Context)
	stopHook   func(ctx context.Context, sandboxID string)
	deleteHook func(ctx context.Context)
	// Every SetCordon value, in order.
	cordonCalls []bool
}

var _ SandboxControl = (*fakeSandboxControl)(nil)

func (f *fakeSandboxControl) SetCordon(cordoned bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cordonCalls = append(f.cordonCalls, cordoned)
}

func (f *fakeSandboxControl) CreateSandbox(ctx context.Context, _ string, options *runnerruntime.CreateOptions) error {
	if f.createHook != nil {
		f.createHook(ctx)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createOptions = append(f.createOptions, *options)
	return f.createErr
}

func (f *fakeSandboxControl) StopSandbox(ctx context.Context, sandboxID string) error {
	if f.stopHook != nil {
		f.stopHook(ctx, sandboxID)
	}
	// A stop that ran out of time did not happen.
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, sandboxID)
	return nil
}

func (f *fakeSandboxControl) DeleteSandbox(ctx context.Context, sandboxID string) error {
	if f.deleteHook != nil {
		f.deleteHook(ctx)
	}
	// Like a stop, a delete that ran out of time did not happen.
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil && (f.deleteErrSandboxID == "" || f.deleteErrSandboxID == sandboxID) {
		return f.deleteErr
	}
	f.deleted = append(f.deleted, sandboxID)
	return nil
}

func (f *fakeSandboxControl) failDeletes(err error) {
	f.failDeletesOf("", err)
}

// failDeletesOf makes the deletes of one sandbox fail with err.
func (f *fakeSandboxControl) failDeletesOf(sandboxID string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteErr = err
	f.deleteErrSandboxID = sandboxID
}

// creates counts the creates that reached the fake, refused ones included.
func (f *fakeSandboxControl) creates() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.createOptions)
}

func (f *fakeSandboxControl) calls() (stopped, deleted []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.stopped...), append([]string(nil), f.deleted...)
}

func idleSweepConfig() *config.APIConfig {
	return &config.APIConfig{
		IdleStopAfter:          time.Hour,
		IdleDeleteAfter:        24 * time.Hour,
		IdleDeleteSafetyBuffer: time.Minute,
		CodeSandboxesEnabled:   true,
	}
}

func newSweepStore(t *testing.T) store.SandboxStore {
	t.Helper()
	s, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func seedRunningSandbox(t *testing.T, s store.SandboxStore, id string, lastActiveAt int64, ephemeral bool) {
	t.Helper()
	if err := s.Create(&store.SandboxRecord{
		ID:             id,
		Status:         "running",
		CreatedAt:      lastActiveAt,
		LastActiveAt:   lastActiveAt,
		RunnerHTTPBase: "http://127.0.0.1:9",
		TenantID:       store.AdminTenantID,
		Ephemeral:      ephemeral,
		Kind:           store.KindGeneral,
	}); err != nil {
		t.Fatalf("seed sandbox %s: %v", id, err)
	}
}

func mustGet(t *testing.T, s store.SandboxStore, id string) *store.SandboxRecord {
	t.Helper()
	rec, err := s.GetAnyKind(id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return rec
}

// runSweep runs one full sweep pass exactly as StartIdleSweeper would, so the
// tests cover the config gating as well as each sweep's own logic.
func runSweep(t *testing.T, s store.SandboxStore, control SandboxControl, cfg *config.APIConfig, now time.Time) {
	t.Helper()
	if err := sweepIdleSandboxes(context.Background(), s, registry.New(45*time.Second), control, cfg, now); err != nil {
		t.Fatalf("sweep: %v", err)
	}
}

// An ephemeral sandbox that would be stopped for idleness is deleted instead
// and never passes through the stopped state; a regular one still stops.
func TestIdleStopSweepDeletesEphemeralInsteadOfStopping(t *testing.T) {
	fake := &fakeSandboxControl{}
	s := newSweepStore(t)
	cfg := idleSweepConfig()

	now := time.Now()
	// Past the stop window, twice the activity lag and the delete safety buffer.
	stale := now.Add(-cfg.IdleStopAfter - 2*activityLag(cfg) - cfg.IdleDeleteSafetyBuffer - time.Second).Unix()
	const ephemeralID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const regularID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	seedRunningSandbox(t, s, ephemeralID, stale, true)
	seedRunningSandbox(t, s, regularID, stale, false)

	runSweep(t, s, fake, cfg, now)

	stopped, deleted := fake.calls()
	if len(deleted) != 1 || deleted[0] != ephemeralID {
		t.Fatalf("runner deletes = %v, want [%s]", deleted, ephemeralID)
	}
	if len(stopped) != 1 || stopped[0] != regularID {
		t.Fatalf("runner stops = %v, want [%s]", stopped, regularID)
	}
	if rec := mustGet(t, s, ephemeralID); rec != nil {
		t.Fatalf("ephemeral row still present after sweep: %+v", rec)
	}
	if rec := mustGet(t, s, regularID); rec == nil || rec.Status != "stopped" {
		t.Fatalf("regular row = %+v, want status stopped", rec)
	}
}

// With idle stop disabled, ephemeral rows are deleted at the idle-delete window
// even though they never become "stopped".
func TestIdleSweepDeletesEphemeralWhenIdleStopDisabled(t *testing.T) {
	fake := &fakeSandboxControl{}
	s := newSweepStore(t)
	cfg := idleSweepConfig()
	cfg.IdleStopAfter = 0

	now := time.Now()
	stale := now.Add(-cfg.IdleDeleteAfter - 2*activityLag(cfg) - cfg.IdleDeleteSafetyBuffer - time.Second).Unix()
	const ephemeralID = "ffffffff-ffff-4fff-8fff-ffffffffffff"
	const regularID = "abababab-abab-4bab-8bab-abababababab"
	seedRunningSandbox(t, s, ephemeralID, stale, true)
	seedRunningSandbox(t, s, regularID, stale, false)

	if !isPastIdleDeleteWindow(mustGet(t, s, ephemeralID), cfg, now.Unix()) {
		t.Fatal("request path should refuse the ephemeral sandbox past the delete window")
	}

	runSweep(t, s, fake, cfg, now)

	stopped, deleted := fake.calls()
	if len(deleted) != 1 || deleted[0] != ephemeralID {
		t.Fatalf("runner deletes = %v, want [%s]", deleted, ephemeralID)
	}
	if len(stopped) != 0 {
		t.Fatalf("runner stops = %v, want none with idle stop disabled", stopped)
	}
	if rec := mustGet(t, s, ephemeralID); rec != nil {
		t.Fatalf("ephemeral row still present after sweep: %+v", rec)
	}
	if rec := mustGet(t, s, regularID); rec == nil || rec.Status != "running" {
		t.Fatalf("regular row = %+v, want untouched running row", rec)
	}
}

// The request path refuses an ephemeral sandbox as soon as its stop window and
// the activity lag pass, but the sweeper waits out the lag again and the safety
// buffer before the irreversible delete, so the fence is always up first.
func TestIdleStopSweepHoldsEphemeralInsideSafetyBuffer(t *testing.T) {
	fake := &fakeSandboxControl{}
	s := newSweepStore(t)
	cfg := idleSweepConfig()

	now := time.Now()
	// Past the fence, short of the delete cutoff.
	lastActive := now.Add(-cfg.IdleStopAfter - activityLag(cfg) - time.Second).Unix()
	const id = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	seedRunningSandbox(t, s, id, lastActive, true)

	if !isPastIdleDeleteWindow(mustGet(t, s, id), cfg, now.Unix()) {
		t.Fatal("request path should already refuse the sandbox")
	}

	runSweep(t, s, fake, cfg, now)

	if stopped, deleted := fake.calls(); len(stopped) != 0 || len(deleted) != 0 {
		t.Fatalf("runner calls inside buffer: stops=%v deletes=%v, want none", stopped, deleted)
	}
	if rec := mustGet(t, s, id); rec == nil || rec.Status != "running" {
		t.Fatalf("row = %+v, want untouched running row", rec)
	}
}

// A sub-second buffer must still keep the delete behind the fence.
func TestIdleStopSweepRoundsSubSecondBufferUp(t *testing.T) {
	fake := &fakeSandboxControl{}
	s := newSweepStore(t)
	cfg := idleSweepConfig()
	cfg.IdleDeleteSafetyBuffer = 500 * time.Millisecond

	now := time.Now()
	// Exactly on the stop cutoff: listed as a stop candidate, but the fence
	// (now > lastActive + stop) is not up yet.
	lastActive := now.Add(-cfg.IdleStopAfter - activityLag(cfg)).Unix()
	const id = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	seedRunningSandbox(t, s, id, lastActive, true)

	if isPastIdleDeleteWindow(mustGet(t, s, id), cfg, now.Unix()) {
		t.Fatal("precondition: request path should still serve the sandbox")
	}

	runSweep(t, s, fake, cfg, now)

	if _, deleted := fake.calls(); len(deleted) != 0 {
		t.Fatalf("runner deletes = %v, want none while the sandbox is still reachable", deleted)
	}
	if rec := mustGet(t, s, id); rec == nil {
		t.Fatal("row deleted while the request path still served it")
	}
}

func TestIdleSeconds(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want int64
	}{
		{0, 0},
		{time.Millisecond, 1},
		{500 * time.Millisecond, 1},
		{time.Second, 1},
		{1500 * time.Millisecond, 2},
		{time.Minute, 60},
		{time.Hour + 500*time.Millisecond, 3601},
		// ParseDuration accepts up to MaxInt64 ns; rounding up must not overflow
		// into a negative cutoff that makes every sandbox look idle.
		{time.Duration(math.MaxInt64), math.MaxInt64/int64(time.Second) + 1},
	}
	for _, tc := range cases {
		if got := idleSeconds(tc.in); got != tc.want {
			t.Errorf("idleSeconds(%s) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// A failed runner delete leaves the row exactly as it was, so the next sweep
// retries; it must not fall through to the stop path either.
func TestIdleStopSweepRetriesEphemeralDeleteAfterRunnerFailure(t *testing.T) {
	fake := &fakeSandboxControl{}
	s := newSweepStore(t)
	cfg := idleSweepConfig()

	now := time.Now()
	stale := now.Add(-cfg.IdleStopAfter - 2*activityLag(cfg) - cfg.IdleDeleteSafetyBuffer - time.Second).Unix()
	const id = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	seedRunningSandbox(t, s, id, stale, true)

	fake.failDeletes(errors.New("runner busy"))
	runSweep(t, s, fake, cfg, now)

	if stopped, _ := fake.calls(); len(stopped) != 0 {
		t.Fatalf("runner stops after failed delete = %v, want none", stopped)
	}
	if rec := mustGet(t, s, id); rec == nil || rec.Status != "running" || !rec.Ephemeral {
		t.Fatalf("row after failed delete = %+v, want unchanged running ephemeral row", rec)
	}

	fake.failDeletes(nil)
	runSweep(t, s, fake, cfg, now.Add(cfg.IdleSweepInterval))

	if _, deleted := fake.calls(); len(deleted) != 1 || deleted[0] != id {
		t.Fatalf("runner deletes on retry = %v, want [%s]", deleted, id)
	}
	if rec := mustGet(t, s, id); rec != nil {
		t.Fatalf("row still present after retry: %+v", rec)
	}
}

// last_active_at may trail the last request by the activity lag, so no sweep
// acts on a sandbox until its window plus the lag has passed. Deletes wait the
// lag twice: once for the request-path fence, once for a request let through
// just before it to be written.
func TestIdleSweepsWaitOutTheActivityLag(t *testing.T) {
	cfg := idleSweepConfig()
	cases := []struct {
		name      string
		status    string
		ephemeral bool
		idleFor   time.Duration // before the lag
		lags      time.Duration
	}{
		{"stop", "running", false, cfg.IdleStopAfter, 1},
		{"delete", "stopped", false, cfg.IdleDeleteAfter + cfg.IdleDeleteSafetyBuffer, 2},
		{"ephemeral delete", "running", true, cfg.IdleStopAfter + cfg.IdleDeleteSafetyBuffer, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeSandboxControl{}
			s := newSweepStore(t)
			now := time.Now()
			const id = "9a9a9a9a-9a9a-4a9a-8a9a-9a9a9a9a9a9a"
			lastActive := now.Add(-tc.idleFor-tc.lags*activityLag(cfg)).Unix() + 1
			if err := s.Create(&store.SandboxRecord{
				ID: id, Status: tc.status, CreatedAt: lastActive, LastActiveAt: lastActive,
				TenantID: store.AdminTenantID, Ephemeral: tc.ephemeral,
				Kind: store.KindGeneral,
			}); err != nil {
				t.Fatalf("seed sandbox: %v", err)
			}

			runSweep(t, s, fake, cfg, now)
			if stopped, deleted := fake.calls(); len(stopped) != 0 || len(deleted) != 0 {
				t.Fatalf("inside the lag: stops=%v deletes=%v, want none", stopped, deleted)
			}

			runSweep(t, s, fake, cfg, now.Add(2*time.Second))
			stopped, deleted := fake.calls()
			if len(stopped)+len(deleted) != 1 {
				t.Fatalf("past the lag: stops=%v deletes=%v, want one call", stopped, deleted)
			}
		})
	}
}

func TestIsPastIdleDeleteWindow(t *testing.T) {
	const now int64 = 1_000_000
	cfg := &config.APIConfig{IdleStopAfter: 100 * time.Second, IdleDeleteAfter: 1000 * time.Second}
	noStop := &config.APIConfig{IdleDeleteAfter: 1000 * time.Second}
	noDelete := &config.APIConfig{IdleStopAfter: 100 * time.Second}
	// Fractional windows round up to whole seconds, never down.
	fractional := &config.APIConfig{IdleStopAfter: 100*time.Second + 500*time.Millisecond, IdleDeleteAfter: 1000*time.Second + 500*time.Millisecond}
	// last_active_at may trail the last request by this much, so the windows
	// count from last_active_at plus the lag.
	lag := idleSeconds(activityLag(cfg))
	shortLag := &config.APIConfig{IdleDeleteAfter: 1000 * time.Second, ActivityWriteInterval: time.Second}

	cases := []struct {
		name         string
		cfg          *config.APIConfig
		ephemeral    bool
		lastActiveAt int64
		want         bool
	}{
		{"regular inside delete window", cfg, false, now - lag - 999, false},
		{"regular past delete window", cfg, false, now - lag - 1001, true},
		{"regular past delete window but inside the activity lag", cfg, false, now - 1001, false},
		{"regular past stop window only", cfg, false, now - lag - 101, false},
		{"ephemeral inside stop window", cfg, true, now - lag - 99, false},
		{"ephemeral past stop window", cfg, true, now - lag - 101, true},
		{"ephemeral past stop window but inside the activity lag", cfg, true, now - 101, false},
		{"ephemeral falls back to delete window when stop disabled", noStop, true, now - lag - 101, false},
		{"ephemeral past delete window when stop disabled", noStop, true, now - lag - 1001, true},
		{"ephemeral past stop window when delete disabled", noDelete, true, now - lag - 101, true},
		{"regular never fenced when delete disabled", noDelete, false, now - 100_000, false},
		{"regular fractional window not fenced at truncated edge", fractional, false, now - lag - 1001, false},
		{"regular fractional window fenced past rounded-up edge", fractional, false, now - lag - 1002, true},
		{"ephemeral fractional window not fenced at truncated edge", fractional, true, now - lag - 101, false},
		{"ephemeral fractional window fenced past rounded-up edge", fractional, true, now - lag - 102, true},
		{"the lag follows the write interval", shortLag, false, now - 2 - 1001, true},
		{"the lag follows the write interval, inside", shortLag, false, now - 2 - 1000, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &store.SandboxRecord{Kind: store.KindGeneral, LastActiveAt: tc.lastActiveAt, Ephemeral: tc.ephemeral}
			if got := isPastIdleDeleteWindow(rec, tc.cfg, now); got != tc.want {
				t.Fatalf("isPastIdleDeleteWindow = %v, want %v", got, tc.want)
			}
		})
	}
}

func shrinkRunnerLifecycleBudget(t *testing.T, d time.Duration) {
	t.Helper()
	prev := runnerLifecycleBudget
	runnerLifecycleBudget = d
	t.Cleanup(func() { runnerLifecycleBudget = prev })
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func staleID(n int) string {
	const hex = "0123456789abcdef"
	c := hex[n%len(hex)]
	return strings.Repeat(string(c), 8) + "-" + strings.Repeat(string(c), 4) + "-4" + strings.Repeat(string(c), 3) + "-8" + strings.Repeat(string(c), 3) + "-" + strings.Repeat(string(c), 12)
}

// Exactly the configured number of runner calls are in flight: no fewer, no more.
func TestIdleStopSweepBoundsConcurrency(t *testing.T) {
	const limit, candidates = 3, 6

	var inFlight, peak atomic.Int32
	release := make(chan struct{})
	fake := &fakeSandboxControl{stopHook: func(ctx context.Context, _ string) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}}
	s := newSweepStore(t)
	cfg := idleSweepConfig()
	cfg.IdleSweepConcurrency = limit

	now := time.Now()
	stale := now.Add(-cfg.IdleStopAfter - activityLag(cfg) - time.Second).Unix()
	for i := range candidates {
		seedRunningSandbox(t, s, staleID(i), stale, false)
	}

	done := make(chan sweepStats, 1)
	go func() {
		done <- sweepIdleStopSandboxes(context.Background(), s, registry.New(45*time.Second), fake, cfg, now)
	}()

	waitFor(t, "the pool to fill", func() bool { return inFlight.Load() == limit })
	time.Sleep(100 * time.Millisecond) // room for a fourth call to arrive if unbounded
	if got := peak.Load(); got != limit {
		t.Fatalf("peak in-flight stops = %d, want %d", got, limit)
	}
	close(release)

	stats := <-done
	if stats.candidates != candidates || stats.acted != candidates {
		t.Fatalf("stats = %+v, want %d candidates all acted", stats, candidates)
	}
	if got := peak.Load(); got != limit {
		t.Fatalf("peak in-flight stops after drain = %d, want %d", got, limit)
	}
	for i := range candidates {
		if rec := mustGet(t, s, staleID(i)); rec == nil || rec.Status != "stopped" {
			t.Fatalf("row %d = %+v, want stopped", i, rec)
		}
	}
}

// A stop that hangs does not hold up the other stops. It is abandoned at the
// deadline and retried next sweep.
func TestIdleStopSweepAbandonsHangingStops(t *testing.T) {
	shrinkRunnerLifecycleBudget(t, 300*time.Millisecond)

	healthyIDs := []string{staleID(0), staleID(1)}
	hangingIDs := []string{staleID(2), staleID(3)}
	var hang atomic.Bool
	hang.Store(true)
	fake := &fakeSandboxControl{stopHook: func(ctx context.Context, sandboxID string) {
		if hang.Load() && (sandboxID == hangingIDs[0] || sandboxID == hangingIDs[1]) {
			<-ctx.Done()
		}
	}}

	s := newSweepStore(t)
	cfg := idleSweepConfig()
	cfg.IdleSweepConcurrency = 4

	now := time.Now()
	stale := now.Add(-cfg.IdleStopAfter - activityLag(cfg) - time.Second).Unix()
	for _, id := range append(append([]string(nil), healthyIDs...), hangingIDs...) {
		seedRunningSandbox(t, s, id, stale, false)
	}

	start := time.Now()
	stats := sweepIdleStopSandboxes(context.Background(), s, registry.New(45*time.Second), fake, cfg, now)
	if elapsed := time.Since(start); elapsed > 10*runnerLifecycleBudget {
		t.Fatalf("sweep took %s with a %s per-call budget: the hanging stops held the sweep", elapsed, runnerLifecycleBudget)
	}
	if stats.acted != 2 || stats.failed != 2 {
		t.Fatalf("stats = %+v, want 2 acted, 2 failed (deadline)", stats)
	}
	for _, id := range healthyIDs {
		if rec := mustGet(t, s, id); rec == nil || rec.Status != "stopped" {
			t.Fatalf("row %s = %+v, want stopped in the same sweep", id, rec)
		}
	}
	for _, id := range hangingIDs {
		if rec := mustGet(t, s, id); rec == nil || rec.Status != "running" {
			t.Fatalf("row %s of a hanging stop = %+v, want left running for retry", id, rec)
		}
	}

	hang.Store(false)
	stats = sweepIdleStopSandboxes(context.Background(), s, registry.New(45*time.Second), fake, cfg, now.Add(cfg.IdleSweepInterval))
	if stats.acted != 2 || stats.failed != 0 {
		t.Fatalf("retry stats = %+v, want the 2 abandoned stops to succeed", stats)
	}
	for _, id := range hangingIDs {
		if rec := mustGet(t, s, id); rec == nil || rec.Status != "stopped" {
			t.Fatalf("row %s after retry = %+v, want stopped", id, rec)
		}
	}
}
