package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

const (
	testMessagingAgent     = "agent-am-1"
	testMessagingSecret    = "device-secret-that-stays-in-the-app"
	testMessagingSession   = "session-caller-1"
	testMessagingWorkspace = "ws-am-1"
	testMessagingPeerKey   = "0123456789abcdef0123456789abcdef"
	testMessagingMessageID = "am_0123456789abcdef0123456789abcdef01234567"
	testMessagingPID       = 4242
)

/* --------------------------------------------------------------------------
   A terminal-service that verifies what the app signs
   -------------------------------------------------------------------------- */

type messagingBrokerRequest struct {
	Operation string
	Raw       []byte
	Body      map[string]any
}

// messagingBroker answers like terminal-service's device routes: it verifies
// the signature over the operation and the exact body, then hands the body to
// answer. Anything unsigned is a 401.
type messagingBroker struct {
	t      *testing.T
	server *httptest.Server
	answer func(operation string, body map[string]any) (int, string)

	mu       sync.Mutex
	requests []messagingBrokerRequest
}

func newMessagingBroker(t *testing.T) *messagingBroker {
	t.Helper()
	b := &messagingBroker{t: t, answer: defaultMessagingAnswer}
	prefix := "/device/" + testMessagingAgent + "/coding-sessions/"
	b.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		operation := strings.TrimPrefix(r.URL.Path, prefix)
		if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, prefix) ||
			r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected request %s %s (%s)", r.Method, r.URL.Path, r.Header.Get("Content-Type"))
		}
		ts, err := strconv.ParseInt(r.Header.Get(whatsAppSyncHeaderTS), 10, 64)
		if err != nil {
			t.Errorf("no timestamp header")
		}
		if r.Header.Get(whatsAppSyncHeaderSig) != agentMessagingDeviceRoute.signature(testMessagingAgent, testMessagingSecret, ts, operation, raw) {
			answerJSON(w, http.StatusUnauthorized, `{"code":"AGENT_MESSAGING_SIGNATURE_INVALID","message":"Check the clock."}`)
			return
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("the body is no JSON object: %s", raw)
		}
		b.mu.Lock()
		b.requests = append(b.requests, messagingBrokerRequest{Operation: operation, Raw: raw, Body: body})
		answer := b.answer
		b.mu.Unlock()
		status, text := answer(operation, body)
		answerJSON(w, status, text)
	}))
	t.Cleanup(b.server.Close)
	return b
}

func (b *messagingBroker) setAnswer(answer func(operation string, body map[string]any) (int, string)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.answer = answer
}

func (b *messagingBroker) seen() []messagingBrokerRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]messagingBrokerRequest(nil), b.requests...)
}

// only returns the single request the broker saw.
func (b *messagingBroker) only() messagingBrokerRequest {
	b.t.Helper()
	seen := b.seen()
	if len(seen) != 1 {
		b.t.Fatalf("the broker saw %d requests, want 1", len(seen))
	}
	return seen[0]
}

func defaultMessagingAnswer(operation string, body map[string]any) (int, string) {
	switch operation {
	case agentMessagingOpList:
		return http.StatusOK, `{"contractVersion":1,"messaging":{"enabled":true,"reason":null},"sessions":[{"sessionKey":"` + testMessagingPeerKey +
			`","provider":{"id":"codex","label":"Codex"},"computer":{"agentId":"agent-2","deviceName":"Studio","online":true},` +
			`"title":"Fix the <login> page","folderName":"web","state":"idle","lastActiveAt":1800000000123,"ended":false,"endedAt":null,` +
			`"can":{"read":{"allowed":true,"reason":null},"send":{"allowed":true,"reason":null},"reconnect":{"allowed":false,"reason":"The session is open"}}}],"truncated":false}`
	case agentMessagingOpRead:
		return http.StatusOK, `{"contractVersion":1,"sessionKey":"` + testMessagingPeerKey +
			`","state":"idle","lastReply":{"text":"Done — the tests are green ✓","truncated":false},"ended":false,"endedAt":null}`
	case agentMessagingOpSend:
		return http.StatusOK, `{"contractVersion":1,"deliveryStatus":"delivered","messageId":"` + testMessagingMessageID +
			`","code":null,"reason":null,"nextStep":"none","position":0,"message":"Delivered to Codex on Studio."}`
	}
	return http.StatusBadRequest, `{"code":"INVALID_REQUEST","message":"unknown operation"}`
}

/* --------------------------------------------------------------------------
   The app's endpoint without a socket
   -------------------------------------------------------------------------- */

// wireTap records every byte that crosses the local connection: what callers
// wrote to the app, and what the app wrote back.
type wireTap struct {
	mu          sync.Mutex
	fromCallers bytes.Buffer
	toCallers   bytes.Buffer
}

func (w *wireTap) note(buffer *bytes.Buffer, p []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	buffer.Write(p)
}

// String is everything that crossed, both ways.
func (w *wireTap) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.fromCallers.String() + w.toCallers.String()
}

// Answers is what the app wrote to its callers.
func (w *wireTap) Answers() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.toCallers.String()
}

// tappedConn is the app's side of an in-memory connection, with the process
// id the operating system would report for the caller.
type tappedConn struct {
	net.Conn
	pid int
	tap *wireTap
}

