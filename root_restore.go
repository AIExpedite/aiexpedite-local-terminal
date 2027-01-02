// File: root_restore.go
// -----------------------------------------------------------------------------
// __root_restore__ — return a root checkout to its default branch
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §4.8).
//
// Today the repo sync's `switch` is the only thing that ever returns a root to
// its default branch after an author creates `feature/<kebab>` in it. §4.6
// removes that switch, so without a replacement every root parked on a feature
// branch would stay there forever, never fast-forward again, and read-only
// analysis would read a stale branch indefinitely. The feature whose branch the
// root holds could also never get a worktree at all.
//
// THE DEVICE RE-CHECKS EVERYTHING AND ABORTS ON ANY MISMATCH. The server's
// evaluation is a PRE-FILTER that decides whether to send this command at all;
// it is never the authority, because between that read and the switch a person
// can start a session, check out their own branch or edit the tree. So all four
// conditions are re-read HERE:
//
//  1. CLEAN — no uncommitted and no untracked changes — and idle;
//  2. on a branch the platform RECORDED CREATING, looked up in the records the
//     server sends, NEVER matched by name. This is a portability rule, not a
//     detail: `feature/*` is the single most common hand-rolled branch
//     convention there is, so a name test would move other people's branches on
//     most codebases. No record → not ours → never moved;
//  3. every commit on that branch is PUSHED. Deliberate belt-and-braces:
//     switching away loses nothing on its own, because the branch ref keeps
//     every commit reachable. Requiring "pushed" anyway means a restore never
//     even momentarily leans on a local-only ref;
//  4. presence is idle or away, never active.
//
// If any condition fails the root is left exactly as it is and reported. A
// branch the person checked out themselves is never moved, whatever state it is
// in. The restore is NEVER REQUIRED: a stale-but-known root costs a stale read,
// while a wrong switch costs a person's working state.
//
// WHICH checkout that is, is the server's word, so it is held to three things: it is
// under the root the command names and reached from there through no link, this
// computer lets the platform use its repository (repository_registry.go), and it is
// one and the same folder from the first look to the switch.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Refusal reasons. Persisted vocabulary: they reach the Computers tab, which
// names the failing condition so a person can clear it.
const (
	restoreReasonFenceUnavailable  = "fence_unavailable"
	restoreReasonPresenceActive    = "presence_active"
	restoreReasonPresenceStale     = "presence_stale"
	restoreReasonNotCheckout       = "not_a_checkout"
	restoreReasonInsideAixwt       = "inside_aixwt"
	restoreReasonAlreadyOnDefault  = "already_on_default"
	restoreReasonDetachedHead      = "detached_head"
	restoreReasonBranchNotRecorded = "branch_not_recorded"
	restoreReasonNotClean          = "not_clean"
	restoreReasonIndexLockPresent  = "index_lock_present"
	restoreReasonUnpushedCommits   = "unpushed_commits"
	restoreReasonDefaultMissing    = "default_branch_missing"
	restoreReasonSwitchFailed      = "switch_failed"
	restoreReasonStateUnreadable   = "state_unreadable"
)

type rootRestoreRequest struct {
	// Root contains the restore: repoPath has to be under it, or be it, and no name on
	// the way may be a link.
	Root     string `json:"root"`
	RepoPath string `json:"repoPath"`
	// DefaultBranch is the branch to return to.
	DefaultBranch string `json:"defaultBranch"`
	Remote        string `json:"remote"`
	// RecordedBranches are the branches the platform RECORDED CREATING in this
	// checkout (from the worktree registry and the feature's own record). The
	// current branch must be one of them, exactly. Never a name pattern.
	RecordedBranches []string `json:"recordedBranches"`
	// PresenceAt is when the server TOOK the presence reading below, RFC3339.
	// Required, and refused when older than presenceReadingMaxAge.
	//
	// Without it a reading has no shelf life, and this dispatch does not arrive
	// instantly: Pub/Sub redelivers, and a command that sat in a retry can
	// reach the device long after "idle" stopped being true. The device has no
	// presence signal of its own to re-check against (nothing here reads input
	// idle time), so an age bound is the honest substitute — it cannot make the
	// reading current, it can only refuse to act on a stale one.
	PresenceAt string `json:"presenceAt"`

	// Presence is the server's presence reading: "active" | "idle" | "away".
	// Active refuses. An empty value also refuses, because an unknown presence
	// is not evidence that the person is away.
	Presence string `json:"presence"`
}

