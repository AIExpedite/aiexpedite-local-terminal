// File: worktree_linksafe_delete.go
// -----------------------------------------------------------------------------
// The one delete used by every worktree built-in
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §9.2 "Removal").
//
// THE RULE: the walk never follows a reparse point or a symlink. It UNLINKS one
// and never descends it.
//
// This is not a theoretical hardening. On 2026-09-17 a recursive remove that
// followed a junction emptied `local/node_modules` AND two entire sibling
// repositories, `.git` included, losing unpushed work. A dependency directory is
// exactly where such a junction lives: `node_modules/@aiexpedite/*` are links
// into sibling checkouts, and `frontend/node_modules/@aiexpedite/eslint-plugin-
// architecture` is a symlink to `frontend/eslint-rules`. So this is the common
// case, not the rare one.
//
// AND IT NEVER LOOKS TWICE. Each folder is opened relative to the folder it is in,
// with an open that fails on a link, and is listed and emptied through that
// handle (strict_dir.go). Programs may still be at work in there: what changed
// between the listing and the open is refused and reported, and a later pass, or a
// person, deals with it.
//
// Why not os.RemoveAll: it does not follow links either, but it says nothing of
// what it removed, never pauses, and on Windows cannot remove a file whose name is
// reserved there (`nul`).
//
// Why not `git worktree remove`: it deletes the working tree recursively itself
// — that is its job, and `--force` only waives the dirty / locked refusals. So
// calling it would traverse the very junctions this walk exists to avoid,
// before anything link-safe had looked at the path. It is never used.
// -----------------------------------------------------------------------------

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
)

const (
	// linkSafeDeleteMaxDepth bounds the recursion. A dependency tree nests
	// deeply (npm's historical layout especially), so the bound is generous —
	// it exists to turn a pathological or cyclic layout into a reported
	// refusal rather than a stack overflow.
	linkSafeDeleteMaxDepth = 256
)

// linkSafeDeleteStats is what a delete did, so a removal can be reported
// rather than merely claimed. Links is the count that was UNLINKED without
// being descended — the number that would have been followed by a naive
// recursive delete.
type linkSafeDeleteStats struct {
	Files int   `json:"files"`
	Dirs  int   `json:"dirs"`
	Links int   `json:"links"`
	Bytes int64 `json:"bytes"`
}

func (s *linkSafeDeleteStats) add(o linkSafeDeleteStats) {
	s.Files += o.Files
	s.Dirs += o.Dirs
	s.Links += o.Links
	s.Bytes += o.Bytes
}

// linkSafeRemoveAll removes path and everything beneath it WITHOUT ever
// descending a symlink or a Windows junction. An absent path is success with
// zero stats, so a retry after a partial failure is safe.
//
// Links in the path ABOVE its last name are followed, so that part must be one
// this computer's owner decided. Where anything else could have changed it, use
// linkSafeRemoveBelow.
func linkSafeRemoveAll(path string) (linkSafeDeleteStats, error) {
	return linkSafeRemoveBelow(filepath.Dir(path), filepath.Base(path), nil)
}

// linkSafeRemoveBelow removes rel and everything beneath it. rel is reached from
// the trusted folder base through no link. pace is called after every unlink, so a
// long delete can give way to other work: the trash reaper sleeps in it while
// sessions run (worktree_trash.go). A nil pace is no pace. It ends at the first thing
// that cannot be deleted.
func linkSafeRemoveBelow(base, rel string, pace func()) (linkSafeDeleteStats, error) {
	w := linkSafeWalk{pace: pace}
	return w.removeBelow(base, rel)
}

// removeBelow is the whole delete, of rel below base.
func (w *linkSafeWalk) removeBelow(base, rel string) (linkSafeDeleteStats, error) {
	parent, name, err := openStrictParent(base, rel)
	if err == nil {
		defer parent.Close()
		var e strictEntry
		if e, err = parent.lstat(name); err == nil {
			err = w.remove(parent, e, 0)
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err == nil && w.left != nil {
		err = w.left
	}
	return w.stats, err
}

// linkSafeRemoveWithin is linkSafeRemoveBelow for an absolute path inside base.
func linkSafeRemoveWithin(base, path string, pace func()) (linkSafeDeleteStats, error) {
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return linkSafeDeleteStats{}, err
	}
	return linkSafeRemoveBelow(base, rel, pace)
}

// linkSafeRemoveWhatGoes is linkSafeRemoveWithin for what nobody needs any more: a thing
// that cannot be deleted stays, with the folders it is in, and everything else goes. What
// stayed is a linkSafeLeftError. A folder that something replaced during the delete, and
// one that is too deep, still end it at once.
func linkSafeRemoveWhatGoes(base, path string, pace func()) (linkSafeDeleteStats, error) {
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return linkSafeDeleteStats{}, err
	}
	w := linkSafeWalk{pace: pace, goesOn: true}
	return w.removeBelow(base, rel)
}

// linkSafeLeftError is what a delete that goes on could not delete.
type linkSafeLeftError struct {
	first error // about the first thing that stayed, with its path
	more  int   // how many stayed beside it
}

