package main

import (
	"bytes"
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
	"testing"
	"time"
)

// ─── fixture ────────────────────────────────────────────────────────────────

// snapshotReq asks for a removal that saves uncommitted work, claimed now.
func (fx wtFixture) snapshotReq() worktreeRemoveRequest {
	req := fx.removeReq(fx.wtPath("demo"))
	req.SnapshotUncommitted = true
	req.ClaimedAt = time.Now().UnixMilli()
	return req
}

// snapshotFixture is a worktree on branch whose default branch holds files
// (path to content), every git setting in config set before the checkout.
func snapshotFixture(t *testing.T, branch string, files map[string]string, config map[string]string) (wtFixture, string) {
	t.Helper()
	fx := newWorktreeFixture(t)
	if len(files) > 0 {
		seed := filepath.Join(fx.Base, "seed")
		for name, body := range files {
			wtWrite(t, filepath.Join(seed, filepath.FromSlash(name)), body)
		}
		wtMustGit(t, seed, "add", "-A")
		wtMustGit(t, seed, "commit", "-q", "-m", "files")
		wtMustGit(t, seed, "push", "-q", "origin", "main")
		wtMustGit(t, fx.MainRepo, "fetch", "-q", "origin")
	}
	for key, value := range config {
		wtMustGit(t, fx.MainRepo, "config", key, value)
	}
	created, err := ensureWorktree(context.Background(), fx.ensureReq(branch))
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	return fx, created.Path
}

// snapshotRefsOf lists `<ref> <commit>` for every ref of ours outside
// refs/heads, oldest first.
func snapshotRefsOf(t *testing.T, fx wtFixture) []string {
	t.Helper()
	return nonEmptyLines(wtMustGit(t, fx.MainRepo, "for-each-ref", "--format=%(refname) %(objectname)", "refs/aix/"))
}

func branchesOf(t *testing.T, fx wtFixture) string {
	t.Helper()
	return wtMustGit(t, fx.MainRepo, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/")
}

func mustRemove(t *testing.T, req worktreeRemoveRequest) worktreeRemoveResult {
	t.Helper()
	res, err := removeWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	return res
}

// assertSnapshotted checks an answer that saved work: removed, with a ref of
// the card's shape that resolves to its commit in the main repository.
func assertSnapshotted(t *testing.T, fx wtFixture, res worktreeRemoveResult, path string) {
	t.Helper()
	assertRemoved(t, res, path)
	wantRef := regexp.MustCompile(`^refs/aix/snapshots/` + regexp.QuoteMeta(wtTestFeatureFolder+"/demo"+wtTestRepoDiscriminator) +
		`/[0-9]{8}T[0-9]{6}\.[0-9]{3}Z$`)
	if !wantRef.MatchString(res.SnapshotRef) {
		t.Fatalf("snapshotRef = %q, want %s", res.SnapshotRef, wantRef)
	}
	if got := wtMustGit(t, fx.MainRepo, "rev-parse", "--verify", res.SnapshotRef); got != res.SnapshotCommit {
		t.Fatalf("%s is at %s, the answer said %s", res.SnapshotRef, got, res.SnapshotCommit)
	}
	assertNoSnapshotLeftovers(t)
}

// assertNotSnapshotted checks a removal that saved nothing: the folder and its
// record stand, there is no ref, and the answer claims none.
func assertNotSnapshotted(t *testing.T, fx wtFixture, res worktreeRemoveResult, path string) {
	t.Helper()
	assertStillRegistered(t, fx, path)
	if refs := snapshotRefsOf(t, fx); len(refs) != 0 {
		t.Fatalf("refs = %v, want none", refs)
	}
	if res.SnapshotRef != "" || res.SnapshotCommit != "" || res.Staged || res.Recovered || res.NoSnapshotFound ||
		res.SnapshotPathCount != nil || res.SnapshotBytes != nil || res.IgnoredDropped != nil {
		t.Fatalf("res = %+v, claims a snapshot", res)
	}
	assertNoSnapshotLeftovers(t)
}

func assertSnapshotKept(t *testing.T, fx wtFixture, res worktreeRemoveResult, path, code string) {
	t.Helper()
	if !res.Kept || res.Removed || res.Busy || res.KeptReason != keptReasonUncommittedWork || res.KeptCode != code {
		t.Fatalf("res = %+v, want kept %q with code %q", res, keptReasonUncommittedWork, code)
	}
	if res.Detail == "" {
		t.Fatalf("res = %+v, a kept answer says why", res)
	}
	assertNotSnapshotted(t, fx, res, path)
}

// assertNoSnapshotLeftovers checks that no index copy outlives its removal.
func assertNoSnapshotLeftovers(t *testing.T) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(GetConfigDir(), snapshotTempPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("the removal left its index copies behind: %v", left)
	}
}

func onSnapshotAdd(t *testing.T, fn func(worktree string)) {
	t.Helper()
	prev := worktreeSnapshotAfterAdd
	worktreeSnapshotAfterAdd = fn
	t.Cleanup(func() { worktreeSnapshotAfterAdd = prev })
}

func onSnapshotRef(t *testing.T, fn func(ref string)) {
	t.Helper()
	prev := worktreeSnapshotAfterRef
	worktreeSnapshotAfterRef = fn
	t.Cleanup(func() { worktreeSnapshotAfterRef = prev })
}

// lateMoments are the points at which a test can change a worktree behind the
// back of a removal that is saving it. fn gets the folder at the path it has then.
var lateMoments = []struct {
	name string
	set  func(t *testing.T, worktree string, fn func(worktree string))
}{
	{"after the add", func(t *testing.T, _ string, fn func(string)) { onSnapshotAdd(t, fn) }},
	{"before the rename", func(t *testing.T, worktree string, fn func(string)) {
		onSnapshotRef(t, func(string) { fn(worktree) })
	}},
	{"after the rename", func(t *testing.T, _ string, fn func(string)) { onTrashRename(t, fn) }},
}

// changeLate has change run once, at that moment of the next removal, and fails
// the test when it never ran.
func changeLate(t *testing.T, moment int, worktree string, change func(worktree string)) {
	t.Helper()
	ran := false
	lateMoments[moment].set(t, worktree, func(at string) {
		if !ran {
			ran = true
			change(at)
		}
	})
	t.Cleanup(func() {
		if !ran {
			t.Error("the premise never ran")
		}
	})
}

// stubSnapshotGit answers a snapshot's git calls through fn, which passes one on
// by calling run.
func stubSnapshotGit(t *testing.T, fn func(args []string, run func() (string, string, error)) (string, string, error)) {
	t.Helper()
	prev := snapshotRunGit
	snapshotRunGit = func(ctx context.Context, dir string, timeout time.Duration, env []string, stdin string, args ...string) (string, string, error) {
		return fn(args, func() (string, string, error) { return prev(ctx, dir, timeout, env, stdin, args...) })
	}
	t.Cleanup(func() { snapshotRunGit = prev })
}

// blobOf is the object git would store for the file at rel, clean filters and
// line endings applied.
func blobOf(t *testing.T, worktree, rel string) string {
	t.Helper()
	return wtMustGit(t, worktree, "hash-object", "--", rel)
}

func assertSavedBlob(t *testing.T, fx wtFixture, rev, rel, want string) {
	t.Helper()
	if got := wtMustGit(t, fx.MainRepo, "rev-parse", "--verify", rev+":"+rel); got != want {
		t.Fatalf("%s:%s is %s, want %s", rev, rel, got, want)
	}
}

func assertNotSaved(t *testing.T, fx wtFixture, rev, rel string) {
	t.Helper()
	if _, err := wtGit(context.Background(), fx.MainRepo, "cat-file", "-e", rev+":"+rel); err == nil {
		t.Fatalf("%s holds %s", rev, rel)
	}
}

// ─── what is saved ──────────────────────────────────────────────────────────

