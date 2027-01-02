// File: worktree_remove_proofs.go
// -----------------------------------------------------------------------------
// Two proofs `__worktree_remove__` runs before it deletes anything, for work
// the superproject's own state cannot see (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md
// §9.2.5 steps 6 and 7). Both protect work that the removal used to delete.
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
//    One stopped merge leaves no marker at all: a `git stash pop` that
//    conflicts leaves unmerged entries in the index and none of the markers
//    below (measured on git 2.49; the stash entry is kept). So the index is
//    asked too (wtUnmergedPaths), right after the markers.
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
//    A TAG IS NEITHER WORK NOR PROOF OF A PUSH. A tag made inside the
//    submodule's repository lives in the admin record and goes with it, so
//    counting tags as published (the first form of this proof) deleted a
//    commit on a branch that a local tag also reached. Tags are now left out
//    of both sides of the proof. What used to make a submodule pinned to a
//    release tag removable is the superproject's own record instead: the
//    commit its DEFAULT branch records for the submodule, and that commit's
//    history, count as published (subtractSubmodulePins). The default branch
//    moves on, usually to a release this clone never fetched (nothing fetches
//    a worktree's submodules), so the record it made at its merge base with
//    the worktree's HEAD counts too. Stated limit (plan §9.2.5 step 7): a
//    commit that ONLY a tag reaches is not counted as work.
//
// An owner's Discard runs a third, for a git repository of its own in the folder
// (wtNestedWork): the person gives up uncommitted files, never a commit.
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
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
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

// maxNestedRepositories is how many checkouts in one folder a discard proves
// (wtNestedWork). A folder with more is kept.
var maxNestedRepositories = 64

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
// keeps the worktree, or answers busy `status_timeout` when git ran out of
// time (wtGitTimedOut): an unanswered question is not a "no".
func wtOperationInProgress(ctx context.Context, path string) (string, error) {
	marker, operation, err := wtOperationMarker(ctx, path)
	if err != nil || marker == "" {
		return "", err
	}
	return fmt.Sprintf("a %s is in progress (%s)", operation, marker), nil
}

// wtOperationMarker is wtOperationInProgress with the marker it found and its
// operation apart.
func wtOperationMarker(ctx context.Context, path string) (name, operation string, err error) {
	args := []string{"rev-parse"}
	for _, m := range worktreeOperationMarkers {
		args = append(args, "--git-path", m.name)
	}
	out, err := wtGit(ctx, path, args...)
	if err != nil {
		return "", "", err
	}
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	if len(lines) != len(worktreeOperationMarkers) {
		return "", "", fmt.Errorf("git rev-parse --git-path answered %d paths for %d markers", len(lines), len(worktreeOperationMarkers))
	}
	gitDir := ""
	for i, line := range lines {
		marker := strings.TrimSpace(line)
		if marker == "" {
			return "", "", fmt.Errorf("git rev-parse --git-path answered nothing for %s", worktreeOperationMarkers[i].name)
		}
		if !filepath.IsAbs(marker) {
			marker = filepath.Join(path, marker)
		}
		if _, serr := os.Lstat(marker); serr == nil {
			m := worktreeOperationMarkers[i]
			return m.name, m.operation, nil
		} else if !os.IsNotExist(serr) {
			return "", "", fmt.Errorf("reading %s: %w", marker, serr)
		}
		gitDir = filepath.Dir(marker)
	}
	// In reftable these two are refs, not files.
	refs, err := refTableRefs(ctx, gitDir, "CHERRY_PICK_HEAD", "REVERT_HEAD")
	if err != nil {
		return "", "", err
	}
	for _, m := range worktreeOperationMarkers {
		if slices.ContainsFunc(refs, func(ref tableRef) bool { return ref.name == m.name }) {
			return m.name, m.operation, nil
		}
	}
	return "", "", nil
}

