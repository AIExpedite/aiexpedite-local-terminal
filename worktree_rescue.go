// File: worktree_rescue.go
// -----------------------------------------------------------------------------
// Preserving a retiring worktree's commits WITHOUT writing to anybody's remote
// (WORKTREE_CONFIG_AND_PORTABILITY.md §7 invariant 4, §8 item 5).
//
// What this replaces: retirement used to PUSH `HEAD:refs/heads/aix/rescue/...`
// to the repository's remote, and `allowRescuePush` was a `*bool` whose nil
// meant push — which the hourly sweep never sends. So the live default was an
// unattended timer creating a vendor-named branch in someone's GitHub, visible
// to their whole organisation, for work they had not asked us to publish.
//
// Nothing of ours reaches their remote without consent. Pushing is now opt-in:
// `allowRescuePush: true`, and nothing sends it today.
//
// WHAT ACTUALLY NEEDS RESCUING IS NARROWER THAN IT LOOKS, and measuring that is
// what makes this safe rather than merely quieter. A worktree checked out on a
// BRANCH loses nothing when its directory and admin record go: `refs/heads/<x>`
// lives in the shared common directory, survives both deletions, and survives
// `reflog expire --expire-unreachable=now --all && gc --prune=now`. The commits
// are already named. The only real loss case is a DETACHED worktree — a
// companion — whose HEAD and reflog live in the admin directory that step 2
// deletes; its object was measurably pruned. (The state of a git operation
// stopped part-way lives there too, and can name commits nothing else does: see
// rescueSetAside.)
//
// So there are three outcomes, and each is reported:
//
//	branch_retained  the commits are already on a local branch. Nothing is
//	                 created, nothing is pushed, and the worktree is removed.
//	branch_created   detached, or on a branch whose ref has moved away from
//	                 HEAD: a local `aix/rescue/...` ref is made at that SHA in
//	                 the MAIN repository, and the worktree is removed.
//	pushed           `allowRescuePush: true` was sent. Unchanged behaviour,
//	                 now only on request.
//
// `branch_retained` is also a behaviour FIX, not just a rename. With pushing
// off, unpushed commits on a branch used to keep the worktree as
// `unpushed_work` for ever, so nothing was ever cleaned up and the directory
// sat there needing a person. Now the retirement completes and the report names
// the branch holding the work.
//
// Never a ref RESET. `git branch <name> <sha>` creates; it never moves an
// existing ref, and `git branch -f` is refused here for the same reason
// `createWorktree` refuses `worktree add -B`: moving a ref can discard the only
// name a commit had.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
)

// The rescue outcomes, reported on the result. Persisted vocabulary: the server
// stores the word, so renaming one is a contract change.
const (
	rescueOutcomeBranchRetained = "branch_retained"
	rescueOutcomeBranchCreated  = "branch_created"
	rescueOutcomePushed         = "pushed"
)

// rescueRefShaSuffixLength is how much of the SHA disambiguates a rescue ref
// whose name is already taken by a DIFFERENT commit. Enough to be unique in
// practice, short enough to read.
const rescueRefShaSuffixLength = 7

