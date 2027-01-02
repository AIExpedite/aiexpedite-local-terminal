// File: strict_dir.go
// -----------------------------------------------------------------------------
// A folder held open, and what is in it reached through no link.
//
// WHY. Code that looks at a path and then opens the same path asks the file
// system twice, and something else may answer the second time. A coding agent, a
// build script or a dependency's install hook works in the folders this app
// copies from, uploads from and deletes. Between the look and the open it can
// swap a folder for a symlink or a junction, and then this app, which runs as
// the person and outside any sandbox that process is held in, reads, writes or
// deletes what the link points at. Checking the path once more only makes the
// gap smaller.
//
// HOW. A strictDir is an OPEN folder. What is in it is reached one name at a
// time, relative to the open folder, and the open itself refuses a link. There
// is no look that could go stale, and a folder that is renamed or replaced after
// it was opened changes nothing: the handle still is the folder that was opened.
//
// WHY NOT os.Root. It keeps every access inside its folder, but it follows a link
// that stays inside it, so one file can still be swapped for another. And on
// Windows it refuses the names Windows reserves (`nul`, `aux`), which tools do
// leave behind in a worktree: a folder holding one could then never be deleted.
//
// The platform halves (strict_dir_windows.go, strict_dir_other.go) hold the
// opens, the removals and what a name in a folder is. Everything else is here.
// -----------------------------------------------------------------------------

package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// Why a name was refused. Each reads on from the path: "<path> is a symlink or
// junction".
var (
	errStrictLink       = errors.New("is a symlink or junction")
	errStrictNotFolder  = errors.New("is not a folder")
	errStrictNotRegular = errors.New("is not a regular file")
	errStrictHardLinked = errors.New("has more than one name (a hard link), so it may be a file from outside this folder")
	errStrictName       = errors.New("is not a plain file name")
)

// strictRefusal is why what is at path was not opened.
type strictRefusal struct {
	path string
	why  error
}

func (r *strictRefusal) Error() string { return r.path + " " + r.why.Error() }
func (r *strictRefusal) Unwrap() error { return r.why }

// strictEntryKind is what a name in a folder is, itself, whatever it points at.
type strictEntryKind int

const (
	// strictOther is anything that is neither a folder nor a link: a file, and
	// also a socket, a pipe or a device.
	strictOther strictEntryKind = iota
	strictFolder
	// strictLink is a symlink, and on Windows a junction or a mounted volume too.
	strictLink
)

// strictEntry is one name in a folder.
type strictEntry struct {
	name string
	kind strictEntryKind
	size int64
	// modified is when it was last written.
	modified time.Time
}

// strictDir is an open folder. It is used by one goroutine at a time, except for
// openFile, dir and below, which several may call at once.
type strictDir struct {
	f *os.File
	// path is where the folder was when it was opened. It is for messages and
	// comparisons only: nothing is ever opened by it.
	path string
}

// openStrictBase opens the folder everything else is reached from. Links on the
// way to it ARE followed, so path must be one this computer's owner decided: the
// worktrees root, a repository, the app's own folder, a session's folder.
func openStrictBase(path string) (*strictDir, error) {
	f, err := openStrictBaseFile(path)
	if err != nil {
		return nil, err
	}
	return &strictDir{f: f, path: path}, nil
}

// Close closes the folder. Closing a nil or a closed one does nothing.
func (d *strictDir) Close() {
	if d != nil && d.f != nil {
		_ = d.f.Close()
	}
}

// at is the path of name in d, for a message.
func (d *strictDir) at(name string) string { return filepath.Join(d.path, name) }

// strictNameError refuses a name that is not exactly one name in a folder.
func strictNameError(name string) error {
	bad := name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00")
	if runtime.GOOS == "windows" {
		// A colon names a second stream of a file, not a file.
		bad = bad || strings.ContainsAny(name, `\:`)
	}
	if bad {
		return fmt.Errorf("%q %w", name, errStrictName)
	}
	return nil
}

