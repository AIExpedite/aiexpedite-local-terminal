// File: worktree_remove.go
// -----------------------------------------------------------------------------
// __worktree_remove__ and __worktree_evict_deps__
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §9.2).
//
// THE ORDER IS THE WHOLE SAFETY PROPERTY:
//
//	0. read the worktree's ONE administrative directory name while the worktree
//	   still exists;
//	1. RENAME the directory into `<root>/aixwt/.aix-trash/<entry>`, check that
//	   nothing was written into it after the proofs, and unlink its `.git`
//	   pointer (worktree_trash.go). The bytes are freed after the answer, by the
//	   reaper's link-safe walk, which unlinks reparse points and never descends
//	   them;
//	2. exactly that ONE admin directory is removed under the main repository's
//	   .git/worktrees/ — never `git worktree prune`, which takes no target
//	   operand and would drop the record of EVERY worktree whose tree is
//	   missing, including a person's own on an unmounted drive or a disconnected
//	   share.
//
// Never the record before the rename: that leaves an unregistered folder,
// which wedges. Never the record before the pointer unlink: git gives a freed
// admin name to the next worktree with the same repository folder name.
//
// `git worktree remove` is not used and must not be: it deletes the working
// tree recursively itself, so it would traverse the very junctions the walk
// exists to avoid — exactly the sequence that emptied `local/node_modules` and
// both shared repositories on 2026-09-17.
//
// Before any of that, the DEVICE (never the server) checks that the path
// matches the pattern and sits under its recorded root, that nothing is using
// the feature folder (the fence and the busy check, worktree_busy.go: run
// first and again immediately before the rename), that HEAD and branch are
// what the server expects, that nothing is uncommitted, and that nothing is
// unpushed. What is in use, or a proof that ran out of time, answers BUSY:
// nothing removed, nothing spent, asked again later. Uncommitted work is never
// deleted unsaved: the worktree is KEPT and reported, or, only when the request
// asks for it (`snapshotUncommitted`), every uncommitted file is first saved in
// a snapshot commit in the main repository (worktree_snapshot.go), with the
// ignored files its owner declared (worktree_include.go). Commits that
// exist only here are given a name that outlives the
// directory — usually the worktree's own branch, which already holds them;
// otherwise a LOCAL aix/rescue/… ref in the main repository
// (worktree_rescue.go). Nothing is pushed to anybody's remote unless the
// caller asked for it, and only if the rescue fails is the worktree kept.
//
// The ONE exception is `discardChanges`, sent only by a confirmed feature
// delete (VOICE_DELETE_GATE.md §5): the person was told, before confirming,
// that the feature's code on this computer goes "including uncommitted
// changes". It skips the two work proofs (uncommitted, unpushed — and with
// them the rescue push) and the operation-in-progress checks (the markers and
// the index's unmerged entries, worktree_remove_proofs.go), whose state is
// uncommitted changes too, and the check after the rename, which has nothing
// to compare with a tree that may be dirty. The path policy, the registration
// check, the branch / head checks, the submodules' commit proof, the rename to
// trash and the reaper's link-safe walk all still run, so it can never remove
// a path outside the registered worktree, nor a submodule commit that no
// remote ref and no default-branch pin reach. A request that also sets
// `snapshotUncommitted` saves, and its `discardChanges` is ignored.
//
// An owner's own discards are worktree_discard.go's, and keep more:
// `discardUncommitted` gives up only the files its review showed, never a
// commit, and `discardUnregistered` a folder that is no registered worktree.
// `reportOnly` is that review.
// -----------------------------------------------------------------------------

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Kept reasons. Persisted vocabulary: they reach the registry's `keptReason`
// and the Computers tab.
const (
	keptReasonBranchMismatch   = "branch_mismatch"
	keptReasonHeadMismatch     = "head_mismatch"
	keptReasonUncommittedWork  = "uncommitted_work"
	keptReasonUnpushedWork     = "unpushed_work"
	keptReasonRescuePushFailed = "rescue_push_failed"
	// The commits could not be given a name that outlives the worktree: the
	// local ref could not be created, or HEAD could not be read. Distinct from
	// rescue_push_failed because the remedies differ — one is a network or
	// permission problem on somebody's remote, this one is local.
	keptReasonRescueFailed    = "rescue_failed"
	keptReasonNotRegistered   = "not_registered"
	keptReasonStateUnreadable = "state_unreadable"
)

type worktreeRemoveRequest struct {
	Root     string `json:"root"`
	MainRepo string `json:"mainRepo"`
	Path     string `json:"path"`
	// Branch and Head are what the SERVER expects. A mismatch keeps the
	// worktree: the server's view is stale, and this is the window in which a
	// person could have committed.
	Branch        string `json:"branch"`
	Head          string `json:"head"`
	Remote        string `json:"remote"`
	DefaultBranch string `json:"defaultBranch"`
	// RescueBranch defaults to aix/rescue/<featureFolder>/<repoFolder>.
	RescueBranch string `json:"rescueBranch"`
	// AllowRescuePush is OPT-IN: absent or false means the commits are saved
	// LOCALLY (worktree_rescue.go), never pushed. It used to default to TRUE,
	// and the hourly sweep never sends it — so an unattended timer was creating
	// a vendor-named branch in the owner's GitHub, visible to their whole
	// organisation, for work they never asked us to publish.
	AllowRescuePush *bool `json:"allowRescuePush"`
	// DiscardChanges skips the uncommitted / unpushed proofs (a confirmed
	// feature delete). Absent = false, so an older server never sends it.
	DiscardChanges bool `json:"discardChanges"`
	// SnapshotUncommitted asks for a dirty worktree's uncommitted and untracked
	// files to be saved in a local snapshot, and the folder removed
	// (worktree_snapshot.go). Without it a dirty worktree is kept. It wins over
	// DiscardChanges: saving is the safe reading of a request that asks for
	// both.
	SnapshotUncommitted bool `json:"snapshotUncommitted"`
	// IncludeFiles (the owner's list) and UseWorktreeInclude (the root
	// checkout's `.worktreeinclude`) name files git ignores that are work when
	// they are not the root checkout's copy: a snapshot saves them too
	// (ignoredFilesToSave), and a review names them (declaredIn). Read with
	// SnapshotUncommitted, ReportOnly and DiscardUncommitted.
	IncludeFiles       []string `json:"includeFiles"`
	UseWorktreeInclude bool     `json:"useWorktreeInclude"`
	// ReportOnly asks what is in the folder now, and changes nothing. It wins
	// over every other field.
	ReportOnly bool `json:"reportOnly"`
	// DiscardUncommitted is the owner's Discard of what the review with
	// ExpectDigest and ExpectHead showed (worktree_discard.go). It wins over
	// DiscardChanges, which keeps less.
	DiscardUncommitted bool         `json:"discardUncommitted"`
	ExpectDigest       string       `json:"expectDigest"`
	ExpectHead         expectedHead `json:"expectHead,omitzero"`
	// DiscardUnregistered is the owner's Delete folder: it applies only to a
	// folder whose registration check fails in this call
	// (discardUnregisteredFolder).
	DiscardUnregistered bool `json:"discardUnregistered"`
	// ClaimedAt is when the server claimed this removal, in epoch milliseconds
	// of its own clock. Read when the folder is already gone, to tell a snapshot
	// this claim took from an earlier removal's (findSavedSnapshot).
	ClaimedAt int64 `json:"claimedAt"`
	// MinIdleMs is the idle time the pass's retention rule applied (plan
	// §9.2.3), at least an hour. With it the busy check also answers busy for
	// a git command (`recent_git_activity`) or an edit to a dirty file
	// (`recent_edit`) inside that window (worktree_busy.go). Zero or less
	// means none; above 30 days reads as 30 days (worktreeMinIdle). Only the
	// pass sends it, and only to a computer that reports `scopedBusy` (T1.8):
	// an owner who has just committed must not be told their
	// folder is busy, so a feature delete and the owner's routes never do.
	MinIdleMs int64 `json:"minIdleMs"`
}

type worktreeRemoveResult struct {
	Path    string `json:"path"`
	Rel     string `json:"rel"`
	Removed bool   `json:"removed"`
	Kept    bool   `json:"kept"`
	// Busy says something was using the folder, so NOTHING was removed and
	// nothing waits for a person: the server spends no attempt and asks again
	// later (T1.5, which reads the answer only through shared-constants
	// classifyWorktreeRemoveAnswer). Exactly one of Removed, Kept and Busy is
	// true. Additive: all three busy fields are omitted on any other answer.
	Busy bool `json:"busy,omitempty"`
	// BusyReason is one of worktree_busy.go's busy reasons
	// (WORKTREE_REMOVE_BUSY_REASONS).
	BusyReason string `json:"busyReason,omitempty"`
	// BusyObservedAgeMs is how long before this answer the observed change
	// happened, for `recent_git_activity` and `recent_edit` only
	// (worktreeBusyObservedReasons). The server records the row busy at its
	// OWN time minus this age, so a computer clock that is off moves nothing.
	// An age of zero is omitted, which the server reads the same way: busy
	// now.
	BusyObservedAgeMs int64  `json:"busyObservedAgeMs,omitempty"`
	KeptReason        string `json:"keptReason,omitempty"`
	// KeptCode is the finer cause beside a kept reason: `operation_in_progress`
	// or `submodule_work` (worktree_remove_proofs.go), why a snapshot could not
	// be taken (worktree_snapshot.go), which registration check failed, or
	// `changed_since_review` (worktree_discard.go).
	// Additive: an older server stores the reason and the detail and ignores it.
	KeptCode        string `json:"keptCode,omitempty"`
	Detail          string `json:"detail,omitempty"`
	AdminDir        string `json:"adminDir,omitempty"`
	AdminDirRemoved bool   `json:"adminDirRemoved"`
	RescuePushed    bool   `json:"rescuePushed,omitempty"`
	// RescueBranch is the ref that now holds the commits — the worktree's OWN
	// branch when that already named them, otherwise the aix/rescue/... ref this
	// removal created, otherwise the ref it pushed.
	RescueBranch string `json:"rescueBranch,omitempty"`
	// RescueOutcome is which of those happened: branch_retained, branch_created
	// or pushed. Empty when there was nothing unpushed to save.
	RescueOutcome string `json:"rescueOutcome,omitempty"`
	// RescueCommits is how many unpushed commits the rescue covered, as counted
	// by the unpushed proof (which samples up to its own bound, so it is a
	// floor). Reported so a retirement says how much work it preserved rather
	// than only that it preserved some.
	RescueCommits int `json:"rescueCommits,omitempty"`
	// The snapshot this removal saved the uncommitted work in
	// (worktree_snapshot.go), on a `removed` answer only: its ref and commit in
	// the main repository, a bounded sample of its paths, their number, the size
	// of the files it saved, whether it has a second parent
	// holding what was staged, and how many ignored files and folders (a folder
	// counts once) went with the worktree unsaved. The three numbers are absent
	// when they are not known (Recovered).
	SnapshotRef       string   `json:"snapshotRef,omitempty"`
	SnapshotCommit    string   `json:"snapshotCommit,omitempty"`
	SnapshotPaths     []string `json:"snapshotPaths,omitempty"`
	SnapshotPathCount *int     `json:"snapshotPathCount,omitempty"`
	SnapshotBytes     *int64   `json:"snapshotBytes,omitempty"`
	Staged            bool     `json:"staged,omitempty"`
	IgnoredDropped    *int     `json:"ignoredDropped,omitempty"`
	// Recovered is true when the folder was already gone and the snapshot above
	// is one an earlier attempt of the same claim took, whose answer was lost.
	// NoSnapshotFound is true when a snapshot was asked for, the folder was
	// already gone, and there is none of this claim.
	Recovered       bool `json:"recovered,omitempty"`
	NoSnapshotFound bool `json:"noSnapshotFound,omitempty"`
	// Deleted stays on the answer with zero counts: a removal renames the
	// folder into the trash, and the reaper deletes it after the answer
	// (worktree_trash.go).
	Deleted linkSafeDeleteStats `json:"deleted"`
	// Reclaim is how the folder's bytes are freed: "deferred", by the trash
	// reaper after this answer. TrashEntry is the folder's entry under
	// `<root>/aixwt/.aix-trash`, its name only. TrashPointerLeft is true when
	// the entry's `.git` pointer could not be unlinked: the admin record is
	// kept, no worktree is created on this computer until the reaper unlinks
	// it, and the answer is still `removed`; the reaper then removes the
	// record (reclaimTrashOrphanRecords). All three additive; no server reads
	// them (build plan card T1.12 step 9).
	Reclaim          string `json:"reclaim,omitempty"`
	TrashEntry       string `json:"trashEntry,omitempty"`
	TrashPointerLeft bool   `json:"trashPointerLeft,omitempty"`
	// ChecksPassed names the device-side proofs that held, in order, so a
	// removal is reported rather than merely claimed.
	ChecksPassed []string `json:"checksPassed,omitempty"`
	// DirtyPaths is a sample of the uncommitted and untracked paths, at most
	// wtMaxDirtySample. A kept answer whose status was read says how many there are,
	// and which commit HEAD is at, "" for none.
	DirtyPaths []string `json:"dirtyPaths,omitempty"`
	DirtyCount *int     `json:"dirtyCount,omitempty"`
	Head       string   `json:"head,omitempty"`
	// HeldEntries is the folders, by their full paths, that a removal of this path held
	// back in the trash for their owner because a write landed in them. They are never
	// deleted automatically. At most maxHeldEntries.
	HeldEntries []string `json:"heldEntries,omitempty"`
	// ChangesDiscarded is true when DiscardChanges removed a tree that held
	// uncommitted or unpushed work, or may have, because its state could not be
	// read; and for every folder an owner discarded.
	ChangesDiscarded bool `json:"changesDiscarded,omitempty"`
	// Notes are what was put right in the folder before it was judged, for a person.
	Notes []string `json:"notes,omitempty"`
	// Report is what is in the folder now: the answer to ReportOnly, with
	// Removed, Kept and Busy all false, and beside `changed_since_review`.
	Report *worktreeRemoveReport `json:"report,omitempty"`
	// FeatureDirRemoved is whether the FEATURE directory above this worktree
	// was empty afterwards and went too. Additive: no caller has to read it.
	FeatureDirRemoved bool `json:"featureDirRemoved,omitempty"`
}

