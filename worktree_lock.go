// File: worktree_lock.go
// -----------------------------------------------------------------------------
// A worktree that somebody locked with `git worktree lock`.
//
// git itself then refuses to move or remove the folder, and keeps its record while the
// folder is away, on a drive that is not connected for example. Nothing here removes one
// either, and nothing ever unlocks one. Only the owner's Discard of a folder whose review
// showed the lock goes past it (workMark has the lock in the review's digest).
// -----------------------------------------------------------------------------

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// keptCodeWorktreeLocked is shared-constants WORKTREE_KEPT_CODES.WORKTREE_LOCKED.
const keptCodeWorktreeLocked = "worktree_locked"

// maxLockReason is how much of a lock's reason is told.
const maxLockReason = 200

// lockPidPattern is the process a tool names in the reason of its lock.
var lockPidPattern = regexp.MustCompile(`(?i)\bpid[\s:=#]*([0-9]{1,10})\b`)

// ownerLock reports whether somebody locked the worktree whose git record is adminDir,
// and why, in one line. It runs no git. Nobody's lock is the one that git itself takes
// while it adds a worktree, left behind, and that of a tool whose process has ended. A
// lock that cannot be read is somebody's.
func ownerLock(adminDir string) (reason string, locked bool) {
	if adminDir == "" {
		return "", false
	}
	text, err := readAdminRecordFile(adminDir, "locked")
	if errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	if err != nil {
		return fmt.Sprintf("what it says cannot be read: %v", err), true
	}
	if leftoverAddLock(adminDir) || lockOfUnfinished(adminDir) || lockOfEndedProcess(text) {
		return "", false
	}
	return boundedUTF16(strings.Join(strings.Fields(text), " "), maxLockReason), true
}

// lockOfUnfinished reports whether the lock is git's own on a worktree that this app has
// marked as unfinished. This app locks none, so there the order of the two files tells it
// apart also after git wrote the index, and in every language.
func lockOfUnfinished(adminDir string) bool {
	if !lockedBeforeNamed(adminDir) {
		return false
	}
	back, err := adminRecordBackPointer(adminDir)
	if err != nil {
		return false
	}
	wt, ok := worktreePathOfRecord(filepath.Dir(back))
	if !ok {
		return false
	}
	_, marked := readWorktreeMark(wt, makingMarkSuffix)
	return marked
}

// lockedBeforeNamed reports whether the lock on a record is as old as its back-pointer,
// which git writes right after the lock it takes for itself.
func lockedBeforeNamed(adminDir string) bool {
	locked, lerr := os.Lstat(filepath.Join(adminDir, "locked"))
	named, nerr := os.Lstat(filepath.Join(adminDir, "gitdir"))
	return lerr == nil && nerr == nil && !locked.ModTime().After(named.ModTime())
}

// lockOfEndedProcess reports whether a lock's reason names a process, and none of those it
// names runs.
func lockOfEndedProcess(reason string) bool {
	named := lockPidPattern.FindAllStringSubmatch(reason, -1)
	for _, m := range named {
		pid, err := strconv.Atoi(m[1])
		if err != nil || pid <= 0 {
			return false
		}
		if _, err := processStartToken(pid); err == nil || !processStartTokenErrGone(err) {
			return false
		}
	}
	return len(named) > 0
}

// lockedBy is how a sentence names the lock.
func lockedBy(reason string) string {
	if reason == "" {
		return "git worktree lock, without a reason"
	}
	return fmt.Sprintf("git worktree lock (%q)", reason)
}

// inCommand is path as a person can type it in any shell.
func inCommand(path string) string { return `"` + filepath.ToSlash(path) + `"` }

func lockedFolderDetail(mainRepo, path, reason string) string {
	return fmt.Sprintf("This folder was locked with %s, so it was left alone. Run git worktree unlock %s in %s and choose Check again, or review it and discard it.",
		lockedBy(reason), inCommand(path), mainRepo)
}

// lockedGoneDetail is for a locked folder that is not there. again is how the person who
// reads it goes on.
func lockedGoneDetail(mainRepo, adminDir, path, reason, again string) string {
	return fmt.Sprintf("%s is not there now, and it was locked with %s, so git's record of it at %s was kept. It may be on a drive that is not connected: connect it. If nobody needs the folder any more, run git worktree unlock %s in %s. Then %s",
		path, lockedBy(reason), adminDir, inCommand(path), mainRepo, again)
}

// keepLocked turns res into the answer for a folder that somebody locked, and reports
// whether anybody did.
func (res *worktreeRemoveResult) keepLocked(mainRepo, adminDir string, wt resolvedWorktreePath) bool {
	reason, locked := ownerLock(adminDir)
	if locked {
		res.Kept, res.KeptReason, res.KeptCode = true, keptReasonUncommittedWork, keptCodeWorktreeLocked
		res.Detail = lockedFolderDetail(mainRepo, wt.Abs, reason)
	}
	return locked
}

// addDetail puts one more sentence into the answer's detail.
func (res *worktreeRemoveResult) addDetail(more string) {
	if res.Detail != "" {
		more = res.Detail + "; " + more
	}
	res.Detail = more
}
