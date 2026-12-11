// File: keep_awake.go
// -----------------------------------------------------------------------------
// Keep the computer awake while it can be given work
// (ORCHESTRATOR_SPEND_GUARD_AND_COMPUTER_LOSS_PLAN.md §4.7b).
//
// A computer that idle-sleeps cannot hear the work it is given. A Mac with
// Power Nap wakes in the dark for ~45 s every few minutes, answers a ping,
// looks online, is reserved, and is asleep again before the CLI start arrives
// (the start then lands late and is rejected as stale). The run parks
// `computer-unreachable` over and over. Holding the lock only while a session
// runs is too late: the session never starts. So the agent holds ONE OS
// keep-awake lock while
//
//   - it is connected to the cloud (the Pub/Sub loop runs and the person has
//     not chosen "Disconnect from cloud"), or
//   - any CLI session this agent started is running,
//
// and lets go of it, sessions included, the moment the person chooses
// "Disconnect from cloud": that choice means "this computer may sleep now".
// Reconnecting takes the lock back.
//
//	macOS    caffeinate -i -s -w <agent pid>    (keep_awake_darwin.go)
//	Windows  PowerSetRequest(SystemRequired)    (keep_awake_windows.go)
//	Linux    systemd-inhibit --what=idle …      (keep_awake_linux.go)
//
// Idle sleep only: the display may still sleep, a closed lid still sleeps,
// and a sleep the person asks for is never refused.
//
// Sessions are reference counted by id: the choke points are the spawn-ledger
// helpers every manager already calls (session_ledger.go: beginSessionSpawn /
// openLedgerLogicalSession → Hold, releaseLedgerSession → Release), so every
// CLI session is covered with no per-manager edit. The connection is one flag
// (SetConnected, from StartPubSubLoop) and so is the person's disconnect
// (SetOffline, from SetOffline / StartAgent).
//
// Safeguards: a session held longer than keepAwakeSessionCap is dropped (a
// forgotten release must not keep a laptop up for days; the connection has no
// cap, because "Disconnect from cloud" is its off switch), and
// AIEXPEDITE_KEEP_AWAKE=off|0|false|no on this machine never takes the lock.
// A lock that cannot be taken (no binary, an API error) is logged once; the
// agent runs anyway, just without keep-awake.
// -----------------------------------------------------------------------------

package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// keepAwakeEnvVar lets the person at the keyboard turn keep-awake off.
const keepAwakeEnvVar = "AIEXPEDITE_KEEP_AWAKE"

// keepAwakeSessionCap is the longest one session holds the computer awake.
const keepAwakeSessionCap = 12 * time.Hour

// keepAwakeReason names the lock where the OS shows it (pmset -g assertions,
// powercfg /requests, systemd-inhibit --list).
const keepAwakeReason = "AI Expedite: connected to the cloud for coding-agent work"

type keepAwakeHoldEntry struct {
	gen  uint64
	stop func() bool
}

// keepAwakeManager owns the session set, the connection and disconnect flags,
// and the one OS lock. The lock is wanted while !offline && (connected ||
// sessions held); reconcileLocked is the one place that takes or drops it.
type keepAwakeManager struct {
	mu        sync.Mutex
	held      map[string]keepAwakeHoldEntry
	connected bool // the Pub/Sub loop runs (SetConnected)
	offline   bool // the person chose "Disconnect from cloud" (SetOffline)
	gen       uint64
	release   func() // non-nil while the OS lock is held
	lockGen   uint64 // bumped per acquisition, so a stale onLost is ignored

	// Seams for tests. acquire's onLost is called (from another goroutine)
	// when the OS lock ends without a release: the inhibitor child exited.
	acquire    func(onLost func(error)) (release func(), err error)
	afterFunc  func(d time.Duration, f func()) (stop func() bool)
	disabled   func() bool
	sessionCap time.Duration
	logf       func(format string, args ...any)

	warnedAcquire bool
}

func newKeepAwakeManager() *keepAwakeManager {
	return &keepAwakeManager{
		held:    make(map[string]keepAwakeHoldEntry),
		acquire: acquirePlatformKeepAwake,
		afterFunc: func(d time.Duration, f func()) func() bool {
			return time.AfterFunc(d, f).Stop
		},
		disabled:   keepAwakeDisabledByEnv,
		sessionCap: keepAwakeSessionCap,
		logf:       func(format string, args ...any) { fmt.Printf(format, args...) },
	}
}

var globalKeepAwake = newKeepAwakeManager()

func keepAwakeHold(sessionID string)    { globalKeepAwake.Hold(sessionID) }
func keepAwakeRelease(sessionID string) { globalKeepAwake.Release(sessionID) }
func keepAwakeReleaseAll()              { globalKeepAwake.ReleaseAll() }
func keepAwakeSetConnected(on bool)     { globalKeepAwake.SetConnected(on) }
func keepAwakeSetOffline(off bool)      { globalKeepAwake.SetOffline(off) }

// keepAwakeDisabledByEnv: off / 0 / false / no (case-insensitive) turns it off.
func keepAwakeDisabledByEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(keepAwakeEnvVar))) {
	case "off", "0", "false", "no":
		return true
	default:
		return false
	}
}

