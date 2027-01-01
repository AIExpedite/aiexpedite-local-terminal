// File: worktree_snapshot_delete.go
// -----------------------------------------------------------------------------
// `__worktree_snapshot_delete__`: delete ONE snapshot ref of a worktree path,
// at the one commit the request names
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §9.2.6, "Snapshot expiry";
// build plan card T2.6).
//
// The server decides when a snapshot has been kept long enough. This computer
// has no timer for it, never lists or picks a ref by itself, and proves both
// halves of the request before it deletes anything: the ref is a snapshot of
// the folder the request names (the folder itself is normally gone), and it
// still points at the commit the server recorded. Nothing else is touched: no
// `gc`, no other ref. The objects go with the owner's own `git gc`.
//
// `found: false` IS RECORDED AS "already gone", for good. So it is answered only
// when git read the refs and this one is not there; a read that failed in any
// way is a command error, which the server asks again about.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// The two refusals of a request by what it names. They reach the server, so
// renaming one is a wire change.
const (
	ruleSnapshotRefOutsideFeature = "snapshot_ref_outside_feature"
	ruleSnapshotCommitInvalid     = "snapshot_commit_invalid"
)

// snapshotStampPattern is snapshotStampLayout as it reads in a ref.
var snapshotStampPattern = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}\.[0-9]{3}Z$`)

type worktreeSnapshotDeleteRequest struct {
	Root     string `json:"root"`
	MainRepo string `json:"mainRepo"`
	// Path is the worktree the snapshot was taken of.
	Path   string `json:"path"`
	Ref    string `json:"ref"`
	Commit string `json:"commit"`
	DryRun bool   `json:"dryRun"`
}

type worktreeSnapshotDeleteResult struct {
	Ref string `json:"ref"`
	// Found is false only when the ref is not there.
	Found bool `json:"found"`
	// Matched is whether the ref points at the commit the request named.
	Matched bool `json:"matched"`
	Deleted bool `json:"deleted"`
	DryRun  bool `json:"dryRun"`
}

func deleteWorktreeSnapshot(ctx context.Context, req worktreeSnapshotDeleteRequest) (worktreeSnapshotDeleteResult, error) {
	res := worktreeSnapshotDeleteResult{Ref: req.Ref, DryRun: req.DryRun}
	wt, err := resolveWorktreePath(req.Root, req.Path)
	if err != nil {
		return res, err
	}
	mainRepo, err := resolveMainRepoPath(req.MainRepo)
	if err != nil {
		return res, err
	}
	if err := checkSnapshotRefOf(wt, req.Ref); err != nil {
		return res, err
	}
	if !gitShaPattern.MatchString(req.Commit) {
		return res, policyRefusal(ruleSnapshotCommitInvalid, fmt.Sprintf("%q is not a full commit id", req.Commit))
	}

	commit, err := readSnapshotRef(ctx, mainRepo, req.Ref)
	if err != nil {
		return res, fmt.Errorf("the snapshot ref could not be read: %w", err)
	}
	res.Found = commit != ""
	res.Matched = commit == req.Commit
	if !res.Matched || req.DryRun {
		return res, nil
	}
	// git refuses when the ref has moved since the read. --no-deref: of a ref
	// that names another one, git would otherwise delete that other ref.
	if _, err := (snapshotGitCall{dir: mainRepo}).run(ctx, "update-ref", "--no-deref", "-d", req.Ref, req.Commit); err != nil {
		return res, fmt.Errorf("the snapshot ref could not be deleted: %w", err)
	}
	res.Deleted = true
	return res, nil
}

// checkSnapshotRefOf refuses a ref that is not, letter for letter, a snapshot
// ref of wt. The prefix is built here, from the validated path.
func checkSnapshotRefOf(wt resolvedWorktreePath, ref string) error {
	prefix, err := snapshotRefPrefixOf(wt)
	if err != nil {
		return policyRefusal(ruleSnapshotRefOutsideFeature, err.Error())
	}
	if stamp, ok := strings.CutPrefix(ref, prefix); !ok || !snapshotStampPattern.MatchString(stamp) {
		return policyRefusal(ruleSnapshotRefOutsideFeature, fmt.Sprintf("%q is not a snapshot of %s", ref, wt.Rel))
	}
	return nil
}

// readSnapshotRef is the commit ref points at, or "" when there is no such ref.
//
// for-each-ref exits 0 either way, where a `rev-parse` of a missing ref and one
// killed at its deadline fail alike (wtRevParse). It also exits 0 for a ref it
// found and could not read, with only a warning that names it, which is a
// failure here.
func readSnapshotRef(ctx context.Context, mainRepo, ref string) (string, error) {
	args := wtReadOnlyGitArgs([]string{"for-each-ref", "--format=%(refname) %(objectname)", ref})
	out, errOut, err := snapshotRunGit(ctx, mainRepo, wtGitTimeout, wtReadOnlyGitEnv, "", args...)
	if err != nil {
		return "", err
	}
	for _, line := range nonEmptyLines(out) {
		name, commit, _ := strings.Cut(strings.TrimSpace(line), " ")
		if name != ref {
			continue
		}
		if !gitShaPattern.MatchString(commit) {
			return "", fmt.Errorf("git for-each-ref answered %q", line)
		}
		return commit, nil
	}
	if strings.Contains(errOut, ref) {
		return "", fmt.Errorf("git for-each-ref: %s", strings.TrimSpace(errOut))
	}
	return "", nil
}
