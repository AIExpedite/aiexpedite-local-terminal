// File: worktree_git.go
// -----------------------------------------------------------------------------
// The bounded git calls the worktree built-ins make, and the two git facts that
// carry safety weight (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §4.4,
// §4.8, §9.2).
//
// TWO GIT SUBCOMMANDS ARE NEVER USED, and the reasons are recorded here because
// each would undo a safety property:
//
//   - `git worktree remove` deletes the working tree recursively ITSELF, so it
//     would traverse junctions before anything link-safe looked at the path.
//     `--force` only waives its dirty / locked refusals; it is not what makes it
//     delete. Removal is a rename into the trash, then the one admin record,
//     and the trash reaper's linkSafeRemoveAll after the answer
//     (worktree_trash.go).
//   - `git worktree prune` takes NO target operand: it drops the record of
//     every worktree whose tree is missing, which is exactly what a person's
//     own worktree on an unmounted drive or a disconnected share looks like.
//     So the admin directory name is read WHILE the worktree still exists
//     (wtAdminDir) and, after the delete, that ONE directory under the main
//     repository's `.git/worktrees/` is removed and nothing else.
//
// Every call is bounded, runs with the headless environment overlay (so git can
// never open a terminal prompt and block) and hides the console window.
// -----------------------------------------------------------------------------

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// wtGitTimeout bounds an ordinary local git call. A fetch and a push get
// wtGitNetworkTimeout instead.
const (
	wtGitTimeout        = 60 * time.Second
	wtGitNetworkTimeout = 5 * time.Minute
	// wtGitWaitDelay bounds how long Run may stay blocked on the captured
	// stdout/stderr handles after the deadline has fired and the tree has been
	// killed. Short, because by then everything is already force-killed; this
	// covers only the reap race. Same shape as openCodeSmokeWaitDelay.
	wtGitWaitDelay = 2 * time.Second
)

// wtGitError carries git's own stderr, which is the only useful part of a
// failure (`fatal: '<branch>' is already used by worktree at …`).
type wtGitError struct {
	Args   []string
	Stderr string
	Err    error
	// TimedOut is true when the call's own deadline or the caller's context
	// ended before git answered: git was stopped, it did not say no. Such a
	// failure is never evidence of anything (plan §9.2.5): a killed
	// `merge-base --is-ancestor` exits 1 on Windows, which is also its "not an
	// ancestor", and a killed `rev-parse` can leave stderr empty, which is also
	// its "does not exist". A removal answers busy `status_timeout` instead
	// (worktree_remove.go).
	TimedOut bool
}

func (e *wtGitError) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg == "" {
		msg = e.Err.Error()
	}
	if e.TimedOut {
		msg += " (timed out)"
	}
	return fmt.Sprintf("git %s: %s", strings.Join(e.Args, " "), msg)
}

func (e *wtGitError) Unwrap() error { return e.Err }

