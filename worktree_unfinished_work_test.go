// File: worktree_unfinished_work_test.go
// -----------------------------------------------------------------------------
// What in a folder that was never finished is somebody's (unfinishedWorktree.holds),
// and what this app remembers of a making that was cut off.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// leaveMark leaves the mark of an app that was killed as the last thing before it
// removed it: the worktree at wt is whole, and copied are the files put into it.
func leaveMark(t *testing.T, fx wtFixture, wt resolvedWorktreePath, copied ...string) {
	t.Helper()
	turn := &worktreeTurn{wt: wt}
	err := errors.Join(turn.startMaking(fx.MainRepo, "origin/main"), turn.willPutInto(copied), turn.didPutInto(copied, copied))
	if err != nil {
		t.Fatal(err)
	}
}

// assertSomebodys checks that an ensure, a removal and the owner's review all find
// named in the unfinished folder at wt, and change nothing.
func assertSomebodys(t *testing.T, fx wtFixture, req worktreeEnsureRequest, wt resolvedWorktreePath, named string) {
	t.Helper()
	if res := mustRemove(t, fx.removeReq(wt.Rel)); !res.Kept || res.Removed {
		t.Fatalf("res = %+v, want the folder kept", res)
	}
	assertNamed(t, fx, req, wt, named)
}

func assertNamed(t *testing.T, fx wtFixture, req worktreeEnsureRequest, wt resolvedWorktreePath, named string) {
	t.Helper()
	_, before := readWorktreeMark(wt, makingMarkSuffix)
	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleIncompleteKeepsWork)
	if !strings.Contains(err.Error(), named) || !strings.Contains(err.Error(), "save what is wanted") {
		t.Fatalf("the refusal does not say what was found (%s) and what to do: %v", named, err)
	}
	if review := unfinishedReview(t, fx, wt); review.Report == nil || !strings.Contains(review.Detail, named) {
		t.Fatalf("the review says %q (%+v), want it to name %s", review.Detail, review.Report, named)
	}
	if _, marked := readWorktreeMark(wt, makingMarkSuffix); marked != before {
		t.Fatal("the mark is gone although the folder is as it was")
	}
}

// Once git had finished its checkout, no difference is git's: an edit, a deletion and
// what is staged are somebody's, and so is a copied file that was changed since.
func TestOnceGitHadFinishedEveryDifferenceIsSomebodys(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	newCheckoutGate(t, fx)
	wtWrite(t, filepath.Join(fx.MainRepo, ".env.local"), "SECRET=1\n")
	req := fx.ensureReq("feature/x")
	req.CopyUntracked = []string{".env.local"}
	killAppAt(t, req, "seeded", nil)
	wt := resolvedReq(t, req)
	at := func(name string) string { return filepath.Join(wt.Abs, name) }

	for _, tc := range []struct {
		name  string
		touch func(t *testing.T)
		named string
	}{
		{"an edited file", func(t *testing.T) { wtWrite(t, at("zlast.txt"), "the con") }, "zlast.txt"},
		{"a deleted file", func(t *testing.T) {
			if err := os.Remove(at("before.txt")); err != nil {
				t.Fatal(err)
			}
		}, "before.txt"},
		{"a staged file that reads like the commit's again", func(t *testing.T) {
			wtWrite(t, at("before.txt"), "staged\n")
			wtMustGit(t, wt.Abs, "add", "before.txt")
			wtWrite(t, at("before.txt"), "the content of before.txt\n")
		}, "before.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.touch(t)
			assertSomebodys(t, fx, req, wt, tc.named)
			wtMustGit(t, wt.Abs, "reset", "--hard")
		})
	}
	t.Run("files behind a link", func(t *testing.T) {
		mine := filepath.Join(fx.Base, "mine")
		wtWrite(t, filepath.Join(mine, "one.txt"), "one\n")
		wtWrite(t, filepath.Join(mine, "two.txt"), "two\n")
		makeAbsDirLink(t, at("documents"), mine)
		assertSomebodys(t, fx, req, wt, "documents")
		if review := unfinishedReview(t, fx, wt); !slices.Equal(review.Report.DirtySample, []string{"?? documents"}) {
			t.Errorf("the review lists %q, want the link alone", review.Report.DirtySample)
		}
		mustDo(t, os.Remove(at("documents")))
	})
	// A removal asks nothing about a file that git ignores, in no worktree.
	t.Run("a copied file", func(t *testing.T) {
		wtWrite(t, at(".env.local"), "SECRET=mine\n")
		assertNamed(t, fx, req, wt, ".env.local")
		wtWrite(t, at(".env.local"), "SECRET=1\n")
	})
	// Nor about an edit that git was told to overlook.
	for _, flag := range []string{"skip-worktree", "assume-unchanged"} {
		t.Run(flag, func(t *testing.T) {
			wtMustGit(t, wt.Abs, "update-index", "--"+flag, "before.txt")
			wtWrite(t, at("before.txt"), "mine\n")
			assertNamed(t, fx, req, wt, "before.txt")
			wtMustGit(t, wt.Abs, "update-index", "--no-"+flag, "before.txt")
			wtMustGit(t, wt.Abs, "reset", "--hard")
		})
	}

	t.Run("a removal that saves", func(t *testing.T) {
		wtWrite(t, at("zlast.txt"), "an hour of work\n")
		remove := fx.removeReq(wt.Rel)
		remove.SnapshotUncommitted, remove.ClaimedAt = true, time.Now().UnixMilli()
		res := mustRemove(t, remove)
		if !res.Removed || res.SnapshotRef == "" {
			t.Fatalf("res = %+v, want it removed with a snapshot", res)
		}
		if saved := wtMustGit(t, fx.MainRepo, "show", res.SnapshotRef+":zlast.txt"); saved != "an hour of work" {
			t.Fatalf("the snapshot has %q", saved)
		}
		assertNothingLeft(t, fx, wt)
	})
}

