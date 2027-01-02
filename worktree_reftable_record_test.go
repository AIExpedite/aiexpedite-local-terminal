// File: worktree_reftable_record_test.go
// -----------------------------------------------------------------------------
// git's record of a finished worktree whose folder is gone, in a repository that keeps
// its refs in reftable.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func refTableFixture(t *testing.T) wtFixture {
	t.Helper()
	fx := newWorktreeFixture(t)
	inRefTables(t, fx)
	return fx
}

// The record is cleared, and the worktree made again on its branch, unless something is
// found in it only. The refusal says what that is.
func TestARefTableRecordIsClearedUnlessItHoldsWork(t *testing.T) {
	damage := func(t *testing.T, admin string, tables func(t *testing.T, dir, name string)) {
		dir := filepath.Join(admin, "reftable")
		names, err := os.ReadDir(dir)
		mustDo(t, err)
		for _, n := range names {
			tables(t, dir, n.Name())
		}
	}
	commitREADME := func(t *testing.T, path, body string) string {
		wtWrite(t, filepath.Join(path, "README.md"), body)
		wtMustGit(t, path, "commit", "-q", "-am", body)
		return wtMustGit(t, path, "rev-parse", "HEAD")
	}
	for _, tc := range []struct {
		name string
		// before works in the worktree, and after on its record once the folder is gone.
		before func(t *testing.T, path string)
		after  func(t *testing.T, admin string)
		// want is what the refusal says is in it, "" when the record is cleared.
		want string
	}{
		{name: "on its branch"},
		{name: "on its branch after a reset and a merge", before: func(t *testing.T, path string) {
			wtMustGit(t, path, "reset", "-q", "--hard", "HEAD~1") // git keeps ORIG_HEAD in the tables too
			wtMustGit(t, path, "merge", "-q", "ORIG_HEAD")
		}},
		{name: "detached at a commit that the remote has", before: func(t *testing.T, path string) {
			wtMustGit(t, path, "checkout", "-q", "--detach", "origin/main")
		}},
		{name: "detached at a commit that a tag names", before: func(t *testing.T, path string) {
			wtMustGit(t, path, "checkout", "-q", "--detach")
			commitIn(t, path, "tagged.txt")
			wtMustGit(t, path, "tag", "kept")
		}},
		{name: "detached at its own commit", before: func(t *testing.T, path string) {
			wtMustGit(t, path, "checkout", "-q", "--detach")
			commitIn(t, path, "own.txt")
		}, want: "its HEAD is detached at"},
		{name: "a ref of its own", before: func(t *testing.T, path string) {
			wtMustGit(t, path, "update-ref", "refs/worktree/keep", "HEAD")
		}, want: "refs/worktree/keep"},
		{name: "a bisect", before: func(t *testing.T, path string) {
			wtMustGit(t, path, "bisect", "start")
			wtMustGit(t, path, "bisect", "bad")
		}, want: "a stopped git operation"},
		{name: "what a bisect left in the tables", before: func(t *testing.T, path string) {
			wtMustGit(t, path, "bisect", "start")
			wtMustGit(t, path, "bisect", "bad")
		}, after: func(t *testing.T, admin string) {
			mustDo(t, os.Remove(filepath.Join(admin, "BISECT_START")))
		}, want: "refs/bisect/bad"},
		{name: "a stopped cherry-pick", before: func(t *testing.T, path string) {
			picked := commitREADME(t, path, "one\n")
			wtMustGit(t, path, "reset", "-q", "--hard", "HEAD~1")
			commitREADME(t, path, "two\n")
			if _, err := personsGit(path, "cherry-pick", picked); err == nil {
				t.Fatal("premise: the cherry-pick stops at a conflict")
			}
		}, want: "CHERRY_PICK_HEAD"},
		{name: "a staged file", before: func(t *testing.T, path string) {
			wtWrite(t, filepath.Join(path, "staged.txt"), "staged\n")
			wtMustGit(t, path, "add", "staged.txt")
		}, want: "staged changes"},
		{name: "an empty list of tables", after: func(t *testing.T, admin string) {
			wtWrite(t, filepath.Join(admin, "reftable", "tables.list"), "")
		}, want: "git cannot read the refs of its own"},
		{name: "a damaged table", after: func(t *testing.T, admin string) {
			damage(t, admin, func(t *testing.T, dir, name string) {
				if name != "tables.list" {
					mustDo(t, os.Chmod(filepath.Join(dir, name), 0o600))
					wtWrite(t, filepath.Join(dir, name), "damaged\n")
				}
			})
		}, want: "git cannot read the refs of its own"},
		{name: "a table that is gone", after: func(t *testing.T, admin string) {
			damage(t, admin, func(t *testing.T, dir, name string) {
				if name != "tables.list" {
					mustDo(t, os.Remove(filepath.Join(dir, name)))
				}
			})
		}, want: "git cannot read the refs of its own"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := refTableFixture(t)
			req := fx.ensureReq("feature/in-tables")
			created, err := ensureWorktree(context.Background(), req)
			mustDo(t, err)
			admin := adminDirOf(t, fx, created.Path)
			commitIn(t, created.Path, "work.txt")
			if tc.before != nil {
				tc.before(t, created.Path)
			}
			tip := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/feature/in-tables")
			mustDo(t, os.RemoveAll(created.Path))
			if tc.after != nil {
				tc.after(t, admin)
			}

			again, err := ensureWorktree(context.Background(), req)
			if tc.want != "" {
				assertStaleRecordKeepsWorkRefusal(t, err, admin)
				if !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("the refusal does not say what is in the record (%s): %v", tc.want, err)
				}
				return
			}
			mustDo(t, err)
			if !again.Created || again.Branch != "feature/in-tables" || again.Head != tip {
				t.Fatalf("res = %+v, want it made again on its branch at %s", again, tip)
			}
			if dirty := wtMustGit(t, again.Path, "status", "--porcelain"); dirty != "" {
				t.Fatalf("the new worktree is not clean:\n%s", dirty)
			}
		})
	}
}

