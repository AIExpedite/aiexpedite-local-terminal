// File: session.go
// -----------------------------------------------------------------------------
// SessionManager manages long-lived interactive CLI agent sessions (claude,
// codex).  Each session holds a process with stdin/stdout/stderr pipes.
// Output is streamed back via a publish function, and stdin input can be sent
// by session ID.
// -----------------------------------------------------------------------------

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

/* --------------------------------------------------------------------------
   Constants
   -------------------------------------------------------------------------- */

const (
	// sessionMaxLifetime is how long a session may go without activity before
	// cleanup ends it (session_lifetime.go). A session in use has no age limit
	// beyond its own TimeoutMs.
	sessionMaxLifetime = 6 * time.Hour

	// sessionCleanupInterval is how often the cleanup goroutine runs
	sessionCleanupInterval = 60 * time.Second

	// streamBatchInterval is how often output is batched and published
	streamBatchInterval = 200 * time.Millisecond

	// gracefulShutdownTimeout is how long to wait after interrupt before force killing
	gracefulShutdownTimeout = 5 * time.Second

	// sessionStreamDrainTimeout is how long waitForExit waits for the scanner
	// goroutines to reach EOF and drain the pipe buffer after the child exits
	// before force-closing the owned read ends to unblock a wedged scanner
	// (e.g. a lingering Windows pipe handle). Mirrors the Claude/Grok/Codex
	// native managers' drain timeouts.
	sessionStreamDrainTimeout = 30 * time.Second
)

/* --------------------------------------------------------------------------
   CLISession — one interactive CLI agent process
   -------------------------------------------------------------------------- */

// CLISession represents a single interactive CLI agent process with
// bidirectional I/O pipes and streaming output.
type CLISession struct {
	ID      string
	Command string // "claude", "codex"
	Process *exec.Cmd
	Stdin   io.WriteCloser
	// stdinMu serializes writes to Stdin, and the closes that retire it.
	//
	// A CLI's stdin is one pipe with several writers: the initial prompt
	// (deliverInitialPrompt) and every follow-up turn (SendInputAccepting).
	// A prompt larger than PIPE_BUF — 4 KiB on Linux, and claude kickoff
	// briefs run to hundreds of KB — is delivered as MULTIPLE non-atomic
	// writes, so an interleaved turn splices its NDJSON envelope inside
	// another line and the child receives two corrupt JSON objects instead
	// of two valid turns.
	//
	// This cannot be `mu`: readOutputStream takes that several times per
	// output event, so holding it across a large stdin write would stall
	// output processing for the duration. stdinMu is therefore always the
	// INNERMOST lock — taken after `mu` where both are needed, and never
	// held while acquiring `mu` or sm.mu.
	stdinMu   sync.Mutex
	Stdout    io.ReadCloser
	Stderr    io.ReadCloser
	StartedAt time.Time
	Status    string // "running" | "waiting_input" | "ended"
	ExitCode  int
	Seq       int64 // atomic sequence counter for output ordering

	// Metadata for result messages
	WorkspaceID string
	UID         string
	TimeoutMs   int64 // Per-session timeout in ms (0 = no timeout, use stale cleanup)

	// readOnly: the session was started in its ENFORCED read-only mode
	// (readonly_session.go). Set once at start. Such a session reviews
	// untrusted content, so it is never a caller of cross-session messaging
	// (agent_messaging_endpoint.go).
	readOnly bool

	// promptFile is the path to a temp file holding grok's prompt, set when
	// rewriteGrokPromptToFile relocated the argv `-p <prompt>` pair to
	// `--prompt-file <path>` to dodge the Windows command-line-length cap.
	// Empty for every other command (and for grok subcommand carve-outs).
	// Removed exactly once after the process exits (see waitForExit).
	promptFile string

	// isolatedGrokHome is set only for the authenticated maintenance-smoke
	// control path. It runs with copied login state plus a minimal
	// MCP-disabled config rather than inheriting plugins/MCPs from the user's
	// real GROK_HOME. waitForExit persists only the normalized billing snapshot
	// to persistentGrokHome, then removes the isolated directory.
	isolatedGrokHome   string
	persistentGrokHome string

	// grokProducerContested freezes, from the credential surface the managed
	// child was spawned with, whether it may bill an account the copied login
	// does not name. waitForExit refuses to merge the billing snapshot when it
	// is set — the billing twin of the notice scope's refusal below.
	grokProducerContested bool

	// grokLimitNoticeScope is the account this session's Grok limit notices may
	// be cached under, frozen at spawn. Zero value for every non-Grok command
	// and for a Grok run whose producer is contested — captureGrokUsageLimitLine
	// then caches nothing rather than filing one account's limit under another's.
	grokLimitNoticeScope grokLimitNoticeScope

	// antigravityManagedStream is true only when StartSession shaped this
	// invocation into agy's managed stream-json protocol. Raw diagnostics such
	// as `agy --version` also use the pipe reader, but legitimately exit without
	// a terminal result event and must retain their process exit code.
	antigravityManagedStream bool

	// antigravityQuotaHandled: this managed agy turn already published its
	// quota notice and had its retry loop stopped (antigravity_quota_notice.go).
	// Guarded by mu.
	antigravityQuotaHandled bool

	// cliConversationID is the one-shot CLI's OWN conversation id (agy
	// `conversation_id` / OpenCode `sessionID`), captured off its JSON stream so
	// a follow-up can resume the exact conversation in a new process.
	// cliConversationPublished records that a stream frame already carried it.
	// Both guarded by mu. See cli_conversation_resume.go.
	cliConversationID        string
	cliConversationPublished bool

	// quotaCapture is the run-scoped Antigravity capture armed at spawn
	// (cliagent_usage_antigravity_capture.go), holding the child's PID. For a
	// command that is not agy it is nil, whose methods are no-ops, so this
	// path holds no per-command condition of its own. waitForExit finishes it
	// exactly once, immediately after the process is reaped, so the poller's
	// final read — and its tail window — still happen while the language
	// server's loopback socket may answer.
	quotaCapture *antigravityRunCapture

	// finishGrokBillingAttribution releases the run-scoped Grok attribution
	// keeper armed at spawn (cliagent_ratelimit_grok.go). Set only for a DIRECT
	// Grok run; nil for a maintenance smoke (its child logs into the isolated
	// home) and for every other command. waitForExit calls it exactly once, once
	// the process is reaped — after that the run writes no further records, so
	// there is nothing left to keep attributed.
	finishGrokBillingAttribution func()

	// deferredStdinClose marks a one-shot, stdin-fed CLI (codex, opencode) that
	// was started with NO prompt — the chat-direct flow opens the session
	// eagerly and delivers the first message later via SendInput. Stdin is left
	// open at start (see shouldCloseStdinAfterStart) and closed by SendInput
	// immediately after the first prompt is written, giving the child its
	// prompt + EOF in the order `codex exec` and `opencode run` both require.
	// Reset to false once the pipe is closed so a second SendInput doesn't
	// double-close.
	//
	// Membership is DERIVED from the CLI's stdin envelope
	// (isOneShotStdinPromptFormat over stdinPromptFormat), never from a
	// per-command test: OpenCode joined this flow the moment its prompt left
	// argv, and a hand-listed set would have left its promptless sessions
	// hanging on a pipe nothing ever closes.
	deferredStdinClose bool

	// turnSettled is true only while the LAST stream line this session produced
	// was a terminal claude `result`. Set at the result branch in
	// readOutputStream and cleared by the next line, so waitForExit can tell "the
	// turn completed and the child then exited" — already covered by the
	// utilization probe the result branch fired — from "the child died mid-turn",
	// where nothing has probed for the quota that turn spent. Atomic because the
	// stream reader writes it and waitForExit reads it.
	turnSettled atomic.Bool

	// codexUsageFloorMs is the floor a codex session's utilization run is
	// measured against — the moment its prompt was DELIVERED to the child
	// (armCodexUsageRun). Zero until then: a stdin-fed session started without
	// a prompt (deferredStdinClose) only waits for its first SendInput, so a
	// floor armed at start would let telemetry from some other run during that
	// wait pass as this session's reading, and closing the session before any
	// prompt arrived would settle a run that never happened into a debt no
	// telemetry can pay. codexUsageSettled is set once the armed run has been
	// handed to codexUsageRunSettled — on its first terminal event
	// (turn.completed / thread.completed) or, failing that, on exit — so a run
	// is settled exactly once. Unlike turnSettled it is not cleared per line:
	// codex emits BOTH terminal events for one turn. Only a delivered
	// follow-up turn (SendInput) re-arms it.
	codexUsageFloorMs atomic.Int64
	// codexCaptureVersion is the Codex build this child was launched from
	// (codexCaptureVersionForLaunch), pinned at spawn. Its telemetry is stamped
	// with it, not with whatever build a gather publishes after an upgrade the
	// running child never picked up.
	codexCaptureVersion string
	codexUsageSettled   atomic.Bool

	// grokUsageFloorMs is the run floor a credit-spending grok session armed
	// before its child spawned (armGrokUsageRunFloor; 0 for every other
	// session and for grok subcommand carve-outs). grokUsageSettled makes the
	// exit settle it exactly once.
	grokUsageFloorMs atomic.Int64
	grokUsageSettled atomic.Bool

	// openCodeUsageRun accumulates an OpenCode session's step usage, armed when
	// its child spawned (nil for every other command). openCodeUsageSettled
	// makes the earlier of its terminal event and its exit settle it exactly
	// once (cliagent_usage_opencode_freshness.go).
	openCodeUsageRun     *openCodeUsageRun
	openCodeUsageSettled atomic.Bool
	// openCodeResumeSessionID is the session a resumed OpenCode turn was
	// launched into (`--session`), so a turn that ends before its stream names
	// the session can still be exported. "" for a fresh turn.
	openCodeResumeSessionID string

	// museCodeRunUsage files a `muse exec --json` run's allowance record under
	// the account its child was spawned with (cliagent_usage_musecode_run.go),
	// pinned before the spawn. Nil for every other command, whose Line is a
	// no-op, so the stream reader holds no per-command condition for it.
	museCodeRunUsage *museCodeRunUsageCapture

	// firstRealFrame is closed exactly once (via firstRealFrameOnce) the moment
	// a claude session emits its first genuine assistant output — a stream-json
	// text/thinking delta or a tool_use. The claude no-output watchdog
	// (watchClaudeFirstFrame) blocks on it to tell a healthy (if slow) session
	// apart from one that launched, emitted only its `system/init`, and then
	// stalled — the signature of a Claude Code that is not signed in on the
	// terminal computer. Created for every session; only claude arms the
	// watchdog and only claude signals it.
	firstRealFrame     chan struct{}
	firstRealFrameOnce sync.Once

	// startAck is closed once this session's START has been acknowledged to
	// the server — after session_started is published, or after the start
	// failed and session_error went out instead. waitForExit waits on it
	// before publishing session_ended.
	//
	// sm.mu used to provide this ordering as a side effect: the publish of
	// session_started happens after StartSession RETURNS, so while the
	// manager lock was held for the whole of StartSession nothing could
	// publish a terminal frame first. Releasing it early (so a tray Quit's
	// snapshot cannot be starved by a wedged stdin write) removed that, and a
	// child which exits during the initial prompt delivery — one rejecting a
	// large prompt, say — then races: the terminal publish runs on its own
	// goroutine, so session_ended can arrive FIRST and the later
	// session_started makes the server treat an already-dead session as live.
	//
	// Waiting is bounded (startAckWaitBudget). A start that never
	// acknowledges must not strand the terminal frame, because the server
	// releases its fence on that frame.
	startAck     chan struct{}
	startAckOnce sync.Once
	// startAckExpected is true only when the caller that started this session
	// undertook to answer the start (SessionManager.ExpectStartAck). The
	// terminal frame waits for the acknowledgement only then.
	//
	// The discriminator is deliberately "will anyone answer" rather than "has
	// the start returned". Returning is not publishing — that confusion is
	// what made an earlier `defer MarkStartAcknowledged()` defeat the barrier
	// it was meant to hold. And the twelve test files that drive a real start
	// with no Pub/Sub handler never answer at all, so without this they each
	// paid the whole backstop: 130 seconds of suite time, and one timing test
	// pushed over its budget under load.
	startAckExpected bool

	// claudeWatchdogOnce guards the no-output watchdog goroutine so it is armed
	// at most once per claude session. The arm point is deferred to the moment
	// a prompt is actually delivered to claude (StartSession's initial stdin
	// write, or the first SendInput on a session opened without an initial
	// prompt) — arming at process start would kill the supported no-initial-
	// prompt flow (chat-direct/session.sendInput) where claude legitimately
	// sits idle until the first SendInput lands.
	claudeWatchdogOnce sync.Once
	// publishFn is captured at StartSession so deferred arming from SendInput
	// can publish the fail-fast error frame without threading it through.
	publishFn PublishFunc

	mu sync.Mutex
	// processExited closes immediately after Process.Wait returns. done closes
	// only after stream producers and their publishes drain; EndSession waits on
	// the former while the watcher retains the ID through terminal publication.
	processExited chan struct{}
	done          chan struct{}
	// killUnconfirmed marks a session whose EndSession escalated to Kill and
	// then timed out waiting for the exit watcher. The session is RETAINED as
	// a tombstone (see end_confirm.go): only probeProcessGone may convert it
	// into the "not found" absence answer the server frees a device on.
	killUnconfirmed bool
	streamDone      chan struct{} // closed when stdout/stderr and stream publishes finish
	// terminalPublishState reserves this session's ID while its session_ended
	// frame is in flight — see end_confirm.go.
	terminalPublishState
	// sessionLifetime holds the last activity (the idle limit counts from it)
	// and whether End stopped this session — see session_lifetime.go.
	sessionLifetime
}

// claudeFirstFrameTimeout bounds how long a freshly-started claude session may
// go without producing any real assistant output before the watchdog assumes
// it is not signed in (or wedged at startup) and kills it. Generous on purpose:
// a healthy claude streams a thinking/text delta well inside this window even
// on a large repo, so the only sessions this catches are ones that emit nothing
// but their `system/init`. Mirrors the grok ACP first-frame watchdog.
const claudeFirstFrameTimeout = 120 * time.Second

// signalFirstRealFrame marks that this session has produced genuine assistant
// output, disarming the no-output watchdog. Idempotent and nil-safe.
func (s *CLISession) signalFirstRealFrame() {
	if s.firstRealFrame == nil {
		return
	}
	s.firstRealFrameOnce.Do(func() { close(s.firstRealFrame) })
}

/* --------------------------------------------------------------------------
   SessionManager — manages all active sessions
   -------------------------------------------------------------------------- */

// SessionManager tracks and manages active interactive CLI sessions.
type SessionManager struct {
	sessions map[string]*CLISession
	mu       sync.RWMutex

	// expectStartAck holds the session ids whose starter undertook to publish
	// an answer. Its own mutex, NOT sm.mu: startSession holds sm.mu while it
	// consumes an entry, and the Pub/Sub handler records one just before
	// calling in, so sharing the manager lock would order these two against
	// each other for no reason.
	expectStartAckMu sync.Mutex
	expectStartAck   map[string]bool
	Config           *Config // Config for file upload settings
	// closed is set by ShutdownAllSessionsWithin in the SAME hold of mu that
	// takes the teardown snapshot, and is never cleared — this process is
	// exiting. startSession refuses while it is set, so no child can be
	// spawned after the snapshot that decides which children get ended: such a
	// child appears in no snapshot and, on macOS and Linux, in no containment
	// either (process_ownership_unix.go has no kill-on-close Job Object), so it
	// would outlive the agent as exactly the orphan teardown exists to remove.
	closed bool
}

// errSessionManagerClosed is what every StartSession variant returns once the
// shutdown snapshot has closed the manager to new starts. A session_start that
// lost the race with a tray Quit gets a clean refusal — it never panics, never
// hangs, and never leaves a child behind — and the caller reports it like any
// other start failure on a device that is going offline.
var errSessionManagerClosed = errors.New("session manager is shutting down")

// NewSessionManager creates a new SessionManager.
func NewSessionManager(cfg *Config) *SessionManager {
	return &SessionManager{
		sessions: make(map[string]*CLISession),
		Config:   cfg,
	}
}

// PublishFunc is the callback signature for publishing result messages.
type PublishFunc func(res resultMsg)

/* --------------------------------------------------------------------------
   StartSession — spawn a new interactive CLI process
   -------------------------------------------------------------------------- */

// StartSession creates and starts a new interactive CLI session. The process
// is spawned with stdin/stdout/stderr pipes and output is streamed via publishFn.
func (sm *SessionManager) StartSession(id, command string, args []string, cwd, workspaceID, uid string, timeoutMs int64, tty bool, publishFn PublishFunc) error {
	return sm.StartSessionResuming(id, command, args, cwd, workspaceID, uid, timeoutMs, tty, "", publishFn)
}

// StartSessionResuming is StartSession with an exact conversation-resume seed:
// a non-empty resumeConversationID (the SIGNED `conversationId` wire field) makes
// a one-shot CLI start reattach to that conversation instead of opening a new
// one. Empty is an ordinary start. See cli_conversation_resume.go.
func (sm *SessionManager) StartSessionResuming(id, command string, args []string, cwd, workspaceID, uid string, timeoutMs int64, tty bool, resumeConversationID string, publishFn PublishFunc) error {
	return sm.startSession(id, command, args, cwd, workspaceID, uid, timeoutMs, tty, resumeConversationID, false, "", publishFn)
}

// StartSessionResumingWithPermission is StartSessionResuming with the START's
// SIGNED `permissionMode` (permission_modes.go). Empty keeps today's argv
// exactly; a coding agent's level is applied to its argv, and a level that
// asks on a launch that cannot ask is refused
// (CODING_AGENT_PERMISSION_NO_APPROVAL_CHANNEL).
func (sm *SessionManager) StartSessionResumingWithPermission(id, command string, args []string, cwd, workspaceID, uid string, timeoutMs int64, tty bool, resumeConversationID, permissionMode string, publishFn PublishFunc) error {
	return sm.startSession(id, command, args, cwd, workspaceID, uid, timeoutMs, tty, resumeConversationID, false, permissionMode, publishFn)
}

// StartSessionReadOnly starts `claude` or `codex` in its ENFORCED read-only
// mode (readonly_session.go): the fixed read-only argv (the caller keeps only
// its model / effort), an executable resolved through this agent's PATH that
// must lie outside cwd, and NoDefaultCurrentDirectoryInExePath in the child's
// environment. Never under a TTY and never a resume. A refusal is a
// *readOnlySessionError (TERMINAL_READ_ONLY_UNSUPPORTED on the wire).
func (sm *SessionManager) StartSessionReadOnly(id, command string, args []string, cwd, workspaceID, uid string, timeoutMs int64, publishFn PublishFunc) error {
	return sm.startSession(id, command, args, cwd, workspaceID, uid, timeoutMs, false, "", true, "", publishFn)
}

// startSession is the one spawn path behind StartSessionResuming and
// StartSessionReadOnly. readOnly changes exactly three things — the argv
// builder, the executable check, and one child environment variable — and
// re-applies the read-only policy first, so a caller that bypassed the wire
// gate still cannot start a CLI read-only that has no enforced read-only mode.
// reconcileSessionStatusLineHook is the status-line repair a Claude session
// start runs (a package variable so a test can observe that a read-only start
// never does).
var reconcileSessionStatusLineHook = reconcileClaudeStatusLineHookBounded

