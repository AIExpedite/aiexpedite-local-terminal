package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// worktreeCommand is a command of the platform on the worktree "demo".
type worktreeCommand struct {
	name string
	// said is what it says of the worktree, "" when nothing stands in its way.
	said func(ctx context.Context) string
	// removes: it deletes the worktree when nothing does.
	removes bool
}

// worktreeCommands are all those that look at a worktree that is there, or change it.
func (fx wtFixture) worktreeCommands() []worktreeCommand {
	said := func(err error) string {
		if err != nil {
			return err.Error()
		}
		return ""
	}
	remove := func(change func(*worktreeRemoveRequest)) func(context.Context) string {
		return func(ctx context.Context) string {
			req := fx.removeReq(fx.wtPath("demo"))
			change(&req)
			res, err := removeWorktree(ctx, req)
			if err == nil && !res.Removed {
				err = fmt.Errorf("%s/%s/%s: %s", res.KeptReason, res.KeptCode, res.BusyReason, res.Detail)
			}
			return said(err)
		}
	}
	return []worktreeCommand{
		{name: "list", said: func(ctx context.Context) string {
			res, err := listWorktrees(ctx, fx.listReq())
			for _, row := range res.Worktrees {
				if row.Error != "" {
					err = errors.Join(err, errors.New(row.Error))
				}
			}
			for _, e := range res.Errors {
				err = errors.Join(err, errors.New(e))
			}
			return said(err)
		}},
		{name: "ensure", said: func(ctx context.Context) string {
			_, err := ensureWorktree(ctx, fx.fetchingReq(resetTestBranch))
			return said(err)
		}},
		{name: "ensure with a reset", said: func(ctx context.Context) string {
			_, err := ensureWorktree(ctx, fx.resetReq())
			return said(err)
		}},
		{name: "evict", said: func(ctx context.Context) string {
			req := fx.evictReq("node_modules")
			req.DryRun = true
			res, err := evictWorktreeDeps(ctx, req)
			for _, kept := range res.Kept {
				err = errors.Join(err, fmt.Errorf("%s: %s", kept.Reason, kept.Detail))
			}
			return said(err)
		}},
		{name: "snapshot", said: remove(func(req *worktreeRemoveRequest) { *req = fx.snapshotReq() }), removes: true},
		{name: "removal", said: remove(func(*worktreeRemoveRequest) {}), removes: true},
		{name: "discard", said: remove(func(req *worktreeRemoveRequest) { req.DiscardChanges = true }), removes: true},
	}
}

// wantedByEvict makes the node_modules of the worktree at path one that the app would
// delete: it made the folder itself, and git ignores it.
func (fx wtFixture) wantedByEvict(t *testing.T, path string) {
	t.Helper()
	wtWrite(t, filepath.Join(path, "node_modules", "x.js"), "x\n")
	markDirForTest(t, path, "node_modules")
}

