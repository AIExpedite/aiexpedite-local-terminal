// File: worktree_ref_names.go
// -----------------------------------------------------------------------------
// The names of a clone's branches, and the disk git keeps them on
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §4.4 steps 1 and 2).
//
// git keeps a branch as a file named after it. Windows, and macOS as it comes, do
// not tell `Feature` from `feature`, so there:
//
//   - `Feature/Mine` and `feature/mine` are one file, and work on the one moves the
//     other, also where it is checked out (lookAtBranchNames refuses the second);
//   - a clone that has `Feature/Login` keeps `feature/x` in the folder `Feature`. All
//     is well until git packs its branches: then `feature/x` is called `Feature/x`, and
//     a worktree on it has no commit any more (putBackLostBranch).
//
// On every disk git keeps no `team/x` beside a branch `team`.
//
// Nothing here renames or deletes a person's branch.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// branchRef is one branch, or one tracking ref, without what its name starts with.
type branchRef struct{ name, sha string }

// branchNames is what lookAtBranchNames found.
type branchNames struct {
	// stored is the worktree's own branch under the name the disk gave it, when git
	// finds it under no other.
	stored branchRef
	notes  []string
}

// lookAtBranchNames refuses a NEW worktree whose branch this clone cannot keep apart
// from another one, or not beside it. entries are git's records of the worktrees.
// fresh says that this call's fetch brought every branch of the remote.
//
// A worktree that stands is never refused for its name: that would strand its work.
func lookAtBranchNames(ctx context.Context, mainRepo, remote, branch string, entries []gitWorktreeEntry, fresh bool) (branchNames, error) {
	var found branchNames
	local, onRemote, err := listBranchRefs(ctx, mainRepo, remote)
	if err != nil {
		return found, err
	}
	look := branchLook{ctx: ctx, mainRepo: mainRepo, branch: branch, local: local, folds: foldsBranchNames(gitRepositoryOf(ctx).shared)}
	look.checkedOut = func(name string) bool {
		return slices.ContainsFunc(entries, func(e gitWorktreeEntry) bool { return e.Branch == name })
	}
	here, err := look.twinsIn(local, true)
	if err != nil {
		return found, err
	}
	there, err := look.twinsIn(onRemote, false)
	if err != nil {
		return found, err
	}
	exists, existsThere := hasBranch(local, branch), hasBranch(onRemote, branch)
	if look.folds {
		switch {
		case here.twin != "":
			return found, policyRefusal(ruleBranchDiffersInCapitals, fmt.Sprintf(
				"This repository already has the branch %q. On this computer it and %q are the same branch to git. "+
					"Rename %q (git branch -m %s <new name>), or use exactly %q as the feature's branch.",
				here.twin, branch, here.twin, here.twin, here.twin))
		case there.twin != "" && existsThere:
			return found, policyRefusal(ruleBranchDiffersInCapitals, fmt.Sprintf(
				"%s has both %q and %q. On this computer they are the same branch to git, so it cannot tell them apart. "+
					"Rename one of them on %s and start again.", remote, there.twin, branch, remote))
		case there.twin != "":
			return found, policyRefusal(ruleBranchDiffersInCapitals, fmt.Sprintf(
				"%s already has the branch %q. On this computer it and %q are the same branch to git. "+
					"Rename %q on %s, or use exactly %q as the feature's branch.",
				remote, there.twin, branch, there.twin, remote, there.twin))
		}
		if !exists {
			found.stored = here.stored
		}
	} else if there.twin != "" {
		found.notes = append(found.notes, fmt.Sprintf(
			"%s also has the branch %q, and Windows and Mac computers cannot tell it from %q", remote, there.twin, branch))
	}
	if exists || found.stored.name != "" {
		return found, nil
	}

	if other := look.inTheWay(local, look.same); other != "" {
		return found, policyRefusal(ruleBranchNameInTheWay, fmt.Sprintf(
			"This clone has a branch named %q, and git cannot keep %q beside it. "+
				"Rename %q (git branch -m %s <new name>) and start again, or give the feature another branch.",
			other, branch, other, other))
	}
	// The remote's own disk decides there, so only the very same letters count.
	if other := look.inTheWay(onRemote, func(a, b string) bool { return a == b }); other != "" && !existsThere {
		if fresh {
			return found, policyRefusal(ruleBranchNameInTheWay, fmt.Sprintf(
				"%s has a branch named %q, and git cannot keep %q beside it, so the work could never be pushed. "+
					"Rename or delete %q on %s and start again, or give the feature another branch.",
				remote, other, branch, other, remote))
		}
		found.notes = append(found.notes, fmt.Sprintf(
			"%s had a branch named %q when it was last asked. While it has, %q cannot be pushed", remote, other, branch))
	}
	if other := look.folderTwin(local); look.folds && other != "" {
		found.notes = append(found.notes, fmt.Sprintf(
			"git stores the branch %q in the folder of %q, and can lose its name there. The app then puts it back. Rename %q to keep this from happening",
			branch, other, other))
	}
	return found, nil
}

