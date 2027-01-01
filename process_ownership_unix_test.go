//go:build !windows

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

// TestOwnProcessGroup_ChildLeadsItsGroup: every CLI session process leads
// its own process group, so the group can be signalled as a unit.
func TestOwnProcessGroup_ChildLeadsItsGroup(t *testing.T) {
	cmd, _ := startLedgerChild(t, "grok-smoke-hang")
	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if pgid != cmd.Process.Pid {
		t.Fatalf("pgid = %d, want the child's own pid %d", pgid, cmd.Process.Pid)
	}
	if got := processGroupOf(cmd.Process); got != cmd.Process.Pid {
		t.Fatalf("processGroupOf = %d", got)
	}
	// A process that merely belongs to another group reports none.
	if self := os.Getpid(); mustGetpgid(t, self) != self && processGroupOf(&os.Process{Pid: self}) != 0 {
		t.Fatalf("processGroupOf reported a group the process does not lead")
	}
}

func mustGetpgid(t *testing.T, pid int) int {
	t.Helper()
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		t.Fatal(err)
	}
	return pgid
}

// TestOwnProcessGroup_LeavesSetsidAlone: Setpgid on a Setsid child would make
// the exec fail; a Setsid child already leads its group.
func TestOwnProcessGroup_LeavesSetsidAlone(t *testing.T) {
	cmd := exec.Command("true")
	detachControllingTTY(cmd)
	ownProcessGroup(cmd)
	if cmd.SysProcAttr.Setpgid {
		t.Fatalf("Setpgid set on a Setsid child")
	}
	if err := cmd.Run(); err != nil {
		t.Fatalf("Setsid child failed to run: %v", err)
	}

	plain := exec.Command("true")
	ownProcessGroup(plain)
	if !plain.SysProcAttr.Setpgid {
		t.Fatalf("Setpgid not set")
	}
}

// TestEndRecordedProcess_EndsTheWholeGroup: the boot reap signals the group a
// recorded leader owns, so a descendant the CLI started dies with it.
func TestEndRecordedProcess_EndsTheWholeGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd, stdin := startLedgerChild(t, "ledger-tree-on-stdin", mockSessionKillChildPidEnv, pidFile)
	root := recordedProcess(t, cmd.Process)
	if root.PGID != cmd.Process.Pid {
		t.Fatalf("root does not lead its group: %+v", root)
	}
	if _, err := stdin.Write([]byte("go\n")); err != nil {
		t.Fatal(err)
	}
	childPID := readPIDFile(t, pidFile)
	child := recordedProcess(t, proc(childPID))
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })
	if mustGetpgid(t, childPID) != root.PGID {
		t.Fatalf("descendant is not in the CLI's group")
	}

	if got := endRecordedProcess(root, 5*time.Second); got != processGone {
		t.Fatalf("end(root) = %v", got)
	}
	waitForProbe(t, child, processGone, 10*time.Second)
}

// TestBootReap_LeaderGoneGroupAliveIsNotReaped: the CLI leader died but a tool
// it started still runs in its group. The session is not provably gone, so it
// is never reported reaped, and the tool (not a recorded PID) is not touched.
func TestBootReap_LeaderGoneGroupAliveIsNotReaped(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd, stdin := startLedgerChild(t, "ledger-tree-on-stdin", mockSessionKillChildPidEnv, pidFile)
	root := recordedProcess(t, cmd.Process)
	if _, err := stdin.Write([]byte("go\n")); err != nil {
		t.Fatal(err)
	}
	childPID := readPIDFile(t, pidFile)
	child := recordedProcess(t, proc(childPID))
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })

	// Only the leader dies.
	if err := syscall.Kill(root.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitForProbe(t, root, processGone, 5*time.Second)

	dir := t.TempDir()
	writeLedgerFixture(t, dir, ledgerFileData{
		BootID:  "boot-old",
		Entries: []*ledgerEntry{{SessionID: "leaky", BootID: "boot-old", PIDs: []ledgerProcess{root}}},
	})
	path := filepath.Join(dir, spawnLedgerFileName)
	l := newRealLedger(t, path, "boot-new")
	l.RunBootReap()
	if r := l.Report(context.Background()); len(r.SessionsReaped) != 0 {
		t.Fatalf("a session with a live group member was reported reaped: %+v", r)
	}
	if got := probeRecordedProcess(child); got != processOurs {
		t.Fatalf("the unrecorded group member was touched (probe = %v)", got)
	}
}

