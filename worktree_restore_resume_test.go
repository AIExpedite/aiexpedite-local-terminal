package main

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// killedRestore runs req until stop panics, which is all an app that is killed
// leaves of a restore: the folder as it stands, and nothing put back.
func killedRestore(t *testing.T, req worktreeEnsureRequest, stop func(t *testing.T, kill func())) {
	t.Helper()
	before, create, git := worktreeRestoreBeforeWrite, worktreeRestoreBeforeCreate, snapshotRunGit
	killed := false
	var res worktreeEnsureResult
	var err error
	func() {
		defer func() {
			worktreeRestoreBeforeWrite, worktreeRestoreBeforeCreate, snapshotRunGit = before, create, git
			if r := recover(); r != nil && !killed {
				panic(r)
			}
		}()
		stop(t, func() {
			killed = true
			panic("killed")
		})
		res, err = ensureWorktree(context.Background(), req)
	}()
	if !killed {
		t.Fatalf("the restore never came to where it is killed: %+v, %v", res, err)
	}
}

// killAtGit kills when git is asked for the call at picks, after it when after is
// set, and after work.
func killAtGit(at func([]string) bool, after bool, work func()) func(*testing.T, func()) {
	return func(t *testing.T, kill func()) {
		stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
			if !at(args) {
				return run()
			}
			if after {
				if _, _, err := run(); err != nil {
					t.Errorf("git %q: %v", args, err)
				}
			}
			if work != nil {
				work()
			}
			kill()
			return "", "", nil
		})
	}
}

func killBeforeCreating(t *testing.T, kill func()) { onRestoreCreate(t, func(string) { kill() }) }

func removeAll(t *testing.T, worktree string, rels ...string) {
	t.Helper()
	for _, rel := range rels {
		if err := os.Remove(filepath.Join(worktree, filepath.FromSlash(rel))); err != nil {
			t.Fatal(err)
		}
	}
}

func assertPending(t *testing.T, fx wtFixture, path, want string) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(adminDirOf(t, fx, path), restorePendingFile))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(body)); got != want {
		t.Fatalf("%s = %q, want %q", restorePendingFile, got, want)
	}
}

func TestRestoreFinishesOneThatWasKilled(t *testing.T) {
	var status string
	fx, path, saved := parked(t, everyShapeFiles, nil, func(worktree string) {
		everyShape(t, worktree)
		status = rawStatus(t, worktree)
	})
	for _, tc := range []struct {
		name string
		stop func(t *testing.T, kill func())
	}{
		{"before it removed anything", func(t *testing.T, kill func()) { onRestoreWrite(t, func(string) { kill() }) }},
		{"between two removals", func(t *testing.T, kill func()) {
			onRestoreWrite(t, func(worktree string) {
				removeAll(t, worktree, "deleted.txt", "modified.txt", "only/in-here.txt")
				kill()
			})
		}},
		{"before it created anything", killBeforeCreating},
		{"between two creations", killAtGit(writesSavedFiles, true, func() {
			removeAll(t, path, "staged-new.txt", "modified.txt", "new/deep/untracked.txt")
		})},
		{"before it staged", killAtGit(stagesAgain, false, nil)},
		{"after it staged", killAtGit(stagesAgain, true, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx.freshWorktree(t, path)
			killedRestore(t, fx.restoreSnapshotReq(saved), tc.stop)
			assertPending(t, fx, path, saved.SnapshotCommit)

			res := mustEnsure(t, fx.restoreSnapshotReq(saved))
			if got := res.SnapshotRestore; got == nil || got.Outcome != snapshotRestoreRestored {
				t.Fatalf("snapshotRestore = %+v (notes %q)", got, res.Notes)
			}
			if got := rawStatus(t, path); got != status {
				t.Fatalf("status:\n%q\nwant\n%q", got, status)
			}
			assertBody(t, filepath.Join(path, "modified.txt"), "one\nTWO\n")
			assertBody(t, filepath.Join(path, "staged-edited.txt"), "edited after it was staged\n")
			assertBody(t, filepath.Join(path, "new", "deep", "untracked.txt"), "untracked\n")
			assertAbsent(t, filepath.Join(path, "only"))
			assertPending(t, fx, path, "")
			assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, true)
		})
	}
}

