package sandlock

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	runnerruntime "github.com/mixaill76/n8n-sandlock-service/internal/runner/runtime"
	sandlockpolicy "github.com/mixaill76/n8n-sandlock-service/internal/sandlock"
)

// newCodeHarness is a harness whose image has the code daemon and the n8n-js
// runtime.
func newCodeHarness(t *testing.T, change func(*Config)) *harness {
	t.Helper()
	codeDaemonPath := filepath.Join(t.TempDir(), "code-daemon")
	if err := os.WriteFile(codeDaemonPath, []byte("daemon"), 0o700); err != nil {
		t.Fatal(err)
	}
	runtimeDir := filepath.Join(t.TempDir(), "code-runtime")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	registry := `{"n8n-js": {"command": ["/usr/local/bin/node", "runtime.cjs"]}}`
	if err := os.WriteFile(filepath.Join(runtimeDir, codeRuntimesFileName), []byte(registry), 0o600); err != nil {
		t.Fatal(err)
	}
	return newHarness(t, func(config *Config) {
		config.CodeDaemonPath = codeDaemonPath
		config.CodeRuntimeDir = runtimeDir
		config.CodeMemoryOverheadMB = 100
		config.CodeCPUPercent = 80
		if change != nil {
			change(config)
		}
	})
}

func codeOptions(runtime string, concurrency int) *runnerruntime.CreateOptions {
	return &runnerruntime.CreateOptions{
		Egress:   runnerruntime.EgressNone,
		CodeOpts: &runnerruntime.CodeOptions{Runtime: runtime, MemoryMB: 512, MaxConcurrency: concurrency},
	}
}

func TestCodeSandboxCreateStartsNoProcess(t *testing.T) {
	h := newCodeHarness(t, nil)
	h.create(t, firstID, codeOptions("n8n-js", 2))
	if h.starts() != 0 {
		t.Fatalf("the create started %d processes", h.starts())
	}
	directory := sandboxDirectory(h.config.DataDir, firstID)
	for _, path := range []string{workPath(directory), runPath(directory), tmpPath(directory)} {
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			t.Errorf("%s is not a directory: %v", path, err)
		}
	}
	if _, err := os.Stat(homePath(directory)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a code sandbox has a home: %v", err)
	}
	stored, err := readMeta(directory)
	if err != nil {
		t.Fatal(err)
	}
	want := codeMeta{Runtime: "n8n-js", MemoryMB: 512, MaxConcurrency: 2}
	if stored.Code == nil || *stored.Code != want || !stored.BlockEgress {
		t.Errorf("metadata = %+v, code %+v", stored, stored.Code)
	}
	if _, err := h.DaemonURL(t.Context(), firstID); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
		t.Errorf("a new code sandbox runs: %v", err)
	}
}

