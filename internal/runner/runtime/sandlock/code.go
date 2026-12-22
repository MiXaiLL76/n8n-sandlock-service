// This file holds what is specific to a code sandbox: it has no home, it
// runs the code daemon in place of the sandbox daemon, and its process starts
// with the first task.
//
// The runtime of the tasks and its packages are in the image. A code sandbox
// can read them but cannot change them, so one sandbox cannot change the code
// that another sandbox runs.

package sandlock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/mixaill76/n8n-sandlock-service/internal/codetask"
	"github.com/mixaill76/n8n-sandlock-service/internal/envvar"
	runnerruntime "github.com/mixaill76/n8n-sandlock-service/internal/runner/runtime"
	sandlockpolicy "github.com/mixaill76/n8n-sandlock-service/internal/sandlock"
)

const (
	codeRuntimesFileName = "runtimes.json"
	// maxCodeMemoryMB bounds the memory of a code sandbox and the overhead,
	// so their sum cannot overflow.
	maxCodeMemoryMB = math.MaxInt32
	// maxCodeDaemonConcurrency is the most lanes the code daemon accepts.
	maxCodeDaemonConcurrency = 32
)

// codeMeta is what the runtime stores about a code sandbox.
type codeMeta struct {
	// Runtime is a name in the runtime registry of the image.
	Runtime string `json:"runtime"`
	// MemoryMB is the memory the creator asked for.
	MemoryMB       int64 `json:"memory_mb"`
	MaxConcurrency int   `json:"max_concurrency"`
}

var errNoCodeRuntime = errors.New("a code sandbox must name its runtime")

// waitFunc waits until a new daemon serves. It stops when exited closes.
type waitFunc func(ctx context.Context, sandboxID string, exited <-chan struct{}) error

// codeDaemonSettingsFromEnvironment returns the code daemon variables the
// operator set on the service or in the settings file. The code daemon gets
// no other variable of the service.
func codeDaemonSettingsFromEnvironment() map[string]string {
	settings := map[string]string{}
	for _, name := range []string{
		"CODE_DAEMON_MAX_TASK_TIMEOUT", "CODE_DAEMON_MAX_INPUT_BYTES", "CODE_DAEMON_MAX_OUTPUT_BYTES",
		"CODE_DAEMON_MAX_FILES", "CODE_DAEMON_OUTPUT_TTL", "CODE_DAEMON_MAX_RETAINED_OUTPUT_BYTES",
		"CODE_DAEMON_RUNTIME_LOG_WRITES", "CODE_DAEMON_LOG_LEVEL",
	} {
		if value := envvar.Get(name); value != "" {
			settings[name] = value
		}
	}
	return settings
}

func (c Config) codeRuntimesFile() string {
	return filepath.Join(c.CodeRuntimeDir, codeRuntimesFileName)
}

// hasCodeRuntime reports whether the runtime registry of the image has the
// runtime.
func (c Config) hasCodeRuntime(name string) (bool, error) {
	data, err := os.ReadFile(c.codeRuntimesFile())
	if err != nil {
		return false, err
	}
	var runtimesByName map[string]json.RawMessage
	if err := json.Unmarshal(data, &runtimesByName); err != nil {
		return false, fmt.Errorf("%s: %w", c.codeRuntimesFile(), err)
	}
	_, known := runtimesByName[name]
	return known, nil
}

// newCodeMeta checks that the image can run the code sandbox. It refuses with
// ErrCodeSandboxesUnsupported before anything is created.
func (r *Runtime) newCodeMeta(options *runnerruntime.CodeOptions) (*codeMeta, error) {
	if _, err := os.Stat(r.config.CodeDaemonPath); err != nil {
		return nil, fmt.Errorf("%w: code daemon: %w", runnerruntime.ErrCodeSandboxesUnsupported, err)
	}
	known, err := r.config.hasCodeRuntime(options.Runtime)
	if err != nil {
		return nil, fmt.Errorf("%w: runtime registry: %w", runnerruntime.ErrCodeSandboxesUnsupported, err)
	}
	if !known {
		return nil, fmt.Errorf("%w: the image has no runtime %q", runnerruntime.ErrCodeSandboxesUnsupported, options.Runtime)
	}
	code := &codeMeta{
		Runtime:        options.Runtime,
		MemoryMB:       options.MemoryMB,
		MaxConcurrency: min(max(options.MaxConcurrency, 1), maxCodeDaemonConcurrency),
	}
	if err := code.check(); err != nil {
		return nil, fmt.Errorf("%w: %w", runnerruntime.ErrInvalidCreateRequest, err)
	}
	return code, nil
}