// TestUnixNeverVouchesForDescendants: an empty process group does not prove
// a setsid'd descendant gone, so Unix never vouches for descendants.
func TestUnixNeverVouchesForDescendants(t *testing.T) {
	cmd, _ := startLedgerChild(t, "grok-smoke-hang")
	rec := recordedProcess(t, cmd.Process)
	_ = cmd.Process.Kill()
	waitForProbe(t, rec, processGone, 5*time.Second)
	if got := probeRecordedDescendants(rec); got != processUnknown {
		t.Fatalf("descendants = %v, want unknown", got)
	}
}

// TestReleaseSession_EndsWhatTheSessionLeftInItsGroup: the CLI's own END
// signals only the CLI's PID; a tool it started stayed in its process group
// until the computer restarted. Releasing the session now ends the group,
// whose members carry the session's owner marker.
func TestReleaseSession_EndsWhatTheSessionLeftInItsGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	owner := sessionOwnerValue("boot-leftover", "s-leftover")
	cmd, stdin := startLedgerChild(t, "ledger-tree-on-stdin",
		mockSessionKillChildPidEnv, pidFile, sessionOwnerEnvVar, owner)
	dir := t.TempDir()
	l := newRealLedger(t, filepath.Join(dir, spawnLedgerFileName), "boot-leftover")
	l.BeginSpawn("s-leftover")
	l.TrackProcess("s-leftover", cmd.Process, startedSuspended(cmd))
	root := recordedProcess(t, cmd.Process)
	if _, err := stdin.Write([]byte("go\n")); err != nil {
		t.Fatal(err)
	}
	childPID := readPIDFile(t, pidFile)
	child := recordedProcess(t, proc(childPID))
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })

	// What the END paths do: SIGKILL the CLI's PID only, and reap it.
	if err := syscall.Kill(root.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitForProbe(t, root, processGone, 5*time.Second)
	waitForPIDFree(t, root.PID, 5*time.Second)
	if got := probeRecordedProcess(child); got != processOurs {
		t.Fatalf("the tool should still run before the release (probe = %v)", got)
	}

	l.ReleaseSession("s-leftover")
	waitForProbe(t, child, processGone, 10*time.Second)
}

// TestEndLeftoverProcessTree_AZombieDoesNotShieldALiveLeftover is Codex's
// P2 on #304: an exited, unreaped member has no environment to read, and it
// made the whole cleanup give up, leaving the live, marked tool running.
func TestEndLeftoverProcessTree_AZombieDoesNotShieldALiveLeftover(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	owner := sessionOwnerValue("boot", "s-zombie")
	cmd, stdin := startLedgerChild(t, "ledger-tree-on-stdin",
		mockSessionKillChildPidEnv, pidFile, sessionOwnerEnvVar, owner)
	root := recordedProcess(t, cmd.Process)
	if _, err := stdin.Write([]byte("go\n")); err != nil {
		t.Fatal(err)
	}
	childPID := readPIDFile(t, pidFile)
	child := recordedProcess(t, proc(childPID))
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })

	// A member of the same group that exits and is never reaped: a zombie.
	z := exec.Command("true")
	z.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: root.PGID}
	if err := z.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = z.Wait() })
	deadline := time.Now().Add(5 * time.Second)
	for {
		members, err := processGroupMembers(root.PGID)
		if err != nil {
			t.Fatal(err)
		}
		zombie := false
		for _, m := range members {
			if m.PID == z.Process.Pid && m.Exited {
				zombie = true
			}
		}
		if zombie {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("setup: PID %d never showed as an exited group member", z.Process.Pid)
		}
		time.Sleep(20 * time.Millisecond)
	}

	if err := syscall.Kill(root.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitForProbe(t, root, processGone, 5*time.Second)
	waitForPIDFree(t, root.PID, 5*time.Second)

	// The zombie keeps the group non-empty until it is reaped, so the call
	// may report the group not yet empty; what matters is the live tool.
	_ = endLeftoverProcessTree(root, 0, owner)
	waitForProbe(t, child, processGone, 10*time.Second)
}