// wtGitTimedOut reports whether err is, or wraps, a git call that ran out of
// time (wtGitError.TimedOut), or a bare context error from a caller that never
// reached git.
func wtGitTimedOut(err error) bool {
	if err == nil {
		return false
	}
	var ge *wtGitError
	if errors.As(err, &ge) {
		return ge.TimedOut
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// wtRunGitIn runs one git command in dir with a timeout, returning trimmed
// stdout. A non-zero exit is an error carrying stderr.
func wtRunGitIn(ctx context.Context, dir string, timeout time.Duration, args ...string) (string, error) {
	return wtRunGitEnv(ctx, dir, timeout, nil, args...)
}

// wtRunGitEnv is wtRunGitRaw with stdout trimmed: for a value, never for
// porcelain.
func wtRunGitEnv(ctx context.Context, dir string, timeout time.Duration, env []string, args ...string) (string, error) {
	out, err := wtRunGitRaw(ctx, dir, timeout, env, args...)
	return strings.TrimSpace(out), err
}

// wtRunGitRaw runs one git command in dir with a timeout (wtRunGitFull) and
// returns stdout EXACTLY as git wrote it.
//
// Untrimmed, because porcelain is positional: `git status --porcelain` starts
// an unstaged change with a space (` M a.txt`), and trimming the output takes
// that space off its first entry only, so the entry reads `M a.txt`, a STAGED
// change, and its path one character early. Every output that is parsed as
// porcelain or digested is read through here (wtReadState's status).
func wtRunGitRaw(ctx context.Context, dir string, timeout time.Duration, env []string, args ...string) (string, error) {
	out, _, err := wtRunGitFull(ctx, dir, timeout, env, "", args...)
	return out, err
}

// wtRunGitFull is the one git runner of the worktree built-ins: every other
// one goes through it. It returns stdout and stderr exactly as git wrote them.
// stderr comes back on success too, because git only WARNS about a folder it
// could not read, and exits 0. stdin is what git reads from its standard input
// (`update-ref --stdin`); "" gives it none.
//
// env entries are added AFTER the process environment and BEFORE the headless
// overlay, so they override what the agent inherited while the overlay still
// wins: git must never reach for a terminal prompt or an editor on this path.
func wtRunGitFull(ctx context.Context, dir string, timeout time.Duration, env []string, stdin string, args ...string) (out, errOut string, err error) {
	if _, err := exec.LookPath("git"); err != nil {
		return "", "", fmt.Errorf("git is not on PATH: %w", err)
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	full := append(append([]string{"-C", dir}, wtNoHooksArgs()...), args...)
	cmd := exec.CommandContext(cctx, "git", full...)
	// THE TIMEOUT HAS TO BOUND THE CALL, NOT JUST THE DIRECT CHILD.
	//
	// exec.CommandContext kills only the process it started, and stdout/stderr
	// here are buffers, so Wait blocks until those pipes reach EOF — which needs
	// every DESCENDANT gone too. `git submodule update` and `git fetch` both
	// spawn helpers that inherit the handles, so a stalled clone kept Run blocked
	// well past the deadline: measured at 2.1 s against a 100 ms context, and
	// unbounded against a remote that never answers. The ensure path has an
	// orchestrator waiting on it, so an unbounded call is a run that never hears
	// anything rather than one that hears "not finished". (Codex P2, #263.)
	//
	// killProcessTreePinned is the same tree kill the CLI smoke probes use, and
	// it pins the process handle so a reaped PID cannot be reused underneath it.
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		treeErr, _ := killProcessTreePinned(cmd.Process)
		return treeErr
	}
	cmd.WaitDelay = wtGitWaitDelay
	hideWindow(cmd)
	// The headless overlay is appended last so it always wins: git must never
	// reach for a terminal prompt or an editor on this path. The caller's
	// entries sit between the two (os/exec keeps the last value of a key).
	environ := append([]string(nil), cmd.Environ()...)
	environ = append(environ, env...)
	cmd.Env = append(environ, headlessEnvOverlay()...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// Read before the deferred cancel runs, so it says only whether the
		// deadline passed or the caller's context ended.
		timedOut := cctx.Err() != nil
		return stdout.String(), stderr.String(), &wtGitError{Args: full, Stderr: stderr.String(), Err: err, TimedOut: timedOut}
	}
	return stdout.String(), stderr.String(), nil
}

// wtReadOnlyGitEnv is the environment of the read-only git calls a removal
// makes (wtGitRead). GIT_OPTIONAL_LOCKS=0 stops `git status` refreshing the
// index on disk, which would itself be a write in the folder the removal is
// judging, and would take the index lock from a person's own git command.
// Neither it nor wtReadOnlyGitConfig changes an answer any caller relies on:
// status computes the same result in memory.
var wtReadOnlyGitEnv = []string{"GIT_OPTIONAL_LOCKS=0"}

// wtReadOnlyGitConfig turns git's file-system monitor off for one call, so the
// read never starts the fsmonitor daemon inside a worktree, and never runs a
// repository's own fsmonitor hook (`core.fsmonitor` names a program on git
// older than 2.36). T1.13's review: on a git without the CVE-2026-111760 fix
// (GHSA-vp2w-7xxj-jvxr) a crafted tree can overwrite `.git`, so a read inside a
// freshly created worktree must never start the daemon. wtReadState,
// wtUnpushedCommits and wtAdminDir's `git worktree list` carry it, for every
// caller: a removal, ensure (which reads the state right after `git worktree
// add`), the inventory and the root restore. So do the removal's two other
// reads of an index, the only other git calls a removal makes that query a
// monitor at all (measured on git 2.49): the unmerged entries' `ls-files`
// (wtUnmergedPaths) and each submodule's `status` (wtSubmoduleWork).
var wtReadOnlyGitConfig = []string{"-c", "core.fsmonitor=false"}

// wtGitRead runs a read-only git call (wtReadOnlyGitEnv, wtReadOnlyGitConfig)
// with the ordinary local timeout and returns trimmed stdout: for a value.
func wtGitRead(ctx context.Context, dir string, args ...string) (string, error) {
	return wtRunGitEnv(ctx, dir, wtGitTimeout, wtReadOnlyGitEnv, wtReadOnlyGitArgs(args)...)
}

// wtGitReadRaw is wtGitRead with stdout as git wrote it: for porcelain.
func wtGitReadRaw(ctx context.Context, dir string, args ...string) (string, error) {
	return wtRunGitRaw(ctx, dir, wtGitTimeout, wtReadOnlyGitEnv, wtReadOnlyGitArgs(args)...)
}

func wtReadOnlyGitArgs(args []string) []string {
	return append(append([]string(nil), wtReadOnlyGitConfig...), args...)
}

// wtGitRunner is one way of running a git call that returns stdout: wtGit, or
// a read-only runner (wtGitRead, wtGitReadRaw).
type wtGitRunner func(ctx context.Context, dir string, args ...string) (string, error)

// wtNoHooksArgs points git at an EMPTY hooks directory for the duration of one
// invocation, so none of the worktree built-ins can trigger a hook the
// repository checked in.
//
// THIS IS NOT HYGIENE, IT IS A BOUNDARY. `git worktree add` fires
// `post-checkout`, and `core.hooksPath` is routinely set to a TRACKED directory
// — husky sets `core.hooksPath=.husky`, which is a large share of Node
// repositories. So preparing a worktree executed repository-authored code on
// the owner's computer, unattended, before any coding agent existed and before
// any install step. Verified both ways on a fixture: with the repo's
// `core.hooksPath` the `post-checkout` hook ran; with this flag it did not, and
// the worktree was still created normally.
//
// Applied to EVERY worktree git call rather than to `worktree add` alone,
// because the same reasoning covers the rest: a rescue `push` must not run a
// repository's `pre-push` suite from an hourly timer, and nothing else the
// built-ins run wants a hook either. The coding agent's own git commands take a
// different path and DO run hooks — that is the developer's intent, and a run a
// person asked for is in the loop.
//
// The directory is created once, next to the agent's other state, and is made
// ABSOLUTE before it is handed over. That is not decoration: git resolves a
// relative `core.hooksPath` against the directory the hooks run in, i.e. the
// repository — and `resolveBaseDir` returns `"./"` when neither HOME nor
// XDG_CONFIG_HOME is set, which a service manager can easily produce. The
// override would then read `nohooks`, and a repository carrying a tracked
// `nohooks/post-checkout` would have its hook executed by the very flag meant
// to prevent it. (Codex P2, PR #262, reproduced.)
//
// On any failure the args are EMPTY rather than wrong: no suppression is
// visible and fixable, a relative override is neither.
func wtNoHooksArgs() []string {
	dir, err := filepath.Abs(filepath.Join(GetConfigDir(), "nohooks"))
	if err != nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil
	}
	return []string{"-c", "core.hooksPath=" + dir}
}

// wtGit is wtRunGitIn with the ordinary local timeout.
func wtGit(ctx context.Context, dir string, args ...string) (string, error) {
	return wtRunGitIn(ctx, dir, wtGitTimeout, args...)
}

// wtGitNetwork is wtRunGitIn with the network timeout (fetch, push).
func wtGitNetwork(ctx context.Context, dir string, args ...string) (string, error) {
	return wtRunGitIn(ctx, dir, wtGitNetworkTimeout, args...)
}

// minGitNoAutoMaintenance is the first git whose fetch takes
// --no-auto-maintenance. An older one refuses the whole command on it.
const minGitNoAutoMaintenance = "2.29.0"

// wtFetchArgs is the arguments of a fetch the platform makes, and every such
// fetch is built here. Automatic maintenance is turned off where git can do it:
// it repacks the object store every worktree of the repository shares, in the
// background, under a coding agent working in another of them. `--no-auto-gc`
// is not the same thing, and a version that does not parse gets no flag.
func wtFetchArgs(args ...string) []string {
	out := []string{"fetch"}
	if v, ok := worktreeGitVersion(); ok && semver.Compare("v"+v, "v"+minGitNoAutoMaintenance) >= 0 {
		out = append(out, "--no-auto-maintenance")
	}
	return append(out, args...)
}

// gitWorktreeEntry is one record of `git worktree list --porcelain`.
type gitWorktreeEntry struct {
	Path     string
	Head     string
	Branch   string // "" when detached
	Detached bool
	Bare     bool
	Locked   bool
	Prunable bool
}

// parseWorktreeListPorcelain parses `git worktree list --porcelain`. Records are
// blank-line separated; `branch` carries a full ref name.
func parseWorktreeListPorcelain(out string) []gitWorktreeEntry {
	var entries []gitWorktreeEntry
	var cur *gitWorktreeEntry
	flush := func() {
		if cur != nil && cur.Path != "" {
			entries = append(entries, *cur)
		}
		cur = nil
	}
	for _, raw := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		line := strings.TrimRight(raw, "\r")
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		key, value, _ := strings.Cut(line, " ")
		switch key {
		case "worktree":
			flush()
			cur = &gitWorktreeEntry{Path: filepath.Clean(strings.TrimSpace(value))}
		case "HEAD":
			if cur != nil {
				cur.Head = strings.TrimSpace(value)
			}
		case "branch":
			if cur != nil {
				cur.Branch = strings.TrimPrefix(strings.TrimSpace(value), "refs/heads/")
			}
		case "detached":
			if cur != nil {
				cur.Detached = true
			}
		case "bare":
			if cur != nil {
				cur.Bare = true
			}
		case "locked":
			if cur != nil {
				cur.Locked = true
			}
		case "prunable":
			if cur != nil {
				cur.Prunable = true
			}
		}
	}
	flush()
	return entries
}

