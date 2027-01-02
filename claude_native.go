package main

// ClaudeNativeManager — long-lived `claude --output-format stream-json
// --input-format stream-json …` processes, one per chat-direct Claude Code
// session.
//
// This mirrors CodexAppServerManager (codex_appserver.go) and GrokACPManager
// (grok_acp.go): the child speaks a structured streaming protocol and we
// forward its frames to the cloud VERBATIM as `claude_native_*` chunks, so the
// frontend's parseClaudeEvents can render native chat bubbles + activity cards.
//
// The difference from the generic session.go path is ONLY the output framing.
// The generic path parses Claude's stream-json into lossy display text and
// emits `stream` chunks (dropping tool_use inputs / tool_result / structured
// result). This bridge instead forwards each raw stream-json line untouched, so
// no structured data is lost. The launch shape is identical to the generic
// Claude path (no `-p`, stdin kept open, CLAUDE_CODE_ENTRYPOINT=cli) — that
// shape is load-bearing for multi-turn SendInput and for billing (interactive
// vs Agent SDK credit pool), so we reuse buildClaudeInteractiveArgs
// (claude_argv.go) and prepareClaudeChildEnv unchanged and only swap the
// output forwarding.
//
// Protocol on stdin: NDJSON user-message envelopes
//   {"type":"user","message":{"role":"user","content":"…"},"session_id":"…","parent_tool_use_id":null}
// The initial prompt is delivered on Start; follow-up turns via Send. Stdin
// stays open for the life of the session (multi-turn), unlike codex exec.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// Matches the codex app-server scanner ceiling: a single stream-json line
	// can legitimately be large (a full assistant message or tool_result), but
	// the downstream Pub/Sub envelope is 10 MB, so oversized frames are
	// session-fatal (see claudeNativeMaxFrameSize).
	claudeNativeMaxLineSize = 30 * 1024 * 1024

	// Cheap raw-line pre-check: frames larger than this cannot fit Pub/Sub's
	// 10 MB envelope even before JSON-string escaping doubles a quote/backslash
	// heavy line, so we reject them without building a resultMsg.
	claudeNativeMaxFrameSize = 8 * 1024 * 1024

	// GCP Pub/Sub documented per-message publish ceiling. The authoritative
	// gate after marshaling the envelope.
	claudeNativeMaxPublishSize = 10_000_000

	// Upper bound on a single stdin write before we declare the pipe stalled.
	claudeNativeStdinWriteTimeout = 10 * time.Second

	// How long End waits after closing stdin before escalating to SIGINT then
	// SIGKILL.
	claudeNativeGracefulShutdownTimeout = 5 * time.Second

	// How long waitForExit waits for the stream readers to drain before
	// publishing claude_native_ended.
	claudeNativeStreamDrainTimeout = 30 * time.Second

	// Caps how long a session may go without activity before CleanupStale ends
	// it (session_lifetime.go). Matches the codex/grok 6 h limit so an
	// orchestrator crash that drops claude_native_end can't leak Claude children
	// indefinitely. A session in use has no age limit.
	claudeNativeMaxLifetime = 6 * time.Hour

	// How often the stale cleanup goroutine scans.
	claudeNativeCleanupInterval = 60 * time.Second

	// Bounds the per-session publish backlog. Every stream-json frame is
	// stateful (message deltas, tool_use, tool_result, result) so we never drop
	// silently; a wedged queue fails the session fast.
	claudeNativePublishQueueSize = 256

	// Upper bound for the stream readers to wait when the publish queue is full
	// before declaring Pub/Sub stalled and failing the session.
	claudeNativeEnqueueTimeout = 30 * time.Second
)

/* --------------------------------------------------------------------------
   ClaudeNativeSession — one running `claude … stream-json` process
   -------------------------------------------------------------------------- */

// ClaudeNativeSession holds a single child process and its stdio pipes. Public
// state is guarded by mu; stdin writes are serialised by stdinMu so concurrent
// Send callers cannot interleave NDJSON envelopes.
type ClaudeNativeSession struct {
	ID      string
	Process *exec.Cmd
	// ranIn is the folder Process was started in: what it wrote is looked for there
	// and nowhere else (session_artifacts.go).
	ranIn       workFolder
	Stdin       io.WriteCloser
	Stdout      io.ReadCloser
	Stderr      io.ReadCloser
	StartedAt   time.Time
	WorkspaceID string
	UID         string

	mu            sync.Mutex
	status        string // "running" | "ended"
	exitCode      int
	stdinMu       sync.Mutex
	stdinClose    sync.Once
	processExited chan struct{}
	done          chan struct{}
	streamDone    chan struct{}
	seq           int64
	// turnSettled is true only while the LAST stdout frame this session produced
	// was a terminal `result`. readStream sets it there and clears it on the next
	// line, so waitForExit can tell "the run finished cleanly and the child then
	// exited" (the utilization probe readStream already fired covers it) from
	// "the child died mid-turn" (nothing has probed for the quota it just spent).
	// Atomic because the stdout scanner writes it and waitForExit reads it.
	turnSettled atomic.Bool
	// pendingApprovals counts can_use_tool control_requests read and not yet
	// answered: a live follow-up is never written while one is open (it would
	// sit beside an approval a person must answer first).
	pendingApprovals atomic.Int32
	// approvals decides which can_use_tool prompts this device answers as
	// allow itself (claude_native_approval.go). Set once at construction.
	approvals *claudeApprovalState
	// killUnconfirmed marks a session whose End escalated to Kill and then
	// timed out waiting for the exit watcher. The session is RETAINED as a
	// tombstone (see end_confirm.go): only probeProcessGone may convert it
	// into the "not found" absence answer the server frees a device on.
	killUnconfirmed bool
	// launchedVersion is the major.minor.patch of the Claude binary this child
	// was spawned from ("" when it could not be established). Live follow-ups
	// are gated on it rather than on the installed version, which an in-place
	// upgrade can change under a running session. Set once at construction.
	launchedVersion string
	// settingsWaiters are the device's own stream-json settings requests
	// still waiting on their control_response, by request_id (an effort
	// change, claude_native_settings.go). readStream hands each answer here
	// and never forwards it. Guarded by settingsMu.
	settingsMu      sync.Mutex
	settingsWaiters map[string]chan claudeControlAnswer
	// consumedInterrupts holds the interruptId of every Stop this session has
	// already acted on, so a redelivered one cannot stop a later turn
	// (claude_native_interrupt.go). One entry per Stop, dropped with the
	// session. Guarded by stdinMu.
	consumedInterrupts map[string]struct{}
	// terminalPublishState reserves this session's ID while its claude_native_ended
	// frame is in flight — see end_confirm.go.
	terminalPublishState
	// sessionLifetime holds the last activity (the idle limit counts from it)
	// and whether End stopped this session — see session_lifetime.go.
	sessionLifetime
}

