package sandlock

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	runnerruntime "github.com/mixaill76/n8n-sandlock-service/internal/runner/runtime"
	sandlockpolicy "github.com/mixaill76/n8n-sandlock-service/internal/sandlock"
)

const (
	firstID  = "11111111-1111-4111-8111-111111111111"
	secondID = "22222222-2222-4222-8222-222222222222"
)

// fakeProcess is a sandbox process that runs until Kill or crash.
type fakeProcess struct {
	once sync.Once
	done chan struct{}
}

func newFakeProcess() *fakeProcess { return &fakeProcess{done: make(chan struct{})} }

func (p *fakeProcess) Wait() (sandlockpolicy.Exit, error) {
	<-p.done
	return sandlockpolicy.Exit{Code: -1, Signal: 9}, nil
}

func (p *fakeProcess) Kill() error {
	p.once.Do(func() { close(p.done) })
	return nil
}

func (p *fakeProcess) ProcessID() int { return 4242 }

func (p *fakeProcess) crash() { _ = p.Kill() }

// harness is a Runtime whose sandboxes are fake processes.
type harness struct {
	*Runtime
	mutex     sync.Mutex
	specs     []sandlockpolicy.Spec
	arguments [][]string
	processes []*fakeProcess
	errStart  error
	errWait   error
}

