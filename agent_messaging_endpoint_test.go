package main

// The local endpoint of cross-session messaging: who is calling, what is
// signed, and what never crosses the socket. The tests with a real listener
// and real processes run on macOS, Linux and Windows alike: the socket or the
// pipe, the peer's process id, and the process's session are each platform's
// own (agent_messaging_endpoint_unix.go / _windows.go, process_ownership_*.go).

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// mockAgentMessagingCallerMode is a session's process running
// `aiexpedite sessions list` (runMockCLI): it waits for a line on stdin, so the
// test can record it as a session first, then writes its exit code and its
// stdout to the file named in mockAgentMessagingResultEnv.
const (
	mockAgentMessagingCallerMode = "agent-messaging-caller"
	mockAgentMessagingAddressEnv = "TEST_AGENT_MESSAGING_ADDRESS"
	mockAgentMessagingResultEnv  = "TEST_AGENT_MESSAGING_RESULT"
)

func runMockAgentMessagingCaller() {
	_, _ = io.ReadAll(io.LimitReader(os.Stdin, 3)) // "go\n"
	deps := defaultAgentMessagingDeps()
	deps.address = func() string { return os.Getenv(mockAgentMessagingAddressEnv) }
	deps.timeout = 20 * time.Second
	var stdout, stderr strings.Builder
	code := runAgentMessagingCommand([]string{"list", "--query", "login"}, strings.NewReader(""), &stdout, &stderr, deps)
	result := fmt.Sprintf("%d\n%s", code, stdout.String())
	path := os.Getenv(mockAgentMessagingResultEnv)
	if err := os.WriteFile(path+".tmp", []byte(result), 0o600); err != nil {
		os.Exit(90)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		os.Exit(91)
	}
	os.Exit(0)
}

var testMessagingAddressCounter atomic.Int64

// testAgentMessagingAddress is an endpoint address of the test's own: a pipe
// name nobody else uses, or a socket path short enough for macOS (104 bytes;
// the suite's own temporary directory is longer than that, so /tmp it is).
func testAgentMessagingAddress(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`\\.\pipe\aiexpedite-test-%d-%d`, os.Getpid(), testMessagingAddressCounter.Add(1))
	}
	dir, err := os.MkdirTemp("/tmp", "aix-am-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, agentMessagingSocketNameForTests)
}

const agentMessagingSocketNameForTests = "s.sock"

// tappingListener records every byte of every connection it accepts.
type tappingListener struct {
	agentMessagingListener
	tap *wireTap
}

type tappingConn struct {
	agentMessagingConn
	tap *wireTap
}

func (l *tappingListener) Accept() (agentMessagingConn, error) {
	conn, err := l.agentMessagingListener.Accept()
	if err != nil {
		return nil, err
	}
	return &tappingConn{agentMessagingConn: conn, tap: l.tap}, nil
}

func (c *tappingConn) Read(p []byte) (int, error) {
	n, err := c.agentMessagingConn.Read(p)
	c.tap.note(&c.tap.fromCallers, p[:n])
	return n, err
}

func (c *tappingConn) Write(p []byte) (int, error) {
	c.tap.note(&c.tap.toCallers, p)
	return c.agentMessagingConn.Write(p)
}

// serveTestMessagingEndpoint listens at a fresh address with the platform's
// own listener and serves endpoint there until the test ends.
func serveTestMessagingEndpoint(t *testing.T, endpoint *agentMessagingEndpoint) (address string, tap *wireTap) {
	t.Helper()
	address = testAgentMessagingAddress(t)
	listener, err := listenAgentMessaging(address)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	tap = &wireTap{}
	endpoint.listener = &tappingListener{agentMessagingListener: listener, tap: tap}
	served := make(chan struct{})
	go func() {
		endpoint.serve()
		close(served)
	}()
	t.Cleanup(func() {
		endpoint.Close()
		select {
		case <-served:
		case <-time.After(10 * time.Second):
			t.Error("the endpoint did not stop serving")
		}
	})
	return address, tap
}

