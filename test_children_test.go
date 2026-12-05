package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	testSuitePIDEnv   = "AIX_TEST_SUITE_PID"
	testSuiteStartEnv = "AIX_TEST_SUITE_START"
	testChildDirEnv   = "AIX_TEST_CHILD_DIR"
	testOwnerEnv      = "AIX_TEST_OWNER"
)

var (
	// mockMaxLifetime caps how long blockUntilReleased waits before exiting on
	// its own. Overridden in unit tests.
	mockMaxLifetime = 10 * time.Minute

	// mockSuitePollInterval is how often blockUntilReleased checks whether the
	// test suite process is still alive.
	mockSuitePollInterval = time.Second
)

type testChildRecord struct {
	PID       int    `json:"pid"`
	StartTime string `json:"startTime"`
	PGID      int    `json:"pgid,omitempty"`
	Mode      string `json:"mode,omitempty"`
	Owner     string `json:"owner,omitempty"`
	Exe       string `json:"exe,omitempty"`
	StartedAt int64  `json:"startedAt,omitempty"`
}

func (r testChildRecord) ledgerProcess() ledgerProcess {
	return ledgerProcess{
		PID:       r.PID,
		StartTime: r.StartTime,
		PGID:      r.PGID,
	}
}

func testChildLedgerDir() string {
	if dir := strings.TrimSpace(os.Getenv(testChildDirEnv)); dir != "" {
		return dir
	}
	if testSandboxDir != "" {
		return filepath.Join(testSandboxDir, "children")
	}
	return ""
}

// armSuiteChildLedger exports the suite's PID, start token, and child ledger
// directory into the process environment so every spawned child inherits them.
func armSuiteChildLedger() {
	pid := os.Getpid()
	setEnvOrDie(testSuitePIDEnv, strconv.Itoa(pid))
	if tok, err := processStartToken(pid); err == nil && tok != "" {
		setEnvOrDie(testSuiteStartEnv, tok)
	}
	if dir := testChildLedgerDir(); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "armSuiteChildLedger: cannot create %s: %v\n", dir, err)
			os.Exit(1)
		}
		setEnvOrDie(testChildDirEnv, dir)
	}
}

func writeTestChildRecord(rec testChildRecord) {
	dir := testChildLedgerDir()
	if dir == "" || rec.PID <= 0 || rec.StartTime == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	if rec.StartedAt == 0 {
		rec.StartedAt = time.Now().UnixNano()
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return
	}
	target := filepath.Join(dir, fmt.Sprintf("%d.json", rec.PID))
	tmp := filepath.Join(dir, fmt.Sprintf("%d.json.tmp.%d", rec.PID, time.Now().UnixNano()))
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		_ = os.WriteFile(target, data, 0o600)
	}
}

// recordMockChild writes this mock child's own ledger entry as its first act.
// mockCLIWarmupMode exits immediately and records nothing.
func recordMockChild(mode string) {
	if mode == "" || mode == mockCLIWarmupMode {
		return
	}
	if testChildLedgerDir() == "" {
		return
	}
	pid := os.Getpid()
	tok, err := processStartToken(pid)
	if err != nil || tok == "" {
		return
	}
	writeTestChildRecord(testChildRecord{
		PID:       pid,
		StartTime: tok,
		Mode:      mode,
		Owner:     os.Getenv(testOwnerEnv),
		Exe:       filepath.Base(os.Args[0]),
		StartedAt: time.Now().UnixNano(),
	})
}

// ownTestChildren tags children spawned during t with t.Name() and registers a
// per-test cleanup sweep. Uses t.Setenv, so callers cannot use t.Parallel().
func ownTestChildren(t *testing.T) {
	t.Helper()
	owner := t.Name()
	t.Setenv(testOwnerEnv, owner)
	t.Cleanup(func() {
		sweepTestChildren(owner)
	})
}

// blockUntilReleased replaces select {} in hang-mode mocks. It exits with code
// 3 if the parent test suite process disappears or mockMaxLifetime elapses.
func blockUntilReleased() {
	var suite ledgerProcess
	watchSuite := false
	if pidStr := strings.TrimSpace(os.Getenv(testSuitePIDEnv)); pidStr != "" {
		if pid, err := strconv.Atoi(pidStr); err == nil && pid > 0 {
			if start := strings.TrimSpace(os.Getenv(testSuiteStartEnv)); start != "" {
				suite = ledgerProcess{PID: pid, StartTime: start}
				if probeRecordedProcess(suite) != processUnknown {
					watchSuite = true
				}
			}
		}
	}

	maxLifetime := mockMaxLifetime
	if raw := strings.TrimSpace(os.Getenv("AIX_TEST_MOCK_MAX_LIFETIME")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			maxLifetime = d
		}
	}
	maxTimer := time.NewTimer(maxLifetime)
	defer maxTimer.Stop()

	if !watchSuite {
		<-maxTimer.C
		os.Exit(3)
	}

	ticker := time.NewTicker(mockSuitePollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-maxTimer.C:
			os.Exit(3)
		case <-ticker.C:
			if probeRecordedProcess(suite) == processGone {
				os.Exit(3)
			}
		}
	}
}

