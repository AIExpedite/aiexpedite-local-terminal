package main

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// takeWorktreeAway removes the worktree at path with git alone, and the mark of its
// making, when it has one.
func (fx wtFixture) takeWorktreeAway(t *testing.T, wt resolvedWorktreePath) {
	t.Helper()
	if _, err := os.Lstat(wt.Abs); err == nil {
		wtMustGit(t, fx.MainRepo, "worktree", "remove", "--force", "--force", wt.Abs)
	}
	if err := removeWorktreeMark(wt, makingMarkSuffix, 0); err != nil {
		t.Fatal(err)
	}
}

// cutRestore kills the app at step of the ensure, and removes the index copies it left,
// which a check for those of a later ensure would find.
func cutRestore(t *testing.T, req worktreeEnsureRequest, step string) {
	t.Helper()
	killAppAt(t, req, step, nil)
	left, _ := filepath.Glob(filepath.Join(GetConfigDir(), snapshotTempPrefix+"*"))
	for _, dir := range left {
		mustComeTrue(t, dir+" can be removed", func() bool { _, err := linkSafeRemoveAll(dir); return err == nil })
	}
}

// assertRestoreMarked checks that wt counts as unfinished, with commit being put back.
func assertRestoreMarked(t *testing.T, wt resolvedWorktreePath, commit string) worktreeMark {
	t.Helper()
	mark, marked := readWorktreeMark(wt, makingMarkSuffix)
	if !marked || mark.Restoring != commit {
		t.Fatalf("marked %v, restoring %q, want %q", marked, mark.Restoring, commit)
	}
	return mark
}

// The app is killed at every step of making a worktree that gets its saved work back.
// Nothing takes the folder away meanwhile, and the next ensure that asks for that work
// finishes it, with its approved files.
func TestRestoreFinishesANewWorktreeThatWasKilled(t *testing.T) {
	patientRenames(t)
	fx, path, saved := parkedEnv(t)
	req := fx.restoreSnapshotReq(saved)
	req.UseWorktreeInclude = true
	wt := resolvedReq(t, req)
	for _, tc := range []struct {
		step string
		// then is what else the computer did before the next ensure.
		then func(t *testing.T)
	}{
		{"restoring", nil},
		{"creating", nil},
		{"creating", func(t *testing.T) { // git was stopped in the middle of a file
			wtWrite(t, filepath.Join(path, ".env"), "TOKEN=the r")
			wtWrite(t, filepath.Join(path, "config", "base.json"), "")
		}},
		{"seeded", nil},
		{"seeded", func(t *testing.T) { // the seeding was stopped in the middle of a file
			wtWrite(t, filepath.Join(path, "config", "local.json"), "{\"lo")
			mark, _ := readWorktreeMark(wt, makingMarkSuffix)
			delete(mark.Digests, "config/local.json")
			if err := writeWorktreeMark(wt, makingMarkSuffix, mark); err != nil {
				t.Fatal(err)
			}
		}},
		{"done", nil},
	} {
		name := tc.step
		if tc.then != nil {
			name += ", in a file"
		}
		t.Run(name, func(t *testing.T) {
			fx.takeWorktreeAway(t, wt)
			cutRestore(t, req, tc.step)
			if tc.then != nil {
				tc.then(t)
			}
			assertRestoreMarked(t, wt, saved.SnapshotCommit)
			assertPending(t, fx, path, "")

			files := treeOnDisk(t, path)
			for what, other := range map[string]worktreeEnsureRequest{
				"without the saved work": includeReq(fx, restoreTestBranch),
				"with another commit": func() worktreeEnsureRequest {
					other := req
					other.RestoreSnapshotCommit = strings.Repeat("a", 40)
					return other
				}(),
			} {
				_, err := ensureWorktree(context.Background(), other)
				if worktreePolicyRuleOf(err) != ruleIncompleteKeepsWork {
					t.Fatalf("an ensure %s answered %v, want %s", what, err, ruleIncompleteKeepsWork)
				}
			}
			for what, remove := range map[string]worktreeRemoveRequest{"removal": fx.removeReq(wt.Rel), "removal with a snapshot": fx.snapshotReq()} {
				if got := mustRemove(t, remove); !got.Kept || got.KeptCode != keptCodeOperationInProgress {
					t.Fatalf("a %s answered %+v, want the folder kept", what, got)
				}
			}
			if !sameFiles(files, treeOnDisk(t, path)) {
				t.Fatal("the folder changed")
			}

			res := mustEnsure(t, req)
			assertRestored(t, res, saved, false)
			if !res.Created || !slices.Equal(res.SeededNow, []string{"config/local.json"}) {
				t.Fatalf("created %v, seededNow = %q (skipped %q)", res.Created, res.SeededNow, skipsOf(res))
			}
			assertBody(t, filepath.Join(path, ".env"), "TOKEN=the run's own\n")
			assertBody(t, filepath.Join(path, "config", "base.json"), "{\"run\":1}\n")
			assertBody(t, filepath.Join(path, "config", "local.json"), "{\"local\":true}\n")
			assertNotUnfinished(t, fx, wt)
			again := mustEnsure(t, req)
			assertRestored(t, again, saved, true)
			if again.Created || len(again.SeededNow)+len(again.SeedSkipped) != 0 {
				t.Fatalf("the next ensure made or seeded it again: %+v", again)
			}
		})
	}
}

