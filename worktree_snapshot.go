// File: worktree_snapshot.go
// -----------------------------------------------------------------------------
// Saving a retiring worktree's UNCOMMITTED work, so the folder can go
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §9.2.5 step 9 and "The
// snapshot"; build plan card T2.4).
//
// `__worktree_remove__` takes a snapshot only when the request asks for one
// (`snapshotUncommitted`), and only of a tree that is dirty or holds an ignored
// file its owner declared (worktree_include.go). Without the flag a dirty tree
// is kept, as it always was.
//
// A SNAPSHOT IS ONE COMMIT, W, in the main repository:
//
//	W    its tree is every tracked and untracked file as it is on disk; its
//	     first parent is the worktree's HEAD
//	W^2  only when something was staged: a commit of the staged tree
//
// named by `refs/aix/snapshots/<feature>/<repo>/<stamp>`, which `git branch`
// does not list and no fetch or ordinary push carries. The same content on the
// same HEAD gives the same commit id, so a retry finds its own earlier ref.
//
// IT CHANGES NOTHING IN THE WORKTREE. `git add` and `git write-tree` run
// against COPIES of the worktree's index, in a folder of this app's own. HEAD,
// the branches and the real index are only read.
//
// THE FOLDER GOES ONLY WHEN W HOLDS ALL OF IT. What would be lost is refused:
// a nested repository (git records a pointer to it, or only its files), a folder
// git could not read (it only warns, and exits 0), and too much to copy. After
// `git add`, a status against the copy must show nothing left over, and HEAD and
// what is staged must be what W was made from. Both checks run once more after
// the rename to trash (worktree_trash.go). Of the files git ignores it holds only
// those the caller names (ignoredFilesToSave); the rest are counted and reported.
//
// A SNAPSHOT CAN HOLD A SECRET: an untracked `.env` that is not ignored, a
// token file an agent wrote. It stays in the owner's own repository and nothing
// here pushes it, but the owner's own `git push --mirror` would.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// Kept codes of a snapshot that could not be taken, all beside the reason
// `uncommitted_work`: shared-constants WORKTREE_KEPT_CODES, word for word.
const (
	keptCodeHeadUnreadable   = "head_unreadable"
	keptCodeNestedRepository = "nested_repository"
	keptCodeSnapshotTooLarge = "snapshot_too_large"
	keptCodeDiskTooLowToSave = "disk_too_low_to_save"
	keptCodeSnapshotFailed   = "snapshot_failed"
)

const (
	// snapshotRefRoot is shared with terminal-service, which takes a ref for a
	// snapshot of ours only when it starts with it.
	snapshotRefRoot = "refs/aix/snapshots/"
	// snapshotStampLayout is the last component of a snapshot ref: the UTC time
	// it was made.
	snapshotStampLayout = "20060102T150405.000Z"
	// snapshotClaimSkew is how long before the server's claim time a snapshot
	// may be stamped and still be that claim's: this computer's clock may run
	// behind the server's. Two claims of one folder are at least 30 minutes
	// apart.
	snapshotClaimSkew = 2 * time.Minute

	snapshotAuthorName  = "AI Expedite"
	snapshotAuthorEmail = "snapshot@aiexpedite.invalid"

	// Bounds of the answer, not of what is saved.
	maxSnapshotPaths      = 200
	maxSnapshotPathLength = 512
	maxIgnoredDropped     = 100_000

	// maxSnapshotLinks is how many links a snapshot leaves out: each is an argument of a
	// git call.
	maxSnapshotLinks = 100

	// snapshotTimeGrain is more than the grain of any file system's times (FAT
	// keeps 2 seconds), and of the gap between them and this process's clock.
	snapshotTimeGrain = 3 * time.Second

	// snapshotUndoTimeout bounds deleting a ref after the command's own time
	// may have ended.
	snapshotUndoTimeout = 10 * time.Second

	gitlinkMode = "160000"
	absentMode  = "000000"
)

// What one snapshot saves at most (plan §9.2.5). Variables only so a test can
// lower them.
var (
	maxSnapshotUntracked       = 5000
	maxSnapshotBytes     int64 = 256 << 20
)

// snapshotRunGit runs every git call of a snapshot. A test seam: a test makes
// one fail, or run out of time.
var snapshotRunGit = wtRunGitFull

// worktreeSnapshotAfterAdd runs between the `git add` into the index copy and
// the check that nothing was left over; worktreeSnapshotAfterRef right after
// the ref is made, before the rename to trash. Test seams.
var (
	worktreeSnapshotAfterAdd = func(worktree string) {}
	worktreeSnapshotAfterRef = func(ref string) {}
)

// worktreeSnapshot is a verified snapshot W of one worktree's uncommitted work.
type worktreeSnapshot struct {
	mainRepo  string
	adminDir  string // the worktree's admin record: its HEAD and its real index
	refPrefix string // refs/aix/snapshots/<feature>/<repo>/
	commit    string // W
	staged    bool   // W has a second parent, the staged tree

	// What W was made from (checkRecord).
	head       string
	stagedTree string

	// The declared ignored files W holds (ignoredFilesToSave).
	ignored []string

	// What no git status of the index copy shows (checkUnseen): every folder that
	// holds a file of W, those of ignored aside, and the tracked files the index
	// leaves out of the worktree.
	folders []string
	leftOut []string
	// The files that W holds under another name (worktree_snapshot_names.go).
	renamed []savedFile
	// The links that git lists files behind, which W does not hold (worktree_behind_link.go).
	links []string

	paths          []string
	pathCount      int
	bytes          int64
	ignoredDropped int

	// index is the index copy that holds W's tree. The check after the rename
	// reads it, so tempDir lives until the removal returns.
	index   string
	tempDir string

	// ref names W once createRef ran; replaced are the older refs of the same
	// commit it took the place of.
	ref      string
	replaced []string
}

// cleanup removes the index copies.
func (s *worktreeSnapshot) cleanup() {
	if s != nil && s.tempDir != "" {
		_, _ = linkSafeRemoveAll(s.tempDir)
	}
}

// snapshotRefusedError is a snapshot that was not taken, and what the removal
// answers: kept `uncommitted_work` with code, or busy `changing` when code is
// empty. Any other error of this file is of a git that ran out of time or never started
// (snapshotNotNowError), which a removal answers busy `status_timeout`.
type snapshotRefusedError struct {
	code   string
	detail string
}