func (c *tappedConn) PeerPID() (int, error) {
	if c.pid <= 0 {
		return 0, errors.New("no peer")
	}
	return c.pid, nil
}

func (c *tappedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.tap.note(&c.tap.fromCallers, p[:n])
	return n, err
}

func (c *tappedConn) Write(p []byte) (int, error) {
	c.tap.note(&c.tap.toCallers, p)
	return c.Conn.Write(p)
}

// knownMessagingCaller identifies the test's caller process and nobody else.
func knownMessagingCaller(pid int, declaredOwner string) (sessionCaller, sessionCallerRefusal) {
	return sessionCallerIdentifier{
		sessionOf: func(pid int) (string, bool) { return testMessagingSession, pid == testMessagingPID },
		ownerOf:   func(sessionID string) string { return sessionOwnerValue("boot-am", sessionID) },
		record: func(string) (sessionCallerRecord, bool) {
			return sessionCallerRecord{WorkspaceID: testMessagingWorkspace}, true
		},
	}.identify(pid, declaredOwner)
}

func testMessagingOwner() string { return sessionOwnerValue("boot-am", testMessagingSession) }

// newTestMessagingEndpoint is the app's endpoint pointed at broker, with no
// listener: callers reach it through messagingDeps.
func newTestMessagingEndpoint(t *testing.T, broker *messagingBroker) *sessionEndpoint {
	t.Helper()
	e := newSessionEndpoint(nil, &Config{})
	e.identify = knownMessagingCaller
	e.credentials = func() (string, string) { return testMessagingAgent, testMessagingSecret }
	e.baseURL = func() string { return broker.server.URL }
	e.offline = func() bool { return false }
	t.Cleanup(func() {
		e.cancel()
		e.background.Wait()
	})
	return e
}

// messagingDeps connects a caller with process id pid to endpoint in memory.
func messagingDeps(endpoint *sessionEndpoint, pid int, tap *wireTap) sessionEndpointClient {
	if tap == nil {
		tap = &wireTap{}
	}
	return sessionEndpointClient{
		address: func() string { return "in-memory" },
		dial: func(string, time.Duration) (io.ReadWriteCloser, error) {
			client, server := net.Pipe()
			go endpoint.handle(&tappedConn{Conn: server, pid: pid, tap: tap})
			return client, nil
		},
		owner:   testMessagingOwner,
		timeout: 10 * time.Second,
	}
}

func runSessions(t *testing.T, deps sessionEndpointClient, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr strings.Builder
	code := runAgentMessagingCommand(args, strings.NewReader(stdin), &stdout, &stderr, deps)
	return code, stdout.String(), stderr.String()
}

// mcpToolCall runs one tool call through a fresh `aiexpedite mcp` and returns
// the result's text and its isError.
func mcpToolCall(t *testing.T, deps sessionEndpointClient, tool string, arguments map[string]any) (string, bool) {
	t.Helper()
	call, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": arguments},
	})
	if err != nil {
		t.Fatal(err)
	}
	input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"codex","version":"0.179.0"}}}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" + string(call) + "\n"
	for _, response := range runMCP(t, deps, input) {
		if string(response.ID) != "7" {
			continue
		}
		if response.Error != nil {
			t.Fatalf("tools/call answered a protocol error: %+v", response.Error)
		}
		var result struct {
			Content []struct{ Type, Text string }
			IsError bool
		}
		if err := json.Unmarshal(response.Result, &result); err != nil || len(result.Content) != 1 || result.Content[0].Type != "text" {
			t.Fatalf("unexpected tool result %s (%v)", response.Result, err)
		}
		return result.Content[0].Text, result.IsError
	}
	t.Fatal("tools/call got no answer")
	return "", false
}

type mcpTestResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *mcpError       `json:"error"`
}

func runMCP(t *testing.T, deps sessionEndpointClient, input string) []mcpTestResponse {
	t.Helper()
	var stdout bytes.Buffer
	if code := runSessionMCPServer(strings.NewReader(input), &stdout, messagingMCPServer(deps)); code != 0 {
		t.Fatalf("mcp exited %d", code)
	}
	var responses []mcpTestResponse
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		if line == "" {
			continue
		}
		var response mcpTestResponse
		if err := json.Unmarshal([]byte(line), &response); err != nil || response.JSONRPC != "2.0" {
			t.Fatalf("not a JSON-RPC line: %q", line)
		}
		responses = append(responses, response)
	}
	return responses
}

/* --------------------------------------------------------------------------
   The signed body
   -------------------------------------------------------------------------- */

