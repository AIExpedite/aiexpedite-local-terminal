// File: worktree_trash_expect.go
// -----------------------------------------------------------------------------
// What a folder on its way into the trash must still match, for a removal that is cut
// off there (worktree_trash.go).
//
// A removal looks at the folder once more after the move, because a write can land in it
// until then. When the app or the computer stops before that look, the next start has to
// do it. The folder alone does not say what the removal knew. One whose work was saved, or
// whose owner gave it up, would read as full of late writes and be held back for ever. And
// in a clean one a commit that no branch has shows in no status: nothing says that it was
// not there before.
//
// So every removal writes what it knows into the worktree's git record before the move,
// for the one entry it is about, and settleTrashEntryPointer runs the removal's own check
// with it. When the file cannot be written the removal goes on. A folder that was cut off
// then, or by an older version of the app, which wrote nothing, is held back for anything
// that is not known to be safe (changedWithoutNote).
//
// One thing is not looked at again here. A removal that saves work compares the ignored
// files that the owner declared (`.env` and the like) once more after the move
// (declaredUnchanged in worktree_remove.go). The next start does not. Those that differed
// from the root checkout's were saved before the move, and are compared with the saved copy
// like the rest. What can be lost is an edit of one that was still the root's copy, made in
// the moment between the last look before the move and the move, when the app then stops
// before the look after it. That is accepted: the root's copy may have changed since then,
// so only the time of the file would say who changed what, which a copied file or a
// set-back clock gets wrong.
// -----------------------------------------------------------------------------

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"
)

const (
	// trashExpectFile, in a worktree's git record, is a trashExpectation.
	trashExpectFile = "aix-trash-expect.json"
	// trashExpectIndex, beside it, is the index that holds a snapshot's files.
	trashExpectIndex = "aix-trash-index"

	trashExpectLimit = 64 << 20
)

// trashExpectation is what the check after the move reads from its removal. A path is kept
// as its bytes: not every name on a disk is a text.
type trashExpectation struct {
	Entry string `json:"entry"` // trashEntryKey
	// Names is ownNamesOf.
	Names string        `json:"names"`
	State expectedState `json:"state"`
	// At most one of the three is there. None is a confirmed delete of the whole feature.
	Clean    bool              `json:"clean,omitempty"` // nothing was uncommitted
	Snapshot *expectedSnapshot `json:"snapshot,omitempty"`
	Discard  *expectedDiscard  `json:"discard,omitempty"`
	Inner    []expectedInner   `json:"inner,omitempty"`

	source  string // the snapshot's index, before the move
	tempDir string // where the check keeps its copies of an index
}

type expectedSnapshot struct {
	Ref        string   `json:"ref"`
	Commit     string   `json:"commit"`
	Head       string   `json:"head"`
	StagedTree string   `json:"stagedTree"`
	Folders    [][]byte `json:"folders,omitempty"`
	LeftOut    [][]byte `json:"leftOut,omitempty"`
	Links      [][]byte `json:"links,omitempty"`
	// Renamed are worktreeSnapshot's, without their new names.
	Renamed []expectedSaved `json:"renamed,omitempty"`
	// IndexTime is the modification time of the index, which git goes by
	// (copyIndexKeepingTime).
	IndexTime time.Time `json:"indexTime"`
}

// expectedSaved is a savedFile.
type expectedSaved struct {
	Path []byte `json:"path"`
	Size int64  `json:"size"`
	Sum  string `json:"sum"`
}

// expectedDiscard is a reviewedDiscard.
type expectedDiscard struct {
	Head string         `json:"head"`
	Seen expectedReview `json:"seen"`
	expectedStatus
}

// expectedStatus is the status right before the move.
type expectedStatus struct {
	Before       []byte `json:"before,omitempty"`
	BeforeFailed bool   `json:"beforeFailed,omitempty"`
}

// expectedReview is what the check reads of a worktreeReview.
type expectedReview struct {
	Status       []byte         `json:"status,omitempty"`
	StatusFailed bool           `json:"statusFailed,omitempty"`
	Hidden       []expectedEdit `json:"hidden,omitempty"`
	Declared     [][]byte       `json:"declared,omitempty"`
	Foreign      [][]byte       `json:"foreign,omitempty"`
	Mark         string         `json:"mark"`
}

// expectedState is what the check reads of a wtWorktreeState.
type expectedState struct {
	Hidden  []expectedEdit `json:"hidden,omitempty"`
	OwnGit  [][]byte       `json:"ownGit,omitempty"`
	Foreign [][]byte       `json:"foreign,omitempty"`
}

