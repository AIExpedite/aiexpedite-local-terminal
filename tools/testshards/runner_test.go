package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The acceptance tests for "the full suite exits within its ceiling": the real
// runner against a tiny fixture suite (testdata/fixture) whose TestMain
// honours the shard list as the desktop app's suite does.

type fixtureRun struct {
	out     string
	code    int
	elapsed time.Duration
	// temp is the TEMP the runner made its run folder in.
	temp string
	// cache is the durations file.
	cache string
}

// runFixture runs the runner over the fixture with its own TEMP and durations
// file. env is set for the shards to inherit.
func runFixture(t *testing.T, cfg config, env map[string]string) fixtureRun {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("testdata", "fixture"))
	if err != nil {
		t.Fatal(err)
	}
	temp := t.TempDir()
	for _, key := range []string{"TEMP", "TMP", "TMPDIR"} {
		t.Setenv(key, temp)
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	cfg.dir = dir
	if cfg.cacheFile == "" {
		cfg.cacheFile = filepath.Join(t.TempDir(), "durations.json")
	}
	var buf bytes.Buffer
	start := time.Now()
	code := run(cfg, &buf)
	return fixtureRun{out: buf.String(), code: code, elapsed: time.Since(start), temp: temp, cache: cfg.cacheFile}
}

// runFolders lists the run folders left in temp.
func runFolders(t *testing.T, temp string) []string {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(temp, runFolderPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	return left
}

func assertNoPathPrinted(t *testing.T, run fixtureRun) {
	t.Helper()
	if strings.Contains(run.out, run.temp) || strings.Contains(run.out, filepath.ToSlash(run.temp)) {
		t.Errorf("summary printed a path:\n%s", strings.ReplaceAll(run.out, run.temp, "<LEAKED>"))
	}
}

func TestRunner_ShardsFinishInsideTheCeilingWithProcessLocalTemp(t *testing.T) {
	report := t.TempDir()
	run := runFixture(t, config{shards: 3, ceiling: 60 * time.Second, teardownMargin: 10 * time.Second},
		map[string]string{"FIXTURE_REPORT_DIR": report})
	if run.code != 0 {
		t.Fatalf("exit = %d, want 0; summary:\n%s", run.code, run.out)
	}
	if run.elapsed >= 60*time.Second {
		t.Fatalf("run took %s, past its 60s ceiling", run.elapsed)
	}
	for _, want := range []string{"tests=11 shards=3", "shard 1/3: ok", "shard 2/3: ok", "shard 3/3: ok", "suite teardown:", "testshards: ok"} {
		if !strings.Contains(run.out, want) {
			t.Errorf("summary missing %q:\n%s", want, run.out)
		}
	}
	assertNoPathPrinted(t, run)

	// Every fast test ran once, with its shard's own TEMP inside this run's
	// folder.
	shardsSeen := map[string]bool{}
	for i := 1; i <= 9; i++ {
		name := "TestFixture0" + string(rune('0'+i))
		raw, err := os.ReadFile(filepath.Join(report, name+".txt"))
		if err != nil {
			t.Fatalf("%s did not run: %v", name, err)
		}
		got := string(raw)
		rel, err := filepath.Rel(run.temp, got)
		if err != nil || strings.HasPrefix(rel, "..") {
			t.Fatalf("%s ran with a TEMP outside the run's temp folder", name)
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) != 3 || !strings.HasPrefix(parts[0], runFolderPrefix) || parts[1] < "1" || parts[1] > "3" || parts[2] != shardTempName {
			t.Fatalf("%s TEMP = <temp>/%s, want <temp>/%s*/<i>/%s", name, filepath.ToSlash(rel), runFolderPrefix, shardTempName)
		}
		shardsSeen[parts[1]] = true
	}
	if len(shardsSeen) != 3 {
		t.Errorf("tests ran in %d shard folders, want 3", len(shardsSeen))
	}
	if left := runFolders(t, run.temp); len(left) != 0 {
		t.Fatalf("run folder not removed after a clean run (%d left)", len(left))
	}

	// Durations were saved for every listed test, for the next split.
	raw, err := os.ReadFile(run.cache)
	if err != nil {
		t.Fatalf("durations not saved: %v", err)
	}
	var saved durationsFile
	if err := json.Unmarshal(raw, &saved); err != nil || len(saved.Seconds) != 11 {
		t.Fatalf("saved durations = %d names (err %v), want 11", len(saved.Seconds), err)
	}
}

// A test that sleeps past the ceiling: Go's own -test.timeout, set inside the
// ceiling, names it, and the runner ends before the ceiling. The timed-out
// shard exits without its teardown, so its folder is kept, never deleted
// under what it may have left running.
func TestRunner_TimeoutNamesTheTestEndsBeforeTheCeilingAndKeepsTheRoot(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out a 45s ceiling")
	}
	const ceiling = 45 * time.Second
	events := filepath.Join(t.TempDir(), "events.json")
	run := runFixture(t, config{shards: 2, ceiling: ceiling, teardownMargin: 5 * time.Second,
		run: "^(TestFixture01|TestFixtureSleepsPastCeiling)$", jsonFile: events},
		map[string]string{"FIXTURE_SLEEP": "1"})
	if run.code != 1 {
		t.Fatalf("exit = %d, want 1; summary:\n%s", run.code, run.out)
	}
	if run.elapsed >= ceiling {
		t.Fatalf("run took %s, not inside its %s ceiling", run.elapsed, ceiling)
	}
	for _, want := range []string{"timeout(TestFixtureSleepsPastCeiling)", "shards-not-torn-down=1", "testshards: FAIL"} {
		if !strings.Contains(run.out, want) {
			t.Errorf("summary missing %q:\n%s", want, run.out)
		}
	}
	if strings.Contains(run.out, "killed-at-ceiling") {
		t.Errorf("the backstop fired before Go's own timeout:\n%s", run.out)
	}
	assertNoPathPrinted(t, run)
	if left := runFolders(t, run.temp); len(left) != 1 {
		t.Fatalf("run folders left = %d, want the timed-out run's kept", len(left))
	}

	// The report names the timed-out test as a failure, with the fixed line.
	got := readEvents(t, events)
	assertEventsSafe(t, events, run.temp)
	want := map[string]string{"TestFixture01": "pass", "TestFixtureSleepsPastCeiling": "fail", "": "fail"}
	if results := eventResults(got); !reflect.DeepEqual(results, want) {
		t.Fatalf("results = %v, want %v", results, want)
	}
	if !hasOutput(got, "TestFixtureSleepsPastCeiling", "testshards: timeout(TestFixtureSleepsPastCeiling)\n") {
		t.Fatalf("no timeout output for the timed-out test: %+v", got)
	}
}

