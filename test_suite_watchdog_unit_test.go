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

// Paths outside the sandbox and captured home are not removed by the root
// replacements, so the generic path patterns must catch them: single
// backslash Windows separators, and Unix paths containing the letter "s".
func TestSuiteWatchdog_RedactsPathsOutsideKnownRoots(t *testing.T) {
	cases := []struct {
		in, leak string
	}{
		{`copy failed: open C:\work\agent.test.exe: denied`, `C:\work\agent.test.exe`},
		{`copy failed: open D:\scratch\sessions\mock.exe`, `scratch`},
		{`copy failed: open /srv/sessions/users/agent.test: denied`, `/srv/sessions/users/agent.test`},
		{`copy failed: open /tmp/ssss/mock`, `ssss`},
	}
	for _, tc := range cases {
		got := redactWatchdogField(tc.in, false)
		if strings.Contains(got, tc.leak) {
			t.Errorf("redactWatchdogField(%q) = %q; leaked %q", tc.in, got, tc.leak)
		}
		if !strings.Contains(got, "[REDACTED]") {
			t.Errorf("redactWatchdogField(%q) = %q; want [REDACTED] marker", tc.in, got)
		}
		if !strings.HasPrefix(got, "copy failed: open ") {
			t.Errorf("redactWatchdogField(%q) = %q; non-path text was altered", tc.in, got)
		}
	}
}

func TestSuiteWatchdog_ZeroAndShortTimeoutsAndStop(t *testing.T) {
	// -test.timeout 0 (no limit) arms the 20-minute fallback, so a binary
	// nothing else bounds still reports; a focused 90 s run stays a no-op.
	if got := effectiveSuiteWatchdogTimeout(0); got != 20*time.Minute {
		t.Fatalf("effectiveSuiteWatchdogTimeout(0) = %s, want 20m", got)
	}
	if got := effectiveSuiteWatchdogTimeout(90 * time.Second); got != 90*time.Second {
		t.Fatalf("effectiveSuiteWatchdogTimeout(90s) = %s, want 90s", got)
	}
	if got := effectiveSuiteWatchdogTimeout(18 * time.Minute); got != 18*time.Minute {
		t.Fatalf("effectiveSuiteWatchdogTimeout(18m) = %s, want 18m", got)
	}

	var buf bytes.Buffer
	stopZero := armSuiteWatchdogWithTimeout(effectiveSuiteWatchdogTimeout(0), &buf)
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

	out := formatSuiteWatchdogOutput(live, unreadable, 5*time.Second, time.Now(), "")
	if !strings.Contains(out, "unreadable=1") {
		t.Fatalf("expected unreadable=1 in output, got %q", out)
	}
	if strings.Contains(out, secretPayload) {
		t.Fatalf("unreadable file contents leaked into watchdog output: %q", out)
	}
}

// The teardown's phase label shares the watchdog's format and redaction: a
// phase string carrying a sandbox path prints [REDACTED].
func TestSuiteWatchdog_PhaseLabelIsRedacted(t *testing.T) {
	sandbox := testSandboxDir
	if sandbox == "" {
		t.Skip("no suite sandbox")
	}
	out := formatSuiteWatchdogOutput(nil, 0, 3*time.Second, time.Now(), "sweep-children")
	if !strings.HasPrefix(out, "suite watchdog: phase=sweep-children elapsed=3s live=0") {
		t.Fatalf("unexpected phase output: %q", out)
	}
	out = formatSuiteWatchdogOutput(nil, 0, time.Second, time.Now(), filepath.Join(sandbox, "phase"))
	if strings.Contains(out, sandbox) || !strings.Contains(out, "phase=[REDACTED]") {
		t.Fatalf("phase label not redacted: %q", out)
	}
	if out := formatSuiteWatchdogOutput(nil, 0, time.Second, time.Now(), ""); strings.Contains(out, "phase=") {
		t.Fatalf("an empty phase must print no label: %q", out)
	}
}
