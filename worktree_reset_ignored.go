// File: worktree_reset_ignored.go
// -----------------------------------------------------------------------------
// The ignored files of a worktree whose branch is being reset
// (worktree_branch_reset.go), such as the `.env` its creation copied there
// (worktree_include.go).
//
// The old commit can ignore a file that the target does not, and after the move
// that file is an ordinary untracked one, which a coding agent's `git add -A`
// commits. So before anything moves, git is asked which of the files the owner
// declared the target would not ignore. One that is still the root checkout's
// copy is taken out of the worktree right before the move, and put back when the
// branch did not move. Any other refuses the reset: nobody else has it.
//
// It is taken out by deleting it, with its bytes kept in memory, and not by
// moving it: the root checkout has the content, and an app that is killed in
// between leaves no second copy of a secret anywhere.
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
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
)

// maxGitignoreBytes is far more than a .gitignore ever holds.
const maxGitignoreBytes = 16 << 20

// resetIgnoreCheckGit runs the check-ignore against the target. A test seam.
var resetIgnoreCheckGit = wtRunGitFull

// exposedFile is a declared file the target does not ignore and the root checkout
// has.
type exposedFile struct {
	worktreeSeedFile
	body []byte
	info fs.FileInfo // as it was when it was taken out
	out  bool        // it is out of the worktree
}

// exposedFiles are those of one reset.
type exposedFiles struct {
	mainRepo string
	wt       resolvedWorktreePath
	target   worktreeResetTarget
	files    []*exposedFile
}

// planExposedFiles finds the files the reset of wt from head to target has to take
// out, and refuses it for one that is not the root checkout's copy. It changes
// nothing in the worktree. Call it once the tree is known to be clean and nothing
// stands where the target has a file: what is left is not tracked by either commit.
func planExposedFiles(ctx context.Context, mainRepo string, wt resolvedWorktreePath, req worktreeEnsureRequest,
	head string, target worktreeResetTarget) (*exposedFiles, error) {
	p := &exposedFiles{mainRepo: mainRepo, wt: wt, target: target}
	if len(req.CopyUntracked) == 0 && !req.UseWorktreeInclude {
		return p, nil
	}
	changed, err := changedGitignores(ctx, wt.Abs, head, target.Sha)
	if err != nil || len(changed) == 0 {
		return p, p.unread(err)
	}
	declared, err := p.declared(ctx, req)
	if err != nil || len(declared) == 0 {
		return p, err
	}
	names := make([]string, 0, len(declared))
	for _, f := range declared {
		names = append(names, f.File)
	}
	ignoredThere, err := ignoredByCommit(ctx, mainRepo, wt, target.Sha, changed, names)
	if err != nil {
		return p, p.unread(err)
	}
	var onlyHere []string
	for _, f := range declared {
		if ignoredThere[f.File] {
			continue
		}
		// A tracked file is not ignored now either, and goes with its commit.
		ignored, err := wtPathIsIgnoredWith(ctx, filesOf(wt).git, wt.Abs, f.File)
		if err != nil && !saysPathIsInSubmodule(err) {
			return p, p.unread(err)
		}
		if !ignored {
			continue
		}
		file := &exposedFile{worktreeSeedFile: f}
		same, err := p.readRootCopy(ctx, file)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case wtGitTimedOut(err):
			return p, p.unread(err)
		case err != nil:
			onlyHere = append(onlyHere, f.File+" ("+p.why(err)+")")
		case !same:
			onlyHere = append(onlyHere, f.File)
		default:
			p.files = append(p.files, file)
		}
	}
	if len(onlyHere) > 0 {
		return p, policyRefusal(ruleResetBlockedDirty, fmt.Sprintf(
			"%s does not ignore files that are ignored here and are not the root checkout's copy, so a commit could take them: %s",
			target.Ref, sampleOf(onlyHere)))
	}
	return p, nil
}

// unread is the error, tried again, of a question git or the disk did not answer.
func (p *exposedFiles) unread(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("the branch was not reset, because whether %s ignores the files declared for this worktree could not be read: %s",
		p.target.Ref, p.why(err))
}

// why is err without a command line or a path of this computer.
func (p *exposedFiles) why(err error) string {
	var ge *wtGitError
	if errors.As(err, &ge) {
		return worktreeGitDetail(p.mainRepo, err)
	}
	return withoutPaths(err)
}

