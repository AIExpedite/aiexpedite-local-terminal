// File: worktree_same_folder.go
// -----------------------------------------------------------------------------
// Two paths, one folder.
//
// The server names a worktree under the computer's Default working directory as
// the owner wrote it. git writes the path of a worktree resolved, in its list and
// in its records. When that directory goes through a link (a junction on Windows,
// a symlink elsewhere) the two texts differ, so a comparison of texts says git
// has no worktree where it has one. Every comparison of a path of git's with a
// path of ours asks sameFolder; an answer to the server keeps the server's own
// spelling (worktreeUnderRoot, pathInside).
//
// The path policy is not touched: no part of a path BELOW the root may be a link
// (checkWorktreePathLinkFree).
// -----------------------------------------------------------------------------

package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// sameFolder reports whether a and b are one folder. Two that exist are what the
// system says (folderIdentity), which sees through links, short names and substituted
// drives. Two files, and two that do not exist, are one when they have the same name in
// the same folder: a second name of a file (a hard link) makes no folder another's.
// Equal texts touch no disk.
func sameFolder(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a, b = filepath.Clean(a), filepath.Clean(b)
	for {
		if pathIdentityKey(a) == pathIdentityKey(b) {
			return true
		}
		ai, aerr := identifyFolder(a)
		bi, berr := identifyFolder(b)
		switch {
		case aerr == nil && berr == nil:
			return ai.is(bi)
		case aerr == nil && errors.Is(berr, fs.ErrNotExist), berr == nil && errors.Is(aerr, fs.ErrNotExist):
			return false
		}
		if !sameName(a, b) {
			return false
		}
		aUp, bUp := filepath.Dir(a), filepath.Dir(b)
		if aUp == a || bUp == b {
			return false
		}
		a, b = aUp, bUp
	}
}

// sameName reports whether the last names of a and b are equal. Compared first
// where git may list a person's own worktree on a share that is not connected,
// whose look-up takes seconds.
func sameName(a, b string) bool {
	return pathIdentityKey(filepath.Base(a)) == pathIdentityKey(filepath.Base(b))
}

// pathInside returns p as it is spelled under base, when p is base or inside it
// in any spelling.
func pathInside(base, p string) (string, bool) {
	p = filepath.Clean(p)
	if isPathWithin(base, p) {
		return p, true
	}
	rel := ""
	for cur := p; ; {
		if sameFolder(cur, base) {
			return filepath.Join(base, rel), true
		}
		up := filepath.Dir(cur)
		if up == cur {
			return "", false
		}
		rel, cur = filepath.Join(filepath.Base(cur), rel), up
	}
}

// worktreeUnderRoot spells p, the path of a worktree as git wrote it, under root
// when it is one of root's own: `<X>/aixwt/<feature>/<repo>` with X the folder
// root is. Any other path comes back as it is.
func worktreeUnderRoot(root, p string) string {
	if isPathWithin(root, p) {
		return p
	}
	feature := filepath.Dir(p)
	aixwt := filepath.Dir(feature)
	if !sameName(aixwt, worktreeRootSegment) || !sameFolder(filepath.Dir(aixwt), root) {
		return p
	}
	return filepath.Join(root, worktreeRootSegment, filepath.Base(feature), filepath.Base(p))
}

// joinFromFolder resolves rel, a relative path that git wrote for the folder dir.
// git means dir's real place, and `..` read from a spelling through a link leads
// somewhere else, so that is taken where the text leads nowhere.
func joinFromFolder(dir, rel string) string {
	joined := filepath.Join(dir, rel)
	if _, err := os.Lstat(joined); err == nil {
		return joined
	}
	return filepath.Join(resolveWorktreeRootLinks(dir), rel)
}
