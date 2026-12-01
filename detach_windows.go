//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

const createNoWindow = 0x08000000

// detach starts cmd in a process group of its own without attaching to the
// parent console, so it outlives gotia without holding the caller's terminal
// or flashing console windows for git and go subprocesses.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP | createNoWindow,
	}
}
