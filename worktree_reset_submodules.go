// File: worktree_reset_submodules.go
// -----------------------------------------------------------------------------
// The submodules of a worktree whose branch is being reset
// (worktree_branch_reset.go).
//
// `git reset --keep` moves the superproject only. A submodule that is checked
// out stays at its old commit, and one the target does not have stays on disk as
// untracked files. So before the branch moves, every submodule whose recorded
// commit differs between the old HEAD and the target is looked at: nothing in it
// may be lost (the proofs of worktree_remove_proofs.go), and the commit the target
// records must be here, fetched now if it is not. Whatever does not hold refuses
// the reset with nothing moved. After the move each one is brought to its commit,
// without the network.
//
// A submodule that is not checked out is left so, and one the target adds is
// checked out as a new worktree's would be.
//
// An earlier reset of ours that was stopped between the two is finished by the
// next one (finishEarlierReset).
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// resetPendingFile is the file in the worktree's admin record that names the two
// commits of a reset (`<from> <to>`) from before it moves the branch until every
// submodule is at its commit. So while it is there, a submodule still at the old
// commit is there because that reset was stopped, and not because somebody put it
// back.
const resetPendingFile = "aix-branch-reset-pending"

// resetScratchDir is the folder in the worktree's admin record that holds what a
// reset clones and moves aside. One that was stopped leaves it, and the next one
// clears it.
const resetScratchDir = "aix-branch-reset"

// gitEmptyTree is the tree with nothing in it, which every repository knows.
const gitEmptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// errSubmoduleLeftAlone stops the finishing of an earlier reset for one
// submodule: it is not as that reset left it, so it is somebody's.
var errSubmoduleLeftAlone = errors.New("the submodule is not as an earlier reset left it")

// gitlinkChange is a path that is a submodule in one or both of two commits. From
// and To are the commits recorded for it, "" on the side where it is none.
type gitlinkChange struct{ Path, From, To string }

// submoduleLevel is a repository that records submodules: the worktree itself,
// or a submodule with submodules of its own.
type submoduleLevel struct {
	Commit   string   // the commit the reset takes it to
	Dir      string   // where git runs to read it
	GitArgs  []string // and with what
	Modules  string   // the folder its submodules' repositories are in
	Checkout string   // its files
	Label    string   // its path in the worktree, with a trailing slash; "" for the worktree
	Remote   string   // the remote a relative submodule url is relative to
	// Covered: it is itself added by the reset, and checking it out brings its own
	// submodules along.
	Covered bool
}

// submoduleMove is a checked-out submodule that goes from one commit to another.
type submoduleMove struct {
	Label, Checkout string
	From, Commit    string
	Repo            submoduleGitDir
}

// submoduleAdd is a submodule the target has and the old HEAD does not.
type submoduleAdd struct {
	Level              submoduleLevel
	Name, Path, Commit string
}

func (a submoduleAdd) label() string { return a.Level.Label + a.Path }
func (a submoduleAdd) checkout() string {
	return filepath.Join(a.Level.Checkout, filepath.FromSlash(a.Path))
}

// submoduleAway is a submodule whose files leave the worktree.
type submoduleAway struct {
	Label, Checkout string
	Repos           []submoduleGitDir // its repository and those nested in it
	aside           string            // where its files are, once moved
	workTrees       map[string]string // config file → the core.worktree taken out of it
}

// submoduleReset is what one reset does to the submodules.
type submoduleReset struct {
	mainRepo, wtAbs string
	from, to        string
	adminDir        string
	pins            submodulePinSource
	dirs            []submoduleGitDir
	// gate says why this computer may not touch submodules, "" when it may: the
	// rules of a new worktree (initSubmodules).
	gate string
	// finishing: the branch is at the target already, and this completes an
	// earlier reset.
	finishing bool

	moves  []submoduleMove
	adds   []submoduleAdd
	aways  []submoduleAway
	clones [][2]string // a repository cloned for an add, and where it belongs
}

// planSubmoduleReset looks at the submodules that differ between from and to and
// proves those checked out can go there. Nothing is changed in the worktree.
func planSubmoduleReset(ctx context.Context, mainRepo string, wt resolvedWorktreePath, req worktreeEnsureRequest,
	from, to string, finishing bool) (*submoduleReset, error) {
	p := &submoduleReset{mainRepo: mainRepo, wtAbs: wt.Abs, from: from, to: to, finishing: finishing, pins: submodulePinSource{
		MainRepo: mainRepo, Remote: req.Remote, DefaultBranch: req.DefaultBranch, Head: from}}
	top := submoduleLevel{Commit: to, Dir: wt.Abs, Checkout: wt.Abs, Remote: remoteOrDefault(req.Remote)}
	changes, err := gitlinkChanges(ctx, top, from)
	if err != nil {
		return p, p.unproved("the submodules of the two commits could not be compared", err)
	}
	if len(changes) == 0 {
		return p, nil
	}
	adminDir, err := wtAdminDir(ctx, mainRepo, wt.Abs)
	if err != nil {
		return p, p.unproved("the repositories of the submodules could not be found", err)
	}
	p.adminDir, top.Modules = adminDir, filepath.Join(adminDir, "modules")
	if _, err := linkSafeRemoveWithin(adminRecordBase(p.adminDir), p.scratch(), nil); err != nil {
		return p, fmt.Errorf("clearing what an earlier branch reset left: %w", err)
	}
	var overflow bool
	if p.dirs, overflow, err = findSubmoduleGitDirs(adminDir); err != nil || overflow {
		if err == nil {
			err = fmt.Errorf("more than %d, or nested too deep", maxSubmoduleGitDirs)
		}
		return p, p.unproved("the repositories of the submodules could not be listed", err)
	}
	if p.gate, err = submoduleResetGate(ctx, top, req); err != nil {
		return p, err
	}
	return p, p.walk(ctx, top, changes)
}

