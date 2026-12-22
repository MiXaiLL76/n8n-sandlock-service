// Package sandlock implements the sandbox runtime on sandlock process
// sandboxes. A sandbox is a directory on the host and, while it runs, a
// sandbox daemon confined to that directory. Everything the daemon starts
// inherits the confinement.
//
// A stopped sandbox is its directory alone. No process outlives the service,
// so after a restart every sandbox is stopped and the next request starts it.
package sandlock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/mixaill76/n8n-sandlock-service/internal/envvar"
	runnerruntime "github.com/mixaill76/n8n-sandlock-service/internal/runner/runtime"
	sandlockpolicy "github.com/mixaill76/n8n-sandlock-service/internal/sandlock"
)

var errShuttingDown = errors.New("the runtime is shutting down")

// stopTimeout is how long the runtime waits for a killed sandbox to end.
const stopTimeout = 30 * time.Second

// sandbox is one managed sandbox. The mutex of the Runtime guards the fields
// below transition.
type sandbox struct {
	id        string
	directory string
	meta      meta

	// transition serializes create, stop, wake and delete of the sandbox.
	transition sync.Mutex

	// process is nil while the sandbox is stopped.
	process sandlockpolicy.Process
	// exited closes when process ends.
	exited chan struct{}
	// stopRequested tells the watcher that the runtime ended the process.
	stopRequested bool
	// crashed is set when the process ended by itself. The next wake clears
	// it and reports a recovery.
	crashed bool
	// deleted is set when the sandbox left the runtime.
	deleted bool
	// token starts each connection to the daemon of the current process.
	token string
}

// Runtime manages sandboxes that are sandlock process sandboxes.
type Runtime struct {
	config    Config
	resources sandlockpolicy.Resources

	// The functions below are fields so tests can replace them.
	available    func() error
	startProcess func(spec sandlockpolicy.Spec, output io.Writer, argv ...string) (sandlockpolicy.Process, error)
	seedHome     func(ctx context.Context, templateDir, home string) error
	waitDaemon   waitFunc
	// interfaceAddresses returns the addresses of the service itself.
	interfaceAddresses func() []netip.Addr
	peerProcessID      func(connection net.Conn) (int, error)
	daemonSettings     func() map[string]string
	codeDaemonSettings func() map[string]string
	waitCodeDaemon     waitFunc

	wakes singleflight.Group

	readyOnce sync.Once
	ready     chan struct{}

	mutex         sync.Mutex
	sandboxesByID map[string]*sandbox
	// closing is set by Shutdown. No sandbox starts after it.
	closing bool
	// errPrepare is why the runtime cannot serve, set by Prepare.
	errPrepare error
	prepared   bool
}

var _ runnerruntime.Runtime = (*Runtime)(nil)

// New makes a runtime. It starts no sandbox and touches no file; Prepare
// does the checks.
func New(config Config) *Runtime {
	runtime := &Runtime{
		config:             config,
		resources:          sandlockpolicy.ContainerResources(),
		available:          sandlockpolicy.Available,
		startProcess:       sandlockpolicy.Start,
		seedHome:           seedHome,
		interfaceAddresses: localAddresses,
		peerProcessID:      peerProcessID,
		daemonSettings:     daemonSettingsFromEnvironment,
		codeDaemonSettings: codeDaemonSettingsFromEnvironment,
		ready:              make(chan struct{}),
		sandboxesByID:      make(map[string]*sandbox),
	}
	runtime.waitDaemon = runtime.waitForDaemon
	runtime.waitCodeDaemon = runtime.waitForCodeDaemon
	// Every runner client reaches a daemon through its socket.
	runnerruntime.UseDaemonDialer(runtime.dialDaemon)
	return runtime
}

