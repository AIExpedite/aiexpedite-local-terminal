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

// The words are shared-constants WORKTREE_ENSURE_REFUSAL_RULES, which Go cannot import.
func TestWorktreeBranchNameRefusalContract(t *testing.T) {
	for got, want := range map[string]string{
		ruleBranchDiffersInCapitals: "branch_differs_in_capitals",
		ruleBranchNameInTheWay:      "branch_name_in_the_way",
		ruleBranchWithoutCommit:     "branch_without_commit",
		ruleDefaultBranchUnknown:    "default_branch_unknown",
	} {
		if got != want {
			t.Errorf("rule = %q, want %q", got, want)
		}
	}
}

// foldsHere reports whether the disk of fx takes two names that differ in capitals for one.
func foldsHere(fx wtFixture) bool { return foldsBranchNames(filepath.Join(fx.MainRepo, ".git")) }

// needFoldingDisk skips a test of what only happens on such a disk.
func needFoldingDisk(t *testing.T, fx wtFixture) {
	t.Helper()
	if !foldsHere(fx) {
		t.Skip("this disk tells capitals apart")
	}
}

// putOnRemote gives the remote a branch at its default one, in whatever capitals the
// remote has others: a server keeps them apart, and packed this disk does too.
func (fx wtFixture) putOnRemote(t *testing.T, branches ...string) {
	t.Helper()
	for _, b := range branches {
		wtMustGit(t, fx.Remote, "update-ref", "refs/heads/"+b, "refs/heads/"+fx.Default)
		wtMustGit(t, fx.Remote, "pack-refs", "--all")
	}
}

func refuses(t *testing.T, fx wtFixture, req worktreeEnsureRequest, rule string, says ...string) {
	t.Helper()
	before := wtMustGit(t, fx.MainRepo, "for-each-ref", "refs/heads")
	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, rule)
	for _, want := range says {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q: %v", want, err)
		}
	}
	assertNothingCreatedAt(t, fx, req.Path, "")
	if after := wtMustGit(t, fx.MainRepo, "for-each-ref", "refs/heads"); after != before {
		t.Errorf("the branches changed:\n%s\nwere:\n%s", after, before)
	}
}

func hasNote(res worktreeEnsureResult, parts ...string) bool {
	return slices.ContainsFunc(res.Notes, func(n string) bool {
		return !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(n, p) })
	})
}

func mustEnsureRes(t *testing.T, req worktreeEnsureRequest) worktreeEnsureResult {
	t.Helper()
	res, err := ensureWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("ensureWorktree: %v", err)
	}
	return res
}

func TestEnsureRefusesABranchThatDiffersInCapitals(t *testing.T) {
	for name, tc := range map[string]struct {
		arrange func(t *testing.T, fx wtFixture)
		branch  string
		says    []string
	}{
		"the main folder is on it": {func(t *testing.T, fx wtFixture) { wtMustGit(t, fx.MainRepo, "switch", "-c", "Feature/Mine") }, "feature/mine",
			[]string{`already has the branch "Feature/Mine"`, "git branch -m Feature/Mine <new name>"}},
		"nothing is on it": {func(t *testing.T, fx wtFixture) { wtMustGit(t, fx.MainRepo, "branch", "Feature/Mine") }, "feature/mine",
			[]string{`already has the branch "Feature/Mine"`}},
		"git has packed it": {func(t *testing.T, fx wtFixture) {
			wtMustGit(t, fx.MainRepo, "branch", "Feature/Mine")
			wtMustGit(t, fx.MainRepo, "pack-refs", "--all")
		}, "feature/mine", []string{`already has the branch "Feature/Mine"`}},
		"only the folder differs, and it is checked out": {func(t *testing.T, fx wtFixture) {
			wtMustGit(t, fx.MainRepo, "branch", "Feature/Login")
			wtMustGit(t, fx.MainRepo, "switch", "-c", "Feature/mine")
		}, "feature/mine", []string{`already has the branch "Feature/mine"`}},
		"a letter with a mark": {func(t *testing.T, fx wtFixture) { wtMustGit(t, fx.MainRepo, "branch", "feature/Öl") }, "feature/öl",
			[]string{`already has the branch "feature/Öl"`}},
		"only the remote has it": {func(t *testing.T, fx wtFixture) { fx.putOnRemote(t, "Feature/Mine") }, "feature/mine",
			[]string{`origin already has the branch "Feature/Mine"`, "on origin"}},
		"the remote has both": {func(t *testing.T, fx wtFixture) {
			for _, b := range []string{"Feature/Mine", "feature/mine"} {
				fx.putOnRemote(t, b)
				wtMustGit(t, fx.MainRepo, "fetch", "origin")
				wtMustGit(t, fx.MainRepo, "pack-refs", "--all")
			}
		}, "feature/mine",
			[]string{`origin has both "Feature/Mine" and "feature/mine"`}},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			tc.arrange(t, fx)
			if foldsHere(fx) {
				refuses(t, fx, fx.fetchingReq(tc.branch), ruleBranchDiffersInCapitals, tc.says...)
				return
			}
			// This disk keeps the two apart, so there is nothing to refuse.
			res := mustEnsureRes(t, fx.fetchingReq(tc.branch))
			if res.Branch != tc.branch || hasNote(res, "Windows and Mac") != strings.Contains(name, "remote") {
				t.Errorf("branch %q, notes %q", res.Branch, res.Notes)
			}
		})
	}
}

