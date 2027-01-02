// The leftover sweep's rules (leftover_sweep.go) without a real process. Real
// ones: leftover_sweep_unix_test.go, leftover_sweep_windows_test.go.
package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// fakeSweep is a sweeper on a clock and on findings that the test sets.
type fakeSweep struct {
	*leftoverSweeper
	start time.Time
	found []leftover
	lines []string
	// ended records every call that would end a process.
	ended []string
}

// withLeftoverSweep makes a fake the app's sweeper, with no mode of the
// computer's own, and fails the test when anything was ended.
func withLeftoverSweep(t *testing.T) *fakeSweep {
	t.Helper()
	t.Setenv(leftoverModeEnvVar, "")
	f := &fakeSweep{leftoverSweeper: newLeftoverSweeper(), start: time.Now()}
	f.leftoverSweeper.find = func(time.Time) (leftoverScan, bool) { return leftoverScan{Found: f.found}, true }
	f.leftoverSweeper.log = func(line string) { f.lines = append(f.lines, line) }
	prevSweep, prevLedger := globalLeftoverSweep, globalSpawnLedger
	globalLeftoverSweep = f.leftoverSweeper
	globalSpawnLedger = newTestLedger(t, t.TempDir(), newBootID())
	recordEnds(globalSpawnLedger, &f.ended)
	t.Cleanup(func() {
		globalLeftoverSweep, globalSpawnLedger = prevSweep, prevLedger
		if len(f.ended) != 0 {
			t.Errorf("the sweep ended something: %v", f.ended)
		}
	})
	return f
}

// recordEnds replaces the ledger's ways to end a process.
func recordEnds(l *spawnLedger, ended *[]string) {
	l.end = func(p ledgerProcess, _ time.Duration) processProbeResult {
		*ended = append(*ended, fmt.Sprintf("end %d", p.PID))
		return processUnknown
	}
	l.endLeftovers = func(p ledgerProcess, _ uintptr, _ string) bool {
		*ended = append(*ended, fmt.Sprintf("endLeftovers %d", p.PID))
		return false
	}
}

// at sweeps with the clock that long after the start.
func (f *fakeSweep) at(after time.Duration) {
	f.leftoverSweeper.now = func() time.Time { return f.start.Add(after) }
	f.sweep()
}

func finishedLeftover(pid int, session string) leftover {
	return leftover{
		Process: sweptProcess{PID: pid, Name: "node", StartToken: fmt.Sprintf("tok-%d", pid)},
		Session: session,
		Kind:    leftoverKindDetached,
		Class:   leftoverFinished,
	}
}

// What the sweep writes names processes and sessions, so it goes to agent.log
// and never to stdout, which a terminal-managed run publishes to the server.
func TestLeftoverSweepLogsToTheLocalFileOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", logFileName)
	rw, err := newRotatingWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	prev := teeFile.Load()
	teeFile.Store(rw)
	t.Cleanup(func() {
		teeFile.Store(prev)
		_ = rw.f.Close()
	})

	f := withLeftoverSweep(t)
	f.leftoverSweeper.log = newLeftoverSweeper().log
	f.found = []leftover{finishedLeftover(4321, "session-1")}
	out := captureStdoutStderr(t, func() {
		f.at(0)
		f.at(leftoverStrikeSpacing)
	})
	if out != "" {
		t.Errorf("the sweep wrote %q outside agent.log", out)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); strings.Count(got, "\n") != 1 || !strings.Contains(got, "[leftover-sweep] would end:") ||
		!strings.Contains(got, "pid=4321") || !strings.Contains(got, "session=session-1") {
		t.Errorf("agent.log = %q, want one line that names the process", got)
	}
}

