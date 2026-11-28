package main

// Changing the effort of a coding-agent session that is ALREADY running,
// without restarting it (shared-constants sessionEffortChange.js;
// terminal-service sessionEffortChange.service.js).
//
// terminal-service publishes one signed `<prefix>_settings` session command:
//
//	claude_native_settings       input {"changeId","effort"}
//	                             → the running `claude` process applies it now
//	                               (claude_native_settings.go)
//	antigravity_native_settings  input {"changeId","effortArgs":[flag, level]}
//	opencode_native_settings     → the one-shot manager swaps the stored effort
//	musecode_native_settings       flag; the NEXT turn's process carries it
//
// and the device answers each with ONE `<prefix>_settings_result` frame whose
// `effortChange` is { changeId, effort, appliesFrom, error }. `effort` is what
// is really in force (Claude: its own get_settings read-back, never an echo of
// the request). Nothing here ever starts, restarts or ends a session.
//
// The input is a closed shape (unknown fields refused): no other setting can
// ride along, and the Claude path writes `effortLevel` and nothing else.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"cloud.google.com/go/pubsub/v2"
)

const (
	claudeNativeSettingsCommandType      = "claude_native_settings"
	antigravityNativeSettingsCommandType = "antigravity_native_settings"
	openCodeNativeSettingsCommandType    = "opencode_native_settings"
	museCodeNativeSettingsCommandType    = "musecode_native_settings"

	// sessionSettingsResultSuffix turns a command type into its result type
	// (`claude_native_settings` → `claude_native_settings_result`).
	sessionSettingsResultSuffix = "_result"

	effortAppliesNow      = "now"
	effortAppliesNextTurn = "nextTurn"

	// The device's answer codes (effortChange.error). Empty = applied.
	effortChangeErrInvalidInput     = "invalid_input"
	effortChangeErrSessionNotFound  = "session_not_found"
	effortChangeErrUnsupportedLevel = "unsupported_level"
	effortChangeErrControl          = "control_error"
	effortChangeErrTimeout          = "timeout"
	effortChangeErrMismatch         = "mismatch"
	// Refused before the handler ran (makeRejectionResult): nothing changed.
	effortChangeErrRejected = "rejected"

	// sessionEffortChangeProtocol is DEVICE_RELAY_CAPABILITIES.SESSION_EFFORT_CHANGE's
	// `protocol` (shared-constants SESSION_EFFORT_CHANGE_PROTOCOL).
	sessionEffortChangeProtocol = 1
	// sessionEffortChangeMinClaudeVersion mirrors shared-constants
	// SESSION_EFFORT_CHANGE_MIN_CLI_VERSION.claudeCode: the lowest `claude`
	// whose in-place change was certified live
	// (session_effort_claude_certification_test.go).
	sessionEffortChangeMinClaudeVersion = "2.1.330"
)

// sessionEffortChangeIDPattern mirrors shared-constants SESSION_EFFORT_CHANGE_ID_PATTERN.
var sessionEffortChangeIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// effortLevelWordPattern is shared-constants CLI_EFFORT_LEVEL_REGEX: an effort
// value is a plain lowercase word, never a flag or two tokens.
var effortLevelWordPattern = regexp.MustCompile(`^[a-z]{1,16}$`)

// effortChangeResult is a `<prefix>_settings_result` frame's `effortChange`.
type effortChangeResult struct {
	ChangeID    string `json:"changeId"`
	Effort      string `json:"effort"`
	AppliesFrom string `json:"appliesFrom"`
	Error       string `json:"error"`
}

// effortChangeError is a refusal or failure carrying its answer code. The
// detail is for the local log only; the wire carries the code.
type effortChangeError struct {
	code   string
	detail string
	// effort is the level really in force when it is known (a mismatch, or an
	// apply the CLI refused that get_settings still read back).
	effort string
}

func (e *effortChangeError) Error() string {
	if e.detail == "" {
		return e.code
	}
	return e.code + ": " + e.detail
}

