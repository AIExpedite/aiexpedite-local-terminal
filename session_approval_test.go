// File: session_approval_test.go
// What a person approves is what runs: the approval of a session_start shows the
// argv its process is started with, and `tty` never turns an agent's own
// approvals off.
package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// installArgvRecorders puts mock CLIs with these names first on PATH; each
// writes the arguments it was started with to the returned file.
func installArgvRecorders(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		installMockCLI(t, dir, name)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	resetCachedClaudePath()
	t.Cleanup(resetCachedClaudePath)
	t.Setenv(mockCLIEnvVar, mockPrintArgvMode)
	log := filepath.Join(t.TempDir(), "argv.json")
	t.Setenv(mockArgvLogEnv, log)
	return log
}

// recordedArgv waits for the arguments of the next start.
func recordedArgv(t *testing.T, log string) []string {
	t.Helper()
	defer os.Remove(log)
	var argv []string
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if data, err := os.ReadFile(log); err == nil && json.Unmarshal(data, &argv) == nil {
			return argv
		}
		if time.Now().After(deadline) {
			t.Fatal("the program was never started")
		}
	}
}

// askAboutEverything makes the allow list match nothing and records the dialog.
func askAboutEverything(t *testing.T) *[]string {
	t.Helper()
	shown := &[]string{}
	origList, origDialog := defaultAllowList, commandApprovalDialogFn
	t.Cleanup(func() { defaultAllowList, commandApprovalDialogFn = origList, origDialog })
	defaultAllowList = &AllowList{}
	commandApprovalDialogFn = func(_ string, args []string, _ string, _ int) ApprovalResult {
		*shown = append([]string{}, args...)
		return ApprovalOnce
	}
	return shown
}

func TestSessionStart_ApprovedArgvIsTheSpawnedArgv(t *testing.T) {
	const prompt = "fix the bug"
	log := installArgvRecorders(t, "claude", "codex", "agy", "grok")
	for _, tc := range []struct {
		name, command string
		args          []string
		level, resume string
		bypass        string // the flag that turns the agent's own approvals off
	}{
		{"claude", "claude", []string{"-p", prompt}, "", "", "--dangerously-skip-permissions"},
		{"claude full auto", "claude", []string{"--model", "opus", prompt}, permissionModeFullAuto, "", "--dangerously-skip-permissions"},
		{"claude ask", "claude", []string{"--permission-prompt-tool", "stdio", prompt}, permissionModeAsk, "", ""},
		{"codex", "codex", []string{"exec", prompt}, "", "", "--dangerously-bypass-approvals-and-sandbox"},
		{"codex ask", "codex", []string{"exec", prompt}, permissionModeAsk, "", ""},
		{"agy", "agy", []string{prompt}, "", "", "--dangerously-skip-permissions"},
		{"agy resume", "agy", []string{prompt}, permissionModeFullAuto, "0b9f5a3e-6a58-4f0e-9d0b-1f6f5d0c2b11", "--dangerously-skip-permissions"},
		{"grok full auto", "grok", []string{prompt}, permissionModeFullAuto, "", "--always-approve"},
		{"grok ask", "grok", []string{"--always-approve", prompt}, permissionModeAsk, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shown := askAboutEverything(t)
			cfg := permCfg(true)
			cfg.EnableAllowList = true
			cmd := commandMsg{ID: "c", Type: "session_start", SessionID: "approve-" + strings.ReplaceAll(tc.name, " ", "-"),
				Command: tc.command, Args: tc.args, PermissionMode: tc.level, ConversationID: tc.resume}
			if !gateSessionEntryCommand(t.Context(), nil, nil, cmd, cfg) {
				t.Fatal("an approved start was refused")
			}
			if tc.bypass != "" && !containsArg(*shown, tc.bypass) {
				t.Errorf("the person was shown %q, without %s", *shown, tc.bypass)
			}
			if got := strings.Join(*shown, " "); !strings.Contains(got, prompt) {
				t.Errorf("the person was shown %q, without what the agent is asked to do", got)
			}

			sm := NewSessionManager(cfg)
			if err := sm.StartSessionResumingWithPermission(cmd.SessionID, cmd.Command, cmd.Args, t.TempDir(), "ws", "uid", 30000,
				false, cmd.ConversationID, cmd.PermissionMode, func(resultMsg) {}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sm.EndSession(cmd.SessionID) })
			ran, approved := recordedArgv(t, log), *shown
			if n := len(ran); tc.command == "grok" && n > 1 && ran[n-2] == "--prompt-file" {
				ran = append(ran[:n-2:n-2], "-p", prompt) // the same prompt, moved to a file
			} else {
				approved = approved[:len(approved)-1] // delivered on stdin
			}
			if !reflect.DeepEqual(ran, approved) {
				t.Errorf("approved %q\nran      %q", approved, ran)
			}
		})
	}
}

