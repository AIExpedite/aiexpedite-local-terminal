package main

// Messages between a person's coding-agent sessions: the running desktop app's
// local endpoint.
//
// `aiexpedite sessions …` and `aiexpedite mcp` (agent_messaging.go,
// agent_messaging_mcp.go) connect here: a Unix socket in the config directory,
// or a named pipe on Windows, both for the current user only
// (agent_messaging_endpoint_unix.go / _windows.go). For each connection the app
//
//  1. reads the connecting process's id from the operating system;
//  2. finds the session process the app itself started that this process
//     belongs to (spawnLedger.SessionOfProcess: parent processes on macOS and
//     Linux, Job Object membership on Windows);
//  3. requires the caller's owner marker (session_owner.go) to name that same
//     session. The marker alone proves nothing: a child process can change it;
//  4. refuses, here, a caller without a session, a read-only session and a
//     session that is ending;
//  5. adds contractVersion, workspaceID, callerSessionId and a new nonce from
//     ITS OWN record of the session, signs the body with the device secret
//     (buildAgentMessagingSignedBody) and posts it to terminal-service.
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
// The computer is the trust boundary: any program running as the person can
// already read the device secret. This check stops one agent posing as another
// by mistake or by argument, not hostile code under the same account.
//
// Logs carry an operation, a code and a count: never a message, a title, a
// session id or a path.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// agentMessagingSignedBodyStart is the domain tag of the line a request's
	// device signature covers in place of its body (shared-constants
	// AGENT_MESSAGING_SIGNED_BODY_PREFIX): a signature made for one operation
	// opens no other, and no other device route.
	agentMessagingSignedBodyStart = "coding-sessions:"

	// A reconnect answers within 5 s; everything else is a few reads.
	agentMessagingHTTPTimeout = 30 * time.Second
	// A reconnect may run for 10 minutes before terminal-service settles it
	// (AGENT_MESSAGING_LIMITS.reconnectDeadlineMs); the request outlasts that.
	agentMessagingContinueTimeout  = 12 * time.Minute
	agentMessagingContinueAttempts = 3
	agentMessagingMaxAnswerBytes   = 2 * 1024 * 1024

	// A caller writes its one line at once, and closes after reading ours.
	agentMessagingLocalReadTimeout  = 10 * time.Second
	agentMessagingLocalCloseTimeout = 5 * time.Second
	// More callers at once than any set of sessions makes: the rest are told
	// to try again rather than queued without bound.
	agentMessagingMaxCallers = 32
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

// An Accept that fails is tried again after a short, growing pause; after
// this many failures in a row the endpoint closes, so a caller is told at
// once that it is not running instead of waiting on a socket nobody reads.
const agentMessagingAcceptFailures = 8

// agentMessagingAcceptBackoff is the first of those pauses. A variable for tests.
var agentMessagingAcceptBackoff = 50 * time.Millisecond

// The sentences of this computer's own refusals. Safe: none names a session,
// a folder or a person.
const (
	agentMessagingNotASessionReason = "This works only inside a coding-agent session that AI Expedite started on this computer"
	agentMessagingReadOnlyReason    = "Cross-session messaging is not available in a read-only session"
	agentMessagingEndingReason      = "This session is ending, so it cannot use cross-session messaging"
)

// agentMessagingEndpointListening is true while the local endpoint accepts
// callers. capabilities.agentMessaging is reported only then.
var agentMessagingEndpointListening atomic.Bool

// agentMessagingConn is one caller's connection. PeerPID is the connecting
// process as the operating system knows it, never as the caller says.
type agentMessagingConn interface {
	io.ReadWriteCloser
	PeerPID() (int, error)
}

// agentMessagingListener is the platform's listener (a socket or a pipe).
type agentMessagingListener interface {
	Accept() (agentMessagingConn, error)
	Close() error
}

// buildAgentMessagingSignedBody is what a request's signature covers in place
// of its body (terminal-service codingSessions.route.js). Both sides are pinned
// to testdata/agent_messaging_signature_vectors.json.
func buildAgentMessagingSignedBody(operation string, rawBody []byte) []byte {
	sum := sha256.Sum256(rawBody)
	return []byte(agentMessagingSignedBodyStart + operation + ":" + hex.EncodeToString(sum[:]))
}