// maxHeldEntries bounds HeldEntries.
const maxHeldEntries = 20

func removeWorktree(ctx context.Context, req worktreeRemoveRequest) (out worktreeRemoveResult, err error) {
	var res worktreeRemoveResult
	var read *wtWorktreeState // the state, once its status was read
	wt, err := resolveWorktreePath(req.Root, req.Path)
	if err != nil {
		return res, err
	}
	defer func() {
		if !out.Removed && wtGitTimedOut(err) {
			// Whatever step it was of: git said nothing, and nothing was removed.
			out.setBusy(worktreeBusyStatusTimeout, 0, err.Error())
			err = nil
		}
		if out.Kept && out.Report == nil && read != nil {
			out.DirtyCount, out.Head = &read.dirtyCount, read.Head
		}
		if !req.ReportOnly {
			held := heldTrashFoldersOf(wt)
			out.HeldEntries = held[:min(len(held), maxHeldEntries)]
		}
		if out.Removed {
			forgetRemovedWorktree(wt)
		}
	}()
	res.Path, res.Rel = wt.Abs, wt.Rel
	res.ChecksPassed = append(res.ChecksPassed, "path_policy")

	if err := checkGitNames(strings.TrimSpace(req.Remote), strings.TrimSpace(req.DefaultBranch)); err != nil {
		return res, err
	}
	// A main repository that git cannot read (mainErr) says nothing about the folder, which
	// then stays, as one that is not registered.
	ctx, mainRepo, mainErr := openMainRepository(ctx, req.MainRepo, false)
	switch {
	case wtGitTimedOut(mainErr):
		// git said nothing about the repository, and nothing was looked at yet.
		res.setBusy(worktreeBusyStatusTimeout, 0, mainErr.Error())
		return res, nil
	case mainErr != nil && (!wt.Exists || worktreePolicyRuleOf(mainErr) != ""):
		return res, mainErr
	}

	if req.ReportOnly {
		return reportWorktreeOnly(ctx, mainRepo, mainErr, wt, req, res), nil
	}
	if err := req.reviewBindingMissingError(); err != nil {
		return res, err
	}
	if len(req.IncludeFiles) > maxSeedFiles {
		return res, fmt.Errorf("too many ignored files to save (%d, max %d)", len(req.IncludeFiles), maxSeedFiles)
	}

	rescueRef := strings.TrimSpace(req.RescueBranch)
	if rescueRef == "" {
		// refComponentFromFolder, not the raw folder: a repository folder may
		// legally begin with a dot (`.github`) and a ref component may not, so
		// the raw name would build a branch `git push` refuses — and it would
		// refuse it at the LAST moment, after the removal decided the work was
		// rescuable.
		rescueRef, err = rescueRefOf(wt)
	} else {
		rescueRef, err = validateRescueRef(rescueRef)
	}
	if err != nil {
		return res, err
	}
	res.RescueBranch = rescueRef

	// The tree is already gone: remove the one stale admin record, by path.
	// This read only answers "nothing to do" without the fence; the record
	// removed is read again under it (removeRecordOfGoneFolder).
	if !wt.Exists {
		adminDir, aerr := findAdminDirForPath(mainRepo, wt.Abs)
		if aerr != nil {
			return res, aerr
		}
		if adminDir == "" {
			saved, serr := lostSnapshotOf(ctx, mainRepo, wt, req, "")
			if serr != nil {
				return res, serr
			}
			res.Removed = true
			res.Detail = "no directory and no admin record for this path" + heldTrashNote(wt)
			res.reportLostSnapshot(req, saved)
			return res, nil
		}
		return removeRecordOfGoneFolder(ctx, wt, mainRepo, req, res)
	}

	// The fence, then the busy check (plan §9.2.5 step 3; worktree_busy.go).
	// Held to the very end: a start in this feature folder is refused until
	// the removal returns, by whichever path. Nothing below this point that
	// finds the folder in use, or cannot tell, deletes anything: it answers
	// busy, which spends nothing.
	minIdle := worktreeMinIdle(req.MinIdleMs)
	featureDir := filepath.Dir(wt.Abs)
	worktreeRemoveBeforeFence()
	release, hit, fenced := fenceFeatureFolder(featureDir)
	if !fenced {
		res.setBusy(hit, 0, fenceRefusalDetail(hit, featureDir))
		return res, nil
	}
	defer release()
	// Before the folder is looked at: a git that is ended may take it away.
	for _, suffix := range []string{makingMarkSuffix, resetMarkSuffix} {
		if mark, marked := readWorktreeMark(wt, suffix); marked {
			mark.endOverdueGit()
		}
	}
	// The folder was there when the path was resolved, before the fence. A
	// second copy of this removal (a redelivery; the desktop app runs several
	// commands at once) that held the fence meanwhile may have moved it into
	// the trash and removed its record: read as a folder that is present, it
	// would answer `kept: not_registered`, for a person, about a folder that
	// is gone. It takes the folder-already-gone branch instead, under the
	// fence already held.
	//
	// Which folder it is, too: everything below reads that one, and only that one
	// may be what the rename moves (removeThroughTrash).
	proved, err := worktreeIdentity(wt)
	switch {
	case errors.Is(err, fs.ErrNotExist) && mainErr != nil:
		return res, mainErr
	case errors.Is(err, fs.ErrNotExist):
		return removeRecordOfGoneFolderFenced(ctx, wt, mainRepo, req, res)
	case errors.Is(err, errStrictLink):
		return res, policyRefusal(rulePathComponentIsLink, err.Error()+"; the policy never moves or deletes through one")
	case err != nil:
		res.Kept, res.KeptReason, res.Detail = true, keptReasonNotRegistered, err.Error()
		return res, nil
	}
	if busy := featureFolderBusy(ctx, wt, minIdle); busy != nil {
		res.setBusy(busy.Reason, busy.ObservedAge, busy.Detail)
		return res, nil
	}
	res.ChecksPassed = append(res.ChecksPassed, "folder_not_in_use")
	worktreeRemoveAfterBusyCheck()
	notJoined := ""
	if mainErr == nil && !req.discardsUnregistered() {
		note, why, jerr := joinMovedForRemoval(ctx, mainRepo, wt, req.Branch)
		notJoined = why
		if jerr != nil {
			res.setBusy(worktreeBusyStatusTimeout, 0, jerr.Error())
			return res, nil
		}
		if note != "" {
			res.Notes = append(res.Notes, note)
		}
	}
	if mainErr == nil {
		discards := req.DiscardChanges && !req.SnapshotUncommitted || req.discardsUncommitted() ||
			req.discardsUnregistered() && worktreeRecordOf(mainRepo, wt.Abs) == ""
		if out, done, uerr := removeUnfinished(ctx, mainRepo, wt, proved, discards, res); done {
			return out, uerr
		}
	}

	// Step 0: the admin directory name, read WHILE the worktree exists.
	adminDir, err := "", mainErr
	if err == nil {
		adminDir, err = wtAdminDir(ctx, mainRepo, wt.Abs)
	}
	if err != nil {
		if wtGitTimedOut(err) {
			// git said nothing: a timeout is not "not registered".
			res.setBusy(worktreeBusyStatusTimeout, 0, err.Error())
			return res, nil
		}
		code := wtRegistrationCodeOf(err)
		if req.discardsUnregistered() && registrationCodeDiscardable(code) {
			return discardUnregisteredFolder(ctx, wt, proved, mainRepo, req, res)
		}
		res.Kept, res.KeptReason, res.KeptCode, res.Detail = true, keptReasonNotRegistered, code, cmp.Or(notJoined, err.Error())
		return res, nil
	}
	res.AdminDir = adminDir
	res.ChecksPassed = append(res.ChecksPassed, "registered_admin_dir")

	discardReviewed := req.discardsUncommitted()
	if !discardReviewed && res.keepLocked(mainRepo, adminDir, wt) {
		return res, nil
	}
	discard := req.DiscardChanges && !req.SnapshotUncommitted && !discardReviewed

	unseen := &unseenWork{mainRepo: mainRepo, adminDir: adminDir, wt: wt, discards: discard, names: ownNamesOf(ctx, mainRepo, adminDir)}
	// A status that cannot be read stops every removal that needs it. A discard
	// does not: HEAD and the branch were read before it, and are in state.
	state, stateErr := removeWorktreeReadState(ctx, wt.Abs)
	if stateErr != nil {
		if wtGitTimedOut(stateErr) {
			res.setBusy(worktreeBusyStatusTimeout, 0, stateErr.Error())
			return res, nil
		}
		if !discard && !discardReviewed {
			res.Kept, res.KeptReason, res.Detail = true, keptReasonStateUnreadable, stateErr.Error()
			if unopened := unopenedFolderOf(stateErr); unopened != nil {
				res.Detail = unopenedFolderDetail(unopened)
			}
			return res, nil
		}
	} else {
		read = &state
	}
	// A branch that lost its commits to a name in other capitals gets them back first:
	// without them every file reads as new, and the folder would be kept for ever. One
	// that cannot be put back is judged as it is.
	if back, note, berr := withLostBranchBack(ctx, mainRepo, wt, adminDir, state, removeWorktreeReadState); wtGitTimedOut(berr) {
		res.setBusy(worktreeBusyStatusTimeout, 0, berr.Error())
		return res, nil
	} else if note != "" {
		res.Notes = append(res.Notes, note)
		if state, stateErr = back, berr; stateErr != nil && !discard && !discardReviewed {
			res.Kept, res.KeptReason, res.Detail = true, keptReasonStateUnreadable, stateErr.Error()
			return res, nil
		}
	}
	// Where a submodule's pins are read (worktree_remove_proofs.go): the commits
	// the main repository's default branch records for it, now and at its merge
	// base with this worktree's HEAD.
	pins := submodulePinSource{MainRepo: mainRepo, Remote: req.Remote, DefaultBranch: req.DefaultBranch, Head: state.Head}

	var reviewed *reviewedDiscard
	if discardReviewed {
		reviewed = &reviewedDiscard{digest: req.ExpectDigest, head: req.ExpectHead.head, pins: pins, declared: req.declaredIn(mainRepo, wt)}
		why, rerr := reviewed.bind(ctx, wt.Abs)
		if rerr != nil {
			if wtGitTimedOut(rerr) {
				res.setBusy(worktreeBusyStatusTimeout, 0, rerr.Error())
				return res, nil
			}
			return res, rerr
		}
		if why == "" && reviewed.seen.head != state.Head {
			why = "its HEAD moved while it was being read"
		}
		if why != "" {
			return reviewed.keepChanged(ctx, wt, adminDir, why, res), nil
		}
		res.ChecksPassed = append(res.ChecksPassed, "unchanged_since_review")
	}
	if minIdle > 0 && state.Dirty {
		// A dirty file edited inside the window is work in progress, asked
		// again later rather than kept for a person. Only the pass sends
		// minIdleMs; without it a dirty tree is kept below, as always.
		now := time.Now()
		if edited, ok := newestDirtyEdit(wt.Abs, state.dirtyFiles, now); ok {
			if age := observedAgeSince(now, edited); age < minIdle {
				res.setBusy(worktreeBusyRecentEdit, age,
					fmt.Sprintf("a changed file in %s was modified %s ago, inside the %s idle window",
						wt.Abs, age.Round(time.Second), minIdle))
				return res, nil
			}
		}
	}
	if req.Branch != "" && state.Branch != req.Branch {
		res.Kept, res.KeptReason = true, keptReasonBranchMismatch
		res.Detail = fmt.Sprintf("worktree is on %q, the server expected %q", state.Branch, req.Branch)
		return res, nil
	}
	if req.Head != "" && state.Head != req.Head {
		res.Kept, res.KeptReason = true, keptReasonHeadMismatch
		res.Detail = fmt.Sprintf("worktree HEAD is %s, the server expected %s", state.Head, req.Head)
		return res, nil
	}
	res.ChecksPassed = append(res.ChecksPassed, "head_and_branch_match")

	var snap *worktreeSnapshot
	var ignored []string // ignoredFilesToSave
	told := state        // what a folder that stays is kept for: with those files, which no status lists
	if discard {
		// A confirmed feature delete: the person was told the worktree goes
		// with its uncommitted changes, so those proofs are skipped and nothing
		// is pushed. A SUBMODULE'S COMMITS are not uncommitted changes, and
		// unlike the superproject's (which outlive the worktree on their branch)
		// they live only inside the admin directory this deletes, so they are
		// still proved and still keep the worktree.
		worktreeRemoveBeforeCheck("submodule_commits_pushed")
		if work := wtSubmoduleWork(ctx, wt.Abs, adminDir, pins, false); work != nil {
			if work.TimedOut {
				// The proof did not finish: nothing was proved either way.
				res.setBusy(worktreeBusyStatusTimeout, 0, work.Detail)
				return res, nil
			}
			res.Kept, res.KeptReason, res.KeptCode, res.Detail = true, work.KeptReason, keptCodeSubmoduleWork, work.Detail
			return res, nil
		}
		res.ChecksPassed = append(res.ChecksPassed, "submodule_commits_pushed")
		if state.Dirty || len(state.foreign) > 0 || stateErr != nil {
			res.DirtyPaths = state.DirtyPaths
			res.ChangesDiscarded = true
		}
		// Only the report reads this: a confirmed delete skips the unpushed
		// proof. So a read that failed, a timeout included, says only that
		// commits may go with the folder, and the delete goes on.
		worktreeRemoveBeforeCheck("changes_discarded_on_request")
		unpushed, _, uerr := removeWorktreeUnpushedCommits(ctx, wt.Abs, remoteOrDefault(req.Remote), req.DefaultBranch)
		if uerr != nil || unpushed {
			res.ChangesDiscarded = true
		}
		res.ChecksPassed = append(res.ChecksPassed, "changes_discarded_on_request")
	} else {
		if reviewed == nil {
			// FIRST, a git operation stopped part-way. Its state lives in this
			// worktree's admin directory, which the delete removes, and a stopped
			// `rebase --autostash` holds the person's edits there while `git status`
			// reads clean, so the dirty proof below cannot see it.
			//
			// Here and in every proof below, a git call that ran out of time
			// answers busy `status_timeout`: git was stopped, it did not say there
			// is work, so the folder is asked about again later rather than kept
			// for a person.
			worktreeRemoveBeforeCheck("no_operation_in_progress")
			operation, oerr := wtOperationInProgress(ctx, wt.Abs)
			if oerr != nil {
				detail := "could not check for a git operation in progress: " + oerr.Error()
				if wtGitTimedOut(oerr) {
					res.setBusy(worktreeBusyStatusTimeout, 0, detail)
					return res, nil
				}
				res.Kept, res.KeptReason, res.KeptCode, res.Detail = true, keptReasonUncommittedWork, keptCodeOperationInProgress, detail
				return res, nil
			}
			if operation != "" {
				res.Kept, res.KeptReason, res.KeptCode, res.Detail = true, keptReasonUncommittedWork, keptCodeOperationInProgress, operation
				return res, nil
			}
			res.ChecksPassed = append(res.ChecksPassed, "no_operation_in_progress")

			// Right after the markers, the index: a `git stash pop` that conflicted
			// stops with unmerged entries and no marker at all. The dirty proof
			// below would keep it too, but without saying it is an operation
			// stopped part-way, which is what decides how its owner gets it back.
			worktreeRemoveBeforeCheck("no_unmerged_paths")
			unmerged, merr := wtUnmergedPaths(ctx, wt.Abs)
			if merr != nil {
				detail := "could not check for unmerged paths: " + merr.Error()
				if wtGitTimedOut(merr) {
					res.setBusy(worktreeBusyStatusTimeout, 0, detail)
					return res, nil
				}
				res.Kept, res.KeptReason, res.KeptCode, res.Detail = true, keptReasonUncommittedWork, keptCodeOperationInProgress, detail
				return res, nil
			}
			if unmerged {
				res.Kept, res.KeptReason, res.KeptCode, res.Detail = true, keptReasonUncommittedWork, keptCodeOperationInProgress, "unmerged paths"
				return res, nil
			}
			res.ChecksPassed = append(res.ChecksPassed, "no_unmerged_paths")

			if state.Dirty && !req.SnapshotUncommitted {
				// Uncommitted work is NEVER deleted unsaved — and "dirty" includes
				// untracked files, which are precisely what git cannot recover.
				res.Kept, res.KeptReason = true, keptReasonUncommittedWork
				res.DirtyPaths = state.DirtyPaths
				res.Detail = fmt.Sprintf("%d uncommitted or untracked path(s)", state.dirtyCount)
				if note := hiddenEditsNote(state.hidden); note != "" {
					res.addDetail(note)
				}
				return res, nil
			}
			if state.Dirty && state.Head == "" {
				// Before the unpushed proof, which cannot read such a HEAD either
				// and would answer for commits, not for the files.
				serr := res.setSnapshotNotTaken(state, headUnreadableError(wt))
				return res, serr
			}
			if !state.Dirty {
				res.ChecksPassed = append(res.ChecksPassed, "nothing_uncommitted")
			}
		}

		// The submodules' own repositories, which the superproject's status
		// cannot fully see (worktree_remove_proofs.go).
		worktreeRemoveBeforeCheck("submodules_pushed_and_clean")
		if work := wtSubmoduleWork(ctx, wt.Abs, adminDir, pins, true); work != nil {
			if work.TimedOut {
				res.setBusy(worktreeBusyStatusTimeout, 0, work.Detail)
				return res, nil
			}
			res.Kept, res.KeptReason, res.KeptCode, res.Detail = true, work.KeptReason, keptCodeSubmoduleWork, work.Detail
			return res, nil
		}
		if len(state.foreign) > 0 && reviewed == nil {
			// None of the repositories proved above, and its history is in the folder. An
			// owner's discard looks at that history, right before the rename.
			serr := res.setSnapshotNotTaken(state, nestedRepositoryError(wt.Abs, state.foreign[0]))
			return res, serr
		}
		res.ChecksPassed = append(res.ChecksPassed, "submodules_pushed_and_clean")

		// The unpushed check runs for a DETACHED worktree too, not only a branch.
		// A companion is detached, and a detached HEAD can hold commits an earlier
		// run made while the working tree looks pristine (that is exactly the
		// "diverged companion" ensure reports and leaves alone) — so skipping this
		// for a detached HEAD would delete the only copy of those commits.
		// wtUnpushedCommits answers both shapes: `@{u}..HEAD` where there is an
		// upstream, reachability from <remote>/<default> where there is not.
		worktreeRemoveBeforeCheck("nothing_unpushed")
		unpushed, sample, uerr := removeWorktreeUnpushedCommits(ctx, wt.Abs, remoteOrDefault(req.Remote), req.DefaultBranch)
		if uerr != nil {
			if wtGitTimedOut(uerr) {
				// The proof did not finish: nothing was proved either way.
				res.setBusy(worktreeBusyStatusTimeout, 0, uerr.Error())
				return res, nil
			}
			if reviewed == nil {
				// Could not PROVE it is pushed. Keep it.
				res.Kept, res.KeptReason, res.Detail = true, keptReasonUnpushedWork, uerr.Error()
				return res, nil
			}
			// The owner has given up the files, never a commit: HEAD is saved
			// as if it were unpushed.
			unpushed = true
		}
		if unpushed {
			// Nothing of ours reaches their remote without consent
			// (WORKTREE_CONFIG_AND_PORTABILITY.md §7 invariant 4). The commits get
			// a LOCAL name that outlives the worktree; a push happens only when the
			// caller explicitly asked for one.
			res.RescueCommits = len(sample)
			if reviewed != nil {
				req.AllowRescuePush = nil
			}
			if rerr := rescueUnpushedCommits(ctx, mainRepo, wt, state, req, rescueRef, &res); rerr != nil {
				var pushErr *rescuePushError
				isPush := errors.As(rerr, &pushErr)
				if !isPush && wtGitTimedOut(rerr) {
					// The local rescue's git ran out of time. git said nothing,
					// so that is no evidence the commits cannot be saved: the
					// folder is answered busy `status_timeout` and asked about
					// again later, never kept for a person as rescue_failed.
					// Nothing is deleted. A rescue branch the call may already
					// have made holds the commits, and the retry finds it at
					// this HEAD and keeps it (createLocalRescueBranch). The
					// opt-in push is not the local rescue: any failure of it
					// stays rescue_push_failed.
					res.setBusy(worktreeBusyStatusTimeout, 0, rerr.Error())
					return res, nil
				}
				res.Kept, res.Detail = true, rerr.Error()
				if isPush {
					res.KeptReason = keptReasonRescuePushFailed
				} else {
					res.KeptReason = keptReasonRescueFailed
				}
				return res, nil
			}
		}
		// What would be lost with the worktree's own git directory, which the proof
		// above did not look at: a ref of its own names a commit that HEAD does not
		// reach. An owner who discards gives up the edits among it, not a commit.
		var own setAside
		var oerr error
		if reviewed != nil {
			own.commits = reviewed.seen.aside.commits
		} else {
			own, oerr = readSetAside(ctx, adminDir)
		}
		aside, n := "", 0
		if oerr == nil {
			aside, n, oerr = rescueOwn(ctx, mainRepo, state.Head, own, rescueRef)
		}
		if oerr != nil {
			if wtGitTimedOut(oerr) {
				res.setBusy(worktreeBusyStatusTimeout, 0, oerr.Error())
				return res, nil
			}
			res.Kept, res.KeptReason, res.Detail = true, keptReasonRescueFailed, oerr.Error()
			return res, nil
		}
		if aside != "" {
			if res.RescueOutcome != "" {
				// The answer has room for one branch, and HEAD's may be the
				// worktree's own.
				logLocalOnly("[worktree-rescue] %s: its HEAD is saved on %s", wt.Abs, res.RescueBranch)
			}
			res.RescueBranch, res.RescueOutcome, res.RescueCommits = aside, rescueOutcomeBranchCreated, n
			res.ChecksPassed = append(res.ChecksPassed, "rescue_branch_created")
		}
		if !unpushed && aside == "" {
			// ONLY when there was nothing to save. This token used to be appended
			// unconditionally, so a retirement that had just rescued commits
			// reported "nothing_unpushed" beside "rescue_pushed" — two claims that
			// contradict each other, in the field a person reads to find out what
			// happened (invariant 8: report, do not claim).
			res.ChecksPassed = append(res.ChecksPassed, "nothing_unpushed")
		}

		// A tree git calls clean can still hold an ignored file its owner
		// declared, such as an edited `.env`: that is work too.
		if req.SnapshotUncommitted {
			var ierr error
			if ignored, ierr = ignoredFilesToSave(ctx, mainRepo, wt, req); ierr != nil {
				ierr = res.setSnapshotNotTaken(state, ierr)
				return res, ierr
			}
		}
		if (state.Dirty || len(ignored) > 0) && reviewed == nil {
			told.DirtyPaths = slices.Clone(state.DirtyPaths)
			for _, rel := range ignored {
				told.addDirty(ignoredEntry+rel, rel)
			}
			read = &told
			half, herr := halfRestored(ctx, mainRepo, adminDir, state.Head)
			if herr != nil {
				res.setBusy(worktreeBusyStatusTimeout, 0, herr.Error())
				return res, nil
			}
			if half != "" {
				// A snapshot of it would be the newest one, with half of the work.
				res.Kept, res.KeptReason, res.KeptCode = true, keptReasonUncommittedWork, keptCodeOperationInProgress
				res.DirtyPaths = told.DirtyPaths
				res.Detail = fmt.Sprintf("saved work (commit %s) was only partly put back into it", shortCommit(half))
				return res, nil
			}
			// Built and proved here; named only once the folder is about to move.
			taken, serr := snapshotUncommittedWork(ctx, mainRepo, wt, adminDir, state, ignored)
			if serr != nil {
				serr = res.setSnapshotNotTaken(told, serr)
				return res, serr
			}
			snap = taken
			defer snap.cleanup()
			saved := "uncommitted_work_snapshotted"
			if !state.Dirty {
				saved = "ignored_files_snapshotted"
			}
			res.ChecksPassed = append(res.ChecksPassed, saved)
		}
	}

	unseen.reviewed, unseen.saved, unseen.state, unseen.pins = reviewed, snap != nil, state, pins
	if req.SnapshotUncommitted {
		unseen.declared = req.declaredIn(mainRepo, wt)
	}
	if unseen.look(ctx, stateErr, rescueRef, &res) {
		return res, nil
	}

	// The busy check again, immediately before the rename to trash and with
	// the fence still held (plan §9.2.5 step 10): the proofs above took time,
	// and a person's terminal or a git command could have arrived in it. (The
	// check's name, `folder_not_in_use_before_delete`, predates the rename.)
	//
	// It runs only inside the removal's time. Once the command's context has
	// ended, the server has stopped waiting for this answer, and the check can
	// no longer stand for the folder on every build: on Linux and macOS its
	// process scan runs on that context and fails, but on Windows it scans no
	// process and reads nothing the context bounds, so it would pass and the
	// rename would start unseen. So an ended context is a failed check on every
	// build, answered busy `status_timeout`, the reason a git call of the
	// proofs gets when the same time runs out; nothing is moved.
	worktreeRemoveBeforeCheck("folder_not_in_use_before_delete")
	if cerr := ctx.Err(); cerr != nil {
		res.setBusy(worktreeBusyStatusTimeout, 0,
			fmt.Sprintf("the removal's time ran out before its last check of %s, so nothing was removed: %v", featureDir, cerr))
		return res, nil
	}
	if busy := featureFolderBusy(ctx, wt, minIdle); busy != nil {
		res.setBusy(busy.Reason, busy.ObservedAge, busy.Detail)
		return res, nil
	}
	res.ChecksPassed = append(res.ChecksPassed, "folder_not_in_use_before_delete")
	if reviewed == nil && res.keepLocked(mainRepo, adminDir, wt) {
		return res, nil
	}

	// The declared ignored files once more, here and after the rename to trash. No
	// status shows one, so an edit since they were listed, of a file that was the
	// root's copy then, would go with the folder.
	var declaredUnchanged func(at, gitDir string) error
	if req.SnapshotUncommitted {
		declaredUnchanged = func(at, gitDir string) error {
			now, ierr := ignoredFilesToSaveIn(ctx, mainRepo, checkoutFiles{base: wt.Root, dir: at, gitDir: gitDir}, wt, req)
			if ierr == nil && !slices.Equal(now, ignored) {
				ierr = &snapshotRefusedError{detail: fmt.Sprintf(
					"ignored files its owner declared were changing in %s while it was being removed, so nothing was removed", wt.Abs)}
			}
			return ierr
		}
		if ierr := declaredUnchanged(wt.Abs, ""); ierr != nil {
			ierr = res.setSnapshotNotTaken(told, ierr)
			return res, ierr
		}
	}

	// Steps 1 and 2: the rename to trash, the check after it, the pointer, the
	// ONE admin record by path, the markers and the emptied feature folder,
	// then the answer; the reaper frees the bytes after it (worktree_trash.go).
	// NOT `git worktree remove`, NOT `git worktree prune`, and no in-place
	// delete as a fallback: a rename that something refuses answers busy. The
	// check after the rename runs for every removal that proved the tree clean
	// or saved it in a snapshot, which is every one that discards nothing.
	//
	// The snapshot's ref comes first, and goes again when the folder stays
	// (removeThroughTrash).
	if snap != nil {
		if rerr := snap.createRef(ctx); rerr != nil {
			rerr = res.setSnapshotNotTaken(told, rerr)
			return res, rerr
		}
		res.ChecksPassed = append(res.ChecksPassed, "snapshot_ref_created")
	}
	if reviewed != nil {
		worktreeRemoveBeforeCheck(checkUncommittedDiscarded)
		why, rerr := "", unseen.readInnerBefore(ctx)
		if rerr == nil {
			why, rerr = reviewed.holdsNow(ctx, wt, adminDir)
		}
		if rerr != nil {
			res.setBusy(worktreeBusyStatusTimeout, 0, rerr.Error())
			return res, nil
		}
		if why != "" {
			return reviewed.keepChanged(ctx, wt, adminDir, why, res), nil
		}
		res.DirtyPaths = state.DirtyPaths
		// Right before the rename, because the review does not cover every such
		// repository: one over files that did not change is in no status.
		nested, nerr := wtNestedWork(ctx, wt.Abs, adminDir, reviewed.seen.foreign...)
		if wtGitTimedOut(nerr) {
			res.setBusy(worktreeBusyStatusTimeout, 0, nerr.Error())
			return res, nil
		}
		if nerr != nil {
			res.Kept, res.KeptReason, res.Detail = true, keptReasonStateUnreadable, nerr.Error()
			return res, nil
		}
		if nested != "" {
			res.Kept, res.KeptReason, res.KeptCode, res.Detail = true, keptReasonUncommittedWork, keptCodeNestedRepository, nested
			return res, nil
		}
		res.ChecksPassed = append(res.ChecksPassed, "nested_repositories_pushed")
		out, err := removeThroughTrash(ctx, wt, proved, adminDir, false, nil, nil, reviewed, nil, unseen, res)
		if err == nil && out.Removed {
			out.ChangesDiscarded = true
			out.ChecksPassed = append(out.ChecksPassed, checkUncommittedDiscarded)
		}
		return out, err
	}
	return removeThroughTrash(ctx, wt, proved, adminDir, !discard, snap, declaredUnchanged, nil, nil, unseen, res)
}

