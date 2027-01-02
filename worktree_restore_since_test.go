package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// ─── fixture ────────────────────────────────────────────────────────────────

// sinceReq is the ensure of a server that sent a removal at since and never heard what
// became of it.
func (fx wtFixture) sinceReq(since time.Time) worktreeEnsureRequest {
	req := fx.ensureReq(restoreTestBranch)
	ms := since.UnixMilli()
	req.RestoreSnapshotSince = &ms
	return req
}

// runsWork is uncommitted work of each state: a file that is staged and edited again,
// one that is staged, one that is deleted and one that is new.
func runsWork(t *testing.T, worktree string) {
	t.Helper()
	wtWrite(t, filepath.Join(worktree, "a.txt"), "staged\n")
	wtWrite(t, filepath.Join(worktree, "added.txt"), "added\n")
	wtMustGit(t, worktree, "add", "a.txt", "added.txt")
	wtWrite(t, filepath.Join(worktree, "a.txt"), "edited after it was staged\n")
	wtWrite(t, filepath.Join(worktree, "new", "untracked.txt"), "untracked\n")
	removeAll(t, worktree, "b.txt")
}

const runsWorkStatus = "MM a.txt\x00A  added.txt\x00 D b.txt\x00?? new/untracked.txt\x00"

var runsWorkFiles = map[string]string{"a.txt": "a\n", "b.txt": "b\n"}

func assertRunsWork(t *testing.T, worktree string) {
	t.Helper()
	if got := rawStatus(t, worktree); got != runsWorkStatus {
		t.Fatalf("status = %q, want %q", got, runsWorkStatus)
	}
	if got := wtMustGitRaw(t, worktree, "show", ":a.txt"); got != "staged\n" {
		t.Fatalf("staged a.txt = %q", got)
	}
	assertBody(t, filepath.Join(worktree, "a.txt"), "edited after it was staged\n")
	assertBody(t, filepath.Join(worktree, "added.txt"), "added\n")
	assertBody(t, filepath.Join(worktree, "new", "untracked.txt"), "untracked\n")
}

// unheard is a worktree with runsWork that a removal saved and took away. Nobody read its
// answer: the server knows when it sent it, at since.
func unheard(t *testing.T) (fx wtFixture, path string, saved worktreeRemoveResult, since time.Time) {
	t.Helper()
	since = time.Now()
	fx, path, saved = parked(t, runsWorkFiles, nil, func(worktree string) { runsWork(t, worktree) })
	return fx, path, saved, since
}

// withRunsWork is a worktree with a run's uncommitted work in it, in a repository that
// keeps its refs in files or in tables.
func withRunsWork(t *testing.T, tables bool) (fx wtFixture, path string) {
	t.Helper()
	if !tables {
		fx, path = snapshotFixture(t, restoreTestBranch, runsWorkFiles, map[string]string{"core.autocrlf": "false"})
		runsWork(t, path)
		return fx, path
	}
	fx = newWorktreeFixture(t)
	wtMustGit(t, fx.MainRepo, "config", "core.autocrlf", "false")
	inRefTables(t, fx)
	path = mustEnsure(t, fx.ensureReq(restoreTestBranch)).Path
	for name, body := range runsWorkFiles {
		wtWrite(t, filepath.Join(path, name), body)
	}
	wtMustGit(t, path, "add", "-A")
	wtMustGit(t, path, "commit", "-q", "-m", "files")
	runsWork(t, path)
	return fx, path
}

// stamped gives the saved copy the name it has when it was saved at at.
func (fx wtFixture) stamped(t *testing.T, saved worktreeRemoveResult, at time.Time) worktreeRemoveResult {
	t.Helper()
	old := saved.SnapshotRef
	saved.SnapshotRef = old[:strings.LastIndex(old, "/")+1] + at.UTC().Format(snapshotStampLayout)
	wtMustGit(t, fx.MainRepo, "update-ref", saved.SnapshotRef, saved.SnapshotCommit)
	wtMustGit(t, fx.MainRepo, "update-ref", "-d", old)
	return saved
}

