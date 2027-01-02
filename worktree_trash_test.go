package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Tests for the two-phase delete: the rename to trash, the check after it, the
// pointer, the record, and the reaper (worktree_trash.go; build plan card
// T1.12). Every removal here runs removeWorktree on newWorktreeFixture with
// real git, under roots from tempRootDir.

// The suite never reaps in the background: a removal in one test would
// otherwise send the reaper into its trash while that test, or the next one,
// is still asserting on it. Tests drive reapWorktreeTrash and drainTrashReaper
// themselves, and the one test of the goroutine turns it back on
// (enableTrashReaperGoroutine). No retry timer runs either: a pass that leaves
// an entry would otherwise send the reaper back minutes later, into whichever
// test is running then; the one test of the retries records them.
func init() {
	trashReaper.autoStart = false
	trashReapRetryAfter = func(time.Duration, func()) {}
}

// ─── helpers ────────────────────────────────────────────────────────────────

// cleanTrashLinkSafely removes root's trash with the link-safe walk when the
// test ends, BEFORE tempRootDir's os.RemoveAll, which would follow a junction a
// test left in an entry and empty its target. Register it after any link the
// test makes (t.Cleanup runs last-registered first).
func cleanTrashLinkSafely(t *testing.T, root string) {
	t.Helper()
	t.Cleanup(func() { _, _ = linkSafeRemoveAll(trashDirOf(root)) })
}

