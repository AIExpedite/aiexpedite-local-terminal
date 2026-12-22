package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func shardFrom(tests []string, exitCode int, output string) shardResult {
	return shardResult{tests: tests, exitCode: exitCode, elapsed: 1500 * time.Millisecond,
		output: parseShardOutput(strings.NewReader(output))}
}

const passingTeardown = "suite teardown: tests=0 stop-watchdog=0s shutdown-hosts=0s sweep-children=0s ended=0 verify-children=0s survivors=0 remove-sandbox=0.1s exit=0\n"

func TestReport_PassingShard(t *testing.T) {
	r := shardFrom([]string{"TestA", "TestB"}, 0,
		"=== RUN   TestA\n--- PASS: TestA (0.50s)\n=== RUN   TestB\n=== RUN   TestB/sub\n    --- SKIP: TestB/sub (0.00s)\n--- SKIP: TestB (0.01s)\nPASS\n"+passingTeardown)
	if !r.ok() || r.categories() != nil {
		t.Fatalf("a passing shard reads as failed: %v", r.categories())
	}
	want := []testResult{{name: "TestA", action: "pass", seconds: 0.5}, {name: "TestB", action: "skip", seconds: 0.01}}
	if !reflect.DeepEqual(r.output.results, want) {
		t.Fatalf("results = %+v, want %+v (subtests absent)", r.output.results, want)
	}
	if r.output.passed() != 1 || r.output.skipped() != 1 || r.output.failed() != nil {
		t.Fatalf("counts pass=%d skip=%d fail=%v, want 1, 1 and none (subtests not counted)", r.output.passed(), r.output.skipped(), r.output.failed())
	}
	if want := map[string]float64{"TestA": 0.5, "TestB": 0.01}; !reflect.DeepEqual(r.output.durations(), want) {
		t.Fatalf("durations = %v, want %v", r.output.durations(), want)
	}
}

// The per-test results behind the assertion and timeout categories: the
// failure is recorded once, in order, and the test the panic named, which
// has no result line, is not among them.
func TestReport_ResultsOfFailingShards(t *testing.T) {
	assertion := shardFrom([]string{"TestA"}, 1,
		"=== RUN   TestA\n=== RUN   TestA/sub\n    --- FAIL: TestA/sub (0.00s)\n--- FAIL: TestA (0.25s)\nFAIL\n"+passingTeardown)
	if want := []testResult{{name: "TestA", action: "fail", seconds: 0.25}}; !reflect.DeepEqual(assertion.output.results, want) {
		t.Errorf("assertion: results = %+v, want %+v", assertion.output.results, want)
	}
	if got := assertion.output.failed(); !reflect.DeepEqual(got, []string{"TestA"}) {
		t.Errorf("assertion: failed = %v, want [TestA]", got)
	}

	timeout := shardFrom([]string{"TestA", "TestSlow", "TestC"}, 2,
		"=== RUN   TestA\n--- PASS: TestA (0.00s)\n=== RUN   TestSlow\npanic: test timed out after 40s\n\trunning tests:\n\t\tTestSlow (40s)\n")
	if want := []testResult{{name: "TestA", action: "pass", seconds: 0}}; !reflect.DeepEqual(timeout.output.results, want) {
		t.Errorf("timeout: results = %+v, want %+v", timeout.output.results, want)
	}
	if timeout.output.timedOut != "TestSlow" || timeout.output.timedOutSeconds != 40 {
		t.Errorf("timeout: timedOut = %q after %vs, want TestSlow after 40s", timeout.output.timedOut, timeout.output.timedOutSeconds)
	}
	if timeout.output.passed() != 1 || timeout.output.failed() != nil {
		t.Errorf("timeout: pass=%d fail=%v, want 1 and none", timeout.output.passed(), timeout.output.failed())
	}
}