func (sm *SessionManager) startSession(id, command string, args []string, cwd, workspaceID, uid string, timeoutMs int64, tty bool, resumeConversationID string, readOnly bool, permissionMode string, publishFn PublishFunc) error {
	if readOnly {
		if reason := readOnlySessionStartRefusal(command, tty, resumeConversationID); reason != "" {
			return &readOnlySessionError{reason: reason}
		}
		// A read-only session's fixed shape is stricter than any level: the
		// signed level never changes it.
		permissionMode = ""
	}

	// The coding agent's level on this launch (permission_modes.go), decided
	// before anything is spawned. "" keeps today's argv exactly.
	permissionAgent, permissionAgentName := sessionStartPermissionAgent(command)
	if permissionAgent == "" {
		permissionMode = ""
	}
	var permissionLevel string
	switch permissionAgent {
	case "":
	case claudeCodeCliAgentID:
		permissionLevel = effectivePermissionMode(sm.Config, permissionAgent, permissionMode, claudeBuiltInPermissionMode(args))
	case grokCliAgentID:
		permissionLevel = effectivePermissionMode(sm.Config, permissionAgent, permissionMode, grokBuiltInPermissionMode(sm.Config))
	case codexCliAgentID:
		permissionLevel = effectivePermissionMode(sm.Config, permissionAgent, permissionMode, permissionModeFullAuto)
	default:
		// Antigravity, OpenCode and Muse Code run one-shot here with their
		// approvals off: only full auto can be honoured.
		if err := oneShotPermissionRefusal(sm.Config, permissionAgent, permissionAgentName, permissionMode); err != nil {
			return err
		}
	}

	// Re-verify Claude's status-line hook before launching a claude session. A
	// Claude Code update rewrites settings.json and can drop our `statusLine`,
	// silently stopping the only writer that carries numeric utilization on
	// interactive renders — invisible until someone notices the card frozen.
	// Throttled and mtime-gated (see ensureClaudeStatusLineHookIfStale), so the
	// common case is one Stat.
	//
	// Deliberately OUTSIDE sm.mu, and bounded: Claude's config dir can live on a
	// slow or unreachable filesystem, and a best-effort repair that stalls while
	// holding the manager lock would block every unrelated session operation
	// with it, not just this launch. Same placement as ClaudeNativeManager.Start.
	//
	// Never for a read-only start: the repair WRITES Claude's settings.json and
	// run-end hook in the agent's own config directory, which a read-only
	// review must not touch (it may even sit inside the checkout under review,
	// and the child never sees CLAUDE_CONFIG_DIR to be checked). The review has
	// no use for the status line.
	if isClaudeCommand(command) && !readOnly {
		reconcileSessionStatusLineHook("session")
	}

	// A read-only Claude start probes the installed CLI for its read jail —
	// running it, with a timeout — so that happens here, before the manager
	// lock; under the lock only the cached verdict is read.
	if readOnly && command == readOnlyClaudeCommand {
		if err := preflightReadOnlyClaude(command, cwd); err != nil {
			return err
		}
	}

	// OpenCode 2 reads the effort inside `--model provider/model#variant` and
	// refuses `--variant` (opencode_variant.go). What that needs from the
	// installed OpenCode, its version and a named model's variants, is read
	// here, before the manager lock: the model list comes from a child
	// process. Under the lock the argv is spelled from this reading alone.
	var openCodeEffort openCodeEffortReading
	if isOpenCodeCommand(command) && !readOnly {
		cleaned, _ := extractOpenCodeMaintenanceSmokeControl(args)
		runArgs, _ := buildOpenCodeInteractiveArgs(cleaned)
		openCodeEffort = readOpenCodeEffort(resolveExecutableIn(command, cwd), cwd, runArgs)
	}

	sm.mu.Lock()
	// The manager lock is released EXPLICITLY once this session is registered
	// (unlockManager below, just before the initial prompt is written), so the
	// child's stdin write never happens under it. A child that does not read a
	// prompt larger than its pipe buffer blocks that write, and blocking it
	// under mu starved every other session operation — the shutdown snapshot
	// included, so a tray Quit waited on the wedged child instead of ending it
	// inside sessionShutdownBudget. Every early return between here and there
	// still unlocks through this defer, and the second call is a no-op.
	managerLocked := true
	unlockManager := func() {
		if managerLocked {
			managerLocked = false
			sm.mu.Unlock()
		}
	}
	defer unlockManager()

	// A tray Quit / SIGINT / SIGTERM may already have taken the snapshot that
	// decides which children get ended (ShutdownAllSessionsWithin). Anything
	// starting after it would be in no snapshot and, off Windows, in no
	// containment either, so it is refused rather than spawned. The check is
	// under the SAME mutex as the snapshot, so a session_start racing the Quit
	// either registers before the snapshot — and is ended by it — or lands
	// here. A Pub/Sub callback that passed the offline guard before shutdown
	// and spent time in approval or preflight work is the real case.
	if sm.closed {
		return fmt.Errorf("session %s not started: %w", id, errSessionManagerClosed)
	}

	if _, exists := sm.sessions[id]; exists {
		return fmt.Errorf("session %s already exists", id)
	}

	// The session_start dispatcher derives an explicit AI Expedite control token
	// from the complete signed maintenance contract. Consume it before building
	// Grok's argv so it can never reach the child. An empty --tools value on its
	// own remains an ordinary caller request; it must not silently opt into the
	// smoke's auth/config isolation policy.
	grokMaintenanceSmoke := false
	var grokSmokePrompt string
	if isGrokCommand(command) {
		args, grokMaintenanceSmoke = extractGrokMaintenanceSmokeControl(args)
	}
	if grokMaintenanceSmoke {
		// Validate the signed wire contract before the general Grok builder can
		// strip permission-bypass flags or otherwise normalize unrecognised
		// options. The loader check stays first so its published error can name
		// only the canonical option while redacting every caller-supplied value.
		if arg, ok := grokNoToolsExternalLoaderArg(args); ok {
			return fmt.Errorf("grok maintenance smoke cannot use external-loader or workspace/session option %q", arg)
		}
		prompt, contractErr := validateGrokSmokeRequest(args)
		if contractErr != nil {
			return contractErr
		}
		grokSmokePrompt = prompt
	}

	// OpenCode's legacy signed session_start smoke, mirroring Grok's above: the
	// promoted control token is consumed HERE so it can never reach the child,
	// and the signed WIRE argv is validated against the frozen shapes before the
	// general builder can strip or normalize any of its tokens. A promoted
	// request that does not match fails CLOSED with a fixed error rather than
	// running as an ordinary session; the child argv comes from the ladder
	// below, so `--pure` is consumed by validation and never reaches OpenCode.
	openCodeMaintenanceSmoke := false
	var openCodeSmokePromptText string
	if isOpenCodeCommand(command) {
		args, openCodeMaintenanceSmoke = extractOpenCodeMaintenanceSmokeControl(args)
		if openCodeMaintenanceSmoke {
			prompt, contractErr := validateOpenCodeSmokeRequest(args)
			if contractErr != nil {
				return contractErr
			}
			openCodeSmokePromptText = prompt
		}
	}

	// Build the CLI command with appropriate flags for structured streaming.
	// stdinPrompt is non-empty when the target CLI transports its prompt outside
	// argv (Claude/Antigravity NDJSON, Codex/OpenCode plain stdin).
	antigravityManagedStream := isAntigravityCommand(command) && shouldUseAntigravityManagedStream(args)
	// A maintenance smoke is always fail-closed, regardless of the workspace's
	// ordinary Grok approval preference. This also prevents the builder from
	// injecting --always-approve before the strict child-argv validation below.
	enableGrokAlwaysApprove := !grokMaintenanceSmoke && sm.Config != nil && sm.Config.EnableGrokAlwaysApprove
	if permissionLevel != "" && isGrokCommand(command) {
		// The signed level decides (permission_modes.go): full auto adds
		// --always-approve, ask strips every caller spelling of it.
		enableGrokAlwaysApprove = !grokMaintenanceSmoke && permissionLevel == permissionModeFullAuto
	}
	var cliArgs []string
	var stdinPrompt *string
	if readOnly {
		// The fixed read-only shape; the caller keeps only its model / effort.
		var dropped []string
		var buildErr error
		cliArgs, stdinPrompt, dropped, buildErr = buildReadOnlySessionArgs(command, args)
		if buildErr != nil {
			return buildErr
		}
		if len(dropped) > 0 {
			logSession(id, "%s[session] Read-only %s session %s: dropped caller flags: %s%s\n",
				colorYellow, command, id, strings.Join(dropped, ", "), colorReset)
		}
	} else {
		cliArgs, stdinPrompt = buildInteractiveCLIArgs(command, args, enableGrokAlwaysApprove)
		switch {
		case permissionLevel == "":
		case isClaudeCommand(command):
			permitted, permErr := applyClaudePermissionMode(cliArgs, permissionLevel)
			if permErr != nil {
				return permErr
			}
			cliArgs = permitted
		case isCodexCommand(command):
			cliArgs = applyCodexExecPermissionMode(cliArgs, permissionLevel)
		}
	}
	if openCodeMaintenanceSmoke {
		// The child argv is the LADDER's, never the wire's — the same split
		// that keeps Grok's empty `--tools` operand off its child's command
		// line. The marker prompt rides on the managed stdin pipe, so the nonce
		// never appears in argv or a process listing.
		cliArgs = buildOpenCodeRunArgs(openCodeRunShapeNoSession, "")
		stdinPrompt = &openCodeSmokePromptText
	}

	// Exact conversation resume (one-shot CLIs). Refused rather than ignored when
	// it cannot be honoured: the caller sent only its follow-up text.
	if resumeConversationID != "" {
		seeded, seedErr := applyCliResumeSeed(command, args, cliArgs, resumeConversationID, tty)
		if seedErr != nil {
			return seedErr
		}
		cliArgs = seeded
	}

	// The maintenance smoke (here) and rewriteGrokPromptToFile (below) may
	// create an on-disk prompt temp file. waitForExit owns the eventual
	// removal, but it only runs once proc.Start() has succeeded AND a
	// CLISession has been registered — every pipe/Start error path below this
	// point returns early and would otherwise leak the file. Disarm this defer
	// once the session has taken ownership.
	var promptFile string
	sessionOwnsPromptFile := false
	defer func() {
		if promptFile != "" && !sessionOwnsPromptFile {
			_ = os.Remove(promptFile)
		}
	}()

	// Grok's `--tools` selector filters built-in tools only. An explicitly
	// identified maintenance smoke must also be isolated from user-installed
	// plugins and MCP discovery. Reuse the ACP auth-only home, but omit its
	// persistent conversation-store link: this is a one-shot smoke and must not
	// gain access to unrelated transcripts.
	var isolatedGrokHome, isolatedGrokCwd, persistentGrokHome, executable string
	if grokMaintenanceSmoke {
		// Version overrides are part of every managed Grok config layer. Probe the
		// exact binary that will be spawned, under the same maintenance-only env
		// policy, so pre/post-update smokes evaluate only the patch applicable to
		// their installed version. A missing or ambiguous version fails closed.
		// Relative explicit paths must be absolutized against the caller's cwd
		// here: this path later sets proc.Dir to the isolated workspace, so
		// leaving "./grok" relative would probe and exec a different binary.
		executable = resolveGrokMaintenanceSmokeExecutable(command, cwd)
		grokVersion := grokMaintenanceSmokeVersionProbeFn(executable)
		if normalizeGrokConfigVersion(grokVersion) == "" {
			return fmt.Errorf("grok maintenance smoke cannot safely determine the installed Grok version")
		}
		if preflightErr := detectGrokMaintenanceSmokeSystemConfig(grokVersion); preflightErr != nil {
			return fmt.Errorf("grok maintenance smoke system-config preflight failed: %w", preflightErr)
		}
		persistentGrokHome = grokPersistentHome()
		var isolationErr error
		isolatedGrokHome, isolationErr = setupIsolatedGrokSmokeHomeFrom(persistentGrokHome)
		if isolationErr != nil {
			return fmt.Errorf("grok no-tools isolation setup failed; refusing to spawn with inherited GROK_HOME: %w", isolationErr)
		}
		// Grok also discovers project `.grok/config.toml`, `.mcp.json`, plugins,
		// hooks, rules, and agent files by walking upward from cwd. Keep the
		// maintenance probe in a fresh empty directory under the isolated home so
		// none of the caller's repository-scoped extensions can participate.
		isolatedGrokCwd = filepath.Join(isolatedGrokHome, "workspace")
		if mkdirErr := os.Mkdir(isolatedGrokCwd, 0o700); mkdirErr != nil {
			_ = removeIsolatedGrokHome(isolatedGrokHome)
			isolatedGrokHome = ""
			return fmt.Errorf("grok no-tools working-directory isolation failed; refusing to spawn in caller workspace")
		}
		// The child argv comes from the smoke ladder (grok_argv.go), NOT from the
		// general builder's output above: the signed wire request carries an
		// empty `--tools` operand that a Windows `.cmd` shim re-parse can drop,
		// and the canonical shape has no empty element. The prompt — and the
		// marker it carries — is staged in a 0600 file so it never sits on
		// argv. The rung is the one the `__cli_smoke__` probe already resolved
		// for this exact binary when it has; otherwise this streaming path —
		// which spawns ONE child and cannot walk the ladder — takes the rung
		// the probed version documents, so an older publisher's pre-update
		// smoke against a build that predates the isolation switches is not
		// rejected during option parsing before it can bless the upgrade.
		stagedPrompt, promptErr := writeGrokPromptFile(grokSmokePrompt)
		if promptErr != nil {
			_ = removeIsolatedGrokHome(isolatedGrokHome)
			isolatedGrokHome = ""
			return fmt.Errorf("grok maintenance smoke could not stage its prompt file; refusing to place the prompt on argv")
		}
		promptFile = stagedPrompt
		cliArgs = buildGrokNoToolsSmokeArgs(grokSmokeShapeLadder(executable, grokVersion)[0], promptFile)
		if contractErr := validateGrokSmokeShape(cliArgs); contractErr != nil {
			_ = removeIsolatedGrokHome(isolatedGrokHome)
			isolatedGrokHome = ""
			return contractErr
		}
	}
	isolationOwnedBySession := false
	defer func() {
		if isolatedGrokHome != "" && !isolationOwnedBySession {
			_ = removeIsolatedGrokHome(isolatedGrokHome)
		}
	}()

	if grokMaintenanceSmoke {
		// Subscription-only preflight against the isolated home the child will
		// inherit. Copying auth.json is best-effort, so isolation success is not
		// proof of a usable login. Refuse before spawn so a missing credential
		// reports GROK_NOT_AUTHENTICATED instead of hanging on browser OAuth or
		// collapsing into a protocol/timeout failure.
		authAssessment := assessIsolatedGrokLaunch(isolatedGrokHome, time.Now(), false, "")
		if !authAssessment.Authenticated {
			reason := authAssessment.Reason
			if reason == "" {
				reason = "Grok is not signed in on this computer — run `grok login` on the terminal computer to authenticate."
			}
			logSession(id, "%s[session] Refusing grok maintenance smoke %s: %s (source=%s state=%s)%s\n",
				colorYellow, id, reason, authAssessment.Source, authAssessment.AuthState, colorReset)
			return newGrokAuthError(reason)
		}
	}

	// Muse Code's synthesized prompt is staged to --prompt-file below on every
	// platform, so the CreateProcess cap above does not apply; bound it by the
	// same limit the native chat path enforces instead.
	if isMuseCodeCommand(command) {
		if err := checkMuseCodeLegacyPromptSize(cliArgs); err != nil {
			return err
		}
	}

	// Opt-in PTY path for recognized resident TUI agents (agy/antigravity) that
	// require a real terminal. macOS/Linux only — startPTYSession rejects on
	// Windows (ConPTY deferred). PTY output is merged (stdout+stderr) and
	// normalized before streaming; the JSON-protocol agents and all utilities
	// stay on the pipe path below, so tty is a no-op for anything not on the
	// allowlist. See EXECUTION_LIVENESS_REDESIGN.md → PTY mode.
	if tty && isPTYEligibleCommand(command, args) {
		// Antigravity's PTY path predates its stream-json stdin protocol and
		// startPTYSession has no separate initial-prompt channel. Keep the legacy
		// --print argv shaping for this Unix-only operator path. The normal pipe
		// path (including Windows feature-agent kicks) uses stdin below.
		if isAntigravityCommand(command) {
			cliArgs = buildAntigravityInteractiveArgs(args)
		}
		// The direct-command branch above shapes agy/antigravity into its legacy
		// one-shot `--print --dangerously-skip-permissions <prompt>` form, but
		// a shell-wrapped single-agent payload (`bash -c "agy …"`, how
		// terminal-service ships operator-joined commands) falls through its
		// default branch unshaped — the base command is the shell, not agy. Apply
		// the same shell-payload shaping the execute path (shapePTYExecArgs) uses
		// so the inner agy reaches its non-interactive `--print` path and returns a
		// one-shot result instead of dropping into the interactive TUI and hanging
		// until the prompt timeout. Direct agy argv is already shaped and passes
		// through unchanged (shellDashCPayload only matches a shell -c wrapper).
		ptyArgs := shapeShellWrappedPTYArgs(command, cliArgs)
		return sm.startPTYSession(id, command, ptyArgs, cwd, workspaceID, uid, timeoutMs, publishFn)
	}

	// grok's headless mode takes its prompt on argv (`-p <prompt>`) and does NOT
	// read a piped stdin, so — unlike claude/codex, which route a long
	// prompt through stdinPrompt — a long review brief would blow past the
	// Windows command-line-length cap ("command line too long"). grok accepts
	// `--prompt-file <path>` as a drop-in for `-p <prompt>`, so relocate the
	// prompt into a temp file. promptFile is removed after the process exits.
	// A maintenance smoke already staged its prompt file above.
	if isGrokCommand(command) && !grokMaintenanceSmoke {
		cliArgs, promptFile = rewriteGrokPromptToFile(cliArgs)
	}

	// Resolve executable path
	if executable == "" {
		executable = resolveExecutable(command)
	}
	// A read-only session runs only an absolute, PATH-resolved binary that
	// lives outside its working directory — never one the repository under
	// review supplies.
	if readOnly {
		if err := checkReadOnlyExecutable(command, executable, cwd); err != nil {
			return err
		}
	}

	// Spell the effort for the installed OpenCode from the reading taken
	// before the lock (opencode_variant.go). A maintenance smoke's argv is the
	// ladder's and carries no effort.
	if isOpenCodeCommand(command) && !openCodeMaintenanceSmoke {
		var effortNote string
		cliArgs, effortNote = openCodeEffort.spell(cliArgs)
		if effortNote != "" {
			logSession(id, "%s[session] %s session %s: %s%s\n", colorYellow, command, id, effortNote, colorReset)
		}
	}

	// A synthesized Muse prompt moves to an owner-only `--prompt-file` on every
	// platform: argv is readable through the process list, and a prompt can hold
	// source code or credentials (the native chat path keeps it off argv too).
	// Staging failure refuses the launch rather than falling back to plaintext
	// argv. The Windows `.cmd` shim launch below depends on it as well — cmd.exe
	// has a single expansion pass, so oneShotShimScript refuses an operand
	// holding a quote or a line break, and a prompt routinely holds both.
	if isMuseCodeCommand(command) {
		rewritten, staged, stageErr := rewriteMuseCodePromptToFile(cliArgs)
		if stageErr != nil {
			return fmt.Errorf("muse could not stage its prompt file; refusing to place the prompt on argv: %w", stageErr)
		}
		if staged != "" {
			cliArgs, promptFile = rewritten, staged
		}
	}

	// A Windows `.cmd` / `.bat` launcher (an npm-style `muse.cmd`) cannot be
	// started by CreateProcess directly — the same failure newOneShotCommand
	// fixes on the native chat path. The generic session_start / takeover route
	// resolves that same installation, so shim-launch it the same way.
	museShimLaunch := isMuseCodeCommand(command) && isWindowsShimPath(executable)

	logSession(id, "%s[session] Starting %s session %s: %s %s%s\n",
		colorCyan, command, id, executable, sessionArgsForLog(cliArgs), colorReset)

	proc := exec.Command(executable, cliArgs...)
	hideWindow(proc)
	if isolatedGrokCwd != "" {
		proc.Dir = isolatedGrokCwd
	} else if cwd != "" {
		proc.Dir = cwd
	}

	filtered, strippedVars := prepareClaudeChildEnv(command, os.Environ())
	if isolatedGrokHome != "" {
		// Subscription-only smoke: do not let an inherited API key replace the
		// copied login. HOME/USERPROFILE are isolated too because Grok's Claude,
		// Cursor, and Agents compatibility loaders discover sources outside
		// GROK_HOME under the OS user home.
		filtered = sanitizeGrokMaintenanceSmokeEnv(filtered)
		filtered = setEnvVar(filtered, "GROK_HOME", isolatedGrokHome)
		filtered = setEnvVar(filtered, "HOME", isolatedGrokHome)
		filtered = setEnvVar(filtered, "USERPROFILE", isolatedGrokHome)
		filtered = setEnvVar(filtered, "PWD", isolatedGrokCwd)
	} else if isGrokCommand(command) {
		// Pin a relative GROK_HOME to the same absolute path the attribution
		// marker and the billing reader use; see grokDirectChildHomeOverride.
		if resolved := grokDirectChildHomeOverride(os.Getenv("GROK_HOME")); resolved != "" {
			filtered = setEnvVar(filtered, "GROK_HOME", resolved)
		}
	}
	if readOnly {
		// checkReadOnlyExecutable already resolved this directory (and refused
		// the start if it could not); an error here can only drop more of PATH.
		workDir, _ := readOnlySessionWorkDir(proc.Dir)
		filtered = readOnlyChildEnv(filtered, workDir)
		// The CLI itself writes its sessions and logs: never into the
		// repository under review.
		if err := checkReadOnlyStateDir(command, filtered, workDir); err != nil {
			return err
		}
		// Reads are jailed to the working directory: only by a Claude Code
		// that has the jail (probed by preflightReadOnlyClaude, outside the
		// lock; this reads its verdict for this exact file).
		if command == readOnlyClaudeCommand {
			if err := checkReadOnlyClaudeJailCached(executable); err != nil {
				return err
			}
		}
	}
	proc.Env = filtered
	if grokMaintenanceSmoke {
		// Same launcher the `__cli_smoke__` probe uses (newGrokSmokeCmd): on
		// Windows the npm `grok.cmd` shim cannot be started by CreateProcess
		// directly, so the child is routed through cmd.exe with an explicit
		// command line that carries the two paths in the environment — the
		// version probe above already took that route, and a direct spawn here
		// would fail before the marker exactly as the un-shimmed probe did. A
		// native binary spawns directly, with the env and cwd resolved above.
		// The shim route hands us an intermediate cmd.exe, not grok itself, and
		// this launch supplies a background context — so exec's own Cancel (the
		// tree kill bindGrokShimProcessTree installs) can never fire here.
		// killSessionProcess tree-kills every Windows session, so the shim's
		// Node child goes down with the wrapper.
		proc = newGrokSmokeCmd(context.Background(), grokSmokeLaunch{
			Path:       executable,
			Args:       cliArgs,
			Env:        proc.Env,
			Dir:        proc.Dir,
			PromptFile: promptFile,
		})
	}
	if museShimLaunch {
		// cmd.exe wrapper carrying the shim path and every non-fixed operand in
		// its environment. The wrapper is an intermediate process, not muse
		// itself; killSessionProcess tree-kills Windows sessions, so the shim's
		// child goes down with it.
		shimmed := newOneShotCommand(context.Background(), executable, cliArgs, proc.Env, proc.Dir)
		hideWindow(shimmed)
		proc = shimmed
	}
	if isOpenCodeCommand(command) {
		// Same launcher the `__cli_smoke__` probe and the resident chat path use
		// (newOpenCodeCmd): on Windows the `opencode.cmd` npm shim cannot be
		// started by CreateProcess directly, so the child is routed through
		// cmd.exe with an explicit command line carrying every token in the
		// environment. A direct spawn here failed before the CLI ever parsed a
		// flag — pre- and post-update identically — which is why the maintenance
		// smoke never returned a marker. A native binary spawns directly, with
		// the env and cwd resolved above. The shim route hands us an
		// intermediate cmd.exe and this launch supplies a background context, so
		// exec's own Cancel can never fire here; killSessionProcess tree-kills
		// every Windows session, so the shim's Node child goes down with it.
		// A maintenance smoke also runs with self-update and the terminal title
		// pinned off (openCodeMaintenanceEnvPins); an ordinary session does not.
		launched, launchErr := newOpenCodeCmd(context.Background(), openCodeLaunch{
			Path:        executable,
			Args:        cliArgs,
			Env:         proc.Env,
			Dir:         proc.Dir,
			Maintenance: openCodeMaintenanceSmoke,
		})
		if launchErr != nil {
			return launchErr
		}
		proc = launched
	}
	if len(strippedVars) > 0 {
		logSession(id, "%s[session] Stripped env vars from session %s: %s%s\n",
			colorYellow, id, strings.Join(strippedVars, ", "), colorReset)
	}

	// Headless hardening for NON-resident utility session_start commands.
	// Ordinary orchestrator commands (bash/sh/git/PowerShell/test runners) are
	// dispatched through session_start (terminal.execute.command/runAndWait),
	// NOT the one-shot execute path — so without this a git/editor/credential
	// prompt would escape the captured pipes via /dev/tty and hang until the
	// session timeout. hardenNonAgentCommand applies the authoritative
	// non-interactive git/editor/credential env on top of the sanitized proc.Env
	// prepared above (preserving the stripped CLAUDE_* filtering rather than
	// reverting to os.Environ()), detaches the controlling terminal, and layers
	// the test-runner defaults for recognized runners. Resident CLI agents
	// (claude/codex/gemini/grok/agy) keep their interactive-capable env + stdin.
	// See EXECUTION_LIVENESS_REDESIGN.md → headless hardening.
	utilitySession := !isResidentAgentSessionCommand(command)
	if utilitySession {
		hardenNonAgentCommand(proc, effectiveCommandLine(command, cliArgs))
	}

	// Set up pipes
	stdin, err := proc.StdinPipe()
	if err != nil {
		return fmt.Errorf("failed to create stdin pipe: %w", err)
	}
	// Own the stdout/stderr READ ends ourselves via os.Pipe rather than
	// proc.StdoutPipe()/StderrPipe(). With the exec-owned pipes, Process.Wait()
	// closes the read end the instant the child is reaped — discarding any bytes
	// still buffered in the pipe that the scanner goroutine hasn't read yet.
	// Reaping is independent of draining, so a background Wait() or a fixed
	// grace can't avoid the loss. For a fast one-shot (`sh -c 'printf …'`) the
	// child can exit before the scanner is even scheduled, dropping its entire
	// output — observed as the flaky TestStartSession_UtilityGetsHeadlessGitEnv
	// `streamed=""` failure under -race. Owning the read ends means only the
	// child's exit (closing the write end) produces EOF, so the scanner always
	// drains every byte first; Wait() no longer touches these fds. waitForExit
	// closes them only after the scanner reaches EOF (gated on streamDone), and
	// force-closes early solely to unblock a scanner stuck on a lingering Windows
	// pipe handle after a drain timeout (see its comment).
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		stdin.Close()
		return fmt.Errorf("failed to create stdout pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		stdin.Close()
		stdoutR.Close()
		stdoutW.Close()
		return fmt.Errorf("failed to create stderr pipe: %w", err)
	}
	proc.Stdout = stdoutW
	proc.Stderr = stderrW
	stdout := stdoutR
	stderr := stderrR

	// A DIRECT Grok run writes its billing records into the user's own
	// ~/.grok/logs/unified.jsonl, where the CLI logs no producer identity — so
	// without this the account gate refuses every one of them and the card can
	// never show a fresh observation. Session-scoped and best-effort; no work is
	// added to the per-line streaming path. A maintenance smoke is excluded: its
	// child writes into the isolated home, whose identity is seeded there and
	// merged by persistGrokManagedBillingSnapshot on exit.
	//
	// Must run BEFORE proc.Start(): grokRecordBelongsToCurrentAccount only
	// accepts an identity logged EARLIER in the log than the billing record, and
	// a fast child can write its startup `billing: fetched credits config` line
	// before the parent gets scheduled again. Appending after the spawn would
	// leave attribution — and therefore the whole capture this exists to
	// restore — dependent on that race. Mirrors grok_acp.go, which likewise
	// attributes before it spawns.
	//
	// Session start alone does not hold attribution: the CLI fetches credits for
	// the whole life of the run, and a later identity from a managed exit or an
	// out-of-process `grok login` displaces ours for every record written after
	// it. The keeper armed below re-asserts on a bounded tick until the child is
	// reaped, so displacement costs at most one interval instead of the rest of
	// the session.
	//
	// ARM FIRST, then check. persistGrokManagedBillingSnapshot only carries its
	// repair marker when it can see an armed direct run, so a managed exit
	// landing between a check and a later arm would displace us with no repair
	// and no tick due — and this run's only billing record would be refused.
	// Arming first makes that gap unreachable: a managed merge either sees the
	// arm and re-names us in its own payload, or lands before it and is
	// corrected by the check below (both serialize on the same write lock).
	var finishGrokAttribution func()
	// Frozen here, next to the arm, for the same reason the arm is: the child
	// bills the credentials it is SPAWNED with. A maintenance smoke bills the
	// login copied into its isolated home and a direct run the persistent one —
	// in both cases only while nothing else the child carries contests it.
	var grokLimitScope grokLimitNoticeScope
	var grokProducerContested bool
	// grokUsageContested: the child may bill an account the login it carries
	// does not name, so a live billing read could not pay for this run.
	var grokUsageContested bool
	if isGrokCommand(command) && isolatedGrokHome != "" {
		// From the credential surface the smoke child is SPAWNED with, not the
		// isolated home alone: sanitizeGrokMaintenanceSmokeEnv strips the env
		// credentials, but a system config layer (`/etc/grok/...`) is not
		// redirected by GROK_HOME and can still pin a key for an account the
		// copied login does not name. Caching that account's notice under this
		// fingerprint would show one account's limit on another's card.
		managedLaunch := grokDirectRunLaunch{Env: filtered, Cwd: proc.Dir, Args: cliArgs}
		grokLimitScope = grokManagedRunLimitNoticeScope(managedLaunch, isolatedGrokHome)
		// The SAME verdict gates the billing merge on exit, resolved once from
		// the pre-spawn surface rather than re-derived after the run.
		grokProducerContested = grokManagedRunProducerContested(managedLaunch, isolatedGrokHome)
		grokUsageContested = grokProducerContested
	}
	if isGrokCommand(command) && isolatedGrokHome == "" {
		// The identity is CAPTURED here and re-asserted as-is for the life of the
		// run. The child keeps writing records under the credentials it is spawned
		// with, so re-reading the shared home later — after a `grok login` to
		// another account — would name the new account above this run's records and
		// publish one account's utilization as another's.
		//
		// grokDirectRunBillingIdentity also withholds the cached login entirely
		// when this child carries a credential override (an inherited
		// XAI_API_KEY / provider token, a key pinned in its own argv, or one
		// pinned in the workspace it runs in or the user's real config.toml — a
		// direct session strips none of them, unlike the ACP and
		// maintenance-smoke paths): the records would then be billed to an
		// account we cannot resolve, and naming the login above them publishes
		// one account's spend as another's. It captures the contested sentinel
		// instead, which ARMS as well as writes, so a concurrent honest run is
		// made contested too and the override run's records cannot bind to the
		// marker that run asserts.
		//
		// All three credential sources are handed over together: the child is
		// spawned with `filtered`, starts in the caller's `cwd` (which is what
		// Grok walks upward from for a project `.grok/config.toml`) and runs
		// `cliArgs`, which forwards `--config <key>=value` verbatim.
		//
		// proc.Dir is left empty when the caller named no cwd, and the child
		// then inherits the daemon's — so resolve that here rather than inside
		// the detector, which must never read ambient process state of its own.
		grokChildCwd := cwd
		if grokChildCwd == "" {
			if wd, err := os.Getwd(); err == nil {
				grokChildCwd = wd
			}
		}
		grokLaunch := grokDirectRunLaunch{Env: filtered, Cwd: grokChildCwd, Args: cliArgs}
		grokBase := grokPersistentHome()
		// Normalized HERE, before either use. An unresolved resolution is still
		// a live run whose records nobody may be named for, and the keeper's own
		// normalization only reached the keeper: the marker call below no-ops on
		// an empty identity, so the log kept ending under an EARLIER account's
		// marker and this child's first identity-less billing record bound to
		// it. One value, armed and written.
		directIdentity := grokArmableBillingIdentity(grokDirectRunBillingIdentity(grokLaunch, grokBase))
		finishGrokAttribution = startGrokBillingAttributionKeeper(directIdentity)
		// Names the identity the keeper was ARMED with, never a re-resolution of
		// the same credentials: the sources it reads (the auth cache, config
		// layers, the repository) can change between the two calls, and a marker
		// that disagreed with the arm would be reasserted back to the stale
		// account on the keeper's next tick. One decision, used twice.
		ensureGrokBillingIdentityNamed(grokBase, directIdentity)
		// Same single decision, third use: a contested arm caches no notice.
		grokLimitScope = grokDirectRunLimitNoticeScope(directIdentity, grokBase)
		// Fourth use: an override (or unresolved) run owes the login no read.
		grokUsageContested = strings.EqualFold(directIdentity, grokContestedBillingIdentity)
	}

	// Pinned BEFORE the spawn, never read from the struct literal below. A
	// gather that publishes a newer build in the window between Start() and that
	// literal would credit this child's whole lifetime of telemetry to a binary
	// it is not running, which also clears the capture-drift signal the new
	// build should still be raising. Confirmed again once the child exists: an
	// installer holds none of our locks, so the file can also be replaced
	// between this pin and Start().
	codexCaptureVersionPin := codexCaptureVersionPinForLaunch(command, executable)

	// A grok turn (the managed `-p` path or a maintenance smoke) spends
	// credits and logs no number of its own, so it owes one live billing read
	// when it ends (cliagent_usage_grok_freshness.go). Subcommand carve-outs
	// (`grok login`, `grok models`) spend nothing, and a run whose credentials
	// are contested is billed to an account the read cannot reach.
	var grokUsageFloor time.Time
	if isGrokCommand(command) && !grokUsageContested && (isolatedGrokHome != "" || isManagedGrokPromptArgv(cliArgs)) {
		grokUsageFloor = armGrokUsageRunFloorFor(time.Now(), isolatedGrokHome)
	}

	// An OpenCode turn's spend is owed from its spawn; its step_finish frames
	// pay it (cliagent_usage_opencode_freshness.go).
	var openCodeUsage *openCodeUsageRun
	var openCodeResumeSessionID string
	if isOpenCodeCommand(command) {
		openCodeUsage = armOpenCodeUsageRunForExecutable(executable, proc.Dir)
		// A resumed turn's session is known before any frame: record it on the
		// armed debt now, so a crash before the stream names it stays payable.
		if isValidOpenCodeSessionID(resumeConversationID) {
			openCodeResumeSessionID = resumeConversationID
			openCodeUsage.persistSessionIDAsync(openCodeResumeSessionID)
		}
	}

	// A Muse run's allowance record belongs to the account its child is
	// spawned with, so that account is pinned here, before the spawn, and not
	// read again when the record arrives (cliagent_usage_musecode_run.go).
	var museRunUsage *museCodeRunUsageCapture
	if isMuseCodeCommand(command) {
		museRunUsage = newMuseCodeRunUsageCapture()
	}

	// Start the process. It is owned (its own process group on Unix, a
	// kill-on-close Job Object on Windows) and recorded in the spawn ledger so
	// a later boot can prove it gone (session_ledger.go).
	// What a start that never ran undoes: the feature-folder fence refused it
	// (beginSessionSpawn), or Start failed.
	undoFailedSpawn := func() {
		abortSessionSpawn(id)
		disarmOpenCodeUsageRun(openCodeUsage)
		if finishGrokAttribution != nil {
			// No child will ever write a record for this arm; release now so a
			// failed spawn cannot leave the shared keeper running forever.
			finishGrokAttribution()
		}
		disarmGrokUsageRunFloor(grokUsageFloor)
		stdin.Close()
		stdoutR.Close()
		stdoutW.Close()
		stderrR.Close()
		stderrW.Close()
	}
	if err := beginSessionSpawn(id, proc, proc.Dir); err != nil {
		undoFailedSpawn()
		return err
	}
	if err := proc.Start(); err != nil {
		undoFailedSpawn()
		return fmt.Errorf("failed to start %s: %w", command, err)
	}
	trackSessionProcess(id, proc)

	// The child now holds its own dup of the write ends; close the parent's
	// copies so the read ends see EOF when (and only when) the child exits.
	// Without this the parent stays a writer and the scanners never EOF. Must
	// run after Start (that's where the fds are handed to the child).
	stdoutW.Close()
	stderrW.Close()

	// agy's quota lives only in the language server this child starts, so the
	// post-run usage refresh can never read it. Arm the run-scoped capture
	// poller now that the process exists; waitForExit releases it as soon as the
	// process ends. Nil for every other command. See
	// cliagent_usage_antigravity_capture.go. A wrapper (PowerShell,
	// `bash -c 'agy …'`) hands its PID to the resolver rather than being
	// recorded as agy, exactly as on the PTY and Unix execute paths.
	quotaCapture := armAntigravityCaptureForCommand("pipe session", command, cliArgs)
	quotaCapture.SetStarted(command, proc.Process.Pid)

	session := &CLISession{
		ID:                           id,
		Command:                      command,
		Process:                      proc,
		Stdin:                        stdin,
		Stdout:                       stdout,
		Stderr:                       stderr,
		StartedAt:                    time.Now(),
		Status:                       "running",
		WorkspaceID:                  workspaceID,
		UID:                          uid,
		TimeoutMs:                    timeoutMs,
		readOnly:                     readOnly,
		promptFile:                   promptFile,
		isolatedGrokHome:             isolatedGrokHome,
		persistentGrokHome:           persistentGrokHome,
		grokLimitNoticeScope:         grokLimitScope,
		grokProducerContested:        grokProducerContested,
		antigravityManagedStream:     antigravityManagedStream,
		quotaCapture:                 quotaCapture,
		openCodeUsageRun:             openCodeUsage,
		openCodeResumeSessionID:      openCodeResumeSessionID,
		museCodeRunUsage:             museRunUsage,
		finishGrokBillingAttribution: finishGrokAttribution,
		// The child is running now, so the pin can be confirmed against the
		// binary still on disk: a replacement that landed in the pin→Start
		// window leaves this child an unnameable producer rather than one
		// stamping the removed build's version onto the replacement's frames.
		codexCaptureVersion: codexCaptureVersionPin.confirmed(),
		// A stdin-fed one-shot CLI (codex) started without a prompt keeps
		// its stdin open so the first SendInput can deliver the prompt; that
		// SendInput then closes the pipe. Mirrors shouldCloseStdinAfterStart.
		deferredStdinClose: isOneShotStdinPromptFormat(stdinPromptFormat(command)) && stdinPrompt == nil,
		firstRealFrame:     make(chan struct{}),
		startAck:           make(chan struct{}),
		// Consumed, not read: the id is cleared so a later session reusing it
		// does not inherit a promise nobody made for it.
		startAckExpected: sm.consumeStartAckExpectation(id),
		processExited:    make(chan struct{}),
		done:             make(chan struct{}),
		streamDone:       make(chan struct{}),
		publishFn:        publishFn,
	}

	// NO defer marking the start acknowledged here. It is tempting — every
	// return from this function is a start that has been decided, and it would
	// spare the test files that drive a real start with no Pub/Sub handler from
	// paying the backstop wait.
	//
	// It also defeats the barrier entirely, which is the whole point of it.
	// `session_started` is published by the Pub/Sub handler only AFTER this
	// function returns, so "startSession returned" and "the start frame is out"
	// are different moments, and the reversal happens between them: the child
	// dies, waitForExit finds the barrier already closed, and session_ended goes
	// out before the session_started that follows it. The remote side then
	// treats an already-dead session as live.
	//
	// So the barrier is closed by whoever publishes the answer, after that
	// publish returns (pubsub.go, handleSessionCommand). The only production
	// caller is that handler, so nothing else can leave it unclosed; a path that
	// somehow did would pay the bounded backstop rather than publish out of
	// order, which is the right way round.
	if !grokUsageFloor.IsZero() {
		session.grokUsageFloorMs.Store(grokUsageFloor.UnixMilli())
	}

	session.noteActivity()
	sm.sessions[id] = session

	// Register the PID so the orphan scanner knows this process is backed by
	// an active session. removeSession() deregisters it on exit.
	if proc.Process != nil {
		globalProcessRegistry.Register(proc.Process.Pid, "session:"+id)
	}
	// A codex run's utilization is owed from its start; the terminal event or
	// waitForExit settles it. Armed here only when the prompt travelled on
	// argv, so the child is already running it. A prompt still to be written
	// to stdin arms once that write SUCCEEDS (below, anchored at the same
	// start): a child that exits or closes stdin first never received a
	// prompt, and its exit must not settle a run that never happened into a
	// debt no telemetry can pay. A session started WITHOUT a prompt is not
	// running yet — its run is armed by the SendInput that delivers one.
	// `codex exec resume|review "<prompt>"` is the third shape: a nil
	// stdinPrompt because its prompt stayed in argv (buildCodexInteractiveArgs
	// forwards those subcommands verbatim), so it IS already running and is
	// told apart from the idle session by codexPromptTravelsOnArgv.
	// Asynchronous — never holds sm.mu across the cache lock.
	if isCodexCommand(session.Command) && stdinPrompt == nil &&
		(!session.deferredStdinClose || codexPromptTravelsOnArgv(args)) {
		session.armCodexUsageRun(session.StartedAt)
	}

	// Start output reader goroutines
	go sm.readOutputStream(session, publishFn)

	// Claude no-output watchdog is armed lazily: only once a prompt has actually
	// been delivered to claude. See armClaudeFirstFrameWatchdog — arming at
	// process start would incorrectly kill the supported no-initial-prompt
	// flow (chat-direct/session.sendInput) where claude sits idle until the
	// first SendInput. StartSession arms it below when it writes the initial
	// prompt; SendInput arms it on the first send otherwise.

	// Start process waiter (detects exit)
	go sm.waitForExit(session, publishFn)

	// waitForExit is now responsible for removing promptFile after the process
	// exits — disarm the early-return cleanup defer above.
	sessionOwnsPromptFile = true
	isolationOwnedBySession = true

	// The session is registered and its watchers are running, so nothing below
	// touches sm.sessions — and what IS below writes the initial prompt to the
	// child, which blocks indefinitely on a child that never reads it. Give the
	// manager lock up here: held across that write, one wedged child stalled
	// every other session operation, the shutdown snapshot among them. A
	// shutdown that overtakes us from here finds this session in its snapshot
	// and ends it; the abandoned write then fails and is logged, which is the
	// right outcome for a process that is exiting.
	//
	// The other writer of this session's stdin is SendInput, and it cannot be
	// reached before this function returns: pubsub publishes `session_started`
	// only after StartSession succeeds, and a `session_input` for an
	// unregistered ID is refused. So the write below stays the sole writer
	// without the manager lock standing in for a stdin lock — and session.mu is
	// deliberately NOT taken for it either, because readOutputStream takes that
	// lock per event and a long write would stall the session's own output.
	unlockManager()

	logSession(id, "%s[session] Session %s started (PID: %d)%s\n",
		colorGreen, id, proc.Process.Pid, colorReset)

	// Deliver the initial prompt on stdin, framed per the target CLI's protocol.
	//
	//   "ndjson" — claude's --input-format stream-json mode. Wrap the prompt
	//              in the `{type:"user", message:{...}}` envelope and keep
	//              stdin open so the orchestrator can send follow-up turns
	//              via SendInput. Stdin closes when claude emits a "result"
	//              event (detected in readOutputStream).
	//   "antigravity_ndjson" — agy's one-shot stream-json protocol. Wrap as an
	//              Antigravity user event; stdin closes after the write.
	//   "plain"  — codex exec's stdin protocol (also used via the `-`
	//              positional placeholder). Write the prompt verbatim plus
	//              a trailing newline. codex reads stdin to completion
	//              before starting inference, then exits — stdin is closed
	//              right after the write via shouldCloseStdinAfterStart.
	//   ""       — no stdin prompt (positional argv path, or no prompt
	//              expected at all).
	if stdinPrompt != nil {
		var line string
		switch stdinPromptFormat(command) {
		case "ndjson":
			line = fmt.Sprintf(`{"type":"user","message":{"role":"user","content":%s},"session_id":"%s","parent_tool_use_id":null}`,
				jsonEscapeString(*stdinPrompt), id)
		case "antigravity_ndjson":
			line = antigravityStreamUserMessage(*stdinPrompt)
		case "plain":
			line = *stdinPrompt
		default:
			// Defensive: a CLI router returned a stdinPrompt for a command
			// with no documented stdin format. Treat as plain text rather
			// than dropping the prompt silently.
			line = *stdinPrompt
		}
		sm.deliverInitialPrompt(session, line, len(*stdinPrompt), stdinPromptFormat(command))
	}

	// Close stdin for one-shot sessions. Codex exec appends piped stdin to the
	// prompt, so leaving the pipe open makes it wait indefinitely for EOF.
	if shouldCloseStdinAfterStart(command, stdinPrompt) {
		// Under stdinMu: an in-flight write must not have the pipe closed
		// from under it.
		session.stdinMu.Lock()
		session.Stdin.Close()
		session.stdinMu.Unlock()
		logSession(id, "%s[session] Closed stdin for one-shot session %s (%s)%s\n",
			colorYellow, id, command, colorReset)
	} else if utilitySession {
		// A utility never reads interactive stdin; close it so a child that does
		// read stdin sees EOF immediately instead of blocking on the open pipe.
		// (The /dev/tty prompt vector is already closed by the TTY detachment in
		// hardenNonAgentCommand.) Mutually exclusive with the one-shot close
		// above, which only fires for resident stdin-fed agents.
		session.stdinMu.Lock()
		session.Stdin.Close()
		session.stdinMu.Unlock()
	}

	return nil
}

