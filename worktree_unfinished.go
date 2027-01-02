// File: worktree_unfinished.go
// -----------------------------------------------------------------------------
// A worktree is complete, or it is marked as unfinished.
//
// Making one is several steps: git's checkout, the approved files, the submodules.
// This app or its git can be killed in any of them, and git then lists the folder
// like a finished one. So a mark is written BEFORE git starts and removed as the
// LAST step (worktreeTurn.startMaking, finishMaking), and nothing takes a folder
// with a mark for a worktree:
//
//   - a making that fails is taken away by the ensure that made it: the folder
//     through the trash, then git's one record. The branch stays;
//   - one that was cut off is made again from the start by the next ensure. It is
//     completed in place in one case only: it was cut off after git's checkout, while
//     saved work was being put back (worktreeMark.Restoring). That is never thrown
//     away, and the ensure that asks for the same saved work goes on with it;
//   - neither happens while something in the folder is somebody's. That is refused
//     with incomplete_keeps_work, and a person decides.
//
// What is somebody's is one rule, for an ensure, a removal and a review alike
// (unfinishedWorktree.holds). git writes the index of a checkout last. Without one it
// was still writing, and a file that is cut short is its own. With one it had ended,
// so the folder is judged like any other worktree, and so is each submodule by its own
// index. A power cut can leave files that read as zeros although the index is there:
// such a folder is refused too, and a person looks at it. Rather ask than delete.
//
// git takes a making that fails back by itself: it unlocks its record, deletes that file
// by file, and then the folder. A git that is ended has often begun with it, because its
// checkout ended first. So the record can be there in part, or gone, or another
// worktree's by now: git gives a freed name to the next one. What the folder should hold
// is then known from the mark, which names the commit.
//
// The mark is a file of ours, `<root>/aixwt/.aix-unfinished/<feature>~<repo>.making`,
// and not a lock on git's record (`git worktree add --lock`): it is there before
// git has made a record, it is the same with every version of git, git is called as
// before, and it can hold what the next start of the app needs, which is the git
// that was at work and the files that this app puts in.
//
// An app older than the mark left none. What tells its unfinished folder is that
// git's record of the worktree has no index, which git writes last in a checkout.
// Such a folder may have been given to a coding agent, so it is only made again
// when it holds exact files of its commit and nothing else.
// -----------------------------------------------------------------------------

package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	worktreeMarksSegment = ".aix-unfinished"
	makingMarkSuffix     = ".making"
	// resetMarkSuffix names the git that resets the branch of a finished worktree.
	// It is there only while that git runs.
	resetMarkSuffix = ".reset"
)

// worktreeQuietAfter is how long a checkout that no mark tells about must have
// written nothing before it counts as cut off. A var for the tests.
var worktreeQuietAfter = 2 * time.Minute

// worktreeMarkPatience is how long a turn tries to write or remove a mark that
// something holds open, as a virus scanner can: a whole checkout hangs on it. Only the
// turn waits. A var for the tests.
var worktreeMarkPatience = 10 * time.Second

// worktreeLastMoments is how long a program that is seen in an unfinished folder gets to
// end: the children of a git that was ended outlive it by a moment. A var for the tests.
var worktreeLastMoments = 2 * time.Second

// worktreeMakingStep is called after each step of a making. A test seam: a test
// stops the app there.
var worktreeMakingStep = func(step string) {}

// worktreeMark is what a mark says. One that holds nothing readable says nothing, and
// is a mark all the same.
type worktreeMark struct {
	Since time.Time `json:"since"`
	// At is what git makes the worktree at, as git is told it: a branch, or a ref. Commit
	// is the commit that was then, for when a ref has moved since.
	At     string `json:"at,omitempty"`
	Commit string `json:"commit,omitempty"`
	// Git is the git process at work. GitStarting: one was about to start, and
	// which one it is was not written down yet. GitSince and GitBoot are when that
	// was, by the clock and by the start of the computer.
	Git         *ledgerProcess `json:"git,omitempty"`
	GitStarting bool           `json:"gitStarting,omitempty"`
	GitSince    time.Time      `json:"gitSince,omitzero"`
	GitBoot     osBootStamp    `json:"gitBoot,omitzero"`
	// Files are the files this app puts into the new worktree, each named here
	// before it is written. Digests has the sha256 of each that is copied to its end.
	Files   []string          `json:"files,omitempty"`
	Digests map[string]string `json:"digests,omitempty"`
	// Restoring is the saved commit whose files this app began to put into the new
	// worktree, until the worktree is finished or every one of them is out again. The
	// folder then holds somebody's work and no leftover, whatever is in it. A finished
	// worktree has restorePendingFile for it instead, which ends with the restore.
	Restoring string `json:"restoring,omitempty"`
	// Reset is where the git that this mark names was moving the branch.
	Reset *worktreeResetNote `json:"reset,omitempty"`

	// unreadable is set when there may be a mark and reading it failed.
	unreadable error
}

// worktreeResetNote is a reset of a worktree's branch, for the ensure that finds it cut
// off.
type worktreeResetNote struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Target string `json:"target"`
	// OldTip says where the commit it moves away from is still held.
	OldTip string `json:"oldTip"`
}

func worktreeMarkPath(wt resolvedWorktreePath, suffix string) string {
	return filepath.Join(wt.Root, worktreeRootSegment, worktreeMarksSegment, wt.FeatureFolder+"~"+wt.RepoFolder+suffix)
}