func newHarness(t *testing.T, change func(*Config)) *harness {
	t.Helper()
	dataDir := t.TempDir()
	templateDir := filepath.Join(t.TempDir(), "template")
	if err := os.MkdirAll(templateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	daemonPath := filepath.Join(t.TempDir(), "sandbox-daemon")
	if err := os.WriteFile(daemonPath, []byte("daemon"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := Config{
		DataDir:            dataDir,
		DefaultMemoryMB:    256,
		DefaultCPUPercent:  50,
		DefaultPidsMax:     64,
		TemplateDir:        templateDir,
		DaemonPath:         daemonPath,
		RewriteCommandHome: true,
		RewriteOutputHome:  true,
		Network:            sandlockpolicy.DefaultNetworkPolicy(),
	}
	if change != nil {
		change(&config)
	}
	if config.CodeDaemonPath == "" {
		config.CodeDaemonPath = filepath.Join(t.TempDir(), "no-code-daemon")
	}
	if config.CodeRuntimeDir == "" {
		config.CodeRuntimeDir = filepath.Join(t.TempDir(), "no-code-runtime")
	}
	h := &harness{Runtime: New(config)}
	h.available = func() error { return nil }
	h.daemonSettings = func() map[string]string { return map[string]string{"SANDBOX_EXEC_RETAIN": "1m"} }
	h.seedHome = func(_ context.Context, _, home string) error {
		return os.WriteFile(filepath.Join(home, "seeded"), nil, 0o600)
	}
	h.startProcess = func(spec sandlockpolicy.Spec, _ io.Writer, argv ...string) (sandlockpolicy.Process, error) {
		h.mutex.Lock()
		defer h.mutex.Unlock()
		if h.errStart != nil {
			return nil, h.errStart
		}
		process := newFakeProcess()
		h.specs = append(h.specs, spec)
		h.arguments = append(h.arguments, argv)
		h.processes = append(h.processes, process)
		return process, nil
	}
	h.waitDaemon = func(context.Context, string, <-chan struct{}) error {
		h.mutex.Lock()
		defer h.mutex.Unlock()
		return h.errWait
	}
	h.waitCodeDaemon = h.waitDaemon
	h.Prepare(t.Context())
	if err := h.Ready(t.Context()); err != nil {
		t.Fatalf("runtime not ready: %v", err)
	}
	return h
}

func (h *harness) lastProcess() *fakeProcess {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	return h.processes[len(h.processes)-1]
}

func (h *harness) starts() int {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	return len(h.processes)
}

func (h *harness) create(t *testing.T, id string, opts *runnerruntime.CreateOptions) {
	t.Helper()
	if _, err := h.CreateSandbox(t.Context(), id, opts); err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
}

// waitNotRunning waits for the watcher to see that a process ended.
func (h *harness) waitNotRunning(t *testing.T, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := h.DaemonURL(t.Context(), id); errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("sandbox %s still runs", id)
}

func TestCreateStartsConfinedDaemon(t *testing.T) {
	h := newHarness(t, nil)
	info, err := h.CreateSandbox(t.Context(), firstID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != firstID || info.Name != "sandbox-"+firstID {
		t.Errorf("info = %+v", info)
	}
	directory := sandboxDirectory(h.config.DataDir, firstID)
	home := homePath(directory)
	if _, err := os.Stat(filepath.Join(home, "seeded")); err != nil {
		t.Errorf("home was not seeded: %v", err)
	}
	if _, err := readMeta(directory); err != nil {
		t.Errorf("metadata: %v", err)
	}

	spec := h.specs[0]
	if spec.WorkingDirectory != home || spec.MaxMemory != "256M" || spec.MaxProcesses != 64 {
		t.Errorf("spec = %+v", spec)
	}
	if spec.MaxCPUPercent != 50 || spec.ReportedCPUs != 1 || spec.CPUCores != nil {
		t.Errorf("CPU limits: percent %d, reported %d, cores %v", spec.MaxCPUPercent, spec.ReportedCPUs, spec.CPUCores)
	}
	for _, path := range []string{home, runPath(directory), tmpPath(directory)} {
		if !slices.Contains(spec.WritablePaths, path) {
			t.Errorf("%s is not writable", path)
		}
	}
	for _, path := range append(slices.Clone(spec.WritablePaths), spec.ReadablePaths...) {
		// A grant on the data dir or on the sandboxes root opens every sandbox.
		if sandlockpolicy.PathWithin(sandboxesRoot(h.config.DataDir), path) {
			t.Errorf("grant %s contains the directories of all sandboxes", path)
		}
	}
	want := map[string]string{
		"HOME":                                home,
		"TMPDIR":                              tmpPath(directory),
		"SANDBOX_DAEMON_HOME":                 home,
		"SANDBOX_DAEMON_REWRITE_COMMAND_HOME": "true",
		"SANDBOX_DAEMON_REWRITE_OUTPUT_HOME":  "true",
		"SANDBOX_EXEC_RETAIN":                 "1m",
	}
	for name, value := range want {
		if spec.Environment[name] != value {
			t.Errorf("environment %s = %q, want %q", name, spec.Environment[name], value)
		}
	}
	if len(spec.NetAllow) == 0 || len(spec.NetDeny) == 0 {
		t.Errorf("public egress: allow %v, %d deny rules", spec.NetAllow, len(spec.NetDeny))
	}
	wantArguments := []string{h.config.DaemonPath, "--listen-addr", "unix:" + socketPath(directory)}
	if !slices.Equal(h.arguments[0], wantArguments) {
		t.Errorf("arguments = %v", h.arguments[0])
	}

	url, err := h.DaemonURL(t.Context(), firstID)
	if err != nil || url != "http://"+firstID+".sandbox" {
		t.Errorf("DaemonURL = %q, %v", url, err)
	}
}

func TestCreateWithoutEgressGetsNoNetwork(t *testing.T) {
	h := newHarness(t, func(config *Config) { config.Network.AllowBind = []string{"8080"} })
	h.create(t, firstID, &runnerruntime.CreateOptions{Egress: runnerruntime.EgressNone})
	spec := h.specs[0]
	if spec.NetAllow != nil || spec.NetDeny != nil || spec.NetAllowBind != nil {
		t.Errorf("allow %v, deny %v, bind %v", spec.NetAllow, spec.NetDeny, spec.NetAllowBind)
	}
}

func TestServicePortsAreDeniedOnOwnAddresses(t *testing.T) {
	h := newHarness(t, func(config *Config) {
		config.ServicePorts = []uint16{8080, 9100}
		config.Network = sandlockpolicy.NetworkPolicy{}
	})
	h.interfaceAddresses = func() []netip.Addr {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("203.0.113.9"), netip.MustParseAddr("2001:db8::9")}
	}
	h.create(t, firstID, nil)
	// The operator opened loopback and private ranges. The ports of the
	// service stay denied.
	want := []string{"127.0.0.1:8080,9100", "203.0.113.9:8080,9100", "[2001:db8::9]:8080,9100"}
	if !slices.Equal(h.specs[0].NetDeny, want) {
		t.Fatalf("deny = %v, want %v", h.specs[0].NetDeny, want)
	}
	if h.specs[0].Environment["SANDBOX_DAEMON_TOKEN"] == "" {
		t.Error("the daemon got no token")
	}
}

func TestRemoveTreeRemovesDirectoriesWithoutPermissions(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sandbox")
	locked := filepath.Join(root, "home", "a")
	if err := os.MkdirAll(filepath.Join(locked, "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if err := removeTree(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the tree stays: %v", err)
	}
}

// skipUnlessLinux skips a test that needs the path rules of Linux.
func skipUnlessLinux(t *testing.T) {
	t.Helper()
	if goruntime.GOOS != "linux" {
		t.Skip("the configuration is checked with the path rules of Linux")
	}
}

func TestConfigRejectsGrantsThatOpenTheDataDir(t *testing.T) {
	skipUnlessLinux(t)
	base := Config{
		DataDir: "/var/lib/sandbox", TemplateDir: "/opt/sandbox/template", DaemonPath: "/usr/local/bin/sandbox-daemon",
		CodeDaemonPath: "/usr/local/bin/code-daemon", CodeRuntimeDir: "/opt/sandbox/code-runtime",
	}
	if err := base.validate(); err != nil {
		t.Fatalf("valid configuration: %v", err)
	}
	for name, change := range map[string]func(*Config){
		"readable root":          func(c *Config) { c.ReadablePaths = []string{"/"} },
		"readable parent":        func(c *Config) { c.ReadablePaths = []string{"/var/lib"} },
		"readable data dir":      func(c *Config) { c.ReadablePaths = []string{"/var/lib/sandbox"} },
		"readable child":         func(c *Config) { c.ReadablePaths = []string{"/var/lib/sandbox/sandboxes"} },
		"readable not clean":     func(c *Config) { c.ReadablePaths = []string{"/opt/../var/lib"} },
		"runtime in data dir":    func(c *Config) { c.CodeRuntimeDir = "/var/lib/sandbox/code-runtime" },
		"runtime is a parent":    func(c *Config) { c.CodeRuntimeDir = "/var" },
		"runtime not absolute":   func(c *Config) { c.CodeRuntimeDir = "code-runtime" },
		"data dir in system":     func(c *Config) { c.DataDir = "/usr/share/sandbox" },
		"data dir with a space":  func(c *Config) { c.DataDir = "/var/lib/sand box" },
		"data dir with a dollar": func(c *Config) { c.DataDir = "/var/lib/$x" },
	} {
		config := base
		change(&config)
		if err := config.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSharedDirectoryIsReadableWhenItExists(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "shared")
	missing := filepath.Join(t.TempDir(), "missing")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(config *Config) {
		config.SharedDir = shared
		config.ReadablePaths = []string{missing}
	})
	h.create(t, firstID, nil)
	spec := h.specs[0]
	if !slices.Contains(spec.ReadablePaths, shared) {
		t.Error("the shared directory is not readable")
	}
	if slices.Contains(spec.WritablePaths, shared) {
		t.Error("the shared directory is writable")
	}
	if slices.Contains(spec.ReadablePaths, missing) {
		t.Error("a path that does not exist got a grant")
	}
}

func TestCPULimitAboveOneCoreReportsCores(t *testing.T) {
	h := newHarness(t, func(config *Config) { config.DefaultCPUPercent = 250 })
	h.create(t, firstID, nil)
	spec := h.specs[0]
	if spec.MaxCPUPercent != 0 || spec.ReportedCPUs != 3 {
		t.Errorf("percent %d, reported %d", spec.MaxCPUPercent, spec.ReportedCPUs)
	}
}

func TestCreateRefusals(t *testing.T) {
	h := newHarness(t, func(config *Config) { config.CapacityTotal = 1 })
	_, err := h.CreateSandbox(t.Context(), firstID, &runnerruntime.CreateOptions{CodeOpts: &runnerruntime.CodeOptions{}})
	if !errors.Is(err, runnerruntime.ErrCodeSandboxesUnsupported) {
		t.Errorf("code sandbox: %v", err)
	}
	for _, id := range []string{"short", "../../../../etc/passwd", "aaaaaaaaaaaa/bbbb", strings.Repeat("a", 41)} {
		if _, err := h.CreateSandbox(t.Context(), id, nil); err == nil {
			t.Errorf("ID %q was accepted", id)
		}
	}
	if h.starts() != 0 {
		t.Fatalf("a refused create started %d processes", h.starts())
	}

	h.create(t, firstID, nil)
	if _, err := h.CreateSandbox(t.Context(), firstID, nil); err == nil {
		t.Error("a second create of one ID was accepted")
	}
	if _, err := h.CreateSandbox(t.Context(), secondID, nil); !errors.Is(err, runnerruntime.ErrCapacityExhausted) {
		t.Errorf("create above capacity: %v", err)
	}
	capacity, _ := h.Capacity(t.Context())
	if capacity.Used != 1 || capacity.Total != 1 {
		t.Errorf("capacity = %+v", capacity)
	}
}

func TestFailedCreateLeavesNothing(t *testing.T) {
	for name, fail := range map[string]func(*harness){
		"start": func(h *harness) { h.errStart = errors.New("no sandbox") },
		"wait":  func(h *harness) { h.errWait = errors.New("no daemon") },
		"seed": func(h *harness) {
			h.seedHome = func(context.Context, string, string) error { return errors.New("no template") }
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			fail(h)
			if _, err := h.CreateSandbox(t.Context(), firstID, nil); err == nil {
				t.Fatal("create succeeded")
			}
			if _, err := os.Stat(sandboxDirectory(h.config.DataDir, firstID)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the sandbox directory stays: %v", err)
			}
			if _, err := h.GetSandboxInfo(t.Context(), firstID); !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
				t.Errorf("the sandbox stays registered: %v", err)
			}
			if h.starts() == 1 {
				select {
				case <-h.lastProcess().done:
				default:
					t.Error("the process of the failed create still runs")
				}
			}
		})
	}
}

func TestStopKeepsFilesAndWakeRestarts(t *testing.T) {
	h := newHarness(t, nil)
	h.create(t, firstID, nil)
	first := h.lastProcess()

	if err := h.StopSandbox(t.Context(), firstID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first.done:
	default:
		t.Fatal("stop did not kill the process")
	}
	if _, err := h.DaemonURL(t.Context(), firstID); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
		t.Fatalf("DaemonURL after stop: %v", err)
	}
	if _, err := os.Stat(filepath.Join(homePath(sandboxDirectory(h.config.DataDir, firstID)), "seeded")); err != nil {
		t.Fatalf("stop removed files: %v", err)
	}
	if err := h.StopSandbox(t.Context(), firstID); err != nil {
		t.Fatalf("second stop: %v", err)
	}

	wake, err := h.EnsureSandboxRunning(t.Context(), firstID)
	if err != nil || wake.Recovered {
		t.Fatalf("wake = %+v, %v", wake, err)
	}
	if h.starts() != 2 {
		t.Fatalf("starts = %d, want 2", h.starts())
	}
	if _, err := h.DaemonURL(t.Context(), firstID); err != nil {
		t.Fatalf("DaemonURL after wake: %v", err)
	}
	// A wake of a running sandbox does nothing.
	if _, err := h.EnsureSandboxRunning(t.Context(), firstID); err != nil || h.starts() != 2 {
		t.Fatalf("wake of a running sandbox: %v, starts %d", err, h.starts())
	}
}

