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
	rules bool // git reads from it what it ignores
	body  []byte
	info  fs.FileInfo // as it was when it was taken out
	out   bool        // it is out of the worktree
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
	excludes, err := excludesFileOf(ctx, wt.Abs)
	if err != nil {
		return p, p.unread(err)
	}
	changed, err := changedIgnoreRules(ctx, wt.Abs, excludes, head, target.Sha)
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
	ignoredThere, err := ignoredByCommit(ctx, mainRepo, wt, target.Sha, excludes, changed, names)
	if err != nil {
		return p, p.unread(err)
	}
	var onlyHere []string
	var withRules []*exposedFile
	for _, f := range declared {
		if ignoredThere[f.File] {
			continue
		}
		// A tracked file is not ignored now either, and goes with its commit.
		ignored, err := filesOf(wt).ignores(ctx, f.File)
		if err != nil && !saysPathIsInSubmodule(err) {
			return p, p.unread(err)
		}
		if !ignored {
			continue
		}
		file := &exposedFile{worktreeSeedFile: f, rules: excludes.holdsRules(f.File)}
		same, err := p.readRootCopy(ctx, file)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case wtGitTimedOut(err):
			return p, p.unread(err)
		case err != nil:
			onlyHere = append(onlyHere, f.File+" ("+p.why(err)+")")
		case !same:
			onlyHere = append(onlyHere, f.File)
		case file.rules:
			withRules = append(withRules, file)
		default:
			p.files = append(p.files, file)
		}
	}
	// Out last, and back first (putBack): the others can be ignored by them alone.
	p.files = append(p.files, withRules...)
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

// excludesFile is the file core.excludesFile names for a worktree.
type excludesFile struct {
	path string // absolute, "" for none
	in   string // its name in the worktree, with slashes, or "" when it is not in there
	// relative: every checkout has its own, and one that is moved takes it along.
	relative bool
}

// excludesFileOf reads it. git looks for a relative one from the root of the checkout
// it works in, so every worktree has its own, which a commit can track.
func excludesFileOf(ctx context.Context, worktree string) (excludesFile, error) {
	return excludesFileIn(ctx, wtGitReadRaw, worktree)
}

// excludesFileIn is excludesFileOf through git.
func excludesFileIn(ctx context.Context, git wtGitRunner, worktree string) (excludesFile, error) {
	set, err := git(ctx, worktree, "config", "-z", "--type=path", "--get", "core.excludesFile")
	if gitConfigKeyAbsent(err) {
		return excludesFile{}, nil
	}
	file := excludesFile{path: filepath.FromSlash(strings.TrimSuffix(set, "\x00"))}
	if err != nil || file.path == "" {
		return excludesFile{}, err
	}
	if !filepath.IsAbs(file.path) {
		file.path, file.relative = joinFromFolder(worktree, file.path), true
	}
	if inside, ok := pathInside(worktree, file.path); ok {
		file.in, err = filepath.Rel(worktree, inside)
		file.in = filepath.ToSlash(file.in)
	}
	return file, err
}

// holdsRules reports whether git reads what it ignores from the file called name in
// the worktree.
func (e excludesFile) holdsRules(name string) bool { return isGitignore(name) || e.is(name) }

func (e excludesFile) is(name string) bool { return e.in != "" && strings.EqualFold(name, e.in) }

func isGitignore(name string) bool { return strings.EqualFold(path.Base(name), ".gitignore") }

// nameKeyIn returns what the names of files in the worktree are compared by: in lower
// case, and as they are where the disk tells capitals apart. git's pointer, which every
// worktree has, says which it is.
func nameKeyIn(worktree string) func(name string) string {
	if _, err := os.Lstat(filepath.Join(worktree, ".GIT")); errors.Is(err, fs.ErrNotExist) {
		return func(name string) string { return name }
	}
	return strings.ToLower
}

// changedIgnoreRules is the files with such rules that differ between two commits.
// When none does, the move changes nothing about what is ignored.
func changedIgnoreRules(ctx context.Context, worktree string, excludes excludesFile, from, to string) ([]string, error) {
	out, err := wtGitReadRaw(ctx, worktree, "diff-tree", "-r", "-z", "--name-only", "--no-renames", from, to)
	return slices.DeleteFunc(splitNul(out), func(name string) bool { return !excludes.holdsRules(name) }), err
}

