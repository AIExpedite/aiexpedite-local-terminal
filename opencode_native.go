package main

// OpenCodeNativeManager — logical multi-turn chat sessions backed by one-shot
// `opencode run --format json` processes with exact native resume via
// `--session <id>`.
//
// WHY THIS SHAPE
//
//   - `opencode run` is a ONE-SHOT command, not a resident stdio server, so the
//     process model is Antigravity's (one short-lived child per turn, logical
//     session in between) rather than Claude/Codex/Grok's (a resident child
//     speaking a framed protocol).
//
//   - `opencode serve` is OpenCode's HTTP + SSE interface and would give a
//     richer event stream, but it needs a loopback TCP listener, port
//     allocation, bind-address hardening and a firewall story — a new attack
//     surface with no precedent here. Every existing driver in this package is
//     a stdio/argv child under globalProcessRegistry. Per-tool approval
//     round-trips via `serve` would be a follow-up behind this same session
//     kind.
//
//   - `opencode acp` (OpenCode 2.2.7+, acp_profiles.go) is the long-lived
//     driver that gives OpenCode approvals, live follow-ups and exact resume
//     WITHOUT that listener of ours: it is a stdio child like every other
//     driver. It does start a loopback server of its own (`opencode serve
//     --stdio --port 0`), and the owner accepted that on 2026-11-14 ("best
//     practice"): what listens is OpenCode's private child server; OpenCode
//     owns it; it is bound to 127.0.0.1 on a random port, guarded by a
//     256-bit password OpenCode mints per launch, and lives only as long as
//     its stdin. AI Expedite allocates, binds and connects to nothing: it
//     never passes a hostname or a port. OpenCode 1.x never runs through
//     ACP: its `acp` hosts an UNAUTHENTICATED server in-process on
//     127.0.0.1:4096 (L3/L4 spec W-O20), so the version gate refuses it and
//     its npm launcher is refused outright. This driver serves every computer
//     whose OpenCode is older, and every session terminal-service starts on
//     the one-shot kind.
//
//   - Unlike `agy --print` (complete-only output), `opencode run --format json`
//     emits INCREMENTAL JSON events on stdout. Each line is published as its
//     own opencode_native_message frame so the frontend renders text deltas and
//     tool activity in near real time, and the assistant text is also
//     accumulated locally for the bounded replay transcript.
//
//   - `--continue` resumes "the most recent session" globally and is NEVER
//     used: it would cross-wire a chat with whatever the user last ran in their
//     own TUI. Resume is exact-id only, and it is version-gated (upstream has
//     open reports of `--session` misbehaving headlessly). Below
//     openCodeNativeMinVersion the manager does not pass `--session` at all and
//     goes straight to bounded transcript replay, which keeps context rather
//     than silently starting a stateless conversation.
//
// Threat model for the prompt file and the auto-approve flag:
//   Remote AIExpedite users cannot answer local interactive permission prompts
//   on the workstation, so a headless turn must not block on one. The launch is
//   gated by: (1) per-device "Enable OpenCode chat sessions" opt-in,
//   (2) workspace membership + device ownership checks in terminal-service,
//   (3) parent orchestration approval for terminal access, (4) working-directory
//   scope re-verified on every turn (containedCwd), (5) process registration +
//   orphan cleanup limited to AIExpedite-owned PIDs, (6) redacted telemetry (no
//   prompts/secrets). The prompt is delivered on stdin from an owner-only
//   (0600) temp file rather than argv, so it never appears in a process listing
//   and is not subject to the Windows CreateProcess ~32KB argv ceiling.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	openCodeNativeMaxStdout = 8 * 1024 * 1024
	openCodeNativeMaxStderr = 1 * 1024 * 1024
	// Bounded copy of raw stdout kept purely for failure diagnosis (the
	// missing-session probe). It is NEVER used as assistant text — that stays
	// the parsed-event accumulation — so a banner or a plain-text CLI error
	// cannot reach the transcript through it.
	openCodeNativeMaxRawStdout = 64 * 1024
	// Longest single JSON event line accepted from stdout. A frame beyond this
	// is a hard turn error rather than a silent truncation — a half-parsed
	// event would render as a corrupt assistant message.
	openCodeNativeMaxFrameBytes = 4 * 1024 * 1024
	// Soft ceiling for a single turn.
	openCodeNativeDefaultTurnTimeout = 10 * time.Minute
	openCodeNativeGracefulKillWait   = 3 * time.Second
	openCodeNativeMaxAge             = 6 * time.Hour
	openCodeNativeCleanupInterval    = 60 * time.Second
	// Replay bounds when native resume is unavailable. Mirrors
	// shared-constants CLI_NATIVE_REPLAY_BOUNDS.
	openCodeReplayMaxMessages = 24
	openCodeReplayMaxChars    = 48_000
	// Minimum `opencode` version that is passed `--session <id>`. Mirrors
	// shared-constants OPENCODE_NATIVE_MIN_VERSION.
	openCodeNativeMinVersion = "0.4.0"
	// The prompt goes to a temp file consumed on stdin, not argv, so the
	// CreateProcess argv ceiling does not apply. This cap exists only so a
	// runaway caller cannot ask the device to buffer an unbounded prompt.
	openCodeNativeMaxPromptBytes = 1024 * 1024
	// GCP Pub/Sub documented per-message publish ceiling. Authoritative gate
	// after marshaling the resultMsg envelope (JSON escaping can inflate a
	// frame that already fits openCodeNativeMaxFrameBytes).
	openCodeNativeMaxPublishSize = 10_000_000
)

/* --------------------------------------------------------------------------
   Session
   -------------------------------------------------------------------------- */

// OpenCodeNativeSession is a logical multi-turn conversation. Like the
// Antigravity manager and unlike Claude/Grok/Codex, there is no resident
// process between turns — each Send spawns a one-shot `opencode run` and waits
// for completion.
type OpenCodeNativeSession struct {
	ID string
	// NativeSessionID is OpenCode's own session id, captured from the event
	// stream (or the storage-dir snapshot fallback) after the first successful
	// turn and passed as `--session` on every later turn.
	NativeSessionID string
	Cwd             string
	// WorkspaceRoot is the session's own symlink-resolved start cwd, retained
	// so each turn can re-verify Cwd right before launch. See containedCwd for
	// why the check has to run per turn rather than only at Start.
	WorkspaceRoot string
	WorkspaceID   string
	UID           string
	StartedAt     time.Time
	// Bounded transcript for replay recovery (user/assistant pairs).
	Transcript []openCodeTurn
	// LaunchArgs are the START's `--model` / `--variant`
	// (openCodeNativeLaunchArgs), appended to every turn's argv: the first,
	// each resumed one and the replay recovery alike. Changed only by
	// beginTurn (under mu, with turnMu held), so the turn that holds turnMu
	// reads it without a lock and a running turn is never touched.
	LaunchArgs []string
	// nextLaunchArgs is an effort change staged for the NEXT turn
	// (SetLaunchEffort), promoted into LaunchArgs by beginTurn. nil = none.
	// Guarded by mu.
	nextLaunchArgs []string

	mu            sync.Mutex
	status        string // "idle" | "running" | "ended"
	activeProcess *exec.Cmd
	activeCancel  func()
	seq           int64
	// publishFn is the Pub/Sub publisher bound at Start (refreshed on Send).
	// Stale GC uses it to emit opencode_native_ended when reaping — End alone
	// does not publish (the explicit opencode_native_end handler does).
	publishFn PublishFunc
	// turnMu serialises Send so two concurrent turns cannot race on the same
	// native session or interleave transcript updates.
	turnMu sync.Mutex
	// endDrainUnconfirmed marks a session whose End cancelled/killed its turn
	// and then timed out on the turnMu drain barrier. The session is RETAINED
	// as a tombstone (see end_confirm.go): only a verified-absent turn process
	// may convert it into the "not found" absence answer.
	endDrainUnconfirmed bool
	// ownIO is when this session's last turn ended (its child had exited):
	// the outside-writer watcher of the conversation it continues reads it
	// (TurnState), so that turn's own store writes are never another
	// program's.
	ownIO cliSessionOwnIO
	// sessionLifetime holds the last activity the idle limit counts from — see
	// session_lifetime.go.
	sessionLifetime
}

type openCodeTurn struct {
	Role    string // "user" | "assistant"
	Content string
	At      time.Time
}

func (s *OpenCodeNativeSession) Status() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *OpenCodeNativeSession) setStatus(st string) {
	s.mu.Lock()
	s.status = st
	s.mu.Unlock()
}

// beginTurn atomically transitions an idle session to "running". Returns false
// if End marked the session "ended" in the race between the caller's prior
// Status() check and this transition — so a turn cannot overwrite an "ended"
// status back to "running" and thereby hide the cancellation, leaving an
// `opencode` process alive after a Stop.
func (s *OpenCodeNativeSession) beginTurn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status == "ended" {
		return false
	}
	promoteNextLaunchArgs(&s.LaunchArgs, &s.nextLaunchArgs)
	s.status = "running"
	s.noteActivity()
	return true
}

// setActiveProcess registers the in-flight one-shot process. If End already
// marked the session ended (race before activeCancel was stored), the cancel
// callback is invoked immediately so a late-started child cannot keep running
// tools after the chat was stopped.
func (s *OpenCodeNativeSession) setActiveProcess(cmd *exec.Cmd, cancel func()) {
	s.mu.Lock()
	ended := s.status == "ended"
	s.activeProcess = cmd
	s.activeCancel = cancel
	s.mu.Unlock()
	s.noteActivity()
	if ended && cancel != nil {
		cancel()
	}
}

func (s *OpenCodeNativeSession) clearActiveProcess() {
	s.mu.Lock()
	s.activeProcess = nil
	s.activeCancel = nil
	s.mu.Unlock()
	s.noteActivity()
}

/* --------------------------------------------------------------------------
   Manager
   -------------------------------------------------------------------------- */

// OpenCodeNativeManager owns logical OpenCode chat sessions.
type OpenCodeNativeManager struct {
	sessions map[string]*OpenCodeNativeSession
	mu       sync.RWMutex
}

