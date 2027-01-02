//go:build windows

// File: work_folder_windows.go

package main

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

// followFolderLinks is the path of the folder that path leads to, with no link in it:
// a link is what a hold does not keep in place. Go follows symlinks but no junction. It
// leaves one at the end as it is, and one on the way is an error to it, so then Windows
// is asked. Any other path keeps the spelling it was given, its drive letter too.
func followFolderLinks(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		info, lerr := os.Lstat(resolved)
		if lerr != nil || !isWorktreeLink(info, resolved) {
			return resolved, lerr
		}
	}
	real, rerr := realDirPath(path)
	if rerr != nil && err != nil {
		return "", err
	}
	return real, rerr
}

// hold checks that the folder is still where it was, and keeps it there until
// letGo. Windows refuses to rename or delete a folder, and every folder above it,
// while it is open without that being shared. A process needs the hold for more
// than its start: it is created suspended, and looks its folder up by path itself
// once it runs. From then on its own folder is held like this anyway, so the hold
// is in the way of nothing the process was not in the way of.
func (w workFolder) hold() (letGo func(), err error) {
	d, err := w.open(openWithoutSharingDeletion)
	if err != nil {
		return nil, err
	}
	return d.Close, nil
}

// openWithoutSharingDeletion waits a moment for a program that has the folder open
// for deletion or renaming (a virus scanner does, briefly).
func openWithoutSharingDeletion(path string) (*strictDir, error) {
	for tries := 0; ; tries++ {
		f, err := openStrictBaseShared(path, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
		if err == nil {
			return &strictDir{f: f, path: path}, nil
		}
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) || tries == 20 {
			return nil, err
		}
		time.Sleep(50 * time.Millisecond)
	}
}