func readMessagingCallerResult(t *testing.T, path string) (int, string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(path); err == nil {
			code, stdout, _ := strings.Cut(string(raw), "\n")
			var exit int
			if _, err := fmt.Sscanf(code, "%d", &exit); err != nil {
				t.Fatalf("unreadable result %q", raw)
			}
			return exit, stdout
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the caller never wrote %s", path)
	return 0, ""
}

// The whole path with nothing faked between a session's process and the
// broker: a process the app recorded as a session's is identified from the
// operating system, its request is signed with the app's own record of that
// session, and a process the app did not start is refused before anything is
// sent. The device secret never crosses the socket either way.
func TestAgentMessagingEndpoint_IdentifiesTheCallingSessionProcess(t *testing.T) {
	if unsupportedIdentityPlatform() {
		t.Skip("no process identity on this platform")
	}
	const bootID = "boot-am-real"
	broker := newMessagingBroker(t)
	ledger := newRealLedger(t, filepath.Join(t.TempDir(), spawnLedgerFileName), bootID)
	endpoint := newTestMessagingEndpoint(t, broker)
	endpoint.identify = agentMessagingIdentifier{
		sessionOf: ledger.SessionOfProcess,
		ownerOf:   func(sessionID string) string { return sessionOwnerValue(bootID, sessionID) },
		record: func(sessionID string) (agentMessagingSessionRecord, bool) {
			return agentMessagingSessionRecord{WorkspaceID: testMessagingWorkspace}, sessionID == testMessagingSession
		},
	}.identify
	address, tap := serveTestMessagingEndpoint(t, endpoint)
	owner := sessionOwnerValue(bootID, testMessagingSession)

	startCaller := func(resultName string) (resultPath string, release func()) {
		resultPath = filepath.Join(t.TempDir(), resultName)
		cmd, stdin := startLedgerChild(t, mockAgentMessagingCallerMode,
			sessionOwnerEnvVar, owner,
			mockAgentMessagingAddressEnv, address,
			mockAgentMessagingResultEnv, resultPath)
		if resultName == "session.txt" {
			// What every spawn path does for a session's process.
			ledger.BeginSpawn(testMessagingSession)
			ledger.TrackProcess(testMessagingSession, cmd.Process, startedSuspended(cmd))
		}
		return resultPath, func() {
			if _, err := stdin.Write([]byte("go\n")); err != nil {
				t.Fatal(err)
			}
		}
	}

	// A process the app started for a session.
	sessionResult, release := startCaller("session.txt")
	release()
	exit, stdout := readMessagingCallerResult(t, sessionResult)
	if exit != agentMessagingExitOK || !strings.Contains(stdout, testMessagingPeerKey) {
		t.Fatalf("the session's process got exit %d, stdout %q", exit, stdout)
	}
	request := broker.only()
	if request.Operation != agentMessagingOpList || request.Body["callerSessionId"] != testMessagingSession ||
		request.Body["workspaceID"] != testMessagingWorkspace || request.Body["query"] != "login" {
		t.Fatalf("the broker got %s %s", request.Operation, request.Raw)
	}

	// A process with the very same marker that the app did not start: the
	// marker alone proves nothing.
	strangerResult, release := startCaller("stranger.txt")
	release()
	exit, stdout = readMessagingCallerResult(t, strangerResult)
	var refusal struct {
		Code      string
		Messaging struct {
			Enabled bool
			Reason  string
		}
		Sessions []any
	}
	if err := json.Unmarshal([]byte(stdout), &refusal); err != nil {
		t.Fatalf("stdout %q: %v", stdout, err)
	}
	if exit != agentMessagingExitRefused || refusal.Code != "AGENT_MESSAGING_DISABLED" || refusal.Messaging.Enabled ||
		refusal.Messaging.Reason != agentMessagingNotASessionReason || len(refusal.Sessions) != 0 {
		t.Fatalf("a process of no session got exit %d, stdout %q", exit, stdout)
	}
	if n := len(broker.seen()); n != 1 {
		t.Fatalf("a refused caller's request reached the broker (%d requests)", n)
	}

	if wire := tap.String(); strings.Contains(wire, testMessagingSecret) || !strings.Contains(wire, testMessagingPeerKey) {
		t.Fatalf("the socket carried the device secret, or not the answer: %q", wire)
	}
	if answers := tap.Answers(); strings.Contains(answers, testMessagingSession) || strings.Contains(answers, testMessagingWorkspace) {
		t.Fatalf("an answer named the caller's session or workspace: %q", answers)
	}
}

// Only a session that is open in THIS boot's ledger owns a process: not the
// test itself, not another boot's ledger, and not a session that was released.
func TestSessionOfProcess_OnlyOpenSessionsOfThisBoot(t *testing.T) {
	if unsupportedIdentityPlatform() {
		t.Skip("no process identity on this platform")
	}
	const bootID = "boot-am-open"
	owner := sessionOwnerValue(bootID, "s-open")
	ledger := newRealLedger(t, filepath.Join(t.TempDir(), spawnLedgerFileName), bootID)
	cmd, _ := startLedgerChild(t, "grok-smoke-hang", sessionOwnerEnvVar, owner)
	ledger.BeginSpawn("s-open")
	ledger.TrackProcess("s-open", cmd.Process, startedSuspended(cmd))

	if got, ok := ledger.SessionOfProcess(cmd.Process.Pid); !ok || got != "s-open" {
		t.Fatalf("the session's own process = %q, %v", got, ok)
	}
	if got, ok := ledger.SessionOfProcess(os.Getpid()); ok {
		t.Fatalf("the test itself was taken for session %q", got)
	}
	if _, ok := ledger.SessionOfProcess(0); ok {
		t.Fatal("pid 0 has a session")
	}
	// Another boot's ledger knows nothing of this process.
	other := newRealLedger(t, filepath.Join(t.TempDir(), spawnLedgerFileName), "boot-am-other")
	if got, ok := other.SessionOfProcess(cmd.Process.Pid); ok {
		t.Fatalf("another boot's ledger named session %q", got)
	}
	// The session ends while its process still runs: the record stays as
	// evidence for the next boot, and names no session any more.
	ledger.ReleaseSession("s-open")
	if got, ok := ledger.SessionOfProcess(cmd.Process.Pid); ok {
		t.Fatalf("a released session still owns its process (%q)", got)
	}
}

/* --------------------------------------------------------------------------
   Who is calling
   -------------------------------------------------------------------------- */

func TestAgentMessagingIdentifier(t *testing.T) {
	record := agentMessagingSessionRecord{WorkspaceID: "ws-1"}
	found := true
	identifier := agentMessagingIdentifier{
		sessionOf: func(pid int) (string, bool) { return "s-1", pid == 7 },
		ownerOf:   func(sessionID string) string { return sessionOwnerValue("boot", sessionID) },
		record:    func(string) (agentMessagingSessionRecord, bool) { return record, found },
	}
	good := sessionOwnerValue("boot", "s-1")

	if caller, reason := identifier.identify(7, good); reason != "" || caller != (agentMessagingCaller{SessionID: "s-1", WorkspaceID: "ws-1"}) {
		t.Fatalf("identify = %+v, %q", caller, reason)
	}
	refused := func(name string, pid int, owner, want string) {
		t.Helper()
		if caller, reason := identifier.identify(pid, owner); reason != want || caller != (agentMessagingCaller{}) {
			t.Errorf("%s: identify = %+v, %q; want refusal %q", name, caller, reason, want)
		}
	}
	// No session process above the caller: the marker changes nothing.
	refused("no session", 8, good, agentMessagingNotASessionReason)
	// The process is a session's, but its marker names another session, an
	// earlier boot, or nothing.
	refused("another session's marker", 7, sessionOwnerValue("boot", "s-2"), agentMessagingNotASessionReason)
	refused("another boot's marker", 7, sessionOwnerValue("boot-0", "s-1"), agentMessagingNotASessionReason)
	refused("no marker", 7, "", agentMessagingNotASessionReason)

	record = agentMessagingSessionRecord{WorkspaceID: "ws-1", ReadOnly: true}
	refused("read-only", 7, good, agentMessagingReadOnlyReason)
	record = agentMessagingSessionRecord{WorkspaceID: "ws-1", Ending: true}
	refused("ending", 7, good, agentMessagingEndingReason)
	record = agentMessagingSessionRecord{}
	refused("no workspace on record", 7, good, agentMessagingNotASessionReason)
	record, found = agentMessagingSessionRecord{WorkspaceID: "ws-1"}, false
	refused("no record", 7, good, agentMessagingNotASessionReason)
}

// The app's own record of a session: its workspace, whether it is read-only,
// and whether it is ending.
func TestLookupAgentMessagingSession(t *testing.T) {
	previousSessions, previousCodex := globalSessionManager, globalCodexAppServerManager
	defer func() { globalSessionManager, globalCodexAppServerManager = previousSessions, previousCodex }()
	globalSessionManager = &SessionManager{sessions: map[string]*CLISession{}}
	globalCodexAppServerManager = NewCodexAppServerManager(nil)

	globalSessionManager.sessions["s-live"] = &CLISession{Status: "running", WorkspaceID: "ws-1"}
	globalSessionManager.sessions["s-review"] = &CLISession{Status: "running", WorkspaceID: "ws-1", readOnly: true}
	globalSessionManager.sessions["s-ended"] = &CLISession{Status: "ended", WorkspaceID: "ws-1"}
	stopping := &CLISession{Status: "running", WorkspaceID: "ws-1"}
	stopping.requestStop()
	globalSessionManager.sessions["s-stopping"] = stopping
	globalCodexAppServerManager.sessions["s-codex"] = &CodexAppServerSession{ID: "s-codex", status: "running", WorkspaceID: "ws-2"}
	codexStopping := &CodexAppServerSession{ID: "s-codex-stopping", status: "running", WorkspaceID: "ws-2"}
	codexStopping.requestStop()
	globalCodexAppServerManager.sessions["s-codex-stopping"] = codexStopping

	for id, want := range map[string]agentMessagingSessionRecord{
		"s-live":           {WorkspaceID: "ws-1"},
		"s-review":         {WorkspaceID: "ws-1", ReadOnly: true},
		"s-ended":          {WorkspaceID: "ws-1", Ending: true},
		"s-stopping":       {WorkspaceID: "ws-1", Ending: true},
		"s-codex":          {WorkspaceID: "ws-2"},
		"s-codex-stopping": {WorkspaceID: "ws-2", Ending: true},
	} {
		if got, ok := lookupAgentMessagingSession(id); !ok || got != want {
			t.Errorf("%s: record = %+v, %v; want %+v", id, got, ok, want)
		}
	}
	for _, id := range []string{"", "s-unknown"} {
		if got, ok := lookupAgentMessagingSession(id); ok {
			t.Errorf("%q has a record: %+v", id, got)
		}
	}
}

/* --------------------------------------------------------------------------
   What is signed and what is answered
   -------------------------------------------------------------------------- */

// askEndpoint writes one raw request line as the test's caller and returns the
// app's answer line.
func askEndpoint(t *testing.T, endpoint *agentMessagingEndpoint, pid int, tap *wireTap, line string) agentMessagingLocalResponse {
	t.Helper()
	conn, err := messagingDeps(endpoint, pid, tap).dial("", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(line + "\n")); err != nil {
		t.Fatal(err)
	}
	raw, err := readAgentMessagingLine(conn, agentMessagingLocalMaxResponseBytes)
	if err != nil {
		t.Fatalf("no answer line: %v", err)
	}
	var response agentMessagingLocalResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		t.Fatalf("answer %q: %v", raw, err)
	}
	return response
}

