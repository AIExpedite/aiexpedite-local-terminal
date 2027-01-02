// File: git_repository.go
// -----------------------------------------------------------------------------
// Which repository git works on when this app runs it.
//
// WHY. git looks for its repository by itself: the `.git` of the folder it runs in,
// and whatever that names. The `.git` of a worktree is a file IN the worktree, and a
// submodule's too. Whatever works there can put a repository of its own in its place,
// and a repository's settings name programs for git to run. The app would then run
// them, as the person and outside any sandbox that process is held in.
//
// HOW. A command works on the repository of the main checkout it names. That is
// looked at once (openMainRepository), has to be one this computer lets the platform
// use (repository_registry.go), and is carried in the command's context. Each git call
// is then TOLD its repository (placeOf), in the variables git takes instead of
// looking: for a worktree, the record the main repository keeps of it; for a
// submodule, its repository inside such a record. A `.git` that names anything else is
// refused. What the repository's own settings make git run is the other half
// (git_settings.go).
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
)

// errForeignGitDir refuses a folder whose `.git` names a repository that the main
// repository does not know: somebody put it there.
var errForeignGitDir = errors.New("its .git does not name a repository that belongs to this one")

// gitPointerLimit is far more than a `.git` file, or a file naming a folder in a
// repository, ever holds.
const gitPointerLimit = 64 << 10

// gitRepository is a repository of this computer that was looked at.
type gitRepository struct {
	// folder is the checkout a command named.
	folder workFolder
	// gitDir is the checkout's own git folder, and shared the one it has in common
	// with every worktree of the repository: the settings, the branches, the commits.
	// They are one folder, except for a checkout that is itself a worktree.
	gitDir, shared string
	sharedIdentity folderIdentity
	// bare: the folder holds a repository without files of its own, and only its
	// worktrees have some.
	bare bool

	// What was found out about its settings (git_settings.go).
	mu      sync.Mutex
	looked  map[string]gitSettingsAnswer
	persons map[gitSetting]bool
}

type gitRepositoryKey struct{}

// withGitRepository makes repo the one that git calls with the context work on.
func withGitRepository(ctx context.Context, repo *gitRepository) context.Context {
	return context.WithValue(ctx, gitRepositoryKey{}, repo)
}

func gitRepositoryOf(ctx context.Context) *gitRepository {
	repo, _ := ctx.Value(gitRepositoryKey{}).(*gitRepository)
	return repo
}

// openGitRepository looks at the checkout at path, which the person's computer or a
// command names, so links on the way to it are followed.
func openGitRepository(ctx context.Context, path string) (*gitRepository, error) {
	repo, err := lookForGitRepository(ctx, path)
	if err != nil {
		return nil, err
	}
	if !repo.sharedIdentity.isAt(repo.gitDir) {
		// git follows a `commondir` wherever it finds one. It belongs in the record of
		// a worktree, and nowhere else.
		if _, err := repo.worktreeRecord(repo.folder.path, repo.gitDir); err != nil {
			return nil, policyRefusal(ruleMainRepoNotCheckout,
				fmt.Sprintf("the git folder of %q names another repository (%v)", path, err))
		}
	}
	return repo, nil
}