// Copying a file failed in the middle of it, as on a full disk, and then the making was
// cut off: the half of it is this app's. A name that was not copied at all is not.
func TestAFileThatWasCopiedInPartIsThisApps(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	newCheckoutGate(t, fx)
	req := fx.ensureReq("feature/x")
	if _, err := ensureWorktree(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	wt := resolvedReq(t, req)
	files := []string{".env.local", "config/local.env"}
	turn := &worktreeTurn{wt: wt}
	if err := errors.Join(turn.startMaking(fx.MainRepo, "origin/main"), turn.willPutInto(files)); err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(wt.Abs, ".env.local"), "SEC")
	if err := turn.didPutInto(files, nil); err != nil {
		t.Fatal(err)
	}
	later := filepath.Join(wt.Abs, "config", "local.env")
	wtWrite(t, later, "mine\n")
	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleIncompleteKeepsWork)
	if !strings.Contains(err.Error(), "config/local.env") || strings.Contains(err.Error(), ".env.local") {
		t.Fatalf("the refusal does not name what is somebody's, and only that: %v", err)
	}
	if err := os.Remove(later); err != nil {
		t.Fatal(err)
	}
	if res, err := ensureWorktree(context.Background(), req); err != nil || !res.Created {
		t.Fatalf("res = %+v, err = %v, want it made again", res, err)
	}
}

// The same one level down: what a submodule holds that no remote of it has.
func TestWorkInASubmoduleKeepsAnUnfinishedFolder(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/sub")
	fx := sw.fx
	allowLocalSubmoduleClones(t, fx)
	cleanTrashLinkSafely(t, fx.Root)
	req := fx.ensureReq("feature/sub")
	wt := resolvedReq(t, req)
	leaveMark(t, fx, wt)
	file := filepath.Join(sw.sub, "sub.txt")
	clean := wtMustGit(t, sw.sub, "rev-parse", "HEAD")

	for _, tc := range []struct {
		name  string
		touch func(t *testing.T)
		named string
	}{
		{"an edited file", func(t *testing.T) { wtWrite(t, file, "work\n") }, "sub/sub.txt"},
		{"a new file", func(t *testing.T) { wtWrite(t, filepath.Join(sw.sub, "new.txt"), "work\n") }, "sub/new.txt"},
		{"a staged file that reads like the commit's again", func(t *testing.T) {
			before, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			wtWrite(t, file, "work\n")
			wtMustGit(t, sw.sub, "add", "sub.txt")
			if err := os.WriteFile(file, before, 0o644); err != nil {
				t.Fatal(err)
			}
		}, "sub/sub.txt"},
		{"a stash", func(t *testing.T) {
			wtWrite(t, file, "work\n")
			wtMustGit(t, sw.sub, "stash", "push")
		}, "submodule sub"},
		{"a commit", func(t *testing.T) { sw.commitInSubmodule(t, "work.txt") }, "submodule sub"},
		{"a commit that was left again", func(t *testing.T) {
			sw.commitInSubmodule(t, "work.txt")
			wtMustGit(t, sw.sub, "branch", "mine")
			wtMustGit(t, sw.sub, "checkout", "-q", "--detach", clean)
		}, "submodule sub"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.touch(t)
			assertSomebodys(t, fx, req, wt, tc.named)
			wtMustGit(t, sw.sub, "checkout", "-q", "--detach", clean)
			wtMustGit(t, sw.sub, "reset", "-q", "--hard", clean)
			wtMustGit(t, sw.sub, "clean", "-fdq")
			wtMustGit(t, sw.sub, "stash", "clear")
			_, _ = wtGit(context.Background(), sw.sub, "branch", "-D", "mine")
		})
	}
	t.Run("an edit that git was told to overlook", func(t *testing.T) {
		wtMustGit(t, sw.sub, "update-index", "--skip-worktree", "sub.txt")
		wtWrite(t, file, "work\n")
		assertNamed(t, fx, req, wt, "sub/sub.txt")
		wtMustGit(t, sw.sub, "update-index", "--no-skip-worktree", "sub.txt")
		wtMustGit(t, sw.sub, "reset", "-q", "--hard")
		// The same once more where the move into the trash put it.
		setForTest(t, &worktreeRemoveAfterTrashRename, func(entry string) {
			files := filepath.Join(entry, "sub")
			if _, err := personsGit(files, "--git-dir="+filepath.Join(unfinishedRecordAt(t, fx, wt), "modules", "sub"),
				"--work-tree="+files, "update-index", "--skip-worktree", "sub.txt"); err != nil {
				t.Errorf("hiding the edit: %v", err)
			}
			wtWrite(t, filepath.Join(files, "sub.txt"), "work\n")
		})
		if _, err := ensureWorktree(context.Background(), req); err == nil || !strings.Contains(err.Error(), "sub/sub.txt") {
			t.Fatalf("err = %v, want it to name the file", err)
		}
		wtMustGit(t, sw.sub, "update-index", "--no-skip-worktree", "sub.txt")
		wtMustGit(t, sw.sub, "reset", "-q", "--hard")
	})
	res, err := ensureWorktree(context.Background(), req)
	if err != nil || !res.Created || res.Submodules == nil || !res.Submodules.Initialised {
		t.Fatalf("with nothing of anybody's in it: res = %+v, err = %v", res, err)
	}
}

