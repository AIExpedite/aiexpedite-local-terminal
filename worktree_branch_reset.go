// File: worktree_branch_reset.go
// -----------------------------------------------------------------------------
// Moving a worktree's branch to its remote one, on request
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §4.4, "After a stage
// regeneration resets the remote branch").
//
// A regenerated feature's remote branch is reset to the default branch, but the
// local branch keeps the discarded commits, and createWorktree attaches a local
// branch unchanged. So the next run would start on those commits, and a plain
// push would publish them again.
//
// This is the one place the platform moves a ref. It runs only when the request
// carries `resetBranchToRemote`, only in the feature's own worktree and on the
// branch the request names, and only after this call fetched the target. Nothing
// is lost by it: a dirty tree and a file the move would overwrite refuse it, and
// an old tip that no remote ref holds is saved on a local `aix/rescue/...`
// branch first, which is never pushed. Its submodules are moved along with it
// (worktree_reset_submodules.go), and a copied file the target does not ignore
// is taken out (worktree_reset_ignored.go).
// -----------------------------------------------------------------------------

package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// worktreeResetBeforeMove runs right before the `git reset` that moves the branch.
// A test seam.
var worktreeResetBeforeMove = func() {}

// worktreeResetTarget is the remote-tracking ref a reset moves the branch to.
// Ref and Sha are empty when the remote has no such ref.
type worktreeResetTarget struct {
	Ref string // `<remote>/<branch>`
	Sha string
	// Remote is set when this call's fetch refreshed, and pruned, every
	// refs/remotes/<Remote>/* of the clone: one of those that holds a commit shows
	// that the remote does. Empty, only the target itself does. Another remote's
	// tracking refs never do: nothing here fetched them.
	Remote string
}

// freshWorktreeResetTarget is the remote's own branch, or else its default
// branch, as this call's fetch left it. ensureWorktree calls it after its general
// fetch succeeded and before it changes anything.
//
// That fetch brings only what the clone's refspec names, and a single-branch
// clone can hold an old tracking ref of any other branch
// (fetchWorktreeBaseBranch makes one). So unless the clone fetches every branch,
// each candidate is fetched by name, and one the remote no longer has is no
// target, whatever is left of it here.
func freshWorktreeResetTarget(ctx context.Context, mainRepo, remote, branch, defaultBranch string) (worktreeResetTarget, error) {
	fetchesAll, err := remoteFetchesEveryBranch(ctx, mainRepo, remote)
	if err != nil {
		return worktreeResetTarget{}, err
	}
	for _, name := range []string{branch, defaultBranch} {
		if name == "" {
			continue
		}
		ref := remote + "/" + name
		if !fetchesAll {
			ferr := fetchWorktreeBaseBranch(ctx, mainRepo, remote, name, ref+" may be out of date in this checkout")
			var refused *worktreePolicyError
			switch {
			case ferr == nil:
			case !errors.As(ferr, &refused):
				return worktreeResetTarget{}, ferr
			case refused.Rule == ruleBaseBranchMissing:
				continue
			default:
				return worktreeResetTarget{}, policyRefusal(ruleResetBlockedFetchFailed, refused.Detail)
			}
		}
		sha, rerr := wtRevParse(ctx, mainRepo, "refs/remotes/"+ref)
		if rerr != nil {
			return worktreeResetTarget{}, rerr
		}
		if sha != "" {
			target := worktreeResetTarget{Ref: ref, Sha: sha}
			if fetchesAll {
				target.Remote = remote
			}
			return target, nil
		}
	}
	return worktreeResetTarget{}, nil
}

// remoteFetchesEveryBranch reports whether a plain fetch of remote refreshes,
// and with --prune drops, every one of its branches: git's default refspec, and
// no negative one taking a branch out.
func remoteFetchesEveryBranch(ctx context.Context, mainRepo, remote string) (bool, error) {
	out, err := wtGit(ctx, mainRepo, "config", "--get-all", "remote."+remote+".fetch")
	if err != nil {
		if gitConfigKeyAbsent(err) {
			return false, nil
		}
		return false, err
	}
	refspecs := nonEmptyLines(out)
	return slices.Contains(refspecs, "+refs/heads/*:refs/remotes/"+remote+"/*") &&
		!slices.ContainsFunc(refspecs, func(r string) bool { return strings.HasPrefix(r, "^") }), nil
}