// lookForGitRepository is the repository git finds for the checkout at path. What the
// caller knows of it has still to agree.
//
// git is asked with nothing told to it: it refuses a repository that another user owns,
// and does so only while it is the one that looks for it.
func lookForGitRepository(ctx context.Context, path string) (*gitRepository, error) {
	folder, err := openWorkFolder(path)
	if err != nil {
		return nil, policyRefusal(ruleMainRepoNotCheckout, fmt.Sprintf("%q cannot be opened", path))
	}
	out, _, err := runGitCall(ctx, folder.path, wtGitTimeout, gitCall{}, "", "rev-parse",
		"--is-bare-repository", "--is-inside-work-tree", "--show-prefix", "--absolute-git-dir", "--git-common-dir")
	if err != nil {
		return nil, fmt.Errorf("git does not work in the checkout: %w", err)
	}
	answer := strings.Split(strings.TrimSuffix(strings.ReplaceAll(out, "\r\n", "\n"), "\n"), "\n")
	if len(answer) != 5 {
		return nil, fmt.Errorf("git rev-parse answered %d lines about the checkout, not 5", len(answer))
	}
	repo := &gitRepository{folder: folder, bare: answer[0] == "true",
		gitDir: filepath.Clean(filepath.FromSlash(answer[3])), shared: filepath.Clean(filepath.FromSlash(answer[4]))}
	if !filepath.IsAbs(repo.shared) {
		repo.shared = filepath.Join(folder.path, repo.shared)
	}
	switch {
	case repo.bare:
	case answer[2] != "":
		// git walks past a `.git` it cannot read. No refusal for good: a repository that
		// is damaged now may be a whole one the next time.
		return nil, fmt.Errorf("git does not find the repository of %q there, but one of a folder above it", path)
	case answer[1] != "true":
		return nil, policyRefusal(ruleMainRepoNotCheckout,
			fmt.Sprintf("the repository at %q keeps its files in another folder", path))
	}
	if repo.sharedIdentity, err = identifyFolder(repo.shared); err != nil {
		return nil, fmt.Errorf("opening the repository of the checkout: %w", err)
	}
	return repo, nil
}

// place is where git finds the checkout itself.
func (r *gitRepository) place() gitPlace {
	place := gitPlace{gitDir: r.gitDir, shared: r.shared}
	if !r.bare {
		place.workTree = r.folder.path
	}
	return place
}

// replacedMeanwhile refuses a folder that is not the one that was looked at.
func replacedMeanwhile(path string) error {
	return fmt.Errorf("%s was moved, deleted or replaced after it was looked at", path)
}

// repositoryFolderError is an error of a checkout's folder in words that are about a
// repository: a replaced workFolder speaks of a session.
func repositoryFolderError(err error) error {
	if replaced := (*workFolderReplacedError)(nil); errors.As(err, &replaced) {
		return replacedMeanwhile(replaced.path)
	}
	return err
}

// gitPlace is where one git call finds its repository.
type gitPlace struct {
	// gitDir is the git folder, and shared the one it has in common with others: its
	// own one when it shares nothing.
	gitDir, shared string
	// workTree is where its files are, or "" when it has none here or the call names
	// them.
	workTree string
}

// env names the repository for git. Forward slashes, because git writes what it is
// given into the files of a new worktree.
func (p gitPlace) env() []string {
	env := []string{"GIT_DIR=" + filepath.ToSlash(p.gitDir), "GIT_COMMON_DIR=" + filepath.ToSlash(p.shared)}
	if p.workTree != "" {
		env = append(env, "GIT_WORK_TREE="+filepath.ToSlash(p.workTree))
	}
	return env
}

// gitPlaceVariables say where a repository, its files or its objects are. Those the
// app itself was started with are about somebody else's work.
var gitPlaceVariables = []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
	"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE", "GIT_PREFIX", "GIT_SHALLOW_FILE", "GIT_GRAFT_FILE", "GIT_CONFIG"}

func withoutGitPlace(environ []string) []string {
	return slices.DeleteFunc(slices.Clone(environ), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		if runtime.GOOS == "windows" {
			name = strings.ToUpper(name)
		}
		return slices.Contains(gitPlaceVariables, name)
	})
}

// gitCall is what one git call gets beside its arguments, which are what an error
// shows: options in front of the command, and variables that name its repository.
type gitCall struct{ options, env []string }

// gitCallWithoutRepository answers for a git call whose context carries no
// repository. A test that calls one function on its own replaces it.
var gitCallWithoutRepository = refuseGitWithoutRepository

func refuseGitWithoutRepository(dir string) error {
	return fmt.Errorf("git was not run in %s: which repository that is was never looked at", dir)
}