func TestClassifyLeftover(t *testing.T) {
	ctx := leftoverContext{
		CurrentBoot:   "boot-now",
		Boots:         map[string]bool{"boot-now": true, "boot-before": true},
		FullyRecorded: true,
		Live:          func(id string) bool { return id == "live" },
	}
	unproven := ctx
	unproven.FullyRecorded = false
	for _, c := range []struct {
		name, marker string
		ctx          leftoverContext
		want         leftoverClass
	}{
		{"an open session of this boot", "boot-now:live", ctx, leftoverInUse},
		{"a released session of this boot", "boot-now:ended", ctx, leftoverFinished},
		{"an earlier boot", "boot-before:live", ctx, leftoverFinished},
		{"an earlier boot, this one not fully recorded", "boot-before:ended", unproven, leftoverFinished},
		{"this boot, not fully recorded", "boot-now:ended", unproven, leftoverInUse},
		{"another channel's app", "boot-other:ended", ctx, leftoverForeign},
		{"another channel's app, this one not fully recorded", "boot-other:ended", unproven, leftoverForeign},
		{"no marker", "", ctx, leftoverForeign},
		{"no session", "boot-now:", ctx, leftoverForeign},
		{"no boot", ":ended", ctx, leftoverForeign},
		{"no colon", "boot-now", ctx, leftoverForeign},
		{"a session that would forge a log line", "boot-now:ended\n[update] done", ctx, leftoverForeign},
		{"a session with a terminal sequence", "boot-now:ended\x1b[2J", ctx, leftoverForeign},
		{"a session too long to be one", "boot-now:" + strings.Repeat("s", 129), ctx, leftoverForeign},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, session := classifyLeftover(c.marker, c.ctx)
			if got != c.want {
				t.Fatalf("class = %v, want %v", got, c.want)
			}
			if got != leftoverForeign && sessionOwnerValue(strings.SplitN(c.marker, ":", 2)[0], session) != c.marker {
				t.Fatalf("session = %q, not the marker's", session)
			}
		})
	}
	// The boot ends at the first colon.
	if _, session := classifyLeftover("boot-before:a:b", ctx); session != "a:b" {
		t.Fatalf("session = %q, want a:b", session)
	}
}

func TestEffectiveLeftoverMode(t *testing.T) {
	for _, c := range []struct{ local, server, want string }{
		{"", "", leftoverModeDryRun},
		{"", "dryrun", leftoverModeDryRun},
		{"", "enforce", leftoverModeEnforce},
		{"", "disabled", leftoverModeDryRun},
		{"", "ENFORCE", leftoverModeDryRun},
		{"", "anything", leftoverModeDryRun},
		{"dryrun", "enforce", leftoverModeDryRun},
		{"enforce", "", leftoverModeDryRun},
		{"enforce", "dryrun", leftoverModeDryRun},
		{"enforce", "enforce", leftoverModeEnforce},
		{"anything", "enforce", leftoverModeDryRun},
		{"disabled", "", leftoverModeDisabled},
		{"disabled", "enforce", leftoverModeDisabled},
	} {
		if got := effectiveLeftoverMode(c.local, c.server); got != c.want {
			t.Errorf("local %q, server %q = %q, want %q", c.local, c.server, got, c.want)
		}
	}
}

func TestLeftoverStrikes(t *testing.T) {
	process := finishedLeftover(41, "ended")
	reused := process
	reused.Process.StartToken = "tok-another"
	open := process
	open.Class = leftoverInUse
	type step struct {
		after     time.Duration
		found     []leftover
		candidate bool
	}
	for _, c := range []struct {
		name  string
		steps []step
	}{
		{"two sightings two minutes apart", []step{
			{0, []leftover{process}, false}, {2 * time.Minute, []leftover{process}, true}, {2*time.Minute + time.Second, []leftover{process}, true},
		}},
		{"a sighting 30 seconds later is no strike", []step{
			{0, []leftover{process}, false}, {30 * time.Second, []leftover{process}, false}, {2 * time.Minute, []leftover{process}, true},
		}},
		{"another process with the same PID starts over", []step{
			{0, []leftover{process}, false}, {3 * time.Minute, []leftover{reused}, false}, {6 * time.Minute, []leftover{reused}, true},
		}},
		{"a process that was gone starts over", []step{
			{0, []leftover{process}, false}, {3 * time.Minute, nil, false}, {6 * time.Minute, []leftover{process}, false},
		}},
		{"one whose session is open again starts over", []step{
			{0, []leftover{process}, false}, {3 * time.Minute, []leftover{open}, false}, {6 * time.Minute, []leftover{process}, false},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			sweep := withLeftoverSweep(t)
			for i, s := range c.steps {
				sweep.found = s.found
				sweep.at(s.after)
				if got := sweep.lastCounts().WouldEnd == 1; got != s.candidate {
					t.Fatalf("step %d: candidate = %v, want %v", i, got, s.candidate)
				}
			}
		})
	}
}

