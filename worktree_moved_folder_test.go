// File: worktree_moved_folder_test.go
// -----------------------------------------------------------------------------
// Code that was moved to another folder (worktree_moved_folder.go), with real folders
// that are really moved.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// moved is the fixture after a person moved the folder with all their code.
func (fx wtFixture) moved(t *testing.T) wtFixture {
	t.Helper()
	to := fx
	to.Root = filepath.Join(fx.Base, "new place")
	to.MainRepo = filepath.Join(to.Root, "demo")
	mustDo(t, os.Rename(fx.Root, to.Root))
	return to
}

// copyOf is the fixture after a person copied that folder instead.
func (fx wtFixture) copyOf(t *testing.T) wtFixture {
	t.Helper()
	to := fx
	to.Root = filepath.Join(fx.Base, "copy")
	to.MainRepo = filepath.Join(to.Root, "demo")
	mustDo(t, wtCopyTree(fx.Root, to.Root))
	return to
}

// at is req in the fixture's folders, which are others now.
func (fx wtFixture) at(req worktreeEnsureRequest) worktreeEnsureRequest {
	req.Root, req.MainRepo = fx.Root, fx.MainRepo
	req.Companions = slices.Clone(req.Companions)
	for i := range req.Companions {
		req.Companions[i].MainRepo = fx.MainRepo
	}
	return req
}

// pointers is what the two files hold that connect a worktree with its repository.
func (fx wtFixture) pointers(t *testing.T, rel string) (pointer, back string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(fx.Root, filepath.FromSlash(rel), ".git"))
	if err != nil {
		t.Fatal(err)
	}
	records, err := filepath.Glob(filepath.Join(fx.MainRepo, ".git", "worktrees", "*", "gitdir"))
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %q, %v, want one", records, err)
	}
	there, err := os.ReadFile(records[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(raw), string(there)
}

// refusedUntouched checks that an ensure refuses the folder, says why, and writes nothing.
func (fx wtFixture) refusedUntouched(t *testing.T, req worktreeEnsureRequest, why string) {
	t.Helper()
	pointer, back := fx.pointers(t, req.Path)
	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, rulePathNotRegistered)
	if !strings.Contains(err.Error(), why) || !strings.HasSuffix(err.Error(), "Nothing in it was changed.") {
		t.Errorf("the refusal says %q, want it to hold %q", err, why)
	}
	if p, b := fx.pointers(t, req.Path); p != pointer || b != back {
		t.Errorf("the files hold %q and %q, want %q and %q", p, b, pointer, back)
	}
}

func assertConnectedAgain(t *testing.T, res worktreeEnsureResult) {
	t.Helper()
	if res.Created || !slices.Contains(res.Notes, connectedAgain) {
		t.Fatalf("res = %+v, want the moved folder connected again", res)
	}
}

func TestAWorktreeMovedWithItsRepositoryIsUsedAgain(t *testing.T) {
	before := newWorktreeFixture(t)
	req, path, _ := before.standing(t, "feature/x")
	tip := commitIn(t, path, "work.txt")
	wtWrite(t, filepath.Join(path, "draft.txt"), "not committed\n")

	fx := before.moved(t)
	if _, err := ensureWorktree(context.Background(), req); err == nil {
		t.Fatal("the old place still gives a worktree")
	}
	res := mustEnsureRes(t, fx.at(req))
	assertConnectedAgain(t, res)
	if res.Head != tip || res.Branch != "feature/x" || !res.Dirty || !slices.Equal(res.DirtyPaths, []string{"?? draft.txt"}) {
		t.Errorf("res = %+v, want the commit %s and the draft", res, tip)
	}
	if err := tryCommit(res.Path); err != nil {
		t.Error(err)
	}
	// As git itself writes them.
	pointer, back := fx.pointers(t, req.Path)
	if want := "gitdir: " + filepath.ToSlash(filepath.Join(fx.MainRepo, ".git", "worktrees")) + "/"; !strings.HasPrefix(pointer, want) {
		t.Errorf(".git = %q, want it to begin %q", pointer, want)
	}
	if want := filepath.ToSlash(filepath.Join(res.Path, ".git")) + "\n"; back != want {
		t.Errorf("gitdir = %q, want %q", back, want)
	}
	if again := mustEnsureRes(t, fx.at(req)); len(again.Notes) != 0 {
		t.Errorf("the next ensure says %q", again.Notes)
	}
}

