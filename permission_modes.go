// File: permission_modes.go
// -----------------------------------------------------------------------------
// Coding agent permission modes (local/documents/features/terminal/
// CODING_AGENT_PERMISSION_MODES.md): how much a coding agent on this computer
// may do without asking, chosen per computer and per agent by its owner on the
// web, and signed into every start command as `permissionMode`.
//
//	ask        the agent asks before each edit or command
//	autoEdits  file edits in the working folder go through; the rest asks
//	fullAuto   nothing asks
//
// THE LOCAL SWITCH (plan §5; owner decisions 2026-12-01 and 2026-12-02).
// "Allow AI Expedite to set permission modes" (tray menu, config.json
// `allow_remote_permission_modes`) is ON by default: the level chosen on the
// web applies as signed, and the web default is full auto, so a computer
// starts permissive. A person locks one agent down on the web, or every agent
// at once by turning the switch OFF here. While it is off every coding agent
// asks alike on the paths a person drives: this app reports `ask` as each
// agent's level (capabilities.permissionModes.builtIn), so the server launches
// chat and voice sessions on their asking channel, and the level applied here
// is
//
//	min(signed level, this launch's asking level)
//
// A launch with no channel to ask on (an unattended Ship run) keeps running
// as it always has: the level never stops unattended work. A LOWERING
// (towards ask) is always honoured, switch on or off.
//
// A start that carries no `permissionMode` (an older terminal-service) keeps
// today's behaviour exactly: every mapping below is a no-op for "".
//
// Caller-supplied bypass flags stay stripped or refused on every path; only the
// signed `permissionMode` can raise a level.
//
// Level codes are shared-constants CODING_AGENT_PERMISSION_MODES
// (codingAgentPermissions.js). Contract-pinned by permission_modes_test.go.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"cloud.google.com/go/pubsub/v2"
)

// Wire values mirrored from shared-constants codingAgentPermissions.js.
const (
	permissionModeAsk       = "ask"
	permissionModeAutoEdits = "autoEdits"
	permissionModeFullAuto  = "fullAuto"

	// CODING_AGENT_PERMISSION_CAPABILITY_VERSION.
	permissionModesCapabilityVersion = 1

	// The refusal of a start whose level asks on a launch path that has no way
	// to ask a person (plan §4). Never silently run without asking.
	permissionNoApprovalChannelErrorCode = "CODING_AGENT_PERMISSION_NO_APPROVAL_CHANNEL"
)

// permissionModeOrder is least to most permissive; the rank is the only
// ordering anyone may use.
var permissionModeOrder = []string{permissionModeAsk, permissionModeAutoEdits, permissionModeFullAuto}

// permissionModeLevels are the levels each CLI really has (shared-constants
// CODING_AGENT_PERMISSION_LEVELS). An agent absent here offers ask and full
// auto only.
var permissionModeLevels = map[string][]string{
	claudeCodeCliAgentID:  {permissionModeAsk, permissionModeAutoEdits, permissionModeFullAuto},
	codexCliAgentID:       {permissionModeAsk, permissionModeAutoEdits, permissionModeFullAuto},
	grokCliAgentID:        {permissionModeAsk, permissionModeFullAuto},
	antigravityCliAgentID: {permissionModeAsk, permissionModeAutoEdits, permissionModeFullAuto},
	opencodeCliAgentID:    {permissionModeAsk, permissionModeAutoEdits, permissionModeFullAuto},
	museCodeCliAgentID:    {permissionModeAsk, permissionModeFullAuto},
}

// permissionModeRank is a level's rank, or -1 for anything that is not one.
func permissionModeRank(mode string) int {
	for i, m := range permissionModeOrder {
		if m == mode {
			return i
		}
	}
	return -1
}

// minPermissionMode is the less permissive of two levels; an unknown value
// counts as ask.
func minPermissionMode(a, b string) string {
	ra, rb := permissionModeRank(a), permissionModeRank(b)
	if ra < 0 || rb < 0 {
		return permissionModeAsk
	}
	if ra <= rb {
		return a
	}
	return b
}

