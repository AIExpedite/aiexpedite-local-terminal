package main

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ─────────────────────────── reading a shard's output ───────────────────────────
//
// A shard's raw output stays in its output.log and is never printed: it holds
// test logs, paths and whatever a failing test dumped. What the runner prints
// is read from it: top-level test names, counts, durations, one fixed error
// category per failure, and the suite's own "suite teardown:" line, which the
// suite already redacts and the runner redacts again.

// The same patterns as the suite's redactWatchdogField
// (test_suite_watchdog_test.go). Copied: this runner is its own package main
// and cannot import the root package.
var (
	redactSKPattern       = regexp.MustCompile(`sk-[A-Za-z0-9_-]+`)
	redactWinPathPattern  = regexp.MustCompile(`[A-Za-z]:\\[^\s]+`)
	redactUnixPathPattern = regexp.MustCompile(`/(?:[^\s/]+/)+[^\s/]*`)
)

// redactName replaces an sk- token, a Windows drive path and a Unix path with
// [REDACTED]. Every field the runner prints from a shard passes through it.
func redactName(s string) string {
	s = redactSKPattern.ReplaceAllString(s, "[REDACTED]")
	s = redactWinPathPattern.ReplaceAllString(s, "[REDACTED]")
	return redactUnixPathPattern.ReplaceAllString(s, "[REDACTED]")
}

// Matched anywhere in a line: a test that prints without a trailing newline
// pushes the next marker off the start of its line. A top-level name holds no
// slash; a subtest's always does.
var (
	runLinePattern    = regexp.MustCompile(`=== RUN\s+([A-Za-z]\w*)\s*$`)
	resultLinePattern = regexp.MustCompile(`--- (PASS|FAIL|SKIP): ([A-Za-z]\w*) \((\d+(?:\.\d+)?)s\)`)
	runningTestLine   = regexp.MustCompile(`^\s+([A-Za-z]\w*)(?:/\S*)? \(`)
	survivorsPattern  = regexp.MustCompile(`\bsurvivors=(\d+)`)
	shardListErrLine  = regexp.MustCompile(`^test shard: (shard-list-[a-z]+)\s*$`)
)

// shardOutput is what the runner reads from one shard's output.
type shardOutput struct {
	ran       map[string]bool
	passed    int
	skipped   int
	failed    []string
	durations map[string]float64
	// timedOut is the test Go's -test.timeout panic named as running.
	timedOut string
	// teardown is the suite's "suite teardown:" line, as printed.
	teardown string
	// shardListErr is the category TestMain exited 2 with.
	shardListErr string
}

func parseShardOutput(r io.Reader) shardOutput {
	out := shardOutput{ran: map[string]bool{}, durations: map[string]float64{}}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	inTimeout := false
	for sc.Scan() {
		line := sc.Text()
		if m := runLinePattern.FindStringSubmatch(line); m != nil {
			out.ran[m[1]] = true
		}
		if m := resultLinePattern.FindStringSubmatch(line); m != nil {
			switch m[1] {
			case "PASS":
				out.passed++
			case "SKIP":
				out.skipped++
			case "FAIL":
				out.failed = append(out.failed, m[2])
			}
			if d, err := strconv.ParseFloat(m[3], 64); err == nil {
				out.durations[m[2]] = d
			}
		}
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "panic: test timed out"):
			inTimeout = true
		case inTimeout && out.timedOut == "":
			if m := runningTestLine.FindStringSubmatch(line); m != nil {
				out.timedOut = m[1]
			}
		}
		if strings.HasPrefix(trimmed, "suite teardown:") {
			out.teardown = trimmed
		}
		if m := shardListErrLine.FindStringSubmatch(trimmed); m != nil {
			out.shardListErr = m[1]
		}
	}
	return out
}

// shardResult is one shard's run: its list, how it ended and what it printed.
type shardResult struct {
	index    int
	tests    []string
	elapsed  time.Duration
	exitCode int
	// killed: the runner's backstop ended it at the ceiling.
	killed bool
	// startErr: the shard never started.
	startErr bool
	output   shardOutput
}