// daemonSettingsFromEnvironment returns the daemon variables the operator set
// on the service or in the settings file. The daemon gets no other variable
// of the service.
func daemonSettingsFromEnvironment() map[string]string {
	settings := map[string]string{}
	for _, name := range []string{"SANDBOX_EXEC_MAX_EVENT_BYTES", "SANDBOX_EXEC_RETAIN", "SANDBOX_DAEMON_LOG_LEVEL"} {
		if value := envvar.Get(name); value != "" {
			settings[name] = value
		}
	}
	return settings
}

// Prepare checks that the host can confine sandboxes and that the image has
// what a sandbox needs, then adopts the sandboxes an earlier process left.
func (r *Runtime) Prepare(_ context.Context) {
	err := r.prepare()
	r.mutex.Lock()
	r.errPrepare = err
	r.prepared = err == nil
	r.mutex.Unlock()
	if err != nil {
		slog.Error("sandlock runtime is not usable", "error", err)
		return
	}
	r.readyOnce.Do(func() { close(r.ready) })
	slog.Info("sandlock runtime ready", "landlock_abi", sandlockpolicy.LandlockABI(), "data_dir", r.config.DataDir)
}

func (r *Runtime) prepare() error {
	if err := r.available(); err != nil {
		return err
	}
	if info, err := os.Stat(r.config.TemplateDir); err != nil || !info.IsDir() {
		return fmt.Errorf("home template %s is not a directory", r.config.TemplateDir)
	}
	if _, err := os.Stat(r.config.DaemonPath); err != nil {
		return fmt.Errorf("sandbox daemon: %w", err)
	}
	if err := os.MkdirAll(sandboxesRoot(r.config.DataDir), 0o700); err != nil {
		return err
	}
	return r.adoptSandboxes()
}

// adoptSandboxes registers the sandbox directories on disk as stopped
// sandboxes. A directory without meta.json is an unfinished create and is
// removed.
func (r *Runtime) adoptSandboxes() error {
	entries, err := os.ReadDir(sandboxesRoot(r.config.DataDir))
	if err != nil {
		return err
	}
	r.mutex.Lock()
	defer r.mutex.Unlock()
	for _, entry := range entries {
		directory := filepath.Join(sandboxesRoot(r.config.DataDir), entry.Name())
		if !entry.IsDir() || !validSandboxID(entry.Name()) {
			slog.Warn("ignoring an entry that is not a sandbox directory", "path", directory)
			continue
		}
		stored, err := readMeta(directory)
		if errors.Is(err, fs.ErrNotExist) {
			slog.Warn("removing unfinished sandbox directory", "path", directory)
			if err := removeTree(directory); err != nil {
				slog.Warn("remove unfinished sandbox directory", "path", directory, "error", err)
			}
			continue
		}
		// Another error says nothing about the sandbox, so its files stay.
		if err != nil {
			slog.Error("sandbox directory with unreadable metadata is not adopted", "path", directory, "error", err)
			continue
		}
		if stored.Code != nil {
			if err := stored.Code.check(); err != nil {
				slog.Error("code sandbox directory with metadata that is not valid is not adopted", "path", directory, "error", err)
				continue
			}
		}
		if _, known := r.sandboxesByID[entry.Name()]; !known {
			r.sandboxesByID[entry.Name()] = &sandbox{id: entry.Name(), directory: directory, meta: stored}
		}
	}
	return nil
}

// SandboxIDs returns the IDs of all sandboxes of the runtime.
func (r *Runtime) SandboxIDs() []string {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	ids := make([]string, 0, len(r.sandboxesByID))
	for id := range r.sandboxesByID {
		ids = append(ids, id)
	}
	return ids
}

// Ready reports whether the runtime can accept sandbox work.
func (r *Runtime) Ready(context.Context) error {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.errPrepare != nil {
		return r.errPrepare
	}
	if !r.prepared {
		return errors.New("sandlock runtime is not prepared yet")
	}
	return nil
}

// ReadyCh returns a channel that closes when the runtime first becomes ready.
func (r *Runtime) ReadyCh() <-chan struct{} { return r.ready }