// The four identity fields are the app's own. Whatever a caller writes into
// its request, they come from the app's record of the session it was proven
// to be, with a nonce of the app's making; the secret stays in the app.
func TestAgentMessagingEndpoint_SignsItsOwnRecordOfTheCaller(t *testing.T) {
	broker := newMessagingBroker(t)
	endpoint := newTestMessagingEndpoint(t, broker)
	tap := &wireTap{}

	forged := `{"v":1,"operation":"send","owner":"` + testMessagingOwner() + `",` +
		`"callerSessionId":"session-of-somebody-else","workspaceID":"ws-other",` +
		`"params":{"sessionKey":"` + testMessagingPeerKey + `","text":"hello","idempotencyKey":"k-1",` +
		`"callerSessionId":"session-of-somebody-else","workspaceID":"ws-other","contractVersion":99,"nonce":"chosen","messageId":"` + testMessagingMessageID + `"}}`
	response := askEndpoint(t, endpoint, testMessagingPID, tap, forged)
	if response.Outcome != agentMessagingLocalAnswer {
		t.Fatalf("answer = %+v", response)
	}
	request := broker.only()
	want := map[string]any{
		"contractVersion": float64(agentMessagingContractVersion),
		"workspaceID":     testMessagingWorkspace,
		"callerSessionId": testMessagingSession,
		"sessionKey":      testMessagingPeerKey,
		"text":            "hello",
		"idempotencyKey":  "k-1",
	}
	nonce, _ := request.Body["nonce"].(string)
	if len(nonce) != 32 || nonce == "chosen" || strings.Trim(nonce, "0123456789abcdef") != "" {
		t.Fatalf("nonce = %q", nonce)
	}
	delete(request.Body, "nonce")
	if fmt.Sprint(request.Body) != fmt.Sprint(want) {
		t.Fatalf("the signed body is %s", request.Raw)
	}
	// A new nonce per request.
	askEndpoint(t, endpoint, testMessagingPID, tap, forged)
	if again, _ := broker.seen()[1].Body["nonce"].(string); again == nonce || len(again) != 32 {
		t.Fatalf("the second request's nonce is %q after %q", again, nonce)
	}

	// The secret crosses in neither direction; what the app signed with it
	// and for whom is in none of its answers.
	if strings.Contains(tap.String(), testMessagingSecret) {
		t.Error("the socket carried the device secret")
	}
	answers := tap.Answers()
	for _, private := range []string{testMessagingAgent, testMessagingSession, testMessagingWorkspace, nonce} {
		if strings.Contains(answers, private) {
			t.Errorf("an answer carried %q", private)
		}
	}
	if !strings.Contains(answers, testMessagingMessageID) {
		t.Fatalf("the tap missed the answers: %q", answers)
	}
}

