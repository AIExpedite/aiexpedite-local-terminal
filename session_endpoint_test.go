package main

// The local endpoint the two features share (session_endpoint.go): one
// listener of this user's, one proof of who is calling, and behind it each
// feature's own requests, its own route on terminal-service and its own
// signature. What messaging does with it is agent_messaging_endpoint_test.go;
// what sent files do with it is session_attachments_test.go.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const (
	// mockSessionEndpointCallerMode is a process that asks the app once for
	// each feature (runMockCLI): `aiexpedite sessions list` and
	// `aiexpedite attachments <args>`. It waits for a line on stdin, so the
	// test can record it as a session's first, then writes what it got to the
	// file named in mockAgentMessagingResultEnv.
	mockSessionEndpointCallerMode = "session-endpoint-caller"
	// mockSessionAttachmentsCommandMode is `aiexpedite attachments …` as the
	// launcher on PATH starts it: the arguments are the process's own, the
	// answer goes to its standard output and the exit code is the command's.
	mockSessionAttachmentsCommandMode = "session-attachments-command"
	// mockSessionAttachmentsArgsEnv holds the first mode's arguments of
	// `attachments`, separated by spaces.
	mockSessionAttachmentsArgsEnv = "TEST_SESSION_ATTACHMENTS_ARGS"
)

// sessionEndpointCallerResult is what mockSessionEndpointCallerMode got.
type sessionEndpointCallerResult struct {
	MessagingExit     int    `json:"messagingExit"`
	MessagingStdout   string `json:"messagingStdout"`
	AttachmentsExit   int    `json:"attachmentsExit"`
	AttachmentsStdout string `json:"attachmentsStdout"`
	AttachmentsStderr string `json:"attachmentsStderr"`
}

func runMockSessionEndpointCaller() {
	_, _ = io.ReadAll(io.LimitReader(os.Stdin, 3)) // "go\n"
	address := func() string { return os.Getenv(mockAgentMessagingAddressEnv) }
	var result sessionEndpointCallerResult
	var stdout, stderr strings.Builder

	messaging := defaultAgentMessagingClient()
	messaging.address, messaging.timeout = address, 20*time.Second
	result.MessagingExit = runAgentMessagingCommand([]string{"list", "--query", "login"}, strings.NewReader(""), &stdout, &stderr, messaging)
	result.MessagingStdout = stdout.String()

	stdout.Reset()
	stderr.Reset()
	attachments := defaultSessionAttachmentsClient()
	attachments.address, attachments.timeout = address, 20*time.Second
	result.AttachmentsExit = runSessionAttachmentsCommand(strings.Fields(os.Getenv(mockSessionAttachmentsArgsEnv)),
		&stdout, &stderr, attachments, runtime.GOOS == "windows")
	result.AttachmentsStdout, result.AttachmentsStderr = stdout.String(), stderr.String()

	raw, err := json.Marshal(result)
	if err != nil {
		os.Exit(89)
	}
	path := os.Getenv(mockAgentMessagingResultEnv)
	if err := os.WriteFile(path+".tmp", raw, 0o600); err != nil {
		os.Exit(90)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		os.Exit(91)
	}
	os.Exit(0)
}

func runMockSessionAttachmentsCommand() {
	client := defaultSessionAttachmentsClient()
	client.address = func() string { return os.Getenv(mockAgentMessagingAddressEnv) }
	// The arguments as main.go reads them: `<app> attachments <verb> …`.
	if len(os.Args) < 2 || os.Args[1] != sessionAttachmentsArg {
		os.Exit(97)
	}
	os.Exit(runSessionAttachmentsCommand(os.Args[2:], os.Stdout, os.Stderr, client, runtime.GOOS == "windows"))
}

func readSessionEndpointCallerResult(t *testing.T, path string) sessionEndpointCallerResult {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(path); err == nil {
			var result sessionEndpointCallerResult
			if err := json.Unmarshal(raw, &result); err != nil {
				t.Fatalf("unreadable result %q", raw)
			}
			return result
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the caller never wrote %s", path)
	return sessionEndpointCallerResult{}
}

// serveBothFeatures is one terminal-service for the two features: each route
// is answered by its own test cloud, which accepts only the signature of its
// own route. It returns the address the app is pointed at.
func serveBothFeatures(t *testing.T, broker *messagingBroker, files *attachmentCloud) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/"+agentMessagingDeviceRoute.segment+"/") {
			broker.server.Config.Handler.ServeHTTP(w, r)
			return
		}
		files.server.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// The whole path with nothing faked between a session's process and