// resolvePermissionModeForAgent is the device half of the shared resolver: a
// level the agent does not offer steps DOWN to the nearest one it does, and a
// value that is not a level code is ask. Never up.
func resolvePermissionModeForAgent(cliAgent, mode string) string {
	rank := permissionModeRank(mode)
	if rank < 0 {
		return permissionModeAsk
	}
	levels, ok := permissionModeLevels[cliAgent]
	if !ok {
		levels = []string{permissionModeAsk, permissionModeFullAuto}
	}
	for r := rank; r >= 0; r-- {
		if containsString(levels, permissionModeOrder[r]) {
			return permissionModeOrder[r]
		}
	}
	return permissionModeAsk
}

// remotePermissionModesAllowed is the local OK: the person's tray setting, and
// only on a computer that holds the secret to check the level's signature with.
// Without it a level may only lower.
func remotePermissionModesAllowed(cfg *Config) bool {
	return cfg != nil && cfg.CommandSecret != "" && cfg.IsRemotePermissionModesAllowed()
}

// effectivePermissionMode is THE decision every launch path acts on: the level
// to apply for a start that carried `signed`, on a path whose built-in level is
// builtIn.
//
//   - "" when the start carried no level: the caller keeps today's behaviour.
//   - remote modes allowed: the signed level (stepped down to what the agent
//     offers).
//   - otherwise min(signed, builtIn). An unknown built-in ("", Codex's
//     app-server, whose policy comes from the person's own Codex config) can
//     only be lowered to the floor: ask applies, anything else returns "" and
//     the path keeps today's behaviour.
func effectivePermissionMode(cfg *Config, cliAgent, signed, builtIn string) string {
	if signed == "" {
		return ""
	}
	level := resolvePermissionModeForAgent(cliAgent, signed)
	if remotePermissionModesAllowed(cfg) {
		return level
	}
	if permissionModeRank(builtIn) < 0 {
		if level == permissionModeAsk {
			return level
		}
		return ""
	}
	return resolvePermissionModeForAgent(cliAgent, minPermissionMode(level, builtIn))
}

// grokBuiltInPermissionMode is Grok's own behaviour: it asks unless the person
// opted this computer into enable_grok_always_approve.
func grokBuiltInPermissionMode(cfg *Config) string {
	if cfg != nil && cfg.EnableGrokAlwaysApprove {
		return permissionModeFullAuto
	}
	return permissionModeAsk
}

// claudeBuiltInPermissionMode is Claude Code's own behaviour on a launch: full
// auto (--dangerously-skip-permissions), except a launch that names the stdio
// permission-prompt tool (a voice relay), which asks.
func claudeBuiltInPermissionMode(args []string) string {
	built, _ := buildClaudeInteractiveArgs(args)
	if claudeLaunchAsksEachAction(built) {
		return permissionModeAsk
	}
	return permissionModeFullAuto
}

/* --------------------------------------------------------------------------
   The refusal: a level that asks on a path that cannot ask
   -------------------------------------------------------------------------- */

// permissionModeError refuses a start (CODING_AGENT_PERMISSION_NO_APPROVAL_CHANNEL).
type permissionModeError struct {
	Code    string
	Message string
}

func (e *permissionModeError) Error() string { return e.Message }

// permissionModeErrorFrom finds a *permissionModeError in err's chain.
func permissionModeErrorFrom(err error) *permissionModeError {
	var typed *permissionModeError
	if errors.As(err, &typed) {
		return typed
	}
	return nil
}

func newNoApprovalChannelError(agentName, level, path string) *permissionModeError {
	return &permissionModeError{
		Code: permissionNoApprovalChannelErrorCode,
		Message: fmt.Sprintf("%s is set to %q on this computer, but %s has no way to ask a person before it acts, so it was not started (it never runs without asking when it should ask)",
			agentName, level, path),
	}
}

// oneShotPermissionRefusal refuses a one-shot start (one CLI child per turn,
// with nothing that can carry a question back) whose level asks: those paths
// run their CLI with approvals off, so they can honour only full auto.
func oneShotPermissionRefusal(cfg *Config, cliAgent, agentName, signed string) error {
	level := effectivePermissionMode(cfg, cliAgent, signed, permissionModeFullAuto)
	if level == "" || level == permissionModeFullAuto {
		return nil
	}
	return newNoApprovalChannelError(agentName, level, "its one-shot launch here")
}

