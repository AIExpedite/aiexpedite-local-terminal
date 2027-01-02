package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ─── fixture ────────────────────────────────────────────────────────────────

// wireRemove sends a removal as terminal-service does and returns its answer's
// JSON object. extra is added to the request as it is.
func wireRemove(t *testing.T, fx wtFixture, rel string, extra map[string]any) (map[string]any, error) {
	t.Helper()
	req := map[string]any{"root": fx.Root, "mainRepo": fx.MainRepo, "path": rel, "remote": "origin", "defaultBranch": fx.Default}
	for k, v := range extra {
		req[k] = v
	}
	args, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	out, err := runWorktreeDeviceCommand(context.Background(), commandMsg{Command: worktreeRemoveCommand, Args: []string{string(args)}})
	if err != nil {
		return nil, err
	}
	var answer map[string]any
	if err := json.Unmarshal([]byte(out), &answer); err != nil {
		t.Fatalf("answer %q: %v", out, err)
	}
	return answer, nil
}

// reviewOf is the report of a review of the worktree at rel.
func reviewOf(t *testing.T, fx wtFixture, rel string) *worktreeRemoveReport {
	t.Helper()
	req := fx.removeReq(rel)
	req.ReportOnly = true
	res := mustRemove(t, req)
	if res.Removed || res.Kept || res.Busy || res.Report == nil {
		t.Fatalf("res = %+v, want a report and nothing else", res)
	}
	return res.Report
}

// discardReq confirms report.
func (fx wtFixture) discardReq(rel string, report *worktreeRemoveReport) worktreeRemoveRequest {
	req := fx.removeReq(rel)
	req.DiscardUncommitted = true
	req.ExpectDigest = report.Digest
	req.ExpectHead.present = true
	if report.Head != nil {
		req.ExpectHead.head = *report.Head
	}
	return req
}

func (fx wtFixture) deleteFolderReq(rel string) worktreeRemoveRequest {
	req := fx.removeReq(rel)
	req.DiscardUnregistered = true
	return req
}

// reviewDigestOf is a review's digest as the test works it out: HEAD, git's
// status, and a hash of the staged versions and of each listed file's mode, size
// and contents.
func reviewDigestOf(t *testing.T, dir, head string, listed ...string) string {
	t.Helper()
	status := wtMustGitRaw(t, dir, "--no-optional-locks", "status", "--porcelain=v1", "-z", "--untracked-files=all")
	staged := wtMustGitRaw(t, dir, "ls-files", "--stage", "-z")
	work := fmt.Sprintf("{[] []}\x00%d\x00%s", len(staged), staged)
	for _, file := range listed {
		info, err := os.Lstat(filepath.Join(dir, file))
		mustDo(t, err)
		raw, err := os.ReadFile(filepath.Join(dir, file))
		mustDo(t, err)
		work += fmt.Sprintf("%s\x00%v %d %s\x00", file, info.Mode(), info.Size(), digestOf(string(raw)))
	}
	return digestOf(head + "\n" + status + "\n" + digestOf(work))
}

func digestOf(s string) string { return sha256Hex([]byte(s)) }

// treeOf is every file, folder and link below dir, with its kind, size, time and
// contents.
func treeOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, lerr := os.Readlink(path)
			tree[rel] = "link " + target
			return lerr
		case info.Mode().IsRegular():
			raw, rerr := os.ReadFile(path)
			tree[rel] = fmt.Sprintf("file %v %s", info.ModTime(), raw)
			return rerr
		}
		tree[rel] = "folder"
		return nil
	})
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	return tree
}