func TestCodeSandboxFirstWakeStartsConfinedCodeDaemon(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	h := newCodeHarness(t, func(config *Config) { config.SharedDir = shared })
	h.codeDaemonSettings = func() map[string]string { return map[string]string{"CODE_DAEMON_MAX_TASK_TIMEOUT": "2m"} }
	h.create(t, firstID, codeOptions("n8n-js", 100))

	wake, err := h.EnsureSandboxRunning(t.Context(), firstID)
	if err != nil || wake.Recovered {
		t.Fatalf("wake = %+v, %v", wake, err)
	}
	if h.starts() != 1 || !slices.Equal(h.arguments[0], []string{h.config.CodeDaemonPath}) {
		t.Fatalf("%d starts, arguments %v", h.starts(), h.arguments)
	}

	directory := sandboxDirectory(h.config.DataDir, firstID)
	work := workPath(directory)
	spec := h.specs[0]
	if spec.WorkingDirectory != work || spec.MaxMemory != "612M" || spec.MaxProcesses != 64 {
		t.Errorf("spec = %+v", spec)
	}
	if spec.MaxCPUPercent != 80 || spec.ReportedCPUs != 1 {
		t.Errorf("CPU limits: percent %d, reported %d", spec.MaxCPUPercent, spec.ReportedCPUs)
	}
	if spec.NetAllow != nil || spec.NetAllowBind != nil {
		t.Errorf("a code sandbox has a network: allow %v, bind %v", spec.NetAllow, spec.NetAllowBind)
	}
	wantWritable := append([]string{work, runPath(directory), tmpPath(directory)}, sandlockpolicy.DeviceNodes()...)
	if !slices.Equal(spec.WritablePaths, wantWritable) {
		t.Errorf("writable paths = %v", spec.WritablePaths)
	}
	if !slices.Contains(spec.ReadablePaths, h.config.CodeRuntimeDir) {
		t.Error("the runtime is not readable")
	}
	for _, path := range []string{shared, h.config.TemplateDir} {
		if slices.Contains(spec.ReadablePaths, path) {
			t.Errorf("a code sandbox can read %s", path)
		}
	}
	for _, path := range append(slices.Clone(spec.WritablePaths), spec.ReadablePaths...) {
		// A grant on the data dir or on the sandboxes root opens every sandbox.
		if sandlockpolicy.PathWithin(sandboxesRoot(h.config.DataDir), path) {
			t.Errorf("grant %s contains the directories of all sandboxes", path)
		}
	}

	want := map[string]string{
		"HOME":                         work,
		"TMPDIR":                       tmpPath(directory),
		"CODE_DAEMON_LISTEN_ADDR":      "unix:" + socketPath(directory),
		"CODE_DAEMON_WORK_DIR":         work,
		"CODE_DAEMON_RUNTIMES_FILE":    filepath.Join(h.config.CodeRuntimeDir, codeRuntimesFileName),
		"CODE_DAEMON_RUNTIME":          "n8n-js",
		"CODE_DAEMON_MAX_CONCURRENCY":  "32",
		"CODE_DAEMON_MAX_TASK_TIMEOUT": "2m",
	}
	for name, value := range want {
		if spec.Environment[name] != value {
			t.Errorf("environment %s = %q, want %q", name, spec.Environment[name], value)
		}
	}
	if spec.Environment["CODE_DAEMON_TOKEN"] == "" {
		t.Error("the code daemon has no token")
	}
	for _, name := range []string{"SANDBOX_DAEMON_TOKEN", "SANDBOX_DAEMON_HOME", "SANDBOX_EXEC_RETAIN"} {
		if _, set := spec.Environment[name]; set {
			t.Errorf("the code daemon got %s", name)
		}
	}
}

func TestCodeSandboxRefusals(t *testing.T) {
	h := newCodeHarness(t, nil)
	if _, err := h.CreateSandbox(t.Context(), firstID, codeOptions("n8n-python", 1)); !errors.Is(err, runnerruntime.ErrCodeSandboxesUnsupported) {
		t.Errorf("a runtime that the image does not have: %v", err)
	}

	withoutRegistry := newCodeHarness(t, func(config *Config) { config.CodeRuntimeDir = filepath.Join(t.TempDir(), "missing") })
	if _, err := withoutRegistry.CreateSandbox(t.Context(), firstID, codeOptions("n8n-js", 1)); !errors.Is(err, runnerruntime.ErrCodeSandboxesUnsupported) {
		t.Errorf("no runtime registry: %v", err)
	}

	withoutDaemon := newCodeHarness(t, func(config *Config) { config.CodeDaemonPath = filepath.Join(t.TempDir(), "missing") })
	if _, err := withoutDaemon.CreateSandbox(t.Context(), firstID, codeOptions("n8n-js", 1)); !errors.Is(err, runnerruntime.ErrCodeSandboxesUnsupported) {
		t.Errorf("no code daemon: %v", err)
	}

	for _, refused := range []*harness{h, withoutRegistry, withoutDaemon} {
		if ids := refused.SandboxIDs(); len(ids) != 0 {
			t.Errorf("a refused create left %v", ids)
		}
		if _, err := os.Stat(sandboxDirectory(refused.config.DataDir, firstID)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a refused create left a directory: %v", err)
		}
	}
}

func TestCodeSandboxStaysACodeSandboxAfterRestart(t *testing.T) {
	h := newCodeHarness(t, nil)
	h.create(t, firstID, codeOptions("n8n-js", 2))
	h.Shutdown(t.Context())

	restarted := newHarness(t, func(config *Config) { *config = h.config })
	if _, err := restarted.EnsureSandboxRunning(t.Context(), firstID); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(restarted.arguments[0], []string{h.config.CodeDaemonPath}) {
		t.Errorf("arguments = %v", restarted.arguments[0])
	}
	if restarted.specs[0].Environment["CODE_DAEMON_RUNTIME"] != "n8n-js" {
		t.Errorf("environment = %v", restarted.specs[0].Environment)
	}
}