// No answer contains callerSessionId, workspaceID, a raw session id or a path,
// whatever a server sent; every other field passes, known here or not.
func TestAgentMessagingEndpoint_AnswersCarryNoPrivateFields(t *testing.T) {
	broker := newMessagingBroker(t)
	endpoint := newTestMessagingEndpoint(t, broker)
	broker.setAnswer(func(string, map[string]any) (int, string) {
		return 200, `{"contractVersion":1,"callerSessionId":"` + testMessagingSession + `","workspaceID":"` + testMessagingWorkspace + `",` +
			`"messaging":{"enabled":true,"reason":null},"truncated":false,"somethingNew":{"kept":[1,2.50,9007199254740993]},` +
			`"sessions":[{"sessionKey":"` + testMessagingPeerKey + `","sessionID":"raw-session","conversationId":"raw-conversation","cwd":"/Users/someone/project",` +
			`"folderName":"project","computer":{"agentId":"agent-2","deviceName":"Studio","online":true,"cwd":"/secret"}}]}`
	})
	response := askEndpoint(t, endpoint, testMessagingPID, nil, `{"v":1,"operation":"list","owner":"`+testMessagingOwner()+`","params":{}}`)
	answer := string(response.Answer)
	for _, private := range []string{"callerSessionId", "workspaceID", "sessionID", "conversationId", "cwd",
		testMessagingSession, testMessagingWorkspace, "raw-session", "raw-conversation", "/Users/someone", "/secret"} {
		if strings.Contains(answer, private) {
			t.Errorf("the answer carries %q: %s", private, answer)
		}
	}
	for _, kept := range []string{testMessagingPeerKey, `"folderName":"project"`, `"deviceName":"Studio"`, `"kept":[1,2.50,9007199254740993]`, `"truncated":false`} {
		if !strings.Contains(answer, kept) {
			t.Errorf("the answer lost %s: %s", kept, answer)
		}
	}
}

