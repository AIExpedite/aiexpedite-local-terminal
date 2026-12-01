package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

var (
	watchdogSKPattern       = regexp.MustCompile(`sk-[A-Za-z0-9_-]+`)
	watchdogWinPathPattern  = regexp.MustCompile(`[A-Za-z]:\\[^\s]+`)
	watchdogUnixPathPattern = regexp.MustCompile(`/(?:[^\s/]+/)+[^\s/]*`)
)

func redactWatchdogField(s string, allowSubtestSlash bool) string {
	if s == "" {
		return ""
	}
	if testSandboxDir != "" {
		s = strings.ReplaceAll(s, testSandboxDir, "[REDACTED]")
	}
	if realHomeAtStartup != "" {
		s = strings.ReplaceAll(s, realHomeAtStartup, "[REDACTED]")
	}
	s = redactSensitiveData(s)
	s = watchdogSKPattern.ReplaceAllString(s, "[REDACTED]")
	if !allowSubtestSlash {
		s = watchdogWinPathPattern.ReplaceAllString(s, "[REDACTED]")
		s = watchdogUnixPathPattern.ReplaceAllString(s, "[REDACTED]")
	}
	return s
}

// formatSuiteWatchdogReport formats a redacted, age-sorted report of live
// test child processes.
func formatSuiteWatchdogReport(records []testChildRecord, now time.Time) string {
	sorted := append([]testChildRecord(nil), records...)
	sort.Slice(sorted, func(i, j int) bool {
		// Oldest first (smallest StartedAt).
		if sorted[i].StartedAt != sorted[j].StartedAt {
			return sorted[i].StartedAt < sorted[j].StartedAt
		}
		return sorted[i].PID < sorted[j].PID
	})

	var b strings.Builder
	fmt.Fprintf(&b, "suite watchdog: %d live child(ren)\n", len(sorted))
	for _, rec := range sorted {
		owner := redactWatchdogField(rec.Owner, true)
		if owner == "" {
			owner = "unowned"
		}
		mode := redactWatchdogField(rec.Mode, false)
		if mode == "" {
			mode = "unknown"
		}
		exe := redactWatchdogField(filepath.Base(rec.Exe), false)
		if exe == "" || exe == "." {
			exe = "unknown"
		}
		age := time.Duration(0)
		if rec.StartedAt > 0 {
			age = now.Sub(time.Unix(0, rec.StartedAt))
			if age < 0 {
				age = 0
			}
		}
		fmt.Fprintf(&b, "  owner=%s mode=%s pid=%d age=%s exe=%s\n",
			owner, mode, rec.PID, age.Round(time.Second), exe)
	}
	return b.String()
}

func formatSuiteWatchdogOutput(records []testChildRecord, unreadable int, elapsed time.Duration, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "suite watchdog: elapsed=%s live=%d", elapsed.Round(time.Second), len(records))
	if unreadable > 0 {
		fmt.Fprintf(&b, " unreadable=%d", unreadable)
	}
	b.WriteByte('\n')
	if len(records) > 0 {
		b.WriteString(formatSuiteWatchdogReport(records, now))
	}
	return b.String()
}

// armSuiteWatchdog schedules a diagnostic report 60 seconds before
// -test.timeout expires. When -test.timeout is 0 or under 2 minutes, it returns
// a no-op stop function.
func armSuiteWatchdog() (stop func()) {
	var timeout time.Duration
	if f := flag.Lookup("test.timeout"); f != nil {
		if d, err := time.ParseDuration(f.Value.String()); err == nil {
			timeout = d
		}
	}
	return armSuiteWatchdogWithTimeout(timeout, os.Stderr)
}

func armSuiteWatchdogWithTimeout(timeout time.Duration, sink io.Writer) func() {
	if timeout < 2*time.Minute {
		return func() {}
	}
	start := time.Now()
	fireAfter := timeout - time.Minute
	timer := time.AfterFunc(fireAfter, func() {
		records, unreadable := liveTestChildrenWithUnreadable("")
		out := formatSuiteWatchdogOutput(records, unreadable, time.Since(start), time.Now())
		if sink != nil {
			_, _ = io.WriteString(sink, out)
		}
	})
	return func() {
		timer.Stop()
	}
}