func TestCodeSandboxDeleteRemovesEverything(t *testing.T) {
	h := newCodeHarness(t, nil)
	h.create(t, firstID, codeOptions("n8n-js", 1))
	if _, err := h.EnsureSandboxRunning(t.Context(), firstID); err != nil {
		t.Fatal(err)
	}
	if err := h.DeleteSandbox(t.Context(), firstID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sandboxDirectory(h.config.DataDir, firstID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the directory stays: %v", err)
	}
	select {
	case <-h.lastProcess().done:
	default:
		t.Error("the code daemon was not killed")
	}
}

func TestCodeSandboxWithMetadataThatIsNotValidIsNotAdopted(t *testing.T) {
	h := newCodeHarness(t, nil)
	h.create(t, firstID, codeOptions("n8n-js", 2))
	h.create(t, secondID, codeOptions("n8n-js", 2))
	h.Shutdown(t.Context())

	// A memory value that would give the sandbox no limit.
	directory := sandboxDirectory(h.config.DataDir, secondID)
	changed := meta{BlockEgress: true, Code: &codeMeta{Runtime: "n8n-js", MemoryMB: -1, MaxConcurrency: 2}}
	if err := writeMeta(directory, changed); err != nil {
		t.Fatal(err)
	}

	restarted := newHarness(t, func(config *Config) { *config = h.config })
	if ids := restarted.SandboxIDs(); !slices.Equal(ids, []string{firstID}) {
		t.Fatalf("adopted %v", ids)
	}
	if _, err := os.Stat(directory); err != nil {
		t.Errorf("the files of the sandbox that was not adopted are gone: %v", err)
	}
}

func TestCodeSandboxCreateBoundsItsValues(t *testing.T) {
	h := newCodeHarness(t, nil)
	h.create(t, firstID, codeOptions("n8n-js", 1_000_000))
	stored, err := readMeta(sandboxDirectory(h.config.DataDir, firstID))
	if err != nil {
		t.Fatal(err)
	}
	if stored.Code.MaxConcurrency != maxCodeDaemonConcurrency {
		t.Errorf("stored concurrency = %d", stored.Code.MaxConcurrency)
	}
	for _, memory := range []int64{0, -5, 63, maxCodeMemoryMB + 1} {
		options := codeOptions("n8n-js", 1)
		options.CodeOpts.MemoryMB = memory
		if _, err := h.CreateSandbox(t.Context(), secondID, options); !errors.Is(err, runnerruntime.ErrInvalidCreateRequest) {
			t.Errorf("memory %d: %v", memory, err)
		}
	}
}

func TestNoSandboxStartsAfterShutdown(t *testing.T) {
	h := newCodeHarness(t, nil)
	h.create(t, firstID, codeOptions("n8n-js", 1))
	h.Shutdown(t.Context())
	if _, err := h.EnsureSandboxRunning(t.Context(), firstID); !errors.Is(err, errShuttingDown) {
		t.Fatalf("wake after shutdown: %v", err)
	}
	select {
	case <-h.lastProcess().done:
	default:
		t.Error("the process that started at shutdown was not killed")
	}
	if _, err := h.DaemonURL(t.Context(), firstID); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
		t.Errorf("the sandbox runs after shutdown: %v", err)
	}
}

func TestGrantsStayOutOfTheDatabaseDirectory(t *testing.T) {
	skipUnlessLinux(t)
	config := Config{
		DataDir: "/var/lib/sandboxes", TemplateDir: "/opt/sandbox/template", DaemonPath: "/usr/local/bin/sandbox-daemon",
		CodeDaemonPath: "/usr/local/bin/code-daemon", CodeRuntimeDir: "/srv/service/code-runtime",
		ReadablePaths: []string{"/srv/extra"},
	}
	if err := config.validate(); err != nil {
		t.Fatal(err)
	}
	for _, database := range []string{"/srv/service", "/srv/service/code-runtime/db", "/srv/extra/db", "/srv", "/usr/share/db"} {
		if err := config.CheckGrantsStayOutOf(database); err == nil {
			t.Errorf("database directory %s was accepted", database)
		}
	}
	if err := config.CheckGrantsStayOutOf("/var/lib/sandbox-api"); err != nil {
		t.Errorf("a directory outside the grants: %v", err)
	}
}
