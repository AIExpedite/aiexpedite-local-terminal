package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// The submodules of a worktree whose branch is reset, driven through
// ensureWorktree on real repositories, as the rest of the reset is.

// publish commits what change does to the seed on the superproject's default
// branch and points the feature's remote branch at it: the reset's target.
func (fx wtFixture) publish(t *testing.T, change func(seed string)) string {
	t.Helper()
	seed := filepath.Join(fx.Base, "seed")
	change(seed)
	wtMustGit(t, seed, "commit", "--allow-empty", "-m", "the reset's target")
	wtMustGit(t, seed, "push", "--force", "origin", "main", "main:refs/heads/"+resetTestBranch)
	return wtMustGit(t, seed, "rev-parse", "HEAD")
}

func recordGitlink(t *testing.T, repo, path, commit string) {
	t.Helper()
	wtMustGit(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+commit+","+path)
}

// declareSubmodule writes the .gitmodules entry of a submodule and its commit
// into the index of repo.
func declareSubmodule(t *testing.T, repo, name, path, url, commit string) {
	t.Helper()
	wtMustGit(t, repo, "config", "--file", ".gitmodules", "submodule."+name+".path", path)
	wtMustGit(t, repo, "config", "--file", ".gitmodules", "submodule."+name+".url", url)
	wtMustGit(t, repo, "add", ".gitmodules")
	recordGitlink(t, repo, path, commit)
}

// pushedCommit commits one new file in a submodule's seed and pushes it.
func pushedCommit(t *testing.T, seed, name string) string {
	t.Helper()
	commit := commitIn(t, seed, name)
	wtMustGit(t, seed, "push", "origin", "main")
	return commit
}

func headOf(t *testing.T, repo string) string {
	t.Helper()
	return wtMustGit(t, repo, "rev-parse", "HEAD")
}

// statusOf is the status with every submodule looked into, whatever a
// configuration says to ignore.
func statusOf(t *testing.T, repo string) string {
	t.Helper()
	return wtMustGit(t, repo, "status", "--porcelain", "--untracked-files=all", "--ignore-submodules=none")
}

// assertResetTo checks a finished reset: the branch at target, nothing left over
// in the worktree or its admin record, and a later removal still possible.
func assertResetTo(t *testing.T, fx wtFixture, res worktreeEnsureResult, err error, target string) {
	t.Helper()
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if !res.BranchReset || !res.BranchSynced || res.Head != target || res.Dirty {
		t.Fatalf("res = %+v, want a clean reset to %s", res, target)
	}
	if status := statusOf(t, res.Path); status != "" {
		t.Fatalf("status = %q, want nothing left over", status)
	}
	assertNoResetScratch(t, res.Path)
	if _, err := os.Lstat(resetPendingPath(t, res.Path)); !os.IsNotExist(err) {
		t.Fatalf("a finished reset still reads as pending (%v)", err)
	}
	again, err := ensureWorktree(context.Background(), fx.resetReq())
	if err != nil || !again.BranchSynced || again.BranchReset || slices.ContainsFunc(again.Notes, func(n string) bool {
		return strings.HasPrefix(n, "finished the submodules")
	}) {
		t.Fatalf("again = %+v, %v; want nothing left to do", again, err)
	}
}

func assertRemovable(t *testing.T, fx wtFixture) {
	t.Helper()
	req := fx.removeReq(fx.wtPath("demo"))
	req.DefaultBranch = fx.Default
	if removed, err := removeWorktree(context.Background(), req); err != nil || !removed.Removed {
		t.Fatalf("remove = %+v, %v; want the worktree removable after the reset", removed, err)
	}
}

func resetPendingPath(t *testing.T, worktree string) string {
	t.Helper()
	return filepath.Join(wtMustGit(t, worktree, "rev-parse", "--absolute-git-dir"), resetPendingFile)
}

func assertNoResetScratch(t *testing.T, worktree string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(wtMustGit(t, worktree, "rev-parse", "--absolute-git-dir"), resetScratchDir)); !os.IsNotExist(err) {
		t.Fatalf("the reset left its scratch folder behind (%v)", err)
	}
}

// assertSubmoduleRefusal checks a reset refused over a submodule: the rule, the
// submodule named, and the branch and the submodule where they were.
func assertSubmoduleRefusal(t *testing.T, sw submoduleWorktree, res worktreeEnsureResult, err error, rule, subHead, names string) {
	t.Helper()
	assertEnsureRule(t, err, rule)
	if !strings.Contains(err.Error(), names) {
		t.Fatalf("the refusal does not name %q: %v", names, err)
	}
	if res.BranchSynced || res.BranchReset || headOf(t, sw.path) == wtMustGit(t, sw.fx.Remote, "rev-parse", "main") {
		t.Fatalf("res = %+v, want nothing moved", res)
	}
	if sha := localBranchSha(t, sw.fx, sw.fx.rescueRef()); sha != "" {
		t.Fatalf("a refused reset left a rescue branch at %s", sha)
	}
	if got := headOf(t, sw.sub); got != subHead {
		t.Fatalf("the submodule is at %s, want it left at %s", got, subHead)
	}
	assertNoResetScratch(t, sw.path)
}

func TestEnsureResetBringsASubmoduleToTheTargetsCommit(t *testing.T) {
	sw := newSubmoduleWorktree(t, resetTestBranch)
	old := headOf(t, sw.sub)
	pinned := pushedCommit(t, sw.subSeed, "newer.txt")
	target := sw.fx.publish(t, func(seed string) { recordGitlink(t, seed, "sub", pinned) })

	res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
	assertResetTo(t, sw.fx, res, err, target)
	if got := headOf(t, sw.sub); got != pinned || got == old {
		t.Fatalf("the submodule is at %s, want the target's %s", got, pinned)
	}
	if _, err := os.Stat(filepath.Join(sw.sub, "newer.txt")); err != nil {
		t.Fatalf("the submodule's new file is not on disk: %v", err)
	}
	assertRemovable(t, sw.fx)
}

// A submodule's own .gitmodules can hide it from every status and diff.
func TestEnsureResetSeesASubmoduleTheRepositoryIgnores(t *testing.T) {
	sw := newSubmoduleWorktree(t, resetTestBranch)
	wtMustGit(t, sw.fx.MainRepo, "config", "submodule.sub.ignore", "all")
	pinned := pushedCommit(t, sw.subSeed, "newer.txt")
	target := sw.fx.publish(t, func(seed string) { recordGitlink(t, seed, "sub", pinned) })
	edited := filepath.Join(sw.sub, "sub.txt")
	wtWrite(t, edited, "an edit no status shows\n")

	res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
	assertSubmoduleRefusal(t, sw, res, err, ruleResetBlockedDirty, headOf(t, sw.sub), "submodule sub")

	wtMustGit(t, sw.sub, "checkout", "--", "sub.txt")
	res, err = ensureWorktree(context.Background(), sw.fx.resetReq())
	assertResetTo(t, sw.fx, res, err, target)
	if got := headOf(t, sw.sub); got != pinned {
		t.Fatalf("the submodule is at %s, want %s", got, pinned)
	}
}

