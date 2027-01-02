// File: worktree_restore.go
// -----------------------------------------------------------------------------
// Putting a parked run's uncommitted work back when its folder is made again
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §9.2.5 "The snapshot", §9.2.7
// and D24; build plan card T4.16).
//
// A removal saved that work in a snapshot commit W (worktree_snapshot.go): its
// tree is the files as they were on disk, its first parent the worktree's HEAD,
// and its second parent, when there is one, what was staged.
// `__worktree_ensure__` restores the one the request names
// (`restoreSnapshotRef`), or one it looks for (worktree_restore_since.go), only on the
// HEAD it was taken from.
//
// IT WRITES INTO A PERSON'S FOLDER, so it never touches a file it cannot name:
//
//   - only into a worktree this ensure made, or one git calls clean. What the
//     folder holds is read from git and from the files, never assumed;
//   - not with `git restore --worktree`, which writes over an untracked or
//     ignored file without a word and deletes a folder that stands at a file's
//     path. A file W changes is removed by itself, after proving that it is still
//     the file that was checked, and W's version is then made by `git
//     checkout-index` without -f, which refuses any path that is taken;
//   - an ignored file already on disk stays, unless it is W's own version or the
//     copy of the root checkout's that seeding made;
//   - a step that fails puts the folder back. The index is written last, in one
//     step of git's own. A restore that was killed half way is finished by the
//     next ensure that asks for it. A mark on disk says so, in one of two places:
//     for a worktree that is being made, the mark of the making
//     (worktreeMark.Restoring), which ends when the worktree is finished; for a
//     finished one, restorePendingFile, which ends with the restore.
//
// The snapshot ref is only read. It stays until the server asks for its deletion.
// -----------------------------------------------------------------------------

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
)

// What an ensure answers about the restore it was asked for: shared-constants
// WORKTREE_SNAPSHOT_RESTORE_OUTCOMES and WORKTREE_SNAPSHOT_NOT_APPLIED_REASONS,
// word for word. The third outcome is snapshotRestoreNoneSaved.
const (
	snapshotRestoreRestored   = "restored"
	snapshotRestoreNotApplied = "snapshot_not_applied"

	snapshotRestoreBranchMoved    = "branch_moved"
	snapshotRestoreRefMissing     = "ref_missing"
	snapshotRestoreCommitMismatch = "commit_mismatch"
	snapshotRestoreNotClean       = "worktree_not_clean"
)

// restorePendingFile is the file in a finished worktree's admin record that names the
// snapshot commit a restore is writing, from before its first write until the
// worktree holds all of the snapshot or none of it. An app that is killed in
// between leaves it, and the next restore of that commit then goes on: it leaves
// a file that is the snapshot's already, and makes one of HEAD's again that is
// gone. About a file with any other content it changes nothing.
const restorePendingFile = "aix-snapshot-restore-pending"

type worktreeSnapshotRestoreResult struct {
	Outcome string `json:"outcome"`
	// Reason is why Outcome is snapshot_not_applied.
	Reason string `json:"reason,omitempty"`
	Ref    string `json:"ref,omitempty"`
	// Commit is what Ref points at, empty when there is no such ref.
	Commit string `json:"commit,omitempty"`
	// AlreadyRestored: the worktree held the snapshot before this ensure.
	AlreadyRestored bool `json:"alreadyRestored,omitempty"`
}

// Test seams: worktreeRestoreBeforeWrite runs when everything was checked and
// nothing is written yet, worktreeRestoreBeforeCreate when the old versions are
// gone and the saved ones not there yet.
var (
	worktreeRestoreBeforeWrite  = func(worktree string) {}
	worktreeRestoreBeforeCreate = func(worktree string) {}
)

// checkRestoreRequest refuses a restore of anything but a snapshot of wt's own.
func checkRestoreRequest(wt resolvedWorktreePath, req worktreeEnsureRequest) error {
	if err := checkRestoreSince(req); err != nil {
		return err
	}
	if req.RestoreSnapshotRef == "" {
		return nil
	}
	if err := checkSnapshotRefOf(wt, req.RestoreSnapshotRef); err != nil {
		return err
	}
	if req.RestoreSnapshotCommit != "" && !gitShaPattern.MatchString(req.RestoreSnapshotCommit) {
		return policyRefusal(ruleSnapshotRefOutsideFeature,
			fmt.Sprintf("%q is not a full commit id", req.RestoreSnapshotCommit))
	}
	return nil
}

// snapshotRestore is one restore, of the snapshot commit `commit` onto head.
type snapshotRestore struct {
	mainRepo string
	wt       resolvedWorktreePath
	turn     *worktreeTurn
	head     string
	commit   string
	staged   string // W^2, or ""
	adminDir string

	// resuming: a restore of this commit was cut off here.
	resuming bool

	// Indexes of HEAD and of W, and copies of files, in a folder of the app's own.
	tempDir   string
	headIndex string
	wIndex    string

	remove []restoreFile // what W changes or deletes, as it was checked
	create []string      // what W has instead, or adds
	gone   []string      // files of HEAD that are not there, when resuming
	holds  []string      // every file that W adds or changes
	// newDirs are the folders on the way to create that did not exist.
	newDirs map[string]bool
}

