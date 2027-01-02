package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Tests for the feature-folder fence, the busy check and the busy answer
// (worktree_busy.go, worktree_remove.go; build plan card T1.11). Every removal
// here is driven through removeWorktree on newWorktreeFixture with real git.

// ─── helpers ────────────────────────────────────────────────────────────────

// busyFixture is a fixture with one worktree created by ensure.
func busyFixture(t *testing.T, branch string) (wtFixture, worktreeEnsureResult) {
	t.Helper()
	fx := newWorktreeFixture(t)
	created, err := ensureWorktree(context.Background(), fx.ensureReq(branch))
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	return fx, created
}

// assertRemoveBusy checks a busy answer: nothing removed, nothing kept, a
// sentence, no age on a reason that carries none, and the fence released.
func assertRemoveBusy(t *testing.T, res worktreeRemoveResult, reason string) {
	t.Helper()
	if !res.Busy || res.Removed || res.Kept || res.BusyReason != reason {
		t.Fatalf("res = %+v, want busy %q with nothing removed or kept", res, reason)
	}
	if res.KeptReason != "" || res.KeptCode != "" || res.ChangesDiscarded || res.AdminDirRemoved {
		t.Fatalf("res = %+v, a busy answer names no kept reason and discarded nothing", res)
	}
	if res.Detail == "" {
		t.Fatalf("res = %+v, a busy answer carries a detail sentence", res)
	}
	if !isWorktreeBusyObservedReason(reason) && res.BusyObservedAgeMs != 0 {
		t.Fatalf("res = %+v, only %v carry an observed age", res, worktreeBusyObservedReasons)
	}
	if n := fencedFeatureFolderCount(); n != 0 {
		t.Fatalf("the removal returned still holding %d feature-folder fence(s)", n)
	}
}

// assertWorktreeIntact checks the folder and its admin record are still there.
func assertWorktreeIntact(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the worktree folder is gone: %v", err)
	}
	gitDir, _, ok := resolveGitDirs(path)
	if !ok {
		t.Fatal("the worktree's .git pointer is gone")
	}
	if _, err := os.Stat(gitDir); err != nil {
		t.Fatalf("the worktree's admin record is gone: %v", err)
	}
}

func assertRemoved(t *testing.T, res worktreeRemoveResult, path string) {
	t.Helper()
	if !res.Removed || res.Kept || res.Busy {
		t.Fatalf("res = %+v, want removed", res)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the worktree folder survived its removal: %v", err)
	}
}

// reflogOf is the HEAD reflog of the worktree at path.
func reflogOf(t *testing.T, path string) string {
	t.Helper()
	gitDir, _, ok := resolveGitDirs(path)
	if !ok {
		t.Fatalf("%s has no readable git directory", path)
	}
	return filepath.Join(gitDir, "logs", "HEAD")
}

// ageReflog rewrites the time inside every entry of the worktree's HEAD reflog
// to at, then sets the FILE's modification time to now: what `git gc` in the
// main repository leaves behind, a file just rewritten whose entries are old.
func ageReflog(t *testing.T, path string, at time.Time) string {
	t.Helper()
	log := reflogOf(t, path)
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("read reflog: %v", err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		header, msg, hasMsg := strings.Cut(line, "\t")
		j := strings.LastIndex(header, "> ")
		if j < 0 {
			t.Fatalf("reflog line %q has no ident", line)
		}
		_, zone, ok := strings.Cut(header[j+2:], " ")
		if !ok {
			t.Fatalf("reflog line %q has no zone", line)
		}
		line = header[:j+2] + strconv.FormatInt(at.Unix(), 10) + " " + zone
		if hasMsg {
			line += "\t" + msg
		}
		out = append(out, line)
	}
	if err := os.WriteFile(log, []byte(strings.Join(out, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write reflog: %v", err)
	}
	now := time.Now()
	if err := os.Chtimes(log, now, now); err != nil {
		t.Fatalf("chtimes reflog: %v", err)
	}
	return log
}

// stubProcessScan replaces the process scan for one test.
func stubProcessScan(t *testing.T, scan func(context.Context, []string) ([]string, error)) {
	t.Helper()
	prev := processCwdsWithinFn
	processCwdsWithinFn = scan
	t.Cleanup(func() { processCwdsWithinFn = prev })
}

func noProcessInside(context.Context, []string) ([]string, error) { return nil, nil }

// ─── the fence: registered sessions and commands ────────────────────────────

func TestRemoveWorktreeIsBusyWhileASessionIsRegisteredInTheFeatureFolder(t *testing.T) {
	fx, created := busyFixture(t, "feature/busy-session")
	ctx := context.Background()
	featureDir := filepath.Dir(created.Path)
	if err := registerLiveWorkDir("t111-s1", featureDir); err != nil {
		t.Fatalf("register: %v", err)
	}
	t.Cleanup(func() { releaseLiveWorkDir("t111-s1") })

	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusySession)
	assertWorktreeIntact(t, created.Path)

	releaseLiveWorkDir("t111-s1")
	res, err = removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree after the release: %v", err)
	}
	assertRemoved(t, res, created.Path)
}

func TestRemoveWorktreeIsBusyWhileACommandIsRegisteredInTheWorktree(t *testing.T) {
	fx, created := busyFixture(t, "feature/busy-command")
	key := liveWorkDirCommandKey("cmd-1")
	if !strings.HasPrefix(key, liveWorkDirCommandPrefix) {
		t.Fatalf("command key %q lost its prefix", key)
	}
	if err := registerLiveWorkDir(key, filepath.Join(created.Path, "src")); err != nil {
		t.Fatalf("register: %v", err)
	}
	t.Cleanup(func() { releaseLiveWorkDir(key) })

	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusyCommand)
	assertWorktreeIntact(t, created.Path)
}

// A directory OUTSIDE the feature folder, even beside it, is not in use.
func TestRemoveWorktreeIgnoresARegistrationOutsideTheFeatureFolder(t *testing.T) {
	fx, created := busyFixture(t, "feature/busy-elsewhere")
	if err := registerLiveWorkDir("t111-s-root", fx.MainRepo); err != nil {
		t.Fatalf("register: %v", err)
	}
	t.Cleanup(func() { releaseLiveWorkDir("t111-s-root") })
	// A sibling feature folder whose name starts with this one's.
	sibling := filepath.Dir(created.Path) + "x"
	if err := registerLiveWorkDir("t111-s-sibling", sibling); err != nil {
		t.Fatalf("register: %v", err)
	}
	t.Cleanup(func() { releaseLiveWorkDir("t111-s-sibling") })

	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoved(t, res, created.Path)
}

// ─── the tracked cwd ────────────────────────────────────────────────────────

func TestRemoveWorktreeIsBusyWhileTheTrackedCwdIsInsideAndNeverRefreshesIt(t *testing.T) {
	resetTrackedCwds()
	t.Cleanup(resetTrackedCwds)
	fx, created := busyFixture(t, "feature/busy-tracked")
	scope := cwdScope{executionID: "exec-busy-tracked"}
	setTrackedCwd(scope, created.Path)
	key := scope.keys()[0]
	// Back-dated, so a refresh by the check would show.
	old := time.Now().Add(-30 * time.Minute)
	trackedCwdLock.Lock()
	trackedCwds[key].lastAccess = old
	trackedCwdLock.Unlock()

	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusyRecentCwd)
	assertWorktreeIntact(t, created.Path)
	trackedCwdLock.Lock()
	got := trackedCwds[key].lastAccess
	trackedCwdLock.Unlock()
	if !got.Equal(old) {
		t.Fatalf("the busy check refreshed the tracked cwd's lastAccess: %s, want %s", got, old)
	}
}

func TestTrackedCwdsWithinReadsEveryScopeWithoutRefreshingAny(t *testing.T) {
	resetTrackedCwds()
	t.Cleanup(resetTrackedCwds)
	base := tempRootDir(t)
	inside := filepath.Join(base, "aixwt", "f-aabbccddeeff", "repo-abcdef")
	setTrackedCwd(cwdScope{sessionID: "sess-x"}, inside)
	old := time.Now().Add(-45 * time.Minute)
	trackedCwdLock.Lock()
	for _, e := range trackedCwds {
		e.lastAccess = old
	}
	trackedCwdLock.Unlock()

	if !trackedCwdsWithin(filepath.Join(base, "aixwt", "f-aabbccddeeff")) {
		t.Fatal("a tracked cwd inside the folder was not seen")
	}
	if trackedCwdsWithin(filepath.Join(base, "aixwt", "f-aabbccddeefe")) {
		t.Fatal("a tracked cwd in another folder was seen")
	}
	if trackedCwdsWithin("") {
		t.Fatal("no folder holds nothing")
	}
	trackedCwdLock.Lock()
	defer trackedCwdLock.Unlock()
	for k, e := range trackedCwds {
		if !e.lastAccess.Equal(old) {
			t.Fatalf("scope %q was refreshed by a read-only check", k)
		}
	}
}

// ─── the fence against starts, held while a removal runs ───────────────────