// wtUnmergedPaths reports whether the index of the worktree at path holds
// unmerged entries: a merge stopped on its conflicts. The removal calls it
// right after wtOperationInProgress, because the one stopped merge that leaves
// no marker is a `git stash pop` that conflicted, and the admin record the
// removal deletes holds that index.
//
// It is a read (wtGitReadRaw): GIT_OPTIONAL_LOCKS=0, which is also what git's
// own `--no-optional-locks` sets, so it never takes the index lock away from a
// person's git command.
//
// An error is returned when the index cannot be read, and the caller keeps the
// worktree, or answers busy `status_timeout` when git ran out of time
// (wtGitTimedOut): an unanswered question is not a "no".
func wtUnmergedPaths(ctx context.Context, path string) (bool, error) {
	out, err := wtGitReadRaw(ctx, path, "ls-files", "-u", "-z")
	if err != nil {
		return false, err
	}
	return out != "", nil
}

// submoduleGitDir is one submodule repository found under an admin directory.
type submoduleGitDir struct {
	// Dir is the repository's git directory.
	Dir string
	// Name is its path under `modules/`, slash-separated (the submodule's
	// name, with any parent submodules' names before it).
	Name string
	// ModuleName is the submodule's own name in its parent's `.gitmodules`:
	// Name without the names of the submodules it is nested in. For `b/c`, c
	// nested in b, it is `c`; for the slashed name `libs/a`, `libs/a`.
	ModuleName string
	// ParentDir is the git directory of the submodule this one is nested in,
	// or "" for a submodule of the worktree itself, whose parent is the main
	// repository.
	ParentDir string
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
		// local is the name below the nearest `modules/` directory, and parent
		// the git directory that `modules/` belongs to ("" at the top).
		local, parent string
		nameDepth     int
		nesting       int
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
			local := e.Name()
			if f.local != "" {
				local = f.local + "/" + e.Name()
			}
			if isGitDirectory(child) {
				if len(dirs) == maxSubmoduleGitDirs {
					return dirs, true, nil
				}
				dirs = append(dirs, submoduleGitDir{Dir: child, Name: name, ModuleName: local, ParentDir: f.parent})
				if f.nesting+1 > maxSubmoduleNesting {
					if _, nerr := os.Lstat(filepath.Join(child, "modules")); nerr == nil {
						return dirs, true, nil
					}
					continue
				}
				stack = append(stack, frame{dir: filepath.Join(child, "modules"), name: name, parent: child, nesting: f.nesting + 1})
				continue
			}
			// A directory that is not a repository is one segment of a
			// slashed name (`libs` of `libs/sub`).
			if f.nameDepth+1 >= maxSubmoduleNameDepth {
				return dirs, true, nil
			}
			stack = append(stack, frame{dir: child, name: name, local: local, parent: f.parent,
				nameDepth: f.nameDepth + 1, nesting: f.nesting})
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
	// TimedOut is true when the proof stopped because a git call ran out of
	// time (wtGitTimedOut): nothing was proved either way, so the removal
	// answers busy `status_timeout`, asked again later, rather than keeping
	// the folder for a person on a question git never answered.
	TimedOut bool
}

// submodulePinSource is what a submodule of the worktree itself needs to find
// its pins: the validated main repository, the request's remote and default
// branch, which name `refs/remotes/<remote>/<defaultBranch>` there, and the
// worktree's HEAD as the removal read it, whose merge base with that branch is
// the second place a pin is read. A nested submodule needs none of it
// (submoduleParentOf).
type submodulePinSource struct {
	MainRepo      string
	Remote        string
	DefaultBranch string
	Head          string
}

// wtSubmoduleWork proves every submodule repository of the worktree at wtAbs
// holds nothing the removal would lose. Returns nil when that holds.
//
// Commits: nothing reachable from the repository's own refs (branches, HEAD, a
// stash), tags left out, may be missing from every remote-tracking ref and
// from the history of the submodule's pins, the commits its parent's default
// branch records for it (subtractSubmodulePins). So a submodule pinned to a
// release tag is removable once the default branch records that pin, and stays
// removable after the default branch moves on; a commit fetched only by its
// id, on no branch, reads as unpushed and keeps the worktree unless the
// default branch records it; that errs on the side of the work.
//
// Files (only when checkFiles is set): the submodule's own `git status` is
// clean, with untracked files counted. A confirmed feature delete skips this,
// because the person was told uncommitted changes go; it never skips the
// commits.
//
// Anything that cannot be proved keeps the worktree, except a proof that ran
// out of time, which says so (submoduleWork.TimedOut): that one is answered
// busy instead.
func wtSubmoduleWork(ctx context.Context, wtAbs, adminDir string, pins submodulePinSource, checkFiles bool) *submoduleWork {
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
		if work := submoduleWorkOf(ctx, sub, wtAbs, pins, checkFiles); work != nil {
			return work
		}
	}
	return nil
}

