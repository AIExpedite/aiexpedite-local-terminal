// File: repository_registry.go
// -----------------------------------------------------------------------------
// The repositories on this computer that the platform may work in by itself.
//
// WHY. The worktree built-ins run git in a repository that the SERVER names, and no
// person is asked: a maintenance pass has nobody to ask. So a name that came from
// somewhere it should not have would have git fetch into, and change, any checkout on
// the computer.
//
// HOW. They need the permission that the same git command needs when it arrives as a
// command line: the allow list lets it run, or a person said so, once for each
// repository. Every one that was used is remembered here, with the folder that holds
// its commits. A checkout that later leads to another one is no longer the one that
// was allowed, and then only a person can allow it.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ruleRepositoryNotAllowed refuses a repository nobody allowed on this computer.
const ruleRepositoryNotAllowed = "repository_not_allowed"

const (
	repositoryRegistryFileName = "repositories.json"
	// repositoryRegistryLimit is far more than the file ever holds.
	repositoryRegistryLimit = 4 << 20
	// repositoryDenialLasts is how long a No, or a dialog that nobody answered, is
	// not asked again: the server repeats what was refused.
	repositoryDenialLasts = 30 * time.Minute
)

// Who allowed a repository.
const (
	allowedByPerson    = "person"
	allowedByAllowList = "allowList"
)

// allowedRepository is one repository the platform has used here. Both paths are the
// volume's own, with every link resolved.
type allowedRepository struct {
	Checkout string `json:"checkout"`
	// GitDir is the folder with its commits, which its worktrees share.
	GitDir string    `json:"gitDir"`
	By     string    `json:"by"`
	Since  time.Time `json:"since"`
}

func (a allowedRepository) key() string { return pathIdentityKey(a.Checkout) }

// repositoryRegistry keeps the allowed repositories in a file of the app.
type repositoryRegistry struct {
	path func() string

	mu sync.Mutex
	// asking is held while a person is asked, so that two commands for one repository
	// ask once.
	asking sync.Mutex
	denied map[allowedRepository]time.Time
}

var globalRepositoryRegistry = &repositoryRegistry{path: func() string {
	return filepath.Join(GetConfigDir(), repositoryRegistryFileName)
}}

type repositoryRegistryFile struct {
	Repositories []allowedRepository `json:"repositories"`
}

// readLocked is the file. One that cannot be opened is an error, for the next try. One
// that holds no list any more starts a new one: an error would last for good, and what
// is lost is asked again.
func (r *repositoryRegistry) readLocked() ([]allowedRepository, error) {
	var file repositoryRegistryFile
	err := readJSONFileWithinErr(r.path(), repositoryRegistryLimit, &file)
	var opening *fs.PathError
	switch {
	case err == nil, errors.Is(err, fs.ErrNotExist):
	case errors.As(err, &opening):
		return nil, fmt.Errorf("reading the allowed repositories: %w", err)
	default:
		logLocalOnly("[repositories] %s holds no list any more (%v); starting a new one", r.path(), err)
		return nil, nil
	}
	return file.Repositories, nil
}

// find is what is known of the checkout of repo.
func (r *repositoryRegistry) find(repo allowedRepository) (known allowedRepository, found bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	all, err := r.readLocked()
	for _, one := range all {
		if one.key() == repo.key() {
			return one, true, err
		}
	}
	return allowedRepository{}, false, err
}

// remember puts repo on the list, in the place of what was known of its checkout.
func (r *repositoryRegistry) remember(repo allowedRepository) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	all, err := r.readLocked()
	if err != nil {
		return err
	}
	kept := repositoryRegistryFile{}
	for _, one := range all {
		if one.key() != repo.key() {
			kept.Repositories = append(kept.Repositories, one)
		}
	}
	repo.Since = time.Now().UTC()
	kept.Repositories = append(kept.Repositories, repo)
	data, err := json.MarshalIndent(kept, "", "  ")
	if err == nil {
		err = writeLedgerFileAtomic(r.path(), data)
	}
	if err != nil {
		return fmt.Errorf("remembering the repository %s: %w", repo.Checkout, err)
	}
	return nil
}