// Status returns the current lifecycle status under the session mutex.
func (s *ClaudeNativeSession) Status() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

// closeStdin is idempotent.
func (s *ClaudeNativeSession) closeStdin() {
	s.stdinClose.Do(func() {
		_ = s.Stdin.Close()
	})
}

func (s *ClaudeNativeSession) isKillUnconfirmed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.killUnconfirmed
}

func (s *ClaudeNativeSession) markKillUnconfirmed() {
	s.mu.Lock()
	s.killUnconfirmed = true
	s.mu.Unlock()
}

// claudeUserEnvelope wraps a user turn's plain text in the NDJSON envelope
// Claude's --input-format stream-json expects, matching session.go's SendInput.
func claudeUserEnvelope(sessionID, text string) string {
	return fmt.Sprintf(
		`{"type":"user","message":{"role":"user","content":%s},"session_id":"%s","parent_tool_use_id":null}`,
		jsonEscapeString(text), sessionID,
	)
}

/* --------------------------------------------------------------------------
   ClaudeNativeManager — tracks every active session
   -------------------------------------------------------------------------- */

// ClaudeNativeManager owns the active Claude stream-json processes.
type ClaudeNativeManager struct {
	sessions map[string]*ClaudeNativeSession
	// Config is needed at session end to scan for and upload the media the
	// session produced (see collectSessionArtifacts). Without it this
	// manager silently drops every artifact its CLI wrote.
	Config *Config
	mu     sync.RWMutex
}

// NewClaudeNativeManager creates a fresh manager.
func NewClaudeNativeManager(cfg *Config) *ClaudeNativeManager {
	return &ClaudeNativeManager{
		sessions: make(map[string]*ClaudeNativeSession),
		Config:   cfg,
	}
}

// Start launches `claude … stream-json` in cwd. extraArgs are threaded through
// buildClaudeInteractiveArgs in claude_argv.go (which forces the stream-json
// flag set and strips -p/--print). initialPrompt, when non-empty, is delivered
// as the first NDJSON user turn on stdin; stdin is kept open for follow-up
// Send turns.
//
// publishFn receives:
//   - claude_native_message for every stdout stream-json line (verbatim)
//   - claude_native_stderr  for every stderr line
//   - claude_native_error   on a fatal stream condition (oversize / queue stall)
//   - claude_native_ended   when the process exits, carrying ExitCode
//
// onStarted, when non-nil, is invoked after the child process is spawned and
// the stream readers are wired, but BEFORE the initial prompt is written. This
// lets callers publish their `claude_native_started` ack ahead of any
// `claude_native_message` frames the readers may forward, guaranteeing the
// ordering consumers rely on when they initialize state on the started frame.
//
// Start is StartForAgent without the start command's agent id: frames that
// must name this agent take it from the manager's Config alone.
func (m *ClaudeNativeManager) Start(id, cwd string, extraArgs []string, initialPrompt, workspaceID, uid string, publishFn PublishFunc, onStarted func()) error {
	return m.StartForAgent("", id, cwd, extraArgs, initialPrompt, workspaceID, uid, publishFn, onStarted)
}

// frameAgentID is the agent id a session's frames name where the reader
// matches it (the outside-writer frame): this agent's registered id, else the
// id the start command was addressed to.
func (m *ClaudeNativeManager) frameAgentID(commandAgentID string) string {
	if m.Config != nil {
		id := ""
		m.Config.WithPersistenceLock(func() { id = m.Config.AgentID })
		if id != "" {
			return id
		}
	}
	return commandAgentID
}

// StartForAgent is Start for a start command addressed to commandAgentID (the
// fallback for frameAgentID).
func (m *ClaudeNativeManager) StartForAgent(commandAgentID, id, cwd string, extraArgs []string, initialPrompt, workspaceID, uid string, publishFn PublishFunc, onStarted func()) error {
	return m.StartForAgentWithApproval(commandAgentID, id, cwd, extraArgs, initialPrompt, workspaceID, uid, claudeStartApproval{}, publishFn, onStarted)
}

// claudeStartApproval is a START's signed approval fields: the session's
// default disposition, and the instruction id of its initial prompt.
type claudeStartApproval struct {
	Default       string
	InstructionID string
	// PermissionMode is the START's SIGNED coding-agent level
	// (permission_modes.go); "" keeps today's argv exactly.
	PermissionMode string
}