// submoduleWorkOf is wtSubmoduleWork for the one submodule repository sub.
func submoduleWorkOf(ctx context.Context, sub submoduleGitDir, wtAbs string, pins submodulePinSource, checkFiles bool) *submoduleWork {
	commit, used, gerr := subtractSubmodulePins(ctx, sub, wtAbs, pins)
	if gerr != nil {
		return &submoduleWork{KeptReason: keptReasonUnpushedWork, TimedOut: wtGitTimedOut(gerr),
			Detail: fmt.Sprintf("could not prove submodule %s is pushed: %v", sub.Name, gerr)}
	}
	if commit != "" {
		detail := fmt.Sprintf("submodule %s has commits on no remote (%s)", sub.Name, shortCommit(commit))
		for i, pin := range used {
			sep := ", nor of "
			if i == 0 {
				sep = ", and not in the history of "
			}
			detail += sep + shortCommit(pin.Commit) + ", " + pin.About
		}
		return &submoduleWork{KeptReason: keptReasonUnpushedWork, Detail: detail}
	}
	if !checkFiles {
		return nil
	}
	workTree, ok, terr := submoduleWorkTree(ctx, sub, wtAbs)
	if terr != nil {
		return &submoduleWork{KeptReason: keptReasonUncommittedWork, TimedOut: wtGitTimedOut(terr),
			Detail: fmt.Sprintf("could not find the files of submodule %s: %v", sub.Name, terr)}
	}
	if !ok {
		// No checkout of this submodule: there are no files to lose.
		return nil
	}
	// Everything in it, whatever the settings leave out of a status: this is work.
	dirty, serr := worktreeStatus(ctx, workTree, true, false)
	if unopened := unopenedFolderOf(serr); unopened != nil {
		at, err := filepath.Rel(wtAbs, workTree)
		if err != nil {
			at = sub.Name
		}
		return &submoduleWork{KeptReason: keptReasonUncommittedWork, Detail: unopenedFolderDetail(unopened.in(filepath.ToSlash(at)))}
	}
	if serr != nil {
		return &submoduleWork{KeptReason: keptReasonUncommittedWork, TimedOut: wtGitTimedOut(serr),
			Detail: fmt.Sprintf("could not read the status of submodule %s: %v", sub.Name, serr)}
	}
	if len(dirty) > 0 {
		return &submoduleWork{KeptReason: keptReasonUncommittedWork,
			Detail: fmt.Sprintf("submodule %s has %d uncommitted or untracked path(s)", sub.Name, len(dirty))}
	}
	hidden, _, herr := lookBehindStatus(ctx, worktreePathAt(workTree), workTree, sub.Dir)
	if herr != nil {
		return &submoduleWork{KeptReason: keptReasonUncommittedWork, TimedOut: wtGitTimedOut(herr),
			Detail: fmt.Sprintf("could not read the files of submodule %s: %v", sub.Name, herr)}
	}
	if note := hiddenEditsNote(hidden); note != "" {
		return &submoduleWork{KeptReason: keptReasonUncommittedWork, Detail: fmt.Sprintf("in submodule %s, %s", sub.Name, note)}
	}
	return nil
}

