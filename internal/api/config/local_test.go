package config

import (
	"strings"
	"testing"
)

func TestLoadLocalAPINeedsNoRunnerSettings(t *testing.T) {
	t.Setenv("SANDBOX_API_KEYS", "key")
	cfg, err := LoadLocalAPI()
	if err != nil {
		t.Fatalf("LoadLocalAPI() = %v", err)
	}
	if !cfg.LocalRunner {
		t.Error("LocalRunner is not set")
	}
	if _, ok := cfg.APIKeys["key"]; !ok {
		t.Errorf("APIKeys = %v", cfg.APIKeys)
	}
}

func TestLoadLocalAPIStillNeedsAPIKeys(t *testing.T) {
	t.Setenv("SANDBOX_API_KEYS", "")
	if _, err := LoadLocalAPI(); err == nil || !strings.Contains(err.Error(), "SANDBOX_API_KEYS") {
		t.Fatalf("LoadLocalAPI() = %v, want an error that names SANDBOX_API_KEYS", err)
	}
}

func TestLoadAPIStillNeedsRunnerSettings(t *testing.T) {
	t.Setenv("SANDBOX_API_KEYS", "key")
	t.Setenv("SANDBOX_API_RUNNER_REGISTRATION_TOKEN", "")
	cfg, err := LoadAPI()
	if err == nil {
		t.Fatalf("LoadAPI() accepted a configuration with no registration token: LocalRunner = %v", cfg.LocalRunner)
	}
}
