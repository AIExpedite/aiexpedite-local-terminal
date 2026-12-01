package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSuiteWatchdog_FormatAndRedaction(t *testing.T) {
	now := time.Now()
	sandbox := testSandboxDir
	if sandbox == "" {
		sandbox = filepath.Join(t.TempDir(), "sandbox-secret")
	}
	realHome := realHomeAtStartup
	if realHome == "" {
		realHome = `C:\Users\alice`
	}

	records := []testChildRecord{
		{
			PID:       101,
			StartTime: "tok1",
			Mode:      filepath.Join(sandbox, "secret-dir") + " sk-proj-abc123456789",
			Owner:     "TestOne/sub",
			Exe:       filepath.Join(realHome, "bin", "codex.exe"),
			StartedAt: now.Add(-15 * time.Second).UnixNano(),
		},
		{
			PID:       202,
			StartTime: "tok2",
			Mode:      "grok-acp-hang",
			Owner:     "",
			Exe:       "grok.exe",
			StartedAt: now.Add(-45 * time.Second).UnixNano(),
		},
	}

	report := formatSuiteWatchdogReport(records, now)

	for _, want := range []string{"TestOne/sub", "unowned", "101", "202", "15s", "45s", "grok-acp-hang", "codex.exe"} {
		if !strings.Contains(report, want) {
			t.Errorf("report missing %q:\n%s", want, report)
		}
	}
	// Oldest (202, 45s) should appear before newer (101, 15s).
	if strings.Index(report, "pid=202") > strings.Index(report, "pid=101") {
		t.Errorf("expected oldest child first in report:\n%s", report)
	}

	for _, forbidden := range []string{sandbox, realHome, "sk-proj-abc123456789"} {
		if forbidden != "" && strings.Contains(report, forbidden) {
			t.Errorf("report leaked sensitive string %q:\n%s", forbidden, report)
		}
	}
	if !strings.Contains(report, "[REDACTED]") {
		t.Errorf("expected [REDACTED] marker in report:\n%s", report)
	}
}

func TestSuiteWatchdog_ZeroAndShortTimeoutsAndStop(t *testing.T) {
	var buf bytes.Buffer
	stopZero := armSuiteWatchdogWithTimeout(0, &buf)
	stopZero()

	stopShort := armSuiteWatchdogWithTimeout(90*time.Second, &buf)
	stopShort()

	stopLong := armSuiteWatchdogWithTimeout(3*time.Minute, &buf)
	stopLong()

	if buf.Len() != 0 {
		t.Fatalf("expected no watchdog output when stopped or under 2m, got %q", buf.String())
	}
}

func TestSuiteWatchdog_UnreadableLedgerFileCountedNotEchoed(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(testChildDirEnv, dir)

	secretPayload := "SECRET_UNREADABLE_PAYLOAD_DO_NOT_ECHO"
	if err := os.WriteFile(filepath.Join(dir, "999999.json"), []byte("{not-json "+secretPayload), 0o600); err != nil {
		t.Fatal(err)
	}

	live, unreadable := liveTestChildrenWithUnreadable("")
	if len(live) != 0 {
		t.Fatalf("expected 0 live children, got %d", len(live))
	}
	if unreadable != 1 {
		t.Fatalf("expected unreadable=1, got %d", unreadable)
	}

	out := formatSuiteWatchdogOutput(live, unreadable, 5*time.Second, time.Now())
	if !strings.Contains(out, "unreadable=1") {
		t.Fatalf("expected unreadable=1 in output, got %q", out)
	}
	if strings.Contains(out, secretPayload) {
		t.Fatalf("unreadable file contents leaked into watchdog output: %q", out)
	}
}