// noWorktreeResetTargetError is the refusal of a reset with nothing to reset to.
func noWorktreeResetTargetError(remote, branch, defaultBranch string) error {
	detail := fmt.Sprintf("%s has no branch %q", remote, branch)
	if defaultBranch == "" {
		return policyRefusal(ruleResetBlockedNoTarget, detail+", and the request named no default branch")
	}
	return policyRefusal(ruleResetBlockedNoTarget, fmt.Sprintf("%s and no branch %q", detail, defaultBranch))
}

// resetWorktreeBranchToRemote moves the branch checked out in wt to target, and
// returns the worktree's state after it. state is a strict read
// (wtReadStateStrict) of wt, on the branch the request named.
//
// A branch already at the target is synced and is not looked at further, so
// uncommitted files there refuse nothing. In a worktree this ensure created, no
// submodule is checked out yet: they are, at the target, once this returns.
func resetWorktreeBranchToRemote(ctx context.Context, mainRepo string, wt resolvedWorktreePath,
	req worktreeEnsureRequest, target worktreeResetTarget, state wtWorktreeState, res *worktreeEnsureResult) (wtWorktreeState, error) {
	if state.Head == "" {
		return state, errors.New("the worktree's HEAD could not be read, so its branch was not reset")
	}
	if !res.Created {
		finished, err := finishEarlierReset(ctx, mainRepo, wt, req, state, res)
		if err != nil {
			return state, err
		}
		if finished.Branch != state.Branch {
			return finished, wrongBranchError(finished, state.Branch)
		}
		state = finished
	}
	if state.Head == target.Sha {
		res.BranchSynced = true
		res.Notes = append(res.Notes, "branch already at "+target.Ref)
		return state, nil
	}
	if state.Dirty {
		return state, policyRefusal(ruleResetBlockedDirty, "uncommitted or untracked files: "+dirtySample(state))
	}
	submodules := &submoduleReset{}
	if !res.Created {
		var err error
		submodules, err = planSubmoduleReset(ctx, mainRepo, wt, req, state.Head, target.Sha, false)
		defer submodules.discardScratch()
		if err != nil {
			return state, err
		}
	}
	if err := submodules.haveAdded(ctx); err != nil {
		return state, err
	}
	// From here on past the network, so that little can change after these looks.
	// Fetching a submodule can have taken minutes, and a person may have worked in
	// the worktree meanwhile.
	now, err := readBranchState(ctx, wt.Abs)
	if err == nil {
		err = movedSince(state, now)
	}
	if err != nil {
		return state, err
	}
	if now.Dirty {
		return now, policyRefusal(ruleResetBlockedDirty, "uncommitted or untracked files: "+dirtySample(now))
	}
	// A stopped cherry-pick can leave the tree clean. The reset would drop its
	// marker but not its list, and a later --continue would put the rest of the
	// commits on the new history.
	operation, err := wtOperationInProgress(ctx, wt.Abs)
	if err != nil {
		return state, err
	}
	if operation != "" {
		return state, policyRefusal(ruleResetBlockedDirty, operation+", to be finished or aborted first")
	}
	// --keep protects changes to tracked files only: git overwrites an ignored
	// file without a word, and that may be a `.env` nobody has a copy of.
	inTheWay, err := pathsAResetWouldOverwrite(ctx, wt.Abs, state.Head, target.Sha, submodules.goesAway)
	if err != nil {
		return state, err
	}
	if len(inTheWay) > 0 {
		return state, policyRefusal(ruleResetBlockedIgnoredOverwrite, fmt.Sprintf(
			"%s adds files at paths already on disk: %s", target.Ref, strings.Join(inTheWay, ", ")))
	}
	exposed := &exposedFiles{}
	if !res.Created { // a new worktree holds no ignored file yet
		if exposed, err = planExposedFiles(ctx, mainRepo, wt, req, state.Head, target); err != nil {
			return state, err
		}
	}
	// The pattern stands for refs/remotes/<Remote>/* and nothing else: git fetches
	// no remote whose name holds a glob character, and the fetch pruned what a
	// remote named `<Remote>/<more>` keeps in there.
	onRemote := target.Sha
	if target.Remote != "" {
		onRemote = "--remotes=" + target.Remote
	}
	unsaved, err := wtGitRead(ctx, wt.Abs, "rev-list", "-n", "1", state.Head, "--not", onRemote)
	if err != nil {
		return state, err
	}
	oldTip := "a remote branch still holds that commit"
	if unsaved != "" {
		ref, rerr := validateRescueRef("aix/rescue/" + refComponentFromFolder(wt.FeatureFolder) +
			"/" + refComponentFromFolder(wt.RepoFolder))
		if rerr == nil {
			ref, rerr = createLocalRescueBranch(ctx, mainRepo, ref, state.Head)
		}
		if rerr != nil {
			return state, policyRefusal(ruleResetOldTipNotSaved, fmt.Sprintf(
				"the branch %s was not moved to %s, because the commit it is at, %s, is on no remote branch and could not be saved on a branch of its own: %s. Nothing was changed. See that the disk has free space, that the repository can be written to and that it has no branch called aix or aix/rescue, then start again",
				state.Branch, target.Ref, shortCommit(state.Head), worktreeGitDetail(mainRepo, rerr)))
		}
		res.RescueBranch = ref
		oldTip = "that commit is saved on " + ref
	}

	// Once started, the move runs to its end although the caller may have stopped
	// waiting: a git stopped in the middle leaves a half-moved tree and its index
	// lock, and every later ensure would refuse that tree as uncommitted work. git
	// has what is left of the limit of the turn's work (ctx), because a filter such
	// as Git LFS downloads here.
	moving := context.WithoutCancel(ctx)
	if err := submodules.prepare(moving); err != nil {
		return state, err
	}
	// The last look, as late as it can be: git moves whatever branch is checked out
	// when it runs, and only the commit of state is saved.
	putBack := func() error { return errors.Join(exposed.putBack(moving), submodules.putBack(moving)) }
	err = stillWhereRead(moving, wt.Abs, state)
	if err == nil {
		err = exposed.takeOut(moving)
	}
	if err != nil {
		if berr := putBack(); berr != nil {
			return state, fmt.Errorf("%w; %s", err, berr)
		}
		return state, err
	}
	if t := worktreeTurnOf(ctx); t != nil {
		t.resetting = &worktreeResetNote{From: state.Head, To: target.Sha, Target: target.Ref, OldTip: oldTip}
		defer func() { t.resetting = nil }()
	}
	worktreeResetBeforeMove()
	limit := worktreeWorkLimit
	if deadline, ok := ctx.Deadline(); ok {
		limit = time.Until(deadline)
	}
	_, resetErr := wtRunGitIn(notingGit(moving), wt.Abs, limit, "reset", "--keep", "--no-recurse-submodules", target.Sha)
	var left []string
	if head, err := wtRevParse(moving, wt.Abs, "HEAD"); err == nil && head == target.Sha {
		left = submodules.finish(moving)
	} else if err == nil && head == state.Head {
		if err := putBack(); err != nil {
			left = append(left, err.Error())
		}
	}
	// What the worktree holds now decides, not git's exit code: on Windows a
	// reset can stop part-way on a file another process holds open.
	after, readErr := readBranchState(moving, wt.Abs)
	if readErr != nil || after.Head != target.Sha || after.Branch != state.Branch || after.Dirty || len(left) > 0 {
		found := left
		if resetErr != nil {
			found = append(found, "git reset failed: "+worktreeGitDetail(wt.Abs, resetErr))
		}
		switch {
		case readErr != nil:
			found = append(found, "the worktree could not be read afterwards: "+worktreeGitDetail(wt.Abs, readErr))
		case after.Branch != state.Branch:
			found = append(found, wrongBranchDetail(after, state.Branch))
		case after.Head != target.Sha:
			found = append(found, "HEAD is at "+after.Head)
		}
		if after.Dirty {
			found = append(found, "uncommitted files: "+dirtySample(after))
		}
		if text := exposed.takenOut(); text != "" {
			found = append(found, text)
		}
		return after, policyRefusal(ruleResetIncomplete, fmt.Sprintf(
			"the branch was at %s (%s) and did not end clean at %s: %s",
			state.Head, oldTip, target.Ref, strings.Join(found, "; ")))
	}
	submodules.noteGit(res)
	exposed.report(res)
	res.BranchSynced, res.BranchReset = true, true
	res.BranchResetFrom, res.BranchResetTo, res.BranchResetTarget = state.Head, target.Sha, target.Ref
	return after, nil
}