// StartForAgentWithApproval is StartForAgent with the START's signed approval
// fields (claude_native_approval.go). An empty Default asks.
func (m *ClaudeNativeManager) StartForAgentWithApproval(commandAgentID, id, cwd string, extraArgs []string, initialPrompt, workspaceID, uid string, approval claudeStartApproval, publishFn PublishFunc, onStarted func()) error {
	if id == "" {
		return fmt.Errorf("sessionID is required")
	}
	if publishFn == nil {
		return fmt.Errorf("publishFn is required")
	}

	// cwd is required and must be an existing absolute directory — never fall
	// back to the agent's process default (would run Claude against a surprise
	// path). Mirrors the codex app-server guard.
	if cwd == "" {
		return fmt.Errorf("cwd is required for claude native (must point at a workspace directory)")
	}
	if !filepath.IsAbs(cwd) {
		return fmt.Errorf("cwd must be an absolute path; got %q", cwd)
	}
	if info, err := os.Stat(cwd); err != nil {
		return fmt.Errorf("cwd %q is not accessible: %w", cwd, err)
	} else if !info.IsDir() {
		return fmt.Errorf("cwd %q is not a directory", cwd)
	}

	// Re-verify Claude's status-line hook before launching. A Claude Code update
	// rewrites settings.json and can drop our `statusLine`, which silently stops
	// the only writer that carries numbers on interactive renders — with no
	// symptom until someone notices the utilization card frozen. Throttled and
	// mtime-gated (see ensureClaudeStatusLineHookIfStale), so the common case is
	// one Stat. Best-effort and time-bounded: a Claude config dir on a stalled
	// filesystem can never hold up the spawn, and this runs before m.mu is taken
	// so it cannot hold up the manager either.
	reconcileClaudeStatusLineHookBounded("claude-native")

	// Resolved before m.mu is taken, so the config's persistence lock is never
	// waited on while the manager lock is held.
	agentID := m.frameAgentID(commandAgentID)

	// Hold the manager mutex across the spawn so two concurrent Start calls for
	// the same id can't double-spawn (TOCTOU).
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.sessions[id]; exists {
		return fmt.Errorf("claude native session %s already exists", id)
	}

	// The signed level decides the permission flags (permission_modes.go); a
	// level that asks with no stdio prompt tool is refused before any spawn.
	args, extractedPrompt, permErr := claudePermissionArgsFor(m.Config, extraArgs, approval.PermissionMode)
	if permErr != nil {
		return permErr
	}
	executable := resolveExecutable("claude")
	launchedVersion, launchedKey := cliLaunchVersion(claudeCodeCliAgentID, executable)
	prompt := initialPrompt
	if prompt == "" {
		prompt = extractedPrompt
	}

	fmt.Printf("%s[claude-native] Starting session %s: %s %s%s\n",
		colorCyan, id, executable, strings.Join(args, " "), colorReset)

	proc := exec.Command(executable, args...)
	hideWindow(proc)
	proc.Dir = cwd
	guardBatchLaunch(proc)
	// Reuse the generic Claude env prep: strips billing/nested-IDE markers and
	// pins CLAUDE_CODE_ENTRYPOINT=cli so this counts against the interactive
	// subscription allowance, not the Agent SDK credit pool.
	childEnv, _ := prepareClaudeChildEnv("claude", os.Environ())
	proc.Env = childEnv

	stdin, err := proc.StdinPipe()
	if err != nil {
		return fmt.Errorf("failed to create stdin pipe: %w", err)
	}
	stdout, err := proc.StdoutPipe()
	if err != nil {
		stdin.Close()
		return fmt.Errorf("failed to create stdout pipe: %w", err)
	}
	stderr, err := proc.StderrPipe()
	if err != nil {
		stdin.Close()
		stdout.Close()
		return fmt.Errorf("failed to create stderr pipe: %w", err)
	}

	ranIn := folderNow(proc.Dir)
	if err := beginSessionSpawn(id, proc, proc.Dir); err != nil {
		// The feature-folder fence refused it: nothing ran.
		abortSessionSpawn(id)
		stdin.Close()
		stdout.Close()
		stderr.Close()
		return err
	}
	if err := proc.Start(); err != nil {
		abortSessionSpawn(id)
		stdin.Close()
		stdout.Close()
		stderr.Close()
		return fmt.Errorf("failed to start claude (is `claude` on PATH?): %w", err)
	}
	trackSessionProcess(id, proc)
	launchedVersion = confirmCliLaunchVersion(executable, launchedVersion, launchedKey)

	session := &ClaudeNativeSession{
		ID:              id,
		Process:         proc,
		ranIn:           ranIn,
		Stdin:           stdin,
		Stdout:          stdout,
		Stderr:          stderr,
		StartedAt:       time.Now(),
		WorkspaceID:     workspaceID,
		UID:             uid,
		launchedVersion: launchedVersion,
		approvals: newClaudeApprovalState(claudeLaunchAsksEachAction(args), approval.Default).
			withPermissionLevel(claudeDeviceAutoAllowCap(approval.PermissionMode)),
		status:        "running",
		done:          make(chan struct{}),
		processExited: make(chan struct{}),
		streamDone:    make(chan struct{}),
	}

	session.noteActivity()
	m.sessions[id] = session

	if proc.Process != nil {
		globalProcessRegistry.Register(proc.Process.Pid, "claude-native:"+id)
	}

	// Fire the started ack BEFORE spawning the stdout/stderr reader goroutines
	// so `claude_native_started` is published ahead of any
	// `claude_native_message`/`claude_native_stderr` frames — even if Claude
	// emits early startup output (auth error, diagnostic) before we get to
	// writing the initial prompt. The OS pipe buffer holds any early bytes
	// until the readers below drain them, so no frame is lost.
	if onStarted != nil {
		onStarted()
	}

	go m.readStream(session, publishFn)
	go m.waitForExit(session, publishFn)

	// Discovery flags sessions this agent drives, and never counts its own
	// child as another writer; a session resumed in place is watched for one
	// (cli_session_outside_writer.go). A --fork-session start is a copy under a NEW
	// id (recorded from its init frame in readStream): the original stays the
	// other program's, so it is neither claimed nor watched, and a send into
	// the copy is never held for what the original's editor does.
	if proc.Process != nil {
		recordClaudeOwnPID(proc.Process.Pid, true)
	}
	if resumeID := claudeResumedInPlaceID(extraArgs); resumeID != "" {
		recordClaudeOwnSessionID(resumeID)
		startClaudeOutsideWriterWatcher(session, resumeID, agentID, publishFn)
	}

	// Deliver the first user turn (if any) after the readers are wired so we
	// never miss Claude's response frames. A failure here means the session
	// never actually got the user's first message — publish a typed error
	// frame (waitForExit still emits claude_native_ended once the child
	// exits) so the consumer sees the failure instead of a silent empty chat.
	if prompt != "" {
		// The initial prompt is the START's own instruction: its turn follows
		// the session's default.
		startTurn := claudeTurnApproval{Disposition: approval.Default, InstructionID: approval.InstructionID}
		if err := m.writeUserTurnAccepting(session, prompt, nil, startTurn); err != nil {
			fmt.Printf("%s[claude-native] Failed to send initial prompt to %s: %v%s\n",
				colorRed, id, err, colorReset)
			seq := atomic.AddInt64(&session.seq, 1)
			publishFn(resultMsg{
				ID:          session.ID,
				WorkspaceID: session.WorkspaceID,
				UID:         session.UID,
				Output:      fmt.Sprintf("failed to deliver initial prompt: %v", err),
				Status:      "error",
				Ts:          time.Now().UnixMilli(),
				Version:     Version,
				Type:        "claude_native_error",
				BootID:      agentBootID,
				SessionID:   session.ID,
				Seq:         int(seq),
			})
			if session.Status() != "ended" {
				session.mu.Lock()
				session.status = "ended"
				session.mu.Unlock()
				if session.Process != nil && session.Process.Process != nil {
					_ = session.Process.Process.Kill()
				}
			}
		} else {
			fmt.Printf("%s[claude-native] Sent initial prompt to %s (%d chars)%s\n",
				colorGreen, id, len(prompt), colorReset)
		}
	}

	fmt.Printf("%s[claude-native] Session %s started (PID: %d)%s\n",
		colorGreen, id, proc.Process.Pid, colorReset)
	return nil
}

