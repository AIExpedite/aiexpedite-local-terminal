// File: worktree_origin_check.go
// -----------------------------------------------------------------------------
// Can this checkout's remote give a NEW worktree its base?
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §4.4 steps 1 and 2.)
//
// A checkout with no `origin`, or one that never fetched the default branch,
// used to reach `git worktree add -b <branch> <path> origin/<default>` and
// answer git's raw `fatal: invalid reference: origin/dev`, which names none of
// the causes. ensureWorktree asks the two questions here first, for a creation
// only, and before it changes anything on disk or in git's bookkeeping:
//
//   - assertWorktreeRemote: is the remote configured at all? (remote_missing)
//   - assertWorktreeBaseRef: is the ref the branch is cut from here, or can it
//     be fetched? (fetch_failed, base_branch_missing)
//
// Nothing here adds or rewrites a remote, and nothing writes the repository's
// configuration. A refusal travels to the server, so its detail carries no
// command line, no checkout path and no credential (worktreeGitDetail).
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// worktreeCreationReserve is the part of a command's deadline its fetches may not
// use. terminal-service gives an ensure 120 seconds and stops listening when they
// end (WORKTREE_PREPARE_COMMAND_TIMEOUT_MS), so a fetch that stalls to the end
// takes the answer naming it along, and the creation that did not need it.
const worktreeCreationReserve = 30 * time.Second

// worktreeBaseFetchTimeout bounds the extra single-branch fetch. A var so a test can stop a
// slow one without waiting for it.
var worktreeBaseFetchTimeout = 30 * time.Second

// worktreeGitDetailMaxChars bounds git's own words in a refusal.
// terminal-service keeps 512 characters of the whole answer.
const worktreeGitDetailMaxChars = 300

// worktreeFetchOutcome is what ensureWorktree's general fetch did, for the
// base-ref check.
type worktreeFetchOutcome struct {
	// Skipped is true when the request disabled fetching.
	Skipped bool
	// Err is the fetch's failure, nil when it succeeded or was skipped.
	Err error
}

// worktreeFetchBudget is how long a fetch may run now: the network timeout, or
// what the command's deadline leaves before worktreeCreationReserve. Zero or less
// when nothing is left.
func worktreeFetchBudget(ctx context.Context) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return wtGitNetworkTimeout
	}
	return min(wtGitNetworkTimeout, time.Until(deadline)-worktreeCreationReserve)
}

// assertWorktreeRemote refuses with remote_missing when mainRepo has no URL
// configured for remote. Only git saying so counts: a read that timed out or
// failed in any other way is returned as an ordinary error, because "missing"
// takes this computer out of routing for the repository.
func assertWorktreeRemote(ctx context.Context, mainRepo, remote string) error {
	url, err := wtGit(ctx, mainRepo, "config", "--get-all", "remote."+remote+".url")
	if err != nil && !gitConfigKeyAbsent(err) {
		return err
	}
	if strings.TrimSpace(url) != "" {
		return nil
	}
	// `git config` answers "absent" too when it will not read this repository's
	// configuration at all (a folder owned by another user), so git must also
	// accept the repository before its silence means anything.
	if _, err := wtGit(ctx, mainRepo, "rev-parse", "--git-dir"); err != nil {
		return err
	}
	return policyRefusal(ruleRemoteMissing, fmt.Sprintf("this checkout has no %s remote", remote))
}

// gitConfigKeyAbsent reports whether a failed `git config --get-all` means the
// key is not set: exit code 1 from a git that answered. A git killed at its
// deadline exits 1 on Windows too, so a timeout is never absence.
func gitConfigKeyAbsent(err error) bool {
	var ge *wtGitError
	var exit *exec.ExitError
	return errors.As(err, &ge) && !wtGitTimedOut(err) && errors.As(err, &exit) && exit.ExitCode() == 1
}