// oneShotStartPermissionAgent names the agent of a one-shot native START type
// ("" for every other command).
func oneShotStartPermissionAgent(cmdType string) (cliAgent, agentName string) {
	switch cmdType {
	case "antigravity_native_start":
		return antigravityCliAgentID, "Antigravity"
	case "opencode_native_start":
		return opencodeCliAgentID, "OpenCode"
	case "musecode_native_start":
		return museCodeCliAgentID, "Muse Code"
	}
	return "", ""
}

// sessionStartPermissionAgent names the agent a generic session_start runs
// ("" for a command that is no coding agent).
func sessionStartPermissionAgent(command string) (cliAgent, agentName string) {
	switch {
	case isClaudeCommand(command):
		return claudeCodeCliAgentID, "Claude Code"
	case isCodexCommand(command):
		return codexCliAgentID, "Codex"
	case isGrokCommand(command):
		return grokCliAgentID, "Grok Build"
	case isAntigravityCommand(command):
		return antigravityCliAgentID, "Antigravity"
	case isOpenCodeCommand(command):
		return opencodeCliAgentID, "OpenCode"
	case isMuseCodeCommand(command):
		return museCodeCliAgentID, "Muse Code"
	}
	return "", ""
}

// sessionStartPermissionLevel is the level a generic session_start of a coding
// agent runs at, or a refusal when its launch cannot honour it. "" is a start
// that carried none (an unattended run below full auto, or an older server) and
// one that is no coding agent: the agent's built-in launch, unchanged. The
// signature covers that absence too: removing a signed level breaks it.
func sessionStartPermissionLevel(cfg *Config, command string, args []string, tty bool, signed string) (string, error) {
	if tty && isPTYEligibleCommand(command, args) {
		return ptyStartPermissionLevel(cfg, signed)
	}
	agent, name := sessionStartPermissionAgent(command)
	switch agent {
	case "":
		return "", nil
	case claudeCodeCliAgentID:
		return effectivePermissionMode(cfg, agent, signed, claudeBuiltInPermissionMode(args)), nil
	case grokCliAgentID:
		return effectivePermissionMode(cfg, agent, signed, grokBuiltInPermissionMode(cfg)), nil
	case codexCliAgentID:
		return effectivePermissionMode(cfg, agent, signed, permissionModeFullAuto), nil
	}
	// Antigravity, OpenCode and Muse Code run one-shot here with their approvals
	// off: only full auto can be honoured.
	return "", oneShotPermissionRefusal(cfg, agent, name, signed)
}

// ptyStartPermissionLevel is sessionStartPermissionLevel for a start in a
// terminal (tty), which only Antigravity has (ptyEligibleAgents). Its one-shot
// shape there turns Antigravity's approvals off, and `tty` is not among the
// fields every server signs, so tty must never be what turns them off: the start
// needs a SIGNED full auto, on a computer whose person lets the web set levels.
func ptyStartPermissionLevel(cfg *Config, signed string) (string, error) {
	if signed == "" {
		return "", &permissionModeError{
			Code: permissionNoApprovalChannelErrorCode,
			Message: "Antigravity was not started in a terminal: it would run there without asking, " +
				"and this start carries no permission level that allows it",
		}
	}
	level := effectivePermissionMode(cfg, antigravityCliAgentID, signed, permissionModeAsk)
	if level != permissionModeFullAuto {
		return "", newNoApprovalChannelError("Antigravity", level, "its terminal launch here")
	}
	return level, nil
}

/* --------------------------------------------------------------------------
   Claude Code
   -------------------------------------------------------------------------- */

// isClaudePermissionPostureFlag reports a caller flag that sets Claude's
// permission posture. When a start carries a level, the level alone decides
// it, so these never pass.
func isClaudePermissionPostureFlag(arg string) (drop bool, takesValue bool) {
	switch arg {
	case "--dangerously-skip-permissions", "--allow-dangerously-skip-permissions":
		return true, false
	case "--permission-mode":
		return true, true
	}
	if strings.HasPrefix(arg, "--permission-mode=") || strings.HasPrefix(arg, "--dangerously-skip-permissions=") {
		return true, false
	}
	return false, false
}

