// File: worktree_record_work.go
// -----------------------------------------------------------------------------
// The work that only git's record of a worktree holds, for a removal whose folder is gone,
// or does not lead to that record any more.
//
// The record goes at the end of such a removal, so what nothing else holds is saved first:
// commits and edits that were set aside on a rescue branch (rescueRecordCommits), and what
// was staged in a snapshot, as the owner of any other folder gets it back. What cannot be
// saved keeps the record: work in a submodule, whose whole repository is in there, and files
// with conflicts.
//
// A folder that is gone may have been moved. Nothing here can tell, so an answer that keeps
// the record names both ways on: `git worktree repair` for one that was moved, and
// `git worktree prune` for one that nobody needs. Neither is ever run here.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// movedOrNotNeeded is what a person does about a record whose folder is gone.
func movedOrNotNeeded(mainRepo string) string {
	return fmt.Sprintf("if somebody moved the folder, run git worktree repair <its new place> in %[1]s; if nobody needs what was in it, run git worktree prune in %[1]s", mainRepo)
}

// goneFolderDetail tells a person what the record of a folder that is gone holds.
func goneFolderDetail(mainRepo, holds string) string {
	return fmt.Sprintf("The folder is not on this computer any more, but git's record of it still holds work: %s. To go on, %s. Then choose Check again",
		holds, movedOrNotNeeded(mainRepo))
}

// recordWork is the record adminDir, of the worktree that stands or stood at wt.
type recordWork struct {
	mainRepo, adminDir string
	wt                 resolvedWorktreePath
	head               string // the commit its HEAD is at, "" for none
}

// saveWorkOfGoneFolder saves what the record holds and nothing else does, or turns res into
// the answer that says why the record stays. staged is the copy of what was staged, nil when
// there was nothing to copy.
func saveWorkOfGoneFolder(ctx context.Context, wt resolvedWorktreePath, mainRepo, adminDir string, req worktreeRemoveRequest,
	res *worktreeRemoveResult) (staged *worktreeSnapshot, kept bool) {
	keep := func(reason, code, holds string) (*worktreeSnapshot, bool) {
		res.Kept, res.KeptReason, res.KeptCode, res.Detail = true, reason, code, goneFolderDetail(mainRepo, holds)
		return nil, true
	}
	timedOut := func(err error) (*worktreeSnapshot, bool) {
		res.setBusy(worktreeBusyStatusTimeout, 0, err.Error())
		return nil, true
	}
	head, _, err := recordHead(ctx, mainRepo, adminDir, true)
	if err != nil {
		return timedOut(fmt.Errorf("the HEAD of git's record of %s could not be read: %w", wt.Abs, err))
	}
	pins := submodulePinSource{MainRepo: mainRepo, Remote: req.Remote, DefaultBranch: req.DefaultBranch, Head: head}
	if work := wtSubmoduleWork(ctx, wt.Abs, adminDir, pins, false); work != nil {
		if work.TimedOut {
			return timedOut(errors.New(work.Detail))
		}
		return keep(work.KeptReason, keptCodeSubmoduleWork, work.Detail)
	}
	if req.DiscardChanges && !req.SnapshotUncommitted {
		return nil, false // the person gave up what was not committed
	}
	if holds, err := submoduleEditsInRecord(ctx, adminDir); wtGitTimedOut(err) {
		return timedOut(err)
	} else if holds != "" {
		return keep(keptReasonUncommittedWork, keptCodeSubmoduleWork, holds)
	}
	record := recordWork{mainRepo: mainRepo, adminDir: adminDir, wt: wt, head: head}
	staged, err = record.saveStaged(ctx, res.RescueBranch)
	switch {
	case err == nil:
		return staged, false
	case wtGitTimedOut(err):
		return timedOut(err)
	case req.discardsUncommitted():
		logLocalOnly("[worktree-snapshot] %s is gone, and its owner discarded what was not committed: %v", wt.Abs, err)
		return nil, false
	case errors.Is(err, errUnresolvedConflicts):
		return keep(keptReasonUncommittedWork, keptCodeOperationInProgress, err.Error())
	}
	return keep(keptReasonUncommittedWork, keptCodeSnapshotFailed, err.Error())
}

