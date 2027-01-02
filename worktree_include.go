// File: worktree_include.go
// -----------------------------------------------------------------------------
// The files git ignores that a worktree needs all the same, such as `.env`
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §4.3, D31; build plan card
// T6.2). Two sources name them: the owner's list, which the request carries, and
// `.worktreeinclude`, a file of gitignore patterns in the ROOT checkout, read as
// it is on disk there and never from a branch.
//
// They are used three times: a NEW worktree gets a copy of each
// (seedNewWorktree), a branch reset to a commit that does not ignore one takes
// it out first (worktree_reset_ignored.go), and the snapshot a removal takes
// saves the ones that are no longer the root's copy (ignoredFilesToSave).
//
// git is the only thing that interprets a pattern. What is listed are the files
// git ignores, with a folder it ignores as a whole printed once and never
// walked: that keeps a large `node_modules` free, and it means that a file in a
// folder ignored as a whole (`secrets/`) is not found through a pattern. The
// owner's list can name such a file.
//
// These files hold secrets. Their names are reported; their contents never
// reach a result, an error or a log line.
// -----------------------------------------------------------------------------

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	worktreeIncludeFile = ".worktreeinclude"

	maxWorktreeIncludeBytes = 64 << 10
	// How many files git ignores one by one are matched against the patterns: at
	// a creation, which a run waits for, and at a removal, where the files would
	// otherwise go unsaved.
	maxIncludeCandidates          = 2000
	maxIncludeCandidatesAtRemoval = 20_000
	// One git call's share of them. A Windows command line holds 32,767
	// characters in all.
	includeBatchPaths = 200
	includeBatchBytes = 16 << 10
	// worktreeIncludeBudget bounds the listing at a creation, well inside the
	// time an ensure has: a listing that is slow is skipped, never the worktree.
	worktreeIncludeBudget = 20 * time.Second

	// maxSeedSkips bounds seedSkipped. terminal-service stores the first 32.
	maxSeedSkips = 64
)

// Where a seeded file was named, and why one was not copied. terminal-service
// stores the words as data (T6.3).
const (
	seedSourceOwner           = "owner"
	seedSourceWorktreeInclude = "worktreeinclude"

	seedSkipNotIgnored            = "not_ignored_in_worktree"
	seedSkipIgnoreCheckFailed     = "ignore_check_failed"
	seedSkipAlreadyExists         = "already_exists"
	seedSkipNotInRoot             = "not_in_root"
	seedSkipLinkOrDirectory       = "link_or_directory"
	seedSkipTooLarge              = "too_large"
	seedSkipUnsafePath            = "unsafe_path"
	seedSkipReadFailed            = "read_failed"
	seedSkipWriteFailed           = "write_failed"
	seedSkipLimitReached          = "limit_reached"
	seedSkipIncludeFileUnreadable = "include_file_unreadable"
	seedSkipTooManyIgnoredFiles   = "too_many_ignored_files"
	seedSkipListingFailed         = "listing_failed"
)

// worktreeSeedFile is one file to seed, and the source that named it.
type worktreeSeedFile struct {
	File   string
	Source string
}

// worktreeSeedSkip is one file that was not copied. File is `.worktreeinclude`
// when that whole source was skipped.
type worktreeSeedSkip struct {
	File   string `json:"file"`
	Source string `json:"source"`
	Reason string `json:"reason"`
}

// worktreeIncludeGit runs the two listings of a creation, of a reset, and of the root
// checkout at a removal. A test seam.
var worktreeIncludeGit wtGitRunner = wtGitReadRaw

// worktreeIncludeError is why `.worktreeinclude` gave nothing: a seedSkip
// reason, and the cause.
type worktreeIncludeError struct {
	reason string
	err    error
}

func (e *worktreeIncludeError) Error() string { return e.err.Error() }
func (e *worktreeIncludeError) Unwrap() error { return e.err }

// errIncludeNotAPlainFile is a `.worktreeinclude` that is never read: a link, a
// folder, or a file over the limit.
var errIncludeNotAPlainFile = errors.New(worktreeIncludeFile + " in the root checkout is not a plain file of at most 64 KiB")

