// File: worktree_moved_folder.go
// -----------------------------------------------------------------------------
// Code that a person moved to another folder, and the worktrees that moved with it.
//
// A worktree and its repository name each other by their full paths, in two small
// files: the `.git` of the worktree, and `gitdir` in the record that the repository
// keeps of it. After a move both name a place that is gone, git knows neither folder
// from the other, and the work in the worktree looks lost although every file is there.
//
//   - rootGoneError says that the root of the worktrees is gone, when it is sure. A
//     drive that is not connected is not gone.
//   - joinMovedFolder writes the two files anew for ONE worktree, when they still show
//     that it is the one that was moved. git then has to accept it, or both files get
//     back what they held.
//
// Never `git worktree repair`: it rewrites every worktree of the repository.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ─── a place that is gone ───────────────────────────────────────────────────

// rootGoneError is the refusal of a root that does not exist although the drive it was on
// is there, or nil.
func rootGoneError(root string) error {
	if !isGone(root) {
		return nil
	}
	return policyRefusal(rulePathRootGone, fmt.Sprintf("The folder %s does not exist any more on this computer. "+
		"If you moved your code, save its new place as the Default working directory in the computer's settings; AI Expedite then goes on there. "+
		"If it is on a drive that is not connected, connect it.", root))
}

// isGone reports whether nothing is at path and the drive it was on is connected: the
// nearest folder above it that is there holds something, and is none that drives appear
// in. Anything in doubt is not gone.
func isGone(path string) bool {
	for cur := filepath.Clean(path); ; {
		// A link that leads nowhere is there itself, and so is not gone.
		_, err := os.Lstat(cur)
		if err == nil {
			return cur != filepath.Clean(path) && !drivesAppearIn(cur) && holdsSomething(cur)
		}
		up := filepath.Dir(cur)
		if !errors.Is(err, fs.ErrNotExist) || up == cur {
			return false
		}
		cur = up
	}
}

// holdsSomething reports whether folder can be read and is not empty. An empty one may be
// where a drive is mounted that is not connected now.
func holdsSomething(folder string) bool {
	d, err := os.Open(folder)
	if err != nil {
		return false
	}
	defer d.Close()
	names, _ := d.Readdirnames(1)
	return len(names) > 0
}

// drivesAppearIn reports whether folder is one in which a system makes a folder for a
// drive or a share when it is connected, and takes it away afterwards.
func drivesAppearIn(folder string) bool {
	resolved, err := filepath.EvalSymlinks(folder)
	return err != nil || isMountParent(filepath.ToSlash(folder)) || isMountParent(filepath.ToSlash(resolved))
}

func isMountParent(folder string) bool {
	switch folder = strings.ToLower(folder); folder {
	case "/", "/mnt", "/media", "/run/media", "/volumes":
		return true
	}
	// Linux has one folder more there, for each person.
	up := folder[:strings.LastIndex(folder, "/")+1]
	return up == "/media/" || up == "/run/media/"
}

// ─── a worktree that was moved ──────────────────────────────────────────────

// connectedAgain is what a person is told of a worktree that joinMovedFolder joined up.
const connectedAgain = "This folder or its repository was moved to another place. It was connected again; nothing in it was changed."

// movedFolder is a worktree whose own two files no longer find each other.
type movedFolder struct {
	wt resolvedWorktreePath
	// mainRepo is the checkout of the repository.
	mainRepo string
	// record is the record that the repository has of it.
	record string
	// named is the record that the folder names, and back the `.git` that the record
	// names.
	named, back string
}

// movedFolderAt looks at the folder at wt. It is nil when git knows the folder, and when
// its `.git` and a record of the repository do not show that the two belong together. It
// reads a few small files and changes nothing.
func movedFolderAt(mainRepo string, wt resolvedWorktreePath) *movedFolder {
	if worktreeRecordOf(mainRepo, wt.Abs) != "" {
		return nil
	}
	_, common, ok := resolveGitDirs(mainRepo)
	if !ok {
		return nil
	}
	if info, err := os.Lstat(filepath.Join(wt.Abs, ".git")); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	named, _, err := readDotGit(wt.Abs)
	if err != nil || !sameName(filepath.Dir(named), "worktrees") {
		return nil
	}
	m := &movedFolder{wt: wt, mainRepo: mainRepo, named: named, record: filepath.Join(common, "worktrees", filepath.Base(named))}
	if m.back, err = adminRecordBackPointer(m.record); err != nil {
		return nil
	}
	if m.namesFolder() || pathIdentityKey(lastNames(m.back)) == pathIdentityKey(filepath.Join(filepath.FromSlash(wt.Rel), ".git")) {
		return m
	}
	return nil
}