// A runaway tree is what the count has to show, so every process of a full sweep
// keeps its strikes. What a sweep no longer finds is forgotten.
func TestLeftoverStrikesOfAFullSweep(t *testing.T) {
	sweep := withLeftoverSweep(t)
	for pid := 1; pid <= leftoverSweepMaxProcesses; pid++ {
		sweep.found = append(sweep.found, finishedLeftover(pid, "ended"))
	}
	sweep.at(0)
	sweep.at(leftoverSweepInterval)
	if got := sweep.lastCounts().WouldEnd; got != leftoverSweepMaxProcesses {
		t.Fatalf("wouldEnd = %d, want %d", got, leftoverSweepMaxProcesses)
	}
	sweep.found = sweep.found[:1]
	sweep.at(2 * leftoverSweepInterval)
	if got := len(sweep.strikes); got != 1 {
		t.Fatalf("%d processes remembered, want only the one still found", got)
	}
}

func TestLeftoverSweepDryRunLogsEachCandidateOnce(t *testing.T) {
	sweep := withLeftoverSweep(t)
	process := finishedLeftover(41, "ended")
	process.Process.Name = "no\x1b[2Jde"
	open := finishedLeftover(42, "open")
	open.Class = leftoverInUse
	sweep.found = []leftover{process, open}

	sweep.at(0)
	if len(sweep.lines) != 0 {
		t.Fatalf("one sighting was logged: %q", sweep.lines)
	}
	want := loadOrphans{Mode: leftoverModeDryRun, Seen: 2, InUse: 1}
	if got := *sweep.lastCounts(); got != want {
		t.Fatalf("counts = %+v, want %+v", got, want)
	}
	for _, after := range []time.Duration{3 * time.Minute, 6 * time.Minute, 9 * time.Minute} {
		sweep.at(after)
		want.WouldEnd = 1
		if got := *sweep.lastCounts(); got != want {
			t.Fatalf("counts = %+v, want %+v", got, want)
		}
	}
	line := `would end: kind=detached name="no\x1b[2Jde" pid=41 start=tok-41 session=ended`
	if !reflect.DeepEqual(sweep.lines, []string{line}) {
		t.Fatalf("log = %q, want %q once", sweep.lines, line)
	}
}

func TestLeftoverSweepEnforceWaitsForAConfirmation(t *testing.T) {
	sweep := withLeftoverSweep(t)
	sweep.adoptMode(leftoverModeEnforce)
	sweep.found = []leftover{finishedLeftover(41, "ended")}
	sweep.at(0)
	sweep.at(3 * time.Minute)
	sweep.at(6 * time.Minute)
	want := loadOrphans{Mode: leftoverModeEnforce, Seen: 1, InUse: 1}
	if got := *sweep.lastCounts(); got != want {
		t.Fatalf("counts = %+v, want %+v", got, want)
	}
	if len(sweep.lines) != 1 || !strings.Contains(sweep.lines[0], "awaiting confirmation") {
		t.Fatalf("log = %q, want one line that awaits confirmation", sweep.lines)
	}
}

func TestLeftoverSweepDisabledLooksAtNothing(t *testing.T) {
	sweep := withLeftoverSweep(t)
	t.Setenv(leftoverModeEnvVar, leftoverModeDisabled)
	sweep.adoptMode(leftoverModeEnforce)
	sweep.find = func(time.Time) (leftoverScan, bool) {
		t.Error("a disabled sweep listed processes")
		return leftoverScan{}, true
	}
	sweep.at(0)
	if got := *sweep.lastCounts(); got != (loadOrphans{Mode: leftoverModeDisabled}) {
		t.Fatalf("counts = %+v, want the mode alone", got)
	}
	if len(sweep.lines) != 0 {
		t.Fatalf("a disabled sweep logged %q", sweep.lines)
	}
}

