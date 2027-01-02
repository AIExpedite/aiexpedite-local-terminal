package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// unseenKinds are the removals of fx's worktree. Each has what its kind needs to get as far
// as the move.
var unseenKinds = map[string]func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest{
	"removal": func(_ *testing.T, fx wtFixture, _ string) worktreeRemoveRequest {
		return fx.removeReq(fx.wtPath("demo"))
	},
	"snapshot": func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest {
		wtWrite(t, filepath.Join(path, "dirty.txt"), "dirty\n")
		return fx.snapshotReq()
	},
	"confirmed delete": func(_ *testing.T, fx wtFixture, _ string) worktreeRemoveRequest {
		req := fx.removeReq(fx.wtPath("demo"))
		req.DiscardChanges = true
		return req
	},
	"reviewed discard": func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest {
		wtWrite(t, filepath.Join(path, "dirty.txt"), "dirty\n")
		return fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo")))
	},
}

// No status shows a repository in a folder where the worktree has files too.
func TestEveryRemovalSeesARepositoryOverItsFiles(t *testing.T) {
	for kind, request := range unseenKinds {
		t.Run(kind, func(t *testing.T) {
			fx, created := busyFixture(t, "feature/over-files")
			dir := repositoryOverFiles(t, created.Path, false)
			res := mustRemove(t, request(t, fx, created.Path))
			assertKept(t, res, keptReasonUncommittedWork, keptCodeNestedRepository, created.Path)
			if !strings.Contains(res.Detail, "lib") || !strings.Contains(res.Detail, "is a git repository of its own") {
				t.Errorf("detail = %s", res.Detail)
			}
			if refs := snapshotRefsOf(t, fx); len(refs) != 0 {
				t.Errorf("a folder that stayed left the snapshots %v", refs)
			}
			if kind == "snapshot" {
				return // it says itself that it cannot save such a history, pushed or not
			}
			wtMustGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
			assertRemoved(t, mustRemove(t, request(t, fx, created.Path)), created.Path)
		})
	}
}

// One that is made there during the move brings the folder back.
func TestARepositoryMadeOverItsFilesDuringTheMove(t *testing.T) {
	for _, kind := range []string{"removal", "snapshot", "reviewed discard"} {
		t.Run(kind, func(t *testing.T) {
			fx, created := busyFixture(t, "feature/over-files-late")
			wtWrite(t, filepath.Join(created.Path, "lib", "own.txt"), "own\n")
			commitIn(t, created.Path, "beside.txt")
			wtMustGit(t, created.Path, "push", "-q", "origin", "HEAD")
			req := unseenKinds[kind](t, fx, created.Path)
			onTrashRename(t, func(entry string) { ownRepository(t, filepath.Join(entry, "lib"), false) })
			res := mustRemove(t, req)
			if res.Removed || !strings.Contains(res.Detail, "lib") {
				t.Fatalf("res = %+v, want the folder back, and lib named", res)
			}
			assertStillRegistered(t, fx, created.Path)
		})
	}
}

// A confirmed delete gives up the files, and not a commit that only a new folder in there
// has.
func TestAConfirmedDeleteSeesANewRepository(t *testing.T) {
	fx, created := busyFixture(t, "feature/new-repository")
	ownRepository(t, filepath.Join(created.Path, "fresh"), false)
	res := mustRemove(t, unseenKinds["confirmed delete"](t, fx, created.Path))
	assertKept(t, res, keptReasonUncommittedWork, keptCodeNestedRepository, created.Path)
	if !strings.Contains(res.Detail, "Push what it holds, or move it out of this folder, then choose Check again") {
		t.Errorf("detail = %s", res.Detail)
	}
}

