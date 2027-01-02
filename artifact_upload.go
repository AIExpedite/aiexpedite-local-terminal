// File: artifact_upload.go
// -----------------------------------------------------------------------------
// The files a scan found, and opening them for upload.
//
// WHY. A scan (artifact_scan_walk.go) looks at names. Before the files it found are
// read, whatever still works in the folder can swap one of them, or a folder on the
// way to it, for a link, or give a file from outside the folder a second name in
// it. This app runs as the person, so it would then upload what that process may
// not even be able to read itself.
//
// So a scan's answer is only a list of names to try. The folder is opened once,
// before the scan looks into it, and every file is opened from there, through no
// link. What was opened is judged, and what was opened is what is uploaded.
// -----------------------------------------------------------------------------

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// maxUploadFileSize is the largest file that is uploaded. A variable for tests.
var maxUploadFileSize int64 = 100 * 1024 * 1024

// errArtifactOld refuses a file that no scan would have kept.
var errArtifactOld = errors.New("was last changed before this run started")

// foundArtifacts is the media a scan found in a folder, which is held open until
// Close. The zero value found nothing.
type foundArtifacts struct {
	folder *strictDir
	// paths are the names the scan saw, as full paths in the folder. Nothing has
	// been opened by them.
	paths []string
	// since is when the oldest file worth uploading was written. Zero: any.
	since time.Time
}

// Close closes the folder. Closing a nil one does nothing.
func (a *foundArtifacts) Close() {
	if a != nil {
		a.folder.Close()
	}
}

// open opens the file the scan saw at path. What is there now must still be a file
// it would have kept: reached through no link, with no second name, and changed
// since the run started. Anything else is a *strictRefusal.
func (a *foundArtifacts) open(path string) (*os.File, fs.FileInfo, error) {
	rel, err := filepath.Rel(a.folder.path, path)
	if err != nil {
		return nil, nil, err
	}
	holder := a.folder
	if within := filepath.Dir(rel); within != "." {
		if holder, err = a.folder.below(within); err != nil {
			return nil, nil, err
		}
		defer holder.Close()
	}
	file, info, err := holder.openFile(filepath.Base(rel))
	if err != nil {
		return nil, nil, err
	}
	if info.ModTime().Before(a.since) {
		_ = file.Close()
		return nil, nil, &strictRefusal{path, errArtifactOld}
	}
	return file, info, nil
}

// isRefusedArtifact reports whether err is about what was found in a file's place
// rather than about reading or sending it.
func isRefusedArtifact(err error) bool {
	var refused *strictRefusal
	return errors.As(err, &refused)
}

func uploadTooLarge(size int64) error {
	return fmt.Errorf("file too large: %d bytes (max %d)", size, maxUploadFileSize)
}