// rescueUnpushedCommits makes sure the retiring worktree's commits are named by
// something that will outlive it, and reports which way.
//
// Returns an error when it cannot prove that — never a partial success. The
// caller keeps the worktree, because a retirement that cannot say where the
// work went is one a person has to look at.
func rescueUnpushedCommits(
	ctx context.Context,
	mainRepo string,
	wt resolvedWorktreePath,
	state wtWorktreeState,
	req worktreeRemoveRequest,
	rescueRef string,
	res *worktreeRemoveResult,
) error {
	head := strings.TrimSpace(state.Head)
	if head == "" {
		// wtReadState swallows a failed `rev-parse HEAD`, so this is reachable,
		// and without a SHA there is nothing to point a ref at. Refusing is the
		// only honest answer: the directory stays and says why.
		return fmt.Errorf("the worktree's HEAD could not be read, so its commits cannot be preserved")
	}

	// Opt-in, and nothing in the platform sends it. Kept because a person who
	// asks for their work on the remote should get it.
	if req.AllowRescuePush != nil && *req.AllowRescuePush {
		if perr := pushRescueBranch(ctx, wt.Abs, remoteOrDefault(req.Remote), rescueRef); perr != nil {
			return &rescuePushError{err: perr}
		}
		res.RescuePushed = true
		res.RescueOutcome = rescueOutcomePushed
		res.ChecksPassed = append(res.ChecksPassed, "rescue_pushed")
		return nil
	}

	// Already named by its own branch? Read the REF rather than trusting the
	// checkout: a branch whose ref has moved elsewhere (another worktree
	// advanced it, a reset) no longer holds this HEAD, and then the commits do
	// need a ref of their own.
	if state.Branch != "" {
		if sha, found, rerr := rescueRefSha(ctx, mainRepo, state.Branch); rerr == nil && found && sha == head {
			res.RescueBranch = state.Branch
			res.RescueOutcome = rescueOutcomeBranchRetained
			res.ChecksPassed = append(res.ChecksPassed, "rescue_branch_retained")
			return nil
		}
	}

	// In the MAIN repository: `refs/heads` is in the shared common directory, so
	// the ref outlives both of the deletions that follow, and the main checkout
	// is the one place guaranteed still to be there.
	ref, cerr := createLocalRescueBranch(ctx, mainRepo, rescueRef, head)
	if cerr != nil {
		return cerr
	}
	res.RescueBranch = ref
	res.RescueOutcome = rescueOutcomeBranchCreated
	res.ChecksPassed = append(res.ChecksPassed, "rescue_branch_created")
	return nil
}

// pushRescueBranch pushes the HEAD of the worktree at dir to the branch ref of remote.
func pushRescueBranch(ctx context.Context, dir, remote, ref string) error {
	// git takes a name that is no remote for an address.
	if err := assertWorktreeRemote(ctx, dir, remote); err != nil {
		return err
	}
	addresses, err := wtGit(ctx, dir, "remote", "get-url", "--push", "--all", "--", remote)
	if err != nil {
		return err
	}
	push := []string{"push", "--no-recurse-submodules"}
	if slices.ContainsFunc(nonEmptyLines(addresses), isFolderAddress) {
		receive, err := receivePackHere()
		if err != nil {
			return err
		}
		push = append(push, "--receive-pack="+receive)
	}
	_, err = wtGitNetwork(ctx, dir, append(push, "--", remote, "HEAD:refs/heads/"+ref)...)
	return err
}

// isFolderAddress reports whether git takes the address of a remote for a folder on
// this computer.
func isFolderAddress(address string) bool {
	scheme, _, isURL := strings.Cut(address, "://")
	if isURL {
		return strings.EqualFold(scheme, "file")
	}
	host, _, named := strings.Cut(address, ":")
	return !named || strings.Contains(host, "/") || (runtime.GOOS == "windows" && len(host) == 1)
}

// receivePackHere is the command git runs for the other side of a push into a folder on
// this computer. It would run the hooks, and what else the settings there name, and it
// is not told what the app tells its own git (gitNeverOptions), so that is put here.
func receivePackHere() (string, error) {
	never, err := gitNeverOptions()
	if err != nil {
		return "", err
	}
	command := "git"
	for _, word := range append(never, "-c", "core.alternateRefsCommand=true", "-c", "receive.denyCurrentBranch=refuse") {
		command += " '" + strings.ReplaceAll(word, "'", `'\''`) + "'"
	}
	return command + " receive-pack", nil
}

// rescuePushError marks a failure of the OPT-IN push, so the caller can report
// the long-standing `rescue_push_failed` reason for it and the new
// `rescue_failed` for everything else. Two words because they tell a person to
// do different things.
type rescuePushError struct{ err error }

func (e *rescuePushError) Error() string { return e.err.Error() }
func (e *rescuePushError) Unwrap() error { return e.err }

// rescueRefOf is the rescue branch of a worktree, when the request names none.
func rescueRefOf(wt resolvedWorktreePath) (string, error) {
	return validateRescueRef("aix/rescue/" + refComponentFromFolder(wt.FeatureFolder) + "/" + refComponentFromFolder(wt.RepoFolder))
}