// Every shape of uncommitted work is in the snapshot, by blob id, and nothing
// else in the repository moved: no branch, and no hook of the repository ran.
func TestSnapshotSavesEveryShapeOfUncommittedWork(t *testing.T) {
	for _, autocrlf := range []string{"false", "true"} {
		t.Run("core.autocrlf="+autocrlf, func(t *testing.T) {
			fx, path := snapshotFixture(t, "feature/snapshot-all", map[string]string{
				"edited.txt":     "one\ntwo\n",
				"deleted.txt":    "going\n",
				"staged.txt":     "before\n",
				"src/moved.txt":  "a file that only moves\nand keeps its content\n",
				"untouched.conf": "same\n",
			}, map[string]string{"core.autocrlf": autocrlf, "commit.gpgsign": "true", "gpg.program": "no-such-program"})

			wtWrite(t, filepath.Join(path, "edited.txt"), "one\ntwo\nthree\n")
			wtWrite(t, filepath.Join(path, "new folder", "únïcode file.txt"), "untracked\n")
			if err := os.Remove(filepath.Join(path, "deleted.txt")); err != nil {
				t.Fatal(err)
			}
			wtWrite(t, filepath.Join(path, "staged.txt"), "staged version\n")
			stagedBlob := blobOf(t, path, "staged.txt")
			wtMustGit(t, path, "add", "staged.txt")
			wtWrite(t, filepath.Join(path, "staged.txt"), "edited after staging\n")
			if err := os.Rename(filepath.Join(path, "src", "moved.txt"), filepath.Join(path, "src", "elsewhere.txt")); err != nil {
				t.Fatal(err)
			}
			saved := map[string]string{}
			for _, rel := range []string{"edited.txt", "new folder/únïcode file.txt", "staged.txt", "src/elsewhere.txt", "untouched.conf"} {
				saved[rel] = blobOf(t, path, rel)
			}
			head, branches := wtMustGit(t, path, "rev-parse", "HEAD"), branchesOf(t, fx)
			hookRan := installEveryHook(t, fx)

			res := mustRemove(t, fx.snapshotReq())

			assertSnapshotted(t, fx, res, path)
			for rel, blob := range saved {
				assertSavedBlob(t, fx, res.SnapshotRef, rel, blob)
			}
			assertNotSaved(t, fx, res.SnapshotRef, "deleted.txt")
			assertNotSaved(t, fx, res.SnapshotRef, "src/moved.txt")
			if !res.Staged {
				t.Fatalf("res = %+v, want staged", res)
			}
			assertSavedBlob(t, fx, res.SnapshotRef+"^2", "staged.txt", stagedBlob)
			for _, parent := range []string{"^1", "^2^1"} {
				if got := wtMustGit(t, fx.MainRepo, "rev-parse", res.SnapshotRef+parent); got != head {
					t.Fatalf("%s%s is %s, want HEAD %s", res.SnapshotRef, parent, got, head)
				}
			}
			wantPaths := []string{"deleted.txt", "edited.txt", "new folder/únïcode file.txt", "src/elsewhere.txt", "src/moved.txt", "staged.txt"}
			slices.Sort(res.SnapshotPaths)
			if !slices.Equal(res.SnapshotPaths, wantPaths) || res.SnapshotPathCount == nil || *res.SnapshotPathCount != len(wantPaths) {
				t.Fatalf("snapshotPaths = %q (count %v), want %q", res.SnapshotPaths, res.SnapshotPathCount, wantPaths)
			}
			if res.SnapshotBytes == nil || *res.SnapshotBytes == 0 {
				t.Fatalf("snapshotBytes = %v, want the size of the files", res.SnapshotBytes)
			}
			if got := branchesOf(t, fx); got != branches {
				t.Fatalf("refs/heads changed:\n%s\nwant:\n%s", got, branches)
			}
			if ran, err := os.ReadFile(hookRan); err == nil {
				t.Fatalf("the repository's hooks ran: %s", ran)
			}
			who := wtMustGit(t, fx.MainRepo, "show", "-s", "--format=%an <%ae> %cn <%ce> %s", res.SnapshotRef)
			want := "AI Expedite <snapshot@aiexpedite.invalid> AI Expedite <snapshot@aiexpedite.invalid> aix snapshot " +
				wtTestFeatureFolder + "/demo" + wtTestRepoDiscriminator
			if who != want {
				t.Fatalf("the snapshot is %q, want %q", who, want)
			}
		})
	}
}