// NewOpenCodeNativeManager creates a fresh manager.
func NewOpenCodeNativeManager() *OpenCodeNativeManager {
	return &OpenCodeNativeManager{
		sessions: make(map[string]*OpenCodeNativeSession),
	}
}

// Start registers a logical session. No CLI process is launched until Send.
// publishFn is retained so stale GC can emit opencode_native_ended when the
// cloud never sends opencode_native_end (idle expiry / dropped end command).
// onStarted is invoked after the session is registered so callers can publish
// opencode_native_started before any later frames.
// resumeSessionID seeds NativeSessionID so the FIRST turn of a NEW terminal
// session continues an EXISTING OpenCode session (`--session <id>`), which is
// what makes conversation-scoped resume possible after the previous terminal
// session's device claim was reclaimed: the cloud reads the id off the durable
// pointer it committed from a prior completion frame and hands it back here.
// Empty means "start a fresh session" — the pre-existing behaviour.
//
// Not validated against the local store: a stale id is recoverable at turn
// time (Send's looksLikeMissingSession → bounded transcript replay), which is a
// better answer than refusing the start. Same contract as Antigravity's seed.
//
// Start carries no START args, so every turn runs OpenCode's own default
// model; the Pub/Sub start goes through StartWithArgs.
func (m *OpenCodeNativeManager) Start(id, cwd string, workspaceID, uid, resumeSessionID string, publishFn PublishFunc, onStarted func()) error {
	return m.StartWithArgs(id, cwd, workspaceID, uid, resumeSessionID, nil, publishFn, onStarted)
}

// StartWithArgs is Start for a START command: startArgs are its signed args,
// of which the session keeps only `--model` / `--variant`
// (openCodeNativeLaunchArgs) and applies them to every turn. A redelivered
// start keeps the flags the session registered with.
func (m *OpenCodeNativeManager) StartWithArgs(id, cwd string, workspaceID, uid, resumeSessionID string, startArgs []string, publishFn PublishFunc, onStarted func()) error {
	if id == "" {
		return fmt.Errorf("sessionID is required")
	}
	if cwd == "" {
		return fmt.Errorf("cwd is required for opencode native (must point at a workspace directory)")
	}
	if !filepath.IsAbs(cwd) {
		return fmt.Errorf("cwd must be an absolute path; got %q", cwd)
	}
	if info, err := os.Stat(cwd); err != nil {
		return fmt.Errorf("cwd %q is not accessible: %w", cwd, err)
	} else if !info.IsDir() {
		return fmt.Errorf("cwd %q is not a directory", cwd)
	}

	// Resolve the start cwd through symlinks; the resolved value becomes the
	// session's OWN workspace root, which each later Send re-resolves against.
	resolvedCwd, err := containedCwd(cwd, "")
	if err != nil {
		return err
	}

	// Idempotent redelivery first: if the session is already registered, re-ack
	// without re-probing. A transient `opencode --version` failure (cache
	// expiry, upgrade, PATH blip) must not turn a usable local session into a
	// cloud-side error and desync Pub/Sub retry state from the manager.
	m.mu.Lock()
	if existing, exists := m.sessions[id]; exists {
		err := ackExistingOpenCodeSession(existing, id, publishFn, onStarted)
		m.mu.Unlock()
		return err
	}
	m.mu.Unlock()

	if err := probeOpenCodeNativeCapability(); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	// Re-check after probe: a concurrent Start for the same id may have won.
	if existing, exists := m.sessions[id]; exists {
		return ackExistingOpenCodeSession(existing, id, publishFn, onStarted)
	}

	session := &OpenCodeNativeSession{
		ID:            id,
		Cwd:           cwd,
		WorkspaceRoot: resolvedCwd,
		WorkspaceID:   workspaceID,
		UID:           uid,
		StartedAt:     time.Now(),
		status:        "idle",
		publishFn:     publishFn,
		// Seeded in the literal, before registration, so a Send racing the tail
		// of Start cannot observe a startable session not yet told which
		// conversation it continues (that window silently starts fresh).
		NativeSessionID: resumeSessionID,
		LaunchArgs:      openCodeNativeLaunchArgs(startArgs),
	}
	// The session's directory joins the feature-folder fence before the
	// session exists (worktree_busy.go): its turns run there, one process at
	// a time, and between them nothing else would say so.
	if err := registerLiveWorkDir(id, resolvedCwd); err != nil {
		return err
	}
	m.sessions[id] = session
	// The session lives here between its per-turn processes; the ledger keeps
	// it so a restart can report it gone (session_ledger.go).
	openLedgerLogicalSession(id)

	fmt.Printf("%s[opencode-native] Session %s registered (cwd=%s launch=%v)%s\n",
		colorCyan, id, cwd, session.LaunchArgs, colorReset)

	if onStarted != nil {
		onStarted()
	}
	return nil
}

// ackExistingOpenCodeSession refreshes the publisher binding and re-acks
// started for an already-registered logical session. Caller must hold m.mu.
func ackExistingOpenCodeSession(existing *OpenCodeNativeSession, id string, publishFn PublishFunc, onStarted func()) error {
	// Pub/Sub redelivery / terminal-service retry of the same start must re-ack
	// started without ending the still-usable local session. Emitting
	// opencode_native_ended here would release the cloud reservation while the
	// manager still holds the session, breaking later Sends.
	existing.mu.Lock()
	if existing.status == "ended" || existing.endDrainUnconfirmed {
		existing.mu.Unlock()
		return fmt.Errorf("opencode native session %s is ending; retained tombstone cannot acknowledge start", id)
	}
	if publishFn != nil {
		existing.publishFn = publishFn
	}
	existing.mu.Unlock()
	fmt.Printf("%s[opencode-native] Session %s already registered — idempotent start ack%s\n",
		colorCyan, id, colorReset)
	if onStarted != nil {
		onStarted()
	}
	return nil
}

// Send runs one user turn: spawn `opencode run --format json` (with `--session`
// when a native id is known and the binary is new enough), stream each stdout
// JSON event back as its own opencode_native_message frame, capture the native
// session id, and append to the bounded transcript. The logical session stays
// open (idle) after a turn so the user can follow up or retry.
//
// Replay recovery runs only when native resume was active AND the CLI reports a
// recognized missing/stale session — never on generic non-zero exits (auth,
// timeout, tool failures), which would burn a second model call and silently
// start a new conversation.
func (m *OpenCodeNativeManager) Send(id, text string, publishFn PublishFunc, turnTimeout time.Duration) error {
	return m.SendTurn(id, text, publishFn, turnTimeout, nil)
}

