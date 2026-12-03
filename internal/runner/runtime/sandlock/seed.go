// This file fills the home of a new sandbox from the template in the image.

package sandlock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
)

// maxRewriteBytes is the largest file in which seedHome replaces the template
// path. Scripts are far smaller; a larger file is a binary.
const maxRewriteBytes = 1 << 20 // 1 MiB

// seedHome copies the template into home and makes the copy work at its new
// path. The template is trusted: it comes from the image.
func seedHome(ctx context.Context, templateDir, home string) error {
	// --reflink=auto shares data blocks where the file system can.
	command := exec.CommandContext(ctx, "cp", "-a", "--reflink=auto", templateDir+"/.", home+"/") //nolint:gosec // Both paths come from the configuration of the service.
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("copy home template: %w: %s", err, bytes.TrimSpace(output))
	}
	// The scripts of the virtual environment name its path in their first
	// line and in the activate scripts.
	if err := replaceInScripts(filepath.Join(home, "venv", "bin"), templateDir, home); err != nil {
		return fmt.Errorf("move virtual environment: %w", err)
	}
	npmrc := "prefix=" + filepath.Join(home, ".npm-global") + "\n"
	if err := os.WriteFile(filepath.Join(home, ".npmrc"), []byte(npmrc), 0o644); err != nil { //nolint:gosec // npm reads the file as the sandbox user.
		return fmt.Errorf("write .npmrc: %w", err)
	}
	return nil
}

// replaceInScripts replaces from with to in each text file directly in
// directory. A directory that does not exist is not an error.
func replaceInScripts(directory, from, to string) error {
	entries, err := os.ReadDir(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > maxRewriteBytes {
			continue
		}
		path := filepath.Join(directory, entry.Name())
		content, err := os.ReadFile(path) //nolint:gosec // The file is in a home that no sandbox runs in yet.
		if err != nil {
			return err
		}
		if bytes.IndexByte(content, 0) >= 0 || !bytes.Contains(content, []byte(from)) {
			continue
		}
		replaced := bytes.ReplaceAll(content, []byte(from), []byte(to))
		if err := os.WriteFile(path, replaced, info.Mode().Perm()); err != nil { //nolint:gosec // The file is in a home that no sandbox runs in yet.
			return err
		}
	}
	return nil
}