// wtListWorktrees returns every worktree git has registered for mainRepo.
func wtListWorktrees(ctx context.Context, mainRepo string) ([]gitWorktreeEntry, error) {
	return wtListWorktreesWith(ctx, wtGit, mainRepo)
}

// wtListWorktreesWith is wtListWorktrees through run. A removal lists through
// wtGitReadRaw (wtAdminDir): it is porcelain, and a read.
func wtListWorktreesWith(ctx context.Context, run wtGitRunner, mainRepo string) ([]gitWorktreeEntry, error) {
	out, err := run(ctx, mainRepo, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	return parseWorktreeListPorcelain(out), nil
}

// wtFindWorktree returns the registered entry whose path is the same directory
// as want (comparing the way the file system does).
func wtFindWorktree(entries []gitWorktreeEntry, want string) (gitWorktreeEntry, bool) {
	for _, e := range entries {
		if pathIdentityKey(e.Path) == pathIdentityKey(want) {
			return e, true
		}
	}
	return gitWorktreeEntry{}, false
}

// wtAdminDir resolves the ONE administrative directory that belongs to the
// worktree at path: `<mainRepo>/.git/worktrees/<name>`.
//
// It must be read WHILE the worktree still exists, because the pointer that
// names it is the worktree's own `.git` file.
//
// That pointer is NOT trusted. An agent working inside the worktree can
// rewrite `.git`, and the admin directory's back-pointer and `git worktree
// list` both read from the same files, so none of those three is an
// independent authority. What bounds the damage is the one input that did not
// come from the worktree: mainRepo, validated by resolveMainRepoPath from the
// dispatch. Every check that fails is a *wtRegistrationError with the code of
// the first one, in this order:
//
//  1. there is a pointer, a regular `.git` file whose `gitdir:` names a
//     directory (no_git_pointer); a directory there is a repository of its own
//     (git_is_directory), and so are a link that leads to no registration and a
//     folder that is a git directory itself, such as a bare repository;
//  2. the named directory's common directory is the MAIN repository's, resolved
//     from mainRepo rather than from the worktree, so a forged `.git` can only
//     ever name a directory inside the real main repository's bookkeeping
//     (other_repository);
//  3. it is one admin directory directly under `<commonDir>/worktrees/`
//     (pointer_outside_main_repository);
//  4. the admin directory's own `gitdir` file points back at this worktree
//     (back_pointer_mismatch);
//  5. git itself still lists the worktree at this path (not_listed).
//
// (4) and (5) then pick the RIGHT record inside that bookkeeping; (2) and (3)
// are what make a wrong answer survivable.
//
// A code is a statement about the FOLDER, and three of them let an owner have it
// deleted unread (worktree_discard.go). So whatever says nothing about it has an
// error without one: a main repository that cannot be read, which is looked at
// first, and a path the file system would not tell about.
//
// The list in (5) is the one git call here, and it is a read
// (wtGitReadRaw). Its error is returned as it is, so a list that ran out of
// time is still a timeout to the caller (wtGitTimedOut): a removal answers
// that busy `status_timeout`, never `not_registered`, because git did not say
// the worktree is missing, it said nothing.
func wtAdminDir(ctx context.Context, mainRepo, path string) (string, error) {
	refuse := func(code, format string, args ...any) (string, error) {
		if registrationCodeDiscardable(code) && isGitDirectory(path) {
			code, format = keptCodeGitIsDirectory, format+", and the folder is a git repository of its own"
		}
		return "", &wtRegistrationError{Code: code, Detail: fmt.Sprintf(format, args...)}
	}
	// Resolved from the VALIDATED main repository, independently of anything the
	// worktree says about itself.
	_, mainCommonDir, mainOK := resolveGitDirs(mainRepo)
	if !mainOK || !isDirPath(mainCommonDir) {
		return "", fmt.Errorf("%s is not a readable git checkout", mainRepo)
	}
	dotGit := filepath.Join(path, ".git")
	info, err := os.Lstat(dotGit)
	if errors.Is(err, fs.ErrNotExist) {
		return refuse(keptCodeNoGitPointer, "%s is not a git worktree (it has no .git)", path)
	}
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", dotGit, err)
	}
	isLink := isWorktreeLink(info, dotGit)
	if info.IsDir() && !isLink {
		return refuse(keptCodeGitIsDirectory, "%s is a git repository of its own: its .git is a directory", path)
	}
	if isLink || !info.Mode().IsRegular() {
		// git follows a link to a pointer file, so a worktree behind one is
		// still a worktree. What is behind any other link is not ours to judge.
		refuseAs := refuse
		refuse = func(_, format string, args ...any) (string, error) {
			return refuseAs(keptCodeGitIsDirectory, "its .git is a link: "+format, args...)
		}
	}
	gitDir, commonDir, ok := resolveGitDirs(path)
	if !ok || pathIdentityKey(gitDir) == pathIdentityKey(dotGit) {
		return refuse(keptCodeNoGitPointer, "%s is not a git worktree (no readable .git)", path)
	}
	dirInfo, err := os.Stat(gitDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("reading the git dir %s points at: %w", path, err)
	}
	if err != nil || !dirInfo.IsDir() {
		return refuse(keptCodeNoGitPointer, "%s points its git dir at %s, which does not exist", path, gitDir)
	}
	if pathIdentityKey(commonDir) != pathIdentityKey(mainCommonDir) {
		return refuse(keptCodeOtherRepository, "%s belongs to %s, not to %s", path, commonDir, mainCommonDir)
	}
	mainWorktreesDir := filepath.Join(mainCommonDir, "worktrees")
	if pathIdentityKey(filepath.Dir(gitDir)) != pathIdentityKey(mainWorktreesDir) {
		return refuse(keptCodePointerOutsideMainRepository,
			"%s points its git dir at %s, which is not one worktree's admin directory under %s", path, gitDir, mainWorktreesDir)
	}
	back, err := adminRecordBackPointer(gitDir)
	if err != nil {
		return refuse(keptCodeBackPointerMismatch, "reading the back-pointer of the admin directory %s: %v", gitDir, err)
	}
	if pathIdentityKey(back) != pathIdentityKey(dotGit) {
		return refuse(keptCodeBackPointerMismatch, "admin directory %s points back at %s, not at %s", gitDir, back, dotGit)
	}
	entries, err := wtRegisteredWorktrees(ctx, mainRepo)
	if err != nil {
		return "", err
	}
	if _, found := wtFindWorktree(entries, path); !found {
		return refuse(keptCodeNotListed, "git does not list a worktree at %s for %s", path, mainRepo)
	}
	return gitDir, nil
}

