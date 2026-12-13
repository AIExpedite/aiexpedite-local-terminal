package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Every case builds its own phases and budgets and calls
// runSuiteTeardownWithBudget; none touches suiteTeardownBudgets. Each points
// the ledger at an empty folder, so an overrun's live-child report reads no
// other test's children.
func isolateTeardownLedger(t *testing.T) {
	t.Helper()
	t.Setenv(testChildDirEnv, t.TempDir())
}

func plainPhase(name string, budget time.Duration, run func()) teardownPhase {
	return teardownPhase{name: name, budget: budget, run: func() teardownPhaseResult {
		run()
		return teardownPhaseResult{}
	}}
}

// blockingPhase never returns until the test ends.
func blockingPhase(t *testing.T, name string, budget time.Duration, kind teardownPhaseKind) teardownPhase {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	return teardownPhase{name: name, budget: budget, kind: kind, run: func() teardownPhaseResult {
		<-release
		return teardownPhaseResult{}
	}}
}

func TestSuiteTeardown_PhasesRunInOrder(t *testing.T) {
	isolateTeardownLedger(t)
	var order []string
	seen := 0
	phases := []teardownPhase{
		plainPhase("first", time.Second, func() { order = append(order, "first"); seen = 1 }),
		plainPhase("second", time.Second, func() {
			if seen != 1 {
				t.Errorf("second phase did not see the first's effect")
			}
			order = append(order, "second")
			seen = 2
		}),
		{name: teardownPhaseSweepChildren, budget: time.Second, kind: teardownPhaseSweep, run: func() teardownPhaseResult {
			order = append(order, "sweep")
			return teardownPhaseResult{ended: 2}
		}},
		{name: teardownPhaseVerifyChildren, budget: time.Second, kind: teardownPhaseVerify, run: func() teardownPhaseResult {
			order = append(order, "verify")
			return teardownPhaseResult{}
		}},
		{name: teardownPhaseRemoveSandbox, budget: time.Second, kind: teardownPhaseRemoval, run: func() teardownPhaseResult {
			order = append(order, "remove")
			return teardownPhaseResult{}
		}},
	}
	var buf bytes.Buffer
	if got := runSuiteTeardownWithBudget(0, phases, 10*time.Second, &buf); got != 0 {
		t.Fatalf("exit = %d, want 0; output:\n%s", got, buf.String())
	}
	if strings.Join(order, ",") != "first,second,sweep,verify,remove" {
		t.Fatalf("phase order = %v", order)
	}
	out := buf.String()
	if strings.Count(out, "\n") != 1 || !strings.HasPrefix(out, "suite teardown: tests=0 first=") {
		t.Fatalf("want exactly one summary line, got:\n%s", out)
	}
	for _, want := range []string{" sweep-children=", " ended=2", " verify-children=", " survivors=0", " remove-sandbox=", " exit=0"} {
		if !strings.Contains(out, want) {
			t.Errorf("summary missing %q: %s", want, out)
		}
	}
	if strings.Contains(out, "remove-sandbox=skipped") {
		t.Errorf("remove-sandbox must run after a clean sweep: %s", out)
	}
}

func TestSuiteTeardown_UnreadableIsReportedNotFatal(t *testing.T) {
	isolateTeardownLedger(t)
	phases := []teardownPhase{
		{name: teardownPhaseVerifyChildren, budget: time.Second, kind: teardownPhaseVerify, run: func() teardownPhaseResult {
			return teardownPhaseResult{unreadable: 2}
		}},
	}
	var buf bytes.Buffer
	if got := runSuiteTeardownWithBudget(0, phases, 10*time.Second, &buf); got != 0 {
		t.Fatalf("exit = %d, want 0; output:\n%s", got, buf.String())
	}
	if !strings.Contains(buf.String(), "unreadable=2") {
		t.Fatalf("summary missing unreadable=2: %s", buf.String())
	}
}

