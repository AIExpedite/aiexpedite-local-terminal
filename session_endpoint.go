package main

// The running desktop app's local endpoint for the coding-agent sessions it
// started.
//
// A session's own commands connect here: `aiexpedite sessions …`
// (agent_messaging.go), `aiexpedite attachments …` (session_attachments.go)
// and `aiexpedite mcp`, the same operations as tools (agent_messaging_mcp.go).
// The endpoint is a Unix socket in the config directory, or a named pipe on
// Windows, both for the current user only (session_endpoint_unix.go /
// _windows.go). For each connection the app
//
//  1. reads the connecting process's id from the operating system;
//  2. finds the session process the app itself started that this process
//     belongs to (spawnLedger.SessionOfProcess: parent processes on macOS and
//     Linux, Job Object membership on Windows);
//  3. requires the caller's owner marker (session_owner.go) to name that same
//     session. The marker alone proves nothing: a child process can change it;
//  4. refuses, here, a caller without a session, a read-only session and a
//     session that is ending. Each feature words that refusal itself;
//  5. adds contractVersion, workspaceID, callerSessionId and a new nonce from
//     ITS OWN record of the session, signs the body with the device secret
//     and posts it to terminal-service (sessionDeviceRequests.post).
//
// So a caller supplies what it asks for and nothing else: never who it is, for
// whom or in which workspace. The device secret never crosses the socket.
//
// The computer is the trust boundary: any program running as the person can
// already read the device secret. This check stops one agent posing as another
// by mistake or by argument, not hostile code under the same account.
//
// Two features are served, each in a file of its own: messages between a
// person's sessions (agent_messaging_endpoint.go) and the files a person sent
// to a session (session_attachments.go).

import (
	"bufio"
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
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// The local exchange: one request line, one answer line.
	//
	// Version 1 is cross-session messaging alone, as every app with an
	// endpoint speaks it. A request of version 2 names the feature it is for.
	// An app that knows only version 1 answers it "update the desktop app": it
	// can never take `attachments list` for messaging's `list`.
	sessionEndpointVersion        = 1
	sessionEndpointFeatureVersion = 2

	sessionEndpointMaxRequestBytes  = 128 * 1024
	sessionEndpointMaxResponseBytes = 4 * 1024 * 1024
	sessionEndpointDialTimeout      = 3 * time.Second

	// A caller writes its one line at once, and closes after reading ours.
	sessionEndpointReadTimeout  = 10 * time.Second
	sessionEndpointCloseTimeout = 5 * time.Second
	// More callers at once than any set of sessions makes: the rest are told
	// to try again rather than queued without bound.
	sessionEndpointMaxCallers = 32

	// An answer of terminal-service to a signed request is a few records.
	sessionDeviceMaxAnswerBytes = 2 * 1024 * 1024
)

// sessionEndpointFeatureAttachments is the `feature` of a request for the
// files a person sent to the session. Messaging has none: it is version 1.
const sessionEndpointFeatureAttachments = "attachments"

// An Accept that fails is tried again after a short, growing pause; after
// this many failures in a row the endpoint closes, so a caller is told at
// once that it is not running instead of waiting on a socket nobody reads.
const sessionEndpointAcceptFailures = 8

// sessionEndpointAcceptBackoff is the first of those pauses. A variable for tests.
var sessionEndpointAcceptBackoff = 50 * time.Millisecond

// The codes this computer answers with itself, whatever the feature. Each
// exists in shared-constants with the same meaning; the app compares none.
const (
	sessionEndpointCodeInvalid     = "INVALID_REQUEST"
	sessionEndpointCodeNotReady    = "DEVICE_NOT_READY"
	sessionEndpointCodeUnavailable = "SERVICE_UNAVAILABLE"
)

// Exit codes of a command that asks the running app: those of `pull`, and one
// for an answer that says no.
const (
	sessionEndpointExitOK = webPullExitOK // the answer is on stdout
	// The answer is on stdout and it is a refusal.
	sessionEndpointExitRefused     = 1
	sessionEndpointExitUsage       = webPullExitUsage
	sessionEndpointExitNoApp       = webPullExitUnregistered // the desktop app is not running or not connected
	sessionEndpointExitSignature   = webPullExitSignature
	sessionEndpointExitUnavailable = webPullExitUnavailable
)

