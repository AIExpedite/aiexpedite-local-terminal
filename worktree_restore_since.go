// File: worktree_restore_since.go
// -----------------------------------------------------------------------------
// The work of a removal nobody heard of.
//
// A removal can save a folder's uncommitted work, take the folder away, and its
// answer can be lost for good. The server then knows only when it sent the removal,
// and names no saved copy. The next `__worktree_ensure__` of that folder says so with
// `restoreSnapshotSince`, and this computer looks for the copy itself. What it finds
// is put back like one that was asked for by name (worktree_restore.go).
//
// NOTHING SAVED IS AN ANSWER THE RUN GOES ON WITH, without its work. So it is given
// only for a folder that was never taken away, or after a look that was finished.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// snapshotRestoreNoneSaved is the outcome for a request that names a time, when no
// work was saved since (shared-constants WORKTREE_SNAPSHOT_RESTORE_OUTCOMES.NONE_SAVED).
// It carries no ref, commit or reason.
const snapshotRestoreNoneSaved = "none_saved"

// ruleSnapshotSinceInvalid refuses a time that names no removal. It reaches the
// server, so renaming it is a wire change.
const ruleSnapshotSinceInvalid = "snapshot_since_invalid"

// checkRestoreSince refuses a request whose time cannot be looked from, or that says
// two different things about what the folder is to hold.
func checkRestoreSince(req worktreeEnsureRequest) error {
	if req.RestoreSnapshotSince == nil {
		return nil
	}
	since := *req.RestoreSnapshotSince
	switch {
	case since <= 0:
		return policyRefusal(ruleSnapshotSinceInvalid, fmt.Sprintf(
			"%d is no time from which saved work can be looked for, so nothing was done", since))
	case req.RestoreSnapshotRef != "":
		return policyRefusal(ruleSnapshotSinceInvalid,
			"the saved work is named and also to be looked for by time; only one of the two can be asked for, so nothing was done")
	case req.ResetBranchToRemote:
		return policyRefusal(ruleSnapshotSinceInvalid,
			"saved work is to be looked for and its branch to be reset, and the reset would leave the work no place to go back to; only one of the two can be asked for, so nothing was done")
	case time.UnixMilli(since).After(time.Now().Add(snapshotClaimSkew)):
		// The copies carry this computer's times, so none could be told from an older one.
		return policyRefusal(ruleSnapshotSinceInvalid, fmt.Sprintf(
			"saved work is to be looked for from %s on, which is still to come by this computer's clock; check the date and time of this computer, and try again",
			time.UnixMilli(since).UTC().Format(time.RFC3339)))
	}
	return nil
}

// findUnheardSnapshot decides what req, which names a time, asks to restore. Of work
// that was saved since then it puts the name into req. Without any it returns the
// answer, and nothing is to be restored. made: this ensure made the folder.
func findUnheardSnapshot(ctx context.Context, mainRepo string, wt resolvedWorktreePath, req *worktreeEnsureRequest, made bool) (*worktreeSnapshotRestoreResult, error) {
	if !made {
		stood, err := stoodBefore(ctx, mainRepo, wt, *req.RestoreSnapshotSince)
		if err != nil {
			return nil, unfinishedLookError(wt, err)
		}
		if stood {
			return &worktreeSnapshotRestoreResult{Outcome: snapshotRestoreNoneSaved}, nil
		}
	}
	found, err := lookForSnapshotSince(ctx, mainRepo, wt, *req.RestoreSnapshotSince)
	if err != nil {
		return nil, err
	}
	if found == nil {
		return &worktreeSnapshotRestoreResult{Outcome: snapshotRestoreNoneSaved}, nil
	}
	req.RestoreSnapshotRef, req.RestoreSnapshotCommit = found.ref, found.commit
	return nil, nil
}

// stoodBefore is whether the worktree at wt was made before since, so that no removal
// from then on can have taken it away. false when that is not known.
func stoodBefore(ctx context.Context, mainRepo string, wt resolvedWorktreePath, since int64) (bool, error) {
	adminDir := worktreeRecordOf(mainRepo, wt.Abs)
	if adminDir == "" {
		return false, nil
	}
	made, err := firstReflogTime(ctx, adminDir)
	return !made.IsZero() && made.Before(claimedSince(since)), err
}

