//go:build windows

// File: worktree_trash_windows.go
// -----------------------------------------------------------------------------
// The rename to trash on Windows (worktree_trash.go): which refusals mean
// "something holds the folder", answered busy `rename_denied`.
//
// Measured on Windows 11: a directory rename is refused with
// ERROR_ACCESS_DENIED while a file inside it is open, or a process's current
// directory is inside it. The same code also means a real permission problem
// (trap 11 of the build plan's removal notes), and antivirus opens files
// briefly, so a refusal is tried three times before it is answered busy; the
// server ages out a folder that stays busy. A current directory in the feature
// folder itself does not refuse renaming the worktree below it.
//
// Windows runs no process scan (worktree_busy_proc_other.go), so this rename is
// its probe, and the build reports `capabilities.worktree.scopedBusy` with it.
// -----------------------------------------------------------------------------

package main

import (
	"errors"

	"golang.org/x/sys/windows"
)

// trashRenameIsBusyProbe: on this build a rename that something holds is
// refused, so the rename to trash is the busy probe (worktree_capabilities.go).
const trashRenameIsBusyProbe = true

// isRenameBusyError reports a rename refused because something holds the
// folder: a handle open inside it, or a lock on a file in it.
func isRenameBusyError(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}

// isUnlinkInUseError reports a removal refused because a process holds the
// file open or locked. ERROR_ACCESS_DENIED is left out on purpose: it also
// means a real permission problem, so the suite teardown reports it as
// permission rather than misreport it as in-use (teardownErrKind).
func isUnlinkInUseError(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}

// makeDirOwnerWritable does nothing on Windows: a folder's read-only
// attribute never stops what is in it from being unlinked, and the walk
// clears a read-only file's own attribute (removeOne).
func makeDirOwnerWritable(string) error { return nil }