// installEveryHook points the repository at hooks that record each run, for
// every hook a git command of a snapshot could fire, and returns the record. A
// control without our suppression proves they do run.
func installEveryHook(t *testing.T, fx wtFixture) string {
	t.Helper()
	hooks, ran := filepath.Join(fx.Base, "hooks"), filepath.Join(fx.Base, "HOOK_RAN.txt")
	for _, name := range []string{"post-checkout", "pre-commit", "post-commit", "commit-msg", "post-index-change", "reference-transaction"} {
		script := filepath.Join(hooks, name)
		wtWrite(t, script, "#!/bin/sh\necho "+name+" >> "+strconvQuote(filepath.ToSlash(ran))+"\n")
		if err := os.Chmod(script, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	wtMustGit(t, fx.MainRepo, "config", "core.hooksPath", hooks)
	control := exec.Command("git", "-C", fx.MainRepo, "update-ref", "refs/control/one", "HEAD")
	if out, err := control.CombinedOutput(); err != nil {
		t.Fatalf("control update-ref: %v: %s", err, out)
	}
	if err := os.Remove(ran); err != nil {
		t.Logf("this git ran no reference-transaction hook even unsuppressed, so its hooks prove nothing here: %v", err)
	}
	return ran
}

// With nothing staged the snapshot has one parent. The repository also has a
// stash, and a setting that makes status report it.
func TestSnapshotWithNothingStagedHasOneParent(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-unstaged", nil, map[string]string{"status.showStash": "true"})
	wtWrite(t, filepath.Join(fx.MainRepo, "README.md"), "stashed by the owner\n")
	wtMustGit(t, fx.MainRepo, "stash", "push", "-q")
	wtWrite(t, filepath.Join(path, "README.md"), "edited\n")

	res := mustRemove(t, fx.snapshotReq())

	assertSnapshotted(t, fx, res, path)
	if res.Staged {
		t.Fatalf("res = %+v, nothing was staged", res)
	}
	if ids := strings.Fields(wtMustGit(t, fx.MainRepo, "rev-list", "--parents", "-n", "1", res.SnapshotRef)); len(ids) != 2 {
		t.Fatalf("the snapshot and its parents are %v, want one parent", ids)
	}
	if got := wtMustGit(t, fx.MainRepo, "stash", "list"); len(nonEmptyLines(got)) != 1 {
		t.Fatalf("the owner's stash list is %q, want it untouched", got)
	}
}

// Ignored files are left out, and counted: a folder once.
func TestSnapshotLeavesIgnoredFilesOut(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-ignored", nil, nil)
	wtWrite(t, filepath.Join(fx.MainRepo, ".git", "info", "exclude"), ".env.local\n")
	wtWrite(t, filepath.Join(path, ".env.local"), "TOKEN\n")
	wtWrite(t, filepath.Join(path, "node_modules", "a", "index.js"), "a\n")
	wtWrite(t, filepath.Join(path, "node_modules", "b", "index.js"), "b\n")
	wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")

	res := mustRemove(t, fx.snapshotReq())

	assertSnapshotted(t, fx, res, path)
	assertNotSaved(t, fx, res.SnapshotRef, ".env.local")
	assertNotSaved(t, fx, res.SnapshotRef, "node_modules/a/index.js")
	if !slices.Equal(res.SnapshotPaths, []string{"untracked.txt"}) {
		t.Fatalf("snapshotPaths = %q", res.SnapshotPaths)
	}
	if res.IgnoredDropped == nil || *res.IgnoredDropped != 2 {
		t.Fatalf("ignoredDropped = %v, want the file and the folder", res.IgnoredDropped)
	}
}

// An edit of the same size, made in the second the index was written, with the
// file's time as the index recorded it: git finds it only because the file is
// as new as the index. A copy of the index dated now would read the file as
// unchanged, and the folder would go with the edit in no snapshot.
func TestSnapshotSeesAnEditAsNewAsTheIndex(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-racy", map[string]string{"racy.txt": "aaaa\n"},
		map[string]string{"core.trustctime": "false", "core.autocrlf": "false"})
	file, index := filepath.Join(path, "racy.txt"), gitIndexOf(t, path)
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(file, at, at); err != nil {
		t.Fatal(err)
	}
	wtMustGit(t, path, "update-index", "-q", "--refresh")
	if err := os.WriteFile(file, []byte("bbbb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{file, index} {
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	want := blobOf(t, path, "racy.txt")

	res := mustRemove(t, fx.snapshotReq())

	assertSnapshotted(t, fx, res, path)
	assertSavedBlob(t, fx, res.SnapshotRef, "racy.txt", want)
}

// An edit behind assume-unchanged or skip-worktree, which git status does not
// show, is saved too; a file a sparse checkout left out is not read as deleted.
func TestSnapshotSavesEditsTheIndexHides(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-hidden", map[string]string{
		"assumed.txt": "a\n", "skipped.txt": "s\n", "both.txt": "b\n", "left-out.txt": "l\n", "seen.txt": "v\n",
	}, nil)
	wtMustGit(t, path, "update-index", "--assume-unchanged", "assumed.txt", "both.txt")
	wtMustGit(t, path, "update-index", "--skip-worktree", "skipped.txt", "both.txt", "left-out.txt")
	if err := os.Remove(filepath.Join(path, "left-out.txt")); err != nil {
		t.Fatal(err)
	}
	saved := map[string]string{}
	for _, rel := range []string{"assumed.txt", "skipped.txt", "both.txt", "seen.txt"} {
		wtWrite(t, filepath.Join(path, rel), "edited "+rel+"\n")
		saved[rel] = blobOf(t, path, rel)
	}
	if got := wtMustGit(t, path, "status", "--porcelain"); got != "M seen.txt" {
		t.Fatalf("premise: git status shows %q, want only seen.txt", got)
	}

	res := mustRemove(t, fx.snapshotReq())

	assertSnapshotted(t, fx, res, path)
	for rel, blob := range saved {
		assertSavedBlob(t, fx, res.SnapshotRef, rel, blob)
	}
	if *res.SnapshotPathCount != len(saved) {
		t.Fatalf("snapshotPaths = %q, want the four edits and no deletion", res.SnapshotPaths)
	}
}

// A sparse checkout with a file outside its patterns: saved, and the files it
// left out are not read as deleted.
func TestSnapshotSavesAFileOutsideTheSparsePatterns(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-sparse", map[string]string{"in/a.txt": "a\n", "out/b.txt": "b\n", "out/c.txt": "c\n"}, nil)
	wtMustGit(t, path, "sparse-checkout", "set", "in")
	if _, err := os.Stat(filepath.Join(path, "out", "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("premise: the sparse checkout left out/b.txt in place (%v)", err)
	}
	wtWrite(t, filepath.Join(path, "out", "b.txt"), "written outside\n")
	wtWrite(t, filepath.Join(path, "out", "new.txt"), "new outside\n")

	res := mustRemove(t, fx.snapshotReq())

	assertSnapshotted(t, fx, res, path)
	slices.Sort(res.SnapshotPaths)
	if !slices.Equal(res.SnapshotPaths, []string{"out/b.txt", "out/new.txt"}) {
		t.Fatalf("snapshotPaths = %q, want the two files written outside", res.SnapshotPaths)
	}
}

// An untracked file whose path is longer than Windows git reads without
// core.longpaths, where it leaves the folder out with only a warning. Creating a
// worktree sets it on the repository; this owner turned it off since. The
// sandbox's global value goes too: git for Windows lets it win over the
// repository's.
func TestSnapshotSavesAFileOnALongPath(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-long", nil, nil)
	rel := strings.Repeat(strings.Repeat("d", 40)+"/", 7) + "deep.txt"
	wtWrite(t, filepath.Join(path, filepath.FromSlash(rel)), "deep\n")
	wtWrite(t, filepath.Join(path, "shallow.txt"), "shallow\n")
	wtMustGit(t, fx.MainRepo, "config", "core.longpaths", "false")
	if runtime.GOOS == "windows" {
		wtMustGit(t, fx.Base, "config", "--global", "--unset", "core.longpaths")
		t.Cleanup(func() { wtMustGit(t, fx.Base, "config", "--global", "core.longpaths", "true") })
	}

	res := mustRemove(t, fx.snapshotReq())

	assertSnapshotted(t, fx, res, path)
	if !slices.Contains(res.SnapshotPaths, rel) {
		t.Fatalf("snapshotPaths = %q, want the deep file", res.SnapshotPaths)
	}
}

// An untracked link (a junction on Windows) to a folder outside the worktree:
// the removal goes through, and the folder it names keeps its files.
func TestSnapshotLeavesTheTargetOfALinkAlone(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-link", nil, nil)
	target := filepath.Join(fx.Base, "shared")
	wtWrite(t, filepath.Join(target, "precious.txt"), "not ours\n")
	makeAbsDirLink(t, filepath.Join(path, "linked"), target)
	cleanTrashLinkSafely(t, fx.Root)
	wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")

	res := mustRemove(t, fx.snapshotReq())

	assertSnapshotted(t, fx, res, path)
	if !slices.Contains(res.SnapshotPaths, "untracked.txt") {
		t.Fatalf("snapshotPaths = %q", res.SnapshotPaths)
	}
	if _, err := linkSafeRemoveAll(onlyTrashEntry(t, fx.Root)); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(target, "precious.txt")); err != nil || string(got) != "not ours\n" {
		t.Fatalf("the link's target: %q, %v", got, err)
	}
}

// Both flags: saving is the safe reading, so nothing is discarded.
func TestSnapshotWinsOverDiscardChanges(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-and-discard", nil, nil)
	wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")
	req := fx.snapshotReq()
	req.DiscardChanges = true

	res := mustRemove(t, req)

	assertSnapshotted(t, fx, res, path)
	if res.ChangesDiscarded || !hasCheck(res, "unchanged_after_rename") {
		t.Fatalf("res = %+v, want the snapshot's path and nothing discarded", res)
	}
}

// An app that is killed leaves the folder of its index copies behind. A later one
// removes it once nothing can be at work with it any more, and never before.
func TestSnapshotRemovesWhatAKilledAppLeft(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-left", nil, nil)
	wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")
	folder := func(name string, age time.Duration) string {
		dir := filepath.Join(GetConfigDir(), snapshotTempPrefix+name)
		t.Cleanup(func() { _, _ = linkSafeRemoveAll(dir) })
		wtWrite(t, filepath.Join(dir, "index"), "a copy")
		at := time.Now().Add(-age)
		if err := os.Chtimes(dir, at, at); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	left, used := folder("left", snapshotTempLeftAfter+time.Hour), folder("used", snapshotTempLeftAfter-time.Hour)

	assertRemoved(t, mustRemove(t, fx.snapshotReq()), path)

	if _, err := os.Stat(left); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("what the killed app left is still there (%v)", err)
	}
	if _, err := os.Stat(filepath.Join(used, "index")); err != nil {
		t.Errorf("a folder that may be in use was removed: %v", err)
	}
}

// A clean tree needs no snapshot, whoever asks.
func TestSnapshotOfACleanTreeIsNotTaken(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-clean", nil, nil)
	res := mustRemove(t, fx.snapshotReq())
	assertRemoved(t, res, path)
	if refs := snapshotRefsOf(t, fx); len(refs) != 0 || res.SnapshotRef != "" || res.NoSnapshotFound {
		t.Fatalf("res = %+v, refs = %v, want neither a snapshot nor a word about one", res, refs)
	}
}

// Without the flag nothing changes: a dirty tree is kept, and not even an
// object is written.
func TestDirtyTreeIsKeptWithoutTheSnapshotFlag(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/no-snapshot", nil, nil)
	wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")
	objects := wtMustGit(t, fx.MainRepo, "count-objects")
	stubSnapshotGit(t, func(args []string, _ func() (string, string, error)) (string, string, error) {
		t.Errorf("a snapshot's git ran: %v", args)
		return "", "", errors.New("not asked for")
	})
	res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
	assertSnapshotKept(t, fx, res, path, "")
	if got := wtMustGit(t, fx.MainRepo, "count-objects"); got != objects {
		t.Fatalf("objects: %s, were %s", got, objects)
	}
}

// Commits and uncommitted files together: the branch keeps the commits, the
// snapshot the files.
func TestSnapshotBesideUnpushedCommits(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-unpushed", nil, nil)
	wtMustGit(t, path, "checkout", "-q", "--detach")
	wtWrite(t, filepath.Join(path, "committed.txt"), "committed\n")
	wtMustGit(t, path, "add", "-A")
	wtMustGit(t, path, "commit", "-q", "-m", "only here")
	head := wtMustGit(t, path, "rev-parse", "HEAD")
	wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")

	res := mustRemove(t, fx.snapshotReq())

	assertSnapshotted(t, fx, res, path)
	if res.RescueOutcome != rescueOutcomeBranchCreated || wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/"+res.RescueBranch) != head {
		t.Fatalf("res = %+v, want the commit on a rescue branch", res)
	}
	if got := wtMustGit(t, fx.MainRepo, "rev-parse", res.SnapshotRef+"^1"); got != head {
		t.Fatalf("the snapshot's parent is %s, want %s", got, head)
	}
}

// Every git call of a snapshot is a read of the worktree: no optional locks, and every
// one that can write an index names a copy.
func TestSnapshotNeverWritesTheRealIndex(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-read-only", nil, nil)
	wtWrite(t, filepath.Join(path, "README.md"), "staged\n")
	wtMustGit(t, path, "add", "-A")
	wtWrite(t, filepath.Join(path, "README.md"), "edited\n")
	index := gitIndexOf(t, path)
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	prev := snapshotRunGit
	ran := map[string]bool{}
	snapshotRunGit = func(ctx context.Context, dir string, timeout time.Duration, env []string, stdin string, args ...string) (string, string, error) {
		if !slices.Contains(env, "GIT_OPTIONAL_LOCKS=0") {
			t.Errorf("git %v ran with env %v", args, env)
		}
		for _, verb := range []string{"add", "write-tree", "update-index", "status", "ls-files"} {
			if !slices.Contains(args, verb) {
				continue
			}
			ran[verb] = true
			i := slices.IndexFunc(env, func(e string) bool { return strings.HasPrefix(e, "GIT_INDEX_FILE=") })
			if i < 0 || !isPathWithin(GetConfigDir(), strings.TrimPrefix(env[i], "GIT_INDEX_FILE=")) {
				t.Errorf("git %v does not run on an index copy (env %v)", args, env)
			}
		}
		return prev(ctx, dir, timeout, env, stdin, args...)
	}
	t.Cleanup(func() { snapshotRunGit = prev })
	compared := false
	onTrashRename(t, func(string) {
		compared = true
		if after, rerr := os.ReadFile(index); rerr != nil || !bytes.Equal(after, before) {
			t.Errorf("the worktree's own index changed (%v)", rerr)
		}
	})

	res := mustRemove(t, fx.snapshotReq())

	assertSnapshotted(t, fx, res, path)
	if !compared || !ran["add"] || !ran["write-tree"] || !ran["status"] {
		t.Fatalf("nothing was proved: compared %v, ran %v", compared, ran)
	}
}