func TestAMovedWorktreeKeepsTheChangesInItsSubmodule(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/x")
	wtWrite(t, filepath.Join(sw.sub, "draft.txt"), "not committed\n")
	fx := sw.fx.moved(t)
	res := mustEnsureRes(t, fx.at(sw.fx.ensureReq("feature/x")))
	assertConnectedAgain(t, res)
	sub := filepath.Join(res.Path, "sub")
	if status := statusOf(t, sub); status != "?? draft.txt" || !res.Dirty {
		t.Errorf("the submodule has %q, res = %+v", status, res)
	}
}

// Somebody replaced the submodule by a clone of their own, which no move breaks.
func TestAMovedWorktreeWithAnotherRepositoryInItIsUsedAgain(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/x")
	mustDo(t, os.RemoveAll(sw.sub))
	wtMustGit(t, sw.path, "clone", "-q", sw.subRemote, sw.sub)
	fx := sw.fx.moved(t)
	assertConnectedAgain(t, mustEnsureRes(t, fx.at(sw.fx.ensureReq("feature/x"))))
}

// A request for a folder on no branch may name the branch it starts from.
func TestAMovedWorktreeOnNoBranchIsUsedAgain(t *testing.T) {
	before := newWorktreeFixture(t)
	req := before.ensureReq("feature/x")
	req.Detach = true
	if res := mustEnsureRes(t, req); !res.Detached {
		t.Fatalf("premise: res = %+v", res)
	}
	fx := before.moved(t)
	assertConnectedAgain(t, mustEnsureRes(t, fx.at(req)))
}

// The submodules look for their repositories from where the folder is, so a folder that
// was moved alone is not whole again with two files.
func TestAWorktreeWithASubmoduleThatMovedAloneIsLeftAsItIs(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/x")
	fx := sw.fx
	fx.Root = filepath.Join(sw.fx.Base, "elsewhere", "deeper")
	mustDo(t, os.MkdirAll(fx.Root, 0o755))
	mustDo(t, os.Rename(filepath.Join(sw.fx.Root, worktreeRootSegment), filepath.Join(fx.Root, worktreeRootSegment)))
	fx.refusedUntouched(t, fx.at(sw.fx.ensureReq("feature/x")), "git did not accept it (its submodule sub does not find its repository from here")
}

func TestOnlyTheRepositoryOrOnlyTheWorktreesMoved(t *testing.T) {
	t.Run("the repository", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		req, path, _ := fx.standing(t, "feature/x")
		wtWrite(t, filepath.Join(path, "draft.txt"), "not committed\n")
		to := filepath.Join(fx.Root, "renamed")
		mustDo(t, os.Rename(fx.MainRepo, to))
		fx.MainRepo = to
		res := mustEnsureRes(t, fx.at(req))
		assertConnectedAgain(t, res)
		if !res.Dirty {
			t.Errorf("res = %+v, want the draft", res)
		}
	})
	t.Run("the worktrees", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		req, _, _ := fx.standing(t, "feature/x")
		old := fx.Root
		fx.Root = filepath.Join(fx.Base, "elsewhere")
		mustDo(t, os.MkdirAll(fx.Root, 0o755))
		mustDo(t, os.Rename(filepath.Join(old, worktreeRootSegment), filepath.Join(fx.Root, worktreeRootSegment)))
		assertConnectedAgain(t, mustEnsureRes(t, fx.at(req)))
	})
}