type expectedEdit struct {
	Path []byte `json:"path"`
	Show string `json:"show"`
}

// expectedInner is a worktree inside the folder, by the name of its git record.
type expectedInner struct {
	Record string          `json:"record"`
	Names  string          `json:"names"`
	State  expectedState   `json:"state"`
	Seen   *expectedReview `json:"seen,omitempty"`
	expectedStatus
}

// errExpectedStatus stands for a status that could not be read before the move either.
var errExpectedStatus = errors.New("git could not read its status before the move")

// ─── before the move ────────────────────────────────────────────────────────

// expectationOf is what the folder of one removal must still match, nil for one that was
// never finished, which the sweep knows by itself.
func expectationOf(snap *worktreeSnapshot, unseen *unseenWork) *trashExpectation {
	if unseen == nil {
		return nil
	}
	x := &trashExpectation{Names: unseen.names, State: stateToExpect(unseen.state), Clean: snap == nil && !unseen.givesUpFiles()}
	if snap != nil {
		x.Snapshot = &expectedSnapshot{Ref: snap.ref, Commit: snap.commit, Head: snap.head, StagedTree: snap.stagedTree,
			Folders: bytesOf(snap.folders), LeftOut: bytesOf(snap.leftOut), Links: bytesOf(snap.links)}
		for _, f := range snap.renamed {
			x.Snapshot.Renamed = append(x.Snapshot.Renamed, expectedSaved{Path: []byte(f.path), Size: f.size, Sum: f.sum})
		}
		x.source = snap.index
	}
	seenInner := map[string]worktreeReview{}
	if d := unseen.reviewed; d != nil {
		x.Discard = &expectedDiscard{Head: d.head, Seen: reviewToExpect(d.seen), expectedStatus: statusToExpect(d.before, d.beforeErr)}
		for _, in := range d.seen.inner {
			seenInner[pathIdentityKey(in.adminDir)] = in.worktreeReview
		}
	}
	for _, in := range unseen.inner {
		inner := expectedInner{Record: filepath.Base(in.adminDir), Names: in.names, State: stateToExpect(in.state),
			expectedStatus: statusToExpect(in.before, in.beforeErr)}
		if seen, ok := seenInner[pathIdentityKey(in.adminDir)]; ok {
			review := reviewToExpect(seen)
			inner.Seen = &review
		}
		x.Inner = append(x.Inner, inner)
	}
	return x
}

// write notes the expectation for entry in the record adminDir, with the snapshot's index
// first: without the file beside it, nothing reads that index.
func (x *trashExpectation) write(adminDir, entry string) {
	if x == nil {
		return
	}
	x.forget(adminDir)
	x.Entry = trashEntryKey(entry)
	var err error
	if x.Snapshot != nil {
		x.Snapshot.IndexTime, err = copyIntoAdminRecord(x.source, adminDir, trashExpectIndex)
	}
	var raw []byte
	if err == nil {
		raw, err = json.Marshal(x)
	}
	if err == nil {
		err = replaceAdminRecordFile(adminDir, trashExpectFile, raw)
	}
	if err != nil {
		x.forget(adminDir)
		logLocalOnly("[worktree-trash] could not record in %s what %s must still match (%v); the removal goes on", adminDir, entry, err)
	}
}

// copyIntoAdminRecord copies the file at src into the record adminDir, as a new file called
// name, and returns when src was last changed.
func copyIntoAdminRecord(src, adminDir, name string) (time.Time, error) {
	from, err := openStrictBase(filepath.Dir(src))
	if err != nil {
		return time.Time{}, err
	}
	defer from.Close()
	record, err := openAdminRecord(adminDir)
	if err != nil {
		return time.Time{}, err
	}
	defer record.Close()
	info, err := copyStrictFile(from, filepath.Base(src), record, name)
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}

// forget removes what write noted in the record adminDir, for a folder that stays where it
// is.
func (x *trashExpectation) forget(adminDir string) {
	if x == nil {
		return
	}
	record, err := openAdminRecord(adminDir)
	if err != nil {
		return
	}
	defer record.Close()
	for _, name := range []string{trashExpectFile, trashExpectIndex} {
		if err := record.remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			logLocalOnly("[worktree-trash] %s in %s could not be removed: %v", name, adminDir, err)
		}
	}
}

