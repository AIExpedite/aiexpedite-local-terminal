// File: worktree_removal_answers_test.go
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// ─── how many files, and at which commit ────────────────────────────────────

// The sample of an answer is cut at ten; the number, in the field and in the
// sentence, is not.
func TestKeptAnswerCountsEveryChangedFile(t *testing.T) {
	fx, created := busyFixture(t, "feature/many-files")
	for i := range 25 {
		wtWrite(t, filepath.Join(created.Path, fmt.Sprintf("note-%02d.txt", i)), "n\n")
	}

	res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))

	if !res.Kept || res.KeptReason != keptReasonUncommittedWork || len(res.DirtyPaths) != wtMaxDirtySample {
		t.Fatalf("res = %+v, want kept with a sample of %d", res, wtMaxDirtySample)
	}
	if !strings.Contains(res.Detail, "25 uncommitted") {
		t.Errorf("detail = %q, want all 25 files", res.Detail)
	}
	wire, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var sent struct {
		DirtyCount *int    `json:"dirtyCount"`
		Head       *string `json:"head"`
	}
	if err := json.Unmarshal(wire, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.DirtyCount == nil || *sent.DirtyCount != 25 || sent.Head == nil || *sent.Head != created.Head {
		t.Errorf("sent %s, want dirtyCount 25 and head %s", wire, created.Head)
	}

	t.Run("changed since its review", func(t *testing.T) {
		report := reviewOf(t, fx, fx.wtPath("demo"))
		wtWrite(t, filepath.Join(created.Path, "one-more.txt"), "n\n")
		res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), report))
		if res.KeptCode != keptCodeChangedSinceReview || res.DirtyCount == nil || *res.DirtyCount != 26 || res.Head != created.Head {
			t.Errorf("res = %+v, want 26 files at %s", res, created.Head)
		}
	})
}

// A folder that is kept for another reason says that none of its files changed, and one
// whose status nobody read says no number.
func TestKeptAnswerCountsOnlyWhatWasRead(t *testing.T) {
	fx, created := busyFixture(t, "feature/no-files")
	req := fx.removeReq(fx.wtPath("demo"))
	req.Branch = "feature/another"
	if res := mustRemove(t, req); res.KeptReason != keptReasonBranchMismatch || res.DirtyCount == nil || *res.DirtyCount != 0 || res.Head != created.Head {
		t.Errorf("res = %+v, want kept with no changed file, at %s", res, created.Head)
	}
	prev := removeWorktreeReadState
	removeWorktreeReadState = func(context.Context, string) (wtWorktreeState, error) {
		return wtWorktreeState{}, errors.New("the status cannot be read")
	}
	t.Cleanup(func() { removeWorktreeReadState = prev })
	if res := mustRemove(t, fx.removeReq(fx.wtPath("demo"))); res.KeptReason != keptReasonStateUnreadable || res.DirtyCount != nil || res.Head != "" {
		t.Errorf("res = %+v, want no number and no commit", res)
	}
}

// Another repository in a submodule's place, at the same commit, is no change that git lists. It counts in the
// review, so it does in the answer that keeps the folder.
func TestKeptAnswerCountsARepositoryInASubmodulesPlace(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/foreign")
	other := filepath.Join(sw.fx.Base, "other")
	wtMustGit(t, sw.fx.Base, "clone", "-q", sw.subRemote, other)
	pointGitAt(t, sw.sub, filepath.Join(other, ".git"))
	rel := sw.fx.wtPath("demo")
	seen := reviewOf(t, sw.fx, rel)
	res := mustRemove(t, sw.fx.removeReq(rel))
	if seen.DirtyCount == nil || *seen.DirtyCount != 1 || res.KeptReason != keptReasonUncommittedWork || res.DirtyCount == nil || *res.DirtyCount != 1 {
		t.Errorf("res = %+v, want 1 as its review, %+v", res, seen)
	}
}

// ─── a folder that is held back ─────────────────────────────────────────────

