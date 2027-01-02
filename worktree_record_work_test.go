package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func assertRecordGone(t *testing.T, fx wtFixture, res worktreeRemoveResult, record string) {
	t.Helper()
	if !res.Removed || !res.AdminDirRemoved || res.Kept || res.Busy {
		t.Fatalf("res = %+v, want the record removed", res)
	}
	if _, err := os.Lstat(record); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the record %s is still there: %v", record, err)
	}
}

// assertRecordKept is for the folder that is gone: both ways on are named, and the record
// is as it was.
func assertRecordKept(t *testing.T, fx wtFixture, res worktreeRemoveResult, reason, code, record string, before map[string]string) {
	t.Helper()
	if res.Removed || !res.Kept || res.KeptReason != reason || res.KeptCode != code {
		t.Fatalf("res = %+v, want kept with %q / %q", res, reason, code)
	}
	assertSameTree(t, record, before, treeOf(t, record))
	for _, want := range []string{"is not on this computer any more", "git worktree repair <its new place> in " + fx.MainRepo,
		"run git worktree prune in " + fx.MainRepo, "choose Check again"} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("the detail does not say %q: %s", want, res.Detail)
		}
	}
}

// A submodule's own commits are in the record, whether its folder was moved or deleted.
func TestTheRecordOfAMovedFolderKeepsItsSubmodulesCommit(t *testing.T) {
	for _, way := range []string{"repaired", "not needed"} {
		t.Run(way, func(t *testing.T) {
			sw := newSubmoduleWorktree(t, "feature/moved-sub")
			commit := sw.commitInSubmodule(t, "sub-work.txt")
			record := adminDirOf(t, sw.fx, sw.path)
			moved := filepath.Join(sw.fx.Base, "moved")
			mustDo(t, os.Rename(sw.path, moved))
			before := treeOf(t, record)
			all := sw.fx.removeReq(sw.fx.wtPath("demo"))
			all.DiscardChanges = true
			for _, req := range []worktreeRemoveRequest{sw.fx.removeReq(sw.fx.wtPath("demo")), sw.fx.snapshotReq(), all} {
				res := mustRemove(t, req)
				assertRecordKept(t, sw.fx, res, keptReasonUnpushedWork, keptCodeSubmoduleWork, record, before)
				if !strings.Contains(res.Detail, "submodule sub has commits on no remote ("+shortCommit(commit)+")") {
					t.Errorf("the detail names no commit: %s", res.Detail)
				}
			}
			if got := wtMustGit(t, record, "--git-dir="+filepath.Join(record, "modules", "sub"), "--work-tree="+record, "cat-file", "-t", commit); got != "commit" {
				t.Fatalf("the submodule's commit reads as %q", got)
			}
			if way == "repaired" {
				wtMustGit(t, sw.fx.MainRepo, "worktree", "repair", moved)
				if _, err := wtAdminDir(context.Background(), sw.fx.MainRepo, moved); err != nil {
					t.Errorf("git does not know the moved folder after the repair: %v", err)
				}
				wtMustGit(t, moved, "status", "--ignore-submodules=all")
			} else {
				wtMustGit(t, sw.fx.MainRepo, "worktree", "prune")
			}
			if res := mustRemove(t, sw.fx.removeReq(sw.fx.wtPath("demo"))); !res.Removed {
				t.Fatalf("res = %+v, want Check again to end it", res)
			}
		})
	}
}

// So is what was staged in it, and what a stopped operation there set aside.
func TestTheRecordOfAGoneFolderKeepsItsSubmodulesEdits(t *testing.T) {
	for name, tc := range map[string]struct {
		work func(t *testing.T, sub string)
		says string
	}{
		"staged": {func(t *testing.T, sub string) {
			wtWrite(t, filepath.Join(sub, "new.txt"), "staged\n")
			wtMustGit(t, sub, "add", "new.txt")
		}, "files that were staged in submodule sub and not committed"},
		"set aside": {func(t *testing.T, sub string) {
			tracked := nonEmptyLines(wtMustGit(t, sub, "ls-files"))[0]
			wtWrite(t, filepath.Join(sub, tracked), "mine\n")
			stash := wtMustGit(t, sub, "stash", "create")
			wtWrite(t, filepath.Join(wtMustGit(t, sub, "rev-parse", "--absolute-git-dir"), "MERGE_AUTOSTASH"), stash+"\n")
		}, "a git operation in submodule sub that nobody finished"},
	} {
		t.Run(name, func(t *testing.T) {
			sw := newSubmoduleWorktree(t, "feature/gone-sub-edits")
			record := adminDirOf(t, sw.fx, sw.path)
			tc.work(t, sw.sub)
			_, err := linkSafeRemoveAll(sw.path)
			mustDo(t, err)
			before := treeOf(t, record)
			res := mustRemove(t, sw.fx.removeReq(sw.fx.wtPath("demo")))
			assertRecordKept(t, sw.fx, res, keptReasonUncommittedWork, keptCodeSubmoduleWork, record, before)
			if !strings.Contains(res.Detail, tc.says) {
				t.Errorf("the detail does not say %q: %s", tc.says, res.Detail)
			}
			all := sw.fx.removeReq(sw.fx.wtPath("demo"))
			all.DiscardChanges = true
			assertRecordGone(t, sw.fx, mustRemove(t, all), record)
		})
	}
}