// worktreeIdentity is which folder wt is, reached from its root through no link.
func worktreeIdentity(wt resolvedWorktreePath) (folderIdentity, error) {
	folder, err := openStrictBelow(wt.Root, wt.Rel)
	if err != nil {
		return folderIdentity{}, err
	}
	defer folder.Close()
	return folder.identity()
}

// setSnapshotNotTaken turns res into the answer for a snapshot that was not
// taken (snapshotRefusedError): kept `uncommitted_work` with its code, or busy
// `changing`. Any other err is returned: one that ran out of time is answered busy
// `status_timeout` (removeWorktree).
func (res *worktreeRemoveResult) setSnapshotNotTaken(state wtWorktreeState, err error) error {
	var refused *snapshotRefusedError
	if !errors.As(err, &refused) {
		return err
	}
	if refused.code == "" {
		res.setBusy(worktreeBusyChanging, 0, refused.detail)
		return nil
	}
	res.Kept, res.KeptReason, res.KeptCode = true, keptReasonUncommittedWork, refused.code
	res.DirtyPaths, res.Detail = state.DirtyPaths, refused.detail
	return nil
}

// reportSnapshot puts the snapshot this removal took on its answer.
func (res *worktreeRemoveResult) reportSnapshot(s *worktreeSnapshot) {
	if s == nil {
		return
	}
	res.SnapshotRef, res.SnapshotCommit, res.Staged = s.ref, s.commit, s.staged
	res.SnapshotPaths, res.SnapshotPathCount = s.paths, &s.pathCount
	res.SnapshotBytes, res.IgnoredDropped = &s.bytes, &s.ignoredDropped
}