// The app ends between the two files, and the next ensure finishes.
func TestAJoinThatWasCutOffIsFinished(t *testing.T) {
	before := newWorktreeFixture(t)
	req, path, _ := before.standing(t, "feature/x")
	wtWrite(t, filepath.Join(path, "draft.txt"), "not committed\n")
	fx := before.moved(t)
	wasPointer, _ := fx.pointers(t, req.Path)

	stopped := errors.New("stopped here")
	setForTest(t, &worktreeJoinStep, func() { panic(stopped) })
	func() {
		defer func() {
			if got := recover(); got != stopped {
				t.Fatalf("premise: the join was not stopped: %v", got)
			}
		}()
		_, _ = ensureWorktree(context.Background(), fx.at(req))
	}()
	if pointer, back := fx.pointers(t, req.Path); pointer != wasPointer || !strings.Contains(back, "new place") {
		t.Fatalf("premise: the files hold %q and %q, want the second one written", pointer, back)
	}
	// git's own clean-up comes by meanwhile, and takes the record for a live one.
	wtMustGit(t, fx.MainRepo, "worktree", "prune", "--expire=now")

	worktreeJoinStep = func() {}
	res := mustEnsureRes(t, fx.at(req))
	assertConnectedAgain(t, res)
	if !res.Dirty || res.Branch != "feature/x" {
		t.Errorf("res = %+v, want the draft on the branch", res)
	}
}

func TestAFolderThatIsNotSimplyMovedIsLeftAsItIs(t *testing.T) {
	t.Run("a copy", func(t *testing.T) {
		before := newWorktreeFixture(t)
		req, path, _ := before.standing(t, "feature/x")
		fx := before.copyOf(t)
		fx.refusedUntouched(t, fx.at(req), "it belongs to another copy of this repository, whose git folder is "+filepath.Join(before.MainRepo, ".git"))
		// Without the repository the folder came from, the folder itself is still there twice.
		mustDo(t, os.RemoveAll(before.MainRepo))
		fx.refusedUntouched(t, fx.at(req), "the folder it was copied from is still there, at "+path)
	})
	t.Run("a copy beside the repository", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		req, path, _ := fx.standing(t, "feature/x")
		from := fx.Root
		fx.Root = filepath.Join(fx.Base, "copy")
		mustDo(t, wtCopyTree(filepath.Join(from, worktreeRootSegment), filepath.Join(fx.Root, worktreeRootSegment)))
		fx.refusedUntouched(t, fx.at(req), "still there, at "+path)
	})
	t.Run("another branch", func(t *testing.T) {
		before := newWorktreeFixture(t)
		req, path, _ := before.standing(t, "feature/x")
		wtMustGit(t, path, "switch", "-q", "-c", "mine")
		fx := before.moved(t)
		path = filepath.Join(fx.Root, filepath.FromSlash(req.Path))
		fx.refusedUntouched(t, fx.at(req), `it is on the branch "mine", and was expected to be on "feature/x". To connect it yourself, run: git -C "`+
			fx.MainRepo+`" worktree repair "`+path+`"`)
		// What the sentence says to do works.
		wtMustGit(t, fx.MainRepo, "worktree", "repair", path)
		if res := mustEnsureRes(t, fx.at(req)); res.Branch != "mine" {
			t.Errorf("res = %+v", res)
		}
	})
	t.Run("on no branch", func(t *testing.T) {
		before := newWorktreeFixture(t)
		req, path, _ := before.standing(t, "feature/x")
		wtMustGit(t, path, "switch", "-q", "--detach")
		fx := before.moved(t)
		fx.refusedUntouched(t, fx.at(req), `it is on no branch, and was expected to be on "feature/x"`)
	})
	t.Run("locked", func(t *testing.T) {
		before := newWorktreeFixture(t)
		req, path, _ := before.standing(t, "feature/x")
		wtMustGit(t, before.MainRepo, "worktree", "lock", "--reason", "keep this", path)
		fx := before.moved(t)
		fx.refusedUntouched(t, fx.at(req), `somebody locked it with git worktree lock ("keep this")`)
	})
	t.Run("git does not accept it", func(t *testing.T) {
		before := newWorktreeFixture(t)
		req, _, record := before.standing(t, "feature/x")
		wtWrite(t, filepath.Join(record, "index"), "no index at all")
		fx := before.moved(t)
		fx.refusedUntouched(t, fx.at(req), "git did not accept it (")
	})
	// git knows it from no other folder, so the answer is the one of always.
	t.Run("from a stranger's clone", func(t *testing.T) {
		before := newWorktreeFixture(t)
		req, _, _ := before.standing(t, "feature/x")
		fx := before.moved(t)
		mustDo(t, os.RemoveAll(fx.MainRepo))
		wtMustGit(t, fx.Base, "clone", "-q", fx.Remote, fx.MainRepo)
		pointer := filepath.Join(fx.Root, filepath.FromSlash(req.Path), ".git")
		was, _ := os.ReadFile(pointer)
		_, err := ensureWorktree(context.Background(), fx.at(req))
		assertEnsureRule(t, err, rulePathNotRegistered)
		if now, _ := os.ReadFile(pointer); string(now) != string(was) || !strings.Contains(err.Error(), "git has no worktree registered there") {
			t.Errorf(".git = %q, err = %v", now, err)
		}
	})
}