// The same file is verified by terminal-service, byte for byte.
func TestAgentMessagingSignatureVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/agent_messaging_signature_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Vectors []struct {
			AgentID, AgentSecret, Operation, RawBody, SignedBody, Signature string
			Timestamp                                                       int64
		}
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	operations := map[string]bool{}
	multiByte := false
	for _, v := range file.Vectors {
		operations[v.Operation] = true
		multiByte = multiByte || len(v.RawBody) != utf8.RuneCountInString(v.RawBody)
		if !json.Valid([]byte(v.RawBody)) {
			t.Errorf("%s: rawBody is not JSON", v.Operation)
		}
		if got := string(agentMessagingDeviceRoute.signedBody(v.Operation, []byte(v.RawBody))); got != v.SignedBody {
			t.Errorf("%s: signedBody = %q, want %q", v.Operation, got, v.SignedBody)
		}
		if got := agentMessagingDeviceRoute.signature(v.AgentID, v.AgentSecret, v.Timestamp, v.Operation, []byte(v.RawBody)); got != v.Signature {
			t.Errorf("%s: signature = %q, want %q", v.Operation, got, v.Signature)
		}
	}
	for _, operation := range []string{agentMessagingOpList, agentMessagingOpRead, agentMessagingOpSend, agentMessagingOpContinue} {
		if !operations[operation] {
			t.Errorf("no vector for %s", operation)
		}
	}
	if !multiByte {
		t.Error("no vector signs a body with multi-byte UTF-8")
	}
}

// A signature made for one operation opens no other.
func TestAgentMessagingSignatureNamesTheOperation(t *testing.T) {
	body := []byte(`{"contractVersion":1}`)
	list := agentMessagingDeviceRoute.signature("a", "s", 1, agentMessagingOpList, body)
	if list == agentMessagingDeviceRoute.signature("a", "s", 1, agentMessagingOpSend, body) {
		t.Fatal("one signature fits two operations")
	}
	if got := string(agentMessagingDeviceRoute.signedBody(agentMessagingOpList, body)); !strings.HasPrefix(got, "coding-sessions:list:") {
		t.Fatalf("signed body %q lacks its domain tag", got)
	}
}

/* --------------------------------------------------------------------------
   The command
   -------------------------------------------------------------------------- */

func TestParseAgentMessagingArgs(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		operation string
		want      agentMessagingParams
	}{
		{"list", []string{"list"}, "list", agentMessagingParams{}},
		{"list filters", []string{"list", "--provider", "Codex", "--computer=Studio", "--query", "log in", "--include-ended"}, "list",
			agentMessagingParams{Provider: "Codex", Computer: "Studio", Query: "log in", IncludeEnded: true}},
		{"read", []string{"read", testMessagingPeerKey}, "read", agentMessagingParams{SessionKey: testMessagingPeerKey}},
		{"send by key", []string{"send", testMessagingPeerKey, "--key", "k-1"}, "send",
			agentMessagingParams{SessionKey: testMessagingPeerKey, IdempotencyKey: "k-1"}},
		{"send by title", []string{"send", "--key=k-2", "--title", "Fix login", "--provider", "Codex", "--computer", "Studio"}, "send",
			agentMessagingParams{Title: "Fix login", Provider: "Codex", Computer: "Studio", IdempotencyKey: "k-2"}},
	}
	for _, c := range cases {
		operation, params, err := parseAgentMessagingArgs(c.args)
		if err != nil || operation != c.operation || params != c.want {
			t.Errorf("%s: got %q %+v (%v), want %q %+v", c.name, operation, params, err, c.operation, c.want)
		}
	}
	for _, args := range [][]string{
		nil,
		{"continue", testMessagingMessageID}, // the app's own operation: no agent has it
		{"reconnect"},
		{"list", "extra"},
		{"list", "--title", "x"},
		{"read", "--query", "x"},
		{"read", testMessagingPeerKey, "another"},
		{"send", testMessagingPeerKey, "--key"},
		{"send", testMessagingPeerKey, "--text", "in the arguments"},
	} {
		if _, _, err := parseAgentMessagingArgs(args); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
}

func TestSessionsCommandAnswersInJSON(t *testing.T) {
	broker := newMessagingBroker(t)
	deps := messagingDeps(newTestMessagingEndpoint(t, broker), testMessagingPID, nil)

	code, stdout, stderr := runSessions(t, deps, "", "list", "--provider", "Codex", "--include-ended")
	if code != sessionEndpointExitOK || stderr != "" {
		t.Fatalf("list: exit %d, stderr %q", code, stderr)
	}
	var list struct {
		Sessions []struct {
			SessionKey   string
			Title        string
			LastActiveAt json.Number
		}
	}
	if err := json.Unmarshal([]byte(stdout), &list); err != nil || len(list.Sessions) != 1 {
		t.Fatalf("list printed %q (%v)", stdout, err)
	}
	// Every field passes as it came: text unescaped, numbers with their digits.
	if s := list.Sessions[0]; s.SessionKey != testMessagingPeerKey || s.Title != "Fix the <login> page" || s.LastActiveAt != "1800000000123" {
		t.Fatalf("list changed a field: %+v in %s", s, stdout)
	}
	if !strings.HasSuffix(stdout, "}\n") || strings.Count(stdout, "\n") != 1 {
		t.Fatalf("stdout is not one JSON line: %q", stdout)
	}
	body := broker.only().Body
	if body["provider"] != "Codex" || body["includeEnded"] != true {
		t.Fatalf("the filters did not reach the broker: %v", body)
	}

	code, stdout, _ = runSessions(t, deps, "", "read", testMessagingPeerKey)
	if code != sessionEndpointExitOK || !strings.Contains(stdout, "Done — the tests are green ✓") {
		t.Fatalf("read: exit %d, stdout %q", code, stdout)
	}
}

