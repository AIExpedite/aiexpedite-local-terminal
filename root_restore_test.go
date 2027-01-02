package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func (fx wtFixture) restoreReq(branches ...string) rootRestoreRequest {
	return rootRestoreRequest{
		Root:             fx.Root,
		RepoPath:         fx.MainRepo,
		DefaultBranch:    fx.Default,
		Remote:           "origin",
		RecordedBranches: branches,
		Presence:         "idle",
		// Taken now, because a reading has a shelf life: the restore refuses one
		// older than presenceReadingMaxAge, so a fixture that hard-coded a date
		// would start failing on its own.
		PresenceAt: time.Now().UTC().Format(time.RFC3339),
	}
}

// parkRootOnAPlatformBranch leaves the root checkout where Phase 1 inherits it:
// on a feature branch the author created there, fully pushed and clean.
func parkRootOnAPlatformBranch(t *testing.T, fx wtFixture, branch string) {
	t.Helper()
	wtMustGit(t, fx.MainRepo, "checkout", "-b", branch)
	wtWrite(t, filepath.Join(fx.MainRepo, "feature.txt"), "work\n")
	wtMustGit(t, fx.MainRepo, "add", "-A")
	wtMustGit(t, fx.MainRepo, "commit", "-m", "feature work")
	wtMustGit(t, fx.MainRepo, "push", "-u", "origin", branch)
}

func TestRootRestoreSwitchesWhenEveryConditionHolds(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	parkRootOnAPlatformBranch(t, fx, "feature/left-behind")

	res, err := restoreRootCheckout(ctx, fx.restoreReq("feature/left-behind"))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if !res.Restored || res.Refused {
		t.Fatalf("res = %+v, want restored", res)
	}
	if branch := wtMustGit(t, fx.MainRepo, "symbolic-ref", "--short", "HEAD"); branch != fx.Default {
		t.Fatalf("branch = %q, want %q", branch, fx.Default)
	}
	// Switching away loses nothing: the branch ref still holds the commits.
	if sha := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/feature/left-behind"); sha == "" {
		t.Fatal("the feature branch ref was removed")
	}
	if heldRootUseFenceCount() != 0 {
		t.Fatal("the root-use fence was not released")
	}
}

// TestRootRestoreNeverMatchesABranchByName is the portability rule.
//
// `feature/*` is the single most common hand-rolled branch convention there is,
// so a name test would move other people's branches on most codebases. The
// branch must be looked up in what the platform RECORDED creating.
func TestRootRestoreNeverMatchesABranchByName(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	// A person's own branch that happens to follow the same convention.
	parkRootOnAPlatformBranch(t, fx, "feature/their-own-work")

	// The platform recorded creating a DIFFERENT branch.
	res, err := restoreRootCheckout(ctx, fx.restoreReq("feature/something-else"))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if res.Restored {
		t.Fatal("moved a branch the platform has no record of creating")
	}
	if res.Reason != restoreReasonBranchNotRecorded {
		t.Fatalf("reason = %q, want %q", res.Reason, restoreReasonBranchNotRecorded)
	}
	if branch := wtMustGit(t, fx.MainRepo, "symbolic-ref", "--short", "HEAD"); branch != "feature/their-own-work" {
		t.Fatalf("the checkout moved to %q", branch)
	}
	// And an empty record list never admits anything.
	empty, err := restoreRootCheckout(ctx, fx.restoreReq())
	if err != nil {
		t.Fatal(err)
	}
	if empty.Restored || empty.Reason != restoreReasonBranchNotRecorded {
		t.Fatalf("res = %+v, want refused: no record means not ours", empty)
	}
}

func TestRootRestoreRefusesADirtyRoot(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	parkRootOnAPlatformBranch(t, fx, "feature/dirty-root")
	wtWrite(t, filepath.Join(fx.MainRepo, "uncommitted.txt"), "someone is working\n")

	res, err := restoreRootCheckout(ctx, fx.restoreReq("feature/dirty-root"))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if res.Restored || res.Reason != restoreReasonNotClean {
		t.Fatalf("res = %+v, want refused with %q", res, restoreReasonNotClean)
	}
	if _, serr := os.Stat(filepath.Join(fx.MainRepo, "uncommitted.txt")); serr != nil {
		t.Fatalf("the untracked file was lost: %v", serr)
	}
}