// restoreFile is one file on disk, and what it looked like when it was checked.
type restoreFile struct {
	rel  string
	info fs.FileInfo
	// ignored: git has no copy of it. body is its content, in memory so that an app
	// that is killed leaves no second copy of a secret.
	ignored bool
	body    []byte
	// begun: it is the beginning of W's own version, which a git that was stopped left.
	begun bool
}

// restoreParkedSnapshot restores the snapshot req names into the worktree at wt,
// whose state is what was read after any reset. It is part of turn's work, and ctx is
// that work's. detail explains a snapshot that was not applied. Of the errors, the rule
// snapshot_restore_failed says that the folder is as it was; the others are a making
// that cannot go on, a read that ran out of time, and a folder that could not be put
// back.
func restoreParkedSnapshot(ctx context.Context, mainRepo string, wt resolvedWorktreePath, req worktreeEnsureRequest,
	state wtWorktreeState, turn *worktreeTurn) (res *worktreeSnapshotRestoreResult, detail string, err error) {
	res = &worktreeSnapshotRestoreResult{Outcome: snapshotRestoreNotApplied, Ref: req.RestoreSnapshotRef}
	notApplied := func(reason, why string) (*worktreeSnapshotRestoreResult, string, error) {
		if turn.making != nil && turn.making.resumed {
			// Answered like this, half of the work would become a finished worktree.
			return nil, "", halfRestoredError(turn.making.mark.Restoring, why)
		}
		res.Reason = reason
		return res, why, nil
	}
	commit, parents, err := readRestoreRef(ctx, mainRepo, req.RestoreSnapshotRef)
	if err != nil {
		return nil, "", restoreReadFailure(wt, "the snapshot could not be read", err)
	}
	if commit == "" {
		return notApplied(snapshotRestoreRefMissing, "the ref is not in this repository")
	}
	res.Commit = commit
	if want := req.RestoreSnapshotCommit; want != "" && want != commit {
		return notApplied(snapshotRestoreCommitMismatch, "the ref points at "+commit+", not at "+want)
	}
	if state.Head == "" {
		return nil, "", policyRefusal(ruleSnapshotRestoreFailed, "the HEAD of the worktree could not be read")
	}
	if len(parents) == 0 || parents[0] != state.Head {
		return notApplied(snapshotRestoreBranchMoved, "the worktree is at "+state.Head+", and the snapshot was taken at another commit")
	}

	r := &snapshotRestore{mainRepo: mainRepo, wt: wt, turn: turn, head: state.Head, commit: commit}
	if len(parents) > 1 {
		r.staged = parents[1]
	}
	if r.tempDir, err = snapshotTempDir(wt); err != nil {
		return nil, "", restoreReadFailure(wt, "no folder could be made for the restore", err)
	}
	defer func() { _, _ = linkSafeRemoveAll(r.tempDir) }()

	found, err := r.compare(ctx)
	if err != nil {
		return nil, "", restoreReadFailure(wt, "the worktree could not be compared with the snapshot", err)
	}
	if found.other != "" {
		if r.resuming && turn.making == nil {
			found.other += "; an earlier restore of it was stopped half way"
		}
		return notApplied(snapshotRestoreNotClean, found.other)
	}
	if len(r.remove)+len(r.create) > 0 || found.toStage {
		if err := r.write(ctx, found.toStage); err != nil {
			return nil, "", err
		}
	}
	if err := r.settled(); err != nil {
		return nil, "", err
	}
	res.Outcome, res.AlreadyRestored = snapshotRestoreRestored, found.holdsIt && turn.making == nil
	return res, "", nil
}

// halfRestoredError is the refusal of a worktree whose making was cut off in its
// restore, and that cannot be finished: somebody changed it since, or the snapshot is gone.
func halfRestoredError(commit, why string) error {
	return policyRefusal(ruleIncompleteKeepsWork, fmt.Sprintf(
		"this worktree was never finished: its saved work (commit %s) was only partly put back, and %s. Nothing was changed: save what is wanted, remove the folder, and ensure it again",
		shortCommit(commit), why))
}

// readPending reads whether a restore of this commit was cut off here. A file that
// cannot be read is none.
func (r *snapshotRestore) readPending() {
	if r.turn.making != nil {
		r.resuming = r.turn.making.resumed
		return
	}
	commit, _ := readAdminRecordFile(r.adminDir, restorePendingFile)
	r.resuming = commit == r.commit
}

func (r *snapshotRestore) writePending() error {
	if r.turn.making != nil {
		return r.turn.willRestore(r.commit, r.create)
	}
	return replaceAdminRecordFile(r.adminDir, restorePendingFile, []byte(r.commit+"\n"))
}

// settled follows a restore whose files are all there. The mark of a making stays
// until that is finished.
func (r *snapshotRestore) settled() error {
	if r.turn.making == nil {
		r.removePending()
		return nil
	}
	r.turn.making.restored = r.holds
	if err := r.turn.didPutInto(r.holds, r.holds); err != nil {
		return err
	}
	if !r.resuming {
		return nil
	}
	keep := map[string]bool{}
	for _, rel := range r.holds {
		keep[pathIdentityKey(rel)] = true
	}
	return r.turn.takeOutCopies(keep)
}

// undone follows a restore that put the folder back as it was.
func (r *snapshotRestore) undone() {
	if r.turn.making == nil {
		r.removePending()
	} else if err := r.turn.restoreUndone(r.create); err != nil {
		logLocalOnly("[worktree-restore] that %s is as it was could not be noted: %v", r.wt.Abs, err)
	}
}