func assertSameTree(t *testing.T, what string, before, after map[string]string) {
	t.Helper()
	for name, was := range before {
		if is, there := after[name]; !there || is != was {
			t.Errorf("%s: %s was %q and is %q", what, name, was, is)
		}
	}
	for name := range after {
		if _, there := before[name]; !there {
			t.Errorf("%s: %s is new", what, name)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

func allRefsOf(t *testing.T, fx wtFixture) string {
	t.Helper()
	return wtMustGit(t, fx.MainRepo, "for-each-ref", "--format=%(refname) %(objectname)")
}

func adminDirOf(t *testing.T, fx wtFixture, path string) string {
	t.Helper()
	dir, err := wtAdminDir(context.Background(), fx.MainRepo, path)
	if err != nil {
		t.Fatalf("wtAdminDir(%s): %v", path, err)
	}
	return dir
}

func lastCheck(res worktreeRemoveResult) string {
	if len(res.ChecksPassed) == 0 {
		return ""
	}
	return res.ChecksPassed[len(res.ChecksPassed)-1]
}

func assertDiscarded(t *testing.T, fx wtFixture, res worktreeRemoveResult, path, check string) {
	t.Helper()
	assertRemoved(t, res, path)
	if !res.ChangesDiscarded || lastCheck(res) != check {
		t.Fatalf("res = %+v, want changesDiscarded and %s as the last check", res, check)
	}
	if res.AdminDir != "" {
		if _, err := os.Lstat(res.AdminDir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the admin record %s is still there (%v)", res.AdminDir, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(onlyTrashEntry(t, fx.Root), ".git")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the trash entry still has a .git (%v)", err)
	}
}

// assertChangedSinceReview checks a discard whose folder is not what its review
// saw: kept, with a fresh report, and nothing left in the trash.
func assertChangedSinceReview(t *testing.T, fx wtFixture, res worktreeRemoveResult, path, reason string) {
	t.Helper()
	assertKept(t, res, reason, keptCodeChangedSinceReview, path)
	if res.Busy || res.ChangesDiscarded || res.Report == nil || res.Report.Digest == "" || res.Detail == "" {
		t.Fatalf("res = %+v, want a fresh report and a reason", res)
	}
	if names := trashEntryNames(t, fx.Root); len(names) != 0 {
		t.Fatalf("the trash holds %v, want nothing", names)
	}
}

// ─── registration codes ─────────────────────────────────────────────────────

// unregistered is one way each registration check fails.
type unregistered struct {
	code        string
	discardable bool
	// spoil takes a healthy worktree and makes the check fail.
	spoil func(t *testing.T, fx wtFixture, path string)
}

func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func unregisteredCases() map[string]unregistered {
	dotGit := func(path string) string { return filepath.Join(path, ".git") }
	return map[string]unregistered{
		"no .git": {keptCodeNoGitPointer, true, func(t *testing.T, _ wtFixture, path string) {
			mustDo(t, os.Remove(dotGit(path)))
		}},
		"a .git that is no pointer": {keptCodeNoGitPointer, true, func(t *testing.T, _ wtFixture, path string) {
			wtWrite(t, dotGit(path), "not a pointer\n")
		}},
		"a pointer to nothing": {keptCodeNoGitPointer, true, func(t *testing.T, fx wtFixture, path string) {
			pointGitAt(t, path, filepath.Join(fx.MainRepo, ".git", "worktrees", "gone"))
		}},
		"a repository of its own": {keptCodeGitIsDirectory, false, func(t *testing.T, _ wtFixture, path string) {
			mustDo(t, os.Remove(dotGit(path)))
			wtMustGit(t, path, "init", "-q")
		}},
		"a bare repository": {keptCodeGitIsDirectory, false, func(t *testing.T, _ wtFixture, path string) {
			mustDo(t, os.RemoveAll(path))
			bareRepository(t, path, false)
		}},
		"a bare repository with a pointer to nothing": {keptCodeGitIsDirectory, false, func(t *testing.T, fx wtFixture, path string) {
			mustDo(t, os.RemoveAll(path))
			bareRepository(t, path, false)
			pointGitAt(t, path, filepath.Join(fx.MainRepo, ".git", "worktrees", "gone"))
		}},
		"a worktree of another repository": {keptCodeOtherRepository, false, func(t *testing.T, fx wtFixture, path string) {
			seed := filepath.Join(fx.Base, "seed")
			other := filepath.Join(fx.Base, "seed-worktree")
			wtMustGit(t, seed, "worktree", "add", "-q", "--detach", other)
			raw, err := os.ReadFile(dotGit(other))
			mustDo(t, err)
			wtWrite(t, dotGit(path), string(raw))
		}},
		"a pointer at the main repository": {keptCodePointerOutsideMainRepository, false, func(t *testing.T, fx wtFixture, path string) {
			pointGitAt(t, path, filepath.Join(fx.MainRepo, ".git"))
		}},
		"a record that names another folder": {keptCodeBackPointerMismatch, true, func(t *testing.T, fx wtFixture, path string) {
			wtWrite(t, filepath.Join(adminDirOf(t, fx, path), "gitdir"), filepath.ToSlash(filepath.Join(fx.Base, "elsewhere", ".git"))+"\n")
		}},
		"a record with no back-pointer": {keptCodeBackPointerMismatch, true, func(t *testing.T, fx wtFixture, path string) {
			mustDo(t, os.Remove(filepath.Join(adminDirOf(t, fx, path), "gitdir")))
		}},
		"git does not list it": {keptCodeNotListed, true, func(t *testing.T, _ wtFixture, _ string) {
			prev := wtRegisteredWorktrees
			wtRegisteredWorktrees = func(context.Context, string) ([]gitWorktreeEntry, error) { return nil, nil }
			t.Cleanup(func() { wtRegisteredWorktrees = prev })
		}},
	}
}

func TestRemoveWorktreeNamesWhyAFolderIsNotRegistered(t *testing.T) {
	for name, tc := range unregisteredCases() {
		t.Run(name, func(t *testing.T) {
			fx, created := busyFixture(t, "feature/not-registered")
			wtWrite(t, filepath.Join(created.Path, "mine.txt"), "mine\n")
			tc.spoil(t, fx, created.Path)
			before := treeOf(t, created.Path)
			refs := allRefsOf(t, fx)

			answer, err := wireRemove(t, fx, fx.wtPath("demo"), nil)
			if err != nil {
				t.Fatal(err)
			}
			if answer["kept"] != true || answer["removed"] != false || answer["keptReason"] != keptReasonNotRegistered || answer["keptCode"] != tc.code {
				t.Fatalf("answer = %v, want kept not_registered with %s", answer, tc.code)
			}

			// A review says the same, and nothing about contents it did not read.
			answer, err = wireRemove(t, fx, fx.wtPath("demo"), map[string]any{"reportOnly": true})
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]any{"head": nil, "keptReason": keptReasonNotRegistered, "keptCode": tc.code}
			if got, _ := answer["report"].(map[string]any); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("report = %v, want only %v", answer["report"], want)
			}
			if answer["kept"] != false || answer["removed"] != false {
				t.Fatalf("answer = %v, want neither kept nor removed", answer)
			}
			assertSameTree(t, "the folder", before, treeOf(t, created.Path))
			if got := allRefsOf(t, fx); got != refs {
				t.Fatalf("refs changed from\n%s\nto\n%s", refs, got)
			}
		})
	}
}

// A main repository that cannot be read says nothing about the folder, so there
// is no code to discard it by.
func TestRemoveWorktreeGivesNoCodeWhenTheMainRepositoryCannotBeRead(t *testing.T) {
	fx, created := busyFixture(t, "feature/main-unreadable")
	_, err := wtAdminDir(context.Background(), filepath.Join(fx.Base, "no-such-repository"), created.Path)
	if err == nil || wtRegistrationCodeOf(err) != "" {
		t.Fatalf("err = %v (code %q), want one without a code", err, wtRegistrationCodeOf(err))
	}
	// A main repository whose `.git` is a pointer to nothing passes the path
	// checks.
	mainRepo := filepath.Join(fx.Root, "broken")
	pointGitAt(t, mainRepo, filepath.Join(fx.Base, "gone"))
	req := fx.deleteFolderReq(fx.wtPath("demo"))
	req.MainRepo = mainRepo
	before := treeOf(t, created.Path)
	res := mustRemove(t, req)
	if !res.Kept || res.KeptReason != keptReasonNotRegistered || res.KeptCode != "" || res.Detail == "" {
		t.Fatalf("res = %+v, want kept not_registered with no code", res)
	}
	req.DiscardUnregistered, req.ReportOnly = false, true
	res = mustRemove(t, req)
	if r := res.Report; res.Kept || res.Detail == "" || r == nil || r.Head != nil || r.KeptReason != keptReasonNotRegistered || r.KeptCode != "" {
		t.Fatalf("res = %+v, want a report that says not_registered with no code", res)
	}
	assertSameTree(t, "the folder", before, treeOf(t, created.Path))
}

// A main repository that may not be used is answered as that, and not as a folder git
// does not know.
func TestRemoveWorktreeRefusesAMainRepositoryThatMayNotBeUsed(t *testing.T) {
	fx, created := busyFixture(t, "feature/main-refused")
	planted := newPlantedProgram(t)
	settingsFile(t, filepath.Join(fx.MainRepo, ".git"), "filter.planted.smudge", planted.command)
	before := treeOf(t, created.Path)
	report, folder := fx.removeReq(fx.wtPath("demo")), fx.deleteFolderReq(fx.wtPath("demo"))
	report.ReportOnly = true
	for name, req := range map[string]worktreeRemoveRequest{
		"a removal": fx.removeReq(fx.wtPath("demo")), "a review": report, "a discard of the folder": folder,
	} {
		if res, err := removeWorktree(context.Background(), req); worktreePolicyRuleOf(err) != ruleRepositorySettings {
			t.Errorf("%s: res = %+v, err = %v, want the rule %s", name, res, err, ruleRepositorySettings)
		}
	}
	planted.assertNotRun(t)
	assertSameTree(t, "the folder", before, treeOf(t, created.Path))
}

func TestRemoveWorktreeAnswersBusyWhenTheListTimesOut(t *testing.T) {
	fx, created := busyFixture(t, "feature/list-timeout")
	prev := wtRegisteredWorktrees
	wtRegisteredWorktrees = func(context.Context, string) ([]gitWorktreeEntry, error) {
		return nil, &wtGitError{TimedOut: true, Err: context.DeadlineExceeded}
	}
	t.Cleanup(func() { wtRegisteredWorktrees = prev })
	for name, mod := range map[string]func(*worktreeRemoveRequest){
		"removal":       func(*worktreeRemoveRequest) {},
		"review":        func(r *worktreeRemoveRequest) { r.ReportOnly = true },
		"delete folder": func(r *worktreeRemoveRequest) { r.DiscardUnregistered = true },
	} {
		req := fx.removeReq(fx.wtPath("demo"))
		mod(&req)
		res := mustRemove(t, req)
		if !res.Busy || res.BusyReason != worktreeBusyStatusTimeout || res.Kept || res.Report != nil {
			t.Fatalf("%s: res = %+v, want busy %s", name, res, worktreeBusyStatusTimeout)
		}
	}
	assertWorktreeIntact(t, created.Path)
}

// ─── discardUnregistered ────────────────────────────────────────────────────

func TestDiscardUnregisteredActsOnThreeCodesOnly(t *testing.T) {
	for name, tc := range unregisteredCases() {
		t.Run(name, func(t *testing.T) {
			fx, created := busyFixture(t, "feature/delete-folder")
			wtWrite(t, filepath.Join(created.Path, "mine.txt"), "mine\n")
			tc.spoil(t, fx, created.Path)
			before := treeOf(t, created.Path)

			res := mustRemove(t, fx.deleteFolderReq(fx.wtPath("demo")))
			if !tc.discardable {
				if !res.Kept || res.Removed || res.KeptReason != keptReasonNotRegistered || res.KeptCode != tc.code {
					t.Fatalf("res = %+v, want kept not_registered with %s", res, tc.code)
				}
				assertSameTree(t, "the folder", before, treeOf(t, created.Path))
				if names := trashEntryNames(t, fx.Root); len(names) != 0 {
					t.Fatalf("the trash holds %v", names)
				}
				return
			}
			assertDiscarded(t, fx, res, created.Path, checkUnregisteredDiscarded)
			reapWorktreeTrash(fx.Root)
			if names := trashEntryNames(t, fx.Root); len(names) != 0 {
				t.Fatalf("the reaper left %v", names)
			}
		})
	}
}

// The rule is the computer's: a request with every other discard beside it does
// not get a refused folder deleted either.
func TestNoDiscardTogetherDeletesARepositoryOfItsOwn(t *testing.T) {
	fx, created := busyFixture(t, "feature/own-repository")
	mustDo(t, os.Remove(filepath.Join(created.Path, ".git")))
	wtMustGit(t, created.Path, "init", "-q")
	before := treeOf(t, created.Path)
	answer, err := wireRemove(t, fx, fx.wtPath("demo"), map[string]any{
		"discardUnregistered": true, "discardChanges": true, "discardUncommitted": true,
		"expectDigest": digestOf("anything"), "expectHead": nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	if answer["kept"] != true || answer["keptCode"] != keptCodeGitIsDirectory {
		t.Fatalf("answer = %v, want kept git_is_directory", answer)
	}
	assertSameTree(t, "the folder", before, treeOf(t, created.Path))
}

func TestDiscardUnregisteredIgnoresARegisteredWorktree(t *testing.T) {
	fx, created := busyFixture(t, "feature/registered-dirty")
	wtWrite(t, filepath.Join(created.Path, "mine.txt"), "mine\n")
	res := mustRemove(t, fx.deleteFolderReq(fx.wtPath("demo")))
	assertKept(t, res, keptReasonUncommittedWork, "", created.Path)
	assertStillRegistered(t, fx, created.Path)
}

// A's `.git` names B's record. Deleting A must leave nothing that leads to B,
// and B as it was.
func TestDiscardUnregisteredLeavesTheWorktreeItsPointerNamesAlone(t *testing.T) {
	for _, pointerStays := range []bool{false, true} {
		t.Run(fmt.Sprintf("pointer unlink fails %v", pointerStays), func(t *testing.T) {
			isolateTrashRecords(t)
			fx, a := busyFixture(t, "feature/a")
			b, err := ensureWorktree(context.Background(), fx.otherFeatureReq("feature/b"))
			mustDo(t, err)
			wtWrite(t, filepath.Join(b.Path, "b.txt"), "b's work\n")
			adminA, adminB := adminDirOf(t, fx, a.Path), adminDirOf(t, fx, b.Path)
			pointGitAt(t, a.Path, adminB)

			res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
			if !res.Kept || res.KeptCode != keptCodeBackPointerMismatch {
				t.Fatalf("res = %+v, want kept back_pointer_mismatch", res)
			}
			if got := adminDirOf(t, fx, b.Path); got != adminB {
				t.Fatalf("B's record = %s, want %s", got, adminB)
			}
			filesB, recordB := treeOf(t, b.Path), treeOf(t, adminB)

			restore := func() {}
			if pointerStays {
				restore = failTrashPointerUnlink(t)
			}
			res = mustRemove(t, fx.deleteFolderReq(fx.wtPath("demo")))
			assertRemoved(t, res, a.Path)
			if res.TrashPointerLeft != pointerStays || !res.ChangesDiscarded || lastCheck(res) != checkUnregisteredDiscarded {
				t.Fatalf("res = %+v", res)
			}
			_, lerr := os.Lstat(filepath.Join(onlyTrashEntry(t, fx.Root), ".git"))
			if pointerStays != (lerr == nil) {
				t.Fatalf("the trash entry's .git: %v", lerr)
			}
			restore()
			reapWorktreeTrash(fx.Root)
			reapWorktreeTrash(fx.Root)
			if names := trashEntryNames(t, fx.Root); len(names) != 0 {
				t.Fatalf("the reaper left %v", names)
			}
			if _, err := os.Lstat(adminA); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("A's own record is still there (%v)", err)
			}
			assertSameTree(t, "B's files", filesB, treeOf(t, b.Path))
			assertSameTree(t, "B's record", recordB, treeOf(t, adminB))
			assertStillRegistered(t, fx, b.Path)
		})
	}
}

// The record of a folder whose `.git` is gone can hold the only name of a commit.
func TestDiscardUnregisteredSavesADetachedHeadOfItsRecord(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, head := fx.detachedCompanionWithACommit(t, "feature/detached-record", "only-copy.txt")
	mustDo(t, os.Remove(filepath.Join(path, ".git")))
	res := mustRemove(t, fx.deleteFolderReq(fx.wtPath("lib")))
	assertDiscarded(t, fx, res, path, checkUnregisteredDiscarded)
	if res.RescueOutcome != rescueOutcomeBranchCreated || wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/"+res.RescueBranch) != head {
		t.Fatalf("res = %+v, want %s on a rescue branch", res, head)
	}
}

func TestDiscardUnregisteredKeepsASubmodulesOnlyCommit(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/unregistered-sub")
	sw.commitInSubmodule(t, "sub-work.txt")
	mustDo(t, os.Remove(filepath.Join(sw.path, ".git")))
	res := mustRemove(t, sw.fx.deleteFolderReq(sw.fx.wtPath("demo")))
	assertKept(t, res, keptReasonUnpushedWork, keptCodeSubmoduleWork, sw.path)
}

func TestDiscardUnregisteredRemovesAPristineSubmoduleCheckout(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/unregistered-clean-sub")
	mustDo(t, os.Remove(filepath.Join(sw.path, ".git")))
	res := mustRemove(t, sw.fx.deleteFolderReq(sw.fx.wtPath("demo")))
	assertDiscarded(t, sw.fx, res, sw.path, checkUnregisteredDiscarded)
	if _, err := os.Lstat(filepath.Join(onlyTrashEntry(t, sw.fx.Root), "sub", ".git")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the submodule's pointer is still there (%v)", err)
	}
}

// A repository made in the folder while the discard runs is a folder nobody
// confirmed.
func TestDiscardUnregisteredKeepsARepositoryMadeMeanwhile(t *testing.T) {
	setup := func(t *testing.T) (wtFixture, string) {
		fx, created := busyFixture(t, "feature/made-meanwhile")
		mustDo(t, os.Remove(filepath.Join(created.Path, ".git")))
		return fx, created.Path
	}
	t.Run("before its last check", func(t *testing.T) {
		fx, path := setup(t)
		onRemoveCheck(t, "folder_not_in_use_before_delete", func() { wtMustGit(t, path, "init", "-q") })
		res := mustRemove(t, fx.deleteFolderReq(fx.wtPath("demo")))
		if !res.Kept || res.KeptCode != keptCodeGitIsDirectory {
			t.Fatalf("res = %+v, want kept git_is_directory", res)
		}
	})
	for name, made := range map[string]struct{ init, gitDir string }{
		"after its last check":                 {"init -q", ".git"},
		"after its last check, a bare one too": {"init -q --bare", ""},
	} {
		t.Run(name, func(t *testing.T) {
			fx, path := setup(t)
			onTrashRename(t, func(entry string) { wtMustGit(t, entry, strings.Fields(made.init)...) })
			res := mustRemove(t, fx.deleteFolderReq(fx.wtPath("demo")))
			assertRemoveBusy(t, res, worktreeBusyChanging)
			if !isGitDirectory(filepath.Join(path, made.gitDir)) {
				t.Fatal("the new repository is gone")
			}
			if names := trashEntryNames(t, fx.Root); len(names) != 0 {
				t.Fatalf("the trash holds %v", names)
			}
		})
	}
	t.Run("another folder takes its place", func(t *testing.T) {
		fx, path := setup(t)
		onRemoveCheck(t, "folder_not_in_use_before_delete", func() {
			mustDo(t, os.Rename(path, path+"-aside"))
			wtWrite(t, filepath.Join(path, "theirs.txt"), "theirs\n")
		})
		res := mustRemove(t, fx.deleteFolderReq(fx.wtPath("demo")))
		assertRemoveBusy(t, res, worktreeBusyChanging)
		if _, err := os.Stat(filepath.Join(path, "theirs.txt")); err != nil {
			t.Error(err)
		}
		if names := trashEntryNames(t, fx.Root); len(names) != 0 {
			t.Errorf("the trash holds %v", names)
		}
	})
	t.Run("the worktree is repaired", func(t *testing.T) {
		fx, created := busyFixture(t, "feature/repaired")
		pointer, err := os.ReadFile(filepath.Join(created.Path, ".git"))
		mustDo(t, err)
		mustDo(t, os.Remove(filepath.Join(created.Path, ".git")))
		onRemoveCheck(t, "folder_not_in_use_before_delete", func() {
			wtWrite(t, filepath.Join(created.Path, ".git"), string(pointer))
		})
		res := mustRemove(t, fx.deleteFolderReq(fx.wtPath("demo")))
		assertRemoveBusy(t, res, worktreeBusyChanging)
		assertStillRegistered(t, fx, created.Path)
	})
}

// onRemoveCheck runs fn right before the named check, once.
func onRemoveCheck(t *testing.T, check string, fn func()) {
	t.Helper()
	prev := worktreeRemoveBeforeCheck
	done := false
	worktreeRemoveBeforeCheck = func(name string) {
		if name == check && !done {
			done = true
			fn()
		}
	}
	t.Cleanup(func() {
		worktreeRemoveBeforeCheck = prev
		if !done {
			t.Errorf("the check %s never ran", check)
		}
	})
}

func TestDiscardsAreBusyWhenTheRenameIsRefused(t *testing.T) {
	stubTrashRenamePause(t)
	refuse := func(t *testing.T) {
		errno := syscall.Errno(16) // EBUSY
		if runtime.GOOS == "windows" {
			errno = 5 // ERROR_ACCESS_DENIED
		}
		stubTrashRename(t, func(from, to string) error { return &os.LinkError{Op: "rename", Old: from, New: to, Err: errno} })
	}
	t.Run("unregistered", func(t *testing.T) {
		fx, created := busyFixture(t, "feature/rename-refused")
		mustDo(t, os.Remove(filepath.Join(created.Path, ".git")))
		refuse(t)
		before := treeOf(t, created.Path)
		res := mustRemove(t, fx.deleteFolderReq(fx.wtPath("demo")))
		assertRemoveBusy(t, res, worktreeBusyRenameDenied)
		assertSameTree(t, "the folder", before, treeOf(t, created.Path))
	})
	t.Run("uncommitted", func(t *testing.T) {
		fx, created := busyFixture(t, "feature/rename-refused-dirty")
		wtWrite(t, filepath.Join(created.Path, "mine.txt"), "mine\n")
		report := reviewOf(t, fx, fx.wtPath("demo"))
		refuse(t)
		res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), report))
		assertRemoveBusy(t, res, worktreeBusyRenameDenied)
		assertStillRegistered(t, fx, created.Path)
	})
}

// ─── reportOnly ─────────────────────────────────────────────────────────────