// sessionEndpointListening is true while the local endpoint accepts callers.
// capabilities.agentMessaging and capabilities.sessionAttachments are reported
// only then.
var sessionEndpointListening atomic.Bool

// sessionEndpointConn is one caller's connection. PeerPID is the connecting
// process as the operating system knows it, never as the caller says.
type sessionEndpointConn interface {
	io.ReadWriteCloser
	PeerPID() (int, error)
}

// sessionEndpointListener is the platform's listener (a socket or a pipe).
type sessionEndpointListener interface {
	Accept() (sessionEndpointConn, error)
	Close() error
}

/* --------------------------------------------------------------------------
   The local exchange
   -------------------------------------------------------------------------- */

// sessionEndpointRequest is the one line a caller writes to the desktop app.
// Owner is the caller's own AIEXPEDITE_SESSION_OWNER: the app compares it with
// the session it found for the connecting process, and alone it proves
// nothing. Params are the feature's own, by operation.
type sessionEndpointRequest struct {
	Version   int             `json:"v"`
	Feature   string          `json:"feature,omitempty"`
	Operation string          `json:"operation"`
	Owner     string          `json:"owner,omitempty"`
	Params    json.RawMessage `json:"params"`
}

// readable reports a request this app knows how to read: messaging in
// version 1, a named feature in version 2.
func (r sessionEndpointRequest) readable() bool {
	switch r.Version {
	case sessionEndpointVersion:
		return r.Feature == ""
	case sessionEndpointFeatureVersion:
		return r.Feature == sessionEndpointFeatureAttachments
	}
	return false
}

// The three things the desktop app can say back.
const (
	// There is an answer: Answer is its JSON, for the agent as it is.
	sessionEndpointAnswer = "answer"
	// The app itself said no (no session, read-only, ending, too large).
	sessionEndpointRefused = "refused"
	// There is no answer to give. Status is terminal-service's HTTP status, or 0.
	sessionEndpointFailed = "failed"
)

// sessionEndpointResponse is the one line the desktop app writes back.
type sessionEndpointResponse struct {
	Outcome string          `json:"outcome"`
	Answer  json.RawMessage `json:"answer,omitempty"`
	Code    string          `json:"code,omitempty"`
	Message string          `json:"message,omitempty"`
	Status  int             `json:"status,omitempty"`
	// Image is a picture's preview for the MCP server, which alone asks for
	// it: a command never prints one (session_attachments.go).
	Image *sessionEndpointImage `json:"image,omitempty"`

	// afterWrite, when set, is told whether the line was written to the caller.
	afterWrite func(written bool)
}

// sessionEndpointImage is a picture as text: base64, never raw bytes.
type sessionEndpointImage struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

// sessionEndpointUnreadable answers a request this app cannot read: another
// version of the exchange, or parameters that are not the operation's.
func sessionEndpointUnreadable() sessionEndpointResponse {
	return sessionEndpointResponse{
		Outcome: sessionEndpointFailed,
		Code:    sessionEndpointCodeInvalid,
		Message: "The request could not be read. Update the AI Expedite desktop app and try again.",
	}
}

// decodeSessionEndpointParams reads a request's params into a feature's own
// struct. None at all is none supplied; a field the struct does not have is
// ignored, so nothing a caller adds is ever believed.
func decodeSessionEndpointParams(raw json.RawMessage, into any) bool {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || string(trimmed) == "null" {
		return true
	}
	return json.Unmarshal(raw, into) == nil
}

// sessionEndpointJSON encodes v the way every signed device body is encoded
// (encodeBrowserJSON: no HTML escaping, no trailing newline). The values it is
// given are this package's own structs, which always encode.
func sessionEndpointJSON(v any) []byte {
	raw, err := encodeBrowserJSON(v)
	if err != nil {
		return []byte(`{}`)
	}
	return raw
}

// isJSONObject reports raw is one JSON object.
func isJSONObject(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 1 && trimmed[0] == '{' && json.Valid(trimmed)
}

// errSessionEndpointLineTooLong is a line over its limit: nothing of it is used.
var errSessionEndpointLineTooLong = errors.New("line too long")

