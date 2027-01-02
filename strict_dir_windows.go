//go:build windows

// File: strict_dir_windows.go
// -----------------------------------------------------------------------------
// The platform half of strict_dir.go on Windows.
//
// The Win32 calls take a whole path and look every part of it up again, so they
// cannot do this. The native ones underneath them can: NtCreateFile takes an open
// folder and one name in it. The flags are the ones Go's own os package passes
// for os.Root (internal/syscall/windows/at_windows.go), which has no exported
// form.
//
// The native calls also take a name exactly as it stands. Win32 reads a file
// called `nul` as the null device and drops a trailing dot or space, so a folder
// holding such a name (a `2>nul` in Git Bash leaves one) could not be deleted.
// -----------------------------------------------------------------------------

package main

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// strictShare lets others read, write, rename and delete what is open here: this
// app never holds a person's file or folder against them.
const strictShare = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE

// reparseTagNameSurrogate is the bit of a reparse tag that says "this stands for
// something else": a symlink, a junction, a mounted volume, a WSL symlink. A tag
// without it (a OneDrive file, a compressed one) is the thing itself.
const reparseTagNameSurrogate = 0x20000000

// openStrictBaseFile opens the folder at path, following links.
func openStrictBaseFile(path string) (*os.File, error) {
	return openStrictBaseShared(path, strictShare)
}

