// File: worktree_inner.go
// -----------------------------------------------------------------------------
// Worktrees of the same repository that stand inside the folder of a worktree, such as
// the ones a coding agent makes in `.claude/worktrees`.
//
// Where git ignores that place, no status of the outer worktree shows them, and they would
// go with it. git's own records name every one, so they are found there, and each is judged
// by the proofs that the outer worktree gets. Files nobody committed, a stopped operation,
// a submodule's commits or a lock in one keep the whole folder. One with nothing to lose
// goes with it: its branch keeps its commits, and a commit that no branch names, only its
// HEAD or a ref of its own, gets one.
//
// Two are left alone that have a record here too: a worktree beside the folder, and one
// whose own folder is gone while its record still holds something.
// -----------------------------------------------------------------------------

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// maxInnerWorktrees is how many of them one removal judges. A folder with more is kept. Of
// those whose own folder is gone it looks at as many, and leaves the records of the rest.
var maxInnerWorktrees = 20

// innerListFile, in the outer worktree's git record, names the inner ones while the folder
// is on its way into the trash. An app that is stopped there finds them again by it.
const innerListFile = "aix-inner-worktrees"

// nameOutsideRefs is what a folder's name may have and the last part of a branch may not.
var nameOutsideRefs = regexp.MustCompile(`[^A-Za-z0-9_]+`)

// innerWorktree is one worktree inside another.
type innerWorktree struct {
	rel      string // of its folder, in the outer one
	path     string // where it stands, or stood before the move
	adminDir string // git's record of it
	gone     bool   // its folder is not there
	names    string // ownNamesOf, before its proofs
	state    wtWorktreeState
	// before is the status that the check after the move compares an owner's discard with.
	before    string
	beforeErr error
	moved     []trashMovedSubmodule
}

// name is how a sentence calls it.
func (in innerWorktree) name() string {
	at := ""
	switch {
	case in.state.Branch != "":
		at = " on branch " + in.state.Branch
	case in.state.Head != "":
		at = " at commit " + shortCommit(in.state.Head)
	}
	return "another worktree of this repository, " + filepath.ToSlash(in.rel) + at
}

// innerWorktreesIn finds the worktrees whose folder is in the one at outer. records is the
// folder of git's records of all worktrees of the repository. It runs no git.
func innerWorktreesIn(records, outer string) ([]innerWorktree, error) {
	entries, err := os.ReadDir(records)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("git's records of its other worktrees could not be read: %w", err)
	}
	var inner []innerWorktree
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if in, ok := innerWorktreeOf(filepath.Join(records, e.Name()), outer); ok {
			inner = append(inner, in)
		}
	}
	return inner, nil
}

// innerWorktreeOf is the worktree that the record adminDir is of, when it is inside outer.
func innerWorktreeOf(adminDir, outer string) (innerWorktree, bool) {
	back, err := adminRecordBackPointer(adminDir)
	if err != nil {
		return innerWorktree{}, false
	}
	rel, below := pathBelow(outer, filepath.Dir(back))
	if !below {
		return innerWorktree{}, false
	}
	in := innerWorktree{rel: rel, path: filepath.Dir(back), adminDir: adminDir}
	_, err = os.Lstat(in.path)
	in.gone = errors.Is(err, fs.ErrNotExist)
	if !in.gone && refuseLinkedComponents(outer, rel) != nil {
		return in, false // what a link leads to is not in the folder
	}
	return in, true
}

// pathBelow is p relative to folder, when p is below it in any spelling. Neither has to
// exist.
func pathBelow(folder, p string) (rel string, below bool) {
	for cur := filepath.Clean(p); ; {
		up := filepath.Dir(cur)
		if up == cur {
			return "", false
		}
		rel = filepath.Join(filepath.Base(cur), rel)
		if sameName(up, folder) && sameFolder(up, folder) {
			return rel, true
		}
		cur = up
	}
}

// lookInside is findInner, and saves each commit of theirs that no branch names on a branch
// of its own.
func (u *unseenWork) lookInside(ctx context.Context, rescueRef string, res *worktreeRemoveResult) *foundWork {
	found := u.findInner(ctx)
	for i := range u.inner {
		if found == nil {
			found = u.rescueInner(ctx, u.inner[i], rescueRef, res)
		}
	}
	return found
}

