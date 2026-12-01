// File: worktree_capabilities.go
// -----------------------------------------------------------------------------
// `capabilities.worktree`: what this build does with a worktree beyond the
// built-ins, one boolean per behaviour
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §10).
//
// The block's key is shared-constants DEVICE_WORKTREE_CAPABILITY_BLOCK and the
// flag names are its DEVICE_WORKTREE_FEATURES, declared there once. The server
// reads a flag only through `deviceWorktreeFeature`: a literal `true` means the
// computer can, and anything else, absence included, means it cannot. So a flag
// field is never omitempty: a build that one day reports `false` must say so,
// not vanish into "an older desktop app".
//
// `worktreeBuiltIns`, `signedExecutionId` and `signedCommandExpiry` are not
// worktree features. They stay at the top level of `capabilities` under their
// own readers (systemInfo.go), and never move into this block.
//
// Each desktop-app card adds its own flag here, in the release that carries
// its behaviour.
// -----------------------------------------------------------------------------

package main

// worktreeCapabilities is `terminalAgents/{agentId}.capabilities.worktree`.
type worktreeCapabilities struct {
	// SubmoduleProof (DEVICE_WORKTREE_FEATURES.SUBMODULE_PROOF):
	// `__worktree_remove__` keeps a worktree whose submodules hold work, or
	// that is in the middle of a git operation (worktree_remove_proofs.go):
	// the operation markers and unmerged index entries; submodule commits that
	// no remote-tracking ref and no default-branch pin reach, tags counted as
	// neither; and a submodule's own uncommitted files. No server card reads it
	// in Phase 1; it shows which computers run the proofs.
	SubmoduleProof bool `json:"submoduleProof"`
}