func TestCrashIsReportedOnce(t *testing.T) {
	h := newHarness(t, nil)
	h.create(t, firstID, nil)
	h.lastProcess().crash()
	h.waitNotRunning(t, firstID)

	wake, err := h.EnsureSandboxRunning(t.Context(), firstID)
	if err != nil || !wake.Recovered {
		t.Fatalf("first wake = %+v, %v, want a recovery", wake, err)
	}
	if err := h.StopSandbox(t.Context(), firstID); err != nil {
		t.Fatal(err)
	}
	wake, err = h.EnsureSandboxRunning(t.Context(), firstID)
	if err != nil || wake.Recovered {
		t.Fatalf("wake after a stop = %+v, %v, want no recovery", wake, err)
	}
}

func TestFailedRecoveryIsReportedAgain(t *testing.T) {
	h := newHarness(t, nil)
	h.create(t, firstID, nil)
	h.lastProcess().crash()
	h.waitNotRunning(t, firstID)

	h.mutex.Lock()
	h.errWait = errors.New("no daemon")
	h.mutex.Unlock()
	if wake, err := h.EnsureSandboxRunning(t.Context(), firstID); err == nil || !wake.Recovered {
		t.Fatalf("failed recovery = %+v, %v", wake, err)
	}
	h.mutex.Lock()
	h.errWait = nil
	h.mutex.Unlock()
	if wake, err := h.EnsureSandboxRunning(t.Context(), firstID); err != nil || !wake.Recovered {
		t.Fatalf("next wake = %+v, %v, want a recovery", wake, err)
	}
}