func TestRootRestoreRefusesUnpushedCommits(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	parkRootOnAPlatformBranch(t, fx, "feature/unpushed-root")
	wtWrite(t, filepath.Join(fx.MainRepo, "more.txt"), "more\n")
	wtMustGit(t, fx.MainRepo, "add", "-A")
	wtMustGit(t, fx.MainRepo, "commit", "-m", "not pushed")

	res, err := restoreRootCheckout(ctx, fx.restoreReq("feature/unpushed-root"))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if res.Restored || res.Reason != restoreReasonUnpushedCommits {
		t.Fatalf("res = %+v, want refused with %q", res, restoreReasonUnpushedCommits)
	}
}

func TestRootRestoreRefusesWhilePresenceIsActive(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	parkRootOnAPlatformBranch(t, fx, "feature/person-is-here")

	for _, presence := range []string{"active", "", "unknown"} {
		req := fx.restoreReq("feature/person-is-here")
		req.Presence = presence
		res, err := restoreRootCheckout(ctx, req)
		if err != nil {
			t.Fatalf("restore: %v", err)
		}
		if res.Restored || res.Reason != restoreReasonPresenceActive {
			t.Fatalf("presence %q: res = %+v, want refused", presence, res)
		}
	}
}

// TestRootRestoreAbortsWhenTheFenceIsHeld: the decision and the change happen
// inside ONE claim, so a restore that cannot acquire the fence aborts rather
// than proceeding on a stale read.
func TestRootRestoreAbortsWhenTheFenceIsHeld(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	parkRootOnAPlatformBranch(t, fx, "feature/contended")

	release, ok := acquireRootUseFence(fx.MainRepo)
	if !ok {
		t.Fatal("could not take the fence for the test")
	}
	defer release()

	res, err := restoreRootCheckout(ctx, fx.restoreReq("feature/contended"))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if res.Restored || res.Reason != restoreReasonFenceUnavailable {
		t.Fatalf("res = %+v, want aborted with %q", res, restoreReasonFenceUnavailable)
	}
	if branch := wtMustGit(t, fx.MainRepo, "symbolic-ref", "--short", "HEAD"); branch != "feature/contended" {
		t.Fatalf("the checkout moved to %q while the fence was held", branch)
	}
}

