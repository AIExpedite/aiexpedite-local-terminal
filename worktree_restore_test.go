package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// ─── fixture ────────────────────────────────────────────────────────────────

const restoreTestBranch = "feature/parked"

// restoreReq asks for the snapshot a removal reported.
func (fx wtFixture) restoreSnapshotReq(saved worktreeRemoveResult) worktreeEnsureRequest {
	req := fx.ensureReq(restoreTestBranch)
	req.RestoreSnapshotRef, req.RestoreSnapshotCommit = saved.SnapshotRef, saved.SnapshotCommit
	return req
}

// parked is a feature's worktree whose uncommitted work, made by work, a removal
// saved. The folder is gone.
func parked(t *testing.T, files, config map[string]string, work func(worktree string)) (wtFixture, string, worktreeRemoveResult) {
	t.Helper()
	if config == nil {
		config = map[string]string{"core.autocrlf": "false"}
	}
	fx, path := snapshotFixture(t, restoreTestBranch, files, config)
	work(path)
	saved := mustRemove(t, fx.snapshotReq())
	assertSnapshotted(t, fx, saved, path)
	return fx, path, saved
}

// freshWorktree makes the worktree at path again, clean, with git alone.
func (fx wtFixture) freshWorktree(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		wtMustGit(t, fx.MainRepo, "worktree", "remove", "--force", "--force", path)
	}
	wtMustGit(t, fx.MainRepo, "worktree", "add", path, restoreTestBranch)
}

// treeOnDisk is every file below dir but git's own, with its content, for a check
// that nothing was touched.
func treeOnDisk(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if rel == ".git" {
			return nil
		}
		switch {
		case d.Type()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			files[rel] = "-> " + target
			return err
		case d.IsDir():
			files[rel] = "/"
			return nil
		}
		body, err := os.ReadFile(p)
		files[rel] = string(body)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func sameFiles(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func rawStatus(t *testing.T, worktree string) string {
	t.Helper()
	return wtMustGitRaw(t, worktree, "status", "--porcelain=v1", "-z", "--untracked-files=all")
}

func assertRestored(t *testing.T, res worktreeEnsureResult, saved worktreeRemoveResult, already bool) {
	t.Helper()
	want := worktreeSnapshotRestoreResult{Outcome: snapshotRestoreRestored, Ref: saved.SnapshotRef,
		Commit: saved.SnapshotCommit, AlreadyRestored: already}
	if res.SnapshotRestore == nil || *res.SnapshotRestore != want {
		t.Fatalf("snapshotRestore = %+v, want %+v (notes %q)", res.SnapshotRestore, want, res.Notes)
	}
	assertNoSnapshotLeftovers(t)
}

// assertNotApplied checks a restore that was left out: why, and a note that says
// so and names the ref.
func assertNotApplied(t *testing.T, res worktreeEnsureResult, saved worktreeRemoveResult, reason string) {
	t.Helper()
	got := res.SnapshotRestore
	if got == nil || got.Outcome != snapshotRestoreNotApplied || got.Reason != reason || got.Ref != saved.SnapshotRef || got.AlreadyRestored {
		t.Fatalf("snapshotRestore = %+v, want %s (notes %q)", got, reason, res.Notes)
	}
	if !slices.ContainsFunc(res.Notes, func(n string) bool {
		return strings.Contains(n, saved.SnapshotRef) && strings.Contains(n, reason)
	}) {
		t.Fatalf("notes = %q, want one with the ref and %s", res.Notes, reason)
	}
	assertNoSnapshotLeftovers(t)
}

func onRestoreWrite(t *testing.T, fn func(worktree string)) {
	t.Helper()
	prev := worktreeRestoreBeforeWrite
	worktreeRestoreBeforeWrite = fn
	t.Cleanup(func() { worktreeRestoreBeforeWrite = prev })
}

func onRestoreCreate(t *testing.T, fn func(worktree string)) {
	t.Helper()
	prev := worktreeRestoreBeforeCreate
	worktreeRestoreBeforeCreate = fn
	t.Cleanup(func() { worktreeRestoreBeforeCreate = prev })
}

// failing makes the git call fails picks fail as git does, after running it when
// after is set.
func failing(t *testing.T, after bool, fails func(args []string) bool) *bool {
	t.Helper()
	on := true
	stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
		if !on || !fails(args) {
			return run()
		}
		if after {
			_, _, _ = run()
		}
		return "", "fatal: broken on purpose", &wtGitError{Args: args, Stderr: "fatal: broken on purpose", Err: errors.New("exit status 128")}
	})
	return &on
}

// writesSavedFiles picks the checkout-index that writes into the worktree.
func writesSavedFiles(args []string) bool {
	return slices.Contains(args, "checkout-index") && slices.Contains(args, "-u")
}

func stagesAgain(args []string) bool { return slices.Contains(args, "--staged") }

var everyShapeFiles = map[string]string{
	"modified.txt":       "one\ntwo\n",
	"deleted.txt":        "goes\n",
	"staged-deleted.txt": "goes staged\n",
	"staged-edited.txt":  "first\n",
	"old-name.txt":       "a file that moves, long enough to be seen as one\nline\nline\n",
	"only/in-here.txt":   "the last file of its folder\n",
	"uncached.txt":       "out of the index, still on disk\n",
	"a file with ü.txt":  "before\n",
	"untouched.txt":      "stays\n",
}

// everyShape makes each kind of uncommitted change, in a checkout of
// everyShapeFiles.
func everyShape(t *testing.T, worktree string) {
	t.Helper()
	at := func(rel string) string { return filepath.Join(worktree, filepath.FromSlash(rel)) }
	wtWrite(t, at("modified.txt"), "one\nTWO\n")
	wtWrite(t, at("a file with ü.txt"), "after\n")
	wtWrite(t, at("new/deep/untracked.txt"), "untracked\n")
	wtWrite(t, at("empty.txt"), "")
	for _, rel := range []string{"deleted.txt", "only/in-here.txt"} {
		if err := os.Remove(at(rel)); err != nil {
			t.Fatal(err)
		}
	}
	wtWrite(t, at("staged-new.txt"), "staged\n")
	wtWrite(t, at("staged-edited.txt"), "staged version\n")
	wtMustGit(t, worktree, "add", "staged-new.txt", "staged-edited.txt")
	wtWrite(t, at("staged-edited.txt"), "edited after it was staged\n")
	wtMustGit(t, worktree, "mv", "old-name.txt", "new-name.txt")
	wtMustGit(t, worktree, "rm", "-q", "staged-deleted.txt")
	wtMustGit(t, worktree, "rm", "-q", "--cached", "uncached.txt")
}

// ─── what comes back ────────────────────────────────────────────────────────

func TestRestoreBringsBackEveryShapeOfUncommittedWork(t *testing.T) {
	for _, autocrlf := range []string{"false", "true"} {
		t.Run("autocrlf="+autocrlf, func(t *testing.T) {
			var staged, status, stagedEdit string
			blobs := map[string]string{}
			fx, path, saved := parked(t, everyShapeFiles, map[string]string{"core.autocrlf": autocrlf}, func(worktree string) {
				everyShape(t, worktree)
				staged = wtMustGit(t, worktree, "diff", "--cached", "--name-status")
				status = rawStatus(t, worktree)
				stagedEdit = wtMustGit(t, worktree, "rev-parse", ":staged-edited.txt")
				for _, rel := range []string{"modified.txt", "a file with ü.txt", "new/deep/untracked.txt", "empty.txt",
					"staged-new.txt", "staged-edited.txt", "new-name.txt", "uncached.txt", "untouched.txt"} {
					blobs[rel] = blobOf(t, worktree, rel)
				}
			})
			branches, refs := branchesOf(t, fx), snapshotRefsOf(t, fx)
			hookRan := installEveryHook(t, fx)

			res := mustEnsure(t, fx.restoreSnapshotReq(saved))
			// Before the git calls of this test, which run hooks like a person's.
			if _, err := os.Lstat(hookRan); err == nil {
				t.Fatal("a hook of the repository ran")
			}
			assertRestored(t, res, saved, false)
			if !res.Created || !res.Dirty || !slices.ContainsFunc(res.DirtyPaths, func(p string) bool { return strings.Contains(p, "modified.txt") }) {
				t.Fatalf("created %v, dirty %v %q", res.Created, res.Dirty, res.DirtyPaths)
			}
			if got := wtMustGit(t, path, "diff", "--cached", "--name-status"); got != staged {
				t.Fatalf("staged:\n%s\nwant\n%s", got, staged)
			}
			if got := rawStatus(t, path); got != status {
				t.Fatalf("status:\n%q\nwant\n%q", got, status)
			}
			if got := wtMustGit(t, path, "rev-parse", ":staged-edited.txt"); got != stagedEdit {
				t.Fatalf("the staged version is %s, want %s", got, stagedEdit)
			}
			for rel, want := range blobs {
				if got := blobOf(t, path, rel); got != want {
					t.Errorf("%s is %s, want %s", rel, got, want)
				}
				assertSavedBlob(t, fx, saved.SnapshotCommit, rel, want)
			}
			assertAbsent(t, filepath.Join(path, "only"))
			if got := branchesOf(t, fx); got != branches {
				t.Fatalf("branches:\n%s\nwant\n%s", got, branches)
			}
			if got := snapshotRefsOf(t, fx); !slices.Equal(got, refs) {
				t.Fatalf("refs = %v, want %v", got, refs)
			}

			// A lost answer: the same request again changes nothing.
			before := treeOnDisk(t, path)
			again := mustEnsure(t, fx.restoreSnapshotReq(saved))
			assertRestored(t, again, saved, true)
			if got := rawStatus(t, path); got != status || again.Created || !sameFiles(before, treeOnDisk(t, path)) {
				t.Fatalf("the second ensure changed the worktree: %q", got)
			}
		})
	}
}

