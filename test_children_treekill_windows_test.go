package main

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"time"
)

// teardownTreeKillTimeout bounds one `taskkill /T` during the suite teardown.
const teardownTreeKillTimeout = 10 * time.Second

// installBoundedTreeKill points the recorded-process tree kill at a bounded
// taskkill for the suite teardown's sweep. Production KillProcessTree has no
// timeout, and a stuck taskkill would hold teardown. endRecordedProcess still
// calls TerminateProcess on its pinned handle afterwards, so a timed-out
// taskkill costs only the descendants. Never restored: an abandoned sweep
// goroutine may still read it, and the process is about to exit.
func installBoundedTreeKill() {
	runRecordedTreeKill = boundedTreeKill
}

func boundedTreeKill(pid int) error {
	if pid <= 0 {
		return fmt.Errorf("invalid pid %d", pid)
	}
	ctx, cancel := context.WithTimeout(context.Background(), teardownTreeKillTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "taskkill", "/F", "/T", "/PID", strconv.Itoa(pid))
	cmd.WaitDelay = 2 * time.Second
	hideWindow(cmd)
	return cmd.Run()
}
