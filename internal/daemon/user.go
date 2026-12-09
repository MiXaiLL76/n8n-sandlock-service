// This file sets the process attributes of a command.

package daemon

import "syscall"

// commandSysProcAttr puts a command in a process group of its own, so the
// daemon can kill the command with every process it started.
func commandSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