// Input past the read limit is refused, also when the part that was read ends
// in line endings: trimming those would send the start and drop the rest.
func TestSessionsSendRefusesInputCutInsideLineEndings(t *testing.T) {
	broker := newMessagingBroker(t)
	deps := messagingDeps(newTestMessagingEndpoint(t, broker), testMessagingPID, nil)
	padded := "hello" + strings.Repeat("\n", agentMessagingStdinReadBytes-len("hello"))

	code, stdout, _ := runSessions(t, deps, padded+"\n\nand the rest", "send", testMessagingPeerKey, "--key", "k")
	var answer struct{ DeliveryStatus, Code string }
	if err := json.Unmarshal([]byte(stdout), &answer); err != nil {
		t.Fatalf("stdout %q: %v", stdout, err)
	}
	if code != sessionEndpointExitRefused || answer.Code != "AGENT_MESSAGE_TOO_LARGE" || answer.DeliveryStatus != "notSent" {
		t.Fatalf("exit %d, answer %+v", code, answer)
	}

	// Input that was read whole still only loses its line endings. The broker
	// having exactly one request also shows that the refused one never left.
	if code, _, _ := runSessions(t, deps, padded, "send", testMessagingPeerKey, "--key", "k"); code != sessionEndpointExitOK {
		t.Fatalf("input of exactly %d bytes exited %d", len(padded), code)
	}
	if got := broker.only().Body["text"]; got != "hello" {
		t.Fatalf("the broker got %v", got)
	}
}