// check refuses values that give a code sandbox no memory limit. The create
// checks them first, and the file meta.json can hold anything.
func (c codeMeta) check() error {
	if c.MemoryMB < codetask.MinSandboxMemoryMB || c.MemoryMB > maxCodeMemoryMB {
		return fmt.Errorf("memory of a code sandbox must be %d to %d MB, got %d", codetask.MinSandboxMemoryMB, maxCodeMemoryMB, c.MemoryMB)
	}
	if c.Runtime == "" {
		return errNoCodeRuntime
	}
	return nil
}

// buildCodeSandbox makes the directory of a code sandbox. It starts no
// process: the first task does.
func buildCodeSandbox(created *sandbox) error {
	if err := makeSandboxDirectories(created.directory, workDirName, runDirName, tmpDirName); err != nil {
		return fmt.Errorf("create sandbox directory: %w", err)
	}
	if err := writeMeta(created.directory, created.meta); err != nil {
		return fmt.Errorf("write sandbox metadata: %w", err)
	}
	return nil
}

// daemonStart returns the policy and the command of the daemon of the
// sandbox, and the function that waits for the daemon.
func (r *Runtime) daemonStart(managed *sandbox, socket, token string) (sandlockpolicy.Spec, []string, waitFunc) {
	if managed.meta.Code != nil {
		spec := r.codeSpec(managed, socket)
		spec.Environment["CODE_DAEMON_TOKEN"] = token
		return spec, []string{r.config.CodeDaemonPath}, r.waitCodeDaemon
	}
	spec := r.spec(managed)
	spec.Environment["SANDBOX_DAEMON_TOKEN"] = token
	return spec, []string{r.config.DaemonPath, "--listen-addr", "unix:" + socket}, r.waitDaemon
}

// codeSpec builds the sandlock policy of a code sandbox. It has no network,
// no home and no shared directory. It reads the system paths and the runtime
// of the image, and it writes its own three directories.
func (r *Runtime) codeSpec(managed *sandbox, socket string) sandlockpolicy.Spec {
	code := managed.meta.Code
	work, tmp := workPath(managed.directory), tmpPath(managed.directory)

	environment := r.codeDaemonSettings()
	environment["HOME"] = work
	environment["PATH"] = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	environment["TMPDIR"] = tmp
	environment["CODE_DAEMON_LISTEN_ADDR"] = "unix:" + socket
	environment["CODE_DAEMON_WORK_DIR"] = work
	environment["CODE_DAEMON_RUNTIMES_FILE"] = r.config.codeRuntimesFile()
	environment["CODE_DAEMON_RUNTIME"] = code.Runtime
	// Clamped again: an adopted sandbox has the value of its meta.json.
	environment["CODE_DAEMON_MAX_CONCURRENCY"] = strconv.Itoa(min(max(code.MaxConcurrency, 1), maxCodeDaemonConcurrency))

	spec := sandlockpolicy.Spec{
		Name:             sandboxName(managed.id),
		ReadablePaths:    append(sandlockpolicy.SystemReadablePaths(), existingPaths([]string{r.config.CodeRuntimeDir})...),
		WritablePaths:    append([]string{work, runPath(managed.directory), tmp}, sandlockpolicy.DeviceNodes()...),
		WorkingDirectory: work,
		Environment:      environment,
		MaxMemory:        sandlockpolicy.FormatMemoryMB(code.MemoryMB + r.config.CodeMemoryOverheadMB),
		MaxProcesses:     uint32(min(r.config.DefaultPidsMax, math.MaxInt32)), //nolint:gosec // The configuration is positive.
	}
	r.limitCPU(&spec, r.config.CodeCPUPercent)
	return spec
}

// waitForCodeDaemon waits until the code daemon of the sandbox answers its
// health check. The code daemon starts its runtime with the first task.
func (r *Runtime) waitForCodeDaemon(ctx context.Context, sandboxID string, exited <-chan struct{}) error {
	client := &http.Client{
		Transport:     &http.Transport{DialContext: r.dialDaemon, DisableKeepAlives: true},
		Timeout:       5 * time.Second,
		CheckRedirect: runnerruntime.RefuseRedirect,
	}
	defer client.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(ctx, daemonReadyTimeout)
	defer cancel()
	ticker := time.NewTicker(daemonPollInterval)
	defer ticker.Stop()
	for {
		if daemonIsHealthy(ctx, client, daemonURL(sandboxID)) {
			return nil
		}
		select {
		case <-exited:
			return errDaemonExited
		case <-ctx.Done():
			return fmt.Errorf("wait for the code daemon: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func daemonIsHealthy(ctx context.Context, client *http.Client, baseURL string) bool {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/healthz", http.NoBody)
	if err != nil {
		return false
	}
	response, err := client.Do(request)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	return response.StatusCode == http.StatusOK
}
