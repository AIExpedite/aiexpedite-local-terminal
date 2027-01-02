// File: worktree_trash_expect_test.go
package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// cutOffRemoval runs a removal that ends right after the move into the trash, as when the
// app or the computer stops there, and returns the entry and the worktree's git record.
func cutOffRemoval(t *testing.T, fx wtFixture, path string, req worktreeRemoveRequest) (entry, record string) {
	t.Helper()
	record = adminDirOf(t, fx, path)
	prev := worktreeRemoveAfterTrashRename
	worktreeRemoveAfterTrashRename = func(string) { panic("the power is off") }
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("premise: the removal never moved the folder")
			}
		}()
		mustRemove(t, req)
	}()
	worktreeRemoveAfterTrashRename = prev
	entry = onlyTrashEntry(t, fx.Root)
	releaseTrashEntryActive(entry) // the next start knows nothing of it
	return entry, record
}

// cutOffCase is one way to remove a folder.
type cutOffCase struct {
	name string
	make func(t *testing.T) (fx wtFixture, path string, req worktreeRemoveRequest)
}

func cutOffCases() []cutOffCase {
	dirty := func(t *testing.T, path string) {
		wtWrite(t, filepath.Join(path, "README.md"), "edited\n")
		wtWrite(t, filepath.Join(path, "staged.txt"), "staged\n")
		wtMustGit(t, path, "add", "staged.txt")
		wtWrite(t, filepath.Join(path, "new", "note.txt"), "a note\n")
	}
	return []cutOffCase{
		{"saved in a snapshot", func(t *testing.T) (wtFixture, string, worktreeRemoveRequest) {
			fx, path := snapshotFixture(t, "feature/cut-off", nil, nil)
			dirty(t, path)
			return fx, path, fx.snapshotReq()
		}},
		{"given up by its owner", func(t *testing.T) (wtFixture, string, worktreeRemoveRequest) {
			fx, created := busyFixture(t, "feature/cut-off")
			dirty(t, created.Path)
			return fx, created.Path, fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo")))
		}},
		{"of a deleted feature", func(t *testing.T) (wtFixture, string, worktreeRemoveRequest) {
			fx, created := busyFixture(t, "feature/cut-off")
			dirty(t, created.Path)
			req := fx.removeReq(fx.wtPath("demo"))
			req.DiscardChanges = true
			return fx, created.Path, req
		}},
		{"clean", func(t *testing.T) (wtFixture, string, worktreeRemoveRequest) {
			fx, path := snapshotFixture(t, "feature/cut-off", map[string]string{"lib/own.txt": "own\n"}, map[string]string{"core.autocrlf": "false"})
			ignoredPlace(t, fx)
			return fx, path, fx.removeReq(fx.wtPath("demo"))
		}},
	}
}

// declaredCutOff is a folder whose owner gave it up with a changed file that git ignores.
var declaredCutOff = cutOffCase{"given up by its owner, with a changed .env", func(t *testing.T) (wtFixture, string, worktreeRemoveRequest) {
	fx, path, _ := includeRemoval(t, "feature/cut-off")
	wtWrite(t, filepath.Join(path, ".env"), "TOKEN=edited\n")
	review := fx.removeReq(fx.wtPath("demo"))
	review.ReportOnly, review.UseWorktreeInclude = true, true
	req := fx.discardReq(fx.wtPath("demo"), mustRemove(t, review).Report)
	req.UseWorktreeInclude = true
	return fx, path, req
}}

