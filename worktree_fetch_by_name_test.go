package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// cloned is fx with a checkout of its own, made with these options of git clone.
func (fx wtFixture) cloned(t *testing.T, options ...string) wtFixture {
	t.Helper()
	fx.MainRepo = filepath.Join(fx.Root, "one")
	// --depth needs an address: git copies all of a plain folder.
	address := "file:///" + strings.TrimPrefix(filepath.ToSlash(fx.Remote), "/")
	wtMustGit(t, fx.Root, append(append([]string{"clone", "-q"}, options...), address, fx.MainRepo)...)
	wtMustGit(t, fx.MainRepo, "config", "user.email", "test@example.invalid")
	wtMustGit(t, fx.MainRepo, "config", "user.name", "AIX Test")
	return fx
}

// pushedElsewhere is work on branch that another computer pushed.
func (fx wtFixture) pushedElsewhere(t *testing.T, branch string) string {
	t.Helper()
	seed := filepath.Join(fx.Base, "seed")
	wtMustGit(t, seed, "switch", "-q", "-c", "elsewhere")
	work := commitIn(t, seed, "elsewhere.txt")
	wtMustGit(t, seed, "push", "-q", "origin", "HEAD:refs/heads/"+branch)
	wtMustGit(t, seed, "switch", "-q", fx.Default)
	wtMustGit(t, seed, "branch", "-D", "elsewhere")
	return work
}

const byNameNote = "This clone fetches only some branches, so feature/x was fetched by name."

func TestEnsureFindsABranchThatACloneOfOneBranchDoesNotFetch(t *testing.T) {
	for name, options := range map[string][]string{"--single-branch": {"--single-branch"}, "--depth 1": {"--depth", "1"}} {
		t.Run(name, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			fx.seedCommit(t, "second.txt")
			work := fx.pushedElsewhere(t, "feature/x")
			fx = fx.cloned(t, options...)
			before := readRemoteConfig(t, fx.MainRepo)
			res := mustEnsureRes(t, fx.fetchingReq("feature/x"))
			if !res.Created || res.Head != work || res.Branch != "feature/x" || !hasNote(res, byNameNote) {
				t.Errorf("res = %+v, want it at the pushed commit %s", res, work)
			}
			if part := options[0] == "--depth"; hasNote(res, "only part of the history") != part {
				t.Errorf("notes = %q", res.Notes)
			}
			if after := readRemoteConfig(t, fx.MainRepo); after != before {
				t.Errorf("the clone's settings changed:\n%s", after)
			}
			next := commitIn(t, res.Path, "next.txt")
			wtMustGit(t, res.Path, "push", "-q", "origin", "feature/x")
			// Another computer goes on, and the folder that stands hears of it.
			seed := filepath.Join(fx.Base, "seed")
			wtMustGit(t, seed, "fetch", "-q", "origin")
			wtMustGit(t, seed, "switch", "-q", "--detach", "origin/feature/x")
			commitIn(t, seed, "third.txt")
			wtMustGit(t, seed, "push", "-q", "origin", "HEAD:refs/heads/feature/x")
			again := mustEnsureRes(t, fx.fetchingReq("feature/x"))
			if again.Created || again.Head != next || again.Behind != 1 || again.Ahead != 0 || again.AheadBehindAgainst != "branch" {
				t.Errorf("again = %+v, want one commit behind the branch", again)
			}
		})
	}
}

// What is left here of a branch that the remote deleted is no branch to go on from.
func TestEnsureStartsAtTheBaseWhenTheRemoteHasNoSuchBranchAnyMore(t *testing.T) {
	fx := newWorktreeFixture(t)
	fx.pushedElsewhere(t, "feature/x")
	fx = fx.cloned(t, "--single-branch")
	wtMustGit(t, fx.MainRepo, "fetch", "-q", "origin", "+refs/heads/feature/x:refs/remotes/origin/feature/x")
	wtMustGit(t, fx.Remote, "update-ref", "-d", "refs/heads/feature/x")
	base := fx.seedCommit(t, "newer.txt")
	if res := mustEnsureRes(t, fx.fetchingReq("feature/x")); !res.Created || res.Head != base || len(res.Notes) != 0 || res.Behind != 0 || res.AheadBehindAgainst != "default" {
		t.Errorf("res = %+v, want it at the base %s, and counted against that", res, base)
	}
}

