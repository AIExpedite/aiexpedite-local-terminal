//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func processInJob(t *testing.T, pid int, job windows.Handle) bool {
	t.Helper()
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		t.Fatalf("OpenProcess(%d): %v", pid, err)
	}
	defer windows.CloseHandle(h)
	var result int32
	r, _, callErr := procIsProcessInJob.Call(uintptr(h), uintptr(job), uintptr(unsafe.Pointer(&result)))
	if r == 0 {
		t.Fatalf("IsProcessInJob: %v", callErr)
	}
	return result != 0
}

// startOwnedChild starts the test binary in a mock mode exactly like a
// session spawn: prepared by beginSessionSpawn's prepareOwnedStart, i.e.
// created SUSPENDED. The caller must hand it to attachSessionJob /
// TrackProcess, which resumes it.
func startOwnedChild(t *testing.T, mode string, extraEnv ...string) (*exec.Cmd, io.WriteCloser) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self)
	env := setEnvVar(os.Environ(), mockCLIEnvVar, mode)
	for i := 0; i+1 < len(extraEnv); i += 2 {
		env = setEnvVar(env, extraEnv[i], extraEnv[i+1])
	}
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	hideWindow(cmd)
	prepareOwnedStart(cmd)
	if !startedSuspended(cmd) {
		t.Fatalf("prepareOwnedStart did not request a suspended start")
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
	})
	return cmd, stdin
}

// TestSessionJob_SuspendedStartIsContainedAndResumed: the process cannot run
// before it is in its job (it writes its pid file only once resumed), is
// resumed by the assignment, and is recorded contained.
func TestSessionJob_SuspendedStartIsContainedAndResumed(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "self.pid")
	cmd, _ := startOwnedChild(t, "grok-smoke-hang", mockGrokSmokeHangPidEnv, pidFile)

	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(pidFile); err == nil {
		t.Fatalf("a suspended session process ran before it was put in its job")
	}

	job, contained, err := attachSessionJob(cmd.Process, true)
	if err != nil || job == 0 || !contained {
		t.Fatalf("attachSessionJob = %v, %v, %v", job, contained, err)
	}
	defer releaseSessionJob(job)
	if !processInJob(t, cmd.Process.Pid, windows.Handle(job)) {
		t.Fatalf("session process is not in its job")
	}
	if pid := readPIDFile(t, pidFile); pid != cmd.Process.Pid {
		t.Fatalf("pid file = %d, want %d", pid, cmd.Process.Pid)
	}
}

// TestSessionJob_KillOnCloseEndsTheWholeTree is the direct fix for the
// 2026-09-25 orphans: when the only handle to the job closes (the agent
// died), Windows ends the CLI AND the descendants it started.
func TestSessionJob_KillOnCloseEndsTheWholeTree(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd, stdin := startOwnedChild(t, "ledger-tree-on-stdin", mockSessionKillChildPidEnv, pidFile)
	job, contained, err := attachSessionJob(cmd.Process, true)
	if err != nil || job == 0 || !contained {
		t.Fatalf("attachSessionJob = %v, %v, %v", job, contained, err)
	}
	root := recordedProcess(t, cmd.Process)

	// The CLI now starts a child: it inherits the job.
	if _, err := stdin.Write([]byte("go\n")); err != nil {
		t.Fatal(err)
	}
	childPID := readPIDFile(t, pidFile)
	child := recordedProcess(t, proc(childPID))
	if !processInJob(t, childPID, windows.Handle(job)) {
		t.Fatalf("descendant did not inherit the job")
	}

	// Closing the handle WITHOUT clearing the limit is what an agent crash
	// does: both processes end.
	if err := windows.CloseHandle(windows.Handle(job)); err != nil {
		t.Fatal(err)
	}
	waitForProbe(t, root, processGone, 10*time.Second)
	waitForProbe(t, child, processGone, 10*time.Second)
}

// TestSessionJob_ReleaseKeepsCleanEndBehaviour: a normal session end clears
// kill-on-close before closing the handle, so releasing never kills.
func TestSessionJob_ReleaseKeepsCleanEndBehaviour(t *testing.T) {
	cmd, _ := startOwnedChild(t, "grok-smoke-hang")
	job, _, err := attachSessionJob(cmd.Process, true)
	if err != nil || job == 0 {
		t.Fatalf("attachSessionJob: %v", err)
	}
	rec := recordedProcess(t, cmd.Process)
	releaseSessionJob(job)
	time.Sleep(300 * time.Millisecond)
	if got := probeRecordedProcess(rec); got != processOurs {
		t.Fatalf("release killed the process (probe = %v)", got)
	}
}