// declared is the files of the worktree that the request or the root checkout's
// `.worktreeinclude` names. Patterns are matched in both checkouts: git lists a
// file one by one only in a folder that holds a tracked one, which the folder may
// do in the root checkout alone.
func (p *exposedFiles) declared(ctx context.Context, req worktreeEnsureRequest) ([]worktreeSeedFile, error) {
	var files []worktreeSeedFile
	seen, key := map[string]bool{}, nameKeyIn(p.wt.Abs)
	add := func(source, rel string) error {
		full := filepath.Join(p.wt.Abs, filepath.FromSlash(rel))
		if seen[key(rel)] {
			return nil
		}
		seen[key(rel)] = true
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
// worktree at wt if commit were checked out there and those it does not ignore were
// taken out. git answers it, from a folder of this app's own that holds only the
// .gitignore files there would be on the way to names, and excludes when it would be
// in the worktree, with the worktree's own git directory, so that its info/exclude
// counts. changed is changedIgnoreRules from HEAD to commit.
func ignoredByCommit(ctx context.Context, mainRepo string, wt resolvedWorktreePath, commit string,
	excludes excludesFile, changed, names []string) (map[string]bool, error) {
	gitDir := worktreeRecordOf(mainRepo, wt.Abs)
	if gitDir == "" {
		return nil, errors.New("the worktree's git directory could not be read")
	}
	scratch, err := snapshotTempDir(wt)
	if err != nil {
		return nil, err
	}
	defer func() { _, _ = linkSafeRemoveAll(scratch) }()

	// Whether `Config/` is `config/` is up to the disk. Where it is, the commit may spell
	// a folder otherwise than names do.
	key := nameKeyIn(wt.Abs)
	onTheWay, spelled := map[string]bool{".": true}, map[string]bool{".": true}
	var stdin strings.Builder
	for _, name := range names {
		stdin.WriteString("./" + name + "\x00") // as pathIsIgnored
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			onTheWay[key(dir)], spelled[dir] = true, true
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
	tracked := map[string]bool{} // by either commit, by key
	for _, name := range changed {
		tracked[key(name)] = true
	}
	for _, entry := range splitNul(out) {
		meta, name, _ := strings.Cut(entry, "\t") // <mode> <type> <id>
		if !excludes.is(name) && (!isGitignore(name) || !onTheWay[key(path.Dir(name))]) {
			continue
		}
		tracked[key(name)] = true
		// git follows no link for a .gitignore. It does for excludes, but what is behind
		// one is not looked up, and counts for nothing: rather a file taken out than one
		// left in the open.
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
	var onDisk []string
	for dir := range spelled {
		onDisk = append(onDisk, path.Join(dir, ".gitignore"))
	}
	if excludes.in != "" {
		onDisk = append(onDisk, excludes.in)
	}
	for _, name := range onDisk {
		if tracked[key(name)] {
			continue
		}
		rules, _, err := filesOf(wt).read(name, maxGitignoreBytes)
		var refusal *strictRefusal
		if errors.Is(err, fs.ErrNotExist) || errors.As(err, &refusal) { // or a link, as above
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := put(name, rules); err != nil {
			return nil, err
		}
	}

	args := []string{"-c", "core.longpaths=true", "--git-dir=" + gitDir, "--work-tree=" + scratch}
	if excludes.path != "" {
		file := excludes.path
		if excludes.in != "" {
			file = filepath.Join(scratch, filepath.FromSlash(excludes.in))
		}
		args = append(args, "-c", "core.excludesFile="+filepath.ToSlash(file))
	}
	out, _, err = resetIgnoreCheckGit(ctx, scratch, wtGitTimeout, wtReadOnlyGitEnv, stdin.String(),
		append(args, "check-ignore", "--no-index", "-v", "-z", "--stdin")...)
	var exit *exec.ExitError
	if err != nil && (wtGitTimedOut(err) || !errors.As(err, &exit) || exit.ExitCode() != 1) { // 1: no rule matches any
		return nil, err
	}
	ignored, err := readIgnoreRules(out)
	if err != nil {
		return nil, err
	}
	// A file with rules that is taken out takes them with it.
	for _, name := range names {
		if excludes.holdsRules(name) && !ignored[name] && !tracked[key(name)] {
			return ignoredByCommit(ctx, mainRepo, wt, commit, excludes, slices.Concat(changed, []string{name}), names)
		}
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
//
// Those with rules can be ignored by one another, whatever their order, or by
// themselves alone. So all of them go back first, and what git then does not ignore
// comes out again.
func (p *exposedFiles) putBack(ctx context.Context) error {
	failed := map[*exposedFile]error{}
	var rules []*exposedFile
	for _, f := range p.files {
		if f.out && f.rules {
			if failed[f] = p.write(f); failed[f] == nil {
				f.out = false
				rules = append(rules, f)
			}
		}
	}
	for i := 0; i < len(rules); {
		f := rules[i]
		if failed[f] = p.mustBeIgnored(ctx, f); failed[f] == nil {
			i++
			continue
		}
		err := tryWorktreeMark(worktreeMarkPatience, func() error { return removeOneWithin(p.wt.Root, p.pathOf(f)) })
		if f.out = err == nil; !f.out {
			failed[f] = fmt.Errorf("%s, and it could not be taken out again: %s", p.why(failed[f]), p.why(err))
		}
		rules, i = slices.Delete(rules, i, i+1), 0 // the others may have been ignored by it
	}
	for _, f := range p.files {
		if !f.out || f.rules {
			continue
		}
		if failed[f] = p.mustBeIgnored(ctx, f); failed[f] == nil {
			failed[f] = p.write(f)
		}
		f.out = failed[f] != nil
	}
	var left []string
	for _, f := range p.files {
		if err := failed[f]; err != nil {
			left = append(left, f.File+" ("+p.why(err)+")")
		}
	}
	if len(left) > 0 {
		return errors.New("not put back in the worktree: " + sampleOf(left))
	}
	return nil
}

// mustBeIgnored is an error unless git ignores f in the worktree as it is now.
func (p *exposedFiles) mustBeIgnored(ctx context.Context, f *exposedFile) error {
	ignored, err := wtPathIsIgnored(ctx, p.wt.Abs, f.File)
	if err == nil && !ignored {
		err = errors.New("git does not ignore it there any more")
	}
	return err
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