func TestTheRecordOfAGoneFolderWithAPushedSubmoduleGoes(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/gone-sub")
	record := adminDirOf(t, sw.fx, sw.path)
	_, err := linkSafeRemoveAll(sw.path)
	mustDo(t, err)
	res := mustRemove(t, sw.fx.removeReq(sw.fx.wtPath("demo")))
	assertRecordGone(t, sw.fx, res, record)
	if res.SnapshotRef != "" || res.RescueOutcome != "" {
		t.Errorf("res = %+v, want nothing saved", res)
	}
}

// stagedOnly is a worktree that is gone, with a version of README.md that was only ever
// staged.
func stagedOnly(t *testing.T) (fx wtFixture, record, head, tree string) {
	t.Helper()
	fx, path := snapshotFixture(t, "feature/staged-only", nil, nil)
	record, head = adminDirOf(t, fx, path), wtMustGit(t, path, "rev-parse", "HEAD")
	wtWrite(t, filepath.Join(path, "README.md"), "staged\n")
	wtWrite(t, filepath.Join(path, "new.txt"), "staged too\n")
	wtMustGit(t, path, "add", "-A")
	tree = wtMustGit(t, path, "write-tree")
	wtWrite(t, filepath.Join(path, "README.md"), "on disk\n")
	_, err := linkSafeRemoveAll(path)
	mustDo(t, err)
	return fx, record, head, tree
}

func TestWhatWasStagedInAGoneFolderIsSaved(t *testing.T) {
	for name, snapshot := range map[string]bool{"removal": false, "snapshot": true} {
		t.Run(name, func(t *testing.T) {
			fx, record, head, tree := stagedOnly(t)
			req := fx.snapshotReq()
			req.SnapshotUncommitted = snapshot
			res := mustRemove(t, req)
			assertRecordGone(t, fx, res, record)
			if !res.Staged || res.Recovered || res.NoSnapshotFound || *res.SnapshotPathCount != 2 ||
				!slices.Equal(res.SnapshotPaths, []string{"README.md", "new.txt"}) {
				t.Errorf("res = %+v, want the two staged files reported", res)
			}
			git := func(rev string) string { t.Helper(); return wtMustGit(t, fx.MainRepo, "rev-parse", rev) }
			if git(res.SnapshotRef) != res.SnapshotCommit {
				t.Errorf("%s is not at %s", res.SnapshotRef, res.SnapshotCommit)
			}
			// As the restore reads it: HEAD, what was staged, and the files.
			for rev, want := range map[string]string{"^1": head, "^2^{tree}": tree, "^2^1": head, "^{tree}": tree} {
				if got := git(res.SnapshotRef + rev); got != want {
					t.Errorf("%s%s = %s, want %s", res.SnapshotRef, rev, got, want)
				}
			}
			assertNoSnapshotLeftovers(t)
			if !snapshot {
				return
			}
			again := mustRemove(t, req) // its answer was lost
			if !again.Removed || !again.Recovered || again.SnapshotRef != res.SnapshotRef {
				t.Errorf("again = %+v, want %s found", again, res.SnapshotRef)
			}
		})
	}
}

