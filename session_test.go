package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"
)

// Codex's prompt now flows through stdin via the `-` positional placeholder
// instead of as a multi-KB argv element. These tests assert the new argv
// shape: prompt is pulled OUT of args (returned as stdinPrompt for the caller
// to write through the pipe) and `-` is appended as the last argv element.
func TestBuildCodexInteractiveArgs_PromptOnly(t *testing.T) {
	gotArgs, gotPrompt := buildCodexInteractiveArgs([]string{"implement this"})
	wantArgs := []string{
		"exec",
		"--json",
		"--dangerously-bypass-approvals-and-sandbox",
		"-",
	}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("buildCodexInteractiveArgs() args = %#v, want %#v", gotArgs, wantArgs)
	}
	if gotPrompt != "implement this" {
		t.Fatalf("buildCodexInteractiveArgs() prompt = %q, want %q", gotPrompt, "implement this")
	}
}

func TestBuildCodexInteractiveArgs_StripsDuplicateExecAndAutomationFlags(t *testing.T) {
	gotArgs, gotPrompt := buildCodexInteractiveArgs([]string{
		"exec",
		"--json",
		"--full-auto",
		"--dangerously-bypass-approvals-and-sandbox",
		"implement this",
	})
	wantArgs := []string{
		"exec",
		"--json",
		"--dangerously-bypass-approvals-and-sandbox",
		"-",
	}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("buildCodexInteractiveArgs() args = %#v, want %#v", gotArgs, wantArgs)
	}
	if gotPrompt != "implement this" {
		t.Fatalf("buildCodexInteractiveArgs() prompt = %q, want %q", gotPrompt, "implement this")
	}
}

func TestBuildCodexInteractiveArgs_StripsConflictingSandboxAndApprovalFlags(t *testing.T) {
	gotArgs, gotPrompt := buildCodexInteractiveArgs([]string{
		"exec",
		"--sandbox", "workspace-write",
		"--sandbox=read-only",
		"-s", "danger-full-access",
		"--approval-policy", "never",
		"--approval-policy=on-request",
		"--ask-for-approval", "never",
		"--ask-for-approval=on-request",
		"-a", "never",
		"--model", "gpt-5.4",
		"implement this",
	})
	wantArgs := []string{
		"exec",
		"--json",
		"--dangerously-bypass-approvals-and-sandbox",
		"--model", "gpt-5.4",
		"-",
	}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("buildCodexInteractiveArgs() args = %#v, want %#v", gotArgs, wantArgs)
	}
	if gotPrompt != "implement this" {
		t.Fatalf("buildCodexInteractiveArgs() prompt = %q, want %q", gotPrompt, "implement this")
	}
}

func TestShouldCloseStdinAfterStart(t *testing.T) {
	cases := []struct {
		name        string
		command     string
		stdinPrompt *string
		want        bool
	}{
		// Claude in --input-format stream-json mode reads NDJSON from stdin
		// in a loop. Sessions are interactive — keep stdin open so the
		// orchestrator can SendInput follow-ups (whether or not an initial
		// prompt was queued via args). Closing stdin = claude EOFs and exits
		// in ~3s, which is the prod failure mode we're patching here.
		{name: "claude_with_stdin_prompt_stays_open", command: "claude", stdinPrompt: strPtr("do work"), want: false},
		{name: "claude_without_prompt_stays_open", command: "claude", want: false},
		// Codex is one-shot by design and reads the stdin-piped prompt
		// to EOF. When a prompt was queued at start (delegate path), close stdin
		// right after the write — leaving it open hangs them. When NO prompt was
		// queued (chat-direct opens the session eagerly and delivers the first
		// message later via SendInput), DEFER the close: closing here hands the
		// child an immediate EOF with no prompt and codex v0.140+ exits 1 with
		// "No prompt provided via stdin." SendInput closes the pipe after the
		// first prompt instead (see deferredStdinClose).
		{name: "codex_with_prompt_closes", command: "codex", stdinPrompt: strPtr("do work"), want: true},
		{name: "codex_without_prompt_defers", command: "codex", want: false},
		{name: "antigravity_with_prompt_closes", command: "agy", stdinPrompt: strPtr("do work"), want: true},
		{name: "antigravity_with_explicit_empty_prompt_closes", command: "agy", stdinPrompt: strPtr(""), want: true},
		{name: "antigravity_without_prompt_defers", command: "agy", want: false},
		{name: "powershell_closes", command: "powershell", want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := shouldCloseStdinAfterStart(tc.command, tc.stdinPrompt)
			if got != tc.want {
				t.Fatalf("shouldCloseStdinAfterStart(%q, %v) = %v, want %v",
					tc.command, tc.stdinPrompt, got, tc.want)
			}
		})
	}
}