// While a removal holds the fence, a session or command starting inside the
// feature folder is refused and runs nothing; one outside starts. After the
// removal returns, the fence is gone and both start.
func TestRemoveWorktreeFenceRefusesStartsInsideTheFolderWhileItRuns(t *testing.T) {
	helperFakeKeepAwake(t)
	prevLedger := globalSpawnLedger
	globalSpawnLedger = newTestLedger(t, t.TempDir(), "boot-fence")
	t.Cleanup(func() { globalSpawnLedger = prevLedger })

	fx, created := busyFixture(t, "feature/fenced")
	// Uncommitted work, so the removal ends KEPT and the folder stays for the
	// starts that follow it.
	wtWrite(t, filepath.Join(created.Path, "wip.txt"), "work in progress\n")

	entered := make(chan struct{})
	resume := make(chan struct{})
	prevHook := worktreeRemoveAfterBusyCheck
	worktreeRemoveAfterBusyCheck = func() {
		close(entered)
		<-resume
	}
	t.Cleanup(func() { worktreeRemoveAfterBusyCheck = prevHook })

	type answer struct {
		res worktreeRemoveResult
		err error
	}
	done := make(chan answer, 1)
	go func() {
		res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
		done <- answer{res, err}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Minute):
		t.Fatal("the removal never reached its fence")
	}
	resumed := false
	t.Cleanup(func() {
		if !resumed {
			close(resume)
		}
	})

	// A session starting inside: refused, with nothing recorded anywhere.
	err := beginSessionSpawn("t111-fence-sess", nil, created.Path)
	var fenced *featureFolderFencedError
	if !errors.As(err, &fenced) {
		t.Fatalf("beginSessionSpawn inside a fenced folder = %v, want the fence refusal", err)
	}
	if !strings.Contains(err.Error(), "Computer Maintenance is removing") || !strings.Contains(err.Error(), filepath.Dir(created.Path)) {
		t.Fatalf("the refusal %q must name the folder and say Computer Maintenance is removing it", err)
	}
	if _, ok := liveWorkDirOf("t111-fence-sess"); ok {
		t.Fatal("a refused start left a registration")
	}
	if globalSpawnLedger.HasLiveSession("t111-fence-sess") {
		t.Fatal("a refused start reached the spawn ledger")
	}
	abortSessionSpawn("t111-fence-sess") // the caller's failed-start cleanup is harmless

	// A command starting inside: refused before it runs, and nothing walks
	// the folder for its artifacts either. The upload scan follows every
	// command, a failed one included; for a refused one it picks no root at
	// all, not even the configured directory it would fall back to.
	probe := filepath.Join(created.Path, "probe-inside")
	uploads := &Config{EnableFileUpload: true, WorkingDirectory: fx.Root}
	insideCmd := commandMsg{
		ID: "fence-cmd", Command: "git", Args: []string{"init", "-q", "probe-inside"},
		Cwd: created.Path, TimeoutMs: 60000,
	}
	_, ranIn, err := executeTerminalCommand(nil, insideCmd)
	if !errors.As(err, &fenced) {
		t.Fatalf("executeTerminalCommand inside a fenced folder = %v, want the fence refusal", err)
	}
	if root, scan := commandArtifactScanRoot(uploads, insideCmd, ranIn, err); scan || root.path != "" {
		t.Fatalf("the upload scan of a refused command would walk %q (scan %v), want no walk at all", root.path, scan)
	}
	if _, serr := os.Stat(probe); !os.IsNotExist(serr) {
		t.Fatalf("a refused command ran: %v", serr)
	}

	// Outside the folder, both start.
	if err := beginSessionSpawn("t111-outside-sess", nil, fx.MainRepo); err != nil {
		t.Fatalf("beginSessionSpawn outside the folder: %v", err)
	}
	if dir, ok := liveWorkDirOf("t111-outside-sess"); !ok || pathIdentityKey(dir) != pathIdentityKey(fx.MainRepo) {
		t.Fatalf("outside-sess registered %q (%v), want %q", dir, ok, fx.MainRepo)
	}
	abortSessionSpawn("t111-outside-sess")
	if _, ok := liveWorkDirOf("t111-outside-sess"); ok {
		t.Fatal("an aborted spawn of a session that never ran kept its registration")
	}
	outsideCmd := commandMsg{
		ID: "outside-cmd", Command: "git", Args: []string{"init", "-q", "probe-outside"},
		Cwd: fx.Base, TimeoutMs: 60000,
	}
	_, outsideRanIn, err := executeTerminalCommand(nil, outsideCmd)
	if err != nil {
		t.Fatalf("executeTerminalCommand outside the folder: %v", err)
	}
	if _, serr := os.Stat(filepath.Join(fx.Base, "probe-outside")); serr != nil {
		t.Fatalf("the command outside the folder did not run: %v", serr)
	}
	// …and its upload scan walks where it ran, as before.
	if root, scan := commandArtifactScanRoot(uploads, outsideCmd, outsideRanIn, err); !scan ||
		root.path != commandUploadScanRoot(uploads, cwdScopeFor(outsideCmd), outsideRanIn).path {
		t.Fatalf("the upload scan of a command that ran = %q (scan %v), want the root it always had", root.path, scan)
	}

	resumed = true
	close(resume)
	var got answer
	select {
	case got = <-done:
	case <-time.After(2 * time.Minute):
		t.Fatal("the removal never returned")
	}
	if got.err != nil {
		t.Fatalf("removeWorktree: %v", got.err)
	}
	if !got.res.Kept || got.res.KeptReason != keptReasonUncommittedWork {
		t.Fatalf("res = %+v, want kept %q", got.res, keptReasonUncommittedWork)
	}
	if n := fencedFeatureFolderCount(); n != 0 {
		t.Fatalf("the removal returned still holding %d fence(s)", n)
	}

	// The fence is gone: both start inside now.
	if err := beginSessionSpawn("t111-fence-sess", nil, created.Path); err != nil {
		t.Fatalf("beginSessionSpawn after the removal: %v", err)
	}
	abortSessionSpawn("t111-fence-sess")
	if _, _, err := executeTerminalCommand(nil, commandMsg{
		ID: "fence-cmd-2", Command: "git", Args: []string{"init", "-q", "probe-inside"},
		Cwd: created.Path, TimeoutMs: 60000,
	}); err != nil {
		t.Fatalf("executeTerminalCommand after the removal: %v", err)
	}
	if _, serr := os.Stat(probe); serr != nil {
		t.Fatalf("the command after the removal did not run: %v", serr)
	}
}

// The command's registration is released when it returns.
func TestExecuteTerminalCommandReleasesItsRegistrationOnReturn(t *testing.T) {
	base := tempRootDir(t)
	before := liveWorkDirKeys()
	if _, _, err := executeTerminalCommand(nil, commandMsg{
		ID: "released-cmd", Command: "git", Args: []string{"init", "-q", "probe"},
		Cwd: base, TimeoutMs: 60000,
	}); err != nil {
		t.Fatalf("executeTerminalCommand: %v", err)
	}
	assertNoNewLiveWorkDirs(t, before)
}

// The upload scan after an execute command walks the root commandUploadScanRoot
// picks whatever the outcome, a failed command included (its screenshot is the
// one most wanted), except for a command the feature-folder fence refused:
// that one ran nothing, in a folder a removal is deleting, and walks nothing.
func TestCommandArtifactScanRootSkipsOnlyAFenceRefusal(t *testing.T) {
	resetTrackedCwds()
	t.Cleanup(resetTrackedCwds)
	cfg := &Config{EnableFileUpload: true, WorkingDirectory: "C:/work"}
	cmd := commandMsg{ID: "scan-root", Command: "npm", Args: []string{"test"},
		Cwd: "C:/work/aixwt/feature-aabbccddeeff/repo-a1b2c3"}
	refusal := &featureFolderFencedError{Folder: "C:/work/aixwt/feature-aabbccddeeff", Dir: cmd.Cwd}
	cases := []struct {
		name string
		err  error
		scan bool
	}{
		{"a command that ran", nil, true},
		{"a command that failed", errors.New("exit status 1"), true},
		{"a command the fence refused", refusal, false},
		{"a fence refusal, wrapped", fmt.Errorf("starting it: %w", refusal), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ranIn := workFolder{path: cmd.Cwd}
			root, scan := commandArtifactScanRoot(cfg, cmd, ranIn, tc.err)
			if scan != tc.scan {
				t.Fatalf("scan = %v, want %v", scan, tc.scan)
			}
			want := ""
			if tc.scan {
				want = commandUploadScanRoot(cfg, cwdScopeFor(cmd), ranIn).path
			}
			if root.path != want {
				t.Fatalf("root = %q, want %q", root.path, want)
			}
		})
	}
}

// A second removal of the same feature folder, while the first one runs,
// answers busy `command`.
func TestRemoveWorktreeIsBusyWhileAnotherRemovalHoldsTheFolder(t *testing.T) {
	fx, created := busyFixture(t, "feature/double-remove")
	release, hit, ok := fenceFeatureFolder(filepath.Dir(created.Path))
	if !ok {
		t.Fatalf("the first fence was refused: %s", hit)
	}
	t.Cleanup(release)
	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Busy || res.BusyReason != worktreeBusyCommand || res.Removed || res.Kept {
		t.Fatalf("res = %+v, want busy %q", res, worktreeBusyCommand)
	}
	assertWorktreeIntact(t, created.Path)
	release()
	release() // idempotent
	if n := fencedFeatureFolderCount(); n != 0 {
		t.Fatalf("%d fence(s) left after the release", n)
	}
}

