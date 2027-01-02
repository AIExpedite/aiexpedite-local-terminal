package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const resetTestBranch = "feature/regenerated"

// resetReq is the ensure terminal-service sends for a feature whose branch a
// regeneration reset on the remote.
func (fx wtFixture) resetReq() worktreeEnsureRequest {
	req := fx.fetchingReq(resetTestBranch)
	req.ResetBranchToRemote = true
	return req
}

func (fx wtFixture) rescueRef() string {
	return "aix/rescue/" + wtTestFeatureFolder + "/demo" + wtTestRepoDiscriminator
}

// commitIn commits one new file in a worktree and returns the commit.
func commitIn(t *testing.T, worktree, name string) string {
	t.Helper()
	wtWrite(t, filepath.Join(worktree, name), name+"\n")
	wtMustGit(t, worktree, "add", "-A")
	wtMustGit(t, worktree, "commit", "-m", "add "+name)
	return wtMustGit(t, worktree, "rev-parse", "HEAD")
}

// regenerated is a feature's worktree after a regeneration: it pushed its
// branch, the remote branch was then reset to the default branch, and the local
// one still holds the discarded commit. It returns the worktree, that commit and
// the commit the remote branch is at now.
func (fx wtFixture) regenerated(t *testing.T) (path, oldTip, target string) {
	t.Helper()
	created, err := ensureWorktree(context.Background(), fx.fetchingReq(resetTestBranch))
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	oldTip = commitIn(t, created.Path, "discarded.txt")
	wtMustGit(t, created.Path, "push", "origin", "HEAD")
	target = fx.seedCommit(t, "on-main.txt")
	wtMustGit(t, filepath.Join(fx.Base, "seed"), "push", "--force", "origin", "main:refs/heads/"+resetTestBranch)
	return created.Path, oldTip, target
}

func localBranchSha(t *testing.T, fx wtFixture, branch string) string {
	t.Helper()
	sha, err := wtRevParse(context.Background(), fx.MainRepo, "refs/heads/"+branch)
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

// assertNotReset checks a refused reset moved and claimed nothing.
func assertNotReset(t *testing.T, fx wtFixture, res worktreeEnsureResult, oldTip string) {
	t.Helper()
	if res.BranchSynced || res.BranchReset {
		t.Fatalf("res = %+v, a refusal never says the branch is synced or reset", res)
	}
	if sha := localBranchSha(t, fx, resetTestBranch); sha != oldTip {
		t.Fatalf("the branch is at %s, want it left at %s", sha, oldTip)
	}
	if sha := localBranchSha(t, fx, fx.rescueRef()); sha != "" {
		t.Fatalf("a refused reset left a rescue branch at %s", sha)
	}
}

func TestEnsureResetsARegeneratedBranchAndSavesItsOldTip(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, oldTip, target := fx.regenerated(t)

	res, err := ensureWorktree(context.Background(), fx.resetReq())
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if res.Head != target || res.Branch != resetTestBranch || res.Dirty {
		t.Fatalf("res = %+v, want a clean %s at %s", res, resetTestBranch, target)
	}
	if !res.BranchSynced || !res.BranchReset || res.BranchResetFrom != oldTip || res.BranchResetTo != target ||
		res.BranchResetTarget != "origin/"+resetTestBranch || res.RescueBranch != fx.rescueRef() {
		t.Fatalf("res = %+v, want the reset reported, from %s", res, oldTip)
	}
	if res.Ahead != 0 || res.Behind != 0 || res.AheadBehindAgainst != "branch" {
		t.Fatalf("res = %+v, want it even with its remote branch", res)
	}
	if sha := localBranchSha(t, fx, fx.rescueRef()); sha != oldTip {
		t.Fatalf("the rescue branch is at %q, want the old tip %s", sha, oldTip)
	}
	assertNoRescueRefOnTheRemote(t, fx)
	if _, err := os.Stat(filepath.Join(path, "discarded.txt")); !os.IsNotExist(err) {
		t.Fatalf("the discarded file is still in the worktree (%v)", err)
	}

	// Asked again, there is nothing left to move.
	again, err := ensureWorktree(context.Background(), fx.resetReq())
	if err != nil || !again.BranchSynced || again.BranchReset || again.RescueBranch != "" {
		t.Fatalf("again = %+v, %v; want synced and nothing moved", again, err)
	}
}

// A branch called aix leaves git no room for aix/rescue/..., and the old tip is then on
// no other branch: it must not be given up.
func TestEnsureResetWithoutASavedOldTipIsRefused(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, oldTip, _ := fx.regenerated(t)
	wtMustGit(t, fx.MainRepo, "branch", "aix", "main")

	res, err := ensureWorktree(context.Background(), fx.resetReq())
	assertEnsureRule(t, err, ruleResetOldTipNotSaved)
	assertNotReset(t, fx, res, oldTip)
	if _, serr := os.Stat(filepath.Join(path, "discarded.txt")); serr != nil {
		t.Errorf("the worktree was changed: %v", serr)
	}
	for _, want := range []string{resetTestBranch, oldTip[:7], "refs/heads/aix' exists", "no branch called aix"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal = %q, want it to name %q", err, want)
		}
	}

	// Once the way is free, the same ensure goes through.
	wtMustGit(t, fx.MainRepo, "branch", "-D", "aix")
	if res, err := ensureWorktree(context.Background(), fx.resetReq()); err != nil || !res.BranchReset || res.RescueBranch != fx.rescueRef() {
		t.Errorf("after the branch was gone: %+v, %v", res, err)
	}
}