// wtNestedWork proves that no git repository of its own in the worktree at wtAbs
// holds a commit a removal would lose. It returns "" when that holds, and else what
// it found: git's status says of such a repository at most that it is there. An
// error is a folder that could not be searched, or a read that ran out of time.
//
// What git ignores is not looked at, as in every removal, but for recorded: the folders
// that the worktree's index has as submodules, and where a repository stands that the main
// one does not know. adminDir is the worktree's own git directory, whose submodules have
// their own proof (wtSubmoduleWork).
//
// wtAbs is where the files are now: after the rename to the trash that is the entry. A
// submodule's own settings still name the folder it came from, so the search names
// both the git directory and the files, and never looks into a submodule by itself.
func wtNestedWork(ctx context.Context, wtAbs, adminDir string, recorded ...string) (string, error) {
	type checkout struct {
		dir, gitDir string
		read        gitReader
	}
	checkouts, found := []checkout{{wtAbs, adminDir, knownRepository(adminDir)}}, 0
	records := filepath.Dir(adminDir)
	named := func(dir string) string {
		if rel, err := filepath.Rel(wtAbs, dir); err == nil {
			return filepath.ToSlash(rel)
		}
		return dir
	}
	unproved := func(dir string, err error) (string, error) {
		return fmt.Sprintf("could not prove that %s, a git repository of its own, is pushed: %v", named(dir), err), wtTimeoutOnly(err)
	}
	lost := func(dir, gitDir, commonDir string, read gitReader) (string, error) {
		commit, err := nestedRepositoryCommit(ctx, wtAbs, dir, gitDir, commonDir, read)
		if err != nil {
			return unproved(dir, err)
		}
		if commit != "" {
			return fmt.Sprintf("%s is a git repository of its own, with a commit that only it holds (%s)", named(dir), shortCommit(commit)), nil
		}
		return "", nil
	}
	for i := 0; i < len(checkouts); i++ {
		at := checkouts[i]
		nested, bare, err := nestedRepositories(ctx, at.dir, at.gitDir, at.read)
		if err != nil {
			return "", fmt.Errorf("could not look for git repositories in %s: %w", at.dir, err)
		}
		if i == 0 {
			for _, rel := range recorded {
				if dir := filepath.Join(wtAbs, filepath.FromSlash(rel)); !slices.Contains(nested, dir) {
					nested = append(nested, dir)
				}
			}
		}
		if found += len(nested) + len(bare); found > maxNestedRepositories {
			return fmt.Sprintf("more git repositories in %s than this check proves (%d)", wtAbs, maxNestedRepositories), nil
		}
		for _, dir := range bare {
			read, done, err := nestedRepository(ctx, dir, dir)
			if err != nil {
				return unproved(dir, err)
			}
			why, err := lost(dir, dir, dir, read)
			done()
			if why != "" {
				return why, err
			}
		}
		for _, dir := range nested {
			gitDir, commonDir, ok := resolveGitDirs(dir)
			if !ok {
				return fmt.Sprintf("could not read the .git of %s", named(dir)), nil
			}
			if _, serr := os.Lstat(gitDir); errors.Is(serr, fs.ErrNotExist) {
				continue // a pointer to nothing: there is no history to lose
			}
			read, done, err := nestedRepository(ctx, gitDir, commonDir)
			if err != nil {
				return unproved(dir, err)
			}
			defer done() // what is in it is looked at too, in a later round
			checkouts = append(checkouts, checkout{dir, gitDir, read})
			if dirWithin(filepath.Join(at.gitDir, "modules"), gitDir) || isInnerWorktree(records, gitDir, named(dir)) {
				continue
			}
			if why, err := lost(dir, gitDir, commonDir, read); why != "" {
				return why, err
			}
		}
	}
	return "", nil
}

// nestedRepositoryCommit is a commit that goes with the folder at wtAbs and that
// only the repository checked out at dir, in that folder, holds. It is "" when there
// is none.
//
// A repository whose git directory is in the folder goes with it, so it gets a
// submodule's proof, with no pins: each commit must be on a remote of its own. Any
// other keeps its commits where its git directory is. That is a worktree of another
// repository, and only its detached HEAD can hold a commit that nothing there names.
func nestedRepositoryCommit(ctx context.Context, wtAbs, dir, gitDir, commonDir string, read gitReader) (string, error) {
	if !dirWithin(wtAbs, commonDir) {
		if gitDir == commonDir {
			return "", nil
		}
		out, err := read(ctx, dir, nil, "rev-list", "-n", "1", "--ignore-missing", "HEAD", "--not", "--branches", "--remotes", "--tags")
		return strings.TrimSpace(out), err
	}
	commit, err := unpublishedCommit(ctx, gitDir, read)
	if err != nil || commit != "" {
		return commit, err
	}
	submodules, overflow, err := findSubmoduleGitDirs(gitDir)
	if err == nil && overflow {
		err = fmt.Errorf("more than %d submodules, or nested too deep", maxSubmoduleGitDirs)
	}
	for _, sub := range submodules {
		if err != nil || commit != "" {
			break
		}
		readSub, done, serr := nestedRepository(ctx, sub.Dir, sub.Dir)
		if serr != nil {
			return "", fmt.Errorf("its submodule %s: %w", sub.Name, serr)
		}
		commit, err = unpublishedCommit(ctx, sub.Dir, readSub)
		done()
	}
	return commit, err
}