// ─── what is refused ────────────────────────────────────────────────────────

// A file edited between the add and the check, and the only entry, so it is the
// first and its line starts with a space: a trimmed read takes that space off
// and reads it as saved. Nothing is moved: the check after the rename would
// otherwise hide that this one is gone.
func TestSnapshotIsBusyWhenAFileChangesAfterTheAdd(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-changing", nil, nil)
	wtWrite(t, filepath.Join(path, "README.md"), "first edit\n")
	onSnapshotAdd(t, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "README.md"), "second edit, still being written\n")
	})
	onTrashRename(t, func(string) { t.Error("a folder whose files are still changing was moved") })
	res := mustRemove(t, fx.snapshotReq())
	assertRemoveBusy(t, res, worktreeBusyChanging)
	assertNotSnapshotted(t, fx, res, path)
	if got, _ := os.ReadFile(filepath.Join(path, "README.md")); string(got) != "second edit, still being written\n" {
		t.Fatalf("README.md = %q", got)
	}
}

// A new file, and a commit that moves HEAD, in the same gap.
func TestSnapshotIsBusyWhenSomebodyWorksInTheFolder(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-somebody", nil, nil)
	wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")
	for _, tc := range []struct {
		name string
		act  func(worktree string)
	}{
		{"a new file", func(worktree string) { wtWrite(t, filepath.Join(worktree, "late.txt"), "late\n") }},
		{"a commit", func(worktree string) {
			wtMustGit(t, worktree, "add", "-A")
			wtMustGit(t, worktree, "commit", "-q", "-m", "committed meanwhile")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onSnapshotAdd(t, tc.act)
			res := mustRemove(t, fx.snapshotReq())
			assertRemoveBusy(t, res, worktreeBusyChanging)
			assertNotSnapshotted(t, fx, res, path)
		})
	}
}

// Nothing on disk shows a file that was staged and then put back, or a commit
// that changes no file, and both go with the folder's admin record: in the gap
// after the add, and in the one before the rename.
func TestSnapshotIsBusyWhenTheAdminRecordMoves(t *testing.T) {
	const onDisk, stagedOnly = "edited\n", "staged, then edited again\n"
	for _, act := range []struct {
		name  string
		act   func(worktree string)
		check func(t *testing.T, worktree string)
	}{
		{"something is staged", func(worktree string) {
			wtWrite(t, filepath.Join(worktree, "README.md"), stagedOnly)
			wtMustGit(t, worktree, "add", "README.md")
			wtWrite(t, filepath.Join(worktree, "README.md"), onDisk)
		}, func(t *testing.T, worktree string) {
			if got := wtMustGit(t, worktree, "show", ":README.md"); got != strings.TrimSpace(stagedOnly) {
				t.Errorf("staged README.md = %q, want %q", got, stagedOnly)
			}
		}},
		{"a commit on a detached HEAD", func(worktree string) {
			wtMustGit(t, worktree, "commit", "-q", "--allow-empty", "-m", "meanwhile")
		}, func(t *testing.T, worktree string) {
			if got := wtMustGit(t, worktree, "log", "-1", "--format=%s"); got != "meanwhile" {
				t.Errorf("HEAD is %q, want the commit made meanwhile", got)
			}
		}},
	} {
		for i, moment := range lateMoments {
			t.Run(act.name+" "+moment.name, func(t *testing.T) {
				fx, path := snapshotFixture(t, "feature/snapshot-record", nil, nil)
				wtMustGit(t, path, "checkout", "-q", "--detach")
				wtWrite(t, filepath.Join(path, "README.md"), onDisk)
				changeLate(t, i, path, act.act)
				res := mustRemove(t, fx.snapshotReq())
				assertRemoveBusy(t, res, worktreeBusyChanging)
				assertNotSnapshotted(t, fx, res, path)
				act.check(t, path)
				if got, _ := os.ReadFile(filepath.Join(path, "README.md")); string(got) != onDisk {
					t.Errorf("README.md = %q, want %q", got, onDisk)
				}
			})
		}
	}
}

// A tracked file that the index leaves out of the worktree and somebody writes
// meanwhile: no git status says a word about it. The next removal saves it.
func TestSnapshotIsBusyWhenALeftOutFileAppears(t *testing.T) {
	for i, moment := range lateMoments {
		t.Run(moment.name, func(t *testing.T) {
			fx, path := snapshotFixture(t, "feature/snapshot-left-out", map[string]string{"out/left.txt": "l\n"}, nil)
			wtMustGit(t, path, "update-index", "--skip-worktree", "out/left.txt")
			if err := os.RemoveAll(filepath.Join(path, "out")); err != nil {
				t.Fatal(err)
			}
			wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")
			changeLate(t, i, path, func(worktree string) {
				wtWrite(t, filepath.Join(worktree, "out", "left.txt"), "written meanwhile\n")
			})
			res := mustRemove(t, fx.snapshotReq())
			assertRemoveBusy(t, res, worktreeBusyChanging)
			assertNotSnapshotted(t, fx, res, path)
			if !strings.Contains(res.Detail, "out/left.txt") || strings.Contains(res.Detail, worktreeTrashSegment) {
				t.Errorf("detail = %q, want the file named, at the worktree's own path", res.Detail)
			}
			if got := wtMustGit(t, path, "status", "--porcelain"); got != "?? untracked.txt" {
				t.Fatalf("premise: git status shows %q, want nothing of the file left out", got)
			}
			blob := blobOf(t, path, "out/left.txt")
			res = mustRemove(t, fx.snapshotReq())
			assertSnapshotted(t, fx, res, path)
			assertSavedBlob(t, fx, res.SnapshotRef, "out/left.txt", blob)
		})
	}
}

// core.ignoreStat makes `git add` mark what it stages as unchanged for good, so
// the checks after the add would not see this edit.
func TestSnapshotSeesALateEditUnderIgnoreStat(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-ignore-stat", nil, map[string]string{"core.ignoreStat": "true"})
	wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")
	onSnapshotAdd(t, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "untracked.txt"), "more work, still being written\n")
	})
	res := mustRemove(t, fx.snapshotReq())
	assertRemoveBusy(t, res, worktreeBusyChanging)
	assertNotSnapshotted(t, fx, res, path)
}

// A file somebody keeps rewriting at the same size, the last time in the second
// git read it: its size and time are the recorded ones, so only its content
// shows the edit.
func TestSnapshotSeesALateEditInTheSameSecond(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-same-second", nil, map[string]string{"core.trustctime": "false"})
	wtWrite(t, filepath.Join(path, "untracked.txt"), "first\n")
	var at time.Time
	rewrite := func(body string) {
		file := filepath.Join(path, "untracked.txt")
		wtWrite(t, file, body)
		if err := os.Chtimes(file, at, at); err != nil {
			t.Error(err)
		}
	}
	stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
		if slices.Contains(args, "add") && at.IsZero() {
			at = time.Now().Add(-time.Second) // a second before the add writes its index
			rewrite("aaaa\n")
		}
		return run()
	})
	onSnapshotAdd(t, func(string) { rewrite("bbbb\n") })
	res := mustRemove(t, fx.snapshotReq())
	assertRemoveBusy(t, res, worktreeBusyChanging)
	assertNotSnapshotted(t, fx, res, path)
}

// A commit made inside a submodule after the submodule was proved pushed, and
// before the add: git records the new commit in the snapshot, so no later
// status shows it, and the commit would go with the worktree's admin record.
func TestSnapshotIsBusyWhenASubmoduleMovesBeforeTheAdd(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/snapshot-sub-moves")
	wtWrite(t, filepath.Join(sw.path, "untracked.txt"), "work\n")
	local := ""
	stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
		if slices.Contains(args, "add") && local == "" {
			wtWrite(t, filepath.Join(sw.sub, "only-here.txt"), "committed only here\n")
			wtMustGit(t, sw.sub, "add", "-A")
			wtMustGit(t, sw.sub, "commit", "-q", "-m", "only here")
			local = wtMustGit(t, sw.sub, "rev-parse", "HEAD")
		}
		return run()
	})
	res := mustRemove(t, sw.fx.snapshotReq())
	if local == "" {
		t.Fatal("the premise never ran")
	}
	assertRemoveBusy(t, res, worktreeBusyChanging)
	assertNotSnapshotted(t, sw.fx, res, sw.path)
	if got := wtMustGit(t, sw.sub, "rev-parse", "HEAD"); got != local {
		t.Fatalf("the submodule is at %s, want %s", got, local)
	}
}

// A submodule the repository's own configuration hides, at another pushed
// commit: `git status` does not show it, so it is no reason to keep the folder.
func TestSnapshotBesideAHiddenSubmodule(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/snapshot-sub-hidden")
	wtMustGit(t, sw.sub, "checkout", "-q", "--detach", sw.pushSubmoduleCommit(t, "moved.txt"))
	wtMustGit(t, sw.fx.MainRepo, "config", "submodule.sub.ignore", "all")
	wtWrite(t, filepath.Join(sw.path, "untracked.txt"), "work\n")
	assertSnapshotted(t, sw.fx, mustRemove(t, sw.fx.snapshotReq()), sw.path)
}

