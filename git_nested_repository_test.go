package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A worktree can hold a repository of its own that somebody made there. git is asked what
// it has before the worktree goes, and its settings are its maker's
// (git_nested_repository.go).

// assertNoLookLeft checks that no copy of a repository's names stays behind.
func assertNoLookLeft(t *testing.T) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(GetConfigDir(), "repository-look-*"))
	if err != nil || len(left) != 0 {
		t.Errorf("left behind: %v, %v", left, err)
	}
}

// settingsFile is for `git config`, in the repository whose git folder is gitDir.
func settingsFile(t *testing.T, gitDir, key, value string) {
	t.Helper()
	wtMustGit(t, gitDir, "config", "--file", filepath.Join(gitDir, "config"), key, value)
}

// The repository is pushed, so its worktree is reviewed, moved and deleted. git reads it
// three times on the way, and none of what it names runs.
func TestADiscardRunsNothingOfARepositoryInTheWorktree(t *testing.T) {
	fx, created := busyFixture(t, "feature/nested-programs")
	nested := filepath.Join(created.Path, "nested")
	gitDir := filepath.Join(nested, ".git")
	// A bare one in it, so that git is asked for a status too.
	bareRepository(t, filepath.Join(nested, "fixture.git"), false)
	ownRepository(t, nested, true)

	planted := map[string]plantedProgram{}
	for name, plant := range map[string]func(p plantedProgram){
		"a filter":       func(p plantedProgram) { plantFilter(t, gitDir, p) },
		"a file watcher": func(p plantedProgram) { settingsFile(t, gitDir, "core.fsmonitor", p.script) },
		"a hook": func(p plantedProgram) {
			script, err := os.ReadFile(p.script)
			mustDo(t, err)
			hook := filepath.Join(gitDir, "hooks", "post-index-change")
			wtWrite(t, hook, string(script))
			mustDo(t, os.Chmod(hook, 0o755))
		},
	} {
		p := newPlantedProgram(t)
		plant(p)
		touchFiles(t, nested)
		p.mustRun(t, nested, "status")
		planted[name] = p
	}
	for _, p := range planted {
		_ = os.Remove(p.mark) // from another one's premise
	}
	nothingRan := func(when string) {
		t.Helper()
		for name, p := range planted {
			if p.ran() {
				t.Fatalf("%s: %s of the repository ran", when, name)
			}
		}
		assertNoLookLeft(t)
	}

	touchFiles(t, nested)
	report := reviewOf(t, fx, fx.wtPath("demo"))
	nothingRan("the review")
	if report.KeptCode != "" {
		t.Fatalf("report = %+v, want no code: everything is pushed", report)
	}
	onTrashRename(t, func(entry string) {
		nothingRan("before the move")
		touchFiles(t, filepath.Join(entry, "nested"))
	})
	res := mustRemove(t, fx.discardReq(fx.wtPath("demo"), report))
	nothingRan("after the move")
	assertDiscarded(t, fx, res, created.Path, checkUncommittedDiscarded)
}

// git fetches what a partial clone misses by itself, from wherever that clone says.
func TestNothingIsFetchedForARepositoryInTheWorktree(t *testing.T) {
	fx, created := busyFixture(t, "feature/nested-partial")
	nested := filepath.Join(created.Path, "nested")
	gitDir := filepath.Join(nested, ".git")
	ownRepository(t, nested, true)
	wtMustGit(t, nested, "remote", "add", "origin", filepath.ToSlash(fx.Remote))
	planted := newPlantedProgram(t)
	settingsFile(t, gitDir, "core.repositoryFormatVersion", "1")
	settingsFile(t, gitDir, "extensions.partialClone", "--upload-pack="+planted.script)
	wtWrite(t, filepath.Join(gitDir, "refs", "heads", "missing"), strings.Repeat("1", 40)+"\n")
	planted.mustRun(t, nested, "rev-list", "-n", "1", "missing")

	report := reviewOf(t, fx, fx.wtPath("demo"))
	planted.assertNotRun(t)
	if report.KeptCode != keptCodeNestedRepository {
		t.Errorf("report = %+v, want it kept: one of its branches cannot be read", report)
	}
	assertNoLookLeft(t)
}

