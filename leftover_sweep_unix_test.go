//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Which processes are looked at, and what a marker means to the ledger.
func TestMarkedProcesses(t *testing.T) {
	// PIDs no operating system hands out.
	const base = 1 << 30
	ledgerWith := func(t *testing.T) *spawnLedger {
		l := newTestLedger(t, t.TempDir(), "boot-now")
		l.OpenLogicalSession("open")
		return l
	}
	l := ledgerWith(t)
	bootMs := l.BootHistory()[0].StartedAtMs
	now := time.UnixMilli(bootMs).Add(time.Hour)
	at := func(pid int, createdAtMs int64) sweptProcess {
		return sweptProcess{PID: base + pid, StartToken: fmt.Sprintf("tok-%d", base+pid), CreatedAtMs: createdAtMs}
	}
	youngest := now.Add(-leftoverSweepGrace).UnixMilli()
	reused := at(6, bootMs)
	reused.StartToken = "tok-of-another"
	procs := []sweptProcess{
		at(1, bootMs), at(2, youngest), at(3, bootMs-1), at(4, youngest+1), at(5, bootMs), reused, at(7, bootMs),
	}
	marked := func(session string) []string {
		return []string{"PATH=/bin", sessionOwnerEnvVar + "=boot-now:" + session, "TOKEN=hunter2"}
	}
	var read []int
	environ := func(pid int) ([]string, error) {
		read = append(read, pid-base)
		switch pid - base {
		case 2:
			return marked("open"), nil
		case 5:
			return nil, errors.New("not readable")
		case 7:
			return []string{"PATH=/bin"}, nil
		}
		return marked("ended"), nil
	}

	found := l.markedProcesses(procs, now, environ)
	if want := []int{1, 2, 5, 6, 7}; !slices.Equal(read, want) {
		t.Fatalf("read the environment of %v, want %v", read, want)
	}
	want := []leftover{
		{Process: procs[0], Session: "ended", Kind: leftoverKindDetached, Class: leftoverFinished},
		{Process: procs[1], Session: "open", Kind: leftoverKindDetached, Class: leftoverInUse},
	}
	if !slices.Equal(found, want) {
		t.Fatalf("found = %+v, want %+v", found, want)
	}
	if strings.Contains(fmt.Sprintf("%+v", found), "hunter2") {
		t.Fatal("another part of an environment was kept")
	}

	classOf := func(l *spawnLedger, marker string) leftoverClass {
		t.Helper()
		// Old enough for the app's own start, which is what a ledger without a
		// history goes by.
		p := at(1, AppStartTime.UnixMilli())
		found := l.markedProcesses([]sweptProcess{p}, AppStartTime.Add(time.Hour),
			func(int) ([]string, error) { return []string{sessionOwnerEnvVar + "=" + marker}, nil })
		if len(found) == 0 {
			return leftoverForeign
		}
		return found[0].Class
	}
	t.Run("a session id that is open again", func(t *testing.T) {
		l := ledgerWith(t)
		l.ReleaseSession("open")
		if got := classOf(l, "boot-now:open"); got != leftoverFinished {
			t.Fatalf("released: class = %v", got)
		}
		l.OpenLogicalSession("open")
		if got := classOf(l, "boot-now:open"); got != leftoverInUse {
			t.Fatalf("open again: class = %v", got)
		}
	})
	t.Run("an earlier boot of this ledger's, and another app's", func(t *testing.T) {
		dir := t.TempDir()
		newTestLedger(t, dir, "boot-before").OpenLogicalSession("s")
		l := newTestLedger(t, dir, "boot-now")
		if got := classOf(l, "boot-before:s"); got != leftoverFinished {
			t.Fatalf("class = %v", got)
		}
		if got := classOf(l, "boot-other:s"); got != leftoverForeign {
			t.Fatalf("class = %v", got)
		}
	})
	t.Run("a ledger that another process owns", func(t *testing.T) {
		l := newTestLedger(t, t.TempDir(), "boot-now")
		l.acquireOwnership = func() bool { return false }
		if got := classOf(l, "boot-now:ended"); got != leftoverInUse {
			t.Fatalf("class = %v", got)
		}
	})
	t.Run("a ledger that refused a session", func(t *testing.T) {
		l := newTestLedger(t, t.TempDir(), "boot-now")
		for i := range spawnLedgerMaxEntries + 1 {
			l.OpenLogicalSession(fmt.Sprintf("s%d", i))
		}
		if got := classOf(l, "boot-now:ended"); got != leftoverInUse {
			t.Fatalf("class = %v", got)
		}
	})
}

