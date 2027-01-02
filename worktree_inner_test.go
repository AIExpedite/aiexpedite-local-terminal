package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// ignoredPlace has every worktree of fx ignore `.claude/`, where the tests put the
// worktrees inside one.
func ignoredPlace(t *testing.T, fx wtFixture) {
	t.Helper()
	wtWrite(t, filepath.Join(fx.MainRepo, ".git", "info", "exclude"), ".claude/\n")
}

// innerFixture is a worktree with another one in it, on branch, or with a detached HEAD
// when that is "", where git ignores it.
func innerFixture(t *testing.T, branch string) (fx wtFixture, created worktreeEnsureResult, inner string) {
	t.Helper()
	isolateTrashRoots(t)
	fx, created = busyFixture(t, "feature/outer")
	ignoredPlace(t, fx)
	return fx, created, addInnerWorktree(t, fx, created.Path, "helper", branch)
}

func addInnerWorktree(t *testing.T, fx wtFixture, outer, name, branch string) string {
	t.Helper()
	dir := filepath.Join(outer, ".claude", "worktrees", name)
	if branch == "" {
		wtMustGit(t, fx.MainRepo, "worktree", "add", "-q", "--detach", dir)
	} else {
		wtMustGit(t, fx.MainRepo, "worktree", "add", "-q", "-b", branch, dir)
	}
	return dir
}

func ownCommit(t *testing.T, dir string) string {
	t.Helper()
	wtMustGit(t, dir, "commit", "-q", "--allow-empty", "-m", "only here")
	return wtMustGit(t, dir, "rev-parse", "HEAD")
}

// worktreesLeft is how many worktrees git knows beside the main one.
func worktreesLeft(t *testing.T, fx wtFixture) int {
	t.Helper()
	return strings.Count(wtMustGit(t, fx.MainRepo, "worktree", "list", "--porcelain"), "worktree ") - 1
}

func TestRemovalKeepsAFolderForAWorktreeInsideIt(t *testing.T) {
	for name, tc := range map[string]struct {
		work   func(t *testing.T, fx wtFixture, inner string)
		says   string
		always bool // a confirmed delete keeps the folder for it too
	}{
		"with a new file": {says: "with 1 uncommitted file(s)",
			work: func(t *testing.T, _ wtFixture, inner string) { wtWrite(t, filepath.Join(inner, "mine.txt"), "mine\n") }},
		"with an edit that git was told to hide": {says: "with 1 uncommitted file(s)",
			work: func(t *testing.T, _ wtFixture, inner string) {
				wtMustGit(t, inner, "update-index", "--assume-unchanged", "README.md")
				wtWrite(t, filepath.Join(inner, "README.md"), "mine\n")
			}},
		"in a stopped merge": {says: "merge", work: func(t *testing.T, _ wtFixture, inner string) {
			ownCommit(t, inner)
			wtMustGit(t, inner, "checkout", "-q", "-b", "other", "HEAD~1")
			commitIn(t, inner, "other.txt")
			wtMustGit(t, inner, "merge", "-q", "--no-commit", "--no-ff", "helper")
		}},
		"that somebody locked": {says: "my database", always: true,
			work: func(t *testing.T, fx wtFixture, inner string) { lockWorktree(t, fx, inner, "my database") }},
		"with a repository of its own over its files": {says: "a commit that only it holds", always: true,
			work: func(t *testing.T, _ wtFixture, inner string) {
				repositoryOverFiles(t, inner, false)
			}},
		"whose .git leads nowhere": {says: "could not be read", always: true,
			work: func(t *testing.T, fx wtFixture, inner string) { pointGitAt(t, inner, filepath.Join(fx.Base, "gone")) }},
	} {
		t.Run(name, func(t *testing.T) {
			fx, created, inner := innerFixture(t, "helper")
			tc.work(t, fx, inner)
			before := treeOf(t, created.Path)
			reqs := []worktreeRemoveRequest{fx.removeReq(fx.wtPath("demo")), fx.snapshotReq()}
			if tc.always {
				all := fx.removeReq(fx.wtPath("demo"))
				all.DiscardChanges = true
				reqs = append(reqs, all)
			}
			for _, req := range reqs {
				res := mustRemove(t, req)
				assertKept(t, res, keptReasonUncommittedWork, keptCodeNestedRepository, created.Path)
				if !strings.Contains(res.Detail, ".claude/worktrees/helper") || !strings.Contains(res.Detail, tc.says) ||
					!strings.Contains(res.Detail, "then choose Check again") {
					t.Errorf("the detail does not say which worktree, %q and what to do: %s", tc.says, res.Detail)
				}
			}
			assertSameTree(t, created.Path, before, treeOf(t, created.Path))
			if n := worktreesLeft(t, fx); n != 2 {
				t.Errorf("%d worktrees are registered, want both", n)
			}
		})
	}
}

