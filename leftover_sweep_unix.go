//go:build !windows

// File: leftover_sweep_unix.go
// -----------------------------------------------------------------------------
// macOS / Linux: the person's own processes that carry a session's owner marker
// (session_owner.go). Listing them is per platform (leftover_sweep_darwin.go,
// leftover_sweep_linux.go).
//
// Of an environment only the marker is kept. It is read only of a process that
// is young enough to be of a boot the ledger remembers, and one whose
// environment cannot be read is skipped.
// -----------------------------------------------------------------------------

package main

import (
	"strings"
	"syscall"
	"time"
)

// findLeftovers looks at this user's processes once. ok is false when they could
// not be listed.
func findLeftovers(l *spawnLedger, now time.Time) (leftoverScan, bool) {
	procs, ok := listOwnProcesses()
	if !ok {
		return leftoverScan{}, false
	}
	return leftoverScan{
		Found:     l.markedProcesses(procs, now, processEnviron),
		Truncated: len(procs) >= leftoverSweepMaxProcesses,
	}, true
}

// markedProcesses answers the listed processes that a session of this app
// started.
func (l *spawnLedger) markedProcesses(procs []sweptProcess, now time.Time, environ func(pid int) ([]string, error)) []leftover {
	ctx := leftoverContext{
		CurrentBoot:   l.bootID,
		Boots:         map[string]bool{},
		FullyRecorded: l.CurrentBootFullyRecorded(),
		Live:          l.HasLiveSession,
	}
	// A ledger that another app process owns remembers no boot at all.
	oldest := AppStartTime.UnixMilli()
	for _, boot := range l.BootHistory() {
		ctx.Boots[boot.BootID] = true
		oldest = min(oldest, boot.StartedAtMs)
	}
	youngest := now.Add(-leftoverSweepGrace).UnixMilli()

	var found []leftover
	for _, p := range procs {
		if p.CreatedAtMs < oldest || p.CreatedAtMs > youngest {
			continue
		}
		env, err := environ(p.PID)
		if err != nil {
			continue
		}
		class, session := classifyLeftover(sessionOwnerOf(env), ctx)
		if class == leftoverForeign {
			continue
		}
		// The PID may have been reused since the listing: then what was read is
		// not this process's.
		if token, err := l.startToken(p.PID); err != nil || token != p.StartToken {
			continue
		}
		kind := leftoverKindDetached
		if pgid, err := syscall.Getpgid(p.PID); err == nil && l.releasedGroup(session, pgid) {
			kind = leftoverKindGroup
		}
		found = append(found, leftover{Process: p, Session: session, Kind: kind, Class: class})
	}
	return found
}

// sessionOwnerOf is the owner marker in an environment, or "".
func sessionOwnerOf(env []string) string {
	for _, kv := range env {
		if owner, ok := strings.CutPrefix(kv, sessionOwnerEnvVar+"="); ok {
			return owner
		}
	}
	return ""
}