// Every place a repository can keep the name of a commit in: with one commit that only
// it has the folder is kept for that commit, and once it is pushed the folder can go.
func TestEveryKindOfRepositoryInAWorktreeIsRead(t *testing.T) {
	fx, created := busyFixture(t, "feature/nested-kinds")
	adminDir := adminDirOf(t, fx, created.Path)
	// pushed is a repository at dir with one commit, which a remote has. It is made only
	// once: git 2.56 forgets that a repository has tables when it is made again.
	pushed := func(t *testing.T, dir string, kind ...string) {
		t.Helper()
		mustDo(t, os.MkdirAll(dir, 0o755))
		if out, err := personsGit(dir, append([]string{"init", "-q"}, kind...)...); err != nil {
			t.Skipf("this git makes no such repository: %s", out)
		}
		commitOwnFile(t, dir, true)
	}
	onlyHere := func(t *testing.T, dir string) (commit string) {
		t.Helper()
		wtMustGit(t, dir, "commit", "-q", "--allow-empty", "-m", "only here")
		return wtMustGit(t, dir, "rev-parse", "HEAD")
	}
	// inAWorktreeOfIt makes the commit in a worktree of the repository at dir, where no
	// branch has it.
	inAWorktreeOfIt := func(t *testing.T, dir string) string {
		t.Helper()
		side := filepath.Join(tempRootDir(t), "side")
		wtMustGit(t, dir, "worktree", "add", "-q", "--detach", side)
		return onlyHere(t, side)
	}
	for name, setup := range map[string]func(t *testing.T, dir string) (commit string){
		"with a file for each branch": func(t *testing.T, dir string) string {
			pushed(t, dir)
			return onlyHere(t, dir)
		},
		"with its branches in one file": func(t *testing.T, dir string) string {
			pushed(t, dir)
			wtMustGit(t, dir, "checkout", "-q", "-b", "side")
			commit := onlyHere(t, dir)
			wtMustGit(t, dir, "checkout", "-q", "-")
			wtMustGit(t, dir, "pack-refs", "--all", "--prune")
			return commit
		},
		"with its branches in tables": func(t *testing.T, dir string) string {
			pushed(t, dir, "--ref-format=reftable")
			return onlyHere(t, dir)
		},
		"with sha256 names": func(t *testing.T, dir string) string {
			pushed(t, dir, "--object-format=sha256")
			return onlyHere(t, dir)
		},
		"with no start of its history": func(t *testing.T, dir string) string {
			from := tempRootDir(t)
			pushed(t, from)
			onlyHere(t, from)
			wtMustGit(t, from, "clone", "-q", "--depth=1", "file://"+filepath.ToSlash(from), dir)
			wtMustGit(t, dir, "remote", "remove", "origin") // and with it the remote's branches
			return wtMustGit(t, dir, "rev-parse", "HEAD")
		},
		"in a worktree of it": func(t *testing.T, dir string) string {
			pushed(t, dir)
			return inAWorktreeOfIt(t, dir)
		},
		"in a worktree of it, with its branches in tables": func(t *testing.T, dir string) string {
			pushed(t, dir, "--ref-format=reftable")
			return inAWorktreeOfIt(t, dir)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(created.Path, "nested")
			t.Cleanup(func() { mustDo(t, os.RemoveAll(dir)) })
			commit := setup(t, dir)
			why, err := wtNestedWork(context.Background(), created.Path, adminDir)
			if want := "with a commit that only it holds (" + shortCommit(commit) + ")"; err != nil || !strings.Contains(why, want) {
				t.Errorf("says %q, %v; want %q", why, err, want)
			}
			wtMustGit(t, dir, "update-ref", "refs/remotes/origin/pushed", commit)
			if why, err := wtNestedWork(context.Background(), created.Path, adminDir); err != nil || why != "" {
				t.Errorf("says %q, %v; want nothing, for everything is pushed", why, err)
			}
			assertNoLookLeft(t)
		})
	}
}

// How git stores the files of a checkout is that checkout's own affair: without its
// settings a file that did not change would read as changed.
func TestARepositoryInAWorktreeStoresItsFilesItsOwnWay(t *testing.T) {
	fx, created := busyFixture(t, "feature/nested-lines")
	nested := filepath.Join(created.Path, "nested")
	// The commit in the fixture is on no remote, and need not be: its files are committed.
	fixture := filepath.Join(nested, "testdata", "repo.git")
	bareRepository(t, fixture, false)
	wtWrite(t, filepath.Join(fixture, "description"), "a fixture\r\n")
	wtMustGit(t, nested, "init", "-q")
	settingsFile(t, filepath.Join(nested, ".git"), "core.autocrlf", "true")
	commitOwnFile(t, nested, true)
	touchFiles(t, nested)
	if out := wtMustGit(t, nested, "--no-optional-locks", "status", "--porcelain"); out != "" {
		t.Fatalf("premise: git lists %q", out)
	}
	if why, err := wtNestedWork(context.Background(), created.Path, adminDirOf(t, fx, created.Path)); err != nil || why != "" {
		t.Errorf("says %q, %v; want nothing", why, err)
	}
}

