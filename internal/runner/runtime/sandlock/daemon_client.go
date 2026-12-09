// This file connects the runner to the daemon of a sandbox over its Unix
// socket, and waits for a new daemon to serve.

package sandlock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	runnerruntime "github.com/mixaill76/n8n-sandlock-service/internal/runner/runtime"
)

const (
	// daemonHostSuffix makes the host name of a daemon URL from a sandbox ID.
	// No DNS name ends like this; the dialer of the runtime resolves it.
	daemonHostSuffix = ".sandbox"

	daemonReadyTimeout = 60 * time.Second
	daemonPollInterval = 100 * time.Millisecond
)

var (
	errDaemonExited = errors.New("the sandbox daemon exited before it was ready")
	// errForeignListener is returned when the socket of a sandbox does not
	// lead to the daemon the runtime started.
	errForeignListener = errors.New("the daemon socket is not served by the daemon of the sandbox")
)

func daemonURL(sandboxID string) string {
	return "http://" + sandboxID + daemonHostSuffix
}

// dialDaemon is the DialContext of the HTTP clients that talk to daemons. It
// connects to the socket of the sandbox the address names.
//
// The sandbox can write the directory of the socket. It could replace the
// socket with a link to the socket of another sandbox, and requests for the
// one sandbox would then run in the other. So the connection is used only if
// the process that listens is the daemon the runtime started.
func (r *Runtime) dialDaemon(ctx context.Context, _, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	sandboxID, found := strings.CutSuffix(host, daemonHostSuffix)
	if !found || !validSandboxID(sandboxID) {
		return nil, fmt.Errorf("%q is not a sandbox daemon address", address)
	}
	r.mutex.Lock()
	var daemonProcessID int
	var token string
	if managed, exists := r.sandboxesByID[sandboxID]; exists && managed.process != nil {
		daemonProcessID, token = managed.process.ProcessID(), managed.token
	}
	r.mutex.Unlock()
	if daemonProcessID <= 0 {
		return nil, runnerruntime.ErrSandboxNotRunning
	}

	var dialer net.Dialer
	connection, err := dialer.DialContext(ctx, "unix", socketPath(sandboxDirectory(r.config.DataDir, sandboxID)))
	if err != nil {
		return nil, err
	}
	listenerProcessID, err := r.peerProcessID(connection)
	if err != nil || listenerProcessID != daemonProcessID {
		_ = connection.Close()
		slog.Warn("refused a daemon socket with a foreign listener",
			"sandbox_id", sandboxID, "daemon_pid", daemonProcessID, "listener_pid", listenerProcessID, "error", err)
		return nil, errForeignListener
	}
	// The daemon serves a connection only after it got its token. A daemon
	// of another sandbox has another token.
	if _, err := io.WriteString(connection, token+"\n"); err != nil {
		_ = connection.Close()
		return nil, fmt.Errorf("send daemon token: %w", err)
	}
	return connection, nil
}

// localAddresses returns the addresses of the network interfaces of the
// service.
func localAddresses() []netip.Addr {
	interfaceAddresses, err := net.InterfaceAddrs()
	if err != nil {
		slog.Warn("list the network interfaces of the service", "error", err)
		return nil
	}
	var addresses []netip.Addr
	for _, interfaceAddress := range interfaceAddresses {
		network, ok := interfaceAddress.(*net.IPNet)
		if !ok {
			continue
		}
		if address, ok := netip.AddrFromSlice(network.IP); ok {
			addresses = append(addresses, address.Unmap().WithZone(""))
		}
	}
	return addresses
}

// serviceDenyRules returns deny rules for the ports of the service on its
// own addresses. The loopback and private ranges are denied by default, but
// the operator can open them, and the service can have a public address. The
// API must stay out of reach of a sandbox in each case.
func serviceDenyRules(ports []uint16, addresses []netip.Addr) []string {
	if len(ports) == 0 {
		return nil
	}
	portList := make([]string, 0, len(ports))
	for _, port := range ports {
		portList = append(portList, strconv.Itoa(int(port)))
	}
	joined := strings.Join(portList, ",")
	rules := make([]string, 0, len(addresses))
	for _, address := range addresses {
		if address.Is6() {
			rules = append(rules, "["+address.String()+"]:"+joined)
		} else {
			rules = append(rules, address.String()+":"+joined)
		}
	}
	return rules
}

// waitForDaemon waits until the daemon of the sandbox runs a command. /healthz
// can answer a short time before commands work, so a command is the check.
// It stops when exited closes.
func (r *Runtime) waitForDaemon(ctx context.Context, sandboxID string, exited <-chan struct{}) error {
	client := &http.Client{
		Transport:     &http.Transport{DialContext: r.dialDaemon, DisableKeepAlives: true},
		Timeout:       5 * time.Second,
		CheckRedirect: runnerruntime.RefuseRedirect,
	}
	defer client.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(ctx, daemonReadyTimeout)
	defer cancel()
	ticker := time.NewTicker(daemonPollInterval)
	defer ticker.Stop()
	for {
		if daemonRunsCommand(ctx, client, daemonURL(sandboxID)) {
			return nil
		}
		select {
		case <-exited:
			return errDaemonExited
		case <-ctx.Done():
			return fmt.Errorf("wait for the sandbox daemon: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func daemonRunsCommand(ctx context.Context, client *http.Client, baseURL string) bool {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/executions",
		strings.NewReader(`{"command":"true","timeout_ms":5000}`))
	if err != nil {
		slog.Warn("build daemon readiness request", "error", err)
		return false
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64<<10)) // 64 KiB
	if err != nil || response.StatusCode != http.StatusOK {
		return false
	}
	// The daemon streams NDJSON events. The last one tells the exit code.
	return bytes.Contains(body, []byte(`"type":"exit"`)) && bytes.Contains(body, []byte(`"exit_code":0`))
}