func TestReport_Categories(t *testing.T) {
	cases := []struct {
		name string
		res  shardResult
		want []string
	}{
		{"assertion", shardFrom([]string{"TestA"}, 1,
			"=== RUN   TestA\n    a_test.go:9: got 1\n--- FAIL: TestA (0.00s)\nFAIL\n"+strings.Replace(passingTeardown, "tests=0", "tests=1", 1)),
			[]string{"assertion"}},
		{"timeout names the running test", shardFrom([]string{"TestA", "TestSlow", "TestC"}, 2,
			"=== RUN   TestA\n--- PASS: TestA (0.00s)\n=== RUN   TestSlow\npanic: test timed out after 40s\n\trunning tests:\n\t\tTestSlow (40s)\n\ngoroutine 1 [running]:\n"),
			[]string{"timeout(TestSlow)", "incomplete(1 not run)"}},
		{"timeout inside a subtest names its top-level test", shardFrom([]string{"TestP"}, 2,
			"=== RUN   TestP\n=== RUN   TestP/case_1\npanic: test timed out after 1m0s\n\trunning tests:\n\t\tTestP/case_1 (1m0s)\n"),
			[]string{"timeout(TestP)"}},
		{"teardown overrun", shardFrom([]string{"TestA"}, 1,
			"=== RUN   TestA\n--- PASS: TestA (0.00s)\nsuite teardown: tests=0 stop-watchdog=0s shutdown-hosts=overran(10s) sweep-children=not-run remove-sandbox=not-run exit=1\n"),
			[]string{"teardown-overrun"}},
		{"survivor", shardFrom([]string{"TestA"}, 1,
			"=== RUN   TestA\n--- PASS: TestA (0.00s)\nsuite teardown: tests=0 sweep-children=2s ended=0 verify-children=0s survivors=1 remove-sandbox=skipped exit=1\n"),
			[]string{"survivor"}},
		{"incomplete with exit 0", shardFrom([]string{"TestA", "TestB", "TestC"}, 0,
			"=== RUN   TestA\n--- PASS: TestA (0.00s)\n"+passingTeardown),
			[]string{"incomplete(2 not run)"}},
		{"killed at the ceiling", shardResult{tests: []string{"TestA"}, exitCode: 1, killed: true,
			output: parseShardOutput(strings.NewReader("=== RUN   TestA\n"))},
			[]string{"killed-at-ceiling"}},
		{"shard list unusable", shardFrom([]string{"TestA"}, 2, "test shard: shard-list-empty\n"),
			[]string{"shard-list-empty", "incomplete(1 not run)"}},
		{"bare exit code", shardFrom([]string{"TestA"}, 3, "=== RUN   TestA\n--- PASS: TestA (0.00s)\n"+passingTeardown),
			[]string{"exit-3"}},
	}
	for _, c := range cases {
		if got := c.res.categories(); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: categories = %v, want %v", c.name, got, c.want)
		}
		if c.res.ok() {
			t.Errorf("%s: reads as ok", c.name)
		}
	}
}

// A shard counts as torn down only when its teardown summary shows the
// remove-sandbox phase ran; anything else keeps the run folder, since its
// children's sweep and verification may never have run.
func TestReport_SandboxKeptUnlessTeardownRemovedIt(t *testing.T) {
	cases := []struct {
		name string
		res  shardResult
		want bool
	}{
		{"teardown removed the sandbox", shardFrom([]string{"TestA"}, 0, "=== RUN   TestA\n--- PASS: TestA (0.00s)\n"+passingTeardown), false},
		{"removal failed after the sweep", shardFrom([]string{"TestA"}, 0,
			"=== RUN   TestA\n--- PASS: TestA (0.00s)\nsuite teardown: tests=0 survivors=0 remove-sandbox=0s remove-sandbox-failures=1 remove-sandbox-error=in-use exit=0\n"), false},
		{"panic exits without teardown", shardFrom([]string{"TestA"}, 2,
			"=== RUN   TestA\n--- FAIL: TestA (0.00s)\npanic: boom [recovered]\n\ngoroutine 7 [running]:\n"), true},
		{"crash with no output", shardFrom([]string{"TestA"}, 3, ""), true},
		{"removal skipped", shardFrom([]string{"TestA"}, 1,
			"=== RUN   TestA\n--- PASS: TestA (0.00s)\nsuite teardown: tests=0 survivors=1 remove-sandbox=skipped exit=1\n"), true},
		{"removal not run", shardFrom([]string{"TestA"}, 1,
			"=== RUN   TestA\n--- PASS: TestA (0.00s)\nsuite teardown: tests=0 shutdown-hosts=overran(10s) remove-sandbox=not-run exit=1\n"), true},
		{"timeout", shardFrom([]string{"TestA"}, 2,
			"=== RUN   TestA\npanic: test timed out after 1s\n\trunning tests:\n\t\tTestA (1s)\n"), true},
		{"killed at the ceiling", shardResult{tests: []string{"TestA"}, exitCode: 1, killed: true,
			output: parseShardOutput(strings.NewReader("=== RUN   TestA\n"))}, true},
		{"never started", shardResult{tests: []string{"TestA"}, exitCode: -1, startErr: true}, false},
		{"shard list unusable", shardFrom([]string{"TestA"}, 2, "test shard: shard-list-empty\n"), false},
	}
	for _, c := range cases {
		if got := c.res.sandboxKept(); got != c.want {
			t.Errorf("%s: sandboxKept = %v, want %v", c.name, got, c.want)
		}
	}
}