// A removal took the snapshot and moved the folder, and its answer and its record's end
// were lost.
func TestWhatASnapshotHasIsNotSavedAgain(t *testing.T) {
	for name, snapshot := range map[string]bool{"removal": false, "snapshot": true} {
		t.Run(name, func(t *testing.T) {
			fx, path := snapshotFixture(t, "feature/saved-before", nil, nil)
			record := adminDirOf(t, fx, path)
			wtWrite(t, filepath.Join(path, "README.md"), "staged\n")
			wtMustGit(t, path, "add", "-A")
			wtWrite(t, filepath.Join(path, "README.md"), "on disk\n")
			worktreeRemoveBeforeRecordRemoval = func(string) { panic(crashStandIn{}) }
			t.Cleanup(func() { worktreeRemoveBeforeRecordRemoval = func(string) {} })
			func() {
				defer func() { _ = recover() }()
				_, _ = removeWorktree(context.Background(), fx.snapshotReq())
				t.Error("premise: the removal ran past the crash")
			}()
			worktreeRemoveBeforeRecordRemoval = func(string) {}
			refs := snapshotRefsOf(t, fx)
			if len(refs) != 1 {
				t.Fatalf("premise: snapshots = %v", refs)
			}
			req := fx.snapshotReq()
			req.SnapshotUncommitted = snapshot
			res := mustRemove(t, req)
			assertRecordGone(t, fx, res, record)
			if after := snapshotRefsOf(t, fx); !slices.Equal(after, refs) {
				t.Errorf("snapshots = %v, want %v and no second", after, refs)
			}
			if res.SnapshotRef+" "+res.SnapshotCommit != refs[0] || !res.Recovered || !res.Staged {
				t.Errorf("res = %+v, want %s reported", res, refs[0])
			}
		})
	}
}

// A copy of the same files that was made at another commit cannot be put back at this one,
// so these get a copy of their own.
func TestWhatASnapshotOfAnotherCommitHasIsSavedAgain(t *testing.T) {
	stage := func(dir string) {
		wtWrite(t, filepath.Join(dir, "README.md"), "staged\n")
		wtMustGit(t, dir, "add", "-A")
	}
	fx, path, first := parked(t, nil, nil, stage)
	fx.freshWorktree(t, path)
	record, head := adminDirOf(t, fx, path), ownCommit(t, path)
	stage(path)
	_, err := linkSafeRemoveAll(path)
	mustDo(t, err)

	saved := mustRemove(t, fx.removeReq(fx.wtPath("demo")))

	assertRecordGone(t, fx, saved, record)
	if saved.Recovered || !saved.Staged || saved.SnapshotRef == first.SnapshotRef {
		t.Fatalf("res = %+v, want a copy beside %s", saved, first.SnapshotRef)
	}
	if at := wtMustGit(t, fx.MainRepo, "rev-parse", saved.SnapshotRef+"^1"); at != head {
		t.Errorf("the copy was made at %s, want %s", at, head)
	}
	res, err := ensureWorktree(context.Background(), fx.restoreSnapshotReq(saved))
	mustDo(t, err)
	assertRestored(t, res, saved, false)
}

// A confirmed delete gave up what was not committed.
func TestAConfirmedDeleteOfAGoneFolderSavesNoStagedFiles(t *testing.T) {
	fx, record, _, _ := stagedOnly(t)
	req := fx.removeReq(fx.wtPath("demo"))
	req.DiscardChanges = true
	assertRecordGone(t, fx, mustRemove(t, req), record)
	if refs := snapshotRefsOf(t, fx); len(refs) != 0 {
		t.Errorf("snapshots = %v, want none", refs)
	}
}