// What works in a worktree can replace its `.git`. The app goes by the record that the
// main repository keeps of the worktree: with any other repository there it runs no git,
// and changes and deletes nothing.
func TestAReplacedDotGitIsNeverFollowed(t *testing.T) {
	ctx := context.Background()
	fx := newWorktreeFixture(t)
	path, _, _ := fx.regenerated(t)
	fx.wantedByEvict(t, path)
	other := fx.ensureDetachedCompanion(t, resetTestBranch)
	pointer := filepath.Join(path, ".git")
	was, err := os.ReadFile(pointer)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		plant func(t *testing.T) (program plantedProgram, runs bool)
	}{
		{"another repository", func(t *testing.T) (plantedProgram, bool) {
			gitDir, planted := plantRepository(t, path)
			pointGitAt(t, path, gitDir)
			return planted, true
		}},
		{"a repository in its place", func(t *testing.T) (plantedProgram, bool) {
			gitDir, planted := plantRepository(t, path)
			if err := os.Remove(pointer); err != nil {
				t.Fatal(err)
			}
			mustRename(t, gitDir, pointer)
			return planted, true
		}},
		{"the record of another worktree", func(t *testing.T) (plantedProgram, bool) {
			record, err := wtAdminDir(ctx, fx.MainRepo, other)
			if err != nil {
				t.Fatal(err)
			}
			pointGitAt(t, path, record)
			return plantedProgram{}, false
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			planted, runs := tc.plant(t)
			if runs {
				touchFiles(t, path)
				planted.mustRun(t, path, "status")
			}
			for _, c := range fx.worktreeCommands() {
				touchFiles(t, path)
				want := errForeignGitDir.Error()
				if c.removes {
					want = keptReasonNotRegistered
				}
				if said := c.said(ctx); !strings.Contains(said, want) {
					t.Errorf("%s says %q, want %q", c.name, said, want)
				}
				if runs && planted.ran() {
					t.Fatalf("%s ran the program of the planted repository", c.name)
				}
			}
			if err := os.RemoveAll(pointer); err != nil {
				t.Fatal(err)
			}
			wtWrite(t, pointer, string(was))
			if state, err := wtReadState(ctx, path); err != nil || state.Dirty || state.Branch != resetTestBranch {
				t.Fatalf("with its own .git back: %+v, %v; want the worktree as it was", state, err)
			}
			assertStillThere(t, path)
		})
	}
}

// git takes its settings and commits from wherever a file `commondir` in its folder
// says. It belongs in the record of a worktree, which the app reads itself, and says
// nothing to it.
func TestAPlantedCommondirIsNeverFollowed(t *testing.T) {
	ctx := context.Background()
	fx := newWorktreeFixture(t)
	path, _, _ := fx.regenerated(t)
	fx.wantedByEvict(t, path)

	t.Run("in the main repository", func(t *testing.T) {
		gitDir, planted := plantRepository(t, fx.MainRepo)
		commondir := filepath.Join(fx.MainRepo, ".git", "commondir")
		wtWrite(t, commondir, filepath.ToSlash(gitDir)+"\n")
		touchFiles(t, fx.MainRepo)
		planted.mustRun(t, fx.MainRepo, "status")
		for _, c := range fx.worktreeCommands() {
			touchFiles(t, fx.MainRepo)
			touchFiles(t, path)
			if said := c.said(ctx); !strings.Contains(said, ruleMainRepoNotCheckout) {
				t.Errorf("%s says %q, want the refusal", c.name, said)
			}
			if planted.ran() {
				t.Fatalf("%s ran the program of the planted repository", c.name)
			}
		}
		if err := os.Remove(commondir); err != nil {
			t.Fatal(err)
		}
	})

	// Commands that only look at the worktree do so as if it were not there. Those that
	// hand it out, or delete it, want its record whole.
	t.Run("in the record of the worktree", func(t *testing.T) {
		gitDir, planted := plantRepository(t, path)
		record, err := wtAdminDir(ctx, fx.MainRepo, path)
		if err != nil {
			t.Fatal(err)
		}
		wtWrite(t, filepath.Join(record, "commondir"), filepath.ToSlash(gitDir)+"\n")
		touchFiles(t, path)
		planted.mustRun(t, path, "status")
		for _, c := range fx.worktreeCommands() {
			touchFiles(t, path)
			said, wantNothing := c.said(ctx), !c.removes && !strings.HasPrefix(c.name, "ensure")
			if (said == "") != wantNothing {
				t.Errorf("%s says %q", c.name, said)
			}
			if planted.ran() {
				t.Fatalf("%s ran the program of the planted repository", c.name)
			}
		}
		assertStillThere(t, path)
	})
}