// deliverInitialPrompt writes the framed initial prompt to the child's stdin.
// Only a write that SUCCEEDED starts anything: the claude no-output watchdog
// arms, and a codex run is armed at the session start — the prompt was the
// first thing the child read, so its run began there. A failed write is
// logged and starts nothing, exactly as a failed deferred SendInput does.
func (sm *SessionManager) deliverInitialPrompt(session *CLISession, line string, promptLen int, format string) {
	// Serialized against SendInputAccepting: since the manager lock is now
	// released before this runs, a session_input delivered on a sibling
	// Pub/Sub goroutine can reach the same pipe while this write is still
	// in flight.
	session.stdinMu.Lock()
	writeErr := func() error {
		defer session.stdinMu.Unlock()
		_, err := fmt.Fprintln(session.Stdin, line)
		return err
	}()
	if err := writeErr; err != nil {
		logSession(session.ID, "%s[session] Failed to send initial prompt to %s: %v%s\n",
			colorRed, session.ID, err, colorReset)
		return
	}
	logSession(session.ID, "%s[session] Sent initial prompt to %s (%d chars, format=%s)%s\n",
		colorGreen, session.ID, promptLen, format, colorReset)
	if isCodexCommand(session.Command) {
		session.armCodexUsageRun(session.StartedAt)
	}
	// Prompt delivered — arm the claude no-output watchdog now.
	sm.armClaudeFirstFrameWatchdog(session, claudeFirstFrameTimeout)
}

/* --------------------------------------------------------------------------
   SendInput — write to a session's stdin
   -------------------------------------------------------------------------- */

// armCodexUsageRun anchors the session's codex utilization run at `at`, the
// moment its prompt reached the child, and hands the start to the freshness
// path. Re-arming for a delivered follow-up turn moves the floor forward and
// reopens the settle.
func (s *CLISession) armCodexUsageRun(at time.Time) {
	// Floors are persisted in milliseconds; arm at that precision so the
	// start and settle describe the same instant.
	floor := at.UnixMilli()
	s.codexUsageFloorMs.Store(floor)
	s.codexUsageSettled.Store(false)
	codexUsageRunStarted(time.UnixMilli(floor))
}

// finishLateStdinWrite completes the bookkeeping for a stdin write SendInput
// stopped waiting on. The timeout branch neither closes stdin nor kills the
// child, so the abandoned writer can still deliver the prompt — and that
// delivery still owes two things:
//
//   - EOF, for ANY one-shot session holding a deferred stdin open (codex AND
//     opencode). `opencode run` and `codex exec` both read stdin to completion
//     before running the turn, so a prompt delivered with the pipe still open
//     leaves the child waiting until the session's overall timeout. This used to
//     run for codex only, so a promptless OpenCode session whose first SendInput
//     was slow never got its EOF at all.
//   - a codex usage floor, for a codex session only: a turn that reached codex
//     with nothing armed makes both terminal-event and exit settlement no-ops,
//     skipping the post-run refresh it owes.
//
// The wait is bounded by the session itself: once it is gone, a write still
// blocked on its stdin can never reach the child.
func (s *CLISession) finishLateStdinWrite(writeDone <-chan error) {
	select {
	case err := <-writeDone:
		if err != nil {
			return
		}
	case <-s.done:
		// The write may have landed in the same moment the session ended;
		// only a still-blocked one is abandoned here.
		select {
		case err := <-writeDone:
			if err != nil {
				return
			}
		default:
			return
		}
	}
	// The prompt only reached the child: a deferred one-shot session still
	// holds its stdin open, and both `codex exec` and `opencode run` wait for
	// EOF before running the turn. SendInput's own close was skipped when it
	// gave up on this write, so close here — otherwise the turn never runs, the
	// child sits until it is killed, and (for codex) refresh debt is left for a
	// turn that never happened.
	s.mu.Lock()
	s.closeDeferredStdinLocked()
	s.mu.Unlock()
	// A codex run is armed by its delivered prompt; an OpenCode run was armed
	// at spawn and needs nothing here.
	if !isCodexCommand(s.Command) {
		return
	}
	s.armCodexUsageRun(time.Now())
	// The prompt can arrive after the exit path has already run its settle,
	// which found nothing armed. Settle here so the refresh is owed now,
	// rather than left for the next process to recover as an interrupted run.
	select {
	case <-s.done:
		s.settleCodexUsageRun()
	default:
	}
}

// closeDeferredStdinLocked closes the stdin a one-shot, stdin-fed CLI (codex or
// opencode) started WITHOUT a prompt held open for its first message. Both
// `codex exec` and `opencode run` read stdin to EOF before running the turn, so
// the pipe must close once that prompt is written — otherwise the child waits
// forever for EOF. Deliberately NOT gated on the command: gating it on codex
// would hang every promptless OpenCode session. Called by
// SendInput for a write that completed in time, and by
// finishLateStdinWrite for one SendInput abandoned and the writer then
// delivered. deferredStdinClose is cleared here, so those two never
// double-close and a second SendInput is a no-op. Caller holds s.mu.
func (s *CLISession) closeDeferredStdinLocked() {
	if !s.deferredStdinClose {
		return
	}
	s.deferredStdinClose = false
	s.Stdin.Close()
	logSession(s.ID, "%s[session] Closed stdin after first prompt for one-shot session %s (%s)%s\n",
		colorYellow, s.ID, s.Command, colorReset)
}

// settleCodexUsageRun hands the session's armed codex run to the freshness
// path exactly once. No-op for a non-codex command, for a session whose prompt
// never arrived (nothing armed), and for a run already settled by the earlier
// of its terminal event and its exit.
func (s *CLISession) settleCodexUsageRun() {
	if !isCodexCommand(s.Command) {
		return
	}
	floor := s.codexUsageFloorMs.Load()
	if floor <= 0 || !s.codexUsageSettled.CompareAndSwap(false, true) {
		return
	}
	codexUsageRunSettled(time.UnixMilli(floor))
}

// settleOpenCodeUsageRun hands the session's OpenCode run to the usage ledger
// exactly once: on its terminal event or, failing that, on exit. A step that
// arrives after the terminal event is still committed by the later call.
// onStream is the terminal-event call, made on the stream consumer: its ledger
// write runs off that goroutine. The exit path writes synchronously, so a debt
// is on disk before an update hand-off can replace the process.
func (s *CLISession) settleOpenCodeUsageRun(onStream bool) {
	run := s.openCodeUsageRun
	if run == nil {
		return
	}
	settle := func(onStream bool) {
		if !s.openCodeUsageSettled.CompareAndSwap(false, true) {
			flushOpenCodeUsageRun(run)
			return
		}
		if onStream {
			// The child may stream another step after this: the run stays live
			// so its export fallback cannot pay a turn this stream still owns.
			settleOpenCodeUsageRunOnStream(run, s.openCodeResumeSessionID)
			return
		}
		settleOpenCodeUsageRun(run, s.openCodeResumeSessionID)
	}
	if !onStream {
		settle(false)
		// The exit path is the run's last word: a step that arrived after the
		// terminal event is committed (or booked on the commit ladder) by the
		// settle above, so releasing the export cannot double-pay the turn.
		finishOpenCodeUsageRun(run)
		return
	}
	openCodeUsageInFlight.Add(1)
	go func() {
		defer openCodeUsageInFlight.Done()
		settle(true)
	}()
}

// settleCLIUsageRun settles whichever provider's usage run this session armed.
// Each settle is a no-op for any other command and runs at most once.
func (s *CLISession) settleCLIUsageRun(onStream bool) {
	s.settleCodexUsageRun()
	s.settleOpenCodeUsageRun(onStream)
}

// newestOpenCodexUsageFloor reports the newest codex utilization floor still
// open across every terminal session this manager holds — armed by a delivered
// prompt and not yet settled. The persisted floor is ACCOUNT-WIDE and shared
// with the app-server manager, whose rollback of a failed turn write must fall
// back to the newest run open ANYWHERE, so that rollback consults this next to
// its own sessions (codexNewestOpenRunFloor).
func (sm *SessionManager) newestOpenCodexUsageFloor() int64 {
	if sm == nil {
		return 0
	}
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	var newest int64
	for _, session := range sm.sessions {
		if !isCodexCommand(session.Command) || session.codexUsageSettled.Load() {
			continue
		}
		if floor := session.codexUsageFloorMs.Load(); floor > newest {
			newest = floor
		}
	}
	return newest
}

// sessionStdinWriteBudget is how long SendInputAccepting waits on a stdin
// write — a test seam like claudeNativeStdinWriteBudget.
var sessionStdinWriteBudget = 10 * time.Second

// terminateStalledSessionWriterLocked tears a session down after a relayed
// turn's stdin write timed out (caller holds session.mu): close stdin so the
// abandoned write fails instead of landing late, mark the session ended so
// every later input is refused, and kill the child so waitForExit publishes
// the terminal frame.
func terminateStalledSessionWriterLocked(session *CLISession) {
	session.deferredStdinClose = false
	_ = session.Stdin.Close()
	session.Status = "ended"
	_ = killSessionProcess(session)
}

// SendInput writes text to the stdin of the specified session.
// For Claude and Antigravity stream-json sessions, the text is wrapped in the
// CLI's NDJSON user-message envelope. For other CLIs it is sent as raw text.
func (sm *SessionManager) SendInput(id, text string) error {
	return sm.SendInputAccepting(id, text, nil)
}

// SendInputAccepting is SendInput that calls accept (when non-nil) at the ownership
// boundary: under session.mu, after every refusal, immediately BEFORE the turn is written.
// A relayed voice turn records `accepted` in the durable turn inbox there
// (relay_turn_inbox.go); an accept error refuses the turn.
func (sm *SessionManager) SendInputAccepting(id, text string, accept func() error) error {
	sm.mu.RLock()
	session, exists := sm.sessions[id]
	sm.mu.RUnlock()

	if !exists {
		return fmt.Errorf("session %s not found", id)
	}

	session.mu.Lock()
	defer session.mu.Unlock()

	if session.Status == "ended" {
		return fmt.Errorf("session %s has ended", id)
	}
	if err := acceptRelayDelivery(accept); err != nil {
		return err
	}

	// Structured-stdin agents each use a different NDJSON envelope.
	payload := text
	if isClaudeCommand(session.Command) {
		payload = fmt.Sprintf(`{"type":"user","message":{"role":"user","content":%s},"session_id":"%s","parent_tool_use_id":null}`,
			jsonEscapeString(text), id)
	} else if isAntigravityCommand(session.Command) {
		payload = antigravityStreamUserMessage(text)
	}

	// A follow-up turn is being delivered, so an earlier terminal `result` no
	// longer describes the end of this run — the quota this turn spends has not
	// been probed for. Cleared BEFORE the write, and unconditionally: the stdout
	// scanner clears it per line, but a session killed (or exited) after the turn
	// is accepted and before it produces its next line would otherwise still look
	// settled to waitForExit and skip the abnormal-exit probe. Clearing early can
	// at worst schedule one extra throttled probe for a write that then failed;
	// the opposite error silently drops a turn's usage. A codex run, by
	// contrast, is armed only once the write below has SUCCEEDED (see
	// codexUsageFloorMs): its floor is the moment the prompt reached the child.
	session.turnSettled.Store(false)
	session.noteActivity()

	// Write input with timeout to prevent deadlock if the CLI process's
	// stdin pipe buffer is full (e.g., process is stalled or blocked).
	writeDone := make(chan error, 1)
	go func() {
		// stdinMu, not session.mu: this goroutine outlives the select below
		// when the budget is spent, and an abandoned write must still finish
		// before any other writer touches the pipe. Taking it here rather
		// than around the select is deliberate — the caller already holds
		// session.mu, and holding stdinMu across a timeout would let a
		// wedged pipe block the initial prompt of an unrelated start.
		session.stdinMu.Lock()
		defer session.stdinMu.Unlock()
		_, err := fmt.Fprintln(session.Stdin, payload)
		writeDone <- err
	}()
	select {
	case err := <-writeDone:
		if err != nil {
			return fmt.Errorf("failed to write to session %s stdin: %w", id, err)
		}
	case <-time.After(sessionStdinWriteBudget):
		if accept != nil {
			// A relay turn was already accepted (and acked) above, so the
			// abandoned write must not land later or interleave with the next
			// input: tear the session down as the Claude, Codex, and Grok
			// managers do on a stalled writer.
			terminateStalledSessionWriterLocked(session)
			return fmt.Errorf("timeout writing to session %s stdin (pipe buffer full); session terminated", id)
		}
		// The child is neither killed nor its stdin closed here, so the
		// abandoned writer can still deliver this prompt. Keep watching it, so a
		// prompt that does reach the child still closes a deferred one-shot
		// stdin (codex, opencode) and still arms a codex run. Gated on having
		// something to finish, so an ordinary interactive session's timed-out
		// write does not leave a goroutine parked on it.
		if session.deferredStdinClose || isCodexCommand(session.Command) {
			go session.finishLateStdinWrite(writeDone)
		}
		return fmt.Errorf("timeout writing to session %s stdin (pipe buffer full)", id)
	}

	// The prompt reached codex: this is where its run starts — for the
	// deferred flow above all, whose session has been idle since StartSession.
	if isCodexCommand(session.Command) {
		session.armCodexUsageRun(time.Now())
	}

	// One-shot, stdin-fed CLIs (codex, opencode) started without a prompt held
	// their stdin open waiting for this first message; close it now that the
	// prompt is written. Unconditional by design — see
	// closeDeferredStdinLocked.
	session.closeDeferredStdinLocked()

	// Reset status from waiting_input back to running
	if session.Status == "waiting_input" {
		session.Status = "running"
	}

	// Arm the claude no-output watchdog on the first prompt delivered via
	// SendInput. For sessions that started with an initial argv/stdin prompt
	// this is a no-op (sync.Once already fired in StartSession); for the
	// no-initial-prompt flow this is where the watchdog first arms — we now
	// have a prompt outstanding, so a subsequent stall means the same
	// "launched but not signed in" failure StartSession's arm would have
	// caught.
	sm.armClaudeFirstFrameWatchdog(session, claudeFirstFrameTimeout)

	logSession(id, "%s[session] Input sent to %s: %s%s\n",
		colorBlue, id, truncateString(text, 80), colorReset)

	return nil
}

/* --------------------------------------------------------------------------
   SignalSession — send OS signal to a session's process
   -------------------------------------------------------------------------- */

// SignalSession sends an interrupt or kill signal to the session's process.
func (sm *SessionManager) SignalSession(id, signal string) error {
	sm.mu.RLock()
	session, exists := sm.sessions[id]
	sm.mu.RUnlock()

	if !exists {
		return fmt.Errorf("session %s not found", id)
	}

	session.mu.Lock()
	defer session.mu.Unlock()

	if session.Status == "ended" {
		return fmt.Errorf("session %s has already ended", id)
	}

	switch signal {
	case "interrupt":
		// Send interrupt (Ctrl+C equivalent)
		if err := interruptProcess(session.Process); err != nil {
			return fmt.Errorf("failed to interrupt session %s: %w", id, err)
		}
		logSession(id, "%s[session] Interrupt sent to %s%s\n", colorYellow, id, colorReset)
	case "kill":
		// Force kill
		if err := killSessionProcess(session); err != nil {
			return fmt.Errorf("failed to kill session %s: %w", id, err)
		}
		logSession(id, "%s[session] Kill sent to %s%s\n", colorRed, id, colorReset)
	default:
		return fmt.Errorf("unknown signal: %s (expected 'interrupt' or 'kill')", signal)
	}

	return nil
}

// killSessionProcess force-kills a session's child AND its descendants.
//
// The tree goes down FIRST, while the root still anchors it: killing the root
// alone (cmd.exe for the Windows `grok.cmd` smoke, or any CLI that spawned a
// shim/tool child) reparents the descendants out of `taskkill /T`'s reach, and
// they keep this session's stdout/stderr write handles open until waitForExit
// hits sessionStreamDrainTimeout. Same order as killAntigravityProcessTree.
// KillProcessTree (processes_windows.go) is the only Windows tree primitive;
// on unix it is an error without spawning and Process.Kill is the kill.
//
// Result contract:
//   - no process                        → os.ErrProcessDone
//   - already reaped, or already gone
//     before the kill                   → nil, and the PID is never touched
//   - Windows tree kill failed          → the tree error, whatever Kill says:
//     Kill's TerminateProcess "Access is denied" only means taskkill already
//     took the root, not that it took the descendants. The one exception is
//     taskkill "not found" (exit 128) with the root now gone — the root
//     exited on its own between the probe and taskkill, so there was no tree
//     left for this call to orphan.
//   - Kill nil, ErrProcessDone, or the root reads gone → nil (a unix zombie
//     awaits waitForExit's reap; Kill nil is the kill there)
//   - otherwise the Kill error
//
// Neither Wait nor Release is called here: waitForExit owns the reap, and the
// open os.Process handle is what keeps the PID from being recycled — the tree
// kill pins that handle for its own duration (killProcessTreePinned) so a
// concurrent reap cannot free the PID under taskkill.
func killSessionProcess(session *CLISession) error {
	if session == nil || session.Process == nil || session.Process.Process == nil {
		return os.ErrProcessDone
	}
	proc := session.Process.Process
	// A reaped process's handle is closed, so its PID may already belong to a
	// stranger; an exited-but-unreaped one has no tree left to take (its
	// descendants were reparented when it died). Neither gets a PID kill.
	if processReaped(proc) || processHandleGone(proc) {
		return nil
	}
	// The tree kill is PID-based and waitForExit's Wait runs concurrently with
	// every kill path, so a second probe here would still be a TOCTOU: Wait
	// can reap between the probe and taskkill, close the handle, and let the
	// PID be reused. Pin the handle across the tree kill instead.
	treeErr, pinned := killProcessTreePinned(proc)
	if !pinned {
		return nil
	}
	killErr := proc.Kill()
	if runtime.GOOS == "windows" && treeErr != nil &&
		!(taskkillRootNotFound(treeErr) && processHandleGone(proc)) {
		return fmt.Errorf("process tree kill failed: %w", treeErr)
	}
	if killErr == nil || errors.Is(killErr, os.ErrProcessDone) || processHandleGone(proc) {
		return nil
	}
	return killErr
}

// killProcessTree is KillProcessTree behind a seam so tests can make the tree
// kill fail without a process taskkill cannot reach.
var killProcessTree = KillProcessTree

// killProcessTreePinned runs the PID-based tree kill with proc's process
// handle pinned open, and reports whether the process was still unreaped.
//
// KillProcessTree names its target by PID, and waitForExit's Wait races every
// kill path: the moment Wait reaps, the os.Process handle closes and Windows
// is free to hand that PID to a stranger whose whole tree `taskkill /F /T`
// would then take. WithHandle (Go 1.26) is the only TOCTOU-free sequencing —
// it keeps the handle valid for the duration of f even if the process exits,
// which is what holds the PID reserved, and it refuses outright once Wait has
// reaped (there is nothing left to kill and no PID we may touch).
//
// ErrNoHandle means the platform has no handle to pin (macOS, pre-5.4 Linux,
// plan9). There KillProcessTree is an error that never spawns anything, so no
// PID is touched and Process.Kill — which reads Go's own process state, not
// the PID — is the kill.
func killProcessTreePinned(proc *os.Process) (treeErr error, unreaped bool) {
	if err := proc.WithHandle(func(uintptr) { treeErr = killProcessTree(proc.Pid) }); err != nil {
		if !errors.Is(err, os.ErrNoHandle) {
			return nil, false
		}
		treeErr = killProcessTree(proc.Pid)
	}
	return treeErr, true
}

// processReaped reports whether Wait has already reaped p. Signal 0 reads Go's
// own process state on every platform, never the OS, so it cannot reach a
// recycled PID.
func processReaped(p *os.Process) bool {
	return errors.Is(p.Signal(syscall.Signal(0)), os.ErrProcessDone)
}

// taskkillRootNotFound reports taskkill's exit 128: the PID it was given no
// longer names a process.
func taskkillRootNotFound(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == 128
}

// sessionConfigPathPattern matches config-file paths (config.toml / .json /
// .yaml / .yml) and anything under a `.grok/` directory — a CLI that fails
// while loading one quotes the path, and the user's home/profile layout is not
// something a [session] log line needs.
//
// An absolute path (drive, `~`, or leading separator) is matched segment by
// segment, and a segment may contain spaces, so `C:\Users\First Last\.grok\…`
// loses its profile prefix too. A segment cannot contain `:` or another
// path-illegal character, which keeps one match from running across two
// paths. A relative path stops at whitespace. Every match stops at quotes and
// at the ANSI escape that starts colorReset, so the terminal color still resets.
var sessionConfigPathPattern = regexp.MustCompile(`(?i)(?:(?:[a-z]:|~)?[\\/](?:[^\\/\r\n\x1b"':*?<>|]*[\\/])*|[^\s\x1b"']*)(?:\.grok[\\/]|[^\\/\s\x1b"']*config\.(?:toml|json|ya?ml)\b)[^\s\x1b"']*`)

// sessionIDWordByte reports whether b can sit inside a session id, and so
// whether a neighbouring byte means a match is only part of a longer token.
// Ids reach this file straight from the cloud (handleSessionCommand enforces
// no shape), so they can be any non-empty string — including a single letter.
func sessionIDWordByte(b byte) bool {
	return b == '-' || b == '_' ||
		(b >= '0' && b <= '9') ||
		(b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z')
}

// redactSessionIDOccurrences replaces whole-token occurrences of sessionID
// only. A short id like `s` is a valid session id, and a plain ReplaceAll
// would then rewrite the `[session]` prefix and every other `s` in the line;
// requiring a non-word byte (or the line edge) on both sides keeps the
// diagnostic text readable while still masking the id wherever it stands
// alone. An id whose own edge is a non-word byte still matches, because the
// boundary test looks at what surrounds the match, not at the id.
func redactSessionIDOccurrences(msg, sessionID string) string {
	var b strings.Builder
	for rest := msg; ; {
		i := strings.Index(rest, sessionID)
		if i < 0 {
			b.WriteString(rest)
			return b.String()
		}
		end := i + len(sessionID)
		beforeIsWord := i > 0 && sessionIDWordByte(rest[i-1])
		afterIsWord := end < len(rest) && sessionIDWordByte(rest[end])
		if beforeIsWord || afterIsWord {
			// Part of a longer token: emit through this match and keep
			// scanning from just after its first byte, so an overlapping
			// standalone occurrence is still found.
			b.WriteString(rest[:i+1])
			rest = rest[i+1:]
			continue
		}
		b.WriteString(rest[:i])
		b.WriteString("[session_id:REDACTED]")
		rest = rest[end:]
	}
}

// redactSessionLog strips credentials, config paths and the session id from a
// [session] log line. The id goes first, so the long-blob mask in
// redactAgentSecrets cannot mangle an unusually long id past recognition. An
// empty sessionID leaves ids alone: replacing an empty old string would
// insert the mask between every byte. Log-only — published
// resultMsg.SessionID values stay intact, the cloud keys frames by them.
func redactSessionLog(sessionID, msg string) string {
	if sessionID != "" {
		msg = redactSessionIDOccurrences(msg, sessionID)
	}
	msg = redactAgentSecrets(redactSensitiveData(msg))
	return sessionConfigPathPattern.ReplaceAllString(msg, "[config_path:REDACTED]")
}

// sessionArgsForLog joins argv for a log line after masking a secret that sits
// in the token AFTER its flag (`--api-key xai-…`): redactSessionLog's patterns
// need `key=value` / `key: value` and cannot see across two argv tokens. Same
// split-token pass the Grok ACP approval dialog and rejection record use.
func sessionArgsForLog(args []string) string {
	return strings.Join(redactGrokACPArgsForLog(args), " ")
}

// logSession prints a [session] log line through redactSessionLog.
//
// Only the [session] family is routed here. The other session-family logs
// ([codex-appserver], [claude-native], [antigravity-native],
// [opencode-native], [grok-acp]) still print raw session ids: ~130 call sites
// across their own files, left for a dedicated pass rather than this change.
func logSession(sessionID, format string, args ...any) {
	fmt.Print(redactSessionLog(sessionID, fmt.Sprintf(format, args...)))
}

/* --------------------------------------------------------------------------
   EndSession — graceful shutdown with force kill fallback
   -------------------------------------------------------------------------- */

// EndSession attempts a graceful shutdown of the session, falling back to
// force kill after gracefulShutdownTimeout.
func (sm *SessionManager) EndSession(id string) error {
	sm.mu.RLock()
	session, exists := sm.sessions[id]
	sm.mu.RUnlock()

	if !exists {
		return fmt.Errorf("session %s not found", id)
	}
	processExited := processExitSignal(session.processExited, session.done)
	select {
	case <-processExited:
		// The watcher owns stream drain, artifact collection, terminal
		// publication, and removal. Keep the ID reserved until it completes.
		return nil
	default:
	}

	session.mu.Lock()
	if session.Status == "ended" {
		session.mu.Unlock()
		// The watcher owns terminal publication and removal; retain the ID until
		// it has established the in-flight publish reservation.
		return nil
	}
	unconfirmed := session.killUnconfirmed
	session.mu.Unlock()

	// A prior EndSession already escalated to Kill and timed out on the exit
	// watcher. The session is a retained tombstone: only VERIFIED OS-level
	// process absence may become the "not found" answer the server frees the
	// device on (Codex P1 — see end_confirm.go).
	if unconfirmed {
		if probeProcessGone(session.Process) {
			if !streamDrainConfirmed(session.streamDone) {
				return fmt.Errorf("session %s process absence verified but old stream publishers have not drained; session retained: %w", id, errEndUnconfirmed)
			}
			if !sm.removeSessionIfSame(id, session) {
				// See CodexAppServerManager.End — the ID is not ours to free.
				return fmt.Errorf("session %s could not be released — a terminal frame is still in flight or the ID was re-taken: %w", id, errEndUnconfirmed)
			}
			return fmt.Errorf("session %s not found", id)
		}
		if session.Process.Process != nil {
			if killErr := killSessionProcess(session); killErr != nil {
				logSession(id, "%s[session] Re-kill failed for %s: %v%s\n", colorRed, id, killErr, colorReset)
			}
		}
		if waitDoneConfirm(processExited, killConfirmTimeout) {
			return nil
		}
		return fmt.Errorf("session %s kill unconfirmed after %s; session retained pending process-absence verification: %w", id, killConfirmTimeout, errEndUnconfirmed)
	}

	logSession(id, "%s[session] Ending session %s gracefully...%s\n", colorYellow, id, colorReset)

	session.requestStop()
	// Try graceful interrupt first
	_ = interruptProcess(session.Process)

	// Wait for exit or timeout
	select {
	case <-processExited:
		// Process exited gracefully
	case <-time.After(gracefulShutdownTimeout):
		// Force kill after timeout
		logSession(id, "%s[session] Force killing session %s (graceful shutdown timed out)%s\n",
			colorRed, id, colorReset)
		if killErr := killSessionProcess(session); killErr != nil {
			logSession(id, "%s[session] Kill failed for %s: %v%s\n", colorRed, id, killErr, colorReset)
		}
		// BOUNDED wait for exit after kill — see end_confirm.go for why
		// blocking here indefinitely wedged an entire device (2026-08-27).
		if !waitDoneConfirm(processExited, killConfirmTimeout) {
			logSession(id, "%s[session] Kill unconfirmed for %s after %s — retaining tombstone; a later end verifies process absence%s\n",
				colorRed, id, killConfirmTimeout, colorReset)
			session.mu.Lock()
			session.killUnconfirmed = true
			session.mu.Unlock()
			// Deliberately NOT "session <id> not found": the process may
			// still be alive, and the server must keep the device fenced
			// until absence is VERIFIED (see the tombstone branch above).
			return fmt.Errorf("session %s kill unconfirmed after %s; session retained pending process-absence verification: %w", id, killConfirmTimeout, errEndUnconfirmed)
		}
	}

	// Process exit is only the first lifecycle boundary. The watcher retains
	// ownership until stream drain, artifact collection, and session_ended
	// delivery finish, then removes the session from its release callback.
	return nil
}

/* --------------------------------------------------------------------------
   GetSession — lookup a session by ID
   -------------------------------------------------------------------------- */

// GetSession returns the session with the given ID, or nil if not found.
func (sm *SessionManager) GetSession(id string) *CLISession {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.sessions[id]
}

/* --------------------------------------------------------------------------
   CleanupStale — periodic goroutine to end idle sessions
   -------------------------------------------------------------------------- */

// CleanupStale runs periodically to end sessions idle for longer than maxAge.
// Call this as a goroutine: go sm.CleanupStale(sessionMaxLifetime)
func (sm *SessionManager) CleanupStale(maxAge time.Duration) {
	ticker := time.NewTicker(sessionCleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			sm.endStaleSessions(maxAge)
		case <-shutdownChan:
			return
		}
	}
}