func (e *snapshotRefusedError) Error() string { return e.detail }

// snapshotNotNowError is a step of a snapshot that came to no answer (wtGitTimedOut). What
// the steps before it saved has no name, so nobody can take it for a snapshot.
type snapshotNotNowError struct {
	step string
	err  error
}

func (e *snapshotNotNowError) Error() string {
	return fmt.Sprintf("the uncommitted work was not saved this time (%s): %s. Nothing was removed, and it is tried again later", e.step, e.why())
}

// afterMove is Error for the check after the move, which the saving came before.
func (e *snapshotNotNowError) afterMove() string {
	return fmt.Sprintf("the folder was not removed this time (%s): %s", e.step, e.why())
}

func (e *snapshotNotNowError) why() string {
	why := "git did not finish in time (timed out)"
	var ge *wtGitError
	if errors.As(e.err, &ge) && ge.NotStarted {
		why = ge.notStartedText()
	}
	return why
}

func (e *snapshotNotNowError) Unwrap() error { return e.err }

// snapshotFailure is the error for a step that failed: one without an answer is
// snapshotNotNowError, a full disk is kept `disk_too_low_to_save`, and anything else
// is kept `snapshot_failed`.
func snapshotFailure(step string, err error) error {
	if wtGitTimedOut(err) {
		return &snapshotNotNowError{step: step, err: err}
	}
	why := snapshotErrorText(err)
	code := keptCodeSnapshotFailed
	if saysDiskIsFull(why) {
		code = keptCodeDiskTooLowToSave
	}
	return &snapshotRefusedError{code: code, detail: fmt.Sprintf("the uncommitted work could not be saved (%s): %s%s", step, why, reservedNameNote(err))}
}

// snapshotErrorText is err for a person: for a git call the end of its stderr,
// where the `fatal:` line is. `git add` can write a warning per file before it.
func snapshotErrorText(err error) string {
	const maxText = 800
	text := err.Error()
	var ge *wtGitError
	if errors.As(err, &ge) {
		if s := strings.TrimSpace(ge.Stderr); s != "" {
			text = s
		}
	}
	if len(text) > maxText {
		text = "..." + strings.ToValidUTF8(text[len(text)-maxText:], "")
	}
	return text
}