// tryWorktreeMark runs do until it succeeds: a few times, or, while something holds the
// file, for as long as patience says.
func tryWorktreeMark(patience time.Duration, do func() error) error {
	began := time.Now()
	for try := 1; ; try++ {
		err := do()
		if err == nil || try >= 4 && !(isRenameBusyError(err) && time.Since(began) < patience) {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// worktreeMarkLimit is more than a mark with every file that an ensure may copy, or put
// back from a snapshot, takes.
const worktreeMarkLimit = 64 << 20

// readWorktreeMark returns wt's mark, and whether there is one. Only "not found" says
// that there is none. After any other error that stays the mark is unreadable, and its
// reader refuses, for now, to say what the folder is.
func readWorktreeMark(wt resolvedWorktreePath, suffix string) (worktreeMark, bool) {
	var raw []byte
	marked := true
	err := tryWorktreeMark(0, func() error {
		marks, name, err := openStrictParentOf(wt.Root, worktreeMarkPath(wt, suffix))
		if err == nil {
			raw, _, err = marks.readFile(name, worktreeMarkLimit)
			marks.Close()
		}
		if errors.Is(err, fs.ErrNotExist) {
			marked, err = false, nil
		}
		return err
	})
	if err != nil {
		return worktreeMark{unreadable: err}, true
	}
	var mark worktreeMark
	_ = json.Unmarshal(raw, &mark)
	return mark, marked
}

// writeWorktreeMark writes wt's mark. The marks' folder stays when its last mark goes:
// on Windows the marks of other worktrees cannot be read while it is being removed.
func writeWorktreeMark(wt resolvedWorktreePath, suffix string, mark worktreeMark) error {
	raw, err := json.MarshalIndent(mark, "", "  ")
	if err != nil {
		return err
	}
	path := worktreeMarkPath(wt, suffix)
	marks, err := makeDirsWithin(wt.Root, filepath.Dir(path), 0o755)
	if err != nil {
		return err
	}
	defer marks.Close()
	return tryWorktreeMark(worktreeMarkPatience, func() error { return marks.replaceFile(filepath.Base(path), raw, 0o600) })
}

// removeWorktreeMark removes wt's mark, when it has one.
func removeWorktreeMark(wt resolvedWorktreePath, suffix string, patience time.Duration) error {
	return tryWorktreeMark(patience, func() error { return removeOneWithin(wt.Root, worktreeMarkPath(wt, suffix)) })
}

// forgetRemovedWorktree drops what this app keeps of a worktree that a removal found
// gone or took away: its marks, and what its last ensure did and told nobody. An ensure
// that follows the removal makes the worktree again and writes a mark of its own, which
// must stay. So this takes the fence, which that ensure's work excludes, and looks that no
// folder stands there. A mark that is left behind is about nothing, and the next making
// replaces it.
func forgetRemovedWorktree(wt resolvedWorktreePath) {
	release, _, fenced := fenceFeatureFolder(filepath.Dir(wt.Abs))
	if !fenced {
		return
	}
	defer release()
	if _, err := os.Lstat(wt.Abs); !errors.Is(err, fs.ErrNotExist) {
		return
	}
	for _, suffix := range []string{makingMarkSuffix, resetMarkSuffix} {
		_ = removeWorktreeMark(wt, suffix, 0) // a few tries
	}
	_, _ = takeUntoldOutcome(wt)
}

// gitRuns is what is known of the git a mark names.
func (m worktreeMark) gitRuns() processProbeResult {
	switch {
	case m.Git != nil:
		return probeRecordedProcess(*m.Git)
	case m.GitStarting:
		return processUnknown
	}
	return processGone
}

// gitMayRun is gitRuns as one answer. A process that cannot be looked up counts as
// running for as long as the work could have taken, and one that the mark does not name
// for two minutes. A start that this clock has not reached yet, or from before the
// computer last started, is over.
func (m worktreeMark) gitMayRun() bool {
	if m.unreadable != nil {
		return true
	}
	switch m.gitRuns() {
	case processOurs:
		return true
	case processUnknown:
		limit := worktreeWorkLimit
		if m.Git == nil {
			limit = worktreeQuietAfter
		}
		age := time.Since(m.GitSince)
		return age >= 0 && age < limit && !osBootRebootProven(m.GitBoot, readOSBootStamp())
	}
	return false
}

// endOverdueGit ends the git a mark names once it has had the time that the work may
// take: this app was restarted since, and nothing else would.
func (m worktreeMark) endOverdueGit() {
	if m.Git != nil && time.Since(m.Since) > worktreeWorkLimit {
		endRecordedProcess(*m.Git, wtGitWaitDelay*5)
	}
}

// ─── the making ─────────────────────────────────────────────────────────────

// worktreeMaking is a worktree that a turn is making and has not finished.
type worktreeMaking struct {
	mainRepo string
	mark     worktreeMark
	// resumed: an earlier turn began it, and was cut off in its restore.
	resumed bool
	// restored is the files of the saved work that was put back.
	restored []string
}

// runWorktreeAdd runs `git worktree add` with options, for the turn whose work runs on
// ctx. It makes wt at at, which is a branch or a ref. The worktree counts as unfinished
// from before git starts.
func runWorktreeAdd(ctx context.Context, mainRepo string, wt resolvedWorktreePath, at string, options ...string) error {
	if t := worktreeTurnOf(ctx); t != nil {
		if err := t.startMaking(mainRepo, at); err != nil {
			return err
		}
		rev := at
		if len(options) == 0 {
			rev = "refs/heads/" + at // git takes the branch, also where a tag has its name
		}
		t.making.mark.Commit, _ = wtRevParse(ctx, mainRepo, rev+"^{commit}")
	}
	_, err := wtRunGitIn(notingGit(ctx), mainRepo, worktreeWorkLimit,
		slices.Concat([]string{"worktree", "add"}, options, []string{"--", wt.Abs, at})...)
	if err == nil {
		worktreeMakingStep("added")
	}
	return err
}

// startMaking marks the turn's worktree as unfinished.
func (t *worktreeTurn) startMaking(mainRepo, at string) error {
	t.does("checking out its files")
	// One that is left is about a folder that stood here before.
	if err := removeWorktreeMark(t.wt, resetMarkSuffix, worktreeMarkPatience); err != nil {
		return fmt.Errorf("not creating the worktree %s: an old mark of it could not be removed: %w", t.wt.Abs, err)
	}
	mark := worktreeMark{Since: time.Now(), At: at}
	if err := writeWorktreeMark(t.wt, makingMarkSuffix, mark); err != nil {
		return fmt.Errorf("not creating the worktree %s: its mark could not be written: %w", t.wt.Abs, err)
	}
	t.making = &worktreeMaking{mainRepo: mainRepo, mark: mark}
	return nil
}

// willPutInto names the files, relative to the worktree, that a step of the making
// is about to write into it. Every step that writes files calls it first: a file
// in an unfinished worktree that is neither git's nor named here is somebody's, and
// then the worktree is neither taken away nor made again.
func (t *worktreeTurn) willPutInto(files []string) error {
	if t.making == nil || len(files) == 0 {
		return nil
	}
	named := map[string]bool{}
	for _, file := range t.making.mark.Files {
		named[file] = true
	}
	for _, file := range files {
		if file = markedFile(file); !named[file] {
			named[file] = true
			t.making.mark.Files = append(t.making.mark.Files, file)
		}
	}
	if err := writeWorktreeMark(t.wt, makingMarkSuffix, t.making.mark); err != nil {
		return fmt.Errorf("the files to copy into the new worktree could not be noted: %w", err)
	}
	return nil
}

// willRestore is willPutInto for the files of the saved commit that a restore creates.
// From here on the folder is not taken away until restoreUndone.
func (t *worktreeTurn) willRestore(commit string, files []string) error {
	t.making.mark.Restoring = commit
	if len(files) > 0 {
		return t.willPutInto(files)
	}
	return writeWorktreeMark(t.wt, makingMarkSuffix, t.making.mark)
}

// restoreUndone follows a restore that put the new worktree back as it was. What stands
// at a path of one of its files now is somebody's, so the files are not named any more.
func (t *worktreeTurn) restoreUndone(files []string) error {
	mark := &t.making.mark
	mark.Restoring = ""
	t.forget(files)
	return writeWorktreeMark(t.wt, makingMarkSuffix, *mark)
}

// forget takes files out of the mark, without writing it.
func (t *worktreeTurn) forget(files []string) {
	out := map[string]bool{}
	for _, file := range files {
		out[markedFile(file)] = true
		delete(t.making.mark.Digests, markedFile(file))
	}
	t.making.mark.Files = slices.DeleteFunc(t.making.mark.Files, func(f string) bool { return out[f] })
}

// takeOutCopies removes what the seeding that was cut off had copied into the worktree,
// so that it is copied whole now. It leaves the files of keep (by pathIdentityKey), which
// the restore put there, and what somebody changed since.
func (t *worktreeTurn) takeOutCopies(keep map[string]bool) error {
	u := &unfinishedWorktree{wt: t.wt, mark: &t.making.mark}
	var out []string
	for _, file := range t.making.mark.Files {
		if keep[pathIdentityKey(file)] || !u.isOurs(untrackedEntry+file) {
			continue
		}
		if err := removeOneWithin(t.wt.Root, filepath.Join(t.wt.Abs, filepath.FromSlash(file))); err != nil {
			return fmt.Errorf("%s, which was perhaps copied in part only, could not be removed: %w", file, err)
		}
		out = append(out, file)
	}
	t.forget(out)
	return nil
}

func markedFile(file string) string {
	return filepath.ToSlash(filepath.Clean(filepath.FromSlash(file)))
}

// sumInWorktree is the sha256 of file, a path in the folder at wt, or "" when it cannot
// be read.
func sumInWorktree(wt resolvedWorktreePath, file string) string {
	rel, err := filepath.Rel(wt.Root, filepath.Join(wt.Abs, filepath.FromSlash(file)))
	if err != nil {
		return ""
	}
	contents := contentReader{root: wt.Root}
	defer contents.close()
	return contents.sum(rel)
}

// didPutInto follows willPutInto once that step has written its files. Each one in
// written is noted with what it holds, so that a later change of it is somebody's. Of
// the others, one that stands there was copied in part, and is ours without a digest. One
// that does not is no longer named.
func (t *worktreeTurn) didPutInto(files, written []string) error {
	if t.making == nil || len(files) == 0 {
		return nil
	}
	mark := &t.making.mark
	if mark.Digests == nil {
		mark.Digests = map[string]string{}
	}
	for _, file := range written {
		mark.Digests[markedFile(file)] = sumInWorktree(t.wt, file)
	}
	for _, file := range files {
		if there, err := isOnDisk(t.wt.Abs, file); err == nil && !there {
			mark.Files = slices.DeleteFunc(mark.Files, func(f string) bool { return f == markedFile(file) })
		}
	}
	if err := writeWorktreeMark(t.wt, makingMarkSuffix, *mark); err != nil {
		return fmt.Errorf("the files that were copied into the new worktree could not be noted: %w", err)
	}
	return nil
}

// finishMaking is the last step of a making: from here on the worktree is finished.
func (t *worktreeTurn) finishMaking() error {
	if t.making == nil {
		return nil
	}
	worktreeMakingStep("done")
	if err := removeWorktreeMark(t.wt, makingMarkSuffix, worktreeMarkPatience); err != nil {
		return fmt.Errorf("the new worktree is complete, but its mark as unfinished could not be removed: %w", err)
	}
	t.making = nil
	return nil
}

// takeAwayUnfinished takes away what the turn began to make and did not finish. What
// it cannot take away keeps its mark, for the next ensure.
func (t *worktreeTurn) takeAwayUnfinished() {
	if t.making == nil {
		return
	}
	mainRepo := t.making.mainRepo
	t.making = nil
	t.does("taking away what was made of it")
	// Not ended by the work's own limit, which may be why it did not finish.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.workCtx), wtGitNetworkTimeout)
	defer cancel()
	if err := takeUnfinishedAway(ctx, mainRepo, t.wt); err != nil {
		logLocalOnly("[worktree-ensure] %s was not finished, and was left as it is: %v", t.wt.Abs, err)
		return
	}
	if err := removeWorktreeMark(t.wt, makingMarkSuffix, worktreeMarkPatience); err != nil {
		logLocalOnly("[worktree-ensure] the mark of %s, which was taken away, could not be removed: %v", t.wt.Abs, err)
	}
}

// takeUnfinishedAway removes the unfinished worktree at wt and git's record of it.
// An error means that something of it is still there.
func takeUnfinishedAway(ctx context.Context, mainRepo string, wt resolvedWorktreePath) error {
	if _, err := os.Lstat(wt.Abs); errors.Is(err, fs.ErrNotExist) {
		// git takes its own failure away, but not when it was stopped first.
		adminDir, err := findAdminDirForPath(mainRepo, wt.Abs)
		if err == nil && adminDir != "" {
			err = clearStaleAdminRecord(ctx, mainRepo, adminDir, wt.Abs)
		}
		pruneEmptyFeatureDir(wt)
		return err
	}
	u, unfinished := unfinishedWorktreeAt(mainRepo, wt)
	if !unfinished {
		return fmt.Errorf("the worktree %s was left as it is: git finished its checkout just now", wt.Abs)
	}
	return u.makeRoom(ctx)
}

// worktreeGitNote writes the git a turn runs into its worktree's mark.
type worktreeGitNote struct {
	wt     resolvedWorktreePath
	suffix string
	mark   *worktreeMark
}

// noteForGit is where the turn notes its git: in the mark of the worktree it
// makes, or, for a finished worktree whose branch it resets, in one of its own.
func (t *worktreeTurn) noteForGit() *worktreeGitNote {
	if t.making != nil {
		return &worktreeGitNote{wt: t.wt, suffix: makingMarkSuffix, mark: &t.making.mark}
	}
	return &worktreeGitNote{wt: t.wt, suffix: resetMarkSuffix, mark: &worktreeMark{Since: time.Now(), Reset: t.resetting}}
}

func (n *worktreeGitNote) write() {
	if err := writeWorktreeMark(n.wt, n.suffix, *n.mark); err != nil {
		logLocalOnly("[worktree-ensure] which git works on %s could not be noted: %v", n.wt.Abs, err)
	}
}

func (n *worktreeGitNote) starting() {
	n.mark.GitStarting, n.mark.GitSince, n.mark.GitBoot = true, time.Now(), readOSBootStamp()
	n.write()
}

func (n *worktreeGitNote) started(proc *os.Process) {
	token, err := processStartToken(proc.Pid)
	if err != nil {
		return
	}
	n.mark.GitStarting = false
	n.mark.Git = &ledgerProcess{PID: proc.Pid, StartTime: token, PGID: processGroupOf(proc)}
	n.write()
}

func (n *worktreeGitNote) ended() {
	n.mark.GitStarting, n.mark.Git, n.mark.GitSince, n.mark.GitBoot = false, nil, time.Time{}, osBootStamp{}
	if n.suffix == makingMarkSuffix {
		n.write()
		return
	}
	if err := removeWorktreeMark(n.wt, n.suffix, worktreeMarkPatience); err != nil {
		logLocalOnly("[worktree-ensure] the note of the git that worked on %s could not be removed: %v", n.wt.Abs, err)
	}
}

// ─── an unfinished folder ───────────────────────────────────────────────────

// unfinishedWorktree is a folder at a worktree's path that was never finished.
type unfinishedWorktree struct {
	wt       resolvedWorktreePath
	mainRepo string
	// mark is nil for a folder that an older version of this app left.
	mark *worktreeMark
	// adminDir is git's record of it, "" when git has none.
	adminDir string
	// rest is where its record was, when git has deleted that or a part of it: what is left
	// is there. unread is why that cannot be told now.
	rest   string
	unread error
	// proved is the folder that is looked at, and the only one that may be taken away.
	proved folderIdentity
}

// unfinishedWorktreeAt looks at the folder at wt. unfinished is false when what
// stands there is a finished worktree, or none of ours. It runs no git.
//
// A finished worktree whose index somebody deleted by hand looks the same as an older
// version's unfinished one. Made again, it has the files back that were deleted in it on
// purpose. That is accepted: no content is lost.
func unfinishedWorktreeAt(mainRepo string, wt resolvedWorktreePath) (u *unfinishedWorktree, unfinished bool) {
	u = &unfinishedWorktree{wt: wt, mainRepo: mainRepo, adminDir: worktreeRecordOf(mainRepo, wt.Abs)}
	if mark, marked := readWorktreeMark(wt, makingMarkSuffix); marked {
		u.mark = &mark
		if u.adminDir == "" {
			u.rest, u.unread = u.restOfRecord()
		}
		return u, true
	}
	return u, u.adminDir != "" && !hasIndex(u.adminDir)
}

// commonDir is the git directory of the repository that the worktree is made from.
func (u *unfinishedWorktree) commonDir() string {
	if record := cmp.Or(u.adminDir, u.rest); record != "" {
		return adminRecordBase(record)
	}
	_, common, _ := resolveGitDirs(u.mainRepo)
	return common
}

// recordIsGoing reports whether the record at adminDir, of a worktree with a mark, is one
// that git had not finished making, or had begun to delete. A `git worktree add` whose
// checkout fails takes back what it made: it unlocks the record, deletes that file by
// file, and then the folder. Ended in the middle of it, as it is when its checkout is
// ended first, it leaves a record that git cannot read. In such a one nothing is
// anybody's, except an operation that was stopped, a submodule's repository, which git
// puts into none that it makes, a ref of its own or a commit on no branch (refsInRest), and
// what its index has that is not the commit's (stagedInRest).
func recordIsGoing(adminDir string) bool {
	line := func(name string) string {
		text, err := readAdminRecordFile(adminDir, name)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err.Error() // it is there
		}
		return strings.Trim(text, "\x00") // all that a power cut can leave of it
	}
	head := line("HEAD")
	return head == "" || line("commondir") == "" || head == refTableStubHead && lacksRefTables(adminDir)
}

// lacksRefTables reports whether the record at adminDir, whose refs are in reftable, has
// no list of its tables yet, or any more, or lacks one that the list names. git replaces
// the list as a whole, when the tables that it names are there.
func lacksRefTables(adminDir string) bool {
	var list []byte
	var entries []strictEntry
	record, err := openAdminRecord(adminDir)
	if err == nil {
		defer record.Close()
		var tables *strictDir
		if tables, err = record.dir("reftable"); err == nil {
			defer tables.Close()
			if list, _, err = tables.readFile("tables.list", gitPointerLimit); err == nil {
				entries, err = tables.list()
			}
		}
	}
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	names := strings.Fields(strings.Trim(string(list), "\x00"))
	return len(names) == 0 || slices.ContainsFunc(names, func(name string) bool {
		return !slices.ContainsFunc(entries, func(e strictEntry) bool { return e.name == name })
	})
}

// refTableStubHead is the HEAD file of a repository, or a record, whose HEAD is in reftable.
const refTableStubHead = "ref: refs/heads/.invalid"

// restOfRecord is where the record of a folder without one was, when git left a part of
// it there: the folder's `.git` still says where.
func (u *unfinishedWorktree) restOfRecord() (string, error) {
	gitDir, _, ok := resolveGitDirs(u.wt.Abs)
	if !ok || !u.isRecordPlace(gitDir) {
		return "", nil
	}
	is, err := isRestOfRecord(gitDir)
	if err != nil {
		return "", fmt.Errorf("what is left of git's record of it, at %s, could not be read: %w", gitDir, err)
	}
	if !is {
		return "", nil
	}
	return gitDir, nil
}

// isRestOfRecord reports whether dir holds what git left of a record that it was deleting.
// git gives a freed name to the next worktree, and writes that one's lock and then its
// back-pointer before anything else. So what has a back-pointer, or nothing but a lock,
// can be the record of another worktree.
func isRestOfRecord(dir string) (bool, error) {
	record, err := openAdminRecord(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer record.Close()
	entries, err := record.list()
	named := func(name string) func(strictEntry) bool { return func(e strictEntry) bool { return e.name == name } }
	return err == nil && !slices.ContainsFunc(entries, named("gitdir")) &&
		len(slices.DeleteFunc(entries, named("locked"))) > 0, err
}

// isRecordPlace reports whether gitDir is where the repository keeps the record of a
// worktree, whether there is one or not.
func (u *unfinishedWorktree) isRecordPlace(gitDir string) bool {
	_, common, ok := resolveGitDirs(u.mainRepo)
	return ok && sameFolder(filepath.Dir(gitDir), filepath.Join(common, "worktrees"))
}

// takeRestAway deletes what git left of the record, once the folder and its `.git` are
// gone. Nothing waits for it: git lists no such record, and its branch is free.
func (u *unfinishedWorktree) takeRestAway() {
	if u.rest == "" {
		return
	}
	is, err := isRestOfRecord(u.rest) // another worktree may have its place by now
	if is {
		err = removeAdminRecord(u.rest)
	}
	if err != nil {
		logLocalOnly("[worktree-ensure] what git left of the record of %s could not be removed: %v", u.wt.Abs, err)
	}
}

// hasIndex reports whether the checkout of the repository at gitDir came to its end:
// git writes the index last.
func hasIndex(gitDir string) bool {
	if gitDir == "" {
		return false
	}
	_, err := os.Lstat(filepath.Join(gitDir, "index"))
	return !errors.Is(err, fs.ErrNotExist)
}

// worktreeRecordOf is the record mainRepo keeps of the worktree at path, or "":
// the one its pointer names, when that record names it back, or, for a folder with
// no pointer, the one that names the folder.
func worktreeRecordOf(mainRepo, path string) string {
	_, common, ok := resolveGitDirs(mainRepo)
	if !ok {
		return ""
	}
	if gitDir, _, ok := resolveGitDirs(path); ok {
		adminDir := filepath.Join(common, "worktrees", filepath.Base(gitDir))
		if !sameFolder(gitDir, adminDir) {
			return ""
		}
		if back, err := adminRecordBackPointer(adminDir); err != nil || !sameFolder(back, filepath.Join(path, ".git")) {
			return ""
		}
		return adminDir
	}
	adminDir, err := findAdminDirForPath(mainRepo, path)
	if err != nil {
		return ""
	}
	return adminDir
}

// leftoverAddLock reports whether the lock on a record is the one git itself holds
// while it adds the worktree, left behind: no owner locked that worktree. The text
// is translated, so while the record has no index the order of the files counts too:
// git writes its lock before the back-pointer.
func leftoverAddLock(adminDir string) bool {
	text, err := readAdminRecordFile(adminDir, "locked")
	if err != nil {
		return false
	}
	if text == "initializing" {
		return true
	}
	if hasIndex(adminDir) {
		return false
	}
	locked, lerr := os.Lstat(filepath.Join(adminDir, "locked"))
	named, nerr := os.Lstat(filepath.Join(adminDir, "gitdir"))
	return lerr == nil && nerr == nil && !locked.ModTime().After(named.ModTime())
}

// staleRecordKeepsWorkError is adminRecordKeepsWorkError for the record of the
// worktree at path, whose folder is gone. What the record of an unfinished one keeps of
// its submodules is git's own work, except for what somebody added: a change staged in
// an index, or a commit that no remote has. err is a mark that cannot be read now.
func staleRecordKeepsWorkError(ctx context.Context, adminDir, path string) (why, err error) {
	var mark worktreeMark
	wt, ok := worktreePathOfRecord(path)
	if ok {
		if mark, ok = readWorktreeMark(wt, makingMarkSuffix); mark.unreadable != nil {
			return nil, fmt.Errorf("whether the worktree at %s was ever finished cannot be read now, so git's record of it was left alone: %w", path, mark.unreadable)
		}
	}
	if !ok {
		return adminRecordKeepsWorkError(ctx, adminDir), nil
	}
	if why := adminRecordOperationStateError(adminDir); why != nil {
		return why, nil
	}
	if recordIsGoing(adminDir) {
		if why := adminRecordSubmoduleReposError(adminDir); why != nil {
			return why, nil
		}
		if why, err := refsInRest(ctx, adminDir, mark.Commit); why != nil || err != nil {
			return why, err
		}
		staged, err := stagedInRest(ctx, adminDir, mark)
		switch {
		case wtGitTimedOut(err):
			return nil, err
		case err != nil:
			return fmt.Errorf("whether its index keeps staged changes cannot be read (%v)", err), nil
		case staged.what != "":
			return fmt.Errorf("it holds %s, which may be found nowhere else", staged.text()), nil
		}
		return nil, nil
	}
	if why, err := unfinishedRecordRefsError(ctx, adminDir); why != nil || err != nil {
		return why, err
	}
	if hasIndex(adminDir) {
		if why := recordSubmoduleWorkError(ctx, adminDir); why != nil {
			return why, nil
		}
	}
	return adminRecordDetachedCommitError(ctx, adminDir), nil
}

// unfinishedRecordRefsError is adminRecordWorktreeRefsError for the record of an
// unfinished worktree. Where refs are kept in reftable, git makes the tables with every
// worktree, and a file where the folder refs/heads would be. Neither is anybody's: what
// counts is a ref in the tables, other than HEAD. err is a read that ran out of time.
func unfinishedRecordRefsError(ctx context.Context, adminDir string) (why, err error) {
	if adminRecordRefTableError(adminDir) == nil {
		return adminRecordWorktreeRefsError(adminDir), nil
	}
	refs, err := refTableRefs(ctx, adminDir, setAsideTableRefs...)
	if wtGitTimedOut(err) {
		return nil, err
	}
	if err != nil {
		return fmt.Errorf("which refs of its own it keeps in reftable cannot be read (%v)", err), nil
	}
	for _, ref := range refs {
		if ref.name != "HEAD" {
			return fmt.Errorf("it keeps %s, a ref of its own, in reftable, which may name a commit found nowhere else", ref.name), nil
		}
	}
	return nil, nil
}

// recordSubmoduleWorkError says what the record of an unfinished worktree, whose folder
// is gone, still holds of somebody's in an index or in a submodule's repository.
func recordSubmoduleWorkError(ctx context.Context, adminDir string) error {
	if why := adminRecordStagedChangesError(ctx, adminDir); why != nil {
		return why
	}
	submodules, _, err := findSubmoduleGitDirs(adminDir)
	for _, sub := range submodules {
		if why := adminRecordStagedChangesError(ctx, sub.Dir); why != nil {
			return fmt.Errorf("in its submodule %s, %w", sub.Name, why)
		}
	}
	var made, commit string
	if err == nil {
		made, err = firstReflogCommit(ctx, adminDir)
	}
	if err == nil {
		commit, err = submoduleCommitNowhereElse(ctx, adminDir, adminDir, made)
	}
	if err != nil {
		return fmt.Errorf("whether its submodules hold commits found nowhere else cannot be read (%v)", err)
	}
	if commit != "" {
		return errors.New(commit)
	}
	return nil
}

// gitWorks says why something may still be making the folder, or "". A mark that cannot
// be read now says nothing else either.
func (u *unfinishedWorktree) gitWorks() string {
	if u.mark != nil {
		if u.mark.unreadable != nil {
			return fmt.Sprintf("whether it was ever finished cannot be read now (%v)", u.mark.unreadable)
		}
		if u.mark.gitMayRun() {
			return fmt.Sprintf("the git that makes it has been at it for %s", sinceForPeople(u.mark.GitSince))
		}
		if !u.mark.GitStarting || u.adminDir == "" {
			return ""
		}
	}
	if _, err := os.Lstat(filepath.Join(u.adminDir, "index.lock")); err != nil {
		return ""
	}
	if quiet := time.Since(u.lastWrite()); quiet < worktreeQuietAfter {
		return fmt.Sprintf("a checkout of it that this app does not know wrote a file %s ago", max(quiet, 0).Round(time.Second))
	}
	return ""
}

// sinceForPeople is the time since then, and 0 when the clock was set back meanwhile.
func sinceForPeople(then time.Time) time.Duration {
	return max(time.Since(then), 0).Round(time.Second)
}

// lastWrite is when something was last written in the folder.
func (u *unfinishedWorktree) lastWrite() time.Time {
	var last time.Time
	for _, root := range []string{u.adminDir, u.wt.Abs} {
		_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if info, ierr := d.Info(); ierr == nil && info.ModTime().After(last) {
				last = info.ModTime()
			}
			return nil
		})
	}
	return last
}

// untrackedEntry is how `git status` starts the entry of a file it does not track.
const untrackedEntry = "?? "

// unfinishedFinding is what in an unfinished folder is somebody's.
type unfinishedFinding struct {
	// what is "" when nothing is.
	what string
	// entries are the files in question, when what is about files, each as
	// `git status` lists it: two letters, a space and the path.
	entries []string
	// keptReason and keptCode are a removal's answer to what no later check of a
	// removal sees.
	keptReason, keptCode string
}

func (f unfinishedFinding) text() string {
	if len(f.entries) == 0 {
		return f.what
	}
	var sample []string
	for _, e := range f.entries[:min(len(f.entries), wtMaxDirtySample)] {
		sample = append(sample, e[len(untrackedEntry):])
	}
	if len(f.entries) > wtMaxDirtySample {
		sample = append(sample, "...")
	}
	return fmt.Sprintf("%s (%d): %s", f.what, len(f.entries), strings.Join(sample, ", "))
}

// holds looks for anything in the folder that is not git's or this app's. Where git was
// still writing, which a repository without an index says, a file of the commit that is
// cut short or differs is git's own. Anywhere else, and in a folder without a mark, each
// file must be exactly the commit's. The files that the mark names are ours, for as long
// as they hold what was copied. It writes nothing into the folder or its record.
func (u *unfinishedWorktree) holds(ctx context.Context) (unfinishedFinding, error) {
	if u.unread != nil {
		return unfinishedFinding{}, u.unread
	}
	if why := u.pointerFinding(); why != "" {
		return unfinishedFinding{what: why}, nil
	}
	if u.mark != nil && u.mark.Restoring != "" {
		next := "which an ensure that asks for that work goes on with"
		if !hasIndex(u.adminDir) { // see goOnRestoring
			next = "which cannot be finished any more, because git's record of this folder is damaged. Once the folder is discarded, the next run puts the saved work into a new one"
		}
		return unfinishedFinding{
			what:       fmt.Sprintf("saved work that was being put back into it (commit %s), %s", shortCommit(u.mark.Restoring), next),
			keptReason: keptReasonUncommittedWork, keptCode: keptCodeOperationInProgress,
		}, nil
	}
	if u.adminDir == "" || u.mark != nil && recordIsGoing(u.adminDir) {
		return u.holdsWithoutRecord(ctx)
	}
	why := adminRecordOperationStateError(u.adminDir)
	if why == nil && u.mark == nil {
		why = adminRecordSubmoduleReposError(u.adminDir)
	}
	if why == nil {
		var err error
		if why, err = unfinishedRecordRefsError(ctx, u.adminDir); err != nil {
			return unfinishedFinding{}, err
		}
	}
	if why != nil {
		return unfinishedFinding{what: "in git's record of it: " + why.Error()}, nil
	}
	head, err := commitOf(ctx, u.adminDir, u.wt.Abs, "HEAD")
	if err != nil {
		return unfinishedFinding{}, err
	}
	if head == "" {
		return u.holdsWithoutRecord(ctx)
	}
	made, err := firstReflogCommit(ctx, u.adminDir)
	if err != nil {
		return unfinishedFinding{}, err
	}
	if made == "" && u.mark != nil {
		made = u.mark.Commit
	}
	if head != made {
		made = ""
		out, err := wtGitRead(ctx, u.adminDir, "--git-dir="+u.adminDir, "rev-list", "-n", "1", head, "--not", "--remotes")
		if err != nil {
			return unfinishedFinding{}, err
		}
		if out != "" {
			return unfinishedFinding{what: "a commit that was made in it, " + shortCommit(head)}, nil
		}
	}
	if what, err := submoduleCommitNowhereElse(ctx, u.adminDir, u.wt.Abs, made); err != nil || what != "" {
		return unfinishedFinding{what: what}, err
	}
	return u.filesNotOf(ctx, u.adminDir, head)
}

// holdsWithoutRecord is holds for a folder that git has no record of, or only a part of
// one (recordIsGoing). The mark still says what git was putting there.
func (u *unfinishedWorktree) holdsWithoutRecord(ctx context.Context) (unfinishedFinding, error) {
	record := cmp.Or(u.adminDir, u.rest)
	if record != "" {
		why := adminRecordOperationStateError(record)
		if why == nil {
			why = adminRecordSubmoduleReposError(record)
		}
		if why == nil {
			made := ""
			if u.mark != nil {
				made = u.mark.Commit
			}
			var err error
			if why, err = refsInRest(ctx, record, made); err != nil {
				return unfinishedFinding{}, err
			}
		}
		if why != nil {
			return unfinishedFinding{what: "in what is left of git's record of it: " + why.Error()}, nil
		}
		if u.mark != nil {
			if staged, err := stagedInRest(ctx, record, *u.mark); err != nil || staged.what != "" {
				return staged, err
			}
		}
	}
	finding, err := filesOtherThanGit(u.wt.Root, u.wt.Abs)
	if err != nil || u.mark == nil || finding.what == "" && !hasIndex(record) {
		return finding, err // with an index, somebody deleted what is not there
	}
	rev, common := cmp.Or(u.mark.Commit, u.mark.At), u.commonDir()
	if common == "" || !isGitName(rev) {
		return finding, nil
	}
	commit, err := commitOf(ctx, common, u.wt.Abs, rev)
	if err != nil || commit == "" {
		return finding, err
	}
	return u.filesNotOf(ctx, common, commit)
}

// refsInRest is unfinishedRecordRefsError, and adminRecordDetachedCommitError, for a record
// that git cannot read any more. made is the commit that git itself put there. err is a
// check that ran out of time.
func refsInRest(ctx context.Context, adminDir, made string) (why, err error) {
	if why := adminRecordWorktreeRefsError(adminDir); why != nil {
		return why, nil
	}
	record, err := openAdminRecord(adminDir)
	if err != nil {
		return fmt.Errorf("it cannot be read (%v)", err), nil
	}
	defer record.Close()
	tables, err := refTablesOf(record)
	if err != nil {
		return fmt.Errorf("which refs of its own it keeps in reftable cannot be read (%v)", err), nil
	}
	for _, table := range tables {
		for _, name := range setAsideTableRefs {
			if bytes.Contains(table, []byte(name)) {
				return fmt.Errorf("it keeps %s, a ref of its own, in reftable, which may name a commit found nowhere else", name), nil
			}
		}
	}
	heads, err := headsInRest(record, tables)
	if err != nil {
		return fmt.Errorf("whether its HEAD was detached at an unsaved commit cannot be read (%v)", err), nil
	}
	common := adminRecordBase(adminDir)
	for _, head := range heads {
		if head == made {
			continue
		}
		out, err := wtGitRead(ctx, common, "--git-dir="+common, "rev-list", "--ignore-missing",
			"--max-count=1", head, "--not", "--branches", "--remotes", "--tags")
		if wtGitTimedOut(err) {
			return nil, err
		}
		if err != nil {
			return fmt.Errorf("whether %s, where its HEAD was detached, is saved on any branch cannot be read (%v)", head, err), nil
		}
		if out != "" {
			return fmt.Errorf("its HEAD was detached at %s, a commit no branch, remote or tag holds", head), nil
		}
	}
	return nil, nil
}

// refTablesOf is what the files of a record's reftable hold, none where its refs are files.
func refTablesOf(record *strictDir) (held [][]byte, err error) {
	tables, err := record.dir("reftable")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer tables.Close()
	entries, err := tables.list()
	for _, e := range entries {
		var table []byte
		if table, _, err = tables.readRegular(e.name, setAsideLimit); err != nil {
			break
		}
		held = append(held, table)
	}
	return held, err
}

// headsInRest are the commits at which the HEAD of a record is, or was, detached. Where the
// HEAD file is gone, its log has the last one. A table has a ref's name as it is, or, where
// the one before begins alike, the rest of it: none of a record's does as HEAD.
func headsInRest(record *strictDir, tables [][]byte) (heads []string, err error) {
	text := func(name string) string {
		raw, rerr := record.readFileBelow(name, setAsideLimit)
		if rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			err = cmp.Or(err, rerr)
		}
		return strings.TrimSpace(strings.Trim(string(raw), "\x00"))
	}
	switch head := text("HEAD"); {
	case gitShaPattern.MatchString(head):
		heads = []string{head}
	case head == "":
		// Its lines: "<before> <after> <who> ...".
		for _, line := range slices.Backward(nonEmptyLines(text("logs/HEAD"))) {
			if fields := strings.Fields(line); len(fields) > 1 && gitShaPattern.MatchString(fields[1]) {
				heads = []string{fields[1]}
				break
			}
		}
	case !strings.HasPrefix(head, "ref:"):
		err = cmp.Or(err, errors.New("its HEAD file is damaged"))
	}
	for _, table := range tables {
		size := 20
		if len(table) > 28 && string(table[24:28]) == "s256" {
			size = 32
		}
		// Before a name stand its length, times 8, and 1 when a commit follows; between the
		// two is a number, whose bytes but the last are 0x80 or more.
		for _, after := range bytes.Split(table, []byte("!HEAD"))[1:] {
			number := slices.IndexFunc(after, func(b byte) bool { return b < 0x80 })
			if commit := after[number+1:]; number >= 0 && len(commit) >= size {
				heads = append(heads, hex.EncodeToString(commit[:size]))
			}
		}
	}
	return heads, err
}

