//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// What a released session left in its Job Object is counted and logged, and
// runs on. A process that is in no job stays out of reach, and hides nothing.
func TestLeftoverSweep_CountsWhatIsLeftInAReleasedJob(t *testing.T) {
	sweep := withLeftoverSweep(t)
	sweep.find = newLeftoverSweeper().find
	l := newRealLedger(t, filepath.Join(t.TempDir(), spawnLedgerFileName), newBootID())
	globalSpawnLedger = l
	recordEnds(l, &sweep.ended)

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd, stdin := startOwnedChild(t, "ledger-tree-on-stdin", mockSessionKillChildPidEnv, pidFile)
	l.BeginSpawn("t52-job")
	l.TrackProcess("t52-job", cmd.Process, startedSuspended(cmd))
	root := recordedProcess(t, cmd.Process)
	jobless, _ := startOwnedChild(t, "grok-smoke-hang")
	l.TrackProcess("t52-job", jobless.Process, startedSuspended(jobless))
	l.mu.Lock()
	l.releaseJobLocked(jobless.Process.Pid)
	l.mu.Unlock()
	if _, err := stdin.Write([]byte("go\n")); err != nil {
		t.Fatal(err)
	}
	child := recordedProcess(t, proc(readPIDFile(t, pidFile)))
	childProc, err := os.FindProcess(child.PID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = childProc.Kill() })

	sweep.at(0)
	if got := *sweep.lastCounts(); got != (loadOrphans{Mode: leftoverModeDryRun}) {
		t.Fatalf("an open session's processes were counted: %+v", got)
	}
	_ = cmd.Process.Kill()
	waitForProbe(t, root, processGone, 10*time.Second)
	l.ReleaseSession("t52-job")
	// The release may end them, and here it could not. The sweep may not.
	sweep.ended = nil

	sweep.at(3 * time.Minute)
	sweep.at(6 * time.Minute)
	// A console host may be in the job as well.
	got := *sweep.lastCounts()
	if got.WouldEnd < 1 || got.Seen != got.WouldEnd || got.InUse != 0 || got.Ended != 0 {
		t.Fatalf("counts = %+v, want the job's processes as candidates", got)
	}
	suffix := fmt.Sprintf("pid=%d start=%s session=t52-job", child.PID, child.StartTime)
	if !slices.ContainsFunc(sweep.lines, func(line string) bool {
		return strings.HasPrefix(line, `would end: kind=job name="`) && !strings.Contains(line, `name=""`) && strings.HasSuffix(line, suffix)
	}) {
		t.Fatalf("log = %q, want a line that ends with %q", sweep.lines, suffix)
	}
	outOfReach := fmt.Sprintf(" pid=%d ", jobless.Process.Pid)
	if slices.ContainsFunc(sweep.lines, func(line string) bool { return strings.Contains(line, outOfReach) }) {
		t.Fatalf("log = %q, want nothing of the process without a job", sweep.lines)
	}

	sweep.adoptMode(leftoverModeEnforce)
	sweep.at(9 * time.Minute)
	if got := *sweep.lastCounts(); got.WouldEnd != 0 || got.InUse != got.Seen || got.Seen < 1 {
		t.Fatalf("counts = %+v, want every candidate in use", got)
	}
	if got := probeRecordedProcess(child); got != processOurs {
		t.Fatalf("the leftover was ended (probe = %v)", got)
	}

	l.mu.Lock()
	l.releaseJobLocked(cmd.Process.Pid)
	l.mu.Unlock()
	sweep.at(12 * time.Minute)
	if got := sweep.lastCounts().Seen; got != 0 {
		t.Fatalf("seen = %d without a job, want 0", got)
	}
}