func saysDiskIsFull(text string) bool {
	lower := strings.ToLower(text)
	for _, phrase := range []string{"no space left on device", "not enough space on the disk", "disk quota exceeded"} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// snapshotGitConfig is the configuration of every git call of a snapshot:
//
//   - core.longpaths: Windows git without it skips an untracked folder whose
//     path is too long, with only a warning;
//   - core.sparseCheckout: with it on, `git add` refuses or skips a file outside
//     the sparse patterns. What a sparse checkout left out is still not read as
//     deleted: its index entry says so;
//   - core.splitIndex, core.untrackedCache: the index copy must be whole, and
//     must not answer from a cache;
//   - core.ignoreStat: with it on, `git add` marks what it stages as unchanged
//     for good, which hides a late edit from the checks after the add;
//   - core.fsync: git does not flush loose objects to disk by default, and the
//     files they hold are deleted moments later.
var snapshotGitConfig = []string{
	"-c", "core.longpaths=true",
	"-c", "core.sparseCheckout=false",
	"-c", "core.splitIndex=false",
	"-c", "core.untrackedCache=false",
	"-c", "core.ignoreStat=false",
	"-c", "core.fsync=committed,loose-object,reference",
	"-c", "core.fsyncMethod=batch",
}

// snapshotGitCall is one git call of a snapshot. index, when set, is the index
// file it reads and writes instead of the repository's own.
type snapshotGitCall struct {
	dir   string
	index string
	env   []string
	stdin string
	// timeout replaces wtGitTimeout: for a call that can reach the network.
	timeout time.Duration
}

// run runs the call and returns stdout untrimmed. Two of git's messages are read: a full
// disk, and a folder it could not open, which is a failure here (git_unopened.go).
func (c snapshotGitCall) run(ctx context.Context, args ...string) (string, error) {
	env := append(append([]string(nil), wtReadOnlyGitEnv...), gitWarnsOfUnopened)
	if c.index != "" {
		env = append(env, "GIT_INDEX_FILE="+c.index)
	}
	env = append(env, c.env...)
	full := slices.Concat(snapshotGitConfig, args)
	timeout := wtGitTimeout
	if c.timeout > 0 {
		timeout = c.timeout
	}
	out, errOut, err := snapshotRunGit(ctx, c.dir, timeout, env, c.stdin, full...)
	if err == nil {
		err = unopenedFolderErrorOf(ctx, c.dir, full, errOut)
	}
	return out, err
}

// value is run with stdout trimmed: for an object id.
func (c snapshotGitCall) value(ctx context.Context, args ...string) (string, error) {
	out, err := c.run(ctx, args...)
	return strings.TrimSpace(out), err
}

// snapshotUncommittedWork builds W from the worktree at wt and proves it holds
// everything git sees there, and the files of ignored, which git does not show
// (slash-separated, ignoredFilesToSave). It makes no ref and changes nothing in the
// worktree; the caller owns cleanup. Every error is a snapshotRefusedError,
// except a git call that ran out of time.
func snapshotUncommittedWork(ctx context.Context, mainRepo string, wt resolvedWorktreePath, adminDir string,
	state wtWorktreeState, ignored []string) (snap *worktreeSnapshot, err error) {
	head := strings.TrimSpace(state.Head)
	if !gitShaPattern.MatchString(head) {
		return nil, headUnreadableError(wt)
	}
	if i := slices.IndexFunc(ignored, windowsReservesPath); i >= 0 {
		return nil, snapshotFailure("saving the files", &reservedNameError{ignored[i], errors.New("git takes no file of such a name")})
	}
	prefix, err := snapshotRefPrefixOf(wt)
	if err != nil {
		return nil, snapshotFailure("naming it", err)
	}
	tempDir, err := snapshotTempDir(wt)
	if err != nil {
		return nil, snapshotFailure("making a folder for its index copies", err)
	}
	s := &worktreeSnapshot{mainRepo: mainRepo, adminDir: adminDir, refPrefix: prefix, head: head, ignored: ignored,
		tempDir: tempDir, index: filepath.Join(tempDir, "index")}
	defer func() {
		if err != nil {
			s.cleanup()
			snap = nil
		}
	}()

	stagedIndex := filepath.Join(tempDir, "staged-index")
	if err := copyIndexKeepingTime(filepath.Join(adminDir, "index"), s.index); err != nil {
		return nil, snapshotFailure("copying the index", err)
	}
	if err := copyIndexKeepingTime(s.index, stagedIndex); err != nil {
		return nil, snapshotFailure("copying the index", err)
	}
	if s.leftOut, err = showHiddenEdits(ctx, wt.Abs, s.index); err != nil {
		return nil, err
	}
	if s.bytes, s.links, err = measureUncommittedWork(ctx, wt.Abs, s.index, ignored); err != nil {
		return nil, err
	}

	headTree, date, err := snapshotHeadFacts(ctx, mainRepo, head)
	if err != nil {
		return nil, snapshotFailure("reading HEAD", err)
	}
	name := wt.FeatureFolder + "/" + wt.RepoFolder
	parents := []string{head}
	if s.stagedTree, err = s.treeOfIndex(ctx, stagedIndex); err != nil {
		return nil, snapshotFailure("reading what is staged", err)
	}
	if s.stagedTree != headTree {
		staged, err := snapshotCommit(ctx, mainRepo, s.stagedTree, parents, "aix snapshot "+name+" (staged)", date)
		if err != nil {
			return nil, snapshotFailure("saving what is staged", err)
		}
		parents, s.staged = append(parents, staged), true
	}

	tree, renamed, err := worktreeTreeInto(ctx, wt.Abs, s.index, ignored, s.links, maxSnapshotBytes-s.bytes)
	if err != nil {
		for _, rel := range ignored {
			if info, lerr := os.Lstat(filepath.Join(wt.Abs, filepath.FromSlash(rel))); lerr != nil || !info.Mode().IsRegular() {
				return nil, &snapshotRefusedError{detail: fmt.Sprintf(
					"%s in %s went while it was being saved, so nothing was removed", rel, wt.Abs)}
			}
		}
		return nil, snapshotFailure("saving the files", err)
	}
	s.renamed = renamed
	for _, f := range renamed {
		s.bytes += f.size
		// measureUncommittedWork counted what Windows finds by that name: the file,
		// nothing, or a device.
		if info, err := os.Lstat(filepath.Join(wt.Abs, filepath.FromSlash(f.path))); err == nil {
			s.bytes -= info.Size()
		}
		s.leftOut = append(s.leftOut, f.as)
	}
	if s.commit, err = snapshotCommit(ctx, mainRepo, tree, parents, "aix snapshot "+name, date); err != nil {
		return nil, snapshotFailure("saving the files", err)
	}

	worktreeSnapshotAfterAdd(wt.Abs)
	if err := s.verify(ctx, wt.Abs); err != nil {
		return nil, err
	}
	if err := s.describe(ctx, wt.Abs, head, stagedIndex); err != nil {
		return nil, err
	}
	return s, nil
}

// headUnreadableError is the refusal of a worktree whose HEAD names no commit:
// a snapshot would have no parent to be compared with or restored onto.
func headUnreadableError(wt resolvedWorktreePath) error {
	return &snapshotRefusedError{code: keptCodeHeadUnreadable,
		detail: fmt.Sprintf("the HEAD of %s could not be read, so its uncommitted work cannot be saved", wt.Abs)}
}

// snapshotTempPrefix starts the name of every folder that snapshotTempDir makes.
const snapshotTempPrefix = "worktree-snapshot-"

// snapshotTempLeftAfter is how old such a folder is when the app that made it was
// killed: no work on a worktree goes on for so long.
const snapshotTempLeftAfter = 24 * time.Hour

// snapshotTempDir makes the folder of the index copies, beside the app's other
// state and never inside the worktree, where `git add` would save it.
func snapshotTempDir(wt resolvedWorktreePath) (string, error) {
	base, err := filepath.Abs(GetConfigDir())
	if err != nil {
		return "", err
	}
	if isPathWithin(wt.Abs, base) {
		return "", fmt.Errorf("the app's own folder %s is inside the worktree", base)
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	removeLeftSnapshotTempDirs(base)
	return os.MkdirTemp(base, snapshotTempPrefix)
}

// removeLeftSnapshotTempDirs removes from base what an app that was killed left there.
func removeLeftSnapshotTempDirs(base string) {
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), snapshotTempPrefix) {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > snapshotTempLeftAfter {
			_, _ = linkSafeRemoveBelow(base, e.Name(), nil)
		}
	}
}

// copyIndexKeepingTime copies a git index WITH its modification time. git
// trusts an entry's recorded size and time unless the file is as new as the
// index itself: a copy dated now would hide an edit of the same size made in
// the second the index was written, and that edit would not be saved. written is that
// time, for a src that is a copy itself.
func copyIndexKeepingTime(src, dst string, written ...time.Time) error {
	from, err := openStrictBase(filepath.Dir(src))
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := openStrictBase(filepath.Dir(dst))
	if err != nil {
		return err
	}
	defer to.Close()
	info, err := copyStrictFile(from, filepath.Base(src), to, filepath.Base(dst))
	if err != nil {
		return err
	}
	at := append(written, info.ModTime())[0]
	return os.Chtimes(dst, at, at)
}

// showHiddenEdits clears, in the index copy, the two marks that make git report
// a tracked file as unchanged whatever is on disk (assume-unchanged and
// skip-worktree), so an edit behind one is saved too. A skip-worktree file that
// is not on disk keeps its mark: a sparse checkout left it out, nobody deleted
// it. Those are returned, because git would go on saying nothing of one that
// appears later. env is added to git's own, for a repository that the worktree's `.git`
// does not lead to.
func showHiddenEdits(ctx context.Context, worktree, index string, env ...string) (leftOut []string, err error) {
	const step = "reading the index"
	call := snapshotGitCall{dir: worktree, index: index, env: env}
	out, err := call.run(ctx, "ls-files", "-v", "-z")
	if err != nil {
		return nil, snapshotFailure(step, err)
	}
	var assumed, skipped strings.Builder
	for _, rec := range splitNul(out) {
		if len(rec) < 3 || rec[1] != ' ' {
			return nil, snapshotFailure(step, fmt.Errorf("git ls-files answered %q", rec))
		}
		tag, name := rec[0], rec[2:]
		lower := tag >= 'a' && tag <= 'z'
		if tag == 'S' || tag == 's' {
			there, err := isOnDisk(worktree, name)
			if err != nil {
				return nil, snapshotFailure(step, err)
			}
			if !there {
				leftOut = append(leftOut, name)
				continue
			}
			skipped.WriteString(name + "\x00")
		}
		if lower {
			assumed.WriteString(name + "\x00")
		}
	}
	for _, mark := range []struct{ clear, paths string }{
		{"--no-skip-worktree", skipped.String()},
		{"--no-assume-unchanged", assumed.String()},
	} {
		if mark.paths == "" {
			continue
		}
		call.stdin = mark.paths
		if _, err := call.run(ctx, "update-index", mark.clear, "-z", "--stdin"); err != nil {
			return nil, snapshotFailure(step, err)
		}
	}
	return leftOut, nil
}