// git had checked the worktree out and was at its submodule when it was ended. A file that
// it had only begun to write there is its own; a new one beside it is somebody's.
func TestAFileCutShortInASubmoduleIsNobodys(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/sub")
	fx := sw.fx
	allowLocalSubmoduleClones(t, fx)
	cleanTrashLinkSafely(t, fx.Root)
	req := fx.ensureReq("feature/sub")
	wt := resolvedReq(t, req)
	leaveMark(t, fx, wt)
	mustDo(t, os.Remove(filepath.Join(unfinishedRecord(t, fx, wt), "modules", "sub", "index")))
	wtWrite(t, filepath.Join(sw.sub, "sub.txt"), "s")

	mine := filepath.Join(sw.sub, "mine.txt")
	wtWrite(t, mine, "mine\n")
	assertSomebodys(t, fx, req, wt, "(1): sub/mine.txt")
	mustDo(t, os.Remove(mine))

	res, err := ensureWorktree(context.Background(), req)
	if err != nil || !res.Created || res.Dirty || res.Submodules == nil || !res.Submodules.Initialised {
		t.Fatalf("res = %+v, err = %v, want it made again with its submodule", res, err)
	}
}

// The folder is gone from the disk, and git's record of it still holds work.
func TestTheRecordOfAnUnfinishedFolderThatIsGoneKeepsItsWork(t *testing.T) {
	for _, tc := range []struct {
		name string
		work func(t *testing.T, sw submoduleWorktree)
	}{
		{"", func(*testing.T, submoduleWorktree) {}},
		{"staged", func(t *testing.T, sw submoduleWorktree) {
			wtWrite(t, filepath.Join(sw.path, "README.md"), "work\n")
			wtMustGit(t, sw.path, "add", "README.md")
		}},
		{"submodule sub", func(t *testing.T, sw submoduleWorktree) { sw.commitInSubmodule(t, "work.txt") }},
		{"in its submodule sub", func(t *testing.T, sw submoduleWorktree) {
			wtWrite(t, filepath.Join(sw.sub, "sub.txt"), "work\n")
			wtMustGit(t, sw.sub, "add", "sub.txt")
		}},
	} {
		t.Run(cmpOr(tc.name, "nothing"), func(t *testing.T) {
			sw := newSubmoduleWorktree(t, "feature/gone")
			allowLocalSubmoduleClones(t, sw.fx)
			req := sw.fx.ensureReq("feature/gone")
			wt := resolvedReq(t, req)
			leaveMark(t, sw.fx, wt)
			tc.work(t, sw)
			adminDir := unfinishedRecord(t, sw.fx, wt)
			if err := os.Rename(wt.Abs, filepath.Join(sw.fx.Base, "moved-by-hand")); err != nil {
				t.Fatal(err)
			}
			res, err := ensureWorktree(context.Background(), req)
			if tc.name == "" {
				if err != nil || !res.Created {
					t.Fatalf("res = %+v, err = %v, want it made again", res, err)
				}
				return
			}
			assertEnsureRule(t, err, ruleStaleRecordKeepsWork)
			if !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("the refusal does not say what the record keeps (%s): %v", tc.name, err)
			}
			if _, serr := os.Stat(filepath.Join(adminDir, "index")); serr != nil {
				t.Fatalf("the record was touched: %v", serr)
			}
		})
	}
}

// git makes the tables of a repository that keeps its refs in reftable with every
// worktree, with HEAD and its log in them. An unfinished one is made again all the same,
// on a branch with a commit that no remote has too, and a removal takes it away.
func TestAnUnfinishedFolderWithRefTablesIsMadeAgain(t *testing.T) {
	patientRenames(t)
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	gate := newCheckoutGate(t, fx)
	inRefTables(t, fx)
	unpushed := wtMustGit(t, fx.MainRepo, "commit-tree", "origin/main^{tree}", "-p", "origin/main", "-m", "unpushed")
	cut := func(t *testing.T, folder, branch, step string) (worktreeEnsureRequest, resolvedWorktreePath) {
		wtMustGit(t, fx.MainRepo, "branch", branch, unpushed)
		req := fx.featureReq(folder, branch)
		wt := resolvedReq(t, req)
		if step != "checkout" {
			killAppAt(t, req, step, nil)
			return req, wt
		}
		gate.close()
		defer gate.open()
		killAppAt(t, req, "", gate.waitReached)
		endRecordedProcess(gitLeftAtWork(t, wt, makingMarkSuffix), time.Minute)
		return req, wt
	}
	for _, step := range []string{"checkout", "added"} {
		t.Run(step, func(t *testing.T) {
			req, _ := cut(t, step+"-a1b2c3d4e5f6", "feature/made-"+step, step)
			res, err := ensureWorktree(context.Background(), req)
			if err != nil || !res.Created {
				t.Fatalf("res = %+v, err = %v, want it made again", res, err)
			}
			assertComplete(t, fx, res.Path)
			if head := wtMustGit(t, res.Path, "rev-parse", "HEAD"); head != unpushed {
				t.Fatalf("it is at %s, want the branch's %s", head, unpushed)
			}
			_, wt := cut(t, step+"-b1b2c3d4e5f6", "feature/gone-"+step, step)
			assertRemoved(t, mustRemove(t, fx.removeReq(wt.Rel)), wt.Abs)
			assertNothingLeft(t, fx, wt)
		})
	}
}

