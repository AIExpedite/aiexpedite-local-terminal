package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strconv"
	"strings"
	"time"
)

// ─────────────────────────── bounded suite teardown ───────────────────────────
//
// What TestMain does after m.Run returns. It used to be unbounded and silent: a
// serial child sweep with an unbounded taskkill per child, a sandbox removal,
// and a persistent PowerShell host nobody shut down. A suite that passed every
// test could then sit past its ceiling, or exit while a descendant still held
// its output, so `go test` printed "*** Test I/O incomplete" and failed the
// package with no test named.
//
// Now teardown is a fixed sequence of named phases. Each runs in its own
// goroutine under its own budget and is abandoned, never awaited, when it
// overruns; the whole sequence has an overall deadline. One redacted summary
// line ("suite teardown: ...") always reports what happened, and a
// "suite watchdog:" block follows it naming any overrun phase and any child
// that survived.

const (
	teardownPhaseStopWatchdog   = "stop-watchdog"
	teardownPhaseShutdownHosts  = "shutdown-hosts"
	teardownPhaseSweepChildren  = "sweep-children"
	teardownPhaseVerifyChildren = "verify-children"
	teardownPhaseRemoveSandbox  = "remove-sandbox"
)

// suiteTeardownBudgetSet holds every teardown budget. The per-phase budgets
// add up to 106 s, inside the 2-minute overall deadline.
type suiteTeardownBudgetSet struct {
	stopWatchdog   time.Duration
	shutdownHosts  time.Duration
	sweepChildren  time.Duration
	verifyChildren time.Duration
	removeSandbox  time.Duration
	overall        time.Duration
}

// suiteTeardownBudgets is read when teardown starts, so a test running inside
// m.Run can shorten it for its own sub-suite (TestSuiteTeardownFixture does).
// Unit tests pass their budgets to runSuiteTeardownWithBudget instead.
var suiteTeardownBudgets = suiteTeardownBudgetSet{
	stopWatchdog:   time.Second,
	shutdownHosts:  10 * time.Second,
	sweepChildren:  45 * time.Second,
	verifyChildren: 5 * time.Second,
	removeSandbox:  45 * time.Second,
	overall:        2 * time.Minute,
}

// teardownPhaseKind says how the runner reads a phase's result.
type teardownPhaseKind int

const (
	teardownPhasePlain teardownPhaseKind = iota
	// teardownPhaseSweep reports how many children it ended.
	teardownPhaseSweep
	// teardownPhaseVerify reports the children still alive; any survivor
	// fails the suite.
	teardownPhaseVerify
	// teardownPhaseRemoval is skipped once an earlier phase overran or found
	// survivors: a live child holds files open in what it would remove, and
	// an abandoned goroutine may still be working there.
	teardownPhaseRemoval
)

type teardownPhaseResult struct {
	ended      int
	survivors  []testChildRecord
	unreadable int
	failures   int
	// errKind is a fixed word describing a failure (teardownErrKind), never
	// an error's text, which carries paths.
	errKind string
}

type teardownPhase struct {
	name   string
	budget time.Duration
	kind   teardownPhaseKind
	run    func() teardownPhaseResult
}