// trashEntryNames lists root's trash, by name.
func trashEntryNames(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(trashDirOf(root))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		t.Fatalf("listing the trash: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// onlyTrashEntry is the path of the one entry in root's trash.
func onlyTrashEntry(t *testing.T, root string) string {
	t.Helper()
	names := trashEntryNames(t, root)
	if len(names) != 1 {
		t.Fatalf("the trash holds %v, want exactly one entry", names)
	}
	return filepath.Join(trashDirOf(root), names[0])
}

// stubTrashRenamePause counts the pauses between rename tries instead of
// sleeping.
func stubTrashRenamePause(t *testing.T) *int {
	t.Helper()
	n := new(int)
	prev := trashRenamePause
	trashRenamePause = func() { *n++ }
	t.Cleanup(func() { trashRenamePause = prev })
	return n
}

// stubTrashRename replaces every rename the trash makes.
func stubTrashRename(t *testing.T, rename func(from, to string) error) {
	t.Helper()
	prev := trashRename
	trashRename = func(_, from, to string) error { return rename(from, to) }
	t.Cleanup(func() { trashRename = prev })
}

// onTrashRename runs fn right after a removal renamed a worktree into the
// trash, before the check after the rename.
func onTrashRename(t *testing.T, fn func(entry string)) {
	t.Helper()
	prev := worktreeRemoveAfterTrashRename
	worktreeRemoveAfterTrashRename = fn
	t.Cleanup(func() { worktreeRemoveAfterTrashRename = prev })
}

// failTrashPointerUnlink makes every pointer unlink in the trash fail until
// the returned restore runs (also at cleanup).
func failTrashPointerUnlink(t *testing.T) (restore func()) {
	t.Helper()
	prev := trashPointerUnlink
	trashPointerUnlink = func(string, func() error) error { return errors.New("unlink refused by the test") }
	restore = func() { trashPointerUnlink = prev }
	t.Cleanup(restore)
	return restore
}

// isolateTrashRoots gives the test a list of trash roots of its own, in a
// fresh folder.
func isolateTrashRoots(t *testing.T) {
	t.Helper()
	prev := trashRootsPath
	path := filepath.Join(tempRootDir(t), trashRootsFileName)
	trashRootsPath = func() string { return path }
	t.Cleanup(func() { trashRootsPath = prev })
}

// clearTrashReaperPending empties the reaper's pending set: other tests' kicks
// leave their roots in it while the goroutine is off.
func clearTrashReaperPending(t *testing.T) {
	t.Helper()
	trashReaper.mu.Lock()
	trashReaper.pending = map[string]string{}
	trashReaper.mu.Unlock()
}

// clearTrashOrphans empties the records waiting for the reaper
// (reclaimTrashOrphanRecords), which are process-wide: a test that asserts a
// pass did nothing at all must not count another test's. The list on disk is
// read no more: the next record noted writes it again from memory.
func clearTrashOrphans(t *testing.T) {
	t.Helper()
	trashOrphans.mu.Lock()
	trashOrphans.records = map[string]trashOrphanRecord{}
	trashOrphans.loaded = true
	trashOrphans.mu.Unlock()
}

// isolateTrashRecords gives the test a list of waiting admin records of its
// own, in a fresh folder, starting empty in memory too; the process-wide list
// comes back at cleanup.
func isolateTrashRecords(t *testing.T) {
	t.Helper()
	prevPath := trashRecordsPath
	path := filepath.Join(tempRootDir(t), trashRecordsFileName)
	trashRecordsPath = func() string { return path }
	trashOrphans.mu.Lock()
	prevRecords, prevLoaded := trashOrphans.records, trashOrphans.loaded
	trashOrphans.records, trashOrphans.loaded = map[string]trashOrphanRecord{}, true
	trashOrphans.mu.Unlock()
	t.Cleanup(func() {
		trashRecordsPath = prevPath
		trashOrphans.mu.Lock()
		trashOrphans.records, trashOrphans.loaded = prevRecords, prevLoaded
		trashOrphans.mu.Unlock()
	})
}

// forgetTrashOrphansInMemory is what a restart does to the records waiting:
// the next use reads them from the list on disk again.
func forgetTrashOrphansInMemory(t *testing.T) {
	t.Helper()
	trashOrphans.mu.Lock()
	trashOrphans.records, trashOrphans.loaded = map[string]trashOrphanRecord{}, false
	trashOrphans.mu.Unlock()
}

// assertStillRegistered checks the worktree at path passes the removal's own
// registration proof: its pointer, its admin record and git's list agree.
func assertStillRegistered(t *testing.T, fx wtFixture, path string) {
	t.Helper()
	assertWorktreeIntact(t, path)
	if _, err := wtAdminDir(context.Background(), fx.MainRepo, path); err != nil {
		t.Fatalf("the worktree at %s is no longer registered: %v", path, err)
	}
	if _, err := wtGit(context.Background(), path, "status", "--porcelain"); err != nil {
		t.Fatalf("git status in %s: %v", path, err)
	}
}

// handRenameIntoTrash moves the worktree at rel into its root's trash by hand,
// under a name of the reaper's pattern, as a removal that stopped right after
// its rename leaves it.
func handRenameIntoTrash(t *testing.T, fx wtFixture, rel string) string {
	t.Helper()
	wt, err := resolveWorktreePath(fx.Root, rel)
	if err != nil {
		t.Fatal(err)
	}
	name, err := trashEntryName(wt, time.Now().UnixNano())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(trashDirOf(fx.Root), 0o700); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(trashDirOf(fx.Root), name)
	if err := os.Rename(wt.Abs, entry); err != nil {
		t.Fatalf("renaming by hand: %v", err)
	}
	return entry
}

// otherFeatureReq is an ensure of the same repository's folder in another
// feature folder.
func (fx wtFixture) otherFeatureReq(branch string) worktreeEnsureRequest {
	return fx.featureReq("other-feature-001122334455", branch)
}

// ─── the rename, the answer, the reap ───────────────────────────────────────

// A removal moves the folder into the trash and answers: removed, with
// reclaim deferred and the entry's name; the entry has no git pointer; the
// admin record and the emptied feature folder are gone; nothing was deleted
// yet. The reap then deletes the entry and the emptied trash folder.
func TestRemoveWorktreeRenamesIntoTheTrashAndTheReaperDeletesIt(t *testing.T) {
	fx, created := busyFixture(t, "feature/into-the-trash")
	wtWrite(t, filepath.Join(created.Path, "node_modules", "pkg", "index.js"), "ignored, rebuildable\n")
	adminDir, err := wtAdminDir(context.Background(), fx.MainRepo, created.Path)
	if err != nil {
		t.Fatal(err)
	}

	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoved(t, res, created.Path)
	if res.Reclaim != trashReclaimDeferred || res.TrashPointerLeft {
		t.Fatalf("res = %+v, want reclaim %q and no pointer left", res, trashReclaimDeferred)
	}
	if !trashEntryPattern.MatchString(res.TrashEntry) || strings.ContainsAny(res.TrashEntry, `/\`) {
		t.Fatalf("trashEntry = %q, want the entry's name only, of the reaper's pattern", res.TrashEntry)
	}
	if res.Deleted != (linkSafeDeleteStats{}) {
		t.Fatalf("res.Deleted = %+v, want zero counts: nothing is deleted before the answer", res.Deleted)
	}
	for _, check := range []string{"renamed_to_trash", "unchanged_after_rename", "trash_pointer_unlinked", "one_admin_record_removed", "feature_dir_removed"} {
		if !hasCheck(res, check) {
			t.Fatalf("res.ChecksPassed = %v, want %s", res.ChecksPassed, check)
		}
	}
	if hasCheck(res, "link_safe_delete") {
		t.Fatalf("res.ChecksPassed = %v claims a delete the answer did not make", res.ChecksPassed)
	}
	entry := onlyTrashEntry(t, fx.Root)
	if filepath.Base(entry) != res.TrashEntry {
		t.Fatalf("the trash holds %s, the answer names %s", filepath.Base(entry), res.TrashEntry)
	}
	if _, err := os.Lstat(filepath.Join(entry, ".git")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the entry still has its git pointer: %v", err)
	}
	if _, err := os.Stat(filepath.Join(entry, "node_modules", "pkg", "index.js")); err != nil {
		t.Fatalf("the entry lost its files before the reap: %v", err)
	}
	if _, err := os.Stat(adminDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the admin record survived the removal: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(created.Path)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the emptied feature folder survived: %v", err)
	}

	stats := reapWorktreeTrash(fx.Root)
	if stats.Reaped != 1 || stats.Failed != 0 || stats.Foreign != 0 || stats.Skipped != 0 {
		t.Fatalf("reap = %+v, want the one entry reaped", stats)
	}
	if stats.Deleted.Files < 3 || stats.Deleted.Bytes == 0 {
		t.Fatalf("reap = %+v, want the entry's files deleted", stats)
	}
	if _, err := os.Lstat(trashDirOf(fx.Root)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the emptied trash folder survived the reap: %v", err)
	}
	// The shared aixwt folder is never the reaper's.
	if _, err := os.Stat(filepath.Join(fx.Root, worktreeRootSegment)); err != nil {
		t.Fatalf("the reap removed aixwt: %v", err)
	}
}

// The name is the feature's key, the repository's discriminator and the time,
// and every name a removal can make is the reaper's pattern; nothing else is.
func TestTrashEntryNameIsTheReapersPattern(t *testing.T) {
	wt := resolvedWorktreePath{Rel: "aixwt/" + wtTestFeatureFolder + "/" + wtTestRepoFolder,
		FeatureFolder: wtTestFeatureFolder, RepoFolder: wtTestRepoFolder}
	name, err := trashEntryName(wt, time.Now().UnixNano())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(name, "aabbccddeeff-7b3c91-") || !trashEntryPattern.MatchString(name) {
		t.Fatalf("entry name %q, want aabbccddeeff-7b3c91-<base36> of the reaper's pattern", name)
	}
	for _, bad := range []string{
		name + trashHeldSuffix, strings.ToUpper(name), "aabbccddeef-7b3c91-" + name[20:],
		"aabbccddeeff-7b3c9-" + name[20:], "aabbccddeeff-7b3c91-abc", "aabbccddeeff-7b3c91-0123456789abcde",
		"aabbccddeeff-7b3c91-" + name[20:] + "/x", "notes", "",
	} {
		if trashEntryPattern.MatchString(bad) {
			t.Errorf("the reaper's pattern admits %q", bad)
		}
	}
}

// ─── the trash folder must be real ──────────────────────────────────────────

// `.aix-trash` planted as a junction (a symlink off Windows): the removal is
// refused trash_unavailable, the worktree and its record are untouched, and
// nothing is written through the link.
func TestRemoveWorktreeRefusesATrashThatIsALink(t *testing.T) {
	fx, created := busyFixture(t, "feature/linked-trash")
	target := filepath.Join(fx.Base, "somebody-elses")
	wtWrite(t, filepath.Join(target, "precious.txt"), "do not delete\n")
	makeAbsDirLink(t, trashDirOf(fx.Root), target)

	_, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if got := worktreePolicyRuleOf(err); got != ruleTrashUnavailable {
		t.Fatalf("err = %v (rule %q), want %q", err, got, ruleTrashUnavailable)
	}
	assertStillRegistered(t, fx, created.Path)
	entries, rerr := os.ReadDir(target)
	if rerr != nil || len(entries) != 1 || entries[0].Name() != "precious.txt" {
		t.Fatalf("the link's target changed: %v (%v)", entries, rerr)
	}
	if n := fencedFeatureFolderCount(); n != 0 {
		t.Fatalf("the refusal left %d fence(s) held", n)
	}
}

func TestRemoveWorktreeRefusesATrashThatIsNotADirectory(t *testing.T) {
	fx, created := busyFixture(t, "feature/file-trash")
	wtWrite(t, trashDirOf(fx.Root), "not a folder\n")
	_, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if got := worktreePolicyRuleOf(err); got != ruleTrashUnavailable {
		t.Fatalf("err = %v (rule %q), want %q", err, got, ruleTrashUnavailable)
	}
	assertStillRegistered(t, fx, created.Path)
}

// somebodysFolder is a folder that is not ours: a `.git` pointer of its own
// and a file, under base.
func somebodysFolder(t *testing.T, dir string) {
	t.Helper()
	wtWrite(t, filepath.Join(dir, ".git"), "gitdir: /somebody/elses/.git/worktrees/theirs\n")
	wtWrite(t, filepath.Join(dir, "precious.txt"), "do not delete\n")
}

func assertSomebodysFolderUntouched(t *testing.T, dir string) {
	t.Helper()
	for _, f := range []string{".git", "precious.txt"} {
		if _, err := os.Lstat(filepath.Join(dir, f)); err != nil {
			t.Fatalf("%s was touched: %v", filepath.Join(dir, f), err)
		}
	}
}

// The path policy proved the feature folder and the worktree link-free when
// the removal began; the rename proves it again. Either one swapped for a link
// after the proofs (here on a confirmed delete, which runs no check after the
// rename) refuses the removal by the policy's own rule, with nothing moved and
// nothing unlinked through the link.
func TestRemoveWorktreeRefusesAFolderSwappedForALinkBeforeTheRename(t *testing.T) {
	cases := []struct {
		name string
		// swap replaces a folder of the worktree at path with a link to
		// somebody's folder, and returns that folder.
		swap func(t *testing.T, fx wtFixture, path string) string
	}{
		{"the worktree", func(t *testing.T, fx wtFixture, path string) string {
			theirs := filepath.Join(fx.Base, "theirs")
			somebodysFolder(t, theirs)
			if err := os.Rename(path, filepath.Join(fx.Base, "moved-worktree")); err != nil {
				t.Fatal(err)
			}
			makeAbsDirLink(t, path, theirs)
			return theirs
		}},
		{"the feature folder", func(t *testing.T, fx wtFixture, path string) string {
			parent := filepath.Join(fx.Base, "their-parent")
			theirs := filepath.Join(parent, filepath.Base(path))
			somebodysFolder(t, theirs)
			if err := os.Rename(filepath.Dir(path), filepath.Join(fx.Base, "moved-feature")); err != nil {
				t.Fatal(err)
			}
			makeAbsDirLink(t, filepath.Dir(path), parent)
			return theirs
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx, created := busyFixture(t, "feature/swapped-"+strings.ReplaceAll(tc.name, " ", "-"))
			var theirs string
			prev := worktreeRemoveBeforeCheck
			worktreeRemoveBeforeCheck = func(check string) {
				if check == "folder_not_in_use_before_delete" {
					theirs = tc.swap(t, fx, created.Path)
				}
			}
			t.Cleanup(func() { worktreeRemoveBeforeCheck = prev })
			req := fx.removeReq(fx.wtPath("demo"))
			req.DiscardChanges = true
			_, err := removeWorktree(context.Background(), req)
			if got := worktreePolicyRuleOf(err); got != rulePathComponentIsLink {
				t.Fatalf("err = %v (rule %q), want %q", err, got, rulePathComponentIsLink)
			}
			if theirs == "" {
				t.Fatal("premise: the folder was never swapped")
			}
			assertSomebodysFolderUntouched(t, theirs)
			if names := trashEntryNames(t, fx.Root); len(names) != 0 {
				t.Fatalf("the trash holds %v after a refusal", names)
			}
		})
	}
}

// The worktree swapped for a link in the instant between that check and the
// rename: the rename moves the LINK. What reached the trash is not the folder
// the checks read, so it goes back where it came from, busy `changing`, and no
// pointer is unlinked through it, on a confirmed delete too.
func TestRemoveWorktreePutsBackAnEntryThatIsALink(t *testing.T) {
	fx, created := busyFixture(t, "feature/link-in-the-trash")
	cleanTrashLinkSafely(t, fx.Root)
	adminDir, err := wtAdminDir(context.Background(), fx.MainRepo, created.Path)
	if err != nil {
		t.Fatal(err)
	}
	theirs := filepath.Join(fx.Base, "theirs")
	somebodysFolder(t, theirs)
	swapped := false
	stubTrashRename(t, func(from, to string) error {
		if !swapped && pathIdentityKey(from) == pathIdentityKey(created.Path) {
			swapped = true
			if err := os.Rename(created.Path, filepath.Join(fx.Base, "moved-worktree")); err != nil {
				return err
			}
			makeAbsDirLink(t, created.Path, theirs)
		}
		return os.Rename(from, to)
	})
	req := fx.removeReq(fx.wtPath("demo"))
	req.DiscardChanges = true
	res, err := removeWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusyChanging)
	assertSomebodysFolderUntouched(t, theirs)
	if info, lerr := os.Lstat(created.Path); lerr != nil || !isWorktreeLink(info, created.Path) {
		t.Fatalf("the link did not go back to %s: %v", created.Path, lerr)
	}
	if _, serr := os.Stat(filepath.Join(adminDir, "HEAD")); serr != nil {
		t.Fatalf("the admin record was touched: %v", serr)
	}
	if names := trashEntryNames(t, fx.Root); len(names) != 0 {
		t.Fatalf("the trash still holds %v", names)
	}
}

// ─── a refused rename ───────────────────────────────────────────────────────

// Any rename failure that is not something holding the folder is a command
// error, tried once, and nothing has changed: no entry, and no trash folder
// left behind by this attempt.
func TestRemoveWorktreeAnswersAnyOtherRenameFailureAsACommandError(t *testing.T) {
	fx, created := busyFixture(t, "feature/rename-fails")
	pauses := stubTrashRenamePause(t)
	stubTrashRename(t, func(from, to string) error {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: errors.New("the test refuses it")}
	})
	_, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err == nil || !strings.Contains(err.Error(), "the test refuses it") {
		t.Fatalf("err = %v, want the rename's failure as a command error", err)
	}
	if *pauses != 0 {
		t.Fatalf("a failure that is not busy was tried again (%d pause(s))", *pauses)
	}
	assertStillRegistered(t, fx, created.Path)
	if _, serr := os.Lstat(trashDirOf(fx.Root)); !errors.Is(serr, fs.ErrNotExist) {
		t.Fatalf("a refused attempt left its trash folder: %v", serr)
	}
}

// ─── the check after the rename ─────────────────────────────────────────────

// A write that lands between the proofs and the rename: busy `changing`, the
// folder back at its path with the write in it, and the admin record intact.
func TestRemoveWorktreePutsTheFolderBackWhenALateWriteLandsInIt(t *testing.T) {
	fx, created := busyFixture(t, "feature/late-write")
	onTrashRename(t, func(entry string) {
		wtWrite(t, filepath.Join(entry, "late.txt"), "written after the proofs\n")
	})
	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusyChanging)
	assertStillRegistered(t, fx, created.Path)
	if _, err := os.Stat(filepath.Join(created.Path, "late.txt")); err != nil {
		t.Fatalf("the late write did not come back with the folder: %v", err)
	}
	if names := trashEntryNames(t, fx.Root); len(names) != 0 {
		t.Fatalf("the trash still holds %v after the folder went back", names)
	}
	if res.TrashEntry != "" || res.Reclaim != "" {
		t.Fatalf("res = %+v, a busy answer names no trash entry", res)
	}
}

// The feature folder is swapped for a link after the last look at it, and the link
// leads to a folder that holds one of the same name: here somebody's own checkout.
// Nothing is moved, and so nothing is ever reaped, on a discard too.
func TestRemoveWorktreeMovesNothingThroughASwappedFolder(t *testing.T) {
	for _, discard := range []bool{false, true} {
		t.Run(fmt.Sprintf("discard=%v", discard), func(t *testing.T) {
			fx, created := busyFixture(t, "feature/swapped-parent")
			theirs := filepath.Join(filepath.Dir(fx.Root), "their-projects")
			precious := map[string]string{filepath.Base(created.Path) + "/unpushed.txt": "work"}
			writeTree(t, theirs, precious)
			link := filepath.Join(filepath.Dir(fx.Root), "waiting-link")
			makeAbsDirLink(t, link, theirs)
			feature := filepath.Dir(created.Path)
			t.Cleanup(func() { _ = os.Remove(feature) })
			swapped := false
			stubTrashRename(t, func(from, to string) error {
				if !swapped {
					swapped = true
					if err := swapForLink(feature, link); err != nil {
						t.Errorf("premise: %v", err)
					}
				}
				return renameWithin(fx.Root, from, to)
			})
			req := fx.removeReq(fx.wtPath("demo"))
			req.DiscardChanges = discard
			res, err := removeWorktree(context.Background(), req)
			if !swapped {
				t.Fatal("premise: nothing was renamed")
			}
			if res.Removed || worktreePolicyRuleOf(err) != rulePathComponentIsLink {
				t.Errorf("res = %+v, err = %v; want the link refused", res, err)
			}
			reapWorktreeTrash(fx.Root)
			wantTree(t, theirs, precious)
		})
	}
}

// Another folder took the worktree's place after the proofs, and with its name. What
// was moved is not what they read, so it goes back, on a discard too, which checks
// nothing else after the rename.
func TestRemoveWorktreePutsBackAFolderThatIsNotTheOneItChecked(t *testing.T) {
	fx, created := busyFixture(t, "feature/replaced")
	theirs := filepath.Join(filepath.Dir(fx.Root), "theirs")
	precious := map[string]string{"unpushed.txt": "work"}
	writeTree(t, theirs, precious)
	replaced := false
	stubTrashRename(t, func(from, to string) error {
		if !replaced {
			replaced = true
			if err := errors.Join(os.Rename(created.Path, created.Path+".kept"), os.Rename(theirs, created.Path)); err != nil {
				t.Errorf("premise: %v", err)
			}
		}
		return renameWithin(fx.Root, from, to)
	})
	req := fx.removeReq(fx.wtPath("demo"))
	req.DiscardChanges = true
	res, err := removeWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusyChanging)
	if !strings.Contains(res.Detail, "not the folder its checks read") {
		t.Errorf("res.Detail = %q, want it to say why", res.Detail)
	}
	reapWorktreeTrash(fx.Root)
	wantTree(t, created.Path, precious)
}

// A check that cannot run proves nothing either way, so it takes the same path:
// a status that fails, and one whose command context has ended.
func TestRemoveWorktreeCountsACheckThatCannotRunAsAWrite(t *testing.T) {
	t.Run("the status fails", func(t *testing.T) {
		fx, created := busyFixture(t, "feature/check-fails")
		prev := trashEntryStatus
		trashEntryStatus = func(context.Context, string, ...string) (string, error) {
			return "", &wtGitError{Args: []string{"status"}, Stderr: "fatal: the test says no", Err: errors.New("exit status 128")}
		}
		t.Cleanup(func() { trashEntryStatus = prev })
		res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
		if err != nil {
			t.Fatalf("removeWorktree: %v", err)
		}
		assertRemoveBusy(t, res, worktreeBusyChanging)
		if !strings.Contains(res.Detail, "could not run") {
			t.Fatalf("res.Detail = %q, want it to say the check could not run", res.Detail)
		}
		assertStillRegistered(t, fx, created.Path)
	})
	t.Run("the command's time runs out", func(t *testing.T) {
		fx, created := busyFixture(t, "feature/check-times-out")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		onTrashRename(t, func(string) { cancel() })
		res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
		if err != nil {
			t.Fatalf("removeWorktree: %v", err)
		}
		assertRemoveBusy(t, res, worktreeBusyChanging)
		if !strings.Contains(res.Detail, "timed out") {
			t.Fatalf("res.Detail = %q, want the git call's timeout", res.Detail)
		}
		assertStillRegistered(t, fx, created.Path)
	})
}

// A worktree with a checked-out submodule: the check after the rename reads
// the submodule's files at their new path (its own core.worktree still names
// the old one, so a status that looks inside it from the superproject cannot
// run). A clean one is removed, and a write into it after the proofs puts the
// folder back.
func TestRemoveWorktreeChecksASubmodulesFilesAfterTheRename(t *testing.T) {
	t.Run("clean", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, "feature/submodule-clean")
		res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
		if err != nil {
			t.Fatalf("removeWorktree: %v", err)
		}
		assertRemoved(t, res, sw.path)
		if !hasCheck(res, "unchanged_after_rename") {
			t.Fatalf("res.ChecksPassed = %v, want the check after the rename", res.ChecksPassed)
		}
	})
	t.Run("a late write inside the submodule", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, "feature/submodule-late")
		onTrashRename(t, func(entry string) {
			wtWrite(t, filepath.Join(entry, "sub", "late.txt"), "written after the proofs\n")
		})
		res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
		if err != nil {
			t.Fatalf("removeWorktree: %v", err)
		}
		assertRemoveBusy(t, res, worktreeBusyChanging)
		if !strings.Contains(res.Detail, "submodule sub") {
			t.Fatalf("res.Detail = %q, want the submodule named", res.Detail)
		}
		assertStillRegistered(t, sw.fx, sw.path)
		if _, err := os.Stat(filepath.Join(sw.sub, "late.txt")); err != nil {
			t.Fatalf("the late write did not come back with the folder: %v", err)
		}
	})
}

// A confirmed feature delete proved nothing clean, so there is nothing to
// compare after the rename: no check runs, and the folder goes.
func TestRemoveWorktreeDiscardChangesRunsNoCheckAfterTheRename(t *testing.T) {
	fx, created := busyFixture(t, "feature/discard-no-check")
	wtWrite(t, filepath.Join(created.Path, "uncommitted.txt"), "the person confirmed this goes\n")
	calls := 0
	prev := trashEntryStatus
	trashEntryStatus = func(ctx context.Context, dir string, args ...string) (string, error) {
		calls++
		return prev(ctx, dir, args...)
	}
	t.Cleanup(func() { trashEntryStatus = prev })
	req := fx.removeReq(fx.wtPath("demo"))
	req.DiscardChanges = true
	res, err := removeWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoved(t, res, created.Path)
	if calls != 0 || hasCheck(res, "unchanged_after_rename") {
		t.Fatalf("a discard ran the check after the rename (%d status call(s), %v)", calls, res.ChecksPassed)
	}
	if !res.ChangesDiscarded || res.Reclaim != trashReclaimDeferred {
		t.Fatalf("res = %+v, want the discard reported and the reclaim deferred", res)
	}
}

// The check after the rename is a read like every other git read of a
// removal: it starts no file-system monitor and rewrites no index. Real git,
// with the owner's global core.fsmonitor naming a program that records each
// run, and stale stat data in the worktree's and the submodule's indexes,
// which a status taking optional locks writes back. The removal runs to the
// end; the indexes are compared right before the admin record (which holds
// them) is removed.
func TestRemoveWorktreeTheCheckAfterTheRenameIsARead(t *testing.T) {
	resetTrackedCwds()
	t.Cleanup(resetTrackedCwds)
	stubProcessScan(t, noProcessInside)
	sw := newSubmoduleWorktree(t, "feature/check-is-a-read")

	twoHoursAgo := time.Now().Add(-2 * time.Hour)
	for _, f := range []string{filepath.Join(sw.path, "README.md"), filepath.Join(sw.sub, "sub.txt")} {
		if err := os.Chtimes(f, twoHoursAgo, twoHoursAgo); err != nil {
			t.Fatalf("chtimes %s: %v", f, err)
		}
	}
	indexes := map[string][]byte{}
	for _, dir := range []string{sw.path, sw.sub} {
		idx := gitIndexOf(t, dir)
		raw, err := os.ReadFile(idx)
		if err != nil {
			t.Fatalf("read %s: %v", idx, err)
		}
		indexes[idx] = raw
	}

	control := filepath.Join(sw.fx.Base, "control")
	wtMustGit(t, sw.fx.Base, "init", "-q", control)
	wtConfigRepo(t, control)
	wtWrite(t, filepath.Join(control, "control.txt"), "control\n")
	wtMustGit(t, control, "add", "-A")
	wtMustGit(t, control, "commit", "-q", "-m", "control")
	monitorDir := filepath.Join(sw.fx.Base, "monitor")
	program := filepath.Join(monitorDir, "fsmonitor.sh")
	ranLog := filepath.Join(monitorDir, "ran.log")
	wtWrite(t, program, "#!/bin/sh\necho \"$PWD\" >> \"$(dirname \"$0\")/ran.log\"\nexit 1\n")
	if err := os.Chmod(program, 0o755); err != nil {
		t.Fatal(err)
	}
	wtMustGit(t, sw.fx.Base, "config", "--global", "core.fsmonitor", filepath.ToSlash(program))
	t.Cleanup(func() {
		_, _ = wtGit(context.Background(), sw.fx.Base, "config", "--global", "--unset", "core.fsmonitor")
	})
	wtMustGit(t, control, "status", "--porcelain")
	if _, err := os.Stat(ranLog); err != nil {
		t.Skipf("this git does not run a core.fsmonitor program (%v), so there is nothing to prove here", err)
	}
	if err := os.Remove(ranLog); err != nil {
		t.Fatal(err)
	}

	compared := false
	prevHook := worktreeRemoveBeforeRecordRemoval
	worktreeRemoveBeforeRecordRemoval = func(string) {
		compared = true
		for idx, before := range indexes {
			after, err := os.ReadFile(idx)
			if err != nil {
				t.Errorf("read %s: %v", idx, err)
				continue
			}
			if !bytes.Equal(after, before) {
				t.Errorf("a read of the removal rewrote the index %s", idx)
			}
		}
	}
	t.Cleanup(func() { worktreeRemoveBeforeRecordRemoval = prevHook })

	res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoved(t, res, sw.path)
	if !compared || !hasCheck(res, "unchanged_after_rename") {
		t.Fatalf("the check after the rename did not run (%v)", res.ChecksPassed)
	}
	if ran, err := os.ReadFile(ranLog); err == nil {
		t.Fatalf("a read of the removal ran the configured fsmonitor program, in:\n%s", ran)
	}
}

// ─── renaming back fails ────────────────────────────────────────────────────

// The check found a write and the folder cannot go back: the entry becomes
// `<entry>.held`, which the reaper never deletes, the admin record is kept,
// and the answer is a command error naming both paths.
func TestRemoveWorktreeHoldsAnEntryItCannotPutBack(t *testing.T) {
	fx, created := busyFixture(t, "feature/cannot-go-back")
	stubTrashRenamePause(t)
	adminDir, err := wtAdminDir(context.Background(), fx.MainRepo, created.Path)
	if err != nil {
		t.Fatal(err)
	}
	onTrashRename(t, func(entry string) {
		wtWrite(t, filepath.Join(entry, "late.txt"), "written after the proofs\n")
	})
	stubTrashRename(t, func(from, to string) error {
		if pathIdentityKey(to) == pathIdentityKey(created.Path) {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: errors.New("the old path is taken")}
		}
		return os.Rename(from, to)
	})
	_, err = removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err == nil {
		t.Fatal("a folder that could not go back answered without an error")
	}
	names := trashEntryNames(t, fx.Root)
	if len(names) != 1 || !strings.HasSuffix(names[0], trashHeldSuffix) {
		t.Fatalf("the trash holds %v, want one .held entry", names)
	}
	held := filepath.Join(trashDirOf(fx.Root), names[0])
	if !strings.Contains(err.Error(), created.Path) || !strings.Contains(err.Error(), held) {
		t.Fatalf("err = %v, want both paths named", err)
	}
	if _, serr := os.Stat(adminDir); serr != nil {
		t.Fatalf("the admin record was removed: %v", serr)
	}
	if _, serr := os.Stat(filepath.Join(held, "late.txt")); serr != nil {
		t.Fatalf("the late write is not in the held entry: %v", serr)
	}

	stats := reapWorktreeTrash(fx.Root)
	if stats.Reaped != 0 || stats.Foreign != 1 {
		t.Fatalf("reap = %+v, want the held entry counted and never deleted", stats)
	}
	if _, serr := os.Stat(filepath.Join(held, "late.txt")); serr != nil {
		t.Fatalf("the reap deleted the held entry's files: %v", serr)
	}
}

// After a `.held`, the server asks again: that removal finds the folder gone
// and removes the admin record the held folder's pointer names. The pointer
// goes first, so the freed name reaches nothing: the held folder keeps its
// files, and git finds no repository in it, where it would otherwise act on
// whichever worktree git gives the name to next.
func TestRemoveWorktreeRetryAfterAHeldEntryFreesNoNameItsPointerNames(t *testing.T) {
	fx, created := busyFixture(t, "feature/held-then-retried")
	stubTrashRenamePause(t)
	onTrashRename(t, func(entry string) {
		wtWrite(t, filepath.Join(entry, "late.txt"), "written after the proofs\n")
	})
	stubTrashRename(t, func(from, to string) error {
		if pathIdentityKey(to) == pathIdentityKey(created.Path) {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: errors.New("the old path is taken")}
		}
		return os.Rename(from, to)
	})
	if _, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo"))); err == nil {
		t.Fatal("a folder that could not go back answered without an error")
	}
	names := trashEntryNames(t, fx.Root)
	if len(names) != 1 || !strings.HasSuffix(names[0], trashHeldSuffix) {
		t.Fatalf("the trash holds %v, want one .held entry", names)
	}
	held := filepath.Join(trashDirOf(fx.Root), names[0])
	adminDir, ok := entryPointerRecord(held)
	if !ok {
		t.Fatal("premise: the held folder's pointer names no record")
	}
	recordState := map[string][]byte{}
	for _, name := range []string{"HEAD", "index"} {
		raw, rerr := os.ReadFile(filepath.Join(adminDir, name))
		if rerr != nil {
			t.Fatalf("premise: the record has no %s: %v", name, rerr)
		}
		recordState[name] = raw
	}

	worktreeRemoveAfterTrashRename = func(string) {}
	pointerGoneFirst := false
	prevHook := worktreeRemoveBeforeRecordRemoval
	worktreeRemoveBeforeRecordRemoval = func(string) {
		_, err := os.Lstat(filepath.Join(held, ".git"))
		pointerGoneFirst = errors.Is(err, fs.ErrNotExist)
	}
	t.Cleanup(func() { worktreeRemoveBeforeRecordRemoval = prevHook })
	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil || !res.Removed || !res.AdminDirRemoved {
		t.Fatalf("the retry = %+v, %v; want removed through the folder-already-gone branch", res, err)
	}
	if !pointerGoneFirst {
		t.Fatal("the admin record was removed while the held folder's pointer still named it")
	}
	// The record that goes is the last thing that said where the late write
	// is, so the answer says it.
	if !strings.Contains(res.Detail, filepath.Base(held)) {
		t.Fatalf("res.Detail = %q, want the held folder %s named", res.Detail, filepath.Base(held))
	}
	if _, err := os.Stat(filepath.Join(held, "late.txt")); err != nil {
		t.Fatalf("the held folder lost its files: %v", err)
	}
	if out, err := wtGit(context.Background(), held, "rev-parse", "--git-dir"); err == nil {
		t.Fatalf("git still finds a repository in the held folder (%s)", out)
	}
	// What its owner needs to see what the late write changed went into the
	// folder before the pointer: the record's HEAD and index, byte for byte.
	for name, want := range recordState {
		got, err := os.ReadFile(filepath.Join(held, trashKeptGitDir, name))
		if err != nil {
			t.Fatalf("the held folder has no copy of its record's %s: %v", name, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("the held folder's copy of %s differs from its record's", name)
		}
	}
	if _, err := os.Stat(filepath.Join(held, trashKeptGitDir, "README.txt")); err != nil {
		t.Fatalf("the held folder's copy carries no README: %v", err)
	}
}

// Neither renaming back nor renaming to `.held` works: the entry is kept where
// it is, by a marker file beside it, and the reaper never deletes it.
func TestRemoveWorktreeKeepsAnEntryInPlaceWhenNeitherRenameWorks(t *testing.T) {
	fx, created := busyFixture(t, "feature/kept-in-place")
	stubTrashRenamePause(t)
	adminDir, err := wtAdminDir(context.Background(), fx.MainRepo, created.Path)
	if err != nil {
		t.Fatal(err)
	}
	onTrashRename(t, func(entry string) {
		wtWrite(t, filepath.Join(entry, "late.txt"), "written after the proofs\n")
	})
	moves := 0
	stubTrashRename(t, func(from, to string) error {
		moves++
		if moves == 1 {
			return os.Rename(from, to) // the move into the trash
		}
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: errors.New("everything is held")}
	})
	_, err = removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err == nil {
		t.Fatal("an entry that could be neither put back nor held answered without an error")
	}
	var entry string
	for _, n := range trashEntryNames(t, fx.Root) {
		if trashEntryPattern.MatchString(n) {
			entry = filepath.Join(trashDirOf(fx.Root), n)
		}
	}
	if entry == "" {
		t.Fatalf("the trash holds %v, want the entry kept where it is", trashEntryNames(t, fx.Root))
	}
	if _, serr := os.Lstat(entry + trashHeldSuffix); serr != nil {
		t.Fatalf("no marker keeps %s: %v", entry, serr)
	}
	if !strings.Contains(err.Error(), entry) || !strings.Contains(err.Error(), created.Path) {
		t.Fatalf("err = %v, want the paths named", err)
	}
	if _, serr := os.Stat(adminDir); serr != nil {
		t.Fatalf("the admin record was removed: %v", serr)
	}

	stats := reapWorktreeTrash(fx.Root)
	if stats.Reaped != 0 {
		t.Fatalf("reap = %+v, want nothing deleted", stats)
	}
	if _, serr := os.Stat(filepath.Join(entry, "late.txt")); serr != nil {
		t.Fatalf("the reap deleted the kept entry's files: %v", serr)
	}
}

// ─── the pointer ────────────────────────────────────────────────────────────

// The pointer cannot be unlinked: the answer is still removed, with
// trashPointerLeft, and the admin record is kept. While it is pending no
// worktree and no companion is created, on this root or another. The next
// reap unlinks it, and creation works again.
func TestRemoveWorktreeLeavesThePointerAndTheRecordWhenTheUnlinkFails(t *testing.T) {
	fx, created := busyFixture(t, "feature/pointer-stuck")
	ctx := context.Background()
	// A second worktree that already exists, to reach the companion's own
	// creation below.
	other, err := ensureWorktree(ctx, fx.otherFeatureReq("feature/other"))
	if err != nil {
		t.Fatal(err)
	}
	restore := failTrashPointerUnlink(t)
	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoved(t, res, created.Path)
	if !res.TrashPointerLeft || res.AdminDirRemoved || res.Reclaim != trashReclaimDeferred {
		t.Fatalf("res = %+v, want removed with the pointer and the record left", res)
	}
	if _, serr := os.Stat(res.AdminDir); serr != nil {
		t.Fatalf("the admin record was removed while its pointer was left: %v", serr)
	}
	entry := onlyTrashEntry(t, fx.Root)
	if _, serr := os.Lstat(filepath.Join(entry, ".git")); serr != nil {
		t.Fatalf("premise: the pointer should still be there: %v", serr)
	}

	// No new worktree: neither at the removed path (registered, folder
	// missing), nor anywhere else.
	before := wtMustGit(t, fx.MainRepo, "worktree", "list", "--porcelain")
	if _, err := ensureWorktree(ctx, fx.ensureReq("feature/pointer-stuck-again")); err == nil || !strings.Contains(err.Error(), entry) {
		t.Fatalf("ensure while a pointer is pending = %v, want a refusal naming %s", err, entry)
	}
	third := fx.ensureReq("feature/third")
	third.Path = filepath.Join("aixwt", "third-feature-a1b2c3d4e5f6", "demo"+wtTestRepoDiscriminator)
	if _, err := ensureWorktree(ctx, third); err == nil || !strings.Contains(err.Error(), entry) {
		t.Fatalf("ensure of another path = %v, want a refusal naming %s", err, entry)
	}
	if _, serr := os.Lstat(filepath.Join(fx.Root, third.Path)); !errors.Is(serr, fs.ErrNotExist) {
		t.Fatalf("a refused ensure created something: %v", serr)
	}
	if _, serr := os.Stat(res.AdminDir); serr != nil {
		t.Fatalf("a refused ensure cleared the stale admin record: %v", serr)
	}
	companion := fx.otherFeatureReq("feature/other")
	companion.Companions = []worktreeCompanionSpec{{
		MainRepo: fx.MainRepo, Path: filepath.Join(filepath.Dir(companion.Path), "lib"+wtTestRepoDiscriminator),
		DefaultBranch: fx.Default, Remote: "origin",
	}}
	got, err := ensureWorktree(ctx, companion)
	if err != nil {
		t.Fatalf("ensure of the existing worktree: %v", err)
	}
	if len(got.Companions) != 1 || got.Companions[0].Created || !strings.Contains(got.Companions[0].Error, entry) {
		t.Fatalf("companions = %+v, want a refusal naming %s", got.Companions, entry)
	}
	if after := wtMustGit(t, fx.MainRepo, "worktree", "list", "--porcelain"); after != before {
		t.Fatalf("git's worktree list changed while a pointer was pending:\n%s\nwant:\n%s", after, before)
	}

	restore()
	stats := reapWorktreeTrash(fx.Root)
	if stats.PointersLeft != 0 || stats.Reaped != 1 || stats.RecordsRemoved < 1 {
		t.Fatalf("reap = %+v, want the pointer unlinked, the entry reaped and the kept record removed", stats)
	}
	// The answer was `removed`, so the server never asks about this path
	// again: the reaper removed the record the pointer kept, and the feature's
	// branch is no longer held by a worktree that is gone.
	if _, serr := os.Stat(res.AdminDir); !errors.Is(serr, fs.ErrNotExist) {
		t.Fatalf("the record kept for the pointer survived the reap: %v", serr)
	}
	if out, berr := wtGit(ctx, fx.MainRepo, "branch", "-D", "feature/pointer-stuck"); berr != nil {
		t.Fatalf("the branch is still held by the removed worktree: %v (%s)", berr, out)
	}
	again, err := ensureWorktree(ctx, fx.ensureReq("feature/pointer-stuck-again"))
	if err != nil || !again.Created {
		t.Fatalf("ensure after the reap = %+v, %v; want it created", again, err)
	}
	assertStillRegistered(t, fx, again.Path)
	assertStillRegistered(t, fx, other.Path)
}

// The record a removal kept because its pointer could not be unlinked still
// holds the feature's branch. Ensuring that branch at another platform path
// is refused by the pointer check before anything is cleared, so the new
// vanished-holder clear never frees an admin name a trash pointer names.
func TestEnsureTheSameBranchElsewhereKeepsTheRecordWhileItsPointerIsPending(t *testing.T) {
	fx, _ := busyFixture(t, "feature/pointer-held-branch")
	ctx := context.Background()
	restore := failTrashPointerUnlink(t)
	defer restore()
	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil || !res.TrashPointerLeft || res.AdminDirRemoved {
		t.Fatalf("removeWorktree = %+v, %v; want removed with the pointer and the record left", res, err)
	}
	entry := onlyTrashEntry(t, fx.Root)

	other := fx.otherFeatureReq("feature/pointer-held-branch")
	if _, err := ensureWorktree(ctx, other); err == nil || !strings.Contains(err.Error(), entry) {
		t.Fatalf("ensure of the same branch elsewhere = %v, want a refusal naming %s", err, entry)
	}
	if _, serr := os.Stat(res.AdminDir); serr != nil {
		t.Fatalf("the record kept for the pointer was cleared: %v", serr)
	}
	if _, serr := os.Lstat(filepath.Join(fx.Root, other.Path)); !errors.Is(serr, fs.ErrNotExist) {
		t.Fatalf("a refused ensure created something: %v", serr)
	}
}

// The freed admin name: once the record is gone, git gives its name to the
// next worktree of the same repository folder name. The entry's pointer is
// gone first, so nothing in the trash names it: git finds no repository in
// the entry, both new worktrees (the same path again, and the same repository
// in another feature) work, and the reap touches neither's record.
func TestRemoveWorktreeFreedAdminNameReachesNoTrashEntry(t *testing.T) {
	fx, created := busyFixture(t, "feature/freed-name")
	ctx := context.Background()
	oldAdmin, err := wtAdminDir(ctx, fx.MainRepo, created.Path)
	if err != nil {
		t.Fatal(err)
	}
	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil || !res.Removed {
		t.Fatalf("removeWorktree = %+v, %v", res, err)
	}
	entry := onlyTrashEntry(t, fx.Root)

	again, err := ensureWorktree(ctx, fx.ensureReq("feature/freed-name-again"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := ensureWorktree(ctx, fx.otherFeatureReq("feature/freed-name-other"))
	if err != nil {
		t.Fatal(err)
	}
	againAdmin, err := wtAdminDir(ctx, fx.MainRepo, again.Path)
	if err != nil {
		t.Fatal(err)
	}
	otherAdmin, err := wtAdminDir(ctx, fx.MainRepo, other.Path)
	if err != nil {
		t.Fatal(err)
	}
	if pathIdentityKey(againAdmin) != pathIdentityKey(oldAdmin) && pathIdentityKey(otherAdmin) != pathIdentityKey(oldAdmin) {
		t.Logf("git did not reuse the freed admin name %s (now %s and %s)", oldAdmin, againAdmin, otherAdmin)
	}
	if out, err := wtGit(ctx, entry, "rev-parse", "--git-dir"); err == nil {
		t.Fatalf("git still finds a repository in the trash entry (%s), so a late command there would act on it", out)
	}

	stats := reapWorktreeTrash(fx.Root)
	if stats.Reaped != 1 {
		t.Fatalf("reap = %+v, want the entry reaped", stats)
	}
	for _, wt := range []string{again.Path, other.Path} {
		assertStillRegistered(t, fx, wt)
	}
	for _, admin := range []string{againAdmin, otherAdmin} {
		if _, err := os.Stat(filepath.Join(admin, "HEAD")); err != nil {
			t.Fatalf("the reap reached the admin record %s: %v", admin, err)
		}
	}
}

// While a removal has the path in the trash and is checking it, an ensure of
// the same path, or of a companion in the same feature folder, is refused
// with nothing created and the record untouched: clearing that "stale" record
// would hand its name to a new worktree whose record the removal would then
// check, and remove. Once the removal has answered, the ensure works.
func TestEnsureIsRefusedWhileARemovalHoldsTheFeatureFolder(t *testing.T) {
	fx, created := busyFixture(t, "feature/ensure-during-removal")
	ctx := context.Background()
	adminDir, err := wtAdminDir(ctx, fx.MainRepo, created.Path)
	if err != nil {
		t.Fatal(err)
	}
	var ensureErr error
	var companion worktreeCompanionResult
	recordIntact := false
	onTrashRename(t, func(string) {
		_, ensureErr = ensureWorktree(ctx, fx.ensureReq("feature/ensure-during-removal-again"))
		companion = ensureCompanion(ctx, fx.Root, worktreeCompanionSpec{
			MainRepo: fx.MainRepo, Path: filepath.Join(filepath.Dir(fx.wtPath("demo")), "lib"+wtTestRepoDiscriminator),
			DefaultBranch: fx.Default, Remote: "origin",
		}, nil, false, false)
		_, serr := os.Stat(filepath.Join(adminDir, "HEAD"))
		recordIntact = serr == nil
	})
	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	var fenced *featureFolderFencedError
	if !errors.As(ensureErr, &fenced) {
		t.Fatalf("ensure during the removal = %v, want the fence's refusal", ensureErr)
	}
	if companion.Created || !strings.Contains(companion.Error, "removal is working in its feature folder") {
		t.Fatalf("companion during the removal = %+v, want the fence's refusal", companion)
	}
	if !recordIntact {
		t.Fatal("an ensure during the removal touched the record the removal was checking")
	}
	assertRemoved(t, res, created.Path)
	if !res.AdminDirRemoved {
		t.Fatalf("res = %+v, want the removal's own record removed", res)
	}
	again, err := ensureWorktree(ctx, fx.ensureReq("feature/ensure-during-removal-again"))
	if err != nil || !again.Created {
		t.Fatalf("ensure after the removal = %+v, %v; want it created", again, err)
	}
	assertStillRegistered(t, fx, again.Path)
}

// The record is read again at the moment of its removal. Something outside
// the desktop app frees the record while the removal checks the trash entry
// and adds a worktree at the same path, which git gives the same admin name:
// the removal leaves that record, and the new worktree, as they are.
func TestRemoveWorktreeKeepsARecordGitGaveToAWorktreeAtThePathAgain(t *testing.T) {
	branch := "feature/record-given-back"
	fx, created := busyFixture(t, branch)
	ctx := context.Background()
	adminDir, err := wtAdminDir(ctx, fx.MainRepo, created.Path)
	if err != nil {
		t.Fatal(err)
	}
	onTrashRename(t, func(string) {
		if _, err := linkSafeRemoveAll(adminDir); err != nil {
			t.Fatal(err)
		}
		wtMustGit(t, fx.MainRepo, "worktree", "add", created.Path, branch)
		again, err := wtAdminDir(inRepository(t, ctx, fx.MainRepo), fx.MainRepo, created.Path)
		if err != nil || pathIdentityKey(again) != pathIdentityKey(adminDir) {
			t.Fatalf("premise: git gave the new worktree %s (%v), want the freed name %s", again, err, adminDir)
		}
	})
	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || res.AdminDirRemoved || !strings.Contains(res.Detail, "again") {
		t.Fatalf("res = %+v, want removed with the new worktree's record kept", res)
	}
	assertStillRegistered(t, fx, created.Path)
	if out, err := wtGit(ctx, filepath.Join(trashDirOf(fx.Root), res.TrashEntry), "rev-parse", "--git-dir"); err == nil {
		t.Fatalf("git still finds a repository in the trash entry (%s)", out)
	}
}

// A worktree with a checked-out submodule: the submodule's `.git` pointer,
// which still reaches the admin record's `modules/` from the trash, is
// unlinked before the record goes, as the worktree's own is. One that cannot
// be unlinked keeps the record and the worktree's own pointer (so no worktree
// is created meanwhile), answered trashPointerLeft; the reap then finishes.
func TestRemoveWorktreeUnlinksTheSubmodulesPointersBeforeTheRecord(t *testing.T) {
	t.Run("unlinked", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, "feature/submodule-pointer")
		var entry string
		onTrashRename(t, func(e string) { entry = e })
		pointersGoneFirst := false
		prevHook := worktreeRemoveBeforeRecordRemoval
		worktreeRemoveBeforeRecordRemoval = func(string) {
			_, top := os.Lstat(filepath.Join(entry, ".git"))
			_, sub := os.Lstat(filepath.Join(entry, "sub", ".git"))
			pointersGoneFirst = errors.Is(top, fs.ErrNotExist) && errors.Is(sub, fs.ErrNotExist)
		}
		t.Cleanup(func() { worktreeRemoveBeforeRecordRemoval = prevHook })
		res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
		if err != nil {
			t.Fatalf("removeWorktree: %v", err)
		}
		assertRemoved(t, res, sw.path)
		if !res.AdminDirRemoved || !pointersGoneFirst {
			t.Fatalf("res = %+v, pointers gone before the record: %v", res, pointersGoneFirst)
		}
		if _, err := os.Stat(filepath.Join(entry, "sub", "sub.txt")); err != nil {
			t.Fatalf("the submodule's files went before the reap: %v", err)
		}
	})
	t.Run("the submodule's pointer cannot be unlinked", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, "feature/submodule-pointer-stuck")
		adminDir, err := wtAdminDir(context.Background(), sw.fx.MainRepo, sw.path)
		if err != nil {
			t.Fatal(err)
		}
		prev := trashPointerUnlink
		trashPointerUnlink = func(path string, unlink func() error) error {
			if filepath.Base(filepath.Dir(path)) == "sub" {
				return errors.New("unlink refused by the test")
			}
			return prev(path, unlink)
		}
		t.Cleanup(func() { trashPointerUnlink = prev })
		res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
		if err != nil {
			t.Fatalf("removeWorktree: %v", err)
		}
		if !res.Removed || !res.TrashPointerLeft || res.AdminDirRemoved || !strings.Contains(res.Detail, "submodule sub") {
			t.Fatalf("res = %+v, want removed with the pointer and the record left", res)
		}
		entry := onlyTrashEntry(t, sw.fx.Root)
		if _, serr := os.Stat(adminDir); serr != nil {
			t.Fatalf("the admin record was removed: %v", serr)
		}
		if _, serr := os.Lstat(filepath.Join(entry, ".git")); serr != nil {
			t.Fatalf("the worktree's own pointer went though a submodule's could not: %v", serr)
		}
		trashPointerUnlink = prev
		if stats := reapWorktreeTrash(sw.fx.Root); stats.Reaped != 1 || stats.PointersLeft != 0 {
			t.Fatalf("reap = %+v, want the entry reaped", stats)
		}
	})
}

// ─── the folder-already-gone branch ─────────────────────────────────────────

// A crash between the rename and the record: the next removal finds the
// folder gone and removes the record, unlinking the trash entry's pointer
// first.
func TestRemoveWorktreeFinishesAfterACrashBetweenTheRenameAndTheRecord(t *testing.T) {
	fx, created := busyFixture(t, "feature/crashed")
	adminDir, err := wtAdminDir(context.Background(), fx.MainRepo, created.Path)
	if err != nil {
		t.Fatal(err)
	}
	entry := handRenameIntoTrash(t, fx, fx.wtPath("demo"))
	pointerGoneFirst := false
	prevHook := worktreeRemoveBeforeRecordRemoval
	worktreeRemoveBeforeRecordRemoval = func(string) {
		_, err := os.Lstat(filepath.Join(entry, ".git"))
		pointerGoneFirst = errors.Is(err, fs.ErrNotExist)
	}
	t.Cleanup(func() { worktreeRemoveBeforeRecordRemoval = prevHook })

	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || !res.AdminDirRemoved || res.TrashPointerLeft {
		t.Fatalf("res = %+v, want removed with its record", res)
	}
	if !pointerGoneFirst {
		t.Fatal("the admin record was removed while the trash entry's pointer still named it")
	}
	if _, serr := os.Stat(adminDir); !errors.Is(serr, fs.ErrNotExist) {
		t.Fatalf("the admin record survived: %v", serr)
	}
	if n := fencedFeatureFolderCount(); n != 0 {
		t.Fatalf("the removal returned holding %d fence(s)", n)
	}
	if stats := reapWorktreeTrash(fx.Root); stats.Reaped != 1 {
		t.Fatalf("reap = %+v, want the crashed removal's entry reaped", stats)
	}
}

// The folder is gone and a pointer in the trash that names its record cannot
// be unlinked: nothing has changed, so the record is kept and the answer is a
// command error naming the entry, which the server asks about again. (A
// `removed` here would be the last time it asked, and the record would hold the
// feature's branch for months.) The reaper then unlinks the pointer and
// removes the record, and the next ask finds nothing left to remove.
func TestRemoveWorktreeGoneFolderKeepsTheRecordWhileAPointerIsPending(t *testing.T) {
	fx, created := busyFixture(t, "feature/gone-pending")
	adminDir, err := wtAdminDir(context.Background(), fx.MainRepo, created.Path)
	if err != nil {
		t.Fatal(err)
	}
	entry := handRenameIntoTrash(t, fx, fx.wtPath("demo"))
	restore := failTrashPointerUnlink(t)
	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err == nil || !strings.Contains(err.Error(), entry) || res.Removed || res.AdminDirRemoved {
		t.Fatalf("removeWorktree = %+v, %v; want a command error naming %s and nothing removed", res, err, entry)
	}
	if _, serr := os.Stat(adminDir); serr != nil {
		t.Fatalf("the record was removed while a pointer was pending: %v", serr)
	}

	restore()
	if stats := reapWorktreeTrash(fx.Root); stats.Reaped != 1 || stats.PointersLeft != 0 {
		t.Fatalf("reap = %+v, want the entry reaped", stats)
	}
	if _, serr := os.Stat(adminDir); !errors.Is(serr, fs.ErrNotExist) {
		t.Fatalf("the reaper left the record its pointer kept: %v", serr)
	}
	again, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil || !again.Removed || again.TrashPointerLeft {
		t.Fatalf("the next ask = %+v, %v; want removed", again, err)
	}
}

// The folder is gone because another removal of it is still running (it has
// moved it into the trash and is checking it): a second removal waits on the
// fence, busy, rather than remove the record the first one still reads.
func TestRemoveWorktreeGoneFolderWaitsForARemovalStillRunning(t *testing.T) {
	fx, created := busyFixture(t, "feature/gone-running")
	adminDir, err := wtAdminDir(context.Background(), fx.MainRepo, created.Path)
	if err != nil {
		t.Fatal(err)
	}
	release, hit, ok := fenceFeatureFolder(filepath.Dir(created.Path))
	if !ok {
		t.Fatalf("premise: the fence was refused (%s)", hit)
	}
	t.Cleanup(release)
	handRenameIntoTrash(t, fx, fx.wtPath("demo"))
	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Busy || res.BusyReason != worktreeBusyCommand || res.Removed {
		t.Fatalf("res = %+v, want busy %q", res, worktreeBusyCommand)
	}
	if _, serr := os.Stat(adminDir); serr != nil {
		t.Fatalf("the record was removed under a running removal: %v", serr)
	}
}

// The record of a gone folder is read again under the fence, after the pointer
// sweep. Here a removal still running finishes in that window (it unlinks its
// entry's pointer and removes the record), and another feature's worktree of
// the same repository folder name is given the freed admin name: the second
// removal finds no record naming its path and removes nothing, so the other
// worktree keeps its record.
func TestRemoveWorktreeGoneFolderReadsTheRecordAgainUnderTheFence(t *testing.T) {
	fx, created := busyFixture(t, "feature/gone-read-again")
	ctx := context.Background()
	adminDir, err := wtAdminDir(ctx, fx.MainRepo, created.Path)
	if err != nil {
		t.Fatal(err)
	}
	handRenameIntoTrash(t, fx, fx.wtPath("demo"))
	var other worktreeEnsureResult
	prev := trashPointerUnlink
	trashPointerUnlink = func(path string, unlink func() error) error {
		if err := prev(path, unlink); err != nil {
			return err
		}
		if other.Path != "" {
			return nil
		}
		if _, err := linkSafeRemoveAll(adminDir); err != nil {
			t.Fatal(err)
		}
		var eerr error
		other, eerr = ensureWorktree(ctx, fx.otherFeatureReq("feature/gone-read-again-other"))
		if eerr != nil {
			t.Fatalf("ensure of the other feature: %v", eerr)
		}
		return nil
	}
	t.Cleanup(func() { trashPointerUnlink = prev })

	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if other.Path == "" {
		t.Fatal("premise: the window was never reached")
	}
	otherAdmin, err := wtAdminDir(ctx, fx.MainRepo, other.Path)
	if err != nil {
		t.Fatal(err)
	}
	if pathIdentityKey(otherAdmin) != pathIdentityKey(adminDir) {
		t.Fatalf("premise: git gave the other worktree %s, want the freed name %s", otherAdmin, adminDir)
	}
	if !res.Removed || res.AdminDirRemoved {
		t.Fatalf("res = %+v, want removed with no record removed", res)
	}
	assertStillRegistered(t, fx, other.Path)
}

// ─── the reaper ─────────────────────────────────────────────────────────────

// The reaper deletes only its own: a real directory with its name, whose
// `.git` is not a directory. A foreign entry, a `.held` folder, an entry kept
// by a marker, a pattern-named link and a repository of its own all survive,
// and so does everything a link points at. A `.held` folder loses its git
// pointer, never its files.
func TestReapLeavesWhatIsNotItsOwn(t *testing.T) {
	root := tempRootDir(t)
	trash := trashDirOf(root)
	name := func(stamp string) string { return "aabbccddeeff-7b3c91-" + stamp }

	wtWrite(t, filepath.Join(trash, "keep-me", "notes.txt"), "a person's folder\n")
	wtWrite(t, filepath.Join(trash, "notes.txt"), "a person's file\n")
	heldDir := filepath.Join(trash, name("held00001")+trashHeldSuffix)
	wtWrite(t, filepath.Join(heldDir, "late.txt"), "kept for its owner\n")
	wtWrite(t, filepath.Join(heldDir, ".git"), "gitdir: /nowhere/.git/worktrees/demo\n")
	repoOfItsOwn := filepath.Join(trash, name("repo00001"))
	wtWrite(t, filepath.Join(repoOfItsOwn, ".git", "HEAD"), "ref: refs/heads/main\n")
	wtWrite(t, filepath.Join(repoOfItsOwn, "work.txt"), "a repository's own work\n")
	keptByMarker := filepath.Join(trash, name("kept00001"))
	wtWrite(t, filepath.Join(keptByMarker, "late.txt"), "kept by its marker\n")
	wtWrite(t, keptByMarker+trashHeldSuffix, "kept\n")
	target := filepath.Join(root, "linked-target")
	wtWrite(t, filepath.Join(target, "precious.txt"), "do not delete\n")
	wtWrite(t, filepath.Join(target, ".git"), "gitdir: /somebody/elses\n")
	linked := filepath.Join(trash, name("link00001"))
	makeAbsDirLink(t, linked, target)
	cleanTrashLinkSafely(t, root)
	mine := filepath.Join(trash, name("mine00001"))
	wtWrite(t, filepath.Join(mine, "src", "a.txt"), "rebuildable\n")
	wtWrite(t, filepath.Join(mine, ".git"), "gitdir: /nowhere/.git/worktrees/mine\n")

	stats := reapWorktreeTrash(root)
	if stats.Reaped != 1 || stats.Failed != 0 {
		t.Fatalf("reap = %+v, want exactly its own entry reaped", stats)
	}
	if stats.Foreign != 7 {
		t.Fatalf("reap = %+v, want the seven entries that are not its own counted foreign", stats)
	}
	if _, err := os.Lstat(mine); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("its own entry survived: %v", err)
	}
	for _, kept := range []string{
		filepath.Join(trash, "keep-me", "notes.txt"), filepath.Join(trash, "notes.txt"),
		filepath.Join(heldDir, "late.txt"), filepath.Join(repoOfItsOwn, ".git", "HEAD"),
		filepath.Join(repoOfItsOwn, "work.txt"), filepath.Join(keptByMarker, "late.txt"),
		keptByMarker + trashHeldSuffix, filepath.Join(target, "precious.txt"), filepath.Join(target, ".git"),
	} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("the reap touched %s: %v", kept, err)
		}
	}
	if info, err := os.Lstat(linked); err != nil || !isWorktreeLink(info, linked) {
		t.Errorf("the pattern-named link was not left as it was: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(heldDir, ".git")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the held folder kept its git pointer: %v", err)
	}
}

// A trash, or an aixwt, that is a link is never looked into: no pointer is
// unlinked and nothing is deleted through it.
func TestReapNeverLooksThroughALink(t *testing.T) {
	clearTrashOrphans(t)
	entryName := "aabbccddeeff-7b3c91-link00002"
	plant := func(t *testing.T, dir string) (entry string) {
		t.Helper()
		entry = filepath.Join(dir, entryName)
		wtWrite(t, filepath.Join(entry, "work.txt"), "somebody else's\n")
		wtWrite(t, filepath.Join(entry, ".git"), "gitdir: /somebody/elses/.git/worktrees/x\n")
		return entry
	}
	assertUntouched := func(t *testing.T, entry string) {
		t.Helper()
		for _, f := range []string{"work.txt", ".git"} {
			if _, err := os.Lstat(filepath.Join(entry, f)); err != nil {
				t.Fatalf("%s was touched through a link: %v", filepath.Join(entry, f), err)
			}
		}
	}
	t.Run("the trash is a link", func(t *testing.T) {
		root := tempRootDir(t)
		elsewhere := filepath.Join(root, "elsewhere")
		entry := plant(t, elsewhere)
		if err := os.MkdirAll(filepath.Join(root, worktreeRootSegment), 0o755); err != nil {
			t.Fatal(err)
		}
		makeAbsDirLink(t, trashDirOf(root), elsewhere)
		if pending := unlinkTrashPointers([]string{root}); len(pending) != 0 {
			t.Fatalf("pending = %v through a link", pending)
		}
		if stats := reapWorktreeTrash(root); stats != (trashReapStats{}) {
			t.Fatalf("reap = %+v through a link, want nothing done", stats)
		}
		assertUntouched(t, entry)
	})
	t.Run("aixwt is a link", func(t *testing.T) {
		root := tempRootDir(t)
		elsewhere := filepath.Join(root, "elsewhere")
		entry := plant(t, filepath.Join(elsewhere, worktreeTrashSegment))
		makeAbsDirLink(t, filepath.Join(root, worktreeRootSegment), elsewhere)
		if pending := unlinkTrashPointers([]string{root}); len(pending) != 0 {
			t.Fatalf("pending = %v through a link", pending)
		}
		if stats := reapWorktreeTrash(root); stats != (trashReapStats{}) {
			t.Fatalf("reap = %+v through a link, want nothing done", stats)
		}
		assertUntouched(t, entry)
	})
}

// A process scan that cannot run skips every entry of the pass: nothing is
// deleted that a person may be inside.
func TestReapSkipsEverythingWhenTheProcessScanFails(t *testing.T) {
	stubProcessScan(t, func(context.Context, []string) ([]string, error) {
		return nil, errors.New("listing processes: permission denied")
	})
	root := tempRootDir(t)
	entry := filepath.Join(trashDirOf(root), "aabbccddeeff-7b3c91-scan00001")
	wtWrite(t, filepath.Join(entry, "a.txt"), "x\n")
	stats := reapWorktreeTrash(root)
	if stats.Reaped != 0 || stats.Skipped != 1 {
		t.Fatalf("reap = %+v, want the entry skipped", stats)
	}
	if _, err := os.Stat(filepath.Join(entry, "a.txt")); err != nil {
		t.Fatalf("an entry was deleted on a failed scan: %v", err)
	}
}

// The reap's one process scan is given every candidate in every form it has
// (trashScanDirs), and a hit on an entry skips exactly that entry: the others
// are deleted in the same pass.
func TestReapScansEveryEntryAndSkipsOnlyTheOneInUse(t *testing.T) {
	root := tempRootDir(t)
	busy := filepath.Join(trashDirOf(root), "aabbccddeeff-7b3c91-scan00002")
	idle := filepath.Join(trashDirOf(root), "aabbccddeeff-7b3c91-scan00003")
	for _, e := range []string{busy, idle} {
		wtWrite(t, filepath.Join(e, "a.txt"), "x\n")
	}
	scans := 0
	var scanned []string
	stubProcessScan(t, func(_ context.Context, dirs []string) ([]string, error) {
		scans++
		scanned = append(scanned, dirs...)
		var hits []string
		for _, d := range dirs {
			if filepath.Base(d) == filepath.Base(busy) {
				hits = append(hits, d)
			}
		}
		return hits, nil
	})

	stats := reapWorktreeTrash(root)
	if stats.Reaped != 1 || stats.Skipped != 1 || stats.Failed != 0 {
		t.Fatalf("reap = %+v, want the idle entry reaped and the busy one skipped", stats)
	}
	if scans != 1 {
		t.Fatalf("the pass scanned processes %d times, want once", scans)
	}
	for _, e := range []string{busy, idle} {
		forms, ok := workDirFormsOf(e)
		if !ok {
			t.Fatalf("no forms for %s", e)
		}
		for _, f := range forms.list() {
			found := false
			for _, s := range scanned {
				if pathIdentityKey(s) == pathIdentityKey(f) {
					found = true
				}
			}
			if !found {
				t.Fatalf("the scan was given %v, want %s among them", scanned, f)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(busy, "a.txt")); err != nil {
		t.Fatalf("the entry in use was deleted: %v", err)
	}
	if _, err := os.Lstat(idle); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the idle entry survived: %v", err)
	}
}

// An entry a removal is still working on is the removal's: the reaper and the
// pointer sweep both leave it, and it is not a pending pointer.
func TestReapLeavesAnEntryARemovalIsWorkingOn(t *testing.T) {
	root := tempRootDir(t)
	entry := filepath.Join(trashDirOf(root), "aabbccddeeff-7b3c91-busy00001")
	wtWrite(t, filepath.Join(entry, ".git"), "gitdir: /x/.git/worktrees/y\n")
	markTrashEntryActive(entry)
	t.Cleanup(func() { releaseTrashEntryActive(entry) })
	if pending := unlinkTrashPointers([]string{root}); len(pending) != 0 {
		t.Fatalf("pending = %v, want an active entry left to its removal", pending)
	}
	stats := reapWorktreeTrash(root)
	if stats.Reaped != 0 || stats.Skipped != 1 {
		t.Fatalf("reap = %+v, want the active entry skipped", stats)
	}
	if _, err := os.Lstat(filepath.Join(entry, ".git")); err != nil {
		t.Fatalf("the active entry's pointer was unlinked: %v", err)
	}
}

// A `.git` that is a link is a pointer too (git follows one): the sweep
// unlinks the link itself, never what it points at, and the entry is then the
// reaper's to delete. Only a real `.git` directory is no pointer.
func TestPointerSweepUnlinksALinkAtGit(t *testing.T) {
	root := tempRootDir(t)
	entry := filepath.Join(trashDirOf(root), "aabbccddeeff-7b3c91-gitlink01")
	wtWrite(t, filepath.Join(entry, "a.txt"), "x\n")
	target := filepath.Join(root, "link-target")
	wtWrite(t, filepath.Join(target, "precious.txt"), "do not delete\n")
	makeAbsDirLink(t, filepath.Join(entry, ".git"), target)
	cleanTrashLinkSafely(t, root)

	if pending := unlinkTrashPointers([]string{root}); len(pending) != 0 {
		t.Fatalf("pending = %v, want the link unlinked", pending)
	}
	if _, err := os.Lstat(filepath.Join(entry, ".git")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the link at .git survived the sweep: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "precious.txt")); err != nil {
		t.Fatalf("the sweep reached through the link: %v", err)
	}
	if stats := reapWorktreeTrash(root); stats.Reaped != 1 || stats.Foreign != 0 {
		t.Fatalf("reap = %+v, want the entry reaped once its pointer was gone", stats)
	}
	if _, err := os.Stat(filepath.Join(target, "precious.txt")); err != nil {
		t.Fatalf("the reap reached through the link: %v", err)
	}
}

// The sweep does not hold the trash mutex, so the reaper can remove an empty
// trash between the sweep's checks and its listing: a trash that is gone holds
// no pointer, and refuses no creation. Any other listing failure still does.
func TestPointerSweepReadsAVanishedTrashAsHoldingNoPointer(t *testing.T) {
	isolateTrashRoots(t)
	root := tempRootDir(t)
	if err := os.MkdirAll(trashDirOf(root), 0o700); err != nil {
		t.Fatal(err)
	}
	listErr := error(&fs.PathError{Op: "open", Path: trashDirOf(root), Err: fs.ErrNotExist})
	prev := trashListDir
	trashListDir = func(string) ([]os.DirEntry, error) { return nil, listErr }
	t.Cleanup(func() { trashListDir = prev })

	if pending := unlinkTrashPointers([]string{root}); len(pending) != 0 {
		t.Fatalf("pending = %v for a trash that is gone", pending)
	}
	if err := trashPointersPendingError(context.Background(), root); err != nil {
		t.Fatalf("a trash that is gone refused a creation: %v", err)
	}
	listErr = &fs.PathError{Op: "open", Path: trashDirOf(root), Err: fs.ErrPermission}
	if pending := unlinkTrashPointers([]string{root}); len(pending) != 1 || pending[0] != trashDirOf(root) {
		t.Fatalf("pending = %v, want a trash that cannot be read reported", pending)
	}
}

// An entry a removal left while it was still checking it (the app stopped):
// its pointer still names the admin record, and nothing proved its files
// unchanged since the removal's proofs. The sweep runs that check before it
// unlinks the pointer: clean, the entry is reaped (the other tests of a
// crashed removal); a write is kept as `<entry>.held`, files and all, and
// loses only its pointer.
func TestReapKeepsALateWriteInAnEntryAStoppedRemovalLeft(t *testing.T) {
	fx, _ := busyFixture(t, "feature/stopped-mid-check")
	entry := handRenameIntoTrash(t, fx, fx.wtPath("demo"))
	wtWrite(t, filepath.Join(entry, "late.txt"), "written after the proofs\n")

	stats := reapWorktreeTrash(fx.Root)
	if stats.Reaped != 0 || stats.PointersLeft != 0 {
		t.Fatalf("reap = %+v, want nothing deleted", stats)
	}
	held := entry + trashHeldSuffix
	if _, err := os.Stat(filepath.Join(held, "late.txt")); err != nil {
		t.Fatalf("the late write was not kept as %s: %v", held, err)
	}
	if _, err := os.Lstat(filepath.Join(held, ".git")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the held entry kept its pointer: %v", err)
	}
	if again := reapWorktreeTrash(fx.Root); again.Reaped != 0 || again.Foreign != 1 {
		t.Fatalf("second reap = %+v, want the held entry left alone", again)
	}
}

// An entry kept in place whose marker could not be written is kept only by
// this process: each reap writes the marker again, so the entry stays kept
// after a restart.
func TestReapWritesAgainTheMarkerOfAnEntryKeptInPlace(t *testing.T) {
	root := tempRootDir(t)
	entry := filepath.Join(trashDirOf(root), "aabbccddeeff-7b3c91-marker001")
	wtWrite(t, filepath.Join(entry, "late.txt"), "kept\n")
	trashKept.add(entry)
	t.Cleanup(func() { trashKept.remove(entry) })

	if stats := reapWorktreeTrash(root); stats.Reaped != 0 {
		t.Fatalf("reap = %+v, want the kept entry left", stats)
	}
	if _, err := os.Lstat(entry + trashHeldSuffix); err != nil {
		t.Fatalf("the reap did not write the marker again: %v", err)
	}
	if _, err := os.Stat(filepath.Join(entry, "late.txt")); err != nil {
		t.Fatalf("the kept entry lost its files: %v", err)
	}
}

// The pace: after every unlink, a sleep of 5 ms per 512 unlinks while a
// session or command runs, and none while nothing does.
func TestTrashReapPaceSleepsOnlyWhileWorkRuns(t *testing.T) {
	live := 1
	var slept []time.Duration
	prevLive, prevSleep := trashReapLiveWork, trashReapSleep
	trashReapLiveWork = func() int { return live }
	trashReapSleep = func(d time.Duration) { slept = append(slept, d) }
	t.Cleanup(func() { trashReapLiveWork, trashReapSleep = prevLive, prevSleep })

	pace := newTrashReapPace()
	for i := 0; i < 2*trashReapPaceEvery+trashReapPaceEvery/2; i++ {
		pace()
	}
	if len(slept) != 2 || slept[0] != trashReapPaceSleep || slept[1] != trashReapPaceSleep {
		t.Fatalf("slept %v while work runs, want two sleeps of %s", slept, trashReapPaceSleep)
	}
	live, slept = 0, nil
	pace = newTrashReapPace()
	for i := 0; i < 4*trashReapPaceEvery; i++ {
		pace()
	}
	if len(slept) != 0 {
		t.Fatalf("slept %v while nothing runs", slept)
	}
}

// ─── the roots and the boot reap ────────────────────────────────────────────

// At most 16 roots, the least recently kicked dropped first; a kick moves a
// root to the end.
func TestTrashRootsKeepTheSixteenMostRecentlyKicked(t *testing.T) {
	isolateTrashRoots(t)
	base := tempRootDir(t)
	root := func(i int) string { return filepath.Join(base, "root", string(rune('a'+i))) }
	for i := 0; i <= maxTrashRoots; i++ {
		rememberTrashRoot(root(i))
	}
	trashRootsMu.Lock()
	roots := loadTrashRootsLocked()
	trashRootsMu.Unlock()
	if len(roots) != maxTrashRoots || roots[0] != root(1) || roots[maxTrashRoots-1] != root(maxTrashRoots) {
		t.Fatalf("roots = %v, want the %d most recent, oldest dropped", roots, maxTrashRoots)
	}
	rememberTrashRoot(root(1))
	trashRootsMu.Lock()
	roots = loadTrashRootsLocked()
	trashRootsMu.Unlock()
	if roots[len(roots)-1] != root(1) || roots[0] != root(2) {
		t.Fatalf("roots = %v, want root(1) moved to the end", roots)
	}
	raw, err := os.ReadFile(trashRootsPath())
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	if err := json.Unmarshal(raw, &listed); err != nil || len(listed) != maxTrashRoots || listed[maxTrashRoots-1] != root(1) {
		t.Fatalf("worktree-trash-roots.json = %s (%v), want a JSON list of %d roots ending in root(1)", raw, err, maxTrashRoots)
	}
	// Relative paths are never remembered.
	rememberTrashRoot("relative/root")
	trashRootsMu.Lock()
	roots = loadTrashRootsLocked()
	trashRootsMu.Unlock()
	for _, r := range roots {
		if !filepath.IsAbs(r) {
			t.Fatalf("roots = %v, a relative root was remembered", roots)
		}
	}
}

// The boot reap: two roots in the list, one deleted. The existing one is
// reaped, the missing one dropped from the list.
func TestTrashBootReapReapsTheRootsThatRemainAndDropsTheRest(t *testing.T) {
	isolateTrashRoots(t)
	clearTrashReaperPending(t)
	kept := tempRootDir(t)
	gone := tempRootDir(t)
	keptEntry := filepath.Join(trashDirOf(kept), "aabbccddeeff-7b3c91-boot00001")
	wtWrite(t, filepath.Join(keptEntry, "a.txt"), "left by a removal before the restart\n")
	wtWrite(t, filepath.Join(keptEntry, ".git"), "gitdir: /x/.git/worktrees/y\n")
	wtWrite(t, filepath.Join(trashDirOf(gone), "aabbccddeeff-7b3c91-boot00002", "a.txt"), "x\n")
	rememberTrashRoot(gone)
	rememberTrashRoot(kept)
	if _, err := linkSafeRemoveAll(gone); err != nil {
		t.Fatal(err)
	}

	runTrashBootReap()
	drainTrashReaper()

	if _, err := os.Lstat(keptEntry); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the existing root's entry survived the boot reap: %v", err)
	}
	trashRootsMu.Lock()
	roots := loadTrashRootsLocked()
	trashRootsMu.Unlock()
	if len(roots) != 1 || pathIdentityKey(roots[0]) != pathIdentityKey(kept) {
		t.Fatalf("roots = %v, want only %s", roots, kept)
	}
}

// crashStandIn is the panic a test's seam raises to stop a removal where the
// app would have been killed.
type crashStandIn struct{}

// The first removal ever on a root, and the app stops right after the rename
// (killed, or restarted for an update) before the removal finishes. The root
// was remembered before the rename, so the next start's boot reap finds the
// entry, checks it, unlinks its pointer, deletes it, and removes the record
// that pointer kept (reclaimTrashOrphanRecords); the next removal of the path
// then finds nothing left to remove.
func TestRemoveWorktreeRemembersItsRootBeforeTheRename(t *testing.T) {
	isolateTrashRoots(t)
	clearTrashReaperPending(t)
	fx, created := busyFixture(t, "feature/crash-after-rename")
	listedAtRename := false
	var entry string
	onTrashRename(t, func(e string) {
		entry = e
		for _, r := range trashRootsWith("") {
			if pathIdentityKey(r) == pathIdentityKey(fx.Root) {
				listedAtRename = true
			}
		}
		panic(crashStandIn{})
	})
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(crashStandIn); !ok {
					panic(r)
				}
			}
		}()
		_, _ = removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
		t.Fatal("premise: the removal ran past the crash")
	}()
	if !listedAtRename {
		t.Fatal("the root was not in worktree-trash-roots.json when the worktree was renamed into its trash")
	}
	if _, err := os.Lstat(filepath.Join(entry, ".git")); err != nil {
		t.Fatalf("premise: the crashed removal's entry should still have its pointer: %v", err)
	}
	// The next start: nothing of the old process is left in memory.
	releaseTrashEntryActive(entry)
	worktreeRemoveAfterTrashRename = func(string) {}

	runTrashBootReap()
	drainTrashReaper()
	if _, err := os.Lstat(entry); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the boot reap did not delete the crashed removal's entry: %v (%v)", err, trashEntryNames(t, fx.Root))
	}
	if adminDir, err := findAdminDirForPath(fx.MainRepo, created.Path); err != nil || adminDir != "" {
		t.Fatalf("the boot reap left the crashed removal's admin record (%q, %v)", adminDir, err)
	}
	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil || !res.Removed || res.AdminDirRemoved {
		t.Fatalf("the next removal = %+v, %v; want removed, with no record left to remove", res, err)
	}
	if _, err := wtAdminDir(context.Background(), fx.MainRepo, created.Path); err == nil {
		t.Fatal("the worktree is still registered")
	}
}

// The boot reap waits its delay, and returns without reaping when the agent
// stops first.
func TestStartTrashBootReapWaitsAndStopsWithTheAgent(t *testing.T) {
	isolateTrashRoots(t)
	clearTrashReaperPending(t)
	root := tempRootDir(t)
	wtWrite(t, filepath.Join(trashDirOf(root), "aabbccddeeff-7b3c91-boot00003", "a.txt"), "x\n")
	rememberTrashRoot(root)
	pendingRoots := func() int {
		trashReaper.mu.Lock()
		defer trashReaper.mu.Unlock()
		return len(trashReaper.pending)
	}

	prev := trashBootReapDelay
	t.Cleanup(func() { trashBootReapDelay = prev })
	trashBootReapDelay = time.Hour
	stop := make(chan struct{})
	done := startTrashBootReap(stop)
	close(stop)
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("the boot reap did not return when the agent stopped")
	}
	if n := pendingRoots(); n != 0 {
		t.Fatalf("a stopped boot reap sent the reaper to %d root(s)", n)
	}

	trashBootReapDelay = 0
	done = startTrashBootReap(make(chan struct{}))
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("the boot reap did not run")
	}
	if n := pendingRoots(); n != 1 {
		t.Fatalf("the boot reap sent the reaper to %d root(s), want 1", n)
	}
	clearTrashReaperPending(t)
}

// A kick starts the one reaper goroutine, which drains its roots and stops.
func TestKickTrashReaperReapsInTheBackground(t *testing.T) {
	isolateTrashRoots(t)
	clearTrashReaperPending(t)
	fx, created := busyFixture(t, "feature/background-reap")
	trashReaper.mu.Lock()
	trashReaper.autoStart = true
	trashReaper.mu.Unlock()
	t.Cleanup(func() {
		trashReaper.mu.Lock()
		trashReaper.autoStart = false
		trashReaper.mu.Unlock()
		trashReaper.wg.Wait()
	})

	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoved(t, res, created.Path)
	waited := make(chan struct{})
	go func() {
		trashReaper.wg.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(2 * time.Minute):
		t.Fatal("the reaper goroutine did not finish")
	}
	if _, err := os.Lstat(trashDirOf(fx.Root)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the background reap left the trash: %v (%v)", err, trashEntryNames(t, fx.Root))
	}
	trashRootsMu.Lock()
	roots := loadTrashRootsLocked()
	trashRootsMu.Unlock()
	if len(roots) != 1 || pathIdentityKey(roots[0]) != pathIdentityKey(fx.Root) {
		t.Fatalf("roots = %v, want the removal's root remembered for the next boot", roots)
	}
}

// A pass that leaves an entry it may delete later (here: the process scan
// fails, so every entry is skipped) sends the reaper back after
// trashReapRetryDelay, at most trashReapMaxRetries times; a kick starts the
// count afresh, and a pass that leaves nothing sends it back no more.
func TestReaperComesBackForWhatAPassLeft(t *testing.T) {
	isolateTrashRoots(t)
	clearTrashReaperPending(t)
	var retries []func()
	prevAfter := trashReapRetryAfter
	trashReapRetryAfter = func(after time.Duration, retry func()) {
		if after != trashReapRetryDelay {
			t.Errorf("a retry after %s, want %s", after, trashReapRetryDelay)
		}
		retries = append(retries, retry)
	}
	t.Cleanup(func() { trashReapRetryAfter = prevAfter })
	scanFails := true
	stubProcessScan(t, func(context.Context, []string) ([]string, error) {
		if scanFails {
			return nil, errors.New("listing processes: permission denied")
		}
		return nil, nil
	})
	root := tempRootDir(t)
	entry := filepath.Join(trashDirOf(root), "aabbccddeeff-7b3c91-again0001")
	wtWrite(t, filepath.Join(entry, "a.txt"), "x\n")
	t.Cleanup(func() {
		trashReaper.mu.Lock()
		delete(trashReaper.retries, pathIdentityKey(root))
		trashReaper.mu.Unlock()
	})

	kickTrashReaper(root)
	drainTrashReaper()
	for i := 1; i <= trashReapMaxRetries; i++ {
		if len(retries) != i {
			t.Fatalf("after pass %d the reaper was sent back %d time(s), want %d", i, len(retries), i)
		}
		retries[i-1]()
		drainTrashReaper()
	}
	if len(retries) != trashReapMaxRetries {
		t.Fatalf("the reaper was sent back %d times, want at most %d", len(retries), trashReapMaxRetries)
	}
	if _, err := os.Stat(filepath.Join(entry, "a.txt")); err != nil {
		t.Fatalf("premise: the entry should still be there: %v", err)
	}

	// A kick (the next removal on this root) starts again; this time the
	// pass deletes the entry and nothing more is scheduled.
	kickTrashReaper(root)
	drainTrashReaper()
	if len(retries) != trashReapMaxRetries+1 {
		t.Fatalf("a kick did not start the retries afresh (%d)", len(retries))
	}
	scanFails = false
	retries[len(retries)-1]()
	drainTrashReaper()
	if _, err := os.Lstat(entry); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the retry did not reap the entry: %v", err)
	}
	if len(retries) != trashReapMaxRetries+1 {
		t.Fatalf("a pass that left nothing sent the reaper back (%d)", len(retries))
	}
	trashReaper.mu.Lock()
	left := trashReaper.retries[pathIdentityKey(root)]
	trashReaper.mu.Unlock()
	if left != 0 {
		t.Fatalf("a clean pass left the retry count at %d", left)
	}
}

// The deletes of a removal and of the reaper are the link-safe walk and
// removeOneWithin, never os.RemoveAll (which descends a junction read as a folder),
// and git is never asked to remove a worktree or prune records: `git worktree
// remove` deletes the tree itself, and `prune` drops every record whose folder
// is missing. The source says so, per call.
func TestTrashAndRemovalNeverCallRemoveAllOrGitWorktreeRemoval(t *testing.T) {
	fset := token.NewFileSet()
	for _, file := range []string{"worktree_trash.go", "worktree_remove.go", "worktree_snapshot.go", "worktree_discard.go", "worktree_linksafe_delete.go"} {
		f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if isSelector(call.Fun, "os", "RemoveAll") {
				t.Errorf("%s calls os.RemoveAll", fset.Position(call.Pos()))
			}
			sawWorktree := false
			for _, arg := range call.Args {
				lit, ok := arg.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				switch strings.Trim(lit.Value, "\"`") {
				case "worktree":
					sawWorktree = true
				case "remove", "prune":
					if sawWorktree {
						t.Errorf("%s runs git worktree %s", fset.Position(call.Pos()), strings.Trim(lit.Value, "\"`"))
					}
				}
			}
			return true
		})
	}
}

// ─── the answer and the vocabulary ──────────────────────────────────────────

// Through the device command, as terminal-service sends it: removed, with
// `reclaim: "deferred"` and `trashEntry` the entry's name, `deleted` still
// there with zero counts, and no `trashPointerLeft`. shared-constants
// classifyWorktreeRemoveAnswer reads only `removed` of these, so nothing on
// the server changes.
func TestWorktreeRemoveCommandAnswersWithTheTrashEntry(t *testing.T) {
	fx, _ := busyFixture(t, "feature/trash-on-the-wire")
	args, err := json.Marshal(map[string]any{
		"root": fx.Root, "mainRepo": fx.MainRepo, "path": fx.wtPath("demo"),
		"remote": "origin", "defaultBranch": fx.Default,
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := runWorktreeDeviceCommand(context.Background(), commandMsg{Command: worktreeRemoveCommand, Args: []string{string(args)}})
	if err != nil {
		t.Fatalf("%s: %v", worktreeRemoveCommand, err)
	}
	var answer map[string]any
	if err := json.Unmarshal([]byte(out), &answer); err != nil {
		t.Fatalf("answer %q: %v", out, err)
	}
	if answer["removed"] != true || answer["kept"] != false || answer["reclaim"] != "deferred" {
		t.Fatalf("answer = %v, want removed with reclaim deferred", answer)
	}
	if entry, _ := answer["trashEntry"].(string); entry != filepath.Base(onlyTrashEntry(t, fx.Root)) {
		t.Fatalf("trashEntry = %v, want the entry's name", answer["trashEntry"])
	}
	if _, present := answer["trashPointerLeft"]; present {
		t.Fatalf("answer = %v, want no trashPointerLeft when the pointer went", answer)
	}
	deleted, ok := answer["deleted"].(map[string]any)
	if !ok || deleted["files"] != float64(0) || deleted["dirs"] != float64(0) || deleted["links"] != float64(0) || deleted["bytes"] != float64(0) {
		t.Fatalf("deleted = %v, want it on the answer with zero counts", answer["deleted"])
	}
}

// Contract pins. `.aix-trash` is shared-constants WORKTREE_TRASH_SEGMENT, a
// path every computer finds again after a restart; `trash_unavailable` is a
// policy rule the server reads from the refusal; `reclaim`, `trashEntry`,
// `trashPointerLeft` and the value `deferred` are the answer's new fields as
// the card spells them (no server reads them yet). The literals ARE the
// assertions here.
func TestWorktreeTrashVocabularyContract(t *testing.T) {
	if worktreeTrashSegment != ".aix-trash" {
		t.Fatalf("worktreeTrashSegment = %q", worktreeTrashSegment)
	}
	if ruleTrashUnavailable != "trash_unavailable" {
		t.Fatalf("ruleTrashUnavailable = %q", ruleTrashUnavailable)
	}
	if trashReclaimDeferred != "deferred" {
		t.Fatalf("trashReclaimDeferred = %q", trashReclaimDeferred)
	}
	raw, err := json.Marshal(worktreeRemoveResult{Removed: true, Reclaim: trashReclaimDeferred, TrashEntry: "e", TrashPointerLeft: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"reclaim":"deferred"`, `"trashEntry":"e"`, `"trashPointerLeft":true`} {
		if !strings.Contains(string(raw), field) {
			t.Fatalf("answer %s lacks %s", raw, field)
		}
	}
	raw, err = json.Marshal(worktreeRemoveResult{Kept: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"reclaim"`, `"trashEntry"`, `"trashPointerLeft"`} {
		if strings.Contains(string(raw), field) {
			t.Fatalf("a kept answer %s carries %s", raw, field)
		}
	}
	// The feature-folder pattern admits no dot, so no worktree path can name
	// the trash or anything in it.
	if _, err := resolveWorktreePath(tempRootDir(t), "aixwt/"+worktreeTrashSegment+"/demo"+wtTestRepoDiscriminator); err == nil {
		t.Fatal("a worktree path named the trash")
	}
}

// ─── settling an entry, the records it kept, and concurrency ────────────────

// pushSubmoduleCommit commits name in the submodule's seed and pushes it, then
// fetches it into the worktree's submodule (HEAD stays where it was), and
// returns the commit: a commit on its remote that the superproject records
// nowhere.
func (sw submoduleWorktree) pushSubmoduleCommit(t *testing.T, name string) string {
	t.Helper()
	wtWrite(t, filepath.Join(sw.subSeed, name), "pushed to the submodule's own remote\n")
	wtMustGit(t, sw.subSeed, "add", "-A")
	wtMustGit(t, sw.subSeed, "commit", "-m", "submodule "+name)
	wtMustGit(t, sw.subSeed, "push", "origin", "main")
	wtMustGit(t, sw.sub, "fetch", "origin")
	return wtMustGit(t, sw.subSeed, "rev-parse", "HEAD")
}

// The check after the rename reads a submodule's commit the way the removal's
// proof did. A repository that tells git to ignore a submodule
// (`submodule.<name>.ignore = all`) whose checkout is at a pushed commit other
// than the one the superproject records: the proof reads it clean, as `git
// status` does, so the check after the rename does too, and the worktree is
// removed, where it used to answer busy `changing` on every attempt. A commit
// that moves after the proofs, with nothing configured, is still a write.
func TestRemoveWorktreeCheckReadsASubmoduleAsTheProofDid(t *testing.T) {
	t.Run("configured ignore all, at another pushed commit", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, "feature/submodule-ignored")
		moved := sw.pushSubmoduleCommit(t, "moved.txt")
		wtMustGit(t, sw.sub, "checkout", "-q", "--detach", moved)
		wtMustGit(t, sw.fx.MainRepo, "config", "submodule.sub.ignore", "all")
		if status := wtMustGit(t, sw.path, "status", "--porcelain", "--untracked-files=all"); status != "" {
			t.Fatalf("premise: git status should read the worktree clean, got %q", status)
		}
		res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
		if err != nil {
			t.Fatalf("removeWorktree: %v", err)
		}
		assertRemoved(t, res, sw.path)
		if !hasCheck(res, "unchanged_after_rename") {
			t.Fatalf("res.ChecksPassed = %v, want the check after the rename", res.ChecksPassed)
		}
	})
	t.Run("a commit that moves after the proofs", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, "feature/submodule-moved-late")
		moved := sw.pushSubmoduleCommit(t, "late.txt")
		adminDir, err := wtAdminDir(context.Background(), sw.fx.MainRepo, sw.path)
		if err != nil {
			t.Fatal(err)
		}
		onTrashRename(t, func(string) {
			// What `git checkout` in the submodule writes: its HEAD, detached at
			// another commit, in its git directory under the admin record.
			wtWrite(t, filepath.Join(adminDir, "modules", "sub", "HEAD"), moved+"\n")
		})
		res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
		if err != nil {
			t.Fatalf("removeWorktree: %v", err)
		}
		assertRemoveBusy(t, res, worktreeBusyChanging)
		assertStillRegistered(t, sw.fx, sw.path)
	})
}

// A confirmed feature delete (discardChanges) of a dirty worktree whose
// pointer cannot be unlinked: the removal answers removed with
// trashPointerLeft, as the card says. Its tree is dirty by design, so a sweep
// that checked it again would read the discarded changes as a late write and
// keep the whole tree as `.held` for ever. The removal recorded that the
// entry needs no check (trashSettledMarker), in this process and in the
// record, so the next reap unlinks the pointer, deletes the entry and removes
// the record, after a restart too.
func TestRemoveWorktreeDiscardThatLeftItsPointerIsReapedNotHeld(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "in the same process"
		if restart {
			name = "after a restart"
		}
		t.Run(name, func(t *testing.T) {
			fx, created := busyFixture(t, "feature/discard-pointer-left")
			wtWrite(t, filepath.Join(created.Path, "uncommitted.txt"), "the person confirmed this goes\n")
			restore := failTrashPointerUnlink(t)
			req := fx.removeReq(fx.wtPath("demo"))
			req.DiscardChanges = true
			res, err := removeWorktree(context.Background(), req)
			if err != nil || !res.Removed || !res.TrashPointerLeft {
				t.Fatalf("removeWorktree = %+v, %v; want removed with the pointer left", res, err)
			}
			entry := filepath.Join(trashDirOf(fx.Root), res.TrashEntry)
			restore()
			if restart {
				trashSettled.remove(entry) // the next start: only the record's marker remembers
			}
			stats := reapWorktreeTrash(fx.Root)
			if stats.Reaped != 1 || stats.PointersLeft != 0 {
				t.Fatalf("reap = %+v, want the discarded entry reaped", stats)
			}
			if names := trashEntryNames(t, fx.Root); len(names) != 0 {
				t.Fatalf("the trash still holds %v, want the discarded tree gone, not held", names)
			}
			if _, serr := os.Stat(res.AdminDir); !errors.Is(serr, fs.ErrNotExist) {
				t.Fatalf("the record kept for the pointer survived the reap: %v", serr)
			}
		})
	}
}

