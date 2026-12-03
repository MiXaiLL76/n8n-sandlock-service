// This file removes the directory of a sandbox.

package sandlock

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// removeTree removes directory and everything in it. A sandbox can take the
// permissions off its own directories, and the service has no privilege to
// pass them, so a remove that fails gives the directories their permissions
// back and runs again.
func removeTree(directory string) error {
	err := os.RemoveAll(directory)
	if err == nil {
		return nil
	}
	restoreDirectoryPermissions(directory)
	if errAgain := os.RemoveAll(directory); errAgain != nil {
		return errors.Join(err, errAgain)
	}
	return nil
}

// restoreDirectoryPermissions gives the owner all permissions on each
// directory below root. WalkDir calls the function for a directory before it
// reads the directory, so the change is in time. It reports a symbolic link
// as a link, so only real directories are changed.
func restoreDirectoryPermissions(root string) {
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry == nil || !entry.IsDir() {
			return nil
		}
		_ = os.Chmod(path, 0o700) //nolint:gosec // A directory needs the execute bit.
		return nil
	})
}
