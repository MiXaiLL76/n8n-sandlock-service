package config

import (
	"log/slog"
	"testing"
	"time"
)

func TestLoadParsesDefaults(t *testing.T) {

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}

	if cfg.MaxFileBytes != 10*1024*1024 {
		t.Errorf("expected MaxFileBytes 10MB, got %d", cfg.MaxFileBytes)
	}
	if cfg.DataDir != "/var/sandboxes" {
		t.Errorf("expected DataDir /var/sandboxes, got %s", cfg.DataDir)
	}
	if cfg.CapacityTotal != defaultRunnerCapacityTotal {
		t.Errorf("expected CapacityTotal %d, got %d", defaultRunnerCapacityTotal, cfg.CapacityTotal)
	}
	if cfg.LogLevel != slog.LevelInfo {
		t.Errorf("expected LogLevel info, got %v", cfg.LogLevel)
	}
}

func TestLoadParsesLogLevel(t *testing.T) {
	t.Setenv("SANDBOX_RUNNER_LOG_LEVEL", "debug")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.LogLevel != slog.LevelDebug {
		t.Errorf("expected LogLevel debug, got %v", cfg.LogLevel)
	}
}

func TestLoadRejectsInvalidLogLevel(t *testing.T) {
	t.Setenv("SANDBOX_RUNNER_LOG_LEVEL", "trace")

	if _, err := Load(); err == nil {
		t.Fatal("expected Load to reject invalid SANDBOX_RUNNER_LOG_LEVEL")
	}
}

func TestLoadRequestLimitDefaults(t *testing.T) {

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.MaxInflightPerSandbox != 256 {
		t.Errorf("MaxInflightPerSandbox = %d, want 256", cfg.MaxInflightPerSandbox)
	}
	if cfg.MaxExecTimeout != 15*time.Minute {
		t.Errorf("MaxExecTimeout = %s, want 15m", cfg.MaxExecTimeout)
	}
}

func TestLoadRequestLimitsParseAndAllowZero(t *testing.T) {
	t.Setenv("SANDBOX_RUNNER_MAX_INFLIGHT_PER_SANDBOX", "0")
	t.Setenv("SANDBOX_RUNNER_MAX_EXEC_TIMEOUT", "0")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.MaxInflightPerSandbox != 0 || cfg.MaxExecTimeout != 0 {
		t.Errorf("limits = %d/%s, want 0/0s", cfg.MaxInflightPerSandbox, cfg.MaxExecTimeout)
	}
}

func TestLoadMaxTaskInputBytes(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  int64 // 0 = rejected
	}{
		{"", 64 * 1024 * 1024},
		{"1024", 1024},
		{"1073741824", 1 << 30},
		{"1073741825", 0},
		{"0", 0},
		{"-1", 0},
		{"abc", 0},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("SANDBOX_RUNNER_MAX_TASK_INPUT_BYTES", tc.value)
			cfg, err := Load()
			if tc.want == 0 {
				if err == nil {
					t.Fatalf("expected Load() to reject SANDBOX_RUNNER_MAX_TASK_INPUT_BYTES=%q", tc.value)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load() failed: %v", err)
			}
			if cfg.MaxTaskInputBytes != tc.want {
				t.Fatalf("MaxTaskInputBytes: want %d, got %d", tc.want, cfg.MaxTaskInputBytes)
			}
		})
	}
}

func TestLoadRejectsInvalidRequestLimit(t *testing.T) {
	for _, value := range []string{"-1", "lots", "2147483648"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("SANDBOX_RUNNER_MAX_INFLIGHT_PER_SANDBOX", value)
			if _, err := Load(); err == nil {
				t.Fatalf("expected Load() to reject SANDBOX_RUNNER_MAX_INFLIGHT_PER_SANDBOX=%s", value)
			}
		})
	}
}

// Below the daemon's 5m default, a request that leaves timeout_ms out would
// run longer than the cap allows one that sets it. A positive value that rounds
// down to zero must not be read as 0, which turns the cap off.
func TestLoadRejectsInvalidMaxExecTimeout(t *testing.T) {
	for _, value := range []string{"-1m", "forever", "1s", "4m59s", "0.5ns"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("SANDBOX_RUNNER_MAX_EXEC_TIMEOUT", value)
			if _, err := Load(); err == nil {
				t.Fatalf("expected Load() to reject SANDBOX_RUNNER_MAX_EXEC_TIMEOUT=%s", value)
			}
		})
	}

	for value, want := range map[string]time.Duration{"5m": 5 * time.Minute, "0": 0, "0s": 0} {
		t.Run("accepts "+value, func(t *testing.T) {
			t.Setenv("SANDBOX_RUNNER_MAX_EXEC_TIMEOUT", value)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() with %s failed: %v", value, err)
			}
			if cfg.MaxExecTimeout != want {
				t.Errorf("MaxExecTimeout = %s, want %s", cfg.MaxExecTimeout, want)
			}
		})
	}
}

func TestLoadCapacityTotal(t *testing.T) {
	t.Setenv("SANDBOX_RUNNER_CAPACITY_TOTAL", "")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.CapacityTotal != defaultRunnerCapacityTotal {
		t.Errorf("unset: CapacityTotal=%d, want the default", cfg.CapacityTotal)
	}

	t.Setenv("SANDBOX_RUNNER_CAPACITY_TOTAL", "100")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.CapacityTotal != 100 {
		t.Errorf("set: CapacityTotal=%d, want 100", cfg.CapacityTotal)
	}
}

func TestLoadCodeSandboxes(t *testing.T) {

	// Off by default, and then the code limits are not read.
	t.Setenv("SANDBOX_RUNNER_CODE_CPU_PERCENT", "not-a-number")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.CodeSandboxesEnabled || cfg.CodeCPUPercent != 0 || cfg.CodeMaxMemoryMB != 0 {
		t.Fatalf("code settings = %v, %d, %d; want disabled and unset", cfg.CodeSandboxesEnabled, cfg.CodeCPUPercent, cfg.CodeMaxMemoryMB)
	}

	t.Setenv("SANDBOX_RUNNER_CODE_SANDBOXES_ENABLED", "true")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted an invalid SANDBOX_RUNNER_CODE_CPU_PERCENT")
	}

	t.Setenv("SANDBOX_RUNNER_CODE_CPU_PERCENT", "")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.CodeCPUPercent != defaultCodeCPUPercent || cfg.CodeMaxMemoryMB != defaultCodeMaxMemoryMB {
		t.Fatalf("code limits = %d, %d; want the defaults", cfg.CodeCPUPercent, cfg.CodeMaxMemoryMB)
	}

	t.Setenv("SANDBOX_RUNNER_CODE_CPU_PERCENT", "50")
	t.Setenv("SANDBOX_RUNNER_CODE_MAX_MEMORY_MB", "4096")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.CodeCPUPercent != 50 || cfg.CodeMaxMemoryMB != 4096 {
		t.Fatalf("code limits = %d, %d; want 50, 4096", cfg.CodeCPUPercent, cfg.CodeMaxMemoryMB)
	}

	t.Setenv("SANDBOX_RUNNER_CODE_MAX_MEMORY_MB", "64")
	cfg, err = Load()
	if err != nil || cfg.CodeMaxMemoryMB != 64 {
		t.Fatalf("Load() with SANDBOX_RUNNER_CODE_MAX_MEMORY_MB at the code sandbox minimum = %v; want 64 accepted", err)
	}

	t.Setenv("SANDBOX_RUNNER_CODE_MAX_MEMORY_MB", "63")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted SANDBOX_RUNNER_CODE_MAX_MEMORY_MB below the code sandbox minimum")
	}
}
