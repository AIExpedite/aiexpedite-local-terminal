// File: worktree_ensure_turn.go
// -----------------------------------------------------------------------------
// One ensure at a time on a worktree, and an answer in time.
//
// Making a worktree, and resetting its branch, can take longer than the command
// that asked for it may run: a large repository, Git LFS, a slow disk. Stopping
// git in the middle leaves a folder that holds part of the files, and a second
// ensure that looked at it meanwhile took it for a finished one. So:
//
//   - one ensure at a time has the TURN of a worktree's folder (worktreeTurn).
//     Another one waits for it, then does its own work on what that one left;
//   - the WORK (worktreeTurn.work) runs on a limit of its own, not on the
//     command's. The command answers some seconds before its deadline in any
//     case, with the refusal still_in_progress when the work, or the wait, is not
//     done. The next ensure of the folder waits for the same work. What is no work,
//     such as the fetch, still ends with the command;
//   - while the work goes on, its feature folder is held (holdWorktreeCreation),
//     so a removal answers busy, and the app does not count as idle for an update
//     (worktreeTurnsUnanswered).
//
// The turn is this process's. What tells the next start of the app is the mark on
// disk, which also names the git that is at work (worktree_unfinished.go).
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
)

// worktreeAnswerReserve is how long before a command's deadline its ensure
// answers: at most this, and at most a quarter of the time it has.
const worktreeAnswerReserve = 10 * time.Second

// worktreeWorkLimit bounds the work of one ensure: the making of the worktree and
// the reset of its branch together. A var for the tests.
var worktreeWorkLimit = 15 * time.Minute

// worktreeTurn is one ensure's hold of one worktree's folder.
type worktreeTurn struct {
	wt      resolvedWorktreePath
	started time.Time
	// done is closed when the turn has ended.
	done chan struct{}

	// The body's own, used by no other goroutine.
	workCtx context.Context
	release []func()
	making  *worktreeMaking
	// resetting is what the reset mark of the next git says (noteForGit).
	resetting *worktreeResetNote

	// waits: this ensure waits for the folder of a companion. Under worktreeTurns.mu.
	waits bool

	mu    sync.Mutex
	doing string
	// unanswered: the command has answered still_in_progress, and this goes on.
	unanswered bool
}

// worktreeTurns is the turns this process has given out, and what an ensure did
// whose command had stopped waiting for it.
var worktreeTurns = struct {
	mu     sync.Mutex
	held   []*worktreeTurn
	untold []worktreeEnsureOutcome
}{}

// worktreeEnsureOutcome is what the work of an ensure came to.
type worktreeEnsureOutcome struct {
	wt       resolvedWorktreePath
	res      worktreeEnsureResult
	err      error
	panicked any
}

// sameWorktreePath reports whether two resolved paths are one worktree's: the
// same names, under roots that are one folder. Below its root a worktree's path
// goes through no link.
func sameWorktreePath(a, b resolvedWorktreePath) bool {
	return pathIdentityKey(a.Rel) == pathIdentityKey(b.Rel) && sameFolder(a.Root, b.Root)
}

// ensureWorktree answers an ensure: it takes the turn of the worktree's folder and
// runs ensureWorktreeInTurn, for as long as the command lets it.
func ensureWorktree(ctx context.Context, req worktreeEnsureRequest) (worktreeEnsureResult, error) {
	wt, err := resolveWorktreePath(req.Root, req.Path)
	if err != nil {
		return worktreeEnsureResult{}, err
	}
	lastWorktreeRoot.Store(&wt.Root)
	ctx, grace, cancel := contextToAnswerIn(ctx)
	defer cancel()
	turn, err := takeWorktreeTurn(ctx, wt, nil)
	if err != nil {
		return worktreeEnsureResult{}, err
	}
	done := make(chan worktreeEnsureOutcome, 1)
	go turn.run(done, func() (worktreeEnsureResult, error) { return ensureWorktreeInTurn(ctx, req, turn) })

	var out worktreeEnsureOutcome
	select {
	case out = <-done:
	case <-ctx.Done():
		if !turn.working() {
			// Only reads are running, and they end with ctx.
			select {
			case out = <-done:
			case <-time.After(grace):
			}
		}
		if out.wt.Abs == "" && !turn.stopWaiting(done, &out) {
			return worktreeEnsureResult{}, turn.stillInProgress()
		}
	}
	if out.panicked != nil {
		panic(out.panicked)
	}
	return out.res, out.err
}

