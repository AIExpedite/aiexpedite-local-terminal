// File: session_lifetime.go
// -----------------------------------------------------------------------------
// The idle limit and the "we stopped it" flag shared by every session manager
// (claude native, codex app-server, the ACP family, the generic
// SessionManager, and the one-process-per-turn managers).
//
// The 6 h limit exists so that an orchestrator crash that loses the end
// command cannot leak a CLI process. It is measured from the session's last
// ACTIVITY, not its start: a session someone is still using is not leaked.
// -----------------------------------------------------------------------------

package main

import (
	"encoding/json"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// sessionLifetime is embedded in every session struct. Its zero value is
// ready to use: a session with no recorded activity is idle since its start.
type sessionLifetime struct {
	// lastActivity keeps Go's monotonic reading rather than Unix
	// milliseconds: on macOS and Linux that clock stops while the computer
	// sleeps, so a laptop closed overnight does not lose its sessions on
	// waking.
	lastActivity atomic.Pointer[time.Time]
	stop         atomic.Bool
}

// noteActivity records that the session was used just now. Ignored once a
// stop was requested, so a process that will not die cannot postpone its own
// cleanup by printing.
func (l *sessionLifetime) noteActivity() {
	if l.stop.Load() {
		return
	}
	now := time.Now()
	l.lastActivity.Store(&now)
}

// noteOutput is noteActivity for one line the child printed, unless the line
// is a frame an idle session prints too.
func (l *sessionLifetime) noteOutput(line string) {
	if !isIdleSessionFrame(line) {
		l.noteActivity()
	}
}

// idleFor is the time since the last activity, or since startedAt when none
// was recorded.
func (l *sessionLifetime) idleFor(startedAt time.Time) time.Duration {
	if last := l.lastActivity.Load(); last != nil {
		return time.Since(*last)
	}
	return time.Since(startedAt)
}

// requestStop records that this app is stopping the session on purpose. Only
// the End paths call it. The failure kills (a stalled writer, a fatal stream
// error, the first-frame watchdog, a per-session deadline) must not: the flag
// tells terminal-service that a non-zero exit is not a failure.
func (l *sessionLifetime) requestStop() { l.stop.Store(true) }

// stopRequested reports whether End began stopping the session.
func (l *sessionLifetime) stopRequested() bool { return l.stop.Load() }

// idleSessionFrameNames are the frames a CLI prints with no conversation in
// progress: they describe the connection or the account. Counting them as
// activity would keep a leaked session alive forever.
var idleSessionFrameNames = []string{
	"keep_alive",                   // Claude Code (`type`)
	"account/rateLimits/updated",   // Codex (`method`)
	"remoteControl/status/changed", // Codex (`method`)
	"usage/changed",                // Muse Code (`method`)
}

// isIdleSessionFrame reports whether line is one of those frames. The line is
// decoded only when it contains one of the names, so an ordinary frame costs a
// substring check, and a message that merely quotes a name does not match.
func isIdleSessionFrame(line string) bool {
	for _, name := range idleSessionFrameNames {
		if !strings.Contains(line, name) {
			continue
		}
		var frame struct {
			Type   string `json:"type"`
			Method string `json:"method"`
		}
		if json.Unmarshal([]byte(line), &frame) != nil {
			return false
		}
		if frame.Type == name || frame.Method == name {
			return true
		}
	}
	return false
}

// idleTracked is a session pointer whose struct embeds sessionLifetime.
type idleTracked interface {
	comparable
	idleFor(startedAt time.Time) time.Duration
	stopRequested() bool
}

// liveSessionPID is the PID of a session's long-lived child, or 0 when it has
// none or the child has already exited.
func liveSessionPID(cmd *exec.Cmd, exited <-chan struct{}) int {
	if cmd == nil || cmd.Process == nil {
		return 0
	}
	select {
	case <-exited:
		return 0
	default:
		return cmd.Process.Pid
	}
}

// endIdleSessions is one cleanup scan, shared by every manager. It confirms
// the process registration of each live session, then calls end for each one
// idle longer than maxAge. describe returns a session's start time and its
// live PID (0 when it has no long-lived process).
//
// Ending a session can take many seconds, so each one is checked again just
// before its own end: a turn that arrived since the scan keeps its session,
// and a replacement registered under the same ID is not ended in its place.
func endIdleSessions[S idleTracked](
	mu *sync.RWMutex,
	sessions map[string]S,
	maxAge time.Duration,
	describe func(S) (startedAt time.Time, pid int),
	end func(id string, s S, idle time.Duration),
) {
	mu.RLock()
	held := make(map[string]S, len(sessions))
	for id, s := range sessions {
		held[id] = s
	}
	mu.RUnlock()

	idle := make(map[string]S)
	for id, s := range held {
		startedAt, pid := describe(s)
		if !s.stopRequested() {
			globalProcessRegistry.Touch(pid)
		}
		if s.idleFor(startedAt) > maxAge {
			idle[id] = s
		}
	}

	for id, s := range idle {
		mu.RLock()
		current, ok := sessions[id]
		mu.RUnlock()
		if !ok || current != s {
			continue
		}
		startedAt, _ := describe(s)
		if d := s.idleFor(startedAt); d > maxAge {
			end(id, s, d.Round(time.Second))
		}
	}
}
