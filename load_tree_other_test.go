//go:build !windows

package main

import (
	"os"
	"os/exec"
	"slices"
	"syscall"
	"testing"
	"time"
)

// keepRecord adds rec to sessionID's entry, as UntrackProcess keeps the record
// of a turn that left processes behind.
func keepRecord(l *spawnLedger, sessionID string, rec ledgerProcess) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	e := l.currentLocked(sessionID)
	e.PIDs = append(e.PIDs, rec)
}

// reusedRecord is rec as it reads once its PID belongs to another process.
func reusedRecord(rec ledgerProcess) ledgerProcess {
	rec.StartTime += "1"
	return rec
}

func onlyTree(t *testing.T, l *spawnLedger) sessionTree {
	t.Helper()
	trees := l.sessionTrees()
	if len(trees) != 1 {
		t.Fatalf("trees = %+v, want one", trees)
	}
	return trees[0]
}

func expectTree(t *testing.T, step string, l *spawnLedger, known bool, pids ...int) {
	t.Helper()
	tree := onlyTree(t, l)
	got := slices.Sorted(slices.Values(tree.PIDs))
	slices.Sort(pids)
	if tree.Known != known || !slices.Equal(got, pids) {
		t.Fatalf("%s: tree = %+v, want %v known %v", step, tree, pids, known)
	}
}

// countEnvironReads counts the environments read, and fails the test for one
// read under the ledger's lock.
func countEnvironReads(t *testing.T, l *spawnLedger) *int {
	t.Helper()
	previous := ownershipEnviron
	t.Cleanup(func() { ownershipEnviron = previous })
	reads := 0
	ownershipEnviron = func(pid int) ([]string, error) {
		reads++
		if !l.mu.TryLock() {
			t.Error("an environment was read under the ledger's lock")
		} else {
			l.mu.Unlock()
		}
		return previous(pid)
	}
	return &reads
}

// endLeader kills only the process a group is named after, and waits until
// nothing holds its PID.
func endLeader(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := syscall.Kill(cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitForPIDFree(t, cmd.Process.Pid, 10*time.Second)
}

// startMemberOf starts a process in an existing group, with owner as its marker,
// and waits until the marker can be read.
func startMemberOf(t *testing.T, pgid int, owner string) *exec.Cmd {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self)
	cmd.Env = setEnvVar(setEnvVar(os.Environ(), mockCLIEnvVar, "grok-smoke-hang"), sessionOwnerEnvVar, owner)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if !waitUntil(time.Now().Add(10*time.Second), func() bool {
		env, err := processEnviron(cmd.Process.Pid)
		return err == nil && envHasSessionOwner(env, owner)
	}) {
		t.Fatalf("setup: the marker of %d cannot be read", cmd.Process.Pid)
	}
	return cmd
}

// TestSessionTreesLeaveOutAGroupThatReusedTheNumber: a turn's record outlived
// its group, and an unrelated program leads a group of that number now. The
// session still reports a true figure from its own process, then and after.
func TestSessionTreesLeaveOutAGroupThatReusedTheNumber(t *testing.T) {
	l := newOwningSessionLedger(t)
	stranger, strangerChild := startOwnedSessionTree(t, newOwningSessionLedger(t), "s-other", "")
	keepRecord(l, "s", reusedRecord(recordedProcess(t, stranger.Process)))
	own, _ := startLedgerChild(t, "grok-smoke-hang")
	l.TrackProcess("s", own.Process, false)
	pid := own.Process.Pid

	rss := map[int]uint64{
		pid:                  100 * bytesPerMB,
		stranger.Process.Pid: 4000 * bytesPerMB,
		strangerChild:        4000 * bytesPerMB,
	}
	withLoadProbes(t, nil, nil, 0, false, 0, nil, rss)
	loadProbeSessionTrees = l.sessionTrees
	reporter := &loadReporter{}
	want := loadSession{ID: "s", RssMB: 100, PeakMB: 100, Procs: 1, Read: 1}
	if got := reporter.measureSessions(); len(got) != 1 || got[0] != want {
		t.Fatalf("sessions = %+v, want %+v", got, want)
	}

	// The group lives on without the process that proved it is another's, and the
	// session's own peak still rises.
	endLeader(t, stranger)
	rss[pid] = 200 * bytesPerMB
	want.RssMB, want.PeakMB = 200, 200
	if got := reporter.measureSessions(); len(got) != 1 || got[0] != want {
		t.Fatalf("after the other leader exited: %+v, want %+v", got, want)
	}
}

