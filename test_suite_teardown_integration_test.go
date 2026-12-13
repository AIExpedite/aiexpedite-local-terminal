package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The regression test for the hang this teardown exists to end: a suite that
// passes every test, then never exits, or exits while a descendant still holds
// its output so `go test` fails it with "*** Test I/O incomplete" and no test
// name. The test binary runs ITSELF as a sub-suite whose only test leaves a
// lingering child holding the sub-suite's stdout and stderr, and the parent
// asserts that the real TestMain ends the child, exits, and closes its output
// within bounds.

const (
	mockTeardownFixtureHolderMode = "teardown-fixture-holder"

	teardownFixtureEnv      = "AIX_TEST_TEARDOWN_FIXTURE"
	teardownFixtureStuckEnv = "AIX_TEST_TEARDOWN_FIXTURE_STUCK"
	teardownHolderFileEnv   = "AIX_TEST_TEARDOWN_HOLDER_FILE"
	teardownLinkTargetEnv   = "AIX_TEST_TEARDOWN_LINK_TARGET"
)

// teardownHolderIdentity is what the fixture hands the parent, through a file
// in the PARENT's temp folder, outside the sub-suite's sandbox.
type teardownHolderIdentity struct {
	PID       int    `json:"pid"`
	StartTime string `json:"startTime"`
	// Sandbox is the sub-suite's sandbox, so the parent can assert it never
	// reaches the output.
	Sandbox string `json:"sandbox"`
	// Linked: the fixture made a junction/symlink in its sandbox pointing at
	// the parent's sentinel folder.
	Linked bool `json:"linked"`
}

// TestSuiteTeardownFixture is the sub-suite's only test. It does nothing in an
// ordinary run.
func TestSuiteTeardownFixture(t *testing.T) {
	if os.Getenv(teardownFixtureEnv) != "1" {
		t.Skip("runs only as the sub-suite of TestSuiteTeardown_SubSuite*")
	}
	holderFile := os.Getenv(teardownHolderFileEnv)
	if holderFile == "" || testSandboxDir == "" {
		t.Fatal("fixture needs its holder file and its own sandbox")
	}
	if os.Getenv(teardownFixtureStuckEnv) == "1" {
		// Every end sticks, on every OS, and the sweep gives up in 2 s: the
		// holder survives teardown, which must then fail by name.
		sweepEndRecordedProcess = func(ledgerProcess, time.Duration) processProbeResult { select {} }
		suiteTeardownBudgets.sweepChildren = 2 * time.Second
	}

	// The audit log stays open in the sandbox's config dir from its first
	// event to teardown: Windows refuses to delete a held file, so teardown
	// must close it before it removes the sandbox.
	LogSecurityEvent(SecEvtPathTraversal, "teardown fixture audit event")

	// Real-home isolation: a link in the sandbox to a folder the parent owns.
	// The sandbox removal must unlink it, never descend it.
	linked := false
	if target := os.Getenv(teardownLinkTargetEnv); target != "" {
		linked = makeTestDirLink(filepath.Join(testSandboxDir, "link-to-outside"), target)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	holder := exec.Command(exe)
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, testOwnerEnv+"=") {
			env = append(env, kv)
		}
	}
	holder.Env = setEnvVar(env, mockCLIEnvVar, mockTeardownFixtureHolderMode)
	// The exact hazard: a descendant holding this binary's own output.
	holder.Stdout = os.Stdout
	holder.Stderr = os.Stderr
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	pid := holder.Process.Pid
	ledgerPath := filepath.Join(testChildLedgerDir(), fmt.Sprintf("%d.json", pid))
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ledgerPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("holder never recorded itself in the child ledger")
		}
		time.Sleep(50 * time.Millisecond)
	}
	tok, err := processStartToken(pid)
	if err != nil || tok == "" {
		t.Fatalf("holder start token: %v", err)
	}
	data, _ := json.Marshal(teardownHolderIdentity{PID: pid, StartTime: tok, Sandbox: testSandboxDir, Linked: linked})
	if err := os.WriteFile(holderFile, data, 0o600); err != nil {
		t.Fatal(err)
	}
	// Returns WITHOUT ending the holder and without ownTestChildren: the
	// record is unowned, so only the suite teardown can end it.
}

type teardownSubSuiteRun struct {
	output   string
	exitCode int
	holder   teardownHolderIdentity
	sentinel string
	// tempDir is the sub-suite's own TEMP/TMP/TMPDIR, where it makes its
	// sandbox.
	tempDir string
}

