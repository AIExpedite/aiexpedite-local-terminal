// File: git_submodules.go
// -----------------------------------------------------------------------------
// What changed in a checkout that has submodules, without git going into them.
//
// WHY. `git status` goes into every submodule by itself: it starts another git in the
// folder, which finds its repository by the `.git` there. But a submodule is no more
// than a path the index holds with a commit. Whatever works in a worktree can record
// one, or replace the `.git` of one, and have a repository of its own looked into,
// whose settings name programs for git to run (git_repository.go).
//
// HOW. git is always told to stay out (--ignore-submodules=dirty). It still shows a
// submodule that is at another commit. What is IN one is asked here, one repository at a
// time and each as the one the main repository knows. A repository it does not know is
// foreign: never looked into, and named to the caller, because nobody can say what would
// be lost with it.
//
// The settings can tell git to leave submodules out of a status
// (`submodule.<name>.ignore`). Where a caller wants git's own answer, that is done here
// too.
// -----------------------------------------------------------------------------

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// statusEntry is one entry of `git status --porcelain`.
type statusEntry struct {
	line string // as git writes it: two columns, a space, the path
	path string // the path, a rename's new one; "" when it did not parse
	from string // a rename's or a copy's old path
	// foreign: git shows nothing there, and it is a repository the main one does not know.
	foreign bool
}

// unmerged reports whether the entry is a conflict. Its columns are the two sides then,
// and not the index and the files.
func (e statusEntry) unmerged() bool {
	columns := e.line[:2]
	return strings.Contains(columns, "U") || columns == "AA" || columns == "DD"
}

// worktreeStatus is `git status --porcelain` of the checkout at dir, with what changed in
// its submodules. untracked: new files count, in all of them. asConfigured: what the
// settings leave out of a submodule is left out. An unopenedFolderError comes with the
// entries of the rest (git_unopened.go).
func worktreeStatus(ctx context.Context, dir string, untracked, asConfigured bool) ([]statusEntry, error) {
	files := "--untracked-files=no"
	if untracked {
		files = "--untracked-files=all"
	}
	out, err := wtGitStatus(ctx, dir, "status", "--porcelain", files, "--ignore-submodules=dirty")
	unopened := unopenedFolderOf(err)
	if err != nil && unopened == nil {
		return nil, err
	}
	var entries []statusEntry
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			e := statusEntry{line: line}
			if path, ok := parsePorcelainStatusPath(line); ok {
				e.path = path
				if first, _, _ := splitPorcelainPathToken(line[3:]); first != path {
					e.from = first
				}
			}
			entries = append(entries, e)
		}
	}
	entries, err = withSubmoduleChanges(ctx, dir, entries, untracked, asConfigured)
	if unopened != nil && (err == nil || unopenedFolderOf(err) != nil) {
		err = unopened
	}
	return entries, err
}

