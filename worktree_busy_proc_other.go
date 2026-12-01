//go:build !linux && !darwin

// File: worktree_busy_proc_other.go
// -----------------------------------------------------------------------------
// No process scan on this build (Windows among them). Reading another
// process's current directory on Windows means reading its memory, which
// endpoint security treats like credential dumping, so it is never done: the
// rename to trash is Windows' probe (T1.12, not built). The busy check reads
// errProcessScanUnsupported as "not looked", never as a failed scan.
// -----------------------------------------------------------------------------

package main

import "context"

// processCwdScanSupported: no scan here, so this build does not report
// `capabilities.worktree.scopedBusy` true (Windows reports it from T1.12).
const processCwdScanSupported = false

func processCwdsWithin(context.Context, []string) ([]string, error) {
	return nil, errProcessScanUnsupported
}