func TestRestoreOfWorkWithNothingStaged(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "a.txt"), "b\n")
		wtWrite(t, filepath.Join(worktree, "meant.txt"), "meant\n")
		wtMustGit(t, worktree, "add", "-N", "meant.txt")
	})
	req := fx.restoreSnapshotReq(saved)
	req.RestoreSnapshotCommit = ""
	assertRestored(t, mustEnsure(t, req), saved, false)
	// An intent to add comes back untracked: no commit can hold one.
	if got := rawStatus(t, path); got != " M a.txt\x00?? meant.txt\x00" {
		t.Fatalf("status = %q", got)
	}
}

// Work that is only in the index, with every file on disk as HEAD has it.
func TestRestoreOfWorkThatIsOnlyStaged(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "a.txt"), "staged\n")
		wtMustGit(t, worktree, "add", "a.txt")
		wtWrite(t, filepath.Join(worktree, "a.txt"), "a\n")
	})
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
	if got := rawStatus(t, path); got != "MM a.txt\x00" {
		t.Fatalf("status = %q", got)
	}
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, true)

	wtWrite(t, filepath.Join(path, "a.txt"), "another\n")
	wtMustGit(t, path, "add", "a.txt")
	wtWrite(t, filepath.Join(path, "a.txt"), "a\n")
	assertNotApplied(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, snapshotRestoreNotClean)
}

// A file becomes a folder, a folder a file, and a name changes by case alone: the
// old versions must be gone before the saved ones come.
func TestRestoreSwapsFilesAndFolders(t *testing.T) {
	var status string
	fx, path, saved := parked(t, map[string]string{"file": "file\n", "dir/a.txt": "a\n", "dir/sub/b.txt": "b\n", "Case.txt": "case\n", "Docs/a.txt": "docs\n"}, nil,
		func(worktree string) {
			if err := os.Remove(filepath.Join(worktree, "file")); err != nil {
				t.Fatal(err)
			}
			wtWrite(t, filepath.Join(worktree, "file", "now", "inside.txt"), "inside\n")
			if err := os.RemoveAll(filepath.Join(worktree, "dir")); err != nil {
				t.Fatal(err)
			}
			wtWrite(t, filepath.Join(worktree, "dir"), "a file now\n")
			wtMustGit(t, worktree, "mv", "Case.txt", "case.txt")
			wtWrite(t, filepath.Join(worktree, "case.txt"), "case, and edited\n")
			wtMustGit(t, worktree, "mv", "Docs", "docs-moving")
			wtMustGit(t, worktree, "mv", "docs-moving", "docs")
			status = rawStatus(t, worktree)
		})
	for _, step := range []string{"new worktree", "clean worktree"} {
		assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
		if got := rawStatus(t, path); got != status {
			t.Fatalf("%s: status = %q, want %q", step, got, status)
		}
		assertBody(t, filepath.Join(path, "file", "now", "inside.txt"), "inside\n")
		assertBody(t, filepath.Join(path, "dir"), "a file now\n")
		names, err := os.ReadDir(path)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range names {
			got = append(got, e.Name())
		}
		for want, not := range map[string]string{"case.txt": "Case.txt", "docs": "Docs"} {
			if !slices.Contains(got, want) || slices.Contains(got, not) {
				t.Fatalf("%s: names = %q, want %s", step, got, want)
			}
		}
		wtMustGit(t, path, "reset", "-q", "--hard")
		wtMustGit(t, path, "clean", "-q", "-f", "-d")
	}
}

// A folder whose only file is replaced stays the folder it was, for whoever is in it.
func TestRestoreKeepsTheFolderOfAFileItReplaces(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"dir/only.txt": "a\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "dir", "only.txt"), "b\n")
	})
	mustEnsure(t, fx.ensureReq(restoreTestBranch))
	before, err := os.Stat(filepath.Join(path, "dir"))
	if err != nil {
		t.Fatal(err)
	}
	onRestoreCreate(t, func(worktree string) {
		if after, err := os.Stat(filepath.Join(worktree, "dir")); err != nil || !os.SameFile(before, after) {
			t.Errorf("dir is gone while its file is replaced: %v", err)
		}
	})
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
	assertBody(t, filepath.Join(path, "dir", "only.txt"), "b\n")
}

// git reads the line ending of a saved script from the saved .gitattributes, not
// from the one of HEAD.
func TestRestoreReadsTheSavedAttributes(t *testing.T) {
	fx, path, saved := parked(t, nil, map[string]string{"core.autocrlf": "true"}, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, ".gitattributes"), "*.sh text eol=lf\n")
		wtWrite(t, filepath.Join(worktree, "a.sh"), "echo\n")
	})
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
	assertBody(t, filepath.Join(path, "a.sh"), "echo\n")
}

// A file whose blob is not in the form its attributes ask for reads as modified
// straight after the checkout, which is nobody's change.
func TestRestoreBesideAFileGitAlwaysCallsModified(t *testing.T) {
	fx := newWorktreeFixture(t)
	seed := filepath.Join(fx.Base, "seed")
	wtMustGit(t, seed, "config", "core.autocrlf", "false")
	wtWrite(t, filepath.Join(seed, "always.txt"), "one\r\ntwo\r\n")
	wtWrite(t, filepath.Join(seed, "a.txt"), "a\n")
	wtMustGit(t, seed, "add", "-A")
	wtMustGit(t, seed, "commit", "-q", "-m", "as it is")
	wtWrite(t, filepath.Join(seed, ".gitattributes"), "always.txt text eol=crlf\n")
	wtMustGit(t, seed, "add", ".gitattributes")
	wtMustGit(t, seed, "commit", "-q", "-m", "attributes")
	wtMustGit(t, seed, "push", "-q", "origin", "main")
	wtMustGit(t, fx.MainRepo, "fetch", "-q", "origin")
	wtMustGit(t, fx.MainRepo, "config", "core.autocrlf", "false")
	path := mustEnsure(t, fx.ensureReq(restoreTestBranch)).Path
	touchLater := func() {
		later := time.Now().Add(5 * time.Second)
		if err := os.Chtimes(filepath.Join(path, "always.txt"), later, later); err != nil {
			t.Fatal(err)
		}
	}
	touchLater()
	if got := rawStatus(t, path); got != " M always.txt\x00" {
		t.Fatalf("status = %q, so this test proves nothing", got)
	}
	// Of another length than the file had: with the index ahead, git goes by that alone
	// for a file that changed in the second of its checkout.
	const work = "the work\n"
	wtWrite(t, filepath.Join(path, "a.txt"), work)
	saved := mustRemove(t, fx.snapshotReq())
	assertSnapshotted(t, fx, saved, path)

	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
	assertBody(t, filepath.Join(path, "a.txt"), work)
	assertBody(t, filepath.Join(path, "always.txt"), "one\r\ntwo\r\n")
	// As long as the index is newer than the file, git takes its word that the file
	// is as checked out; after that it calls it modified. The answer is the same.
	index := filepath.Join(wtMustGit(t, path, "rev-parse", "--absolute-git-dir"), "index")
	if err := os.Chtimes(index, time.Now().Add(time.Minute), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, true)
	touchLater()
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, true)

	wtMustGit(t, path, "checkout", "--", "a.txt")
	touchLater()
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
	assertBody(t, filepath.Join(path, "a.txt"), work)

	wtMustGit(t, path, "checkout", "--", "a.txt")
	wtWrite(t, filepath.Join(path, "always.txt"), "one\r\nsomebody's\r\n")
	assertNotApplied(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, snapshotRestoreNotClean)
	assertBody(t, filepath.Join(path, "a.txt"), "a\n")
}

func TestRestoreBringsALinkBackAsALink(t *testing.T) {
	outside := filepath.Join(tempRootDir(t), "outside")
	wtWrite(t, filepath.Join(outside, "theirs.txt"), "theirs\n")
	if err := os.Symlink(outside, filepath.Join(t.TempDir(), "probe")); err != nil {
		t.Skipf("this computer makes no symlinks: %v", err)
	}
	fx, path, saved := parked(t, map[string]string{"dir/theirs.txt": "tracked\n"}, map[string]string{"core.symlinks": "true", "core.autocrlf": "false"}, func(worktree string) {
		if err := os.RemoveAll(filepath.Join(worktree, "dir")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(worktree, "dir")); err != nil {
			t.Fatal(err)
		}
	})
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
	if target, err := os.Readlink(filepath.Join(path, "dir")); err != nil || target != outside {
		t.Fatalf("dir -> %q, %v", target, err)
	}
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, true)
	assertBody(t, filepath.Join(outside, "theirs.txt"), "theirs\n")
}

func TestRestoreInASparseCheckout(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"in/a.txt": "a\n", "out/b.txt": "b\n", "out/c.txt": "c\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "in", "a.txt"), "edited\n")
		wtWrite(t, filepath.Join(worktree, "out", "b.txt"), "edited outside\n")
	})
	made := mustEnsure(t, fx.ensureReq(restoreTestBranch))
	wtMustGit(t, path, "sparse-checkout", "init", "--cone")
	wtMustGit(t, path, "sparse-checkout", "set", "in")
	if made.Created != true {
		t.Fatal("not created")
	}
	assertAbsent(t, filepath.Join(path, "out", "b.txt"))
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
	assertBody(t, filepath.Join(path, "in", "a.txt"), "edited\n")
	assertBody(t, filepath.Join(path, "out", "b.txt"), "edited outside\n")
	assertAbsent(t, filepath.Join(path, "out", "c.txt"))
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, true)
}