// readWorktreeIncludePatterns writes the patterns of mainRepo's
// `.worktreeinclude` to a file in a scratch folder of its own, which the caller
// removes, and returns that file's path: "" when there are none. git takes patterns
// from a file, and this one is what was checked here, without a byte-order mark or
// CRLF. wt is the worktree they are for.
func readWorktreeIncludePatterns(mainRepo string, wt resolvedWorktreePath) (string, error) {
	raw, _, err := checkoutFiles{base: mainRepo, dir: mainRepo}.read(worktreeIncludeFile, maxWorktreeIncludeBytes)
	var refusal *strictRefusal
	var large *strictTooLargeError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", nil
	case errors.As(err, &refusal), errors.As(err, &large):
		err = errIncludeNotAPlainFile
	}
	if err != nil {
		return "", &worktreeIncludeError{reason: seedSkipIncludeFileUnreadable, err: err}
	}
	var patterns strings.Builder
	text := strings.TrimPrefix(string(raw), "\ufeff")
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) != "" && !strings.HasPrefix(line, "#") {
			patterns.WriteString(line + "\n")
		}
	}
	if patterns.Len() == 0 {
		return "", nil
	}
	scratch, err := snapshotTempDir(wt)
	if err == nil {
		file := filepath.Join(scratch, "patterns")
		if err = writeFileBelow(scratch, file, []byte(patterns.String()), 0o600); err == nil {
			return file, nil
		}
		_, _ = linkSafeRemoveAll(scratch)
	}
	return "", &worktreeIncludeError{reason: seedSkipListingFailed, err: err}
}

// matchWorktreeInclude is the files in repoDir that git ignores and that a
// pattern in patternsFile matches, sorted. More than limit ignored files is an
// error: they are not matched in part.
func matchWorktreeInclude(ctx context.Context, git wtGitRunner, repoDir, patternsFile string, limit int) ([]string, error) {
	failed := func(reason string, err error) ([]string, error) {
		return nil, &worktreeIncludeError{reason: reason, err: err}
	}
	// --directory: a folder ignored as a whole is one entry, with a `/` at its
	// end. Not --no-empty-directory, which opens every such folder, one this user
	// may not read included, only to leave out what is dropped here anyway.
	out, err := git(ctx, repoDir, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		return failed(seedSkipListingFailed, err)
	}
	var candidates []string
	for _, name := range splitNul(out) {
		if strings.HasSuffix(name, "/") {
			continue
		}
		if candidates = append(candidates, name); len(candidates) > limit {
			return failed(seedSkipTooManyIgnoredFiles, fmt.Errorf("git ignores more than %d files one by one in %s", limit, repoDir))
		}
	}
	var matches []string
	for len(candidates) > 0 {
		n, size := 0, 0
		for n < len(candidates) && n < includeBatchPaths && (n == 0 || size+len(candidates[n]) < includeBatchBytes) {
			size += len(candidates[n]) + 3 // a space and two quotes
			n++
		}
		// --directory here too: for the name `.env` git also looks into a folder
		// `.env.d` and lists a repository in there, or follows a Windows junction
		// `.env.link` round and round.
		out, err := git(ctx, repoDir, append([]string{"--literal-pathspecs", "ls-files", "-z", "--others", "--ignored",
			"--directory", "--exclude-from=" + patternsFile, "--"}, candidates[:n]...)...)
		if err != nil {
			return failed(seedSkipListingFailed, err)
		}
		matched := map[string]bool{}
		for _, name := range splitNul(out) {
			matched[name] = true
		}
		for _, name := range candidates[:n] {
			if matched[name] || underMatchedFolder(name, matched) {
				matches = append(matches, name)
			}
		}
		candidates = candidates[n:]
	}
	slices.Sort(matches)
	return slices.Compact(matches), nil
}

// underMatchedFolder reports whether matched names a folder (`config/`) that
// name is in.
func underMatchedFolder(name string, matched map[string]bool) bool {
	for i, r := range name {
		if r == '/' && matched[name[:i+1]] {
			return true
		}
	}
	return false
}

// worktreeIncludeMatches is matchWorktreeInclude in repoDir with the patterns of
// the root checkout mainRepo, for the worktree wt.
func worktreeIncludeMatches(ctx context.Context, git wtGitRunner, mainRepo string, wt resolvedWorktreePath, repoDir string, limit int) ([]string, error) {
	patterns, err := readWorktreeIncludePatterns(mainRepo, wt)
	if err != nil || patterns == "" {
		return nil, err
	}
	defer func() { _, _ = linkSafeRemoveAll(filepath.Dir(patterns)) }()
	return matchWorktreeInclude(ctx, git, repoDir, patterns, limit)
}