// A feature with two repositories, and a companion: each is connected by its own ensure.
func TestEveryFolderOfAFeatureIsConnectedAgain(t *testing.T) {
	before := newWorktreeFixture(t)
	req := before.ensureReq("feature/x")
	req.Companions = []worktreeCompanionSpec{{MainRepo: before.MainRepo, Path: filepath.ToSlash(before.wtPath("lib")), DefaultBranch: "main", Remote: "origin"}}
	mustEnsureRes(t, req)
	second := before.ensureReq("feature/y")
	second.Path = filepath.ToSlash(before.wtPath("api"))
	mustEnsureRes(t, second)

	fx := before.moved(t)
	res := mustEnsureRes(t, fx.at(req))
	assertConnectedAgain(t, res)
	companion := res.Companions[0]
	if companion.Error != "" || companion.Created || !slices.Contains(res.Notes, "companion "+req.Companions[0].Path+": "+connectedAgain) {
		t.Errorf("companion = %+v, notes = %q", companion, res.Notes)
	}
	assertConnectedAgain(t, mustEnsureRes(t, fx.at(second)))
}

func TestARemovalConnectsAMovedFolderFirst(t *testing.T) {
	t.Run("with work in it", func(t *testing.T) {
		before := newWorktreeFixture(t)
		req, path, _ := before.standing(t, "feature/x")
		wtWrite(t, filepath.Join(path, "draft.txt"), "not committed\n")
		fx := before.moved(t)
		res := mustRemove(t, fx.removeReq(req.Path))
		assertKept(t, res, keptReasonUncommittedWork, "", res.Path)
		if !slices.Contains(res.Notes, connectedAgain) {
			t.Errorf("notes = %q", res.Notes)
		}
	})
	t.Run("clean", func(t *testing.T) {
		before := newWorktreeFixture(t)
		cleanTrashLinkSafely(t, filepath.Join(before.Base, "new place"))
		req, _, _ := before.standing(t, "feature/x")
		fx := before.moved(t)
		res := mustRemove(t, fx.removeReq(req.Path))
		assertRemoved(t, res, filepath.Join(fx.Root, filepath.FromSlash(req.Path)))
		if left, _ := filepath.Glob(filepath.Join(fx.MainRepo, ".git", "worktrees", "*")); len(left) != 0 {
			t.Errorf("records left: %q", left)
		}
	})
	t.Run("a copy", func(t *testing.T) {
		before := newWorktreeFixture(t)
		req, _, _ := before.standing(t, "feature/x")
		fx := before.copyOf(t)
		pointer, back := fx.pointers(t, req.Path)
		res := mustRemove(t, fx.removeReq(req.Path))
		if !res.Kept || res.KeptReason != keptReasonNotRegistered || !strings.Contains(res.Detail, "another copy of this repository") {
			t.Errorf("res = %+v", res)
		}
		if p, b := fx.pointers(t, req.Path); p != pointer || b != back {
			t.Errorf("the files hold %q and %q, want %q and %q", p, b, pointer, back)
		}
	})
	t.Run("a review changes nothing", func(t *testing.T) {
		before := newWorktreeFixture(t)
		req, _, _ := before.standing(t, "feature/x")
		fx := before.moved(t)
		pointer, back := fx.pointers(t, req.Path)
		remove := fx.removeReq(req.Path)
		remove.ReportOnly = true
		mustRemove(t, remove)
		if p, b := fx.pointers(t, req.Path); p != pointer || b != back {
			t.Errorf("the files hold %q and %q, want %q and %q", p, b, pointer, back)
		}
	})
}