// Also the second time, when a tracking ref of it is here.
func TestEnsureRefreshesTheBaseInACloneOfAnotherBranch(t *testing.T) {
	fx := newWorktreeFixture(t)
	fx.putOnRemote(t, "develop")
	fx = fx.cloned(t, "--single-branch", "--branch", "develop")
	for _, feature := range []string{"feature/one", "feature/two"} {
		base := fx.seedCommit(t, strings.ReplaceAll(feature, "/", "-"))
		req := fx.featureReq(strings.ReplaceAll(feature, "/", "-")+"-0123456789ab", feature)
		req.Fetch = nil
		if res := mustEnsureRes(t, req); res.Head != base {
			t.Errorf("%s is at %s, want the newest base %s", feature, res.Head, base)
		}
	}
}

// A plain fetch of such a clone fails for good then, and that says nothing about others.
func TestEnsureGoesOnAfterTheOneFetchedBranchIsGone(t *testing.T) {
	fx := newWorktreeFixture(t)
	fx.putOnRemote(t, "old")
	work := fx.pushedElsewhere(t, "feature/x")
	fx = fx.cloned(t, "--single-branch", "--branch", "old")
	wtMustGit(t, fx.Remote, "update-ref", "-d", "refs/heads/old")
	if res := mustEnsureRes(t, fx.fetchingReq("feature/x")); res.Head != work || res.Fetched {
		t.Errorf("res = %+v, want it at %s", res, work)
	}
}

func TestEnsureWhenABranchCannotBeFetchedByName(t *testing.T) {
	t.Run("the remote cannot be asked", func(t *testing.T) {
		fx := newWorktreeFixture(t).cloned(t, "--single-branch")
		stands := mustEnsureRes(t, fx.fetchingReq("feature/stands"))
		wtMustGit(t, fx.MainRepo, "remote", "set-url", "origin", filepath.Join(fx.Base, "gone.git"))
		req := fx.fetchingReq("feature/x")
		req.Path = filepath.Join("aixwt", wtTestNewFeatureFolder, filepath.Base(req.Path))
		refuses(t, fx, req, ruleFetchFailed, "the branch feature/x is not in this checkout", "gone.git")
		if again := mustEnsureRes(t, fx.fetchingReq("feature/stands")); again.Head != stands.Head || !hasNote(again, "fetch failed", "feature/stands") {
			t.Errorf("again = %+v", again)
		}
	})
	// The remote lists the branch and cannot send it.
	t.Run("the remote has it", func(t *testing.T) {
		fx := newWorktreeFixture(t).cloned(t, "--single-branch")
		stands := mustEnsureRes(t, fx.fetchingReq("feature/stands"))
		for _, branch := range []string{"feature/x", "feature/stands"} {
			fx.pushedElsewhere(t, branch)
		}
		blob := wtMustGit(t, fx.Remote, "rev-parse", "feature/x:elsewhere.txt")
		object := filepath.Join(fx.Remote, "objects", blob[:2], blob[2:])
		if err := os.Chmod(object, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(object); err != nil {
			t.Fatal(err)
		}
		req := fx.fetchingReq("feature/x")
		req.Path = filepath.Join("aixwt", wtTestNewFeatureFolder, filepath.Base(req.Path))
		refuses(t, fx, req, ruleFetchFailed, "origin has the branch feature/x, and fetching it failed")
		if again := mustEnsureRes(t, fx.fetchingReq("feature/stands")); again.Head != stands.Head || !hasNote(again, "fetch failed", "feature/stands") {
			t.Errorf("again = %+v", again)
		}
	})
}

// In an ordinary clone, whose one fetch failed.
func TestEnsureOfflineGoesOnOnlyWithABranchThatIsHere(t *testing.T) {
	t.Run("nowhere here", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		fx.takeOriginOffline(t, true)
		refuses(t, fx, fx.fetchingReq("feature/x"), ruleFetchFailed, "whether origin has it is not known", "gone.git")
	})
	for name, here := range map[string]string{"a branch": "refs/heads/feature/x", "what was last fetched": "refs/remotes/origin/feature/x"} {
		t.Run(name, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			wtMustGit(t, fx.MainRepo, "update-ref", here, "refs/heads/main")
			fx.takeOriginOffline(t, true)
			if res := mustEnsureRes(t, fx.fetchingReq("feature/x")); !res.Created || res.Fetched || !hasNote(res, "fetch failed: ") {
				t.Errorf("res = %+v, want it created with a note", res)
			}
		})
	}
}

