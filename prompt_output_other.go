//go:build !windows

package main

import "os"

// promptOutput returns where a subcommand prints. Only the Windows build needs
// more than the standard output (prompt_output_windows.go).
func promptOutput() (stdout, stderr *os.File) {
	return os.Stdout, os.Stderr
}
