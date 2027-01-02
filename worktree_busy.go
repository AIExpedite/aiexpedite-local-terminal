// File: worktree_busy.go
// -----------------------------------------------------------------------------
// The feature-folder fence and the busy check `__worktree_remove__` runs before
// it deletes anything (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §9.2.4,
// §9.2.5 steps 3 and 10; build plan card T1.11).
//
// The server refuses a removal only for what it has recorded: a session, a
// command, the runtime slot, a sibling lease (terminal-service #552). It
// cannot see a session that recorded no working directory, a person's own
// terminal or editor, or a start that landed after its gate admitted the
// removal. So the computer checks for itself, at the moment it acts, and what
// it finds in use it answers `busy`: nothing removed, nothing spent, asked
// again later. Never `kept`, which waits for a person, and never a command
// error, which spends an attempt.
//
// ─── THE FENCE IS COOPERATIVE ───────────────────────────────────────────────
//
// It is not a lock, and nothing outside this process consults it. Every
// session and command the desktop app starts registers the directory it will
// run in BEFORE anything runs (registerLiveWorkDir: beginSessionSpawn, the
// logical sessions' Start, executeTerminalCommand). A removal takes a fence on
// the feature folder, `<root>/aixwt/<featureFolder>`, the parent of the
// repository worktree, in the same mutex (fenceFeatureFolder):
//
//   - a registered directory inside the folder refuses the fence, and the
//     removal answers busy `session` or `command`;
//   - while the fence is held, a start inside the folder is refused, with an
//     error that says Computer Maintenance is removing it;
//   - a second removal in the same folder finds it fenced: busy `command`.
//
// The mutex guards two maps and nothing else: no I/O, no other lock is taken
// under it. Both forms of every directory, the cleaned absolute path and its
// form with every link resolved, are computed before it is taken.
//
// A person's own terminal, an editor or a detached build never registers. On
// Linux and macOS the busy check finds it by its current directory
// (processCwdsWithin, worktree_busy_proc_*.go); Windows runs no process scan,
// because reading another process's current directory means reading its
// memory, which endpoint security treats like credential dumping. There the
// rename to trash is the probe (worktree_trash.go). What the scan cannot see is
// written down in the plan's §9.2.4, "What the busy check cannot see".
//
// ─── A REGISTRATION THAT IS NEVER RELEASED ──────────────────────────────────
//
// makes its folder busy for ever, and a fence that is never released refuses
// every start in its folder. So the release points are the ones the spawn
// ledger already has: releaseLedgerSession (every manager's removal of a
// session), abortSessionSpawn for a start that never ran, and
// executeTerminalCommand's own return; a removal releases its fence on every
// return path. The server lists a busy streak longer than 7 days as stuck
// (T1.5), so a leak is seen rather than silent.
// -----------------------------------------------------------------------------

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Busy reasons: the `busyReason` of a busy answer. shared-constants
// WORKTREE_REMOVE_BUSY_REASONS (T1.1), word for word: Go cannot import the
// package, and every word is persisted on a registry row, so renaming one is a
// data migration.
const (
	// A session the desktop app started registered a directory inside the
	// feature folder.
	worktreeBusySession = "session"
	// A command it runs registered a directory inside, or another removal
	// holds the fence.
	worktreeBusyCommand = "command"
	// Its computer-wide tracked directory, where a command with no directory
	// runs, is inside.
	worktreeBusyRecentCwd = "recent_cwd"
	// Linux and macOS: a process's current directory is inside.
	worktreeBusyProcessCwd = "process_cwd"
	// The rename to trash was refused three times (worktree_trash.go).
	worktreeBusyRenameDenied = "rename_denied"
	// Files changed between the proofs and the rename (worktree_trash.go), or
	// while a snapshot was being taken (verify in worktree_snapshot.go).
	worktreeBusyChanging = "changing"
	// With minIdleMs: the newest HEAD reflog entry is younger than it.
	// Carries busyObservedAgeMs.
	worktreeBusyRecentGitActivity = "recent_git_activity"
	// With minIdleMs: a dirty file was modified within it. Carries
	// busyObservedAgeMs.
	worktreeBusyRecentEdit = "recent_edit"
	// Linux and macOS: the process scan could not run, or ran past its bound.
	worktreeBusyProbeFailed = "probe_failed"
	// A git call of the proofs ran past its bound.
	worktreeBusyStatusTimeout = "status_timeout"
)