// The message comes from standard input, never from the arguments, and the
// line ending a shell adds is not part of it.
func TestSessionsSendReadsTheMessageFromStandardInput(t *testing.T) {
	broker := newMessagingBroker(t)
	deps := messagingDeps(newTestMessagingEndpoint(t, broker), testMessagingPID, nil)
	message := "Are the <tests> green?\n  second line — ünïcode ✓"

	code, stdout, stderr := runSessions(t, deps, message+"\r\n", "send", testMessagingPeerKey, "--key", "review-42")
	if code != sessionEndpointExitOK || stderr != "" {
		t.Fatalf("send: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	var answer struct{ DeliveryStatus, MessageID string }
	if err := json.Unmarshal([]byte(stdout), &answer); err != nil || answer.DeliveryStatus != "delivered" || answer.MessageID != testMessagingMessageID {
		t.Fatalf("send printed %q (%v)", stdout, err)
	}
	body := broker.only().Body
	if body["text"] != message || body["idempotencyKey"] != "review-42" || body["sessionKey"] != testMessagingPeerKey {
		t.Fatalf("the broker got %v", body)
	}
}

// 8,192 UTF-8 bytes is the limit: counted in bytes, checked before anything
// is sent, and nothing is ever cut.
func TestSessionsSendChecksTheSizeBeforeAnythingIsSent(t *testing.T) {
	dialed := 0
	deps := sessionEndpointClient{
		address: func() string { return "nowhere" },
		dial: func(string, time.Duration) (io.ReadWriteCloser, error) {
			dialed++
			return nil, errors.New("must not be dialed")
		},
		owner:   testMessagingOwner,
		timeout: time.Second,
	}
	// 2,731 three-byte characters are 8,193 bytes.
	tooLong := strings.Repeat("€", 2731)
	if len(tooLong) != agentMessagingMaxTextBytes+1 {
		t.Fatalf("fixture is %d bytes", len(tooLong))
	}
	code, stdout, _ := runSessions(t, deps, tooLong, "send", testMessagingPeerKey, "--key", "k")
	var answer struct{ DeliveryStatus, Code, Reason string }
	if err := json.Unmarshal([]byte(stdout), &answer); err != nil {
		t.Fatalf("stdout %q: %v", stdout, err)
	}
	if code != sessionEndpointExitRefused || answer.Code != "AGENT_MESSAGE_TOO_LARGE" || answer.DeliveryStatus != "notSent" || answer.Reason == "" {
		t.Fatalf("exit %d, answer %+v", code, answer)
	}
	if dialed != 0 {
		t.Fatal("a message over the limit left the command")
	}

	// Exactly at the limit it goes out whole.
	broker := newMessagingBroker(t)
	atLimit := strings.Repeat("é", agentMessagingMaxTextBytes/2)
	code, _, _ = runSessions(t, messagingDeps(newTestMessagingEndpoint(t, broker), testMessagingPID, nil),
		atLimit+"\n", "send", testMessagingPeerKey, "--key", "k")
	if code != sessionEndpointExitOK {
		t.Fatalf("a message of exactly %d bytes exited %d", agentMessagingMaxTextBytes, code)
	}
	if got, _ := broker.only().Body["text"].(string); got != atLimit {
		t.Fatalf("the message was changed on the way: %d bytes arrived", len(got))
	}
}

func TestSessionsCommandRefusesWhatItCannotUnderstand(t *testing.T) {
	deps := sessionEndpointClient{
		address: func() string { return "nowhere" },
		dial: func(string, time.Duration) (io.ReadWriteCloser, error) {
			t.Error("a malformed request was dialed")
			return nil, errors.New("no")
		},
		owner:   testMessagingOwner,
		timeout: time.Second,
	}
	for _, c := range []struct {
		stdin string
		args  []string
	}{
		{"", nil},
		{"", []string{"continue", testMessagingMessageID}},
		{"", []string{"read", "not-a-key"}},
		{"hi", []string{"send", testMessagingPeerKey}},                               // no key
		{"hi", []string{"send", "--key", "k"}},                                       // no target
		{"hi", []string{"send", testMessagingPeerKey, "--title", "x", "--key", "k"}}, // two targets
		{"hi", []string{"send", testMessagingPeerKey, "--key", "has space"}},
		{" \n", []string{"send", testMessagingPeerKey, "--key", "k"}}, // no message
		{"", []string{"list", "--query", strings.Repeat("q", agentMessagingSelectorMaxChars+1)}},
	} {
		code, stdout, stderr := runSessions(t, deps, c.stdin, c.args...)
		var answer struct{ Code, Message string }
		if err := json.Unmarshal([]byte(stdout), &answer); err != nil {
			t.Errorf("%v: stdout %q is not JSON", c.args, stdout)
		}
		if code != sessionEndpointExitUsage || answer.Code != "INVALID_REQUEST" || answer.Message == "" || !strings.Contains(stderr, "usage: aiexpedite sessions") {
			t.Errorf("%v: exit %d, answer %+v, stderr %q", c.args, code, answer, stderr)
		}
	}
}

func TestSessionsCommandWithoutTheRunningApp(t *testing.T) {
	deps := defaultAgentMessagingClient()
	deps.dial = func(string, time.Duration) (io.ReadWriteCloser, error) { return nil, errors.New("no such socket") }
	code, stdout, _ := runSessions(t, deps, "", "list")
	if code != sessionEndpointExitNoApp || !strings.Contains(stdout, `"code":"DEVICE_NOT_READY"`) {
		t.Fatalf("exit %d, stdout %q", code, stdout)
	}
}

// The exit code says whether the answer is a refusal; the answer says why.
func TestSessionsExitCodeFollowsTheAnswer(t *testing.T) {
	broker := newMessagingBroker(t)
	deps := messagingDeps(newTestMessagingEndpoint(t, broker), testMessagingPID, nil)
	cases := []struct {
		name   string
		args   []string
		status int
		answer string
		exit   int
	}{
		{"messaging off", []string{"list"}, 200,
			`{"contractVersion":1,"messaging":{"enabled":false,"reason":"Cross-session messaging is disabled in this computer's settings"},"sessions":[],"truncated":false}`,
			sessionEndpointExitRefused},
		{"read refused", []string{"read", testMessagingPeerKey}, 200,
			`{"contractVersion":1,"sessionKey":"` + testMessagingPeerKey + `","lastReply":null,"code":"LEDGER_SESSION_NOT_FOUND","reason":"No such session"}`,
			sessionEndpointExitRefused},
		{"not sent", []string{"send", testMessagingPeerKey, "--key", "k"}, 200,
			`{"contractVersion":1,"deliveryStatus":"notSent","messageId":null,"code":"AGENT_MESSAGE_LOOP_LIMIT","reason":"Only your person can continue this chain","nextStep":"none","message":"Not sent."}`,
			sessionEndpointExitRefused},
		{"queued", []string{"send", testMessagingPeerKey, "--key", "k"}, 200,
			`{"contractVersion":1,"deliveryStatus":"queued","messageId":"` + testMessagingMessageID + `","code":null,"position":2,"message":"Queued."}`,
			sessionEndpointExitOK},
		{"uncertain", []string{"send", testMessagingPeerKey, "--key", "k"}, 200,
			`{"contractVersion":1,"deliveryStatus":"uncertain","messageId":"` + testMessagingMessageID + `","code":"RELAY_RECONCILING","nextStep":"checkBeforeResend","message":"Not confirmed yet."}`,
			sessionEndpointExitOK},
		{"a status this build does not know", []string{"send", testMessagingPeerKey, "--key", "k"}, 200,
			`{"contractVersion":1,"deliveryStatus":"somethingNew","message":"?"}`, sessionEndpointExitOK},
		{"bad signature", []string{"list"}, 401, `{"code":"AGENT_MESSAGING_SIGNATURE_INVALID","message":"Check the clock."}`, sessionEndpointExitSignature},
		{"rate limit", []string{"list"}, 429, `{"code":"RATE_LIMITED","message":"Too many requests."}`, sessionEndpointExitUnavailable},
		{"no such route", []string{"list"}, 404, `<html>not found</html>`, sessionEndpointExitUnavailable},
		{"not an object", []string{"list"}, 200, `[]`, sessionEndpointExitUnavailable},
	}
	for _, c := range cases {
		broker.setAnswer(func(string, map[string]any) (int, string) { return c.status, c.answer })
		code, stdout, _ := runSessions(t, deps, "hello", c.args...)
		if code != c.exit {
			t.Errorf("%s: exit %d, want %d (stdout %q)", c.name, code, c.exit, stdout)
		}
		if !isJSONObject([]byte(stdout)) {
			t.Errorf("%s: stdout %q is not one JSON object", c.name, stdout)
		}
	}
}

/* --------------------------------------------------------------------------
   The MCP server
   -------------------------------------------------------------------------- */

// A message over the size limit is answered with an error and dropped; the
// server goes on with the next one. Ending there would take the tools away
// for the rest of the session without a word.
func TestMCPServerOutlastsAnOversizeMessage(t *testing.T) {
	broker := newMessagingBroker(t)
	endpoint := newTestMessagingEndpoint(t, broker)
	deps := messagingDeps(endpoint, testMessagingPID, nil)
	oversize := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"` + strings.Repeat("x", agentMessagingMCPMaxLineBytes) + `"}}`
	input := oversize + "\n" + `{"jsonrpc":"2.0","id":2,"method":"ping"}` + "\r\n" + `{"jsonrpc":"2.0","id":3,"method":"ping"}`

	responses := runMCP(t, deps, input)
	if len(responses) != 3 {
		t.Fatalf("%d answers, want 3: %+v", len(responses), responses)
	}
	answered := map[string]bool{}
	tooLarge := 0
	for _, response := range responses {
		switch {
		case response.Error != nil:
			if response.Error.Code != mcpErrorParse || string(response.ID) != "null" {
				t.Errorf("the oversize message was answered %+v (id %s)", response.Error, response.ID)
			}
			tooLarge++
		default:
			answered[string(response.ID)] = true
		}
	}
	if tooLarge != 1 || !answered["2"] || !answered["3"] {
		t.Fatalf("answers = %+v", responses)
	}
	if n := len(broker.seen()); n != 0 {
		t.Fatalf("%d requests reached the broker", n)
	}
}

// A selector is counted as terminal-service counts it, in UTF-16 units: one
// the app let through would come back as a bare "invalid request".
func TestAgentMessagingSelectorsAreCountedInUTF16Units(t *testing.T) {
	astral := strings.Repeat("😀", agentMessagingSelectorMaxChars/2)
	if problem := (agentMessagingParams{Query: astral}).invalid(agentMessagingOpList); problem != "" {
		t.Errorf("a query of exactly the limit was refused: %s", problem)
	}
	if problem := (agentMessagingParams{Query: astral + "😀"}).invalid(agentMessagingOpList); problem == "" {
		t.Error("a query over the limit in UTF-16 units passed")
	}
	if problem := (agentMessagingParams{Title: strings.Repeat("é", agentMessagingSelectorMaxChars)}).invalid(agentMessagingOpList); problem != "" {
		t.Errorf("a title of exactly the limit was refused: %s", problem)
	}
}

// The tools' schemas allow no other argument. One that is sent anyway (a
// misspelt sessionKey, for one) is said, and the call is not run without it.
func TestMCPToolCallRefusesAnArgumentNoToolHas(t *testing.T) {
	broker := newMessagingBroker(t)
	endpoint := newTestMessagingEndpoint(t, broker)
	deps := messagingDeps(endpoint, testMessagingPID, nil)
	input := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"` + agentMessagingToolSend +
		`","arguments":{"session_key":"` + testMessagingPeerKey + `","text":"hello","idempotencyKey":"k"}}}`

	responses := runMCP(t, deps, input)
	if len(responses) != 1 || responses[0].Error == nil || responses[0].Error.Code != mcpErrorInvalidParams {
		t.Fatalf("want one invalid-params error, got %+v", responses)
	}
	if sent := broker.seen(); len(sent) != 0 {
		t.Fatalf("the call was run anyway: %d request(s) sent", len(sent))
	}
}