func TestAgentMessagingEndpoint_RefusesLocallyBeforeAnythingIsSent(t *testing.T) {
	broker := newMessagingBroker(t)
	endpoint := newTestMessagingEndpoint(t, broker)
	owner := testMessagingOwner()
	send := func(text string) string {
		line, _ := json.Marshal(agentMessagingLocalRequest{Version: 1, Operation: "send", Owner: owner,
			Params: agentMessagingParams{SessionKey: testMessagingPeerKey, Text: text, IdempotencyKey: "k"}})
		return string(line)
	}
	list := `{"v":1,"operation":"list","owner":"` + owner + `","params":{}}`

	cases := []struct {
		name    string
		pid     int
		line    string
		arrange func()
		outcome string
		code    string
	}{
		// `continue` is the app's own operation: no caller can ask for it.
		{name: "continue", pid: testMessagingPID,
			line:    `{"v":1,"operation":"continue","owner":"` + owner + `","params":{"messageId":"` + testMessagingMessageID + `"}}`,
			outcome: agentMessagingLocalFailed, code: "INVALID_REQUEST"},
		{name: "unknown operation", pid: testMessagingPID, line: `{"v":1,"operation":"delete","owner":"` + owner + `","params":{}}`,
			outcome: agentMessagingLocalFailed, code: "INVALID_REQUEST"},
		{name: "another protocol version", pid: testMessagingPID, line: `{"v":2,"operation":"list","owner":"` + owner + `","params":{}}`,
			outcome: agentMessagingLocalFailed, code: "INVALID_REQUEST"},
		{name: "not JSON", pid: testMessagingPID, line: `list please`, outcome: agentMessagingLocalFailed, code: "INVALID_REQUEST"},
		{name: "malformed read", pid: testMessagingPID, line: `{"v":1,"operation":"read","owner":"` + owner + `","params":{"sessionKey":"../../etc"}}`,
			outcome: agentMessagingLocalFailed, code: "INVALID_REQUEST"},
		// The app checks the size too: a caller that skipped the command's check.
		{name: "too large", pid: testMessagingPID, line: send(strings.Repeat("x", agentMessagingMaxTextBytes+1)),
			outcome: agentMessagingLocalRefused, code: "AGENT_MESSAGE_TOO_LARGE"},
		{name: "no session", pid: testMessagingPID + 1, line: list, outcome: agentMessagingLocalRefused, code: "AGENT_MESSAGING_DISABLED"},
		{name: "unknown peer", pid: 0, line: list, outcome: agentMessagingLocalRefused, code: "AGENT_MESSAGING_DISABLED"},
		{name: "wrong marker", pid: testMessagingPID,
			line:    `{"v":1,"operation":"list","owner":"` + sessionOwnerValue("boot-am", "another-session") + `","params":{}}`,
			outcome: agentMessagingLocalRefused, code: "AGENT_MESSAGING_DISABLED"},
		{name: "disconnected from the cloud", pid: testMessagingPID, line: list, arrange: func() { endpoint.offline = func() bool { return true } },
			outcome: agentMessagingLocalFailed, code: "DEVICE_NOT_READY"},
		{name: "not registered", pid: testMessagingPID, line: list, arrange: func() {
			endpoint.offline = func() bool { return false }
			endpoint.credentials = func() (string, string) { return "", "" }
		}, outcome: agentMessagingLocalFailed, code: "DEVICE_NOT_READY"},
	}
	for _, c := range cases {
		if c.arrange != nil {
			c.arrange()
		}
		response := askEndpoint(t, endpoint, c.pid, nil, c.line)
		if response.Outcome != c.outcome || response.Code != c.code || response.Message == "" || len(response.Answer) != 0 {
			t.Errorf("%s: answer = %+v, want %s %s", c.name, response, c.outcome, c.code)
		}
	}
	if n := len(broker.seen()); n != 0 {
		t.Fatalf("%d refused requests reached the broker", n)
	}
}

// When a send answers `reconnecting: true`, the app itself posts a signed
// `continue` for that message and keeps it open: the caller has its queued
// answer long before, and never posts `continue` itself.
func TestAgentMessagingEndpoint_ContinuesAReconnectInTheBackground(t *testing.T) {
	broker := newMessagingBroker(t)
	endpoint := newTestMessagingEndpoint(t, broker)
	releaseContinue := make(chan struct{})
	continued := make(chan struct{}, 4)
	broker.setAnswer(func(operation string, body map[string]any) (int, string) {
		if operation == agentMessagingOpContinue {
			continued <- struct{}{}
			<-releaseContinue
			return 200, `{"contractVersion":1,"deliveryStatus":"delivered","messageId":"` + testMessagingMessageID + `","code":null,"message":"Delivered."}`
		}
		return 200, `{"contractVersion":1,"deliveryStatus":"queued","messageId":"` + testMessagingMessageID +
			`","code":null,"queuedReason":"reconnecting","reconnecting":true,"endedAgo":"ended 3 hours ago","staleContext":true,"message":"Reconnecting the session."}`
	})
	deps := messagingDeps(endpoint, testMessagingPID, nil)

	code, stdout, _ := runSessions(t, deps, "wake up", "send", testMessagingPeerKey, "--key", "k-wake")
	if code != agentMessagingExitOK || !strings.Contains(stdout, `"reconnecting":true`) || !strings.Contains(stdout, `"deliveryStatus":"queued"`) {
		t.Fatalf("send: exit %d, stdout %q", code, stdout)
	}
	select {
	case <-continued:
	case <-time.After(10 * time.Second):
		t.Fatal("the app never posted continue")
	}
	// The same send again while the first continue is open: one continue only.
	if code, _, _ := runSessions(t, deps, "wake up", "send", testMessagingPeerKey, "--key", "k-wake"); code != agentMessagingExitOK {
		t.Fatalf("the repeated send exited %d", code)
	}
	close(releaseContinue)
	endpoint.background.Wait()

	var continues []messagingBrokerRequest
	for _, request := range broker.seen() {
		if request.Operation == agentMessagingOpContinue {
			continues = append(continues, request)
		}
	}
	if len(continues) != 1 {
		t.Fatalf("%d continue requests, want 1", len(continues))
	}
	body := continues[0].Body
	nonce, _ := body["nonce"].(string)
	delete(body, "nonce")
	want := map[string]any{
		"contractVersion": float64(agentMessagingContractVersion),
		"workspaceID":     testMessagingWorkspace,
		"callerSessionId": testMessagingSession,
		"messageId":       testMessagingMessageID,
	}
	if fmt.Sprint(body) != fmt.Sprint(want) || len(nonce) != 32 {
		t.Fatalf("continue was signed over %s", continues[0].Raw)
	}
}