// Git's other way to keep branches is no folder of files, so it tells capitals apart on
// every disk.
func TestEnsureTakesABranchThatDiffersInCapitalsWithoutFiles(t *testing.T) {
	fx := newWorktreeFixture(t)
	if _, err := personsGit(fx.MainRepo, "refs", "migrate", "--ref-format=reftable"); err != nil {
		t.Skipf("this git cannot keep branches that way: %v", err)
	}
	wtMustGit(t, fx.MainRepo, "switch", "-c", "Feature/Mine")
	theirs := commitIn(t, fx.MainRepo, "theirs.txt")
	res := mustEnsureRes(t, fx.fetchingReq("feature/mine"))
	if res.Branch != "feature/mine" || res.Head == theirs {
		t.Errorf("res = %+v, want its own branch at the base", res)
	}
	commitIn(t, res.Path, "ours.txt")
	if now := wtMustGit(t, fx.MainRepo, "rev-parse", "HEAD"); now != theirs {
		t.Errorf("the person's branch moved to %s", now)
	}
}

// To refuse it would strand the work in it.
func TestEnsureAnswersAStandingFolderWhateverOtherNamesThereAre(t *testing.T) {
	fx := newWorktreeFixture(t)
	first := mustEnsureRes(t, fx.fetchingReq("feature/mine"))
	fx.putOnRemote(t, "Feature/Mine")
	again := mustEnsureRes(t, fx.fetchingReq("feature/mine"))
	if again.Created || again.Head != first.Head || again.Branch != "feature/mine" {
		t.Errorf("again = %+v", again)
	}
}

func TestEnsureRefusesABranchNameInTheWay(t *testing.T) {
	t.Run("a branch called feature", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		wtMustGit(t, fx.MainRepo, "branch", "feature")
		refuses(t, fx, fx.fetchingReq("feature/x-1a2b3c"), ruleBranchNameInTheWay,
			`This clone has a branch named "feature", and git cannot keep "feature/x-1a2b3c" beside it.`, "git branch -m feature <new name>")
	})
	t.Run("a branch below it", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		wtMustGit(t, fx.MainRepo, "branch", "team/x/y")
		refuses(t, fx, fx.fetchingReq("team/x"), ruleBranchNameInTheWay, `named "team/x/y"`, `keep "team/x" beside it`)
	})
	t.Run("in other capitals", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		wtMustGit(t, fx.MainRepo, "branch", "Feature")
		if foldsHere(fx) {
			refuses(t, fx, fx.fetchingReq("feature/x"), ruleBranchNameInTheWay, `named "Feature"`)
		} else if res := mustEnsureRes(t, fx.fetchingReq("feature/x")); !res.Created {
			t.Errorf("res = %+v", res)
		}
	})
	t.Run("on the remote", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		fx.putOnRemote(t, "team")
		refuses(t, fx, fx.fetchingReq("team/x"), ruleBranchNameInTheWay, `origin has a branch named "team"`, "could never be pushed")
	})
	t.Run("on the remote when it was last asked", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		fx.putOnRemote(t, "team")
		wtMustGit(t, fx.MainRepo, "fetch", "origin")
		res := mustEnsureRes(t, fx.ensureReq("team/x"))
		if !res.Created || !hasNote(res, `origin had a branch named "team"`) {
			t.Errorf("created %v, notes %q", res.Created, res.Notes)
		}
	})
	t.Run("a name that only starts alike", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		wtMustGit(t, fx.MainRepo, "branch", "feature-old")
		wtMustGit(t, fx.MainRepo, "branch", "feature/xy")
		if res := mustEnsureRes(t, fx.fetchingReq("feature/x")); !res.Created || len(res.Notes) != 0 {
			t.Errorf("res = %+v", res)
		}
	})
}