// claudeAskRuleTools are the tools a level that asks puts an `ask` rule on.
// Claude checks rules deny > ask > allow across every settings source, so an
// ask rule here wins over an allow rule in the person's own settings files
// (`Bash(*)`, `Edit(*)`, `Write(*)` in ~/.claude/settings.json let every edit
// and command through at "Ask before changes" in the 2026-12-02 dev test:
// `--permission-mode default` overrides only `defaultMode`, never allow
// rules). Read-only tools are left alone, as in Claude's own default mode.
var (
	claudeAskRuleCommandTools = []string{"Bash", "WebFetch", "WebSearch", "mcp__*"}
	claudeAskRuleEditTools    = []string{"Edit", "Write", "NotebookEdit"}
)

// claudeAskRulesSettings is the `--settings` JSON for a level that asks:
// commands, web and MCP tools always; file edits too at ask (autoEdits lets
// them through, which is that level's meaning).
func claudeAskRulesSettings(level string) string {
	tools := append([]string{}, claudeAskRuleCommandTools...)
	if level != permissionModeAutoEdits {
		tools = append(tools, claudeAskRuleEditTools...)
	}
	quoted := make([]string, len(tools))
	for i, t := range tools {
		quoted[i] = fmt.Sprintf("%q", t)
	}
	return `{"permissions":{"ask":[` + strings.Join(quoted, ",") + `]}}`
}

// isClaudeSettingsFlag reports a caller `--settings` (the level's own ask
// rules replace it at a level that asks: Claude takes one).
func isClaudeSettingsFlag(arg string) (drop bool, takesValue bool) {
	if arg == "--settings" {
		return true, true
	}
	return strings.HasPrefix(arg, "--settings="), false
}

// applyClaudePermissionMode rewrites a built Claude interactive argv
// (buildClaudeInteractiveArgs) for level ("" = unchanged):
//
//	fullAuto   --dangerously-skip-permissions (unless the start names the
//	           stdio prompt tool, which wins and keeps every action asked)
//	autoEdits  --permission-mode acceptEdits, and the stdio prompt tool for the rest
//	ask        --permission-mode default (overriding a settings-file
//	           defaultMode), and the stdio prompt tool for everything
//
// ask and autoEdits also carry `--settings` with ask rules
// (claudeAskRulesSettings), so the person's own allow rules cannot let an
// action through unasked; a caller `--settings` is dropped at those levels.
//
// ask and autoEdits need `--permission-prompt-tool stdio` from the server (the
// approval channel); without it the start is refused, never run unasked.
func applyClaudePermissionMode(built []string, level string) ([]string, error) {
	if level == "" {
		return built, nil
	}
	out := make([]string, 0, len(built)+2)
	for i := 0; i < len(built); i++ {
		drop, takesValue := isClaudePermissionPostureFlag(built[i])
		if !drop && level != permissionModeFullAuto {
			drop, takesValue = isClaudeSettingsFlag(built[i])
		}
		if drop {
			if takesValue && i+1 < len(built) {
				i++
			}
			continue
		}
		out = append(out, built[i])
	}
	switch level {
	case permissionModeFullAuto:
		// A start that names the stdio prompt tool asked for each action to
		// be asked: the prompt tool wins over full auto (terminal-service
		// #572), so no skip flag is added.
		if claudeLaunchAsksEachAction(out) {
			return out, nil
		}
		return append(out, "--dangerously-skip-permissions"), nil
	case permissionModeAutoEdits:
		out = append(out, "--permission-mode", "acceptEdits")
	default:
		// ask names Claude's default mode explicitly: `--permission-mode`
		// overrides `permissions.defaultMode` from the person's settings
		// files, which may say acceptEdits or bypassPermissions and would
		// otherwise let edits or commands run without reaching the prompt.
		out = append(out, "--permission-mode", "default")
	}
	if !claudeLaunchAsksEachAction(out) {
		return nil, newNoApprovalChannelError("Claude Code", level, "this launch (it names no stdio permission-prompt tool)")
	}
	return append(out, "--settings", claudeAskRulesSettings(level)), nil
}