// Capacity reports how many sandboxes exist. A stopped sandbox keeps its
// slot: it keeps its files, and a request can start it at any time.
func (r *Runtime) Capacity(context.Context) (runnerruntime.Capacity, error) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return runnerruntime.Capacity{Used: clampInt32(len(r.sandboxesByID)), Total: r.config.CapacityTotal}, nil
}

func clampInt32(value int) int32 {
	return int32(min(value, math.MaxInt32)) //nolint:gosec // The value is capped.
}

// CreateSandbox makes the directory of a sandbox and starts its daemon. The
// daemon of a code sandbox starts later, with the first task.
func (r *Runtime) CreateSandbox(ctx context.Context, sandboxID string, opts *runnerruntime.CreateOptions) (*runnerruntime.SandboxInfo, error) {
	if err := r.Ready(ctx); err != nil {
		return nil, err
	}
	if opts == nil {
		opts = &runnerruntime.CreateOptions{}
	}
	if !validSandboxID(sandboxID) {
		return nil, fmt.Errorf("sandbox ID must have %d to %d letters, digits or hyphens", minSandboxIDBytes, maxSandboxIDBytes)
	}

	var code *codeMeta
	if opts.CodeOpts != nil {
		var err error
		if code, err = r.newCodeMeta(opts.CodeOpts); err != nil {
			return nil, err
		}
	}

	created := &sandbox{
		id:        sandboxID,
		directory: sandboxDirectory(r.config.DataDir, sandboxID),
		meta:      meta{BlockEgress: opts.BlockEgress(), CreatedAt: time.Now().UTC(), Code: code},
	}
	created.transition.Lock()
	defer created.transition.Unlock()

	r.mutex.Lock()
	if _, exists := r.sandboxesByID[sandboxID]; exists {
		r.mutex.Unlock()
		return nil, fmt.Errorf("sandbox %s already exists", sandboxID)
	}
	if total := int(r.config.CapacityTotal); total > 0 && len(r.sandboxesByID) >= total {
		r.mutex.Unlock()
		return nil, fmt.Errorf("%w: %d sandboxes", runnerruntime.ErrCapacityExhausted, total)
	}
	r.sandboxesByID[sandboxID] = created
	r.mutex.Unlock()

	if err := r.buildSandbox(ctx, created); err != nil {
		r.discard(created)
		return nil, err
	}
	slog.Info("sandbox created", "sandbox_id", sandboxID, "block_egress", created.meta.BlockEgress, "code", code != nil)
	return sandboxInfo(sandboxID), nil
}

func (r *Runtime) buildSandbox(ctx context.Context, created *sandbox) error {
	if created.meta.Code != nil {
		return buildCodeSandbox(created)
	}
	if err := makeSandboxDirectories(created.directory, homeDirName, runDirName, tmpDirName); err != nil {
		return fmt.Errorf("create sandbox directory: %w", err)
	}
	if err := r.seedHome(ctx, r.config.TemplateDir, homePath(created.directory)); err != nil {
		return err
	}
	if err := writeMeta(created.directory, created.meta); err != nil {
		return fmt.Errorf("write sandbox metadata: %w", err)
	}
	return r.startDaemon(ctx, created)
}

// discard removes a sandbox whose create failed. It does not use the context
// of the create, which can be what failed.
func (r *Runtime) discard(failed *sandbox) {
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	if err := r.stopDaemon(ctx, failed); err != nil {
		slog.Warn("stop sandbox after failed create", "sandbox_id", failed.id, "error", err)
	}
	if err := removeTree(failed.directory); err != nil {
		slog.Warn("remove sandbox after failed create", "sandbox_id", failed.id, "error", err)
	}
	r.mutex.Lock()
	failed.deleted = true
	delete(r.sandboxesByID, failed.id)
	r.mutex.Unlock()
}