// ─── what is not applied, and what is refused ───────────────────────────────

func TestRestoreRefusesARefThatIsNotThisFolders(t *testing.T) {
	fx, _, saved := parked(t, nil, nil, func(worktree string) { wtWrite(t, filepath.Join(worktree, "new.txt"), "new\n") })
	wtMustGit(t, fx.MainRepo, "branch", "-D", restoreTestBranch)
	wtMustGit(t, fx.MainRepo, "update-ref", "refs/stash", saved.SnapshotCommit)
	stamp := saved.SnapshotRef[strings.LastIndex(saved.SnapshotRef, "/")+1:]
	prefix := strings.TrimSuffix(saved.SnapshotRef, stamp)
	other := strings.Replace(saved.SnapshotRef, wtTestFeatureFolder, "another-feature-123456", 1)
	wtMustGit(t, fx.MainRepo, "update-ref", other, saved.SnapshotCommit)
	refs := snapshotRefsOf(t, fx)
	for name, ref := range map[string]string{
		"stash":           "refs/stash",
		"another feature": other,
		"a branch":        "refs/heads/main",
		"a commit":        saved.SnapshotCommit,
		"a prefix":        prefix,
		"revision syntax": saved.SnapshotRef + "^2",
		"a short stamp":   prefix + "20270101T000000Z",
		"a deeper name":   prefix + "x/" + stamp,
		"another case":    strings.ToUpper(saved.SnapshotRef[:5]) + saved.SnapshotRef[5:],
		"spaces":          " " + saved.SnapshotRef,
		"a newline":       saved.SnapshotRef + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			req := fx.restoreSnapshotReq(saved)
			req.RestoreSnapshotRef = ref
			_, err := ensureWorktree(context.Background(), req)
			assertEnsureRule(t, err, ruleSnapshotRefOutsideFeature)
			assertNothingCreatedAt(t, fx, fx.wtPath("demo"), restoreTestBranch)
		})
	}
	for _, commit := range []string{"HEAD", saved.SnapshotCommit[:12], strings.ToUpper(saved.SnapshotCommit) + "A"} {
		req := fx.restoreSnapshotReq(saved)
		req.RestoreSnapshotCommit = commit
		_, err := ensureWorktree(context.Background(), req)
		assertEnsureRule(t, err, ruleSnapshotRefOutsideFeature)
		assertNothingCreatedAt(t, fx, fx.wtPath("demo"), restoreTestBranch)
	}
	if got := snapshotRefsOf(t, fx); !slices.Equal(got, refs) {
		t.Fatalf("refs = %v, want %v", got, refs)
	}
}

func TestRestoreIsLeftOutWhenTheRefSaysSo(t *testing.T) {
	fx, path, saved := parked(t, nil, nil, func(worktree string) { wtWrite(t, filepath.Join(worktree, "new.txt"), "new\n") })
	gone := saved
	gone.SnapshotRef = saved.SnapshotRef[:strings.LastIndex(saved.SnapshotRef, "/")+1] + "20200101T000000.000Z"
	res := mustEnsure(t, fx.restoreSnapshotReq(gone))
	assertNotApplied(t, res, gone, snapshotRestoreRefMissing)
	if !res.Created || res.Dirty || res.SnapshotRestore.Commit != "" {
		t.Fatalf("res = %+v, want a clean new worktree and no commit", res)
	}
	moved := fx.restoreSnapshotReq(saved)
	moved.RestoreSnapshotCommit = strings.Repeat("a", 40)
	res = mustEnsure(t, moved)
	assertNotApplied(t, res, saved, snapshotRestoreCommitMismatch)
	if res.SnapshotRestore.Commit != saved.SnapshotCommit || rawStatus(t, path) != "" {
		t.Fatalf("commit = %q, want what the ref points at, and a clean worktree", res.SnapshotRestore.Commit)
	}
}

