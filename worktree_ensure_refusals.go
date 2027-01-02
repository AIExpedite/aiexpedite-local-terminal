// File: worktree_ensure_refusals.go
// -----------------------------------------------------------------------------
// The rules an ensure refuses by for its worktree's folder, and for the BRANCH it is on
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §4.4 steps 2 and 3, and "After
// a stage regeneration resets the remote branch"), and for the snapshot it is
// asked to restore (§9.2.7).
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
	// A folder stands at the worktree's path, and git has no worktree there.
	rulePathNotRegistered = "path_not_registered"
	// This computer is still making the worktree or resetting its branch. The work
	// goes on after the answer: the next ensure waits for it, or finds it done
	// (worktree_ensure_turn.go).
	ruleStillInProgress = "still_in_progress"
	// The worktree was never finished, and something in it is somebody's
	// (worktree_unfinished.go).
	ruleIncompleteKeepsWork = "incomplete_keeps_work"

	// The root checkout has the branch checked out.
	ruleBranchHeldByRoot = "branch_held_by_root"
	// The worktree is on another branch, or on a detached HEAD.
	ruleWrongBranch = "wrong_branch"

	// The repository has the branch's name in other capitals, and this disk does not
	// tell the two apart (worktree_ref_names.go).
	ruleBranchDiffersInCapitals = "branch_differs_in_capitals"
	// Another branch is a whole leading part of the name, or the other way round.
	ruleBranchNameInTheWay = "branch_name_in_the_way"
	// The worktree's HEAD names no commit, and what it named could not be found.
	ruleBranchWithoutCommit = "branch_without_commit"
	// The branch exists nowhere, and no default branch is known to start it from.
	ruleDefaultBranchUnknown = "default_branch_unknown"

	// The reset_blocked_* rules: a reset was asked for and not done, and the
	// branch is where it was (worktree_branch_reset.go).
	ruleResetBlockedDirty            = "reset_blocked_dirty"
	ruleResetBlockedFetchFailed      = "reset_blocked_fetch_failed"
	ruleResetBlockedIgnoredOverwrite = "reset_blocked_ignored_overwrite"
	ruleResetBlockedNoTarget         = "reset_blocked_no_target"
	// The reset ran, and the worktree is not clean at its target afterwards.
	ruleResetIncomplete = "reset_incomplete"
	// The commit that the branch is at could not be given a name of its own, so the
	// branch did not move. The next ensure tries again.
	ruleResetOldTipNotSaved = "reset_old_tip_not_saved"

	// The restore stopped (worktree_restore.go), and the worktree is as it was before
	// it, or taken away again when this ensure was making it. A snapshot that is not
	// this folder's is refused by ruleSnapshotRefOutsideFeature, before anything is
	// created.
	ruleSnapshotRestoreFailed = "snapshot_restore_failed"
)
