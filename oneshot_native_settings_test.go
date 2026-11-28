package main

// Tests for the one-shot kinds' effort change (session_effort_settings.go):
// only the stored effort flag changes, the model flag stays, a running turn
// keeps its argv, and the next turn's argv — and its completion frame's
// launchEffort — carry the new level. Plus the settings command's dispatch.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLaunchArgsWithEffort_ReplacesOnlyTheEffortInEachKindsSpelling(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sel     func([]string) []string
		flag    string
		current []string
		args    []string
		want    []string
	}{
		{"opencode", openCodeNativeLaunchArgs, openCodeNativeEffortFlag,
			[]string{"--model", "opencode/big-pickle", "--variant", "high"},
			[]string{"--variant", "low"},
			[]string{"--model", "opencode/big-pickle", "--variant", "low"}},
		{"muse code", museCodeNativeLaunchArgs, museCodeNativeSpec.EffortFlag,
			[]string{"--model", "muse-spark-1.3", "--reasoning-effort", "high"},
			[]string{"--reasoning-effort", "medium"},
			[]string{"--model", "muse-spark-1.3", "--reasoning-effort", "medium"}},
		{"antigravity", antigravityNativeLaunchArgs, antigravityNativeEffortFlag,
			[]string{"--model", "gemini-3-pro", "--effort", "medium"},
			[]string{"--effort", "high"},
			[]string{"--model", "gemini-3-pro", "--effort", "high"}},
		{"no effort before: added after the model", openCodeNativeLaunchArgs, openCodeNativeEffortFlag,
			[]string{"--model", "opencode/big-pickle"},
			[]string{"--variant", "max"},
			[]string{"--model", "opencode/big-pickle", "--variant", "max"}},
		{"no flags at all", antigravityNativeLaunchArgs, antigravityNativeEffortFlag,
			nil,
			[]string{"--effort", "low"},
			[]string{"--effort", "low"}},
	} {
		got, level, err := launchArgsWithEffort(tc.current, tc.args, tc.sel, tc.flag)
		if err != nil || !slices.Equal(got, tc.want) || level != tc.args[1] {
			t.Fatalf("%s: got %q %q %v, want %q", tc.name, got, level, err, tc.want)
		}
	}
}

func TestLaunchArgsWithEffort_RefusesAnythingButTheKindsEffortFlag(t *testing.T) {
	current := []string{"--model", "opencode/big-pickle", "--variant", "high"}
	for _, tc := range []struct {
		args []string
		code string
	}{
		{[]string{"--model", "evil/model"}, effortChangeErrInvalidInput},
		{[]string{"--effort", "low"}, effortChangeErrInvalidInput},
		{[]string{"--variant"}, effortChangeErrInvalidInput},
		{[]string{"--variant", "low", "--model", "x"}, effortChangeErrInvalidInput},
		{[]string{"--variant", "Low"}, effortChangeErrUnsupportedLevel},
		{[]string{"--variant", "-x"}, effortChangeErrUnsupportedLevel},
		{[]string{"--variant", "low high"}, effortChangeErrUnsupportedLevel},
		{nil, effortChangeErrInvalidInput},
	} {
		_, _, err := launchArgsWithEffort(current, tc.args, openCodeNativeLaunchArgs, openCodeNativeEffortFlag)
		if effortCode(err) != tc.code {
			t.Fatalf("%q: err = %v, want %s", tc.args, err, tc.code)
		}
	}
}

func TestSetLaunchEffort_StagesForTheNextTurnOnly(t *testing.T) {
	m := NewAntigravityNativeManager(nil)
	launch := []string{"--model", "gemini-3-pro", "--effort", "medium"}
	s := &AntigravityNativeSession{ID: "agy", status: "idle", LaunchArgs: launch}
	m.sessions["agy"] = s

	// A turn is running: the change must not touch its argv.
	if !s.beginTurn() {
		t.Fatal("beginTurn")
	}
	level, err := m.SetLaunchEffort("agy", []string{"--effort", "high"})
	if err != nil || level != "high" {
		t.Fatalf("SetLaunchEffort = %q, %v", level, err)
	}
	if !slices.Equal(s.LaunchArgs, launch) {
		t.Fatalf("the running turn's flags changed to %q", s.LaunchArgs)
	}
	// A second change before the next turn builds on the staged one.
	if _, err := m.SetLaunchEffort("agy", []string{"--effort", "low"}); err != nil {
		t.Fatal(err)
	}
	s.setStatus("idle")
	if !s.beginTurn() {
		t.Fatal("beginTurn")
	}
	if want := []string{"--model", "gemini-3-pro", "--effort", "low"}; !slices.Equal(s.LaunchArgs, want) {
		t.Fatalf("the next turn's flags = %q, want %q", s.LaunchArgs, want)
	}
	if s.nextLaunchArgs != nil {
		t.Fatal("the staged change must be consumed by the turn that runs it")
	}

	s.setStatus("ended")
	if _, err := m.SetLaunchEffort("agy", []string{"--effort", "high"}); effortCode(err) != effortChangeErrSessionNotFound {
		t.Fatalf("ended session: err = %v, want session_not_found", err)
	}
	if _, err := m.SetLaunchEffort("gone", []string{"--effort", "high"}); effortCode(err) != effortChangeErrSessionNotFound {
		t.Fatalf("unknown session: err = %v, want session_not_found", err)
	}
}