// The next start runs the check that the removal did not come to, and finishes it.
func TestARemovalThatWasCutOffIsFinished(t *testing.T) {
	cases := append(cutOffCases(), declaredCutOff,
		cutOffCase{"saved in a snapshot, of a sparse checkout", func(t *testing.T) (wtFixture, string, worktreeRemoveRequest) {
			fx, path := snapshotFixture(t, "feature/cut-off", map[string]string{"in/a.txt": "a\n", "out/b.txt": "b\n"}, nil)
			wtMustGit(t, path, "sparse-checkout", "set", "in")
			wtWrite(t, filepath.Join(path, "in", "a.txt"), "edited\n")
			return fx, path, fx.snapshotReq()
		}},
		cutOffCase{"given up by its owner, with a worktree in it", func(t *testing.T) (wtFixture, string, worktreeRemoveRequest) {
			fx, created, inner := innerFixture(t, "feature/inner")
			// The record of another one holds a commit, and its folder was gone before.
			lost := addInnerWorktree(t, fx, created.Path, "lost", "")
			ownCommit(t, lost)
			mustDo(t, os.RemoveAll(lost))
			wtWrite(t, filepath.Join(created.Path, "README.md"), "edited\n")
			wtWrite(t, filepath.Join(inner, "README.md"), "edited too\n")
			return fx, created.Path, fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo")))
		}},
		cutOffCase{"clean, with a worktree in it, and commits of both that got a branch", func(t *testing.T) (wtFixture, string, worktreeRemoveRequest) {
			fx, created, inner := innerFixture(t, "")
			for _, dir := range []string{created.Path, inner} {
				wtMustGit(t, dir, "checkout", "-q", "--detach")
				ownCommit(t, dir)
				ownRef(t, dir, "only a ref has it")
			}
			return fx, created.Path, fx.removeReq(fx.wtPath("demo"))
		}},
	)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			isolateTrashRoots(t)
			isolateTrashRecords(t)
			fx, path, req := c.make(t)
			_, record := cutOffRemoval(t, fx, path, req)
			refs := snapshotRefsOf(t, fx)

			reapWorktreeTrash(fx.Root)

			if left := trashEntryNames(t, fx.Root); len(left) != 0 {
				t.Fatalf("the trash still holds %v", left)
			}
			if _, err := os.Lstat(record); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("its git record is still there (%v)", err)
			}
			res := mustRemove(t, req)
			assertRemoved(t, res, path)
			if len(res.HeldEntries) != 0 {
				t.Errorf("held = %v, want none", res.HeldEntries)
			}
			if !req.SnapshotUncommitted {
				return
			}
			assertSnapshotted(t, fx, res, path)
			if now := snapshotRefsOf(t, fx); len(now) != 1 || len(refs) != 1 || now[0] != refs[0] {
				t.Errorf("refs = %v, and %v before the start, want the one the removal made", now, refs)
			}
		})
	}
}

// lateWrites is what can come into a folder, or only into git's record of it, after the move.
// Each returns a file of the folder, and the commit it made.
var lateWrites = map[string]func(t *testing.T, fx wtFixture, entry string) (file, commit string){
	"a new file": func(t *testing.T, _ wtFixture, entry string) (string, string) {
		wtWrite(t, filepath.Join(entry, "late.txt"), "late\n")
		return "late.txt", ""
	},
	"a file that was listed before": func(t *testing.T, _ wtFixture, entry string) (string, string) {
		wtWrite(t, filepath.Join(entry, "new", "note.txt"), "b note\n")
		return "new/note.txt", ""
	},
	"a declared file": func(t *testing.T, _ wtFixture, entry string) (string, string) {
		wtWrite(t, filepath.Join(entry, ".env"), "TOKEN=late\n")
		return ".env", ""
	},
	"a commit": func(t *testing.T, _ wtFixture, entry string) (string, string) {
		return "README.md", ownCommit(t, entry)
	},
	// A confirmed delete leaves a commit alone that its branch keeps.
	"a commit on no branch": func(t *testing.T, _ wtFixture, entry string) (string, string) {
		wtMustGit(t, entry, "checkout", "-q", "--detach")
		return "README.md", ownCommit(t, entry)
	},
	"a commit under a ref of its own": func(t *testing.T, _ wtFixture, entry string) (string, string) {
		return "README.md", ownRef(t, entry, "late")
	},
	"an edit that git was told to hide": func(t *testing.T, _ wtFixture, entry string) (string, string) {
		wtMustGit(t, entry, "update-index", "--assume-unchanged", "README.md")
		wtWrite(t, filepath.Join(entry, "README.md"), "hidden\n")
		return "README.md", ""
	},
	"a repository over its files": func(t *testing.T, _ wtFixture, entry string) (string, string) {
		ownRepository(t, filepath.Join(entry, "lib"), false)
		return "lib/.git/HEAD", ""
	},
	"no saved copy any more": func(t *testing.T, fx wtFixture, _ string) (string, string) {
		wtMustGit(t, fx.MainRepo, "update-ref", "-d", nonEmptyLines(wtMustGit(t, fx.MainRepo, "for-each-ref", "--format=%(refname)", "refs/aix/"))[0])
		return "new/note.txt", ""
	},
}

