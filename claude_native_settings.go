package main

// Claude Code: change a RUNNING session's effort in place
// (claude_native_settings, session_effort_settings.go).
//
// Two stream-json control requests on the session's own stdin, both
// undocumented and certified per CLI version
// (session_effort_claude_certification_test.go,
// sessionEffortChangeMinClaudeVersion):
//
//	{"type":"control_request","request_id":"aix-settings-<changeId>-apply",
//	 "request":{"subtype":"apply_flag_settings","settings":{"effortLevel":<level>}}}
//	{"type":"control_request","request_id":"aix-settings-<changeId>-get",
//	 "request":{"subtype":"get_settings"}}
//
// The answer is get_settings' `applied.effort`, never an echo of the request.
// The `aix-settings-` request ids are the device's own: readStream hands their
// control_responses to the waiting call and never forwards them to the chat
// (consumeSettingsResponse). Only `effortLevel` is ever sent, and only a level
// of the shared set: no other setting can pass through.

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// claudeSettingsRequestIDPrefix mirrors shared-constants
// SESSION_EFFORT_SETTINGS_REQUEST_ID_PREFIX.
const claudeSettingsRequestIDPrefix = "aix-settings-"

// claudeSettingsAnswerTimeout bounds the whole change (both answers). A var so
// tests need not wait it out.
var claudeSettingsAnswerTimeout = 10 * time.Second

// claudeSessionEffortLevels are the levels Claude's `effortLevel` takes
// (shared-constants' Claude Code scale). Anything else is refused before a
// byte is written.
var claudeSessionEffortLevels = map[string]bool{
	"low": true, "medium": true, "high": true, "xhigh": true, "max": true,
}

// claudeControlAnswer is one control_response to a device settings request.
type claudeControlAnswer struct {
	ok       bool
	errText  string
	response json.RawMessage
}

type claudeControlRequestFrame struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	Request   any    `json:"request"`
}

type claudeApplyFlagSettingsRequest struct {
	Subtype  string `json:"subtype"`
	Settings struct {
		EffortLevel string `json:"effortLevel"`
	} `json:"settings"`
}

type claudeGetSettingsRequest struct {
	Subtype string `json:"subtype"`
}

// claudeSettingsRequestLines returns the two NDJSON lines of one change.
func claudeSettingsRequestLines(changeID, effort string) (applyID, getID, applyLine, getLine string, err error) {
	applyID = claudeSettingsRequestIDPrefix + changeID + "-apply"
	getID = claudeSettingsRequestIDPrefix + changeID + "-get"
	apply := claudeApplyFlagSettingsRequest{Subtype: "apply_flag_settings"}
	apply.Settings.EffortLevel = effort
	a, err := json.Marshal(claudeControlRequestFrame{Type: "control_request", RequestID: applyID, Request: apply})
	if err != nil {
		return "", "", "", "", err
	}
	g, err := json.Marshal(claudeControlRequestFrame{Type: "control_request", RequestID: getID, Request: claudeGetSettingsRequest{Subtype: "get_settings"}})
	if err != nil {
		return "", "", "", "", err
	}
	return applyID, getID, string(a), string(g), nil
}

// awaitSettingsResponse registers a waiter for one device request id. False
// when one is already registered (the same change redelivered while running).
func (s *ClaudeNativeSession) awaitSettingsResponse(requestID string) (chan claudeControlAnswer, bool) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	if s.settingsWaiters == nil {
		s.settingsWaiters = map[string]chan claudeControlAnswer{}
	}
	if _, exists := s.settingsWaiters[requestID]; exists {
		return nil, false
	}
	ch := make(chan claudeControlAnswer, 1)
	s.settingsWaiters[requestID] = ch
	return ch, true
}

func (s *ClaudeNativeSession) dropSettingsWaiter(requestID string, ch chan claudeControlAnswer) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	if s.settingsWaiters[requestID] == ch {
		delete(s.settingsWaiters, requestID)
	}
}