func (r *snapshotRestore) removePending() {
	record, err := openAdminRecord(r.adminDir)
	if err == nil {
		err = record.remove(restorePendingFile)
		record.Close()
	}
	if err != nil {
		logLocalOnly("[worktree-restore] %s in %s was not deleted: %v", restorePendingFile, r.adminDir, err)
	}
}

// halfRestored is the snapshot commit that a restore which was cut off had begun to put
// into the finished worktree of adminDir, or "". It is none any more once the worktree
// is at another commit than head, where the snapshot cannot go, or the snapshot is gone.
// The only error is git's time running out.
func halfRestored(ctx context.Context, mainRepo, adminDir, head string) (string, error) {
	commit, err := readAdminRecordFile(adminDir, restorePendingFile)
	if err != nil || !gitShaPattern.MatchString(commit) {
		return "", nil
	}
	parent, err := snapshotGitCall{dir: mainRepo}.value(ctx, "rev-parse", "--verify", "--quiet", commit+"^1")
	if wtGitTimedOut(err) {
		return "", err
	}
	if err != nil || parent != head {
		return "", nil
	}
	return commit, nil
}

// restoreReadFailure is the error of a step before anything was written. Out of
// time stays a command error, like every read of an ensure.
func restoreReadFailure(wt resolvedWorktreePath, what string, err error) error {
	if wtGitTimedOut(err) {
		return fmt.Errorf("%s: %w", what, err)
	}
	return policyRefusal(ruleSnapshotRestoreFailed, what+": "+worktreeGitDetail(wt.Abs, err))
}

// readRestoreRef is the commit ref points at and its parents, or "" when there is
// no such ref.
func readRestoreRef(ctx context.Context, mainRepo, ref string) (commit string, parents []string, err error) {
	repo, err := openSnapshotRepo(mainRepo)
	if err != nil {
		return "", nil, err
	}
	if commit, err = repo.readRef(ctx, ref); err != nil || commit == "" {
		return "", nil, err
	}
	out, err := repo.git.value(ctx, "rev-list", "--parents", "-n", "1", commit)
	if err != nil {
		return "", nil, err
	}
	ids := strings.Fields(out)
	if len(ids) == 0 || ids[0] != commit {
		return "", nil, fmt.Errorf("git rev-list answered %q", out)
	}
	return commit, ids[1:], nil
}

// restoreFinding is what compare found in the worktree.
type restoreFinding struct {
	// other names a change that is not the snapshot's; nothing may be written.
	other string
	// holdsIt: every file is as the snapshot has it.
	holdsIt bool
	// toStage: what the snapshot had staged is to be staged.
	toStage bool
}

func otherChange(format string, args ...any) (restoreFinding, error) {
	return restoreFinding{other: fmt.Sprintf(format, args...)}, nil
}