// writeModule writes a throwaway Go module for a runner-level failure.
func writeModule(t *testing.T, testFile string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module broken\n\ngo 1.26.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x_test.go"), []byte(testFile), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func runModule(t *testing.T, dir string) (string, int) {
	t.Helper()
	temp := t.TempDir()
	for _, key := range []string{"TEMP", "TMP", "TMPDIR"} {
		t.Setenv(key, temp)
	}
	var buf bytes.Buffer
	code := run(config{dir: dir, shards: 2, ceiling: time.Minute, teardownMargin: 10 * time.Second}, &buf)
	if left, _ := filepath.Glob(filepath.Join(temp, runFolderPrefix+"*")); len(left) != 0 {
		t.Errorf("a failed run left %d run folder(s)", len(left))
	}
	if strings.Contains(buf.String(), dir) || strings.Contains(buf.String(), temp) {
		t.Errorf("summary printed a path:\n%s", buf.String())
	}
	return buf.String(), code
}

func TestReport_BuildFailed(t *testing.T) {
	out, code := runModule(t, writeModule(t, "package broken\n\nfunc TestX(t *testing.T) { this does not compile }\n"))
	if code != 1 || !strings.Contains(out, "build-failed") {
		t.Fatalf("exit = %d, summary:\n%s", code, out)
	}
	if strings.Contains(out, "does not compile") || strings.Contains(out, "x_test.go") {
		t.Fatalf("the compiler's output was echoed:\n%s", out)
	}
}

func TestReport_ListFailed(t *testing.T) {
	out, code := runModule(t, writeModule(t, "package broken\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestMain(m *testing.M) { os.Exit(3) }\n\nfunc TestX(t *testing.T) {}\n"))
	if code != 1 || !strings.Contains(out, "list-failed") {
		t.Fatalf("exit = %d, summary:\n%s", code, out)
	}
}

func TestReport_RedactsPathsAndTokens(t *testing.T) {
	for in, want := range map[string]string{
		`removing C:\Users\dev\AppData\Local\Temp\aix-agent-test-home-1\security.log: in use`: "removing [REDACTED] in use",
		"open /home/dev/.config/agent/security.log failed":                                    "open [REDACTED] failed",
		"key sk-ant-api03_AbC-123 leaked":                                                     "key [REDACTED] leaked",
		"TestPlainName":                                                                       "TestPlainName",
	} {
		if got := redactName(in); got != want {
			t.Errorf("redactName(%q) = %q, want %q", in, got, want)
		}
	}
}

// What a failing test printed — file contents, config values, paths — stays
// in the shard's log; the summary carries names, counts and categories only.
func TestReport_SummaryNeverEchoesOutput(t *testing.T) {
	const payload = "CONFIG_TOKEN=hunter2-payload"
	out := "=== RUN   TestLeaky\n    leaky_test.go:12: read " + payload + " from /home/dev/.config/agent/config.toml\n" +
		"--- FAIL: TestLeaky (0.02s)\nFAIL\n" +
		`suite teardown: tests=1 remove-sandbox=0s remove-sandbox-failures=1 remove-sandbox-error=in-use C:\Users\dev\x exit=1` + "\n"
	r := shardFrom([]string{"TestLeaky"}, 1, out)
	var buf bytes.Buffer
	writeShardSummary(&buf, r, 2)
	got := buf.String()
	for _, forbidden := range []string{payload, "hunter2", "/home/dev", `C:\Users`, "config.toml"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("summary echoed %q:\n%s", forbidden, got)
		}
	}
	for _, want := range []string{"shard 1/2: FAIL tests=1 pass=0 fail=1 skip=0 elapsed=1.5s exit=1", "FAIL TestLeaky: assertion",
		"error: assertion", "remove-sandbox-error=in-use [REDACTED]"} {
		if !strings.Contains(got, want) {
			t.Errorf("summary missing %q:\n%s", want, got)
		}
	}
}
