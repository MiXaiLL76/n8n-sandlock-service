// This file loads the configuration of the sandlock runtime from environment
// variables (defaults and semantics: docs/configuration.md).

package sandlock

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/mixaill76/n8n-sandlock-service/internal/envvar"
	sandlockpolicy "github.com/mixaill76/n8n-sandlock-service/internal/sandlock"
)

const (
	// sandlock counts the memory a process reserves, not the memory it uses.
	// Node reserves much more than it uses and does not start with 512 MB.
	defaultMemoryMB    = 2048
	defaultCPUPercent  = 100
	defaultPidsMax     = 256
	defaultTemplateDir = "/opt/sandbox/template"
	defaultDaemonPath  = "/usr/local/bin/sandbox-daemon"
	defaultSharedDir   = "/shared"

	defaultCodeDaemonPath = "/usr/local/bin/code-daemon"
	defaultCodeRuntimeDir = "/opt/sandbox/code-runtime"
	// sandlock counts the memory a process reserves. The code daemon and Node
	// reserve about 700 MB before a task runs, and the creator of a code
	// sandbox does not count that.
	defaultCodeMemoryOverheadMB = 1024

	// maxSocketPathBytes is the longest path a Unix socket address can hold on
	// Linux, without the terminating zero byte.
	maxSocketPathBytes = 107
)

// Config holds the configuration of the sandlock runtime.
type Config struct {
	// DataDir holds one directory per sandbox, below "sandboxes".
	DataDir string
	// ServicePorts are the TCP ports the service listens on. No sandbox can
	// connect to them on an address of the service.
	ServicePorts []uint16
	// CapacityTotal is the most sandboxes the runtime keeps. 0 means no limit.
	CapacityTotal int32

	// DefaultMemoryMB is the memory limit of a sandbox in megabytes.
	// Parsed from SANDBOX_RUNNER_DEFAULT_MEMORY_MB (default 2048).
	DefaultMemoryMB int64
	// DefaultCPUPercent is the CPU limit of a sandbox as a percentage of one
	// core. Parsed from SANDBOX_RUNNER_DEFAULT_CPU_PERCENT (default 100).
	DefaultCPUPercent int
	// DefaultPidsMax is the most processes of a sandbox at one time.
	// Parsed from SANDBOX_RUNNER_DEFAULT_PIDS_MAX (default 256).
	DefaultPidsMax int

	// TemplateDir is copied into the home of each new sandbox.
	// Parsed from SANDBOX_SANDLOCK_TEMPLATE_DIR (default /opt/sandbox/template).
	TemplateDir string
	// DaemonPath is the sandbox daemon binary. Sandboxes must be able to read
	// it. Parsed from SANDBOX_SANDLOCK_DAEMON_PATH.
	DaemonPath string
	// ReadablePaths are more read-only paths every sandbox gets.
	// Parsed from SANDBOX_SANDLOCK_READABLE_PATHS (comma-separated).
	ReadablePaths []string
	// SharedDir is a directory every sandbox can read, for files that all
	// sandboxes share. It is at the same path in the sandbox. Parsed from
	// SANDBOX_SANDLOCK_SHARED_DIR (default /shared; empty for none).
	SharedDir string
	// RewriteCommandHome maps /home/user in command text to the real home.
	// Parsed from SANDBOX_SANDLOCK_REWRITE_COMMAND_HOME (default true).
	RewriteCommandHome bool
	// RewriteOutputHome maps the real home in the output of commands to
	// /home/user. Parsed from SANDBOX_SANDLOCK_REWRITE_OUTPUT_HOME (default
	// true).
	RewriteOutputHome bool

	// CodeDaemonPath is the code daemon binary. Code sandboxes must be able
	// to read it. Parsed from SANDBOX_SANDLOCK_CODE_DAEMON_PATH.
	CodeDaemonPath string
	// CodeRuntimeDir holds the runtime registry (runtimes.json) and the
	// runtimes of code sandboxes. Every code sandbox can read it. Parsed from
	// SANDBOX_SANDLOCK_CODE_RUNTIME_DIR (default /opt/sandbox/code-runtime).
	CodeRuntimeDir string
	// CodeMemoryOverheadMB is added to the memory a code sandbox asks for.
	// Parsed from SANDBOX_SANDLOCK_CODE_MEMORY_OVERHEAD_MB (default 1024).
	CodeMemoryOverheadMB int64
	// CodeCPUPercent is the CPU limit of a code sandbox as a percentage of
	// one core. The caller sets it.
	CodeCPUPercent int

	// Network applies to sandboxes with public egress. Parsed from
	// SANDBOX_SANDLOCK_NET_DENY_PRIVATE, SANDBOX_SANDLOCK_NET_DENY_LOOPBACK
	// (both default true), SANDBOX_SANDLOCK_NET_DENY_EXEMPT,
	// SANDBOX_SANDLOCK_NET_DENY and SANDBOX_SANDLOCK_NET_ALLOW_BIND
	// (comma-separated).
	Network sandlockpolicy.NetworkPolicy
}

