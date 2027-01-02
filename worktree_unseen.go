// File: worktree_unseen.go
// -----------------------------------------------------------------------------
// The last look of a removal: what may be somebody's in the folder although the status
// of the worktree does not show it. Every kind of removal calls it (unseenWork), before
// the folder moves and once more after.
//
//   - ANOTHER WORKTREE of the repository inside the folder (worktree_inner.go).
//   - A REPOSITORY OF ITS OWN in there, with a commit that only it holds. One in a folder
//     where this repository has files too is in no status.
//   - AN EDIT THAT GIT WAS TOLD TO HIDE, of a file marked assume-unchanged or
//     skip-worktree. It counts as uncommitted work from the state read on (addUnseen), so
//     a removal keeps it, a snapshot saves it and a review shows it.
//   - A COMMIT made while the removal ran, on a HEAD that no branch names, or under a ref
//     of the worktree's own.
//   - A LOCK that somebody made meanwhile (worktree_lock.go).
//
// For a folder with none of them nothing here starts git. The two looks at the files read
// the index and ask the disk about the folders and the marked files that it names.
// What git ignores is not looked at, except for the worktrees.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// hiddenEdit is a tracked file that is not as its commit or its index has it, and that
// git's status says nothing of.
type hiddenEdit struct {
	path string
	show string // the option of git update-index that makes git show it again
}

// line is the edit as git's status would list it.
func (e hiddenEdit) line() string { return " M " + e.path }

// hiddenEditsNote tells a person about them, "" when there are none.
func hiddenEditsNote(edits []hiddenEdit) string {
	if len(edits) == 0 {
		return ""
	}
	first := edits[0]
	note := fmt.Sprintf("git was told to hide that %s changed", first.path)
	if len(edits) > 1 {
		note = fmt.Sprintf("git was told to hide that %s and %d more changed", first.path, len(edits)-1)
	}
	return fmt.Sprintf("%s. To see it, run git update-index %s %q in the folder. Commit or undo the change, then choose Check again", note, first.show, first.path)
}

// lookBehindStatus finds what the status of the checkout at dir leaves out: edits that are
// hidden, and the folders with tracked files that hold a `.git`. gitDir is the checkout's
// own git directory; after a move it names the folder that the files came from. wt says
// where the worktree is that dir belongs to.
func lookBehindStatus(ctx context.Context, wt resolvedWorktreePath, dir, gitDir string) (hidden []hiddenEdit, ownGit []string, err error) {
	files, err := trackedFiles(ctx, dir, gitDir)
	if err != nil {
		return nil, nil, fmt.Errorf("reading the index of %s: %w", dir, err)
	}
	disk := diskFolders{root: dir, there: map[string]bool{".": true}}
	paths := make([]string, 0, len(files))
	marked := map[string]string{}
	for _, f := range files {
		if f.gitlink {
			continue // its `.git` is the submodule's, which has a proof of its own
		}
		paths = append(paths, f.path)
		if !f.assumed && !f.skipped {
			continue
		}
		if f.skipped { // one that is not there was left out of the checkout, and nobody deleted it
			if there, err := disk.has(strings.TrimSuffix(f.path, "/")); err != nil {
				return nil, nil, err
			} else if !there {
				continue
			}
		}
		marked[f.path] = "--no-assume-unchanged"
		if f.skipped {
			marked[f.path] = "--no-skip-worktree"
		}
	}
	for _, folder := range foldersOf(paths) {
		there, err := disk.has(folder + "/.git")
		if err != nil {
			return nil, nil, err
		}
		if there {
			ownGit = append(ownGit, folder)
		}
	}
	if len(marked) > 0 {
		if hidden, err = editsOfMarked(ctx, wt, dir, gitDir, marked); err != nil {
			return nil, nil, fmt.Errorf("looking at the files whose changes git was told to hide: %w", err)
		}
	}
	return hidden, ownGit, nil
}