func TestListOwnProcesses(t *testing.T) {
	before := time.Now().UnixMilli()
	cmd, _ := startLedgerChild(t, "grok-smoke-hang")
	want := recordedProcess(t, cmd.Process)
	procs, ok := listOwnProcesses()
	if !ok {
		t.Fatal("this user's processes could not be listed")
	}
	found := false
	for _, p := range procs {
		if p.PID == SelfPID() || p.PID == os.Getppid() {
			t.Fatalf("the list has the app itself or its parent: %+v", p)
		}
		if p.PID != want.PID {
			continue
		}
		found = true
		age := time.Since(time.UnixMilli(p.CreatedAtMs))
		if p.StartToken != want.StartTime || p.Name == "" || strings.ContainsAny(p.Name, "\n\x00") || age < -5*time.Second || age > 5*time.Minute {
			t.Fatalf("listed as %+v (age %v), want start %s", p, age, want.StartTime)
		}
		// Otherwise a session started right after the app reads as older than it.
		if p.CreatedAtMs < before {
			t.Fatalf("created %d ms before it was started", before-p.CreatedAtMs)
		}
	}
	if !found {
		t.Fatalf("PID %d is not in the list of %d", want.PID, len(procs))
	}
	// Signal 0 is only the question whether PID 1 is another user's. In a
	// container it can be ours.
	if errors.Is(syscall.Kill(1, 0), syscall.EPERM) &&
		slices.ContainsFunc(procs, func(p sweptProcess) bool { return p.PID == 1 }) {
		t.Fatal("the list has another user's process")
	}
}

// endedSessionWithLeftover runs a session through the real spawn helpers, has
// its process start a child, and ends the session. The child inherits the whole
// environment and, when detached, calls setsid.
func endedSessionWithLeftover(t *testing.T, sessionID string, detached bool) ledgerProcess {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd := exec.Command(self)
	cmd.Env = setEnvVar(os.Environ(), mockCLIEnvVar, "ledger-tree-on-stdin")
	cmd.Env = setEnvVar(cmd.Env, mockSessionKillChildPidEnv, pidFile)
	if detached {
		cmd.Env = setEnvVar(cmd.Env, mockLedgerTreeDetachChildEnv, "1")
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := beginSessionSpawn(sessionID, cmd, tempRootDir(t)); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	trackSessionProcess(sessionID, cmd)
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	root := recordedProcess(t, cmd.Process)
	if _, err := stdin.Write([]byte("go\n")); err != nil {
		t.Fatal(err)
	}
	childPID := readPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })
	child := recordedProcess(t, proc(childPID))
	if left := mustGetpgid(t, childPID) != root.PGID; left != detached {
		t.Fatalf("setup: the child left the session's group = %v, want %v", left, detached)
	}

	if err := syscall.Kill(root.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitForProbe(t, root, processGone, 5*time.Second)
	waitForPIDFree(t, root.PID, 5*time.Second)
	releaseLedgerSession(sessionID)
	return child
}

// withRealLeftoverSweep makes a sweeper that looks at the real computer the
// app's, with a ledger of its own.
func withRealLeftoverSweep(t *testing.T) *fakeSweep {
	t.Helper()
	helperFakeKeepAwake(t)
	sweep := withLeftoverSweep(t)
	sweep.find = newLeftoverSweeper().find
	globalSpawnLedger = newRealLedger(t, filepath.Join(t.TempDir(), spawnLedgerFileName), newBootID())
	return sweep
}