// prepareGitCall is what git is told beside its arguments: its repository, and what
// not to run of what that repository's settings name.
func prepareGitCall(ctx context.Context, dir string, env, args []string) (gitCall, error) {
	words := splitGitArgs(args)
	switch {
	case words.command == "init", words.command == "config" && readsOneConfigFile(words.rest):
		// Neither works on a repository that is there, and git must not look for one.
		nowhere, err := emptyGitFolder()
		if err != nil || words.command == "init" {
			return gitCall{}, err
		}
		return gitCall{env: []string{"GIT_DIR=" + filepath.ToSlash(nowhere)}}, nil
	}
	repo := gitRepositoryOf(ctx)
	if repo == nil {
		return gitCall{}, gitCallWithoutRepository(dir)
	}
	place, err := repo.placeOf(dir, env, words)
	if err != nil {
		return gitCall{}, err
	}
	options, err := repo.settingsOptions(ctx, place, words.command == "submodule")
	if err != nil {
		return gitCall{}, err
	}
	return gitCall{options: options, env: place.env()}, nil
}

// gitWords is one git command line in its parts: the options before the command, the
// command, and what follows it.
type gitWords struct {
	options []string
	command string
	rest    []string
}

func splitGitArgs(args []string) gitWords {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "-c":
			i++ // and its value
		case !strings.HasPrefix(args[i], "-"):
			return gitWords{options: args[:i], command: args[i], rest: args[i+1:]}
		}
	}
	return gitWords{options: args}
}

// readsOneConfigFile reports whether a `git config` with these arguments works on the
// one file they name.
func readsOneConfigFile(args []string) bool {
	return slices.ContainsFunc(args, func(a string) bool {
		return a == "-f" || a == "--file" || strings.HasPrefix(a, "--file=")
	})
}

// gitDir is the git folder that the command line or its environment names, or "".
func (w gitWords) gitDir(env []string) string {
	dir := ""
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "GIT_DIR="); ok {
			dir = v
		}
	}
	for _, o := range w.options {
		if v, ok := strings.CutPrefix(o, "--git-dir="); ok {
			dir = v
		}
	}
	return dir
}

// placeOf is the repository of a git call in dir: the main checkout, one of its
// worktrees, a submodule of either, or the one the call names, which has to be inside
// the repository too.
func (r *gitRepository) placeOf(dir string, env []string, words gitWords) (gitPlace, error) {
	refused := func(err error) (gitPlace, error) {
		return gitPlace{}, fmt.Errorf("git was not run in %s: %w", dir, err)
	}
	if !r.sharedIdentity.isAt(r.shared) {
		return refused(replacedMeanwhile(r.shared))
	}
	if named := words.gitDir(env); named != "" {
		place, err := r.placeAt(named)
		if err != nil {
			return refused(err)
		}
		return place, nil
	}
	if pathIdentityKey(dir) == pathIdentityKey(r.folder.path) || r.folder.identity.isAt(dir) {
		if err := r.folder.check(); err != nil {
			return refused(repositoryFolderError(err))
		}
		return r.place(), nil
	}
	gitDir, folder, err := readDotGit(dir)
	if err != nil {
		return refused(err)
	}
	var place gitPlace
	if folder {
		// A repository of its own: only one this app made inside the main one, to clone
		// into (worktree_reset_submodules.go).
		place, err = r.placeAt(gitDir)
	} else if place.gitDir, err = r.worktreeRecord(dir, gitDir); err == nil {
		place.shared = r.shared
	} else if errors.Is(err, errForeignGitDir) {
		// A submodule's, which is never one that shares with the main repository.
		if named, perr := r.placeAt(gitDir); perr != nil {
			err = perr
		} else if named.shared != r.shared {
			place, err = r.submodulePlace(dir, named)
		}
	}
	if err != nil {
		return refused(err)
	}
	place.workTree = dir
	return place, nil
}