// ─── after a start ──────────────────────────────────────────────────────────

// readTrashExpectation is what the record adminDir says of entry, the folder of the
// worktree that stood at oldAbs, or nil: nothing was noted, it is about another entry, or
// it cannot be read. cleanup it after the check.
func readTrashExpectation(entry, adminDir, oldAbs string) *trashExpectation {
	record, err := openAdminRecord(adminDir)
	if err != nil {
		return nil
	}
	defer record.Close()
	raw, _, err := record.readFile(trashExpectFile, trashExpectLimit)
	if err != nil {
		return nil
	}
	var x trashExpectation
	if err := json.Unmarshal(raw, &x); err != nil || x.Entry != trashEntryKey(entry) {
		return nil
	}
	if x.Snapshot == nil {
		return &x
	}
	wt, ok := worktreePathOfRecord(oldAbs)
	if !ok {
		return nil
	}
	if x.tempDir, err = snapshotTempDir(wt); err == nil {
		err = copyIndexKeepingTime(filepath.Join(adminDir, trashExpectIndex), x.index(), x.Snapshot.IndexTime)
	}
	if err != nil {
		x.cleanup()
		logLocalOnly("[worktree-trash] the index that %s is to be compared with cannot be read (%v)", entry, err)
		return nil
	}
	return &x
}

// index is the check's own copy of the snapshot's index.
func (x *trashExpectation) index() string { return filepath.Join(x.tempDir, "index") }

func (x *trashExpectation) cleanup() {
	if x != nil && x.tempDir != "" {
		_, _ = linkSafeRemoveAll(x.tempDir)
	}
}

// changedInTrash is the check that the removal did not come to, with the folder of the
// worktree that stood at oldAbs at entry now. It says what changed, "" when nothing did,
// and then which submodules it found.
func (x *trashExpectation) changedInTrash(ctx context.Context, oldAbs, adminDir, entry string) (why string, moved []trashMovedSubmodule) {
	unseen := &unseenWork{mainRepo: entry, adminDir: adminDir, wt: resolvedWorktreePath{Abs: oldAbs}, names: x.Names,
		state: x.State.state(), saved: x.Snapshot != nil, discards: !x.Clean && x.Snapshot == nil && x.Discard == nil}
	expected := map[string]expectedInner{}
	for _, in := range x.Inner {
		expected[in.Record] = in
	}
	var seen []innerReview
	for _, in := range listedInner(adminDir, oldAbs) {
		e, ok := expected[filepath.Base(in.adminDir)]
		if !ok {
			return fmt.Sprintf("%s was not deleted: nothing says what the worktree %s in it held", entry, in.rel), nil
		}
		in.names, in.state = e.Names, e.State.state()
		in.before, in.beforeErr = e.status()
		unseen.inner = append(unseen.inner, in)
		if e.Seen != nil {
			seen = append(seen, innerReview{rel: in.rel, adminDir: in.adminDir, worktreeReview: e.Seen.review()})
		}
	}

	switch {
	case x.Clean:
		if why, _, moved = trashEntryChanged(ctx, trashEntryStatus, oldAbs, adminDir, entry); why != "" {
			return why, nil
		}
	case x.Snapshot != nil:
		if why, moved = x.changedSinceSnapshot(ctx, oldAbs, adminDir, entry); why != "" {
			return why, nil
		}
	case x.Discard != nil:
		d := &reviewedDiscard{head: x.Discard.Head, seen: x.Discard.Seen.review()}
		d.before, d.beforeErr = x.Discard.status()
		d.seen.inner = seen
		unseen.reviewed = d
		if why, _, moved = d.unchangedInTrash(ctx, unseen.wt, adminDir, entry); why != "" {
			return why, nil
		}
	default:
		var err error
		if moved, err = submodulesMovedWith(ctx, adminDir, oldAbs, entry); err != nil {
			return fmt.Sprintf("%s was not deleted: its submodules could not be found: %v", entry, err), nil
		}
	}
	return unseen.changedInTrash(ctx, entry), moved
}