// submoduleResetGate says why submodules may not be touched, by the rules
// initSubmodules has for a new worktree, or "".
func submoduleResetGate(ctx context.Context, top submoduleLevel, req worktreeEnsureRequest) (string, error) {
	if req.Submodules != nil && !*req.Submodules {
		return "this request leaves submodules out (" + submoduleReasonDisabled + ")", nil
	}
	mode, err := gitmodulesMode(ctx, top)
	if err != nil {
		return "", err
	}
	if mode != "" && !regularFileMode(mode) {
		return "the target's .gitmodules is not a file (" + submoduleReasonNotAFile + ")", nil
	}
	if _, unpatched := submoduleGitVersion(); unpatched && req.EnforceGitFloor {
		return "this computer's git lacks a submodule security fix (" + submoduleReasonGitUnpatched + ")", nil
	}
	return "", nil
}

// gitmodulesMode is the mode of the .gitmodules in level's commit, or "".
func gitmodulesMode(ctx context.Context, level submoduleLevel) (string, error) {
	out, err := level.git(ctx, "ls-tree", "--full-tree", level.Commit, "--", ".gitmodules")
	if err != nil {
		return "", err
	}
	mode, _, _ := strings.Cut(out, " ")
	return mode, nil
}

func regularFileMode(mode string) bool { return mode == "100644" || mode == "100755" }

// git runs a read in the repository of the level.
func (l submoduleLevel) git(ctx context.Context, args ...string) (string, error) {
	return wtGitRead(ctx, l.Dir, slices.Concat(l.GitArgs, args)...)
}

// submoduleLevelOf is sub as a repository with submodules of its own.
func submoduleLevelOf(ctx context.Context, sub submoduleGitDir, checkout, label, commit string) submoduleLevel {
	remote, err := submoduleRemote(ctx, sub.Dir)
	if err != nil {
		remote = "origin"
	}
	return submoduleLevel{Commit: commit, Dir: sub.Dir, GitArgs: []string{"--git-dir=" + sub.Dir}, Modules: filepath.Join(sub.Dir, "modules"),
		Checkout: checkout, Label: label + "/", Remote: remote}
}

// gitlinkChanges lists the submodules that differ between from and level's commit.
// --ignore-submodules=none: a `.gitmodules` that says `ignore = all` hides them.
func gitlinkChanges(ctx context.Context, level submoduleLevel, from string) ([]gitlinkChange, error) {
	out, err := wtGitReadRaw(ctx, level.Dir, slices.Concat(level.GitArgs,
		[]string{"diff-tree", "-r", "-z", "--raw", "--no-abbrev", "--no-renames", "--ignore-submodules=none", from, level.Commit})...)
	if err != nil {
		return nil, err
	}
	var changes []gitlinkChange
	fields := strings.Split(out, "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		// `:<old mode> <new mode> <old id> <new id> <status>`
		raw := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		if len(raw) != 5 {
			return nil, fmt.Errorf("git diff-tree answered %q", fields[i])
		}
		c := gitlinkChange{Path: fields[i+1]}
		if raw[0] == gitlinkMode {
			c.From = raw[2]
		}
		if raw[1] == gitlinkMode {
			c.To = raw[3]
		}
		if c.From != "" || c.To != "" {
			changes = append(changes, c)
		}
	}
	return changes, nil
}

// blocked refuses the reset for what stands in a submodule. Finishing an earlier
// one, it leaves that submodule alone instead.
func (p *submoduleReset) blocked(rule, format string, args ...any) error {
	if p.finishing {
		return errSubmoduleLeftAlone
	}
	return policyRefusal(rule, fmt.Sprintf(format, args...))
}

// unproved is a question git or the disk did not answer: blocked, unless git ran
// out of time, which proves nothing and may pass.
func (p *submoduleReset) unproved(what string, err error) error {
	if wtGitTimedOut(err) {
		return fmt.Errorf("%s: %w", what, err)
	}
	return p.blocked(ruleResetBlockedDirty, "%s, so nothing was moved: %s", what, worktreeGitDetail(p.mainRepo, err))
}

