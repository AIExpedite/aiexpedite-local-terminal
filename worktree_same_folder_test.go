package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Tests for a Default working directory that goes through a link
// (worktree_same_folder.go): a junction on Windows, a symlink elsewhere.

// throughLink is fx as a computer names it whose Default working directory is a
// link to fx.Root. makeAbsDirLink unlinks it before the fixture is deleted.
func (fx wtFixture) throughLink(t *testing.T) wtFixture {
	t.Helper()
	link := filepath.Join(fx.Base, "linkroot")
	makeAbsDirLink(t, link, fx.Root)
	fx.Root, fx.MainRepo = link, filepath.Join(link, filepath.Base(fx.MainRepo))
	return fx
}

// linkedWorktree is a worktree on branch ensured through a linked root.
func linkedWorktree(t *testing.T, branch string) (fx, real wtFixture, created worktreeEnsureResult) {
	t.Helper()
	real = newWorktreeFixture(t)
	fx = real.throughLink(t)
	created, err := ensureWorktree(context.Background(), fx.ensureReq(branch))
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	return fx, real, created
}

func TestSameFolder(t *testing.T) {
	base := tempRootDir(t)
	real := filepath.Join(base, "real")
	wtWrite(t, filepath.Join(real, "one", "file"), "x")
	mustDo(t, os.MkdirAll(filepath.Join(base, "other", "one"), 0o755))
	link := filepath.Join(base, "link")
	makeAbsDirLink(t, link, real)
	mustDo(t, os.Link(filepath.Join(real, "one", "file"), filepath.Join(base, "other", "one", "file")))
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{real, link, true},
		{filepath.Join(real, "one"), filepath.Join(link, "one"), true},
		{filepath.Join(real, "one", "file"), filepath.Join(link, "one", "file"), true},
		{filepath.Join(real, "gone", ".git"), filepath.Join(link, "gone", ".git"), true},
		{filepath.Join(real, "gone", ".git"), filepath.Join(link, "gone", "x"), false},
		{filepath.Join(real, "gone", ".git"), filepath.Join(base, "other", "gone", ".git"), false},
		{filepath.Join(real, "one"), filepath.Join(base, "other", "one"), false},
		{filepath.Join(real, "one"), filepath.Join(link, "gone"), false},
		// The second name of a file, which makes no folder another's.
		{filepath.Join(real, "one", "file"), filepath.Join(base, "other", "one", "file"), false},
		{"", "", false},
	} {
		if got := sameFolder(c.a, c.b); got != c.want {
			t.Errorf("sameFolder(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
		if got := sameFolder(c.b, c.a); got != c.want {
			t.Errorf("sameFolder(%q, %q) = %v, want %v", c.b, c.a, got, c.want)
		}
	}
	if got, ok := pathInside(filepath.Join(link, "gone"), filepath.Join(real, "gone", "sub")); !ok || got != filepath.Join(link, "gone", "sub") {
		t.Errorf("pathInside = %q, %v", got, ok)
	}
	if got, ok := pathInside(link, filepath.Join(base, "other", "one")); ok {
		t.Errorf("pathInside found %q inside a folder it is not in", got)
	}
}

func TestLinkedRootEnsuresAndListsAWorktreeAgain(t *testing.T) {
	fx, real, created := linkedWorktree(t, "feature/linked")
	want := filepath.Join(fx.Root, fx.wtPath("demo"))
	if !created.Created || created.Path != want {
		t.Fatalf("created = %+v, want it at %s", created, want)
	}
	// The main repository spelled either way.
	for _, mainRepo := range []string{fx.MainRepo, real.MainRepo} {
		req := fx.ensureReq("feature/linked")
		req.MainRepo, req.RefuseOtherBranch = mainRepo, true
		again, err := ensureWorktree(context.Background(), req)
		if err != nil {
			t.Fatalf("the second ensure: %v", err)
		}
		if again.Created || !again.Registered || again.Path != want || again.Head != created.Head || again.Dirty {
			t.Fatalf("again = %+v, want the same worktree reused at %s", again, want)
		}
		list, err := listWorktrees(context.Background(), worktreeListRequest{Root: fx.Root, MainRepos: []string{mainRepo}})
		if err != nil {
			t.Fatal(err)
		}
		if len(list.Worktrees) != 1 || list.OtherWorktreeCount != 0 || list.Worktrees[0].Path != want ||
			list.Worktrees[0].Branch != "feature/linked" || list.Worktrees[0].Missing {
			t.Fatalf("list = %+v, want the one worktree at %s", list, want)
		}
	}
}

func TestLinkedRootResetsAWorktreeWithSubmodules(t *testing.T) {
	sw := newSubmoduleWorktree(t, resetTestBranch)
	fx := sw.fx.throughLink(t)
	wtMustGit(t, sw.path, "push", "origin", "HEAD:refs/heads/"+resetTestBranch)
	target := sw.fx.seedCommit(t, "on-main.txt")
	wtMustGit(t, filepath.Join(fx.Base, "seed"), "push", "--force", "origin", "main:refs/heads/"+resetTestBranch)
	res, err := ensureWorktree(context.Background(), fx.resetReq())
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	if !res.BranchReset || res.Head != target || res.Dirty {
		t.Fatalf("res = %+v, want the branch at %s", res, target)
	}
}

func TestLinkedRootRecreatesAWorktreeWhoseFolderIsGone(t *testing.T) {
	fx, _, created := linkedWorktree(t, "feature/linked")
	mustDo(t, os.RemoveAll(created.Path))
	again, err := ensureWorktree(context.Background(), fx.ensureReq("feature/linked"))
	if err != nil || !again.Created {
		t.Fatalf("again = %+v (%v), want it created", again, err)
	}
	// And under another feature folder, whose ensure frees the branch.
	mustDo(t, os.RemoveAll(filepath.Dir(again.Path)))
	req := fx.ensureReq("feature/linked")
	req.Path = strings.Replace(req.Path, wtTestFeatureFolder, "renamed-"+wtTestFeatureFolder[len(wtTestFeatureFolder)-12:], 1)
	moved, err := ensureWorktree(context.Background(), req)
	if err != nil || !moved.Created {
		t.Fatalf("moved = %+v (%v), want the vanished holder cleared", moved, err)
	}
}

func TestLinkedRootNamesTheRootCheckoutThatHoldsTheBranch(t *testing.T) {
	fx := newWorktreeFixture(t).throughLink(t)
	wtMustGit(t, fx.MainRepo, "switch", "-c", "feature/held")
	_, err := ensureWorktree(context.Background(), fx.ensureReq("feature/held"))
	if worktreePolicyRuleOf(err) != ruleBranchHeldByRoot {
		t.Fatalf("err = %v, want %s", err, ruleBranchHeldByRoot)
	}
}

func TestLinkedRootRemovesAWorktree(t *testing.T) {
	isolateTrashRecords(t)
	for name, c := range map[string]struct {
		prepare func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest
	}{
		"clean": {func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest {
			return fx.removeReq(fx.wtPath("demo"))
		}},
		"uncommitted work in a snapshot": {func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest {
			wtWrite(t, filepath.Join(path, "work.txt"), "work\n")
			return fx.snapshotReq()
		}},
		"reviewed uncommitted work": {func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest {
			wtWrite(t, filepath.Join(path, "work.txt"), "work\n")
			report := reviewOf(t, fx, fx.wtPath("demo"))
			if report.KeptReason != keptReasonUncommittedWork || report.Digest == "" {
				t.Fatalf("report = %+v", report)
			}
			return fx.discardReq(fx.wtPath("demo"), report)
		}},
		"a confirmed delete": {func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest {
			wtWrite(t, filepath.Join(path, "work.txt"), "work\n")
			req := fx.removeReq(fx.wtPath("demo"))
			req.DiscardChanges = true
			return req
		}},
		"not registered": {func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest {
			mustDo(t, os.Remove(filepath.Join(path, ".git")))
			return fx.deleteFolderReq(fx.wtPath("demo"))
		}},
		"gone": {func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest {
			mustDo(t, os.RemoveAll(path))
			return fx.removeReq(fx.wtPath("demo"))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			fx, real, created := linkedWorktree(t, "feature/linked")
			cleanTrashLinkSafely(t, real.Root)
			res := mustRemove(t, c.prepare(t, fx, created.Path))
			assertRemoved(t, res, created.Path)
			if !res.AdminDirRemoved {
				t.Fatalf("res = %+v, want its record removed", res)
			}
			if left := wtMustGit(t, real.MainRepo, "worktree", "list", "--porcelain"); strings.Contains(left, wtTestFeatureFolder) {
				t.Fatalf("git still lists it:\n%s", left)
			}
		})
	}
}

func TestLinkedRootRemovesAWorktreeWithSubmodules(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/linked-sub")
	fx := sw.fx.throughLink(t)
	cleanTrashLinkSafely(t, sw.fx.Root)
	res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
	assertRemoved(t, res, sw.path)
	if !res.AdminDirRemoved || res.TrashPointerLeft {
		t.Fatalf("res = %+v, want its record removed", res)
	}
}

// git's record of it has the real path, and the removal names the folder by the link.
func TestLinkedRootFindsAWorktreeInside(t *testing.T) {
	isolateTrashRecords(t)
	fx, real, created := linkedWorktree(t, "feature/linked-inner")
	cleanTrashLinkSafely(t, real.Root)
	ignoredPlace(t, real)
	inner := addInnerWorktree(t, real, filepath.Join(real.Root, fx.wtPath("demo")), "helper", "helper")
	wtWrite(t, filepath.Join(inner, "mine.txt"), "mine\n")
	res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
	assertKept(t, res, keptReasonUncommittedWork, keptCodeNestedRepository, created.Path)
	mustDo(t, os.Remove(filepath.Join(inner, "mine.txt")))
	assertRemoved(t, mustRemove(t, fx.removeReq(fx.wtPath("demo"))), created.Path)
	if n := worktreesLeft(t, real); n != 0 {
		t.Errorf("%d records are left:\n%s", n, wtMustGit(t, real.MainRepo, "worktree", "list"))
	}
}

func TestLinkedRootIsBusyForASessionNamedByItsRealPath(t *testing.T) {
	fx, real, created := linkedWorktree(t, "feature/linked")
	mustDo(t, registerLiveWorkDir("session-in-real", filepath.Join(real.Root, fx.wtPath("demo"))))
	defer releaseLiveWorkDir("session-in-real")
	assertRemoveBusy(t, mustRemove(t, fx.removeReq(fx.wtPath("demo"))), worktreeBusySession)
	if _, err := os.Stat(created.Path); err != nil {
		t.Fatal(err)
	}
}

func TestLinkedRootRestoresTheRootCheckout(t *testing.T) {
	fx := newWorktreeFixture(t).throughLink(t)
	parkRootOnAPlatformBranch(t, fx, "feature/left-behind")
	res, err := restoreRootCheckout(context.Background(), fx.restoreReq("feature/left-behind"))
	if err != nil || !res.Restored || res.Refused {
		t.Fatalf("res = %+v (%v), want restored", res, err)
	}
	// And one that holds the default branch itself, which the check must not read
	// as held by another worktree.
	held, err := defaultBranchHeldElsewhere(context.Background(), fx.MainRepo, fx.Default)
	if err != nil || held {
		t.Fatalf("held = %v (%v), want the root checkout recognised", held, err)
	}
}

// The path policy below the root does not change.
func TestLinkedRootStillRefusesALinkBelowIt(t *testing.T) {
	fx := newWorktreeFixture(t).throughLink(t)
	elsewhere := filepath.Join(fx.Base, "elsewhere")
	mustDo(t, os.MkdirAll(elsewhere, 0o755))
	mustDo(t, os.MkdirAll(filepath.Join(fx.Root, worktreeRootSegment), 0o755))
	makeAbsDirLink(t, filepath.Join(fx.Root, worktreeRootSegment, wtTestFeatureFolder), elsewhere)
	_, err := ensureWorktree(context.Background(), fx.ensureReq("feature/linked"))
	if worktreePolicyRuleOf(err) != rulePathComponentIsLink {
		t.Fatalf("err = %v, want %s", err, rulePathComponentIsLink)
	}
}