// worktreeMadeAt makes the worktree at path again, clean, as git made it at at.
func (fx wtFixture) worktreeMadeAt(t *testing.T, path string, at time.Time) {
	t.Helper()
	const date = "GIT_COMMITTER_DATE"
	if err := os.Setenv(date, at.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	defer os.Unsetenv(date)
	fx.freshWorktree(t, path)
}

func assertNoneSaved(t *testing.T, res worktreeEnsureResult) {
	t.Helper()
	if want := (worktreeSnapshotRestoreResult{Outcome: snapshotRestoreNoneSaved}); res.SnapshotRestore == nil || *res.SnapshotRestore != want {
		t.Fatalf("snapshotRestore = %+v, want %+v (notes %q)", res.SnapshotRestore, want, res.Notes)
	}
	raw, err := json.Marshal(res)
	if err != nil || !strings.Contains(string(raw), `"snapshotRestore":{"outcome":"none_saved"}`) {
		t.Fatalf("answer = %s, %v", raw, err)
	}
	assertNoSnapshotLeftovers(t)
}

// ─── what comes back ────────────────────────────────────────────────────────

// The removal's answer is lost for good. The folder that is made again finds the copy by
// itself, and asking twice means the same.
func TestEnsureFindsTheWorkOfARemovalNobodyHeardOf(t *testing.T) {
	for _, tables := range []bool{false, true} {
		t.Run(map[bool]string{false: "refs in files", true: "refs in tables"}[tables], func(t *testing.T) {
			since := time.Now()
			fx, path := withRunsWork(t, tables)
			saved := mustRemove(t, fx.snapshotReq())
			assertSnapshotted(t, fx, saved, path)
			refs := snapshotRefsOf(t, fx)

			res := mustEnsure(t, fx.sinceReq(since))
			assertRestored(t, res, saved, false)
			if !res.Created || !res.Dirty {
				t.Fatalf("created %v, dirty %v", res.Created, res.Dirty)
			}
			assertRunsWork(t, path)
			assertNotUnfinished(t, fx, resolvedReq(t, fx.sinceReq(since)))

			files := treeOnDisk(t, path)
			again := mustEnsure(t, fx.sinceReq(since))
			assertRestored(t, again, saved, true)
			if again.Created || !sameFiles(files, treeOnDisk(t, path)) {
				t.Fatalf("the second ensure changed the worktree (created %v)", again.Created)
			}
			assertRunsWork(t, path)
			if got := snapshotRefsOf(t, fx); !slices.Equal(got, refs) {
				t.Fatalf("saved copies = %q, want %q", got, refs)
			}

			// A folder that was never taken away is told from one that was, here too.
			fx.worktreeMadeAt(t, path, since.Add(-time.Hour))
			assertNoneSaved(t, mustEnsure(t, fx.sinceReq(since)))
			if got := rawStatus(t, path); got != "" {
				t.Fatalf("status = %q, want nothing put into the old folder", got)
			}
		})
	}
}

// The app was ended after the folder was taken, before git's record of it went. What is
// staged is in that record too, and the copy has it. Where the copy has not, the record stays.
func TestEnsureFindsTheWorkOfARemovalThatWasCutOff(t *testing.T) {
	for _, tc := range []struct {
		name   string
		seam   *func(string)
		tables bool
		then   func(t *testing.T, fx wtFixture, adminDir string)
		stays  bool // the record does, with what then put into it
	}{
		{name: "after the move", seam: &worktreeRemoveAfterTrashRename},
		{name: "before the record went", seam: &worktreeRemoveBeforeRecordRemoval},
		{name: "before the record went, with refs in tables", seam: &worktreeRemoveBeforeRecordRemoval, tables: true},
		{name: "and the record has the lock of a program that has ended", seam: &worktreeRemoveBeforeRecordRemoval, then: func(t *testing.T, _ wtFixture, adminDir string) {
			wtWrite(t, filepath.Join(adminDir, "locked"), "a tool (pid 4194303)\n")
		}},
		{name: "and the record holds more", seam: &worktreeRemoveBeforeRecordRemoval, then: func(t *testing.T, fx wtFixture, adminDir string) {
			wtMustGit(t, fx.MainRepo, "--git-dir="+adminDir, "update-index", "--force-remove", "a.txt")
		}, stays: true},
		{name: "and the record holds more, with refs in tables", seam: &worktreeRemoveBeforeRecordRemoval, tables: true, then: func(t *testing.T, fx wtFixture, adminDir string) {
			wtMustGit(t, fx.MainRepo, "--git-dir="+adminDir, "update-ref", "refs/worktree/mine", "HEAD")
		}, stays: true},
		{name: "and somebody locked the record", seam: &worktreeRemoveBeforeRecordRemoval, then: func(t *testing.T, _ wtFixture, adminDir string) {
			wtWrite(t, filepath.Join(adminDir, "locked"), "mine\n")
		}, stays: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			since := time.Now()
			fx, path := withRunsWork(t, tc.tables)
			adminDir := adminDirOf(t, fx, path)
			prev := *tc.seam
			*tc.seam = func(string) { panic("the app stops here") }
			func() {
				defer func() {
					*tc.seam = prev
					if recover() == nil {
						t.Fatal("the removal never came to where it is cut off")
					}
				}()
				_, _ = removeWorktree(context.Background(), fx.snapshotReq())
			}()
			name, commit, _ := strings.Cut(snapshotRefsOf(t, fx)[0], " ")
			saved := worktreeRemoveResult{SnapshotRef: name, SnapshotCommit: commit}
			if tc.then != nil {
				tc.then(t, fx, adminDir)
			}
			if tc.stays {
				_, err := ensureWorktree(context.Background(), fx.sinceReq(since))
				assertEnsureRule(t, err, ruleStaleRecordKeepsWork)
				if _, err := os.Stat(filepath.Join(adminDir, "index")); err != nil {
					t.Fatalf("the record was not left alone: %v", err)
				}
				return
			}
			assertRestored(t, mustEnsure(t, fx.sinceReq(since)), saved, false)
			assertRunsWork(t, path)
			assertRestored(t, mustEnsure(t, fx.sinceReq(since)), saved, true)
		})
	}
}