// A folder that stays in the trash for its owner is named by its full path in every later
// answer about its path, whatever else is left of it.
func TestRemovalNamesWhatItHeldBack(t *testing.T) {
	fx, created := busyFixture(t, "feature/held-back")
	stubTrashRenamePause(t)
	onTrashRename(t, func(entry string) { wtWrite(t, filepath.Join(entry, "late.txt"), "late\n") })
	stubTrashRename(t, func(from, to string) error {
		if pathIdentityKey(to) == pathIdentityKey(created.Path) {
			return errors.New("the old path is taken")
		}
		return os.Rename(from, to)
	})
	req := fx.removeReq(fx.wtPath("demo"))
	_, err := removeWorktree(context.Background(), req)
	held := onlyTrashEntry(t, fx.Root)
	if err == nil || !strings.HasSuffix(held, trashHeldSuffix) || !strings.Contains(err.Error(), held) {
		t.Fatalf("err = %v, want %s named", err, held)
	}

	for _, what := range []string{"with its record", "without one"} {
		res := mustRemove(t, req)
		if !res.Removed || !slices.Equal(res.HeldEntries, []string{held}) || !strings.Contains(res.Detail, held) {
			t.Errorf("%s: res = %+v, want removed, and %s named", what, res, held)
		}
	}
	wt, err := resolveWorktreePath(fx.Root, fx.wtPath("demo"))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("one that stands beside its marker", func(t *testing.T) {
		entry := strings.TrimSuffix(held, trashHeldSuffix)
		if err := os.Rename(held, entry); err != nil {
			t.Fatal(err)
		}
		wtWrite(t, held, "kept\n")
		if got := heldTrashFoldersOf(wt); !slices.Equal(got, []string{entry}) {
			t.Errorf("held = %q, want the folder %s", got, entry)
		}
	})
	t.Run("at most twenty", func(t *testing.T) {
		prefix, _ := trashEntryPrefix(wt)
		for i := range maxHeldEntries + 5 {
			if err := os.MkdirAll(filepath.Join(trashDirOf(fx.Root), fmt.Sprintf("%s%08d%s", prefix, i, trashHeldSuffix)), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if res := mustRemove(t, req); len(res.HeldEntries) != maxHeldEntries {
			t.Errorf("%d folders named, want %d", len(res.HeldEntries), maxHeldEntries)
		}
	})
}

// An owner's review answers for what is in the folder now, and a folder with nothing held
// back says nothing of it.
func TestRemovalWithNothingHeldBackSaysNothingOfIt(t *testing.T) {
	fx, _ := busyFixture(t, "feature/nothing-held")
	wire, err := json.Marshal(mustRemove(t, fx.removeReq(fx.wtPath("demo"))))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"heldEntries", "dirtyCount", `"head"`} {
		if strings.Contains(string(wire), key) {
			t.Errorf("%s is in the answer of an ordinary removal: %s", key, wire)
		}
	}
}

// ─── a git that came to no answer ───────────────────────────────────────────

// breakGit leaves, in the place of git, a program that the system refuses to start, until
// the returned func runs: what a computer with no memory left answers.
func breakGit(t *testing.T) (mend func()) {
	t.Helper()
	dir, name := t.TempDir(), "git"
	if runtime.GOOS == "windows" {
		name = "git.exe"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte{0, 1, 2, 3}, 0o755); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	mend = func() { _ = os.Setenv("PATH", path) }
	t.Setenv("PATH", dir)
	return mend
}

// gitLauncher is a copy of the git.exe that Git for Windows puts on PATH, alone in its
// folder: it starts, and the real git does not.
func gitLauncher(t *testing.T) string {
	t.Helper()
	found, err := exec.LookPath("git")
	if err != nil || runtime.GOOS != "windows" {
		t.Skip("only Git for Windows has one")
	}
	var program []byte
	for dir := filepath.Dir(found); program == nil; dir = filepath.Dir(dir) {
		if program, err = os.ReadFile(filepath.Join(dir, "cmd", "git.exe")); err != nil && dir == filepath.Dir(dir) {
			t.Skipf("no cmd\\git.exe above %s", found)
		}
	}
	launcher := filepath.Join(t.TempDir(), "cmd", "git.exe")
	wtWrite(t, launcher, string(program))
	return launcher
}

// A git that never started said nothing, whatever it was to be asked. One that is not
// installed is another matter, and so is a folder that git does not find.
func TestAGitThatCannotStartIsNoAnswer(t *testing.T) {
	_, created := busyFixture(t, "feature/no-memory")
	ctx := context.Background()
	t.Run("a folder that is gone", func(t *testing.T) {
		gone := created.Path + "-gone"
		if _, _, err := runGitCall(ctx, gone, wtGitTimeout, gitCall{}, "", "rev-parse", "HEAD"); err == nil || wtGitTimedOut(err) {
			t.Errorf("err = %v, want git's own refusal", err)
		}
	})
	t.Run("git is not installed", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if _, _, err := runGitCall(ctx, created.Path, wtGitTimeout, gitCall{}, "", "rev-parse", "HEAD"); err == nil || wtGitTimedOut(err) ||
			!strings.Contains(err.Error(), "git is not on PATH") {
			t.Errorf("err = %v, want it said that git is missing", err)
		}
	})
	t.Run("the git.exe that starts the real one", func(t *testing.T) {
		launcher := gitLauncher(t)
		t.Setenv("PATH", filepath.Dir(launcher))
		t.Setenv("LC_ALL", "C")
		_, _, err := runGitCall(ctx, created.Path, wtGitTimeout, gitCall{}, "", "rev-parse", "HEAD")
		if !wtGitTimedOut(err) || gitSaidNo(err) || gitConfigKeyAbsent(err) || !strings.Contains(err.Error(), "could not be started just now: error launching git") {
			t.Errorf("err = %v, want a git that could not be started, and no \"no\"", err)
		}
	})
	mend := breakGit(t)
	defer mend()
	_, _, err := runGitCall(ctx, created.Path, wtGitTimeout, gitCall{}, "", "rev-parse", "HEAD")
	if !wtGitTimedOut(err) || !strings.Contains(err.Error(), "could not be started") || strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v, want a git that could not be started", err)
	}
	if said := worktreeGitDetail(created.Path, err); !strings.Contains(said, "could not be started") || strings.Contains(said, "timed out") {
		t.Errorf("detail = %q, want a git that could not be started", said)
	}
}