func TestEnsureResetRefusesASubmoduleCommitItCannotHave(t *testing.T) {
	// A commit the superproject records and nobody pushed.
	unpushed := func(t *testing.T, sw submoduleWorktree) string { return commitIn(t, sw.subSeed, "never-pushed.txt") }
	for name, tc := range map[string]struct {
		commit func(t *testing.T, sw submoduleWorktree) string
		before func(t *testing.T, sw submoduleWorktree)
		want   string
	}{
		"its remote does not have it": {commit: unpushed, want: "submodule sub needs commit"},
		"its remote cannot be reached": {
			commit: func(t *testing.T, sw submoduleWorktree) string { return pushedCommit(t, sw.subSeed, "newer.txt") },
			before: func(t *testing.T, sw submoduleWorktree) {
				wtMustGit(t, sw.sub, "remote", "set-url", "origin", filepath.Join(sw.fx.Base, "gone.git"))
			},
			want: "submodule sub needs commit",
		},
		// The same boundary as at creation: a url from the repository never uses a
		// transport its owner did not allow for that.
		"its transport is not allowed": {
			commit: func(t *testing.T, sw submoduleWorktree) string { return pushedCommit(t, sw.subSeed, "newer.txt") },
			before: func(t *testing.T, sw submoduleWorktree) {
				wtMustGit(t, sw.fx.Base, "config", "--global", "--unset", "protocol.file.allow")
			},
			want: "transport 'file' not allowed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			sw := newSubmoduleWorktree(t, resetTestBranch)
			pinned := tc.commit(t, sw)
			sw.fx.publish(t, func(seed string) { recordGitlink(t, seed, "sub", pinned) })
			if tc.before != nil {
				tc.before(t, sw)
			}
			old := headOf(t, sw.sub)
			res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
			assertSubmoduleRefusal(t, sw, res, err, ruleResetBlockedFetchFailed, old, tc.want)
		})
	}
}

func TestEnsureResetRefusesToLoseWorkInASubmodule(t *testing.T) {
	remove := func(t *testing.T, sw submoduleWorktree) {
		sw.fx.publish(t, func(seed string) { wtMustGit(t, seed, "rm", "-q", "-f", "--cached", "sub") })
	}
	move := func(t *testing.T, sw submoduleWorktree) {
		pinned := pushedCommit(t, sw.subSeed, "newer.txt")
		sw.fx.publish(t, func(seed string) { recordGitlink(t, seed, "sub", pinned) })
	}
	ignoreIn := func(t *testing.T, sw submoduleWorktree, name string) {
		exclude := wtMustGit(t, sw.sub, "rev-parse", "--path-format=absolute", "--git-path", "info/exclude")
		wtWrite(t, exclude, name+"\n")
		wtWrite(t, filepath.Join(sw.sub, name), "SECRET=mine\n")
	}
	recordPin := func(t *testing.T, sw submoduleWorktree) {
		wtMustGit(t, sw.path, "add", "sub")
		wtMustGit(t, sw.path, "commit", "-m", "pin the submodule")
	}
	for name, tc := range map[string]struct {
		target func(t *testing.T, sw submoduleWorktree)
		work   func(t *testing.T, sw submoduleWorktree)
		rule   string
		want   string
	}{
		"an unpushed commit the branch records": {move, func(t *testing.T, sw submoduleWorktree) {
			sw.commitInSubmodule(t, "work.txt")
			recordPin(t, sw)
		}, ruleResetBlockedDirty, "submodule sub has commits on no remote"},
		"the same, and the target removes it": {remove, func(t *testing.T, sw submoduleWorktree) {
			sw.commitInSubmodule(t, "work.txt")
			recordPin(t, sw)
		}, ruleResetBlockedDirty, "submodule sub has commits on no remote"},
		"an unpushed commit on another branch": {remove, func(t *testing.T, sw submoduleWorktree) {
			at := headOf(t, sw.sub)
			wtMustGit(t, sw.sub, "switch", "-c", "side")
			sw.commitInSubmodule(t, "work.txt")
			wtMustGit(t, sw.sub, "checkout", "--detach", at)
		}, ruleResetBlockedDirty, "submodule sub has commits on no remote"},
		// Pushed once, and the branch was reset on the submodule's remote too. Only the
		// old tracking ref still holds the commit, until this reset fetches.
		"a commit the fetch shows to be on no remote": {func(t *testing.T, sw submoduleWorktree) {
			move(t, sw)
			wtMustGit(t, sw.subSeed, "push", "--force", "origin", "main:refs/heads/regenerated")
		}, func(t *testing.T, sw submoduleWorktree) {
			sw.commitInSubmodule(t, "work.txt")
			recordPin(t, sw)
			wtMustGit(t, sw.sub, "push", "origin", "HEAD:refs/heads/regenerated")
		}, ruleResetBlockedDirty, "submodule sub has commits on no remote"},
		"a stash": {move, func(t *testing.T, sw submoduleWorktree) {
			wtWrite(t, filepath.Join(sw.sub, "sub.txt"), "stashed\n")
			wtMustGit(t, sw.sub, "stash")
		}, ruleResetBlockedDirty, "submodule sub has commits on no remote"},
		"an ignored file the target's commit adds": {func(t *testing.T, sw submoduleWorktree) {
			pinned := pushedCommit(t, sw.subSeed, ".env")
			sw.fx.publish(t, func(seed string) { recordGitlink(t, seed, "sub", pinned) })
		}, func(t *testing.T, sw submoduleWorktree) { ignoreIn(t, sw, ".env") },
			ruleResetBlockedIgnoredOverwrite, "submodule sub at paths already on disk: .env"},
		// At the same commit, with the same files, so that it looks like the submodule.
		"another repository in its place": {move, func(t *testing.T, sw submoduleWorktree) {
			planted, other := newPlantedProgram(t), filepath.Join(tempRootDir(t), "other")
			wtMustGit(t, sw.fx.Base, "clone", "-q", "--no-checkout", sw.subRemote, other)
			gitDir := filepath.Join(other, ".git")
			wtMustGit(t, sw.sub, "--git-dir="+gitDir, "--work-tree=.", "reset", "-q")
			pointGitAt(t, sw.sub, gitDir)
			wtMustGit(t, sw.sub, "config", "filter.planted.smudge", planted.command)
			wtWrite(t, filepath.Join(gitDir, "info", "attributes"), "* filter=planted\n")
			t.Cleanup(func() { planted.assertNotRun(t) })
		}, ruleResetBlockedDirty, "the repository of submodule sub is not in this worktree's record"},
		"an ignored file where the target has no submodule": {remove,
			func(t *testing.T, sw submoduleWorktree) { ignoreIn(t, sw, ".env") },
			ruleResetBlockedIgnoredOverwrite, "submodule sub goes away, and it holds ignored files: .env"},
	} {
		t.Run(name, func(t *testing.T) {
			sw := newSubmoduleWorktree(t, resetTestBranch)
			tc.work(t, sw)
			tc.target(t, sw)
			if status := wtMustGit(t, sw.path, "status", "--porcelain"); status != "" {
				t.Fatalf("premise: the superproject reads %q, want it clean", status)
			}
			old, files := headOf(t, sw.sub), wtMustGit(t, sw.sub, "status", "--porcelain", "--ignored")
			res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
			assertSubmoduleRefusal(t, sw, res, err, tc.rule, old, tc.want)
			if now := wtMustGit(t, sw.sub, "status", "--porcelain", "--ignored"); now != files {
				t.Fatalf("the submodule's files read %q, want %q", now, files)
			}
		})
	}
}