// TestEndLeftoverProcessTree_NeverTouchesAnUnmarkedGroup: a group whose
// members do not carry the session's marker is not proven ours, so nothing
// is signalled, even with the recorded leader gone.
func TestEndLeftoverProcessTree_NeverTouchesAnUnmarkedGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd, stdin := startLedgerChild(t, "ledger-tree-on-stdin", mockSessionKillChildPidEnv, pidFile)
	root := recordedProcess(t, cmd.Process)
	if _, err := stdin.Write([]byte("go\n")); err != nil {
		t.Fatal(err)
	}
	childPID := readPIDFile(t, pidFile)
	child := recordedProcess(t, proc(childPID))
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })
	if err := syscall.Kill(root.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitForProbe(t, root, processGone, 5*time.Second)
	waitForPIDFree(t, root.PID, 5*time.Second)

	if endLeftoverProcessTree(root, 0, sessionOwnerValue("boot", "s")) {
		t.Fatalf("an unmarked group read as ended")
	}
	time.Sleep(200 * time.Millisecond)
	if got := probeRecordedProcess(child); got != processOurs {
		t.Fatalf("an unmarked group member was killed (probe = %v)", got)
	}
}

// TestEndLeftoverProcessTree_NeverTouchesAReusedGroup is Codex's P1 on #304:
// a retained record whose group emptied, and whose id the kernel then handed
// to an unrelated group. The record's start time no longer matches (probe says
// gone), but a live process holds the PID: it is not ours, and neither is its
// group, even when its members happen to carry a marker.
func TestEndLeftoverProcessTree_NeverTouchesAReusedGroup(t *testing.T) {
	owner := sessionOwnerValue("boot", "s")
	cmd, _ := startLedgerChild(t, "grok-smoke-hang", sessionOwnerEnvVar, owner)
	live := recordedProcess(t, cmd.Process)
	stale := live
	stale.StartTime = live.StartTime + "-stale" // the recorded, long-gone leader
	if got := probeRecordedProcess(stale); got != processGone {
		t.Fatalf("setup: a stale start token should probe gone, got %v", got)
	}
	if endLeftoverProcessTree(stale, 0, owner) {
		t.Fatalf("a reused group read as ended")
	}
	time.Sleep(200 * time.Millisecond)
	if got := probeRecordedProcess(live); got != processOurs {
		t.Fatalf("the unrelated live group was killed (probe = %v)", got)
	}
}

// TestEndLeftoverProcessTree_NeverTouchesALiveLeader: the CLI itself is
// still running, so nothing in its group is a leftover yet.
func TestEndLeftoverProcessTree_NeverTouchesALiveLeader(t *testing.T) {
	owner := sessionOwnerValue("boot", "s")
	cmd, _ := startLedgerChild(t, "grok-smoke-hang", sessionOwnerEnvVar, owner)
	rec := recordedProcess(t, cmd.Process)
	if endLeftoverProcessTree(rec, 0, owner) {
		t.Fatalf("a live leader's group read as ended")
	}
	time.Sleep(200 * time.Millisecond)
	if got := probeRecordedProcess(rec); got != processOurs {
		t.Fatalf("a live leader was killed (probe = %v)", got)
	}
}

// waitForPIDFree waits until no process (zombie included) holds pid: the
// test helper's own Wait goroutine reaps the killed leader.
func waitForPIDFree(t *testing.T, pid int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for pidAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("PID %d still held after %s", pid, within)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

/* --------------------------------------------------------------------------
   Which session does a process belong to (cross-session messaging)
   -------------------------------------------------------------------------- */

const owningSessionBootID = "boot-owning"

// startOwnedSessionTree starts a session process that carries sessionID's
// owner marker, records it in ledger, and has it start one descendant (with
// childOwner as its marker when given, else the inherited one). It returns
// the session process and the descendant's pid.
func startOwnedSessionTree(t *testing.T, ledger *spawnLedger, sessionID string, childOwner ...string) (*exec.Cmd, int) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	env := []string{
		mockSessionKillChildPidEnv, pidFile,
		sessionOwnerEnvVar, sessionOwnerValue(owningSessionBootID, sessionID),
	}
	if len(childOwner) > 0 {
		env = append(env, mockLedgerTreeChildOwnerEnv, childOwner[0])
	}
	cmd, stdin := startLedgerChild(t, "ledger-tree-on-stdin", env...)
	ledger.BeginSpawn(sessionID)
	ledger.TrackProcess(sessionID, cmd.Process, startedSuspended(cmd))
	if _, err := stdin.Write([]byte("go\n")); err != nil {
		t.Fatal(err)
	}
	childPID := readPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })
	return cmd, childPID
}

func newOwningSessionLedger(t *testing.T) *spawnLedger {
	t.Helper()
	return newRealLedger(t, filepath.Join(t.TempDir(), spawnLedgerFileName), owningSessionBootID)
}