// isOnDisk reports whether something stands at rel, a slash-separated path git
// gave, in the folder at root.
func isOnDisk(root, rel string) (bool, error) {
	_, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
	// ENOTDIR: a folder above it is a file now.
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	return err == nil, err
}

// measureUncommittedWork refuses what a snapshot cannot hold, and returns the
// size of the untracked and modified files and those of ignored together, and the links
// that git lists files behind: those are not the worktree's, and do not count.
func measureUncommittedWork(ctx context.Context, worktree, index string, ignored []string) (total int64, links []string, err error) {
	const step = "listing it"
	call := snapshotGitCall{dir: worktree, index: index}
	out, err := call.run(ctx, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return 0, nil, snapshotFailure(step, err)
	}
	behind := newLinksIn(worktree)
	files := behind.without(splitNul(out))
	for _, p := range files {
		if strings.HasSuffix(p, "/") {
			return 0, nil, nestedRepositoryError(worktree, p)
		}
	}
	if len(files) > maxSnapshotUntracked {
		return 0, nil, &snapshotRefusedError{code: keptCodeSnapshotTooLarge,
			detail: fmt.Sprintf("%s holds %d untracked files, more than the %d a snapshot takes", worktree, len(files), maxSnapshotUntracked)}
	}

	sub, _, err := changedSubmodule(ctx, worktree, index)
	if err != nil {
		return 0, nil, snapshotFailure(step, err)
	}
	if sub != "" {
		return 0, nil, nestedRepositoryError(worktree, sub)
	}
	changed, err := changedTrackedFiles(ctx, call)
	if err != nil {
		return 0, nil, snapshotFailure(step, err)
	}
	named := append([]string(nil), files...)
	for _, rec := range changed {
		fields := strings.SplitN(rec, " ", 9) // 1 XY sub mH mI mW hH hI path
		if len(fields) != 9 || fields[0] != "1" {
			return 0, nil, snapshotFailure(step, fmt.Errorf("git status answered %q", rec))
		}
		if fields[3] == gitlinkMode || fields[4] == gitlinkMode {
			return 0, nil, nestedRepositoryError(worktree, fields[8])
		}
		if behind.to(fields[8]) != "" {
			continue // a folder of the commit, where a link stands now
		}
		named = append(named, fields[8])
		if fields[5] != absentMode {
			files = append(files, fields[8])
		}
	}
	nested, err := folderWithItsOwnGit(worktree, foldersOf(named))
	if err != nil {
		return 0, nil, snapshotFailure(step, err)
	}
	if nested != "" {
		return 0, nil, nestedRepositoryError(worktree, nested)
	}

	for _, p := range append(files, ignored...) {
		info, err := os.Lstat(filepath.Join(worktree, filepath.FromSlash(p)))
		if errors.Is(err, fs.ErrNotExist) {
			continue // gone since git listed it; the check after the add decides
		}
		if err != nil {
			return 0, nil, snapshotFailure(step, err)
		}
		total += info.Size()
		if total > maxSnapshotBytes {
			return 0, nil, &snapshotRefusedError{code: keptCodeSnapshotTooLarge,
				detail: fmt.Sprintf("the untracked and modified files in %s are more than the %d MB a snapshot takes", worktree, maxSnapshotBytes>>20)}
		}
	}
	if n := len(behind.links); n > maxSnapshotLinks {
		return 0, nil, &snapshotRefusedError{code: keptCodeSnapshotTooLarge,
			detail: fmt.Sprintf("%s holds %d links to folders somewhere else that git does not ignore, more than the %d a snapshot leaves out", worktree, n, maxSnapshotLinks)}
	}
	return total, behind.links, nil
}

// changedTrackedFiles is the entries of `git status` for the tracked files that
// differ from HEAD, or only those among paths. porcelain=v2, because it carries
// each path's mode in HEAD, in the index and on disk. A submodule is one when it
// is at another commit, unless the settings hide that; what is in it is
// changedSubmodules' to say.
func changedTrackedFiles(ctx context.Context, call snapshotGitCall, paths ...string) ([]string, error) {
	args := []string{"--literal-pathspecs", "status", "--porcelain=v2", "-z", "--no-renames", "--untracked-files=no",
		"--ignore-submodules=dirty", "--"}
	out, err := call.run(ctx, append(args, paths...)...)
	if err != nil {
		return nil, err
	}
	var entries []string
	for _, rec := range splitNul(out) {
		if strings.HasPrefix(rec, "# ") { // a header: status.showStash adds one
			continue
		}
		fields := strings.SplitN(rec, " ", 9) // 1 XY sub mH mI mW hH hI path
		if len(fields) == 9 && strings.HasPrefix(fields[1], ".") && fields[4] == gitlinkMode {
			ignored, err := submoduleIgnored(ctx, call.dir, nil, fields[8])
			if err != nil {
				return nil, err
			}
			if ignored == "all" {
				continue
			}
		}
		entries = append(entries, rec)
	}
	return entries, nil
}

// foldersOf is every folder above one of paths, below the worktree's own.
func foldersOf(paths []string) []string {
	seen := map[string]bool{}
	var folders []string
	for _, p := range paths {
		for dir := path.Dir(p); dir != "." && !seen[dir]; dir = path.Dir(dir) {
			seen[dir] = true
			folders = append(folders, dir)
		}
	}
	return folders
}

