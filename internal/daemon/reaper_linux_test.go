package daemon

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// adoptOrphansOnce makes the test process a subreaper, as Run does for the
// daemon. The setting stays for the other tests of the package, which is
// harmless: they then also get their orphans reaped.
var adoptOrphansOnce = sync.OnceValue(adoptOrphans)

// parentOf returns the parent process ID and the state of a process, from
// /proc/<pid>/stat. ok is false when the process is gone.
func parentOf(processID int) (parent int, state string, ok bool) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", processID))
	if err != nil {
		return 0, "", false
	}
	// The command name is in parentheses and can hold spaces.
	fields := strings.Fields(string(data)[strings.LastIndexByte(string(data), ')')+1:])
	if len(fields) < 2 {
		return 0, "", false
	}
	parent, err = strconv.Atoi(fields[1])
	return parent, fields[0], err == nil
}

func TestDaemonAdoptsAndReapsOrphans(t *testing.T) {
	if err := adoptOrphansOnce(); err != nil {
		t.Fatalf("adoptOrphans: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// The shell ends at once. The job it leaves behind lives a short time
	// longer and has no parent of its own then.
	var output strings.Builder
	err := HandleExec(ctx, "(sleep 0.5) >/dev/null 2>&1 & echo $!", nil, "", func(resp Response) {
		if resp.Type == ResponseTypeStdout {
			output.WriteString(resp.Data)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	orphan, err := strconv.Atoi(strings.TrimSpace(output.String()))
	if err != nil {
		t.Fatalf("the command did not print a process ID: %q", output.String())
	}

	parent, _, alive := parentOf(orphan)
	if !alive || parent != os.Getpid() {
		t.Fatalf("the orphan has parent %d (alive %v), want this process %d", parent, alive, os.Getpid())
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, state, alive := parentOf(orphan)
		if !alive {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the orphan was not reaped, its state is %q", state)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReaperLeavesTheExitStatusOfCommands(t *testing.T) {
	if err := adoptOrphansOnce(); err != nil {
		t.Fatalf("adoptOrphans: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	const commands = 40
	exitCodes := make([]int, commands)
	errs := make([]error, commands)
	var group sync.WaitGroup
	for index := range commands {
		group.Go(func() {
			exitCodes[index] = -1
			// Each command also leaves an orphan, so the reaper is busy
			// while the commands end.
			command := fmt.Sprintf("(sleep 0.05) >/dev/null 2>&1 & exit %d", index+1)
			errs[index] = HandleExec(ctx, command, nil, "", func(resp Response) {
				if resp.Type == ResponseTypeExit {
					exitCodes[index] = resp.ExitCode
				}
			})
		})
	}
	group.Wait()
	for index := range commands {
		if errs[index] != nil || exitCodes[index] != index+1 {
			t.Errorf("command %d: exit code %d, error %v", index+1, exitCodes[index], errs[index])
		}
	}
}