// findInner finds the inner worktrees and judges each.
func (u *unseenWork) findInner(ctx context.Context) *foundWork {
	inner, err := innerWorktreesIn(filepath.Dir(u.adminDir), u.wt.Abs)
	if err != nil {
		return &foundWork{reason: keptReasonStateUnreadable, detail: err.Error()}
	}
	there, gone := partInner(inner)
	if found := tooManyInner(there); found != nil {
		return found
	}
	u.inner = append(there, goneWithNothingInTheirRecord(ctx, gone)...)
	for i := range u.inner {
		if u.inner[i].gone {
			continue
		}
		if found := u.judgeInner(ctx, &u.inner[i]); found != nil {
			return found
		}
	}
	return nil
}

// partInner is the worktrees of inner whose folders are there, and those whose are gone.
func partInner(inner []innerWorktree) (there, gone []innerWorktree) {
	for _, in := range inner {
		if in.gone {
			gone = append(gone, in)
		} else {
			there = append(there, in)
		}
	}
	return there, gone
}

// goneWithNothingInTheirRecord is the first of gone, worktrees whose folders are gone,
// without those whose record still holds something, or is locked. Such a record stays as it
// is: nothing of it is in the folder.
func goneWithNothingInTheirRecord(ctx context.Context, gone []innerWorktree) []innerWorktree {
	return slices.DeleteFunc(gone[:min(len(gone), maxInnerWorktrees)], func(in innerWorktree) bool {
		if _, locked := ownerLock(in.adminDir); locked {
			return true
		}
		why, err := adminRecordKeepsWorkError(ctx, in.adminDir)
		if why = cmp.Or(why, err); why != nil {
			logLocalOnly("[worktree-trash] the admin record %s of %s, which is gone, is left alone: %v", in.adminDir, in.path, why)
		}
		return why != nil
	})
}

func tooManyInner(inner []innerWorktree) *foundWork {
	if len(inner) <= maxInnerWorktrees {
		return nil
	}
	return &foundWork{reason: keptReasonUncommittedWork, code: keptCodeNestedRepository,
		detail: fmt.Sprintf("It contains %d other worktrees of this repository, more than are checked here (%d). Remove those nobody needs (git worktree list names them), then choose Check again",
			len(inner), maxInnerWorktrees)}
}

// judgeInner says why the outer folder stays for in, or nil. It reads in's state.
func (u *unseenWork) judgeInner(ctx context.Context, in *innerWorktree) *foundWork {
	remove := "git worktree remove " + inCommand(in.path)
	kept := func(what, do string) *foundWork {
		return &foundWork{reason: keptReasonUncommittedWork, code: keptCodeNestedRepository,
			detail: fmt.Sprintf("It contains %s, %s. %s, then choose Check again", in.name(), what, do)}
	}
	unread := func(err error) *foundWork {
		if wtGitTimedOut(err) {
			return unseenTimeout(fmt.Sprintf("looking at %s in %s ran out of time: %v", filepath.ToSlash(in.rel), u.wt.Abs, err))
		}
		return kept(fmt.Sprintf("and what is in it could not be read (%v)", err), "Move what you need out of it and remove it")
	}
	in.names = ownNamesOf(ctx, u.mainRepo, in.adminDir)
	if gitDir, _, ok := resolveGitDirs(in.path); !ok || !sameFolder(gitDir, in.adminDir) {
		return unread(errors.New("its .git does not lead to git's record of it"))
	}
	var err error
	in.state, err = readRemovalState(ctx, in.path)
	if reason, locked := ownerLock(in.adminDir); locked {
		return kept("which somebody locked with "+lockedBy(reason),
			fmt.Sprintf("Run git worktree unlock %s in %s", inCommand(in.path), u.mainRepo))
	}
	if err != nil {
		if unopened := unopenedFolderOf(err); unopened != nil {
			err = errors.New(unopenedFolderDetail(unopened))
		}
		return unread(err)
	}
	if !u.discards {
		operation, err := wtOperationInProgress(ctx, in.path)
		if err != nil {
			return unread(err)
		}
		unmerged := false
		if operation == "" {
			if unmerged, err = wtUnmergedPaths(ctx, in.path); err != nil {
				return unread(err)
			}
		}
		if operation != "" || unmerged {
			if unmerged {
				operation = "files have conflicts that nobody resolved"
			}
			return kept("where "+operation, "Finish it or abort it there")
		}
	}
	if in.state.Dirty && !u.givesUpFiles() {
		n, err := innerFileCount(ctx, in)
		if err != nil {
			return unread(err)
		}
		return kept(fmt.Sprintf("with %d uncommitted file(s)", n), "Commit or remove that one ("+remove+")")
	}
	if u.declared != nil && !u.givesUpFiles() {
		names, err := u.declared(ctx, in.path)
		if err != nil {
			return unread(err)
		}
		if len(names) > 0 {
			return kept("where "+names[0]+", which git ignores, has changes that nothing else holds", "Copy what you need out of it and remove it ("+remove+")")
		}
	}
	if len(in.state.foreign) > 0 || len(in.state.ownGit) > 0 || in.state.Dirty {
		if found := nestedWorkIn(ctx, in.path, in.adminDir, in.state.foreign); found != nil {
			found.detail = fmt.Sprintf("In %s: %s", in.name(), found.detail)
			return found
		}
	}
	pins := u.pins
	pins.Head = in.state.Head
	if work := wtSubmoduleWork(ctx, in.path, in.adminDir, pins, !u.discards); work != nil {
		if work.TimedOut {
			return unseenTimeout(work.Detail)
		}
		return kept("where "+work.Detail, "Push or commit that")
	}
	return nil
}

