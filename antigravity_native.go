package main

// AntigravityNativeManager — logical multi-turn chat sessions backed by
// one-shot `agy` stream-json processes with exact native resume via
// `--conversation <id>`.
//
// Capability research (agy 1.1.15+):
//   - `--input-format stream-json` accepts NDJSON user events on stdin, keeping
//     prompts off argv and avoiding Windows' CreateProcess command-line limit.
//   - Stream input requires `--output-format stream-json`; the terminal result
//     event contains the complete response for the turn.
//   - `--conversation <uuid>` resumes the exact prior conversation.
//   - `--continue` resumes the most recent conversation globally and is
//     NEVER used (cross-chat contamination risk).
//   - After a first turn, the native conversation ID is the one the run
//     reports on its own stream-json events (`init`'s `conversation_id`, the
//     `result`'s `conversation_id`; read on agy 1.5.8), which another agy in
//     the same folder cannot change. Only when no event names one is it read
//     from ~/.gemini/antigravity-cli/cache/last_conversations.json keyed by cwd
//     (and only when that ID is new vs the pre-turn snapshot). We deliberately
//     do not adopt the newest global conversations/*.db — it may belong to
//     another cwd (local TUI or concurrent AIExpedite session). Missed capture
//     falls back to bounded transcript replay.
//   - Output is complete-only (no reliable incremental stream).
//   - Pre-chosen conversation IDs are ignored; agy always mints its own UUID.
//
// Threat model for --dangerously-skip-permissions (native chat path only):
//   Remote AIExpedite users cannot answer local interactive permission prompts
//   on the workstation. Without auto-approve the process hangs. The flag is
//   gated by: (1) per-device "Enable Antigravity chat sessions" opt-in,
//   (2) workspace membership + device ownership checks in terminal-service,
//   (3) parent orchestration approval for terminal access, (4) working-directory
//   scope on Start, (5) process registration + orphan cleanup limited to
//   AIExpedite-owned PIDs, (6) redacted telemetry (no prompts/secrets).
//   Failed-turn reporting (antigravity_turn_failure.go), the turn monitor's
//   stall / interaction stop (antigravity_turn_monitor.go) and the wait for a
//   stopped turn's tree change none of this: argv, sanitizeAntigravityEnv and
//   the gate args are untouched, the approved command is still exactly the
//   spawned one, and nothing answers a prompt beyond the existing
//   auto-approve. An uncovered interactive request (ask_question,
//   ask_permission, ask_custom_permission) can only END the turn with a named
//   reason, never be answered; until agy 1.5.10's shapes are captured that
//   stop only logs (antigravityInteractionStopMode = observe).
//   The legacy PTY-only buildAntigravityInteractiveArgs path still uses
//   --print <prompt>; pipe-based session_start uses the same stdin stream
//   protocol as this native manager.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	antigravityNativeMaxStdout = 8 * 1024 * 1024
	antigravityNativeMaxStderr = 1 * 1024 * 1024
	// Soft ceiling for a single print turn (CLI default is 5m).
	antigravityNativeDefaultTurnTimeout = 5 * time.Minute
	antigravityNativeGracefulKillWait   = 3 * time.Second
	antigravityNativeMaxAge             = 6 * time.Hour
	antigravityNativeCleanupInterval    = 60 * time.Second
	// Replay bounds when native resume fails (mirrored in shared-constants).
	antigravityReplayMaxMessages = 24
	antigravityReplayMaxChars    = 48_000
	// Minimum supported version for native chat (semver major.minor.patch).
	// 1.1.15 introduced --input-format stream-json, which is required to keep
	// large prompts off argv on Windows.
	antigravityNativeMinVersion = "1.1.15"
	// Bound retained for memory/transcript safety, not argv transport. Prompts
	// are delivered on stdin, so this can safely exceed CreateProcess' ~32KB
	// command-line ceiling without truncating user input.
	antigravityNativeMaxPromptBytes = 1 * 1024 * 1024
	// Cache capability probes so Start does not spawn `agy --version` on every
	// chat open. Invalidated after this TTL or when a probe fails.
	antigravityCapabilityCacheTTL = 5 * time.Minute
	// GCP Pub/Sub documented per-message publish ceiling. Authoritative gate
	// after marshaling the resultMsg envelope (JSON escaping can inflate raw
	// stdout that already fits antigravityNativeMaxStdout).
	antigravityNativeMaxPublishSize = 10_000_000
)

/* --------------------------------------------------------------------------
   Session
   -------------------------------------------------------------------------- */

// AntigravityNativeSession is a logical multi-turn conversation. Unlike
// Claude/Grok/Codex managers, there is usually no resident process between
// turns — each Send spawns a one-shot stream-json `agy` and waits for completion.
type AntigravityNativeSession struct {
	ID                   string
	NativeConversationID string
	Cwd                  string
	// WorkspaceRoot is the session's own symlink-resolved start cwd. Retained
	// so each turn can re-verify Cwd right before launch (closing the
	// start→send symlink-swap TOCTOU: a Cwd component swapped for a symlink
	// after Start resolves somewhere else and no longer lands inside this
	// root). It is deliberately NOT the agent's configured WorkingDirectory —
	// comparing the server-derived cwd against that unrelated root refused
	// every repo checked out outside the device home (two sources of truth;
	// same defect class as terminal-service §8.5). Always set on a started
	// session; empty only in synthetic test fixtures, which skips the check.
	WorkspaceRoot string
	WorkspaceID   string
	UID           string
	StartedAt     time.Time
	// Bounded transcript for replay recovery (user/assistant pairs).
	Transcript []antigravityTurn
	// LaunchArgs are the START's `--model` / `--effort`
	// (antigravityNativeLaunchArgs), appended to every turn's argv: the first,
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
	// Stale GC uses it to emit antigravity_native_ended when reaping — End
	// alone does not publish (the explicit antigravity_native_end handler does).
	publishFn PublishFunc
	// turnMu serialises Send so two concurrent turns cannot race on the same
	// native conversation or interleave transcript updates.
	turnMu sync.Mutex
	// endDrainUnconfirmed marks a session whose End cancelled/killed its turn
	// and then timed out on the turnMu drain barrier. The session is RETAINED
	// as a tombstone (see end_confirm.go): only a verified-absent turn process
	// may convert it into the "not found" absence answer.
	endDrainUnconfirmed bool
	// lingering is the last turn the monitor STOPPED (stall / interaction)
	// while its tree may still be exiting; the next turn's spawn waits for it
	// (awaitLingeringTurn). Guarded by mu.
	lingering *antigravityLingeringTurn
	// ownIO is when this session's last turn ended (its child had exited):
	// the outside-writer watcher of the conversation it continues reads it
	// (TurnState), so that turn's own store writes are never another
	// program's.
	ownIO cliSessionOwnIO
	// sessionLifetime holds the last activity the idle limit counts from — see
	// session_lifetime.go.
	sessionLifetime
}

type antigravityTurn struct {
	Role    string // "user" | "assistant"
	Content string
	At      time.Time
}

func (s *AntigravityNativeSession) Status() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *AntigravityNativeSession) setStatus(st string) {
	s.mu.Lock()
	s.status = st
	s.mu.Unlock()
}