// strictNames splits a relative path into the names it goes through. It refuses
// an absolute path and one with `..` in it. "" and "." are the folder itself.
func strictNames(rel string) ([]string, error) {
	if filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
		return nil, fmt.Errorf("%s is not a relative path", rel)
	}
	var names []string
	for _, name := range strings.Split(filepath.ToSlash(rel), "/") {
		if name == "" || name == "." {
			continue
		}
		if err := strictNameError(name); err != nil {
			return nil, fmt.Errorf("%s: %w", rel, err)
		}
		names = append(names, name)
	}
	return names, nil
}

// dir opens the folder called name. A link is refused, and so is anything that
// is not a folder.
func (d *strictDir) dir(name string) (*strictDir, error) {
	if err := strictNameError(name); err != nil {
		return nil, err
	}
	f, err := d.openFolder(name)
	if err != nil {
		return nil, err
	}
	return &strictDir{f: f, path: d.at(name)}, nil
}

// below opens the folder at rel under d, one name at a time, refusing a link at
// every step. The caller closes what it returns, which is never d itself.
func (d *strictDir) below(rel string) (*strictDir, error) {
	names, err := strictNames(rel)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("%q names no folder below %s", rel, d.path)
	}
	cur := d
	for _, name := range names {
		next, derr := cur.dir(name)
		if cur != d {
			cur.Close()
		}
		if derr != nil {
			return nil, derr
		}
		cur = next
	}
	return cur, nil
}

// openStrictBelow opens the folder at rel under the trusted folder base, which it
// reaches through no link. An empty rel is base itself.
func openStrictBelow(base, rel string) (*strictDir, error) {
	root, err := openStrictBase(base)
	if err != nil {
		return nil, err
	}
	if names, nerr := strictNames(rel); nerr == nil && len(names) == 0 {
		return root, nil
	}
	defer root.Close()
	return root.below(rel)
}

// openStrictParentOf opens the folder that holds path, which is inside the trusted
// folder base, and returns path's own last name with it.
func openStrictParentOf(base, path string) (parent *strictDir, name string, err error) {
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return nil, "", err
	}
	return openStrictParent(base, rel)
}

// openStrictParent opens the folder that holds rel under the trusted folder base,
// reached through no link, and returns rel's own last name with it.
func openStrictParent(base, rel string) (parent *strictDir, name string, err error) {
	names, err := strictNames(rel)
	if err != nil {
		return nil, "", err
	}
	if len(names) == 0 {
		return nil, "", fmt.Errorf("%q names nothing below %s", rel, base)
	}
	last := len(names) - 1
	parent, err = openStrictBelow(base, strings.Join(names[:last], "/"))
	return parent, names[last], err
}

// openRegular opens the regular file called name for reading. A link is refused, and so
// is anything that is not a regular file. Who passes on what is in the file wants
// openFile.
func (d *strictDir) openRegular(name string) (*os.File, fs.FileInfo, error) {
	if err := strictNameError(name); err != nil {
		return nil, nil, err
	}
	f, err := d.openForReading(name)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, &strictRefusal{d.at(name), errStrictNotRegular}
	}
	return f, info, nil
}

// openFile is openRegular, and it also refuses a file with a second name: a hard link is
// how a process that may write only in this folder gives a file from outside it a name in
// here.
func (d *strictDir) openFile(name string) (*os.File, fs.FileInfo, error) {
	f, info, err := d.openRegular(name)
	if err != nil {
		return nil, nil, err
	}
	links, err := fileLinkCount(f)
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("counting the names of %s: %w", d.at(name), err)
	}
	if links > 1 {
		_ = f.Close()
		return nil, nil, &strictRefusal{d.at(name), errStrictHardLinked}
	}
	return f, info, nil
}

// readFile reads the regular file called name, refusing one larger than limit.
// The limit is held while reading: a file that grows is refused too.
func (d *strictDir) readFile(name string, limit int64) ([]byte, fs.FileInfo, error) {
	f, info, err := d.openFile(name)
	if err != nil {
		return nil, nil, err
	}
	return readOpen(f, info, limit)
}

