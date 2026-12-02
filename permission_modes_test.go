package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2"
)

// permCfg is a signed-mode computer with the local OK set as given.
func permCfg(remoteAllowed bool) *Config {
	cfg := &Config{CommandSecret: "secret"}
	cfg.SetRemotePermissionModesAllowed(remoteAllowed)
	return cfg
}

func argsContainPair(args []string, a, b string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == a && args[i+1] == b {
			return true
		}
	}
	return false
}

/* ---------------- contract ---------------- */

// Contract pin: the level codes are persisted on the server and signed on the
// wire (shared-constants CODING_AGENT_PERMISSION_MODES). Renaming one is a
// migration, so a change must fail here.
func TestPermissionModeCodes_ContractPin(t *testing.T) {
	if permissionModeAsk != "ask" || permissionModeAutoEdits != "autoEdits" || permissionModeFullAuto != "fullAuto" {
		t.Fatalf("level codes drifted: %q %q %q", permissionModeAsk, permissionModeAutoEdits, permissionModeFullAuto)
	}
	if !reflect.DeepEqual(permissionModeOrder, []string{"ask", "autoEdits", "fullAuto"}) {
		t.Fatalf("order = %v", permissionModeOrder)
	}
	if permissionNoApprovalChannelErrorCode != "CODING_AGENT_PERMISSION_NO_APPROVAL_CHANNEL" {
		t.Fatalf("error code = %q", permissionNoApprovalChannelErrorCode)
	}
	if permissionModesCapabilityVersion != 1 {
		t.Fatalf("capability version = %d", permissionModesCapabilityVersion)
	}
	// CODING_AGENT_PERMISSION_LEVELS: Grok and Muse Code have no autoEdits.
	for agent, want := range map[string][]string{
		"claudeCode":  {"ask", "autoEdits", "fullAuto"},
		"codex":       {"ask", "autoEdits", "fullAuto"},
		"grok":        {"ask", "fullAuto"},
		"antigravity": {"ask", "autoEdits", "fullAuto"},
		"opencode":    {"ask", "autoEdits", "fullAuto"},
		"museCode":    {"ask", "fullAuto"},
	} {
		if got := permissionModeLevels[agent]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s levels = %v, want %v", agent, got, want)
		}
	}
}

func TestSignedPermissionMode_SitsBetweenInstructionIdAndReadOnly(t *testing.T) {
	cmd := signedExecIDFixture()
	cmd.InstructionID = "fu_1"
	cmd.PermissionMode = permissionModeFullAuto
	cmd.ReadOnly = true
	canonical, _ := canonicalAndHMAC(t, cmd)
	order := []string{`"instructionId"`, `"permissionMode":"fullAuto"`, `"readOnly"`}
	last := -1
	for _, f := range order {
		i := strings.Index(canonical, f)
		if i < 0 {
			t.Fatalf("%s missing from %s", f, canonical)
		}
		if i <= last {
			t.Fatalf("canonical order must be %v, got %s", order, canonical)
		}
		last = i
	}
	// Absent, the canonical is byte-identical to an older agent's.
	plain, _ := canonicalAndHMAC(t, signedExecIDFixture())
	if strings.Contains(plain, "permissionMode") {
		t.Fatalf("an absent permissionMode reached the canonical: %s", plain)
	}
	// Raising the level in transit breaks the signature.
	cmd.PermissionMode = permissionModeAsk
	_, askHMAC := canonicalAndHMAC(t, cmd)
	cmd.PermissionMode = permissionModeFullAuto
	if _, fullHMAC := canonicalAndHMAC(t, cmd); fullHMAC == askHMAC {
		t.Fatal("permissionMode is not covered by the HMAC")
	}
}

// The HMACs below were produced by terminal-service's own signCommand
// (src/utils/hmac.util.js, PR #572) for these exact payloads; the device must
// verify them byte for byte.
func TestSignedPermissionMode_VerifiesTerminalServiceSignature(t *testing.T) {
	const secret = "test-secret-perm"
	cmd := commandMsg{
		ID: "cmd-perm-1", Command: "claude", Args: []string{"--permission-prompt-tool", "stdio", "fix & ship"},
		Ts: 1764547200000, Type: "claude_native_start", SessionID: "sess-1",
		InstructionID: "fu_9", PermissionMode: "autoEdits", ReadOnly: true,
	}
	cmd.Signature = "3778097cfe368142cc0ef7ed3bb1cd7548a423bd8788222d054ea67df54ba163"
	if !verifySignature(cmd, secret) {
		t.Fatal("a terminal-service signature over permissionMode (with instructionId and readOnly) did not verify")
	}
	cmd.InstructionID, cmd.ReadOnly = "", false
	cmd.Signature = "7e991ba972e2828f584476dd1e23fbb40b91ae4c305e5c46161b2e215a998a93"
	if !verifySignature(cmd, secret) {
		t.Fatal("a terminal-service signature over permissionMode alone did not verify")
	}
	cmd.PermissionMode = "fullAuto"
	if verifySignature(cmd, secret) {
		t.Fatal("a level swapped in transit still verified")
	}
}

func TestPermissionMode_UnmarshalsFromTheWire(t *testing.T) {
	var cmd commandMsg
	if err := json.Unmarshal([]byte(`{"id":"c","type":"session_start","permissionMode":"autoEdits"}`), &cmd); err != nil {
		t.Fatal(err)
	}
	if cmd.PermissionMode != permissionModeAutoEdits {
		t.Fatalf("permissionMode = %q", cmd.PermissionMode)
	}
}

/* ---------------- the decision ---------------- */

