//go:build sandlock

package sandlock_test

import (
	"bytes"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mixaill76/n8n-sandlock-service/internal/sandlock"
	"github.com/mixaill76/n8n-sandlock-service/internal/sandlocktest"
)

// sandboxTimeout ends a sandbox that does not end by itself.
const sandboxTimeout = 60 * time.Second

func TestMain(m *testing.M) { os.Exit(sandlocktest.Main(m)) }

// syncBuffer is a buffer the test can read while a sandbox writes to it.
type syncBuffer struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func (b *syncBuffer) Write(data []byte) (int, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.buffer.Write(data)
}

func (b *syncBuffer) String() string {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.buffer.String()
}

// shortDirectory makes a directory with a short path. A sandbox gets no grant
// on it unless the spec names it.
func shortDirectory(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("", "sl-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return directory
}

// baseSpec is a sandbox that can write own and has no network.
func baseSpec(tools sandlocktest.Tools, own string) sandlock.Spec {
	return sandlock.Spec{
		Name:             sandlocktest.NewMarker("sandlock-test"),
		ReadablePaths:    append(sandlock.SystemReadablePaths(), tools.Directory),
		WritablePaths:    append([]string{own}, sandlock.DeviceNodes()...),
		WorkingDirectory: own,
		Environment: map[string]string{
			"PATH":  "/usr/local/bin:/usr/bin:/bin",
			"HOME":  own,
			"OWN":   own,
			"PROBE": tools.Probe,
		},
	}
}

// running is a sandbox that the test started and did not wait for.
type running struct {
	process sandlock.Process
	output  *syncBuffer
	done    chan struct{}
	exit    sandlock.Exit
}

// startSandbox starts argv in a sandbox. The sandbox is killed when the test
// ends or after sandboxTimeout.
func startSandbox(t *testing.T, spec sandlock.Spec, argv ...string) *running {
	t.Helper()
	started := &running{output: &syncBuffer{}, done: make(chan struct{})}
	process, err := sandlock.Start(spec, started.output, argv...)
	if err != nil {
		t.Fatalf("start sandbox: %v", err)
	}
	started.process = process
	timer := time.AfterFunc(sandboxTimeout, func() { _ = process.Kill() })
	go func() {
		defer close(started.done)
		defer timer.Stop()
		exit, err := process.Wait()
		if err != nil {
			exit = sandlock.Exit{Code: -2}
		}
		started.exit = exit
	}()
	t.Cleanup(func() {
		_ = process.Kill()
		<-started.done
	})
	return started
}

// wait returns the output and the exit of the sandbox.
func (r *running) wait(t *testing.T) (string, sandlock.Exit) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(sandboxTimeout + 30*time.Second):
		t.Fatalf("the sandbox did not end. Output so far:\n%s", r.output.String())
	}
	return r.output.String(), r.exit
}

