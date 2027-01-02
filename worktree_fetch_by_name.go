// File: worktree_fetch_by_name.go
// -----------------------------------------------------------------------------
// What a remote has, in a clone whose own settings fetch only some of its branches, or
// whose ordinary fetch failed
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §4.4 step 1).
//
// A clone made with --depth 1 or --single-branch fetches the one branch it was made
// for. Work that another computer pushed to the feature's branch is then not seen, and
// a tracking ref left from earlier is never brought up to date nor taken away. So the
// names that matter are asked for and fetched one by one: here, and nowhere else.
//
// The clone's settings stay as their owner made them, and so does the part of the
// history that it holds.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// remoteSettings is what the clone's settings say about one remote.
type remoteSettings struct {
	url string
	// refspecs are what an ordinary fetch of it brings.
	refspecs []string
}

// readRemoteSettings reads both with one git call. No settings at all is no error.
func readRemoteSettings(ctx context.Context, mainRepo, remote string) (remoteSettings, error) {
	var found remoteSettings
	out, err := wtGit(ctx, mainRepo, "config", "--null", "--get-regexp", `^remote\.`+regexp.QuoteMeta(remote)+`\.(url|fetch)$`)
	if err != nil && !gitConfigKeyAbsent(err) {
		return found, err
	}
	for _, s := range parseGitSettings(out) {
		if strings.HasSuffix(s.key, ".fetch") {
			found.refspecs = append(found.refspecs, s.value)
		} else {
			found.url += s.value
		}
	}
	return found, nil
}

// fetchesEveryBranch reports whether a plain fetch refreshes, and with --prune drops,
// every branch of remote: git's default refspec, and no negative one that takes a
// branch out.
func (s remoteSettings) fetchesEveryBranch(remote string) bool {
	return slices.Contains(s.refspecs, trackingRefspec(remote, "*")) &&
		!slices.ContainsFunc(s.refspecs, func(r string) bool { return strings.HasPrefix(r, "^") })
}

func trackingRefspec(remote, branch string) string {
	return fmt.Sprintf("+refs/heads/%s:refs/remotes/%s/%s", branch, remote, branch)
}

// branchAnswer is what the remote said about one branch.
type branchAnswer int

const (
	branchUnknown    branchAnswer = iota // it could not be asked
	branchAbsent                         // it has no such branch, whatever is left of it here
	branchNotFetched                     // it has the branch, and fetching it failed
	branchFetched                        // it has the branch, and the tracking ref is up to date
)

// namedBranch is the answer about one branch, and why it is no better.
type namedBranch struct {
	answer branchAnswer
	err    error
}

// errNoTimeToFetch is a fetch that was not started, because the command is about to end.
var errNoTimeToFetch = errors.New("no time was left to fetch it")

// fetchBranchesByName asks remote for exactly these branches and brings the tracking
// refs of those it has up to date. What the remote lists is the proof that a branch is
// there or not: an error text of git's is not, it can be in any language.
func fetchBranchesByName(ctx context.Context, mainRepo, remote string, names ...string) map[string]namedBranch {
	named := map[string]namedBranch{}
	all := func(which []string, answer branchAnswer, err error) map[string]namedBranch {
		for _, name := range which {
			named[name] = namedBranch{answer, err}
		}
		return named
	}
	ask := []string{"ls-remote", "--", remote}
	for _, name := range names {
		ask = append(ask, "refs/heads/"+name)
	}
	limit := min(worktreeAskRemoteTimeout, worktreeFetchBudget(ctx))
	if limit <= 0 {
		return all(names, branchUnknown, errNoTimeToFetch)
	}
	out, err := wtRunGitIn(ctx, mainRepo, limit, ask...)
	if err != nil {
		return all(names, branchUnknown, err)
	}
	all(names, branchAbsent, nil)
	var there, refspecs []string
	for _, line := range nonEmptyLines(out) {
		// git also lists a ref that only ends in the name.
		_, ref, _ := strings.Cut(line, "\t")
		if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok && slices.Contains(names, name) {
			there, refspecs = append(there, name), append(refspecs, trackingRefspec(remote, name))
		}
	}
	if len(there) == 0 {
		return named
	}
	// Not the short limit above: a clone with part of the history may have to fetch
	// that of the branch.
	if limit = worktreeFetchBudget(ctx); limit <= 0 {
		return all(there, branchNotFetched, errNoTimeToFetch)
	}
	if _, err := wtRunGitIn(ctx, mainRepo, limit, wtFetchArgs([]string{"--no-tags"}, remote, refspecs...)...); err != nil {
		return all(there, branchNotFetched, err)
	}
	return all(there, branchFetched, nil)
}