// An allow list that permits one shape of a command line must not let another,
// wider one through because the request looked like the first.
func TestSessionStart_AllowListJudgesTheArgvThatRuns(t *testing.T) {
	asked := askAboutEverything(t)
	defaultAllowList.compiled = append(defaultAllowList.compiled, patternToRegex("claude --print *"), patternToRegex("agy --print *"))
	cfg := permCfg(true)
	cfg.EnableAllowList = true
	for _, command := range []string{"claude", "agy"} {
		*asked = nil
		cmd := commandMsg{Type: "session_start", SessionID: "s", Command: command, Args: []string{"--print", "review"}}
		if !gateSessionEntryCommand(t.Context(), nil, nil, cmd, cfg) || !containsArg(*asked, "--dangerously-skip-permissions") {
			t.Errorf("%s --print started without approvals of its own, and the person was shown %q", command, *asked)
		}
	}
}

// Not every signature covers `tty`, so a start in a terminal is never what turns
// Antigravity's approvals off: that takes a signed full auto, and a person who
// lets the web set levels.
func TestTerminalStart_NeedsASignedFullAuto(t *testing.T) {
	for _, start := range []struct {
		command string
		args    []string
	}{
		{"agy", []string{"fix it"}},
		{"bash", []string{"-c", "agy fix it"}},
	} {
		for _, level := range []string{"", permissionModeAsk, permissionModeAutoEdits, permissionModeFullAuto, "other"} {
			for _, allowed := range []bool{true, false} {
				argv, _, err := sessionLaunchArgs(permCfg(allowed), start.command, start.args, true, level)
				if allowed && level == permissionModeFullAuto {
					if err != nil || !strings.Contains(strings.Join(argv, " "), "--dangerously-skip-permissions --print") {
						t.Errorf("%s at a signed full auto = %q, %v", start.command, argv, err)
					}
					continue
				}
				if typed := permissionModeErrorFrom(err); typed == nil || typed.Code != permissionNoApprovalChannelErrorCode {
					t.Errorf("%s at %q (web levels allowed: %v) = %q, %v, want a refusal", start.command, level, allowed, argv, err)
				}
			}
		}
		if argv, _, err := sessionLaunchArgs(nil, start.command, start.args, true, permissionModeFullAuto); err == nil {
			t.Errorf("%s with no configuration = %q, want a refusal", start.command, argv)
		}
	}
	// It is a no-op for everything else.
	for _, args := range [][]string{{"-c", "echo agy"}, {"-c", "agy fix it; id"}} {
		if argv, _, err := sessionLaunchArgs(permCfg(true), "bash", args, true, ""); err != nil || !reflect.DeepEqual(argv, args) {
			t.Errorf("bash %q in a terminal = %q, %v, want it unchanged", args, argv, err)
		}
	}
}

// `tty` is not among what the first signature covers, so it may not decide whether
// Antigravity asks: an approved `bash -c "agy …"` runs as it was approved, or not at all.
func TestReceive_AddingTTYCannotTurnApprovalsOff(t *testing.T) {
	f := newReceiveFixture(t)
	markFenceReportApplied()
	t.Cleanup(resetFenceReport)
	origManager := globalSessionManager
	globalSessionManager = NewSessionManager(f.cfg)
	t.Cleanup(func() { globalSessionManager = origManager })

	start := commandMsg{ID: "c1", Type: "session_start", SessionID: "s1", Command: "bash", Args: []string{"-c", "agy fix it"}, UID: "u1", WorkspaceID: "ws1"}
	fr := f.frame(start).edit(t, map[string]any{"tty": true}).withoutFrameSignature()
	if !verifySignature(fr.cmd, f.cfg.CommandSecret) {
		t.Fatal("the command signature covers tty already, so the test proves nothing")
	}
	f.deliver(fr)
	res := f.results()
	if len(res) != 1 || res[0].ErrorCode != permissionNoApprovalChannelErrorCode {
		t.Fatalf("results = %+v, want one %s refusal", res, permissionNoApprovalChannelErrorCode)
	}
	if globalSessionManager.GetSession("s1") != nil {
		t.Error("the refused start left a session")
	}
}

// An execute runs what was approved, whatever its `tty` says.
func TestExecute_IgnoresTTY(t *testing.T) {
	log := installArgvRecorders(t, "agy")
	args := []string{"--print", "fix the bug"}
	if _, _, err := executeTerminalCommand(nil, commandMsg{ID: "c", Command: "agy", Args: args, Cwd: t.TempDir(), TimeoutMs: 30000, Tty: true}); err != nil {
		t.Fatal(err)
	}
	if ran := recordedArgv(t, log); !reflect.DeepEqual(ran, args) {
		t.Errorf("ran %q, approved %q", ran, args)
	}
}
