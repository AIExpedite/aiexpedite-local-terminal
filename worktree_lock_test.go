package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// lockWorktree locks the worktree at path as a person does.
func lockWorktree(t *testing.T, fx wtFixture, path, reason string) {
	t.Helper()
	wtMustGit(t, fx.MainRepo, "worktree", "lock", "--reason", reason, path)
}

// runToldCommand runs the git command that a detail tells a person to run, in the folder
// that it names.
func runToldCommand(t *testing.T, detail, command, dir string) {
	t.Helper()
	m := regexp.MustCompile(`run (git ` + command + `(?: "[^"]+")?) in (\S+?)[.,;]?(?: |$)`).FindStringSubmatch(strings.ReplaceAll(detail, "Run git", "run git"))
	if m == nil || !sameFolder(m[2], dir) {
		t.Fatalf("the detail names no %q for %s: %s", command, dir, detail)
	}
	var args []string
	for _, a := range strings.SplitN(strings.TrimPrefix(m[1], "git "), " ", 3) {
		args = append(args, strings.Trim(a, `"`))
	}
	wtMustGit(t, dir, args...)
}

// endedProcess is the number of a process that no longer runs.
func endedProcess(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("git", "version")
	mustDo(t, cmd.Run())
	return cmd.Process.Pid
}

func TestALockIsSomebodysUnlessGitOrAnEndedToolLeftIt(t *testing.T) {
	fx, created := busyFixture(t, "feature/lock-kinds")
	adminDir := adminDirOf(t, fx, created.Path)
	lock := filepath.Join(adminDir, "locked")
	if reason, locked := ownerLock(adminDir); locked {
		t.Fatalf("a worktree without a lock is locked: %q", reason)
	}
	ended := endedProcess(t)
	for _, tc := range []struct {
		text, reason string
		locked       bool
	}{
		{"", "", true},
		{"keep my database\nand the rest\n", "keep my database and the rest", true},
		{strings.Repeat("x", 300), strings.Repeat("x", maxLockReason), true},
		{"initializing", "", false},
		{fmt.Sprintf("claude agent x (pid %d)", ended), "", false},
		{fmt.Sprintf("claude agent x (pid %d)", os.Getpid()), fmt.Sprintf("claude agent x (pid %d)", os.Getpid()), true},
		{fmt.Sprintf("pid %d, started by pid %d", ended, os.Getpid()), fmt.Sprintf("pid %d, started by pid %d", ended, os.Getpid()), true},
		{"pid of the day", "pid of the day", true},
	} {
		mustDo(t, os.WriteFile(lock, []byte(tc.text), 0o644))
		if reason, locked := ownerLock(adminDir); locked != tc.locked || reason != tc.reason {
			t.Errorf("a lock that says %q: %v, %q, want %v, %q", tc.text, locked, reason, tc.locked, tc.reason)
		}
	}
	mustDo(t, os.Remove(lock))
	mustDo(t, os.Mkdir(lock, 0o755))
	if reason, locked := ownerLock(adminDir); !locked || reason == "" {
		t.Errorf("a lock that cannot be read: %v, %q, want it locked", locked, reason)
	}
}

// git's own lock, in a language other than English, with the index written and the lock
// not yet taken away: only the mark of the folder says whose it is.
func TestTheLockOfAnUnfinishedFolderIsNobodys(t *testing.T) {
	fx, created := busyFixture(t, "feature/unfinished-lock")
	adminDir := adminDirOf(t, fx, created.Path)
	lock := filepath.Join(adminDir, "locked")
	mustDo(t, os.WriteFile(lock, []byte("initialisiere"), 0o644))
	before := time.Now().Add(-time.Hour)
	mustDo(t, os.Chtimes(lock, before, before))
	if _, locked := ownerLock(adminDir); !locked {
		t.Fatal("premise: in a finished folder this is a lock that a person gave with git worktree add --lock")
	}
	wt := resolvedReq(t, fx.ensureReq("feature/unfinished-lock"))
	mustDo(t, writeWorktreeMark(wt, makingMarkSuffix, worktreeMark{Since: before}))
	if reason, locked := ownerLock(adminDir); locked {
		t.Fatalf("git's own lock on an unfinished folder is somebody's: %q", reason)
	}
	later := time.Now().Add(time.Hour)
	mustDo(t, os.Chtimes(lock, later, later))
	if _, locked := ownerLock(adminDir); !locked {
		t.Fatal("a lock that came after the folder's record is a person's, also on an unfinished folder")
	}
	res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
	assertKept(t, res, keptReasonUncommittedWork, keptCodeWorktreeLocked, created.Path)
}

