// File: worktree_submodules.go
// -----------------------------------------------------------------------------
// Submodules in a freshly created worktree
// (WORKTREE_CONFIG_AND_PORTABILITY.md §8 item 4).
//
// `git worktree add` checks out the superproject and NOTHING ELSE: every
// submodule directory is left empty. A repository that keeps a dependency, a
// shared schema or its own tooling in a submodule therefore cannot build in a
// worktree at all, and the failure looks like a missing file rather than a
// missing checkout. One command fixes it, and it is the same command a person
// runs after their own clone.
//
// THE SECURITY BOUNDARY IS THE SAME AS EVERYWHERE ELSE IN PREPARE (§6): this
// runs before any coding agent exists, so it must not be able to execute
// repository-controlled code. `.gitmodules` is repository-controlled DATA, and
// a URL in it reaches git's transport layer, where `ext::<command>` runs an
// arbitrary command AS the transport. That is remote code execution with a URL
// as the payload, and a tracked `.gitmodules` is the delivery mechanism. It is
// denied to every git call of this app, on the command line, which outranks every
// config file, so a repository cannot re-enable it (gitNeverOptions).
//
// `submodule.<name>.update = !<command>` looks like the same hazard by another
// route, AND IT IS NOT: measured on git 2.49 and 2.56, git refuses that form
// from `.gitmodules` outright and will not even COMMIT it, so a pull request
// cannot deliver it. The mode is still pinned with `--checkout`, for the
// ordinary reason — a freshly created worktree has nothing to rebase or merge
// onto, so `checkout` is the only mode that makes sense, and prepare should not
// inherit a preference meant for a person's own `git submodule update`.
//
// WHAT IS DELIBERATELY *NOT* DENIED is the `file` transport, and not because it
// is harmless: because git already refuses it here and refuses it BETTER than
// we could. Since 2.38.1 (CVE-2022-39253) a submodule init will not clone a
// local path, and — measured, not assumed — git ignores a REPOSITORY-level
// `protocol.file.allow`, honouring only the command line, the environment and
// the GLOBAL config. So a tracked `.gitmodules` cannot re-enable it, while an
// owner with local submodules can, in their own global config. Denying it here
// would override the owner's choice and protect against nothing; this way
// prepare behaves exactly as that person's own `git clone --recursive` does.
//
// Hooks are covered the same way: git exports its `-c` options to child
// processes through GIT_CONFIG_PARAMETERS, so the submodule helper's own
// checkouts inherit them.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// wtSubmoduleTimeout bounds the whole init, including the clones.
//
// Deliberately INSIDE terminal-service's per-command budget
// (WORKTREE_PREPARE_COMMAND_TIMEOUT_MS, 120 s) rather than at the network
// timeout the fetch uses: the orchestrator is waiting on this response, so a
// repository with a very large submodule must report "not finished" and let the
// coding agent complete it, not hold the whole prepare open until the server
// gives up and learns nothing.
//
// It is also what bounds recursion: a submodule that declares itself, or a
// cycle between two, would otherwise recurse as long as git let it.
const wtSubmoduleTimeout = 75 * time.Second

// The reasons for which git was never run on a checkout's submodules. The same
// words as shared-constants WORKTREE_SUBMODULE_REASONS.
const (
	submoduleReasonDisabled = "disabled"
	submoduleReasonNotAFile = "gitmodules_not_a_file"
	// This computer's git lacks a fix for a vulnerability `.gitmodules` reaches
	// (gitSubmoduleSafe).
	submoduleReasonGitUnpatched = "git_unpatched"
)

// submoduleGitVersion is this computer's git, and whether it lacks a fix that
// makes it safe with a repository's submodules (gitSubmoduleSafe).
func submoduleGitVersion() (version string, unpatched bool) {
	version, parsed := worktreeGitVersion()
	if !parsed {
		return "unknown", true
	}
	return version, !gitSubmoduleSafe(version, currentGOOS())
}

// noteUnpatchedSubmoduleGit notes that git ran on submodules although it lacks a
// fix for them.
func noteUnpatchedSubmoduleGit(res *worktreeEnsureResult) {
	if version, unpatched := submoduleGitVersion(); unpatched {
		res.Notes = append(res.Notes, fmt.Sprintf("%s: git %s lacks a submodule security fix",
			submoduleReasonGitUnpatched, version))
	}
}

// initSubmodules checks out the submodules a new worktree declares. With
// refuseUnpatched, which is for a git that is not safe to do it with, it only
// answers git_unpatched.
//
// Returns nil when the checkout declares none, so a repository without
// submodules reports nothing at all rather than a row of zeroes.
//
// NEVER FATAL. A submodule that cannot be cloned (no network, no access to a
// private submodule, a URL on a refused transport) leaves a worktree that is
// still a valid checkout of the superproject, and the brief can tell the agent
// to finish the job. Failing the whole prepare instead would send the run back
// to the shared root checkout, which is strictly worse.
func initSubmodules(ctx context.Context, wt resolvedWorktreePath, enabled *bool, refuseUnpatched bool) *worktreeSubmoduleResult {
	modules := filepath.Join(wt.Abs, ".gitmodules")
	info, err := os.Lstat(modules)
	if err != nil {
		// No `.gitmodules`: nothing declared, nothing to say.
		return nil
	}
	if enabled != nil && !*enabled {
		return &worktreeSubmoduleResult{Present: true, Reason: submoduleReasonDisabled}
	}
	if isWorktreeLink(info, modules) || !info.Mode().IsRegular() {
		// A link or a directory where git expects a tracked file. Nothing is
		// read through it and nothing is initialised from it: the same rule the
		// seed allowlist and the eviction walk apply.
		return &worktreeSubmoduleResult{Present: true, Reason: submoduleReasonNotAFile}
	}

	if refuseUnpatched {
		return &worktreeSubmoduleResult{Present: true, Reason: submoduleReasonGitUnpatched}
	}

	out := &worktreeSubmoduleResult{Present: true}
	// `--checkout` pins the update MODE instead of taking it from configuration:
	// a new worktree has nothing to rebase or merge onto. See the file header for
	// why this is NOT the security control it first looked like.
	if _, uerr := wtRunGitIn(notingGit(ctx), wt.Abs, wtSubmoduleTimeout,
		"submodule", "update", "--init", "--recursive", "--checkout"); uerr != nil {
		out.Reason = "failed"
		if ctx.Err() != nil || strings.Contains(uerr.Error(), "signal: killed") ||
			strings.Contains(uerr.Error(), "context deadline exceeded") {
			out.Reason = "timed_out"
		}
		out.Error = uerr.Error()
		// Fall through: a partial init is still worth COUNTING, because the
		// brief then says how much is left rather than "submodules failed".
	}
	out.countCheckedOut(ctx, wt)
	return out
}