func TestDeleteRemovesEverything(t *testing.T) {
	h := newHarness(t, nil)
	h.create(t, firstID, nil)
	process := h.lastProcess()
	if err := h.DeleteSandbox(t.Context(), firstID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-process.done:
	default:
		t.Fatal("delete did not kill the process")
	}
	if _, err := os.Stat(sandboxDirectory(h.config.DataDir, firstID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the sandbox directory stays: %v", err)
	}
	for name, call := range map[string]func() error{
		"delete": func() error { return h.DeleteSandbox(t.Context(), firstID) },
		"stop":   func() error { return h.StopSandbox(t.Context(), firstID) },
		"wake":   func() error { _, err := h.EnsureSandboxRunning(t.Context(), firstID); return err },
		"url":    func() error { _, err := h.DaemonURL(t.Context(), firstID); return err },
	} {
		if err := call(); !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
			t.Errorf("%s after delete: %v", name, err)
		}
	}
}

func TestRestartAdoptsSandboxesAsStopped(t *testing.T) {
	h := newHarness(t, nil)
	h.create(t, firstID, &runnerruntime.CreateOptions{Egress: runnerruntime.EgressNone})
	unfinished := sandboxDirectory(h.config.DataDir, secondID)
	if err := makeSandboxDirectories(unfinished); err != nil {
		t.Fatal(err)
	}
	h.Shutdown(t.Context())

	restarted := newHarness(t, func(config *Config) { *config = h.config })
	if _, err := os.Stat(unfinished); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the unfinished sandbox directory stays: %v", err)
	}
	if ids := restarted.SandboxIDs(); !slices.Equal(ids, []string{firstID}) {
		t.Fatalf("adopted %v", ids)
	}
	if _, err := restarted.DaemonURL(t.Context(), firstID); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
		t.Fatalf("an adopted sandbox is not stopped: %v", err)
	}
	wake, err := restarted.EnsureSandboxRunning(t.Context(), firstID)
	if err != nil || wake.Recovered {
		t.Fatalf("wake = %+v, %v", wake, err)
	}
	if spec := restarted.specs[0]; spec.NetAllow != nil {
		t.Errorf("the adopted sandbox lost its egress setting: allow %v", spec.NetAllow)
	}
}