// innerFileCount is how many files of in git lists as changed or new, and hides.
func innerFileCount(ctx context.Context, in *innerWorktree) (int, error) {
	entries, err := worktreeStatus(ctx, in.path, true, true)
	return len(newLinksIn(in.path).foldEntries(entries)) + len(in.state.hidden), err
}

// rescueInner saves what only in's git record names: the commit that its detached HEAD is
// at, and what readSetAside finds. Who gives up files gives up the edits among that too.
func (u *unseenWork) rescueInner(ctx context.Context, in innerWorktree, rescueRef string, res *worktreeRemoveResult) *foundWork {
	if in.gone {
		return nil
	}
	own, err := readSetAside(ctx, in.adminDir)
	if err != nil {
		return unseenTimeout(err.Error())
	}
	if in.state.Detached && in.state.Head != "" {
		own.commits = append(own.commits, in.state.Head)
	}
	if u.givesUpFiles() {
		own.edits = nil
	}
	name := strings.Trim(nameOutsideRefs.ReplaceAllString(filepath.Base(in.rel), "-"), "-")
	branch, commits, err := rescueOwn(ctx, u.mainRepo, "", own, rescueRef+"-in-"+name)
	if wtGitTimedOut(err) {
		return unseenTimeout(err.Error())
	}
	if err != nil {
		return &foundWork{reason: keptReasonRescueFailed, detail: fmt.Sprintf("It contains %s, and a commit that no branch has could not be saved on one: %v", in.name(), err)}
	}
	if branch == "" {
		return nil
	}
	logLocalOnly("[worktree-rescue] %s: what only the git record of the worktree at %s named is saved on %s", u.mainRepo, in.path, branch)
	if res.RescueOutcome == "" {
		res.RescueBranch, res.RescueOutcome, res.RescueCommits = branch, rescueOutcomeBranchCreated, commits
	}
	return nil
}

// ─── on the way into the trash ──────────────────────────────────────────────

// innerRecord is one line of innerListFile.
type innerRecord struct {
	Record string `json:"record"` // the name of its record
	Path   string `json:"path"`   // of its folder, in the outer one
	Gone   bool   `json:"gone,omitempty"`
}

// readInnerBefore reads what git shows in each inner worktree, for an owner's discard. It
// comes before the last look at the review (holdsNow), so a write between the two shows in
// one of them.
func (u *unseenWork) readInnerBefore(ctx context.Context) error {
	for i := range u.inner {
		in := &u.inner[i]
		if in.gone {
			continue
		}
		in.before, in.beforeErr = trashEntryStatus(ctx, in.path, trashEntryStatusArgs(in.adminDir, in.path)...)
		if wtGitTimedOut(in.beforeErr) {
			return in.beforeErr
		}
	}
	return nil
}