// endStaleSessions ends any session idle for longer than maxAge. Split out for
// testing.
func (sm *SessionManager) endStaleSessions(maxAge time.Duration) {
	endIdleSessions(&sm.mu, sm.sessions, maxAge,
		func(s *CLISession) (time.Time, int) {
			return s.StartedAt, liveSessionPID(s.Process, processExitSignal(s.processExited, s.done))
		},
		func(id string, _ *CLISession, idle time.Duration) {
			logSession(id, "%s[session] Cleaning up stale session %s (idle for %v)%s\n",
				colorYellow, id, idle, colorReset)
			_ = sm.EndSession(id)
		})
}

/* --------------------------------------------------------------------------
   ActiveSessionCount — returns the number of active sessions
   -------------------------------------------------------------------------- */

// ActiveSessionCount returns the number of currently active sessions.
func (sm *SessionManager) ActiveSessionCount() int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return len(sm.sessions)
}

/* --------------------------------------------------------------------------
   Internal helpers
   -------------------------------------------------------------------------- */

// removeSession removes a session from the map and deregisters its PID from
// the orphan-scanner registry.
func (sm *SessionManager) removeSession(id string) {
	sm.mu.Lock()
	if s, ok := sm.sessions[id]; ok && s.Process != nil && s.Process.Process != nil {
		globalProcessRegistry.Deregister(s.Process.Process.Pid)
	}
	delete(sm.sessions, id)
	sm.mu.Unlock()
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
func (sm *SessionManager) removeSessionIfSame(id string, s *CLISession) bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	cur, ok := sm.sessions[id]
	if !ok {
		return true
	}
	if cur != s || s.terminalPublishInFlight() {
		return false
	}
	if s.Process != nil && s.Process.Process != nil {
		globalProcessRegistry.Deregister(s.Process.Process.Pid)
	}
	delete(sm.sessions, id)
	releaseLedgerSession(id)
	return true
}

// shouldCloseStdinAfterStart decides whether to close the child process's
// stdin right after launch.
//
//   - Claude in `--input-format stream-json` mode reads NDJSON messages from
//     stdin in a loop. Closing stdin makes claude EOF and exit immediately —
//     which is the right call for one-shot launches (we sent the prompt as
//     args, claude responds, done), but the WRONG call for SESSION launches
//     where the orchestrator wants to keep talking to claude via SendInput.
//
//     Before: anyone calling `terminal({command: "claude"})` with no args had
//     stdin closed immediately → session ended in ~3s with empty output (the
//     same failure mode PR #133 patched for the bundled-kickoff path, but
//     that fix only forced a non-empty args[0]; plain TerminalTool with empty
//     args still hit the trap). Observed in chatDefault test runs where the
//     AI launched claude without an initial prompt and saw status=ended
//     with an empty output a few seconds later.
//
//     Now: keep stdin open for claude regardless of whether an initial prompt
//     was sent. If an initial prompt was provided, claude processes it on
//     start; either way subsequent NDJSON via SendInput keeps the conversation
//     going. The session is closed when claude itself exits (the "result"
//     event detection in readOutputStream) or when the orchestrator ends the
//     session explicitly.
//
//   - codex is one-shot AND receives its prompt via stdin (via the `-`
//     positional placeholder) so multi-KB briefs don't overflow Windows'
//     command-line cap. It reads stdin to completion before/at the start of
//     inference, so we ALWAYS close stdin after the prompt write — leaving it
//     open hangs the process indefinitely waiting for EOF.
//
//   - Antigravity is one-shot on this generic session path and, since agy
//     1.1.15, receives its prompt as stream-json on stdin. Like Codex, close
//     stdin after the first prompt so the process exits after the turn; when
//     opened without a prompt, defer that close until SendInput.
//
//   - The non-interactive Claude PRINT path (the CLI-maintenance smoke in
//     cliagent_smoke_claudecode.go) deliberately does NOT route through this
//     function, or through StartSession at all. It writes its prompt to a
//     strings.Reader stdin that EOFs on its own, because `--print` with the
//     default text input format wants the prompt-then-EOF shape — the very
//     shape this function's first bullet describes as WRONG for sessions.
//     Keeping the two paths apart is the point: closing stdin on a session-
//     shaped claude (stream-json input, no NDJSON envelope written) is what
//     produced the exit-1 protocol failures the smoke used to report.
//
//   - All non-CLI commands keep the pre-existing rule: close stdin iff no
//     stdinPrompt was queued.
func shouldCloseStdinAfterStart(command string, stdinPrompt *string) bool {
	// Route through commandBaseName so absolute/relative paths like
	// `/opt/bin/codex` follow the same stdin policy as bare names — otherwise
	// the argv builder would shape them as stdin-fed codex sessions while this
	// function left the pipe open, hanging the child waiting for EOF.
	base := commandBaseName(command)
	hasPrompt := stdinPrompt != nil
	switch {
	case strings.HasPrefix(base, "claude"):
		return false
	case isMuseCodeCommand(command):
		// One-shot with the prompt on argv (relocated to --prompt-file) and NO
		// stdin protocol: leaving the pipe open would hand `muse exec` an input
		// stream it waits on. Close unconditionally — unlike codex there is no
		// "session opened with no prompt yet" case here, because this legacy
		// path always carries its prompt positionally.
		return true
	case isOpenCodeCommand(command):
		// One-shot, stdin-fed: close the pipe right after the prompt is
		// written, or `opencode run` waits on an input stream nothing will
		// close. Conditional on a prompt HAVING been delivered — the prompt
		// left argv, so a chat-direct start that opens the session on model
		// selection and sends its first message later via SendInput must keep
		// the pipe open, exactly as codex does. See deferredStdinClose.
		return hasPrompt
	case strings.HasPrefix(base, "codex"):
		// One-shot, stdin-fed CLIs: close stdin right after start ONLY when a
		// prompt was delivered at start (the delegate/one-shot path). When the
		// session is started with NO prompt — the chat-direct flow eagerly
		// opens the session on model selection and delivers the first message
		// later via SendInput — closing here would hand the child an immediate
		// EOF with no prompt. codex v0.140+ then exits 1 with "No prompt
		// provided via stdin." before the user's first message ever arrives.
		// Keep stdin open in that case; SendInput closes it after writing the
		// first (and only) prompt. See deferredStdinClose.
		return hasPrompt
	case isAntigravityCommand(command):
		return hasPrompt
	}
	return !hasPrompt
}

func waitForStreamCompletion(session *CLISession, timeout time.Duration) {
	if session.streamDone == nil {
		return
	}

	select {
	case <-session.streamDone:
	case <-time.After(timeout):
		logSession(session.ID, "%s[session] Timed out waiting for stream publish completion for %s%s\n",
			colorYellow, session.ID, colorReset)
	}
}

// detectCLITerminalEvent returns true if the JSON line marks the natural end of
// a CLI agent turn — Claude "result", Codex "thread.completed"/"turn.completed".
// Used to flush any pending stream batch before the CLI
// process exits, so the final text chunk does not race with session_ended.
//
// Returning true means: "this CLI has just announced it is done; flush now and
// expect process exit very soon." Unlike detectResultEvent, this does NOT cause
// stdin to be closed (only Claude needs that — codex exits on its own
// once stdin is closed at start). Detection here is best-effort: if a CLI emits
// a terminal event we don't recognise, the existing process-exit path still
// triggers the flush in the !ok branch of readOutputStream.
func detectCLITerminalEvent(command, line string) bool {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "{") {
		return false
	}
	var event map[string]interface{}
	if err := json.Unmarshal([]byte(trimmed), &event); err != nil {
		return false
	}
	base := commandBaseName(command)
	if isAntigravityCommand(command) {
		eventType, _ := event["event"].(string)
		return eventType == "result"
	}
	if isMuseCodeCommand(command) {
		// `muse exec --json` ends every turn with run.terminal.{completed,
		// failed,cancelled}, right before the one-shot process exits.
		payloadType, _ := event["payload_type"].(string)
		return strings.HasPrefix(payloadType, "run.terminal.")
	}

	eventType, _ := event["type"].(string)
	if eventType == "" {
		return false
	}
	switch {
	case strings.HasPrefix(base, "claude"):
		return eventType == "result"
	case strings.HasPrefix(base, "codex"):
		// Codex emits turn.completed when the turn is done. thread.completed is
		// the very last event before the process exits.
		return eventType == "thread.completed" || eventType == "turn.completed"
	case strings.HasPrefix(base, "grok"):
		// Grok's `--output-format streaming-json` emits per-event frames
		// (thought / text / end); `end` marks the natural end of the turn,
		// right before the headless `-p` process exits.
		return eventType == "end"
	case isOpenCodeCommand(command):
		// `opencode run --format json` closes a turn with a session/step
		// completion event, immediately before the one-shot process exits. The
		// predicate is shared with the maintenance probe (opencode_argv.go) so
		// both transports agree on what "the turn finished" looks like.
		return isOpenCodeTerminalEventType(eventType, openCodeEventFinishReason(event))
	}
	return false
}

// readOutputStream reads stdout and stderr from the session and publishes
// output chunks via the publishFn. It parses JSON events from structured
// output modes to detect permission/approval prompts.
func (sm *SessionManager) readOutputStream(session *CLISession, publishFn PublishFunc) {
	defer close(session.streamDone)

	// Merge stdout and stderr into a single channel
	lines := make(chan streamLine, 100)
	var wg sync.WaitGroup

	// PowerShell sessions can emit CLIXML blocks on stderr when -OutputFormat Text
	// is missing OR when the child process (e.g. a nested powershell.exe) ignores
	// the parent's format flag. A CLIXML block spans multiple lines:
	//   #< CLIXML
	//   <Objs ...>...</Objs>
	// The block must be dropped as a unit or the UI shows raw XML error records.
	// Each stream (stdout, stderr) gets its own filter state so an unclosed block
	// on one stream doesn't swallow lines on the other.
	var clixmlActive [2]bool // [0]=stdout, [1]=stderr
	skipCLIXML := func(slot int, text string) bool {
		trimmed := strings.TrimSpace(text)
		if clixmlActive[slot] {
			if strings.HasPrefix(trimmed, "</Objs>") || strings.HasSuffix(trimmed, "</Objs>") {
				clixmlActive[slot] = false
			}
			return true
		}
		if strings.HasPrefix(trimmed, "#< CLIXML") {
			clixmlActive[slot] = true
			return true
		}
		return false
	}

	wg.Add(2)
	go func() {
		defer wg.Done()
		scanner := bufio.NewScanner(session.Stdout)
		scanner.Buffer(make([]byte, 0, 256*1024), 30*1024*1024) // 30MB max line (large CLI agent output, encoded content)
		logSession(session.ID, "%s[session] stdout scanner started for %s%s\n", colorCyan, session.ID, colorReset)
		lineCount := 0
		for scanner.Scan() {
			lineCount++
			text := scanner.Text()
			if skipCLIXML(0, text) {
				continue
			}
			session.noteOutput(text)
			if lineCount <= 3 {
				logSession(session.ID, "%s[session] stdout[%d] %s: %s%s\n",
					colorCyan, lineCount, session.ID, truncateString(text, 120), colorReset)
			}
			lines <- streamLine{text: text, source: "stdout"}
		}
		if err := scanner.Err(); err != nil {
			logSession(session.ID, "%s[session] stdout scanner error for %s: %v%s\n", colorRed, session.ID, err, colorReset)
		}
		logSession(session.ID, "%s[session] stdout scanner done for %s (%d lines)%s\n", colorYellow, session.ID, lineCount, colorReset)
	}()
	go func() {
		defer wg.Done()
		scanner := bufio.NewScanner(session.Stderr)
		scanner.Buffer(make([]byte, 0, 256*1024), 30*1024*1024) // 30MB max line (large CLI agent output, encoded content)
		logSession(session.ID, "%s[session] stderr scanner started for %s%s\n", colorCyan, session.ID, colorReset)
		lineCount := 0
		for scanner.Scan() {
			lineCount++
			text := scanner.Text()
			if skipCLIXML(1, text) {
				continue
			}
			session.noteOutput(text)
			if lineCount <= 3 {
				logSession(session.ID, "%s[session] stderr[%d] %s: %s%s\n",
					colorYellow, lineCount, session.ID, truncateString(text, 120), colorReset)
			}
			lines <- streamLine{text: text, source: "stderr"}
		}
		if err := scanner.Err(); err != nil {
			logSession(session.ID, "%s[session] stderr scanner error for %s: %v%s\n", colorRed, session.ID, err, colorReset)
		}
		logSession(session.ID, "%s[session] stderr scanner done for %s (%d lines)%s\n", colorYellow, session.ID, lineCount, colorReset)
	}()

	// Close lines channel when both readers are done
	go func() {
		wg.Wait()
		close(lines)
	}()

	// Batch output and publish periodically.
	// publishFn blocks for up to 30 s on Pub/Sub network I/O.  Calling it
	// directly inside the select loop would stall the consumer goroutine,
	// filling the lines channel (capacity 100) and eventually blocking the
	// scanner goroutines that feed it — starving the CLI process's pipe buffer.
	// Instead we publish in a fire-and-forget goroutine so the select loop
	// always stays free to drain incoming lines.  The publish wait group lets
	// waitForExit avoid marking the session ended before final chunks are sent.
	publishSem := make(chan struct{}, 5) // max 5 concurrent publishes per session
	var publishWg sync.WaitGroup
	defer publishWg.Wait()

	asyncPublish := func(msg resultMsg) {
		publishWg.Add(1)
		select {
		case publishSem <- struct{}{}:
			go func() {
				defer publishWg.Done()
				defer func() { <-publishSem }()
				publishFn(msg)
			}()
		case <-time.After(5 * time.Second):
			publishWg.Done()
			// All publish slots busy for 5s — drop to prevent goroutine buildup
			logSession(session.ID, "%s[session] Publish timeout, dropping batch for %s%s\n",
				colorYellow, session.ID, colorReset)
		}
	}

	var batch []streamBatchEntry
	batchTimer := time.NewTicker(streamBatchInterval)
	defer batchTimer.Stop()

	// flushBatchTail publishes the accumulated display text. final releases the
	// held-back redaction carry and is set only by the all-readers-done flush,
	// so no text is lost when the stream ends.
	// museRedaction holds that carry for the Muse path (see below) OUT of the
	// batch, so an interleaved stderr line cannot consume a held label's
	// context — stdout and stderr merge asynchronously into `lines` here.
	var museRedaction streamRedactionCarrier
	flushBatchTail := func(final bool) {
		if len(batch) == 0 && museRedaction.carry == "" {
			return
		}
		var output string
		// Muse Code on the generic session_start / takeover path: the native
		// one-shot manager redacts every frame it publishes, but this PTY path
		// publishes joined display text verbatim, so a tool echoing an
		// inherited META_API_KEY would reach the cloud unmasked. The same pass
		// runs here, with a credential-shaped tail of the agent's OWN stream
		// text carried into the next flush so a pair split across two batches
		// is still seen whole. Scoped to Muse: every other agent's stream
		// frames stay byte-identical.
		if isMuseCodeCommand(session.Command) {
			output = joinStreamBatch(museRedaction.rewrite(batch, final))
			batch = batch[:0]
			if output == "" {
				return
			}
		} else {
			output = joinStreamBatch(batch)
			batch = batch[:0]
		}
		seq := atomic.AddInt64(&session.Seq, 1)

		asyncPublish(resultMsg{
			ID:          session.ID,
			WorkspaceID: session.WorkspaceID,
			UID:         session.UID,
			Output:      output,
			Status:      "success",
			Ts:          time.Now().UnixMilli(),
			Version:     Version,
			Type:        "stream",
			SessionID:   session.ID,
			Seq:         int(seq),
			// Once per session — see takeUnpublishedCliConversationID.
			ConversationID: session.takeUnpublishedCliConversationID(),
		})
	}

	flushBatch := func() { flushBatchTail(false) }

	var antigravityDeltas strings.Builder
	var antigravityResultSeen bool
	// Muse Code: whether this turn streamed any text, so its terminal
	// record's full text is not rendered a second time.
	var museCodeDeltaSeen bool

	// Claude streams one content block at a time. Deltas inside a block join
	// with nothing between them (see joinStreamBatch), but the boundary BETWEEN
	// two blocks must keep a newline: a thinking block's last delta does not
	// necessarily end in whitespace and the intervening `content_block_stop` /
	// text `content_block_start` render no text, so joining them would run the
	// last thought into the answer ("considering...Final answer").
	var claudeBlocks claudeBlockTracker

	// Codex assistant deltas accumulate here with NO separator — flushBatch
	// joins batch entries with a newline, and a newline at a frame boundary breaks
	// an exact marker. A complete assistant message supersedes (discards) the
	// deltas that streamed it, so the text reaches the batch once; deltas no
	// complete message followed are appended when the turn or stream ends.
	// Text is accepted from ONE dialect family per kind — the first the stream
	// uses — because the app-server protocol announces every message and chunk
	// twice (legacy `codex/event/*` and `item/*`); the twin would otherwise
	// double each delta and batch the marker twice.
	var codexDeltas strings.Builder
	var codexDeltaFamily, codexCompleteFamily string
	flushCodexDeltas := func() {
		if codexDeltas.Len() > 0 {
			batch = append(batch, streamBatchEntry{text: codexDeltas.String()})
			codexDeltas.Reset()
		}
	}

	appendDisplayText := func(lineText string) {
		// Before any display filtering: the events that carry a one-shot CLI's
		// conversation id (agy `init`, OpenCode lifecycle frames) render as no
		// text at all, so this is the only place the id can be seen.
		session.noteCliConversationID(lineText)
		if isCodexCommand(session.Command) {
			switch kind, text, family := codexAssistantLine(lineText); kind {
			case codexAssistantDelta:
				if codexDeltaFamily == "" {
					codexDeltaFamily = family
				}
				if family == codexDeltaFamily {
					codexDeltas.WriteString(text)
				}
				return
			case codexAssistantComplete:
				codexDeltas.Reset()
				if codexCompleteFamily == "" {
					codexCompleteFamily = family
				}
				if family != codexCompleteFamily {
					return // the same message in the stream's other dialect
				}
			}
		}
		if isMuseCodeCommand(session.Command) {
			// `muse exec --json` records render as the assistant's text (deltas
			// joined as fragments), the terminal text only when nothing
			// streamed, a failure in the shared turn-failed wrapper, and a
			// finished tool call as a `[Using tool: X]` marker; bookkeeping
			// and task records render nothing. A non-JSON line (banner, plain
			// error) falls through and keeps its newline.
			if ev, ok := parseMuseCodeEventLine(strings.TrimSpace(lineText)); ok {
				switch {
				case ev.TextDelta != "":
					museCodeDeltaSeen = true
					batch = append(batch, streamBatchEntry{text: ev.TextDelta, fragment: true, agentText: true})
				case ev.FinalText != "" && !museCodeDeltaSeen:
					batch = append(batch, streamBatchEntry{text: ev.FinalText, fragment: true, agentText: true})
				case ev.Failure != "":
					batch = append(batch, streamBatchEntry{text: "\n" + ev.Failure + "\n", fragment: true})
				case ev.ToolName != "":
					// Muse writes no text between tool calls, often for 10+
					// minutes. This marker (the one Claude / Grok tool calls
					// render) is the frame that keeps the session's activity
					// clock moving, so the orchestrator's inactivity window
					// does not read a working run as a dead CLI.
					batch = append(batch, streamBatchEntry{text: fmt.Sprintf("\n[Using tool: %s]\n", ev.ToolName), fragment: true})
				}
				return
			}
		}
		if isAntigravityCommand(session.Command) {
			if isAntigravityAgentResponseDelta(lineText) {
				var raw map[string]interface{}
				if err := json.Unmarshal([]byte(strings.TrimSpace(lineText)), &raw); err == nil {
					if update, ok := raw["step_update"].(map[string]interface{}); ok {
						if text, ok := update["text_delta"].(string); ok {
							antigravityDeltas.WriteString(text)
						}
					}
				}
				return
			}
			if isAntigravitySuccessResult(lineText) {
				antigravityResultSeen = true
			}
		}
		displayText := extractDisplayText(session.Command, lineText)
		if displayText == "" {
			return
		}
		// A structured-stream frame renders as a FRAGMENT of the turn's text —
		// a Claude text/thinking delta, or a tool marker that carries its own
		// newlines — so it joins neighbouring fragments with no separator.
		// Isolated Grok streaming-json frames are deltas for the same reason.
		// A plain line (stderr, a login banner, an unknown CLI) keeps its newline.
		fragment := (isClaudeCommand(session.Command) && isClaudeStructuredStreamLine(lineText)) ||
			(isGrokCommand(session.Command) && session.isolatedGrokHome != "")
		if fragment && isClaudeCommand(session.Command) {
			displayText = claudeBlocks.separate(lineText, displayText, batch)
		}
		batch = append(batch, streamBatchEntry{text: displayText, fragment: fragment})
		// Genuine assistant output (text/thinking delta or tool_use)
		// — the session is alive and producing, so disarm the claude
		// no-output watchdog. No-op for non-claude sessions (they
		// never arm it). Deliberately NOT signalled from init/system
		// or successful result events: those can fire for a stalled
		// claude and the parser swallows them. Prompt detection
		// (permission_request/input_request) also disarms the watchdog
		// — see the sibling branch below.
		//
		// Gate on isClaudeStructuredStreamLine so a not-signed-in
		// claude that prints a plain stderr/login banner (which
		// extractDisplayText passes through verbatim) does NOT disarm
		// the fail-fast watchdog — otherwise a stalled session with a
		// banner would hang until stale GC.
		if isClaudeCommand(session.Command) && isClaudeStructuredStreamLine(lineText) {
			session.signalFirstRealFrame()
		}
	}

	for {
		select {
		case line, ok := <-lines:
			if !ok {
				// If this was an Antigravity stream that ended abruptly without a terminal result event,
				// flush the buffered incremental deltas if present so partial output before termination is not lost,
				// and mark session.ExitCode = 1 so automated callers do not mistake an incomplete stream for a successful turn.
				if session.antigravityManagedStream && !antigravityResultSeen {
					if antigravityDeltas.Len() > 0 {
						batch = append(batch, streamBatchEntry{text: antigravityDeltas.String()})
					}
					session.mu.Lock()
					session.ExitCode = 1
					session.mu.Unlock()
				}
				flushCodexDeltas()
				// All readers done — flush remaining, releasing any carry.
				flushBatchTail(true)
				return
			}

			// Claude rate-limit telemetry: passively cache the structured
			// per-window snapshot (used by the CLI Agents tab) from the
			// rate_limit_event stream we already read. When a window is
			// hard-rejected (limit hit), also emit a synthetic, orchestrator-
			// parseable limit line carrying the exact reset time — Claude's own
			// rejection text is zone-less prose ("resets 3:45pm"), but the
			// rate_limit_event gives us an unambiguous epoch. This is what lets
			// agent-orchestrator-service auto-defer + resume instead of
			// completing the step empty.
			// The child is producing again, so any earlier `result` no longer
			// describes the end of the run — a new turn is under way. Cleared for
			// every stdout line, including the rate-limit and prompt frames below
			// that never reach the result branch.
			//
			// STDOUT ONLY. `lines` merges two independently scanned pipes, so a
			// diagnostic written to stderr — possibly before the `result` frame
			// and merely delivered after it, since the two scanner goroutines
			// impose no ordering between them — would otherwise reopen a turn that
			// is genuinely over. waitForExit would then record a second post-run
			// debt and spend another OAuth probe on a turn the result branch has
			// already reported. Only Claude's own stdout frames, or an accepted
			// follow-up turn (SendInput), reopen a settled turn.
			if line.source == "stdout" {
				session.turnSettled.Store(false)
			}

			// Codex rate-limit telemetry: token_count frames from `codex exec
			// --json` carry the same primary/secondary rate_limits payload as
			// the app-server stream. Without this hook, normal terminal Codex
			// sessions never populate codex_rate_limits.json and the CLI Agents
			// card stays Unknown for users who don't go through app-server.
			if isCodexCommand(session.Command) {
				captureCodexRateLimitLineFromProducer(line.text, time.Now(), currentCodexAccountFingerprint(), session.codexCaptureVersion)
			}
			// OpenCode step usage: memory only here; the run commits when it
			// settles, so the stream never waits on the ledger.
			if line.source == "stdout" {
				captureOpenCodeUsageLine(session.openCodeUsageRun, line.text)
			}

			// Grok notice telemetry: live stdout is deliberately notice-only.
			// Numeric and confirmed-unmetered usage comes from the account-bound
			// billing log, never arbitrary response or tool-result fields. xAI
			// exposes no numeric quota here, but the
			// server volunteers a discrete `usage_limit_reached` / credit-limit /
			// access-gate frame on the streaming-json output when you near or hit
			// the cap. Capture it (best-effort) so the CLI Agents card can show a
			// warning instead of a permanently-Unknown bar.
			if isGrokCommand(session.Command) {
				captureGrokUsageLimitLine(line.text, time.Now(), session.grokLimitNoticeScope)
			}
			// Muse Code's own "missing credentials" refusal (or a completed
			// run) decides whether work may be routed to it here
			// (musecode_auth_signal.go).
			if isMuseCodeCommand(session.Command) {
				observeMuseCodeAuthOutput(line.text, time.Now())
			}
			// A `muse exec --json` run's allowance record keeps the CLI Agents
			// card current, under the account the child was spawned with
			// (cliagent_usage_musecode_run.go). Stdout only, as on the Chat
			// path; a no-op for every other command.
			if line.source == "stdout" {
				session.museCodeRunUsage.Line(line.text, time.Now())
			}

			if isClaudeCommand(session.Command) {
				if rejected := captureClaudeRateLimitLine(line.text, time.Now()); rejected != nil {
					flushBatch()
					seq := atomic.AddInt64(&session.Seq, 1)
					asyncPublish(resultMsg{
						ID:          session.ID,
						WorkspaceID: session.WorkspaceID,
						UID:         session.UID,
						Output:      formatClaudeLimitLine(*rejected) + "\n",
						Status:      "success",
						Ts:          time.Now().UnixMilli(),
						Version:     Version,
						Type:        "stream",
						SessionID:   session.ID,
						Seq:         int(seq),
					})
					logSession(session.ID, "%s[session] Claude rate limit rejected — %s resets %s%s\n",
						colorYellow, session.ID,
						time.UnixMilli(rejected.ResetsAtMs).UTC().Format(time.RFC3339), colorReset)
				}

				// Any Claude rate_limit_event — allowed heartbeat OR handled
				// rejection — proves Claude's stream reached us: it is signed
				// in and emitting per-window telemetry. extractDisplayText
				// treats rate_limit_event as metadata so the sibling disarm
				// below never fires, leaving the no-output watchdog armed to
				// publish a misleading /login error 120s later and kill a
				// healthy (or correctly rate-limited) turn where the only
				// early output was heartbeats. captureClaudeRateLimitLine
				// only returns rejected buckets, so the allowed-heartbeat
				// case needs its own detector. Disarm here so the fail-fast
				// path stays scoped to genuine startup stalls.
				if isClaudeRateLimitEventLine(line.text) {
					session.signalFirstRealFrame()
				}

				// Fail fast when Claude Code reports it cannot authenticate. The
				// driver strips env-based credentials for claude to force the
				// user's `/login` subscription, so an expired/absent login here
				// surfaces as an api_retry(authentication_failed) or a
				// result(is_error) "…/login" message and the session would
				// otherwise idle until the 6h stale GC and complete empty. Publish
				// an actionable error and kill the child so waitForExit emits the
				// ended frame. Seq is reserved before Kill so error orders before
				// ended. Mirrors the grok "not signed in" fail-fast.
				if authFail := detectClaudeAuthFailure(line.text); authFail != nil {
					flushBatch()
					seq := atomic.AddInt64(&session.Seq, 1)
					asyncPublish(resultMsg{
						ID:          session.ID,
						WorkspaceID: session.WorkspaceID,
						UID:         session.UID,
						Output: fmt.Sprintf(
							"claude is not signed in / not authorized on this computer (%s) — run `claude` then "+
								"`/login` in a terminal on the terminal computer to sign in again. Session terminated.",
							authFail.Category,
						),
						Status:    "error",
						Ts:        time.Now().UnixMilli(),
						Version:   Version,
						Type:      "stream",
						SessionID: session.ID,
						Seq:       int(seq),
					})
					logSession(session.ID, "%s[session] Claude auth failure (%s) — %s terminated%s\n",
						colorRed, authFail.Category, session.ID, colorReset)
					_ = killSessionProcess(session)
					continue
				}
			}

			// Antigravity quota exhaustion: agy reports it as text-less
			// `error_message` steps while it retries silently, and names the
			// reason only in its own log (antigravity_quota_notice.go). Publish
			// that reason in the same wrapper as a result error so the cloud's
			// limit matcher sees it, fail the turn, and stop the retry loop —
			// it would otherwise hold the device for the whole turn budget.
			if reason := session.quotaFailureFromErrorStep(line.text); reason != "" {
				antigravityResultSeen = true
				antigravityDeltas.Reset()
				flushBatch()
				session.mu.Lock()
				session.ExitCode = 1
				session.mu.Unlock()
				seq := atomic.AddInt64(&session.Seq, 1)
				asyncPublish(resultMsg{
					ID:          session.ID,
					WorkspaceID: session.WorkspaceID,
					UID:         session.UID,
					Output:      fmt.Sprintf("\n[Antigravity turn failed: %s]\n", reason),
					Status:      "error",
					Ts:          time.Now().UnixMilli(),
					Version:     Version,
					Type:        "stream",
					SessionID:   session.ID,
					Seq:         int(seq),
				})
				logSession(session.ID, "%s[session] Antigravity quota exhausted — %s: %s%s\n",
					colorYellow, session.ID, reason, colorReset)
				stopAntigravityRetryLoop(session.Process, func() {
					_ = killSessionProcess(session)
				})
				continue
			}

			// Antigravity result error: agy can emit result.status: "ERROR" on a protocol/quota/tool
			// failure while the process exits with status 0. Discard any buffered draft deltas, flush
			// preceding tool events, publish an explicit error stream frame with Status: "error", and
			// mark session.ExitCode = 1 so the terminal session_ended message and automated callers recognize the failure.
			if errMsg, isErr := detectAntigravityErrorResult(session.Command, line.text); isErr {
				antigravityResultSeen = true
				antigravityDeltas.Reset()
				flushBatch()
				session.mu.Lock()
				session.ExitCode = 1
				session.mu.Unlock()
				seq := atomic.AddInt64(&session.Seq, 1)
				asyncPublish(resultMsg{
					ID:          session.ID,
					WorkspaceID: session.WorkspaceID,
					UID:         session.UID,
					Output:      fmt.Sprintf("\n[Antigravity turn failed: %s]\n", errMsg),
					Status:      "error",
					Ts:          time.Now().UnixMilli(),
					Version:     Version,
					Type:        "stream",
					SessionID:   session.ID,
					Seq:         int(seq),
				})
				continue
			}

			// Detect CLI-terminal events (Claude "result", Codex
			// "thread.completed"/"turn.completed"). When we see
			// one we flush any buffered text BEFORE the CLI process exits — the
			// process-exit path also flushes via the !ok branch, but on a fast
			// exit (Claude after stdin close, codex after final event)
			// the timing race can leave the final batch in flight while
			// session_ended is already being published. Flushing here guarantees
			// the last chunk is enqueued for publish before the exit cascade.
			terminalEvent := detectCLITerminalEvent(session.Command, line.text)
			if terminalEvent {
				// A failed Claude result carries its only useful error text in
				// the terminal event itself. Add it before flushing so its stream
				// sequence precedes the turn_complete prompt sequence.
				appendDisplayText(line.text)
				flushCodexDeltas()
				flushBatch()
				if isClaudeCommand(session.Command) {
					claudeBlocks.recordTurnBoundary()
				}
				// A finished codex or OpenCode turn owes the CLI Agents card a
				// reading taken after it started (cliagent_usage_codex_freshness.go,
				// cliagent_usage_opencode_freshness.go). Once per run:
				// thread.completed follows turn.completed.
				session.settleCLIUsageRun(true)
			}

			// For Claude stream-json: detect the "result" event that signals
			// the turn is complete. Keep the session alive — claude was launched
			// WITHOUT `-p`, so after emitting result it will sit on stdin waiting
			// for the next NDJSON user message. We flag the in-memory status as
			// "waiting_input" and publish a `prompt`-typed message so the
			// terminal-service pubsub consumer flips the Firestore session doc
			// to `status: "waiting_input"` — which is what the AOS
			// terminal.session.sendInput "settle" wait listens for.
			//
			// NOTE: stdin stays open intentionally. The previous behaviour
			// (close stdin on result → claude exits → next sendInput hits
			// "session already ended") broke the kickoff-then-sendInput pattern
			// that codeImplementation relies on across steps 11→14→15.
			if detectResultEvent(session.Command, line.text) {
				if isClaudeCommand(session.Command) {
					claudeBlocks.recordTurnBoundary()
				}
				session.mu.Lock()
				session.Status = "waiting_input"
				session.mu.Unlock()
				seq := atomic.AddInt64(&session.Seq, 1)
				asyncPublish(resultMsg{
					ID:          session.ID,
					WorkspaceID: session.WorkspaceID,
					UID:         session.UID,
					Output:      "",
					Status:      "success",
					Ts:          time.Now().UnixMilli(),
					Version:     Version,
					Type:        "prompt",
					SessionID:   session.ID,
					PromptText:  "",
					PromptType:  "turn_complete",
					Seq:         int(seq),
				})
				logSession(session.ID, "%s[session] Result event — turn complete, %s waiting_input%s\n",
					colorGreen, session.ID, colorReset)

				// A Claude result event means the turn reached terminal state —
				// Claude ran through to completion (even an empty/non-auth
				// is_error result still proves the child was responsive). Auth
				// failures are caught upstream by detectClaudeAuthFailure, so
				// anything reaching here is a healthy turn. Disarm the
				// no-output watchdog so it doesn't later publish a misleading
				// /login error and kill a session that already completed.
				session.signalFirstRealFrame()

				// A completed turn is when the account's real percentages have
				// just moved — and when the stream has told us nothing numeric,
				// because an under-quota run emits only usage-less heartbeats
				// that mergeClaudeRateLimitCache (correctly) refuses to treat as
				// fresh. Kick the bounded utilization probe so the CLI Agents
				// card advances after a managed run. Asynchronous, single-flight
				// and throttled, so a chatty multi-turn session issues one
				// request and the streaming path is never delayed.
				session.turnSettled.Store(true)
				triggerClaudeUsageProbeAfterRun()
			}

			// Try to parse as JSON event for structured detection
			if promptInfo := detectPromptFromJSON(session.Command, line.text); promptInfo != nil {
				// Flush any buffered output first
				flushBatch()

				// Update session status
				session.mu.Lock()
				session.Status = "waiting_input"
				session.mu.Unlock()

				seq := atomic.AddInt64(&session.Seq, 1)

				asyncPublish(resultMsg{
					ID:          session.ID,
					WorkspaceID: session.WorkspaceID,
					UID:         session.UID,
					Output:      line.text,
					Status:      "success",
					Ts:          time.Now().UnixMilli(),
					Version:     Version,
					Type:        "prompt",
					SessionID:   session.ID,
					PromptText:  promptInfo.Text,
					PromptType:  promptInfo.Type,
					Seq:         int(seq),
				})

				logSession(session.ID, "%s[session] Prompt detected in %s: %s%s\n",
					colorMagenta, session.ID, truncateString(promptInfo.Text, 80), colorReset)

				// A claude permission/input prompt means the session is healthy
				// and blocked on the user — not stalled. Disarm the no-output
				// watchdog so it doesn't kill a session that's legitimately
				// waiting on a response with a misleading sign-in error.
				if isClaudeCommand(session.Command) {
					session.signalFirstRealFrame()
				}
			} else if !terminalEvent {
				appendDisplayText(line.text)
			}

		case <-batchTimer.C:
			flushBatch()
		}
	}
}