// claudePermissionArgsFor is the Claude argv a START with args and a signed
// level runs, on this computer.
func claudePermissionArgsFor(cfg *Config, args []string, signed string) ([]string, string, error) {
	built, prompt := buildClaudeInteractiveArgs(args)
	level := effectivePermissionMode(cfg, claudeCodeCliAgentID, signed, claudeBuiltInPermissionMode(args))
	out, err := applyClaudePermissionMode(built, level)
	return out, prompt, err
}

// claudeDeviceAutoAllowCap is the ceiling the START's signed level puts on this
// device's own answers to Claude's tool prompts (claude_native_approval.go): the
// signed level stepped down to what Claude offers, "" when none was carried.
// It reads the SIGNED level, not its min with the built-in: answering a chat
// turn's prompts as allow is what this app already does with no level at all,
// so a signed full auto keeps exactly that with or without the local OK, while
// a signed ask or autoEdits is a lowering, and a lowering always applies.
func claudeDeviceAutoAllowCap(signed string) string {
	if signed == "" {
		return ""
	}
	return resolvePermissionModeForAgent(claudeCodeCliAgentID, signed)
}

// permissionModeAllowsDeviceAutoAllow reports whether a session capped at
// level may have this device answer its tool prompts as allow itself (an
// autoAllow chat turn). Only full auto, or no level at all (today's
// behaviour): at ask and autoEdits every prompt that reaches the device is one
// the level says a person must answer, whatever any turn's disposition says.
func permissionModeAllowsDeviceAutoAllow(level string) bool {
	return level == "" || level == permissionModeFullAuto
}

/* --------------------------------------------------------------------------
   Codex
   -------------------------------------------------------------------------- */

// codexPermissionPolicy is the Codex config a level maps to.
func codexPermissionPolicy(level string) (approval, sandbox string) {
	switch level {
	case permissionModeFullAuto:
		return "never", "danger-full-access"
	case permissionModeAutoEdits:
		return "never", "workspace-write"
	default:
		return "on-request", "workspace-write"
	}
}

func codexPermissionOverrides(level string) []string {
	approval, sandbox := codexPermissionPolicy(level)
	return []string{
		"-c", fmt.Sprintf("approval_policy=%q", approval),
		"-c", fmt.Sprintf("sandbox_mode=%q", sandbox),
	}
}

// codexConfigKeySetsPermission reports a `-c key=value` override whose key
// sets the approval policy or the sandbox (top level, or inside a profile).
func codexConfigKeySetsPermission(override string) bool {
	key, _, _ := strings.Cut(override, "=")
	key = strings.ToLower(strings.Trim(strings.TrimSpace(key), `"'`))
	if i := strings.LastIndex(key, "."); i >= 0 {
		key = key[i+1:]
	}
	key = strings.Trim(key, `"'`)
	return key == "approval_policy" || key == "sandbox_mode"
}

// stripCodexPermissionArgs removes every caller token that sets Codex's
// approval policy or sandbox: the bypass and full-auto flags, the sandbox and
// approval flags with their values, and `-c` / `--config` overrides of
// approval_policy / sandbox_mode.
func stripCodexPermissionArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		lower := strings.ToLower(a)
		switch {
		case lower == "--dangerously-bypass-approvals-and-sandbox" || lower == "--full-auto" || lower == "--yolo":
			continue
		case lower == "--sandbox" || lower == "-s" || lower == "--approval-policy" || lower == "--ask-for-approval" || lower == "-a":
			if i+1 < len(args) {
				i++
			}
			continue
		case strings.HasPrefix(lower, "--sandbox=") || strings.HasPrefix(lower, "--approval-policy=") ||
			strings.HasPrefix(lower, "--ask-for-approval="):
			continue
		case lower == "-c" || lower == "--config":
			if i+1 < len(args) && codexConfigKeySetsPermission(args[i+1]) {
				i++
				continue
			}
			out = append(out, a)
			if i+1 < len(args) {
				i++
				out = append(out, args[i])
			}
			continue
		case strings.HasPrefix(lower, "-c=") || strings.HasPrefix(lower, "--config="):
			_, value, _ := strings.Cut(a, "=")
			if codexConfigKeySetsPermission(value) {
				continue
			}
		}
		out = append(out, a)
	}
	return out
}