func TestRootRestoreRefusesWhileAGitOperationIsInProgress(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	parkRootOnAPlatformBranch(t, fx, "feature/locked")
	gitDir, _, ok := resolveGitDirs(fx.MainRepo)
	if !ok {
		t.Fatal("no git dir")
	}
	if err := os.WriteFile(filepath.Join(gitDir, "index.lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := restoreRootCheckout(ctx, fx.restoreReq("feature/locked"))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if res.Restored || res.Reason != restoreReasonIndexLockPresent {
		t.Fatalf("res = %+v, want refused with %q", res, restoreReasonIndexLockPresent)
	}
}

func TestRootRestoreRefusesAWorktreePath(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/not-a-root"))
	if err != nil {
		t.Fatal(err)
	}
	req := fx.restoreReq("feature/not-a-root")
	req.RepoPath = created.Path
	res, err := restoreRootCheckout(ctx, req)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if res.Restored || res.Reason != restoreReasonInsideAixwt {
		t.Fatalf("res = %+v, want refused with %q", res, restoreReasonInsideAixwt)
	}
}

func TestRootRestoreRefusesAPathOutsideTheRecordedRoot(t *testing.T) {
	fx := newWorktreeFixture(t)
	req := fx.restoreReq("feature/x")
	req.RepoPath = filepath.Join(fx.Base, "seed")
	_, err := restoreRootCheckout(context.Background(), req)
	if err == nil {
		t.Fatal("admitted a checkout outside the recorded root")
	}
	if got := worktreePolicyRuleOf(err); got != rulePathNotUnderRoot {
		t.Fatalf("rule = %q, want %q (%v)", got, rulePathNotUnderRoot, err)
	}
}

// A restore moves a checkout only when the root the command names holds it, reached from
// there through no link, and only in a repository this computer lets the platform use.
func TestRootRestoreLeavesACheckoutThatIsNotItsToMove(t *testing.T) {
	const branch = "feature/left-behind"
	for name, tc := range map[string]struct {
		change func(t *testing.T, fx wtFixture, req *rootRestoreRequest)
		gate   *repositoryGate
		rule   string
	}{
		"no root": {rule: rulePathRootMissing, change: func(_ *testing.T, _ wtFixture, req *rootRestoreRequest) {
			req.Root = " "
		}},
		"a relative root": {rule: rulePathRootNotAbsolute, change: func(_ *testing.T, _ wtFixture, req *rootRestoreRequest) {
			req.Root = "work"
		}},
		"the checkout is a link": {rule: rulePathComponentIsLink, change: func(t *testing.T, fx wtFixture, req *rootRestoreRequest) {
			req.RepoPath = filepath.Join(fx.Root, "alias")
			makeAbsDirLink(t, req.RepoPath, fx.MainRepo)
		}},
		"a folder above it is a link": {rule: rulePathComponentIsLink, change: func(t *testing.T, fx wtFixture, req *rootRestoreRequest) {
			alias := filepath.Join(fx.Root, "alias")
			makeAbsDirLink(t, alias, filepath.Dir(fx.MainRepo))
			req.RepoPath = filepath.Join(alias, filepath.Base(fx.MainRepo))
		}},
		"a branch that reads as an option": {rule: ruleRefNameUnsafe, change: func(_ *testing.T, _ wtFixture, req *rootRestoreRequest) {
			req.DefaultBranch = "--force"
		}},
		"a remote that reads as an option": {rule: ruleRefNameUnsafe, change: func(_ *testing.T, _ wtFixture, req *rootRestoreRequest) {
			req.Remote = "--upload-pack=x"
		}},
		"a repository nobody allowed": {rule: ruleRepositoryNotAllowed, gate: &repositoryGate{cfg: &Config{EnableAllowList: true}, list: &AllowList{}}},
		"its settings name a program": {rule: ruleRepositorySettings, change: func(t *testing.T, fx wtFixture, _ *rootRestoreRequest) {
			wtMustGit(t, fx.MainRepo, "config", "filter.planted.smudge", "planted")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			parkRootOnAPlatformBranch(t, fx, branch)
			req, ctx := fx.restoreReq(branch), context.Background()
			if tc.change != nil {
				tc.change(t, fx, &req)
			}
			if tc.gate != nil {
				ctx = withRepositoryGate(ctx, *tc.gate)
			}
			res, err := restoreRootCheckout(ctx, req)
			if got := worktreePolicyRuleOf(err); got != tc.rule || res.Restored {
				t.Errorf("rule = %q (%v), restored = %v; want %q and no restore", got, err, res.Restored, tc.rule)
			}
			if at := wtMustGit(t, fx.MainRepo, "symbolic-ref", "--short", "HEAD"); at != branch {
				t.Errorf("the checkout was moved to %q", at)
			}
		})
	}
}

// outsideCheckout is a repository outside the root with the same branches, on branch:
// one that a restore would take for the right one, were it not for where it is.
func (fx wtFixture) outsideCheckout(t *testing.T, branch string) string {
	t.Helper()
	outside := filepath.Join(tempRootDir(t), "outside")
	wtMustGit(t, fx.Base, "clone", "--branch", branch, fx.Remote, outside)
	wtMustGit(t, outside, "branch", fx.Default, "origin/"+fx.Default)
	return outside
}

// A path that named another checkout while it was opened, and the right one again when
// the way there is looked at, gets neither of them moved. What was found out is about the
// other one, also when both are of one repository.
func TestRootRestoreRefusesACheckoutThatWasALinkWhenItWasOpened(t *testing.T) {
	const branch = "feature/left-behind"
	for _, tc := range []struct {
		name string
		// setUp returns the fixture with the checkout to restore, and the other one.
		setUp func(t *testing.T, fx wtFixture) (of wtFixture, other string)
	}{
		{"another repository", func(t *testing.T, fx wtFixture) (wtFixture, string) {
			parkRootOnAPlatformBranch(t, fx, branch)
			return fx, fx.outsideCheckout(t, branch)
		}},
		{"the same repository", func(t *testing.T, fx wtFixture) (wtFixture, string) {
			of, other := fx, filepath.Join(tempRootDir(t), "outside")
			of.MainRepo = filepath.Join(fx.Root, "second")
			wtMustGit(t, fx.MainRepo, "worktree", "add", "-q", "--detach", of.MainRepo)
			parkRootOnAPlatformBranch(t, of, branch)
			wtMustGit(t, fx.MainRepo, "worktree", "add", "-q", "-b", "other", other)
			return of, other
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx, other := tc.setUp(t, newWorktreeFixture(t))
			checkouts := map[string]string{fx.MainRepo: branch, other: wtMustGit(t, other, "symbolic-ref", "--short", "HEAD")}
			moved := fx.MainRepo + "-moved"
			if err := os.Rename(fx.MainRepo, moved); err != nil {
				t.Fatal(err)
			}
			makeAbsDirLink(t, fx.MainRepo, other)
			asked := repositoryWithoutGate
			t.Cleanup(func() { repositoryWithoutGate = asked })
			repositoryWithoutGate = func(*gitRepository) error { // the repository is open by now
				if err := os.Remove(fx.MainRepo); err != nil {
					t.Error(err)
				}
				if err := os.Rename(moved, fx.MainRepo); err != nil {
					t.Error(err)
				}
				return nil
			}

			res, err := restoreRootCheckout(context.Background(), fx.restoreReq(branch))
			if err != nil || res.Restored || res.Reason != restoreReasonStateUnreadable {
				t.Errorf("res = %+v, %v; want refused with %q", res, err, restoreReasonStateUnreadable)
			}
			for checkout, want := range checkouts {
				if at, err := personsGit(checkout, "symbolic-ref", "--short", "HEAD"); strings.TrimSpace(at) != want {
					t.Errorf("%s was moved to %q (%v), want %q", checkout, at, err, want)
				}
			}
		})
	}
}

// What is put in the place of a checkout during a restore is not switched. Windows does
// not let it be put there.
func TestRootRestoreRefusesACheckoutSwappedBeforeTheSwitch(t *testing.T) {
	const branch = "feature/left-behind"
	fx := newWorktreeFixture(t)
	parkRootOnAPlatformBranch(t, fx, branch)
	outside, moved := fx.outsideCheckout(t, branch), fx.MainRepo+"-moved"
	read := wtReadStateGit
	t.Cleanup(func() { wtReadStateGit = read })
	tried, swap := false, error(nil)
	wtReadStateGit = func(ctx context.Context, dir string, args ...string) (string, error) {
		if !tried {
			tried = true
			if swap = os.Rename(fx.MainRepo, moved); swap == nil {
				swap = os.Rename(outside, fx.MainRepo)
			}
		}
		return read(ctx, dir, args...)
	}

	res, err := restoreRootCheckout(context.Background(), fx.restoreReq(branch))
	if runtime.GOOS == "windows" {
		if swap == nil {
			t.Fatal("the checkout could be renamed in the middle of its restore")
		}
		if err != nil || !res.Restored {
			t.Errorf("res = %+v, %v; want the checkout restored where it stayed", res, err)
		}
		return
	}
	if swap != nil {
		t.Fatal(swap)
	}
	if err != nil || res.Restored || res.Reason != restoreReasonStateUnreadable {
		t.Errorf("res = %+v, %v; want refused with %q", res, err, restoreReasonStateUnreadable)
	}
	for _, checkout := range []string{fx.MainRepo, moved} {
		if at := wtMustGit(t, checkout, "symbolic-ref", "--short", "HEAD"); at != branch {
			t.Errorf("%s was moved to %q", checkout, at)
		}
	}
}

func TestRootRestoreIsANoOpOnTheDefaultBranch(t *testing.T) {
	fx := newWorktreeFixture(t)
	res, err := restoreRootCheckout(context.Background(), fx.restoreReq("feature/anything"))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if res.Restored || res.Refused || res.Reason != restoreReasonAlreadyOnDefault {
		t.Fatalf("res = %+v, want a no-op", res)
	}
}

// TestRootRestoreDetachesWhenTheDefaultBranchIsHeldElsewhere mirrors what the
// repo sync already does: a held ref would make the holder's index look
// modified, so the root is detached at the target instead of switched to it.
func TestRootRestoreDetachesWhenTheDefaultBranchIsHeldElsewhere(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	parkRootOnAPlatformBranch(t, fx, "feature/default-held")
	// Another worktree takes the default branch.
	holder := filepath.Join(fx.Base, "holds-main")
	wtMustGit(t, fx.MainRepo, "worktree", "add", holder, fx.Default)

	res, err := restoreRootCheckout(ctx, fx.restoreReq("feature/default-held"))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if !res.Restored || !res.Detached {
		t.Fatalf("res = %+v, want restored by detaching", res)
	}
	target := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/"+fx.Default)
	if res.Head != target {
		t.Fatalf("head = %s, want %s", res.Head, target)
	}
}

func TestRootUseFenceIsExclusiveAndReleasable(t *testing.T) {
	dir := tempRootDir(t)
	release, ok := acquireRootUseFence(dir)
	if !ok {
		t.Fatal("first acquire failed")
	}
	if _, second := acquireRootUseFence(dir); second {
		t.Fatal("the fence is not exclusive")
	}
	if !isRootUseFenced(dir) {
		t.Fatal("isRootUseFenced should report a held fence")
	}
	release()
	release() // idempotent
	if isRootUseFenced(dir) {
		t.Fatal("the fence was not released")
	}
	release2, again := acquireRootUseFence(dir)
	if !again {
		t.Fatal("could not re-acquire after release")
	}
	release2()
	if heldRootUseFenceCount() != 0 {
		t.Fatalf("held fences = %d, want 0", heldRootUseFenceCount())
	}
}