// compare reads what the worktree holds against HEAD and W, and decides which
// files are to be removed and which created. It changes nothing there.
//
// "Clean" is not git's word alone: a file whose blob in HEAD is not in the form
// its attributes ask for reads as modified straight after the checkout. Such a
// file counts as HEAD's when its bytes are the ones git itself checks out.
func (r *snapshotRestore) compare(ctx context.Context) (restoreFinding, error) {
	var none restoreFinding
	operation, err := wtOperationInProgress(ctx, r.wt.Abs)
	if err != nil {
		return none, err
	}
	if operation != "" {
		return otherChange("the worktree is not idle: %s", operation)
	}
	if r.adminDir, err = wtAdminDir(ctx, r.mainRepo, r.wt.Abs); err != nil {
		return none, err
	}
	r.readPending()
	index, stagedIndex := filepath.Join(r.tempDir, "index"), filepath.Join(r.tempDir, "staged-index")
	for _, dst := range []string{index, stagedIndex} {
		if err := copyIndexKeepingTime(filepath.Join(r.adminDir, "index"), dst); err != nil {
			return none, err
		}
	}
	r.headIndex, r.wIndex = filepath.Join(r.tempDir, "head-index"), filepath.Join(r.tempDir, "saved-index")
	for file, commit := range map[string]string{r.headIndex: r.head, r.wIndex: r.commit} {
		if _, err := r.git(file).run(ctx, "read-tree", commit); err != nil {
			return none, err
		}
	}
	if _, err := showHiddenEdits(ctx, r.wt.Abs, index); err != nil {
		return none, err
	}
	saved, err := r.changesFromHead(ctx, r.commit)
	if err != nil {
		return none, err
	}

	untracked, err := r.git(index).run(ctx, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return none, err
	}
	changedFiles, err := changedTrackedFiles(ctx, r.git(index))
	if err != nil {
		return none, err
	}
	// Those of a new worktree are as this app's git left them, which is at another commit
	// when it could not check one out. That is reported, and is nobody's change.
	newWorktree := r.turn.making != nil
	if !newWorktree {
		sub, _, err := changedSubmodule(ctx, r.wt.Abs, index)
		if err != nil {
			return none, err
		}
		if sub != "" {
			return otherChange("the submodule %s holds changes", sub)
		}
	}
	stagedSomething, stagedDeletion := false, map[string]bool{}
	for _, rec := range changedFiles {
		fields := strings.SplitN(rec, " ", 9) // 1 XY sub mH mI mW hH hI path
		if len(fields) != 9 || fields[0] != "1" || len(fields[1]) != 2 {
			return otherChange("a file is in conflict")
		}
		if fields[3] == gitlinkMode || fields[4] == gitlinkMode {
			if newWorktree && fields[1][0] == '.' {
				continue
			}
			return otherChange("the submodule %s holds changes", fields[8])
		}
		stagedSomething = stagedSomething || fields[1][0] != '.'
		if fields[1][0] == 'D' {
			stagedDeletion[fields[8]] = true
		}
	}
	shown := map[string]bool{}
	for _, rel := range splitNul(untracked) {
		if stagedDeletion[rel] {
			continue // out of the index only; its content is compared below
		}
		if c, ok := saved[rel]; !ok || c.old.mode != absentMode {
			return otherChange("%s is not in the snapshot", rel)
		}
		shown[rel] = true
	}

	// Looked at before their content is read, so that an edit from now on shows.
	onDisk := map[string]fs.FileInfo{}
	replaced := map[string]bool{} // the paths of HEAD that W does not keep as they are
	for rel, c := range saved {
		info, err := r.lstatNoLinks(rel)
		if err != nil {
			return none, err
		}
		if info != nil {
			onDisk[rel] = info
		}
		if c.old.mode != absentMode {
			replaced[pathIdentityKey(rel)] = true
		}
	}
	var ignored []string
	for rel, c := range saved {
		info := onDisk[rel]
		// On a file system that ignores case, a file W renames by case alone stands
		// at its new name too.
		if c.old.mode != absentMode || info == nil || shown[rel] || replaced[pathIdentityKey(rel)] {
			continue
		}
		if info.Mode().IsRegular() || info.Mode()&fs.ModeSymlink != 0 {
			ignored = append(ignored, rel)
		}
	}
	sort.Strings(ignored)
	if err := r.forgetStats(ctx, index, onDisk); err != nil {
		return none, err
	}
	nowTree, renamed, err := worktreeTreeInto(ctx, r.wt.Abs, index, ignored, nil, maxSnapshotBytes)
	if err != nil {
		return none, err
	}
	if len(renamed) > 0 { // git cannot take it under its own name, so no snapshot holds it there
		return otherChange("%s is not in the snapshot", renamed[0].path)
	}
	now, err := r.changesFromHead(ctx, nowTree)
	if err != nil {
		return none, err
	}

	// Which of the changed files are only git's own checkout of HEAD.
	var changed []string
	for rel, c := range now {
		if c.old.mode != absentMode && c.old.mode == c.now.mode {
			changed = append(changed, rel)
		}
	}
	asCheckedOut, err := r.checkoutCopies(ctx, r.headIndex, "head", changed)
	if err != nil {
		return none, err
	}
	isHeads := func(rel string) bool {
		if _, ok := now[rel]; !ok {
			return true
		}
		copied, ok := asCheckedOut[rel]
		return ok && r.sameContent(copied, rel, false)
	}
	for rel := range now {
		if _, ok := saved[rel]; !ok && !isHeads(rel) {
			return otherChange("%s holds a change that is not in the snapshot", rel)
		}
	}

	ignoredHere := map[string]bool{}
	for _, rel := range ignored {
		ignoredHere[rel] = true
	}
	begun, err := r.begunFiles(ctx, saved, now, onDisk)
	if err != nil {
		return none, err
	}
	holdsIt, holdsSome := true, ""
	for rel, c := range saved {
		if c.now.mode != absentMode {
			r.holds = append(r.holds, rel)
		}
		gone := r.resuming && c.old.mode != absentMode && onDisk[rel] == nil
		if gone && refuseLinkedComponents(r.wt.Abs, path.Dir(rel)) == nil {
			r.gone = append(r.gone, rel)
		}
		if inTree, ok := now[rel]; ok && inTree.now == c.now {
			if !ignoredHere[rel] && !isHeads(rel) {
				holdsSome = rel
			}
			continue
		}
		holdsIt = false
		switch {
		case begun[rel] && !isHeads(rel):
			r.remove = append(r.remove, restoreFile{rel: rel, info: onDisk[rel], begun: true})
		case ignoredHere[rel]:
			files, seeded := filesOf(r.wt), false
			if have, _, rerr := files.read(rel, 2*maxSeedFileBytes); rerr == nil {
				if seeded, err = isRootCopy(ctx, r.mainRepo, files, rel, have); err != nil {
					return none, err
				}
			}
			if !seeded {
				return otherChange("%s is on disk with other content than the snapshot's", rel)
			}
			r.remove = append(r.remove, restoreFile{rel: rel, info: onDisk[rel], ignored: true})
		case gone:
		case !isHeads(rel):
			return otherChange("%s holds another change than the snapshot's", rel)
		case c.old.mode != absentMode && onDisk[rel] != nil:
			r.remove = append(r.remove, restoreFile{rel: rel, info: onDisk[rel]})
		}
		if c.now.mode != absentMode {
			r.create = append(r.create, rel)
		}
	}
	return r.conclude(ctx, stagedIndex, saved, holdsIt, holdsSome, stagedSomething)
}