// A submodule's pointer reaches `<record>/modules/<name>` from the trash, and
// git recreates that folder when it gives the record's name to the next
// worktree of the same repository folder name. So every sweep unlinks each
// submodule's pointer before the entry's own, as the removal does: of a held
// entry whose record a retried removal then frees, of an entry a stopped
// removal left, and of an entry whose record is already gone (found from
// `.gitmodules`, since no record is left to list them).
func TestPointerSweepUnlinksTheSubmodulesPointersToo(t *testing.T) {
	t.Run("a held entry, then a worktree given the freed name", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, "feature/held-submodule")
		ctx := context.Background()
		stubTrashRenamePause(t)
		onTrashRename(t, func(entry string) {
			wtWrite(t, filepath.Join(entry, "late.txt"), "written after the proofs\n")
		})
		stubTrashRename(t, func(from, to string) error {
			if pathIdentityKey(to) == pathIdentityKey(sw.path) {
				return &os.LinkError{Op: "rename", Old: from, New: to, Err: errors.New("the old path is taken")}
			}
			return os.Rename(from, to)
		})
		if _, err := removeWorktree(ctx, sw.fx.removeReq(sw.fx.wtPath("demo"))); err == nil {
			t.Fatal("a folder that could not go back answered without an error")
		}
		names := trashEntryNames(t, sw.fx.Root)
		if len(names) != 1 || !strings.HasSuffix(names[0], trashHeldSuffix) {
			t.Fatalf("the trash holds %v, want one .held entry", names)
		}
		held := filepath.Join(trashDirOf(sw.fx.Root), names[0])
		if _, err := os.Lstat(filepath.Join(held, "sub", ".git")); err != nil {
			t.Fatalf("premise: the held entry's submodule should still have its pointer: %v", err)
		}
		worktreeRemoveAfterTrashRename = func(string) {}
		res, err := removeWorktree(ctx, sw.fx.removeReq(sw.fx.wtPath("demo")))
		if err != nil || !res.Removed || !res.AdminDirRemoved {
			t.Fatalf("the retry = %+v, %v; want the record removed", res, err)
		}
		if _, err := os.Lstat(filepath.Join(held, "sub", ".git")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the held entry's submodule kept its pointer: %v", err)
		}
		again, err := ensureWorktree(ctx, sw.fx.ensureReq("feature/held-submodule-again"))
		if err != nil || !again.Created {
			t.Fatalf("ensure of the same path = %+v, %v", again, err)
		}
		if out, err := wtGit(ctx, filepath.Join(held, "sub"), "rev-parse", "--git-dir"); err == nil {
			t.Fatalf("git finds a repository in the held entry's submodule (%s): a command there would act on the new worktree's", out)
		}
		if _, err := os.Stat(filepath.Join(held, "sub", "sub.txt")); err != nil {
			t.Fatalf("the held entry lost its submodule's files: %v", err)
		}
	})
	t.Run("an entry a stopped removal left", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, "feature/stopped-submodule")
		entry := handRenameIntoTrash(t, sw.fx, sw.fx.wtPath("demo"))
		var unlinked []string
		prev := trashPointerUnlink
		trashPointerUnlink = func(path string, unlink func() error) error {
			unlinked = append(unlinked, path)
			return prev(path, unlink)
		}
		t.Cleanup(func() { trashPointerUnlink = prev })
		if pending := unlinkTrashPointers([]string{sw.fx.Root}); len(pending) != 0 {
			t.Fatalf("pending = %v", pending)
		}
		want := []string{filepath.Join(entry, "sub", ".git"), filepath.Join(entry, ".git")}
		if len(unlinked) != 2 || pathIdentityKey(unlinked[0]) != pathIdentityKey(want[0]) || pathIdentityKey(unlinked[1]) != pathIdentityKey(want[1]) {
			t.Fatalf("unlinked %v, want the submodule's pointer, then the entry's own: %v", unlinked, want)
		}
	})
	t.Run("an entry whose record is gone", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, "feature/record-gone-submodule")
		adminDir, err := wtAdminDir(context.Background(), sw.fx.MainRepo, sw.path)
		if err != nil {
			t.Fatal(err)
		}
		entry := handRenameIntoTrash(t, sw.fx, sw.fx.wtPath("demo"))
		// The record goes outside the desktop app (`git worktree prune`, or
		// `git gc` months later): every pointer in the entry now names nothing.
		if _, err := linkSafeRemoveAll(adminDir); err != nil {
			t.Fatal(err)
		}
		if pending := unlinkTrashPointers([]string{sw.fx.Root}); len(pending) != 0 {
			t.Fatalf("pending = %v", pending)
		}
		for _, ptr := range []string{filepath.Join(entry, "sub", ".git"), filepath.Join(entry, ".git")} {
			if _, err := os.Lstat(ptr); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%s survived the sweep: %v", ptr, err)
			}
		}
	})
}

