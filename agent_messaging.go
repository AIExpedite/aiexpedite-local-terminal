package main

// Messages between a person's coding-agent sessions: the command an agent runs.
//
//	aiexpedite sessions list [--provider <name>] [--computer <name>] [--query <text>] [--include-ended]
//	aiexpedite sessions read <sessionKey>
//	aiexpedite sessions send <sessionKey> --key <idempotencyKey>          (the message on standard input)
//	aiexpedite sessions send --title <title> [--provider <name>] [--computer <name>] --key <idempotencyKey>
//
// A session lists the same person's other sessions in the same workspace, reads
// one's last reply and sends one a message (shared-constants agentMessaging.js;
// living doc: local/documents/features/terminal/AGENT_SESSION_MESSAGING.md).
// There is no `continue` here: that operation is the desktop app's own.
//
// Unlike `pull` and `memory`, this command never reads the device secret and
// never calls the cloud. It talks to the RUNNING desktop app over a local
// socket (a named pipe on Windows), and the app decides which session is
// calling from the operating system's record of the connecting process
// (agent_messaging_endpoint.go). So nothing an agent can type here says who it
// is, for whom, or in which workspace.
//
// The message is read from standard input, so it never shows in a process
// list. Its size is checked here BEFORE anything is sent, and again by the app
// and by the broker: nothing is ever cut.
//
// The same client code serves the MCP server (agent_messaging_mcp.go), so a
// tool call and a command give the same answer for the same input: one JSON
// object and one exit code (runAgentMessagingOperation).
//
// Nothing is written to disk, and neither a message nor an answer is logged.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	// agentMessagingArg is the os.Args[1] subcommand (shared-constants
	// AGENT_MESSAGING_COMMAND).
	agentMessagingArg = "sessions"

	// agentMessagingContractVersion is `contractVersion` on every request and
	// in capabilities.agentMessaging (AGENT_MESSAGING_CONTRACT_VERSION).
	agentMessagingContractVersion = 1

	// The operations (AGENT_MESSAGING_OPERATIONS). An agent has the first
	// three; `continue` is posted only by the desktop app itself.
	agentMessagingOpList     = "list"
	agentMessagingOpRead     = "read"
	agentMessagingOpSend     = "send"
	agentMessagingOpContinue = "continue"

	// agentMessagingMaxTextBytes mirrors AGENT_MESSAGING_LIMITS.maxTextBytes:
	// UTF-8 bytes of the text the sender wrote.
	agentMessagingMaxTextBytes = 8192
	// agentMessagingSelectorMaxChars mirrors AGENT_MESSAGING_LIMITS.selectorMaxChars:
	// a query, a provider or computer filter, and a title to send to.
	agentMessagingSelectorMaxChars = 200

	// What the command reads of standard input before it calls the text too
	// large: the limit and room for the line ending a shell adds.
	agentMessagingStdinReadBytes = agentMessagingMaxTextBytes + 4096

	// The local exchange: one request line, one answer line.
	agentMessagingLocalVersion          = 1
	agentMessagingLocalMaxRequestBytes  = 128 * 1024
	agentMessagingLocalMaxResponseBytes = 4 * 1024 * 1024
	agentMessagingDialTimeout           = 3 * time.Second
	// The app gives terminal-service 30 s (agentMessagingHTTPTimeout).
	agentMessagingLocalTimeout = 45 * time.Second
)

// The codes this computer answers with itself. Each exists in shared-constants
// with the same meaning; the app compares none of them.
const (
	agentMessagingCodeDisabled    = "AGENT_MESSAGING_DISABLED" // AGENT_MESSAGING_ERROR_CODES
	agentMessagingCodeTooLarge    = "AGENT_MESSAGE_TOO_LARGE"  // AGENT_MESSAGING_ERROR_CODES
	agentMessagingCodeInvalid     = "INVALID_REQUEST"
	agentMessagingCodeNotReady    = "DEVICE_NOT_READY"
	agentMessagingCodeUnavailable = "SERVICE_UNAVAILABLE"
)

// Exit codes of `sessions`: those of `pull`, and one for an answer that says no.
const (
	agentMessagingExitOK = webPullExitOK // the answer is on stdout
	// The answer is on stdout and it is a refusal: messaging is off, the
	// session cannot be read, or the message was not sent.
	agentMessagingExitRefused     = 1
	agentMessagingExitUsage       = webPullExitUsage
	agentMessagingExitNoApp       = webPullExitUnregistered // the desktop app is not running or not connected
	agentMessagingExitSignature   = webPullExitSignature
	agentMessagingExitUnavailable = webPullExitUnavailable
)