// The second check runs immediately before the delete: something that began
// using the folder during the proofs stops it there.
func TestRemoveWorktreeChecksAgainImmediatelyBeforeTheDelete(t *testing.T) {
	resetTrackedCwds()
	t.Cleanup(resetTrackedCwds)
	fx, created := busyFixture(t, "feature/second-check")
	prevHook := worktreeRemoveAfterBusyCheck
	worktreeRemoveAfterBusyCheck = func() {
		// A command `cd`s into the worktree while the proofs run.
		setTrackedCwd(cwdScope{executionID: "exec-late"}, created.Path)
	}
	t.Cleanup(func() { worktreeRemoveAfterBusyCheck = prevHook })

	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusyRecentCwd)
	if !hasCheck(res, "folder_not_in_use") || hasCheck(res, "folder_not_in_use_before_delete") {
		t.Fatalf("res.ChecksPassed = %v, want the first check passed and the second not", res.ChecksPassed)
	}
	assertWorktreeIntact(t, created.Path)
}

// ─── the idle proofs (minIdleMs) ────────────────────────────────────────────

const busyTestMinIdleMs = 3600000 // one hour, the shortest the pass sends

func TestRemoveWorktreeIsBusyRightAfterAGitCommit(t *testing.T) {
	fx, created := busyFixture(t, "feature/just-committed")
	ctx := context.Background()
	wtWrite(t, filepath.Join(created.Path, "work.txt"), "committed just now\n")
	wtMustGit(t, created.Path, "add", "-A")
	wtMustGit(t, created.Path, "commit", "-m", "just now")

	req := fx.removeReq(fx.wtPath("demo"))
	req.MinIdleMs = busyTestMinIdleMs
	res, err := removeWorktree(ctx, req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusyRecentGitActivity)
	if res.BusyObservedAgeMs < 0 || res.BusyObservedAgeMs >= 60000 {
		t.Fatalf("busyObservedAgeMs = %d, want under a minute for a commit just made", res.BusyObservedAgeMs)
	}
	assertWorktreeIntact(t, created.Path)

	// The same removal without the idle window removes it: the commit is on
	// the worktree's own branch.
	res, err = removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree without minIdleMs: %v", err)
	}
	assertRemoved(t, res, created.Path)
}

// `git gc` in the main repository rewrites every linked worktree's
// `logs/HEAD`: the file is new, its entries are not. Only the time INSIDE the
// last entry counts.
func TestRemoveWorktreeReadsTheReflogEntryTimeNotTheFileTime(t *testing.T) {
	fx, created := busyFixture(t, "feature/old-reflog")
	ageReflog(t, created.Path, time.Now().Add(-2*time.Hour))

	req := fx.removeReq(fx.wtPath("demo"))
	req.MinIdleMs = busyTestMinIdleMs
	res, err := removeWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoved(t, res, created.Path)
}

func TestRemoveWorktreeTakesALastReflogLineThatDoesNotParseAsNoEvidence(t *testing.T) {
	fx, created := busyFixture(t, "feature/garbled-reflog")
	// Recent entries, then a last line that is not one.
	log := reflogOf(t, created.Path)
	f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("this is not a reflog entry > 99 +0000\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	req := fx.removeReq(fx.wtPath("demo"))
	req.MinIdleMs = busyTestMinIdleMs
	res, err := removeWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoved(t, res, created.Path)
}

func TestRemoveWorktreeIsBusyWhileADirtyFileWasEditedRecently(t *testing.T) {
	fx, created := busyFixture(t, "feature/recent-edit")
	ageReflog(t, created.Path, time.Now().Add(-2*time.Hour))
	readme := filepath.Join(created.Path, "README.md")
	wtWrite(t, readme, "edited just now\n")

	req := fx.removeReq(fx.wtPath("demo"))
	req.MinIdleMs = busyTestMinIdleMs
	res, err := removeWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusyRecentEdit)
	if res.BusyObservedAgeMs < 0 || res.BusyObservedAgeMs >= 60000 {
		t.Fatalf("busyObservedAgeMs = %d, want under a minute for an edit just made", res.BusyObservedAgeMs)
	}
	assertWorktreeIntact(t, created.Path)

	// Edited two hours ago: no longer in progress, and kept for its owner as
	// it always was.
	then := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(readme, then, then); err != nil {
		t.Fatal(err)
	}
	res, err = removeWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Kept || res.KeptReason != keptReasonUncommittedWork || res.Busy {
		t.Fatalf("res = %+v, want kept %q", res, keptReasonUncommittedWork)
	}
	if _, err := os.Stat(readme); err != nil {
		t.Fatalf("the uncommitted file was deleted: %v", err)
	}
}

// A dirty file stamped far ahead of now (an archive's stored time, a share
// whose server clock runs ahead) says nothing about when it changed. It is no
// evidence of an edit: the tree is kept for its owner, as without minIdleMs,
// not answered busy on every pass until that date comes. A stamp a little
// ahead is clocks that disagree, and still reads as an edit made now.
func TestRemoveWorktreeTakesAFarFutureFileTimeAsNoEvidence(t *testing.T) {
	fx, created := busyFixture(t, "feature/future-edit")
	ageReflog(t, created.Path, time.Now().Add(-2*time.Hour))
	readme := filepath.Join(created.Path, "README.md")
	wtWrite(t, readme, "stamped a month ahead\n")
	ahead := time.Now().Add(30 * 24 * time.Hour)
	if err := os.Chtimes(readme, ahead, ahead); err != nil {
		t.Fatal(err)
	}

	req := fx.removeReq(fx.wtPath("demo"))
	req.MinIdleMs = busyTestMinIdleMs
	res, err := removeWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Kept || res.KeptReason != keptReasonUncommittedWork || res.Busy {
		t.Fatalf("res = %+v, want kept %q: a time a month ahead is no edit", res, keptReasonUncommittedWork)
	}

	soon := time.Now().Add(time.Minute)
	if err := os.Chtimes(readme, soon, soon); err != nil {
		t.Fatal(err)
	}
	res, err = removeWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusyRecentEdit)
	assertWorktreeIntact(t, created.Path)
}

// The first porcelain entry of an unstaged change starts with a SPACE
// (` M a.txt`), and a path with a space is C-quoted. A trimmed read shifts the
// first, and a read that keeps the quotes misses the second; either way the
// edit would not be seen.
func TestRemoveWorktreeSeesAnUnstagedFirstEntryAndAQuotedPath(t *testing.T) {
	fx, created := busyFixture(t, "feature/porcelain")
	for _, name := range []string{"a.txt", "with space.txt"} {
		wtWrite(t, filepath.Join(created.Path, name), "committed\n")
	}
	wtMustGit(t, created.Path, "add", "-A")
	wtMustGit(t, created.Path, "commit", "-m", "two tracked files")
	ageReflog(t, created.Path, time.Now().Add(-2*time.Hour))

	req := fx.removeReq(fx.wtPath("demo"))
	req.MinIdleMs = busyTestMinIdleMs
	for _, name := range []string{"a.txt", "with space.txt"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(created.Path, name)
			wtWrite(t, path, "edited just now\n")
			t.Cleanup(func() { wtMustGit(t, created.Path, "checkout", "--", name) })
			state, err := wtReadState(context.Background(), created.Path)
			if err != nil {
				t.Fatalf("wtReadState: %v", err)
			}
			if len(state.DirtyPaths) != 1 || !strings.HasPrefix(state.DirtyPaths[0], " M ") {
				t.Fatalf("DirtyPaths = %q, want the one unstaged entry with its leading space", state.DirtyPaths)
			}
			res, err := removeWorktree(context.Background(), req)
			if err != nil {
				t.Fatalf("removeWorktree: %v", err)
			}
			assertRemoveBusy(t, res, worktreeBusyRecentEdit)
		})
	}
	assertWorktreeIntact(t, created.Path)
}

// Without minIdleMs (a feature delete, the owner's routes) neither idle proof
// runs: a commit just made and a file just edited do not hold the removal.
func TestRemoveWorktreeRunsNoIdleProofWithoutMinIdle(t *testing.T) {
	fx, created := busyFixture(t, "feature/no-idle-proof")
	wtWrite(t, filepath.Join(created.Path, "README.md"), "edited just now\n")
	req := fx.removeReq(fx.wtPath("demo"))
	req.DiscardChanges = true
	res, err := removeWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoved(t, res, created.Path)
	if !res.ChangesDiscarded {
		t.Fatalf("res = %+v, want the discarded changes reported", res)
	}
}

// ─── timeouts ───────────────────────────────────────────────────────────────

func TestRemoveWorktreeAnswersAStateReadThatTimedOutAsBusy(t *testing.T) {
	fx, created := busyFixture(t, "feature/state-timeout")
	prev := removeWorktreeReadState
	t.Cleanup(func() { removeWorktreeReadState = prev })

	removeWorktreeReadState = func(context.Context, string) (wtWorktreeState, error) {
		return wtWorktreeState{}, &wtGitError{Args: []string{"status"}, Err: context.DeadlineExceeded, TimedOut: true}
	}
	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusyStatusTimeout)
	assertWorktreeIntact(t, created.Path)

	// Any other failure still keeps it for a person, as before.
	removeWorktreeReadState = func(context.Context, string) (wtWorktreeState, error) {
		return wtWorktreeState{}, &wtGitError{Args: []string{"status"}, Stderr: "fatal: index file corrupt", Err: errors.New("exit status 128")}
	}
	res, err = removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Kept || res.KeptReason != keptReasonStateUnreadable || res.Busy {
		t.Fatalf("res = %+v, want kept %q", res, keptReasonStateUnreadable)
	}
	assertWorktreeIntact(t, created.Path)
}

// A `git worktree list` that ran out of time is not "not registered": git said
// nothing. Driven with real git and a context that has already ended.
func TestRemoveWorktreeAnswersAWorktreeListThatTimedOutAsBusy(t *testing.T) {
	stubProcessScan(t, noProcessInside)
	fx, created := busyFixture(t, "feature/list-timeout")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusyStatusTimeout)
	if hasCheck(res, "registered_admin_dir") {
		t.Fatalf("res.ChecksPassed = %v, the registration proof did not pass", res.ChecksPassed)
	}
	assertWorktreeIntact(t, created.Path)
}

