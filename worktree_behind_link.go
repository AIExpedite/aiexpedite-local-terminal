// File: worktree_behind_link.go
// -----------------------------------------------------------------------------
// Files that are in a worktree only through a link.
//
// Git for Windows reads a junction as if it were a folder, so it lists the files of the
// folder that the link leads to, which can be a person's own documents. They are not the
// worktree's: a removal deletes the link and nothing behind it. So an answer names the
// link, once, and a snapshot leaves it out. What git shows of a link that it knows as one,
// as on macOS and Linux, is the link itself already.
// -----------------------------------------------------------------------------

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// gitReadsThrough reports whether the folder at path is a link that git goes into. A test
// seam: a test counts the looks at the disk.
var gitReadsThrough = func(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && isWorktreeLink(info, path)
}

// linksIn finds the links on the way to paths below root. It asks the disk once about each
// folder, however many files of it git lists.
type linksIn struct {
	root  string
	links []string          // those found, in the order they were met
	inner []string          // those of links that lead to a folder below root itself
	above map[string]string // of a folder: the link that it is, or is behind; "" for none
}

func newLinksIn(root string) *linksIn {
	return &linksIn{root: root, above: map[string]string{}}
}

// to is the link that rel, a path as git lists it, is behind, or "". A path that ends in a
// slash can be the link itself.
func (l *linksIn) to(rel string) string {
	i := strings.LastIndexByte(rel, '/')
	if i <= 0 || runtime.GOOS != "windows" {
		return ""
	}
	folder := rel[:i]
	link, known := l.above[folder]
	if !known {
		if link = l.to(folder); link == "" && gitReadsThrough(filepath.Join(l.root, filepath.FromSlash(folder))) {
			link = folder
			l.links = append(l.links, link)
			if l.leadsInside(link) {
				l.inner = append(l.inner, link)
			}
		}
		l.above[folder] = link
	}
	return link
}

// leadsInside reports whether what is behind link is deleted with root.
func (l *linksIn) leadsInside(link string) bool {
	root, rerr := linkRealPath(l.root)
	target, terr := linkRealPath(filepath.Join(l.root, filepath.FromSlash(link)))
	return rerr == nil && terr == nil && isPathWithin(root, target)
}

// foldEntries is entries with one for each link in place of those of the files behind it.
func (l *linksIn) foldEntries(entries []statusEntry) []statusEntry {
	var folded []statusEntry
	named := map[string]bool{}
	for _, e := range entries {
		link := l.to(e.path)
		if link == "" || e.foreign {
			folded = append(folded, e)
			continue
		}
		// Moved there from a place of the worktree's own. A copy left that as it is.
		if e.from != "" && strings.Contains(e.line[:2], "R") && l.to(e.from) == "" {
			folded = append(folded, statusEntry{line: "D  " + e.from, path: e.from})
		}
		if !named[link] {
			named[link] = true
			folded = append(folded, statusEntry{line: untrackedEntry + link, path: link})
		}
	}
	return folded
}

// foldLines is foldEntries of entries that are two letters, a space and the path.
func (l *linksIn) foldLines(lines []string) []string {
	var entries []statusEntry
	for _, line := range lines {
		e := statusEntry{line: line}
		if len(line) > len(untrackedEntry) {
			e.path = line[len(untrackedEntry):]
		}
		entries = append(entries, e)
	}
	return linesOf(l.foldEntries(entries))
}

func linesOf(entries []statusEntry) (lines []string) {
	for _, e := range entries {
		lines = append(lines, e.line)
	}
	return lines
}

// without is paths without those behind a link.
func (l *linksIn) without(paths []string) []string {
	return slices.DeleteFunc(paths, func(p string) bool { return l.to(p) != "" })
}

// notes tell a person what becomes of the links that were found.
func (l *linksIn) notes() (notes []string) {
	outside := slices.DeleteFunc(slices.Clone(l.links), func(link string) bool { return slices.Contains(l.inner, link) })
	if note := linksNote(outside); note != "" {
		notes = append(notes, note)
	}
	switch len(l.inner) {
	case 0:
	case 1:
		notes = append(notes, l.inner[0]+" is a link to another folder inside this one, which is deleted with it")
	default:
		notes = append(notes, someNames(l.inner)+" are links to other folders inside this one, which are deleted with it")
	}
	return notes
}

// linksNote tells a person what becomes of links that lead out of the folder, "" when
// there are none.
func linksNote(links []string) string {
	switch len(links) {
	case 0:
		return ""
	case 1:
		return links[0] + " is a link to a folder somewhere else. Only the link is deleted with this folder, and nothing behind it"
	}
	return fmt.Sprintf("%s are links to folders somewhere else. Only the links are deleted with this folder, and nothing behind them", someNames(links))
}

// someNames is the first names of a list, and how many more there are.
func someNames(names []string) string {
	const shown = 5
	if len(names) > shown {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:shown], ", "), len(names)-shown)
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