func TestLeftoverSweepKeepsTheLastCountsWhenTheListingFails(t *testing.T) {
	sweep := withLeftoverSweep(t)
	sweep.found = []leftover{finishedLeftover(41, "ended")}
	sweep.at(0)
	find := sweep.find
	sweep.find = func(time.Time) (leftoverScan, bool) { return leftoverScan{}, false }
	sweep.at(3 * time.Minute)
	if got := sweep.lastCounts().Seen; got != 1 {
		t.Fatalf("seen = %d after a listing that failed, want the last finished sweep's 1", got)
	}
	sweep.find = find
	sweep.at(6 * time.Minute)
	if got := sweep.lastCounts().WouldEnd; got != 1 {
		t.Fatalf("wouldEnd = %d, want 1: a listing that failed proves nothing gone", got)
	}
}

func TestLeftoverSweepSaysOnceThatItLeftProcessesOut(t *testing.T) {
	sweep := withLeftoverSweep(t)
	sweep.find = func(time.Time) (leftoverScan, bool) { return leftoverScan{Truncated: true}, true }
	sweep.at(0)
	sweep.at(5 * time.Minute)
	if len(sweep.lines) != 1 || !strings.Contains(sweep.lines[0], fmt.Sprint(leftoverSweepMaxProcesses)) {
		t.Fatalf("log = %q, want one line about the limit", sweep.lines)
	}
}

func TestLeftoverSweepStandsStillDuringAShutdown(t *testing.T) {
	sweep := withLeftoverSweep(t)
	previous := shutdownInProgress.Swap(true)
	t.Cleanup(func() { shutdownInProgress.Store(previous) })
	sweep.at(0)
	if got := sweep.lastCounts(); got != nil {
		t.Fatalf("swept during a shutdown: %+v", got)
	}
}

func TestLeftoverSweepCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var sweeps []time.Duration
		s := newLeftoverSweeper()
		s.find = func(now time.Time) (leftoverScan, bool) {
			sweeps = append(sweeps, now.Sub(start))
			return leftoverScan{}, true
		}
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() { s.run(stop); close(done) }()

		time.Sleep(time.Minute)
		for range 5 { // five releases, 10 seconds apart
			s.kick()
			s.kick()
			time.Sleep(10 * time.Second)
		}
		time.Sleep(10 * time.Minute)
		close(stop)
		<-done
		s.kick()
		time.Sleep(time.Hour)

		want := []time.Duration{time.Minute + 40*time.Second + 30*time.Second, 5 * time.Minute, 10 * time.Minute}
		if !reflect.DeepEqual(sweeps, want) {
			t.Fatalf("sweeps at %v, want %v", sweeps, want)
		}
	})
}

func TestReleasingASessionAsksForASweep(t *testing.T) {
	helperFakeKeepAwake(t)
	sweep := withLeftoverSweep(t)
	openLedgerLogicalSession("t52-release")
	if len(sweep.kicked) != 0 {
		t.Fatal("opening a session asked for a sweep")
	}
	releaseLedgerSession("t52-release")
	releaseLedgerSession("t52-release")
	if len(sweep.kicked) != 1 {
		t.Fatal("releasing a session asked for no sweep")
	}
}

// The sweep proves where a process came from, never that it is abandoned, so
// nothing in its files may even name a way to end, signal or start one.
func TestLeftoverSweepHasNoWayToEndAProcess(t *testing.T) {
	forbidden := map[string]bool{
		"Kill": true, "KillProcessTree": true, "killProcessGroup": true, "Signal": true, "SendSignal": true,
		"SIGKILL": true, "SIGTERM": true, "SIGSTOP": true, "Terminate": true, "TerminateProcess": true,
		"TerminateJobObject": true, "Suspend": true, "signalRecordedGroup": true, "end": true,
		"endLeftovers": true, "endLeftoversOf": true, "endLeftoverProcessTree": true, "endRecordedProcess": true, "endRecordedGit": true,
		"EndTurnLeftovers": true, "RunBootReap": true, "ReleaseSession": true, "UntrackProcess": true,
		"releaseLedgerSession": true, "releaseJob": true, "releaseJobLocked": true, "releaseSessionJob": true,
		"Command": true, "CommandContext": true, "StartProcess": true, "FindProcess": true,
	}
	files, err := filepath.Glob("leftover_sweep*.go")
	if err != nil {
		t.Fatal(err)
	}
	read := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		read++
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && forbidden[id.Name] {
				t.Errorf("%s names %s", fset.Position(id.Pos()), id.Name)
			}
			return true
		})
	}
	if read != 5 {
		t.Fatalf("read %d files, want the 5 of the sweep", read)
	}
}
