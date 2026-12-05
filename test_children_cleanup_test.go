package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func startLongLivedHelper(t *testing.T, withLedger bool) *exec.Cmd {
	t.Helper()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/c", "ping", "-n", "60", "127.0.0.1")
	} else {
		cmd = exec.Command("sleep", "60")
	}
	if withLedger {
		if err := startTestChild(t, cmd); err != nil {
			t.Fatalf("startTestChild: %v", err)
		}
		return cmd
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	return cmd
}

func TestChildrenCleanup_HangSessionSweptOnCleanup(t *testing.T) {
	var subOwner string
	var subPID int
	t.Run("hang_session", func(t *testing.T) {
		subOwner = t.Name()
		// Start a hang-mode session through captureSessionWithConfigTimeout; it
		// will not emit session_ended within 500ms, so t.Cleanup must shut it
		// down and sweep any surviving mock child.
		_, _, _, err := captureSessionWithConfigTimeout(t, "grok-acp-hang", "grok", []string{"--help"}, "", nil, 500*time.Millisecond)
		if err != nil {
			t.Fatalf("captureSessionWithConfig: %v", err)
		}
		live := liveTestChildren(subOwner)
		if len(live) > 0 {
			subPID = live[0].PID
		}
	})

	if remaining := liveTestChildren(subOwner); len(remaining) != 0 {
		t.Fatalf("expected 0 live children after subtest cleanup, got %d (%+v)", len(remaining), remaining)
	}
	if subPID > 0 {
		ledgerFile := filepath.Join(testChildLedgerDir(), fmt.Sprintf("%d.json", subPID))
		if _, err := os.Stat(ledgerFile); !os.IsNotExist(err) {
			t.Fatalf("expected ledger file %s to be removed after cleanup, stat err=%v", ledgerFile, err)
		}
	}
}