func TestRemovalKeepsAFolderWithMoreWorktreesThanItChecks(t *testing.T) {
	fx, created, _ := innerFixture(t, "helper")
	setForTest(t, &maxInnerWorktrees, 1)
	addInnerWorktree(t, fx, created.Path, "second", "second")
	res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
	assertKept(t, res, keptReasonUncommittedWork, keptCodeNestedRepository, created.Path)
	if !strings.Contains(res.Detail, "2 other worktrees") {
		t.Errorf("detail = %s", res.Detail)
	}
}

// Nothing in it is lost, so it goes along, with its record: its branch can be checked out
// again, and has its commit.
func TestRemovalTakesAWorktreeWithNothingToLose(t *testing.T) {
	for _, kind := range []string{"removal", "snapshot", "confirmed delete", "reviewed discard"} {
		t.Run(kind, func(t *testing.T) {
			fx, created, inner := innerFixture(t, "helper")
			commit := ownCommit(t, inner)
			// A tool that has ended left this lock.
			lockWorktree(t, fx, inner, fmt.Sprintf("claude agent helper (pid %d)", endedPid))
			beside := filepath.Join(filepath.Dir(created.Path), filepath.Base(created.Path)+"-2")
			wtMustGit(t, fx.MainRepo, "worktree", "add", "-q", "--detach", beside)
			besideCommit := ownCommit(t, beside)
			// What is in a worktree inside that one goes the same way.
			deeper := filepath.Join(inner, ".claude", "deeper")
			wtMustGit(t, fx.MainRepo, "worktree", "add", "-q", "-b", "deeper", deeper)
			stranger := filepath.Join(fx.Base, "stranger")
			wtMustGit(t, fx.Base, "clone", "-q", fx.MainRepo, stranger)
			theirs := filepath.Join(created.Path, ".claude", "theirs")
			wtMustGit(t, stranger, "worktree", "add", "-q", "-b", "theirs", theirs)

			var res worktreeRemoveResult
			switch kind {
			case "removal":
				res = mustRemove(t, fx.removeReq(fx.wtPath("demo")))
			case "snapshot":
				wtWrite(t, filepath.Join(created.Path, "mine.txt"), "mine\n")
				res = mustRemove(t, fx.snapshotReq())
				assertSnapshotted(t, fx, res, created.Path)
			case "confirmed delete":
				wtWrite(t, filepath.Join(inner, "mine.txt"), "mine\n")
				req := fx.removeReq(fx.wtPath("demo"))
				req.DiscardChanges = true
				res = mustRemove(t, req)
			case "reviewed discard":
				wtWrite(t, filepath.Join(created.Path, "mine.txt"), "mine\n")
				res = mustRemove(t, fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo"))))
			}
			assertRemoved(t, res, created.Path)
			if !res.AdminDirRemoved || worktreesLeft(t, fx) != 1 {
				t.Fatalf("res = %+v\n%s, want only the worktree beside it left", res, wtMustGit(t, fx.MainRepo, "worktree", "list"))
			}
			if got := wtMustGit(t, beside, "rev-parse", "HEAD"); got != besideCommit {
				t.Errorf("the worktree beside it is at %s, want %s", got, besideCommit)
			}
			if got := wtMustGit(t, stranger, "worktree", "list"); !strings.Contains(got, "theirs") {
				t.Errorf("the other repository lost its record: %s", got)
			}
			again := filepath.Join(fx.Base, "again")
			wtMustGit(t, fx.MainRepo, "worktree", "add", "-q", again, "helper")
			if got := wtMustGit(t, again, "rev-parse", "HEAD"); got != commit {
				t.Errorf("helper is at %s, want %s", got, commit)
			}
		})
	}
}

func TestACommitOfAWorktreeInsideThatNoBranchHasGetsOne(t *testing.T) {
	for _, kind := range []string{"removal", "confirmed delete", "reviewed discard"} {
		t.Run(kind, func(t *testing.T) {
			fx, created, inner := innerFixture(t, "")
			commit := ownCommit(t, inner)
			req := fx.removeReq(fx.wtPath("demo"))
			switch kind {
			case "confirmed delete":
				req.DiscardChanges = true
			case "reviewed discard":
				wtWrite(t, filepath.Join(inner, "mine.txt"), "mine\n")
				req = fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo")))
			}
			res := mustRemove(t, req)
			assertRemoved(t, res, created.Path)
			branches := rescueBranchesOf(t, fx)
			if len(branches) != 1 || wtMustGit(t, fx.MainRepo, "rev-parse", branches[0]) != commit {
				t.Fatalf("rescue branches = %v, want one at %s", branches, commit)
			}
			if res.RescueBranch != branches[0] || res.RescueOutcome != rescueOutcomeBranchCreated || res.RescueCommits != 1 {
				t.Errorf("res = %+v, want it to name %s", res, branches[0])
			}
			if worktreesLeft(t, fx) != 0 {
				t.Errorf("worktrees are left: %s", wtMustGit(t, fx.MainRepo, "worktree", "list"))
			}
		})
	}
}

// ownRef makes a commit that only a ref of the worktree's own names. git keeps that ref in
// its record of the worktree at dir, which a test can name with its --git-dir.
func ownRef(t *testing.T, dir, message string, gitDir ...string) string {
	t.Helper()
	commit := wtMustGit(t, dir, append(gitDir, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", message)...)
	wtMustGit(t, dir, append(gitDir, "update-ref", "refs/worktree/keep", commit)...)
	return commit
}

// Such a commit gets a branch before the record goes, that of the folder and that of each
// worktree inside it. A confirmed delete takes the folder's own, as every commit of the
// feature that is on no branch.
func TestACommitUnderARefOfAWorktreesOwnGetsABranch(t *testing.T) {
	for _, tc := range []struct{ kind, refs string }{
		{"removal", "files"}, {"snapshot", "files"}, {"confirmed delete", "files"}, {"reviewed discard", "files"},
		{"removal", "reftable"},
	} {
		t.Run(tc.kind+", refs in "+tc.refs, func(t *testing.T) {
			isolateTrashRoots(t)
			fx := newWorktreeFixture(t)
			if tc.refs == "reftable" {
				inRefTables(t, fx)
			}
			ignoredPlace(t, fx)
			created, err := ensureWorktree(context.Background(), fx.ensureReq("feature/outer"))
			mustDo(t, err)
			want := map[string]string{
				"the folder":                ownRef(t, created.Path, "outer"),
				"the worktree on a branch":  ownRef(t, addInnerWorktree(t, fx, created.Path, "attached", "helper"), "attached"),
				"the worktree on no branch": ownRef(t, addInnerWorktree(t, fx, created.Path, "detached", ""), "detached"),
			}
			if tc.kind == "confirmed delete" {
				delete(want, "the folder")
			}
			res := mustRemove(t, unseenKinds[tc.kind](t, fx, created.Path))
			assertRemoved(t, res, created.Path)
			if n := worktreesLeft(t, fx); n != 0 {
				t.Errorf("%d worktrees are left", n)
			}
			for whose, commit := range want {
				if held := wtMustGit(t, fx.MainRepo, "for-each-ref", "--contains", commit, "refs/heads/aix/rescue"); held == "" {
					t.Errorf("no branch holds the commit that only %s named", whose)
				}
			}
			if res.RescueOutcome != rescueOutcomeBranchCreated || res.RescueCommits != 1 || !slices.Contains(rescueBranchesOf(t, fx), res.RescueBranch) {
				t.Errorf("res = %+v, want it to name one of %v", res, rescueBranchesOf(t, fx))
			}
		})
	}
}

// A merge that was ended can leave the edits it set aside, in a folder that git calls clean.
func TestEditsThatOnlyTheRecordNamesGetABranch(t *testing.T) {
	fx, created, inner := innerFixture(t, "helper")
	for _, dir := range []string{created.Path, inner} {
		wtWrite(t, filepath.Join(dir, "README.md"), "edited in "+filepath.Base(dir)+"\n")
		wtMustGit(t, dir, "update-ref", "MERGE_AUTOSTASH", wtMustGit(t, dir, "stash", "create"))
		wtMustGit(t, dir, "checkout", "-q", "--", "README.md")
	}
	res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
	assertRemoved(t, res, created.Path)
	saved := map[string]bool{}
	for _, branch := range rescueBranchesOf(t, fx) {
		saved[wtMustGit(t, fx.MainRepo, "show", branch+":README.md")] = true
	}
	if len(saved) != 2 || !saved["edited in helper"] || !saved["edited in "+filepath.Base(created.Path)] {
		t.Errorf("saved = %v, want the edits of both", saved)
	}
	if res.RescueOutcome != rescueOutcomeBranchCreated || !slices.Contains(rescueBranchesOf(t, fx), res.RescueBranch) {
		t.Errorf("res = %+v, want it to name one of %v", res, rescueBranchesOf(t, fx))
	}
}

// A record that cannot be read through says nothing of what it names, so the folder stays.
func TestAWorktreeInsideWhoseRefsCannotBeReadKeepsTheFolder(t *testing.T) {
	fx, created, inner := innerFixture(t, "helper")
	refs := filepath.Join(adminDirOf(t, fx, inner), "refs", "worktree")
	mustDo(t, os.MkdirAll(refs, 0o755))
	makeAbsDirLink(t, filepath.Join(refs, "linked"), fx.Base)
	res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
	assertKept(t, res, keptReasonRescueFailed, "", created.Path)
	if !strings.Contains(res.Detail, ".claude/worktrees/helper") {
		t.Errorf("the detail does not name the worktree: %s", res.Detail)
	}
}

// Work that comes into it after it was judged brings the whole folder back.
func TestWorkThatComesIntoAWorktreeInsideDuringTheRemoval(t *testing.T) {
	for name, work := range map[string]func(t *testing.T, fx wtFixture, inner string, gitDir string){
		"a file": func(t *testing.T, _ wtFixture, inner, _ string) {
			wtWrite(t, filepath.Join(inner, "mine.txt"), "mine\n")
		},
		"a commit": func(t *testing.T, _ wtFixture, inner, gitDir string) {
			wtMustGit(t, inner, "--git-dir="+gitDir, "commit", "-q", "--allow-empty", "-m", "late")
		},
		"a ref of its own": func(t *testing.T, _ wtFixture, inner, gitDir string) {
			ownRef(t, inner, "late", "--git-dir="+gitDir)
		},
		"a lock": func(t *testing.T, fx wtFixture, _, gitDir string) {
			wtWrite(t, filepath.Join(gitDir, "locked"), "mine\n")
		},
	} {
		for _, kind := range []string{"removal", "reviewed discard"} {
			t.Run(name+", "+kind, func(t *testing.T) {
				fx, created, inner := innerFixture(t, "")
				gitDir := adminDirOf(t, fx, inner)
				req := fx.removeReq(fx.wtPath("demo"))
				if kind == "reviewed discard" {
					wtWrite(t, filepath.Join(inner, "before.txt"), "before\n")
					req = fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo")))
				}
				onTrashRename(t, func(entry string) {
					work(t, fx, filepath.Join(entry, ".claude", "worktrees", "helper"), gitDir)
				})
				res := mustRemove(t, req)
				if res.Removed || !res.Busy || !strings.Contains(res.Detail, ".claude/worktrees/helper") {
					t.Fatalf("res = %+v, want busy, and the worktree named", res)
				}
				assertStillRegistered(t, fx, created.Path)
				assertStillRegistered(t, fx, inner)
				if _, err := os.Lstat(filepath.Join(res.AdminDir, innerListFile)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("the list for the trash is still in the record: %v", err)
				}
			})
		}
	}
}

// The app is stopped at each step of the removal. The next start takes the entry and every
// record, or, when somebody wrote in it meanwhile, holds it with the git state of each.
func TestARemovalCutOffWithAWorktreeInside(t *testing.T) {
	for _, when := range []string{"after the rename", "after the first pointer", "before the records", "after the rename, with a file since"} {
		t.Run(when, func(t *testing.T) {
			isolateTrashRecords(t)
			clearTrashReaperPending(t)
			fx, created, inner := innerFixture(t, "helper")
			commit := ownCommit(t, inner)
			var entry string
			onTrashRename(t, func(e string) {
				entry = e
				if strings.HasPrefix(when, "after the rename") {
					panic(crashStandIn{})
				}
			})
			unlink, unlinked := trashPointerUnlink, 0
			setForTest(t, &trashPointerUnlink, func(path string, fn func() error) error {
				if when == "after the first pointer" {
					if unlinked++; unlinked == 2 {
						panic(crashStandIn{})
					}
				}
				return unlink(path, fn)
			})
			setForTest(t, &worktreeRemoveBeforeRecordRemoval, func(string) {
				if when == "before the records" {
					panic(crashStandIn{})
				}
			})
			func() {
				defer func() {
					if r := recover(); r != nil && r != any(crashStandIn{}) {
						panic(r)
					}
				}()
				_, _ = removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
				t.Fatal("premise: the removal ran past the crash")
			}()
			releaseTrashEntryActive(entry)
			worktreeRemoveAfterTrashRename = func(string) {}
			trashPointerUnlink = unlink
			worktreeRemoveBeforeRecordRemoval = func(string) {}
			trashSettled.remove(entry)
			forgetTrashOrphansInMemory(t)
			since := strings.HasSuffix(when, "with a file since")
			if since {
				wtWrite(t, filepath.Join(entry, ".claude", "worktrees", "helper", "mine.txt"), "mine\n")
			}

			runTrashBootReap()
			drainTrashReaper()
			names := trashEntryNames(t, fx.Root)
			if when == "before the records" || since { // those go with the next removal of the path
				assertRemoved(t, mustRemove(t, fx.removeReq(fx.wtPath("demo"))), created.Path)
			}
			if n := worktreesLeft(t, fx); n != 0 {
				t.Errorf("%d records are left: %s", n, wtMustGit(t, fx.MainRepo, "worktree", "list"))
			}
			if got := localBranchSha(t, fx, "helper"); got != commit {
				t.Errorf("helper is at %s, want %s", got, commit)
			}
			if !since {
				if len(names) != 0 {
					t.Fatalf("the trash still has %v", names)
				}
				res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
				assertRemoved(t, res, created.Path)
				return
			}
			if len(names) != 1 || !strings.HasSuffix(names[0], trashHeldSuffix) {
				t.Fatalf("the trash has %v, want the entry held", names)
			}
			held := filepath.Join(trashDirOf(fx.Root), names[0], ".claude", "worktrees", "helper")
			if raw, err := os.ReadFile(filepath.Join(held, "mine.txt")); err != nil || string(raw) != "mine\n" {
				t.Errorf("the file is gone: %q, %v", raw, err)
			}
			if _, err := os.Lstat(filepath.Join(held, ".git")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the .git of the held worktree still leads to a record: %v", err)
			}
		})
	}
}

func TestReviewAndDiscardWithAWorktreeInside(t *testing.T) {
	fx, created, inner := innerFixture(t, "helper")
	empty := reviewOf(t, fx, fx.wtPath("demo")).Digest
	mine := filepath.Join(inner, "mine.txt")
	wtWrite(t, mine, "mine\n")

	req := fx.removeReq(fx.wtPath("demo"))
	req.ReportOnly = true
	review := mustRemove(t, req)
	report := review.Report
	if report.KeptReason != keptReasonUncommittedWork || report.KeptCode != keptCodeNestedRepository || report.Digest == empty {
		t.Fatalf("report = %+v, want nested_repository and a digest of its own", report)
	}
	if !strings.Contains(review.Detail, ".claude/worktrees/helper on branch helper, with 1 uncommitted file(s)") {
		t.Errorf("the review does not name what a discard takes: %s", review.Detail)
	}
	for _, later := range []func(){
		func() { wtWrite(t, mine, "MINE\n") }, // of the same size
		func() { ownCommit(t, inner) },
		func() { addInnerWorktree(t, fx, created.Path, "second", "second") },
	} {
		later()
		res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), report))
		assertChangedSinceReview(t, fx, res, created.Path, keptReasonUncommittedWork)
		report = res.Report
	}
	res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), report))
	assertDiscarded(t, fx, res, created.Path, checkUncommittedDiscarded)
	if n := worktreesLeft(t, fx); n != 0 {
		t.Errorf("%d records are left", n)
	}
}