// LoadConfig reads the configuration. The caller gives the values the runtime
// shares with the rest of the runner.
func LoadConfig(dataDir string, capacityTotal int32) (Config, error) {
	cfg := Config{
		DataDir:              dataDir,
		CapacityTotal:        capacityTotal,
		DefaultMemoryMB:      defaultMemoryMB,
		DefaultCPUPercent:    defaultCPUPercent,
		DefaultPidsMax:       defaultPidsMax,
		SharedDir:            defaultSharedDir,
		TemplateDir:          defaultTemplateDir,
		DaemonPath:           defaultDaemonPath,
		RewriteCommandHome:   true,
		RewriteOutputHome:    true,
		CodeDaemonPath:       defaultCodeDaemonPath,
		CodeRuntimeDir:       defaultCodeRuntimeDir,
		CodeMemoryOverheadMB: defaultCodeMemoryOverheadMB,
		CodeCPUPercent:       defaultCPUPercent,
		Network:              sandlockpolicy.DefaultNetworkPolicy(),
	}
	if err := envvar.PositiveInt("SANDBOX_RUNNER_DEFAULT_MEMORY_MB", &cfg.DefaultMemoryMB); err != nil {
		return Config{}, err
	}
	if err := envvar.PositiveInt("SANDBOX_RUNNER_DEFAULT_CPU_PERCENT", &cfg.DefaultCPUPercent); err != nil {
		return Config{}, err
	}
	if err := envvar.PositiveInt("SANDBOX_RUNNER_DEFAULT_PIDS_MAX", &cfg.DefaultPidsMax); err != nil {
		return Config{}, err
	}
	envvar.String("SANDBOX_SANDLOCK_TEMPLATE_DIR", &cfg.TemplateDir)
	envvar.String("SANDBOX_SANDLOCK_DAEMON_PATH", &cfg.DaemonPath)
	cfg.ReadablePaths = splitList(envvar.Get("SANDBOX_SANDLOCK_READABLE_PATHS"))
	envvar.String("SANDBOX_SANDLOCK_SHARED_DIR", &cfg.SharedDir)
	envvar.String("SANDBOX_SANDLOCK_CODE_DAEMON_PATH", &cfg.CodeDaemonPath)
	envvar.String("SANDBOX_SANDLOCK_CODE_RUNTIME_DIR", &cfg.CodeRuntimeDir)
	if err := envvar.NonNegativeInt("SANDBOX_SANDLOCK_CODE_MEMORY_OVERHEAD_MB", &cfg.CodeMemoryOverheadMB); err != nil {
		return Config{}, err
	}
	if err := envvar.Bool("SANDBOX_SANDLOCK_REWRITE_COMMAND_HOME", &cfg.RewriteCommandHome); err != nil {
		return Config{}, err
	}
	if err := envvar.Bool("SANDBOX_SANDLOCK_REWRITE_OUTPUT_HOME", &cfg.RewriteOutputHome); err != nil {
		return Config{}, err
	}
	if err := envvar.Bool("SANDBOX_SANDLOCK_NET_DENY_PRIVATE", &cfg.Network.DenyPrivate); err != nil {
		return Config{}, err
	}
	if err := envvar.Bool("SANDBOX_SANDLOCK_NET_DENY_LOOPBACK", &cfg.Network.DenyLoopback); err != nil {
		return Config{}, err
	}
	cfg.Network.DenyExempt = splitList(envvar.Get("SANDBOX_SANDLOCK_NET_DENY_EXEMPT"))
	// Split at semicolons: a rule can have a port list with commas.
	cfg.Network.ExtraDeny = splitAt(envvar.Get("SANDBOX_SANDLOCK_NET_DENY"), ";")
	cfg.Network.AllowBind = splitList(envvar.Get("SANDBOX_SANDLOCK_NET_ALLOW_BIND"))
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) validate() error {
	for name, path := range map[string]string{
		"data dir":                          c.DataDir,
		"SANDBOX_SANDLOCK_TEMPLATE_DIR":     c.TemplateDir,
		"SANDBOX_SANDLOCK_DAEMON_PATH":      c.DaemonPath,
		"SANDBOX_SANDLOCK_CODE_DAEMON_PATH": c.CodeDaemonPath,
		"SANDBOX_SANDLOCK_CODE_RUNTIME_DIR": c.CodeRuntimeDir,
	} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return fmt.Errorf("%s must be an absolute path in its shortest form, got %q", name, path)
		}
	}
	// The home of a sandbox goes into command text without quotes.
	for _, r := range c.DataDir {
		if !isSafePathRune(r) {
			return fmt.Errorf("data dir %q must contain only letters, digits and the characters / . _ -", c.DataDir)
		}
	}
	// A grant that contains the data dir opens the database and every
	// sandbox to every sandbox.
	if err := c.CheckGrantsStayOutOf(c.DataDir); err != nil {
		return err
	}
	if c.CodeMemoryOverheadMB > maxCodeMemoryMB {
		return fmt.Errorf("SANDBOX_SANDLOCK_CODE_MEMORY_OVERHEAD_MB must be at most %d", maxCodeMemoryMB)
	}
	// The longest sandbox ID sets the longest socket path.
	longest := socketPath(sandboxDirectory(c.DataDir, strings.Repeat("x", maxSandboxIDBytes)))
	if len(longest) > maxSocketPathBytes {
		return fmt.Errorf("data dir %q is too long: a daemon socket path can have %d bytes, not %d", c.DataDir, maxSocketPathBytes, len(longest))
	}
	if err := c.Network.Validate(); err != nil {
		return fmt.Errorf("sandlock network policy: %w", err)
	}
	return nil
}