// worktreeBusyObservedReasons is shared-constants
// WORKTREE_BUSY_OBSERVED_REASONS: the two busy reasons whose answer carries
// busyObservedAgeMs, how long before the answer the change happened. The
// server dates the row `now - busyObservedAgeMs` for these two only (T1.5), so
// an age on any other reason would be ignored there, and none is sent.
var worktreeBusyObservedReasons = []string{worktreeBusyRecentGitActivity, worktreeBusyRecentEdit}

func isWorktreeBusyObservedReason(reason string) bool {
	for _, r := range worktreeBusyObservedReasons {
		if r == reason {
			return true
		}
	}
	return false
}

// maxWorktreeMinIdle is the longest idle window a removal reads: a request's
// minIdleMs above it reads as it (plan §9.2.5).
const maxWorktreeMinIdle = 30 * 24 * time.Hour

// worktreeMinIdle reads a request's minIdleMs: zero or less means none, and
// above 30 days reads as 30 days.
func worktreeMinIdle(ms int64) time.Duration {
	if ms <= 0 {
		return 0
	}
	if ms >= int64(maxWorktreeMinIdle/time.Millisecond) {
		return maxWorktreeMinIdle
	}
	return time.Duration(ms) * time.Millisecond
}

// ─── the registry of live work directories, and the fence ──────────────────

// liveWorkDirCommandPrefix starts the key of a command's registration
// (liveWorkDirCommandKey); every other key is a session id. The kind of a
// fence refusal comes from it.
const liveWorkDirCommandPrefix = "cmd:"

// workDirForms is one directory as the fence compares it: the cleaned absolute
// path, and its form with every link resolved (the cleaned path again when it
// cannot be resolved, such as a directory that does not exist yet). Either
// form inside a folder counts, so a directory reached through a link and one
// named by its real path are the same directory.
type workDirForms struct {
	clean    string
	resolved string
}

// workDirFormsOf computes both forms of dir. It does I/O (the working
// directory for a relative dir, a stat per component for the links), so it is
// called before the fence mutex is taken, never under it. A dir that is
// empty records nothing.
func workDirFormsOf(dir string) (workDirForms, bool) {
	if strings.TrimSpace(dir) == "" {
		return workDirForms{}, false
	}
	abs := dir
	if !filepath.IsAbs(abs) {
		if a, err := filepath.Abs(abs); err == nil {
			abs = a
		}
	}
	clean := filepath.Clean(abs)
	// EvalSymlinks leaves a Windows junction as it is, so that is resolved first.
	resolved := resolveWorktreeRootLinks(clean)
	if r, err := filepath.EvalSymlinks(resolved); err == nil {
		resolved = filepath.Clean(r)
	}
	return workDirForms{clean: clean, resolved: resolved}, true
}

// list returns the distinct forms.
func (f workDirForms) list() []string {
	if f.resolved == "" || pathIdentityKey(f.resolved) == pathIdentityKey(f.clean) {
		return []string{f.clean}
	}
	return []string{f.clean, f.resolved}
}

// contains reports whether d is this directory or sits under it, in any
// combination of the two forms, comparing the way the file system does.
// Pure: string work only, so it may run under the fence mutex.
func (f workDirForms) contains(d workDirForms) bool {
	for _, base := range f.list() {
		bk := pathIdentityKey(base)
		for _, cand := range d.list() {
			if isPathWithin(bk, pathIdentityKey(cand)) {
				return true
			}
		}
	}
	return false
}