// A `continue` that never reached terminal-service is posted again, newly
// signed; one it refused is not.
func TestAgentMessagingEndpoint_ContinueRetriesOnlyWhatDidNotArrive(t *testing.T) {
	previous := agentMessagingContinueRetryDelay
	agentMessagingContinueRetryDelay = time.Millisecond
	defer func() { agentMessagingContinueRetryDelay = previous }()
	caller := agentMessagingCaller{SessionID: testMessagingSession, WorkspaceID: testMessagingWorkspace}

	broker := newMessagingBroker(t)
	endpoint := newTestMessagingEndpoint(t, broker)
	var attempts atomic.Int32
	broker.setAnswer(func(string, map[string]any) (int, string) {
		if attempts.Add(1) == 1 {
			return http.StatusServiceUnavailable, `upstream`
		}
		return 200, `{"contractVersion":1,"deliveryStatus":"notSent","code":"AGENT_MESSAGE_SESSION_ENDED","message":"It could not be reconnected."}`
	})
	if got := endpoint.continueMessage(caller, testMessagingMessageID); got != "AGENT_MESSAGE_SESSION_ENDED" || attempts.Load() != 2 {
		t.Fatalf("continue ended with %q after %d attempts", got, attempts.Load())
	}
	seen := broker.seen()
	if seen[0].Body["nonce"] == seen[1].Body["nonce"] {
		t.Fatal("the repeated continue reused its nonce")
	}

	attempts.Store(0)
	broker.setAnswer(func(string, map[string]any) (int, string) {
		attempts.Add(1)
		return http.StatusBadRequest, `{"code":"INVALID_REQUEST","message":"No such message."}`
	})
	if got := endpoint.continueMessage(caller, testMessagingMessageID); got != "INVALID_REQUEST" || attempts.Load() != 1 {
		t.Fatalf("a refused continue ended with %q after %d attempts", got, attempts.Load())
	}

	attempts.Store(0)
	broker.setAnswer(func(string, map[string]any) (int, string) {
		attempts.Add(1)
		return http.StatusBadGateway, ``
	})
	if got := endpoint.continueMessage(caller, testMessagingMessageID); got != agentMessagingCodeUnavailable || attempts.Load() != agentMessagingContinueAttempts {
		t.Fatalf("an unreachable continue ended with %q after %d attempts", got, attempts.Load())
	}
}

// An answer that still says `reconnecting` is not the end: another request
// holds the reconnect, and terminal-service expects this computer to come
// back. It does, newly signed each time, until the message is settled or the
// reconnect's own deadline has passed; and it posts nothing while the person
// has the app disconnected from the cloud.
func TestAgentMessagingEndpoint_ContinueComesBackWhileTheReconnectIsUnderWay(t *testing.T) {
	previousDelay, previousDeadline := agentMessagingContinueRetryDelay, agentMessagingReconnectDeadline
	agentMessagingContinueRetryDelay = time.Millisecond
	defer func() {
		agentMessagingContinueRetryDelay, agentMessagingReconnectDeadline = previousDelay, previousDeadline
	}()
	caller := agentMessagingCaller{SessionID: testMessagingSession, WorkspaceID: testMessagingWorkspace}
	const underWay = `{"contractVersion":1,"deliveryStatus":"queued","reconnecting":true,"code":null}`

	broker := newMessagingBroker(t)
	endpoint := newTestMessagingEndpoint(t, broker)
	var attempts atomic.Int32
	broker.setAnswer(func(string, map[string]any) (int, string) {
		// More answers than a request that never arrived would be repeated.
		if attempts.Add(1) <= agentMessagingContinueAttempts+2 {
			return 200, underWay
		}
		return 200, `{"contractVersion":1,"deliveryStatus":"delivered","code":null}`
	})
	if got := endpoint.continueMessage(caller, testMessagingMessageID); got != "delivered" ||
		attempts.Load() != agentMessagingContinueAttempts+3 {
		t.Fatalf("continue ended with %q after %d attempts", got, attempts.Load())
	}
	nonces := map[any]bool{}
	for _, request := range broker.seen() {
		if request.Operation != agentMessagingOpContinue || request.Body["messageId"] != testMessagingMessageID {
			t.Fatalf("unexpected request %s %v", request.Operation, request.Body)
		}
		nonces[request.Body["nonce"]] = true
	}
	if len(nonces) != int(attempts.Load()) {
		t.Fatalf("%d requests carried %d nonces", attempts.Load(), len(nonces))
	}

	// Past the reconnect's deadline the server's own recovery settles it.
	agentMessagingReconnectDeadline = 0
	attempts.Store(0)
	broker.setAnswer(func(string, map[string]any) (int, string) {
		attempts.Add(1)
		return 200, underWay
	})
	if got := endpoint.continueMessage(caller, testMessagingMessageID); got != "queued" || attempts.Load() != 1 {
		t.Fatalf("past the deadline continue ended with %q after %d attempts", got, attempts.Load())
	}

	agentMessagingReconnectDeadline = previousDeadline
	attempts.Store(0)
	endpoint.offline = func() bool { return true }
	if got := endpoint.continueMessage(caller, testMessagingMessageID); got != "offline" || attempts.Load() != 0 {
		t.Fatalf("disconnected from the cloud, continue ended with %q after %d requests", got, attempts.Load())
	}
}