// ─── a branch that lost its name ────────────────────────────────────────────

const lostBranch = "feature/x-1a2b3c"

// besideLogin is a worktree with one commit on lostBranch, in a clone that also has
// Feature/Login, after git packed its branches. It returns that commit.
func (fx wtFixture) besideLogin(t *testing.T) (worktreeEnsureResult, string) {
	t.Helper()
	wtMustGit(t, fx.MainRepo, "branch", "Feature/Login")
	res := mustEnsureRes(t, fx.fetchingReq(lostBranch))
	if !hasNote(res, lostBranch, `Rename "Feature/Login"`) {
		t.Errorf("notes at its making = %q", res.Notes)
	}
	work := commitIn(t, res.Path, "work.txt")
	fx.pack(t, res.Path)
	return res, work
}

// pack is git's own clean-up, and checks that the worktree's branch lost its name by it.
func (fx wtFixture) pack(t *testing.T, worktree string) {
	t.Helper()
	wtMustGit(t, fx.MainRepo, "pack-refs", "--all", "--prune")
	if head, err := personsGit(worktree, "rev-parse", "--verify", "-q", "HEAD"); err == nil {
		t.Fatalf("premise: the worktree still has its commit %s", head)
	}
}

func TestEnsurePutsALostBranchBack(t *testing.T) {
	fx := newWorktreeFixture(t)
	needFoldingDisk(t, fx)
	first, work := fx.besideLogin(t)
	for range 2 {
		// Somebody goes on with the other branch, so its folder is there again.
		wtMustGit(t, fx.MainRepo, "update-ref", "refs/heads/Feature/Login", work)
		res := mustEnsureRes(t, fx.fetchingReq(lostBranch))
		if res.Head != work || res.Dirty || res.Branch != lostBranch {
			t.Fatalf("res = %+v, want it clean at %s", res, work)
		}
		if !hasNote(res, `stored the branch "feature/x-1a2b3c" as "Feature/x-1a2b3c"`, `also has "Feature/Login"`, "no commit was lost") {
			t.Errorf("notes = %q", res.Notes)
		}
		again := mustEnsureRes(t, fx.fetchingReq(lostBranch))
		if again.Head != work || hasNote(again, "put back") {
			t.Errorf("the next ensure: %+v", again)
		}
		work = commitIn(t, first.Path, work[:6]+".txt")
		fx.pack(t, first.Path)
	}
}

// git's own clean-up, whole.
func TestEnsurePutsABranchBackAfterGitsCleanUp(t *testing.T) {
	fx := newWorktreeFixture(t)
	needFoldingDisk(t, fx)
	wtMustGit(t, fx.MainRepo, "branch", "Feature/Login")
	path := mustEnsureRes(t, fx.fetchingReq(lostBranch)).Path
	work := commitIn(t, path, "work.txt")
	wtMustGit(t, fx.MainRepo, "gc", "--quiet")
	if res := mustEnsureRes(t, fx.fetchingReq(lostBranch)); res.Head != work || res.Dirty || !hasNote(res, "put back") {
		t.Errorf("res = %+v", res)
	}
}