// liveWorkDirs is the fence's state. One mutex, two maps, and nothing else is
// done under it.
var liveWorkDirs = struct {
	mu sync.Mutex
	// dirs: registration key (a session id, or a command key) to the
	// directory that session or command runs in.
	dirs map[string]workDirForms
	// fenced: pathIdentityKey of each feature folder a removal holds.
	fenced map[string]workDirForms
}{
	dirs:   make(map[string]workDirForms),
	fenced: make(map[string]workDirForms),
}

// featureFolderFencedError is the refusal of a start inside a feature folder
// that Computer Maintenance is removing.
type featureFolderFencedError struct {
	Folder string
	Dir    string
}

func (e *featureFolderFencedError) Error() string {
	return fmt.Sprintf("not starting in %s: Computer Maintenance is removing the feature folder %s from this computer; start again once it is gone",
		e.Dir, e.Folder)
}

// registerLiveWorkDir records that the session or command keyed key runs in
// dir, unless dir is inside a feature folder a removal has fenced, which is
// refused with a featureFolderFencedError and records nothing.
//
// An empty dir records nothing (the process inherits the agent's own
// directory, which is no feature folder). Registering a key again replaces
// its directory: a logical session re-registers each turn's process under
// its own id, and one release (releaseLiveWorkDir) ends it. An empty key is
// checked against the fence but not recorded, because no release could name
// it.
func registerLiveWorkDir(key, dir string) error {
	forms, ok := workDirFormsOf(dir)
	if !ok {
		return nil
	}
	liveWorkDirs.mu.Lock()
	defer liveWorkDirs.mu.Unlock()
	for _, folder := range liveWorkDirs.fenced {
		if folder.contains(forms) {
			return &featureFolderFencedError{Folder: folder.clean, Dir: forms.clean}
		}
	}
	if key != "" {
		liveWorkDirs.dirs[key] = forms
	}
	return nil
}

// releaseLiveWorkDir forgets key's registration. Idempotent.
func releaseLiveWorkDir(key string) {
	if key == "" {
		return
	}
	liveWorkDirs.mu.Lock()
	delete(liveWorkDirs.dirs, key)
	liveWorkDirs.mu.Unlock()
}

// liveWorkDirCount is how many sessions and commands hold a registration. The
// trash reaper slows down while it is above zero (worktree_trash.go).
func liveWorkDirCount() int {
	liveWorkDirs.mu.Lock()
	defer liveWorkDirs.mu.Unlock()
	return len(liveWorkDirs.dirs)
}

var liveWorkDirCommandSeq atomic.Uint64

// liveWorkDirCommandKey is the registration key of one execution of the
// command commandID: `cmd:<commandID>#<n>`, n unique in this process. Unique
// per EXECUTION, not per id: an id that is empty, or a redelivered copy of a
// command still running (Pub/Sub redelivers a handler that outlives its
// deadline extension), must not share a key, or the first copy to finish
// would release the other's registration while it still runs.
func liveWorkDirCommandKey(commandID string) string {
	return liveWorkDirCommandPrefix + commandID + "#" + strconv.FormatUint(liveWorkDirCommandSeq.Add(1), 10)
}

// liveWorkDirHit names the kind of start a registration key belongs to: a
// busy reason.
func liveWorkDirHit(key string) string {
	if strings.HasPrefix(key, liveWorkDirCommandPrefix) {
		return worktreeBusyCommand
	}
	return worktreeBusySession
}

// fenceFeatureFolder fences featureDir for a removal. Under the one mutex it
// refuses when a registered directory is inside featureDir (hit names the
// registration's kind, `session` or `command`) or when the folder is already
// fenced, by another removal (hit is `command`); otherwise it records the
// fence. It never waits. release is idempotent.
func fenceFeatureFolder(featureDir string) (release func(), hit string, ok bool) {
	noop := func() {}
	forms, valid := workDirFormsOf(featureDir)
	if !valid {
		// Nothing to fence is a caller bug; answering busy changes nothing.
		return noop, worktreeBusyCommand, false
	}
	key := pathIdentityKey(forms.clean)
	liveWorkDirs.mu.Lock()
	defer liveWorkDirs.mu.Unlock()
	for regKey, dir := range liveWorkDirs.dirs {
		if forms.contains(dir) {
			return noop, liveWorkDirHit(regKey), false
		}
	}
	for _, held := range liveWorkDirs.fenced {
		if held.contains(forms) || forms.contains(held) {
			return noop, worktreeBusyCommand, false
		}
	}
	liveWorkDirs.fenced[key] = forms
	var once sync.Once
	return func() {
		once.Do(func() {
			liveWorkDirs.mu.Lock()
			delete(liveWorkDirs.fenced, key)
			liveWorkDirs.mu.Unlock()
		})
	}, "", true
}