// Managed-path twin of TestClaudeNativeWriteUserTurnClearsSettledTurn: a
// follow-up delivered through SendInput reopens the utilization debt, so a
// session killed after accepting it — but before its next stdout line clears
// the flag — still takes waitForExit's abnormal-exit probe.
func TestSendInputClearsSettledTurn(t *testing.T) {
	sm := NewSessionManager(nil)
	session := &CLISession{
		ID:            "followup-turn",
		Command:       "claude",
		Status:        "running",
		Stdin:         nopWriteCloser{},
		processExited: make(chan struct{}),
		done:          make(chan struct{}),
		streamDone:    make(chan struct{}),
	}
	session.turnSettled.Store(true)
	sm.mu.Lock()
	sm.sessions[session.ID] = session
	sm.mu.Unlock()

	if err := sm.SendInput(session.ID, "one more thing"); err != nil {
		t.Fatalf("SendInput: %v", err)
	}
	if session.turnSettled.Load() {
		t.Fatal("turnSettled must be cleared when a follow-up turn is accepted, " +
			"otherwise an abnormal exit before the next frame skips the utilization probe")
	}
}

// The feature-folder fence (worktree_busy.go): a pipe session registers the
// directory it runs in before it starts, holds it while it runs, and releases
// it when it ends, or when its process then fails to start; a start inside a
// folder Computer Maintenance is removing is refused, starts nothing and
// registers nothing.
func TestSessionManagerHoldsItsWorkDirInTheFenceWhileItRuns(t *testing.T) {
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("integration test only runs on win/linux/darwin")
	}
	testExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	binDir := t.TempDir()
	name := "shim"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	copyAndWarmTestBinary(t, testExe, filepath.Join(binDir, name))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// A CLI that runs until it is ended.
	t.Setenv(mockCLIEnvVar, "stdin-deaf-hang")

	before := liveWorkDirKeys()
	sm := NewSessionManager(nil)
	id := fmt.Sprintf("fence-session-%d", time.Now().UnixNano())
	if err := sm.StartSession(id, "shim", nil, binDir, "ws", "uid", 30000, false, func(resultMsg) {}); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	assertLiveWorkDir(t, id, binDir)
	if err := sm.EndSession(id); err != nil {
		t.Fatalf("EndSession: %v", err)
	}
	waitLiveWorkDirReleased(t, id)
	assertNoNewLiveWorkDirs(t, before)

	fenced := t.TempDir()
	fenceDirForTest(t, fenced)
	refused := id + "-fenced"
	assertFenceRefusal(t, sm.StartSession(refused, "shim", nil, fenced, "ws", "uid", 30000, false, func(resultMsg) {}))
	if sm.GetSession(refused) != nil {
		t.Fatal("a refused start left a session")
	}
	assertNoNewLiveWorkDirs(t, before)

	// Admitted, registered, and then its CLI cannot run.
	installUnlaunchableCLI(t, "shim")
	unlaunchable := id + "-unlaunchable"
	assertLaunchFailed(t, sm.StartSession(unlaunchable, "shim", nil, binDir, "ws", "uid", 30000, false, func(resultMsg) {}))
	if sm.GetSession(unlaunchable) != nil {
		t.Fatal("a start whose process never ran left a session")
	}
	assertNoNewLiveWorkDirs(t, before)
}