func TestEnsureJoinsACommitMadeOnALostBranch(t *testing.T) {
	fx := newWorktreeFixture(t)
	needFoldingDisk(t, fx)
	first, work := fx.besideLogin(t)
	later := commitIn(t, first.Path, "later.txt")
	if parents := wtMustGit(t, first.Path, "rev-list", "--parents", "-n", "1", later); parents != later {
		t.Fatalf("premise: the commit has a history: %s", parents)
	}
	res := mustEnsureRes(t, fx.fetchingReq(lostBranch))
	if res.Head != work || !slices.Equal(res.DirtyPaths, []string{"A  later.txt"}) {
		t.Errorf("res = %+v, want %s with the later file as a change", res, work)
	}
	saved := fx.rescueRef()
	if sha := localBranchSha(t, fx, saved); sha != later || !hasNote(res, "The earlier commits are back", saved) {
		t.Errorf("%s is at %q, want %s; notes %q", saved, sha, later, res.Notes)
	}
	if text, err := os.ReadFile(filepath.Join(first.Path, "later.txt")); err != nil || string(text) != "later.txt\n" {
		t.Errorf("later.txt = %q, %v", text, err)
	}
	// It is not done again, also not after one more commit.
	if again := mustEnsureRes(t, fx.fetchingReq(lostBranch)); again.Head != work || hasNote(again, "earlier commits") {
		t.Errorf("again = %+v", again)
	}
	next := commitIn(t, first.Path, "next.txt")
	if again := mustEnsureRes(t, fx.fetchingReq(lostBranch)); again.Head != next || again.Dirty {
		t.Errorf("after the next commit: %+v", again)
	}
}

func TestEnsureRefusesABranchWithoutACommit(t *testing.T) {
	record := func(t *testing.T, fx wtFixture, path string) string {
		t.Helper()
		if dir := worktreeRecordOf(fx.MainRepo, path); dir != "" {
			return dir
		}
		t.Fatal("the worktree has no record")
		return ""
	}
	for name, tc := range map[string]struct {
		folding bool
		breakIt func(t *testing.T, fx wtFixture) string
	}{
		"the folder has no log": {true, func(t *testing.T, fx wtFixture) string {
			res, _ := fx.besideLogin(t)
			if err := os.Remove(filepath.Join(record(t, fx, res.Path), "logs", "HEAD")); err != nil {
				t.Fatal(err)
			}
			return res.Path
		}},
		"no branch holds the commit": {true, func(t *testing.T, fx wtFixture) string {
			res, _ := fx.besideLogin(t)
			wtMustGit(t, fx.MainRepo, "update-ref", "refs/heads/Feature/x-1a2b3c", "refs/heads/main")
			wtMustGit(t, fx.MainRepo, "pack-refs", "--all", "--prune")
			return res.Path
		}},
		"two branches hold it": {true, func(t *testing.T, fx wtFixture) string {
			res, work := fx.besideLogin(t)
			wtMustGit(t, fx.MainRepo, "update-ref", "refs/heads/FEATURE/x-1a2b3c", work)
			wtMustGit(t, fx.MainRepo, "pack-refs", "--all", "--prune")
			return res.Path
		}},
		"the branch was deleted": {false, func(t *testing.T, fx wtFixture) string {
			res := mustEnsureRes(t, fx.fetchingReq(lostBranch))
			commitIn(t, res.Path, "work.txt")
			wtMustGit(t, fx.MainRepo, "update-ref", "-d", "refs/heads/"+lostBranch)
			return res.Path
		}},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			if tc.folding {
				needFoldingDisk(t, fx)
			}
			path := tc.breakIt(t, fx)
			refs, files := wtMustGit(t, fx.MainRepo, "for-each-ref"), wtMustGit(t, path, "status", "--porcelain")
			_, err := ensureWorktree(context.Background(), fx.fetchingReq(lostBranch))
			assertEnsureRule(t, err, ruleBranchWithoutCommit)
			if !strings.Contains(err.Error(), fmt.Sprintf("The branch %q in this folder has no commit any more", lostBranch)) {
				t.Errorf("err = %v", err)
			}
			if now := wtMustGit(t, fx.MainRepo, "for-each-ref"); now != refs {
				t.Errorf("the branches changed:\n%s\nwere:\n%s", now, refs)
			}
			if now := wtMustGit(t, path, "status", "--porcelain"); now != files {
				t.Errorf("the files changed:\n%s\nwere:\n%s", now, files)
			}
			// What the refusal tells a person to look at must work there.
			if _, err := personsGit(path, "log", "--all", "--oneline"); err != nil {
				t.Error(err)
			}
		})
	}
}