// From whichever check of a removal on git cannot start, the folder is in use as far as
// the answer goes: nobody is asked about it, and it is tried again.
func TestRemovalIsBusyWhenGitCannotStart(t *testing.T) {
	fx, created := busyFixture(t, "feature/no-memory-removal")
	wtWrite(t, filepath.Join(created.Path, "mine.txt"), "mine\n")
	report := reviewOf(t, fx, fx.wtPath("demo"))
	review := fx.removeReq(fx.wtPath("demo"))
	review.ReportOnly = true
	assertBusy := func(t *testing.T, req worktreeRemoveRequest) {
		t.Helper()
		res, err := removeWorktree(context.Background(), req)
		if err != nil {
			t.Fatalf("err = %v, want a busy answer", err)
		}
		assertRemoveBusy(t, res, worktreeBusyStatusTimeout)
		if !strings.Contains(res.Detail, "could not be started") {
			t.Errorf("detail = %q, want it said that git did not start", res.Detail)
		}
	}
	for name, req := range map[string]worktreeRemoveRequest{
		"a removal": fx.removeReq(fx.wtPath("demo")), "a snapshot": fx.snapshotReq(), "a review": review,
		"a discard": fx.discardReq(fx.wtPath("demo"), report), "a folder that is gone": fx.removeReq(fx.wtPath("never")),
	} {
		t.Run(name, func(t *testing.T) {
			defer breakGit(t)()
			assertBusy(t, req)
		})
	}
	prev := worktreeRemoveBeforeCheck
	t.Cleanup(func() { worktreeRemoveBeforeCheck = prev })
	for _, check := range []string{"no_operation_in_progress", "no_unmerged_paths", "nothing_unpushed"} {
		t.Run(check, func(t *testing.T) {
			mend := func() {}
			defer func() { mend() }()
			worktreeRemoveBeforeCheck = func(next string) {
				if next == check {
					mend = breakGit(t)
				}
			}
			assertBusy(t, fx.snapshotReq())
		})
	}
	worktreeRemoveBeforeCheck = prev
	t.Run("the snapshot", func(t *testing.T) {
		mend := func() {}
		defer func() { mend() }()
		onSnapshotAdd(t, func(string) { mend = breakGit(t) })
		assertBusy(t, fx.snapshotReq())
	})
	assertNotSnapshotted(t, fx, worktreeRemoveResult{}, created.Path)
}

// The same where a snapshot has no step of its own: the folder is gone, and whether its
// work was saved cannot be read.
func TestRemovalOfAGoneFolderIsBusyWhenItsSnapshotCannotBeLookedFor(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/gone-no-answer", nil, nil)
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
		if slices.Contains(args, "for-each-ref") {
			return "", "", &wtGitError{Args: args, Err: errors.New("exit status 1"), TimedOut: true}
		}
		return run()
	})
	assertRemoveBusy(t, mustRemove(t, fx.snapshotReq()), worktreeBusyStatusTimeout)
	if admin, err := findAdminDirForPath(fx.MainRepo, path); err != nil || admin == "" {
		t.Errorf("its record is %q, %v, want it left", admin, err)
	}
}