// readSessionEndpointLine reads one newline-ended line of at most limit bytes.
// A line without its newline is not a line: the writer did not finish.
func readSessionEndpointLine(r io.Reader, limit int) ([]byte, error) {
	reader := bufio.NewReaderSize(io.LimitReader(r, int64(limit)+1), 64*1024)
	line, err := reader.ReadBytes('\n')
	if len(line) > limit {
		return nil, errSessionEndpointLineTooLong
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return bytes.TrimRight(line, "\r\n"), nil
}

/* --------------------------------------------------------------------------
   The caller: a command's side of the exchange
   -------------------------------------------------------------------------- */

// sessionEndpointClient are the seams of a command that asks the running app,
// replaced in tests.
type sessionEndpointClient struct {
	address func() string
	dial    func(address string, timeout time.Duration) (io.ReadWriteCloser, error)
	owner   func() string
	// timeout is how long the command waits for the app's answer line.
	timeout time.Duration
}

func defaultSessionEndpointClient(timeout time.Duration) sessionEndpointClient {
	return sessionEndpointClient{
		address: sessionEndpointAddress,
		dial:    dialSessionEndpoint,
		owner:   func() string { return os.Getenv(sessionOwnerEnvVar) },
		timeout: timeout,
	}
}

// sessionEndpointAsk is how far a request to the running app got.
type sessionEndpointAsk int

const (
	// The app answered: the response is its own.
	sessionEndpointAsked sessionEndpointAsk = iota
	// Nobody listens: the app is not running, or too old to have an endpoint.
	sessionEndpointNoApp
	// The request could not be written.
	sessionEndpointNotTaken
	// No answer line arrived in time, or one that is no answer.
	sessionEndpointNoAnswer
)

// ask writes one request to the running app and reads its one answer. The
// caller's owner marker is added here.
func (c sessionEndpointClient) ask(request sessionEndpointRequest) (sessionEndpointResponse, sessionEndpointAsk) {
	conn, err := c.dial(c.address(), sessionEndpointDialTimeout)
	if err != nil {
		return sessionEndpointResponse{}, sessionEndpointNoApp
	}
	// Closing is what ends a read that waits too long, on a socket and on a
	// pipe alike.
	watchdog := time.AfterFunc(c.timeout, func() { _ = conn.Close() })
	defer watchdog.Stop()
	defer conn.Close()

	request.Owner = c.owner()
	if _, err := conn.Write(append(sessionEndpointJSON(request), '\n')); err != nil {
		return sessionEndpointResponse{}, sessionEndpointNotTaken
	}
	line, err := readSessionEndpointLine(conn, sessionEndpointMaxResponseBytes)
	var response sessionEndpointResponse
	if err != nil || json.Unmarshal(line, &response) != nil {
		return sessionEndpointResponse{}, sessionEndpointNoAnswer
	}
	return response, sessionEndpointAsked
}

// sessionCommandOutcome is what an operation gives its caller, whichever way
// it was asked: one JSON object and the exit code that goes with it. Image is
// a picture for an MCP tool result, never for a command's output.
type sessionCommandOutcome struct {
	JSON  []byte
	Exit  int
	Image *sessionEndpointImage
}

// sessionCommandFailure is the outcome when there is no answer to give: a code
// and one sentence, the shape terminal-service uses for a transport failure.
func sessionCommandFailure(code, message string, exit int) sessionCommandOutcome {
	return sessionCommandOutcome{
		JSON: sessionEndpointJSON(map[string]string{"code": code, "message": message}),
		Exit: exit,
	}
}

// sessionEndpointFailureExit is the exit code of a failure the app reports.
func sessionEndpointFailureExit(response sessionEndpointResponse) int {
	switch {
	case response.Code == sessionEndpointCodeInvalid:
		return sessionEndpointExitUsage
	case response.Code == sessionEndpointCodeNotReady:
		return sessionEndpointExitNoApp
	case response.Status == http.StatusUnauthorized:
		return sessionEndpointExitSignature
	}
	return sessionEndpointExitUnavailable
}

/* --------------------------------------------------------------------------
   Who is calling
   -------------------------------------------------------------------------- */

// sessionCaller is the session a caller was proven to be, from the app's own
// records.
type sessionCaller struct {
	SessionID   string
	WorkspaceID string
}

// sessionCallerRecord is what the app knows of one of its sessions.
type sessionCallerRecord struct {
	WorkspaceID string
	ReadOnly    bool
	// Ending: the app is stopping the session, or it has ended.
	Ending bool
}

// sessionCallerRefusal is why a connecting process is not served. Each feature
// has its own code and sentence for it.
type sessionCallerRefusal int

const (
	sessionCallerAccepted sessionCallerRefusal = iota
	// No session of this app's making stands behind the process, or its owner
	// marker names another.
	sessionCallerNotASession
	sessionCallerReadOnly
	sessionCallerEnding
)

// sessionCallerIdentifier decides which session a connecting process is.
type sessionCallerIdentifier struct {
	// sessionOf is the session whose process the caller belongs to.
	sessionOf func(pid int) (sessionID string, ok bool)
	// ownerOf is the owner marker that session's processes carry.
	ownerOf func(sessionID string) string
	// record is the app's own record of the session.
	record func(sessionID string) (sessionCallerRecord, bool)
}

func defaultSessionCallerIdentifier() sessionCallerIdentifier {
	return sessionCallerIdentifier{
		sessionOf: globalSpawnLedger.SessionOfProcess,
		ownerOf: func(sessionID string) string {
			return sessionOwnerValue(globalSpawnLedger.bootID, sessionID)
		},
		record: lookupSessionCallerRecord,
	}
}

// identify names the caller's session, or says why it has none. The process
// proof comes first and the marker has to agree with it: a marker for another
// session, or none, is refused however the process was found.
func (i sessionCallerIdentifier) identify(pid int, declaredOwner string) (sessionCaller, sessionCallerRefusal) {
	sessionID, ok := i.sessionOf(pid)
	if !ok || sessionID == "" {
		return sessionCaller{}, sessionCallerNotASession
	}
	if declaredOwner == "" || declaredOwner != i.ownerOf(sessionID) {
		return sessionCaller{}, sessionCallerNotASession
	}
	record, ok := i.record(sessionID)
	switch {
	case !ok || record.WorkspaceID == "":
		return sessionCaller{}, sessionCallerNotASession
	case record.ReadOnly:
		return sessionCaller{}, sessionCallerReadOnly
	case record.Ending:
		return sessionCaller{}, sessionCallerEnding
	}
	return sessionCaller{SessionID: sessionID, WorkspaceID: record.WorkspaceID}, sessionCallerAccepted
}

// lookupSessionCallerRecord reads the app's own record of a session from
// whichever manager runs it.
func lookupSessionCallerRecord(sessionID string) (sessionCallerRecord, bool) {
	if sessionID == "" {
		return sessionCallerRecord{}, false
	}
	if m := globalSessionManager; m != nil {
		if s := m.GetSession(sessionID); s != nil {
			s.mu.Lock()
			ended := s.Status == "ended"
			s.mu.Unlock()
			return sessionCallerRecord{
				WorkspaceID: s.WorkspaceID,
				ReadOnly:    s.readOnly,
				Ending:      ended || s.stopRequested(),
			}, true
		}
	}
	if m := globalClaudeNativeManager; m != nil {
		if s := m.Get(sessionID); s != nil {
			return runningSessionCallerRecord(s.WorkspaceID, s.Status(), s.stopRequested()), true
		}
	}
	if m := globalCodexAppServerManager; m != nil {
		if s := m.Get(sessionID); s != nil {
			return runningSessionCallerRecord(s.WorkspaceID, s.Status(), s.stopRequested()), true
		}
	}
	acpManagers := acpDriverManagers()
	if globalGrokACPManager != nil {
		acpManagers = append(acpManagers, globalGrokACPManager)
	}
	for _, m := range acpManagers {
		if s := m.Get(sessionID); s != nil {
			return runningSessionCallerRecord(s.WorkspaceID, s.Status(), s.stopRequested()), true
		}
	}
	if m := globalAntigravityNativeManager; m != nil {
		if s := m.Get(sessionID); s != nil {
			return runningSessionCallerRecord(s.WorkspaceID, s.Status(), s.stopRequested()), true
		}
	}
	if m := globalOpenCodeNativeManager; m != nil {
		if s := m.Get(sessionID); s != nil {
			return runningSessionCallerRecord(s.WorkspaceID, s.Status(), s.stopRequested()), true
		}
	}
	if m := globalMuseCodeNativeManager; m != nil {
		if s := m.Get(sessionID); s != nil {
			return runningSessionCallerRecord(s.WorkspaceID, s.Status(), s.stopRequested()), true
		}
	}
	return sessionCallerRecord{}, false
}

// runningSessionCallerRecord is the record of a session of a manager that
// never runs read-only (only the generic session_start does: readonly_session.go).
func runningSessionCallerRecord(workspaceID, status string, stopRequested bool) sessionCallerRecord {
	return sessionCallerRecord{
		WorkspaceID: workspaceID,
		Ending:      stopRequested || status == "ended",
	}
}

/* --------------------------------------------------------------------------
   The signed request to terminal-service
   -------------------------------------------------------------------------- */

// sessionDeviceRoute is one family of terminal-service's device routes a
// session's requests are posted to: POST /device/<agentId>/<segment>/<operation>.
type sessionDeviceRoute struct {
	segment string
	// signedBodyStart is the domain tag of the line a request's device
	// signature covers in place of its body: a signature made for one
	// operation opens no other, and no other device route.
	signedBodyStart string
	// contractVersion is `contractVersion` on every request of the route.
	contractVersion int
}

// signedBody is what a request's signature covers in place of its body:
// `<tag><operation>:<sha256 hex of the raw body>`.
func (r sessionDeviceRoute) signedBody(operation string, rawBody []byte) []byte {
	sum := sha256.Sum256(rawBody)
	return []byte(r.signedBodyStart + operation + ":" + hex.EncodeToString(sum[:]))
}

// signature is the X-Agent-Signature of one request.
func (r sessionDeviceRoute) signature(agentID, secret string, timestamp int64, operation string, rawBody []byte) string {
	return generateHMAC(
		buildDeviceBodySignedMessage(agentID, timestamp, r.signedBody(operation, rawBody)), secret)
}

// sessionRequestIdentity is the start of every signed body: the desktop app's
// own four fields, written from its record of the session and never from what
// a caller supplied. A route's body embeds it first, so they lead the JSON.
type sessionRequestIdentity struct {
	ContractVersion int    `json:"contractVersion"`
	WorkspaceID     string `json:"workspaceID"`
	CallerSessionID string `json:"callerSessionId"`
	Nonce           string `json:"nonce"`
}

func (i *sessionRequestIdentity) setIdentity(identity sessionRequestIdentity) { *i = identity }

// sessionRequestBody is a signed body: post writes its identity fields.
type sessionRequestBody interface {
	setIdentity(sessionRequestIdentity)
}

// sessionDeviceRequests signs a session's requests with the device secret and
// posts them to terminal-service. The endpoint and the attachment transfers
// share one, so both use the same live registration.
type sessionDeviceRequests struct {
	// credentials are the live agent id and device secret, read on every
	// request, so a new registration is picked up without a restart.
	credentials func() (agentID, secret string)
	baseURL     func() string
	// offline: the person has the app disconnected from the cloud. Nothing is
	// posted then; each feature says so in its own words.
	offline func() bool
	now     func() time.Time
	nonce   func() (string, error)
}

func newSessionDeviceRequests(cfg *Config) *sessionDeviceRequests {
	return &sessionDeviceRequests{
		credentials: cfg.usageHintCredentials,
		baseURL:     webPullBaseURL,
		offline:     IsOffline,
		now:         time.Now,
		nonce:       newSessionRequestNonce,
	}
}

// noSessionRequestRedirects: a signed body goes to the address it was signed
// for and to no other host.
func noSessionRequestRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// newSessionRequestNonce is a request's nonce: 32 hex characters, new each time.
func newSessionRequestNonce() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// sessionPostResult is one request's outcome.
type sessionPostResult struct {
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
func (d *sessionDeviceRequests) post(ctx context.Context, client *http.Client, route sessionDeviceRoute,
	operation string, caller sessionCaller, body sessionRequestBody) sessionPostResult {
	agentID, secret := d.credentials()
	base := strings.TrimRight(d.baseURL(), "/")
	if agentID == "" || secret == "" || base == "" {
		return sessionPostResult{unregistered: true}
	}
	nonce, err := d.nonce()
	if err != nil {
		return sessionPostResult{err: err}
	}
	body.setIdentity(sessionRequestIdentity{
		ContractVersion: route.contractVersion,
		WorkspaceID:     caller.WorkspaceID,
		CallerSessionID: caller.SessionID,
		Nonce:           nonce,
	})
	raw := sessionEndpointJSON(body)

	target := fmt.Sprintf("%s/device/%s/%s/%s", base, url.PathEscape(agentID), route.segment, operation)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(raw))
	if err != nil {
		return sessionPostResult{err: err}
	}
	ts := d.now().UnixMilli()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(whatsAppSyncHeaderTS, strconv.FormatInt(ts, 10))
	req.Header.Set(whatsAppSyncHeaderSig, route.signature(agentID, secret, ts, operation, raw))

	resp, err := client.Do(req)
	if err != nil {
		return sessionPostResult{err: err, sent: true}
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, sessionDeviceMaxAnswerBytes+1))
	if err != nil {
		return sessionPostResult{err: err, sent: true}
	}
	if len(answer) > sessionDeviceMaxAnswerBytes {
		return sessionPostResult{err: errors.New("answer too large"), sent: true}
	}
	return sessionPostResult{status: resp.StatusCode, raw: answer, sent: true}
}