const agentMessagingUsage = `usage: aiexpedite sessions list [--provider <name>] [--computer <name>] [--query <text>] [--include-ended]
       aiexpedite sessions read <sessionKey>
       aiexpedite sessions send <sessionKey> --key <idempotencyKey>
       aiexpedite sessions send --title <title> [--provider <name>] [--computer <name>] --key <idempotencyKey>
send reads the message from standard input. Use a new --key for each new message, and the same --key to ask again about one you sent.`

var (
	// Shapes of shared-constants AGENT_MESSAGING_SESSION_KEY_PATTERN,
	// AGENT_MESSAGING_IDEMPOTENCY_KEY_PATTERN and isAgentMessageId.
	agentMessagingSessionKeyPattern     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	agentMessagingIdempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	agentMessageIDPattern               = regexp.MustCompile(`^am_[0-9a-f]{40}$`)
)

// agentMessagingParams is everything an agent supplies, for any operation.
// Who is calling is not among it.
type agentMessagingParams struct {
	Provider       string `json:"provider,omitempty"`
	Computer       string `json:"computer,omitempty"`
	Query          string `json:"query,omitempty"`
	IncludeEnded   bool   `json:"includeEnded,omitempty"`
	SessionKey     string `json:"sessionKey,omitempty"`
	Title          string `json:"title,omitempty"`
	Text           string `json:"text,omitempty"`
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
}

// isAgentMessagingAgentOperation reports an operation an agent has
// (AGENT_MESSAGING_AGENT_OPERATIONS). `continue` is never one.
func isAgentMessagingAgentOperation(operation string) bool {
	switch operation {
	case agentMessagingOpList, agentMessagingOpRead, agentMessagingOpSend:
		return true
	}
	return false
}

// invalid says what is wrong with the parameters of an operation, or "". The
// size of a message is not checked here: too long a text is a refusal with a
// code of its own (textTooLarge), not a malformed request.
func (p agentMessagingParams) invalid(operation string) string {
	for _, selector := range []struct{ name, value string }{
		{"provider", p.Provider}, {"computer", p.Computer}, {"query", p.Query}, {"title", p.Title},
	} {
		// Counted as terminal-service counts it: in UTF-16 units.
		if len(utf16.Encode([]rune(selector.value))) > agentMessagingSelectorMaxChars {
			return fmt.Sprintf("%s is longer than %d characters", selector.name, agentMessagingSelectorMaxChars)
		}
	}
	switch operation {
	case agentMessagingOpList:
		return ""
	case agentMessagingOpRead:
		if !agentMessagingSessionKeyPattern.MatchString(p.SessionKey) {
			return "read needs a sessionKey: 32 hex characters, as `list` prints it"
		}
		return ""
	case agentMessagingOpSend:
		switch {
		case p.SessionKey == "" && p.Title == "":
			return "send needs a sessionKey or a title"
		case p.SessionKey != "" && p.Title != "":
			return "send takes a sessionKey or a title, not both"
		case p.SessionKey != "" && !agentMessagingSessionKeyPattern.MatchString(p.SessionKey):
			return "the sessionKey is 32 hex characters, as `list` prints it"
		case !agentMessagingIdempotencyKeyPattern.MatchString(p.IdempotencyKey):
			return "send needs an idempotency key of 1 to 128 letters, digits, - or _"
		case strings.TrimSpace(p.Text) == "":
			return "send needs a message"
		case !utf8.ValidString(p.Text):
			return "the message is not valid UTF-8 text"
		}
		return ""
	}
	return "unknown operation"
}

// textTooLarge reports a message over the limit. Counted in UTF-8 bytes, as
// the broker counts it.
func (p agentMessagingParams) textTooLarge() bool {
	return len(p.Text) > agentMessagingMaxTextBytes
}

// agentMessagingTooLargeReason is the sentence of AGENT_MESSAGE_TOO_LARGE.
func agentMessagingTooLargeReason() string {
	return fmt.Sprintf("The message is longer than %d bytes. Nothing was sent; shorten it and send it again.",
		agentMessagingMaxTextBytes)
}

// agentMessagingLocalRequest is the one line a caller writes to the desktop
// app. Owner is the caller's own AIEXPEDITE_SESSION_OWNER: the app compares it
// with the session it found for the connecting process, and alone it proves
// nothing (agent_messaging_endpoint.go).
type agentMessagingLocalRequest struct {
	Version   int                  `json:"v"`
	Operation string               `json:"operation"`
	Owner     string               `json:"owner,omitempty"`
	Params    agentMessagingParams `json:"params"`
}

