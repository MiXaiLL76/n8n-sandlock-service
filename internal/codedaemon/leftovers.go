// This file removes the task directories that an earlier daemon of the same
// sandbox left behind. The service ends a daemon with a kill, so the daemon
// does not remove the outputs that it keeps.

package codedaemon

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// taskDirectoryPrefix is the prefix that stageInputs gives each task directory.
const taskDirectoryPrefix = "task-"

// RemoveLeftoverTasks removes the task directories in workDir. Call it before
// the daemon takes a task: no task of this daemon has a directory yet.
func RemoveLeftoverTasks(workDir string) {
	entries, err := os.ReadDir(workDir)
	if err != nil {
		slog.Warn("read work dir for leftover tasks", "error", err)
		return
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), taskDirectoryPrefix) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(workDir, entry.Name())); err != nil {
			slog.Warn("remove leftover task directory", "error", err)
		}
	}
}