// begunFiles is the files of W that git had only begun to write into the new worktree
// when it was stopped: they are named in the mark as not yet whole, and hold the
// beginning of W's version. In a finished worktree, where somebody may be at work, such a
// file is never taken for git's.
func (r *snapshotRestore) begunFiles(ctx context.Context, saved, now map[string]treeChange, onDisk map[string]fs.FileInfo) (map[string]bool, error) {
	begun := map[string]bool{}
	if !r.resuming || r.turn.making == nil {
		return begun, nil
	}
	mark := r.turn.making.mark
	var rels []string
	for _, rel := range mark.Files {
		if c, ok := saved[rel]; ok && mark.Digests[rel] == "" && onDisk[rel] != nil && now[rel].now != c.now {
			rels = append(rels, rel)
		}
	}
	copies, err := r.checkoutCopies(ctx, r.wIndex, "begun", rels)
	for _, rel := range rels {
		begun[rel] = copies[rel] != "" && r.sameContent(copies[rel], rel, true)
	}
	return begun, err
}

// conclude turns what compare read file by file into its finding.
func (r *snapshotRestore) conclude(ctx context.Context, stagedIndex string, saved map[string]treeChange, holdsIt bool, holdsSome string, stagedSomething bool) (restoreFinding, error) {
	if holdsIt {
		if !stagedSomething {
			return restoreFinding{holdsIt: len(saved) > 0 || r.staged == "", toStage: r.staged != ""}, nil
		}
		missing, err := r.notStaged(ctx, stagedIndex, saved)
		if err != nil {
			return restoreFinding{}, err
		}
		if missing != "" {
			return otherChange("other changes are staged, and not what the snapshot had staged of %s", missing)
		}
		return restoreFinding{holdsIt: true}, nil
	}
	if stagedSomething {
		return otherChange("changes are staged")
	}
	if holdsSome != "" && !r.resuming {
		return otherChange("%s holds the snapshot's change, and other files do not", holdsSome)
	}
	sort.Slice(r.remove, func(i, j int) bool { return r.remove[i].rel < r.remove[j].rel })
	sort.Strings(r.create)
	taken, err := r.pathInTheWay()
	if err != nil {
		return restoreFinding{}, err
	}
	if taken != "" {
		return otherChange("%s stands where the snapshot has a file", taken)
	}
	return restoreFinding{toStage: r.staged != ""}, nil
}

// notStaged is a path whose staged version is in the snapshot alone: another one is on
// disk, and the worktree's index, of which stagedIndex is a copy, has not that one either.
// "" when there is none. A path that is on disk as it was staged is not one, whatever is
// staged of it now: nothing of it is lost.
func (r *snapshotRestore) notStaged(ctx context.Context, stagedIndex string, saved map[string]treeChange) (string, error) {
	if r.staged == "" {
		return "", nil
	}
	tree, err := r.git(stagedIndex).value(ctx, "write-tree")
	if err != nil {
		return "", err
	}
	here, err := r.changesFromHead(ctx, tree)
	if err != nil {
		return "", err
	}
	staged, err := r.changesFromHead(ctx, r.staged)
	if err != nil {
		return "", err
	}
	var missing []string
	for rel, c := range staged {
		if saved[rel].now != c.now && here[rel].now != c.now {
			missing = append(missing, rel)
		}
	}
	if len(missing) == 0 {
		return "", nil
	}
	return slices.Min(missing), nil
}

// git is a call in the worktree on one of the restore's own indexes.
func (r *snapshotRestore) git(index string) snapshotGitCall {
	return snapshotGitCall{dir: r.wt.Abs, index: index}
}

func (r *snapshotRestore) full(rel string) string {
	return filepath.Join(r.wt.Abs, filepath.FromSlash(rel))
}

// treeEntry is a path in a tree: absentMode when it is not there.
type treeEntry struct{ mode, id string }

type treeChange struct{ old, now treeEntry }

// changesFromHead is every path whose entry in tree is not HEAD's. A submodule at
// another commit is left out: no snapshot holds its files, and measuring one
// refuses it unless the repository's own configuration hides it.
func (r *snapshotRestore) changesFromHead(ctx context.Context, tree string) (map[string]treeChange, error) {
	out, err := snapshotGitCall{dir: r.mainRepo}.run(ctx, "diff-tree", "-r", "-z", "--raw", "--no-renames", r.head, tree)
	if err != nil {
		return nil, err
	}
	recs := splitNul(out) // :<old mode> <new mode> <old id> <new id> <status>, then the path
	if len(recs)%2 != 0 {
		return nil, errors.New("git diff-tree answered an incomplete list")
	}
	changes := map[string]treeChange{}
	for i := 0; i < len(recs); i += 2 {
		f, rel := strings.Fields(strings.TrimPrefix(recs[i], ":")), recs[i+1]
		if len(f) != 5 {
			return nil, fmt.Errorf("git diff-tree answered %q", recs[i])
		}
		if f[0] == gitlinkMode && f[1] == gitlinkMode {
			continue
		}
		if f[0] == gitlinkMode || f[1] == gitlinkMode {
			return nil, fmt.Errorf("%s is a submodule on one side only", rel)
		}
		if !filepath.IsLocal(filepath.FromSlash(rel)) {
			return nil, fmt.Errorf("%q is not a path inside the worktree", rel)
		}
		changes[rel] = treeChange{old: treeEntry{f[0], f[2]}, now: treeEntry{f[1], f[3]}}
	}
	return changes, nil
}