// A removal keeps the local branch, so a worktree created again is attached to
// the discarded commits before the reset moves it.
func TestEnsureResetsTheOldLocalBranchOfANewWorktree(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	_, oldTip, target := fx.regenerated(t)
	if removed, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo"))); err != nil || !removed.Removed {
		t.Fatalf("remove = %+v, %v", removed, err)
	}
	if sha := localBranchSha(t, fx, resetTestBranch); sha != oldTip {
		t.Fatalf("premise: the local branch is at %q, want %s", sha, oldTip)
	}
	wtMustGit(t, fx.Remote, "update-ref", "-d", "refs/heads/"+resetTestBranch)

	res, err := ensureWorktree(ctx, fx.resetReq())
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	// The remote no longer has the branch, so the default branch is the target.
	if !res.Created || !res.BranchReset || res.Head != target || res.BranchResetTarget != "origin/main" {
		t.Fatalf("res = %+v, want a new worktree reset to origin/main at %s", res, target)
	}
	if sha := localBranchSha(t, fx, fx.rescueRef()); sha != oldTip {
		t.Fatalf("the rescue branch is at %q, want %s", sha, oldTip)
	}
}

func TestEnsureResetAtTheTargetTouchesNothing(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.fetchingReq(resetTestBranch))
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	notes := filepath.Join(created.Path, "notes.txt")
	wtWrite(t, notes, "uncommitted\n")

	res, err := ensureWorktree(ctx, fx.resetReq())
	if err != nil {
		t.Fatalf("a branch already at its target was refused: %v", err)
	}
	if !res.BranchSynced || res.BranchReset || res.RescueBranch != "" || res.Head != created.Head || !res.Dirty {
		t.Fatalf("res = %+v, want synced with nothing moved", res)
	}
	if !slices.Contains(res.Notes, "branch already at origin/main") {
		t.Fatalf("notes = %q, want the target named", res.Notes)
	}
	if body, err := os.ReadFile(notes); err != nil || string(body) != "uncommitted\n" {
		t.Fatalf("the untracked file reads %q, %v", body, err)
	}
	if sha := localBranchSha(t, fx, fx.rescueRef()); sha != "" {
		t.Fatalf("a rescue branch was made at %s", sha)
	}
}