// noteInner is the last step before the move: it lists the inner worktrees in the outer
// one's record. Without that list the folder does not move.
func (u *unseenWork) noteInner() error {
	if u == nil {
		return nil
	}
	if len(u.inner) == 0 {
		// One that a stopped removal left names what was inside then.
		if _, err := os.Lstat(filepath.Join(u.adminDir, innerListFile)); err == nil {
			return removeOneWithin(adminRecordBase(u.adminDir), filepath.Join(u.adminDir, innerListFile))
		}
		return nil
	}
	var records []innerRecord
	for _, in := range u.inner {
		records = append(records, innerRecord{Record: filepath.Base(in.adminDir), Path: filepath.ToSlash(in.rel), Gone: in.gone})
	}
	raw, err := json.Marshal(records)
	if err == nil {
		err = replaceAdminRecordFile(u.adminDir, innerListFile, raw)
	}
	u.listed = err == nil
	return err
}

// forgetInner takes the list back, for a folder that stays where it is.
func (u *unseenWork) forgetInner() {
	if u != nil && u.listed {
		_ = removeOneWithin(adminRecordBase(u.adminDir), filepath.Join(u.adminDir, innerListFile))
	}
}

// listedInner is the inner worktrees that the outer record adminDir lists, of the worktree
// that stood at outer. A record is one of them only while it still says that its worktree
// stood in there: git gives a name that came free to the next worktree.
func listedInner(adminDir, outer string) []innerWorktree {
	raw, err := readAdminRecordFile(adminDir, innerListFile)
	if err != nil {
		return nil
	}
	var records []innerRecord
	if err := json.Unmarshal([]byte(raw), &records); err != nil {
		return nil
	}
	var inner []innerWorktree
	for _, r := range records {
		if r.Record != filepath.Base(r.Record) || !filepath.IsLocal(r.Record) {
			continue
		}
		in, ok := innerWorktreeOf(filepath.Join(filepath.Dir(adminDir), r.Record), outer)
		if ok && pathIdentityKey(in.rel) == pathIdentityKey(filepath.FromSlash(r.Path)) {
			in.gone = r.Gone
			inner = append(inner, in)
		}
	}
	return inner
}

// lateInner is the worktrees in the folder that stood at outer, and is at entry now, that
// are not in seen: they were made after the look before the move. A record whose own folder
// is not in there says nothing of the folder. That one was gone before, stands behind a
// link, or was made where the folder had been.
func lateInner(adminDir, outer, entry string, seen []innerWorktree) ([]innerWorktree, error) {
	inner, err := innerWorktreesIn(filepath.Dir(adminDir), outer)
	if err != nil {
		return nil, err
	}
	var late []innerWorktree
	for _, in := range inner {
		if slices.ContainsFunc(seen, func(s innerWorktree) bool { return s.adminDir == in.adminDir }) ||
			refuseLinkedComponents(entry, in.rel) != nil {
			continue
		}
		there, err := isOnDisk(entry, filepath.ToSlash(in.rel))
		if err != nil {
			return nil, fmt.Errorf("whether the worktree %s is in it could not be read: %w", filepath.ToSlash(in.rel), err)
		}
		if there {
			in.gone = false
			late = append(late, in)
		}
	}
	return late, nil
}

// newInner names one of lateInner, "" when there is none.
func (u *unseenWork) newInner(entry string) string {
	late, err := lateInner(u.adminDir, u.wt.Abs, entry, u.inner)
	if err != nil {
		return err.Error()
	}
	if len(late) == 0 {
		return ""
	}
	return "another worktree of this repository, " + filepath.ToSlash(late[0].rel) + ", was made in it while it was being removed"
}

// innerChangedInTrash says what changed in the inner worktree in since it was judged, now
// that the outer folder is at entry. It finds the submodules checked out in it.
func (u *unseenWork) innerChangedInTrash(ctx context.Context, in *innerWorktree, entry string) string {
	if in.gone {
		return ""
	}
	place := filepath.Join(entry, in.rel)
	where := "in the worktree " + filepath.ToSlash(in.rel) + " inside it, "
	if ownNamesOf(ctx, u.mainRepo, in.adminDir) != in.names {
		return where + "somebody committed or changed branch while it was being removed"
	}
	if reason, locked := ownerLock(in.adminDir); locked {
		return where + "somebody made a lock with " + lockedBy(reason) + " while it was being removed"
	}
	if u.discards {
		var err error
		if in.moved, err = submodulesMovedWith(ctx, in.adminDir, in.path, place); err != nil {
			return where + err.Error()
		}
		return ""
	}
	run := trashEntryStatus
	if u.reviewed != nil {
		run = func(ctx context.Context, dir string, args ...string) (string, error) {
			out, err := trashEntryStatus(ctx, dir, args...)
			if (err != nil) != (in.beforeErr != nil) || err == nil && out != in.before {
				return "", errors.New("what git shows in it is not what it showed before the move")
			}
			return "", nil
		}
	}
	why, changed, moved := trashEntryChanged(ctx, run, in.path, in.adminDir, place)
	if changed {
		return where + why
	}
	in.moved = moved
	if u.reviewed != nil {
		for _, seen := range u.reviewed.seen.inner {
			if !sameFolder(seen.adminDir, in.adminDir) {
				continue
			}
			mark, _, err := workMark(ctx, place, seen.contentPaths(), "--git-dir="+in.adminDir)
			if err != nil || mark != seen.mark {
				return where + "uncommitted work changed during the move into the trash"
			}
		}
	}
	if why := changedBehindStatus(ctx, u.wt, place, in.adminDir, in.state); why != "" {
		return where + why
	}
	return ""
}