// nameLinksNotSaved names, in the answer of a removal, the links that its snapshot s left
// out.
func (res *worktreeRemoveResult) nameLinksNotSaved(s *worktreeSnapshot) {
	if s == nil || len(s.links) == 0 {
		return
	}
	res.addDetail("not in the saved copy: " + linksNote(s.links))
}

// reportLostSnapshot puts what lostSnapshotOf found on the answer.
func (res *worktreeRemoveResult) reportLostSnapshot(req worktreeRemoveRequest, saved *savedSnapshot) {
	if !req.SnapshotUncommitted {
		return
	}
	if saved == nil {
		res.NoSnapshotFound = true
		return
	}
	res.SnapshotRef, res.SnapshotCommit, res.Staged, res.Recovered = saved.ref, saved.commit, saved.staged, true
}

// lostSnapshotOf finds the snapshot an earlier attempt of this claim took of a
// folder that is now gone, when one was asked for (findSavedSnapshot).
// recordHead is the HEAD of the folder's admin record, "" when not known.
func lostSnapshotOf(ctx context.Context, mainRepo string, wt resolvedWorktreePath, req worktreeRemoveRequest, recordHead string) (*savedSnapshot, error) {
	if !req.SnapshotUncommitted {
		return nil, nil
	}
	var heads []string
	for _, h := range []string{recordHead, strings.TrimSpace(req.Head)} {
		if h != "" {
			heads = append(heads, h)
		}
	}
	saved, err := findSavedSnapshot(ctx, mainRepo, wt, req.ClaimedAt, heads)
	if err != nil {
		return nil, fmt.Errorf("%s is gone, and whether its uncommitted work was saved could not be read: %w", wt.Abs, err)
	}
	return saved, nil
}

