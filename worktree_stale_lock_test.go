// File: worktree_stale_lock_test.go
// -----------------------------------------------------------------------------
// The lock files that a dead git leaves in a worktree (worktree_stale_lock.go). With
// real git: each lock here stops the commit it is said to stop.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// leaveLock writes a lock file as a git would have left it that long ago.
func leaveLock(t *testing.T, path string, age time.Duration) {
	t.Helper()
	wtWrite(t, path, "")
	then := time.Now().Add(-age)
	if err := os.Chtimes(path, then, then); err != nil {
		t.Fatal(err)
	}
}

// gitsRunning makes these the gits that run on the computer, which has a git of its own
// running more often than not.
func gitsRunning(t *testing.T, running ...gitProcess) {
	t.Helper()
	setForTest(t, &gitProcesses, func(context.Context, time.Time) ([]gitProcess, error) { return running, nil })
}

// impatient shortens the wait for a git to end.
func impatient(t *testing.T, patience time.Duration) {
	t.Helper()
	setForTest(t, &gitLockPatience, patience)
	setForTest(t, &gitLockPause, 20*time.Millisecond)
}

// standing is a worktree of the branch that was made before, and its git record.
func (fx wtFixture) standing(t *testing.T, branch string) (req worktreeEnsureRequest, path, record string) {
	t.Helper()
	req = fx.ensureReq(branch)
	path = mustEnsureRes(t, req).Path
	return req, path, adminDirOf(t, fx, path)
}

func tryCommit(path string) error {
	_, err := wtGit(context.Background(), path, "commit", "-q", "--allow-empty", "-m", "work")
	return err
}

func movedAside(t *testing.T, record, name string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(record, name+".stale-*"))
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func assertThere(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("%s: %v, want it untouched", path, err)
	}
}

func TestALockThatADeadGitLeftIsMovedAside(t *testing.T) {
	for _, tc := range []struct {
		name, aside string
		lock        func(shared, record string) string
	}{
		{"index.lock", "index.lock", func(_, record string) string { return filepath.Join(record, "index.lock") }},
		{"HEAD.lock", "HEAD.lock", func(_, record string) string { return filepath.Join(record, "HEAD.lock") }},
		{"x.lock", "branch.lock", func(shared, _ string) string { return filepath.Join(shared, "refs", "heads", "feature", "x.lock") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			req, path, record := fx.standing(t, "feature/x")
			gitsRunning(t)
			lock := tc.lock(filepath.Join(fx.MainRepo, ".git"), record)
			leaveLock(t, lock, 3*time.Hour)
			if err := tryCommit(path); err == nil {
				t.Fatal("premise: the lock stops no commit")
			}

			res := mustEnsureRes(t, req)
			want := "A git program that had stopped left " + tc.name + " in this folder, written 3 hours ago. It was moved aside, so commits work again."
			if !slices.Contains(res.Notes, want) {
				t.Errorf("notes = %q, want %q", res.Notes, want)
			}
			if err := tryCommit(path); err != nil {
				t.Errorf("a commit still fails: %v", err)
			}
			aside := movedAside(t, record, tc.aside)
			if len(aside) != 1 || !regexp.MustCompile(`\.stale-\d{8}T\d{6}Z$`).MatchString(aside[0]) {
				t.Errorf("moved aside as %q", aside)
			}
			// git must not take the file for a branch.
			if out := wtMustGitRaw(t, fx.MainRepo, "for-each-ref", "refs/heads"); strings.Contains(out, "stale") {
				t.Errorf("branches = %q", out)
			}
			if again := mustEnsureRes(t, req); len(again.Notes) != 0 {
				t.Errorf("the next ensure says %q", again.Notes)
			}
		})
	}
}

// What the ensure pays when nothing is left: no look at the running programs, and no
// git call more than before.
func TestAWorktreeWithoutALockCostsNoLookAtTheProcesses(t *testing.T) {
	fx := newWorktreeFixture(t)
	req, _, _ := fx.standing(t, "feature/x")
	setForTest(t, &gitProcesses, func(context.Context, time.Time) ([]gitProcess, error) {
		t.Error("the running programs were listed")
		return nil, nil
	})
	calls := gitCalls(t, func() { mustEnsureRes(t, req) })
	n := 0
	for _, c := range calls {
		n += c
	}
	t.Logf("git calls of a reused folder: %d %v", n, calls)
	if want := 10; n != want {
		t.Errorf("%d git calls, want the %d of before", n, want)
	}
}