// stagedInRest is the finding of an index that is still there when git cannot read its
// record any more. git writes the index at the end of the checkout, with what the commit
// has. Anything else in it was staged by somebody, and may be in no file by now.
func stagedInRest(ctx context.Context, record string, mark worktreeMark) (unfinishedFinding, error) {
	if !hasIndex(record) {
		return unfinishedFinding{}, nil
	}
	common, rev, commit := adminRecordBase(record), cmp.Or(mark.Commit, mark.At), ""
	if isGitName(rev) {
		var err error
		if commit, err = commitOf(ctx, common, record, rev); err != nil {
			return unfinishedFinding{}, err
		}
	}
	if commit == "" {
		return unfinishedFinding{what: "an index that cannot be compared with the commit it was made from"}, nil
	}
	changed, err := lookGit(ctx, common, record, []string{"GIT_INDEX_FILE=" + filepath.Join(record, "index")},
		"diff-index", "--cached", "--name-status", "-z", "--no-renames", "--ignore-submodules=none", commit, "--")
	if err != nil || len(changed) == 0 {
		return unfinishedFinding{}, err
	}
	finding := unfinishedFinding{what: "what was staged in it"}
	for entry := range slices.Chunk(changed, 2) {
		finding.entries = append(finding.entries, strings.Join(entry, "  "))
	}
	return finding, nil
}

