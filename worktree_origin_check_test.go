package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// refusalOutput is what terminal-service receives for a refused ensure.
func refusalOutput(t *testing.T, req worktreeEnsureRequest) string {
	t.Helper()
	args, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	_, err = runWorktreeDeviceCommand(context.Background(),
		commandMsg{Command: worktreeEnsureCommand, Args: []string{string(args)}})
	if err == nil {
		t.Fatal("expected a refusal")
	}
	return err.Error()
}

// Contract pin. Go cannot import shared-constants, so these literals are the
// Go half of WORKTREE_ENSURE_REFUSAL_RULES, and the texts are what
// terminal-service's worktreePrepare.originRefusal.functional.test.js replays.
// Change one only together with that test.
func TestWorktreeOriginRefusalContract(t *testing.T) {
	for got, want := range map[string]string{
		ruleRemoteMissing:        "remote_missing",
		ruleFetchFailed:          "fetch_failed",
		ruleBaseBranchMissing:    "base_branch_missing",
		ruleBranchHeldByWorktree: "branch_held_by_worktree",
	} {
		if got != want {
			t.Errorf("rule = %q, want %q", got, want)
		}
	}

	t.Run("remote_missing", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		wtMustGit(t, fx.MainRepo, "remote", "remove", "origin")
		want := "__worktree_ensure__: path policy refused (remote_missing): this checkout has no origin remote"
		if got := refusalOutput(t, fx.fetchingReq("feature/x")); got != want {
			t.Fatalf("output = %q\nwant     %q", got, want)
		}
	})
	t.Run("base_branch_missing", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		req := fx.fetchingReq("feature/x")
		req.DefaultBranch = "dev"
		want := "__worktree_ensure__: path policy refused (base_branch_missing): origin has no branch dev"
		if got := refusalOutput(t, req); got != want {
			t.Fatalf("output = %q\nwant     %q", got, want)
		}
	})
	// terminal-service finds the holder's path in this text, and strips the
	// quoted branch first.
	t.Run("branch_held_by_worktree", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		live, err := ensureWorktree(context.Background(), fx.featureReq(wtTestAnotherFeatureFolder, "feature/x"))
		if err != nil {
			t.Fatal(err)
		}
		want := `__worktree_ensure__: path policy refused (branch_held_by_worktree): "feature/x" is checked out in the worktree at ` +
			live.Path + "; finish or remove that worktree (or switch it to another branch) and prepare again"
		if got := refusalOutput(t, fx.featureReq(wtTestNewFeatureFolder, "feature/x")); got != want {
			t.Fatalf("output = %q\nwant     %q", got, want)
		}
	})
	// git's own words vary by version, so they are given here.
	t.Run("fetch_failed", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		fx.dropTrackingRefs(t)
		err := assertWorktreeBaseRef(context.Background(), fx.MainRepo, "origin", fx.fetchingReq("feature/x"),
			worktreeFetchOutcome{Err: &wtGitError{
				Args:   []string{"-C", fx.MainRepo, "fetch", "origin", "--prune"},
				Stderr: "fatal: unable to access 'https://github.com/acme/demo.git/': Could not resolve host: github.com\n",
				Err:    errors.New("exit status 128"),
			}})
		want := "path policy refused (fetch_failed): origin/main is not in this checkout, and fetching from origin failed: " +
			"fatal: unable to access 'https://github.com/acme/demo.git/': Could not resolve host: github.com"
		if err == nil || err.Error() != want {
			t.Fatalf("refusal = %v\nwant      %s", err, want)
		}
	})
}