// changedGitignores is the .gitignore files that differ between two commits. When
// none does, the move changes nothing about what is ignored.
func changedGitignores(ctx context.Context, worktree, from, to string) ([]string, error) {
	out, err := wtGitReadRaw(ctx, worktree, "diff-tree", "-r", "-z", "--name-only", "--no-renames", from, to)
	return slices.DeleteFunc(splitNul(out), func(name string) bool { return !isGitignore(name) }), err
}

func isGitignore(name string) bool { return strings.EqualFold(path.Base(name), ".gitignore") }

// declared is the files of the worktree that the request or the root checkout's
// `.worktreeinclude` names. Patterns are matched in both checkouts: git lists a
// file one by one only in a folder that holds a tracked one, which the folder may
// do in the root checkout alone.
func (p *exposedFiles) declared(ctx context.Context, req worktreeEnsureRequest) ([]worktreeSeedFile, error) {
	var files []worktreeSeedFile
	seen := map[string]bool{}
	add := func(source, rel string) error {
		full := filepath.Join(p.wt.Abs, filepath.FromSlash(rel))
		if seen[pathIdentityKey(full)] {
			return nil
		}
		seen[pathIdentityKey(full)] = true
		info, err := os.Lstat(full)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || noFileCanHaveName(err) {
			return nil
		}
		if err != nil {
			return p.unread(err)
		}
		// Only a file or a link can be committed under this name, and what is behind
		// a linked folder is not in the worktree.
		if !info.Mode().IsRegular() && !isWorktreeLink(info, full) || refuseLinkedComponents(p.wt.Abs, path.Dir(rel)) != nil {
			return nil
		}
		files = append(files, worktreeSeedFile{File: rel, Source: source})
		return nil
	}
	for _, name := range req.CopyUntracked {
		if rel, err := seedPathOf(name); err == nil {
			if err := add(seedSourceOwner, rel); err != nil {
				return nil, err
			}
		}
	}
	if !req.UseWorktreeInclude {
		return files, nil
	}
	for _, in := range []struct {
		dir   string
		limit int
	}{{p.wt.Abs, maxIncludeCandidatesAtRemoval}, {p.mainRepo, maxIncludeCandidates}} {
		matches, err := worktreeIncludeMatches(ctx, worktreeIncludeGit, p.mainRepo, p.wt, in.dir, in.limit)
		var ie *worktreeIncludeError
		switch {
		case err == nil:
		case errors.Is(err, errIncludeNotAPlainFile):
			return files, nil // it names nothing, here as at the creation
		case errors.As(err, &ie) && ie.reason == seedSkipTooManyIgnoredFiles:
			if in.dir == p.mainRepo {
				return files, nil // and a creation copies none of them
			}
			return nil, policyRefusal(ruleResetBlockedDirty, fmt.Sprintf(
				"git ignores more than %d files one by one, so which of them %s names, and %s does not ignore, was not read",
				maxIncludeCandidatesAtRemoval, worktreeIncludeFile, p.target.Ref))
		default:
			return nil, p.unread(err)
		}
		for _, rel := range matches {
			if err := add(seedSourceWorktreeInclude, rel); err != nil {
				return nil, err
			}
		}
	}
	return files, nil
}

// noFileCanHaveName reports whether err says that the file system takes no such name,
// which the owner's list may hold: a pattern on Windows, or one that is too long.
func noFileCanHaveName(err error) bool {
	if runtime.GOOS == "windows" {
		const invalidName, nameTooLong = syscall.Errno(123), syscall.Errno(206)
		return errors.Is(err, invalidName) || errors.Is(err, nameTooLong)
	}
	return errors.Is(err, syscall.ENAMETOOLONG)
}