// TestFindOwningSession_AProcessTheSessionStarted: the session process and
// what it started belong to the session; the marker they inherited agrees.
func TestFindOwningSession_AProcessTheSessionStarted(t *testing.T) {
	ledger := newOwningSessionLedger(t)
	cmd, childPID := startOwnedSessionTree(t, ledger, "s-a")

	for name, pid := range map[string]int{"the session process": cmd.Process.Pid, "its descendant": childPID} {
		if got, ok := ledger.SessionOfProcess(pid); !ok || got != "s-a" {
			t.Errorf("%s: session = %q, %v; want s-a", name, got, ok)
		}
	}
}

// TestFindOwningSession_RejectsAChangedMarker: a process in one session's
// tree that changed its marker is nobody's. It is not the session the marker
// names (the tree says otherwise) and no longer the session of its tree (the
// marker says otherwise). A removed marker is the same.
func TestFindOwningSession_RejectsAChangedMarker(t *testing.T) {
	ledger := newOwningSessionLedger(t)
	// s-b is a real open session of this boot, with a process of its own.
	startOwnedSessionTree(t, ledger, "s-b")

	for name, marker := range map[string]string{
		"another session's marker": sessionOwnerValue(owningSessionBootID, "s-b"),
		"another boot's marker":    sessionOwnerValue("boot-earlier", "s-a"),
		"no marker":                "",
	} {
		cmd, childPID := startOwnedSessionTree(t, ledger, "s-a", marker)
		// The session process above it is found, so only the marker decides.
		if got, ok := ledger.SessionOfProcess(cmd.Process.Pid); !ok || got != "s-a" {
			t.Fatalf("%s: the session process itself = %q, %v", name, got, ok)
		}
		if got, ok := ledger.SessionOfProcess(childPID); ok {
			t.Errorf("%s: the process was taken for session %q", name, got)
		}
	}
}