// ─── what is in a file ──────────────────────────────────────────────────────

// checkoutFiles is where the files of a checkout are.
type checkoutFiles struct {
	// base is the trusted folder dir is in, or is: the worktrees root, or the root
	// checkout.
	base, dir string
	// gitDir is the admin record of a worktree that a removal has renamed, whose files
	// are in dir now. "" for a checkout where git knows it.
	gitDir string
}

func filesOf(wt resolvedWorktreePath) checkoutFiles { return checkoutFiles{base: wt.Root, dir: wt.Abs} }

// read reads the file rel, reached through no link. It takes a hard link, unlike
// readSeedFile: what it reads is compared, and goes nowhere else.
func (c checkoutFiles) read(rel string, limit int64) ([]byte, fs.FileInfo, error) {
	folder, name, err := openStrictParentOf(c.base, filepath.Join(c.dir, filepath.FromSlash(rel)))
	if err != nil {
		return nil, nil, err
	}
	defer folder.Close()
	return folder.readRegular(name, limit)
}

// git is a read-only git call in the checkout, a wtGitRunner.
func (c checkoutFiles) git(ctx context.Context, dir string, args ...string) (string, error) {
	return c.run(ctx, snapshotGitCall{dir: dir}, args...)
}

// ignores is wtPathIsIgnored in the checkout.
func (c checkoutFiles) ignores(ctx context.Context, rel string) (bool, error) {
	return pathIsIgnored(rel, func(stdin string, args ...string) (string, error) {
		return c.run(ctx, snapshotGitCall{dir: c.dir, stdin: stdin}, args...)
	})
}

func (c checkoutFiles) run(ctx context.Context, call snapshotGitCall, args ...string) (string, error) {
	if c.gitDir != "" {
		args = append([]string{"--git-dir=" + c.gitDir, "--work-tree=" + c.dir}, args...)
	}
	return call.run(ctx, args...)
}

// blobID is the id git would store content under as the file rel of the checkout,
// with that checkout's own filters and line endings applied. git is given the bytes
// that were read, because it would follow a link at the path.
func (c checkoutFiles) blobID(ctx context.Context, rel string, content []byte) (string, error) {
	id, err := c.run(ctx, snapshotGitCall{dir: c.dir, stdin: string(content)}, "hash-object", "--path="+rel, "--stdin")
	return strings.TrimSpace(id), err
}

// sameBlob reports whether git would store have, the file rel of the checkout at here,
// and want, that file of the root checkout, as one blob: the same bytes, which needs no
// git, or only other line endings.
func sameBlob(ctx context.Context, mainRepo string, here checkoutFiles, rel string, have, want []byte) (bool, error) {
	if bytes.Equal(have, want) {
		return true, nil
	}
	ours, err := here.blobID(ctx, rel, have)
	if err != nil {
		return false, err
	}
	roots, err := checkoutFiles{base: mainRepo, dir: mainRepo}.blobID(ctx, rel, want)
	return ours == roots, err
}

// isRootCopy reports whether the root checkout has have, the content of the file rel of
// the checkout at here (sameBlob). An error is only ever a git call that ran out of
// time: a file that cannot be read or hashed is not the same.
func isRootCopy(ctx context.Context, mainRepo string, here checkoutFiles, rel string, have []byte) (bool, error) {
	want, _, err := checkoutFiles{base: mainRepo, dir: mainRepo}.read(rel, 2*maxSeedFileBytes)
	if err != nil {
		return false, nil
	}
	same, err := sameBlob(ctx, mainRepo, here, rel, have, want)
	if err != nil {
		return false, wtTimeoutOnly(err)
	}
	return same, nil
}

// ─── a new worktree ─────────────────────────────────────────────────────────

