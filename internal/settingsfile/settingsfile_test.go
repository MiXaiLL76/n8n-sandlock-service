package settingsfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testPath = "/etc/sandbox/sandlock.yaml"

func TestParseMapsKeysToVariables(t *testing.T) {
	settings, err := Parse(testPath, []byte(`
limits:
  memory_mb: 4096
files:
  readable_paths:
    - /opt/models
    - " /opt/data "
  rewrite_command_home: false
  rewrite_output_home: false
network:
  deny:
    - "10.1.0.0/16:80,443"
    - udp://*:443
code:
  cpu_percent: 50
  daemon:
    max_task_timeout: 5m
`))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"SANDBOX_RUNNER_DEFAULT_MEMORY_MB":      "4096",
		"SANDBOX_SANDLOCK_READABLE_PATHS":       "/opt/models,/opt/data",
		"SANDBOX_SANDLOCK_REWRITE_COMMAND_HOME": "false",
		"SANDBOX_SANDLOCK_REWRITE_OUTPUT_HOME":  "false",
		"SANDBOX_SANDLOCK_NET_DENY":             "10.1.0.0/16:80,443;udp://*:443",
		"SANDBOX_RUNNER_CODE_CPU_PERCENT":       "50",
		"CODE_DAEMON_MAX_TASK_TIMEOUT":          "5m",
	}
	if settings.Variables() != len(want) {
		t.Errorf("Variables = %d, want %d", settings.Variables(), len(want))
	}
	for variable, text := range want {
		if got, _ := settings.Lookup(variable); got != text {
			t.Errorf("%s = %q, want %q", variable, got, text)
		}
	}
	if _, origin := settings.Lookup("SANDBOX_RUNNER_DEFAULT_MEMORY_MB"); origin != "limits.memory_mb in "+testPath {
		t.Errorf("origin = %q", origin)
	}
	if text, origin := settings.Lookup("SANDBOX_RUNNER_DEFAULT_PIDS_MAX"); text != "" || origin != "" {
		t.Errorf("a key that is left out gave %q from %q", text, origin)
	}
}

func TestParseLeavesEmptyValuesUnset(t *testing.T) {
	for name, content := range map[string]string{
		"empty file":     "",
		"comments only":  "# nothing\n",
		"empty section":  "limits:\n",
		"key, no value":  "limits:\n  memory_mb:\n",
		"empty list":     "network:\n  deny: []\n",
		"nested section": "code:\n  daemon:\n",
	} {
		t.Run(name, func(t *testing.T) {
			settings, err := Parse(testPath, []byte(content))
			if err != nil {
				t.Fatal(err)
			}
			if settings.Variables() != 0 {
				t.Errorf("Variables = %d, want 0", settings.Variables())
			}
		})
	}
}

func TestParseRefusesBadFiles(t *testing.T) {
	for name, test := range map[string]struct{ content, want string }{
		"unknown section":       {"limit:\n  memory_mb: 1\n", `line 1: unknown key "limit"`},
		"unknown key":           {"limits:\n  memory: 1\n", `line 2: unknown key "limits.memory"`},
		"key twice":             {"limits:\n  pids_max: 1\n  pids_max: 2\n", `key "limits.pids_max" is set two times`},
		"section is a value":    {"limits: 5\n", "limits must hold keys"},
		"file is a list":        {"- a\n", "the file must hold keys"},
		"list for one value":    {"limits:\n  memory_mb: [1]\n", "limits.memory_mb must be one value"},
		"value for a list":      {"network:\n  deny: 10.0.0.1\n", "network.deny must be a list"},
		"empty list entry":      {"network:\n  deny: ['']\n", "network.deny must be a list of values"},
		"nested list entry":     {"network:\n  deny: [[a]]\n", "network.deny must be a list of values"},
		"separator in an entry": {"files:\n  readable_paths: ['/a,/b']\n", `an entry must not contain ","`},
		"not YAML":              {"limits: [\n", "settings file " + testPath},
		"two documents":         {"limits:\n  pids_max: 1\n---\nnetwork:\n  deny: [10.0.0.1]\n", "must hold one YAML document"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(testPath, []byte(test.content))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want it to contain %q", err, test.want)
			}
		})
	}
}

func TestFromEnvironment(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "sandlock.yaml")
	if err := os.WriteFile(path, []byte("limits:\n  pids_max: 64\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv(PathVariable, path)
	settings, err := FromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	if text, _ := settings.Lookup("SANDBOX_RUNNER_DEFAULT_PIDS_MAX"); text != "64" || settings.Path() != path {
		t.Errorf("pids max = %q from %q", text, settings.Path())
	}

	t.Setenv(PathVariable, filepath.Join(directory, "missing.yaml"))
	if _, err := FromEnvironment(); err == nil {
		t.Error("a named file that does not exist gave no error")
	}

	t.Setenv(PathVariable, "sandlock.yaml")
	if _, err := FromEnvironment(); err == nil || !strings.Contains(err.Error(), "absolute path") {
		t.Errorf("a relative path gave the error %v", err)
	}
}

// The example must set each key, so that it shows all of them.
func TestExampleFileHasEachKey(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", "config", "sandlock.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse("sandlock.example.yaml", content); err != nil {
		t.Fatal(err)
	}
	for keyPath := range keysByPath {
		name := keyPath[strings.LastIndex(keyPath, ".")+1:]
		if !strings.Contains(string(content), "\n"+strings.Repeat("  ", strings.Count(keyPath, "."))+name+":") {
			t.Errorf("the example does not have the key %s", keyPath)
		}
	}
}

// The keys are documented in docs/sandlock.md with their variables.
func TestDocumentationHasEachKey(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", "docs", "sandlock.md"))
	if err != nil {
		t.Fatal(err)
	}
	for keyPath, setting := range keysByPath {
		if !strings.Contains(string(content), "`"+keyPath+"`") {
			t.Errorf("docs/sandlock.md does not have the key %s", keyPath)
		}
		if !strings.Contains(string(content), "`"+setting.variable+"`") {
			t.Errorf("docs/sandlock.md does not have the variable %s", setting.variable)
		}
	}
}
