// File: worktree_stale_lock.go
// -----------------------------------------------------------------------------
// A lock file that a git left behind when it was killed, or when the computer lost
// power.
//
// git makes `<file>.lock` before it writes a file, and no other git writes that file
// while the lock is there. One that nobody holds any more stops every commit in the
// worktree until somebody deletes it. So an ensure of a worktree that stands looks at
// the three that stop work in it: those of its own index and HEAD, and that of the
// branch it is on.
//
// One that no git can hold is moved aside, into git's record of the worktree, and never
// deleted. One that a git may hold is waited for, and then the ensure is refused with
// still_in_progress.
//
// Every other lock of the repository is about the person's own clone: none is touched.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/process"
)

// gitLockLeftAfter is how old a lock is at least before it can count as left behind,
// unless the computer was started since. The sync of the repositories has the same limit.
const gitLockLeftAfter = 10 * time.Minute

// gitLockStartSkew is how much later than its lock a git may seem to have started and
// still be the one that wrote it.
const gitLockStartSkew = 2 * time.Second

// gitLockPatience is how long an ensure waits for a git to end, which normally has less
// left to do. A var for the tests, as are the three below.
var gitLockPatience = 10 * time.Second

var (
	gitLockPause = time.Second
	// gitLockBeforeMove is called between the last look at a lock and its move.
	gitLockBeforeMove = func(path string) {}
	gitProcesses      = listGitProcesses
	computerStarted   = func(ctx context.Context) (time.Time, error) {
		at, err := host.BootTimeWithContext(ctx)
		return time.Unix(int64(at), 0), err
	}
)

// gitLock is one lock file that stops work in a worktree.
type gitLock struct {
	// shared is the repository's own git folder, and record git's record of the worktree
	// and file the lock, both below it.
	shared, record, file string
	// aside is what the name begins with that it is moved aside as.
	aside string
}

// worktreeLocks are the locks that stop work in the worktree that has the record adminDir.
func worktreeLocks(adminDir string) []gitLock {
	shared := adminRecordBase(adminDir)
	record := "worktrees/" + filepath.Base(adminDir)
	locks := []gitLock{
		{shared, record, record + "/index.lock", "index.lock"},
		{shared, record, record + "/HEAD.lock", "HEAD.lock"},
	}
	head, err := readAdminRecordFile(adminDir, "HEAD")
	if branch, ok := strings.CutPrefix(head, "ref: refs/heads/"); err == nil && ok {
		// Not beside the branch: git takes every file there for a branch.
		locks = append(locks, gitLock{shared, record, "refs/heads/" + branch + ".lock", "branch.lock"})
	}
	return locks
}

func (l gitLock) path() string { return filepath.Join(l.shared, filepath.FromSlash(l.file)) }

// look says whether the lock is there. What is no file, and what cannot be looked at, is
// no lock to this app: git itself then says what is wrong.
func (l gitLock) look() (strictEntry, bool) {
	folder, name, err := openStrictParent(l.shared, l.file)
	if err != nil {
		return strictEntry{}, false
	}
	defer folder.Close()
	e, err := folder.lstat(name)
	return e, err == nil && e.kind == strictOther
}

// sameLock reports whether two looks saw one file. A rename keeps both.
func sameLock(a, b strictEntry) bool { return a.size == b.size && a.modified.Equal(b.modified) }

// clearLeftLocks moves the locks of the worktree with the record adminDir aside that a git
// left behind, and returns what to tell a person. For one that a git may hold it waits as
// long as patience says, and refuses the worktree when it is still there then. Without a
// lock this is three looks at the disk.
func clearLeftLocks(ctx context.Context, adminDir string, patience time.Duration) (notes []string, err error) {
	if adminDir == "" {
		return nil, nil
	}
	for _, lock := range worktreeLocks(adminDir) {
		note, err := lock.clear(ctx, patience)
		if err != nil {
			return notes, err
		}
		if note != "" {
			notes = append(notes, note)
		}
	}
	return notes, nil
}