// agentMessagingSignature is the X-Agent-Signature of one request.
func agentMessagingSignature(agentID, secret string, timestamp int64, operation string, rawBody []byte) string {
	return generateHMAC(
		buildDeviceBodySignedMessage(agentID, timestamp, buildAgentMessagingSignedBody(operation, rawBody)), secret)
}

// agentMessagingRequestBody is the signed body. The first four fields are the
// desktop app's own; the rest is what the agent supplied, by operation.
type agentMessagingRequestBody struct {
	ContractVersion int    `json:"contractVersion"`
	WorkspaceID     string `json:"workspaceID"`
	CallerSessionID string `json:"callerSessionId"`
	Nonce           string `json:"nonce"`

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

// agentMessagingCaller is the session a caller was proven to be, from the
// app's own records.
type agentMessagingCaller struct {
	SessionID   string
	WorkspaceID string
}

// agentMessagingSessionRecord is what the app knows of one of its sessions.
type agentMessagingSessionRecord struct {
	WorkspaceID string
	ReadOnly    bool
	// Ending: the app is stopping the session, or it has ended.
	Ending bool
}

// agentMessagingIdentifier decides which session a connecting process is.
type agentMessagingIdentifier struct {
	// sessionOf is the session whose process the caller belongs to.
	sessionOf func(pid int) (sessionID string, ok bool)
	// ownerOf is the owner marker that session's processes carry.
	ownerOf func(sessionID string) string
	// record is the app's own record of the session.
	record func(sessionID string) (agentMessagingSessionRecord, bool)
}

func defaultAgentMessagingIdentifier() agentMessagingIdentifier {
	return agentMessagingIdentifier{
		sessionOf: globalSpawnLedger.SessionOfProcess,
		ownerOf: func(sessionID string) string {
			return sessionOwnerValue(globalSpawnLedger.bootID, sessionID)
		},
		record: lookupAgentMessagingSession,
	}
}

// identify names the caller's session, or says why it has none. The process
// proof comes first and the marker has to agree with it: a marker for another
// session, or none, is refused however the process was found.
func (i agentMessagingIdentifier) identify(pid int, declaredOwner string) (agentMessagingCaller, string) {
	sessionID, ok := i.sessionOf(pid)
	if !ok || sessionID == "" {
		return agentMessagingCaller{}, agentMessagingNotASessionReason
	}
	if declaredOwner == "" || declaredOwner != i.ownerOf(sessionID) {
		return agentMessagingCaller{}, agentMessagingNotASessionReason
	}
	record, ok := i.record(sessionID)
	switch {
	case !ok || record.WorkspaceID == "":
		return agentMessagingCaller{}, agentMessagingNotASessionReason
	case record.ReadOnly:
		return agentMessagingCaller{}, agentMessagingReadOnlyReason
	case record.Ending:
		return agentMessagingCaller{}, agentMessagingEndingReason
	}
	return agentMessagingCaller{SessionID: sessionID, WorkspaceID: record.WorkspaceID}, ""
}

// lookupAgentMessagingSession reads the app's own record of a session from
// whichever manager runs it.
func lookupAgentMessagingSession(sessionID string) (agentMessagingSessionRecord, bool) {
	if sessionID == "" {
		return agentMessagingSessionRecord{}, false
	}
	if m := globalSessionManager; m != nil {
		if s := m.GetSession(sessionID); s != nil {
			s.mu.Lock()
			ended := s.Status == "ended"
			s.mu.Unlock()
			return agentMessagingSessionRecord{
				WorkspaceID: s.WorkspaceID,
				ReadOnly:    s.readOnly,
				Ending:      ended || s.stopRequested(),
			}, true
		}
	}
	if m := globalClaudeNativeManager; m != nil {
		if s := m.Get(sessionID); s != nil {
			return agentMessagingRunningRecord(s.WorkspaceID, s.Status(), s.stopRequested()), true
		}
	}
	if m := globalCodexAppServerManager; m != nil {
		if s := m.Get(sessionID); s != nil {
			return agentMessagingRunningRecord(s.WorkspaceID, s.Status(), s.stopRequested()), true
		}
	}
	acpManagers := acpDriverManagers()
	if globalGrokACPManager != nil {
		acpManagers = append(acpManagers, globalGrokACPManager)
	}
	for _, m := range acpManagers {
		if s := m.Get(sessionID); s != nil {
			return agentMessagingRunningRecord(s.WorkspaceID, s.Status(), s.stopRequested()), true
		}
	}
	if m := globalAntigravityNativeManager; m != nil {
		if s := m.Get(sessionID); s != nil {
			return agentMessagingRunningRecord(s.WorkspaceID, s.Status(), s.stopRequested()), true
		}
	}
	if m := globalOpenCodeNativeManager; m != nil {
		if s := m.Get(sessionID); s != nil {
			return agentMessagingRunningRecord(s.WorkspaceID, s.Status(), s.stopRequested()), true
		}
	}
	if m := globalMuseCodeNativeManager; m != nil {
		if s := m.Get(sessionID); s != nil {
			return agentMessagingRunningRecord(s.WorkspaceID, s.Status(), s.stopRequested()), true
		}
	}
	return agentMessagingSessionRecord{}, false
}

// agentMessagingRunningRecord is the record of a session of a manager that
// never runs read-only (only the generic session_start does: readonly_session.go).
func agentMessagingRunningRecord(workspaceID, status string, stopRequested bool) agentMessagingSessionRecord {
	return agentMessagingSessionRecord{
		WorkspaceID: workspaceID,
		Ending:      stopRequested || status == "ended",
	}
}

// agentMessagingEndpoint serves the callers of one listener.
type agentMessagingEndpoint struct {
	listener agentMessagingListener
	identify func(pid int, declaredOwner string) (agentMessagingCaller, string)
	// credentials are the live agent id and device secret, read on every
	// request, so a new registration is picked up without a restart.
	credentials func() (agentID, secret string)
	baseURL     func() string
	offline     func() bool
	client      *http.Client
	// continueClient holds a `continue` open for as long as a reconnect runs.
	continueClient *http.Client
	now            func() time.Time
	nonce          func() (string, error)

	ctx     context.Context
	cancel  context.CancelFunc
	callers atomic.Int32
	// continuing holds the message ids a `continue` is open for.
	continuingMu sync.Mutex
	continuing   map[string]struct{}
	background   sync.WaitGroup
}

// noAgentMessagingRedirects: a signed body goes to the address it was signed
// for and to no other host.
func noAgentMessagingRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func newAgentMessagingEndpoint(listener agentMessagingListener, cfg *Config) *agentMessagingEndpoint {
	ctx, cancel := context.WithCancel(context.Background())
	return &agentMessagingEndpoint{
		listener:    listener,
		identify:    defaultAgentMessagingIdentifier().identify,
		credentials: cfg.usageHintCredentials,
		baseURL:     webPullBaseURL,
		offline:     IsOffline,
		client:      &http.Client{Timeout: agentMessagingHTTPTimeout, CheckRedirect: noAgentMessagingRedirects},
		continueClient: &http.Client{
			Timeout:       agentMessagingContinueTimeout,
			CheckRedirect: noAgentMessagingRedirects,
		},
		now:        time.Now,
		nonce:      newAgentMessagingNonce,
		ctx:        ctx,
		cancel:     cancel,
		continuing: make(map[string]struct{}),
	}
}

// newAgentMessagingNonce is a request's nonce: 32 hex characters, new each time.
func newAgentMessagingNonce() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// startAgentMessagingEndpoint opens the local endpoint and serves it until the
// app shuts down. A computer where it cannot listen simply does not report
// capabilities.agentMessaging.
func startAgentMessagingEndpoint(cfg *Config, stop <-chan struct{}) {
	listener, err := listenAgentMessaging(agentMessagingEndpointAddress())
	if err != nil {
		fmt.Printf("%s[agent-messaging] The local endpoint is not listening, so cross-session messaging is not offered: %v%s\n",
			colorYellow, agentMessagingRootCause(err), colorReset)
		return
	}
	endpoint := newAgentMessagingEndpoint(listener, cfg)
	agentMessagingEndpointListening.Store(true)
	go func() {
		endpoint.serve()
		agentMessagingEndpointListening.Store(false)
	}()
	go func() {
		<-stop
		endpoint.Close()
	}()
	fmt.Println("[aiexpedite] Cross-session messaging endpoint ready")
}

// agentMessagingRootCause is the innermost error of err: the cause without the
// path an operating-system error is wrapped with, which no log line carries.
func agentMessagingRootCause(err error) error {
	for {
		inner := errors.Unwrap(err)
		if inner == nil {
			return err
		}
		err = inner
	}
}

// serve accepts callers until the listener closes. A failure that is not the
// close (no file descriptor left, for one) is passing more often than not:
// it is tried again, and only a row of them ends the endpoint, which then
// closes its listener rather than leave it open with nobody accepting.
func (e *agentMessagingEndpoint) serve() {
	failures := 0
	for {
		conn, err := e.listener.Accept()
		if err == nil {
			failures = 0
			go e.handle(conn)
			continue
		}
		if errors.Is(err, net.ErrClosed) || e.ctx.Err() != nil {
			return
		}
		failures++
		if failures >= agentMessagingAcceptFailures {
			logAgentMessaging("listen", "stopped")
			_ = e.listener.Close()
			return
		}
		pause := agentMessagingAcceptBackoff << (failures - 1)
		if pause > time.Second {
			pause = time.Second
		}
		select {
		case <-e.ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

// Close stops accepting callers and ends every `continue` still open: the
// outbox job of terminal-service carries those reconnects on.
func (e *agentMessagingEndpoint) Close() {
	e.cancel()
	_ = e.listener.Close()
}

// handle serves one caller: one request line in, one answer line out.
func (e *agentMessagingEndpoint) handle(conn agentMessagingConn) {
	// Closing is what ends a read that waits too long, on a socket and on a
	// pipe alike.
	watchdog := time.AfterFunc(agentMessagingLocalReadTimeout, func() { _ = conn.Close() })
	defer watchdog.Stop()
	defer conn.Close()

	pid, pidErr := conn.PeerPID()
	line, err := readAgentMessagingLine(conn, agentMessagingLocalMaxRequestBytes)
	if err != nil {
		return
	}
	watchdog.Stop()
	var request agentMessagingLocalRequest
	if err := json.Unmarshal(line, &request); err != nil || request.Version != agentMessagingLocalVersion {
		e.reply(conn, agentMessagingLocalResponse{
			Outcome: agentMessagingLocalFailed,
			Code:    agentMessagingCodeInvalid,
			Message: "The request could not be read. Update the AI Expedite desktop app and try again.",
		})
		return
	}
	if pidErr != nil {
		pid = 0
	}
	e.reply(conn, e.answerInTurn(pid, request))
}

// answerInTurn answers one request as one of the callers the endpoint serves
// at once. The count covers the work only (the checks and the signed request):
// a caller that connects and sends nothing, or leaves its end open after the
// answer, is ended by its own timer and takes no one's turn meanwhile.
func (e *agentMessagingEndpoint) answerInTurn(pid int, request agentMessagingLocalRequest) agentMessagingLocalResponse {
	if e.callers.Add(1) > agentMessagingMaxCallers {
		e.callers.Add(-1)
		return agentMessagingLocalResponse{
			Outcome: agentMessagingLocalFailed,
			Code:    agentMessagingCodeUnavailable,
			Message: "Too many requests at once. Nothing was sent; try again in a moment.",
		}
	}
	defer e.callers.Add(-1)
	return e.answer(pid, request)
}

// reply writes the one answer line and waits, briefly, for the caller to close
// its end: on a pipe, closing first can take the answer away from a caller
// that has not read it yet.
func (e *agentMessagingEndpoint) reply(conn agentMessagingConn, response agentMessagingLocalResponse) {
	closer := time.AfterFunc(agentMessagingLocalCloseTimeout, func() { _ = conn.Close() })
	defer closer.Stop()
	if _, err := conn.Write(append(agentMessagingJSON(response), '\n')); err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, conn)
}

// answer decides one request. Every local refusal is made before anything is
// signed or sent.
func (e *agentMessagingEndpoint) answer(pid int, request agentMessagingLocalRequest) agentMessagingLocalResponse {
	operation, params := request.Operation, request.Params
	failed := func(code, message string) agentMessagingLocalResponse {
		logAgentMessaging(operation, code)
		return agentMessagingLocalResponse{Outcome: agentMessagingLocalFailed, Code: code, Message: message}
	}
	refused := func(code, reason string) agentMessagingLocalResponse {
		logAgentMessaging(operation, code)
		return agentMessagingLocalResponse{Outcome: agentMessagingLocalRefused, Code: code, Message: reason}
	}

	// `continue` is the app's own: no caller can ask for it.
	if !isAgentMessagingAgentOperation(operation) {
		operation = "unknown"
		return failed(agentMessagingCodeInvalid, "unknown operation")
	}
	if problem := params.invalid(operation); problem != "" {
		return failed(agentMessagingCodeInvalid, problem)
	}
	if operation == agentMessagingOpSend && params.textTooLarge() {
		return refused(agentMessagingCodeTooLarge, agentMessagingTooLargeReason())
	}
	caller, reason := e.identify(pid, request.Owner)
	if reason != "" {
		return refused(agentMessagingCodeDisabled, reason)
	}
	if e.offline() {
		return failed(agentMessagingCodeNotReady,
			"AI Expedite is disconnected from the cloud on this computer. Nothing was sent.")
	}

	body := agentMessagingRequestBody{}
	switch operation {
	case agentMessagingOpList:
		body.Provider, body.Computer, body.Query, body.IncludeEnded = params.Provider, params.Computer, params.Query, params.IncludeEnded
	case agentMessagingOpRead:
		body.SessionKey = params.SessionKey
	case agentMessagingOpSend:
		body.SessionKey, body.Title, body.Provider, body.Computer = params.SessionKey, params.Title, params.Provider, params.Computer
		body.Text, body.IdempotencyKey = params.Text, params.IdempotencyKey
	}
	result := e.post(e.ctx, e.client, operation, caller, body)
	switch {
	case result.unregistered:
		return failed(agentMessagingCodeNotReady, "This computer is not connected to AI Expedite. Nothing was sent.")
	case result.err != nil:
		if result.sent {
			return failed(agentMessagingCodeUnavailable, agentMessagingNoAnswerSentence(operation))
		}
		return failed(agentMessagingCodeUnavailable, "AI Expedite could not be reached. Nothing was sent; try again.")
	case operation == agentMessagingOpSend && result.status >= http.StatusInternalServerError:
		// The request was taken, and what became of it is not known: the
		// message may be on record. "Try again" would send it twice under a
		// new key; the same key tells.
		return failed(agentMessagingCodeUnavailable, agentMessagingNoAnswerSentence(operation))
	case result.status != http.StatusOK:
		code, message := agentMessagingTransportRefusal(result.status, result.raw)
		logAgentMessaging(operation, code)
		return agentMessagingLocalResponse{
			Outcome: agentMessagingLocalFailed, Code: code, Message: message, Status: result.status,
		}
	}
	answer, read, ok := scrubAgentMessagingAnswer(result.raw)
	if !ok {
		return failed(agentMessagingCodeUnavailable, agentMessagingNoAnswerSentence(operation))
	}
	if operation == agentMessagingOpSend && read.Reconnecting && agentMessageIDPattern.MatchString(read.MessageID) {
		e.continueInBackground(caller, read.MessageID)
	}
	code := read.Code
	if code == "" {
		code = "ok"
	}
	logAgentMessaging(operation, code)
	return agentMessagingLocalResponse{Outcome: agentMessagingLocalAnswer, Answer: answer}
}

// agentMessagingLogCodePattern is what a code looks like. Most codes in a log
// line were read from an answer, and nothing but a code is ever logged.
var agentMessagingLogCodePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)

// logAgentMessaging writes one line per request: the operation and a code.
func logAgentMessaging(operation, code string) {
	if !agentMessagingLogCodePattern.MatchString(code) {
		code = "other"
	}
	fmt.Printf("[agent-messaging] %s: %s\n", operation, code)
}

// agentMessagingPostResult is one request's outcome.
type agentMessagingPostResult struct {
	status int
	raw    []byte
	err    error
	// unregistered: this computer has no agent id or secret.
	unregistered bool
	// sent: the request left, so terminal-service may have acted on it.
	sent bool
}

// post signs one body with the device secret and posts it. The identity fields
// are written here from the app's own record of the caller, whatever body held.
func (e *agentMessagingEndpoint) post(ctx context.Context, client *http.Client, operation string,
	caller agentMessagingCaller, body agentMessagingRequestBody) agentMessagingPostResult {
	agentID, secret := e.credentials()
	base := strings.TrimRight(e.baseURL(), "/")
	if agentID == "" || secret == "" || base == "" {
		return agentMessagingPostResult{unregistered: true}
	}
	nonce, err := e.nonce()
	if err != nil {
		return agentMessagingPostResult{err: err}
	}
	body.ContractVersion = agentMessagingContractVersion
	body.WorkspaceID = caller.WorkspaceID
	body.CallerSessionID = caller.SessionID
	body.Nonce = nonce
	raw := agentMessagingJSON(body)

	target := fmt.Sprintf("%s/device/%s/coding-sessions/%s", base, url.PathEscape(agentID), operation)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(raw))
	if err != nil {
		return agentMessagingPostResult{err: err}
	}
	ts := e.now().UnixMilli()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(whatsAppSyncHeaderTS, strconv.FormatInt(ts, 10))
	req.Header.Set(whatsAppSyncHeaderSig, agentMessagingSignature(agentID, secret, ts, operation, raw))

	resp, err := client.Do(req)
	if err != nil {
		return agentMessagingPostResult{err: err, sent: true}
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, agentMessagingMaxAnswerBytes+1))
	if err != nil {
		return agentMessagingPostResult{err: err, sent: true}
	}
	if len(answer) > agentMessagingMaxAnswerBytes {
		return agentMessagingPostResult{err: errors.New("answer too large"), sent: true}
	}
	return agentMessagingPostResult{status: resp.StatusCode, raw: answer, sent: true}
}