// A client that sends without end has no more than agentMessagingMCPMaxCalls
// messages answered at once; the rest wait unread and are all answered.
func TestMCPServerAnswersABoundedNumberAtOnce(t *testing.T) {
	broker := newMessagingBroker(t)
	endpoint := newTestMessagingEndpoint(t, broker)
	var atOnce, most atomic.Int32
	broker.setAnswer(func(operation string, body map[string]any) (int, string) {
		now := atOnce.Add(1)
		for seen := most.Load(); now > seen && !most.CompareAndSwap(seen, now); seen = most.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		atOnce.Add(-1)
		return defaultMessagingAnswer(operation, body)
	})
	deps := messagingDeps(endpoint, testMessagingPID, nil)
	const total = agentMessagingMCPMaxCalls * 3
	var input strings.Builder
	for i := 1; i <= total; i++ {
		fmt.Fprintf(&input, `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"%s","arguments":{}}}`+"\n", i, agentMessagingToolList)
	}

	responses := runMCP(t, deps, input.String())
	if len(responses) != total {
		t.Fatalf("%d answers, want %d", len(responses), total)
	}
	if got := most.Load(); got > agentMessagingMCPMaxCalls {
		t.Fatalf("%d calls ran at once, want at most %d", got, agentMessagingMCPMaxCalls)
	}
}