// "Missing" takes the computer out of routing, so only a git that answered may
// say it.
func TestAssertWorktreeRemoteNeverReadsAFailureAsMissing(t *testing.T) {
	t.Run("a config read that ran out of time", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		wtMustGit(t, fx.MainRepo, "remote", "remove", "origin")
		ctx, cancel := context.WithTimeout(context.Background(), 0)
		defer cancel()
		err := assertWorktreeRemote(ctx, fx.MainRepo, "origin")
		if err == nil || worktreePolicyRuleOf(err) != "" {
			t.Fatalf("err = %v, want an ordinary error", err)
		}
	})
	// A git killed at its deadline exits 1 on Windows, which is also "not set".
	t.Run("an exit code 1 from a killed git", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		_, err := wtGit(context.Background(), fx.MainRepo, "config", "--get-all", "remote.nowhere.url")
		if !gitConfigKeyAbsent(err) {
			t.Fatalf("precondition: %v should read as absent", err)
		}
		var ge *wtGitError
		if !errors.As(err, &ge) {
			t.Fatal(err)
		}
		ge.TimedOut = true
		if gitConfigKeyAbsent(ge) {
			t.Fatal("a timed-out read was taken as absence")
		}
	})
	// git then skips the repository's configuration and answers "not set" for a
	// checkout whose origin is fine.
	t.Run("a repository git refuses to trust", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1")
		if _, err := wtGit(context.Background(), fx.MainRepo, "rev-parse", "--git-dir"); err == nil {
			t.Skip("this git does not simulate a different owner")
		}
		err := assertWorktreeRemote(context.Background(), fx.MainRepo, "origin")
		if err == nil || worktreePolicyRuleOf(err) != "" {
			t.Fatalf("err = %v, want an ordinary error", err)
		}
	})
	t.Run("an empty URL is missing", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		wtMustGit(t, fx.MainRepo, "config", "remote.origin.url", "")
		assertEnsureRule(t, assertWorktreeRemote(context.Background(), fx.MainRepo, "origin"), ruleRemoteMissing)
	})
}

func TestAssertWorktreeBaseRefEdges(t *testing.T) {
	ctx := context.Background()
	devReq := func(fx wtFixture) worktreeEnsureRequest {
		req := fx.fetchingReq("feature/x")
		req.DefaultBranch = "dev"
		return req
	}

	t.Run("fetching disabled", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		err := assertWorktreeBaseRef(ctx, fx.MainRepo, "origin", devReq(fx),
			worktreeFetchOutcome{Skipped: true})
		assertEnsureRule(t, err, ruleFetchFailed)
	})
	t.Run("the extra fetch fails for another reason", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		fx.takeOriginOffline(t, true)
		err := assertWorktreeBaseRef(ctx, fx.MainRepo, "origin", devReq(fx), worktreeFetchOutcome{})
		assertEnsureRule(t, err, ruleFetchFailed)
	})
	t.Run("a slow extra fetch ends at its limit", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		wtMustGit(t, fx.MainRepo, "config", "remote.origin.uploadpack", "sleep 20; git-upload-pack")
		before := readGitConfig(t, fx.MainRepo)
		prior := worktreeBaseFetchTimeout
		worktreeBaseFetchTimeout = 300 * time.Millisecond
		t.Cleanup(func() { worktreeBaseFetchTimeout = prior })

		started := time.Now()
		err := assertWorktreeBaseRef(ctx, fx.MainRepo, "origin", devReq(fx), worktreeFetchOutcome{})
		assertEnsureRule(t, err, ruleFetchFailed)
		if !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("the refusal should say it timed out: %v", err)
		}
		if took := time.Since(started); took > 10*time.Second {
			t.Fatalf("the fetch outlived its limit: %s", took)
		}
		if after := readGitConfig(t, fx.MainRepo); after != before {
			t.Fatalf("the configuration changed:\n%s\nwas:\n%s", after, before)
		}
	})
	// The remote HAS the branch, so only a fetch that never started can refuse.
	t.Run("no time left", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		wtMustGit(t, fx.MainRepo, "push", "origin", "main:refs/heads/dev")
		wtMustGit(t, fx.MainRepo, "update-ref", "-d", "refs/remotes/origin/dev")
		spent, cancel := context.WithTimeout(ctx, worktreeCreationReserve)
		t.Cleanup(cancel)
		err := assertWorktreeBaseRef(spent, fx.MainRepo, "origin", devReq(fx), worktreeFetchOutcome{})
		assertEnsureRule(t, err, ruleFetchFailed)
		if exists, err := wtRemoteBranchExists(ctx, fx.MainRepo, "origin", "dev"); err != nil || exists {
			t.Fatalf("a fetch ran after the window closed (exists = %v, %v)", exists, err)
		}
	})
	t.Run("no default branch keeps the creation's own error", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		req := fx.fetchingReq("feature/x")
		req.DefaultBranch = ""
		_, err := ensureWorktree(ctx, req)
		if err == nil || !strings.Contains(err.Error(), "no defaultBranch was given") {
			t.Fatalf("err = %v", err)
		}
	})
}