// wtRegistrationError is a registration check of wtAdminDir that failed, by its
// code (worktree_discard.go).
type wtRegistrationError struct {
	Code   string
	Detail string
}

func (e *wtRegistrationError) Error() string { return e.Detail }

// wtRegistrationCodeOf is the code of err, or "" when it has none.
func wtRegistrationCodeOf(err error) string {
	var re *wtRegistrationError
	if errors.As(err, &re) {
		return re.Code
	}
	return ""
}

// wtRegisteredWorktrees is the list wtAdminDir reads. A test seam: git lists
// every record the checks before it accept.
var wtRegisteredWorktrees = func(ctx context.Context, mainRepo string) ([]gitWorktreeEntry, error) {
	return wtListWorktreesWith(ctx, wtGitReadRaw, mainRepo)
}

// wtWorktreeState is what a worktree reports about itself.
type wtWorktreeState struct {
	Head     string `json:"head"`
	Branch   string `json:"branch"`
	Detached bool   `json:"detached"`
	Dirty    bool   `json:"dirty"`
	// Ahead / Behind count commits against the branch's upstream. Both are
	// zero and HasUpstream false when there is none.
	Ahead       int  `json:"ahead"`
	Behind      int  `json:"behind"`
	HasUpstream bool `json:"hasUpstream"`
	// DirtyPaths is a bounded sample, so a refusal can say WHAT was dirty: the
	// porcelain lines as git wrote them, the first one's leading space
	// included.
	DirtyPaths []string `json:"dirtyPaths,omitempty"`
	// dirtyFiles is up to wtMaxParsedDirtyPaths of the dirty PATHS, parsed out
	// of the porcelain lines (parsePorcelainStatusPath): relative to the
	// worktree, slash-separated, unquoted, a rename's destination. Never
	// reported; a removal's recent-edit check reads it (worktree_busy.go).
	dirtyFiles []string
}