// TestSessionJob_NotSuspendedIsNeverContained: a process that ran before its
// assignment may have children outside the job, so it is never recorded
// contained (its descendants are not vouched for at the next boot).
func TestSessionJob_NotSuspendedIsNeverContained(t *testing.T) {
	cmd, _ := startLedgerChild(t, "grok-smoke-hang")
	job, contained, err := attachSessionJob(cmd.Process, false)
	if err != nil || job == 0 {
		t.Fatalf("attachSessionJob: %v", err)
	}
	defer releaseSessionJob(job)
	if contained {
		t.Fatalf("a process assigned after it ran was recorded contained")
	}
	if probeRecordedDescendants(ledgerProcess{PID: cmd.Process.Pid}) != processUnknown {
		t.Fatalf("an uncontained process vouched for its descendants")
	}
}

// TestSessionJob_ResumeFailureTerminates: a suspended process that cannot
// be resumed is terminated rather than left hanging.
func TestSessionJob_ResumeFailureTerminates(t *testing.T) {
	cmd, _ := startOwnedChild(t, "grok-smoke-hang")
	rec := recordedProcess(t, cmd.Process)
	prev := resumeProcess
	resumeProcess = func(windows.Handle) error { return os.ErrPermission }
	t.Cleanup(func() { resumeProcess = prev })
	if _, _, err := attachSessionJob(cmd.Process, true); err == nil {
		t.Fatalf("expected a resume error")
	}
	waitForProbe(t, rec, processGone, 10*time.Second)
}

