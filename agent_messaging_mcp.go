package main

// Messages between a person's coding-agent sessions: the MCP server.
//
//	aiexpedite mcp
//
// A stdio MCP server with exactly three tools, one per operation an agent has
// (shared-constants AGENT_MESSAGING_TOOL_NAMES). Codex gets its operations
// here rather than from `aiexpedite sessions`: its workspace-write sandbox
// blocks what a shell command would need. The app registers this server for a
// Codex session at launch, and only when the signed start says so
// (codexAgentMessagingArgs, codex_appserver.go); it is never written into the
// person's own Codex config.
//
// A tool call runs runAgentMessagingOperation, the command's own path, and
// answers with the same JSON object the command prints. So the two give the
// same answer for the same input, and who is calling is decided the same way:
// by the running app, from the process that connects to it.
//
// The protocol is JSON-RPC 2.0, one message per line. Nothing is logged: on
// stdio, stdout belongs to the protocol.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"sync"
)

const (
	// agentMessagingMCPArg is the os.Args[1] subcommand (shared-constants
	// AGENT_MESSAGING_MCP_COMMAND).
	agentMessagingMCPArg = "mcp"

	// The tool names (AGENT_MESSAGING_TOOL_NAMES).
	agentMessagingToolList = "list_coding_sessions"
	agentMessagingToolRead = "read_coding_session"
	agentMessagingToolSend = "send_coding_session_message"

	agentMessagingMCPServerInfoName = "aiexpedite"
	// A request line is a tool call's arguments at most.
	agentMessagingMCPMaxLineBytes = 1024 * 1024
	// Messages answered at once: more than a client sends side by side, and a
	// bound on what one that sends without end can start.
	agentMessagingMCPMaxCalls = 16

	// JSON-RPC 2.0 error codes.
	mcpErrorParse          = -32700
	mcpErrorInvalidRequest = -32600
	mcpErrorMethodNotFound = -32601
	mcpErrorInvalidParams  = -32602
)

// agentMessagingMCPProtocolVersions are the MCP revisions this server speaks,
// newest first. A client asking for one of them gets it back; any other gets
// the newest, and decides for itself.
var agentMessagingMCPProtocolVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// agentMessagingToolOperations maps each tool to its operation.
var agentMessagingToolOperations = map[string]string{
	agentMessagingToolList: agentMessagingOpList,
	agentMessagingToolRead: agentMessagingOpRead,
	agentMessagingToolSend: agentMessagingOpSend,
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func mcpStringProperty(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

// agentMessagingMCPTools is the tool list: fixed, and in this order.
func agentMessagingMCPTools() []mcpTool {
	const provider = "Only sessions of this coding agent, by name (for example Claude Code or Codex)."
	const computer = "Only sessions on this computer, by its name."
	return []mcpTool{
		{
			Name: agentMessagingToolList,
			Description: "List your person's other coding-agent sessions in this workspace, on all of their connected computers. " +
				"Each has a sessionKey, and says whether it can be read, sent a message or reconnected.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"provider":     mcpStringProperty(provider),
					"computer":     mcpStringProperty(computer),
					"query":        mcpStringProperty("Only sessions whose title or folder contains this text."),
					"includeEnded": map[string]any{"type": "boolean", "description": "Also list sessions that ended. Default false."},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        agentMessagingToolRead,
			Description: "Read the last reply of one session, by its sessionKey. A reply is never pushed to you: read the session to see it.",
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{"sessionKey": mcpStringProperty("The session's key, as list_coding_sessions gives it.")},
				"required":             []string{"sessionKey"},
				"additionalProperties": false,
			},
		},
		{
			Name: agentMessagingToolSend,
			Description: "Send a message to one other session of your person. Name it by sessionKey, or by its exact title with an optional provider and computer. " +
				"The session is told the message comes from another agent, not from the person; it cannot approve anything. " +
				"Use a new idempotencyKey for each new message, and the same one to ask again about a message you sent.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"sessionKey":     mcpStringProperty("The session's key, as list_coding_sessions gives it. Give this or a title."),
					"title":          mcpStringProperty("The session's exact title. Give this or a sessionKey."),
					"provider":       mcpStringProperty(provider),
					"computer":       mcpStringProperty(computer),
					"text":           mcpStringProperty("The message: plain text, at most 8192 bytes. It is never shortened."),
					"idempotencyKey": mcpStringProperty("1 to 128 letters, digits, - or _. The same key never sends twice."),
				},
				"required":             []string{"text", "idempotencyKey"},
				"additionalProperties": false,
			},
		},
	}
}

// mcpRequest is one incoming message. A request has an id; a notification has
// none and gets no answer.
type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpError       `json:"error,omitempty"`
}

// agentMessagingMCPToolResult is a tool call's result: the outcome's JSON as
// the one text block, exactly what the command prints for the same input.
func agentMessagingMCPToolResult(outcome sessionCommandOutcome) map[string]any {
	return map[string]any{
		"content": []map[string]string{{"type": "text", "text": string(outcome.JSON)}},
		"isError": outcome.Exit != sessionEndpointExitOK,
	}
}