// open opens a git folder that is inside the repository's shared one, or is that one,
// through no link. rel is where in there, with forward slashes; "" is the shared one.
//
// Folders are compared and not names: the path may be spelled another way, through a
// link above the repository.
func (r *gitRepository) open(gitDir string) (folder *strictDir, rel string, err error) {
	for cur := filepath.Clean(gitDir); !r.sharedIdentity.isAt(cur); cur = filepath.Dir(cur) {
		if filepath.Dir(cur) == cur {
			return nil, "", fmt.Errorf("%w (%s)", errForeignGitDir, gitDir)
		}
		rel = path.Join(filepath.Base(cur), rel)
	}
	if rel == "" {
		folder, err = openStrictBase(r.shared)
	} else {
		folder, err = openStrictBelow(r.shared, rel)
	}
	return folder, rel, err
}

// placeAt is the repository at gitDir, which has to be the main one's shared folder,
// the record of a worktree, or a submodule's inside one of them.
func (r *gitRepository) placeAt(gitDir string) (gitPlace, error) {
	folder, rel, err := r.open(gitDir)
	if err != nil {
		return gitPlace{}, err
	}
	defer folder.Close()
	place := gitPlace{gitDir: filepath.Join(r.shared, filepath.FromSlash(rel)), shared: r.shared}
	if rel != "" && path.Dir(rel) != "worktrees" {
		// Only the record of a worktree shares with the main repository.
		place.shared = place.gitDir
		if _, err := folder.lstat("commondir"); !errors.Is(err, os.ErrNotExist) {
			return gitPlace{}, fmt.Errorf("%w (%s names another one)", errForeignGitDir, gitDir)
		}
	}
	return place, nil
}

// readDotGit is the git folder the `.git` of dir names, and whether that `.git` is
// the folder itself. A `.git` that is a link is followed, as git does: what it leads to
// is no proof, and neither is what a file says.
func readDotGit(dir string) (gitDir string, folder bool, err error) {
	d, err := openStrictBase(dir)
	if err != nil {
		return "", false, err
	}
	defer func() { d.Close() }()
	e, err := d.lstat(".git")
	if err != nil {
		return "", false, err
	}
	pointer := d.at(".git")
	switch e.kind {
	case strictFolder:
		return pointer, true, nil
	case strictLink:
		if info, err := os.Stat(pointer); err != nil {
			return "", false, err
		} else if info.IsDir() {
			gitDir, err = followFolderLinks(pointer)
			return gitDir, false, err
		}
		if pointer, err = filepath.EvalSymlinks(pointer); err != nil {
			return "", false, err
		}
		d.Close()
		if d, err = openStrictBase(filepath.Dir(pointer)); err != nil {
			return "", false, err
		}
	}
	raw, _, err := d.readFile(filepath.Base(pointer), gitPointerLimit)
	if err != nil {
		return "", false, err
	}
	named, ok := strings.CutPrefix(strings.TrimRight(string(raw), "\r\n"), "gitdir:")
	if named = strings.TrimSpace(named); !ok || named == "" {
		return "", false, errForeignGitDir
	}
	return joinUnlessAbs(dir, named), false, nil
}

// joinUnlessAbs is the path that a file of git's in dir names.
func joinUnlessAbs(dir, named string) string {
	named = filepath.FromSlash(named)
	if !filepath.IsAbs(named) {
		named = filepath.Join(dir, named)
	}
	return filepath.Clean(named)
}

// worktreeRecord is the record the repository keeps of the worktree at dir, whose
// `.git` names gitDir. errForeignGitDir when that is no record of its, or the record
// of another worktree: a process that may write only in its own worktree can write
// any path into that `.git`, but not what the record says.
func (r *gitRepository) worktreeRecord(dir, gitDir string) (string, error) {
	record, worktree, err := r.recordAt(gitDir)
	if err != nil {
		return "", err
	}
	if !sameFolder(worktree, dir) {
		return "", recordOfAnother(worktree)
	}
	return record, nil
}