// assertWorktreeBaseRef refuses a creation whose base ref is not in the
// checkout and cannot be brought there. It mirrors createWorktree's three cases:
// a branch that exists locally or on the remote needs no base, any other (and
// every detached request) needs refs/remotes/<remote>/<defaultBranch>.
//
// A request with no branch or no default branch passes: createWorktree refuses
// it by name, without calling git on a reference that does not exist.
func assertWorktreeBaseRef(ctx context.Context, mainRepo, remote string,
	req worktreeEnsureRequest, fetch worktreeFetchOutcome) error {
	if !req.Detach {
		branch := strings.TrimSpace(req.Branch)
		if branch == "" {
			return nil
		}
		if exists, err := wtLocalBranchExists(ctx, mainRepo, branch); err != nil || exists {
			return err
		}
		if exists, err := wtRemoteBranchExists(ctx, mainRepo, remote, branch); err != nil || exists {
			return err
		}
	}
	base := strings.TrimSpace(req.DefaultBranch)
	if base == "" {
		return nil
	}
	if exists, err := wtRemoteBranchExists(ctx, mainRepo, remote, base); err != nil || exists {
		return err
	}
	absent := fmt.Sprintf("%s/%s is not in this checkout", remote, base)
	if fetch.Skipped {
		return policyRefusal(ruleFetchFailed, absent+", and the request disabled fetching")
	}
	if fetch.Err != nil {
		return policyRefusal(ruleFetchFailed, fmt.Sprintf("%s, and fetching from %s failed: %s",
			absent, remote, worktreeGitDetail(mainRepo, fetch.Err)))
	}
	return fetchWorktreeBaseBranch(ctx, mainRepo, remote, base, absent)
}

// fetchWorktreeBaseBranch fetches one branch into its tracking ref, after a
// general fetch that succeeded without bringing it: a single-branch clone,
// whose configured refspec names only its own branch, or a remote that has no
// such branch. The refspec is an argument, so the clone's configuration stays
// as its owner set it.
//
// Only git's own "couldn't find remote ref" is base_branch_missing, which stops
// the run. Everything else, a translated message included, is fetch_failed,
// which is retried.
func fetchWorktreeBaseBranch(ctx context.Context, mainRepo, remote, base, absent string) error {
	timeout := min(worktreeBaseFetchTimeout, worktreeFetchBudget(ctx))
	if timeout <= 0 {
		return policyRefusal(ruleFetchFailed, absent+", and no time was left to fetch it")
	}
	refspec := fmt.Sprintf("+refs/heads/%s:refs/remotes/%s/%s", base, remote, base)
	_, err := wtRunGitIn(ctx, mainRepo, timeout, wtFetchArgs([]string{"--no-tags"}, remote, refspec)...)
	if err != nil {
		var ge *wtGitError
		if errors.As(err, &ge) && !ge.TimedOut &&
			strings.Contains(strings.ToLower(ge.Stderr), "couldn't find remote ref") {
			return policyRefusal(ruleBaseBranchMissing, fmt.Sprintf("%s has no branch %s", remote, base))
		}
		return policyRefusal(ruleFetchFailed, fmt.Sprintf("%s, and fetching it from %s failed: %s",
			absent, remote, worktreeGitDetail(mainRepo, err)))
	}
	if exists, err := wtRemoteBranchExists(ctx, mainRepo, remote, base); err != nil || exists {
		return err
	}
	return policyRefusal(ruleFetchFailed, absent+", although fetching it reported success")
}

// worktreeGitDetail is git's own account of a failure, fit to leave this
// computer: its stderr only (never wtGitError.Error(), which quotes the command
// line and so the checkout path), on one line, with the checkout path replaced
// and credentials redacted. Redacted BEFORE it is cut, so a cut can never leave
// half of a secret that no pattern matches.
func worktreeGitDetail(mainRepo string, err error) string {
	text := err.Error()
	timedOut := wtGitTimedOut(err)
	var ge *wtGitError
	if errors.As(err, &ge) {
		text = ge.Stderr
		if strings.TrimSpace(text) == "" && !timedOut {
			text = ge.Err.Error()
		}
		if ge.NotStarted {
			text, timedOut = ge.notStartedText(), false
		}
	}
	for _, path := range checkoutPathSpellings(mainRepo) {
		text = strings.ReplaceAll(text, path, "<checkout>")
	}
	text = redactSensitiveData(strings.Join(strings.Fields(text), " "))
	if runes := []rune(text); len(runes) > worktreeGitDetailMaxChars {
		text = string(runes[:worktreeGitDetailMaxChars])
	}
	if timedOut {
		text = strings.TrimSpace(text + " (timed out)")
	}
	return text
}

// checkoutPathSpellings are the ways git may print mainRepo: as it was given,
// with its links resolved, and either with forward slashes. Longest first, so
// replacing one never leaves the head of another (`/private` on macOS).
func checkoutPathSpellings(mainRepo string) []string {
	spellings := []string{mainRepo, filepath.ToSlash(mainRepo)}
	if resolved, err := filepath.EvalSymlinks(mainRepo); err == nil {
		spellings = append(spellings, resolved, filepath.ToSlash(resolved))
	}
	slices.SortFunc(spellings, func(a, b string) int { return len(b) - len(a) })
	return slices.Compact(spellings)
}