// What came after the move is found by that check as well, and the folder is kept for its
// owner. A commit that no branch has gets one with the next removal.
func TestARemovalThatWasCutOffKeepsALateWrite(t *testing.T) {
	cases := cutOffCases()
	snapshot, discard, deleted, clean := cases[0], cases[1], cases[2], cases[3]
	for _, c := range []struct {
		cutOffCase
		write string
	}{
		{snapshot, "a new file"}, {snapshot, "a file that was listed before"}, {snapshot, "a commit"}, {snapshot, "no saved copy any more"},
		{discard, "a new file"}, {discard, "a file that was listed before"}, {discard, "a commit"},
		{declaredCutOff, "a declared file"}, {deleted, "a commit on no branch"}, {deleted, "a commit under a ref of its own"},
		{clean, "a new file"}, {clean, "a commit on no branch"}, {clean, "a commit under a ref of its own"},
		{clean, "an edit that git was told to hide"}, {clean, "a repository over its files"},
	} {
		t.Run(c.name+"/"+c.write, func(t *testing.T) {
			isolateTrashRoots(t)
			isolateTrashRecords(t)
			fx, path, req := c.make(t)
			entry, _ := cutOffRemoval(t, fx, path, req)
			file, commit := lateWrites[c.write](t, fx, entry)

			reapWorktreeTrash(fx.Root)

			held := entry + trashHeldSuffix
			if _, err := os.Stat(filepath.Join(held, filepath.FromSlash(file))); err != nil {
				t.Fatalf("the folder was not kept with %s: %v (the trash holds %v)", file, err, trashEntryNames(t, fx.Root))
			}
			if res := mustRemove(t, req); len(res.HeldEntries) != 1 || res.HeldEntries[0] != held {
				t.Errorf("held = %v, want %s", res.HeldEntries, held)
			}
			if commit != "" && !req.DiscardChanges && wtMustGit(t, fx.MainRepo, "for-each-ref", "--contains", commit, "refs/heads") == "" {
				t.Errorf("no branch has the commit %s", commit)
			}
		})
	}
}

// One in a worktree inside keeps the folder too, and git's record of that worktree still
// names it.
func TestARemovalThatWasCutOffKeepsALateCommitOfAWorktreeInside(t *testing.T) {
	for write, ref := range map[string]string{"a commit on no branch": "HEAD", "a commit under a ref of its own": "refs/worktree/keep"} {
		t.Run(write, func(t *testing.T) {
			isolateTrashRecords(t)
			fx, created, _ := innerFixture(t, "helper")
			req := fx.removeReq(fx.wtPath("demo"))
			entry, _ := cutOffRemoval(t, fx, created.Path, req)
			_, commit := lateWrites[write](t, fx, filepath.Join(entry, ".claude", "worktrees", "helper"))

			reapWorktreeTrash(fx.Root)

			held := entry + trashHeldSuffix
			if res := mustRemove(t, req); len(res.HeldEntries) != 1 || res.HeldEntries[0] != held {
				t.Fatalf("held = %v, want %s (the trash holds %v)", res.HeldEntries, held, trashEntryNames(t, fx.Root))
			}
			reapWorktreeTrash(fx.Root)
			if got := wtMustGit(t, fx.MainRepo, "rev-parse", "worktrees/helper/"+ref); got != commit {
				t.Errorf("%s of the worktree inside is at %s, want %s", ref, got, commit)
			}
		})
	}
}

// A worktree that somebody made in the folder right before the move is new to the next
// start, whatever the removal noted: the folder is kept with the git state of both.
func TestARemovalThatWasCutOffKeepsAWorktreeMadeInside(t *testing.T) {
	for kind, request := range unseenKinds {
		t.Run(kind, func(t *testing.T) {
			isolateTrashRoots(t)
			isolateTrashRecords(t)
			fx, created := busyFixture(t, "feature/cut-off")
			ignoredPlace(t, fx)
			req := request(t, fx, created.Path)
			rename, made := trashRename, false
			setForTest(t, &trashRename, func(root, from, to string) error {
				if !made {
					made = true
					wtWrite(t, filepath.Join(addInnerWorktree(t, fx, created.Path, "late", "late"), "mine.txt"), "mine\n")
				}
				return rename(root, from, to)
			})
			entry, _ := cutOffRemoval(t, fx, created.Path, req)

			reapWorktreeTrash(fx.Root)

			held := entry + trashHeldSuffix
			late := filepath.Join(held, ".claude", "worktrees", "late")
			if raw, err := os.ReadFile(filepath.Join(late, "mine.txt")); err != nil || string(raw) != "mine\n" {
				t.Fatalf("the folder was not kept: %q, %v (the trash holds %v)", raw, err, trashEntryNames(t, fx.Root))
			}
			for _, dir := range []string{held, late} {
				if _, err := os.Lstat(filepath.Join(dir, ".git")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the .git of %s still leads to a record: %v", dir, err)
				}
				if _, err := os.Lstat(filepath.Join(dir, trashKeptGitDir, "HEAD")); err != nil {
					t.Errorf("the git state of %s was not kept: %v", dir, err)
				}
			}
			if res := mustRemove(t, req); len(res.HeldEntries) != 1 || res.HeldEntries[0] != held {
				t.Errorf("held = %v, want %s", res.HeldEntries, held)
			}
		})
	}
}

