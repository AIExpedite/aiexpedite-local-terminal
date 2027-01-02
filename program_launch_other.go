//go:build !windows

package main

import "os/exec"

// guardBatchLaunch has nothing to do off Windows: no program is run by cmd.exe.
func guardBatchLaunch(_ *exec.Cmd) {}

func bindProgramTree(_ *exec.Cmd) {}