// terminal-service, for both features over the one listener: a process the
// app recorded as a session's is identified from the operating system and
// served, each request signed with the app's own record of that session; a
// process the app did not start is refused by both before anything is sent.
func TestSessionEndpoint_IdentifiesTheCallerForBothFeatures(t *testing.T) {
	if unsupportedIdentityPlatform() {
		t.Skip("no process identity on this platform")
	}
	const bootID = "boot-both-real"
	broker := newMessagingBroker(t)
	f := newAttachmentFixture(t)
	file := f.cloud.add(testDocument())
	cloudURL := serveBothFeatures(t, broker, f.cloud)
	f.endpoint.baseURL = func() string { return cloudURL }
	ledger := newRealLedger(t, filepath.Join(t.TempDir(), spawnLedgerFileName), bootID)
	f.endpoint.identify = sessionCallerIdentifier{
		sessionOf: ledger.SessionOfProcess,
		ownerOf:   func(sessionID string) string { return sessionOwnerValue(bootID, sessionID) },
		record: func(sessionID string) (sessionCallerRecord, bool) {
			return sessionCallerRecord{WorkspaceID: testMessagingWorkspace}, sessionID == testMessagingSession
		},
	}.identify
	address, tap := serveTestMessagingEndpoint(t, f.endpoint)
	owner := sessionOwnerValue(bootID, testMessagingSession)

	ask := func(resultName string, ofSession bool) sessionEndpointCallerResult {
		resultPath := filepath.Join(t.TempDir(), resultName)
		cmd, stdin := startLedgerChild(t, mockSessionEndpointCallerMode,
			sessionOwnerEnvVar, owner,
			mockAgentMessagingAddressEnv, address,
			mockAgentMessagingResultEnv, resultPath,
			mockSessionAttachmentsArgsEnv, "get "+file.id)
		if ofSession {
			// What every spawn path does for a session's process.
			ledger.BeginSpawn(testMessagingSession)
			ledger.TrackProcess(testMessagingSession, cmd.Process, startedSuspended(cmd))
		}
		if _, err := stdin.Write([]byte("go\n")); err != nil {
			t.Fatal(err)
		}
		return readSessionEndpointCallerResult(t, resultPath)
	}

	// A process the app started for a session: both features serve it.
	got := ask("session.json", true)
	if got.MessagingExit != sessionEndpointExitOK || !strings.Contains(got.MessagingStdout, testMessagingPeerKey) {
		t.Fatalf("messaging answered the session's process with exit %d, stdout %q", got.MessagingExit, got.MessagingStdout)
	}
	if got.AttachmentsExit != sessionEndpointExitOK || got.AttachmentsStderr != "" {
		t.Fatalf("sent files answered the session's process with exit %d, stdout %q, stderr %q",
			got.AttachmentsExit, got.AttachmentsStdout, got.AttachmentsStderr)
	}
	path := stagedOriginal(t, decodeAttachmentJSON(t, got.AttachmentsStdout), file.original)
	if want := filepath.Join(f.sessionDir(), file.id+".pdf"); path != want {
		t.Fatalf("the original is staged at %q, want %q", path, want)
	}
	listed := broker.only()
	if listed.Operation != agentMessagingOpList || listed.Body["callerSessionId"] != testMessagingSession ||
		listed.Body["workspaceID"] != testMessagingWorkspace {
		t.Fatalf("the messaging route got %s %s", listed.Operation, listed.Raw)
	}
	asked := f.cloud.seen(sessionAttachmentOpOriginal)
	if len(asked) != 1 || asked[0].Body["callerSessionId"] != testMessagingSession ||
		asked[0].Body["workspaceID"] != testMessagingWorkspace || asked[0].Body["attachmentId"] != file.id {
		t.Fatalf("the route of sent files got %d requests for an original: %+v", len(asked), asked)
	}
	if outcome := f.cloud.outcome(); outcome["delivered"] != true || outcome["transfer"] != sessionAttachmentTransferOriginal {
		t.Fatalf("the outcome is %v", outcome)
	}
	f.settle()
	sentBefore := len(f.cloud.seen(""))

	// A process with the very same marker that the app did not start: the
	// marker alone proves nothing, to either feature.
	stranger := ask("stranger.json", false)
	var refusal struct {
		Code      string
		Messaging struct {
			Enabled bool
			Reason  string
		}
	}
	if err := json.Unmarshal([]byte(stranger.MessagingStdout), &refusal); err != nil {
		t.Fatalf("stdout %q: %v", stranger.MessagingStdout, err)
	}
	if stranger.MessagingExit != sessionEndpointExitRefused || refusal.Code != "AGENT_MESSAGING_DISABLED" ||
		refusal.Messaging.Enabled || refusal.Messaging.Reason != agentMessagingNotASessionReason {
		t.Fatalf("messaging answered a process of no session with exit %d, stdout %q", stranger.MessagingExit, stranger.MessagingStdout)
	}
	refused := decodeAttachmentJSON(t, stranger.AttachmentsStdout)
	if stranger.AttachmentsExit != sessionEndpointExitRefused || refused["code"] != sessionAttachmentCodeCallerRefused ||
		refused["message"] != sessionAttachmentSentence(sessionAttachmentCodeCallerRefused) || len(refused) != 3 {
		t.Fatalf("sent files answered a process of no session with exit %d, stdout %q", stranger.AttachmentsExit, stranger.AttachmentsStdout)
	}
	f.settle()
	if n := len(broker.seen()); n != 1 {
		t.Fatalf("a refused caller's request reached the messaging route (%d requests)", n)
	}
	if n := len(f.cloud.seen("")); n != sentBefore {
		t.Fatalf("a refused caller's request reached the route of sent files (%d requests, %d before)", n, sentBefore)
	}

	wire := tap.String()
	if strings.Contains(wire, testMessagingSecret) {
		t.Fatal("the socket carried the device secret")
	}
	// Each caller said which exchange it speaks: messaging as it always did,
	// sent files as the second version with their name.
	if !strings.Contains(wire, `{"v":1,"operation":"list"`) || !strings.Contains(wire, `{"v":2,"feature":"attachments","operation":"original"`) {
		t.Fatalf("the requests on the socket were %q", wire)
	}
	if answers := tap.Answers(); strings.Contains(answers, testMessagingSession) || strings.Contains(answers, testMessagingWorkspace) {
		t.Fatalf("an answer named the caller's session or workspace: %q", answers)
	}
}