// What only the record of an unfinished worktree names keeps it, wherever git stores
// refs, with its folder there and with the folder gone.
func TestACommitThatOnlyItsRecordNamesKeepsAnUnfinishedFolder(t *testing.T) {
	for store, before := range map[string]func(*testing.T, wtFixture){
		"files": func(*testing.T, wtFixture) {}, "reftable": inRefTables,
	} {
		for _, tc := range []struct {
			name string
			hold func(t *testing.T, path, commit string)
			// there and gone are what the refusals name.
			there, gone string
		}{
			{"a ref of its own", func(t *testing.T, path, commit string) {
				wtMustGit(t, path, "update-ref", "refs/worktree/keep", commit)
				wtMustGit(t, path, "switch", "-q", "feature/held")
			}, "of its own", "of its own"},
			{"its detached HEAD", func(*testing.T, string, string) {}, "a commit that was made in it", "its HEAD is detached"},
		} {
			t.Run(tc.name+" in "+store, func(t *testing.T) {
				fx := newWorktreeFixture(t)
				before(t, fx)
				req := fx.ensureReq("feature/held")
				made, err := ensureWorktree(context.Background(), req)
				mustDo(t, err)
				wt := resolvedReq(t, req)
				leaveMark(t, fx, wt)
				wtMustGit(t, made.Path, "checkout", "-q", "--detach")
				commit := commitIn(t, made.Path, "work.txt")
				tc.hold(t, made.Path, commit)
				assertNamed(t, fx, req, wt, tc.there)

				adminDir := unfinishedRecord(t, fx, wt)
				mustDo(t, os.Rename(wt.Abs, filepath.Join(fx.Base, "moved-by-hand")))
				_, err = ensureWorktree(context.Background(), req)
				assertStaleRecordKeepsWorkRefusal(t, err, adminDir)
				if !strings.Contains(err.Error(), tc.gone) {
					t.Fatalf("the refusal does not say what the record keeps (%s): %v", tc.gone, err)
				}
			})
		}
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// A folder that git cannot open could hold anything, and git only warns of it. An
// ignored one counts like any other.
func TestAFolderThatGitCannotOpenKeepsAnUnfinishedFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a folder that its owner cannot read")
	}
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	gate := newCheckoutGate(t, fx)
	setForTest(t, &worktreeQuietAfter, 0)
	older, olderWt := fx.olderHalf(t, gate, "older-a1b2c3d4e5f6", "feature/older")
	marked := fx.ensureReq("feature/marked")
	if _, err := ensureWorktree(context.Background(), marked); err != nil {
		t.Fatal(err)
	}
	leaveMark(t, fx, resolvedReq(t, marked))
	for _, tc := range []struct {
		req worktreeEnsureRequest
		wt  resolvedWorktreePath
	}{{older, olderWt}, {marked, resolvedReq(t, marked)}} {
		for _, name := range []string{"pgdata", ".env.local"} { // the second one is ignored
			closed := filepath.Join(tc.wt.Abs, name)
			wtWrite(t, filepath.Join(closed, "db"), "work\n")
			if err := os.Chmod(closed, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(closed, 0o755) })
			assertSomebodys(t, fx, tc.req, tc.wt, name)
			if err := os.Chmod(closed, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(closed); err != nil {
				t.Fatal(err)
			}
		}
		// It is closed after the look: the one after the move finds it.
		setForTest(t, &worktreeRemoveAfterTrashRename, func(entry string) {
			wtWrite(t, filepath.Join(entry, "late", "db"), "work\n")
			_ = os.Chmod(filepath.Join(entry, "late"), 0)
		})
		_, err := ensureWorktree(context.Background(), tc.req)
		late := filepath.Join(tc.wt.Abs, "late")
		if cerr := os.Chmod(late, 0o755); err == nil || !strings.Contains(err.Error(), "late") || cerr != nil {
			t.Fatalf("err = %v (%v), want the folder back where it was", err, cerr)
		}
		if err := os.RemoveAll(late); err != nil {
			t.Fatal(err)
		}
		worktreeRemoveAfterTrashRename = func(string) {}
		assertRemoved(t, mustRemove(t, fx.removeReq(tc.wt.Rel)), tc.wt.Abs)
	}
}

// A repository that somebody made over files of the commit. The files are the
// commit's, and git shows nothing of it.
func TestARepositoryMadeInsideKeepsAnUnfinishedFolder(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	wtWrite(t, filepath.Join(fx.Base, "seed", "a", "d.txt"), "committed\n")
	wtMustGit(t, filepath.Join(fx.Base, "seed"), "add", "-A")
	gate := newCheckoutGate(t, fx)
	setForTest(t, &worktreeQuietAfter, 0)
	older, olderWt := fx.olderHalf(t, gate, "older-a1b2c3d4e5f6", "feature/older")
	marked := fx.ensureReq("feature/marked")
	if _, err := ensureWorktree(context.Background(), marked); err != nil {
		t.Fatal(err)
	}
	leaveMark(t, fx, resolvedReq(t, marked))
	for _, tc := range []struct {
		req worktreeEnsureRequest
		wt  resolvedWorktreePath
	}{{older, olderWt}, {marked, resolvedReq(t, marked)}} {
		inside := filepath.Join(tc.wt.Abs, "a")
		wtMustGit(t, inside, "init")
		wtConfigRepo(t, inside)
		commitIn(t, inside, "work.txt")
		if err := os.Remove(filepath.Join(inside, "work.txt")); err != nil {
			t.Fatal(err)
		}
		assertSomebodys(t, fx, tc.req, tc.wt, "a")
		if _, err := os.Stat(filepath.Join(inside, ".git", "HEAD")); err != nil {
			t.Fatal(err)
		}
	}
}

