package main

// Claude Code: interrupt a RUNNING turn without ending the session
// (claude_native_interrupt, shared-constants sessionTurnInterrupt.js).
//
// Sends one stream-json control_request on the session's stdin:
//
//	{"type":"control_request","request_id":"aix-interrupt-<id>",
//	 "request":{"subtype":"interrupt"}}
//
// The `aix-interrupt-` request id belongs to the device: readStream swallows
// its control_response (consumeInterruptResponse) so it is never forwarded to
// the chat transcript and never clears turnSettled. When no turn is running
// (turnSettled == true) or the session has already ended, Interrupt is a
// no-op.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

const (
	// claudeNativeInterruptCommandType mirrors terminal-service
	// CLAUDE_NATIVE_INTERRUPT_COMMAND_TYPE.
	claudeNativeInterruptCommandType = "claude_native_interrupt"

	// claudeInterruptRequestIDPrefix mirrors shared-constants
	// SESSION_TURN_INTERRUPT_REQUEST_ID_PREFIX.
	claudeInterruptRequestIDPrefix = "aix-interrupt-"

	// claudeTurnInterruptMinClaudeVersion mirrors shared-constants
	// SESSION_TURN_INTERRUPT_MIN_CLI_VERSION.claudeCode.
	claudeTurnInterruptMinClaudeVersion = "2.1.330"
)

var claudeInterruptIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{4,128}$`)

type claudeInterruptInput struct {
	InterruptID string `json:"interruptId"`
}

type claudeInterruptRequest struct {
	Subtype string `json:"subtype"`
}

// claudeTurnInterruptCertified reports whether a Claude CLI version
// (major.minor.patch) meets claudeTurnInterruptMinClaudeVersion.
func claudeTurnInterruptCertified(version string) bool {
	return version != "" && compareSemver(version, claudeTurnInterruptMinClaudeVersion) >= 0
}

// claudeTurnInterruptSupported reports whether the installed Claude CLI meets
// the certified minimum for in-place turn interrupts.
func claudeTurnInterruptSupported() bool {
	return claudeTurnInterruptCertified(liveFollowUpInstalledVersion(claudeCodeCliAgentID))
}

// parseClaudeInterruptInput decodes a claude_native_interrupt command's input:
// one closed JSON object carrying a well-formed interruptId.
func parseClaudeInterruptInput(raw string) (claudeInterruptInput, error) {
	var in claudeInterruptInput
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return claudeInterruptInput{}, fmt.Errorf("interrupt input is not a valid object: %w", err)
	}
	if dec.More() {
		return claudeInterruptInput{}, fmt.Errorf("interrupt input carries more than one object")
	}
	if !claudeInterruptIDPattern.MatchString(in.InterruptID) {
		return claudeInterruptInput{}, fmt.Errorf("interruptId is missing or malformed")
	}
	return in, nil
}

// claudeInterruptRequestLine builds the single NDJSON control_request line
// asking Claude Code to interrupt the current turn.
func claudeInterruptRequestLine(interruptID string) (string, error) {
	if !claudeInterruptIDPattern.MatchString(interruptID) {
		return "", fmt.Errorf("interruptId is missing or malformed")
	}
	frame := claudeControlRequestFrame{
		Type:      "control_request",
		RequestID: claudeInterruptRequestIDPrefix + interruptID,
		Request:   claudeInterruptRequest{Subtype: "interrupt"},
	}
	raw, err := json.Marshal(frame)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// consumeInterruptResponse reports whether a stdout line is the
// control_response to one of the device's own turn-interrupt requests (its
// request_id carries claudeInterruptRequestIDPrefix). Such a line is dropped
// and never forwarded to the chat transcript, and never touches turnSettled.
func (s *ClaudeNativeSession) consumeInterruptResponse(line string) bool {
	if !strings.Contains(line, claudeInterruptRequestIDPrefix) {
		return false
	}
	var frame struct {
		Type     string `json:"type"`
		Response struct {
			RequestID string `json:"request_id"`
		} `json:"response"`
	}
	if err := json.Unmarshal([]byte(line), &frame); err != nil {
		return false
	}
	return frame.Type == "control_response" &&
		strings.HasPrefix(frame.Response.RequestID, claudeInterruptRequestIDPrefix)
}

// Interrupt asks a running Claude session to halt its current turn while
// keeping the session alive for subsequent turns. It is a no-op when the
// session is absent, ended, or currently idle (turnSettled == true).
//
// Each interruptID acts at most once per session: Pub/Sub can redeliver a Stop
// after the turn it named has settled and a follow-up has started. The id is
// consumed even when the session is idle, because that Stop's redelivery would
// otherwise stop the next turn.
func (m *ClaudeNativeManager) Interrupt(id, interruptID string) error {
	line, err := claudeInterruptRequestLine(interruptID)
	if err != nil {
		return err
	}
	session := m.Get(id)
	if session == nil || session.Status() == "ended" {
		return nil
	}
	session.stdinMu.Lock()
	defer session.stdinMu.Unlock()
	if session.Status() == "ended" || !session.consumeInterruptLocked(interruptID) || session.turnSettled.Load() {
		return nil
	}
	if v := session.launchedVersion; v != "" && !claudeTurnInterruptCertified(v) {
		return fmt.Errorf("this session's claude %s predates the certified %s", v, claudeTurnInterruptMinClaudeVersion)
	}
	return writeClaudeControlLocked(session, line)
}

// consumeInterruptLocked records interruptID and reports whether this is its
// first delivery to the session (caller holds stdinMu).
func (s *ClaudeNativeSession) consumeInterruptLocked(interruptID string) bool {
	if _, seen := s.consumedInterrupts[interruptID]; seen {
		return false
	}
	if s.consumedInterrupts == nil {
		s.consumedInterrupts = make(map[string]struct{})
	}
	s.consumedInterrupts[interruptID] = struct{}{}
	return true
}