// wasDenied reports whether a person said no to repo a short while ago.
func (r *repositoryRegistry) wasDenied(repo allowedRepository) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Since(r.denied[repo]) < repositoryDenialLasts
}

func (r *repositoryRegistry) deny(repo allowedRepository) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.denied == nil {
		r.denied = map[allowedRepository]time.Time{}
	}
	r.denied[repo] = time.Now()
}

// repositoryGate is what decides for the commands of one dispatch.
type repositoryGate struct {
	cfg  *Config
	list *AllowList
}

type repositoryGateKey struct{}

func withRepositoryGate(ctx context.Context, gate repositoryGate) context.Context {
	return context.WithValue(ctx, repositoryGateKey{}, gate)
}

// repositoryWithoutGate answers for a context with no gate: refused, because nothing
// says what this computer allows. A test that calls a built-in on its own replaces it.
var repositoryWithoutGate = func(repo *gitRepository) error {
	return policyRefusal(ruleRepositoryNotAllowed, fmt.Sprintf("nothing decided whether git may run in %s", repo.folder.path))
}

// admitRepository refuses a repository that this computer does not let the platform
// use. mayAsk: the command makes something new, so a person is asked when nothing else
// decides. What only looks, or cleans up, never opens a dialog.
func admitRepository(ctx context.Context, repo *gitRepository, mayAsk bool) error {
	gate, ok := ctx.Value(repositoryGateKey{}).(repositoryGate)
	if !ok {
		return repositoryWithoutGate(repo)
	}
	return gate.admit(globalRepositoryRegistry, repo, mayAsk)
}

func (g repositoryGate) admit(registry *repositoryRegistry, repo *gitRepository, mayAsk bool) error {
	checkout, err := realDirPath(repo.folder.path)
	if err != nil {
		return err
	}
	gitDir, err := realDirPath(repo.shared)
	if err != nil {
		return err
	}
	this := allowedRepository{Checkout: checkout, GitDir: gitDir}
	// The command line that stands for them all: what the allow list is asked about, and
	// what a person sees.
	git := []string{"-C", checkout, "worktree", "add"}
	why := ""
	decided := func() (bool, error) {
		known, found, err := registry.find(this)
		if err != nil {
			return false, err
		}
		if found && pathIdentityKey(known.GitDir) != pathIdentityKey(gitDir) {
			why = fmt.Sprintf("it had its commits in %s before, and now leads to %s", known.GitDir, gitDir)
			return false, nil
		}
		if found && known.By == allowedByPerson {
			return true, nil
		}
		if shouldGateExecuteCommand(g.cfg, g.list, "git", git) {
			why = "the allow list does not let git run there"
			return false, nil
		}
		if found {
			return true, nil
		}
		this.By = allowedByAllowList
		return true, registry.remember(this)
	}
	refused := func() error {
		return policyRefusal(ruleRepositoryNotAllowed, fmt.Sprintf(
			"nobody allowed AI Expedite to run git in %s on this computer (%s). Say yes when it asks, or allow `git *`", checkout, why))
	}

	if ok, err := decided(); ok || err != nil {
		return err
	}
	if !mayAsk {
		return refused()
	}
	registry.asking.Lock()
	defer registry.asking.Unlock()
	if ok, err := decided(); ok || err != nil {
		return err // somebody else's question was answered meanwhile
	}
	if registry.wasDenied(this) {
		return refused()
	}
	switch g.ask(git) {
	case ApprovalAlways:
		this.By = allowedByPerson
		return registry.remember(this)
	case ApprovalOnce:
		return nil
	}
	registry.deny(this)
	return refused()
}

// ask shows the approval dialog for the git command line, which names its folder
// itself. Its "always" is for this repository.
func (g repositoryGate) ask(git []string) ApprovalResult {
	timeoutSec := g.cfg.ApprovalTimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	trackApprovalStart()
	defer trackApprovalEnd()
	return applyTimeoutPolicy(commandApprovalDialogFn("git", git, "", timeoutSec), g.cfg,
		commandMsg{Command: "git " + strings.Join(git, " ")})
}