// The git that writes the saved files outlives the app. The next ensure ends it, and
// goes on.
func TestRestoreEndsTheGitOfARestoreThatWasKilled(t *testing.T) {
	patientRenames(t)
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, ".gitattributes"), "*.saved filter=gate\n")
		wtWrite(t, filepath.Join(worktree, "a.txt"), "edited\n")
		wtWrite(t, filepath.Join(worktree, "new.saved"), "new\n")
		wtMustGit(t, worktree, "add", "new.saved")
	})
	gate := newCheckoutGate(t, fx)
	for _, existing := range []bool{false, true} {
		req := fx.restoreSnapshotReq(saved)
		wt, suffix := resolvedReq(t, req), makingMarkSuffix
		fx.takeWorktreeAway(t, wt)
		if existing {
			mustEnsure(t, fx.ensureReq(restoreTestBranch))
			suffix = resetMarkSuffix
		}
		gate.close()
		killAppAt(t, req, "", gate.waitReached)
		left := gitLeftAtWork(t, wt, suffix)
		go func() {
			if !existing { // an unfinished one is not waited for
				for probeRecordedProcess(left) == processOurs {
					time.Sleep(20 * time.Millisecond)
				}
			}
			gate.open()
		}()
		res := mustEnsure(t, req)
		if got := res.SnapshotRestore; got == nil || got.Outcome != snapshotRestoreRestored || res.Created == existing {
			t.Fatalf("existing %v: created %v, snapshotRestore = %+v (notes %q)", existing, res.Created, got, res.Notes)
		}
		if got := rawStatus(t, path); got != " M a.txt\x00A  new.saved\x00?? .gitattributes\x00" {
			t.Fatalf("existing %v: status = %q", existing, got)
		}
		assertBody(t, filepath.Join(path, "new.saved"), "new\n")
		assertPending(t, fx, path, "")
	}
}

// What somebody did in the folder after the cut is never written over, and never taken
// for the app's own.
func TestRestoreNeverFinishesANewWorktreeOverSomebodysWork(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "a.txt"), "edited and long\n")
		wtWrite(t, filepath.Join(worktree, "new.txt"), "new\n")
	})
	req := fx.restoreSnapshotReq(saved)
	wt := resolvedReq(t, req)
	for _, tc := range []struct {
		name, step string
		work       func(t *testing.T)
	}{
		{"a saved file has other content", "creating", func(t *testing.T) { wtWrite(t, filepath.Join(path, "a.txt"), "mine\n") }},
		{"a file that was whole is cut short", "seeded", func(t *testing.T) { wtWrite(t, filepath.Join(path, "a.txt"), "edited") }},
		{"another file is edited", "seeded", func(t *testing.T) { wtWrite(t, filepath.Join(path, "b.txt"), "mine\n") }},
		{"another file is new", "creating", func(t *testing.T) { wtWrite(t, filepath.Join(path, "mine.txt"), "mine\n") }},
		{"a commit", "seeded", func(t *testing.T) { commitIn(t, path, "mine.txt") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx.takeWorktreeAway(t, wt)
			wtMustGit(t, fx.MainRepo, "update-ref", "refs/heads/"+restoreTestBranch, saved.SnapshotCommit+"^")
			cutRestore(t, req, tc.step)
			tc.work(t)
			files, status := treeOnDisk(t, path), rawStatus(t, path)
			_, err := ensureWorktree(context.Background(), req)
			assertEnsureRule(t, err, ruleIncompleteKeepsWork)
			if got := rawStatus(t, path); got != status || !sameFiles(files, treeOnDisk(t, path)) {
				t.Fatalf("the worktree changed: status %q, want %q", got, status)
			}
			assertRestoreMarked(t, wt, saved.SnapshotCommit)
			assertNoSnapshotLeftovers(t)
		})
	}
}

