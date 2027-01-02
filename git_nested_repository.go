// File: git_nested_repository.go
// -----------------------------------------------------------------------------
// Reading a repository that stands in a worktree and that the main one does not know.
//
// WHY. An owner can have a worktree deleted with the files in it, and a commit that only
// a repository of its own in there holds must not go with them. So git has to be asked
// what that repository has. But whatever worked in the worktree wrote its settings, and
// those name programs for git to run (git_settings.go). To look at them first is not
// enough here: the same process can change them between the look and git's start.
//
// HOW. git is given a folder of this app in place of the repository's: a copy of what
// names its commits, which is its HEADs, branches and tags, beside settings that this app
// wrote. Only the commits are read where they are. So git never sees a setting of that
// repository. Whatever cannot be copied, and a repository of a kind not known here, is an
// error, and who asked keeps the folder.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// gitReader runs a read-only git command in dir on one repository, and returns what git
// printed as it is. env is as in wtRunGitFull.
type gitReader func(ctx context.Context, dir string, env []string, args ...string) (string, error)

// knownRepository reads the one at gitDir, which belongs to the main repository.
func knownRepository(gitDir string) gitReader {
	return func(ctx context.Context, dir string, env []string, args ...string) (string, error) {
		return wtRunGitRaw(ctx, dir, wtGitTimeout, slices.Concat(wtReadOnlyGitEnv, env),
			append([]string{"--git-dir=" + gitDir}, args...)...)
	}
}

// nestedRepository reads the one whose git folder is gitDir, and which has commonDir in
// common with its worktrees: one folder, unless gitDir is the record of a worktree. The
// caller calls done when it has read all it wants.
func nestedRepository(ctx context.Context, gitDir, commonDir string) (read gitReader, done func(), err error) {
	if repo := gitRepositoryOf(ctx); repo != nil {
		if _, err := repo.placeAt(gitDir); err == nil {
			return knownRepository(gitDir), func() {}, nil
		}
	}
	look, err := newRepositoryLook(ctx, gitDir, commonDir)
	if err != nil {
		return nil, nil, err
	}
	return look.read, look.close, nil
}

// repositoryLook is this app's folder that stands for somebody's repository.
type repositoryLook struct {
	dir string
	env []string // names it for git
}

func newRepositoryLook(ctx context.Context, gitDir, commonDir string) (*repositoryLook, error) {
	base, err := filepath.Abs(GetConfigDir())
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(base, "repository-look-")
	if err != nil {
		return nil, err
	}
	look := &repositoryLook{dir: dir}
	if err := look.fill(ctx, gitDir, commonDir); err != nil {
		look.close()
		return nil, err
	}
	return look, nil
}

func (l *repositoryLook) close() { _, _ = linkSafeRemoveAll(l.dir) }

func (l *repositoryLook) read(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	out, _, err := runGitCall(ctx, dir, wtGitTimeout, gitCall{env: slices.Concat(wtReadOnlyGitEnv, l.env, env)}, "", args...)
	return out, err
}

// fill copies what names the repository's commits. Branches come before packed-refs: git
// packs one by writing it there first, so one that is packed meanwhile is in the copy
// either way.
func (l *repositoryLook) fill(ctx context.Context, gitDir, commonDir string) error {
	record := "" // gitDir, when it is the record of a worktree
	if rel, err := filepath.Rel(commonDir, gitDir); err != nil {
		return err
	} else if rel != "." {
		if record = filepath.ToSlash(rel); path.Dir(record) != "worktrees" {
			return fmt.Errorf("its git folder %s is none of a worktree of %s", gitDir, commonDir)
		}
	}
	l.env = append(gitPlace{gitDir: filepath.Join(l.dir, filepath.FromSlash(record)), shared: l.dir}.env(),
		"GIT_OBJECT_DIRECTORY="+filepath.ToSlash(filepath.Join(commonDir, "objects")))

	from, err := openStrictBase(commonDir)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := openStrictBase(l.dir)
	if err != nil {
		return err
	}
	defer to.Close()
	if err := l.writeSettings(ctx, from, to); err != nil {
		return err
	}
	names := &nameCopy{ctx: ctx, files: maxLookFiles, bytes: maxLookBytes}
	return errors.Join(
		names.folder(from, "refs", to),
		names.file(from, "HEAD", to),
		ifThere(from, "packed-refs", to, names.file),
		ifThere(from, "reftable", to, names.folder),
		// Where the history of a shallow clone ends.
		ifThere(from, "shallow", to, names.file),
		ifThere(from, "worktrees", to, names.worktrees))
}

// ifThere copies what need not be there. What goes away while it is copied is an error:
// a copy without it would say that the repository has less than it has.
func ifThere(from *strictDir, name string, to *strictDir, copy func(from *strictDir, name string, to *strictDir) error) error {
	if _, err := from.lstat(name); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return copy(from, name, to)
}