func TestEnsureResetRefusesAfterAFailedFetch(t *testing.T) {
	t.Run("an existing worktree is left alone", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		_, oldTip, _ := fx.regenerated(t)
		// The stale tracking refs are all still here to reset to.
		fx.takeOriginOffline(t, true)
		res, err := ensureWorktree(context.Background(), fx.resetReq())
		assertEnsureRule(t, err, ruleResetBlockedFetchFailed)
		if strings.Contains(err.Error(), fx.MainRepo) || strings.Contains(err.Error(), "core.hooksPath") {
			t.Fatalf("the refusal quotes the command line: %v", err)
		}
		assertNotReset(t, fx, res, oldTip)
	})
	t.Run("no worktree is created", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		fx.takeOriginOffline(t, true)
		_, err := ensureWorktree(context.Background(), fx.resetReq())
		assertEnsureRule(t, err, ruleResetBlockedFetchFailed)
		assertNothingCreatedAt(t, fx, fx.wtPath("demo"), resetTestBranch)
	})
}

func TestEnsureResetRefusesADirtyTree(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, oldTip, _ := fx.regenerated(t)
	wtWrite(t, filepath.Join(path, "notes.txt"), "uncommitted\n")

	res, err := ensureWorktree(context.Background(), fx.resetReq())
	assertEnsureRule(t, err, ruleResetBlockedDirty)
	if !strings.Contains(err.Error(), "notes.txt") {
		t.Fatalf("the refusal does not name the file: %v", err)
	}
	assertNotReset(t, fx, res, oldTip)
	if status := wtMustGit(t, path, "status", "--porcelain"); status != "?? notes.txt" {
		t.Fatalf("status = %q, want the tree untouched", status)
	}
}

// A cherry-pick that stopped on an empty commit leaves HEAD on its branch and the
// tree clean, with the commits still to pick in the sequencer's list.
func TestEnsureResetRefusesDuringAStoppedCherryPick(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, _, target := fx.regenerated(t)
	first, second := commitIn(t, path, "first.txt"), commitIn(t, path, "second.txt")
	wtMustGit(t, path, "reset", "--hard", first)
	if out, err := wtGit(context.Background(), path, "cherry-pick", first, second); err == nil {
		t.Fatalf("the cherry-pick did not stop: %s", out)
	}
	if status := wtMustGit(t, path, "status", "--porcelain"); status != "" {
		t.Fatalf("status = %q, want the tree clean", status)
	}

	res, err := ensureWorktree(context.Background(), fx.resetReq())
	assertEnsureRule(t, err, ruleResetBlockedDirty)
	if !strings.Contains(err.Error(), "cherry-pick") {
		t.Fatalf("the refusal does not name the operation: %v", err)
	}
	assertNotReset(t, fx, res, first)
	if picking := wtMustGit(t, path, "rev-parse", "CHERRY_PICK_HEAD"); picking != first {
		t.Fatalf("CHERRY_PICK_HEAD = %s, want the cherry-pick left at %s", picking, first)
	}

	wtMustGit(t, path, "cherry-pick", "--quit")
	res, err = ensureWorktree(context.Background(), fx.resetReq())
	if err != nil || !res.BranchReset || localBranchSha(t, fx, resetTestBranch) != target {
		t.Fatalf("after the cherry-pick was given up: res = %+v, err = %v, want the branch at %s", res, err, target)
	}
}