// SendTurn is Send that also calls onAccepted (when non-nil) once this
// call OWNS the turn — the session moved idle→running for it, after every
// refusal (not found, ended, a turn already in flight, oversize prompt).
// A relayed voice turn records `accepted` in the durable turn inbox there
// (relay_turn_inbox.go): Send blocks for the whole turn, so acceptance
// after it returned would make a crash mid-turn look like a turn that
// never started, and the redelivery would run it a second time.
func (m *OpenCodeNativeManager) SendTurn(id, text string, publishFn PublishFunc, turnTimeout time.Duration, onAccepted func() error) error {
	if publishFn == nil {
		return fmt.Errorf("publishFn is required")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("input is empty")
	}
	if turnTimeout <= 0 {
		turnTimeout = openCodeNativeDefaultTurnTimeout
	}

	session := m.Get(id)
	if session == nil {
		return fmt.Errorf("opencode native session %s not found", id)
	}
	if session.Status() == "ended" {
		return fmt.Errorf("opencode native session %s has ended", id)
	}

	// One active turn per logical conversation. A second Send arriving while a
	// child is still running must NOT spawn a second `opencode` against the same
	// session id — OpenCode would interleave two turns into one transcript.
	if !session.turnMu.TryLock() {
		return fmt.Errorf("opencode native session %s already has a turn in flight", id)
	}
	defer session.turnMu.Unlock()

	if session.Status() == "ended" {
		return fmt.Errorf("opencode native session %s has ended", id)
	}

	// Keep the GC publisher current (Send always has a live Pub/Sub binding).
	session.mu.Lock()
	session.publishFn = publishFn
	session.mu.Unlock()

	// Fail closed with a published error frame so the chat UI cannot stay stuck
	// in "running" after the HTTP send already returned 200.
	if len(text) > openCodeNativeMaxPromptBytes {
		return m.publishTurnError(session, publishFn,
			fmt.Sprintf("prompt exceeds maximum size of %d bytes", openCodeNativeMaxPromptBytes))
	}

	// Conditional idle→running under the session mutex: if End won the race
	// after the check above, do not revive the ended session.
	if !session.beginTurn() {
		return fmt.Errorf("opencode native session %s has ended", id)
	}
	defer func() {
		// Noted before the session reads idle: a watcher that sees the turn
		// over always sees when it ended.
		session.ownIO.note()
		if session.Status() != "ended" {
			session.setStatus("idle")
		}
		session.clearActiveProcess()
	}()
	// Recorded before anything is spawned. A failure to record it refuses
	// the turn; the deferred reset puts the session back to idle.
	if onAccepted != nil {
		if err := onAccepted(); err != nil {
			return err
		}
	}

	executable := resolveOpenCodeExecutable()

	// Version gate: a binary below the resume floor never receives `--session`.
	// Its follow-ups go straight to bounded replay, which keeps context rather
	// than silently starting a stateless conversation on a CLI whose resume is
	// known-unreliable headlessly.
	resumeSupported := openCodeSupportsNativeResume()
	nativeID := session.NativeSessionID
	if !resumeSupported {
		nativeID = ""
		session.NativeSessionID = ""
	}
	useNativeResume := nativeID != ""
	usedReplay := false

	fmt.Printf("%s[opencode-native] Turn on %s (resume=%v)%s\n",
		colorCyan, id, useNativeResume, colorReset)

	// Re-resolve the cwd for this turn: symlink-free and workspace-contained.
	// Resolving per turn just before launch closes the start→send symlink-swap
	// TOCTOU that Start's earlier check cannot (no process launches until now).
	runDir, cwdErr := containedCwd(session.Cwd, session.WorkspaceRoot)
	if cwdErr != nil {
		return m.publishTurnError(session, publishFn,
			fmt.Sprintf("cwd containment revalidation failed: %v", cwdErr))
	}

	// No usable native id but prior turns exist (never captured, lost across a
	// device restart, or the binary predates resume): replay the bounded
	// transcript so the follow-up keeps context. A first turn (empty transcript)
	// still sends the bare prompt.
	promptToSend, replayForContinuity := openCodeTurnPrompt(nativeID, session.Transcript, text)
	if replayForContinuity {
		usedReplay = true
	}

	// Snapshot the storage dir so a session id created by THIS run can be told
	// apart from one a concurrent local TUI created — see captureOpenCodeNativeID.
	beforeIDs := listOpenCodeSessionIDs(runDir)

	result := m.runOneShot(session, runDir, executable, promptToSend, nativeID, turnTimeout,
		"opencode-native:"+id, publishFn)
	if result.err != nil {
		return m.publishTurnError(session, publishFn, result.err.Error())
	}
	m.publishStderrIfAny(session, publishFn, result.stderr)
	if result.frameOverflow {
		// Requirements: an oversize/garbage frame must surface a fatal error
		// rather than be silently dropped as if the turn had completed.
		return m.publishTurnError(session, publishFn,
			"OpenCode emitted an event larger than the maximum frame size")
	}

	if session.Status() == "ended" {
		// Cancelled mid-turn — do not promote late output to a completion.
		return fmt.Errorf("session ended during turn")
	}
	if result.timedOut {
		return m.publishTurnError(session, publishFn, "OpenCode turn timed out")
	}

	// Exact-id resume failed: either the CLI reported a recognized missing/stale
	// session, or it REFUSED `--session` during option parsing (a build that
	// does not know the flag). Both are repaired the same way — clear the
	// unusable native id, rebuild the prompt with buildOpenCodeReplayPrompt and
	// run the no-session rung — rather than by a bare retry, which would
	// silently start a fresh conversation. Require a non-zero exit so ordinary
	// assistant text mentioning "session not found" cannot trigger a costly
	// false-positive replay. At most ONE replay per turn.
	if useNativeResume && result.exitCode != 0 &&
		(looksLikeMissingOpenCodeSession(result.rawStdout, result.stderr) ||
			openCodeRejectedSessionFlag(result.rawStdout, result.stderr)) {
		fmt.Printf("%s[opencode-native] Native resume failed for %s — replaying bounded transcript%s\n",
			colorYellow, id, colorReset)
		session.NativeSessionID = ""
		replayPrompt := buildOpenCodeReplayPrompt(session.Transcript, text)
		beforeIDs = listOpenCodeSessionIDs(runDir)

		result2 := m.runOneShot(session, runDir, executable, replayPrompt, "", turnTimeout,
			"opencode-native:"+id+":replay", publishFn)
		if result2.err != nil {
			return m.publishTurnError(session, publishFn, fmt.Sprintf("replay failed: %v", result2.err))
		}
		m.publishStderrIfAny(session, publishFn, result2.stderr)
		if session.Status() == "ended" {
			return fmt.Errorf("session ended during turn")
		}
		if result2.timedOut {
			return m.publishTurnError(session, publishFn, "OpenCode replay recovery timed out")
		}
		if result2.frameOverflow {
			return m.publishTurnError(session, publishFn,
				"OpenCode replay emitted an event larger than the maximum frame size")
		}
		result = result2
		usedReplay = true
		// A non-zero exit after replay falls through to the unified gate below.
	}

	// After missing-session replay is handled, remaining non-zero exits (auth,
	// quota, invalid flags, tool failures) surface as turn errors even when
	// stdout carried diagnostic text — never claim success or append the
	// diagnostics to the transcript as an assistant turn.
	if result.exitCode != 0 {
		if result.authRefused {
			// No key for the model's provider: say so, and end the error with
			// the sanitized record the cloud reads the provider from
			// (opencode_auth_refusal.go) — never OpenCode's own message.
			return m.publishTurnError(session, publishFn, openCodeAuthRefusalTurnError(result.authProviderID))
		}
		detail := strings.TrimSpace(result.text)
		if detail == "" {
			detail = strings.TrimSpace(result.stderr)
		}
		if detail != "" {
			if len(detail) > 400 {
				detail = detail[:400] + "…"
			}
			return m.publishTurnError(session, publishFn,
				fmt.Sprintf("OpenCode exited with code %d: %s", result.exitCode, detail))
		}
		return m.publishTurnError(session, publishFn,
			fmt.Sprintf("OpenCode exited with code %d and produced no response", result.exitCode))
	}
	if strings.TrimSpace(result.text) == "" {
		return m.publishTurnError(session, publishFn,
			"OpenCode produced no response (empty completion is not treated as success)")
	}

	// Adopt the native session id only after the turn is known to have
	// succeeded. A run that creates a session and then exits non-zero is
	// rejected above without appending to the transcript, so capturing its id
	// earlier would resume a conversation containing a failed/hidden turn the
	// UI and replay never saw.
	if resumeSupported && session.NativeSessionID == "" {
		if captured := firstNonEmpty(result.sessionID, captureOpenCodeNativeID(runDir, beforeIDs)); captured != "" {
			session.NativeSessionID = captured
		} else {
			fmt.Printf("%s[opencode-native] Warning: could not capture native session ID for %s%s\n",
				colorYellow, id, colorReset)
		}
	}

	// Terminal completion frame. Individual deltas were already streamed as
	// their own opencode_native_message frames during runOneShot; this frame
	// carries the coalesced assistant text so a client that missed a delta (or
	// reconnected mid-turn) still renders a complete turn, and the final answer
	// within it (openCodeFinalAnswer). Output is set by withOpenCodeCompletion.
	// `opencode run --format json` names no model in any event, so the model
	// this turn ran is read back from OpenCode's own record of the session.
	observedModel, observedEffort := openCodeObservedModelFn(session.NativeSessionID)
	seq := int(atomic.AddInt64(&session.seq, 1))
	msg := resultMsg{
		ID:          session.ID,
		WorkspaceID: session.WorkspaceID,
		UID:         session.UID,
		Status:      "success",
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		Type:        "opencode_native_message",
		SessionID:   session.ID,
		Seq:         seq,
		ExitCode:    result.exitCode,
		// Durable conversation id for conversation-scoped resume, published on
		// the completion frame only — after the success gate and after the
		// capture block adopted it — so the cloud never commits an id whose
		// latest turn did not land in the transcript. Empty when capture failed
		// or the binary is below the resume floor; omitempty drops it and the
		// cloud leaves any previously committed pointer intact.
		ConversationID: session.NativeSessionID,
		// The level the spawned argv carried AFTER it was spelled for the
		// installed OpenCode, not the stored request: OpenCode 2 drops a
		// level its model cannot take, and reporting it would promote a
		// pending change the run never used.
		LaunchEffort:   result.launchEffort,
		ObservedModel:  observedModel,
		ObservedEffort: observedEffort,
	}
	// Preflight marshaled size: JSON escaping can push an under-cap payload over
	// Pub/Sub's 10 MB limit, and newSessionPublishFn only LOGS publish failures.
	// Treat oversize as an explicit turn error before claiming success.
	msg, err := withOpenCodeCompletion(msg, result.text, result.finalText, usedReplay)
	if err != nil {
		return m.publishTurnError(session, publishFn, err.Error())
	}

	// Append transcript only after the completion is known to be publishable.
	session.Transcript = appendOpenCodeTranscript(session.Transcript, "user", text)
	session.Transcript = appendOpenCodeTranscript(session.Transcript, "assistant", result.text)

	publishFn(msg)

	fmt.Printf("%s[opencode-native] Turn complete on %s (chars=%d final=%d replay=%v)%s\n",
		colorGreen, id, len(result.text), len(result.finalText), usedReplay, colorReset)
	return nil
}

// openCodeObservedModelBudget bounds the read of OpenCode's store for the
// model a finished turn ran: it is display only, and never worth holding the
// turn's completion for.
const openCodeObservedModelBudget = 2 * time.Second

// openCodeObservedModelFn is openCodeObservedModel, swappable by a test.
var openCodeObservedModelFn = openCodeObservedModel

// openCodeObservedModel is the model ("<provider>/<model>") and effort
// OpenCode's own store records for the session a turn just ran in: the
// reader session discovery uses (readOpenCodeSession), read-only and bounded.
// "" for either the store does not name, for a session whose id was not
// captured, or when the store could not be read in time.
func openCodeObservedModel(nativeSessionID string) (model, effort string) {
	if !isOpenCodeSessionID(nativeSessionID) {
		return "", ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), openCodeObservedModelBudget)
	defer cancel()
	s, found, _ := readOpenCodeSession(ctx, openCodeStorageDir(), nativeSessionID)
	if !found {
		return "", ""
	}
	return s.model, s.effort
}

// openCodeCompletionFrame wraps the coalesced assistant text in the terminal
// completion envelope the frontend normalizer recognizes, with the turn's final
// answer as `finalText` (turnCompletionFrame). The replay marker is a
// structured token stripped before rendering (same contract as Antigravity's).
func openCodeCompletionFrame(text, finalText string, usedReplay bool) string {
	return turnCompletionFrame(text, finalText, usedReplay)
}

// openCodeStoredChunkMaxBytes mirrors terminal-service's MAX_CHUNK_OUTPUT_BYTES
// (500 KB, terminal.service.js): a stored chunk's output is cut there, and a
// completion frame cut there is no longer JSON.
const openCodeStoredChunkMaxBytes = 500 * 1024

// withOpenCodeCompletion sets msg's Output to the turn's completion frame and
// checks the envelope fits one Pub/Sub publish.
//
// `finalText` repeats the tail of `text`, so on a reply near the publish
// ceiling it can be the part that tips the envelope over. Such a reply goes
// out without it — a reader then takes `text`, exactly as from a device that
// never sent one — rather than failing a turn that fits on its own. Only a
// frame too big even without it is an error.
func withOpenCodeCompletion(msg resultMsg, text, finalText string, usedReplay bool) (resultMsg, error) {
	// A reply with no tool call IS its final answer: repeating it would only
	// double the frame (readers take text when finalText is absent).
	if finalText == text {
		finalText = ""
	}
	msg.Output = openCodeCompletionFrame(text, finalText, usedReplay)
	// The first ceiling a reader meets is terminal-service's stored-chunk cut
	// (openCodeStoredChunkMaxBytes), not the publish limit: a frame cut there
	// is no longer JSON, and the turn would never complete for its readers. A
	// finalText that pushes the frame past it is dropped, as is one past the
	// publish limit.
	if len(msg.Output) <= openCodeStoredChunkMaxBytes && openCodeNativeEnvelopePublishable(msg) == nil {
		return msg, nil
	}
	if finalText == "" {
		if err := openCodeNativeEnvelopePublishable(msg); err != nil {
			return resultMsg{}, err
		}
		return msg, nil
	}
	msg.Output = openCodeCompletionFrame(text, "", usedReplay)
	if err := openCodeNativeEnvelopePublishable(msg); err != nil {
		return resultMsg{}, err
	}
	return msg, nil
}