// namesFolder reports whether the record names the folder where it is now: only the
// repository was moved, or a join was cut off between its two files.
func (m *movedFolder) namesFolder() bool { return sameFolder(m.back, filepath.Join(m.wt.Abs, ".git")) }

// lastNames is the end of the path of a worktree's `.git`: aixwt/<feature>/<repo>/.git.
func lastNames(path string) string {
	rel := ""
	for range 4 {
		path, rel = filepath.Dir(path), filepath.Join(filepath.Base(path), rel)
	}
	return rel
}

// notMoved says why the folder is not simply one that was moved, in words for a person,
// or "". branch is the one it has to be on, and detached that it has to be on none; with
// neither it does not matter.
func (m *movedFolder) notMoved(branch string, detached bool) string {
	repositoryStayed := sameFolder(m.named, m.record)
	if !repositoryStayed {
		old := filepath.Dir(filepath.Dir(m.named))
		if _, err := os.Lstat(m.named); err == nil {
			return fmt.Sprintf("it belongs to another copy of this repository, whose git folder is %s", old)
		} else if !errors.Is(err, fs.ErrNotExist) || m.namesFolder() && !isGone(m.named) {
			return fmt.Sprintf("the repository it belonged to, %s, may be on a drive that is not connected now. Connect that drive", old)
		}
	}
	if !m.namesFolder() {
		old := filepath.Dir(m.back)
		if _, err := os.Lstat(old); err == nil {
			return fmt.Sprintf("the folder it was copied from is still there, at %s. Delete or move away the one of the two that you do not need", old)
		} else if !errors.Is(err, fs.ErrNotExist) || repositoryStayed && !m.oldRootIsThere() {
			return fmt.Sprintf("its old place, %s, may be on a drive that is not connected now. Connect that drive, or delete the empty folder that is left there", old)
		}
	}
	if text, err := readAdminRecordFile(m.record, "locked"); !errors.Is(err, fs.ErrNotExist) && !leftoverAddLock(m.record) {
		if err != nil {
			text = err.Error()
		}
		return fmt.Sprintf("somebody locked it with git worktree lock (%q). Run git worktree unlock %s in the repository", text, filepath.Dir(m.back))
	}
	head, err := readAdminRecordFile(m.record, "HEAD")
	if err != nil {
		return fmt.Sprintf("which branch it is on could not be read (%v)", err)
	}
	on, isOn := strings.CutPrefix(head, "ref: refs/heads/")
	switch {
	case detached && isOn:
		return fmt.Sprintf("it is on the branch %q, and was expected to be on none. %s", on, m.byHand())
	case detached || branch == "":
		return ""
	case !isOn:
		return fmt.Sprintf("it is on no branch, and was expected to be on %q. %s", branch, m.byHand())
	case on != branch:
		return fmt.Sprintf("it is on the branch %q, and was expected to be on %q. %s", on, branch, m.byHand())
	}
	return ""
}

// byHand is how a person connects the folder, which is theirs to do when it is not in the
// state this app left it in.
func (m *movedFolder) byHand() string {
	return fmt.Sprintf(`To connect it yourself, run: git -C "%s" worktree repair "%s"`, m.mainRepo, m.wt.Abs)
}

// oldRootIsThere reports whether the drive that the folder was on is connected.
func (m *movedFolder) oldRootIsThere() bool {
	aixwt := filepath.Dir(filepath.Dir(filepath.Dir(m.back)))
	_, err := os.Lstat(aixwt)
	return err == nil || isGone(aixwt)
}