func (e *linkSafeLeftError) Error() string {
	if e.more == 0 {
		return e.first.Error()
	}
	return fmt.Sprintf("%v, and %d more could not be deleted", e.first, e.more)
}

func (e *linkSafeLeftError) Unwrap() error { return e.first }

// errLinkSafeTooDeep ends every delete.
var errLinkSafeTooDeep = errors.New("the layout is cyclic or pathological")

// linkSafeWalk is one delete.
type linkSafeWalk struct {
	stats linkSafeDeleteStats
	pace  func()
	// goesOn: what cannot be deleted is counted in left, and the delete goes on.
	goesOn bool
	left   *linkSafeLeftError
}

// passOver is err, which kept something from being deleted, or nil when the delete goes on
// without that.
func (w *linkSafeWalk) passOver(err error) error {
	if err == nil || !w.goesOn || errors.Is(err, errLinkSafeTooDeep) ||
		errors.Is(err, errStrictLink) || errors.Is(err, errStrictNotFolder) {
		return err
	}
	if w.left == nil {
		w.left = &linkSafeLeftError{first: err}
	} else {
		w.left.more++
	}
	return nil
}

// leftSoFar is how many things stayed until now.
func (w *linkSafeWalk) leftSoFar() int {
	if w.left == nil {
		return 0
	}
	return 1 + w.left.more
}

// linkSafeBeforeOpen runs once a folder was seen to be one, before it is opened. A
// test seam: a test swaps the folder for a link there.
var linkSafeBeforeOpen = func(path string) {}

// remove removes e, which was seen in parent. What is gone by the time it is
// reached is nothing to remove.
func (w *linkSafeWalk) remove(parent *strictDir, e strictEntry, depth int) error {
	if depth > linkSafeDeleteMaxDepth {
		return fmt.Errorf("refusing to delete below %d levels at %s: %w", linkSafeDeleteMaxDepth, parent.at(e.name), errLinkSafeTooDeep)
	}
	if e.kind == strictFolder {
		linkSafeBeforeOpen(parent.at(e.name))
		dir, err := parent.dir(e.name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case errors.Is(err, errStrictLink), errors.Is(err, errStrictNotFolder):
			return fmt.Errorf("not deleted, because something replaced a folder while it was being deleted: %w", err)
		case err != nil:
			return err
		}
		before := w.leftSoFar()
		err = w.empty(dir, depth)
		// Closed before the folder goes: an open handle keeps its name on older
		// Windows file systems.
		dir.Close()
		if err != nil || w.leftSoFar() > before {
			return err
		}
	}
	err := parent.removeEntry(e)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	switch e.kind {
	case strictFolder:
		w.stats.Dirs++
	case strictLink:
		w.stats.Links++
	default:
		w.stats.Files++
		w.stats.Bytes += max(e.size, 0)
	}
	if w.pace != nil {
		w.pace()
	}
	return nil
}

// empty removes everything in dir.
func (w *linkSafeWalk) empty(dir *strictDir, depth int) error {
	// On Linux and macOS a folder its owner may not write to keeps everything in
	// it, because there an unlink is decided by the folder's permission. Failing
	// that, the unlink below fails and is reported.
	if err := dir.makeOwnerWritable(); err != nil {
		logLocalOnly("[worktree] could not make %s writable before deleting what is in it: %v", dir.path, err)
	}
	entries, err := dir.list()
	if err != nil {
		// An unreadable directory is never force-deleted around: report it.
		return fmt.Errorf("reading %s: %w", dir.path, err)
	}
	for _, e := range entries {
		if err := w.passOver(w.remove(dir, e, depth+1)); err != nil {
			return err
		}
	}
	return nil
}

// removeOneWithin removes exactly one thing: a file, a link itself (never its
// target), or an empty folder. path is inside the trusted folder base and is reached
// from it through no link. What is already gone is success.
func removeOneWithin(base, path string) error {
	parent, name, err := openStrictParentOf(base, path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.remove(name)
}

// countReparsePoints walks path and returns how many symlinks and junctions it
// holds, without following or removing any. The scan a clone has to pass
// (§4.3.1) and a cheap way for a test to assert the walk's frame of reference.
func countReparsePoints(path string) (int, error) {
	parent, name, err := openStrictParent(filepath.Dir(path), filepath.Base(path))
	if err == nil {
		defer parent.Close()
		var e strictEntry
		if e, err = parent.lstat(name); err == nil {
			return countLinksIn(parent, e)
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	return 0, err
}

func countLinksIn(parent *strictDir, e strictEntry) (int, error) {
	switch e.kind {
	case strictLink:
		return 1, nil
	case strictOther:
		return 0, nil
	}
	dir, err := parent.dir(e.name)
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	entries, err := dir.list()
	if err != nil {
		return 0, err
	}
	total := 0
	for _, child := range entries {
		n, cerr := countLinksIn(dir, child)
		total += n
		if cerr != nil {
			return total, cerr
		}
	}
	return total, nil
}
