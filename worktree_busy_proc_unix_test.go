//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// The process scan on the builds that have one (worktree_busy_proc_linux.go,
// worktree_busy_proc_darwin.go): a person's own terminal registers nothing,
// and only its current directory shows it.

// startChildIn starts cmd with its current directory at dir and ends it at
// cleanup.
func startChildIn(t *testing.T, cmd *exec.Cmd, dir string) *exec.Cmd {
	t.Helper()
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %v: %v", cmd.Args, err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

func TestRemoveWorktreeIsBusyWhileAProcessIsInsideTheFeatureFolder(t *testing.T) {
	fx, created := busyFixture(t, "feature/process-inside")
	child := startChildIn(t, exec.Command("sleep", "30"), created.Path)

	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusyProcessCwd)
	assertWorktreeIntact(t, created.Path)

	// Once it has gone, the folder goes.
	_ = child.Process.Kill()
	_ = child.Wait()
	res, err = removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree after the process ended: %v", err)
	}
	assertRemoved(t, res, created.Path)
}

// The scan itself, on this platform: it sees the child in the folder and
// nothing in a folder where nothing runs.
func TestProcessCwdsWithinFindsAChildByItsCurrentDirectory(t *testing.T) {
	base := tempRootDir(t)
	busy := filepath.Join(base, "busy")
	idle := filepath.Join(base, "idle")
	for _, d := range []string{filepath.Join(busy, "deeper"), idle} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	startChildIn(t, exec.Command("sleep", "30"), filepath.Join(busy, "deeper"))

	hits, err := processCwdsWithin(context.Background(), []string{busy, idle})
	if err != nil {
		t.Fatalf("processCwdsWithin: %v", err)
	}
	if len(hits) != 1 || hits[0] != busy {
		t.Fatalf("hits = %v, want only %s", hits, busy)
	}
}

// git's file-system monitor daemon watches the worktree from inside it and
// holds no work: the scan skips it. The child is this test binary, sleeping
// under the argv the daemon runs with.
func TestRemoveWorktreeSkipsGitsFileSystemMonitorDaemon(t *testing.T) {
	fx, created := busyFixture(t, "feature/fsmonitor")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	daemon := exec.Command(self)
	daemon.Args = []string{"git", "fsmonitor--daemon", "run", "--detach"}
	daemon.Env = append(os.Environ(), mockCLIEnvVar+"=stdin-deaf-hang")
	startChildIn(t, daemon, created.Path)

	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoved(t, res, created.Path)
}

// A scan that cannot run never reads as "nothing is using it".
func TestRemoveWorktreeAnswersAFailedProcessScanAsProbeFailed(t *testing.T) {
	stubProcessScan(t, func(context.Context, []string) ([]string, error) {
		return nil, errors.New("listing processes: permission denied")
	})
	fx, created := busyFixture(t, "feature/probe-failed")
	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusyProbeFailed)
	assertWorktreeIntact(t, created.Path)
}

// The builds that scan report the flag that says so.
func TestProcessScanBuildsReportScopedBusy(t *testing.T) {
	if !processCwdScanSupported {
		t.Fatal("a build with a process scan must report it")
	}
	if !newMachineCapabilities().Worktree.ScopedBusy {
		t.Fatal("capabilities.worktree.scopedBusy is false on a build with a process scan")
	}
}