// notRun counts the shard's listed tests its output never showed starting.
func (r shardResult) notRun() int {
	n := 0
	for _, name := range r.tests {
		if !r.output.ran[name] {
			n++
		}
	}
	return n
}

// teardownOverran: a phase overran, panicked or never ran.
func (r shardResult) teardownOverran() bool {
	t := r.output.teardown
	return strings.Contains(t, "=overran(") || strings.Contains(t, "=panicked(") || strings.Contains(t, "=not-run")
}

func (r shardResult) survivors() bool {
	m := survivorsPattern.FindStringSubmatch(r.output.teardown)
	return m != nil && m[1] != "0"
}

// sandboxKept: the shard may have left its sandbox (and possibly live
// children in it) as found, so nothing may delete under it. Only a teardown
// summary whose remove-sandbox phase ran proves the children were swept and
// the sandbox released; a shard that exited without printing one (a panic, a
// crash, an os.Exit before teardown) counts as not torn down.
func (r shardResult) sandboxKept() bool {
	switch {
	case r.killed || r.output.timedOut != "":
		return true
	case r.startErr:
		// It never started, so it made no sandbox.
		return false
	case r.output.shardListErr != "":
		// TestMain removed its sandbox itself before running any test.
		return false
	}
	t := r.output.teardown
	return t == "" || strings.Contains(t, "remove-sandbox=skipped") || strings.Contains(t, "remove-sandbox=not-run")
}

// categories names, in fixed words, why the shard failed; none when it
// passed.
func (r shardResult) categories() []string {
	var cats []string
	if r.startErr {
		return []string{"exit-start-failed"}
	}
	if r.killed {
		cats = append(cats, "killed-at-ceiling")
	}
	if r.output.timedOut != "" {
		cats = append(cats, "timeout("+r.output.timedOut+")")
	}
	if r.output.shardListErr != "" {
		cats = append(cats, r.output.shardListErr)
	}
	if len(r.output.failed) > 0 {
		cats = append(cats, "assertion")
	}
	if r.teardownOverran() {
		cats = append(cats, "teardown-overrun")
	}
	if r.survivors() {
		cats = append(cats, "survivor")
	}
	if n := r.notRun(); n > 0 {
		cats = append(cats, fmt.Sprintf("incomplete(%d not run)", n))
	}
	if len(cats) == 0 && r.exitCode != 0 {
		cats = append(cats, fmt.Sprintf("exit-%d", r.exitCode))
	}
	return cats
}

func (r shardResult) ok() bool {
	return r.exitCode == 0 && len(r.categories()) == 0
}

// writeShardSummary prints one shard's lines: counts, then each failing
// top-level test, then its categories and its teardown line. Every field from
// the shard's output is redacted.
func writeShardSummary(w io.Writer, r shardResult, shards int) {
	status := "ok"
	if !r.ok() {
		status = "FAIL"
	}
	fmt.Fprintf(w, "shard %d/%d: %s tests=%d pass=%d fail=%d skip=%d elapsed=%s exit=%d\n",
		r.index+1, shards, status, len(r.tests), r.output.passed, len(r.output.failed), r.output.skipped,
		formatSeconds(r.elapsed), r.exitCode)
	for _, name := range r.output.failed {
		fmt.Fprintf(w, "  FAIL %s: assertion\n", redactName(name))
	}
	if cats := r.categories(); len(cats) > 0 {
		for i := range cats {
			cats[i] = redactName(cats[i])
		}
		fmt.Fprintf(w, "  error: %s\n", strings.Join(cats, " "))
	}
	if r.output.teardown != "" {
		fmt.Fprintf(w, "  %s\n", redactName(r.output.teardown))
	}
}

func formatSeconds(d time.Duration) string {
	return strconv.FormatFloat(d.Round(100*time.Millisecond).Seconds(), 'f', -1, 64) + "s"
}