func TestReviewNamesAWorktreeInsideThatADiscardKeeps(t *testing.T) {
	fx, created, inner := innerFixture(t, "helper")
	wtWrite(t, filepath.Join(created.Path, "mine.txt"), "mine\n")
	lockWorktree(t, fx, inner, "my database")
	req := fx.removeReq(fx.wtPath("demo"))
	req.ReportOnly = true
	review := mustRemove(t, req)
	if review.Report.KeptCode != keptCodeNestedRepository || !strings.Contains(review.Detail, "my database") {
		t.Fatalf("review = %+v, report = %+v", review, review.Report)
	}
	res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), review.Report))
	assertKept(t, res, keptReasonUncommittedWork, keptCodeNestedRepository, created.Path)
	runToldCommand(t, res.Detail, "worktree unlock", fx.MainRepo)
	res = mustRemove(t, fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo"))))
	assertDiscarded(t, fx, res, created.Path, checkUncommittedDiscarded)
}

// A record whose folder is gone goes along only when it holds nothing, and never keeps the
// folder.
func TestRecordsOfWorktreesInsideThatAreGone(t *testing.T) {
	fx, created, inner := innerFixture(t, "helper")
	lost := addInnerWorktree(t, fx, created.Path, "lost", "")
	commit := ownCommit(t, lost)
	record := adminDirOf(t, fx, lost)
	for _, dir := range []string{inner, lost} {
		mustDo(t, os.RemoveAll(dir))
	}
	assertRemoved(t, mustRemove(t, fx.removeReq(fx.wtPath("demo"))), created.Path)
	if n := worktreesLeft(t, fx); n != 1 {
		t.Errorf("%d records are left, want the one that holds a commit", n)
	}
	if head, err := readAdminRecordFile(record, "HEAD"); err != nil || head != commit {
		t.Errorf("its HEAD = %q, %v, want %s", head, err, commit)
	}
}