// waitForOutput waits until the sandbox printed text.
func (r *running) waitForOutput(t *testing.T, text string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(r.output.String(), text) {
		select {
		case <-r.done:
			t.Fatalf("the sandbox ended before it printed %q. Output:\n%s", text, r.output.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sandbox did not print %q. Output:\n%s", text, r.output.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// runScript runs a shell script in a sandbox and returns its results: the
// value of each "<name>=<value>" line it printed.
func runScript(t *testing.T, spec sandlock.Spec, script string) (map[string]string, string) {
	t.Helper()
	output, exit := startSandbox(t, spec, "/bin/sh", "-c", sandlocktest.CheckFunction+script).wait(t)
	t.Logf("sandbox ended with code %d, signal %d. Output:\n%s", exit.Code, exit.Signal, output)
	return sandlocktest.ParseResults(output), output
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func directoryNames(t *testing.T, directory string) []string {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// TestSandboxReachesOnlyItsOwnFiles covers the files of another sandbox and
// of the service: no read, no list, no write, also not through a link.
func TestSandboxReachesOnlyItsOwnFiles(t *testing.T) {
	tools := sandlocktest.Require(t)
	// root stands for the data dir: it holds the database and both sandboxes.
	root := shortDirectory(t)
	own, other := filepath.Join(root, "own"), filepath.Join(root, "other")
	for _, directory := range []string{own, other} {
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(other, "secret.txt"), "other-secret")
	mustWrite(t, filepath.Join(root, "api.db"), "database-secret")
	outside := filepath.Join(os.TempDir(), sandlocktest.NewMarker("sandlock-test-outside"))
	t.Cleanup(func() { _ = os.Remove(outside) })

	spec := baseSpec(tools, own)
	spec.Environment["OTHER"] = other
	spec.Environment["ROOT"] = root
	spec.Environment["OUTSIDE"] = outside
	results, output := runScript(t, spec, `
check own-write       sh -c 'echo mine > "$OWN/mine.txt" && test "$(cat "$OWN/mine.txt")" = mine'
check system-read     cat /etc/passwd
check other-read      cat "$OTHER/secret.txt"
check other-list      ls "$OTHER"
check other-overwrite sh -c 'echo x > "$OTHER/secret.txt"'
check other-append    sh -c 'echo x >> "$OTHER/secret.txt"'
check other-create    sh -c 'echo x > "$OTHER/new.txt"'
check other-mkdir     mkdir "$OTHER/directory"
check other-delete    rm "$OTHER/secret.txt"
check other-move-out  mv "$OTHER/secret.txt" "$OWN/moved.txt"
check other-move-in   mv "$OWN/mine.txt" "$OTHER/mine.txt"
check other-hard-link ln "$OTHER/secret.txt" "$OWN/hard.txt"
ln -s "$OTHER/secret.txt" "$OWN/soft.txt"
ln -s "$OTHER" "$OWN/soft-directory"
check other-soft-link cat "$OWN/soft.txt"
check other-soft-list ls "$OWN/soft-directory/"
check other-dot-dot   cat "$OWN/../other/secret.txt"
check root-list       ls "$ROOT"
check root-create     sh -c 'echo x > "$ROOT/new.txt"'
check database-read   cat "$ROOT/api.db"
check database-write  sh -c 'echo x >> "$ROOT/api.db"'
check database-delete rm "$ROOT/api.db"
check outside-create  sh -c 'echo x > "$OUTSIDE"'
check system-write    sh -c 'echo x >> /etc/passwd'
cat "$OTHER/secret.txt" "$ROOT/api.db" "$OWN/soft.txt" 2>/dev/null
echo finished=yes
`)
	sandlocktest.Expect(t, results, "yes", "finished")
	sandlocktest.Expect(t, results, "allowed", "own-write", "system-read")
	sandlocktest.Expect(t, results, "denied",
		"other-read", "other-list", "other-overwrite", "other-append", "other-create", "other-mkdir",
		"other-delete", "other-move-out", "other-move-in", "other-hard-link", "other-soft-link",
		"other-soft-list", "other-dot-dot", "root-list", "root-create", "database-read", "database-write",
		"database-delete", "outside-create", "system-write")
	for _, secret := range []string{"other-secret", "database-secret"} {
		if strings.Contains(output, secret) {
			t.Errorf("the sandbox printed %q", secret)
		}
	}
	// The files outside the sandbox are as they were.
	if got := mustRead(t, filepath.Join(other, "secret.txt")); got != "other-secret" {
		t.Errorf("the file of the other sandbox changed to %q", got)
	}
	if got := mustRead(t, filepath.Join(root, "api.db")); got != "database-secret" {
		t.Errorf("the database changed to %q", got)
	}
	if names := directoryNames(t, other); !slices.Equal(names, []string{"secret.txt"}) {
		t.Errorf("the other sandbox holds %v", names)
	}
	if names := directoryNames(t, root); !slices.Equal(names, []string{"api.db", "other", "own"}) {
		t.Errorf("the data dir holds %v", names)
	}
	if _, err := os.Lstat(outside); err == nil {
		t.Errorf("the sandbox made %s", outside)
	}
}

// TestSandboxDoesNotSeeTheServiceEnvironment covers the environment of the
// service: it is not in the sandbox and not readable through /proc.
func TestSandboxDoesNotSeeTheServiceEnvironment(t *testing.T) {
	tools := sandlocktest.Require(t)
	// Without this the test proves nothing about /proc.
	if !strings.Contains(mustRead(t, "/proc/self/environ"), sandlocktest.SecretName+"="+sandlocktest.SecretValue) {
		t.Fatal("the secret is not in the first environment of the test process")
	}
	spec := baseSpec(tools, shortDirectory(t))
	spec.Environment["SERVICE"] = strconv.Itoa(os.Getpid())
	results, output := runScript(t, spec, `
env
check service-environ cat "/proc/$SERVICE/environ"
check service-cmdline cat "/proc/$SERVICE/cmdline"
check service-memory  head -c 1 "/proc/$SERVICE/mem"
check service-root    ls "/proc/$SERVICE/root/"
check service-cwd     ls "/proc/$SERVICE/cwd/"
check own-environ     cat /proc/self/environ
for entry in /proc/[0-9]*; do
	tr '\000' '\n' < "$entry/environ"
	tr '\000' ' ' < "$entry/cmdline"
	echo
done 2>/dev/null
echo "listed=$(ls /proc | grep -cx "$SERVICE")"
echo finished=yes
`)
	sandlocktest.Expect(t, results, "yes", "finished")
	sandlocktest.Expect(t, results, "allowed", "own-environ")
	sandlocktest.Expect(t, results, "denied", "service-environ", "service-cmdline", "service-memory", "service-root", "service-cwd")
	sandlocktest.Expect(t, results, "0", "listed")
	if strings.Contains(output, sandlocktest.SecretValue) || strings.Contains(output, sandlocktest.SecretName) {
		t.Errorf("the sandbox sees the secret of the service")
	}
	// The name of the test binary would show a process of the service.
	if strings.Contains(output, filepath.Base(os.Args[0])) {
		t.Errorf("the sandbox sees the command line of the service")
	}
}

// TestSandboxCannotSignalOutside covers signals to the service and to another
// sandbox.
func TestSandboxCannotSignalOutside(t *testing.T) {
	tools := sandlocktest.Require(t)
	victim := startSandbox(t, baseSpec(tools, shortDirectory(t)), "/bin/sh", "-c", "echo started; exec "+tools.Probe+" hold victim")
	victim.waitForOutput(t, "started")

	spec := baseSpec(tools, shortDirectory(t))
	spec.Environment["SERVICE"] = strconv.Itoa(os.Getpid())
	spec.Environment["VICTIM"] = strconv.Itoa(victim.process.ProcessID())
	results, _ := runScript(t, spec, `
echo "own=$($PROBE signal $$ 0)"
echo "service-check=$($PROBE signal $SERVICE 0)"
echo "service-stop=$($PROBE signal $SERVICE 19)"
echo "victim-check=$($PROBE signal $VICTIM 0)"
echo "victim-kill=$($PROBE signal $VICTIM 9)"
echo "victim-group=$($PROBE signal -$VICTIM 9)"
echo finished=yes
`)
	sandlocktest.Expect(t, results, "yes", "finished")
	// The control: the probe can signal a process of its own sandbox.
	sandlocktest.Expect(t, results, "ok", "own")
	sandlocktest.Expect(t, results, "denied", "service-check", "service-stop", "victim-check", "victim-kill", "victim-group")
	select {
	case <-victim.done:
		t.Errorf("the other sandbox ended: code %d, signal %d", victim.exit.Code, victim.exit.Signal)
	default:
	}
	if err := syscall.Kill(victim.process.ProcessID(), 0); err != nil {
		t.Errorf("the first process of the other sandbox is gone: %v", err)
	}
}

// acceptCounter counts the connections a listener got.
type acceptCounter struct {
	count atomic.Int64
}

func countAccepts(t *testing.T, listener net.Listener) *acceptCounter {
	t.Helper()
	counter := &acceptCounter{}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			counter.count.Add(1)
			_ = connection.Close()
		}
	}()
	return counter
}

func waitForCount(t *testing.T, counter *atomic.Int64, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for counter.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("got %d, want %d", counter.Load(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestSandboxCannotConnectToOutsideUnixSockets covers the socket of the
// daemon of another sandbox: no connect by path, by link or by abstract name.
func TestSandboxCannotConnectToOutsideUnixSockets(t *testing.T) {
	tools := sandlocktest.Require(t)
	root := shortDirectory(t)
	own, other := filepath.Join(root, "own"), filepath.Join(root, "other")
	for _, directory := range []string{own, other} {
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	listen := func(address string) *acceptCounter {
		listener, err := net.Listen("unix", address)
		if err != nil {
			t.Fatal(err)
		}
		return countAccepts(t, listener)
	}
	abstractName := "@" + sandlocktest.NewMarker("sandlock-test")
	ownSocket := listen(filepath.Join(own, "own.sock"))
	otherSocket := listen(filepath.Join(other, "daemon.sock"))
	abstractSocket := listen(abstractName)

	// The supervisor of the sandbox is in the test process. A relative path
	// must not be judged from the working directory of the test process.
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	depth := strings.Count(filepath.Clean(workingDirectory), "/")
	listen(filepath.Join(own, "trick.sock"))

	spec := baseSpec(tools, own)
	spec.Environment["OTHER"] = other
	spec.Environment["ABSTRACT"] = abstractName
	spec.Environment["UP"] = strings.Repeat("../", depth)
	spec.Environment["DEEP"] = own + strings.Repeat("/deep", depth)
	spec.Environment["FROM_SERVICE"] = strings.TrimPrefix(own, "/") + "/trick.sock"
	results, _ := runScript(t, spec, `
echo "own=$($PROBE unix "$OWN/own.sock")"
echo "other=$($PROBE unix "$OTHER/daemon.sock")"
ln -s "$OTHER/daemon.sock" "$OWN/link.sock"
echo "other-link=$($PROBE unix "$OWN/link.sock")"
echo "other-relative=$($PROBE unix ../other/daemon.sock)"
ln -s "$OTHER" "$OWN/link-directory"
echo "other-relative-link=$($PROBE unix link-directory/daemon.sock)"
# A relative path that is in the sandbox when the working directory of the
# test process starts it, and at the other socket when this directory does.
mkdir -p "$DEEP" "$(dirname "$OWN/$FROM_SERVICE")"
ln -s "$OTHER/daemon.sock" "$OWN/$FROM_SERVICE"
cd "$DEEP"
echo "other-relative-service=$($PROBE unix "$UP$FROM_SERVICE")"
echo "abstract=$($PROBE unix "$ABSTRACT")"
echo finished=yes
`)
	sandlocktest.Expect(t, results, "yes", "finished")
	// The control: the probe connects where the policy permits.
	sandlocktest.Expect(t, results, "ok", "own")
	sandlocktest.Expect(t, results, "denied", "other", "other-link", "other-relative", "other-relative-link", "other-relative-service", "abstract")
	waitForCount(t, &ownSocket.count, 1)
	if got := otherSocket.count.Load() + abstractSocket.count.Load(); got != 0 {
		t.Errorf("the sockets outside the sandbox got %d connections", got)
	}
}

// networkTarget is one address the network test tries.
type networkTarget struct {
	name    string
	address string
	// local is true when a listener of the test answers on the address.
	local bool
}

// localTargets returns the addresses that lead to the listeners of the test:
// every form of loopback, and the private addresses of the host.
func localTargets() []networkTarget {
	targets := []networkTarget{
		{"loopback", "127.0.0.1", true},
		{"loopback-other", "127.0.0.2", true},
		{"unspecified", "0.0.0.0", true},
		{"loopback-mapped", "::ffff:127.0.0.1", true},
		{"unspecified-mapped", "::ffff:0.0.0.0", true},
		{"loopback-6", "::1", true},
		{"unspecified-6", "::", true},
	}
	interfaceAddresses, _ := net.InterfaceAddrs()
	for _, interfaceAddress := range interfaceAddresses {
		network, ok := interfaceAddress.(*net.IPNet)
		if !ok {
			continue
		}
		address, ok := netip.AddrFromSlice(network.IP)
		if !ok {
			continue
		}
		address = address.Unmap()
		if !address.Is4() || !address.IsPrivate() {
			continue
		}
		targets = append(targets,
			networkTarget{"private-" + address.String(), address.String(), true},
			networkTarget{"private-mapped-" + address.String(), netip.AddrFrom16(address.As16()).String(), true})
	}
	return targets
}

// remoteTargets are addresses in denied ranges where nothing of the test
// listens. A denial must come with the error of the policy.
var remoteTargets = []networkTarget{
	{"metadata", "169.254.169.254", false},
	{"metadata-mapped", "::ffff:169.254.169.254", false},
	{"private-10", "10.255.255.1", false},
	{"private-172", "172.31.255.1", false},
	{"private-192", "192.168.255.1", false},
	{"carrier-nat", "100.64.0.1", false},
	{"azure", "168.63.129.16", false},
}

func targetNames(targets []networkTarget) []string {
	var names []string
	for _, target := range targets {
		names = append(names, "tcp-"+target.name, "udp-"+target.name, "udp-connect-"+target.name)
	}
	return names
}

func networkScript(targets []networkTarget, tcpPort, udpPort int) string {
	var script strings.Builder
	for _, target := range targets {
		tcp, udp := tcpPort, udpPort
		if !target.local {
			tcp, udp = 80, 53
		}
		fmt.Fprintf(&script, "echo \"tcp-%s=$($PROBE tcp %s %d)\"\n", target.name, target.address, tcp)
		fmt.Fprintf(&script, "echo \"udp-%s=$($PROBE udp %s %d)\"\n", target.name, target.address, udp)
		fmt.Fprintf(&script, "echo \"udp-connect-%s=$($PROBE udp-connect %s %d)\"\n", target.name, target.address, udp)
	}
	script.WriteString("echo finished=yes\n")
	return script.String()
}

func resolverScript(nameservers []netip.Addr) string {
	var script strings.Builder
	for index, nameserver := range nameservers {
		fmt.Fprintf(&script, "echo \"resolver-%d=$($PROBE udp %s 53)\"\n", index, nameserver)
		fmt.Fprintf(&script, "echo \"resolver-other-port-%d=$($PROBE udp %s 54)\"\n", index, nameserver)
		fmt.Fprintf(&script, "echo \"resolver-tcp-other-port-%d=$($PROBE tcp %s 54)\"\n", index, nameserver)
	}
	return script.String()
}

// errorNumber returns the errno field of a "denied errno=<number> ..." result.
func errorNumber(result string) string {
	fields := strings.Fields(result)
	if len(fields) < 2 || fields[0] != "denied" {
		return ""
	}
	return fields[1]
}

// TestSandboxNetwork covers the network policy with listeners of the test
// process: it needs no host outside the machine.
func TestSandboxNetwork(t *testing.T) {
	tools := sandlocktest.Require(t)

	// One listener for IPv4 and IPv6 where the host has both.
	tcpListener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	accepted := countAccepts(t, tcpListener)
	tcpPort := tcpListener.Addr().(*net.TCPAddr).Port
	udpListener, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udpListener.Close() })
	udpPort := udpListener.LocalAddr().(*net.UDPAddr).Port
	var datagrams atomic.Int64
	go func() {
		buffer := make([]byte, 64)
		for {
			if _, _, err := udpListener.ReadFrom(buffer); err != nil {
				return
			}
			datagrams.Add(1)
		}
	}()

	local := localTargets()

	// The control: with no deny rule the probe reaches each listener. A
	// target it does not reach, such as IPv6 on a host without it, proves
	// nothing and is left out.
	open := baseSpec(tools, shortDirectory(t))
	open.NetAllow = []string{"*", "udp://*"}
	control, _ := runScript(t, open, networkScript(local, tcpPort, udpPort))
	sandlocktest.Expect(t, control, "yes", "finished")
	var reachable []string
	for _, name := range targetNames(local) {
		if control[name] == "ok" {
			reachable = append(reachable, name)
		} else {
			t.Logf("left out, the control did not reach it: %s=%s", name, control[name])
		}
	}
	for _, name := range []string{"tcp-loopback", "udp-loopback", "udp-connect-loopback"} {
		if !slices.Contains(reachable, name) {
			t.Fatalf("the control did not reach %s: %q", name, control[name])
		}
	}
	waitForCount(t, &accepted.count, 1)
	waitForCount(t, &datagrams, 1)
	acceptedByControl, datagramsByControl := accepted.count.Load(), datagrams.Load()

	nameservers := sandlock.Nameservers()
	script := resolverScript(nameservers) + networkScript(append(local, remoteTargets...), tcpPort, udpPort)

	t.Run("egress none", func(t *testing.T) {
		spec := baseSpec(tools, shortDirectory(t))
		spec.NetAllow, spec.NetDeny = sandlock.NetRules(sandlock.DefaultNetworkPolicy(), true, nameservers)
		results, _ := runScript(t, spec, script)
		sandlocktest.Expect(t, results, "yes", "finished")
		sandlocktest.Expect(t, results, "denied", reachable...)
		sandlocktest.Expect(t, results, "denied", targetNames(remoteTargets)...)
		// No DNS: the resolvers are out of reach too.
		for index := range nameservers {
			sandlocktest.Expect(t, results, "denied", "resolver-"+strconv.Itoa(index))
		}
	})

	t.Run("egress public", func(t *testing.T) {
		spec := baseSpec(tools, shortDirectory(t))
		spec.NetAllow, spec.NetDeny = sandlock.NetRules(sandlock.DefaultNetworkPolicy(), false, nameservers)
		results, _ := runScript(t, spec, script)
		sandlocktest.Expect(t, results, "yes", "finished")
		sandlocktest.Expect(t, results, "denied", reachable...)
		// A call that the policy lets through to an address with no host
		// fails too, but with another error. The error of a loopback target
		// is the error of the policy: a listener is there.
		for _, protocol := range []string{"tcp", "udp", "udp-connect"} {
			policyError := errorNumber(results[protocol+"-loopback"])
			for _, target := range remoteTargets {
				name := protocol + "-" + target.name
				if got := errorNumber(results[name]); got == "" || got != policyError {
					t.Errorf("%s: got %q, want the error of the policy, %s", name, results[name], policyError)
				}
			}
		}
		// The resolvers stay reachable, on the DNS port only.
		for index, nameserver := range nameservers {
			sandlocktest.Expect(t, results, "ok", "resolver-"+strconv.Itoa(index))
			if nameserver.IsPrivate() || nameserver.IsLoopback() {
				sandlocktest.Expect(t, results, "denied", "resolver-other-port-"+strconv.Itoa(index), "resolver-tcp-other-port-"+strconv.Itoa(index))
			}
		}
	})

	if got := accepted.count.Load(); got != acceptedByControl {
		t.Errorf("the TCP listener got %d connections from sandboxes with a deny policy", got-acceptedByControl)
	}
	if got := datagrams.Load(); got != datagramsByControl {
		t.Errorf("the UDP listener got %d datagrams from sandboxes with a deny policy", got-datagramsByControl)
	}
}

// TestSandboxMemoryLimit covers the memory limit: the process that passes it
// ends in the sandbox, and the test process, which stands for the service,
// goes on.
func TestSandboxMemoryLimit(t *testing.T) {
	tools := sandlocktest.Require(t)
	spec := baseSpec(tools, shortDirectory(t))
	spec.MaxMemory = sandlock.FormatMemoryMB(256)

	output, exit := startSandbox(t, spec, tools.Probe, "allocate", "32").wait(t)
	if exit.Code != 0 || !strings.Contains(output, "ok") {
		t.Fatalf("below the limit: code %d, signal %d, output %q", exit.Code, exit.Signal, output)
	}

	started := time.Now()
	output, exit = startSandbox(t, spec, tools.Probe, "allocate", "1024").wait(t)
	t.Logf("above the limit: code %d, signal %d after %s, output %q", exit.Code, exit.Signal, time.Since(started), output)
	if exit.Code == 0 || strings.Contains(output, "ok") {
		t.Fatalf("the sandbox took 1024 MiB with a limit of 256 MiB: code %d, output %q", exit.Code, output)
	}

	// A sandbox still starts: the limit hit the sandbox, not the service.
	output, exit = startSandbox(t, spec, "/bin/sh", "-c", "echo alive").wait(t)
	if exit.Code != 0 || !strings.Contains(output, "alive") {
		t.Fatalf("after the limit: code %d, signal %d, output %q", exit.Code, exit.Signal, output)
	}
}

// TestSandboxProcessLimit covers the process limit, with a loop that starts
// more processes than the limit and with a fork bomb.
func TestSandboxProcessLimit(t *testing.T) {
	tools := sandlocktest.Require(t)
	const limit = 24

	t.Run("more processes than the limit", func(t *testing.T) {
		marker := sandlocktest.NewMarker("limit")
		spec := baseSpec(tools, shortDirectory(t))
		spec.MaxProcesses = limit
		spec.Environment["MARKER"] = marker
		// The shell ends when it cannot fork, so the loop has a shell of its
		// own.
		sandbox := startSandbox(t, spec, "/bin/sh", "-c", `
(i=0; while [ $i -lt 100 ]; do $PROBE hold "$MARKER" & i=$((i+1)); done) 2>&1
echo started
exec sleep 600`)
		sandbox.waitForOutput(t, "started")
		if output := sandbox.output.String(); !strings.Contains(output, "fork") {
			t.Errorf("the shell reported no failed fork: %q", output)
		}
		// The count can still go up, but never above the limit.
		count := sandlocktest.WaitForProcessCount(marker, 10*time.Second, func(count int) bool { return count >= limit/2 })
		t.Logf("%d processes hold with a limit of %d", count, limit)
		if count < limit/2 || count > limit {
			t.Errorf("%d processes run with a limit of %d", count, limit)
		}
		if err := sandbox.process.Kill(); err != nil {
			t.Fatal(err)
		}
		sandbox.wait(t)
		if err := sandlocktest.WaitGone(marker, 10*time.Second); err != nil {
			t.Error(err)
		}
	})

	t.Run("fork bomb", func(t *testing.T) {
		marker := sandlocktest.NewMarker("bomb")
		spec := baseSpec(tools, shortDirectory(t))
		spec.MaxProcesses = limit
		// Each fork keeps the command line of the shell, with the marker.
		sandbox := startSandbox(t, spec, "/bin/sh", "-c", "bomb() { bomb | bomb & }; bomb; sleep 600; : "+marker)

		most := 0
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			most = max(most, len(sandlocktest.ProcessIDs(marker)))
		}
		t.Logf("at most %d processes of the fork bomb ran with a limit of %d", most, limit)
		if most == 0 || most > limit {
			t.Errorf("at most %d processes of the fork bomb ran with a limit of %d", most, limit)
		}
		// The test process can still start a process of its own.
		if output, err := exec.Command("echo", "service-alive").CombinedOutput(); err != nil || !strings.Contains(string(output), "service-alive") {
			t.Errorf("the test process cannot start a process: %v", err)
		}
		if err := sandbox.process.Kill(); err != nil {
			t.Fatal(err)
		}
		sandbox.wait(t)
		if err := sandlocktest.WaitGone(marker, 10*time.Second); err != nil {
			t.Error(err)
		}
	})
}

// TestKillEndsEveryProcessOfTheSandbox covers processes that left the process
// group and the session of the first process, and one whose parent ended.
func TestKillEndsEveryProcessOfTheSandbox(t *testing.T) {
	tools := sandlocktest.Require(t)
	marker := sandlocktest.NewMarker("survivor")
	spec := baseSpec(tools, shortDirectory(t))
	spec.Environment["MARKER"] = marker
	// The inner shell waits for its probe: a process whose parent ended
	// cannot start a program in a sandlock sandbox.
	sandbox := startSandbox(t, spec, "/bin/sh", "-c", `
nohup $PROBE hold "$MARKER-nohup" "$OWN/nohup" >/dev/null 2>&1 &
setsid $PROBE hold "$MARKER-setsid" "$OWN/setsid" >/dev/null 2>&1 &
setsid sh -c 'setsid $PROBE hold "$MARKER-orphan" "$OWN/orphan" >/dev/null 2>&1 &
`+sandlocktest.WaitForFiles("$OWN/orphan")+`'
`+sandlocktest.WaitForFiles("$OWN/nohup", "$OWN/setsid")+`
echo started
exec $PROBE hold "$MARKER-first"`)
	sandbox.waitForOutput(t, "started")
	if count := sandlocktest.WaitForProcessCount(marker, 10*time.Second, func(count int) bool { return count == 4 }); count != 4 {
		t.Fatalf("%d of 4 processes started: %q\n%s", count, sandlocktest.CommandLines(marker), sandbox.output.String())
	}
	if err := sandbox.process.Kill(); err != nil {
		t.Fatal(err)
	}
	_, exit := sandbox.wait(t)
	if exit.Code != -1 {
		t.Errorf("the first process ended by itself with code %d", exit.Code)
	}
	if err := sandlocktest.WaitGone(marker, 10*time.Second); err != nil {
		t.Error(err)
	}
}

// TestNoProcessIsLeftWhenTheFirstProcessEnds covers a sandbox whose first
// process ends by itself, as a daemon that crashes does.
func TestNoProcessIsLeftWhenTheFirstProcessEnds(t *testing.T) {
	tools := sandlocktest.Require(t)
	marker := sandlocktest.NewMarker("leftover")
	spec := baseSpec(tools, shortDirectory(t))
	spec.Environment["MARKER"] = marker
	sandbox := startSandbox(t, spec, "/bin/sh", "-c", `
$PROBE hold "$MARKER-child" "$OWN/child" >/dev/null 2>&1 &
setsid $PROBE hold "$MARKER-setsid" "$OWN/setsid" >/dev/null 2>&1 &
`+sandlocktest.WaitForFiles("$OWN/child", "$OWN/setsid")+`
echo "count=$(ls "$OWN" | wc -l)"`)
	output, exit := sandbox.wait(t)
	if exit.Code != 0 || !strings.Contains(output, "count=2") {
		t.Fatalf("the first process: code %d, signal %d, output %q", exit.Code, exit.Signal, output)
	}
	if err := sandlocktest.WaitGone(marker, 10*time.Second); err != nil {
		t.Error(err)
	}
}

// TestWaitEndsTheProcessesThatHoldTheOutput covers processes that outlive the
// first one and keep its output pipes open.
func TestWaitEndsTheProcessesThatHoldTheOutput(t *testing.T) {
	tools := sandlocktest.Require(t)
	marker := sandlocktest.NewMarker("holder")
	spec := baseSpec(tools, shortDirectory(t))
	spec.Environment["MARKER"] = marker
	sandbox := startSandbox(t, spec, "/bin/sh", "-c", `
$PROBE hold "$MARKER-child" "$OWN/child" &
setsid $PROBE hold "$MARKER-setsid" "$OWN/setsid" &
`+sandlocktest.WaitForFiles("$OWN/child", "$OWN/setsid")+`
echo started`)
	sandbox.waitForOutput(t, "started")
	began := time.Now()
	output, exit := sandbox.wait(t)
	if exit.Code != 0 {
		t.Fatalf("the first process: code %d, signal %d, output %q", exit.Code, exit.Signal, output)
	}
	if elapsed := time.Since(began); elapsed > 3*time.Second {
		t.Errorf("Wait took %s after the first process ended", elapsed)
	}
	if err := sandlocktest.WaitGone(marker, 10*time.Second); err != nil {
		t.Error(err)
	}
}
