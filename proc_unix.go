//go:build !windows

package oar

import (
	"os/exec"
	"syscall"
)

// detach runs cmd in a session of its own: away from a terminal's
// keyboard, and stopped as a group (killTree).
func detach(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
}

// contain and release: the process group (detach) holds all it started.
func contain(*exec.Cmd) {}
func release(int)       {}

// killTree stops a process started with detach and everything it started.
func killTree(pid int) error {
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
		return syscall.Kill(pid, syscall.SIGKILL)
	}
	return nil
}