// folderWithItsOwnGit is the first of folders that holds a `.git`, or "". git
// calls such a folder a repository only when it can read that `.git` and tracks
// no file in the folder; otherwise it lists the files one by one, or not at all
// when nobody changed them, and never mentions the `.git`, whose history would
// go unsaved.
func folderWithItsOwnGit(worktree string, folders []string) (string, error) {
	for _, dir := range folders {
		if there, err := isOnDisk(worktree, dir+"/.git"); err != nil {
			return "", err
		} else if there {
			return dir, nil
		}
	}
	return "", nil
}

func nestedRepositoryError(worktree, folder string) error {
	return &snapshotRefusedError{code: keptCodeNestedRepository,
		detail: fmt.Sprintf("%s in %s is a git repository of its own, whose history a snapshot cannot save", strings.TrimSuffix(folder, "/"), worktree)}
}

// snapshotCommitterPattern is the time at the end of a commit's `committer`
// line: seconds and a zone.
var snapshotCommitterPattern = regexp.MustCompile(` ([0-9]{1,12} [+-][0-9]{4})$`)

// snapshotHeadFacts is head's tree, and its committer date as git's date
// variables take it. A snapshot is dated by its HEAD, so the same content gives
// the same commit id on a retry; a commit with no readable date gives a fixed
// one.
func snapshotHeadFacts(ctx context.Context, mainRepo, head string) (tree, date string, err error) {
	out, err := snapshotGitCall{dir: mainRepo}.run(ctx, "cat-file", "commit", head)
	if err != nil {
		return "", "", err
	}
	date = "@0 +0000"
	headers, _, _ := strings.Cut(out, "\n\n")
	for _, line := range strings.Split(headers, "\n") {
		if t, ok := strings.CutPrefix(line, "tree "); ok && tree == "" {
			tree = t
		}
		if strings.HasPrefix(line, "committer ") {
			if m := snapshotCommitterPattern.FindStringSubmatch(line); m != nil {
				date = "@" + m[1]
			}
		}
	}
	if !gitShaPattern.MatchString(tree) {
		return "", "", fmt.Errorf("commit %s names no tree", head)
	}
	return tree, date, nil
}

// snapshotCommit makes a commit object and returns its id. It moves no ref.
func snapshotCommit(ctx context.Context, mainRepo, tree string, parents []string, message, date string) (string, error) {
	args := []string{"commit-tree", tree}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	args = append(args, "--no-gpg-sign", "-m", message)
	commit, err := snapshotGitCall{dir: mainRepo, env: []string{
		"GIT_AUTHOR_NAME=" + snapshotAuthorName, "GIT_AUTHOR_EMAIL=" + snapshotAuthorEmail, "GIT_AUTHOR_DATE=" + date,
		"GIT_COMMITTER_NAME=" + snapshotAuthorName, "GIT_COMMITTER_EMAIL=" + snapshotAuthorEmail, "GIT_COMMITTER_DATE=" + date,
	}}.value(ctx, args...)
	if err != nil {
		return "", err
	}
	if !gitShaPattern.MatchString(commit) {
		return "", fmt.Errorf("git commit-tree answered %q", commit)
	}
	return commit, nil
}

// worktreeTreeInto stages everything in worktree, and the files of ignored, into
// index, a COPY of its index and never the real one, and returns that tree. What is behind
// links stays out. A file that git cannot take is in it under another name; room is how
// many bytes those may have.
//
// Each of ignored goes in with `update-index --add`, not `add -f`: that reads a
// name as the name of a file, and fails on one in a nested repository, where `add -f`
// says nothing and leaves it out. One whose name git refuses it leaves out too, and
// exits 0: verify looks for each.
//
// The index is then dated back to just before the add. git trusts a recorded
// size and time (to the second) of a file older than the index, so a file
// rewritten at the same size in the second the add read it would pass every
// check that follows; of a file as new as the index, git compares the content.
func worktreeTreeInto(ctx context.Context, worktree, index string, ignored, links []string, room int64) (string, []savedFile, error) {
	call := snapshotGitCall{dir: worktree, index: index}
	before := time.Now().Add(-snapshotTimeGrain)
	// `git add` goes into every checked-out submodule that it is not told to leave out.
	// The commit each of those is at is put in by hand.
	submodules, err := recordedSubmodules(ctx, worktree, index)
	if err != nil {
		return "", nil, err
	}
	var checkedOut, leaveOut []string
	for _, sub := range submodules {
		there, err := isOnDisk(worktree, sub+"/.git")
		if err != nil {
			return "", nil, err
		}
		if there {
			checkedOut, leaveOut = append(checkedOut, sub), append(leaveOut, ":(exclude,literal)"+sub)
		}
	}
	for _, link := range links {
		leaveOut = append(leaveOut, ":(exclude,literal)"+link)
	}
	_, addErr := call.run(ctx, append([]string{"add", "-A", "--", "."}, leaveOut...)...)
	if addErr != nil {
		if err := call.addAllItCan(ctx, addErr, leaveOut); err != nil {
			return "", nil, err
		}
	}
	if err := addSubmoduleCommits(ctx, call, checkedOut); err != nil {
		return "", nil, err
	}
	var renamed []savedFile
	if addErr != nil {
		if renamed, err = call.saveUnderOtherNames(ctx, addErr, links, room); err != nil {
			return "", nil, err
		}
	}
	if len(ignored) > 0 {
		add := call
		add.stdin = strings.Join(ignored, "\x00") + "\x00"
		if _, err := add.run(ctx, "update-index", "--add", "-z", "--stdin"); err != nil {
			return "", nil, err
		}
	}
	tree, err := call.value(ctx, "write-tree") // may rewrite the index too
	if err != nil {
		return "", nil, err
	}
	return tree, renamed, os.Chtimes(index, before, before)
}

// addSubmoduleCommits puts the commit that each of submodules is at into the index of
// call, as `git add` would.
func addSubmoduleCommits(ctx context.Context, call snapshotGitCall, submodules []string) error {
	var entries strings.Builder
	for _, sub := range submodules {
		commit, err := wtRevParseWith(ctx, wtGitRead, filepath.Join(call.dir, filepath.FromSlash(sub)), "HEAD")
		if errors.Is(err, errForeignGitDir) {
			continue // what a stopped clone left, or verify finds it
		}
		if err != nil {
			return err
		}
		if commit != "" {
			fmt.Fprintf(&entries, "%s %s 0\t%s\x00", gitlinkMode, commit, sub)
		}
	}
	if entries.Len() == 0 {
		return nil
	}
	call.stdin = entries.String()
	_, err := call.run(ctx, "update-index", "-z", "--index-info")
	return err
}