func TestEffectivePermissionMode(t *testing.T) {
	unsigned := &Config{}
	unsigned.SetRemotePermissionModesAllowed(true)
	cases := []struct {
		name                   string
		cfg                    *Config
		agent, signed, builtIn string
		want                   string
	}{
		{"absent keeps today", permCfg(true), "claudeCode", "", "fullAuto", ""},
		{"absent keeps today without OK", permCfg(false), "grok", "", "ask", ""},
		{"remote allowed raises", permCfg(true), "grok", "fullAuto", "ask", "fullAuto"},
		{"remote allowed lowers", permCfg(true), "claudeCode", "ask", "fullAuto", "ask"},
		{"no OK caps a raise", permCfg(false), "grok", "fullAuto", "ask", "ask"},
		{"no OK caps autoEdits on an asking driver", permCfg(false), "opencode", "autoEdits", "ask", "ask"},
		{"no OK honours a lowering", permCfg(false), "claudeCode", "ask", "fullAuto", "ask"},
		{"no OK honours a partial lowering", permCfg(false), "codex", "autoEdits", "fullAuto", "autoEdits"},
		{"no OK keeps an equal level", permCfg(false), "claudeCode", "fullAuto", "fullAuto", "fullAuto"},
		{"unknown value is ask", permCfg(true), "claudeCode", "yolo", "fullAuto", "ask"},
		{"grok has no autoEdits: steps down", permCfg(true), "grok", "autoEdits", "ask", "ask"},
		{"muse has no autoEdits: steps down", permCfg(true), "museCode", "autoEdits", "fullAuto", "ask"},
		{"unsigned mode never raises", unsigned, "grok", "fullAuto", "ask", "ask"},
		{"nil config never raises", nil, "grok", "fullAuto", "ask", "ask"},
		{"unknown built-in, no OK: only the floor", permCfg(false), "codex", "fullAuto", "", ""},
		{"unknown built-in, no OK: ask applies", permCfg(false), "codex", "ask", "", "ask"},
		{"unknown built-in, OK: signed", permCfg(true), "codex", "autoEdits", "", "autoEdits"},
	}
	for _, c := range cases {
		if got := effectivePermissionMode(c.cfg, c.agent, c.signed, c.builtIn); got != c.want {
			t.Errorf("%s: effectivePermissionMode(%s, %q, %q) = %q, want %q", c.name, c.agent, c.signed, c.builtIn, got, c.want)
		}
	}
}

func TestMinPermissionMode(t *testing.T) {
	if minPermissionMode("fullAuto", "autoEdits") != "autoEdits" || minPermissionMode("ask", "fullAuto") != "ask" ||
		minPermissionMode("bogus", "fullAuto") != "ask" {
		t.Fatal("minPermissionMode is not the less permissive level")
	}
}

/* ---------------- Claude Code ---------------- */

func TestClaudePermission_AbsentIsTodaysArgv(t *testing.T) {
	for _, args := range [][]string{
		{"--model", "opus", "fix it"},
		{"--permission-prompt-tool", "stdio"},
		{"--permission-mode", "plan"},
	} {
		want, wantPrompt := buildClaudeInteractiveArgs(args)
		for _, remote := range []bool{true, false} {
			got, prompt, err := claudePermissionArgsFor(permCfg(remote), args, "")
			if err != nil || !reflect.DeepEqual(got, want) || prompt != wantPrompt {
				t.Errorf("args %v remote=%v: %v %q %v, want %v", args, remote, got, prompt, err, want)
			}
		}
	}
}

func TestClaudePermission_FullAuto(t *testing.T) {
	got, _, err := claudePermissionArgsFor(permCfg(true), []string{"--permission-mode", "plan", "hi"}, permissionModeFullAuto)
	if err != nil {
		t.Fatal(err)
	}
	if !containsArg(got, "--dangerously-skip-permissions") || containsArg(got, "--permission-mode") {
		t.Fatalf("fullAuto argv = %v", got)
	}
	// A start naming the prompt tool keeps asking even at full auto with the
	// local OK: the prompt tool wins (terminal-service #572 contract).
	got, _, err = claudePermissionArgsFor(permCfg(true), []string{"--permission-prompt-tool", "stdio"}, permissionModeFullAuto)
	if err != nil || containsArg(got, "--dangerously-skip-permissions") || !claudeLaunchAsksEachAction(got) {
		t.Fatalf("prompt tool + fullAuto with OK must still ask: %v %v", got, err)
	}
	// Without the local OK the relay keeps asking (its built-in level is ask).
	got, _, err = claudePermissionArgsFor(permCfg(false), []string{"--permission-prompt-tool", "stdio"}, permissionModeFullAuto)
	if err != nil || containsArg(got, "--dangerously-skip-permissions") || !claudeLaunchAsksEachAction(got) {
		t.Fatalf("relay fullAuto without OK must still ask: %v %v", got, err)
	}
}

func TestClaudePermission_AutoEdits(t *testing.T) {
	got, _, err := claudePermissionArgsFor(permCfg(true), []string{"--permission-prompt-tool", "stdio", "--dangerously-skip-permissions"}, permissionModeAutoEdits)
	if err != nil {
		t.Fatal(err)
	}
	if containsArg(got, "--dangerously-skip-permissions") || !argsContainPair(got, "--permission-mode", "acceptEdits") || !claudeLaunchAsksEachAction(got) {
		t.Fatalf("autoEdits argv = %v", got)
	}
	// Without the local OK a prompt-tool launch's built-in level is ask, so
	// autoEdits is capped there: it keeps asking about edits too.
	got, _, err = claudePermissionArgsFor(permCfg(false), []string{"--permission-prompt-tool", "stdio"}, permissionModeAutoEdits)
	if err != nil || containsArg(got, "acceptEdits") || !claudeLaunchAsksEachAction(got) {
		t.Fatalf("autoEdits without OK on a prompt-tool launch = %v %v", got, err)
	}
	// A plain launch (built-in full auto) lowered to autoEdits without the OK:
	// honoured, but it has no channel, so it is refused, never run unasked.
	if _, _, err := claudePermissionArgsFor(permCfg(false), []string{"hi"}, permissionModeAutoEdits); permissionModeErrorFrom(err) == nil {
		t.Fatalf("autoEdits lowering without a prompt tool = %v, want a refusal", err)
	}
	// No prompt tool: refused, never run unasked.
	if _, _, err := claudePermissionArgsFor(permCfg(true), []string{"hi"}, permissionModeAutoEdits); permissionModeErrorFrom(err) == nil {
		t.Fatalf("autoEdits without a prompt tool = %v, want a refusal", err)
	}
}