// "Missing" tells the person their work is gone, so a ref git cannot read is not
// called that.
func TestRestoreOfARefGitCannotRead(t *testing.T) {
	fx, _, saved := parked(t, nil, nil, func(worktree string) { wtWrite(t, filepath.Join(worktree, "new.txt"), "new\n") })
	file := filepath.Join(fx.MainRepo, ".git", filepath.FromSlash(saved.SnapshotRef))
	if err := os.WriteFile(file, []byte("damaged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := ensureWorktree(context.Background(), fx.restoreSnapshotReq(saved))
	assertEnsureRule(t, err, ruleSnapshotRestoreFailed)
	wtWrite(t, file, saved.SnapshotCommit+"\n")
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
}

func TestRestoreIsNotAppliedToABranchThatMoved(t *testing.T) {
	fx, path, saved := parked(t, nil, nil, func(worktree string) { wtWrite(t, filepath.Join(worktree, "new.txt"), "new\n") })
	tree := wtMustGit(t, fx.MainRepo, "rev-parse", restoreTestBranch+"^{tree}")
	next := wtMustGit(t, fx.MainRepo, "commit-tree", tree, "-p", restoreTestBranch, "-m", "one more")
	wtMustGit(t, fx.MainRepo, "update-ref", "refs/heads/"+restoreTestBranch, next)
	res := mustEnsure(t, fx.restoreSnapshotReq(saved))
	assertNotApplied(t, res, saved, snapshotRestoreBranchMoved)
	if res.Dirty || rawStatus(t, path) != "" || res.Head != next {
		t.Fatalf("res = %+v, want a clean worktree at %s", res, next)
	}
}

// A worktree with a change of its own is not written to, whatever the change is.
func TestRestoreLeavesAWorktreeWithOtherChangesAlone(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n", "gone.txt": "gone\n", ".gitignore": "*.local\n"}, nil,
		func(worktree string) {
			wtWrite(t, filepath.Join(worktree, "a.txt"), "edited\n")
			wtWrite(t, filepath.Join(worktree, "new.txt"), "new\n")
			wtWrite(t, filepath.Join(worktree, "kept", "new.txt"), "new\n")
			wtWrite(t, filepath.Join(worktree, "deep.local"), "saved by name\n")
			wtMustGit(t, worktree, "add", "-f", "deep.local")
			if err := os.Remove(filepath.Join(worktree, "gone.txt")); err != nil {
				t.Fatal(err)
			}
		})
	for _, tc := range []struct {
		name string
		work func(t *testing.T, path string)
	}{
		{"another file is edited", func(t *testing.T, path string) { wtWrite(t, filepath.Join(path, "b.txt"), "mine\n") }},
		{"the same file is edited differently", func(t *testing.T, path string) { wtWrite(t, filepath.Join(path, "a.txt"), "mine\n") }},
		{"a file is deleted", func(t *testing.T, path string) { _ = os.Remove(filepath.Join(path, "b.txt")) }},
		{"a file the snapshot edits is deleted", func(t *testing.T, path string) { _ = os.Remove(filepath.Join(path, "a.txt")) }},
		{"an untracked file", func(t *testing.T, path string) { wtWrite(t, filepath.Join(path, "mine.txt"), "mine\n") }},
		{"an untracked file of the snapshot's name", func(t *testing.T, path string) { wtWrite(t, filepath.Join(path, "new.txt"), "mine\n") }},
		{"only some of the snapshot's files", func(t *testing.T, path string) { wtWrite(t, filepath.Join(path, "a.txt"), "edited\n") }},
		{"something is staged", func(t *testing.T, path string) {
			wtWrite(t, filepath.Join(path, "b.txt"), "mine\n")
			wtMustGit(t, path, "add", "b.txt")
			wtWrite(t, filepath.Join(path, "b.txt"), "b\n")
		}},
		{"an edit the index hides", func(t *testing.T, path string) {
			wtMustGit(t, path, "update-index", "--assume-unchanged", "b.txt")
			wtWrite(t, filepath.Join(path, "b.txt"), "mine\n")
		}},
		{"a repository of its own", func(t *testing.T, path string) {
			nested := filepath.Join(path, "nested")
			wtWrite(t, filepath.Join(nested, "x.txt"), "x\n")
			wtMustGit(t, nested, "init", "-q")
		}},
		{"an ignored folder at the path of a saved file", func(t *testing.T, path string) {
			wtWrite(t, filepath.Join(path, "deep.local", "theirs.txt"), "theirs\n")
		}},
		{"an empty folder at the path of a saved file", func(t *testing.T, path string) {
			if err := os.Mkdir(filepath.Join(path, "new.txt"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{"an ignored folder above a saved file is a repository", func(t *testing.T, path string) {
			wtWrite(t, filepath.Join(fx.MainRepo, ".git", "info", "exclude"), "kept/\n")
			t.Cleanup(func() { wtWrite(t, filepath.Join(fx.MainRepo, ".git", "info", "exclude"), "") })
			wtWrite(t, filepath.Join(path, "kept", "theirs.txt"), "theirs\n")
			wtMustGit(t, filepath.Join(path, "kept"), "init", "-q")
		}},
		{"an operation is in progress", func(t *testing.T, path string) {
			wtWrite(t, filepath.Join(wtMustGit(t, path, "rev-parse", "--absolute-git-dir"), "CHERRY_PICK_HEAD"),
				wtMustGit(t, path, "rev-parse", "HEAD")+"\n")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx.freshWorktree(t, path)
			tc.work(t, path)
			files, status := treeOnDisk(t, path), rawStatus(t, path)
			res := mustEnsure(t, fx.restoreSnapshotReq(saved))
			assertNotApplied(t, res, saved, snapshotRestoreNotClean)
			if got := rawStatus(t, path); got != status || !sameFiles(files, treeOnDisk(t, path)) {
				t.Fatalf("the worktree changed: status %q, want %q", got, status)
			}
		})
	}
}

// A link on the way to a saved file leads out of the worktree.
func TestRestoreNeverWritesThroughALink(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{".gitignore": "linked\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "linked", "new.txt"), "new\n")
		wtMustGit(t, worktree, "add", "-f", "linked/new.txt")
	})
	mustEnsure(t, fx.ensureReq(restoreTestBranch))
	outside := filepath.Join(tempRootDir(t), "outside")
	wtWrite(t, filepath.Join(outside, "theirs.txt"), "theirs\n")
	makeAbsDirLink(t, filepath.Join(path, "linked"), outside)

	assertNotApplied(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, snapshotRestoreNotClean)
	assertAbsent(t, filepath.Join(outside, "new.txt"))
	assertBody(t, filepath.Join(outside, "theirs.txt"), "theirs\n")
}

func TestRestoreIntoACleanWorktree(t *testing.T) {
	fx, path, saved := parked(t, everyShapeFiles, nil, func(worktree string) { everyShape(t, worktree) })
	mustEnsure(t, fx.ensureReq(restoreTestBranch))
	res := mustEnsure(t, fx.restoreSnapshotReq(saved))
	assertRestored(t, res, saved, false)
	if res.Created {
		t.Fatal("the worktree was there")
	}
	assertBody(t, filepath.Join(path, "staged-edited.txt"), "edited after it was staged\n")
}

// Without the field an ensure answers and behaves as before.
func TestEnsureWithoutARestoreSaysNothingOfOne(t *testing.T) {
	fx, path, _ := parked(t, nil, nil, func(worktree string) { wtWrite(t, filepath.Join(worktree, "new.txt"), "new\n") })
	res := mustEnsure(t, fx.ensureReq(restoreTestBranch))
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "napshot") || rawStatus(t, path) != "" {
		t.Fatalf("res = %s", raw)
	}
}

// ─── a submodule ────────────────────────────────────────────────────────────

func TestRestoreBesideASubmodule(t *testing.T) {
	sw := newSubmoduleWorktree(t, restoreTestBranch)
	wtWrite(t, filepath.Join(sw.path, "new.txt"), "new\n")
	saved := mustRemove(t, sw.fx.snapshotReq())
	assertSnapshotted(t, sw.fx, saved, sw.path)

	mustEnsure(t, sw.fx.ensureReq(restoreTestBranch))
	inside := filepath.Join(sw.sub, "mine.txt")
	wtWrite(t, inside, "mine\n")
	assertNotApplied(t, mustEnsure(t, sw.fx.restoreSnapshotReq(saved)), saved, snapshotRestoreNotClean)
	assertBody(t, inside, "mine\n")
	assertAbsent(t, filepath.Join(sw.path, "new.txt"))

	if err := os.Remove(inside); err != nil {
		t.Fatal(err)
	}
	head := wtMustGit(t, sw.sub, "rev-parse", "HEAD")
	assertRestored(t, mustEnsure(t, sw.fx.restoreSnapshotReq(saved)), saved, false)
	if got := rawStatus(t, sw.path); got != "?? new.txt\x00" || wtMustGit(t, sw.sub, "rev-parse", "HEAD") != head {
		t.Fatalf("status = %q, want only the saved file", got)
	}
}

// ─── ignored files and seeding ──────────────────────────────────────────────

// parkedEnv is a worktree seeded from the root, parked with an edited `.env` and
// an edited notes file.
func parkedEnv(t *testing.T) (wtFixture, string, worktreeRemoveResult) {
	t.Helper()
	fx := envFixture(t)
	path := mustEnsure(t, includeReq(fx, restoreTestBranch)).Path
	wtWrite(t, filepath.Join(path, ".env"), "TOKEN=the run's own\n")
	wtWrite(t, filepath.Join(path, "config", "base.json"), "{\"run\":1}\n")
	req := fx.snapshotReq()
	req.UseWorktreeInclude = true
	saved := mustRemove(t, req)
	assertSnapshotted(t, fx, saved, path)
	return fx, path, saved
}

func TestRestoredIgnoredFileIsNotSeededOver(t *testing.T) {
	fx, path, saved := parkedEnv(t)
	req := fx.restoreSnapshotReq(saved)
	req.UseWorktreeInclude = true
	res := mustEnsure(t, req)
	assertRestored(t, res, saved, false)
	assertBody(t, filepath.Join(path, ".env"), "TOKEN=the run's own\n")
	assertBody(t, filepath.Join(path, "config", "local.json"), "{\"local\":true}\n")
	if slices.Contains(res.SeededNow, ".env") || !slices.Contains(skipsOf(res), ".env: "+seedSkipAlreadyExists) ||
		!slices.Contains(res.SeededNow, "config/local.json") {
		t.Fatalf("seeded %q, skipped %q", res.SeededNow, skipsOf(res))
	}
	assertRestored(t, mustEnsure(t, req), saved, true)
}

// A worktree an earlier ensure made and seeded: git calls it clean, and its `.env`
// is the root's own copy, so the saved one may take its place. Any other `.env`
// stays, and then nothing is restored.
func TestRestoreReplacesOnlyTheRootsCopyOfAnIgnoredFile(t *testing.T) {
	fx, path, saved := parkedEnv(t)
	mustEnsure(t, includeReq(fx, restoreTestBranch))
	wtWrite(t, filepath.Join(path, ".env"), "TOKEN=somebody else's\n")
	if got := rawStatus(t, path); got != "" {
		t.Fatalf("status = %q, so this test proves nothing", got)
	}
	assertNotApplied(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, snapshotRestoreNotClean)
	assertBody(t, filepath.Join(path, ".env"), "TOKEN=somebody else's\n")
	assertBody(t, filepath.Join(path, "config", "base.json"), "{}\n")

	wtWrite(t, filepath.Join(path, ".env"), "TOKEN="+includeTestSecret+"\n")
	on := failing(t, true, writesSavedFiles)
	_, err := ensureWorktree(context.Background(), fx.restoreSnapshotReq(saved))
	assertEnsureRule(t, err, ruleSnapshotRestoreFailed)
	assertBody(t, filepath.Join(path, ".env"), "TOKEN="+includeTestSecret+"\n")
	*on = false

	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
	assertBody(t, filepath.Join(path, ".env"), "TOKEN=the run's own\n")
	assertBody(t, filepath.Join(path, "config", "base.json"), "{\"run\":1}\n")
}

// A file this ensure restored is reported against the root's copy like any other,
// and never as missing.
func TestRestoredIgnoredFileIsReported(t *testing.T) {
	fx, _, saved := parkedEnv(t)
	req := fx.restoreSnapshotReq(saved)
	req.UseWorktreeInclude = true
	req.Seeded = []string{".env", "config/local.json"}
	want := []worktreeSeedReport{{File: ".env", State: "differs"}, {File: "config/local.json", State: "present"}}
	for _, already := range []bool{false, true} {
		res := mustEnsure(t, req)
		assertRestored(t, res, saved, already)
		if !slices.Equal(res.SeedReports, want) {
			t.Fatalf("seedReports = %+v, want %+v", res.SeedReports, want)
		}
	}
}

// A folder that ignores itself by a file no commit tracks: that file comes back
// with the saved one, or git would show the saved one, a secret, as new.
func TestRestoredIgnoredFileStaysIgnored(t *testing.T) {
	fx := includeFixture(t, ".env\n", ".env\n", nil)
	path := mustEnsure(t, fx.ensureReq(restoreTestBranch)).Path
	wtWrite(t, filepath.Join(path, "tools", ".gitignore"), "*\n")
	wtWrite(t, filepath.Join(path, "tools", "deep", "key"), "only here\n")
	if got := rawStatus(t, path); got != "" {
		t.Fatalf("status = %q, so this test proves nothing", got)
	}
	remove := fx.snapshotReq()
	remove.IncludeFiles = []string{"tools/deep/key"}
	saved := mustRemove(t, remove)
	assertSnapshotted(t, fx, saved, path)
	if want := []string{"tools/.gitignore", "tools/deep/key"}; !slices.Equal(saved.SnapshotPaths, want) {
		t.Fatalf("snapshotPaths = %q, want %q", saved.SnapshotPaths, want)
	}

	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
	assertBody(t, filepath.Join(path, "tools", "deep", "key"), "only here\n")
	if got := rawStatus(t, path); got != "" {
		t.Fatalf("status = %q, want the file ignored again", got)
	}
}

// The root checkout has a .gitignore of its own that takes a file out of what is ignored.
// Copied beside that file, which was put back, it would leave it in the open. So it goes
// out again and is reported, also when the app is ended in between.
func TestRestoredIgnoredFileStaysIgnoredBesideACopiedGitignore(t *testing.T) {
	patientRenames(t)
	const rules, secret, other = "config/.gitignore", "config/secret.env", "config/local.json"
	for name, tc := range map[string]struct {
		rules           string
		seeded, skipped []string
	}{
		"its rule is about the file":    {"!secret.env\n", []string{other}, []string{rules + ": not_ignored_in_worktree"}},
		"its rule is about another one": {"!public.txt\n", []string{rules, other}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			const ignored = "config/*\n"
			fx := includeFixture(t, ignored, ignored, map[string]string{rules: tc.rules, other: "{}\n"})
			since := time.Now()
			path := mustEnsure(t, fx.ensureReq(restoreTestBranch)).Path
			wtWrite(t, filepath.Join(path, filepath.FromSlash(secret)), "only here\n")
			wtWrite(t, filepath.Join(path, "new.txt"), "new\n")
			remove := fx.snapshotReq()
			remove.IncludeFiles = []string{secret}
			saved := mustRemove(t, remove)
			assertSnapshotted(t, fx, saved, path)

			for how, req := range map[string]worktreeEnsureRequest{"named": fx.restoreSnapshotReq(saved), "looked for": fx.sinceReq(since)} {
				for _, step := range []string{"", "restoring", "seeded"} {
					wt := resolvedReq(t, req)
					fx.takeWorktreeAway(t, wt)
					req.CopyUntracked = []string{rules, other}
					if step != "" {
						cutRestore(t, req, step)
					}
					res := mustEnsure(t, req)
					assertRestored(t, res, saved, false)
					assertBody(t, filepath.Join(path, filepath.FromSlash(secret)), "only here\n")
					if got := rawStatus(t, path); got != "?? new.txt\x00" {
						t.Errorf("%s, ended at %q: git add -A would commit %q", how, step, got)
					}
					if !slices.Equal(res.SeededNow, tc.seeded) || !slices.Equal(skipsOf(res), tc.skipped) {
						t.Errorf("%s, ended at %q: seeded %q, skipped %q, want %q and %q", how, step, res.SeededNow, skipsOf(res), tc.seeded, tc.skipped)
					}
					if said := slices.ContainsFunc(res.Notes, func(n string) bool { return strings.Contains(n, rules) && strings.Contains(n, secret) }); said != (tc.skipped != nil) {
						t.Errorf("%s, ended at %q: notes = %q", how, step, res.Notes)
					}
				}
			}
		})
	}
}

// git can read what it ignores from a file that core.excludesFile names inside the
// checkout. One that git ignores itself is in no commit, so it is saved and comes back
// with the file it is about.
func TestRestoredIgnoredFileStaysIgnoredByAnExcludesFile(t *testing.T) {
	for name, tc := range map[string]struct {
		excludes string
		files    map[string]string
		saved    []string
	}{
		"that ignores itself": {"local.ignore", map[string]string{"local.ignore": "secret.env\n/local.ignore\n"},
			[]string{"conf/secret.env", "local.ignore"}},
		"that another one ignores": {"tools/rules", map[string]string{"tools/rules": "secret.env\n", "tools/.gitignore": "*\n"},
			[]string{"conf/secret.env", "tools/.gitignore", "tools/rules"}},
		"that git shows": {"local.ignore", map[string]string{"local.ignore": "secret.env\n"},
			[]string{"conf/secret.env", "local.ignore"}},
	} {
		t.Run(name, func(t *testing.T) {
			fx := includeFixture(t, ".env\n", ".env\n", nil)
			wtMustGit(t, fx.MainRepo, "config", "core.excludesFile", tc.excludes)
			path := mustEnsure(t, fx.ensureReq(restoreTestBranch)).Path
			for file, body := range tc.files {
				wtWrite(t, filepath.Join(path, filepath.FromSlash(file)), body)
			}
			wtWrite(t, filepath.Join(path, "conf", "secret.env"), "only here\n")
			status := rawStatus(t, path)
			if strings.Contains(status, "secret") {
				t.Fatalf("status = %q, so this test proves nothing", status)
			}
			remove := fx.snapshotReq()
			remove.IncludeFiles = []string{"conf/secret.env"}
			saved := mustRemove(t, remove)
			assertSnapshotted(t, fx, saved, path)
			if !slices.Equal(saved.SnapshotPaths, tc.saved) {
				t.Fatalf("snapshotPaths = %q, want %q", saved.SnapshotPaths, tc.saved)
			}

			assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
			assertBody(t, filepath.Join(path, "conf", "secret.env"), "only here\n")
			if got := rawStatus(t, path); got != status {
				t.Fatalf("status = %q, want %q", got, status)
			}
		})
	}
}

// A file with the only rule that ignores a saved one, which cannot be saved itself: put
// back without it, the saved file would be in the open. The folder stays, and the answer
// says what to do. Where another rule ignores the file too, nothing keeps the folder.
func TestSnapshotKeepsAFolderWhoseIgnoreRulesCannotBeSaved(t *testing.T) {
	const secret, fullPath = "conf/secret.env", "<worktree>/local.ignore"
	large := "secret.env\n" + strings.Repeat("# a long list\n", maxSeedFileBytes/14+1)
	write := func(name, body string) func(t *testing.T, fx wtFixture, path string) {
		return func(t *testing.T, _ wtFixture, path string) {
			wtWrite(t, filepath.Join(path, filepath.FromSlash(name)), body)
		}
	}
	for _, tc := range []struct {
		name, committed, excludes string
		rules                     func(t *testing.T, fx wtFixture, path string)
		code, file                string // "" for a folder that goes
	}{
		{"an excludes file that is too large", "", "local.ignore", write("local.ignore", large+"/local.ignore\n"), keptCodeSnapshotTooLarge, "local.ignore"},
		{"a .gitignore that is too large", "", "", write("conf/.gitignore", large+".gitignore\n"), keptCodeSnapshotTooLarge, "conf/.gitignore"},
		{"an excludes file that is a link", "", "local.ignore", func(t *testing.T, fx wtFixture, path string) {
			target := filepath.Join(fx.Base, "rules")
			wtWrite(t, target, "secret.env\n/local.ignore\n")
			if err := os.Symlink(target, filepath.Join(path, "local.ignore")); err != nil {
				t.Skipf("no links here: %v", err)
			}
		}, keptCodeSnapshotFailed, "local.ignore"},
		{"an excludes file behind a linked folder", "", "tools/rules", func(t *testing.T, fx wtFixture, path string) {
			target := filepath.Join(fx.Base, "shared")
			wtWrite(t, filepath.Join(target, "rules"), "secret.env\n/tools\n")
			makeAbsDirLink(t, filepath.Join(path, "tools"), target)
		}, keptCodeSnapshotFailed, "tools/rules"},
		{"an excludes file by its full path", "", fullPath, write("local.ignore", "secret.env\n/local.ignore\n"), keptCodeSnapshotFailed, "local.ignore"},
		{"one by its full path that git shows", "", fullPath, write("local.ignore", "secret.env\n"), keptCodeSnapshotFailed, "local.ignore"},
		{"one that is too large, beside a committed rule", "secret.env\n", "local.ignore", write("local.ignore", large+"/local.ignore\n"), "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := includeFixture(t, ".env\n"+tc.committed, ".env\n"+tc.committed, nil)
			path := mustEnsure(t, fx.ensureReq(restoreTestBranch)).Path
			if tc.excludes != "" {
				wtMustGit(t, fx.MainRepo, "config", "core.excludesFile", strings.ReplaceAll(tc.excludes, "<worktree>", filepath.ToSlash(path)))
			}
			tc.rules(t, fx, path)
			wtWrite(t, filepath.Join(path, filepath.FromSlash(secret)), "only here\n")
			if got := rawStatus(t, path); strings.Contains(got, "secret") {
				t.Fatalf("status = %q, so this test proves nothing", got)
			}
			remove := fx.snapshotReq()
			remove.IncludeFiles = []string{secret}
			if tc.excludes == fullPath { // that it is saved does not help
				remove.IncludeFiles = append(remove.IncludeFiles, tc.file)
			}
			res := mustRemove(t, remove)
			if tc.code == "" {
				assertSnapshotted(t, fx, res, path)
				assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(res)), res, false)
				if got := rawStatus(t, path); got != "" {
					t.Fatalf("status = %q, want the file ignored", got)
				}
				return
			}
			assertSnapshotKept(t, fx, res, path, tc.code)
			if !strings.Contains(res.Detail, secret) || !strings.Contains(res.Detail, tc.file) || !strings.Contains(res.Detail, "Move the rule") {
				t.Fatalf("detail = %q, want both files named and what to do", res.Detail)
			}
			assertBody(t, filepath.Join(path, filepath.FromSlash(secret)), "only here\n")
		})
	}
}