func TestSuiteTeardown_BlockingPhaseIsAbandonedAndNextRuns(t *testing.T) {
	isolateTeardownLedger(t)
	ran := make(chan struct{}, 1)
	phases := []teardownPhase{
		blockingPhase(t, teardownPhaseShutdownHosts, 200*time.Millisecond, teardownPhasePlain),
		plainPhase("after", time.Second, func() { ran <- struct{}{} }),
	}
	var buf bytes.Buffer
	start := time.Now()
	got := runSuiteTeardownWithBudget(0, phases, 10*time.Second, &buf)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("teardown took %s; the blocked phase was awaited", elapsed)
	}
	if got != 1 {
		t.Fatalf("exit = %d, want 1 after an overrun", got)
	}
	select {
	case <-ran:
	default:
		t.Fatal("the phase after the overrun did not run")
	}
	out := buf.String()
	if !strings.Contains(out, "shutdown-hosts=overran(0.2s)") {
		t.Fatalf("summary does not name the overrun phase:\n%s", out)
	}
	if !strings.Contains(out, "suite watchdog: phase=shutdown-hosts") {
		t.Fatalf("missing the overrun's watchdog block:\n%s", out)
	}
}

func TestSuiteTeardown_RemovalSkippedAfterSweepOverrunOrSurvivor(t *testing.T) {
	isolateTeardownLedger(t)
	removal := func(removed *bool) teardownPhase {
		return teardownPhase{name: teardownPhaseRemoveSandbox, budget: time.Second, kind: teardownPhaseRemoval, run: func() teardownPhaseResult {
			*removed = true
			return teardownPhaseResult{}
		}}
	}

	t.Run("sweep_overran", func(t *testing.T) {
		removed := false
		var buf bytes.Buffer
		got := runSuiteTeardownWithBudget(0, []teardownPhase{
			blockingPhase(t, teardownPhaseSweepChildren, 100*time.Millisecond, teardownPhaseSweep),
			removal(&removed),
		}, 10*time.Second, &buf)
		if got != 1 || removed || !strings.Contains(buf.String(), "remove-sandbox=skipped") {
			t.Fatalf("exit=%d removed=%v output:\n%s", got, removed, buf.String())
		}
	})

	t.Run("verify_survivor", func(t *testing.T) {
		removed := false
		var buf bytes.Buffer
		got := runSuiteTeardownWithBudget(0, []teardownPhase{
			{name: teardownPhaseVerifyChildren, budget: time.Second, kind: teardownPhaseVerify, run: func() teardownPhaseResult {
				return teardownPhaseResult{survivors: []testChildRecord{{PID: 4242, StartTime: "tok", Mode: "grok-acp-hang"}}}
			}},
			removal(&removed),
		}, 10*time.Second, &buf)
		out := buf.String()
		if got != 1 || removed || !strings.Contains(out, "remove-sandbox=skipped") {
			t.Fatalf("exit=%d removed=%v output:\n%s", got, removed, out)
		}
		for _, want := range []string{"survivors=1", "suite watchdog: phase=verify-children", "pid=4242", "mode=grok-acp-hang"} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("clean", func(t *testing.T) {
		removed := false
		var buf bytes.Buffer
		if got := runSuiteTeardownWithBudget(0, []teardownPhase{removal(&removed)}, 10*time.Second, &buf); got != 0 || !removed {
			t.Fatalf("exit=%d removed=%v output:\n%s", got, removed, buf.String())
		}
	})
}

func TestSuiteTeardown_RemovalErrorIsReportedOverrunFails(t *testing.T) {
	isolateTeardownLedger(t)

	t.Run("error", func(t *testing.T) {
		var buf bytes.Buffer
		phases := []teardownPhase{{name: teardownPhaseRemoveSandbox, budget: time.Second, kind: teardownPhaseRemoval, run: func() teardownPhaseResult {
			err := &fs.PathError{Op: "remove", Path: filepath.Join(t.TempDir(), "locked"), Err: fs.ErrPermission}
			return teardownPhaseResult{failures: 1, errKind: teardownErrKind(err)}
		}}}
		if got := runSuiteTeardownWithBudget(0, phases, 10*time.Second, &buf); got != 0 {
			t.Fatalf("a removal error must not fail the suite: exit=%d\n%s", got, buf.String())
		}
		if !strings.Contains(buf.String(), "remove-sandbox-failures=1 remove-sandbox-error=permission") {
			t.Fatalf("removal error not reported by kind:\n%s", buf.String())
		}
	})

	t.Run("overrun", func(t *testing.T) {
		var buf bytes.Buffer
		phases := []teardownPhase{blockingPhase(t, teardownPhaseRemoveSandbox, 100*time.Millisecond, teardownPhaseRemoval)}
		if got := runSuiteTeardownWithBudget(0, phases, 10*time.Second, &buf); got != 1 {
			t.Fatalf("a removal overrun must fail the suite: exit=%d\n%s", got, buf.String())
		}
	})
}

func TestSuiteTeardown_OverallDeadlineReturnsWhenEveryPhaseBlocks(t *testing.T) {
	isolateTeardownLedger(t)
	phases := []teardownPhase{
		blockingPhase(t, "a", time.Minute, teardownPhasePlain),
		blockingPhase(t, "b", time.Minute, teardownPhasePlain),
		blockingPhase(t, "c", time.Minute, teardownPhasePlain),
	}
	var buf bytes.Buffer
	start := time.Now()
	got := runSuiteTeardownWithBudget(0, phases, 300*time.Millisecond, &buf)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("overall deadline not honored: took %s", elapsed)
	}
	out := buf.String()
	if got != 1 || !strings.Contains(out, "a=overran(0.3s)") || !strings.Contains(out, "b=not-run c=not-run exit=1") {
		t.Fatalf("exit=%d output:\n%s", got, out)
	}
}

func TestSuiteTeardown_PanickingPhaseFailsAndContinues(t *testing.T) {
	isolateTeardownLedger(t)
	ran := false
	phases := []teardownPhase{
		plainPhase("boom", time.Second, func() { panic("boom") }),
		plainPhase("after", time.Second, func() { ran = true }),
	}
	var buf bytes.Buffer
	if got := runSuiteTeardownWithBudget(0, phases, 10*time.Second, &buf); got != 1 || !ran {
		t.Fatalf("exit=%d ran=%v output:\n%s", got, ran, buf.String())
	}
	if !strings.Contains(buf.String(), "boom=panicked(") {
		t.Fatalf("panic not reported:\n%s", buf.String())
	}
}

func TestSuiteTeardown_FinalCode(t *testing.T) {
	isolateTeardownLedger(t)
	survivor := teardownPhase{name: teardownPhaseVerifyChildren, budget: time.Second, kind: teardownPhaseVerify, run: func() teardownPhaseResult {
		return teardownPhaseResult{survivors: []testChildRecord{{PID: 1, StartTime: "tok"}}}
	}}
	clean := plainPhase("clean", time.Second, func() {})
	cases := []struct {
		name   string
		tests  int
		phases []teardownPhase
		want   int
	}{
		{"clean", 0, []teardownPhase{clean}, 0},
		{"survivor", 0, []teardownPhase{survivor}, 1},
		{"overrun", 0, []teardownPhase{blockingPhase(t, "stuck", 50*time.Millisecond, teardownPhasePlain)}, 1},
		{"tests_failed_clean", 2, []teardownPhase{clean}, 2},
		{"tests_failed_survivor", 2, []teardownPhase{survivor}, 2},
		{"tests_failed_overrun", 2, []teardownPhase{blockingPhase(t, "stuck", 50*time.Millisecond, teardownPhasePlain)}, 2},
	}
	for _, tc := range cases {
		var buf bytes.Buffer
		if got := runSuiteTeardownWithBudget(tc.tests, tc.phases, 10*time.Second, &buf); got != tc.want {
			t.Errorf("%s: exit = %d, want %d\n%s", tc.name, got, tc.want, buf.String())
		}
	}
}

func TestSuiteTeardown_ReportIsRedacted(t *testing.T) {
	isolateTeardownLedger(t)
	sandbox := testSandboxDir
	if sandbox == "" {
		sandbox = filepath.Join(t.TempDir(), "sandbox-secret")
	}
	realHome := realHomeAtStartup
	if realHome == "" {
		realHome = `C:\Users\alice`
	}
	drivePath := `D:\scratch\private\agent.test.exe`
	token := "sk-proj-teardownsecret123456"
	phases := []teardownPhase{
		{name: filepath.Join(sandbox, "phase"), budget: time.Second, run: func() teardownPhaseResult {
			return teardownPhaseResult{failures: 1, errKind: token}
		}},
		{name: teardownPhaseVerifyChildren, budget: time.Second, kind: teardownPhaseVerify, run: func() teardownPhaseResult {
			return teardownPhaseResult{survivors: []testChildRecord{{
				PID:       77,
				StartTime: "tok",
				Owner:     "TestX " + filepath.Join(sandbox, "owner"),
				Mode:      drivePath + " " + token,
				Exe:       filepath.Join(realHome, "bin", "secret.exe"),
			}}}
		}},
	}
	var buf bytes.Buffer
	runSuiteTeardownWithBudget(0, phases, 10*time.Second, &buf)
	out := buf.String()
	for _, forbidden := range []string{sandbox, realHome, drivePath, token} {
		if strings.Contains(out, forbidden) {
			t.Errorf("teardown output leaked %q:\n%s", forbidden, out)
		}
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Errorf("expected [REDACTED] in output:\n%s", out)
	}
}

func TestSuiteTeardown_ErrKindNeverCarriesText(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x")
	cases := map[error]string{
		nil: "",
		&fs.PathError{Op: "remove", Path: path, Err: fs.ErrPermission}: "permission",
		&fs.PathError{Op: "remove", Path: path, Err: fs.ErrNotExist}:   "not-exist",
		errors.New("reading " + path + ": boom"):                       "error",
	}
	// A file some process holds open: Windows' ERROR_SHARING_VIOLATION (32)
	// and ERROR_LOCK_VIOLATION (33). Off Windows the same numbers are other
	// errors entirely, and an open file never refuses removal there.
	inUse := "in-use"
	if runtime.GOOS != "windows" {
		inUse = "error"
	}
	cases[&fs.PathError{Op: "unlinkat", Path: path, Err: syscall.Errno(32)}] = inUse
	cases[&fs.PathError{Op: "unlinkat", Path: path, Err: syscall.Errno(33)}] = inUse
	if runtime.GOOS == "windows" {
		// ERROR_ACCESS_DENIED (5) also means a real permission problem, so it
		// stays permission, never misreported as in-use.
		cases[&fs.PathError{Op: "unlinkat", Path: path, Err: syscall.Errno(5)}] = "permission"
	}
	for err, want := range cases {
		got := teardownErrKind(err)
		if got != want {
			t.Errorf("teardownErrKind(%T) = %q, want %q", err, got, want)
		}
		if strings.Contains(got, path) {
			t.Errorf("teardownErrKind carried the error's path")
		}
	}
}

// The audit log is the file that held the suite's sandbox open on Windows.
// CloseSecurityLogger is tested directly: the shutdown-hosts phase would also
// end this process's persistent PowerShell and release its process-life
// locks halfway through the suite. That shutdown-hosts closes it is proven by
// TestSuiteTeardown_SubSuiteRemovesItsSandboxAfterAnAuditEvent, in its own
// process.
func TestCloseSecurityLoggerReleasesTheFile(t *testing.T) {
	resetSecurityLoggerForTest(t)
	origBase := baseDir
	baseDir = t.TempDir()
	t.Cleanup(func() { baseDir = origBase })
	logPath := filepath.Join(baseDir, "security.log")

	LogSecurityEvent(SecEvtPathTraversal, "before close")
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("security.log not written: %v", err)
	}

	// Events logged during the close race it (run under -race in CI).
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				LogSecurityEvent(SecEvtPathTraversal, "during close")
			}
		}
	}()
	// The fallback is built at close time from os.Stderr: point it at a file.
	stderrFile, err := os.CreateTemp(t.TempDir(), "stderr-*")
	if err != nil {
		t.Fatal(err)
	}
	origStderr := os.Stderr
	os.Stderr = stderrFile
	CloseSecurityLogger()
	os.Stderr = origStderr
	close(stop)
	<-done

	secLogMu.Lock()
	file, closed := secLogFile, secLogClosed
	secLogMu.Unlock()
	if file != nil || !closed {
		t.Fatalf("after close: secLogFile set=%v closed=%v, want nil and closed", file != nil, closed)
	}
	// Nothing holds it: Windows lets it be renamed and removed.
	moved := logPath + ".moved"
	if err := os.Rename(logPath, moved); err != nil {
		t.Fatalf("security.log still held after close: rename %s", teardownErrKind(err))
	}
	if err := os.Remove(moved); err != nil {
		t.Fatalf("security.log still held after close: remove %s", teardownErrKind(err))
	}

	CloseSecurityLogger() // a second close is harmless

	// Closed means closed: a later event goes to stderr and never reopens
	// the file teardown released.
	LogSecurityEvent(SecEvtPathTraversal, "after close")
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("an event after close recreated security.log (stat err=%v)", err)
	}
	_ = stderrFile.Close()
	got, err := os.ReadFile(stderrFile.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "after close") {
		t.Fatalf("the event after close was not recorded on the stderr fallback")
	}
}