// eventResults maps each test (the package as "") to its result action.
func eventResults(events []testEvent) map[string]string {
	out := map[string]string{}
	for _, e := range events {
		switch e.Action {
		case "pass", "fail", "skip":
			out[e.Test] = e.Action
		}
	}
	return out
}

// hasOutput: an output event of test starts with prefix.
func hasOutput(events []testEvent, test, prefix string) bool {
	for _, e := range events {
		if e.Action == "output" && e.Test == test && strings.HasPrefix(e.Output, prefix) {
			return true
		}
	}
	return false
}

// fixedOutput is every Output the runner may write: its own result lines.
var fixedOutput = regexp.MustCompile(`^(--- FAIL: \w+ \(\d+\.\d\ds\)|testshards: timeout\(\w+\))\n$`)

// assertEventsSafe: the file names no part of the run's TEMP and carries no
// Output but the runner's two fixed forms.
func assertEventsSafe(t *testing.T, path, temp string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{temp, filepath.ToSlash(temp), strings.ReplaceAll(temp, `\`, `\\`)} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("event file holds the run's TEMP path (%q)", leak)
		}
	}
	for _, e := range readEvents(t, path) {
		if e.Output != "" && !fixedOutput.MatchString(e.Output) {
			t.Errorf("event file holds output beyond the fixed forms: %q", e.Output)
		}
	}
}

// The event file is written on a passing and on a failing run, and -json
// never changes the exit code.
func TestRunner_WritesTestEventsWhetherItPassesOrFails(t *testing.T) {
	cfg := config{shards: 3, ceiling: 60 * time.Second, teardownMargin: 10 * time.Second}

	passing := cfg
	passing.jsonFile = filepath.Join(t.TempDir(), "results", "events.json")
	run := runFixture(t, passing, nil)
	if run.code != 0 {
		t.Fatalf("exit = %d, want 0; summary:\n%s", run.code, run.out)
	}
	events := readEvents(t, passing.jsonFile)
	assertEventsSafe(t, passing.jsonFile, run.temp)
	results := eventResults(events)
	if len(results) != 12 || results[""] != "pass" {
		t.Fatalf("results = %v, want 11 tests and the package, all pass", results)
	}
	runs := 0
	for _, e := range events {
		if e.Package != "fixture" {
			t.Fatalf("Package = %q, want fixture", e.Package)
		}
		if e.Action == "run" {
			runs++
		}
		if e.Test != "" && e.Action != "run" && e.Action != "pass" {
			t.Fatalf("passing run wrote %+v", e)
		}
	}
	if last := events[len(events)-1]; runs != 11 || last.Test != "" || last.Action != "pass" {
		t.Fatalf("runs = %d and last event %+v, want 11 and the package pass", runs, last)
	}

	failing := cfg
	env := map[string]string{"FIXTURE_FAIL": "1"}
	plain := runFixture(t, failing, env)
	failing.jsonFile = filepath.Join(t.TempDir(), "events.json")
	run = runFixture(t, failing, env)
	if run.code != 1 || run.code != plain.code {
		t.Fatalf("exit = %d with -json, %d without; want 1 both; summary:\n%s", run.code, plain.code, run.out)
	}
	events = readEvents(t, failing.jsonFile)
	assertEventsSafe(t, failing.jsonFile, run.temp)
	results = eventResults(events)
	if results["TestFixture02"] != "fail" || results[""] != "fail" || results["TestFixture01"] != "pass" || len(results) != 12 {
		t.Fatalf("results = %v, want TestFixture02 and the package failed, the rest passed", results)
	}
	if !hasOutput(events, "TestFixture02", "--- FAIL: TestFixture02 (") {
		t.Fatalf("no fixed failure line for TestFixture02: %+v", events)
	}
}

// fixtureTests is how many tests the fixture suite lists.
const fixtureTests = 11

// Every part runs, and together they run each fixture test exactly once. A
// computer's saved durations, which would move the split, are neither used
// nor written.
func TestRunner_PartsTogetherRunEveryTestOnceIgnoringSavedDurations(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "durations.json")
	const saved = `{"seconds":{"TestFixture01":1000}}`
	if err := os.WriteFile(cache, []byte(saved), 0o600); err != nil {
		t.Fatal(err)
	}
	ran := map[string]int{}
	for i, tests := range []int{4, 3, 4} {
		part := fmt.Sprintf("%d/3", i+1)
		events := filepath.Join(t.TempDir(), "events.json")
		run := runFixture(t, config{shards: 2, ceiling: 60 * time.Second, teardownMargin: 10 * time.Second,
			part: part, jsonFile: events, cacheFile: cache}, nil)
		if run.code != 0 {
			t.Fatalf("part %s: exit = %d, want 0; summary:\n%s", part, run.code, run.out)
		}
		// Even by count: the saved 1000 s of the first test would leave it
		// alone in the first part.
		for _, want := range []string{
			fmt.Sprintf("part=%s tests=%d of %d\n", part, tests, fixtureTests),
			fmt.Sprintf("tests=%d shards=2", tests),
		} {
			if !strings.Contains(run.out, want) {
				t.Errorf("part %s: summary missing %q:\n%s", part, want, run.out)
			}
		}
		for _, e := range readEvents(t, events) {
			if e.Test != "" && e.Action == "pass" {
				ran[e.Test]++
			}
		}
	}
	if len(ran) != fixtureTests {
		t.Errorf("the parts ran %d tests, want %d", len(ran), fixtureTests)
	}
	for name, n := range ran {
		if n != 1 {
			t.Errorf("%s ran %d times", name, n)
		}
	}
	if raw, err := os.ReadFile(cache); err != nil || string(raw) != saved {
		t.Errorf("a part changed the saved durations: %s (err %v)", raw, err)
	}
}

// -plan writes the part's list, balanced by the weights file, and starts no
// test.
func TestRunner_PlanWritesTheListAndRunsNoTest(t *testing.T) {
	weights := filepath.Join(t.TempDir(), "weights.json")
	if err := os.WriteFile(weights, []byte(`{"default":1,"seconds":{"TestFixture01":10}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	report := t.TempDir()
	plan := filepath.Join(t.TempDir(), "tests.txt")
	run := runFixture(t, config{ceiling: 60 * time.Second, teardownMargin: 10 * time.Second,
		cover: true, part: "1/2", weightsFile: weights, planFile: plan},
		map[string]string{"FIXTURE_REPORT_DIR": report})
	if run.code != 0 {
		t.Fatalf("exit = %d, want 0; summary:\n%s", run.code, run.out)
	}
	raw, err := os.ReadFile(plan)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "TestFixture01\n" {
		t.Errorf("plan = %q, want the one heavy test", raw)
	}
	if ran, err := os.ReadDir(report); err != nil || len(ran) != 0 {
		t.Errorf("%d tests ran (err %v), want none", len(ran), err)
	}
	assertNoPathPrinted(t, run)
	if left := runFolders(t, run.temp); len(left) != 0 {
		t.Errorf("planning left %d run folder(s)", len(left))
	}
}

// Anything that could make a job run the wrong share fails it: there is no
// fallback to the whole suite or to a split by count.
func TestRunner_RefusesABadPartOrWeights(t *testing.T) {
	malformed := filepath.Join(t.TempDir(), "weights.json")
	if err := os.WriteFile(malformed, []byte(`{"seconds":`), 0o600); err != nil {
		t.Fatal(err)
	}
	plan := filepath.Join(t.TempDir(), "tests.txt")
	for name, tc := range map[string]struct {
		cfg  config
		want string
	}{
		"index 0":              {config{part: "0/2"}, "bad -part"},
		"index past the total": {config{part: "3/2"}, "bad -part"},
		"no total":             {config{part: "1"}, "bad -part"},
		"not numbers":          {config{part: "a/b"}, "bad -part"},
		"trailing text":        {config{part: "1/2x"}, "bad -part"},
		"weights without part": {config{weightsFile: malformed}, "need -part"},
		"plan without part":    {config{planFile: plan}, "need -part"},
		"plan with a report":   {config{part: "1/2", planFile: plan, jsonFile: filepath.Join(t.TempDir(), "e.json")}, "no -json report"},
		"missing weights":      {config{part: "1/2", weightsFile: malformed + ".missing"}, "weights-unreadable"},
		"malformed weights":    {config{part: "1/2", weightsFile: malformed}, "weights-malformed"},
		"more parts than tests": {config{part: "1/12", planFile: plan},
			"more-parts-than-tests"},
		"no test left by -run": {config{part: "1/2", run: "^TestNoSuch$", planFile: plan},
			"more-parts-than-tests"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.cfg.ceiling, tc.cfg.teardownMargin = 60*time.Second, 10*time.Second
			run := runFixture(t, tc.cfg, nil)
			if run.code == 0 || !strings.Contains(run.out, tc.want) {
				t.Fatalf("exit = %d, want a failure with %q; summary:\n%s", run.code, tc.want, run.out)
			}
			if _, err := os.Stat(plan); err == nil {
				t.Fatal("a refused run wrote a plan")
			}
		})
	}
}

func TestRunner_CeilingShorterThanTheMarginIsRefusedAtOnce(t *testing.T) {
	run := runFixture(t, config{shards: 2, ceiling: 5 * time.Second, teardownMargin: 10 * time.Second}, nil)
	if run.code != 1 || !strings.Contains(run.out, "ceiling-too-short") {
		t.Fatalf("exit = %d, want 1 with ceiling-too-short; summary:\n%s", run.code, run.out)
	}
	if run.elapsed > 2*time.Second {
		t.Fatalf("refusal took %s: it must not build or start a shard", run.elapsed)
	}
	if left := runFolders(t, run.temp); len(left) != 0 {
		t.Fatalf("a refused run made %d run folder(s)", len(left))
	}
}

// os.RemoveAll descends a Windows junction: a run folder holding any link is
// kept and reported by count, and what the link points at is untouched.
func TestRunner_LinkLeftInAShardKeepsTheRoot(t *testing.T) {
	outside := t.TempDir()
	sentinel := filepath.Join(outside, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := runFixture(t, config{shards: 1, ceiling: 60 * time.Second, teardownMargin: 10 * time.Second,
		run: "^TestFixtureLeavesALink$"},
		map[string]string{"FIXTURE_LINK_TARGET": outside})
	if run.code != 0 {
		t.Fatalf("exit = %d, want 0 (the test passed); summary:\n%s", run.code, run.out)
	}
	if !strings.Contains(run.out, "kept the run folder: links=1 shards-not-torn-down=0") {
		t.Fatalf("summary does not report the kept link by count:\n%s", run.out)
	}
	assertNoPathPrinted(t, run)
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("the folder the link points at lost its file: %v", err)
	}
	left := runFolders(t, run.temp)
	if len(left) != 1 {
		t.Fatalf("run folders left = %d, want 1 kept", len(left))
	}
	// t.TempDir's own cleanup uses os.RemoveAll, which would follow the
	// junction: unlink it first.
	link := filepath.Join(left[0], "1", shardTempName, "link-to-outside")
	if err := os.Remove(link); err != nil {
		t.Fatalf("unlinking the fixture's link: %v", err)
	}
}