// Two sweeps, one entry. While an ensure's sweep checks an entry a stopped
// removal left (its pointer still names the record), the reaper starts a pass:
// it neither checks that entry nor deletes it (the check would read its
// vanishing files as a write and keep it half deleted as `.held`), and counts
// its pointer pending. The first sweep finishes, and the next pass deletes the
// entry and removes the record.
func TestReapLeavesAnEntryAnotherSweepIsChecking(t *testing.T) {
	fx, created := busyFixture(t, "feature/two-sweeps")
	adminDir, err := wtAdminDir(context.Background(), fx.MainRepo, created.Path)
	if err != nil {
		t.Fatal(err)
	}
	entry := handRenameIntoTrash(t, fx, fx.wtPath("demo"))
	var inner trashReapStats
	ran := false
	prev := trashEntryStatus
	trashEntryStatus = func(ctx context.Context, dir string, args ...string) (string, error) {
		if !ran {
			ran = true
			inner = reapWorktreeTrash(fx.Root)
		}
		return prev(ctx, dir, args...)
	}
	t.Cleanup(func() { trashEntryStatus = prev })
	if pending := unlinkTrashPointers([]string{fx.Root}); len(pending) != 0 {
		t.Fatalf("pending = %v, want the first sweep to settle the entry", pending)
	}
	if !ran {
		t.Fatal("premise: the first sweep ran no check")
	}
	if inner.Reaped != 0 || inner.PointersLeft != 1 {
		t.Fatalf("a reap during another sweep's check = %+v, want the entry left and its pointer pending", inner)
	}
	if names := trashEntryNames(t, fx.Root); len(names) != 1 || names[0] != filepath.Base(entry) {
		t.Fatalf("the trash holds %v, want the entry, not held", names)
	}
	if stats := reapWorktreeTrash(fx.Root); stats.Reaped != 1 {
		t.Fatalf("reap = %+v, want the entry reaped", stats)
	}
	if _, err := os.Stat(adminDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the stopped removal's record survived: %v", err)
	}
}

