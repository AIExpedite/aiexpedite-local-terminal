// File: worktree_ensure_refusals.go
// -----------------------------------------------------------------------------
// The rules an ensure refuses by for the BRANCH its worktree is on
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §4.4 steps 2 and 3, and "After
// a stage regeneration resets the remote branch").
//
// The same words as shared-constants WORKTREE_ENSURE_REFUSAL_RULES, which Go
// cannot import: terminal-service reads the rule from the start of the answer
// (`path policy refused (<rule>): <detail>`, policyRefusal), and the run is
// retried, moved or stopped on it, so renaming one is a wire change. It reads a
// rule only when the detail is not empty. The other ensure rules are beside the
// path policy's (worktree_path_policy.go) and in worktree_git_version.go.
// -----------------------------------------------------------------------------

package main

const (
	// The root checkout has the branch checked out.
	ruleBranchHeldByRoot = "branch_held_by_root"
	// The worktree is on another branch, or on a detached HEAD.
	ruleWrongBranch = "wrong_branch"

	// The reset_blocked_* rules: a reset was asked for and not done, and the
	// branch is where it was (worktree_branch_reset.go).
	ruleResetBlockedDirty            = "reset_blocked_dirty"
	ruleResetBlockedFetchFailed      = "reset_blocked_fetch_failed"
	ruleResetBlockedIgnoredOverwrite = "reset_blocked_ignored_overwrite"
	ruleResetBlockedNoTarget         = "reset_blocked_no_target"
	// The reset ran, and the worktree is not clean at its target afterwards.
	ruleResetIncomplete = "reset_incomplete"
)