// The checks of a folder that git does not know, and of one that was never finished, do not
// look into a worktree in it.
func TestOtherFoldersWithAWorktreeInsideStay(t *testing.T) {
	t.Run("not registered", func(t *testing.T) {
		fx, created, inner := innerFixture(t, "helper")
		wtWrite(t, filepath.Join(inner, "mine.txt"), "mine\n")
		mustDo(t, os.Remove(filepath.Join(created.Path, ".git")))
		res := mustRemove(t, fx.deleteFolderReq(fx.wtPath("demo")))
		assertKept(t, res, keptReasonUncommittedWork, keptCodeNestedRepository, created.Path)
		if !strings.Contains(res.Detail, ".claude/worktrees/helper") {
			t.Errorf("detail = %s", res.Detail)
		}
		wtMustGit(t, fx.MainRepo, "worktree", "remove", "--force", inner)
		assertRemoved(t, mustRemove(t, fx.deleteFolderReq(fx.wtPath("demo"))), created.Path)
	})
	t.Run("never finished", func(t *testing.T) {
		fx, created, inner := innerFixture(t, "helper")
		mustDo(t, os.Remove(filepath.Join(adminDirOf(t, fx, created.Path), "index")))
		wt, err := resolveWorktreePath(fx.Root, fx.wtPath("demo"))
		mustDo(t, err)
		u, unfinished := unfinishedWorktreeAt(fx.MainRepo, wt)
		if !unfinished {
			t.Fatal("premise: a worktree without an index is unfinished")
		}
		finding, err := u.holds(inRepository(t, context.Background(), fx.MainRepo))
		if err != nil || !strings.Contains(finding.what, ".claude/worktrees/helper") {
			t.Fatalf("finding = %+v, %v, want the worktree %s", finding, err, inner)
		}
	})
}