// A plain fetch can fail for good because of one branch that has nothing to do with the
// feature. The remote is then asked for the branches that matter.
func TestEnsureGoesOnWhenThePlainFetchAlwaysFails(t *testing.T) {
	fx := newWorktreeFixture(t)
	wtMustGit(t, fx.MainRepo, "config", "--add", "remote.origin.fetch", "+refs/heads/gone:refs/remotes/origin/gone")
	work := fx.pushedElsewhere(t, "feature/there")
	base := fx.seedCommit(t, "newer.txt")
	for branch, want := range map[string]string{"feature/x": base, "feature/there": work} {
		req := fx.featureReq(strings.ReplaceAll(branch, "/", "-")+"-0123456789ab", branch)
		req.Fetch = nil
		res := mustEnsureRes(t, req)
		if res.Head != want || res.Fetched || !hasNote(res, "fetch failed: ") || hasNote(res, "fetches only some branches") {
			t.Errorf("%s: res = %+v, want it at %s", branch, res, want)
		}
	}
}

// Such a clone never hears that the remote deleted a branch, and nobody could rename one
// that is not there.
func TestEnsureTakesAnOldNameOnTheRemoteForANote(t *testing.T) {
	fx := newWorktreeFixture(t).cloned(t, "--single-branch")
	needFoldingDisk(t, fx)
	wtMustGit(t, fx.MainRepo, "update-ref", "refs/remotes/origin/Feature/Mine", "HEAD")
	base := fx.seedCommit(t, "newer.txt")
	if res := mustEnsureRes(t, fx.fetchingReq("feature/mine")); res.Head != base || !hasNote(res, `origin had the branch "Feature/Mine"`) {
		t.Errorf("res = %+v, want it at the base %s", res, base)
	}
}

func TestEnsureWithoutADefaultBranch(t *testing.T) {
	fx := newWorktreeFixture(t)
	work := fx.pushedElsewhere(t, "feature/there")
	unknown := fx.fetchingReq("feature/x")
	unknown.DefaultBranch = ""
	refuses(t, fx, unknown, ruleDefaultBranchUnknown, "does not know which branch this repository starts from", "the feature's branch does not exist yet")
	there := fx.fetchingReq("feature/there")
	there.DefaultBranch = ""
	there.Companions = []worktreeCompanionSpec{{MainRepo: fx.MainRepo, Path: fx.wtPath("lib")}}
	res := mustEnsureRes(t, there)
	if res.Head != work || len(res.Companions) != 1 || res.Companions[0].Reason != ruleDefaultBranchUnknown ||
		strings.Contains(res.Companions[0].Error, "the feature's branch") {
		t.Errorf("res = %+v", res)
	}
}

func TestEnsureCompanionInACloneOfAnotherBranch(t *testing.T) {
	fx := newWorktreeFixture(t)
	fx.putOnRemote(t, "develop")
	one := fx.cloned(t, "--single-branch", "--branch", "develop")
	req := fx.fetchingReq("feature/x")
	req.Companions = []worktreeCompanionSpec{{MainRepo: one.MainRepo, Path: fx.wtPath("lib"), DefaultBranch: fx.Default, Remote: "origin"}}
	for _, name := range []string{"one.txt", "two.txt"} {
		base := fx.seedCommit(t, name)
		if got := mustEnsureRes(t, req).Companions[0]; got.Head != base || got.Error != "" || got.FetchFailed {
			t.Errorf("companion = %+v, want it at %s", got, base)
		}
	}
	req.Companions[0].DefaultBranch = "develop-old"
	wtMustGit(t, one.MainRepo, "update-ref", "refs/remotes/origin/develop-old", "HEAD")
	if got := mustEnsureRes(t, req).Companions[0]; got.Reason != "default_branch_missing" {
		t.Errorf("companion = %+v, want a branch the remote has not to be missing", got)
	}
}

