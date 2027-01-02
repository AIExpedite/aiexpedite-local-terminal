package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// The functions that stand for a command from the platform. What they run may not reach
// git without a repository that was looked at, in a test as in production.
var platformCommands = []string{"runWorktreeDeviceCommand", "ensureWorktree", "ensureCompanion", "listWorktrees",
	"removeWorktree", "evictWorktreeDeps", "deleteWorktreeSnapshot", "restoreRootCheckout",
	// and what the app does by itself
	"sweepTrashPointers", "reapWorktreeTrash",
	// and what goes on after an ensure has answered
	"(*worktreeTurn)"}

// allowDirectGitCalls lets a test call one worktree function on its own, without the
// context that a command gives it: git then finds its repository as it always does, and
// any repository may be used. Not below a platformCommand, where a git call that lost
// its context has to fail.
func allowDirectGitCalls() {
	gitCallWithoutRepository = func(dir string) error {
		if calledFrom(platformCommands) {
			return refuseGitWithoutRepository(dir)
		}
		return nil
	}
	repositoryWithoutGate = func(*gitRepository) error { return nil }
}

// calledFrom reports whether one of the package's functions named is on the stack.
func calledFrom(names []string) bool {
	pcs := make([]uintptr, 256)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		frame, more := frames.Next()
		// `path/of/the/package.function.func1`
		_, name, _ := strings.Cut(frame.Function[strings.LastIndex(frame.Function, "/")+1:], ".")
		name, _, _ = strings.Cut(name, ".")
		if slices.Contains(names, name) {
			return true
		}
		if !more {
			return false
		}
	}
}

// personsGit runs git as a person does, with nothing switched off: for what a test sets
// up, and to show that something planted in a repository does run.
func personsGit(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(cmd.Environ(), headlessEnvOverlay()...)
	cmd.WaitDelay = time.Second // a program that git started may hold the pipes
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		err = &wtGitError{Args: cmd.Args[1:], Stderr: stderr.String(), Err: err}
	}
	return stdout.String(), err
}

// personsGitSetting puts a setting in the person's own git configuration, as
// `git config --global` does, until the test ends. The suite has a home folder of its
// own (sandboxTestConfigDir).
func personsGitSetting(t *testing.T, key, value string) {
	t.Helper()
	before, err := personsGit(os.TempDir(), "config", "--global", "--get", key)
	wtMustGit(t, t.TempDir(), "config", "--global", key, value)
	t.Cleanup(func() {
		if err != nil { // it was not set
			_, _ = personsGit(os.TempDir(), "config", "--global", "--unset-all", key)
			return
		}
		_, _ = personsGit(os.TempDir(), "config", "--global", key, strings.TrimSpace(before))
	})
}

// inRepository is a context whose git calls work on the repository at checkout, as a
// command from the platform makes one.
func inRepository(t *testing.T, ctx context.Context, checkout string) context.Context {
	t.Helper()
	repo, err := openGitRepository(ctx, checkout)
	if err != nil {
		t.Fatal(err)
	}
	return withGitRepository(ctx, repo)
}

// A name that git takes is taken, whatever letters it has, and one that it refuses, or
// would read as an option, is not.
func TestGitNames(t *testing.T) {
	for _, name := range []string{"main", "feature/x", "fix/#123", "user@host/topic", "a+b", "żółw", "a.b", "a-b", "release/1.0", "x/-y"} {
		if _, err := personsGit(t.TempDir(), "check-ref-format", "refs/heads/"+name); err != nil {
			t.Fatalf("git refuses the sample %q: %v", name, err)
		}
		if !isGitName(name) {
			t.Errorf("%q is refused, and git takes it", name)
		}
	}
	for _, name := range []string{"@", ".a", "a/.b", "a..b", "a b", "a~1", "a^", "a:b", "a?", "a*", "a[", `a\b`, "a/", "/a", "a//b",
		"a.", "a.lock", "a.lock/b", "a@{1}", "a\tb", "a\x7f"} {
		if _, err := personsGit(t.TempDir(), "check-ref-format", "refs/heads/"+name); err == nil && name != "@" {
			t.Fatalf("git takes the sample %q", name)
		}
		if isGitName(name) {
			t.Errorf("%q is taken, and git refuses it", name)
		}
	}
	for _, option := range []string{"-x", "--upload-pack=calc", "--exec=x"} {
		if isGitName(option) {
			t.Errorf("%q is taken, and git would read an option", option)
		}
	}
}

