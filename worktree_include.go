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
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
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

// ignoringFiles is ignoringFiles of worktree_git.go, in the checkout.
func (c checkoutFiles) ignoringFiles(ctx context.Context, names []string) (map[string]string, error) {
	return ignoringFiles(names, func(stdin string, args ...string) (string, error) {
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
	rulesHold, err := turn.restoredStayIgnored(ctx, files)
	if err != nil {
		return err
	}
	seedAllowlistedFiles(ctx, mainRepo, wt, files, rulesHold, res)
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

// seedRulesCheck says, after the .gitignore rel was copied, why it must go out again.
type seedRulesCheck func(rel string) (reason string, err error)

// restoredStayIgnored is the check for the files that this making put back from saved
// work and that git ignores. A rule of a .gitignore that is copied beside them can take
// one out of what is ignored, and the next `git add -A` would commit it. nil when files,
// those to be copied, hold no such rules.
func (t *worktreeTurn) restoredStayIgnored(ctx context.Context, files []worktreeSeedFile) (seedRulesCheck, error) {
	if t.making == nil || !slices.ContainsFunc(files, func(f worktreeSeedFile) bool { return isGitignore(filepath.ToSlash(f.File)) }) {
		return nil, nil
	}
	here := filesOf(t.wt)
	before, err := here.ignoringFiles(ctx, t.making.restored)
	if err != nil {
		return nil, restoreReadFailure(t.wt, "which of the files that were put back git ignores could not be read", err)
	}
	ignored := slices.Sorted(maps.Keys(before))
	return func(rel string) (string, error) {
		now, err := here.ignoringFiles(ctx, ignored)
		if err != nil {
			return seedSkipIgnoreCheckFailed, fmt.Errorf("whether git still ignores the files that were put back, beside %s, could not be read: %s", rel, worktreeGitDetail(t.wt.Abs, err))
		}
		for _, name := range ignored {
			if _, still := now[name]; !still {
				return seedSkipNotIgnored, fmt.Errorf("with %s in the worktree git would no longer ignore %s, which was put back from the saved work", rel, name)
			}
		}
		return "", nil
	}, nil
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
// other ignored file does. An ignored file with the rules that ignore one of them comes
// with it, and when that cannot be saved the folder stays (rulesComeBack).
//
// An error means it is not known whether there is such work, so nothing may be
// removed: a snapshotRefusedError, or a git call that ran out of time.
func ignoredFilesToSave(ctx context.Context, mainRepo string, wt resolvedWorktreePath, req worktreeRemoveRequest) ([]string, error) {
	return ignoredFilesToSaveIn(ctx, mainRepo, filesOf(wt), wt, req)
}

// ignoredFilesToSaveIn is ignoredFilesToSave of the worktree wt whose files are at
// here: where it was, or where the rename to trash has moved them.
func ignoredFilesToSaveIn(ctx context.Context, mainRepo string, here checkoutFiles, wt resolvedWorktreePath, req worktreeRemoveRequest) ([]string, error) {
	save, err := declaredFilesToSave(ctx, mainRepo, here, wt, req, false)
	if err == nil {
		err = here.rulesComeBack(ctx, save)
	}
	if err != nil {
		return nil, err
	}
	return save, nil
}

const savingIgnoredStep = "listing the ignored files to save"

// rulesComeBack refuses a snapshot of save when git ignores one of these files by a rule
// that would be gone when they are put back: its file is ignored itself, and is not one
// of save. The restored file, which may be a secret, would then be an ordinary new one,
// for the next `git add -A` to commit.
func (c checkoutFiles) rulesComeBack(ctx context.Context, save []string) error {
	rules, err := c.ignoringFiles(ctx, save)
	if err != nil {
		return snapshotFailure(savingIgnoredStep, err)
	}
	saved, asked := map[string]bool{}, map[string]bool{}
	for _, name := range save {
		saved[pathIdentityKey(name)] = true
	}
	for _, name := range save {
		file := filepath.FromSlash(rules[name])
		absolute := filepath.IsAbs(file)
		if inside, ok := pathInside(c.dir, file); ok && absolute {
			file, _ = filepath.Rel(c.dir, inside)
		}
		key := pathIdentityKey(filepath.ToSlash(file))
		if !filepath.IsLocal(file) || asked[key] || saved[key] && !absolute {
			continue // git reads it from outside the checkout, or it comes back too
		}
		asked[key] = true
		// Saved or not, git does not find one by its full path once the folder has moved.
		code, why := keptCodeSnapshotFailed, "git's settings name it by its full path, so its rule no longer counts once this folder is moved"
		if !absolute {
			if code, why, err = c.goesWithFolder(ctx, filepath.ToSlash(file)); err != nil {
				return snapshotFailure(savingIgnoredStep, err)
			}
		}
		if code == "" {
			continue
		}
		return &snapshotRefusedError{code: code, detail: fmt.Sprintf(
			"%s is kept out of commits only by a rule in %s, and that file cannot be saved with it: %s. Put back alone, %s would be taken into the next commit, so nothing was removed. "+
				"Move the rule into a .gitignore that is committed, or keep a copy of %s somewhere else and delete it here",
			name, filepath.ToSlash(file), cmp.Or(why, "it could not be read"), name, name)}
	}
	return nil
}

// goesWithFolder is the code to keep the folder with when git ignores the file rel, which
// no snapshot holds, and why it holds none. No code: the file comes back with the folder.
func (c checkoutFiles) goesWithFolder(ctx context.Context, rel string) (code, why string, err error) {
	var info fs.FileInfo
	at := ""
	for _, name := range strings.Split(rel, "/") {
		at = path.Join(at, name)
		full := filepath.Join(c.dir, filepath.FromSlash(at))
		if info, err = os.Lstat(full); err != nil {
			return "", "", err
		}
		if isWorktreeLink(info, full) { // git answers for nothing behind it
			why = "it is a link, or behind one"
			break
		}
	}
	ignored, err := c.ignores(ctx, at)
	if err != nil && !saysPathIsInSubmodule(err) {
		return "", "", err
	}
	if !ignored {
		return "", "", nil
	}
	if why == "" && info.Size() > maxSeedFileBytes {
		return keptCodeSnapshotTooLarge, fmt.Sprintf("it is %d bytes, and a file of this kind is saved up to %d", info.Size(), maxSeedFileBytes), nil
	}
	return keptCodeSnapshotFailed, why, nil
}

// declaredFilesToSave is ignoredFilesToSaveIn without the check of their rules, and with
// alone also without the files that hold these.
func declaredFilesToSave(ctx context.Context, mainRepo string, here checkoutFiles, wt resolvedWorktreePath, req worktreeRemoveRequest, alone bool) ([]string, error) {
	const step = savingIgnoredStep
	var save []string
	seen := map[string]bool{}
	// saveRules adds the files with ignore rules for rel that git ignores themselves: the
	// .gitignore files above it, such as the `*` a tool writes into a folder of its own,
	// and a core.excludesFile inside the checkout. They are in no commit, and without
	// them a restore would bring rel back as a file git does not ignore.
	var excludes *excludesFile
	saveRule := func(name string) error {
		info, err := os.Lstat(filepath.Join(here.dir, filepath.FromSlash(name)))
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxSeedFileBytes ||
			slices.Contains(save, name) || refuseLinkedComponents(here.dir, name) != nil {
			return nil
		}
		ignored, err := here.ignores(ctx, name)
		if err != nil && !saysPathIsInSubmodule(err) {
			return snapshotFailure(step, err)
		}
		if ignored {
			seen[name] = true
			save = append(save, name)
		}
		return nil
	}
	saveRulesAbove := func(rel string) error {
		for dir := path.Dir(rel); ; dir = path.Dir(dir) {
			if err := saveRule(path.Join(dir, ".gitignore")); err != nil || dir == "." {
				return err
			}
		}
	}
	saveRules := func(rel string) error {
		if err := saveRulesAbove(rel); err != nil {
			return err
		}
		if excludes == nil {
			file, err := excludesFileIn(ctx, here.git, here.dir)
			if err != nil {
				return snapshotFailure(step, err)
			}
			excludes = &file
			// One by an absolute path is this folder's alone: a new folder has none of it.
			if file.in != "" && file.relative {
				if err := saveRule(file.in); err != nil {
					return err
				}
				return saveRulesAbove(file.in)
			}
		}
		return nil
	}
	consider := func(rel string, ignored bool) error {
		if seen[rel] || len(save) >= maxSeedFiles {
			return nil
		}
		seen[rel] = true
		if windowsReservesPath(rel) {
			// By such a name Windows itself finds a device, or nothing.
			_, _, err := here.read(rel, maxSeedFileBytes)
			var larger *strictTooLargeError
			var noFile *strictRefusal
			if errors.Is(err, fs.ErrNotExist) || errors.As(err, &larger) || errors.As(err, &noFile) {
				return nil
			}
		} else if info, err := os.Lstat(filepath.Join(here.dir, filepath.FromSlash(rel))); err != nil ||
			!info.Mode().IsRegular() || info.Size() > maxSeedFileBytes || refuseLinkedComponents(here.dir, rel) != nil {
			return nil
		}
		if !ignored {
			var err error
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
		if alone {
			return nil
		}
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

// declaredLook lists the declared files of the worktree at dir that nothing else has.
type declaredLook func(ctx context.Context, dir string) ([]string, error)

// declaredIn looks for the ignored files that the request declares and that are work: not
// the root checkout's copy and, in a worktree inside wt, not wt's own either. nil when it
// declares none.
func (req worktreeRemoveRequest) declaredIn(mainRepo string, wt resolvedWorktreePath) declaredLook {
	if len(req.IncludeFiles) == 0 && !req.UseWorktreeInclude {
		return nil
	}
	return func(ctx context.Context, dir string) ([]string, error) {
		there := checkoutFiles{base: wt.Root, dir: dir}
		files, err := declaredFilesToSave(ctx, mainRepo, there, wt, req, true)
		if err != nil || dir == wt.Abs {
			return files, err
		}
		return slices.DeleteFunc(files, func(rel string) bool {
			have, _, herr := there.read(rel, maxSeedFileBytes)
			outer, _, oerr := filesOf(wt).read(rel, maxSeedFileBytes)
			return herr == nil && oerr == nil && bytes.Equal(have, outer)
		}), nil
	}
}

// saysPathIsInSubmodule reports whether err, of a git call under LC_ALL=C, is
// check-ignore's refusal of a path inside a submodule. It answers for none of
// those, and the submodule's own proof decides.
func saysPathIsInSubmodule(err error) bool {
	var ge *wtGitError
	return errors.As(err, &ge) && !ge.TimedOut && strings.Contains(ge.Stderr, "is in submodule")
}