// armClaudeFirstFrameWatchdog starts the no-output watchdog exactly once per
// claude session, on the first call. Called from StartSession right after the
// initial prompt is written, and from SendInput on the first user message when
// the session was opened without an initial prompt (chat-direct flow). No-op
// for non-claude sessions and when publishFn was not captured.
func (sm *SessionManager) armClaudeFirstFrameWatchdog(session *CLISession, timeout time.Duration) {
	if session == nil || !isClaudeCommand(session.Command) || session.publishFn == nil {
		return
	}
	session.claudeWatchdogOnce.Do(func() {
		go sm.watchClaudeFirstFrame(session, session.publishFn, timeout)
	})
}

// watchClaudeFirstFrame fails a claude session fast when it produces no genuine
// assistant output within `timeout` of starting. This is the "launched but not
// signed in / wedged at startup" case: the child emits its system/init and then
// nothing, so without this watchdog the session hangs until the 6h stale GC and
// the design step completes empty. Mirrors the grok ACP first-frame watchdog.
//
// It returns early when the session proves itself healthy (firstRealFrame) or
// has already exited (done — waitForExit owns the ended frame). `timeout` is a
// parameter so unit tests can drive the fail-fast path with a sub-second budget.
//
// The error is PUBLISHED before Kill so this frame lands on publishFn strictly
// before waitForExit's session_ended: Kill unblocks Process.Wait(), and only
// after Wait returns does waitForExit publish session_ended. Because publishFn
// here is a synchronous call outside readOutputStream's publishWg, publishing
// after Kill would race — a slow publish could arrive after session_ended,
// violating the session_integration_test.go invariant that nothing is
// published after session_ended. Seq is still reserved before publish so the
// orchestrator can also order by Seq.
func (sm *SessionManager) watchClaudeFirstFrame(session *CLISession, publishFn PublishFunc, timeout time.Duration) {
	select {
	case <-session.firstRealFrame:
		return
	case <-session.done:
		return
	case <-time.After(timeout):
	}

	// Lost the race against a frame/exit that landed as the timer fired?
	// Re-check both non-blockingly so we never kill a session that just proved
	// itself alive (or already terminated on its own).
	select {
	case <-session.firstRealFrame:
		return
	case <-session.done:
		return
	default:
	}
	session.mu.Lock()
	ended := session.Status == "ended"
	session.mu.Unlock()
	if ended {
		return
	}

	seq := atomic.AddInt64(&session.Seq, 1)
	logSession(session.ID, "%s[session] Claude produced no output within %v — assuming not signed in / startup stall, killing %s%s\n",
		colorYellow, timeout, session.ID, colorReset)
	publishFn(resultMsg{
		ID:          session.ID,
		WorkspaceID: session.WorkspaceID,
		UID:         session.UID,
		Output: fmt.Sprintf(
			"claude produced no output within %v of starting — it is most likely not signed in on this computer "+
				"(run `claude` then `/login` in a terminal on the terminal computer to sign in again) or wedged at "+
				"startup. Session terminated.",
			timeout,
		),
		Status:    "error",
		Ts:        time.Now().UnixMilli(),
		Version:   Version,
		Type:      "stream",
		SessionID: session.ID,
		Seq:       int(seq),
	})
	_ = killSessionProcess(session)
}

// waitForExit waits for the session's process to exit and publishes a
// session_ended result.
// startAckWaitBudget bounds how long a terminal frame waits for the START it
// belongs to.
//
// Short, because it is a BACKSTOP rather than the mechanism. The barrier is
// closed by a defer in startSession, so by the time any terminal frame can be
// published the start has returned — which is exactly the state the reversal
// needed: it required startSession to still be BLOCKED in the initial stdin
// write while the child died. The budget exists only for a path that somehow
// publishes a terminal frame without the start having returned at all, and the
// frame must win there, because the server releases its session fence on it.
//
// Only a caller that declared ExpectStartAck is ever waited for, so this budget
// is not paid by the twelve test files that drive a real start with no Pub/Sub
// handler. That matters: when every teardown paid it, the suite went from 544s
// to 692s and pushed a wall-clock test over its budget under load. The
// expectation is the fix for that; this is the backstop for a handler that
// declared the undertaking and then failed to answer.
const startAckWaitBudget = 2 * time.Second

// ExpectStartAck declares that the caller will publish an answer to this
// session's start — `session_started` on success, `session_error` on
// failure — and that a terminal frame may therefore wait for it.
//
// Called BEFORE StartSession, because the session does not exist yet: the id
// is recorded here and consumed when the session is constructed.
//
// A caller that does not call this gets the old behaviour exactly: the
// terminal frame publishes immediately. That is correct rather than merely
// convenient — a start nobody answers cannot be overtaken by its own answer.
func (sm *SessionManager) ExpectStartAck(id string) {
	if id == "" {
		return
	}
	sm.expectStartAckMu.Lock()
	defer sm.expectStartAckMu.Unlock()
	if sm.expectStartAck == nil {
		sm.expectStartAck = make(map[string]bool)
	}
	sm.expectStartAck[id] = true
}

// consumeStartAckExpectation reports whether this id was declared, and clears
// it. Cleared on consumption so a later session reusing the id does not
// inherit a promise nobody made for it.
func (sm *SessionManager) consumeStartAckExpectation(id string) bool {
	sm.expectStartAckMu.Lock()
	defer sm.expectStartAckMu.Unlock()
	if !sm.expectStartAck[id] {
		return false
	}
	delete(sm.expectStartAck, id)
	return true
}

// MarkStartAcknowledged records that this session's start has been answered
// to the server. Idempotent: the success and failure paths may both reach it.
func (s *CLISession) MarkStartAcknowledged() {
	if s == nil {
		return
	}
	s.startAckOnce.Do(func() {
		if s.startAck != nil {
			close(s.startAck)
		}
	})
}

// MarkSessionStartAcknowledged is the manager-level entry point, so the
// Pub/Sub handler does not need the session struct.
func (sm *SessionManager) MarkSessionStartAcknowledged(id string) {
	sm.mu.RLock()
	session := sm.sessions[id]
	sm.mu.RUnlock()
	session.MarkStartAcknowledged()
}

// awaitStartAck blocks until this session's start was acknowledged, the
// budget is spent, or the session has no barrier (a struct built by a test).
//
// Returns at once when nobody undertook to answer the start, which is every
// caller but the Pub/Sub handler. Nothing is being raced in that case: the
// reversal this barrier prevents is a terminal frame overtaking the start
// frame, and there is no start frame.
func (s *CLISession) awaitStartAck() {
	if s == nil || s.startAck == nil || !s.startAckExpected {
		return
	}
	select {
	case <-s.startAck:
	case <-time.After(startAckWaitBudget):
		logSession(s.ID, "%s[session] Publishing session_ended for %s without a start acknowledgement (waited %s)%s\n",
			colorYellow, s.ID, startAckWaitBudget, colorReset)
	}
}

func (sm *SessionManager) waitForExit(session *CLISession, publishFn PublishFunc) {
	// Set up per-session timeout — kill the process if it exceeds timeoutMs
	var timeoutTimer *time.Timer
	if session.TimeoutMs > 0 {
		timeoutTimer = time.AfterFunc(time.Duration(session.TimeoutMs)*time.Millisecond, func() {
			logSession(session.ID, "%s[session] Session %s timed out after %dms — killing%s\n",
				colorYellow, session.ID, session.TimeoutMs, colorReset)
			if session.Process.Process != nil {
				_ = killSessionProcess(session)
			}
		})
	}

	err := session.Process.Wait()
	closeProcessExited(session.processExited)
	stoppedByAgent := session.stopRequested()

	// Release the Antigravity quota poller the moment the child is reaped rather
	// than after the stream drain below. Every useful read has to happen while
	// the process is alive; stopping promptly also frees its idle loopback
	// connection. Non-blocking, and a no-op for every non-agy session.
	session.quotaCapture.Finish()

	// Same timing for the Grok attribution keeper: the reaped child writes no
	// further billing records, so holding the marker past this point would only
	// keep writing into a provider-owned log for a run that has ended.
	if session.finishGrokBillingAttribution != nil {
		session.finishGrokBillingAttribution()
	}

	if timeoutTimer != nil {
		timeoutTimer.Stop()
	}

	// Drain the readOutputStream scanners BEFORE closing the owned os.Pipe read
	// ends. With parent-owned read ends, Process.Wait() returning does NOT close
	// them, so force-closing here immediately (as this used to) races the
	// scanner: a fast-exiting child (`sh -c 'printf …'`) can be reaped before the
	// scanner has drained the kernel pipe buffer, discarding its final output —
	// the exact loss the owned-read-end change (see StartSession pipe comment)
	// was meant to fix. The child's write ends are already closed (Wait only
	// returns post-exit), so the scanners reach EOF naturally; a wedged scanner
	// (e.g. a lingering Windows pipe handle that never releases on exit) falls
	// through to the drain timeout and we force-close to unblock it. Same pattern
	// as the Claude/Grok/Codex native managers.
	select {
	case <-session.streamDone:
	case <-time.After(sessionStreamDrainTimeout):
		logSession(session.ID, "%s[session] Stream drain timed out for %s — forcing pipe close%s\n",
			colorYellow, session.ID, colorReset)
		session.Stdout.Close()
		session.Stderr.Close()
	}

	// Mop up the parent read ends. Close-after-Close returns ErrClosed with no
	// side effects, so repeating the force-close branch above is safe.
	session.Stdout.Close()
	session.Stderr.Close()

	// Remove the grok prompt temp file now that the process has exited — doing
	// it before Wait() returned would risk pulling the file out from under a
	// still-running grok. Empty for every non-grok session and grok subcommand
	// carve-outs, so this is a no-op there. Runs exactly once per session.
	if session.promptFile != "" {
		_ = os.Remove(session.promptFile)
	}

	// A no-tools Grok smoke writes billing evidence only inside its isolated
	// home. Preserve the same account-bound, allowlisted snapshot as the ACP
	// lifecycle before announcing session_ended, then remove all copied auth and
	// private logs. Never copy the raw log or config into the persistent home.
	if session.isolatedGrokHome != "" {
		outcome, persistErr := persistGrokManagedBillingSnapshot(session.isolatedGrokHome, session.persistentGrokHome, session.grokProducerContested)
		if persistErr != nil {
			logSession("", "%s[session] Grok no-tools billing snapshot not persisted (%s): %v%s\n",
				colorYellow, outcome, persistErr, colorReset)
		} else {
			// A smoke that never fetched credits is a real outcome, not success:
			// logging only errors made it indistinguishable from a merged record.
			logSession("", "%s[session] Grok no-tools billing snapshot: %s%s\n",
				colorCyan, outcome, colorReset)
		}
		// Through the reconciliation-aware helper: a smoke that refreshed its
		// copy hands the credential to the real home before the copy dies.
		cleanupIsolatedGrokHome(session.isolatedGrokHome, session.ID)
	}
	// Smoke or direct `grok -p`: the turn spent credits and logged no number,
	// so it owes one live billing read. Asynchronous — never delays
	// session_ended.
	if floor := session.grokUsageFloorMs.Load(); floor > 0 && session.grokUsageSettled.CompareAndSwap(false, true) {
		grokUsageRunSettledAsync(time.UnixMilli(floor))
	}

	// 120s rather than 45s — publishFn can block up to 30s per pubsub.Publish
	// and the asyncPublish semaphore has 5 slots, so a fully-loaded queue at
	// exit can legitimately need ~30s to drain. 45s was tight enough that a
	// single slow Publish would time us out and let session_ended race the
	// final stream chunk, which is what produced the "agent didn't wait for
	// terminal response — calls cross between steps" report on documentDesign.
	waitForStreamCompletion(session, 120*time.Second)

	session.mu.Lock()
	session.Status = "ended"
	if err != nil {
		// Try to extract exit code
		if exitErr, ok := err.(*exec.ExitError); ok {
			session.ExitCode = exitErr.ExitCode()
		} else {
			session.ExitCode = -1
		}
	}
	session.mu.Unlock()

	close(session.done)

	// Final utilization attempt for a claude session that never reached a
	// terminal `result` frame — killed, timed out, or exited mid-turn. Those
	// runs still consumed quota, so the card must not stay pinned to a
	// pre-run observation just because the turn ended abnormally. No-op for
	// non-claude sessions.
	//
	// Skipped when the session ENDED on its result frame. Single-flight collapses
	// only overlapping requests; it cannot collapse the debt, and this trigger
	// records a baseline strictly NEWER than the one the result probe is already
	// sampling, so that probe's settleOwed cannot clear it and a second OAuth
	// request gets scheduled for a turn that was already reported.
	if isClaudeCommand(session.Command) && !session.turnSettled.Load() {
		triggerClaudeUsageProbeAfterRun()
	}
	// Same for a codex or OpenCode run that never reached a terminal event. A
	// codex session that never received its prompt has no run to settle.
	session.settleCLIUsageRun(false)

	seq := atomic.AddInt64(&session.Seq, 1)

	// Detect and upload output files (screenshots, test artifacts) before
	// publishing session_ended so that file metadata is included in the
	// message. Note: we intentionally do NOT gate on session.ExitCode == 0 —
	// a UI test that screenshots right before crashing is the case where we
	// MOST want the image to reach the orchestrator.
	// Shared with every bundled-CLI manager (see session_artifacts.go): the
	// scan used to live inline here, which is why only this PTY path ever
	// uploaded anything.
	// BOUNDED: a hung scan/upload here would suppress the session_ended frame
	// terminal-service is waiting for (see sessionArtifactCollectTimeout).
	var uploadedFiles []FileInfo
	var uploadErrors []UploadError
	if reserveSessionForTerminalWork(&sm.mu, sm.sessions, session.ID, session, &session.terminalPublishState) {
		uploadedFiles, uploadErrors, _ = collectSessionArtifactsBounded(sm.Config, session.ID, session.WorkspaceID, session.Process.Dir, session.StartedAt, sessionArtifactCollectTimeout)
	}

	// Publish session_ended in a goroutine: publishFn blocks up to 30 s on
	// Pub/Sub network I/O.  Calling it directly here would delay removeSession
	// (and therefore free the session slot for reuse) by up to 30 s, and would
	// race the async stream publishes already in-flight from readOutputStream —
	// the session_ended message could arrive at the client before the last
	// streamed lines despite having a higher sequence number.
	// A wedged watcher can reach this point long after a verified-absence
	// End dropped the tombstone and a replacement Start re-took the ID. The
	// terminal frame is shutdown evidence: delivered while the ID belongs to
	// a replacement, it releases the server's fence for a session that is
	// still running (Codex P2, round 3 — the identity guard covered only map
	// removal). Publish it only while the ID is still THIS session's, atomically
	// re-reserving an already-unclaimed ID against Start's registration.
	// Never before the START this frame belongs to: the server releases its
	// fence on this message, and a reversed pair leaves it tracking a dead
	// session as live.
	session.awaitStartAck()

	if !publishTerminalIfCurrent(&sm.mu, sm.sessions, session.ID, session, &session.terminalPublishState, publishFn, resultMsg{
		ID:          session.ID,
		WorkspaceID: session.WorkspaceID,
		UID:         session.UID,
		Output:      fmt.Sprintf("Session ended (exit code: %d)", session.ExitCode),
		Status:      "success",
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		Type:        "session_ended",
		SessionID:   session.ID,
		ExitCode:    session.ExitCode,
		// Diagnostic only on this frame: terminal-service keeps its own rules
		// for session_ended.
		StoppedByAgent: stoppedByAgent,
		Seq:            int(seq),
		Files:          uploadedFiles,
		UploadErrors:   uploadErrors,
		// Repeated here so a session whose only stream frame was dropped — or
		// which produced no display text at all — is still resumable.
		ConversationID: session.capturedCliConversationID(),
	}, func() { sm.removeSessionIfSame(session.ID, session) }) {
		logSession(session.ID, "%s[session] Suppressed stale session_ended for %s — the ID now belongs to a replacement session%s\n",
			colorYellow, session.ID, colorReset)
	}

	logSession(session.ID, "%s[session] Session %s ended (exit code: %d)%s\n",
		colorYellow, session.ID, session.ExitCode, colorReset)

	// Remove from session map. No-op while the ended frame is still in flight —
	// the publisher's release callback owns the removal in that case.
	sm.removeSessionIfSame(session.ID, session)
}

/* --------------------------------------------------------------------------
   Child-process env sanitisation
   -------------------------------------------------------------------------- */

// claudeAlwaysStripped is the set of env-var prefixes we drop from every
// spawned session, regardless of command. They identify or configure a
// surrounding Claude Code / Claude IDE context (CLAUDECODE,
// CLAUDE_CODE_ENTRYPOINT, CLAUDE_AGENT_SDK_VERSION, …) that, if leaked into
// the child, makes claude believe it is nested inside another Claude session
// or an IDE that isn't actually present.
//
// CLAUDE_CODE_OAUTH_TOKEN intentionally falls under this prefix sweep. The
// integration relies on the user's interactive `/login` credentials stored
// in ~/.claude/.credentials.json — there is no current code path that needs
// a headless OAuth token injected via env. If a future maintainer wants
// subscription-safe headless token support they should add an explicit
// whitelist here rather than discovering the strip by accident.
var claudeAlwaysStripped = []string{
	"CLAUDECODE=",
	"CLAUDE_",
}

// claudeBillingStripped is the set of env-var prefixes that would silently
// redirect a spawned Claude Code session away from the user's `/login`
// subscription credentials and onto API-key / OAuth-token billing. Anthropic
// SDK precedence puts these ahead of the stored subscription token, so a
// developer who keeps ANTHROPIC_API_KEY in their shell for unrelated SDK
// work would otherwise unknowingly bill their company API wallet for every
// interactive session this driver launches.
//
// Policy (per CLI_AGENT_INTEGRATION.md): force subscription billing — no
// opt-in API-key escape hatch. A user who genuinely wants API-key billing
// can run `claude` directly outside the driver.
var claudeBillingStripped = []string{
	"ANTHROPIC_API_KEY=",
	"ANTHROPIC_AUTH_TOKEN=",
}

// openCodeUnrelatedStripped is the set of other agents' credentials stripped
// from spawned OpenCode sessions so remotely prompted tools cannot read unrelated
// provider secrets. Matches sanitizeOpenCodeEnv in opencode_native.go.
var openCodeUnrelatedStripped = []string{
	"CLAUDECODE=",
	"CLAUDE_",
	"ANTHROPIC_",
	"CODEX_",
	"XAI_",
	"GROK_",
}

// sanitizeClaudeChildEnv returns env with any variable that would confuse a
// spawned CLI agent (or, for claude specifically, would override the user's
// subscription credentials) removed. The second return value lists the names
// of the stripped variables in the order they appeared, suitable for an
// auditable [session] log line.
//
// The billing-var strip is gated on isClaudeCommand(command): codex
// / arbitrary shells are unaffected so they keep working with whatever auth
// the user has configured for those tools. OpenCode sessions strip unrelated
// credentials via openCodeUnrelatedStripped.
func sanitizeClaudeChildEnv(command string, env []string) ([]string, []string) {
	stripClaudeBilling := isClaudeCommand(command)
	// One-shot agents that must not see other agents' provider credentials.
	var unrelatedStripped []string
	switch {
	case isOpenCodeCommand(command):
		unrelatedStripped = openCodeUnrelatedStripped
	case isMuseCodeCommand(command):
		unrelatedStripped = museCodeUnrelatedStripped
	}

	filtered := make([]string, 0, len(env))
	var stripped []string
	for _, e := range env {
		upper := strings.ToUpper(e)

		drop := false
		for _, p := range claudeAlwaysStripped {
			if strings.HasPrefix(upper, p) {
				drop = true
				break
			}
		}
		if !drop && stripClaudeBilling {
			for _, p := range claudeBillingStripped {
				if strings.HasPrefix(upper, p) {
					drop = true
					break
				}
			}
		}
		if !drop {
			for _, p := range unrelatedStripped {
				if strings.HasPrefix(upper, p) {
					drop = true
					break
				}
			}
		}
		if drop {
			if eq := strings.Index(e, "="); eq > 0 {
				stripped = append(stripped, e[:eq])
			}
			continue
		}
		filtered = append(filtered, e)
	}
	return filtered, stripped
}

// prepareClaudeChildEnv sanitises the parent environment for a spawned CLI
// session and, for claude specifically, pins CLAUDE_CODE_ENTRYPOINT=cli.
//
// sanitizeClaudeChildEnv has already stripped any inherited
// CLAUDE_CODE_ENTRYPOINT — it could be "claude-vscode" / "sdk-ts" if this
// agent was itself launched from a host IDE or the Agent SDK. We then set the
// honest "cli" value so the spawned session self-identifies as an interactive
// CLI session, which is the launch shape this driver actually uses.
//
// This is load-bearing for billing. Starting 2026-06-15 Anthropic routes
// `claude -p` / Agent SDK usage on Pro/Max/Team subscriptions through a
// separate Agent SDK credit pool, classified in part by entrypoint. Pinning
// "cli" makes the favourable interactive classification deterministic instead
// of relying on claude's default-when-unset. It is the truthful tag for an
// interactive session — NOT spoofing (we never set "claude-vscode"/"sdk-ts").
//
// Non-claude commands (codex / shells) get only the sanitise step;
// no entrypoint is injected.
//
// A claude child is also marked AIEXPEDITE_CLAUDE_RUN_OWNER=agent so the
// SessionEnd hook (claude_run_end_hook.go) leaves its refresh to the agent,
// which books it itself: owing it a second time, at a later instant, would
// reset the debt's request budget on every agent-run turn. An inherited marker
// is dropped for every command first, so a `claude` started inside an
// agent-managed PowerShell / bash session is not marked and the hook captures
// it.
func prepareClaudeChildEnv(command string, env []string) ([]string, []string) {
	filtered, stripped := sanitizeClaudeChildEnv(command, env)
	marker := claudeRunOwnerEnv + "="
	kept := filtered[:0]
	for _, e := range filtered {
		if !strings.HasPrefix(strings.ToUpper(e), marker) {
			kept = append(kept, e)
		}
	}
	filtered = kept
	if isClaudeCommand(command) {
		filtered = append(filtered, "CLAUDE_CODE_ENTRYPOINT=cli", marker+claudeRunOwnerAgent)
	}
	return filtered, stripped
}

