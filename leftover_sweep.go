// File: leftover_sweep.go
// -----------------------------------------------------------------------------
// Counts what finished coding-agent sessions left running
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §9.5, D36). IT ENDS NOTHING,
// in any mode.
//
// When a session ends, the spawn ledger ends what is left in its process group
// or Job Object (session_ledger.go). This sweep finds what that could not:
//
//   - macOS and Linux: the person's own processes that carry a finished
//     session's owner marker, those that left the group included
//     (leftover_sweep_unix.go);
//   - Windows: the processes still in a released session's Job Object
//     (leftover_sweep_windows.go).
//
// The marker proves where a process came from, never that it is abandoned:
// every descendant inherits it, a tmux server the person now uses and the
// detached dev server of the platform's own capture stack included. So ending
// one waits for terminal-service to confirm that nothing holds the computer,
// which is not built.
//
// Only counts leave the computer (the load report's `orphans`). A name, a PID
// and a session id go to this computer's agent.log and nowhere else, and no
// other part of an environment goes anywhere.
// -----------------------------------------------------------------------------

package main

import (
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// What the sweep does. The server answers dryrun or enforce (shared-constants
// ORPHAN_CLEANUP_MODES); disabled is this computer's own.
const (
	leftoverModeDisabled = "disabled"
	leftoverModeDryRun   = "dryrun"
	leftoverModeEnforce  = "enforce"

	// leftoverModeEnvVar is the computer's own setting.
	leftoverModeEnvVar = "ORPHAN_CLEANUP_MODE"
)

const (
	leftoverSweepInterval = 5 * time.Minute
	// leftoverSweepAfterRelease is how long after the last session release an
	// extra sweep runs.
	leftoverSweepAfterRelease = 30 * time.Second
	// leftoverSweepGrace is how old a process must be before it is looked at.
	leftoverSweepGrace = 2 * time.Minute
	// A process is a candidate once it was found leftoverStrikesRequired times,
	// at least leftoverStrikeSpacing apart.
	leftoverStrikesRequired = 2
	leftoverStrikeSpacing   = 2 * time.Minute
	// leftoverSweepMaxProcesses and leftoverMaxStrikeKeys bound one sweep and
	// what is remembered between sweeps.
	leftoverSweepMaxProcesses = 4096
	leftoverMaxStrikeKeys     = 1000
)

// Where a leftover was found, for the log line.
const (
	leftoverKindGroup    = "group"
	leftoverKindDetached = "detached"
	leftoverKindJob      = "job"
)

type leftoverClass int

const (
	// leftoverForeign: not provably of this app. Not counted and never logged.
	leftoverForeign leftoverClass = iota
	// leftoverInUse: of a session that is open, or may be.
	leftoverInUse
	// leftoverFinished: of a session that ended.
	leftoverFinished
)

// sweptProcess is one process of the person's own.
type sweptProcess struct {
	PID         int
	Name        string
	StartToken  string
	CreatedAtMs int64
}

// leftover is one process that a session of this app started.
type leftover struct {
	Process sweptProcess
	Session string
	Kind    string
	Class   leftoverClass
}

// leftoverScan is what one look at the computer found.
type leftoverScan struct {
	Found []leftover
	// Truncated: there were more processes than one sweep looks at.
	Truncated bool
}

// leftoverContext is what a marker is judged against.
type leftoverContext struct {
	CurrentBoot string
	// Boots are the boots that the ledger file remembers.
	Boots map[string]bool
	// FullyRecorded: the ledger has every session of the current boot.
	FullyRecorded bool
	Live          func(sessionID string) bool
}

// classifyLeftover judges an owner marker and names the session in it.
func classifyLeftover(marker string, ctx leftoverContext) (leftoverClass, string) {
	boot, session, ok := splitSessionOwner(marker)
	switch {
	case !ok:
		return leftoverForeign, ""
	case boot == ctx.CurrentBoot && (!ctx.FullyRecorded || ctx.Live(session)):
		return leftoverInUse, session
	case boot == ctx.CurrentBoot || ctx.Boots[boot]:
		return leftoverFinished, session
	}
	return leftoverForeign, ""
}

// splitSessionOwner undoes sessionOwnerValue. A process can change its own
// marker and the session id is logged, so one with a character that no id has is
// refused.
func splitSessionOwner(marker string) (boot, session string, ok bool) {
	boot, session, _ = strings.Cut(marker, ":")
	odd := func(r rune) bool { return r <= ' ' || r > '~' }
	if boot == "" || session == "" || len(session) > 128 || strings.ContainsFunc(session, odd) {
		return "", "", false
	}
	return boot, session, true
}

// effectiveLeftoverMode is the lowest of what the computer's own setting and the
// server's answer allow. Without an answer, and for a value that neither side
// has, it is a dry run.
func effectiveLeftoverMode(local, server string) string {
	switch {
	case local == leftoverModeDisabled:
		return leftoverModeDisabled
	case server == leftoverModeEnforce && (local == "" || local == leftoverModeEnforce):
		return leftoverModeEnforce
	}
	return leftoverModeDryRun
}

// leftoverKey is one process for its whole life: a reused PID is another key.
type leftoverKey struct {
	PID        int
	StartToken string
}

type leftoverStrikes struct {
	count  int
	last   time.Time
	logged bool
}

type leftoverSweeper struct {
	// Seams for tests.
	now  func() time.Time
	find func(now time.Time) (scan leftoverScan, ok bool)
	log  func(line string)

	// kicked holds at most one request for a sweep after a release.
	kicked chan struct{}

	// Only the goroutine that sweeps uses these.
	strikes       map[leftoverKey]*leftoverStrikes
	saidTruncated bool

	mu         sync.Mutex
	serverMode string
	counts     *loadOrphans
}

func newLeftoverSweeper() *leftoverSweeper {
	return &leftoverSweeper{
		now:  time.Now,
		find: func(now time.Time) (leftoverScan, bool) { return findLeftovers(globalSpawnLedger, now) },
		log: func(line string) {
			fmt.Printf("%s[leftover-sweep] %s%s\n", colorYellow, line, colorReset)
		},
		kicked:  make(chan struct{}, 1),
		strikes: map[leftoverKey]*leftoverStrikes{},
	}
}

var (
	globalLeftoverSweep  = newLeftoverSweeper()
	leftoverSweepStarted atomic.Bool
)

// startLeftoverSweep starts the sweep for the life of the app. Later calls do
// nothing.
func startLeftoverSweep(_ *Config) {
	if leftoverSweepStarted.CompareAndSwap(false, true) {
		go globalLeftoverSweep.run(shutdownChan)
	}
}

// kickLeftoverSweep asks for a sweep soon, because a session was released.
func kickLeftoverSweep() { globalLeftoverSweep.kick() }

func (s *leftoverSweeper) kick() {
	select {
	case s.kicked <- struct{}{}:
	default:
	}
}

// run sweeps at every interval, and once after the last of several releases.
func (s *leftoverSweeper) run(stop <-chan struct{}) {
	ticker := time.NewTicker(leftoverSweepInterval)
	defer ticker.Stop()
	var afterRelease <-chan time.Time
	for {
		select {
		case <-stop:
			return
		case <-s.kicked:
			afterRelease = time.After(leftoverSweepAfterRelease)
		case <-afterRelease:
			afterRelease = nil
			s.sweep()
		case <-ticker.C:
			s.sweep()
		}
	}
}

// adoptMode stores the mode of a load answer.
func (s *leftoverSweeper) adoptMode(mode string) {
	s.mu.Lock()
	s.serverMode = mode
	s.mu.Unlock()
}

// lastCounts is what the last finished sweep counted, nil before the first.
func (s *leftoverSweeper) lastCounts() *loadOrphans {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts
}

func (s *leftoverSweeper) finish(counts loadOrphans) {
	s.mu.Lock()
	s.counts = &counts
	s.mu.Unlock()
}

// sweep looks at the computer once, counts, and logs each new candidate.
func (s *leftoverSweeper) sweep() {
	if IsShutdownInProgress() {
		return
	}
	s.mu.Lock()
	mode := effectiveLeftoverMode(os.Getenv(leftoverModeEnvVar), s.serverMode)
	s.mu.Unlock()
	counts := loadOrphans{Mode: mode}
	if mode == leftoverModeDisabled {
		clear(s.strikes)
		s.finish(counts)
		return
	}

	now := s.now()
	scan, ok := s.find(now)
	if !ok {
		return
	}
	if scan.Truncated && !s.saidTruncated {
		s.saidTruncated = true
		s.log(fmt.Sprintf("%d processes looked at: the rest are left out", leftoverSweepMaxProcesses))
	}
	finished := map[leftoverKey]bool{}
	for _, found := range scan.Found {
		counts.Seen++
		if found.Class == leftoverInUse {
			counts.InUse++
			continue
		}
		key := leftoverKey{found.Process.PID, found.Process.StartToken}
		finished[key] = true
		strikes := s.strike(key, now)
		if strikes.count < leftoverStrikesRequired {
			continue
		}
		note := ""
		if mode == leftoverModeEnforce {
			// It waits for a confirmation that nothing can give yet.
			counts.InUse++
			note = " (awaiting confirmation)"
		} else {
			counts.WouldEnd++
		}
		// Once per process: agent.log is bounded, and a line per sweep would push
		// out the lines that explain how a session ended.
		if !strikes.logged {
			strikes.logged = true
			s.log(fmt.Sprintf("would end: kind=%s name=%q pid=%d start=%s session=%s%s",
				found.Kind, found.Process.Name, key.PID, key.StartToken, found.Session, note))
		}
	}
	maps.DeleteFunc(s.strikes, func(key leftoverKey, _ *leftoverStrikes) bool { return !finished[key] })
	s.finish(counts)
}

// strike records that a process was found finished.
func (s *leftoverSweeper) strike(key leftoverKey, now time.Time) *leftoverStrikes {
	strikes, ok := s.strikes[key]
	if !ok {
		if len(s.strikes) >= leftoverMaxStrikeKeys {
			clear(s.strikes)
		}
		strikes = &leftoverStrikes{}
		s.strikes[key] = strikes
	}
	if strikes.count == 0 || now.Sub(strikes.last) >= leftoverStrikeSpacing {
		strikes.count++
		strikes.last = now
	}
	return strikes
}