// createLocalRescueBranch creates `ref` at `head`, and returns the name it
// actually used.
//
// A name already taken is the ordinary case, not an error: the same (feature,
// repository) can retire more than once, and `git branch` refuses a second
// create outright (`fatal: a branch named '...' already exists`, exit 128) even
// when the existing ref points at the very commit asked for. So:
//
//   - taken AND already at this SHA  → done, nothing to do;
//   - taken at a DIFFERENT SHA       → a `-<7 of the sha>` name, which is
//     unique to the commit being saved and cannot collide with the first;
//   - taken twice over               → done if that one holds this SHA too.
//
// The suffixed name goes back through validateRescueRef, because every ref this
// agent writes passes the same gate.
func createLocalRescueBranch(ctx context.Context, mainRepo, ref, head string) (string, error) {
	existing, found, rerr := rescueRefSha(ctx, mainRepo, ref)
	if rerr != nil {
		return "", fmt.Errorf("reading the rescue branch %q: %w", ref, rerr)
	}
	if found {
		if existing == head {
			return ref, nil
		}
		// Taken by another commit. Name this one after itself.
		suffixed := ref + "-" + head[:min(rescueRefShaSuffixLength, len(head))]
		checked, verr := validateRescueRef(suffixed)
		if verr != nil {
			return "", fmt.Errorf("rescue branch %q is taken and %q is not a usable name: %w", ref, suffixed, verr)
		}
		other, otherFound, oerr := rescueRefSha(ctx, mainRepo, checked)
		if oerr != nil {
			return "", fmt.Errorf("reading the rescue branch %q: %w", checked, oerr)
		}
		if otherFound {
			if other == head {
				return checked, nil
			}
			return "", fmt.Errorf("rescue branches %q and %q are both taken by other commits", ref, checked)
		}
		ref = checked
	}
	if _, berr := wtGit(ctx, mainRepo, "branch", "--", ref, head); berr != nil {
		return "", fmt.Errorf("creating the local rescue branch %q at %s: %w", ref, head, berr)
	}
	return ref, nil
}

// rescueGoneDetachedHead saves the detached HEAD of a worktree whose folder is
// gone and whose admin record, the only thing that names it, is about to go
// too. It returns the rescue branch that holds head (made now, or by an earlier
// attempt whose answer was lost), or "" when a remote-tracking branch reaches
// head, or its object no longer exists.
func rescueGoneDetachedHead(ctx context.Context, mainRepo, head, rescueRef string) (string, error) {
	out, err := wtGitRead(ctx, mainRepo, "rev-list", "--ignore-missing", "-n", "1", head, "--not", "--remotes")
	if err != nil {
		return "", fmt.Errorf("reading whether its commit %s is on a remote: %w", head, err)
	}
	if out == "" {
		return "", nil
	}
	return createLocalRescueBranch(ctx, mainRepo, rescueRef, head)
}

// rescueSetAside gives the commits that only a worktree's own git directory names
// (setAside.commits) a rescue branch, except those that something else holds
// (unheldCommits) or head reaches, whose own commits are saved apart. One that
// another of them reaches needs no branch of its own. It returns one of the
// branches, "" when none was needed, and how many commits that one saves. A branch
// that an earlier attempt made is found again, so its answer can name it.
func rescueSetAside(ctx context.Context, mainRepo, head string, commits []string, rescueRef string) (ref string, saved int, err error) {
	if len(commits) == 0 {
		return "", 0, nil
	}
	if slices.Contains(commits, unreadableCommit) {
		return "", 0, errors.New("a commit that only the worktree's own git directory names cannot be read, so it cannot be preserved")
	}
	names := strings.Join(commits, "\n")
	if head != "" {
		names += "\n^" + head
	}
	unheld, err := unheldCommits(ctx, mainRepo, names)
	if err != nil {
		return "", 0, err
	}
	reached := map[string]bool{}
	for _, line := range unheld {
		for _, parent := range strings.Fields(line)[1:] {
			reached[parent] = true
		}
	}
	for _, line := range unheld {
		commit := strings.Fields(line)[0]
		if reached[commit] {
			continue
		}
		branch, err := createLocalRescueBranch(ctx, mainRepo, rescueRef, commit)
		if err != nil {
			return "", 0, err
		}
		logLocalOnly("[worktree-rescue] %s: %s, which only a worktree's own git directory named, is saved on %s", mainRepo, commit, branch)
		if ref != "" {
			continue
		}
		own, err := unheldCommits(ctx, mainRepo, commit)
		if err != nil {
			return "", 0, err
		}
		ref, saved = branch, len(own)
	}
	return ref, saved, nil
}