/* --------------------------------------------------------------------------
   One-shot turn execution
   -------------------------------------------------------------------------- */

// openCodeRunResult is one `opencode run` invocation's outcome. `text` is the
// assistant content coalesced from the streamed JSON events; `finalText` is
// the final answer within it (openCodeFinalAnswer); `sessionID` is the native
// id if any event carried one. `authRefused` reports OpenCode's
// ProviderAuthError record in the stream, and `authProviderID` the provider it
// named ("" when none usable) — see opencode_auth_refusal.go.
type openCodeRunResult struct {
	text           string
	finalText      string
	rawStdout      string
	stderr         string
	sessionID      string
	exitCode       int
	timedOut       bool
	frameOverflow  bool
	authRefused    bool
	authProviderID string
	// launchEffort is the effort level the spawned argv really carried, after
	// it was spelled for the installed OpenCode (openCodeSpelledEffort); ""
	// when the spelling dropped the requested level or none was requested.
	launchEffort string
	err          error
}

// killOpenCodeProcessTree force-kills the `opencode` process and its tool
// descendants so children that inherited the stdout/stderr pipes die too
// (otherwise they keep the pipes open and block the drain past the timeout). On
// unix it kills the whole process group (the child is the Setsid group leader);
// on Windows killProcessGroup is a no-op, so KillProcessTree uses taskkill /F /T
// to reap the tree. The tree kill runs BEFORE Process.Kill() because severing
// the parent first lets Windows re-parent the tool children out of reach.
func killOpenCodeProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	_ = KillProcessTree(pid)
	_ = cmd.Process.Kill()
	_ = killProcessGroup(pid)
}

// runOneShot spawns one `opencode run --format json` process, streams stdout
// line-by-line publishing each JSON event as its own frame, drains stderr
// concurrently (required to avoid pipe deadlock), and waits for exit.
func (m *OpenCodeNativeManager) runOneShot(
	session *OpenCodeNativeSession,
	runDir, executable, prompt, nativeID string,
	turnTimeout time.Duration,
	registryLabel string,
	publishFn PublishFunc,
) openCodeRunResult {
	// The prompt is delivered on stdin from an owner-only temp file rather than
	// argv: it never appears in a process listing, is not subject to the
	// Windows CreateProcess argv ceiling, and — unlike an in-process pipe writer
	// — cannot deadlock if the child is slow to drain stdin.
	promptPath, promptFile, promptErr := writeOpenCodePromptFile(prompt)
	if promptErr != nil {
		return openCodeRunResult{err: fmt.Errorf("could not stage the OpenCode prompt: %w", promptErr)}
	}
	// Cleanup on EVERY path (success, error, timeout, kill).
	defer func() {
		_ = promptFile.Close()
		_ = os.Remove(promptPath)
	}()

	// One launcher for every OpenCode spawn (opencode_argv.go): a native binary
	// directly, a Windows `.cmd` / `.bat` npm shim through cmd.exe. A direct
	// spawn of a shim fails in CreateProcess, which is why an npm-installed
	// OpenCode could not start a turn at all on Windows. The START's model and
	// effort ride on every turn, whichever conversation it runs in, with the
	// effort spelled the way the installed OpenCode reads it (opencode_variant.go:
	// OpenCode 2 has no `--variant`).
	args, effortNote := openCodeArgsForInstalled(executable, runDir,
		buildOpenCodeNativeTurnArgs(nativeID, session.LaunchArgs))
	if effortNote != "" {
		fmt.Printf("%s[opencode-native] Session %s: %s%s\n", colorYellow, session.ID, effortNote, colorReset)
	}
	launchEffort := openCodeSpelledEffort(args)
	cmd, launchErr := newOpenCodeCmd(context.Background(), openCodeLaunch{
		Path:       executable,
		Args:       args,
		Env:        sanitizeOpenCodeEnv(os.Environ()),
		Dir:        runDir,
		PromptFile: promptPath,
		Stdin:      promptFile,
	})
	if launchErr != nil {
		return openCodeRunResult{err: fmt.Errorf("could not launch opencode: %w", launchErr)}
	}
	// Setsid on unix (hides the console window on Windows) so the child becomes
	// its own process-group leader. A tool `opencode` spawns can outlive it and
	// keep the stdout/stderr pipes open past the timeout; because the unix
	// orphan scanner is a no-op, cancel/timeout must reap the whole group.
	detachControllingTTY(cmd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return openCodeRunResult{err: fmt.Errorf("stdout pipe: %w", err)}
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return openCodeRunResult{err: fmt.Errorf("stderr pipe: %w", err)}
	}

	// Avoid spawning when End already won the race during turn setup.
	if session.Status() == "ended" {
		return openCodeRunResult{err: fmt.Errorf("session ended during turn")}
	}

	// The turn's spend is owed from the spawn (cliagent_usage_opencode_freshness.go):
	// its step_finish frames are captured while streaming and committed once
	// the child is reaped, or an export is owed for a turn that reported none.
	usageRun := armOpenCodeUsageRunForExecutable(executable, runDir)
	// A resumed turn's session is known before any frame: record it on the
	// armed debt now, so a crash before the stream names it stays payable.
	if isValidOpenCodeSessionID(nativeID) {
		usageRun.persistSessionIDAsync(nativeID)
	}

	// opencode already leads its own group (Setsid above). Recorded in the
	// spawn ledger for this turn only (session_ledger.go).
	if err := beginSessionSpawn(session.ID, cmd, cmd.Dir); err != nil {
		// The feature-folder fence refused the turn: nothing ran.
		abortSessionSpawn(session.ID)
		disarmOpenCodeUsageRun(usageRun)
		return openCodeRunResult{err: err}
	}
	if err := cmd.Start(); err != nil {
		abortSessionSpawn(session.ID)
		disarmOpenCodeUsageRun(usageRun)
		return openCodeRunResult{
			err: fmt.Errorf("failed to start opencode (is OpenCode installed?): %w", err),
		}
	}
	trackSessionProcess(session.ID, cmd)
	defer untrackSessionProcess(session.ID, cmd.Process.Pid)
	if cmd.Process != nil {
		globalProcessRegistry.Register(cmd.Process.Pid, registryLabel)
		defer globalProcessRegistry.Deregister(cmd.Process.Pid)
	}

	var timedOutFlag atomic.Bool
	timer := time.AfterFunc(turnTimeout, func() {
		timedOutFlag.Store(true)
		_ = interruptProcess(cmd)
		time.AfterFunc(openCodeNativeGracefulKillWait, func() {
			killOpenCodeProcessTree(cmd)
		})
	})
	// setActiveProcess kills immediately if End already marked the session
	// ended before cancel was stored (including the cmd.Start window).
	session.setActiveProcess(cmd, func() {
		timer.Stop()
		_ = interruptProcess(cmd)
		killOpenCodeProcessTree(cmd)
	})
	defer func() {
		timer.Stop()
		session.clearActiveProcess()
	}()

	// Drain both pipes concurrently — sequential reads deadlock when the child
	// fills the unread pipe buffer (Go exec docs).
	var (
		stream    openCodeStreamState
		stderrBuf *limitedBuffer
		wg        sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		stream = m.streamOpenCodeEvents(session, stdout, publishFn, usageRun)
	}()
	go func() {
		defer wg.Done()
		stderrBuf = captureLimited(stderr, openCodeNativeMaxStderr)
	}()
	wg.Wait()

	waitErr := cmd.Wait()
	// Settled once the child is reaped, whatever its exit: a failed turn still
	// spent what its steps reported. A resumed turn's id stands in when no
	// frame named one.
	settleOpenCodeUsageRun(usageRun, firstNonEmpty(stream.sessionID, nativeID))
	exitCode := 0
	if waitErr != nil {
		if ee, ok := waitErr.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			return openCodeRunResult{
				timedOut: timedOutFlag.Load(),
				err:      fmt.Errorf("opencode process error: %w", waitErr),
			}
		}
	}

	errOut := ""
	if stderrBuf != nil {
		errOut = strings.TrimSpace(stderrBuf.b.String())
	}
	return openCodeRunResult{
		text:           strings.TrimSpace(stream.text.String()),
		finalText:      strings.TrimSpace(stream.answer.text()),
		rawStdout:      strings.TrimSpace(stream.raw.String()),
		stderr:         errOut,
		sessionID:      stream.sessionID,
		exitCode:       exitCode,
		timedOut:       timedOutFlag.Load(),
		frameOverflow:  stream.overflow,
		authRefused:    stream.authRefused,
		authProviderID: stream.authProviderID,
		launchEffort:   launchEffort,
	}
}

// openCodeStreamState accumulates what the stdout scan learned about a turn.
type openCodeStreamState struct {
	text strings.Builder
	// answer splits the same text at the run's tool calls, to tell the final
	// answer from the narration before each tool call.
	answer openCodeFinalAnswer
	// raw is a bounded verbatim copy of stdout. `opencode` reports a stale
	// `--session` id as a PLAIN line ("Error: Session not found"), not as a
	// JSON event, so the parsed text is empty on exactly the run that needs
	// replay recovery. Detection reads this; the transcript never does.
	raw       strings.Builder
	sessionID string
	overflow  bool
	// authRefused: a line was OpenCode's ProviderAuthError record, naming
	// authProviderID ("" when it named none usable). The first one stands.
	authRefused    bool
	authProviderID string
	// bytes counts raw stdout consumed so a pathological run cannot buffer
	// unbounded assistant text into memory.
	bytes int
}

