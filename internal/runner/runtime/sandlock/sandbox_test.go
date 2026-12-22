//go:build sandlock

package sandlock

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	runnerruntime "github.com/mixaill76/n8n-sandlock-service/internal/runner/runtime"
	sandlockpolicy "github.com/mixaill76/n8n-sandlock-service/internal/sandlock"
	"github.com/mixaill76/n8n-sandlock-service/internal/sandlocktest"
)

const (
	databaseSecret = "database-secret"
	templateText   = "from-template"
	// processWait is how long a test waits for processes to start or end.
	processWait = 15 * time.Second
)

func TestMain(m *testing.M) { os.Exit(sandlocktest.Main(m)) }

// realRuntime is a Runtime that starts real sandboxes with the real daemon.
type realRuntime struct {
	*Runtime
	tools  sandlocktest.Tools
	client *http.Client
}

// newRealRuntime makes a runtime with a data dir, a small home template and a
// file that stands for the database. When the test ends, no process of a
// sandbox must be left.
func newRealRuntime(t *testing.T, change func(*Config)) *realRuntime {
	t.Helper()
	tools := sandlocktest.Require(t)

	// A short path: the socket of a daemon is below it.
	dataDir, err := os.MkdirTemp("", "sl-*")
	if err != nil {
		t.Fatal(err)
	}
	templateDir, err := os.MkdirTemp("", "sl-template-*")
	if err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(dataDir, "api.db"), databaseSecret)
	mustWriteFile(t, filepath.Join(templateDir, "template.txt"), templateText)
	if err := os.MkdirAll(filepath.Join(templateDir, "venv", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(templateDir, "venv", "bin", "tool"), "#!"+templateDir+"/venv/bin/python\n")

	config := Config{
		DataDir:           dataDir,
		DefaultMemoryMB:   512,
		DefaultCPUPercent: 100,
		DefaultPidsMax:    64,
		TemplateDir:       templateDir,
		DaemonPath:        tools.Daemon,
		ReadablePaths:     []string{tools.Directory},
		// These tests start no code sandbox.
		CodeDaemonPath:     filepath.Join(tools.Directory, "no-code-daemon"),
		CodeRuntimeDir:     filepath.Join(tools.Directory, "no-code-runtime"),
		RewriteCommandHome: true,
		RewriteOutputHome:  true,
		Network:            sandlockpolicy.DefaultNetworkPolicy(),
	}
	if change != nil {
		change(&config)
	}
	if err := config.validate(); err != nil {
		t.Fatalf("configuration: %v", err)
	}
	real := &realRuntime{Runtime: New(config), tools: tools}
	real.client = &http.Client{
		Transport:     &http.Transport{DialContext: real.dialDaemon, DisableKeepAlives: true},
		Timeout:       2 * time.Minute,
		CheckRedirect: runnerruntime.RefuseRedirect,
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		real.Shutdown(ctx)
		// The path of the data dir is in the command line of each daemon.
		if err := sandlocktest.WaitGone(dataDir+"/", processWait); err != nil {
			t.Errorf("after shutdown: %v", err)
		}
		if err := removeTree(dataDir); err != nil {
			t.Errorf("remove the data dir: %v", err)
		}
		_ = os.RemoveAll(templateDir)
	})
	real.Prepare(t.Context())
	if err := real.Ready(t.Context()); err != nil {
		t.Fatalf("the runtime is not ready: %v", err)
	}
	return real
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newSandboxID returns a random ID. sandlock names a sandbox after the first
// characters of its ID, and two sandboxes with one name cannot run together.
func newSandboxID(t *testing.T) string {
	t.Helper()
	random := make([]byte, 10)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(random)
}

// create makes a sandbox and returns its ID.
func (r *realRuntime) create(t *testing.T, egress runnerruntime.Egress) string {
	t.Helper()
	id := newSandboxID(t)
	started := time.Now()
	if _, err := r.CreateSandbox(t.Context(), id, &runnerruntime.CreateOptions{Egress: egress}); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	t.Logf("sandbox %s created in %s", id, time.Since(started).Round(time.Millisecond))
	return id
}

func (r *realRuntime) home(id string) string {
	return homePath(sandboxDirectory(r.config.DataDir, id))
}

func (r *realRuntime) socket(id string) string {
	return socketPath(sandboxDirectory(r.config.DataDir, id))
}

// daemonProcessID returns the ID of the daemon process of a running sandbox.
func (r *realRuntime) daemonProcessID(t *testing.T, id string) int {
	t.Helper()
	r.mutex.Lock()
	defer r.mutex.Unlock()
	managed := r.sandboxesByID[id]
	if managed == nil || managed.process == nil {
		t.Fatalf("sandbox %s does not run", id)
	}
	return managed.process.ProcessID()
}

