// File: worktree_disk_floor.go
// -----------------------------------------------------------------------------
// The hard disk floor for CREATING a worktree
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §9.5).
//
// The server decides on the free space in this computer's last load report,
// which can be 15 minutes old, and it treats a stale or unresolved figure as
// unknown, which never refuses. This floor is the app's own reading of the
// root, taken at the moment of creation, so it still holds then.
//
// The two creations call it, a new worktree's and a new companion's, and nothing
// else does. Each calls it ahead of its fetch, which fills a disk as well. Reuse,
// listing, removal, eviction and the root restore run on a full disk as before:
// removing is how space comes back.
// -----------------------------------------------------------------------------

package main

import (
	"fmt"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
)

// worktreeCreateMinFreeMB mirrors shared-constants
// DISK_WATERMARK_DEFAULTS.noNewRunsBelowMB. The server's higher floors are its
// own to apply.
const worktreeCreateMinFreeMB = 5120

// worktreeDiskProbeTimeout bounds the reading: a statfs on a network or FUSE
// mount whose server is gone can block for ever.
const worktreeDiskProbeTimeout = 2 * time.Second

// worktreeRootFreeMB answers the free space, in MiB, of the volume that holds
// root, and false when it is not known. A seam for tests.
var worktreeRootFreeMB = func(root string) (int64, bool) {
	return readFreeMB(root, disk.Usage, worktreeDiskProbeTimeout)
}

// readFreeMB is the seam's body, with the reading and its time limit passed in.
// A reading that outlives the limit is left to finish on its own goroutine,
// since a blocked system call cannot be cancelled. A volume that reports a
// total of 0 has not been measured, as in diskEntriesFromPartitions, so its
// "0 free" is not known either.
func readFreeMB(root string, usage func(path string) (*disk.UsageStat, error), limit time.Duration) (int64, bool) {
	answer := make(chan *disk.UsageStat, 1)
	go func() {
		u, err := usage(root)
		if err != nil {
			u = nil
		}
		answer <- u
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case u := <-answer:
		if u == nil || u.Total == 0 {
			return 0, false
		}
		return int64(u.Free / (1 << 20)), true
	case <-timer.C:
		return 0, false
	}
}

// checkWorktreeCreateDiskFloor refuses, with rule disk_low, when the volume of
// root is known to have less than worktreeCreateMinFreeMB free. Not known never
// refuses; it leaves one line in the local log. While the app's own trash there is
// still being emptied the refusal is not final: it is still_in_progress, and the next
// ensure reads the space again.
//
// The detail names no path, because the refusal travels to the server.
func checkWorktreeCreateDiskFloor(root string) error {
	// Before the reading: the trash can be emptied between the two.
	emptying := trashStillEmptying(root)
	free, known := worktreeRootFreeMB(root)
	if !known {
		logLocalOnly("[worktree] the free space of %s could not be read; creating the worktree without the disk floor", root)
		return nil
	}
	if free < worktreeCreateMinFreeMB {
		if emptying {
			enqueueTrashReap(root)
			return policyRefusal(ruleStillInProgress, fmt.Sprintf(
				"%d MB free; creating a worktree needs at least %d MB, and this app is still emptying its trash of removed worktrees on that disk; ensure it again in a moment",
				free, worktreeCreateMinFreeMB))
		}
		return policyRefusal(ruleDiskLow,
			fmt.Sprintf("%d MB free; creating a worktree needs at least %d MB", free, worktreeCreateMinFreeMB))
	}
	return nil
}