// readRegular is readFile, and it also takes a file with a second name, as openRegular
// does.
func (d *strictDir) readRegular(name string, limit int64) ([]byte, fs.FileInfo, error) {
	f, info, err := d.openRegular(name)
	if err != nil {
		return nil, nil, err
	}
	return readOpen(f, info, limit)
}

// readOpen reads f, the file info is about, and closes it.
func readOpen(f *os.File, info fs.FileInfo, limit int64) ([]byte, fs.FileInfo, error) {
	defer f.Close()
	if info.Size() > limit {
		return nil, info, &strictTooLargeError{path: f.Name(), size: info.Size(), limit: limit}
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, info, err
	}
	if int64(len(raw)) > limit {
		return nil, info, &strictTooLargeError{path: f.Name(), size: int64(len(raw)), limit: limit}
	}
	return raw, info, nil
}

// readFileBelow is readFile for the file at rel in d or in a folder below it, reached
// through no link.
func (d *strictDir) readFileBelow(rel string, limit int64) ([]byte, error) {
	names, err := strictNames(rel)
	if err != nil {
		return nil, err
	}
	folder := d
	if last := len(names) - 1; last > 0 {
		if folder, err = d.below(strings.Join(names[:last], "/")); err != nil {
			return nil, err
		}
		defer folder.Close()
	}
	raw, _, err := folder.readFile(filepath.Base(rel), limit)
	return raw, err
}

// strictTooLargeError is a file over the size its reader takes.
type strictTooLargeError struct {
	path        string
	size, limit int64
}

func (e *strictTooLargeError) Error() string {
	return fmt.Sprintf("%s is %d bytes (the limit is %d)", e.path, e.size, e.limit)
}

// createFile creates the file called name and opens it for writing. It never
// opens what is already there: a file, or a link to one, is fs.ErrExist.
func (d *strictDir) createFile(name string, perm fs.FileMode) (*os.File, error) {
	if err := strictNameError(name); err != nil {
		return nil, err
	}
	return d.createForWriting(name, perm.Perm())
}

// writeNewFile creates the file called name holding data. A file this call
// created and could not fill is removed again.
func (d *strictDir) writeNewFile(name string, data []byte, perm fs.FileMode) error {
	f, err := d.createFile(name, perm)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = d.remove(name)
	}
	return werr
}

// replaceFile makes data the whole of the file called name, in one step: whoever
// reads it gets the old one or the new one. What is there is never written into: it
// could be a link to, or another name of, a file somewhere else.
func (d *strictDir) replaceFile(name string, data []byte, perm fs.FileMode) error {
	if err := strictNameError(name); err != nil {
		return err
	}
	written := name + "." + rand.Text()
	if err := d.writeNewFile(written, data, perm); err != nil {
		return err
	}
	err := d.rename(written, d, name, true)
	if err != nil {
		_ = d.remove(written)
	}
	return err
}

// copyStrictFile copies the regular file called name in from to toName in to,
// which it creates and never replaces. It returns what was copied.
func copyStrictFile(from *strictDir, name string, to *strictDir, toName string) (fs.FileInfo, error) {
	in, info, err := from.openFile(name)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	out, err := to.createFile(toName, 0o600)
	if err != nil {
		return nil, err
	}
	_, cerr := io.Copy(out, in)
	if err := out.Close(); cerr == nil {
		cerr = err
	}
	return info, cerr
}

// createFolderBelow creates the folder called name in the folder at rel under the
// trusted folder base, reached through no link. What is already there is
// fs.ErrExist.
func createFolderBelow(base, rel, name string, perm fs.FileMode) error {
	parent, err := openStrictBelow(base, rel)
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := strictNameError(name); err != nil {
		return err
	}
	return parent.createFolder(name, perm)
}

