//go:build !windows

// File: worktree_trash_other.go
// -----------------------------------------------------------------------------
// The rename to trash on every build but Windows (worktree_trash.go). A rename
// on the same volume succeeds while a process is inside the folder, so the
// rename is no probe here: the process scan is (worktree_busy_proc_*.go), run
// by the busy check before the rename and by the reaper before each delete.
// EBUSY is the one refusal that means something holds the folder. Also the
// one change of a folder's mode the link-safe walk makes, through no link
// (makeDirOwnerWritable).
// -----------------------------------------------------------------------------

package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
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

// makeDirOwnerWritable adds u+rwx to the real directory at path, so the
// link-safe walk can unlink what is in it (worktree_linksafe_delete.go). It
// opens the directory with O_NOFOLLOW and O_DIRECTORY and changes the mode of
// what it opened (fchmod): a link at path, or anything that is not a
// directory, is refused, so the mode of a link's target is never changed.
func makeDirOwnerWritable(path string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	return f.Chmod(info.Mode().Perm() | 0o700)
}
