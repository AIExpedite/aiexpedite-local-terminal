//go:build !windows

package main

import (
	"context"
	"slices"

	"github.com/shirou/gopsutil/v4/process"
)

// gitProcessIDs is the process number of every running git.
func gitProcessIDs(ctx context.Context) ([]int32, error) {
	running, err := process.ProcessesWithContext(ctx)
	if err != nil {
		return nil, err
	}
	var pids []int32
	for _, p := range running {
		// One without a name has ended meanwhile.
		if name, err := p.NameWithContext(ctx); err == nil && isGitProgramName(name) {
			pids = append(pids, p.Pid)
		}
	}
	return pids, nil
}

// gitProcessEnded reports whether the process has ended, and its files are closed.
func gitProcessEnded(ctx context.Context, pid int32) bool {
	if there, err := process.PidExistsWithContext(ctx, pid); err == nil && !there {
		return true
	}
	states, err := (&process.Process{Pid: pid}).StatusWithContext(ctx)
	return err == nil && slices.Contains(states, process.Zombie)
}