// The clone of an added submodule can take a minute, and a person may write in
// one that goes away meanwhile.
func TestEnsureResetKeepsAFileWrittenWhileItFetched(t *testing.T) {
	for name, tc := range map[string]struct{ file, rule string }{
		"a new one":       {"mine.txt", ruleResetBlockedDirty},
		"one git ignores": {".env", ruleResetBlockedIgnoredOverwrite},
	} {
		t.Run(name, func(t *testing.T) {
			sw := newSubmoduleWorktree(t, resetTestBranch)
			wtWrite(t, wtMustGit(t, sw.sub, "rev-parse", "--path-format=absolute", "--git-path", "info/exclude"), ".env\n")
			mine := filepath.Join(sw.sub, tc.file)
			remote, _, added := newSubmoduleRemote(t, sw.fx, "added")
			// An ssh that writes the file, and then answers as the host would.
			t.Setenv("GIT_SSH_VARIANT", "simple")
			t.Setenv("GIT_SSH_COMMAND", fmt.Sprintf(`serve() { echo mine > '%s'; git upload-pack '%s'; }; serve`,
				filepath.ToSlash(mine), filepath.ToSlash(remote)))
			sw.fx.publish(t, func(seed string) {
				wtMustGit(t, seed, "rm", "-q", "-f", "--cached", "sub")
				declareSubmodule(t, seed, "added", "added", "ssh://host/added.git", added)
			})
			old := headOf(t, sw.sub)
			_, err := ensureWorktree(context.Background(), sw.fx.resetReq())
			assertEnsureRule(t, err, tc.rule)
			if body, rerr := os.ReadFile(mine); rerr != nil || strings.TrimSpace(string(body)) != "mine" {
				t.Fatalf("the file reads %q, %v; want it kept", body, rerr)
			}
			if headOf(t, sw.sub) != old || headOf(t, sw.path) == wtMustGit(t, sw.fx.Remote, "rev-parse", "main") {
				t.Fatal("a refused reset moved something")
			}
			assertNoResetScratch(t, sw.path)
		})
	}
}

// A person may also switch the worktree to a branch of their own, or commit, while
// a submodule is fetched. `git reset` moves whatever branch is checked out, and
// only the commit that was read before is saved.
func TestEnsureResetLooksAgainAfterItFetched(t *testing.T) {
	const theirs = "someone/else"
	// While the added submodule is cloned, an ssh runs `meanwhile` in the worktree
	// once, and then answers as the host would.
	slowReset := func(t *testing.T, meanwhile string) (sw submoduleWorktree, target string) {
		t.Helper()
		sw = newSubmoduleWorktree(t, resetTestBranch)
		pinned := pushedCommit(t, sw.subSeed, "newer.txt")
		remote, _, added := newSubmoduleRemote(t, sw.fx, "added")
		t.Setenv("GIT_SSH_VARIANT", "simple")
		t.Setenv("GIT_SSH_COMMAND", fmt.Sprintf(`serve() { [ -e '%[1]s' ] || { : > '%[1]s'; cd '%[2]s' && %[3]s 1>&2; }; git upload-pack '%[4]s'; }; serve`,
			filepath.ToSlash(filepath.Join(sw.fx.Base, "ran")), filepath.ToSlash(sw.path), meanwhile, filepath.ToSlash(remote)))
		return sw, sw.fx.publish(t, func(seed string) {
			recordGitlink(t, seed, "sub", pinned)
			declareSubmodule(t, seed, "added", "added", "ssh://host/added.git", added)
		})
	}
	t.Run("on another branch", func(t *testing.T) {
		sw, _ := slowReset(t, "git switch -q -c "+theirs)
		old := headOf(t, sw.path)
		res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
		assertEnsureRule(t, err, ruleWrongBranch)
		assertNotReset(t, sw.fx, res, old)
		if sha := localBranchSha(t, sw.fx, theirs); sha != old {
			t.Fatalf("%s is at %s, want it left at %s", theirs, sha, old)
		}
		assertNoResetScratch(t, sw.path)
	})
	t.Run("on a detached HEAD", func(t *testing.T) {
		sw, _ := slowReset(t, "git switch -q --detach")
		old := headOf(t, sw.path)
		res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
		assertEnsureRule(t, err, ruleWrongBranch)
		assertNotReset(t, sw.fx, res, old)
	})
	t.Run("at a commit of theirs, which the next ensure saves", func(t *testing.T) {
		sw, target := slowReset(t, "git commit -q --allow-empty -m mine")
		old := headOf(t, sw.path)
		res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
		mine := headOf(t, sw.path)
		if err == nil || worktreePolicyRuleOf(err) != "" || !strings.Contains(err.Error(), mine) || mine == old {
			t.Fatalf("err = %v, want an error without a rule that names %s", err, mine)
		}
		assertNotReset(t, sw.fx, res, mine)
		res, err = ensureWorktree(context.Background(), sw.fx.resetReq())
		assertResetTo(t, sw.fx, res, err, target)
		if sha := localBranchSha(t, sw.fx, sw.fx.rescueRef()); sha != mine {
			t.Fatalf("the rescue branch is at %q, want %s", sha, mine)
		}
	})
	// Nothing but this submodule's own HEAD points to it, and the worktree's status
	// says nothing.
	t.Run("with a commit of theirs in a submodule the repository ignores", func(t *testing.T) {
		sw, _ := slowReset(t, "cd sub && git commit -q --allow-empty -m mine")
		wtMustGit(t, sw.path, "config", "submodule.sub.ignore", "all")
		old := headOf(t, sw.sub)
		res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
		mine := wtMustGit(t, sw.sub, "log", "--all", "--reflog", "-n", "1", "--format=%H", "--grep=^mine$")
		if mine == "" || mine == old {
			t.Fatalf("premise: no commit was made in the submodule while it fetched (%q)", mine)
		}
		assertSubmoduleRefusal(t, sw, res, err, ruleResetBlockedDirty, mine, "submodule sub is at "+shortCommit(mine))
	})
}