// Messaging is read in version 1 without a feature's name, a named feature in
// version 2. Anything else is answered at once with the sentence that says to
// update the app, and nothing is sent anywhere.
func TestSessionEndpoint_ReadsOnlyTheExchangesItKnows(t *testing.T) {
	for _, c := range []struct {
		request sessionEndpointRequest
		want    bool
	}{
		{sessionEndpointRequest{Version: 1}, true},
		{sessionEndpointRequest{Version: 2, Feature: "attachments"}, true},
		{sessionEndpointRequest{Version: 1, Feature: "attachments"}, false},
		{sessionEndpointRequest{Version: 2}, false},
		{sessionEndpointRequest{Version: 2, Feature: "messaging"}, false},
		{sessionEndpointRequest{Version: 2, Feature: "Attachments"}, false},
		{sessionEndpointRequest{Version: 3, Feature: "attachments"}, false},
		{sessionEndpointRequest{Version: 0}, false},
		{sessionEndpointRequest{Version: -1, Feature: "attachments"}, false},
	} {
		if got := c.request.readable(); got != c.want {
			t.Errorf("version %d with the feature %q: readable = %t, want %t", c.request.Version, c.request.Feature, got, c.want)
		}
	}

	broker := newMessagingBroker(t)
	f := newAttachmentFixture(t)
	f.cloud.add(testDocument())
	cloudURL := serveBothFeatures(t, broker, f.cloud)
	f.endpoint.baseURL = func() string { return cloudURL }
	want := sessionEndpointUnreadable()
	for _, start := range []string{
		`{"v":3,"feature":"attachments",`,
		`{"v":2,`,
		`{"v":2,"feature":"pictures",`,
		`{"v":1,"feature":"attachments",`,
		`{"v":0,`,
	} {
		line := start + `"operation":"list","owner":"` + testMessagingOwner() + `","params":{}}`
		got := askEndpoint(t, f.endpoint, testMessagingPID, f.tap, line)
		if got.Outcome != want.Outcome || got.Code != want.Code || got.Message != want.Message || got.Answer != nil || got.Image != nil {
			t.Errorf("%s was answered with %+v", line, got)
		}
	}
	f.settle()
	if n := len(broker.seen()) + len(f.cloud.seen("")); n != 0 {
		t.Fatalf("%d requests were sent for what the app could not read", n)
	}
}