// openStrictBaseShared is openStrictBaseFile, letting others do only what share says
// for as long as it is open.
func openStrictBaseShared(path string, share uint32) (*os.File, error) {
	refuse := func(err error) (*os.File, error) {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return refuse(err)
	}
	h, err := windows.CreateFile(p, windows.FILE_GENERIC_READ, share, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return refuse(err)
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		_ = windows.CloseHandle(h)
		return refuse(err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		_ = windows.CloseHandle(h)
		return nil, &strictRefusal{path, errStrictNotFolder}
	}
	return os.NewFile(uintptr(h), path), nil
}

// fileRenameInformationEx is the class of the newer rename, which x/sys does not name.
const fileRenameInformationEx = 65

// strictOpen is one native open of a name in a folder.
type strictOpen struct {
	access      uint32
	disposition uint32 // FILE_OPEN, or FILE_CREATE to refuse what is there
	options     uint32
	attributes  uint32 // of the object: OBJ_DONT_REPARSE fails on a link
	fileAttrs   uint32 // of a new file
}

// openAt opens name in d. It looks at nothing but that one name: either the open
// fails on a link (OBJ_DONT_REPARSE), or it opens the link itself
// (FILE_OPEN_REPARSE_POINT). One of the two is always asked for.
func (d *strictDir) openAt(op, name string, how strictOpen) (windows.Handle, error) {
	var h windows.Handle
	err := d.onHandle(func(folder windows.Handle) error {
		objectName, nerr := windows.NewNTUnicodeString(name)
		if nerr != nil {
			return nerr
		}
		object := windows.OBJECT_ATTRIBUTES{
			RootDirectory: folder,
			ObjectName:    objectName,
			Attributes:    windows.OBJ_CASE_INSENSITIVE | how.attributes,
		}
		object.Length = uint32(unsafe.Sizeof(object))
		var status windows.IO_STATUS_BLOCK
		return windows.NtCreateFile(&h, how.access|windows.SYNCHRONIZE, &object, &status, nil,
			how.fileAttrs, strictShare, how.disposition,
			how.options|windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_FOR_BACKUP_INTENT, 0, 0)
	})
	if err != nil {
		return 0, d.strictError(op, name, err)
	}
	return h, nil
}

// onHandle runs call with d's handle, held open until call returns.
func (d *strictDir) onHandle(call func(folder windows.Handle) error) error {
	conn, err := d.f.SyscallConn()
	if err != nil {
		return err
	}
	var callErr error
	if err := conn.Control(func(h uintptr) { callErr = call(windows.Handle(h)) }); err != nil {
		return err
	}
	return callErr
}

// strictError words a native error: what it says about links and folders as this
// file's own refusals, and the rest as the Win32 error everything else compares
// with.
func (d *strictDir) strictError(op, name string, err error) error {
	var status windows.NTStatus
	if !errors.As(err, &status) {
		return &fs.PathError{Op: op, Path: d.at(name), Err: err}
	}
	refusal := errStrictLink
	switch status {
	case windows.STATUS_REPARSE_POINT_ENCOUNTERED:
	case windows.STATUS_NOT_A_DIRECTORY, windows.STATUS_FILE_IS_A_DIRECTORY:
		// Also the answers for a link of the other kind: one to a file where a
		// folder was asked for, or a junction where a file was.
		if e, lerr := d.lstat(name); lerr == nil && e.kind == strictLink {
			break
		}
		refusal = errStrictNotFolder
		if status == windows.STATUS_FILE_IS_A_DIRECTORY {
			refusal = errStrictNotRegular
		}
	default:
		return &fs.PathError{Op: op, Path: d.at(name), Err: status.Errno()}
	}
	return &strictRefusal{d.at(name), refusal}
}

func (d *strictDir) openFolder(name string) (*os.File, error) {
	h, err := d.openAt("open", name, strictOpen{
		access:      windows.FILE_GENERIC_READ,
		disposition: windows.FILE_OPEN,
		options:     windows.FILE_DIRECTORY_FILE,
		attributes:  windows.OBJ_DONT_REPARSE,
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), d.at(name)), nil
}

func (d *strictDir) openForReading(name string) (*os.File, error) {
	h, err := d.openAt("open", name, strictOpen{
		access:      windows.FILE_GENERIC_READ,
		disposition: windows.FILE_OPEN,
		options:     windows.FILE_NON_DIRECTORY_FILE,
		attributes:  windows.OBJ_DONT_REPARSE,
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), d.at(name)), nil
}

func (d *strictDir) createForWriting(name string, perm fs.FileMode) (*os.File, error) {
	attrs := uint32(windows.FILE_ATTRIBUTE_NORMAL)
	if perm&0o200 == 0 {
		attrs = windows.FILE_ATTRIBUTE_READONLY
	}
	h, err := d.openAt("create", name, strictOpen{
		access:      windows.FILE_GENERIC_WRITE | windows.FILE_READ_ATTRIBUTES,
		disposition: windows.FILE_CREATE,
		options:     windows.FILE_NON_DIRECTORY_FILE | windows.FILE_OPEN_REPARSE_POINT,
		fileAttrs:   attrs,
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), d.at(name)), nil
}

func (d *strictDir) createFolder(name string, _ fs.FileMode) error {
	h, err := d.openAt("mkdir", name, strictOpen{
		access:      windows.FILE_GENERIC_READ,
		disposition: windows.FILE_CREATE,
		options:     windows.FILE_DIRECTORY_FILE | windows.FILE_OPEN_REPARSE_POINT,
		fileAttrs:   windows.FILE_ATTRIBUTE_NORMAL,
	})
	if err != nil {
		return err
	}
	return windows.CloseHandle(h)
}

// removeFile removes name: a file, or a link of either kind. A link to a folder
// is a folder to Windows, so what it must be is not asked; a real folder that
// took its place is removed only if it is empty.
func (d *strictDir) removeFile(name string) error { return d.removeAs(name, 0) }

// removeFolder removes the empty folder called name.
func (d *strictDir) removeFolder(name string) error {
	return d.removeAs(name, windows.FILE_DIRECTORY_FILE)
}

// strictRemoveOldWay makes removeAs use the delete of older systems and of file
// systems without the newer one (FAT, some network drives). A test seam.
var strictRemoveOldWay = false

// removeAs deletes name itself, never what it points at. The newer delete takes
// the name away at once, even while something has the file open, and whatever its
// read-only attribute says, as os.RemoveAll's does.
func (d *strictDir) removeAs(name string, options uint32) error {
	h, err := d.openAt("remove", name, strictOpen{
		access:      windows.DELETE | windows.FILE_READ_ATTRIBUTES,
		disposition: windows.FILE_OPEN,
		options:     options | windows.FILE_OPEN_REPARSE_POINT,
	})
	if err != nil {
		return err
	}
	flags := uint32(windows.FILE_DISPOSITION_DELETE | windows.FILE_DISPOSITION_POSIX_SEMANTICS |
		windows.FILE_DISPOSITION_FORCE_IMAGE_SECTION_CHECK | windows.FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE)
	var status windows.IO_STATUS_BLOCK
	if strictRemoveOldWay {
		err = windows.STATUS_NOT_SUPPORTED
	} else {
		err = windows.NtSetInformationFile(h, &status, (*byte)(unsafe.Pointer(&flags)),
			uint32(unsafe.Sizeof(flags)), windows.FileDispositionInformationEx)
	}
	_ = windows.CloseHandle(h)
	switch {
	case err == nil:
		return nil
	case isUnknownToFileSystem(err):
		return d.removeOldWay(name, options)
	}
	return d.strictError("remove", name, err)
}

// isUnknownToFileSystem reports whether err says that this system, or this file
// system, has no such call.
func isUnknownToFileSystem(err error) bool {
	return errors.Is(err, windows.STATUS_INVALID_INFO_CLASS) ||
		errors.Is(err, windows.STATUS_INVALID_PARAMETER) ||
		errors.Is(err, windows.STATUS_NOT_SUPPORTED)
}

// removeOldWay is the delete every Windows file system has: the read-only
// attribute comes off first, and the name goes when the last handle closes.
func (d *strictDir) removeOldWay(name string, options uint32) error {
	h, err := d.openAt("remove", name, strictOpen{
		access:      windows.DELETE | windows.FILE_READ_ATTRIBUTES | windows.FILE_WRITE_ATTRIBUTES,
		disposition: windows.FILE_OPEN,
		options:     options | windows.FILE_OPEN_REPARSE_POINT,
	})
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	refuse := func(err error) error { return &fs.PathError{Op: "remove", Path: d.at(name), Err: err} }
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return refuse(err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_READONLY != 0 {
		// The times are zero, which leaves them as they are.
		basic := struct {
			times      [4]int64
			attributes uint32
			_          uint32
		}{attributes: info.FileAttributes &^ windows.FILE_ATTRIBUTE_READONLY}
		if basic.attributes == 0 {
			basic.attributes = windows.FILE_ATTRIBUTE_NORMAL
		}
		if err := windows.SetFileInformationByHandle(h, windows.FileBasicInfo,
			(*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); err != nil {
			return refuse(err)
		}
	}
	gone := byte(1)
	if err := windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &gone, 1); err != nil {
		return refuse(err)
	}
	return nil
}

// rename moves name to toName in to. Unless replace is true it never replaces
// anything. A folder with something open in it is refused with ERROR_ACCESS_DENIED,
// as by os.Rename: the trash tells by it that a worktree is in use
// (worktree_trash_windows.go), so the newer rename, which may differ there, is asked
// only to replace a file, which it can do while something reads the old one.
func (d *strictDir) rename(name string, to *strictDir, toName string, replace bool) error {
	refuse := func(err error) error {
		var status windows.NTStatus
		if errors.As(err, &status) {
			err = status.Errno()
		}
		return &os.LinkError{Op: "rename", Old: d.at(name), New: to.at(toName), Err: err}
	}
	for _, n := range []string{name, toName} {
		if err := strictNameError(n); err != nil {
			return refuse(err)
		}
	}
	// FILE_RENAME_INFORMATION
	var info struct {
		flags     uint32
		folder    windows.Handle
		nameBytes uint32
		name      [windows.MAX_PATH]uint16
	}
	utf16Name, err := windows.UTF16FromString(toName)
	if err != nil {
		return refuse(err)
	}
	if len(utf16Name) > len(info.name) {
		return refuse(windows.ERROR_FILENAME_EXCED_RANGE)
	}
	info.nameBytes = uint32(copy(info.name[:], utf16Name)-1) * 2
	h, err := d.openAt("rename", name, strictOpen{
		access:      windows.DELETE,
		disposition: windows.FILE_OPEN,
		options:     windows.FILE_OPEN_REPARSE_POINT,
	})
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	move := func(class, flags uint32) error {
		return to.onHandle(func(folder windows.Handle) error {
			info.flags, info.folder = flags, folder
			var status windows.IO_STATUS_BLOCK
			return windows.NtSetInformationFile(h, &status, (*byte)(unsafe.Pointer(&info)),
				uint32(unsafe.Sizeof(info)), class)
		})
	}
	if replace {
		err = move(fileRenameInformationEx, windows.FILE_RENAME_REPLACE_IF_EXISTS|
			windows.FILE_RENAME_POSIX_SEMANTICS|windows.FILE_RENAME_IGNORE_READONLY_ATTRIBUTE)
		if isUnknownToFileSystem(err) {
			err = move(windows.FileRenameInformation, windows.FILE_RENAME_REPLACE_IF_EXISTS)
		}
	} else {
		err = move(windows.FileRenameInformation, 0)
	}
	if err != nil {
		return refuse(err)
	}
	return nil
}

// lstat says what name is, itself.
func (d *strictDir) lstat(name string) (strictEntry, error) {
	h, err := d.openAt("lstat", name, strictOpen{
		access:      windows.FILE_READ_ATTRIBUTES,
		disposition: windows.FILE_OPEN,
		options:     windows.FILE_OPEN_REPARSE_POINT,
	})
	if err != nil {
		return strictEntry{}, err
	}
	defer windows.CloseHandle(h)
	refuse := func(err error) (strictEntry, error) {
		return strictEntry{}, &fs.PathError{Op: "lstat", Path: d.at(name), Err: err}
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return refuse(err)
	}
	e := strictEntry{name: name, size: int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow),
		modified: time.Unix(0, info.LastWriteTime.Nanoseconds())}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		e.kind = strictFolder
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		var tag struct{ attributes, reparseTag uint32 }
		if err := windows.GetFileInformationByHandleEx(h, windows.FileAttributeTagInfo,
			(*byte)(unsafe.Pointer(&tag)), uint32(unsafe.Sizeof(tag))); err != nil {
			return refuse(err)
		}
		if tag.reparseTag&reparseTagNameSurrogate != 0 {
			e.kind = strictLink
		}
	}
	return e, nil
}