// git overwrites an ignored file without a word, `reset --keep` included, so
// these would all be lost.
func TestEnsureResetRefusesToOverwriteAnIgnoredFile(t *testing.T) {
	for name, tc := range map[string]struct {
		ignored string // the ignored file in the worktree
		added   string // the tracked file the target brings
	}{
		"the file itself":               {ignored: ".env", added: ".env"},
		"a file where a folder is due":  {ignored: "a", added: "a/b"},
		"a folder where a file is due":  {ignored: "a/b", added: "a"},
		"a name git would have quoted":  {ignored: "é x.env", added: "é x.env"},
		"a file deep under real folder": {ignored: "deep/er/.env", added: "deep/er/.env"},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			path, oldTip, _ := fx.regenerated(t)
			exclude := strings.Split(tc.ignored, "/")[0]
			if strings.HasPrefix(tc.ignored, "deep/") {
				exclude = ".env"
			}
			wtWrite(t, filepath.Join(fx.MainRepo, ".git", "info", "exclude"), "/"+exclude+"\n"+exclude+"\n")
			kept := filepath.Join(path, filepath.FromSlash(tc.ignored))
			wtWrite(t, kept, "SECRET=mine\n")
			if status := wtMustGit(t, path, "status", "--porcelain"); status != "" {
				t.Fatalf("premise: the file is not ignored: %q", status)
			}
			seed := filepath.Join(fx.Base, "seed")
			fx.seedCommit(t, filepath.FromSlash(tc.added))
			wtMustGit(t, seed, "push", "--force", "origin", "main:refs/heads/"+resetTestBranch)

			res, err := ensureWorktree(context.Background(), fx.resetReq())
			assertEnsureRule(t, err, ruleResetBlockedIgnoredOverwrite)
			if !strings.Contains(err.Error(), strings.Split(tc.added, "/")[0]) {
				t.Fatalf("the refusal does not name the path: %v", err)
			}
			assertNotReset(t, fx, res, oldTip)
			if body, err := os.ReadFile(kept); err != nil || string(body) != "SECRET=mine\n" {
				t.Fatalf("the ignored file reads %q, %v; want its own bytes", body, err)
			}
		})
	}
}

// An ignored link where the target needs a folder: git would follow or replace
// it, and what it points at is not the worktree's.
func TestEnsureResetRefusesAnIgnoredLinkInTheWay(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, oldTip, _ := fx.regenerated(t)
	outside := filepath.Join(fx.Base, "outside")
	wtWrite(t, filepath.Join(outside, "b"), "not the worktree's\n")
	wtWrite(t, filepath.Join(fx.MainRepo, ".git", "info", "exclude"), "/linked\n")
	makeAbsDirLink(t, filepath.Join(path, "linked"), outside)
	fx.seedCommit(t, filepath.Join("linked", "b"))
	wtMustGit(t, filepath.Join(fx.Base, "seed"), "push", "--force", "origin", "main:refs/heads/"+resetTestBranch)

	res, err := ensureWorktree(context.Background(), fx.resetReq())
	assertEnsureRule(t, err, ruleResetBlockedIgnoredOverwrite)
	assertNotReset(t, fx, res, oldTip)
	if body, err := os.ReadFile(filepath.Join(outside, "b")); err != nil || string(body) != "not the worktree's\n" {
		t.Fatalf("the file behind the link reads %q, %v", body, err)
	}
}

// The old branch had a folder where the target has a file, or the other way
// round: git has what stands there and the reset takes it away. An ignored file
// in that same folder is still nobody's to delete.
func TestEnsureResetSwapsATrackedFileAndFolder(t *testing.T) {
	for name, tc := range map[string]struct {
		old, added string
		ignored    string
	}{
		"a folder becomes a file":                  {old: "tool/main.txt", added: "tool"},
		"a file becomes a folder":                  {old: "tool", added: "tool/main.txt"},
		"a folder that also holds an ignored file": {old: "tool/main.txt", added: "tool", ignored: "tool/.env"},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			path, _, _ := fx.regenerated(t)
			oldTip := commitIn(t, path, filepath.FromSlash(tc.old))
			target := fx.seedCommit(t, filepath.FromSlash(tc.added))
			wtMustGit(t, filepath.Join(fx.Base, "seed"), "push", "--force", "origin", "main:refs/heads/"+resetTestBranch)
			if tc.ignored != "" {
				wtWrite(t, filepath.Join(fx.MainRepo, ".git", "info", "exclude"), ".env\n")
				wtWrite(t, filepath.Join(path, filepath.FromSlash(tc.ignored)), "SECRET=mine\n")
			}

			res, err := ensureWorktree(context.Background(), fx.resetReq())
			if tc.ignored != "" {
				assertEnsureRule(t, err, ruleResetBlockedIgnoredOverwrite)
				assertNotReset(t, fx, res, oldTip)
				return
			}
			if err != nil || !res.BranchReset || res.Head != target || res.Dirty {
				t.Fatalf("res = %+v, %v; want the branch moved to %s", res, err, target)
			}
			if body, err := os.ReadFile(filepath.Join(path, filepath.FromSlash(tc.added))); err != nil || len(body) == 0 {
				t.Fatalf("%s reads %q, %v; want the target's file", tc.added, body, err)
			}
		})
	}
}