// What was saved since the removal counts, and nothing else does.
func TestEnsureTakesOnlyACopyThatRemovalCanHaveSaved(t *testing.T) {
	t.Run("no copy", func(t *testing.T) {
		fx, path := snapshotFixture(t, restoreTestBranch, nil, nil)
		since := time.Now()
		if res := mustRemove(t, fx.snapshotReq()); !res.Removed || res.SnapshotRef != "" {
			t.Fatalf("removal = %+v, want a clean folder gone", res)
		}
		for _, created := range []bool{true, false} {
			res := mustEnsure(t, fx.sinceReq(since))
			assertNoneSaved(t, res)
			if got := rawStatus(t, path); res.Created != created || got != "" {
				t.Fatalf("created %v, want %v; status %q, want a clean folder", res.Created, created, got)
			}
		}
	})
	t.Run("a copy from before", func(t *testing.T) {
		fx, path, saved, since := unheard(t)
		fx.stamped(t, saved, since.Add(-snapshotClaimSkew-time.Second))
		res := mustEnsure(t, fx.sinceReq(since))
		assertNoneSaved(t, res)
		if got := rawStatus(t, path); got != "" || !res.Created {
			t.Fatalf("created %v, status %q", res.Created, got)
		}
	})
	t.Run("a copy whose time is before by this computer's clock alone", func(t *testing.T) {
		fx, path, saved, since := unheard(t)
		saved = fx.stamped(t, saved, since.Add(-snapshotClaimSkew+time.Second))
		assertRestored(t, mustEnsure(t, fx.sinceReq(since)), saved, false)
		assertRunsWork(t, path)
	})
	t.Run("the newest of several", func(t *testing.T) {
		fx, path, saved, since := unheard(t)
		older := saved
		older.SnapshotCommit = wtMustGit(t, fx.MainRepo, "commit-tree", saved.SnapshotCommit+"^{tree}", "-p", saved.SnapshotCommit+"^", "-m", "older")
		older.SnapshotRef = saved.SnapshotRef[:strings.LastIndex(saved.SnapshotRef, "/")+1] + since.Add(-time.Second).UTC().Format(snapshotStampLayout)
		wtMustGit(t, fx.MainRepo, "update-ref", older.SnapshotRef, older.SnapshotCommit)
		assertRestored(t, mustEnsure(t, fx.sinceReq(since)), saved, false)
		assertRunsWork(t, path)
	})
	t.Run("a copy its owner deleted", func(t *testing.T) {
		fx, path, saved, since := unheard(t)
		if got := mustSendSnapshotDelete(t, worktreeSnapshotDeleteRequest{Root: fx.Root, MainRepo: fx.MainRepo, Path: fx.wtPath("demo"),
			Ref: saved.SnapshotRef, Commit: saved.SnapshotCommit}); !got.Deleted {
			t.Fatalf("delete = %+v", got)
		}
		assertNoneSaved(t, mustEnsure(t, fx.sinceReq(since)))
		if got := rawStatus(t, path); got != "" {
			t.Fatalf("status = %q", got)
		}
	})
}