// beforeHeadRead runs do right before the nth time that the state read asks for the
// worktree's HEAD.
func beforeHeadRead(t *testing.T, worktree string, nth int, do func()) {
	t.Helper()
	prev, reads := wtReadStateGit, 0
	wtReadStateGit = func(ctx context.Context, dir string, args ...string) (string, error) {
		if args[0] == "rev-parse" && filepath.Clean(dir) == filepath.Clean(worktree) {
			if reads++; reads == nth {
				do()
			}
		}
		return prev(ctx, dir, args...)
	}
	t.Cleanup(func() { wtReadStateGit = prev })
}

// What can still change after the fetch is looked at once more, as late as it can
// be; and a worktree that left the branch even after that is never called reset.
func TestEnsureResetLooksAgainRightBeforeAndAfterTheMove(t *testing.T) {
	const theirs = "someone/else"
	for name, tc := range map[string]struct {
		read int // 1 is the ensure's own, 2 the one after the fetch
		rule string
	}{
		"before": {3, ruleWrongBranch},
		"after":  {4, ruleResetIncomplete},
	} {
		t.Run(name, func(t *testing.T) {
			sw := newSubmoduleWorktree(t, resetTestBranch)
			target := sw.fx.publish(t, func(seed string) { wtMustGit(t, seed, "rm", "-q", "-f", "--cached", "sub") })
			old, oldSub := headOf(t, sw.path), headOf(t, sw.sub)
			beforeHeadRead(t, sw.path, tc.read, func() { wtMustGit(t, sw.path, "switch", "-c", theirs) })
			res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
			assertEnsureRule(t, err, tc.rule)
			if !strings.Contains(err.Error(), theirs) || res.BranchSynced || res.BranchReset {
				t.Fatalf("res = %+v, %v; want %s named and no claim of a reset", res, err, theirs)
			}
			assertNoResetScratch(t, sw.path)
			if tc.rule == ruleResetIncomplete {
				if sha := localBranchSha(t, sw.fx, resetTestBranch); sha != target {
					t.Fatalf("premise: the branch is at %s, want it moved to %s first", sha, target)
				}
				return
			}
			assertNotReset(t, sw.fx, res, old)
			if sha := localBranchSha(t, sw.fx, theirs); sha != old {
				t.Fatalf("%s is at %s, want it left at %s", theirs, sha, old)
			}
			if got := headOf(t, sw.sub); got != oldSub || !isCheckedOut(sw.sub) || statusOf(t, sw.path) != "" {
				t.Fatalf("the submodule is at %s with status %q, want it put back at %s", got, statusOf(t, sw.path), oldSub)
			}
		})
	}
}

// A commit made in a submodule after the last proof, and before its own checkout.
func TestEnsureResetNeverMovesASubmoduleOffANewCommit(t *testing.T) {
	sw := newSubmoduleWorktree(t, resetTestBranch)
	pinned := pushedCommit(t, sw.subSeed, "newer.txt")
	target := sw.fx.publish(t, func(seed string) { recordGitlink(t, seed, "sub", pinned) })
	var mine string
	beforeHeadRead(t, sw.path, 3, func() { mine = sw.commitInSubmodule(t, "mine.txt") }) // right before the move
	res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
	assertEnsureRule(t, err, ruleResetIncomplete)
	if want := "submodule sub is at " + shortCommit(mine) + ", not at " + shortCommit(pinned); !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if res.BranchSynced || res.BranchReset || headOf(t, sw.path) != target || headOf(t, sw.sub) != mine {
		t.Fatalf("res = %+v with the submodule at %s, want it left at %s and no claim of a reset", res, headOf(t, sw.sub), mine)
	}
}

// Windows does not move a folder in which a file is open.
func TestEnsureResetLeavesASubmoduleWhoseFilesAreHeldOpen(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only Windows keeps an open file's folder in place")
	}
	sw := newSubmoduleWorktree(t, resetTestBranch)
	sw.fx.publish(t, func(seed string) { wtMustGit(t, seed, "rm", "-q", "-f", "--cached", "sub") })
	old := headOf(t, sw.sub)
	held, err := os.Open(filepath.Join(sw.sub, "sub.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
	assertSubmoduleRefusal(t, sw, res, err, ruleResetBlockedDirty, old, "submodule sub")
	if strings.Contains(err.Error(), filepath.Base(sw.fx.Base)) {
		t.Fatalf("the refusal names a path of this computer: %v", err)
	}
	if status := statusOf(t, sw.path); status != "" {
		t.Fatalf("status = %q, want everything in place", status)
	}
}

// git refuses a path past Windows' limit unless a configuration allows it, and a
// submodule does not read the one createWorktree sets for the worktree.
func TestEnsureResetChecksOutLongPathsInASubmodule(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only git for Windows has the limit")
	}
	long := filepath.Join(strings.Repeat("d", 100), strings.Repeat("e", 100), "long.txt")
	for name, added := range map[string]bool{"that moves": false, "that is added": true} {
		t.Run(name, func(t *testing.T) {
			sw := newSubmoduleWorktree(t, resetTestBranch)
			commit := pushedCommit(t, sw.subSeed, long)
			target := sw.fx.publish(t, func(seed string) {
				if added {
					declareSubmodule(t, seed, "added", "added", filepath.ToSlash(sw.subRemote), commit)
				} else {
					recordGitlink(t, seed, "sub", commit)
				}
			})
			wtMustGit(t, sw.fx.Base, "config", "--global", "--unset", "core.longpaths")
			t.Cleanup(func() { _, _ = wtGit(context.Background(), sw.fx.Base, "config", "--global", "core.longpaths", "true") })
			res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
			assertResetTo(t, sw.fx, res, err, target)
		})
	}
}