func TestRemovalKeepsALockedFolder(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/locked", map[string]string{".gitignore": "*.db\n"}, nil)
	rel := fx.wtPath("demo")
	wtWrite(t, filepath.Join(path, "local.db"), "rows\n")
	lockWorktree(t, fx, path, "keep my database")
	for name, req := range map[string]worktreeRemoveRequest{
		"a removal": fx.removeReq(rel), "a snapshot": fx.snapshotReq(),
		"a confirmed delete": func() worktreeRemoveRequest { r := fx.removeReq(rel); r.DiscardChanges = true; return r }(),
	} {
		res := mustRemove(t, req)
		assertKept(t, res, keptReasonUncommittedWork, keptCodeWorktreeLocked, path)
		if !strings.Contains(res.Detail, "keep my database") || res.ChangesDiscarded {
			t.Fatalf("%s: res = %+v, want the reason of the lock", name, res)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(path, "local.db")); err != nil || string(raw) != "rows\n" {
		t.Fatalf("the ignored file is %q (%v)", raw, err)
	}

	review := reviewOf(t, fx, rel)
	if review.KeptCode != keptCodeWorktreeLocked || review.KeptReason != keptReasonUncommittedWork {
		t.Fatalf("report = %+v, want it to name the lock", review)
	}
	t.Run("the command that it names unlocks it", func(t *testing.T) {
		res := mustRemove(t, fx.removeReq(rel))
		runToldCommand(t, res.Detail, "worktree unlock", fx.MainRepo)
		assertRemoved(t, mustRemove(t, fx.removeReq(rel)), path)
	})
}

// A lock that somebody makes while a removal runs.
func TestALockMadeDuringARemovalKeepsTheFolder(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/late-lock", nil, nil)
	wtWrite(t, filepath.Join(path, "new.txt"), "new\n")
	onRemoveCheck(t, "folder_not_in_use_before_delete", func() { lockWorktree(t, fx, path, "mine") })
	assertSnapshotKept(t, fx, mustRemove(t, fx.snapshotReq()), path, keptCodeWorktreeLocked)
}

func TestDiscardOfALockedFolder(t *testing.T) {
	fx, created := busyFixture(t, "feature/discard-locked")
	rel := fx.wtPath("demo")
	plain := reviewOf(t, fx, rel)
	if want := reviewDigestOf(t, created.Path, *plain.Head); plain.Digest != want || plain.KeptCode != "" {
		t.Fatalf("report = %+v, want the digest %s of a folder without a lock", plain, want)
	}
	lockWorktree(t, fx, created.Path, "one")
	res := mustRemove(t, fx.discardReq(rel, plain))
	assertChangedSinceReview(t, fx, res, created.Path, keptReasonUncommittedWork)
	if res.Report.KeptCode != keptCodeWorktreeLocked {
		t.Fatalf("report = %+v, want the new lock", res.Report)
	}
	first := res.Report
	wtMustGit(t, fx.MainRepo, "worktree", "unlock", created.Path)
	lockWorktree(t, fx, created.Path, "two")
	res = mustRemove(t, fx.discardReq(rel, first))
	assertChangedSinceReview(t, fx, res, created.Path, keptReasonUncommittedWork)

	res = mustRemove(t, fx.discardReq(rel, res.Report))
	assertDiscarded(t, fx, res, created.Path, checkUncommittedDiscarded)
}

func TestTheRecordOfALockedFolderThatIsGoneStays(t *testing.T) {
	fx := newWorktreeFixture(t)
	created, err := ensureWorktree(context.Background(), fx.featureReq(wtTestOldFeatureFolder, "feature/away"))
	mustDo(t, err)
	adminDir := adminDirOf(t, fx, created.Path)
	lockWorktree(t, fx, created.Path, "on my other drive")
	away := filepath.Join(fx.Base, "other-drive")
	mustDo(t, os.Rename(filepath.Dir(created.Path), away))

	_, err = ensureWorktree(context.Background(), fx.featureReq(wtTestOldFeatureFolder, "feature/away"))
	assertEnsureRule(t, err, ruleStaleRecordKeepsWork)
	if !strings.Contains(err.Error(), "on my other drive") {
		t.Fatalf("the refusal does not name the lock: %v", err)
	}
	_, err = ensureWorktree(context.Background(), fx.featureReq(wtTestNewFeatureFolder, "feature/away"))
	assertBranchHeldRefusal(t, err, adminDir)
	if !strings.Contains(err.Error(), "on my other drive") {
		t.Fatalf("the refusal does not name the lock: %v", err)
	}

	req := fx.removeReq(created.Path)
	for _, discard := range []bool{false, true} {
		req.DiscardChanges = discard
		res := mustRemove(t, req)
		if !res.Kept || res.Removed || res.KeptReason != keptReasonUncommittedWork || res.KeptCode != keptCodeWorktreeLocked ||
			!strings.Contains(res.Detail, "on my other drive") || !strings.Contains(res.Detail, "drive that is not connected") {
			t.Fatalf("res = %+v, want the record kept for the lock", res)
		}
	}
	// The drive is back, and everything is as it was.
	mustDo(t, os.Rename(away, filepath.Dir(created.Path)))
	if out := wtMustGit(t, created.Path, "status", "--porcelain"); out != "" {
		t.Fatalf("status = %q", out)
	}
	mustDo(t, os.Rename(filepath.Dir(created.Path), away))
	res := mustRemove(t, req)
	runToldCommand(t, res.Detail, "worktree unlock", fx.MainRepo)
	if res = mustRemove(t, req); !res.Removed || !res.AdminDirRemoved {
		t.Fatalf("res = %+v, want the unlocked record removed", res)
	}
}