// applyCodexExecPermissionMode rewrites a built `codex exec` argv
// (buildCodexInteractiveArgs, which forces
// --dangerously-bypass-approvals-and-sandbox) for level ("" = unchanged).
// Full auto keeps that flag; ask and autoEdits replace it with the policy
// overrides, in its place (before any exec subcommand).
func applyCodexExecPermissionMode(built []string, level string) []string {
	if level == "" {
		return built
	}
	pos := -1
	for i, a := range built {
		if a == "--dangerously-bypass-approvals-and-sandbox" {
			pos = i
			break
		}
	}
	insert := []string{"--dangerously-bypass-approvals-and-sandbox"}
	if level != permissionModeFullAuto {
		insert = codexPermissionOverrides(level)
	}
	var head, tail []string
	if pos < 0 {
		// Not the shape the builder makes; lead with exec --json if present.
		head, tail = nil, built
		if len(built) >= 2 && built[0] == "exec" && built[1] == "--json" {
			head, tail = built[:2], built[2:]
		}
	} else {
		head, tail = built[:pos], built[pos+1:]
	}
	out := make([]string, 0, len(built)+len(insert))
	out = append(out, head...)
	out = append(out, insert...)
	out = append(out, stripCodexPermissionArgs(tail)...)
	return out
}

// codexAppServerPermissionArgs is a codex_appserver_start's extra args for a
// signed level on this computer. Codex's app-server has no built-in level of
// ours (the person's own Codex config decides), so without the local OK only
// ask (the floor) applies. The overrides are LAUNCH defaults: each thread's
// own approvalPolicy / sandbox still comes from terminal-service's frames.
func codexAppServerPermissionArgs(cfg *Config, extraArgs []string, signed string) []string {
	level := effectivePermissionMode(cfg, codexCliAgentID, signed, "")
	if level == "" {
		return extraArgs
	}
	out := stripCodexPermissionArgs(extraArgs)
	return append(out, codexPermissionOverrides(level)...)
}

/* --------------------------------------------------------------------------
   ACP / MSP session modes
   -------------------------------------------------------------------------- */

// Antigravity's ACP session mode for autoEdits (agy 1.5.21 advertises
// default / accept-edits / auto / plan; `auto` still asks before
// irreversible actions, so full auto is the launch flag instead) and Muse
// Code's MSP approval mode for full auto.
const (
	antigravityACPModeAcceptEdits = "accept-edits"
	museMSPAllowAllApprovalMode   = "allowAll"
)

// acpPermissionSessionMode is the ONE session mode a selected driver's fence
// lets terminal-service switch to for level, or "" when none: Antigravity's
// `accept-edits` (autoEdits only), Muse Code's `allowAll`. OpenCode's level is
// in its rules (openCodeACPConfigOverlayFor), not a mode; Grok's and
// Antigravity's full auto are in their argv.
func acpPermissionSessionMode(cliAgent, level string) string {
	switch cliAgent {
	case antigravityCliAgentID:
		// Full auto is a launch flag, not a mode (antigravityACPArgs): agy's
		// `auto` mode still asks before irreversible actions, so no mode is
		// admitted at full auto.
		if level == permissionModeAutoEdits {
			return antigravityACPModeAcceptEdits
		}
	case museCodeCliAgentID:
		if level == permissionModeFullAuto {
			return museMSPAllowAllApprovalMode
		}
	}
	return ""
}

/* --------------------------------------------------------------------------
   capabilities.permissionModes
   -------------------------------------------------------------------------- */

// permissionModesCapability is `capabilities.permissionModes`: whether this
// computer applies the web's level as signed, and the level each agent runs
// at on the paths a person drives while it does not.
type permissionModesCapability struct {
	Version       int               `json:"version"`
	RemoteAllowed bool              `json:"remoteAllowed"`
	BuiltIn       map[string]string `json:"builtIn"`
}