// wtMaxDirtySample bounds the dirty-path sample in a result.
const wtMaxDirtySample = 10

// wtMaxParsedDirtyPaths bounds the dirty paths wtReadState keeps for a
// removal's recent-edit check. A FIXED bound: the check looks at the first 200
// and says so (plan §9.2.4).
const wtMaxParsedDirtyPaths = 200

// wtReadState reads a worktree's branch, head, dirtiness and ahead/behind, for
// ensure (right after `git worktree add`, and on reuse), a companion's update,
// the inventory and the root restore.
//
// "Dirty" includes UNTRACKED files: §4.8 condition 1 is "no uncommitted or
// untracked changes", and an untracked file is precisely the content git cannot
// recover, so it is the one that most needs to block a destructive step.
//
// Every call is a read (wtGitRead): no optional locks, so `git status` never
// rewrites the index, and no fsmonitor, so no daemon is started in the
// worktree (ensure calls this right after `git worktree add`). The status is
// read UNTRIMMED (wtGitReadRaw), because it is porcelain.
//
// It fails only when the status cannot be read. A HEAD that cannot be read
// leaves Head empty, a branch that cannot be read sets Detached, and a count
// that cannot be read leaves no counts (HasUpstream false, as for a branch
// with no upstream), a call that ran out of time included: these callers
// report what they could read, and a worktree ensure has just created is not
// failed for a count it could not take. A removal reads more strictly
// (wtReadStateStrict).
func wtReadState(ctx context.Context, path string) (wtWorktreeState, error) {
	return readWorktreeState(ctx, path, false)
}

