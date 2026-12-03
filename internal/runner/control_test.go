package runner

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mixaill76/n8n-sandlock-service/internal/metrics"
	"github.com/mixaill76/n8n-sandlock-service/internal/obs"
	"github.com/mixaill76/n8n-sandlock-service/internal/runner/config"
	"github.com/mixaill76/n8n-sandlock-service/internal/runner/cordon"
	runnerruntime "github.com/mixaill76/n8n-sandlock-service/internal/runner/runtime"
)

const controlTestSandboxID = "11111111-1111-4111-8111-111111111111"

func newTestControl(runtime runnerruntime.Runtime, cfg *config.Config) *Control {
	return &Control{Runtime: runtime, Config: cfg, Metrics: metrics.NewRunnerRecorder(true), Cordon: cordon.New()}
}

type stopWakeRuntime struct {
	fakeRuntime
	stopCalls int
}

func (s *stopWakeRuntime) StopSandbox(_ context.Context, sandboxID string) error {
	s.stopCalls++
	if sandboxID != controlTestSandboxID {
		return runnerruntime.ErrSandboxNotFound
	}
	return nil
}

type deleteContextRuntime struct {
	fakeRuntime
	deleteCtx context.Context
}

func (d *deleteContextRuntime) DeleteSandbox(ctx context.Context, _ string) error {
	d.deleteCtx = ctx
	return nil
}

// A caller that stops waiting can have dropped its record of the sandbox, so
// a delete must run to its end on the budget of the runtime, not stop with
// the caller.
func TestControlDeleteOutlivesTheCaller(t *testing.T) {
	rt := &deleteContextRuntime{}
	control := newTestControl(rt, &config.Config{})
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	cancel()

	if err := control.DeleteSandbox(ctx, controlTestSandboxID); err != nil {
		t.Fatalf("DeleteSandbox() failed: %v", err)
	}
	if _, ok := rt.deleteCtx.Deadline(); ok {
		t.Error("the runtime got the deadline of the caller")
	}
	if err := rt.deleteCtx.Err(); err != nil {
		t.Errorf("the runtime got the cancellation of the caller: %v", err)
	}
}

type createOptsRuntime struct {
	fakeRuntime
	opts *runnerruntime.CreateOptions
}

func (c *createOptsRuntime) CreateSandbox(_ context.Context, sandboxID string, opts *runnerruntime.CreateOptions) (*runnerruntime.SandboxInfo, error) {
	c.opts = opts
	return &runnerruntime.SandboxInfo{ID: sandboxID}, nil
}

// The options reach the runtime with the default egress filled in. An unknown
// egress is refused, not defaulted.
func TestControlCreateSandboxChecksOptions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options *runnerruntime.CreateOptions
		want    runnerruntime.Egress
		wantErr bool
	}{
		{name: "nil", options: nil, want: runnerruntime.EgressPublic},
		{name: "empty", options: &runnerruntime.CreateOptions{}, want: runnerruntime.EgressPublic},
		{name: "none", options: &runnerruntime.CreateOptions{Egress: runnerruntime.EgressNone}, want: runnerruntime.EgressNone},
		{name: "unknown egress", options: &runnerruntime.CreateOptions{Egress: "allow-all"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &createOptsRuntime{}
			err := newTestControl(rt, &config.Config{}).CreateSandbox(context.Background(), controlTestSandboxID, tc.options)
			if tc.wantErr {
				if !errors.Is(err, runnerruntime.ErrInvalidCreateRequest) {
					t.Fatalf("CreateSandbox() error = %v, want ErrInvalidCreateRequest", err)
				}
				if rt.opts != nil {
					t.Fatal("runtime was called despite invalid options")
				}
				return
			}
			if err != nil {
				t.Fatalf("CreateSandbox() failed: %v", err)
			}
			if rt.opts == nil || rt.opts.Egress != tc.want {
				t.Fatalf("runtime options = %+v, want egress %q", rt.opts, tc.want)
			}
		})
	}
}

func TestControlCreateSandboxRefusesInvalidID(t *testing.T) {
	rt := &createOptsRuntime{}
	err := newTestControl(rt, &config.Config{}).CreateSandbox(context.Background(), "../etc", nil)
	if !errors.Is(err, runnerruntime.ErrInvalidCreateRequest) || rt.opts != nil {
		t.Fatalf("CreateSandbox() error = %v, runtime called = %v; want ErrInvalidCreateRequest and no call", err, rt.opts != nil)
	}
}

func TestControlCreateSandboxNeedsReadyRuntime(t *testing.T) {
	control := newTestControl(&fakeRuntime{readyErr: errors.New("probe failed")}, &config.Config{})
	if err := control.CreateSandbox(context.Background(), controlTestSandboxID, nil); !errors.Is(err, runnerruntime.ErrRuntimeNotReady) {
		t.Fatalf("CreateSandbox() error = %v, want ErrRuntimeNotReady", err)
	}
}

type createErrRuntime struct {
	fakeRuntime
	err error
}

func (c *createErrRuntime) CreateSandbox(context.Context, string, *runnerruntime.CreateOptions) (*runnerruntime.SandboxInfo, error) {
	return nil, c.err
}