// newPermissionModesCapability reports cfg's setting. With the switch off
// every agent's level is ask (owner decision 2026-12-02: off restricts Claude
// Code and Codex like the rest), which is what makes the server launch each
// chat and voice session on its asking channel, and refuse one that has no
// such channel instead of letting it run unasked.
func newPermissionModesCapability(cfg *Config) *permissionModesCapability {
	return &permissionModesCapability{
		Version:       permissionModesCapabilityVersion,
		RemoteAllowed: remotePermissionModesAllowed(cfg),
		BuiltIn: map[string]string{
			claudeCodeCliAgentID:  permissionModeAsk,
			codexCliAgentID:       permissionModeAsk,
			grokCliAgentID:        permissionModeAsk,
			antigravityCliAgentID: permissionModeAsk,
			opencodeCliAgentID:    permissionModeAsk,
			museCodeCliAgentID:    permissionModeAsk,
		},
	}
}

func samePermissionModesCapability(a, b *permissionModesCapability) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Version != b.Version || a.RemoteAllowed != b.RemoteAllowed || len(a.BuiltIn) != len(b.BuiltIn) {
		return false
	}
	for k, v := range a.BuiltIn {
		if b.BuiltIn[k] != v {
			return false
		}
	}
	return true
}

// refreshPermissionModesCapability folds the current setting into the cached
// MachineInfo and sends it now when it changed (the tray toggle, or a driver
// that became runnable), the refreshCLIVersionCapabilities pattern. Reports
// whether anything changed.
func refreshPermissionModesCapability(cfg *Config) bool {
	machineInfoMu.Lock()
	if machineInfoCache == nil || machineInfoCache.Capabilities == nil {
		machineInfoMu.Unlock()
		return false
	}
	current := machineInfoCache.Capabilities
	caps := newPermissionModesCapability(cfg)
	if samePermissionModesCapability(current.PermissionModes, caps) {
		machineInfoMu.Unlock()
		return false
	}
	updated := *machineInfoCache
	updatedCaps := *current
	updatedCaps.PermissionModes = caps
	updated.Capabilities = &updatedCaps
	machineInfoCache = &updated
	machineInfoMu.Unlock()
	fmt.Printf("%s[permissions] remote permission modes allowed=%v, built-in %v%s\n",
		colorCyan, caps.RemoteAllowed, caps.BuiltIn, colorReset)
	if onMachineCapabilityAdded != nil {
		onMachineCapabilityAdded()
	}
	return true
}

/* --------------------------------------------------------------------------
   Dispatch: the START handlers' halves
   -------------------------------------------------------------------------- */

// acpStartPermissionMode is the level an ACP-family START applies ("" keeps
// today's launch). These drivers ask, so with the local switch off every one
// of them asks: Grok's enable_grok_always_approve does not raise it there
// (owner decision 2026-12-02: off restricts every agent the same way).
func acpStartPermissionMode(cfg *Config, p *acpAgentProfile, signed string) string {
	return effectivePermissionMode(cfg, p.cliAgentID, signed, permissionModeAsk)
}

// permissionRefusalPublisher builds the publisher a refused one-shot START's
// ended frame goes through. A var so a test can drive the refusal without a
// Pub/Sub topic.
var permissionRefusalPublisher = newSessionPublishFn

// refuseOneShotStartForPermission refuses a one-shot native START
// (antigravity_native_start, opencode_native_start, musecode_native_start)
// whose level asks, before its manager: an error frame carrying
// CODING_AGENT_PERMISSION_NO_APPROVAL_CHANNEL, then the ended frame that
// releases the cloud-side session and reservation (no local session exists).
// Reports whether it refused.
func refuseOneShotStartForPermission(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, cfg *Config) bool {
	agent, name := oneShotStartPermissionAgent(cmd.Type)
	if agent == "" || cmd.PermissionMode == "" {
		return false
	}
	err := oneShotPermissionRefusal(cfg, agent, name, cmd.PermissionMode)
	if err == nil {
		return false
	}
	typed := permissionModeErrorFrom(err)
	msg := fmt.Sprintf("failed to start %s: %v", strings.TrimSuffix(cmd.Type, "_start"), err)
	fmt.Printf("%s[permissions] %s%s\n", colorYellow, msg, colorReset)
	res := resultMsg{
		ID:          cmd.ID,
		WorkspaceID: cmd.WorkspaceID,
		UID:         cmd.UID,
		Output:      msg,
		Status:      "error",
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		BootID:      agentBootID,
		Type:        rejectionResultType(cmd.Type),
		SessionID:   cmd.SessionID,
		ErrorCode:   typed.Code,
	}
	if perr := publishMsg(ctx, topic, res); perr != nil {
		fmt.Printf("%s[permissions] Failed to publish refusal: %v%s\n", colorRed, perr, colorReset)
	}
	if cmd.SessionID != "" {
		publishTerminalResult(permissionRefusalPublisher(topic, "[permissions]"), resultMsg{
			ID:          cmd.ID,
			WorkspaceID: cmd.WorkspaceID,
			UID:         cmd.UID,
			Output:      msg,
			Status:      "error",
			Ts:          time.Now().UnixMilli(),
			Version:     Version,
			Type:        strings.TrimSuffix(cmd.Type, "_start") + "_ended",
			SessionID:   cmd.SessionID,
			ExitCode:    -1,
		})
	}
	return true
}

