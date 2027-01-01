//go:build windows

// File: leftover_sweep_windows.go
// -----------------------------------------------------------------------------
// Windows: the processes still in the Job Object of a session that was released
// in this boot. The job is the proof, so no process is listed and no environment
// is read. What broke away from its job, and a session whose process could not
// be put in one, stay out of reach.
// -----------------------------------------------------------------------------

package main

import (
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

// findLeftovers reads the released sessions' jobs once, up to
// leftoverSweepMaxProcesses.
func findLeftovers(l *spawnLedger, _ time.Time) (leftoverScan, bool) {
	var scan leftoverScan
	for _, tree := range l.sessionTrees() {
		// A tree that is not Known holds a process that no job vouches for.
		if !tree.Released || !tree.Known {
			continue
		}
		for _, pid := range tree.PIDs {
			if len(scan.Found) >= leftoverSweepMaxProcesses {
				scan.Truncated = true
				return scan, true
			}
			token, err := processStartToken(pid)
			if err != nil {
				continue // exited meanwhile
			}
			found := leftover{
				Process: sweptProcess{PID: pid, StartToken: token},
				Session: tree.SessionID,
				Kind:    leftoverKindJob,
				Class:   leftoverFinished,
			}
			if p, err := process.NewProcess(int32(pid)); err == nil {
				found.Process.Name, _ = p.Name()
			}
			scan.Found = append(scan.Found, found)
		}
	}
	return scan, true
}
