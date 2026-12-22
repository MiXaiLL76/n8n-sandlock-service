package daemon

import (
	"os"
	"time"

	"github.com/mixaill76/n8n-sandlock-service/internal/envvar"
)

// ExecConfig holds the execution settings read from SANDBOX_EXEC_* variables.
type ExecConfig struct {
	// MaxEventBytes is the event history kept per execution.
	MaxEventBytes int64
	// RetainPeriod is how long a completed execution is kept.
	RetainPeriod time.Duration
	// Home is the real home directory of the sandbox. Empty means the
	// contract home.
	Home string
	// RewriteCommandHome also maps the contract home in command text.
	RewriteCommandHome bool
	// RewriteOutputHome maps the real home in the output of commands to the
	// contract home.
	RewriteOutputHome bool
	// Token, when set, must start each connection to the daemon. Read from
	// SANDBOX_DAEMON_TOKEN.
	Token string
}

// DefaultExecConfig returns the settings used when no variable is set.
func DefaultExecConfig() ExecConfig {
	return ExecConfig{
		MaxEventBytes:      defaultMaxEventBytes,
		RetainPeriod:       defaultExecRetainPeriod,
		RewriteCommandHome: true,
		RewriteOutputHome:  true,
	}
}

// LoadExecConfig reads SANDBOX_EXEC_MAX_EVENT_BYTES, SANDBOX_EXEC_RETAIN,
// SANDBOX_DAEMON_HOME, SANDBOX_DAEMON_REWRITE_COMMAND_HOME and
// SANDBOX_DAEMON_REWRITE_OUTPUT_HOME.
func LoadExecConfig() (ExecConfig, error) {
	cfg := DefaultExecConfig()
	if err := envvar.PositiveInt("SANDBOX_EXEC_MAX_EVENT_BYTES", &cfg.MaxEventBytes); err != nil {
		return ExecConfig{}, err
	}
	if err := envvar.PositiveDuration("SANDBOX_EXEC_RETAIN", &cfg.RetainPeriod); err != nil {
		return ExecConfig{}, err
	}
	envvar.String("SANDBOX_DAEMON_HOME", &cfg.Home)
	// Read with os.Getenv: the token is used as it is, with no trimming.
	cfg.Token = os.Getenv("SANDBOX_DAEMON_TOKEN")
	if err := envvar.Bool("SANDBOX_DAEMON_REWRITE_COMMAND_HOME", &cfg.RewriteCommandHome); err != nil {
		return ExecConfig{}, err
	}
	if err := envvar.Bool("SANDBOX_DAEMON_REWRITE_OUTPUT_HOME", &cfg.RewriteOutputHome); err != nil {
		return ExecConfig{}, err
	}
	return cfg, nil
}
