package codedaemon

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveLeftoverTasks(t *testing.T) {
	workDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workDir, "task-123", "out"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "task-123", "out", "result.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(workDir, "cache"), 0o700); err != nil {
		t.Fatal(err)
	}

	RemoveLeftoverTasks(workDir)

	if _, err := os.Stat(filepath.Join(workDir, "task-123")); !os.IsNotExist(err) {
		t.Errorf("the task directory is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workDir, "cache")); err != nil {
		t.Errorf("another directory was removed: %v", err)
	}
}