// One root, two spellings (a junctioned or symlinked folder, /var and
// /private/var): the reaper, sent to the trash under the other spelling while
// a removal is checking its entry, leaves the entry to the removal. Entries
// are known by their names, which do not depend on the spelling.
func TestReapUnderAnotherSpellingOfTheRootLeavesARemovalsEntry(t *testing.T) {
	fx, created := busyFixture(t, "feature/two-spellings")
	alias := filepath.Join(fx.Base, "root-alias")
	makeAbsDirLink(t, alias, fx.Root)
	var during trashReapStats
	onTrashRename(t, func(string) { during = reapWorktreeTrash(alias) })
	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoved(t, res, created.Path)
	if during.Reaped != 0 || during.Skipped != 1 || during.PointersLeft != 0 {
		t.Fatalf("a reap under the other spelling = %+v, want the removal's entry skipped", during)
	}
	if !hasCheck(res, "unchanged_after_rename") || !res.AdminDirRemoved {
		t.Fatalf("res = %+v, want the removal to finish", res)
	}
	if stats := reapWorktreeTrash(fx.Root); stats.Reaped != 1 {
		t.Fatalf("reap = %+v, want the entry reaped once the removal answered", stats)
	}
}

// Two copies of one removal (a redelivery; the desktop app runs several
// commands at once): the second found the folder present, but by the time it
// holds the fence the first has moved it into the trash and removed its
// record. It answers removed, through the folder-already-gone branch, never
// `kept: not_registered`, which waits for a person.
func TestRemoveWorktreeWhoseFolderAnotherCopyMovedTakesTheGoneBranch(t *testing.T) {
	fx, created := busyFixture(t, "feature/two-copies")
	var first worktreeRemoveResult
	var firstErr error
	prev := worktreeRemoveBeforeFence
	worktreeRemoveBeforeFence = func() {
		worktreeRemoveBeforeFence = prev
		first, firstErr = removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	}
	t.Cleanup(func() { worktreeRemoveBeforeFence = prev })
	second, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if firstErr != nil || !first.Removed || !first.AdminDirRemoved {
		t.Fatalf("premise: the first copy = %+v, %v", first, firstErr)
	}
	if err != nil || !second.Removed || second.Kept {
		t.Fatalf("the second copy = %+v, %v; want removed, not kept", second, err)
	}
	if _, err := os.Stat(created.Path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the folder is back: %v", err)
	}
}