// streamOpenCodeEvents scans `opencode run --format json` stdout line by line,
// publishes each JSON event verbatim as its own opencode_native_message frame,
// and accumulates the assistant text plus any native session id it carries.
//
// Non-JSON lines are forwarded too (a build that prefixes a banner should not
// black-hole the turn) but contribute no assistant text — the completion frame
// would otherwise mix log noise into the conversation transcript.
func (m *OpenCodeNativeManager) streamOpenCodeEvents(
	session *OpenCodeNativeSession,
	r interface{ Read([]byte) (int, error) },
	publishFn PublishFunc,
	usage *openCodeUsageRun,
) openCodeStreamState {
	var state openCodeStreamState
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), openCodeNativeMaxFrameBytes)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if state.overflow {
			// Past the cap the turn is already failed, but its usage is still
			// owed: later step-finish frames (the final model step among them)
			// would otherwise go uncounted while an earlier one settles the run
			// as paid, leaving the export nothing to reconcile. Nothing else is
			// kept or published.
			captureOpenCodeUsageLine(usage, line)
			continue
		}
		state.bytes += len(line)
		if state.bytes > openCodeNativeMaxStdout {
			// The line that crosses the cap is still usage like any after it.
			state.overflow = true
			captureOpenCodeUsageLine(usage, line)
			continue
		}
		if state.raw.Len() < openCodeNativeMaxRawStdout {
			state.raw.WriteString(line)
			state.raw.WriteString("\n")
		}
		if text, sid, ok := parseOpenCodeEventLine(line); ok {
			if text != "" {
				state.text.WriteString(text)
				state.answer.addText(text)
			}
			if sid != "" && state.sessionID == "" {
				state.sessionID = sid
			}
		}
		if !state.authRefused {
			// Read here, reported by SendTurn only if the turn then exits
			// non-zero (openCodeAuthRefusalTurnError).
			state.authProviderID, state.authRefused = openCodeProviderAuthRefusal(line)
		}
		if isOpenCodeToolBoundary(line) {
			state.answer.toolCall()
		}
		// Memory only: the run commits once the child is reaped.
		captureOpenCodeUsageLine(usage, line)
		m.publishEventFrame(session, publishFn, line)
	}
	if err := scanner.Err(); err != nil {
		// bufio.ErrTooLong (a single event beyond the frame cap) and any read
		// error both mean the turn's output cannot be trusted as complete. Fail
		// closed — the caller turns this into a fatal opencode_native_error
		// plus a terminal ended frame rather than a silent drop.
		state.overflow = true
	}
	// Drain anything left so the child never blocks on a full pipe (which would
	// deadlock cmd.Wait) after we stopped scanning. The drain still reads usage,
	// for the same reason the over-cap scan above does.
	if state.overflow {
		drainOpenCodeUsage(r, usage)
	}
	return state
}

// drainOpenCodeUsage reads r to the end, folding any step-finish usage into
// usage and discarding everything else. A line past the frame cap is skipped
// rather than ending the scan: a scanner that hit bufio.ErrTooLong buffered
// only that line's prefix, so a fresh one resumes inside it and loses nothing
// after it.
func drainOpenCodeUsage(r interface{ Read([]byte) (int, error) }, usage *openCodeUsageRun) {
	if usage == nil {
		_, _ = drainRemaining(r)
		return
	}
	for {
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 0, 64*1024), openCodeNativeMaxFrameBytes)
		for scanner.Scan() {
			captureOpenCodeUsageLine(usage, scanner.Text())
		}
		if !errors.Is(scanner.Err(), bufio.ErrTooLong) {
			_, _ = drainRemaining(r)
			return
		}
	}
}

// publishEventFrame emits one streamed OpenCode JSON event. Oversize envelopes
// are dropped with a warning rather than crashing the turn: the coalesced
// completion frame published at the end of Send still carries the full text,
// and that one IS size-checked before success is claimed.
func (m *OpenCodeNativeManager) publishEventFrame(session *OpenCodeNativeSession, publishFn PublishFunc, line string) {
	if publishFn == nil {
		return
	}
	seq := int(atomic.AddInt64(&session.seq, 1))
	msg := resultMsg{
		ID:          session.ID,
		WorkspaceID: session.WorkspaceID,
		UID:         session.UID,
		Output:      redactAgentSecrets(line),
		Status:      "success",
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		Type:        "opencode_native_message",
		SessionID:   session.ID,
		Seq:         seq,
	}
	if err := openCodeNativeEnvelopePublishable(msg); err != nil {
		fmt.Printf("%s[opencode-native] Dropping oversize stream frame on %s: %v%s\n",
			colorYellow, session.ID, err, colorReset)
		return
	}
	publishFn(msg)
}

func drainRemaining(r interface{ Read([]byte) (int, error) }) (int, error) {
	buf := make([]byte, 32*1024)
	total := 0
	for {
		n, err := r.Read(buf)
		total += n
		if err != nil {
			return total, err
		}
	}
}

/* --------------------------------------------------------------------------
   Event parsing
   -------------------------------------------------------------------------- */

// openCodeEvent is the subset of `opencode run --format json` event fields this
// driver reads. The shape is deliberately permissive: OpenCode's event schema
// is upstream-owned and CI has no real binary, so an unrecognized event must
// degrade to "forward it, contribute no text" rather than fail the turn.
type openCodeEvent struct {
	Type string `json:"type"`
	// Text delta variants seen across `--format json` releases.
	Text  string `json:"text"`
	Delta string `json:"delta"`
	Part  struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"part"`
	Message struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"message"`
	// Session id variants.
	SessionID string `json:"sessionID"`
	SessionId string `json:"sessionId"`
	Session   struct {
		ID string `json:"id"`
	} `json:"session"`
	Info struct {
		ID        string `json:"id"`
		SessionID string `json:"sessionID"`
	} `json:"info"`
}

// parseOpenCodeEventLine extracts assistant text and any native session id from
// one JSON event line. Returns ok=false for a line that is not a JSON object,
// so a stray banner is forwarded to the UI but never treated as model output.
//
// Only ASSISTANT text is accumulated. Tool-activity and lifecycle events are
// still published (the UI renders them), but folding their payloads into the
// completion text would put tool output into the conversation transcript, which
// then gets replayed back to the model as if the assistant had said it.
func parseOpenCodeEventLine(line string) (text, sessionID string, ok bool) {
	if !strings.HasPrefix(line, "{") {
		return "", "", false
	}
	var ev openCodeEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return "", "", false
	}

	sessionID = firstNonEmpty(ev.SessionID, ev.SessionId, ev.Session.ID, ev.Info.SessionID, ev.Info.ID)

	switch {
	case isOpenCodeTextEventType(ev.Type):
		text = firstNonEmptyRaw(ev.Text, ev.Delta, ev.Part.Text)
	case ev.Part.Type == "text":
		text = ev.Part.Text
	case ev.Message.Role == "assistant":
		text = ev.Message.Content
	}
	return text, sessionID, true
}

// isOpenCodeTextEventType reports whether an event type carries assistant text.
// Matched by suffix/substring rather than an exact allowlist because the
// `--format json` type names have shifted across releases (`text`,
// `message.part.updated`, `part.updated`, `text-delta`, …) and an exact list
// would silently produce empty completions on the next rename.
func isOpenCodeTextEventType(t string) bool {
	t = strings.ToLower(strings.TrimSpace(t))
	if t == "" {
		return false
	}
	// Tool and lifecycle events must never match: their payloads are not the
	// assistant speaking.
	if strings.Contains(t, "tool") || strings.Contains(t, "error") {
		return false
	}
	return t == "text" ||
		strings.HasSuffix(t, "text") ||
		strings.Contains(t, "text-delta") ||
		strings.Contains(t, "text_delta")
}

// isOpenCodeToolBoundary reports whether one `--format json` event marks a
// tool call in the turn:
//
//   - a tool event: `tool_use` (the run formatter's spelling, emitted when a
//     tool part finishes), or any event type naming a tool, or a part whose
//     type is `tool`;
//   - a step that finished in tool calls: a `*finish` event (`step_finish`,
//     `step-finish`) whose finish reason names them (`tool-calls`), read the
//     way isOpenCodeTerminalEventType reads it. This also covers a tool part
//     that never reported finishing (an errored one).
//
// Decoded leniently (openCodeSmokeFrame): a field typed differently in some
// release must not hide a boundary.
func isOpenCodeToolBoundary(line string) bool {
	if !strings.HasPrefix(line, "{") {
		return false
	}
	frame, ok := parseOpenCodeSmokeFrame(line)
	if !ok {
		return false
	}
	eventType := strings.ToLower(strings.TrimSpace(frame.Type))
	if strings.Contains(eventType, "tool") {
		return true
	}
	var part struct {
		Type string `json:"type"`
	}
	if len(frame.Part) > 0 && json.Unmarshal(frame.Part, &part) == nil && strings.EqualFold(part.Type, "tool") {
		return true
	}
	return strings.HasSuffix(eventType, "finish") && strings.Contains(strings.ToLower(frame.finishReason()), "tool")
}

// openCodeFinalAnswer finds the turn's final answer in its assistant text.
//
// A multi-step `opencode run` narrates before each tool call ("I'll check the
// file.", "Let me run the tests…") and answers after the last one. The
// completion's `text` joins every text part of every step — the web view and
// the transcript keep that — but a reader that wants the reply (voice speaks
// only its head) gets narration first. The final answer is the text after the
// run's LAST tool call; for a run with no tool call, all of it. A run that
// ended on a tool call has no text after it, and its answer is then the
// newest stretch between tool calls that had any — so it is never empty
// while the turn's text is not.
type openCodeFinalAnswer struct {
	// segment is the text since the last tool call.
	segment strings.Builder
	// last is the newest stretch between tool calls that had any text.
	last string
}

func (a *openCodeFinalAnswer) addText(text string) {
	a.segment.WriteString(text)
}

// toolCall closes the current stretch at a tool boundary.
func (a *openCodeFinalAnswer) toolCall() {
	if segment := a.segment.String(); strings.TrimSpace(segment) != "" {
		a.last = segment
	}
	a.segment.Reset()
}

// text is the final answer as the turn stands.
func (a *openCodeFinalAnswer) text() string {
	if segment := a.segment.String(); strings.TrimSpace(segment) != "" {
		return segment
	}
	return a.last
}