// ─── the look after the move into the trash ─────────────────────────────────

// An unfinished folder with a submodule in a submodule: git still reads both where the
// move put them, so nothing keeps the folder, and a file that came meanwhile does.
func TestTheLookAfterTheMoveReachesIntoNestedSubmodules(t *testing.T) {
	nw := newNestedSubmoduleWorktree(t, "feature/nested")
	fx := nw.fx
	allowLocalSubmoduleClones(t, fx)
	cleanTrashLinkSafely(t, fx.Root)
	req := fx.ensureReq("feature/nested")
	wt := resolvedReq(t, req)
	leaveMark(t, fx, wt)
	late := filepath.Join("sub", "inner", "late.txt")
	setForTest(t, &worktreeRemoveAfterTrashRename, func(entry string) {
		wtWrite(t, filepath.Join(entry, late), "late\n")
	})
	if _, err := ensureWorktree(context.Background(), req); err == nil || !strings.Contains(err.Error(), "sub/inner/late.txt") {
		t.Fatalf("err = %v, want it to name the file", err)
	}
	if err := os.Remove(filepath.Join(wt.Abs, late)); err != nil {
		t.Fatal(err)
	}
	// The other way round: a commit in it, which only its repository has.
	worktreeRemoveAfterTrashRename = func(entry string) {
		_, _ = personsGit(entry, "--git-dir="+filepath.Join(unfinishedRecord(t, fx, wt), "modules", "sub", "modules", "inner"),
			"--work-tree="+filepath.Join(entry, "sub", "inner"), "commit", "--allow-empty", "-m", "late")
	}
	if _, err := ensureWorktree(context.Background(), req); err == nil || !strings.Contains(err.Error(), "submodule sub/inner") && !strings.Contains(err.Error(), "submodule inner") {
		t.Fatalf("err = %v, want it to name the submodule", err)
	}
	wtMustGit(t, nw.inner, "reset", "-q", "--hard", "HEAD~1")
	worktreeRemoveAfterTrashRename = func(string) {}
	res, err := ensureWorktree(context.Background(), req)
	if err != nil || !res.Created || res.Submodules == nil || res.Submodules.Count != 2 {
		t.Fatalf("res = %+v (%+v), err = %v", res, res.Submodules, err)
	}
}

// The app is killed between the move into the trash and the look that follows it. The
// next one takes that look, and a file that came meanwhile is kept for its owner.
func TestAnAppKilledAfterTheMoveLeavesTheLookToTheNextOne(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	newCheckoutGate(t, fx)
	setForTest(t, &worktreeQuietAfter, 0)
	for _, work := range []bool{false, true} {
		t.Run(fmt.Sprintf("with a file that came meanwhile %v", work), func(t *testing.T) {
			// By hand: a git that is ended can begin to take its record back first, and a
			// folder without one is kept in the trash another way.
			req, wt, _ := fx.cutInCheckout(t, fmt.Sprintf("work-%v", work))
			killAppAt(t, req, "moved", nil)
			names := trashEntryNames(t, fx.Root)
			if len(names) != 1 {
				t.Fatalf("premise: the trash holds %v", names)
			}
			entry := filepath.Join(trashDirOf(fx.Root), names[0])
			if trashSettled.has(entry) || isMarkedSettled(entry, unfinishedRecordAt(t, fx, wt)) {
				t.Fatal("the folder counts as looked at although the app was killed before that")
			}
			if work {
				wtWrite(t, filepath.Join(entry, "late.txt"), "late\n")
			}
			res, err := ensureWorktree(context.Background(), req)
			if err != nil || !res.Created {
				t.Fatalf("res = %+v, err = %v", res, err)
			}
			assertComplete(t, fx, res.Path)
			reapWorktreeTrash(fx.Root)
			names = trashEntryNames(t, fx.Root)
			if !work {
				if len(names) != 0 {
					t.Fatalf("the trash keeps %v although nothing was anybody's", names)
				}
				return
			}
			if len(names) != 1 {
				t.Fatalf("the trash holds %v, want the folder with the file", names)
			}
			if raw, err := os.ReadFile(filepath.Join(trashDirOf(fx.Root), names[0], "late.txt")); err != nil || string(raw) != "late\n" {
				t.Fatalf("late.txt = %q, %v", raw, err)
			}
		})
	}
}

// unfinishedRecordAt is git's record of a folder that is not where the record says.
func unfinishedRecordAt(t *testing.T, fx wtFixture, wt resolvedWorktreePath) string {
	t.Helper()
	adminDir, err := findAdminDirForPath(fx.MainRepo, wt.Abs)
	if err != nil || adminDir == "" {
		t.Fatalf("git has no record of %s (%v)", wt.Abs, err)
	}
	return adminDir
}

// ─── marks ──────────────────────────────────────────────────────────────────