// editsOfMarked is the files of marked that changed. git says so, of a copy of the index
// without the marks.
func editsOfMarked(ctx context.Context, wt resolvedWorktreePath, dir, gitDir string, marked map[string]string) ([]hiddenEdit, error) {
	scratch, err := snapshotTempDir(wt)
	if err != nil {
		return nil, err
	}
	defer func() { _, _ = linkSafeRemoveAll(scratch) }()
	index := filepath.Join(scratch, "index")
	if err := copyIndexKeepingTime(filepath.Join(gitDir, "index"), index); err != nil {
		return nil, err
	}
	env := []string{"GIT_DIR=" + gitDir, "GIT_WORK_TREE=" + dir}
	if _, err := showHiddenEdits(ctx, dir, index, env...); err != nil {
		return nil, err
	}
	out, err := snapshotGitCall{dir: dir, index: index, env: env}.run(ctx,
		"status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=no", "--ignore-submodules=all")
	if err != nil {
		return nil, err
	}
	var edits []hiddenEdit
	for _, e := range splitStatusZ(out) {
		if len(e.line) < 4 || e.line[1] == ' ' {
			continue
		}
		show := marked[e.path]
		if show == "" { // below a folder that a sparse index folds up
			for folder, option := range marked {
				if strings.HasSuffix(folder, "/") && strings.HasPrefix(e.path, folder) {
					show = option
				}
			}
		}
		if show != "" {
			edits = append(edits, hiddenEdit{path: e.path, show: show})
		}
	}
	return edits, nil
}

// diskFolders says what stands below root, and asks the disk once about each folder: a
// sparse checkout leaves whole trees of files out.
type diskFolders struct {
	root  string
	there map[string]bool
}

func (d *diskFolders) has(rel string) (bool, error) {
	folder := "."
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		folder = rel[:i]
	}
	there, known := d.there[folder]
	if !known {
		var err error
		if there, err = d.has(folder); err != nil {
			return false, err
		}
		d.there[folder] = there
	}
	if !there {
		return false, nil
	}
	return isOnDisk(d.root, rel)
}

// addUnseen puts into st, the state of the worktree at path, what its status leaves out.
func (st *wtWorktreeState) addUnseen(ctx context.Context, path string) error {
	gitDir, _, ok := resolveGitDirs(path)
	if !ok {
		return nil // no worktree of anything: the registration says so
	}
	hidden, ownGit, err := lookBehindStatus(ctx, worktreePathAt(path), path, gitDir)
	if err != nil {
		return err
	}
	st.hidden, st.ownGit = hidden, ownGit
	for _, e := range hidden {
		st.addDirty(e.line(), e.path)
	}
	return nil
}

// worktreePathAt is for what needs only the folder of a worktree.
func worktreePathAt(path string) resolvedWorktreePath { return resolvedWorktreePath{Abs: path} }

// readRemovalState is the state of the worktree at path as a removal reads it: strictly
// (wtReadStateStrict), and with what the status leaves out.
func readRemovalState(ctx context.Context, path string) (wtWorktreeState, error) {
	state, err := wtReadStateStrict(ctx, path)
	if err == nil && state.unopened != nil {
		err = state.unopened
	}
	if err == nil {
		err = state.addUnseen(ctx, path)
	}
	return state, err
}

// unseenWork is the last look of one removal. A nil one looks at nothing: what was never
// finished has a look of its own (unfinishedWorktree.changedInTrash).
type unseenWork struct {
	mainRepo, adminDir string
	wt                 resolvedWorktreePath
	// names is ownNamesOf, before the first proof.
	names string
	// reviewed is the review of an owner's Discard. discards is a confirmed delete of the
	// whole feature. Either gives up uncommitted files, and neither a commit.
	reviewed *reviewedDiscard
	discards bool
	saved    bool         // in a snapshot, which has a check of its own for the files
	declared declaredLook // of a removal that saves such files, nil for any other
	state    wtWorktreeState
	pins     submodulePinSource
	inner    []innerWorktree
	listed   bool // the inner worktrees are noted in the record (noteInner)
}

func (u *unseenWork) givesUpFiles() bool { return u.discards || u.reviewed != nil }

// headTextOf is what the HEAD in a worktree's git record says: a commit, or the branch
// that has it. "" stands for one that cannot be read.
func headTextOf(ctx context.Context, mainRepo, adminDir string) string {
	if hasRefTables(adminDir) {
		if head, detached, err := recordHead(ctx, mainRepo, adminDir, false); err == nil && detached {
			return head
		}
		return ""
	}
	head, _ := readAdminRecordFile(adminDir, "HEAD")
	return head
}

// ownNamesOf is what a worktree's git record names that may be named nowhere else: where
// its HEAD is (headTextOf), and the commits and edits of readSetAside. It is for comparing
// two looks: they differ when somebody committed, changed branch, or gave the worktree a ref
// of its own in between.
func ownNamesOf(ctx context.Context, mainRepo, adminDir string) string {
	aside, err := readSetAside(ctx, adminDir)
	return fmt.Sprintf("%s\n%v %t", headTextOf(ctx, mainRepo, adminDir), aside, err == nil)
}