type rootRestoreResult struct {
	RepoPath   string `json:"repoPath"`
	Restored   bool   `json:"restored"`
	Refused    bool   `json:"refused"`
	Reason     string `json:"reason,omitempty"`
	Detail     string `json:"detail,omitempty"`
	FromBranch string `json:"fromBranch,omitempty"`
	ToBranch   string `json:"toBranch,omitempty"`
	Head       string `json:"head,omitempty"`
	Detached   bool   `json:"detached,omitempty"`
	// ChecksPassed names the re-checks that held ON THE DEVICE, in order.
	ChecksPassed []string `json:"checksPassed,omitempty"`
	// IdleEvidence names what the device could actually verify about idleness.
	// It is deliberately explicit about being incomplete — see the comment on
	// collectIdleEvidence.
	IdleEvidence []string `json:"idleEvidence,omitempty"`
	DirtyPaths   []string `json:"dirtyPaths,omitempty"`
}

func refuseRestore(res rootRestoreResult, reason, detail string) (rootRestoreResult, error) {
	res.Refused = true
	res.Reason = reason
	res.Detail = detail
	return res, nil
}

// restoreRootCheckout re-checks every condition on the device, under a
// root-use fence held across the re-check AND the switch, and aborts on any
// mismatch.
// presenceReadingMaxAge is how long a presence reading stays actionable.
//
// Two minutes: long enough that an ordinary dispatch never trips it, short
// enough that a redelivered or retried one does. The restore is never
// required, so refusing a stale reading costs a tick and nothing else.
const presenceReadingMaxAge = 2 * time.Minute

// checkPresenceReadingAge refuses a reading that is missing, unparseable, too
// old, or dated in the future. The future case is not pedantry: a reading
// stamped ahead of this device's clock would otherwise never expire, so clock
// skew would silently disable the bound. One minute of tolerance absorbs
// ordinary skew between the server and the device.
func checkPresenceReadingAge(presenceAt string, now time.Time) error {
	raw := strings.TrimSpace(presenceAt)
	if raw == "" {
		return fmt.Errorf("the dispatch carried no presenceAt, so the presence reading has no known age")
	}
	stamp, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return fmt.Errorf("presenceAt %q is not an RFC3339 timestamp", presenceAt)
	}
	if age := now.Sub(stamp); age > presenceReadingMaxAge {
		return fmt.Errorf("the presence reading is %s old (max %s), so it is no longer evidence the person is away",
			age.Round(time.Second), presenceReadingMaxAge)
	}
	if stamp.Sub(now) > presenceClockSkewTolerance {
		return fmt.Errorf("presenceAt %s is ahead of this device's clock, so its age cannot be trusted", raw)
	}
	return nil
}

// presenceClockSkewTolerance is how far ahead of the device a server stamp may
// sit before its age stops meaning anything.
const presenceClockSkewTolerance = time.Minute