func TestSnapshotKeepsANestedRepository(t *testing.T) {
	initNested := func(t *testing.T, dir string) {
		wtWrite(t, filepath.Join(dir, "inside.txt"), "its own history\n")
		wtMustGit(t, dir, "init", "-q")
		wtConfigRepo(t, dir)
		wtMustGit(t, dir, "add", "-A")
		wtMustGit(t, dir, "commit", "-q", "-m", "nested")
	}
	t.Run("untracked", func(t *testing.T) {
		fx, path := snapshotFixture(t, "feature/snapshot-nested", nil, nil)
		initNested(t, filepath.Join(path, "tools", "nested"))
		res := mustRemove(t, fx.snapshotReq())
		assertSnapshotKept(t, fx, res, path, keptCodeNestedRepository)
		if !strings.Contains(res.Detail, "tools/nested") {
			t.Fatalf("detail = %q, want the repository named", res.Detail)
		}
	})
	// In both, git lists the folder's files one by one and says nothing of the
	// `.git` beside them, so the repository's own history would go unsaved.
	t.Run("one git cannot read", func(t *testing.T) {
		fx, path := snapshotFixture(t, "feature/snapshot-nested-broken", nil, nil)
		initNested(t, filepath.Join(path, "tools", "nested"))
		wtWrite(t, filepath.Join(path, "tools", "nested", ".git", "HEAD"), "")
		res := mustRemove(t, fx.snapshotReq())
		assertSnapshotKept(t, fx, res, path, keptCodeNestedRepository)
	})
	t.Run("one over tracked files", func(t *testing.T) {
		fx, path := snapshotFixture(t, "feature/snapshot-nested-tracked", map[string]string{"lib/src/a.txt": "a\n"}, nil)
		initNested(t, filepath.Join(path, "lib"))
		wtWrite(t, filepath.Join(path, "lib", "src", "a.txt"), "edited\n")
		res := mustRemove(t, fx.snapshotReq())
		assertSnapshotKept(t, fx, res, path, keptCodeNestedRepository)
	})
	// Here git says nothing at all: every file is committed and unchanged.
	makeOverLib := func(worktree string) {
		lib := filepath.Join(worktree, "lib")
		wtMustGit(t, lib, "init", "-q")
		wtConfigRepo(t, lib)
		wtMustGit(t, lib, "add", "-A")
		wtMustGit(t, lib, "commit", "-q", "-m", "nested")
	}
	overLib := func(t *testing.T) (wtFixture, string) {
		fx, path := snapshotFixture(t, "feature/snapshot-nested-unchanged", map[string]string{"lib/src/a.txt": "a\n"}, nil)
		wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")
		return fx, path
	}
	assertLibKept := func(t *testing.T, fx wtFixture, res worktreeRemoveResult, path string) {
		t.Helper()
		assertSnapshotKept(t, fx, res, path, keptCodeNestedRepository)
		if got := wtMustGit(t, filepath.Join(path, "lib"), "log", "-1", "--format=%s"); got != "nested" {
			t.Fatalf("the repository's last commit is %q", got)
		}
	}
	t.Run("one over committed files nobody changed", func(t *testing.T) {
		fx, path := overLib(t)
		makeOverLib(path)
		assertLibKept(t, fx, mustRemove(t, fx.snapshotReq()), path)
	})
	for i, moment := range lateMoments {
		t.Run("one over committed files nobody changed, "+moment.name, func(t *testing.T) {
			fx, path := overLib(t)
			changeLate(t, i, path, makeOverLib)
			res := mustRemove(t, fx.snapshotReq())
			if i > 0 { // after the last look before the rename
				assertRemoveBusy(t, res, worktreeBusyChanging)
				assertNotSnapshotted(t, fx, res, path)
				if !strings.Contains(res.Detail, "lib in ") || strings.Contains(res.Detail, worktreeTrashSegment) {
					t.Errorf("detail = %q, want the repository named, at the worktree's own path", res.Detail)
				}
				res = mustRemove(t, fx.snapshotReq()) // the next one sees it at once
			}
			assertLibKept(t, fx, res, path)
		})
	}
	// git add records it as a pointer, which the check after the add reads as
	// saved.
	t.Run("appears after the files were listed", func(t *testing.T) {
		fx, path := snapshotFixture(t, "feature/snapshot-nested-late", nil, nil)
		wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")
		made := false
		stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
			if slices.Contains(args, "add") && !made {
				made = true
				initNested(t, filepath.Join(path, "late-nested"))
			}
			return run()
		})
		res := mustRemove(t, fx.snapshotReq())
		if !made {
			t.Fatal("the premise never ran")
		}
		assertSnapshotKept(t, fx, res, path, keptCodeNestedRepository)
	})
	t.Run("a submodule at another pushed commit", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, "feature/snapshot-submodule")
		moved := sw.pushSubmoduleCommit(t, "moved.txt")
		wtMustGit(t, sw.sub, "checkout", "-q", "--detach", moved)
		assertSnapshotKept(t, sw.fx, mustRemove(t, sw.fx.snapshotReq()), sw.path, keptCodeNestedRepository)

		wtMustGit(t, sw.path, "add", "sub") // the same pointer, staged
		assertSnapshotKept(t, sw.fx, mustRemove(t, sw.fx.snapshotReq()), sw.path, keptCodeNestedRepository)
	})
}

// A clean submodule beside the work does not stop a snapshot, and the check
// after the rename reads it at its new path, with its own index: a late write
// inside it puts the folder back.
func TestSnapshotBesideACleanSubmodule(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/snapshot-clean-sub")
	wtWrite(t, filepath.Join(sw.path, "untracked.txt"), "work\n")
	late := true
	onTrashRename(t, func(entry string) {
		if late {
			wtWrite(t, filepath.Join(entry, "sub", "late.txt"), "late\n")
		}
	})
	res := mustRemove(t, sw.fx.snapshotReq())
	assertRemoveBusy(t, res, worktreeBusyChanging)
	assertNotSnapshotted(t, sw.fx, res, sw.path)

	late = false
	if err := os.Remove(filepath.Join(sw.sub, "late.txt")); err != nil {
		t.Fatal(err)
	}
	res = mustRemove(t, sw.fx.snapshotReq())
	assertSnapshotted(t, sw.fx, res, sw.path)
	if !slices.Equal(res.SnapshotPaths, []string{"untracked.txt"}) {
		t.Fatalf("snapshotPaths = %q", res.SnapshotPaths)
	}
}

func TestSnapshotTooLargeIsKept(t *testing.T) {
	prevCount, prevBytes := maxSnapshotUntracked, maxSnapshotBytes
	t.Cleanup(func() { maxSnapshotUntracked, maxSnapshotBytes = prevCount, prevBytes })
	if prevCount != 5000 || prevBytes != 256*1024*1024 {
		t.Fatalf("the bounds are %d files and %d bytes, want 5000 and 256 MB", prevCount, prevBytes)
	}

	t.Run("files", func(t *testing.T) {
		maxSnapshotUntracked, maxSnapshotBytes = 3, prevBytes
		fx, path := snapshotFixture(t, "feature/snapshot-many", nil, nil)
		for i := range 4 {
			wtWrite(t, filepath.Join(path, fmt.Sprintf("f%d.txt", i)), "x\n")
		}
		assertSnapshotKept(t, fx, mustRemove(t, fx.snapshotReq()), path, keptCodeSnapshotTooLarge)

		if err := os.Remove(filepath.Join(path, "f0.txt")); err != nil {
			t.Fatal(err)
		}
		assertSnapshotted(t, fx, mustRemove(t, fx.snapshotReq()), path) // exactly the bound
	})
	t.Run("bytes, untracked and modified together", func(t *testing.T) {
		maxSnapshotUntracked, maxSnapshotBytes = prevCount, 100
		fx, path := snapshotFixture(t, "feature/snapshot-big", nil, nil)
		wtWrite(t, filepath.Join(path, "README.md"), strings.Repeat("r", 60))
		wtWrite(t, filepath.Join(path, "big.txt"), strings.Repeat("b", 41))
		assertSnapshotKept(t, fx, mustRemove(t, fx.snapshotReq()), path, keptCodeSnapshotTooLarge)

		wtWrite(t, filepath.Join(path, "big.txt"), strings.Repeat("b", 40))
		res := mustRemove(t, fx.snapshotReq())
		assertSnapshotted(t, fx, res, path)
		if *res.SnapshotBytes != 100 {
			t.Fatalf("snapshotBytes = %d, want 100", *res.SnapshotBytes)
		}
	})
}

// A `git stash pop` that conflicted is an operation stopped part-way, and is
// kept as one before any snapshot.
func TestSnapshotIsNotTakenOfAConflictedStashPop(t *testing.T) {
	fx := newWorktreeFixture(t)
	path := conflictedStashPop(t, fx, "feature/snapshot-stash")
	res := mustRemove(t, fx.snapshotReq())
	assertSnapshotKept(t, fx, res, path, keptCodeOperationInProgress)
}

func TestSnapshotKeepsAnUnreadableHead(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-unborn", nil, nil)
	wtMustGit(t, path, "symbolic-ref", "HEAD", "refs/heads/never-born")
	res := mustRemove(t, fx.snapshotReq())
	assertSnapshotKept(t, fx, res, path, keptCodeHeadUnreadable)
}