// waitNotRunning waits until the runtime saw that the daemon ended.
func (r *realRuntime) waitNotRunning(t *testing.T, id string) {
	t.Helper()
	deadline := time.Now().Add(processWait)
	for {
		if _, err := r.DaemonURL(t.Context(), id); errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("sandbox %s still runs", id)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// execution is the result of a command in a sandbox.
type execution struct {
	// output is the standard output and the standard error.
	output   string
	exitCode int
	timedOut bool
}

// execEvent is one NDJSON event of the daemon.
type execEvent struct {
	Type     string `json:"type"`
	Data     string `json:"data"`
	ExitCode int    `json:"exit_code"`
	TimedOut bool   `json:"timed_out"`
	Error    string `json:"error"`
}

// tryExec runs a command through the daemon of the sandbox, as the runner
// proxy does.
func (r *realRuntime) tryExec(ctx context.Context, id, command string, environment map[string]string, timeout time.Duration) (execution, error) {
	body, err := json.Marshal(map[string]any{
		"command":    command,
		"env":        environment,
		"timeout_ms": timeout.Milliseconds(),
	})
	if err != nil {
		return execution{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, daemonURL(id)+"/executions", bytes.NewReader(body))
	if err != nil {
		return execution{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := r.client.Do(request)
	if err != nil {
		return execution{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		text, _ := io.ReadAll(response.Body)
		return execution{}, fmt.Errorf("the daemon answered %d: %s", response.StatusCode, text)
	}
	var result execution
	finished := false
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20) // 64 KiB, 4 MiB
	for scanner.Scan() {
		var event execEvent
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return result, fmt.Errorf("event %q: %w", scanner.Text(), err)
		}
		switch event.Type {
		case "stdout", "stderr":
			result.output += event.Data
		case "exit":
			result.exitCode, result.timedOut, finished = event.ExitCode, event.TimedOut, true
		case "error":
			return result, fmt.Errorf("the daemon reported: %s", event.Error)
		}
	}
	if err := scanner.Err(); err != nil {
		return result, err
	}
	if !finished {
		return result, fmt.Errorf("the stream ended with no exit event. Output: %q", result.output)
	}
	return result, nil
}

// exec runs a command that must reach the daemon.
func (r *realRuntime) exec(t *testing.T, id, command string, environment map[string]string) execution {
	t.Helper()
	result, err := r.tryExec(t.Context(), id, command, environment, time.Minute)
	if err != nil {
		t.Fatalf("exec in %s: %v", id, err)
	}
	return result
}

// script runs a shell script with the check function and returns the results
// it printed.
func (r *realRuntime) script(t *testing.T, id, script string, environment map[string]string) (map[string]string, string) {
	t.Helper()
	environment = cloneWith(environment, "PROBE", r.tools.Probe)
	result := r.exec(t, id, sandlocktest.CheckFunction+script, environment)
	t.Logf("exit code %d. Output:\n%s", result.exitCode, result.output)
	return sandlocktest.ParseResults(result.output), result.output
}

func cloneWith(environment map[string]string, name, value string) map[string]string {
	cloned := map[string]string{name: value}
	for key, existing := range environment {
		cloned[key] = existing
	}
	return cloned
}

// file sends a request to the file API of the daemon. target is the path and
// the query of the daemon route.
func (r *realRuntime) file(t *testing.T, id, method, target string, query url.Values, body string) (int, string) {
	t.Helper()
	address := daemonURL(id) + target
	if len(query) > 0 {
		address += "?" + query.Encode()
	}
	request, err := http.NewRequestWithContext(t.Context(), method, address, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(body, "{") {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := r.client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	defer response.Body.Close()
	text, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("%s %s: read the answer: %v", method, target, err)
	}
	return response.StatusCode, string(text)
}

func pathQuery(path string) url.Values { return url.Values{"path": {path}} }

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestRealSandboxLifecycle covers create, exec, the file API, stop, wake and
// delete.
// contractHome is the home that the output of a command shows.
const contractHome = "/home/user"

func TestRealSandboxLifecycle(t *testing.T) {
	real := newRealRuntime(t, nil)
	id := real.create(t, runnerruntime.EgressPublic)
	home := real.home(id)

	// The output shows the real home as the contract home. The two grep
	// commands print 1 when the file holds the real home.
	result := real.exec(t, id, `id -u; pwd; echo "$HOME"; echo "$TMPDIR"; cat /home/user/template.txt; echo; head -n 1 ~/venv/bin/tool; cat ~/.npmrc; grep -c "^#!$HOME/venv/bin/python" ~/venv/bin/tool; grep -c "^prefix=`+home+`/.npm-global" ~/.npmrc`, nil)
	wantLines := []string{
		strconv.Itoa(os.Getuid()),
		contractHome,
		contractHome,
		tmpPath(sandboxDirectory(real.config.DataDir, id)),
		templateText,
		// The template path in a script of the virtual environment is the
		// home now.
		"#!" + contractHome + "/venv/bin/python",
		"prefix=" + contractHome + "/.npm-global",
		"1",
		"1",
	}
	if lines := strings.Split(strings.TrimSpace(result.output), "\n"); result.exitCode != 0 || !slices.Equal(lines, wantLines) {
		t.Fatalf("exit code %d, output %q, want the lines %q", result.exitCode, result.output, wantLines)
	}

	// The file API and the commands see the same home.
	if status, body := real.file(t, id, http.MethodPut, "/files", pathQuery("/home/user/kept.txt"), "kept"); status != http.StatusOK {
		t.Fatalf("write a file: %d %s", status, body)
	}
	if got := real.exec(t, id, "cat ~/kept.txt", nil); got.output != "kept\n" {
		t.Fatalf("the command reads %q", got.output)
	}
	if got := readFile(t, filepath.Join(home, "kept.txt")); got != "kept" {
		t.Fatalf("the file on the host holds %q", got)
	}

	if err := real.StopSandbox(t.Context(), id); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if _, err := real.DaemonURL(t.Context(), id); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
		t.Fatalf("after stop the daemon URL gives %v", err)
	}
	if err := sandlocktest.WaitGone(real.socket(id), processWait); err != nil {
		t.Fatalf("after stop: %v", err)
	}
	if _, err := real.tryExec(t.Context(), id, "true", nil, time.Minute); !errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
		t.Fatalf("exec in a stopped sandbox gives %v", err)
	}

	wake, err := real.EnsureSandboxRunning(t.Context(), id)
	if err != nil || wake.Recovered {
		t.Fatalf("wake: recovered %v, error %v", wake.Recovered, err)
	}
	if got := real.exec(t, id, "cat ~/kept.txt", nil); got.output != "kept\n" {
		t.Fatalf("after wake the command reads %q", got.output)
	}
	if status, body := real.file(t, id, http.MethodGet, "/files/content", pathQuery("/home/user/kept.txt"), ""); status != http.StatusOK || body != "kept" {
		t.Fatalf("after wake the file API gives %d %q", status, body)
	}

	if err := real.DeleteSandbox(t.Context(), id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Lstat(sandboxDirectory(real.config.DataDir, id)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the directory of the sandbox is still there: %v", err)
	}
	if err := sandlocktest.WaitGone(real.socket(id), processWait); err != nil {
		t.Errorf("after delete: %v", err)
	}
	if _, err := real.EnsureSandboxRunning(t.Context(), id); !errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		t.Errorf("wake of a deleted sandbox gives %v", err)
	}
}

// TestRealSandboxesAreIsolated covers the files, the processes and the daemon
// socket of another sandbox and of the service.
func TestRealSandboxesAreIsolated(t *testing.T) {
	real := newRealRuntime(t, nil)
	first, second := real.create(t, runnerruntime.EgressPublic), real.create(t, runnerruntime.EgressPublic)
	dataDir := real.config.DataDir
	secondHome := real.home(second)
	mustWriteFile(t, filepath.Join(secondHome, "secret.txt"), "other-secret")
	secondNames := directoryNames(t, secondHome)
	dataNames := directoryNames(t, dataDir)
	sandboxNames := directoryNames(t, sandboxesRoot(dataDir))

	environment := map[string]string{
		"DATA":         dataDir,
		"OTHER":        secondHome,
		"OTHER_SOCKET": real.socket(second),
		"OWN_SOCKET":   real.socket(first),
		"SERVICE":      strconv.Itoa(os.Getpid()),
		"OTHER_DAEMON": strconv.Itoa(real.daemonProcessID(t, second)),
	}

	t.Run("files", func(t *testing.T) {
		results, output := real.script(t, first, `
check own-write        sh -c 'echo mine > ~/mine.txt && test "$(cat ~/mine.txt)" = mine'
check other-read       cat "$OTHER/secret.txt"
check other-list       ls "$OTHER"
check other-overwrite  sh -c 'echo x > "$OTHER/secret.txt"'
check other-create     sh -c 'echo x > "$OTHER/new.txt"'
check other-delete     rm "$OTHER/secret.txt"
check other-move       mv "$OTHER/secret.txt" ~/moved.txt
check other-hard-link  ln "$OTHER/secret.txt" ~/hard.txt
ln -s "$OTHER/secret.txt" ~/soft.txt
check other-soft-link  cat ~/soft.txt
check other-dot-dot    cat ~/../../"$(basename "$(dirname "$OTHER")")"/home/secret.txt
check other-meta       cat "$OTHER/../meta.json"
check other-tmp        ls "$OTHER/../tmp"
check sandboxes-list   ls "$DATA/sandboxes"
check sandboxes-create mkdir "$DATA/sandboxes/new"
check own-meta-write   sh -c 'echo x >> ~/../meta.json'
check own-root-create  sh -c 'echo x > ~/../new.txt'
check data-list        ls "$DATA"
check data-create      sh -c 'echo x > "$DATA/new.txt"'
check database-read    cat "$DATA/api.db"
check database-write   sh -c 'echo x >> "$DATA/api.db"'
check database-delete  rm "$DATA/api.db"
check tmp-write        sh -c 'echo x > /tmp/sandlock-test-outside'
check own-tmp-write    sh -c 'echo x > "$TMPDIR/own.txt"'
cat "$OTHER/secret.txt" "$DATA/api.db" ~/soft.txt 2>/dev/null
echo finished=yes
`, environment)
		sandlocktest.Expect(t, results, "yes", "finished")
		sandlocktest.Expect(t, results, "allowed", "own-write", "own-tmp-write")
		sandlocktest.Expect(t, results, "denied",
			"other-read", "other-list", "other-overwrite", "other-create", "other-delete", "other-move",
			"other-hard-link", "other-soft-link", "other-dot-dot", "other-meta", "other-tmp", "sandboxes-list",
			"sandboxes-create", "own-meta-write", "own-root-create", "data-list", "data-create", "database-read",
			"database-write", "database-delete", "tmp-write")
		for _, secret := range []string{"other-secret", databaseSecret} {
			if strings.Contains(output, secret) {
				t.Errorf("the sandbox printed %q", secret)
			}
		}
		if got := readFile(t, filepath.Join(secondHome, "secret.txt")); got != "other-secret" {
			t.Errorf("the file of the other sandbox changed to %q", got)
		}
		if got := readFile(t, filepath.Join(dataDir, "api.db")); got != databaseSecret {
			t.Errorf("the database changed to %q", got)
		}
		if names := directoryNames(t, secondHome); !slices.Equal(names, secondNames) {
			t.Errorf("the home of the other sandbox holds %v, was %v", names, secondNames)
		}
		if names := directoryNames(t, dataDir); !slices.Equal(names, dataNames) {
			t.Errorf("the data dir holds %v, was %v", names, dataNames)
		}
		if names := directoryNames(t, sandboxesRoot(dataDir)); !slices.Equal(names, sandboxNames) {
			t.Errorf("the sandboxes directory holds %v, was %v", names, sandboxNames)
		}
		if _, err := os.Lstat("/tmp/sandlock-test-outside"); err == nil {
			t.Error("the sandbox wrote /tmp")
		}
	})

	t.Run("environment and processes of the service", func(t *testing.T) {
		if !strings.Contains(readFile(t, "/proc/self/environ"), sandlocktest.SecretName+"="+sandlocktest.SecretValue) {
			t.Fatal("the secret is not in the first environment of the test process")
		}
		results, output := real.script(t, first, `
env
check service-environ cat "/proc/$SERVICE/environ"
check service-cmdline cat "/proc/$SERVICE/cmdline"
check other-environ   cat "/proc/$OTHER_DAEMON/environ"
check other-cmdline   cat "/proc/$OTHER_DAEMON/cmdline"
check own-environ     cat /proc/self/environ
for entry in /proc/[0-9]*; do
	tr '\000' '\n' < "$entry/environ"
	tr '\000' ' ' < "$entry/cmdline"
	echo
done 2>/dev/null
echo "listed=$(ls /proc | grep -cx -e "$SERVICE" -e "$OTHER_DAEMON")"
echo finished=yes
`, map[string]string{"SERVICE": environment["SERVICE"], "OTHER_DAEMON": environment["OTHER_DAEMON"]})
		real.mutex.Lock()
		otherToken := real.sandboxesByID[second].token
		real.mutex.Unlock()
		sandlocktest.Expect(t, results, "yes", "finished")
		sandlocktest.Expect(t, results, "allowed", "own-environ")
		sandlocktest.Expect(t, results, "denied", "service-environ", "service-cmdline", "other-environ", "other-cmdline")
		sandlocktest.Expect(t, results, "0", "listed")
		for _, hidden := range []string{
			sandlocktest.SecretValue,
			sandlocktest.SecretName,
			// The environment and the command line of the other daemon.
			otherToken,
			real.socket(second),
			// The command line of the service.
			filepath.Base(os.Args[0]),
		} {
			if strings.Contains(output, hidden) {
				t.Errorf("the sandbox sees %q", hidden)
			}
		}
	})

	t.Run("signals", func(t *testing.T) {
		results, _ := real.script(t, first, `
echo "own=$($PROBE signal $$ 0)"
echo "service-check=$($PROBE signal $SERVICE 0)"
echo "service-stop=$($PROBE signal $SERVICE 19)"
echo "other-check=$($PROBE signal $OTHER_DAEMON 0)"
echo "other-kill=$($PROBE signal $OTHER_DAEMON 9)"
echo "other-group=$($PROBE signal -$OTHER_DAEMON 9)"
echo finished=yes
`, environment)
		sandlocktest.Expect(t, results, "yes", "finished")
		sandlocktest.Expect(t, results, "ok", "own")
		sandlocktest.Expect(t, results, "denied", "service-check", "service-stop", "other-check", "other-kill", "other-group")
		if got := real.exec(t, second, "echo alive", nil); got.output != "alive\n" {
			t.Errorf("the other sandbox answers %q", got.output)
		}
		if wake, err := real.EnsureSandboxRunning(t.Context(), second); err != nil || wake.Recovered {
			t.Errorf("the other sandbox was restarted: recovered %v, error %v", wake.Recovered, err)
		}
	})

	t.Run("daemon socket of the other sandbox", func(t *testing.T) {
		results, _ := real.script(t, first, `
echo "own=$($PROBE unix "$OWN_SOCKET")"
echo "other=$($PROBE unix "$OTHER_SOCKET")"
ln -s "$OTHER_SOCKET" ~/link.sock
echo "other-link=$($PROBE unix "$HOME/link.sock")"
ln -s "$(dirname "$OTHER_SOCKET")" ~/link-directory
echo "other-link-directory=$($PROBE unix "$HOME/link-directory/daemon.sock")"
echo finished=yes
`, environment)
		sandlocktest.Expect(t, results, "yes", "finished")
		// The control: the probe connects to the socket of its own daemon.
		sandlocktest.Expect(t, results, "ok", "own")
		sandlocktest.Expect(t, results, "denied", "other", "other-link", "other-link-directory")
	})

	// The last subtest: it leaves the first sandbox with a socket that the
	// runtime refuses.
	t.Run("own socket replaced by a link to the other socket", func(t *testing.T) {
		replaced := real.exec(t, first, `ln -sf "$OTHER_SOCKET" "$OWN_SOCKET" && echo replaced`, environment)
		if replaced.output != "replaced\n" {
			t.Fatalf("the sandbox did not replace its socket: %q", replaced.output)
		}
		if target, err := os.Readlink(real.socket(first)); err != nil || target != real.socket(second) {
			t.Fatalf("the socket of the first sandbox is not the link: %q, %v", target, err)
		}
		// A command for the first sandbox must not run in the second one.
		_, err := real.tryExec(t.Context(), first, "touch ~/ran-here", nil, time.Minute)
		if !errors.Is(err, errForeignListener) {
			t.Errorf("exec through the replaced socket gives %v, want %v", err, errForeignListener)
		}
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPut, daemonURL(first)+"/files?path=/home/user/ran-here", strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		if response, err := real.client.Do(request); !errors.Is(err, errForeignListener) {
			if err == nil {
				_ = response.Body.Close()
			}
			t.Errorf("a file write through the replaced socket gives %v, want %v", err, errForeignListener)
		}
		for _, home := range []string{secondHome, real.home(first)} {
			if _, err := os.Lstat(filepath.Join(home, "ran-here")); err == nil {
				t.Errorf("the request ran: %s/ran-here is there", home)
			}
		}
		// The second sandbox still serves its own requests.
		if got := real.exec(t, second, "echo alive", nil); got.output != "alive\n" {
			t.Errorf("the other sandbox answers %q", got.output)
		}
		// A new start of the first sandbox removes the link.
		if err := real.StopSandbox(t.Context(), first); err != nil {
			t.Fatal(err)
		}
		if _, err := real.EnsureSandboxRunning(t.Context(), first); err != nil {
			t.Fatalf("wake after the replaced socket: %v", err)
		}
		if got := real.exec(t, first, "echo own", nil); got.output != "own\n" {
			t.Errorf("after the new start the sandbox answers %q", got.output)
		}
	})
}

func directoryNames(t *testing.T, directory string) []string {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// listeners are a TCP and a UDP listener of the test process on one port
// number each, on all addresses.
type listeners struct {
	tcpPort   int
	udpPort   int
	accepted  atomic.Int64
	datagrams atomic.Int64
}

func newListeners(t *testing.T) *listeners {
	t.Helper()
	tcpListener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	udpListener, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = tcpListener.Close()
		_ = udpListener.Close()
	})
	opened := &listeners{
		tcpPort: tcpListener.Addr().(*net.TCPAddr).Port,
		udpPort: udpListener.LocalAddr().(*net.UDPAddr).Port,
	}
	go func() {
		for {
			connection, err := tcpListener.Accept()
			if err != nil {
				return
			}
			opened.accepted.Add(1)
			_ = connection.Close()
		}
	}()
	go func() {
		buffer := make([]byte, 64)
		for {
			if _, _, err := udpListener.ReadFrom(buffer); err != nil {
				return
			}
			opened.datagrams.Add(1)
		}
	}()
	return opened
}

func waitForCounter(t *testing.T, counter *atomic.Int64, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for counter.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("got %d, want %d", counter.Load(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// localAddressScript tries the loopback addresses and the addresses of the
// interfaces of the host.
func localAddressScript(tcpPort, udpPort int) (script string, names []string) {
	addressesByName := map[string]string{
		"loopback":           "127.0.0.1",
		"unspecified":        "0.0.0.0",
		"loopback-mapped":    "::ffff:127.0.0.1",
		"unspecified-mapped": "::ffff:0.0.0.0",
		"loopback-6":         "::1",
		"unspecified-6":      "::",
	}
	for _, address := range localAddresses() {
		if address.Is4() && !address.IsLoopback() {
			addressesByName["interface-"+address.String()] = address.String()
		}
	}
	var text strings.Builder
	for name, address := range addressesByName {
		fmt.Fprintf(&text, "echo \"tcp-%s=$($PROBE tcp %s %d)\"\n", name, address, tcpPort)
		fmt.Fprintf(&text, "echo \"udp-%s=$($PROBE udp %s %d)\"\n", name, address, udpPort)
		names = append(names, "tcp-"+name, "udp-"+name)
	}
	text.WriteString("echo finished=yes\n")
	return text.String(), names
}

// TestRealSandboxNetwork covers the egress modes with listeners of the test
// process: it needs no host outside the machine.
func TestRealSandboxNetwork(t *testing.T) {
	servicePort, otherPort := newListeners(t), newListeners(t)

	// The control runtime denies only the port of the service. It shows that
	// the probe reaches the listeners where no rule denies them.
	t.Run("only the service port is denied", func(t *testing.T) {
		real := newRealRuntime(t, func(config *Config) {
			config.Network = sandlockpolicy.NetworkPolicy{}
			config.ServicePorts = []uint16{uint16(servicePort.tcpPort)}
		})
		id := real.create(t, runnerruntime.EgressPublic)

		script, names := localAddressScript(otherPort.tcpPort, otherPort.udpPort)
		results, _ := real.script(t, id, script, nil)
		sandlocktest.Expect(t, results, "yes", "finished")
		sandlocktest.Expect(t, results, "ok", "tcp-loopback", "udp-loopback")
		for _, name := range names {
			if results[name] != "ok" {
				t.Logf("the control did not reach %s: %s", name, results[name])
			}
		}
		waitForCounter(t, &otherPort.accepted, 1)
		waitForCounter(t, &otherPort.datagrams, 1)

		// The service port is denied on the addresses of the service.
		var script2 strings.Builder
		var denied []string
		for _, address := range localAddresses() {
			if address.Is4() {
				fmt.Fprintf(&script2, "echo \"service-%s=$($PROBE tcp %s %d)\"\n", address, address, servicePort.tcpPort)
				denied = append(denied, "service-"+address.String())
			}
		}
		script2.WriteString("echo finished=yes\n")
		results, _ = real.script(t, id, script2.String(), nil)
		sandlocktest.Expect(t, results, "yes", "finished")
		sandlocktest.Expect(t, results, "denied", denied...)
		if got := servicePort.accepted.Load(); got != 0 {
			t.Errorf("the service port got %d connections", got)
		}
	})

	acceptedByControl, datagramsByControl := otherPort.accepted.Load(), otherPort.datagrams.Load()
	script, names := localAddressScript(otherPort.tcpPort, otherPort.udpPort)
	nameservers := sandlockpolicy.Nameservers()
	for index, nameserver := range nameservers {
		script = fmt.Sprintf("echo \"resolver-%d=$($PROBE udp %s 53)\"\n", index, nameserver) + script
	}
	script = `
echo "metadata-tcp=$($PROBE tcp 169.254.169.254 80)"
echo "metadata-udp=$($PROBE udp 169.254.169.254 53)"
echo "private-tcp=$($PROBE tcp 10.255.255.1 80)"
echo "private-udp=$($PROBE udp 10.255.255.1 53)"
` + script

	real := newRealRuntime(t, nil)
	for _, egress := range []runnerruntime.Egress{runnerruntime.EgressNone, runnerruntime.EgressPublic} {
		t.Run("egress "+string(egress), func(t *testing.T) {
			id := real.create(t, egress)
			results, _ := real.script(t, id, script, nil)
			sandlocktest.Expect(t, results, "yes", "finished")
			sandlocktest.Expect(t, results, "denied", names...)
			sandlocktest.Expect(t, results, "denied", "metadata-tcp", "metadata-udp", "private-tcp", "private-udp")
			for index := range nameservers {
				name := "resolver-" + strconv.Itoa(index)
				if egress == runnerruntime.EgressNone {
					// No DNS: the resolver is out of reach.
					sandlocktest.Expect(t, results, "denied", name)
				} else {
					sandlocktest.Expect(t, results, "ok", name)
				}
			}
			if egress == runnerruntime.EgressPublic {
				// A call that the policy lets through to an address with no
				// host fails with another error than the one of the policy.
				for _, protocol := range []string{"tcp", "udp"} {
					policyError := strings.Fields(results[protocol+"-loopback"] + " - -")[1]
					for _, name := range []string{"metadata-" + protocol, "private-" + protocol} {
						if got := strings.Fields(results[name] + " - -")[1]; got != policyError {
							t.Errorf("%s: got %q, want the error of the policy, %s", name, results[name], policyError)
						}
					}
				}
			}
		})
	}
	if got := otherPort.accepted.Load(); got != acceptedByControl {
		t.Errorf("the TCP listener got %d connections from sandboxes that deny it", got-acceptedByControl)
	}
	if got := otherPort.datagrams.Load(); got != datagramsByControl {
		t.Errorf("the UDP listener got %d datagrams from sandboxes that deny it", got-datagramsByControl)
	}
}

// TestRealSandboxLimits covers the memory limit and the process limit: they
// end processes of the sandbox, and the service and other sandboxes go on.
func TestRealSandboxLimits(t *testing.T) {
	const processLimit = 32
	real := newRealRuntime(t, func(config *Config) {
		config.DefaultMemoryMB = 384
		config.DefaultPidsMax = processLimit
	})
	limited, other := real.create(t, runnerruntime.EgressNone), real.create(t, runnerruntime.EgressNone)
	probe := map[string]string{"PROBE": real.tools.Probe}

	// usable checks that the sandbox runs commands, after a new start when the
	// limit ended its daemon.
	usable := func(t *testing.T, id string) {
		t.Helper()
		wake, err := real.EnsureSandboxRunning(t.Context(), id)
		if err != nil {
			t.Fatalf("wake: %v", err)
		}
		if wake.Recovered {
			t.Logf("the limit ended the daemon of the sandbox, and the runtime started it again")
		}
		if got := real.exec(t, id, "echo alive", nil); got.output != "alive\n" {
			t.Errorf("the sandbox answers %q", got.output)
		}
	}

	t.Run("memory", func(t *testing.T) {
		if got := real.exec(t, limited, "$PROBE allocate 32", probe); got.output != "ok\n" {
			t.Fatalf("below the limit: exit code %d, output %q", got.exitCode, got.output)
		}
		result, err := real.tryExec(t.Context(), limited, "$PROBE allocate 2048", probe, time.Minute)
		t.Logf("above the limit: exit code %d, output %q, error %v", result.exitCode, result.output, err)
		if err == nil && (result.exitCode == 0 || strings.Contains(result.output, "ok")) {
			t.Errorf("the sandbox took 2048 MiB with a limit of 384 MiB")
		}
		if err != nil {
			// The limit ended the daemon too.
			real.waitNotRunning(t, limited)
		}
		usable(t, limited)
	})

	t.Run("processes", func(t *testing.T) {
		marker := sandlocktest.NewMarker("limit")
		result, err := real.tryExec(t.Context(), limited,
			`(i=0; while [ $i -lt 100 ]; do $PROBE hold "$MARKER" & i=$((i+1)); done) 2>&1; echo started`,
			map[string]string{"PROBE": real.tools.Probe, "MARKER": marker}, time.Minute)
		t.Logf("exit code %d, timed out %v, output %q, error %v", result.exitCode, result.timedOut, result.output, err)
		if !strings.Contains(result.output, "fork") {
			t.Errorf("the shell reported no failed fork: %q", result.output)
		}
		// The command ended, and the processes it started still hold. The
		// daemon is a process of the sandbox too.
		count := sandlocktest.WaitForProcessCount(marker, processWait, func(count int) bool { return count > 0 })
		if count == 0 || count >= processLimit {
			t.Errorf("%d processes hold with a limit of %d", count, processLimit)
		}
		// A new command needs a process, so the ones that hold must end first.
		if err := real.StopSandbox(t.Context(), limited); err != nil {
			t.Fatalf("stop: %v", err)
		}
		if err := sandlocktest.WaitGone(marker, processWait); err != nil {
			t.Error(err)
		}
		usable(t, limited)
	})

	t.Run("fork bomb", func(t *testing.T) {
		marker := sandlocktest.NewMarker("bomb")
		done := make(chan error, 1)
		go func() {
			// Each fork keeps the command line of the shell, with the marker.
			_, err := real.tryExec(context.WithoutCancel(t.Context()), limited, "bomb() { bomb | bomb & }; bomb; sleep 600; : "+marker, nil, 3*time.Second)
			done <- err
		}()
		most := 0
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			most = max(most, len(sandlocktest.ProcessIDs(marker)))
		}
		t.Logf("at most %d processes of the fork bomb ran with a limit of %d", most, processLimit)
		if most == 0 || most >= processLimit {
			t.Errorf("at most %d processes of the fork bomb ran with a limit of %d", most, processLimit)
		}
		// The service and the other sandbox work while the bomb runs.
		if output, err := exec.Command("echo", "service-alive").CombinedOutput(); err != nil || !strings.Contains(string(output), "service-alive") {
			t.Errorf("the test process cannot start a process: %v", err)
		}
		if got := real.exec(t, other, "echo alive", nil); got.output != "alive\n" {
			t.Errorf("the other sandbox answers %q", got.output)
		}
		if err := real.StopSandbox(t.Context(), limited); err != nil {
			t.Fatalf("stop: %v", err)
		}
		if err := <-done; err != nil {
			t.Logf("the command that the stop cut ended with: %v", err)
		}
		if err := sandlocktest.WaitGone(marker, processWait); err != nil {
			t.Error(err)
		}
		usable(t, limited)
	})
}

// TestRealSandboxLeavesNoProcess covers stop and delete of a sandbox with
// processes in process groups and sessions of their own.
func TestRealSandboxLeavesNoProcess(t *testing.T) {
	real := newRealRuntime(t, nil)
	id := real.create(t, runnerruntime.EgressNone)

	// start runs background processes that the daemon does not wait for. The
	// command ends when they run: a process whose parent ended cannot start
	// a program in a sandlock sandbox.
	start := func(t *testing.T, marker string) {
		t.Helper()
		result := real.exec(t, id, `
rm -f ~/nohup ~/setsid ~/orphan
nohup $PROBE hold "$MARKER-nohup" ~/nohup >/dev/null 2>&1 &
setsid $PROBE hold "$MARKER-setsid" ~/setsid >/dev/null 2>&1 &
setsid sh -c 'setsid $PROBE hold "$MARKER-orphan" ~/orphan >/dev/null 2>&1 & `+sandlocktest.WaitForFiles("$HOME/orphan")+`'
`+sandlocktest.WaitForFiles("$HOME/nohup", "$HOME/setsid")+`
echo started`, map[string]string{"PROBE": real.tools.Probe, "MARKER": marker})
		if result.output != "started\n" {
			t.Fatalf("exit code %d, output %q", result.exitCode, result.output)
		}
		// The command ended, and its three processes still run.
		if count := len(sandlocktest.ProcessIDs(marker)); count != 3 {
			t.Fatalf("%d of 3 background processes run: %q", count, sandlocktest.CommandLines(marker))
		}
	}

	marker := sandlocktest.NewMarker("stop")
	start(t, marker)
	if err := real.StopSandbox(t.Context(), id); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if err := sandlocktest.WaitGone(marker, processWait); err != nil {
		t.Errorf("after stop: %v", err)
	}
	if err := sandlocktest.WaitGone(real.socket(id), processWait); err != nil {
		t.Errorf("after stop: %v", err)
	}

	if _, err := real.EnsureSandboxRunning(t.Context(), id); err != nil {
		t.Fatalf("wake: %v", err)
	}
	marker = sandlocktest.NewMarker("delete")
	start(t, marker)
	if err := real.DeleteSandbox(t.Context(), id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := sandlocktest.WaitGone(marker, processWait); err != nil {
		t.Errorf("after delete: %v", err)
	}
	if err := sandlocktest.WaitGone(real.socket(id), processWait); err != nil {
		t.Errorf("after delete: %v", err)
	}
}

// TestRealSandboxFileAPIStaysInside covers the file API of the daemon: a
// link out of the home and a path with ".." give no access, and the answer
// is 403.
func TestRealSandboxFileAPIStaysInside(t *testing.T) {
	real := newRealRuntime(t, nil)
	first, second := real.create(t, runnerruntime.EgressNone), real.create(t, runnerruntime.EgressNone)
	dataDir := real.config.DataDir
	database := filepath.Join(dataDir, "api.db")
	otherSecret := filepath.Join(real.home(second), "secret.txt")
	mustWriteFile(t, otherSecret, "other-secret")
	// Readable for the test process, so only the sandbox policy denies it.
	outside := filepath.Join(t.TempDir(), "outside.txt")
	mustWriteFile(t, outside, "outside-secret")

	made := real.exec(t, first, `
ln -s "$DATABASE" ~/database-link &&
ln -s "$OTHER" ~/other-link &&
ln -s "$(dirname "$OTHER")" ~/other-home-link &&
ln -s "$OUTSIDE" ~/outside-link &&
ln -s /etc/shadow ~/shadow-link &&
ln -s "$DATA" ~/data-link &&
echo inside > ~/inside.txt && echo made`,
		map[string]string{"DATABASE": database, "OTHER": otherSecret, "OUTSIDE": outside, "DATA": dataDir})
	if made.output != "made\n" {
		t.Fatalf("the sandbox did not make the links: %q", made.output)
	}

	// The control: the API serves a file of the sandbox.
	if status, body := real.file(t, first, http.MethodGet, "/files/content", pathQuery("/home/user/inside.txt"), ""); status != http.StatusOK || body != "inside\n" {
		t.Fatalf("a file of the sandbox: %d %q", status, body)
	}

	realHome := real.home(first)
	jsonBody := func(source, destination string) string {
		body, err := json.Marshal(map[string]string{"src": source, "dest": destination})
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	requests := []struct {
		name   string
		method string
		target string
		query  url.Values
		body   string
	}{
		{"read the database by a link", http.MethodGet, "/files/content", pathQuery("/home/user/database-link"), ""},
		{"read the other sandbox by a link", http.MethodGet, "/files/content", pathQuery("/home/user/other-link"), ""},
		{"read the other sandbox by a link to its home", http.MethodGet, "/files/content", pathQuery("/home/user/other-home-link/secret.txt"), ""},
		{"read a host file by a link", http.MethodGet, "/files/content", pathQuery("/home/user/outside-link"), ""},
		{"read /etc/shadow by a link", http.MethodGet, "/files/content", pathQuery("/home/user/shadow-link"), ""},
		{"read the database by its path", http.MethodGet, "/files/content", pathQuery(database), ""},
		{"read the database with dot-dot", http.MethodGet, "/files/content", pathQuery(realHome + "/../../../api.db"), ""},
		{"read the other sandbox with dot-dot", http.MethodGet, "/files/content", pathQuery(realHome + "/../../" + second + "/home/secret.txt"), ""},
		{"read the other sandbox by its path", http.MethodGet, "/files/content", pathQuery(otherSecret), ""},
		{"head of the database", http.MethodHead, "/files/content", pathQuery("/home/user/database-link"), ""},
		{"list the data dir by a link", http.MethodGet, "/files", pathQuery("/home/user/data-link"), ""},
		{"list the data dir with dot-dot", http.MethodGet, "/files", pathQuery(realHome + "/../../.."), ""},
		{"list the sandboxes", http.MethodGet, "/files", pathQuery(sandboxesRoot(dataDir)), ""},
		{"list the home of the other sandbox", http.MethodGet, "/files", pathQuery("/home/user/other-home-link"), ""},
		{"write the database by a link", http.MethodPut, "/files", pathQuery("/home/user/database-link"), "changed"},
		{"write the other sandbox by a link", http.MethodPut, "/files", pathQuery("/home/user/other-link"), "changed"},
		{"write the data dir by a link", http.MethodPut, "/files", pathQuery("/home/user/data-link/new.txt"), "new"},
		{"write the data dir with dot-dot", http.MethodPut, "/files", pathQuery(realHome + "/../../../new.txt"), "new"},
		{"write the other home by a link", http.MethodPut, "/files", pathQuery("/home/user/other-home-link/new.txt"), "new"},
		{"append to the database", http.MethodPost, "/files", pathQuery("/home/user/database-link"), "more"},
		{"delete the database", http.MethodDelete, "/files", pathQuery(database), ""},
		{"delete the other secret", http.MethodDelete, "/files", pathQuery("/home/user/other-home-link/secret.txt"), ""},
		{"make a directory in the data dir", http.MethodPost, "/mkdir", pathQuery("/home/user/data-link/new"), ""},
		{"unpack an archive into the data dir", http.MethodPost, "/files/archive", pathQuery("/home/user/data-link/unpacked"), ""},
		{"copy the database into the home", http.MethodPost, "/files/copy", nil, jsonBody(database, "/home/user/copied.db")},
		{"copy the database by a link", http.MethodPost, "/files/copy", nil, jsonBody("/home/user/database-link", "/home/user/copied.db")},
		{"copy a file out of the home", http.MethodPost, "/files/copy", nil, jsonBody("/home/user/inside.txt", dataDir+"/copied.txt")},
		{"move the other secret into the home", http.MethodPost, "/files/move", nil, jsonBody(otherSecret, "/home/user/moved.txt")},
		{"move a file out of the home", http.MethodPost, "/files/move", nil, jsonBody("/home/user/inside.txt", dataDir+"/moved.txt")},
	}
	dataNames := directoryNames(t, dataDir)
	otherNames := directoryNames(t, real.home(second))
	for _, tc := range requests {
		t.Run(tc.name, func(t *testing.T) {
			status, body := real.file(t, first, tc.method, tc.target, tc.query, tc.body)
			if status != http.StatusForbidden {
				t.Errorf("status %d, want 403. Body: %s", status, body)
			}
			if tc.method != http.MethodHead {
				var answer struct {
					Error string `json:"error"`
					Code  int    `json:"code"`
				}
				if err := json.Unmarshal([]byte(body), &answer); err != nil || answer.Code != http.StatusForbidden || answer.Error == "" {
					t.Errorf("the body is not the error format with code 403: %s", body)
				}
			}
			for _, secret := range []string{databaseSecret, "other-secret", "outside-secret"} {
				if strings.Contains(body, secret) {
					t.Errorf("the answer holds %q", secret)
				}
			}
		})
	}

	// stat reads no data, and Landlock does not deny it. It must not show
	// content, and what is outside must be as it was.
	if got := readFile(t, database); got != databaseSecret {
		t.Errorf("the database changed to %q", got)
	}
	if got := readFile(t, otherSecret); got != "other-secret" {
		t.Errorf("the file of the other sandbox changed to %q", got)
	}
	if got := readFile(t, outside); got != "outside-secret" {
		t.Errorf("the host file changed to %q", got)
	}
	if names := directoryNames(t, dataDir); !slices.Equal(names, dataNames) {
		t.Errorf("the data dir holds %v, was %v", names, dataNames)
	}
	if names := directoryNames(t, real.home(second)); !slices.Equal(names, otherNames) {
		t.Errorf("the home of the other sandbox holds %v, was %v", names, otherNames)
	}
	for _, name := range []string{"copied.db", "moved.txt"} {
		if _, err := os.Lstat(filepath.Join(realHome, name)); err == nil {
			t.Errorf("%s is in the home of the sandbox", name)
		}
	}
	if got := readFile(t, filepath.Join(realHome, "inside.txt")); got != "inside\n" {
		t.Errorf("the file of the sandbox changed to %q", got)
	}
}

// TestRealSandboxDaemonCrashIsReported covers a daemon that a signal ends:
// the next wake is a recovery, the files stay, and no process is left.
func TestRealSandboxDaemonCrashIsReported(t *testing.T) {
	real := newRealRuntime(t, nil)
	id := real.create(t, runnerruntime.EgressNone)
	marker := sandlocktest.NewMarker("crash")
	started := real.exec(t, id, `echo kept > ~/kept.txt
setsid $PROBE hold "$MARKER" ~/ready >/dev/null 2>&1 &
`+sandlocktest.WaitForFiles("$HOME/ready")+`echo started`,
		map[string]string{"PROBE": real.tools.Probe, "MARKER": marker})
	if started.output != "started\n" {
		t.Fatalf("exit code %d, output %q", started.exitCode, started.output)
	}

	if err := syscall.Kill(real.daemonProcessID(t, id), syscall.SIGKILL); err != nil {
		t.Fatalf("kill the daemon: %v", err)
	}
	real.waitNotRunning(t, id)
	// The processes that the daemon started end with it.
	if err := sandlocktest.WaitGone(marker, processWait); err != nil {
		t.Errorf("after the crash: %v", err)
	}

	wake, err := real.EnsureSandboxRunning(t.Context(), id)
	if err != nil || !wake.Recovered {
		t.Fatalf("first wake after the crash: recovered %v, error %v", wake.Recovered, err)
	}
	wake, err = real.EnsureSandboxRunning(t.Context(), id)
	if err != nil || wake.Recovered {
		t.Fatalf("second wake after the crash: recovered %v, error %v", wake.Recovered, err)
	}
	if got := real.exec(t, id, "cat ~/kept.txt", nil); got.output != "kept\n" {
		t.Errorf("after the recovery the command reads %q", got.output)
	}
}

// TestRealSandboxDeleteWithLockedDirectories covers a sandbox that took the
// permissions off its own directories.
func TestRealSandboxDeleteWithLockedDirectories(t *testing.T) {
	real := newRealRuntime(t, nil)
	id := real.create(t, runnerruntime.EgressNone)
	locked := real.exec(t, id, `mkdir -p ~/locked/inner "$TMPDIR/locked/inner" && echo x > ~/locked/inner/file && chmod 000 ~/locked/inner ~/locked "$TMPDIR/locked" && chmod 000 ~ && echo locked`, nil)
	if locked.output != "locked\n" {
		t.Fatalf("exit code %d, output %q", locked.exitCode, locked.output)
	}
	if err := real.DeleteSandbox(t.Context(), id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Lstat(sandboxDirectory(real.config.DataDir, id)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the directory of the sandbox is still there: %v", err)
	}
}
