//go:build !windows

// File: work_folder_other.go

package main

import "path/filepath"

// followFolderLinks is path with every symlink on the way to it, and at its end,
// followed.
func followFolderLinks(path string) (string, error) { return filepath.EvalSymlinks(path) }

// hold checks that the folder is still where it was. Nothing here can keep it
// there, so start looks again right before the process starts.
func (w workFolder) hold() (letGo func(), err error) {
	return func() {}, w.check()
}