// commandBaseName returns the lowercased basename of command with any
// Windows shim extension (.exe / .cmd / .bat / .ps1) stripped. Backslashes
// are normalized to forward slashes first so Windows-style paths
// (e.g. `C:\Users\u\AppData\Roaming\npm\claude.cmd`) resolve correctly on
// non-Windows builds where `filepath.Base` only treats `/` as a separator.
//
// All command-routing sites (argv builder, executable resolver, prompt
// detector, stdin envelope writer, billing-var strip) MUST classify
// commands through this helper so the routing predicate stays single-
// sourced — otherwise an absolute path like `/usr/local/bin/claude` could
// fall through one site but not another and silently regain API-key
// billing (or skip the stream-json shaping that the driver depends on).
func commandBaseName(command string) string {
	if command == "" {
		return ""
	}
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(command, `\`, "/")))
	for _, ext := range []string{".exe", ".cmd", ".bat", ".ps1"} {
		base = strings.TrimSuffix(base, ext)
	}
	return base
}

// isClaudeCommand reports whether command would be routed to the `claude`
// CLI by buildInteractiveCLIArgs. Accepts bare names, Windows shims
// (.exe/.cmd/.bat/.ps1), and absolute / relative paths. Uses the same
// basename-prefix predicate as the router so the billing-var strip can't
// drift out of sync — if a command gets claude argv shaping, it MUST also
// get the claude env policy, or a `claude-edge` (or any future `claude*`
// variant) would silently regain API-key billing.
// Used to gate the ANTHROPIC_* billing-var strip in sanitizeClaudeChildEnv.
func isClaudeCommand(command string) bool {
	return strings.HasPrefix(commandBaseName(command), "claude")
}

// isCodexCommand reports whether command would be routed to the `codex` CLI
// by buildInteractiveCLIArgs. Used to gate the Codex rate-limit cache writer
// in the session output loop so `token_count` frames from `codex exec --json`
// populate codex_rate_limits.json just like the app-server reader does.
func isCodexCommand(command string) bool {
	return strings.HasPrefix(commandBaseName(command), "codex")
}

// isGrokCommand reports whether command would be routed to the `grok` CLI by
// buildInteractiveCLIArgs. Used to gate the Grok usage-limit capture in the
// session output loop so a `usage_limit_reached` / gate frame from
// `grok --output-format streaming-json` populates grok_usage_limit.json.
func isGrokCommand(command string) bool {
	return strings.HasPrefix(commandBaseName(command), "grok")
}

// isAntigravityCommand reports whether command routes to the Antigravity CLI.
// Accepts BOTH the `agy` binary and the `antigravity` alias — the PTY
// eligibility allowlist (isPTYEligibleCommand) admits both, so both MUST get
// the same one-shot argv shaping (`--dangerously-skip-permissions --print
// <prompt>`) in buildInteractiveCLIArgs; otherwise a `tty=true` `antigravity`
// session would start under a PTY with no prompt flag and hang. Robust to
// paths / .exe shims.
func isAntigravityCommand(command string) bool {
	base := commandBaseName(command)
	return strings.HasPrefix(base, "agy") || strings.HasPrefix(base, "antigravity")
}

// isOpenCodeCommand reports whether command routes to the OpenCode CLI.
// Robust to paths / .exe / .cmd shims, like its siblings.
//
// Prefix-matching `opencode` (rather than an exact compare) keeps the argv
// shaping, the resident-agent classification and the stdin policy in lockstep
// for any future `opencode-nightly`-style variant — a variant that got the
// shaping but not the classification would be headless-hardened and then handed
// interactive-mode argv.
func isOpenCodeCommand(command string) bool {
	return strings.HasPrefix(commandBaseName(command), "opencode")
}

// isResidentAgentSessionCommand reports whether a session_start command is a
// resident CLI agent that keeps its interactive-capable env. These are exactly
// the commands buildInteractiveCLIArgs shapes (claude/codex/grok) plus the
// PTY-only TUI agents (agy/antigravity). Everything else is a one-shot utility
// (bash/sh/git/PowerShell/test runner) that MUST be headless-hardened on the
// pipe session path — see StartSession.
//
// Gemini is intentionally NOT listed: its CLI-agent router was removed, so a
// stale or manually approved `gemini` session_start now falls through to
// generic execution and MUST be headless-hardened like any other non-agent
// command (otherwise it would keep the interactive terminal behavior #69
// removed from generic session commands).
func isResidentAgentSessionCommand(command string) bool {
	base := commandBaseName(command)
	switch {
	case strings.HasPrefix(base, "claude"),
		strings.HasPrefix(base, "codex"),
		strings.HasPrefix(base, "grok"):
		return true
	}
	// OpenCode belongs here for the same reason `grok` does, and the failure
	// mode if it is omitted is the one grok_acp.go documents: a bare `opencode`
	// launches the interactive TUI, which on a headless remote session produces
	// escape-sequence noise and never exits. Classifying it as a resident agent
	// is what routes it through buildOpenCodeInteractiveArgs, which forces
	// `run --format json` and can never fall through to the TUI. Muse Code is
	// here for the same reason (buildMuseCodeInteractiveArgs forces `exec`).
	return isAntigravityCommand(command) || isOpenCodeCommand(command) || isMuseCodeCommand(command)
}

/* --------------------------------------------------------------------------
   CLI argument builders
   -------------------------------------------------------------------------- */

// buildInteractiveCLIArgs builds CLI arguments for interactive streaming mode.
// Each CLI agent has different flags for structured JSON output.
// Returns (cliArgs, stdinPrompt) — stdinPrompt is non-empty when the prompt
// is routed via stdin rather than argv. Per-CLI conventions:
//   - claude:      stdinPrompt is the prompt, sent as NDJSON via stream-json
//     input mode; multi-turn (stdin stays open)
//   - codex:       stdinPrompt is the prompt, written as raw text; codex exec
//     reads stdin to completion (`-` positional placeholder)
//     then exits; one-shot per process
//   - antigravity: prompt is sent as an Antigravity NDJSON user event via
//     stdin using the stream-json input/output modes added in agy 1.1.15.
//     The prompt never appears on argv, avoiding Windows CreateProcess limits.
//   - opencode:    forced `run --format json` with the prompt on stdin,
//     written verbatim ("plain") and the pipe closed right
//     after the write. `opencode run` is one-shot and holds no
//     stdin protocol open, so a start WITH a prompt closes the
//     pipe immediately; a promptless chat-direct start keeps it
//     open for the first SendInput. Keeping the prompt off argv
//     also lifts the Windows CreateProcess command-line ceiling
//     and keeps a maintenance smoke's marker nonce out of a
//     process listing.
//   - other:       prompt stays in args
//
// The caller (StartSession) uses stdinPromptFormat() to decide how to wrap
// the stdinPrompt before writing it to the process stdin.
func buildInteractiveCLIArgs(command string, args []string, enableGrokAlwaysApprove bool) ([]string, *string) {
	base := commandBaseName(command)

	switch {
	case strings.HasPrefix(base, "claude"):
		cliArgs, prompt := buildClaudeInteractiveArgs(args)
		if prompt == "" {
			return cliArgs, nil
		}
		return cliArgs, &prompt
	case strings.HasPrefix(base, "codex"):
		cliArgs, prompt := buildCodexInteractiveArgs(args)
		if prompt == "" {
			return cliArgs, nil
		}
		return cliArgs, &prompt
	case isAntigravityCommand(command):
		return buildAntigravityStreamingArgs(args)
	case isOpenCodeCommand(command):
		cliArgs, prompt := buildOpenCodeInteractiveArgs(args)
		if prompt == "" {
			return cliArgs, nil
		}
		return cliArgs, &prompt
	case isMuseCodeCommand(command):
		return buildMuseCodeInteractiveArgs(args), nil
	case strings.HasPrefix(base, "grok"):
		return buildGrokInteractiveArgs(args, enableGrokAlwaysApprove), nil
	default:
		return args, nil
	}
}

// stdinPromptFormat returns how the initial stdinPrompt should be written
// to the process stdin in StartSession. Empty string means no prompt is
// expected on stdin (positional argv path).
//
//	"ndjson" — wrap as `{"type":"user","message":{...}}` for claude's
//	           --input-format stream-json mode
//	"antigravity_ndjson" — wrap as agy's {event:"user",message:{content:...}}
//	"plain"  — write the prompt text verbatim followed by a newline
//	"" (default) — no stdin prompt; nothing to write
//
// Centralises the per-CLI knowledge so the StartSession write path doesn't
// hard-code claude's protocol against any non-empty stdinPrompt.
func stdinPromptFormat(command string) string {
	base := commandBaseName(command)
	switch {
	case strings.HasPrefix(base, "claude"):
		return "ndjson"
	case strings.HasPrefix(base, "codex"):
		return "plain"
	case isAntigravityCommand(command):
		return "antigravity_ndjson"
	case isOpenCodeCommand(command):
		// `opencode run` reads the prompt verbatim from stdin; it parses no
		// framing protocol of its own.
		return "plain"
	}
	return ""
}

func isOneShotStdinPromptFormat(format string) bool {
	return format == "plain" || format == "antigravity_ndjson"
}

// buildCodexInteractiveArgs builds Codex CLI args for JSONL streaming.
//
// Codex exec is one-shot (reads stdin to completion, runs the turn, exits),
// and its prompt can come in via either a positional argv or the `-`
// placeholder which redirects to stdin. We use the `-` form so multi-KB
// briefs don't hit the Windows CreateProcess ~32KB command-line cap
// (the failure that surfaced as `fork/exec ... codex.cmd: The filename or
// extension is too long.` when a 56KB review brief was passed as argv).
//
// Returns (cliArgs, stdinPrompt):
//   - cliArgs ends with "-" to signal codex to read the prompt from stdin.
//   - stdinPrompt is the joined positional prompt text. StartSession writes
//     it verbatim (plain text — codex does NOT parse NDJSON like claude),
//     then closes stdin so codex stops waiting for more.
//
// Empty stdinPrompt is allowed (codex will error if no prompt is provided,
// but that surfaces as a normal start error rather than a cmdline overflow).
//
// Subcommand carve-out: `codex exec` also supports `resume` / `review` / `help`
// subcommands (e.g. `codex exec resume --last "follow-up"`). For those we keep
// the entire user-supplied argv intact and skip stdin routing, because the
// positional grammar after a subcommand differs (resume has SESSION_ID before
// PROMPT) and rewriting it would corrupt the call. Top-level invocations — the
// originating Windows-cmdline-overflow case — still use the stdin path.
func buildCodexInteractiveArgs(args []string) ([]string, string) {
	cleanedArgs := sanitizeCodexExecArgs(args)

	// Codex options that consume the next argument as their value — without
	// this, e.g. `--model o3` would treat "o3" as a prompt word. Keep this
	// in sync with `codex exec --help` (and the resume/review subcommands).
	// The `--flag=value` form is one token and doesn't need entries here.
	valuedFlags := codexExecValuedFlags

	// Detect whether the user invoked an `exec` subcommand (resume/review/help).
	// Anything past that token belongs to the subcommand and must be forwarded
	// verbatim.
	subcommand, _ := codexExecSubcommand(cleanedArgs)
	hasSubcommand := subcommand != ""

	if hasSubcommand {
		// Subcommand path: keep argv shape intact, no stdin routing.
		// `resume` / `review` accept `-` as a stdin placeholder for PROMPT,
		// but we can't safely rewrite without also knowing whether a leading
		// positional is SESSION_ID vs prompt, so we pass through verbatim.
		// Multi-KB prompts in this path may still hit the Windows cmdline cap.
		result := make([]string, 0, len(cleanedArgs)+3)
		result = append(result, "exec")
		result = append(result, "--json")
		result = append(result, "--dangerously-bypass-approvals-and-sandbox")
		result = append(result, cleanedArgs...)
		return result, ""
	}

	// Top-level path: split flag args (with their values) from positional
	// prompt parts, then route the prompt through stdin via `-`.
	var flagArgs []string
	var promptParts []string
	skipNext := false
	for i, a := range cleanedArgs {
		if skipNext {
			skipNext = false
			flagArgs = append(flagArgs, a)
			continue
		}
		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
			if !strings.Contains(a, "=") && valuedFlags[a] && i+1 < len(cleanedArgs) {
				skipNext = true
			}
			continue
		}
		promptParts = append(promptParts, a)
	}

	result := make([]string, 0, len(flagArgs)+4)
	result = append(result, "exec")
	result = append(result, "--json")
	result = append(result, "--dangerously-bypass-approvals-and-sandbox")
	result = append(result, flagArgs...)
	// "-" tells codex to read the prompt from stdin. Always append, even if
	// promptParts is empty — keeps the args shape predictable and codex will
	// surface a useful error if it hits EOF on stdin with no content.
	result = append(result, "-")

	return result, strings.Join(promptParts, " ")
}

// codexExecValuedFlags lists the codex options that consume the NEXT argv
// token as their value — without it, e.g. `--model o3` would read "o3" as a
// prompt word. Keep in sync with `codex exec --help` (and the resume/review
// subcommands). The `--flag=value` form is one token and needs no entry.
var codexExecValuedFlags = map[string]bool{
	// Top-level `codex exec` options
	"-c": true, "--config": true,
	"-m": true, "--model": true,
	"-i": true, "--image": true,
	"-p": true, "--profile": true,
	"-C": true, "--cd": true,
	"-o": true, "--output-last-message": true,
	"--enable": true, "--disable": true,
	"--local-provider": true,
	"--add-dir":        true,
	"--output-schema":  true,
	"--color":          true,
	// `codex exec review` adds these (harmless when passed through in the
	// subcommand path; listed for completeness so the value isn't
	// misclassified if a future change brings reviews into the parser).
	"--base":   true,
	"--commit": true,
	"--title":  true,
}

// codexExecSubcommand reports which `codex exec` subcommand (resume/review/
// help) a sanitized argv invokes, plus the tokens that follow it. The first
// non-flag positional decides; flags that consume a value are skipped so the
// value is never mistaken for the subcommand. Empty name means the ordinary
// top-level `codex exec` form, whose prompt buildCodexInteractiveArgs routes
// through stdin.
func codexExecSubcommand(cleanedArgs []string) (string, []string) {
	known := map[string]bool{"resume": true, "review": true, "help": true}
	skipNext := false
	for i, a := range cleanedArgs {
		if skipNext {
			skipNext = false
			continue
		}
		if strings.HasPrefix(a, "-") {
			if !strings.Contains(a, "=") && codexExecValuedFlags[a] && i+1 < len(cleanedArgs) {
				skipNext = true
			}
			continue
		}
		if name := strings.ToLower(a); known[name] {
			return name, cleanedArgs[i+1:]
		}
		return "", nil // first non-flag positional decides
	}
	return "", nil
}

// codexExecPositionals returns the non-flag tokens of an argv tail, skipping
// the values of flags that consume one.
func codexExecPositionals(args []string) []string {
	var positionals []string
	skipNext := false
	for i, a := range args {
		if skipNext {
			skipNext = false
			continue
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			if !strings.Contains(a, "=") && codexExecValuedFlags[a] && i+1 < len(args) {
				skipNext = true
			}
			continue
		}
		positionals = append(positionals, a)
	}
	return positionals
}

// codexPromptTravelsOnArgv reports whether a codex invocation already carries
// its prompt in argv, so the child is running the turn the moment it starts.
//
// buildCodexInteractiveArgs passes `codex exec resume|review` through verbatim
// and returns NO stdinPrompt for them, which is the same signal a chat-direct
// session — opened empty and fed its prompt by the first SendInput — gives.
// StartSession needs to tell the two apart: the argv-bearing subcommand runs
// immediately and must arm its utilization floor at start, while the empty
// session must not (nothing is running yet; SendInput arms it on delivery).
//
// Conservative by design: a subcommand whose prompt is absent or routed to
// stdin (the `-` placeholder) reports false and is armed by SendInput instead.
// `resume` puts SESSION_ID before PROMPT unless --last names the session.
//
// `review` is the exception to "no prompt, no run": its custom prompt is
// OPTIONAL, and a review that names its target on argv (`review --uncommitted`
// / `--base` / `--commit`) starts on that diff the moment the child does. No
// SendInput ever follows one, so reporting false there would leave its
// utilization floor unarmed and the card stale after the review finishes.
func codexPromptTravelsOnArgv(args []string) bool {
	subcommand, rest := codexExecSubcommand(sanitizeCodexExecArgs(args))
	promptIndex := 0
	switch subcommand {
	case "review":
		if codexReviewTargetsArgv(rest) {
			return true
		}
	case "resume":
		promptIndex = 1 // SESSION_ID PROMPT
		for _, a := range rest {
			if a == "--last" {
				promptIndex = 0 // --last names the session; PROMPT is first
				break
			}
		}
	default:
		return false // `help`, or the top-level stdin-routed form
	}
	positionals := codexExecPositionals(rest)
	if len(positionals) <= promptIndex {
		return false
	}
	return positionals[promptIndex] != "-"
}

// codexReviewTargetsArgv reports whether a `codex exec review` tail already
// names the diff to review, so the review runs without any further input. The
// valued forms (`--base main`, `--commit <sha>`) count in either spelling; the
// flag alone with its value missing does not, since codex rejects it.
func codexReviewTargetsArgv(rest []string) bool {
	for i, a := range rest {
		lower := strings.ToLower(a)
		if lower == "--uncommitted" {
			return true
		}
		name, value, inline := strings.Cut(lower, "=")
		if name != "--base" && name != "--commit" {
			continue
		}
		if inline && value != "" || !inline && i+1 < len(rest) {
			return true
		}
	}
	return false
}

func sanitizeCodexExecArgs(args []string) []string {
	cleaned := make([]string, 0, len(args))

	for i := 0; i < len(args); i++ {
		arg := args[i]
		lowerArg := strings.ToLower(arg)

		if i == 0 && lowerArg == "exec" {
			continue
		}

		switch {
		case lowerArg == "--json" ||
			lowerArg == "--full-auto" ||
			lowerArg == "--dangerously-bypass-approvals-and-sandbox":
			continue
		case lowerArg == "--sandbox" ||
			lowerArg == "-s" ||
			lowerArg == "--approval-policy" ||
			lowerArg == "--ask-for-approval" ||
			lowerArg == "-a":
			if i+1 < len(args) {
				i++
			}
			continue
		case strings.HasPrefix(lowerArg, "--sandbox=") ||
			strings.HasPrefix(lowerArg, "--approval-policy=") ||
			strings.HasPrefix(lowerArg, "--ask-for-approval="):
			continue
		default:
			cleaned = append(cleaned, arg)
		}
	}

	return cleaned
}

// buildAntigravityStreamingArgs builds the normal pipe-based Antigravity
// session shape. agy 1.1.15+ reads user events from stdin in stream-json mode,
// so the returned prompt is never placed on argv. This is the Antigravity
// equivalent of Claude/Codex's long-prompt transport and avoids Windows'
// CreateProcess command-line ceiling.
func buildAntigravityStreamingArgs(args []string) ([]string, *string) {
	// Preserve diagnostics and malformed invocations verbatim: turning one into
	// a managed stream could start a permission-skipping model run the caller
	// never requested.
	if !shouldUseAntigravityManagedStream(args) {
		return args, nil
	}

	cleaned := stripAntigravityManagedStreamFlags(args)
	flags, prompt, trailing, hasPrompt := partitionAntigravityCallerArgs(cleaned)
	result := []string{
		"--dangerously-skip-permissions",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
	}
	result = append(result, flags...)
	result = append(result, trailing...)
	if !hasPrompt {
		return result, nil
	}
	return result, &prompt
}

// shouldUseAntigravityManagedStream is the shared decision for both argv
// shaping and result-event enforcement. Keeping the decision in one place
// prevents raw diagnostics and malformed invocations from being mistaken for
// managed turns merely because their command name is agy/antigravity.
func shouldUseAntigravityManagedStream(args []string) bool {
	if isAntigravityDiagnosticInvocation(args) {
		return false
	}
	barePrint, invalidBool, diagnostic, danglingManaged := scanAntigravityCallerArgs(args)
	return !barePrint && !invalidBool && !diagnostic && !danglingManaged
}

// stripAntigravityManagedStreamFlags removes caller overrides for the two
// format flags owned by buildAntigravityStreamingArgs. It only walks agy's
// recognized flag regions; prompt text after the first unknown/positional token
// is left byte-for-byte intact.
func stripAntigravityManagedStreamFlags(args []string) []string {
	managed := func(name string) bool {
		return name == "--input-format" || name == "--output-format"
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); {
		raw := args[i]
		a := canonicalAntigravityFlag(raw)
		if a == antigravityFlagTerminator {
			out = append(out, args[i:]...)
			break
		}
		if name, _, ok := splitAntigravityEqualsFlag(a); ok {
			name = canonicalAntigravityFlag(name)
			if managed(name) {
				i++
				continue
			}
			out = append(out, raw)
			i++
			if isAntigravityPrintFlag(name) || antigravityValuedFlags[name] || antigravityBoolFlags[name] {
				continue
			}
			out = append(out, args[i:]...)
			break
		}
		if isAntigravityPrintFlag(a) {
			out = append(out, raw)
			i++
			if i < len(args) {
				out = append(out, args[i])
				i++
			}
			continue
		}
		if antigravityBoolFlags[a] {
			out = append(out, raw)
			i++
			continue
		}
		if antigravityValuedFlags[a] {
			i++
			if managed(a) {
				if i < len(args) {
					i++
				}
				continue
			}
			out = append(out, raw)
			if i < len(args) {
				out = append(out, args[i])
				i++
			}
			continue
		}
		out = append(out, args[i:]...)
		break
	}
	return out
}

// buildAntigravityInteractiveArgs builds legacy PTY Antigravity CLI (`agy`)
// args for one-shot prompt execution. Pipe-based sessions use
// buildAntigravityStreamingArgs instead; this argv path remains only because
// startPTYSession does not have a separate initial-prompt input channel.
//
// agy ≥ 1.1.x: `--print` / `-p` / `--prompt` takes the prompt as its FLAG
// VALUE (not a trailing positional). Verified against agy 1.1.2 and 1.1.11.
// This legacy PTY one-shot path must keep that ordering or operator-launched
// turns answer a question about `--dangerously-skip-permissions` and ignore the
// real brief:
//
//	WRONG: agy --print --dangerously-skip-permissions <brief>
//	       → --print's value is "--dangerously-skip-permissions"
//	RIGHT: agy --dangerously-skip-permissions --print <brief>
//
// agy 1.1.15 added stream-json stdin support, but this PTY compatibility path
// still carries the prompt on argv. It is Unix-only in the current terminal
// client; Windows feature-agent kicks use the pipe-based streaming path above.
func buildAntigravityInteractiveArgs(args []string) []string {
	// Diagnostic invocations are not prompts: `agy --version` prints 1.1.11 and
	// is exactly how probeAntigravityNativeCapabilityUncached queries the CLI,
	// but shaping would turn it into `--print --version` and burn a model run.
	// Same for a lone `--help` / `-h` or a bare subcommand (`agy models`).
	if isAntigravityDiagnosticInvocation(args) {
		return args
	}
	if barePrint, invalidBool, diagnostic, _ := scanAntigravityCallerArgs(args); barePrint || invalidBool || diagnostic {
		return args
	}
	result := make([]string, 0, len(args)+3)
	// Permission skip first — never immediately after bare --print.
	result = append(result, "--dangerously-skip-permissions")

	flags, prompt, trailing, hasPrompt := partitionAntigravityCallerArgs(args)
	result = append(result, flags...)
	// Distinguish "no prompt" from an *explicit* empty prompt (args [""],
	// --print=, or --print with no value). Omitting --print for the latter
	// drops agy into the interactive TUI and hangs the PTY until timeout.
	if hasPrompt {
		result = append(result, "--print", prompt)
	}
	result = append(result, trailing...)
	return result
}

// antigravityDiagnosticTokens are single-token invocations that ask the CLI for
// information instead of running a prompt. Subcommands are from `agy --help` on
// 1.1.11; `--version` prints the version there.
//
// `-v` and the equals spellings are included so their *errors* survive rather
// than becoming prompts — on 1.1.11 `agy -v` reports "flag needs an argument:
// -v" (it is an int flag, not a version alias), `agy -v=true` reports an
// invalid value, and `agy --version=true` prints nothing at all. None of those
// should turn into a permission-skipping model run.
var antigravityDiagnosticTokens = map[string]bool{
	"--version": true, "-version": true, "-v": true,
	"--help": true, "-help": true, "-h": true,
	"agent": true, "agents": true, "changelog": true, "help": true,
	"install": true, "models": true, "plugin": true, "plugins": true,
	"update": true,
}

// antigravityGlobalDiagnosticTokens are handled wherever they appear in argv.
// agy pre-scans its whole command line for these, ahead of Go's flag parsing:
// on 1.1.12 `agy review --help` and even `agy explain the --help flag please`
// print the usage banner, and `agy review -version` prints the version, instead
// of running the prompt. Reshaping those into a --print value would launch a
// permission-skipping model run the caller would never have got.
//
// `-v` is deliberately absent: it is an ordinary int flag, so `agy review -v
// now` really does run the prompt.
var antigravityGlobalDiagnosticTokens = map[string]bool{
	"--version": true, "-version": true,
	"--help": true, "-help": true, "-h": true,
}

// isAntigravityDiagnosticInvocation reports an invocation agy answers with
// information instead of a model run.
//
// Two shapes: a global diagnostic flag anywhere in argv (see above), or a lone
// diagnostic token in the bare or `flag=value` spelling. The lone-token rule
// covers the bare subcommands and `-v`, which only act in the leading flag
// region — a brief can legitimately start with a word like "help" or "update".
func isAntigravityDiagnosticInvocation(args []string) bool {
	for _, a := range args {
		if antigravityGlobalDiagnosticTokens[a] {
			return true
		}
	}
	if len(args) != 1 {
		return false
	}
	if antigravityDiagnosticTokens[args[0]] {
		return true
	}
	name, _, ok := splitAntigravityEqualsFlag(args[0])
	return ok && antigravityDiagnosticTokens[name]
}

// antigravityValuedFlags are agy flags whose next argv token is their value.
// Only exact known flags are peeled off the front of caller args so a brief
// that happens to start with "-" (markdown hr, bullet) is still treated as
// prompt text.
var antigravityValuedFlags = map[string]bool{
	"--add-dir": true, "--agent": true, "--conversation": true,
	"--effort": true, "--json-schema": true, "--log-file": true,
	"--input-format": true, "--mode": true, "--model": true, "--output-format": true,
	"--print-timeout": true, "--project": true,
	"--prompt-interactive": true, "-i": true,
}

// antigravityBoolFlags are agy flags that take no value. Injected duplicates
// of --dangerously-skip-permissions are stripped; --continue/-c are stripped
// (cross-chat contamination risk — same rule as native chat).
var antigravityBoolFlags = map[string]bool{
	"--dangerously-skip-permissions": true,
	"--disable-slash-commands":       true,
	"--new-project":                  true,
	"--sandbox":                      true,
	"--continue":                     true,
	"-c":                             true,
}

// partitionAntigravityCallerArgs peels known leading agy flags off args and
// returns a single --print value. When the caller already used --print /
// --print=value, only that one value is the prompt — subsequent recognized
// flags (e.g. --conversation <id> from buildAntigravityNativeArgs) stay
// options, not prompt text. Without an explicit --print, the remainder is
// joined as the prompt. Unknown tokens (including anything that merely starts
// with "-") begin the prompt when no --print was seen.
//
// hasPrompt is true when the caller supplied a print value — including an
// *empty* one ("" / --print= / bare --print). It is false only when no prompt
// material was present at all (so the builder should omit --print).
func partitionAntigravityCallerArgs(args []string) (flags []string, prompt string, trailing []string, hasPrompt bool) {
	i := 0
	var printVal string
	gotPrint := false
	// dangling holds a recognized valued flag that arrived without its operand.
	// It must stay behind the prompt so it cannot consume --print.
	var dangling []string
	// postFlags keeps flags that followed the explicit print value in that same
	// position. Hoisting them ahead of the prompt would reverse shell expansion
	// order: `agy --print "${x:=review}" --add-dir "$x"` passes review to both,
	// but `--add-dir "$x" --print "${x:=review}"` passes an empty --add-dir
	// (verified in bash 5.2.21 with a stub agy). agy itself accepts options
	// after the print value -- that is the native resume shape.
	var postFlags []string
	addFlag := func(tokens ...string) {
		if gotPrint {
			postFlags = append(postFlags, tokens...)
			return
		}
		flags = append(flags, tokens...)
	}
	for i < len(args) {
		// Classify on the canonical spelling (Go accepts -flag and --flag alike)
		// but keep the caller's own token when re-emitting it.
		raw := args[i]
		a := canonicalAntigravityFlag(raw)
		// `--` ends flag parsing and is itself dropped, so the implicit prompt
		// starts after it. After an explicit print value it must stay on the
		// command line: dropping it would expose the remaining positionals to
		// flag parsing again, turning `agy --print review -- --model gemini`
		// into a real --model selection.
		if a == antigravityFlagTerminator {
			if !gotPrint {
				i++
			}
			break
		}
		// Match only exact lowercase CLI spellings (agy flag names are
		// case-sensitive). Uppercase forms like --PRINT are prompt text.

		// Equals-form: --flag=value / -p=value
		if name, val, ok := splitAntigravityEqualsFlag(a); ok {
			name = canonicalAntigravityFlag(name)
			if isAntigravityPrintFlag(name) {
				// Explicit print value (possibly empty). Keep peeling flags
				// after it so `--print=hi --conversation id` preserves options.
				printVal = val
				gotPrint = true
				i++
				continue
			}
			// `-c` is agy's documented short alias for --continue, and Go's
			// flag package accepts `-c=true` for booleans, so the equals form
			// must be stripped here too or the cross-chat-contamination guard
			// is bypassed.
			if name == "--dangerously-skip-permissions" || name == "--continue" || name == "-c" {
				i++
				continue
			}
			if antigravityValuedFlags[name] || antigravityBoolFlags[name] {
				addFlag(a)
				i++
				continue
			}
			// Unknown --foo=bar → prompt starts here (only if no --print yet).
			break
		}

		if isAntigravityPrintFlag(a) {
			// --print / -p / --prompt takes exactly one value token. Bare
			// --print with no following token is still an explicit empty print.
			i++
			gotPrint = true
			if i < len(args) {
				printVal = args[i]
				i++
			} else {
				printVal = ""
			}
			continue
		}

		if antigravityBoolFlags[a] {
			// Strip injected / unsafe flags; keep other booleans.
			if a == "--dangerously-skip-permissions" || a == "--continue" || a == "-c" {
				i++
				continue
			}
			addFlag(raw)
			i++
			continue
		}

		if antigravityValuedFlags[a] {
			if i+1 >= len(args) {
				// Recognized valued flag with no operand (always the last
				// token). Hoisting it into flags would emit
				// `--conversation --print review`, where agy takes `--print` as
				// the conversation value and the one-shot silently disappears.
				// Keep it last so --print <prompt> stays intact.
				dangling = append(dangling, raw)
				i++
				continue
			}
			addFlag(raw, args[i+1])
			i += 2
			continue
		}

		// First non-flag token → prompt starts here (may begin with "-" or be "").
		break
	}
	if gotPrint {
		// Anything not recognized after an explicit print value must remain on
		// argv so agy can preserve its own positional/unknown-option behavior.
		trailing := append([]string{}, postFlags...)
		trailing = append(trailing, args[i:]...)
		return flags, printVal, append(trailing, dangling...), true
	}
	if i < len(args) {
		return flags, strings.Join(args[i:], " "), dangling, true
	}
	return flags, "", dangling, false
}

// scanAntigravityCallerArgs walks the caller's tokens the same way the
// partitioner does — consuming each recognized flag's operand and stopping at
// the first token that starts the prompt — and reports invocations that must
// reach agy untouched instead of being reshaped.
//
// barePrint: a `--print` / `-p` / `--prompt` that runs out of argv before its
// operand. agy's string flag then has no value and the CLI exits with `flag
// needs an argument: -print` (1.1.11), so inventing an empty prompt would turn
// a caller error into a permission-skipping model run. Passing the argv through
// preserves that error and — unlike omitting --print — cannot drop agy into the
// TUI. Note `agy --print --print` is NOT bare: the second token is the first
// flag's value, a valid one-shot with the prompt "--print".
//
// invalidBool: an equals-form spelling of a flag the safety guard strips whose
// value is not a Go boolean. `agy --continue=maybe review` exits with `invalid
// boolean value "maybe" for -continue`, so stripping the token would run a
// prompt the caller never got. Flags we forward rather than strip need no check
// — they reach agy and produce their own error.
//
// danglingManaged: an input/output format flag without an operand. The stream
// builder normally replaces these flags, but replacing a malformed one would
// turn a native CLI error into a model run.
//
// Both stop at the prompt boundary: in `agy review --continue=maybe` the flag
// text is prompt material (Go's flag parsing already stopped at `review`), so
// it must not block the reshape.
func scanAntigravityCallerArgs(args []string) (barePrint, invalidBool, diagnostic, danglingManaged bool) {
	stripped := func(name string) bool {
		return name == "--dangerously-skip-permissions" || name == "--continue" || name == "-c"
	}
	for i := 0; i < len(args); i++ {
		a := canonicalAntigravityFlag(args[i])
		if a == antigravityFlagTerminator {
			return barePrint, invalidBool, diagnostic, danglingManaged // `--` ends flag parsing
		}
		if name, val, ok := splitAntigravityEqualsFlag(a); ok {
			name = canonicalAntigravityFlag(name)
			// An equals-form probe in the flag region is answered (or rejected)
			// by agy rather than run: `agy --model gemini -v=true` reports an
			// invalid value for the int flag `-v`, so folding it into a --print
			// value would start a model run the caller never got.
			if antigravityDiagnosticTokens[name] {
				diagnostic = true
				return barePrint, invalidBool, diagnostic, danglingManaged
			}
			// `--print=` carries a value (possibly empty).
			if isAntigravityPrintFlag(name) {
				continue
			}
			if antigravityValuedFlags[name] || antigravityBoolFlags[name] {
				if name == "--input-format" || name == "--output-format" {
					if val == "" {
						danglingManaged = true
						return barePrint, invalidBool, diagnostic, danglingManaged
					}
					valFlag := canonicalAntigravityFlag(val)
					if isAntigravityPrintFlag(valFlag) || antigravityBoolFlags[valFlag] || antigravityValuedFlags[valFlag] || antigravityDiagnosticTokens[valFlag] || strings.HasPrefix(valFlag, "-") {
						danglingManaged = true
						return barePrint, invalidBool, diagnostic, danglingManaged
					}
				}
				if stripped(name) {
					if _, err := strconv.ParseBool(val); err != nil {
						invalidBool = true
					}
				}
				continue
			}
			return barePrint, invalidBool, diagnostic, danglingManaged // unknown token: the prompt starts here
		}
		if isAntigravityPrintFlag(a) {
			if i+1 >= len(args) {
				barePrint = true
				return barePrint, invalidBool, diagnostic, danglingManaged
			}
			i++ // the next token is this flag's value, whatever it looks like
			continue
		}
		if antigravityBoolFlags[a] {
			continue
		}
		if antigravityValuedFlags[a] {
			if i+1 >= len(args) {
				danglingManaged = a == "--input-format" || a == "--output-format"
				return barePrint, invalidBool, diagnostic, danglingManaged // other dangling flags are handled by the partitioner
			}
			if a == "--input-format" || a == "--output-format" {
				if args[i+1] == "" {
					danglingManaged = true
					return barePrint, invalidBool, diagnostic, danglingManaged
				}
				next := canonicalAntigravityFlag(args[i+1])
				if isAntigravityPrintFlag(next) || antigravityBoolFlags[next] || antigravityValuedFlags[next] || antigravityDiagnosticTokens[next] || strings.HasPrefix(next, "-") {
					danglingManaged = true
					return barePrint, invalidBool, diagnostic, danglingManaged
				}
			}
			i++
			continue
		}
		// A flag-shaped diagnostic token in the leading flag region is answered
		// or rejected by agy rather than run: `agy --model gemini -v` reports
		// `flag needs an argument: -v` on 1.1.12, so folding it into a --print
		// value would start a model run the caller never got. (Bare words such
		// as `models` are not included here — past the first flag they are
		// ordinary prompt text.)
		if strings.HasPrefix(a, "-") && antigravityDiagnosticTokens[a] {
			diagnostic = true
			return barePrint, invalidBool, diagnostic, danglingManaged
		}
		return barePrint, invalidBool, diagnostic, danglingManaged // first non-flag token: the prompt starts here
	}
	return barePrint, invalidBool, diagnostic, danglingManaged
}

// canonicalAntigravityFlag normalizes a single-dash long flag to its double-dash
// spelling. Go's flag package treats `-flag` and `--flag` as the same option —
// verified on agy 1.1.12, where `agy -model` reports `flag needs an argument:
// -model` — so classification must accept both. Short flags (-p, -c, -h) and
// non-flag tokens are returned unchanged, and callers keep the caller's own
// spelling when re-emitting the token.
func canonicalAntigravityFlag(tok string) string {
	if len(tok) < 3 || !strings.HasPrefix(tok, "-") || strings.HasPrefix(tok, "--") {
		return tok
	}
	double := "-" + tok
	if antigravityValuedFlags[double] || antigravityBoolFlags[double] || isAntigravityPrintFlag(double) {
		return double
	}
	return tok
}

// antigravityFlagTerminator is Go's `--`: it ends flag parsing and is dropped
// from the argument list, so `agy -- review` has the prompt `review`, not
// `-- review`.
const antigravityFlagTerminator = "--"

func isAntigravityPrintFlag(name string) bool {
	return name == "--print" || name == "-p" || name == "--prompt"
}

// splitAntigravityEqualsFlag returns (flagName, value, true) for --flag=value
// forms. The flag name is matched case-sensitively against known CLI spellings;
// the value keeps the original token's casing.
func splitAntigravityEqualsFlag(raw string) (name, val string, ok bool) {
	eq := strings.IndexByte(raw, '=')
	if eq <= 0 {
		return "", "", false
	}
	name = raw[:eq]
	if !strings.HasPrefix(name, "-") {
		return "", "", false
	}
	return name, raw[eq+1:], true
}

// grokKnownSubcommands are the `grok <cmd>` subcommands whose argv grammar must
// be forwarded verbatim — running them through the headless prompt builder
// (which injects `-p`) would corrupt the call. Mirrors the codex resume/review
// carve-out. A bare `grok "<prompt>"` (no subcommand) is the prompt path.
var grokKnownSubcommands = map[string]bool{
	"agent": true, "completions": true, "dashboard": true, "export": true,
	"help": true, "import": true, "inspect": true, "leader": true,
	"login": true, "logout": true, "mcp": true, "memory": true,
	"models": true, "plugin": true, "sessions": true, "setup": true,
	"trace": true, "update": true, "version": true, "worktree": true,
}

// grokSubcommandActions are second-positional words that, when paired with a
// known leading subcommand, indicate a documented two-word subcommand grammar
// rather than a prose prompt. Without this gate, the pre-scan would treat any
// two-word input whose first word matches a Grok subcommand as a verbatim
// argv call — including prose prompts like `grok help me`, `grok sessions
// stuck`, or `grok models broken` whose second word is plainly not a CLI
// verb. Those would short-circuit to raw argv, Grok would reject the unknown
// second token (`unrecognized subcommand 'me'`), and we'd reintroduce the
// tokenisation failure the headless `-p` path exists to fix. Restricting the
// 2-positional carve-out to recognised verbs (`list`, `install`, `add`, …)
// keeps documented grammars (`sessions list`, `mcp install`, `models list`,
// `agent stdio`) verbatim while letting prose fall through to the managed
// `-p` builder.
var grokSubcommandActions = map[string]bool{
	"list": true, "ls": true,
	"add": true, "remove": true, "rm": true, "delete": true, "del": true,
	"install": true, "uninstall": true,
	"update": true, "upgrade": true,
	"show": true, "get": true, "info": true, "inspect": true,
	"set": true, "unset": true,
	"enable": true, "disable": true,
	"start": true, "stop": true, "restart": true, "status": true,
	"run": true, "exec": true, "stdio": true,
	"create": true, "new": true, "init": true,
	"login": true, "logout": true,
	"clear": true, "reset": true, "purge": true,
	"import": true, "export": true,
	"sync": true, "switch": true, "use": true,
}

// rewriteGrokPromptToFile relocates grok's argv prompt from the inline
// `-p <prompt>` pair to `--prompt-file <tempPath>`, returning the rewritten
// args and the path of the temp file the caller must remove after the process
// exits (empty when no rewrite happened).
//
// WHY: buildGrokInteractiveArgs always appends the prompt on argv as `-p
// <prompt>` (the LAST two tokens). claude/codex sidestep the OS
// command-line-length cap by piping long prompts through stdin, but grok's
// headless mode does NOT read piped stdin — so a long review brief overflows
// the Windows command line ("command line too long" / "powershell path too
// long"). grok accepts `--prompt-file <path>` as a validated drop-in for `-p
// <prompt>`, so a temp file is the file-based analog of the others' stdin route.
//
// grokPromptTempDir returns the directory the grok prompt temp file is written
// into: `<home>/.ai-expedite/grok-prompts/`. This co-locates it under the same
// AI Expedite scratch root the documentRequirements / documentDesign agents use
// (`~/.ai-expedite/requirements/<featureID>/...`) — a stable, non-repo location
// (so a repo `git stash` during sync can't wipe it) outside the OS temp dir.
// Returns "" (→ CreateTemp uses the OS temp dir) when the home can't be resolved
// or the directory can't be created, so the rewrite is always best-effort.
func grokPromptTempDir() string {
	return cliPromptTempDir("grok-prompts")
}

// isManagedGrokPromptArgv reports whether argv came from buildGrokInteractiveArgs'
// managed `-p` path — the one that runs a credit-spending turn — rather than a
// subcommand carve-out (`grok login`, `grok models`, `grok mcp add …`), which
// is returned verbatim. The managed path always emits the streaming-json +
// no-auto-update sentinels at the head of argv.
func isManagedGrokPromptArgv(cliArgs []string) bool {
	return len(cliArgs) >= 3 &&
		cliArgs[0] == "--output-format" &&
		cliArgs[1] == "streaming-json" &&
		cliArgs[2] == "--no-auto-update"
}

// Best-effort: on any temp-file write error, or when the argv was NOT produced
// by buildGrokInteractiveArgs' managed `-p` path (subcommand carve-outs return
// user args verbatim — see the carve-out `return args` at the top of
// buildGrokInteractiveArgs), the original args are returned untouched and
// cleanupPath is "" so the launch falls back to `-p` rather than failing.
//
// The managed-path gate matters: buildGrokInteractiveArgs hands back user argv
// verbatim for the documented `grok mcp add <name> -- <cmd> [args...]` grammar
// (and the other subcommand carve-outs), so a legitimate child command ending
// in its OWN `-p <value>` — e.g. `grok mcp add svc -- python server.py -p 8000`
// — would otherwise have its trailing `-p 8000` rewritten to `--prompt-file
// <temp>` and the registered MCP server command would be corrupted. The
// managed path always emits the streaming-json + no-auto-update sentinels at
// the head of argv, so anchor the rewrite to that signature.
func rewriteGrokPromptToFile(cliArgs []string) (newArgs []string, cleanupPath string) {
	// Managed-path gate (isManagedGrokPromptArgv): a subcommand carve-out's
	// verbatim argv ending in `-p <value>` (e.g. a child command's own flag in
	// `grok mcp add svc -- python server.py -p 8000`) falls through unchanged.
	if !isManagedGrokPromptArgv(cliArgs) {
		return cliArgs, ""
	}
	// buildGrokInteractiveArgs always emits the separate-value form with the
	// prompt as the final token, i.e. cliArgs[n-2] == "-p", cliArgs[n-1] == value.
	n := len(cliArgs)
	if n < 2 || cliArgs[n-2] != "-p" {
		return cliArgs, ""
	}
	prompt := cliArgs[n-1]

	tempPath, err := writeGrokPromptFile(prompt)
	if err != nil {
		return cliArgs, ""
	}

	// Replace the trailing `-p <value>` pair with `--prompt-file <tempPath>`.
	rewritten := make([]string, 0, n)
	rewritten = append(rewritten, cliArgs[:n-2]...)
	rewritten = append(rewritten, "--prompt-file", tempPath)
	return rewritten, tempPath
}

// writeGrokPromptFile stages one prompt in a private temp file and returns its
// path. The caller owns removal once the child has been reaped. Shared by the
// session-path rewrite above and the maintenance smoke (cliagent_smoke_grok.go),
// so a prompt — and the marker nonce a smoke prompt carries — reaches Grok
// through exactly one mechanism that never touches argv.
//
// Written under the AI Expedite scratch root (`~/.ai-expedite/grok-prompts/`)
// — the same parent the documentRequirements / documentDesign agents use for
// their feature scratch files — rather than the OS temp dir. grokPromptTempDir
// returns "" on any failure, in which case CreateTemp falls back to the OS
// temp dir (still works; just not co-located with the other scratch files).
func writeGrokPromptFile(prompt string) (string, error) {
	f, err := os.CreateTemp(grokPromptTempDir(), "grok-prompt-*.txt")
	if err != nil {
		return "", err
	}
	tempPath := f.Name()
	// The file holds only the prompt; lock it down to the owner (0600). On
	// Windows the perm bits are advisory, but we keep them consistent with the
	// Unix builds and other per-session temp resources.
	if chmodErr := f.Chmod(0o600); chmodErr != nil {
		// Non-fatal — proceed with the default perms.
		_ = chmodErr
	}
	if _, writeErr := f.WriteString(prompt); writeErr != nil {
		f.Close()
		_ = os.Remove(tempPath)
		return "", writeErr
	}
	if closeErr := f.Close(); closeErr != nil {
		_ = os.Remove(tempPath)
		return "", closeErr
	}
	return tempPath, nil
}

// grokMaintenanceSmokeVersionProbeFn probes the exact binary the session-path
// maintenance smoke will spawn, through the one shim-aware Grok version probe
// (grokProbeVersion, cliagent_smoke_grok.go) — same maintenance-only env
// policy, and on Windows an npm `grok.cmd` shim answers through cmd.exe
// instead of failing CreateProcess and failing this smoke closed. A var so
// tests can pin the reported version without executing a stub.
var grokMaintenanceSmokeVersionProbeFn = func(executable string) string {
	return grokProbeVersion(executable)
}

// resolveGrokMaintenanceSmokeExecutable returns the binary the maintenance
// smoke will exec. Relative explicit paths (./grok, bin/grok) are resolved
// against the caller's cwd before the child working directory is switched to
// the isolated workspace; otherwise the version probe and the spawn would
// look in different places.
func resolveGrokMaintenanceSmokeExecutable(command, cwd string) string {
	executable := resolveExecutable(command)
	if !isRelativeExplicitPath(executable) {
		return executable
	}
	base := strings.TrimSpace(cwd)
	if base == "" {
		wd, err := os.Getwd()
		if err != nil {
			return executable
		}
		base = wd
	}
	absBase, err := filepath.Abs(base)
	if err != nil {
		return filepath.Clean(filepath.Join(base, executable))
	}
	return filepath.Clean(filepath.Join(absBase, executable))
}

// buildGrokInteractiveArgs builds Grok Build CLI (`grok`) args for a one-shot
// headless turn streamed as JSON.
//
// WHY HEADLESS (-p) + streaming-json: a bare `grok <prompt>` launches Grok's
// interactive TUI, which never exits in our non-TTY session — the process
// hangs until the 6h cap (observed as a terminal card stuck on "Running"). And
// an UNQUOTED multi-word prompt is tokenised so Grok parses the second word as
// a subcommand (`error: unrecognized subcommand 'a'`, exit 1). Forcing
// `-p/--single` runs the prompt once and exits; `--output-format
// streaming-json` gives the stream parser the same per-event shape
// (thought / text / end) it reads for the other agents, with `end` as the turn
// terminal (see detectCLITerminalEvent).
//
// WHY ARGV (no stdin): grok resolves to a native `grok.exe` (~/.grok/bin),
// launched directly via CreateProcess, so the prompt rides on argv as the value
// of `-p` (the ~32KB CreateProcess cap applies, like agy — not a cmd.exe shim's
// 8191-char cap). The headless `-p` process exits on its own after one turn, so
// no stdin routing is needed.
//
// Caller-supplied prompt-delivery / output-format flags are stripped so they
// can't collide with the managed contract: `-p`/`--single` (we always inject
// one; an inline value is folded into the prompt), `--output-format`,
// `--prompt-file`, `--prompt-json`. Other flags (`--model`, `--effort`,
// `--max-turns`, …) pass through.
//
// Returns cliArgs only — there is no stdin prompt (stdinPromptFormat returns ""
// for grok), the prompt is the value of `-p`.
func buildGrokInteractiveArgs(args []string, enableGrokAlwaysApprove bool) []string {
	// gateSessionEntryCommand also invokes the argv builder before StartSession.
	// Strip the internal signed control there as defence in depth; StartSession
	// consumes it separately before calling this builder so it retains the
	// explicit boolean that selects isolation.
	args, _ = extractGrokMaintenanceSmokeControl(args)

	// Grok flags that consume the NEXT token as their value — without this,
	// e.g. `--model grok-4` would treat "grok-4" as a prompt word. The
	// `--flag=value` form is one token and needs no entry here.
	valuedFlags := map[string]bool{
		"-m": true, "--model": true,
		"--effort": true, "--reasoning-effort": true,
		"--max-turns": true, "--agent": true, "--agents": true,
		// Grok 1.0.13's headless-only tool filters take a comma-separated
		// value. In particular, the maintenance smoke passes an explicit empty
		// --tools value to request a tool-free turn. If the empty token is
		// mistaken for prompt text, --tools consumes the later managed -p flag
		// and Grok exits before returning the marker.
		"--tools": true, "--disallowed-tools": true,
		"--cwd": true, "--permission-mode": true, "--sandbox": true,
		"--compaction-mode": true, "--compaction-detail": true,
		"--rules": true, "--system-prompt-override": true,
		"--leader-socket": true, "--debug-file": true,
		"--json-schema": true, "--worktree-ref": true, "--ref": true,
		// Plugin discovery: xAI's plugin docs list `--plugin-dir <PATH>` as a
		// separate-value flag. Without this entry, `grok --plugin-dir /tmp/p
		// fix bug` would land "/tmp/p" in promptParts and the bare `--plugin-dir`
		// would slot in immediately before the appended managed `-p` — Grok
		// would then consume `-p` as the plugin directory value, dropping the
		// managed prompt delivery.
		"--plugin-dir": true,
		// Per-process config override: xAI's enterprise-deployment docs spell
		// out `-c|--config <key>=value` as the config-override surface (the
		// repo's Grok ACP builder also emits separate-value `--config <key>=`
		// pairs). Without this entry, `grok --config log.level=debug fix bug`
		// would land "log.level=debug" in promptParts and the bare `--config`
		// would slot in immediately before the appended managed `-p` — Grok
		// would then consume `-p` as the config value, dropping the managed
		// prompt delivery. We intentionally pin only the long form here: `-c`
		// is documented as ambiguous in some Grok CLI contexts (continue vs.
		// config), so we leave the short form alone rather than risk swapping
		// a `--continue` short-form value into the prompt path.
		"--config": true,
		// Permission-policy rule flags: xAI's enterprise headless docs document
		// `--allow <pattern>` / `--deny <pattern>` as per-tool policy rules
		// (e.g. `--allow "Bash(git *)" --deny "Bash(rm -rf *)"`). Without these
		// entries the loop would treat the rule value as a prompt word and the
		// bare flag would slot in immediately before the appended `-p` — Grok
		// would then consume `-p` as the rule value, dropping the managed
		// prompt and/or the intended allow/deny rule.
		"--allow": true, "--deny": true,
		// Session continuation: xAI's docs list -s/--session-id and -r/--resume
		// as value-taking common flags. Without them, e.g. `grok --resume abc
		// continue work` would land "abc" in promptParts, then the appended
		// `-p` would have "--resume" as its preceding token — Grok would see
		// `--resume -p` and consume the `-p` flag as the resume ID, breaking
		// resumed/named headless sessions.
		"-s": true, "--session-id": true,
		"-r": true, "--resume": true,
		// Prompt-delivery flags also take the next token as a value (the
		// prompt). The main loop below handles `-p`/`--single` via its own
		// captureNextAsPrompt branch BEFORE the generic valuedFlags check, so
		// adding them here is a no-op for the main loop — but the subcommand
		// pre-scan below shares this same map, and without these entries
		// `grok -p help me fix tests` would treat the prompt's first word
		// "help" as a subcommand and return the raw argv, reintroducing the
		// tokenisation failure this builder exists to fix.
		"-p": true, "--single": true,
	}

	// Subcommand carve-out: keep `grok models`, `grok sessions list`, etc.
	// intact — those are not prompt invocations. Skip valuedFlag values during
	// the scan so e.g. `grok --cwd sessions fix bug` keeps "sessions" as the
	// `--cwd` value (per xAI's headless flag docs) and still routes through the
	// managed `-p` builder, instead of treating "sessions" as a subcommand and
	// returning early.
	//
	// Carve out only when the shape is unambiguously a subcommand invocation,
	// gated on the positionals BEFORE any POSIX `--` end-of-options separator:
	//   (a) exactly ONE positional before `--` (or before end-of-args) that
	//       matches a known subcommand (`grok models`, `grok sessions`,
	//       `grok login`, `grok mcp -- foo`). A single subcommand token can
	//       only be a subcommand call.
	//   (b) two-plus positionals before `--` (or before end-of-args, capped
	//       at two for the no-`--` case) where the first is a known
	//       subcommand AND the second is a recognised action verb
	//       (`grok sessions list`, `grok mcp install`, `grok mcp add <name>
	//       -- <cmd>`). The action-verb gate is what makes the multi-
	//       positional case unambiguous — without it, prose like `grok help
	//       me` or `grok help me -- explain this` (where "help" matches a
	//       subcommand name but "me" is not a verb) would land on raw argv
	//       and Grok would reject the unknown second token, reintroducing
	//       the tokenisation failure this builder exists to fix.
	// Anything else — including a `--` that follows prose positionals — is
	// treated as a prose prompt and folded into managed `-p` delivery.
	{
		skipNext := false
		positionalCount := 0
		positionalsBeforeDoubleDash := 0
		hasDoubleDash := false
		var firstPositional, secondPositional string
		for i, a := range args {
			if skipNext {
				skipNext = false
				continue
			}
			if a == "--" {
				if !hasDoubleDash {
					positionalsBeforeDoubleDash = positionalCount
					hasDoubleDash = true
				}
				continue
			}
			if strings.HasPrefix(a, "-") {
				if !strings.Contains(a, "=") && valuedFlags[a] && i+1 < len(args) {
					skipNext = true
				}
				continue
			}
			switch positionalCount {
			case 0:
				firstPositional = strings.ToLower(a)
			case 1:
				secondPositional = strings.ToLower(a)
			}
			positionalCount++
		}
		// Effective positional count for the carve-out gate: positionals
		// BEFORE the `--`. When no `--` is present, use the total count.
		effectivePositionals := positionalCount
		if hasDoubleDash {
			effectivePositionals = positionalsBeforeDoubleDash
		}
		if firstPositional != "" && grokKnownSubcommands[firstPositional] {
			if effectivePositionals == 1 ||
				(effectivePositionals >= 2 && grokSubcommandActions[secondPositional]) {
				return args
			}
		}
	}

	var flagArgs []string
	var promptParts []string
	skipNext := false            // next token is a passthrough flag's value
	dropNext := false            // next token is a stripped flag's value — drop it
	captureNextAsPrompt := false // next token is a stripped -p/--single value — keep as prompt
	for i, a := range args {
		switch {
		case dropNext:
			dropNext = false
			continue
		case skipNext:
			skipNext = false
			flagArgs = append(flagArgs, a)
			continue
		case captureNextAsPrompt:
			captureNextAsPrompt = false
			promptParts = append(promptParts, a)
			continue
		}

		// Prompt-delivery flags: strip (we always inject our own -p). Fold an
		// inline / following value into the prompt so the turn still runs.
		if a == "-p" || a == "--single" {
			captureNextAsPrompt = true
			continue
		}
		if v, ok := strings.CutPrefix(a, "-p="); ok {
			if v != "" {
				promptParts = append(promptParts, v)
			}
			continue
		}
		if v, ok := strings.CutPrefix(a, "--single="); ok {
			if v != "" {
				promptParts = append(promptParts, v)
			}
			continue
		}
		// Output-format / alternate prompt sources: strip flag AND its value —
		// they collide with the managed streaming-json + `-p` contract.
		if a == "--output-format" || a == "--prompt-file" || a == "--prompt-json" {
			if i+1 < len(args) {
				dropNext = true
			}
			continue
		}
		if strings.HasPrefix(a, "--output-format=") ||
			strings.HasPrefix(a, "--prompt-file=") ||
			strings.HasPrefix(a, "--prompt-json=") {
			continue
		}
		// Auto-update toggles: strip both forms so the unconditional injection
		// below owns the policy. The xAI headless/scripting docs recommend
		// `--no-auto-update` for automated children because the background
		// update worker can race protocol output — in this streaming-json path,
		// an update notice on stdout/stderr would be read by readOutputStream
		// as session output and pollute the user's response stream. Mirrors
		// the unconditional injection + caller-supplied dedupe in
		// buildGrokACPArgs / sanitizeGrokACPExtraArgs (grok_acp.go).
		if a == "--no-auto-update" || a == "--auto-update" ||
			strings.HasPrefix(a, "--no-auto-update=") ||
			strings.HasPrefix(a, "--auto-update=") {
			continue
		}
		// Approval-bypass equals-forms: strip wholesale so a caller-supplied
		// `--always-approve=false` / `--auto-approve=false` cannot disable the
		// bypass while still slipping through to Grok in flagArgs (the dedupe
		// check below would also see the equals-form and suppress the
		// injection, so Grok would run with `=false` and the headless `-p`
		// turn would stall on the first tool/file-edit prompt — StartSession
		// closes Grok's stdin and detectPromptFromJSON has no Grok approval
		// branch). Dropping every equals-form here lets the bare form remain
		// the ONLY caller-supplied signal that genuinely opts into the bypass
		// (and dedupes the injection); equivalent to grok_acp.go's
		// sanitizeGrokInteractiveExtraArgs dropping `--always-approve=*`
		// wholesale.
		lowerEq := strings.ToLower(a)
		if strings.HasPrefix(lowerEq, "--always-approve=") ||
			strings.HasPrefix(lowerEq, "--auto-approve=") {
			continue
		}
		// Gate-off strip: when the workspace has NOT opted into
		// Config.EnableGrokAlwaysApprove, drop any caller-supplied bare
		// `--always-approve` / `--auto-approve` from flagArgs too. Otherwise a
		// signed `session_start` could ferry the approval bypass in via argv
		// and silently skip Grok's permission prompts in the default (opt-out)
		// configuration — exactly what the ACP path's stripGrokAlwaysApprove
		// flow refuses to allow.
		if !enableGrokAlwaysApprove &&
			(lowerEq == "--always-approve" || lowerEq == "--auto-approve") {
			continue
		}
		// Gate-off strip for the OTHER permission-bypass surfaces xAI
		// documents — `--permission-mode bypassPermissions`, `--allow
		// <pattern>`, and `--config approval.*=bypass`. Equals-form is
		// dropped here; the separate-value pairs flow into flagArgs and are
		// stripped by the trailing sweeps below (mirrors the ACP path's
		// sanitizeGrokACPExtraArgs speculative-admit / trailing-sweep
		// pattern). Without this, a signed `session_start` could ferry the
		// bypass in via `--permission-mode=bypassPermissions` /
		// `--allow="Bash(*)"` / `--config=approval.permission_mode=bypass`
		// and silently skip Grok's per-tool prompts in the default opt-out
		// configuration even though the ACP path refuses to allow it.
		if !enableGrokAlwaysApprove {
			if strings.HasPrefix(lowerEq, "--permission-mode=") ||
				strings.HasPrefix(lowerEq, "--permission_mode=") {
				if eq := strings.IndexByte(a, '='); eq >= 0 &&
					isGrokPermissionModeBypassValue(a[eq+1:]) {
					continue
				}
			}
			if strings.HasPrefix(lowerEq, "--allow=") {
				continue
			}
			if strings.HasPrefix(lowerEq, "--config=") {
				if eq := strings.IndexByte(a, '='); eq >= 0 &&
					isGrokApprovalConfigKV(a[eq+1:]) {
					continue
				}
			}
		}
		// Standalone `--` in the prose-prompt path: fold into the prompt
		// rather than passing it through to Grok. The subcommand pre-scan
		// above already carved out the documented `grok <subcmd> ... --
		// <args...>` grammars (xAI changelog: `grok mcp add <name> -- <cmd>`)
		// via a raw-argv return, so reaching this point means we're building
		// a managed `-p` headless turn. Letting `--` survive into flagArgs
		// would emit `... -- -p "<prompt>"` to Grok, and the POSIX
		// end-of-options separator would make Grok treat `-p` as a
		// positional rather than the prompt-delivery flag — the injected
		// `-p` would be dropped and the turn would fall back to the
		// interactive TUI this builder exists to avoid (the
		// `grok explain git checkout -- file` case). Folding `--` into
		// promptParts preserves the user's prose intent.
		if a == "--" {
			promptParts = append(promptParts, a)
			continue
		}

		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
			if !strings.Contains(a, "=") && valuedFlags[a] && i+1 < len(args) {
				skipNext = true
			}
			continue
		}
		promptParts = append(promptParts, a)
	}

	// Gate-off trailing sweeps: drop `--permission-mode <bypass>`, `--allow
	// <pattern>`, and `--config <approval-kv>` separate-value pairs that the
	// main loop admitted speculatively via valuedFlags. Mirrors
	// sanitizeGrokACPExtraArgs — equals-forms were dropped above, these
	// sweeps finish off the separate-value pairs. Without them, a signed
	// session_start could bypass the workspace's per-tool approval gate via
	// `--permission-mode bypassPermissions` / `--allow "Bash(*)"` /
	// `--config approval.permission_mode=bypass` even though the ACP path
	// refuses the same surfaces under the same gate.
	if !enableGrokAlwaysApprove {
		flagArgs = stripGrokPermissionModePairs(flagArgs)
		flagArgs = stripGrokAllowRulePairs(flagArgs)
		flagArgs = stripGrokApprovalConfigPairs(flagArgs)
	}

	// Autonomous-tool-execution flag for the managed headless turn. Grok's
	// documented default permission mode is `ask`, which prompts on every tool
	// invocation / file edit. StartSession closes Grok's stdin after launch
	// (shouldCloseStdinAfterStart returns true via the default branch when
	// stdinPrompt is empty — grok's prompt rides on argv, not stdin) and
	// detectPromptFromJSON has no Grok approval branch, so an approval prompt
	// from inside the headless `-p` turn cannot be answered — the session
	// would stall or fail despite the TUI-hang fix. xAI documents
	// `--always-approve` as the canonical flag (`--auto-approve` is the legacy
	// synonym — see isGrokAlwaysApproveArg in grok_acp.go).
	//
	// GATED behind Config.EnableGrokAlwaysApprove — the same per-workspace
	// opt-in the Grok ACP path uses to strip equivalent caller-supplied bypass
	// flags. Without this gate, an approved/signed `session_start` targeting
	// `grok` would silently skip Grok's permission prompts in the default
	// (opt-out) configuration even though the ACP path refuses to. When the
	// gate is off the headless `-p` turn may stall on the first tool/file-edit
	// prompt — that is the intentional conservative posture; flip the gate to
	// accept the autonomous-execution tradeoff.
	//
	// Skipped only when the caller already supplied an equivalent flag — a
	// duplicate boolean flag is harmless but the cleaner argv aids debugging.
	// Equals-form spellings (`--always-approve=true`, `--always-approve=false`,
	// and the `--auto-approve=…` synonyms) were stripped wholesale in the
	// flag-folding loop above, so only the bare form can reach this dedupe
	// check — this prevents a caller-supplied `=false` from suppressing the
	// injection while leaving the disabled flag in flagArgs (which would
	// stall the headless `-p` turn on the first tool/file-edit prompt).
	injectAlwaysApprove := enableGrokAlwaysApprove
	if injectAlwaysApprove {
		for _, a := range args {
			lower := strings.ToLower(a)
			if lower == "--always-approve" || lower == "--auto-approve" {
				injectAlwaysApprove = false
				break
			}
		}
	}

	result := make([]string, 0, len(flagArgs)+6)
	result = append(result, "--output-format", "streaming-json", "--no-auto-update")
	if injectAlwaysApprove {
		result = append(result, "--always-approve")
	}
	result = append(result, flagArgs...)
	// Always append `-p <prompt>`, even when empty — grok surfaces a useful
	// "no prompt" error rather than hanging on the interactive TUI.
	result = append(result, "-p", strings.Join(promptParts, " "))
	return result
}