// What cannot be copied as it is keeps the folder, and so does what git might read
// another way than this app does.
func TestARepositoryThatCannotBeCopiedIsAnError(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		change func(t *testing.T, gitDir string)
		want   string
	}{
		"a kind of a later git": {func(t *testing.T, gitDir string) {
			settingsFile(t, gitDir, "core.repositoryFormatVersion", "1")
			settingsFile(t, gitDir, "extensions.fromLater", "true")
		}, "(extensions.fromlater)"},
		"a later format": {func(t *testing.T, gitDir string) {
			settingsFile(t, gitDir, "core.repositoryFormatVersion", "2")
		}, "(core.repositoryformatversion)"},
		"branches of an unknown kind": {func(t *testing.T, gitDir string) {
			settingsFile(t, gitDir, "extensions.refStorage", "other")
		}, "(extensions.refstorage)"},
		"settings git cannot read": {func(t *testing.T, gitDir string) {
			wtWrite(t, filepath.Join(gitDir, "config"), "[core\n")
		}, "its-settings"},
		"a folder of branches that is elsewhere": {func(t *testing.T, gitDir string) {
			elsewhere := tempRootDir(t)
			wtWrite(t, filepath.Join(elsewhere, "side"), strings.Repeat("1", 40)+"\n")
			makeAbsDirLink(t, filepath.Join(gitDir, "refs", "heads", "linked"), elsewhere)
		}, errStrictLink.Error()},
		"no branches at all": {func(t *testing.T, gitDir string) {
			mustDo(t, os.RemoveAll(filepath.Join(gitDir, "refs")))
		}, ""},
		"no HEAD": {func(t *testing.T, gitDir string) {
			mustDo(t, os.Remove(filepath.Join(gitDir, "HEAD")))
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			dir := tempRootDir(t)
			ownRepository(t, dir, true)
			gitDir := filepath.Join(dir, ".git")
			tc.change(t, gitDir)
			_, _, err := nestedRepository(ctx, gitDir, gitDir)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want one with %q", err, tc.want)
			}
			assertNoLookLeft(t)
		})
	}
	t.Run("a git folder of another repository's worktree", func(t *testing.T) {
		dir := tempRootDir(t)
		ownRepository(t, dir, true)
		if _, _, err := nestedRepository(ctx, filepath.Join(dir, ".git", "refs"), filepath.Join(dir, ".git")); err == nil {
			t.Error("a folder that is no record of a worktree was taken for one")
		}
		assertNoLookLeft(t)
	})
}

// A copy that misses a name would say that the repository has less than it has.
func TestWhatGoesAwayDuringTheCopyIsAnError(t *testing.T) {
	from, to := openTestFolder(t), openTestFolder(t)
	names := &nameCopy{ctx: context.Background(), files: maxLookFiles, bytes: maxLookBytes}
	if err := ifThere(from, "packed-refs", to, names.file); err != nil {
		t.Errorf("err = %v, want none for what was never there", err)
	}
	wtWrite(t, from.at("packed-refs"), "a branch\n")
	err := ifThere(from, "packed-refs", to, func(from *strictDir, name string, to *strictDir) error {
		mustDo(t, os.Remove(from.at(name)))
		return names.file(from, name, to)
	})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v, want that it is not there", err)
	}
}

func TestACopyOfNamesHasBounds(t *testing.T) {
	from := openTestFolder(t)
	wtWrite(t, from.at("refs/heads/one"), "0123456789")
	wtWrite(t, from.at("refs/heads/two"), "0123456789")
	deep := "refs"
	for range maxLookDepth {
		deep += "/d"
	}
	for name, tc := range map[string]struct {
		names nameCopy
		deep  string
		kept  bool
	}{
		"enough of both":    {names: nameCopy{files: 2, bytes: 20}},
		"one file too few":  {names: nameCopy{files: 1, bytes: 20}, kept: true},
		"one byte too few":  {names: nameCopy{files: 2, bytes: 19}, kept: true},
		"too deep":          {names: nameCopy{files: 9, bytes: 99}, deep: deep, kept: true},
		"as deep as it can": {names: nameCopy{files: 9, bytes: 99}, deep: strings.TrimSuffix(deep, "/d")},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.deep != "" {
				mustDo(t, os.MkdirAll(from.at(tc.deep), 0o755))
				t.Cleanup(func() { mustDo(t, os.RemoveAll(from.at("refs/d"))) })
			}
			tc.names.ctx = context.Background()
			if err := tc.names.folder(from, "refs", openTestFolder(t)); (err != nil) != tc.kept {
				t.Errorf("err = %v, want one: %v", err, tc.kept)
			}
		})
	}
	ended, end := context.WithCancel(context.Background())
	end()
	if err := (&nameCopy{ctx: ended, files: 9, bytes: 99}).folder(from, "refs", openTestFolder(t)); !wtGitTimedOut(err) {
		t.Errorf("err = %v, want that the time ran out", err)
	}
}

func openTestFolder(t *testing.T) *strictDir {
	t.Helper()
	d, err := openStrictBase(tempRootDir(t))
	mustDo(t, err)
	t.Cleanup(d.Close)
	return d
}