func TestAYoungLockIsWaitedFor(t *testing.T) {
	t.Run("gone in time", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		req, _, record := fx.standing(t, "feature/x")
		impatient(t, time.Minute)
		lock := filepath.Join(record, "index.lock")
		leaveLock(t, lock, 30*time.Second)
		time.AfterFunc(300*time.Millisecond, func() { _ = os.Remove(lock) })
		if res := mustEnsureRes(t, req); len(res.Notes) != 0 {
			t.Fatalf("notes = %q, want none", res.Notes)
		}
	})
	t.Run("another git's by now", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		req, _, record := fx.standing(t, "feature/x")
		impatient(t, time.Minute)
		lock := filepath.Join(record, "index.lock")
		leaveLock(t, lock, 30*time.Second)
		time.AfterFunc(300*time.Millisecond, func() { leaveLock(t, lock, 0) })
		if res := mustEnsureRes(t, req); len(res.Notes) != 0 {
			t.Fatalf("notes = %q, want none", res.Notes)
		}
		assertThere(t, lock)
	})
	t.Run("stays", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		req, _, record := fx.standing(t, "feature/x")
		impatient(t, 100*time.Millisecond)
		lock := filepath.Join(record, "index.lock")
		leaveLock(t, lock, 40*time.Second)
		_, err := ensureWorktree(context.Background(), req)
		assertEnsureRule(t, err, ruleStillInProgress)
		if !regexp.MustCompile(`: git is at work in this folder \(index\.lock, written 4\d seconds ago\)\. AI Expedite tries again\. ` +
			`If no git is running, it clears this by itself after 10 minutes\.$`).MatchString(err.Error()) {
			t.Errorf("the refusal says %q", err)
		}
		assertThere(t, lock)
		if moved := movedAside(t, record, "index.lock"); len(moved) != 0 {
			t.Errorf("moved aside: %q", moved)
		}
	})
	t.Run("the command ends first", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		req, _, record := fx.standing(t, "feature/x")
		impatient(t, time.Hour)
		leaveLock(t, filepath.Join(record, "index.lock"), 40*time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err := ensureWorktree(ctx, req)
		assertEnsureRule(t, err, ruleStillInProgress)
		if !strings.Contains(err.Error(), "index.lock") {
			t.Errorf("the refusal says %q", err)
		}
	})
}

// A computer that lost power a minute ago: nothing from before can still be at work.
func TestALockFromBeforeTheComputerStartedIsMovedAside(t *testing.T) {
	fx := newWorktreeFixture(t)
	req, path, record := fx.standing(t, "feature/x")
	gitsRunning(t)
	setForTest(t, &computerStarted, func(context.Context) (time.Time, error) { return time.Now().Add(-30 * time.Second), nil })
	leaveLock(t, filepath.Join(record, "index.lock"), time.Minute)
	if res := mustEnsureRes(t, req); len(res.Notes) != 1 || !strings.Contains(res.Notes[0], "written 1 minute ago") {
		t.Fatalf("notes = %q", res.Notes)
	}
	if err := tryCommit(path); err != nil {
		t.Fatal(err)
	}
}

// A git that waits for its input, in folder. It has started before this returns.
func gitAtWork(t *testing.T, folder string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("git", "cat-file", "--batch")
	cmd.Dir = folder
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Wait() })
	if _, err := io.WriteString(in, "HEAD\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := out.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	return cmd
}

// The list of the running programs, as the system gives it.
func TestAnOldLockIsLeftWhileAGitThatMayHoldItRuns(t *testing.T) {
	fx := newWorktreeFixture(t)
	req, path, record := fx.standing(t, "feature/x")
	impatient(t, 50*time.Millisecond)
	lock := filepath.Join(record, "index.lock")
	shared := filepath.Join(fx.MainRepo, ".git")
	here, elsewhere := gitAtWork(t, path), gitAtWork(t, filepath.Join(fx.Base, "seed"))

	running, err := listGitProcesses(context.Background(), time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	find := func(cmd *exec.Cmd) gitProcess {
		i := slices.IndexFunc(running, func(p gitProcess) bool { return int(p.pid) == cmd.Process.Pid })
		if i < 0 {
			t.Fatalf("the git %d is not among %+v", cmd.Process.Pid, running)
		}
		return running[i]
	}
	one, other := find(here), find(elsewhere)
	if one.worksElsewhere(shared) || !other.worksElsewhere(shared) {
		t.Fatalf("in the worktree: %+v, in another repository: %+v", one, other)
	}
	if since := time.Since(one.started); since < 0 || since > time.Hour {
		t.Errorf("the git started %s ago", since)
	}

	gitsRunning(t, other, one)
	setForTest(t, &computerStarted, func(context.Context) (time.Time, error) { return time.Now().Add(time.Hour), nil })
	leaveLock(t, lock, 0)
	_, err = ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleStillInProgress)
	for _, want := range []string{"index.lock", "goes on once that git has ended", "process number"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal says %q, want it to hold %q", err, want)
		}
	}
	assertThere(t, lock)

	// Written long before that git started, it is nobody's.
	leaveLock(t, lock, 3*time.Hour)
	if res := mustEnsureRes(t, req); len(res.Notes) != 1 {
		t.Fatalf("notes = %q", res.Notes)
	}
}