// sessionEndpointTransportRefusal is the code and the sentence of an answer
// that is not HTTP 200. terminal-service words its own (`{ code, message }`);
// everything else is an answer of something on the way, or of a server without
// these routes, which notOffered says for the feature that was asked for.
func sessionEndpointTransportRefusal(status int, raw []byte, notOffered string) (string, string) {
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
		return sessionEndpointCodeUnavailable, "The request was not accepted; check this computer's clock and that the app is signed in."
	case http.StatusNotFound:
		return sessionEndpointCodeUnavailable, notOffered
	case http.StatusTooManyRequests:
		return sessionEndpointCodeUnavailable, "Too many requests; try again in a minute."
	}
	return sessionEndpointCodeUnavailable, fmt.Sprintf("The server answered %d; try again.", status)
}

/* --------------------------------------------------------------------------
   The endpoint
   -------------------------------------------------------------------------- */

// sessionEndpoint serves the callers of one listener.
type sessionEndpoint struct {
	listener sessionEndpointListener
	identify func(pid int, declaredOwner string) (sessionCaller, sessionCallerRefusal)
	*sessionDeviceRequests

	ctx     context.Context
	cancel  context.CancelFunc
	callers atomic.Int32
	// background is the work that outlives a caller's answer.
	background sync.WaitGroup

	messaging   *agentMessagingState
	attachments *sessionAttachmentService
}