func TestPathsAResetWouldOverwriteIsBounded(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, _, _ := fx.regenerated(t)
	wtWrite(t, filepath.Join(fx.MainRepo, ".git", "info", "exclude"), "*.env\n")
	seed := filepath.Join(fx.Base, "seed")
	for i := range wtMaxDirtySample + 3 {
		name := fmt.Sprintf("%02d.env", i)
		wtWrite(t, filepath.Join(path, name), "mine\n")
		wtWrite(t, filepath.Join(seed, name), "theirs\n")
	}
	target := fx.seedCommit(t, "last.txt")
	wtMustGit(t, fx.MainRepo, "fetch", "origin")
	got, err := pathsAResetWouldOverwrite(context.Background(), path, "HEAD", target, func(string) bool { return false })
	if err != nil || len(got) != wtMaxDirtySample {
		t.Fatalf("paths = %q, %v; want the first %d", got, err, wtMaxDirtySample)
	}
}

func TestEnsureResetMakesNoRescueBranchForATipOnTheRemote(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, _, target := fx.regenerated(t)
	wtMustGit(t, path, "push", "origin", "HEAD:refs/heads/someone-elses-copy")

	res, err := ensureWorktree(context.Background(), fx.resetReq())
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if !res.BranchReset || res.Head != target || res.RescueBranch != "" {
		t.Fatalf("res = %+v, want the branch moved to %s with no rescue branch", res, target)
	}
	if sha := localBranchSha(t, fx, fx.rescueRef()); sha != "" {
		t.Fatalf("a rescue branch was made at %s", sha)
	}
}

func TestEnsureResetWithoutATargetIsRefused(t *testing.T) {
	ctx := context.Background()
	t.Run("an existing worktree", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		created, err := ensureWorktree(ctx, fx.fetchingReq(resetTestBranch))
		if err != nil {
			t.Fatalf("ensure: %v", err)
		}
		req := fx.resetReq()
		req.DefaultBranch = ""
		res, err := ensureWorktree(ctx, req)
		assertEnsureRule(t, err, ruleResetBlockedNoTarget)
		assertNotReset(t, fx, res, created.Head)
	})
	t.Run("a new one is not created", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		req := fx.resetReq()
		req.DefaultBranch = ""
		_, err := ensureWorktree(ctx, req)
		assertEnsureRule(t, err, ruleResetBlockedNoTarget)
		assertNothingCreatedAt(t, fx, fx.wtPath("demo"), resetTestBranch)
	})
}

// `fetch: false` turns off every other fetch of the ensure, never the one a
// reset rests on.
func TestEnsureResetFetchesWhenFetchingIsDisabled(t *testing.T) {
	fx := newWorktreeFixture(t)
	_, _, target := fx.regenerated(t)
	req := fx.resetReq()
	off := false
	req.Fetch = &off
	req.Companions = []worktreeCompanionSpec{{
		MainRepo: fx.MainRepo, Path: fx.wtPath("lib"), DefaultBranch: fx.Default, Remote: "origin",
	}}
	res, err := ensureWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if !res.Fetched || !res.BranchReset || res.Head != target {
		t.Fatalf("res = %+v, want a fetch and a reset to %s", res, target)
	}
	if len(res.Companions) != 1 || !res.Companions[0].FetchSkipped {
		t.Fatalf("companions = %+v, want their own fetch still skipped", res.Companions)
	}
}