func (l gitLock) clear(ctx context.Context, patience time.Duration) (note string, err error) {
	first, there := l.look()
	began := time.Now()
	for seen := first; there && sameLock(seen, first); seen, there = l.look() {
		why := l.keptBy(ctx, seen)
		if why == "" {
			moved, err := l.moveAside(seen)
			if err == nil {
				if !moved {
					return "", nil
				}
				return fmt.Sprintf("A git program that had stopped left %s in this folder, written %s ago. It was moved aside, so commits work again.",
					filepath.Base(l.file), agoForPeople(seen.modified)), nil
			}
			why = fmt.Sprintf("A git program that had stopped left %s, written %s ago, and it could not be moved aside (%v). "+
				"AI Expedite tries again. Delete that file if this stays.", l.path(), agoForPeople(seen.modified), err)
		}
		if time.Since(began) >= patience {
			return "", policyRefusal(ruleStillInProgress, why)
		}
		select {
		case <-ctx.Done():
			return "", policyRefusal(ruleStillInProgress, why)
		case <-time.After(gitLockPause):
		}
	}
	return "", nil
}

// keptBy is the refusal of a worktree whose lock a git may still hold, or "".
func (l gitLock) keptBy(ctx context.Context, lock strictEntry) string {
	what := fmt.Sprintf("%s, written %s ago", filepath.Base(l.file), agoForPeople(lock.modified))
	if time.Since(lock.modified) < gitLockLeftAfter && !writtenBeforeStart(ctx, lock.modified) {
		return fmt.Sprintf("git is at work in this folder (%s). AI Expedite tries again. "+
			"If no git is running, it clears this by itself after %.0f minutes.", what, gitLockLeftAfter.Minutes())
	}
	holder, err := gitThatMayHold(ctx, l.shared, lock.modified)
	switch {
	case err != nil:
		return fmt.Sprintf("git may be at work in this folder (%s), and which programs run on this computer could not be read (%v). "+
			"AI Expedite tries again. If no git is running, delete %s.", what, err, l.path())
	case holder != 0:
		return fmt.Sprintf("git may be at work in this folder (%s): a git that was already running then still runs (process number %d). "+
			"AI Expedite tries again, and goes on once that git has ended.", what, holder)
	}
	return ""
}

func writtenBeforeStart(ctx context.Context, written time.Time) bool {
	started, err := computerStarted(ctx)
	return err == nil && written.Before(started.Add(-osBootTimeTolerance))
}

// moveAside renames the lock that was judged, and no other: one that came into its place
// meanwhile goes back. moved is false when there is nothing to do any more.
func (l gitLock) moveAside(judged strictEntry) (moved bool, err error) {
	folder, name, err := openStrictParent(l.shared, l.file)
	if err != nil {
		return false, err
	}
	defer folder.Close()
	record, err := openStrictBelow(l.shared, l.record)
	if err != nil {
		return false, err
	}
	defer record.Close()
	now, err := folder.lstat(name)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !sameLock(now, judged) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	gitLockBeforeMove(l.path())
	aside := l.aside + ".stale-" + time.Now().UTC().Format("20060102T150405Z")
	if err := folder.rename(name, record, aside, false); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if now, err = record.lstat(aside); err == nil && !sameLock(now, judged) {
		return false, record.rename(aside, folder, name, false)
	}
	return true, nil
}

// agoForPeople is the time since then in its largest unit.
func agoForPeople(then time.Time) string {
	n, unit := int(sinceForPeople(then).Seconds()), "second"
	for _, larger := range []struct {
		of   int
		name string
	}{{60, "minute"}, {60, "hour"}, {24, "day"}} {
		if n < larger.of {
			break
		}
		n, unit = n/larger.of, larger.name
	}
	if n != 1 {
		unit += "s"
	}
	return fmt.Sprintf("%d %s", n, unit)
}

// ─── who may hold it ────────────────────────────────────────────────────────

// gitProcess is a running git.
type gitProcess struct {
	pid int32
	// started is zero when it could not be read.
	started time.Time
	args    []string
	// dir is its current folder, or "" when that could not be read.
	dir string
}