// watchSignals records what the ledger would signal from here on.
func watchSignals(t *testing.T, sweep *fakeSweep) {
	t.Helper()
	recordEnds(globalSpawnLedger, &sweep.ended)
	previous := signalRecordedGroup
	signalRecordedGroup = func(p ledgerProcess) { sweep.ended = append(sweep.ended, fmt.Sprintf("signal %d", p.PID)) }
	t.Cleanup(func() { signalRecordedGroup = previous })
}

func TestLeftoverSweep_CountsADetachedLeftoverAndEndsNothing(t *testing.T) {
	sweep := withRealLeftoverSweep(t)
	startLedgerChild(t, "grok-smoke-hang") // the person's own: no marker
	child := endedSessionWithLeftover(t, "t52-detached", true)
	watchSignals(t, sweep)

	sweep.at(3 * time.Minute)
	sweep.at(6 * time.Minute)
	want := loadOrphans{Mode: leftoverModeDryRun, Seen: 1, WouldEnd: 1}
	if got := *sweep.lastCounts(); got != want {
		t.Fatalf("counts = %+v, want %+v", got, want)
	}
	fields := fmt.Sprintf("pid=%d start=%s session=t52-detached", child.PID, child.StartTime)
	if len(sweep.lines) != 1 || !strings.HasPrefix(sweep.lines[0], "would end: kind=detached name=") || !strings.HasSuffix(sweep.lines[0], fields) {
		t.Fatalf("log = %q, want one line that ends with %q", sweep.lines, fields)
	}

	sweep.adoptMode(leftoverModeEnforce)
	sweep.at(9 * time.Minute)
	sweep.at(12 * time.Minute)
	want = loadOrphans{Mode: leftoverModeEnforce, Seen: 1, InUse: 1}
	if got := *sweep.lastCounts(); got != want {
		t.Fatalf("counts = %+v, want %+v", got, want)
	}
	if got := probeRecordedProcess(child); got != processOurs {
		t.Fatalf("the leftover was ended (probe = %v)", got)
	}
}

// What is still in the group of a released session, because the ledger could
// not end it, is named as such.
func TestLeftoverSweep_NamesALeftoverInTheSessionsGroup(t *testing.T) {
	sweep := withRealLeftoverSweep(t)
	globalSpawnLedger.endLeftovers = func(ledgerProcess, uintptr, string) bool { return false }
	child := endedSessionWithLeftover(t, "t52-group", false)
	watchSignals(t, sweep)
	sweep.at(3 * time.Minute)
	sweep.at(6 * time.Minute)
	if len(sweep.lines) != 1 || !strings.HasPrefix(sweep.lines[0], "would end: kind=group ") {
		t.Fatalf("log = %q, want one line of kind group", sweep.lines)
	}
	if got := probeRecordedProcess(child); got != processOurs {
		t.Fatalf("the leftover was ended (probe = %v)", got)
	}
}

// The platform's own capture stack (frontend tests/capture/captureStack.mjs,
// spawnDetached) starts its dev server in a new session with its whole
// environment. The server carries a finished session's marker while a later run
// still uses it, so whatever the sweep makes of it, it must live.
func TestLeftoverSweep_CaptureStackDetachedIsNeverEnded(t *testing.T) {
	sweep := withRealLeftoverSweep(t)
	server := endedSessionWithLeftover(t, "t52-capture", true)
	watchSignals(t, sweep)
	for i := range 12 {
		mode := leftoverModeDryRun
		if i%2 == 1 {
			mode = leftoverModeEnforce
		}
		sweep.adoptMode(mode)
		sweep.at(time.Duration(i+1) * 3 * time.Minute)
		if got := sweep.lastCounts(); got.Seen != 1 || got.Ended != 0 {
			t.Fatalf("sweep %d: counts = %+v", i, got)
		}
	}
	// A sweep is asked for by another session's end as well.
	openLedgerLogicalSession("t52-another")
	releaseLedgerSession("t52-another")
	sweep.at(time.Hour)
	if got := probeRecordedProcess(server); got != processOurs {
		t.Fatalf("the capture stack was ended (probe = %v)", got)
	}
}
