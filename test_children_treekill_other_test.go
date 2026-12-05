//go:build !windows

package main

// installBoundedTreeKill does nothing off Windows: the Unix endRecordedProcess
// signals the process group itself and is already bounded by its wait.
func installBoundedTreeKill() {}