// Settings of a repository that count although this app writes them: how git stores the
// files of its checkout. Each is one plain word.
var (
	lookSettings = []string{"core.ignorecase", "core.filemode", "core.symlinks", "core.precomposeunicode",
		"core.autocrlf", "core.eol"}
	plainSetting = regexp.MustCompile(`^[A-Za-z0-9]{1,16}$`)
	// What a repository can say of itself that changes nothing for a reader of its
	// commits.
	lookExtensions = []string{"extensions.noop", "extensions.noop-v1", "extensions.partialclone",
		"extensions.preciousobjects", "extensions.worktreeconfig", "extensions.relativeworktrees"}
)

// writeSettings writes the settings git goes by, after the kind of repository that the
// one in from says it is. git reads that from a copy, as one file and no repository's.
func (l *repositoryLook) writeSettings(ctx context.Context, from, to *strictDir) error {
	const copied = "its-settings" // nothing git looks for
	text, _, err := from.readFile("config", 1<<20)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := to.writeNewFile(copied, text, 0o600); err != nil {
		return err
	}
	out, err := wtGitReadRaw(ctx, l.dir, "config", "--file", filepath.Join(l.dir, copied), "--list", "-z")
	if err != nil {
		return err
	}
	core, extensions := "\trepositoryformatversion = 1\n\tlongpaths = true\n", ""
	for _, s := range parseGitSettings(out) {
		unknown := false
		switch {
		case s.key == "core.repositoryformatversion":
			unknown = s.value != "0" && s.value != "1"
		case s.key == "extensions.objectformat" && s.value == "sha256", s.key == "extensions.refstorage" && s.value == "reftable":
			extensions += fmt.Sprintf("\t%s = %s\n", strings.TrimPrefix(s.key, "extensions."), s.value)
		case s.key == "extensions.objectformat" && s.value == "sha1", s.key == "extensions.refstorage" && s.value == "files":
			// What git takes for granted.
		case strings.HasPrefix(s.key, "extensions."):
			unknown = !slices.Contains(lookExtensions, s.key)
		case slices.Contains(lookSettings, s.key) && plainSetting.MatchString(s.value):
			core += fmt.Sprintf("\t%s = %s\n", strings.TrimPrefix(s.key, "core."), s.value)
		}
		if unknown {
			return fmt.Errorf("it is a kind of repository that is not known here (%s)", redactSensitiveData(s.key))
		}
	}
	return to.writeNewFile("config", []byte("[core]\n"+core+"[extensions]\n"+extensions), 0o600)
}

// Fixed bounds of what one look copies.
const (
	maxLookFiles = 20000
	maxLookBytes = 64 << 20
	maxLookDepth = 64
)

// nameCopy copies files that name commits, up to what is left of its bounds.
type nameCopy struct {
	ctx   context.Context
	files int
	bytes int64
	depth int
}

// file copies the file called name.
func (c *nameCopy) file(from *strictDir, name string, to *strictDir) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	if c.files--; c.files < 0 {
		return fmt.Errorf("it has more than %d branches and tags", maxLookFiles)
	}
	text, _, err := from.readFile(name, c.bytes)
	if err != nil {
		return err
	}
	c.bytes -= int64(len(text))
	return to.writeNewFile(name, text, 0o600)
}

// folder copies the folder called name with everything in it.
func (c *nameCopy) folder(from *strictDir, name string, to *strictDir) error {
	if c.depth++; c.depth > maxLookDepth {
		return fmt.Errorf("%s has folders more than %d deep", from.at(name), maxLookDepth)
	}
	defer func() { c.depth-- }()
	source, err := from.dir(name)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := to.makeDir(name, 0o700)
	if err != nil {
		return err
	}
	defer target.Close()
	entries, err := source.list()
	if err != nil {
		return err
	}
	for _, e := range entries {
		switch {
		case strings.HasSuffix(e.name, ".lock"):
			// git's own, for as long as it writes. It names no branch so.
			continue
		case e.kind == strictFolder:
			err = c.folder(source, e.name, target)
		default:
			err = c.file(source, e.name, target)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// worktrees copies what the records of the repository's worktrees name: each has a HEAD,
// which no branch need hold, and can have branches of its own. Where the worktrees are is
// no matter, but git passes over a record that does not say.
func (c *nameCopy) worktrees(from *strictDir, name string, to *strictDir) error {
	source, err := from.dir(name)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := to.makeDir(name, 0o700)
	if err != nil {
		return err
	}
	defer target.Close()
	records, err := source.list()
	if err != nil {
		return err
	}
	for _, e := range records {
		if e.kind != strictFolder {
			continue
		}
		if err := c.worktree(source, e.name, target); err != nil {
			return err
		}
	}
	return nil
}

func (c *nameCopy) worktree(from *strictDir, name string, to *strictDir) error {
	source, err := from.dir(name)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := to.makeDir(name, 0o700)
	if err != nil {
		return err
	}
	defer target.Close()
	return errors.Join(
		ifThere(source, "refs", target, c.folder),
		ifThere(source, "reftable", target, c.folder),
		ifThere(source, "HEAD", target, c.file),
		target.writeNewFile("commondir", []byte("../..\n"), 0o600),
		target.writeNewFile("gitdir", []byte(filepath.ToSlash(target.at("checkout/.git"))+"\n"), 0o600))
}