// nestedRepositories is every folder in the checkout at dir, of the repository at gitDir
// that read reads, that holds a `.git`, and every one that is a git directory itself,
// such as a bare repository, but nothing that git ignores. git names a repository, whole,
// only when its index has no file of that folder, so it is asked with an index that does
// not exist. One that it cannot read, and a bare one, it lists file by file.
//
// A bare one whose files are all committed here goes uncounted: a test's fixture stays
// in that commit.
func nestedRepositories(ctx context.Context, dir, gitDir string, read gitReader) (nested, bare []string, err error) {
	nowhere, err := emptyGitFolder()
	if err != nil {
		return nil, nil, err
	}
	filesAt := func(index string) []string {
		return []string{"GIT_WORK_TREE=" + filepath.ToSlash(dir), "GIT_INDEX_FILE=" + filepath.ToSlash(index)}
	}
	out, err := read(ctx, dir, filesAt(filepath.Join(nowhere, "index")), "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, nil, err
	}
	// A repository behind a link stays where it is, whatever becomes of the folder.
	files := newLinksIn(dir).without(splitNul(out))
	for _, folder := range foldersOf(files) {
		there, err := isOnDisk(dir, folder+"/.git")
		if err != nil {
			return nil, nil, err
		}
		if there {
			nested = append(nested, filepath.Join(dir, filepath.FromSlash(folder)))
		}
	}
	var gitDirs []string
	for _, file := range files {
		folder := path.Dir(file)
		if path.Base(file) == "HEAD" && isGitDirectory(filepath.Join(dir, filepath.FromSlash(folder))) {
			gitDirs = append(gitDirs, folder)
		}
	}
	if gitDirs == nil {
		return nested, nil, nil
	}
	out, err = read(ctx, dir, filesAt(filepath.Join(gitDir, "index")),
		"status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames", "--ignore-submodules=all")
	if err != nil {
		return nil, nil, err
	}
	for _, folder := range gitDirs {
		if slices.ContainsFunc(splitNul(out), func(entry string) bool { // two letters, a space and the path
			return len(entry) > 3 && (folder == "." || strings.HasPrefix(entry[3:], folder+"/"))
		}) {
			bare = append(bare, filepath.Join(dir, filepath.FromSlash(folder)))
		}
	}
	return nested, bare, nil
}

// submoduleUnpublishedCommit is one commit of the submodule repository at dir
// that only this repository holds, or "" when there is none:
//
//	git --git-dir=<dir> rev-list -n 1 --exclude=refs/tags/* --all --not --remotes [<pin>...]
//
// `--all` is every ref and HEAD, so a branch that is not checked out, a
// detached HEAD and a stash all count. The `--exclude` applies to that `--all`
// only (git clears the pattern there), so tags are left out of the work AND,
// unlike the first form of this proof (`--not --remotes --tags`), out of the
// proof: a tag made in this repository lives in the admin record the removal
// deletes, so it shows nothing was pushed, and a commit a branch reaches still
// counts when a local tag reaches it too. Each pin is subtracted with its
// history.
func submoduleUnpublishedCommit(ctx context.Context, dir string, pins ...string) (string, error) {
	return unpublishedCommit(ctx, dir, knownRepository(dir), pins...)
}