// wtReadStateStrict is wtReadState for a removal, which DECIDES from HEAD and
// the branch: it compares them with the request (head_mismatch,
// branch_mismatch) and saves HEAD under the branch's name or a rescue
// branch's. So a HEAD or branch read that ran out of time fails it
// (wtGitTimedOut), as a status that cannot be read always does, and the
// removal answers busy `status_timeout` rather than keep the folder on an
// answer git never gave: a stopped `rev-parse HEAD` is not an unborn branch,
// and a stopped `symbolic-ref` is not a detached HEAD. Any other failure reads
// as wtReadState reads it. The count stays tolerant: no removal decision reads
// it.
func wtReadStateStrict(ctx context.Context, path string) (wtWorktreeState, error) {
	return readWorktreeState(ctx, path, true)
}

// wtReadStateGit runs the state read's value reads (HEAD, the branch, the
// count): wtGitRead. A test seam: a test makes one of those calls run out of
// time while the others answer.
var wtReadStateGit wtGitRunner = wtGitRead

// readWorktreeHead is the part of the state read that says where a worktree is:
// Head, Branch and Detached.
func readWorktreeHead(ctx context.Context, path string, failOnTimeout bool) (wtWorktreeState, error) {
	var st wtWorktreeState
	head, err := wtReadStateGit(ctx, path, "rev-parse", "--verify", "-q", "HEAD")
	if err == nil {
		st.Head = head
	} else if failOnTimeout && wtGitTimedOut(err) {
		return st, err
	}
	// Not --short: git then answers `heads/<branch>` when a tag has the same name.
	branch, berr := wtReadStateGit(ctx, path, "symbolic-ref", "-q", "HEAD")
	if berr == nil && branch != "" {
		st.Branch = strings.TrimPrefix(branch, "refs/heads/")
	} else if failOnTimeout && wtGitTimedOut(berr) {
		return st, berr
	} else {
		st.Detached = true
	}
	return st, nil
}

// readWorktreeState is wtReadState, and with failOnTimeout wtReadStateStrict.
func readWorktreeState(ctx context.Context, path string, failOnTimeout bool) (wtWorktreeState, error) {
	st, err := readWorktreeHead(ctx, path, failOnTimeout)
	if err != nil {
		return st, err
	}
	status, err := wtGitReadRaw(ctx, path, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return st, err
	}
	for _, line := range strings.Split(strings.ReplaceAll(status, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		st.Dirty = true
		if len(st.DirtyPaths) < wtMaxDirtySample {
			st.DirtyPaths = append(st.DirtyPaths, line)
		}
		if len(st.dirtyFiles) < wtMaxParsedDirtyPaths {
			if p, ok := parsePorcelainStatusPath(line); ok {
				st.dirtyFiles = append(st.dirtyFiles, p)
			}
		}
	}
	if st.Branch != "" {
		if counts, cerr := wtReadStateGit(ctx, path, "rev-list", "--left-right", "--count", "@{u}...HEAD"); cerr == nil {
			fields := strings.Fields(counts)
			if len(fields) == 2 {
				st.HasUpstream = true
				st.Behind, _ = strconv.Atoi(fields[0])
				st.Ahead, _ = strconv.Atoi(fields[1])
			}
		}
	}
	return st, nil
}

// parsePorcelainStatusPath returns the path of one `git status --porcelain`
// (v1) entry, or false when the entry does not parse.
//
// The path is the text after the two status columns and a space. git C-quotes
// a path holding a space, a quote, a backslash, a control or a non-ASCII byte
// (`"with space.txt"`, `"\303\251.txt"`), and strconv.Unquote reads its octal
// escapes. A rename or copy reads `old -> new`, each side quoted on its own,
// and gives `new`: that is the file on disk. An entry whose first column was
// trimmed away (`M a.txt`, from a trimmed read) does not parse, which is why
// the status is read untrimmed.
func parsePorcelainStatusPath(line string) (string, bool) {
	if len(line) < 4 || line[2] != ' ' {
		return "", false
	}
	first, rest, ok := splitPorcelainPathToken(line[3:])
	if !ok || first == "" {
		return "", false
	}
	if rest == "" {
		return first, true
	}
	const arrow = " -> "
	if !strings.HasPrefix(rest, arrow) {
		return "", false
	}
	second, tail, ok := splitPorcelainPathToken(rest[len(arrow):])
	if !ok || second == "" || tail != "" {
		return "", false
	}
	return second, true
}

// splitPorcelainPathToken reads one path off the front of s: a C-quoted string
// up to its closing quote, or plain text up to a rename's ` -> `. It returns
// the path and what follows it.
func splitPorcelainPathToken(s string) (path, rest string, ok bool) {
	if !strings.HasPrefix(s, `"`) {
		if i := strings.Index(s, " -> "); i >= 0 {
			return s[:i], s[i:], true
		}
		return s, "", true
	}
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++ // the escaped byte cannot close the string
		case '"':
			unquoted, err := strconv.Unquote(s[:i+1])
			if err != nil {
				return "", "", false
			}
			return unquoted, s[i+1:], true
		}
	}
	return "", "", false
}