// Which repository git works on is decided here, from what the main repository says: a
// `.git` among the files of a worktree only says which of its folders to look at.
func TestWhichRepositoryGitWorksOn(t *testing.T) {
	ctx := context.Background()
	sw := newSubmoduleWorktree(t, "feature/where")
	repo, err := openGitRepository(ctx, sw.fx.MainRepo)
	if err != nil {
		t.Fatal(err)
	}
	record, err := wtAdminDir(ctx, sw.fx.MainRepo, sw.path)
	if err != nil {
		t.Fatal(err)
	}
	other := sw.fx.ensureDetachedCompanion(t, "feature/where")
	otherRecord, err := wtAdminDir(ctx, sw.fx.MainRepo, other)
	if err != nil {
		t.Fatal(err)
	}
	subRepo, elsewhere := filepath.Join(record, "modules", "sub"), tempRootDir(t)
	wtMustGit(t, elsewhere, "init", "-q")
	alias := filepath.Join(tempRootDir(t), "alias")
	makeAbsDirLink(t, alias, sw.fx.MainRepo)
	pointTo := func(dir, gitDir string) func(*testing.T) {
		return func(t *testing.T) { pointGitAt(t, dir, gitDir) }
	}
	linkTo := func(dir, gitDir string) func(*testing.T) {
		return func(t *testing.T) {
			if err := os.Remove(filepath.Join(dir, ".git")); err != nil {
				t.Fatal(err)
			}
			makeAbsDirLink(t, filepath.Join(dir, ".git"), gitDir)
		}
	}

	for name, tc := range map[string]struct {
		dir    string
		change func(t *testing.T) // of the `.git` in dir, which is put back
		named  string             // by --git-dir
		// gitDir is where git is sent, "" for a refusal.
		gitDir string
	}{
		"the main checkout":                         {dir: sw.fx.MainRepo, gitDir: repo.shared},
		"the same through a link":                   {dir: alias, gitDir: repo.shared},
		"a worktree":                                {dir: sw.path, gitDir: record},
		"a worktree whose .git is a link":           {dir: sw.path, change: linkTo(sw.path, record), gitDir: record},
		"its submodule":                             {dir: sw.sub, gitDir: subRepo},
		"a submodule whose .git is a link":          {dir: sw.sub, change: linkTo(sw.sub, subRepo), gitDir: subRepo},
		"a folder of the repository, named":         {dir: sw.sub, named: subRepo, gitDir: subRepo},
		"another repository, named":                 {dir: sw.path, named: filepath.Join(elsewhere, ".git")},
		"a worktree that names another repository":  {dir: sw.path, change: pointTo(sw.path, filepath.Join(elsewhere, ".git"))},
		"a worktree with a link to another one":     {dir: sw.path, change: linkTo(sw.path, filepath.Join(elsewhere, ".git"))},
		"a worktree that names the main repository": {dir: sw.path, change: pointTo(sw.path, repo.shared)},
		"a worktree that names its submodule's":     {dir: sw.path, change: pointTo(sw.path, subRepo)},
		"a submodule that names the worktree's":     {dir: sw.sub, change: pointTo(sw.sub, record)},
		"a worktree that names another's record, which agrees": {dir: sw.path, change: func(t *testing.T) {
			wtWrite(t, filepath.Join(otherRecord, "config"), "[core]\n\tworktree = "+filepath.ToSlash(sw.path)+"\n")
			pointGitAt(t, sw.path, otherRecord)
		}},
		"a submodule that says it shares with another": {dir: sw.sub, change: func(t *testing.T) {
			wtWrite(t, filepath.Join(subRepo, "commondir"), filepath.ToSlash(filepath.Join(elsewhere, ".git"))+"\n")
			t.Cleanup(func() { _ = os.Remove(filepath.Join(subRepo, "commondir")) })
		}},
		"a repository of its own": {dir: elsewhere},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.change != nil {
				pointer := filepath.Join(tc.dir, ".git")
				was, err := os.ReadFile(pointer)
				if err != nil {
					t.Fatal(err)
				}
				// Registered first, so it runs after the change has cleaned up after itself.
				t.Cleanup(func() {
					_ = os.Remove(pointer)
					if err := os.WriteFile(pointer, was, 0o644); err != nil {
						t.Fatal(err)
					}
				})
				tc.change(t)
			}
			place, err := repo.placeOf(tc.dir, nil, splitGitArgs(nil))
			if tc.named != "" {
				place, err = repo.placeOf(tc.dir, nil, splitGitArgs([]string{"--git-dir=" + tc.named, "status"}))
			}
			if tc.gitDir == "" {
				if !errors.Is(err, errForeignGitDir) {
					t.Errorf("place = %+v, %v; want a refusal", place, err)
				}
				return
			}
			if err != nil || !sameFolder(place.gitDir, tc.gitDir) {
				t.Errorf("place = %+v, %v; want %s", place, err, tc.gitDir)
			}
			if inWorktree := tc.gitDir != subRepo; inWorktree != sameFolder(place.shared, repo.shared) {
				t.Errorf("it shares with %s", place.shared)
			}
			if tc.named == "" && !sameFolder(place.workTree, tc.dir) {
				t.Errorf("its files are at %s, want %s", place.workTree, tc.dir)
			}
		})
	}

	// Another folder in the place of the one that was looked at is not that one, whatever
	// repository it belongs to.
	named, err := openGitRepository(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	pointer, err := os.ReadFile(filepath.Join(other, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	mustRename(t, other, other+"-moved")
	wtWrite(t, filepath.Join(other, ".git"), string(pointer))
	if place, err := named.placeOf(other, nil, splitGitArgs(nil)); err == nil {
		t.Errorf("with the checkout replaced, git is sent to %+v", place)
	}

	// The same for the one that holds the commits.
	moved := repo.shared + "-moved"
	if err := os.Rename(repo.shared, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(repo.shared, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{sw.fx.MainRepo, sw.path} {
		if place, err := repo.placeOf(dir, nil, splitGitArgs(nil)); err == nil {
			t.Errorf("with the repository replaced, git is sent to %+v", place)
		}
	}
}

// A call that lost the context of its command would have git look for a repository by
// itself. It is not made.
func TestGitIsNotRunWhereNobodyLooked(t *testing.T) {
	fx := newWorktreeFixture(t)
	was := gitCallWithoutRepository
	gitCallWithoutRepository = refuseGitWithoutRepository
	t.Cleanup(func() { gitCallWithoutRepository = was })
	if out, err := wtGit(context.Background(), fx.MainRepo, "rev-parse", "HEAD"); err == nil {
		t.Errorf("git answered %q", out)
	}
	if out, err := wtGit(inRepository(t, context.Background(), fx.MainRepo), fx.MainRepo, "rev-parse", "HEAD"); err != nil || out == "" {
		t.Errorf("in a repository that was looked at: %q, %v", out, err)
	}
}

// The app can be started from a shell, or a git hook, that has a repository of its own
// in the environment. Its commands are about the one they name.
func TestTheAppsOwnEnvironmentNamesNoRepository(t *testing.T) {
	ctx := context.Background()
	fx := newWorktreeFixture(t)
	other := tempRootDir(t)
	wtMustGit(t, other, "init", "-q")
	wtConfigRepo(t, other)
	wtWrite(t, filepath.Join(other, "other.txt"), "other\n")
	wtMustGit(t, other, "add", "-A")
	wtMustGit(t, other, "commit", "-q", "-m", "other")
	gitDir := filepath.Join(other, ".git")
	elsewhere := map[string]string{"GIT_DIR": gitDir, "GIT_COMMON_DIR": gitDir, "GIT_WORK_TREE": other,
		"GIT_INDEX_FILE": filepath.Join(gitDir, "index"), "GIT_OBJECT_DIRECTORY": filepath.Join(gitDir, "objects")}
	for name, value := range elsewhere {
		t.Setenv(name, value)
	}
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/x"))
	if err != nil || !created.Created {
		t.Fatalf("ensure = %+v, %v", created, err)
	}
	listed, err := listWorktrees(ctx, fx.listReq())
	if err != nil || len(listed.Errors) != 0 || len(listed.Worktrees) != 1 || listed.Worktrees[0].Dirty || listed.Worktrees[0].Error != "" {
		t.Errorf("listed = %+v, %v; want one clean worktree", listed, err)
	}
	for name := range elsewhere {
		if err := os.Unsetenv(name); err != nil { // t.Setenv puts back what was there
			t.Fatal(err)
		}
	}
	if out := wtMustGit(t, other, "status", "--porcelain"); out != "" {
		t.Errorf("the other repository was changed: %s", out)
	}
	if out := wtMustGit(t, other, "for-each-ref", "--format=%(refname)"); strings.Contains(out, "feature/x") {
		t.Errorf("the other repository has the branch: %s", out)
	}
}