// stillWhereRead errors when a worktree is no longer on the branch and the commit
// of state, an earlier read of it.
func stillWhereRead(ctx context.Context, path string, state wtWorktreeState) error {
	now, err := readWorktreeHead(ctx, path, true)
	if err == nil {
		err = now.headUnread()
	}
	if err != nil {
		return err
	}
	return movedSince(state, now)
}

// movedSince is the error of a worktree whose branch or commit changed between
// two reads, or nil. A branch with a new commit is no named refusal: the next
// ensure starts over, and saves that commit too.
func movedSince(state, now wtWorktreeState) error {
	if now.Branch != state.Branch {
		return wrongBranchError(now, state.Branch)
	}
	if now.Head != state.Head {
		return fmt.Errorf("the branch was not reset, because its commit changed from %s to %s meanwhile",
			state.Head, cmp.Or(now.Head, "one that cannot be read"))
	}
	return nil
}

// dirtySample names up to wtMaxDirtySample of a worktree's dirty paths, each
// with git's status letters.
func dirtySample(state wtWorktreeState) string {
	paths := make([]string, 0, len(state.DirtyPaths))
	for _, line := range state.DirtyPaths {
		paths = append(paths, strings.TrimSpace(line))
	}
	return strings.Join(paths, ", ")
}