// ─── with a branch reset ────────────────────────────────────────────────────

func TestRestoreAfterAResetThatMovedTheBranch(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, _, target := fx.regenerated(t)
	wtWrite(t, filepath.Join(path, "new.txt"), "new\n")
	saved := mustRemove(t, fx.snapshotReq())
	assertSnapshotted(t, fx, saved, path)

	req := fx.resetReq()
	req.RestoreSnapshotRef, req.RestoreSnapshotCommit = saved.SnapshotRef, saved.SnapshotCommit
	res := mustEnsure(t, req)
	assertNotApplied(t, res, saved, snapshotRestoreBranchMoved)
	if !res.BranchReset || res.Head != target || res.Dirty || rawStatus(t, path) != "" {
		t.Fatalf("res = %+v, want a clean worktree reset to %s", res, target)
	}
	if got := wtMustGit(t, fx.MainRepo, "rev-parse", "--verify", saved.SnapshotRef); got != saved.SnapshotCommit {
		t.Fatalf("the snapshot is at %s, want %s", got, saved.SnapshotCommit)
	}
}

// The commit a reset moves to may not ignore `.env`. A snapshot of the commit
// before is then not applied, so it brings nothing into the open; one of the new
// commit gives `.env` back as it was saved there, a file git shows.
func TestRestoreWithAResetToACommitThatIgnoresLess(t *testing.T) {
	fx, path, _, target := exposedFixture(t, "/keep.env\n/secrets/\n/config/local.json\n")
	wtWrite(t, filepath.Join(path, ".env"), "TOKEN=the run's own\n")
	remove := fx.snapshotReq()
	remove.UseWorktreeInclude = true
	before := mustRemove(t, remove)
	assertSnapshotted(t, fx, before, path)

	req := exposedReq(fx)
	req.RestoreSnapshotRef = before.SnapshotRef
	res := mustEnsure(t, req)
	assertNotApplied(t, res, before, snapshotRestoreBranchMoved)
	if res.Head != target || rawStatus(t, path) != "" {
		t.Fatalf("head %s, status %q, want %s with nothing in the open", res.Head, rawStatus(t, path), target)
	}
	assertAbsent(t, filepath.Join(path, ".env"))

	wtWrite(t, filepath.Join(path, ".env"), "TOKEN=the run's own\n")
	after := mustRemove(t, remove)
	assertSnapshotted(t, fx, after, path)
	req.RestoreSnapshotRef = after.SnapshotRef
	assertRestored(t, mustEnsure(t, req), after, false)
	assertBody(t, filepath.Join(path, ".env"), "TOKEN=the run's own\n")
	if got := rawStatus(t, path); got != "?? .env\x00" {
		t.Fatalf("status = %q", got)
	}
}