// The branch got a commit in between, so the copy does not fit. The answer names it, and
// nothing is written.
func TestEnsureNamesAFoundCopyTheBranchMovedAwayFrom(t *testing.T) {
	fx, path, saved, since := unheard(t)
	fx.freshWorktree(t, path)
	commitIn(t, path, "later.txt")
	wtMustGit(t, fx.MainRepo, "worktree", "remove", "--force", path)
	for range 2 {
		res := mustEnsure(t, fx.sinceReq(since))
		assertNotApplied(t, res, saved, snapshotRestoreBranchMoved)
		if res.SnapshotRestore.Commit != saved.SnapshotCommit || rawStatus(t, path) != "" {
			t.Fatalf("snapshotRestore = %+v, status %q, want the copy named and nothing written", res.SnapshotRestore, rawStatus(t, path))
		}
	}
}

// ─── a folder that is there ─────────────────────────────────────────────────

// The removal never came, or its app was ended before the folder moved. The work is where
// it was, and the run goes on with it.
func TestEnsureLeavesAFolderThatWasNeverTakenAwayAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		saved bool
	}{{"the removal never came", false}, {"its app was ended after it made the copy", true}} {
		t.Run(tc.name, func(t *testing.T) {
			since := time.Now()
			fx, path := snapshotFixture(t, restoreTestBranch, runsWorkFiles, map[string]string{"core.autocrlf": "false"})
			fx.worktreeMadeAt(t, path, since.Add(-time.Hour))
			runsWork(t, path)
			if tc.saved {
				crashAfterRef(t, fx)
				wtWrite(t, filepath.Join(path, "later.txt"), "the run went on\n")
			}
			files, status, refs := treeOnDisk(t, path), rawStatus(t, path), snapshotRefsOf(t, fx)
			for range 2 {
				res := mustEnsure(t, fx.sinceReq(since))
				assertNoneSaved(t, res)
				if res.Created || !res.Dirty || rawStatus(t, path) != status || !sameFiles(files, treeOnDisk(t, path)) {
					t.Fatalf("the worktree changed: created %v, status %q, want %q", res.Created, rawStatus(t, path), status)
				}
			}
			if got := snapshotRefsOf(t, fx); !slices.Equal(got, refs) {
				t.Fatalf("saved copies = %q, want %q", got, refs)
			}
		})
	}
}

// When nothing says that the folder is older, it is looked at: git's record of it can be
// without a log, and this computer's clock can be behind the server's.
func TestEnsureLooksWhenTheFoldersAgeIsNotKnown(t *testing.T) {
	fx, path, saved, since := unheard(t)
	for name, prepare := range map[string]func(t *testing.T){
		"no log":                         func(t *testing.T) { removeAll(t, adminDirOf(t, fx, path), "logs/HEAD") },
		"a log that says nothing":        func(t *testing.T) { wtWrite(t, filepath.Join(adminDirOf(t, fx, path), "logs", "HEAD"), "\n") },
		"made just before by this clock": func(t *testing.T) { fx.worktreeMadeAt(t, path, since.Add(-snapshotClaimSkew+2*time.Second)) },
	} {
		t.Run(name, func(t *testing.T) {
			fx.worktreeMadeAt(t, path, since.Add(-time.Hour))
			prepare(t)
			assertRestored(t, mustEnsure(t, fx.sinceReq(since)), saved, false)
			assertRunsWork(t, path)
		})
	}
}

// An ensure made the folder again without the work, and its answer was lost too.
func TestEnsurePutsFoundWorkIntoAFolderMadeInBetween(t *testing.T) {
	fx, path, saved, since := unheard(t)
	mustEnsure(t, fx.ensureReq(restoreTestBranch))
	res := mustEnsure(t, fx.sinceReq(since))
	assertRestored(t, res, saved, false)
	if res.Created {
		t.Fatal("the folder was made again")
	}
	assertRunsWork(t, path)
	assertRestored(t, mustEnsure(t, fx.sinceReq(since)), saved, true)

	// Somebody works in it: their files stay, and the answer names the copy.
	fx.freshWorktree(t, path)
	wtWrite(t, filepath.Join(path, "a.txt"), "mine\n")
	assertNotApplied(t, mustEnsure(t, fx.sinceReq(since)), saved, snapshotRestoreNotClean)
	assertBody(t, filepath.Join(path, "a.txt"), "mine\n")
}

// ─── a look that is not finished ────────────────────────────────────────────

