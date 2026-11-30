//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// prepareProcessGroup 让子进程成为新进程组组长，便于负 pid 信号终止整组。
func prepareProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// killWholeTree 终止 cmd 及其所有子进程（POSIX 进程组）。
func killWholeTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}