// endContextBefore ends a removal's command context (cancel) immediately
// before its check named check runs (worktreeRemoveBeforeCheck), so that
// check's own git calls run out of time.
func endContextBefore(t *testing.T, check string, cancel context.CancelFunc) {
	t.Helper()
	prev := worktreeRemoveBeforeCheck
	worktreeRemoveBeforeCheck = func(c string) {
		if c == check {
			cancel()
		}
	}
	t.Cleanup(func() { worktreeRemoveBeforeCheck = prev })
}

// A git call of the proofs that ran out of time proved nothing either way, so
// the removal answers busy `status_timeout`, asked again later. It is never
// kept for a person on a question git did not answer. Each proof runs on real
// git, with the command's context ending right before it. The worktree has a
// submodule, so the submodule proofs run git too.
func TestRemoveWorktreeAnswersAProofThatTimedOutAsBusy(t *testing.T) {
	cases := []struct {
		name    string
		check   string
		discard bool
	}{
		{"the operation markers", "no_operation_in_progress", false},
		{"the unmerged entries", "no_unmerged_paths", false},
		{"the submodules", "submodules_pushed_and_clean", false},
		{"the unpushed commits", "nothing_unpushed", false},
		{"a confirmed delete's submodule commits", "submodule_commits_pushed", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sw := newSubmoduleWorktree(t, "feature/proof-timeout")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			endContextBefore(t, tc.check, cancel)
			req := sw.fx.removeReq(sw.fx.wtPath("demo"))
			req.DiscardChanges = tc.discard
			res, err := removeWorktree(ctx, req)
			if err != nil {
				t.Fatalf("removeWorktree: %v", err)
			}
			assertRemoveBusy(t, res, worktreeBusyStatusTimeout)
			if hasCheck(res, tc.check) {
				t.Fatalf("res.ChecksPassed = %v: %s passed on a context that had ended", res.ChecksPassed, tc.check)
			}
			if !strings.Contains(res.Detail, "timed out") {
				t.Fatalf("res.Detail = %q, want it to say git timed out", res.Detail)
			}
			assertWorktreeIntact(t, sw.path)
		})
	}
}

// A confirmed feature delete skips the unpushed proof; its unpushed read only
// tells the report whether commits go with the folder. A read that ran out of
// its own time reports that they may have, and the delete goes on: it is no
// proof, so it is not answered busy. The removal's own time is still running
// here; once that has run out, the check before the delete answers busy
// instead (TestRemoveWorktreeIsBusyWhenItsTimeRunsOutBeforeTheLastCheck).
func TestRemoveWorktreeDiscardChangesGoesOnWhenItsUnpushedReadTimesOut(t *testing.T) {
	fx, created := busyFixture(t, "feature/discard-read-timeout")
	prev := removeWorktreeUnpushedCommits
	removeWorktreeUnpushedCommits = func(context.Context, string, string, string) (bool, []string, error) {
		return true, nil, &wtGitError{Args: []string{"rev-list"}, Err: context.DeadlineExceeded, TimedOut: true}
	}
	t.Cleanup(func() { removeWorktreeUnpushedCommits = prev })
	req := fx.removeReq(fx.wtPath("demo"))
	req.DiscardChanges = true
	res, err := removeWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoved(t, res, created.Path)
	if !res.ChangesDiscarded || !hasCheck(res, "changes_discarded_on_request") {
		t.Fatalf("res = %+v, want the delete done, reporting what it could not read as discarded", res)
	}
}

// The check before the delete runs only inside the removal's time. Once the
// command's context has ended the server has stopped waiting, and on Windows
// the check reads nothing that context bounds, so it would pass and the
// delete would start unseen. So an ended context is answered busy
// `status_timeout` on every build, and nothing is deleted. The process scan is
// stubbed to pass, as Windows' absent scan does, so this means the same on
// every build.
func TestRemoveWorktreeIsBusyWhenItsTimeRunsOutBeforeTheLastCheck(t *testing.T) {
	stubProcessScan(t, noProcessInside)
	for _, discard := range []bool{false, true} {
		t.Run("discardChanges="+strconv.FormatBool(discard), func(t *testing.T) {
			fx, created := busyFixture(t, "feature/time-ran-out")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			endContextBefore(t, "folder_not_in_use_before_delete", cancel)
			req := fx.removeReq(fx.wtPath("demo"))
			req.DiscardChanges = discard
			res, err := removeWorktree(ctx, req)
			if err != nil {
				t.Fatalf("removeWorktree: %v", err)
			}
			assertRemoveBusy(t, res, worktreeBusyStatusTimeout)
			lastProof := "nothing_unpushed"
			if discard {
				lastProof = "changes_discarded_on_request"
			}
			if !hasCheck(res, lastProof) || hasCheck(res, "folder_not_in_use_before_delete") {
				t.Fatalf("res.ChecksPassed = %v, want every proof passed and the check before the delete not", res.ChecksPassed)
			}
			assertWorktreeIntact(t, created.Path)
		})
	}
}

// A local rescue whose git ran out of time is answered busy `status_timeout`,
// never kept `rescue_failed`: git said nothing, so it is no evidence the
// commits cannot be saved, and a kept folder waits for a person. Real git: a
// detached companion holds a commit that is nowhere else, and the removal's
// time runs out right after the unpushed proof found it, so the rescue's own
// calls run out of time. Asked again with time left, it is rescued and
// removed.
func TestRemoveWorktreeAnswersARescueThatTimedOutAsBusy(t *testing.T) {
	fx := newWorktreeFixture(t)
	companion, sha := fx.detachedCompanionWithACommit(t, "feature/rescue-timeout", "only-here.txt")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	prev := removeWorktreeUnpushedCommits
	removeWorktreeUnpushedCommits = func(c context.Context, path, remote, defaultBranch string) (bool, []string, error) {
		unpushed, sample, err := prev(c, path, remote, defaultBranch)
		cancel() // the removal's time runs out right after the proof answered
		return unpushed, sample, err
	}
	t.Cleanup(func() { removeWorktreeUnpushedCommits = prev })

	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("lib")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusyStatusTimeout)
	if res.RescueOutcome != "" || hasCheck(res, "rescue_branch_created") {
		t.Fatalf("res = %+v, want no rescue claimed", res)
	}
	if !strings.Contains(res.Detail, "rescue branch") || !strings.Contains(res.Detail, "timed out") {
		t.Fatalf("res.Detail = %q, want it to say the rescue's git timed out", res.Detail)
	}
	assertWorktreeIntact(t, companion)
	if refs := wtMustGit(t, fx.MainRepo, "for-each-ref", "--format=%(refname)", "refs/heads/aix/rescue"); refs != "" {
		t.Fatalf("a rescue that timed out left %q", refs)
	}

	removeWorktreeUnpushedCommits = prev
	again, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("lib")))
	if err != nil {
		t.Fatalf("removeWorktree again: %v", err)
	}
	if !again.Removed || again.RescueOutcome != rescueOutcomeBranchCreated {
		t.Fatalf("again = %+v, want rescued (%q) and removed", again, rescueOutcomeBranchCreated)
	}
	if held := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/"+again.RescueBranch); held != sha {
		t.Fatalf("%s is at %s, want the companion's own commit %s", again.RescueBranch, held, sha)
	}
}

// timeOutReadStateCall makes the state read's value call whose subcommand is
// sub (`rev-parse`, `symbolic-ref` or `rev-list`) answer as a call that ran
// out of time; every other call still runs on git.
func timeOutReadStateCall(t *testing.T, sub string) {
	t.Helper()
	prev := wtReadStateGit
	wtReadStateGit = func(ctx context.Context, dir string, args ...string) (string, error) {
		if len(args) > 0 && args[0] == sub {
			return "", &wtGitError{Args: args, Err: context.DeadlineExceeded, TimedOut: true}
		}
		return prev(ctx, dir, args...)
	}
	t.Cleanup(func() { wtReadStateGit = prev })
}

// The state read that ensure, a companion's update, the inventory and the
// root restore make reports what it could read: a HEAD, branch or count read
// that ran out of time leaves Head empty, Detached set or no counts, as any
// other failure of those reads always has. Only a removal's read fails on a
// HEAD or branch read that ran out of time (wtReadStateStrict), because a
// removal decides from them; the count is no evidence there either.
func TestWtReadStateReportsWhatItReadAndOnlyTheRemovalsReadFailsOnATimeout(t *testing.T) {
	_, created := busyFixture(t, "feature/state-timeouts")
	ctx := context.Background()
	wtMustGit(t, created.Path, "branch", "--set-upstream-to=origin/main")
	full, err := wtReadState(ctx, created.Path)
	if err != nil || full.Head == "" || full.Branch == "" || full.Detached || !full.HasUpstream {
		t.Fatalf("fixture: state = %+v, %v; want a head, a branch and an upstream", full, err)
	}
	cases := []struct {
		name        string
		sub         string
		strictFails bool
		reported    func(wtWorktreeState) bool
	}{
		{"HEAD", "rev-parse", true, func(st wtWorktreeState) bool {
			return st.Head == "" && st.Branch == full.Branch
		}},
		{"the branch", "symbolic-ref", true, func(st wtWorktreeState) bool {
			return st.Branch == "" && st.Detached && st.Head == full.Head
		}},
		{"the ahead/behind count", "rev-list", false, func(st wtWorktreeState) bool {
			return !st.HasUpstream && st.Ahead == 0 && st.Behind == 0 && st.Branch == full.Branch && st.Head == full.Head
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			timeOutReadStateCall(t, tc.sub)
			st, err := wtReadState(ctx, created.Path)
			if err != nil || !tc.reported(st) {
				t.Fatalf("wtReadState with %s timed out = %+v, %v; want what it could read, and no error", tc.sub, st, err)
			}
			strict, serr := wtReadStateStrict(ctx, created.Path)
			if tc.strictFails && !wtGitTimedOut(serr) {
				t.Fatalf("wtReadStateStrict with %s timed out = %+v, %v; want the timeout", tc.sub, strict, serr)
			}
			if !tc.strictFails && (serr != nil || !tc.reported(strict)) {
				t.Fatalf("wtReadStateStrict with %s timed out = %+v, %v; want no counts, and no error", tc.sub, strict, serr)
			}
		})
	}
}

