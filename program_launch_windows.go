//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// guardBatchLaunch rewrites c, when it starts a .cmd or .bat file, so that
// cmd.exe receives the arguments as data (batchCommandLine). Any other program
// is left alone, and so is a command whose line its builder already wrote. An
// argument that cannot be passed makes c.Start fail.
//
// Every launch whose arguments come from a frame calls it, once c.Dir is set: a
// relative program path is resolved there.
func guardBatchLaunch(c *exec.Cmd) {
	if c.Err != nil || (c.SysProcAttr != nil && c.SysProcAttr.CmdLine != "") {
		return
	}
	batch := resolveProgramFile(c.Path, c.Dir)
	if !isBatchFile(batch) {
		return
	}
	line, err := batchCommandLine(batch, c.Args[1:])
	if err != nil {
		c.Err = err
		return
	}
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.Path = commandInterpreter()
	c.SysProcAttr.CmdLine = "cmd.exe " + line
}

// bindProgramTree makes a timeout end what the program started too, and keeps a
// process it left behind from holding up c.Wait. c must come from
// exec.CommandContext.
func bindProgramTree(c *exec.Cmd) { bindGrokShimProcessTree(c) }

// commandInterpreter is the full path of cmd.exe.
func commandInterpreter() string {
	if comspec := os.Getenv("ComSpec"); filepath.IsAbs(comspec) {
		return comspec
	}
	return filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
}