// CheckGrantsStayOutOf checks that no read grant of a sandbox contains
// directory or is in it. Call it for each directory that holds data or
// settings of the service: a grant there opens the database or every sandbox
// to every sandbox, or shows the settings.
func (c Config) CheckGrantsStayOutOf(directory string) error {
	// The comparison below is of path text, so it needs the full path.
	if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory {
		return fmt.Errorf("service directory %q must be an absolute path in its shortest form", directory)
	}
	granted := append(sandlockpolicy.SystemReadablePaths(), c.readablePaths()...)
	for _, path := range append(granted, c.CodeRuntimeDir) {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
			return fmt.Errorf("readable path %q must be an absolute path in its shortest form, and not /", path)
		}
		if sandlockpolicy.PathWithin(directory, path) || sandlockpolicy.PathWithin(path, directory) {
			return fmt.Errorf("readable path %q and service directory %q must not contain each other", path, directory)
		}
	}
	return nil
}

// readablePaths returns the configured read-only paths: the shared
// directory, when there is one, and the other paths.
func (c Config) readablePaths() []string {
	if c.SharedDir == "" {
		return c.ReadablePaths
	}
	return append([]string{c.SharedDir}, c.ReadablePaths...)
}

func isSafePathRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	}
	return r == '/' || r == '.' || r == '_' || r == '-'
}

func splitList(value string) []string { return splitAt(value, ",") }

func splitAt(value, separator string) []string {
	var entries []string
	for entry := range strings.SplitSeq(value, separator) {
		if entry = strings.TrimSpace(entry); entry != "" {
			entries = append(entries, entry)
		}
	}
	return entries
}