// Nothing is left behind in the record of a folder that stays where it is.
func TestAFolderThatStaysIsNotExpectedInTheTrash(t *testing.T) {
	noted := func(t *testing.T, record string) {
		t.Helper()
		for _, name := range []string{trashExpectFile, trashExpectIndex} {
			if _, err := os.Lstat(filepath.Join(record, name)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s is in the record of a folder that stayed (%v)", name, err)
			}
		}
	}
	cases := cutOffCases()
	for _, c := range []cutOffCase{cases[0], cases[1], cases[3]} { // a confirmed delete takes a late file too
		t.Run(c.name, func(t *testing.T) {
			fx, path, req := c.make(t)
			record := adminDirOf(t, fx, path)
			t.Run("the move is refused", func(t *testing.T) {
				var errno error = syscall.EBUSY
				if runtime.GOOS == "windows" {
					errno = syscall.Errno(32) // ERROR_SHARING_VIOLATION
				}
				stubTrashRenamePause(t)
				stubTrashRename(t, func(from, to string) error {
					if _, err := os.Lstat(filepath.Join(record, trashExpectFile)); err != nil {
						t.Errorf("premise: nothing was noted before the move: %v", err)
					}
					return &os.LinkError{Op: "rename", Old: from, New: to, Err: errno}
				})
				assertRemoveBusy(t, mustRemove(t, req), worktreeBusyRenameDenied)
				noted(t, record)
			})
			t.Run("it is put back", func(t *testing.T) {
				onTrashRename(t, func(entry string) { wtWrite(t, filepath.Join(entry, "late.txt"), "late\n") })
				if res := mustRemove(t, req); res.Removed {
					t.Fatalf("res = %+v, want the folder back", res)
				}
				assertStillRegistered(t, fx, path)
				noted(t, record)
			})
		})
	}
}

// A note that is damaged, or about another entry, says nothing: the folder is compared
// with its commit.
func TestADamagedNoteOfWhatTheTrashMustMatchIsNotUsed(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, record string){
		"cut short": func(t *testing.T, record string) { wtWrite(t, filepath.Join(record, trashExpectFile), `{"entry":"`) },
		"about another entry": func(t *testing.T, record string) {
			note := filepath.Join(record, trashExpectFile)
			raw, err := os.ReadFile(note)
			if err != nil {
				t.Fatal(err)
			}
			wtWrite(t, note, strings.Replace(string(raw), `{"entry":"`, `{"entry":"0`, 1))
		},
		"without index": func(t *testing.T, record string) {
			if err := os.Remove(filepath.Join(record, trashExpectIndex)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			isolateTrashRoots(t)
			isolateTrashRecords(t)
			fx, path, req := cutOffCases()[0].make(t)
			entry, record := cutOffRemoval(t, fx, path, req)
			damage(t, record)
			reapWorktreeTrash(fx.Root)
			if _, err := os.Stat(entry + trashHeldSuffix); err != nil {
				t.Errorf("the folder was not kept: %v", err)
			}
		})
	}
}