// Every step that can fail, and how the removal answers. Nothing is renamed by
// any of them, and a timeout is the one that is a command error.
func TestSnapshotFailures(t *testing.T) {
	fail := func(stderr string, timedOut bool) error {
		return &wtGitError{Args: []string{"test"}, Stderr: stderr, Err: errors.New("exit status 128"), TimedOut: timedOut}
	}
	fx, path := snapshotFixture(t, "feature/snapshot-fails", nil, nil)
	wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")
	for _, tc := range []struct {
		name string
		verb string // the git command that fails
		err  error
		warn string // or only warns
		code string // "" is a command error
	}{
		{name: "the disk is full", verb: "add", err: fail("error: file write error: No space left on device\nfatal: updating files failed", false), code: keptCodeDiskTooLowToSave},
		{name: "the disk is full, in Windows' words", verb: "commit-tree", err: fail("There is not enough space on the disk.", false), code: keptCodeDiskTooLowToSave},
		{name: "over quota", verb: "update-ref", err: fail("fatal: Disk quota exceeded", false), code: keptCodeDiskTooLowToSave},
		{name: "the add fails", verb: "add", err: fail("error: open(\"x\"): Permission denied", false), code: keptCodeSnapshotFailed},
		{name: "the ref cannot be made", verb: "update-ref", err: fail("fatal: cannot lock ref", false), code: keptCodeSnapshotFailed},
		{name: "a folder git could not read", verb: "ls-files", warn: "warning: could not open directory 'a/': Permission denied\n", code: keptCodeSnapshotFailed},
		{name: "the add runs out of time", verb: "add", err: fail("", true)},
		{name: "the ref runs out of time", verb: "update-ref", err: fail("", true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failed := 0
			stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
				if !slices.Contains(args, tc.verb) || slices.Contains(args, "-d") {
					return run()
				}
				failed++
				if tc.err != nil {
					return "", "", tc.err
				}
				out, _, err := run()
				return out, tc.warn, err
			})
			res, err := removeWorktree(context.Background(), fx.snapshotReq())
			if failed == 0 {
				t.Fatalf("git %s never ran", tc.verb)
			}
			if tc.code == "" {
				if err == nil || !strings.Contains(err.Error(), "timed out") {
					t.Fatalf("res = %+v, err = %v, want a command error naming the timeout", res, err)
				}
				assertNotSnapshotted(t, fx, worktreeRemoveResult{}, path)
				return
			}
			if err != nil {
				t.Fatalf("removeWorktree: %v", err)
			}
			assertSnapshotKept(t, fx, res, path, tc.code)
		})
	}
}

// A failure's sentence ends with git's own last words, whatever came before.
func TestSnapshotErrorTextKeepsTheEnd(t *testing.T) {
	warnings := strings.Repeat("warning: in the working copy of 'f', LF will be replaced by CRLF\n", 5000)
	err := snapshotFailure("saving the files", &wtGitError{Stderr: warnings + "fatal: No space left on device\n", Err: errors.New("exit status 128")})
	var refused *snapshotRefusedError
	if !errors.As(err, &refused) || refused.code != keptCodeDiskTooLowToSave {
		t.Fatalf("err = %v, want %s", err, keptCodeDiskTooLowToSave)
	}
	if len(refused.detail) > 1000 || !strings.HasSuffix(refused.detail, "fatal: No space left on device") {
		t.Fatalf("detail is %d long and ends %q", len(refused.detail), refused.detail[max(0, len(refused.detail)-60):])
	}
}

// ─── the ref and the rename ─────────────────────────────────────────────────

func TestSnapshotRefGoesWhenTheRenameFails(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-rename-fails", nil, nil)
	wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")
	sawRef := 0
	stubTrashRename(t, func(from, to string) error {
		sawRef += len(snapshotRefsOf(t, fx))
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: errors.New("refused by the test")}
	})
	for range 2 {
		if res, err := removeWorktree(context.Background(), fx.snapshotReq()); err == nil {
			t.Fatalf("res = %+v, want the rename's error", res)
		}
		assertNotSnapshotted(t, fx, worktreeRemoveResult{}, path)
	}
	if sawRef != 2 {
		t.Fatalf("%d refs stood while the two renames ran, want one each", sawRef)
	}
}

// crashAfterRef runs a removal that stops dead between its ref and its rename,
// and returns the one ref it left.
func crashAfterRef(t *testing.T, fx wtFixture) string {
	t.Helper()
	prev := worktreeSnapshotAfterRef
	worktreeSnapshotAfterRef = func(string) { panic("the app stops here") }
	defer func() { worktreeSnapshotAfterRef = prev }()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the removal never reached its ref")
			}
		}()
		_, _ = removeWorktree(context.Background(), fx.snapshotReq())
	}()
	refs := snapshotRefsOf(t, fx)
	if len(refs) != 1 {
		t.Fatalf("refs = %v, want the one the crash left", refs)
	}
	return refs[0]
}

// One content keeps one ref: a retry replaces the one a crash left.
func TestSnapshotRetryAfterACrashKeepsOneRef(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-crash", nil, nil)
	wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")
	left := crashAfterRef(t, fx)
	assertStillRegistered(t, fx, path)

	res := mustRemove(t, fx.snapshotReq())

	assertSnapshotted(t, fx, res, path)
	if refs := snapshotRefsOf(t, fx); !slices.Equal(refs, []string{res.SnapshotRef + " " + res.SnapshotCommit}) {
		t.Fatalf("refs = %v, want only %s", refs, res.SnapshotRef)
	}
	if !strings.HasSuffix(left, " "+res.SnapshotCommit) || strings.HasPrefix(left, res.SnapshotRef+" ") {
		t.Fatalf("the crash left %q and the retry answered %s at %s, want the same commit under a new name", left, res.SnapshotRef, res.SnapshotCommit)
	}
}

// An attempt that replaced an older ref and then did not remove the folder puts
// that ref back: it may be one an owner was told about.
func TestSnapshotPutsAReplacedRefBack(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-replaced", nil, nil)
	wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")
	left := crashAfterRef(t, fx)
	onTrashRename(t, func(entry string) { wtWrite(t, filepath.Join(entry, "late.txt"), "late\n") })

	res := mustRemove(t, fx.snapshotReq())

	assertRemoveBusy(t, res, worktreeBusyChanging)
	if refs := snapshotRefsOf(t, fx); !slices.Equal(refs, []string{left}) {
		t.Fatalf("refs = %v, want %q as it was", refs, left)
	}
}

// Different content is a second ref; the first stays.
func TestSnapshotOfOtherContentKeepsTheEarlierRef(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-second", nil, nil)
	wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")
	left := crashAfterRef(t, fx)
	wtWrite(t, filepath.Join(path, "untracked.txt"), "more work\n")
	res := mustRemove(t, fx.snapshotReq())
	assertSnapshotted(t, fx, res, path)
	if refs := snapshotRefsOf(t, fx); !slices.Equal(refs, []string{left, res.SnapshotRef + " " + res.SnapshotCommit}) {
		t.Fatalf("refs = %v, want %q and the new one", refs, left)
	}
}

// A write that lands between the check and the rename, and a check after the
// rename that fails or runs out of time: the folder is back with everything in
// it, and the ref is gone.
func TestSnapshotGoesBackWhenTheCheckAfterTheRenameDoesNotHold(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-late", nil, nil)
	wtWrite(t, filepath.Join(path, "README.md"), "edited\n")
	wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")
	putBack := func(t *testing.T, ctx context.Context) worktreeRemoveResult {
		t.Helper()
		res, err := removeWorktree(ctx, fx.snapshotReq())
		if err != nil {
			t.Fatalf("removeWorktree: %v", err)
		}
		assertRemoveBusy(t, res, worktreeBusyChanging)
		assertNotSnapshotted(t, fx, res, path)
		if got, _ := os.ReadFile(filepath.Join(path, "untracked.txt")); string(got) != "work\n" {
			t.Fatalf("untracked.txt = %q", got)
		}
		if names := trashEntryNames(t, fx.Root); len(names) != 0 {
			t.Fatalf("the trash still holds %v", names)
		}
		return res
	}

	for _, tc := range []struct {
		name  string
		write func(entry string) error
	}{
		{"a new file", func(entry string) error {
			return os.WriteFile(filepath.Join(entry, "late.txt"), []byte("late\n"), 0o644)
		}},
		{"a saved file again", func(entry string) error {
			return os.WriteFile(filepath.Join(entry, "README.md"), []byte("edited once more\n"), 0o644)
		}},
		{"a deletion", func(entry string) error { return os.Remove(filepath.Join(entry, ".gitignore")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onTrashRename(t, func(entry string) {
				if err := tc.write(entry); err != nil {
					t.Errorf("the late write: %v", err)
				}
			})
			putBack(t, context.Background())
		})
	}
	t.Run("the check fails", func(t *testing.T) {
		renamed := false
		onTrashRename(t, func(string) { renamed = true })
		stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
			if renamed && slices.Contains(args, "status") {
				return "", "", &wtGitError{Args: args, Stderr: "fatal: the test says no", Err: errors.New("exit status 128")}
			}
			return run()
		})
		putBack(t, context.Background())
	})
	// The ref is deleted on a context of its own, since the command's has ended.
	t.Run("the command's time runs out", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		onTrashRename(t, func(string) { cancel() })
		if res := putBack(t, ctx); !strings.Contains(res.Detail, "timed out") {
			t.Fatalf("detail = %q, want the timeout", res.Detail)
		}
	})
}