// A snapshot of a half restored worktree would be the newest, and hold half of the work.
func TestRestoreThatWasKilledIsNotSavedAgain(t *testing.T) {
	fx, path, saved := parked(t, everyShapeFiles, nil, func(worktree string) { everyShape(t, worktree) })
	cut := func(t *testing.T) {
		t.Helper()
		fx.freshWorktree(t, path)
		killedRestore(t, fx.restoreSnapshotReq(saved), killBeforeCreating)
	}

	t.Run("it is kept, and the next ensure finishes it", func(t *testing.T) {
		cut(t)
		before := treeOnDisk(t, path)
		res := mustRemove(t, fx.snapshotReq())
		if !res.Kept || res.KeptReason != keptReasonUncommittedWork || res.KeptCode != keptCodeOperationInProgress || res.SnapshotRef != "" {
			t.Fatalf("removal = %+v, want the folder kept and no snapshot", res)
		}
		if now := treeOnDisk(t, path); !maps.Equal(before, now) {
			t.Fatalf("the folder holds\n%v\nwant\n%v", now, before)
		}
		assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
		saved = mustRemove(t, fx.snapshotReq())
		assertSnapshotted(t, fx, saved, path)
	})
	t.Run("a commit made in it ends that", func(t *testing.T) {
		cut(t)
		wtMustGit(t, path, "commit", "--quiet", "--all", "-m", "went on without it")
		wtWrite(t, filepath.Join(path, "later.txt"), "later\n")
		assertSnapshotted(t, fx, mustRemove(t, fx.snapshotReq()), path)
	})
}

// The root's copy of `.env` is gone when the restore is killed, and no copy of the
// secret lies anywhere else.
func TestRestoreKilledWithTheRootsCopyTakenOut(t *testing.T) {
	fx, path, saved := parkedEnv(t)
	mustEnsure(t, includeReq(fx, restoreTestBranch))
	killedRestore(t, fx.restoreSnapshotReq(saved), func(t *testing.T, kill func()) {
		onRestoreCreate(t, func(string) {
			temp, err := filepath.Glob(filepath.Join(GetConfigDir(), "worktree-snapshot-*"))
			if err != nil || len(temp) != 1 {
				t.Errorf("folders of the app = %q, %v, want one", temp, err)
			} else {
				for rel, body := range treeOnDisk(t, temp[0]) {
					if strings.Contains(body, includeTestSecret) {
						t.Errorf("%s holds the secret", rel)
					}
				}
			}
			kill()
		})
	})
	assertAbsent(t, filepath.Join(path, ".env"))
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
	assertBody(t, filepath.Join(path, ".env"), "TOKEN=the run's own\n")
	assertPending(t, fx, path, "")
}

// The folder whose files are gone may still stand where the saved file goes.
func TestRestoreFinishesAFolderThatBecomesAFile(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"dir/a.txt": "a\n", "dir/sub/b.txt": "b\n"}, nil, func(worktree string) {
		if err := os.RemoveAll(filepath.Join(worktree, "dir")); err != nil {
			t.Fatal(err)
		}
		wtWrite(t, filepath.Join(worktree, "dir"), "a file now\n")
	})
	for _, left := range []string{"", "dir/a.txt"} {
		fx.freshWorktree(t, path)
		killedRestore(t, fx.restoreSnapshotReq(saved), func(t *testing.T, kill func()) {
			onRestoreWrite(t, func(worktree string) {
				removeAll(t, worktree, "dir/sub/b.txt")
				if left == "" {
					removeAll(t, worktree, "dir/a.txt")
				}
				kill()
			})
		})
		assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
		assertBody(t, filepath.Join(path, "dir"), "a file now\n")
	}
}