// verify proves that the snapshot holds all of the worktree: its files are still
// what went into the index copy, none of them is in a repository of its own, and
// its admin record still is what W was made from. A change means somebody is
// working in it: busy `changing`.
func (s *worktreeSnapshot) verify(ctx context.Context, worktree string) error {
	const step = "checking what was saved"
	call := snapshotGitCall{dir: worktree, index: s.index}
	out, err := call.run(ctx, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=dirty")
	if err != nil {
		return snapshotFailure(step, err)
	}
	first, _, _ := strings.Cut(s.unsaved(worktree, out), "\x00")
	if first == "" {
		sub, foreign, err := changedSubmodule(ctx, worktree, s.index)
		if err != nil {
			return snapshotFailure(step, err)
		}
		if foreign {
			return nestedRepositoryError(worktree, sub)
		}
		if sub != "" {
			first = " M " + sub
		}
	}
	if first != "" {
		return &snapshotRefusedError{detail: fmt.Sprintf(
			"files in %s were changing while its uncommitted work was being saved (%q), so nothing was removed", worktree, first)}
	}
	// Every file, and not only the changed ones measureUncommittedWork looked
	// at: a repository made over committed files changes none of them.
	if out, err = call.run(ctx, "ls-files", "-z"); err != nil {
		return snapshotFailure(step, err)
	}
	names := map[string]bool{}
	for _, name := range splitNul(out) {
		names[strings.ToLower(name)] = true
	}
	for _, name := range s.ignored {
		if !names[strings.ToLower(name)] {
			return snapshotFailure(step, fmt.Errorf("git did not take %s", name))
		}
	}
	// Not the folders only an ignored file is in: a repository in there is ignored
	// itself, and goes with the folder like everything else git ignores.
	tracked := newLinksIn(worktree).without(splitNul(out))
	s.folders = foldersOf(slices.DeleteFunc(tracked, func(name string) bool { return slices.Contains(s.ignored, name) }))
	if err := s.checkUnseen(worktree, worktree); err != nil {
		return err
	}
	return s.checkRecord(ctx)
}

// checkUnseen proves what no status of the index copy shows, so it runs wherever
// that status does: no folder of W's files is a repository of its own, no file the
// index leaves out has appeared, and one saved under another name is as it was saved. worktree is the path the answer names,
// at is where its files are: in the trash, after the rename.
func (s *worktreeSnapshot) checkUnseen(worktree, at string) error {
	const step = "checking what was saved"
	nested, err := folderWithItsOwnGit(at, s.folders)
	if err != nil {
		return snapshotFailure(step, err)
	}
	if nested != "" {
		return nestedRepositoryError(worktree, nested)
	}
	for _, name := range s.leftOut {
		if there, err := isOnDisk(at, name); err != nil {
			return snapshotFailure(step, err)
		} else if there {
			return &snapshotRefusedError{detail: fmt.Sprintf(
				"%s appeared in %s while its uncommitted work was being saved, so nothing was removed", name, worktree)}
		}
	}
	changed, err := changedSinceSaved(at, s.renamed)
	if err != nil {
		return snapshotFailure(step, err)
	}
	if changed != "" {
		return &snapshotRefusedError{detail: fmt.Sprintf(
			"%s in %s was changed while its uncommitted work was being saved, so nothing was removed", changed, worktree)}
	}
	return nil
}

// checkRecord proves that the worktree's HEAD and its real index still hold what
// W was made from. A commit, or a file staged and then edited again, goes with
// the folder, and no file on disk shows it. It reads only the admin record, so
// it runs before the rename to trash and after it. Trees are compared, not the
// index file: any `git status` may rewrite that.
func (s *worktreeSnapshot) checkRecord(ctx context.Context) error {
	const step = "checking what was saved"
	head, err := snapshotGitCall{dir: s.mainRepo}.value(ctx, "--git-dir="+s.adminDir, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return snapshotFailure(step, err)
	}
	if head != s.head {
		return &snapshotRefusedError{detail: fmt.Sprintf(
			"the HEAD of the worktree moved from %s to %s while its uncommitted work was being saved, so nothing was removed", s.head, head)}
	}
	now := filepath.Join(s.tempDir, "index-now")
	if err := os.Remove(now); err != nil && !errors.Is(err, fs.ErrNotExist) { // the copy of an earlier check
		return snapshotFailure(step, err)
	}
	if err := copyIndexKeepingTime(filepath.Join(s.adminDir, "index"), now); err != nil {
		return snapshotFailure(step, err)
	}
	stagedTree, err := s.treeOfIndex(ctx, now)
	if err != nil {
		return snapshotFailure(step, err)
	}
	if stagedTree != s.stagedTree {
		return &snapshotRefusedError{detail: "something was staged in the worktree while its uncommitted work was being saved, so nothing was removed"}
	}
	return nil
}

// treeOfIndex is the tree of what index, a copy of the worktree's own, holds as
// staged.
func (s *worktreeSnapshot) treeOfIndex(ctx context.Context, index string) (string, error) {
	return snapshotGitCall{dir: s.mainRepo, index: index}.value(ctx, "--git-dir="+s.adminDir, "write-tree")
}

// unsavedStatusEntries keeps, from a `status --porcelain=v1 -z` read against a
// snapshot's index copy, the entries the snapshot does not hold: the second
// column compares the copy with the files on disk, so anything but a space
// there is a change since, `??` included. An entry that does not parse is kept
// too. "" means the snapshot holds everything. renamed are files that it holds under
// another name.
func unsavedStatusEntries(out string, renamed ...savedFile) string {
	recs := splitNul(out)
	var left strings.Builder
	for i := 0; i < len(recs); i++ {
		rec := recs[i]
		if (len(rec) < 4 || rec[2] != ' ' || rec[1] != ' ') && !isSaved(rec, renamed) {
			left.WriteString(rec + "\x00")
		}
		// A rename or copy is two records: the new path, then the old one.
		if len(rec) >= 2 && strings.ContainsAny(rec[:2], "RC") {
			i++
		}
	}
	return left.String()
}

// snapshotStatusRunner runs the statuses of the check after the rename against
// a snapshot's index copy, and returns only what the snapshot does not hold: a
// clean tree for that check.
func snapshotStatusRunner(s *worktreeSnapshot) wtGitRunner {
	return func(ctx context.Context, dir string, args ...string) (string, error) {
		out, err := snapshotGitCall{dir: dir, index: s.index}.run(ctx, args...)
		if err != nil {
			return "", err
		}
		return s.unsaved(dir, out), nil
	}
}

// unsaved is unsavedStatusEntries of a status of the worktree's files at dir, without what
// is behind the links that the snapshot leaves out.
func (s *worktreeSnapshot) unsaved(dir, out string) string {
	return withoutBehind(dir, s.links, unsavedStatusEntries(out, s.renamed...))
}

// withoutBehind is entries, one record each of a status of the files at dir, without those
// behind one of links. What is behind any other link stays: nobody was told of that one.
func withoutBehind(dir string, links []string, entries string) string {
	if len(links) == 0 {
		return entries
	}
	behind := newLinksIn(dir)
	var left strings.Builder
	for _, rec := range splitNul(entries) {
		if len(rec) > len(untrackedEntry) && slices.Contains(links, behind.to(rec[len(untrackedEntry):])) {
			continue
		}
		left.WriteString(rec + "\x00")
	}
	return left.String()
}

// describe reads what the answer says about W: the paths that differ from HEAD,
// and how many ignored files and folders it does not hold. It also refuses
// what only W shows: a repository the add recorded as a pointer. stagedIndex is
// the index copy the add did not touch.
func (s *worktreeSnapshot) describe(ctx context.Context, worktree, head, stagedIndex string) error {
	const step = "listing what was saved"
	out, err := snapshotGitCall{dir: s.mainRepo}.run(ctx,
		"diff", "--raw", "-z", "--no-renames", "--ignore-submodules=none", head, s.commit)
	if err != nil {
		return snapshotFailure(step, err)
	}
	recs := splitNul(out) // :<old mode> <new mode> <old id> <new id> <status>, then the path
	if len(recs)%2 != 0 {
		return snapshotFailure(step, errors.New("git diff answered an incomplete list"))
	}
	var movedSubmodules []string
	for i := 0; i < len(recs); i += 2 {
		modes := strings.Fields(strings.TrimPrefix(recs[i], ":"))
		if len(modes) != 5 {
			return snapshotFailure(step, fmt.Errorf("git diff answered %q", recs[i]))
		}
		if modes[1] == gitlinkMode {
			if modes[0] != gitlinkMode {
				// It appeared after measureUncommittedWork looked.
				return nestedRepositoryError(worktree, recs[i+1])
			}
			movedSubmodules = append(movedSubmodules, recs[i+1])
		}
		s.pathCount++
		if len(s.paths) < maxSnapshotPaths && utf8.RuneCountInString(recs[i+1]) <= maxSnapshotPathLength {
			s.paths = append(s.paths, recs[i+1])
		}
	}
	if len(movedSubmodules) > 0 {
		// A submodule at another commit than HEAD records, which
		// measureUncommittedWork did not refuse: either the repository's own
		// configuration hides it from status (it was proved pushed, as for a
		// clean tree), or it moved between that proof and the add, and its new
		// commit may be only in the record that goes with the folder. The same
		// status, on the index from before the add, shows the second.
		moved, err := changedTrackedFiles(ctx, snapshotGitCall{dir: worktree, index: stagedIndex}, movedSubmodules...)
		if err != nil {
			return snapshotFailure(step, err)
		}
		if len(moved) > 0 {
			return &snapshotRefusedError{detail: fmt.Sprintf(
				"a submodule of %s (%s) moved to another commit while its uncommitted work was being saved, so nothing was removed",
				worktree, strings.Join(movedSubmodules, ", "))}
		}
	}
	out, err = snapshotGitCall{dir: worktree, index: s.index}.run(ctx,
		"ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		return snapshotFailure(step, err)
	}
	s.ignoredDropped = min(len(splitNul(out)), maxIgnoredDropped)
	return nil
}

// ─── the ref ────────────────────────────────────────────────────────────────

// snapshotRefPrefixOf is the folder of wt's snapshot refs. It is built only
// from the validated path, never from a request.
func snapshotRefPrefixOf(wt resolvedWorktreePath) (string, error) {
	feature, repo := refComponentFromFolder(wt.FeatureFolder), refComponentFromFolder(wt.RepoFolder)
	prefix := snapshotRefRoot + feature + "/" + repo
	if !safeRefComponent(feature) || !safeRefComponent(repo) || !plainRefName(prefix) {
		return "", fmt.Errorf("%s/%s cannot be part of a git ref name", wt.FeatureFolder, wt.RepoFolder)
	}
	return prefix + "/", nil
}

// snapshotRef is one snapshot ref of a worktree path.
type snapshotRef struct {
	name   string
	commit string
	stamp  time.Time
}

// listSnapshotRefs returns the snapshot refs under prefix, newest first. A name
// whose last component is not a stamp is not one.
func listSnapshotRefs(ctx context.Context, mainRepo, prefix string) ([]snapshotRef, error) {
	out, err := snapshotGitCall{dir: mainRepo}.run(ctx, "for-each-ref", "--format=%(refname) %(objectname)", prefix)
	if err != nil {
		return nil, err
	}
	var refs []snapshotRef
	for _, line := range nonEmptyLines(out) {
		name, commit, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || !gitShaPattern.MatchString(commit) {
			return nil, fmt.Errorf("git for-each-ref answered %q", line)
		}
		stamp, perr := time.Parse(snapshotStampLayout, strings.TrimPrefix(name, prefix))
		if perr != nil {
			continue
		}
		refs = append(refs, snapshotRef{name: name, commit: commit, stamp: stamp})
	}
	sort.SliceStable(refs, func(i, j int) bool { return refs[i].stamp.After(refs[j].stamp) })
	return refs, nil
}

// createRef names W. Older refs of the same commit are replaced in the same
// transaction, so one content keeps one ref and a retry adds no second.
func (s *worktreeSnapshot) createRef(ctx context.Context) error {
	const step = "naming it"
	refs, err := listSnapshotRefs(ctx, s.mainRepo, s.refPrefix)
	if err != nil {
		return snapshotFailure(step, err)
	}
	taken := map[string]bool{}
	s.replaced = nil
	for _, r := range refs {
		taken[r.name] = true
		if r.commit == s.commit {
			s.replaced = append(s.replaced, r.name)
		}
	}
	stamp := time.Now().UTC()
	for taken[s.refPrefix+stamp.Format(snapshotStampLayout)] {
		stamp = stamp.Add(time.Millisecond)
	}
	s.ref = s.refPrefix + stamp.Format(snapshotStampLayout)
	if len(s.replaced) == 0 {
		_, err = snapshotGitCall{dir: s.mainRepo}.run(ctx, "update-ref", s.ref, s.commit, "")
	} else {
		err = s.updateRefs(ctx, []string{s.ref}, s.replaced)
	}
	if err != nil {
		// git may have made it before it was stopped.
		s.undoRef(ctx)
		return snapshotFailure(step, err)
	}
	worktreeSnapshotAfterRef(s.ref)
	return nil
}

// undoRef puts the refs back as createRef found them, after an attempt that did
// not remove the folder. On a context of its own: the command's may be what
// ended. Best effort: a ref left behind names work that is also still on disk,
// and the next attempt with the same content replaces it.
func (s *worktreeSnapshot) undoRef(ctx context.Context) {
	if s == nil || s.ref == "" {
		return
	}
	uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), snapshotUndoTimeout)
	defer cancel()
	var err error
	if len(s.replaced) == 0 {
		_, err = snapshotGitCall{dir: s.mainRepo}.run(uctx, "update-ref", "-d", s.ref, s.commit)
	} else {
		err = s.updateRefs(uctx, s.replaced, []string{s.ref})
	}
	if err != nil {
		logLocalOnly("[worktree-snapshot] the ref %s of a removal that did not happen was not deleted: %v", s.ref, err)
	}
	s.ref, s.replaced = "", nil
}