// submoduleUnpublishedCommitIn is submoduleUnpublishedCommit for a repository whose
// files may no longer be where its own core.worktree says: git first enters that
// folder, and ends when it is gone. workTree is a folder that exists.
func submoduleUnpublishedCommitIn(ctx context.Context, dir, workTree string, pins ...string) (string, error) {
	known := knownRepository(dir)
	return unpublishedCommit(ctx, dir, func(ctx context.Context, dir string, env []string, args ...string) (string, error) {
		return known(ctx, dir, append(env, "GIT_WORK_TREE="+filepath.ToSlash(workTree)), args...)
	}, pins...)
}

// unpublishedCommit is submoduleUnpublishedCommit for the repository that read reads.
func unpublishedCommit(ctx context.Context, dir string, read gitReader, pins ...string) (string, error) {
	out, err := read(ctx, dir, nil, append([]string{"rev-list", "-n", "1", "--exclude=refs/tags/*", "--all", "--not", "--remotes"}, pins...)...)
	return strings.TrimSpace(out), err
}

// submodulePin is one commit a submodule's parent records for it on the
// parent's default branch, with what it is, for a detail line.
type submodulePin struct {
	Commit string
	About  string
}

// subtractSubmodulePins is submoduleUnpublishedCommit for sub with its pins
// subtracted: the commits its parent's DEFAULT branch records for it, in this
// order.
//
//  1. What the default branch records for it now: `<defaultRef>:<path>`.
//  2. What the default branch recorded for it at the merge base of the parent
//     checkout's HEAD with it. The default branch moves on, usually to a
//     release this clone never fetched, since nothing fetches a worktree's
//     submodules. Without this record, a submodule pinned to a release that
//     only a tag reaches stopped being removable at the first bump, and
//     `submodule_work` has no Discard.
//
// Both are records the default branch made, never one only a feature branch
// made. The merge base is in the default branch's history, so a feature's own
// commit is the merge base only once the default branch has merged it, and then
// it is the default branch's history too. That is the standard the
// superproject's own unpushed proof applies (wtUnpushedCommits: with no
// upstream, a HEAD that `<remote>/<default>` reaches counts as pushed). A
// record that only a feature branch holds is never read: it can name any
// commit, including the one whose only copy this removal would delete.
//
// A pin only takes commits OUT of the answer, so each record is read only
// while a commit is left: a submodule whose every commit a remote ref reaches
// costs one git call, not the several more that finding and using its pins
// take.
//
// left is the commit still left, or "", and used the pins that were
// subtracted. A failure to find or read a pin is "no such pin", never an error
// (pinAt), except a read that ran out of time: that is returned, because it
// says nothing about a pin, and the removal answers it busy rather than
// keeping the folder on a pin it never read (wtGitTimedOut).
func subtractSubmodulePins(ctx context.Context, sub submoduleGitDir, wtAbs string, src submodulePinSource) (string, []submodulePin, error) {
	left, err := submoduleUnpublishedCommit(ctx, sub.Dir)
	if err != nil || left == "" {
		return left, nil, err
	}
	parent, ok, err := submoduleParentOf(ctx, sub, wtAbs, src)
	if err != nil || !ok {
		return left, nil, err
	}
	var used []submodulePin
	// subtract adds pin to the ones used and asks again, all of them at once.
	subtract := func(pin submodulePin) (string, error) {
		used = append(used, pin)
		commits := make([]string, 0, len(used))
		for _, p := range used {
			commits = append(commits, p.Commit)
		}
		return submoduleUnpublishedCommit(ctx, sub.Dir, commits...)
	}
	// 1. The default branch's record now.
	commit, err := parent.pinAt(ctx, sub, parent.defaultRef)
	if err != nil {
		return left, used, err
	}
	if commit != "" {
		left, err = subtract(submodulePin{Commit: commit,
			About: "the commit " + parent.defaultName + " records for it"})
		if err != nil || left == "" {
			return left, used, err
		}
	}
	// 2. Its record at the merge base with the parent checkout's HEAD, when that
	// is another commit.
	base, err := parent.mergeBase(ctx)
	if err != nil || base == "" {
		return left, used, err
	}
	commit, err = parent.pinAt(ctx, sub, base)
	if err != nil {
		return left, used, err
	}
	if commit != "" && (len(used) == 0 || used[0].Commit != commit) {
		left, err = subtract(submodulePin{Commit: commit,
			About: "the commit " + parent.defaultName + " recorded for it at its merge base with " + parent.headName})
	}
	return left, used, err
}

