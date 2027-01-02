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

// worktreeGitDetailMaxChars bounds git's own words in a refusal.
// terminal-service keeps 512 characters of the whole answer.
const worktreeGitDetailMaxChars = 300

// worktreeFetchOutcome is what the fetches of an ensure did.
type worktreeFetchOutcome struct {
	// Skipped is true when the request disabled fetching.
	Skipped bool
	// Err is the plain fetch's failure, nil when it succeeded or was skipped.
	Err error
	// SomeBranches: the clone's settings fetch only some of the remote's branches. Then,
	// and after a plain fetch that failed, named is what the remote said about those asked
	// for by name (worktree_fetch_by_name.go).
	SomeBranches bool
	refspecs     []string
	named        map[string]namedBranch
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

func assertWorktreeRemote(ctx context.Context, mainRepo, remote string) error {
	_, err := usableRemote(ctx, mainRepo, remote)
	return err
}

// usableRemote is what mainRepo's settings say about remote. It refuses with
// remote_missing when mainRepo has no URL configured for it. Only git saying so
// counts: a read that timed out or failed in any other way is returned as an
// ordinary error, because "missing" takes this computer out of routing for the
// repository.
func usableRemote(ctx context.Context, mainRepo, remote string) (remoteSettings, error) {
	settings, err := readRemoteSettings(ctx, mainRepo, remote)
	if err != nil || strings.TrimSpace(settings.url) != "" {
		return settings, err
	}
	// `git config` answers "absent" too when it will not read this repository's
	// configuration at all (a folder owned by another user), so git must also
	// accept the repository before its silence means anything.
	if _, err := wtGit(ctx, mainRepo, "rev-parse", "--git-dir"); err != nil {
		return settings, err
	}
	return settings, policyRefusal(ruleRemoteMissing, fmt.Sprintf("this checkout has no %s remote", remote))
}

// gitConfigKeyAbsent reports whether a failed `git config --get…` means the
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
// A branch that exists nowhere here, while the remote could not be asked for it,
// is not taken for a new one: work pushed from another computer would be left
// behind, and the feature would start again from a base that may be old.
//
// A request with no branch passes: createWorktree refuses it by name.
func assertWorktreeBaseRef(ctx context.Context, mainRepo, remote string,
	req worktreeEnsureRequest, fetch worktreeFetchOutcome) error {
	branch, base := strings.TrimSpace(req.Branch), strings.TrimSpace(req.DefaultBranch)
	if !req.Detach {
		if branch == "" {
			return nil
		}
		if exists, err := wtLocalBranchExists(ctx, mainRepo, branch); err != nil || exists {
			return err
		}
		if asked := fetch.named[branch]; asked.answer == branchNotFetched {
			return policyRefusal(ruleFetchFailed, fmt.Sprintf("%s has the branch %s, and fetching it failed: %s",
				remote, branch, worktreeGitDetail(mainRepo, asked.err)))
		}
		if exists, err := fetch.onRemote(ctx, mainRepo, remote, branch); err != nil || exists {
			return err
		}
	}
	var unasked error
	if !req.Detach {
		unasked = fetch.failureOf(branch)
	}
	if base == "" && unasked == nil {
		return defaultBranchUnknownError(!req.Detach)
	}
	baseExists, err := fetch.onRemote(ctx, mainRepo, remote, base)
	switch {
	case err != nil:
		return err
	case unasked != nil && (baseExists || base == ""):
		return policyRefusal(ruleFetchFailed, fmt.Sprintf(
			"the branch %s is not in this checkout, and whether %s has it is not known, because fetching from it failed: %s",
			branch, remote, worktreeGitDetail(mainRepo, unasked)))
	case baseExists && !req.Detach && fetch.failureOf(base) != nil:
		return policyRefusal(ruleFetchFailed, fmt.Sprintf("%s/%s may be out of date in this checkout, and fetching it failed: %s",
			remote, base, worktreeGitDetail(mainRepo, fetch.failureOf(base))))
	case baseExists:
		return nil
	}
	absent := fmt.Sprintf("%s/%s is not in this checkout", remote, base)
	if fetch.Skipped {
		return policyRefusal(ruleFetchFailed, absent+", and the request disabled fetching")
	}
	asked, ok := fetch.named[base]
	if !ok && fetch.Err != nil {
		return policyRefusal(ruleFetchFailed, fmt.Sprintf("%s, and fetching from %s failed: %s",
			absent, remote, worktreeGitDetail(mainRepo, fetch.Err)))
	}
	if !ok {
		// A plain fetch of every branch did not bring it: the remote has none, or has
		// it only since a moment ago.
		asked = fetchBranchesByName(ctx, mainRepo, remote, base)[base]
	}
	switch {
	case asked.answer == branchFetched:
		return nil
	case asked.answer == branchAbsent:
		return policyRefusal(ruleBaseBranchMissing, fmt.Sprintf("%s has no branch %s", remote, base))
	case errors.Is(asked.err, errNoTimeToFetch):
		return policyRefusal(ruleFetchFailed, absent+", and "+errNoTimeToFetch.Error())
	}
	return policyRefusal(ruleFetchFailed, fmt.Sprintf("%s, and fetching it from %s failed: %s",
		absent, remote, worktreeGitDetail(mainRepo, asked.err)))
}

// defaultBranchUnknownError is the refusal of a worktree with nothing to start from:
// one on a new branch, or a companion, which has no branch.
func defaultBranchUnknownError(newBranch bool) error {
	why := "AI Expedite does not know which branch this repository starts from"
	if newBranch {
		why += ", and the feature's branch does not exist yet"
	}
	return policyRefusal(ruleDefaultBranchUnknown, why+". Set the default branch in the repository's settings and start again.")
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