// The three things the desktop app can say back.
const (
	// The broker answered: Answer is its JSON, for the agent as it is.
	agentMessagingLocalAnswer = "answer"
	// The app itself refused (no session, read-only, ending, too large).
	agentMessagingLocalRefused = "refused"
	// No answer of the broker arrived. Status is its HTTP status, or 0.
	agentMessagingLocalFailed = "failed"
)

// agentMessagingLocalResponse is the one line the desktop app writes back.
type agentMessagingLocalResponse struct {
	Outcome string          `json:"outcome"`
	Answer  json.RawMessage `json:"answer,omitempty"`
	Code    string          `json:"code,omitempty"`
	Message string          `json:"message,omitempty"`
	Status  int             `json:"status,omitempty"`
}

// agentMessagingOutcome is what an operation gives its caller, whichever way
// it was asked: one JSON object and the exit code that goes with it.
type agentMessagingOutcome struct {
	JSON []byte
	Exit int
}

// agentMessagingDeps are the client's seams, replaced in tests.
type agentMessagingDeps struct {
	address func() string
	dial    func(address string, timeout time.Duration) (io.ReadWriteCloser, error)
	owner   func() string
	timeout time.Duration
}

func defaultAgentMessagingDeps() agentMessagingDeps {
	return agentMessagingDeps{
		address: agentMessagingEndpointAddress,
		dial:    dialAgentMessaging,
		owner:   func() string { return os.Getenv(sessionOwnerEnvVar) },
		timeout: agentMessagingLocalTimeout,
	}
}

// agentMessagingJSON encodes v the way every signed device body is encoded
// (encodeBrowserJSON: no HTML escaping, no trailing newline). The values it is
// given are this file's own structs, which always encode.
func agentMessagingJSON(v any) []byte {
	raw, err := encodeBrowserJSON(v)
	if err != nil {
		return []byte(`{}`)
	}
	return raw
}

// agentMessagingRefusal is a refusal this computer makes, in the shape the
// broker gives the same operation, so an agent reads one shape either way.
func agentMessagingRefusal(operation string, params agentMessagingParams, code, reason string) agentMessagingOutcome {
	var answer map[string]any
	switch operation {
	case agentMessagingOpList:
		answer = map[string]any{
			"messaging": map[string]any{"enabled": false, "reason": reason},
			"sessions":  []any{},
			"truncated": false,
		}
	case agentMessagingOpRead:
		answer = map[string]any{"sessionKey": params.SessionKey, "lastReply": nil, "reason": reason}
	default:
		answer = map[string]any{
			"deliveryStatus": "notSent",
			"messageId":      nil,
			"reason":         reason,
			"nextStep":       "none",
			"message":        reason,
		}
	}
	answer["contractVersion"] = agentMessagingContractVersion
	answer["code"] = code
	return agentMessagingOutcome{JSON: agentMessagingJSON(answer), Exit: agentMessagingExitRefused}
}

// agentMessagingFailure is the outcome when there is no answer to give: a code
// and one sentence, the shape terminal-service uses for a transport failure.
func agentMessagingFailure(code, message string, exit int) agentMessagingOutcome {
	return agentMessagingOutcome{
		JSON: agentMessagingJSON(map[string]string{"code": code, "message": message}),
		Exit: exit,
	}
}

// agentMessagingAnswerExit is the exit code of a broker's answer: refused when
// the answer itself says no. A field this build does not know never refuses.
func agentMessagingAnswerExit(operation string, answer []byte) int {
	var read struct {
		Messaging *struct {
			Enabled *bool `json:"enabled"`
		} `json:"messaging"`
		Code           string `json:"code"`
		DeliveryStatus string `json:"deliveryStatus"`
	}
	if err := json.Unmarshal(answer, &read); err != nil {
		return agentMessagingExitUnavailable
	}
	refused := false
	switch operation {
	case agentMessagingOpList:
		refused = read.Messaging != nil && read.Messaging.Enabled != nil && !*read.Messaging.Enabled
	case agentMessagingOpRead:
		refused = read.Code != ""
	case agentMessagingOpSend:
		refused = read.DeliveryStatus == "notSent"
	}
	if refused {
		return agentMessagingExitRefused
	}
	return agentMessagingExitOK
}