// What a stopped clone leaves holds nothing, and git's status does not show it.
func TestEnsureResetPassesASubmoduleThatWasNeverCloned(t *testing.T) {
	sw := newSubmoduleWorktree(t, resetTestBranch)
	old := headOf(t, sw.sub)
	gitDir := filepath.Join(wtMustGit(t, sw.path, "rev-parse", "--absolute-git-dir"), "modules", "slow")
	wtMustGit(t, sw.path, "init", "-q", "--separate-git-dir", gitDir, filepath.Join(sw.path, "slow"))
	recordGitlink(t, sw.path, "slow", old)
	wtMustGit(t, sw.path, "commit", "-m", "record a submodule")
	pinned := pushedCommit(t, sw.subSeed, "newer.txt")
	target := sw.fx.publish(t, func(seed string) {
		declareSubmodule(t, seed, "slow", "slow", filepath.ToSlash(sw.subRemote), pinned)
	})
	res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
	if err != nil || !res.BranchReset || res.Head != target || res.Dirty {
		t.Fatalf("res = %+v, %v; want the branch moved", res, err)
	}
}

// The repository of a folder committed by accident is in the folder itself, so
// taking the folder out would delete it.
func TestEnsureResetNeverTakesAwayAnEmbeddedRepository(t *testing.T) {
	sw := newSubmoduleWorktree(t, resetTestBranch)
	embedded := filepath.Join(sw.path, "embedded")
	wtMustGit(t, sw.fx.Base, "clone", "-q", sw.subRemote, embedded)
	wtMustGit(t, sw.path, "add", "embedded")
	wtMustGit(t, sw.path, "commit", "-m", "add a repository by accident")
	sw.fx.publish(t, func(string) {})

	res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
	assertSubmoduleRefusal(t, sw, res, err, ruleResetBlockedDirty, headOf(t, sw.sub), "submodule embedded")
	if !isGitDirectory(filepath.Join(embedded, ".git")) {
		t.Fatal("the embedded repository is gone")
	}
}

func TestEnsureResetWhereTheTargetHasNoSubmodule(t *testing.T) {
	for name, tc := range map[string]struct {
		files []string
	}{
		"removed":                      {},
		"replaced by a file":           {files: []string{"sub"}},
		"replaced by files of its own": {files: []string{"sub/other.txt", "sub/sub.txt"}},
	} {
		t.Run(name, func(t *testing.T) {
			sw := newSubmoduleWorktree(t, resetTestBranch)
			target := sw.fx.publish(t, func(seed string) {
				wtMustGit(t, seed, "rm", "-q", "-f", "--cached", "sub", ".gitmodules")
				for _, p := range []string{"sub", ".gitmodules"} {
					if err := os.RemoveAll(filepath.Join(seed, p)); err != nil {
						t.Fatal(err)
					}
				}
				for _, f := range tc.files {
					wtWrite(t, filepath.Join(seed, filepath.FromSlash(f)), "a file now\n")
				}
				wtMustGit(t, seed, "add", "-A")
			})
			res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
			assertResetTo(t, sw.fx, res, err, target)
			if _, err := os.Lstat(sw.sub); len(tc.files) == 0 && !os.IsNotExist(err) {
				t.Fatalf("the removed submodule's folder is still there (%v)", err)
			}
			for _, f := range tc.files {
				if body, err := os.ReadFile(filepath.Join(sw.path, filepath.FromSlash(f))); err != nil || strings.TrimSpace(string(body)) != "a file now" {
					t.Fatalf("%s reads %q, %v", f, body, err)
				}
			}
			assertRemovable(t, sw.fx)
		})
	}
}

// A move git could not make leaves the submodule it was to take out as it was.
func TestEnsureResetPutsASubmoduleBackWhenTheBranchDidNotMove(t *testing.T) {
	sw := newSubmoduleWorktree(t, resetTestBranch)
	sw.fx.publish(t, func(seed string) { wtMustGit(t, seed, "rm", "-q", "-f", "--cached", "sub") })
	lock := gitIndexOf(t, sw.path) + ".lock"
	wtWrite(t, lock, "")
	old := headOf(t, sw.sub)

	_, err := ensureWorktree(context.Background(), sw.fx.resetReq())
	assertEnsureRule(t, err, ruleResetIncomplete)
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if got := headOf(t, sw.sub); got != old || !isCheckedOut(sw.sub) || statusOf(t, sw.path) != "" {
		t.Fatalf("the submodule is at %s with status %q, want it put back at %s", got, statusOf(t, sw.path), old)
	}
	assertNoResetScratch(t, sw.path)
}

func TestEnsureResetChecksOutASubmoduleTheTargetAdds(t *testing.T) {
	nw := newNestedSubmoduleWorktree(t, resetTestBranch)
	// One with a submodule of its own, and a url relative to the superproject's.
	nested := headOf(t, filepath.Join(nw.fx.Base, "sub-seed"))
	_, _, plain := newSubmoduleRemote(t, nw.fx, "plain")
	target := nw.fx.publish(t, func(seed string) {
		declareSubmodule(t, seed, "libs/added", "libs/added", filepath.ToSlash(filepath.Join(nw.fx.Base, "sub.git")), nested)
		declareSubmodule(t, seed, "plain", "plain", "../plain.git", plain)
	})

	res, err := ensureWorktree(context.Background(), nw.fx.resetReq())
	assertResetTo(t, nw.fx, res, err, target)
	for path, want := range map[string]string{"libs/added/sub.txt": nested, "libs/added/inner/inner.txt": headOf(t, nw.inner), "plain/plain.txt": plain} {
		file := filepath.Join(nw.path, filepath.FromSlash(path))
		if _, err := os.Stat(file); err != nil || headOf(t, filepath.Dir(file)) != want {
			t.Fatalf("%s: %v, want it checked out at %s", path, err, want)
		}
	}
	assertRemovable(t, nw.fx)
}

func TestEnsureResetRefusesAnAddedSubmoduleItCannotClone(t *testing.T) {
	sw := newSubmoduleWorktree(t, resetTestBranch)
	old := headOf(t, sw.sub)
	sw.fx.publish(t, func(seed string) {
		declareSubmodule(t, seed, "private", "private", filepath.ToSlash(filepath.Join(sw.fx.Base, "no-access.git")), old)
	})
	res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
	assertSubmoduleRefusal(t, sw, res, err, ruleResetBlockedFetchFailed, old, "submodule private")
}