// What the killed restore cannot have written is somebody's, and then nothing is
// written at all.
func TestRestoreNeverFinishesOverSomebodysWork(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n", "dir/x.txt": "x\n", "other.txt": "other\n"}, nil,
		func(worktree string) {
			wtWrite(t, filepath.Join(worktree, "a.txt"), "edited and long\n")
			wtWrite(t, filepath.Join(worktree, "b.txt"), "edited\n")
			wtWrite(t, filepath.Join(worktree, "new.txt"), "new\n")
			removeAll(t, worktree, "dir/x.txt")
		})
	// Another snapshot of the same commit, with the same files.
	other := saved
	other.SnapshotRef = saved.SnapshotRef[:strings.LastIndex(saved.SnapshotRef, "/")+1] + "20200101T000000.000Z"
	other.SnapshotCommit = wtMustGit(t, fx.MainRepo, "commit-tree", saved.SnapshotCommit+"^{tree}", "-p", saved.SnapshotCommit+"^", "-m", "another")
	wtMustGit(t, fx.MainRepo, "update-ref", other.SnapshotRef, other.SnapshotCommit)

	for _, tc := range []struct {
		name string
		work func(t *testing.T)
		ask  worktreeRemoveResult
	}{
		{"a saved file came back with other content", func(t *testing.T) { wtWrite(t, filepath.Join(path, "a.txt"), "mine\n") }, saved},
		{"a new file has the name of a saved one", func(t *testing.T) { wtWrite(t, filepath.Join(path, "new.txt"), "mine\n") }, saved},
		{"the beginning of a saved file", func(t *testing.T) { wtWrite(t, filepath.Join(path, "a.txt"), "edited") }, saved},
		{"another file is edited", func(t *testing.T) { wtWrite(t, filepath.Join(path, "other.txt"), "mine\n") }, saved},
		{"another file is deleted", func(t *testing.T) { removeAll(t, path, "other.txt") }, saved},
		{"another file is new", func(t *testing.T) { wtWrite(t, filepath.Join(path, "dir", "mine.txt"), "mine\n") }, saved},
		{"something is staged", func(t *testing.T) {
			wtWrite(t, filepath.Join(path, "other.txt"), "mine\n")
			wtMustGit(t, path, "add", "other.txt")
			wtWrite(t, filepath.Join(path, "other.txt"), "other\n")
		}, saved},
		{"another snapshot is asked for", func(*testing.T) {}, other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx.freshWorktree(t, path)
			killedRestore(t, fx.restoreSnapshotReq(saved), killBeforeCreating)
			tc.work(t)
			files, status := treeOnDisk(t, path), rawStatus(t, path)
			assertNotApplied(t, mustEnsure(t, fx.restoreSnapshotReq(tc.ask)), tc.ask, snapshotRestoreNotClean)
			if got := rawStatus(t, path); got != status || !sameFiles(files, treeOnDisk(t, path)) {
				t.Fatalf("the worktree changed: status %q, want %q", got, status)
			}
			assertPending(t, fx, path, saved.SnapshotCommit)
		})
	}

	// Without the record it is a folder with changes, as it always was.
	fx.freshWorktree(t, path)
	killedRestore(t, fx.restoreSnapshotReq(saved), killBeforeCreating)
	if err := os.Remove(filepath.Join(adminDirOf(t, fx, path), restorePendingFile)); err != nil {
		t.Fatal(err)
	}
	assertNotApplied(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, snapshotRestoreNotClean)
}

