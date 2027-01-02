//go:build !windows

// File: strict_dir_other.go
// -----------------------------------------------------------------------------
// The platform half of strict_dir.go on Linux and macOS: the *at system calls,
// each given the open folder and one name, and each told not to follow a link.
// -----------------------------------------------------------------------------

package main

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// openStrictBaseFile opens the folder at path, following links. O_DIRECTORY
// makes a pipe there an error rather than an open that waits for a writer.
func openStrictBaseFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_DIRECTORY, 0)
	if errors.Is(err, unix.ENOTDIR) {
		return nil, &strictRefusal{path, errStrictNotFolder}
	}
	return f, err
}

// onHandle runs call with d's file descriptor, held open until call returns, and
// again for as long as a signal interrupts it.
func (d *strictDir) onHandle(op, name string, call func(fd int) error) error {
	conn, err := d.f.SyscallConn()
	if err != nil {
		return err
	}
	var callErr error
	err = conn.Control(func(fd uintptr) {
		for {
			if callErr = call(int(fd)); callErr != unix.EINTR {
				return
			}
		}
	})
	if err == nil {
		err = callErr
	}
	if err != nil {
		return &fs.PathError{Op: op, Path: d.at(name), Err: err}
	}
	return nil
}

// openAt opens name in d, never through a link. What a link or a wrong kind of
// file makes of the open differs by system, so the refusal is worded from what
// is there now; either way nothing was opened.
func (d *strictDir) openAt(name string, flags int, perm uint32) (int, error) {
	fd := -1
	err := d.onHandle("open", name, func(dirFD int) (err error) {
		fd, err = unix.Openat(dirFD, name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, perm)
		return err
	})
	if err == nil {
		return fd, nil
	}
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.EMLINK) {
		if e, lerr := d.lstat(name); lerr == nil && e.kind == strictLink {
			return -1, &strictRefusal{d.at(name), errStrictLink}
		}
		if errors.Is(err, unix.ENOTDIR) {
			return -1, &strictRefusal{d.at(name), errStrictNotFolder}
		}
	}
	return -1, err
}

func (d *strictDir) openFolder(name string) (*os.File, error) {
	fd, err := d.openAt(name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), d.at(name)), nil
}

// openForReading opens the regular file called name. O_NONBLOCK keeps a pipe
// from holding the open until something writes to it; a pipe is refused next,
// and the flag comes off again for the file.
func (d *strictDir) openForReading(name string) (*os.File, error) {
	fd, err := d.openAt(name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, &fs.PathError{Op: "stat", Path: d.at(name), Err: err}
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, &strictRefusal{d.at(name), errStrictNotRegular}
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		_ = unix.Close(fd)
		return nil, &fs.PathError{Op: "open", Path: d.at(name), Err: err}
	}
	return os.NewFile(uintptr(fd), d.at(name)), nil
}

func (d *strictDir) createForWriting(name string, perm fs.FileMode) (*os.File, error) {
	fd, err := d.openAt(name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, uint32(perm))
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), d.at(name)), nil
}

func (d *strictDir) createFolder(name string, perm fs.FileMode) error {
	return d.onHandle("mkdir", name, func(fd int) error { return unix.Mkdirat(fd, name, uint32(perm)) })
}

// removeFile unlinks name. It fails for a folder.
func (d *strictDir) removeFile(name string) error {
	return d.onHandle("remove", name, func(fd int) error { return unix.Unlinkat(fd, name, 0) })
}

// removeFolder removes the empty folder called name. It fails for anything else,
// a link to a folder included.
func (d *strictDir) removeFolder(name string) error {
	return d.onHandle("remove", name, func(fd int) error { return unix.Unlinkat(fd, name, unix.AT_REMOVEDIR) })
}

// rename moves name to toName in to. The system replaces a file there, or an empty
// folder, so unless replace is true, what is there is looked at first.
func (d *strictDir) rename(name string, to *strictDir, toName string, replace bool) error {
	refuse := func(err error) error {
		return &os.LinkError{Op: "rename", Old: d.at(name), New: to.at(toName), Err: err}
	}
	for _, n := range []string{name, toName} {
		if err := strictNameError(n); err != nil {
			return refuse(err)
		}
	}
	if !replace {
		if _, err := to.lstat(toName); err == nil {
			return refuse(unix.EEXIST)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return refuse(err)
		}
	}
	var renameErr error
	err := d.onHandle("rename", name, func(fromFD int) error {
		return to.onHandle("rename", toName, func(toFD int) error {
			renameErr = unix.Renameat(fromFD, name, toFD, toName)
			return renameErr
		})
	})
	if renameErr != nil {
		err = renameErr // without the two folders' own wording
	}
	if err != nil {
		return refuse(err)
	}
	return nil
}

// lstat says what name is, itself.
func (d *strictDir) lstat(name string) (strictEntry, error) {
	var st unix.Stat_t
	err := d.onHandle("lstat", name, func(fd int) error {
		return unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	})
	if err != nil {
		return strictEntry{}, err
	}
	e := strictEntry{name: name, size: st.Size, modified: time.Unix(st.Mtim.Unix())}
	switch uint32(st.Mode) & unix.S_IFMT {
	case unix.S_IFDIR:
		e.kind = strictFolder
	case unix.S_IFLNK:
		e.kind = strictLink
	}
	return e, nil
}

// readEntries lists d. os.File.ReadDir would look each name up again by path, so
// only the names come from it. A name that is gone by the time it is looked at is
// left out.
func (d *strictDir) readEntries() ([]strictEntry, error) {
	names, err := d.f.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	entries := make([]strictEntry, 0, len(names))
	for _, name := range names {
		e, lerr := d.lstat(name)
		if errors.Is(lerr, fs.ErrNotExist) {
			continue
		}
		if lerr != nil {
			return nil, lerr
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// makeOwnerWritable lets the owner list, enter and change the open folder d. An
// unlink is decided by the folder's own permission here, and tools do make
// read-only folders: an in-repository Go module cache is 0555. It changes the
// folder that is open, so never the one a link points at.
func (d *strictDir) makeOwnerWritable() error {
	info, err := d.f.Stat()
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0o700 == 0o700 {
		return nil
	}
	return d.f.Chmod(info.Mode().Perm() | 0o700)
}

// setModTime gives f, the open file that is called name in d, the modification time t.
func (d *strictDir) setModTime(_ *os.File, name string, t time.Time) error {
	at := unix.NsecToTimespec(t.UnixNano())
	return d.onHandle("chtimes", name, func(fd int) error {
		return unix.UtimesNanoAt(fd, name, []unix.Timespec{at, at}, unix.AT_SYMLINK_NOFOLLOW)
	})
}

// fileLinkCount is how many names the open file f has.
func fileLinkCount(f *os.File) (uint64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("the system did not say")
	}
	return uint64(st.Nlink), nil
}