// TestTrackProcessPutsTheSessionInAJob covers the spawn-site wiring.
func TestTrackProcessPutsTheSessionInAJob(t *testing.T) {
	cmd, _ := startOwnedChild(t, "grok-smoke-hang")
	dir := t.TempDir()
	path := filepath.Join(dir, spawnLedgerFileName)
	l := newRealLedger(t, path, "boot-job")
	l.BeginSpawn("s-job")
	l.TrackProcess("s-job", cmd.Process, startedSuspended(cmd))

	l.mu.Lock()
	job := l.jobs[cmd.Process.Pid]
	l.mu.Unlock()
	if job == 0 {
		t.Fatalf("no job recorded for the session process")
	}
	if !processInJob(t, cmd.Process.Pid, windows.Handle(job)) {
		t.Fatalf("session process not in its job")
	}
	if e := readLedgerFile(t, dir).Entries; len(e) != 1 || len(e[0].PIDs) != 1 || !e[0].PIDs[0].Contained {
		t.Fatalf("a job-owned process must be recorded contained: %+v", e)
	}
	rec := recordedProcess(t, cmd.Process)

	// Released while its job still holds a live process: the record and the
	// kill-on-close job stay, and nothing is killed.
	l.ReleaseSession("s-job")
	l.mu.Lock()
	_, still := l.jobs[cmd.Process.Pid]
	l.mu.Unlock()
	if !still || len(readLedgerFile(t, dir).Entries) != 1 {
		t.Fatalf("a session whose job is not empty lost its record or job")
	}
	time.Sleep(200 * time.Millisecond)
	if got := probeRecordedProcess(rec); got != processOurs {
		t.Fatalf("a release must not kill (probe = %v)", got)
	}

	// Once the job is empty, releasing drops both.
	_ = cmd.Process.Kill()
	waitForProbe(t, rec, processGone, 10*time.Second)
	deadline := time.Now().Add(5 * time.Second)
	for {
		l.mu.Lock()
		n, _ := jobActiveProcesses(l.jobs[cmd.Process.Pid])
		l.mu.Unlock()
		if n == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	l.ReleaseSession("s-job")
	l.mu.Lock()
	_, still = l.jobs[cmd.Process.Pid]
	l.mu.Unlock()
	if still || len(readLedgerFile(t, dir).Entries) != 0 {
		t.Fatalf("an empty job's session was not released")
	}
}

// TestBootReap_ContainedWindowsSessionIsReaped: a session whose process was
// assigned to its job before it ran (Contained) is reported reaped once that
// process is gone — the job ended everything it started.
func TestBootReap_ContainedWindowsSessionIsReaped(t *testing.T) {
	cmd, _ := startOwnedChild(t, "grok-smoke-hang")
	job, contained, err := attachSessionJob(cmd.Process, true)
	if err != nil || !contained {
		t.Fatalf("attachSessionJob = %v, %v", contained, err)
	}
	rec := recordedProcess(t, cmd.Process)
	rec.Contained = true
	// The agent "dies": its job handle closes and the job ends the tree.
	_ = windows.CloseHandle(windows.Handle(job))
	waitForProbe(t, rec, processGone, 10*time.Second)

	dir := t.TempDir()
	writeLedgerFixture(t, dir, ledgerFileData{
		BootID:  "boot-old",
		Entries: []*ledgerEntry{{SessionID: "contained", BootID: "boot-old", PIDs: []ledgerProcess{rec}}},
	})
	path := filepath.Join(dir, spawnLedgerFileName)
	l := newRealLedger(t, path, "boot-new")
	l.RunBootReap()
	if r := l.Report(context.Background()); len(r.SessionsReaped) != 1 || r.SessionsReaped[0] != "contained" {
		t.Fatalf("report = %+v", r)
	}
}

// TestProcessTreeGone_JobWithAnEscapedToolIsNotEmpty: an exited per-turn
// leader whose job still holds a tool it started is not "gone".
func TestProcessTreeGone_JobWithAnEscapedToolIsNotEmpty(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd, stdin := startOwnedChild(t, "ledger-tree-on-stdin", mockSessionKillChildPidEnv, pidFile)
	job, _, err := attachSessionJob(cmd.Process, true)
	if err != nil || job == 0 {
		t.Fatalf("attachSessionJob: %v", err)
	}
	root := recordedProcess(t, cmd.Process)
	if _, err := stdin.Write([]byte("go\n")); err != nil {
		t.Fatal(err)
	}
	child := recordedProcess(t, proc(readPIDFile(t, pidFile)))
	_ = cmd.Process.Kill() // only the leader
	waitForProbe(t, root, processGone, 10*time.Second)
	if processTreeGone(root, job) {
		t.Fatalf("a job with a live tool read as empty")
	}
	_ = windows.CloseHandle(windows.Handle(job)) // the agent "dies"
	waitForProbe(t, child, processGone, 10*time.Second)
	if processTreeGone(root, 0) {
		t.Fatalf("no job: nothing can be proven")
	}
}

// TestReleaseSession_EndsWhatTheSessionLeftInItsJob: the CLI's own END
// stops only the CLI (Process.Kill); a tool it started was left running in
// its job until the agent exited. Releasing the session now ends it.
func TestReleaseSession_EndsWhatTheSessionLeftInItsJob(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd, stdin := startOwnedChild(t, "ledger-tree-on-stdin", mockSessionKillChildPidEnv, pidFile)
	dir := t.TempDir()
	l := newRealLedger(t, filepath.Join(dir, spawnLedgerFileName), "boot-leftover")
	l.BeginSpawn("s-leftover")
	l.TrackProcess("s-leftover", cmd.Process, startedSuspended(cmd))
	root := recordedProcess(t, cmd.Process)
	if _, err := stdin.Write([]byte("go\n")); err != nil {
		t.Fatal(err)
	}
	child := recordedProcess(t, proc(readPIDFile(t, pidFile)))

	_ = cmd.Process.Kill() // what the END paths do: the CLI only
	waitForProbe(t, root, processGone, 10*time.Second)
	if got := probeRecordedProcess(child); got != processOurs {
		t.Fatalf("the tool should still run before the release (probe = %v)", got)
	}

	l.ReleaseSession("s-leftover")
	waitForProbe(t, child, processGone, 10*time.Second)
	if e := readLedgerFile(t, dir).Entries; len(e) != 0 {
		t.Fatalf("an emptied session kept its record: %+v", e)
	}
}

// TestEndLeftoverProcessTree_NeverTouchesALiveRecordedProcess: the CLI
// itself is still running, so nothing in its job is a leftover yet.
func TestEndLeftoverProcessTree_NeverTouchesALiveRecordedProcess(t *testing.T) {
	cmd, _ := startOwnedChild(t, "grok-smoke-hang")
	job, _, err := attachSessionJob(cmd.Process, true)
	if err != nil || job == 0 {
		t.Fatalf("attachSessionJob: %v", err)
	}
	defer releaseSessionJob(job)
	rec := recordedProcess(t, cmd.Process)
	if endLeftoverProcessTree(rec, job, "") {
		t.Fatalf("a live session's job read as ended")
	}
	time.Sleep(200 * time.Millisecond)
	if got := probeRecordedProcess(rec); got != processOurs {
		t.Fatalf("a live recorded process was killed (probe = %v)", got)
	}
}

// TestSessionTreesListTheWholeJob: the tree is the recorded process and what it
// started, read again after the session was released with both still running.
func TestSessionTreesListTheWholeJob(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd, stdin := startOwnedChild(t, "ledger-tree-on-stdin", mockSessionKillChildPidEnv, pidFile)
	l := newRealLedger(t, filepath.Join(t.TempDir(), spawnLedgerFileName), "boot-tree")
	l.BeginSpawn("s-tree")
	l.TrackProcess("s-tree", cmd.Process, startedSuspended(cmd))
	if _, err := stdin.Write([]byte("go\n")); err != nil {
		t.Fatal(err)
	}
	child := readPIDFile(t, pidFile)
	// The job that would end it is given up below.
	childProc, err := os.FindProcess(child)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = childProc.Kill() })

	// Both are in the list; a console host may be as well.
	expect := func(released bool) {
		t.Helper()
		trees := l.sessionTrees()
		if len(trees) != 1 || trees[0].SessionID != "s-tree" || !trees[0].Known || trees[0].Released != released {
			t.Fatalf("trees = %+v, want one known tree, released %v", trees, released)
		}
		if pids := trees[0].PIDs; !slices.Contains(pids, cmd.Process.Pid) || !slices.Contains(pids, child) {
			t.Fatalf("pids = %v, want %d and its child %d", pids, cmd.Process.Pid, child)
		}
	}
	expect(false)
	l.ReleaseSession("s-tree")
	expect(true)

	// A session whose job assignment failed counts its recorded process alone.
	l.mu.Lock()
	l.releaseJobLocked(cmd.Process.Pid)
	l.mu.Unlock()
	if tree := l.sessionTrees()[0]; tree.Known || !slices.Equal(tree.PIDs, []int{cmd.Process.Pid}) {
		t.Fatalf("tree without a job = %+v", tree)
	}
}