// A close before the first event (teardown of a suite that never logged one)
// must keep security.log from ever being opened afterwards.
func TestCloseSecurityLoggerBeforeFirstEventNeverOpensTheFile(t *testing.T) {
	resetSecurityLoggerForTest(t)
	origBase := baseDir
	baseDir = t.TempDir()
	t.Cleanup(func() { baseDir = origBase })

	CloseSecurityLogger()
	LogSecurityEvent(SecEvtPathTraversal, "after close")
	if _, err := os.Stat(filepath.Join(baseDir, "security.log")); !os.IsNotExist(err) {
		t.Fatalf("an event after an early close opened security.log (stat err=%v)", err)
	}
	secLogMu.Lock()
	defer secLogMu.Unlock()
	if secLogFile != nil {
		t.Fatal("an event after an early close left a file handle")
	}
}

func TestSuiteTeardown_ProductionBudgetsFitTheOverallDeadline(t *testing.T) {
	b := suiteTeardownBudgets
	sum := b.stopWatchdog + b.shutdownHosts + b.sweepChildren + b.verifyChildren + b.removeSandbox
	if sum >= b.overall {
		t.Fatalf("phase budgets add up to %s, not inside the %s overall deadline", sum, b.overall)
	}
	phases := suiteTeardownPhases(func() {}, func() (int, error) { return 0, nil })
	var names []string
	for _, p := range phases {
		names = append(names, p.name)
	}
	if got := strings.Join(names, ","); got != "stop-watchdog,shutdown-hosts,sweep-children,verify-children,remove-sandbox" {
		t.Fatalf("production phase order = %s", got)
	}
}