// A fetch that stalls, rather than fails, must not use the whole deadline: the
// server stops listening when it ends, so nothing would name the cause.
func TestEnsureStalledFetchStillAnswers(t *testing.T) {
	stalled := func(t *testing.T, keepBase bool) (worktreeEnsureResult, error) {
		t.Helper()
		fx := newWorktreeFixture(t)
		if !keepBase {
			fx.dropTrackingRefs(t)
		}
		wtMustGit(t, fx.MainRepo, "config", "remote.origin.uploadpack", "sleep 20; git-upload-pack")
		ctx, cancel := context.WithTimeout(context.Background(), worktreeCreationReserve+2*time.Second)
		t.Cleanup(cancel)
		started := time.Now()
		res, err := ensureWorktree(ctx, fx.fetchingReq("feature/x"))
		if took := time.Since(started); took > 15*time.Second {
			t.Fatalf("the fetch outlived its budget: %s", took)
		}
		return res, err
	}
	t.Run("without the base ref it is fetch_failed", func(t *testing.T) {
		_, err := stalled(t, false)
		assertEnsureRule(t, err, ruleFetchFailed)
		if !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("the refusal should say it timed out: %v", err)
		}
	})
	t.Run("with the base ref the worktree is created", func(t *testing.T) {
		res, err := stalled(t, true)
		if err != nil || !res.Created || res.Fetched {
			t.Fatalf("created = %v, fetched = %v, err = %v", res.Created, res.Fetched, err)
		}
	})
}

func TestWorktreeGitDetailLeaksNothing(t *testing.T) {
	fx := newWorktreeFixture(t)
	fx.dropTrackingRefs(t)
	const secret = "hunter2-not-a-real-secret"
	// Port 1 refuses at once; git quotes the URL it was given.
	wtMustGit(t, fx.MainRepo, "remote", "set-url", "origin", "http://x:"+secret+"@127.0.0.1:1/acme/demo.git")
	out := refusalOutput(t, fx.fetchingReq("feature/x"))
	if !strings.Contains(out, "(fetch_failed)") {
		t.Fatalf("output = %q, want fetch_failed", out)
	}
	for _, leak := range []string{secret, fx.MainRepo, "core.hooksPath"} {
		if strings.Contains(out, leak) {
			t.Fatalf("the refusal leaks %q: %s", leak, out)
		}
	}

	long := &wtGitError{
		Args:   []string{"-C", fx.MainRepo, "fetch"},
		Stderr: "fatal: in " + fx.MainRepo + "/.git\nremote: token=" + secret + "\n" + strings.Repeat("é", 400),
		Err:    errors.New("exit status 128"),
	}
	got := worktreeGitDetail(fx.MainRepo, long)
	if !strings.HasPrefix(got, "fatal: in <checkout>/.git remote: token=[REDACTED] é") {
		t.Fatalf("detail = %q", got)
	}
	if n := len([]rune(got)); n != worktreeGitDetailMaxChars {
		t.Fatalf("detail is %d characters, want %d", n, worktreeGitDetailMaxChars)
	}
}
