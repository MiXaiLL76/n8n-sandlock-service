//go:build sandlock

// Package sandlocktest holds what the tests that start real sandboxes share:
// the check of the host, the binaries that run in a sandbox, and the search
// for processes that a sandbox left.
//
// It builds only with the "sandlock" tag, as those tests do.
package sandlocktest

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mixaill76/n8n-sandlock-service/internal/sandlock"
)

const (
	modulePath = "github.com/mixaill76/n8n-sandlock-service"

	// SecretName and SecretValue are a variable of the service that no
	// sandbox must see. Main puts it in the environment of the test process.
	SecretName  = "SANDBOX_API_KEYS" //nolint:gosec // The name of a variable. The value below is made up.
	SecretValue = "sandlock-test-secret-7f3a9c"
)

// Tools are the binaries that the tests run in a sandbox.
type Tools struct {
	// Directory holds the binaries. A sandbox needs a read grant on it.
	Directory string
	// Daemon is the sandbox daemon.
	Daemon string
	// Probe is the binary of the probe package.
	Probe string
}

var (
	toolsOnce sync.Once
	tools     Tools
	errTools  error
)

// Main runs the tests of a package. It first starts the test binary again
// with SecretName in its environment: a variable that a test sets later is
// not in /proc/<process ID>/environ, where a sandbox could look for it.
func Main(m *testing.M) int {
	if os.Getenv(SecretName) != SecretValue {
		environment := append(os.Environ(), SecretName+"="+SecretValue)
		err := syscall.Exec("/proc/self/exe", os.Args, environment) //nolint:gosec // The test binary starts itself again.
		fmt.Fprintln(os.Stderr, "sandlocktest: start the test binary again:", err)
		return 1
	}
	code := m.Run()
	if tools.Directory != "" {
		_ = os.RemoveAll(tools.Directory)
	}
	return code
}

// Require skips the test when the kernel cannot confine a sandbox. It fails
// the test when the kernel can, but a sandbox does not start: that is a fault
// of the environment, and a skip would hide it.
func Require(t *testing.T) Tools {
	t.Helper()
	if abi := sandlock.LandlockABI(); abi < sandlock.MinLandlockABI {
		t.Skipf("the kernel has Landlock ABI %d, a sandbox needs ABI %d or newer (Linux 6.12)", abi, sandlock.MinLandlockABI)
	}
	if err := sandlock.Available(); err != nil {
		t.Fatalf("Landlock is there, but the probe sandbox failed. In Docker, run the container with --security-opt seccomp=unconfined. Error: %v", err)
	}
	toolsOnce.Do(func() { tools, errTools = buildTools() })
	if errTools != nil {
		t.Fatalf("build the sandbox binaries: %v", errTools)
	}
	return tools
}

// buildTools compiles the daemon and the probe as static binaries, as the
// image does for the daemon.
func buildTools() (Tools, error) {
	directory, err := os.MkdirTemp("", "sandlock-tools-*")
	if err != nil {
		return Tools{}, err
	}
	// A sandbox enters the directory with the user of the test.
	if err := os.Chmod(directory, 0o755); err != nil { //nolint:gosec // A directory needs the execute bit, and the binaries are not secret.
		return Tools{}, err
	}
	built := Tools{
		Directory: directory,
		Daemon:    filepath.Join(directory, "sandbox-daemon"),
		Probe:     filepath.Join(directory, "probe"),
	}
	for output, target := range map[string]string{
		built.Daemon: modulePath + "/cmd/daemon",
		built.Probe:  modulePath + "/internal/sandlocktest/probe",
	} {
		command := exec.Command("go", "build", "-o", output, target) //nolint:gosec // The arguments are constants of this file.
		command.Env = append(os.Environ(), "CGO_ENABLED=0")
		if combined, err := command.CombinedOutput(); err != nil {
			return Tools{}, fmt.Errorf("go build %s: %w: %s", target, err, bytes.TrimSpace(combined))
		}
	}
	return built, nil
}

// ProcessIDs returns the IDs of the processes whose command line contains
// marker. The command line of a process is readable for every user, also
// when the process is in a sandbox.
func ProcessIDs(marker string) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var processIDs []int
	for _, entry := range entries {
		processID, err := strconv.Atoi(entry.Name())
		if err != nil || processID == os.Getpid() {
			continue
		}
		commandLine, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err != nil || !bytes.Contains(commandLine, []byte(marker)) {
			continue
		}
		// A zombie has no command line, so each ID here is a live process.
		processIDs = append(processIDs, processID)
	}
	return processIDs
}

// WaitForProcessCount waits until the number of processes with marker in
// their command line is acceptable, and returns the last number.
func WaitForProcessCount(marker string, timeout time.Duration, acceptable func(count int) bool) int {
	deadline := time.Now().Add(timeout)
	for {
		count := len(ProcessIDs(marker))
		if acceptable(count) || time.Now().After(deadline) {
			return count
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ErrStillRunning is returned by WaitGone.
var ErrStillRunning = errors.New("processes are still running")

// WaitGone waits until no process has marker in its command line.
func WaitGone(marker string, timeout time.Duration) error {
	if left := WaitForProcessCount(marker, timeout, func(count int) bool { return count == 0 }); left != 0 {
		return fmt.Errorf("%w: %d with %q: %q", ErrStillRunning, left, marker, CommandLines(marker))
	}
	return nil
}

// CommandLines returns the command lines of the processes that ProcessIDs
// finds, for the message of a failed test.
func CommandLines(marker string) []string {
	var commandLines []string
	for _, processID := range ProcessIDs(marker) {
		commandLine, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(processID), "cmdline"))
		if err != nil {
			continue
		}
		text := string(bytes.ReplaceAll(bytes.TrimRight(commandLine, "\x00"), []byte{0}, []byte(" ")))
		commandLines = append(commandLines, strconv.Itoa(processID)+": "+text)
	}
	return commandLines
}

// CheckFunction is the start of a shell script of a test: check prints
// "<name>=allowed" or "<name>=denied" for a command.
const CheckFunction = `check() { name=$1; shift; if "$@" >/dev/null 2>&1; then echo "$name=allowed"; else echo "$name=denied"; fi; }
`

// ParseResults returns the value of each "<name>=<value>" line in output.
func ParseResults(output string) map[string]string {
	valuesByName := map[string]string{}
	for line := range strings.SplitSeq(output, "\n") {
		if name, value, found := strings.Cut(line, "="); found {
			valuesByName[name] = value
		}
	}
	return valuesByName
}

// Expect fails the test for each name whose result does not start with want.
func Expect(t *testing.T, valuesByName map[string]string, want string, names ...string) {
	t.Helper()
	for _, name := range names {
		value, found := valuesByName[name]
		if !found {
			t.Errorf("%s: the sandbox printed no result", name)
			continue
		}
		if !strings.HasPrefix(value, want) {
			t.Errorf("%s: got %q, want %q", name, value, want)
		}
	}
}

// WaitForFiles is a shell loop that ends when each file is there. A probe
// that holds makes its file when it runs.
func WaitForFiles(files ...string) string {
	conditions := make([]string, 0, len(files))
	for _, file := range files {
		conditions = append(conditions, `[ ! -e "`+file+`" ]`)
	}
	return "while " + strings.Join(conditions, " || ") + "; do sleep 0.02; done\n"
}

// NewMarker returns a text that no other process has in its command line.
func NewMarker(prefix string) string {
	return fmt.Sprintf("%s-%d-%d", prefix, os.Getpid(), time.Now().UnixNano())
}