// Not knowing is never answered as "nothing was saved". The ensure fails, leaves no
// folder, and the next one finds the work.
func TestEnsureDoesNotTakeAnUnfinishedLookForNothingSaved(t *testing.T) {
	fx, path, saved, since := unheard(t)
	wt := resolvedReq(t, fx.sinceReq(since))
	refFile := filepath.Join(fx.MainRepo, ".git", filepath.FromSlash(saved.SnapshotRef))
	lists := func(args []string) bool { return slices.Contains(args, "for-each-ref") }
	for name, tc := range map[string]struct {
		fail     func(t *testing.T) (repair func())
		timedOut bool
	}{
		"git cannot list the copies": {fail: func(t *testing.T) func() {
			on := failing(t, false, lists)
			return func() { *on = false }
		}},
		"git's time runs out": {timedOut: true, fail: func(t *testing.T) func() {
			on := true
			stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
				if on && lists(args) {
					return "", "", &wtGitError{Args: args, Err: errors.New("exit status 1"), TimedOut: true}
				}
				return run()
			})
			return func() { on = false }
		}},
		"the copy's file is damaged": {fail: func(t *testing.T) func() {
			wtWrite(t, refFile, "not a commit\n")
			return func() { wtWrite(t, refFile, saved.SnapshotCommit+"\n") }
		}},
	} {
		for _, there := range []bool{false, true} {
			t.Run(name+map[bool]string{true: ", with a folder there"}[there], func(t *testing.T) {
				fx.takeWorktreeAway(t, wt)
				if there {
					fx.freshWorktree(t, path)
				}
				repair := tc.fail(t)
				res, err := ensureWorktree(context.Background(), fx.sinceReq(since))
				if err == nil || res.SnapshotRestore != nil {
					t.Fatalf("snapshotRestore = %+v, err = %v, want an error alone", res.SnapshotRestore, err)
				}
				if tc.timedOut != wtGitTimedOut(err) {
					t.Fatalf("err = %v, timed out %v", err, wtGitTimedOut(err))
				} else if !tc.timedOut {
					assertEnsureRule(t, err, ruleSnapshotRestoreFailed)
				}
				if !strings.Contains(err.Error(), "try again") {
					t.Fatalf("err = %v, want it to say what to do", err)
				}
				if there {
					if got := rawStatus(t, path); got != "" {
						t.Fatalf("status = %q, want the folder as it was", got)
					}
				} else {
					assertNothingLeft(t, fx, wt)
				}
				repair()
				assertRestored(t, mustEnsure(t, fx.sinceReq(since)), saved, false)
				assertRunsWork(t, path)
			})
		}
	}
}

// ─── an ensure that was ended ───────────────────────────────────────────────

// The app is ended while it puts back what it found. The next ensure finishes that, and
// it does not matter which of the two names the copy and which only the time.
func TestEnsureFinishesACutOffRestoreOfFoundWork(t *testing.T) {
	patientRenames(t)
	fx, path, saved, since := unheard(t)
	byTime, byName := fx.sinceReq(since), fx.restoreSnapshotReq(saved)
	wt := resolvedReq(t, byTime)
	for _, tc := range []struct {
		name        string
		first, next worktreeEnsureRequest
	}{
		{"time, then time", byTime, byTime},
		{"time, then name", byTime, byName},
		{"name, then time", byName, byTime},
	} {
		for _, step := range []string{"restoring", "creating", "seeded", "done"} {
			t.Run(tc.name+", new folder, "+step, func(t *testing.T) {
				fx.takeWorktreeAway(t, wt)
				cutRestore(t, tc.first, step)
				assertRestoreMarked(t, wt, saved.SnapshotCommit)
				res := mustEnsure(t, tc.next)
				assertRestored(t, res, saved, false)
				if !res.Created {
					t.Fatal("the ensure that finished the folder did not say that it is new")
				}
				assertRunsWork(t, path)
				assertNotUnfinished(t, fx, wt)
				assertRestored(t, mustEnsure(t, tc.next), saved, true)
			})
		}
		t.Run(tc.name+", folder that was there", func(t *testing.T) {
			fx.freshWorktree(t, path)
			killedRestore(t, tc.first, killBeforeCreating)
			assertPending(t, fx, path, saved.SnapshotCommit)
			assertRestored(t, mustEnsure(t, tc.next), saved, false)
			assertRunsWork(t, path)
			assertPending(t, fx, path, "")
		})
	}

	// Before there was anything to put back, the folder is made again.
	t.Run("before it looked", func(t *testing.T) {
		fx.takeWorktreeAway(t, wt)
		cutRestore(t, byTime, "added")
		res := mustEnsure(t, byTime)
		assertRestored(t, res, saved, false)
		assertRunsWork(t, path)
	})

	// Half of the work is never called a folder, whatever the look says.
	t.Run("the copy is gone", func(t *testing.T) {
		fx.takeWorktreeAway(t, wt)
		cutRestore(t, byTime, "creating")
		files := treeOnDisk(t, path)
		wtMustGit(t, fx.MainRepo, "update-ref", "-d", saved.SnapshotRef)
		_, err := ensureWorktree(context.Background(), byTime)
		assertEnsureRule(t, err, ruleIncompleteKeepsWork)
		if !sameFiles(files, treeOnDisk(t, path)) {
			t.Fatal("the folder changed")
		}
	})
}