// Send delivers a follow-up user turn. text is the raw user message; the
// manager wraps it in the NDJSON user envelope (callers never construct the
// protocol frame themselves — unlike codex/grok which forward JSON-RPC).
func (m *ClaudeNativeManager) Send(id string, text string) error {
	return m.SendAccepting(id, text, nil)
}

// SendAccepting is Send that calls accept (when non-nil) at the ownership
// boundary: under stdinMu, after every refusal, immediately BEFORE the turn is
// written. A relayed voice turn records `accepted` in the durable turn inbox
// there (relay_turn_inbox.go) — once the envelope is on the child's stdin the
// turn is running, so recording it afterwards would let a crash in between
// look like a turn that never started, and the redelivery would run it twice.
// An accept error (the acceptance could not be made durable) refuses the turn.
func (m *ClaudeNativeManager) SendAccepting(id string, text string, accept func() error) error {
	return m.SendTurn(id, text, accept, claudeTurnApproval{})
}

// SendTurn is SendAccepting with the instruction's signed approval fields
// (claude_native_approval.go): the disposition the turn's tool-use prompts
// follow, applied under stdinMu immediately before the text is written. An
// empty Disposition inherits the most recent attributed turn's.
func (m *ClaudeNativeManager) SendTurn(id string, text string, accept func() error, approval claudeTurnApproval) error {
	session := m.Get(id)
	if session == nil {
		return fmt.Errorf("claude native session %s not found", id)
	}
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("payload is empty")
	}
	return m.writeUserTurnAccepting(session, text, accept, approval)
}

// writeUserTurn is writeUserTurnAccepting with no acceptance callback and no
// signed approval fields (the turn inherits).
func (m *ClaudeNativeManager) writeUserTurn(session *ClaudeNativeSession, text string) error {
	return m.writeUserTurnAccepting(session, text, nil, claudeTurnApproval{})
}

// writeUserTurnAccepting serialises a single NDJSON user envelope to the
// child's stdin with a fail-fast timeout, after the relay acceptance callback
// (see SendAccepting) and the turn's approval disposition. On a stalled write
// it closes stdin, marks the session ended, and kills the child so
// waitForExit publishes the terminal frame — this guarantees a later Send
// cannot interleave with an abandoned write goroutine.
func (m *ClaudeNativeManager) writeUserTurnAccepting(session *ClaudeNativeSession, text string, accept func() error, approval claudeTurnApproval) error {
	envelope := claudeUserEnvelope(session.ID, text)

	session.stdinMu.Lock()
	defer session.stdinMu.Unlock()

	if session.Status() == "ended" {
		return fmt.Errorf("claude native session %s has ended", session.ID)
	}
	if err := acceptRelayDelivery(accept); err != nil {
		return err
	}

	// A follow-up turn is being delivered, so an earlier terminal `result` no
	// longer describes the end of this run. Cleared BEFORE the write for the same
	// reason as the managed path (session.go SendInput): readStream clears it per
	// line, but a session killed — including by this function's own write-timeout
	// escalation below — after the turn was accepted and before its next frame
	// would still look settled to waitForExit and skip the abnormal-exit probe,
	// dropping that turn's usage.
	session.turnSettled.Store(false)
	session.noteActivity()

	// The turn's approval disposition is set BEFORE its text reaches the
	// child, under stdinMu, so no prompt this instruction raises can be
	// answered under the turn's earlier disposition. Undone if the write
	// fails (the instruction never reached the child).
	var prevApproval claudeApprovalSnapshot
	if session.approvals != nil {
		prevApproval = session.approvals.beginTurn(approval)
	}

	writeDone := make(chan error, 1)
	go func() {
		_, err := fmt.Fprintln(session.Stdin, envelope)
		writeDone <- err
	}()
	select {
	case err := <-writeDone:
		if err != nil {
			if session.approvals != nil {
				session.approvals.restore(prevApproval)
			}
			return fmt.Errorf("failed to write to claude native session %s stdin: %w", session.ID, err)
		}
	case <-time.After(claudeNativeStdinWriteBudget):
		terminateStalledClaudeWriter(session)
		return fmt.Errorf("timeout writing to claude native session %s stdin — session terminated to prevent frame interleave", session.ID)
	}

	fmt.Printf("%s[claude-native] → %s (%d bytes)%s\n",
		colorBlue, session.ID, len(envelope), colorReset)
	return nil
}

// answerPendingApproval counts one open approval as answered, never below
// zero. A compare-and-swap, not Load-then-Add: the reader resets the count to
// zero at a turn's result, and a decrement racing that reset must not leave
// -1 behind (the next approval would then read as none open).
func (s *ClaudeNativeSession) answerPendingApproval() {
	for {
		n := s.pendingApprovals.Load()
		if n <= 0 || s.pendingApprovals.CompareAndSwap(n, n-1) {
			return
		}
	}
}

// SendControl writes a stream-json control_response to the child's stdin —
// a human's answer to a can_use_tool control_request (the voice relay
// launches Claude with --permission-prompt-tool stdio). Only a well-formed
// control_response object is accepted: this path must never become a way to
// inject a user turn or any other frame. The command is signed like every
// session command.
func (m *ClaudeNativeManager) SendControl(id string, raw string) error {
	session := m.Get(id)
	if session == nil {
		return fmt.Errorf("claude native session %s not found", id)
	}
	line, err := claudeControlResponseLine(raw)
	if err != nil {
		return err
	}
	session.stdinMu.Lock()
	defer session.stdinMu.Unlock()
	if session.Status() == "ended" {
		return fmt.Errorf("claude native session %s has ended", session.ID)
	}
	if err := writeClaudeControlLocked(session, line); err != nil {
		return err
	}
	// The person answered one open approval.
	session.answerPendingApproval()
	return nil
}

// writeClaudeControlLocked writes one validated control_response line to the
// child's stdin (caller holds stdinMu): a person's answer (SendControl) or
// this device's own allow for an autoAllow turn (autoAnswerCanUseTool).
func writeClaudeControlLocked(session *ClaudeNativeSession, line string) error {
	session.noteActivity()
	writeDone := make(chan error, 1)
	go func() {
		_, err := fmt.Fprintln(session.Stdin, line)
		writeDone <- err
	}()
	select {
	case err := <-writeDone:
		if err != nil {
			return fmt.Errorf("failed to write control to claude native session %s: %w", session.ID, err)
		}
		return nil
	case <-time.After(claudeNativeStdinWriteBudget):
		// Same teardown as a stalled user turn: releasing stdinMu with the
		// write still pending would let the next turn or approval write while
		// this one could still land late, out of order, or interleaved.
		terminateStalledClaudeWriter(session)
		return fmt.Errorf("timeout writing control to claude native session %s — session terminated to prevent frame interleave", session.ID)
	}
}