// runAgentMessagingOperation performs one operation through the running
// desktop app and returns its outcome. It is the ONE path of the command and
// of the MCP server.
func runAgentMessagingOperation(operation string, params agentMessagingParams, deps agentMessagingDeps) agentMessagingOutcome {
	if !isAgentMessagingAgentOperation(operation) {
		return agentMessagingFailure(agentMessagingCodeInvalid, "unknown operation", agentMessagingExitUsage)
	}
	if problem := params.invalid(operation); problem != "" {
		return agentMessagingFailure(agentMessagingCodeInvalid, problem, agentMessagingExitUsage)
	}
	// Before anything leaves this process.
	if operation == agentMessagingOpSend && params.textTooLarge() {
		return agentMessagingRefusal(operation, params, agentMessagingCodeTooLarge, agentMessagingTooLargeReason())
	}

	conn, err := deps.dial(deps.address(), agentMessagingDialTimeout)
	if err != nil {
		return agentMessagingFailure(agentMessagingCodeNotReady,
			"The AI Expedite desktop app is not running on this computer, or it is too old for cross-session messaging. Nothing was sent.",
			agentMessagingExitNoApp)
	}
	// Closing is what ends a read that waits too long, on a socket and on a
	// pipe alike.
	watchdog := time.AfterFunc(deps.timeout, func() { _ = conn.Close() })
	defer watchdog.Stop()
	defer conn.Close()

	request := agentMessagingJSON(agentMessagingLocalRequest{
		Version:   agentMessagingLocalVersion,
		Operation: operation,
		Owner:     deps.owner(),
		Params:    params,
	})
	if _, err := conn.Write(append(request, '\n')); err != nil {
		return agentMessagingFailure(agentMessagingCodeUnavailable,
			"The AI Expedite desktop app did not take the request. Nothing was sent; try again.",
			agentMessagingExitUnavailable)
	}
	line, err := readAgentMessagingLine(conn, agentMessagingLocalMaxResponseBytes)
	var response agentMessagingLocalResponse
	if err != nil || json.Unmarshal(line, &response) != nil {
		return agentMessagingFailure(agentMessagingCodeUnavailable,
			agentMessagingNoAnswerSentence(operation), agentMessagingExitUnavailable)
	}

	switch response.Outcome {
	case agentMessagingLocalAnswer:
		if !isJSONObject(response.Answer) {
			break
		}
		return agentMessagingOutcome{
			JSON: bytes.TrimSpace(response.Answer),
			Exit: agentMessagingAnswerExit(operation, response.Answer),
		}
	case agentMessagingLocalRefused:
		return agentMessagingRefusal(operation, params, response.Code, response.Message)
	case agentMessagingLocalFailed:
		if response.Code != "" && response.Message != "" {
			return agentMessagingFailure(response.Code, response.Message, agentMessagingFailureExit(response))
		}
	}
	return agentMessagingFailure(agentMessagingCodeUnavailable,
		agentMessagingNoAnswerSentence(operation), agentMessagingExitUnavailable)
}

// agentMessagingNoAnswerSentence is what to say when no answer arrived. A send
// may have been accepted all the same: asking again with the same key tells.
func agentMessagingNoAnswerSentence(operation string) string {
	if operation == agentMessagingOpSend {
		return "No answer arrived, so the message may or may not have been accepted. Send it again with the same key to learn what happened to it."
	}
	return "No answer arrived; try again."
}

// agentMessagingFailureExit is the exit code of a failure the app reports.
func agentMessagingFailureExit(response agentMessagingLocalResponse) int {
	switch {
	case response.Code == agentMessagingCodeInvalid:
		return agentMessagingExitUsage
	case response.Code == agentMessagingCodeNotReady:
		return agentMessagingExitNoApp
	case response.Status == 401:
		return agentMessagingExitSignature
	}
	return agentMessagingExitUnavailable
}

// isJSONObject reports raw is one JSON object.
func isJSONObject(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 1 && trimmed[0] == '{' && json.Valid(trimmed)
}

// errAgentMessagingLineTooLong is a line over its limit: nothing of it is used.
var errAgentMessagingLineTooLong = errors.New("line too long")

