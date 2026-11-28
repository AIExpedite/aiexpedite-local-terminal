// File: worktree_remove_proofs.go
// -----------------------------------------------------------------------------
// Two proofs `__worktree_remove__` runs before it deletes anything, for work
// the superproject's own state cannot see (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md
// §9.2). Both protect work that the removal used to delete.
//
// 1. A GIT OPERATION IN PROGRESS. A rebase, merge, cherry-pick, revert or am
//    that stopped part-way keeps its state in the worktree's OWN admin
//    directory, which the removal deletes. The one that loses a person's work
//    with nothing to show for it is `rebase --autostash`: while it is stopped
//    (an `edit` or `break` step, a failed `exec`), `git status` is clean and
//    the edits it stashed live ONLY in `<admin>/rebase-merge/autostash`. They
//    are not in `git stash list`. Measured on git 2.49: the dirty proof passes,
//    the folder and the admin record go, and the edits are gone.
//
// 2. A SUBMODULE'S WORK. A linked worktree keeps the repositories of its
//    submodules inside its admin directory, `<admin>/modules/<name>` (a name
//    holding a slash nests; a nested submodule lives under its parent's
//    `modules/`). The removal deletes that directory, so whatever only those
//    repositories hold is lost: a commit on a branch the submodule does not
//    have checked out, a stash, or a commit the superproject points at but
//    nobody pushed to the submodule's remote. The superproject's `git status`
//    sees none of these, and a `submodule.<name>.ignore` setting hides even an
//    edit. So each submodule repository is proved on its own.
//
// The kept REASON stays one the server already knows (`uncommitted_work`,
// `unpushed_work`); the finer cause travels as `keptCode` beside it, an
// additive answer field an older server ignores.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// Kept codes: the finer cause beside a kept reason. Persisted vocabulary, like
// the reasons (shared-constants WORKTREE_KEPT_CODES once that list exists).
const (
	keptCodeOperationInProgress = "operation_in_progress"
	keptCodeSubmoduleWork       = "submodule_work"
)

// Fixed bounds. Never derived from anything installed.
const (
	// maxSubmoduleGitDirs is how many submodule repositories one removal
	// proves. A worktree with more is kept: a proof that stops part-way is not
	// a proof.
	maxSubmoduleGitDirs = 64
	// maxSubmoduleNameDepth bounds the directories a slashed submodule name
	// can nest through before its repository is reached (`libs/a/b` is 3).
	maxSubmoduleNameDepth = 8
	// maxSubmoduleNesting bounds submodules inside submodules.
	maxSubmoduleNesting = 4
)

// worktreeOperationMarkers are the files and directories git keeps in a
// worktree's own git directory while an operation is stopped part-way, each
// with the name the answer gives it. Resolved through `git rev-parse
// --git-path` rather than joined by hand, so the layout is git's own answer.
var worktreeOperationMarkers = []struct {
	name, operation string
}{
	{"rebase-merge", "rebase"},
	{"rebase-apply", "rebase or am"},
	{"MERGE_HEAD", "merge"},
	{"CHERRY_PICK_HEAD", "cherry-pick"},
	{"REVERT_HEAD", "revert"},
	{"sequencer", "cherry-pick or revert sequence"},
	{"BISECT_START", "bisect"},
}

// wtOperationInProgress names the git operation stopped part-way in the
// worktree at path, or "" when there is none.
//
// An error is returned when the markers cannot be resolved, and the caller
// keeps the worktree: an unanswered question is not a "no".
func wtOperationInProgress(ctx context.Context, path string) (string, error) {
	args := []string{"rev-parse"}
	for _, m := range worktreeOperationMarkers {
		args = append(args, "--git-path", m.name)
	}
	out, err := wtGit(ctx, path, args...)
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	if len(lines) != len(worktreeOperationMarkers) {
		return "", fmt.Errorf("git rev-parse --git-path answered %d paths for %d markers", len(lines), len(worktreeOperationMarkers))
	}
	for i, line := range lines {
		marker := strings.TrimSpace(line)
		if marker == "" {
			return "", fmt.Errorf("git rev-parse --git-path answered nothing for %s", worktreeOperationMarkers[i].name)
		}
		if !filepath.IsAbs(marker) {
			marker = filepath.Join(path, marker)
		}
		if _, serr := os.Lstat(marker); serr == nil {
			m := worktreeOperationMarkers[i]
			return fmt.Sprintf("a %s is in progress (%s)", m.operation, m.name), nil
		} else if !os.IsNotExist(serr) {
			return "", fmt.Errorf("reading %s: %w", marker, serr)
		}
	}
	return "", nil
}