// filesNotOf is the finding of the files in the folder that are not commit's. gitDir is
// its record, or, for a folder without a whole one, the repository it was made from.
func (u *unfinishedWorktree) filesNotOf(ctx context.Context, gitDir, commit string) (unfinishedFinding, error) {
	scratch, err := snapshotTempDir(u.wt)
	if err != nil {
		return unfinishedFinding{}, err
	}
	defer func() { _, _ = linkSafeRemoveAll(scratch) }()
	ended := hasIndex(cmp.Or(u.adminDir, u.rest))
	look := unfinishedLook{root: u.wt.Root, scratch: scratch, modules: filepath.Join(u.adminDir, "modules"), exact: u.mark == nil}
	if gitDir != u.adminDir {
		look.elsewhere, look.ended = gitDir, ended
	}
	entries, err := look.foreign(ctx, gitDir, u.wt.Abs, commit, "", 0)
	if unopened := (*unopenedFolderError)(nil); errors.As(err, &unopened) {
		return unfinishedFinding{what: unopened.Error(), keptReason: keptReasonStateUnreadable}, nil
	}
	if err != nil {
		return unfinishedFinding{}, err
	}
	entries = slices.DeleteFunc(entries, u.isOurs)
	if len(entries) > 0 {
		what := "files that neither git nor this app put there"
		if u.mark == nil {
			what = "files that are not exactly the commit's"
		} else if ended {
			what = "files that were added, changed or deleted after git had checked it out"
		}
		return unfinishedFinding{what: what, entries: entries}, nil
	}
	nested, err := wtNestedWork(ctx, u.wt.Abs, gitDir)
	if nested != "" && err == nil {
		return unfinishedFinding{what: "work of its own: " + nested, keptReason: keptReasonUncommittedWork, keptCode: keptCodeNestedRepository}, nil
	}
	return unfinishedFinding{}, err
}