// recordAt is the record at gitDir, which has to be one that the repository keeps of a
// worktree, and where that worktree is, as the record says.
func (r *gitRepository) recordAt(gitDir string) (record, worktree string, err error) {
	folder, rel, err := r.open(gitDir)
	if err != nil {
		return "", "", err
	}
	defer folder.Close()
	if path.Dir(rel) != "worktrees" {
		return "", "", errForeignGitDir
	}
	raw, _, err := folder.readFile("gitdir", gitPointerLimit)
	if err != nil {
		return "", "", err
	}
	record = filepath.Join(r.shared, filepath.FromSlash(rel))
	back := joinUnlessAbs(record, strings.TrimSpace(string(raw)))
	if filepath.Base(back) != ".git" {
		return "", "", recordOfAnother(back)
	}
	return record, filepath.Dir(back), nil
}

func recordOfAnother(worktree string) error {
	return fmt.Errorf("%w: it names the record of the worktree at %s", errForeignGitDir, worktree)
}

// submodulePlace is the repository of the submodule checked out at dir, whose `.git`
// names place: one inside the main repository or the record of a worktree, which says
// itself that its files are at dir.
func (r *gitRepository) submodulePlace(dir string, place gitPlace) (gitPlace, error) {
	folder, _, err := r.open(place.gitDir)
	if err != nil {
		return gitPlace{}, err
	}
	defer folder.Close()
	raw, _, err := folder.readFile("config", 1<<20)
	if err != nil {
		return gitPlace{}, err
	}
	files, ok := coreWorkTreeIn(string(raw))
	if !ok || !sameFolder(joinUnlessAbs(place.gitDir, files), dir) {
		return gitPlace{}, fmt.Errorf("%w: the one it names has its files elsewhere", errForeignGitDir)
	}
	return place, nil
}

// coreWorkTreeIn is the core.worktree that the text of a submodule's settings holds,
// in the one form git writes it. It decides only whether a submodule is where it
// should be, and git is told its files whatever it says: a form this does not know is
// a refusal, and nothing more.
func coreWorkTreeIn(config string) (files string, ok bool) {
	section := ""
	for _, line := range strings.Split(strings.ReplaceAll(config, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			section = strings.ToLower(line)
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found || section != "[core]" || !strings.EqualFold(strings.TrimSpace(key), "worktree") {
			continue
		}
		value = strings.TrimSpace(value)
		if quoted, isQuoted := strings.CutPrefix(value, `"`); isQuoted {
			value, ok = strings.CutSuffix(quoted, `"`)
			if !ok {
				return "", false
			}
		}
		// As git reads it back: a backslash escapes what follows.
		var plain strings.Builder
		for i := 0; i < len(value); i++ {
			if value[i] == '\\' && i+1 < len(value) {
				i++
				if value[i] != '\\' && value[i] != '"' {
					return "", false
				}
			}
			plain.WriteByte(value[i])
		}
		files, ok = plain.String(), plain.Len() > 0 // the last one counts
	}
	return files, ok
}

// sameFolder reports whether two paths name one folder, links followed.
func sameFolder(a, b string) bool {
	if pathIdentityKey(a) == pathIdentityKey(b) {
		return true
	}
	identity, err := identifyFolder(a)
	return err == nil && identity.isAt(b)
}

// emptyGitFolder is a folder of this app that holds nothing: what git is told where it
// must find no hooks and no repository.
//
// ABSOLUTE, and that is not decoration: git resolves a relative `core.hooksPath`
// against the repository, and resolveBaseDir returns "./" when neither HOME nor
// XDG_CONFIG_HOME is set, which a service manager can easily produce. The override
// would then read `nohooks`, and a repository with a tracked `nohooks/post-checkout`
// would have its hook run by the very setting meant to prevent it. (Codex P2, PR #262,
// reproduced.)
func emptyGitFolder() (string, error) {
	dir, err := filepath.Abs(filepath.Join(GetConfigDir(), "nohooks"))
	if err == nil {
		err = os.MkdirAll(dir, 0o700)
	}
	if err != nil {
		return "", fmt.Errorf("git is not run without a folder that keeps hooks out: %w", err)
	}
	return dir, nil
}