// submoduleGitDir is one submodule repository found under an admin directory.
type submoduleGitDir struct {
	// Dir is the repository's git directory.
	Dir string
	// Name is its path under `modules/`, slash-separated (the submodule's
	// name, with any parent submodules' names before it).
	Name string
}

// isGitDirectory reports whether dir looks like a git directory: a regular
// HEAD file and an objects directory, neither of them a link.
func isGitDirectory(dir string) bool {
	head, herr := os.Lstat(filepath.Join(dir, "HEAD"))
	objects, oerr := os.Lstat(filepath.Join(dir, "objects"))
	return herr == nil && oerr == nil && head.Mode().IsRegular() && objects.IsDir()
}

// findSubmoduleGitDirs lists the submodule repositories under
// `<adminDir>/modules`, nested ones included. A link is never followed: what a
// link points at is not inside the admin directory, so the removal's
// link-safe delete does not reach it either.
//
// overflow is true when there were more than maxSubmoduleGitDirs, or nesting
// went past the fixed bounds; the caller keeps the worktree then.
func findSubmoduleGitDirs(adminDir string) (dirs []submoduleGitDir, overflow bool, err error) {
	type frame struct {
		dir, name string
		nameDepth int
		nesting   int
	}
	stack := []frame{{dir: filepath.Join(adminDir, "modules")}}
	for len(stack) > 0 {
		f := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		entries, rerr := os.ReadDir(f.dir)
		if rerr != nil {
			if os.IsNotExist(rerr) {
				continue
			}
			return nil, false, rerr
		}
		for _, e := range entries {
			child := filepath.Join(f.dir, e.Name())
			info, lerr := os.Lstat(child)
			if lerr != nil {
				return nil, false, lerr
			}
			if !info.IsDir() || isWorktreeLink(info, child) {
				continue
			}
			name := e.Name()
			if f.name != "" {
				name = f.name + "/" + e.Name()
			}
			if isGitDirectory(child) {
				if len(dirs) == maxSubmoduleGitDirs {
					return dirs, true, nil
				}
				dirs = append(dirs, submoduleGitDir{Dir: child, Name: name})
				if f.nesting+1 > maxSubmoduleNesting {
					if _, nerr := os.Lstat(filepath.Join(child, "modules")); nerr == nil {
						return dirs, true, nil
					}
					continue
				}
				stack = append(stack, frame{dir: filepath.Join(child, "modules"), name: name, nesting: f.nesting + 1})
				continue
			}
			// A directory that is not a repository is one segment of a
			// slashed name (`libs` of `libs/sub`).
			if f.nameDepth+1 >= maxSubmoduleNameDepth {
				return dirs, true, nil
			}
			stack = append(stack, frame{dir: child, name: name, nameDepth: f.nameDepth + 1, nesting: f.nesting})
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
	return dirs, false, nil
}

// submoduleWork is the first piece of a submodule's work the removal would
// lose, or nothing.
type submoduleWork struct {
	// KeptReason is keptReasonUnpushedWork or keptReasonUncommittedWork.
	KeptReason string
	Detail     string
}

// wtSubmoduleWork proves every submodule repository of the worktree at wtAbs
// holds nothing the removal would lose. Returns nil when that holds.
//
// Commits: nothing reachable from the repository's own refs (branches, HEAD, a
// stash) may be missing from every remote-tracking ref and tag. Tags count as
// published, so a submodule pinned to a release tag is not mistaken for work.
// A commit fetched only by its id, on no branch and no tag, reads as unpushed
// and keeps the worktree; that errs on the side of the work.
//
// Files (only when checkFiles is set): the submodule's own `git status` is
// clean, with untracked files counted. A confirmed feature delete skips this,
// because the person was told uncommitted changes go; it never skips the
// commits.
//
// Anything that cannot be proved keeps the worktree.
func wtSubmoduleWork(ctx context.Context, wtAbs, adminDir string, checkFiles bool) *submoduleWork {
	dirs, overflow, err := findSubmoduleGitDirs(adminDir)
	if err != nil {
		return &submoduleWork{KeptReason: keptReasonUnpushedWork,
			Detail: "could not list the submodule repositories: " + err.Error()}
	}
	if overflow {
		return &submoduleWork{KeptReason: keptReasonUnpushedWork,
			Detail: fmt.Sprintf("more submodule repositories than this check proves (%d) or nested past its bounds", maxSubmoduleGitDirs)}
	}
	for _, sub := range dirs {
		out, gerr := wtGit(ctx, sub.Dir, "--git-dir="+sub.Dir,
			"rev-list", "-n", "1", "--all", "--not", "--remotes", "--tags")
		if gerr != nil {
			return &submoduleWork{KeptReason: keptReasonUnpushedWork,
				Detail: fmt.Sprintf("could not prove submodule %s is pushed: %v", sub.Name, gerr)}
		}
		if commit := strings.TrimSpace(out); commit != "" {
			return &submoduleWork{KeptReason: keptReasonUnpushedWork,
				Detail: fmt.Sprintf("submodule %s has commits on no remote (%s)", sub.Name, shortCommit(commit))}
		}
		if !checkFiles {
			continue
		}
		workTree, ok, terr := submoduleWorkTree(ctx, sub, wtAbs)
		if terr != nil {
			return &submoduleWork{KeptReason: keptReasonUncommittedWork,
				Detail: fmt.Sprintf("could not find the files of submodule %s: %v", sub.Name, terr)}
		}
		if !ok {
			// No checkout of this submodule: there are no files to lose.
			continue
		}
		status, serr := wtGit(ctx, workTree, "status", "--porcelain", "--untracked-files=all", "--ignore-submodules=none")
		if serr != nil {
			return &submoduleWork{KeptReason: keptReasonUncommittedWork,
				Detail: fmt.Sprintf("could not read the status of submodule %s: %v", sub.Name, serr)}
		}
		if dirty := nonEmptyLines(status); len(dirty) > 0 {
			return &submoduleWork{KeptReason: keptReasonUncommittedWork,
				Detail: fmt.Sprintf("submodule %s has %d uncommitted or untracked path(s)", sub.Name, len(dirty))}
		}
	}
	return nil
}

// submoduleWorkTree is where a submodule repository's files are checked out,
// read from its own `core.worktree`. ok is false when it has none, or none on
// disk. A work tree outside the superproject's worktree is an error: nothing
// is run there.
func submoduleWorkTree(ctx context.Context, sub submoduleGitDir, wtAbs string) (string, bool, error) {
	out, err := wtGit(ctx, sub.Dir, "--git-dir="+sub.Dir, "config", "--local", "--get", "core.worktree")
	if err != nil {
		// `git config --get` exits 1 when the key is unset: no checkout. Any
		// other failure is not an answer, and the caller keeps the worktree.
		var ge *wtGitError
		var ee *exec.ExitError
		if errors.As(err, &ge) && errors.As(ge.Err, &ee) && ee.ExitCode() == 1 {
			return "", false, nil
		}
		return "", false, err
	}
	workTree := strings.TrimSpace(out)
	if workTree == "" {
		return "", false, nil
	}
	if !filepath.IsAbs(workTree) {
		workTree = filepath.Join(sub.Dir, workTree)
	}
	workTree = filepath.Clean(workTree)
	if !isPathWithin(wtAbs, workTree) {
		return "", false, fmt.Errorf("its work tree %s is outside the worktree %s", workTree, wtAbs)
	}
	info, serr := os.Lstat(workTree)
	if serr != nil {
		if os.IsNotExist(serr) {
			return "", false, nil
		}
		return "", false, serr
	}
	if !info.IsDir() || isWorktreeLink(info, workTree) {
		return "", false, nil
	}
	return workTree, true, nil
}

// shortCommit is the first 12 characters of a commit id, for a detail line.
func shortCommit(commit string) string {
	if len(commit) > 12 {
		return commit[:12]
	}
	return commit
}