// TestSessionTreesNeverTakeAReusedPIDForTheSession: a kept record names a PID
// that another process has now. Without a job the process is not listed, and
// the job of another session's process with that PID is not the record's.
func TestSessionTreesNeverTakeAReusedPIDForTheSession(t *testing.T) {
	l := newRealLedger(t, filepath.Join(t.TempDir(), spawnLedgerFileName), "boot-reused")
	cmd, _ := startOwnedChild(t, "grok-smoke-hang")
	pid := cmd.Process.Pid
	stale := recordedProcess(t, cmd.Process)
	stale.StartTime += "1"
	l.OpenLogicalSession("s-old")
	l.mu.Lock()
	l.entries[0].PIDs = []ledgerProcess{stale}
	l.mu.Unlock()
	if tree := l.sessionTrees()[0]; tree.Known || len(tree.PIDs) != 0 {
		t.Fatalf("tree = %+v, want nothing of the process that has the PID now", tree)
	}

	l.BeginSpawn("s-new")
	l.TrackProcess("s-new", cmd.Process, startedSuspended(cmd))
	trees := l.sessionTrees()
	if len(trees) != 2 || trees[0].Known || len(trees[0].PIDs) != 0 {
		t.Fatalf("trees = %+v, want the old session without the other's job", trees)
	}
	if !trees[1].Known || !slices.Contains(trees[1].PIDs, pid) {
		t.Fatalf("trees = %+v, want the new session to keep its job", trees)
	}
}