// TestFindOwningSession_RejectsADetachedProcess: the session process is gone
// and its descendant was handed to init. It still carries the right marker,
// and the marker alone proves nothing.
func TestFindOwningSession_RejectsADetachedProcess(t *testing.T) {
	ledger := newOwningSessionLedger(t)
	cmd, childPID := startOwnedSessionTree(t, ledger, "s-a")
	root := recordedProcess(t, cmd.Process)
	if got, ok := ledger.SessionOfProcess(childPID); !ok || got != "s-a" {
		t.Fatalf("before the session process ended: session = %q, %v", got, ok)
	}

	if err := syscall.Kill(root.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitForProbe(t, root, processGone, 5*time.Second)
	waitForPIDFree(t, root.PID, 5*time.Second)
	if !pidAlive(childPID) {
		t.Fatal("the descendant did not outlive the session process")
	}
	env, err := processEnviron(childPID)
	if err != nil || !envHasSessionOwner(env, sessionOwnerValue(owningSessionBootID, "s-a")) {
		t.Fatalf("the detached process lost its marker (err = %v)", err)
	}

	if got, ok := ledger.SessionOfProcess(childPID); ok {
		t.Fatalf("a detached process was taken for session %q", got)
	}
}

// TestFindOwningSession_APIDTwoRecordsNameIsTheLiveOnes: a kept record of a
// process that is gone and a new session's process that got its number. The
// stale record must not hide the live session, whichever comes first.
func TestFindOwningSession_APIDTwoRecordsNameIsTheLiveOnes(t *testing.T) {
	ledger := newOwningSessionLedger(t)
	cmd, childPID := startOwnedSessionTree(t, ledger, "s-a")
	live := ownedSessionProcess{SessionID: "s-a", Process: recordedProcess(t, cmd.Process)}
	stale := live
	stale.SessionID = "s-gone"
	stale.Process.StartTime = "an earlier process of this number"

	for name, owned := range map[string][]ownedSessionProcess{
		"the stale record last":  {live, stale},
		"the stale record first": {stale, live},
	} {
		for _, pid := range []int{cmd.Process.Pid, childPID} {
			if got, ok := findOwningSession(pid, owned, owningSessionBootID); !ok || got != "s-a" {
				t.Errorf("%s: pid %d: session = %q, %v; want s-a", name, pid, got, ok)
			}
		}
	}
	// Alone, the stale record names nobody.
	if got, ok := findOwningSession(childPID, []ownedSessionProcess{stale}, owningSessionBootID); ok {
		t.Errorf("a record of a process that is gone was taken for session %q", got)
	}
}

// TestFindOwningSession_RejectsAProcessOfAnotherSession: a process is only
// ever its own session's, and a process the agent did not start is nobody's
// whatever marker it carries.
func TestFindOwningSession_RejectsAProcessOfAnotherSession(t *testing.T) {
	ledger := newOwningSessionLedger(t)
	rootA, childA := startOwnedSessionTree(t, ledger, "s-a")
	rootB, childB := startOwnedSessionTree(t, ledger, "s-b")

	for pid, want := range map[int]string{
		rootA.Process.Pid: "s-a", childA: "s-a",
		rootB.Process.Pid: "s-b", childB: "s-b",
	} {
		if got, ok := ledger.SessionOfProcess(pid); !ok || got != want {
			t.Errorf("pid %d: session = %q, %v; want %s", pid, got, ok, want)
		}
	}

	// Asked about s-a's processes only, s-b's are not found at all.
	onlyA := []ownedSessionProcess{{SessionID: "s-a", Process: recordedProcess(t, rootA.Process)}}
	for _, pid := range []int{rootB.Process.Pid, childB} {
		if got, ok := findOwningSession(pid, onlyA, owningSessionBootID); ok {
			t.Errorf("pid %d of s-b was taken for session %q", pid, got)
		}
	}

	// Started by this test and not recorded: it carries s-a's marker and has
	// no session.
	stranger, _ := startLedgerChild(t, "grok-smoke-hang", sessionOwnerEnvVar, sessionOwnerValue(owningSessionBootID, "s-a"))
	recordedProcess(t, stranger.Process)
	if got, ok := ledger.SessionOfProcess(stranger.Process.Pid); ok {
		t.Fatalf("a process the agent did not start was taken for session %q", got)
	}
}

// TestFindOwningSession_NeverMatchesAReusedPID: the recorded session process
// exited and another process now has its PID. Nothing below it is the
// session's.
func TestFindOwningSession_NeverMatchesAReusedPID(t *testing.T) {
	cmd, _ := startLedgerChild(t, "grok-smoke-hang", sessionOwnerEnvVar, sessionOwnerValue(owningSessionBootID, "s-a"))
	rec := recordedProcess(t, cmd.Process)
	if got, ok := findOwningSession(rec.PID, []ownedSessionProcess{{SessionID: "s-a", Process: rec}}, owningSessionBootID); !ok || got != "s-a" {
		t.Fatalf("the recorded process itself: session = %q, %v", got, ok)
	}
	reused := rec
	reused.StartTime = "another-start-time"
	if got, ok := findOwningSession(rec.PID, []ownedSessionProcess{{SessionID: "s-a", Process: reused}}, owningSessionBootID); ok {
		t.Fatalf("a reused PID was taken for session %q", got)
	}
}

// TestSessionTreesListTheWholeGroup: the tree is the recorded process and what
// it started; an exited leader leaves only the child.
func TestSessionTreesListTheWholeGroup(t *testing.T) {
	l := newOwningSessionLedger(t)
	cmd, childPID := startOwnedSessionTree(t, l, "s-tree")
	// A session of its own, whose group must not run into the other's.
	other, _ := startLedgerChild(t, "grok-smoke-hang")
	l.BeginSpawn("s-other")
	l.TrackProcess("s-other", other.Process, false)

	trees := l.sessionTrees()
	if len(trees) != 2 || !trees[0].Known || !trees[1].Known {
		t.Fatalf("trees = %+v, want two known trees", trees)
	}
	slices.Sort(trees[0].PIDs)
	want := []int{cmd.Process.Pid, childPID}
	slices.Sort(want)
	if trees[0].SessionID != "s-tree" || !slices.Equal(trees[0].PIDs, want) {
		t.Fatalf("tree = %+v, want %v", trees[0], want)
	}
	if trees[1].SessionID != "s-other" || !slices.Equal(trees[1].PIDs, []int{other.Process.Pid}) {
		t.Fatalf("tree = %+v, want %d alone", trees[1], other.Process.Pid)
	}

	if err := syscall.Kill(cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if !waitUntil(time.Now().Add(10*time.Second), func() bool {
		return slices.Equal(l.sessionTrees()[0].PIDs, []int{childPID})
	}) {
		t.Fatalf("tree = %+v, want only the child %d", l.sessionTrees()[0], childPID)
	}
}