// The records of worktrees whose folders are gone never keep the folder, however many there
// are. Only so many of them are looked at, and the rest stay.
func TestManyRecordsOfWorktreesInsideThatAreGone(t *testing.T) {
	fx, created, inner := innerFixture(t, "helper")
	setForTest(t, &maxInnerWorktrees, 1)
	for _, name := range []string{"lost1", "lost2"} {
		mustDo(t, os.RemoveAll(addInnerWorktree(t, fx, created.Path, name, name)))
	}
	wtWrite(t, filepath.Join(inner, "mine.txt"), "mine\n")
	report := reviewOf(t, fx, fx.wtPath("demo"))
	wtWrite(t, filepath.Join(inner, "mine.txt"), "MINE\n")
	assertChangedSinceReview(t, fx, mustRemove(t, fx.discardReq(fx.wtPath("demo"), report)), created.Path, keptReasonUncommittedWork)
	mustDo(t, os.Remove(filepath.Join(inner, "mine.txt")))
	assertRemoved(t, mustRemove(t, fx.removeReq(fx.wtPath("demo"))), created.Path)
	if n := worktreesLeft(t, fx); n != 1 {
		t.Errorf("%d records are left, want the one that was not looked at", n)
	}
}

// One that is made after the look before the move brings the folder back.
func TestAWorktreeThatIsMadeInsideDuringTheRemoval(t *testing.T) {
	for kind, request := range unseenKinds {
		t.Run(kind, func(t *testing.T) {
			fx, created := busyFixture(t, "feature/outer")
			ignoredPlace(t, fx)
			req := request(t, fx, created.Path)
			inner := ""
			onRemoveCheck(t, "folder_not_in_use_before_delete", func() {
				inner = addInnerWorktree(t, fx, created.Path, "late", "late")
				wtWrite(t, filepath.Join(inner, "mine.txt"), "mine\n")
			})
			res := mustRemove(t, req)
			if res.Removed || !strings.Contains(res.Detail, ".claude/worktrees/late") && kind != "reviewed discard" {
				t.Fatalf("res = %+v, want the folder back, and the worktree named", res)
			}
			assertStillRegistered(t, fx, created.Path)
			if raw, err := os.ReadFile(filepath.Join(inner, "mine.txt")); err != nil || string(raw) != "mine\n" {
				t.Errorf("the file in it is gone: %q, %v", raw, err)
			}
			if refs := snapshotRefsOf(t, fx); len(refs) != 0 {
				t.Errorf("a folder that stayed left the snapshots %v", refs)
			}
		})
	}
}