// consumeSettingsResponse reports whether a stdout line is the
// control_response to one of the device's own settings requests (its
// request_id carries claudeSettingsRequestIDPrefix). Such a line is the
// device's alone: it is handed to its waiter, or dropped when that waiter
// already gave up, and never forwarded. Every other line — an approval's
// control_response included — is left for readStream to forward as before.
func (s *ClaudeNativeSession) consumeSettingsResponse(line string) bool {
	if !strings.Contains(line, claudeSettingsRequestIDPrefix) {
		return false
	}
	var frame struct {
		Type     string `json:"type"`
		Response struct {
			Subtype   string          `json:"subtype"`
			RequestID string          `json:"request_id"`
			Response  json.RawMessage `json:"response"`
			Error     any             `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal([]byte(line), &frame); err != nil {
		return false
	}
	if frame.Type != "control_response" || !strings.HasPrefix(frame.Response.RequestID, claudeSettingsRequestIDPrefix) {
		return false
	}
	answer := claudeControlAnswer{ok: frame.Response.Subtype == "success", response: frame.Response.Response}
	if !answer.ok {
		answer.errText = fmt.Sprint(frame.Response.Error)
	}
	s.settingsMu.Lock()
	ch := s.settingsWaiters[frame.Response.RequestID]
	delete(s.settingsWaiters, frame.Response.RequestID)
	s.settingsMu.Unlock()
	if ch != nil {
		ch <- answer // buffered, one answer per waiter
	}
	return true
}

// claudeAppliedEffort reads get_settings' applied effort, defensively:
// `applied.effort` (Claude Code 2.1.330), else `applied.effortLevel`. Empty
// when the answer carries neither as a string.
func claudeAppliedEffort(response json.RawMessage) string {
	var body struct {
		Applied map[string]any `json:"applied"`
	}
	if len(response) == 0 || json.Unmarshal(response, &body) != nil {
		return ""
	}
	for _, key := range []string{"effort", "effortLevel"} {
		if v, ok := body.Applied[key].(string); ok && v != "" {
			return strings.ToLower(strings.TrimSpace(v))
		}
	}
	return ""
}

// SetEffort changes a running session's effort and answers with the level
// get_settings reads back. Refused before anything is written for a bad id or
// level, an unknown or ended session, or a child launched from a `claude`
// older than the certified minimum.
//
// stdinMu is held for the two writes only, so neither can interleave with a
// user turn or an approval answer. It is released before the wait: the same
// stdout reader that delivers the answers can itself need stdinMu (an
// autoAllow turn's approval), and holding it across the wait would deadlock
// that reader against this call until the timeout.
//
// A timeout leaves the session running and reports `timeout`: the change may
// or may not have landed, and terminal-service says so.
func (m *ClaudeNativeManager) SetEffort(id, changeID, effort string) (string, error) {
	if !sessionEffortChangeIDPattern.MatchString(changeID) {
		return "", newEffortChangeError(effortChangeErrInvalidInput, "changeId is missing or malformed")
	}
	if !claudeSessionEffortLevels[effort] {
		return "", newEffortChangeError(effortChangeErrUnsupportedLevel, "effort %q is not a Claude effort level", effort)
	}
	session := m.Get(id)
	if session == nil || session.Status() == "ended" {
		return "", newEffortChangeError(effortChangeErrSessionNotFound, "claude native session %s not found", id)
	}
	if v := session.launchedVersion; v != "" && !claudeSessionEffortChangeCertified(v) {
		return "", newEffortChangeError(effortChangeErrControl, "this session's claude %s predates the certified %s", v, sessionEffortChangeMinClaudeVersion)
	}
	applyID, getID, applyLine, getLine, err := claudeSettingsRequestLines(changeID, effort)
	if err != nil {
		return "", newEffortChangeError(effortChangeErrInvalidInput, "could not compose the settings request: %v", err)
	}
	applyCh, ok := session.awaitSettingsResponse(applyID)
	if !ok {
		return "", newEffortChangeError(effortChangeErrControl, "this change is already in flight")
	}
	defer session.dropSettingsWaiter(applyID, applyCh)
	getCh, ok := session.awaitSettingsResponse(getID)
	if !ok {
		return "", newEffortChangeError(effortChangeErrControl, "this change is already in flight")
	}
	defer session.dropSettingsWaiter(getID, getCh)

	if err := writeClaudeSettingsRequests(session, applyLine, getLine); err != nil {
		return "", err
	}

	deadline := time.NewTimer(claudeSettingsAnswerTimeout)
	defer deadline.Stop()
	var applyAnswer, getAnswer *claudeControlAnswer
	for applyAnswer == nil || getAnswer == nil {
		select {
		case a := <-applyCh:
			applyAnswer = &a
		case g := <-getCh:
			getAnswer = &g
		case <-deadline.C:
			e := newEffortChangeError(effortChangeErrTimeout, "claude did not answer the settings request in time")
			if getAnswer != nil && getAnswer.ok {
				e.effort = claudeAppliedEffort(getAnswer.response)
			}
			return "", e
		}
	}
	applied := ""
	if getAnswer.ok {
		applied = claudeAppliedEffort(getAnswer.response)
	}
	switch {
	case !applyAnswer.ok:
		e := newEffortChangeError(effortChangeErrControl, "claude refused apply_flag_settings: %s", applyAnswer.errText)
		e.effort = applied
		return "", e
	case !getAnswer.ok:
		return "", newEffortChangeError(effortChangeErrControl, "claude refused get_settings: %s", getAnswer.errText)
	case applied == "":
		return "", newEffortChangeError(effortChangeErrControl, "get_settings named no applied effort")
	case applied != effort:
		e := newEffortChangeError(effortChangeErrMismatch, "claude applied %q", applied)
		e.effort = applied
		return "", e
	}
	return applied, nil
}

// writeClaudeSettingsRequests writes both request lines under stdinMu.
func writeClaudeSettingsRequests(session *ClaudeNativeSession, applyLine, getLine string) error {
	session.stdinMu.Lock()
	defer session.stdinMu.Unlock()
	if session.Status() == "ended" {
		return newEffortChangeError(effortChangeErrSessionNotFound, "claude native session %s has ended", session.ID)
	}
	for _, line := range []string{applyLine, getLine} {
		if err := writeClaudeControlLocked(session, line); err != nil {
			return newEffortChangeError(effortChangeErrControl, "%v", err)
		}
	}
	return nil
}