// submoduleParent is where a submodule's pins are read: the repository that
// records it, that repository's default branch, the HEAD of the checkout the
// submodule sits in, and the submodule's path in that checkout.
type submoduleParent struct {
	// dir and gitArgs run git in the parent repository.
	dir     string
	gitArgs []string
	// defaultRef is the parent's default branch, defaultName its name for a
	// detail line.
	defaultRef, defaultName string
	// head is the parent checkout's HEAD, headName its name for a detail line.
	// "" when there is none to take a merge base with.
	head, headName string
	// path is `submodule.<name>.path` in the parent checkout's `.gitmodules`.
	path string
}

// submoduleParentOf finds where sub's pins are read, or ok false when there is
// nowhere, and then sub has no pin at all:
//
//   - A submodule of the worktree itself: the parent is the main repository,
//     its default branch `refs/remotes/<remote>/<defaultBranch>`, with the
//     request's remote (origin when it names none) and default branch, and the
//     head the worktree's HEAD. A request with no default branch has no pin.
//   - A submodule nested in another: the parent is the enclosing submodule's
//     repository, whose `refs/remotes/origin/HEAD` stands for its default
//     branch, and the head its own HEAD.
//
// `<path>` is `submodule.<name>.path` in the parent checkout's `.gitmodules`
// (submodulePathInParent).
//
// The error is only ever a read that ran out of time (wtGitTimedOut): that is
// not "nowhere", it is no answer.
func submoduleParentOf(ctx context.Context, sub submoduleGitDir, wtAbs string, src submodulePinSource) (submoduleParent, bool, error) {
	var p submoduleParent
	var checkout string
	if sub.ParentDir == "" {
		remote := remoteOrDefault(src.Remote)
		branch := strings.TrimSpace(src.DefaultBranch)
		if src.MainRepo == "" || branch == "" || !plainRefName(remote) || !isSafeBranchName(branch) {
			return p, false, nil
		}
		p.dir, checkout = src.MainRepo, wtAbs
		p.defaultRef, p.defaultName = "refs/remotes/"+remote+"/"+branch, remote+"/"+branch
		// The head reaches git as an argument, so it is taken only as a commit
		// id, which never reads as an option or as revision syntax.
		if gitShaPattern.MatchString(src.Head) {
			p.head, p.headName = src.Head, "this worktree's HEAD"
		}
	} else {
		parentCheckout, ok, err := submoduleWorkTree(ctx, submoduleGitDir{Dir: sub.ParentDir}, wtAbs)
		if err != nil || !ok {
			return p, false, wtTimeoutOnly(err)
		}
		p.dir, checkout = sub.ParentDir, parentCheckout
		p.gitArgs = []string{"--git-dir=" + sub.ParentDir}
		p.defaultRef, p.defaultName = "refs/remotes/origin/HEAD", "its enclosing submodule's origin/HEAD"
		p.head, p.headName = "HEAD", "the enclosing submodule's HEAD"
	}
	path, ok, err := submodulePathInParent(ctx, wtAbs, checkout, sub.ModuleName)
	if err != nil || !ok {
		return p, false, err
	}
	p.path = path
	return p, true, nil
}

// wtTimeoutOnly is err when it is a git call that ran out of time
// (wtGitTimedOut), and nil otherwise: for a read whose ordinary failure is an
// answer ("no pin"), but whose timeout is not.
func wtTimeoutOnly(err error) error {
	if wtGitTimedOut(err) {
		return err
	}
	return nil
}

