// File: worktree_snapshot_names.go
// -----------------------------------------------------------------------------
// Files in a snapshot whose names Windows reserves.
//
// `some-command > nul`, written for cmd and run in Git Bash, makes a real file called
// nul. git lists it and can neither read it nor take its name into a tree, so `git add`
// fails, and with it every snapshot of the folder. Such a file is saved beside its place
// as aix-unsafe-name.nul.saved, with its bytes as they are. Nothing is changed in the
// worktree, and git's own refusal of such names (core.protectNTFS) stays on.
//
// One that git ignores and its owner declared keeps the folder instead: under another
// name a restore would bring it back as a file that git does not ignore.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"path"
	"runtime"
	"slices"
	"strings"
)

// maxSavedUnderOtherNames is how many such files one snapshot takes.
const maxSavedUnderOtherNames = 20

// savedFile is a file of the worktree that the snapshot holds under another name.
type savedFile struct {
	path string // where it is, slash-separated
	as   string // its name in the snapshot
	size int64
	sum  string // SHA-256 of its bytes
}

// windowsReservesName reports whether Windows gives name, one element of a path, a
// meaning of its own: a device, or a name whose last dots or spaces it takes off.
func windowsReservesName(name string) bool {
	if strings.TrimRight(name, ". ") != name {
		return true
	}
	base, _, _ := strings.Cut(strings.ToUpper(name), ".")
	base = strings.TrimRight(base, " ")
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	digit, isPort := strings.CutPrefix(base, "COM")
	if !isPort {
		digit, isPort = strings.CutPrefix(base, "LPT")
	}
	return isPort && slices.Contains(strings.Split("0123456789¹²³", ""), digit)
}

// windowsReservesPath reports whether this is Windows and it reserves an element of rel.
func windowsReservesPath(rel string) bool {
	return runtime.GOOS == "windows" && slices.ContainsFunc(strings.Split(rel, "/"), windowsReservesName)
}

// reservedNameError is a failed `git add` beside a file whose name Windows reserves.
type reservedNameError struct {
	name string
	err  error // git's
}

func (e *reservedNameError) Error() string { return e.err.Error() }
func (e *reservedNameError) Unwrap() error { return e.err }

// reservedNameNote is what a person can do about such a file, as a sentence to add.
func reservedNameNote(err error) string {
	var re *reservedNameError
	if !errors.As(err, &re) {
		return ""
	}
	return fmt.Sprintf(". '%s' is a name Windows reserves. Delete or rename it (the Explorer cannot; rm in Git Bash can), then choose Check again", re.name)
}

// addAllItCan runs the `git add` that failed with addErr once more for the files git can
// take. nil means that it took those, and saveUnderOtherNames has to see to the rest.
func (c snapshotGitCall) addAllItCan(ctx context.Context, addErr error, leaveOut []string) error {
	if runtime.GOOS != "windows" || wtGitTimedOut(addErr) {
		return addErr
	}
	// Without that setting, which an install of git need not have, git asks Windows for the
	// file by its name, finds none and ends, whatever --ignore-errors says.
	_, err := c.run(ctx, slices.Concat([]string{"-c", "core.fscache=true", "add", "-A", "--ignore-errors", "--", "."}, leaveOut)...)
	if err == nil || wtGitTimedOut(err) {
		return err
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil
	}
	return addErr
}

// saveUnderOtherNames puts the files that `git add` left out of the index copy into it,
// each beside its place. room is how many bytes they may have together. It answers addErr
// when anything else was left out, except behind links: then the snapshot is not whole.
func (c snapshotGitCall) saveUnderOtherNames(ctx context.Context, addErr error, links []string, room int64) ([]savedFile, error) {
	out, err := c.run(ctx, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=dirty")
	if err != nil {
		return nil, err
	}
	var left []string
	for _, rec := range splitNul(withoutBehind(c.dir, links, unsavedStatusEntries(out))) {
		p, untracked := strings.CutPrefix(rec, "?? ")
		if !untracked || !windowsReservesName(path.Base(p)) {
			return nil, addErr
		}
		left = append(left, p)
	}
	if len(left) == 0 {
		return nil, nil
	}
	if len(left) > maxSavedUnderOtherNames {
		return nil, &reservedNameError{left[0], addErr}
	}

	if out, err = c.run(ctx, "ls-files", "-z"); err != nil {
		return nil, err
	}
	taken := map[string]bool{}
	for _, p := range splitNul(out) {
		taken[strings.ToLower(p)] = true
	}
	var files []savedFile
	var entries, hidden strings.Builder
	for _, p := range left {
		f, raw, err := readForSaving(c.dir, p, room)
		if err != nil {
			return nil, &reservedNameError{p, addErr}
		}
		room -= f.size
		if f.as, err = freeSavedName(c.dir, p, taken); err != nil {
			return nil, err
		}
		store := c
		store.stdin = string(raw)
		id, err := store.value(ctx, "hash-object", "-w", "--stdin")
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&entries, "100644 %s 0\t%s\x00", id, f.as)
		hidden.WriteString(f.as + "\x00")
		files = append(files, f)
	}
	put := c
	put.stdin = entries.String()
	if _, err := put.run(ctx, "update-index", "-z", "--index-info"); err != nil {
		return nil, err
	}
	// Nothing is on the disk under these names, which is no deletion.
	put.stdin = hidden.String()
	_, err = put.run(ctx, "update-index", "-z", "--skip-worktree", "--stdin")
	return files, err
}

// readForSaving reads the regular file at rel in root, through no link.
func readForSaving(root, rel string, limit int64) (savedFile, []byte, error) {
	parent, name, err := openStrictParent(root, rel)
	if err != nil {
		return savedFile{}, nil, err
	}
	defer parent.Close()
	raw, _, err := parent.readFile(name, limit)
	if err != nil {
		return savedFile{}, nil, err
	}
	sum := sha256.Sum256(raw)
	return savedFile{path: rel, size: int64(len(raw)), sum: hex.EncodeToString(sum[:])}, raw, nil
}

// freeSavedName is the name for the file at rel in the snapshot, one that nothing in the
// index or on the disk has, and takes it.
func freeSavedName(root, rel string, taken map[string]bool) (string, error) {
	folder, name := path.Split(rel)
	for n := 1; ; n++ {
		as := folder + "aix-unsafe-name." + name + ".saved"
		if n > 1 {
			as = fmt.Sprintf("%saix-unsafe-name.%s.%d.saved", folder, name, n)
		}
		there, err := isOnDisk(root, as)
		if err != nil {
			return "", err
		}
		if !there && !taken[strings.ToLower(as)] {
			taken[strings.ToLower(as)] = true
			return as, nil
		}
	}
}

// changedSinceSaved is the first of files that no longer holds at root what was saved of
// it, or "".
func changedSinceSaved(root string, files []savedFile) (string, error) {
	for _, f := range files {
		now, _, err := readForSaving(root, f.path, f.size)
		var larger *strictTooLargeError
		if errors.Is(err, fs.ErrNotExist) || errors.As(err, &larger) {
			return f.path, nil
		}
		if err != nil {
			return "", err
		}
		if now.sum != f.sum {
			return f.path, nil
		}
	}
	return "", nil
}

// isSaved reports whether rec, an entry of `git status`, is one of files.
func isSaved(rec string, files []savedFile) bool {
	return slices.ContainsFunc(files, func(f savedFile) bool { return rec == "?? "+f.path })
}