// clearRecordOfSavedWork clears git's record of the folder that stood at wt, when the copy
// saved since then holds what is staged in it, and nothing else in it is somebody's. A
// removal that was cut off after it took the folder leaves such a record, and its staged
// changes would keep the folder from being made again. false: the record is as it was.
func clearRecordOfSavedWork(ctx context.Context, mainRepo string, wt resolvedWorktreePath, adminDir string, since int64) (bool, error) {
	found, err := lookForSnapshotSince(ctx, mainRepo, wt, since)
	if err != nil || found == nil || !found.staged {
		return false, err
	}
	if _, marked := readWorktreeMark(wt, makingMarkSuffix); marked {
		return false, nil
	}
	if _, err := os.Lstat(filepath.Join(adminDir, "locked")); !errors.Is(err, fs.ErrNotExist) {
		return false, nil // somebody asked git to keep it
	}
	if _, err := wtGitRead(ctx, adminDir, "--git-dir="+adminDir, "--work-tree="+adminDir, "diff-index", "--cached", "--quiet", found.commit+"^2", "--"); err != nil {
		return false, wtTimeoutOnly(err)
	}
	// Every other check of adminRecordKeepsWorkError.
	for _, why := range []error{adminRecordSubmoduleReposError(adminDir), adminRecordOperationStateError(adminDir), adminRecordRefTableError(adminDir),
		adminRecordWorktreeRefsError(adminDir), adminRecordDetachedCommitError(ctx, adminDir), adminRecordNotOursError(adminDir, wt.Abs)} {
		if why != nil {
			return false, nil
		}
	}
	if err := removeAdminRecord(adminDir); err != nil {
		return false, fmt.Errorf("clearing the stale admin record %s of %s: %w", adminDir, wt.Abs, err)
	}
	return true, nil
}

// lookForSnapshotSince is the newest copy of wt's work saved since then, or nil. Every
// error is for the ensure to answer with: what was not read may be that copy.
func lookForSnapshotSince(ctx context.Context, mainRepo string, wt resolvedWorktreePath, since int64) (*savedSnapshot, error) {
	err := checkSnapshotsReadable(ctx, mainRepo, wt, claimedSince(since))
	var found *savedSnapshot
	if err == nil {
		found, err = findSavedSnapshot(ctx, mainRepo, wt, since, nil)
	}
	if err != nil {
		return nil, unfinishedLookError(wt, err)
	}
	return found, nil
}

func unfinishedLookError(wt resolvedWorktreePath, err error) error {
	return restoreReadFailure(wt, "whether work of this folder was saved before it was removed could not be found out, so the run does not go on without it; "+
		"try again, and if it stays like this, a person has to look at the repository on this computer", err)
}

// checkSnapshotsReadable fails when git keeps a copy of wt's work, stamped at from or
// later, in a file it cannot read. It leaves such a one out of every list and exits 0.
func checkSnapshotsReadable(ctx context.Context, mainRepo string, wt resolvedWorktreePath, from time.Time) error {
	prefix, err := snapshotRefPrefixOf(wt)
	if err != nil {
		return err
	}
	repo, err := openSnapshotRepo(mainRepo)
	if err != nil {
		return err
	}
	folder, err := openStrictBelow(repo.commonDir, filepath.FromSlash(prefix))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer folder.Close()
	entries, err := folder.list()
	if err != nil {
		return err
	}
	for _, e := range entries {
		stamp, perr := time.Parse(snapshotStampLayout, e.name)
		if perr != nil || stamp.Before(from) {
			continue
		}
		if _, err := repo.readRef(ctx, prefix+e.name); wtGitTimedOut(err) {
			return err
		} else if err != nil {
			logLocalOnly("[worktree-restore] %s%s cannot be read: %v", prefix, e.name, err)
			return fmt.Errorf("a copy that was saved at %s is there and cannot be read", stamp.Format(time.RFC3339))
		}
	}
	return nil
}

// firstReflogTime is when a worktree was made, by this computer's clock: the time of
// the first commit its HEAD had. Zero when that is not known. An error is a read that
// ran out of time.
func firstReflogTime(ctx context.Context, adminDir string) (time.Time, error) {
	if adminRecordRefTableError(adminDir) != nil {
		// Its last entry first, each as `HEAD@{<time>}`. rev-list leaves that empty.
		out, err := wtGitRead(ctx, adminDir, "--git-dir="+adminDir, "log", "--no-show-signature", "--walk-reflogs", "--date=unix", "--format=%gd", "HEAD", "--")
		log := nonEmptyLines(out)
		if err != nil || len(log) == 0 {
			return time.Time{}, wtTimeoutOnly(err)
		}
		_, at, _ := strings.Cut(log[len(log)-1], "@{")
		return unixTimeOf(strings.TrimSuffix(at, "}")), nil
	}
	// "<before> <after> <who> <time> <zone>", then a tab and the reason.
	entry, _, _ := strings.Cut(firstReflogLine(adminDir), "\t")
	if when := strings.Fields(entry[strings.LastIndex(entry, ">")+1:]); len(when) == 2 {
		return unixTimeOf(when[0]), nil
	}
	return time.Time{}, nil
}

func unixTimeOf(text string) time.Time {
	if at, err := strconv.ParseInt(text, 10, 64); err == nil && at > 0 {
		return time.Unix(at, 0)
	}
	return time.Time{}
}