// updateRefs creates and deletes refs at W in one transaction: all of them, or
// none.
func (s *worktreeSnapshot) updateRefs(ctx context.Context, create, remove []string) error {
	var in strings.Builder
	for _, ref := range create {
		fmt.Fprintf(&in, "create %s %s\n", ref, s.commit)
	}
	for _, ref := range remove {
		fmt.Fprintf(&in, "delete %s %s\n", ref, s.commit)
	}
	_, err := snapshotGitCall{dir: s.mainRepo, stdin: in.String()}.run(ctx, "update-ref", "--stdin")
	return err
}

// ─── the folder is already gone ─────────────────────────────────────────────

// savedSnapshot is a snapshot an earlier attempt took, whose answer was lost.
type savedSnapshot struct {
	ref    string
	commit string
	staged bool
}

// claimedSince is the earliest time that this computer's clock can have shown when the
// server's was at claimedAt, in epoch milliseconds.
func claimedSince(claimedAt int64) time.Time {
	return time.UnixMilli(claimedAt).Add(-snapshotClaimSkew)
}

// findSavedSnapshot finds the snapshot the removal claimed at claimedAt (the
// server's clock, epoch milliseconds) already took of wt: the newest ref of
// this path stamped since then, less snapshotClaimSkew, whose first parent is
// one of heads. An older one belongs to an earlier removal and is never
// returned. With no head known the stamp alone decides, which is safe: only
// this claim's attempts write under this prefix after it, and one that fails
// takes its ref back. nil when there is none.
func findSavedSnapshot(ctx context.Context, mainRepo string, wt resolvedWorktreePath, claimedAt int64, heads []string) (*savedSnapshot, error) {
	if claimedAt <= 0 {
		return nil, nil
	}
	prefix, err := snapshotRefPrefixOf(wt)
	if err != nil {
		return nil, err
	}
	refs, err := listSnapshotRefs(ctx, mainRepo, prefix)
	if err != nil {
		return nil, err
	}
	since := claimedSince(claimedAt)
	for _, r := range refs {
		if r.stamp.Before(since) {
			break
		}
		out, err := snapshotGitCall{dir: mainRepo}.value(ctx, "rev-list", "--parents", "-n", "1", r.commit)
		if err != nil {
			return nil, err
		}
		ids := strings.Fields(out) // the commit, its first parent, its second
		if len(ids) < 2 {
			continue
		}
		if len(heads) > 0 && !containsString(heads, ids[1]) {
			continue
		}
		return &savedSnapshot{ref: r.name, commit: r.commit, staged: len(ids) > 2}, nil
	}
	return nil, nil
}