// isOurs reports whether entry is a file that this app put there and nobody changed
// since. One without a digest was perhaps only half copied, so it is ours too.
func (u *unfinishedWorktree) isOurs(entry string) bool {
	path, untracked := strings.CutPrefix(entry, untrackedEntry)
	if u.mark == nil || !untracked {
		return false
	}
	i := slices.IndexFunc(u.mark.Files, func(f string) bool { return pathIdentityKey(f) == pathIdentityKey(path) })
	if i < 0 {
		return false
	}
	digest := u.mark.Digests[u.mark.Files[i]]
	return digest == "" || digest == sumInWorktree(u.wt, path)
}

// submoduleCommitNowhereElse names a commit, a stash included, that only a submodule's
// repository in adminDir holds, or "". It is a removal's proof
// (submoduleUnpublishedCommit) with other pins: made is the commit that the worktree was
// made at, and what that records for a submodule came from its remote when the making
// fetched it, also when only a tag there reaches it. "" when HEAD has moved since. files
// is a folder that exists, for a git that would else enter the one that the submodule's
// settings name.
func submoduleCommitNowhereElse(ctx context.Context, adminDir, files, made string) (string, error) {
	submodules, overflow, err := findSubmoduleGitDirs(adminDir)
	if err == nil && overflow {
		err = fmt.Errorf("more than %d submodules, or nested too deep", maxSubmoduleGitDirs)
	}
	if err != nil {
		return "", err
	}
	parents := map[string]string{}
	for _, sub := range submodules {
		parents[sub.Dir] = sub.ParentDir
	}
	var pinsOf func(dir string) ([]string, error)
	pinsOf = func(dir string) (pins []string, err error) {
		parent, nested := parents[dir]
		if !nested {
			return []string{made}, nil
		}
		commits, err := pinsOf(parent)
		for _, commit := range commits {
			tree, terr := lookGit(ctx, cmp.Or(parent, adminDir), files, nil, "ls-tree", "-r", "-z", commit)
			if terr != nil {
				return nil, terr
			}
			for _, e := range tree {
				link, _, _ := strings.Cut(strings.TrimPrefix(e, "160000 commit "), "\t")
				if len(link) == len(e) || !gitShaPattern.MatchString(link) {
					continue
				}
				has, herr := commitOf(ctx, dir, files, link)
				if herr != nil {
					return nil, herr
				}
				if has != "" {
					pins = append(pins, link)
				}
			}
		}
		return pins, err
	}
	for _, sub := range submodules {
		commit, err := submoduleUnpublishedCommitIn(ctx, sub.Dir, files)
		if err == nil && commit != "" && made != "" {
			var pins []string
			if pins, err = pinsOf(sub.Dir); err == nil && len(pins) > 0 {
				commit, err = submoduleUnpublishedCommitIn(ctx, sub.Dir, files, pins...)
			}
		}
		if err != nil || commit != "" {
			return fmt.Sprintf("a commit or a stash in its submodule %s that no remote of it has (%s)", sub.Name, shortCommit(commit)), err
		}
	}
	return "", nil
}

