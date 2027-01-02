//go:build windows

package main

import (
	"context"
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

// gitProcessIDs is the process number of every running git. One list names them all,
// those of other users and of an administrator too.
func gitProcessIDs(context.Context) ([]int32, error) {
	list, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(list)
	var pids []int32
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(list, &e); err == nil; err = windows.Process32Next(list, &e) {
		if isGitProgramName(windows.UTF16ToString(e.ExeFile[:])) {
			pids = append(pids, int32(e.ProcessID))
		}
	}
	if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		err = nil
	}
	return pids, err
}

// gitProcessEnded reports whether the process has ended, and its files are closed. The
// list names one for a moment longer.
func gitProcessEnded(_ context.Context, pid int32) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return processStartTokenErrGone(err)
	}
	defer windows.CloseHandle(h)
	ended, err := windows.WaitForSingleObject(h, 0)
	return err == nil && ended == windows.WAIT_OBJECT_0
}