// The caller stopped waiting while the work was put back: the next ensure tells it.
func TestEnsureTellsOfFoundWorkToTheNextCaller(t *testing.T) {
	fx, path, saved, since := unheard(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	onRestoreWrite(t, func(string) { cancel() })
	onRestoreCreate(t, func(string) { time.Sleep(time.Second) })
	_, err := ensureWorktree(ctx, fx.sinceReq(since))
	assertEnsureRule(t, err, ruleStillInProgress)
	res := mustEnsure(t, fx.sinceReq(since))
	assertRestored(t, res, saved, false)
	if !res.Created {
		t.Fatal("the next ensure did not say that the folder is new")
	}
	assertRunsWork(t, path)
	assertRestored(t, mustEnsure(t, fx.sinceReq(since)), saved, true)
}

// ─── the request ────────────────────────────────────────────────────────────

func TestEnsureRefusesATimeItCannotLookFrom(t *testing.T) {
	fx := newWorktreeFixture(t)
	now := time.Now()
	for name, tc := range map[string]struct {
		since int64
		also  func(req *worktreeEnsureRequest)
		ok    bool
	}{
		"zero":                   {since: 0},
		"negative":               {since: -now.UnixMilli()},
		"far in the future":      {since: now.Add(24 * time.Hour).UnixMilli()},
		"the largest number":     {since: 1<<63 - 1},
		"with a named copy":      {since: now.UnixMilli(), also: func(req *worktreeEnsureRequest) { req.RestoreSnapshotRef = "refs/x" }},
		"with a reset":           {since: now.UnixMilli(), also: func(req *worktreeEnsureRequest) { req.ResetBranchToRemote = true }},
		"a moment ahead of ours": {since: now.Add(snapshotClaimSkew / 2).UnixMilli(), ok: true},
	} {
		t.Run(name, func(t *testing.T) {
			req := fx.sinceReq(time.UnixMilli(tc.since))
			req.RestoreSnapshotSince = &tc.since
			if tc.also != nil {
				tc.also(&req)
			}
			if tc.ok {
				assertNoneSaved(t, mustEnsure(t, req))
				wtMustGit(t, fx.MainRepo, "worktree", "remove", "--force", resolvedReq(t, req).Abs)
				return
			}
			_, err := ensureWorktree(context.Background(), req)
			assertEnsureRule(t, err, ruleSnapshotSinceInvalid)
			assertNothingLeft(t, fx, resolvedReq(t, req))
		})
	}
	if ruleSnapshotSinceInvalid != "snapshot_since_invalid" {
		t.Errorf("rule = %q", ruleSnapshotSinceInvalid)
	}
}

func TestRestoreSinceOnTheWire(t *testing.T) {
	for args, want := range map[string]int64{`{"restoreSnapshotSince":1798848000123}`: 1798848000123, `{"restoreSnapshotSince":0}`: 0,
		`{"restoreSnapshotSince":null}`: -1, `{}`: -1} {
		var req worktreeEnsureRequest
		if err := decodeEnvSetupArgs([]string{args}, &req); err != nil {
			t.Fatal(err)
		}
		got := int64(-1)
		if req.RestoreSnapshotSince != nil {
			got = *req.RestoreSnapshotSince
		}
		if got != want {
			t.Errorf("%s: since = %d, want %d", args, got, want)
		}
	}
	var req worktreeEnsureRequest
	if err := decodeEnvSetupArgs([]string{`{"restoreSnapshotSince":1.5}`}, &req); err == nil {
		t.Errorf("a time that is no whole number was taken: %+v", req)
	}
}
