//go:build windows

package main

import (
	"os/exec"
	"strconv"
)

// prepareTreeKill: nothing to arrange before start on Windows; the tree is
// found by parent PID when it is killed.
func prepareTreeKill(*exec.Cmd) {}

// killTree ends the shard and every process it started, the mock CLIs
// included.
func killTree(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
	if err := kill.Run(); err != nil {
		return cmd.Process.Kill()
	}
	return nil
}
