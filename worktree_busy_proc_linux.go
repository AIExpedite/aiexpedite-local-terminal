//go:build linux

// File: worktree_busy_proc_linux.go
// -----------------------------------------------------------------------------
// The busy check's process scan on Linux (worktree_busy.go): which processes'
// current directories are inside a feature folder, read from /proc.
//
// Only what the kernel shows this user is read: `/proc/<pid>/cwd` of a process
// belonging to another user (or hidden by `hidepid`) cannot be read and is
// skipped, as is a process that exited mid-scan. Nothing else of a process is
// read, except the command line of one whose directory matched, to skip git's
// file-system monitor daemon.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// processCwdScanSupported: this build answers the process scan, so it reports
// `capabilities.worktree.scopedBusy` (worktree_capabilities.go).
const processCwdScanSupported = true

// linuxProcRoot is where the scan reads processes from.
const linuxProcRoot = "/proc"

// processCwdsWithin returns the members of dirs that some process's current
// directory is inside, from one scan of /proc bounded at processCwdScanTimeout.
func processCwdsWithin(ctx context.Context, dirs []string) ([]string, error) {
	return boundedProcessScan(ctx, dirs, scanLinuxProcessCwds)
}

func scanLinuxProcessCwds(ctx context.Context, m *processCwdMatcher) error {
	// The scan proves it can see a process at all by reading its own: a /proc
	// that is missing or unreadable would otherwise skip EVERY process and
	// answer "nothing is using it", which is failing open.
	if _, err := os.Readlink(filepath.Join(linuxProcRoot, "self", "cwd")); err != nil {
		return fmt.Errorf("reading this process's own current directory: %w", err)
	}
	entries, err := os.ReadDir(linuxProcRoot)
	if err != nil {
		return fmt.Errorf("listing processes: %w", err)
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		pid := e.Name()
		if !isASCIIDigits(pid) {
			continue
		}
		cwd, err := os.Readlink(filepath.Join(linuxProcRoot, pid, "cwd"))
		if err != nil {
			continue // exited, or another user's
		}
		if strings.HasSuffix(cwd, linuxDeletedSuffix) && linuxProcessCwdDeleted(pid) {
			// Its directory was removed: it is in no folder that exists now.
			continue
		}
		if !m.inside(cwd) {
			continue
		}
		if argv, err := readLinuxCmdline(pid); err == nil && isGitFSMonitorDaemon(argv) {
			continue
		}
		m.mark(cwd)
	}
	return nil
}

// linuxDeletedSuffix is what the kernel appends to the link of a directory
// that has been removed.
const linuxDeletedSuffix = " (deleted)"

// linuxProcessCwdDeleted reports whether pid's current directory has been
// removed (a link count of zero), so a directory whose NAME ends in the
// suffix is still counted. Unknown is not removed.
func linuxProcessCwdDeleted(pid string) bool {
	info, err := os.Stat(filepath.Join(linuxProcRoot, pid, "cwd"))
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 0
}

// readLinuxCmdline reads pid's argv.
func readLinuxCmdline(pid string) ([]string, error) {
	raw, err := os.ReadFile(filepath.Join(linuxProcRoot, pid, "cmdline"))
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00"), nil
}