// rescueOwn saves what only a worktree's own git directory names: the commits
// (rescueSetAside), and the edits (rescueSetAsideEdits). It returns one of the branches, a
// commit's first, and how many commits that one saves.
func rescueOwn(ctx context.Context, mainRepo, head string, own setAside, rescueRef string) (ref string, saved int, err error) {
	if ref, saved, err = rescueSetAside(ctx, mainRepo, head, own.commits, rescueRef); err != nil {
		return "", 0, err
	}
	edits, err := rescueSetAsideEdits(ctx, mainRepo, own.edits, rescueRef)
	if err != nil {
		return "", 0, err
	}
	if ref == "" && edits != "" {
		ref, saved = edits, 1
	}
	return ref, saved, nil
}

// unheldCommits is the commits reached from names, one to a line and `^` before one
// to leave out, that no branch of the person's, no remote-tracking branch and no tag
// reaches. Each comes with its parents after it. A name of no commit is passed over.
func unheldCommits(ctx context.Context, mainRepo, names string) ([]string, error) {
	out, _, err := wtRunGitFull(ctx, mainRepo, wtGitTimeout, wtReadOnlyGitEnv, names,
		"rev-list", "--ignore-missing", "--parents", "--stdin",
		"--not", "--exclude=aix/rescue/*", "--branches", "--remotes", "--tags")
	if err != nil {
		return nil, fmt.Errorf("reading which commits nothing else holds: %w", err)
	}
	return nonEmptyLines(out), nil
}

// rescueRecordCommits saves the commits that only the admin record adminDir, which
// is about to go without its folder, may name: its detached HEAD
// (rescueGoneDetachedHead) and what it set aside (rescueSetAside, rescueSetAsideEdits).
// It returns the branch to report, "" when nothing needed one.
func rescueRecordCommits(ctx context.Context, mainRepo, adminDir, head string, detached bool, rescueRef string) (string, error) {
	rescued := ""
	if detached {
		var err error
		if rescued, err = rescueGoneDetachedHead(ctx, mainRepo, head, rescueRef); err != nil {
			return "", err
		}
	}
	aside, err := readSetAside(ctx, adminDir)
	if err != nil {
		return rescued, err
	}
	ref, _, err := rescueSetAside(ctx, mainRepo, head, aside.commits, rescueRef)
	if err != nil {
		return rescued, err
	}
	edits, err := rescueSetAsideEdits(ctx, mainRepo, aside.edits, rescueRef)
	if err != nil {
		return rescued, err
	}
	for _, branch := range []string{ref, rescued, edits} {
		if branch != "" {
			return branch, nil
		}
	}
	return "", nil
}

// rescueRefSha answers the THREE states a ref read actually has, because
// wtRevParse collapses two of them: it returns ("", nil) for a ref that does
// not exist, which reads identically to a successful empty answer.
//
// Treating that nil as "the ref exists at some other commit" is not a
// hypothetical mistake — it is the one this function was extracted to fix. The
// first version of the rescue took the "already taken" path for every ref,
// including the ones it was about to create, and reported a detached worktree
// as kept/rescue_failed with both candidate names "taken by other commits".
// Caught by TestRemoveDetachedCompanionRescuesItsOwnCommits.
func rescueRefSha(ctx context.Context, mainRepo, ref string) (sha string, found bool, err error) {
	out, rerr := wtRevParse(ctx, mainRepo, "refs/heads/"+ref)
	if rerr != nil {
		return "", false, rerr
	}
	if strings.TrimSpace(out) == "" {
		return "", false, nil
	}
	return strings.TrimSpace(out), true, nil
}
