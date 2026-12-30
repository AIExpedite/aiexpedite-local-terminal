package main

// claude_auth_detect.go — detect a not-signed-in / not-authorized Claude Code
// from its stream-json stdout so the session can fail fast with an actionable
// message instead of hanging until the 6h stale GC and completing empty.
//
// Why this is needed: for claude specifically the driver strips every
// env-based credential (ANTHROPIC_API_KEY / ANTHROPIC_AUTH_TOKEN /
// CLAUDE_CODE_OAUTH_TOKEN — see sanitizeClaudeChildEnv) to force subscription
// `/login` billing. So an expired or absent `~/.claude/.credentials.json`
// login means the spawned claude launches, emits its `system/init`, and then
// cannot complete a turn. On the stream-json output that surfaces as one of:
//
//   - a `system` / `api_retry` event whose `error` category is an auth class:
//       {"type":"system","subtype":"api_retry","error":"authentication_failed"}
//   - a terminal `result` with is_error carrying the canonical login message:
//       {"type":"result","is_error":true,"result":"Invalid API key · Please run /login"}
//
// The stream parser otherwise discards `system`/`result` events as metadata
// (see extractClaudeFlatEvent), so without this the failure reached the
// orchestrator as empty output with no reason. This is the Claude analogue of
// grok's "not signed in" fail-fast, but proactive: claude tells us the reason.

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"
)

// claudeAuthFailure describes an authentication/login failure Claude Code
// reported on its stream-json stdout.
type claudeAuthFailure struct {
	// Category is the machine-readable reason: the api_retry `error` value
	// ("authentication_failed" / "oauth_org_not_allowed") or "invalid_api_key"
	// synthesised from a terminal result. Surfaced in the fail-fast message.
	Category string
}

// claudeAuthErrorCategories are the `api_retry` error categories that mean
// "cannot authenticate", as opposed to transient classes (rate_limit,
// overloaded, server_error) that a retry can clear and that are handled
// elsewhere. `billing_error` is intentionally excluded — a subscription/credit
// problem is a distinct condition (surfaced by the rate-limit path), not a
// login failure the user fixes with `/login`.
var claudeAuthErrorCategories = map[string]bool{
	"authentication_failed": true,
	"oauth_org_not_allowed": true,
}

// claudeAuthResultMarkers are lowercased substrings that identify an auth
// failure inside a terminal `result` event's text. Kept deliberately narrow so
// a non-auth error result (e.g. a tool failure) never trips the fail-fast and
// kills a session that was otherwise working.
var claudeAuthResultMarkers = []string{
	"invalid api key",
	"please run /login",
	"please run `/login`",
	"not logged in",
	"not authenticated",
	"oauth_org_not_allowed",
	"authentication_error",
	// The login ran out and the CLI could not renew it (Claude Code 2.1.358).
	// The whole sentence, because the CLI also reports failures to renew for a
	// LOCAL or passing reason — another process refreshing the token, a locked
	// Keychain, a full disk — and those must leave the session alone even when
	// their text goes on to suggest signing in again.
	"oauth session expired and could not be refreshed",
}

// claudeLocalCredentialFailure matches the CLI's own text for a login it could
// not read or renew for a LOCAL or passing reason: another process holds the
// refresh lock, the Keychain is locked, the disk is full, the credential store
// cannot be read. It overrides claudeAuthResultMarkers, because those texts go
// on to suggest signing in: Claude Code 2.1.358 says "Not logged in … If you
// are logged in, Claude Code couldn't read your login: unlock the keychain (on
// a Mac, security unlock-keychain)". A match on the markers ends the session
// and takes Claude Code out of routing on this computer, so a doubtful text
// must not match.
//
// The same pattern as LOCAL_CREDENTIAL_FAILURE_TEXT in shared-constants
// cliSignInWording.js. Change both together.
var claudeLocalCredentialFailure = regexp.MustCompile(
	`(?i)\banother (?:claude code |codex )?process is refreshing\b` +
		`|\bexited mid-refresh\b` +
		`|\bunlock-keychain\b` +
		`|\bkeychain (?:is|may be) locked\b` +
		`|\b(?:can['’]t|cannot|could not|couldn['’]t) (?:save to|write to|read|access) the (?:mac(?:os|['’]s)? )?keychain\b` +
		`|\bdisk\b[^.]{0,160}\bis full\b` +
		`|\bno space left on device\b` +
		`|\bENOSPC\b` +
		`|\bcredential storage is unavailable\b` +
		`|\bcredential read failed\b`)