// firstNonEmptyRaw is firstNonEmpty without the TrimSpace: a text DELTA may be
// a single meaningful space or newline, and trimming it would silently glue
// words together in the coalesced completion.
func firstNonEmptyRaw(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func looksLikeMissingOpenCodeSession(stdout, stderr string) bool {
	combined := strings.ToLower(stdout + "\n" + stderr)
	needles := []string{
		"session not found",
		"unknown session",
		"no such session",
		"invalid session",
		"could not resume",
		"failed to resume",
	}
	for _, n := range needles {
		if strings.Contains(combined, n) {
			return true
		}
	}
	return false
}

/* --------------------------------------------------------------------------
   Frames / lifecycle
   -------------------------------------------------------------------------- */

func (m *OpenCodeNativeManager) publishStderrIfAny(session *OpenCodeNativeSession, publishFn PublishFunc, errText string) {
	if errText == "" || publishFn == nil {
		return
	}
	seq := int(atomic.AddInt64(&session.seq, 1))
	publishFn(resultMsg{
		ID:          session.ID,
		WorkspaceID: session.WorkspaceID,
		UID:         session.UID,
		Output:      redactAgentSecrets(errText),
		// "success" matches the documented resultMsg status enum and every
		// sibling *_stderr frame — a diagnostic stderr line is a valid
		// (non-error) frame, and consumers switching on the known status values
		// would drop an "info".
		Status:    "success",
		Ts:        time.Now().UnixMilli(),
		Version:   Version,
		Type:      "opencode_native_stderr",
		SessionID: session.ID,
		Seq:       seq,
	})
}

func (m *OpenCodeNativeManager) publishTurnError(session *OpenCodeNativeSession, publishFn PublishFunc, msg string) error {
	if publishFn != nil {
		seq := int(atomic.AddInt64(&session.seq, 1))
		publishFn(resultMsg{
			ID:          session.ID,
			WorkspaceID: session.WorkspaceID,
			UID:         session.UID,
			Output:      redactAgentSecrets(msg),
			Status:      "error",
			Ts:          time.Now().UnixMilli(),
			Version:     Version,
			Type:        "opencode_native_error",
			BootID:      agentBootID,
			SessionID:   session.ID,
			Seq:         seq,
		})
	}
	return fmt.Errorf("%s", msg)
}

// End terminates any in-flight turn and removes the logical session.
//
// End BETWEEN turns — no child running, the common case for a one-shot-per-turn
// kind — still tears the logical session down. There is no process exit to
// piggyback on, so a no-op here would leave the cloud reservation held.
func (m *OpenCodeNativeManager) End(id string) error {
	session := m.Get(id)
	if session == nil {
		return fmt.Errorf("opencode native session %s not found", id)
	}

	session.mu.Lock()
	if session.status == "ended" {
		session.mu.Unlock()
		// A concurrent End (retry / double-click / stale-GC race) may have set
		// "ended" but still be draining the in-flight Send on turnMu below.
		// Block on the same barrier so this duplicate End does not return —
		// letting its handler publish opencode_native_ended — before the running
		// turn has emitted its final stderr/error frames. BOUNDED — see
		// end_confirm.go for why blocking here indefinitely wedged an entire
		// device (2026-08-27).
		if !waitTurnBarrier(&session.turnMu, turnDrainConfirmTimeout) {
			return m.retainOrResolveDrainTombstone(id, session)
		}
		// A concurrent End can have removed this session and a replacement
		// Start re-taken the ID while we were on the barrier; publishing ended
		// for it would tear the replacement down (Codex P2, round 4).
		if !m.removeSessionIfSame(id, session) {
			return staleEndError("opencode native", id)
		}
		return nil
	}
	session.status = "ended"
	session.requestStop()
	cancel := session.activeCancel
	proc := session.activeProcess
	session.mu.Unlock()

	if cancel != nil {
		cancel()
	} else if proc != nil && proc.Process != nil {
		_ = interruptProcess(proc)
		time.Sleep(openCodeNativeGracefulKillWait)
		killOpenCodeProcessTree(proc)
	}

	// Wait for any in-flight Send to fully drain before returning, so the
	// terminal opencode_native_ended frame the handler publishes after End
	// returns is ordered last (no post-ended stderr on stop/cancel). Returns
	// immediately when no turn is active. BOUNDED — see end_confirm.go for
	// why blocking here indefinitely wedged an entire device (2026-08-27).
	if !waitTurnBarrier(&session.turnMu, turnDrainConfirmTimeout) {
		return m.retainOrResolveDrainTombstone(id, session)
	}

	if !m.removeSessionIfSame(id, session) {
		return staleEndError("opencode native", id)
	}
	fmt.Printf("%s[opencode-native] Session %s ended%s\n", colorYellow, id, colorReset)
	return nil
}

// retainOrResolveDrainTombstone is the shared verdict for a turn drain that
// did not confirm within its bound. The wedged turn goroutine may still act
// under this session, so the session is RETAINED as a tombstone rather than
// deregistered — an immediate removal would manufacture the "not found"
// absence answer the server frees the device on while the turn might still
// be running (Codex P1; see end_confirm.go).
//
// Resolution needs BOTH halves of "this session can no longer act":
//  1. the turn process is verifiably gone (no recorded process, or an
//     OS-level probe confirming the recorded one is absent), and
//  2. the turn barrier has actually drained.
//
// (2) is not implied by (1): the turn runner clears activeProcess and then
// keeps holding turnMu while it publishes its final frames and finishes its
// post-process bookkeeping. Resolving on process absence alone freed the ID
// for a replacement Start while that goroutine was still live, letting it
// publish and mutate conversation state under the replacement session (Codex
// P2, round 3). The barrier re-test here is non-blocking — every caller has
// already waited turnDrainConfirmTimeout on it — so this adds no delay.
//
// While either half is unmet the process is re-killed and the fence stays up
// — visibly.
func (m *OpenCodeNativeManager) retainOrResolveDrainTombstone(id string, session *OpenCodeNativeSession) error {
	session.mu.Lock()
	session.endDrainUnconfirmed = true
	proc := session.activeProcess
	session.mu.Unlock()

	if proc != nil && !probeProcessGone(proc) {
		killOpenCodeProcessTree(proc)
		fmt.Printf("%s[opencode-native] Turn drain unconfirmed for %s after %s — turn process still alive; retaining tombstone%s\n",
			colorRed, id, turnDrainConfirmTimeout, colorReset)
		// Deliberately NOT "session <id> not found" — see end_confirm.go.
		return fmt.Errorf("opencode native session %s turn drain unconfirmed after %s; session retained pending process-absence verification: %w", id, turnDrainConfirmTimeout, errEndUnconfirmed)
	}

	// Process absent (or never recorded) is only half the evidence: a turn
	// goroutine still holding turnMu can publish and mutate state under this
	// ID. Non-blocking re-test — the caller already spent the full bound here.
	if !waitTurnBarrier(&session.turnMu, 0) {
		fmt.Printf("%s[opencode-native] Turn drain unconfirmed for %s after %s — turn goroutine still holding the barrier; retaining tombstone%s\n",
			colorRed, id, turnDrainConfirmTimeout, colorReset)
		return fmt.Errorf("opencode native session %s turn drain unconfirmed after %s; session retained pending turn-drain verification: %w", id, turnDrainConfirmTimeout, errEndUnconfirmed)
	}

	if !m.removeSessionIfSame(id, session) {
		return staleEndError("opencode native", id)
	}
	return fmt.Errorf("opencode native session %s not found", id)
}

// HasSession reports whether id is registered (handleOneShotNativeCommand).
func (m *OpenCodeNativeManager) HasSession(id string) bool {
	return m.Get(id) != nil
}

// openCodeNativeEffortFlag is the effort flag openCodeNativeLaunchArgs keeps.
// On OpenCode 2 a turn re-spells it inside `--model` (opencode_variant.go);
// the stored flag keeps the platform's spelling.
const openCodeNativeEffortFlag = "--variant"

// SetLaunchEffort stages an effort change for the session's NEXT turn
// (session_effort_settings.go); see oneShotNativeManager.SetLaunchEffort.
func (m *OpenCodeNativeManager) SetLaunchEffort(id string, effortArgs []string) (string, error) {
	session := m.Get(id)
	if session == nil {
		return "", newEffortChangeError(effortChangeErrSessionNotFound, "opencode native session %s not found", id)
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	return setNextLaunchArgs(session.status, session.LaunchArgs, &session.nextLaunchArgs, effortArgs, openCodeNativeLaunchArgs, openCodeNativeEffortFlag)
}

func (m *OpenCodeNativeManager) Get(id string) *OpenCodeNativeSession {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessions[id]
}

func (m *OpenCodeNativeManager) ActiveCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.sessions)
}

func (m *OpenCodeNativeManager) CleanupStale(maxAge time.Duration) {
	ticker := time.NewTicker(openCodeNativeCleanupInterval)
	defer ticker.Stop()
	for range ticker.C {
		m.endStaleSessions(maxAge)
	}
}

// endStaleSessions ends any session idle for longer than maxAge and publishes
// opencode_native_ended so the cloud can release reservations. Like
// Antigravity — and unlike Claude/Codex/Grok, where process exit publishes
// ended — OpenCode sessions are logical, so GC must emit the frame itself using
// the publisher bound at Start/Send.
func (m *OpenCodeNativeManager) endStaleSessions(maxAge time.Duration) {
	endIdleSessions(&m.mu, m.sessions, maxAge,
		func(s *OpenCodeNativeSession) (time.Time, int) { return s.StartedAt, 0 },
		m.reapStaleSession)
}