// seedNewWorktree copies the files both sources name into wt, which this ensure's
// turn has just created. What was not copied is in res, with the reason, and fails
// nothing. An error means that the turn could not note the files: before they are
// written (willPutInto), and then none is, or after (didPutInto).
func seedNewWorktree(ctx context.Context, mainRepo string, wt resolvedWorktreePath, req worktreeEnsureRequest, turn *worktreeTurn, res *worktreeEnsureResult) error {
	var files []worktreeSeedFile
	seen := map[string]bool{}
	add := func(source string, names []string) {
		for _, name := range names {
			if rel, err := seedPathOf(name); err == nil {
				name = rel
			}
			if !seen[name] {
				seen[name] = true
				files = append(files, worktreeSeedFile{File: name, Source: source})
			}
		}
	}
	add(seedSourceOwner, req.CopyUntracked)
	if req.UseWorktreeInclude {
		lctx, cancel := context.WithTimeout(ctx, worktreeIncludeBudget)
		matches, err := worktreeIncludeMatches(lctx, worktreeIncludeGit, mainRepo, wt, mainRepo, maxIncludeCandidates)
		cancel()
		if err != nil {
			reason := seedSkipListingFailed
			var ie *worktreeIncludeError
			if errors.As(err, &ie) {
				reason = ie.reason
			}
			res.skipSeed(worktreeSeedFile{File: worktreeIncludeFile, Source: seedSourceWorktreeInclude}, reason,
				"the files "+worktreeIncludeFile+" names: "+worktreeGitDetail(mainRepo, err))
		}
		add(seedSourceWorktreeInclude, matches)
	}
	rest := files[min(len(files), maxSeedFiles):]
	files = files[:len(files)-len(rest)]
	var paths []string
	for _, f := range files {
		if _, err := seedPathOf(f.File); err == nil {
			paths = append(paths, f.File)
		}
	}
	if err := turn.willPutInto(paths); err != nil {
		return err
	}
	seedAllowlistedFiles(ctx, mainRepo, wt, files, res)
	if err := turn.didPutInto(paths, res.SeededNow); err != nil {
		return err
	}
	for _, f := range rest {
		res.skipSeed(f, seedSkipLimitReached, "")
	}
	if len(rest) > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("not seeded: %d more files, past the limit of %d", len(rest), maxSeedFiles))
	}
	return nil
}

// skipSeed records a file that was not copied, and adds detail, when there is
// one, to the notes.
func (res *worktreeEnsureResult) skipSeed(f worktreeSeedFile, reason, detail string) {
	if len(res.SeedSkipped) < maxSeedSkips {
		res.SeedSkipped = append(res.SeedSkipped, worktreeSeedSkip{File: f.File, Source: f.Source, Reason: reason})
	}
	if detail != "" {
		res.Notes = append(res.Notes, "not seeded: "+detail)
	}
}

// seedPathOf is file as a slash-separated path inside a checkout, or an error.
// Nothing in it is a pattern: a file may be named `[id].env` or `:(glob)x`, so
// every git call it reaches must read it as a plain name. Not even a space is
// trimmed: git lists names as they are.
func seedPathOf(file string) (string, error) {
	refused := func(why string) (string, error) {
		return "", policyRefusal(ruleSeedFileUnsafe, fmt.Sprintf("%q %s", file, why))
	}
	slashed := filepath.ToSlash(file)
	// On Windows this also refuses a drive, a stream (`a:b`) and a device (`nul`).
	if !filepath.IsLocal(filepath.FromSlash(slashed)) {
		return refused("is not a path inside the checkout")
	}
	segments := strings.FieldsFunc(slashed, func(r rune) bool { return r == '/' })
	for _, seg := range segments {
		if strings.Trim(seg, ".") == "" {
			return refused("names a directory, not a file")
		}
		if strings.EqualFold(seg, ".git") {
			return refused("is inside a git directory")
		}
	}
	return strings.Join(segments, "/"), nil
}

// ─── a removal's snapshot ───────────────────────────────────────────────────

// ignoredFilesToSave is the files git ignores in wt that its snapshot saves:
// those the request or the root's `.worktreeinclude` names, when they are not
// the root checkout's copy. At most maxSeedFiles, each at most
// maxSeedFileBytes; whatever is past those bounds goes with the folder, as every
// other ignored file does. An ignored .gitignore above one of them comes with it.
//
// An error means it is not known whether there is such work, so nothing may be
// removed: a snapshotRefusedError, or a git call that ran out of time.
func ignoredFilesToSave(ctx context.Context, mainRepo string, wt resolvedWorktreePath, req worktreeRemoveRequest) ([]string, error) {
	return ignoredFilesToSaveIn(ctx, mainRepo, filesOf(wt), wt, req)
}