func TestReportOnlyReportsAndChangesNothing(t *testing.T) {
	fx, created := busyFixture(t, "feature/review")
	commitIn(t, created.Path, "committed.txt")
	// The first entry starts with a space, and an index whose times are stale is
	// what makes an ordinary status rewrite it.
	wtWrite(t, filepath.Join(created.Path, "README.md"), "demo\nan edit\n")
	wtWrite(t, filepath.Join(created.Path, "new folder", "a b.txt"), "untracked\n")
	old := time.Now().Add(-time.Hour)
	mustDo(t, os.Chtimes(filepath.Join(created.Path, "committed.txt"), old, old))

	head := wtMustGit(t, created.Path, "rev-parse", "HEAD")
	digest := reviewDigestOf(t, created.Path, head, "README.md", filepath.Join("new folder", "a b.txt"))
	adminDir := adminDirOf(t, fx, created.Path)
	files, record, refs := treeOf(t, created.Path), treeOf(t, adminDir), allRefsOf(t, fx)

	answer, err := wireRemove(t, fx, fx.wtPath("demo"), map[string]any{
		"reportOnly": true, "discardChanges": true, "discardUnregistered": true, "discardUncommitted": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if answer["removed"] != false || answer["kept"] != false || answer["busy"] == true {
		t.Fatalf("answer = %v, want nothing but a report", answer)
	}
	report, _ := answer["report"].(map[string]any)
	want := map[string]any{
		"head": head, "digest": digest, "dirtyCount": 2.0, "unpushedCount": 1.0,
		"dirtySample": []any{" M README.md", "?? new folder/a b.txt"}, "keptReason": keptReasonUncommittedWork,
	}
	if fmt.Sprint(report) != fmt.Sprint(want) {
		t.Fatalf("report =\n%v\nwant\n%v", report, want)
	}
	assertSameTree(t, "the folder", files, treeOf(t, created.Path))
	assertSameTree(t, "its record", record, treeOf(t, adminDir))
	if got := allRefsOf(t, fx); got != refs {
		t.Fatalf("refs changed from\n%s\nto\n%s", refs, got)
	}
}

func TestReportOnlyOfACleanWorktree(t *testing.T) {
	fx, created := busyFixture(t, "feature/clean-review")
	report := reviewOf(t, fx, fx.wtPath("demo"))
	if report.DirtyCount == nil || *report.DirtyCount != 0 || report.KeptReason != "" || report.OperationMarker != "" || report.Autostash {
		t.Fatalf("report = %+v, want nothing to keep", report)
	}
	assertStillRegistered(t, fx, created.Path)
}

// The digest covers every entry, the sample the first 200 of them, a rename is
// one, and no entry is longer than the server takes.
func TestReportOnlyBoundsItsSample(t *testing.T) {
	fx, created := busyFixture(t, "feature/big-review")
	wtMustGit(t, created.Path, "mv", "README.md", "RENAMED.md")
	// Listed first. Windows allows no path this long.
	long := strings.Repeat("a", 60)
	deep := filepath.Join(created.Path, long)
	if runtime.GOOS != "windows" {
		deep = filepath.Join(deep, long, long, long, long, long, long, long, long)
	}
	wtWrite(t, filepath.Join(deep, "x.txt"), "x\n")
	for i := range 250 {
		wtWrite(t, filepath.Join(created.Path, fmt.Sprintf("f%03d.txt", i)), "x\n")
	}
	report := reviewOf(t, fx, fx.wtPath("demo"))
	if *report.DirtyCount != 252 || len(report.DirtySample) != maxReportSample {
		t.Fatalf("dirtyCount = %d, %d samples; want 252 and %d", *report.DirtyCount, len(report.DirtySample), maxReportSample)
	}
	if report.DirtySample[0] != "R  RENAMED.md" {
		t.Fatalf("dirtySample[0] = %q, want the rename as one entry", report.DirtySample[0])
	}
	if got := len(report.DirtySample[1]); got > maxReportSampleLength || runtime.GOOS != "windows" && got != maxReportSampleLength {
		t.Fatalf("dirtySample[1] is %d long, want it cut to %d", got, maxReportSampleLength)
	}
	wtWrite(t, filepath.Join(created.Path, "f249.txt"), "x, and more\n")
	if reviewOf(t, fx, fx.wtPath("demo")).Digest == report.Digest {
		t.Fatal("the digest ends where the sample does")
	}
	if got := boundedUTF16("a😀b", 2); got != "a" {
		t.Fatalf("boundedUTF16 cut a pair in two: %q", got)
	}
	if got := boundedUTF16(strings.Repeat("長", 600), 512); got != strings.Repeat("長", 512) {
		t.Fatalf("boundedUTF16 kept %d bytes", len(got))
	}
}

func TestReportOnlyNamesASubmodulesWork(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/review-sub")
	sw.commitInSubmodule(t, "sub-work.txt")
	// Before the changed files, which a discard would give up, and without any.
	for dirty, ignore := range []string{"all", "none"} {
		wtMustGit(t, sw.path, "config", "submodule.sub.ignore", ignore)
		report := reviewOf(t, sw.fx, sw.fx.wtPath("demo"))
		if *report.DirtyCount != dirty || report.KeptReason != keptReasonUnpushedWork || report.KeptCode != keptCodeSubmoduleWork {
			t.Fatalf("report = %+v, want %d changed files and unpushed_work / submodule_work", report, dirty)
		}
	}
}

// ─── discardUncommitted ─────────────────────────────────────────────────────

func TestDiscardUncommittedRemovesWhatItsReviewShowed(t *testing.T) {
	fx, created := busyFixture(t, "feature/discard")
	wtWrite(t, filepath.Join(created.Path, "README.md"), "demo\nan edit\n")
	wtWrite(t, filepath.Join(created.Path, "untracked.txt"), "mine\n")
	answer, err := wireRemove(t, fx, fx.wtPath("demo"), map[string]any{"reportOnly": true})
	if err != nil {
		t.Fatal(err)
	}
	report := answer["report"].(map[string]any)
	answer, err = wireRemove(t, fx, fx.wtPath("demo"), map[string]any{
		"discardUncommitted": true, "expectDigest": report["digest"], "expectHead": report["head"],
	})
	if err != nil {
		t.Fatal(err)
	}
	checks, _ := answer["checksPassed"].([]any)
	if answer["removed"] != true || answer["changesDiscarded"] != true || len(checks) == 0 || checks[len(checks)-1] != checkUncommittedDiscarded {
		t.Fatalf("answer = %v, want removed with the changes discarded", answer)
	}
	if _, err := os.Lstat(created.Path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the folder is still there (%v)", err)
	}
	reapWorktreeTrash(fx.Root)
	if names := trashEntryNames(t, fx.Root); len(names) != 0 {
		t.Fatalf("the reaper left %v", names)
	}
}

// Each way a folder can differ from its review, before the discard starts.
func TestDiscardUncommittedKeepsAFolderChangedSinceItsReview(t *testing.T) {
	file := func(path, name string) string { return filepath.Join(path, name) }
	cases := map[string]func(t *testing.T, path string){
		"a new file":        func(t *testing.T, path string) { wtWrite(t, file(path, "later.txt"), "later\n") },
		"a clean file edit": func(t *testing.T, path string) { wtWrite(t, file(path, "clean.txt"), "edited\n") },
		"a clean file gone": func(t *testing.T, path string) { mustDo(t, os.Remove(file(path, "clean.txt"))) },
		"an untracked file gone": func(t *testing.T, path string) {
			mustDo(t, os.Remove(file(path, "untracked.txt")))
		},
		"only staged": func(t *testing.T, path string) { wtMustGit(t, path, "add", "README.md") },
		"a listed file edited again": func(t *testing.T, path string) {
			wtWrite(t, file(path, "README.md"), "demo\nan edit, and another\n")
		},
		"a listed file edited again, at the same size": func(t *testing.T, path string) {
			wtWrite(t, file(path, "untracked.txt"), "MINE\n")
			later := time.Now().Add(2 * time.Second)
			mustDo(t, os.Chtimes(file(path, "untracked.txt"), later, later))
		},
		"everything committed": func(t *testing.T, path string) { commitIn(t, path, "committed-later.txt") },
		"an empty commit": func(t *testing.T, path string) {
			wtMustGit(t, path, "commit", "-q", "--allow-empty", "-m", "later")
		},
		"everything undone": func(t *testing.T, path string) {
			wtMustGit(t, path, "checkout", "-q", "--", ".")
			mustDo(t, os.Remove(file(path, "untracked.txt")))
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			fx, path := snapshotFixture(t, "feature/changed", map[string]string{"clean.txt": "clean\n"}, nil)
			wtWrite(t, file(path, "README.md"), "demo\nan edit\n")
			wtWrite(t, file(path, "untracked.txt"), "mine\n")
			report := reviewOf(t, fx, fx.wtPath("demo"))
			change(t, path)
			before := treeOf(t, path)

			req := fx.discardReq(fx.wtPath("demo"), report)
			// What keeps less never wins over the review.
			req.DiscardChanges = true
			res := mustRemove(t, req)
			assertChangedSinceReview(t, fx, res, path, keptReasonUncommittedWork)
			if hasCheck(res, "unchanged_since_review") {
				t.Fatalf("checks = %v, want it found before anything else ran", res.ChecksPassed)
			}
			assertSameTree(t, "the folder", before, treeOf(t, path))
			assertStillRegistered(t, fx, path)

			// What the answer reports is a review like any other.
			assertDiscarded(t, fx, mustRemove(t, fx.discardReq(fx.wtPath("demo"), res.Report)), path, checkUncommittedDiscarded)
		})
	}
}

// The same changes landing while the discard runs: after the review was found to
// hold, and after the folder moved.
func TestDiscardUncommittedKeepsAFolderChangedWhileItRuns(t *testing.T) {
	changes := map[string]func(t *testing.T, dir, gitDir string){
		"a new file":        func(t *testing.T, dir, _ string) { wtWrite(t, filepath.Join(dir, "later.txt"), "later\n") },
		"a clean file edit": func(t *testing.T, dir, _ string) { wtWrite(t, filepath.Join(dir, "clean.txt"), "edited\n") },
		"a listed file edited again": func(t *testing.T, dir, _ string) {
			wtWrite(t, filepath.Join(dir, "README.md"), "demo\nan edit, and another\n")
		},
		"an empty commit": func(t *testing.T, dir, gitDir string) {
			wtMustGit(t, dir, "--git-dir="+gitDir, "--work-tree="+dir, "commit", "-q", "--allow-empty", "-m", "later")
		},
		"staged": func(t *testing.T, dir, gitDir string) {
			wtMustGit(t, dir, "--git-dir="+gitDir, "--work-tree="+dir, "add", "README.md")
		},
	}
	for name, change := range changes {
		for _, when := range []string{"before the rename", "after the rename"} {
			t.Run(name+" "+when, func(t *testing.T) {
				fx, path := snapshotFixture(t, "feature/meanwhile", map[string]string{"clean.txt": "clean\n"}, nil)
				wtWrite(t, filepath.Join(path, "README.md"), "demo\nan edit\n")
				report := reviewOf(t, fx, fx.wtPath("demo"))
				adminDir := adminDirOf(t, fx, path)
				if when == "before the rename" {
					onRemoveCheck(t, checkUncommittedDiscarded, func() { change(t, path, adminDir) })
				} else {
					onTrashRename(t, func(entry string) { change(t, entry, adminDir) })
				}
				res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), report))
				assertChangedSinceReview(t, fx, res, path, keptReasonUncommittedWork)
				if res.Report.Digest == report.Digest {
					t.Fatal("the fresh report has the old digest")
				}
				assertStillRegistered(t, fx, path)
			})
		}
	}
}

// git's status is the same whatever happens inside a repository of its own in
// the worktree, and when it cannot be read at all.
func TestDiscardUncommittedSeesEditsGitsStatusDoesNot(t *testing.T) {
	setups := map[string]func(t *testing.T, path string) (edited string, reason string){
		"in a nested repository": func(t *testing.T, path string) (string, string) {
			nested := filepath.Join(path, "nested")
			wtWrite(t, filepath.Join(nested, "deep", "mine.txt"), "mine\n")
			ownRepository(t, nested, true)
			return filepath.Join(nested, "deep", "mine.txt"), keptReasonUncommittedWork
		},
		"with an index that cannot be read": func(t *testing.T, path string) (string, string) {
			wtWrite(t, filepath.Join(path, "deep", "mine.txt"), "mine\n")
			corruptIndex(t, path)
			return filepath.Join(path, "deep", "mine.txt"), keptReasonStateUnreadable
		},
	}
	for name, setup := range setups {
		for _, when := range []string{"after the review", "before the rename", "after the rename"} {
			t.Run(name+" "+when, func(t *testing.T) {
				fx, created := busyFixture(t, "feature/unseen-edit")
				file, reason := setup(t, created.Path)
				rel, err := filepath.Rel(created.Path, file)
				mustDo(t, err)
				report := reviewOf(t, fx, fx.wtPath("demo"))
				edit := func(dir string) { wtWrite(t, filepath.Join(dir, rel), "mine, and more\n") }
				switch when {
				case "after the review":
					edit(created.Path)
				case "before the rename":
					onRemoveCheck(t, checkUncommittedDiscarded, func() { edit(created.Path) })
				default:
					onTrashRename(t, edit)
				}
				res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), report))
				assertChangedSinceReview(t, fx, res, created.Path, reason)
				if raw, err := os.ReadFile(file); err != nil || string(raw) != "mine, and more\n" {
					t.Fatalf("the edit is gone: %q, %v", raw, err)
				}
				worktreeRemoveAfterTrashRename = func(string) {}
				assertDiscarded(t, fx, mustRemove(t, fx.discardReq(fx.wtPath("demo"), res.Report)), created.Path, checkUncommittedDiscarded)
			})
		}
	}
}

// A check after the rename that cannot run proves nothing: the folder goes back
// and is asked about again.
func TestDiscardUncommittedIsBusyWhenTheLastCheckTimesOut(t *testing.T) {
	fx, created := busyFixture(t, "feature/discard-timeout")
	wtWrite(t, filepath.Join(created.Path, "mine.txt"), "mine\n")
	report := reviewOf(t, fx, fx.wtPath("demo"))
	prev := trashEntryStatus
	onTrashRename(t, func(string) {
		trashEntryStatus = func(context.Context, string, ...string) (string, error) {
			return "", &wtGitError{TimedOut: true, Err: context.DeadlineExceeded}
		}
	})
	t.Cleanup(func() { trashEntryStatus = prev })
	res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), report))
	assertRemoveBusy(t, res, worktreeBusyChanging)
	trashEntryStatus = prev
	assertStillRegistered(t, fx, created.Path)
}

var deviceRefusalPattern = regexp.MustCompile(`^(?:__[a-z_]+__: )?path policy refused \(([a-z0-9_]{1,64})\)`)

func assertDeviceRefusal(t *testing.T, err error, rule string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want %s", rule)
	}
	m := deviceRefusalPattern.FindStringSubmatch(err.Error())
	if m == nil || m[1] != rule {
		t.Fatalf("error %q, want the rule %s where the server reads it", err, rule)
	}
}