func (x *trashExpectation) changedSinceSnapshot(ctx context.Context, oldAbs, adminDir, entry string) (string, []trashMovedSubmodule) {
	s := x.Snapshot
	commit, err := wtGitRead(ctx, entry, "--git-dir="+adminDir, "rev-parse", "--verify", "-q", s.Ref)
	if err != nil && !gitSaidNo(err) {
		return fmt.Sprintf("%s was not deleted: the saved copy of its work, %s, could not be read: %v", entry, s.Ref, err), nil
	}
	if commit != s.Commit {
		return fmt.Sprintf("%s was not deleted: the saved copy of its work, %s, is not there any more", entry, s.Ref), nil
	}
	snap := &worktreeSnapshot{mainRepo: entry, adminDir: adminDir, commit: s.Commit, head: s.Head, stagedTree: s.StagedTree,
		folders: stringsOf(s.Folders), leftOut: stringsOf(s.LeftOut), links: stringsOf(s.Links), index: x.index(), tempDir: x.tempDir}
	for _, f := range s.Renamed {
		snap.renamed = append(snap.renamed, savedFile{path: string(f.Path), size: f.Size, sum: f.Sum})
	}
	if err := snap.checkUnseen(oldAbs, entry); err != nil {
		return err.Error(), nil
	}
	if err := snap.checkRecord(ctx); err != nil {
		return err.Error(), nil
	}
	why, _, moved := trashEntryChanged(ctx, snapshotStatusRunner(snap), oldAbs, adminDir, entry)
	return why, moved
}

// changedWithoutNote is changedInTrash for an entry of which nothing was noted. Nothing says
// what its removal had seen, so whatever the status leaves out counts as new, and so does
// work that only the record names.
func changedWithoutNote(ctx context.Context, oldAbs, adminDir, entry string) (why string, moved []trashMovedSubmodule) {
	if why, _, moved = trashEntryChanged(ctx, trashEntryStatus, oldAbs, adminDir, entry); why != "" {
		return why, nil
	}
	unseen := &unseenWork{mainRepo: entry, adminDir: adminDir, wt: resolvedWorktreePath{Abs: oldAbs}, names: ownNamesOf(ctx, entry, adminDir)}
	if why = unseen.changedInTrash(ctx, entry); why != "" {
		return why, nil
	}
	left := adminRecordOperationStateError(adminDir)
	if left == nil {
		var err error
		left, err = recordOwnRefsError(ctx, adminDir)
		left = cmp.Or(left, err)
	}
	if left == nil {
		left = adminRecordDetachedCommitError(ctx, adminDir)
	}
	if left != nil {
		return fmt.Sprintf("%s was not deleted: of git's record of it, %v", entry, left), nil
	}
	return "", moved
}

// ─── to and from the file ───────────────────────────────────────────────────

func bytesOf(paths []string) (out [][]byte) {
	for _, p := range paths {
		out = append(out, []byte(p))
	}
	return out
}

func stringsOf(paths [][]byte) (out []string) {
	for _, p := range paths {
		out = append(out, string(p))
	}
	return out
}

func editsToExpect(edits []hiddenEdit) (out []expectedEdit) {
	for _, e := range edits {
		out = append(out, expectedEdit{Path: []byte(e.path), Show: e.show})
	}
	return out
}

func expectedEdits(edits []expectedEdit) (out []hiddenEdit) {
	for _, e := range edits {
		out = append(out, hiddenEdit{path: string(e.Path), show: e.Show})
	}
	return out
}

func stateToExpect(st wtWorktreeState) expectedState {
	return expectedState{Hidden: editsToExpect(st.hidden), OwnGit: bytesOf(st.ownGit), Foreign: bytesOf(st.foreign)}
}

func (e expectedState) state() wtWorktreeState {
	return wtWorktreeState{hidden: expectedEdits(e.Hidden), ownGit: stringsOf(e.OwnGit), foreign: stringsOf(e.Foreign)}
}

func statusToExpect(before string, err error) expectedStatus {
	return expectedStatus{Before: []byte(before), BeforeFailed: err != nil}
}

func (e expectedStatus) status() (string, error) {
	if e.BeforeFailed {
		return string(e.Before), errExpectedStatus
	}
	return string(e.Before), nil
}

func reviewToExpect(r worktreeReview) expectedReview {
	return expectedReview{Status: []byte(r.status), StatusFailed: r.statusErr != nil, Hidden: editsToExpect(r.hidden),
		Declared: bytesOf(r.declared), Foreign: bytesOf(r.foreign), Mark: r.mark}
}

func (e expectedReview) review() worktreeReview {
	r := worktreeReview{status: string(e.Status), hidden: expectedEdits(e.Hidden), declared: stringsOf(e.Declared), foreign: stringsOf(e.Foreign), mark: e.Mark}
	if e.StatusFailed {
		r.statusErr = errExpectedStatus
	}
	return r
}
