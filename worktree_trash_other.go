//go:build !windows

// File: worktree_trash_other.go
// -----------------------------------------------------------------------------
// The rename to trash on every build but Windows (worktree_trash.go). A rename
// on the same volume succeeds while a process is inside the folder, so the
// rename is no probe here: the process scan is (worktree_busy_proc_*.go), run
// by the busy check before the rename and by the reaper before each delete.
// EBUSY is the one refusal that means something holds the folder.
// -----------------------------------------------------------------------------

package main

import (
	"errors"
	"syscall"
)

// trashRenameIsBusyProbe: the rename to trash is not this build's busy probe
// (worktree_capabilities.go).
const trashRenameIsBusyProbe = false

// isRenameBusyError reports a rename refused because something holds the
// folder.
func isRenameBusyError(err error) bool {
	return errors.Is(err, syscall.EBUSY)
}

// isUnlinkInUseError: an open file never refuses its own removal off
// Windows, so no removal error means "in use" here (teardownErrKind).
func isUnlinkInUseError(error) bool { return false }