// The folder is gone and a pointer in the trash cannot be unlinked, but it is
// ANOTHER worktree's, naming another record: that is no reason to keep this
// path's record, whose name only this removal frees. It goes.
func TestRemoveWorktreeGoneFolderRemovesItsRecordWhileAnotherPointerIsPending(t *testing.T) {
	fx, created := busyFixture(t, "feature/gone-unrelated")
	ctx := context.Background()
	adminDir, err := wtAdminDir(ctx, fx.MainRepo, created.Path)
	if err != nil {
		t.Fatal(err)
	}
	otherReq := fx.otherFeatureReq("feature/gone-unrelated-other")
	other, err := ensureWorktree(ctx, otherReq)
	if err != nil {
		t.Fatal(err)
	}
	otherAdmin, err := wtAdminDir(ctx, fx.MainRepo, other.Path)
	if err != nil {
		t.Fatal(err)
	}
	otherEntry := handRenameIntoTrash(t, fx, otherReq.Path)
	// This path's folder: gone by a person's hand, its record left behind.
	if _, err := linkSafeRemoveAll(created.Path); err != nil {
		t.Fatal(err)
	}
	prev := trashPointerUnlink
	trashPointerUnlink = func(path string, unlink func() error) error {
		if isPathWithin(otherEntry, path) {
			return errors.New("unlink refused by the test")
		}
		return prev(path, unlink)
	}
	t.Cleanup(func() { trashPointerUnlink = prev })
	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil || !res.Removed || !res.AdminDirRemoved || res.TrashPointerLeft {
		t.Fatalf("removeWorktree = %+v, %v; want its own record removed", res, err)
	}
	if _, serr := os.Stat(adminDir); !errors.Is(serr, fs.ErrNotExist) {
		t.Fatalf("the gone folder's record survived: %v", serr)
	}
	if _, serr := os.Stat(otherAdmin); serr != nil {
		t.Fatalf("the other worktree's record, its pointer pending, was removed: %v", serr)
	}
}