// A commit on a HEAD that no branch names goes with the record, so one made while the
// removal runs brings the folder back.
func TestEveryRemovalSeesACommitMadeMeanwhile(t *testing.T) {
	for kind, request := range unseenKinds {
		for _, when := range []string{"before the move", "after the move"} {
			t.Run(kind+", "+when, func(t *testing.T) {
				fx, created := busyFixture(t, "feature/late-commit")
				wtMustGit(t, created.Path, "checkout", "-q", "--detach")
				gitDir := adminDirOf(t, fx, created.Path)
				req := request(t, fx, created.Path)
				req.Branch = ""
				commit := ""
				late := func(dir string) {
					commit = wtMustGit(t, dir, "--git-dir="+gitDir, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "late")
					wtMustGit(t, dir, "--git-dir="+gitDir, "update-ref", "--no-deref", "HEAD", commit)
				}
				if when == "after the move" {
					onTrashRename(t, late)
				} else {
					onRemoveCheck(t, "folder_not_in_use_before_delete", func() { late(created.Path) })
				}
				res := mustRemove(t, req)
				if res.Removed || res.Detail == "" {
					t.Fatalf("res = %+v, want the folder back and a reason", res)
				}
				assertStillRegistered(t, fx, created.Path)
				if got := wtMustGit(t, created.Path, "rev-parse", "HEAD"); got != commit {
					t.Errorf("HEAD = %s, want the late commit %s", got, commit)
				}
				if refs := snapshotRefsOf(t, fx); len(refs) != 0 {
					t.Errorf("a folder that stayed left the snapshots %v", refs)
				}
				worktreeRemoveAfterTrashRename = func(string) {}
				again := request(t, fx, created.Path)
				again.Branch = ""
				assertRemoved(t, mustRemove(t, again), created.Path)
				if kind != "confirmed delete" { // that one deletes the feature's own commits
					wtMustGit(t, fx.MainRepo, "merge-base", "--is-ancestor", commit, rescueBranchesOf(t, fx)[0])
				}
			})
		}
	}
}

// So does one under a ref of the worktree's own.
func TestARemovalSeesARefMadeMeanwhile(t *testing.T) {
	fx, created := busyFixture(t, "feature/late-ref")
	gitDir, commit := adminDirOf(t, fx, created.Path), ""
	onTrashRename(t, func(entry string) { commit = ownRef(t, entry, "late", "--git-dir="+gitDir) })
	res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
	if res.Removed || !res.Busy || !strings.Contains(res.Detail, "while it was being removed") {
		t.Fatalf("res = %+v, want the folder back and a reason", res)
	}
	assertStillRegistered(t, fx, created.Path)
	if got := wtMustGit(t, created.Path, "rev-parse", "refs/worktree/keep"); got != commit {
		t.Errorf("the ref is at %s, want %s", got, commit)
	}
}

func TestEditsThatGitWasToldToHide(t *testing.T) {
	for mark, show := range map[string]string{"--assume-unchanged": "--no-assume-unchanged", "--skip-worktree": "--no-skip-worktree"} {
		setup := func(t *testing.T) (wtFixture, string, string) {
			fx, path := snapshotFixture(t, "feature/hidden", map[string]string{"conf/my settings.txt": "theirs\n", "same.txt": "same\n"},
				map[string]string{"core.autocrlf": "false"})
			for _, name := range []string{"conf/my settings.txt", "same.txt"} {
				wtMustGit(t, path, "update-index", mark, name)
			}
			file := filepath.Join(path, "conf", "my settings.txt")
			wtWrite(t, file, "mine\n")
			return fx, path, file
		}
		t.Run("removal, "+mark, func(t *testing.T) {
			fx, path, file := setup(t)
			res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
			assertKept(t, res, keptReasonUncommittedWork, "", path)
			if !slices.Equal(res.DirtyPaths, []string{" M conf/my settings.txt"}) {
				t.Errorf("dirtyPaths = %q", res.DirtyPaths)
			}
			if !strings.Contains(res.Detail, `run git update-index `+show+` "conf/my settings.txt" in the folder`) {
				t.Fatalf("the detail does not say how to see it: %s", res.Detail)
			}
			wtMustGit(t, path, "update-index", show, "conf/my settings.txt")
			if status := wtMustGit(t, path, "status", "--porcelain"); status == "" {
				t.Error("after that command git still hides the edit")
			}
			wtWrite(t, file, "theirs\n")
			assertRemoved(t, mustRemove(t, fx.removeReq(fx.wtPath("demo"))), path)
		})
		t.Run("snapshot, "+mark, func(t *testing.T) {
			fx, path, _ := setup(t)
			res := mustRemove(t, fx.snapshotReq())
			assertSnapshotted(t, fx, res, path)
			if got := wtMustGit(t, fx.MainRepo, "show", res.SnapshotRef+":conf/my settings.txt"); got != "mine" {
				t.Errorf("the snapshot has %q", got)
			}
		})
		t.Run("reviewed discard, "+mark, func(t *testing.T) {
			fx, path, file := setup(t)
			report := reviewOf(t, fx, fx.wtPath("demo"))
			if *report.DirtyCount != 1 || !slices.Equal(report.DirtySample, []string{" M conf/my settings.txt"}) {
				t.Fatalf("report = %+v, want the edit", report)
			}
			wtWrite(t, file, "MINE\n")
			res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), report))
			assertChangedSinceReview(t, fx, res, path, keptReasonUncommittedWork)
			assertDiscarded(t, fx, mustRemove(t, fx.discardReq(fx.wtPath("demo"), res.Report)), path, checkUncommittedDiscarded)
		})
		t.Run("confirmed delete, "+mark, func(t *testing.T) {
			fx, path, _ := setup(t)
			res := mustRemove(t, unseenKinds["confirmed delete"](t, fx, path))
			assertRemoved(t, res, path)
			if !res.ChangesDiscarded {
				t.Errorf("res = %+v, want it to say that changes went too", res)
			}
		})
		t.Run("made during the move, "+mark, func(t *testing.T) {
			fx, path, file := setup(t)
			wtWrite(t, file, "theirs\n")
			onTrashRename(t, func(entry string) { wtWrite(t, filepath.Join(entry, "conf", "my settings.txt"), "mine\n") })
			res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
			if res.Removed || !res.Busy {
				t.Fatalf("res = %+v, want the folder back", res)
			}
			assertStillRegistered(t, fx, path)
			if raw, _ := os.ReadFile(file); string(raw) != "mine\n" {
				t.Errorf("the edit is gone: %q", raw)
			}
		})
	}
}