// suiteTeardownPhases builds the production order from suiteTeardownBudgets.
// The order matters: children are ended before the sandbox they hold open is
// removed, and the removal never descends a link.
func suiteTeardownPhases(stopWatchdog func(), removeSandbox func() (failures int, err error)) []teardownPhase {
	b := suiteTeardownBudgets
	return []teardownPhase{
		{name: teardownPhaseStopWatchdog, budget: b.stopWatchdog, run: func() teardownPhaseResult {
			stopWatchdog()
			return teardownPhaseResult{}
		}},
		{name: teardownPhaseShutdownHosts, budget: b.shutdownHosts, run: func() teardownPhaseResult {
			// The process-global persistent PowerShell (a no-op off Windows)…
			ShutdownPowerShell()
			// …and the process-life locks in the sandbox's config dir, which
			// Windows would otherwise refuse to delete.
			releaseProcessLifeLocks()
			return teardownPhaseResult{}
		}},
		{name: teardownPhaseSweepChildren, budget: b.sweepChildren, kind: teardownPhaseSweep, run: func() teardownPhaseResult {
			installBoundedTreeKill()
			// A little inside the phase budget, so the sweep reports its
			// survivors itself instead of being abandoned as an overrun.
			ended, survivors := sweepTestChildrenWithin("", b.sweepChildren*4/5, testChildSweepParallelism)
			return teardownPhaseResult{ended: ended, survivors: survivors}
		}},
		{name: teardownPhaseVerifyChildren, budget: b.verifyChildren, kind: teardownPhaseVerify, run: func() teardownPhaseResult {
			live, unreadable := liveTestChildrenWithUnreadable("")
			return teardownPhaseResult{survivors: live, unreadable: unreadable}
		}},
		{name: teardownPhaseRemoveSandbox, budget: b.removeSandbox, kind: teardownPhaseRemoval, run: func() teardownPhaseResult {
			if failures, err := removeSandbox(); err != nil {
				return teardownPhaseResult{failures: max(failures, 1), errKind: teardownErrKind(err)}
			}
			return teardownPhaseResult{}
		}},
	}
}

// releaseProcessLifeLocks closes the files the agent holds open for its
// process's life (the relay inbox, the relay follow-up ledger, the spawn
// ledger and the security.log audit log), all in the sandbox's config dir.
// Windows refuses to delete a file still open, so a held one left the
// sandbox behind (remove-sandbox-failures=1). Teardown only: the process
// exits right after, so nothing reacquires them; an event logged after this
// goes to stderr (CloseSecurityLogger).
func releaseProcessLifeLocks() {
	CloseSecurityLogger()
	globalRelayTurnInbox.release()
	globalRelayFollowUpLedger.release()
	l := globalSpawnLedger
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lockFile != nil {
		_ = unlockFile(l.lockFile)
		_ = l.lockFile.Close()
		l.lockFile = nil
	}
}

// teardownErrKind names an error by kind only: its text holds the path.
// in-use (a file some process still holds open, Windows only) is checked
// before permission; an access-denied refusal stays permission, since it also
// means a real permission problem (isUnlinkInUseError).
func teardownErrKind(err error) string {
	switch {
	case err == nil:
		return ""
	case isUnlinkInUseError(err):
		return "in-use"
	case errors.Is(err, fs.ErrPermission):
		return "permission"
	case errors.Is(err, fs.ErrNotExist):
		return "not-exist"
	default:
		return "error"
	}
}

// runSuiteTeardown runs phases under suiteTeardownBudgets' overall deadline
// and returns the code TestMain exits with.
func runSuiteTeardown(code int, phases []teardownPhase, sink io.Writer) int {
	return runSuiteTeardownWithBudget(code, phases, suiteTeardownBudgets.overall, sink)
}

type teardownPhaseOutcome struct {
	result   teardownPhaseResult
	panicked bool
}