func TestClaudePermission_Ask(t *testing.T) {
	// A caller's own bypass flags never survive a level.
	got, _, err := claudePermissionArgsFor(permCfg(false), []string{"--permission-prompt-tool", "stdio", "--permission-mode=bypassPermissions", "--allow-dangerously-skip-permissions"}, permissionModeAsk)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range got {
		if strings.Contains(a, "skip-permissions") || strings.Contains(a, "bypassPermissions") {
			t.Fatalf("ask kept a bypass flag: %v", got)
		}
	}
	if !claudeLaunchAsksEachAction(got) {
		t.Fatalf("ask argv must ask each action: %v", got)
	}
	// ask names the default mode explicitly, so a settings-file defaultMode
	// (acceptEdits / bypassPermissions) cannot carry over; exactly one mode.
	assertClaudeAskMode := func(got []string) {
		t.Helper()
		n := 0
		for _, a := range got {
			if strings.HasPrefix(a, "--permission-mode") {
				n++
			}
		}
		if n != 1 || !argsContainPair(got, "--permission-mode", "default") {
			t.Fatalf("ask argv must name --permission-mode default once: %v", got)
		}
	}
	assertClaudeAskMode(got)
	// Signed ask with the local OK, and a signed autoEdits / fullAuto that
	// the missing local OK lowers to ask on a prompt-tool launch: the same.
	for _, tc := range []struct {
		remote bool
		signed string
	}{{true, permissionModeAsk}, {false, permissionModeAutoEdits}, {false, permissionModeFullAuto}} {
		got, _, err := claudePermissionArgsFor(permCfg(tc.remote), []string{"--permission-prompt-tool", "stdio", "--permission-mode", "acceptEdits"}, tc.signed)
		if err != nil {
			t.Fatalf("%+v: %v", tc, err)
		}
		assertClaudeAskMode(got)
	}
	_, _, err = claudePermissionArgsFor(permCfg(false), []string{"fix it"}, permissionModeAsk)
	typed := permissionModeErrorFrom(err)
	if typed == nil || typed.Code != permissionNoApprovalChannelErrorCode {
		t.Fatalf("ask without a prompt tool = %v, want %s", err, permissionNoApprovalChannelErrorCode)
	}
	// A prompt tool other than stdio is not a channel this device relays.
	if _, _, err := claudePermissionArgsFor(permCfg(true), []string{"--permission-prompt-tool", "mcp__x__y"}, permissionModeAsk); permissionModeErrorFrom(err) == nil {
		t.Fatalf("ask with a non-stdio prompt tool = %v, want a refusal", err)
	}
}

func TestClaudeNativeStart_RefusesAskWithoutChannelBeforeSpawn(t *testing.T) {
	m := NewClaudeNativeManager(permCfg(false))
	err := m.StartForAgentWithApproval("a", "s1", t.TempDir(), []string{"hi"}, "", "ws", "uid",
		claudeStartApproval{PermissionMode: permissionModeAsk}, func(resultMsg) {}, nil)
	if typed := permissionModeErrorFrom(err); typed == nil || typed.Code != permissionNoApprovalChannelErrorCode {
		t.Fatalf("claude native ask start = %v, want %s", err, permissionNoApprovalChannelErrorCode)
	}
	if len(m.sessions) != 0 {
		t.Fatal("a refused start registered a session")
	}
}

/* ---------------- Codex ---------------- */

func TestCodexExecPermission(t *testing.T) {
	args := []string{"-c", `approval_policy="never"`, "--config=sandbox_mode=danger-full-access", "-c", `model="gpt-5"`, "fix it"}
	base, _ := buildCodexInteractiveArgs(args)
	if got := applyCodexExecPermissionMode(base, ""); !reflect.DeepEqual(got, base) {
		t.Fatalf("absent changed the argv: %v", got)
	}
	for level, want := range map[string][2]string{
		permissionModeAsk:       {`approval_policy="on-request"`, `sandbox_mode="workspace-write"`},
		permissionModeAutoEdits: {`approval_policy="never"`, `sandbox_mode="workspace-write"`},
	} {
		got := applyCodexExecPermissionMode(base, level)
		if containsArg(got, "--dangerously-bypass-approvals-and-sandbox") {
			t.Errorf("%s kept the bypass flag: %v", level, got)
		}
		if !argsContainPair(got, "-c", want[0]) || !argsContainPair(got, "-c", want[1]) {
			t.Errorf("%s argv = %v, want %v", level, got, want)
		}
		if argsContainPair(got, "-c", `approval_policy="never"`) && level == permissionModeAsk {
			t.Errorf("%s kept the caller's approval override: %v", level, got)
		}
		if containsArg(got, "--config=sandbox_mode=danger-full-access") {
			t.Errorf("%s kept the caller's sandbox override: %v", level, got)
		}
		if !argsContainPair(got, "-c", `model="gpt-5"`) || got[len(got)-1] != "-" || got[0] != "exec" {
			t.Errorf("%s lost an unrelated arg or the stdin marker: %v", level, got)
		}
	}
	got := applyCodexExecPermissionMode(base, permissionModeFullAuto)
	if !containsArg(got, "--dangerously-bypass-approvals-and-sandbox") || containsArg(got, `approval_policy="never"`) {
		t.Fatalf("fullAuto argv = %v", got)
	}
	// The resume subcommand keeps its shape; the overrides precede it.
	resume, _ := buildCodexInteractiveArgs([]string{"resume", "--last", "go on"})
	got = applyCodexExecPermissionMode(resume, permissionModeAsk)
	ri, ci := -1, -1
	for i, a := range got {
		if a == "resume" && ri < 0 {
			ri = i
		}
		if a == "-c" && ci < 0 {
			ci = i
		}
	}
	if ri < 0 || ci < 0 || ci > ri {
		t.Fatalf("resume argv = %v", got)
	}
}