// ignoredByCommit is which of names (slash-separated files) git would ignore in the
// worktree at wt if commit were checked out there. git answers it, from a folder of
// this app's own that holds only the .gitignore files there would be on the way to
// names, with the worktree's own git directory, so that its info/exclude and
// core.excludesFile count. changed is changedGitignores from HEAD to commit.
func ignoredByCommit(ctx context.Context, mainRepo string, wt resolvedWorktreePath, commit string, changed, names []string) (map[string]bool, error) {
	gitDir := worktreeRecordOf(mainRepo, wt.Abs)
	if gitDir == "" {
		return nil, errors.New("the worktree's git directory could not be read")
	}
	scratch, err := snapshotTempDir(wt)
	if err != nil {
		return nil, err
	}
	defer func() { _, _ = linkSafeRemoveAll(scratch) }()

	// Without case, and written as the commit spells them: whether `Config/` is
	// `config/` is then up to the file system, as it is in the worktree.
	onTheWay := map[string]string{".": "."} // lower case to a name's own spelling
	var stdin strings.Builder
	for _, name := range names {
		stdin.WriteString("./" + name + "\x00") // as wtPathIsIgnored
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			onTheWay[strings.ToLower(dir)] = dir
		}
	}
	out, err := wtGitReadRaw(ctx, wt.Abs, "ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return nil, err
	}
	put := func(name string, rules []byte) error {
		folder, err := makeDirsWithin(scratch, filepath.Join(scratch, filepath.FromSlash(path.Dir(name))), 0o700)
		if err != nil {
			return err
		}
		defer folder.Close()
		return folder.replaceFile(path.Base(name), rules, 0o600) // two may differ in case alone
	}
	tracked := map[string]bool{} // by either commit, in lower case
	for _, name := range changed {
		tracked[strings.ToLower(name)] = true
	}
	for _, entry := range splitNul(out) {
		meta, name, _ := strings.Cut(entry, "\t") // <mode> <type> <id>
		if !isGitignore(name) || onTheWay[strings.ToLower(path.Dir(name))] == "" {
			continue
		}
		tracked[strings.ToLower(name)] = true
		// git follows no link for a .gitignore.
		fields := strings.Fields(meta)
		if len(fields) != 3 || !regularFileMode(fields[0]) {
			continue
		}
		rules, err := wtGitReadRaw(ctx, wt.Abs, "cat-file", "blob", fields[2])
		if err != nil {
			return nil, err
		}
		if err := put(name, []byte(rules)); err != nil {
			return nil, err
		}
	}
	// One that neither commit tracks, such as the `*` a tool writes into a folder of
	// its own, stays where it is and still counts.
	for _, dir := range onTheWay {
		name := path.Join(dir, ".gitignore")
		if tracked[strings.ToLower(name)] {
			continue
		}
		rules, _, err := filesOf(wt).read(name, maxGitignoreBytes)
		var refusal *strictRefusal
		if errors.Is(err, fs.ErrNotExist) || errors.As(err, &refusal) { // git follows no link for it
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := put(name, rules); err != nil {
			return nil, err
		}
	}

	out, _, err = resetIgnoreCheckGit(ctx, scratch, wtGitTimeout, wtReadOnlyGitEnv, stdin.String(),
		"-c", "core.longpaths=true", "--git-dir="+gitDir, "--work-tree="+scratch, "check-ignore", "--no-index", "-v", "-z", "--stdin")
	var exit *exec.ExitError
	if err != nil && (wtGitTimedOut(err) || !errors.As(err, &exit) || exit.ExitCode() != 1) { // 1: no rule matches any
		return nil, err
	}
	ignored := map[string]bool{}
	fields := splitNul(out) // file, line, pattern, name
	if len(fields)%4 != 0 {
		return nil, errors.New("git check-ignore answered an incomplete list")
	}
	for rule := range slices.Chunk(fields, 4) {
		ignored[strings.TrimPrefix(rule[3], "./")] = !strings.HasPrefix(rule[2], "!")
	}
	return ignored, nil
}

// readRootCopy reports whether f is a plain file with the root checkout's content,
// and keeps that content.
func (p *exposedFiles) readRootCopy(ctx context.Context, f *exposedFile) (bool, error) {
	folder, name, err := openStrictParentOf(p.wt.Root, p.pathOf(f))
	if err != nil {
		return false, notPlain(err)
	}
	defer folder.Close()
	return p.readRootCopyIn(ctx, folder, name, f)
}

// readRootCopyIn is readRootCopy of f, which is called name in folder.
func (p *exposedFiles) readRootCopyIn(ctx context.Context, folder *strictDir, name string, f *exposedFile) (bool, error) {
	body, info, err := folder.readRegular(name, 2*maxSeedFileBytes) // as isRootCopy bounds the root's
	if err != nil {
		return false, notPlain(err)
	}
	f.info, f.body = info, body
	return isRootCopy(ctx, p.mainRepo, filesOf(p.wt), f.File, body)
}