func restoreRootCheckout(ctx context.Context, req rootRestoreRequest) (rootRestoreResult, error) {
	res := rootRestoreResult{}
	if len(req.RecordedBranches) > maxRecordedBranches {
		return res, fmt.Errorf("too many recorded branches (%d, max %d)", len(req.RecordedBranches), maxRecordedBranches)
	}
	repoPath := strings.TrimSpace(req.RepoPath)
	if repoPath == "" || !filepath.IsAbs(repoPath) {
		return res, policyRefusal(ruleMainRepoNotAbsolute, fmt.Sprintf("repoPath %q must be absolute", req.RepoPath))
	}
	repoPath = filepath.Clean(repoPath)
	res.RepoPath = repoPath
	if pathHasWorktreeRootSegment(repoPath) {
		return refuseRestore(res, restoreReasonInsideAixwt,
			fmt.Sprintf("%s is a worktree, not a root checkout", repoPath))
	}
	root := strings.TrimSpace(req.Root)
	switch {
	case root == "":
		return res, policyRefusal(rulePathRootMissing, "the dispatch named no root")
	case !filepath.IsAbs(root):
		return res, policyRefusal(rulePathRootNotAbsolute, fmt.Sprintf("root %q is not absolute", req.Root))
	case !isPathWithin(root, repoPath):
		return res, policyRefusal(rulePathNotUnderRoot,
			fmt.Sprintf("%s is not under the recorded root %s", repoPath, filepath.Clean(root)))
	}
	if !isGitCheckout(repoPath) {
		return refuseRestore(res, restoreReasonNotCheckout, repoPath+" is not a git checkout")
	}
	defaultBranch, remote := strings.TrimSpace(req.DefaultBranch), remoteOrDefault(req.Remote)
	if defaultBranch == "" {
		return res, fmt.Errorf("defaultBranch is required")
	}
	if err := checkGitNames(defaultBranch, remote); err != nil {
		return res, err
	}
	res.ToBranch = defaultBranch

	// Presence first: it costs nothing and it is the condition that most often
	// says "not now". An unknown presence refuses, because absence of a reading
	// is not evidence the person is away.
	//
	// This is the SERVER's reading, not a device fact — the device has no
	// presence signal to re-check it against — so its age is bounded and a
	// missing or unparseable timestamp refuses.
	switch strings.ToLower(strings.TrimSpace(req.Presence)) {
	case "idle", "away":
		if rerr := checkPresenceReadingAge(req.PresenceAt, time.Now()); rerr != nil {
			return refuseRestore(res, restoreReasonPresenceStale, rerr.Error())
		}
		res.ChecksPassed = append(res.ChecksPassed, "presence_idle_or_away")
	default:
		return refuseRestore(res, restoreReasonPresenceActive,
			fmt.Sprintf("presence is %q; a restore runs only while the person is idle or away", req.Presence))
	}

	// ── THE FENCE ───────────────────────────────────────────────────────────
	// Held across the re-check AND the switch, and released immediately after.
	// A restore that cannot acquire it ABORTS rather than proceeding on a stale
	// read.
	//
	// IT IS COOPERATIVE AND CANNOT BIND A PERSON'S OWN `git` OR AN IDE. It is a
	// process-local mutex: a person's `git` in a terminal and an IDE writing to
	// the tree consult no device mutex, so the fence closes PLATFORM-INTERNAL
	// races only and a residual external window remains between the re-check
	// and the switch. There is no honest way to close it without an OS-level
	// lock the platform does not have. What makes that acceptable is that the
	// restore is never required, runs only while the person is idle or away,
	// and is attempted only from a tree the re-check found clean — so the
	// realistic failure is a lost SWITCH, not lost content.
	release, ok := acquireRootUseFence(repoPath)
	if !ok {
		return refuseRestore(res, restoreReasonFenceUnavailable,
			"another platform operation holds the root-use fence for "+repoPath)
	}
	defer release()
	res.ChecksPassed = append(res.ChecksPassed, "root_use_fence_held")

	ctx, _, err := openMainRepository(ctx, repoPath, false)
	if worktreePolicyRuleOf(err) != "" {
		return res, err
	}
	if err != nil {
		return refuseRestore(res, restoreReasonStateUnreadable, err.Error())
	}
	repo := gitRepositoryOf(ctx)
	if repo.bare {
		return refuseRestore(res, restoreReasonNotCheckout, repoPath+" holds no files of its own")
	}
	// Until the switch is over it stays where it is, where the system can do that, and
	// every git call looks again that it is the same folder (placeOf).
	letGo, err := repo.folder.hold()
	if err != nil {
		return refuseRestore(res, restoreReasonStateUnreadable, repositoryFolderError(err).Error())
	}
	defer letGo()
	// It was opened by its path, and a link on the way was followed. So the same names
	// are followed once more from the root, where each has to be a folder, and they have
	// to end at the folder that was opened.
	below, err := folderBelow(root, repoPath)
	switch {
	case errors.Is(err, errStrictLink):
		return res, policyRefusal(rulePathComponentIsLink, fmt.Sprintf("%v, and a restore goes through none", err))
	case err != nil:
		return refuseRestore(res, restoreReasonStateUnreadable, err.Error())
	case !below.is(repo.folder.identity):
		return refuseRestore(res, restoreReasonStateUnreadable, replacedMeanwhile(repoPath).Error())
	}
	res.ChecksPassed = append(res.ChecksPassed, "checkout_allowed_and_under_root")

	state, serr := wtReadState(ctx, repoPath)
	if serr != nil {
		return refuseRestore(res, restoreReasonStateUnreadable, serr.Error())
	}
	res.FromBranch, res.Head, res.Detached = state.Branch, state.Head, state.Detached
	res.DirtyPaths = state.DirtyPaths

	if state.Detached {
		return refuseRestore(res, restoreReasonDetachedHead,
			"the root is on a detached HEAD, which the platform did not record creating")
	}
	if state.Branch == defaultBranch {
		res.Reason = restoreReasonAlreadyOnDefault
		res.ChecksPassed = append(res.ChecksPassed, "already_on_default")
		return res, nil
	}

	// Condition 2: looked up in the records, NEVER matched by name.
	if !containsExact(req.RecordedBranches, state.Branch) {
		return refuseRestore(res, restoreReasonBranchNotRecorded,
			fmt.Sprintf("the platform has no record of creating %q in this checkout, so it is not ours to move", state.Branch))
	}
	res.ChecksPassed = append(res.ChecksPassed, "branch_recorded_as_platform_created")

	// Condition 1: clean (uncommitted AND untracked).
	if state.Dirty {
		return refuseRestore(res, restoreReasonNotClean,
			fmt.Sprintf("%d uncommitted or untracked path(s)", len(state.DirtyPaths)))
	}
	if len(state.foreign) > 0 {
		return refuseRestore(res, restoreReasonNotClean,
			state.foreign[0]+" is a git repository of its own, which was not looked into")
	}
	res.ChecksPassed = append(res.ChecksPassed, "clean")

	idle, lockPath := collectIdleEvidence(repo.gitDir)
	res.IdleEvidence = idle
	if lockPath != "" {
		return refuseRestore(res, restoreReasonIndexLockPresent,
			"a git operation is in progress ("+lockPath+" exists)")
	}

	// Condition 3: every commit pushed.
	unpushed, sample, uerr := wtUnpushedCommits(ctx, repoPath, remote, defaultBranch)
	if uerr != nil {
		return refuseRestore(res, restoreReasonUnpushedCommits, uerr.Error())
	}
	if unpushed {
		return refuseRestore(res, restoreReasonUnpushedCommits,
			fmt.Sprintf("%d commit(s) on %q are not pushed", len(sample), state.Branch))
	}
	res.ChecksPassed = append(res.ChecksPassed, "fully_pushed")

	target, terr := wtRevParse(ctx, repoPath, "refs/heads/"+defaultBranch)
	if terr != nil {
		return refuseRestore(res, restoreReasonStateUnreadable, terr.Error())
	}
	if target == "" {
		return refuseRestore(res, restoreReasonDefaultMissing,
			fmt.Sprintf("this checkout has no local %q to return to", defaultBranch))
	}

	// If another worktree holds the default branch, git refuses to switch to
	// it — so detach the root at the target instead, which is what the repo
	// sync already does for a held ref (a held ref would make the holder's
	// index look modified).
	heldElsewhere, herr := defaultBranchHeldElsewhere(ctx, repoPath, defaultBranch)
	if herr != nil {
		return refuseRestore(res, restoreReasonStateUnreadable, herr.Error())
	}
	// --quiet, both: git ends a switch with a list of what is changed, and looks into every
	// submodule for it (git_submodules.go).
	if heldElsewhere {
		if _, cerr := wtGit(ctx, repoPath, "checkout", "--quiet", "--detach", target); cerr != nil {
			return refuseRestore(res, restoreReasonSwitchFailed, cerr.Error())
		}
		res.Restored = true
		res.Detached = true
		res.Head = target
		res.ChecksPassed = append(res.ChecksPassed, "detached_at_default_held_elsewhere")
		return res, nil
	}
	if _, cerr := wtGit(ctx, repoPath, "switch", "--quiet", "--no-guess", "--", defaultBranch); cerr != nil {
		// A failed or refused switch is REPORTED, never retried blindly.
		return refuseRestore(res, restoreReasonSwitchFailed, cerr.Error())
	}
	after, _ := wtReadState(ctx, repoPath)
	res.Restored = true
	res.Head, res.Detached = after.Head, after.Detached
	res.ChecksPassed = append(res.ChecksPassed, "switched")
	return res, nil
}