// claudeNativeStdinWriteBudget is the write budget both stdin writers enforce
// — a test seam like codexAppServerStdinWriteBudget, so the stall teardown is
// reachable without waiting out claudeNativeStdinWriteTimeout.
var claudeNativeStdinWriteBudget = claudeNativeStdinWriteTimeout

// claudeNativeGracefulShutdownWait is the wait End enforces at each step — a
// test seam like claudeNativeStdinWriteBudget.
var claudeNativeGracefulShutdownWait = claudeNativeGracefulShutdownTimeout

// terminateStalledClaudeWriter tears a session down after a stdin write
// timed out (caller holds stdinMu): close stdin so the abandoned write
// goroutine fails instead of landing later, mark the session ended so every
// later write is refused, and kill the child so waitForExit publishes the
// terminal frame.
func terminateStalledClaudeWriter(session *ClaudeNativeSession) {
	session.closeStdin()
	session.mu.Lock()
	session.status = "ended"
	session.mu.Unlock()
	if session.Process != nil && session.Process.Process != nil {
		_ = session.Process.Process.Kill()
	}
}

// claudeControlResponseLine validates a control payload and returns it as ONE
// NDJSON line. Only a control_response naming a request_id passes; embedded
// newlines are compacted away so the payload cannot split into several
// frames (e.g. a smuggled user turn) on the child's stdin.
func claudeControlResponseLine(raw string) (string, error) {
	var frame struct {
		Type     string `json:"type"`
		Response struct {
			RequestID string `json:"request_id"`
		} `json:"response"`
	}
	if err := json.Unmarshal([]byte(raw), &frame); err != nil {
		return "", fmt.Errorf("control payload is not a single JSON object: %w", err)
	}
	if frame.Type != "control_response" || frame.Response.RequestID == "" {
		return "", fmt.Errorf("control payload must be a control_response with a request_id")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(raw)); err != nil {
		return "", fmt.Errorf("control payload is not compactable JSON: %w", err)
	}
	return compact.String(), nil
}

// End shuts down a session: close stdin (Claude's graceful exit), then escalate
// to SIGINT and finally SIGKILL.
func (m *ClaudeNativeManager) End(id string) error {
	session := m.Get(id)
	if session == nil {
		return fmt.Errorf("claude native session %s not found", id)
	}
	processExited := processExitSignal(session.processExited, session.done)
	select {
	case <-processExited:
		// The watcher owns artifact collection, terminal publication and removal.
		return nil
	default:
	}

	if session.Status() == "ended" {
		// The watcher owns terminal publication and removal; retain the ID until
		// it has established the in-flight publish reservation.
		return nil
	}

	// A prior End already escalated to Kill and timed out on the exit
	// watcher. The session is a retained tombstone: only VERIFIED OS-level
	// process absence may become the "not found" answer the server frees the
	// device on (Codex P1 — see end_confirm.go).
	if session.isKillUnconfirmed() {
		if probeProcessGone(session.Process) {
			if !streamDrainConfirmed(session.streamDone) {
				return fmt.Errorf("claude native session %s process absence verified but old stream publishers have not drained; session retained: %w", id, errEndUnconfirmed)
			}
			if !m.removeSessionIfSame(id, session) {
				// See CodexAppServerManager.End — the ID is not ours to free.
				return fmt.Errorf("claude native session %s could not be released — a terminal frame is still in flight or the ID was re-taken: %w", id, errEndUnconfirmed)
			}
			return fmt.Errorf("claude native session %s not found", id)
		}
		if session.Process.Process != nil {
			if killErr := session.Process.Process.Kill(); killErr != nil {
				fmt.Printf("%s[claude-native] Re-kill failed for %s: %v%s\n",
					colorRed, id, killErr, colorReset)
			}
		}
		if waitDoneConfirm(processExited, killConfirmTimeout) {
			return nil
		}
		return fmt.Errorf("claude native session %s kill unconfirmed after %s; session retained pending process-absence verification: %w", id, killConfirmTimeout, errEndUnconfirmed)
	}

	fmt.Printf("%s[claude-native] Ending session %s gracefully...%s\n",
		colorYellow, id, colorReset)

	session.requestStop()
	session.closeStdin()

	select {
	case <-processExited:
	case <-time.After(claudeNativeGracefulShutdownWait):
		fmt.Printf("%s[claude-native] Stdin close didn't exit %s — interrupting%s\n",
			colorYellow, id, colorReset)
		_ = interruptProcess(session.Process)
		select {
		case <-processExited:
		case <-time.After(claudeNativeGracefulShutdownWait):
			fmt.Printf("%s[claude-native] Force killing session %s%s\n",
				colorRed, id, colorReset)
			if session.Process.Process != nil {
				if killErr := session.Process.Process.Kill(); killErr != nil {
					fmt.Printf("%s[claude-native] Kill failed for %s: %v%s\n",
						colorRed, id, killErr, colorReset)
				}
			}
			// BOUNDED wait — see end_confirm.go for why blocking here
			// indefinitely wedged an entire device (2026-08-27).
			if !waitDoneConfirm(processExited, killConfirmTimeout) {
				fmt.Printf("%s[claude-native] Kill unconfirmed for %s after %s — retaining tombstone; a later end verifies process absence%s\n",
					colorRed, id, killConfirmTimeout, colorReset)
				session.markKillUnconfirmed()
				// Deliberately NOT "session <id> not found": the process may
				// still be alive, and the server must keep the device fenced
				// until absence is VERIFIED (see the tombstone branch above).
				return fmt.Errorf("claude native session %s kill unconfirmed after %s; session retained pending process-absence verification: %w", id, killConfirmTimeout, errEndUnconfirmed)
			}
		}
	}

	// The watcher retains the exited session until terminal publication is
	// reserved, so a replacement cannot steal the old frame's session ID.
	return nil
}

// Get returns the session for id, or nil.
func (m *ClaudeNativeManager) Get(id string) *ClaudeNativeSession {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessions[id]
}

// ActiveCount returns the number of tracked sessions.
func (m *ClaudeNativeManager) ActiveCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.sessions)
}

// CleanupStale ends sessions idle for longer than maxAge. Run as a goroutine.
func (m *ClaudeNativeManager) CleanupStale(maxAge time.Duration) {
	ticker := time.NewTicker(claudeNativeCleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			m.endStaleSessions(maxAge)
		case <-shutdownChan:
			return
		}
	}
}