// The same word on the socket is two requests: `list` of messaging asks the
// messaging route, `list` of sent files asks theirs. An operation one feature
// does not have is not looked up in the other, and the report of a transfer,
// which is the app's own to make, is no operation a caller has.
func TestSessionEndpoint_AFeatureAnswersOnlyItsOwnOperations(t *testing.T) {
	broker := newMessagingBroker(t)
	f := newAttachmentFixture(t)
	f.cloud.add(testDocument())
	cloudURL := serveBothFeatures(t, broker, f.cloud)
	f.endpoint.baseURL = func() string { return cloudURL }

	var stdout, stderr strings.Builder
	exit := runAgentMessagingCommand([]string{"list", "--query", "login"}, strings.NewReader(""), &stdout, &stderr,
		messagingDeps(f.endpoint, testMessagingPID, f.tap))
	if exit != sessionEndpointExitOK || !strings.Contains(stdout.String(), testMessagingPeerKey) {
		t.Fatalf("sessions list: exit %d, stdout %q, stderr %q", exit, stdout.String(), stderr.String())
	}
	if len(broker.seen()) != 1 || len(f.cloud.seen("")) != 0 {
		t.Fatalf("sessions list sent %d messaging requests and %d of sent files", len(broker.seen()), len(f.cloud.seen("")))
	}

	listed := f.answer("list")
	if files, _ := listed["attachments"].([]any); len(files) != 1 || listed["sessions"] != nil {
		t.Fatalf("attachments list = %v", listed)
	}
	f.settle()
	if len(broker.seen()) != 1 || len(f.cloud.seen("")) != 1 || len(f.cloud.seen(sessionAttachmentOpList)) != 1 {
		t.Fatalf("attachments list sent %d messaging requests and %d of sent files", len(broker.seen())-1, len(f.cloud.seen("")))
	}

	params := `"owner":"` + testMessagingOwner() + `","params":{"attachmentId":"` + testAttachmentDocument + `"}}`
	for name, line := range map[string]string{
		"an operation of sent files asked of messaging": `{"v":1,"operation":"` + sessionAttachmentOpPreview + `",` + params,
		"an operation of messaging asked of sent files": `{"v":2,"feature":"attachments","operation":"` + agentMessagingOpSend + `",` + params,
		"the app's own report asked by a caller":        `{"v":2,"feature":"attachments","operation":"` + sessionAttachmentOpOutcome + `",` + params,
	} {
		if got := askEndpoint(t, f.endpoint, testMessagingPID, f.tap, line); got.Outcome == sessionEndpointAnswer || got.Answer != nil {
			t.Errorf("%s was answered: %+v", name, got)
		}
	}
	f.settle()
	if len(broker.seen()) != 1 || len(f.cloud.seen("")) != 1 {
		t.Fatalf("an operation that is not the feature's was sent on: %d messaging requests, %d of sent files",
			len(broker.seen()), len(f.cloud.seen("")))
	}
}

// A signature made for one feature's route is none for the other's: the same
// operation over the same body signs differently, so a request cannot be
// replayed from one to the other.
func TestSessionDeviceRoutes_SignEachFeatureApart(t *testing.T) {
	raw := []byte(`{"contractVersion":1,"workspaceID":"ws-am-1","callerSessionId":"session-caller-1","nonce":"00000000000000000000000000000001"}`)
	const timestamp = int64(1800000000000)
	messaging := agentMessagingDeviceRoute.signature(testMessagingAgent, testMessagingSecret, timestamp, "list", raw)
	files := sessionAttachmentsDeviceRoute.signature(testMessagingAgent, testMessagingSecret, timestamp, "list", raw)
	if messaging == "" || files == "" || messaging == files {
		t.Fatalf("the two routes sign %q and %q", messaging, files)
	}
	if agentMessagingDeviceRoute.segment == sessionAttachmentsDeviceRoute.segment ||
		agentMessagingDeviceRoute.signedBodyStart == sessionAttachmentsDeviceRoute.signedBodyStart {
		t.Fatal("the two routes share a path or the start of what they sign")
	}
	if got, want := string(sessionAttachmentsDeviceRoute.signedBody("list", raw)), "session-attachments:list:"+sha256Hex(raw); got != want {
		t.Fatalf("sent files sign %q, want %q", got, want)
	}
	// Every part is signed: another operation, body, time, computer or secret
	// is another signature.
	for name, other := range map[string]string{
		"operation": sessionAttachmentsDeviceRoute.signature(testMessagingAgent, testMessagingSecret, timestamp, "preview", raw),
		"body":      sessionAttachmentsDeviceRoute.signature(testMessagingAgent, testMessagingSecret, timestamp, "list", append([]byte(" "), raw...)),
		"time":      sessionAttachmentsDeviceRoute.signature(testMessagingAgent, testMessagingSecret, timestamp+1, "list", raw),
		"computer":  sessionAttachmentsDeviceRoute.signature("agent-am-2", testMessagingSecret, timestamp, "list", raw),
		"secret":    sessionAttachmentsDeviceRoute.signature(testMessagingAgent, testMessagingSecret+"x", timestamp, "list", raw),
	} {
		if other == files {
			t.Errorf("another %s gives the same signature", name)
		}
	}
}
