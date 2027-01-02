package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// Tests for what git cannot open and only warns about (git_unopened.go): real folders
// that real git leaves out of a status.

// closedNames are names whose folder git cannot open: on Windows one that it reads another
// way, and one that it keeps for itself. Elsewhere it is a folder that nobody may read.
func closedNames() []string {
	if runtime.GOOS == "windows" {
		return []string{"closed.", "aux"}
	}
	return []string{"closed"}
}

// closedToGit makes a folder with one file in it below parent, which git cannot open, and
// returns its name and a reader of the file.
func closedToGit(t *testing.T, parent string) (name string, contents func(parent string) string) {
	t.Helper()
	return closedNames()[0], closedToGitAs(t, parent, closedNames()[0])
}

func closedToGitAs(t *testing.T, parent, name string) (contents func(parent string) string) {
	t.Helper()
	prefix := `\\?\`
	if runtime.GOOS != "windows" {
		if os.Geteuid() == 0 {
			t.Skip("nothing is closed to root")
		}
		prefix = ""
	}
	at := func(parent string) string { return prefix + filepath.Join(parent, name) }
	mustDo(t, os.MkdirAll(parent, 0o755))
	mustDo(t, os.Mkdir(at(parent), 0o755))
	mustDo(t, os.WriteFile(at(parent)+string(filepath.Separator)+"only-copy.txt", []byte("only here\n"), 0o644))
	if prefix == "" {
		mustDo(t, os.Chmod(at(parent), 0))
	}
	return func(parent string) string {
		t.Helper()
		if prefix == "" {
			mustDo(t, os.Chmod(at(parent), 0o755))
			defer func() { _ = os.Chmod(at(parent), 0) }()
		}
		raw, err := os.ReadFile(at(parent) + string(filepath.Separator) + "only-copy.txt")
		if err != nil {
			return err.Error()
		}
		return string(raw)
	}
}

// cleanClosedFolders removes root's worktrees and trash when the test ends, with what
// closedToGit made, which a plain removal cannot take.
func cleanClosedFolders(t *testing.T, root string) {
	t.Helper()
	t.Cleanup(func() {
		aixwt := filepath.Join(root, worktreeRootSegment)
		_ = filepath.WalkDir(aixwt, func(path string, d fs.DirEntry, err error) error {
			if d != nil && d.IsDir() && slices.Contains(closedNames(), d.Name()) {
				_ = os.Chmod(path, 0o755)
			}
			return nil
		})
		_, _ = linkSafeRemoveAll(aixwt)
	})
}

func assertNamesUnopened(t *testing.T, text, folder string) {
	t.Helper()
	if !strings.Contains(text, "git could not open "+folder+",") {
		t.Errorf("%q does not name %s", text, folder)
	}
}

// git's status of this worktree is empty, and the folder in it holds the only copy of a
// file: no removal takes it, until its owner says so.
func TestRemovalKeepsAFolderThatGitCannotOpen(t *testing.T) {
	for _, name := range closedNames() {
		t.Run(name, func(t *testing.T) {
			fx, created := busyFixture(t, "feature/closed")
			cleanClosedFolders(t, fx.Root)
			contents := closedToGitAs(t, created.Path, name)
			if status := wtMustGit(t, created.Path, "status", "--porcelain", "--untracked-files=all"); status != "" {
				t.Fatalf("fixture: git shows %q", status)
			}

			for what, req := range map[string]worktreeRemoveRequest{"clean": fx.removeReq(fx.wtPath("demo")), "snapshot": fx.snapshotReq()} {
				res := mustRemove(t, req)
				assertKept(t, res, keptReasonStateUnreadable, "", created.Path)
				assertNamesUnopened(t, res.Detail, name)
				if !strings.HasSuffix(res.Detail, "Rename it, or give yourself access to it, and choose Check again. Or review the worktree and discard it.") {
					t.Errorf("%s: %q does not say what to do", what, res.Detail)
				}
			}
			if got := contents(created.Path); got != "only here\n" {
				t.Fatalf("the file reads %q", got)
			}

			report := reviewOf(t, fx, fx.wtPath("demo"))
			assertNamesUnopened(t, report.StatusError, name)
			if report.KeptReason != keptReasonStateUnreadable || report.DirtyCount != nil {
				t.Fatalf("report = %+v, want a status that cannot be read", report)
			}
			assertDiscarded(t, fx, mustRemove(t, fx.discardReq(fx.wtPath("demo"), report)), created.Path, checkUncommittedDiscarded)
		})
	}
}

// A confirmed feature delete gives up uncommitted files, these too, and says so.
func TestConfirmedDeleteTakesAFolderThatGitCannotOpen(t *testing.T) {
	fx, created := busyFixture(t, "feature/closed")
	cleanClosedFolders(t, fx.Root)
	name, _ := closedToGit(t, created.Path)
	req := fx.removeReq(fx.wtPath("demo"))
	req.DiscardChanges = true
	res := mustRemove(t, req)
	assertRemoved(t, res, created.Path)
	if !res.ChangesDiscarded || !slices.Contains(res.DirtyPaths, "?? "+name+"/") {
		t.Fatalf("res = %+v, want the folder among what was discarded", res)
	}
}

// What git ignores goes with the folder, whether it can be opened or not. git opens the
// folder above this one, because a file in it is tracked.
func TestRemovalTakesAnIgnoredFolderThatGitCannotOpen(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/closed", map[string]string{"db/.gitkeep": "", ".gitignore": "node_modules/\ndist/\nclosed/\nclosed./\n"}, nil)
	cleanClosedFolders(t, fx.Root)
	closedToGit(t, filepath.Join(path, "db"))
	closedToGit(t, filepath.Join(path, "dist"))
	assertRemoved(t, mustRemove(t, fx.removeReq(fx.wtPath("demo"))), path)
}

// The warning itself decides whether git is asked what it ignores: one folder that it
// ignores does not hide another.
func TestOnlyWhatGitDoesNotIgnoreCountsAsUnopened(t *testing.T) {
	fx := newWorktreeFixture(t)
	warn := func(folders ...string) (out string) {
		for _, folder := range folders {
			out += "warning: could not open directory '" + folder + "': Permission denied\n"
		}
		return out
	}
	ctx := inRepository(t, context.Background(), fx.MainRepo)
	for _, tc := range []struct {
		errOut, want string
	}{
		{"", ""},
		{"warning: something else\n", ""},
		{warn("dist/a/"), ""},
		{warn("dist/a/", "data/b/"), "data/b/"},
		{warn("data/it's': here/"), "data/it's': here/"},
	} {
		for _, args := range [][]string{{"status"}, {"-c", "core.quotePath=false", "--git-dir=" + filepath.Join(fx.MainRepo, ".git"), "--work-tree=" + fx.MainRepo, "status"}} {
			err := unopenedFolderErrorOf(ctx, fx.MainRepo, args, tc.errOut)
			got := ""
			if unopened := unopenedFolderOf(err); unopened != nil {
				got = unopened.folder
			} else if err != nil {
				got = err.Error()
			}
			if got != tc.want {
				t.Errorf("%q with %q: %q, want %q", tc.errOut, args, got, tc.want)
			}
		}
	}
}

func TestRemovalPutsBackAFolderThatGitCannotOpenAfterTheRename(t *testing.T) {
	fx, created := busyFixture(t, "feature/closed")
	cleanClosedFolders(t, fx.Root)
	var name string
	var contents func(string) string
	onTrashRename(t, func(entry string) { name, contents = closedToGit(t, entry) })
	res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
	assertRemoveBusy(t, res, worktreeBusyChanging)
	assertNamesUnopened(t, res.Detail, name)
	if got := contents(created.Path); got != "only here\n" {
		t.Fatalf("the file reads %q", got)
	}
}

func TestRemovalKeepsASubmoduleWithAFolderThatGitCannotOpen(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/closed-sub")
	cleanClosedFolders(t, sw.fx.Root)
	name, contents := closedToGit(t, sw.sub)
	res := mustRemove(t, sw.fx.removeReq(sw.fx.wtPath("demo")))
	assertKept(t, res, keptReasonStateUnreadable, "", sw.path)
	assertNamesUnopened(t, res.Detail, "sub/"+name)
	if strings.Contains(res.Detail, "discard") {
		t.Errorf("%q offers a discard, which keeps submodules", res.Detail)
	}
	// The settings can leave a submodule out of the worktree's own status.
	wtMustGit(t, sw.fx.MainRepo, "config", "submodule.sub.ignore", "all")
	res = mustRemove(t, sw.fx.removeReq(sw.fx.wtPath("demo")))
	assertKept(t, res, keptReasonUncommittedWork, keptCodeSubmoduleWork, sw.path)
	assertNamesUnopened(t, res.Detail, "sub/"+name)
	if report := reviewOf(t, sw.fx, sw.fx.wtPath("demo")); report.KeptCode != keptCodeSubmoduleWork {
		t.Errorf("report = %+v, want %s", report, keptCodeSubmoduleWork)
	}
	if got := contents(sw.sub); got != "only here\n" {
		t.Fatalf("the file reads %q", got)
	}
}

func TestEnsureTellsOfAFolderThatGitCannotOpen(t *testing.T) {
	fx, created := busyFixture(t, "feature/closed")
	cleanClosedFolders(t, fx.Root)
	name, _ := closedToGit(t, created.Path)
	res, err := ensureWorktree(context.Background(), fx.ensureReq("feature/closed"))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Dirty || !slices.Contains(res.DirtyPaths, "?? "+name+"/") {
		t.Errorf("dirty = %v %q, want %s/", res.Dirty, res.DirtyPaths, name)
	}
	if !slices.ContainsFunc(res.Notes, func(n string) bool { return strings.Contains(n, "git could not open "+name+",") }) {
		t.Errorf("notes = %q, want one about %s", res.Notes, name)
	}
}