// Two more ways in which git ends up in another folder than the one it is run in: the
// files of a repository can be somewhere else, and a repository that git cannot read
// leaves it looking in the folders above.
func TestGitStaysInTheCheckout(t *testing.T) {
	ctx := context.Background()
	fx := newWorktreeFixture(t)
	path, _, target := fx.regenerated(t)
	fx.wantedByEvict(t, path)
	refused := func(t *testing.T, want string) {
		t.Helper()
		for _, c := range fx.worktreeCommands() {
			if said := c.said(ctx); !strings.Contains(said, want) {
				t.Errorf("%s says %q, want %q", c.name, said, want)
			}
		}
		assertStillThere(t, path)
	}
	// leads is the premise: a person's git in dir works on the files at want.
	leads := func(t *testing.T, dir, want string) {
		t.Helper()
		if at := wtMustGit(t, dir, "rev-parse", "--show-toplevel"); !sameFolder(at, want) {
			t.Fatalf("premise: git in %s works on %s, want %s", dir, at, want)
		}
	}

	t.Run("the main repository has its files elsewhere", func(t *testing.T) {
		elsewhere := tempRootDir(t)
		fx.keepSettings(t)
		wtMustGit(t, fx.MainRepo, "config", "core.worktree", elsewhere)
		leads(t, fx.MainRepo, elsewhere)
		refused(t, ruleMainRepoNotCheckout)
	})
	t.Run("the main repository cannot be read, and there is one above it", func(t *testing.T) {
		wtMustGit(t, fx.Root, "init", "-q")
		head := filepath.Join(fx.MainRepo, ".git", "HEAD")
		mustRename(t, head, head+"-moved")
		leads(t, fx.MainRepo, fx.Root)
		refused(t, "but one of a folder above it")
		mustRename(t, head+"-moved", head)
		if err := os.RemoveAll(filepath.Join(fx.Root, ".git")); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("the worktree has its files elsewhere", func(t *testing.T) {
		elsewhere := tempRootDir(t)
		fx.keepSettings(t)
		wtMustGit(t, fx.MainRepo, "config", "extensions.worktreeConfig", "true")
		wtMustGit(t, path, "config", "--worktree", "core.worktree", elsewhere)
		leads(t, path, elsewhere)
		for _, c := range fx.worktreeCommands() {
			if c.removes {
				continue
			}
			if said := c.said(ctx); said != "" {
				t.Errorf("%s says %q", c.name, said)
			}
		}
		if state, err := wtReadState(inRepository(t, ctx, fx.MainRepo), path); err != nil || state.Dirty || state.Head != target {
			t.Errorf("state = %+v, %v; want the worktree reset to %s", state, err, target)
		}
		if left, err := os.ReadDir(elsewhere); err != nil || len(left) != 0 {
			t.Errorf("the other folder holds %v (%v)", left, err)
		}
	})
}

// assertStillThere checks that nothing was deleted in the worktree at path.
func assertStillThere(t *testing.T, path string) {
	t.Helper()
	for _, file := range []string{"README.md", filepath.Join("node_modules", "x.js")} {
		if _, err := os.Stat(filepath.Join(path, file)); err != nil {
			t.Errorf("a file of the worktree is gone: %v", err)
		}
	}
}

// plantNested puts a repository into the folder `nested` of the checkout at dir, at the
// commit that the folder is recorded with. Its settings have git run a program on its
// files, and a person's git in the checkout does.
func plantNested(t *testing.T, dir, from string) plantedProgram {
	t.Helper()
	planted := newPlantedProgram(t)
	nested := filepath.Join(dir, "nested")
	wtMustGit(t, dir, "clone", "-q", from, nested)
	plantFilter(t, filepath.Join(nested, ".git"), planted)
	touchFiles(t, dir)
	planted.mustRun(t, dir, "status")
	touchFiles(t, dir)
	return planted
}

// An index can hold a repository as no more than a path and a commit. That is what
// `git add` of a clone leaves, and git goes into it by itself, with the settings it
// finds there. The app keeps git out, and a worktree that holds one.
func TestANestedRepositoryIsNeverLookedInto(t *testing.T) {
	ctx := context.Background()
	fx := newWorktreeFixture(t)
	seed, from := filepath.Join(fx.Base, "seed"), tempRootDir(t)
	wtMustGit(t, from, "init", "-q")
	wtConfigRepo(t, from)
	wtWrite(t, filepath.Join(from, "inside.txt"), "inside\n")
	wtMustGit(t, from, "add", "-A")
	wtMustGit(t, from, "commit", "-q", "-m", "inside")
	recordGitlink(t, seed, "nested", wtMustGit(t, from, "rev-parse", "HEAD"))
	wtMustGit(t, seed, "commit", "-q", "-m", "a repository as a folder")
	wtMustGit(t, seed, "push", "-q", "origin", "main", "main:refs/heads/"+resetTestBranch)

	companion := fx.ensureDetachedCompanion(t, resetTestBranch)
	path := filepath.Join(fx.Root, fx.wtPath("demo"))
	fx.wantedByEvict(t, path)

	t.Run("in a companion that is behind", func(t *testing.T) {
		planted, was := plantNested(t, companion, from), wtMustGit(t, companion, "rev-parse", "HEAD")
		fx.seedCommit(t, "newer.txt")
		req := fx.fetchingReq(resetTestBranch)
		req.Companions = []worktreeCompanionSpec{{MainRepo: fx.MainRepo, Path: fx.wtPath("lib"), DefaultBranch: fx.Default}}
		res, err := ensureWorktree(ctx, req)
		planted.assertNotRun(t)
		if err != nil || len(res.Companions) != 1 || res.Companions[0].Head != was || res.Companions[0].Target == was {
			t.Errorf("res = %+v, %v; want the companion left at %s: the repository in it may hold edits", res, err, was)
		}
	})

	t.Run("in the worktree, while its files are saved", func(t *testing.T) {
		unsaved, nested := filepath.Join(path, "unsaved.txt"), filepath.Join(path, "nested")
		wtWrite(t, unsaved, "unsaved\n")
		var planted plantedProgram
		onSnapshotAdd(t, func(string) { planted = plantNested(t, path, from) })
		res := mustRemove(t, fx.snapshotReq())
		planted.assertNotRun(t)
		if !res.Kept || res.KeptCode != keptCodeNestedRepository || !strings.Contains(res.Detail, "nested") {
			t.Errorf("res = %+v, want it kept for its nested repository", res)
		}
		for _, mine := range []string{nested, unsaved} {
			if _, err := os.Stat(mine); err != nil {
				t.Error(err)
			}
			if err := os.RemoveAll(mine); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("in the worktree", func(t *testing.T) {
		planted := plantNested(t, path, from)
		for _, c := range fx.worktreeCommands() {
			want := ""
			if c.removes && c.name != "discard" {
				want = keptCodeNestedRepository
			}
			touchFiles(t, path)
			if said := c.said(ctx); !strings.Contains(said, want) || (want == "" && said != "") {
				t.Errorf("%s says %q, want %q", c.name, said, want)
			}
			if planted.ran() {
				t.Fatalf("%s ran the program of the nested repository", c.name)
			}
		}
	})
}

// The same in a root checkout: it is not moved to another branch over its head.
func TestARootCheckoutWithANestedRepositoryStays(t *testing.T) {
	const branch = "feature/left-behind"
	ctx := context.Background()
	fx := newWorktreeFixture(t)
	from := filepath.Join(fx.Base, "seed")
	parkRootOnAPlatformBranch(t, fx, branch)
	recordGitlink(t, fx.MainRepo, "nested", wtMustGit(t, from, "rev-parse", "HEAD"))
	wtMustGit(t, fx.MainRepo, "commit", "-q", "-m", "a repository as a folder")
	wtMustGit(t, fx.MainRepo, "push", "-q", "origin", branch)
	planted := plantNested(t, fx.MainRepo, from)
	res, err := restoreRootCheckout(ctx, fx.restoreReq(branch))
	planted.assertNotRun(t)
	if err != nil || res.Restored || res.Reason != restoreReasonNotClean {
		t.Errorf("res = %+v, %v; want refused with %q", res, err, restoreReasonNotClean)
	}
	if at := wtMustGit(t, fx.MainRepo, "symbolic-ref", "--short", "HEAD"); at != branch {
		t.Errorf("the checkout was moved to %q", at)
	}
}

// With extensions.worktreeConfig a worktree has settings of its own, in its record.
func TestTheSettingsOfAWorktreeCountToo(t *testing.T) {
	ctx := context.Background()
	fx := newWorktreeFixture(t)
	path, _, _ := fx.regenerated(t)
	record, err := wtAdminDir(ctx, fx.MainRepo, path)
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(fx.MainRepo, ".git", "config")
	shared, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	wtWrite(t, config, string(shared)+"[extensions]\n\tworktreeConfig\n") // no value is true
	filterEveryFile(t, fx)
	planted := newPlantedProgram(t)
	for _, tc := range []struct{ name, filter, want string }{
		{"one that the app works without", "clean", ""},
		{"one that it does not", "smudge", ruleRepositorySettings},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wtMustGit(t, path, "config", "--worktree", "filter.planted."+tc.filter, planted.command)
			if text, err := os.ReadFile(filepath.Join(record, "config.worktree")); err != nil || !strings.Contains(string(text), tc.filter) {
				t.Fatalf("premise: the worktree's own settings are %q, %v", text, err)
			}
			if tc.want == "" {
				touchFiles(t, path)
				planted.mustRun(t, path, "status")
			}
			for _, c := range fx.worktreeCommands() {
				// A reset that is not refused needs files with the times git left them with.
				if c.removes || c.name == "evict" || (c.name == "ensure with a reset" && tc.want == "") {
					continue
				}
				touchFiles(t, path)
				if said := c.said(ctx); !strings.Contains(said, tc.want) || (tc.want == "" && said != "") {
					t.Errorf("%s says %q, want %q", c.name, said, tc.want)
				}
				if planted.ran() {
					t.Fatalf("%s ran the planted program", c.name)
				}
			}
		})
	}
	// They are those of that worktree alone.
	if _, err := ensureWorktree(ctx, fx.otherFeatureReq("feature/other")); err != nil {
		t.Errorf("another worktree: %v", err)
	}
	planted.assertNotRun(t)
}

// A submodule's `.git` is a file among its files, like a worktree's. Its repository is
// inside the record of the worktree, with settings of its own.
func TestASubmoduleIsOnlyTheOneTheWorktreeHas(t *testing.T) {
	const refused = ruleRepositorySettings
	for _, tc := range []struct {
		name  string
		plant func(t *testing.T, sub, home string) plantedProgram
		// wants is what each command says, "" for nothing. A command that is not here
		// is not run: the worktree is gone by then.
		wants map[string]string
	}{
		{"a filter in its own settings", func(t *testing.T, sub, home string) plantedProgram {
			planted := newPlantedProgram(t)
			plantFilter(t, home, planted)
			return planted
		}, map[string]string{"list": "", "ensure": "", "ensure with a reset": "", "evict": "", "snapshot": ""}},
		{"a program in its own settings that cannot be left out", func(t *testing.T, sub, home string) plantedProgram {
			planted := newPlantedProgram(t)
			plantFilter(t, home, planted)
			wtMustGit(t, home, "config", "--file", filepath.Join(home, "config"), "filter.planted.smudge", "echo")
			return planted
		}, map[string]string{"list": refused, "ensure": refused, "ensure with a reset": refused, "evict": "",
			"snapshot": refused, "removal": refused, "discard": refused}},
		{"another repository", func(t *testing.T, sub, _ string) plantedProgram {
			gitDir, planted := plantRepository(t, sub)
			pointGitAt(t, sub, gitDir)
			return planted
		}, map[string]string{"list": "", "ensure": "", "ensure with a reset": "", "evict": "",
			"snapshot": keptReasonUncommittedWork, "removal": keptReasonUncommittedWork, "discard": ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			sw := newSubmoduleWorktree(t, resetTestBranch)
			record, err := wtAdminDir(ctx, sw.fx.MainRepo, sw.path)
			if err != nil {
				t.Fatal(err)
			}
			sw.fx.wantedByEvict(t, sw.path)
			planted := tc.plant(t, sw.sub, filepath.Join(record, "modules", "sub"))
			touchFiles(t, sw.sub)
			planted.mustRun(t, sw.path, "status")
			if tc.name != "another repository" {
				// git goes into the submodules by itself in this one, so their settings are
				// looked at first.
				_, _, err = wtRunGitFull(inRepository(t, ctx, sw.fx.MainRepo), sw.path, wtGitTimeout, nil, "", "submodule", "update", "--no-fetch")
				if want := tc.wants["list"]; worktreePolicyRuleOf(err) != want || (want == "" && err != nil) || planted.ran() {
					t.Errorf("a submodule update: %v, want %q; the planted program ran = %v", err, want, planted.ran())
				}
			}
			for _, c := range sw.fx.worktreeCommands() {
				want, run := tc.wants[c.name]
				if !run {
					continue
				}
				touchFiles(t, sw.sub)
				if said := c.said(ctx); !strings.Contains(said, want) || (want == "" && said != "") {
					t.Errorf("%s says %q, want %q", c.name, said, want)
				}
				if planted.ran() {
					t.Fatalf("%s ran the planted program", c.name)
				}
				if gone := !pathExists(sw.path); gone != (c.removes && want == "") {
					t.Fatalf("after %s the worktree is gone = %v", c.name, gone)
				}
			}
		})
	}
}

// git refuses a repository that another user owns, whose settings are not the person's.
// It does so only when it is the one that looks for the repository.
func TestARepositoryOfAnotherUserIsRefused(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, _, _ := fx.regenerated(t)
	fx.wantedByEvict(t, path)
	t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1")
	if _, err := personsGit(fx.MainRepo, "status"); err == nil || !strings.Contains(err.Error(), "dubious ownership") {
		t.Skipf("this git does not take the repository for another user's: %v", err)
	}
	for _, c := range fx.worktreeCommands() {
		if said := c.said(context.Background()); !strings.Contains(said, "dubious ownership") {
			t.Errorf("%s says %q, want git's refusal", c.name, said)
		}
	}
	assertStillThere(t, path)
}

// A remote can be a folder on this computer, and then git runs the other side of a push
// here too, with the hooks and the settings of that folder.
func TestARescuePushRunsNoHookOfAFolder(t *testing.T) {
	fx := newWorktreeFixture(t)
	planted := newPlantedProgram(t)
	for _, hook := range []string{"pre-receive", "update", "post-receive", "reference-transaction"} {
		script := filepath.Join(fx.Remote, "hooks", hook)
		wtWrite(t, script, "#!/bin/sh\n"+planted.command+" >/dev/null\n")
		if err := os.Chmod(script, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	planted.mustRun(t, fx.MainRepo, "push", "origin", "HEAD:refs/heads/premise")

	_, head := fx.detachedCompanionWithACommit(t, "feature/x", "only-copy.txt")
	req := fx.removeReq(fx.wtPath("lib"))
	push := true
	req.AllowRescuePush = &push
	res := mustRemove(t, req)
	planted.assertNotRun(t)
	if !res.Removed || !res.RescuePushed || wtMustGit(t, fx.Remote, "rev-parse", "refs/heads/"+res.RescueBranch) != head {
		t.Fatalf("res = %+v, want %s pushed", res, head)
	}
}
