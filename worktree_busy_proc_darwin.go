//go:build darwin

// File: worktree_busy_proc_darwin.go
// -----------------------------------------------------------------------------
// The busy check's process scan on macOS (worktree_busy.go): which processes'
// current directories are inside a feature folder, through gopsutil
// (`proc_pidinfo` PROC_PIDVNODEPATHINFO, loaded with purego, so no cgo).
//
// Only what macOS lets this user read: a process of another user answers
// gopsutil's ErrorNotPermitted and is skipped, as is one that exited mid-scan.
// Nothing else of a process is read, except the command line of one whose
// directory matched, to skip git's file-system monitor daemon.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"fmt"
	"os"

	"github.com/shirou/gopsutil/v4/process"
)

// processCwdScanSupported: this build answers the process scan, so it reports
// `capabilities.worktree.scopedBusy` (worktree_capabilities.go).
const processCwdScanSupported = true

// processCwdsWithin returns the members of dirs that some process's current
// directory is inside, from one scan bounded at processCwdScanTimeout.
func processCwdsWithin(ctx context.Context, dirs []string) ([]string, error) {
	return boundedProcessScan(ctx, dirs, scanDarwinProcessCwds)
}

func scanDarwinProcessCwds(ctx context.Context, m *processCwdMatcher) error {
	// The scan proves it can read a current directory at all by reading its
	// own: a libproc that cannot be loaded fails EVERY process the same way,
	// and skipping them all would answer "nothing is using it", which is
	// failing open.
	self := &process.Process{Pid: int32(os.Getpid())}
	if _, err := self.CwdWithContext(ctx); err != nil {
		return fmt.Errorf("reading this process's own current directory: %w", err)
	}
	pids, err := process.PidsWithContext(ctx)
	if err != nil {
		return fmt.Errorf("listing processes: %w", err)
	}
	for _, pid := range pids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if pid <= 0 {
			continue // the kernel
		}
		p := &process.Process{Pid: pid}
		cwd, err := p.CwdWithContext(ctx)
		if err != nil || cwd == "" {
			continue // exited, or another user's (process.ErrorNotPermitted)
		}
		if !m.inside(cwd) {
			continue
		}
		if argv, err := p.CmdlineSliceWithContext(ctx); err == nil && isGitFSMonitorDaemon(argv) {
			continue
		}
		m.mark(cwd)
	}
	return nil
}