// The discarded branch had removed the submodule, or moved it, so its repository
// is still in the worktree's record.
func TestEnsureResetUsesTheRepositoryOfASubmoduleItHadBefore(t *testing.T) {
	t.Run("removed by the old branch", func(t *testing.T) {
		nw := newNestedSubmoduleWorktree(t, resetTestBranch)
		subHead, innerHead := headOf(t, nw.sub), headOf(t, nw.inner)
		wtMustGit(t, nw.path, "rm", "-q", "-f", "sub")
		wtMustGit(t, nw.path, "commit", "-m", "remove the submodule")
		target := nw.fx.publish(t, func(string) {})
		// Nothing is needed from either remote.
		for _, remote := range []string{"sub.git", "inner.git"} {
			if err := os.Rename(filepath.Join(nw.fx.Base, remote), filepath.Join(nw.fx.Base, "gone-"+remote)); err != nil {
				t.Fatal(err)
			}
		}
		res, err := ensureWorktree(context.Background(), nw.fx.resetReq())
		assertResetTo(t, nw.fx, res, err, target)
		if headOf(t, nw.sub) != subHead || headOf(t, nw.inner) != innerHead {
			t.Fatalf("sub is at %s and inner at %s, want %s and %s", headOf(t, nw.sub), headOf(t, nw.inner), subHead, innerHead)
		}
	})
	t.Run("at another path in the target", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, resetTestBranch)
		pinned := pushedCommit(t, sw.subSeed, "newer.txt")
		target := sw.fx.publish(t, func(seed string) {
			wtMustGit(t, seed, "rm", "-q", "-f", "--cached", "sub")
			wtMustGit(t, seed, "config", "--file", ".gitmodules", "submodule.sub.path", "libs/sub")
			wtMustGit(t, seed, "add", ".gitmodules")
			recordGitlink(t, seed, "libs/sub", pinned)
		})
		res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
		assertResetTo(t, sw.fx, res, err, target)
		if got := headOf(t, filepath.Join(sw.path, "libs", "sub")); got != pinned {
			t.Fatalf("libs/sub is at %s, want %s", got, pinned)
		}
		if _, err := os.Lstat(sw.sub); !os.IsNotExist(err) {
			t.Fatalf("the old folder is still there (%v)", err)
		}
		assertRemovable(t, sw.fx)
	})
	t.Run("where the target has a file for its folder", func(t *testing.T) {
		sw := newSubmoduleWorktree(t, resetTestBranch)
		old := headOf(t, sw.sub)
		if err := os.Mkdir(filepath.Join(sw.path, "libs"), 0o755); err != nil {
			t.Fatal(err)
		}
		wtMustGit(t, sw.path, "mv", "sub", "libs/sub")
		wtMustGit(t, sw.path, "commit", "-m", "move the submodule")
		target := sw.fx.publish(t, func(seed string) {
			wtWrite(t, filepath.Join(seed, "libs"), "a file\n")
			wtMustGit(t, seed, "add", "libs")
		})
		res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
		assertResetTo(t, sw.fx, res, err, target)
		if got := headOf(t, sw.sub); got != old {
			t.Fatalf("the submodule is at %s, want %s", got, old)
		}
	})
	for name, pushed := range map[string]bool{"which holds an unpushed commit": false,
		"which holds a commit the fetch shows to be on no remote": true} {
		t.Run(name, func(t *testing.T) {
			sw := newSubmoduleWorktree(t, resetTestBranch)
			commit := sw.commitInSubmodule(t, "work.txt")
			gitDir := wtMustGit(t, sw.sub, "rev-parse", "--absolute-git-dir")
			if pushed {
				wtMustGit(t, sw.sub, "push", "origin", "HEAD:refs/heads/regenerated")
			}
			wtMustGit(t, sw.path, "rm", "-q", "-f", "sub")
			wtMustGit(t, sw.path, "commit", "-m", "remove the submodule")
			pinned := pushedCommit(t, sw.subSeed, "newer.txt")
			wtMustGit(t, sw.subSeed, "push", "--force", "origin", "main:refs/heads/regenerated")
			sw.fx.publish(t, func(seed string) { recordGitlink(t, seed, "sub", pinned) })
			_, err := ensureWorktree(context.Background(), sw.fx.resetReq())
			assertEnsureRule(t, err, ruleResetBlockedDirty)
			if got := wtMustGit(t, sw.path, "--git-dir="+gitDir, "rev-parse", "HEAD"); got != commit {
				t.Fatalf("the repository is at %s, want the unpushed %s", got, commit)
			}
		})
	}
}

func TestEnsureResetMovesNestedSubmodules(t *testing.T) {
	// nestedTarget is a target whose sub records another inner.
	nestedTarget := func(t *testing.T, nw nestedSubmoduleWorktree, change func(subSeed string)) string {
		t.Helper()
		subSeed := filepath.Join(nw.fx.Base, "sub-seed")
		change(subSeed)
		wtMustGit(t, subSeed, "commit", "-m", "another inner")
		wtMustGit(t, subSeed, "push", "origin", "main")
		return nw.fx.publish(t, func(seed string) { recordGitlink(t, seed, "sub", headOf(t, subSeed)) })
	}
	t.Run("to another commit", func(t *testing.T) {
		nw := newNestedSubmoduleWorktree(t, resetTestBranch)
		pinned := pushedCommit(t, nw.innerSeed, "newer.txt")
		target := nestedTarget(t, nw, func(subSeed string) { recordGitlink(t, subSeed, "inner", pinned) })
		res, err := ensureWorktree(context.Background(), nw.fx.resetReq())
		assertResetTo(t, nw.fx, res, err, target)
		if got := headOf(t, nw.inner); got != pinned {
			t.Fatalf("inner is at %s, want %s", got, pinned)
		}
		assertRemovable(t, nw.fx)
	})
	t.Run("away", func(t *testing.T) {
		nw := newNestedSubmoduleWorktree(t, resetTestBranch)
		target := nestedTarget(t, nw, func(subSeed string) { wtMustGit(t, subSeed, "rm", "-q", "-f", "--cached", "inner") })
		res, err := ensureWorktree(context.Background(), nw.fx.resetReq())
		assertResetTo(t, nw.fx, res, err, target)
		if _, err := os.Lstat(nw.inner); !os.IsNotExist(err) {
			t.Fatalf("inner's folder is still there (%v)", err)
		}
		assertRemovable(t, nw.fx)
	})
	t.Run("with its parent, unless it holds work", func(t *testing.T) {
		nw := newNestedSubmoduleWorktree(t, resetTestBranch)
		at := headOf(t, nw.inner)
		wtMustGit(t, nw.inner, "switch", "-c", "side")
		commit := commitIn(t, nw.inner, "work.txt")
		wtMustGit(t, nw.inner, "checkout", "--detach", at)
		target := nw.fx.publish(t, func(seed string) { wtMustGit(t, seed, "rm", "-q", "-f", "--cached", "sub") })
		_, err := ensureWorktree(context.Background(), nw.fx.resetReq())
		assertEnsureRule(t, err, ruleResetBlockedDirty)
		if !strings.Contains(err.Error(), "sub/inner") {
			t.Fatalf("the refusal does not name the nested submodule: %v", err)
		}
		wtMustGit(t, nw.inner, "push", "origin", commit+":refs/heads/side")
		res, err := ensureWorktree(context.Background(), nw.fx.resetReq())
		assertResetTo(t, nw.fx, res, err, target)
		assertRemovable(t, nw.fx)
	})
}