func TestAnOldLockIsLeftWhenTheProgramsCannotBeListed(t *testing.T) {
	fx := newWorktreeFixture(t)
	req, _, record := fx.standing(t, "feature/x")
	impatient(t, 50*time.Millisecond)
	setForTest(t, &gitProcesses, func(context.Context, time.Time) ([]gitProcess, error) { return nil, errors.New("not allowed") })
	lock := filepath.Join(record, "index.lock")
	leaveLock(t, lock, 3*time.Hour)
	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleStillInProgress)
	if !strings.Contains(err.Error(), "could not be read (not allowed)") || !strings.Contains(err.Error(), "delete "+lock) {
		t.Errorf("the refusal says %q", err)
	}
	assertThere(t, lock)
}

func TestWhichGitWorksElsewhere(t *testing.T) {
	fx := newWorktreeFixture(t)
	_, path, _ := fx.standing(t, "feature/x")
	shared, other := filepath.Join(fx.MainRepo, ".git"), filepath.Join(fx.Base, "seed")
	for _, tc := range []struct {
		name      string
		git       gitProcess
		elsewhere bool
	}{
		{"nothing is known of it", gitProcess{}, false},
		{"in the worktree", gitProcess{dir: path, args: []string{"git", "commit"}}, false},
		{"in the clone", gitProcess{dir: fx.MainRepo}, false},
		{"in another repository", gitProcess{dir: other}, true},
		{"sent to another repository", gitProcess{args: []string{"git", "-c", "a=b", "-C", other, "log"}}, true},
		{"sent here from another repository", gitProcess{dir: other, args: []string{"git", "-C", path, "log"}}, false},
		{"sent here by a relative path", gitProcess{dir: other, args: []string{"git", "-C", "..", "-C", "root/demo", "log"}}, false},
		{"another git folder", gitProcess{dir: other, args: []string{"git", "--git-dir=" + shared, "log"}}, false},
		{"in no repository", gitProcess{dir: fx.Base}, false},
		{"the file system monitor", gitProcess{dir: path, args: []string{"git", "fsmonitor--daemon", "run"}}, true},
		{"only the word", gitProcess{dir: path, args: []string{"git", "log", "fsmonitor--daemon"}}, false},
	} {
		if got := tc.git.worksElsewhere(shared); got != tc.elsewhere {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.elsewhere)
		}
	}
}

// Another git takes the lock between the last look and the move.
func TestALockReplacedAtTheLastMomentGoesBack(t *testing.T) {
	fx := newWorktreeFixture(t)
	req, _, record := fx.standing(t, "feature/x")
	gitsRunning(t)
	leaveLock(t, filepath.Join(record, "index.lock"), 3*time.Hour)
	setForTest(t, &gitLockBeforeMove, func(path string) { wtWrite(t, path, "the new git's") })
	if res := mustEnsureRes(t, req); len(res.Notes) != 0 {
		t.Errorf("notes = %q, want none", res.Notes)
	}
	if raw, err := os.ReadFile(filepath.Join(record, "index.lock")); err != nil || string(raw) != "the new git's" {
		t.Errorf("index.lock = %q, %v", raw, err)
	}
	if moved := movedAside(t, record, "index.lock"); len(moved) != 0 {
		t.Errorf("moved aside: %q", moved)
	}
}