// worktreeStatusZ is `git status --porcelain=v1 -z --untracked-files=all` of the checkout at
// dir as git prints it, with what the settings have it show of its submodules in front.
// foreign is the folders recorded as submodules where another repository stands.
func worktreeStatusZ(ctx context.Context, dir string) (status string, foreign []string, err error) {
	status, err = wtGitStatus(ctx, dir, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=dirty")
	if err != nil {
		return "", nil, err
	}
	entries, err := withSubmoduleChanges(ctx, dir, splitStatusZ(status), true, true)
	if err != nil {
		return "", nil, err
	}
	var text strings.Builder
	for _, e := range entries {
		text.WriteString(e.line + "\x00")
		if e.from != "" {
			text.WriteString(e.from + "\x00")
		}
		if e.foreign {
			foreign = append(foreign, e.path)
		}
	}
	return text.String(), foreign, nil
}

// splitStatusZ is the entries of a status in the `-z` form, where the old path of a rename
// or a copy follows its entry as a record of its own.
func splitStatusZ(status string) []statusEntry {
	var entries []statusEntry
	for recs := splitNul(status); len(recs) > 0; recs = recs[1:] {
		e := statusEntry{line: recs[0]}
		if len(e.line) > 3 {
			e.path = e.line[3:]
			if strings.ContainsAny(e.line[:2], "RC") && len(recs) > 1 {
				recs = recs[1:]
				e.from = recs[0]
			}
		}
		entries = append(entries, e)
	}
	return entries
}

// withSubmoduleChanges is entries, what git shows of the checkout at dir when it stays out
// of the submodules, with what changed in those. An unopenedFolderError is one in a
// submodule, and comes with the entries too.
func withSubmoduleChanges(ctx context.Context, dir string, entries []statusEntry, untracked, asConfigured bool) ([]statusEntry, error) {
	var inside []statusEntry
	var unopened error
	submodules, err := recordedSubmodules(ctx, dir, "")
	if err != nil {
		return nil, err
	}
	for _, sub := range submodules {
		i := slices.IndexFunc(entries, func(e statusEntry) bool { return e.path == sub })
		if i >= 0 && entries[i].unmerged() {
			continue
		}
		look, err := lookAtSubmodule(ctx, dir, sub, untracked, asConfigured, i >= 0)
		if err != nil {
			return nil, err
		}
		if look.unopened != nil && unopened == nil {
			unopened = look.unopened.in(sub)
		}
		switch {
		case i < 0 && (look.changed || look.foreign):
			inside = append(inside, statusEntry{line: " M " + sub, path: sub, foreign: look.foreign})
		case i < 0:
		case look.changed && entries[i].line[1] == ' ':
			entries[i].line = entries[i].line[:1] + "M" + entries[i].line[2:]
		case look.hidden:
			entries[i].line = entries[i].line[:1] + " " + entries[i].line[2:]
		}
	}
	// An entry with nothing left in either column is none.
	entries = slices.DeleteFunc(entries, func(e statusEntry) bool { return strings.HasPrefix(e.line, "  ") })
	return append(inside, entries...), unopened
}

// submoduleLook is what is said of one submodule, beside the commit it is at.
type submoduleLook struct {
	// changed: it holds changes that count.
	changed bool
	// foreign: what stands there is a repository that the main one does not know.
	foreign bool
	// hidden: the settings leave it out whole, at whatever commit it is.
	hidden bool
	// unopened: a folder in it that git could not open, which counts as a change.
	unopened *unopenedFolderError
}

// lookAtSubmodule looks at the submodule that the checkout at dir has at path. shown says
// that git has an entry for it, so whether it is hidden matters although nothing in it
// changed. The rest is worktreeStatus's.
func lookAtSubmodule(ctx context.Context, dir, path string, untracked, asConfigured, shown bool) (submoduleLook, error) {
	var look submoduleLook
	there, err := isOnDisk(dir, path+"/.git")
	if err != nil {
		return look, err
	}
	if there {
		files := filepath.Join(dir, filepath.FromSlash(path))
		inside, err := worktreeStatus(ctx, files, untracked, asConfigured)
		if errors.Is(err, errForeignGitDir) {
			// A clone that was stopped leaves the `.git` alone: no files, and nobody's
			// repository here.
			look.foreign = !onlyGitFile(files)
		} else if look.unopened = unopenedFolderOf(err); err != nil && look.unopened == nil {
			return look, fmt.Errorf("submodule %s: %w", path, err)
		} else {
			look.changed = len(inside) > 0 || look.unopened != nil
		}
	}
	if !asConfigured || look.foreign || (!look.changed && !shown) {
		return look, nil
	}
	ignored, err := submoduleIgnored(ctx, dir, nil, path)
	switch {
	case err != nil:
		return look, err
	case ignored == "all":
		return submoduleLook{hidden: true}, nil
	case ignored == "dirty":
		look.changed, look.unopened = false, nil
	case ignored == "untracked" && look.changed && untracked:
		return lookAtSubmodule(ctx, dir, path, false, asConfigured, shown)
	}
	return look, nil
}

// changedSubmodule is the first submodule that holds changes or is foreign, of those that
// index records, a copy of the index of the checkout at dir. "" when there is none.
func changedSubmodule(ctx context.Context, dir, index string) (path string, foreign bool, err error) {
	submodules, err := recordedSubmodules(ctx, dir, index)
	if err != nil {
		return "", false, err
	}
	for _, sub := range submodules {
		look, err := lookAtSubmodule(ctx, dir, sub, true, true, false)
		if err != nil || look.changed || look.foreign {
			return sub, look.foreign, err
		}
	}
	return "", false, nil
}

// submoduleMarks are what an index file that records a submodule holds. The mode of an
// entry is four bytes in every version of the format, and these are a submodule's. The
// other two begin extensions that keep entries in another file, or fold folders up.
var submoduleMarks = [][]byte{{0x00, 0x00, 0xe0, 0x00}, []byte("link\x00"), []byte("sdir\x00")}

// recordedSubmodules is the paths that the index of the checkout at dir holds as
// submodules. index is a copy of that index to read in its place, or "".
func recordedSubmodules(ctx context.Context, dir, index string) ([]string, error) {
	env := wtReadOnlyGitEnv
	if index != "" {
		env = append(slices.Clone(env), "GIT_INDEX_FILE="+index)
	}
	// Most repositories have none, and every start of git costs: the file says so too. git
	// is asked when it cannot be read.
	if repo := gitRepositoryOf(ctx); index == "" && repo != nil {
		place, err := repo.placeOf(dir, nil, gitWords{})
		if err != nil {
			return nil, err
		}
		index = filepath.Join(place.gitDir, "index")
	}
	if index != "" {
		entries, err := readIndexFile(index)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err == nil && !slices.ContainsFunc(submoduleMarks, func(mark []byte) bool { return bytes.Contains(entries, mark) }) {
			return nil, nil
		}
	}
	out, err := wtRunGitRaw(ctx, dir, wtGitTimeout, env, "ls-files", "-s", "-z")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, rec := range splitNul(out) { // <mode> <id> <stage>, a tab, the path
		about, path, _ := strings.Cut(rec, "\t")
		if strings.HasPrefix(about, gitlinkMode+" ") && !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

func readIndexFile(index string) ([]byte, error) {
	folder, err := openStrictBase(filepath.Dir(index))
	if err != nil {
		return nil, err
	}
	defer folder.Close()
	entries, _, err := folder.readFile(filepath.Base(index), 1<<30)
	return entries, err
}

// submoduleIgnored is what the settings tell git to leave out of the submodule at path in
// a status of the checkout at dir: "all" of it, "dirty" (everything but the commit it is
// at) or "untracked" files. Anything else is nothing. at names the repository of a
// checkout whose own `.git` does not lead there.
//
// In git's order: the repository's and the person's own word on this submodule, then what
// its .gitmodules says, then their word on all of them.
func submoduleIgnored(ctx context.Context, dir string, at []string, path string) (string, error) {
	setting := func(key string) (string, error) {
		value, err := wtGitRead(ctx, dir, slices.Concat(at, []string{"config", "--get", key})...)
		if gitConfigKeyAbsent(err) {
			return "", nil
		}
		return value, err
	}
	declared, err := declaredSubmodules(ctx, dir, dir)
	if err != nil {
		return "", err
	}
	if sub, ok := declared[path]; ok {
		if own, err := setting("submodule." + sub.name + ".ignore"); err != nil || own != "" {
			return own, err
		}
		if sub.ignore != "" {
			return sub.ignore, nil
		}
	}
	return setting("diff.ignoreSubmodules")
}

// declaredSubmodule is what a .gitmodules says of one submodule.
type declaredSubmodule struct{ name, ignore string }

// declaredSubmodules maps the path of each submodule that the .gitmodules in dir declares
// to what it says of it. It is read with `git config --file`, which sets up no
// repository, run in runIn. None when there is no .gitmodules, or it is not a regular
// file: git reads no other.
func declaredSubmodules(ctx context.Context, runIn, dir string) (map[string]declaredSubmodule, error) {
	file := filepath.Join(dir, ".gitmodules")
	info, err := os.Lstat(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	out, err := wtGitReadRaw(ctx, runIn, "config", "--file", file, "--null", "--get-regexp", `^submodule\..*\.(path|ignore)$`)
	if gitConfigKeyAbsent(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", file, err)
	}
	names, ignored := map[string]string{}, map[string]string{}
	for _, rec := range splitNul(out) {
		key, value, _ := strings.Cut(rec, "\n")
		key = strings.TrimPrefix(key, "submodule.")
		if name, ok := strings.CutSuffix(key, ".path"); ok && value != "" {
			names[value] = name
		} else if name, ok := strings.CutSuffix(key, ".ignore"); ok {
			ignored[name] = value
		}
	}
	declared := map[string]declaredSubmodule{}
	for path, name := range names {
		declared[path] = declaredSubmodule{name: name, ignore: ignored[name]}
	}
	return declared, nil
}