// notPlain is err, or nil when it says that there is no plain file of the size these
// have: such a one is not the root's copy, and nothing went wrong.
func notPlain(err error) error {
	var refusal *strictRefusal
	var large *strictTooLargeError
	if errors.As(err, &refusal) || errors.As(err, &large) {
		return nil
	}
	return err
}

func (p *exposedFiles) pathOf(f *exposedFile) string {
	return filepath.Join(p.wt.Abs, filepath.FromSlash(f.File))
}

// takeOut deletes the files from the worktree, each looked at once more. After an
// error the caller puts back those that are out.
func (p *exposedFiles) takeOut(ctx context.Context) error {
	for _, f := range p.files {
		if err := p.takeOutOne(ctx, f); err != nil {
			return err
		}
	}
	return nil
}

func (p *exposedFiles) takeOutOne(ctx context.Context, f *exposedFile) error {
	planned, same := f.body, false
	// Read and deleted in one folder that stays open, so that it is the same file.
	folder, name, err := openStrictParentOf(p.wt.Root, p.pathOf(f))
	if err == nil {
		defer folder.Close()
		same, err = p.readRootCopyIn(ctx, folder, name, f)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if wtGitTimedOut(err) {
		return p.unread(err)
	}
	if err == nil && (!same || !bytes.Equal(planned, f.body)) {
		return policyRefusal(ruleResetBlockedDirty, fmt.Sprintf("%s does not ignore %s, which changed while the reset was prepared", p.target.Ref, f.File))
	}
	if err == nil {
		err = folder.remove(name)
	}
	if err != nil {
		return policyRefusal(ruleResetBlockedDirty, fmt.Sprintf("%s does not ignore %s, which could not be taken out of the worktree: %s",
			p.target.Ref, f.File, p.why(err)))
	}
	f.out = true
	return nil
}

// putBack undoes takeOut when the branch did not move. A reset that stopped half
// way can have written the target's .gitignore already, so a file goes back only
// where git ignores it.
func (p *exposedFiles) putBack(ctx context.Context) error {
	var left []string
	for _, f := range p.files {
		if !f.out {
			continue
		}
		ignored, err := wtPathIsIgnored(ctx, p.wt.Abs, f.File)
		if err == nil && !ignored {
			err = errors.New("git does not ignore it there any more")
		}
		if err == nil {
			err = p.write(f)
		}
		if err != nil {
			left = append(left, f.File+" ("+p.why(err)+")")
			continue
		}
		f.out = false
	}
	if len(left) > 0 {
		return errors.New("not put back in the worktree: " + sampleOf(left))
	}
	return nil
}

// write puts f back with the mode and the time it had.
func (p *exposedFiles) write(f *exposedFile) error {
	folder, err := makeDirsWithin(p.wt.Root, filepath.Dir(p.pathOf(f)), 0o755)
	if err != nil {
		return err
	}
	defer folder.Close()
	name := path.Base(f.File)
	file, err := folder.createFile(name, f.info.Mode())
	if err != nil {
		return err
	}
	_, werr := file.Write(f.body)
	_ = file.Chmod(f.info.Mode().Perm()) // without the umask
	_ = folder.setModTime(file, name, f.info.ModTime())
	if err := errors.Join(werr, file.Close()); err != nil {
		_ = folder.remove(name)
		return err
	}
	return nil
}

// takenOut is a sentence on the files that are out of the worktree, or "".
func (p *exposedFiles) takenOut() string {
	var names []string
	for _, f := range p.files {
		if f.out {
			names = append(names, f.File)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("taken out of the worktree, because %s does not ignore them, and still in the root checkout: %s", p.target.Ref, sampleOf(names))
}

// report names the files that are out of the worktree on an ensure's answer, as
// its creation would have.
func (p *exposedFiles) report(res *worktreeEnsureResult) {
	for _, f := range p.files {
		if f.out {
			res.skipSeed(f.worktreeSeedFile, seedSkipNotIgnored, "")
		}
	}
	if text := p.takenOut(); text != "" {
		res.Notes = append(res.Notes, text)
	}
}

// sampleOf names the first wtMaxDirtySample of names.
func sampleOf(names []string) string {
	if more := len(names) - wtMaxDirtySample; more > 0 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:wtMaxDirtySample], ", "), more)
	}
	return strings.Join(names, ", ")
}