func TestWhatWasSetAsideInAGoneFolderIsSaved(t *testing.T) {
	setup := func(t *testing.T) (fx wtFixture, path, record, edits string) {
		fx, path = stoppedMergeWithAutostash(t, "feature/gone-autostash")
		record = adminDirOf(t, fx, path)
		edits, err := readAdminRecordFile(record, "MERGE_AUTOSTASH")
		mustDo(t, err)
		// The conflict is resolved, so all that is left is the edits and the staged files.
		wtWrite(t, filepath.Join(path, "README.md"), "demo\nboth\n")
		wtMustGit(t, path, "add", "-A")
		return fx, path, record, edits
	}
	reached := func(t *testing.T, fx wtFixture, edits string) {
		t.Helper()
		if got := wtMustGit(t, fx.MainRepo, "for-each-ref", "--contains", edits, "--format=%(refname)"); !strings.Contains(got, "refs/heads/aix/rescue/") {
			t.Errorf("no rescue branch reaches the edits %s: %q", edits, got)
		}
		if got := wtMustGit(t, fx.MainRepo, "show", edits+":other.txt"); got != "the person's edit" {
			t.Errorf("the edits hold %q", got)
		}
	}
	t.Run("gone", func(t *testing.T) {
		fx, path, record, edits := setup(t)
		_, err := linkSafeRemoveAll(path)
		mustDo(t, err)
		res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
		assertRecordGone(t, fx, res, record)
		reached(t, fx, edits)
		if res.RescueOutcome != rescueOutcomeBranchCreated || !res.Staged {
			t.Errorf("res = %+v, want the branch and the staged files reported", res)
		}
	})
	t.Run("not registered", func(t *testing.T) {
		fx, path, record, edits := setup(t)
		mustDo(t, os.Remove(filepath.Join(path, ".git")))
		res := mustRemove(t, fx.deleteFolderReq(fx.wtPath("demo")))
		assertDiscarded(t, fx, res, path, checkUnregisteredDiscarded)
		assertRecordGone(t, fx, res, record)
		reached(t, fx, edits)
		if got := wtMustGit(t, fx.MainRepo, "show", res.SnapshotRef+":README.md"); got != "demo\nboth" {
			t.Errorf("the snapshot of what was staged has %q", got)
		}
	})
}

func TestConflictsInAGoneFolderKeepItsRecord(t *testing.T) {
	fx := newWorktreeFixture(t)
	path := conflictedStashPop(t, fx, "feature/gone-conflict")
	record := adminDirOf(t, fx, path)
	_, err := linkSafeRemoveAll(path)
	mustDo(t, err)
	before := treeOf(t, record)
	res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
	assertRecordKept(t, fx, res, keptReasonUncommittedWork, keptCodeOperationInProgress, record, before)
	wtMustGit(t, fx.MainRepo, "worktree", "prune")
	if res := mustRemove(t, fx.removeReq(fx.wtPath("demo"))); !res.Removed {
		t.Fatalf("res = %+v, want Check again to end it", res)
	}
}

// What is staged on a branch that has no commit yet is compared with nothing, and all of it
// is saved.
func TestWhatWasStagedBeforeTheFirstCommitIsSaved(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/no-commit", nil, nil)
	record := adminDirOf(t, fx, path)
	wtMustGit(t, path, "checkout", "-q", "--orphan", "fresh")
	wtWrite(t, filepath.Join(path, "first.txt"), "first\n")
	wtMustGit(t, path, "add", "-A")
	_, err := linkSafeRemoveAll(path)
	mustDo(t, err)
	assertRecordGone(t, fx, mustRemove(t, fx.removeReq(fx.wtPath("demo"))), record)
	branches := rescueBranchesOf(t, fx)
	if len(branches) != 1 || wtMustGit(t, fx.MainRepo, "show", branches[0]+":first.txt") != "first" {
		t.Errorf("rescue branches = %v, want one with first.txt", branches)
	}
}

func TestAGoneFolderWhoseRecordCannotBeReadInTimeIsBusy(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/gone-slow")
	record := adminDirOf(t, sw.fx, sw.path)
	wtWrite(t, filepath.Join(sw.path, "new.txt"), "staged\n")
	wtMustGit(t, sw.path, "add", "new.txt")
	_, err := linkSafeRemoveAll(sw.path)
	mustDo(t, err)
	before := treeOf(t, record)
	wt, err := resolveWorktreePath(sw.fx.Root, sw.fx.wtPath("demo"))
	mustDo(t, err)
	ctx, cancel := context.WithCancel(inRepository(t, context.Background(), sw.fx.MainRepo))
	cancel()
	var res worktreeRemoveResult
	if _, kept := saveWorkOfGoneFolder(ctx, wt, sw.fx.MainRepo, record, sw.fx.removeReq(sw.fx.wtPath("demo")), &res); !kept {
		t.Fatal("the record may go although nothing was read")
	}
	assertRemoveBusy(t, res, worktreeBusyStatusTimeout)
	head := wtMustGit(t, sw.fx.MainRepo, "rev-parse", "feature/gone-slow")
	if _, err := (recordWork{mainRepo: sw.fx.MainRepo, adminDir: record, wt: wt, head: head}).saveStaged(ctx, "aix/rescue/x"); !wtGitTimedOut(err) {
		t.Errorf("err = %v, want a read that ran out of time", err)
	}
	assertSameTree(t, record, before, treeOf(t, record))
}