// ─── a root that is gone ────────────────────────────────────────────────────

func TestARootThatIsGoneIsNamedOnlyWhenItIsSure(t *testing.T) {
	if rulePathRootGone != "root_gone" { // contract pin: shared-constants WORKTREE_ENSURE_REFUSAL_RULES
		t.Errorf("rule = %q", rulePathRootGone)
	}
	base := tempRootDir(t)
	wtWrite(t, filepath.Join(base, "code", "other.txt"), "")
	mustDo(t, os.MkdirAll(filepath.Join(base, "empty"), 0o755))
	wtWrite(t, filepath.Join(base, "file"), "")
	link := filepath.Join(base, "link")
	mustDo(t, os.MkdirAll(filepath.Join(base, "target"), 0o755))
	makeAbsDirLink(t, link, filepath.Join(base, "target"))
	mustDo(t, os.Remove(filepath.Join(base, "target")))

	type row struct{ name, root, want string }
	rows := []row{
		{"renamed", filepath.Join(base, "code", "gone"), rulePathRootGone},
		{"the folder above it too", filepath.Join(base, "code", "gone", "deeper", "still"), rulePathRootGone},
		{"where a drive was mounted", filepath.Join(base, "empty", "code"), rulePathRootUnreadable},
		{"below a link that leads nowhere", filepath.Join(link, "code"), rulePathRootUnreadable},
	}
	if isGone(link) {
		t.Error("a link that leads nowhere counts as gone")
	}
	if runtime.GOOS == "windows" {
		rows = append(rows, row{"a drive that is missing", unusedDrive(t) + `\code`, rulePathRootUnreadable})
	} else {
		rows = append(rows, row{"a drive that is missing", "/mnt/aix-no-such-drive/code", rulePathRootUnreadable},
			row{"a folder at the top", "/aix-no-such-folder/code", rulePathRootUnreadable})
	}
	for _, tc := range rows {
		_, err := resolveWorktreePath(tc.root, "aixwt/demo-feature-aabbccddeeff/demo-1a2b3c")
		if got := worktreePolicyRuleOf(err); got != tc.want {
			t.Errorf("%s: %v, want %s", tc.name, err, tc.want)
		}
	}
	_, err := resolveWorktreePath(rows[0].root, "aixwt/demo-feature-aabbccddeeff/demo-1a2b3c")
	want := "path policy refused (root_gone): The folder " + rows[0].root + " does not exist any more on this computer. " +
		"If you moved your code, save its new place as the Default working directory in the computer's settings; AI Expedite then goes on there. " +
		"If it is on a drive that is not connected, connect it."
	if err == nil || err.Error() != want {
		t.Errorf("the refusal says %q\nwant              %q", err, want)
	}
}

func unusedDrive(t *testing.T) string {
	t.Helper()
	for letter := 'Z'; letter > 'D'; letter-- {
		if _, err := os.Lstat(string(letter) + `:\`); errors.Is(err, fs.ErrNotExist) {
			return string(letter) + ":"
		}
	}
	t.Skip("every drive letter is in use")
	return ""
}

func TestWhereDrivesAppear(t *testing.T) {
	for folder, want := range map[string]bool{
		"/": true, "/mnt": true, "/media": true, "/media/ann": true, "/run/media": true, "/run/media/ann": true, "/Volumes": true,
		"/mnt/data": false, "/media/ann/disk": false, "/home": false, "/home/ann": false, "/run": false, "C:/": false, "//nas/share/": false,
	} {
		if got := isMountParent(folder); got != want {
			t.Errorf("%s: %v, want %v", folder, got, want)
		}
	}
}