// contextToAnswerIn ends some seconds before ctx does. grace is the part of them in
// which a git that ended with it may still say so.
func contextToAnswerIn(ctx context.Context) (answer context.Context, grace time.Duration, cancel context.CancelFunc) {
	reserve := worktreeAnswerReserve
	if deadline, ok := ctx.Deadline(); ok {
		reserve = min(reserve, time.Until(deadline)/4)
		answer, cancel = context.WithDeadline(ctx, deadline.Add(-reserve))
	} else {
		answer, cancel = context.WithCancel(ctx)
	}
	return answer, reserve / 2, cancel
}

// takeWorktreeTurn returns the turn of wt's folder, after waiting for the ensure
// that has it. It refuses with still_in_progress when ctx ends first, and when the
// wait leaves less than half of the time: what an ensure does before its work, a
// fetch first of all, would then fail for want of time.
//
// holding is the turn that the ensure has already, when wt is a companion of that
// worktree, or nil. With one it is refused, too, where waiting could have no end
// (mayWaitFor).
func takeWorktreeTurn(ctx context.Context, wt resolvedWorktreePath, holding *worktreeTurn) (*worktreeTurn, error) {
	began := time.Now()
	mine := &worktreeTurn{wt: wt, done: make(chan struct{}), doing: "preparing it"}
	if holding != nil {
		defer holding.waitsNoMore()
	}
	for waited := false; ; waited = true {
		other := mine.claim()
		if deadline, ok := ctx.Deadline(); waited && ok && time.Until(deadline) < deadline.Sub(began)/2 {
			if other != nil {
				return nil, other.stillInProgress()
			}
			mine.giveBack()
			return nil, policyRefusal(ruleStillInProgress, "the ensure this one waited for has just ended; ensure the worktree again")
		}
		if other == nil {
			return mine, nil
		}
		if holding != nil && !holding.mayWaitFor(other) {
			return nil, other.stillInProgress()
		}
		select {
		case <-other.done:
		case <-ctx.Done():
			return nil, other.stillInProgress()
		}
	}
}

// mayWaitFor notes that t's ensure waits for other's, to get at a companion. It says no
// while other's waits for a companion itself: two worktrees that name each other would
// each keep its own folder and wait for the other's.
func (t *worktreeTurn) mayWaitFor(other *worktreeTurn) bool {
	worktreeTurns.mu.Lock()
	defer worktreeTurns.mu.Unlock()
	if other.waits {
		return false
	}
	t.waits = true
	return true
}

func (t *worktreeTurn) waitsNoMore() {
	worktreeTurns.mu.Lock()
	t.waits = false
	worktreeTurns.mu.Unlock()
}

// claim gives t its folder, or returns the turn that has it.
func (t *worktreeTurn) claim() *worktreeTurn {
	worktreeTurns.mu.Lock()
	defer worktreeTurns.mu.Unlock()
	for _, other := range worktreeTurns.held {
		if sameWorktreePath(other.wt, t.wt) {
			return other
		}
	}
	t.started = time.Now()
	worktreeTurns.held = append(worktreeTurns.held, t)
	return nil
}

// stop ends the turn's work, first taking away a worktree it did not finish.
func (t *worktreeTurn) stop() {
	t.takeAwayUnfinished()
	for _, release := range slices.Backward(t.release) {
		release()
	}
}

// giveBack gives the folder to the next ensure.
func (t *worktreeTurn) giveBack() {
	worktreeTurns.mu.Lock()
	worktreeTurns.held = slices.DeleteFunc(worktreeTurns.held, func(o *worktreeTurn) bool { return o == t })
	worktreeTurns.mu.Unlock()
	close(t.done)
}

// run does an ensure's body, and hands over what it came to. It always does, also
// when the body panics, or a test stops it.
func (t *worktreeTurn) run(done chan<- worktreeEnsureOutcome, body func() (worktreeEnsureResult, error)) {
	out := worktreeEnsureOutcome{wt: t.wt, err: errors.New("the ensure was stopped")}
	defer func() {
		out.panicked = recover()
		t.stop()
		defer t.giveBack()
		t.mu.Lock()
		defer t.mu.Unlock()
		if !t.unanswered {
			done <- out
			return
		}
		logLocalOnly("[worktree-ensure] %s: the work that went on after its answer ended after %s (err: %v, panic: %v)",
			t.wt.Abs, time.Since(t.started).Round(time.Second), out.err, out.panicked)
		keepUntoldOutcome(out)
	}()
	out.res, out.err = body()
	// What a failed one did was taken away again.
	if earlier, ok := takeUntoldOutcome(t.wt); ok && earlier.err == nil {
		if out.err == nil {
			out.res.tellEarlier(earlier.res)
		} else {
			keepUntoldOutcome(earlier)
		}
	}
}