// readAgentMessagingLine reads one newline-ended line of at most limit bytes.
// A line without its newline is not a line: the writer did not finish.
func readAgentMessagingLine(r io.Reader, limit int) ([]byte, error) {
	reader := bufio.NewReaderSize(io.LimitReader(r, int64(limit)+1), 64*1024)
	line, err := reader.ReadBytes('\n')
	if len(line) > limit {
		return nil, errAgentMessagingLineTooLong
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return bytes.TrimRight(line, "\r\n"), nil
}

// parseAgentMessagingArgs reads `sessions <operation> …` into an operation
// and its parameters. The message of a send is not here: it is on stdin.
func parseAgentMessagingArgs(args []string) (string, agentMessagingParams, error) {
	var params agentMessagingParams
	if len(args) == 0 || !isAgentMessagingAgentOperation(args[0]) {
		return "", params, errors.New("name an operation: list, read or send")
	}
	operation := args[0]
	valued := map[string]*string{}
	switch operation {
	case agentMessagingOpList:
		valued["--provider"], valued["--computer"], valued["--query"] = &params.Provider, &params.Computer, &params.Query
	case agentMessagingOpSend:
		valued["--provider"], valued["--computer"] = &params.Provider, &params.Computer
		valued["--title"], valued["--key"] = &params.Title, &params.IdempotencyKey
	}
	var positional []string
	rest := args[1:]
	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		if !strings.HasPrefix(arg, "--") {
			positional = append(positional, arg)
			continue
		}
		if arg == "--" {
			positional = append(positional, rest[i+1:]...)
			break
		}
		name, value, inline := strings.Cut(arg, "=")
		if name == "--include-ended" && operation == agentMessagingOpList && !inline {
			params.IncludeEnded = true
			continue
		}
		target, known := valued[name]
		if !known {
			return "", params, fmt.Errorf("%s does not take %s", operation, name)
		}
		if !inline {
			if i+1 >= len(rest) {
				return "", params, fmt.Errorf("%s needs a value", name)
			}
			i++
			value = rest[i]
		}
		*target = value
	}
	switch {
	case operation == agentMessagingOpList && len(positional) > 0:
		return "", params, errors.New("list takes no session; filter with --query")
	case operation != agentMessagingOpList && len(positional) > 1:
		return "", params, fmt.Errorf("%s takes one sessionKey", operation)
	case len(positional) == 1:
		params.SessionKey = positional[0]
	}
	return operation, params, nil
}

// readAgentMessageText reads a send's message from standard input. The line
// ending a shell adds after it is not part of the message; nothing else is
// removed. A text over the limit comes back as it is, so the caller refuses it.
// Input past the read limit is not trimmed: its unread rest would be lost, and
// trimming could bring what was read back under the message limit.
func readAgentMessageText(stdin io.Reader) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(stdin, agentMessagingStdinReadBytes+1))
	if err != nil {
		return "", err
	}
	if len(raw) > agentMessagingStdinReadBytes {
		return string(raw), nil
	}
	return strings.TrimRight(string(raw), "\r\n"), nil
}

// runAgentMessagingCommand is `<binary> sessions <operation> …`: one JSON
// object on stdout whatever happened, and an exit code that says which. A
// request that cannot be understood also gets the usage on stderr.
func runAgentMessagingCommand(args []string, stdin io.Reader, stdout, stderr io.Writer, deps agentMessagingDeps) int {
	operation, params, err := parseAgentMessagingArgs(args)
	if err == nil && operation == agentMessagingOpSend {
		params.Text, err = readAgentMessageText(stdin)
		if err != nil {
			err = errors.New("the message could not be read from standard input")
		}
	}
	var outcome agentMessagingOutcome
	if err != nil {
		outcome = agentMessagingFailure(agentMessagingCodeInvalid, err.Error(), agentMessagingExitUsage)
	} else {
		outcome = runAgentMessagingOperation(operation, params, deps)
	}
	if outcome.Exit == agentMessagingExitUsage {
		fmt.Fprintln(stderr, agentMessagingUsage)
	}
	if _, err := stdout.Write(append(outcome.JSON, '\n')); err != nil {
		return agentMessagingExitUnavailable
	}
	return outcome.Exit
}

// agentMessagingCapability is capabilities.agentMessaging (shared-constants
// AGENT_MESSAGING_CAPABILITY_KEY, deviceSupportsAgentMessaging).
type agentMessagingCapability struct {
	Supported       bool `json:"supported"`
	ContractVersion int  `json:"contractVersion"`
}

// currentAgentMessagingCapability reports messaging ONLY while the local
// endpoint is listening: a session's command and Codex's MCP server both reach
// the broker through it, and terminal-service signs agentMessagingEnabled only
// to a computer that reports this. The `aiexpedite` command has to be in place
// too, for the reason currentWebPullCapability gives.
func currentAgentMessagingCapability() *agentMessagingCapability {
	if !agentMessagingEndpointListening.Load() || !webPullShimReady() {
		return nil
	}
	return &agentMessagingCapability{Supported: true, ContractVersion: agentMessagingContractVersion}
}
