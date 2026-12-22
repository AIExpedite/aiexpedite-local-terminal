package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata/events.golden.json")

const goldenPackage = "github.com/AIExpedite/aiexpedite-local-terminal"

var goldenNow = time.Date(2026, 12, 22, 10, 9, 31, 0, time.UTC)

// readEvents parses an event file, one JSON object per line.
func readEvents(t *testing.T, path string) []testEvent {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var events []testEvent
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e testEvent
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		events = append(events, e)
	}
	return events
}

// summarize reduces events to "action test" pairs, for comparing order.
func summarize(events []testEvent) []string {
	var out []string
	for _, e := range events {
		out = append(out, strings.TrimSpace(e.Action+" "+e.Test))
	}
	return out
}

// Pins the file format: field order, ordering across shards, the shared Time,
// where each Elapsed comes from and the fixed failure text. The CI check
// script's line matches are written against it.
func TestEvents_MatchTheGoldenFile(t *testing.T) {
	results := []shardResult{
		shardFrom([]string{"TestA", "TestB", "TestC"}, 1,
			"=== RUN   TestA\n--- PASS: TestA (0.50s)\n=== RUN   TestB\n--- SKIP: TestB (0.01s)\n"+
				"=== RUN   TestC\n    c_test.go:9: got 1 from /home/dev/x\n--- FAIL: TestC (1.20s)\nFAIL\n"+passingTeardown),
		shardFrom([]string{"TestD", "TestSlow"}, 2,
			"=== RUN   TestD\n--- PASS: TestD (0.00s)\n=== RUN   TestSlow\npanic: test timed out after 40s\n\trunning tests:\n\t\tTestSlow (40s)\n"),
	}
	path := filepath.Join(t.TempDir(), "events.json")
	if err := writeEvents(path, goldenPackage, results, 1, 570200*time.Millisecond, goldenNow); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "events.golden.json")
	if *updateGolden {
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	// Git may check the golden file out with CRLF on Windows.
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(got, want) {
		t.Fatalf("events differ from %s (go test -run TestEvents_MatchTheGoldenFile -update rewrites it):\n%s", golden, got)
	}
}

// The test Go's timeout panic named is a failure; a listed test with no
// result line gets no event at all, since it neither passed nor failed.
func TestEvents_TimeoutIsAFailureAndATestThatNeverRanHasNoEvent(t *testing.T) {
	res := shardFrom([]string{"TestA", "TestSlow", "TestC"}, 2,
		"=== RUN   TestA\n--- PASS: TestA (0.00s)\n=== RUN   TestSlow\npanic: test timed out after 40s\n\trunning tests:\n\t\tTestSlow (40s)\n")
	events := buildEvents("p", []shardResult{res}, 1, time.Second, goldenNow)
	want := []string{"run TestA", "pass TestA", "run TestSlow", "output TestSlow", "fail TestSlow", "fail"}
	if got := summarize(events); !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if out := events[3].Output; out != "testshards: timeout(TestSlow)\n" {
		t.Errorf("timeout output = %q", out)
	}
	if e := events[4].Elapsed; e == nil || *e != 40 {
		t.Errorf("timed-out test's Elapsed = %v, want 40 from the panic's line", e)
	}
}

func TestEvents_RedactNames(t *testing.T) {
	res := shardResult{tests: []string{"x"}, output: shardOutput{
		results:  []testResult{{name: "TestKey sk-ant-api03_AbC-123", action: "fail", seconds: 0.1}},
		timedOut: `TestIn C:\Users\dev\AppData`,
	}}
	var buf bytes.Buffer
	for _, e := range buildEvents("p", []shardResult{res}, 1, time.Second, goldenNow) {
		line, _ := json.Marshal(e)
		buf.Write(line)
	}
	got := buf.String()
	for _, forbidden := range []string{"sk-ant", "AbC-123", "Users", "AppData"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("events hold %q:\n%s", forbidden, got)
		}
	}
	for _, want := range []string{`"Test":"TestKey [REDACTED]"`, `"Output":"--- FAIL: TestKey [REDACTED] (0.10s)\n"`,
		`"Output":"testshards: timeout(TestIn [REDACTED])\n"`} {
		if !strings.Contains(got, want) {
			t.Errorf("events missing %s:\n%s", want, got)
		}
	}
}

// A run that refused before any shard ran tested nothing: one package
// failure and no test.
func TestEvents_EarlyRefusalIsOnePackageFailure(t *testing.T) {
	events := buildEvents("p", nil, 1, 300*time.Millisecond, goldenNow)
	if len(events) != 1 || events[0].Action != "fail" || events[0].Test != "" || events[0].Package != "p" {
		t.Fatalf("events = %+v, want one package fail", events)
	}

	// Through run: the refused run's file holds that one event.
	path := filepath.Join(t.TempDir(), "out", "events.json")
	dir, err := filepath.Abs(filepath.Join("testdata", "fixture"))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	code := run(config{dir: dir, shards: 2, ceiling: 5 * time.Second, teardownMargin: 10 * time.Second, jsonFile: path}, &buf)
	if code != 1 || !strings.Contains(buf.String(), "ceiling-too-short") {
		t.Fatalf("exit = %d, summary:\n%s", code, buf.String())
	}
	if got := summarize(readEvents(t, path)); !reflect.DeepEqual(got, []string{"fail"}) {
		t.Fatalf("events = %v, want [fail]", got)
	}
	if strings.Contains(buf.String(), "test report not written") {
		t.Fatalf("report reported unwritten:\n%s", buf.String())
	}
}

// A report that cannot be written prints one fixed line, no path, and never
// changes the exit code.
func TestEvents_UnwritableReportKeepsTheExitCode(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config{shards: 1, ceiling: 60 * time.Second, teardownMargin: 10 * time.Second, run: "^TestFixture01$"}
	plain := runFixture(t, cfg, nil)
	cfg.jsonFile = filepath.Join(blocker, "events.json")
	withJSON := runFixture(t, cfg, nil)
	if plain.code != 0 || withJSON.code != plain.code {
		t.Fatalf("exit = %d with an unwritable report, %d without; summaries:\n%s\n%s", withJSON.code, plain.code, withJSON.out, plain.out)
	}
	if !strings.Contains(withJSON.out, "testshards: test report not written\n") {
		t.Fatalf("summary missing the fixed line:\n%s", withJSON.out)
	}
	if strings.Contains(withJSON.out, "a-file") {
		t.Fatalf("summary printed the report's path:\n%s", withJSON.out)
	}
}

// Without an import path there is no report: Package must never vary.
func TestEvents_NoPackagePathNoReportSameExitCode(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-package")
	path := filepath.Join(t.TempDir(), "events.json")
	temp := t.TempDir()
	for _, key := range []string{"TEMP", "TMP", "TMPDIR"} {
		t.Setenv(key, temp)
	}
	cfg := config{dir: missing, shards: 1, ceiling: time.Minute, teardownMargin: 10 * time.Second}
	var plain, withJSON bytes.Buffer
	plainCode := run(cfg, &plain)
	cfg.jsonFile = path
	code := run(cfg, &withJSON)
	if code != plainCode || code == 0 {
		t.Fatalf("exit = %d with -json, %d without; want the same failure", code, plainCode)
	}
	if !strings.Contains(withJSON.String(), "testshards: test report not written\n") {
		t.Fatalf("summary missing the fixed line:\n%s", withJSON.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a report was written without an import path (stat err %v)", err)
	}
}