// joinMovedFolder connects the worktree with its repository again. An error is the refusal
// of one that was left as it was, or a git that ran out of time. The caller has made sure
// that nobody else makes or removes the folder.
func joinMovedFolder(ctx context.Context, m *movedFolder, branch string, detached bool) error {
	refuse := func(why string) error {
		return policyRefusal(rulePathNotRegistered, fmt.Sprintf(
			"%s is a folder that git lost track of when it, or its repository, was moved. It was not connected again, because %s. Nothing in it was changed.",
			m.wt.Abs, why))
	}
	if why := m.notMoved(branch, detached); why != "" {
		return refuse(why)
	}
	folder, err := openStrictBelow(m.wt.Root, m.wt.Rel)
	if err != nil {
		return refuse(err.Error())
	}
	defer folder.Close()
	record, err := openAdminRecord(m.record)
	if err != nil {
		return refuse(err.Error())
	}
	defer record.Close()
	back, err := newPointerFile(record, "gitdir", filepath.Join(resolveWorktreeRootLinks(m.wt.Abs), ".git"))
	if err != nil {
		return refuse(err.Error())
	}
	pointer, err := newPointerFile(folder, ".git", resolveWorktreeRootLinks(m.record))
	if err != nil {
		return refuse(err.Error())
	}
	pointer.now = "gitdir: " + pointer.now

	// The record first. Cut off after it, the record names this folder and the folder a
	// record that is gone, which the next ensure finishes; and git's own clean-up no
	// longer takes the record for that of a folder that is gone.
	err = back.write()
	if err == nil {
		worktreeJoinStep()
		err = pointer.write()
	}
	if err == nil {
		err = gitAcceptsFolder(ctx, m)
	}
	if err == nil {
		return nil
	}
	if perr := errors.Join(pointer.putBack(), back.putBack()); perr != nil {
		err = fmt.Errorf("%w; and what the two files held before could not be put back: %v", err, perr)
	}
	if wtGitTimedOut(err) {
		return fmt.Errorf("connecting the moved folder %s with its repository again: %w", m.wt.Abs, err)
	}
	why := "git did not accept it (" + worktreeGitDetail(m.wt.Abs, err) + ")"
	if fromGit := (*wtGitError)(nil); errors.As(err, &fromGit) {
		why += ". " + m.byHand()
	}
	return refuse(why)
}

// worktreeJoinStep is called between the two writes. A test seam: a test stops there.
var worktreeJoinStep = func() {}

// gitAcceptsFolder asks git for the state of a folder that was just joined up, with its
// submodules. Those find their repositories from where the folder is, so they work only
// when the folder and its repository were moved together.
func gitAcceptsFolder(ctx context.Context, m *movedFolder) error {
	state, err := wtReadStateStrict(ctx, m.wt.Abs)
	if err != nil {
		return err
	}
	for _, sub := range state.foreign {
		// A repository of its own there is whole wherever the folder is.
		gitDir, _, err := readDotGit(filepath.Join(m.wt.Abs, filepath.FromSlash(sub)))
		if err != nil || !isDirPath(gitDir) {
			return fmt.Errorf("its submodule %s does not find its repository from here: move the folder and its repository together", sub)
		}
	}
	return nil
}

// pointerFile is one of the two files, with what it held and what it is to hold.
type pointerFile struct {
	folder  *strictDir
	name    string
	was     []byte
	perm    fs.FileMode
	now     string
	written bool
}

// newPointerFile reads the file called name in folder, which is to name path.
func newPointerFile(folder *strictDir, name, path string) (*pointerFile, error) {
	was, info, err := folder.readFile(name, gitPointerLimit)
	if err != nil {
		return nil, err
	}
	// Forward slashes, as git writes them.
	return &pointerFile{folder: folder, name: name, was: was, perm: info.Mode().Perm(), now: filepath.ToSlash(path)}, nil
}

func (f *pointerFile) write() error {
	if string(f.was) == f.now+"\n" {
		return nil
	}
	err := f.folder.replaceFile(f.name, []byte(f.now+"\n"), f.perm)
	f.written = err == nil
	return err
}

func (f *pointerFile) putBack() error {
	if !f.written {
		return nil
	}
	return f.folder.replaceFile(f.name, f.was, f.perm)
}

// joinMoved joins the turn's worktree up when it was moved, and returns the note of it.
func (t *worktreeTurn) joinMoved(ctx context.Context, mainRepo, branch string, detached bool) (notes []string, err error) {
	m := movedFolderAt(mainRepo, t.wt)
	if m == nil {
		return nil, nil
	}
	if ctx, err = t.work(ctx, "connecting a moved folder with its repository again"); err != nil {
		return nil, err
	}
	if err := joinMovedFolder(ctx, m, branch, detached); err != nil {
		return nil, err
	}
	return []string{connectedAgain}, nil
}

// joinMovedForRemoval does the same for a removal, which then judges the folder like any
// other. Of one that stays as it was, notJoined says why. An error is a git that ran out of
// time.
func joinMovedForRemoval(ctx context.Context, mainRepo string, wt resolvedWorktreePath, branch string) (note, notJoined string, err error) {
	m := movedFolderAt(mainRepo, wt)
	if m == nil {
		return "", "", nil
	}
	err = joinMovedFolder(ctx, m, branch, false)
	if refusal := (*worktreePolicyError)(nil); errors.As(err, &refusal) {
		return "", refusal.Detail, nil
	} else if err != nil {
		return "", "", err
	}
	return connectedAgain, "", nil
}