// agentMessagingTransportRefusal is the code and the sentence of an answer
// that is not HTTP 200. terminal-service words its own (`{ code, message }`);
// everything else is an answer of something on the way, or of a server without
// these routes.
func agentMessagingTransportRefusal(status int, raw []byte) (string, string) {
	var refusal struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &refusal)
	if code, message := claudeWindowDisplayText(refusal.Code), claudeWindowDisplayText(refusal.Message); code != "" && message != "" {
		return code, message
	}
	switch status {
	case http.StatusUnauthorized:
		return agentMessagingCodeUnavailable, "The request was not accepted; check this computer's clock and that the app is signed in."
	case http.StatusNotFound:
		return agentMessagingCodeUnavailable, "AI Expedite does not offer cross-session messaging to this computer yet."
	case http.StatusTooManyRequests:
		return agentMessagingCodeUnavailable, "Too many requests; try again in a minute."
	}
	return agentMessagingCodeUnavailable, fmt.Sprintf("The server answered %d; try again.", status)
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
	return agentMessagingJSON(answer), facts, true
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
func (e *agentMessagingEndpoint) continueInBackground(caller agentMessagingCaller, messageID string) {
	e.continuingMu.Lock()
	if _, open := e.continuing[messageID]; open {
		e.continuingMu.Unlock()
		return
	}
	e.continuing[messageID] = struct{}{}
	e.continuingMu.Unlock()

	e.background.Add(1)
	go func() {
		defer e.background.Done()
		defer func() {
			e.continuingMu.Lock()
			delete(e.continuing, messageID)
			e.continuingMu.Unlock()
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
func (e *agentMessagingEndpoint) continueMessage(caller agentMessagingCaller, messageID string) string {
	deadline := time.Now().Add(agentMessagingReconnectDeadline)
	failures := 0
	for {
		if e.offline() {
			return "offline"
		}
		result := e.post(e.ctx, e.continueClient, agentMessagingOpContinue, caller,
			agentMessagingRequestBody{MessageID: messageID})
		switch {
		case result.unregistered:
			return agentMessagingCodeNotReady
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
			code, _ := agentMessagingTransportRefusal(result.status, result.raw)
			return code
		default:
			failures++
			if failures >= agentMessagingContinueAttempts {
				return agentMessagingCodeUnavailable
			}
		}
		select {
		case <-e.ctx.Done():
			return "stopped"
		case <-time.After(agentMessagingContinueRetryDelay):
		}
	}
}