// pointerFinding says what the folder's `.git` is when it is not the pointer to its
// record, or one that git had not finished writing.
func (u *unfinishedWorktree) pointerFinding() string {
	pointer := filepath.Join(u.wt.Abs, ".git")
	info, err := os.Lstat(pointer)
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil || !info.Mode().IsRegular() || isWorktreeLink(info, pointer) {
		return "a .git that is not a worktree's"
	}
	gitDir, _, ok := resolveGitDirs(u.wt.Abs)
	if !ok || u.adminDir != "" && sameFolder(gitDir, u.adminDir) || u.adminDir == "" && u.isRecordPlace(gitDir) {
		return ""
	}
	return "a .git that belongs to another repository"
}

// filesOtherThanGit is the finding of a folder of which git has checked nothing out
// yet: everything in it but its `.git`.
func filesOtherThanGit(root, dir string) (unfinishedFinding, error) {
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return unfinishedFinding{}, err
	}
	folder, err := openStrictBelow(root, rel)
	if err != nil {
		return unfinishedFinding{}, err
	}
	defer folder.Close()
	entries, err := folder.list()
	if err != nil {
		return unfinishedFinding{}, err
	}
	var found []string
	for _, e := range entries {
		if e.name != ".git" {
			found = append(found, untrackedEntry+e.name)
		}
	}
	if len(found) == 0 {
		return unfinishedFinding{}, nil
	}
	return unfinishedFinding{what: "files in a folder that git has not checked out", entries: found}, nil
}

// commitOf is the commit rev names in the repository at gitDir, "" when git says that it
// names none, as HEAD does until git has set it. Any other failure is an error, never an
// answer. workTree is where its files are now: a submodule's own core.worktree names the
// place before a move into the trash, and git ends when it cannot enter that.
func commitOf(ctx context.Context, gitDir, workTree, rev string) (string, error) {
	if _, err := os.Lstat(filepath.Join(gitDir, "HEAD")); errors.Is(err, fs.ErrNotExist) {
		return "", nil // git had not got that far
	}
	out, err := wtGitRead(ctx, gitDir, "--git-dir="+gitDir, "--work-tree="+workTree, "rev-parse", "--verify", "-q", rev+"^{commit}")
	var ge *wtGitError
	if gitConfigKeyAbsent(err) && errors.As(err, &ge) && out == "" && strings.TrimSpace(ge.Stderr) == "" {
		return "", nil
	}
	return out, err
}

// firstReflogCommit is the commit a worktree was made at: the first its HEAD had. "" when
// that is not known. An error is a read that ran out of time.
func firstReflogCommit(ctx context.Context, adminDir string) (string, error) {
	if adminRecordRefTableError(adminDir) != nil {
		// The log is in the tables too. git lists its last entry first.
		out, err := wtGitRead(ctx, adminDir, "--git-dir="+adminDir, "rev-list", "--walk-reflogs", "HEAD", "--")
		if log := nonEmptyLines(out); err == nil && len(log) > 0 {
			return log[len(log)-1], nil
		}
		return "", wtTimeoutOnly(err)
	}
	// "<before> <after> <who> ...".
	if fields := strings.Fields(firstReflogLine(adminDir)); len(fields) > 1 && gitShaPattern.MatchString(fields[1]) {
		return fields[1], nil
	}
	return "", nil
}

// firstReflogLine is the first line of the log that a worktree's HEAD has in its admin
// record, or "".
func firstReflogLine(adminDir string) string {
	record, err := openAdminRecord(adminDir)
	if err != nil {
		return ""
	}
	defer record.Close()
	logs, err := record.dir("logs")
	if err != nil {
		return ""
	}
	defer logs.Close()
	file, _, err := logs.openFile("HEAD")
	if err != nil {
		return ""
	}
	defer file.Close()
	start, _ := io.ReadAll(io.LimitReader(file, gitPointerLimit))
	line, _, _ := strings.Cut(string(start), "\n")
	return line
}

// unopenedFolderError is a folder that git could not open. git leaves it out with a
// warning and exits 0, so what is in there is not known.
type unopenedFolderError struct{ folder string }

func (e *unopenedFolderError) Error() string {
	return fmt.Sprintf("a folder that git cannot open, so what is in it is not known: %s", e.folder)
}

// lookGit runs a git that reads the repository at gitDir with its files at workTree, and
// splits what it prints at each NUL. LC_ALL=C, because one of its warnings is read.
func lookGit(ctx context.Context, gitDir, workTree string, env []string, args ...string) ([]string, error) {
	out, errOut, err := wtRunGitFull(ctx, workTree, worktreeWorkLimit, slices.Concat(wtReadOnlyGitEnv, []string{"LC_ALL=C"}, env), "",
		append([]string{"--git-dir=" + gitDir, "--work-tree=" + workTree}, args...)...)
	if _, warned, found := strings.Cut(errOut, "could not open directory '"); err == nil && found {
		folder, _, _ := strings.Cut(warned, "':")
		err = &unopenedFolderError{folder}
	}
	return splitNul(out), err
}

// unfinishedLook compares a folder with a commit: through the index of its repository,
// or, where a checkout had not written that yet, through one of its own in a scratch
// folder.
type unfinishedLook struct {
	root    string
	scratch string
	modules string
	// elsewhere is a repository whose own files are in another folder, so its index says
	// nothing of this one. ended says instead that git had finished the checkout here, and
	// has deleted no file of it: that it does once the whole record is gone.
	elsewhere string
	ended     bool
	// exact: also without an index, a file that differs from the commit's is listed.
	exact bool
	n     int
}

// foreign lists what in workTree is not commit's, as entries of `git status`, and
// goes on into the submodules that are checked out there. at is where workTree is in
// the worktree, "" or ending in a slash.
func (l *unfinishedLook) foreign(ctx context.Context, gitDir, workTree, commit, at string, depth int) ([]string, error) {
	var env []string
	git := func(args ...string) ([]string, error) {
		out, err := lookGit(ctx, gitDir, workTree, env, args...)
		if unopened := (*unopenedFolderError)(nil); errors.As(err, &unopened) {
			unopened.folder = at + unopened.folder
		}
		return out, err
	}
	ended := gitDir != l.elsewhere && hasIndex(gitDir)
	if !ended {
		l.n++
		env = []string{"GIT_INDEX_FILE=" + filepath.Join(l.scratch, fmt.Sprintf("index-%d", l.n))}
		if _, err := git("read-tree", commit); err != nil {
			return nil, err
		}
	}
	var found []string
	others, err := git("ls-files", "-z", "--others")
	if err != nil {
		return nil, err
	}
	for _, p := range others {
		found = append(found, untrackedEntry+at+p)
	}
	// git looks into no folder that the commit has for a submodule.
	tracked, err := git("ls-files", "-z", "--stage", "-v")
	if err != nil {
		return nil, err
	}
	notCheckedOut, hidden := map[string]bool{}, false
	for _, e := range tracked {
		tag, rest, _ := strings.Cut(e, " ")
		mode, rest, _ := strings.Cut(rest, " ")
		// Somebody told git to overlook changes of it.
		hidden = hidden || tag == "S" || tag != strings.ToUpper(tag)
		pin, _, _ := strings.Cut(rest, " ")
		_, path, _ := strings.Cut(rest, "\t")
		if mode != "160000" {
			continue
		}
		dir := filepath.Join(workTree, filepath.FromSlash(path))
		if subGitDir, _, ok := resolveGitDirs(dir); !ok || !hasIndex(subGitDir) {
			notCheckedOut[path] = true
		}
		inside, err := l.inSubmodule(ctx, dir, pin, at+path+"/", depth+1)
		if err != nil {
			return nil, err
		}
		found = append(found, inside...)
	}
	finished := ended || gitDir == l.elsewhere && l.ended
	if !finished && !l.exact {
		return found, nil
	}
	if ended && hidden {
		l.n++
		index := filepath.Join(l.scratch, fmt.Sprintf("index-%d", l.n))
		err := copyIndexKeepingTime(filepath.Join(gitDir, "index"), index)
		if err == nil {
			_, err = showHiddenEdits(ctx, workTree, index, "GIT_DIR="+gitDir, "GIT_WORK_TREE="+workTree)
		}
		if err != nil {
			return nil, fmt.Errorf("looking at the files whose changes git was told to overlook: %w", err)
		}
		env = []string{"GIT_INDEX_FILE=" + index}
	}
	// `dirty`: a submodule's own files are looked at above, and at another commit it is
	// listed here. Until its checkout ended, that is git's own doing.
	changed, err := git("status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=no", "--ignore-submodules=dirty")
	if err != nil {
		return nil, err
	}
	for _, e := range changed {
		if len(e) > 3 && gitDir == l.elsewhere {
			// The first letter compares the commit with that other folder's HEAD.
			if e = " " + e[1:]; e[1] == ' ' {
				continue
			}
		}
		if len(e) > 3 && !notCheckedOut[e[3:]] && (finished || !strings.HasPrefix(e, " D ")) {
			found = append(found, e[:3]+at+e[3:])
		}
	}
	return found, nil
}