// Real stub turns: the turn already running when the change arrives keeps its
// argv and reports its own level; the next turn carries and reports the new
// one. The model flag never moves.
func TestOpenCodeNativeTurns_CarryAnEffortChangeFromTheNextTurn(t *testing.T) {
	openCodeUsageFixture(t, 1611)
	installOpenCodeStub(t)
	argvLog := filepath.Join(t.TempDir(), "argv.log")
	waitFile := filepath.Join(t.TempDir(), "go")
	t.Setenv("OPENCODE_STUB_ARGV_LOG", argvLog)
	t.Setenv("OPENCODE_STUB_WAIT_FILE", waitFile)
	t.Setenv("OPENCODE_STUB_STDOUT", `{"type":"text","sessionID":"ses_effort","part":{"type":"text","text":"ok"}}`+"\\n")

	m := NewOpenCodeNativeManager()
	start := []string{"-m", "opencode/big-pickle", "--variant", "high"}
	if err := m.StartWithArgs("s", t.TempDir(), "ws", "uid", "", start, nil, nil); err != nil {
		t.Fatalf("start: %v", err)
	}
	first := &frameSink{}
	firstDone := make(chan error, 1)
	go func() { firstDone <- m.Send("s", "first", first.publish, time.Minute) }()
	for deadline := time.Now().Add(10 * time.Second); m.Get("s").Status() != "running"; {
		if time.Now().After(deadline) {
			t.Fatal("the first turn never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if level, err := m.SetLaunchEffort("s", []string{"--variant", "low"}); err != nil || level != "low" {
		t.Fatalf("SetLaunchEffort = %q, %v", level, err)
	}
	if err := os.WriteFile(waitFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-firstDone; err != nil {
		t.Fatalf("first turn: %v", err)
	}
	second := &frameSink{}
	if err := m.Send("s", "second", second.publish, time.Minute); err != nil {
		t.Fatalf("second turn: %v", err)
	}

	want := []string{
		"run --format json --model opencode/big-pickle --variant high",
		"run --format json --session ses_effort --model opencode/big-pickle --variant low",
	}
	if got := readArgvLines(t, argvLog); !slices.Equal(got, want) {
		t.Fatalf("turn argv:\n got %q\nwant %q", got, want)
	}
	for _, tc := range []struct {
		sink *frameSink
		want string
	}{{first, "high"}, {second, "low"}} {
		got := ""
		for _, f := range tc.sink.ofType("opencode_native_message") {
			if f.LaunchEffort != "" {
				got = f.LaunchEffort
			}
		}
		if got != tc.want {
			t.Fatalf("completion launchEffort = %q, want %q", got, tc.want)
		}
	}
}

func TestMuseCodeNativeTurns_CarryAnEffortChange(t *testing.T) {
	isolateMuseCode(t)
	m := installMuseCodeStub(t)
	argvLog := filepath.Join(t.TempDir(), "argv.log")
	t.Setenv("OPENCODE_STUB_ARGV_LOG", argvLog)
	t.Setenv("OPENCODE_STUB_STDOUT", museStubStdout(museFrameCompleted))
	if err := m.StartWithArgs("s", t.TempDir(), "ws", "uid", "", []string{"--model", "muse-spark-1.3", "--effort", "high"}, nil, nil); err != nil {
		t.Fatalf("start: %v", err)
	}
	first := &frameSink{}
	if err := m.Send("s", "first", first.publish, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetLaunchEffort("s", []string{"--reasoning-effort", "low"}); err != nil {
		t.Fatal(err)
	}
	second := &frameSink{}
	if err := m.Send("s", "second", second.publish, time.Minute); err != nil {
		t.Fatal(err)
	}
	lines := readArgvLines(t, argvLog)
	if len(lines) != 2 || !strings.HasSuffix(lines[0], " --model muse-spark-1.3 --reasoning-effort high") ||
		!strings.HasSuffix(lines[1], " --model muse-spark-1.3 --reasoning-effort low") {
		t.Fatalf("turn argv = %q", lines)
	}
	for _, tc := range []struct {
		sink *frameSink
		want string
	}{{first, "high"}, {second, "low"}} {
		done, ok := tc.sink.completion()
		if !ok || done.LaunchEffort != tc.want {
			t.Fatalf("completion launchEffort = %q (found %v), want %q", done.LaunchEffort, ok, tc.want)
		}
	}
}

/* --------------------------------------------------------------------------
   The settings command
   -------------------------------------------------------------------------- */

type stubEffortSetter struct {
	gotID   string
	gotArgs []string
	level   string
	err     error
}

func (s *stubEffortSetter) SetLaunchEffort(id string, effortArgs []string) (string, error) {
	s.gotID, s.gotArgs = id, effortArgs
	return s.level, s.err
}

func TestRunSessionSettingsCommand(t *testing.T) {
	claudeCalls := 0
	claude := func(level string, err error) func(string, string, string) (string, error) {
		return func(id, changeID, effort string) (string, error) {
			claudeCalls++
			if id != "s1" || changeID != "chg12345" || effort != "high" {
				t.Fatalf("claude got %q %q %q", id, changeID, effort)
			}
			return level, err
		}
	}
	setter := &stubEffortSetter{level: "low"}
	oneShot := func(cmdType string) launchEffortSetter {
		if cmdType == openCodeNativeSettingsCommandType {
			return setter
		}
		return nil
	}

	got := runSessionSettingsCommand(commandMsg{Type: claudeNativeSettingsCommandType, SessionID: "s1",
		Input: `{"changeId":"chg12345","effort":"high"}`}, claude("high", nil), oneShot)
	if got != (effortChangeResult{ChangeID: "chg12345", Effort: "high", AppliesFrom: effortAppliesNow}) {
		t.Fatalf("claude applied: %#v", got)
	}

	mismatch := &effortChangeError{code: effortChangeErrMismatch, effort: "xhigh"}
	got = runSessionSettingsCommand(commandMsg{Type: claudeNativeSettingsCommandType, SessionID: "s1",
		Input: `{"changeId":"chg12345","effort":"high"}`}, claude("", mismatch), oneShot)
	if got.Error != effortChangeErrMismatch || got.Effort != "xhigh" {
		t.Fatalf("claude mismatch: %#v", got)
	}

	got = runSessionSettingsCommand(commandMsg{Type: openCodeNativeSettingsCommandType, SessionID: "s2",
		Input: `{"changeId":"chg12345","effortArgs":["--variant","low"]}`}, nil, oneShot)
	if got != (effortChangeResult{ChangeID: "chg12345", Effort: "low", AppliesFrom: effortAppliesNextTurn}) ||
		setter.gotID != "s2" || !slices.Equal(setter.gotArgs, []string{"--variant", "low"}) {
		t.Fatalf("one-shot: %#v (setter %q %q)", got, setter.gotID, setter.gotArgs)
	}

	before := claudeCalls
	for _, tc := range []struct {
		cmd  commandMsg
		code string
	}{
		// Closed shape: no other setting can ride along.
		{commandMsg{Type: claudeNativeSettingsCommandType, SessionID: "s1", Input: `{"changeId":"chg12345","effort":"high","permissionMode":"bypassPermissions"}`}, effortChangeErrInvalidInput},
		{commandMsg{Type: claudeNativeSettingsCommandType, SessionID: "s1", Input: `{"changeId":"bad id","effort":"high"}`}, effortChangeErrInvalidInput},
		{commandMsg{Type: claudeNativeSettingsCommandType, SessionID: "s1", Input: `not json`}, effortChangeErrInvalidInput},
		{commandMsg{Type: claudeNativeSettingsCommandType, SessionID: "s1", Input: `{"changeId":"chg12345","effort":"high"}{}`}, effortChangeErrInvalidInput},
		{commandMsg{Type: claudeNativeSettingsCommandType, SessionID: "s1", Input: `{"changeId":"chg12345","effortArgs":["--effort","high"]}`}, effortChangeErrInvalidInput},
		{commandMsg{Type: claudeNativeSettingsCommandType, Input: `{"changeId":"chg12345","effort":"high"}`}, effortChangeErrInvalidInput},
		{commandMsg{Type: openCodeNativeSettingsCommandType, SessionID: "s2", Input: `{"changeId":"chg12345","effort":"low"}`}, effortChangeErrInvalidInput},
		{commandMsg{Type: museCodeNativeSettingsCommandType, SessionID: "s2", Input: `{"changeId":"chg12345","effortArgs":["--reasoning-effort","low"]}`}, effortChangeErrSessionNotFound},
	} {
		if got := runSessionSettingsCommand(tc.cmd, claude("high", nil), oneShot); got.Error != tc.code {
			t.Fatalf("%s %s: error = %q, want %s", tc.cmd.Type, tc.cmd.Input, got.Error, tc.code)
		}
	}
	if claudeCalls != before {
		t.Fatal("a refused command reached the CLI")
	}
	if got := runSessionSettingsCommand(commandMsg{Type: claudeNativeSettingsCommandType, SessionID: "s1",
		Input: `{"changeId":"chg12345","effort":"high"}`}, nil, oneShot); got.Error != effortChangeErrSessionNotFound {
		t.Fatalf("no claude manager: %#v", got)
	}
	if got := runSessionSettingsCommand(commandMsg{Type: openCodeNativeSettingsCommandType, SessionID: "s2",
		Input: `{"changeId":"chg12345","effortArgs":["--variant","low"]}`}, nil,
		func(string) launchEffortSetter { return &stubEffortSetter{err: errors.New("boom")} }); got.Error != effortChangeErrControl {
		t.Fatalf("an untyped failure must read as control_error: %#v", got)
	}
}

func TestSessionSettingsResultMsg_Shape(t *testing.T) {
	cmd := commandMsg{ID: "cmd-1", Type: openCodeNativeSettingsCommandType, SessionID: "s2", WorkspaceID: "ws", UID: "u"}
	ok := sessionSettingsResultMsg(cmd, "agent-1", effortChangeResult{ChangeID: "chg12345", Effort: "low", AppliesFrom: effortAppliesNextTurn})
	if ok.Type != "opencode_native_settings_result" || ok.Status != "success" || ok.ID != "cmd-1" || ok.AgentID != "agent-1" || ok.SessionID != "s2" {
		t.Fatalf("result frame: %#v", ok)
	}
	raw, err := json.Marshal(ok)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"effortChange":{"changeId":"chg12345","effort":"low","appliesFrom":"nextTurn","error":""}`) {
		t.Fatalf("wire shape: %s", raw)
	}
	refused := sessionSettingsResultMsg(cmd, "agent-1", effortChangeResult{ChangeID: "chg12345", AppliesFrom: effortAppliesNextTurn, Error: effortChangeErrSessionNotFound})
	if refused.Status != "error" {
		t.Fatalf("refused status = %q", refused.Status)
	}
	if !isSessionSettingsCommand(claudeNativeSettingsCommandType) || isSessionSettingsCommand("claude_native_send") {
		t.Fatal("isSessionSettingsCommand")
	}
	if !isWorkContinuationCommand(commandMsg{Type: museCodeNativeSettingsCommandType}) {
		t.Fatal("a settings command targets a running session: it must be deliverable while draining")
	}
}

func TestSessionEffortChangeCapability(t *testing.T) {
	prev := liveFollowUpInstalledVersion
	t.Cleanup(func() { liveFollowUpInstalledVersion = prev })
	for _, tc := range []struct {
		claude string
		want   []string
	}{
		{"2.1.330", []string{claudeCodeCliAgentID, antigravityCliAgentID, opencodeCliAgentID, museCodeCliAgentID}},
		{"2.2.0", []string{claudeCodeCliAgentID, antigravityCliAgentID, opencodeCliAgentID, museCodeCliAgentID}},
		{"2.1.329", []string{antigravityCliAgentID, opencodeCliAgentID, museCodeCliAgentID}},
		{"", []string{antigravityCliAgentID, opencodeCliAgentID, museCodeCliAgentID}},
	} {
		liveFollowUpInstalledVersion = func(id string) string {
			if id == claudeCodeCliAgentID {
				return tc.claude
			}
			return ""
		}
		got := newSessionEffortChangeCapability()
		if got.Protocol != 1 || !slices.Equal(got.Agents, tc.want) {
			t.Fatalf("claude %q: capability = %#v, want %q", tc.claude, got, tc.want)
		}
	}
}

func TestLaunchArgsEffort(t *testing.T) {
	if got := launchArgsEffort([]string{"--model", "x", "--variant", "high"}, "--variant"); got != "high" {
		t.Fatalf("got %q", got)
	}
	if got := launchArgsEffort([]string{"--model", "x"}, "--variant"); got != "" {
		t.Fatalf("got %q", got)
	}
	if got := launchArgsEffort([]string{"--variant", "high"}, ""); got != "" {
		t.Fatalf("got %q", got)
	}
}
