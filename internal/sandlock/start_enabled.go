//go:build sandlock

// This file starts sandbox processes through the sandlock library. It needs
// cgo, libsandlock_ffi.so and its pkg-config file, so it builds only with the
// "sandlock" tag.

package sandlock

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	sandlocklib "github.com/multikernel/sandlock/go"
)

// outputDrainTimeout is how long Wait reads the output of a sandbox that
// ended. A process that outlives the first one can keep the pipes open.
const outputDrainTimeout = 5 * time.Second

var (
	probeOnce  sync.Once
	errProbe   error
	probeLimit = 10 * time.Second
)

// Available reports whether this host can confine a sandbox. It runs a real
// sandbox one time and keeps the result.
func Available() error {
	probeOnce.Do(func() { errProbe = probe() })
	return errProbe
}

// LandlockABI returns the Landlock ABI of the kernel, or a negative number
// when the kernel has no Landlock.
func LandlockABI() int { return sandlocklib.LandlockABIVersion() }

// Start runs argv in a new sandbox with the policy in spec. The standard
// output and standard error of the sandbox go to output.
func Start(spec Spec, output io.Writer, argv ...string) (Process, error) {
	if err := Available(); err != nil {
		return nil, err
	}
	return start(spec, output, argv...)
}

func start(spec Spec, output io.Writer, argv ...string) (*process, error) {
	sandbox := toLibrarySandbox(spec)
	native, err := sandbox.Popen(sandlocklib.Stdio{
		Stdin:  sandlocklib.StdioNull,
		Stdout: sandlocklib.StdioPiped,
		Stderr: sandlocklib.StdioPiped,
	}, argv...)
	if err != nil {
		return nil, fmt.Errorf("sandlock: %w", err)
	}
	started := &process{native: native, drained: make(chan struct{})}
	// The two copies write to output at the same time.
	shared := &lockedWriter{writer: output}
	var copies sync.WaitGroup
	for _, stream := range []*os.File{native.Stdout, native.Stderr} {
		copies.Go(func() { _, _ = io.Copy(shared, stream) })
	}
	go func() {
		copies.Wait()
		close(started.drained)
	}()
	return started, nil
}

type process struct {
	native  *sandlocklib.Process
	drained chan struct{}
}

func (p *process) Wait() (Exit, error) {
	result, err := p.native.Wait()
	// Wait of the library leaves the other processes of the sandbox alive.
	// Shutdown ends them, so they do not hold the pipes open.
	_, _ = p.native.Shutdown()
	select {
	case <-p.drained:
	case <-time.After(outputDrainTimeout):
	}
	// Close also closes the pipes, which ends a copy that is still reading.
	_ = p.native.Close()
	// Close does not always end a read of a pipe that a process of the
	// sandbox still holds open. The copies are then left behind.
	select {
	case <-p.drained:
	case <-time.After(outputDrainTimeout):
	}
	if err != nil {
		return Exit{}, fmt.Errorf("sandlock: %w", err)
	}
	exit := Exit{Code: result.ExitCode}
	if result.Reason != sandlocklib.ReasonExited {
		exit.Code = -1
		exit.Signal = max(result.Signal, 0)
	}
	return exit, nil
}

func (p *process) ProcessID() int { return p.native.Pid() }

func (p *process) Kill() error {
	if err := p.native.Kill(); err != nil {
		return fmt.Errorf("sandlock: %w", err)
	}
	return nil
}

type lockedWriter struct {
	mutex  sync.Mutex
	writer io.Writer
}

func (w *lockedWriter) Write(data []byte) (int, error) {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	return w.writer.Write(data)
}

func toLibrarySandbox(spec Spec) *sandlocklib.Sandbox {
	return &sandlocklib.Sandbox{
		Name:              spec.Name,
		FSReadable:        spec.ReadablePaths,
		FSWritable:        spec.WritablePaths,
		Cwd:               spec.WorkingDirectory,
		NetAllow:          spec.NetAllow,
		NetDeny:           spec.NetDeny,
		NetAllowBind:      spec.NetAllowBind,
		CleanEnv:          true,
		Env:               spec.Environment,
		MaxMemory:         spec.MaxMemory,
		MaxProcesses:      spec.MaxProcesses,
		MaxCPU:            spec.MaxCPUPercent,
		CPUCores:          spec.CPUCores,
		NumCPUs:           spec.ReportedCPUs,
		NoCoredump:        true,
		ExtraDenySyscalls: spec.extraDenySyscalls(),
	}
}

// probe starts a sandbox and checks the two properties everything else
// depends on: the sandbox can write its own directory, and it cannot read a
// directory it was not given.
func probe() error {
	if abi := sandlocklib.LandlockABIVersion(); abi < MinLandlockABI {
		return fmt.Errorf("%w: Landlock ABI %d or newer is necessary, the kernel has %d", ErrUnavailable, MinLandlockABI, abi)
	}
	root, err := os.MkdirTemp("", "sandlock-probe-*")
	if err != nil {
		return fmt.Errorf("sandlock probe: %w", err)
	}
	defer os.RemoveAll(root)
	own, other := filepath.Join(root, "own"), filepath.Join(root, "other")
	for _, directory := range []string{own, other} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			return fmt.Errorf("sandlock probe: %w", err)
		}
	}
	if err := os.WriteFile(filepath.Join(other, "hidden"), []byte("hidden"), 0o600); err != nil {
		return fmt.Errorf("sandlock probe: %w", err)
	}

	const script = `set -eu
printf written > created
test "$(cat created)" = written
if cat "$OTHER/hidden" >/dev/null 2>&1; then exit 41; fi
if ls "$OTHER" >/dev/null 2>&1; then exit 42; fi
printf sandlock-ok
`
	var output bytes.Buffer
	started, err := start(Spec{
		Name:             "sandlock-probe",
		ReadablePaths:    SystemReadablePaths(),
		WritablePaths:    append([]string{own}, DeviceNodes()...),
		WorkingDirectory: own,
		Environment:      map[string]string{"PATH": "/usr/bin:/bin", "OTHER": other},
	}, &output, "/bin/sh", "-c", script)
	if err != nil {
		return fmt.Errorf("%w: probe: %w", ErrUnavailable, err)
	}
	timer := time.AfterFunc(probeLimit, func() { _ = started.Kill() })
	defer timer.Stop()
	exit, err := started.Wait()
	if err != nil {
		return fmt.Errorf("%w: probe: %w", ErrUnavailable, err)
	}
	if exit.Code != 0 || !strings.Contains(output.String(), "sandlock-ok") {
		return fmt.Errorf("%w: probe ended with code %d, signal %d, output %q", ErrUnavailable, exit.Code, exit.Signal, output.String())
	}
	return nil
}