// inSubmodule is foreign for the folder of a submodule that the commit has at pin.
func (l *unfinishedLook) inSubmodule(ctx context.Context, dir, pin, at string, depth int) ([]string, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	gitDir, _, ok := resolveGitDirs(dir)
	switch {
	case !info.IsDir() || isWorktreeLink(info, dir):
		return []string{untrackedEntry + strings.TrimSuffix(at, "/")}, nil
	case ok && (!isPathWithin(l.modules, resolvedUnder(l.modules, gitDir)) || depth > maxSubmoduleNesting):
		return []string{untrackedEntry + at}, nil
	case ok && hasIndex(gitDir):
		return l.foreign(ctx, gitDir, dir, pin, at, depth)
	case ok:
		if has, err := commitOf(ctx, gitDir, dir, pin); err != nil {
			return nil, err
		} else if has != "" {
			return l.foreign(ctx, gitDir, dir, pin, at, depth)
		}
	}
	// Nothing of it is checked out yet.
	files, err := filesOtherThanGit(l.root, dir)
	for i, e := range files.entries {
		files.entries[i] = e[:3] + at + e[3:]
	}
	return files.entries, err
}

// resolvedUnder is p as it is spelled under base, or p.
func resolvedUnder(base, p string) string {
	if inside, ok := pathInside(base, p); ok {
		return inside
	}
	return p
}

// ─── what becomes of it ─────────────────────────────────────────────────────

// clearUnfinished looks at the folder that stands at the turn's worktree before an
// ensure reuses it. cleared is true when it was an unfinished worktree with nothing
// of anybody's in it: it is in the trash, and the worktree is to be made. git that
// an earlier run of this app left at work there is waited for, or ended. One whose
// restore of the saved work that req asks for was cut off becomes the turn's own making.
// When req asks for that by its time, it names the work afterwards.
func (t *worktreeTurn) clearUnfinished(ctx context.Context, mainRepo string, req *worktreeEnsureRequest, res *worktreeEnsureResult) (cleared bool, err error) {
	if err := t.waitForLeftReset(ctx); err != nil {
		return false, err
	}
	u, unfinished := unfinishedWorktreeAt(mainRepo, t.wt)
	if !unfinished {
		if u.adminDir != "" && leftoverAddLock(u.adminDir) {
			res.Notes = append(res.Notes, "git's record of this worktree still has the lock that git takes while it adds one; somebody has worked in it since, so it is used as it is")
		}
		return false, nil
	}
	ctx, err = t.work(ctx, "looking at what a making that was cut off left")
	if err != nil {
		return false, err
	}
	if u.mark != nil && u.mark.Git != nil && u.mark.gitMayRun() {
		endRecordedProcess(*u.mark.Git, wtGitWaitDelay*5)
	}
	if why := u.gitWorks(); why != "" {
		return false, policyRefusal(ruleStillInProgress, why+"; ensure it again in a moment")
	}
	goesOn, err := t.goOnRestoring(ctx, u, req)
	if err != nil {
		return false, err
	}
	if goesOn {
		res.Notes = append(res.Notes, "an earlier making of this worktree was cut off while its saved work was being put back, so it was finished")
		return false, nil
	}
	// It may have been taking its failure away when it was ended, so this looks again.
	if err := takeUnfinishedAway(ctx, mainRepo, t.wt); err != nil {
		return false, err
	}
	res.Notes = append(res.Notes, "an earlier making of this worktree was cut off and nothing in it was anybody's, so it was made again from the start")
	return true, nil
}

// goOnRestoring makes the making that u is left of the turn's own, when it was cut off
// while the saved work that req names, or looks for, was being put back.
func (t *worktreeTurn) goOnRestoring(ctx context.Context, u *unfinishedWorktree, req *worktreeEnsureRequest) (bool, error) {
	if u.mark == nil || u.mark.Restoring == "" || !hasIndex(u.adminDir) || u.pointerFinding() != "" {
		return false, nil
	}
	if req.RestoreSnapshotSince != nil {
		found, err := lookForSnapshotSince(ctx, u.mainRepo, t.wt, *req.RestoreSnapshotSince)
		if err != nil || found == nil || found.commit != u.mark.Restoring {
			return false, err
		}
		req.RestoreSnapshotRef, req.RestoreSnapshotCommit = found.ref, found.commit
	}
	if req.RestoreSnapshotRef == "" {
		return false, nil
	}
	commit, _, err := readRestoreRef(ctx, u.mainRepo, req.RestoreSnapshotRef)
	if err != nil {
		return false, restoreReadFailure(t.wt, "the snapshot could not be read", err)
	}
	if commit != u.mark.Restoring || req.RestoreSnapshotCommit != "" && req.RestoreSnapshotCommit != commit {
		return false, nil
	}
	if u.mark.Git != nil || u.mark.GitStarting {
		// That git was this app's and is gone, and its lock on the index would stay.
		if err := removeOneWithin(adminRecordBase(u.adminDir), filepath.Join(u.adminDir, "index.lock")); err != nil {
			return false, fmt.Errorf("the lock that a git which was stopped left on the index of %s could not be removed: %w", t.wt.Abs, err)
		}
	}
	mark := *u.mark
	mark.Git, mark.GitStarting, mark.GitSince, mark.GitBoot = nil, false, time.Time{}, osBootStamp{}
	t.making = &worktreeMaking{mainRepo: u.mainRepo, mark: mark, resumed: true}
	return true, nil
}