func TestDiscardUncommittedIsRefusedWithoutItsReview(t *testing.T) {
	fx, created := busyFixture(t, "feature/no-review")
	wtWrite(t, filepath.Join(created.Path, "mine.txt"), "mine\n")
	report := reviewOf(t, fx, fx.wtPath("demo"))
	for name, extra := range map[string]map[string]any{
		"no digest":          {"expectHead": *report.Head},
		"no head":            {"expectDigest": report.Digest},
		"neither":            {},
		"a digest of no use": {"expectDigest": strings.ToUpper(report.Digest), "expectHead": *report.Head},
	} {
		extra["discardUncommitted"] = true
		_, err := wireRemove(t, fx, fx.wtPath("demo"), extra)
		t.Log(name)
		assertDeviceRefusal(t, err, "discard_review_missing")
	}
	assertStillRegistered(t, fx, created.Path)
}

func TestDiscardUncommittedOfAWorktreeWithoutAHead(t *testing.T) {
	fx, created := busyFixture(t, "feature/no-head")
	wtMustGit(t, created.Path, "symbolic-ref", "HEAD", "refs/heads/not-there")
	answer, err := wireRemove(t, fx, fx.wtPath("demo"), map[string]any{"reportOnly": true})
	if err != nil {
		t.Fatal(err)
	}
	report := answer["report"].(map[string]any)
	head, present := report["head"]
	if !present || head != nil || !reviewDigestPattern.MatchString(fmt.Sprint(report["digest"])) {
		t.Fatalf("report = %v, want head null and a digest", report)
	}
	if _, present := report["unpushedCount"]; present {
		t.Fatalf("report = %v, no HEAD has no count", report)
	}
	confirm := map[string]any{"discardUncommitted": true, "expectDigest": report["digest"], "expectHead": nil}
	answer, err = wireRemove(t, fx, fx.wtPath("demo"), confirm)
	if err != nil {
		t.Fatal(err)
	}
	if answer["kept"] != true || answer["keptReason"] != keptReasonRescueFailed {
		t.Fatalf("answer = %v, want kept rescue_failed", answer)
	}

	wtMustGit(t, fx.MainRepo, "branch", "not-there", "main")
	before, refs := treeOf(t, created.Path), allRefsOf(t, fx)
	_, err = wireRemove(t, fx, fx.wtPath("demo"), confirm)
	assertDeviceRefusal(t, err, "discard_review_stale")
	assertSameTree(t, "the folder", before, treeOf(t, created.Path))
	if got := allRefsOf(t, fx); got != refs {
		t.Fatalf("refs changed from\n%s\nto\n%s", refs, got)
	}
	delete(confirm, "expectHead")
	_, err = wireRemove(t, fx, fx.wtPath("demo"), confirm)
	assertDeviceRefusal(t, err, "discard_review_missing")
}

func TestDiscardUncommittedKeepsEveryCommit(t *testing.T) {
	for _, defaultBranch := range []string{"main", ""} {
		t.Run("default branch "+defaultBranch, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			path, head := fx.detachedCompanionWithACommit(t, "feature/discard-detached", "only-copy.txt")
			wtWrite(t, filepath.Join(path, "dirty.txt"), "dirty\n")
			req := fx.discardReq(fx.wtPath("lib"), reviewOf(t, fx, fx.wtPath("lib")))
			req.DefaultBranch = defaultBranch
			// Never honoured here: nothing of a discarded folder is pushed.
			yes := true
			req.AllowRescuePush = &yes
			remote := wtMustGit(t, fx.Remote, "for-each-ref")
			res := mustRemove(t, req)
			assertDiscarded(t, fx, res, path, checkUncommittedDiscarded)
			if res.RescueOutcome != rescueOutcomeBranchCreated || wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/"+res.RescueBranch) != head {
				t.Fatalf("res = %+v, want %s on a rescue branch", res, head)
			}
			if got := wtMustGit(t, fx.Remote, "for-each-ref"); got != remote {
				t.Fatalf("the remote changed from\n%s\nto\n%s", remote, got)
			}
		})
	}
	t.Run("on its branch", func(t *testing.T) {
		fx, created := busyFixture(t, "feature/discard-branch")
		head := commitIn(t, created.Path, "committed.txt")
		wtWrite(t, filepath.Join(created.Path, "dirty.txt"), "dirty\n")
		res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo"))))
		assertDiscarded(t, fx, res, created.Path, checkUncommittedDiscarded)
		if got := localBranchSha(t, fx, "feature/discard-branch"); got != head {
			t.Fatalf("the branch is at %s, want %s", got, head)
		}
	})
}

func TestDiscardUncommittedNeverDiscardsASubmodulesWork(t *testing.T) {
	t.Run("a commit", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, "feature/discard-sub-commit")
		sw.commitInSubmodule(t, "sub-work.txt")
		res := mustRemove(t, sw.fx.discardReq(sw.fx.wtPath("demo"), reviewOf(t, sw.fx, sw.fx.wtPath("demo"))))
		assertKept(t, res, keptReasonUnpushedWork, keptCodeSubmoduleWork, sw.path)
	})
	t.Run("a file the superproject does not show", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, "feature/discard-sub-hidden")
		wtMustGit(t, sw.path, "config", "submodule.sub.ignore", "all")
		wtWrite(t, filepath.Join(sw.path, "dirty.txt"), "dirty\n")
		report := reviewOf(t, sw.fx, sw.fx.wtPath("demo"))
		wtWrite(t, filepath.Join(sw.sub, "later.txt"), "later\n")
		res := mustRemove(t, sw.fx.discardReq(sw.fx.wtPath("demo"), report))
		assertKept(t, res, keptReasonUncommittedWork, keptCodeSubmoduleWork, sw.path)
	})
	t.Run("a file written during the move", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, "feature/discard-sub-meanwhile")
		wtWrite(t, filepath.Join(sw.path, "dirty.txt"), "dirty\n")
		report := reviewOf(t, sw.fx, sw.fx.wtPath("demo"))
		onTrashRename(t, func(entry string) { wtWrite(t, filepath.Join(entry, "sub", "later.txt"), "later\n") })
		res := mustRemove(t, sw.fx.discardReq(sw.fx.wtPath("demo"), report))
		assertRemoveBusy(t, res, worktreeBusyChanging)
		if _, err := os.Lstat(filepath.Join(sw.sub, "later.txt")); err != nil {
			t.Fatalf("the file is gone: %v", err)
		}
		assertStillRegistered(t, sw.fx, sw.path)
	})
	t.Run("nothing in it, beside a bare repository", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, "feature/discard-sub-clean")
		bareRepository(t, filepath.Join(sw.path, "nested.git"), true)
		res := mustRemove(t, sw.fx.discardReq(sw.fx.wtPath("demo"), reviewOf(t, sw.fx, sw.fx.wtPath("demo"))))
		assertDiscarded(t, sw.fx, res, sw.path, checkUncommittedDiscarded)
		if _, err := os.Lstat(filepath.Join(onlyTrashEntry(t, sw.fx.Root), "sub", ".git")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the submodule's pointer is still there (%v)", err)
		}
	})
}

// ownRepository makes dir a repository of its own, with its files committed. With
// pushed a remote-tracking branch holds that commit too.
func ownRepository(t *testing.T, dir string, pushed bool) {
	t.Helper()
	mustDo(t, os.MkdirAll(dir, 0o755))
	wtMustGit(t, dir, "init", "-q")
	commitOwnFile(t, dir, pushed)
}

// commitOwnFile makes the first commit of the repository at dir. With pushed a
// remote-tracking branch holds it too.
func commitOwnFile(t *testing.T, dir string, pushed bool) {
	t.Helper()
	wtWrite(t, filepath.Join(dir, "own.txt"), "own\n")
	wtConfigRepo(t, dir)
	wtMustGit(t, dir, "add", "-A")
	wtMustGit(t, dir, "commit", "-q", "-m", "nested")
	if pushed {
		wtMustGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	}
}

// bareRepository makes dir a bare repository with one commit. With pushed a
// remote-tracking branch holds that commit too.
func bareRepository(t *testing.T, dir string, pushed bool) {
	t.Helper()
	from := filepath.Join(t.TempDir(), "from")
	ownRepository(t, from, false)
	wtMustGit(t, from, "clone", "-q", "--bare", from, dir)
	wtConfigRepo(t, dir)
	if pushed {
		wtMustGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	}
}

// bareFixture is a bare repository whose files are committed in the worktree at path
// and pushed, as a test's fixture is.
func bareFixture(t *testing.T, path string) string {
	t.Helper()
	dir := filepath.Join(path, "testdata", "repo.git")
	bareRepository(t, dir, false)
	wtMustGit(t, path, "add", "testdata")
	wtMustGit(t, path, "commit", "-q", "-m", "a fixture")
	wtMustGit(t, path, "push", "-q", "origin", "HEAD")
	return dir
}

// repositoryOverFiles makes a folder of the worktree's own, pushed files a
// repository too. git's status is clean, and never names it.
func repositoryOverFiles(t *testing.T, path string, pushed bool) string {
	t.Helper()
	dir := filepath.Join(path, "lib")
	wtWrite(t, filepath.Join(dir, "own.txt"), "own\n")
	commitIn(t, path, "beside.txt")
	wtMustGit(t, path, "push", "-q", "origin", "HEAD")
	ownRepository(t, dir, pushed)
	return dir
}

// recordedWhereGitIgnoresIt makes a repository that the index of the worktree at path
// has, in a folder that git ignores.
func recordedWhereGitIgnoresIt(t *testing.T, path string, pushed bool) string {
	t.Helper()
	dir := filepath.Join(path, "dist", "nested")
	ownRepository(t, dir, pushed)
	wtMustGit(t, path, "add", "--force", "dist/nested")
	wtMustGit(t, path, "commit", "-q", "-m", "record nested")
	wtMustGit(t, path, "push", "-q", "origin", "HEAD")
	return dir
}

// emptyOfRepositories takes every repository of its own out of the worktree at path,
// and brings the worktree and its remote branch back to the commit start.
func emptyOfRepositories(t *testing.T, path, start string) {
	t.Helper()
	mustDo(t, filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == ".git" && filepath.Dir(p) != path {
			if err = os.RemoveAll(p); d.IsDir() && err == nil {
				err = filepath.SkipDir
			}
		}
		return err
	}))
	wtMustGit(t, path, "reset", "-q", "--hard", start)
	wtMustGit(t, path, "clean", "-ffdxq")
	wtMustGit(t, path, "push", "-q", "--force", "origin", "HEAD")
}

func TestDiscardUncommittedKeepsARepositoryWithACommitOfItsOwn(t *testing.T) {
	fx, created := busyFixture(t, "feature/nested-commit")
	start := wtMustGit(t, created.Path, "rev-parse", "HEAD")
	commit := func(t *testing.T, dir string) {
		t.Helper()
		wtMustGit(t, dir, "commit", "-q", "--allow-empty", "-m", "only here")
	}
	record := func(t *testing.T, path string) {
		t.Helper()
		ownRepository(t, filepath.Join(path, "nested"), false)
		wtMustGit(t, path, "add", "nested")
		wtMustGit(t, path, "commit", "-q", "-m", "record nested")
		wtMustGit(t, path, "push", "-q", "origin", "HEAD")
	}
	for name, setup := range map[string]func(t *testing.T, fx wtFixture, path string){
		"that git's status names": func(t *testing.T, _ wtFixture, path string) {
			ownRepository(t, filepath.Join(path, "tools", "nested"), false)
		},
		"over files of the worktree": func(t *testing.T, _ wtFixture, path string) {
			repositoryOverFiles(t, path, false)
		},
		"that the index records": func(t *testing.T, _ wtFixture, path string) {
			record(t, path)
		},
		"that the index records, where git ignores it": func(t *testing.T, _ wtFixture, path string) {
			recordedWhereGitIgnoresIt(t, path, false)
		},
		// git's status of the whole worktree fails on this one.
		"that the index records, whose HEAD cannot be read": func(t *testing.T, _ wtFixture, path string) {
			record(t, path)
			wtWrite(t, filepath.Join(path, "nested", ".git", "HEAD"), "")
		},
		"on a branch that is not checked out": func(t *testing.T, _ wtFixture, path string) {
			dir := filepath.Join(path, "nested")
			ownRepository(t, dir, true)
			wtMustGit(t, dir, "checkout", "-q", "-b", "side")
			commit(t, dir)
			wtMustGit(t, dir, "checkout", "-q", "-")
		},
		"in a stash": func(t *testing.T, _ wtFixture, path string) {
			dir := filepath.Join(path, "nested")
			ownRepository(t, dir, true)
			wtWrite(t, filepath.Join(dir, "own.txt"), "an edit\n")
			wtMustGit(t, dir, "stash", "push", "-q")
		},
		"inside another one": func(t *testing.T, _ wtFixture, path string) {
			ownRepository(t, filepath.Join(path, "nested"), true)
			ownRepository(t, filepath.Join(path, "nested", "deep", "inner"), false)
		},
		"in its submodule": func(t *testing.T, _ wtFixture, path string) {
			dir := filepath.Join(path, "nested")
			ownRepository(t, dir, true)
			sub := filepath.Join(dir, "sub")
			mustDo(t, os.MkdirAll(sub, 0o755))
			mustDo(t, os.MkdirAll(filepath.Join(dir, ".git", "modules"), 0o755))
			wtMustGit(t, sub, "init", "-q", "--separate-git-dir="+filepath.Join(dir, ".git", "modules", "sub"))
			ownRepository(t, sub, false)
		},
		"whose HEAD cannot be read": func(t *testing.T, _ wtFixture, path string) {
			dir := filepath.Join(path, "nested")
			ownRepository(t, dir, true)
			wtWrite(t, filepath.Join(dir, ".git", "HEAD"), "")
		},
		"of a kind that only a later git reads": func(t *testing.T, _ wtFixture, path string) {
			dir := filepath.Join(path, "nested")
			ownRepository(t, dir, true)
			settingsFile(t, filepath.Join(dir, ".git"), "core.repositoryFormatVersion", "1")
			settingsFile(t, filepath.Join(dir, ".git"), "extensions.fromLater", "true")
		},
		"a bare one": func(t *testing.T, _ wtFixture, path string) {
			bareRepository(t, filepath.Join(path, "backups", "nested.git"), false)
		},
		"a bare one that is only staged here": func(t *testing.T, _ wtFixture, path string) {
			bareRepository(t, filepath.Join(path, "nested.git"), false)
			wtMustGit(t, path, "add", "nested.git")
		},
		"a bare one that is committed here, and has a commit since": func(t *testing.T, _ wtFixture, path string) {
			dir := bareFixture(t, path)
			since := wtMustGit(t, dir, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "since")
			wtMustGit(t, dir, "update-ref", "HEAD", since)
		},
		"a worktree with a detached HEAD": func(t *testing.T, fx wtFixture, path string) {
			dir := filepath.Join(path, "side")
			wtMustGit(t, fx.MainRepo, "worktree", "add", "-q", "--detach", dir)
			commit(t, dir)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(func() { emptyOfRepositories(t, created.Path, start) })
			setup(t, fx, created.Path)
			wtWrite(t, filepath.Join(created.Path, "dirty.txt"), "dirty\n")
			report := reviewOf(t, fx, fx.wtPath("demo"))
			if report.KeptReason != keptReasonUncommittedWork || report.KeptCode != keptCodeNestedRepository {
				t.Fatalf("report = %+v, want %s", report, keptCodeNestedRepository)
			}
			before := treeOf(t, created.Path)
			res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), report))
			assertKept(t, res, keptReasonUncommittedWork, keptCodeNestedRepository, created.Path)
			assertSameTree(t, created.Path, before, treeOf(t, created.Path))
			if names := trashEntryNames(t, fx.Root); len(names) != 0 || res.ChangesDiscarded || res.Detail == "" {
				t.Fatalf("res = %+v, trash = %v, want a reason and nothing discarded", res, names)
			}
		})
	}
}