// endStaleSessions ends any session idle for longer than maxAge. Split out for
// testing.
func (m *ClaudeNativeManager) endStaleSessions(maxAge time.Duration) {
	endIdleSessions(&m.mu, m.sessions, maxAge,
		func(s *ClaudeNativeSession) (time.Time, int) {
			return s.StartedAt, liveSessionPID(s.Process, processExitSignal(s.processExited, s.done))
		},
		func(id string, _ *ClaudeNativeSession, idle time.Duration) {
			fmt.Printf("%s[claude-native] Cleaning up stale session %s (idle for %v)%s\n",
				colorYellow, id, idle, colorReset)
			_ = m.End(id)
		})
}

// ShutdownAll ends every active session (agent shutdown).
func (m *ClaudeNativeManager) ShutdownAll() {
	m.mu.RLock()
	ids := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	m.mu.RUnlock()
	if len(ids) > 0 {
		fmt.Printf("%s[claude-native] Shutting down %d active session(s)...%s\n",
			colorYellow, len(ids), colorReset)
	}
	for _, id := range ids {
		_ = m.End(id)
	}
}

func (m *ClaudeNativeManager) removeSession(id string) {
	m.mu.Lock()
	if s, ok := m.sessions[id]; ok && s.Process != nil && s.Process.Process != nil {
		globalProcessRegistry.Deregister(s.Process.Process.Pid)
	}
	delete(m.sessions, id)
	m.mu.Unlock()
	releaseLedgerSession(id)
}

// removeSessionIfSame removes id only while it still maps to THIS session —
// see CodexAppServerManager.removeSessionIfSame for the reused-ID watcher
// race this prevents (Codex P2).//
// It also refuses while a terminal frame is in flight for s: the frame is
// already travelling under this ID, so freeing the ID now would let a
// replacement Start receive it as its own shutdown evidence (Codex P2, round
// 4). The publisher performs the removal itself once delivery completes.
//
// Returns whether id is free of s afterwards — false means either a
// replacement already owns the ID or the release is deferred to the in-flight
// publisher, and in both cases the caller must NOT report this session's
// absence.
func (m *ClaudeNativeManager) removeSessionIfSame(id string, s *ClaudeNativeSession) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.sessions[id]
	if !ok {
		return true
	}
	if cur != s || s.terminalPublishInFlight() {
		return false
	}
	if s.Process != nil && s.Process.Process != nil {
		globalProcessRegistry.Deregister(s.Process.Process.Pid)
	}
	delete(m.sessions, id)
	releaseLedgerSession(id)
	return true
}

/* --------------------------------------------------------------------------
   Stream + exit handling
   -------------------------------------------------------------------------- */

// claudeStreamDeltaPrefix starts every partial-message event Claude Code writes
// with --include-partial-messages (`{"type":"stream_event","event":{…}}`).
const claudeStreamDeltaPrefix = `{"type":"stream_event",`

// isClaudeStreamDeltaLine reports whether a stdout line is a partial-message
// delta, the one frame that may be published after frames printed later
// (startOrderedFirstTerminalPublisher). It matches the exact prefix Claude
// writes and nothing else: a line it does not recognise stays in order, which
// is never wrong, only slower. The result, the assistant recap, a permission
// request and every system frame start differently, so they always stay in
// order.
func isClaudeStreamDeltaLine(line string) bool {
	return strings.HasPrefix(line, claudeStreamDeltaPrefix)
}