// collectIdleEvidence names what this device can actually verify about a root
// being idle, and returns the path of a git lock if one is present.
//
// IT IS DELIBERATELY INCOMPLETE, and saying so is the point. §4.8 condition 1
// is "clean AND idle, with no live session or execution using it as its working
// folder". This agent has no registry of which folder each live CLI session is
// working in — the session managers do not record one — so the device cannot
// check that half today. What it can check, and reports:
//
//   - the ROOT-USE FENCE: no other platform operation in this process holds
//     the root (acquired by the caller before this runs);
//   - NO GIT LOCK: `.git/index.lock` absent, which is direct evidence that no
//     git process is mid-operation in this checkout.
//
// The server's "no live execution" pre-filter is therefore still load-bearing
// for that one condition. Building the session-cwd registry so the device can
// re-check it too is recorded as remaining work rather than claimed here.
func collectIdleEvidence(gitDir string) ([]string, string) {
	evidence := []string{"root_use_fence", "server_prefilter_no_live_execution"}
	lock := filepath.Join(gitDir, "index.lock")
	if _, err := os.Lstat(lock); err == nil {
		return evidence, lock
	}
	return append(evidence, "no_git_index_lock"), ""
}

// folderBelow is the folder at path, which is root itself or inside it, reached from
// root through no link.
func folderBelow(root, path string) (folderIdentity, error) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return folderIdentity{}, err
	}
	d, err := openStrictBelow(root, rel)
	if err != nil {
		return folderIdentity{}, err
	}
	defer d.Close()
	return d.identity()
}

// defaultBranchHeldElsewhere reports whether a worktree OTHER than repoPath has
// the default branch checked out.
func defaultBranchHeldElsewhere(ctx context.Context, repoPath, defaultBranch string) (bool, error) {
	entries, err := wtListWorktrees(ctx, repoPath)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if e.Branch != defaultBranch {
			continue
		}
		if pathIdentityKey(e.Path) != pathIdentityKey(repoPath) {
			return true, nil
		}
	}
	return false, nil
}

// containsExact is an exact, case-sensitive membership test. Branch names are
// case-sensitive in git, and a case-insensitive match here would let
// `Feature/x` stand in for a recorded `feature/x`.
func containsExact(list []string, want string) bool {
	if want == "" {
		return false
	}
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}