// No status shows a commit in a repository over files that did not change, so no
// digest does either.
func TestDiscardUncommittedSeesACommitMadeRightBeforeTheRename(t *testing.T) {
	fx, created := busyFixture(t, "feature/nested-late")
	dir := repositoryOverFiles(t, created.Path, true)
	wtWrite(t, filepath.Join(created.Path, "dirty.txt"), "dirty\n")
	report := reviewOf(t, fx, fx.wtPath("demo"))
	if report.KeptCode != "" {
		t.Fatalf("report = %+v, want no code: everything is pushed", report)
	}
	onRemoveCheck(t, checkUncommittedDiscarded, func() {
		wtMustGit(t, dir, "commit", "-q", "--allow-empty", "-m", "late")
	})
	res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), report))
	assertKept(t, res, keptReasonUncommittedWork, keptCodeNestedRepository, created.Path)
}

// The commit comes after the last proof at the worktree's own path, and changes
// nothing that the worktree's own git shows.
func TestDiscardUncommittedSeesACommitMadeDuringTheRename(t *testing.T) {
	for name, tc := range map[string]struct {
		setup func(t *testing.T, path string) (dir string)
		late  func(t *testing.T, dir string)
	}{
		"over files of the worktree": {
			setup: func(t *testing.T, path string) string { return repositoryOverFiles(t, path, true) },
			late: func(t *testing.T, dir string) {
				wtMustGit(t, dir, "commit", "-q", "--allow-empty", "-m", "late")
			},
		},
		// On a branch that is not checked out, and not among the files that git's status
		// lists: neither that nor the mark of the files shows it.
		"that the index records, with its history where git ignores it": {
			setup: func(t *testing.T, path string) string {
				dir := recordedWhereGitIgnoresIt(t, path, true)
				mustDo(t, os.Rename(filepath.Join(dir, ".git"), filepath.Join(path, "dist", "history")))
				wtWrite(t, filepath.Join(dir, ".git"), "gitdir: ../history\n")
				return dir
			},
			late: func(t *testing.T, dir string) {
				wtMustGit(t, dir, "update-ref", "refs/heads/late",
					wtMustGit(t, dir, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "late"))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx, created := busyFixture(t, "feature/nested-later")
			dir := tc.setup(t, created.Path)
			report := reviewOf(t, fx, fx.wtPath("demo"))
			if report.KeptCode != "" {
				t.Fatalf("report = %+v, want no code: everything is pushed", report)
			}
			within, err := filepath.Rel(created.Path, dir)
			mustDo(t, err)
			onTrashRename(t, func(entry string) { tc.late(t, filepath.Join(entry, within)) })
			res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), report))
			assertKept(t, res, keptReasonUncommittedWork, keptCodeChangedSinceReview, created.Path)
			if res.Report == nil || res.Report.KeptCode != keptCodeNestedRepository {
				t.Fatalf("the fresh report = %+v, want nested_repository", res.Report)
			}
		})
	}
}

func TestDiscardUncommittedOfARepositoryWhoseCommitsAreKept(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, fx wtFixture, path string) (branch string){
		"pushed": func(t *testing.T, _ wtFixture, path string) string {
			ownRepository(t, filepath.Join(path, "nested"), true)
			ownRepository(t, filepath.Join(path, "nested", "inner"), true)
			return ""
		},
		"pushed, over files of the worktree": func(t *testing.T, _ wtFixture, path string) string {
			repositoryOverFiles(t, path, true)
			return ""
		},
		"bare": func(t *testing.T, _ wtFixture, path string) string {
			bareRepository(t, filepath.Join(path, "nested.git"), true)
			bareFixture(t, path)
			return ""
		},
		"with no commit": func(t *testing.T, _ wtFixture, path string) string {
			wtWrite(t, filepath.Join(path, "nested", "own.txt"), "own\n")
			wtMustGit(t, filepath.Join(path, "nested"), "init", "-q")
			return ""
		},
		"a pointer to nothing": func(t *testing.T, fx wtFixture, path string) string {
			wtWrite(t, filepath.Join(path, "nested", "own.txt"), "own\n")
			pointGitAt(t, filepath.Join(path, "nested"), filepath.Join(fx.Base, "gone"))
			return ""
		},
		// What a coding agent makes for its own helpers.
		"a worktree on its branch": func(t *testing.T, fx wtFixture, path string) string {
			dir := filepath.Join(path, ".claude", "worktrees", "helper")
			wtMustGit(t, fx.MainRepo, "worktree", "add", "-q", "-b", "helper", dir)
			wtMustGit(t, dir, "commit", "-q", "--allow-empty", "-m", "only on this branch")
			return "helper"
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx, created := busyFixture(t, "feature/nested-kept")
			branch := setup(t, fx, created.Path)
			wtWrite(t, filepath.Join(created.Path, "dirty.txt"), "dirty\n")
			was := ""
			if branch != "" {
				was = localBranchSha(t, fx, branch)
			}
			res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo"))))
			assertDiscarded(t, fx, res, created.Path, checkUncommittedDiscarded)
			if branch != "" && localBranchSha(t, fx, branch) != was {
				t.Fatalf("the branch %s moved from %s", branch, was)
			}
		})
	}
}

func TestNestedWorkIsNoProofPastItsBoundOrItsTime(t *testing.T) {
	fx, created := busyFixture(t, "feature/nested-bound")
	for _, name := range []string{"one", "two"} {
		ownRepository(t, filepath.Join(created.Path, name), true)
	}
	adminDir := adminDirOf(t, fx, created.Path)
	bound := maxNestedRepositories
	t.Cleanup(func() { maxNestedRepositories = bound })
	for limit, want := range map[int]bool{2: false, 1: true} {
		maxNestedRepositories = limit
		if kept, err := wtNestedWork(context.Background(), created.Path, adminDir); err != nil || (kept != "") != want {
			t.Errorf("with at most %d repositories: %q, %v, want kept %v", limit, kept, err, want)
		}
	}
	maxNestedRepositories = bound
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := wtNestedWork(ctx, created.Path, adminDir); !wtGitTimedOut(err) {
		t.Fatalf("err = %v, want a read that ran out of time", err)
	}
}

// ─── a state that cannot be read ────────────────────────────────────────────

func corruptIndex(t *testing.T, path string) (repair func()) {
	t.Helper()
	index := filepath.Join(wtMustGit(t, path, "rev-parse", "--absolute-git-dir"), "index")
	raw, err := os.ReadFile(index)
	mustDo(t, err)
	mustDo(t, os.WriteFile(index, []byte("not an index"), 0o644))
	return func() { mustDo(t, os.WriteFile(index, raw, 0o644)) }
}

func TestDiscardOfAWorktreeWhoseStateCannotBeRead(t *testing.T) {
	setup := func(t *testing.T) (wtFixture, string, func()) {
		fx, created := busyFixture(t, "feature/corrupt")
		commitIn(t, created.Path, "committed.txt")
		wtWrite(t, filepath.Join(created.Path, "mine.txt"), "mine\n")
		return fx, created.Path, corruptIndex(t, created.Path)
	}
	t.Run("no discard", func(t *testing.T) {
		fx, path, _ := setup(t)
		assertKept(t, mustRemove(t, fx.removeReq(fx.wtPath("demo"))), keptReasonStateUnreadable, "", path)
	})
	t.Run("reviewed", func(t *testing.T) {
		fx, path, _ := setup(t)
		report := reviewOf(t, fx, fx.wtPath("demo"))
		if report.StatusError == "" || report.DirtyCount != nil || report.DirtySample != nil || report.KeptReason != keptReasonStateUnreadable ||
			!reviewDigestPattern.MatchString(report.Digest) {
			t.Fatalf("report = %+v, want a status error and a digest", report)
		}
		assertDiscarded(t, fx, mustRemove(t, fx.discardReq(fx.wtPath("demo"), report)), path, checkUncommittedDiscarded)
		if got := localBranchSha(t, fx, "feature/corrupt"); got != *report.Head {
			t.Fatalf("the branch is at %s, want %s", got, *report.Head)
		}
	})
	t.Run("feature delete", func(t *testing.T) {
		fx, path, _ := setup(t)
		req := fx.removeReq(fx.wtPath("demo"))
		req.DiscardChanges = true
		res := mustRemove(t, req)
		assertRemoved(t, res, path)
		if !res.ChangesDiscarded {
			t.Fatalf("res = %+v, want changesDiscarded", res)
		}
	})
	t.Run("nor searched for other repositories", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("git for Windows goes on without a patterns file that is a folder")
		}
		fx, path, repair := setup(t)
		repair()
		wtMustGit(t, fx.MainRepo, "config", "core.excludesFile", filepath.ToSlash(t.TempDir()))
		report := reviewOf(t, fx, fx.wtPath("demo"))
		if report.StatusError == "" || report.KeptReason != keptReasonStateUnreadable || report.KeptCode != "" {
			t.Fatalf("report = %+v, want a status error and %s", report, keptReasonStateUnreadable)
		}
		res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), report))
		assertKept(t, res, keptReasonStateUnreadable, "", path)
		if !strings.Contains(res.Detail, "could not look for git repositories") {
			t.Fatalf("detail = %q", res.Detail)
		}
	})
	t.Run("repaired after its review", func(t *testing.T) {
		fx, path, repair := setup(t)
		report := reviewOf(t, fx, fx.wtPath("demo"))
		repair()
		assertChangedSinceReview(t, fx, mustRemove(t, fx.discardReq(fx.wtPath("demo"), report)), path, keptReasonUncommittedWork)
	})
	t.Run("broken after its review", func(t *testing.T) {
		fx, path, repair := setup(t)
		repair()
		report := reviewOf(t, fx, fx.wtPath("demo"))
		corruptIndex(t, path)
		assertChangedSinceReview(t, fx, mustRemove(t, fx.discardReq(fx.wtPath("demo"), report)), path, keptReasonStateUnreadable)
	})
}

// ─── operations stopped part-way ────────────────────────────────────────────

func TestDiscardUncommittedOfAStoppedRebaseKeepsItsCommits(t *testing.T) {
	fx, created := busyFixture(t, "feature/stopped-rebase")
	commitIn(t, created.Path, "one.txt")
	commitIn(t, created.Path, "two.txt")
	wtWrite(t, filepath.Join(created.Path, "README.md"), "demo\nthe person's edit\n")
	// The first commit is reworded before the stop, so the rebase's commit is on
	// no branch. git runs the editor through its own shell.
	editor := filepath.ToSlash(filepath.Join(fx.Base, "editor.sh"))
	wtWrite(t, editor, `{ sed -n 1p "$1"; printf 'exec git commit -q --amend -m reworded\nbreak\n'; sed -n '2,$p' "$1"; } > "$1.new"
cat "$1.new" > "$1"
rm "$1.new"
`)
	rebase := exec.Command("git", "rebase", "-i", "--autostash", "HEAD~2")
	rebase.Dir = created.Path
	rebase.Env = append(os.Environ(), `GIT_SEQUENCE_EDITOR=sh "`+editor+`"`)
	if out, err := rebase.CombinedOutput(); err != nil {
		t.Logf("git rebase: %v\n%s", err, out)
	}
	rebased := wtMustGit(t, created.Path, "rev-parse", "HEAD")
	if got := wtMustGit(t, created.Path, "log", "-1", "--format=%s"); got != "reworded" {
		t.Fatalf("fixture: HEAD is %q, want the reworded commit", got)
	}

	report := reviewOf(t, fx, fx.wtPath("demo"))
	if report.OperationMarker != "rebase-merge" || !report.Autostash || *report.DirtyCount != 0 ||
		report.KeptReason != keptReasonUncommittedWork || report.KeptCode != keptCodeOperationInProgress {
		t.Fatalf("report = %+v, want a stopped rebase with an autostash", report)
	}
	res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), report))
	assertDiscarded(t, fx, res, created.Path, checkUncommittedDiscarded)
	if got := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/"+res.RescueBranch); got != rebased || !strings.HasPrefix(res.RescueBranch, "aix/rescue/") {
		t.Fatalf("%s is at %s, want %s", res.RescueBranch, got, rebased)
	}
	// The commits it began with stay on their own branch.
	if got := rescueBranchesOf(t, fx); len(got) != 1 {
		t.Fatalf("rescue branches = %v, want one", got)
	}
}