// agentMessagingMCPToolCall runs one tool call. An unknown tool, or arguments
// that are no object of the tool's own fields, is a protocol error; everything
// else, a refusal included, is a result.
func agentMessagingMCPToolCall(rawParams json.RawMessage, deps sessionEndpointClient) (any, *mcpError) {
	var call struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(rawParams, &call); err != nil {
		return nil, &mcpError{Code: mcpErrorInvalidParams, Message: "tools/call needs a name and arguments"}
	}
	operation, known := agentMessagingToolOperations[call.Name]
	if !known {
		return nil, &mcpError{Code: mcpErrorInvalidParams, Message: "unknown tool"}
	}
	var params agentMessagingParams
	if len(call.Arguments) > 0 && string(call.Arguments) != "null" {
		// As the tools' schemas say (additionalProperties: false): an argument
		// no tool has is said, never dropped and the call run without it.
		arguments := json.NewDecoder(bytes.NewReader(call.Arguments))
		arguments.DisallowUnknownFields()
		if err := arguments.Decode(&params); err != nil {
			return nil, &mcpError{Code: mcpErrorInvalidParams, Message: "the arguments do not fit the tool's schema"}
		}
	}
	return agentMessagingMCPToolResult(runAgentMessagingOperation(operation, params, deps)), nil
}

// agentMessagingMCPInitialize answers `initialize`.
func agentMessagingMCPInitialize(rawParams json.RawMessage) any {
	var asked struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(rawParams, &asked)
	version := agentMessagingMCPProtocolVersions[0]
	for _, known := range agentMessagingMCPProtocolVersions {
		if asked.ProtocolVersion == known {
			version = known
		}
	}
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]string{"name": agentMessagingMCPServerInfoName, "version": Version},
	}
}

// agentMessagingMCPHandle answers one message, or returns nil for one that
// gets no answer (a notification).
func agentMessagingMCPHandle(line []byte, deps sessionEndpointClient) *mcpResponse {
	var request mcpRequest
	if err := json.Unmarshal(line, &request); err != nil {
		return &mcpResponse{JSONRPC: "2.0", ID: json.RawMessage("null"),
			Error: &mcpError{Code: mcpErrorParse, Message: "the message is not JSON"}}
	}
	if len(request.ID) == 0 || string(request.ID) == "null" {
		// A notification (`notifications/initialized`, a cancellation).
		return nil
	}
	response := &mcpResponse{JSONRPC: "2.0", ID: request.ID}
	if request.JSONRPC != "2.0" || request.Method == "" {
		response.Error = &mcpError{Code: mcpErrorInvalidRequest, Message: "not a JSON-RPC 2.0 request"}
		return response
	}
	switch request.Method {
	case "initialize":
		response.Result = agentMessagingMCPInitialize(request.Params)
	case "ping":
		response.Result = map[string]any{}
	case "tools/list":
		response.Result = map[string]any{"tools": agentMessagingMCPTools()}
	case "tools/call":
		response.Result, response.Error = agentMessagingMCPToolCall(request.Params, deps)
	default:
		response.Error = &mcpError{Code: mcpErrorMethodNotFound, Message: "method not found"}
	}
	return response
}

// runAgentMessagingMCPServer is `<binary> mcp`: it serves stdin until the
// client closes it. Tool calls run side by side, as a client may send several;
// answers are written one whole line at a time.
func runAgentMessagingMCPServer(stdin io.Reader, stdout io.Writer, deps sessionEndpointClient) int {
	var writing sync.Mutex
	var calls sync.WaitGroup
	write := func(response *mcpResponse) {
		if response == nil {
			return
		}
		writing.Lock()
		defer writing.Unlock()
		_, _ = stdout.Write(append(sessionEndpointJSON(response), '\n'))
	}
	slots := make(chan struct{}, agentMessagingMCPMaxCalls)
	reader := bufio.NewReaderSize(stdin, 64*1024)
	for {
		line, tooLong, err := readAgentMessagingMCPLine(reader)
		switch {
		case tooLong:
			// Said, never silent: a server that ended here would take the
			// tools away for the rest of the session with no error.
			write(&mcpResponse{JSONRPC: "2.0", ID: json.RawMessage("null"),
				Error: &mcpError{Code: mcpErrorParse, Message: "the message is too large"}})
		case len(line) > 0:
			// No more at once than a client has reason to send: past that the
			// next line waits here, unread, for one to finish.
			slots <- struct{}{}
			calls.Add(1)
			go func() {
				defer calls.Done()
				defer func() { <-slots }()
				write(agentMessagingMCPHandle(line, deps))
			}()
		}
		if err != nil {
			break
		}
	}
	calls.Wait()
	return sessionEndpointExitOK
}

// readAgentMessagingMCPLine reads one message: a line without its end. A line
// over agentMessagingMCPMaxLineBytes is read to its end and dropped
// (tooLong), so the next message starts where it should. err is the reader's:
// the last line of an input may come with it.
func readAgentMessagingMCPLine(reader *bufio.Reader) (line []byte, tooLong bool, err error) {
	for {
		part, readErr := reader.ReadSlice('\n')
		if !tooLong {
			line = append(line, part...)
			if len(line) > agentMessagingMCPMaxLineBytes+1 {
				line, tooLong = nil, true
			}
		}
		if readErr == bufio.ErrBufferFull {
			continue
		}
		return bytes.TrimRight(line, "\r\n"), tooLong, readErr
	}
}