// runSuiteTeardownWithBudget runs each phase in order, in its own goroutine,
// and never blocks past the phase's budget or the overall deadline (plus at
// most teardownReportReadBudget per overrun report). The final
// code is the tests' code when non-zero; otherwise 1 when a phase overran or
// panicked or a recorded child survived, else 0. It writes one redacted
// summary line, then a watchdog block for every overrun and for survivors.
func runSuiteTeardownWithBudget(code int, phases []teardownPhase, overall time.Duration, sink io.Writer) int {
	start := time.Now()
	deadline := start.Add(overall)
	var summary strings.Builder
	var details strings.Builder
	fmt.Fprintf(&summary, "suite teardown: tests=%d", code)

	failed := false    // an overrun or a panic: the suite fails
	lingering := false // a child may still be alive, or a goroutine still running
	survivors := 0
	stopped := false // the overall deadline passed

	for _, phase := range phases {
		name := redactWatchdogField(phase.name, false)
		if stopped {
			fmt.Fprintf(&summary, " %s=not-run", name)
			continue
		}
		if phase.kind == teardownPhaseRemoval && lingering {
			fmt.Fprintf(&summary, " %s=skipped", name)
			continue
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			stopped, failed = true, true
			fmt.Fprintf(&summary, " %s=not-run", name)
			continue
		}
		wait := phase.budget
		hitsOverall := false
		if wait <= 0 || wait > remaining {
			wait, hitsOverall = remaining, true
		}

		outcomes := make(chan teardownPhaseOutcome, 1)
		run := phase.run
		go func() {
			defer func() {
				if r := recover(); r != nil {
					outcomes <- teardownPhaseOutcome{panicked: true}
				}
			}()
			outcomes <- teardownPhaseOutcome{result: run()}
		}()

		phaseStart := time.Now()
		timer := time.NewTimer(wait)
		select {
		case out := <-outcomes:
			timer.Stop()
			elapsed := time.Since(phaseStart)
			if out.panicked {
				failed, lingering = true, true
				fmt.Fprintf(&summary, " %s=panicked(%s)", name, formatTeardownDuration(elapsed))
				continue
			}
			fmt.Fprintf(&summary, " %s=%s", name, formatTeardownDuration(elapsed))
			res := out.result
			switch phase.kind {
			case teardownPhaseSweep:
				fmt.Fprintf(&summary, " ended=%d", res.ended)
			case teardownPhaseVerify:
				survivors += len(res.survivors)
				fmt.Fprintf(&summary, " survivors=%d", len(res.survivors))
				if res.unreadable > 0 {
					fmt.Fprintf(&summary, " unreadable=%d", res.unreadable)
				}
				if len(res.survivors) > 0 {
					lingering = true
					details.WriteString(formatSuiteWatchdogOutput(res.survivors, res.unreadable, time.Since(start), time.Now(), phase.name))
				}
			}
			if res.failures > 0 {
				fmt.Fprintf(&summary, " %s-failures=%d", name, res.failures)
				if res.errKind != "" {
					fmt.Fprintf(&summary, " %s-error=%s", name, redactWatchdogField(res.errKind, false))
				}
			}
		case <-timer.C:
			// Abandoned, not awaited: its goroutine may still be running.
			failed, lingering = true, true
			if hitsOverall {
				stopped = true
			}
			fmt.Fprintf(&summary, " %s=overran(%s)", name, formatTeardownDuration(wait))
			if live, unreadable, ok := teardownLiveChildren(teardownReportReadBudget); ok {
				details.WriteString(formatSuiteWatchdogOutput(live, unreadable, time.Since(start), time.Now(), phase.name))
			} else {
				fmt.Fprintf(&details, "suite watchdog: phase=%s elapsed=%s live=unknown (ledger read timed out)\n",
					name, time.Since(start).Round(time.Second))
			}
		}
	}

	final := code
	if final == 0 && (failed || survivors > 0) {
		final = 1
	}
	fmt.Fprintf(&summary, " exit=%d\n", final)
	if sink != nil {
		_, _ = io.WriteString(sink, summary.String()+details.String())
	}
	return final
}

// teardownReportReadBudget bounds the ledger read behind an overrun's report.
const teardownReportReadBudget = 2 * time.Second

// teardownLiveChildren reads the live children for an overrun's report within
// budget. A ledger read that hangs (the very thing that may have made the phase
// overrun) is abandoned, so the report never holds teardown past its deadline.
func teardownLiveChildren(budget time.Duration) (live []testChildRecord, unreadable int, ok bool) {
	type read struct {
		live       []testChildRecord
		unreadable int
	}
	reads := make(chan read, 1)
	go func() {
		l, u := liveTestChildrenWithUnreadable("")
		reads <- read{l, u}
	}()
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case r := <-reads:
		return r.live, r.unreadable, true
	case <-timer.C:
		return nil, 0, false
	}
}

// formatTeardownDuration prints a duration to a tenth of a second: 0s, 0.2s,
// 3.4s.
func formatTeardownDuration(d time.Duration) string {
	return strconv.FormatFloat(d.Round(100*time.Millisecond).Seconds(), 'f', -1, 64) + "s"
}