// stoppedDetached is a worktree on no branch with two commits of its own, changing
// one.txt and then two.txt, while the default branch got a commit that changes the
// file theirs. git args then stops part-way, with HEAD away from those two commits.
// began is the newer of them, and head where HEAD is now.
func stoppedDetached(t *testing.T, branch, theirs string, args ...string) (fx wtFixture, path, began, head string) {
	t.Helper()
	fx, path = snapshotFixture(t, branch, map[string]string{"one.txt": "one\n", "two.txt": "two\n"}, nil)
	commit := func(file, body string) {
		wtWrite(t, filepath.Join(path, file), body)
		wtMustGit(t, path, "commit", "-q", "-am", body+file)
	}
	wtMustGit(t, path, "checkout", "-q", "--detach", "origin/main")
	commit(theirs, "theirs\n")
	merged := wtMustGit(t, path, "rev-parse", "HEAD")
	wtMustGit(t, path, "checkout", "-q", "--detach", "origin/main")
	commit("one.txt", "mine\n")
	commit("two.txt", "mine\n")
	began = wtMustGit(t, path, "rev-parse", "HEAD")
	wtMustGit(t, path, "update-ref", "refs/remotes/origin/main", merged)
	_, _ = wtGit(context.Background(), path, args...)
	head = wtMustGit(t, path, "rev-parse", "HEAD")
	if marker, _, err := wtOperationMarker(context.Background(), path); err != nil || marker == "" || head == began {
		t.Fatalf("fixture: marker %q (%v), HEAD %s, want a stopped operation away from %s", marker, err, head, began)
	}
	return fx, path, began, head
}

// In a worktree on no branch nothing but its own git directory names the commits
// that a stopped rebase or bisect moved HEAD away from.
func TestRemovalSavesWhereADetachedOperationBegan(t *testing.T) {
	discard := func(t *testing.T, fx wtFixture, _ string) worktreeRemoveRequest {
		return fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo")))
	}
	rebase, bisect := []string{"rebase", "origin/main"}, []string{"bisect", "start", "HEAD", "HEAD~2"}
	cases := map[string]struct {
		theirs string
		args   []string
		remove func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest
	}{
		"a rebase at its first commit":  {"one.txt", rebase, discard},
		"a rebase at its second commit": {"two.txt", rebase, discard},
		"a rebase that applies patches": {"two.txt", []string{"rebase", "--apply", "origin/main"}, discard},
		"a bisect":                      {"one.txt", bisect, discard},
		"a rebase in a folder git does not know": {"two.txt", rebase, func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest {
			mustDo(t, os.Remove(filepath.Join(path, ".git")))
			return fx.deleteFolderReq(fx.wtPath("demo"))
		}},
		"a bisect in a folder that is gone": {"one.txt", bisect, func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest {
			_, err := linkSafeRemoveAll(path)
			mustDo(t, err)
			return fx.removeReq(fx.wtPath("demo"))
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fx, path, began, head := stoppedDetached(t, "feature/began", tc.theirs, tc.args...)
			req := tc.remove(t, fx, path)
			res := mustRemove(t, req)
			if !res.Removed || res.RescueOutcome != rescueOutcomeBranchCreated || slices.Contains(res.ChecksPassed, "nothing_unpushed") {
				t.Fatalf("res = %+v, want removed with %s", res, rescueOutcomeBranchCreated)
			}
			if got := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/"+res.RescueBranch); got != began {
				t.Fatalf("%s is at %s, want %s, where the operation began", res.RescueBranch, got, began)
			}
			if held := wtMustGit(t, fx.MainRepo, "for-each-ref", "--contains", head); held == "" {
				t.Fatalf("no ref holds %s, where HEAD was", head)
			}
			if req.DiscardUncommitted && res.RescueCommits != 2 {
				t.Fatalf("rescueCommits = %d, want both commits on %s", res.RescueCommits, res.RescueBranch)
			}
		})
	}
}

// inRefTables makes the main repository of fx, which has no worktree yet, keep its
// refs in reftable.
func inRefTables(t *testing.T, fx wtFixture) {
	t.Helper()
	if _, err := wtGit(context.Background(), fx.MainRepo, "refs", "migrate", "--ref-format=reftable"); err != nil {
		t.Skipf("this git cannot move a repository's refs to reftable (%v)", err)
	}
}

// leftBehind is a worktree on its branch again after two commits on no branch,
// which now only HEAD's log names. They and the branch's own commit all change the
// same file. before is done to the main repository before the worktree is made.
func leftBehind(t *testing.T, branch string, before ...func(*testing.T, wtFixture)) (fx wtFixture, path, first, last string) {
	t.Helper()
	fx = newWorktreeFixture(t)
	for _, prepare := range before {
		prepare(t, fx)
	}
	created, err := ensureWorktree(context.Background(), fx.ensureReq(branch))
	mustDo(t, err)
	path = created.Path
	commit := func(body string) string {
		wtWrite(t, filepath.Join(path, "README.md"), body)
		wtMustGit(t, path, "commit", "-q", "-am", body)
		return wtMustGit(t, path, "rev-parse", "HEAD")
	}
	wtMustGit(t, path, "checkout", "-q", "--detach")
	first, last = commit("first\n"), commit("last\n")
	wtMustGit(t, path, "switch", "-q", branch)
	commit("the branch's\n")
	return fx, path, first, last
}

// What git leaves behind when it stops, and a ref of the worktree's own.
func TestSetAsideNamesTheCommitsOfAStoppedOperation(t *testing.T) {
	t.Run("refs in files", func(t *testing.T) { setAsideOfEachOperation(t) })
	t.Run("refs in reftable", func(t *testing.T) { setAsideOfEachOperation(t, inRefTables) })
}

func setAsideOfEachOperation(t *testing.T, before ...func(*testing.T, wtFixture)) {
	fx, path, first, last := leftBehind(t, "feature/set-aside-commits", before...)
	adminDir := adminDirOf(t, fx, path)
	cases := map[string]struct{ stop, undo []string }{
		"merge":                     {[]string{"merge", last}, []string{"merge", "--abort"}},
		"cherry-pick":               {[]string{"cherry-pick", last}, []string{"cherry-pick", "--abort"}},
		"the rest of a cherry-pick": {[]string{"cherry-pick", first, last}, []string{"cherry-pick", "--abort"}},
		"revert":                    {[]string{"revert", "--no-edit", last}, []string{"revert", "--abort"}},
		"rebase":                    {[]string{"rebase", "--exec", "exit 1", "HEAD~1"}, []string{"rebase", "--abort"}},
		"bisect":                    {[]string{"bisect", "start", last, "origin/main"}, []string{"bisect", "reset"}},
		"a ref of its own":          {[]string{"update-ref", "refs/worktree/kept", last}, []string{"update-ref", "-d", "refs/worktree/kept"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, _ = wtGit(context.Background(), path, tc.stop...)
			if name == "rebase" {
				// A step the person added: `git rebase --edit-todo`.
				wtWrite(t, filepath.Join(adminDir, "rebase-merge", "git-rebase-todo"), "exec true\nfixup -C "+last+" # last\n")
			}
			aside, err := wtSetAside(context.Background(), path)
			if err != nil || !slices.ContainsFunc(aside.commits, func(c string) bool { return strings.HasPrefix(last, c) }) {
				t.Fatalf("set aside %+v (%v), want %s in it", aside, err, last)
			}
			if marker, _, err := wtOperationMarker(context.Background(), path); err != nil || (marker == "") != (name == "a ref of its own") {
				t.Fatalf("marker %q (%v), want one for a stopped operation only", marker, err)
			}
			wtMustGit(t, path, tc.undo...)
			if aside, err = wtSetAside(context.Background(), path); err != nil || len(aside.commits)+len(aside.edits) != 0 {
				t.Fatalf("set aside %+v (%v) afterwards, want nothing", aside, err)
			}
		})
	}
	t.Run("a merge over an edit", func(t *testing.T) {
		wtWrite(t, filepath.Join(path, "README.md"), "an edit\n")
		_, _ = wtGit(context.Background(), path, "merge", "--autostash", last)
		aside, err := wtSetAside(context.Background(), path)
		if err != nil || len(aside.edits) != 1 || !gitShaPattern.MatchString(aside.edits[0]) {
			t.Fatalf("set aside %+v (%v), want the edit in it", aside, err)
		}
	})
}

// In a reftable repository no file names a worktree's own refs, or the commit its
// HEAD is at.
func TestRemovalSavesTheCommitsOnlyReftableNames(t *testing.T) {
	deleteFolder := func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest {
		mustDo(t, os.Remove(filepath.Join(path, ".git")))
		return fx.deleteFolderReq(fx.wtPath("demo"))
	}
	for name, remove := range map[string]func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest{
		"a worktree": func(t *testing.T, fx wtFixture, _ string) worktreeRemoveRequest {
			return fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo")))
		},
		"a folder git does not know": deleteFolder,
		"a folder that is gone": func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest {
			_, err := linkSafeRemoveAll(path)
			mustDo(t, err)
			return fx.removeReq(fx.wtPath("demo"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx, path, _, last := leftBehind(t, "feature/in-tables", inRefTables)
			wtMustGit(t, path, "update-ref", "refs/worktree/kept", last)
			wtMustGit(t, path, "checkout", "-q", "--detach")
			head := commitIn(t, path, "detached.txt")
			wtWrite(t, filepath.Join(path, "README.md"), "an edit\n")
			res := mustRemove(t, remove(t, fx, path))
			if !res.Removed || res.RescueOutcome != rescueOutcomeBranchCreated {
				t.Fatalf("res = %+v, want removed with %s", res, rescueOutcomeBranchCreated)
			}
			for what, commit := range map[string]string{"its own ref": last, "its HEAD": head} {
				if held := wtMustGit(t, fx.MainRepo, "for-each-ref", "--contains", commit, "refs/heads"); held == "" {
					t.Errorf("no branch holds %s, where %s was", commit, what)
				}
			}
		})
	}
	t.Run("git can read nothing from it", func(t *testing.T) {
		fx, path, _, _ := leftBehind(t, "feature/damaged-tables", inRefTables)
		wtWrite(t, filepath.Join(adminDirOf(t, fx, path), "reftable", "tables.list"), "")
		res := mustRemove(t, deleteFolder(t, fx, path))
		assertKept(t, res, keptReasonRescueFailed, "", path)
	})
}

func TestRemovalSavesTheCommitsOnlyTheGitDirectoryNames(t *testing.T) {
	discard := func(t *testing.T, fx wtFixture, _ string) worktreeRemoveRequest {
		return fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo")))
	}
	cases := map[string]struct {
		stop     string // git's arguments, FIRST and LAST for the commits
		before   string // the same, before it
		remove   func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest
		branches int // rescue branches made, the named one among them
	}{
		"a merge":                   {"merge LAST", "", discard, 1},
		"the rest of a cherry-pick": {"cherry-pick FIRST LAST", "", discard, 1},
		// HEAD is at the first then, which gets a branch of its own.
		"a bisect of them":                {"bisect start LAST origin/main", "", discard, 2},
		"a merge of a branch":             {"merge LAST", "branch the-persons LAST", discard, 0},
		"a revert of a commit below HEAD": {"revert --no-edit FIRST", "checkout -q --detach LAST", discard, 1},
		"a merge in a folder that is gone, with a record git cannot read": {"merge LAST", "", func(t *testing.T, fx wtFixture, path string) worktreeRemoveRequest {
			wtWrite(t, filepath.Join(adminDirOf(t, fx, path), "HEAD"), "")
			_, err := linkSafeRemoveAll(path)
			mustDo(t, err)
			return fx.removeReq(fx.wtPath("demo"))
		}, 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fx, path, first, last := leftBehind(t, "feature/left-behind")
			args := func(line string) []string {
				return strings.Fields(strings.NewReplacer("FIRST", first, "LAST", last).Replace(line))
			}
			if tc.before != "" {
				wtMustGit(t, path, args(tc.before)...)
			}
			_, _ = wtGit(context.Background(), path, args(tc.stop)...)
			if marker, _, err := wtOperationMarker(context.Background(), path); err != nil || marker == "" {
				t.Fatalf("fixture: marker %q (%v), want a stopped operation", marker, err)
			}
			req := tc.remove(t, fx, path)
			res := mustRemove(t, req)
			if got := rescueBranchesOf(t, fx); !res.Removed || len(got) != tc.branches {
				t.Fatalf("rescue branches = %v, want %d; res = %+v", got, tc.branches, res)
			}
			if tc.branches == 0 {
				if res.RescueOutcome != rescueOutcomeBranchRetained {
					t.Fatalf("res = %+v, want only the worktree's own branch named", res)
				}
				return
			}
			if got := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/"+res.RescueBranch); got != last || res.RescueOutcome != rescueOutcomeBranchCreated {
				t.Fatalf("its branch is at %s, want %s; res = %+v", got, last, res)
			}
			if req.DiscardUncommitted && res.RescueCommits != 2 {
				t.Fatalf("rescueCommits = %d, want both commits on %s", res.RescueCommits, res.RescueBranch)
			}
		})
	}
}