// The sandbox removal keeps going past an entry it cannot remove, so one held
// file leaves only itself behind, and it never descends a link.
func TestSuiteTeardown_SandboxRemovalIsBestEffortAndLinkSafe(t *testing.T) {
	root := t.TempDir()
	sandbox := filepath.Join(root, "sandbox")
	outside := filepath.Join(root, "outside")
	for _, d := range []string{filepath.Join(sandbox, "a", "deep"), filepath.Join(sandbox, "b"), outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{filepath.Join(sandbox, "a", "deep", "x.txt"), filepath.Join(sandbox, "b", "y.txt"), filepath.Join(outside, "sentinel.txt")} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(sandbox, "link")
	linked := makeTestDirLink(link, outside)

	// Windows refuses to delete a file held open; elsewhere an open file is
	// unlinked, and the whole tree goes.
	held, err := os.Create(filepath.Join(sandbox, "b", "held.lock"))
	if err != nil {
		t.Fatal(err)
	}
	failures, rmErr := removeSandboxTree(sandbox)
	_ = held.Close()

	if runtime.GOOS == "windows" {
		if failures == 0 || rmErr == nil {
			t.Fatalf("a held file must be reported: failures=%d err=%v", failures, rmErr)
		}
		if _, err := os.Stat(filepath.Join(sandbox, "a")); !os.IsNotExist(err) {
			t.Fatalf("removal stopped at the held file instead of clearing its siblings (stat a: %v)", err)
		}
		if _, err := os.Stat(filepath.Join(sandbox, "b", "y.txt")); !os.IsNotExist(err) {
			t.Fatalf("a removable file beside the held one was left (stat: %v)", err)
		}
		if failures, err := removeSandboxTree(sandbox); failures != 0 || err != nil {
			t.Fatalf("second removal after release: failures=%d err=%v", failures, err)
		}
	} else if failures != 0 || rmErr != nil {
		t.Fatalf("removal: failures=%d err=%v", failures, rmErr)
	}
	if _, err := os.Stat(sandbox); !os.IsNotExist(err) {
		t.Fatalf("sandbox still present (stat: %v)", err)
	}
	if !linked {
		t.Log("could not create a junction/symlink without elevation; link-safety assertion skipped")
		return
	}
	if _, err := os.Stat(filepath.Join(outside, "sentinel.txt")); err != nil {
		t.Fatalf("removal followed a link out of the sandbox: %v", err)
	}
}

// The production removal phase reports how many entries the sandbox removal
// could not delete, by count and error kind, never the path.
func TestSuiteTeardown_RemovalPhaseReportsFailureCount(t *testing.T) {
	isolateTeardownLedger(t)
	held := &fs.PathError{Op: "remove", Path: filepath.Join(t.TempDir(), "held.lock"), Err: fs.ErrPermission}
	phases := suiteTeardownPhases(func() {}, func() (int, error) { return 3, held })
	removal := phases[len(phases)-1]
	if removal.name != teardownPhaseRemoveSandbox {
		t.Fatalf("last production phase = %s, want %s", removal.name, teardownPhaseRemoveSandbox)
	}
	var buf bytes.Buffer
	if got := runSuiteTeardownWithBudget(0, []teardownPhase{removal}, 10*time.Second, &buf); got != 0 {
		t.Fatalf("a leftover sandbox must not fail the suite: exit=%d\n%s", got, buf.String())
	}
	out := buf.String()
	if !strings.Contains(out, "remove-sandbox-failures=3 remove-sandbox-error=permission") {
		t.Fatalf("removal failures not reported by count and kind:\n%s", out)
	}
	if strings.Contains(out, held.Path) {
		t.Fatalf("removal report leaked the path:\n%s", out)
	}
}

// An overrun's report reads the ledger within its own budget: an unreadable
// ledger file is counted, never echoed.
func TestSuiteTeardown_OverrunReportReadsLedgerWithinBudget(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(testChildDirEnv, dir)
	if err := os.WriteFile(filepath.Join(dir, "4242.json"), []byte("{torn"), 0o600); err != nil {
		t.Fatal(err)
	}
	live, unreadable, ok := teardownLiveChildren(teardownReportReadBudget)
	if !ok || len(live) != 0 || unreadable != 1 {
		t.Fatalf("teardownLiveChildren = %v live, %d unreadable, ok=%v; want 0, 1, true", len(live), unreadable, ok)
	}
}