// walk sorts the changes of one level into the plan, and goes into each
// submodule that changes commit for its own.
func (p *submoduleReset) walk(ctx context.Context, level submoduleLevel, changes []gitlinkChange) error {
	names, err := submoduleNames(ctx, level, changes)
	if err != nil {
		return err
	}
	for _, c := range changes {
		moves, adds, aways := len(p.moves), len(p.adds), len(p.aways)
		if c.From != "" {
			err = p.planPresent(ctx, level, c)
		} else {
			err = p.planAdded(ctx, level, c, names[c.Path])
		}
		if errors.Is(err, errSubmoduleLeftAlone) {
			p.moves, p.adds, p.aways = p.moves[:moves], p.adds[:adds], p.aways[:aways]
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// planPresent plans a submodule the old commit has.
func (p *submoduleReset) planPresent(ctx context.Context, level submoduleLevel, c gitlinkChange) error {
	label, checkout := level.Label+c.Path, filepath.Join(level.Checkout, filepath.FromSlash(c.Path))
	if !isCheckedOut(checkout) || (c.To != "" && neverCloned(ctx, checkout)) {
		// Files in the folder of one that is not checked out are in nobody's
		// status, and would be left there untracked.
		if entries, _ := os.ReadDir(checkout); c.To == "" && len(entries) > 0 {
			return p.blocked(ruleResetBlockedIgnoredOverwrite,
				"submodule %s goes away, it is not checked out, and its folder holds files", label)
		}
		return nil
	}
	sub, err := p.repositoryOf(ctx, checkout, label)
	if err != nil {
		return err
	}
	head, err := p.commitAt(ctx, label, checkout)
	if err != nil {
		return err
	}
	next := submoduleLevelOf(ctx, sub, checkout, label, c.To)
	if p.finishing && head == c.To {
		changes, err := gitlinkChanges(ctx, next, c.From)
		if err != nil {
			return p.unproved("the submodules of "+label+" could not be compared", err)
		}
		return p.walk(ctx, next, changes)
	}
	if head != c.From || (p.finishing && c.To == "") {
		return p.elsewhere(label, head, c.From)
	}
	if err := p.provenKept(ctx, sub, label, checkout); err != nil {
		return err
	}
	if p.gate != "" {
		return policyRefusal(ruleResetBlockedDirty,
			fmt.Sprintf("submodule %s would be left at another commit than the target's, because %s", label, p.gate))
	}

	if c.To == "" {
		return p.planAway(ctx, sub, label, checkout)
	}
	fetched, err := p.fetchCommit(ctx, sub.Dir, c.To, label)
	if err != nil {
		return err
	}
	if fetched {
		// The fetch moved the tracking refs the proof read: a branch that was reset
		// on the submodule's remote too no longer holds the old commit.
		if err := p.workRefusal(submoduleWorkOf(ctx, sub, p.wtAbs, p.pins, false)); err != nil {
			return err
		}
	}
	p.moves = append(p.moves, submoduleMove{Label: label, Checkout: checkout, From: c.From, Commit: c.To, Repo: sub})
	changes, err := gitlinkChanges(ctx, next, c.From)
	if err != nil {
		return p.unproved("the submodules of "+label+" could not be compared", err)
	}
	if err := p.walk(ctx, next, changes); err != nil {
		return err
	}
	inTheWay, err := pathsAResetWouldOverwrite(ctx, checkout, c.From, c.To, p.goesAway)
	if err != nil {
		return p.unproved("whether submodule "+label+" has files in the way could not be read", err)
	}
	if len(inTheWay) > 0 {
		return p.blocked(ruleResetBlockedIgnoredOverwrite, "%s adds files to submodule %s at paths already on disk: %s",
			shortCommit(c.To), label, strings.Join(inTheWay, ", "))
	}
	return nil
}

// commitAt is the commit the submodule at checkout is at.
func (p *submoduleReset) commitAt(ctx context.Context, label, checkout string) (string, error) {
	head, err := wtGitRead(ctx, checkout, "rev-parse", "--verify", "-q", "HEAD")
	if err != nil {
		return "", p.unproved("the commit submodule "+label+" is at could not be read", err)
	}
	return head, nil
}

// elsewhere refuses a submodule that is not at the commit the branch records.
func (p *submoduleReset) elsewhere(label, head, recorded string) error {
	return p.blocked(ruleResetBlockedDirty, "submodule %s is at %s, and the branch records %s for it",
		label, shortCommit(head), shortCommit(recorded))
}

// stillToMove repeats what planPresent proved of m before it was planned.
func (p *submoduleReset) stillToMove(ctx context.Context, m submoduleMove) error {
	head, err := p.commitAt(ctx, m.Label, m.Checkout)
	if err != nil {
		return err
	}
	if head != m.From {
		return p.elsewhere(m.Label, head, m.From)
	}
	return p.provenKept(ctx, m.Repo, m.Label, m.Checkout)
}

// provenKept proves that nothing of the submodule is lost when its files and its
// HEAD move: no stopped operation, no commit that only it holds, no edit.
func (p *submoduleReset) provenKept(ctx context.Context, sub submoduleGitDir, label, checkout string) error {
	operation, err := wtOperationInProgress(ctx, checkout)
	if err != nil {
		return p.unproved("whether a git operation is in progress in submodule "+label+" could not be read", err)
	}
	if operation != "" {
		return p.blocked(ruleResetBlockedDirty, "in submodule %s %s", label, operation)
	}
	return p.workRefusal(submoduleWorkOf(ctx, sub, p.wtAbs, p.pins, true))
}

func (p *submoduleReset) workRefusal(work *submoduleWork) error {
	switch {
	case work == nil:
		return nil
	case work.TimedOut:
		return errors.New("the branch was not reset: " + work.Detail)
	}
	return p.blocked(ruleResetBlockedDirty, "%s", worktreeGitDetail(p.mainRepo, errors.New(work.Detail)))
}

// planAway plans the removal of a submodule's files, which the caller proved to
// be kept: those nested in it are proved here, and none may have ignored files,
// of which there is no other copy.
func (p *submoduleReset) planAway(ctx context.Context, sub submoduleGitDir, label, checkout string) error {
	away := submoduleAway{Label: label, Checkout: checkout}
	for _, d := range p.dirs {
		if isPathWithin(sub.Dir, d.Dir) {
			away.Repos = append(away.Repos, d) // sub comes first (findSubmoduleGitDirs)
		}
	}
	if err := p.awayKept(ctx, away); err != nil {
		return err
	}
	p.aways = append(p.aways, away)
	return nil
}

// awayKept is what planAway proves beyond the submodule's own work.
func (p *submoduleReset) awayKept(ctx context.Context, away submoduleAway) error {
	for i, d := range away.Repos {
		files, ok, err := submoduleWorkTree(ctx, d, p.wtAbs)
		if err != nil {
			return p.unproved("the files of submodule "+d.Name+" could not be found", err)
		}
		if i > 0 {
			if !ok || !isCheckedOut(files) {
				if err := p.workRefusal(submoduleWorkOf(ctx, d, p.wtAbs, p.pins, false)); err != nil {
					return err
				}
				continue
			}
			if err := p.provenKept(ctx, d, d.Name, files); err != nil {
				return err
			}
		}
		ignored, err := wtGitRead(ctx, files, "-c", "core.quotePath=false",
			"ls-files", "--others", "--ignored", "--exclude-standard", "--directory")
		if err != nil {
			return p.unproved("the ignored files of submodule "+d.Name+" could not be read", err)
		}
		if lines := nonEmptyLines(ignored); len(lines) > 0 {
			return p.blocked(ruleResetBlockedIgnoredOverwrite, "submodule %s goes away, and it holds ignored files: %s",
				away.Label, strings.Join(lines[:min(len(lines), wtMaxDirtySample)], ", "))
		}
	}
	return nil
}

// goesAway reports whether path is, or is inside, a submodule whose files the
// plan takes out of the worktree.
func (p *submoduleReset) goesAway(path string) bool {
	return slices.ContainsFunc(p.aways, func(a submoduleAway) bool { return isPathWithin(a.Checkout, path) })
}

// planAdded plans a submodule only the target has. One that a new worktree would
// not get is left out here too.
func (p *submoduleReset) planAdded(ctx context.Context, level submoduleLevel, c gitlinkChange, name string) error {
	add := submoduleAdd{Level: level, Name: name, Path: c.Path, Commit: c.To}
	label, checkout := add.label(), add.checkout()
	if p.finishing {
		if p.gate == "" && p.neverFilled(ctx, checkout, label) {
			if err := removeOneWithin(p.wtAbs, filepath.Join(checkout, ".git")); err != nil {
				return err
			}
		}
		if isCheckedOut(checkout) {
			sub, err := p.repositoryOf(ctx, checkout, label)
			if err != nil {
				return err
			}
			head, err := wtGitRead(ctx, checkout, "rev-parse", "--verify", "-q", "HEAD")
			if err != nil || head != c.To {
				return errSubmoduleLeftAlone
			}
			next := submoduleLevelOf(ctx, sub, checkout, label, c.To)
			changes, err := gitlinkChanges(ctx, next, gitEmptyTree)
			if err != nil {
				return p.unproved("the submodules of "+label+" could not be read", err)
			}
			return p.walk(ctx, next, changes)
		}
		if entries, _ := os.ReadDir(checkout); len(entries) > 0 {
			return errSubmoduleLeftAlone
		}
	}
	if p.gate == "" && name != "" {
		p.adds = append(p.adds, add)
	}
	return nil
}

// submoduleNames maps the path of each submodule that level's commit declares to
// its name, when changes adds one. A name git would refuse is left out.
func submoduleNames(ctx context.Context, level submoduleLevel, changes []gitlinkChange) (map[string]string, error) {
	if !slices.ContainsFunc(changes, func(c gitlinkChange) bool { return c.From == "" }) {
		return nil, nil
	}
	if mode, err := gitmodulesMode(ctx, level); err != nil || !regularFileMode(mode) {
		return nil, err
	}
	out, err := wtGitReadRaw(ctx, level.Dir, slices.Concat(level.GitArgs,
		[]string{"config", "-z", "--blob", level.Commit + ":.gitmodules", "--get-regexp", `^submodule\..*\.path$`})...)
	if err != nil && !gitConfigKeyAbsent(err) {
		return nil, err
	}
	names := map[string]string{}
	for _, entry := range strings.Split(out, "\x00") {
		key, path, _ := strings.Cut(entry, "\n")
		name := strings.TrimSuffix(strings.TrimPrefix(key, "submodule."), ".path")
		if name != "" && filepath.IsLocal(filepath.FromSlash(name)) {
			names[strings.TrimSuffix(path, "/")] = name
		}
	}
	return names, nil
}

// isCheckedOut reports whether a submodule's files are at checkout. git run in a
// folder that is not one answers for the repository around it.
func isCheckedOut(checkout string) bool {
	_, err := os.Lstat(filepath.Join(checkout, ".git"))
	return err == nil
}

// onlyGitFile reports whether a submodule's `.git` file is all there is at
// checkout: git writes it before anything else.
func onlyGitFile(checkout string) bool {
	entries, err := os.ReadDir(checkout)
	return err == nil && len(entries) == 1 && entries[0].Name() == ".git" && entries[0].Type().IsRegular()
}

// neverCloned reports whether checkout is what a stopped clone leaves, such as a
// new worktree's whose time was up (initSubmodules): a repository with no commit
// in it. Its status shows nothing, as if it were not checked out.
func neverCloned(ctx context.Context, checkout string) bool {
	gitDir, _, ok := resolveGitDirs(checkout)
	if !ok || !onlyGitFile(checkout) {
		return false
	}
	commit, err := wtGitRead(ctx, gitDir, "--git-dir="+gitDir, "rev-list", "-n", "1", "--all")
	return err == nil && commit == ""
}

// neverFilled reports whether git was stopped after it named the repository of an
// added submodule at checkout and before it made the index and the files.
func (p *submoduleReset) neverFilled(ctx context.Context, checkout, label string) bool {
	if !onlyGitFile(checkout) {
		return false
	}
	sub, err := p.repositoryOf(ctx, checkout, label)
	if err != nil {
		return false
	}
	_, err = os.Lstat(filepath.Join(sub.Dir, "index"))
	return errors.Is(err, fs.ErrNotExist)
}

// repositoryOf is the repository of the submodule checked out at checkout: one in
// the worktree's own admin record, with its files nowhere else.
func (p *submoduleReset) repositoryOf(ctx context.Context, checkout, label string) (submoduleGitDir, error) {
	dotGit := filepath.Join(checkout, ".git")
	rel, err := filepath.Rel(p.wtAbs, dotGit)
	if err == nil {
		err = refuseLinkedComponents(p.wtAbs, rel)
	}
	if info, lerr := os.Lstat(dotGit); err == nil && lerr == nil && info.Mode().IsRegular() {
		if gitDir, _, ok := resolveGitDirs(checkout); ok {
			sub, found := p.repositoryAt(gitDir)
			files, ok, _ := submoduleWorkTree(ctx, sub, p.wtAbs)
			if found && ok && pathIdentityKey(files) == pathIdentityKey(checkout) {
				return sub, nil
			}
		}
	}
	return submoduleGitDir{}, p.blocked(ruleResetBlockedDirty,
		"the repository of submodule %s is not in this worktree's record, so whether it holds work cannot be proved", label)
}

func (p *submoduleReset) repositoryAt(dir string) (submoduleGitDir, bool) {
	i := slices.IndexFunc(p.dirs, func(d submoduleGitDir) bool { return pathIdentityKey(d.Dir) == pathIdentityKey(dir) })
	if i < 0 {
		return submoduleGitDir{}, false
	}
	return p.dirs[i], true
}

// ─── the commits the target records ─────────────────────────────────────────

// submoduleRemote is the remote git fetches a submodule from.
func submoduleRemote(ctx context.Context, gitDir string) (string, error) {
	out, err := wtGitRead(ctx, gitDir, "--git-dir="+gitDir, "remote")
	if err != nil {
		return "", err
	}
	remotes := nonEmptyLines(out)
	if len(remotes) == 0 || slices.Contains(remotes, "origin") {
		return "origin", nil
	}
	return remotes[0], nil
}

// fetchCommit brings commit into the submodule repository at gitDir, unless it is
// there: by a plain fetch, or else by its id, as `git submodule update` does, and
// with that command's rule for the transports (a url comes from the repository).
// fetched is true when it had to be fetched.
func (p *submoduleReset) fetchCommit(ctx context.Context, gitDir, commit, label string) (fetched bool, err error) {
	held := func() (bool, error) {
		got, err := wtGitRead(ctx, gitDir, "--git-dir="+gitDir, "rev-parse", "--verify", "-q", commit+"^{commit}")
		return err == nil && got == commit, wtTimeoutOnly(err)
	}
	if ok, err := held(); ok || err != nil {
		return false, err
	}
	remote, err := submoduleRemote(ctx, gitDir)
	if err != nil {
		return false, p.unproved("the remote of submodule "+label+" could not be read", err)
	}
	why := "its remote does not have it"
	for _, what := range [][]string{{remote}, {remote, commit}} {
		timeout := submoduleFetchBudget(ctx)
		if timeout <= 0 {
			why = "no time was left"
			break
		}
		_, ferr := wtRunGitEnv(ctx, gitDir, timeout, []string{"GIT_PROTOCOL_FROM_USER=0"}, slices.Concat(
			[]string{"--git-dir=" + gitDir}, wtFetchArgs(nil, what[0], what[1:]...))...)
		if ok, err := held(); ok || err != nil {
			return true, err
		}
		if ferr != nil {
			why = worktreeGitDetail(p.mainRepo, ferr)
		}
		if wtGitTimedOut(ferr) {
			break
		}
	}
	return false, policyRefusal(ruleResetBlockedFetchFailed,
		fmt.Sprintf("submodule %s needs commit %s, which could not be fetched: %s", label, shortCommit(commit), why))
}

// submoduleFetchBudget is how long one fetch or clone for the submodules may
// run: what initSubmodules gives them, inside what the command has left.
func submoduleFetchBudget(ctx context.Context) time.Duration {
	return min(wtSubmoduleTimeout, worktreeFetchBudget(ctx))
}

// haveAdded brings the repositories of the added submodules here, nested ones
// included: a repository an earlier checkout left is used when nothing in it
// would be lost, and the others are cloned.
func (p *submoduleReset) haveAdded(ctx context.Context) error {
	var kept, missing []submoduleAdd
	for queue := p.adds; len(queue) > 0; queue = queue[1:] {
		add := queue[0]
		sub, found := p.repositoryAt(filepath.Join(add.Level.Modules, filepath.FromSlash(add.Name)))
		if !found {
			missing = append(missing, add)
			continue
		}
		nested, err := p.reuseRepository(ctx, sub, add)
		if errors.Is(err, errSubmoduleLeftAlone) {
			continue
		}
		if err != nil {
			return err
		}
		kept = append(kept, add)
		queue = append(queue, nested...)
	}
	for n := 0; len(missing) > 0; n++ {
		level := missing[0].Level
		var here, rest []submoduleAdd
		for _, add := range missing {
			if add.Level.Modules == level.Modules {
				here = append(here, add)
			} else {
				rest = append(rest, add)
			}
		}
		cloned, err := p.cloneAdded(ctx, level, here, filepath.Join(p.scratch(), strconv.Itoa(n)))
		if err != nil {
			return err
		}
		kept, missing = append(kept, cloned...), rest
	}
	p.adds = kept
	return nil
}

// reuseRepository makes the repository an earlier checkout left ready for add,
// and returns the submodules add has itself.
func (p *submoduleReset) reuseRepository(ctx context.Context, sub submoduleGitDir, add submoduleAdd) ([]submoduleAdd, error) {
	for _, d := range p.dirs {
		if !isPathWithin(sub.Dir, d.Dir) {
			continue
		}
		// git refuses every command in a repository whose files were deleted by hand.
		workTree, set, err := submoduleCoreWorkTree(ctx, p.wtAbs, d.Dir)
		if err != nil {
			return nil, p.unproved("the files of submodule "+d.Name+" could not be found", err)
		}
		if _, serr := os.Lstat(workTree); set && errors.Is(serr, fs.ErrNotExist) {
			if err := setSubmoduleCoreWorkTree(ctx, p.wtAbs, d.Dir, ""); err != nil {
				return nil, err
			}
		} else if set && isCheckedOut(workTree) && !p.goesAway(workTree) {
			return nil, p.blocked(ruleResetBlockedDirty, "submodule %s is to be added at %s, and it is checked out at another path",
				d.Name, add.label())
		}
		if err := allowLongPaths(ctx, p.wtAbs, d.Dir); err != nil {
			return nil, err
		}
	}
	if _, err := p.fetchCommit(ctx, sub.Dir, add.Commit, add.label()); err != nil {
		return nil, err
	}
	// After the fetch, which moves the tracking refs this proof reads.
	for _, d := range p.dirs {
		if isPathWithin(sub.Dir, d.Dir) {
			if err := p.workRefusal(submoduleWorkOf(ctx, d, p.wtAbs, p.pins, false)); err != nil {
				return nil, err
			}
		}
	}
	level := submoduleLevelOf(ctx, sub, add.checkout(), add.label(), add.Commit)
	level.Covered = true
	changes, err := gitlinkChanges(ctx, level, gitEmptyTree)
	if err != nil {
		return nil, p.unproved("the submodules of "+add.label()+" could not be read", err)
	}
	names, err := submoduleNames(ctx, level, changes)
	if err != nil {
		return nil, err
	}
	var nested []submoduleAdd
	for _, c := range changes {
		if name := names[c.Path]; name != "" {
			nested = append(nested, submoduleAdd{Level: level, Name: name, Path: c.Path, Commit: c.To})
		}
	}
	return nested, nil
}

// cloneAdded clones submodules of level with git's own `submodule update`, in a
// throwaway repository that borrows the objects of level, so that the worktree
// and its record are untouched until every one is here. It returns those git
// would also give a new worktree.
func (p *submoduleReset) cloneAdded(ctx context.Context, level submoduleLevel, adds []submoduleAdd, scratch string) ([]submoduleAdd, error) {
	failed := func(err error) ([]submoduleAdd, error) {
		labels := make([]string, 0, len(adds))
		for _, add := range adds {
			labels = append(labels, add.label())
		}
		return nil, policyRefusal(ruleResetBlockedFetchFailed, fmt.Sprintf("the target adds submodule %s, which could not be cloned: %s",
			strings.Join(labels, ", "), worktreeGitDetail(p.mainRepo, err)))
	}
	objects, err := level.git(ctx, "rev-parse", "--git-path", "objects")
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(objects) {
		objects = filepath.Join(level.Dir, objects)
	}
	gitDir := filepath.Join(scratch, ".git")
	if _, err := wtGit(ctx, p.adminDir, "init", "-q", "--template=", scratch); err != nil {
		return failed(err)
	}
	if err := writeFileBelow(adminRecordBase(p.adminDir), filepath.Join(gitDir, "objects", "info", "alternates"),
		[]byte(filepath.ToSlash(objects)+"\n"), 0o644); err != nil {
		return failed(err)
	}
	// What `submodule update` reads of the parent's configuration: the remote a
	// relative url starts from, and a url its owner set in place of the declared one.
	copied := map[string]string{"remote." + level.Remote + ".url": "remote.origin.url"}
	for _, add := range adds {
		copied["submodule."+add.Name+".url"] = "submodule." + add.Name + ".url"
	}
	for key, as := range copied {
		value, err := level.git(ctx, "config", "--get", key)
		if err != nil && !gitConfigKeyAbsent(err) {
			return failed(err)
		}
		if value == "" {
			continue
		}
		if _, err := wtGit(ctx, scratch, "config", as, value); err != nil {
			return failed(err)
		}
	}
	// The index only: git reads .gitmodules from it, and the commit's other files
	// are not needed.
	if _, err := wtGit(ctx, scratch, "read-tree", level.Commit); err != nil {
		return failed(err)
	}
	paths := make([]string, 0, len(adds))
	for _, add := range adds {
		paths = append(paths, add.Path)
	}
	timeout := submoduleFetchBudget(ctx)
	if timeout <= 0 {
		return failed(errors.New("no time was left"))
	}
	if _, err := wtRunGitIn(ctx, scratch, timeout, slices.Concat([]string{"-c", "core.longpaths=true",
		"submodule", "update", "--init", "--recursive", "--checkout", "--"}, paths)...); err != nil {
		return failed(err)
	}

	repos, overflow, err := findSubmoduleGitDirs(gitDir)
	if err != nil || overflow {
		return failed(errors.Join(err, errors.New("their repositories could not be listed")))
	}
	for _, d := range repos {
		if err := setSubmoduleCoreWorkTree(ctx, p.wtAbs, d.Dir, ""); err != nil {
			return failed(err)
		}
		if err := allowLongPaths(ctx, p.wtAbs, d.Dir); err != nil {
			return failed(err)
		}
	}
	var cloned []submoduleAdd
	for _, add := range adds {
		from := filepath.Join(gitDir, "modules", filepath.FromSlash(add.Name))
		if !isGitDirectory(from) {
			continue // left out by the owner's submodule.active, as at creation
		}
		p.clones = append(p.clones, [2]string{from, filepath.Join(level.Modules, filepath.FromSlash(add.Name))})
		cloned = append(cloned, add)
	}
	return cloned, nil
}

// scratch is where this reset keeps what it clones and moves aside: in the admin
// record, so that a clone's repository is renamed into place.
func (p *submoduleReset) scratch() string { return filepath.Join(p.adminDir, resetScratchDir) }

// makeScratch makes the scratch folder when it is absent, in the admin record
// itself: neither may be a link to somewhere else.
func (p *submoduleReset) makeScratch() error {
	record, err := openAdminRecord(p.adminDir)
	if err != nil {
		return err
	}
	defer record.Close()
	scratch, err := record.makeDir(resetScratchDir, 0o755)
	scratch.Close()
	return err
}

// discardScratch deletes the scratch folder. What was moved aside into it is in
// its submodule's repository, and only clones are left otherwise.
func (p *submoduleReset) discardScratch() {
	if p.adminDir == "" {
		return
	}
	if _, err := linkSafeRemoveWithin(adminRecordBase(p.adminDir), p.scratch(), nil); err != nil {
		logLocalOnly("[worktree-reset] %s was not deleted: %v", p.scratch(), err)
	}
}

// submoduleCoreWorkTree is where the repository at gitDir says its files are. Read
// with --file, because git refuses to run in a repository whose files are gone.
func submoduleCoreWorkTree(ctx context.Context, runIn, gitDir string) (path string, set bool, err error) {
	value, err := wtGitRead(ctx, runIn, "config", "--file", filepath.Join(gitDir, "config"), "--get", "core.worktree")
	if gitConfigKeyAbsent(err) || (err == nil && value == "") {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !filepath.IsAbs(value) {
		value = filepath.Join(gitDir, value)
	}
	return filepath.Clean(value), true, nil
}

// setSubmoduleCoreWorkTree records where the files of the repository at gitDir
// are, or, with "", that it has none.
func setSubmoduleCoreWorkTree(ctx context.Context, runIn, gitDir, workTree string) error {
	args := []string{"config", "--file", filepath.Join(gitDir, "config")}
	if workTree != "" {
		if rel, err := filepath.Rel(gitDir, workTree); err == nil {
			workTree = rel // as git writes it
		}
		args = append(args, "core.worktree", filepath.ToSlash(workTree))
	} else if _, set, err := submoduleCoreWorkTree(ctx, runIn, gitDir); err != nil || !set {
		return err
	} else {
		args = append(args, "--unset-all", "core.worktree")
	}
	_, err := wtGit(ctx, runIn, args...)
	return err
}

// allowLongPaths lets git handle the files of the submodule repository at gitDir
// past Windows' path limit, as createWorktree does for the worktree's own.
func allowLongPaths(ctx context.Context, runIn, gitDir string) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	_, err := wtGit(ctx, runIn, "config", "--file", filepath.Join(gitDir, "config"), "core.longpaths", "true")
	return err
}

// ─── the move ───────────────────────────────────────────────────────────────

// prepare puts the cloned repositories in place and takes the files of the
// submodules that go away out of the worktree, leaving an empty folder: git
// removes that or puts the target's files there, and would leave the files
// themselves behind as untracked ones. Moved aside, not deleted, so that a file
// another process holds open stops it with everything still in place. Last it
// records the reset as pending.
func (p *submoduleReset) prepare(ctx context.Context) error {
	for _, m := range p.moves {
		// Once more, as below: a commit made in it since then may be on no branch, and
		// the worktree's own status shows nothing of a submodule it is told to ignore.
		if err := p.stillToMove(ctx, m); err != nil {
			return err
		}
		if err := allowLongPaths(ctx, p.wtAbs, m.Repo.Dir); err != nil {
			return err
		}
	}
	for _, c := range p.clones {
		err := p.placeRepository(c[0], c[1])
		if err != nil {
			return fmt.Errorf("the branch was not reset, because a submodule it needs could not be put in place: %w", err)
		}
	}
	for i := range p.aways {
		a := &p.aways[i]
		// Proved once more: a clone or a fetch since then can have taken a minute.
		err := p.provenKept(ctx, a.Repos[0], a.Label, a.Checkout)
		if err == nil {
			err = p.awayKept(ctx, *a)
		}
		if err == nil {
			if terr := p.takeAway(ctx, a, filepath.Join(p.scratch(), "away-"+strconv.Itoa(i))); terr != nil {
				err = policyRefusal(ruleResetBlockedDirty, fmt.Sprintf("submodule %s goes away, and its files could not be taken out: %s",
					a.Label, withoutPaths(terr)))
			}
		}
		if err != nil {
			if berr := p.putBack(ctx); berr != nil {
				return fmt.Errorf("%w; %s", err, berr)
			}
			return err
		}
	}
	if len(p.moves)+len(p.adds) == 0 {
		return nil
	}
	if err := replaceAdminRecordFile(p.adminDir, resetPendingFile, []byte(p.from+" "+p.to+"\n")); err != nil {
		err = fmt.Errorf("the branch was not reset, because that could not be recorded: %w", err)
		return errors.Join(err, p.putBack(ctx))
	}
	return nil
}

func (p *submoduleReset) pendingFile() string { return filepath.Join(p.adminDir, resetPendingFile) }

// settled ends what resetPendingFile stands for.
func (p *submoduleReset) settled() {
	if p.adminDir == "" {
		return
	}
	if err := removeOneWithin(adminRecordBase(p.adminDir), p.pendingFile()); err != nil {
		logLocalOnly("[worktree-reset] %s was not deleted: %v", p.pendingFile(), err)
	}
}

// withoutPaths is the reason of a failed file operation: its paths are this
// computer's, and the answer already names the submodule.
func withoutPaths(err error) string {
	var link *os.LinkError
	var path *fs.PathError
	var refusal *strictRefusal
	switch {
	case errors.As(err, &refusal):
		return "it " + refusal.why.Error()
	case errors.As(err, &link):
		return link.Op + ": " + link.Err.Error()
	case errors.As(err, &path):
		return path.Op + ": " + path.Err.Error()
	}
	return err.Error()
}

// placeRepository moves a cloned repository out of the scratch folder to where the
// admin record keeps the one of its submodule.
func (p *submoduleReset) placeRepository(from, to string) error {
	base := adminRecordBase(p.adminDir)
	above, err := makeDirsWithin(base, filepath.Dir(to), 0o755)
	if err != nil {
		return err
	}
	above.Close()
	return renameWithin(base, from, to)
}

func (p *submoduleReset) takeAway(ctx context.Context, a *submoduleAway, aside string) error {
	if err := p.makeScratch(); err != nil {
		return err
	}
	if err := renameBetween(p.wtAbs, a.Checkout, adminRecordBase(p.adminDir), aside); err != nil {
		return err
	}
	a.aside, a.workTrees = aside, map[string]string{}
	if emptied, err := makeDirsWithin(p.wtAbs, a.Checkout, 0o755); err != nil {
		return err
	} else {
		emptied.Close()
	}
	// A repository that names files which are gone fails every git command, and
	// with them the proofs of a later removal.
	for _, d := range a.Repos {
		workTree, set, err := submoduleCoreWorkTree(ctx, p.wtAbs, d.Dir)
		if err == nil && set {
			a.workTrees[d.Dir] = workTree
			err = setSubmoduleCoreWorkTree(ctx, p.wtAbs, d.Dir, "")
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// putBack undoes prepare when the branch did not move.
func (p *submoduleReset) putBack(ctx context.Context) error {
	p.settled()
	var errs []error
	for _, a := range p.aways {
		if a.aside == "" {
			continue
		}
		if err := removeOneWithin(p.wtAbs, a.Checkout); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := renameBetween(adminRecordBase(p.adminDir), a.aside, p.wtAbs, a.Checkout); err != nil {
			errs = append(errs, err)
			continue
		}
		for gitDir, workTree := range a.workTrees {
			errs = append(errs, setSubmoduleCoreWorkTree(ctx, p.wtAbs, gitDir, workTree))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("the files of a submodule were not put back (`git submodule update` brings them): %w", err)
	}
	return nil
}

// finish brings every planned submodule to the commit the target records, and
// returns what did not get there clean. All of them are here already, so nothing
// is fetched.
func (p *submoduleReset) finish(ctx context.Context) []string {
	var checks []func() string
	check := func(label, checkout, commit string, err error) {
		checks = append(checks, func() string { return p.notAt(ctx, label, checkout, commit, err) })
	}
	for _, m := range p.moves {
		// One that somebody moved even now stays where it is, and is reported.
		head, err := p.commitAt(ctx, m.Label, m.Checkout)
		if err == nil && head == m.From {
			// planPresent found no ignored file in the way: one that is there now is new.
			_, err = wtGitNetwork(ctx, m.Checkout,
				"checkout", "--quiet", "--no-recurse-submodules", "--no-overwrite-ignore", "--detach", m.Commit)
		}
		check(m.Label, m.Checkout, m.Commit, err)
	}
	for _, add := range p.adds {
		var err error
		if !add.Level.Covered {
			_, err = wtGitNetwork(ctx, add.Level.Checkout,
				"submodule", "update", "--init", "--recursive", "--checkout", "--no-fetch", "--", add.Path)
		}
		check(add.label(), add.checkout(), add.Commit, err)
	}
	// Once all have moved: one is clean only when those nested in it are.
	var found []string
	for _, notAt := range checks {
		if text := notAt(); text != "" {
			found = append(found, text)
		}
	}
	if len(found) == 0 {
		p.settled()
	}
	return found
}

// notAt says how the submodule at checkout is not clean at commit, or "". err is
// what git said when it was brought there.
func (p *submoduleReset) notAt(ctx context.Context, label, checkout, commit string, err error) string {
	at := "is not checked out, not at"
	if isCheckedOut(checkout) {
		head, herr := wtGitRead(ctx, checkout, "rev-parse", "--verify", "-q", "HEAD")
		if herr == nil && head == commit {
			changed, serr := worktreeStatus(ctx, checkout, true, false)
			if serr == nil && len(changed) == 0 {
				return ""
			}
			at = "did not end clean at"
		} else if head != "" {
			at = "is at " + shortCommit(head) + ", not at"
		}
	}
	text := fmt.Sprintf("submodule %s %s %s", label, at, shortCommit(commit))
	if err != nil {
		text += ": " + worktreeGitDetail(p.mainRepo, err)
	}
	return text
}

// ─── an earlier reset that was stopped ──────────────────────────────────────

// finishEarlierReset completes the submodules of a reset of ours that moved HEAD
// and was stopped before it brought them along. The proof that they are ours to
// move: resetPendingFile names that reset, and the submodule is clean and exactly
// at the commit the HEAD before it recorded. Any other is left alone, now and from
// then on.
func finishEarlierReset(ctx context.Context, mainRepo string, wt resolvedWorktreePath, req worktreeEnsureRequest,
	state wtWorktreeState, res *worktreeEnsureResult) (wtWorktreeState, error) {
	from := headBeforePendingReset(wt.Abs, state.Head)
	if from == "" {
		return state, nil
	}
	incomplete := func(err error) error {
		var refused *worktreePolicyError
		if !errors.As(err, &refused) {
			return err
		}
		return policyRefusal(ruleResetIncomplete, fmt.Sprintf("an earlier reset moved the branch from %s to %s and left submodules behind: %s",
			from, state.Head, refused.Detail))
	}
	plan, err := planSubmoduleReset(ctx, mainRepo, wt, req, from, state.Head, true)
	defer plan.discardScratch()
	if errors.Is(err, errSubmoduleLeftAlone) {
		return state, nil
	}
	if err == nil {
		err = plan.haveAdded(ctx)
	}
	if err != nil {
		return state, incomplete(err)
	}
	if len(plan.moves)+len(plan.adds) == 0 {
		plan.settled()
		return state, nil
	}
	// The fetches can have taken minutes: these submodules go with the commit the
	// plan was made for.
	if err := stillWhereRead(ctx, wt.Abs, state); err != nil {
		return state, err
	}
	moving := context.WithoutCancel(ctx)
	if err := plan.prepare(moving); errors.Is(err, errSubmoduleLeftAlone) {
		// Somebody's since the plan was made. The next ensure leaves that one alone and
		// finishes the others.
		return state, errors.New("a submodule changed while those an earlier branch reset left behind were being finished")
	} else if err != nil {
		return state, err
	}
	if found := plan.finish(moving); len(found) > 0 {
		return state, incomplete(policyRefusal(ruleResetIncomplete, strings.Join(found, "; ")))
	}
	res.Notes = append(res.Notes, "finished the submodules an earlier branch reset left behind: "+plan.labels())
	plan.noteGit(res)
	return wtReadStateStrict(moving, wt.Abs)
}

// labels names the submodules the plan brought to the target.
func (p *submoduleReset) labels() string {
	var labels []string
	for _, m := range p.moves {
		labels = append(labels, m.Label)
	}
	for _, add := range p.adds {
		labels = append(labels, add.label())
	}
	return strings.Join(labels, ", ")
}

// noteGit notes a git that lacks a submodule fix, when the plan ran it on one.
func (p *submoduleReset) noteGit(res *worktreeEnsureResult) {
	if len(p.moves)+len(p.adds) > 0 {
		noteUnpatchedSubmoduleGit(res)
	}
}

// headBeforePendingReset is the commit HEAD was at before the reset to head that
// resetPendingFile names, or "".
func headBeforePendingReset(worktree, head string) string {
	gitDir, _, ok := resolveGitDirs(worktree)
	if !ok {
		return ""
	}
	// Of a missing one there is nothing to finish, as of one that cannot be read.
	pending, _ := os.ReadFile(filepath.Join(gitDir, resetPendingFile))
	from, to, _ := strings.Cut(strings.TrimSpace(string(pending)), " ")
	if to != head || !gitShaPattern.MatchString(from) {
		return ""
	}
	return from
}