// TestSessionTreesCountALeaderlessGroupOnlyWithTheMarker: whose group it is
// shows only in its members once the leader is gone.
func TestSessionTreesCountALeaderlessGroupOnlyWithTheMarker(t *testing.T) {
	for name, marker := range map[string]string{
		"no marker":                "",
		"another session's marker": sessionOwnerValue(owningSessionBootID, "s-b"),
		"another boot's marker":    sessionOwnerValue("boot-earlier", "s"),
	} {
		t.Run(name, func(t *testing.T) {
			l := newOwningSessionLedger(t)
			cmd, child := startOwnedSessionTree(t, l, "s", marker)
			reads := countEnvironReads(t, l)
			expectTree(t, "its leader is there", l, true, cmd.Process.Pid, child)
			if *reads != 0 {
				t.Fatalf("%d environments read while the leader was there", *reads)
			}

			endLeader(t, cmd)
			expectTree(t, "unproved", l, false)

			// One member that carries the marker proves the whole group.
			marked := startMemberOf(t, cmd.Process.Pid, sessionOwnerValue(owningSessionBootID, "s"))
			expectTree(t, "one marked", l, true, child, marked.Process.Pid)

			// Once all of it has exited the record holds nothing back.
			_ = marked.Process.Kill()
			_ = marked.Wait()
			if err := syscall.Kill(child, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			if !waitUntil(time.Now().Add(10*time.Second), func() bool { return onlyTree(t, l).Known }) {
				t.Fatalf("tree = %+v after the whole group exited", onlyTree(t, l))
			}
			own, _ := startLedgerChild(t, "grok-smoke-hang")
			l.TrackProcess("s", own.Process, false)
			expectTree(t, "the next turn", l, true, own.Process.Pid)
		})
	}
}

// TestSessionTreesOfARecordWithoutAStartTime: nothing says that the process at
// the PID is the recorded one, so its group needs the marker.
func TestSessionTreesOfARecordWithoutAStartTime(t *testing.T) {
	for name, c := range map[string]struct {
		session string
		known   bool
	}{
		"its own group":   {"s", true},
		"another's group": {"s-other", false},
	} {
		t.Run(name, func(t *testing.T) {
			cmd, child := startOwnedSessionTree(t, newOwningSessionLedger(t), c.session)
			rec := recordedProcess(t, cmd.Process)
			rec.StartTime = ""
			l := newOwningSessionLedger(t)
			keepRecord(l, "s", rec)
			if c.known {
				expectTree(t, name, l, true, cmd.Process.Pid, child)
			} else {
				expectTree(t, name, l, false)
			}
		})
	}
}

// TestSessionTreesLeaveOutAReusedPIDThatLeadsNoGroup: the number belongs to a
// process inside somebody else's group.
func TestSessionTreesLeaveOutAReusedPIDThatLeadsNoGroup(t *testing.T) {
	_, member := startOwnedSessionTree(t, newOwningSessionLedger(t), "s-other")
	rec := reusedRecord(recordedProcess(t, proc(member)))
	if rec.PGID != 0 {
		t.Fatalf("setup: %d leads a group", member)
	}

	led := rec
	led.PGID = led.PID
	l := newOwningSessionLedger(t)
	keepRecord(l, "s", led)
	expectTree(t, "recorded as a leader", l, true)

	// Never a leader: what it started cannot be known, and the PID is not its.
	l = newOwningSessionLedger(t)
	keepRecord(l, "s", rec)
	expectTree(t, "recorded without a group", l, false)
}

// TestGroupTreeCountsALeaderMissingFromTheList: the recorded process is there but
// was not among the members, so it is counted and the list is not the whole tree.
func TestGroupTreeCountsALeaderMissingFromTheList(t *testing.T) {
	l := newOwningSessionLedger(t)
	cmd, child := startOwnedSessionTree(t, l, "s")
	o := ownedSessionProcess{SessionID: "s", Process: recordedProcess(t, cmd.Process)}
	tree := l.groupTree(o, []groupMember{{PID: child}})
	if tree.Known || tree.Over || !slices.Equal(tree.PIDs, []int{child, cmd.Process.Pid}) {
		t.Fatalf("tree = %+v, want %d and its leader %d, not known", tree, child, cmd.Process.Pid)
	}
}

// TestSessionTreesTrustAnUnreapedLeader: an exited leader that nobody waited
// for still holds the number, so no marker is needed.
func TestSessionTreesTrustAnUnreapedLeader(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	cmd := exec.Command(sh, "-c", "sleep 60 & read go")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	ownProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL); _ = cmd.Wait() })
	l := newOwningSessionLedger(t)
	l.TrackProcess("s", cmd.Process, false)
	if !waitUntil(time.Now().Add(10*time.Second), func() bool { return len(onlyTree(t, l).PIDs) == 2 }) {
		t.Fatalf("setup: tree = %+v, want the shell and its child", onlyTree(t, l))
	}

	_ = stdin.Close()
	waitForProbe(t, recordedProcess(t, cmd.Process), processGone, 10*time.Second)
	reads := countEnvironReads(t, l)
	if tree := onlyTree(t, l); !tree.Known || len(tree.PIDs) != 1 || tree.PIDs[0] == pgid || *reads != 0 {
		t.Fatalf("tree = %+v after %d environment reads, want the child alone and none", tree, *reads)
	}
}