func newEffortChangeError(code, format string, args ...any) *effortChangeError {
	return &effortChangeError{code: code, detail: fmt.Sprintf(format, args...)}
}

// rejectedEffortChange is the `effortChange` of a settings command the device
// refused before its handler ran (stale, signature, rate limit, allowlist):
// nothing changed. The change id is read from the input only when it is
// well-formed, so the backend can settle that change at once rather than wait
// for it to time out; an unreadable input answers with none.
func rejectedEffortChange(cmd commandMsg) *effortChangeResult {
	changeID := ""
	if in, err := parseSessionSettingsInput(cmd.Input); err == nil {
		changeID = in.ChangeID
	}
	return &effortChangeResult{ChangeID: changeID, Error: effortChangeErrRejected}
}

// sessionSettingsInput is the signed `input` of a settings command.
type sessionSettingsInput struct {
	ChangeID   string   `json:"changeId"`
	Effort     string   `json:"effort,omitempty"`
	EffortArgs []string `json:"effortArgs,omitempty"`
}

// isSessionSettingsCommand reports a `<prefix>_settings` command type.
func isSessionSettingsCommand(t string) bool {
	switch t {
	case claudeNativeSettingsCommandType, antigravityNativeSettingsCommandType,
		openCodeNativeSettingsCommandType, museCodeNativeSettingsCommandType:
		return true
	}
	return false
}

// parseSessionSettingsInput decodes a settings command's input: one JSON
// object of exactly the known fields, with a well-formed change id.
func parseSessionSettingsInput(raw string) (sessionSettingsInput, error) {
	var in sessionSettingsInput
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return sessionSettingsInput{}, newEffortChangeError(effortChangeErrInvalidInput, "input is not a settings object: %v", err)
	}
	if dec.More() {
		return sessionSettingsInput{}, newEffortChangeError(effortChangeErrInvalidInput, "input carries more than one object")
	}
	if !sessionEffortChangeIDPattern.MatchString(in.ChangeID) {
		return sessionSettingsInput{}, newEffortChangeError(effortChangeErrInvalidInput, "changeId is missing or malformed")
	}
	return in, nil
}

// launchEffortSetter is a one-shot manager that can swap a session's stored
// effort flag for its next turn.
type launchEffortSetter interface {
	SetLaunchEffort(id string, effortArgs []string) (string, error)
}

// Every one-shot manager must satisfy it.
var (
	_ launchEffortSetter = (*OpenCodeNativeManager)(nil)
	_ launchEffortSetter = (*AntigravityNativeManager)(nil)
	_ launchEffortSetter = (*oneShotNativeManager)(nil)
)

// oneShotEffortSetterFor returns the manager a one-shot settings command
// targets, or nil when it is not initialised (typed-nil safe).
func oneShotEffortSetterFor(cmdType string) launchEffortSetter {
	switch cmdType {
	case antigravityNativeSettingsCommandType:
		if globalAntigravityNativeManager != nil {
			return globalAntigravityNativeManager
		}
	case openCodeNativeSettingsCommandType:
		if globalOpenCodeNativeManager != nil {
			return globalOpenCodeNativeManager
		}
	case museCodeNativeSettingsCommandType:
		if globalMuseCodeNativeManager != nil {
			return globalMuseCodeNativeManager
		}
	}
	return nil
}