// beginTurn atomically transitions an idle session to "running". It returns
// false if End marked the session "ended" in the race between the caller's
// prior Status() check and this transition — so a turn cannot overwrite an
// "ended" status back to "running" and thereby hide the cancellation from
// setActiveProcess/runOneShot, leaving an agy process alive after a Stop.
func (s *AntigravityNativeSession) beginTurn() bool {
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
// callback is invoked immediately so a late-started agy process cannot keep
// running tools after the chat was stopped.
func (s *AntigravityNativeSession) setActiveProcess(cmd *exec.Cmd, cancel func()) {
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

func (s *AntigravityNativeSession) clearActiveProcess() {
	s.mu.Lock()
	s.activeProcess = nil
	s.activeCancel = nil
	s.mu.Unlock()
	s.noteActivity()
}

/* --------------------------------------------------------------------------
   Manager
   -------------------------------------------------------------------------- */

// AntigravityNativeManager owns logical Antigravity chat sessions.
type AntigravityNativeManager struct {
	sessions map[string]*AntigravityNativeSession
	mu       sync.RWMutex
	// Config is needed at session end to scan for and upload the media the
	// session produced (see collectSessionArtifacts). Without it this manager
	// silently drops every artifact its CLI wrote.
	Config *Config
	// captureMu guards the per-cwd capture-lock registry below.
	captureMu sync.Mutex
	// cwdCaptureLocks serialises capture-scoped turns (first turn or replay
	// replacement) per cwd. It is held across the whole `agy` run — not just the
	// snapshot/capture reads — so two concurrent first turns in the same cwd
	// cannot both run `agy` in parallel and then adopt the same last-writer-wins
	// last_conversations.json mapping (which would resume each other's native
	// conversation). Different cwds still run fully in parallel.
	cwdCaptureLocks map[string]*sync.Mutex
}

// NewAntigravityNativeManager creates a fresh manager.
func NewAntigravityNativeManager(cfg *Config) *AntigravityNativeManager {
	return &AntigravityNativeManager{
		sessions:        make(map[string]*AntigravityNativeSession),
		Config:          cfg,
		cwdCaptureLocks: make(map[string]*sync.Mutex),
	}
}

// cwdCaptureLock returns the shared capture mutex for a cwd, creating it once.
func (m *AntigravityNativeManager) cwdCaptureLock(cwd string) *sync.Mutex {
	m.captureMu.Lock()
	defer m.captureMu.Unlock()
	if m.cwdCaptureLocks == nil {
		m.cwdCaptureLocks = make(map[string]*sync.Mutex)
	}
	lk, ok := m.cwdCaptureLocks[cwd]
	if !ok {
		lk = &sync.Mutex{}
		m.cwdCaptureLocks[cwd] = lk
	}
	return lk
}

// Start registers a logical session. No CLI process is launched until Send.
// publishFn is retained so stale GC can emit antigravity_native_ended when the
// cloud never sends antigravity_native_end (idle expiry / dropped end command).
// onStarted is invoked after the session is registered so callers can publish
// antigravity_native_started before any later frames.
// Start registers a logical multi-turn session.
//
// resumeConversationID seeds NativeConversationID so the FIRST turn of a NEW
// terminal session continues an EXISTING agy conversation (`--conversation
// <id>`), which is what makes conversation-scoped resume possible after the
// previous session's device claim was reclaimed: the cloud reads the id off the
// durable pointer it committed from a prior antigravity_native_message and hands
// it back here.
//
// Empty means "start a fresh conversation" — the pre-existing behaviour, where
// the first turn mints an id and the capture block adopts it.
//
// The id is NOT validated against the local conversation store here. A stale or
// unknown id is recoverable at turn time: Send already detects a recognized
// missing/stale conversation (looksLikeMissingConversation) and falls back to a
// bounded transcript replay, which is a strictly better answer than refusing the
// start — the cloud cannot know whether the device still holds the conversation,
// and a refusal here would strand the run rather than degrade it.
//
// Start carries no START args, so every turn runs agy's own model and effort;
// the Pub/Sub start goes through StartWithArgs.
func (m *AntigravityNativeManager) Start(id, cwd string, workspaceID, uid, resumeConversationID string, publishFn PublishFunc, onStarted func()) error {
	return m.StartWithArgs(id, cwd, workspaceID, uid, resumeConversationID, nil, publishFn, onStarted)
}

// StartWithArgs is Start for a START command: startArgs are its signed args,
// of which the session keeps only `--model` / `--effort`
// (antigravityNativeLaunchArgs) and applies them to every turn. A redelivered
// start keeps the flags the session registered with.
func (m *AntigravityNativeManager) StartWithArgs(id, cwd string, workspaceID, uid, resumeConversationID string, startArgs []string, publishFn PublishFunc, onStarted func()) error {
	if id == "" {
		return fmt.Errorf("sessionID is required")
	}
	if cwd == "" {
		return fmt.Errorf("cwd is required for antigravity native (must point at a workspace directory)")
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
	// session's OWN workspace root. Each later Send re-resolves Cwd against
	// it (see containedCwd) because no CLI process launches until
	// a turn arrives, leaving a TOCTOU window in which a cwd component could
	// be swapped for a symlink — the swap resolves elsewhere and no longer
	// lands inside the root captured here.
	//
	// This deliberately replaces the earlier check against the agent's
	// configured WorkingDirectory: that root and the server's cwd derivation
	// (repo mapping → owner default → inferred ancestor) are two sources of
	// truth, and every repo checked out outside the device home was refused
	// at start — a directory the server itself had chosen. The same signed
	// command channel runs claude/codex/exec anywhere with no such jail, so
	// the device-home comparison defended nothing.
	resolvedCwd, err := containedCwd(cwd, "")
	if err != nil {
		return err
	}

	// Idempotent redelivery first: if the session is already registered, re-ack
	// without re-probing. A transient `agy --version` failure (cache expiry,
	// upgrade, PATH blip) must not turn a usable local session into a cloud-side
	// error and desync Pub/Sub retry state from the manager.
	m.mu.Lock()
	if existing, exists := m.sessions[id]; exists {
		err := ackExistingAntigravitySession(existing, id, publishFn, onStarted)
		m.mu.Unlock()
		return err
	}
	m.mu.Unlock()

	if err := probeAntigravityNativeCapability(); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	// Re-check after probe: a concurrent Start for the same id may have won.
	if existing, exists := m.sessions[id]; exists {
		return ackExistingAntigravitySession(existing, id, publishFn, onStarted)
	}

	session := &AntigravityNativeSession{
		ID:            id,
		Cwd:           cwd,
		WorkspaceRoot: resolvedCwd,
		WorkspaceID:   workspaceID,
		UID:           uid,
		StartedAt:     time.Now(),
		status:        "idle",
		Transcript:    nil,
		publishFn:     publishFn,
		// Non-empty → the first turn resumes rather than mints (see Start's
		// doc comment). Set here rather than after registration so a Send that
		// races the tail of Start cannot observe a session that has already
		// been published as startable but not yet told which conversation it
		// continues — that window would silently start a fresh conversation.
		NativeConversationID: resumeConversationID,
		LaunchArgs:           antigravityNativeLaunchArgs(startArgs),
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

	fmt.Printf("%s[antigravity-native] Session %s registered (cwd=%s launch=%v)%s\n",
		colorCyan, id, cwd, session.LaunchArgs, colorReset)

	if onStarted != nil {
		onStarted()
	}
	return nil
}

// ackExistingAntigravitySession refreshes the publisher binding and re-acks
// started for an already-registered logical session. Caller must hold m.mu.
func ackExistingAntigravitySession(existing *AntigravityNativeSession, id string, publishFn PublishFunc, onStarted func()) error {
	// Pub/Sub redelivery / terminal-service retry of the same start must
	// re-ack started without ending the still-usable local session. Emitting
	// antigravity_native_ended here would release the cloud reservation while
	// the manager still holds the session, breaking later Sends.
	// Refresh publishFn so a newer publisher binding still reaches GC.
	existing.mu.Lock()
	if existing.status == "ended" || existing.endDrainUnconfirmed {
		existing.mu.Unlock()
		return fmt.Errorf("antigravity native session %s is ending; retained tombstone cannot acknowledge start", id)
	}
	if publishFn != nil {
		existing.publishFn = publishFn
	}
	existing.mu.Unlock()
	fmt.Printf("%s[antigravity-native] Session %s already registered — idempotent start ack%s\n",
		colorCyan, id, colorReset)
	if onStarted != nil {
		onStarted()
	}
	return nil
}

// Send runs one user turn: spawn agy in stream-json mode, write the prompt on
// stdin (with --conversation when a native ID is known), capture the terminal
// result as the assistant message, update the native conversation ID, and
// append to the bounded transcript. publishFn receives message / stderr / error
// frames; the logical session stays open (idle) after a successful turn.
//
// Replay recovery runs only when native resume is active AND the CLI reports a
// recognized missing/stale conversation — never on generic non-zero exits
// (auth, timeout, tool failures), which would burn a second model call and
// silently start a new conversation.
func (m *AntigravityNativeManager) Send(id, text string, publishFn PublishFunc, turnTimeout time.Duration) error {
	return m.SendTurn(id, text, publishFn, turnTimeout, nil)
}

// SendTurn is Send that also calls onAccepted (when non-nil) once this
// call OWNS the turn — the session moved idle→running for it, after every
// refusal (not found, ended, a turn already in flight, oversize prompt).
// A relayed voice turn records `accepted` in the durable turn inbox there
// (relay_turn_inbox.go): Send blocks for the whole turn, so acceptance
// after it returned would make a crash mid-turn look like a turn that
// never started, and the redelivery would run it a second time.
func (m *AntigravityNativeManager) SendTurn(id, text string, publishFn PublishFunc, turnTimeout time.Duration, onAccepted func() error) error {
	if publishFn == nil {
		return fmt.Errorf("publishFn is required")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("input is empty")
	}
	if turnTimeout <= 0 {
		turnTimeout = antigravityNativeDefaultTurnTimeout
	}

	session := m.Get(id)
	if session == nil {
		return fmt.Errorf("antigravity native session %s not found", id)
	}
	if session.Status() == "ended" {
		return fmt.Errorf("antigravity native session %s has ended", id)
	}

	// One active turn per logical conversation.
	session.turnMu.Lock()
	defer session.turnMu.Unlock()

	if session.Status() == "ended" {
		return fmt.Errorf("antigravity native session %s has ended", id)
	}

	// Keep the GC publisher current (Send always has a live Pub/Sub binding).
	session.mu.Lock()
	session.publishFn = publishFn
	session.mu.Unlock()

	// Fail closed with a published error frame so the chat UI cannot stay
	// stuck in "running" after the HTTP send already returned 200.
	if len(text) > antigravityNativeMaxPromptBytes {
		return m.publishTurnError(session, publishFn,
			fmt.Sprintf("prompt exceeds maximum size of %d bytes", antigravityNativeMaxPromptBytes))
	}

	// Conditional idle→running under the session mutex: if End won the race
	// after the check above, do not revive the ended session — fail closed so
	// the stopped turn never spawns agy.
	if !session.beginTurn() {
		return fmt.Errorf("antigravity native session %s has ended", id)
	}
	// The effort this turn's argv carries, fixed now (see oneShotNativeManager).
	launchEffort := launchArgsEffort(session.LaunchArgs, antigravityNativeEffortFlag)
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

	nativeID := session.NativeConversationID
	useNativeResume := nativeID != ""
	usedReplay := false
	needCapture := nativeID == ""

	executable := resolveExecutable("agy")
	if executable == "" {
		executable = "agy"
	}

	fmt.Printf("%s[antigravity-native] Turn on %s (resume=%v)%s\n",
		colorCyan, id, useNativeResume, colorReset)

	// Resolve the cwd once for this turn: symlink-free and workspace-contained.
	// agy launches from (cmd.Dir) and records last_conversations.json keyed by
	// this resolved directory, so the capture lock and native-ID lookup MUST use
	// the same value — session.Cwd may be a symlink whose key never matches, which
	// would silently drop every captured ID and force perpetual replay. Resolving
	// per turn just before launch also closes the start→send symlink-swap TOCTOU
	// that Start's earlier check cannot (no process launches until this Send).
	runDir, cwdErr := containedCwd(session.Cwd, session.WorkspaceRoot)
	if cwdErr != nil {
		return m.publishTurnError(session, publishFn,
			fmt.Sprintf("cwd containment revalidation failed: %v", cwdErr))
	}

	// Per-cwd capture lock: acquired lazily and held across the entire capturing
	// `agy` run (snapshot → run → capture) so concurrent same-cwd first turns
	// cannot misattribute each other's freshly created conversation DB. Different
	// cwds never contend, and native-resume turns (nativeID known) never acquire
	// it, so only the rare capturing turns serialize. Keyed by the resolved runDir
	// so two symlink aliases of the same real dir still serialize.
	var captureLock *sync.Mutex
	lockCapture := func() {
		if captureLock == nil {
			captureLock = m.cwdCaptureLock(runDir)
			captureLock.Lock()
		}
	}
	defer func() {
		if captureLock != nil {
			captureLock.Unlock()
		}
	}()

	// No native ID but prior turns exist (never captured, or lost): replay the
	// bounded transcript so a follow-up keeps context instead of silently going
	// stateless. The first turn (empty transcript) still sends bare text.
	promptToSend, replayForContinuity := antigravityTurnPrompt(nativeID, session.Transcript, text)
	if replayForContinuity {
		if len(promptToSend) > antigravityNativeMaxPromptBytes {
			return m.publishTurnError(session, publishFn,
				"Antigravity has no resumable conversation and the replay prompt exceeds the size limit")
		}
		usedReplay = true
	}

	// Snapshot conversation IDs for the capture window under the per-cwd lock.
	var beforeIDs map[string]struct{}
	if needCapture {
		lockCapture()
		beforeIDs = listAntigravityConversationIDs()
	}

	run := m.runOneShot(session, runDir, executable, promptToSend, nativeID, turnTimeout, "antigravity-native:"+id)
	if done, err := m.settleRunPreconditions(session, publishFn, run, false); done {
		return err
	}

	// Exact-ID resume failed with a recognized missing/stale conversation —
	// a non-zero exit or an ERROR result naming it. Require that explicit
	// failure signal so ordinary assistant text that mentions "conversation
	// not found" cannot trigger a costly false-positive replay. At most one
	// replay recovery for this turn.
	if useNativeResume && run.failed() && looksLikeMissingConversation(run.missingConversationText(), run.stderr) {
		fmt.Printf("%s[antigravity-native] Native resume failed for %s — replaying bounded transcript%s\n",
			colorYellow, id, colorReset)
		session.NativeConversationID = ""
		replayPrompt := buildAntigravityReplayPrompt(session.Transcript, text)
		if len(replayPrompt) > antigravityNativeMaxPromptBytes {
			return m.publishTurnError(session, publishFn,
				"Antigravity resume failed and replay prompt exceeds size limit")
		}
		lockCapture()
		beforeIDs = listAntigravityConversationIDs()

		run = m.runOneShot(session, runDir, executable, replayPrompt, "", turnTimeout, "antigravity-native:"+id+":replay")
		if done, err := m.settleRunPreconditions(session, publishFn, run, true); done {
			return err
		}
		usedReplay = true
		needCapture = true
		// A failure after replay is handled by the failure gate below.
	}

	// Every remaining failed turn — a non-zero exit (even one carrying a
	// successful result), an ERROR result, a quota reason from the run's own
	// log — is classified from its evidence and published as reason + next
	// step + closing sentence (antigravity_turn_failure.go). It never becomes
	// an assistant turn, and the native conversation id is not adopted.
	if run.failed() {
		return m.publishClassifiedFailure(session, publishFn, run)
	}
	if run.streamErr != nil {
		return m.publishTurnError(session, publishFn, run.streamErr.Error())
	}
	outText := run.resultText
	streamConvID := run.conversationID
	if outText == "" {
		return m.publishTurnError(session, publishFn,
			"Antigravity produced no response (empty completion is not treated as success)")
	}

	// Adopt the native conversation ID only after the turn is known to have
	// succeeded (exitCode == 0, non-empty output). A run that creates/updates the
	// cwd conversation mapping and then exits non-zero is rejected above without
	// appending to the transcript, so capturing its ID earlier would resume a
	// conversation containing a failed/hidden turn the UI and replay never saw.
	// Capture read runs under the per-cwd lock acquired before this turn's run.
	//
	// The id the run reported on its own stream wins (antigravityStreamConversationID):
	// another agy in the same folder cannot change it. The last_conversations.json
	// scrape stays as the fallback for an agy that reports none, and still
	// fails closed when the folder saw more than one new conversation.
	if needCapture || session.NativeConversationID == "" {
		lockCapture()
		captured := streamConvID
		if captured == "" {
			captured = captureAntigravityNativeID(runDir, beforeIDs)
		}
		if captured != "" {
			session.NativeConversationID = captured
		} else if session.NativeConversationID == "" {
			fmt.Printf("%s[antigravity-native] Warning: could not capture native conversation ID for %s%s\n",
				colorYellow, id, colorReset)
		}
	}

	messageOut := outText
	if usedReplay {
		// Structured marker for frontend/telemetry — stripped before rendering.
		messageOut = "[[antigravity_replay_recovery]]\n" + outText
	}

	seq := int(atomic.AddInt64(&session.seq, 1))
	msg := resultMsg{
		ID:          session.ID,
		WorkspaceID: session.WorkspaceID,
		UID:         session.UID,
		Output:      messageOut,
		Status:      "success",
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		Type:        "antigravity_native_message",
		SessionID:   session.ID,
		Seq:         seq,
		// Durable conversation id for conversation-scoped resume. Published
		// here — after the success gate above and after the capture block has
		// adopted it — so the cloud only ever commits an id that names a
		// conversation whose latest turn actually landed in the transcript.
		//
		// May legitimately be empty: captureAntigravityNativeID returns "" when
		// the cwd mapping could not be read (the warning above). An empty value
		// is dropped by omitempty and terminal-service treats an absent id as
		// "nothing new to commit", leaving any previously committed pointer
		// intact rather than clearing it.
		ConversationID: session.NativeConversationID,
		LaunchEffort:   launchEffort,
	}
	// Preflight marshaled size: JSON escaping of quotes/backslashes can push an
	// under-stdout-cap payload over Pub/Sub's 10 MB limit. newSessionPublishFn
	// only logs publish failures, so treat oversize as an explicit turn error
	// before appending transcript or claiming success.
	if err := antigravityNativeEnvelopePublishable(msg); err != nil {
		return m.publishTurnError(session, publishFn, err.Error())
	}

	// Append transcript only after the completion is known to be publishable.
	session.Transcript = appendAntigravityTranscript(session.Transcript, "user", text)
	session.Transcript = appendAntigravityTranscript(session.Transcript, "assistant", outText)

	publishFn(msg)

	fmt.Printf("%s[antigravity-native] Turn complete on %s (chars=%d replay=%v)%s\n",
		colorGreen, id, len(outText), usedReplay, colorReset)
	return nil
}

// killAntigravityProcessTree force-kills the agy process and its tool descendants
// so children that inherited the stdout/stderr pipes die too (otherwise they keep
// the pipes open and block the drain past the timeout). On unix it kills the whole
// process group (agy is the Setsid group leader); on Windows killProcessGroup is a
// no-op, so it uses taskkill /F /T to reap the tree. The tree kill runs BEFORE
// Process.Kill() because severing the parent first lets Windows re-parent the tool
// children out of taskkill /T's reach. Errors (e.g. ESRCH when the group already
// exited, or the unix no-op KillProcessTree) are swallowed — best-effort teardown.
func killAntigravityProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	// Windows: reap the whole tree (no-op error on unix, where the group kill
	// below does the reaping). Must precede Kill() so the parent still anchors
	// the tree taskkill /T enumerates.
	_ = KillProcessTree(pid)
	_ = cmd.Process.Kill()
	_ = killProcessGroup(pid)
}

// antigravityTurnRun is what one `agy` run left: its stdout events, stderr,
// exit, the driver's own stop (if any) and the failure lines in its own log.
type antigravityTurnRun struct {
	args []string
	// cwd is the resolved folder the run was started in (runDir).
	cwd         string
	rawStdout   string
	stdoutLines []string
	stderr      string
	exitCode    int
	timedOut    bool
	truncated   bool
	// resultText is the successful result's response; resultErr is an ERROR
	// result's error. streamErr is a stream-contract failure on a zero exit
	// (no result event, invalid stream-json).
	resultText     string
	resultErr      error
	streamErr      error
	conversationID string
	pid            int
	spawnedAt      time.Time
	// stopCause / stopDetail: the turn the monitor stopped
	// (interaction_required / stalled) and the interaction's tool or title.
	stopCause  string
	stopDetail string
	// quotaReason: the in-run log follow saw a quota failure and stopped agy.
	quotaReason string
	// logReasons: the failure lines of this run's own log block, read after
	// exit; agyLog names that log.
	logReasons []string
	agyLog     string
	// startErr: nothing ran (pipe or spawn failure, or the session ended).
	startErr error
	// shuttingDown: the previous stopped turn's processes outlived the wait.
	shuttingDown bool
}

// failed reports a turn that must not publish success: a non-zero exit (even
// one carrying a successful result), an ERROR result, a quota stop or a
// monitor stop.
func (r antigravityTurnRun) failed() bool {
	return r.exitCode != 0 || r.resultErr != nil || r.quotaReason != "" || r.stopCause != ""
}

// missingConversationText is the text looksLikeMissingConversation reads: the
// raw stdout plus an ERROR result's error, as before the classifier existed.
func (r antigravityTurnRun) missingConversationText() string {
	if r.resultErr != nil {
		return r.rawStdout + "\n" + r.resultErr.Error()
	}
	return r.rawStdout
}

// Seams: the force-kill of a turn's tree, and how long the next turn waits
// for a stopped turn's tree.
var (
	antigravityKillTurnTree     = killAntigravityProcessTree
	antigravityLingeringWait    = 30 * time.Second
	antigravityLingeringPoll    = 100 * time.Millisecond
	antigravityTurnTreeAlive    = sessionTurnTreeAlive
	antigravityEndTurnLeftovers = func(sessionID string, pid int) { globalSpawnLedger.EndTurnLeftovers(sessionID, pid) }
	// Room kept inside antigravityStopPublishBound for classification and
	// publishing once the stopped process is waited out (or given up on).
	antigravityStopPublishMargin = 500 * time.Millisecond
)

// antigravityLingeringTurn is a stopped turn whose tree may still be exiting.
type antigravityLingeringTurn struct {
	pid int
	cmd *exec.Cmd
	// reaped is set once cmd.Wait has returned. From then on the PID (and on
	// Windows the handle that pinned it) is released and may name another
	// program, so its tree is only ended through the ledger (the turn's own
	// process group / Job Object), never by PID.
	reaped *atomic.Bool
}

// killTree force-kills the turn's tree by PID only while the process is not
// yet reaped (its PID cannot have been reused), and always ends what the
// ledger holds for it.
func (lg *antigravityLingeringTurn) killTree(sessionID string) {
	if !lg.reaped.Load() {
		antigravityKillTurnTree(lg.cmd)
	}
	antigravityEndTurnLeftovers(sessionID, lg.pid)
}

// awaitLingeringTurn holds a new turn's spawn until the previous STOPPED
// turn's process and the tools it started are gone — that turn's tree only,
// never another agy on the computer (a usage probe). It keeps force-killing
// that tree while it waits, for at most antigravityLingeringWait from when
// this message starts waiting. false: the tree outlived the wait.
func (m *AntigravityNativeManager) awaitLingeringTurn(session *AntigravityNativeSession) bool {
	session.mu.Lock()
	lg := session.lingering
	session.mu.Unlock()
	if lg == nil {
		return true
	}
	gone := func() bool {
		if antigravityTurnTreeAlive(session.ID, lg.pid) {
			return false
		}
		session.mu.Lock()
		if session.lingering == lg {
			session.lingering = nil
		}
		session.mu.Unlock()
		// The tree is empty: release its ledger record and Job Object.
		untrackSessionProcess(session.ID, lg.pid)
		return true
	}
	if gone() {
		return true
	}
	fmt.Printf("%s[antigravity-native] Waiting for the previous turn's processes (PID %d) on %s before starting this one%s\n",
		colorYellow, lg.pid, session.ID, colorReset)
	deadline := time.Now().Add(antigravityLingeringWait)
	for {
		lg.killTree(session.ID)
		time.Sleep(antigravityLingeringPoll)
		if gone() {
			fmt.Printf("%s[antigravity-native] Previous turn's processes (PID %d) on %s are gone — starting this turn%s\n",
				colorCyan, lg.pid, session.ID, colorReset)
			return true
		}
		if time.Now().After(deadline) {
			fmt.Printf("%s[antigravity-native] Previous turn's processes (PID %d) on %s still alive after %s%s\n",
				colorRed, lg.pid, session.ID, antigravityLingeringWait, colorReset)
			return false
		}
	}
}

// runOneShot spawns one stream-json `agy` process, drains stdout/stderr
// concurrently (required to avoid pipe deadlock) while the turn monitor
// watches it (antigravity_turn_monitor.go), and waits for exit. Does not
// publish frames.
//
// A turn the monitor stops (stall, or an interaction request in enforce mode)
// is interrupted and its tree force-killed antigravityStopKillGrace later; the
// run returns by antigravityStopPublishBound after the signal's first
// sighting even if a child outlives the kill. That turn then stays as the
// session's lingering turn: the next turn waits for its tree
// (awaitLingeringTurn), and its ledger record and Job Object are kept until
// the tree is empty.
func (m *AntigravityNativeManager) runOneShot(
	session *AntigravityNativeSession,
	runDir, executable, prompt, nativeID string,
	turnTimeout time.Duration,
	registryLabel string,
) antigravityTurnRun {
	// Unattended remote chat cannot answer local permission prompts — see
	// package threat-model comment. Same prefix the approval gate displays
	// (buildAntigravityNativeGateArgs) so the two never drift. The START's
	// model and effort ride on every turn, whichever conversation it runs in.
	args := buildAntigravityNativeTurnArgs(nativeID, session.LaunchArgs)
	run := antigravityTurnRun{args: args, cwd: runDir}

	if !m.awaitLingeringTurn(session) {
		run.shuttingDown = true
		return run
	}

	cmd := exec.Command(executable, args...)
	stdinLine := antigravityStreamUserMessage(prompt)
	// cmd.Stdin is copied through an OS pipe by os/exec after Start. The prompt
	// never appears in argv or process listings, and strings.Reader lets the
	// exec package close the child pipe at EOF so this remains a one-shot turn.
	cmd.Stdin = strings.NewReader(stdinLine + "\n")
	// Setsid on unix (hides the console window on Windows) so agy becomes its own
	// process-group leader. A tool `agy` spawns can outlive it and keep the stdout/
	// stderr pipes open past the timeout; because the unix orphan scanner is a
	// no-op, cancel/timeout must reap the whole group (killAntigravityProcessTree),
	// not just cmd.Process, or those descendants leak and block the drain.
	detachControllingTTY(cmd)
	// runDir is the caller's per-turn symlink-resolved, workspace-contained cwd
	// (containedCwd, computed just before this Send). agy launches from
	// it AND keys last_conversations.json by it, so the caller reuses the exact
	// same value for the capture lock and native-ID lookup — a symlinked
	// session.Cwd would otherwise never match agy's recorded key.
	cmd.Dir = runDir
	cmd.Env = sanitizeAntigravityEnv(os.Environ())

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		run.startErr = fmt.Errorf("stdout pipe: %w", err)
		return run
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		run.startErr = fmt.Errorf("stderr pipe: %w", err)
		return run
	}

	// Avoid spawning when End already won the race during turn setup.
	if session.Status() == "ended" {
		run.startErr = fmt.Errorf("session ended during turn")
		return run
	}

	// agy already leads its own group (Setsid above). Recorded in the spawn
	// ledger for this turn only (session_ledger.go).
	if err := beginSessionSpawn(session.ID, cmd, cmd.Dir); err != nil {
		// The feature-folder fence refused the turn: nothing ran.
		abortSessionSpawn(session.ID)
		run.startErr = err
		return run
	}
	if err := cmd.Start(); err != nil {
		abortSessionSpawn(session.ID)
		run.startErr = fmt.Errorf("failed to start agy (is Antigravity CLI installed?): %w", err)
		return run
	}
	trackSessionProcess(session.ID, cmd)
	pid := cmd.Process.Pid
	globalProcessRegistry.Register(pid, registryLabel)
	// Released when the run returns — or, for a stopped turn whose process
	// outlived the publish bound, once it is finally gone (below).
	releaseProcess := func() {
		globalProcessRegistry.Deregister(pid)
		untrackSessionProcess(session.ID, pid)
	}
	abandoned := false
	defer func() {
		if !abandoned {
			releaseProcess()
		}
	}()
	spawnedAt := time.Now()
	run.pid, run.spawnedAt = pid, spawnedAt

	// The monitor follows stdout and this run's own log: a stall after init,
	// an uncovered interaction request (enforce mode) and a quota failure
	// line stop the turn. Quota exhaustion used to surface only through a
	// 15 s poll of the shared cli.log; agy 1.5.10 dies of it in ~4 s.
	var quotaReason atomic.Value
	// Set once cmd.Wait returns: no signal goes to this PID after that.
	var reaped atomic.Bool
	// Read once: the seams are never read again from this turn's goroutines.
	killTree, killGrace := antigravityKillTurnTree, antigravityStopKillGrace
	stopTree := func() {
		if reaped.Load() {
			return
		}
		_ = interruptProcess(cmd)
		time.AfterFunc(killGrace, func() {
			if !reaped.Load() {
				killTree(cmd)
			}
		})
	}
	mon := newAntigravityTurnMonitor(session.ID, spawnedAt, antigravityNativeMaxStdout, stopTree, func(reason string) {
		quotaReason.Store(reason)
		fmt.Printf("%s[antigravity-native] quota exhausted — %s%s\n", colorYellow, reason, colorReset)
		stopAntigravityRetryLoop(cmd, func() { killAntigravityProcessTree(cmd) })
	})
	go mon.run(pid)
	defer mon.finish()

	// This process is the only window in which agy's quota is readable: its
	// language server lives and dies with it, so the post-run usage refresh can
	// never see one. Arm the run-scoped poller here — after Register, so a turn
	// killed by End/timeout still releases exactly once — and release it on
	// every return path, including the timeout and transcript-replay retries.
	// Never fails and never blocks; a missed capture costs freshness, not the
	// turn. The capture owns the run's agy PID, so its settle can read the
	// run's own log block. See cliagent_usage_antigravity_capture.go.
	quotaCapture := startAntigravityQuotaCapture("native turn")
	quotaCapture.SetPID(pid)
	defer quotaCapture.Finish()

	var timedOutFlag atomic.Bool
	timer := time.AfterFunc(turnTimeout, func() {
		timedOutFlag.Store(true)
		_ = interruptProcess(cmd)
		time.AfterFunc(antigravityNativeGracefulKillWait, func() {
			killAntigravityProcessTree(cmd)
		})
	})
	// setActiveProcess kills immediately if End already marked the session
	// ended before cancel was stored (including the cmd.Start window).
	session.setActiveProcess(cmd, func() {
		timer.Stop()
		_ = interruptProcess(cmd)
		killAntigravityProcessTree(cmd)
	})
	defer func() {
		timer.Stop()
		session.clearActiveProcess()
	}()

	// Drain both pipes concurrently — sequential read deadlocks when the child
	// fills the unread pipe buffer (Go exec docs).
	stderrCh := make(chan *limitedBuffer, 1)
	exitCh := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		mon.consumeStdout(stdout)
	}()
	go func() {
		defer wg.Done()
		stderrCh <- captureLimited(stderr, antigravityNativeMaxStderr)
	}()
	go func() {
		wg.Wait()
		err := cmd.Wait()
		reaped.Store(true)
		exitCh <- err
	}()

	var waitErr error
	exited := false
	select {
	case waitErr = <-exitCh:
		exited = true
	case <-mon.stopCh:
		_, _, signalAt := mon.stopInfo()
		bound := time.Until(signalAt.Add(antigravityStopPublishBound - antigravityStopPublishMargin))
		select {
		case waitErr = <-exitCh:
			exited = true
		case <-time.After(max(bound, 0)):
		}
	}
	mon.finish()

	run.stopCause, run.stopDetail, _ = mon.stopInfo()
	if run.stopCause != "" {
		// Whatever the stopped tree does next, the next turn waits for it.
		session.mu.Lock()
		session.lingering = &antigravityLingeringTurn{pid: pid, cmd: cmd, reaped: &reaped}
		session.mu.Unlock()
	}
	if !exited {
		// Publish now; keep force-killing the tree and release it once gone.
		abandoned = true
		fmt.Printf("%s[antigravity-native] Stopped turn's process (PID %d) on %s outlived the force-kill; publishing anyway%s\n",
			colorRed, pid, session.ID, colorReset)
		go func() {
			for {
				select {
				case <-exitCh:
					releaseProcess()
					return
				case <-time.After(time.Second):
					if !reaped.Load() {
						killTree(cmd)
					}
				}
			}
		}()
		rawOut, _ := mon.snapshot()
		run.rawStdout = strings.TrimSpace(rawOut)
		run.stdoutLines = strings.Split(run.rawStdout, "\n")
		run.exitCode = -1
		return run
	}

	if reason, _ := quotaReason.Load().(string); reason != "" {
		run.quotaReason = reason
	}
	if waitErr != nil {
		if ee, ok := waitErr.(*exec.ExitError); ok {
			run.exitCode = ee.ExitCode()
		} else {
			run.startErr = fmt.Errorf("agy process error: %w", waitErr)
			run.timedOut = timedOutFlag.Load()
			return run
		}
	}
	run.timedOut = timedOutFlag.Load()

	rawOut, trunc := mon.snapshot()
	run.rawStdout = strings.TrimSpace(rawOut)
	run.stdoutLines = strings.Split(run.rawStdout, "\n")
	// Fail closed only when assistant stdout was truncated. Stderr may hit its
	// smaller cap without invalidating a complete assistant response; the
	// partial stderr is still published (redacted) for diagnostics.
	run.truncated = trunc
	if buf := <-stderrCh; buf != nil {
		run.stderr = strings.TrimSpace(buf.b.String())
	}
	if !trunc && !run.timedOut {
		switch parsed, parseErr := antigravityStreamResultText(run.rawStdout); {
		case parseErr == nil:
			run.resultText = parsed
			run.conversationID = antigravityStreamConversationID(run.rawStdout)
		case errors.As(parseErr, new(*antigravityResultError)):
			run.resultErr = parseErr
		case run.exitCode == 0:
			// A successful exit must honor the stream-json contract; a failed
			// one is classified from its evidence instead.
			run.streamErr = parseErr
		}
	}

	// The run's own failure lines, read once after exit: a 1.5.10 run dies
	// before any in-run follow reads them. Bounded by antigravityPIDBlock's
	// read cap; an unreadable log only leaves the other evidence. A stopped
	// turn keeps its stop cause, so it skips the read.
	if run.failed() && run.stopCause == "" {
		if path, block, _, ok := antigravityPIDBlockFile(antigravityRunLogBase(), pid, spawnedAt); ok {
			run.agyLog = path
			run.logReasons = antigravityRunFailureReasons(block)
		}
	}
	return run
}

// settleRunPreconditions publishes the outcomes that end a turn before its
// result is read: shutting down, nothing spawned, truncation, a session ended
// mid-turn, the driver's own stop, the turn timeout. done is false when the
// run's result is still to be read. replay: the run is the transcript-replay
// recovery, whose messages say so.
func (m *AntigravityNativeManager) settleRunPreconditions(session *AntigravityNativeSession, publishFn PublishFunc, run antigravityTurnRun, replay bool) (bool, error) {
	if run.shuttingDown {
		err := m.publishTurnFailure(session, publishFn, antigravityShuttingDownText, "")
		recordAntigravityTurnFailure(antigravityTurnDiagnostics{
			SessionID: session.ID, At: time.Now().UTC().Format(time.RFC3339), AgyVersion: antigravityCapabilityVersion(),
			Source: "shutting_down", Argv: antigravityRedactedArgv(run.args), Cwd: run.cwd,
		})
		return true, err
	}
	if run.startErr != nil {
		if replay {
			return true, m.publishTurnError(session, publishFn, fmt.Sprintf("replay failed: %v", run.startErr))
		}
		if session.Status() == "ended" {
			return true, run.startErr
		}
		return true, m.publishTurnError(session, publishFn, run.startErr.Error())
	}
	exitForStderr := 0
	if run.failed() {
		exitForStderr = run.exitCode
	}
	m.publishStderrIfAny(session, publishFn, run.stderr, exitForStderr)
	if session.Status() == "ended" {
		// Cancelled mid-turn — do not promote late output to a completion.
		return true, fmt.Errorf("session ended during turn")
	}
	if run.stopCause != "" {
		return true, m.publishClassifiedFailure(session, publishFn, run)
	}
	if run.truncated {
		// Requirements: oversize output must not be silently dropped/truncated
		// as if it were a complete assistant answer.
		msg := "Antigravity output exceeded the maximum capture size"
		if replay {
			msg = "Antigravity replay output exceeded the maximum capture size"
		}
		return true, m.publishTurnError(session, publishFn, msg)
	}
	if run.timedOut {
		msg := "Antigravity turn timed out"
		if replay {
			msg = "Antigravity replay recovery timed out"
		}
		return true, m.publishTurnError(session, publishFn, msg)
	}
	return false, nil
}

// publishClassifiedFailure classifies a failed turn, publishes exactly one
// error frame and then keeps its diagnostics locally (after the publish, so
// disk I/O never delays the person's error). The transcript and the native
// conversation id are left as they were.
func (m *AntigravityNativeManager) publishClassifiedFailure(session *AntigravityNativeSession, publishFn PublishFunc, run antigravityTurnRun) error {
	logReasons := run.logReasons
	if run.quotaReason != "" {
		logReasons = append([]string{run.quotaReason}, logReasons...)
	}
	ev := collectAntigravityTurnEvidence(run.stdoutLines, run.stderr, logReasons)
	failure := classifyAntigravityTurnFailure(ev, run.stopCause, run.stopDetail, antigravityFailureContext{
		computer: getDeviceName(),
		cwd:      run.cwd,
		model:    antigravityLaunchModel(session.LaunchArgs),
		exitCode: run.exitCode,
	})
	err := m.publishTurnFailure(session, publishFn, composeAntigravityFailureText(failure), failure.category)
	recordAntigravityTurnFailure(antigravityTurnDiagnostics{
		SessionID:    session.ID,
		At:           time.Now().UTC().Format(time.RFC3339),
		AgyVersion:   antigravityCapabilityVersion(),
		ExitCode:     run.exitCode,
		Category:     failure.category,
		Source:       failure.source.String(),
		Argv:         antigravityRedactedArgv(run.args),
		Cwd:          run.cwd,
		PID:          run.pid,
		AgyLog:       run.agyLog,
		FailureLines: logReasons,
		Stderr:       run.stderr,
		StdoutTail:   antigravityDiagnosticEvents(run.stdoutLines),
	})
	return err
}

// publishStderrIfAny publishes a turn's stderr (redacted). exitCode is the
// failed turn's exit code (0 on success, omitted from the frame), so the
// stderr frame records it alongside the classified error.
func (m *AntigravityNativeManager) publishStderrIfAny(session *AntigravityNativeSession, publishFn PublishFunc, errText string, exitCode int) {
	if errText == "" || publishFn == nil {
		return
	}
	seq := int(atomic.AddInt64(&session.seq, 1))
	publishFn(resultMsg{
		ID:          session.ID,
		WorkspaceID: session.WorkspaceID,
		UID:         session.UID,
		Output:      redactAgentSecrets(errText),
		// "success" matches the documented resultMsg status enum and the
		// claude_native_stderr / codex_appserver_stderr / grok_acp_stderr
		// frames — a diagnostic stderr line is a valid (non-error) frame, and
		// consumers switching on the known status values would drop "info".
		Status:    "success",
		Ts:        time.Now().UnixMilli(),
		Version:   Version,
		Type:      "antigravity_native_stderr",
		SessionID: session.ID,
		Seq:       seq,
		ExitCode:  exitCode,
	})
}

// End terminates any in-flight turn and removes the logical session.
func (m *AntigravityNativeManager) End(id string) error {
	session := m.Get(id)
	if session == nil {
		return fmt.Errorf("antigravity native session %s not found", id)
	}

	session.mu.Lock()
	if session.status == "ended" {
		session.mu.Unlock()
		// A concurrent End (retry / double-click / stale-GC race) may have set
		// "ended" but still be draining the in-flight Send on turnMu below. Block
		// on the same barrier here so this duplicate End does not return — letting
		// its handler publish antigravity_native_ended — before the running turn
		// has emitted its final stderr/error frames. Returns immediately when no
		// turn is active. BOUNDED — see end_confirm.go for why blocking here
		// indefinitely wedged an entire device (2026-08-27).
		if !waitTurnBarrier(&session.turnMu, turnDrainConfirmTimeout) {
			return m.retainOrResolveDrainTombstone(id, session)
		}
		// A concurrent End can have removed this session and a replacement
		// Start re-taken the ID while we were on the barrier; publishing ended
		// for it would tear the replacement down (Codex P2, round 4).
		if !m.removeSessionIfSame(id, session) {
			return staleEndError("antigravity native", id)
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
		time.Sleep(antigravityNativeGracefulKillWait)
		killAntigravityProcessTree(proc)
	}

	// Wait for any in-flight Send to fully drain before returning. A turn holds
	// turnMu for its whole run and publishes its final stderr/error frames on
	// the way out; the antigravity_native_end handler publishes
	// antigravity_native_ended only after End returns. Blocking on turnMu here
	// orders that terminal frame last (no post-ended stderr on stop/cancel),
	// matching Claude/Codex/Grok which wait on process/stream completion before
	// emitting ended. Returns immediately when no turn is active, and the
	// cancel/kill above guarantees the running turn unwinds promptly. BOUNDED —
	// see end_confirm.go for why blocking here indefinitely wedged an entire
	// device (2026-08-27).
	if !waitTurnBarrier(&session.turnMu, turnDrainConfirmTimeout) {
		return m.retainOrResolveDrainTombstone(id, session)
	}

	if !m.removeSessionIfSame(id, session) {
		return staleEndError("antigravity native", id)
	}
	fmt.Printf("%s[antigravity-native] Session %s ended%s\n", colorYellow, id, colorReset)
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
func (m *AntigravityNativeManager) retainOrResolveDrainTombstone(id string, session *AntigravityNativeSession) error {
	session.mu.Lock()
	session.endDrainUnconfirmed = true
	proc := session.activeProcess
	session.mu.Unlock()

	if proc != nil && !probeProcessGone(proc) {
		killAntigravityProcessTree(proc)
		fmt.Printf("%s[antigravity-native] Turn drain unconfirmed for %s after %s — turn process still alive; retaining tombstone%s\n",
			colorRed, id, turnDrainConfirmTimeout, colorReset)
		// Deliberately NOT "session <id> not found" — see end_confirm.go.
		return fmt.Errorf("antigravity native session %s turn drain unconfirmed after %s; session retained pending process-absence verification: %w", id, turnDrainConfirmTimeout, errEndUnconfirmed)
	}

	// Process absent (or never recorded) is only half the evidence: a turn
	// goroutine still holding turnMu can publish and mutate state under this
	// ID. Non-blocking re-test — the caller already spent the full bound here.
	if !waitTurnBarrier(&session.turnMu, 0) {
		fmt.Printf("%s[antigravity-native] Turn drain unconfirmed for %s after %s — turn goroutine still holding the barrier; retaining tombstone%s\n",
			colorRed, id, turnDrainConfirmTimeout, colorReset)
		return fmt.Errorf("antigravity native session %s turn drain unconfirmed after %s; session retained pending turn-drain verification: %w", id, turnDrainConfirmTimeout, errEndUnconfirmed)
	}

	if !m.removeSessionIfSame(id, session) {
		return staleEndError("antigravity native", id)
	}
	return fmt.Errorf("antigravity native session %s not found", id)
}

// antigravityNativeEffortFlag is the effort flag antigravityNativeLaunchArgs keeps.
const antigravityNativeEffortFlag = "--effort"

// SetLaunchEffort stages an effort change for the session's NEXT turn
// (session_effort_settings.go); see oneShotNativeManager.SetLaunchEffort.
func (m *AntigravityNativeManager) SetLaunchEffort(id string, effortArgs []string) (string, error) {
	session := m.Get(id)
	if session == nil {
		return "", newEffortChangeError(effortChangeErrSessionNotFound, "antigravity native session %s not found", id)
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	return setNextLaunchArgs(session.status, session.LaunchArgs, &session.nextLaunchArgs, effortArgs, antigravityNativeLaunchArgs, antigravityNativeEffortFlag)
}

func (m *AntigravityNativeManager) Get(id string) *AntigravityNativeSession {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessions[id]
}

func (m *AntigravityNativeManager) ActiveCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.sessions)
}

func (m *AntigravityNativeManager) CleanupStale(maxAge time.Duration) {
	ticker := time.NewTicker(antigravityNativeCleanupInterval)
	defer ticker.Stop()
	for range ticker.C {
		m.endStaleSessions(maxAge)
	}
}

// endStaleSessions ends any session idle for longer than maxAge and publishes
// antigravity_native_ended so the cloud can release reservations. Unlike
// Claude/Codex/Grok (process exit → waitForExit publishes ended), Antigravity
// sessions are logical and End alone does not publish — so GC must emit the
// frame itself using the publisher bound at Start/Send.
func (m *AntigravityNativeManager) endStaleSessions(maxAge time.Duration) {
	endIdleSessions(&m.mu, m.sessions, maxAge,
		func(s *AntigravityNativeSession) (time.Time, int) { return s.StartedAt, 0 },
		m.reapStaleSession)
}

// reapStaleSession ends one idle session and publishes its ended frame.
func (m *AntigravityNativeManager) reapStaleSession(id string, s *AntigravityNativeSession, idle time.Duration) {
	s.mu.Lock()
	workspaceID, uid, publishFn := s.WorkspaceID, s.UID, s.publishFn
	s.mu.Unlock()
	fmt.Printf("%s[antigravity-native] Reaping stale session %s (idle for %v)%s\n", colorYellow, id, idle, colorReset)
	trackTerminalPublishStart()
	defer trackTerminalPublishEnd()
	// errEndStaleSession is withheld for the same reason the `*_end` handler
	// withholds it: the reap raced a replacement Start, so the ID now names
	// a LIVE session and this frame — keyed only by session ID — would be
	// read as its shutdown evidence (Codex P2, round 4). errEndUnconfirmed
	// is withheld because the tombstone was retained and the process may
	// still be alive; the next GC tick retries that one.
	if err := m.End(id); errors.Is(err, errEndUnconfirmed) || errors.Is(err, errEndStaleSession) {
		fmt.Printf("%s[antigravity-native] Stale reap withheld ended frame for %s — %v%s\n",
			colorRed, id, err, colorReset)
		return
	}
	if publishFn == nil {
		return
	}
	// Publish after End so a successful reaping is mirrored to the cloud.
	// Explicit antigravity_native_end still publishes from pubsub.go; this
	// path only covers idle GC when the end command never arrives.
	publishFn(resultMsg{
		ID:          id,
		WorkspaceID: workspaceID,
		UID:         uid,
		Output:      "Antigravity native session expired (stale)",
		Status:      "success",
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		Type:        "antigravity_native_ended",
		SessionID:   id,
		ExitCode:    0,
	})
}

func (m *AntigravityNativeManager) ShutdownAll() {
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

func (m *AntigravityNativeManager) removeSession(id string) {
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
func (m *AntigravityNativeManager) removeSessionIfSame(id string, s *AntigravityNativeSession) bool {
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

func (m *AntigravityNativeManager) publishTurnError(session *AntigravityNativeSession, publishFn PublishFunc, msg string) error {
	return m.publishTurnFailure(session, publishFn, msg, "")
}

// publishTurnFailure publishes one antigravity_native_error frame. category
// is the failure category (antigravity_turn_failure.go), "" for errors outside
// the category table; it rides as the optional failureCategory field, so older
// readers keep reading `output` unchanged.
func (m *AntigravityNativeManager) publishTurnFailure(session *AntigravityNativeSession, publishFn PublishFunc, msg, category string) error {
	seq := int(atomic.AddInt64(&session.seq, 1))
	publishFn(resultMsg{
		ID:          session.ID,
		WorkspaceID: session.WorkspaceID,
		UID:         session.UID,
		Output:      redactAgentSecrets(msg),
		Status:      "error",
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		Type:        "antigravity_native_error",
		BootID:      agentBootID,
		SessionID:   session.ID,
		Seq:         seq,
		// FailureCategory is set only on this frame type.
		FailureCategory: category,
	})
	return fmt.Errorf("%s", msg)
}

// antigravityNativeEnvelopePublishable returns an error when the marshaled
// resultMsg cannot fit in a single Pub/Sub publish (or cannot marshal).
func antigravityNativeEnvelopePublishable(msg resultMsg) error {
	encoded, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("Antigravity response failed to marshal: %w", err)
	}
	if len(encoded) > antigravityNativeMaxPublishSize {
		return fmt.Errorf(
			"Antigravity response marshaled to %d bytes after JSON escaping, exceeding the %d-byte publishable limit",
			len(encoded), antigravityNativeMaxPublishSize,
		)
	}
	return nil
}

/* --------------------------------------------------------------------------
   Arg / env builders
   -------------------------------------------------------------------------- */

// buildAntigravityNativeArgs builds argv for one native-chat turn. The prompt
// is intentionally absent: agy 1.1.15+ reads it as an NDJSON user event from
// stdin. Native ID, when set, is passed via --conversation; --continue is never
// emitted because it can resume an unrelated local conversation.
func buildAntigravityNativeArgs(nativeConversationID string) []string {
	args := []string{"--input-format", "stream-json", "--output-format", "stream-json"}
	if nativeConversationID != "" {
		// Exact-ID resume only — never --continue.
		args = append(args, "--conversation", nativeConversationID)
	}
	return args
}

// buildAntigravityNativeTurnArgs is the whole argv runOneShot spawns for one
// turn: the permission-skipping prefix, the stream-json shape (with
// `--conversation <id>` on a resumed turn), then the START's model and effort
// (antigravityNativeLaunchArgs), which every turn of the session carries — a
// resumed turn and the replay recovery included. Without launch flags it is
// exactly the prefix plus buildAntigravityNativeArgs.
func buildAntigravityNativeTurnArgs(nativeConversationID string, launchArgs []string) []string {
	args := append(antigravityDangerousFlags(), buildAntigravityNativeArgs(nativeConversationID)...)
	return append(args, launchArgs...)
}

// buildAntigravityNativeGateArgs returns the argv shape the approval dialog and
// allowlist gate should match: exactly what runOneShot spawns for a first turn
// (--dangerously-skip-permissions prepended; prompt is on stdin; the START's
// launch flags appended). Kept here so the gate and the real launch never
// drift — a narrowed allowlist must approve the permission-skipping flag it
// will actually run with.
func buildAntigravityNativeGateArgs(launchArgs []string) []string {
	return buildAntigravityNativeTurnArgs("", launchArgs)
}

// antigravityNativeForwardedValuedFlags are the caller flags a native agy start
// forwards — the native path's equivalent of openCodeForwardedValuedFlags and
// museCodeForwardedValuedFlags. `agy --help` (1.5.3): `--model` "Model for the
// current CLI session", `--effort` "Reasoning effort for the current CLI
// session (low|medium|high|xhigh|max)"; shared-constants composes both
// spellings (CLI_AGENT_EFFORT_FLAG_BY_ID). Nothing else in a START reaches a
// native turn: `--conversation` is the manager's (resume arrives only as the
// signed conversationId seed), and every other flag could change what an
// unattended, permission-skipping turn may do.
var antigravityNativeForwardedValuedFlags = map[string]bool{
	"--model":  true,
	"--effort": true,
}

// antigravityNativeLaunchFlags maps each spelling of agy's model and effort
// flags to the one a turn carries (single-dash spellings are folded in first
// by canonicalAntigravityFlag). Every spelling is also in
// antigravityNativeForwardedValuedFlags.
var antigravityNativeLaunchFlags = map[string]string{
	"--model":  "--model",
	"--effort": "--effort",
}

// antigravityNativeLaunchArgs keeps a START's model and effort for every turn
// (selectNativeLaunchArgs) and drops everything else. agy parses with Go's
// flag package, so the single-dash spellings (`-model`, `-effort`) are the
// same flags (canonicalAntigravityFlag).
func antigravityNativeLaunchArgs(startArgs []string) []string {
	return selectNativeLaunchArgs(startArgs, nativeLaunchFlags{
		forwarded: antigravityNativeForwardedValuedFlags,
		canonical: antigravityNativeLaunchFlags,
		order:     []string{"--model", "--effort"},
		valued: func(name string) bool {
			return antigravityValuedFlags[name] || isAntigravityPrintFlag(name)
		},
		normalize: canonicalAntigravityFlag,
	})
}

// antigravityStreamUserMessage returns one protocol-compliant NDJSON input
// line. jsonEscapeString preserves the prompt after JSON decoding while safely
// escaping newlines, quotes, and backslashes.
func antigravityStreamUserMessage(prompt string) string {
	return fmt.Sprintf(`{"event":"user","message":{"content":%s}}`, jsonEscapeString(prompt))
}

// antigravityResultError is an ERROR result's error, so a caller can tell it
// from a stream-contract failure (no result event, invalid JSON). Its Error()
// is the CLI's error text alone.
type antigravityResultError struct{ msg string }

func (e *antigravityResultError) Error() string { return e.msg }

// antigravityStreamResultText extracts the complete current-turn response from
// agy's terminal result event. Step updates are deliberately ignored here: the
// native manager publishes one complete response, matching its prior text-mode
// contract. On an ERROR result the CLI's error is returned as an error so
// runOneShot and Send fail the turn rather than publishing success.
func antigravityStreamResultText(output string) (string, error) {
	if strings.TrimSpace(output) == "" {
		return "", fmt.Errorf("Antigravity stream ended without a result event")
	}

	var resultText string
	var resultErr error
	found := false
	for lineNo, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var event struct {
			Event  string `json:"event"`
			Result *struct {
				Status   string `json:"status"`
				Response string `json:"response"`
				Error    string `json:"error"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			return "", fmt.Errorf("invalid Antigravity stream-json on line %d: %w", lineNo+1, err)
		}
		if event.Event != "result" || event.Result == nil {
			continue
		}
		found = true
		if strings.EqualFold(event.Result.Status, "ERROR") {
			errMsg := strings.TrimSpace(event.Result.Error)
			if errMsg == "" {
				errMsg = "Antigravity turn failed"
			}
			resultErr = &antigravityResultError{msg: errMsg}
			resultText = errMsg
		} else {
			resultText = event.Result.Response
			resultErr = nil
		}
	}
	if !found {
		return "", fmt.Errorf("Antigravity stream ended without a result event")
	}
	if resultErr != nil {
		return resultText, resultErr
	}
	return strings.TrimSpace(resultText), nil
}

// antigravityStreamConversationID returns the conversation agy reports for
// this run on its own stream-json events: the top-level `conversation_id` of
// the `init` event and the `conversation_id` of the terminal `result`. Both
// were read on agy 1.5.8 (2026-11-13), and both named the conversation the
// last_conversations.json scrape then read for the run's folder.
//
// Unlike that scrape, it cannot be misled by another agy that ran in the same
// folder at the same time: each run reports its own id. `step_update` events
// are not read, because a delegated subagent's step can carry the
// subagent's own conversation (agy changelog: `subagent_info`). Returns ""
// when no event names one, when the events disagree, or when the id is not a
// safe `--conversation` argument; the caller then falls back to the scrape.
func antigravityStreamConversationID(output string) string {
	id := ""
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if !strings.Contains(line, `"conversation_id"`) {
			continue
		}
		var event struct {
			Event          string `json:"event"`
			ConversationID string `json:"conversation_id"`
			Result         *struct {
				ConversationID string `json:"conversation_id"`
			} `json:"result"`
		}
		if json.Unmarshal([]byte(line), &event) != nil {
			continue
		}
		reported := ""
		switch {
		case event.Event == "init":
			reported = event.ConversationID
		case event.Event == "result" && event.Result != nil:
			reported = event.Result.ConversationID
		}
		if reported == "" {
			continue
		}
		if id != "" && id != reported {
			return ""
		}
		id = reported
	}
	if !isValidCliConversationID(id) {
		return ""
	}
	return id
}

// antigravityDangerousFlags is the prefix runOneShot prepends before the
// per-turn argv. Centralised so the gate and the launch stay in lockstep.
func antigravityDangerousFlags() []string {
	return []string{"--dangerously-skip-permissions"}
}

func sanitizeAntigravityEnv(env []string) []string {
	// Strip unrelated provider credentials that might leak into child tools.
	// agy is Google's CLI and needs none of these; native turns run with
	// `--dangerously-skip-permissions`, so any inherited token is readable by
	// whatever tool Antigravity spawns for a remote prompt. Deny whole provider
	// prefixes (not just `*_API_KEY`) so OAuth/session tokens are covered too —
	// e.g. CLAUDE_CODE_OAUTH_TOKEN and ANTHROPIC_AUTH_TOKEN — matching the
	// CLAUDE_/prefix sweep the codex/grok launch paths already apply.
	// Compare case-insensitively: Windows and some shells export mixed/lower
	// names (OpenAI_API_KEY, anthropic_api_key) that would otherwise survive.
	denyPrefixes := []string{
		"CLAUDECODE=",
		"CLAUDE_",    // CLAUDE_CODE_OAUTH_TOKEN, CLAUDE_API_KEY, …
		"ANTHROPIC_", // ANTHROPIC_API_KEY, ANTHROPIC_AUTH_TOKEN
		"OPENAI_",    // OPENAI_API_KEY, …
		"XAI_",       // XAI_API_KEY
		"CODEX_",     // CODEX_API_KEY, CODEX_IDE_*
	}
	out := make([]string, 0, len(env))
	for _, e := range env {
		upper := strings.ToUpper(e)
		deny := false
		for _, p := range denyPrefixes {
			if strings.HasPrefix(upper, p) {
				deny = true
				break
			}
		}
		if !deny {
			out = append(out, e)
		}
	}
	return out
}

/* --------------------------------------------------------------------------
   Capability probe + native ID capture
   -------------------------------------------------------------------------- */

// semverRe extracts a major.minor.patch triple from arbitrary --version
// output. Shared by every capability probe that gates on a version floor.
var semverRe = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// Capability probe cache — avoids spawning `agy --version` on every Start.
var (
	antigravityCapabilityMu      sync.Mutex
	antigravityCapabilityOK      bool
	antigravityCapabilityChecked time.Time
	antigravityCapabilityErr     error
	// antigravityCapabilityVer is the version the last successful probe read.
	antigravityCapabilityVer string
)

// antigravityCapabilityVersion is agy's version from the cached capability
// probe ("" when it was never read). Never spawns.
func antigravityCapabilityVersion() string {
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	return antigravityCapabilityVer
}

func probeAntigravityNativeCapability() error {
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	if antigravityCapabilityOK && time.Since(antigravityCapabilityChecked) < antigravityCapabilityCacheTTL {
		return nil
	}
	// Negative cache is short-lived so installing/auth-fixing agy recovers quickly.
	if !antigravityCapabilityOK && antigravityCapabilityErr != nil &&
		time.Since(antigravityCapabilityChecked) < 30*time.Second {
		return antigravityCapabilityErr
	}

	ver, err := probeAntigravityNativeCapabilityUncached()
	antigravityCapabilityChecked = time.Now()
	if ver != "" {
		antigravityCapabilityVer = ver
	}
	if err != nil {
		antigravityCapabilityOK = false
		antigravityCapabilityErr = err
		return err
	}
	antigravityCapabilityOK = true
	antigravityCapabilityErr = nil
	return nil
}

func probeAntigravityNativeCapabilityUncached() (string, error) {
	executable := resolveExecutable("agy")
	if executable == "" {
		// Still try bare name — may be on PATH at spawn time.
		executable = "agy"
	}
	cmd := exec.Command(executable, "--version")
	hideWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		// Some builds print version to stdout with exit 0 only via bare invoke.
		cmd2 := exec.Command(executable, "version")
		hideWindow(cmd2)
		out2, err2 := cmd2.CombinedOutput()
		if err2 != nil {
			return "", fmt.Errorf("Antigravity CLI not found or not runnable: install agy ≥ %s", antigravityNativeMinVersion)
		}
		out = out2
	}
	ver := strings.TrimSpace(string(out))
	if ver == "" {
		// Empty but successful version probe — accept (rare builds).
		return "", nil
	}
	m := semverRe.FindStringSubmatch(ver)
	if m == nil {
		// Unknown version format — fail closed for native chat.
		return "", fmt.Errorf("unsupported Antigravity CLI version %q (need ≥ %s)", ver, antigravityNativeMinVersion)
	}
	if compareSemver(m[0], antigravityNativeMinVersion) < 0 {
		return m[0], fmt.Errorf("Antigravity CLI %s is below minimum %s for native chat", m[0], antigravityNativeMinVersion)
	}
	return m[0], nil
}

// compareSemver returns -1/0/1 for a < b / a == b / a > b (major.minor.patch).
func compareSemver(a, b string) int {
	pa := semverRe.FindStringSubmatch(a)
	pb := semverRe.FindStringSubmatch(b)
	if pa == nil || pb == nil {
		return strings.Compare(a, b)
	}
	for i := 1; i <= 3; i++ {
		var ai, bi int
		fmt.Sscanf(pa[i], "%d", &ai)
		fmt.Sscanf(pb[i], "%d", &bi)
		if ai < bi {
			return -1
		}
		if ai > bi {
			return 1
		}
	}
	return 0
}

func antigravityHomeBase() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity-cli")
}

func listAntigravityConversationIDs() map[string]struct{} {
	out := make(map[string]struct{})
	base := antigravityHomeBase()
	if base == "" {
		return out
	}
	dir := filepath.Join(base, "conversations")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".db") && !strings.Contains(name, "-shm") && !strings.Contains(name, "-wal") {
			id := strings.TrimSuffix(name, ".db")
			out[id] = struct{}{}
		}
	}
	return out
}

// antigravityNewConversationIDs returns the set of conversation DB IDs that
// exist now but were absent from the pre-run snapshot. Used to detect whether a
// captured cwd-mapped ID is unambiguously the single conversation created by our
// run (vs a concurrent local TUI / other-cwd session that also wrote a DB).
func antigravityNewConversationIDs(beforeIDs map[string]struct{}) map[string]struct{} {
	newIDs := make(map[string]struct{})
	for id := range listAntigravityConversationIDs() {
		if _, existed := beforeIDs[id]; !existed {
			newIDs[id] = struct{}{}
		}
	}
	return newIDs
}

func captureAntigravityNativeID(cwd string, beforeIDs map[string]struct{}) string {
	base := antigravityHomeBase()

	// When a before-snapshot is available (normal first-turn path), only accept
	// conversation IDs that appeared after the snapshot AND are mapped to this
	// cwd in last_conversations.json. Never adopt the newest global
	// conversations/*.db: another Antigravity process (local TUI or a second
	// AIExpedite session in a different cwd) can create a DB during the capture
	// window, and resuming that ID would cross-wire conversation state.
	// Same-cwd concurrent first turns are serialized by cwdCaptureLock; if the
	// cwd mapping is missing/stale after the run, return "" so Send uses
	// bounded transcript replay instead of a wrong native ID.
	//
	// cwdCaptureLock only serializes AIExpedite's own same-cwd first turns — it
	// cannot stop a user's local Antigravity TUI (or any other agy process) in
	// the same cwd from creating its own conversation during our capture window.
	// last_conversations.json is last-writer-wins per cwd, so a TUI write after
	// our run would leave lastID pointing at the user's conversation, which is
	// also "new vs beforeIDs". To avoid adopting and later resuming an unrelated
	// local conversation, additionally require that lastID is the ONLY new DB to
	// appear since the pre-run snapshot. If more than one new conversation DB
	// exists, the capture is ambiguous and we fail closed to bounded transcript
	// replay rather than guess.
	if beforeIDs != nil {
		lastID := readAntigravityLastConversationID(base, cwd)
		if lastID != "" {
			if _, existed := beforeIDs[lastID]; !existed {
				if antigravityConversationDBExists(base, lastID) {
					newIDs := antigravityNewConversationIDs(beforeIDs)
					if len(newIDs) == 1 {
						if _, ok := newIDs[lastID]; ok {
							return lastID
						}
					}
				}
			}
		}
		return ""
	}

	// No snapshot (tests / recovery): last_conversations only.
	return readAntigravityLastConversationID(base, cwd)
}

func readAntigravityLastConversationID(base, cwd string) string {
	if base == "" || cwd == "" {
		return ""
	}
	path := filepath.Join(base, "cache", "last_conversations.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var m map[string]string
	if json.Unmarshal(data, &m) != nil {
		return ""
	}
	id := m[cwd]
	if id == "" || !antigravityConversationDBExists(base, id) {
		return ""
	}
	return id
}

func antigravityConversationDBExists(base, id string) bool {
	if base == "" || id == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(base, "conversations", id+".db"))
	return err == nil
}

func looksLikeMissingConversation(stdout, stderr string) bool {
	combined := strings.ToLower(stdout + "\n" + stderr)
	needles := []string{
		"conversation not found",
		"unknown conversation",
		"no such conversation",
		"invalid conversation",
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
   Transcript replay
   -------------------------------------------------------------------------- */

func appendAntigravityTranscript(t []antigravityTurn, role, content string) []antigravityTurn {
	t = append(t, antigravityTurn{Role: role, Content: content, At: time.Now()})
	// Bound by message count.
	if len(t) > antigravityReplayMaxMessages {
		t = t[len(t)-antigravityReplayMaxMessages:]
	}
	// Bound by total chars (drop oldest first, keep current turn).
	for totalChars(t) > antigravityReplayMaxChars && len(t) > 2 {
		t = t[1:]
	}
	return t
}

func totalChars(t []antigravityTurn) int {
	n := 0
	for _, x := range t {
		n += len(x.Content)
	}
	return n
}

// antigravityTurnPrompt decides what text a turn sends. A turn with a known
// native conversation ID (native resume) or a brand-new conversation (no prior
// history) sends the bare prompt. When there is prior history but no resumable
// native ID — capture failed on an earlier turn, or the CLI never emitted one —
// it sends the bounded transcript replay so the follow-up keeps context instead
// of silently becoming stateless. replay reports whether replay was used.
func antigravityTurnPrompt(nativeID string, transcript []antigravityTurn, newUserText string) (prompt string, replay bool) {
	if nativeID == "" && len(transcript) > 0 {
		return buildAntigravityReplayPrompt(transcript, newUserText), true
	}
	return newUserText, false
}

func buildAntigravityReplayPrompt(transcript []antigravityTurn, newUserText string) string {
	const preamble = "You are continuing an AIExpedite Antigravity Chat conversation after native resume failed. " +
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

	// Current turn is never truncated. Tail-slicing the whole body could drop
	// the leading bytes of "User: <new prompt>" when that turn is close to the
	// send limit, silently changing the request Antigravity sees.
	final := "User: " + newUserText + "\n"
	budget := antigravityNativeMaxPromptBytes - len(preamble)
	if budget < 0 {
		budget = 0
	}

	// If preamble + current turn alone cannot fit the send limit, return that
	// oversized prompt so Send / recovery fail closed instead of rewriting the
	// user request. (Raw Send already rejects bare prompts at the configured
	// memory bound; preamble overhead can still push a near-limit prompt over.)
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

/* --------------------------------------------------------------------------
   Helpers
   -------------------------------------------------------------------------- */

type limitedBuffer struct {
	b     strings.Builder
	limit int
	trunc bool
}

func captureLimited(r io.Reader, limit int) *limitedBuffer {
	lb := &limitedBuffer{limit: limit}
	// Byte-oriented read (not line Scanner): stream-json events may contain long
	// lines; Scanner would reject oversized tokens.
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			remaining := limit - lb.b.Len()
			if remaining <= 0 {
				lb.trunc = true
				// Drain the rest so the child does not block on a full pipe
				// (which would deadlock cmd.Wait).
				_, _ = io.Copy(io.Discard, r)
				return lb
			}
			if n > remaining {
				lb.b.Write(buf[:remaining])
				lb.trunc = true
				_, _ = io.Copy(io.Discard, r)
				return lb
			}
			lb.b.Write(buf[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
	}
	return lb
}

func isAntigravityNativeCommand(t string) bool {
	switch t {
	case "antigravity_native_start", "antigravity_native_send", "antigravity_native_end":
		return true
	}
	return false
}