// A mark that is there and cannot be read says nothing: the command is refused as one
// that may be repeated, and a finished worktree with work in it is left alone.
func TestAMarkThatCannotBeReadChangesNothing(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	req := fx.ensureReq("feature/x")
	created, err := ensureWorktree(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(created.Path, "README.md"), "work\n")
	wt := resolvedReq(t, req)
	// The marks' folder stays once its last mark is gone.
	if _, err := os.Stat(filepath.Dir(worktreeMarkPath(wt, makingMarkSuffix))); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{makingMarkSuffix, resetMarkSuffix} {
		t.Run(suffix, func(t *testing.T) {
			// A folder is not read as a file on any system.
			if err := os.Mkdir(worktreeMarkPath(wt, suffix), 0o755); err != nil {
				t.Fatal(err)
			}
			_, err := ensureWorktree(context.Background(), req)
			assertEnsureRule(t, err, ruleStillInProgress)
			if !strings.Contains(err.Error(), "cannot be read now") {
				t.Fatalf("err = %v", err)
			}
			assertRemoveBusy(t, mustRemove(t, fx.removeReq(wt.Rel)), worktreeBusyCommand)
			if row := listedRow(t, fx, wt); suffix == makingMarkSuffix && (row.Unfinished || !strings.Contains(row.Error, "cannot be read now")) {
				t.Fatalf("row = %+v, want it to say that this cannot be read", row)
			}
			if suffix == makingMarkSuffix {
				// Nor does a making that fails then take for git's own what it finds.
				index := filepath.Join(unfinishedRecord(t, fx, wt), "index")
				if err := os.Rename(index, index+".away"); err != nil {
					t.Fatal(err)
				}
				if err := takeUnfinishedAway(context.Background(), fx.MainRepo, wt); err == nil || !strings.Contains(err.Error(), "cannot be read now") {
					t.Fatalf("err = %v", err)
				}
				if err := os.Rename(index+".away", index); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Remove(worktreeMarkPath(wt, suffix)); err != nil {
				t.Fatal(err)
			}
		})
	}
	res, err := ensureWorktree(context.Background(), req)
	if err != nil || res.Created || !res.Dirty {
		t.Fatalf("res = %+v, err = %v, want the worktree as it is", res, err)
	}
}

// Which git a mark names, and for how long it counts as running.
func TestAMarkWithoutAProcessCountsForAShortTime(t *testing.T) {
	now := time.Now()
	boot := readOSBootStamp()
	kind, _, known := splitOSBootID(boot.ID)
	other := osBootStamp{ID: kind + ":1", UptimeMs: boot.UptimeMs + 1}
	if known && !osBootRebootProven(other, boot) {
		t.Fatalf("premise: %+v and %+v are not two starts of the computer", other, boot)
	}
	for _, tc := range []struct {
		name string
		mark worktreeMark
		want bool
	}{
		{"none", worktreeMark{Since: now}, false},
		{"just about to start", worktreeMark{Since: now, GitStarting: true, GitSince: now.Add(-time.Second), GitBoot: boot}, true},
		{"since longer than two minutes", worktreeMark{Since: now, GitStarting: true, GitSince: now.Add(-3 * time.Minute), GitBoot: boot}, false},
		{"in the future", worktreeMark{Since: now, GitStarting: true, GitSince: now.Add(time.Hour), GitBoot: boot}, false},
		{"before the computer was started", worktreeMark{Since: now, GitStarting: true, GitSince: now.Add(-time.Second), GitBoot: other}, !known},
	} {
		if got := tc.mark.gitMayRun(); got != tc.want {
			t.Errorf("%s: gitMayRun = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Something holds the mark of a complete worktree open for a moment. The whole checkout
// hangs on it, so the turn waits.
func TestAMarkThatIsHeldOpenIsWaitedFor(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("an open file is removed like any other here")
	}
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	req := fx.ensureReq("feature/x")
	wt := resolvedReq(t, req)
	setForTest(t, &worktreeMakingStep, func(step string) {
		if step != "done" {
			return
		}
		held, err := os.Open(worktreeMarkPath(wt, makingMarkSuffix))
		if err != nil {
			t.Error(err)
			return
		}
		time.AfterFunc(2*time.Second, func() { _ = held.Close() })
	})
	res, err := ensureWorktree(context.Background(), req)
	if err != nil || !res.Created {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if _, marked := readWorktreeMark(wt, makingMarkSuffix); marked {
		t.Fatal("the worktree still has its mark")
	}
}

// Killed before git had made a record: an empty folder, or one with half a `.git`.
func TestAFolderWithoutARecordIsMadeAgainWhereItStands(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	newCheckoutGate(t, fx)
	req := fx.ensureReq("feature/x")
	wt := resolvedReq(t, req)
	turn := &worktreeTurn{wt: wt}
	if err := turn.startMaking(fx.MainRepo, "origin/main"); err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(wt.Abs, ".git"), "")
	wtWrite(t, filepath.Join(wt.Abs, "mine.txt"), "mine\n")
	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleIncompleteKeepsWork)
	if !strings.Contains(err.Error(), "mine.txt") {
		t.Fatalf("err = %v", err)
	}
	if err := os.Remove(filepath.Join(wt.Abs, "mine.txt")); err != nil {
		t.Fatal(err)
	}
	res, err := ensureWorktree(context.Background(), req)
	if err != nil || !res.Created {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	assertComplete(t, fx, res.Path)
	if _, err := os.Lstat(trashDirOf(fx.Root)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("an empty folder went through the trash (%v)", err)
	}
}

// Another folder that came to the same path after the look is not the one that the look
// was about, whatever it holds.
func TestAFolderThatTookThePlaceOfTheOneLookedAtStays(t *testing.T) {
	for name, files := range map[string][]string{
		"an empty one":         {".git"},
		"one with git's files": {".git", "README.md"},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			cleanTrashLinkSafely(t, fx.Root)
			patientRenames(t)
			req := fx.ensureReq("feature/x")
			wt := resolvedReq(t, req)
			if err := (&worktreeTurn{wt: wt}).startMaking(fx.MainRepo, "origin/main"); err != nil {
				t.Fatal(err)
			}
			fill := func() {
				for _, name := range files {
					body := ""
					if name != ".git" {
						body = wtMustGit(t, fx.MainRepo, "show", "origin/main:"+name) + "\n"
					}
					wtWrite(t, filepath.Join(wt.Abs, name), body)
				}
			}
			fill()
			aside := filepath.Join(fx.Base, "looked-at")
			setForTest(t, &processCwdsWithinFn, func(context.Context, []string) ([]string, error) {
				if err := os.Rename(wt.Abs, aside); err != nil {
					t.Fatal(err)
				}
				fill()
				return nil, nil
			})
			if _, err := ensureWorktree(context.Background(), req); err == nil || !strings.Contains(err.Error(), "another folder") {
				t.Fatalf("err = %v, want it to say that another folder stands there", err)
			}
			for _, dir := range []string{wt.Abs, aside} {
				if got, err := os.ReadDir(dir); err != nil || len(got) != len(files) {
					t.Fatalf("%s holds %v (%v), want %v", dir, got, err, files)
				}
			}
		})
	}
}

// ─── answers ────────────────────────────────────────────────────────────────

// The computer went down in the middle of a reset. The app says so, and not that
// somebody left uncommitted work, until the folder is clean.
func TestAResetCutOffWithTheAppIsNamedUntilTheFolderIsClean(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, oldTip, _ := fx.regenerated(t)
	gate := newCheckoutGate(t, fx)
	target := wtMustGit(t, fx.MainRepo, "rev-parse", "origin/main")
	wtMustGit(t, filepath.Join(fx.Base, "seed"), "push", "--force", "origin", "main:refs/heads/"+resetTestBranch)
	gate.close()
	killAppAt(t, fx.resetReq(), "", gate.waitReached)
	wt := resolvedReq(t, fx.resetReq())
	endRecordedProcess(gitLeftAtWork(t, wt, resetMarkSuffix), time.Minute)
	gate.open()
	status := wtMustGit(t, path, "status", "--porcelain")
	if status == "" {
		t.Fatal("premise: the reset that was cut off left the folder clean")
	}
	for range 2 {
		_, err := ensureWorktree(context.Background(), fx.resetReq())
		assertEnsureRule(t, err, ruleResetIncomplete)
		for _, want := range []string{oldTip, target, fx.rescueRef(), "before.txt", "git reset --hard"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("the refusal does not name %q: %v", want, err)
			}
		}
	}
	if now := wtMustGit(t, path, "status", "--porcelain"); now != status {
		t.Fatalf("the ensure changed the folder:\n%s\nwas\n%s", now, status)
	}
	// What the refusal tells a person to do.
	_ = os.Remove(filepath.Join(unfinishedRecord(t, fx, wt), "index.lock"))
	wtMustGit(t, path, "reset", "--hard")
	wtMustGit(t, path, "clean", "-fdq")
	res, err := ensureWorktree(context.Background(), fx.resetReq())
	if err != nil || res.Dirty || res.Head != target {
		t.Fatalf("res = %+v, err = %v, want the branch at %s", res, err, target)
	}
	assertComplete(t, fx, path)
}

// The space that a cut-off making takes up is in the app's own trash a moment longer.
func TestSpaceThatTheTrashStillHoldsIsNoFinalRefusal(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	newCheckoutGate(t, fx)
	req := fx.ensureReq("feature/x")
	killAppAt(t, req, "added", nil)
	pinWorktreeRootFreeMB(t, worktreeCreateMinFreeMB-1, true)
	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleStillInProgress)
	if !strings.Contains(err.Error(), fmt.Sprintf("%d MB free", worktreeCreateMinFreeMB-1)) || !strings.Contains(err.Error(), "trash") {
		t.Fatalf("err = %v", err)
	}
	entry := filepath.Join(trashDirOf(fx.Root), trashEntryNames(t, fx.Root)[0])
	reapWorktreeTrash(fx.Root)
	// It is emptied right after the space was read.
	wtWrite(t, filepath.Join(entry, "file.txt"), "nobody's\n")
	worktreeRootFreeMB = func(string) (int64, bool) {
		reapWorktreeTrash(fx.Root)
		return worktreeCreateMinFreeMB - 1, true
	}
	_, err = ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleStillInProgress)
	// An entry that is kept for its owner frees nothing.
	wtWrite(t, filepath.Join(entry+".held", "work.txt"), "work\n")
	_, err = ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleDiskLow)
}