// A send the server took and then failed on may be on record: "try again"
// would send it twice under a new key. The agent is told to ask with the same
// key, as when no answer arrived at all. Reading has nothing to repeat twice.
func TestAgentMessagingEndpoint_ASendAnsweredWithAServerErrorMayHaveBeenAccepted(t *testing.T) {
	broker := newMessagingBroker(t)
	endpoint := newTestMessagingEndpoint(t, broker)
	owner := testMessagingOwner()
	send, _ := json.Marshal(agentMessagingLocalRequest{Version: 1, Operation: "send", Owner: owner,
		Params: agentMessagingParams{SessionKey: testMessagingPeerKey, Text: "hello", IdempotencyKey: "k"}})
	list := `{"v":1,"operation":"list","owner":"` + owner + `","params":{}}`

	for _, c := range []struct {
		status int
		body   string
	}{
		{http.StatusInternalServerError, `{"code":"INTERNAL_ERROR","message":"That could not be done right now."}`},
		{http.StatusBadGateway, ``},
		{http.StatusGatewayTimeout, `<html>upstream timed out</html>`},
	} {
		broker.setAnswer(func(string, map[string]any) (int, string) { return c.status, c.body })
		response := askEndpoint(t, endpoint, testMessagingPID, nil, string(send))
		if response.Outcome != agentMessagingLocalFailed || response.Code != agentMessagingCodeUnavailable ||
			response.Message != agentMessagingNoAnswerSentence(agentMessagingOpSend) || len(response.Answer) != 0 {
			t.Errorf("send answered %d: %+v", c.status, response)
		}
		if response := askEndpoint(t, endpoint, testMessagingPID, nil, list); response.Outcome != agentMessagingLocalFailed ||
			response.Message == agentMessagingNoAnswerSentence(agentMessagingOpSend) || response.Status != c.status {
			t.Errorf("list answered %d: %+v", c.status, response)
		}
	}
	// A refusal is still the server's own word.
	broker.setAnswer(func(string, map[string]any) (int, string) {
		return http.StatusConflict, `{"code":"AGENT_MESSAGING_DISABLED","message":"Cross-session messaging is off."}`
	})
	if response := askEndpoint(t, endpoint, testMessagingPID, nil, string(send)); response.Code != "AGENT_MESSAGING_DISABLED" ||
		response.Message != "Cross-session messaging is off." {
		t.Errorf("a refused send: %+v", response)
	}
}

// failingListener answers Accept from a script: an error, or a caller.
type failingListener struct {
	script chan error
	conns  chan agentMessagingConn
	closed atomic.Bool
}

func (l *failingListener) Accept() (agentMessagingConn, error) {
	if l.closed.Load() {
		return nil, net.ErrClosed
	}
	if err, more := <-l.script; more && err != nil {
		return nil, err
	} else if !more {
		return nil, net.ErrClosed
	}
	return <-l.conns, nil
}

func (l *failingListener) Close() error {
	l.closed.Store(true)
	return nil
}

