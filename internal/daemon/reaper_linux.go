// This file makes the daemon the parent of the processes of the sandbox
// whose own parent ended, and reaps them when they end.
//
// Without it such a process gets a parent outside the sandbox. sandlock then
// no longer handles its system calls, and it cannot start a program: each
// execve fails with EFAULT. A background job that a command leaves behind
// would stop working when the command returns.

package daemon

import (
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// reapRetryInterval is how long the reaper waits when the next ended child
// is a command that its own goroutine reaps.
const reapRetryInterval = 20 * time.Millisecond

// commandProcesses guards the start of commands against the reaper. The
// reaper must not reap a command: the goroutine that started it waits for
// its exit status.
var commandProcesses = struct {
	mutex sync.Mutex
	// byProcessID holds the commands that started and were not reaped yet.
	byProcessID map[int]*os.Process
}{byProcessID: map[int]*os.Process{}}

// startCommand starts cmd and registers it as a command. The lock is held
// over the start, so the reaper never sees a command that is not registered.
func startCommand(cmd *exec.Cmd) error {
	commandProcesses.mutex.Lock()
	defer commandProcesses.mutex.Unlock()
	if err := cmd.Start(); err != nil {
		return err
	}
	commandProcesses.byProcessID[cmd.Process.Pid] = cmd.Process
	return nil
}

// commandReaped removes a command after its goroutine reaped it. A new
// command can have the process ID of the old one by then, and it stays.
func commandReaped(process *os.Process) {
	commandProcesses.mutex.Lock()
	defer commandProcesses.mutex.Unlock()
	if commandProcesses.byProcessID[process.Pid] == process {
		delete(commandProcesses.byProcessID, process.Pid)
	}
}

// adoptOrphans makes this process the parent of every process below it
// whose parent ends, and starts the goroutine that reaps them.
func adoptOrphans() error {
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return err
	}
	childEnded := make(chan os.Signal, 1)
	signal.Notify(childEnded, syscall.SIGCHLD)
	go func() {
		for range childEnded {
			for !reapOrphans() {
				time.Sleep(reapRetryInterval)
			}
		}
	}()
	return nil
}

// reapOrphans reaps the ended children that are not commands. It returns
// false when an ended command is in the way: the kernel reports ended
// children in one order, and the command must be reaped first.
func reapOrphans() bool {
	for {
		done, blocked := reapOneOrphan()
		if done || blocked {
			return done
		}
	}
}

// reapOneOrphan looks at the next ended child. done is true when no child
// has ended. blocked is true when the child is a command.
func reapOneOrphan() (done, blocked bool) {
	commandProcesses.mutex.Lock()
	defer commandProcesses.mutex.Unlock()
	var info unix.Siginfo
	// WNOWAIT leaves the child as it is, so a command stays for its goroutine.
	err := unix.Waitid(unix.P_ALL, 0, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil)
	if errors.Is(err, unix.EINTR) {
		return false, false
	}
	processID := siginfoProcessID(&info)
	if err != nil || processID == 0 {
		return true, false
	}
	if _, isCommand := commandProcesses.byProcessID[processID]; isCommand {
		return false, true
	}
	var status unix.WaitStatus
	if _, err := unix.Wait4(processID, &status, unix.WNOHANG, nil); err != nil && !errors.Is(err, unix.EINTR) {
		slog.Warn("reap a process of the sandbox", "pid", processID, "err", err)
		return true, false
	}
	return false, false
}

// siginfoProcessID returns the si_pid field of the siginfo of an ended
// child. The unix package gives no access to it. On 64-bit Linux it follows
// three int32 fields and 4 bytes of padding.
func siginfoProcessID(info *unix.Siginfo) int {
	const offsetOfProcessID = 16
	// Does not compile for a 32-bit system, where the offset is another.
	const _ = uint(unsafe.Sizeof(uintptr(0)) - 8)
	return int(*(*int32)(unsafe.Add(unsafe.Pointer(info), offsetOfProcessID))) //nolint:gosec // The structure is 128 bytes long.
}