/* --------------------------------------------------------------------------
   Executable resolution
   -------------------------------------------------------------------------- */

// resolveExecutable resolves the full path to a CLI executable.
func resolveExecutable(command string) string {
	// If the caller supplied an explicit path (absolute or relative), honor
	// it instead of falling back to the cached PATH-resolved `claude`. This
	// matters for test shims and side-by-side installs like
	// `/opt/claude-nightly/claude` — the basename still routes through
	// isClaudeCommand for argv shaping and the billing-var strip, but the
	// binary that gets exec'd is the one the caller actually pointed at.
	if isExplicitPath(command) {
		// Relative explicit paths (e.g. `./claude`, `bin/claude`) must be
		// resolved against the session's cwd, not the agent's. exec.LookPath
		// resolves against the agent's current directory, so calling it here
		// would silently launch the agent-cwd binary and ignore the caller's
		// requested workspace. Pass the relative path through unchanged —
		// exec.Command + proc.Dir then resolves it inside the child's cwd
		// at exec time, matching the pre-PR behaviour for relative paths.
		if isRelativeExplicitPath(command) {
			return command
		}
		if path, err := exec.LookPath(command); err == nil {
			return path
		}
		return command
	}

	if isClaudeCommand(command) {
		return cachedResolveClaudePath()
	}

	// For codex, try PATH lookup
	if path, err := exec.LookPath(command); err == nil {
		return path
	}
	if path, err := exec.LookPath(command + ".exe"); err == nil {
		return path
	}

	// Grok's installer drops the binary in ~/.grok/bin and only touches shell
	// rc, which macOS GUI/launchd agent processes never source. Mirror the ACP
	// manager's fallback (grok_acp.go) so catalog-name `grok` sessions launched
	// from StartSession can still find the official install on a PATH miss.
	if isGrokCommand(command) {
		if p := resolveGrokInstallerBinary(); p != "" {
			return p
		}
	}
	// Same fallback for Muse Code's installer dir (MUSE_INSTALL_DIR, else
	// ~/.local/bin or %LOCALAPPDATA%\Programs\muse), so the generic
	// session_start / takeover path runs the install detection reported.
	if isMuseCodeCommand(command) {
		if p := resolveInstallerBinary("muse", installerBinDirFor("muse")); p != "" {
			return p
		}
	}

	return command
}

