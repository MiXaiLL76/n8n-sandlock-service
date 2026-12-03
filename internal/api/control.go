// This file defines the lifecycle calls that the API makes on the runner of
// the process.

package api

import (
	"context"

	runnerruntime "github.com/mixaill76/n8n-sandlock-service/internal/runner/runtime"
)

// SandboxControl creates, stops and deletes sandboxes on the runner.
type SandboxControl interface {
	// CreateSandbox creates the sandbox. A refusal creates nothing and wraps
	// one of these errors of the runtime package: ErrCapacityExhausted,
	// ErrRuntimeNotReady, ErrInvalidCreateRequest or
	// ErrCodeSandboxesUnsupported. After any other error the sandbox can
	// exist.
	CreateSandbox(ctx context.Context, sandboxID string, options *runnerruntime.CreateOptions) error
	// StopSandbox stops the sandbox and keeps its files. A sandbox that the
	// runner does not know is not an error.
	StopSandbox(ctx context.Context, sandboxID string) error
	// DeleteSandbox removes the sandbox. A sandbox that the runner does not
	// know is not an error.
	DeleteSandbox(ctx context.Context, sandboxID string) error
	// SetCordon cordons or uncordons the runner.
	SetCordon(cordoned bool)
}
