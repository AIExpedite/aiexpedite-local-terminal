//go:build windows

package main

import (
	"os"
	"syscall"
)

var procAttachConsole = kernel32.NewProc("AttachConsole")

// attachParentProcess asks AttachConsole for the console of whoever started
// this process.
const attachParentProcess = ^uintptr(0)

// promptOutput returns where a subcommand prints. The released app is built
// without a console (-H=windowsgui), so a pipe or a file reaches it, which is
// how a coding agent reads a subcommand, but at a bare prompt it has no output
// at all. What is missing then goes to the console of that prompt.
func promptOutput() (stdout, stderr *os.File) {
	stdout, stderr = os.Stdout, os.Stderr
	hasOut, hasErr := isOpenHandle(syscall.Stdout), isOpenHandle(syscall.Stderr)
	if hasOut && hasErr {
		return stdout, stderr
	}
	if attached, _, _ := procAttachConsole.Call(attachParentProcess); attached == 0 {
		return stdout, stderr
	}
	console, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		return stdout, stderr
	}
	if !hasOut {
		stdout = console
	}
	if !hasErr {
		stderr = console
	}
	return stdout, stderr
}

// isOpenHandle reports whether a standard handle leads anywhere. One that this
// process was never given can still have a number, so its type is asked for.
func isOpenHandle(handle syscall.Handle) bool {
	kind, err := syscall.GetFileType(handle)
	return err == nil && kind != syscall.FILE_TYPE_UNKNOWN
}
