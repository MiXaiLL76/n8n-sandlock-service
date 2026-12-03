// Package config loads the runner configuration from SANDBOX_RUNNER_*
// environment variables.
package config

import (
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/mixaill76/n8n-sandlock-service/internal/codetask"
	"github.com/mixaill76/n8n-sandlock-service/internal/daemon"
	"github.com/mixaill76/n8n-sandlock-service/internal/envvar"
	"github.com/mixaill76/n8n-sandlock-service/internal/logging"
)

const (
	defaultRunnerCapacityTotal int32 = 1000

	defaultMaxFileBytes = 10 * 1024 * 1024 // 10 MB
	defaultDataDir      = "/var/sandboxes"
	defaultLogLevel     = slog.LevelInfo

	defaultMaxInflightPerSandbox = 256
	defaultMaxExecTimeout        = 15 * time.Minute

	defaultCodeCPUPercent  = 100
	defaultCodeMaxMemoryMB = 1024
)

// Config holds shared runner configuration parsed from environment variables.
type Config struct {
	// MaxFileBytes is the maximum size of a single file that may be written
	// into a sandbox. Parsed from SANDBOX_RUNNER_MAX_FILE_BYTES (default 10 MB).
	MaxFileBytes int64

	// MaxTaskInputBytes is the maximum total size of a code sandbox task's
	// input files. The request body may be codetask.BodyOverheadBytes larger.
	// Parsed from SANDBOX_RUNNER_MAX_TASK_INPUT_BYTES (default 64 MiB, at most 1 GiB).
	MaxTaskInputBytes int64

	// DataDir is the directory under which per-sandbox data is stored.
	// Parsed from SANDBOX_RUNNER_DATA_DIR (default /var/sandboxes).
	DataDir string

	// CapacityTotal is the largest number of sandboxes, running and stopped
	// (0 means no limit). Parsed from SANDBOX_RUNNER_CAPACITY_TOTAL (default 1000).
	CapacityTotal int32

	// LogLevel controls the minimum log severity.
	// Parsed from SANDBOX_RUNNER_LOG_LEVEL (default info).
	LogLevel slog.Level

	// MetricsEnabled controls whether the Prometheus /metrics endpoint is served.
	// Parsed from SANDBOX_RUNNER_METRICS_ENABLED (default false). When true,
	// /metrics is exposed on the public HTTP listener and bypasses X-Api-Key
	// authentication; operators are expected to firewall the port.
	MetricsEnabled bool

	// MaxInflightPerSandbox caps one sandbox's requests in progress (0 = no
	// cap). Parsed from SANDBOX_RUNNER_MAX_INFLIGHT_PER_SANDBOX.
	MaxInflightPerSandbox int

	// MaxExecTimeout is the largest timeout_ms an exec request may ask for
	// (0 = no limit). Parsed from SANDBOX_RUNNER_MAX_EXEC_TIMEOUT.
	MaxExecTimeout time.Duration

	// CodeSandboxesEnabled lets the runner create code sandboxes. Parsed from
	// SANDBOX_RUNNER_CODE_SANDBOXES_ENABLED (default false). When false, the
	// other Code* fields are not read.
	CodeSandboxesEnabled bool

	// CodeCPUPercent is the CPU limit of a code sandbox as a percentage of one
	// core. Parsed from SANDBOX_RUNNER_CODE_CPU_PERCENT (default 100).
	CodeCPUPercent int

	// CodeMaxMemoryMB is the largest memory limit a code sandbox can ask for,
	// in megabytes. Parsed from SANDBOX_RUNNER_CODE_MAX_MEMORY_MB (default 1024).
	CodeMaxMemoryMB int64
}

// loadCode reads the code sandbox settings. It reads the limits only when
// code sandboxes are enabled.
func loadCode(cfg *Config) error {
	if err := envvar.Bool("SANDBOX_RUNNER_CODE_SANDBOXES_ENABLED", &cfg.CodeSandboxesEnabled); err != nil {
		return err
	}
	if !cfg.CodeSandboxesEnabled {
		return nil
	}
	cfg.CodeCPUPercent = defaultCodeCPUPercent
	cfg.CodeMaxMemoryMB = defaultCodeMaxMemoryMB
	if err := envvar.PositiveInt("SANDBOX_RUNNER_CODE_CPU_PERCENT", &cfg.CodeCPUPercent); err != nil {
		return err
	}
	return envvar.IntBetween("SANDBOX_RUNNER_CODE_MAX_MEMORY_MB", &cfg.CodeMaxMemoryMB, codetask.MinSandboxMemoryMB, math.MaxInt32)
}

// Load reads configuration from environment variables and returns a Config.
// It returns an error if a variable is malformed.
func Load() (*Config, error) {
	cfg := &Config{
		MaxFileBytes:          defaultMaxFileBytes,
		MaxTaskInputBytes:     codetask.DefaultMaxInputBytes,
		DataDir:               defaultDataDir,
		CapacityTotal:         defaultRunnerCapacityTotal,
		LogLevel:              defaultLogLevel,
		MaxInflightPerSandbox: defaultMaxInflightPerSandbox,
		MaxExecTimeout:        defaultMaxExecTimeout,
	}

	// SANDBOX_RUNNER_LOG_LEVEL (optional)
	if v := envvar.Get("SANDBOX_RUNNER_LOG_LEVEL"); v != "" {
		lvl, err := logging.ParseLevel(v)
		if err != nil {
			return nil, fmt.Errorf("SANDBOX_RUNNER_LOG_LEVEL: %w", err)
		}
		cfg.LogLevel = lvl
	}

	if err := envvar.PositiveInt("SANDBOX_RUNNER_MAX_FILE_BYTES", &cfg.MaxFileBytes); err != nil {
		return nil, err
	}

	if err := envvar.IntBetween("SANDBOX_RUNNER_MAX_TASK_INPUT_BYTES", &cfg.MaxTaskInputBytes, 1, codetask.MaxInputBytesCeiling); err != nil {
		return nil, err
	}

	envvar.String("SANDBOX_RUNNER_DATA_DIR", &cfg.DataDir)

	if err := loadCode(cfg); err != nil {
		return nil, err
	}

	if err := envvar.Bool("SANDBOX_RUNNER_METRICS_ENABLED", &cfg.MetricsEnabled); err != nil {
		return nil, err
	}

	if err := envvar.IntBetween("SANDBOX_RUNNER_MAX_INFLIGHT_PER_SANDBOX", &cfg.MaxInflightPerSandbox, 0, math.MaxInt32); err != nil {
		return nil, err
	}

	// A request that leaves timeout_ms out runs for the daemon's default, so a
	// cap below that default would not hold for it.
	if v := envvar.Get("SANDBOX_RUNNER_MAX_EXEC_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		// A value that rounds down to zero, such as 0.5ns, is not a request for no limit.
		roundedToZero := d == 0 && strings.ContainsAny(v, "123456789")
		if err != nil || d < 0 || roundedToZero || (d > 0 && d < daemon.DefaultExecTimeout) {
			return nil, fmt.Errorf("SANDBOX_RUNNER_MAX_EXEC_TIMEOUT must be 0 or a duration of at least %s (the default exec timeout), got %q", daemon.DefaultExecTimeout, v)
		}
		cfg.MaxExecTimeout = d
	}

	if err := envvar.NonNegativeInt("SANDBOX_RUNNER_CAPACITY_TOTAL", &cfg.CapacityTotal); err != nil {
		return nil, err
	}
	return cfg, nil
}