// The gates of a new worktree's submodules, decided before anything moves.
func TestEnsureResetKeepsToTheSubmoduleGates(t *testing.T) {
	off := false
	for name, tc := range map[string]struct {
		req     func(t *testing.T, req *worktreeEnsureRequest)
		folder  bool
		refusal string
	}{
		"the request leaves them out": {refusal: submoduleReasonDisabled,
			req: func(_ *testing.T, req *worktreeEnsureRequest) { req.Submodules = &off }},
		"an unpatched git, enforced": {refusal: submoduleReasonGitUnpatched,
			req: func(t *testing.T, req *worktreeEnsureRequest) {
				pinWorktreeGitVersion(t, "2.40.0", true)
				req.EnforceGitFloor = true
			}},
		"an unpatched git": {req: func(t *testing.T, _ *worktreeEnsureRequest) { pinWorktreeGitVersion(t, "2.40.0", true) }},
		"a .gitmodules that is a folder": {refusal: submoduleReasonNotAFile, folder: true,
			req: func(*testing.T, *worktreeEnsureRequest) {}},
	} {
		t.Run(name, func(t *testing.T) {
			sw := newSubmoduleWorktree(t, resetTestBranch)
			old := headOf(t, sw.sub)
			pinned := pushedCommit(t, sw.subSeed, "newer.txt")
			target := sw.fx.publish(t, func(seed string) {
				recordGitlink(t, seed, "sub", pinned)
				if tc.folder {
					blob := wtMustGit(t, seed, "rev-parse", ":.gitmodules")
					wtMustGit(t, seed, "rm", "-q", "--cached", ".gitmodules")
					wtMustGit(t, seed, "update-index", "--add", "--cacheinfo", "100644,"+blob+",.gitmodules/file")
				}
			})
			req := sw.fx.resetReq()
			tc.req(t, &req)
			res, err := ensureWorktree(context.Background(), req)
			if tc.refusal != "" {
				assertSubmoduleRefusal(t, sw, res, err, ruleResetBlockedDirty, old, tc.refusal)
				return
			}
			assertResetTo(t, sw.fx, res, err, target)
			if !slices.ContainsFunc(res.Notes, func(n string) bool { return strings.HasPrefix(n, submoduleReasonGitUnpatched) }) {
				t.Fatalf("notes = %q, want the unpatched git named", res.Notes)
			}
		})
	}
}

// A worktree without its submodules checked out is reset without them.
func TestEnsureResetLeavesSubmodulesOutThatAreNotCheckedOut(t *testing.T) {
	sw := newSubmoduleWorktree(t, resetTestBranch)
	wtMustGit(t, sw.path, "submodule", "deinit", "-f", "sub")
	pinned := commitIn(t, sw.subSeed, "never-pushed.txt")
	target := sw.fx.publish(t, func(seed string) {
		recordGitlink(t, seed, "sub", pinned)
		declareSubmodule(t, seed, "private", "private", filepath.ToSlash(filepath.Join(sw.fx.Base, "no-access.git")), pinned)
	})
	req := sw.fx.resetReq()
	off := false
	req.Submodules = &off
	res, err := ensureWorktree(context.Background(), req)
	if err != nil || !res.BranchReset || res.Head != target || res.Dirty || isCheckedOut(sw.sub) {
		t.Fatalf("res = %+v, %v; want the branch moved and no submodule checked out", res, err)
	}
}