// The record of a gone folder is read again immediately before its removal.
// While the sweep runs, something outside the desktop app frees the record and
// adds a worktree at this very path, which git gives the same name: a folder
// stands there again and owns that record, so nothing is removed, and the new
// worktree works.
func TestRemoveWorktreeGoneFolderLeavesARecordAFolderStandsAtAgain(t *testing.T) {
	branch := "feature/gone-folder-back"
	fx, created := busyFixture(t, branch)
	ctx := context.Background()
	adminDir, err := wtAdminDir(ctx, fx.MainRepo, created.Path)
	if err != nil {
		t.Fatal(err)
	}
	entry := handRenameIntoTrash(t, fx, fx.wtPath("demo"))
	added := false
	prev := trashPointerUnlink
	trashPointerUnlink = func(path string, unlink func() error) error {
		if err := prev(path, unlink); err != nil {
			return err
		}
		if added || pathIdentityKey(path) != pathIdentityKey(filepath.Join(entry, ".git")) {
			return nil
		}
		added = true
		if _, err := linkSafeRemoveAll(adminDir); err != nil {
			t.Fatal(err)
		}
		wtMustGit(t, fx.MainRepo, "worktree", "add", created.Path, branch)
		return nil
	}
	t.Cleanup(func() { trashPointerUnlink = prev })
	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if !added {
		t.Fatal("premise: the window was never reached")
	}
	if err != nil || !res.Busy || res.BusyReason != worktreeBusyCommand || res.AdminDirRemoved {
		t.Fatalf("removeWorktree = %+v, %v; want busy %q with nothing removed", res, err, worktreeBusyCommand)
	}
	assertStillRegistered(t, fx, created.Path)
}

// An ensure holds its feature folder while it clears a stale record and adds
// the worktree: a removal of the same path that arrives meanwhile (here,
// during the ensure's pointer sweep) answers busy `command`, rather than take
// the folder-already-gone branch and remove the record `git worktree add` is
// about to write.
func TestEnsureHoldsItsFeatureFolderWhileItCreates(t *testing.T) {
	fx, _ := busyFixture(t, "feature/ensure-holds")
	ctx := context.Background()
	handRenameIntoTrash(t, fx, fx.wtPath("demo"))
	var during worktreeRemoveResult
	var duringErr error
	ran := false
	prev := trashPointerUnlink
	trashPointerUnlink = func(path string, unlink func() error) error {
		if !ran {
			ran = true
			during, duringErr = removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
		}
		return prev(path, unlink)
	}
	t.Cleanup(func() { trashPointerUnlink = prev })
	again, err := ensureWorktree(ctx, fx.ensureReq("feature/ensure-holds-again"))
	if !ran {
		t.Fatal("premise: the ensure's sweep unlinked no pointer")
	}
	if duringErr != nil || !during.Busy || during.BusyReason != worktreeBusyCommand || during.AdminDirRemoved {
		t.Fatalf("a removal during the creation = %+v, %v; want busy %q", during, duringErr, worktreeBusyCommand)
	}
	if err != nil || !again.Created {
		t.Fatalf("ensure = %+v, %v; want it created", again, err)
	}
	assertStillRegistered(t, fx, again.Path)
}

