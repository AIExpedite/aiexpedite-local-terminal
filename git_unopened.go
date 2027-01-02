// File: git_unopened.go
// -----------------------------------------------------------------------------
// What git could not read is not clean.
//
// git leaves a folder that it cannot open out of what it lists, warns about it on
// stderr, and ends as if nothing was wrong. So a worktree whose only new work is in
// such a folder reads like one without any. That is a folder whose name Windows
// reserves (`aux`) or takes another way (`build.`), and on Linux and macOS one that
// belongs to another user, as a container leaves them behind.
//
// Every status that somebody acts on is read through here: a removal and its look
// after the move into the trash, a submodule, a review, an ensure and a snapshot. A
// folder that git ignores counts for none of them, whether it can be opened or not.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// unopenedFolderError is a folder that git could not open, as git names it: relative to
// the top of the checkout, and ending in a slash.
type unopenedFolderError struct {
	folder string
	// inSubmodule: it is in a submodule of the checkout, whose files no discard gives up.
	inSubmodule bool
}

func (e *unopenedFolderError) Error() string {
	return fmt.Sprintf("git could not open %s, so what is in it is unknown", strings.TrimSuffix(e.folder, "/"))
}

// in is e for who looks at a checkout that has the one e is about at path.
func (e *unopenedFolderError) in(path string) *unopenedFolderError {
	return &unopenedFolderError{strings.TrimSuffix(path, "/") + "/" + e.folder, true}
}

// unopenedFolderOf is the folder that err says git could not open, or nil.
func unopenedFolderOf(err error) *unopenedFolderError {
	var unopened *unopenedFolderError
	if errors.As(err, &unopened) {
		return unopened
	}
	return nil
}

// unopenedFolderDetail is the sentence for the owner of a worktree that is kept because of
// unopened.
func unopenedFolderDetail(unopened *unopenedFolderError) string {
	detail := unopened.Error() + ". Rename it, or give yourself access to it, and choose Check again."
	if unopened.inSubmodule {
		return detail
	}
	return detail + " Or review the worktree and discard it."
}

// gitWarnsOfUnopened is the environment in which git's warning can be read: it is
// translated otherwise.
const gitWarnsOfUnopened = "LC_ALL=C"

// unopenedFoldersIn is the folders that git's stderr warns about.
func unopenedFoldersIn(errOut string) []string {
	var folders []string
	for _, line := range strings.Split(errOut, "\n") {
		if _, warned, found := strings.Cut(line, "could not open directory '"); found {
			end := strings.LastIndex(warned, "': ")
			if end < 0 {
				end = len(warned)
			}
			folders = append(folders, warned[:end])
		}
	}
	return folders
}

// unopenedFolderErrorOf is the error of a git call that ended well in dir with args, and
// wrote errOut: the first folder it could not open and does not ignore, or nil. git is
// asked which it ignores only when it warned.
func unopenedFolderErrorOf(ctx context.Context, dir string, args []string, errOut string) error {
	folders := unopenedFoldersIn(errOut)
	if len(folders) == 0 {
		return nil
	}
	ignored, _, err := wtRunGitFull(ctx, dir, wtGitTimeout, wtReadOnlyGitEnv, strings.Join(folders, "\x00")+"\x00",
		append(placeOptionsOf(args), "check-ignore", "-z", "--stdin")...)
	if wtGitTimedOut(err) {
		return err
	}
	// It fails when it ignores none of them, and what it did not say counts.
	for _, folder := range folders {
		if err != nil || !slices.Contains(splitNul(ignored), folder) {
			return &unopenedFolderError{folder: folder}
		}
	}
	return nil
}

// placeOptionsOf is the options in args that say where the repository and its files are.
func placeOptionsOf(args []string) []string {
	return slices.DeleteFunc(slices.Clone(splitGitArgs(args).options), func(option string) bool {
		return !strings.HasPrefix(option, "--git-dir=") && !strings.HasPrefix(option, "--work-tree=")
	})
}

// wtGitStatus is wtGitReadRaw for a status. A folder that git could not open is an
// unopenedFolderError, beside what git said of the rest. One with a path that is only too
// long for git on Windows is opened, whatever the repository says of such paths.
func wtGitStatus(ctx context.Context, dir string, args ...string) (string, error) {
	env := append(slices.Clone(wtReadOnlyGitEnv), gitWarnsOfUnopened)
	out, errOut, err := wtRunGitFull(ctx, dir, wtGitTimeout, env, "", append([]string{"-c", "core.longpaths=true"}, args...)...)
	if err == nil {
		err = unopenedFolderErrorOf(ctx, dir, args, errOut)
	}
	return out, err
}