// An Accept that fails for a moment (no file descriptor left) does not end the
// endpoint; a row of failures does, and then the listener is closed so a
// caller learns at once that nothing is listening.
// A caller's turn covers the work, not the connection: callers that connect
// and send nothing, and callers that were answered and keep their end open,
// leave every turn free for the next request.
func TestAgentMessagingEndpoint_IdleCallersTakeNoOnesTurn(t *testing.T) {
	broker := newMessagingBroker(t)
	endpoint := newTestMessagingEndpoint(t, broker)
	deps := messagingDeps(endpoint, testMessagingPID, nil)
	list := `{"v":1,"operation":"list","owner":"` + testMessagingOwner() + `","params":{}}`

	for i := 0; i < agentMessagingMaxCallers+4; i++ {
		silent, err := deps.dial("", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer silent.Close()

		lingering, err := deps.dial("", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer lingering.Close()
		if _, err := lingering.Write([]byte(list + "\n")); err != nil {
			t.Fatal(err)
		}
		if _, err := readAgentMessagingLine(lingering, agentMessagingLocalMaxResponseBytes); err != nil {
			t.Fatalf("no answer line: %v", err)
		}
	}

	response := askEndpoint(t, endpoint, testMessagingPID, nil, list)
	if response.Outcome == agentMessagingLocalFailed || response.Code == agentMessagingCodeUnavailable {
		t.Fatalf("a request behind idle callers was turned away: %+v", response)
	}
	if got := endpoint.callers.Load(); got != 0 {
		t.Fatalf("%d turns still taken with no request under way", got)
	}
}

func TestAgentMessagingEndpoint_ServeOutlastsAPassingAcceptFailure(t *testing.T) {
	previous := agentMessagingAcceptBackoff
	agentMessagingAcceptBackoff = time.Millisecond
	defer func() { agentMessagingAcceptBackoff = previous }()

	broker := newMessagingBroker(t)
	endpoint := newTestMessagingEndpoint(t, broker)
	listener := &failingListener{script: make(chan error, 64), conns: make(chan agentMessagingConn, 1)}
	endpoint.listener = listener
	served := make(chan struct{})
	go func() {
		endpoint.serve()
		close(served)
	}()

	for i := 0; i < agentMessagingAcceptFailures-1; i++ {
		listener.script <- syscall.EMFILE
	}
	client, server := net.Pipe()
	listener.conns <- &tappedConn{Conn: server, pid: testMessagingPID, tap: &wireTap{}}
	listener.script <- nil
	if _, err := client.Write([]byte(`{"v":1,"operation":"list","owner":"` + testMessagingOwner() + `","params":{}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := readAgentMessagingLine(client, agentMessagingLocalMaxResponseBytes); err != nil {
		t.Fatalf("the caller after the failures got no answer: %v", err)
	}
	client.Close()
	if listener.closed.Load() {
		t.Fatal("passing failures closed the endpoint")
	}

	for i := 0; i < agentMessagingAcceptFailures; i++ {
		listener.script <- syscall.EMFILE
	}
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("a row of failures did not end the endpoint")
	}
	if !listener.closed.Load() {
		t.Fatal("the endpoint stopped accepting and left its listener open")
	}
}

// The listener is the person's own: on macOS and Linux a socket of mode 0600.
// It replaces a socket a dead app left behind, leaves a live one alone, and
// never removes a file that is no socket.
func TestAgentMessagingListener_IsForThisUserOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a pipe has no mode: its access list names the user (listenAgentMessaging), and a caller checks its owner on every dial")
	}
	address := testAgentMessagingAddress(t)
	first, err := listenAgentMessaging(address)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(address)
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = %v (%v), want a socket of mode 0600", info.Mode(), err)
	}
	// A second app on the same config directory must not take the first's callers.
	if second, err := listenAgentMessaging(address); err == nil {
		_ = second.Close()
		t.Fatal("a second listener took a live socket")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	// What an app that was killed leaves behind: the socket file, and nobody
	// listening on it.
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: address, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	_ = stale.Close()
	if _, err := os.Lstat(address); err != nil {
		t.Fatalf("the fixture left no stale socket: %v", err)
	}
	replaced, err := listenAgentMessaging(address)
	if err != nil {
		t.Fatalf("a stale socket was not replaced: %v", err)
	}
	_ = replaced.Close()

	if err := os.WriteFile(address, []byte("not a socket"), 0o600); err != nil {
		t.Fatal(err)
	}
	if listener, err := listenAgentMessaging(address); err == nil {
		_ = listener.Close()
		t.Fatal("a file that is no socket was replaced")
	}
}

/* --------------------------------------------------------------------------
   What a log line may hold
   -------------------------------------------------------------------------- */

func TestAgentMessagingLogsHoldCodesOnly(t *testing.T) {
	for _, code := range []string{"ok", "delivered", "notSent", agentMessagingCodeDisabled, "SESSION_NOT_FOUND"} {
		if !agentMessagingLogCodePattern.MatchString(code) {
			t.Errorf("code %q would be logged as other", code)
		}
	}
	for _, text := range []string{"", "two words", "/Users/someone/project", `C:\work`, "Ship the fix, then tell me", strings.Repeat("A", 65)} {
		if agentMessagingLogCodePattern.MatchString(text) {
			t.Errorf("%q would reach the log", text)
		}
	}

	// A listener that cannot start is logged by its cause, without the path
	// the operating system's error names.
	wrapped := &net.OpError{
		Op: "listen", Net: "unix",
		Addr: &net.UnixAddr{Name: "/Users/someone/config/sessions.sock", Net: "unix"},
		Err:  os.NewSyscallError("bind", syscall.EADDRINUSE),
	}
	if !strings.Contains(wrapped.Error(), "/Users/someone") {
		t.Fatalf("the fixture names no path: %v", wrapped)
	}
	cause := agentMessagingRootCause(wrapped)
	if cause != syscall.EADDRINUSE || strings.Contains(cause.Error(), "/") {
		t.Fatalf("root cause = %v", cause)
	}
	if plain := errors.New("plain"); agentMessagingRootCause(plain) != plain {
		t.Fatal("an unwrapped error changed")
	}
}