func TestChildrenCleanup_BlockUntilReleasedOnSuiteExitAndWrongStartToken(t *testing.T) {
	testExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	t.Run("suite_process_exits", func(t *testing.T) {
		var helper *exec.Cmd
		if runtime.GOOS == "windows" {
			helper = exec.Command("cmd", "/c", "ping", "-n", "60", "127.0.0.1")
		} else {
			helper = exec.Command("sleep", "60")
		}
		if err := helper.Start(); err != nil {
			t.Fatalf("start helper: %v", err)
		}
		helperTok, err := processStartToken(helper.Process.Pid)
		if err != nil {
			_ = helper.Process.Kill()
			_, _ = helper.Process.Wait()
			t.Fatalf("processStartToken: %v", err)
		}

		mock := exec.Command(testExe)
		env := setEnvVar(os.Environ(), mockCLIEnvVar, "grok-acp-hang")
		env = setEnvVar(env, testSuitePIDEnv, strconv.Itoa(helper.Process.Pid))
		env = setEnvVar(env, testSuiteStartEnv, helperTok)
		mock.Env = env
		if err := mock.Start(); err != nil {
			_ = helper.Process.Kill()
			_, _ = helper.Process.Wait()
			t.Fatalf("start mock: %v", err)
		}
		t.Cleanup(func() {
			_ = mock.Process.Kill()
			_, _ = mock.Process.Wait()
		})

		_ = helper.Process.Kill()
		_, _ = helper.Process.Wait()

		done := make(chan error, 1)
		go func() { done <- mock.Wait() }()
		select {
		case waitErr := <-done:
			var exitErr *exec.ExitError
			if !errors.As(waitErr, &exitErr) || exitErr.ExitCode() != 3 {
				t.Fatalf("mock exit err = %v, want exit code 3", waitErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("mock did not exit within 5s after recorded suite process ended")
		}
	})

	t.Run("wrong_start_token", func(t *testing.T) {
		helper := startLongLivedHelper(t, false)
		mock := exec.Command(testExe)
		env := setEnvVar(os.Environ(), mockCLIEnvVar, "grok-acp-hang")
		env = setEnvVar(env, testSuitePIDEnv, strconv.Itoa(helper.Process.Pid))
		wrongStart := "wrong:0"
		switch runtime.GOOS {
		case "windows":
			wrongStart = "win:999999999"
		case "linux":
			wrongStart = "linux:wrongboot:1"
		case "darwin":
			wrongStart = "darwin:999999999"
		}
		env = setEnvVar(env, testSuiteStartEnv, wrongStart)
		mock.Env = env
		if err := mock.Start(); err != nil {
			t.Fatalf("start mock: %v", err)
		}
		t.Cleanup(func() {
			_ = mock.Process.Kill()
			_, _ = mock.Process.Wait()
		})

		done := make(chan error, 1)
		go func() { done <- mock.Wait() }()
		select {
		case waitErr := <-done:
			var exitErr *exec.ExitError
			if !errors.As(waitErr, &exitErr) || exitErr.ExitCode() != 3 {
				t.Fatalf("mock exit err = %v, want exit code 3", waitErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("mock did not exit within 5s for wrong suite start token")
		}
	})
}

func TestChildrenCleanup_BlockUntilReleasedLifetimeCap(t *testing.T) {
	testExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	mock := exec.Command(testExe)
	env := setEnvVar(os.Environ(), mockCLIEnvVar, "grok-acp-hang")
	env = setEnvVar(env, "AIX_TEST_MOCK_MAX_LIFETIME", "2s")
	mock.Env = env
	if err := mock.Start(); err != nil {
		t.Fatalf("start mock: %v", err)
	}
	t.Cleanup(func() {
		_ = mock.Process.Kill()
		_, _ = mock.Process.Wait()
	})

	done := make(chan error, 1)
	go func() { done <- mock.Wait() }()
	select {
	case waitErr := <-done:
		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) || exitErr.ExitCode() != 3 {
			t.Fatalf("mock exit err = %v, want exit code 3", waitErr)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("mock did not exit on 2s lifetime cap")
	}
}

func TestChildrenCleanup_ReusedPIDNotKilled(t *testing.T) {
	helper := startLongLivedHelper(t, false)
	fakeOwner := t.Name() + "/reused"
	wrongToken := "win:123456789"
	if runtime.GOOS == "linux" {
		wrongToken = "linux:fakeboot:12345"
	} else if runtime.GOOS == "darwin" {
		wrongToken = "darwin:12345"
	}
	writeTestChildRecord(testChildRecord{
		PID:       helper.Process.Pid,
		StartTime: wrongToken,
		Mode:      "reused-pid-test",
		Owner:     fakeOwner,
		Exe:       "helper",
		StartedAt: time.Now().UnixNano(),
	})

	ended := sweepTestChildren(fakeOwner)
	if ended != 0 {
		t.Fatalf("expected 0 ended for mismatched start token, got %d", ended)
	}
	realTok, err := processStartToken(helper.Process.Pid)
	if err != nil || realTok == "" {
		t.Fatalf("expected helper to still be alive after sweep, err=%v", err)
	}
}

func TestChildrenCleanup_WindowsShimTreeAndWaitDelay(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific shim tree and WaitDelay test")
	}
	dir := t.TempDir()
	installMockCLI(t, dir, "hang-mock.exe")
	shim := filepath.Join(dir, "hang.cmd")
	if err := os.WriteFile(shim, []byte("@echo off\r\n\"%~dp0hang-mock.exe\" %*\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(dir, "grandchild.pid")
	cmd := exec.Command("cmd.exe", "/d", "/c", shim)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	env := setEnvVar(os.Environ(), mockCLIEnvVar, "grok-smoke-hang")
	env = setEnvVar(env, mockGrokSmokeHangPidEnv, pidFile)
	cmd.Env = env
	if err := startTestChild(t, cmd); err != nil {
		t.Fatalf("startTestChild: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	var grandchildPID int
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if p, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && p > 0 {
				grandchildPID = p
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if grandchildPID == 0 {
		t.Fatal("grandchild never wrote pid file")
	}

	// Killing only cmd.exe leaves the grandchild holding stdout open; Wait must
	// still return within WaitDelay (5s).
	_ = cmd.Process.Kill()
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	select {
	case <-waitDone:
	case <-time.After(8 * time.Second):
		t.Fatal("cmd.Wait did not return within WaitDelay")
	}

	// Now sweepTestChildren must end the surviving grandchild too.
	sweepTestChildren(t.Name())
	gcTok, _ := processStartToken(grandchildPID)
	if gcTok != "" {
		// Re-probe via ledgerProcess if needed, but processStartToken failing
		// confirms it exited.
		t.Fatalf("expected grandchild %d to be ended by sweep", grandchildPID)
	}
}

func TestChildrenCleanup_StartTestChildWithoutAIXEnv(t *testing.T) {
	var subOwner string
	var childPID int
	var childTok string
	t.Run("stripped_env", func(t *testing.T) {
		subOwner = t.Name()
		var cmd *exec.Cmd
		if runtime.GOOS == "windows" {
			cmd = exec.Command("cmd", "/c", "ping", "-n", "60", "127.0.0.1")
		} else {
			cmd = exec.Command("sleep", "60")
		}
		// Explicitly strip AIX_TEST_* from child env.
		var cleanEnv []string
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "AIX_TEST_") {
				cleanEnv = append(cleanEnv, kv)
			}
		}
		cmd.Env = cleanEnv
		if err := startTestChild(t, cmd); err != nil {
			t.Fatalf("startTestChild: %v", err)
		}
		childPID = cmd.Process.Pid
		var err error
		childTok, err = processStartToken(childPID)
		if err != nil {
			t.Fatalf("processStartToken: %v", err)
		}
		if len(liveTestChildren(subOwner)) == 0 {
			t.Fatal("expected startTestChild to record child in ledger")
		}
	})

	if probeRecordedProcess(ledgerProcess{PID: childPID, StartTime: childTok}) == processOurs {
		t.Fatalf("expected child %d to be ended by subtest cleanup", childPID)
	}
}

func TestChildrenCleanup_UnownedMockSkippedByPerTestSweepEndedByGlobalSweep(t *testing.T) {
	t.Setenv(testChildDirEnv, t.TempDir())
	testExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(testExe)
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, testOwnerEnv+"=") {
			env = append(env, kv)
		}
	}
	cmd.Env = setEnvVar(env, mockCLIEnvVar, "grok-acp-hang")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start unowned mock: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	tok, err := processStartToken(cmd.Process.Pid)
	if err != nil {
		t.Fatalf("processStartToken: %v", err)
	}

	// Wait for the mock to write its own ledger file.
	deadline := time.Now().Add(5 * time.Second)
	ledgerPath := filepath.Join(testChildLedgerDir(), fmt.Sprintf("%d.json", cmd.Process.Pid))
	for time.Now().Before(deadline) {
		if _, err := os.Stat(ledgerPath); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Per-test sweep for this test must skip the unowned mock.
	sweepTestChildren(t.Name())
	if probeRecordedProcess(ledgerProcess{PID: cmd.Process.Pid, StartTime: tok}) != processOurs {
		t.Fatal("per-test sweep should not end an unowned mock")
	}

	// Global sweep must end it.
	if ended := sweepTestChildren(""); ended == 0 {
		t.Fatal("expected global sweep to end unowned mock")
	}
	_, _ = cmd.Process.Wait()
	if probeRecordedProcess(ledgerProcess{PID: cmd.Process.Pid, StartTime: tok}) == processOurs {
		t.Fatal("expected unowned mock to be gone after global sweep")
	}
}

func TestChildrenCleanup_RemoveAllSucceedsAfterForcedSweep(t *testing.T) {
	dir, err := os.MkdirTemp("", "forced-sweep-dir-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	name := "grok"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	mockBin := installMockCLI(t, dir, name)
	cmd := exec.Command(mockBin)
	cmd.Env = setEnvVar(os.Environ(), mockCLIEnvVar, "grok-acp-hang")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start mock: %v", err)
	}
	// Wait for ledger record so sweepTestChildren finds it.
	ledgerPath := filepath.Join(testChildLedgerDir(), fmt.Sprintf("%d.json", cmd.Process.Pid))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(ledgerPath); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	sweepTestChildren(t.Name())
	_, _ = cmd.Process.Wait()

	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("os.RemoveAll failed after forced sweep: %v", err)
	}
}

func TestChildrenCleanup_OwnerFilterIsolatesTests(t *testing.T) {
	ownerA := t.Name() + "/A"
	ownerB := t.Name() + "/B"

	cmdB := startLongLivedHelper(t, false)
	tokB, err := processStartToken(cmdB.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	writeTestChildRecord(testChildRecord{
		PID:       cmdB.Process.Pid,
		StartTime: tokB,
		Mode:      "helper-b",
		Owner:     ownerB,
		Exe:       "helper",
		StartedAt: time.Now().UnixNano(),
	})

	if ended := sweepTestChildren(ownerA); ended != 0 {
		t.Fatalf("sweeping ownerA ended %d processes, want 0", ended)
	}
	if probeRecordedProcess(ledgerProcess{PID: cmdB.Process.Pid, StartTime: tokB}) != processOurs {
		t.Fatal("sweeping ownerA killed ownerB's live child")
	}
}

// stubSweepEnd replaces sweepEndRecordedProcess for one test. Register it
// AFTER starting the children, so its restore runs before their own cleanup
// sweeps (t.Cleanup is LIFO) and those end them for real.
func stubSweepEnd(t *testing.T, fn func(ledgerProcess, time.Duration) processProbeResult) {
	t.Helper()
	prev := sweepEndRecordedProcess
	sweepEndRecordedProcess = fn
	t.Cleanup(func() { sweepEndRecordedProcess = prev })
}

func ledgerFileExists(rec testChildRecord) bool {
	_, err := os.Stat(filepath.Join(testChildLedgerDir(), fmt.Sprintf("%d.json", rec.PID)))
	return err == nil
}

func TestChildrenCleanup_SweepWithinBudgetReportsSurvivor(t *testing.T) {
	cmd := startLongLivedHelper(t, true)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	stubSweepEnd(t, func(ledgerProcess, time.Duration) processProbeResult {
		<-release
		return processGone
	})

	budget := 500 * time.Millisecond
	start := time.Now()
	ended, survivors := sweepTestChildrenWithin(t.Name(), budget, testChildSweepParallelism)
	if elapsed := time.Since(start); elapsed > budget+time.Second {
		t.Fatalf("sweep took %s with a %s budget: a stuck end was awaited", elapsed, budget)
	}
	if ended != 0 || len(survivors) != 1 || survivors[0].PID != cmd.Process.Pid {
		t.Fatalf("ended=%d survivors=%+v, want the stuck child as the one survivor", ended, survivors)
	}
	if !ledgerFileExists(survivors[0]) {
		t.Fatal("a survivor's ledger file was removed")
	}

	// The real end still works once the seam is back.
	sweepEndRecordedProcess = endRecordedProcess
	if ended, survivors := sweepTestChildrenWithin(t.Name(), 30*time.Second, testChildSweepParallelism); ended != 1 || len(survivors) != 0 {
		t.Fatalf("real sweep: ended=%d survivors=%d, want 1 and 0", ended, len(survivors))
	}
}

func TestChildrenCleanup_SweepIsParallel(t *testing.T) {
	var pids []int
	for i := 0; i < 4; i++ {
		pids = append(pids, startLongLivedHelper(t, true).Process.Pid)
	}
	stubSweepEnd(t, func(rec ledgerProcess, wait time.Duration) processProbeResult {
		time.Sleep(2 * time.Second)
		return endRecordedProcess(rec, wait)
	})

	start := time.Now()
	ended, survivors := sweepTestChildrenWithin(t.Name(), 30*time.Second, testChildSweepParallelism)
	elapsed := time.Since(start)
	if ended != len(pids) || len(survivors) != 0 {
		t.Fatalf("ended=%d survivors=%d, want %d and 0", ended, len(survivors), len(pids))
	}
	// Serial would be 4 × 2 s = 8 s.
	if elapsed > 5*time.Second {
		t.Fatalf("sweep of %d children took %s: not parallel", len(pids), elapsed)
	}
}

func TestChildrenCleanup_SweepCountsOnlyGone(t *testing.T) {
	a := startLongLivedHelper(t, true).Process.Pid
	b := startLongLivedHelper(t, true).Process.Pid
	stubSweepEnd(t, func(rec ledgerProcess, _ time.Duration) processProbeResult {
		if rec.PID == a {
			return processOurs
		}
		return processUnknown
	})

	ended, survivors := sweepTestChildrenWithin(t.Name(), 10*time.Second, testChildSweepParallelism)
	if ended != 0 || len(survivors) != 2 {
		t.Fatalf("ended=%d survivors=%d, want 0 and 2", ended, len(survivors))
	}
	for _, rec := range survivors {
		if rec.PID != a && rec.PID != b {
			t.Errorf("unexpected survivor pid %d", rec.PID)
		}
		if !ledgerFileExists(rec) {
			t.Errorf("ledger file of survivor %d was removed", rec.PID)
		}
	}
}
