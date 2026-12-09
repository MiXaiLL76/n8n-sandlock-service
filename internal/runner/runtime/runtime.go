// Package runtime defines the Runtime contract that a sandbox backend
// implements, and the types that the runner shares with it.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// CreateBudget is how long a runtime may spend on CreateSandbox. It is part of
// the contract because the API derives the deadline of its create from it:
// giving up earlier than the runtime would leave a sandbox that finishes
// creating with no store row.
const CreateBudget = 3 * time.Minute

// TransitionBudget is how long a runtime may spend on stop, wake, or delete.
// The idle sweeper derives the deadline of its calls from it.
const TransitionBudget = 2 * time.Minute

// ErrSandboxNotFound is returned when a sandbox ID is not found.
var ErrSandboxNotFound = errors.New("sandbox not found")

// ErrSandboxNotRunning is returned when a sandbox exists but is not running.
var ErrSandboxNotRunning = errors.New("sandbox not running")

// ErrCapacityExhausted is returned when CreateSandbox refuses a sandbox for want
// of capacity. The refusal comes before anything is created, so the client
// can repeat the create.
var ErrCapacityExhausted = errors.New("runner capacity exhausted")

// ErrInvalidCreateRequest is returned when a create has a sandbox ID or
// options that the runner does not accept. Nothing is created.
var ErrInvalidCreateRequest = errors.New("invalid create request")

// ErrRuntimeNotReady is returned when a create comes while the runtime cannot
// start sandboxes. Nothing is created.
var ErrRuntimeNotReady = errors.New("runtime not ready")

// Egress is a sandbox's outbound network policy.
type Egress string

const (
	// EgressPublic allows the public internet; the ranges that the runtime
	// denies stay blocked. Default when field is omitted or empty.
	EgressPublic Egress = "public"
	// EgressNone lets no connection leave the sandbox, DNS included.
	EgressNone Egress = "none"
)

// ParseEgress maps the wire value to an Egress, treating empty as EgressPublic.
func ParseEgress(s string) (Egress, error) {
	switch Egress(s) {
	case "", EgressPublic:
		return EgressPublic, nil
	case EgressNone:
		return EgressNone, nil
	}
	return "", fmt.Errorf("invalid egress %q: must be %q or %q", s, EgressPublic, EgressNone)
}

// CreateOptions holds optional parameters for sandbox creation.
type CreateOptions struct {
	Egress Egress
	// CodeOpts is set for a code sandbox.
	CodeOpts *CodeOptions
}

// Validate checks the options and sets an empty Egress to EgressPublic. Code
// options need at least codetask.MinSandboxMemoryMB and egress none. The
// maximum memory of the runner is checked by the caller.
func (o *CreateOptions) Validate() error {
	egress, err := ParseEgress(string(o.Egress))
	if err != nil {
		return err
	}
	o.Egress = egress
	return validateCodeSandboxOptions(o.CodeOpts, o.Egress)
}

// BlockEgress reports whether the sandbox gets no egress at all. Options reach a
// runtime through Validate, so any other value is a bug, not input.
func (o *CreateOptions) BlockEgress() bool {
	if o == nil {
		return false
	}
	switch o.Egress {
	case "", EgressPublic:
		return false
	case EgressNone:
		return true
	}
	panic(fmt.Sprintf("unvalidated egress %q", o.Egress))
}

// SandboxInfo represents information about a created sandbox.
type SandboxInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// WakeResult reports how a sandbox came back.
type WakeResult struct {
	// Recovered marks a sandbox that came back through crash recovery rather than
	// an ordinary wake from an idle stop. Its files are intact, but everything that
	// was in memory is gone — processes an earlier request started, and the
	// daemon's in-memory execution history — and none of that is visible in a
	// healthy-looking sandbox. So the request that triggered the recovery is failed
	// with 409 sandbox_restarted instead of proxied, which is the only point at
	// which the loss can be reported. An ordinary wake stays transparent.
	//
	// It describes what the wake was, not that it worked: alongside a non-nil error
	// it means a recovery was attempted and failed, which is what lets a caller
	// meter recoveries apart from ordinary wakes. Check the error first.
	Recovered bool
}

// Capacity reports how many sandboxes the runtime holds and can hold.
type Capacity struct {
	Used    int32 // sandboxes that take a slot
	Total   int32
	Stopped int32 // stopped sandboxes
}

// Runtime is the sandbox backend contract used by the runner.
type Runtime interface {
	Prepare(ctx context.Context)
	Ready(ctx context.Context) error
	ReadyCh() <-chan struct{}
	Capacity(ctx context.Context) (Capacity, error)

	CreateSandbox(ctx context.Context, sandboxID string, opts *CreateOptions) (*SandboxInfo, error)
	GetSandboxInfo(ctx context.Context, sandboxID string) (*SandboxInfo, error)
	// DeleteSandbox bounds itself by TransitionBudget, so callers may pass a
	// context without a deadline.
	DeleteSandbox(ctx context.Context, sandboxID string) error
	StopSandbox(ctx context.Context, sandboxID string) error
	EnsureSandboxRunning(ctx context.Context, sandboxID string) (WakeResult, error)
	DaemonURL(ctx context.Context, sandboxID string) (string, error)

	Shutdown(ctx context.Context)
}