// reapStaleSession ends one idle session and publishes its ended frame.
func (m *OpenCodeNativeManager) reapStaleSession(id string, s *OpenCodeNativeSession, idle time.Duration) {
	s.mu.Lock()
	workspaceID, uid, publishFn := s.WorkspaceID, s.UID, s.publishFn
	s.mu.Unlock()
	fmt.Printf("%s[opencode-native] Reaping stale session %s (idle for %v)%s\n", colorYellow, id, idle, colorReset)
	trackTerminalPublishStart()
	defer trackTerminalPublishEnd()
	// errEndStaleSession is withheld for the same reason the `*_end` handler
	// withholds it: the reap raced a replacement Start, so the ID now names
	// a LIVE session and this frame — keyed only by session ID — would be
	// read as its shutdown evidence (Codex P2, round 4). errEndUnconfirmed
	// is withheld because the tombstone was retained and the process may
	// still be alive; the next GC tick retries that one.
	if err := m.End(id); errors.Is(err, errEndUnconfirmed) || errors.Is(err, errEndStaleSession) {
		fmt.Printf("%s[opencode-native] Stale reap withheld ended frame for %s — %v%s\n",
			colorRed, id, err, colorReset)
		return
	}
	if publishFn == nil {
		return
	}
	publishFn(resultMsg{
		ID:          id,
		WorkspaceID: workspaceID,
		UID:         uid,
		Output:      "OpenCode native session expired (stale)",
		Status:      "success",
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		Type:        "opencode_native_ended",
		SessionID:   id,
		ExitCode:    0,
	})
}

func (m *OpenCodeNativeManager) ShutdownAll() {
	m.mu.RLock()
	ids := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	m.mu.RUnlock()
	for _, id := range ids {
		_ = m.End(id)
	}
}

func (m *OpenCodeNativeManager) removeSession(id string) {
	m.mu.Lock()
	delete(m.sessions, id)
	m.mu.Unlock()
	releaseLedgerSession(id)
}

// removeSessionIfSame removes id only while it still maps to THIS session —
// see CodexAppServerManager.removeSessionIfSame for the reused-ID race this
// prevents (Codex P2).//
// Returns whether id is free of s afterwards. FALSE means a replacement Start
// already re-took the ID while this caller was draining — the caller's End
// succeeded, but it must not let its handler publish the terminal frame,
// because that frame is keyed only by session ID and the server would read it
// as shutdown evidence for the live replacement (Codex P2, round 4).
func (m *OpenCodeNativeManager) removeSessionIfSame(id string, s *OpenCodeNativeSession) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.sessions[id]
	if !ok {
		return true
	}
	if cur != s {
		return false
	}
	delete(m.sessions, id)
	releaseLedgerSession(id)
	return true
}

// openCodeNativeEnvelopePublishable returns an error when the marshaled
// resultMsg cannot fit in a single Pub/Sub publish (or cannot marshal).
func openCodeNativeEnvelopePublishable(msg resultMsg) error {
	encoded, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("OpenCode response failed to marshal: %w", err)
	}
	if len(encoded) > openCodeNativeMaxPublishSize {
		return fmt.Errorf(
			"OpenCode response marshaled to %d bytes after JSON escaping, exceeding the %d-byte publishable limit",
			len(encoded), openCodeNativeMaxPublishSize,
		)
	}
	return nil
}

// openCodeNativeKind is OpenCode's wire identity for the shared Pub/Sub handler.
var openCodeNativeKind = nativeFrameKind{
	DisplayName: "OpenCode",
	LogTag:      "[opencode-native]",
	FramePrefix: "opencode_native",
}

/* --------------------------------------------------------------------------
   Env builder — the argv contract lives in opencode_argv.go
   -------------------------------------------------------------------------- */

// sanitizeOpenCodeEnv strips unrelated provider credentials and nested-IDE
// markers that might otherwise leak into the child or the tools it spawns.
//
// OpenCode is provider-agnostic and resolves its OWN credentials from
// ~/.local/share/opencode/auth.json, its configured provider env vars, or
// `{env:…}` / `{file:…}` substitution in opencode.json — none of which this
// list touches. What IS stripped is the set of OTHER agents' credentials, which
// OpenCode has no use for and which would be readable by whatever tool it runs
// for a remote prompt. Whole provider prefixes are denied (not just `*_API_KEY`)
// so OAuth/session tokens are covered too, and the comparison is
// case-insensitive because Windows and some shells export mixed-case names.
func sanitizeOpenCodeEnv(env []string) []string {
	return stripEnvPrefixes(env, openCodeUnrelatedStripped)
}

/* --------------------------------------------------------------------------
   Prompt file
   -------------------------------------------------------------------------- */

// cliPromptTempDir returns (creating if needed) an owner-only scratch dir under
// the AI Expedite root for a CLI's prompt files, or "" on any failure — in
// which case callers fall back to the OS temp dir via os.CreateTemp(""), which
// still works and is merely not co-located with the other scratch files.
func cliPromptTempDir(name string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	dir := filepath.Join(home, ".ai-expedite", name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	return dir
}

// writeOpenCodePromptFile stages the turn prompt in an owner-only (0600) temp
// file and returns it open for reading, positioned at byte 0, ready to be
// handed to the child as stdin. The caller MUST close and remove it on every
// path — runOneShot does so in a defer that covers success, error, timeout and
// kill.
func writeOpenCodePromptFile(prompt string) (path string, handle *os.File, err error) {
	return writeOneShotPromptFile("opencode-prompts", "opencode-prompt", prompt)
}

/* --------------------------------------------------------------------------
   Capability probe + native ID capture
   -------------------------------------------------------------------------- */

// Capability probe cache — avoids spawning `opencode --version` on every Start.
//
// The POSITIVE half is keyed on the binary itself (path, mtime, size), not on a
// wall-clock TTL: a version is a pure function of the bytes, and a binary
// replaced mid-window must never keep the previous build's resume capability and
// be handed a `--session` it does not support. The NEGATIVE half keeps a short
// time window so installing or fixing opencode recovers quickly.
var (
	openCodeCapabilityMu       sync.Mutex
	openCodeCapabilityOK       bool
	openCodeCapabilityKey      cliSmokeShapeKey
	openCodeCapabilityKeyKnown bool
	openCodeCapabilityChecked  time.Time
	openCodeCapabilityErr      error
	openCodeCapabilityResumeOK bool
)

// resolveOpenCodeExecutable returns the `opencode` binary to launch: PATH
// first, then the official installer's bin dir (which macOS launchd/GUI agents
// do not inherit), then the bare name so a PATH that appears at spawn time
// still works.
func resolveOpenCodeExecutable() string {
	if p := resolveExecutable("opencode"); p != "" {
		return p
	}
	if p := resolveOpenCodeInstallerBinary(); p != "" {
		return p
	}
	return "opencode"
}

func probeOpenCodeNativeCapability() error {
	openCodeCapabilityMu.Lock()
	defer openCodeCapabilityMu.Unlock()
	key, keyKnown := cliSmokeShapeKeyFor(resolveOpenCodeExecutable())
	if openCodeCapabilityOK && keyKnown && openCodeCapabilityKeyKnown && openCodeCapabilityKey == key {
		return nil
	}
	// Negative cache is short-lived so installing/auth-fixing opencode recovers
	// quickly.
	if !openCodeCapabilityOK && openCodeCapabilityErr != nil &&
		time.Since(openCodeCapabilityChecked) < 30*time.Second {
		return openCodeCapabilityErr
	}

	version, err := probeOpenCodeVersionUncached()
	openCodeCapabilityChecked = time.Now()
	openCodeCapabilityKey, openCodeCapabilityKeyKnown = key, keyKnown
	if err != nil {
		openCodeCapabilityOK = false
		openCodeCapabilityErr = err
		openCodeCapabilityResumeOK = false
		return err
	}
	openCodeCapabilityOK = true
	openCodeCapabilityErr = nil
	// An unparseable-but-successful version probe leaves resume OFF. Failing
	// closed on resume costs one replay prompt; failing open would pass
	// `--session` to a binary whose resume semantics are unknown.
	openCodeCapabilityResumeOK = version != "" && compareSemver(version, openCodeNativeMinVersion) >= 0
	return nil
}

// probeOpenCodeVersionUncached runs `opencode --version` and returns the parsed
// major.minor.patch triple. A binary that is absent or exits non-zero is a hard
// error (native chat cannot run); a binary that succeeds but prints something
// unparseable returns ("", nil) — usable, but resume stays disabled.
func probeOpenCodeVersionUncached() (string, error) {
	// openCodeProbeVersion is the ONE OpenCode version probe: shim-aware, and
	// cached on (path, mtime, size) — the same key gatherCLIAgents and the
	// maintenance smoke use. A plain exec.Command here answered "" for an npm
	// `opencode.cmd` shim and cached that negative under the shared key, so
	// every later probe read it back and reported the CLI as unrunnable.
	raw := openCodeProbeVersion(resolveOpenCodeExecutable())
	if raw == "" {
		return "", fmt.Errorf("OpenCode CLI not found or not runnable: install opencode (>= %s for session resume)", openCodeNativeMinVersion)
	}
	// A binary that answered but printed something unparseable is USABLE; only
	// resume stays disabled (see probeOpenCodeNativeCapability).
	return parseOpenCodeVersion(raw), nil
}

// parseOpenCodeVersion extracts a major.minor.patch triple from `opencode
// --version` output. Handles bare "0.4.2", prefixed ("opencode 0.4.2",
// "v0.4.2") and suffixed ("0.5.0-beta.1", "0.5.0+build.7") spellings. Returns
// "" when nothing parses — callers treat that as "usable but no resume" rather
// than inventing a version.
func parseOpenCodeVersion(out string) string {
	return parseCLIVersionTriple(out)
}

// openCodeSupportsNativeResume reports whether the installed binary is at or
// above the `--session` resume floor. Falls back to a fresh probe when the
// capability cache has not been populated (e.g. a Send on a session registered
// before a manager restart).
func openCodeSupportsNativeResume() bool {
	openCodeCapabilityMu.Lock()
	populated := openCodeCapabilityOK || openCodeCapabilityErr != nil
	resumeOK := openCodeCapabilityResumeOK
	openCodeCapabilityMu.Unlock()
	if populated {
		return resumeOK
	}
	if err := probeOpenCodeNativeCapability(); err != nil {
		return false
	}
	openCodeCapabilityMu.Lock()
	defer openCodeCapabilityMu.Unlock()
	return openCodeCapabilityResumeOK
}

// resetOpenCodeCapabilityCache clears the probe cache. Test-only seam.
func resetOpenCodeCapabilityCache() {
	openCodeCapabilityMu.Lock()
	openCodeCapabilityOK = false
	openCodeCapabilityErr = nil
	openCodeCapabilityChecked = time.Time{}
	openCodeCapabilityResumeOK = false
	openCodeCapabilityKey = cliSmokeShapeKey{}
	openCodeCapabilityKeyKnown = false
	openCodeCapabilityMu.Unlock()
}

// openCodeStorageDir returns the directory OpenCode persists session state
// under, honoring $OPENCODE_DATA / $XDG_DATA_HOME before the default.
func openCodeStorageDir() string {
	if d := strings.TrimSpace(os.Getenv("OPENCODE_DATA")); d != "" {
		return d
	}
	if d := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); d != "" {
		return filepath.Join(d, "opencode")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "share", "opencode")
}