// countCheckedOut says how many of the worktree's submodules are checked out now, and
// gives the reason when that is not all of them and there is none yet.
func (r *worktreeSubmoduleResult) countCheckedOut(ctx context.Context, wt resolvedWorktreePath) {
	there, all, err := checkedOutSubmodules(ctx, wt.Abs, wt.Abs, 0)
	r.Count = there
	switch {
	case r.Reason != "":
	case err != nil:
		r.Reason = "failed"
		r.Error = fmt.Sprintf("whether its submodules are checked out cannot be read: %v", err)
	case all == 0:
		// `.gitmodules` exists but names no submodule that the worktree has.
		// Not a failure, and not a success either: reported as it is.
		r.Reason = "none_registered"
	case there < all:
		r.Reason = "failed"
		r.Error = fmt.Sprintf("%d of %d submodules are not checked out", all-there, all)
	default:
		r.Initialised = true
	}
}

// submodulesNow is the submodules object of an ensure that made nothing: what is
// true of the worktree now, so that a creating ensure whose answer was lost loses
// nothing. nil when the worktree declares none. Nothing is checked out here.
func submodulesNow(ctx context.Context, wt resolvedWorktreePath, req worktreeEnsureRequest) *worktreeSubmoduleResult {
	modules := filepath.Join(wt.Abs, ".gitmodules")
	info, err := os.Lstat(modules)
	if err != nil {
		return nil
	}
	out := &worktreeSubmoduleResult{Present: true}
	if isWorktreeLink(info, modules) || !info.Mode().IsRegular() {
		out.Reason = submoduleReasonNotAFile
		return out
	}
	out.countCheckedOut(ctx, wt)
	if out.Initialised {
		return out
	}
	// Why this app would not check out what is missing says more than that it is.
	if req.Submodules != nil && !*req.Submodules {
		return &worktreeSubmoduleResult{Present: true, Reason: submoduleReasonDisabled}
	}
	if _, unpatched := submoduleGitVersion(); unpatched && req.EnforceGitFloor {
		return &worktreeSubmoduleResult{Present: true, Reason: submoduleReasonGitUnpatched}
	}
	return out
}

// checkedOutSubmodules counts the submodules that dir's `.gitmodules` names, nested
// ones included, and how many of them are checked out. One is not when it has no
// repository, or one without the index that a checkout writes last. What is nested in
// that one is not known, and not counted.
func checkedOutSubmodules(ctx context.Context, runIn, dir string, depth int) (there, all int, err error) {
	if depth > maxSubmoduleNesting {
		return 0, 0, fmt.Errorf("its submodules are nested more than %d deep", maxSubmoduleNesting)
	}
	declared, err := declaredSubmodules(ctx, runIn, dir)
	if err != nil {
		return 0, 0, err
	}
	var missing []string
	for _, path := range slices.Sorted(maps.Keys(declared)) {
		local := filepath.FromSlash(path)
		checkout := filepath.Join(dir, local)
		gitDir, _, ok := "", "", false
		if filepath.IsLocal(local) && refuseLinkedComponents(dir, local) == nil {
			gitDir, _, ok = resolveGitDirs(checkout)
		}
		if !ok || !hasIndex(gitDir) {
			missing = append(missing, path)
			continue
		}
		nestedThere, nestedAll, err := checkedOutSubmodules(ctx, runIn, checkout, depth+1)
		there, all = there+1+nestedThere, all+1+nestedAll
		if err != nil {
			return there, all, err
		}
	}
	if len(missing) == 0 {
		return there, all, nil
	}
	// A name that the checkout has no submodule for is not one that is missing.
	tracked, err := wtGitReadRaw(ctx, dir, "ls-files", "-z", "--stage")
	if err != nil {
		return there, all, err
	}
	for _, e := range splitNul(tracked) {
		mode, path, _ := strings.Cut(e, "\t")
		if i := slices.Index(missing, path); i >= 0 && strings.HasPrefix(mode, gitlinkMode) {
			missing = slices.Delete(missing, i, i+1)
			all++
		}
	}
	return there, all, nil
}

// attempted reports whether the submodule checkout ran, whatever came of it.
func (r *worktreeSubmoduleResult) attempted() bool {
	if r == nil {
		return false
	}
	switch r.Reason {
	case submoduleReasonDisabled, submoduleReasonNotAFile, submoduleReasonGitUnpatched:
		return false
	}
	return true
}
