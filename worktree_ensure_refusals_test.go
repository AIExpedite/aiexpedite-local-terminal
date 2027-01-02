package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Contract pin. Go cannot import shared-constants, so these literals are the Go
// half of WORKTREE_ENSURE_REFUSAL_RULES and WORKTREE_SUBMODULE_REASONS.
func TestWorktreeBranchRefusalContract(t *testing.T) {
	for got, want := range map[string]string{
		rulePathNotRegistered:   "path_not_registered",
		ruleStillInProgress:     "still_in_progress",
		ruleIncompleteKeepsWork: "incomplete_keeps_work",

		ruleBranchHeldByRoot:             "branch_held_by_root",
		ruleWrongBranch:                  "wrong_branch",
		ruleResetBlockedDirty:            "reset_blocked_dirty",
		ruleResetBlockedFetchFailed:      "reset_blocked_fetch_failed",
		ruleResetBlockedIgnoredOverwrite: "reset_blocked_ignored_overwrite",
		ruleResetBlockedNoTarget:         "reset_blocked_no_target",
		ruleResetIncomplete:              "reset_incomplete",
		ruleResetOldTipNotSaved:          "reset_old_tip_not_saved",
		ruleSnapshotRefOutsideFeature:    "snapshot_ref_outside_feature",
		ruleSnapshotRestoreFailed:        "snapshot_restore_failed",

		submoduleReasonDisabled:     "disabled",
		submoduleReasonNotAFile:     "gitmodules_not_a_file",
		submoduleReasonGitUnpatched: "git_unpatched",
	} {
		if got != want {
			t.Errorf("word = %q, want %q", got, want)
		}
	}

	// terminal-service reads the rule only at the start of the text.
	err := wrongBranchError(wtWorktreeState{Branch: "feature/other"}, "feature/x")
	if want := `path policy refused (wrong_branch): worktree is on "feature/other", expected "feature/x"`; err.Error() != want {
		t.Fatalf("refusal = %q\nwant      %q", err, want)
	}
	assertEnsureRule(t, fmt.Errorf("preparing: %w", fmt.Errorf("ensuring: %w", err)), ruleWrongBranch)

	detached := wrongBranchError(wtWorktreeState{Detached: true, Head: "0123456789abcdef"}, "feature/x")
	if want := `worktree is on a detached HEAD at 0123456, expected "feature/x"`; !strings.HasSuffix(detached.Error(), want) {
		t.Fatalf("refusal = %q, want it to end %q", detached, want)
	}
}

// A folder at the worktree's path that git does not know is refused by name, and
// is left as it is.
func TestEnsureRefusesAFolderGitDoesNotKnow(t *testing.T) {
	fx := newWorktreeFixture(t)
	req := fx.ensureReq("feature/not-ours")
	dir := filepath.Join(fx.Root, filepath.FromSlash(req.Path))
	wtWrite(t, filepath.Join(dir, "mine.txt"), "mine\n")

	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, rulePathNotRegistered)
	if got, rerr := os.ReadFile(filepath.Join(dir, "mine.txt")); rerr != nil || string(got) != "mine\n" {
		t.Fatalf("the folder was touched: %q (%v)", got, rerr)
	}
}

func TestWtFetchArgsTurnsMaintenanceOffWhereGitCan(t *testing.T) {
	for _, tc := range []struct {
		version string
		ok      bool
		want    []string
	}{
		{"2.28.9", true, []string{"fetch", "--no-recurse-submodules", "--prune", "--", "origin", "main"}},
		{"2.29.0", true, []string{"fetch", "--no-recurse-submodules", "--no-auto-maintenance", "--prune", "--", "origin", "main"}},
		{"2.47.0", true, []string{"fetch", "--no-recurse-submodules", "--no-auto-maintenance", "--prune", "--", "origin", "main"}},
		{"", false, []string{"fetch", "--no-recurse-submodules", "--prune", "--", "origin", "main"}},
	} {
		pinWorktreeGitVersion(t, tc.version, tc.ok)
		if got := wtFetchArgs([]string{"--prune"}, "origin", "main"); !slices.Equal(got, tc.want) {
			t.Errorf("git %q: %q, want %q", tc.version, got, tc.want)
		}
	}
}

// gitCommandsRun is every git command line with subcommand that run made, read
// from git's own trace.
func gitCommandsRun(t *testing.T, subcommand string, run func()) []string {
	t.Helper()
	trace := filepath.Join(tempRootDir(t), "trace")
	t.Setenv("GIT_TRACE", trace)
	run()
	t.Setenv("GIT_TRACE", "")
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		if _, command, ok := strings.Cut(line, "built-in: git "+subcommand+" "); ok {
			lines = append(lines, strings.TrimSpace(command))
		}
	}
	return lines
}

func TestEveryPlatformFetchTurnsMaintenanceOff(t *testing.T) {
	if v, ok := worktreeGitVersion(); !ok || !slices.Contains(wtFetchArgs(nil, "origin"), "--no-auto-maintenance") {
		t.Skipf("git %q has no --no-auto-maintenance", v)
	}
	fx := newWorktreeFixture(t)
	// A single-branch clone without the base branch: the ensure's own fetch does
	// not bring it, so the base ref's fetch runs too.
	wtMustGit(t, filepath.Join(fx.Base, "seed"), "push", "origin", "main:refs/heads/dev")
	wtMustGit(t, fx.MainRepo, "config", "remote.origin.fetch", "+refs/heads/main:refs/remotes/origin/main")
	req := fx.fetchingReq("feature/x")
	req.DefaultBranch = "dev"
	req.Companions = []worktreeCompanionSpec{{
		MainRepo: fx.MainRepo, Path: fx.wtPath("lib"), DefaultBranch: "dev", Remote: "origin",
	}}
	fetches := gitCommandsRun(t, "fetch", func() {
		if res, err := ensureWorktree(context.Background(), req); err != nil || len(res.Companions) != 1 || res.Companions[0].Error != "" {
			t.Fatalf("ensure = %+v, %v", res, err)
		}
	})
	if len(fetches) != 3 {
		t.Fatalf("fetches = %q, want the ensure's, the base ref's and the companion's", fetches)
	}
	for _, f := range fetches {
		if !slices.Contains(strings.Fields(f), "--no-auto-maintenance") {
			t.Errorf("git fetch %s: maintenance is not turned off", f)
		}
	}
}

// `git push` does not know the option and would fail on it.
func TestARescuePushCarriesNoMaintenanceFlag(t *testing.T) {
	fx := newWorktreeFixture(t)
	fx.detachedCompanionWithACommit(t, "feature/x", "only-copy.txt")
	req := fx.removeReq(fx.wtPath("lib"))
	push := true
	req.AllowRescuePush = &push
	pushes := gitCommandsRun(t, "push", func() {
		if res, err := removeWorktree(context.Background(), req); err != nil || !res.RescuePushed {
			t.Fatalf("remove = %+v, %v; want the rescue pushed", res, err)
		}
	})
	if len(pushes) != 1 || strings.Contains(pushes[0], "-auto-maintenance") {
		t.Fatalf("pushes = %q, want one without a maintenance flag", pushes)
	}
}
