package main

// Messages between a person's coding-agent sessions: what the running desktop
// app's local endpoint does for them.
//
// `aiexpedite sessions …` and `aiexpedite mcp` (agent_messaging.go,
// agent_messaging_mcp.go) connect to the endpoint the app keeps for its
// sessions (session_endpoint.go), which proves who is calling from the
// operating system's record of the connecting process, adds the identity
// fields from ITS OWN record of that session, signs the body with the device
// secret and posts it to terminal-service.
//
// So an agent supplies a key, a text and filters, and nothing else. The device
// secret never crosses the socket, and no answer contains callerSessionId,
// workspaceID, a raw session id or a path (scrubAgentMessagingAnswer).
//
// When a send answers `reconnecting: true`, the ended session it was sent to is
// being reconnected. The agent's command has its queued answer already; the app
// itself then posts a signed `continue` for that message in the background, and
// again while the answer says the reconnect is still under way. If the app
// stops, terminal-service's outbox job carries on.
//
// Logs carry an operation, a code and a count: never a message, a title, a
// session id or a path.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// agentMessagingDeviceRoute is where a messaging request is posted
// (terminal-service codingSessions.route.js). Its domain tag is shared-constants
// AGENT_MESSAGING_SIGNED_BODY_PREFIX; both sides are pinned to
// testdata/agent_messaging_signature_vectors.json.
var agentMessagingDeviceRoute = sessionDeviceRoute{
	segment:         "coding-sessions",
	signedBodyStart: "coding-sessions:",
	contractVersion: agentMessagingContractVersion,
}

const (
	// A reconnect answers within 5 s; everything else is a few reads.
	agentMessagingHTTPTimeout = 30 * time.Second
	// A reconnect may run for 10 minutes before terminal-service settles it
	// (AGENT_MESSAGING_LIMITS.reconnectDeadlineMs); the request outlasts that.
	agentMessagingContinueTimeout  = 12 * time.Minute
	agentMessagingContinueAttempts = 3

	// agentMessagingNotOffered is said of a terminal-service without the routes.
	agentMessagingNotOffered = "AI Expedite does not offer cross-session messaging to this computer yet."
)

// agentMessagingContinueRetryDelay is the pause before a `continue` is posted
// again: one that never reached terminal-service, or one answered while the
// reconnect is still somebody else's to finish. A variable for tests.
var agentMessagingContinueRetryDelay = 10 * time.Second

// agentMessagingReconnectDeadline is how long this computer keeps coming back
// for one message: as long as terminal-service lets a reconnect run
// (AGENT_MESSAGING_LIMITS.reconnectDeadlineMs). Past it the server's own
// recovery settles the message. A variable for tests.
var agentMessagingReconnectDeadline = 10 * time.Minute

// The sentences of this computer's own refusals. Safe: none names a session,
// a folder or a person.
const (
	agentMessagingNotASessionReason = "This works only inside a coding-agent session that AI Expedite started on this computer"
	agentMessagingReadOnlyReason    = "Cross-session messaging is not available in a read-only session"
	agentMessagingEndingReason      = "This session is ending, so it cannot use cross-session messaging"
)

// agentMessagingCallerReason is the sentence for a caller the endpoint does
// not serve, or "" for one it does.
func agentMessagingCallerReason(refusal sessionCallerRefusal) string {
	switch refusal {
	case sessionCallerAccepted:
		return ""
	case sessionCallerReadOnly:
		return agentMessagingReadOnlyReason
	case sessionCallerEnding:
		return agentMessagingEndingReason
	}
	return agentMessagingNotASessionReason
}

// agentMessagingRequestBody is the signed body. The first four fields are the
// desktop app's own; the rest is what the agent supplied, by operation.
type agentMessagingRequestBody struct {
	sessionRequestIdentity

	Provider       string `json:"provider,omitempty"`
	Computer       string `json:"computer,omitempty"`
	Query          string `json:"query,omitempty"`
	IncludeEnded   bool   `json:"includeEnded,omitempty"`
	SessionKey     string `json:"sessionKey,omitempty"`
	Title          string `json:"title,omitempty"`
	Text           string `json:"text,omitempty"`
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
	// MessageID is `continue`'s only field, and never an agent's.
	MessageID string `json:"messageId,omitempty"`
}

// agentMessagingState is what the endpoint keeps for messaging.
type agentMessagingState struct {
	client *http.Client
	// continueClient holds a `continue` open for as long as a reconnect runs.
	continueClient *http.Client
	// continuing holds the message ids a `continue` is open for.
	continuingMu sync.Mutex
	continuing   map[string]struct{}
}