// listBranchRefs is every branch of the clone, and every tracking ref of remote.
func listBranchRefs(ctx context.Context, mainRepo, remote string) (local, onRemote []branchRef, err error) {
	const heads = "refs/heads/"
	tracking := "refs/remotes/" + remote + "/"
	patterns := []string{heads}
	if remote != "" {
		patterns = append(patterns, tracking)
	}
	out, err := wtGitRead(ctx, mainRepo, append([]string{"for-each-ref", "--format=%(objectname) %(refname)"}, patterns...)...)
	if err != nil {
		return nil, nil, err
	}
	for _, line := range nonEmptyLines(out) {
		sha, ref, _ := strings.Cut(line, " ")
		if name, ok := strings.CutPrefix(ref, heads); ok {
			local = append(local, branchRef{name, sha})
		} else if name, ok := strings.CutPrefix(ref, tracking); ok && name != "HEAD" {
			onRemote = append(onRemote, branchRef{name, sha})
		}
	}
	return local, onRemote, nil
}

func hasBranch(refs []branchRef, name string) bool {
	return slices.ContainsFunc(refs, func(r branchRef) bool { return r.name == name })
}

// foldsBranchNames reports whether the clone whose shared git folder this is keeps its
// branches as files on a disk that does not tell capitals apart. `core.ignorecase` is
// only what was true where the clone was made.
func foldsBranchNames(shared string) bool {
	head, err := os.Stat(filepath.Join(shared, "HEAD"))
	if err != nil {
		return false
	}
	folded, err := os.Stat(filepath.Join(shared, "head"))
	if err != nil || !os.SameFile(head, folded) {
		return false
	}
	_, err = os.Lstat(filepath.Join(shared, "reftable"))
	return err != nil
}

// sameBranchFile reports whether two names are one file on a disk that does not tell
// capitals apart. macOS also takes `ü` and `u` with its dots added for one letter.
func sameBranchFile(a, b string) bool {
	if runtime.GOOS == "darwin" {
		a, b = norm.NFC.String(a), norm.NFC.String(b)
	}
	return strings.EqualFold(a, b)
}

// branchLook is one look at the names beside branch.
type branchLook struct {
	ctx              context.Context
	mainRepo, branch string
	local            []branchRef
	folds            bool
	checkedOut       func(name string) bool
}

func (l branchLook) same(a, b string) bool {
	return a == b || l.folds && sameBranchFile(a, b)
}

// branchTwins is who else has the name of the branch in other capitals.
type branchTwins struct {
	twin   string    // another branch
	stored branchRef // the branch itself, in the folder of another one
}

func (l branchLook) twinsIn(refs []branchRef, local bool) (branchTwins, error) {
	var twins branchTwins
	for _, r := range refs {
		if r.name == l.branch || !sameBranchFile(r.name, l.branch) {
			continue
		}
		ours := false
		if l.folds && !(local && l.checkedOut(r.name)) {
			var err error
			if ours, err = l.storedUnder(r, refs); err != nil {
				return twins, err
			}
		}
		if ours {
			twins.stored = r
		} else if twins.twin == "" {
			twins.twin = r.name
		}
	}
	return twins, nil
}