// A file so large that git is not done with it in the time of one step: the folder is
// tried again later, and nothing of this attempt is there to be taken for a snapshot.
func TestSnapshotThatOutlastsItsLimitIsBusy(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/large-save", nil, nil)
	filter := filepath.Join(fx.Base, "slow.sh")
	wtWrite(t, filter, "#!/bin/sh\nsleep 30\ncat\n")
	personsGitSetting(t, "filter.slow.clean", "sh \""+filepath.ToSlash(filter)+"\"")
	wtWrite(t, filepath.Join(fx.MainRepo, ".git", "info", "attributes"), "large.bin filter=slow\n")
	wtWrite(t, filepath.Join(path, "large.bin"), "as if it were large\n")
	prev := snapshotRunGit
	killed := 0
	snapshotRunGit = func(ctx context.Context, dir string, timeout time.Duration, env []string, stdin string, args ...string) (string, string, error) {
		if slices.Contains(args, "add") {
			timeout = 2 * time.Second
		}
		out, errOut, err := prev(ctx, dir, timeout, env, stdin, args...)
		if wtGitTimedOut(err) {
			killed++
		}
		return out, errOut, err
	}
	t.Cleanup(func() { snapshotRunGit = prev })

	res := mustRemove(t, fx.snapshotReq())

	if killed != 1 {
		t.Fatalf("%d git calls were stopped, want the add", killed)
	}
	assertRemoveBusy(t, res, worktreeBusyStatusTimeout)
	if !strings.Contains(res.Detail, "not saved this time") || strings.Contains(res.Detail, path) {
		t.Errorf("detail = %q, want what happened, without git's command line", res.Detail)
	}
	assertNotSnapshotted(t, fx, res, path)
}

// ─── HEAD, and what git did not say of it ───────────────────────────────────

// failStateRead has the state read's git call sub fail, with an error of git's own that is
// not its "no".
func failStateRead(t *testing.T, sub string) (failed *int) {
	t.Helper()
	prev, failed := wtReadStateGit, new(int)
	wtReadStateGit = func(ctx context.Context, dir string, args ...string) (string, error) {
		if args[0] == sub {
			*failed++
			return prev(ctx, dir, "symbolic-ref", "--no-such-option-of-git", "HEAD")
		}
		return prev(ctx, dir, args...)
	}
	t.Cleanup(func() { wtReadStateGit = prev })
	return failed
}

// "wrong_branch" ends a run, and so does a folder without a commit. An ensure says either
// only when git did.
func TestEnsureAsksAgainWhenTheBranchCannotBeRead(t *testing.T) {
	fx, created := busyFixture(t, "feature/misread")
	req := fx.ensureReq("feature/misread")
	req.RefuseOtherBranch = true
	for _, sub := range []string{"rev-parse", "symbolic-ref"} {
		for _, refuses := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, refuseOtherBranch %v", sub, refuses), func(t *testing.T) {
				failed := failStateRead(t, sub)
				req := req
				req.RefuseOtherBranch = refuses
				res, err := ensureWorktree(context.Background(), req)
				if *failed == 0 {
					t.Fatal("the premise never ran")
				}
				if err == nil || worktreePolicyRuleOf(err) != "" || !strings.Contains(err.Error(), "could not be read") {
					t.Errorf("res = %+v, err = %v, want an error without a rule", res, err)
				}
			})
		}
	}
	if res, err := ensureWorktree(context.Background(), req); err != nil || res.Branch != "feature/misread" {
		t.Fatalf("the next ensure = %+v, %v", res, err)
	}
	wtMustGit(t, created.Path, "checkout", "-q", "--detach")
	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleWrongBranch)
	// A branch that git says has no commit is an answer.
	wtMustGit(t, created.Path, "symbolic-ref", "HEAD", "refs/heads/feature/empty")
	req.RefuseOtherBranch = false
	if res, err := ensureWorktree(context.Background(), req); err != nil || res.Head != "" || res.Branch != "feature/empty" {
		t.Errorf("res = %+v, err = %v, want the branch and no commit", res, err)
	}
}

// The same between two looks of a reset: what could not be read has not moved.
func TestResetAsksAgainWhenTheBranchCannotBeRead(t *testing.T) {
	_, created := busyFixture(t, "feature/misread-reset")
	before, err := wtReadStateStrict(context.Background(), created.Path)
	if err != nil {
		t.Fatal(err)
	}
	failStateRead(t, "symbolic-ref")
	if err := stillWhereRead(context.Background(), created.Path, before); err == nil || worktreePolicyRuleOf(err) != "" {
		t.Errorf("err = %v, want an error without a rule", err)
	}
}

// A call that failed before git ran, for any reason, and a status that git then read: the
// commit is not "unreadable", which would keep the folder for its owner.
func TestRemovalIsBusyWhenItsHeadReadDidNotReachGit(t *testing.T) {
	fx, created := busyFixture(t, "feature/head-misread")
	wtWrite(t, filepath.Join(created.Path, "note.txt"), "n\n")
	prev := wtReadStateGit
	wtReadStateGit = func(ctx context.Context, dir string, args ...string) (string, error) {
		if args[0] == "rev-parse" {
			return "", errors.New("fork/exec git.exe: Not enough memory resources are available to process this command.")
		}
		return prev(ctx, dir, args...)
	}
	t.Cleanup(func() { wtReadStateGit = prev })
	assertRemoveBusy(t, mustRemove(t, fx.snapshotReq()), worktreeBusyStatusTimeout)
	wtReadStateGit = prev
	assertSnapshotted(t, fx, mustRemove(t, fx.snapshotReq()), created.Path)
}