// readStream forwards every stdout stream-json line as claude_native_message
// (VERBATIM — the frontend parseClaudeEvents does all semantic interpretation)
// and every stderr line as claude_native_stderr. Unlike codex we do NOT reject
// non-JSON stdout lines: Claude's --verbose mode can interleave the occasional
// non-JSON diagnostic, and the frontend parser already skips unparseable lines,
// so forwarding them verbatim is both simpler and more robust than failing the
// session. Frames are still never dropped: oversize frames or a stalled publish
// queue fail the session fast (a dropped frame would corrupt the transcript).
func (m *ClaudeNativeManager) readStream(session *ClaudeNativeSession, publishFn PublishFunc) {
	defer close(session.streamDone)

	// Two queues, one serial publisher: every frame but a stream_event delta is
	// published in order and never waits behind the deltas queued before it
	// (startOrderedFirstTerminalPublisher). Each queue has its own bound, so a
	// stalled publish still fails the session fast.
	queue := make(chan resultMsg, claudeNativePublishQueueSize)
	deltaQueue := make(chan resultMsg, claudeNativePublishQueueSize)
	publisherDone := startOrderedFirstTerminalPublisher(queue, deltaQueue, publishFn)
	defer func() {
		close(queue)
		close(deltaQueue)
		<-publisherDone
	}()

	enqueueTo := func(q chan<- resultMsg, msg resultMsg) bool {
		select {
		case q <- msg:
			return true
		case <-time.After(claudeNativeEnqueueTimeout):
			return false
		}
	}

	failSessionFatally := func(reason string, droppedType string) {
		fmt.Printf("%s[claude-native] Publish queue stalled for %s — failing session (dropped %s)%s\n",
			colorRed, session.ID, droppedType, colorReset)
		seq := atomic.AddInt64(&session.seq, 1)
		publishFn(resultMsg{
			ID:          session.ID,
			WorkspaceID: session.WorkspaceID,
			UID:         session.UID,
			Output:      reason,
			Status:      "error",
			Ts:          time.Now().UnixMilli(),
			Version:     Version,
			Type:        "claude_native_error",
			BootID:      agentBootID,
			SessionID:   session.ID,
			Seq:         int(seq),
		})
		if session.Process != nil && session.Process.Process != nil {
			_ = session.Process.Process.Kill()
		}
	}

	publishOrFailTo := func(q chan<- resultMsg, msg resultMsg, droppedType string) bool {
		encoded, err := json.Marshal(msg)
		if err != nil {
			failSessionFatally(
				fmt.Sprintf("claude native envelope failed to marshal: %v — session terminated", err),
				droppedType,
			)
			return false
		}
		if len(encoded) > claudeNativeMaxPublishSize {
			failSessionFatally(
				fmt.Sprintf(
					"claude native envelope marshaled to %d bytes after JSON escaping, exceeding the %d-byte publishable limit — session terminated to avoid silent Pub/Sub rejection",
					len(encoded), claudeNativeMaxPublishSize,
				),
				droppedType,
			)
			return false
		}
		if !enqueueTo(q, msg) {
			failSessionFatally("claude native publish queue stalled — terminating session to avoid dropping frames", droppedType)
			return false
		}
		return true
	}
	publishOrFail := func(msg resultMsg, droppedType string) bool {
		return publishOrFailTo(queue, msg, droppedType)
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		scanner := bufio.NewScanner(session.Stdout)
		scanner.Buffer(make([]byte, 0, 256*1024), claudeNativeMaxLineSize)
		fmt.Printf("%s[claude-native] stdout scanner started for %s%s\n",
			colorCyan, session.ID, colorReset)
		lineCount := 0
		for scanner.Scan() {
			lineCount++
			trimmed := strings.TrimSpace(scanner.Text())
			if id := claudeInitSessionID(trimmed); id != "" {
				recordClaudeOwnSessionID(id)
			}
			if trimmed == "" {
				continue
			}
			session.noteOutput(trimmed)
			// The answer to one of the device's OWN settings requests (an
			// effort change): handed to the waiting call, never published, so
			// the chat never renders it and the turn state is not touched.
			if session.consumeSettingsResponse(trimmed) {
				continue
			}
			// The answer to one of the device's own turn-interrupt requests:
			// swallowed here so it never reaches the chat or resets turnSettled.
			if session.consumeInterruptResponse(trimmed) {
				continue
			}
			// The child is producing again, so any earlier `result` no longer
			// describes the end of the run — a new turn is under way. Cleared here
			// rather than at the result site so every frame counts, including the
			// rate-limit and error lines that never reach the publish below.
			session.turnSettled.Store(false)
			if len(trimmed) > claudeNativeMaxFrameSize {
				failSessionFatally(
					fmt.Sprintf(
						"claude emitted a %d-byte frame exceeding the %d-byte publishable limit — session terminated to avoid silent drop",
						len(trimmed), claudeNativeMaxFrameSize,
					),
					"claude_native_oversize_frame",
				)
				return
			}
			seq := atomic.AddInt64(&session.seq, 1)
			if lineCount <= 3 {
				fmt.Printf("%s[claude-native] stdout[%d] %s: %s%s\n",
					colorCyan, lineCount, session.ID, truncateString(trimmed, 200), colorReset)
			}
			// Passive utilization capture (side-effect only; does not alter
			// framing) so cliagent_usage_claudecode.go can read rate limits.
			// When the parse yields a hard-quota rejection, mirror session.go
			// and publish formatClaudeLimitLine as a dedicated frame — the
			// legacy path emits this so agent-orchestrator-service's
			// detectRateLimit can defer the execution and auto-resume at the
			// reset instant. Without this frame native sessions that hit
			// Claude limits finish/fail instead of being rescheduled.
			if rejected := captureClaudeRateLimitLine(trimmed, time.Now()); rejected != nil {
				limitSeq := atomic.AddInt64(&session.seq, 1)
				if !publishOrFail(resultMsg{
					ID:          session.ID,
					WorkspaceID: session.WorkspaceID,
					UID:         session.UID,
					Output:      formatClaudeLimitLine(*rejected),
					Status:      "success",
					Ts:          time.Now().UnixMilli(),
					Version:     Version,
					Type:        "claude_native_ratelimit",
					SessionID:   session.ID,
					Seq:         int(limitSeq),
				}, "claude_native_ratelimit") {
					return
				}
				fmt.Printf("%s[claude-native] rate limit rejected for %s — resets %s%s\n",
					colorYellow, session.ID,
					time.UnixMilli(rejected.ResetsAtMs).UTC().Format(time.RFC3339), colorReset)
			}
			// A partial-message delta waits behind every other frame
			// (startOrderedFirstTerminalPublisher), so the recap, the result and
			// a permission request reach the cloud without queueing behind it.
			lane := queue
			if isClaudeStreamDeltaLine(trimmed) {
				lane = deltaQueue
			}
			// A tool-use prompt in an autoAllow turn (a chat or typed
			// instruction of a shared session) is answered here, as allow,
			// before its chunk is published; the chunk carries the mark that
			// records it. Every other prompt is published for a person.
			var autoApproval *claudeAutoApprovalMark
			isCanUseTool := false
			if requestID, input, ok := claudeCanUseToolRequest(trimmed); ok {
				isCanUseTool = true
				autoApproval = m.autoAnswerCanUseTool(session, requestID, input)
			}
			if !publishOrFailTo(lane, resultMsg{
				ID:           session.ID,
				WorkspaceID:  session.WorkspaceID,
				UID:          session.UID,
				Output:       trimmed,
				Status:       "success",
				Ts:           time.Now().UnixMilli(),
				Version:      Version,
				Type:         "claude_native_message",
				SessionID:    session.ID,
				Seq:          int(seq),
				AutoApproval: autoApproval,
			}, "claude_native_message") {
				return
			}
			// A completed turn is when the account's real percentages have just
			// moved — and when the stream has told us nothing numeric, because an
			// under-quota run emits only usage-less heartbeats. Kick the bounded
			// probe AFTER the frame is published so it can never reorder frames or
			// delay waitForExit; it is asynchronous, single-flight and throttled.
			// detectResultEvent is the same terminal-frame decision session.go
			// makes for the managed path — one definition, so the two execution
			// paths can never disagree about what "the run finished" means.
			// Only a prompt left for a person is open: an answered one holds
			// no live follow-up back.
			if isCanUseTool && autoApproval == nil {
				session.pendingApprovals.Add(1)
			}
			if detectResultEvent("claude", trimmed) {
				session.turnSettled.Store(true)
				// A finished turn has no approval left open, and the next
				// prompt follows the session's default until a turn opens.
				session.pendingApprovals.Store(0)
				if session.approvals != nil {
					session.approvals.settle()
				}
				triggerClaudeUsageProbeAfterRun()
			}
		}
		if err := scanner.Err(); err != nil {
			fmt.Printf("%s[claude-native] stdout scanner error for %s: %v%s\n",
				colorRed, session.ID, err, colorReset)
			failSessionFatally(
				fmt.Sprintf("claude stdout scanner error: %v — session terminated", err),
				"claude_native_scanner_error",
			)
		}
		fmt.Printf("%s[claude-native] stdout scanner done for %s (%d lines)%s\n",
			colorYellow, session.ID, lineCount, colorReset)
	}()

	go func() {
		defer wg.Done()
		scanner := bufio.NewScanner(session.Stderr)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			if strings.TrimSpace(line) == "" {
				continue
			}
			seq := atomic.AddInt64(&session.seq, 1)
			fmt.Printf("%s[claude-native] stderr %s: %s%s\n",
				colorYellow, session.ID, truncateString(line, 200), colorReset)
			if !publishOrFail(resultMsg{
				ID:          session.ID,
				WorkspaceID: session.WorkspaceID,
				UID:         session.UID,
				Output:      line,
				Status:      "success",
				Ts:          time.Now().UnixMilli(),
				Version:     Version,
				Type:        "claude_native_stderr",
				SessionID:   session.ID,
				Seq:         int(seq),
			}, "claude_native_stderr") {
				return
			}
		}
		// stderr scanner errors are diagnostic, not protocol-fatal — log only.
		if err := scanner.Err(); err != nil {
			fmt.Printf("%s[claude-native] stderr scanner error for %s: %v%s\n",
				colorRed, session.ID, err, colorReset)
		}
	}()

	wg.Wait()
}