// pinAt is the commit the parent records for the submodule at rev (its default
// branch, or a commit of that branch's history), or "" when that does not
// resolve to a commit sub's own repository holds.
//
// Every failure is "no pin", never an error. A pin only ever takes commits
// OUT of the proof, so the one safe reading of a question that went unanswered
// is that it took none out: the worktree is then kept exactly as it would be
// without that pin. That includes a recorded commit this submodule's own
// repository does not hold. `rev-list` cannot subtract an object it lacks
// (measured: `fatal: bad object`), and a history it cannot walk vouches for
// nothing.
//
// The one error is a read that ran out of time (wtGitTimedOut). git was
// stopped, so it did not say there is no pin, and a removal answers busy
// `status_timeout` rather than keeping the folder on that silence.
func (p submoduleParent) pinAt(ctx context.Context, sub submoduleGitDir, rev string) (string, error) {
	recorded, err := wtGit(ctx, p.dir, append(append([]string(nil), p.gitArgs...), "rev-parse", "--verify", "-q", rev+":"+p.path)...)
	if err != nil || !gitShaPattern.MatchString(recorded) {
		return "", wtTimeoutOnly(err)
	}
	// A commit, and one this repository holds. `^{commit}` also refuses what a
	// path naming a file or a directory of the parent's tree resolves to.
	commit, err := wtGit(ctx, sub.Dir, "--git-dir="+sub.Dir, "rev-parse", "--verify", "-q", recorded+"^{commit}")
	if err != nil || commit != recorded {
		return "", wtTimeoutOnly(err)
	}
	return commit, nil
}

// mergeBase is the merge base of the parent checkout's HEAD with the parent's
// default branch, a commit of that branch's history, or "" when there is no
// head, no common history, or the question went unanswered. A question that
// ran out of time is the error instead (pinAt says why).
func (p submoduleParent) mergeBase(ctx context.Context) (string, error) {
	if p.head == "" {
		return "", nil
	}
	base, err := wtGit(ctx, p.dir, append(append([]string(nil), p.gitArgs...), "merge-base", p.head, p.defaultRef)...)
	if err != nil || !gitShaPattern.MatchString(base) {
		return "", wtTimeoutOnly(err)
	}
	return base, nil
}

// submodulePathInParent is `submodule.<name>.path` from the `.gitmodules` of
// the parent checkout, which sits inside the worktree at wtAbs, read with
// `git config -f`, which follows no include. ok is false when the file is
// outside the worktree, is reached through a link (no link is followed, the
// file itself included), is missing or not a regular file, holds no such
// entry, or the path is not a plain relative path in the tree: git reads `./x`
// against the current directory and `../x` outside the tree. The error is
// only ever the read running out of time (wtTimeoutOnly).
func submodulePathInParent(ctx context.Context, wtAbs, checkout, name string) (string, bool, error) {
	gitmodules := filepath.Join(checkout, ".gitmodules")
	rel, err := filepath.Rel(wtAbs, gitmodules)
	if err != nil || !isPathWithin(wtAbs, gitmodules) || refuseLinkedComponents(wtAbs, rel) != nil {
		return "", false, nil
	}
	info, err := os.Lstat(gitmodules)
	if err != nil || !info.Mode().IsRegular() || isWorktreeLink(info, gitmodules) {
		return "", false, nil
	}
	out, err := wtGit(ctx, wtAbs, "config", "-f", gitmodules, "--get", "submodule."+name+".path")
	if err != nil {
		return "", false, wtTimeoutOnly(err)
	}
	path := strings.TrimSpace(out)
	if path == "" || strings.HasPrefix(path, "/") {
		return "", false, nil
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." {
			return "", false, nil
		}
	}
	return path, true, nil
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
		// Nor is a call that ran out of time, whatever it exited with: a
		// process killed at its deadline exits 1 on Windows too.
		var ge *wtGitError
		var ee *exec.ExitError
		if !wtGitTimedOut(err) && errors.As(err, &ge) && errors.As(ge.Err, &ee) && ee.ExitCode() == 1 {
			return "", false, nil
		}
		return "", false, err
	}
	workTree := strings.TrimSpace(out)
	if workTree == "" {
		return "", false, nil
	}
	if !filepath.IsAbs(workTree) {
		workTree = joinFromFolder(sub.Dir, workTree)
	}
	inside, ok := pathInside(wtAbs, workTree)
	if !ok {
		return "", false, fmt.Errorf("its work tree %s is outside the worktree %s", filepath.Clean(workTree), wtAbs)
	}
	workTree = inside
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