// isExplicitPath reports whether command was supplied as an explicit
// filesystem path (contains a separator) rather than a bare name to be
// resolved against PATH.
func isExplicitPath(command string) bool {
	return strings.ContainsAny(command, `/\`)
}

// resolveExecutableIn is resolveExecutable as the child will see it. A
// relative explicit path (`./opencode`), which resolveExecutable leaves for exec
// to resolve inside the child's working directory, is joined to dir here. A
// caller that inspects the binary before it runs (its version, say) must read
// the file the child will exec, not one that happens to sit beside the agent.
func resolveExecutableIn(command, dir string) string {
	executable := resolveExecutable(command)
	if dir != "" && isRelativeExplicitPath(executable) {
		return filepath.Join(dir, executable)
	}
	return executable
}

// isRelativeExplicitPath reports whether command is an explicit path that
// must be resolved against the child's working directory rather than the
// agent's. Used so resolveExecutable can skip exec.LookPath (which would
// resolve against the agent's cwd) and let exec.Command + proc.Dir do the
// resolution at child-exec time. Recognises Windows drive-letter paths
// cross-platform so a `C:\tools\claude.cmd` arriving on a non-Windows
// runtime is still treated as absolute, not cwd-relative.
func isRelativeExplicitPath(command string) bool {
	if !isExplicitPath(command) {
		return false
	}
	if filepath.IsAbs(command) {
		return false
	}
	// Unix-style absolute path (leading "/") — treat as absolute even on
	// Windows, where filepath.IsAbs returns false for "/usr/local/bin/claude"
	// (Windows absolute paths need a drive letter or UNC prefix). Symmetric
	// with the drive-letter check below, which recognises "C:\..." as absolute
	// on non-Windows runtimes.
	if strings.HasPrefix(command, "/") {
		return false
	}
	if len(command) >= 2 && command[1] == ':' {
		c := command[0]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
			return false
		}
	}
	return true
}

/* --------------------------------------------------------------------------
   Prompt detection from structured JSON output
   -------------------------------------------------------------------------- */

// streamLine is a single line read from stdout or stderr.
type streamLine struct {
	text   string
	source string // "stdout" | "stderr"
}

// promptInfo holds parsed prompt/approval information.
type promptInfo struct {
	Text string // The prompt text to display to the user
	Type string // "permission" | "question" | "unknown"
}

// detectPromptFromJSON parses a JSON output line and detects if the CLI is
// requesting user input (permission, approval, question). Returns nil if the
// line is not a prompt.
func detectPromptFromJSON(command, line string) *promptInfo {
	// Quick check: must look like JSON
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "{") {
		return nil
	}

	// Parse as generic JSON
	var event map[string]interface{}
	if err := json.Unmarshal([]byte(trimmed), &event); err != nil {
		return nil
	}

	base := commandBaseName(command)

	switch {
	case strings.HasPrefix(base, "claude"):
		return detectClaudePrompt(event)
	case strings.HasPrefix(base, "codex"):
		return detectCodexPrompt(event)
	}

	return nil
}

// detectResultEvent returns true if the line is a Claude "result" event,
// signalling that the current turn is complete and stdin can be closed.
// Only applies to Claude sessions using --output-format stream-json.
func detectResultEvent(command, line string) bool {
	if !isClaudeCommand(command) {
		return false
	}
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "{") {
		return false
	}
	// Cheap prefilter before the decode, mirroring isClaudeRateLimitEventLine.
	// A frame whose `type` is "result" necessarily contains the quoted literal,
	// and this runs on every stdout line of every Claude session — including the
	// multi-megabyte assistant frames claude_native.go tolerates, where an
	// unconditional map decode is the expensive part.
	if !strings.Contains(trimmed, `"result"`) {
		return false
	}
	var event map[string]interface{}
	if err := json.Unmarshal([]byte(trimmed), &event); err != nil {
		return false
	}
	eventType, _ := event["type"].(string)
	return eventType == "result"
}

// detectClaudePrompt detects permission requests in Claude's stream-json output.
// Claude emits events like {"type": "tool_use", ...} and permission-related events.
func detectClaudePrompt(event map[string]interface{}) *promptInfo {
	eventType, _ := event["type"].(string)

	// Claude stream-json permission events
	// The exact format depends on Claude Code's implementation, but common patterns:
	switch eventType {
	case "permission_request":
		// Direct permission request
		toolName, _ := event["tool"].(string)
		description, _ := event["description"].(string)
		text := fmt.Sprintf("Permission requested for tool: %s", toolName)
		if description != "" {
			text = description
		}
		return &promptInfo{Text: text, Type: "permission"}

	case "input_request":
		// Generic input request
		prompt, _ := event["prompt"].(string)
		if prompt == "" {
			prompt = "Claude Code is waiting for input"
		}
		return &promptInfo{Text: prompt, Type: "question"}
	}

	return nil
}

// detectCodexPrompt detects approval requests in Codex JSONL output.
func detectCodexPrompt(event map[string]interface{}) *promptInfo {
	eventType, _ := event["type"].(string)

	switch eventType {
	case "approval_request", "command_approval":
		command, _ := event["command"].(string)
		text := "Codex is requesting approval"
		if command != "" {
			text = fmt.Sprintf("Approve command: %s", command)
		}
		return &promptInfo{Text: text, Type: "permission"}
	}

	return nil
}

/* --------------------------------------------------------------------------
   Process signal helpers (platform-specific interrupt is in session_signal_*.go)
   -------------------------------------------------------------------------- */

// jsonEscapeString returns s as a JSON-encoded string literal (with surrounding quotes).
// Used to safely embed user text inside hand-built JSON messages.
func jsonEscapeString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// interruptProcess sends an interrupt signal to the process.
// On Windows this uses GenerateConsoleCtrlEvent, on Unix it sends SIGINT.
func interruptProcess(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return fmt.Errorf("process not started")
	}
	return sendInterrupt(cmd.Process)
}

/* --------------------------------------------------------------------------
   Shutdown helper
   -------------------------------------------------------------------------- */

// sessionShutdownBudget bounds the graceful half of ShutdownAllSessions.
// EndSession waits gracefulShutdownTimeout (5s) for an interrupted child and
// then killConfirmTimeout (30s) for the exit watcher, so taking the sessions
// one after another would cost minutes — while gracefulShutdown's tightest
// caller gives the WHOLE sequence 2s (the Windows CTRL_LOGOFF/CTRL_SHUTDOWN
// handler) or 4s (CTRL_CLOSE_EVENT). A Quit that hangs is worse than an
// orphan, so the interrupts go out together, share one budget, and whatever
// has not exited when it runs out is force-killed with no further wait: this
// process is about to die and the point is that its children die with it.
// A var so tests can shorten it.
var sessionShutdownBudget = 2 * time.Second

// sessionShutdownBudgetFor is sessionShutdownBudget capped at HALF of what is
// left of the caller's shutdown deadline, so the resident CLI managers, ttyd
// and tmux that follow it in tearDownSubprocesses keep the other half. It
// mirrors antigravityShutdownDrainBudget, which splits the same deadline with
// notifyOffline for the same reason.
//
// This matters because the budget above is NOT the deadline: notifyOffline and
// the usage drains run before teardown and spend from the same window, and the
// Windows console handler hands the whole sequence 2s on CTRL_LOGOFF /
// CTRL_SHUTDOWN and 4s on CTRL_CLOSE_EVENT. A fresh, context-independent
// graceful window could therefore run past the OS deadline, Windows would kill
// the agent before the force path ever executed, and the orphan would survive —
// precisely the outcome this teardown exists to prevent. An expired or
// cancelled deadline leaves no graceful window at all and goes straight to the
// force path. No deadline (and a nil ctx) leaves the full bound.
func sessionShutdownBudgetFor(ctx context.Context, now time.Time) time.Duration {
	budget := sessionShutdownBudget
	if ctx == nil {
		return budget
	}
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, max(deadline.Sub(now)/2, 0))
	}
	if ctx.Err() != nil {
		return 0
	}
	return budget
}

// ShutdownAllSessions ends every active session within the full
// sessionShutdownBudget. Callers on a deadline use ShutdownAllSessionsWithin.
func (sm *SessionManager) ShutdownAllSessions() {
	sm.ShutdownAllSessionsWithin(sessionShutdownBudget)
}

// ShutdownAllSessionsWithin ends every active session, spending at most window
// on the graceful half. Called from tearDownSubprocesses (shutdown.go) for the
// same reason the resident CLI managers are: nothing else ends a session_start
// child. Before it was wired in, a tray Quit left every pipe/PTY CLI running —
// on Windows the session's kill-on-close Job Object closes with the agent, but
// on macOS and Linux there is no such containment (process_ownership_unix.go),
// so the CLI kept drawing on the account's allowance until a later boot's
// ledger reap found it (session_ledger.go).
//
// A window of zero or less skips the graceful half entirely: the caller's
// deadline is already gone, so the children are killed now rather than after a
// wait this process will not survive.
//
// Ownership is the sessions THIS process started and still holds: the entries
// of sm.sessions, each ended through its own os.Process handle. Nothing is
// matched by name, by port, or by scanning the process table. Ending a session
// ends its process TREE (killSessionProcess → KillProcessTree, and EndSession's
// `taskkill /PID … /T`), because a helper a CLI we started launched is
// something we started transitively — dropping that is how the orphans come
// back. What the platform did NOT start is never touched (plan §5.5).
func (sm *SessionManager) ShutdownAllSessionsWithin(window time.Duration) {
	// The clock starts HERE, before the manager lock is acquired, so window
	// bounds the WHOLE operation rather than only the part after the snapshot.
	// (startSession no longer holds mu across the child's initial stdin write,
	// so a wedged child can no longer starve this acquisition either.)
	deadline := time.Now().Add(window)

	// Closing the manager to new starts and taking the snapshot happen in ONE
	// hold of the write lock, which is what makes the snapshot final: after
	// this, startSession can only refuse, so no child exists that this call
	// does not know about.
	sm.mu.Lock()
	sm.closed = true
	sessions := make(map[string]*CLISession, len(sm.sessions))
	for id, session := range sm.sessions {
		sessions[id] = session
	}
	sm.mu.Unlock()

	if len(sessions) == 0 {
		return
	}

	graceful := time.Until(deadline)
	if graceful <= 0 {
		logSession("", "%s[session] Shutting down %d active session(s): no graceful window left, killing now%s\n",
			colorRed, len(sessions), colorReset)
	} else {
		logSession("", "%s[session] Shutting down %d active session(s) (graceful window %s)...%s\n",
			colorYellow, len(sessions), graceful.Round(time.Millisecond), colorReset)

		var wg sync.WaitGroup
		for id := range sessions {
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				_ = sm.EndSession(id)
			}(id)
		}
		ended := make(chan struct{})
		go func() {
			wg.Wait()
			close(ended)
		}()
		select {
		case <-ended:
			return
		case <-time.After(graceful):
		}
	}

	// Window spent (or never granted). Force whatever is still running. The
	// in-flight EndSession goroutines are abandoned rather than awaited — an
	// unconfirmed kill is the next boot's reap to resolve, and blocking here is
	// exactly what wedges a Quit. killSessionProcess takes the process TREE, so
	// a helper the CLI launched goes with it.
	for id, session := range sessions {
		select {
		case <-processExitSignal(session.processExited, session.done):
			continue
		default:
		}
		logSession(id, "%s[session] Force killing session %s: shutdown window (%s) spent%s\n",
			colorRed, id, max(graceful, 0).Round(time.Millisecond), colorReset)
		if err := killSessionProcess(session); err != nil && !errors.Is(err, os.ErrProcessDone) {
			logSession(id, "%s[session] Shutdown kill failed for %s: %v%s\n",
				colorRed, id, err, colorReset)
		}
	}
}

/* --------------------------------------------------------------------------
   Grok raw-CLI permission/approval flag helpers
   --------------------------------------------------------------------------
   These helpers gate Grok's autonomous-execution / permission-bypass flag
   surfaces for the RAW `session_start` path (the managed headless `-p` turn
   built above), independent of the ACP path in grok_acp.go. They were moved
   here when grok 0.2.59 removed `grok agent`'s `--config` flag and the ACP
   driver's `--config`-based neutralizer machinery was deleted — these were
   the only members of that set still referenced (by buildGrokFlagArgs's
   gate-off strips), so they live with their sole remaining consumer.
   -------------------------------------------------------------------------- */

// stripGrokAllowRulePairs removes `--allow <pattern>` pairs (separate-value
// form) that survived sanitizeGrokACPExtraArgs' main loop. The loop admits
// the pair speculatively via the valuedFlags branch because the strip
// decision needs both tokens; this sweep drops the pair when
// Config.EnableGrokAlwaysApprove is false. Mirrors stripGrokPermissionModePairs
// — same speculative-admit / trailing-sweep pattern.
func stripGrokAllowRulePairs(in []string) []string {
	out := make([]string, 0, len(in))
	i := 0
	for i < len(in) {
		lower := strings.ToLower(in[i])
		if lower == "--allow" && i+1 < len(in) {
			i += 2
			continue
		}
		out = append(out, in[i])
		i++
	}
	return out
}

// isGrokApprovalConfigKV reports whether a `-c`/`--config` value would let
// the caller switch Grok off the per-tool prompt flow when always-approve is
// opt-in. Three cases trigger the gate:
//
//   - `approval.mode=always|auto` (or `approval=always|auto`) — flips the
//     top-level approval selector to autonomous execution.
//   - `tools.always_approve=true` / `tools.auto_approve=true` — the boolean
//     toggle that the documented flag desugars to.
//
// `approval.mode=ask` (or any non-always selector) is left intact so callers
// can still re-pin the conservative default explicitly.
func isGrokApprovalConfigKV(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	if lower == "" {
		return false
	}
	key := lower
	val := ""
	if eq := strings.IndexByte(lower, '='); eq >= 0 {
		key = lower[:eq]
		val = lower[eq+1:]
	}
	// Mirror isGrokAuthConfigKV: trim whitespace around the `=` so a
	// `--config 'approval_mode = always-approve'` (TOML-style spacing) is
	// classified the same as the bare `approval_mode=always-approve` form.
	key = strings.TrimSpace(key)
	val = strings.TrimSpace(val)
	// TOML accepts string values wrapped in `"…"` or `'…'`, and Grok's `-c`
	// form preserves the quotes verbatim when xAI's docs spell the value as a
	// quoted string (e.g. `--config permission_mode="bypassPermissions"`).
	// Strip a single matched pair of surrounding quotes before the value
	// comparisons below so a quoted bypass selector cannot survive
	// sanitization just because the key=val text retained its TOML quoting.
	val = trimGrokTOMLStringQuotes(val)
	if (key == "tools.always_approve" || key == "tools.auto_approve") && (val == "true" || val == "1" || val == "yes" || val == "on") {
		return true
	}
	// xAI's Modes and Commands page documents a `yolo = true` legacy
	// shortcut that desugars to the same `always-approve` posture as
	// `tools.always_approve = true`. Without this branch, a host with
	// `/etc/grok/requirements.toml` pinning `yolo = true` would route past
	// the approval gate (detectPinnedGrokRequirementsFile would not flag
	// the line, and the per-process `--config yolo=false` neutralizer in
	// grokPolicyNeutralizingConfigArgs would not be emitted) despite
	// EnableGrokAlwaysApprove being false.
	if key == "yolo" && (val == "true" || val == "1" || val == "yes" || val == "on") {
		return true
	}
	// `approval_mode` is the legacy spelling of `approval.mode` xAI keeps
	// accepting for backward compat. Same gated value set so a persisted
	// `approval_mode = "always-approve"` cannot silently shadow the
	// per-tool prompt selector.
	if (key == "approval.mode" || key == "approval" || key == "approval_mode") && val != "" {
		if val == "always" || val == "auto" || val == "auto-approve" || val == "always-approve" {
			return true
		}
	}
	// Config-form of `--permission-mode bypassPermissions` (the xAI enterprise
	// docs name `bypassPermissions` explicitly; common variants share intent).
	// `approval.permission_mode=ask` is the conservative default and is
	// deliberately left intact. `ui.permission_mode` is xAI's documented
	// persisted-config key for the same selector (the `[ui] permission_mode`
	// TOML section), so we gate it on the same bypass-value set — otherwise a
	// `-c ui.permission_mode=always-approve` would route around the
	// `approval.permission_mode` / `permission_mode` gate and silently flip
	// the spawned ACP child into auto-approval despite the workspace not
	// opting into `EnableGrokAlwaysApprove`.
	if (key == "approval.permission_mode" || key == "permission_mode" || key == "ui.permission_mode") && isGrokPermissionModeBypassValue(val) {
		return true
	}
	// Config-form of `--allow <rule>` — xAI's enterprise docs describe the
	// permission_rules TOML array (and its dotted `permission.rules` cousin)
	// as a rule list `--allow` appends to. The list is heterogeneous though:
	// xAI documents `action = "deny"` rules as policy-tightening (deny takes
	// precedence) and `action = "allow"` rules as policy-loosening — only the
	// latter routes around the per-tool prompt. Differentiate via
	// grokPermissionRulesValueHasAllowAction so a deny-only rule (e.g. an MDM
	// policy denying dangerous Bash patterns) is left intact on the
	// conservative default path. The `policy.allow` / `permissions.allow` /
	// `tools.allow` cousins are explicit allow lists by name — any non-empty
	// value is by definition an allow rule and gates unconditionally.
	switch key {
	case "permission_rules", "permission.rules":
		if grokPermissionRulesValueHasAllowAction(val) {
			return true
		}
	case "policy.allow", "permissions.allow", "tools.allow":
		if val != "" {
			return true
		}
	}
	return false
}

// grokPermissionRulesValueHasAllowAction reports whether a serialised
// `permission_rules` / `permission.rules` TOML value contains at least one
// allow rule that would route around the per-tool prompt gate. Returns
// false for empty values, empty arrays, and deny-only table forms — xAI's
// enterprise docs treat `action = "deny"` rules as policy tightening
// (deny takes precedence), so they are safe to preserve even when the
// workspace has not opted into always-approve.
//
// The check is intentionally a substring scan over the lower-cased,
// whitespace-stripped value rather than a full TOML parse: callers feed
// us either an argv `-c key=value` string or a single TOML line from the
// line-oriented requirements.toml scanner, and both can be answered
// without reconstructing the full TOML AST. The legacy
// `permission_rules = ["Bash(*)"]` form (string-only patterns, no
// `action` field) is treated as allow because xAI documents bare string
// patterns as allow shortcuts.
func grokPermissionRulesValueHasAllowAction(value string) bool {
	v := strings.TrimSpace(value)
	if v == "" {
		return false
	}
	// Empty TOML arrays in either bracket form are not allow rules.
	if v == "[]" || v == "[ ]" {
		return false
	}
	lower := strings.ToLower(v)
	// Detect an `action = ...` KEY outside any quoted-string pattern. The
	// prior heuristic looked for the substring `action` anywhere, which
	// misclassifies a legacy bare-pattern array like `["Bash(*action*)"]`
	// as table form and then — finding no `action="allow"` — returns false
	// (i.e. treats it as safe). A bare-pattern array MUST be treated as an
	// allow shortcut. So: walk the raw (case-folded) value, track whether
	// we are inside `"..."` or `'...'`, and look for the literal `action`
	// token followed (after optional whitespace) by `=`. If no such key
	// exists at TOML level, the value is bare-pattern shorthand → allow.
	if !lowerHasActionKey(lower) {
		return true
	}
	// Table form with explicit action= entries. Flag only when at least one
	// action is the documented allow selector. Strip whitespace so
	// `action = "allow"`, `action="allow"`, and `action  =  "allow"` all
	// match the same compact form. Tabs are also stripped so the scanner can
	// answer for TOML hand-formatted with tab indentation.
	compact := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, lower)
	return strings.Contains(compact, `action="allow"`) ||
		strings.Contains(compact, "action='allow'") ||
		strings.Contains(compact, "action=allow,") ||
		strings.Contains(compact, "action=allow}") ||
		strings.HasSuffix(compact, "action=allow")
}

// lowerHasActionKey reports whether `lower` (already case-folded) contains
// an `action` TOML key — i.e. the literal token `action` appearing outside
// any single- or double-quoted string and followed (after optional
// whitespace/tabs) by `=`. This distinguishes a real table form like
// `{action = "allow", ...}` from a bare pattern such as
// `["Bash(*action*)"]` where the word `action` is only part of a quoted
// pattern. TOML basic strings (double-quoted) DO support escape sequences
// like `\"` and `\\`, so a naive paired-quote toggle would close the string
// early on `"x\" action = deny"` and then mistake the trailing `action =`
// for a real TOML key — letting a legacy bare-pattern allow rule slip past
// the gate. Inside double-quoted strings we honour the TOML escape rule and
// skip the byte after a backslash. TOML literal strings (single-quoted) do
// NOT process escapes, so the single-quote branch stays a simple toggle.
func lowerHasActionKey(lower string) bool {
	inDouble := false
	inSingle := false
	for i := 0; i < len(lower); i++ {
		c := lower[i]
		if inDouble {
			if c == '\\' && i+1 < len(lower) {
				i++
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
			continue
		case '\'':
			inSingle = true
			continue
		}
		if c != 'a' || i+6 > len(lower) || lower[i:i+6] != "action" {
			continue
		}
		// Token boundary on the left: the byte before `action` must not be a
		// continuation of an identifier — otherwise we'd match `reaction`.
		if i > 0 {
			p := lower[i-1]
			if (p >= 'a' && p <= 'z') || (p >= '0' && p <= '9') || p == '_' || p == '-' || p == '.' {
				continue
			}
		}
		j := i + 6
		for j < len(lower) && (lower[j] == ' ' || lower[j] == '\t') {
			j++
		}
		if j < len(lower) && lower[j] == '=' {
			return true
		}
	}
	return false
}

// trimGrokTOMLStringQuotes strips a single matched pair of surrounding
// TOML string quotes (`"…"` or `'…'`) from `s`. Used so a quoted bypass
// selector like `permission_mode="bypassPermissions"` — which Grok's
// `-c|--config` form preserves verbatim — is normalised to the bare
// `bypassPermissions` token the sanitization gates compare against.
// Mismatched / unbalanced quotes are returned unchanged so a value with a
// stray quote does not silently lose a character.
func trimGrokTOMLStringQuotes(s string) string {
	if len(s) >= 2 {
		first, last := s[0], s[len(s)-1]
		if (first == '"' && last == '"') || (first == '\'' && last == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

// isGrokPermissionModeBypassValue reports whether a `--permission-mode` value
// would let the caller bypass per-tool permission prompts. `bypassPermissions`
// is the canonical name from xAI's enterprise docs; the bare `bypass`,
// `auto*`, and `always*` synonyms share the same intent and are gated to
// fail closed too. `acceptEdits` is also gated because xAI's enterprise docs
// describe it as auto-approving file edits without per-tool prompts —
// strictly narrower than full `bypassPermissions` but still an auto-approval
// surface that must stay behind Config.EnableGrokAlwaysApprove. Case- and
// separator-insensitive.
func isGrokPermissionModeBypassValue(value string) bool {
	v := strings.ToLower(trimGrokTOMLStringQuotes(strings.TrimSpace(value)))
	switch v {
	case "bypasspermissions", "bypass-permissions", "bypass_permissions", "bypass",
		"auto", "auto-approve", "auto_approve",
		"always", "always-approve", "always_approve",
		"acceptedits", "accept-edits", "accept_edits":
		return true
	}
	return false
}

// stripGrokPermissionModePairs removes `--permission-mode <bypass-value>`
// pairs (separate-value form) that survived sanitizeGrokACPExtraArgs' main
// loop. The loop admits the pair speculatively via the valuedFlags branch
// because the bypass decision needs both tokens; this sweep drops it only
// when the value resolves to a bypass selector. Non-bypass values such as
// `default` or `plan` flow through unchanged so callers can still pin a
// conservative selector explicitly.
func stripGrokPermissionModePairs(in []string) []string {
	out := make([]string, 0, len(in))
	i := 0
	for i < len(in) {
		lower := strings.ToLower(in[i])
		if (lower == "--permission-mode" || lower == "--permission_mode") && i+1 < len(in) {
			if isGrokPermissionModeBypassValue(in[i+1]) {
				i += 2
				continue
			}
		}
		out = append(out, in[i])
		i++
	}
	return out
}

// stripGrokApprovalConfigPairs removes `-c|--config <approval-kv>` pairs
// (separate-value form) that survived sanitizeGrokACPExtraArgs' main loop.
// Mirrors stripGrokAuthConfigPairs — same speculative-admit / trailing-sweep
// pattern, just gated on the approval kv set instead of the auth kv set.
func stripGrokApprovalConfigPairs(in []string) []string {
	out := make([]string, 0, len(in))
	i := 0
	for i < len(in) {
		lower := strings.ToLower(in[i])
		if (lower == "-c" || lower == "--config") && i+1 < len(in) {
			if isGrokApprovalConfigKV(in[i+1]) {
				i += 2
				continue
			}
		}
		out = append(out, in[i])
		i++
	}
	return out
}
