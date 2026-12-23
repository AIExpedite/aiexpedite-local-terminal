package main

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// CI's check that a shard ran every test it was given
// (.github/scripts/check-test-reports.sh --tests), run on small files.
func TestCheckReports_EveryListedTestNeedsAResult(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("CI uses --tests on Linux only; on Windows the runner itself fails an incomplete shard")
	}
	const (
		passA    = `{"Time":"t","Action":"pass","Package":"p","Test":"TestA","Elapsed":0.1}` + "\n"
		skipB    = `{"Time":"t","Action":"skip","Package":"p","Test":"TestB","Elapsed":0}` + "\n"
		runB     = `{"Time":"t","Action":"run","Package":"p","Test":"TestB"}` + "\n"
		passBSub = `{"Time":"t","Action":"pass","Package":"p","Test":"TestB/sub","Elapsed":0}` + "\n"
		passBC   = `{"Time":"t","Action":"pass","Package":"p","Test":"TestBC","Elapsed":0}` + "\n"
	)
	junit := writeTestFile(t, "junit.xml", "<testsuites>\n<testcase name=\"TestA\"></testcase>\n</testsuites>\n")
	for name, tc := range map[string]struct {
		list, events string
		testsPassed  string
		wantFail     bool
		want         string
	}{
		"complete": {"TestA\nTestB\n", passA + runB + skipB, "true", false, "all 2 listed tests have a result"},
		// Neither a start, nor a subtest, nor a longer name is TestB's result.
		"one missing": {"TestA\nTestB\n", passA + runB + passBSub + passBC, "true", true,
			"1 of 2 listed tests have no result, first: TestB"},
		"missing in a failed run": {"TestA\nTestB\n", passA, "false", false,
			"1 of 2 listed tests have no result, first: TestB"},
		"no results at all": {"TestA\nTestB\n", "", "true", true, "2 of 2 listed tests have no result, first: TestA TestB"},
		"empty list":        {"", passA, "true", true, "missing or empty"},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command("bash", filepath.Join("..", "..", ".github", "scripts", "check-test-reports.sh"),
				"--tests", writeTestFile(t, "tests.txt", tc.list), writeTestFile(t, "events.json", tc.events), junit)
			cmd.Env = append(cmd.Environ(), "TESTS_PASSED="+tc.testsPassed, "GITHUB_STEP_SUMMARY=/dev/null")
			raw, err := cmd.CombinedOutput()
			out := string(raw)
			if (err != nil) != tc.wantFail {
				t.Fatalf("err = %v, want failure %v:\n%s", err, tc.wantFail, out)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("output lacks %q:\n%s", tc.want, out)
			}
			// The JUnit report named after --tests is still checked.
			if !strings.Contains(out, "junit.xml: 1 test cases, 0 failed") {
				t.Errorf("the JUnit report was not checked:\n%s", out)
			}
		})
	}
}