// storedUnder reports whether r is the branch itself. Its name then differs in the
// folders only, and each of those is spelled as another branch spells it. Once that
// other branch has been renamed, what shows it is that the branch has gone on from r.
func (l branchLook) storedUnder(r branchRef, refs []branchRef) (bool, error) {
	theirs, ours := strings.Split(r.name, "/"), strings.Split(l.branch, "/")
	last := len(ours) - 1
	if len(theirs) != len(ours) || theirs[last] != ours[last] {
		return false, nil
	}
	shared := true
	for i := range last {
		if theirs[i] == ours[i] {
			continue
		}
		folder := strings.Join(theirs[:i+1], "/") + "/"
		shared = shared && slices.ContainsFunc(refs, func(o branchRef) bool {
			return o.name != r.name && strings.HasPrefix(o.name, folder)
		})
	}
	if shared {
		return true, nil
	}
	for _, o := range refs {
		if o.name == l.branch {
			return wtIsAncestor(l.ctx, l.mainRepo, r.sha, o.sha)
		}
	}
	return false, nil
}

// inTheWay is the first name that is a whole leading part of the branch's, or that the
// branch's is a whole leading part of: git would need a file and a folder of one name.
func (l branchLook) inTheWay(refs []branchRef, same func(a, b string) bool) string {
	ours := strings.Split(l.branch, "/")
	for _, r := range refs {
		theirs := strings.Split(r.name, "/")
		if n := min(len(theirs), len(ours)); len(theirs) != len(ours) &&
			same(strings.Join(theirs[:n], "/"), strings.Join(ours[:n], "/")) {
			return r.name
		}
	}
	return ""
}

// folderTwin is the first branch in a folder that the branch's own differs from in
// capitals only.
func (l branchLook) folderTwin(refs []branchRef) string {
	ours := strings.Split(l.branch, "/")
	for _, r := range refs {
		theirs := strings.Split(r.name, "/")
		for i := range min(len(theirs), len(ours)) - 1 {
			if a, b := strings.Join(theirs[:i+1], "/"), strings.Join(ours[:i+1], "/"); a != b && sameBranchFile(a, b) {
				return r.name
			}
		}
	}
	return ""
}

// ─── a branch that lost its name ────────────────────────────────────────────

// headLogLimit is the most that is read of the log of a worktree's HEAD, one line for
// each commit made and each branch switched to.
const headLogLimit = 16 << 20

// putBackMessage is what git's own log says about the steps below.
const putBackMessage = "AI Expedite: branch put back"

// putBackLostBranch gives the branch of the worktree at path its commits back after git
// filed them under the same name in other capitals. It returns what to tell a person, or
// "" when there was nothing to put back or no proof of what was lost. state is a read of
// the worktree, which is out of date after a note. The files are not touched.
//
// The proof is the worktree's own log: it names the commit the worktree was at, and
// exactly one branch of that name in other capitals holds it. git checks once more that
// the branch is still where it was read.
func putBackLostBranch(ctx context.Context, mainRepo string, wt resolvedWorktreePath, adminDir string, state wtWorktreeState) (string, error) {
	if state.Branch == "" || adminDir == "" || !foldsBranchNames(gitRepositoryOf(ctx).shared) {
		return "", nil
	}
	moves := headMoves(adminDir)
	lost := lastCommitOf(moves)
	if state.Head != "" {
		// Somebody committed on the empty branch, so that commit has no history.
		if lost = commitCutOff(moves); lost == "" {
			return "", nil
		}
	}
	if lost == "" {
		return "", nil
	}
	local, _, err := listBranchRefs(ctx, mainRepo, "")
	if err != nil {
		return "", err
	}
	var stored []string
	for _, r := range local {
		if r.sha == lost && r.name != state.Branch && sameBranchFile(r.name, state.Branch) {
			stored = append(stored, r.name)
		}
	}
	if len(stored) != 1 {
		return "", nil
	}
	was, saved := strings.Repeat("0", len(lost)), ""
	if state.Head != "" {
		joined, err := wtIsAncestor(ctx, wt.Abs, lost, state.Head)
		if err != nil || joined {
			return "", err
		}
		ref, err := rescueRefOf(wt)
		if err == nil {
			saved, err = createLocalRescueBranch(ctx, mainRepo, ref, state.Head)
		}
		if err != nil {
			return "", fmt.Errorf("saving the commit that was made meanwhile: %w", err)
		}
		was = state.Head
	}
	if _, err := wtGit(ctx, wt.Abs, "update-ref", "-m", putBackMessage, "refs/heads/"+state.Branch, lost, was); err != nil {
		return "", err
	}
	look := branchLook{branch: state.Branch}
	because, remedy := "", ""
	others := slices.DeleteFunc(slices.Clone(local), func(r branchRef) bool { return r.name == stored[0] })
	if other := look.folderTwin(others); other != "" {
		because = fmt.Sprintf(" because this clone also has %q", other)
		remedy = fmt.Sprintf(" Rename %q to keep this from happening again.", other)
	}
	if saved != "" {
		return fmt.Sprintf("git had stored the branch %q as %q%s, and a commit was then made without the earlier ones. "+
			"The earlier commits are back. The later commit is saved on the branch %q, and what it contained shows as changes again.%s",
			state.Branch, stored[0], because, saved, remedy), nil
	}
	return fmt.Sprintf("git had stored the branch %q as %q%s. It was put back; no commit was lost.%s",
		state.Branch, stored[0], because, remedy), nil
}