// A single-branch clone's general fetch refreshes only its own branch, so the
// tracking refs it holds for others can name a commit the remote has dropped.
func TestEnsureResetNeverUsesATrackingRefTheFetchDidNotRefresh(t *testing.T) {
	narrow := func(t *testing.T) (wtFixture, string, string) {
		t.Helper()
		fx := newWorktreeFixture(t)
		_, oldTip, target := fx.regenerated(t)
		wtMustGit(t, fx.MainRepo, "config", "remote.origin.fetch", "+refs/heads/other:refs/remotes/origin/other")
		wtMustGit(t, fx.Remote, "update-ref", "refs/heads/other", "refs/heads/main")
		if stale := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/remotes/origin/"+resetTestBranch); stale != oldTip {
			t.Fatalf("premise: the tracking ref is at %s, want the discarded %s", stale, oldTip)
		}
		return fx, oldTip, target
	}
	t.Run("the branch is fetched by name", func(t *testing.T) {
		fx, _, target := narrow(t)
		res, err := ensureWorktree(context.Background(), fx.resetReq())
		if err != nil || !res.BranchReset || res.Head != target || res.BranchResetTarget != "origin/"+resetTestBranch {
			t.Fatalf("res = %+v, %v; want it reset to %s", res, err, target)
		}
	})
	t.Run("one the remote deleted is no target", func(t *testing.T) {
		fx, oldTip, target := narrow(t)
		wtMustGit(t, fx.Remote, "update-ref", "-d", "refs/heads/"+resetTestBranch)
		res, err := ensureWorktree(context.Background(), fx.resetReq())
		if err != nil || !res.BranchReset || res.Head != target || res.BranchResetTarget != "origin/main" {
			t.Fatalf("res = %+v, %v; want it reset to origin/main at %s", res, err, target)
		}
		// The stale ref still holds the old tip here, and the remote does not.
		if sha := localBranchSha(t, fx, fx.rescueRef()); sha != oldTip {
			t.Fatalf("the rescue branch is at %q, want %s", sha, oldTip)
		}
	})
}

func TestRemoteFetchesEveryBranch(t *testing.T) {
	fx := newWorktreeFixture(t)
	for _, tc := range []struct {
		refspecs []string
		want     bool
	}{
		{nil, false},
		{[]string{"+refs/heads/*:refs/remotes/origin/*"}, true},
		{[]string{"+refs/pull/*/head:refs/pull/*", "+refs/heads/*:refs/remotes/origin/*"}, true},
		{[]string{"+refs/heads/main:refs/remotes/origin/main"}, false},
		{[]string{"+refs/heads/*:refs/remotes/origin/*", "^refs/heads/feature/*"}, false},
	} {
		_, _ = wtGit(context.Background(), fx.MainRepo, "config", "--unset-all", "remote.origin.fetch")
		for _, r := range tc.refspecs {
			wtMustGit(t, fx.MainRepo, "config", "--add", "remote.origin.fetch", r)
		}
		if got, err := readRemoteSettings(context.Background(), fx.MainRepo, "origin"); err != nil || got.fetchesEveryBranch("origin") != tc.want {
			t.Errorf("%q: %v, %v; want %v", tc.refspecs, got, err, tc.want)
		}
	}
}