// The index comes last. When somebody stages a file in between, work that was only staged
// is missing although every saved file is there.
func TestRestoreMissesWorkThatWasOnlyStaged(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n", "c.txt": "c\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "a.txt"), "only staged\n")
		wtWrite(t, filepath.Join(worktree, "b.txt"), "staged\n")
		wtMustGit(t, worktree, "add", "a.txt", "b.txt")
		wtWrite(t, filepath.Join(worktree, "a.txt"), "a\n")
		wtWrite(t, filepath.Join(worktree, "new.txt"), "new\n")
	})
	req := fx.restoreSnapshotReq(saved)
	staged := func(t *testing.T) string { t.Helper(); return wtMustGit(t, path, "show", ":a.txt") }

	t.Run("in a worktree that was there", func(t *testing.T) {
		fx.freshWorktree(t, path)
		killedRestore(t, req, killAtGit(stagesAgain, false, nil))
		wtMustGit(t, path, "add", "new.txt")
		files, status := treeOnDisk(t, path), rawStatus(t, path)
		res := mustEnsure(t, req)
		assertNotApplied(t, res, saved, snapshotRestoreNotClean)
		if !slices.ContainsFunc(res.Notes, func(note string) bool { return strings.Contains(note, "staged of a.txt") }) {
			t.Fatalf("notes = %q, want the file named", res.Notes)
		}
		if got := rawStatus(t, path); got != status || !sameFiles(files, treeOnDisk(t, path)) {
			t.Fatalf("the worktree changed: status %q, want %q", got, status)
		}
		assertPending(t, fx, path, saved.SnapshotCommit)

		// Out of the index again, it is the restore's own state, which is finished.
		wtMustGit(t, path, "reset", "--quiet", "--", "new.txt")
		assertRestored(t, mustEnsure(t, req), saved, true)
		if got := staged(t); got != "only staged" {
			t.Fatalf("staged a.txt = %q", got)
		}
	})
	t.Run("in a new worktree", func(t *testing.T) {
		wt := resolvedReq(t, req)
		fx.takeWorktreeAway(t, wt)
		killedRestore(t, req, killAtGit(stagesAgain, false, nil))
		wtMustGit(t, path, "add", "new.txt")
		_, err := ensureWorktree(context.Background(), req)
		assertEnsureRule(t, err, ruleIncompleteKeepsWork)
		if !strings.Contains(err.Error(), "staged of a.txt") {
			t.Fatalf("err = %v, want the file named", err)
		}
		assertRestoreMarked(t, wt, saved.SnapshotCommit)
	})
	// Whoever goes on after a whole restore stages more, or takes out what the file has too.
	t.Run("nothing is missing", func(t *testing.T) {
		fx.takeWorktreeAway(t, resolvedReq(t, req))
		assertRestored(t, mustEnsure(t, req), saved, false)
		wtMustGit(t, path, "add", "new.txt")
		wtMustGit(t, path, "reset", "--quiet", "--", "b.txt")
		assertRestored(t, mustEnsure(t, req), saved, true)
		if got := staged(t); got != "only staged" {
			t.Fatalf("staged a.txt = %q", got)
		}
	})
}

// An empty folder somebody linked to elsewhere stands where the killed restore took
// a file away. git lists nothing of it.
func TestRestoreNeverRemovesALinkAfterItWasKilled(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"dir/x.txt": "x\n", "a.txt": "a\n"}, nil, func(worktree string) {
		removeAll(t, worktree, "dir/x.txt")
		wtWrite(t, filepath.Join(worktree, "a.txt"), "edited\n")
	})
	mustEnsure(t, fx.ensureReq(restoreTestBranch))
	killedRestore(t, fx.restoreSnapshotReq(saved), killBeforeCreating)
	outside, link := filepath.Join(tempRootDir(t), "outside"), filepath.Join(path, "dir")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	makeAbsDirLink(t, link, outside)
	mustEnsure(t, fx.restoreSnapshotReq(saved))
	if info, err := os.Lstat(link); err != nil || !isWorktreeLink(info, link) {
		t.Fatalf("the link is gone: %v, %v", info, err)
	}
}

// The ensure that finishes fails: what it wrote goes, what the killed one wrote
// stays, and the one after that can still finish.
func TestRestoreThatFailsToFinishCanBeFinishedLater(t *testing.T) {
	fx, path, saved := parked(t, everyShapeFiles, nil, func(worktree string) { everyShape(t, worktree) })
	fx.freshWorktree(t, path)
	killedRestore(t, fx.restoreSnapshotReq(saved), killAtGit(writesSavedFiles, true, func() {
		removeAll(t, path, "modified.txt", "staged-new.txt")
	}))
	before := treeOnDisk(t, path)
	on := failing(t, false, stagesAgain)
	_, err := ensureWorktree(context.Background(), fx.restoreSnapshotReq(saved))
	assertEnsureRule(t, err, ruleSnapshotRestoreFailed)
	if !sameFiles(before, treeOnDisk(t, path)) {
		t.Fatal("the folder is not as it was")
	}
	assertPending(t, fx, path, saved.SnapshotCommit)
	*on = false
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
	assertBody(t, filepath.Join(path, "modified.txt"), "one\nTWO\n")
}