// Nothing to reset: the snapshot fits, and the ensure that repeats the request
// after a lost answer is not refused for the restored work.
func TestRestoreWithAResetThatMovesNothing(t *testing.T) {
	fx := newWorktreeFixture(t)
	path := mustEnsure(t, fx.fetchingReq(resetTestBranch)).Path
	commitIn(t, path, "pushed.txt")
	wtMustGit(t, path, "push", "origin", "HEAD")
	wtWrite(t, filepath.Join(path, "new.txt"), "new\n")
	saved := mustRemove(t, fx.snapshotReq())
	assertSnapshotted(t, fx, saved, path)

	req := fx.resetReq()
	req.RestoreSnapshotRef = saved.SnapshotRef
	for _, already := range []bool{false, true} {
		res := mustEnsure(t, req)
		assertRestored(t, res, saved, already)
		if !res.BranchSynced || res.BranchReset || rawStatus(t, path) != "?? new.txt\x00" {
			t.Fatalf("res = %+v, status %q", res, rawStatus(t, path))
		}
	}
}

// ─── a step that fails ──────────────────────────────────────────────────────

func TestRestoreThatFailsPutsTheFolderBack(t *testing.T) {
	fx, path, saved := parked(t, everyShapeFiles, nil, func(worktree string) { everyShape(t, worktree) })
	for _, tc := range []struct {
		name  string
		after bool
		fails func(args []string) bool
	}{
		{"before the files are written", false, writesSavedFiles},
		{"after the files are written", true, writesSavedFiles},
		{"when staging again", false, stagesAgain},
	} {
		for _, existing := range []bool{false, true} {
			name := tc.name + ", new worktree"
			if existing {
				name = tc.name + ", clean worktree"
			}
			t.Run(name, func(t *testing.T) {
				fx.freshWorktree(t, path)
				if !existing {
					wtMustGit(t, fx.MainRepo, "worktree", "remove", "--force", path)
				}
				on := failing(t, tc.after, tc.fails)
				_, err := ensureWorktree(context.Background(), fx.restoreSnapshotReq(saved))
				assertEnsureRule(t, err, ruleSnapshotRestoreFailed)
				if !strings.Contains(err.Error(), "broken on purpose") || strings.Contains(err.Error(), path) {
					t.Fatalf("err = %v, want git's reason and no path", err)
				}
				if !existing {
					assertAbsent(t, path) // as it was: what this ensure made is taken away again
				} else {
					if got := rawStatus(t, path); got != "" {
						t.Fatalf("status = %q, want the folder as it was", got)
					}
					for rel, body := range everyShapeFiles {
						if got, err := os.ReadFile(filepath.Join(path, filepath.FromSlash(rel))); err != nil ||
							strings.ReplaceAll(string(got), "\r\n", "\n") != body {
							t.Fatalf("%s = %q, %v", rel, got, err)
						}
					}
					assertAbsent(t, filepath.Join(path, "new"))
				}
				assertNoSnapshotLeftovers(t)

				*on = false
				assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
				assertBody(t, filepath.Join(path, "staged-edited.txt"), "edited after it was staged\n")
			})
		}
	}
}

// An older git answers 0 to a checkout-index that left a path out.
func TestRestoreChecksWhatGitSaysItWrote(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "a.txt"), "edited\n")
		wtWrite(t, filepath.Join(worktree, "new.txt"), "new\n")
	})
	for name, tc := range map[string]struct {
		run    bool
		status string
	}{
		"nothing is written":          {false, ""},
		"one path is somebody else's": {true, "?? new.txt\x00"},
	} {
		t.Run(name, func(t *testing.T) {
			fx.freshWorktree(t, path)
			if tc.run {
				onRestoreCreate(t, func(worktree string) { wtWrite(t, filepath.Join(worktree, "new.txt"), "theirs\n") })
			}
			stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
				if !writesSavedFiles(args) {
					return run()
				}
				if tc.run {
					_, _, _ = run()
				}
				return "", "", nil
			})
			_, err := ensureWorktree(context.Background(), fx.restoreSnapshotReq(saved))
			assertEnsureRule(t, err, ruleSnapshotRestoreFailed)
			assertBody(t, filepath.Join(path, "a.txt"), "a\n")
			if got := rawStatus(t, path); got != tc.status {
				t.Fatalf("status = %q, want %q", got, tc.status)
			}
		})
	}
}

// A new worktree whose restore fails is taken away again, and the next ensure makes
// and seeds it.
func TestRestoreThatFailsLeavesNoNewWorktree(t *testing.T) {
	fx, path, saved := parkedEnv(t)
	on := failing(t, false, writesSavedFiles)
	req := fx.restoreSnapshotReq(saved)
	req.UseWorktreeInclude = true
	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleSnapshotRestoreFailed)
	assertAbsent(t, path)
	*on = false
	assertRestored(t, mustEnsure(t, req), saved, false)
	assertBody(t, filepath.Join(path, ".env"), "TOKEN=the run's own\n")
	assertBody(t, filepath.Join(path, "config", "local.json"), "{\"local\":true}\n")
}

func TestRestoreNamesBothFailuresWhenTheFolderCannotGoBack(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n"}, nil, func(worktree string) { wtWrite(t, filepath.Join(worktree, "a.txt"), "b\n") })
	on := failing(t, false, func(args []string) bool { return slices.Contains(args, "checkout-index") })
	_, err := ensureWorktree(context.Background(), fx.restoreSnapshotReq(saved))
	if err == nil || worktreePolicyRuleOf(err) != "" || !strings.Contains(err.Error(), "could not be put back") ||
		!strings.Contains(err.Error(), "could not be written") || !strings.Contains(err.Error(), "a.txt: fatal: broken on purpose") {
		t.Fatalf("err = %v, want a command error with both failures", err)
	}
	if refs := snapshotRefsOf(t, fx); len(refs) != 1 {
		t.Fatalf("refs = %v, want the snapshot kept", refs)
	}
	// What is there is half of the saved work, so it stays, and the next ensure ends it.
	*on = false
	assertAbsent(t, filepath.Join(path, "a.txt"))
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
	assertBody(t, filepath.Join(path, "a.txt"), "b\n")
}

func TestRestoreStopsAtAHeldIndex(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "a.txt"), "b\n")
		wtMustGit(t, worktree, "add", "a.txt")
	})
	mustEnsure(t, fx.ensureReq(restoreTestBranch))
	lock := filepath.Join(wtMustGit(t, path, "rev-parse", "--absolute-git-dir"), "index.lock")
	onRestoreWrite(t, func(string) { t.Error("the restore went on to write") })
	// One that is there from the start is waited for (worktree_stale_lock.go). This git
	// takes it while the snapshot is read.
	stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
		if slices.Contains(args, "for-each-ref") {
			wtWrite(t, lock, "")
		}
		return run()
	})
	_, err := ensureWorktree(context.Background(), fx.restoreSnapshotReq(saved))
	assertEnsureRule(t, err, ruleSnapshotRestoreFailed)
	assertBody(t, filepath.Join(path, "a.txt"), "a\n")
}

func TestRestoreOutOfTimeIsACommandError(t *testing.T) {
	fx, path, saved := parked(t, nil, nil, func(worktree string) { wtWrite(t, filepath.Join(worktree, "new.txt"), "new\n") })
	stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
		if slices.Contains(args, "for-each-ref") {
			return "", "", &wtGitError{Args: args, TimedOut: true, Err: context.DeadlineExceeded}
		}
		return run()
	})
	_, err := ensureWorktree(context.Background(), fx.restoreSnapshotReq(saved))
	if err == nil || worktreePolicyRuleOf(err) != "" {
		t.Fatalf("err = %v, want a command error", err)
	}
	assertAbsent(t, path)
}

// Once it writes, the restore runs to its end although the caller stopped waiting, and
// the next ensure tells what it did.
func TestRestoreOutlivesACallerThatStoppedWaiting(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "a.txt"), "b\n")
		wtMustGit(t, worktree, "add", "a.txt")
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	onRestoreWrite(t, func(string) { cancel() })
	// Longer than the caller takes to stop waiting.
	onRestoreCreate(t, func(string) { time.Sleep(time.Second) })
	_, err := ensureWorktree(ctx, fx.restoreSnapshotReq(saved))
	assertEnsureRule(t, err, ruleStillInProgress)
	res := mustEnsure(t, fx.restoreSnapshotReq(saved))
	assertRestored(t, res, saved, false)
	if got := rawStatus(t, path); !res.Created || got != "M  a.txt\x00" {
		t.Fatalf("created %v, status = %q, want the whole snapshot", res.Created, got)
	}
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, true)
}