// readEntries lists d. The listing itself says what each name is, except for a
// reparse point, whose tag says whether it is a link.
func (d *strictDir) readEntries() ([]strictEntry, error) {
	found, err := d.f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	entries := make([]strictEntry, 0, len(found))
	for _, e := range found {
		info, ierr := e.Info()
		if ierr != nil {
			return nil, ierr
		}
		attrs, ok := info.Sys().(*syscall.Win32FileAttributeData)
		if !ok || attrs.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			entry, lerr := d.lstat(e.Name())
			if errors.Is(lerr, fs.ErrNotExist) {
				continue
			}
			if lerr != nil {
				return nil, lerr
			}
			entries = append(entries, entry)
			continue
		}
		entry := strictEntry{name: e.Name(), size: info.Size(), modified: info.ModTime()}
		if attrs.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
			entry.kind = strictFolder
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// makeOwnerWritable does nothing on Windows: a folder's read-only attribute never
// keeps what is in it from being removed.
func (d *strictDir) makeOwnerWritable() error { return nil }

// setModTime gives f, the open file that is called name in d, the modification time t.
func (d *strictDir) setModTime(f *os.File, _ string, t time.Time) error {
	conn, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var timeErr error
	at := windows.NsecToFiletime(t.UnixNano())
	if err := conn.Control(func(h uintptr) { timeErr = windows.SetFileTime(windows.Handle(h), nil, nil, &at) }); err != nil {
		return err
	}
	return timeErr
}

// fileLinkCount is how many names the open file f has.
func fileLinkCount(f *os.File) (uint64, error) {
	conn, err := f.SyscallConn()
	if err != nil {
		return 0, err
	}
	var info windows.ByHandleFileInformation
	var callErr error
	if err := conn.Control(func(h uintptr) {
		callErr = windows.GetFileInformationByHandle(windows.Handle(h), &info)
	}); err != nil {
		return 0, err
	}
	return uint64(info.NumberOfLinks), callErr
}