// renameWithin moves the file or folder at from to to. Both are inside the trusted
// folder base, and reached from it through no link. It never replaces anything:
// what is already at to is fs.ErrExist.
func renameWithin(base, from, to string) error { return renameBetween(base, from, base, to) }

// renameBetween is renameWithin with a trusted folder of its own for each side.
func renameBetween(fromBase, from, toBase, to string) error {
	source, name, err := openStrictParentOf(fromBase, from)
	if err != nil {
		return err
	}
	defer source.Close()
	target, toName, err := openStrictParentOf(toBase, to)
	if err != nil {
		return err
	}
	defer target.Close()
	return source.rename(name, target, toName, false)
}

// writeFileBelow creates the file at path, which is inside the trusted folder base,
// holding data. The folders it is in are created when they are absent, and reached
// through no link. A file, or a link to one, that is already there is fs.ErrExist.
func writeFileBelow(base, path string, data []byte, perm fs.FileMode) error {
	folder, err := makeDirsWithin(base, filepath.Dir(path), 0o755)
	if err != nil {
		return err
	}
	defer folder.Close()
	return folder.writeNewFile(filepath.Base(path), data, perm)
}

// makeDirsWithin opens the folder at path, which is inside the trusted folder base
// and reached from it through no link, creating each folder on the way that is
// absent.
func makeDirsWithin(base, path string, perm fs.FileMode) (*strictDir, error) {
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return nil, err
	}
	names, err := strictNames(rel)
	if err != nil {
		return nil, err
	}
	cur, err := openStrictBase(base)
	for _, name := range names {
		if err != nil {
			break
		}
		above := cur
		cur, err = above.makeDir(name, perm)
		above.Close()
	}
	return cur, err
}

// makeDir opens the folder called name, creating it when it is absent.
func (d *strictDir) makeDir(name string, perm fs.FileMode) (*strictDir, error) {
	if err := strictNameError(name); err != nil {
		return nil, err
	}
	if err := d.createFolder(name, perm.Perm()); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	return d.dir(name)
}

// list returns what is in d, by name. Nothing in it is followed.
func (d *strictDir) list() ([]strictEntry, error) {
	// A folder remembers how far it was read.
	if _, err := d.f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	entries, err := d.readEntries()
	if err != nil {
		return nil, err
	}
	slices.SortFunc(entries, func(a, b strictEntry) int { return strings.Compare(a.name, b.name) })
	return entries, nil
}

// remove removes the one thing called name: a file, a link (never what it points
// at), or an empty folder. What is already gone is success.
func (d *strictDir) remove(name string) error {
	if err := strictNameError(name); err != nil {
		return err
	}
	e, err := d.lstat(name)
	if err == nil {
		err = d.removeEntry(e)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// removeEntry removes e, as what it was seen to be: a folder is removed only as a
// folder, and only when it is empty.
func (d *strictDir) removeEntry(e strictEntry) error {
	if e.kind == strictFolder {
		return d.removeFolder(e.name)
	}
	return d.removeFile(e.name)
}

// folderIdentity is which folder something was checked or started in. A path can be
// made to name another folder later, but no other folder that exists now can ever
// come to have this identity. It holds nothing open, so however long it is kept, it
// is in nobody's way.
type folderIdentity struct{ info fs.FileInfo }

// identity is which folder d is.
func (d *strictDir) identity() (folderIdentity, error) {
	info, err := d.f.Stat()
	return folderIdentity{info}, err
}

// identifyFolder is which folder path names now, links followed.
func identifyFolder(path string) (folderIdentity, error) {
	d, err := openStrictBase(path)
	if err != nil {
		return folderIdentity{}, err
	}
	defer d.Close()
	return d.identity()
}

// is reports whether both are the same folder. No identity is no folder's.
func (i folderIdentity) is(other folderIdentity) bool {
	return i.info != nil && other.info != nil && os.SameFile(i.info, other.info)
}

// isAt reports whether path, links followed, names that same folder now.
func (i folderIdentity) isAt(path string) bool {
	now, err := identifyFolder(path)
	return err == nil && i.is(now)
}