// foundWork is something a removal must not delete, as its answer says it.
type foundWork struct {
	reason, code, detail string
	timedOut             bool
}

func unseenTimeout(detail string) *foundWork { return &foundWork{detail: detail, timedOut: true} }

// keep turns res into the answer that f makes.
func (f *foundWork) keep(res *worktreeRemoveResult) {
	if f.timedOut {
		res.setBusy(worktreeBusyStatusTimeout, 0, f.detail)
		return
	}
	res.Kept, res.KeptReason, res.KeptCode, res.Detail = true, f.reason, f.code, f.detail
}

// look is the look before the move. kept is true when res says why the folder stays. A
// commit in there that no branch names is saved on rescueRef, or a branch beside it.
func (u *unseenWork) look(ctx context.Context, stateErr error, rescueRef string, res *worktreeRemoveResult) (kept bool) {
	found := u.lookInside(ctx, rescueRef, res)
	nested := len(u.state.ownGit) > 0
	if u.discards {
		nested = nested || stateErr != nil || u.state.Dirty || len(u.state.foreign) > 0
	}
	// An owner's discard asks this right before the move.
	if found == nil && nested && u.reviewed == nil {
		found = nestedWorkIn(ctx, u.wt.Abs, u.adminDir, u.state.foreign)
	}
	if found != nil {
		found.keep(res)
		return true
	}
	return false
}

// nestedWorkIn is wtNestedWork of the worktree at dir, as an answer.
func nestedWorkIn(ctx context.Context, dir, adminDir string, recorded []string) *foundWork {
	nested, err := wtNestedWork(ctx, dir, adminDir, recorded...)
	switch {
	case wtGitTimedOut(err):
		return unseenTimeout(err.Error())
	case err != nil:
		return &foundWork{reason: keptReasonStateUnreadable, detail: err.Error()}
	case nested != "":
		return &foundWork{reason: keptReasonUncommittedWork, code: keptCodeNestedRepository,
			detail: nested + ". Push what it holds, or move it out of this folder, then choose Check again"}
	}
	return nil
}

// changedInTrash is the look after the move, with the folder at entry now. It returns what
// came in since the look before, "" when nothing did.
func (u *unseenWork) changedInTrash(ctx context.Context, entry string) string {
	if u == nil {
		return ""
	}
	not := u.wt.Abs + " was not removed: "
	if ownNamesOf(ctx, u.mainRepo, u.adminDir) != u.names {
		return not + "somebody committed or changed branch in it while it was being removed"
	}
	if reason, locked := ownerLock(u.adminDir); locked && u.reviewed == nil {
		return not + "somebody locked it with " + lockedBy(reason) + " while it was being removed"
	}
	// Of files whose review could not read the status, its mark says all.
	unreadable := u.reviewed != nil && u.reviewed.seen.statusErr != nil
	if !u.discards && !u.saved && !unreadable {
		if why := changedBehindStatus(ctx, u.wt, entry, u.adminDir, u.state); why != "" {
			return not + why
		}
		if len(u.state.ownGit) > 0 {
			if found := nestedWorkIn(ctx, entry, u.adminDir, u.state.foreign); found != nil {
				return not + found.detail
			}
		}
	}
	if why := u.newInner(entry); why != "" {
		return not + why
	}
	for i := range u.inner {
		if why := u.innerChangedInTrash(ctx, &u.inner[i], entry); why != "" {
			return not + why
		}
	}
	return ""
}

// changedBehindStatus says what the status of the worktree whose files are now at dir
// leaves out, and did not when before was read.
func changedBehindStatus(ctx context.Context, wt resolvedWorktreePath, dir, adminDir string, before wtWorktreeState) string {
	hidden, ownGit, err := lookBehindStatus(ctx, wt, dir, adminDir)
	if err != nil {
		return fmt.Sprintf("its files could not be read again after the move into the trash: %v", err)
	}
	if !slices.Equal(hidden, before.hidden) {
		return "a file whose changes git was told to hide changed while it was being removed"
	}
	for _, folder := range ownGit {
		if !slices.Contains(before.ownGit, folder) {
			return fmt.Sprintf("%s became a git repository of its own while it was being removed", folder)
		}
	}
	return ""
}