// runSessionSettingsCommand applies one settings command and returns its
// answer. Pure of Pub/Sub so it is testable with stub managers.
func runSessionSettingsCommand(cmd commandMsg, claude func(id, changeID, effort string) (string, error), oneShot func(cmdType string) launchEffortSetter) effortChangeResult {
	appliesFrom := effortAppliesNextTurn
	if cmd.Type == claudeNativeSettingsCommandType {
		appliesFrom = effortAppliesNow
	}
	in, err := parseSessionSettingsInput(cmd.Input)
	out := effortChangeResult{ChangeID: in.ChangeID, AppliesFrom: appliesFrom}
	fail := func(err error) effortChangeResult {
		out.Error = effortChangeErrControl
		var e *effortChangeError
		if errors.As(err, &e) {
			out.Error = e.code
			out.Effort = e.effort
		}
		return out
	}
	if err != nil {
		return fail(err)
	}
	if cmd.SessionID == "" {
		return fail(newEffortChangeError(effortChangeErrInvalidInput, "sessionID is required"))
	}
	if cmd.Type == claudeNativeSettingsCommandType {
		if len(in.EffortArgs) > 0 {
			return fail(newEffortChangeError(effortChangeErrInvalidInput, "claude takes an effort level, not argv"))
		}
		if claude == nil {
			return fail(newEffortChangeError(effortChangeErrSessionNotFound, "claude native manager not initialized"))
		}
		applied, err := claude(cmd.SessionID, in.ChangeID, in.Effort)
		if err != nil {
			return fail(err)
		}
		out.Effort = applied
		return out
	}
	if in.Effort != "" {
		return fail(newEffortChangeError(effortChangeErrInvalidInput, "a one-shot kind takes effortArgs, not an effort level"))
	}
	mgr := oneShot(cmd.Type)
	if mgr == nil {
		return fail(newEffortChangeError(effortChangeErrSessionNotFound, "%s manager not initialized", cmd.Type))
	}
	stored, err := mgr.SetLaunchEffort(cmd.SessionID, in.EffortArgs)
	if err != nil {
		return fail(err)
	}
	out.Effort = stored
	return out
}

// sessionSettingsResultMsg is the one answer frame of a settings command.
func sessionSettingsResultMsg(cmd commandMsg, agentID string, res effortChangeResult) resultMsg {
	status := "success"
	output := "effort change " + res.AppliesFrom
	if res.Error != "" {
		status = "error"
		output = "effort change refused: " + res.Error
	}
	r := res
	return resultMsg{
		ID:           cmd.ID,
		WorkspaceID:  cmd.WorkspaceID,
		UID:          cmd.UID,
		AgentID:      agentID,
		Output:       output,
		Status:       status,
		Ts:           time.Now().UnixMilli(),
		Version:      Version,
		Type:         cmd.Type + sessionSettingsResultSuffix,
		SessionID:    cmd.SessionID,
		EffortChange: &r,
	}
}

// handleSessionSettingsCommand runs one settings command and publishes its
// answer. Logs carry the kind, the code and the level only.
func handleSessionSettingsCommand(_ context.Context, topic *pubsub.Publisher, cmd commandMsg, cfg *Config) {
	var claude func(id, changeID, effort string) (string, error)
	if globalClaudeNativeManager != nil {
		claude = globalClaudeNativeManager.SetEffort
	}
	res := runSessionSettingsCommand(cmd, claude, oneShotEffortSetterFor)
	agentID := cmd.AgentID
	if agentID == "" && cfg != nil {
		agentID = cfg.AgentID
	}
	if res.Error != "" {
		logSession(cmd.SessionID, "%s[effort] %s refused: %s%s\n", colorYellow, cmd.Type, res.Error, colorReset)
	} else {
		logSession(cmd.SessionID, "%s[effort] %s: %s from %s%s\n", colorCyan, cmd.Type, res.Effort, res.AppliesFrom, colorReset)
	}
	pubCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := publishMsg(pubCtx, topic, sessionSettingsResultMsg(cmd, agentID, res)); err != nil {
		logSession(cmd.SessionID, "%s[effort] Failed to publish %s result: %v%s\n", colorRed, cmd.Type, err, colorReset)
	}
}

/* --------------------------------------------------------------------------
   One-shot kinds: the next turn's effort flag
   -------------------------------------------------------------------------- */