// A branch that only such a record still holds is free for the feature's next folder.
func TestARefTableRecordFreesItsBranch(t *testing.T) {
	for _, held := range []bool{false, true} {
		fx := refTableFixture(t)
		old, admin := fx.vanishedHolder(t, "feature/moved")
		if held {
			wtMustGit(t, fx.MainRepo, "--git-dir="+admin, "update-ref", "refs/worktree/keep", "refs/heads/feature/moved")
		}
		res, err := ensureWorktree(context.Background(), fx.featureReq(wtTestNewFeatureFolder, "feature/moved"))
		if held {
			assertBranchHeldRefusal(t, err, admin)
			if !strings.Contains(err.Error(), "refs/worktree/keep") {
				t.Fatalf("the refusal does not name the ref: %v", err)
			}
			continue
		}
		mustDo(t, err)
		if !res.Created || res.Branch != "feature/moved" {
			t.Fatalf("res = %+v, want it made on feature/moved", res)
		}
		if admin, err := findAdminDirForPath(fx.MainRepo, old); err != nil || admin != "" {
			t.Fatalf("the record of %s is still there: %q, %v", old, admin, err)
		}
	}
}

// The record of a helper's worktree whose folder is gone goes with the folder it was in,
// and one that holds a commit of its own stays.
func TestRefTableRecordsOfWorktreesInsideThatAreGone(t *testing.T) {
	isolateTrashRoots(t)
	fx := refTableFixture(t)
	created, err := ensureWorktree(context.Background(), fx.ensureReq("feature/outer"))
	mustDo(t, err)
	ignoredPlace(t, fx)
	helper := addInnerWorktree(t, fx, created.Path, "helper", "helper")
	lost := addInnerWorktree(t, fx, created.Path, "lost", "")
	ownCommit(t, lost)
	helperRecord, lostRecord := adminDirOf(t, fx, helper), adminDirOf(t, fx, lost)
	for _, dir := range []string{helper, lost} {
		mustDo(t, os.RemoveAll(dir))
	}
	assertRemoved(t, mustRemove(t, fx.removeReq(fx.wtPath("demo"))), created.Path)
	if _, err := os.Lstat(helperRecord); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the record of the helper's worktree is still there (%v)", err)
	}
	if _, err := os.Lstat(lostRecord); err != nil {
		t.Errorf("the record that holds a commit is gone: %v", err)
	}
}
