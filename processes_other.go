//go:build !windows
// +build !windows

// File: processes_other.go
// -----------------------------------------------------------------------------
// Cross-platform stub for non-Windows builds: no scan by image name here. What
// finished sessions leave running is found by proof of origin instead
// (leftover_sweep.go).
//
// ScanCLIProcessesChecked reports ok=false: an unimplemented scan is not an
// empty process table, and the Antigravity index must never read it as one.
// ScanProcessAncestryChecked is implemented per platform
// (processes_ancestry_*.go) for the Antigravity wrapper resolver only.
//
// Future: implement using `ps -eo pid,ppid,lstart,comm` parsing.
// -----------------------------------------------------------------------------

package main

import "fmt"

// ScanCLIProcesses returns an empty list on non-Windows platforms.
func ScanCLIProcesses() []ProcessInfo { return nil }

// ScanCLIProcessesChecked is unavailable here.
func ScanCLIProcessesChecked() ([]ProcessInfo, bool) { return nil, false }

// ScanAntigravityProcessesChecked is unavailable here, for the same reason.
func ScanAntigravityProcessesChecked() ([]ProcessInfo, bool) { return nil, false }

// unixAncestryMaxDepth bounds the Unix wrapper walk: the shell, the file-mode
// launcher's inner shell, then agy.
const unixAncestryMaxDepth = 3

// unixProcessAncestry is rootPID itself (a POSIX shell given one simple
// command execs it in place, so the wrapper PID may already be agy) followed by
// its descendants within unixAncestryMaxDepth levels, nearest first.
func unixProcessAncestry(procs []ProcessInfo, rootPID int) []ProcessInfo {
	out := []ProcessInfo{}
	for _, p := range procs {
		if p.PID == rootPID {
			out = append(out, p)
			break
		}
	}
	return append(out, filterProcessAncestry(procs, rootPID, unixAncestryMaxDepth)...)
}

// KillProcessTree is a no-op on non-Windows platforms (returns an error so
// callers can log it).
func KillProcessTree(pid int) error {
	_ = pid
	return fmt.Errorf("KillProcessTree not implemented on this platform")
}