// An older version of the app noted nothing, nor does one whose disk is full. What no status
// shows then keeps the folder, because nothing says that the removal had seen it.
func TestAFolderWithoutANoteIsKeptForWhatItsStatusLeavesOut(t *testing.T) {
	inner := func(t *testing.T, fx wtFixture, path string) { addInnerWorktree(t, fx, path, "helper", "helper") }
	late := func(write string) func(t *testing.T, fx wtFixture, entry string) {
		return func(t *testing.T, fx wtFixture, entry string) { lateWrites[write](t, fx, entry) }
	}
	for name, tc := range map[string]struct {
		before, since func(t *testing.T, fx wtFixture, dir string)
		goes          bool
	}{
		"nothing":                      {goes: true},
		"a commit that its branch has": {goes: true, since: late("a commit")},
		"a commit that got a branch":   {goes: true, before: late("a commit on no branch")},
		"a commit on no branch":        {since: late("a commit on no branch")},
		"a ref of its own":             {before: late("a commit under a ref of its own")},
		"edits that were set aside": {since: func(t *testing.T, _ wtFixture, entry string) {
			wtWrite(t, filepath.Join(entry, "README.md"), "edited\n")
			wtMustGit(t, entry, "update-ref", "MERGE_AUTOSTASH", wtMustGit(t, entry, "stash", "create"))
			wtMustGit(t, entry, "checkout", "-q", "--", "README.md")
		}},
		"a hidden edit":               {since: late("an edit that git was told to hide")},
		"a repository over its files": {since: late("a repository over its files")},
		"a worktree inside":           {before: inner},
	} {
		t.Run(name, func(t *testing.T) {
			isolateTrashRoots(t)
			isolateTrashRecords(t)
			fx, path, req := cutOffCases()[3].make(t)
			if tc.before != nil {
				tc.before(t, fx, path)
			}
			entry, record := cutOffRemoval(t, fx, path, req)
			for _, note := range []string{trashExpectFile, innerListFile} {
				mustDo(t, os.RemoveAll(filepath.Join(record, note)))
			}
			if tc.since != nil {
				tc.since(t, fx, entry)
			}

			reapWorktreeTrash(fx.Root)

			left := trashEntryNames(t, fx.Root)
			if tc.goes && len(left) != 0 {
				t.Fatalf("the trash still holds %v", left)
			}
			if !tc.goes && (len(left) != 1 || left[0] != filepath.Base(entry)+trashHeldSuffix) {
				t.Fatalf("the trash holds %v, want the folder kept", left)
			}
		})
	}
}

// A check whose git could not be started decides nothing: the folder waits for the next
// one.
func TestARemovalThatWasCutOffWaitsForGit(t *testing.T) {
	isolateTrashRoots(t)
	isolateTrashRecords(t)
	fx, path, req := cutOffCases()[0].make(t)
	entry, _ := cutOffRemoval(t, fx, path, req)

	broken := true
	stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
		if broken && slices.Contains(args, "write-tree") {
			defer breakGit(t)()
		}
		return run()
	})
	reapWorktreeTrash(fx.Root)
	if got := onlyTrashEntry(t, fx.Root); got != entry {
		t.Fatalf("the trash holds %s, want %s left for a later sweep", got, entry)
	}
	broken = false
	reapWorktreeTrash(fx.Root)
	if left := trashEntryNames(t, fx.Root); len(left) != 0 {
		t.Errorf("the trash still holds %v", left)
	}
}

// A worktree that was never finished can be saved or given up as well. The next start goes
// by what the removal noted, not by what such a folder holds at most.
func TestARemovalOfAnUnfinishedFolderThatWasCutOffIsFinished(t *testing.T) {
	for _, c := range []struct {
		kind      string
		restoring bool
		late      bool
	}{
		{kind: "snapshot"},
		{kind: "confirmed delete"},
		{kind: "reviewed discard"},
		{kind: "reviewed discard", restoring: true},
		{kind: "snapshot", late: true},
	} {
		t.Run(fmt.Sprintf("%s, restoring %v, late write %v", c.kind, c.restoring, c.late), func(t *testing.T) {
			isolateTrashRoots(t)
			isolateTrashRecords(t)
			fx, created := busyFixture(t, "feature/cut-off")
			wtWrite(t, filepath.Join(created.Path, "mine.txt"), "mine\n")
			wt, err := resolveWorktreePath(fx.Root, fx.wtPath("demo"))
			mustDo(t, err)
			mark := worktreeMark{Since: time.Now().Add(-time.Hour), Commit: wtMustGit(t, created.Path, "rev-parse", "HEAD")}
			if c.restoring {
				mark.Restoring = mark.Commit
			}
			mustDo(t, writeWorktreeMark(wt, makingMarkSuffix, mark))
			req := unseenKinds[c.kind](t, fx, created.Path)
			entry, _ := cutOffRemoval(t, fx, created.Path, req)
			if c.late {
				wtWrite(t, filepath.Join(entry, "late.txt"), "late\n")
			}

			reapWorktreeTrash(fx.Root)

			left := trashEntryNames(t, fx.Root)
			if c.late {
				if len(left) != 1 || !strings.HasSuffix(left[0], trashHeldSuffix) {
					t.Fatalf("the trash holds %v, want the folder with the late file kept", left)
				}
				return
			}
			if len(left) != 0 {
				t.Fatalf("the trash still holds %v", left)
			}
			if res := mustRemove(t, req); !res.Removed || len(res.HeldEntries) != 0 {
				t.Fatalf("res = %+v, want removed and nothing held", res)
			}
		})
	}
}