// The locks of the person's clone stay, whatever their age.
func TestTheLocksOfTheCloneAreNotTouched(t *testing.T) {
	fx := newWorktreeFixture(t)
	req, _, _ := fx.standing(t, "feature/x")
	gitsRunning(t)
	shared := filepath.Join(fx.MainRepo, ".git")
	var locks []string
	for _, name := range []string{"packed-refs.lock", "config.lock", "shallow.lock", "index.lock", "HEAD.lock", "refs/heads/main.lock"} {
		locks = append(locks, filepath.Join(shared, filepath.FromSlash(name)))
		leaveLock(t, locks[len(locks)-1], 3*time.Hour)
	}
	if res := mustEnsureRes(t, req); len(res.Notes) != 0 {
		t.Errorf("notes = %q", res.Notes)
	}
	for _, lock := range locks {
		assertThere(t, lock)
	}
}

// A lock that stops the fetch is the clone's. It stays, and the note names it.
func TestAFailedFetchNamesTheLockInItsWay(t *testing.T) {
	fx := newWorktreeFixture(t)
	req := fx.fetchingReq("feature/x")
	mustEnsureRes(t, req)
	wtMustGit(t, filepath.Join(fx.Base, "seed"), "push", "-q", "origin", "main:refs/heads/new")
	lock := filepath.Join(fx.MainRepo, ".git", "refs", "remotes", "origin", "new.lock")
	leaveLock(t, lock, 26*time.Hour)
	res := mustEnsureRes(t, req)
	want := " (" + lock + " was written 1 day ago. If no git is running in this repository, delete that file.)"
	if len(res.Notes) != 2 || !strings.HasPrefix(res.Notes[0], "fetch failed: ") || !strings.HasSuffix(res.Notes[0], want) ||
		res.Notes[1] != "Fetching everything failed, so main was fetched by name." {
		t.Errorf("notes = %q, want the first to end in %q", res.Notes, want)
	}
	assertThere(t, lock)
}

// A companion is not refused for a lock: one that a dead git left is moved aside, and
// one that may be somebody's stays.
func TestACompanionsDeadLockIsMovedAside(t *testing.T) {
	fx := newWorktreeFixture(t)
	req := fx.ensureReq("feature/x")
	req.Companions = []worktreeCompanionSpec{{MainRepo: fx.MainRepo, Path: fx.wtPath("lib"), DefaultBranch: "main", Remote: "origin"}}
	record := adminDirOf(t, fx, mustEnsureRes(t, req).Companions[0].Path)
	gitsRunning(t)
	lock := filepath.Join(record, "index.lock")

	leaveLock(t, lock, time.Second)
	if res := mustEnsureRes(t, req); res.Companions[0].Error != "" || len(res.Notes) != 0 {
		t.Fatalf("res = %+v", res)
	}
	assertThere(t, lock)

	leaveLock(t, lock, time.Hour)
	res := mustEnsureRes(t, req)
	if len(res.Notes) != 1 || !strings.HasPrefix(res.Notes[0], "companion "+filepath.ToSlash(fx.wtPath("lib"))+": A git program that had stopped left index.lock") {
		t.Errorf("notes = %q", res.Notes)
	}
	if _, err := os.Lstat(lock); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the lock: %v, want it gone", err)
	}
}

// An unfinished folder that an older version left is not made again under a git that may
// still be making it, however long that has written nothing.
func TestAnUnfinishedFolderIsLeftWhileAGitMayMakeIt(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	gate := newCheckoutGate(t, fx)
	setForTest(t, &worktreeQuietAfter, 0)
	req, wt := fx.olderHalf(t, gate, "older-a1b2c3d4e5f6", "feature/older")
	gitsRunning(t, gitProcess{pid: 4242, dir: wt.Abs})
	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleStillInProgress)
	if !strings.Contains(err.Error(), "still runs (process number 4242)") {
		t.Errorf("the refusal says %q", err)
	}
	gitsRunning(t)
	if res := mustEnsureRes(t, req); !res.Created {
		t.Errorf("res = %+v, want it made again", res)
	}
}

func TestAgoForPeople(t *testing.T) {
	for age, want := range map[time.Duration]string{
		-time.Hour: "0 seconds", time.Second: "1 second", 59 * time.Second: "59 seconds", time.Minute: "1 minute",
		119 * time.Minute: "1 hour", 47 * time.Hour: "1 day", 400 * 24 * time.Hour: "400 days",
	} {
		if got := agoForPeople(time.Now().Add(-age)); got != want {
			t.Errorf("%s ago = %q, want %q", age, got, want)
		}
	}
}