func TestEnsureResetNeverMovesAnotherBranch(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, oldTip, _ := fx.regenerated(t)
	wtMustGit(t, path, "switch", "-c", "someone/else")

	res, err := ensureWorktree(context.Background(), fx.resetReq())
	assertEnsureRule(t, err, ruleWrongBranch)
	assertNotReset(t, fx, res, oldTip)
	if sha := localBranchSha(t, fx, "someone/else"); sha != oldTip {
		t.Fatalf("someone/else is at %s, want %s", sha, oldTip)
	}
}

// resetWhileLocked resets the branch the way an ensure does when another git took the
// index lock after the ensure had looked for one (worktree_stale_lock.go). That fails the
// reset on every platform. The lock stays.
func (fx wtFixture) resetWhileLocked(t *testing.T, path string) (lock string, res worktreeEnsureResult, err error) {
	t.Helper()
	wtMustGit(t, fx.MainRepo, "fetch", "origin")
	state, err := wtReadStateStrict(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	lock = gitIndexOf(t, path) + ".lock"
	wtWrite(t, lock, "")
	req, target := fx.resetReq(), "origin/"+resetTestBranch
	_, err = resetWorktreeBranchToRemote(context.Background(), fx.MainRepo, resolvedReq(t, req), req,
		worktreeResetTarget{Ref: target, Sha: wtMustGit(t, fx.MainRepo, "rev-parse", target)}, state, &res)
	return lock, res, err
}

// A reset git could not carry out.
func TestEnsureResetThatDidNotFinishIsReported(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, oldTip, _ := fx.regenerated(t)

	_, res, err := fx.resetWhileLocked(t, path)
	assertEnsureRule(t, err, ruleResetIncomplete)
	for _, want := range []string{oldTip, fx.rescueRef(), "origin/" + resetTestBranch} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the refusal does not name %s: %v", want, err)
		}
	}
	if res.BranchSynced || res.BranchReset {
		t.Fatalf("res = %+v, want no claim of a reset", res)
	}
	if sha := localBranchSha(t, fx, fx.rescueRef()); sha != oldTip {
		t.Fatalf("the rescue branch is at %q, want %s", sha, oldTip)
	}
}