// A removal's sweep runs on the removal's own context: a leftover's check is
// cut short when the command's time runs out, rather than run on past the
// server's wait, and an entry whose check was cut short is left for a later
// sweep, never kept as `.held` for a check that did not finish.
func TestRemoveWorktreeGoneFolderChecksALeftoverWithinItsCommandTime(t *testing.T) {
	fx, created := busyFixture(t, "feature/gone-check-time")
	adminDir, err := wtAdminDir(context.Background(), fx.MainRepo, created.Path)
	if err != nil {
		t.Fatal(err)
	}
	entry := handRenameIntoTrash(t, fx, fx.wtPath("demo"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sawEnded := false
	prev := trashEntryStatus
	trashEntryStatus = func(c context.Context, dir string, args ...string) (string, error) {
		cancel()
		sawEnded = c.Err() != nil
		return prev(c, dir, args...)
	}
	t.Cleanup(func() { trashEntryStatus = prev })
	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if !sawEnded {
		t.Fatal("the leftover's check ran on a context the command's end does not reach")
	}
	if err == nil || res.Removed {
		t.Fatalf("removeWorktree = %+v, %v; want a command error, nothing removed", res, err)
	}
	if names := trashEntryNames(t, fx.Root); len(names) != 1 || names[0] != filepath.Base(entry) {
		t.Fatalf("the trash holds %v, want the entry left as it was, not held", names)
	}
	if _, serr := os.Lstat(filepath.Join(entry, ".git")); serr != nil {
		t.Fatalf("the entry lost its pointer though its check did not finish: %v", serr)
	}
	if _, serr := os.Stat(adminDir); serr != nil {
		t.Fatalf("the record was removed: %v", serr)
	}
}

// A trash that cannot be read refuses a creation on its own root only. One
// under another root the reaper remembers (an old default working directory
// that lost its permissions) is logged and passed over: no entry there can
// name a record a creation here frees, and it would otherwise stop every
// worktree on the computer for good.
func TestPointerSweepAnUnreadableTrashRefusesOnlyItsOwnRoot(t *testing.T) {
	isolateTrashRoots(t)
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	elsewhere := tempRootDir(t)
	if err := os.MkdirAll(trashDirOf(elsewhere), 0o700); err != nil {
		t.Fatal(err)
	}
	rememberTrashRoot(elsewhere)
	unreadable := map[string]bool{pathIdentityKey(trashDirOf(elsewhere)): true}
	prev := trashListDir
	trashListDir = func(dir string) ([]os.DirEntry, error) {
		if unreadable[pathIdentityKey(dir)] {
			return nil, &fs.PathError{Op: "open", Path: dir, Err: fs.ErrPermission}
		}
		return prev(dir)
	}
	t.Cleanup(func() { trashListDir = prev })

	created, err := ensureWorktree(ctx, fx.ensureReq("feature/unreadable-elsewhere"))
	if err != nil || !created.Created {
		t.Fatalf("ensure while another root's trash cannot be read = %+v, %v; want it created", created, err)
	}
	if err := os.MkdirAll(trashDirOf(fx.Root), 0o700); err != nil {
		t.Fatal(err)
	}
	unreadable[pathIdentityKey(trashDirOf(fx.Root))] = true
	if err := trashPointersPendingError(ctx, fx.Root); err == nil || !strings.Contains(err.Error(), trashDirOf(fx.Root)) {
		t.Fatalf("a creation on the root whose trash cannot be read = %v, want a refusal naming it", err)
	}
}

// ─── what the reaper leaves, and what a restart keeps ───────────────────────

// An ensure reads its path absent, and git still lists it, while a removal of
// the same path has the folder in the trash. The removal's check then finds a
// write, moves the folder back and lets go of the feature folder, all before
// the ensure takes its creation hold. The ensure reads the path again under
// the hold and refuses with nothing changed: the record of the worktree that
// is back on disk, the write in it, and git there are all intact.
func TestEnsureRefusesAPathARemovalMovedBackBeforeItsHold(t *testing.T) {
	fx, created := busyFixture(t, "feature/moved-back-before-hold")
	ctx := context.Background()
	adminDir, err := wtAdminDir(ctx, fx.MainRepo, created.Path)
	if err != nil {
		t.Fatal(err)
	}
	reached, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	prevHold := worktreeEnsureBeforeCreationHold
	worktreeEnsureBeforeCreationHold = func() {
		once.Do(func() {
			close(reached)
			<-proceed
		})
	}
	t.Cleanup(func() { worktreeEnsureBeforeCreationHold = prevHold })
	var ensured worktreeEnsureResult
	var ensureErr error
	done := make(chan struct{})
	onTrashRename(t, func(entry string) {
		go func() {
			defer close(done)
			ensured, ensureErr = ensureWorktree(ctx, fx.ensureReq("feature/moved-back-before-hold-again"))
		}()
		select {
		case <-reached:
		case <-done:
		}
		wtWrite(t, filepath.Join(entry, "late.txt"), "written after the proofs\n")
	})
	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	close(proceed)
	<-done
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusyChanging)
	if !ensured.Registered {
		t.Fatalf("premise: git did not list the path while it was in the trash (ensure = %+v, %v)", ensured, ensureErr)
	}
	if ensureErr == nil || ensured.Created || !strings.Contains(ensureErr.Error(), "on disk again") {
		t.Fatalf("ensure = %+v, %v; want a refusal: the folder is on disk again", ensured, ensureErr)
	}
	if _, err := os.Stat(adminDir); err != nil {
		t.Fatalf("the ensure cleared the record of the folder that came back: %v", err)
	}
	assertStillRegistered(t, fx, created.Path)
	if _, err := os.Stat(filepath.Join(created.Path, "late.txt")); err != nil {
		t.Fatalf("the late write is not in the folder that came back: %v", err)
	}
}

// A pass whose unlink of an entry's pointer keeps failing notes the entry's
// record before each try. Only the first note sends the reaper (one more
// pass); a pass that finds the record already noted must not send the reaper
// back to the root from inside itself: the drain would take the root again at
// once, and for ever, past afterTrashReapPass's retry delay and limit.
func TestReapDoesNotRequeueARecordAlreadyNoted(t *testing.T) {
	isolateTrashRecords(t)
	clearTrashReaperPending(t)
	fx, _ := busyFixture(t, "feature/pointer-requeue")
	ctx := context.Background()
	failTrashPointerUnlink(t)
	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil || !res.Removed || !res.TrashPointerLeft || res.AdminDirRemoved {
		t.Fatalf("removeWorktree = %+v, %v; want removed with the pointer and the record left", res, err)
	}
	queued := func() bool {
		trashReaper.mu.Lock()
		defer trashReaper.mu.Unlock()
		_, ok := trashReaper.pending[pathIdentityKey(fx.Root)]
		return ok
	}
	clearTrashReaperPending(t)

	first := reapWorktreeTrash(fx.Root)
	if first.PointersLeft != 1 || first.RecordsLeft != 1 {
		t.Fatalf("first reap while the pointer cannot be unlinked = %+v, want its pointer pending and its record noted", first)
	}
	clearTrashReaperPending(t)
	for pass := 2; pass <= 3; pass++ {
		stats := reapWorktreeTrash(fx.Root)
		if stats.PointersLeft != 1 || stats.RecordsLeft != 1 {
			t.Fatalf("reap %d while the pointer cannot be unlinked = %+v, want its pointer pending and its record waiting", pass, stats)
		}
		if queued() {
			clearTrashReaperPending(t)
			t.Fatalf("reap %d sent the reaper back to its own root for a record already noted", pass)
		}
	}
}

// A removal that could not unlink its entry's pointer answered removed, with
// the record kept, so the server never asks about the path again. While the
// pointer still cannot be unlinked, the reaper leaves the entry where it is,
// pointer and all, and the record with it: the pointer is the one thing that
// says which record the entry kept. Once it goes, the next pass reaps the
// entry and reclaims the record.
func TestReapLeavesAnEntryWhosePointerItCannotUnlink(t *testing.T) {
	isolateTrashRecords(t)
	fx, _ := busyFixture(t, "feature/pointer-never-unlinked")
	ctx := context.Background()
	restore := failTrashPointerUnlink(t)
	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil || !res.Removed || !res.TrashPointerLeft || res.AdminDirRemoved {
		t.Fatalf("removeWorktree = %+v, %v; want removed with the pointer and the record left", res, err)
	}
	entry := filepath.Join(trashDirOf(fx.Root), res.TrashEntry)

	stats := reapWorktreeTrash(fx.Root)
	if stats.Reaped != 0 || stats.PointersLeft != 1 || stats.Skipped != 1 || stats.RecordsRemoved != 0 {
		t.Fatalf("reap while the pointer cannot be unlinked = %+v, want the entry left, its pointer pending", stats)
	}
	if _, err := os.Lstat(filepath.Join(entry, ".git")); err != nil {
		t.Fatalf("the entry's pointer is gone though nothing unlinked it: %v", err)
	}
	if _, err := os.Stat(res.AdminDir); err != nil {
		t.Fatalf("the record the pointer names is gone: %v", err)
	}

	restore()
	stats = reapWorktreeTrash(fx.Root)
	if stats.Reaped != 1 || stats.PointersLeft != 0 || stats.RecordsRemoved != 1 {
		t.Fatalf("reap once the pointer can go = %+v, want the entry reaped and its record reclaimed", stats)
	}
	if _, err := os.Stat(res.AdminDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the record kept for the pointer survived: %v", err)
	}
	if out, err := wtGit(ctx, fx.MainRepo, "branch", "-D", "feature/pointer-never-unlinked"); err != nil {
		t.Fatalf("the branch is still held by the removed worktree: %v (%s)", err, out)
	}
}

// Another sweep (a creation's) is settling an entry a stopped removal left,
// and gives up on it (its command's time ran out) after the reaper's own
// sweep found the entry claimed and before the reaper's delete. The reaper
// leaves the entry all the same: its pointer is still there, so it was never
// checked, and the write in it would be deleted unseen. The next sweep checks
// it and keeps the write.
func TestReapNeverDeletesAnEntryAnotherSweepGaveUpOn(t *testing.T) {
	fx, _ := busyFixture(t, "feature/sweep-gave-up")
	entry := handRenameIntoTrash(t, fx, fx.wtPath("demo"))
	wtWrite(t, filepath.Join(entry, "late.txt"), "written after the proofs\n")
	// An entry already settled (no pointer), so the pass has a candidate and
	// runs its process scan between its listing and its deletes.
	settled := filepath.Join(trashDirOf(fx.Root), "aabbccddeeff-7b3c91-settled01")
	wtWrite(t, filepath.Join(settled, "a.txt"), "rebuildable\n")
	if !trashClaims.claim(entry) {
		t.Fatal("premise: the entry is claimed already")
	}
	released := false
	t.Cleanup(func() {
		if !released {
			trashClaims.remove(entry)
		}
	})
	prevScan := processCwdsWithinFn
	processCwdsWithinFn = func(context.Context, []string) ([]string, error) {
		if !released {
			released = true
			trashClaims.remove(entry) // the other sweep gives up, its pointer left
		}
		return nil, nil
	}
	t.Cleanup(func() { processCwdsWithinFn = prevScan })

	stats := reapWorktreeTrash(fx.Root)
	if !released {
		t.Fatal("premise: the pass ran no process scan between its listing and its deletes")
	}
	if stats.Reaped != 1 || stats.PointersLeft != 1 || stats.Skipped != 1 {
		t.Fatalf("reap = %+v, want only the settled entry reaped and the unchecked one left", stats)
	}
	if _, err := os.Stat(filepath.Join(entry, "late.txt")); err != nil {
		t.Fatalf("the reap deleted an entry nothing had checked: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(entry, ".git")); err != nil {
		t.Fatalf("the unchecked entry lost its pointer: %v", err)
	}
	if _, err := os.Lstat(settled); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the settled entry survived: %v", err)
	}

	if again := reapWorktreeTrash(fx.Root); again.Reaped != 0 {
		t.Fatalf("next reap = %+v, want the write kept, nothing deleted", again)
	}
	if _, err := os.Stat(filepath.Join(entry+trashHeldSuffix, "late.txt")); err != nil {
		t.Fatalf("the next sweep did not keep the write as %s: %v", entry+trashHeldSuffix, err)
	}
}

// A sweep finds a write in an entry a stopped removal left, and can keep it
// only in memory: renaming it to `.held` fails, and so does writing its
// marker. The sweep leaves its pointer, and so does the next sweep in this
// process. After a restart, which forgets what was kept in memory, the
// pointer is what makes the sweep check the entry again: it finds the write
// once more and keeps it, where without the pointer the reaper would delete
// it.
func TestPointerSweepLeavesThePointerOfAnEntryKeptOnlyInMemory(t *testing.T) {
	fx, _ := busyFixture(t, "feature/kept-in-memory")
	stubTrashRenamePause(t)
	entry := handRenameIntoTrash(t, fx, fx.wtPath("demo"))
	t.Cleanup(func() { trashKept.remove(entry) })
	wtWrite(t, filepath.Join(entry, "late.txt"), "written after the proofs\n")
	stubTrashRename(t, func(from, to string) error {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: errors.New("everything is held")}
	})
	prevOpen := trashOpenHeldMarker
	trashOpenHeldMarker = func(string) (*os.File, error) { return nil, errors.New("the disk is full") }
	t.Cleanup(func() { trashOpenHeldMarker = prevOpen })

	stats := reapWorktreeTrash(fx.Root)
	if stats.Reaped != 0 || stats.PointersLeft != 1 {
		t.Fatalf("reap = %+v, want the entry kept and its pointer left", stats)
	}
	if _, err := os.Lstat(filepath.Join(entry, ".git")); err != nil {
		t.Fatalf("the pointer of an entry kept only in memory was unlinked: %v", err)
	}
	if pending := unlinkTrashPointers([]string{fx.Root}); len(pending) != 1 {
		t.Fatalf("a second sweep = %v, want the pointer still left while the marker cannot be written", pending)
	}

	// A restart: what was kept in memory is forgotten, and the marker can be
	// written now.
	trashKept.remove(entry)
	trashOpenHeldMarker = prevOpen
	if stats := reapWorktreeTrash(fx.Root); stats.Reaped != 0 {
		t.Fatalf("reap after the restart = %+v, want nothing deleted", stats)
	}
	if _, err := os.Stat(filepath.Join(entry, "late.txt")); err != nil {
		t.Fatalf("the write was deleted after the restart: %v", err)
	}
	if _, err := os.Lstat(entry + trashHeldSuffix); err != nil {
		t.Fatalf("no marker keeps the entry now: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(entry, ".git")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the entry, kept on disk now, kept its pointer: %v", err)
	}
}

// A record kept for a pointer waits for the reaper on disk. A session works in
// its feature folder through the pass, so the reaper cannot reclaim it yet,
// and its entry is reaped and its trash folder removed meanwhile. After a
// restart, the boot reap is sent to its root all the same, and the record is
// reclaimed: nothing in the trash names it any more, so without the list it
// would hold the feature's branch for months.
func TestReapReclaimsAKeptRecordAfterARestart(t *testing.T) {
	isolateTrashRoots(t)
	isolateTrashRecords(t)
	clearTrashReaperPending(t)
	fx, created := busyFixture(t, "feature/record-after-restart")
	ctx := context.Background()
	restore := failTrashPointerUnlink(t)
	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil || !res.TrashPointerLeft || res.AdminDirRemoved {
		t.Fatalf("removeWorktree = %+v, %v; want removed with the pointer and the record left", res, err)
	}
	restore()
	key := "test-session-record-after-restart"
	if err := registerLiveWorkDir(key, filepath.Dir(created.Path)); err != nil {
		t.Fatal(err)
	}
	released := false
	t.Cleanup(func() {
		if !released {
			releaseLiveWorkDir(key)
		}
	})

	stats := reapWorktreeTrash(fx.Root)
	if stats.Reaped != 1 || stats.RecordsRemoved != 0 || stats.RecordsLeft != 1 {
		t.Fatalf("reap while a session works in the feature folder = %+v, want the entry reaped and the record waiting", stats)
	}
	if _, err := os.Stat(res.AdminDir); err != nil {
		t.Fatalf("the record was removed while a session worked in its feature folder: %v", err)
	}
	if _, err := os.Lstat(trashDirOf(fx.Root)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("premise: the trash folder should be gone with its last entry: %v", err)
	}

	// The restart: the session is gone, and so is everything in memory.
	releaseLiveWorkDir(key)
	released = true
	forgetTrashOrphansInMemory(t)
	clearTrashReaperPending(t)
	runTrashBootReap()
	trashReaper.mu.Lock()
	_, queued := trashReaper.pending[pathIdentityKey(fx.Root)]
	trashReaper.mu.Unlock()
	clearTrashReaperPending(t)
	if !queued {
		t.Fatal("the boot reap did not send the reaper to the root of a record still waiting")
	}
	stats = reapWorktreeTrash(fx.Root)
	if stats.RecordsRemoved != 1 || stats.RecordsLeft != 0 {
		t.Fatalf("reap after the restart = %+v, want the waiting record reclaimed", stats)
	}
	if _, err := os.Stat(res.AdminDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the record survived the restart: %v", err)
	}
	if out, err := wtGit(ctx, fx.MainRepo, "branch", "-D", "feature/record-after-restart"); err != nil {
		t.Fatalf("the branch is still held by the removed worktree: %v (%s)", err, out)
	}
	raw, err := os.ReadFile(trashRecordsPath())
	if err != nil {
		t.Fatal(err)
	}
	var left []trashOrphanRecordLine
	if err := json.Unmarshal(raw, &left); err != nil || len(left) != 0 {
		t.Fatalf("the list on disk = %s (%v), want it empty once the record is reclaimed", raw, err)
	}
}

// After the check after the rename, a removal runs no git on its command's
// context (trap 7): the check found the submodules, and their pointers go
// from its list. So a removal whose time runs out right after its check
// still unlinks every pointer and removes its record, rather than answer
// trashPointerLeft and refuse every creation until the reaper comes. A
// discard, which runs no check, reads the submodules' settings on a context
// of its own.
func TestRemoveWorktreeUnlinksTheSubmodulesPointersAfterItsTimeRunsOut(t *testing.T) {
	assertAllPointersGone := func(t *testing.T, sw submoduleWorktree, res worktreeRemoveResult) {
		t.Helper()
		assertRemoved(t, res, sw.path)
		if res.TrashPointerLeft || !res.AdminDirRemoved {
			t.Fatalf("res = %+v, want every pointer unlinked and the record removed", res)
		}
		entry := filepath.Join(trashDirOf(sw.fx.Root), res.TrashEntry)
		for _, ptr := range []string{filepath.Join(entry, ".git"), filepath.Join(entry, "sub", ".git")} {
			if _, err := os.Lstat(ptr); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%s survived the removal: %v", ptr, err)
			}
		}
	}
	t.Run("after the check", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, "feature/submodule-time-runs-out")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		prev := trashEntryStatus
		trashEntryStatus = func(ctx context.Context, dir string, args ...string) (string, error) {
			// Each status of the check runs; the command's time ends after it.
			out, err := prev(context.WithoutCancel(ctx), dir, args...)
			cancel()
			return out, err
		}
		t.Cleanup(func() { trashEntryStatus = prev })
		res, err := removeWorktree(ctx, sw.fx.removeReq(sw.fx.wtPath("demo")))
		if err != nil {
			t.Fatalf("removeWorktree: %v", err)
		}
		if !hasCheck(res, "unchanged_after_rename") {
			t.Fatalf("res.ChecksPassed = %v, want the check run", res.ChecksPassed)
		}
		assertAllPointersGone(t, sw, res)
	})
	t.Run("a discard", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, "feature/submodule-discard-time-runs-out")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		onTrashRename(t, func(string) { cancel() })
		req := sw.fx.removeReq(sw.fx.wtPath("demo"))
		req.DiscardChanges = true
		res, err := removeWorktree(ctx, req)
		if err != nil {
			t.Fatalf("removeWorktree: %v", err)
		}
		assertAllPointersGone(t, sw, res)
	})
}

// git 2.48's `worktree.useRelativePaths` writes an admin record's back-pointer
// relative to the record. Every reader of one resolves it the same way
// (adminRecordBackPointer, recordAt): the record is found for its path, the path
// is read from it, and it is still this path's record once the folder is gone.
func TestEveryReaderOfABackPointerReadsARelativeOne(t *testing.T) {
	fx, created := busyFixture(t, "feature/relative-back-pointer")
	adminDir, err := wtAdminDir(context.Background(), fx.MainRepo, created.Path)
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(adminDir, filepath.Join(created.Path, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adminDir, "gitdir"), []byte(filepath.ToSlash(rel)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if found, err := findAdminDirForPath(fx.MainRepo, created.Path); err != nil || pathIdentityKey(found) != pathIdentityKey(adminDir) {
		t.Fatalf("findAdminDirForPath = %q, %v; want %s", found, err, adminDir)
	}
	repo, err := openGitRepository(context.Background(), fx.MainRepo)
	if err != nil {
		t.Fatal(err)
	}
	if _, path, err := repo.recordAt(adminDir); err != nil || pathIdentityKey(path) != pathIdentityKey(created.Path) {
		t.Fatalf("recordAt = %q, %v; want %s", path, err, created.Path)
	}
	moved := filepath.Join(fx.Base, "moved-away")
	if err := os.Rename(created.Path, moved); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Rename(moved, created.Path) })
	if why := adminRecordNotOursError(adminDir, created.Path); why != nil {
		t.Fatalf("adminRecordNotOursError = %v, want the record still this path's", why)
	}
}