func (m *ClaudeNativeManager) waitForExit(session *ClaudeNativeSession, publishFn PublishFunc) {
	// Reap via os.Process.Wait, NOT exec.Cmd.Wait. StdoutPipe docs: "it is
	// incorrect to call Wait before all reads from the pipe have completed" —
	// Cmd.Wait closes the parent ends of StdoutPipe/StderrPipe the moment the
	// child exits, which can truncate the final stream-json frame still
	// buffered in the scanner. When claude writes a terminal `result` frame
	// and exits immediately after (auth failure, end-of-turn flush), losing
	// that frame corrupts the transcript. Split exit detection (Process.Wait)
	// from pipe cleanup (Close below, gated on streamDone) — same pattern as
	// the Grok ACP manager.
	state, _ := session.Process.Process.Wait()
	closeProcessExited(session.processExited)
	stoppedByAgent := session.stopRequested()
	recordClaudeOwnPID(session.Process.Process.Pid, false)

	// Drain the scanner goroutines BEFORE closing pipes so they see EOF
	// naturally on the OS pipe buffer, including the final frame. The child's
	// write ends are already closed (Process.Wait only returns post-exit); a
	// wedged scanner falls through to the drain timeout + force-close.
	select {
	case <-session.streamDone:
	case <-time.After(claudeNativeStreamDrainTimeout):
		fmt.Printf("%s[claude-native] Stream drain timed out for %s — forcing pipe close%s\n",
			colorYellow, session.ID, colorReset)
		session.Stdout.Close()
		session.Stderr.Close()
	}

	// Close parent pipe ends. Cmd.Wait would do this for us; since we
	// bypassed it above we mop up ourselves. Close-after-Close is documented
	// as returning ErrClosed without side effects; closeStdin is sync.Once.
	session.closeStdin()
	session.Stdout.Close()
	session.Stderr.Close()

	session.mu.Lock()
	session.status = "ended"
	if state != nil {
		session.exitCode = state.ExitCode()
	} else {
		session.exitCode = -1
	}
	exit := session.exitCode
	session.mu.Unlock()

	// Final utilization attempt for a run that never reached a terminal `result`
	// frame — killed, timed out, a stream failure, or an exit mid-turn. Those runs
	// still consumed quota, so the card must not stay pinned to a pre-run
	// observation just because the turn ended abnormally. This mirrors the managed
	// path's session-end attempt (session.go); every session here is a Claude one,
	// so no command check is needed.
	//
	// Skipped when the run ENDED on its result frame, which is the ordinary
	// one-shot shape. Single-flight would collapse the two requests only if they
	// overlapped: what it cannot collapse is the debt, and an exit trigger records
	// a baseline strictly NEWER than the one the result probe is already sampling,
	// so that probe's settleOwed cannot clear it and a second OAuth request is
	// scheduled a minute later for a run nothing else happened on.
	if !session.turnSettled.Load() {
		triggerClaudeUsageProbeAfterRun()
	}

	// Scan for and upload whatever media this session wrote before announcing
	// the end, so the metadata rides along on the ended frame exactly as it
	// does on the PTY path's session_ended. Skipping this is what made every
	// capture run through a bundled CLI report NO_MEDIA_UPLOADED while the
	// recording sat on the device (prod 2026-08-20, video project vp_a72774c5).
	// BOUNDED: a hung scan/upload here used to suppress the ended frame. End
	// callers now unblock on processExited above, while session.done remains a
	// later watcher/publication lifecycle signal.
	var uploadedFiles []FileInfo
	var uploadErrors []UploadError
	if reserveSessionForTerminalWork(&m.mu, m.sessions, session.ID, session, &session.terminalPublishState) {
		uploadedFiles, uploadErrors, _ = collectSessionArtifactsBounded(m.Config, session.ID, session.WorkspaceID, session.ranIn, session.StartedAt, sessionArtifactCollectTimeout)
	}

	seq := atomic.AddInt64(&session.seq, 1)

	// A wedged watcher can reach this point long after a verified-absence
	// End dropped the tombstone and a replacement Start re-took the ID. The
	// terminal frame is shutdown evidence: delivered while the ID belongs to
	// a replacement, it releases the server's fence for a session that is
	// still running (Codex P2, round 3 — the identity guard covered only map
	// removal). Publish it only while the ID is still THIS session's, atomically
	// re-reserving an already-unclaimed ID against Start's registration.
	if !publishTerminalIfCurrent(&m.mu, m.sessions, session.ID, session, &session.terminalPublishState, publishFn, resultMsg{
		ID:             session.ID,
		WorkspaceID:    session.WorkspaceID,
		UID:            session.UID,
		Output:         fmt.Sprintf("claude native ended (exit code: %d)", exit),
		Status:         "success",
		Ts:             time.Now().UnixMilli(),
		Version:        Version,
		Type:           "claude_native_ended",
		SessionID:      session.ID,
		ExitCode:       exit,
		StoppedByAgent: stoppedByAgent,
		Seq:            int(seq),
		Files:          uploadedFiles,
		UploadErrors:   uploadErrors,
	}, func() { m.removeSessionIfSame(session.ID, session) }) {
		fmt.Printf("%s[claude-native] Suppressed stale claude_native_ended for %s — the ID now belongs to a replacement session%s\n",
			colorYellow, session.ID, colorReset)
	}

	close(session.done)

	fmt.Printf("%s[claude-native] Session %s ended (exit code: %d)%s\n",
		colorYellow, session.ID, exit, colorReset)

	// No-op while the ended frame is still in flight — the publisher's release
	// callback owns the removal in that case (end_confirm.go).
	m.removeSessionIfSame(session.ID, session)
}