func TestMCPServerOffersExactlyTheThreeTools(t *testing.T) {
	deps := sessionEndpointClient{address: func() string { return "" }, owner: func() string { return "" }, timeout: time.Second,
		dial: func(string, time.Duration) (io.ReadWriteCloser, error) { return nil, errors.New("not dialed here") }}
	responses := runMCP(t, deps,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{}}}`+"\n"+
			`{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n"+
			`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`+"\n"+
			`{"jsonrpc":"2.0","id":3,"method":"ping"}`+"\n"+
			`{"jsonrpc":"2.0","id":4,"method":"resources/list"}`+"\n"+
			`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"continue_coding_session","arguments":{"messageId":"`+testMessagingMessageID+`"}}}`+"\n"+
			`not json`+"\n")
	byID := map[string]mcpTestResponse{}
	for _, r := range responses {
		byID[string(r.ID)] = r
	}
	// The notification gets no answer: five requests and one unreadable line.
	if len(responses) != 6 {
		t.Fatalf("%d answers, want 6: %+v", len(responses), responses)
	}
	var initialized struct {
		ProtocolVersion string
		Capabilities    map[string]any
		ServerInfo      struct{ Name, Version string }
	}
	if err := json.Unmarshal(byID["1"].Result, &initialized); err != nil || initialized.ProtocolVersion != "2024-11-05" ||
		initialized.Capabilities["tools"] == nil || initialized.ServerInfo.Name != "aiexpedite" || initialized.ServerInfo.Version != Version {
		t.Fatalf("initialize answered %s (%v)", byID["1"].Result, err)
	}
	var listed struct {
		Tools []struct {
			Name, Description string
			InputSchema       struct {
				Type       string
				Properties map[string]any
				Required   []string
			}
		}
	}
	if err := json.Unmarshal(byID["2"].Result, &listed); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
		if tool.Description == "" || tool.InputSchema.Type != "object" {
			t.Errorf("tool %s lacks a description or an object schema", tool.Name)
		}
		// Nothing a caller could say about who it is.
		for _, private := range []string{"callerSessionId", "workspaceID", "nonce", "contractVersion", "messageId"} {
			if _, has := tool.InputSchema.Properties[private]; has {
				t.Errorf("tool %s takes %s", tool.Name, private)
			}
		}
	}
	// shared-constants AGENT_MESSAGING_TOOL_NAMES, and no `continue`.
	if got := strings.Join(names, ","); got != "list_coding_sessions,read_coding_session,send_coding_session_message" {
		t.Fatalf("tools = %s", got)
	}
	if byID["3"].Error != nil || string(byID["3"].Result) != "{}" {
		t.Fatalf("ping answered %+v", byID["3"])
	}
	if byID["4"].Error == nil || byID["4"].Error.Code != mcpErrorMethodNotFound {
		t.Fatalf("an unknown method answered %+v", byID["4"])
	}
	if byID["5"].Error == nil || byID["5"].Error.Code != mcpErrorInvalidParams {
		t.Fatalf("an unknown tool answered %+v", byID["5"])
	}
	if byID["null"].Error == nil || byID["null"].Error.Code != mcpErrorParse {
		t.Fatalf("an unreadable line answered %+v", byID["null"])
	}
}

// One client code path: a tool call and the command give the same answer for
// the same input, refusals and failures included.
func TestCommandAndMCPServerGiveTheSameAnswer(t *testing.T) {
	broker := newMessagingBroker(t)
	deps := messagingDeps(newTestMessagingEndpoint(t, broker), testMessagingPID, nil)
	stranger := messagingDeps(newTestMessagingEndpoint(t, broker), testMessagingPID+1, nil)
	noApp := defaultAgentMessagingClient()
	noApp.dial = func(string, time.Duration) (io.ReadWriteCloser, error) { return nil, errors.New("no such socket") }
	message := "Please review the <auth> change — thanks ✓"

	cases := []struct {
		name      string
		deps      sessionEndpointClient
		answer    func(string, map[string]any) (int, string)
		args      []string
		stdin     string
		tool      string
		arguments map[string]any
		exit      int
	}{
		{name: "list", deps: deps, args: []string{"list", "--query", "login", "--include-ended"},
			tool: agentMessagingToolList, arguments: map[string]any{"query": "login", "includeEnded": true}},
		{name: "read", deps: deps, args: []string{"read", testMessagingPeerKey},
			tool: agentMessagingToolRead, arguments: map[string]any{"sessionKey": testMessagingPeerKey}},
		{name: "send by key", deps: deps, args: []string{"send", testMessagingPeerKey, "--key", "k-1"}, stdin: message,
			tool: agentMessagingToolSend, arguments: map[string]any{"sessionKey": testMessagingPeerKey, "text": message, "idempotencyKey": "k-1"}},
		{name: "send by title", deps: deps, args: []string{"send", "--title", "Fix login", "--provider", "Codex", "--computer", "Studio", "--key", "k-2"}, stdin: message,
			tool: agentMessagingToolSend, arguments: map[string]any{"title": "Fix login", "provider": "Codex", "computer": "Studio", "text": message, "idempotencyKey": "k-2"}},
		{name: "refused by the broker", deps: deps, exit: sessionEndpointExitRefused,
			answer: func(string, map[string]any) (int, string) {
				return 200, `{"contractVersion":1,"deliveryStatus":"notSent","messageId":null,"code":"AGENT_MESSAGE_PERMISSION_MISMATCH","reason":"That session cannot be held to your limits","nextStep":"none","candidates":[],"message":"Not sent."}`
			},
			args: []string{"send", testMessagingPeerKey, "--key", "k-3"}, stdin: message,
			tool: agentMessagingToolSend, arguments: map[string]any{"sessionKey": testMessagingPeerKey, "text": message, "idempotencyKey": "k-3"}},
		{name: "too large", deps: deps, exit: sessionEndpointExitRefused,
			args: []string{"send", testMessagingPeerKey, "--key", "k-4"}, stdin: strings.Repeat("x", agentMessagingMaxTextBytes+1),
			tool: agentMessagingToolSend, arguments: map[string]any{"sessionKey": testMessagingPeerKey, "text": strings.Repeat("x", agentMessagingMaxTextBytes+1), "idempotencyKey": "k-4"}},
		{name: "malformed", deps: deps, exit: sessionEndpointExitUsage, args: []string{"read", "nope"},
			tool: agentMessagingToolRead, arguments: map[string]any{"sessionKey": "nope"}},
		{name: "not a session of the app", deps: stranger, exit: sessionEndpointExitRefused, args: []string{"list"},
			tool: agentMessagingToolList, arguments: map[string]any{}},
		{name: "the app is not running", deps: noApp, exit: sessionEndpointExitNoApp, args: []string{"list"},
			tool: agentMessagingToolList, arguments: map[string]any{}},
		{name: "transport refusal", deps: deps, exit: sessionEndpointExitSignature,
			answer: func(string, map[string]any) (int, string) {
				return 401, `{"code":"AGENT_MESSAGING_SIGNATURE_INVALID","message":"Check the clock."}`
			},
			args: []string{"list"}, tool: agentMessagingToolList, arguments: map[string]any{}},
	}
	for _, c := range cases {
		answer := c.answer
		if answer == nil {
			answer = defaultMessagingAnswer
		}
		broker.setAnswer(answer)
		code, stdout, _ := runSessions(t, c.deps, c.stdin, c.args...)
		text, isError := mcpToolCall(t, c.deps, c.tool, c.arguments)
		if code != c.exit {
			t.Errorf("%s: the command exited %d, want %d", c.name, code, c.exit)
		}
		if strings.TrimSuffix(stdout, "\n") != text {
			t.Errorf("%s: the command printed\n  %s\nand the tool answered\n  %s", c.name, stdout, text)
		}
		if isError != (code != sessionEndpointExitOK) {
			t.Errorf("%s: isError = %v beside exit %d", c.name, isError, code)
		}
	}
}