// OpenCode store layouts the direct-run reader (cliagent_usage_opencode_direct.go)
// understands. OpenCode moved from one JSON file per record (storage/) to a
// single SQLite database (opencode.db); anything else is unknown and is never
// guessed at.
const (
	openCodeStoreLayoutUnknown = ""
	openCodeStoreLayoutSQLite  = "sqlite"
	openCodeStoreLayoutJSON    = "json"
	// openCodeStoreLayoutSQLiteV2 is the same opencode.db holding OpenCode 2's
	// schema family. openCodeStoreLayout() never returns it: telling the
	// families apart needs the database open, so the SQLite adapter elects one
	// per read and reports it as the read's layout, which the cursor and
	// coverage record.
	openCodeStoreLayoutSQLiteV2 = "sqlite_v2"
)

// openCodeStoreLayout detects the layout under openCodeStorageDir(), newest
// first: a migrated install can keep its old storage/ tree beside the database.
func openCodeStoreLayout() (layout, root string) {
	root = openCodeStorageDir()
	if root == "" {
		return openCodeStoreLayoutUnknown, ""
	}
	if info, err := os.Stat(filepath.Join(root, "opencode.db")); err == nil && info.Mode().IsRegular() {
		return openCodeStoreLayoutSQLite, root
	}
	if info, err := os.Stat(filepath.Join(root, "storage", "message")); err == nil && info.IsDir() {
		return openCodeStoreLayoutJSON, root
	}
	return openCodeStoreLayoutUnknown, root
}

// listOpenCodeSessionIDs snapshots the session ids currently persisted for a
// project directory. Used as a before/after window so a session id created by
// OUR run can be told apart from one the user's own TUI created concurrently.
// Returns an empty set (never nil semantics that would skip the ambiguity
// check) when storage cannot be read.
func listOpenCodeSessionIDs(projectDir string) map[string]struct{} {
	out := make(map[string]struct{})
	for _, dir := range openCodeSessionDirs(projectDir) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := strings.TrimSuffix(e.Name(), ".json")
			if name != "" && name != e.Name() {
				out[name] = struct{}{}
			}
		}
	}
	return out
}

// openCodeSessionDirs returns the candidate directories session metadata may
// live under. OpenCode has moved this path across releases and namespaces it by
// project, so several plausible roots are probed rather than one hard-coded
// layout — a wrong guess must degrade to "no capture" (→ bounded replay), not
// to adopting an unrelated id.
func openCodeSessionDirs(projectDir string) []string {
	base := openCodeStorageDir()
	if base == "" {
		return nil
	}
	dirs := []string{
		filepath.Join(base, "storage", "session"),
		filepath.Join(base, "storage", "session", "info"),
		filepath.Join(base, "session"),
	}
	if projectDir != "" {
		// Project-scoped layouts key on a slugified absolute path.
		slug := openCodeProjectSlug(projectDir)
		if slug != "" {
			dirs = append(dirs,
				filepath.Join(base, "project", slug, "storage", "session", "info"),
				filepath.Join(base, "project", slug, "storage", "session"),
			)
		}
	}
	return dirs
}

// openCodeProjectSlug renders an absolute path the way OpenCode's project
// namespacing does: separators and drive colons replaced with "-".
func openCodeProjectSlug(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	slug := strings.NewReplacer("\\", "-", "/", "-", ":", "-").Replace(dir)
	return strings.Trim(slug, "-")
}

// captureOpenCodeNativeID resolves the native session id our run just created,
// by diffing the storage dir against the pre-run snapshot.
//
// It requires the diff to name EXACTLY ONE new session. The user's own local
// OpenCode TUI (or a second AIExpedite session) can create a session during the
// capture window, and adopting the wrong id would resume — and extend — a
// conversation that is not this chat. When the capture is ambiguous the
// function fails closed to "" and the next turn uses bounded transcript replay
// instead of guessing.
func captureOpenCodeNativeID(projectDir string, beforeIDs map[string]struct{}) string {
	after := listOpenCodeSessionIDs(projectDir)
	var fresh []string
	for id := range after {
		if _, existed := beforeIDs[id]; !existed {
			fresh = append(fresh, id)
		}
	}
	if len(fresh) != 1 {
		return ""
	}
	return fresh[0]
}

/* --------------------------------------------------------------------------
   Transcript replay
   -------------------------------------------------------------------------- */

func appendOpenCodeTranscript(t []openCodeTurn, role, content string) []openCodeTurn {
	t = append(t, openCodeTurn{Role: role, Content: content, At: time.Now()})
	// Bound by message count.
	if len(t) > openCodeReplayMaxMessages {
		t = t[len(t)-openCodeReplayMaxMessages:]
	}
	// Bound by total chars (drop oldest first, keep the current turn).
	for openCodeTranscriptChars(t) > openCodeReplayMaxChars && len(t) > 2 {
		t = t[1:]
	}
	return t
}

func openCodeTranscriptChars(t []openCodeTurn) int {
	n := 0
	for _, x := range t {
		n += len(x.Content)
	}
	return n
}

// openCodeTurnPrompt decides what text a turn sends. A turn with a usable
// native session id, or a brand-new conversation with no prior history, sends
// the bare prompt. When there IS prior history but no resumable id — capture
// failed on an earlier turn, the device restarted, or the binary predates
// resume — it sends the bounded transcript replay so the follow-up keeps
// context instead of silently becoming stateless.
func openCodeTurnPrompt(nativeID string, transcript []openCodeTurn, newUserText string) (prompt string, replay bool) {
	if nativeID == "" && len(transcript) > 0 {
		return buildOpenCodeReplayPrompt(transcript, newUserText), true
	}
	return newUserText, false
}

func buildOpenCodeReplayPrompt(transcript []openCodeTurn, newUserText string) string {
	const preamble = "You are continuing an AIExpedite OpenCode Chat conversation after native session resume was unavailable. " +
		"Prior turns (oldest first) follow. Treat them as history only. " +
		"Answer ONLY the final user message.\n\n"

	formatTurn := func(role, content string) string {
		var b strings.Builder
		switch role {
		case "user":
			b.WriteString("User: ")
		case "assistant":
			b.WriteString("Assistant: ")
		default:
			b.WriteString(role + ": ")
		}
		b.WriteString(content)
		b.WriteString("\n\n")
		return b.String()
	}

	// The current turn is never truncated. Tail-slicing the whole body could
	// drop the leading bytes of "User: <new prompt>" when that turn is close to
	// the limit, silently changing the request OpenCode sees.
	final := "User: " + newUserText + "\n"
	budget := openCodeNativeMaxPromptBytes - len(preamble)
	if budget < 0 {
		budget = 0
	}
	if len(final) > budget {
		return preamble + final
	}

	// Drop oldest prior turns (whole turns only) until history + final fit.
	history := make([]string, 0, len(transcript))
	historySize := 0
	for _, turn := range transcript {
		s := formatTurn(turn.Role, turn.Content)
		history = append(history, s)
		historySize += len(s)
	}
	start := 0
	for start < len(history) && historySize+len(final) > budget {
		historySize -= len(history[start])
		start++
	}

	var body strings.Builder
	for _, h := range history[start:] {
		body.WriteString(h)
	}
	body.WriteString(final)
	return preamble + body.String()
}

// isOpenCodeNativeCommand reports whether a Pub/Sub command Type belongs to the
// OpenCode native family. Mirrors shared-constants
// OPENCODE_NATIVE_COMMAND_TYPES.
func isOpenCodeNativeCommand(t string) bool {
	switch t {
	case "opencode_native_start", "opencode_native_send", "opencode_native_end":
		return true
	}
	return false
}

// openCodeRejectedSessionFlag reports whether the child refused `--session`
// during OPTION PARSING — a build that does not know the flag — as opposed to
// accepting it and reporting the session gone. Both need the same repair, but
// only the missing/stale case is visible to looksLikeMissingOpenCodeSession, so
// without this an unsupported `--session` surfaced as an opaque non-zero exit
// and the turn's context was lost instead of replayed.
//
// BOTH streams are read, exactly as looksLikeMissingOpenCodeSession does and for
// the same reason: `opencode` reports a bad `--session` as a plain line on
// STDOUT rather than as a JSON event, so a build that puts session errors there
// will put its option-parse errors there too. Reading stderr alone left the
// repair silently inert on the very case it exists for.
//
// Each stream is judged ON ITS OWN and only inside its parser-error region — the
// same split openCodeSmokeNoEnvelopeDiagnostic already makes over the same text:
//
//   - JSON stdout frames are dropped (openCodeStdoutPlainLines). A documented
//     event is never a parser error, and model text may quote `--session`.
//   - the usage/help block a CLI appends after an option error is dropped
//     (openCodeStderrErrorRegion). That block lists `--session` whatever was
//     actually refused, so `unknown option '--format'` followed by usage read as
//     a rejected `--session`: the recovery cleared a native id the CLI had
//     ACCEPTED and replayed the bounded transcript, truncating older context.
//   - needle and rejection must sit in the SAME region, so neither stream can
//     borrow the other's evidence.
//
// The rejection needles are shared with the maintenance smoke's classifier
// (openCodeOptionRejectionText), and the text is read only to pick between our
// own constants.
func openCodeRejectedSessionFlag(stdout, stderr string) bool {
	for _, stream := range []string{openCodeStdoutPlainLines([]byte(stdout)), stderr} {
		region := openCodeStderrErrorRegion(strings.ToLower(stream))
		if strings.Contains(region, "--session") && openCodeOptionRejectionText(region) {
			return true
		}
	}
	return false
}