// An ensure is not failed for a count it could not take: the worktree it has
// just created and registered is reported with no counts, as when its branch
// has no upstream.
func TestEnsureWorktreeReportsNoCountsWhenItsCountTimesOut(t *testing.T) {
	fx := newWorktreeFixture(t)
	timeOutReadStateCall(t, "rev-list")
	res, err := ensureWorktree(context.Background(), fx.ensureReq("feature/count-timeout"))
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if !res.Created || !res.Registered || res.Branch != "feature/count-timeout" || res.Head == "" {
		t.Fatalf("res = %+v, want the worktree created and reported", res)
	}
	if res.HasUpstream || res.Ahead != 0 || res.Behind != 0 {
		t.Fatalf("res = %+v, want no counts", res)
	}
}

// A pin read that ran out of time is not "no pin". It is returned as the
// timeout, so the removal answers busy rather than keeping the folder on a pin
// it never read. An ordinary miss is still no pin.
func TestSubmodulePinReadsReturnATimeoutRatherThanNoPin(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/pin-timeout")
	ctx := context.Background()
	adminDir, err := wtAdminDir(ctx, sw.fx.MainRepo, sw.path)
	if err != nil {
		t.Fatalf("wtAdminDir: %v", err)
	}
	dirs, _, err := findSubmoduleGitDirs(adminDir)
	if err != nil || len(dirs) != 1 {
		t.Fatalf("submodule repositories = %+v (%v), want one", dirs, err)
	}
	sub := dirs[0]
	src := submodulePinSource{MainRepo: sw.fx.MainRepo, Remote: "origin", DefaultBranch: sw.fx.Default,
		Head: wtMustGit(t, sw.path, "rev-parse", "HEAD")}
	parent, ok, err := submoduleParentOf(ctx, sub, sw.path, src)
	if err != nil || !ok {
		t.Fatalf("submoduleParentOf = %v, %v; want the main repository", ok, err)
	}
	if pin, err := parent.pinAt(ctx, sub, parent.defaultRef); err != nil || pin == "" {
		t.Fatalf("pinAt(%s) = %q, %v; want the commit the default branch records", parent.defaultRef, pin, err)
	}
	if pin, err := parent.pinAt(ctx, sub, "refs/remotes/origin/no-such-branch"); err != nil || pin != "" {
		t.Fatalf("pinAt of a branch that does not exist = %q, %v; want no pin and no error", pin, err)
	}
	if base, err := parent.mergeBase(ctx); err != nil || base == "" {
		t.Fatalf("mergeBase = %q, %v; want the merge base", base, err)
	}

	ended, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := submoduleParentOf(ended, sub, sw.path, src); !wtGitTimedOut(err) {
		t.Fatalf("submoduleParentOf on an ended context = %v, want the timeout", err)
	}
	if _, err := parent.pinAt(ended, sub, parent.defaultRef); !wtGitTimedOut(err) {
		t.Fatalf("pinAt on an ended context = %v, want the timeout", err)
	}
	if _, err := parent.mergeBase(ended); !wtGitTimedOut(err) {
		t.Fatalf("mergeBase on an ended context = %v, want the timeout", err)
	}
	if work := wtSubmoduleWork(ended, sw.path, adminDir, src, true); work == nil || !work.TimedOut {
		t.Fatalf("wtSubmoduleWork on an ended context = %+v, want a proof that timed out", work)
	}
}