// The restore stops because somebody's file stands at a saved one's path. What the
// restore wrote is out again, and their file is not taken away with the worktree.
func TestRestoreThatFailsKeepsSomebodysFileInTheNewWorktree(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "a.txt"), "edited\n")
		wtWrite(t, filepath.Join(worktree, "new.txt"), "new\n")
	})
	req := fx.restoreSnapshotReq(saved)
	onRestoreCreate(t, func(worktree string) { wtWrite(t, filepath.Join(worktree, "new.txt"), "theirs\n") })
	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleSnapshotRestoreFailed)
	assertBody(t, filepath.Join(path, "a.txt"), "a\n")
	if mark := assertRestoreMarked(t, resolvedReq(t, req), ""); len(mark.Files) != 0 {
		t.Fatalf("the mark still names %q", mark.Files)
	}
	_, err = ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleIncompleteKeepsWork)
	if !strings.Contains(err.Error(), "new.txt") {
		t.Fatalf("err = %v, want it to name the file", err)
	}
	assertBody(t, filepath.Join(path, "new.txt"), "theirs\n")
}

// A worktree that cannot be called finished is not answered as one, and its saved work
// stays in it.
func TestRestoreIsNotAnsweredBeforeTheWorktreeIsFinished(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "a.txt"), "edited\n")
	})
	setForTest(t, &worktreeMarkPatience, 0)
	req := fx.restoreSnapshotReq(saved)
	mark, aside := worktreeMarkPath(resolvedReq(t, req), makingMarkSuffix), filepath.Join(fx.Base, "mark")
	prev := worktreeMakingStep
	setForTest(t, &worktreeMakingStep, func(step string) {
		if step == "done" {
			if err := errors.Join(os.Rename(mark, aside), os.Mkdir(mark, 0o755), os.WriteFile(filepath.Join(mark, "x"), nil, 0o644)); err != nil {
				t.Error(err)
			}
		}
	})
	res, err := ensureWorktree(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "could not be removed") {
		t.Fatalf("res = %+v, err = %v, want the worktree not answered", res, err)
	}
	assertBody(t, filepath.Join(path, "a.txt"), "edited\n")

	worktreeMakingStep = prev
	if err := errors.Join(os.RemoveAll(mark), os.Rename(aside, mark)); err != nil {
		t.Fatal(err)
	}
	res = mustEnsure(t, req)
	assertRestored(t, res, saved, false)
	if !res.Created || rawStatus(t, path) != " M a.txt\x00" {
		t.Fatalf("created %v, status %q", res.Created, rawStatus(t, path))
	}
}

// The submodules of a new worktree are checked out before its saved work, so a restore
// that is cut off leaves none of them half made.
func TestRestoreIntoANewWorktreeWithASubmodule(t *testing.T) {
	patientRenames(t)
	sw := newSubmoduleWorktree(t, restoreTestBranch)
	wtWrite(t, filepath.Join(sw.path, "new.txt"), "new\n")
	saved := mustRemove(t, sw.fx.snapshotReq())
	assertSnapshotted(t, sw.fx, saved, sw.path)
	req := sw.fx.restoreSnapshotReq(saved)
	for _, killed := range []bool{false, true} {
		sw.fx.takeWorktreeAway(t, resolvedReq(t, req))
		if killed {
			cutRestore(t, req, "creating")
		}
		res := mustEnsure(t, req)
		assertRestored(t, res, saved, false)
		if !res.Created || res.Submodules == nil || !res.Submodules.Initialised {
			t.Fatalf("killed %v: created %v, submodules %+v", killed, res.Created, res.Submodules)
		}
		if got := rawStatus(t, sw.path); got != "?? new.txt\x00" {
			t.Fatalf("killed %v: status = %q, want only the saved file", killed, got)
		}
	}
}

