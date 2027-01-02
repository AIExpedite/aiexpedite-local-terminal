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
// Beside the flags sit three facts about this computer's git,
// DEVICE_WORKTREE_GIT_FIELDS (worktree_git_version.go). They are not flags, and
// for them absence means "not known": all three are omitted together when git's
// version does not parse.
//
// `worktreeBuiltIns`, `signedExecutionId` and `signedCommandExpiry` are not
// worktree features. They stay at the top level of `capabilities` under their
// own readers (systemInfo.go), and never move into this block.
//
// Each desktop-app card adds its own flag here, in the release that carries
// its behaviour.
// -----------------------------------------------------------------------------

package main

// newWorktreeCapabilities is the block's flags as this build sets them, in
// newMachineCapabilities, before any probe runs. The git facts are added later
// by the machine-info gather (applyWorktreeGitVerdict).
func newWorktreeCapabilities() *worktreeCapabilities {
	return &worktreeCapabilities{
		SubmoduleProof: true,
		ScopedBusy:     processCwdScanSupported || trashRenameIsBusyProbe,
		Trash:          true,
		DiskFloor:      true,
		BranchReset:    true,
		SnapshotRescue: true,

		DiscardUnregistered: true,
		DiscardReview:       true,
		SnapshotExpiry:      true,

		WorktreeInclude: true,
	}
}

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

	// ScopedBusy (DEVICE_WORKTREE_FEATURES.SCOPED_BUSY): `__worktree_remove__`
	// holds the feature-folder fence and checks that nothing is using the
	// folder before it removes it, otherwise it answers `busy`
	// (worktree_busy.go). terminal-service sends `minIdleMs` only to a
	// computer that reports it (terminal-service #566, T1.8), because an
	// older build would ignore the field and drop the idle proof.
	//
	// True only on a build whose probe works: Linux and macOS, whose process
	// scan this is (processCwdScanSupported), and Windows, whose probe is the
	// rename to trash: a rename that something holds is refused there, and
	// answered busy `rename_denied` (trashRenameIsBusyProbe,
	// worktree_trash_windows.go). A build that answered `probe_failed` on
	// every removal would never be cleaned.
	ScopedBusy bool `json:"scopedBusy"`

	// Trash (DEVICE_WORKTREE_FEATURES.TRASH): `__worktree_remove__` renames
	// the worktree into `<root>/aixwt/.aix-trash`, answers `removed` with
	// `reclaim: "deferred"`, and the reaper frees the bytes after the answer
	// (worktree_trash.go). No server gates on it: the pass's removal cap is
	// the same on every computer. It shows which computers answer without the
	// in-place delete.
	Trash bool `json:"trash"`

	// DiskFloor (DEVICE_WORKTREE_FEATURES.DISK_FLOOR): `__worktree_ensure__`
	// refuses to CREATE a worktree or a companion, with rule `disk_low`, while
	// its own reading of the root's free space is below the hard floor
	// (worktree_disk_floor.go). No server gates on it, because the app refuses
	// on its own.
	DiskFloor bool `json:"diskFloor"`

	// BranchReset (DEVICE_WORKTREE_FEATURES.BRANCH_RESET): `__worktree_ensure__`
	// honours `resetBranchToRemote` (worktree_branch_reset.go).
	// terminal-service sends it only to a computer that reports this, because an
	// older build would ignore the field and answer on the old commits.
	BranchReset bool `json:"branchReset"`

	// SnapshotRescue (DEVICE_WORKTREE_FEATURES.SNAPSHOT_RESCUE):
	// `__worktree_remove__` with `snapshotUncommitted` saves a dirty worktree's
	// uncommitted and untracked files in a local snapshot commit and then
	// removes the folder (worktree_snapshot.go). terminal-service asks for a
	// snapshot only on a computer that reports it, because an older build
	// ignores the field and keeps the folder.
	SnapshotRescue bool `json:"snapshotRescue"`

	// DiscardUnregistered (DEVICE_WORKTREE_FEATURES.DISCARD_UNREGISTERED):
	// `__worktree_remove__` names the registration check a `not_registered`
	// folder failed in `keptCode`, and with `discardUnregistered` removes a
	// folder that failed one of the three that leave nothing of another
	// repository's in it (worktree_discard.go). terminal-service offers Delete
	// folder only on a computer that reports it.
	DiscardUnregistered bool `json:"discardUnregistered"`

	// DiscardReview (DEVICE_WORKTREE_FEATURES.DISCARD_REVIEW):
	// `__worktree_remove__` answers `reportOnly` with what is in the folder now,
	// and `discardUncommitted` removes the folder only while that is still what
	// is in it (worktree_discard.go). terminal-service offers Discard only on a
	// computer that reports it.
	DiscardReview bool `json:"discardReview"`

	// SnapshotExpiry (DEVICE_WORKTREE_FEATURES.SNAPSHOT_EXPIRY): this build has
	// `__worktree_snapshot_delete__` (worktree_snapshot_delete.go).
	// terminal-service sends it only to a computer that reports this, because an
	// older build would look the name up on PATH.
	SnapshotExpiry bool `json:"snapshotExpiry"`

	// WorktreeInclude (DEVICE_WORKTREE_FEATURES.WORKTREE_INCLUDE):
	// `__worktree_ensure__` honours `useWorktreeInclude` and copies a file only
	// when git ignores it in the new worktree, and `__worktree_remove__` saves
	// the files `includeFiles` and `useWorktreeInclude` name in its snapshot
	// (worktree_include.go). terminal-service sends a list of files only to a
	// computer that reports it, because an older build copies one without that
	// check.
	WorktreeInclude bool `json:"worktreeInclude"`

	// RestoreSnapshot (DEVICE_WORKTREE_FEATURES.RESTORE_SNAPSHOT):
	// `__worktree_ensure__` honours `restoreSnapshotRef` (worktree_restore.go), and
	// `restoreSnapshotSince`. An app that does not know the second one reports this
	// too, and is told by its answer, which has no `snapshotRestore`.
	// Set by the machine-info gather beside GitMeetsFloor and true only with it:
	// a git that reads back no version cannot be trusted with the write.
	// terminal-service sends the ref only to a computer that reports it, because
	// an older build would ignore the field and start the run without its work.
	RestoreSnapshot bool `json:"restoreSnapshot"`

	// The git facts (DEVICE_WORKTREE_GIT_FIELDS, T1.13), set by the machine-info
	// gather (applyWorktreeGitVerdict), never by newMachineCapabilities: they
	// come from a probe, and the flags above do not.
	//
	// GitVersion (`gitVersion`) is git's version as <major>.<minor>.<patch>.
	// Nothing branches on it; it explains the other two, and terminal-service
	// is to send `enforceGitFloor` only to a computer that reports it, because
	// that is the build that reads the field (Not built (T1.14)).
	GitVersion string `json:"gitVersion,omitempty"`
	// GitMeetsFloor (`gitMeetsFloor`) is whether git is at or above
	// WORKTREE_MIN_GIT_VERSION. terminal-service is to read it only through
	// shared-constants `deviceGitBelowWorktreeFloor` (Not built (T1.14)), which
	// is true only for a literal `false`. omitempty on the POINTER, so a
	// measured `false` is still sent: absent means "not known", which never
	// turns worktrees off, and `false` means below the floor.
	GitMeetsFloor *bool `json:"gitMeetsFloor,omitempty"`
	// GitSubmoduleSafe (`gitSubmoduleSafe`) is whether git carries every fix
	// for the vulnerabilities a branch-controlled `.gitmodules` reaches
	// (gitSubmoduleFixes). The desktop app itself decides a new worktree's
	// submodules on the same verdict (ensureWorktree). A pointer for the same
	// reason as GitMeetsFloor.
	GitSubmoduleSafe *bool `json:"gitSubmoduleSafe,omitempty"`
}