// removeRecordOfGoneFolder is the folder-already-gone branch of a removal: the
// answer to an earlier removal was lost after its rename, a crash stopped one
// between its rename and its record, or a person deleted the folder. It
// removes exactly the one admin record whose back-pointer names this path.
//
// The feature-folder fence is taken here too, because the rename to trash is
// why a folder can be gone while another removal of it is still running: that
// removal still reads this record for its check after the rename, and may put
// the folder back. A second removal finding the fence held answers busy, as
// it does for a folder that exists, and one finding the folder back once the
// fence is free answers busy `command` (asked again, it takes the full path).
func removeRecordOfGoneFolder(ctx context.Context, wt resolvedWorktreePath, mainRepo string, req worktreeRemoveRequest, res worktreeRemoveResult) (worktreeRemoveResult, error) {
	featureDir := filepath.Dir(wt.Abs)
	release, hit, fenced := fenceFeatureFolder(featureDir)
	if !fenced {
		res.setBusy(hit, 0, fenceRefusalDetail(hit, featureDir))
		return res, nil
	}
	defer release()
	return removeRecordOfGoneFolderFenced(ctx, wt, mainRepo, req, res)
}

// removeRecordOfGoneFolderFenced is the folder-already-gone branch with the
// fence of wt's feature folder held by the caller.
//
// Pointers left in the trash are unlinked before the record goes (plan
// §9.2.5 step 2), over every root the reaper knows and this one, with the
// command's context: git gives the freed name to the next worktree of the same
// repository folder name, under any root. Nothing has changed yet at this
// point, so the record is kept only when it must be, and then the answer is a
// command error, which the server asks about again, never `removed`, after
// which it would never ask about this path again and the record would hold the
// feature's branch for months:
//
//   - a pointer that could not be unlinked names THIS record. By the time the
//     server asks again the reaper has settled that entry: its pointer is
//     unlinked, and the record reclaimed (reclaimTrashOrphanRecords) or, for
//     an entry kept as `.held`, removed by that next removal. A pending
//     pointer that names another record is no reason to keep this one: only a
//     freed name can be reached, and this record's name is freed only here;
//   - this root's trash, or an entry in it, cannot be read, so whether a
//     pointer there names this record is unknown. Only this root's trash can
//     hold an entry of this path;
//   - otherwise the record goes.
//
// The record is read from mainRepo only now, under the fence and after that
// sweep, and read again (adminRecordNotOursError) immediately before its
// removal: a record read before the fence may be one a removal still running
// has since removed, and whose name git has since given to another worktree
// of the same repository folder name, and a folder standing at this path
// again owns the record that names it. When no record names this path any
// more, nothing is removed.
//
// A folder an earlier removal of this path kept in the trash for its owner,
// because a write landed in it (`.held`), is named in every answer, and in
// agent.log: the record that goes here is the last thing that said where that
// write is.
//
// The record can also be the last thing that holds work: a submodule's commits, which keep
// it, and what was staged, which is saved first (saveWorkOfGoneFolder). And it can be the
// last thing that names a commit, which is given a rescue branch first
// (rescueRecordCommits); a rescue that fails keeps the record, as a command error. And
// when a snapshot was asked for, the one an earlier attempt took is reported, because
// that attempt's answer may be what was lost (lostSnapshotOf).
func removeRecordOfGoneFolderFenced(ctx context.Context, wt resolvedWorktreePath, mainRepo string, req worktreeRemoveRequest, res worktreeRemoveResult) (worktreeRemoveResult, error) {
	if _, err := os.Lstat(wt.Abs); !errors.Is(err, fs.ErrNotExist) {
		res.setBusy(worktreeBusyCommand, 0, fmt.Sprintf(
			"%s is back on disk: another removal of it moved it back while this one looked, so it is asked about again later", wt.Abs))
		return res, nil
	}
	pending := sweepTrashPointers(ctx, trashRootsWith(wt.Root))
	kicked := map[string]bool{}
	for _, p := range pending {
		if key := pathIdentityKey(p.Root); !kicked[key] {
			kicked[key] = true
			kickTrashReaper(p.Root)
		}
	}
	heldNote := heldTrashNote(wt)
	adminDir, aerr := findAdminDirForPath(mainRepo, wt.Abs)
	if aerr != nil {
		return res, aerr
	}
	if adminDir == "" {
		saved, serr := lostSnapshotOf(ctx, mainRepo, wt, req, "")
		if serr != nil {
			return res, serr
		}
		res.Removed = true
		res.reportLostSnapshot(req, saved)
		res.Detail = "no directory at this path, and no admin record names it any more" + heldNote
		if _, err := os.Lstat(trashDirOf(wt.Root)); err == nil {
			kickTrashReaper(wt.Root)
		}
		return res, nil
	}
	res.AdminDir = adminDir
	var naming, unreadable []string
	for _, p := range pending {
		switch {
		case p.Unreadable && pathIdentityKey(p.Root) == pathIdentityKey(wt.Root):
			unreadable = append(unreadable, p.Entry)
		case p.Record != "" && sameFolder(p.Record, adminDir):
			naming = append(naming, p.Entry)
		}
	}
	if len(unreadable) > 0 {
		return res, fmt.Errorf("%s was not removed: %s cannot be read, so whether a git pointer there still names its admin record %s is unknown; nothing was removed%s",
			wt.Abs, strings.Join(unreadable, ", "), adminDir, heldNote)
	}
	if len(naming) > 0 {
		return res, fmt.Errorf("%s was not removed: a git pointer in the trash that names its admin record %s could not be unlinked yet (%s); nothing was removed, and the trash reaper unlinks it%s",
			wt.Abs, adminDir, strings.Join(naming, ", "), heldNote)
	}
	if reason, locked := ownerLock(adminDir); locked {
		res.Kept, res.KeptReason, res.KeptCode = true, keptReasonUncommittedWork, keptCodeWorktreeLocked
		res.Detail = lockedGoneDetail(mainRepo, adminDir, wt.Abs, reason, "choose Check again") + heldNote
		return res, nil
	}
	head, detached, err := recordHead(ctx, mainRepo, adminDir, req.SnapshotUncommitted)
	if err != nil {
		return res, fmt.Errorf("%s was not removed: the HEAD of its admin record %s cannot be read: %w", wt.Abs, adminDir, err)
	}
	saved, err := lostSnapshotOf(ctx, mainRepo, wt, req, head)
	if err != nil {
		return res, err
	}
	staged, kept := saveWorkOfGoneFolder(ctx, wt, mainRepo, adminDir, req, &res)
	if kept {
		res.Detail += heldNote
		return res, nil
	}
	rescued, err := rescueRecordCommits(ctx, mainRepo, adminDir, head, detached, res.RescueBranch)
	if err != nil {
		return res, fmt.Errorf("%s was not removed: the commits only its admin record names could not be saved, so the record %s is kept: %w", wt.Abs, adminDir, err)
	}
	if why := adminRecordNotOursError(adminDir, wt.Abs); why != nil {
		res.setBusy(worktreeBusyCommand, 0, fmt.Sprintf(
			"%s: its admin record %s was not removed: %v; it is asked about again later", wt.Abs, adminDir, why))
		return res, nil
	}
	res.Removed = true
	if rescued != "" {
		res.RescueBranch, res.RescueOutcome = rescued, rescueOutcomeBranchCreated
		res.ChecksPassed = append(res.ChecksPassed, "rescue_branch_created")
	}
	res.reportLostSnapshot(req, saved)
	res.reportStagedOfRecord(staged)
	worktreeRemoveBeforeRecordRemoval(adminDir)
	removeGoneInnerRecords(ctx, adminDir, wt.Abs)
	if derr := removeAdminRecord(adminDir); derr != nil {
		return res, fmt.Errorf("removing the admin record %s: %w", adminDir, derr)
	}
	res.AdminDirRemoved = true
	res.Detail = strings.TrimPrefix(heldNote, "; ")
	// An entry an earlier attempt left in the trash goes now rather than at
	// the next restart.
	if _, err := os.Lstat(trashDirOf(wt.Root)); err == nil {
		kickTrashReaper(wt.Root)
	}
	return res, nil
}

// setBusy turns res into a busy answer: something was using the folder, so
// nothing was removed and nothing is kept for a person. observedAge travels
// as busyObservedAgeMs for the two observed reasons only.
func (res *worktreeRemoveResult) setBusy(reason string, observedAge time.Duration, detail string) {
	res.Removed, res.Kept = false, false
	res.KeptReason, res.KeptCode = "", ""
	// Nothing was discarded: the folder is exactly as it was.
	res.ChangesDiscarded = false
	res.Busy, res.BusyReason, res.Detail = true, reason, detail
	res.BusyObservedAgeMs = 0
	if isWorktreeBusyObservedReason(reason) && observedAge > 0 {
		res.BusyObservedAgeMs = observedAge.Milliseconds()
	}
}

// fenceRefusalDetail is the sentence of a busy answer whose fence was refused.
func fenceRefusalDetail(hit, featureDir string) string {
	if hit == worktreeBusySession {
		return fmt.Sprintf("a session this computer started is working in %s", featureDir)
	}
	return fmt.Sprintf("a command this computer is running is working in %s, or another removal of it is in progress", featureDir)
}

// worktreeRemoveAfterBusyCheck runs right after the fence is taken and the
// first busy check passed. A test seam: a test holds a removal there to start
// sessions and commands against its fence.
var worktreeRemoveAfterBusyCheck = func() {}

// worktreeRemoveBeforeFence runs when a removal that found its folder present
// is about to take the fence. A test seam: a test finishes another removal of
// the same path there.
var worktreeRemoveBeforeFence = func() {}

// worktreeRemoveBeforeCheck runs immediately before each check that follows
// the state read (the proofs, a confirmed delete's unpushed read, and the busy
// check before the rename to trash), with the ChecksPassed entry that check
// adds when it holds. A test seam: a test ends the command's context there, so
// that check runs out of time.
var worktreeRemoveBeforeCheck = func(check string) {}

// removeWorktreeReadState is the state read of a removal: the strict one,
// because a removal decides from HEAD and the branch (readRemovalState). A
// test seam: a test makes it time out, or fail otherwise.
var removeWorktreeReadState = readRemovalState

// removeWorktreeUnpushedCommits is the unpushed read of a removal: the proof,
// and a confirmed delete's report. A test seam: a test makes it time out while
// the command's context still runs, or ends that context once it has answered.
var removeWorktreeUnpushedCommits = wtUnpushedCommits

// pruneEmptyFeatureDir removes `<root>/aixwt/<featureFolder>` when this
// worktree was the last thing inside it. Best effort, and deliberately narrow:
//
//   - only that exact path, recomputed from the RESOLVED worktree rather than
//     taken from `filepath.Dir`, so nothing above it can ever be named. The
//     `aixwt` root itself is shared and is never touched;
//   - only when it is already empty. `removeOneWithin` is non-recursive, so
//     there is no walk here that could follow anything;
//   - it is reached from the root through no link, at the moment it goes.
func pruneEmptyFeatureDir(wt resolvedWorktreePath) bool {
	dir := filepath.Join(wt.Root, worktreeRootSegment, wt.FeatureFolder)
	if dir != filepath.Dir(wt.Abs) {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) > 0 {
		return false
	}
	return removeOneWithin(wt.Root, dir) == nil
}

