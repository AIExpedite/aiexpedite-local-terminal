//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// prepareTreeKill starts the shard in its own process group, so killTree can
// end everything it started.
func prepareTreeKill(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killTree ends the shard's process group, the mock CLIs included.
func killTree(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		return cmd.Process.Kill()
	}
	return nil
}