// ─── the busy check ─────────────────────────────────────────────────────────

// worktreeBusy is one busy finding: its reason, how long ago the observed
// change happened (worktreeBusyObservedReasons only), and a sentence.
type worktreeBusy struct {
	Reason      string
	ObservedAge time.Duration
	Detail      string
}

// processCwdsWithinFn is the process scan featureFolderBusy runs. A test seam.
var processCwdsWithinFn = processCwdsWithin

// errProcessScanUnsupported is what processCwdsWithin answers on a build with
// no process scan (worktree_busy_proc_other.go). The busy check reads it as
// "not looked", never as a failed scan: on Windows the rename is the probe.
var errProcessScanUnsupported = errors.New("this build has no process scan")

// processCwdScanTimeout bounds one process scan.
const processCwdScanTimeout = 3 * time.Second

// featureFolderBusy is the busy check of a removal (plan §9.2.5 steps 3 and
// 10), run with the fence held. It looks at the feature folder,
// filepath.Dir(wt.Abs), because a run's coding agent starts there, in the
// parent of the repository worktree, and returns the first reason it finds, or
// nil:
//
//   - recent_cwd: the computer-wide tracked directory is inside the folder
//     (trackedCwdsWithin, which never refreshes an entry);
//   - process_cwd: on Linux and macOS, a process's current directory is
//     inside; probe_failed when the scan could not run. It never fails open;
//   - recent_git_activity: only with minIdle, the newest entry of the
//     worktree's HEAD reflog is younger than minIdle, by the time written
//     INSIDE the entry. Never a file's modification time: `git gc` in the
//     main repository rewrites `logs/HEAD` of every linked worktree (measured
//     on git 2.49), so a file time would read every worktree of the
//     repository as busy for a whole window after any gc. The git directory
//     comes from resolveGitDirs, so no git command runs before this check; a
//     forged pointer can only make it answer busy or miss, and the
//     registration proof refuses that folder anyway.
func featureFolderBusy(ctx context.Context, wt resolvedWorktreePath, minIdle time.Duration) *worktreeBusy {
	featureDir := filepath.Dir(wt.Abs)
	forms, ok := workDirFormsOf(featureDir)
	if !ok {
		return &worktreeBusy{Reason: worktreeBusyProbeFailed, Detail: "no feature folder to check"}
	}
	dirs := forms.list()

	if trackedCwdsWithin(dirs...) {
		return &worktreeBusy{Reason: worktreeBusyRecentCwd,
			Detail: fmt.Sprintf("the directory this computer's commands run in is inside %s", featureDir)}
	}

	hits, err := processCwdsWithinFn(ctx, dirs)
	switch {
	case errors.Is(err, errProcessScanUnsupported):
		// No scan on this build: the rename to trash is its probe
		// (worktree_trash.go).
	case err != nil:
		return &worktreeBusy{Reason: worktreeBusyProbeFailed,
			Detail: fmt.Sprintf("could not check which programs are using %s: %v", featureDir, err)}
	case len(hits) > 0:
		return &worktreeBusy{Reason: worktreeBusyProcessCwd,
			Detail: fmt.Sprintf("a program's current directory is inside %s", featureDir)}
	}

	if minIdle > 0 {
		if gitDir, _, ok := resolveGitDirs(wt.Abs); ok {
			if at, ok := lastReflogEntryTime(filepath.Join(gitDir, "logs", "HEAD")); ok {
				if age := observedAgeSince(time.Now(), at); age < minIdle {
					return &worktreeBusy{Reason: worktreeBusyRecentGitActivity, ObservedAge: age,
						Detail: fmt.Sprintf("git moved HEAD in %s %s ago, inside the %s idle window",
							wt.Abs, age.Round(time.Second), minIdle)}
				}
			}
		}
	}
	return nil
}

