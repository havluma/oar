//go:build windows

package oar

import (
	"os/exec"
	"strconv"
	"sync"
	"syscall"

	"golang.org/x/sys/windows"
)

// detach runs cmd away from the console (a hidden console of its own, in a
// new process group).
func detach(cmd *exec.Cmd) {
	const createNoWindow = 0x08000000
	const createNewProcessGroup = 0x00000200
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createNoWindow | createNewProcessGroup
	cmd.SysProcAttr.HideWindow = true
}

// procJobs holds the job object of each contained process (pid → handle).
var procJobs sync.Map

// contain puts a started process in a job object: all it starts joins it,
// even where taskkill /T misses them (Git Bash's fork breaks the parent
// chain: bash → sleep & outlived it).
func contain(c *exec.Cmd) {
	j, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(c.Process.Pid))
	if err == nil {
		err = windows.AssignProcessToJobObject(j, h)
		_ = windows.CloseHandle(h)
	}
	if err != nil {
		_ = windows.CloseHandle(j)
		return
	}
	procJobs.Store(c.Process.Pid, j)
}

// release lets go of the job object of a process that ended (what it left
// running goes on, as before).
func release(pid int) {
	if j, ok := procJobs.LoadAndDelete(pid); ok {
		_ = windows.CloseHandle(j.(windows.Handle))
	}
}

// killTree stops a process and all it started: its job object, if it has
// one, and its tree.
func killTree(pid int) error {
	if j, ok := procJobs.Load(pid); ok {
		_ = windows.TerminateJobObject(j.(windows.Handle), 1)
	}
	return exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run()
}