func TestASubmodulesHiddenEditKeepsTheFolder(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/hidden-in-submodule")
	tracked := nonEmptyLines(wtMustGit(t, sw.sub, "ls-files"))[0]
	wtMustGit(t, sw.sub, "update-index", "--assume-unchanged", tracked)
	wtWrite(t, filepath.Join(sw.sub, tracked), "mine\n")
	res := mustRemove(t, sw.fx.removeReq(sw.fx.wtPath("demo")))
	assertKept(t, res, keptReasonUncommittedWork, keptCodeSubmoduleWork, sw.path)
	if !strings.Contains(res.Detail, "git was told to hide that "+tracked) {
		t.Errorf("detail = %s", res.Detail)
	}
}

// What a sparse checkout leaves out was deleted by nobody.
func TestAFileThatASparseCheckoutLeavesOutIsNoEdit(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/sparse", map[string]string{"in/a.txt": "a\n", "out/b.txt": "b\n", "out/deep/c.txt": "c\n"}, nil)
	wtMustGit(t, path, "sparse-checkout", "set", "--cone", "--sparse-index", "in")
	// git takes the mark from a file that is there again, so an edit in there shows.
	assertRemoved(t, mustRemove(t, fx.removeReq(fx.wtPath("demo"))), path)
}

// A folder with nothing of this in it costs a removal no git call.
func TestTheLastLookRunsNoGitForACleanFolder(t *testing.T) {
	fx, created := busyFixture(t, "feature/clean-look")
	adminDir := adminDirOf(t, fx, created.Path)
	ctx := inRepository(t, context.Background(), fx.MainRepo)
	wt, err := resolveWorktreePath(fx.Root, fx.wtPath("demo"))
	mustDo(t, err)
	state, err := readRemovalState(ctx, created.Path)
	mustDo(t, err)
	trace := filepath.Join(tempRootDir(t), "trace")
	t.Setenv("GIT_TRACE", trace)
	u := &unseenWork{mainRepo: fx.MainRepo, adminDir: adminDir, wt: wt, names: ownNamesOf(ctx, fx.MainRepo, adminDir), state: state}
	var res worktreeRemoveResult
	mustDo(t, state.addUnseen(ctx, created.Path))
	if u.look(ctx, nil, "aix/rescue/x", &res) || u.noteInner() != nil || u.changedInTrash(ctx, created.Path) != "" {
		t.Fatalf("res = %+v, want nothing found", res)
	}
	if calls, err := os.ReadFile(trace); err == nil {
		t.Errorf("git ran:\n%s", calls)
	}
}