func readTestChildLedger() (records []testChildRecord, unreadable int) {
	dir := testChildLedgerDir()
	if dir == "" {
		return nil, 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, 0
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			unreadable++
			continue
		}
		var rec testChildRecord
		if err := json.Unmarshal(raw, &rec); err != nil || rec.PID <= 0 || rec.StartTime == "" {
			unreadable++
			continue
		}
		records = append(records, rec)
	}
	return records, unreadable
}

func liveTestChildrenWithUnreadable(owner string) (live []testChildRecord, unreadable int) {
	records, unreadable := readTestChildLedger()
	for _, rec := range records {
		if owner != "" && rec.Owner != owner {
			continue
		}
		if probeRecordedProcess(rec.ledgerProcess()) == processOurs {
			live = append(live, rec)
		}
	}
	return live, unreadable
}

// liveTestChildren returns all currently live child records matching owner
// (or all owners when owner is empty).
func liveTestChildren(owner string) []testChildRecord {
	live, _ := liveTestChildrenWithUnreadable(owner)
	return live
}

const (
	// testChildSweepBudget bounds one per-test sweep: six times the wait for
	// a single child, so an ordinary cleanup behaves as it always did.
	testChildSweepBudget = 30 * time.Second
	// testChildSweepParallelism caps how many children are ended at once.
	testChildSweepParallelism = 8
	// testChildEndWait is how long one end waits for its child to exit.
	testChildEndWait = 5 * time.Second
)

// sweepEndRecordedProcess is endRecordedProcess behind a seam, so a test can
// make an end stick on every OS (runRecordedTreeKill exists only on Windows).
// A sweep reads it once, before it starts any goroutine.
var sweepEndRecordedProcess = endRecordedProcess

// sweepTestChildren ends all live recorded children for owner (or all owners
// when owner is empty) using reuse-safe identity verification, and removes
// their ledger files. It returns how many it ended.
func sweepTestChildren(owner string) (ended int) {
	ended, _ = sweepTestChildrenWithin(owner, testChildSweepBudget, testChildSweepParallelism)
	return ended
}

// sweepTestChildrenWithin is sweepTestChildren bounded by budget, ending up to
// parallel children at once. Only a child that is gone afterwards counts as
// ended and loses its ledger file. One still alive (processOurs), one that
// cannot be read (processUnknown) and one whose end has not returned by the
// budget are survivors, and their ledger files stay. An end still running at
// the budget is abandoned, never awaited; ends not yet started are dropped.
func sweepTestChildrenWithin(owner string, budget time.Duration, parallel int) (ended int, survivors []testChildRecord) {
	dir := testChildLedgerDir()
	if dir == "" {
		return 0, nil
	}
	if parallel < 1 {
		parallel = 1
	}
	ledgerFile := func(rec testChildRecord) string {
		return filepath.Join(dir, fmt.Sprintf("%d.json", rec.PID))
	}
	records, _ := readTestChildLedger()
	var targets []testChildRecord
	for _, rec := range records {
		res := probeRecordedProcess(rec.ledgerProcess())
		if res == processGone {
			_ = os.Remove(ledgerFile(rec))
			continue
		}
		if owner != "" && rec.Owner != owner {
			continue
		}
		if res == processOurs {
			targets = append(targets, rec)
		}
	}
	if len(targets) == 0 {
		return 0, nil
	}

	// Each goroutine writes only its own slot, then sends its index; the
	// buffer holds every index, so an abandoned goroutine never blocks.
	endFn := sweepEndRecordedProcess
	results := make([]processProbeResult, len(targets))
	done := make(chan int, len(targets))
	sem := make(chan struct{}, parallel)
	abandon := make(chan struct{})
	defer close(abandon)
	for i, rec := range targets {
		go func(i int, rec testChildRecord) {
			select {
			case sem <- struct{}{}:
			case <-abandon:
				return
			}
			defer func() { <-sem }()
			results[i] = endFn(rec.ledgerProcess(), testChildEndWait)
			done <- i
		}(i, rec)
	}

	reported := make([]bool, len(targets))
	timer := time.NewTimer(budget)
	defer timer.Stop()
collect:
	for received := 0; received < len(targets); received++ {
		select {
		case i := <-done:
			reported[i] = true
		case <-timer.C:
			break collect
		}
	}
	for i, rec := range targets {
		if reported[i] && results[i] == processGone {
			ended++
			_ = os.Remove(ledgerFile(rec))
			continue
		}
		survivors = append(survivors, rec)
	}
	return ended, survivors
}

// startTestChild starts a non-mock child process with a bounded WaitDelay,
// records it in the child ledger under t.Name(), and registers cleanup.
func startTestChild(t *testing.T, cmd *exec.Cmd) error {
	t.Helper()
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = 5 * time.Second
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if cmd.Process != nil {
		if tok, err := processStartToken(cmd.Process.Pid); err == nil && tok != "" {
			writeTestChildRecord(testChildRecord{
				PID:       cmd.Process.Pid,
				StartTime: tok,
				Mode:      "child",
				Owner:     t.Name(),
				Exe:       filepath.Base(cmd.Path),
				StartedAt: time.Now().UnixNano(),
			})
		}
	}
	ownTestChildren(t)
	return nil
}