func newAgentMessagingState() *agentMessagingState {
	return &agentMessagingState{
		client: &http.Client{Timeout: agentMessagingHTTPTimeout, CheckRedirect: noSessionRequestRedirects},
		continueClient: &http.Client{
			Timeout:       agentMessagingContinueTimeout,
			CheckRedirect: noSessionRequestRedirects,
		},
		continuing: make(map[string]struct{}),
	}
}

// answerMessaging decides one messaging request. Every local refusal is made
// before anything is signed or sent.
func (e *sessionEndpoint) answerMessaging(pid int, request sessionEndpointRequest) sessionEndpointResponse {
	operation := request.Operation
	var params agentMessagingParams
	if !decodeSessionEndpointParams(request.Params, &params) {
		return sessionEndpointUnreadable()
	}
	failed := func(code, message string) sessionEndpointResponse {
		logAgentMessaging(operation, code)
		return sessionEndpointResponse{Outcome: sessionEndpointFailed, Code: code, Message: message}
	}
	refused := func(code, reason string) sessionEndpointResponse {
		logAgentMessaging(operation, code)
		return sessionEndpointResponse{Outcome: sessionEndpointRefused, Code: code, Message: reason}
	}

	// `continue` is the app's own: no caller can ask for it.
	if !isAgentMessagingAgentOperation(operation) {
		operation = "unknown"
		return failed(sessionEndpointCodeInvalid, "unknown operation")
	}
	if problem := params.invalid(operation); problem != "" {
		return failed(sessionEndpointCodeInvalid, problem)
	}
	if operation == agentMessagingOpSend && params.textTooLarge() {
		return refused(agentMessagingCodeTooLarge, agentMessagingTooLargeReason())
	}
	caller, refusal := e.identify(pid, request.Owner)
	if reason := agentMessagingCallerReason(refusal); reason != "" {
		return refused(agentMessagingCodeDisabled, reason)
	}
	if e.offline() {
		return failed(sessionEndpointCodeNotReady,
			"AI Expedite is disconnected from the cloud on this computer. Nothing was sent.")
	}

	body := &agentMessagingRequestBody{}
	switch operation {
	case agentMessagingOpList:
		body.Provider, body.Computer, body.Query, body.IncludeEnded = params.Provider, params.Computer, params.Query, params.IncludeEnded
	case agentMessagingOpRead:
		body.SessionKey = params.SessionKey
	case agentMessagingOpSend:
		body.SessionKey, body.Title, body.Provider, body.Computer = params.SessionKey, params.Title, params.Provider, params.Computer
		body.Text, body.IdempotencyKey = params.Text, params.IdempotencyKey
	}
	result := e.post(e.ctx, e.messaging.client, agentMessagingDeviceRoute, operation, caller, body)
	switch {
	case result.unregistered:
		return failed(sessionEndpointCodeNotReady, "This computer is not connected to AI Expedite. Nothing was sent.")
	case result.err != nil:
		if result.sent {
			return failed(sessionEndpointCodeUnavailable, agentMessagingNoAnswerSentence(operation))
		}
		return failed(sessionEndpointCodeUnavailable, "AI Expedite could not be reached. Nothing was sent; try again.")
	case operation == agentMessagingOpSend && result.status >= http.StatusInternalServerError:
		// The request was taken, and what became of it is not known: the
		// message may be on record. "Try again" would send it twice under a
		// new key; the same key tells.
		return failed(sessionEndpointCodeUnavailable, agentMessagingNoAnswerSentence(operation))
	case result.status != http.StatusOK:
		code, message := sessionEndpointTransportRefusal(result.status, result.raw, agentMessagingNotOffered)
		logAgentMessaging(operation, code)
		return sessionEndpointResponse{
			Outcome: sessionEndpointFailed, Code: code, Message: message, Status: result.status,
		}
	}
	answer, read, ok := scrubAgentMessagingAnswer(result.raw)
	if !ok {
		return failed(sessionEndpointCodeUnavailable, agentMessagingNoAnswerSentence(operation))
	}
	if operation == agentMessagingOpSend && read.Reconnecting && agentMessageIDPattern.MatchString(read.MessageID) {
		e.continueInBackground(caller, read.MessageID)
	}
	code := read.Code
	if code == "" {
		code = "ok"
	}
	logAgentMessaging(operation, code)
	return sessionEndpointResponse{Outcome: sessionEndpointAnswer, Answer: answer}
}

// logAgentMessaging writes one line per request: the operation and a code.
func logAgentMessaging(operation, code string) {
	fmt.Printf("[agent-messaging] %s: %s\n", operation, sessionEndpointLogCode(code))
}

// agentMessagingAnswerFacts is what the app itself reads of an answer.
type agentMessagingAnswerFacts struct {
	Code         string
	MessageID    string
	Reconnecting bool
}