// stopWaiting leaves the work to go on by itself, unless it has just ended: then
// it reports true, and out is what it came to.
func (t *worktreeTurn) stopWaiting(done <-chan worktreeEnsureOutcome, out *worktreeEnsureOutcome) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	select {
	case *out = <-done:
		return true
	default:
		t.unanswered = true
		return false
	}
}

// worktreeTurnsUnanswered is how many ensures go on after their answer: work that
// an update of this app waits for.
func worktreeTurnsUnanswered() int {
	worktreeTurns.mu.Lock()
	held := slices.Clone(worktreeTurns.held)
	worktreeTurns.mu.Unlock()
	n := 0
	for _, t := range held {
		t.mu.Lock()
		if t.unanswered {
			n++
		}
		t.mu.Unlock()
	}
	return n
}

// worktreeAtWork reports whether an ensure is at work on wt in this process.
func worktreeAtWork(wt resolvedWorktreePath) bool {
	worktreeTurns.mu.Lock()
	held := slices.Clone(worktreeTurns.held)
	worktreeTurns.mu.Unlock()
	return slices.ContainsFunc(held, func(t *worktreeTurn) bool { return sameWorktreePath(t.wt, wt) && t.working() })
}

// does says what the turn is at, for the answer of a command that stops waiting.
func (t *worktreeTurn) does(what string) {
	t.mu.Lock()
	t.doing = what
	t.mu.Unlock()
}

// stillInProgress is the refusal of an ensure that stops waiting for t.
func (t *worktreeTurn) stillInProgress() error {
	earlier := untoldFailure(t.wt)
	t.mu.Lock()
	defer t.mu.Unlock()
	detail := fmt.Sprintf("this computer has been at this worktree for %s and goes on; now: %s. Ensure it again to get it",
		time.Since(t.started).Round(time.Second), t.doing)
	if earlier != nil {
		detail += "; the attempt before this one failed: " + worktreeGitDetail(t.wt.Abs, earlier)
	}
	return policyRefusal(ruleStillInProgress, detail)
}

// ─── the work ───────────────────────────────────────────────────────────────

// work starts the turn's work, and returns the context it runs on: not ended by
// the command's, and within worktreeWorkLimit for everything the turn does. It
// holds the feature folder until the turn ends, and is refused while a removal has
// it. A second call only says what the work is at now.
func (t *worktreeTurn) work(ctx context.Context, doing string) (context.Context, error) {
	t.does(doing)
	if t.workCtx != nil {
		return t.workCtx, nil
	}
	release, err := holdWorktreeCreation(t.wt)
	if err != nil {
		return ctx, err
	}
	workCtx, cancel := context.WithTimeout(context.WithValue(context.WithoutCancel(ctx), worktreeTurnKey{}, t), worktreeWorkLimit)
	t.mu.Lock()
	t.workCtx = workCtx
	t.mu.Unlock()
	t.release = append(t.release, release, cancel)
	return workCtx, nil
}

func (t *worktreeTurn) working() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.workCtx != nil
}

type (
	worktreeTurnKey    struct{}
	worktreeGitNoteKey struct{}
)

// worktreeTurnOf is the turn whose work runs on ctx, or nil.
func worktreeTurnOf(ctx context.Context) *worktreeTurn {
	t, _ := ctx.Value(worktreeTurnKey{}).(*worktreeTurn)
	return t
}

// notingGit is ctx for a git call that changes the worktree and can take long: the
// turn notes the process on disk while it runs (runNotedGit).
func notingGit(ctx context.Context) context.Context {
	if t := worktreeTurnOf(ctx); t != nil {
		return context.WithValue(ctx, worktreeGitNoteKey{}, t)
	}
	return ctx
}