// observedAgeSince is how long before now at was. A time later than now counts
// as now: the change cannot be in the future. For the reflog the clock that
// wrote it is this computer's own; a file's time can come from anywhere, so
// newestDirtyEdit drops one further ahead than dirtyEditClockSkew first.
func observedAgeSince(now, at time.Time) time.Duration {
	if at.After(now) {
		return 0
	}
	return now.Sub(at)
}

// ─── the reflog ─────────────────────────────────────────────────────────────

// reflogTailBytes is the most of `logs/HEAD` the busy check reads: only its
// last complete line matters, and the file grows with every commit.
const reflogTailBytes = 4 << 10

// lastReflogEntryTime reads the time of the last complete entry of the reflog
// at path, from at most its last reflogTailBytes, with no git command. A
// missing, empty or linked file, a last entry longer than the window, or a
// line that does not parse is no evidence (false).
func lastReflogEntryTime(path string) (time.Time, bool) {
	linfo, err := os.Lstat(path)
	if err != nil || !linfo.Mode().IsRegular() {
		return time.Time{}, false
	}
	f, err := os.Open(path)
	if err != nil {
		return time.Time{}, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(linfo, info) || info.Size() == 0 {
		return time.Time{}, false
	}
	start := info.Size() - reflogTailBytes
	if start < 0 {
		start = 0
	}
	buf := make([]byte, info.Size()-start)
	n, err := f.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return time.Time{}, false
	}
	buf = buf[:n]
	// The last COMPLETE line ends in a newline; anything after the last one
	// is an entry still being written.
	end := bytes.LastIndexByte(buf, '\n')
	if end < 0 {
		return time.Time{}, false
	}
	body := buf[:end]
	lineStart := bytes.LastIndexByte(body, '\n') + 1
	if lineStart == 0 && start > 0 {
		// The line began before the window: its start was not read.
		return time.Time{}, false
	}
	return parseReflogEntryTime(strings.TrimSuffix(string(body[lineStart:]), "\r"))
}