func sandboxInfo(sandboxID string) *runnerruntime.SandboxInfo {
	// A sandbox has no address of its own. The loopback address tells callers
	// that the daemon is on this host.
	return &runnerruntime.SandboxInfo{ID: sandboxID, Name: sandboxName(sandboxID)}
}

// sandboxName has the full ID: sandlock refuses two running sandboxes with
// one name.
func sandboxName(sandboxID string) string {
	return "sandbox-" + sandboxID
}

func (r *Runtime) lookup(sandboxID string) (*sandbox, error) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	found, exists := r.sandboxesByID[sandboxID]
	if !exists {
		return nil, runnerruntime.ErrSandboxNotFound
	}
	return found, nil
}

// GetSandboxInfo returns information about a sandbox.
func (r *Runtime) GetSandboxInfo(_ context.Context, sandboxID string) (*runnerruntime.SandboxInfo, error) {
	if _, err := r.lookup(sandboxID); err != nil {
		return nil, err
	}
	return sandboxInfo(sandboxID), nil
}

// DaemonURL returns the URL of the daemon of a running sandbox.
func (r *Runtime) DaemonURL(_ context.Context, sandboxID string) (string, error) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	found, exists := r.sandboxesByID[sandboxID]
	if !exists {
		return "", runnerruntime.ErrSandboxNotFound
	}
	if found.process == nil {
		return "", runnerruntime.ErrSandboxNotRunning
	}
	return daemonURL(sandboxID), nil
}

// StopSandbox ends the processes of a sandbox and keeps its files.
func (r *Runtime) StopSandbox(ctx context.Context, sandboxID string) error {
	found, err := r.lookup(sandboxID)
	if err != nil {
		return err
	}
	found.transition.Lock()
	defer found.transition.Unlock()
	if err := r.stopDaemon(ctx, found); err != nil {
		return err
	}
	// A stop is not a crash, and it also ends the report of an earlier one:
	// the caller stopped the sandbox on purpose.
	r.mutex.Lock()
	found.crashed = false
	r.mutex.Unlock()
	return nil
}

// EnsureSandboxRunning starts the daemon of a stopped sandbox. Concurrent
// calls for one sandbox share one start.
func (r *Runtime) EnsureSandboxRunning(ctx context.Context, sandboxID string) (runnerruntime.WakeResult, error) {
	if err := ctx.Err(); err != nil {
		return runnerruntime.WakeResult{}, err
	}
	recovered, err, _ := r.wakes.Do(sandboxID, func() (any, error) {
		// Not the context of the caller: one caller that leaves must not fail
		// the others that wait for the same start.
		wakeContext, cancel := context.WithTimeout(context.Background(), runnerruntime.TransitionBudget)
		defer cancel()
		return r.wake(wakeContext, sandboxID)
	})
	wasRecovery, _ := recovered.(bool)
	return runnerruntime.WakeResult{Recovered: wasRecovery}, err
}

// wake reports whether the start was a recovery from a crash.
func (r *Runtime) wake(ctx context.Context, sandboxID string) (bool, error) {
	found, err := r.lookup(sandboxID)
	if err != nil {
		return false, err
	}
	found.transition.Lock()
	defer found.transition.Unlock()

	r.mutex.Lock()
	deleted, running, recovering := found.deleted, found.process != nil, found.crashed
	r.mutex.Unlock()
	if deleted {
		return false, runnerruntime.ErrSandboxNotFound
	}
	if running {
		return false, nil
	}
	if err := r.startDaemon(ctx, found); err != nil {
		return recovering, err
	}
	// Cleared only now, so a failed recovery is reported by the next wake.
	r.mutex.Lock()
	found.crashed = false
	r.mutex.Unlock()
	if recovering {
		slog.Info("sandbox recovered", "sandbox_id", sandboxID)
	}
	return recovering, nil
}