// runNotedGit is cmd.Run with the process noted in the turn's mark. A git outlives
// this app on every system when the app is killed (it is in no job object, and no
// signal reaches it), so the next start has to be able to find it. Its output goes
// to files: on Unix a git that outlived the app would die, in the middle of its
// work, of the first line of progress it writes to a pipe that nobody reads.
func (t *worktreeTurn) runNotedGit(cmd *exec.Cmd) error {
	dir, err := snapshotTempDir(t.wt)
	if err != nil {
		return err
	}
	defer func() { _, _ = linkSafeRemoveAll(dir) }()
	said, err := openStrictBase(dir)
	if err != nil {
		return err
	}
	defer said.Close()
	for name, stream := range map[string]*io.Writer{"stdout": &cmd.Stdout, "stderr": &cmd.Stderr} {
		file, err := said.createFile(name, 0o600)
		if err != nil {
			return err
		}
		into := *stream
		*stream = file
		defer func() {
			_ = file.Close()
			if written, _, err := said.openFile(name); err == nil {
				_, _ = io.Copy(into, written)
				_ = written.Close()
			}
		}()
	}
	note := t.noteForGit()
	defer note.ended()
	note.starting()
	if err := cmd.Start(); err != nil {
		return err
	}
	note.started(cmd.Process)
	return cmd.Wait()
}

// ─── what was not told ──────────────────────────────────────────────────────

// keepUntoldOutcome keeps what an ensure came to after its command had answered,
// for the next ensure of the folder. In this process only: after a restart the
// next one answers for what it finds.
func keepUntoldOutcome(out worktreeEnsureOutcome) {
	worktreeTurns.mu.Lock()
	defer worktreeTurns.mu.Unlock()
	worktreeTurns.untold = slices.DeleteFunc(worktreeTurns.untold, func(o worktreeEnsureOutcome) bool { return sameWorktreePath(o.wt, out.wt) })
	worktreeTurns.untold = append(worktreeTurns.untold, out)
}

func takeUntoldOutcome(wt resolvedWorktreePath) (worktreeEnsureOutcome, bool) {
	worktreeTurns.mu.Lock()
	defer worktreeTurns.mu.Unlock()
	for i, o := range worktreeTurns.untold {
		if sameWorktreePath(o.wt, wt) {
			worktreeTurns.untold = slices.Delete(worktreeTurns.untold, i, i+1)
			return o, true
		}
	}
	return worktreeEnsureOutcome{}, false
}

// untoldFailure is the error an ensure of wt ended with after its command had
// answered, while no later one has ended.
func untoldFailure(wt resolvedWorktreePath) error {
	worktreeTurns.mu.Lock()
	defer worktreeTurns.mu.Unlock()
	for _, o := range worktreeTurns.untold {
		if sameWorktreePath(o.wt, wt) {
			return o.err
		}
	}
	return nil
}

// tellEarlier puts on res what an earlier ensure did to this worktree and nobody
// was told: this one only found it done. When this one made the worktree itself, its
// own lists stand.
func (res *worktreeEnsureResult) tellEarlier(earlier worktreeEnsureResult) {
	made := res.Created
	if earlier.Created && !made {
		// Without those that this one's reset took out again.
		out := func(file string) bool {
			return slices.ContainsFunc(res.SeedSkipped, func(s worktreeSeedSkip) bool { return s.File == file })
		}
		res.Created, res.SeededNow, res.SeedSources = true, slices.Clone(earlier.SeededNow), maps.Clone(earlier.SeedSources)
		res.SeededNow = slices.DeleteFunc(res.SeededNow, out)
		maps.DeleteFunc(res.SeedSources, func(file, _ string) bool { return out(file) })
		if now, then := res.Submodules, earlier.Submodules; now != nil && !now.Initialised && then != nil && !then.Initialised {
			res.Submodules = earlier.Submodules
		}
	}
	if earlier.BranchReset && !res.BranchReset {
		res.BranchReset, res.BranchResetFrom, res.BranchResetTo = true, earlier.BranchResetFrom, earlier.BranchResetTo
		res.BranchResetTarget, res.RescueBranch = earlier.BranchResetTarget, earlier.RescueBranch
	}
	// This one found in place what that one put back, or its copy is gone since.
	if then, now := earlier.SnapshotRestore, res.SnapshotRestore; then != nil && !made &&
		(now == nil || then.Outcome == snapshotRestoreRestored &&
			(now.AlreadyRestored && now.Commit == then.Commit || now.Outcome == snapshotRestoreNoneSaved)) {
		res.SnapshotRestore = then
	}
	for _, skip := range earlier.SeedSkipped {
		if !made && len(res.SeedSkipped) < maxSeedSkips && !slices.Contains(res.SeedSkipped, skip) {
			res.SeedSkipped = append(res.SeedSkipped, skip)
		}
	}
	for _, note := range earlier.Notes {
		if !slices.Contains(res.Notes, note) && !strings.HasPrefix(note, "fetch failed: ") {
			res.Notes = append(res.Notes, note)
		}
	}
}