// lstatNoLinks is what stands at rel, or nil when nothing does, or only through a
// link.
func (r *snapshotRestore) lstatNoLinks(rel string) (fs.FileInfo, error) {
	if dir := path.Dir(rel); dir != "." && refuseLinkedComponents(r.wt.Abs, dir) != nil {
		return nil, nil
	}
	info, err := os.Lstat(r.full(rel))
	if isNotThere(err) {
		return nil, nil
	}
	return info, err
}

// isNotThere is whether an lstat found nothing. ENOTDIR: a folder above it is a file.
func isNotThere(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// forgetStats makes git read the files of onDisk again instead of trusting the
// times in index, a copy. Without it the tree built from an unchanged file holds
// HEAD's blob on one occasion and the one its attributes ask for on another.
func (r *snapshotRestore) forgetStats(ctx context.Context, index string, onDisk map[string]fs.FileInfo) error {
	out, err := r.git(index).run(ctx, "ls-files", "-z", "--stage")
	if err != nil {
		return err
	}
	var entries strings.Builder
	for _, rec := range splitNul(out) {
		if _, rel, ok := strings.Cut(rec, "\t"); ok && onDisk[rel] != nil {
			entries.WriteString(rec + "\x00")
		}
	}
	if entries.Len() == 0 {
		return nil
	}
	call := r.git(index)
	call.stdin = entries.String()
	_, err = call.run(ctx, "update-index", "-z", "--index-info")
	return err
}

// checkoutCopies has git check rels out of index into a folder beside the indexes,
// and returns where each is. One git did not write is missing from it.
func (r *snapshotRestore) checkoutCopies(ctx context.Context, index, folder string, rels []string) (map[string]string, error) {
	copies := map[string]string{}
	if len(rels) == 0 {
		return copies, nil
	}
	dir := filepath.Join(r.tempDir, folder)
	_, err := r.checkoutIndex(ctx, index, rels, "--prefix="+filepath.ToSlash(dir)+"/")
	for _, rel := range rels {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if _, lerr := os.Lstat(full); lerr == nil {
			copies[rel] = full
		}
	}
	return copies, err
}

// checkoutIndex runs `git checkout-index` for rels, and never with -f: git then
// refuses a path that is taken. The network time limit, because a filter such as
// Git LFS downloads here.
func (r *snapshotRestore) checkoutIndex(ctx context.Context, index string, rels []string, args ...string) (string, error) {
	call := r.git(index)
	call.timeout = wtGitNetworkTimeout
	call.stdin = strings.Join(rels, "\x00") + "\x00"
	return call.run(ctx, append(append([]string{"checkout-index"}, args...), "-z", "--stdin")...)
}

// sameContent is whether the worktree's file rel is the file at want, a copy of the
// app's own, or, with partly, the beginning of it: what a write that stopped leaves.
func (r *snapshotRestore) sameContent(want, rel string, partly bool) bool {
	w, werr := os.Lstat(want)
	h, herr := os.Lstat(r.full(rel))
	if werr != nil || herr != nil || w.Mode().Type() != h.Mode().Type() {
		return false
	}
	if w.Mode()&fs.ModeSymlink != 0 {
		a, aerr := os.Readlink(want)
		b, berr := os.Readlink(r.full(rel))
		return aerr == nil && berr == nil && a == b
	}
	if !w.Mode().IsRegular() || h.Size() > w.Size() || (!partly && h.Size() != w.Size()) {
		return false
	}
	a, aerr := os.ReadFile(want)
	b, _, berr := filesOf(r.wt).read(rel, w.Size())
	return aerr == nil && berr == nil && bytes.HasPrefix(a, b) && (partly || len(a) == len(b))
}

// pathInTheWay is the first thing on disk that is not to be removed and stands
// where one of create, or a folder above it, goes; "" when there is none. It also
// fills newDirs.
func (r *snapshotRestore) pathInTheWay() (string, error) {
	going, emptied := map[string]bool{}, map[string]bool{}
	for _, f := range r.remove {
		going[pathIdentityKey(f.rel)] = true
	}
	for _, rel := range r.removedPaths() {
		for dir := path.Dir(rel); dir != "." && !emptied[pathIdentityKey(dir)]; dir = path.Dir(dir) {
			emptied[pathIdentityKey(dir)] = true
		}
	}
	r.newDirs = map[string]bool{}
	checked := map[string]bool{".": true}
	var checkDir func(rel string) (string, error)
	checkDir = func(rel string) (string, error) {
		if checked[rel] {
			return "", nil
		}
		checked[rel] = true
		if taken, err := checkDir(path.Dir(rel)); taken != "" || err != nil {
			return taken, err
		}
		info, err := os.Lstat(r.full(rel))
		if isNotThere(err) || (err == nil && going[pathIdentityKey(rel)]) {
			r.newDirs[rel] = true
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() || isWorktreeLink(info, r.full(rel)) {
			return rel, nil
		}
		if _, err := os.Lstat(filepath.Join(r.full(rel), ".git")); !isNotThere(err) {
			return rel, err
		}
		return "", nil
	}
	for _, rel := range r.create {
		if taken, err := checkDir(path.Dir(rel)); taken != "" || err != nil {
			return taken, err
		}
		info, err := os.Lstat(r.full(rel))
		if isNotThere(err) || (err == nil && going[pathIdentityKey(rel)]) {
			continue
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() || isWorktreeLink(info, r.full(rel)) {
			return rel, nil
		}
		// A folder is fine when removing the files W replaces empties it. One that is
		// empty already is not: nothing here removes it, and git makes no file over it.
		err = filepath.WalkDir(r.full(rel), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			inside, err := filepath.Rel(r.wt.Abs, p)
			if err != nil {
				return err
			}
			goes := going
			if d.IsDir() {
				goes = emptied
			}
			if !goes[pathIdentityKey(inside)] {
				return errFolderStays
			}
			return nil
		})
		if errors.Is(err, errFolderStays) {
			return rel, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", nil
}

// removedPaths is every file this restore, or the killed one before it, takes away.
func (r *snapshotRestore) removedPaths() []string {
	paths := slices.Clone(r.gone)
	for _, f := range r.remove {
		paths = append(paths, f.rel)
	}
	return paths
}

var errFolderStays = errors.New("the folder holds something that stays")

// write makes the worktree hold W, and puts it back when a step fails, also when that
// is because the time of the work is over.
func (r *snapshotRestore) write(ctx context.Context, stage bool) error {
	back := context.WithoutCancel(ctx)
	failed := func(step string, err error, left, notBack []string) error {
		why := step + ": " + worktreeGitDetail(r.wt.Abs, err)
		if len(left) > 0 {
			why += fmt.Sprintf("; left as somebody wrote it meanwhile: %s", strings.Join(left[:min(len(left), 5)], ", "))
		}
		if len(notBack) > 0 {
			return fmt.Errorf("restoring %s failed (%s), and the worktree could not be put back: %s; the snapshot is kept",
				r.commit, why, strings.Join(notBack[:min(len(notBack), 5)], "; "))
		}
		if !r.resuming { // what the killed restore wrote is still there
			r.undone()
		}
		return policyRefusal(ruleSnapshotRestoreFailed, why)
	}
	if stage {
		// git would refuse at the end; nothing needs to be written to know it.
		if _, err := os.Lstat(filepath.Join(r.adminDir, "index.lock")); !isNotThere(err) {
			return failed("the index could not be written", errors.New("another git command holds the index (index.lock)"), nil, nil)
		}
	}
	for i := range r.remove {
		f := &r.remove[i]
		if !f.ignored {
			continue
		}
		var err error
		if f.body, _, err = filesOf(r.wt).read(f.rel, 2*maxSeedFileBytes); err != nil {
			return failed(f.rel+" could not be read", err, nil, nil)
		}
	}
	if err := r.writePending(); err != nil {
		return failed("it could not be recorded", err, nil, nil)
	}

	worktreeRestoreBeforeWrite(r.wt.Abs)
	for i, f := range r.remove {
		if err := r.removeChecked(f); err != nil {
			left, notBack := r.putBack(back, r.remove[:i], false)
			return failed(f.rel+" could not be replaced", err, left, notBack)
		}
	}
	needed := map[string]bool{".": true} // a folder that is filled again stays the same one
	for _, rel := range r.create {
		for dir := path.Dir(rel); !needed[dir]; dir = path.Dir(dir) {
			needed[dir] = true
		}
	}
	for _, rel := range r.removedPaths() {
		for dir := path.Dir(rel); !needed[dir]; dir = path.Dir(dir) {
			if !r.removeEmptyDir(dir) {
				break
			}
		}
	}

	worktreeRestoreBeforeCreate(r.wt.Abs)
	// git on Windows takes a junction for a folder, and would write through it.
	for dir := range needed {
		if err := refuseLinkedComponents(r.wt.Abs, dir); dir != "." && err != nil {
			left, notBack := r.putBack(back, r.remove, false)
			return failed("the saved files could not be written", errors.New("the folder "+dir+" became a link"), left, notBack)
		}
	}
	if len(r.create) > 0 {
		_, err := r.checkoutIndex(notingGit(ctx), r.wIndex, r.create, "-u")
		if err == nil {
			err = r.checkCreated(ctx)
		}
		if err != nil {
			left, notBack := r.putBack(back, r.remove, true)
			return failed("the saved files could not be written", err, left, notBack)
		}
	}
	if stage {
		if err := r.stageAgain(ctx); err != nil {
			left, notBack := r.putBack(back, r.remove, true)
			return failed("what was staged could not be staged again", err, left, notBack)
		}
	}
	return nil
}

// stageAgain makes the index hold what was staged. That replaces all of it, so
// not once somebody staged or committed something: a staged version may exist
// nowhere else, and files of a new commit would read as staged for deletion.
func (r *snapshotRestore) stageAgain(ctx context.Context) error {
	head, err := r.git("").value(ctx, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	staged, err := r.git("").run(ctx, "diff-index", "--cached", "--name-only", "-z", r.head)
	if err != nil {
		return err
	}
	if head != r.head || staged != "" {
		return errors.New("somebody staged or committed files while the snapshot was being restored")
	}
	_, err = r.git("").run(notingGit(ctx), "restore", "--source="+r.staged, "--staged", "--", ".")
	return err
}

// errChangedMeanwhile is a file that is not the one that was checked any more.
var errChangedMeanwhile = errors.New("it changed while the snapshot was being restored")

// removeChecked removes one file, and never a folder or a file that is not the
// one that was checked. It is looked at and removed in one folder that stays open.
func (r *snapshotRestore) removeChecked(f restoreFile) error {
	folder, name, err := openStrictParentOf(r.wt.Root, r.full(f.rel))
	if refusal := (*strictRefusal)(nil); errors.As(err, &refusal) {
		return errors.New("a folder above it became a link")
	}
	if err != nil {
		return err
	}
	defer folder.Close()
	entry, err := folder.lstat(name)
	if err != nil {
		return err
	}
	var info fs.FileInfo
	if entry.kind == strictLink {
		info, err = os.Lstat(r.full(f.rel))
	} else {
		var file *os.File
		if file, info, err = folder.openRegular(name); err == nil {
			_ = file.Close()
		}
	}
	if refusal := (*strictRefusal)(nil); errors.As(err, &refusal) {
		return errChangedMeanwhile
	}
	if err != nil {
		return err
	}
	if info.Mode() != f.info.Mode() || info.Size() != f.info.Size() || !info.ModTime().Equal(f.info.ModTime()) {
		return errChangedMeanwhile
	}
	return folder.removeEntry(entry)
}

// removeEmptyDir removes the folder rel when nothing is in it, and says whether it did.
func (r *snapshotRestore) removeEmptyDir(rel string) bool {
	parent, name, err := openStrictParentOf(r.wt.Root, r.full(rel))
	if err != nil {
		return false
	}
	defer parent.Close()
	entry, err := parent.lstat(name)
	return err == nil && entry.kind == strictFolder && parent.removeEntry(entry) == nil
}

// checkCreated proves that every file of create is W's. The exit code alone does
// not: a git older than 2.30 answers 0 to `checkout-index --stdin` when it left a
// path out.
func (r *snapshotRestore) checkCreated(ctx context.Context) error {
	for _, rel := range r.create {
		if _, err := os.Lstat(r.full(rel)); err != nil {
			return err
		}
	}
	recs, err := changedTrackedFiles(ctx, r.git(r.wIndex))
	if err != nil {
		return err
	}
	created := map[string]bool{}
	for _, rel := range r.create {
		created[rel] = true
	}
	var differs []string
	for _, rec := range recs {
		fields := strings.SplitN(rec, " ", 9)
		if len(fields) != 9 || len(fields[1]) != 2 {
			return fmt.Errorf("git status answered %q", rec)
		}
		if fields[1][1] != '.' && created[fields[8]] {
			differs = append(differs, fields[8])
		}
	}
	// A filter that does not give back what it was given reads as a difference.
	copies, err := r.checkoutCopies(ctx, r.wIndex, "check", differs)
	if err != nil {
		return err
	}
	for _, rel := range differs {
		if !r.sameContent(copies[rel], rel, false) {
			return fmt.Errorf("%s is not as it was saved", rel)
		}
	}
	return nil
}

// putBack undoes a restore that stopped: it deletes the files that are W's, or
// the beginning of one, and makes removed again. created is whether git was asked
// to write the files of W; before that, one of them on disk is not this restore's.
// left are the paths where somebody else's file stands now; notBack is what could
// not be undone.
func (r *snapshotRestore) putBack(ctx context.Context, removed []restoreFile, created bool) (left, notBack []string) {
	cannot := func(rel string, err error) {
		notBack = append(notBack, rel+": "+worktreeGitDetail(r.wt.Abs, err))
	}
	if created {
		var present []string
		seen := map[string]fs.FileInfo{}
		for _, rel := range r.create {
			if info, err := r.lstatNoLinks(rel); err != nil {
				cannot(rel, err)
			} else if info != nil {
				present, seen[rel] = append(present, rel), info
			}
		}
		saved, cerr := r.checkoutCopies(ctx, r.wIndex, "undo", present)
		for _, rel := range present {
			switch {
			case saved[rel] == "":
				if cerr == nil {
					cerr = errors.New("git made no copy of it to compare with")
				}
				cannot(rel, cerr)
			case !r.sameContent(saved[rel], rel, true):
				left = append(left, rel)
			default:
				err := r.removeChecked(restoreFile{rel: rel, info: seen[rel]})
				if errors.Is(err, errChangedMeanwhile) {
					left = append(left, rel)
				} else if err != nil {
					cannot(rel, err)
				}
			}
		}
		dirs := make([]string, 0, len(r.newDirs))
		for dir := range r.newDirs {
			dirs = append(dirs, dir)
		}
		sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
		for _, dir := range dirs {
			r.removeEmptyDir(dir)
		}
	}

	var absent []string
	for _, f := range removed {
		if f.begun { // it was nobody's, and the next restore makes it whole
			continue
		}
		if info, err := r.lstatNoLinks(f.rel); err != nil {
			cannot(f.rel, err)
		} else if info != nil {
			if !slices.Contains(left, f.rel) {
				left = append(left, f.rel)
			}
		} else if !f.ignored {
			absent = append(absent, f.rel)
		} else if err := r.copyBack(f); err != nil {
			cannot(f.rel, err)
		}
	}
	if len(absent) > 0 {
		_, err := r.checkoutIndex(notingGit(ctx), r.headIndex, absent)
		for _, rel := range absent {
			if _, lerr := os.Lstat(r.full(rel)); lerr != nil {
				if err == nil {
					err = lerr
				}
				cannot(rel, err)
			}
		}
	}
	return left, notBack
}

// copyBack makes an ignored file again, as it was.
func (r *snapshotRestore) copyBack(f restoreFile) error {
	files := exposedFiles{wt: r.wt}
	return files.write(&exposedFile{worktreeSeedFile: worktreeSeedFile{File: f.rel}, body: f.body, info: f.info})
}