// waitForLeftReset waits for a git that an earlier run of this app left resetting
// the branch of the turn's worktree, and ends one that has had its time. The mark goes
// once the folder is clean. Until then the reset was cut off, and every ensure says so.
func (t *worktreeTurn) waitForLeftReset(ctx context.Context) error {
	for {
		mark, marked := readWorktreeMark(t.wt, resetMarkSuffix)
		if !marked {
			return nil
		}
		if mark.unreadable != nil {
			return policyRefusal(ruleStillInProgress, fmt.Sprintf(
				"whether a reset of its branch still runs cannot be read now (%v); ensure it again in a moment", mark.unreadable))
		}
		mark.endOverdueGit()
		if !mark.gitMayRun() {
			if err := t.cutOffResetError(ctx, mark.Reset); err != nil {
				return err
			}
			if err := removeWorktreeMark(t.wt, resetMarkSuffix, worktreeMarkPatience); err != nil {
				logLocalOnly("[worktree-ensure] the note of a git that worked on %s could not be removed: %v", t.wt.Abs, err)
			}
			return nil
		}
		t.does(fmt.Sprintf("waiting for a reset of its branch that this app began %s ago, before it was restarted", sinceForPeople(mark.Since)))
		select {
		case <-ctx.Done():
			return t.stillInProgress()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// cutOffResetError is the refusal of a worktree that a reset of this app left unclean,
// because the app or the computer stopped with it. The tree was clean before. But what
// git had half written cannot be told from what somebody wrote since, so the reset is
// not finished here. Submodules do not count: a later reset brings those along
// (finishEarlierReset).
func (t *worktreeTurn) cutOffResetError(ctx context.Context, reset *worktreeResetNote) error {
	if reset == nil {
		return nil
	}
	out, err := wtGitReadRaw(ctx, t.wt.Abs, "status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=all", "--ignore-submodules=all")
	if err != nil {
		return fmt.Errorf("a reset of this worktree's branch was cut off, and what it left could not be read: %w", err)
	}
	entries := splitNul(out)
	if len(entries) == 0 {
		return nil
	}
	files := unfinishedFinding{what: "these files differ", entries: entries}
	remedy := "run git reset --hard in the folder, and delete the new files that are left"
	if adminDir, _, ok := resolveGitDirs(t.wt.Abs); ok {
		if _, err := os.Lstat(filepath.Join(adminDir, "index.lock")); err == nil {
			remedy = fmt.Sprintf("delete %s, which that git left, then %s", filepath.Join(adminDir, "index.lock"), remedy)
		}
	}
	return policyRefusal(ruleResetIncomplete, fmt.Sprintf(
		"this app was moving the branch from %s to %s (%s) when the app or the computer stopped, and %s. "+
			"They can be that reset's own, half written, or somebody's since, so nothing was changed. About the old commit: %s. "+
			"Save what is wanted of the files, %s, and ensure it again",
		reset.From, reset.To, reset.Target, files.text(), reset.OldTip, remedy))
}

// makeRoom takes the unfinished folder away, unless something in it is somebody's,
// which is refused with incomplete_keeps_work, or something is using it. The caller
// has the folder's turn, and holds its feature folder.
func (u *unfinishedWorktree) makeRoom(ctx context.Context) error {
	if u.mark != nil && u.mark.unreadable != nil {
		return fmt.Errorf("the worktree %s was left as it is: %s", u.wt.Abs, u.gitWorks())
	}
	var err error
	if u.proved, err = worktreeIdentity(u.wt); err != nil {
		return fmt.Errorf("the worktree %s was never finished, and its folder could not be opened: %w", u.wt.Abs, err)
	}
	finding, err := u.holds(ctx)
	if err != nil {
		return fmt.Errorf("the worktree %s was never finished, and what is in it could not be read: %w", u.wt.Abs, err)
	}
	if finding.what != "" {
		return policyRefusal(ruleIncompleteKeepsWork, fmt.Sprintf(
			"this worktree was never finished, and it holds %s. Nothing was changed: save what is wanted, remove the folder, and ensure it again",
			finding.text()))
	}
	release, _, free := fenceFeatureFolder(u.wt.Abs)
	if !free {
		return fmt.Errorf("the worktree %s was never finished, and a command or a session is running in it; ensure it again once that has ended", u.wt.Abs)
	}
	defer release()
	forms, _ := workDirFormsOf(u.wt.Abs)
	hits, err := processCwdsWithinFn(ctx, forms.list())
	for until := time.Now().Add(worktreeLastMoments); err == nil && len(hits) > 0 && time.Now().Before(until); {
		time.Sleep(50 * time.Millisecond)
		hits, err = processCwdsWithinFn(ctx, forms.list())
	}
	if err != nil && !errors.Is(err, errProcessScanUnsupported) {
		return fmt.Errorf("the worktree %s was never finished, and which programs use it could not be read: %w", u.wt.Abs, err)
	}
	if len(hits) > 0 {
		return fmt.Errorf("the worktree %s was never finished, and a program is running in it; ensure it again once that has ended", u.wt.Abs)
	}
	res, err := u.putAway(ctx, worktreeRemoveResult{})
	if err == nil && !res.Removed {
		err = errors.New(res.Detail)
	}
	return err
}

// putAway moves the folder into the trash and removes git's record of it. Its caller
// has found nothing of anybody's in it, and has made sure that nothing starts there.
// The mark stays: it is the creation's, or the removal's, to remove.
func (u *unfinishedWorktree) putAway(ctx context.Context, res worktreeRemoveResult) (worktreeRemoveResult, error) {
	if u.adminDir != "" {
		return removeThroughTrash(ctx, u.wt, u.proved, u.adminDir, false, nil, nil, nil, u, res)
	}
	files, err := filesOtherThanGit(u.wt.Root, u.wt.Abs)
	if err != nil {
		return res, err
	}
	if files.what != "" {
		return u.putAwayWithoutRecord(ctx, res)
	}
	// It holds a `.git` at most, so it goes where it stands. An empty folder takes
	// nothing with it that came in meanwhile.
	if err := u.removeEmptyFolder(); err != nil {
		res.setBusy(worktreeBusyRenameDenied, 0, fmt.Sprintf(
			"the empty folder %s could not be removed: something came into it or has it open (%v)", u.wt.Abs, err))
		return res, nil
	}
	u.takeRestAway()
	res.Removed = true
	res.FeatureDirRemoved = pruneEmptyFeatureDir(u.wt)
	return res, nil
}

// removeEmptyFolder removes the folder that was looked at, and the `.git` in it. That
// goes by one name after the other, so a folder that is not empty stays.
func (u *unfinishedWorktree) removeEmptyFolder() error {
	feature, name, err := openStrictParent(u.wt.Root, u.wt.Rel)
	if err != nil {
		return err
	}
	defer feature.Close()
	folder, err := feature.dir(name)
	if err != nil {
		return err
	}
	is, err := folder.identity()
	if err == nil && !is.is(u.proved) {
		err = errors.New("another folder stands there now")
	}
	if err == nil {
		err = folder.remove(".git")
	}
	folder.Close()
	if err != nil {
		return err
	}
	return feature.remove(name)
}

// putAwayWithoutRecord is putAway for a folder with files that git has no record of. In
// the trash nothing would say that it is still to be looked at, so until it was, the
// reaper must keep it, also after a restart of the app.
func (u *unfinishedWorktree) putAwayWithoutRecord(ctx context.Context, res worktreeRemoveResult) (worktreeRemoveResult, error) {
	entry, busyErr, err := renameWorktreeIntoTrash(u.wt)
	if err != nil {
		return res, err
	}
	if busyErr != nil {
		res.setBusy(worktreeBusyRenameDenied, 0, renameDeniedDetail(u.wt, busyErr))
		return res, nil
	}
	why := ""
	if err := keepTrashEntryInPlace(entry); err != nil {
		why = fmt.Sprintf("%s was not removed: that it is still to be looked at could not be noted in the trash: %v", u.wt.Abs, err)
	}
	worktreeRemoveAfterTrashRename(entry)
	if why == "" {
		derr := realDirectoryError(entry)
		if derr == nil && !u.proved.isAt(entry) {
			derr = errors.New("it is another folder")
		}
		if derr != nil {
			why = fmt.Sprintf("%s was not removed: what was moved into the trash is not the folder its checks read (%v)", u.wt.Abs, derr)
		}
	}
	if why == "" {
		why = u.changedInTrash(ctx, entry)
	}
	if why != "" {
		out, err := putTrashEntryBack(u.wt, entry, why, res)
		if err == nil {
			releaseKeptTrashEntry(entry)
		}
		return out, err
	}
	releaseKeptTrashEntry(entry)
	err = unlinkEntryPointer(entry, entry)
	releaseTrashEntryActive(entry)
	kickTrashReaper(u.wt.Root)
	if err != nil {
		return res, err
	}
	u.takeRestAway()
	res.Removed, res.Reclaim, res.TrashEntry = true, trashReclaimDeferred, filepath.Base(entry)
	res.FeatureDirRemoved = pruneEmptyFeatureDir(u.wt)
	return res, nil
}

// unfinishedInTrash is the worktree that stood at oldAbs, as adminDir, its record, has
// it, when it was never finished, or nil. The sweep of the trash meets one when the app
// was killed between the move into the trash and the look that follows it.
func unfinishedInTrash(adminDir, oldAbs string) (*unfinishedWorktree, error) {
	wt, ok := worktreePathOfRecord(oldAbs)
	if !ok {
		return nil, nil
	}
	u := &unfinishedWorktree{wt: wt, adminDir: adminDir}
	mark, marked := readWorktreeMark(wt, makingMarkSuffix)
	switch {
	case mark.unreadable != nil:
		return nil, mark.unreadable
	case marked:
		u.mark = &mark
	case hasIndex(adminDir):
		return nil, nil
	}
	return u, nil
}

// changedInTrash looks once more at the folder where the rename put it, because a
// file can have come after the look before. "" says that nothing did.
func (u *unfinishedWorktree) changedInTrash(ctx context.Context, entry string) string {
	moved := *u
	moved.wt.Abs = entry
	finding, err := moved.holds(ctx)
	if err != nil {
		return fmt.Sprintf("%s was not removed: what is in it could not be read again after the move into the trash: %v", u.wt.Abs, err)
	}
	if finding.what != "" {
		return fmt.Sprintf("%s was not removed: it holds %s", u.wt.Abs, finding.text())
	}
	return ""
}

// removeUnfinished is a removal's look at a folder that may be unfinished, with the
// fence of its feature folder held. done is false when the removal goes on as for any
// worktree: it is a finished one, or something in it is somebody's. What its checks would
// not see keeps the folder here, unless the request discards what is in it. proved is the
// folder that the removal opened.
func removeUnfinished(ctx context.Context, mainRepo string, wt resolvedWorktreePath, proved folderIdentity, discards bool, res worktreeRemoveResult) (out worktreeRemoveResult, done bool, err error) {
	if mark, marked := readWorktreeMark(wt, resetMarkSuffix); marked && mark.gitMayRun() {
		why := "a git that this app started before it was restarted is resetting the branch of " + wt.Abs
		if mark.unreadable != nil {
			why = fmt.Sprintf("whether a reset of the branch of %s still runs cannot be read now (%v)", wt.Abs, mark.unreadable)
		}
		res.setBusy(worktreeBusyCommand, 0, why)
		return res, true, nil
	}
	u, unfinished := unfinishedWorktreeAt(mainRepo, wt)
	if !unfinished {
		return res, false, nil
	}
	u.proved = proved
	if why := u.gitWorks(); why != "" {
		res.setBusy(worktreeBusyCommand, 0, why)
		return res, true, nil
	}
	finding, err := u.holds(ctx)
	if wtGitTimedOut(err) {
		res.setBusy(worktreeBusyStatusTimeout, 0, err.Error())
		return res, true, nil
	}
	if finding.keptReason != "" && !discards {
		res.Kept, res.KeptReason, res.KeptCode = true, finding.keptReason, finding.keptCode
		res.Detail = fmt.Sprintf("%s was not removed: it holds %s", wt.Abs, finding.text())
		return res, true, nil
	}
	if err != nil || finding.what != "" {
		return res, false, nil
	}
	if busy := featureFolderBusy(ctx, wt, 0); busy != nil {
		res.setBusy(busy.Reason, busy.ObservedAge, busy.Detail)
		return res, true, nil
	}
	res.AdminDir = u.adminDir
	res.ChecksPassed = append(res.ChecksPassed, "unfinished_worktree_holds_nothing")
	out, err = u.putAway(ctx, res)
	return out, true, err
}

// unfinishedForReview corrects an owner's review of a worktree that may be
// unfinished, and returns a sentence for it. While git has not checked everything out,
// its status lists the files that are missing as deleted, which no one did.
func unfinishedForReview(ctx context.Context, mainRepo string, wt resolvedWorktreePath, report *worktreeRemoveReport) string {
	u, unfinished := unfinishedWorktreeAt(mainRepo, wt)
	if !unfinished {
		return ""
	}
	if u.mark != nil && u.mark.unreadable != nil {
		return "this worktree: " + u.gitWorks()
	}
	seen := report.DirtyCount != nil && *report.DirtyCount > 0 && hasIndex(u.adminDir)
	count, sample := report.DirtyCount, report.DirtySample
	report.DirtyCount, report.DirtySample = nil, nil
	if worktreeAtWork(wt) {
		return "this computer is making this worktree now"
	}
	if why := u.gitWorks(); why != "" {
		return "this worktree is not finished: " + why
	}
	finding, err := u.holds(ctx)
	if err != nil {
		return "this worktree was never finished, and what is in it could not be read: " + err.Error()
	}
	if seen && finding.what != "" {
		// What any other worktree's review says of its files is true of this one too.
		report.DirtyCount, report.DirtySample = count, sample
		return "the making of this worktree was cut off after git had checked it out, and it holds " + finding.text()
	}
	n := len(finding.entries)
	report.DirtyCount = &n
	for _, e := range finding.entries[:min(n, maxReportSample)] {
		report.DirtySample = append(report.DirtySample, boundedUTF16(e, maxReportSampleLength))
	}
	if finding.what == "" {
		report.KeptReason, report.KeptCode = "", ""
		return "this worktree was never finished, and it holds nothing of anybody's"
	}
	if report.KeptReason == "" {
		report.KeptReason, report.KeptCode = finding.keptReason, finding.keptCode
	}
	return "this worktree was never finished, and it holds " + finding.text()
}