// An ensure that failed after its command had answered did nothing that is still true.
func TestOnlyAnEarlierEnsureThatSucceededIsToldOf(t *testing.T) {
	fx := newWorktreeFixture(t)
	wtWrite(t, filepath.Join(fx.MainRepo, ".git", "info", "exclude"), ".env.local\n")
	wtWrite(t, filepath.Join(fx.MainRepo, ".env.local"), "SECRET=1\n")
	req := fx.ensureReq("feature/x")
	req.CopyUntracked = []string{".env.local"}
	wt := resolvedReq(t, req)
	earlier := worktreeEnsureResult{Created: true, SeededNow: []string{"other.txt"}, Notes: []string{"an earlier note"}}
	for _, failed := range []error{errors.New("it ran out of its time"), nil} {
		keepUntoldOutcome(worktreeEnsureOutcome{wt: wt, res: earlier, err: failed})
		res, err := ensureWorktree(context.Background(), req)
		if err != nil || !res.Created || !slices.Equal(res.SeededNow, []string{".env.local"}) {
			t.Fatalf("after an earlier one with the error %v: res = %+v, err = %v, want its own list", failed, res, err)
		}
		if told := slices.Contains(res.Notes, "an earlier note"); told != (failed == nil) {
			t.Fatalf("after an earlier one with the error %v: notes = %q", failed, res.Notes)
		}
		assertRemoved(t, mustRemove(t, func() worktreeRemoveRequest {
			r := fx.removeReq(wt.Rel)
			r.DiscardChanges = true
			return r
		}()), wt.Abs)
	}

	// What became of the submodules when the worktree was made says more than that they
	// are not there, and nothing once they are.
	timedOut := &worktreeSubmoduleResult{Present: true, Reason: "timed_out"}
	missing := worktreeEnsureResult{Submodules: &worktreeSubmoduleResult{Present: true, Reason: "failed"}}
	missing.tellEarlier(worktreeEnsureResult{Created: true, Submodules: timedOut})
	there := worktreeEnsureResult{Submodules: &worktreeSubmoduleResult{Present: true, Initialised: true}}
	there.tellEarlier(worktreeEnsureResult{Created: true, Submodules: timedOut})
	gone := worktreeEnsureResult{Submodules: &worktreeSubmoduleResult{Present: true, Reason: "failed"}}
	gone.tellEarlier(worktreeEnsureResult{Created: true, Submodules: &worktreeSubmoduleResult{Present: true, Initialised: true}})
	if missing.Submodules != timedOut || !there.Submodules.Initialised || gone.Submodules.Initialised {
		t.Fatalf("submodules = %+v, %+v and %+v", missing.Submodules, there.Submodules, gone.Submodules)
	}
}