// A folder that cannot go back stays in the trash as `.held`, and its snapshot
// stays with it. The retry finds the folder gone and reports that snapshot.
func TestSnapshotRefStaysWithAHeldEntry(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-held", nil, nil)
	stubTrashRenamePause(t)
	wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")
	onTrashRename(t, func(entry string) { wtWrite(t, filepath.Join(entry, "late.txt"), "late\n") })
	stubTrashRename(t, func(from, to string) error {
		if pathIdentityKey(to) == pathIdentityKey(path) {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: errors.New("the old path is taken")}
		}
		return os.Rename(from, to)
	})
	req := fx.snapshotReq()
	if res, err := removeWorktree(context.Background(), req); err == nil {
		t.Fatalf("res = %+v, want an error", res)
	}
	refs := snapshotRefsOf(t, fx)
	if len(refs) != 1 {
		t.Fatalf("refs = %v, want the held folder's snapshot", refs)
	}
	res := mustRemove(t, req)
	if !res.Removed || !res.Recovered || res.SnapshotRef+" "+res.SnapshotCommit != refs[0] || !strings.Contains(res.Detail, trashHeldSuffix) {
		t.Fatalf("res = %+v, want %q recovered and the held folder named", res, refs[0])
	}
}

// The folder is gone and its work saved, but the admin record cannot be removed
// yet (on Windows, a file somebody has open). A command error would lose the
// snapshot: the server answers one with a new claim, and a retry finds only its
// own claim's snapshot. The reaper removes the record instead. A removal that
// saved nothing is still a command error.
func TestSnapshotIsReportedWhenTheRecordCannotGoYet(t *testing.T) {
	isolateTrashRecords(t)
	blocked := ""
	prev := worktreeRemoveBeforeRecordRemoval
	worktreeRemoveBeforeRecordRemoval = func(adminDir string) {
		blocked = filepath.Join(adminDir, "0")
		deep := blocked + strings.Repeat(string(filepath.Separator)+"d", linkSafeDeleteMaxDepth)
		if err := os.MkdirAll(deep, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { worktreeRemoveBeforeRecordRemoval = prev })

	t.Run("with a snapshot", func(t *testing.T) {
		fx, path := snapshotFixture(t, "feature/snapshot-record-stuck", nil, nil)
		wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")

		res := mustRemove(t, fx.snapshotReq())

		assertSnapshotted(t, fx, res, path)
		adminDir := filepath.Dir(blocked)
		if res.AdminDirRemoved || res.TrashEntry == "" || !strings.Contains(res.Detail, adminDir) {
			t.Fatalf("res = %+v, want the record that is left named", res)
		}
		if err := os.RemoveAll(blocked); err != nil {
			t.Fatal(err)
		}
		if stats := reapWorktreeTrash(fx.Root); stats.RecordsRemoved != 1 {
			t.Fatalf("reap = %+v, want the record removed", stats)
		}
		if _, err := os.Lstat(adminDir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the record is still there: %v", err)
		}
	})
	t.Run("without one", func(t *testing.T) {
		fx, _ := snapshotFixture(t, "feature/clean-record-stuck", nil, nil)
		if res, err := removeWorktree(context.Background(), fx.snapshotReq()); err == nil {
			t.Fatalf("res = %+v, want a command error", res)
		}
	})
}

// ─── the folder is already gone ─────────────────────────────────────────────

// The answer to a removal that saved staged work was lost. Asked again, the
// same claim gets the same snapshot; a claim 10 minutes younger does not.
func TestSnapshotOfALostAnswerIsFoundAgain(t *testing.T) {
	setUp := func(t *testing.T) (wtFixture, worktreeRemoveRequest, string) {
		fx, path := snapshotFixture(t, "feature/snapshot-lost", nil, nil)
		wtWrite(t, filepath.Join(path, "README.md"), "staged\n")
		wtMustGit(t, path, "add", "-A")
		return fx, fx.snapshotReq(), wtMustGit(t, path, "rev-parse", "HEAD")
	}
	stampOf := func(t *testing.T, ref string) time.Time {
		t.Helper()
		stamp, err := time.Parse("20060102T150405.000Z", ref[strings.LastIndex(ref, "/")+1:])
		if err != nil {
			t.Fatal(err)
		}
		return stamp
	}
	found := func(t *testing.T, res, first worktreeRemoveResult) {
		t.Helper()
		if !res.Removed || !res.Recovered || !res.Staged || res.NoSnapshotFound ||
			res.SnapshotRef != first.SnapshotRef || res.SnapshotCommit != first.SnapshotCommit {
			t.Fatalf("res = %+v, want %s recovered, staged", res, first.SnapshotRef)
		}
		if res.SnapshotBytes != nil || res.SnapshotPathCount != nil || res.IgnoredDropped != nil {
			t.Fatalf("res = %+v, numbers nobody counted", res)
		}
	}
	notFound := func(t *testing.T, res worktreeRemoveResult) {
		t.Helper()
		if !res.Removed || !res.NoSnapshotFound || res.Recovered || res.SnapshotRef != "" || res.SnapshotCommit != "" || res.Staged {
			t.Fatalf("res = %+v, want noSnapshotFound", res)
		}
	}

	t.Run("the record is gone too", func(t *testing.T) {
		fx, req, head := setUp(t)
		first := mustRemove(t, req)
		if !first.Removed || !first.Staged || first.Recovered || !first.AdminDirRemoved {
			t.Fatalf("first = %+v, want a staged snapshot and a full removal", first)
		}
		stamp := stampOf(t, first.SnapshotRef)
		found(t, mustRemove(t, req), first)

		req.ClaimedAt = stamp.Add(time.Minute).UnixMilli()
		found(t, mustRemove(t, req), first)

		req.ClaimedAt = stamp.Add(10 * time.Minute).UnixMilli()
		notFound(t, mustRemove(t, req))

		req.ClaimedAt = 0
		notFound(t, mustRemove(t, req))

		req.ClaimedAt = stamp.UnixMilli()
		req.Head = head
		found(t, mustRemove(t, req), first)

		req.Head = strings.Repeat("1", 40)
		notFound(t, mustRemove(t, req))

		req.Head, req.SnapshotUncommitted = "", false
		if res := mustRemove(t, req); !res.Removed || res.NoSnapshotFound || res.Recovered || res.SnapshotRef != "" {
			t.Fatalf("res = %+v, a request that asked for no snapshot hears nothing about one", res)
		}
		if refs := snapshotRefsOf(t, fx); len(refs) != 1 {
			t.Fatalf("refs = %v, want the one snapshot", refs)
		}

		req.SnapshotUncommitted = true
		stubSnapshotGit(t, func(args []string, _ func() (string, string, error)) (string, string, error) {
			return "", "", &wtGitError{Args: args, Stderr: "fatal: the test says no", Err: errors.New("exit status 128")}
		})
		if res, err := removeWorktree(context.Background(), req); err == nil {
			t.Fatalf("res = %+v, refs that cannot be read answered as if there were none", res)
		}
	})

	t.Run("the app stopped before the record went", func(t *testing.T) {
		fx, req, _ := setUp(t)
		prev := worktreeRemoveBeforeRecordRemoval
		worktreeRemoveBeforeRecordRemoval = func(string) { panic("the app stops here") }
		t.Cleanup(func() { worktreeRemoveBeforeRecordRemoval = prev })
		func() {
			defer func() { _ = recover() }()
			_, _ = removeWorktree(context.Background(), req)
		}()
		worktreeRemoveBeforeRecordRemoval = prev
		refs := snapshotRefsOf(t, fx)
		if len(refs) != 1 {
			t.Fatalf("refs = %v, want one", refs)
		}
		ref, commit, _ := strings.Cut(refs[0], " ")
		res := mustRemove(t, req)
		found(t, res, worktreeRemoveResult{SnapshotRef: ref, SnapshotCommit: commit})
		if !res.AdminDirRemoved {
			t.Fatalf("res = %+v, want the record removed", res)
		}
	})
}

// goneDetachedWorktree is a worktree with a commit nothing else names, whose
// folder somebody deleted by hand.
func goneDetachedWorktree(t *testing.T) (wtFixture, string, string) {
	t.Helper()
	fx, path := snapshotFixture(t, "feature/gone-detached", nil, nil)
	wtMustGit(t, path, "checkout", "-q", "--detach")
	wtWrite(t, filepath.Join(path, "work.txt"), "committed only here\n")
	wtMustGit(t, path, "add", "-A")
	wtMustGit(t, path, "commit", "-q", "-m", "only here")
	head := wtMustGit(t, path, "rev-parse", "HEAD")
	adminDir, err := wtAdminDir(context.Background(), fx.MainRepo, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := linkSafeRemoveAll(path); err != nil {
		t.Fatal(err)
	}
	return fx, head, adminDir
}

// The admin record of a folder deleted by hand is the last name of the commit
// its detached HEAD holds, so the commit gets a rescue branch before it goes.
func TestGoneFolderRescuesItsDetachedCommit(t *testing.T) {
	assertRescued := func(t *testing.T, fx wtFixture, res worktreeRemoveResult, head, adminDir string) {
		t.Helper()
		if !res.Removed || !res.AdminDirRemoved || res.RescueOutcome != rescueOutcomeBranchCreated {
			t.Fatalf("res = %+v, want removed with %s", res, rescueOutcomeBranchCreated)
		}
		if got := wtMustGit(t, fx.MainRepo, "rev-parse", "--verify", "refs/heads/"+res.RescueBranch); got != head {
			t.Fatalf("%s is at %s, want %s", res.RescueBranch, got, head)
		}
		if _, err := os.Stat(adminDir); !os.IsNotExist(err) {
			t.Fatalf("the record is still there: %v", err)
		}
	}
	rescueBranches := func(t *testing.T, fx wtFixture) []string {
		t.Helper()
		return nonEmptyLines(wtMustGit(t, fx.MainRepo, "for-each-ref", "--format=%(refname)", "refs/heads/aix/"))
	}

	t.Run("saved", func(t *testing.T) {
		fx, head, adminDir := goneDetachedWorktree(t)
		res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
		assertRescued(t, fx, res, head, adminDir)
		if res.NoSnapshotFound {
			t.Fatalf("res = %+v, no snapshot was asked for", res)
		}
	})
	t.Run("already saved by an attempt whose answer was lost", func(t *testing.T) {
		fx, head, adminDir := goneDetachedWorktree(t)
		repo := "demo" + wtTestRepoDiscriminator
		wtMustGit(t, fx.MainRepo, "branch", "aix/rescue/"+wtTestFeatureFolder+"/"+repo, "HEAD")
		wtMustGit(t, fx.MainRepo, "branch", "aix/rescue/"+wtTestFeatureFolder+"/"+repo+"-"+head[:7], head)
		res := mustRemove(t, fx.snapshotReq())
		assertRescued(t, fx, res, head, adminDir)
		if got := rescueBranches(t, fx); len(got) != 2 {
			t.Fatalf("rescue branches = %v, want no third", got)
		}
		if !res.NoSnapshotFound {
			t.Fatalf("res = %+v, want noSnapshotFound", res)
		}
	})
	t.Run("a rescue that fails keeps the record", func(t *testing.T) {
		fx, head, adminDir := goneDetachedWorktree(t)
		repo := "demo" + wtTestRepoDiscriminator
		wtMustGit(t, fx.MainRepo, "branch", "aix/rescue/"+wtTestFeatureFolder+"/"+repo, "HEAD")
		wtMustGit(t, fx.MainRepo, "branch", "aix/rescue/"+wtTestFeatureFolder+"/"+repo+"-"+head[:7], "HEAD")
		res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
		if err == nil {
			t.Fatalf("res = %+v, want a command error", res)
		}
		if _, serr := os.Stat(adminDir); serr != nil {
			t.Fatalf("the record went with its commit unsaved: %v", serr)
		}
	})
	t.Run("a commit that is on the remote needs none", func(t *testing.T) {
		fx, path := snapshotFixture(t, "feature/gone-pushed", nil, nil)
		wtMustGit(t, path, "checkout", "-q", "--detach", "origin/main")
		if _, err := linkSafeRemoveAll(path); err != nil {
			t.Fatal(err)
		}
		res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
		if !res.Removed || !res.AdminDirRemoved || res.RescueOutcome != "" || len(rescueBranches(t, fx)) != 0 {
			t.Fatalf("res = %+v, want the record gone and no rescue", res)
		}
	})
}

// A branch whose ref file is broken (empty, after a power cut) does not keep a
// gone folder's record, asked for a snapshot or not: its commit is only unknown.
func TestGoneFolderOnABrokenBranchIsRemoved(t *testing.T) {
	for name, snapshot := range map[string]bool{"without the flag": false, "with it": true} {
		t.Run(name, func(t *testing.T) {
			const branch = "feature/gone-broken"
			fx, path := snapshotFixture(t, branch, nil, nil)
			if _, err := linkSafeRemoveAll(path); err != nil {
				t.Fatal(err)
			}
			wtWrite(t, filepath.Join(fx.MainRepo, ".git", "refs", "heads", filepath.FromSlash(branch)), "")
			if _, err := wtRevParse(context.Background(), fx.MainRepo, "refs/heads/"+branch); err == nil {
				t.Fatal("premise: git reads the broken branch without an error")
			}
			req := fx.snapshotReq()
			req.SnapshotUncommitted = snapshot

			res := mustRemove(t, req)

			if !res.Removed || !res.AdminDirRemoved || res.NoSnapshotFound != snapshot {
				t.Fatalf("res = %+v, want the record removed", res)
			}
		})
	}
}

// ─── the wire ───────────────────────────────────────────────────────────────

// Through the device command, as terminal-service sends and reads it. The
// field names are persisted by terminal-service (retirementResult) and read by
// shared-constants classifyWorktreeRemoveAnswer: the literals ARE the
// assertion.
func TestSnapshotOnTheWire(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-wire", nil, nil)
	wtWrite(t, filepath.Join(path, "README.md"), "staged\n")
	wtMustGit(t, path, "add", "-A")
	args, err := json.Marshal(map[string]any{
		"root": fx.Root, "mainRepo": fx.MainRepo, "path": fx.wtPath("demo"),
		"remote": "origin", "defaultBranch": fx.Default,
		"snapshotUncommitted": true, "claimedAt": time.Now().UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	send := func() map[string]any {
		t.Helper()
		out, err := runWorktreeDeviceCommand(context.Background(), commandMsg{Command: worktreeRemoveCommand, Args: []string{string(args)}})
		if err != nil {
			t.Fatalf("%s: %v", worktreeRemoveCommand, err)
		}
		var answer map[string]any
		if err := json.Unmarshal([]byte(out), &answer); err != nil {
			t.Fatalf("answer %q: %v", out, err)
		}
		return answer
	}

	answer := send()
	ref, _ := answer["snapshotRef"].(string)
	commit, _ := answer["snapshotCommit"].(string)
	if answer["removed"] != true || commit == "" || wtMustGit(t, fx.MainRepo, "rev-parse", "--verify", ref) != commit {
		t.Fatalf("answer = %v, want removed with a snapshot that resolves", answer)
	}
	if answer["staged"] != true || answer["snapshotPathCount"] != float64(1) || answer["snapshotBytes"] != float64(len("staged\n")) ||
		answer["ignoredDropped"] != float64(0) || fmt.Sprint(answer["snapshotPaths"]) != "[README.md]" {
		t.Fatalf("answer = %v, want its facts, zeros included", answer)
	}
	if _, present := answer["recovered"]; present {
		t.Fatalf("answer = %v, nothing was recovered", answer)
	}

	again := send()
	if again["removed"] != true || again["recovered"] != true || again["snapshotRef"] != ref || again["snapshotCommit"] != commit || again["staged"] != true {
		t.Fatalf("answer = %v, want %s recovered", again, ref)
	}
	raw, err := json.Marshal(worktreeRemoveResult{NoSnapshotFound: true})
	if err != nil || !strings.Contains(string(raw), `"noSnapshotFound":true`) {
		t.Fatalf("%s, %v", raw, err)
	}
}

// Contract pin: shared-constants WORKTREE_KEPT_CODES, and the ref namespace
// terminal-service recognises. The literals ARE the assertion.
func TestSnapshotVocabularyContract(t *testing.T) {
	for got, want := range map[string]string{
		keptCodeHeadUnreadable:   "head_unreadable",
		keptCodeNestedRepository: "nested_repository",
		keptCodeSnapshotTooLarge: "snapshot_too_large",
		keptCodeDiskTooLowToSave: "disk_too_low_to_save",
		keptCodeSnapshotFailed:   "snapshot_failed",
		snapshotRefRoot:          "refs/aix/snapshots/",
	} {
		if got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	if snapshotClaimSkew != 2*time.Minute {
		t.Errorf("snapshotClaimSkew = %s", snapshotClaimSkew)
	}
}

// What the second check reads as saved, and what it does not.
func TestUnsavedStatusEntries(t *testing.T) {
	for _, tc := range []struct{ name, out, want string }{
		{"nothing", "", ""},
		{"everything staged", "M  a\x00A  b\x00D  c\x00", ""},
		{"a rename is two records", "R  new\x00src/old\x00M  a\x00", ""},
		{"a change after a rename", "R  new\x00src/old\x00 M a\x00", " M a\x00"},
		{"a renamed file edited since", "RM new\x00src/old\x00", "RM new\x00"},
		{"untracked", "?? a b\x00", "?? a b\x00"},
		{"deleted since", "M  a\x00 D b\x00", " D b\x00"},
		{"trimmed by somebody", "M a\x00", "M a\x00"},
		{"not porcelain", "x\x00", "x\x00"},
	} {
		if got := unsavedStatusEntries(tc.out); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