// parseReflogEntryTime reads the time of one reflog entry:
//
//	<old> <new> <name> <<email>> <seconds> <zone>\t<message>
//
// (the tab and the message are absent when git wrote no message). The time is
// the decimal seconds after the last `> ` before the tab. The two object ids
// (gitShaPattern, the one definition of an object id here) and the zone are
// checked too, so a line that is not a reflog entry is no evidence.
func parseReflogEntryTime(line string) (time.Time, bool) {
	header := line
	if i := strings.IndexByte(line, '\t'); i >= 0 {
		header = line[:i]
	}
	fields := strings.SplitN(header, " ", 3)
	if len(fields) < 3 || !gitShaPattern.MatchString(fields[0]) || !gitShaPattern.MatchString(fields[1]) {
		return time.Time{}, false
	}
	j := strings.LastIndex(header, "> ")
	if j < 0 {
		return time.Time{}, false
	}
	secs, zone, ok := strings.Cut(header[j+len("> "):], " ")
	if !ok || secs == "" || !isASCIIDigits(secs) || !isReflogZone(zone) {
		return time.Time{}, false
	}
	n, err := strconv.ParseInt(secs, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(n, 0), true
}

func isReflogZone(s string) bool {
	return len(s) == 5 && (s[0] == '+' || s[0] == '-') && isASCIIDigits(s[1:])
}

func isASCIIDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

// ─── the recent edit ────────────────────────────────────────────────────────

// dirtyEditClockSkew is how far after now a dirty file's modification time may
// be and still count, as an edit made now. Unlike the reflog's, a file's time
// is not necessarily this computer's: a network share's server stamps it, an
// archive restores its stored time, a tool sets it. A little ahead is clocks
// that disagree. Further ahead says nothing about when the file changed, so it
// is no evidence: read as now, a stamp a month ahead would answer busy
// `recent_edit` on every pass for that month, and the uncommitted work would
// never be kept for its owner to see.
const dirtyEditClockSkew = 5 * time.Minute

// newestDirtyEdit returns the newest os.Lstat modification time among the
// dirty paths (relative, slash-separated: wtWorktreeState.dirtyFiles), not
// counting one more than dirtyEditClockSkew after now. A path that cannot be
// read, a deleted file among them, is skipped, and one that would resolve
// outside the worktree is never read.
func newestDirtyEdit(worktree string, paths []string, now time.Time) (time.Time, bool) {
	var newest time.Time
	found := false
	latest := now.Add(dirtyEditClockSkew)
	for _, p := range paths {
		full := filepath.Join(worktree, filepath.FromSlash(p))
		if !isPathWithin(worktree, full) {
			continue
		}
		info, err := os.Lstat(full)
		if err != nil {
			continue
		}
		mt := info.ModTime()
		if mt.After(latest) {
			continue
		}
		if !found || mt.After(newest) {
			newest, found = mt, true
		}
	}
	return newest, found
}

// ─── the process scan, shared by the builds that have one ──────────────────

// processCwdMatcher records which of the scanned directories some process's
// current directory is inside. The platform scans (worktree_busy_proc_*.go)
// feed it one current directory at a time.
type processCwdMatcher struct {
	dirs []string
	keys []string
	hit  []bool
}

func newProcessCwdMatcher(dirs []string) *processCwdMatcher {
	m := &processCwdMatcher{dirs: dirs, keys: make([]string, len(dirs)), hit: make([]bool, len(dirs))}
	for i, d := range dirs {
		m.keys[i] = pathIdentityKey(d)
	}
	return m
}

// inside reports whether cwd is inside any of the directories.
func (m *processCwdMatcher) inside(cwd string) bool {
	if cwd == "" || !filepath.IsAbs(cwd) {
		return false
	}
	k := pathIdentityKey(cwd)
	for _, d := range m.keys {
		if isPathWithin(d, k) {
			return true
		}
	}
	return false
}

// mark records cwd against every directory it is inside.
func (m *processCwdMatcher) mark(cwd string) {
	if cwd == "" || !filepath.IsAbs(cwd) {
		return
	}
	k := pathIdentityKey(cwd)
	for i, d := range m.keys {
		if isPathWithin(d, k) {
			m.hit[i] = true
		}
	}
}

// hits returns the directories some process's current directory is inside.
func (m *processCwdMatcher) hits() []string {
	var out []string
	for i, h := range m.hit {
		if h {
			out = append(out, m.dirs[i])
		}
	}
	return out
}

// boundedProcessScan runs one scan, bounded at processCwdScanTimeout even if a
// system call inside it hangs: the scan runs on its own goroutine, and a scan
// that has not finished in time is a failed scan. The matcher is read only
// after the scan has finished, so a late scan never races the answer.
func boundedProcessScan(ctx context.Context, dirs []string, scan func(context.Context, *processCwdMatcher) error) ([]string, error) {
	sctx, cancel := context.WithTimeout(ctx, processCwdScanTimeout)
	defer cancel()
	m := newProcessCwdMatcher(dirs)
	done := make(chan error, 1)
	go func() { done <- scan(sctx, m) }()
	select {
	case err := <-done:
		if err != nil {
			return nil, err
		}
		return m.hits(), nil
	case <-sctx.Done():
		return nil, fmt.Errorf("the process scan did not finish within %s: %w", processCwdScanTimeout, sctx.Err())
	}
}

// isGitFSMonitorDaemon reports whether argv is git's file-system monitor
// daemon (`git fsmonitor--daemon …`). The scan skips it: it watches the
// worktree, its current directory is inside, and it holds no work.
func isGitFSMonitorDaemon(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	switch strings.TrimSuffix(filepath.Base(argv[0]), ".exe") {
	case "git":
		return len(argv) > 1 && argv[1] == "fsmonitor--daemon"
	case "git-fsmonitor--daemon":
		return true
	}
	return false
}