// The lists of what was copied and what was not belong to the making, or to the reset,
// that nobody was told of.
func TestAnEarlierEnsureIsToldOfWithItsSeedLists(t *testing.T) {
	skip := func(file, reason string) worktreeSeedSkip {
		return worktreeSeedSkip{File: file, Source: seedSourceOwner, Reason: reason}
	}
	making := worktreeEnsureResult{Created: true, SeededNow: []string{".env", "b.local"},
		SeedSources: map[string]string{".env": seedSourceOwner, "b.local": seedSourceWorktreeInclude},
		SeedSkipped: []worktreeSeedSkip{skip("gone.local", seedSkipNotInRoot)}}
	reset := worktreeEnsureResult{BranchReset: true, SeedSkipped: []worktreeSeedSkip{skip(".env", seedSkipNotIgnored)}}
	for _, tc := range []struct {
		name              string
		now, earlier, say worktreeEnsureResult
	}{
		{"this one found the worktree", worktreeEnsureResult{}, making, making},
		{"this one's reset took one out again", reset, making, worktreeEnsureResult{Created: true, BranchReset: true,
			SeededNow: []string{"b.local"}, SeedSources: map[string]string{"b.local": seedSourceWorktreeInclude},
			SeedSkipped: []worktreeSeedSkip{reset.SeedSkipped[0], making.SeedSkipped[0]}}},
		{"this one found the branch reset", worktreeEnsureResult{}, reset, reset},
		{"this one made the worktree", making, worktreeEnsureResult{Created: true, SeededNow: []string{"old"},
			SeedSkipped: []worktreeSeedSkip{skip("old.local", seedSkipTooLarge)}}, making},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.now
			got.tellEarlier(tc.earlier)
			if !reflect.DeepEqual(got, tc.say) {
				t.Fatalf("it says %+v, want %+v", got, tc.say)
			}
		})
	}
	if len(making.SeededNow) != 2 || len(making.SeedSources) != 2 {
		t.Fatalf("the earlier answer was changed: %+v", making)
	}
}

func TestACompanionThatIsTheWorktreeItselfIsSkipped(t *testing.T) {
	fx := newWorktreeFixture(t)
	req := fx.ensureReq("feature/x")
	req.Companions = []worktreeCompanionSpec{{MainRepo: fx.MainRepo, Path: filepath.ToSlash(req.Path), DefaultBranch: fx.Default, Remote: "origin"}}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := ensureWorktree(ctx, req)
	if err != nil || !res.Created || len(res.Companions) != 0 ||
		!slices.ContainsFunc(res.Notes, func(n string) bool { return strings.Contains(n, "companion was skipped") }) {
		t.Fatalf("res = %+v, err = %v, want the worktree and a note", res, err)
	}
}

// An ensure that follows a removal of the same worktree makes it again, and its mark
// stays, although the removal drops what this app kept of the folder that is gone.
func TestARemovalLeavesTheMarkOfTheNextMaking(t *testing.T) {
	fx := newWorktreeFixture(t)
	req := fx.ensureReq("feature/x")
	wt := resolvedReq(t, req)
	marked := func() bool { _, marked := readWorktreeMark(wt, makingMarkSuffix); return marked }

	// The next making has written its mark, and git has not made the folder yet.
	release, err := holdWorktreeCreation(wt)
	if err != nil {
		t.Fatal(err)
	}
	leaveMark(t, fx, wt)
	if res := mustRemove(t, fx.removeReq(wt.Rel)); !res.Removed || !marked() {
		t.Fatalf("res = %+v, the mark is there: %v", res, marked())
	}
	release()

	// It was cut off, and left a folder.
	if err := os.MkdirAll(wt.Abs, 0o755); err != nil {
		t.Fatal(err)
	}
	if forgetRemovedWorktree(wt); !marked() {
		t.Fatal("the mark of a folder that is there was dropped")
	}

	// Without a folder the mark is about nothing.
	if err := os.Remove(wt.Abs); err != nil {
		t.Fatal(err)
	}
	if res := mustRemove(t, fx.removeReq(wt.Rel)); !res.Removed || marked() {
		t.Fatalf("res = %+v, the mark is there: %v", res, marked())
	}
}