// ─── somebody writes at the same time ───────────────────────────────────────

func TestRestoreNeverTouchesWhatAppearsMeanwhile(t *testing.T) {
	files := map[string]string{"a.txt": "a\n", "gone.txt": "gone\n", "dir/x.txt": "x\n"}
	fx, path, saved := parked(t, files, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "a.txt"), "edited\n")
		wtWrite(t, filepath.Join(worktree, "new.txt"), "new\n")
		wtWrite(t, filepath.Join(worktree, "deep", "er", "new.txt"), "new\n")
		for _, rel := range []string{"gone.txt", "dir/x.txt"} {
			if err := os.Remove(filepath.Join(worktree, filepath.FromSlash(rel))); err != nil {
				t.Fatal(err)
			}
		}
	})
	replaceByFolder := func(t *testing.T, full string) {
		if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		wtWrite(t, filepath.Join(full, "theirs.txt"), "theirs\n")
	}
	for _, tc := range []struct {
		name   string
		when   func(*testing.T, func(string))
		act    func(t *testing.T, path string)
		theirs string // a file that must be there afterwards
		// also differs from HEAD afterwards, besides theirs
		status string
	}{
		{"a file the snapshot edits is edited", onRestoreWrite,
			func(t *testing.T, path string) { wtWrite(t, filepath.Join(path, "a.txt"), "theirs\n") }, "a.txt", " M a.txt\x00"},
		{"a file the snapshot deletes is edited", onRestoreWrite,
			func(t *testing.T, path string) { wtWrite(t, filepath.Join(path, "gone.txt"), "theirs\n") }, "gone.txt", " M gone.txt\x00"},
		{"a file the snapshot deletes is a folder now", onRestoreWrite,
			func(t *testing.T, path string) { replaceByFolder(t, filepath.Join(path, "gone.txt")) }, "gone.txt/theirs.txt", " D gone.txt\x00?? gone.txt/theirs.txt\x00"},
		{"a new file takes the place of a saved one", onRestoreWrite,
			func(t *testing.T, path string) { wtWrite(t, filepath.Join(path, "new.txt"), "theirs\n") }, "new.txt", "?? new.txt\x00"},
		{"a folder takes the place of a saved file", onRestoreWrite,
			func(t *testing.T, path string) { replaceByFolder(t, filepath.Join(path, "new.txt")) }, "new.txt/theirs.txt", "?? new.txt/theirs.txt\x00"},
		{"a file takes the place of a folder", onRestoreWrite,
			func(t *testing.T, path string) { wtWrite(t, filepath.Join(path, "deep"), "theirs\n") }, "deep", "?? deep\x00"},
		{"a file comes back after its old version went", onRestoreCreate,
			func(t *testing.T, path string) { wtWrite(t, filepath.Join(path, "a.txt"), "theirs\n") }, "a.txt", " M a.txt\x00"},
		{"another file appears in a new folder", onRestoreCreate,
			func(t *testing.T, path string) {
				wtWrite(t, filepath.Join(path, "deep", "er", "new.txt"), "not the saved one\n")
				wtWrite(t, filepath.Join(path, "deep", "theirs.txt"), "theirs\n")
			}, "deep/theirs.txt", "?? deep/er/new.txt\x00?? deep/theirs.txt\x00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx.freshWorktree(t, path)
			tc.when(t, func(worktree string) { tc.act(t, worktree) })
			_, err := ensureWorktree(context.Background(), fx.restoreSnapshotReq(saved))
			assertEnsureRule(t, err, ruleSnapshotRestoreFailed)
			assertBody(t, filepath.Join(path, filepath.FromSlash(tc.theirs)), "theirs\n")
			if got := rawStatus(t, path); got != tc.status {
				t.Fatalf("status = %q, want only their change %q", got, tc.status)
			}
		})
	}
}

// Something new beside the snapshot's files is nobody's business.
func TestRestoreGoesOnBesideANewFileElsewhere(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"dir/x.txt": "x\n"}, nil, func(worktree string) {
		if err := os.Remove(filepath.Join(worktree, "dir", "x.txt")); err != nil {
			t.Fatal(err)
		}
	})
	mustEnsure(t, fx.ensureReq(restoreTestBranch))
	onRestoreWrite(t, func(worktree string) { wtWrite(t, filepath.Join(worktree, "dir", "theirs.txt"), "theirs\n") })
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
	assertBody(t, filepath.Join(path, "dir", "theirs.txt"), "theirs\n")
	assertAbsent(t, filepath.Join(path, "dir", "x.txt"))
}

func TestRestoreNeverRemovesThroughALink(t *testing.T) {
	fx, _, saved := parked(t, map[string]string{"dir/x.txt": "x\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "dir", "x.txt"), "y\n")
	})
	mustEnsure(t, fx.ensureReq(restoreTestBranch))
	outside := filepath.Join(tempRootDir(t), "outside")
	onRestoreWrite(t, func(worktree string) {
		// The very file that was checked, now reached through a link.
		if err := os.Rename(filepath.Join(worktree, "dir"), outside); err != nil {
			t.Fatal(err)
		}
		makeAbsDirLink(t, filepath.Join(worktree, "dir"), outside)
	})
	_, err := ensureWorktree(context.Background(), fx.restoreSnapshotReq(saved))
	assertEnsureRule(t, err, ruleSnapshotRestoreFailed)
	if _, err := os.Lstat(filepath.Join(outside, "x.txt")); err != nil {
		t.Fatalf("a file outside the worktree was removed: %v", err)
	}
}

// git on Windows makes a file through a junction as if it were a folder.
func TestRestoreNeverCreatesThroughALinkThatAppears(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "a.txt"), "edited\n")
		wtWrite(t, filepath.Join(worktree, "deep", "er", "new.txt"), "new\n")
	})
	outside := filepath.Join(tempRootDir(t), "outside")
	wtWrite(t, filepath.Join(outside, "theirs.txt"), "theirs\n")
	onRestoreCreate(t, func(worktree string) { makeAbsDirLink(t, filepath.Join(worktree, "deep"), outside) })
	_, err := ensureWorktree(context.Background(), fx.restoreSnapshotReq(saved))
	assertEnsureRule(t, err, ruleSnapshotRestoreFailed)
	if got := treeOnDisk(t, outside); len(got) != 1 {
		t.Fatalf("outside the worktree = %q, want only their file", got)
	}
	assertBody(t, filepath.Join(path, "a.txt"), "a\n")
}

// Staging again replaces the whole index, so what somebody put there meanwhile
// stops it.
func TestRestoreNeverReplacesAnIndexSomebodyChanged(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "a.txt"), "edited\n")
		wtMustGit(t, worktree, "add", "a.txt")
	})
	t.Run("staged", func(t *testing.T) {
		fx.freshWorktree(t, path)
		onRestoreCreate(t, func(worktree string) {
			wtWrite(t, filepath.Join(worktree, "b.txt"), "only in the index\n")
			wtMustGit(t, worktree, "add", "b.txt")
			wtWrite(t, filepath.Join(worktree, "b.txt"), "later\n")
		})
		_, err := ensureWorktree(context.Background(), fx.restoreSnapshotReq(saved))
		assertEnsureRule(t, err, ruleSnapshotRestoreFailed)
		if got := wtMustGit(t, path, "show", ":b.txt"); got != "only in the index" {
			t.Fatalf("the staged version = %q", got)
		}
		if got := rawStatus(t, path); got != "MM b.txt\x00" {
			t.Fatalf("status = %q, want only their change", got)
		}
	})
	t.Run("committed", func(t *testing.T) {
		fx.freshWorktree(t, path)
		onRestoreCreate(t, func(worktree string) {
			wtWrite(t, filepath.Join(worktree, "theirs.txt"), "theirs\n")
			wtMustGit(t, worktree, "add", "theirs.txt")
			wtMustGit(t, worktree, "commit", "-q", "-m", "theirs")
		})
		_, err := ensureWorktree(context.Background(), fx.restoreSnapshotReq(saved))
		assertEnsureRule(t, err, ruleSnapshotRestoreFailed)
		if got := rawStatus(t, path); got != "" {
			t.Fatalf("status = %q, want the worktree clean at their commit", got)
		}
		assertNotApplied(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, snapshotRestoreBranchMoved)
	})
}

func TestRestoreKeepsOthersOut(t *testing.T) {
	fx, path, saved := parked(t, nil, nil, func(worktree string) { wtWrite(t, filepath.Join(worktree, "new.txt"), "new\n") })
	mustEnsure(t, fx.ensureReq(restoreTestBranch))
	discard := fx.discardReq(fx.wtPath("demo"), reviewOf(t, fx, fx.wtPath("demo")))
	ran := false
	onRestoreWrite(t, func(string) {
		if ran {
			t.Fatal("the second restore wrote too")
		}
		ran = true
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, err := ensureWorktree(ctx, fx.restoreSnapshotReq(saved)); worktreePolicyRuleOf(err) != ruleStillInProgress {
			t.Errorf("a second restore answered %v, want %s", err, ruleStillInProgress)
		}
		for what, req := range map[string]worktreeRemoveRequest{"removal": fx.snapshotReq(), "discard": discard} {
			if res, err := removeWorktree(context.Background(), req); err != nil || !res.Busy {
				t.Errorf("a %s answered %+v, %v, want busy", what, res, err)
			}
		}
	})
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
	if !ran {
		t.Fatal("the restore wrote nothing")
	}
	assertSnapshotted(t, fx, mustRemove(t, fx.snapshotReq()), path) // and both are let go of
}