// agentMessagingPrivateKeys never reach a caller, at any depth of an answer:
// who the caller is, a workspace, a raw session or conversation id, a path.
// terminal-service does not send them; this is the app's own guarantee.
var agentMessagingPrivateKeys = map[string]struct{}{
	"callerSessionId": {},
	"workspaceID":     {},
	"workspaceId":     {},
	"sessionID":       {},
	"sessionId":       {},
	"conversationId":  {},
	"conversationID":  {},
	"cwd":             {},
}

// scrubAgentMessagingAnswer returns a broker's answer without the private
// keys, and what the app reads of it. Every other field passes as it is,
// known to this build or not; numbers keep their digits.
func scrubAgentMessagingAnswer(raw []byte) (json.RawMessage, agentMessagingAnswerFacts, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, agentMessagingAnswerFacts{}, false
	}
	answer, ok := decoded.(map[string]any)
	if !ok {
		return nil, agentMessagingAnswerFacts{}, false
	}
	stripAgentMessagingPrivateKeys(answer)
	var facts agentMessagingAnswerFacts
	facts.Code, _ = answer["code"].(string)
	facts.MessageID, _ = answer["messageId"].(string)
	facts.Reconnecting, _ = answer["reconnecting"].(bool)
	return sessionEndpointJSON(answer), facts, true
}

func stripAgentMessagingPrivateKeys(value any) {
	switch node := value.(type) {
	case map[string]any:
		for key, child := range node {
			if _, private := agentMessagingPrivateKeys[key]; private {
				delete(node, key)
				continue
			}
			stripAgentMessagingPrivateKeys(child)
		}
	case []any:
		for _, child := range node {
			stripAgentMessagingPrivateKeys(child)
		}
	}
}

// continueInBackground posts `continue` for a message whose recipient is being
// reconnected, until the reconnect is settled (continueMessage). One per
// message: a repeat of the same send finds the first still under way.
func (e *sessionEndpoint) continueInBackground(caller sessionCaller, messageID string) {
	e.messaging.continuingMu.Lock()
	if _, open := e.messaging.continuing[messageID]; open {
		e.messaging.continuingMu.Unlock()
		return
	}
	e.messaging.continuing[messageID] = struct{}{}
	e.messaging.continuingMu.Unlock()

	e.background.Add(1)
	go func() {
		defer e.background.Done()
		defer func() {
			e.messaging.continuingMu.Lock()
			delete(e.messaging.continuing, messageID)
			e.messaging.continuingMu.Unlock()
		}()
		logAgentMessaging(agentMessagingOpContinue, e.continueMessage(caller, messageID))
	}()
}

// continueMessage sees one message's reconnect through and returns the code it
// ended with. The message id makes a repeat find the first attempt, so a
// request that never got an answer is posted again, each time newly signed.
// An answer that still says `reconnecting` is not the end either: another
// request holds the reconnect, or its start is not confirmed yet, and
// terminal-service expects this computer to come back, until the reconnect's
// own deadline. Nothing is posted while the person has the app disconnected
// from the cloud.
func (e *sessionEndpoint) continueMessage(caller sessionCaller, messageID string) string {
	deadline := time.Now().Add(agentMessagingReconnectDeadline)
	failures := 0
	for {
		if e.offline() {
			return "offline"
		}
		result := e.post(e.ctx, e.messaging.continueClient, agentMessagingDeviceRoute, agentMessagingOpContinue, caller,
			&agentMessagingRequestBody{MessageID: messageID})
		switch {
		case result.unregistered:
			return sessionEndpointCodeNotReady
		case result.err == nil && result.status == http.StatusOK:
			var answer struct {
				DeliveryStatus string `json:"deliveryStatus"`
				Code           string `json:"code"`
				Reconnecting   bool   `json:"reconnecting"`
			}
			_ = json.Unmarshal(result.raw, &answer)
			if answer.Reconnecting && time.Now().Before(deadline) {
				failures = 0
				break
			}
			if answer.Code != "" {
				return answer.Code
			}
			if answer.DeliveryStatus != "" {
				return answer.DeliveryStatus
			}
			return "ok"
		case result.err == nil && result.status < http.StatusInternalServerError && result.status != http.StatusTooManyRequests:
			code, _ := sessionEndpointTransportRefusal(result.status, result.raw, agentMessagingNotOffered)
			return code
		default:
			failures++
			if failures >= agentMessagingContinueAttempts {
				return sessionEndpointCodeUnavailable
			}
		}
		select {
		case <-e.ctx.Done():
			return "stopped"
		case <-time.After(agentMessagingContinueRetryDelay):
		}
	}
}