// One that stands behind a link in the folder is not in it. Its record names the way
// through the link, which ends with the folder.
func TestAWorktreeBehindALinkInTheFolderStays(t *testing.T) {
	for kind, request := range unseenKinds {
		t.Run(kind, func(t *testing.T) {
			isolateTrashRoots(t)
			fx, created := busyFixture(t, "feature/outer")
			ignoredPlace(t, fx)
			elsewhere := filepath.Join(fx.Base, "elsewhere")
			mustDo(t, os.MkdirAll(elsewhere, 0o755))
			mustDo(t, os.MkdirAll(filepath.Join(created.Path, ".claude"), 0o755))
			makeDirLink(t, elsewhere, filepath.Join(created.Path, ".claude", "worktrees"))
			inner := filepath.Join(elsewhere, "helper")
			wtMustGit(t, fx.MainRepo, "worktree", "add", "-q", "-b", "helper", inner)
			record := adminDirOf(t, fx, inner)
			wtWrite(t, filepath.Join(record, "gitdir"), filepath.ToSlash(filepath.Join(created.Path, ".claude", "worktrees", "helper", ".git"))+"\n")
			wtWrite(t, filepath.Join(inner, "mine.txt"), "mine\n")

			assertRemoved(t, mustRemove(t, request(t, fx, created.Path)), created.Path)
			if raw, err := os.ReadFile(filepath.Join(inner, "mine.txt")); err != nil || string(raw) != "mine\n" {
				t.Errorf("the file in it is gone: %q, %v", raw, err)
			}
			if head, err := readAdminRecordFile(record, "HEAD"); err != nil || head != "ref: refs/heads/helper" {
				t.Errorf("its record says %q, %v", head, err)
			}
		})
	}
}