func containsAnyMarker(text string, markers []string) bool {
	for _, marker := range markers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// detectClaudeAuthFailure inspects one Claude Code stream-json line and returns
// a non-nil descriptor when the line reports an authentication/login failure.
// Best-effort: returns nil on any non-JSON or unrelated line, so it is safe to
// call on every line of the hot read loop.
func detectClaudeAuthFailure(line string) *claudeAuthFailure {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "{") {
		return nil
	}
	var event map[string]interface{}
	if err := json.Unmarshal([]byte(trimmed), &event); err != nil {
		return nil
	}

	switch eventType, _ := event["type"].(string); eventType {
	case "system":
		// {"type":"system","subtype":"api_retry","error":"authentication_failed",...}
		if subtype, _ := event["subtype"].(string); subtype == "api_retry" {
			if category, _ := event["error"].(string); claudeAuthErrorCategories[category] {
				return &claudeAuthFailure{Category: category}
			}
		}
	case "result":
		// {"type":"result","is_error":true,"result":"Invalid API key · Please run /login"}
		if isErr, _ := event["is_error"].(bool); isErr {
			text := strings.ToLower(claudeResultErrorText(event))
			if containsAnyMarker(text, claudeAuthResultMarkers) && !claudeLocalCredentialFailure.MatchString(text) {
				return &claudeAuthFailure{Category: "invalid_api_key"}
			}
		}
	}
	return nil
}

// claudeResultFailureDetailMaxLen bounds what a failed result's detail adds to
// the chunk stream.
const claudeResultFailureDetailMaxLen = 500

// claudeResultFailureSubtype names a failed `result` event that carries no error
// text (claudeResultErrorText) by its `subtype` (`error_during_execution`,
// `error_max_turns`, …). Empty when that says nothing either.
func claudeResultFailureSubtype(event map[string]interface{}) string {
	subtype, _ := event["subtype"].(string)
	if subtype == "success" {
		return ""
	}
	return boundClaudeResultDetail(subtype)
}

// claudeResultErrorsText joins a result's `errors` entries: strings, or objects
// with a `message`. Empty when there are none.
func claudeResultErrorsText(event map[string]interface{}) string {
	var parts []string
	errs, _ := event["errors"].([]interface{})
	for _, e := range errs {
		var text string
		switch v := e.(type) {
		case string:
			text = v
		case map[string]interface{}:
			text, _ = v["message"].(string)
		}
		if text = strings.TrimSpace(text); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "; ")
}

// boundClaudeResultDetail cuts detail to claudeResultFailureDetailMaxLen on a
// rune boundary.
func boundClaudeResultDetail(detail string) string {
	if len(detail) <= claudeResultFailureDetailMaxLen {
		return detail
	}
	detail = detail[:claudeResultFailureDetailMaxLen]
	for !utf8.ValidString(detail) {
		detail = detail[:len(detail)-1]
	}
	return detail + "…"
}

// claudeResultErrorText pulls the human-readable error text out of a terminal
// `result` event, tolerating the field names Claude Code has used for it across
// versions (`result`, `error`, `message`), else its bounded `errors` list,
// where a turn that failed before it produced any text puts the reason. Only
// those fields are read, so nothing else in the event — the session id in
// particular — can reach the output.
func claudeResultErrorText(event map[string]interface{}) string {
	for _, key := range []string{"result", "error", "message"} {
		if v, ok := event[key].(string); ok && v != "" {
			return v
		}
	}
	return boundClaudeResultDetail(claudeResultErrorsText(event))
}