// A git that ran out of time says nothing about the branch: the ensure is to be asked
// again, and refuses nothing.
func TestAReadThatRanOutOfTimeIsNoLostBranch(t *testing.T) {
	fx := newWorktreeFixture(t)
	prior, timedOut := wtReadStateGit, false
	setForTest(t, &wtReadStateGit, func(ctx context.Context, dir string, args ...string) (string, error) {
		if !timedOut && args[0] == "rev-parse" {
			timedOut = true
			return "", &wtGitError{Args: args, Err: context.DeadlineExceeded, TimedOut: true}
		}
		return prior(ctx, dir, args...)
	})
	req := fx.fetchingReq(lostBranch)
	if _, err := ensureWorktree(context.Background(), req); !timedOut || !wtGitTimedOut(err) || worktreePolicyRuleOf(err) != "" {
		t.Fatalf("timed out %v, err = %v, want the timeout and no refusal", timedOut, err)
	}
	if res := mustEnsureRes(t, req); !res.Created || res.Head == "" {
		t.Errorf("asked again: res = %+v", res)
	}
}

// A person's own commit without a history, on a branch of this name, is theirs.
func TestEnsureLeavesAnOrphanBranchAlone(t *testing.T) {
	fx := newWorktreeFixture(t)
	path := mustEnsureRes(t, fx.fetchingReq(lostBranch)).Path
	commitIn(t, path, "work.txt")
	wtMustGit(t, path, "switch", "--orphan", "fresh")
	own := commitIn(t, path, "own.txt")
	wtMustGit(t, path, "branch", "-M", "fresh", lostBranch)
	if res := mustEnsureRes(t, fx.fetchingReq(lostBranch)); res.Head != own || len(res.Notes) != 0 {
		t.Errorf("res = %+v, want it left at %s", res, own)
	}
}

// takenBack is a worktree with a commit on lostBranch, which git packed first under its
// own name and then, after goOn made the second one, under the one of Feature/Login. Its
// branch is then at the first one again.
func (fx wtFixture) takenBack(t *testing.T, goOn func(path string) string) (path, first, second string) {
	t.Helper()
	wtMustGit(t, fx.MainRepo, "branch", "Feature/Login")
	wtMustGit(t, fx.MainRepo, "pack-refs", "--all", "--prune")
	path = mustEnsureRes(t, fx.fetchingReq(lostBranch)).Path
	first = commitIn(t, path, "first.txt")
	wtMustGit(t, fx.MainRepo, "pack-refs", "--all", "--prune")
	wtMustGit(t, fx.MainRepo, "update-ref", "refs/heads/Feature/Login", first)
	second = goOn(path)
	wtMustGit(t, fx.MainRepo, "pack-refs", "--all", "--prune")
	if head := wtMustGit(t, path, "rev-parse", "HEAD"); head != first {
		t.Fatalf("premise: the worktree is at %s, want it back at %s", head, first)
	}
	return path, first, second
}