// DeleteSandbox ends a sandbox and removes its files. The cancellation of the
// caller does not stop it, so a caller that leaves cannot leave it half done.
func (r *Runtime) DeleteSandbox(ctx context.Context, sandboxID string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runnerruntime.TransitionBudget)
	defer cancel()
	found, err := r.lookup(sandboxID)
	if err != nil {
		return err
	}
	found.transition.Lock()
	defer found.transition.Unlock()

	r.mutex.Lock()
	deleted := found.deleted
	r.mutex.Unlock()
	if deleted {
		return runnerruntime.ErrSandboxNotFound
	}
	if err := r.stopDaemon(ctx, found); err != nil {
		return err
	}
	if err := removeTree(found.directory); err != nil {
		return fmt.Errorf("remove sandbox files: %w", err)
	}
	r.mutex.Lock()
	found.deleted = true
	delete(r.sandboxesByID, sandboxID)
	r.mutex.Unlock()
	slog.Info("sandbox deleted", "sandbox_id", sandboxID)
	return nil
}

// Shutdown ends every running sandbox. The files stay.
func (r *Runtime) Shutdown(ctx context.Context) {
	r.mutex.Lock()
	r.closing = true
	all := make([]*sandbox, 0, len(r.sandboxesByID))
	for _, managed := range r.sandboxesByID {
		all = append(all, managed)
	}
	r.mutex.Unlock()

	var stops sync.WaitGroup
	for _, managed := range all {
		stops.Go(func() {
			if err := r.stopDaemon(ctx, managed); err != nil {
				slog.Warn("stop sandbox at shutdown", "sandbox_id", managed.id, "error", err)
			}
		})
	}
	stops.Wait()
}

// startDaemon starts the daemon of the sandbox and waits until it serves. The
// caller holds the transition lock.
func (r *Runtime) startDaemon(ctx context.Context, managed *sandbox) error {
	socket := socketPath(managed.directory)
	if err := os.Remove(socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove old daemon socket: %w", err)
	}
	token, err := newToken()
	if err != nil {
		return fmt.Errorf("make daemon token: %w", err)
	}
	spec, command, wait := r.daemonStart(managed, socket, token)
	process, err := r.startProcess(spec, &logWriter{sandboxID: managed.id}, command...)
	if err != nil {
		return fmt.Errorf("start sandbox: %w", err)
	}
	exited := make(chan struct{})
	r.mutex.Lock()
	closing := r.closing
	managed.process, managed.exited, managed.stopRequested = process, exited, closing
	managed.token = token
	r.mutex.Unlock()
	go r.watch(managed, process, exited)
	// Shutdown already made its list of sandboxes to stop, so it does not
	// stop this one.
	if closing {
		if err := process.Kill(); err != nil {
			slog.Warn("kill a sandbox that started at shutdown", "sandbox_id", managed.id, "error", err)
			return errShuttingDown
		}
		select {
		case <-exited:
		case <-time.After(stopTimeout):
			slog.Warn("a sandbox that started at shutdown did not end", "sandbox_id", managed.id)
		}
		return errShuttingDown
	}

	if err := wait(ctx, managed.id, exited); err != nil {
		stopContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
		defer cancel()
		if stopErr := r.stopDaemon(stopContext, managed); stopErr != nil {
			slog.Warn("stop sandbox after failed start", "sandbox_id", managed.id, "error", stopErr)
		}
		return fmt.Errorf("connect to daemon: %w", err)
	}
	return nil
}

// existingPaths returns the paths that exist. A grant on a path that does
// not exist can make the start of a sandbox fail, and the shared directory
// is there only when the operator mounts it.
func existingPaths(paths []string) []string {
	var existing []string
	for _, path := range paths {
		if _, err := os.Stat(path); err == nil {
			existing = append(existing, path)
		}
	}
	return existing
}

// newToken returns a random token for one daemon process.
func newToken() (string, error) {
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	return hex.EncodeToString(random), nil
}