/* --------------------------------------------------------------------------
   The tray setting
   -------------------------------------------------------------------------- */

const remotePermissionModesTrayLabel = "Allow AI Expedite to set permission modes"

// remotePermissionModesConfirmText is what the person agrees to before the
// setting turns on.
const remotePermissionModesConfirmText = "This lets the Coding agents settings on the AI Expedite website decide how much each coding agent on this computer (Claude Code, Codex, Grok Build, Antigravity, OpenCode, Muse Code) may do without asking you.\n\n" +
	"If a setting there is \"Full auto\" (the default), the agent will edit files and run commands on this computer WITHOUT asking first.\n\n" +
	"While this is off, every coding agent you start in chat or by voice asks before it changes anything, whatever the website says. Unattended Ship runs keep running.\n\n" +
	"Only turn this on for a computer and an AI Expedite account you trust. Continue?"

// trayCheckbox is the checkbox the toggle updates (a seam for tests).
type trayCheckbox struct{ check, uncheck func() }

// Dialog and log seams, so the toggle is testable without a desktop.
var (
	confirmRemotePermissionModes = func() bool {
		return ShowYesNoDialog(remotePermissionModesTrayLabel+"?", remotePermissionModesConfirmText)
	}
	showRemotePermissionModesError    = func(msg string) { ShowErrorDialog(remotePermissionModesTrayLabel, msg) }
	refreshPermissionModesAfterToggle = func(cfg *Config) { refreshPermissionModesCapability(cfg) }
)

// toggleRemotePermissionModes flips the setting from the tray. Turning it OFF
// fails closed: it applies in memory at once, whether or not the save works.
// Turning it ON asks first and applies only once saved. Either way the
// computer's report is re-sent, so the web shows the level that really
// applies.
func toggleRemotePermissionModes(cfg *Config, path string, checked bool, box trayCheckbox) {
	if checked {
		box.uncheck()
		if err := cfg.MutateAndSave(path, func() {
			cfg.SetRemotePermissionModesAllowed(false)
		}); err != nil {
			fmt.Printf("[permissions] Failed to save config: %v\n", err)
			showRemotePermissionModesError(fmt.Sprintf("The setting is now off, but the change could not be saved:\n\n%v\n\nIt may come back on after a restart.", err))
		}
		LogSecurityEvent(SecEvtRemotePermissionModesDisabled,
			"Allow AI Expedite to set permission modes turned off — every coding agent a person drives asks before it acts")
		refreshPermissionModesAfterToggle(cfg)
		return
	}
	if !confirmRemotePermissionModes() {
		return
	}
	prev := cfg.AllowRemotePermissionModes
	if err := cfg.MutateAndSaveRollback(path, func() {
		allowed := true
		cfg.AllowRemotePermissionModes = &allowed
	}, func() {
		cfg.AllowRemotePermissionModes = prev
	}); err != nil {
		fmt.Printf("[permissions] Failed to save config: %v\n", err)
		showRemotePermissionModesError(fmt.Sprintf("Could not turn the setting on — the config could not be saved:\n\n%v\n\nIt stays off.", err))
		return
	}
	cfg.remotePermissionModes.Store(true)
	box.check()
	LogSecurityEvent(SecEvtRemotePermissionModesEnabled,
		"Allow AI Expedite to set permission modes turned on — the web Settings' levels apply as signed")
	refreshPermissionModesAfterToggle(cfg)
}
