//go:build windows

// File: worktree_discard_windows.go
// -----------------------------------------------------------------------------
// When a file last changed, on Windows (worktree_discard.go, markFiles).
// -----------------------------------------------------------------------------

package main

import (
	"strconv"
	"unsafe"

	"golang.org/x/sys/windows"
)

// fileChangeStamp is when the file at path last changed, its contents or anything
// else about it. Setting its modification time back is such a change. "" when it
// cannot be read. A FAT volume keeps no such time.
func fileChangeStamp(path string) string {
	name, err := windows.UTF16PtrFromString(extendedLengthPath(path))
	if err != nil {
		return ""
	}
	h, err := windows.CreateFile(name, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	// FILE_BASIC_INFO, which x/sys does not declare.
	var info struct {
		created, accessed, written, changed int64
		attributes, _                       uint32
	}
	if err := windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return ""
	}
	return strconv.FormatInt(info.changed, 10)
}