// stoppedReset is a reset that moved the branch and could not move the submodule:
// a git that was stopped left its index lock there.
func stoppedReset(t *testing.T) (sw submoduleWorktree, old, pinned, target string) {
	t.Helper()
	sw = newSubmoduleWorktree(t, resetTestBranch)
	old = headOf(t, sw.sub)
	pinned = pushedCommit(t, sw.subSeed, "newer.txt")
	target = sw.fx.publish(t, func(seed string) { recordGitlink(t, seed, "sub", pinned) })
	lock := gitIndexOf(t, sw.sub) + ".lock"
	wtWrite(t, lock, "")
	res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
	assertEnsureRule(t, err, ruleResetIncomplete)
	if res.BranchSynced || res.BranchReset || !strings.Contains(err.Error(), "submodule sub is at "+shortCommit(old)) {
		t.Fatalf("res = %+v, %v; want the submodule named and no claim of a reset", res, err)
	}
	if headOf(t, sw.path) != target || headOf(t, sw.sub) != old {
		t.Fatal("premise: the branch should have moved and the submodule not")
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	return sw, old, pinned, target
}

func TestEnsureFinishesTheSubmodulesOfAStoppedReset(t *testing.T) {
	assertFinished := func(t *testing.T, sw submoduleWorktree, res worktreeEnsureResult, err error, target, pinned string) {
		t.Helper()
		if err != nil || !res.BranchSynced || res.BranchReset || res.Head != target || res.Dirty || statusOf(t, sw.path) != "" {
			t.Fatalf("res = %+v, %v; want it clean and synced at %s", res, err, target)
		}
		if got := headOf(t, sw.sub); got != pinned {
			t.Fatalf("the submodule is at %s, want %s", got, pinned)
		}
		if !slices.Contains(res.Notes, "finished the submodules an earlier branch reset left behind: sub") {
			t.Fatalf("notes = %q, want what was finished named", res.Notes)
		}
	}
	t.Run("at the target", func(t *testing.T) {
		sw, _, pinned, target := stoppedReset(t)
		res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
		assertFinished(t, sw, res, err, target, pinned)
	})
	t.Run("and then moves on to a newer target", func(t *testing.T) {
		sw, _, pinned, _ := stoppedReset(t)
		newer := sw.fx.publish(t, func(string) {})
		res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
		if err != nil || !res.BranchReset || res.Head != newer || res.Dirty || headOf(t, sw.sub) != pinned {
			t.Fatalf("res = %+v, %v; want the submodule finished and the branch at %s", res, err, newer)
		}
	})
	for name, pointer := range map[string]bool{"one the target adds, before its checkout": false,
		"one the target adds, in its checkout": true} {
		t.Run(name, func(t *testing.T) {
			sw := newSubmoduleWorktree(t, resetTestBranch)
			old := headOf(t, sw.sub)
			lock := gitIndexOf(t, sw.sub) + ".lock"
			wtMustGit(t, sw.path, "rm", "-q", "-f", "sub")
			wtMustGit(t, sw.path, "commit", "-m", "remove the submodule")
			target := sw.fx.publish(t, func(string) {})
			wtWrite(t, lock, "")
			_, err := ensureWorktree(context.Background(), sw.fx.resetReq())
			assertEnsureRule(t, err, ruleResetIncomplete)
			if !onlyGitFile(sw.sub) {
				t.Fatal("premise: git should have left the .git file alone in the folder")
			}
			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			if !pointer {
				if err := os.Remove(filepath.Join(sw.sub, ".git")); err != nil {
					t.Fatal(err)
				}
			}
			res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
			assertFinished(t, sw, res, err, target, old)
		})
	}
	t.Run("not once the worktree is on another branch", func(t *testing.T) {
		sw, old, _, _ := stoppedReset(t)
		beforeHeadRead(t, sw.path, 2, func() { wtMustGit(t, sw.path, "switch", "-c", "someone/else") }) // 1 is the ensure's own read
		res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
		assertEnsureRule(t, err, ruleWrongBranch)
		if res.BranchSynced || headOf(t, sw.sub) != old {
			t.Fatalf("res = %+v, want the submodule left and no claim of a sync", res)
		}
	})
	t.Run("not one somebody committed in meanwhile", func(t *testing.T) {
		sw, _, _, target := stoppedReset(t)
		var mine string
		beforeHeadRead(t, sw.path, 2, func() { mine = sw.commitInSubmodule(t, "mine.txt") })
		res, err := ensureWorktree(context.Background(), sw.fx.resetReq())
		if err == nil || worktreePolicyRuleOf(err) != "" || res.BranchSynced || headOf(t, sw.sub) != mine {
			t.Fatalf("res = %+v, %v; want an error without a rule, and the submodule left at %s", res, err, mine)
		}
		// From then on it is somebody's.
		res, err = ensureWorktree(context.Background(), sw.fx.resetReq())
		if err != nil || !res.BranchSynced || res.Head != target || headOf(t, sw.sub) != mine {
			t.Fatalf("again = %+v, %v; want the answer of a branch at its target", res, err)
		}
	})
	t.Run("not while they may not be touched", func(t *testing.T) {
		sw, old, _, _ := stoppedReset(t)
		req := sw.fx.resetReq()
		off := false
		req.Submodules = &off
		res, err := ensureWorktree(context.Background(), req)
		assertEnsureRule(t, err, ruleResetIncomplete)
		if res.BranchSynced || headOf(t, sw.sub) != old {
			t.Fatalf("res = %+v, want the submodule left and no claim of a sync", res)
		}
	})
}

// What an earlier reset did not leave that way is somebody's, and is answered as a
// branch at its target always was.
func TestEnsureNeverFinishesASubmoduleSomebodyMoved(t *testing.T) {
	for name, somebody := range map[string]func(t *testing.T, sw submoduleWorktree){
		"to another commit, which is pushed": func(t *testing.T, sw submoduleWorktree) {
			other := wtMustGit(t, sw.sub, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "on purpose")
			wtMustGit(t, sw.sub, "push", "-q", "origin", other+":refs/heads/on-purpose")
			wtMustGit(t, sw.sub, "checkout", "-q", "--detach", other)
		},
		"back, once the reset had finished": func(t *testing.T, sw submoduleWorktree) {
			old := headOf(t, sw.sub)
			if res, err := ensureWorktree(context.Background(), sw.fx.resetReq()); err != nil || res.Dirty {
				t.Fatalf("premise: res = %+v, %v; want the reset finished", res, err)
			}
			wtMustGit(t, sw.sub, "checkout", "-q", "--detach", old)
		},
		"an edit in it":    func(t *testing.T, sw submoduleWorktree) { wtWrite(t, filepath.Join(sw.sub, "sub.txt"), "edited\n") },
		"a new file in it": func(t *testing.T, sw submoduleWorktree) { wtWrite(t, filepath.Join(sw.sub, "new.txt"), "new\n") },
	} {
		t.Run(name, func(t *testing.T) {
			sw, _, _, _ := stoppedReset(t)
			somebody(t, sw)
			at, files := headOf(t, sw.sub), wtMustGitRaw(t, sw.sub, "status", "--porcelain")
			// The answer does not change where submodules may not be touched either.
			off := false
			for _, submodules := range []*bool{&off, nil} {
				req := sw.fx.resetReq()
				req.Submodules = submodules
				res, err := ensureWorktree(context.Background(), req)
				if err != nil || !res.BranchSynced || res.BranchReset || !res.Dirty {
					t.Fatalf("res = %+v, %v; want the answer of a branch at its target", res, err)
				}
				if headOf(t, sw.sub) != at || wtMustGitRaw(t, sw.sub, "status", "--porcelain") != files {
					t.Fatal("the submodule was touched")
				}
			}
		})
	}
}

// Only what this call refreshed shows that a remote holds the old tip. Another
// remote's tracking ref may name a branch that is long gone there.
func TestEnsureResetSavesATipOnlyAnotherRemotesTrackingRefHolds(t *testing.T) {
	for _, other := range []string{"fork", "origin/fork"} {
		t.Run(other, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			_, oldTip, target := fx.regenerated(t)
			bare := filepath.Join(fx.Base, "fork.git")
			wtMustGit(t, fx.Base, "init", "-q", "--bare", bare)
			wtMustGit(t, fx.MainRepo, "config", "remote."+other+".url", bare)
			wtMustGit(t, fx.MainRepo, "config", "remote."+other+".fetch", "+refs/heads/*:refs/remotes/"+other+"/*")
			wtMustGit(t, fx.MainRepo, "push", other, oldTip+":refs/heads/theirs")
			wtMustGit(t, bare, "update-ref", "-d", "refs/heads/theirs")
			if held := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/remotes/"+other+"/theirs"); held != oldTip {
				t.Fatalf("premise: the other remote's tracking ref is at %s, want %s", held, oldTip)
			}

			res, err := ensureWorktree(context.Background(), fx.resetReq())
			if err != nil || !res.BranchReset || res.Head != target || res.RescueBranch != fx.rescueRef() {
				t.Fatalf("res = %+v, %v; want the old tip saved", res, err)
			}
			if sha := localBranchSha(t, fx, fx.rescueRef()); sha != oldTip {
				t.Fatalf("the rescue branch is at %q, want %s", sha, oldTip)
			}
		})
	}
}