// submoduleEditsInRecord says what the record holds of the files of its submodules, which
// nothing here can save: files that were staged, or a git operation that set edits aside.
// What cannot be read counts. err is a read that ran out of time.
func submoduleEditsInRecord(ctx context.Context, adminDir string) (holds string, err error) {
	submodules, _, err := findSubmoduleGitDirs(adminDir)
	if err != nil {
		return fmt.Sprintf("its submodules, which could not be listed (%v)", err), nil
	}
	for _, sub := range submodules {
		if adminRecordOperationStateError(sub.Dir) != nil {
			return fmt.Sprintf("a git operation in submodule %s that nobody finished, which may have set edits aside", sub.Name), nil
		}
		if !hasIndex(sub.Dir) {
			continue
		}
		differs, err := recordStagedDiffers(ctx, sub.Dir)
		if err != nil {
			return fmt.Sprintf("what is staged in submodule %s, which could not be read (%v)", sub.Name, err), wtTimeoutOnly(err)
		}
		if differs {
			return fmt.Sprintf("files that were staged in submodule %s and not committed", sub.Name), nil
		}
	}
	return "", nil
}

var errUnresolvedConflicts = errors.New("files with conflicts that nobody resolved, which cannot be saved as they are")

// saveStaged saves what is staged in the record when that is not what its HEAD has, unless
// a snapshot of this path has it already; that one is returned then. Where no commit is to
// compare with, all that is staged goes on a branch beside rescueRef, and nil is returned.
func (r recordWork) saveStaged(ctx context.Context, rescueRef string) (*worktreeSnapshot, error) {
	if _, err := os.Lstat(filepath.Join(r.adminDir, "index")); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if r.head != "" {
		if differs, err := recordStagedDiffers(ctx, r.adminDir); err == nil && !differs || wtGitTimedOut(err) {
			return nil, err
		}
	}
	failed := func(err error) error {
		return fmt.Errorf("files that were staged and not committed, which could not be saved: %w", err)
	}
	prefix, err := snapshotRefPrefixOf(r.wt)
	if err != nil {
		return nil, failed(err)
	}
	temp, err := snapshotTempDir(r.wt)
	if err != nil {
		return nil, failed(err)
	}
	s := &worktreeSnapshot{mainRepo: r.mainRepo, adminDir: r.adminDir, refPrefix: prefix, head: r.head, staged: true,
		tempDir: temp, index: filepath.Join(temp, "index")}
	defer s.cleanup()
	if err := copyIndexKeepingTime(filepath.Join(r.adminDir, "index"), s.index); err != nil {
		return nil, failed(err)
	}
	// In the main repository, which has the same objects: git reads nothing through a record
	// whose HEAD is damaged.
	index := snapshotGitCall{dir: r.mainRepo, index: s.index}
	out, err := index.run(ctx, "ls-files", "-z", "--unmerged")
	if err != nil {
		return nil, failed(err)
	}
	if out != "" {
		return nil, errUnresolvedConflicts
	}
	if s.stagedTree, err = index.value(ctx, "write-tree"); err != nil {
		return nil, failed(err)
	}
	name := r.wt.FeatureFolder + "/" + r.wt.RepoFolder
	if r.head == "" {
		commit, err := snapshotCommit(ctx, r.mainRepo, s.stagedTree, nil, "aix snapshot "+name+" (staged)", "@0 +0000")
		if err == nil {
			commit, err = createLocalRescueBranch(ctx, r.mainRepo, rescueRef+"-staged", commit)
		}
		if err != nil {
			return nil, failed(err)
		}
		logLocalOnly("[worktree-rescue] %s has no commit, and what was staged in it is saved on %s", r.wt.Abs, commit)
		return nil, nil
	}
	if found, err := r.snapshotWithStaged(ctx, prefix, s.stagedTree); err != nil || found != nil {
		return found, err
	}
	_, date, err := snapshotHeadFacts(ctx, r.mainRepo, r.head)
	if err != nil {
		return nil, failed(err)
	}
	// As for a folder that is there: HEAD first, then what is staged. The files are gone, so
	// what is staged stands for them too.
	staged, err := snapshotCommit(ctx, r.mainRepo, s.stagedTree, []string{r.head}, "aix snapshot "+name+" (staged)", date)
	if err == nil {
		s.commit, err = snapshotCommit(ctx, r.mainRepo, s.stagedTree, []string{r.head, staged}, "aix snapshot "+name, date)
	}
	if err == nil {
		out, err = snapshotGitCall{dir: r.mainRepo}.run(ctx, "diff", "--name-only", "-z", "--no-renames", "--ignore-submodules=none", r.head, s.commit)
	}
	if err != nil {
		return nil, failed(err)
	}
	for _, path := range splitNul(out) {
		s.pathCount++
		if len(s.paths) < maxSnapshotPaths && utf8.RuneCountInString(path) <= maxSnapshotPathLength {
			s.paths = append(s.paths, path)
		}
	}
	return s, s.createRef(ctx)
}