// The caller stops waiting while git is writing files. A git stopped there would
// leave half the target's files and an index lock, and every later ensure would
// refuse that tree as uncommitted work.
func TestResetOutlivesACallerThatStoppedWaiting(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, _, _ := fx.regenerated(t)
	// A filter that says it has started, then takes its time.
	filter := filepath.Join(fx.Base, "filter")
	wtWrite(t, filepath.Join(filter, "slow.sh"), "#!/bin/sh\n: > \"$(dirname \"$0\")/started\"\nsleep 3\ncat\n")
	personsGitSetting(t, "filter.slow.smudge", "sh \""+filepath.ToSlash(filepath.Join(filter, "slow.sh"))+"\"")
	wtWrite(t, filepath.Join(fx.MainRepo, ".git", "info", "attributes"), "slow.txt filter=slow\n")
	target := fx.seedCommit(t, "slow.txt")
	wtMustGit(t, filepath.Join(fx.Base, "seed"), "push", "--force", "origin", "main:refs/heads/"+resetTestBranch)
	wtMustGit(t, fx.MainRepo, "fetch", "origin")

	wt, err := resolveWorktreePath(fx.Root, fx.wtPath("demo"))
	if err != nil {
		t.Fatal(err)
	}
	state, err := wtReadStateStrict(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stopWaiting := context.WithCancel(context.Background())
	defer stopWaiting()
	stopped := make(chan bool, 1)
	go func() {
		for range 600 {
			if _, err := os.Stat(filepath.Join(filter, "started")); err == nil {
				stopWaiting()
				stopped <- true
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		stopped <- false
	}()
	var res worktreeEnsureResult
	after, err := resetWorktreeBranchToRemote(ctx, fx.MainRepo, wt, fx.resetReq(),
		worktreeResetTarget{Ref: "origin/" + resetTestBranch, Sha: target}, state, &res)
	if !<-stopped {
		t.Fatal("premise: the reset never ran the filter")
	}
	if err != nil || !res.BranchReset || after.Head != target || after.Dirty {
		t.Fatalf("res = %+v, after = %+v, %v; want the reset finished", res, after, err)
	}
	if _, err := os.Stat(gitIndexOf(t, path) + ".lock"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the index lock: %v, want none left", err)
	}
	if again, err := ensureWorktree(context.Background(), fx.resetReq()); err != nil || !again.BranchSynced || again.Dirty {
		t.Fatalf("the next ensure = %+v, %v; want a clean, synced branch", again, err)
	}
}

// The move looks at the files itself and starts no file-system monitor in the
// worktree: a configured one may miss an edit, and a daemon would hold the folder.
func TestEnsureResetStartsNoFSMonitor(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, _, target := fx.regenerated(t)
	monitor := filepath.Join(fx.Base, "monitor")
	program, ranLog := filepath.Join(monitor, "fsmonitor.sh"), filepath.Join(monitor, "ran.log")
	wtWrite(t, program, "#!/bin/sh\necho \"$PWD\" >> \"$(dirname \"$0\")/ran.log\"\nexit 1\n")
	if err := os.Chmod(program, 0o755); err != nil {
		t.Fatal(err)
	}
	wtMustGit(t, fx.MainRepo, "config", "core.fsmonitor", filepath.ToSlash(program))
	wtMustGit(t, fx.MainRepo, "status", "--porcelain")
	if err := os.Remove(ranLog); err != nil {
		t.Skipf("this git does not run a core.fsmonitor program (%v), so there is nothing to prove here", err)
	}

	res, err := ensureWorktree(context.Background(), fx.resetReq())
	if err != nil || !res.BranchReset || res.Head != target {
		t.Fatalf("res = %+v, %v; want the branch moved to %s", res, err, target)
	}
	// The fetch in the root checkout may run it there.
	ran, err := os.ReadFile(ranLog)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if strings.Contains(string(ran), filepath.Base(path)+"\n") {
		t.Fatalf("the reset ran the configured fsmonitor program, in:\n%s", ran)
	}
}

func TestEnsureResetIsIgnoredForACompanion(t *testing.T) {
	fx := newWorktreeFixture(t)
	req := fx.resetReq()
	req.Detach = true
	res, err := ensureWorktree(context.Background(), req)
	if err != nil || !res.Detached || res.BranchSynced || res.BranchReset {
		t.Fatalf("res = %+v, %v; want a detached worktree and no reset", res, err)
	}
}

// Contract pin: terminal-service sends and reads these names, and an unknown or
// renamed one is dropped without an error on either side.
func TestBranchResetWireNames(t *testing.T) {
	var req worktreeEnsureRequest
	if err := decodeEnvSetupArgs([]string{`{"resetBranchToRemote":true,"refuseOtherBranch":true}`}, &req); err != nil ||
		!req.ResetBranchToRemote || !req.RefuseOtherBranch {
		t.Fatalf("request = %+v, %v", req, err)
	}

	raw, err := json.Marshal(worktreeEnsureResult{AheadBehindAgainst: "branch", BranchSynced: true, BranchReset: true,
		BranchResetFrom: "a", BranchResetTo: "b", BranchResetTarget: "origin/x", RescueBranch: "aix/rescue/f/r"})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{"aheadBehindAgainst": "branch", "branchSynced": true, "branchReset": true,
		"branchResetFrom": "a", "branchResetTo": "b", "branchResetTarget": "origin/x", "rescueBranch": "aix/rescue/f/r"} {
		if got[key] != want {
			t.Errorf("%s = %v, want %v", key, got[key], want)
		}
	}

	empty, err := json.Marshal(worktreeEnsureResult{})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"branchSynced", "branchReset", "rescueBranch", "aheadBehindAgainst"} {
		if strings.Contains(string(empty), key) {
			t.Errorf("an ensure that reset nothing sends %s: %s", key, empty)
		}
	}
}