// findAdminDirForPath locates the one admin directory under
// <commonDir>/worktrees/ whose `gitdir` back-pointer names path — used when the
// worktree's own `.git` is already gone, so wtAdminDir cannot read it.
//
// It scans the admin directories and matches BY PATH. That is the opposite of
// `git worktree prune`, which has no target at all: this touches one record,
// the one that names the path the server asked about, and returns "" when no
// record names it. The back-pointer is read by adminRecordBackPointer, as
// every other reader of one in the trash reads it.
func findAdminDirForPath(mainRepo, path string) (string, error) {
	_, commonDir, ok := resolveGitDirs(mainRepo)
	if !ok {
		return "", fmt.Errorf("%s has no readable git directory", mainRepo)
	}
	worktreesDir := filepath.Join(commonDir, "worktrees")
	entries, err := os.ReadDir(worktreesDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	want := filepath.Join(path, ".git")
	var others []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		admin := filepath.Join(worktreesDir, e.Name())
		back, rerr := adminRecordBackPointer(admin)
		if rerr != nil {
			continue
		}
		if pathIdentityKey(back) == pathIdentityKey(want) {
			return admin, nil
		}
		if sameName(filepath.Dir(back), path) {
			others = append(others, admin)
		}
	}
	for _, admin := range others {
		if back, rerr := adminRecordBackPointer(admin); rerr == nil && sameFolder(back, want) {
			return admin, nil
		}
	}
	return "", nil
}

// clearStaleAdminRecord removes adminDir, the admin record of the worktree
// that stood at path, after reading it again at that moment
// (adminRecordNotOursError): still the record of path, with no folder
// standing there. git gives a freed admin name to the next `git worktree add`
// of the same repository folder name, so a record read earlier may be another
// worktree's by now. The one clear an ensure runs, for its own path's stale
// record and for a vanished holder of its branch alike. A record that keeps
// something found nowhere else (staleRecordKeepsWorkError) is never cleared: that
// is refused with ruleStaleRecordKeepsWork, naming the record and what it holds.
func clearStaleAdminRecord(ctx context.Context, mainRepo, adminDir, path string) error {
	if why := adminRecordNotOursError(adminDir, path); why != nil {
		return fmt.Errorf("not clearing the admin record %s of %s: %v; nothing was changed", adminDir, path, why)
	}
	if reason, locked := ownerLock(adminDir); locked {
		return policyRefusal(ruleStaleRecordKeepsWork,
			lockedGoneDetail(mainRepo, adminDir, path, reason, "prepare again; nothing was changed"))
	}
	why, err := staleRecordKeepsWorkError(ctx, adminDir, path)
	if err != nil {
		return err
	}
	if why != nil {
		return policyRefusal(ruleStaleRecordKeepsWork, fmt.Sprintf(
			"the worktree at %s is gone from disk, but git's admin record of it at %s was left alone because %v; %s. Then prepare again; nothing was changed",
			path, adminDir, why, movedOrNotNeeded(mainRepo)))
	}
	if err := removeAdminRecord(adminDir); err != nil {
		return fmt.Errorf("clearing the stale admin record %s of %s: %w", adminDir, path, err)
	}
	return nil
}

// adminRecordBase is the common git directory an admin record is in:
// `<common>/worktrees/<name>`. What is above it is the repository's own path;
// `worktrees` and everything below it is written by every git command run in a
// worktree, a coding agent's included, so it is reached through no link.
func adminRecordBase(adminDir string) string { return filepath.Dir(filepath.Dir(adminDir)) }

// openAdminRecord opens an admin record, reached through no link.
func openAdminRecord(adminDir string) (*strictDir, error) {
	worktrees := filepath.Dir(adminDir)
	return openStrictBelow(filepath.Dir(worktrees), filepath.Join(filepath.Base(worktrees), filepath.Base(adminDir)))
}

// readAdminRecordFile is the text of the file called name in an admin record, one of those
// git keeps a line in.
func readAdminRecordFile(adminDir, name string) (string, error) {
	record, err := openAdminRecord(adminDir)
	if err != nil {
		return "", err
	}
	defer record.Close()
	raw, _, err := record.readFile(name, gitPointerLimit)
	return strings.TrimSpace(string(raw)), err
}

// removeAdminRecord removes one admin record and everything in it.
func removeAdminRecord(adminDir string) error {
	_, err := linkSafeRemoveWithin(adminRecordBase(adminDir), adminDir, nil)
	return err
}

// replaceAdminRecordFile makes data the whole of the file called name in an
// admin record. What was there is replaced, never written into.
func replaceAdminRecordFile(adminDir, name string, data []byte) error {
	record, err := openAdminRecord(adminDir)
	if err != nil {
		return err
	}
	defer record.Close()
	return record.replaceFile(name, data, 0o600)
}

// adminRecordSubmoduleReposError says why adminDir is not just stale
// bookkeeping: git keeps the repositories of a worktree's initialized
// submodules, with their objects, under `<adminDir>/modules/`. Deleting the
// worktree's folder leaves them there, so commits made in a submodule and
// never pushed are still recoverable from that record; clearing it would lose
// them for good, and an ensure has no proof (unlike a removal's
// submodules_pushed_and_clean) that they exist anywhere else. nil when the
// record keeps no `modules/`, or an empty one; a `modules/` that cannot be read
// counts as keeping repositories.
func adminRecordSubmoduleReposError(adminDir string) error {
	modules := filepath.Join(adminDir, "modules")
	names, err := os.ReadDir(modules)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("whether it keeps submodule repositories under %s cannot be read (%v)", modules, err)
	}
	if len(names) == 0 {
		return nil
	}
	return fmt.Errorf("it keeps submodule repositories under %s, which may hold commits found nowhere else", modules)
}

// adminRecordOperationMarkers are the files and directories a worktree's admin
// record keeps while a git operation is stopped part-way there: the removal's
// worktreeOperationMarkers, plus MERGE_AUTOSTASH, the only reference to the
// edits a `git merge --autostash` stashed until that merge ends (a rebase's
// autostash lives inside rebase-merge/ or rebase-apply/).
var adminRecordOperationMarkers = func() []string {
	names := []string{"MERGE_AUTOSTASH"}
	for _, m := range worktreeOperationMarkers {
		names = append(names, m.name)
	}
	return names
}()

// adminRecordOperationStateError says why adminDir is not just stale
// bookkeeping: an operation stopped part-way in that worktree keeps its state
// in the record (adminRecordOperationMarkers), and some of it, such as a merge's
// or rebase's autostash, is the only reference to uncommitted edits. Clearing
// the record would leave them unreachable and free for git's garbage
// collection; the removal refuses the same state through wtOperationInProgress.
// The worktree's folder is gone, so git cannot be asked for the paths
// (`git rev-parse --git-path` needs the worktree); they are the record's own
// files. nil when none is there; a marker that cannot be read counts as there.
func adminRecordOperationStateError(adminDir string) error {
	for _, name := range adminRecordOperationMarkers {
		marker := filepath.Join(adminDir, name)
		_, err := os.Lstat(marker)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("whether it keeps the state of a stopped git operation at %s cannot be read (%v)", marker, err)
		}
		return fmt.Errorf("it keeps the state of a stopped git operation at %s, which may be the only reference to uncommitted work", marker)
	}
	return nil
}

// adminRecordStagedChangesError says why adminDir is not just stale
// bookkeeping: the worktree's index lives in the record (`<adminDir>/index`),
// and changes staged there before the folder went away are still recoverable
// from it (a staged new file's blob is reachable only through that index).
// Clearing the record would drop their names and leave their blobs free for
// git's garbage collection. The index is compared with the record's HEAD
// without a work tree (`diff-index --cached`, which reads neither the folder
// nor file stat data):
//
//	git --git-dir=<adminDir> --work-tree=<adminDir> diff-index --cached --quiet HEAD --
//
// It is asked of a submodule's repository too, whose own core.worktree names a folder
// that is gone; git would end there, so the record itself is named instead.
//
// nil when the record keeps no index (nothing was ever checked out) or its
// index matches HEAD; an index that differs, or a comparison that fails, counts
// as staged changes.
func adminRecordStagedChangesError(ctx context.Context, adminDir string) error {
	index := filepath.Join(adminDir, "index")
	if _, err := os.Lstat(index); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("whether its index %s keeps staged changes cannot be read (%v)", index, err)
	}
	differs, err := recordStagedDiffers(ctx, adminDir)
	if err == nil && !differs {
		return nil
	}
	if differs {
		return fmt.Errorf("its index %s keeps staged changes that differ from its HEAD, which may be found nowhere else", index)
	}
	return fmt.Errorf("whether its index %s keeps staged changes cannot be read (%v)", index, err)
}

// adminRecordKeepsWorkError is the first reason adminDir may hold work found
// nowhere else (adminRecordSubmoduleReposError, adminRecordOperationStateError,
// recordOwnRefsError, adminRecordStagedChangesError,
// adminRecordDetachedCommitError), or nil when clearing it loses nothing but
// bookkeeping. The file checks run first, so a record already refused never
// starts git. err is a read of its refs that ran out of time.
func adminRecordKeepsWorkError(ctx context.Context, adminDir string) (why, err error) {
	if why := adminRecordSubmoduleReposError(adminDir); why != nil {
		return why, nil
	}
	if why := adminRecordOperationStateError(adminDir); why != nil {
		return why, nil
	}
	if why, err := recordOwnRefsError(ctx, adminDir); why != nil || err != nil {
		return why, err
	}
	if why := adminRecordStagedChangesError(ctx, adminDir); why != nil {
		return why, nil
	}
	return adminRecordDetachedCommitError(ctx, adminDir), nil
}

// hasRefTables says whether adminDir is the record of a worktree in a repository that
// stores its refs in reftable. git then keeps the worktree's own refs (its HEAD,
// refs/worktree/*, a bisect's refs/bisect/*) in tables under `<adminDir>/reftable/`, which
// it makes with every worktree, and not as files: only git reads them (refTableRefs). A
// `reftable/` that cannot be read counts as there.
func hasRefTables(adminDir string) bool {
	_, err := os.Lstat(filepath.Join(adminDir, "reftable"))
	return !errors.Is(err, fs.ErrNotExist)
}

// recordOwnRefsError is adminRecordWorktreeRefsError for a record with its refs in files
// or in reftable. In reftable, HEAD and the file where the folder refs/heads would be are
// there for every worktree: what counts is another ref in the tables. Tables that git
// cannot read keep the record too. err is a read that ran out of time.
func recordOwnRefsError(ctx context.Context, adminDir string) (why, err error) {
	if !hasRefTables(adminDir) {
		return adminRecordWorktreeRefsError(adminDir), nil
	}
	refs, err := refTableRefs(ctx, adminDir, setAsideTableRefs...)
	if wtGitTimedOut(err) {
		return nil, err
	}
	if err != nil {
		return fmt.Errorf("git cannot read the refs of its own under %s (%v), and one of them may name a commit found nowhere else", filepath.Join(adminDir, "reftable"), err), nil
	}
	for _, ref := range refs {
		if ref.name != "HEAD" {
			return fmt.Errorf("it keeps a ref of its own, %s, which may name a commit found nowhere else", ref.name), nil
		}
	}
	return nil, nil
}