func newSessionEndpoint(listener sessionEndpointListener, cfg *Config) *sessionEndpoint {
	ctx, cancel := context.WithCancel(context.Background())
	device := newSessionDeviceRequests(cfg)
	return &sessionEndpoint{
		listener:              listener,
		identify:              defaultSessionCallerIdentifier().identify,
		sessionDeviceRequests: device,
		ctx:                   ctx,
		cancel:                cancel,
		messaging:             newAgentMessagingState(),
		attachments:           newSessionAttachmentService(ctx, device, appSessionAttachmentStore()),
	}
}

// startSessionEndpoint opens the local endpoint and serves it until the app
// shuts down. A computer where it cannot listen simply does not report
// capabilities.agentMessaging or capabilities.sessionAttachments.
func startSessionEndpoint(cfg *Config, stop <-chan struct{}) {
	listener, err := listenSessionEndpoint(sessionEndpointAddress())
	if err != nil {
		fmt.Printf("%s[session-endpoint] The local endpoint is not listening, so cross-session messaging and sent files are not offered: %v%s\n",
			colorYellow, sessionEndpointRootCause(err), colorReset)
		return
	}
	endpoint := newSessionEndpoint(listener, cfg)
	// The app that listens is the one running app of this config directory:
	// whatever an earlier run staged belongs to sessions that are gone.
	startSessionAttachments(endpoint.attachments, stop)
	sessionEndpointListening.Store(true)
	go func() {
		endpoint.serve()
		sessionEndpointListening.Store(false)
	}()
	go func() {
		<-stop
		endpoint.Close()
	}()
	fmt.Println("[aiexpedite] Session endpoint ready (cross-session messaging, sent files)")
}

