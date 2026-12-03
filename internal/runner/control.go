// This file holds Control: the create, stop and delete calls that the API
// makes on the runtime of the process.

package runner

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mixaill76/n8n-sandlock-service/internal/metrics"
	"github.com/mixaill76/n8n-sandlock-service/internal/obs"
	"github.com/mixaill76/n8n-sandlock-service/internal/runner/config"
	"github.com/mixaill76/n8n-sandlock-service/internal/runner/cordon"
	runnerruntime "github.com/mixaill76/n8n-sandlock-service/internal/runner/runtime"
)

// Control makes the lifecycle calls of the API on the runtime.
type Control struct {
	Runtime runnerruntime.Runtime
	Config  *config.Config
	Metrics *metrics.RunnerRecorder
	Cordon  *cordon.State
}

var errInvalidSandboxID = errors.New("invalid sandbox id")

// withTrace keeps the trace of the caller, so the lifecycle events of the
// runtime join the event of the request. A call that has no trace gets a new
// one.
func withTrace(ctx context.Context) context.Context {
	if obs.Traceparent(ctx) != "" {
		return ctx
	}
	return obs.WithTraceparent(ctx, obs.NewTraceparent())
}

// CreateSandbox creates the sandbox. A refusal creates nothing and wraps
// ErrCapacityExhausted, ErrRuntimeNotReady, ErrInvalidCreateRequest or
// ErrCodeSandboxesUnsupported of the runtime package.
func (c *Control) CreateSandbox(ctx context.Context, sandboxID string, options *runnerruntime.CreateOptions) error {
	if c.Cordon.Cordoned() {
		return fmt.Errorf("runner is cordoned: %w", runnerruntime.ErrCapacityExhausted)
	}
	if err := c.Runtime.Ready(ctx); err != nil {
		return fmt.Errorf("%w: %w", runnerruntime.ErrRuntimeNotReady, err)
	}
	if !isValidID(sandboxID) {
		return fmt.Errorf("%w: invalid sandbox id", runnerruntime.ErrInvalidCreateRequest)
	}
	if options == nil {
		options = &runnerruntime.CreateOptions{}
	}
	// An unknown egress is refused, not replaced by the default.
	if err := options.Validate(); err != nil {
		return fmt.Errorf("%w: %w", runnerruntime.ErrInvalidCreateRequest, err)
	}
	if err := c.checkCodeOptions(options.CodeOpts); err != nil {
		return err
	}
	start := time.Now()
	info, err := c.Runtime.CreateSandbox(withTrace(ctx), sandboxID, options)
	c.Metrics.ObserveContainerOp(metrics.OpCreate, err == nil && info != nil, time.Since(start))
	if err != nil {
		return err
	}
	if info == nil {
		return errors.New("create sandbox returned nil info")
	}
	return nil
}

// checkCodeOptions refuses a code sandbox when code sandboxes are disabled or
// it asks for more memory than the runner allows.
func (c *Control) checkCodeOptions(options *runnerruntime.CodeOptions) error {
	if options == nil {
		return nil
	}
	if !c.Config.CodeSandboxesEnabled {
		return runnerruntime.ErrCodeSandboxesUnsupported
	}
	if options.MemoryMB > c.Config.CodeMaxMemoryMB {
		return fmt.Errorf("%w: code options: memory %d MB is over the runner maximum of %d MB",
			runnerruntime.ErrInvalidCreateRequest, options.MemoryMB, c.Config.CodeMaxMemoryMB)
	}
	return nil
}

// StopSandbox stops the sandbox and keeps its files. A sandbox that the
// runtime does not know is not an error.
func (c *Control) StopSandbox(ctx context.Context, sandboxID string) error {
	if !isValidID(sandboxID) {
		return errInvalidSandboxID
	}
	start := time.Now()
	err := c.Runtime.StopSandbox(withTrace(ctx), sandboxID)
	if errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		err = nil
	}
	c.Metrics.ObserveContainerOp(metrics.OpStop, err == nil, time.Since(start))
	return err
}

// DeleteSandbox removes the sandbox. A sandbox that the runtime does not know
// is not an error.
func (c *Control) DeleteSandbox(ctx context.Context, sandboxID string) error {
	if !isValidID(sandboxID) {
		return errInvalidSandboxID
	}
	start := time.Now()
	// Without the deadline or cancellation of the caller: a caller that stops
	// waiting can have dropped its record, and a delete cut short would leave
	// the sandbox behind. The runtime has its own budget.
	err := c.Runtime.DeleteSandbox(context.WithoutCancel(withTrace(ctx)), sandboxID)
	c.Metrics.ObserveContainerOp(metrics.OpDelete, err == nil, time.Since(start))
	if errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		return nil
	}
	return err
}

// SetCordon cordons or uncordons the runner.
func (c *Control) SetCordon(cordoned bool) {
	c.Cordon.Set(cordoned)
}