// One commit does not lead to the other, so each needs a branch.
func TestDiscardUncommittedSavesEveryCommitAMergeBringsIn(t *testing.T) {
	fx, path, _, _ := leftBehind(t, "feature/two-at-once")
	wtMustGit(t, path, "checkout", "-q", "--detach")
	one := commitIn(t, path, "one.txt")
	wtMustGit(t, path, "checkout", "-q", "--detach", "HEAD~1")
	two := commitIn(t, path, "two.txt")
	wtMustGit(t, path, "switch", "-q", "feature/two-at-once")
	wtMustGit(t, path, "merge", "--no-commit", one, two)
	res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo"))))
	assertDiscarded(t, fx, res, path, checkUncommittedDiscarded)
	if got := rescueBranchesOf(t, fx); len(got) != 2 || !slices.Contains(got, res.RescueBranch) || res.RescueCommits != 1 {
		t.Fatalf("res = %+v, rescue branches = %v, want one for each commit", res, got)
	}
	for _, commit := range []string{one, two} {
		if held := wtMustGit(t, fx.MainRepo, "for-each-ref", "--points-at", commit, "refs/heads/aix/rescue/"); held == "" {
			t.Fatalf("no rescue branch is at %s", commit)
		}
	}
}

func rescueBranchesOf(t *testing.T, fx wtFixture) []string {
	t.Helper()
	return nonEmptyLines(wtMustGit(t, fx.MainRepo, "for-each-ref", "--format=%(refname:short)", "refs/heads/aix/rescue/"))
}

func TestDiscardUncommittedAnswersTheSameRescueBranchAgain(t *testing.T) {
	fx, _, began, _ := stoppedDetached(t, "feature/twice", "one.txt", "rebase", "origin/main")
	req := fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo")))
	ctx, cancel := context.WithCancel(context.Background())
	onRemoveCheck(t, "folder_not_in_use_before_delete", cancel)
	res, err := removeWorktree(ctx, req)
	mustDo(t, err)
	if !res.Busy {
		t.Fatalf("res = %+v, want busy", res)
	}
	res = mustRemove(t, req)
	if !res.Removed || res.RescueOutcome != rescueOutcomeBranchCreated || !slices.Equal(rescueBranchesOf(t, fx), []string{res.RescueBranch}) {
		t.Fatalf("res = %+v, rescue branches = %v, want the one of the first attempt", res, rescueBranchesOf(t, fx))
	}
	if got := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/"+res.RescueBranch); got != began {
		t.Fatalf("%s is at %s, want %s", res.RescueBranch, got, began)
	}
}

func TestDiscardUncommittedKeepsAFolderWhoseSetAsideCommitsCannotBeRead(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, adminDir string){
		"where it began": func(t *testing.T, adminDir string) {
			wtWrite(t, filepath.Join(adminDir, "rebase-merge", "orig-head"), "")
		},
		"its steps": func(t *testing.T, adminDir string) {
			mustDo(t, os.MkdirAll(filepath.Join(adminDir, "sequencer", "todo"), 0o755))
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx, path, _, _ := stoppedDetached(t, "feature/unreadable", "one.txt", "rebase", "origin/main")
			damage(t, adminDirOf(t, fx, path))
			res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo"))))
			assertKept(t, res, keptReasonRescueFailed, "", path)
			assertStillRegistered(t, fx, path)
		})
	}
}

// What works in a worktree writes in its record too. What is no plain file of the record
// itself reads as a commit without a name, which keeps the folder, and never as a name
// from somewhere else, or as none.
func TestSetAsideIsReadFromTheRecordOnly(t *testing.T) {
	elsewhere, commit := tempRootDir(t), strings.Repeat("1", 40)
	for _, name := range []string{"orig-head", "autostash", "git-rebase-todo", "side"} {
		wtWrite(t, filepath.Join(elsewhere, name), commit+"\n")
	}
	link := func(at string) func(t *testing.T, record string) {
		return func(t *testing.T, record string) {
			mustDo(t, os.MkdirAll(filepath.Dir(filepath.Join(record, at)), 0o755))
			makeAbsDirLink(t, filepath.Join(record, at), elsewhere)
		}
	}
	for name, plant := range map[string]func(t *testing.T, record string){
		"a linked folder of a rebase": link("rebase-merge"),
		"a linked folder of steps":    link("sequencer"),
		"linked refs":                 link("refs"),
		"a linked folder of refs":     link("refs/worktree/linked"),
		"a link for a commit":         link("MERGE_HEAD"),
		"more than any commit": func(t *testing.T, record string) {
			wtWrite(t, filepath.Join(record, "MERGE_HEAD"), commit)
			mustDo(t, os.Truncate(filepath.Join(record, "MERGE_HEAD"), setAsideLimit+1))
		},
		"refs without an end": func(t *testing.T, record string) {
			mustDo(t, os.MkdirAll(filepath.Join(record, "refs"+strings.Repeat("/d", maxLookDepth)), 0o755))
		},
	} {
		t.Run(name, func(t *testing.T) {
			record := filepath.Join(tempRootDir(t), "worktrees", "demo")
			mustDo(t, os.MkdirAll(record, 0o755))
			plant(t, record)
			aside, err := readSetAside(context.Background(), record)
			if err != nil || slices.Contains(append(aside.commits, aside.edits...), commit) || !slices.Contains(aside.commits, unreadableCommit) {
				t.Errorf("read %+v, %v; want a commit without a name, and not %s", aside, err, commit)
			}
		})
	}
	t.Run("a linked record", func(t *testing.T) {
		worktrees := filepath.Join(tempRootDir(t), "worktrees")
		mustDo(t, os.MkdirAll(worktrees, 0o755))
		makeAbsDirLink(t, filepath.Join(worktrees, "demo"), elsewhere)
		aside, err := readSetAside(context.Background(), filepath.Join(worktrees, "demo"))
		if err != nil || !slices.Equal(aside.commits, []string{unreadableCommit}) {
			t.Errorf("read %+v, %v; want only a commit without a name", aside, err)
		}
	})
}

// A listed file is marked by what is in it, and only when it is a file of the worktree
// itself.
func TestTheMarkOfAFileIsReadThroughNoLink(t *testing.T) {
	root, elsewhere := tempRootDir(t), tempRootDir(t)
	wtWrite(t, filepath.Join(root, "sub", "mine.txt"), "mine\n")
	wtWrite(t, filepath.Join(elsewhere, "mine.txt"), "mine\n")
	makeAbsDirLink(t, filepath.Join(root, "linked"), elsewhere)
	// Windows lets not everybody make one. Then the name is free, and reads as "" too.
	_ = os.Symlink(filepath.Join(elsewhere, "mine.txt"), filepath.Join(root, "sub", "link.txt"))
	contents := &contentReader{root: root}
	defer contents.close()
	for _, tc := range []struct{ rel, want string }{
		{"sub/mine.txt", digestOf("mine\n")},
		{"linked/mine.txt", ""},
		{"sub/link.txt", ""},
		{"sub/mine.txt", digestOf("mine\n")},
		{"sub", ""},
		{"gone/mine.txt", ""},
	} {
		if got := contents.sum(filepath.FromSlash(tc.rel)); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.rel, got, tc.want)
		}
	}
}

// stoppedMergeWithAutostash is a worktree whose merge stopped in a conflict with
// the person's edit of other.txt set aside.
func stoppedMergeWithAutostash(t *testing.T, branch string) (wtFixture, string) {
	t.Helper()
	fx, path := snapshotFixture(t, branch, map[string]string{"other.txt": "one\n"}, nil)
	wtMustGit(t, path, "switch", "-q", "-c", "side")
	wtWrite(t, filepath.Join(path, "README.md"), "demo\nside\n")
	wtMustGit(t, path, "commit", "-q", "-am", "side")
	wtMustGit(t, path, "switch", "-q", branch)
	wtWrite(t, filepath.Join(path, "README.md"), "demo\nmine\n")
	wtMustGit(t, path, "commit", "-q", "-am", "mine")
	wtWrite(t, filepath.Join(path, "other.txt"), "the person's edit\n")
	if _, err := wtGit(context.Background(), path, "merge", "--autostash", "side"); err == nil {
		t.Fatal("fixture: the merge should stop in a conflict")
	}
	return fx, path
}

func TestReportOnlyNamesTheEditsAStoppedMergeSetAside(t *testing.T) {
	fx, _ := stoppedMergeWithAutostash(t, "feature/stopped-merge")
	if report := reviewOf(t, fx, fx.wtPath("demo")); report.OperationMarker != "MERGE_HEAD" || !report.Autostash {
		t.Fatalf("report = %+v, want a stopped merge with an autostash", report)
	}
}

func TestDiscardUncommittedOfAConflictedStashPop(t *testing.T) {
	fx := newWorktreeFixture(t)
	path := conflictedStashPop(t, fx, "feature/discard-conflict")
	report := reviewOf(t, fx, fx.wtPath("demo"))
	if report.KeptCode != keptCodeOperationInProgress || report.OperationMarker != "" || report.DirtySample[0] != "UU README.md" {
		t.Fatalf("report = %+v, want the unmerged file", report)
	}
	assertDiscarded(t, fx, mustRemove(t, fx.discardReq(fx.wtPath("demo"), report)), path, checkUncommittedDiscarded)
}

// A branch reset the app was killed in leaves git's index lock, files of both
// commits and HEAD at the old tip (worktree_branch_reset.go). It is a dirty
// folder like any other, and its old tip is never lost with it.
func TestDiscardUncommittedOfAHalfDoneBranchReset(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, oldTip, target := fx.regenerated(t)
	wtMustGit(t, path, "fetch", "-q", "origin")
	wtMustGit(t, path, "restore", "--source="+target, "--worktree", ".")
	wtWrite(t, filepath.Join(adminDirOf(t, fx, path), "index.lock"), "")

	plain := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
	assertKept(t, plain, keptReasonUncommittedWork, "", path)
	report := reviewOf(t, fx, fx.wtPath("demo"))
	if *report.Head != oldTip || *report.DirtyCount == 0 {
		t.Fatalf("report = %+v, want HEAD %s and changes", report, oldTip)
	}
	assertDiscarded(t, fx, mustRemove(t, fx.discardReq(fx.wtPath("demo"), report)), path, checkUncommittedDiscarded)
	if got := localBranchSha(t, fx, resetTestBranch); got != oldTip {
		t.Fatalf("the branch is at %s, want the old tip %s", got, oldTip)
	}
}

// ─── after the folder moved ─────────────────────────────────────────────────

// What is done is answered as done: a command error would make the server ask
// again about a folder that is gone.
func TestDiscardUncommittedAnswersRemovedWhenOnlyItsTailFails(t *testing.T) {
	setup := func(t *testing.T) (wtFixture, string, worktreeRemoveRequest) {
		isolateTrashRecords(t)
		fx, created := busyFixture(t, "feature/tail")
		wtWrite(t, filepath.Join(created.Path, "mine.txt"), "mine\n")
		return fx, created.Path, fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo")))
	}
	t.Run("the pointer", func(t *testing.T) {
		fx, path, req := setup(t)
		restore := failTrashPointerUnlink(t)
		res := mustRemove(t, req)
		assertRemoved(t, res, path)
		if !res.TrashPointerLeft || !res.ChangesDiscarded || lastCheck(res) != checkUncommittedDiscarded {
			t.Fatalf("res = %+v", res)
		}
		restore()
		reapWorktreeTrash(fx.Root)
		reapWorktreeTrash(fx.Root)
		if names := trashEntryNames(t, fx.Root); len(names) != 0 {
			t.Fatalf("the reaper left %v: a discard needs no second check", names)
		}
	})
	t.Run("the record", func(t *testing.T) {
		fx, path, req := setup(t)
		prev := worktreeRemoveBeforeRecordRemoval
		blocked := ""
		worktreeRemoveBeforeRecordRemoval = func(adminDir string) {
			blocked = filepath.Join(adminDir, "0")
			mustDo(t, os.MkdirAll(blocked+strings.Repeat(string(filepath.Separator)+"d", linkSafeDeleteMaxDepth), 0o755))
		}
		t.Cleanup(func() { worktreeRemoveBeforeRecordRemoval = prev })
		res := mustRemove(t, req)
		assertRemoved(t, res, path)
		if !res.ChangesDiscarded || lastCheck(res) != checkUncommittedDiscarded || res.AdminDirRemoved {
			t.Fatalf("res = %+v", res)
		}
		mustDo(t, os.RemoveAll(blocked))
		if stats := reapWorktreeTrash(fx.Root); stats.RecordsRemoved != 1 {
			t.Fatalf("reap = %+v, want the record removed", stats)
		}
	})
}

// A request to save is a request to save, whatever stands beside it.
func TestSnapshotUncommittedWinsOverADiscard(t *testing.T) {
	fx, created := busyFixture(t, "feature/save-wins")
	wtWrite(t, filepath.Join(created.Path, "mine.txt"), "mine\n")
	req := fx.snapshotReq()
	req.DiscardUncommitted, req.DiscardUnregistered, req.DiscardChanges = true, true, true
	res := mustRemove(t, req)
	assertSnapshotted(t, fx, res, created.Path)
	if res.ChangesDiscarded {
		t.Fatalf("res = %+v, nothing was discarded", res)
	}
}

// ─── vocabulary ─────────────────────────────────────────────────────────────