// ─── beside what else changes a worktree or a snapshot ──────────────────────

// A merge or rebase that stopped keeps work of its own, also in a folder whose
// files are all as HEAD has them.
func TestRestoreLeavesAStoppedRebaseAlone(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "a.txt"), "edited\n")
	})
	mustEnsure(t, fx.ensureReq(restoreTestBranch))
	head := wtMustGit(t, path, "rev-parse", "HEAD")
	wtWrite(t, filepath.Join(path, "b.txt"), "the person's edit\n")
	if _, err := wtGit(context.Background(), path, "rebase", "--autostash", "--exec", "false", "HEAD~1"); err == nil {
		t.Fatal("fixture: the rebase should stop")
	}
	autostash := filepath.Join(adminDirOf(t, fx, path), "rebase-merge", "autostash")
	kept, err := os.ReadFile(autostash)
	if err != nil || rawStatus(t, path) != "" || wtMustGit(t, path, "rev-parse", "HEAD") != head {
		t.Fatalf("fixture: %v, status %q, want a clean folder at the same commit", err, rawStatus(t, path))
	}
	assertNotApplied(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, snapshotRestoreNotClean)
	if now, err := os.ReadFile(autostash); err != nil || string(now) != string(kept) || rawStatus(t, path) != "" {
		t.Fatalf("the stopped rebase changed: %v, status %q", err, rawStatus(t, path))
	}
	wtMustGit(t, path, "rebase", "--abort")
	assertBody(t, filepath.Join(path, "b.txt"), "the person's edit\n")
}

func TestRestoreOfASnapshotThatIsDeleted(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"a.txt": "a\n"}, nil, func(worktree string) {
		wtWrite(t, filepath.Join(worktree, "a.txt"), "staged\n")
		wtMustGit(t, worktree, "add", "a.txt")
		wtWrite(t, filepath.Join(worktree, "a.txt"), "edited\n")
	})
	del := func() {
		if got := mustSendSnapshotDelete(t, worktreeSnapshotDeleteRequest{Root: fx.Root, MainRepo: fx.MainRepo,
			Path: fx.wtPath("demo"), Ref: saved.SnapshotRef, Commit: saved.SnapshotCommit}); !got.Deleted {
			t.Errorf("the delete answered %+v", got)
		}
	}
	onRestoreCreate(t, func(string) { del() })
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
	if got := rawStatus(t, path); got != "MM a.txt\x00" {
		t.Fatalf("status = %q, want all of the snapshot", got)
	}

	assertNotApplied(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, snapshotRestoreRefMissing)
	if got := rawStatus(t, path); got != "MM a.txt\x00" {
		t.Fatalf("status = %q, want the work left alone", got)
	}
}

// A removal that holds the feature folder may be about to move it.
func TestRestoreWaitsForARemoval(t *testing.T) {
	fx, path, saved := parked(t, nil, nil, func(worktree string) { wtWrite(t, filepath.Join(worktree, "new.txt"), "new\n") })
	mustEnsure(t, fx.ensureReq(restoreTestBranch))
	release, hit, ok := fenceFeatureFolder(filepath.Dir(path))
	if !ok {
		t.Fatalf("fixture: %s holds the folder", hit)
	}
	_, err := ensureWorktree(context.Background(), fx.restoreSnapshotReq(saved))
	release()
	if err == nil || worktreePolicyRuleOf(err) != "" {
		t.Fatalf("err = %v, want a command error", err)
	}
	if got := rawStatus(t, path); got != "" {
		t.Fatalf("status = %q, want nothing written", got)
	}
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
}

// From its creation to the end of the ensure: a removal in between would find
// nothing to save in it.
func TestRestoreKeepsTheNewWorktreeFromARemoval(t *testing.T) {
	fx, _, saved := parkedEnv(t)
	asked := false
	onIncludeListing(t, func(args []string, run func() (string, error)) (string, error) {
		if !asked {
			asked = true
			if res, err := removeWorktree(context.Background(), fx.snapshotReq()); err != nil || !res.Busy {
				t.Errorf("a removal answered %+v, %v, want busy", res, err)
			}
		}
		return run()
	})
	req := fx.restoreSnapshotReq(saved)
	req.UseWorktreeInclude = true
	assertRestored(t, mustEnsure(t, req), saved, false)
	if !asked {
		t.Fatal("nothing was seeded")
	}
}

// Edits git's own status does not show are in the snapshot, and come back where
// git shows them.
func TestRestoreBringsBackEditsTheIndexHid(t *testing.T) {
	fx, path, saved := parked(t, map[string]string{"assumed.txt": "a\n", "skipped.txt": "b\n", "left-out.txt": "c\n"}, nil, func(worktree string) {
		wtMustGit(t, worktree, "update-index", "--assume-unchanged", "assumed.txt")
		wtMustGit(t, worktree, "update-index", "--skip-worktree", "skipped.txt", "left-out.txt")
		wtWrite(t, filepath.Join(worktree, "assumed.txt"), "edited\n")
		wtWrite(t, filepath.Join(worktree, "skipped.txt"), "edited\n")
		removeAll(t, worktree, "left-out.txt") // as a sparse checkout leaves it: no change
		wtWrite(t, filepath.Join(worktree, "seen.txt"), "new\n")
	})
	assertRestored(t, mustEnsure(t, fx.restoreSnapshotReq(saved)), saved, false)
	if got := rawStatus(t, path); got != " M assumed.txt\x00 M skipped.txt\x00?? seen.txt\x00" {
		t.Fatalf("status = %q", got)
	}
	assertBody(t, filepath.Join(path, "left-out.txt"), "c\n")
}

// ─── the wire ───────────────────────────────────────────────────────────────

func TestRestoreOnTheWire(t *testing.T) {
	var req worktreeEnsureRequest
	if err := decodeEnvSetupArgs([]string{`{"restoreSnapshotRef":"refs/x","restoreSnapshotCommit":"abc"}`}, &req); err != nil {
		t.Fatal(err)
	}
	if req.RestoreSnapshotRef != "refs/x" || req.RestoreSnapshotCommit != "abc" {
		t.Fatalf("req = %+v", req)
	}
	for _, tc := range []struct {
		res  worktreeSnapshotRestoreResult
		want string
	}{
		{worktreeSnapshotRestoreResult{Outcome: snapshotRestoreRestored, Ref: "r", Commit: "c", AlreadyRestored: true},
			`"snapshotRestore":{"outcome":"restored","ref":"r","commit":"c","alreadyRestored":true}`},
		{worktreeSnapshotRestoreResult{Outcome: snapshotRestoreNotApplied, Reason: snapshotRestoreRefMissing, Ref: "r"},
			`"snapshotRestore":{"outcome":"snapshot_not_applied","reason":"ref_missing","ref":"r"}`},
		{worktreeSnapshotRestoreResult{Outcome: snapshotRestoreNoneSaved}, `"snapshotRestore":{"outcome":"none_saved"}`},
	} {
		raw, err := json.Marshal(worktreeEnsureResult{SnapshotRestore: &tc.res})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), tc.want) {
			t.Fatalf("result = %s, want %s", raw, tc.want)
		}
	}
}

// Contract pin. Go cannot import shared-constants, so these literals are the Go
// half of WORKTREE_SNAPSHOT_RESTORE_OUTCOMES and
// WORKTREE_SNAPSHOT_NOT_APPLIED_REASONS. `not_reported` is the server's own.
func TestRestoreVocabularyContract(t *testing.T) {
	for got, want := range map[string]string{
		snapshotRestoreRestored:       "restored",
		snapshotRestoreNotApplied:     "snapshot_not_applied",
		snapshotRestoreNoneSaved:      "none_saved",
		snapshotRestoreBranchMoved:    "branch_moved",
		snapshotRestoreRefMissing:     "ref_missing",
		snapshotRestoreCommitMismatch: "commit_mismatch",
		snapshotRestoreNotClean:       "worktree_not_clean",
	} {
		if got != want {
			t.Errorf("word = %q, want %q", got, want)
		}
	}
}

func TestRestoreComparesContent(t *testing.T) {
	root := tempRootDir(t)
	wt := resolvedWorktreePath{Root: root, Abs: filepath.Join(root, "wt")}
	r := &snapshotRestore{wt: wt}
	want := filepath.Join(t.TempDir(), "want")
	wtWrite(t, want, "abcdef")
	for _, tc := range []struct {
		have, body    string
		whole, partly bool
	}{
		{"same", "abcdef", true, true},
		{"start", "abc", false, true},
		{"longer", "abcdefg", false, false},
		{"other", "abcxyz", false, false},
		{".", "", false, false},
		{"missing", "", false, false},
	} {
		if tc.body != "" {
			wtWrite(t, filepath.Join(wt.Abs, tc.have), tc.body)
		}
		if got := r.sameContent(want, tc.have, false); got != tc.whole {
			t.Errorf("%s: whole = %v", tc.have, got)
		}
		if got := r.sameContent(want, tc.have, true); got != tc.partly {
			t.Errorf("%s: partly = %v", tc.have, got)
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(want, filepath.Join(wt.Abs, "link")); err != nil {
			t.Fatal(err)
		}
		if r.sameContent(want, "link", false) {
			t.Error("a link to the file counts as the file")
		}
	}
}