// A file that comes into it while an owner's discard looks for the last time.
func TestAFileThatComesInAtTheLastLookOfADiscard(t *testing.T) {
	fx, created, inner := innerFixture(t, "helper")
	wtWrite(t, filepath.Join(inner, "before.txt"), "before\n")
	req := fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo")))
	status, late := trashEntryStatus, filepath.Join(inner, "late.txt")
	setForTest(t, &trashEntryStatus, func(ctx context.Context, dir string, args ...string) (string, error) {
		if sameFolder(dir, inner) {
			wtWrite(t, late, "late\n")
		}
		return status(ctx, dir, args...)
	})
	res := mustRemove(t, req)
	if res.Removed {
		t.Fatalf("res = %+v, and nobody had seen %s", res, late)
	}
	assertStillRegistered(t, fx, created.Path)
	if _, err := os.Lstat(late); err != nil {
		t.Error(err)
	}
}

// A removal that answered busy after it saved the commit names the branch again when it is
// asked again.
func TestTheBranchOfAWorktreeInsideIsNamedAgain(t *testing.T) {
	fx, created, inner := innerFixture(t, "")
	ownCommit(t, inner)
	ownCommit(t, inner)
	ctx, cancel := context.WithCancel(context.Background())
	onRemoveCheck(t, "folder_not_in_use_before_delete", cancel)
	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	mustDo(t, err)
	if !res.Busy || len(rescueBranchesOf(t, fx)) != 1 {
		t.Fatalf("premise: res = %+v, want busy with the branch made", res)
	}
	res = mustRemove(t, fx.removeReq(fx.wtPath("demo")))
	assertRemoved(t, res, created.Path)
	if branches := rescueBranchesOf(t, fx); len(branches) != 1 || res.RescueBranch != branches[0] ||
		res.RescueOutcome != rescueOutcomeBranchCreated || res.RescueCommits != 2 {
		t.Errorf("res = %+v, want it to name %v with 2 commits", res, branches)
	}
}