// unlinkInnerPointers unlinks, in entry, what still leads from each of inner to its git
// record: its submodules' pointers, then its own. Those go before the outer worktree's, by
// which an app that is stopped here finds the rest.
func unlinkInnerPointers(entry string, inner []innerWorktree) error {
	for _, in := range inner {
		if in.gone {
			continue
		}
		if err := unlinkMovedSubmodulePointers(entry, in.moved); err != nil {
			return fmt.Errorf("the worktree %s in it: %w", filepath.ToSlash(in.rel), err)
		}
		if err := unlinkEntryPointer(entry, filepath.Join(entry, in.rel)); err != nil {
			return fmt.Errorf("the worktree %s in it: %w", filepath.ToSlash(in.rel), err)
		}
	}
	return nil
}

// removeInnerRecords removes the records of inner, whose folders are gone with the outer
// one. A record that is another worktree's by now stays.
func removeInnerRecords(inner []innerWorktree) error {
	for _, in := range inner {
		if why := adminRecordNotOursError(in.adminDir, in.path); why != nil {
			logLocalOnly("[worktree-trash] the admin record %s is not removed: %v", in.adminDir, why)
			continue
		}
		if err := removeAdminRecord(in.adminDir); err != nil {
			return fmt.Errorf("the admin record %s of the worktree %s in it: %w", in.adminDir, in.path, err)
		}
	}
	return nil
}

// removeRecordAndInner removes the record of the worktree that stood at path, and before it
// those of the worktrees that it lists.
func removeRecordAndInner(adminDir, path string) error {
	if err := removeInnerRecords(listedInner(adminDir, path)); err != nil {
		return err
	}
	return removeAdminRecord(adminDir)
}

// removeGoneInnerRecords removes the records of the worktrees that stood in the one of
// adminDir, at outer, and are gone with it. One that holds something stays. None of them
// keeps the outer record.
func removeGoneInnerRecords(ctx context.Context, adminDir, outer string) {
	inner, err := innerWorktreesIn(filepath.Dir(adminDir), outer)
	if err == nil {
		_, gone := partInner(inner)
		err = removeInnerRecords(goneWithNothingInTheirRecord(ctx, gone))
	}
	if err != nil {
		logLocalOnly("[worktree-trash] the records of the worktrees that were in %s are not all removed: %v", outer, err)
	}
}

// settleInnerPointers is unlinkInnerPointers for an entry that a stopped removal left. held
// is true for one that its owner is to look at: each worktree in it keeps a copy of its git
// state too.
func settleInnerPointers(ctx context.Context, entry string, inner []innerWorktree, held bool) error {
	for i := range inner {
		in := &inner[i]
		if in.gone {
			continue
		}
		place := filepath.Join(entry, in.rel)
		if held {
			preserveKeptGitState(entry, place, in.adminDir)
		}
		var err error
		if in.moved, err = submodulesMovedWith(ctx, in.adminDir, in.path, place); err != nil {
			return fmt.Errorf("the worktree %s in it: %w", filepath.ToSlash(in.rel), err)
		}
	}
	return unlinkInnerPointers(entry, inner)
}

// ─── for a review, and for folders that are judged otherwise ────────────────

// innerReview is the review of one worktree inside the reviewed one.
type innerReview struct {
	rel, adminDir string
	worktreeReview
}