// runTeardownSubSuite runs the fixture sub-suite and returns once it has
// exited and its output has closed, failing the test if either takes too long.
func runTeardownSubSuite(t *testing.T, stuck bool) teardownSubSuiteRun {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	parentDir := t.TempDir()
	holderFile := filepath.Join(parentDir, "holder.json")
	linkTarget := filepath.Join(parentDir, "outside")
	if err := os.MkdirAll(linkTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(linkTarget, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Its own TEMP, kept short: t.TempDir's folder carries the test's long
	// name, and the sub-suite nests its sandbox and its tests' folders under
	// this one. Removed link-safely: the fixture links out of its sandbox.
	subTemp, err := os.MkdirTemp("", "sst-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = removeSandboxTree(subTemp) })

	// The sub-suite builds its own sandbox and ledger: none of the parent's
	// ledger variables, no mock mode, no owner.
	var env []string
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		switch key {
		case mockCLIEnvVar, testSuitePIDEnv, testSuiteStartEnv, testChildDirEnv, testOwnerEnv,
			teardownFixtureStuckEnv, testShardListEnv, "AIX_TEST_MOCK_MAX_LIFETIME":
			continue
		}
		env = append(env, kv)
	}
	env = setEnvVar(env, teardownFixtureEnv, "1")
	env = setEnvVar(env, teardownHolderFileEnv, holderFile)
	env = setEnvVar(env, teardownLinkTargetEnv, linkTarget)
	for _, key := range []string{"TEMP", "TMP", "TMPDIR"} {
		env = setEnvVar(env, key, subTemp)
	}
	if stuck {
		env = setEnvVar(env, teardownFixtureStuckEnv, "1")
	}

	cmd := exec.Command(exe, "-test.run=^TestSuiteTeardownFixture$", "-test.timeout=3m")
	cmd.Env = env
	// One pipe the parent reads itself, so it can tell "the binary exited"
	// from "its output closed": the gap between them is go test's
	// "Test I/O incomplete".
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		t.Fatal(err)
	}
	_ = pw.Close()
	outCh := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(pr)
		outCh <- string(b)
	}()
	// Whatever the outcome, the holder never outlives this test: the parent
	// suite's own ledger never saw it.
	t.Cleanup(func() {
		if h, err := readTeardownHolder(holderFile); err == nil {
			_ = endRecordedProcess(ledgerProcess{PID: h.PID, StartTime: h.StartTime}, 5*time.Second)
		}
		_ = pr.Close()
	})

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-waitCh:
	case <-time.After(60 * time.Second):
		_ = cmd.Process.Kill()
		<-waitCh
		t.Fatal("sub-suite did not exit within 60s: its teardown is unbounded")
	}
	var output string
	select {
	case output = <-outCh:
	case <-time.After(10 * time.Second):
		t.Fatal("sub-suite exited but its output stayed open for 10s: a descendant still holds it (go test's \"Test I/O incomplete\")")
	}

	code := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) {
			t.Fatalf("sub-suite wait: %v\n%s", waitErr, output)
		}
		code = exitErr.ExitCode()
	}
	holder, err := readTeardownHolder(holderFile)
	if err != nil {
		t.Fatalf("fixture never reached the hazard (holder file: %v); output:\n%s", err, output)
	}
	return teardownSubSuiteRun{output: output, exitCode: code, holder: holder, sentinel: sentinel, tempDir: subTemp}
}

// makeTestDirLink links link to the directory target the way each OS allows
// without elevation: a junction on Windows, a symlink elsewhere. It reports
// whether the link was made.
func makeTestDirLink(link, target string) bool {
	if runtime.GOOS == "windows" {
		return exec.Command("cmd", "/c", "mklink", "/J", link, target).Run() == nil
	}
	return os.Symlink(target, link) == nil
}

func readTeardownHolder(path string) (teardownHolderIdentity, error) {
	var h teardownHolderIdentity
	raw, err := os.ReadFile(path)
	if err != nil {
		return h, err
	}
	if err := json.Unmarshal(raw, &h); err != nil {
		return h, err
	}
	if h.PID <= 0 || h.StartTime == "" {
		return h, errors.New("holder file has no identity")
	}
	return h, nil
}

// teardownSummaryLine returns the sub-suite's "suite teardown:" line.
func teardownSummaryLine(t *testing.T, output string) string {
	t.Helper()
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "suite teardown:") {
			return strings.TrimSpace(line)
		}
	}
	t.Fatalf("no \"suite teardown:\" line in sub-suite output:\n%s", output)
	return ""
}

func assertTeardownOutputRedacted(t *testing.T, run teardownSubSuiteRun) {
	t.Helper()
	for _, forbidden := range []string{run.holder.Sandbox, testSandboxDir, realHomeAtStartup} {
		if forbidden != "" && strings.Contains(run.output, forbidden) {
			t.Errorf("sub-suite output leaked a private path; output:\n%s", strings.ReplaceAll(run.output, forbidden, "<LEAKED>"))
		}
	}
}