// pathsAResetWouldOverwrite is up to wtMaxDirtySample paths on disk that stand
// where target adds a file, or where it needs a folder for one. The tree is
// clean, so git has no copy of what stands there: it is ignored. Files the
// target removes do not count (resetRemovesAllOf), nor does what goesAway reports:
// a submodule's files the reset takes out itself. On a volume that folds case, a
// file target renames by case only is reported too, which loses nothing.
func pathsAResetWouldOverwrite(ctx context.Context, worktree, head, target string, goesAway func(string) bool) ([]string, error) {
	out, err := wtGitReadRaw(ctx, worktree, "diff", "-z", "--name-status", "--no-renames", "--ignore-submodules=none",
		"--diff-filter=AD", head, target)
	if err != nil {
		return nil, err
	}
	var added []string
	removed := map[string]bool{}
	fields := strings.Split(out, "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		if fields[i] == "D" {
			removed[fields[i+1]] = true
		} else {
			added = append(added, fields[i+1])
		}
	}
	var inTheWay []string
	folders := map[string]bool{}
	for _, rel := range added {
		p, err := pathInTheWayOf(worktree, rel, folders, removed, goesAway)
		if err != nil {
			return nil, err
		}
		if p == "" || slices.Contains(inTheWay, p) {
			continue
		}
		if inTheWay = append(inTheWay, p); len(inTheWay) == wtMaxDirtySample {
			break
		}
	}
	return inTheWay, nil
}

// pathInTheWayOf is the first path on the way to rel (slash-separated, relative
// to worktree) that keeps a file from being created there: rel itself, or a
// parent that is not a real folder, a link to one included. "" when nothing
// does, or when the reset takes it away. folders remembers the parents already
// seen to be folders.
func pathInTheWayOf(worktree, rel string, folders, removed map[string]bool, goesAway func(string) bool) (string, error) {
	parts := strings.Split(rel, "/")
	for i := range parts {
		sub := strings.Join(parts[:i+1], "/")
		if folders[sub] && i < len(parts)-1 {
			continue
		}
		full := filepath.Join(worktree, filepath.FromSlash(sub))
		if goesAway(full) {
			return "", nil
		}
		info, err := os.Lstat(full)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("checking whether the reset would overwrite %s: %w", sub, err)
		}
		if i == len(parts)-1 || !info.IsDir() || isWorktreeLink(info, full) {
			if ours, err := resetRemovesAllOf(worktree, full, removed, goesAway); err != nil || ours {
				return "", err
			}
			return sub, nil
		}
		folders[sub] = true
	}
	return "", nil
}

// resetRemovesAllOf reports whether the file, or every file in the folder, at
// full is a tracked one that the target removes: the old branch had a folder
// where the target has a file, or the other way round. git has those, so they
// are in nobody's way. No link is followed.
func resetRemovesAllOf(worktree, full string, removed map[string]bool, goesAway func(string) bool) (bool, error) {
	all := true
	err := filepath.WalkDir(full, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() && goesAway(path) {
			return fs.SkipDir
		}
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(worktree, path)
		if err == nil && !removed[filepath.ToSlash(rel)] {
			all = false
			return fs.SkipAll
		}
		return err
	})
	if err != nil {
		return false, fmt.Errorf("checking whether the reset would overwrite %s: %w", full, err)
	}
	return all, nil
}