// readInner reads the worktrees inside the one at path into r. An error is a read that ran
// out of time.
func (r *worktreeReview) readInner(ctx context.Context, path string, declared declaredLook) error {
	gitDir, _, ok := resolveGitDirs(path)
	if !ok {
		return nil
	}
	inner, err := innerWorktreesIn(filepath.Dir(gitDir), path)
	if err != nil {
		return nil // what removes the folder finds the same, and keeps it
	}
	there, _ := partInner(inner)
	for _, in := range there[:min(len(there), maxInnerWorktrees+1)] {
		review := innerReview{rel: in.rel, adminDir: in.adminDir}
		if review.worktreeReview, err = readOneReview(ctx, in.path, declared); err != nil {
			return err
		}
		r.inner = append(r.inner, review)
	}
	return nil
}

// addInner says in the report what the worktrees inside wt hold, which seen has reviewed:
// first what keeps the folder from a discard too, else the files that a discard takes.
func (report *worktreeRemoveReport) addInner(ctx context.Context, wt resolvedWorktreePath, adminDir string,
	pins submodulePinSource, seen []innerReview, keep func(reason, code string)) error {
	u := &unseenWork{mainRepo: pins.MainRepo, adminDir: adminDir, wt: wt, pins: pins, reviewed: &reviewedDiscard{}}
	if found := u.findInner(ctx); found != nil {
		if found.timedOut {
			return fmt.Errorf("%s: %w", found.detail, context.DeadlineExceeded)
		}
		keep(found.reason, found.code)
		report.notes = append(report.notes, found.detail)
		return nil
	}
	for i := range u.inner {
		in := &u.inner[i]
		if in.gone {
			continue
		}
		n := 0
		if in.state.Dirty {
			var err error
			if n, err = innerFileCount(ctx, in); wtGitTimedOut(err) {
				return err
			}
		}
		for _, review := range seen {
			if filepath.Base(review.adminDir) == filepath.Base(in.adminDir) {
				n += len(review.declared)
			}
		}
		if in.state.Dirty || n > 0 {
			keep(keptReasonUncommittedWork, keptCodeNestedRepository)
		}
		report.notes = append(report.notes, fmt.Sprintf(
			"the folder contains %s, with %d uncommitted file(s), and a discard removes it too", in.name(), n))
	}
	return nil
}

// isInnerWorktree is whether gitDir, one of records, is git's record of a worktree that
// stands at rel in the folder searched, or stood there before that moved. Its own judgement
// (judgeInner) covers it.
func isInnerWorktree(records, gitDir, rel string) bool {
	if !sameFolder(filepath.Dir(gitDir), records) {
		return false
	}
	back, err := adminRecordBackPointer(gitDir)
	if err != nil {
		return false
	}
	at := pathIdentityKey(filepath.Dir(back))
	return strings.HasSuffix(filepath.ToSlash(at), "/"+filepath.ToSlash(pathIdentityKey(filepath.FromSlash(rel))))
}

// innerFinding is the worktree that somebody made inside one that was never finished.
func (u *unfinishedWorktree) innerFinding() (string, error) {
	stood := u.wt.Abs
	if back, err := adminRecordBackPointer(u.adminDir); err == nil {
		stood = filepath.Dir(back)
	}
	inner, err := innerWorktreesIn(filepath.Dir(u.adminDir), stood)
	for _, in := range inner {
		// u's folder can be in the trash by now.
		if _, lerr := os.Lstat(filepath.Join(u.wt.Abs, in.rel, ".git")); lerr == nil {
			return in.name(), nil
		}
	}
	return "", err
}

// innerOfUnregistered keeps a folder that git does not know as a worktree, for one inside
// it that git knows: nothing has judged that.
func innerOfUnregistered(mainRepo string, wt resolvedWorktreePath) *foundWork {
	_, common, ok := resolveGitDirs(mainRepo)
	if !ok {
		return nil
	}
	inner, err := innerWorktreesIn(filepath.Join(common, "worktrees"), wt.Abs)
	if err != nil {
		return &foundWork{reason: keptReasonStateUnreadable, detail: err.Error()}
	}
	for _, in := range inner {
		if !in.gone {
			return &foundWork{reason: keptReasonUncommittedWork, code: keptCodeNestedRepository,
				detail: fmt.Sprintf("It contains %s. Take what you need from that one and remove it (git worktree remove %s), then choose Check again",
					in.name(), inCommand(in.path))}
		}
	}
	return nil
}