// recordHead is the commit an admin record's HEAD file names, and whether it is
// detached there. A HEAD on a branch is resolved in mainRepo, which holds the
// branch, and only when resolveBranch asks for it: no other removal needs the
// commit, and git must not be able to stop one. "" when the record has no HEAD,
// or it names no commit, as a branch whose ref file is broken does; an error
// when it cannot be read.
func recordHead(ctx context.Context, mainRepo, adminDir string, resolveBranch bool) (head string, detached bool, err error) {
	if adminRecordRefTableError(adminDir) != nil {
		return refTableHead(ctx, adminDir, resolveBranch)
	}
	text, err := readAdminRecordFile(adminDir, "HEAD")
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if ref, ok := strings.CutPrefix(text, "ref:"); ok {
		if !resolveBranch {
			return "", false, nil
		}
		head, err := wtRevParse(ctx, mainRepo, strings.TrimSpace(ref))
		if err != nil && !wtGitTimedOut(err) {
			logLocalOnly("[worktree-snapshot] the branch of the admin record %s names no commit: %v", adminDir, err)
			return "", false, nil
		}
		return head, false, err
	}
	if !gitShaPattern.MatchString(text) {
		return "", false, nil
	}
	return text, true, nil
}

// refTableHead is recordHead for a record with its refs in reftable: HEAD is among
// them, and the HEAD file names nothing.
func refTableHead(ctx context.Context, adminDir string, resolveBranch bool) (head string, detached bool, err error) {
	refs, err := refTableRefs(ctx, adminDir)
	for _, ref := range refs {
		if detached := ref.target == ""; ref.name == "HEAD" && (detached || resolveBranch) {
			return ref.commit, detached, nil
		}
	}
	return "", false, err
}

// splitNul splits git's `-z` output.
func splitNul(out string) []string {
	if out == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
}