// worktreeAskRemoteTimeout bounds the question which of a few branches the remote has.
// A var so a test can stop a slow one without waiting for it.
var worktreeAskRemoteTimeout = 30 * time.Second

// fetchWhatThePlainOneLeft goes after this call's ordinary fetch, whose outcome f is:
// it asks for those of names that the fetch did not cover. An ordinary clone fetches
// every branch, so nothing is asked there, unless that fetch failed.
func (f *worktreeFetchOutcome) fetchWhatThePlainOneLeft(ctx context.Context, mainRepo, remote string, settings remoteSettings, names ...string) {
	f.SomeBranches, f.refspecs = !settings.fetchesEveryBranch(remote), settings.refspecs
	if f.Skipped || !f.SomeBranches && f.Err == nil || wtGitTimedOut(f.Err) {
		return
	}
	// One branch can make a plain fetch fail for good: one that the settings name and the
	// remote has no more, or two that this disk takes for one. That says nothing about
	// the others.
	names = slices.DeleteFunc(slices.Clone(names), func(name string) bool {
		return name == "" || f.Err == nil && slices.Contains(settings.refspecs, trackingRefspec(remote, name))
	})
	slices.Sort(names)
	if names = slices.Compact(names); len(names) > 0 {
		f.named = fetchBranchesByName(ctx, mainRepo, remote, names...)
	}
}

// onRemote reports whether remote has the branch, as far as this clone knows. Once the
// remote has said that it does not, a tracking ref left here counts for nothing.
func (f worktreeFetchOutcome) onRemote(ctx context.Context, mainRepo, remote, branch string) (bool, error) {
	switch asked, ok := f.named[branch]; {
	case ok && asked.answer == branchAbsent:
		return false, nil
	case ok && asked.answer == branchFetched:
		return true, nil
	}
	return wtRemoteBranchExists(ctx, mainRepo, remote, branch)
}

// trackOption is how a new branch is made from the remote's: git takes no upstream that
// the clone's own settings do not fetch.
func (f worktreeFetchOutcome) trackOption(remote, branch string) string {
	if f.SomeBranches && !slices.Contains(f.refspecs, trackingRefspec(remote, branch)) {
		return "--no-track"
	}
	return "--track"
}

// failureOf is why the remote's own answer about branch is not known, or nil.
func (f worktreeFetchOutcome) failureOf(branch string) error {
	if asked, ok := f.named[branch]; ok {
		return asked.err
	}
	return f.Err
}

// notes are what a person is told about the branches asked for by name.
func (f worktreeFetchOutcome) notes(ctx context.Context) []string {
	var fetched, notes []string
	for name, asked := range f.named {
		switch {
		case asked.answer == branchFetched:
			fetched = append(fetched, name)
		case asked.err != nil && f.SomeBranches:
			notes = append(notes, fmt.Sprintf("fetch failed: this clone fetches only some branches, and fetching %s by name failed: %s",
				name, worktreeGitDetail(gitRepositoryOf(ctx).folder.path, asked.err)))
		}
	}
	slices.Sort(notes)
	if len(fetched) == 0 {
		return notes
	}
	slices.Sort(fetched)
	verb := "was"
	if len(fetched) > 1 {
		verb = "were"
	}
	why := "This clone fetches only some branches"
	if !f.SomeBranches {
		why = "Fetching everything failed"
	}
	notes = append(notes, fmt.Sprintf("%s, so %s %s fetched by name.", why, strings.Join(fetched, " and "), verb))
	if _, err := os.Stat(filepath.Join(gitRepositoryOf(ctx).shared, "shallow")); err == nil {
		notes = append(notes, "This clone holds only part of the history, so git may not be able to merge or compare branches here. "+
			"git fetch --unshallow completes it.")
	}
	return notes
}