// A submodule that cannot be checked out is reported as that, and is no reason to leave
// the saved work out.
func TestRestoreBesideASubmoduleThatCannotBeCheckedOut(t *testing.T) {
	patientRenames(t)
	sw := newSubmoduleWorktree(t, restoreTestBranch)
	before := wtMustGit(t, sw.sub, "rev-parse", "HEAD")
	sw.commitInSubmodule(t, "later.txt")
	wtMustGit(t, sw.sub, "push", "origin", "HEAD:main")
	wtMustGit(t, sw.path, "add", "sub")
	wtMustGit(t, sw.path, "commit", "-m", "pin the submodule")
	wtWrite(t, filepath.Join(sw.path, "new.txt"), "new\n")
	saved := mustRemove(t, sw.fx.snapshotReq())
	assertSnapshotted(t, sw.fx, saved, sw.path)
	// The remote lost the commit: what is checked out is another one.
	wtMustGit(t, sw.subRemote, "update-ref", "refs/heads/main", before)
	wtMustGit(t, sw.subRemote, "gc", "-q", "--prune=now")
	req := sw.fx.restoreSnapshotReq(saved)
	for _, killed := range []bool{false, true} {
		sw.fx.takeWorktreeAway(t, resolvedReq(t, req))
		if killed {
			cutRestore(t, req, "creating")
		}
		res := mustEnsure(t, req)
		assertRestored(t, res, saved, false)
		if !res.Created || res.Submodules == nil || res.Submodules.Initialised {
			t.Fatalf("killed %v: created %v, submodules %+v", killed, res.Created, res.Submodules)
		}
		if got := rawStatus(t, sw.path); got != " M sub\x00?? new.txt\x00" {
			t.Fatalf("killed %v: status = %q, want the saved file and the submodule", killed, got)
		}
	}
}

// The snapshot is deleted just when the next ensure is about to go on with it.
func TestRestoreThatCannotGoOnIsNotCalledFinished(t *testing.T) {
	patientRenames(t)
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "a.txt"), "edited\n")
		wtWrite(t, filepath.Join(worktree, "new.txt"), "new\n")
	})
	req := fx.restoreSnapshotReq(saved)
	cutRestore(t, req, "creating")
	files, reads := treeOnDisk(t, path), 0
	stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
		if slices.Contains(args, "for-each-ref") {
			if reads++; reads == 2 {
				wtMustGit(t, fx.MainRepo, "update-ref", "-d", saved.SnapshotRef)
			}
		}
		return run()
	})
	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleIncompleteKeepsWork)
	assertRestoreMarked(t, resolvedReq(t, req), saved.SnapshotCommit)
	if !sameFiles(files, treeOnDisk(t, path)) {
		t.Fatal("the folder changed")
	}
}

// A git that was stopped while it staged leaves its lock on the index.
func TestRestoreGoesOnPastTheLockOfAGitThatWasStopped(t *testing.T) {
	patientRenames(t)
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "a.txt"), "staged\n")
		wtMustGit(t, worktree, "add", "a.txt")
	})
	req := fx.restoreSnapshotReq(saved)
	cutRestore(t, req, "creating")
	wtWrite(t, filepath.Join(adminDirOf(t, fx, path), "index.lock"), "")
	setForTest(t, &gitLockPatience, 0)
	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleStillInProgress) // whose lock it is, nothing says

	wt := resolvedReq(t, req)
	mark := assertRestoreMarked(t, wt, saved.SnapshotCommit)
	mark.Git = &ledgerProcess{PID: 1 << 22, StartTime: "1"} // one that runs no more
	if err := writeWorktreeMark(wt, makingMarkSuffix, mark); err != nil {
		t.Fatal(err)
	}
	assertRestored(t, mustEnsure(t, req), saved, false)
	if got := rawStatus(t, path); got != "M  a.txt\x00" {
		t.Fatalf("status = %q", got)
	}
}

