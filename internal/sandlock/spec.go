// Package sandlock confines a sandbox process tree with sandlock: Landlock
// for the file system, signals and abstract sockets, and a seccomp supervisor
// for the network, /proc and resource limits. It makes no namespaces.
//
// The code that starts a process needs cgo and libsandlock_ffi.so, so it
// builds only with the "sandlock" tag (start_enabled.go). Without the tag,
// start_disabled.go reports sandlock as unavailable. The policy code in this
// file and in policy.go has no such dependency.
//
// Do not call the top-level Confine function of the sandlock library: it
// fails on every host where it was tried. Use Sandbox.Popen only.
package sandlock

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ErrUnavailable is returned when the binary has no sandlock support or the
// host cannot confine a process.
var ErrUnavailable = errors.New("sandlock is not available")

// MinLandlockABI is the Landlock ABI that scopes signals and abstract Unix
// sockets. Without it one sandbox could signal another, because all
// sandboxes have the same user.
const MinLandlockABI = 6

// Spec is the full policy of one sandbox.
type Spec struct {
	// Name is the sandlock name and the host name the sandbox sees.
	Name string
	// ReadablePaths can be read and executed.
	ReadablePaths []string
	// WritablePaths can be read and written.
	WritablePaths []string
	// WorkingDirectory is where the first process starts.
	WorkingDirectory string
	// Environment is the complete environment. Nothing is inherited.
	Environment map[string]string

	NetAllow     []string
	NetDeny      []string
	NetAllowBind []string

	// MaxMemory is a size such as "512M". Empty means no limit.
	MaxMemory string
	// MaxProcesses is the most processes at one time. 0 means no limit.
	MaxProcesses uint32
	// MaxCPUPercent is a percentage of one core, 1 to 100. 0 means no limit.
	MaxCPUPercent uint8
	// CPUCores pins the sandbox to these cores. Empty means no pinning.
	CPUCores []uint32
	// ReportedCPUs is the processor count the sandbox sees. 0 means the real
	// count.
	ReportedCPUs uint32
}

// Process is a running sandbox.
type Process interface {
	// Wait blocks until the first process of the sandbox exits and returns
	// how it ended. Call it one time.
	Wait() (Exit, error)
	// Kill ends the sandbox. It is safe to call after the sandbox ended.
	Kill() error
	// ProcessID returns the ID of the first process of the sandbox.
	ProcessID() int
}

// Exit tells how a sandbox ended.
type Exit struct {
	// Code is the exit code, or -1 when a signal ended the process.
	Code int
	// Signal is the signal number, or 0 when the process exited by itself.
	Signal int
}

// extraDenySyscalls returns the system calls to block on top of the sandlock
// defaults. Pinning limits nothing if the sandbox can change its affinity,
// and sandlock does not filter that call itself.
func (s Spec) extraDenySyscalls() []string {
	if len(s.CPUCores) == 0 {
		return nil
	}
	return []string{"sched_setaffinity"}
}

// SystemReadablePaths returns the read-only paths every sandbox gets: the
// system binaries and libraries, the parts of /etc that programs need, and
// /proc, which the sandlock supervisor filters. Paths that do not exist are
// left out.
func SystemReadablePaths() []string {
	candidates := []string{
		"/usr", "/bin", "/sbin", "/lib", "/lib64",
		"/etc/ssl",
		"/etc/ca-certificates",
		"/etc/resolv.conf",
		"/etc/hosts",
		"/etc/nsswitch.conf",
		"/etc/passwd",
		"/etc/group",
		"/etc/localtime",
		"/etc/timezone",
		"/etc/debian_version",
		"/etc/mime.types",
		"/etc/services",
		"/etc/protocols",
		"/etc/ld.so.cache",
		"/etc/ld.so.conf",
		"/etc/ld.so.conf.d",
		"/etc/os-release",
		"/etc/gai.conf",
		"/etc/host.conf",
		// Debian keeps the links of python3 and similar commands here. Their
		// targets are outside /usr.
		"/etc/alternatives",
	}
	// Debian links the site configuration of Python from /usr/lib to here.
	if pythonDirectories, err := filepath.Glob("/etc/python3*"); err == nil {
		candidates = append(candidates, pythonDirectories...)
	}
	var paths []string
	for _, candidate := range candidates {
		if _, err := os.Lstat(candidate); err == nil {
			paths = append(paths, candidate)
		}
	}
	return append(paths, "/proc")
}

// DeviceNodes returns the device nodes every sandbox gets. They are granted
// one by one: a grant on /dev would show the full /dev of the host. They need
// a write grant, because programs open them for reading and writing.
//
// /dev/tty is not in the list: it is the terminal of the service when the
// service has one. /dev/ptmx is not either: it is of no use without /dev/pts.
func DeviceNodes() []string {
	var nodes []string
	for _, node := range []string{"/dev/null", "/dev/zero", "/dev/urandom", "/dev/random"} {
		if _, err := os.Lstat(node); err == nil {
			nodes = append(nodes, node)
		}
	}
	return nodes
}

// PathWithin reports whether path is root or is below it.
func PathWithin(path, root string) bool {
	relative, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return false
	}
	relative = filepath.ToSlash(relative)
	return relative != ".." && !strings.HasPrefix(relative, "../")
}

// FormatMemoryMB returns megabytes as a sandlock size. 0 gives no limit.
func FormatMemoryMB(megabytes int64) string {
	if megabytes <= 0 {
		return ""
	}
	return strconv.FormatInt(megabytes, 10) + "M"
}