func TestWtRunGitRawMarksATimedOutCall(t *testing.T) {
	dir := tempRootDir(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := wtRunGitRaw(ctx, dir, wtGitTimeout, nil, "--version")
	if !wtGitTimedOut(err) {
		t.Fatalf("a call on an ended context = %v, want it marked timed out", err)
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("the error %q must say it timed out", err)
	}
	// An ordinary failure is not a timeout: a key nobody set exits 1, inside a
	// repository or not (a terminal-managed run's TEMP is inside a worktree).
	_, err = wtRunGitRaw(context.Background(), dir, wtGitTimeout, nil, "config", "--get", "aix.t1-11.never-set")
	if err == nil || wtGitTimedOut(err) {
		t.Fatalf("reading a key nobody set = %v, want an ordinary failure", err)
	}
	if wtGitTimedOut(nil) {
		t.Fatal("no error is no timeout")
	}
}

// The extra environment sits between the agent's and the headless overlay: it
// reaches git, and the overlay still wins.
func TestWtRunGitRawPassesItsEnvironmentUnderTheOverlay(t *testing.T) {
	dir := tempRootDir(t)
	wtMustGit(t, dir, "init", "-q")
	out, err := wtRunGitRaw(context.Background(), dir, wtGitTimeout,
		[]string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=aix.probe", "GIT_CONFIG_VALUE_0=from-env"},
		"config", "--get", "aix.probe")
	if err != nil {
		t.Fatalf("git config: %v", err)
	}
	if out != "from-env\n" {
		t.Fatalf("stdout = %q, want the value as git wrote it, newline and all", out)
	}
	// GIT_EDITOR is the overlay's too (`true`): asking for an editor of our
	// own must not get one.
	editor, err := wtRunGitRaw(context.Background(), dir, wtGitTimeout,
		[]string{"GIT_EDITOR=an-editor-that-waits"}, "var", "GIT_EDITOR")
	if err != nil {
		t.Fatalf("git var: %v", err)
	}
	if strings.TrimSpace(editor) != "true" {
		t.Fatalf("GIT_EDITOR = %q, the headless overlay must still win", editor)
	}
}

// A timed-out read is never an answer: not "does not exist", not "not an
// ancestor" (a killed process on Windows exits 1).
func TestWtReadersReturnATimeoutRatherThanAnAnswer(t *testing.T) {
	timedOut := func(context.Context, string, ...string) (string, error) {
		return "", &wtGitError{Args: []string{"x"}, Err: errors.New("exit status 1"), TimedOut: true}
	}
	if sha, err := wtRevParseWith(context.Background(), timedOut, "repo", "HEAD"); err == nil || sha != "" {
		t.Fatalf("rev-parse = %q, %v, want the timeout", sha, err)
	}
	if ok, err := wtIsAncestorWith(context.Background(), timedOut, "repo", "a", "b"); err == nil || ok {
		t.Fatalf("is-ancestor = %v, %v, want the timeout", ok, err)
	}
	// An ordinary miss is still an answer.
	repo := tempRootDir(t)
	wtMustGit(t, repo, "init", "-q")
	git := func(_ context.Context, dir string, args ...string) (string, error) { return personsGit(dir, args...) }
	if sha, err := wtRevParseWith(context.Background(), git, repo, "HEAD"); err != nil || sha != "" {
		t.Fatalf("rev-parse of a missing ref = %q, %v, want not found", sha, err)
	}
}

func TestWtUnpushedCommitsReportsATimeout(t *testing.T) {
	_, created := busyFixture(t, "feature/unpushed-timeout")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := wtUnpushedCommits(ctx, created.Path, "origin", "main"); !wtGitTimedOut(err) {
		t.Fatalf("wtUnpushedCommits on an ended context = %v, want a timeout", err)
	}
	if _, err := wtReadState(ctx, created.Path); !wtGitTimedOut(err) {
		t.Fatalf("wtReadState on an ended context = %v, want a timeout", err)
	}
}

// ─── the removal's reads are reads ─────────────────────────────────────────

// gitIndexOf is the index file of the repository whose files are in dir.
func gitIndexOf(t *testing.T, dir string) string {
	t.Helper()
	return filepath.Join(wtMustGit(t, dir, "rev-parse", "--absolute-git-dir"), "index")
}

// No git read a removal makes starts git's file-system monitor in the folder it
// is judging, runs a configured monitor program there, or rewrites an index
// there: every read of an index runs with core.fsmonitor off and no optional
// locks (gitNeverOptions, wtReadOnlyGitEnv), the worktree's status, its
// unmerged entries and each submodule's status alike. Real git, with the
// owner's global core.fsmonitor naming a program that records each run (HOME
// is sandboxed for the whole test binary), and stale stat data in the
// worktree's and the submodule's indexes, which a `git status` taking optional
// locks writes back. Every proof runs, the submodule's included, and the check
// before the delete then holds the removal, so both indexes are still there.
func TestRemoveWorktreeReadsStartNoFSMonitorAndRewriteNoIndex(t *testing.T) {
	resetTrackedCwds()
	t.Cleanup(resetTrackedCwds)
	stubProcessScan(t, noProcessInside)
	sw := newSubmoduleWorktree(t, "feature/read-only-proofs")
	ctx := context.Background()

	// Stale stat data: each index records a time its file no longer has.
	twoHoursAgo := time.Now().Add(-2 * time.Hour)
	for _, f := range []string{filepath.Join(sw.path, "README.md"), filepath.Join(sw.sub, "sub.txt")} {
		if err := os.Chtimes(f, twoHoursAgo, twoHoursAgo); err != nil {
			t.Fatalf("chtimes %s: %v", f, err)
		}
	}
	indexes := map[string][]byte{}
	for _, dir := range []string{sw.path, sw.sub} {
		idx := gitIndexOf(t, dir)
		raw, err := os.ReadFile(idx)
		if err != nil {
			t.Fatalf("read %s: %v", idx, err)
		}
		indexes[idx] = raw
	}

	// A repository of its own, to show git runs the program at all: otherwise
	// nothing below would prove anything.
	control := filepath.Join(sw.fx.Base, "control")
	wtMustGit(t, sw.fx.Base, "init", "-q", control)
	wtConfigRepo(t, control)
	wtWrite(t, filepath.Join(control, "control.txt"), "control\n")
	wtMustGit(t, control, "add", "-A")
	wtMustGit(t, control, "commit", "-q", "-m", "control")

	// The monitor program: it records that it ran, and where.
	monitorDir := filepath.Join(sw.fx.Base, "monitor")
	program := filepath.Join(monitorDir, "fsmonitor.sh")
	ranLog := filepath.Join(monitorDir, "ran.log")
	wtWrite(t, program, "#!/bin/sh\necho \"$PWD\" >> \"$(dirname \"$0\")/ran.log\"\nexit 1\n")
	if err := os.Chmod(program, 0o755); err != nil {
		t.Fatal(err)
	}
	wtMustGit(t, sw.fx.Base, "config", "--global", "core.fsmonitor", filepath.ToSlash(program))
	t.Cleanup(func() {
		_, _ = wtGit(context.Background(), sw.fx.Base, "config", "--global", "--unset", "core.fsmonitor")
	})
	wtMustGit(t, control, "status", "--porcelain")
	if _, err := os.Stat(ranLog); err != nil {
		t.Skipf("this git does not run a core.fsmonitor program (%v), so there is nothing to prove here", err)
	}
	if err := os.Remove(ranLog); err != nil {
		t.Fatal(err)
	}

	// Held by the check before the delete, after every proof.
	prevHook := worktreeRemoveAfterBusyCheck
	worktreeRemoveAfterBusyCheck = func() { setTrackedCwd(cwdScope{executionID: "exec-read-only"}, sw.path) }
	t.Cleanup(func() { worktreeRemoveAfterBusyCheck = prevHook })

	res, err := removeWorktree(ctx, sw.fx.removeReq(sw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusyRecentCwd)
	for _, check := range []string{"no_unmerged_paths", "submodules_pushed_and_clean", "nothing_unpushed"} {
		if !hasCheck(res, check) {
			t.Fatalf("res.ChecksPassed = %v, want %s: every proof must have run", res.ChecksPassed, check)
		}
	}
	if ran, err := os.ReadFile(ranLog); err == nil {
		t.Fatalf("a read of the removal ran the configured fsmonitor program, in:\n%s", ran)
	}
	for idx, before := range indexes {
		after, err := os.ReadFile(idx)
		if err != nil {
			t.Fatalf("read %s: %v", idx, err)
		}
		if !bytes.Equal(after, before) {
			t.Fatalf("a read of the removal rewrote the index %s", idx)
		}
	}
}

// ─── the process scan (every build, through the seam) ──────────────────────

func TestFeatureFolderBusyReadsTheProcessScan(t *testing.T) {
	_, created := busyFixture(t, "feature/scan-seam")
	wt := resolvedWorktreePath{Abs: created.Path}
	featureDir := filepath.Dir(created.Path)

	stubProcessScan(t, func(_ context.Context, dirs []string) ([]string, error) {
		for _, d := range dirs {
			if pathIdentityKey(d) == pathIdentityKey(featureDir) {
				return []string{d}, nil
			}
		}
		t.Fatalf("the scan was asked about %v, not the feature folder %s", dirs, featureDir)
		return nil, nil
	})
	if b := featureFolderBusy(context.Background(), wt, 0); b == nil || b.Reason != worktreeBusyProcessCwd {
		t.Fatalf("busy = %+v, want %q", b, worktreeBusyProcessCwd)
	}

	stubProcessScan(t, func(context.Context, []string) ([]string, error) {
		return nil, errors.New("cannot list processes")
	})
	if b := featureFolderBusy(context.Background(), wt, 0); b == nil || b.Reason != worktreeBusyProbeFailed {
		t.Fatalf("busy = %+v, want %q: a scan that cannot run never fails open", b, worktreeBusyProbeFailed)
	}

	stubProcessScan(t, func(context.Context, []string) ([]string, error) {
		return nil, errProcessScanUnsupported
	})
	if b := featureFolderBusy(context.Background(), wt, 0); b != nil {
		t.Fatalf("busy = %+v, want nothing on a build with no scan", b)
	}
}

func TestBoundedProcessScanFailsWhenTheScanDoesNotFinish(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	_, err := boundedProcessScan(ctx, []string{"/x"}, func(context.Context, *processCwdMatcher) error {
		<-stuck // a system call that never returns, deaf to the context
		return nil
	})
	if err == nil {
		t.Fatal("a scan that never finished passed")
	}
	if _, err := boundedProcessScan(context.Background(), []string{"/x"}, func(context.Context, *processCwdMatcher) error {
		return errors.New("listing processes: denied")
	}); err == nil {
		t.Fatal("a scan that failed passed")
	}
}

func TestProcessCwdMatcherMatchesInsideOnly(t *testing.T) {
	base := tempRootDir(t)
	folder := filepath.Join(base, "aixwt", "f-aabbccddeeff")
	other := filepath.Join(base, "aixwt", "g-aabbccddeeff")
	m := newProcessCwdMatcher([]string{folder, other})
	for _, cwd := range []string{
		filepath.Join(base, "aixwt", "f-aabbccddeeffx"), // a name that only starts the same
		base,
		"relative/path",
		"",
	} {
		if m.inside(cwd) {
			t.Fatalf("%q read as inside", cwd)
		}
		m.mark(cwd)
	}
	if hits := m.hits(); len(hits) != 0 {
		t.Fatalf("hits = %v, want none", hits)
	}
	inside := filepath.Join(folder, "repo-abcdef", "src")
	if !m.inside(inside) {
		t.Fatalf("%q read as outside", inside)
	}
	m.mark(inside)
	if hits := m.hits(); len(hits) != 1 || hits[0] != folder {
		t.Fatalf("hits = %v, want only %s", hits, folder)
	}
}

func TestIsGitFSMonitorDaemonSkipsOnlyTheDaemon(t *testing.T) {
	daemon := [][]string{
		{"git", "fsmonitor--daemon", "run", "--detach"},
		{"/usr/lib/git-core/git", "fsmonitor--daemon", "run"},
		{"/usr/libexec/git-core/git-fsmonitor--daemon", "run"},
	}
	for _, argv := range daemon {
		if !isGitFSMonitorDaemon(argv) {
			t.Errorf("%v not skipped", argv)
		}
	}
	notDaemon := [][]string{
		nil,
		{"git"},
		{"git", "status"},
		{"bash"},
		{"/bin/zsh", "-l"},
		{"node", "fsmonitor--daemon"},
		{"git", "-C", "x", "status", "fsmonitor--daemon"},
	}
	for _, argv := range notDaemon {
		if isGitFSMonitorDaemon(argv) {
			t.Errorf("%v skipped", argv)
		}
	}
}

// ─── the fence API ──────────────────────────────────────────────────────────

func TestFenceFeatureFolderAndRegistrationsExcludeEachOther(t *testing.T) {
	base := tempRootDir(t)
	folder := filepath.Join(base, "aixwt", "f-aabbccddeeff")
	repo := filepath.Join(folder, "repo-abcdef")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}

	// A registration inside refuses the fence, with its kind.
	if err := registerLiveWorkDir("t111-sess-a", repo); err != nil {
		t.Fatal(err)
	}
	if _, hit, ok := fenceFeatureFolder(folder); ok || hit != worktreeBusySession {
		t.Fatalf("fence over a session = %v %q, want refused %q", ok, hit, worktreeBusySession)
	}
	releaseLiveWorkDir("t111-sess-a")
	cmdKey := liveWorkDirCommandKey("c")
	if err := registerLiveWorkDir(cmdKey, folder); err != nil {
		t.Fatal(err)
	}
	if _, hit, ok := fenceFeatureFolder(folder); ok || hit != worktreeBusyCommand {
		t.Fatalf("fence over a command = %v %q, want refused %q", ok, hit, worktreeBusyCommand)
	}
	releaseLiveWorkDir(cmdKey)

	// A fence refuses a registration inside, records nothing, and lets one
	// outside through.
	release, _, ok := fenceFeatureFolder(folder)
	if !ok {
		t.Fatal("fence refused with nothing registered")
	}
	var fenced *featureFolderFencedError
	if err := registerLiveWorkDir("t111-sess-b", filepath.Join(repo, "deep")); !errors.As(err, &fenced) {
		t.Fatalf("registration inside a fence = %v", err)
	}
	if _, ok := liveWorkDirOf("t111-sess-b"); ok {
		t.Fatal("a refused registration was recorded")
	}
	if err := registerLiveWorkDir("", repo); !errors.As(err, &fenced) {
		t.Fatalf("a keyless registration inside a fence = %v, it is still checked", err)
	}
	if _, ok := liveWorkDirOf(""); ok {
		t.Fatal("a keyless registration was recorded")
	}
	if err := registerLiveWorkDir("t111-sess-c", base); err != nil {
		t.Fatalf("registration outside the fence: %v", err)
	}
	releaseLiveWorkDir("t111-sess-c")
	if _, hit, ok := fenceFeatureFolder(folder); ok || hit != worktreeBusyCommand {
		t.Fatalf("a second fence = %v %q, want refused %q", ok, hit, worktreeBusyCommand)
	}
	release()
	release()
	if err := registerLiveWorkDir("t111-sess-b", repo); err != nil {
		t.Fatalf("registration after the release: %v", err)
	}
	releaseLiveWorkDir("t111-sess-b")

	// An empty directory records nothing.
	if err := registerLiveWorkDir("t111-sess-empty", ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := liveWorkDirOf("t111-sess-empty"); ok {
		t.Fatal("an empty directory was recorded")
	}
}

// A directory reached through a link and one named by its real path are the
// same directory to the fence (the filepath.EvalSymlinks form).
func TestFenceComparesTheResolvedFormToo(t *testing.T) {
	base := tempRootDir(t)
	folder := filepath.Join(base, "aixwt", "f-aabbccddeeff")
	repo := filepath.Join(folder, "repo-abcdef")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link-to-repo")
	if err := os.Symlink(repo, link); err != nil {
		t.Skipf("cannot create a symlink on this host: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(link) })

	release, _, ok := fenceFeatureFolder(folder)
	if !ok {
		t.Fatal("fence refused")
	}
	var fenced *featureFolderFencedError
	if err := registerLiveWorkDir("t111-sess-link", link); !errors.As(err, &fenced) {
		t.Fatalf("a start through a link into the fenced folder = %v, want refused", err)
	}
	release()

	if err := registerLiveWorkDir("t111-sess-link", link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { releaseLiveWorkDir("t111-sess-link") })
	if _, hit, ok := fenceFeatureFolder(folder); ok || hit != worktreeBusySession {
		t.Fatalf("fence over a session registered through a link = %v %q", ok, hit)
	}
}

func TestLiveWorkDirCommandKeysAreUniquePerExecution(t *testing.T) {
	seen := map[string]bool{}
	for _, id := range []string{"same", "same", "", ""} {
		k := liveWorkDirCommandKey(id)
		if seen[k] {
			t.Fatalf("key %q issued twice", k)
		}
		seen[k] = true
		if liveWorkDirHit(k) != worktreeBusyCommand {
			t.Fatalf("key %q does not read as a command", k)
		}
	}
	if liveWorkDirHit("a-session-id") != worktreeBusySession {
		t.Fatal("a session id does not read as a session")
	}
}

// ─── the reflog reader ──────────────────────────────────────────────────────

const (
	reflogOID0 = "0000000000000000000000000000000000000000"
	reflogOID1 = "1ed9a4ebc4264d7ef5926abe81c8492d7a9c36f6"
)

func reflogLine(secs int64, msg string) string {
	line := reflogOID0 + " " + reflogOID1 + " AIX Test <test@example.invalid> " + strconv.FormatInt(secs, 10) + " -0500"
	if msg != "" {
		line += "\t" + msg
	}
	return line
}

func writeReflog(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(tempRootDir(t), "HEAD")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLastReflogEntryTime(t *testing.T) {
	const older, newer = 1796100000, 1796114429
	cases := []struct {
		name string
		body string
		want int64 // 0: no evidence
	}{
		{"the last of two lines", reflogLine(older, "") + "\n" + reflogLine(newer, "commit: x") + "\n", newer},
		{"an entry without a message has no tab", reflogLine(newer, "") + "\n", newer},
		{"a half-written last entry is skipped", reflogLine(older, "commit: a") + "\n" + reflogLine(newer, "commit: b")[:50], older},
		{"an email holding '>'", reflogOID0 + " " + reflogOID1 + " N <a>b@c> 1796114429 +0000\tcommit: x\n", newer},
		{"a message holding '> '", reflogLine(newer, "commit: quote > 1700000000 +0000") + "\n", newer},
		{"a last line that does not parse", reflogLine(newer, "commit: x") + "\nnot a reflog line > 99 +0000\n", 0},
		{"an object id that is not one", "xyz " + reflogOID1 + " N <e> 1796114429 +0000\tcommit\n", 0},
		{"a SHA-256 repository's object ids", strings.Repeat("0", 64) + " " + strings.Repeat("ab", 32) + " N <e> 1796114429 +0000\tcommit\n", newer},
		{"an object id in capitals is not one", strings.ToUpper(reflogOID1) + " " + reflogOID1 + " N <e> 1796114429 +0000\tcommit\n", 0},
		{"a zone that is not one", reflogOID0 + " " + reflogOID1 + " N <e> 1796114429 0500\tcommit\n", 0},
		{"seconds that are not decimal", reflogOID0 + " " + reflogOID1 + " N <e> 17961e4429 +0000\tcommit\n", 0},
		{"no complete line", reflogLine(newer, "commit: x"), 0},
		{"empty", "", 0},
		{"CRLF line ends", reflogLine(newer, "commit: x") + "\r\n", newer},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			at, ok := lastReflogEntryTime(writeReflog(t, tc.body))
			if tc.want == 0 {
				if ok {
					t.Fatalf("read %s, want no evidence", at)
				}
				return
			}
			if !ok || at.Unix() != tc.want {
				t.Fatalf("read %v %v, want %d", at.Unix(), ok, tc.want)
			}
		})
	}
	if _, ok := lastReflogEntryTime(filepath.Join(tempRootDir(t), "missing")); ok {
		t.Fatal("a missing reflog is evidence")
	}
}

// Only the last 4 KiB is read: a long history costs nothing, and a last entry
// whose start is outside the window is no evidence.
func TestLastReflogEntryTimeReadsOnlyTheTail(t *testing.T) {
	var sb strings.Builder
	for sb.Len() < 64<<10 {
		sb.WriteString(reflogLine(1700000000, "commit: filler") + "\n")
	}
	sb.WriteString(reflogLine(1796114429, "commit: last") + "\n")
	if at, ok := lastReflogEntryTime(writeReflog(t, sb.String())); !ok || at.Unix() != 1796114429 {
		t.Fatalf("read %v %v from a long reflog", at.Unix(), ok)
	}
	long := reflogLine(1796114429, "commit: "+strings.Repeat("x", reflogTailBytes)) + "\n"
	if _, ok := lastReflogEntryTime(writeReflog(t, reflogLine(1700000000, "a")+"\n"+long)); ok {
		t.Fatal("a last entry longer than the window was read")
	}
}

func TestLastReflogEntryTimeRefusesALink(t *testing.T) {
	target := writeReflog(t, reflogLine(1796114429, "commit: x")+"\n")
	link := filepath.Join(tempRootDir(t), "HEAD")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("cannot create a symlink on this host: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(link) })
	if _, ok := lastReflogEntryTime(link); ok {
		t.Fatal("a linked reflog was read")
	}
}

func TestObservedAgeCountsAFutureTimeAsNow(t *testing.T) {
	now := time.Now()
	if got := observedAgeSince(now, now.Add(time.Hour)); got != 0 {
		t.Fatalf("a time in the future = %s ago, want 0", got)
	}
	if got := observedAgeSince(now, now.Add(-90*time.Second)); got != 90*time.Second {
		t.Fatalf("90 s ago = %s", got)
	}
}

func TestWorktreeMinIdleReadsTheRequest(t *testing.T) {
	cases := []struct {
		ms   int64
		want time.Duration
	}{
		{-1, 0},
		{0, 0},
		{1, time.Millisecond},
		{3600000, time.Hour},
		{int64(31 * 24 * time.Hour / time.Millisecond), maxWorktreeMinIdle},
		{math.MaxInt64, maxWorktreeMinIdle},
	}
	for _, tc := range cases {
		if got := worktreeMinIdle(tc.ms); got != tc.want {
			t.Errorf("worktreeMinIdle(%d) = %s, want %s", tc.ms, got, tc.want)
		}
	}
	if maxWorktreeMinIdle != 30*24*time.Hour {
		t.Fatalf("the ceiling moved to %s", maxWorktreeMinIdle)
	}
}

// ─── the porcelain path ─────────────────────────────────────────────────────

func TestParsePorcelainStatusPath(t *testing.T) {
	cases := []struct {
		line string
		want string // "": does not parse
	}{
		{" M a.txt", "a.txt"},
		{"M  a.txt", "a.txt"},
		{"MM src/a.go", "src/a.go"},
		{"?? new.txt", "new.txt"},
		{" D gone.txt", "gone.txt"},
		{` M "with space.txt"`, "with space.txt"},
		{`?? "\303\251.txt"`, "é.txt"},
		{`?? "quote\".txt"`, `quote".txt`},
		{"R  old.txt -> new.txt", "new.txt"},
		{`R  "old name.txt" -> "new name.txt"`, "new name.txt"},
		{`R  old.txt -> "new name.txt"`, "new name.txt"},
		// A trimmed first entry: the status columns have shifted.
		{"M a.txt", ""},
		{"", ""},
		{"?? ", ""},
		{`?? "unterminated`, ""},
		{`R  a -> `, ""},
		{`?? "a" trailing`, ""},
	}
	for _, tc := range cases {
		got, ok := parsePorcelainStatusPath(tc.line)
		if tc.want == "" {
			if ok {
				t.Errorf("%q parsed as %q, want no path", tc.line, got)
			}
			continue
		}
		if !ok || got != tc.want {
			t.Errorf("%q = %q (%v), want %q", tc.line, got, ok, tc.want)
		}
	}
}

func TestWtReadStateKeepsAtMostTheBoundOfParsedDirtyPaths(t *testing.T) {
	_, created := busyFixture(t, "feature/many-dirty")
	for i := 0; i < wtMaxParsedDirtyPaths+20; i++ {
		wtWrite(t, filepath.Join(created.Path, "untracked", "f"+strconv.Itoa(i)+".txt"), "x\n")
	}
	state, err := wtReadState(context.Background(), created.Path)
	if err != nil {
		t.Fatalf("wtReadState: %v", err)
	}
	if !state.Dirty || len(state.DirtyPaths) != wtMaxDirtySample {
		t.Fatalf("DirtyPaths = %d entries, want the %d-line sample unchanged", len(state.DirtyPaths), wtMaxDirtySample)
	}
	if len(state.dirtyFiles) != wtMaxParsedDirtyPaths {
		t.Fatalf("%d parsed dirty paths kept, want %d", len(state.dirtyFiles), wtMaxParsedDirtyPaths)
	}
	for _, p := range state.dirtyFiles {
		if !strings.HasPrefix(p, "untracked/f") {
			t.Fatalf("parsed dirty path %q", p)
		}
	}
}

// ─── the answer on the wire ─────────────────────────────────────────────────

// The busy answer carries exactly the fields shared-constants
// classifyWorktreeRemoveAnswer reads: `busy` a literal true with `removed` and
// `kept` false, `busyReason` a string, and `busyObservedAgeMs` a number for the
// two observed reasons only. A removed or kept answer carries none of them.
func TestWorktreeRemoveBusyAnswerOnTheWire(t *testing.T) {
	decode := func(res worktreeRemoveResult) map[string]any {
		t.Helper()
		raw, err := encodeRedactedJSON(res)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	var res worktreeRemoveResult
	res.setBusy(worktreeBusySession, 5*time.Second, "a session this computer started is working in x")
	m := decode(res)
	if m["busy"] != true || m["removed"] != false || m["kept"] != false || m["busyReason"] != worktreeBusySession {
		t.Fatalf("busy answer = %v", m)
	}
	if _, has := m["busyObservedAgeMs"]; has {
		t.Fatalf("a %q answer carried an age: %v", worktreeBusySession, m)
	}

	res = worktreeRemoveResult{}
	res.setBusy(worktreeBusyRecentGitActivity, 1500*time.Millisecond, "git moved HEAD")
	m = decode(res)
	if age, ok := m["busyObservedAgeMs"].(float64); !ok || age != 1500 {
		t.Fatalf("observed answer = %v, want busyObservedAgeMs 1500", m)
	}

	for _, plain := range []worktreeRemoveResult{{Removed: true}, {Kept: true, KeptReason: keptReasonUncommittedWork}} {
		m = decode(plain)
		for _, field := range []string{"busy", "busyReason", "busyObservedAgeMs"} {
			if _, has := m[field]; has {
				t.Fatalf("a non-busy answer carried %q: %v", field, m)
			}
		}
	}

	// A busy answer overrides whatever an earlier step had set.
	res = worktreeRemoveResult{Kept: true, KeptReason: "x", KeptCode: "y", ChangesDiscarded: true}
	res.setBusy(worktreeBusyStatusTimeout, time.Minute, "git timed out")
	if res.Kept || res.KeptReason != "" || res.KeptCode != "" || res.ChangesDiscarded || res.BusyObservedAgeMs != 0 {
		t.Fatalf("res = %+v", res)
	}
}

// Contract pin: the busy reasons are shared-constants
// WORKTREE_REMOVE_BUSY_REASONS and WORKTREE_BUSY_OBSERVED_REASONS (T1.1), word
// for word. They are persisted on registry rows and compared by the server, so
// the literal IS the assertion here.
func TestWorktreeBusyReasonsMirrorSharedConstants(t *testing.T) {
	pins := map[string]string{
		worktreeBusySession:           "session",
		worktreeBusyCommand:           "command",
		worktreeBusyRecentCwd:         "recent_cwd",
		worktreeBusyProcessCwd:        "process_cwd",
		worktreeBusyRenameDenied:      "rename_denied",
		worktreeBusyChanging:          "changing",
		worktreeBusyRecentGitActivity: "recent_git_activity",
		worktreeBusyRecentEdit:        "recent_edit",
		worktreeBusyProbeFailed:       "probe_failed",
		worktreeBusyStatusTimeout:     "status_timeout",
	}
	for got, want := range pins {
		if got != want {
			t.Errorf("busy reason %q, want %q", got, want)
		}
	}
	if len(pins) != 10 {
		t.Fatalf("%d distinct busy reasons, want the ten of WORKTREE_REMOVE_BUSY_REASONS", len(pins))
	}
	if len(worktreeBusyObservedReasons) != 2 || worktreeBusyObservedReasons[0] != "recent_git_activity" || worktreeBusyObservedReasons[1] != "recent_edit" {
		t.Fatalf("observed reasons = %v", worktreeBusyObservedReasons)
	}
	for _, r := range []string{"session", "command", "recent_cwd", "process_cwd", "probe_failed", "status_timeout"} {
		if isWorktreeBusyObservedReason(r) {
			t.Fatalf("%q carries an observed age", r)
		}
	}
}

// ─── registry helpers for the session-family tests ─────────────────────────

// liveWorkDirOf is the directory key is registered with.
func liveWorkDirOf(key string) (string, bool) {
	liveWorkDirs.mu.Lock()
	defer liveWorkDirs.mu.Unlock()
	f, ok := liveWorkDirs.dirs[key]
	return f.clean, ok
}

// fencedFeatureFolderCount is how many feature folders a removal fences now.
func fencedFeatureFolderCount() int {
	liveWorkDirs.mu.Lock()
	defer liveWorkDirs.mu.Unlock()
	return len(liveWorkDirs.fenced)
}

// liveWorkDirKeys is the set of keys registered now.
func liveWorkDirKeys() map[string]bool {
	liveWorkDirs.mu.Lock()
	defer liveWorkDirs.mu.Unlock()
	keys := make(map[string]bool, len(liveWorkDirs.dirs))
	for k := range liveWorkDirs.dirs {
		keys[k] = true
	}
	return keys
}

// assertNoNewLiveWorkDirs checks the registry holds no key that was not there
// at before, and liveWorkDirCount is back where it was (or lower: an earlier
// test's session ending meanwhile is not this test's leak).
func assertNoNewLiveWorkDirs(t *testing.T, before map[string]bool) {
	t.Helper()
	for k := range liveWorkDirKeys() {
		if !before[k] {
			t.Fatalf("registration %q was left behind", k)
		}
	}
	if n := liveWorkDirCount(); n > len(before) {
		t.Fatalf("liveWorkDirCount = %d, was %d", n, len(before))
	}
}

// waitLiveWorkDirReleased waits for key's registration to go: a session's
// release runs when its manager removes it, which can follow its ended frame.
func waitLiveWorkDirReleased(t *testing.T, key string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := liveWorkDirOf(key); !ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s still holds its feature-folder registration", key)
}

// assertLiveWorkDir checks key is registered with dir.
func assertLiveWorkDir(t *testing.T, key, dir string) {
	t.Helper()
	got, ok := liveWorkDirOf(key)
	if !ok {
		t.Fatalf("%s holds no feature-folder registration while it runs", key)
	}
	want := dir
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		want = r
	}
	if pathIdentityKey(got) != pathIdentityKey(dir) && pathIdentityKey(got) != pathIdentityKey(want) {
		t.Fatalf("%s registered %q, want %q", key, got, dir)
	}
}

// fenceDirForTest fences dir as a removal would, for a start that must be
// refused; released at cleanup.
func fenceDirForTest(t *testing.T, dir string) {
	t.Helper()
	release, hit, ok := fenceFeatureFolder(dir)
	if !ok {
		t.Fatalf("could not fence %s: %s", dir, hit)
	}
	t.Cleanup(release)
}

func assertFenceRefusal(t *testing.T, err error) {
	t.Helper()
	var fenced *featureFolderFencedError
	if !errors.As(err, &fenced) {
		t.Fatalf("start = %v, want the feature-folder fence refusal", err)
	}
}

// installUnlaunchableCLI puts a file named name (name.exe on Windows) first on
// PATH that resolves as an executable and cannot be run: it holds no format
// the operating system starts ("exec format error"; on Windows, "not a valid
// Win32 application"). A start through it is admitted by the fence, registers
// its directory and then fails at the process start: the one failed start
// whose release a refusal by the fence cannot show, because a refusal
// registers nothing. Returns the file's path.
func installUnlaunchableCLI(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("not a program\n"), 0o755); err != nil {
		t.Fatalf("install an unlaunchable %s: %v", name, err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return path
}

// assertLaunchFailed checks a start that got past the fence and failed at its
// process start: an error, not the fence refusal, that carries the operating
// system's own refusal to start the file (os.StartProcess's *fs.PathError),
// which comes only after the start registered its directory.
func assertLaunchFailed(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("a start whose CLI cannot run succeeded")
	}
	var fenced *featureFolderFencedError
	if errors.As(err, &fenced) {
		t.Fatalf("start = %v, want its process start to fail, not the fence to refuse it", err)
	}
	var started *fs.PathError
	if !errors.As(err, &started) {
		t.Fatalf("start = %v (%T), want the failure of its process start", err, err)
	}
}