// wtIsAncestor reports whether ancestor is an ancestor of (or equal to)
// descendant. `merge-base --is-ancestor` exits 0 for yes and 1 for no, so an
// error is only ambiguous when it is not that exit.
func wtIsAncestor(ctx context.Context, repo, ancestor, descendant string) (bool, error) {
	return wtIsAncestorWith(ctx, wtGit, repo, ancestor, descendant)
}

// wtIsAncestorWith is wtIsAncestor through run.
//
// A call that ran out of time is an error, never "no": the process tree is
// killed at the deadline, and a killed process on Windows exits 1, the very
// code that means "not an ancestor".
func wtIsAncestorWith(ctx context.Context, run wtGitRunner, repo, ancestor, descendant string) (bool, error) {
	_, err := run(ctx, repo, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	if wtGitTimedOut(err) {
		return false, err
	}
	var ge *wtGitError
	if errors.As(err, &ge) {
		var ee *exec.ExitError
		if errors.As(ge.Err, &ee) && ee.ExitCode() == 1 {
			return false, nil
		}
	}
	return false, err
}

// wtRevParse resolves a revision, returning "" with no error when it does not
// exist (`--verify -q` exits non-zero and prints nothing).
func wtRevParse(ctx context.Context, repo, rev string) (string, error) {
	return wtRevParseWith(ctx, wtGit, repo, rev)
}

// wtRevParseWith is wtRevParse through run.
//
// A call that ran out of time is an error, never "does not exist": a git
// killed at its deadline leaves stderr empty too, and reading that as absence
// is exactly how a stopped read becomes a false answer.
func wtRevParseWith(ctx context.Context, run wtGitRunner, repo, rev string) (string, error) {
	out, err := run(ctx, repo, "rev-parse", "--verify", "-q", rev)
	if err != nil {
		var ge *wtGitError
		if errors.As(err, &ge) && !ge.TimedOut && strings.TrimSpace(ge.Stderr) == "" {
			return "", nil
		}
		return "", err
	}
	return out, nil
}

// wtLocalBranchExists reports whether refs/heads/<branch> exists.
func wtLocalBranchExists(ctx context.Context, repo, branch string) (bool, error) {
	if branch == "" {
		return false, nil
	}
	sha, err := wtRevParse(ctx, repo, "refs/heads/"+branch)
	return sha != "", err
}

// wtRemoteBranchExists reports whether refs/remotes/<remote>/<branch> exists.
func wtRemoteBranchExists(ctx context.Context, repo, remote, branch string) (bool, error) {
	if branch == "" {
		return false, nil
	}
	sha, err := wtRevParse(ctx, repo, "refs/remotes/"+remote+"/"+branch)
	return sha != "", err
}

// wtAheadBehind counts the commits on HEAD that the remote's own branch lacks,
// and the other way round, or against the remote's default branch while the
// remote has no such branch. against says which: "branch", "default", or "" with
// zeros when neither could be read. It is a report and never fails its caller.
func wtAheadBehind(ctx context.Context, path, remote, branch, defaultBranch string) (ahead, behind int, against string) {
	for _, base := range []struct{ name, label string }{{branch, "branch"}, {defaultBranch, "default"}} {
		if base.name == "" {
			continue
		}
		sha, err := wtRevParseWith(ctx, wtReadStateGit, path, "refs/remotes/"+remote+"/"+base.name)
		if err != nil {
			return 0, 0, ""
		}
		if sha == "" {
			continue
		}
		counts, err := wtReadStateGit(ctx, path, "rev-list", "--left-right", "--count", sha+"...HEAD")
		fields := strings.Fields(counts)
		if err != nil || len(fields) != 2 {
			return 0, 0, ""
		}
		behind, _ = strconv.Atoi(fields[0])
		ahead, _ = strconv.Atoi(fields[1])
		return ahead, behind, base.label
	}
	return 0, 0, ""
}

// wtUnpushedCommits returns the commits on the current branch that no remote
// has, as a bounded sample, plus whether any exist.
//
// Three ways to be pushed, per §9.2: HEAD is reachable from the branch's own
// `<remote>/<branch>`, OR `@{u}..HEAD` is empty, OR HEAD is already reachable
// from `<remote>/<default>` (a merged PR whose branch was deleted on the remote).
// The first is not implied by the second: a branch cut before ensure passed
// --no-track has `<remote>/<default>` as its upstream.
//
// Every call is a read (wtGitRead). A call that ran out of time is returned as
// that error, wherever it happens (wtGitTimedOut is true for it): a stopped
// `@{u}..HEAD` is not "no upstream", a stopped `rev-parse` is not "the default
// branch does not exist", and a stopped `merge-base` is not "not merged". A
// removal answers it busy `status_timeout` (worktree_remove.go); every other
// failure still means "could not prove it is pushed".
func wtUnpushedCommits(ctx context.Context, path, remote, defaultBranch string) (unpushed bool, sample []string, err error) {
	head, herr := wtGitRead(ctx, path, "symbolic-ref", "-q", "HEAD")
	if wtGitTimedOut(herr) {
		return true, nil, herr
	}
	if branch, onBranch := strings.CutPrefix(head, "refs/heads/"); herr == nil && onBranch {
		onRemote, perr := wtRevParseWith(ctx, wtGitRead, path, "refs/remotes/"+remote+"/"+branch)
		pushed := false
		if perr == nil && onRemote != "" {
			pushed, perr = wtIsAncestorWith(ctx, wtGitRead, path, "HEAD", onRemote)
		}
		if wtGitTimedOut(perr) {
			return true, nil, perr
		}
		if perr == nil && pushed {
			return false, nil, nil
		}
	}
	out, uerr := wtGitRead(ctx, path, "rev-list", "--max-count=10", "@{u}..HEAD")
	if uerr == nil {
		lines := nonEmptyLines(out)
		if len(lines) == 0 {
			return false, nil, nil
		}
		return true, lines, nil
	}
	if wtGitTimedOut(uerr) {
		return true, nil, uerr
	}
	// No upstream: fall back to reachability from the default branch.
	if defaultBranch == "" {
		return true, nil, fmt.Errorf("no upstream for %s and no default branch to compare against: %w", path, uerr)
	}
	target := remote + "/" + defaultBranch
	sha, rerr := wtRevParseWith(ctx, wtGitRead, path, "refs/remotes/"+target)
	if wtGitTimedOut(rerr) {
		return true, nil, rerr
	}
	if rerr != nil || sha == "" {
		return true, nil, fmt.Errorf("no upstream for %s and %s does not exist locally", path, target)
	}
	merged, merr := wtIsAncestorWith(ctx, wtGitRead, path, "HEAD", sha)
	if merr != nil {
		return true, nil, merr
	}
	if merged {
		return false, nil, nil
	}
	out, serr := wtGitRead(ctx, path, "rev-list", "--max-count=10", sha+"..HEAD")
	if wtGitTimedOut(serr) {
		return true, nil, serr
	}
	return true, nonEmptyLines(out), nil
}

// wtTrackedFilesUnder returns a bounded sample of TRACKED files inside rel.
// A single tracked file disqualifies a directory from eviction, and an
// unmodified tracked file never appears in `git status`, so ls-files is the
// only check that sees it.
func wtTrackedFilesUnder(ctx context.Context, worktree, rel string) ([]string, error) {
	out, err := wtGit(ctx, worktree, "ls-files", "-z", "--", rel)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, f := range strings.Split(out, "\x00") {
		if strings.TrimSpace(f) == "" {
			continue
		}
		files = append(files, f)
		if len(files) >= wtMaxDirtySample {
			break
		}
	}
	return files, nil
}

// wtPathIsIgnored reports whether git ignores rel. `check-ignore -q` exits 0
// when ignored, 1 when not, and >1 on a real error.
func wtPathIsIgnored(ctx context.Context, worktree, rel string) (bool, error) {
	_, err := wtGit(ctx, worktree, "check-ignore", "-q", "--", rel)
	if err == nil {
		return true, nil
	}
	var ge *wtGitError
	if errors.As(err, &ge) {
		var ee *exec.ExitError
		if errors.As(ge.Err, &ee) && ee.ExitCode() == 1 {
			return false, nil
		}
	}
	return false, err
}

// wtModifiedUnder returns a bounded sample of modified TRACKED content inside
// rel (status entries that are not `??` untracked or `!!` ignored).
func wtModifiedUnder(ctx context.Context, worktree, rel string) ([]string, error) {
	out, err := wtGit(ctx, worktree, "status", "--porcelain", "--", rel)
	if err != nil {
		return nil, err
	}
	var modified []string
	for _, line := range nonEmptyLines(out) {
		if strings.HasPrefix(line, "??") || strings.HasPrefix(line, "!!") {
			continue
		}
		modified = append(modified, line)
		if len(modified) >= wtMaxDirtySample {
			break
		}
	}
	return modified, nil
}

func nonEmptyLines(out string) []string {
	var lines []string
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, strings.TrimSpace(line))
		}
	}
	return lines
}