// The API tells the client to repeat a create only on a capacity refusal, so
// that must arrive marked as one and any other failure must not.
func TestControlCreateSandboxKeepsRuntimeErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{name: "capacity", err: fmt.Errorf("sandlock: %w", runnerruntime.ErrCapacityExhausted), want: runnerruntime.ErrCapacityExhausted},
		{name: "deadline", err: context.DeadlineExceeded, want: context.DeadlineExceeded},
		{name: "code unsupported", err: fmt.Errorf("sandlock: %w", runnerruntime.ErrCodeSandboxesUnsupported), want: runnerruntime.ErrCodeSandboxesUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := newTestControl(&createErrRuntime{err: tc.err}, &config.Config{}).CreateSandbox(context.Background(), controlTestSandboxID, nil)
			if !errors.Is(err, tc.want) {
				t.Fatalf("CreateSandbox() error = %v, want %v", err, tc.want)
			}
		})
	}

	other := errors.New("copy the home template: no space left on device")
	err := newTestControl(&createErrRuntime{err: other}, &config.Config{}).CreateSandbox(context.Background(), controlTestSandboxID, nil)
	if !errors.Is(err, other) || errors.Is(err, runnerruntime.ErrCapacityExhausted) {
		t.Fatalf("CreateSandbox() error = %v, want the runtime error and no capacity refusal", err)
	}
}

// A runner with code sandboxes disabled, or a code sandbox over the memory
// cap, is refused before the runtime is asked.
func TestControlCreateSandboxChecksCode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		enabled  bool
		memoryMB int64
		want     error
	}{
		{name: "disabled", enabled: false, memoryMB: 512, want: runnerruntime.ErrCodeSandboxesUnsupported},
		{name: "over the memory cap", enabled: true, memoryMB: 1025, want: runnerruntime.ErrInvalidCreateRequest},
		{name: "at the memory cap", enabled: true, memoryMB: 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &createOptsRuntime{}
			control := newTestControl(rt, &config.Config{CodeSandboxesEnabled: tc.enabled, CodeMaxMemoryMB: 1024})
			options := &runnerruntime.CreateOptions{
				Egress:   runnerruntime.EgressNone,
				CodeOpts: &runnerruntime.CodeOptions{MemoryMB: tc.memoryMB},
			}
			err := control.CreateSandbox(context.Background(), controlTestSandboxID, options)
			if !errors.Is(err, tc.want) {
				t.Fatalf("CreateSandbox() error = %v, want %v", err, tc.want)
			}
			if tc.want != nil {
				if rt.opts != nil {
					t.Fatal("runtime was asked to create")
				}
				return
			}
			if rt.opts == nil || rt.opts.CodeOpts == nil || rt.opts.CodeOpts.MemoryMB != tc.memoryMB {
				t.Fatalf("runtime options = %+v, want the code options", rt.opts)
			}
		})
	}
}

// A cordoned runner refuses creates as a capacity refusal, before the runtime
// is asked. Uncordoning lets them through.
func TestControlCreateSandboxRefusedWhileCordoned(t *testing.T) {
	rt := &createOptsRuntime{}
	control := newTestControl(rt, &config.Config{})

	control.SetCordon(true)
	err := control.CreateSandbox(context.Background(), controlTestSandboxID, nil)
	if !errors.Is(err, runnerruntime.ErrCapacityExhausted) {
		t.Fatalf("CreateSandbox() while cordoned = %v, want a capacity refusal", err)
	}
	if rt.opts != nil {
		t.Fatal("runtime was asked to create while cordoned")
	}

	control.SetCordon(false)
	if err := control.CreateSandbox(context.Background(), controlTestSandboxID, nil); err != nil {
		t.Fatalf("CreateSandbox() after uncordon failed: %v", err)
	}
}

func TestControlStopSandboxRecordsMetric(t *testing.T) {
	rt := &stopWakeRuntime{}
	control := newTestControl(rt, &config.Config{})

	if err := control.StopSandbox(context.Background(), controlTestSandboxID); err != nil {
		t.Fatalf("StopSandbox() failed: %v", err)
	}
	if rt.stopCalls != 1 {
		t.Fatalf("stopCalls = %d, want 1", rt.stopCalls)
	}
	if got := control.Metrics.ContainerOpCount(metrics.OpStop, true); got != 1 {
		t.Fatalf("stop metric = %v, want 1", got)
	}
}

// A sandbox that the runtime does not know is already stopped.
func TestControlStopSandboxAcceptsUnknownSandbox(t *testing.T) {
	control := newTestControl(&stopWakeRuntime{}, &config.Config{})
	if err := control.StopSandbox(context.Background(), "22222222-2222-4222-8222-222222222222"); err != nil {
		t.Fatalf("StopSandbox() of an unknown sandbox failed: %v", err)
	}
	if got := control.Metrics.ContainerOpCount(metrics.OpStop, true); got != 1 {
		t.Fatalf("stop metric = %v, want 1", got)
	}
}

type traceCapturingRuntime struct {
	fakeRuntime
	traceID string
}

func (r *traceCapturingRuntime) StopSandbox(ctx context.Context, _ string) error {
	r.traceID = obs.TraceID(ctx)
	return nil
}

func TestControlKeepsCallerTrace(t *testing.T) {
	rt := &traceCapturingRuntime{}
	ctx := obs.WithTraceparent(context.Background(), "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if err := newTestControl(rt, &config.Config{}).StopSandbox(ctx, controlTestSandboxID); err != nil {
		t.Fatalf("StopSandbox() failed: %v", err)
	}
	if rt.traceID != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("runtime trace id = %q, want the trace id of the caller", rt.traceID)
	}
}

func TestControlMakesTraceWhenCallerHasNone(t *testing.T) {
	rt := &traceCapturingRuntime{}
	if err := newTestControl(rt, &config.Config{}).StopSandbox(context.Background(), controlTestSandboxID); err != nil {
		t.Fatalf("StopSandbox() failed: %v", err)
	}
	if len(rt.traceID) != 32 {
		t.Fatalf("runtime trace id = %q, want a new id", rt.traceID)
	}
}
