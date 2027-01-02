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
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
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
	// Args is what was asked of git, without the options every call gets.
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
	// NotStarted is true when git never ran: this computer had no memory for it just
	// then, say. That is no answer of git either, and is treated like one that timed out.
	NotStarted bool
}

func (e *wtGitError) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg == "" {
		msg = e.Err.Error()
	}
	if e.NotStarted {
		msg = e.notStartedText()
	}
	if e.TimedOut {
		msg += " (timed out)"
	}
	return fmt.Sprintf("git %s: %s", strings.Join(e.Args, " "), msg)
}

func (e *wtGitError) Unwrap() error { return e.Err }

// gitNotStartedKey holds, in a context, the *atomic.Bool that is set when a git call on it
// could not be started, for checks that answer with a sentence and not with the error.
type gitNotStartedKey struct{}

func (e *wtGitError) notStartedText() string {
	return "git could not be started just now: " + cmp.Or(strings.TrimSpace(e.Stderr), e.Err.Error())
}

// wtGitTimedOut reports whether err is, or wraps, a git call that came to no answer:
// it ran out of time (wtGitError.TimedOut) or never started (NotStarted), or a bare
// context error from a caller that never reached git. It proves nothing either way, so
// the caller says "not now" and is asked again.
func wtGitTimedOut(err error) bool {
	if err == nil {
		return false
	}
	var ge *wtGitError
	if errors.As(err, &ge) {
		return ge.TimedOut || ge.NotStarted
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// gitDidNotStart reports whether err, of a finished cmd that wrote errOut, means that git
// never ran. One that is not there is not that: git is not installed.
func gitDidNotStart(cmd *exec.Cmd, err error, errOut string) bool {
	if cmd.Process == nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	var exit *exec.ExitError
	if runtime.GOOS != "windows" || !errors.As(err, &exit) {
		return false
	}
	// The git.exe that Git for Windows puts on PATH only starts the real one. When it
	// cannot, it ends with 1, which is also git's "no".
	if exit.ExitCode() == 1 && strings.HasPrefix(errOut, "error launching git:") {
		return true
	}
	// Windows started the process and gave it up before git's first line.
	switch uint32(exit.ExitCode()) {
	case 0xC0000017, // STATUS_NO_MEMORY
		0xC000009A, // STATUS_INSUFFICIENT_RESOURCES
		0xC000012D, // STATUS_COMMITMENT_LIMIT
		0xC0000142: // STATUS_DLL_INIT_FAILED
		return true
	}
	return false
}

// gitSaidNo reports whether err is the "no" of a git that was asked with -q: exit code 1,
// and not a word. Any other failure is a question that got no answer.
func gitSaidNo(err error) bool {
	var ge *wtGitError
	var exit *exec.ExitError
	return !wtGitTimedOut(err) && errors.As(err, &ge) && strings.TrimSpace(ge.Stderr) == "" &&
		errors.As(ge.Err, &exit) && exit.ExitCode() == 1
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
// The repository is the one the context carries, or one that belongs to it, and git
// is told which (prepareGitCall, git_repository.go). A call for any other is an error.
//
// env entries are added AFTER the process environment and BEFORE the headless
// overlay, so they override what the agent inherited while the overlay still
// wins: git must never reach for a terminal prompt or an editor on this path.
func wtRunGitFull(ctx context.Context, dir string, timeout time.Duration, env []string, stdin string, args ...string) (out, errOut string, err error) {
	call, err := prepareGitCall(ctx, dir, env, args)
	if err != nil {
		return "", "", err
	}
	call.env = slices.Concat(env, call.env)
	call.notedBy, _ = ctx.Value(worktreeGitNoteKey{}).(*worktreeTurn)
	return runGitCall(ctx, dir, timeout, call, stdin, args...)
}

// runGitCall starts git. Only wtRunGitFull, and what looks at a repository before git
// may be used there, calls it: nothing here asks which repository git will find.
func runGitCall(ctx context.Context, dir string, timeout time.Duration, call gitCall, stdin string, args ...string) (out, errOut string, err error) {
	if _, err := exec.LookPath("git"); err != nil {
		return "", "", fmt.Errorf("git is not on PATH: %w", err)
	}
	never, err := gitNeverOptions()
	if err != nil {
		return "", "", err
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, "git", slices.Concat([]string{"-C", dir}, never, call.options, args)...)
	guardBatchLaunch(cmd)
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
	run := cmd.Run
	if call.notedBy != nil {
		// As a group of its own on Unix, where the kill above reaches git alone and
		// the git that it started for the checkout would go on.
		ownProcessGroup(cmd)
		killOne := cmd.Cancel
		cmd.Cancel = func() error {
			err := killOne()
			if cmd.Process != nil {
				_ = killProcessGroup(cmd.Process.Pid)
			}
			return err
		}
		run = func() error { return call.notedBy.runNotedGit(cmd) }
	}
	// The headless overlay is appended last so it always wins: git must never
	// reach for a terminal prompt or an editor on this path. The caller's
	// entries sit between the two (os/exec keeps the last value of a key).
	cmd.Env = slices.Concat(withoutGitPlace(cmd.Environ()), call.env, headlessEnvOverlay())
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := run(); err != nil {
		// Read before the deferred cancel runs, so it says only whether the
		// deadline passed or the caller's context ended.
		timedOut := cctx.Err() != nil
		notStarted := !timedOut && gitDidNotStart(cmd, err, stderr.String())
		if noted, ok := ctx.Value(gitNotStartedKey{}).(*atomic.Bool); ok && notStarted {
			noted.Store(true)
		}
		return stdout.String(), stderr.String(), &wtGitError{Args: slices.Concat([]string{"-C", dir}, args),
			Stderr: stderr.String(), Err: err, TimedOut: timedOut, NotStarted: notStarted}
	}
	return stdout.String(), stderr.String(), nil
}

// wtReadOnlyGitEnv is the environment of the read-only git calls a removal
// makes (wtGitRead). GIT_OPTIONAL_LOCKS=0 stops `git status` refreshing the
// index on disk, which would itself be a write in the folder the removal is
// judging, and would take the index lock from a person's own git command.
// It does not change an answer any caller relies on: status computes the same
// result in memory. No file-system monitor runs either (gitNeverOptions).
var wtReadOnlyGitEnv = []string{"GIT_OPTIONAL_LOCKS=0"}

// wtGitRead runs a read-only git call (wtReadOnlyGitEnv) with the ordinary
// local timeout and returns trimmed stdout: for a value.
func wtGitRead(ctx context.Context, dir string, args ...string) (string, error) {
	return wtRunGitEnv(ctx, dir, wtGitTimeout, wtReadOnlyGitEnv, args...)
}

// wtGitReadRaw is wtGitRead with stdout as git wrote it: for porcelain.
func wtGitReadRaw(ctx context.Context, dir string, args ...string) (string, error) {
	return wtRunGitRaw(ctx, dir, wtGitTimeout, wtReadOnlyGitEnv, args...)
}

// wtGitRunner is one way of running a git call that returns stdout: wtGit, or
// a read-only runner (wtGitRead, wtGitReadRaw).
type wtGitRunner func(ctx context.Context, dir string, args ...string) (string, error)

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

// wtFetchArgs is the arguments of a fetch the platform makes from remote, and
// every such fetch is built here. Automatic maintenance is turned off where git
// can do it: it repacks the object store every worktree of the repository shares,
// in the background, under a coding agent working in another of them.
// `--no-auto-gc` is not the same thing, and a version that does not parse gets no
// flag. Nor does it go into the submodules checked out there. Nothing that names
// a remote or a ref can be read as an option: they follow `--`.
func wtFetchArgs(options []string, remote string, refs ...string) []string {
	out := []string{"fetch", "--no-recurse-submodules"}
	if v, ok := worktreeGitVersion(); ok && semver.Compare("v"+v, "v"+minGitNoAutoMaintenance) >= 0 {
		out = append(out, "--no-auto-maintenance")
	}
	return append(append(append(out, options...), "--", remote), refs...)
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
// as want (sameFolder). Nothing is looked up on disk while a text matches, nor
// for an entry with another name.
func wtFindWorktree(entries []gitWorktreeEntry, want string) (gitWorktreeEntry, bool) {
	for _, e := range entries {
		if pathIdentityKey(e.Path) == pathIdentityKey(want) {
			return e, true
		}
	}
	for _, e := range entries {
		if sameName(e.Path, want) && sameFolder(e.Path, want) {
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
	if !sameFolder(commonDir, mainCommonDir) {
		return refuse(keptCodeOtherRepository, "%s belongs to %s, not to %s", path, commonDir, mainCommonDir)
	}
	mainWorktreesDir := filepath.Join(mainCommonDir, "worktrees")
	if !sameFolder(filepath.Dir(gitDir), mainWorktreesDir) {
		return refuse(keptCodePointerOutsideMainRepository,
			"%s points its git dir at %s, which is not one worktree's admin directory under %s", path, gitDir, mainWorktreesDir)
	}
	if pathIdentityKey(filepath.Dir(gitDir)) != pathIdentityKey(mainWorktreesDir) {
		// The record is removed by this path, so it never goes through the pointer's link.
		gitDir = filepath.Join(mainWorktreesDir, filepath.Base(gitDir))
	}
	back, err := adminRecordBackPointer(gitDir)
	if err != nil {
		return refuse(keptCodeBackPointerMismatch, "reading the back-pointer of the admin directory %s: %v", gitDir, err)
	}
	if !sameFolder(back, dotGit) {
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
	// hidden and ownGit are what the status leaves out. Only a removal looks for them
	// (addUnseen).
	hidden []hiddenEdit
	ownGit []string
	// DirtyPaths is a bounded sample, so a refusal can say WHAT was dirty: the
	// porcelain lines as git wrote them, the first one's leading space
	// included, and those of submodules in the same form (worktreeStatus).
	DirtyPaths []string `json:"dirtyPaths,omitempty"`
	// dirtyCount is how many there are, before the sample is cut, and those of foreign.
	dirtyCount int
	// dirtyFiles is up to wtMaxParsedDirtyPaths of the dirty PATHS, parsed out
	// of those lines (parsePorcelainStatusPath): relative to the
	// worktree, slash-separated, unquoted, a rename's destination. Never
	// reported; a removal's recent-edit check reads it (worktree_busy.go).
	dirtyFiles []string
	// foreign is the folders the index records as submodules where a repository
	// stands that is none of this one's. Nobody looked into them, so a caller that
	// would delete or move files treats them as work.
	foreign []string
	// headErr is why HEAD or the branch could not be read, when git did not say that there
	// is none. Head and Detached mean nothing then.
	headErr error
	// unopened is a folder that git could not open. Its name is among the dirty paths,
	// because nobody knows what is in it.
	unopened *unopenedFolderError
}

// wtMaxDirtySample bounds the dirty-path sample in a result.
const wtMaxDirtySample = 10

// wtMaxParsedDirtyPaths bounds the dirty paths wtReadState keeps for a
// removal's recent-edit check. A FIXED bound: the check looks at the first 200
// and says so (plan §9.2.4).
const wtMaxParsedDirtyPaths = 200

// wtReadState reads a worktree's branch, head, dirtiness and ahead/behind, for a
// companion's update, the inventory and the root restore.
//
// "Dirty" includes UNTRACKED files: §4.8 condition 1 is "no uncommitted or
// untracked changes", and an untracked file is precisely the content git cannot
// recover, so it is the one that most needs to block a destructive step.
//
// Every call is a read (wtGitRead): no optional locks, so `git status` never
// rewrites the index, and no fsmonitor, so no daemon is started in the
// worktree (ensure calls this right after `git worktree add`). What is in its
// submodules counts as the settings say (worktreeStatus).
//
// It fails only when the status cannot be read. A HEAD that cannot be read
// leaves Head empty, a branch that cannot be read sets Detached, and a count
// that cannot be read leaves no counts (HasUpstream false, as for a branch
// with no upstream), a call that ran out of time included: these callers
// report what they could read. A removal reads more strictly (wtReadStateStrict),
// and so does an ensure (readBranchState).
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
	} else if !gitSaidNo(err) {
		st.headErr = err
	}
	// Not --short: git then answers `heads/<branch>` when a tag has the same name.
	branch, berr := wtReadStateGit(ctx, path, "symbolic-ref", "-q", "HEAD")
	if berr == nil && branch != "" {
		st.Branch = strings.TrimPrefix(branch, "refs/heads/")
	} else if failOnTimeout && wtGitTimedOut(berr) {
		return st, berr
	} else {
		st.Detached = true
		if berr != nil && !gitSaidNo(berr) {
			st.headErr = cmp.Or(st.headErr, berr)
		}
	}
	return st, nil
}

// readBranchState is wtReadStateStrict for an ensure: what git could not tell about HEAD is
// an error, which is asked again. The server ends a run for good on another branch and on
// a branch without a commit. A count that cannot be read fails nothing here either.
func readBranchState(ctx context.Context, path string) (wtWorktreeState, error) {
	st, err := wtReadStateStrict(ctx, path)
	if err == nil {
		err = st.headUnread()
	}
	return st, err
}

// headUnread is the error of a state whose HEAD or branch could not be read, or nil.
func (st wtWorktreeState) headUnread() error {
	if st.headErr == nil {
		return nil
	}
	return fmt.Errorf("which branch the worktree is on could not be read: %w", st.headErr)
}

// readWorktreeState is wtReadState, and with failOnTimeout wtReadStateStrict.
func readWorktreeState(ctx context.Context, path string, failOnTimeout bool) (wtWorktreeState, error) {
	st, err := readWorktreeHead(ctx, path, failOnTimeout)
	if err != nil {
		return st, err
	}
	entries, err := worktreeStatus(ctx, path, true, true)
	if st.unopened = unopenedFolderOf(err); st.unopened != nil {
		folder := st.unopened.folder
		entries = append([]statusEntry{{line: untrackedEntry + folder, path: folder}}, entries...)
	} else if err != nil {
		return st, err
	}
	for _, e := range newLinksIn(path).foldEntries(entries) {
		if e.foreign {
			st.foreign = append(st.foreign, e.path)
			st.dirtyCount++ // as the review of this folder counts it
			continue
		}
		st.addDirty(e.line, e.path)
	}
	var said *wtGitError
	if failOnTimeout && st.headErr != nil && !errors.As(st.headErr, &said) {
		// git read the status of this folder a moment later, so the call before it did not
		// reach git.
		return st, &wtGitError{Args: []string{"-C", path, "rev-parse", "HEAD"}, Err: st.headErr, NotStarted: true}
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

// addDirty counts one uncommitted or untracked path, as git's status lists it. path is ""
// when the line did not parse.
func (st *wtWorktreeState) addDirty(line, path string) {
	st.Dirty = true
	st.dirtyCount++
	if len(st.DirtyPaths) < wtMaxDirtySample {
		st.DirtyPaths = append(st.DirtyPaths, line)
	}
	if path != "" && len(st.dirtyFiles) < wtMaxParsedDirtyPaths {
		st.dirtyFiles = append(st.dirtyFiles, path)
	}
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
		if gitSaidNo(err) {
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

// wtPathIsIgnored reports whether git ignores rel. A tracked file is never ignored.
func wtPathIsIgnored(ctx context.Context, worktree, rel string) (bool, error) {
	return pathIsIgnored(rel, func(stdin string, args ...string) (string, error) {
		out, _, err := wtRunGitFull(ctx, worktree, wtGitTimeout, wtReadOnlyGitEnv, stdin, args...)
		return out, err
	})
}

// pathIsIgnored is wtPathIsIgnored through run, in the checkout rel is a path in.
func pathIsIgnored(rel string, run func(stdin string, args ...string) (string, error)) (bool, error) {
	rules, err := ignoringFiles([]string{rel}, run)
	_, ignored := rules[rel]
	return ignored, err
}

// ignoringFiles is, for each of names that git ignores, the file that holds the rule,
// as git names it: a .gitignore from the root of the checkout.
//
// `check-ignore` exits 0 when a pattern matches, 1 when none does, and >1 on a real
// error. A git that is killed at its deadline exits 1 on Windows too, and said nothing.
// The `./` makes a name that starts with `:` a plain one: check-ignore does not take
// --literal-pathspecs.
func ignoringFiles(names []string, run func(stdin string, args ...string) (string, error)) (map[string]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	out, err := run("./"+strings.Join(names, "\x00./")+"\x00", "check-ignore", "-v", "-z", "--stdin")
	if err != nil {
		var exit *exec.ExitError
		if !wtGitTimedOut(err) && errors.As(err, &exit) && exit.ExitCode() == 1 {
			return nil, nil
		}
		return nil, err
	}
	ignored, err := readIgnoreRules(out)
	if err == nil && len(ignored) == 0 {
		err = errors.New("git check-ignore named no rule")
	}
	if err != nil {
		return nil, err
	}
	rules := map[string]string{}
	for rule := range slices.Chunk(splitNul(out), 4) {
		if name := strings.TrimPrefix(rule[3], "./"); ignored[name] {
			rules[name] = rule[0]
		}
	}
	return rules, nil
}

// readIgnoreRules reads the answer of `check-ignore -v -z`: whether git ignores each
// name that a pattern matches. The pattern is read, because it can say that the file is
// NOT ignored (`!.env`), for which git before 2.26 exits 0 as well. Without -z, which git
// takes with --stdin alone, the answer is `<file>:<line>:<pattern>`, and a folder may be
// called `a:1:b`.
func readIgnoreRules(out string) (map[string]bool, error) {
	fields := splitNul(out) // file, line, pattern, name
	if len(fields)%4 != 0 {
		return nil, errors.New("git check-ignore answered an incomplete list")
	}
	ignored := map[string]bool{}
	for rule := range slices.Chunk(fields, 4) {
		ignored[strings.TrimPrefix(rule[3], "./")] = !strings.HasPrefix(rule[2], "!")
	}
	return ignored, nil
}

// wtModifiedUnder returns a bounded sample of modified TRACKED content inside
// rel (status entries that are not `??` untracked or `!!` ignored).
func wtModifiedUnder(ctx context.Context, worktree, rel string) ([]string, error) {
	out, err := wtGit(ctx, worktree, "status", "--porcelain", "--ignore-submodules=dirty", "--", rel)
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