// launchArgsWithEffort returns a one-shot session's model and effort flags
// with ONLY the effort replaced by effortArgs, in the kind's canonical
// spelling and order (selectLaunch is the kind's own selectNativeLaunchArgs
// walk, so a level it would not keep from a START is not kept here either).
// effortArgs must be exactly [effortFlag, <lowercase word>], what
// shared-constants buildCliEffortArgs composes for that kind. The model flag
// is carried over untouched. Also returns the level now stored.
func launchArgsWithEffort(current, effortArgs []string, selectLaunch func([]string) []string, effortFlag string) ([]string, string, error) {
	if len(effortArgs) != 2 || effortArgs[0] != effortFlag {
		return nil, "", newEffortChangeError(effortChangeErrInvalidInput, "effortArgs must be [%s, <level>]", effortFlag)
	}
	if !effortLevelWordPattern.MatchString(effortArgs[1]) {
		return nil, "", newEffortChangeError(effortChangeErrUnsupportedLevel, "effort level is not a plain lowercase word")
	}
	if kept := selectLaunch(effortArgs); !slices.Equal(kept, effortArgs) {
		return nil, "", newEffortChangeError(effortChangeErrInvalidInput, "effortArgs are not this kind's effort flag")
	}
	// A later occurrence wins in the walk, so appending the new pair replaces
	// the stored effort and nothing else.
	next := selectLaunch(append(slices.Clone(current), effortArgs...))
	if next == nil {
		next = []string{}
	}
	return next, effortArgs[1], nil
}

// setNextLaunchArgs is the body every one-shot manager's SetLaunchEffort
// shares, on the session's own fields (caller holds the session mutex). The
// change is staged in next: the turn now running keeps its own LaunchArgs,
// and the next beginTurn promotes it (promoteNextLaunchArgs).
func setNextLaunchArgs(status string, launch []string, next *[]string, effortArgs []string, selectLaunch func([]string) []string, effortFlag string) (string, error) {
	if status == "ended" {
		return "", newEffortChangeError(effortChangeErrSessionNotFound, "the session has ended")
	}
	base := *next
	if base == nil {
		base = launch
	}
	updated, level, err := launchArgsWithEffort(base, effortArgs, selectLaunch, effortFlag)
	if err != nil {
		return "", err
	}
	*next = updated
	return level, nil
}

// promoteNextLaunchArgs moves a staged change into the flags this turn runs
// with (caller holds the session mutex and its turn lock, inside beginTurn).
func promoteNextLaunchArgs(launch *[]string, next *[]string) {
	if *next != nil {
		*launch = *next
		*next = nil
	}
}

// launchArgsEffort is the value of effortFlag in a session's stored launch
// flags (canonical `flag value` pairs), or "" when it carries none.
func launchArgsEffort(launch []string, effortFlag string) string {
	if effortFlag == "" {
		return ""
	}
	for i := 0; i+1 < len(launch); i += 2 {
		if launch[i] == effortFlag {
			return launch[i+1]
		}
	}
	return ""
}

/* --------------------------------------------------------------------------
   capabilities.sessionEffortChange
   -------------------------------------------------------------------------- */

// sessionEffortChangeCapability is DEVICE_RELAY_CAPABILITIES.SESSION_EFFORT_CHANGE:
// the CLIs whose running session this build can change the effort of.
type sessionEffortChangeCapability = agentListCapability

// newSessionEffortChangeCapability lists Claude Code only when the installed
// `claude` meets the certified minimum (its settings requests are
// undocumented stream-json), and the one-shot kinds always: their change is
// this build's own stored flag.
func newSessionEffortChangeCapability() *sessionEffortChangeCapability {
	agents := []string{}
	if claudeSessionEffortChangeCertified(liveFollowUpInstalledVersion(claudeCodeCliAgentID)) {
		agents = append(agents, claudeCodeCliAgentID)
	}
	agents = append(agents, antigravityCliAgentID, opencodeCliAgentID, museCodeCliAgentID)
	return &sessionEffortChangeCapability{Protocol: sessionEffortChangeProtocol, Agents: agents}
}

// claudeSessionEffortChangeCertified reports whether a Claude version
// (major.minor.patch) meets sessionEffortChangeMinClaudeVersion. Unknown
// fails closed.
func claudeSessionEffortChangeCertified(version string) bool {
	return version != "" && compareSemver(version, sessionEffortChangeMinClaudeVersion) >= 0
}