// adminRecordWorktreeRefsError says why adminDir is not just stale
// bookkeeping: refs private to that worktree (`<adminDir>/refs/`, such as
// refs/worktree/* or a bisect's refs/bisect/*) live only in its record, and a
// commit they name may be reachable from nothing else. nil when the record keeps
// no refs/ or an empty one; a refs/ that cannot be read counts as keeping refs. A file
// refs/heads names none: git puts it there where refs are kept in reftable.
func adminRecordWorktreeRefsError(adminDir string) error {
	refs := filepath.Join(adminDir, "refs")
	keeps := false
	err := filepath.WalkDir(refs, func(at string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if !d.IsDir() && at != filepath.Join(refs, "heads") {
			keeps = true
			return fs.SkipAll
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("whether it keeps refs of its own under %s cannot be read (%v)", refs, err)
	}
	if keeps {
		return fmt.Errorf("it keeps refs of its own under %s, which may name commits found nowhere else", refs)
	}
	return nil
}

// adminRecordDetachedCommitError says why adminDir is not just stale
// bookkeeping: its HEAD (`<adminDir>/HEAD`, or the one in its reftable) is
// detached at a commit that no branch, remote-tracking branch or tag reaches, so
// the commits made there are reachable only through this record:
//
//	git --git-dir=<adminDir> rev-list --ignore-missing --max-count=1 <HEAD> --not --branches --remotes --tags
//
// A HEAD on a branch is nil: the branch ref, which is never touched here, keeps
// its commits. Commits reachable only from the record's HEAD reflog (amended or
// rebased away, or left behind by a checkout) are NOT counted: a working
// worktree's reflog routinely holds them, refusing on them would block nearly
// every recreation, and git's own `worktree prune` and `worktree remove` drop
// them too. A HEAD that cannot be read, or a check that fails, counts as a
// detached commit.
func adminRecordDetachedCommitError(ctx context.Context, adminDir string) error {
	head, err := readAdminRecordFile(adminDir, "HEAD")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil && hasRefTables(adminDir) {
		head, _, err = refTableHead(ctx, adminDir, false)
	}
	if err != nil {
		return fmt.Errorf("whether its HEAD is detached at an unsaved commit cannot be read (%v)", err)
	}
	if head == "" || strings.HasPrefix(head, "ref:") {
		return nil
	}
	out, err := wtGitRead(ctx, adminDir, "--git-dir="+adminDir, "rev-list", "--ignore-missing",
		"--max-count=1", head, "--not", "--branches", "--remotes", "--tags")
	if err != nil {
		return fmt.Errorf("whether its detached HEAD %s is saved on any branch cannot be read (%v)", head, err)
	}
	if strings.TrimSpace(out) != "" {
		return fmt.Errorf("its HEAD is detached at %s, a commit no branch, remote or tag holds", head)
	}
	return nil
}

// branchHeldByLiveWorktreeError is the refusal for a branch checked out in a
// worktree that is on disk. That worktree may
// hold uncommitted work, and only Computer Maintenance's removal, with its
// proofs, ever deletes one, so it is never moved or cleared here.
func branchHeldByLiveWorktreeError(branch, holder string) error {
	return policyRefusal(ruleBranchHeldByWorktree, fmt.Sprintf(
		"%q is checked out in the worktree at %s; finish or remove that worktree (or switch it to another branch) and prepare again",
		branch, holder))
}

// worktreeFeatureKeyOf is the feature's key in wt's feature folder
// (`aixwt/<slug>-<key>`): its last 12 characters, the key trashEntryName
// names a trash entry by. The slug may change between placements of one
// feature; the key does not. "" when the folder is too short to carry one.
func worktreeFeatureKeyOf(wt resolvedWorktreePath) string {
	const keyLength = 12
	if len(wt.FeatureFolder) < keyLength+1 {
		return ""
	}
	return wt.FeatureFolder[len(wt.FeatureFolder)-keyLength:]
}

// clearVanishedBranchHolder frees branch from the records git keeps of
// worktrees whose folders are gone, so ensureWorktree can attach it. git
// refuses to check a branch out in a second worktree while ANY record names it,
// including one whose folder was deleted by hand, placed under an earlier
// feature title or Default working directory, or not yet reclaimed by the
// trash reaper; every attempt of a prepare would then fail the same way.
//
// entries must be read AFTER the ensure cleared its own path's stale record,
// never before: a list read before that clear still names the path being
// recreated as a holder. The caller re-reads the list again when this reports
// cleared, so no decision after a clear rests on a list from before it.
//
// A record is cleared only when ALL of these hold, for every holder, before
// any is touched:
//   - its folder is gone (Lstat says so; anything else, or an error, refuses);
//   - no owner has locked it (the way to protect a worktree on an unmounted
//     drive, ownerLock);
//   - its path is a platform worktree path under its own root
//     (resolveWorktreePath on the root three levels up), so a person's own
//     worktree, or another tool's, is never cleared;
//   - it is the SAME feature's worktree: its feature folder carries the same
//     key as wt's (worktreeFeatureKeyOf), as when the feature folder was
//     recreated under a new slug or another Default working directory. A
//     branch recorded in ANOTHER feature's worktree is never freed here, even
//     with that folder gone: two features sharing one branch is a naming
//     fault upstream, and taking the branch would hand one feature's commits
//     to the other;
//   - no removal holds its feature folder (holdWorktreeCreation) and no trash
//     pointer of its root could be freed onto its admin name
//     (trashPointersPendingError);
//   - one admin record names it, and still does at the moment of its removal
//     (findAdminDirForPath, adminRecordNotOursError);
//   - that record keeps no submodule repositories under its `modules/`
//     (adminRecordSubmoduleReposError), whose unpushed commits clearing it
//     would lose, no state of a stopped operation, such as a merge's
//     autostash (adminRecordOperationStateError), no refs of its own
//     (recordOwnRefsError), no staged changes in its index
//     (adminRecordStagedChangesError), and no HEAD detached at a commit
//     nothing else holds (adminRecordDetachedCommitError).
//
// Known limit: on Linux, a holder under an earlier Default working directory
// that is itself a mount point looks gone while that drive is unmounted (the
// empty mount point still resolves), and is indistinguishable from a root whose
// aixwt folder was deleted. Its record is cleared like any vanished holder; a
// worktree that must survive an unmount is protected the way git intends, with
// `git worktree lock`, which is refused above.
//
// Otherwise it refuses with ruleBranchHeldByWorktree and changes nothing. The
// root checkout holding branch is left to createWorktree's own refusal. The
// branch ref itself is never touched, so commits only on the local branch are
// attached unchanged.
func clearVanishedBranchHolder(ctx context.Context, mainRepo string, wt resolvedWorktreePath,
	branch string, entries []gitWorktreeEntry) (cleared bool, notes []string, err error) {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		// createWorktree answers "branch is required". A detached entry has
		// Branch "" and must never match.
		return false, nil, nil
	}
	type vanishedHolder struct {
		path     string
		wt       resolvedWorktreePath
		adminDir string
	}
	var holders []vanishedHolder
	for _, e := range entries {
		if e.Branch != branch {
			continue
		}
		if sameFolder(e.Path, mainRepo) {
			return false, nil, nil // createWorktree refuses: branch_held_by_root
		}
		if _, lerr := os.Lstat(e.Path); !errors.Is(lerr, fs.ErrNotExist) {
			if lerr != nil {
				return false, nil, policyRefusal(ruleBranchHeldByWorktree, fmt.Sprintf(
					"git records %q in a worktree at %s, and whether that worktree is still on disk cannot be read (%v), so it was left alone; check that path and prepare again",
					branch, e.Path, lerr))
			}
			return false, nil, branchHeldByLiveWorktreeError(branch, e.Path)
		}
		holderRoot := filepath.Dir(filepath.Dir(filepath.Dir(e.Path)))
		holderWt, perr := resolveWorktreePath(holderRoot, e.Path)
		if e.Locked && perr == nil {
			adminDir, aerr := findAdminDirForPath(mainRepo, e.Path)
			reason, locked := ownerLock(adminDir)
			if aerr != nil || adminDir == "" {
				reason, locked = "what it says cannot be read", true
			}
			if locked {
				return false, nil, policyRefusal(ruleBranchHeldByWorktree, fmt.Sprintf(
					"git still records %q in a worktree: %s", branch,
					lockedGoneDetail(mainRepo, adminDir, e.Path, reason, "prepare again; nothing was changed")))
			}
		}
		if perr != nil {
			return false, nil, policyRefusal(ruleBranchHeldByWorktree, fmt.Sprintf(
				"git still records %q in a worktree at %s that is gone from disk; it is not a platform worktree, so it was left alone: %s; then prepare again",
				branch, e.Path, movedOrNotNeeded(mainRepo)))
		}
		if key := worktreeFeatureKeyOf(holderWt); key == "" || key != worktreeFeatureKeyOf(wt) {
			return false, nil, policyRefusal(ruleBranchHeldByWorktree, fmt.Sprintf(
				"%q belongs to another feature's worktree at %s, which is gone from disk; it was left alone, because only that feature's own worktree may take its branch: prepare this feature on its own branch, or a person may decide about that worktree: %s",
				branch, e.Path, movedOrNotNeeded(mainRepo)))
		}
		holders = append(holders, vanishedHolder{path: e.Path, wt: holderWt})
	}
	if len(holders) == 0 {
		return false, nil, nil
	}

	for i := range holders {
		h := &holders[i]
		// wt's own feature folder is already held by the ensure.
		if !sameFolder(filepath.Dir(h.wt.Abs), filepath.Dir(wt.Abs)) {
			release, herr := holdWorktreeCreation(h.wt)
			if herr != nil {
				return false, nil, herr
			}
			defer release()
		}
		// The ensure already swept wt's root; a holder under another root may
		// not be one the reaper persists.
		if !sameFolder(h.wt.Root, wt.Root) {
			if perr := trashPointersPendingError(ctx, h.wt.Root); perr != nil {
				return false, nil, perr
			}
		}
		adminDir, aerr := findAdminDirForPath(mainRepo, h.path)
		if aerr != nil {
			return false, nil, fmt.Errorf("finding the admin record of %s, which holds %q: %w", h.path, branch, aerr)
		}
		if adminDir == "" {
			return false, nil, policyRefusal(ruleBranchHeldByWorktree, fmt.Sprintf(
				"git still records %q in a worktree at %s that is gone from disk, and its record could not be found to clear: %s; then prepare again",
				branch, h.path, movedOrNotNeeded(mainRepo)))
		}
		why, merr := staleRecordKeepsWorkError(ctx, adminDir, h.path)
		if merr != nil {
			return false, nil, merr
		}
		if why != nil {
			return false, nil, policyRefusal(ruleBranchHeldByWorktree, fmt.Sprintf(
				"git still records %q in a worktree at %s that is gone from disk, but its record %s was left alone because %v: %s; then prepare again",
				branch, h.path, adminDir, why, movedOrNotNeeded(mainRepo)))
		}
		h.adminDir = adminDir
	}

	for _, h := range holders {
		// The record cleared below is the last that says where a write an
		// earlier removal of the holder's path kept for its owner is
		// (worktree_trash.go), as for the ensure's own path.
		if held := heldTrashEntriesOf(h.wt); len(held) > 0 {
			notes = append(notes, fmt.Sprintf(
				"an earlier removal of %s kept a folder in its root's worktree trash for its owner, because a write landed in it while it was being removed (%s); it is never deleted automatically",
				h.path, strings.Join(held, ", ")))
			logLocalOnly("[worktree-trash] clearing the record of %s; its earlier removal kept %s in %s for its owner",
				h.path, strings.Join(held, ", "), trashDirOf(h.wt.Root))
		}
		if cerr := clearStaleAdminRecord(ctx, mainRepo, h.adminDir, h.path); cerr != nil {
			return cleared, notes, fmt.Errorf("%w (it holds %q)", cerr, branch)
		}
		cleared = true
		notes = append(notes, fmt.Sprintf(
			"git still recorded %q in a worktree at %s that is gone from disk; its stale record was cleared so the branch could be checked out here",
			branch, h.path))
		logLocalOnly("[worktree-ensure] cleared the stale admin record %s of %s, which held %q, to create %s",
			h.adminDir, h.path, branch, wt.Abs)
	}
	return cleared, notes, nil
}

// adminRecordBackPointer is the `<path>/.git` an admin record's `gitdir` file
// names, absolute and cleaned: the one reading of that back-pointer, shared by
// findAdminDirForPath and adminRecordNotOursError (worktree_trash.go), so
// neither can read a record differently from
// the other. git writes it absolute, or, under `worktree.useRelativePaths` (git
// 2.48), relative to the admin record itself, which is resolved against
// adminDir. An empty one is an error.
func adminRecordBackPointer(adminDir string) (string, error) {
	back, err := readAdminRecordFile(adminDir, "gitdir")
	if err != nil {
		return "", err
	}
	if back == "" {
		return "", errors.New("its back-pointer is empty")
	}
	if !filepath.IsAbs(back) {
		back = joinFromFolder(adminDir, back)
	}
	return filepath.Clean(back), nil
}

// removeMarkersUnder forgets the dependency markers of a worktree that no
// longer exists. Best effort: a stale marker is harmless, because every reader
// checks that the marker's Dir still matches the directory it is evaluating.
func removeMarkersUnder(worktree string) error {
	dir := filepath.Join(GetConfigDir(), depsMarkerDirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			continue
		}
		var m depsProvenanceMarker
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		if m.Worktree != "" && isPathWithin(worktree, m.Dir) {
			_ = os.Remove(path)
		}
	}
	return nil
}