// sessionEndpointRootCause is the innermost error of err: the cause without
// the path an operating-system error is wrapped with, which no log line carries.
func sessionEndpointRootCause(err error) error {
	for {
		inner := errors.Unwrap(err)
		if inner == nil {
			return err
		}
		err = inner
	}
}

// sessionEndpointLogCodePattern is what a code looks like. Most codes in a log
// line were read from an answer, and nothing but a code is ever logged.
var sessionEndpointLogCodePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)

// sessionEndpointLogCode is code as a log line may carry it.
func sessionEndpointLogCode(code string) string {
	if !sessionEndpointLogCodePattern.MatchString(code) {
		return "other"
	}
	return code
}

// serve accepts callers until the listener closes. A failure that is not the
// close (no file descriptor left, for one) is passing more often than not:
// it is tried again, and only a row of them ends the endpoint, which then
// closes its listener rather than leave it open with nobody accepting.
func (e *sessionEndpoint) serve() {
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
		if failures >= sessionEndpointAcceptFailures {
			fmt.Println("[session-endpoint] listen: stopped")
			_ = e.listener.Close()
			return
		}
		pause := sessionEndpointAcceptBackoff << (failures - 1)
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

// Close stops accepting callers and ends the work still open for them: every
// `continue` (the outbox job of terminal-service carries those reconnects on)
// and every transfer.
func (e *sessionEndpoint) Close() {
	e.cancel()
	_ = e.listener.Close()
}

// handle serves one caller: one request line in, one answer line out.
func (e *sessionEndpoint) handle(conn sessionEndpointConn) {
	// Closing is what ends a read that waits too long, on a socket and on a
	// pipe alike.
	watchdog := time.AfterFunc(sessionEndpointReadTimeout, func() { _ = conn.Close() })
	defer watchdog.Stop()
	defer conn.Close()

	pid, pidErr := conn.PeerPID()
	line, err := readSessionEndpointLine(conn, sessionEndpointMaxRequestBytes)
	if err != nil {
		return
	}
	watchdog.Stop()
	var request sessionEndpointRequest
	if err := json.Unmarshal(line, &request); err != nil || !request.readable() {
		e.reply(conn, sessionEndpointUnreadable())
		return
	}
	if pidErr != nil {
		pid = 0
	}
	e.reply(conn, e.answerInTurn(pid, request))
}

// answerInTurn answers one request as one of the callers the endpoint serves
// at once. The count covers the work only (the checks, the signed request and
// a transfer): a caller that connects and sends nothing, or leaves its end
// open after the answer, is ended by its own timer and takes no one's turn
// meanwhile.
func (e *sessionEndpoint) answerInTurn(pid int, request sessionEndpointRequest) sessionEndpointResponse {
	if e.callers.Add(1) > sessionEndpointMaxCallers {
		e.callers.Add(-1)
		return sessionEndpointResponse{
			Outcome: sessionEndpointFailed,
			Code:    sessionEndpointCodeUnavailable,
			Message: "Too many requests at once. Nothing was sent; try again in a moment.",
		}
	}
	defer e.callers.Add(-1)
	if request.Feature == sessionEndpointFeatureAttachments {
		return e.answerAttachments(pid, request)
	}
	return e.answerMessaging(pid, request)
}

// reply writes the one answer line and waits, briefly, for the caller to close
// its end: on a pipe, closing first can take the answer away from a caller
// that has not read it yet.
func (e *sessionEndpoint) reply(conn sessionEndpointConn, response sessionEndpointResponse) {
	closer := time.AfterFunc(sessionEndpointCloseTimeout, func() { _ = conn.Close() })
	defer closer.Stop()
	_, err := conn.Write(append(sessionEndpointJSON(response), '\n'))
	if response.afterWrite != nil {
		response.afterWrite(err == nil)
	}
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, conn)
}