// watch waits for the process to end. An end the runtime did not ask for is a
// crash: the sandbox lost every process it ran, and the next request must be
// told.
func (r *Runtime) watch(managed *sandbox, process sandlockpolicy.Process, exited chan struct{}) {
	exit, err := process.Wait()
	r.mutex.Lock()
	requested := managed.stopRequested
	if managed.process == process {
		managed.process = nil
		// Never cleared here: a start that the runtime ended because the
		// daemon did not serve must not hide an earlier crash.
		if !requested {
			managed.crashed = true
		}
	}
	r.mutex.Unlock()
	close(exited)
	if requested {
		return
	}
	slog.Warn("sandbox daemon ended by itself", "sandbox_id", managed.id, "exit_code", exit.Code, "signal", exit.Signal, "error", err)
}

// stopDaemon kills the sandbox and waits for it to end. It does nothing for a
// stopped sandbox.
func (r *Runtime) stopDaemon(ctx context.Context, managed *sandbox) error {
	r.mutex.Lock()
	process, exited := managed.process, managed.exited
	if process != nil {
		managed.stopRequested = true
	}
	r.mutex.Unlock()
	if process == nil {
		return nil
	}
	if err := process.Kill(); err != nil {
		return fmt.Errorf("kill sandbox: %w", err)
	}
	select {
	case <-exited:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for sandbox to end: %w", ctx.Err())
	}
}

// spec builds the sandlock policy of a sandbox.
func (r *Runtime) spec(managed *sandbox) sandlockpolicy.Spec {
	home, tmp := homePath(managed.directory), tmpPath(managed.directory)
	allow, deny := sandlockpolicy.NetRules(r.config.Network, managed.meta.BlockEgress, sandlockpolicy.Nameservers())
	if len(allow) > 0 {
		deny = append(deny, serviceDenyRules(r.config.ServicePorts, r.interfaceAddresses())...)
	}

	environment := r.daemonSettings()
	environment["HOME"] = home
	environment["PATH"] = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	environment["TMPDIR"] = tmp
	environment["SANDBOX_DAEMON_HOME"] = home
	environment["SANDBOX_DAEMON_REWRITE_COMMAND_HOME"] = fmt.Sprint(r.config.RewriteCommandHome)
	environment["SANDBOX_DAEMON_REWRITE_OUTPUT_HOME"] = fmt.Sprint(r.config.RewriteOutputHome)

	spec := sandlockpolicy.Spec{
		Name:             sandboxName(managed.id),
		ReadablePaths:    append(sandlockpolicy.SystemReadablePaths(), existingPaths(r.config.readablePaths())...),
		WritablePaths:    append([]string{home, runPath(managed.directory), tmp}, sandlockpolicy.DeviceNodes()...),
		WorkingDirectory: home,
		Environment:      environment,
		NetAllow:         allow,
		NetDeny:          deny,
		MaxMemory:        sandlockpolicy.FormatMemoryMB(r.config.DefaultMemoryMB),
		MaxProcesses:     uint32(min(r.config.DefaultPidsMax, math.MaxInt32)), //nolint:gosec // The configuration is positive.
	}
	if len(allow) > 0 {
		spec.NetAllowBind = r.config.Network.AllowBind
	}
	r.limitCPU(&spec, r.config.DefaultCPUPercent)
	return spec
}

// limitCPU sets the CPU limit of a sandbox, as a percentage of one core.
func (r *Runtime) limitCPU(spec *sandlockpolicy.Spec, percent int) {
	// Up to one core is a throttle. More than one core is a set of cores:
	// sandlock throttles to at most one.
	cores := (percent + 99) / 100
	spec.ReportedCPUs = uint32(cores) //nolint:gosec // The configuration is positive.
	if percent <= 100 {
		spec.MaxCPUPercent = uint8(percent) //nolint:gosec // At most 100.
	} else {
		spec.CPUCores = sandlockpolicy.FirstCores(r.resources, cores)
	}
}