// gitThatMayHold is the process number of a git that may have written a lock of the
// repository whose shared git folder this is at written, or 0. An error is a list of
// processes that could not be read, and says that there may be one.
func gitThatMayHold(ctx context.Context, shared string, written time.Time) (int32, error) {
	ctx, cancel := context.WithTimeout(ctx, processCwdScanTimeout)
	defer cancel()
	running, err := gitProcesses(ctx, written.Add(gitLockStartSkew))
	if err != nil {
		return 0, err
	}
	for _, p := range running {
		if !p.started.After(written.Add(gitLockStartSkew)) && !p.worksElsewhere(shared) {
			return p.pid, nil
		}
	}
	return 0, nil
}

// gitDaemons are git's own long-lived helpers, which write nothing in a repository.
var gitDaemons = []string{"fsmonitor--daemon", "credential-cache--daemon"}

// worksElsewhere reports whether the process is known to work on another repository than
// the one with this shared git folder. git goes to the top of its repository before it
// takes a lock there.
func (p gitProcess) worksElsewhere(shared string) bool {
	dir := p.dir
options:
	for i := 1; i < len(p.args); i++ {
		switch a := p.args[i]; {
		case a == "-C" && i+1 < len(p.args):
			i++
			if dir = joinUnlessAbs(dir, p.args[i]); !filepath.IsAbs(dir) {
				return false
			}
		case a == "-c":
			i++
		case strings.HasPrefix(a, "--git-dir"), strings.HasPrefix(a, "--work-tree"):
			return false
		case !strings.HasPrefix(a, "-"):
			if slices.Contains(gitDaemons, a) {
				return true
			}
			break options
		}
	}
	if !filepath.IsAbs(dir) {
		return false
	}
	top := enclosingRepositoryWithin(dir, "")
	if top == "" {
		return false
	}
	_, common, ok := resolveGitDirs(top)
	return ok && isDirPath(common) && !sameFolder(common, shared)
}

// listGitProcesses is every running git that did not start after limit.
func listGitProcesses(ctx context.Context, limit time.Time) ([]gitProcess, error) {
	pids, err := gitProcessIDs(ctx)
	if err != nil {
		return nil, err
	}
	var found []gitProcess
	for _, pid := range pids {
		p := &process.Process{Pid: pid}
		git := gitProcess{pid: pid}
		if at, err := p.CreateTimeWithContext(ctx); err == nil {
			git.started = time.UnixMilli(at)
		}
		if git.started.After(limit) {
			continue
		}
		git.args, _ = p.CmdlineSliceWithContext(ctx)
		git.dir, _ = p.CwdWithContext(ctx)
		// Asked last: of one that ends while it is looked at, nothing can be read.
		if !gitProcessEnded(ctx, pid) {
			found = append(found, git)
		}
	}
	return found, ctx.Err()
}

func isGitProgramName(name string) bool { return cliSessionProcessName(name) == "git" }

// ─── a lock that a fetch names ──────────────────────────────────────────────

// lockNamedByGit finds the lock file in an error text of git's, in any language.
var lockNamedByGit = regexp.MustCompile(`'([^'\r\n]+\.lock)'`)

// lockInTheWayOf says more about the lock file that stopped a git call in the
// repository, or "". It is the person's own, so nothing is done about it.
func lockInTheWayOf(err error, shared string) string {
	named := lockNamedByGit.FindStringSubmatch(err.Error())
	if named == nil {
		return ""
	}
	inside, ok := pathInside(shared, filepath.FromSlash(named[1]))
	if !ok {
		return ""
	}
	rel, err := filepath.Rel(shared, inside)
	if err != nil {
		return ""
	}
	l := gitLock{shared: shared, file: filepath.ToSlash(rel)}
	lock, there := l.look()
	if !there {
		return ""
	}
	return fmt.Sprintf(" (%s was written %s ago. If no git is running in this repository, delete that file.)", l.path(), agoForPeople(lock.modified))
}