// ─── __worktree_evict_deps__ ────────────────────────────────────────────────

type worktreeEvictDepsRequest struct {
	Root     string   `json:"root"`
	MainRepo string   `json:"mainRepo"`
	Path     string   `json:"path"`
	Dirs     []string `json:"dirs"`
	// DryRun evaluates every proof and deletes nothing.
	DryRun bool `json:"dryRun"`
}

type worktreeEvictedDir struct {
	Dir     string              `json:"dir"`
	Deleted linkSafeDeleteStats `json:"deleted"`
}

type worktreeKeptDir struct {
	Dir    string        `json:"dir"`
	Reason string        `json:"reason"`
	Detail string        `json:"detail,omitempty"`
	Diff   *baselineDiff `json:"diff,omitempty"`
	Export string        `json:"export,omitempty"`
}

type worktreeEvictDepsResult struct {
	Path string `json:"path"`
	Rel  string `json:"rel"`
	// Evictable names the directories that passed every proof. In a dry run
	// nothing is in Evicted, so the two together say what WOULD go.
	Evictable  []string             `json:"evictable,omitempty"`
	Evicted    []worktreeEvictedDir `json:"evicted,omitempty"`
	Kept       []worktreeKeptDir    `json:"kept,omitempty"`
	FreedBytes int64                `json:"freedBytes"`
	// DepsReady goes false as soon as anything was evicted: the worktree is
	// intact and resumable, and the next start rebuilds rather than trusting a
	// half-tree.
	DepsReady bool `json:"depsReady"`
	DryRun    bool `json:"dryRun,omitempty"`
}

// evictWorktreeDeps reclaims a worktree's rebuildable directories while keeping
// everything that makes it resumable: its tracked files, its branch and its
// PATH. Resume is unaffected — the path still exists, so the `agentId + cwd`
// affinity, Claude `--resume` and the Codex conversation store all still
// resolve — and the next start rebuilds through `prepare`.
//
// A folder name is a CANDIDATE, never a licence to delete. `build`, `target`,
// `dist` and `out` are also ordinary source directory names, and plenty of
// repositories commit a generated bundle on purpose. So every candidate proves
// it is disposable first, and anything that fails a check is skipped and
// reported, never deleted.
func evictWorktreeDeps(ctx context.Context, req worktreeEvictDepsRequest) (worktreeEvictDepsResult, error) {
	res := worktreeEvictDepsResult{DepsReady: true, DryRun: req.DryRun}
	if len(req.Dirs) > maxEvictDirs {
		return res, fmt.Errorf("too many directories (%d, max %d)", len(req.Dirs), maxEvictDirs)
	}
	wt, err := resolveWorktreePath(req.Root, req.Path)
	if err != nil {
		return res, err
	}
	res.Path, res.Rel = wt.Abs, wt.Rel
	if ctx, _, err = openMainRepository(ctx, req.MainRepo, false); err != nil {
		return res, err
	}
	if !wt.Exists {
		return res, fmt.Errorf("%s does not exist", wt.Abs)
	}

	for _, dir := range req.Dirs {
		cand, perr := resolveInsideWorktree(wt, dir)
		if perr != nil {
			return res, perr // a bad dispatch, not a device state: refuse loudly
		}
		abs := cand.Abs
		verdict := evaluateEvictionCandidate(ctx, wt, dir, cand)
		if verdict.Reason != evictReasonEvictable {
			kept := worktreeKeptDir{Dir: dir, Reason: verdict.Reason, Detail: verdict.Detail}
			if verdict.Diff != nil {
				kept.Diff = verdict.Diff
				// A touched tree is KEPT, and what can be saved is exported.
				// This is not a claim that an arbitrary change can be
				// losslessly reconstructed and then safely deleted: keeping the
				// directory is the honest outcome.
				if export, eerr := exportBaselineDiff(abs, *verdict.Diff); eerr == nil {
					kept.Export = export
				}
			}
			res.Kept = append(res.Kept, kept)
			continue
		}
		res.Evictable = append(res.Evictable, dir)
		if req.DryRun {
			continue
		}
		stats, derr := linkSafeRemoveWithin(wt.Root, abs, nil)
		if derr != nil {
			res.Kept = append(res.Kept, worktreeKeptDir{Dir: dir, Reason: "delete_failed", Detail: derr.Error()})
			continue
		}
		_ = removeDepsMarker(abs)
		res.Evicted = append(res.Evicted, worktreeEvictedDir{Dir: dir, Deleted: stats})
		res.FreedBytes += stats.Bytes
		res.DepsReady = false
	}
	return res, nil
}

// evictionVerdict is one candidate's answer.
type evictionVerdict struct {
	Reason string
	Detail string
	Diff   *baselineDiff
}

// evaluateEvictionCandidate runs every proof, cheapest first, and returns
// evictReasonEvictable only when ALL of them hold:
//
//   - the platform recorded creating it, WITH a baseline. Build output the
//     agent produced inside its own CLI session has no marker, so it is NOT
//     evictable — a real reduction in what eviction reclaims, stated plainly;
//   - git ignores it, so the repository itself considers it disposable;
//   - it holds no tracked file and no modified tracked content. A single
//     tracked file inside disqualifies the whole directory, and an UNMODIFIED
//     tracked file never appears in `git status`, so `ls-files` is the only
//     check that sees it;
//   - it still matches its baseline exactly. A creation marker proves who MADE
//     the directory, not that everything now inside it is reproducible: an
//     agent that patched an ignored dependency to debug it, or hand-wrote a
//     file into build output, passes every check above;
//   - a content digest over the candidate matches the one recorded at prepare
//     time. The manifest finds the changes; the digest AUTHORISES the delete,
//     because size and mtime can be identical over changed bytes after a
//     timestamp-preserving copy or an archive extraction, and this gate deletes
//     irreversibly.
//
// rel is the server's own spelling and is used ONLY in the reported detail,
// so an operator reads back what they asked for. Every check — filesystem and
// git alike — goes through cand, so the proofs and the delete cannot be about
// different directories.
func evaluateEvictionCandidate(ctx context.Context, wt resolvedWorktreePath, rel string, cand resolvedCandidate) evictionVerdict {
	abs := cand.Abs
	info, serr := os.Lstat(abs)
	if serr != nil {
		return evictionVerdict{Reason: evictReasonAbsent, Detail: "nothing at " + rel}
	}
	if isWorktreeLink(info, abs) || !info.IsDir() {
		return evictionVerdict{Reason: evictReasonNoMarker, Detail: rel + " is not a directory the platform created"}
	}
	marker, merr := readDepsMarker(abs)
	if merr != nil {
		return evictionVerdict{Reason: evictReasonNoMarker, Detail: merr.Error()}
	}
	if marker == nil {
		return evictionVerdict{Reason: evictReasonNoMarker,
			Detail: "no provenance marker: the platform did not create " + rel + ", so it is not ours to reclaim"}
	}
	if !marker.BaselineComplete {
		return evictionVerdict{Reason: evictReasonBaselineIncomplete,
			Detail: "the recorded baseline is incomplete, so a diff cannot prove the tree is untouched"}
	}
	if !marker.TreeDigestComplete || marker.TreeSha256 == "" {
		return evictionVerdict{Reason: evictReasonDigestIncomplete,
			Detail: "no complete content digest was recorded at prepare time"}
	}
	// Tracked content is checked BEFORE the ignore rule, and the order is for
	// the REPORT rather than for safety: `git check-ignore` deliberately does
	// not report a tracked path as ignored, so a directory holding a committed
	// bundle would otherwise come back as `not_ignored` when the real reason is
	// that it holds a person's tracked files. Both refuse; only one explains.
	tracked, terr := wtTrackedFilesUnder(ctx, wt.Abs, cand.GitPath)
	if terr != nil {
		return evictionVerdict{Reason: evictReasonScanFailed, Detail: terr.Error()}
	}
	if len(tracked) > 0 {
		return evictionVerdict{Reason: evictReasonTrackedContent,
			Detail: fmt.Sprintf("%s holds tracked files (e.g. %s)", rel, strings.Join(tracked, ", "))}
	}
	modified, moderr := wtModifiedUnder(ctx, wt.Abs, cand.GitPath)
	if moderr != nil {
		return evictionVerdict{Reason: evictReasonScanFailed, Detail: moderr.Error()}
	}
	if len(modified) > 0 {
		return evictionVerdict{Reason: evictReasonModifiedTracked,
			Detail: fmt.Sprintf("%s holds modified tracked content (e.g. %s)", rel, strings.Join(modified, ", "))}
	}
	ignored, ierr := wtPathIsIgnored(ctx, wt.Abs, cand.GitPath)
	if ierr != nil {
		return evictionVerdict{Reason: evictReasonScanFailed, Detail: ierr.Error()}
	}
	if !ignored {
		return evictionVerdict{Reason: evictReasonNotIgnored,
			Detail: "git does not ignore " + rel + ", so the repository does not consider it disposable"}
	}
	current, complete, cerr := scanBaseline(abs)
	if cerr != nil {
		return evictionVerdict{Reason: evictReasonScanFailed, Detail: cerr.Error()}
	}
	if !complete {
		return evictionVerdict{Reason: evictReasonBaselineIncomplete, Detail: "the current scan hit its bound"}
	}
	diff := diffBaseline(marker.Baseline, current)
	if !diff.empty() {
		d := diff
		return evictionVerdict{Reason: evictReasonBaselineMismatch,
			Detail: fmt.Sprintf("%d difference(s) from the recorded baseline", diff.Total), Diff: &d}
	}
	digest, digestComplete, derr := digestTree(abs)
	if derr != nil {
		return evictionVerdict{Reason: evictReasonScanFailed, Detail: derr.Error()}
	}
	if !digestComplete {
		return evictionVerdict{Reason: evictReasonDigestIncomplete, Detail: "the content digest could not be completed"}
	}
	if digest != marker.TreeSha256 {
		return evictionVerdict{Reason: evictReasonDigestMismatch,
			Detail: "the content digest does not match the one recorded at prepare time"}
	}
	return evictionVerdict{Reason: evictReasonEvictable}
}
