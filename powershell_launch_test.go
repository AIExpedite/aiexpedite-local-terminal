// File: powershell_launch_test.go
// Cross-platform unit tests for powershell_launch.go: .cmd/.bat shim selection
// through the lookPathFn seam, routing in runLocalCommandWindows, and the
// exit-capture script's contract.
// The Windows host behavior is covered in powershell_windows_test.go.
package main

import (
	"os/exec"
	"strings"
	"testing"
	"time"
)

// stubLookPath points lookPathFn at a fixed name -> path table for one test.
func stubLookPath(t *testing.T, table map[string]string) {
	t.Helper()
	orig := lookPathFn
	t.Cleanup(func() { lookPathFn = orig })
	lookPathFn = func(name string) (string, error) {
		if p, ok := table[name]; ok {
			return p, nil
		}
		return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
}

func TestIsBatchFile(t *testing.T) {
	for file, want := range map[string]bool{
		`C:\Program Files\nodejs\npm.cmd`: true,
		`C:\tools\UP.BAT`:                 true,
		`C:\tools\grok.exe`:               false,
		`C:\tools\bare`:                   false,
		`C:\node.cmd\bare`:                false, // the extension is a folder's
		"/usr/bin/x.cmd/bare":             false,
		"":                                false,
	} {
		if got := isBatchFile(file); got != want {
			t.Errorf("isBatchFile(%q) = %v, want %v", file, got, want)
		}
	}
}

// fallbackLaunch is one call of the one-shot PowerShell transport.
type fallbackLaunch struct{ line, effective string }

// withSpiedFallback replaces runLocalCommandFallbackFn and records what it was
// handed.
func withSpiedFallback(t *testing.T) *[]fallbackLaunch {
	t.Helper()
	orig := runLocalCommandFallbackFn
	t.Cleanup(func() { runLocalCommandFallbackFn = orig })
	var launches []fallbackLaunch
	runLocalCommandFallbackFn = func(cmdLine, effective, workDir string, timeout time.Duration, onStart func(pid int), scope cwdScope) (string, error) {
		launches = append(launches, fallbackLaunch{cmdLine, effective})
		return "fallback-stub", nil
	}
	return &launches
}

// The transport is told the plain command as well: it cannot recognise a test
// runner, and give it CI=1, from the PowerShell source that starts it.
func TestRunLocalCommandWindows_TestRunnerTakesTheOneShotHost(t *testing.T) {
	stubLookPath(t, map[string]string{"pytest": `C:\Python\Scripts\pytest.exe`})
	launches := withSpiedFallback(t)

	out, err := runLocalCommandWindows("pytest", []string{"-k", "a; calc"}, "", 5*time.Second, cwdScope{})
	if err != nil || out != "fallback-stub" {
		t.Fatalf("expected the test-runner branch (fallback stub), got out=%q err=%v", out, err)
	}
	want := fallbackLaunch{line: `$__aix_args2 = @('a; calc'); & 'pytest' -k @__aix_args2`, effective: "pytest -k a; calc"}
	if len(*launches) != 1 || (*launches)[0] != want {
		t.Fatalf("launches = %q, want %q", *launches, want)
	}
}

func TestRunLocalCommandWindows_CLIAgentTakesADedicatedProcess(t *testing.T) {
	stubLookPath(t, map[string]string{})
	launches := withSpiedFallback(t)
	// Neither is installed here, whatever the computer running the test has.
	claudePathMu.Lock()
	claudePathCached, claudePathKnown = "claude", true
	claudePathMu.Unlock()
	t.Cleanup(resetCachedClaudePath)

	for _, cli := range []string{"claude", "codex"} {
		if _, err := runLocalCommandWindows(cli, []string{"--version"}, "", 5*time.Second, cwdScope{}); err != nil {
			t.Fatalf("%s: unexpected error %v", cli, err)
		}
	}
	if len(*launches) != 2 {
		t.Fatalf("expected two dedicated-process launches, got %q", *launches)
	}
	claude, codex := (*launches)[0], (*launches)[1]
	if want := (fallbackLaunch{`$__aix_args1 = @('--version'); & 'claude' @__aix_args1`, "claude --version"}); claude != want {
		t.Errorf("claude = %q, want %q", claude, want)
	}
	if want := (fallbackLaunch{`$__aix_args1 = @('--version'); & 'codex' @__aix_args1`, "codex --version"}); codex != want {
		t.Errorf("codex = %q, want %q", codex, want)
	}
}

func TestPsExitCaptureScript_Contract(t *testing.T) {
	// Exactly these two error ids mean "PowerShell never started the program".
	for _, id := range []string{"'CommandNotFoundException'", "'UnauthorizedAccess'"} {
		if !strings.Contains(psExitCaptureScript, id) {
			t.Errorf("psExitCaptureScript must match %s exactly; got %q", id, psExitCaptureScript)
		}
	}
	// Exact match via -contains, never a prefix/-like match: a cmdlet's own
	// error id carries a suffix and must not promote.
	if !strings.Contains(psExitCaptureScript, "-contains $Error[0].FullyQualifiedErrorId") {
		t.Errorf("promotion must compare the error id exactly; got %q", psExitCaptureScript)
	}
	// The exit code is read first, before anything else can touch it.
	if !strings.HasPrefix(psExitCaptureScript, "$__aix_exit = $LASTEXITCODE;") {
		t.Errorf("psExitCaptureScript must start by reading $LASTEXITCODE; got %q", psExitCaptureScript)
	}
	// Promotion only when the command failed and no native code was recorded.
	if !strings.Contains(psExitCaptureScript, "-not $__aix_ok -and ($null -eq $__aix_exit -or $__aix_exit -eq 0)") {
		t.Errorf("promotion must require a failed status and no native exit code; got %q", psExitCaptureScript)
	}
	if strings.Contains(psExitCaptureScript, "\n") {
		t.Errorf("psExitCaptureScript must be one line (the persistent host reads -Command - from stdin); got %q", psExitCaptureScript)
	}
	if psStatusCaptureStatement != "$global:__aix_ok = $?" {
		t.Errorf("psStatusCaptureStatement changed: %q", psStatusCaptureStatement)
	}
	for _, stmt := range []string{"$LASTEXITCODE = 0", "$Error.Clear()", "$global:__aix_ok = $true"} {
		if !strings.Contains(psResetScript, stmt) {
			t.Errorf("psResetScript must contain %q; got %q", stmt, psResetScript)
		}
	}
}

func TestPsHostArgs_ProcessScopedBypassThenTransport(t *testing.T) {
	got := strings.Join(psHostArgs("-Command", "npm --version"), " ")
	want := "-NoProfile -NonInteractive -ExecutionPolicy Bypass -OutputFormat Text -Command npm --version"
	if got != want {
		t.Fatalf("psHostArgs = %q, want %q", got, want)
	}
	// Each call returns a fresh slice: appending to one must never leak into
	// psHostPolicyArgs or a later call.
	a := psHostArgs("-File", "a.ps1")
	_ = append(a[:len(a)-1], "b.ps1")
	if strings.Join(psHostPolicyArgs, " ") != "-ExecutionPolicy Bypass" {
		t.Fatalf("psHostPolicyArgs mutated: %q", psHostPolicyArgs)
	}
	if b := psHostArgs("-File", "c.ps1"); b[len(b)-1] != "c.ps1" {
		t.Fatalf("psHostArgs shared backing array: %q", b)
	}
}

func TestPsWrapUserCommand_Contract(t *testing.T) {
	const cmd = "git clone -- a b"
	w := psWrapUserCommand(cmd)
	if strings.ContainsAny(w, "\r\n") {
		t.Errorf("wrapper must be one line (the persistent host reads -Command - from stdin); got %q", w)
	}
	// Continue first, then the command, then the status capture as the very
	// next statement, all inside the block: $? after `& { }` is always true.
	want := "& { $ErrorActionPreference = 'Continue'; " + cmd + "; " + psStatusCaptureStatement + " }"
	if w != want {
		t.Errorf("wrapper changed:\n got %q\nwant %q", w, want)
	}
	// Never redirect the command's error stream inside PowerShell: in 5.1 a
	// redirected native stderr line under the command's own Stop is
	// terminating and silently skips the rest of the command. drainStderr
	// reads the host's stderr instead.
	if strings.Contains(w, ">&1") {
		t.Errorf("wrapper must not redirect the error stream; got %q", w)
	}
}
