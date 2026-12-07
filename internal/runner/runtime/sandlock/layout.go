// This file defines where a sandbox keeps its files and what it stores about
// itself.

package sandlock

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	sandboxesDirName = "sandboxes"
	homeDirName      = "home"
	runDirName       = "run"
	tmpDirName       = "tmp"
	workDirName      = "work"
	socketFileName   = "daemon.sock"
	metaFileName     = "meta.json"

	minSandboxIDBytes = 12
	maxSandboxIDBytes = 40
)

// validSandboxID reports whether id is safe as a directory name and as a host
// name: letters, digits and hyphens only.
func validSandboxID(id string) bool {
	if len(id) < minSandboxIDBytes || len(id) > maxSandboxIDBytes {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-':
		default:
			return false
		}
	}
	return true
}

func sandboxesRoot(dataDir string) string {
	return filepath.Join(dataDir, sandboxesDirName)
}

func sandboxDirectory(dataDir, id string) string {
	return filepath.Join(sandboxesRoot(dataDir), id)
}

func homePath(directory string) string { return filepath.Join(directory, homeDirName) }

func runPath(directory string) string { return filepath.Join(directory, runDirName) }

func tmpPath(directory string) string { return filepath.Join(directory, tmpDirName) }

// workPath is where a code sandbox keeps the files of its tasks.
func workPath(directory string) string { return filepath.Join(directory, workDirName) }

func socketPath(directory string) string {
	return filepath.Join(runPath(directory), socketFileName)
}

// meta is what the runtime must know about a sandbox after a restart of the
// service. It is the content of meta.json, which is written last: a sandbox
// directory without it is an unfinished create.
type meta struct {
	BlockEgress bool      `json:"block_egress"`
	CreatedAt   time.Time `json:"created_at"`
	// Code is set for a code sandbox.
	Code *codeMeta `json:"code,omitempty"`
}

func writeMeta(directory string, m meta) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	// Written to a temporary file first and synced, so a crash leaves the
	// full file or none.
	temporary := filepath.Join(directory, metaFileName+".tmp")
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // The runtime made the directory; the sandbox cannot write it.
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(temporary, filepath.Join(directory, metaFileName))
}

func readMeta(directory string) (meta, error) {
	data, err := os.ReadFile(filepath.Join(directory, metaFileName)) //nolint:gosec // The runtime made the directory; the sandbox cannot write this file.
	if err != nil {
		return meta{}, err
	}
	var m meta
	if err := json.Unmarshal(data, &m); err != nil {
		return meta{}, fmt.Errorf("%s: %w", metaFileName, err)
	}
	return m, nil
}

// makeSandboxDirectories makes the directory of a new sandbox and the named
// directories in it. It fails if the sandbox directory exists.
func makeSandboxDirectories(directory string, names ...string) error {
	if err := os.MkdirAll(filepath.Dir(directory), 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(directory, 0o700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("sandbox directory %s already exists", directory)
		}
		return err
	}
	for _, name := range names {
		if err := os.Mkdir(filepath.Join(directory, name), 0o700); err != nil {
			return err
		}
	}
	return nil
}