// Hold keeps the computer awake for sessionID. Idempotent per id. While the
// person is disconnected the hold is recorded but takes no lock; reconnecting
// takes it then.
func (m *keepAwakeManager) Hold(sessionID string) {
	if sessionID == "" || m.disabled() {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.held[sessionID]; !ok {
		m.gen++
		gen := m.gen
		stop := m.afterFunc(m.sessionCap, func() { m.expire(sessionID, gen) })
		m.held[sessionID] = keepAwakeHoldEntry{gen: gen, stop: stop}
	}
	m.reconcileLocked()
}

// SetConnected records whether the agent is connected to the cloud (the
// Pub/Sub loop runs). Connected, the computer stays awake so it can hear work.
func (m *keepAwakeManager) SetConnected(on bool) {
	if m.disabled() {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.connected = on
	m.reconcileLocked()
}

// SetOffline records the person's "Disconnect from cloud" choice. Offline,
// nothing keeps the computer awake, not even a running session.
func (m *keepAwakeManager) SetOffline(off bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.offline = off
	m.reconcileLocked()
}

// wantedLocked: the one rule for whether the OS lock should be held.
func (m *keepAwakeManager) wantedLocked() bool {
	return !m.offline && (m.connected || len(m.held) > 0)
}

// reconcileLocked takes the OS lock when it is wanted and not held (a failed
// or lost lock is retried here on the next change), and drops it when it is
// held and no longer wanted.
func (m *keepAwakeManager) reconcileLocked() {
	if !m.wantedLocked() {
		if m.release != nil {
			m.release()
			m.release = nil
			if m.offline {
				m.logf("[keep-awake] Disconnected from cloud; the computer may sleep again\n")
			} else {
				m.logf("[keep-awake] Not connected and no session running; the computer may sleep again\n")
			}
		}
		return
	}
	if m.release != nil {
		return
	}
	m.lockGen++
	lockGen := m.lockGen
	release, err := m.acquire(func(err error) { m.lost(lockGen, err) })
	if err != nil {
		m.warnAcquireLocked(err)
		return
	}
	m.release = release
	m.logf("[keep-awake] Keeping the computer awake while connected or sessions run\n")
}

// lost forgets an OS lock that ended on its own (the inhibitor child exited),
// so the next Hold takes it again instead of trusting a dead one.
func (m *keepAwakeManager) lost(lockGen uint64, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.release == nil || m.lockGen != lockGen {
		return // already released, or a newer lock
	}
	m.release = nil
	m.warnAcquireLocked(err)
}

func (m *keepAwakeManager) warnAcquireLocked(err error) {
	if m.warnedAcquire {
		return
	}
	m.warnedAcquire = true
	m.logf("%s[keep-awake] Could not keep the computer awake (%v); sessions run without it%s\n",
		colorYellow, err, colorReset)
}

// Release ends sessionID's hold. Unknown or repeated ids are no-ops.
func (m *keepAwakeManager) Release(sessionID string) {
	if sessionID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.held[sessionID]
	if !ok {
		return
	}
	entry.stop()
	delete(m.held, sessionID)
	m.reconcileLocked()
}

// ReleaseAll drops every hold, the connection and the OS lock (shutdown).
func (m *keepAwakeManager) ReleaseAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, entry := range m.held {
		entry.stop()
		delete(m.held, id)
	}
	m.connected = false
	m.reconcileLocked()
}

// expire drops a session held past the cap. The generation guards a release
// and re-hold of the same id racing the timer.
func (m *keepAwakeManager) expire(sessionID string, gen uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.held[sessionID]
	if !ok || entry.gen != gen {
		return
	}
	delete(m.held, sessionID)
	m.logf("%s[keep-awake] Session %s held the computer awake for %s; letting it go%s\n",
		colorYellow, sessionID, m.sessionCap, colorReset)
	m.reconcileLocked()
}

// heldCount is for tests.
func (m *keepAwakeManager) heldCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.held)
}

// holdWhileChildRuns starts a child process that holds the OS lock for as
// long as it lives (macOS caffeinate, Linux systemd-inhibit). Releasing kills
// it and waits until it has been reaped. A child that exits on its own (e.g.
// systemd-inhibit's "Failed to connect to bus") is reported to onLost with
// the start of its stderr.
func holdWhileChildRuns(cmd *exec.Cmd, onLost func(error)) (func(), error) {
	stderr := &cappedBuffer{max: 512}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	var released atomic.Bool
	done := make(chan struct{})
	go func() {
		err := cmd.Wait()
		// Closed before onLost: a release racing this exit waits on done
		// while holding the manager's lock, which onLost takes.
		close(done)
		if released.Load() {
			return
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			err = fmt.Errorf("%s exited (%v): %s", cmd.Path, err, msg)
		} else {
			err = fmt.Errorf("%s exited (%v)", cmd.Path, err)
		}
		onLost(err)
	}()
	return func() {
		released.Store(true)
		_ = cmd.Process.Kill()
		<-done
	}, nil
}

// cappedBuffer keeps the first max bytes written to it.
type cappedBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.max - len(b.buf); room > 0 {
		b.buf = append(b.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