func TestCodexAppServerPermission(t *testing.T) {
	extra := []string{"-c", `model="gpt-5"`, "-c", `sandbox_mode="danger-full-access"`}
	if got := codexAppServerPermissionArgs(permCfg(true), extra, ""); !reflect.DeepEqual(got, extra) {
		t.Fatalf("absent changed the args: %v", got)
	}
	// No local OK and no built-in level of ours: a raise keeps today's args.
	if got := codexAppServerPermissionArgs(permCfg(false), extra, permissionModeFullAuto); !reflect.DeepEqual(got, extra) {
		t.Fatalf("fullAuto without OK changed the args: %v", got)
	}
	// ...but ask, the floor, always applies, and replaces the caller's sandbox.
	got := codexAppServerPermissionArgs(permCfg(false), extra, permissionModeAsk)
	if !argsContainPair(got, "-c", `approval_policy="on-request"`) || !argsContainPair(got, "-c", `sandbox_mode="workspace-write"`) ||
		argsContainPair(got, "-c", `sandbox_mode="danger-full-access"`) || !argsContainPair(got, "-c", `model="gpt-5"`) {
		t.Fatalf("ask without OK = %v", got)
	}
	got = codexAppServerPermissionArgs(permCfg(true), nil, permissionModeFullAuto)
	if !argsContainPair(got, "-c", `approval_policy="never"`) || !argsContainPair(got, "-c", `sandbox_mode="danger-full-access"`) {
		t.Fatalf("fullAuto with OK = %v", got)
	}
	got = codexAppServerPermissionArgs(permCfg(true), nil, permissionModeAutoEdits)
	if !argsContainPair(got, "-c", `approval_policy="never"`) || !argsContainPair(got, "-c", `sandbox_mode="workspace-write"`) {
		t.Fatalf("autoEdits with OK = %v", got)
	}
	// The overrides reach the launched argv after the transport flags.
	full := buildCodexAppServerArgs(got)
	if full[0] != "app-server" || !argsContainPair(full, "-c", `sandbox_mode="workspace-write"`) {
		t.Fatalf("app-server argv = %v", full)
	}
}

/* ---------------- Grok ---------------- */

func TestGrokPermission(t *testing.T) {
	off := permCfg(false)
	on := permCfg(true)
	optedIn := permCfg(false)
	optedIn.EnableGrokAlwaysApprove = true
	cases := []struct {
		name   string
		cfg    *Config
		signed string
		want   string
	}{
		{"absent", off, "", ""},
		{"raise without OK stays ask", off, permissionModeFullAuto, permissionModeAsk},
		{"raise with OK", on, permissionModeFullAuto, permissionModeFullAuto},
		{"switch off asks even with the local grok opt-in", optedIn, permissionModeFullAuto, permissionModeAsk},
		{"lowering a local opt-in", optedIn, permissionModeAsk, permissionModeAsk},
	}
	for _, c := range cases {
		level := acpStartPermissionMode(c.cfg, grokACPProfile, c.signed)
		if level != c.want {
			t.Errorf("%s: level = %q, want %q", c.name, level, c.want)
			continue
		}
		always := c.cfg.EnableGrokAlwaysApprove
		if level != "" {
			always = level == permissionModeFullAuto
		}
		args, err := buildGrokACPArgs([]string{"--always-approve"}, always)
		if err != nil {
			t.Fatal(err)
		}
		if has := containsArg(args, "--always-approve"); has != (c.want == permissionModeFullAuto || (c.want == "" && c.cfg.EnableGrokAlwaysApprove)) {
			t.Errorf("%s: argv %v", c.name, args)
		}
	}
}

/* ---------------- Antigravity ---------------- */