// ignoredFilesToSaveIn is ignoredFilesToSave of the worktree wt whose files are at
// here: where it was, or where the rename to trash has moved them.
func ignoredFilesToSaveIn(ctx context.Context, mainRepo string, here checkoutFiles, wt resolvedWorktreePath, req worktreeRemoveRequest) ([]string, error) {
	const step = "listing the ignored files to save"
	var save []string
	seen := map[string]bool{}
	// saveRules adds the .gitignore files above rel that git ignores themselves,
	// such as the `*` a tool writes into a folder of its own. They are in no commit,
	// and without them a restore would bring rel back as a file git does not ignore.
	saveRules := func(rel string) error {
		for dir := path.Dir(rel); ; dir = path.Dir(dir) {
			name := path.Join(dir, ".gitignore")
			info, err := os.Lstat(filepath.Join(here.dir, filepath.FromSlash(name)))
			if err == nil && info.Mode().IsRegular() && info.Size() <= maxSeedFileBytes && !slices.Contains(save, name) {
				ignored, err := here.ignores(ctx, name)
				if err != nil {
					return snapshotFailure(step, err)
				}
				if ignored {
					seen[name] = true
					save = append(save, name)
				}
			}
			if dir == "." {
				return nil
			}
		}
	}
	consider := func(rel string, ignored bool) error {
		if seen[rel] || len(save) >= maxSeedFiles {
			return nil
		}
		seen[rel] = true
		info, err := os.Lstat(filepath.Join(here.dir, filepath.FromSlash(rel)))
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxSeedFileBytes || refuseLinkedComponents(here.dir, rel) != nil {
			return nil
		}
		if !ignored {
			ignored, err = here.ignores(ctx, rel)
			if err != nil && !saysPathIsInSubmodule(err) {
				return snapshotFailure(step, err)
			}
			if !ignored {
				return nil
			}
		}
		// One that cannot be read goes to the snapshot too, which says so.
		have, _, err := here.read(rel, maxSeedFileBytes)
		same := false
		if err == nil {
			if same, err = isRootCopy(ctx, mainRepo, here, rel, have); err != nil {
				return snapshotFailure(step, err)
			}
		}
		if same {
			return nil
		}
		save = append(save, rel)
		return saveRules(rel)
	}

	for _, name := range req.IncludeFiles {
		rel, err := seedPathOf(name)
		if err != nil {
			continue
		}
		if err := consider(rel, false); err != nil {
			return nil, err
		}
	}
	if !req.UseWorktreeInclude {
		return save, nil
	}
	// In the root checkout too, as a branch reset does (exposedFiles.declared): a folder
	// that holds a tracked file there, and none here, is listed here as a folder alone.
	// A folder of the root's that git may not open keeps no worktree.
	for _, in := range []struct {
		dir   string
		git   wtGitRunner
		limit int
	}{{here.dir, here.git, maxIncludeCandidatesAtRemoval}, {mainRepo, worktreeIncludeGit, maxIncludeCandidates}} {
		matches, err := worktreeIncludeMatches(ctx, in.git, mainRepo, wt, in.dir, in.limit)
		var ie *worktreeIncludeError
		switch {
		case err == nil:
		case errors.Is(err, errIncludeNotAPlainFile):
			// It names nothing, here as at the creation.
			logLocalOnly("[worktree-snapshot] %s: %v", mainRepo, err)
			return save, nil
		case errors.As(err, &ie) && ie.reason == seedSkipTooManyIgnoredFiles:
			if in.dir == mainRepo {
				return save, nil // and a creation copies none of them
			}
			return nil, &snapshotRefusedError{code: keptCodeSnapshotTooLarge,
				detail: fmt.Sprintf("%v, so which of them %s names was not read", err, worktreeIncludeFile)}
		default:
			return nil, snapshotFailure(step, err)
		}
		for _, rel := range matches {
			if err := consider(rel, in.dir == here.dir); err != nil {
				return nil, err
			}
		}
	}
	return save, nil
}

// saysPathIsInSubmodule reports whether err, of a git call under LC_ALL=C, is
// check-ignore's refusal of a path inside a submodule. It answers for none of
// those, and the submodule's own proof decides.
func saysPathIsInSubmodule(err error) bool {
	var ge *wtGitError
	return errors.As(err, &ge) && !ge.TimedOut && strings.Contains(ge.Stderr, "is in submodule")
}
