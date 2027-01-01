//go:build !windows

// File: worktree_discard_other.go
// -----------------------------------------------------------------------------
// When a file last changed, on every build but Windows (worktree_discard.go,
// markFiles).
// -----------------------------------------------------------------------------

package main

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// fileChangeStamp is which file is at path and when it last changed, its contents
// or anything else about it. Setting its modification time back is such a change.
// "" when it cannot be read.
func fileChangeStamp(path string) string {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return ""
	}
	return fmt.Sprintf("%d %d.%d", st.Ino, st.Ctim.Sec, st.Ctim.Nsec)
}