func TestAntigravityPermission_ACPFence(t *testing.T) {
	if acpPermissionSessionMode(antigravityCliAgentID, permissionModeAsk) != "" ||
		acpPermissionSessionMode(antigravityCliAgentID, permissionModeAutoEdits) != "accept-edits" ||
		acpPermissionSessionMode(antigravityCliAgentID, permissionModeFullAuto) != "" ||
		acpPermissionSessionMode(antigravityCliAgentID, "") != "" ||
		acpPermissionSessionMode(opencodeCliAgentID, permissionModeFullAuto) != "" {
		t.Fatal("Antigravity / OpenCode session-mode mapping drifted")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	setMode := func(mode string) string {
		return `{"jsonrpc":"2.0","id":5,"method":"session/set_mode","params":{"sessionId":"s","modeId":"` + mode + `"}}`
	}
	setConfigMode := func(mode string) string {
		return `{"jsonrpc":"2.0","id":6,"method":"session/set_config_option","params":{"sessionId":"s","configId":"mode","value":"` + mode + `"}}`
	}

	// Today's fence (no level, or ask): every mode switch is refused.
	plain := newACPClientFence(antigravityACPProfile)
	for _, frame := range []string{setMode("auto"), setMode("default"), setConfigMode("auto")} {
		wantRefused(t, plain, root, frame)
	}

	// autoEdits: exactly accept-edits.
	edits := newACPClientFence(antigravityACPProfile)
	edits.permissionSessionMode = acpPermissionSessionMode(antigravityCliAgentID, permissionModeAutoEdits)
	if _, err := edits.check(setMode("accept-edits"), root); err != nil {
		t.Fatalf("autoEdits set_mode accept-edits refused: %v", err)
	}
	if _, err := edits.check(setConfigMode("accept-edits"), root); err != nil {
		t.Fatalf("autoEdits set_config_option mode refused: %v", err)
	}
	wantRefused(t, edits, root, setMode("auto"))
	wantRefused(t, edits, root, setConfigMode("auto"))
	wantRefused(t, edits, root, `{"jsonrpc":"2.0","method":"session/set_mode","params":{"sessionId":"s","modeId":"accept-edits"}}`)
	wantRefused(t, edits, root, `{"jsonrpc":"2.0","id":7,"method":"session/set_mode","params":{"sessionId":"s","modeId":"accept-edits","additionalDirectories":["/"]}}`)

	// fullAuto is the launch flag, not a mode: agy's `auto` still asks before
	// irreversible actions. No mode switch is admitted.
	full := newACPClientFence(antigravityACPProfile)
	full.permissionSessionMode = acpPermissionSessionMode(antigravityCliAgentID, permissionModeFullAuto)
	for _, frame := range []string{setMode("auto"), setMode("accept-edits"), setConfigMode("auto")} {
		wantRefused(t, full, root, frame)
	}
}

func TestAntigravityPermission_ACPArgv(t *testing.T) {
	build := func(level string, extra ...string) ([]string, error) {
		return antigravityACPProfile.buildArgs(extra, ACPStartOptions{PermissionMode: level})
	}
	for _, level := range []string{"", permissionModeAsk, permissionModeAutoEdits} {
		if got, err := build(level); err != nil || !reflect.DeepEqual(got, []string{"acp"}) {
			t.Errorf("level %q argv = %v %v, want today's [acp]", level, got, err)
		}
	}
	if got, err := build(permissionModeFullAuto); err != nil || !reflect.DeepEqual(got, []string{"acp", "--dangerously-skip-permissions"}) {
		t.Fatalf("fullAuto argv = %v %v", got, err)
	}
	// A caller's own flag stays refused, whatever the level.
	for _, level := range []string{"", permissionModeFullAuto} {
		if _, err := build(level, "--dangerously-skip-permissions"); err == nil {
			t.Errorf("caller skip flag accepted at level %q", level)
		}
	}
	// Only the decided level adds it: without the local OK a signed fullAuto
	// is capped at the ACP driver's built-in ask, so no flag.
	if acpStartPermissionMode(permCfg(false), antigravityACPProfile, permissionModeFullAuto) != permissionModeAsk {
		t.Fatal("fullAuto without the local OK must cap at ask on agy acp")
	}
	if acpStartPermissionMode(permCfg(true), antigravityACPProfile, permissionModeFullAuto) != permissionModeFullAuto {
		t.Fatal("fullAuto with the local OK must apply on agy acp")
	}
	// OpenCode's driver never takes the flag.
	if got, _ := openCodeACPProfile.buildArgs(nil, ACPStartOptions{PermissionMode: permissionModeFullAuto}); !reflect.DeepEqual(got, []string{"acp"}) {
		t.Fatalf("opencode fullAuto argv = %v", got)
	}
}

func TestOneShotPermissionRefusal(t *testing.T) {
	for _, remote := range []bool{true, false} {
		cfg := permCfg(remote)
		if err := oneShotPermissionRefusal(cfg, antigravityCliAgentID, "Antigravity", ""); err != nil {
			t.Errorf("absent refused (remote=%v): %v", remote, err)
		}
		if err := oneShotPermissionRefusal(cfg, antigravityCliAgentID, "Antigravity", permissionModeFullAuto); err != nil {
			t.Errorf("fullAuto refused (remote=%v): %v", remote, err)
		}
		for _, agent := range []string{antigravityCliAgentID, opencodeCliAgentID, museCodeCliAgentID} {
			for _, level := range []string{permissionModeAsk, permissionModeAutoEdits} {
				err := oneShotPermissionRefusal(cfg, agent, agent, level)
				if typed := permissionModeErrorFrom(err); typed == nil || typed.Code != permissionNoApprovalChannelErrorCode {
					t.Errorf("%s %s (remote=%v) = %v, want a refusal", agent, level, remote, err)
				}
			}
		}
	}
}

func TestOneShotStart_RefusalPublishesErrorAndEnded(t *testing.T) {
	var got []resultMsg
	prev := publishMsg
	publishMsg = func(_ context.Context, _ *pubsub.Publisher, res resultMsg) error {
		got = append(got, res)
		return nil
	}
	prevPub := permissionRefusalPublisher
	permissionRefusalPublisher = func(*pubsub.Publisher, string) PublishFunc {
		return func(res resultMsg) { got = append(got, res) }
	}
	t.Cleanup(func() { publishMsg = prev; permissionRefusalPublisher = prevPub })

	for _, typ := range []string{"antigravity_native_start", "opencode_native_start", "musecode_native_start"} {
		got = nil
		cmd := commandMsg{ID: "c1", Type: typ, SessionID: "s1", PermissionMode: permissionModeAsk}
		if !refuseOneShotStartForPermission(context.Background(), nil, cmd, permCfg(false)) {
			t.Fatalf("%s at ask was not refused", typ)
		}
		var sawError, sawEnded bool
		prefix := strings.TrimSuffix(typ, "_start")
		for _, r := range got {
			if r.Type == prefix+"_error" && r.ErrorCode == permissionNoApprovalChannelErrorCode {
				sawError = true
			}
			if r.Type == prefix+"_ended" {
				sawEnded = true
			}
		}
		if !sawError || !sawEnded {
			t.Errorf("%s: want a typed error and an ended frame, got %+v", typ, got)
		}
		cmd.PermissionMode = permissionModeFullAuto
		if refuseOneShotStartForPermission(context.Background(), nil, cmd, permCfg(false)) {
			t.Errorf("%s at fullAuto was refused", typ)
		}
		cmd.PermissionMode = ""
		if refuseOneShotStartForPermission(context.Background(), nil, cmd, permCfg(false)) {
			t.Errorf("%s with no level was refused", typ)
		}
	}
	// Not a one-shot start: never refused here.
	if refuseOneShotStartForPermission(context.Background(), nil, commandMsg{Type: "claude_native_start", PermissionMode: permissionModeAsk}, permCfg(false)) {
		t.Fatal("refused a non one-shot start")
	}
}

/* ---------------- OpenCode ---------------- */

type ocRule struct{ Action, Resource, Effect string }

func decodeOverlayRules(t *testing.T, overlay string) []ocRule {
	t.Helper()
	var cfg struct {
		Permissions []ocRule `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(overlay), &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg.Permissions
}

func TestOpenCodePermission_Overlay(t *testing.T) {
	person := `{"permissions":[{"action":"shell","resource":"rm *","effect":"deny"}]}`
	today, err := openCodeACPConfigOverlay(person)
	if err != nil {
		t.Fatal(err)
	}
	if absent, _ := openCodeACPConfigOverlayFor(person, ""); absent != today {
		t.Fatalf("absent overlay differs from today's:\n%s\n%s", absent, today)
	}
	if ask, _ := openCodeACPConfigOverlayFor(person, permissionModeAsk); ask != today {
		t.Fatalf("ask overlay differs from today's:\n%s\n%s", ask, today)
	}

	edits := decodeOverlayRules(t, mustOverlay(t, person, permissionModeAutoEdits))
	if edits[0] != (ocRule{"edit", "*", "allow"}) || edits[1] != (ocRule{"shell", "rm *", "deny"}) {
		t.Fatalf("autoEdits must lead with edit allow, then the person's rules: %+v", edits)
	}
	for _, r := range edits[2:] {
		if r.Effect != "ask" || r.Action == "edit" {
			t.Fatalf("autoEdits tail must ask about everything but edits: %+v", edits)
		}
	}
	if len(edits[2:]) != len(openCodeACPAskRules)-1 {
		t.Fatalf("autoEdits dropped an ask rule: %+v", edits)
	}

	full := decodeOverlayRules(t, mustOverlay(t, person, permissionModeFullAuto))
	last := full[len(full)-1]
	if last != (ocRule{"shell", "rm *", "deny"}) {
		t.Fatalf("fullAuto must leave the person's own rule last (it still wins): %+v", full)
	}
	for _, r := range full[:len(full)-1] {
		if r.Effect != "allow" {
			t.Fatalf("fullAuto added a non-allow rule: %+v", full)
		}
	}
	env, err := openCodeACPEnvFor([]string{"PATH=/bin"}, permissionModeFullAuto)
	if err != nil || !strings.Contains(lookupEnv(env, openCodeConfigContentEnv), `"effect":"allow"`) {
		t.Fatalf("fullAuto env = %v %v", env, err)
	}
}

func mustOverlay(t *testing.T, existing, level string) string {
	t.Helper()
	out, err := openCodeACPConfigOverlayFor(existing, level)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

/* ---------------- Muse Code ---------------- */

func TestMuseCodePermission_MSPFence(t *testing.T) {
	if acpPermissionSessionMode(museCodeCliAgentID, permissionModeFullAuto) != "allowAll" ||
		acpPermissionSessionMode(museCodeCliAgentID, permissionModeAsk) != "" {
		t.Fatal("Muse Code approval-mode mapping drifted")
	}
	allowAllStart := func(root string) string {
		return strings.Replace(mspStartFrame(root, ""), `"approvalMode":"promptUnmatched"`, `"approvalMode":"allowAll"`, 1)
	}

	// Today's fence (or ask): allowAll refused.
	f, root := newTestMSPFence(t)
	if _, err := f.check(`{"jsonrpc":"2.0","id":"relay-msp-init","method":"initialize","params":{"clientInfo":{"name":"aiexpedite","version":"1"},"capabilities":{"userInputDialogs":false}}}`, root); err != nil {
		t.Fatal(err)
	}
	if _, err := f.check(allowAllStart(root), root); acpTypedErrorCode(err) != acpErrorCodeFrameRefused {
		t.Fatalf("allowAll with no level = %v, want refused", err)
	}

	// fullAuto: allowAll admitted; promptUnmatched still is (a lowering).
	full, root2 := newTestMSPFence(t)
	full.permissionSessionMode = acpPermissionSessionMode(museCodeCliAgentID, permissionModeFullAuto)
	if _, err := full.check(allowAllStart(root2), root2); err != nil {
		t.Fatalf("allowAll at fullAuto refused: %v", err)
	}
	if _, err := full.check(mspStartFrame(root2, ""), root2); err != nil {
		t.Fatalf("promptUnmatched at fullAuto refused: %v", err)
	}
	bogus := strings.Replace(mspStartFrame(root2, ""), `"approvalMode":"promptUnmatched"`, `"approvalMode":"onRequest"`, 1)
	if _, err := full.check(bogus, root2); acpTypedErrorCode(err) != acpErrorCodeFrameRefused {
		t.Fatalf("another mode at fullAuto = %v, want refused", err)
	}
}

/* ---------------- session_start ---------------- */

func TestSessionStart_OneShotAgentsRefuseAskBeforeSpawn(t *testing.T) {
	sm := NewSessionManager(permCfg(true))
	for _, command := range []string{"agy", "opencode", "muse"} {
		err := sm.StartSessionResumingWithPermission("s-"+command, command, []string{"hi"}, t.TempDir(), "ws", "uid", 1000, false, "", permissionModeAsk, func(resultMsg) {})
		if typed := permissionModeErrorFrom(err); typed == nil || typed.Code != permissionNoApprovalChannelErrorCode {
			t.Errorf("%s at ask = %v, want %s", command, err, permissionNoApprovalChannelErrorCode)
		}
	}
	err := sm.StartSessionResumingWithPermission("s-claude", "claude", []string{"hi"}, t.TempDir(), "ws", "uid", 1000, false, "", permissionModeAsk, func(resultMsg) {})
	if permissionModeErrorFrom(err) == nil {
		t.Errorf("claude at ask with no prompt tool = %v, want a refusal", err)
	}
	if len(sm.sessions) != 0 {
		t.Fatal("a refused start registered a session")
	}
}

/* ---------------- capability ---------------- */

func TestPermissionModesCapability(t *testing.T) {
	// Switch off: every agent reports ask, Claude Code and Codex included, so
	// the server restricts them all the same way.
	locked := permCfg(false)
	locked.EnableGrokAlwaysApprove = true
	caps := newPermissionModesCapability(locked)
	want := map[string]string{
		"claudeCode":  "ask",
		"codex":       "ask",
		"grok":        "ask",
		"antigravity": "ask",
		"opencode":    "ask",
		"museCode":    "ask",
	}
	if caps.Version != 1 || caps.RemoteAllowed || !reflect.DeepEqual(caps.BuiltIn, want) {
		t.Fatalf("capability = %+v", caps)
	}
	caps = newPermissionModesCapability(permCfg(true))
	if !caps.RemoteAllowed {
		t.Fatalf("capability = %+v", caps)
	}
	encoded, _ := json.Marshal(&capabilitiesInfo{PermissionModes: caps})
	if !strings.Contains(string(encoded), `"permissionModes":{"version":1,"remoteAllowed":true,"builtIn":{`) {
		t.Fatalf("wire shape = %s", encoded)
	}
	if newMachineCapabilities().PermissionModes == nil {
		t.Fatal("this build applies signed levels; it must report permissionModes")
	}
}

func TestRefreshPermissionModesCapability_RepublishesOnChange(t *testing.T) {
	machineInfoMu.Lock()
	prevCache := machineInfoCache
	machineInfoCache = &MachineInfo{Capabilities: &capabilitiesInfo{}}
	machineInfoMu.Unlock()
	prevHook := onMachineCapabilityAdded
	sent := 0
	onMachineCapabilityAdded = func() { sent++ }
	t.Cleanup(func() {
		machineInfoMu.Lock()
		machineInfoCache = prevCache
		machineInfoMu.Unlock()
		onMachineCapabilityAdded = prevHook
	})
	cfg := permCfg(false)
	if !refreshPermissionModesCapability(cfg) || sent != 1 {
		t.Fatalf("first refresh: sent=%d", sent)
	}
	if refreshPermissionModesCapability(cfg) || sent != 1 {
		t.Fatalf("an unchanged refresh re-sent: sent=%d", sent)
	}
	cfg.SetRemotePermissionModesAllowed(true)
	if !refreshPermissionModesCapability(cfg) || sent != 2 {
		t.Fatalf("a toggle did not re-send: sent=%d", sent)
	}
	machineInfoMu.Lock()
	got := machineInfoCache.Capabilities.PermissionModes
	machineInfoMu.Unlock()
	if got == nil || !got.RemoteAllowed {
		t.Fatalf("cached capability = %+v", got)
	}
}

/* ---------------- config + tray ---------------- */

func TestToggleRemotePermissionModes(t *testing.T) {
	prevConfirm, prevErr, prevRefresh := confirmRemotePermissionModes, showRemotePermissionModesError, refreshPermissionModesAfterToggle
	t.Cleanup(func() {
		confirmRemotePermissionModes, showRemotePermissionModesError, refreshPermissionModesAfterToggle = prevConfirm, prevErr, prevRefresh
	})
	refreshed := 0
	refreshPermissionModesAfterToggle = func(*Config) { refreshed++ }
	showRemotePermissionModesError = func(string) {}

	path := filepath.Join(t.TempDir(), "config.json")
	cfg := &Config{}
	checked := false
	box := trayCheckbox{check: func() { checked = true }, uncheck: func() { checked = false }}

	// Declined: stays off, nothing saved.
	confirmRemotePermissionModes = func() bool { return false }
	toggleRemotePermissionModes(cfg, path, false, box)
	if cfg.IsRemotePermissionModesAllowed() || checked || refreshed != 0 {
		t.Fatal("a declined confirmation turned the setting on")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a declined confirmation saved the config")
	}

	// Confirmed: on, saved, re-reported.
	confirmRemotePermissionModes = func() bool { return true }
	toggleRemotePermissionModes(cfg, path, false, box)
	if !cfg.IsRemotePermissionModesAllowed() || !checked || refreshed != 1 {
		t.Fatal("a confirmed toggle did not turn the setting on")
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), `"allow_remote_permission_modes": true`) {
		t.Fatalf("saved config = %s", b)
	}

	// Off: no confirmation, applied at once, saved.
	confirmRemotePermissionModes = func() bool { t.Fatal("turning off must not ask"); return false }
	toggleRemotePermissionModes(cfg, path, true, box)
	if cfg.IsRemotePermissionModesAllowed() || checked || refreshed != 2 {
		t.Fatal("turning off did not apply")
	}
	b, _ = os.ReadFile(path)
	if !strings.Contains(string(b), `"allow_remote_permission_modes": false`) {
		t.Fatalf("the lock-down must be saved as an explicit false (absent reads as on): %s", b)
	}
}

// A level below full auto is a ceiling on the device's own answers: no turn's
// autoAllow (the START's default, a SEND, a later SEND) makes this device answer
// a prompt itself. Full auto and an absent level keep today's chat auto-allow.
func TestClaudeApproval_PermissionLevelCapsDeviceAutoAllow(t *testing.T) {
	for _, tc := range []struct {
		level  string
		answer bool
	}{
		{"", true},
		{permissionModeFullAuto, true},
		{permissionModeAutoEdits, false},
		{permissionModeAsk, false},
	} {
		a := newClaudeApprovalState(true, claudeApprovalAutoAllow).withPermissionLevel(tc.level)
		a.beginTurn(claudeTurnApproval{Disposition: claudeApprovalAutoAllow, InstructionID: "chat-1"})
		if got := a.decide() != nil; got != tc.answer {
			t.Fatalf("level %q, first turn: answered=%v, want %v", tc.level, got, tc.answer)
		}
		a.settle()
		a.beginTurn(claudeTurnApproval{Disposition: claudeApprovalAutoAllow, InstructionID: "chat-2"})
		if got := a.decide() != nil; got != tc.answer {
			t.Fatalf("level %q, later turn: answered=%v, want %v", tc.level, got, tc.answer)
		}
		a.settle()
		if got := a.decide() != nil; got != tc.answer {
			t.Fatalf("level %q, idle: answered=%v, want %v", tc.level, got, tc.answer)
		}
	}
}

// End to end: a chat START (approvalDefault autoAllow) whose signed level is ask
// or autoEdits launches with the stdio prompt tool and leaves its prompts for a
// person, with or without the local OK (a lowering always applies).
func TestClaudeNativeLifecycle_SignedAskLevelNeverAnsweredByDevice(t *testing.T) {
	skipIfUnsupportedOS(t)
	for _, level := range []string{permissionModeAsk, permissionModeAutoEdits} {
		for _, remote := range []bool{true, false} {
			tmpDir := installMockClaude(t, "claude-native-ask")
			m := NewClaudeNativeManager(permCfg(remote))
			id := fmt.Sprintf("claude-perm-%s-%v-%d", level, remote, time.Now().UnixNano())
			var c capturedFrames
			err := m.StartForAgentWithApproval("", id, tmpDir, []string{"--permission-prompt-tool", "stdio"}, "list files", "ws", "uid",
				claudeStartApproval{Default: claudeApprovalAutoAllow, InstructionID: "chat-1", PermissionMode: level}, c.publish, nil)
			if err != nil {
				t.Fatalf("%s/%v Start: %v", level, remote, err)
			}
			prompt := c.waitFor(t, "the chat turn's prompt", outputHas(`"req_1"`))
			if prompt.AutoApproval != nil {
				t.Fatalf("%s/%v: the device answered a prompt the level says a person answers: %+v", level, remote, prompt.AutoApproval)
			}
			session := m.Get(id)
			deadline := time.Now().Add(5 * time.Second)
			for session.pendingApprovals.Load() != 1 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if session.pendingApprovals.Load() != 1 {
				t.Fatalf("%s/%v: the prompt is not waiting on a person", level, remote)
			}
			if d := session.approvals.decide(); d != nil {
				t.Fatalf("%s/%v: state would answer: %+v", level, remote, d)
			}
			_ = m.End(id)
		}
	}
}

// A signed full auto keeps today's chat auto-allow on a prompt-tool launch even
// without the local OK: the device already answers those prompts with no level,
// so the cap is the signed level, never its min with the built-in.
func TestClaudeDeviceAutoAllowCap_ReadsTheSignedLevel(t *testing.T) {
	for signed, want := range map[string]string{
		"":                      "",
		permissionModeFullAuto:  permissionModeFullAuto,
		permissionModeAutoEdits: permissionModeAutoEdits,
		permissionModeAsk:       permissionModeAsk,
		"bogus":                 permissionModeAsk,
	} {
		if got := claudeDeviceAutoAllowCap(signed); got != want {
			t.Fatalf("cap(%q) = %q, want %q", signed, got, want)
		}
		if got, wantAllow := permissionModeAllowsDeviceAutoAllow(claudeDeviceAutoAllowCap(signed)), want == "" || want == permissionModeFullAuto; got != wantAllow {
			t.Fatalf("allows(%q) = %v, want %v", signed, got, wantAllow)
		}
	}
}

// A level that asks carries its own ask rules, so an allow rule in the
// person's settings files (Bash(*), Edit(*)) cannot let an action through
// unasked: Claude checks deny > ask > allow (dev test 2026-12-02).
func TestClaudePermission_AskRulesOverridePersonalAllowRules(t *testing.T) {
	settingsOf := func(got []string) string {
		t.Helper()
		value, n := "", 0
		for i, a := range got {
			if a == "--settings" && i+1 < len(got) {
				value, n = got[i+1], n+1
			}
			if strings.HasPrefix(a, "--settings=") {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("want exactly one --settings, got %d in %v", n, got)
		}
		return value
	}
	asked := func(settings string) map[string]bool {
		t.Helper()
		var parsed struct {
			Permissions struct {
				Ask []string `json:"ask"`
			} `json:"permissions"`
		}
		if err := json.Unmarshal([]byte(settings), &parsed); err != nil {
			t.Fatalf("--settings is not JSON: %v (%s)", err, settings)
		}
		out := map[string]bool{}
		for _, r := range parsed.Permissions.Ask {
			out[r] = true
		}
		return out
	}
	// ask: commands and edits; a caller's own --settings is replaced.
	got, _, err := claudePermissionArgsFor(permCfg(true), []string{"--permission-prompt-tool", "stdio", "--settings", `{"permissions":{"allow":["Bash(*)"]}}`, "--settings=x.json"}, permissionModeAsk)
	if err != nil {
		t.Fatal(err)
	}
	rules := asked(settingsOf(got))
	for _, tool := range []string{"Bash", "Edit", "Write", "NotebookEdit", "WebFetch", "mcp__*"} {
		if !rules[tool] {
			t.Fatalf("ask must put an ask rule on %s: %v", tool, got)
		}
	}
	if rules["Read"] || rules["*"] {
		t.Fatalf("ask must not ask about reads: %v", got)
	}
	// autoEdits: commands asked, edits not.
	got, _, err = claudePermissionArgsFor(permCfg(true), []string{"--permission-prompt-tool", "stdio"}, permissionModeAutoEdits)
	if err != nil {
		t.Fatal(err)
	}
	rules = asked(settingsOf(got))
	if !rules["Bash"] || rules["Edit"] || rules["Write"] {
		t.Fatalf("autoEdits ask rules = %v", rules)
	}
	// full auto and no level: no rules added, a caller's --settings kept.
	for _, signed := range []string{permissionModeFullAuto, ""} {
		got, _, err = claudePermissionArgsFor(permCfg(true), []string{"--settings", "mine.json", "hi"}, signed)
		if err != nil || !argsContainPair(got, "--settings", "mine.json") || strings.Contains(strings.Join(got, " "), `"ask"`) {
			t.Fatalf("signed %q argv = %v %v", signed, got, err)
		}
	}
}

/* ---------------- the local switch: on by default, off restricts alike ---------------- */

func TestRemotePermissionModes_DefaultOnAndExplicitOffKept(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) string {
		path := filepath.Join(dir, "config.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// A fresh install keeps DefaultConfig() without a LoadConfig.
	fresh := DefaultConfig()
	if !fresh.IsRemotePermissionModesAllowed() || fresh.AllowRemotePermissionModes == nil || !*fresh.AllowRemotePermissionModes {
		t.Fatal("a fresh install must start with the setting ON")
	}
	cfg, err := LoadConfig(write(`{"command_secret":"s"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IsRemotePermissionModesAllowed() {
		t.Fatal("an absent setting must read as ON (the default)")
	}
	cfg, err = LoadConfig(write(`{"command_secret":"s","allow_remote_permission_modes":false}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IsRemotePermissionModesAllowed() {
		t.Fatal("an explicit false is the person's lock-down and must be kept")
	}
	// The lock-down survives a save and a reload (false is written, not omitted).
	path := filepath.Join(dir, "config.json")
	if err := cfg.MutateAndSave(path, func() {}); err != nil {
		t.Fatal(err)
	}
	if cfg, err = LoadConfig(path); err != nil || cfg.IsRemotePermissionModesAllowed() {
		t.Fatalf("lock-down lost across a save: allowed=%v err=%v", cfg.IsRemotePermissionModesAllowed(), err)
	}
}

func TestRemotePermissionModesOff_EveryAskingPathAsks(t *testing.T) {
	off := permCfg(false)
	off.EnableGrokAlwaysApprove = true
	for _, p := range []*acpAgentProfile{grokACPProfile} {
		if got := acpStartPermissionMode(off, p, "fullAuto"); got != "ask" {
			t.Errorf("%s ACP start with the switch off = %q, want ask", p.cliAgentID, got)
		}
	}
	// Claude Code on its asking launch (the prompt tool the server adds once
	// this computer reports ask) asks; a launch with no channel keeps running.
	asking := []string{"--permission-prompt-tool", "stdio"}
	if got := effectivePermissionMode(off, "claudeCode", "fullAuto", claudeBuiltInPermissionMode(asking)); got != "ask" {
		t.Errorf("claude chat launch with the switch off = %q, want ask", got)
	}
	if got := effectivePermissionMode(off, "claudeCode", "fullAuto", claudeBuiltInPermissionMode(nil)); got != "fullAuto" {
		t.Errorf("claude unattended launch with the switch off = %q, want fullAuto (Ship keeps running)", got)
	}
	// On: the signed level applies.
	if got := acpStartPermissionMode(permCfg(true), grokACPProfile, "fullAuto"); got != "fullAuto" {
		t.Errorf("grok ACP start with the switch on = %q, want fullAuto", got)
	}
}