func TestAgentMessagingCapabilityOnlyWhileTheEndpointListens(t *testing.T) {
	shim, listening := webPullShimInstalled.Load(), sessionEndpointListening.Load()
	defer webPullShimInstalled.Store(shim)
	defer sessionEndpointListening.Store(listening)

	webPullShimInstalled.Store(true)
	sessionEndpointListening.Store(false)
	if currentAgentMessagingCapability() != nil {
		t.Fatal("messaging reported without a listening endpoint")
	}
	sessionEndpointListening.Store(true)
	// The wire shape deviceSupportsAgentMessaging reads, as the machine reports it.
	encoded, _ := json.Marshal(capabilitiesInfo{AgentMessaging: newMachineCapabilities().AgentMessaging})
	if !strings.Contains(string(encoded), `"agentMessaging":{"supported":true,"contractVersion":1}`) {
		t.Fatalf("wire shape: %s", encoded)
	}
	// Without the `aiexpedite` command no session could run `sessions`.
	webPullShimInstalled.Store(false)
	if currentAgentMessagingCapability() != nil {
		t.Fatal("messaging reported without the aiexpedite command")
	}
}

/* --------------------------------------------------------------------------
   The signed start flag
   -------------------------------------------------------------------------- */

// agentMessagingEnabled decides whether a Codex session gets the messaging
// tools, so it is part of what terminal-service signs: after permissionMode,
// before readOnly, and left out when false (an older service signs the same
// bytes as before).
func TestSignedAgentMessagingEnabled_SitsBetweenPermissionModeAndReadOnly(t *testing.T) {
	cmd := signedExecIDFixture()
	cmd.PermissionMode = permissionModeFullAuto
	cmd.AgentMessagingEnabled = true
	cmd.ReadOnly = true
	canonical, onHMAC := canonicalAndHMAC(t, cmd)
	order := []string{`"permissionMode":"fullAuto"`, `"agentMessagingEnabled":true`, `"readOnly":true`}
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
	if !strings.HasSuffix(canonical, `"agentMessagingEnabled":true,"readOnly":true}`) {
		t.Fatalf("agentMessagingEnabled is not directly before readOnly: %s", canonical)
	}
	// Absent, the canonical is byte-identical to an older agent's.
	plain, _ := canonicalAndHMAC(t, signedExecIDFixture())
	if strings.Contains(plain, "agentMessagingEnabled") {
		t.Fatalf("an absent agentMessagingEnabled reached the canonical: %s", plain)
	}
	// Turning it on in transit breaks the signature.
	cmd.AgentMessagingEnabled = false
	if _, offHMAC := canonicalAndHMAC(t, cmd); offHMAC == onHMAC {
		t.Fatal("agentMessagingEnabled is not covered by the HMAC")
	}

	// The start command carries it under the same key.
	var decoded commandMsg
	if err := json.Unmarshal([]byte(`{"type":"codex_appserver_start","agentMessagingEnabled":true}`), &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.AgentMessagingEnabled {
		t.Fatal("agentMessagingEnabled was not read from the command")
	}
}