// snapshotWithStaged is the newest snapshot under prefix that was made at the commit r is at,
// its first parent, and whose second parent, which is what was staged, has tree. One made at
// another commit is no copy of this work: it cannot be put back here (restoreParkedSnapshot).
func (r recordWork) snapshotWithStaged(ctx context.Context, prefix, tree string) (*worktreeSnapshot, error) {
	refs, err := listSnapshotRefs(ctx, r.mainRepo, prefix)
	if err != nil {
		return nil, err
	}
	for _, ref := range refs {
		made, err := wtGitRead(ctx, r.mainRepo, "rev-parse", ref.commit+"^1", ref.commit+"^2^{tree}")
		if wtGitTimedOut(err) {
			return nil, err
		}
		if err == nil && slices.Equal(nonEmptyLines(made), []string{r.head, tree}) {
			return &worktreeSnapshot{ref: ref.name, commit: ref.commit, staged: true}, nil
		}
	}
	return nil, nil
}

// reportStagedOfRecord puts the copy that saveStaged made, or found, on the answer, unless a
// snapshot of the whole folder is on it.
func (res *worktreeRemoveResult) reportStagedOfRecord(s *worktreeSnapshot) {
	if s == nil || res.SnapshotRef == s.ref {
		return
	}
	if res.SnapshotRef != "" {
		logLocalOnly("[worktree-snapshot] %s: what was staged in it is saved on %s, beside %s", res.Path, s.ref, res.SnapshotRef)
		return
	}
	res.SnapshotRef, res.SnapshotCommit, res.Staged, res.NoSnapshotFound = s.ref, s.commit, true, false
	if s.stagedTree == "" {
		res.Recovered = true
		return
	}
	res.SnapshotPaths, res.SnapshotPathCount = s.paths, &s.pathCount
	res.ChecksPassed = append(res.ChecksPassed, "snapshot_ref_created")
}

// recordStagedDiffers is whether the index in the record adminDir stages anything that its
// HEAD does not have (adminRecordStagedChangesError).
func recordStagedDiffers(ctx context.Context, adminDir string) (bool, error) {
	_, err := wtGitRead(ctx, adminDir, "--git-dir="+adminDir, "--work-tree="+adminDir, "diff-index", "--cached", "--quiet", "HEAD", "--")
	var exitErr *exec.ExitError
	if !wtGitTimedOut(err) && errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return true, nil
	}
	return false, err
}

// rescueSetAsideEdits gives the edits that a stopped operation set aside, and that only the
// worktree's own git directory names, a branch beside rescueRef. git keeps them as a commit.
// It returns one of the branches, "" when there was nothing to save.
func rescueSetAsideEdits(ctx context.Context, mainRepo string, edits []string, rescueRef string) (string, error) {
	saved := ""
	for _, commit := range edits {
		if !gitShaPattern.MatchString(commit) {
			return saved, errors.New("edits that a stopped git operation set aside cannot be read, so they cannot be preserved")
		}
		there, err := wtGitRead(ctx, mainRepo, "rev-list", "--ignore-missing", "-n", "1", commit)
		if err != nil {
			return saved, fmt.Errorf("reading the edits that a stopped git operation set aside: %w", err)
		}
		if strings.TrimSpace(there) == "" {
			continue
		}
		branch, err := createLocalRescueBranch(ctx, mainRepo, rescueRef+"-set-aside", commit)
		if err != nil {
			return saved, err
		}
		logLocalOnly("[worktree-rescue] %s: the edits that a stopped git operation set aside are saved on %s", mainRepo, branch)
		saved = branch
	}
	return saved, nil
}