func TestEnsurePutsBackABranchThatGitTookToAnEarlierCommit(t *testing.T) {
	oneMore := func(path string) string { return commitIn(t, path, "second.txt") }
	for name, goOn := range map[string]func(string) string{
		"from one more": oneMore,
		"from a changed one": func(path string) string {
			wtMustGit(t, path, "commit", "-q", "--amend", "-m", "better words")
			return wtMustGit(t, path, "rev-parse", "HEAD")
		},
		"from the one before": func(path string) string {
			wtMustGit(t, path, "reset", "-q", "--hard", "HEAD~1")
			return wtMustGit(t, path, "rev-parse", "HEAD")
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			needFoldingDisk(t, fx)
			_, _, second := fx.takenBack(t, goOn)
			res := mustEnsureRes(t, fx.fetchingReq(lostBranch))
			if res.Head != second || res.Dirty || !hasNote(res, "put back", "no commit was lost") {
				t.Fatalf("res = %+v, want it clean at %s", res, second)
			}
			if again := mustEnsureRes(t, fx.fetchingReq(lostBranch)); again.Head != second || len(again.Notes) != 0 {
				t.Errorf("again = %+v", again)
			}
		})
	}
	t.Run("a commit was made since", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		needFoldingDisk(t, fx)
		path, _, second := fx.takenBack(t, oneMore)
		later := commitIn(t, path, "later.txt")
		res := mustEnsureRes(t, fx.fetchingReq(lostBranch))
		if res.Head != second || !slices.Equal(res.DirtyPaths, []string{"A  later.txt"}) || localBranchSha(t, fx, fx.rescueRef()) != later {
			t.Fatalf("res = %+v, want %s, and %s saved", res, second, later)
		}
		if again := mustEnsureRes(t, fx.fetchingReq(lostBranch)); again.Head != second || len(again.Notes) != 0 {
			t.Errorf("again = %+v", again)
		}
	})
	t.Run("the folder is gone", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		needFoldingDisk(t, fx)
		path, _, second := fx.takenBack(t, oneMore)
		wtMustGit(t, fx.MainRepo, "worktree", "remove", "--force", path)
		if res := mustEnsureRes(t, fx.fetchingReq(lostBranch)); !res.Created || res.Head != second || !hasNote(res, "put back") {
			t.Errorf("res = %+v, want it at %s", res, second)
		}
	})
}

// A person took the branch back, and git still has the name it once gave it.
func TestEnsureLeavesABranchWhereAPersonPutIt(t *testing.T) {
	fx := newWorktreeFixture(t)
	needFoldingDisk(t, fx)
	path, first, _ := fx.takenBack(t, func(path string) string { return commitIn(t, path, "second.txt") })
	mustEnsureRes(t, fx.fetchingReq(lostBranch))
	wtMustGit(t, path, "reset", "-q", "--hard", first)
	if res := mustEnsureRes(t, fx.fetchingReq(lostBranch)); res.Head != first || len(res.Notes) != 0 {
		t.Errorf("res = %+v, want it left at %s", res, first)
	}
	wtMustGit(t, fx.MainRepo, "worktree", "remove", path)
	if res := mustEnsureRes(t, fx.fetchingReq(lostBranch)); !res.Created || res.Head != first || hasNote(res, "put back") {
		t.Errorf("res = %+v, want it made at %s", res, first)
	}
}

// The commit without a history took the place of the earlier ones also in the name that
// git had given the branch, so no branch holds them any more.
func TestEnsureSavesEarlierCommitsThatNoBranchHolds(t *testing.T) {
	for name, packed := range map[string]bool{"the branch has the later commit": false, "git packed that one too": true} {
		t.Run(name, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			needFoldingDisk(t, fx)
			first, work := fx.besideLogin(t)
			// Git keeps this one as a file, so the folder Feature is there again.
			wtMustGit(t, fx.MainRepo, "branch", "Feature/Other")
			later := commitIn(t, first.Path, "later.txt")
			if packed {
				fx.pack(t, first.Path)
			}
			res := mustEnsureRes(t, fx.fetchingReq(lostBranch))
			saved := fx.rescueRef()
			if res.Head != later || res.Dirty || localBranchSha(t, fx, saved) != work || !hasNote(res, "earlier commits", saved) {
				t.Fatalf("res = %+v, want it at %s, and %s saved", res, later, work)
			}
			if again := mustEnsureRes(t, fx.fetchingReq(lostBranch)); again.Head != later || len(again.Notes) != 0 {
				t.Errorf("again = %+v", again)
			}
		})
	}
}

// Which of the two is the feature's cannot be told.
func TestEnsureRefusesTwoNamesThatMayBothBeItsOwn(t *testing.T) {
	fx := newWorktreeFixture(t)
	needFoldingDisk(t, fx)
	other := wtMustGit(t, fx.MainRepo, "commit-tree", "-m", "other", "HEAD^{tree}")
	for _, b := range []string{"FEATURE/one", "FEATURE/x"} {
		wtMustGit(t, fx.MainRepo, "branch", b)
	}
	wtMustGit(t, fx.MainRepo, "pack-refs", "--all", "--prune")
	wtMustGit(t, fx.MainRepo, "update-ref", "refs/heads/Feature/two", "HEAD")
	wtMustGit(t, fx.MainRepo, "update-ref", "refs/heads/Feature/x", other)
	wtMustGit(t, fx.MainRepo, "pack-refs", "--all", "--prune")
	refuses(t, fx, fx.fetchingReq("feature/x"), ruleBranchDiffersInCapitals, `already has the branch`)
}

