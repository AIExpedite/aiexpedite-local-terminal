// File: work_folder.go
// -----------------------------------------------------------------------------
// Which folder a session was started in.
//
// WHY. Antigravity, OpenCode and Muse Code start a new process for every turn,
// with the permissions the session was started with, and hours can lie between
// two turns. A path does not say which folder that was: whatever works next to it
// can rename the folder and put a link, or another folder, in its place. So a
// session remembers the folder itself, and a turn runs there or not at all. What a
// session wrote is looked for in that same folder (artifact_upload.go).
//
// Checking that the path is still inside some other path is not enough, and is not
// done: both would be looked up again, and both can have been replaced.
// -----------------------------------------------------------------------------

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
)

// workFolder is the folder a session was started in.
type workFolder struct {
	// path is where it was then, the links on the way to it followed.
	path     string
	identity folderIdentity
}

// workFolderReplacedError refuses work in a folder that is not where it was. A
// person reads it in the chat.
type workFolderReplacedError struct{ path string }

func (e *workFolderReplacedError) Error() string {
	return fmt.Sprintf("%s is no longer the folder this session was started in: that folder was moved, deleted or replaced. Start a new session to work there", e.path)
}

// openWorkFolder is the folder at path, for a session that starts there now. The
// person's computer or the server named it, so links on the way are followed.
func openWorkFolder(path string) (workFolder, error) {
	resolved, err := followFolderLinks(path)
	if err != nil {
		return workFolder{}, fmt.Errorf("cwd %q symlink resolution failed: %w", path, err)
	}
	identity, err := identifyFolder(resolved)
	if err != nil {
		return workFolder{}, fmt.Errorf("cwd %q cannot be opened: %w", path, err)
	}
	return workFolder{path: resolved, identity: identity}, nil
}

// folderNow is the folder at path for work that starts there at once: what that
// work wrote is then looked for in this folder only. One that cannot be identified
// is never the folder that is there later.
func folderNow(path string) workFolder {
	if path == "" {
		return workFolder{}
	}
	identity, _ := identifyFolder(path)
	return workFolder{path: path, identity: identity}
}

// open opens the folder, or refuses when its path names another one by now.
func (w workFolder) open(how func(path string) (*strictDir, error)) (*strictDir, error) {
	d, err := how(w.path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errStrictNotFolder) {
		return nil, &workFolderReplacedError{w.path}
	}
	if err != nil {
		return nil, err
	}
	now, err := d.identity()
	if err == nil && !now.is(w.identity) {
		err = &workFolderReplacedError{w.path}
	}
	if err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// check looks whether the folder is still where it was.
func (w workFolder) check() error {
	d, err := w.open(openStrictBase)
	d.Close()
	return err
}

// start starts cmd in the folder, looked at again right before. A caller that does
// more for the process than start it holds the folder all the while (hold).
func (w workFolder) start(cmd *exec.Cmd) error {
	if err := w.check(); err != nil {
		return err
	}
	cmd.Dir = w.path
	return cmd.Start()
}
