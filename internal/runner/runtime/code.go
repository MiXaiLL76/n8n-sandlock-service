// This file defines the create options of a code sandbox.

package runtime

import (
	"errors"
	"fmt"

	"github.com/mixaill76/n8n-sandlock-service/internal/codetask"
)

// ErrCodeSandboxesUnsupported is returned when CreateSandbox refuses a code
// sandbox: the runner has code sandboxes disabled, or its runtime cannot
// start them. Nothing is created.
var ErrCodeSandboxesUnsupported = errors.New("runner does not support code sandboxes")

// CodeOptions makes a sandbox a code sandbox: it starts from the code image
// and runs the code daemon.
type CodeOptions struct {
	// Runtime is the name of the runtime that runs the tasks.
	Runtime  string
	MemoryMB int64
	// MaxConcurrency is the number of tasks that can run at one time.
	MaxConcurrency int
}

func validateCodeSandboxOptions(options *CodeOptions, egress Egress) error {
	if options == nil {
		return nil
	}
	if options.MemoryMB < codetask.MinSandboxMemoryMB {
		return fmt.Errorf("code_options: memory_mb must be at least %d", codetask.MinSandboxMemoryMB)
	}
	if egress != EgressNone {
		return errors.New("code_options: a code sandbox must have egress none")
	}
	return nil
}