// Without the name the folder would be kept for ever, as one with uncommitted files.
func TestRemovePutsALostBranchBackFirst(t *testing.T) {
	fx := newWorktreeFixture(t)
	needFoldingDisk(t, fx)
	first, work := fx.besideLogin(t)
	res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
	if !res.Removed || len(res.Notes) != 1 || !strings.Contains(res.Notes[0], "put back") {
		t.Fatalf("res = %+v, want it removed with a note", res)
	}
	if _, err := os.Lstat(first.Path); !os.IsNotExist(err) {
		t.Errorf("the folder is still there: %v", err)
	}
	if sha := localBranchSha(t, fx, lostBranch); sha != work {
		t.Errorf("the branch is at %q, want %s", sha, work)
	}
}

// A feature that comes back finds its own branch, under the name the disk gave it.
func TestEnsureFindsItsOwnBranchUnderAnotherName(t *testing.T) {
	for name, packed := range map[string]bool{"as a file": false, "packed": true} {
		for _, renamed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, renamed %v", name, renamed), func(t *testing.T) {
				fx := newWorktreeFixture(t)
				needFoldingDisk(t, fx)
				wtMustGit(t, fx.MainRepo, "branch", "Feature/Login")
				path := mustEnsureRes(t, fx.fetchingReq(lostBranch)).Path
				work := commitIn(t, path, "work.txt")
				if renamed {
					// As the note advises, after the branch was put back once.
					fx.pack(t, path)
					mustEnsureRes(t, fx.fetchingReq(lostBranch))
					work = commitIn(t, path, "more.txt")
					wtMustGit(t, fx.MainRepo, "branch", "-m", "Feature/Login", "login")
				}
				wtMustGit(t, fx.MainRepo, "worktree", "remove", path)
				if packed {
					wtMustGit(t, fx.MainRepo, "pack-refs", "--all", "--prune")
				}
				res := mustEnsureRes(t, fx.fetchingReq(lostBranch))
				if !res.Created || res.Head != work || res.Branch != lostBranch {
					t.Errorf("res = %+v, want %s at %s", res, lostBranch, work)
				}
			})
		}
	}
}

func TestCommitCutOff(t *testing.T) {
	none := strings.Repeat("0", 40)
	a, b, c := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	for name, tc := range map[string]struct {
		moves []headMove
		want  string
	}{
		"nothing":                         {nil, ""},
		"an ordinary log":                 {[]headMove{{none, a}, {a, b}}, ""},
		"a commit without a history":      {[]headMove{{none, a}, {a, b}, {none, c}}, b},
		"and one after it":                {[]headMove{{none, a}, {none, b}, {b, c}}, a},
		"a commit on an older one":        {[]headMove{{none, a}, {a, b}, {a, c}}, b},
		"a line that git dropped":         {[]headMove{{none, a}, {b, c}}, ""},
		"an older one, put back":          {[]headMove{{none, a}, {a, b}, {a, b}, {b, c}}, ""},
		"put back":                        {[]headMove{{none, a}, {a, b}, {none, b}, {b, c}}, ""},
		"put back after a commit without": {[]headMove{{none, a}, {none, b}, {b, a}, {a, c}}, ""},
	} {
		if got := commitCutOff(tc.moves); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestSameBranchFile(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"Feature/X", "feature/x", true}, {"feature/Ä", "feature/ä", true}, {"feature/x", "feature/y", false},
		// The same letter as one character, and as a letter with a mark. Only macOS takes
		// them for one.
		{"feature/u\u0308", "feature/\u00fc", runtime.GOOS == "darwin"},
	} {
		if got := sameBranchFile(tc.a, tc.b); got != tc.want {
			t.Errorf("sameBranchFile(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