func TestPrepareFailureKeepsRuntimeNotReady(t *testing.T) {
	h := newHarness(t, nil)
	h.available = func() error { return sandlockpolicy.ErrUnavailable }
	h.Prepare(t.Context())
	if err := h.Ready(t.Context()); !errors.Is(err, sandlockpolicy.ErrUnavailable) {
		t.Fatalf("Ready = %v", err)
	}
	if _, err := h.CreateSandbox(t.Context(), firstID, nil); !errors.Is(err, sandlockpolicy.ErrUnavailable) {
		t.Fatalf("create = %v", err)
	}
}

// listenOnDaemonSocket serves the daemon socket of the sandbox from the test.
func listenOnDaemonSocket(t *testing.T, h *harness, id string) {
	t.Helper()
	listener, err := net.Listen("unix", socketPath(sandboxDirectory(h.config.DataDir, id)))
	if err != nil {
		t.Skipf("Unix sockets are not available: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				// Reads the token and waits for the client to close.
				_, _ = io.Copy(io.Discard, connection)
				_ = connection.Close()
			}()
		}
	}()
}

// shortDataDir makes a data dir with a short path: the path of a daemon
// socket below it must fit in a Unix socket address.
func shortDataDir(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("", "sl-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = removeTree(directory) })
	return directory
}

func TestDialDaemonChecksTheListener(t *testing.T) {
	h := newHarness(t, func(config *Config) { config.DataDir = shortDataDir(t) })
	h.create(t, firstID, nil)
	listenOnDaemonSocket(t, h, firstID)
	address := firstID + ".sandbox:80"

	h.peerProcessID = func(net.Conn) (int, error) { return 4242, nil }
	connection, err := h.dialDaemon(t.Context(), "tcp", address)
	if err != nil {
		t.Fatalf("dial with the daemon as listener: %v", err)
	}
	_ = connection.Close()

	// Another process listens: the socket was replaced or links elsewhere.
	h.peerProcessID = func(net.Conn) (int, error) { return 9999, nil }
	if _, err := h.dialDaemon(t.Context(), "tcp", address); !errors.Is(err, errForeignListener) {
		t.Fatalf("dial with a foreign listener: %v", err)
	}
	h.peerProcessID = func(net.Conn) (int, error) { return 0, errors.New("no credentials") }
	if _, err := h.dialDaemon(t.Context(), "tcp", address); !errors.Is(err, errForeignListener) {
		t.Fatalf("dial with unknown listener: %v", err)
	}

	if err := h.StopSandbox(t.Context(), firstID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.dialDaemon(t.Context(), "tcp", address); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
		t.Fatalf("dial of a stopped sandbox: %v", err)
	}
}

func TestDialDaemonRejectsOtherAddresses(t *testing.T) {
	h := newHarness(t, nil)
	for _, address := range []string{"example.com:80", "..%2f..%2fetc.sandbox:80", "short.sandbox:80", firstID + ".sandbox"} {
		if connection, err := h.dialDaemon(t.Context(), "tcp", address); err == nil {
			_ = connection.Close()
			t.Errorf("dial %q succeeded", address)
		}
	}
}

func TestConfigRejectsLongDataDir(t *testing.T) {
	skipUnlessLinux(t)
	config := Config{
		DataDir:     "/" + strings.Repeat("d", 80),
		TemplateDir: "/opt/sandbox/template",
		DaemonPath:  "/usr/local/bin/sandbox-daemon",
	}
	if err := config.validate(); err == nil {
		t.Fatal("a data dir that makes the socket path too long was accepted")
	}
}

func TestReplaceInScripts(t *testing.T) {
	directory := t.TempDir()
	script := filepath.Join(directory, "pip")
	binary := filepath.Join(directory, "python3")
	if err := os.WriteFile(script, []byte("#!/opt/template/venv/bin/python3\nprint('/opt/template')\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("\x7fELF\x00/opt/template"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := replaceInScripts(directory, "/opt/template", "/data/home"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(script); string(got) != "#!/data/home/venv/bin/python3\nprint('/data/home')\n" {
		t.Errorf("script = %q", got)
	}
	if got, _ := os.ReadFile(binary); !strings.Contains(string(got), "/opt/template") {
		t.Error("a binary file was changed")
	}
	if err := replaceInScripts(filepath.Join(directory, "missing"), "a", "b"); err != nil {
		t.Errorf("missing directory: %v", err)
	}
}

func TestSandboxesWithALikeIDHaveDifferentNames(t *testing.T) {
	h := newHarness(t, nil)
	h.create(t, "aaaaaaaaaaaa-first", nil)
	h.create(t, "aaaaaaaaaaaa-second", nil)
	if h.specs[0].Name == h.specs[1].Name {
		t.Errorf("two sandboxes have the name %q", h.specs[0].Name)
	}
}