// TestSessionTreesGiveAJobToItsOwnRecordOnly: two records name one PID, the
// kept one of a process that is gone and the one whose process got its number.
// A job is counted for the process it was made for, whatever still runs.
func TestSessionTreesGiveAJobToItsOwnRecordOnly(t *testing.T) {
	// The ledger has the session "s" with a job that holds cmd and child.
	setup := func(t *testing.T, before func(*spawnLedger)) (l *spawnLedger, cmd *exec.Cmd, child int) {
		t.Helper()
		pidFile := filepath.Join(t.TempDir(), "child.pid")
		cmd, stdin := startOwnedChild(t, "ledger-tree-on-stdin", mockSessionKillChildPidEnv, pidFile)
		l = newRealLedger(t, filepath.Join(t.TempDir(), spawnLedgerFileName), "boot-two")
		before(l)
		l.TrackProcess("s", cmd.Process, startedSuspended(cmd))
		if _, err := stdin.Write([]byte("go\n")); err != nil {
			t.Fatal(err)
		}
		child = readPIDFile(t, pidFile)
		childProc, err := os.FindProcess(child)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = childProc.Kill() })
		return l, cmd, child
	}

	t.Run("both processes have exited", func(t *testing.T) {
		l, cmd, child := setup(t, func(l *spawnLedger) { l.OpenLogicalSession("s-old") })
		rec := recordedProcess(t, cmd.Process)
		stale := rec
		stale.StartTime += "1"
		l.mu.Lock()
		l.entries[0].PIDs = []ledgerProcess{stale}
		l.mu.Unlock()
		_ = cmd.Process.Kill()
		waitForProbe(t, rec, processGone, 10*time.Second)
		trees := l.sessionTrees()
		if trees[0].Known || len(trees[0].PIDs) != 0 {
			t.Fatalf("tree = %+v, want nothing for the old session", trees[0])
		}
		if !trees[1].Known || !slices.Contains(trees[1].PIDs, child) {
			t.Fatalf("tree = %+v, want the child %d that the process left", trees[1], child)
		}
	})

	// The old session's process, renamed as gone, and its job.
	age := func(l *spawnLedger, pid int) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.entries[0].PIDs[0].StartTime += "1"
		l.jobStarts[pid] += "1"
	}

	t.Run("the later process got no job", func(t *testing.T) {
		l, cmd, child := setup(t, func(*spawnLedger) {})
		pid := cmd.Process.Pid
		age(l, pid)
		l.attachJob = func(*os.Process, bool) (uintptr, bool, error) { return 0, false, errors.New("no job") }
		l.TrackProcess("s-new", cmd.Process, false)
		trees := l.sessionTrees()
		if !trees[0].Known || !slices.Contains(trees[0].PIDs, child) {
			t.Fatalf("tree = %+v, want the old session to keep its job", trees[0])
		}
		if trees[1].Known || !slices.Equal(trees[1].PIDs, []int{pid}) {
			t.Fatalf("tree = %+v, want the later process alone", trees[1])
		}
	})

	t.Run("the later process is not recorded", func(t *testing.T) {
		l, cmd, _ := setup(t, func(*spawnLedger) {})
		age(l, cmd.Process.Pid)
		l.startToken = func(int) (string, error) { return "", errors.New("unread") }
		l.TrackProcess("s-new", cmd.Process, false)
		if tree := l.sessionTrees()[0]; tree.Known || len(tree.PIDs) != 0 {
			t.Fatalf("tree = %+v, want nothing for the old session", tree)
		}
	})
}

// TestJobProcessIDsGrowsToTheWholeList: more processes than the first buffer
// holds are still all listed.
func TestJobProcessIDsGrowsToTheWholeList(t *testing.T) {
	previous := jobPIDListFirst
	jobPIDListFirst = 1
	t.Cleanup(func() { jobPIDListFirst = previous })

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd, stdin := startOwnedChild(t, "ledger-tree-on-stdin", mockSessionKillChildPidEnv, pidFile)
	job, _, err := attachSessionJob(cmd.Process, true)
	if err != nil || job == 0 {
		t.Fatalf("attachSessionJob: %v", err)
	}
	defer windows.CloseHandle(windows.Handle(job)) // ends the tree
	if _, err := stdin.Write([]byte("go\n")); err != nil {
		t.Fatal(err)
	}
	child := readPIDFile(t, pidFile)
	pids, err := jobProcessIDs(job)
	if err != nil || !slices.Contains(pids, cmd.Process.Pid) || !slices.Contains(pids, child) {
		t.Fatalf("pids = %v (%v), want %d and %d", pids, err, cmd.Process.Pid, child)
	}
}

// TestSessionTreesWhileAJobIsReleased: a job's handle is closed by
// ReleaseSession on another goroutine. Under -race this proves the handles map
// and the handle are read under the ledger's lock.
func TestSessionTreesWhileAJobIsReleased(t *testing.T) {
	l := newRealLedger(t, filepath.Join(t.TempDir(), spawnLedgerFileName), "boot-race")
	for i := range 3 {
		id := fmt.Sprintf("s-%d", i)
		cmd, _ := startOwnedChild(t, "grok-smoke-hang")
		l.BeginSpawn(id)
		l.TrackProcess(id, cmd.Process, startedSuspended(cmd))
		_ = cmd.Process.Kill()
	}
	released := make(chan struct{})
	go func() {
		defer close(released)
		for i := range 3 {
			l.ReleaseSession(fmt.Sprintf("s-%d", i))
		}
	}()
	for reading := true; reading; {
		select {
		case <-released:
			reading = false
		default:
		}
		for _, tree := range l.sessionTrees() {
			if !tree.Known {
				t.Errorf("tree = %+v, want a readable job for as long as the entry is there", tree)
			}
		}
	}
}