// withLostBranchBack is state after putBackLostBranch, with its note: state itself when
// nothing was put back, else what readState says then. An error is a git that ran out of
// time, or the refusal of a worktree whose commits are known and could not be put back.
func withLostBranchBack(ctx context.Context, mainRepo string, wt resolvedWorktreePath, adminDir string, state wtWorktreeState,
	readState func(context.Context, string) (wtWorktreeState, error)) (wtWorktreeState, string, error) {
	if state.Head == "" {
		// Once more, because a read that ran out of time names no commit either.
		now, err := readWorktreeHead(ctx, wt.Abs, true)
		if err != nil {
			return state, "", err
		}
		state.Head, state.Branch, state.Detached = now.Head, now.Branch, now.Detached
	}
	note, err := putBackLostBranch(ctx, mainRepo, wt, adminDir, state)
	switch {
	case wtGitTimedOut(err):
		return state, "", err
	case err != nil:
		return state, "", policyRefusal(ruleBranchWithoutCommit, fmt.Sprintf(
			"The branch %q in this folder lost its commits, and the app could not put them back (%s). "+
				"The files are all still there. Look at git log --all in the folder, or ask for help before you change anything.",
			state.Branch, worktreeGitDetail(mainRepo, err)))
	case note == "":
		return state, "", nil
	}
	after, err := readState(ctx, wt.Abs)
	return after, note, err
}

// branchWithoutCommitError is the refusal of a worktree whose branch names no commit:
// git shows every file in it as new, and a run there would start without the history.
func branchWithoutCommitError(branch string) error {
	subject := "The commit that this folder is on cannot be read any more"
	if branch != "" {
		subject = fmt.Sprintf("The branch %q in this folder has no commit any more", branch)
	}
	return policyRefusal(ruleBranchWithoutCommit, subject+", and the app could not find out where its work went. "+
		"The files are all still there. Look at git log --all in the folder, or ask for help before you change anything.")
}

// headMove is one line of the log of a HEAD.
type headMove struct{ from, to string }

// headMoves is the log of a worktree's HEAD, oldest first, or nothing when it cannot be
// read.
func headMoves(adminDir string) []headMove {
	record, err := openAdminRecord(adminDir)
	if err != nil {
		return nil
	}
	defer record.Close()
	logs, err := record.dir("logs")
	if err != nil {
		return nil
	}
	defer logs.Close()
	file, _, err := logs.openFile("HEAD")
	if err != nil {
		return nil
	}
	defer file.Close()
	text, err := io.ReadAll(io.LimitReader(file, headLogLimit+1))
	if err != nil || len(text) > headLogLimit {
		return nil
	}
	var moves []headMove
	for line := range strings.Lines(string(text)) {
		// "<before> <after> <who> ..."
		from, rest, _ := strings.Cut(line, " ")
		to, _, _ := strings.Cut(rest, " ")
		if !gitShaPattern.MatchString(from) || !gitShaPattern.MatchString(to) {
			return nil
		}
		moves = append(moves, headMove{from, to})
	}
	return moves
}

func lastCommitOf(moves []headMove) string {
	if len(moves) == 0 || strings.Trim(moves[len(moves)-1].to, "0") == "" {
		return ""
	}
	return moves[len(moves)-1].to
}

// commitCutOff is the commit a worktree was at when a commit without a history was made
// in it, or "": its log then starts again from nothing, and never comes back to it.
func commitCutOff(moves []headMove) string {
	for i := len(moves) - 1; i > 0; i-- {
		if strings.Trim(moves[i].from, "0") != "" {
			continue
		}
		before := lastCommitOf(moves[:i])
		if slices.ContainsFunc(moves[i:], func(m headMove) bool { return m.to == before }) {
			return ""
		}
		return before
	}
	return ""
}