// The owner's Discard is the way out of a worktree that nobody asks the saved work for, and
// of one that no ensure can finish any more, which then says so.
func TestRestoreThatWasKilledCanBeDiscarded(t *testing.T) {
	for _, tc := range []struct {
		name       string
		harm       func(t *testing.T, adminDir string)
		registered bool
	}{
		{"as it was left", nil, true},
		{"whose index is gone", func(t *testing.T, adminDir string) { mustDo(t, os.Remove(filepath.Join(adminDir, "index"))) }, true},
		{"whose record is gone", func(t *testing.T, adminDir string) { mustDo(t, os.RemoveAll(adminDir)) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patientRenames(t)
			fx, path, saved := parked(t, map[string]string{"a.txt": "a\n"}, nil, func(worktree string) {
				wtWrite(t, filepath.Join(worktree, "a.txt"), "edited\n")
			})
			req := fx.restoreSnapshotReq(saved)
			wt := resolvedReq(t, req)
			cutRestore(t, req, "creating")
			if tc.harm != nil {
				tc.harm(t, adminDirOf(t, fx, path))
				_, err := ensureWorktree(context.Background(), req)
				assertEnsureRule(t, err, ruleIncompleteKeepsWork)
				if !strings.Contains(err.Error(), "cannot be finished any more") || strings.Contains(err.Error(), "goes on with") {
					t.Fatalf("the refusal does not say that no run can finish it: %v", err)
				}
			}
			discard := fx.deleteFolderReq(wt.Rel)
			if tc.registered {
				discard = fx.discardReq(wt.Rel, reviewOf(t, fx, wt.Rel))
			}
			if res := mustRemove(t, discard); !res.Removed {
				t.Fatalf("the discard answered %+v", res)
			}
			assertAbsent(t, path)
			if _, marked := readWorktreeMark(wt, makingMarkSuffix); marked {
				t.Fatal("the mark of a folder that is gone is still there")
			}
			assertRestored(t, mustEnsure(t, req), saved, false)
		})
	}
}

func TestTellEarlierCarriesARestore(t *testing.T) {
	restored := &worktreeSnapshotRestoreResult{Outcome: snapshotRestoreRestored, Ref: "r", Commit: "c"}
	already := &worktreeSnapshotRestoreResult{Outcome: snapshotRestoreRestored, Ref: "r", Commit: "c", AlreadyRestored: true}
	missing := &worktreeSnapshotRestoreResult{Outcome: snapshotRestoreNotApplied, Reason: snapshotRestoreRefMissing, Ref: "r"}
	another := &worktreeSnapshotRestoreResult{Outcome: snapshotRestoreRestored, Ref: "q", Commit: "d", AlreadyRestored: true}
	none := &worktreeSnapshotRestoreResult{Outcome: snapshotRestoreNoneSaved}
	cases := map[string]struct {
		made               bool
		now, earlier, want *worktreeSnapshotRestoreResult
	}{
		"this one asked for none":              {false, nil, restored, restored},
		"this one found it in place":           {false, already, restored, restored},
		"this one found another":               {false, another, restored, another},
		"the ref is gone since":                {false, missing, restored, missing},
		"the earlier one found it in place":    {false, already, already, already},
		"this one made the worktree":           {true, nil, restored, nil},
		"nothing was saved":                    {false, nil, none, none},
		"nothing was saved, both times":        {false, none, none, none},
		"the copy that was found is gone":      {false, none, restored, restored},
		"this one found what that one did not": {false, restored, none, restored},
	}
	for _, name := range slices.Sorted(maps.Keys(cases)) {
		tc := cases[name]
		res := worktreeEnsureResult{Created: tc.made, SnapshotRestore: tc.now}
		res.tellEarlier(worktreeEnsureResult{SnapshotRestore: tc.earlier})
		if res.SnapshotRestore != tc.want {
			t.Errorf("%s: snapshotRestore = %+v, want %+v", name, res.SnapshotRestore, tc.want)
		}
	}
}