func TestSuiteTeardown_SubSuiteExitsWithLingeringChild(t *testing.T) {
	run := runTeardownSubSuite(t, false)
	if run.exitCode != 0 {
		t.Fatalf("sub-suite exit = %d, want 0; output:\n%s", run.exitCode, run.output)
	}
	summary := teardownSummaryLine(t, run.output)
	if !strings.Contains(summary, "ended=1") || !strings.Contains(summary, "survivors=0") || !strings.HasSuffix(summary, "exit=0") {
		t.Fatalf("summary = %q, want ended=1 survivors=0 exit=0", summary)
	}
	if !strings.Contains(summary, "remove-sandbox=") || strings.Contains(summary, "remove-sandbox=skipped") {
		t.Fatalf("summary = %q, want remove-sandbox with a duration", summary)
	}
	assertTeardownOutputRedacted(t, run)
	if got := probeRecordedProcess(ledgerProcess{PID: run.holder.PID, StartTime: run.holder.StartTime}); got != processGone {
		t.Fatalf("holder probe after exit = %v, want processGone", got)
	}
	if _, err := os.Stat(run.holder.Sandbox); !os.IsNotExist(err) {
		t.Errorf("sub-suite sandbox still present after teardown (stat err=%v)", err)
	}
	if !run.holder.Linked {
		t.Log("could not create a junction/symlink without elevation; link-safety assertion skipped")
		return
	}
	if _, err := os.Stat(run.sentinel); err != nil {
		t.Fatalf("remove-sandbox followed a link out of the sandbox: sentinel gone (%v)", err)
	}
}

// The cleanup leak: security.log, opened by the fixture's audit event, stayed
// open through teardown, so on Windows remove-sandbox failed and every run
// left its sandbox in its temp folder while the suite still exited 0.
func TestSuiteTeardown_SubSuiteRemovesItsSandboxAfterAnAuditEvent(t *testing.T) {
	run := runTeardownSubSuite(t, false)
	if run.exitCode != 0 {
		t.Fatalf("sub-suite exit = %d, want 0; output:\n%s", run.exitCode, run.output)
	}
	summary := teardownSummaryLine(t, run.output)
	if !strings.Contains(summary, "remove-sandbox=") || strings.Contains(summary, "remove-sandbox=skipped") ||
		strings.Contains(summary, "remove-sandbox-failures") {
		t.Fatalf("summary = %q, want remove-sandbox with a duration and no failures", summary)
	}
	assertTeardownOutputRedacted(t, run)
	// The sandbox is resolved through links when it is made; resolve the
	// TEMP it was made in the same way before comparing.
	resolvedTemp := run.tempDir
	if r, err := filepath.EvalSymlinks(run.tempDir); err == nil {
		resolvedTemp = r
	}
	if filepath.Dir(run.holder.Sandbox) != resolvedTemp {
		t.Fatal("sub-suite made its sandbox outside the TEMP it was given")
	}
	if _, err := os.Stat(run.holder.Sandbox); !os.IsNotExist(err) {
		t.Fatalf("sub-suite sandbox still present after teardown (stat err=%v)", err)
	}
	left, err := filepath.Glob(filepath.Join(run.tempDir, "aix-agent-test-home-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) > 0 {
		t.Fatalf("sub-suite left %d sandbox folder(s) in its TEMP after teardown", len(left))
	}
}

func TestSuiteTeardown_SubSuiteSurvivorFailsNamed(t *testing.T) {
	run := runTeardownSubSuite(t, true)
	if run.exitCode != 1 {
		t.Fatalf("sub-suite exit = %d, want 1 (a surviving child fails the suite); output:\n%s", run.exitCode, run.output)
	}
	summary := teardownSummaryLine(t, run.output)
	for _, want := range []string{"survivors=1", "remove-sandbox=skipped", "exit=1"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary = %q, missing %q", summary, want)
		}
	}
	if !strings.Contains(run.output, "suite watchdog: phase=verify-children") ||
		!strings.Contains(run.output, "mode="+mockTeardownFixtureHolderMode) {
		t.Errorf("survivor report does not name the holder; output:\n%s", run.output)
	}
	if strings.Contains(run.output, "--- FAIL") {
		t.Errorf("the fixture test itself must pass; the failure belongs to teardown:\n%s", run.output)
	}
	assertTeardownOutputRedacted(t, run)
	// The suite-lifetime backstop ends the holder once the sub-suite is gone.
	holder := ledgerProcess{PID: run.holder.PID, StartTime: run.holder.StartTime}
	deadline := time.Now().Add(5 * time.Second)
	for probeRecordedProcess(holder) != processGone {
		if time.Now().After(deadline) {
			t.Fatal("holder outlived the sub-suite by 5s: blockUntilReleased did not release it")
		}
		time.Sleep(100 * time.Millisecond)
	}
	// The skipped removal leaves the sub-suite's sandbox behind; it is the
	// parent's to clear, link-safely.
	if run.holder.Sandbox != "" {
		_, _ = removeSandboxTree(run.holder.Sandbox)
	}
	if _, err := os.Stat(run.sentinel); err != nil {
		t.Fatalf("sentinel outside the sandbox is gone (%v)", err)
	}
}