// Contract pin: the codes, fields and rules terminal-service reads
// (shared-constants WORKTREE_KEPT_CODES, worktreeOwnerActions.service.js). The
// literals ARE the assertion.
func TestDiscardVocabularyIsTheServers(t *testing.T) {
	codes := []string{keptCodeNoGitPointer, keptCodeGitIsDirectory, keptCodePointerOutsideMainRepository,
		keptCodeOtherRepository, keptCodeBackPointerMismatch, keptCodeNotListed, keptCodeChangedSinceReview, keptCodeWorktreeLocked}
	want := []string{"no_git_pointer", "git_is_directory", "pointer_outside_main_repository",
		"other_repository", "back_pointer_mismatch", "not_listed", "changed_since_review", "worktree_locked"}
	if !slices.Equal(codes, want) {
		t.Fatalf("codes = %v, want %v", codes, want)
	}
	for _, code := range append(want, "", "something_new") {
		allowed := code == "no_git_pointer" || code == "back_pointer_mismatch" || code == "not_listed"
		if registrationCodeDiscardable(code) != allowed {
			t.Errorf("registrationCodeDiscardable(%q) = %v", code, !allowed)
		}
	}
	if ruleDiscardReviewMissing != "discard_review_missing" || ruleDiscardReviewStale != "discard_review_stale" {
		t.Errorf("rules = %s, %s", ruleDiscardReviewMissing, ruleDiscardReviewStale)
	}
	if checkUncommittedDiscarded != "uncommitted_discarded_on_request" || checkUnregisteredDiscarded != "unregistered_discarded_on_request" {
		t.Errorf("checks = %s, %s", checkUncommittedDiscarded, checkUnregisteredDiscarded)
	}
	head, n := strings.Repeat("a", 40), 1
	raw, err := json.Marshal(worktreeRemoveReport{Head: &head, DirtyCount: &n, DirtySample: []string{"x"}, UnpushedCount: &n,
		Digest: "d", StatusError: "e", OperationMarker: "m", Autostash: true, KeptReason: "r", KeptCode: "c"})
	mustDo(t, err)
	if want := `{"head":"` + head + `","dirtyCount":1,"dirtySample":["x"],"unpushedCount":1,"digest":"d","statusError":"e",` +
		`"operationMarker":"m","autostash":true,"keptReason":"r","keptCode":"c"}`; string(raw) != want {
		t.Errorf("report = %s, want %s", raw, want)
	}
	raw, err = json.Marshal(worktreeRemoveRequest{DiscardUncommitted: true})
	mustDo(t, err)
	if strings.Contains(string(raw), "expectHead") {
		t.Errorf("request = %s, an unset expectHead is absent", raw)
	}
}

// Ids pass the command's redaction, or no confirm could ever match.
func TestReviewIdsAreNotRedacted(t *testing.T) {
	for i := range 2000 {
		id := digestOf(fmt.Sprint(i))
		if got := redactSensitiveData(id); got != id {
			t.Fatalf("redactSensitiveData(%s) = %s", id, got)
		}
		if got := redactSensitiveData(id[:40]); got != id[:40] {
			t.Fatalf("redactSensitiveData(%s) = %s", id[:40], got)
		}
	}
}

// ─── changes the digest and the proofs do not tell ──────────────────────────

// A repository of its own that the worktree's index records, with no submodule
// behind it: git's status names it without a slash, and the submodule proofs
// look only at repositories kept in the worktree's admin record.
func TestDiscardUncommittedSeesASecondEditInARecordedRepository(t *testing.T) {
	fx, created := busyFixture(t, "feature/recorded-repository")
	nested := filepath.Join(created.Path, "nested")
	mine := filepath.Join(nested, "mine.txt")
	wtWrite(t, mine, "mine\n")
	ownRepository(t, nested, true)
	wtMustGit(t, created.Path, "add", "nested")
	wtMustGit(t, created.Path, "commit", "-q", "-m", "record nested")
	wtMustGit(t, created.Path, "push", "-q", "origin", "HEAD")
	wtWrite(t, mine, "an edit\n")
	report := reviewOf(t, fx, fx.wtPath("demo"))
	if !slices.Equal(report.DirtySample, []string{" M nested"}) {
		t.Fatalf("fixture: the review lists %q, want the repository without a slash", report.DirtySample)
	}
	wtWrite(t, mine, "an edit, and another\n")
	res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), report))
	assertChangedSinceReview(t, fx, res, created.Path, keptReasonUncommittedWork)
	assertDiscarded(t, fx, mustRemove(t, fx.discardReq(fx.wtPath("demo"), res.Report)), created.Path, checkUncommittedDiscarded)
}

// A submodule at another pushed commit is listed by the review, so a commit made
// in it after the submodule proof changes no status line and no digest.
func TestDiscardUncommittedSeesACommitInAListedSubmodule(t *testing.T) {
	for _, when := range []string{"before the rename", "after the rename"} {
		t.Run(when, func(t *testing.T) {
			sw := newSubmoduleWorktree(t, "feature/listed-submodule")
			wtMustGit(t, sw.sub, "checkout", "-q", "--detach", sw.pushSubmoduleCommit(t, "moved.txt"))
			adminDir := adminDirOf(t, sw.fx, sw.path)
			report := reviewOf(t, sw.fx, sw.fx.wtPath("demo"))
			if !slices.Equal(report.DirtySample, []string{" M sub"}) || report.KeptCode == keptCodeSubmoduleWork {
				t.Fatalf("fixture: report = %+v, want the submodule listed and its commits pushed", report)
			}
			if when == "before the rename" {
				onRemoveCheck(t, "folder_not_in_use_before_delete", func() { sw.commitInSubmodule(t, "work.txt") })
			} else {
				onTrashRename(t, func(entry string) {
					gitDir := "--git-dir=" + filepath.Join(adminDir, "modules", "sub")
					tree := "--work-tree=" + filepath.Join(entry, "sub")
					wtMustGit(t, entry, gitDir, tree, "commit", "-q", "--allow-empty", "-m", "work")
				})
			}
			res := mustRemove(t, sw.fx.discardReq(sw.fx.wtPath("demo"), report))
			assertChangedSinceReview(t, sw.fx, res, sw.path, keptReasonUncommittedWork)
			assertStillRegistered(t, sw.fx, sw.path)
			worktreeRemoveAfterTrashRename = func(string) {}
			assertKept(t, mustRemove(t, sw.fx.discardReq(sw.fx.wtPath("demo"), res.Report)), keptReasonUnpushedWork, keptCodeSubmoduleWork, sw.path)
		})
	}
}

// Another window can have asked for the later review, and one command can arrive
// twice.
func TestDiscardUncommittedIsBoundToTheReviewItConfirms(t *testing.T) {
	fx, created := busyFixture(t, "feature/two-reviews")
	mine := filepath.Join(created.Path, "mine.txt")
	wtWrite(t, mine, "mine\n")
	first := reviewOf(t, fx, fx.wtPath("demo"))
	wtWrite(t, mine, "mine, and more\n")
	second := reviewOf(t, fx, fx.wtPath("demo"))
	for range 2 {
		assertChangedSinceReview(t, fx, mustRemove(t, fx.discardReq(fx.wtPath("demo"), first)), created.Path, keptReasonUncommittedWork)
	}
	assertDiscarded(t, fx, mustRemove(t, fx.discardReq(fx.wtPath("demo"), second)), created.Path, checkUncommittedDiscarded)
}

// Work that only the admin record holds is in no status and in no file of the
// folder: the edits a stopped operation set aside, and a staged version that the
// file differs from.
func TestDiscardUncommittedSeesWorkOnlyTheAdminRecordHolds(t *testing.T) {
	setups := map[string]func(t *testing.T) (fx wtFixture, path string, change func()){
		"other edits set aside": func(t *testing.T) (wtFixture, string, func()) {
			fx, path := stoppedMergeWithAutostash(t, "feature/set-aside")
			file, other := filepath.Join(adminDirOf(t, fx, path), "MERGE_AUTOSTASH"), wtMustGit(t, path, "rev-parse", "HEAD")
			// What aborting, editing and merging again leaves, as far as a review tells.
			return fx, path, func() { wtWrite(t, file, other+"\n") }
		},
		"another start of the stopped rebase": func(t *testing.T) (wtFixture, string, func()) {
			fx, path, began, _ := stoppedDetached(t, "feature/other-start", "one.txt", "rebase", "origin/main")
			file, other := filepath.Join(adminDirOf(t, fx, path), "rebase-merge", "orig-head"), wtMustGit(t, path, "rev-parse", began+"~1")
			return fx, path, func() { wtWrite(t, file, other+"\n") }
		},
		"another version staged": func(t *testing.T) (wtFixture, string, func()) {
			fx, created := busyFixture(t, "feature/staged-version")
			readme := filepath.Join(created.Path, "README.md")
			wtWrite(t, readme, "demo\nstaged\n")
			wtMustGit(t, created.Path, "add", "README.md")
			wtWrite(t, readme, "demo\nan edit\n")
			other := filepath.Join(fx.Base, "other.txt")
			wtWrite(t, other, "demo\nstaged from a patch\n")
			blob, adminDir := wtMustGit(t, fx.MainRepo, "hash-object", "-w", other), adminDirOf(t, fx, created.Path)
			return fx, created.Path, func() {
				wtMustGit(t, fx.MainRepo, "--git-dir="+adminDir, "update-index", "--cacheinfo", "100644,"+blob+",README.md")
			}
		},
	}
	for name, setup := range setups {
		for _, when := range []string{"after the review", "before the rename", "after the rename"} {
			t.Run(name+" "+when, func(t *testing.T) {
				fx, path, change := setup(t)
				report := reviewOf(t, fx, fx.wtPath("demo"))
				switch when {
				case "after the review":
					change()
				case "before the rename":
					onRemoveCheck(t, checkUncommittedDiscarded, change)
				default:
					onTrashRename(t, func(string) { change() })
				}
				res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), report))
				assertChangedSinceReview(t, fx, res, path, keptReasonUncommittedWork)
				if !slices.Equal(res.Report.DirtySample, report.DirtySample) {
					t.Fatal("premise: git's status shows the change")
				}
				assertStillRegistered(t, fx, path)
				worktreeRemoveAfterTrashRename = func(string) {}
				assertDiscarded(t, fx, mustRemove(t, fx.discardReq(fx.wtPath("demo"), res.Report)), path, checkUncommittedDiscarded)
			})
		}
	}
}

func TestDiscardUncommittedSeesAnEditInInstalledDependencies(t *testing.T) {
	fx, created := busyFixture(t, "feature/dependencies")
	patched := filepath.Join(created.Path, "node_modules", "package", "index.js")
	wtWrite(t, patched, "installed\n")
	corruptIndex(t, created.Path)
	report := reviewOf(t, fx, fx.wtPath("demo"))
	wtWrite(t, patched, "installed, and patched\n")
	assertChangedSinceReview(t, fx, mustRemove(t, fx.discardReq(fx.wtPath("demo"), report)), created.Path, keptReasonStateUnreadable)
}

// A restore or a sync can put other contents in a file and its old modification
// time back. Within a mark's bounds the contents tell, past them when it changed.
func TestDiscardUncommittedSeesAnEditOfTheSameSizeAndTime(t *testing.T) {
	for _, bound := range []int{maxMarkedFiles, 0} {
		for _, when := range []string{"after the review", "before the rename", "after the rename"} {
			t.Run(fmt.Sprintf("%d files read, %s", bound, when), func(t *testing.T) {
				withMarkedFiles(t, bound)
				fx, created := busyFixture(t, "feature/same-size")
				wtWrite(t, filepath.Join(created.Path, "README.md"), "demo\nfirst edit\n")
				report := reviewOf(t, fx, fx.wtPath("demo"))
				edit := func(dir string) {
					file := filepath.Join(dir, "README.md")
					before, err := os.Lstat(file)
					mustDo(t, err)
					wtWrite(t, file, "demo\nother edit\n")
					mustDo(t, os.Chtimes(file, before.ModTime(), before.ModTime()))
					after, err := os.Lstat(file)
					mustDo(t, err)
					if after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
						t.Fatalf("premise: the size or the time changed, %v to %v", before, after)
					}
				}
				switch when {
				case "after the review":
					edit(created.Path)
				case "before the rename":
					onRemoveCheck(t, checkUncommittedDiscarded, func() { edit(created.Path) })
				default:
					onTrashRename(t, edit)
				}
				res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), report))
				assertChangedSinceReview(t, fx, res, created.Path, keptReasonUncommittedWork)
				if raw, err := os.ReadFile(filepath.Join(created.Path, "README.md")); err != nil || string(raw) != "demo\nother edit\n" {
					t.Fatalf("the edit is gone: %q, %v", raw, err)
				}
				worktreeRemoveAfterTrashRename = func(string) {}
				assertDiscarded(t, fx, mustRemove(t, fx.discardReq(fx.wtPath("demo"), res.Report)), created.Path, checkUncommittedDiscarded)
			})
		}
	}
}

// A file whose time alone changed is the one the person saw.
func TestDiscardUncommittedHoldsForATouchedFile(t *testing.T) {
	fx, created := busyFixture(t, "feature/touched")
	file := filepath.Join(created.Path, "README.md")
	wtWrite(t, file, "demo\nan edit\n")
	report := reviewOf(t, fx, fx.wtPath("demo"))
	later := time.Now().Add(time.Hour)
	mustDo(t, os.Chtimes(file, later, later))
	assertDiscarded(t, fx, mustRemove(t, fx.discardReq(fx.wtPath("demo"), report)), created.Path, checkUncommittedDiscarded)
}

func withMarkedFiles(t *testing.T, n int) {
	t.Helper()
	prev := maxMarkedFiles
	maxMarkedFiles = n
	t.Cleanup(func() { maxMarkedFiles = prev })
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A review of only some of the files would be confirmed for all of them.
func TestReviewThatRunsOutOfTimeIsNoReview(t *testing.T) {
	dir := t.TempDir()
	wtWrite(t, filepath.Join(dir, "nested", "a.txt"), "a\n")
	wtWrite(t, filepath.Join(dir, "nested", "b.txt"), "b\n")
	for name, listed := range map[string][]string{"listed one by one": {"nested/a.txt", "nested/b.txt"}, "listed whole": {"nested/"}} {
		ctx, cancel := context.WithCancel(context.Background())
		files := 0
		err := markFiles(ctx, writerFunc(func(p []byte) (int, error) {
			files++
			cancel()
			return len(p), nil
		}), dir, listed)
		if !wtGitTimedOut(err) || files != 1 {
			t.Errorf("%s: %d files read, err = %v; want it to end as out of time after the first", name, files, err)
		}
	}
}