func TestFetchBranchesByNameTakesOnlyTheVeryName(t *testing.T) {
	fx := newWorktreeFixture(t)
	wtMustGit(t, fx.Remote, "update-ref", "refs/archive/refs/heads/x", "refs/heads/main")
	named := fetchBranchesByName(context.Background(), fx.MainRepo, "origin", "x", "main")
	if named["x"].answer != branchAbsent || named["main"].answer != branchFetched {
		t.Errorf("named = %+v", named)
	}
	spent, cancel := context.WithTimeout(context.Background(), worktreeCreationReserve)
	defer cancel()
	if named = fetchBranchesByName(spent, fx.MainRepo, "origin", "main"); named["main"].err != errNoTimeToFetch {
		t.Errorf("with no time left: %+v", named)
	}
}

// gitCalls is every git command that run started itself, by name.
func gitCalls(t *testing.T, run func()) map[string]int {
	t.Helper()
	trace := filepath.Join(tempRootDir(t), "trace")
	t.Setenv("GIT_TRACE2_EVENT", trace)
	run()
	t.Setenv("GIT_TRACE2_EVENT", "")
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	for _, line := range strings.Split(string(data), "\n") {
		// A git that another one started names both in its session.
		_, sid, _ := strings.Cut(line, `"sid":"`)
		sid, _, _ = strings.Cut(sid, `"`)
		if _, name, ok := strings.Cut(line, `"event":"cmd_name"`); ok && !strings.Contains(sid, "/") {
			_, name, _ = strings.Cut(name, `"name":"`)
			name, _, _ = strings.Cut(name, `"`)
			calls[name]++
		}
	}
	return calls
}

// An ordinary clone pays one look at the names of its branches, for a new folder only,
// and no question to the remote.
func TestEnsureOfAnOrdinaryCloneAsksNothingMore(t *testing.T) {
	fx := newWorktreeFixture(t)
	req := fx.fetchingReq("feature/x")
	first := gitCalls(t, func() { mustEnsureRes(t, req) })
	again := gitCalls(t, func() { mustEnsureRes(t, req) })
	t.Logf("new: %v\nreused: %v", first, again)
	if first["for-each-ref"] != 1 || first["ls-remote"] != 0 || first["fetch"] != 1 {
		t.Errorf("a new folder: %v", first)
	}
	if again["for-each-ref"] != 0 || again["ls-remote"] != 0 || again["fetch"] != 1 || again["update-ref"] != 0 {
		t.Errorf("a reused folder: %v", again)
	}
}

// ─── a file that was only touched ───────────────────────────────────────────

// git status reads such a worktree as clean, and the reset used to stop on it.
func TestEnsureResetTakesAFileThatWasOnlyTouched(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, _, _ := fx.regenerated(t)
	target := fx.seedCommit(t, "README.md")
	wtMustGit(t, filepath.Join(fx.Base, "seed"), "push", "--force", "origin", "main:refs/heads/"+resetTestBranch)
	then := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(path, "README.md"), then, then); err != nil {
		t.Fatal(err)
	}
	if res := mustEnsureRes(t, fx.resetReq()); !res.BranchReset || res.Head != target || res.Dirty {
		t.Errorf("res = %+v, want it reset to %s", res, target)
	}
}

func TestIsSafeBranchName(t *testing.T) {
	for _, ok := range []string{"main", "größe", "gro\u0308ße", "main+x", "fix/#12", "user@host/x", "ветка", "_x", "x/@y", "x/#y", "2.x", strings.Repeat("a", 160)} {
		if !isSafeBranchName(ok) {
			t.Errorf("%q is refused", ok)
		}
	}
	for _, bad := range []string{"", "-main", "#x", "@x", "+x", ".x", "x/.y", "x/-y", "x..y", "x//y", "x/", "/x", "x.", "x./y", "x.lock", "x.lock/y", "HEAD",
		"a b", "a:b", "a^", "a~1", "a@{1}", "a$b", "a;b", "a'b", "a,b", "a=b", "a\n", strings.Repeat("a", 161), strings.Repeat("ß", 121)} {
		if isSafeBranchName(bad) {
			t.Errorf("%q is taken", bad)
		}
	}
	if slices.ContainsFunc([]string{"aix/rescue/größe", "aix/rescue/a+b"}, plainRefName) {
		t.Error("a rescue branch takes more than plain letters")
	}
}
