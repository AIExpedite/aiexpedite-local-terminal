// File: codex_appserver.go
// -----------------------------------------------------------------------------
// CodexAppServerManager — long-lived `codex app-server --listen stdio://`
// sessions used by AI Expedite to drive Codex via its JSON-RPC 2.0 IDE
// protocol (newline-delimited JSON over the child process' stdio).
//
// The transport-only design keeps this file deliberately small: we spawn
// codex, validate that every outbound frame is a single JSON object so the
// wire's JSONL framing stays intact, and forward every inbound stdout line
// verbatim to the orchestrator as a `codex_appserver_message` result. The
// orchestrator owns all JSON-RPC semantics — request/response correlation,
// the `initialize` handshake, approval responses, capability negotiation —
// so this agent doesn't need to know about codex method names or evolve in
// lockstep with the upstream protocol.
//
// One narrow exception: a live follow-up (relay_follow_up_jsonrpc.go). The
// device writes that `turn/steer` itself, under its follow-up ledger, so a
// small tracker reads the frames going both ways for the request/response
// pairing of ids the device chose (`relay-followup-…`) and for the open
// server requests a steer must never be written beside. It never edits,
// holds or drops a frame, and exists only on a session launched from a Codex
// version certified for live follow-ups.
//
// Per the OpenAI Codex IDE documentation
// (https://developers.openai.com/codex/app-server) the stdio transport is the
// default. We pass `--listen stdio://` explicitly anyway so the chosen
// transport is visible in process listings and a future change to codex's
// default cannot silently swap us onto WebSocket or Unix sockets.
//
// Lifecycle: Start spawns the child, registers it in the global process
// registry (so the orphan scanner doesn't kill it), and launches stdout +
// stderr reader goroutines. End closes stdin first (codex's documented
// graceful-shutdown path) and falls through to interrupt + kill on timeout.
// waitForExit publishes a `codex_appserver_ended` frame and removes the
// session from the manager.
// -----------------------------------------------------------------------------

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// codexAppServerMaxLineSize caps the bufio.Scanner buffer for a single
	// JSONL frame. A generous 30 MB ceiling matches session.go's CLI stream
	// scanner — but the downstream Pub/Sub message limit is 10 MB, so frames
	// bigger than codexAppServerMaxFrameSize cannot survive a publish and
	// are session-fatal (see codexAppServerMaxFrameSize below).
	codexAppServerMaxLineSize = 30 * 1024 * 1024

	// codexAppServerMaxFrameSize is a cheap pre-check on the raw stdout line.
	// Frames bigger than this cannot possibly fit Pub/Sub's 10 MB envelope
	// even before JSON escaping, so we reject them without paying the cost of
	// building/marshaling a resultMsg. The authoritative gate is
	// codexAppServerMaxPublishSize below: the Output field is JSON-string-
	// escaped on marshal, and a frame heavy in '"' / '\' can roughly double
	// in size, so a line that passes this pre-check can still fail the
	// marshaled-envelope check. Frames that fail either check are session-
	// fatal — silently dropping one would deadlock the orchestrator's
	// JSON-RPC state machine waiting for a response that never arrives.
	// Addresses Finding #4 (raw cap) and the follow-up escape-amplification
	// finding from the secondary review.
	codexAppServerMaxFrameSize = 8 * 1024 * 1024

	// codexAppServerMaxPublishSize is GCP Pub/Sub's documented per-message
	// publish limit (10_000_000 bytes). After building each resultMsg, the
	// stream reader marshals it and rejects envelopes that exceed this
	// ceiling — that catches the case where Codex emits a frame whose raw
	// bytes are under codexAppServerMaxFrameSize but whose JSON-string-
	// escaped Output field marshals beyond what Pub/Sub will accept. A
	// silently-rejected publish would leave the orchestrator waiting for a
	// JSON-RPC response that never arrives, so oversize envelopes trigger
	// the same fail-fast (`codex_appserver_error` + kill child) as oversize
	// raw frames.
	codexAppServerMaxPublishSize = 10_000_000

	// codexAppServerStdinWriteTimeout is the upper bound on a single stdin
	// write before we declare the pipe stalled. Matches session.go's
	// SendInput budget — pipe buffer should never legitimately back up for
	// this long.
	codexAppServerStdinWriteTimeout = 10 * time.Second

	// codexAppServerGracefulShutdownTimeout is how long End waits after
	// closing stdin (codex's documented exit path) before escalating to
	// SIGINT and ultimately SIGKILL.
	codexAppServerGracefulShutdownTimeout = 5 * time.Second

	// codexAppServerStreamDrainTimeout is how long waitForExit waits for the
	// stdout/stderr readers to finish draining buffered frames before
	// publishing `codex_appserver_ended`. Generous to avoid racing the last
	// JSON-RPC response with the exit notification.
	codexAppServerStreamDrainTimeout = 30 * time.Second

	// codexAppServerMaxLifetime caps how long a session may go without activity
	// before CleanupStale ends it (session_lifetime.go). A session in use has no
	// age limit. Matches SessionManager's 6 h limit so an
	// orchestrator crash can't leak codex children indefinitely (each child
	// holds an OpenAI auth session that keeps billing).
	codexAppServerMaxLifetime = 6 * time.Hour

	// codexAppServerCleanupInterval is how often the stale cleanup goroutine
	// scans for expired sessions.
	codexAppServerCleanupInterval = 60 * time.Second

	// codexAppServerPublishQueueSize bounds the per-session publish backlog.
	// Frames are enqueued in order and drained by a single publisher
	// goroutine, so codex stays decoupled from Pub/Sub latency without
	// risking reordering — unlike session.go's stream batcher, which is free
	// to drop unstructured stream chunks under overload, every codex
	// app-server frame is a stateful JSON-RPC message (request id, turn
	// completion, approval request). Losing one corrupts the session. If the
	// backlog fills the publisher is too slow to keep up; we surface a
	// fatal error and kill the child rather than silently dropping (see
	// codexAppServerEnqueueTimeout below).
	codexAppServerPublishQueueSize = 256
)

// codexAppServerEnqueueTimeout is the upper bound for the stream readers
// to wait when the publish queue is full. Hitting this means Pub/Sub has
// stalled for a sustained period; the session cannot continue safely
// (silently dropped frames would break the JSON-RPC state machine on the
// orchestrator), so the manager publishes a `codex_appserver_error`
// surface and force-kills the child to fail-fast.
//
// A var rather than a const purely so the stall test can shrink it: waiting
// out the real 30s is dead wall-clock that crowds the package against CI's
// `go test -timeout 5m`. Production never reassigns it.
var codexAppServerEnqueueTimeout = 30 * time.Second

/* --------------------------------------------------------------------------
   CodexAppServerSession — one running `codex app-server` process
   -------------------------------------------------------------------------- */

// CodexAppServerSession holds a single child process and its stdio pipes.
// All public state is guarded by mu; stdin writes are serialised separately
// by stdinMu so concurrent Send callers cannot interleave JSONL frames.
type CodexAppServerSession struct {
	ID          string
	Process     *exec.Cmd
	Stdin       io.WriteCloser
	Stdout      io.ReadCloser
	Stderr      io.ReadCloser
	StartedAt   time.Time
	WorkspaceID string
	UID         string
	// codexCaptureVersion is the Codex build published when this app-server
	// was spawned; its telemetry is stamped with it (see CLISession).
	codexCaptureVersion string
	// launchedVersion is the major.minor.patch of the codex binary this child
	// was spawned from, read only while Codex is certified for live follow-ups
	// ("" otherwise or when it could not be established). Live follow-ups are
	// gated on it, never on the version installed now. Set once at Start.
	launchedVersion string
	// liveFollowUps is the live follow-up tracker (relay_follow_up_jsonrpc.go),
	// nil unless launchedVersion is certified. Set once at Start.
	liveFollowUps *liveFollowUpTracker
	// publish is the publishFn the session was started with, and ownIO when
	// the child last read or wrote a frame: the outside-writer watcher of a
	// thread it resumes never counts the child's own rollout writes as
	// another writer, and publishes through the newest Pub/Sub connection
	// rather than publish's, which a reconnect may have closed since
	// (cli_session_outside_writer.go).
	publish PublishFunc
	ownIO   cliSessionOwnIO

	mu            sync.Mutex
	status        string // "running" | "ended"
	exitCode      int
	stdinMu       sync.Mutex
	stdinClose    sync.Once
	processExited chan struct{}
	done          chan struct{}
	streamDone    chan struct{}
	seq           int64
	// killUnconfirmed marks a session whose End escalated to Kill and then
	// timed out waiting for the exit watcher. The session is RETAINED as a
	// tombstone (see end_confirm.go): only probeProcessGone may convert it
	// into the "not found" absence answer the server frees a device on.
	killUnconfirmed bool
	// terminalPublishState reserves this session's ID while its codex_appserver_ended
	// frame is in flight — see end_confirm.go.
	terminalPublishState
	// sessionLifetime holds the last activity (the idle limit counts from it)
	// and whether End stopped this session — see session_lifetime.go.
	sessionLifetime

	// usageTurnFloors holds the floor of every utilization run this session
	// has open — one per turn requested (or demonstrated by the stream) and not
	// yet settled, oldest first. The app-server is long-lived and serves MANY
	// turns, so settling only at process exit would leave the CLI Agents card
	// pinned to a pre-turn reading for as long as an IDE session stays open;
	// and because Send serialises concurrent callers rather than rejecting an
	// overlapping turn, turns on different threads CAN overlap, so each keeps
	// its own floor: a completion settles one turn, never the whole set, and
	// the last completion (or waitForExit) is what leaves the session with
	// nothing open. Between-turn traffic (an `account/rateLimits/read` reply,
	// initialization) never opens a run: a floor anchored on it would owe a
	// refresh no run produced — neither does Start itself, so an app-server
	// launched and closed without a turn owes nothing. A floor is ANCHORED when
	// a turn is requested (Send), so a reading that arrives during
	// initialization or between turns is never mistaken for the next turn's
	// telemetry (cliagent_usage_codex_freshness.go). Guarded by usageMu.
	usageMu         sync.Mutex
	usageTurnFloors []int64
	// usageCreditShape / usageCreditFrame pair the two shapes one finished turn
	// may announce itself in (codexRunCompletionShape). Settling on the first
	// leaves a credit labelled with its shape; the partner shape arriving
	// later spends that credit instead of settling ANOTHER open turn — with
	// overlapping turns, the second announcement would otherwise retire a turn
	// still running. Only ONE credit is ever live: a turn's two announcements
	// are consecutive, so a newer completion replaces any credit still
	// standing.
	//
	// A credit is only meaningful for the turn that left it, and the two
	// shapes carry DIFFERENT identities for the same turn (`turn.completed`
	// names a turn, `thread.completed` a thread), so there is nothing to
	// correlate them by. It is therefore bounded twice: it expires when the
	// next turn opens, and — because a turn ALREADY open when the credit was
	// created can announce itself in the partner shape much later — it lapses
	// once more than codexAppServerCompletionPairFrameSpan frames have been
	// read past it.
	//
	// That bound is measured in STREAM POSITION (the frame's ordinal on
	// STDOUT), not elapsed wall time: the scanner settles a frame and then
	// blocks in publishOrFail, which can park for as long as the publish queue
	// is stalled, so two frames adjacent on the wire can reach this layer
	// seconds apart. A position span describes what the pairing actually means
	// — the partner announcement follows immediately, a different turn's
	// completion is separated by that turn's own output — and is immune to how
	// long publishing took in between. It is NOT the publication seq: that
	// counter is shared with the stderr scanner, so a burst of diagnostics
	// between two adjacent stdout frames would lapse a credit whose partner is
	// the very next protocol frame.
	usageCreditShape string
	usageCreditFrame int64
	// usageOverflowTurns / usageOverflowFloor stand in for turns dropped from
	// usageTurnFloors at the cap. Completions are matched to floors by
	// position, so simply forgetting a floor would shift every later
	// completion onto the wrong turn — and leave the final turn's completion
	// with no floor at all. The dropped turns keep a COUNT (memory stays
	// bounded) plus the newest floor among them, and a completion drains that
	// count before touching usageTurnFloors, so the alignment survives.
	usageOverflowTurns int
	usageOverflowFloor int64
}

// codexAppServerCompletionPairFrameSpan bounds how far past a completion
// credit — in frames read off the stream — its partner shape may arrive. A
// turn that announces itself in both shapes emits them back to back, within a
// handful of frames; a completion further downstream belongs to a different
// turn and must settle its own floor. See usageCreditShape for why this is
// counted in frames rather than elapsed time.
const codexAppServerCompletionPairFrameSpan = 8

// codexAppServerMaxOpenUsageTurns bounds usageTurnFloors. A turn whose
// completion never arrives (a `turn/start` the child rejected, say) would
// otherwise leave its floor behind for the life of the session; past the cap
// the OLDEST floors collapse into usageOverflowTurns — their exact instants
// are lost, but the freshness layer coalesces concurrent runs onto the newest
// floor anyway, and the entry itself is kept so completion-to-floor alignment
// does not shift.
const codexAppServerMaxOpenUsageTurns = 64

// armUsageRun anchors a new utilization run at `at` — a turn the client just
// requested — alongside any turn still open. Telemetry observed before this
// turn was asked for cannot stand in for the reading this turn owes. Returns
// the floor so a request that never reached the child can be disarmed.
func (s *CodexAppServerSession) armUsageRun(at time.Time) int64 {
	floor := at.UnixMilli()
	s.usageMu.Lock()
	s.clearUsageCreditLocked()
	if len(s.usageTurnFloors) >= codexAppServerMaxOpenUsageTurns {
		s.overflowOldestUsageTurnLocked()
	}
	s.usageTurnFloors = append(s.usageTurnFloors, floor)
	s.usageMu.Unlock()
	// Floors are persisted in milliseconds; arm at that precision so the
	// start and settle describe the same instant.
	codexUsageRunStarted(time.UnixMilli(floor))
	return floor
}

// disarmUsageRun undoes armUsageRun for a turn request whose stdin write
// FAILED: the request never reached the child, so no run started and
// waitForExit must not settle it into a debt no telemetry can pay — one that
// would age into a false stale-utilization warning. Only the newest open turn
// is a candidate: Send holds stdinMu from arm to write, so nothing armed after
// it. The floor persisted by codexUsageRunStarted is rolled back with this
// turn. Left on disk it would be read as an interrupted run at the NEXT
// process start and converted into a debt no telemetry can pay.
//
// The persisted floor is ACCOUNT-WIDE while this manager runs many concurrent
// sessions, so the rollback target is the newest turn still open anywhere, not
// just here: `siblings` reports the newest floor the manager's OTHER sessions
// hold open. Without it, disarming this session's newer arm would reset the
// shared floor to zero and erase a sibling's crash-recovery marker. It is
// consulted AFTER this floor is popped so a sibling arming concurrently is
// either already counted or still to write its own (newer) floor, which
// codexArmRunFloor never lets a later write lower. Runs armed by OTHER
// managers — terminal `codex` sessions — share the same floor; the freshness
// layer raises the fallback to cover those (codexNewestOpenRunFloor).
func (s *CodexAppServerSession) disarmUsageRun(floor int64, siblings func() int64) {
	s.usageMu.Lock()
	n := len(s.usageTurnFloors)
	if n == 0 || s.usageTurnFloors[n-1] != floor {
		s.usageMu.Unlock()
		return
	}
	s.usageTurnFloors = s.usageTurnFloors[:n-1]
	fallback := newestFloor(s.usageTurnFloors)
	s.usageMu.Unlock()
	if siblings != nil {
		if other := siblings(); other > fallback {
			fallback = other
		}
	}
	var fallbackAt time.Time
	if fallback > 0 {
		fallbackAt = time.UnixMilli(fallback)
	}
	codexUsageRunDisarmed(time.UnixMilli(floor), fallbackAt)
}

// newestOpenUsageFloor reports the newest utilization floor still open across
// every session this manager holds, skipping `except` — the session doing the
// rollback, which accounts for its own remaining turns under its own lock.
// Nil-safe: the freshness layer consults the global manager, which is unset
// outside StartAgent.
func (m *CodexAppServerManager) newestOpenUsageFloor(except *CodexAppServerSession) int64 {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	open := make([]*CodexAppServerSession, 0, len(m.sessions))
	for _, session := range m.sessions {
		if session != except {
			open = append(open, session)
		}
	}
	m.mu.RUnlock()
	var newest int64
	for _, session := range open {
		session.usageMu.Lock()
		floor := newestFloor(session.usageTurnFloors)
		if session.usageOverflowFloor > floor {
			floor = session.usageOverflowFloor
		}
		session.usageMu.Unlock()
		if floor > newest {
			newest = floor
		}
	}
	return newest
}

func newestFloor(floors []int64) int64 {
	var newest int64
	for _, floor := range floors {
		if floor > newest {
			newest = floor
		}
	}
	return newest
}

// openUsageRun marks that the stream produced a frame DEMONSTRATING a turn in
// progress (codexRunProgressFrame), anchoring a run at `at` only when nothing
// else has (no turn is open). That fallback covers a client dialect whose turn
// request armUsageRun does not recognize; a recognized turn/start always wins,
// since it is written before any of the turn's frames come back. Callers must
// not pass unrelated responses or notifications — see codexRunProgressFrame
// for why.
func (s *CodexAppServerSession) openUsageRun(at time.Time) {
	floor := at.UnixMilli()
	s.usageMu.Lock()
	opened := len(s.usageTurnFloors) == 0 && s.usageOverflowTurns == 0
	if opened {
		s.clearUsageCreditLocked()
		s.usageTurnFloors = append(s.usageTurnFloors, floor)
	}
	s.usageMu.Unlock()
	if opened {
		codexUsageRunStarted(time.UnixMilli(floor))
	}
}

// settleUsageRun hands ONE finished utilization run — the oldest still open —
// to the freshness path. Completions carry no identity this file may read, so
// overlapping turns settle in request order; the freshness layer coalesces
// concurrent runs onto the newest floor, so which of them a given completion
// retires does not change what the debt waits on — only that every completion
// settles something, and the last one leaves nothing open. No-op when the
// stream produced nothing since the last settle — the run it would describe
// does not exist, and a debt for it would surface as a spurious "reading
// predates the last run" notice.
//
// `shape` is the completion's label (codexRunCompletionShape) and `frame` its
// position on the stdout stream (the scanner's stdout-only line ordinal, never
// the publication seq the stderr scanner also advances). A turn may
// announce its end in two shapes back to back; the second is the SAME turn
// finishing, not the next one, so it spends the credit the first left instead
// of popping another floor. A credit only stands for the turn that left it
// (see usageCreditShape): opening the NEXT turn discards it, and it lapses
// more than codexAppServerCompletionPairFrameSpan frames downstream, so
// neither a one-shape dialect nor a turn that was ALREADY open when the credit
// was created can have its own lone completion swallowed as someone else's
// partner shape.
func (s *CodexAppServerSession) settleUsageRun(shape string, frame int64) {
	s.usageMu.Lock()
	if s.usageCreditShape != "" && s.usageCreditShape != shape &&
		frame > s.usageCreditFrame && frame-s.usageCreditFrame <= codexAppServerCompletionPairFrameSpan {
		// The partner shape of the turn that left the credit: the same turn
		// finishing, not another one.
		s.clearUsageCreditLocked()
		s.usageMu.Unlock()
		return
	}
	s.usageCreditShape = shape
	s.usageCreditFrame = frame
	var floor int64
	switch {
	case s.usageOverflowTurns > 0:
		// Oldest first: the collapsed turns were requested before every floor
		// still listed, so they own the earliest completions.
		floor = s.usageOverflowFloor
		s.usageOverflowTurns--
		if s.usageOverflowTurns == 0 {
			s.usageOverflowFloor = 0
		}
	case len(s.usageTurnFloors) > 0:
		floor = s.usageTurnFloors[0]
		s.usageTurnFloors = s.usageTurnFloors[1:]
	}
	s.usageMu.Unlock()
	if floor > 0 {
		codexUsageRunSettled(time.UnixMilli(floor))
	}
}

// clearUsageCreditLocked drops any standing completion credit. Callers hold
// usageMu.
func (s *CodexAppServerSession) clearUsageCreditLocked() {
	s.usageCreditShape = ""
	s.usageCreditFrame = 0
}

// overflowOldestUsageTurnLocked collapses the oldest listed floor into the
// overflow counter, keeping its slot so completions stay aligned with turns.
// Callers hold usageMu.
func (s *CodexAppServerSession) overflowOldestUsageTurnLocked() {
	if len(s.usageTurnFloors) == 0 {
		return
	}
	dropped := s.usageTurnFloors[0]
	s.usageTurnFloors = s.usageTurnFloors[1:]
	if dropped > s.usageOverflowFloor {
		s.usageOverflowFloor = dropped
	}
	s.usageOverflowTurns++
}

// settleOpenUsageRuns settles every turn still open at process exit as one
// run anchored at the NEWEST floor — the freshness layer coalesces concurrent
// runs onto the newest floor, so one settle records the same debt several
// would, without spawning a refresh per abandoned turn.
func (s *CodexAppServerSession) settleOpenUsageRuns() {
	s.usageMu.Lock()
	newest := newestFloor(s.usageTurnFloors)
	if s.usageOverflowFloor > newest {
		newest = s.usageOverflowFloor
	}
	s.usageTurnFloors = nil
	s.usageOverflowTurns = 0
	s.usageOverflowFloor = 0
	s.usageMu.Unlock()
	if newest > 0 {
		codexUsageRunSettled(time.UnixMilli(newest))
	}
}

// Status returns the current lifecycle status under the session mutex so
// callers don't race with waitForExit's transition to "ended".
func (s *CodexAppServerSession) Status() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

// closeStdin is idempotent: the End fallback path calls it after stdin may
// already have been closed by waitForExit, and the second close would
// otherwise return an `io: already closed` error.
func (s *CodexAppServerSession) closeStdin() {
	s.stdinClose.Do(func() {
		_ = s.Stdin.Close()
	})
}

func (s *CodexAppServerSession) isKillUnconfirmed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.killUnconfirmed
}

func (s *CodexAppServerSession) markKillUnconfirmed() {
	s.mu.Lock()
	s.killUnconfirmed = true
	s.mu.Unlock()
}

/* --------------------------------------------------------------------------
   CodexAppServerManager — tracks every active session
   -------------------------------------------------------------------------- */

// CodexAppServerManager owns the active codex app-server processes. One
// manager handles many concurrent sessions, mirroring SessionManager's shape.
type CodexAppServerManager struct {
	sessions map[string]*CodexAppServerSession
	// Config is needed at session end to scan for and upload the media the
	// session produced (see collectSessionArtifacts). Without it this
	// manager silently drops every artifact its CLI wrote.
	Config *Config
	mu     sync.RWMutex
}

// NewCodexAppServerManager creates a fresh manager.
func NewCodexAppServerManager(cfg *Config) *CodexAppServerManager {
	return &CodexAppServerManager{
		sessions: make(map[string]*CodexAppServerSession),
		Config:   cfg,
	}
}

// Start launches `codex app-server --listen stdio://` in cwd. extraArgs are
// passed through after the built-in transport flags so the orchestrator can
// supply `-c model="gpt-5.4"` or `-c profile="work"` without us special-casing
// every codex config knob.
//
// publishFn receives:
//   - `codex_appserver_message` for every JSONL frame codex emits on stdout
//   - `codex_appserver_stderr`  for every line codex emits on stderr
//   - `codex_appserver_error`   when codex emits a non-JSON line (protocol bug)
//   - `codex_appserver_ended`   when the process exits, carrying ExitCode
func (m *CodexAppServerManager) Start(id, cwd string, extraArgs []string, workspaceID, uid string, publishFn PublishFunc) error {
	return m.StartWithMessaging(id, cwd, extraArgs, nil, workspaceID, uid, publishFn)
}

// StartWithMessaging is Start with the launch override that registers the
// app's own MCP server, for cross-session messaging, for the files a person
// sent, or for both (codexSessionToolArgs): nil for a session that gets none
// of the tools. messagingArgs are the app's own and are appended AFTER
// extraArgs was sanitized, so nothing a caller sends can stand in for them or
// change them.
func (m *CodexAppServerManager) StartWithMessaging(id, cwd string, extraArgs, messagingArgs []string, workspaceID, uid string, publishFn PublishFunc) error {
	if id == "" {
		return fmt.Errorf("sessionID is required")
	}
	if publishFn == nil {
		return fmt.Errorf("publishFn is required")
	}

	// cwd is required and must point at an existing directory. Falling back
	// to the agent's working directory would silently run codex against a
	// surprise path (e.g. C:\Program Files\AI Expedite on Windows), exposing
	// or editing files unrelated to the requested workspace. session.go's
	// session_start handler accepts an empty cwd because legacy CLI agents
	// did, but the IDE/app-server path is new and can require it.
	if cwd == "" {
		return fmt.Errorf("cwd is required for codex app-server (must point at a workspace directory)")
	}
	if !filepath.IsAbs(cwd) {
		return fmt.Errorf("cwd must be an absolute path; got %q", cwd)
	}
	if info, err := os.Stat(cwd); err != nil {
		return fmt.Errorf("cwd %q is not accessible: %w", cwd, err)
	} else if !info.IsDir() {
		return fmt.Errorf("cwd %q is not a directory", cwd)
	}

	// Hold the manager mutex across the entire spawn so two concurrent Start
	// calls for the same id can't both pass the existence check and double-
	// spawn (the previous check-release-insert pattern had that TOCTOU race —
	// the first session's process would be silently orphaned because the
	// manager's map only kept the second). proc.Start() returns in tens of
	// milliseconds, so serialising starts has no real cost. Mirrors
	// SessionManager.StartSession in session.go which also holds its mutex
	// across exec.Start.
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.sessions[id]; exists {
		return fmt.Errorf("codex app-server session %s already exists", id)
	}

	executable := resolveExecutable("codex")
	launchedVersion, launchedKey := cliLaunchVersion(codexCliAgentID, executable)
	args := buildCodexAppServerLaunchArgs(extraArgs, messagingArgs)

	// The override holds this app's own path: the line says only whether the
	// session got it.
	fmt.Printf("%s[codex-appserver] Starting session %s: %s %s (AI Expedite tools: %t)%s\n",
		colorCyan, id, executable, strings.Join(args[:len(args)-len(messagingArgs)], " "), len(messagingArgs) > 0, colorReset)

	proc := exec.Command(executable, args...)
	hideWindow(proc)
	if cwd != "" {
		proc.Dir = cwd
	}
	proc.Env = sanitizeCodexAppServerEnv(os.Environ())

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

	// Pinned before the spawn for the same reason as the pipe-session path: a
	// version published between Start() and the struct literal below describes a
	// build this long-lived child is not running. Confirmed after Start() too,
	// since an installer can replace the binary in the pin→exec window.
	codexCaptureVersionPin := codexCaptureVersionPinForLaunch("codex", executable)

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
		return fmt.Errorf("failed to start codex app-server (is `codex` on PATH?): %w", err)
	}
	trackSessionProcess(id, proc)
	launchedVersion = confirmCliLaunchVersion(executable, launchedVersion, launchedKey)

	session := &CodexAppServerSession{
		ID:                  id,
		Process:             proc,
		Stdin:               stdin,
		Stdout:              stdout,
		Stderr:              stderr,
		StartedAt:           time.Now(),
		WorkspaceID:         workspaceID,
		UID:                 uid,
		status:              "running",
		done:                make(chan struct{}),
		codexCaptureVersion: codexCaptureVersionPin.confirmed(),
		launchedVersion:     launchedVersion,
		liveFollowUps:       newLiveFollowUpTracker(codexCliAgentID, launchedVersion),
		publish:             publishFn,
		processExited:       make(chan struct{}),
		streamDone:          make(chan struct{}),
	}

	session.noteActivity()
	m.sessions[id] = session

	if proc.Process != nil {
		globalProcessRegistry.Register(proc.Process.Pid, "codex-appserver:"+id)
	}
	// No utilization run is armed here: starting an app-server is not running a
	// turn. An IDE that launches one and closes it after initialization would
	// otherwise settle a floor at exit and owe a refresh no telemetry can pay,
	// surfacing as a stale-utilization warning for a run that never happened.
	// The floor is anchored when a turn is REQUESTED (Send) or, for a client
	// dialect that request predicate does not recognize, by the first frame
	// demonstrating a turn in progress (readStream).

	go m.readStream(session, publishFn)
	go m.waitForExit(session, publishFn)

	fmt.Printf("%s[codex-appserver] Session %s started (PID: %d)%s\n",
		colorGreen, id, proc.Process.Pid, colorReset)
	return nil
}

// Send writes a single JSON-RPC 2.0 frame to the child's stdin. payload must
// be a self-contained JSON object — typically a request, response or
// notification per the OpenAI Codex IDE app-server protocol. Send validates
// that the payload is parseable JSON and contains no embedded newlines (which
// would corrupt the JSONL framing on the wire) but never edits its content,
// so callers retain exact control over JSON-RPC ids and method names.
//
// Timeout policy is fail-fast: on stdin write timeout the manager kills the
// child and closes stdin BEFORE returning. This guarantees no later Send can
// race with the abandoned write goroutine — the next Send sees Status=ended
// and rejects, and the orphaned write (if it ever wakes up) lands on a closed
// pipe. Without that guarantee, two timed-out Sends could interleave their
// JSON-RPC frames on the wire and break request/response correlation.
// codexAppServerStdinWriteBudget is the write budget Send enforces — an
// indirection point for tests (pubsub.go keeps the same kind of seam): the
// stall path tears a session down, and a test cannot afford to wait out the
// real codexAppServerStdinWriteTimeout to reach it.
var codexAppServerStdinWriteBudget = codexAppServerStdinWriteTimeout

// codexAppServerGracefulShutdownWait is the wait End enforces at each step — a
// test seam like codexAppServerStdinWriteBudget.
var codexAppServerGracefulShutdownWait = codexAppServerGracefulShutdownTimeout

func (m *CodexAppServerManager) Send(id string, payload string) error {
	return m.SendAccepting(id, payload, nil)
}

// SendAccepting is Send that calls accept (when non-nil) at the ownership
// boundary: under stdinMu, after every refusal, immediately BEFORE the turn is written.
// A relayed voice turn records `accepted` in the durable turn inbox there
// (relay_turn_inbox.go); an accept error refuses the turn.
func (m *CodexAppServerManager) SendAccepting(id string, payload string, accept func() error) error {
	session := m.Get(id)
	if session == nil {
		return fmt.Errorf("codex app-server session %s not found", id)
	}

	trimmed := strings.TrimSpace(payload)
	if trimmed == "" {
		return fmt.Errorf("payload is empty")
	}
	if strings.ContainsAny(trimmed, "\r\n") {
		return fmt.Errorf("payload must be a single line of JSON (no embedded newlines); got %d bytes", len(trimmed))
	}
	var probe json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &probe); err != nil {
		return fmt.Errorf("payload is not valid JSON: %w", err)
	}

	session.stdinMu.Lock()
	defer session.stdinMu.Unlock()

	// Re-check Status under stdinMu so we cannot pass the gate after another
	// goroutine has already started tearing the session down via End() or
	// the timeout-fail path below.
	if session.Status() == "ended" {
		return fmt.Errorf("codex app-server session %s has ended", id)
	}
	if err := acceptRelayDelivery(accept); err != nil {
		return err
	}
	session.noteActivity()
	// The live follow-up tracker (relay_follow_up_jsonrpc.go) reads the frame
	// before it reaches the child and learns, on return, whether it did.
	sent := session.liveFollowUps.outbound(trimmed)
	wrote := false
	defer func() { sent.done(wrote) }()

	// Anchor the turn's utilization floor BEFORE the request reaches the child:
	// the reading this turn owes must be taken from here on, not from the
	// previous turn's completion, which would let a rate-limit frame delivered
	// between turns pass as payment. Arming after the write would race the
	// turn's own completion frame. The request shapes live in the usage layer,
	// so this file still knows no JSON-RPC semantics.
	var armedFloor int64
	if codexRunStartFrame(trimmed) {
		armedFloor = session.armUsageRun(time.Now())
	}

	writeDone := make(chan error, 1)
	go func() {
		_, err := fmt.Fprintln(session.Stdin, trimmed)
		writeDone <- err
	}()
	select {
	case err := <-writeDone:
		if err != nil {
			// The request never reached the child (stdin already closed, say):
			// no turn ran, so the floor armed above must not be settled into a
			// debt at exit.
			if armedFloor > 0 {
				session.disarmUsageRun(armedFloor, func() int64 {
					return m.newestOpenUsageFloor(session)
				})
			}
			return fmt.Errorf("failed to write to codex app-server session %s stdin: %w", id, err)
		}
	case <-time.After(codexAppServerStdinWriteBudget):
		// Fatal: a stalled write is a signal that codex isn't draining stdin.
		// Continuing would let the next Send acquire stdinMu and interleave
		// its frame with the abandoned write's eventual completion. Close
		// stdin to unblock the abandoned goroutine immediately, transition
		// to "ended" so concurrent/subsequent Sends short-circuit, and kill
		// the child so waitForExit publishes codex_appserver_ended.
		//
		// Roll the arm back FIRST, exactly as the write-error branch does: a
		// request that stalled mid-frame never delivered a complete JSONL
		// line, so the child never read a turn — and the session is being
		// torn down, so no completion will ever settle this floor. Left
		// armed, waitForExit would fold it into a debt no telemetry can pay,
		// which ages into a false "reading predates the last run" warning.
		// Disarming before closeStdin/Kill keeps it ahead of the exit path
		// that would otherwise settle it.
		if armedFloor > 0 {
			session.disarmUsageRun(armedFloor, func() int64 {
				return m.newestOpenUsageFloor(session)
			})
		}
		session.closeStdin()
		session.mu.Lock()
		session.status = "ended"
		session.mu.Unlock()
		if session.Process != nil && session.Process.Process != nil {
			_ = session.Process.Process.Kill()
		}
		return fmt.Errorf("timeout writing to codex app-server session %s stdin — session terminated to prevent frame interleave", id)
	}
	wrote = true
	session.ownIO.note()
	// A thread this frame resumes is watched for another writer for as long
	// as the app-server runs (cli_session_outside_writer.go). Reading the
	// request's method and thread id is this file's one other look inside a
	// frame, beside the live follow-up tracker's.
	m.noteCodexResumeWritten(session, trimmed)

	fmt.Printf("%s[codex-appserver] → %s (%d bytes)%s\n",
		colorBlue, id, len(trimmed), colorReset)
	return nil
}

// End shuts down a session. First it closes stdin, codex's documented exit
// path. If the process is still alive after codexAppServerGracefulShutdownTimeout
// we interrupt it, and if that also fails we SIGKILL.
func (m *CodexAppServerManager) End(id string) error {
	session := m.Get(id)
	if session == nil {
		return fmt.Errorf("codex app-server session %s not found", id)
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
	// device on (Codex P1 — an earlier revision deregistered immediately,
	// manufacturing absence evidence for a possibly-alive child).
	if session.isKillUnconfirmed() {
		if probeProcessGone(session.Process) {
			if !streamDrainConfirmed(session.streamDone) {
				return fmt.Errorf("codex app-server session %s process absence verified but old stream publishers have not drained; session retained: %w", id, errEndUnconfirmed)
			}
			if !m.removeSessionIfSame(id, session) {
				// The ID is not ours to free: a replacement owns it, or the
				// terminal frame is still in flight under it. Either way this
				// End cannot answer absence (end_confirm.go).
				return fmt.Errorf("codex app-server session %s could not be released — a terminal frame is still in flight or the ID was re-taken: %w", id, errEndUnconfirmed)
			}
			return fmt.Errorf("codex app-server session %s not found", id)
		}
		// Still alive (or unverifiable): re-kill, give the watcher one more
		// bounded chance, and otherwise keep the fence up — visibly.
		if session.Process.Process != nil {
			if killErr := session.Process.Process.Kill(); killErr != nil {
				fmt.Printf("%s[codex-appserver] Re-kill failed for %s: %v%s\n",
					colorRed, id, killErr, colorReset)
			}
		}
		if waitDoneConfirm(processExited, killConfirmTimeout) {
			return nil
		}
		return fmt.Errorf("codex app-server session %s kill unconfirmed after %s; session retained pending process-absence verification: %w", id, killConfirmTimeout, errEndUnconfirmed)
	}

	fmt.Printf("%s[codex-appserver] Ending session %s gracefully...%s\n",
		colorYellow, id, colorReset)

	session.requestStop()
	session.closeStdin()

	select {
	case <-processExited:
	case <-time.After(codexAppServerGracefulShutdownWait):
		fmt.Printf("%s[codex-appserver] Stdin close didn't exit %s — interrupting%s\n",
			colorYellow, id, colorReset)
		_ = interruptProcess(session.Process)
		select {
		case <-processExited:
		case <-time.After(codexAppServerGracefulShutdownWait):
			fmt.Printf("%s[codex-appserver] Force killing session %s%s\n",
				colorRed, id, colorReset)
			if session.Process.Process != nil {
				if killErr := session.Process.Process.Kill(); killErr != nil {
					fmt.Printf("%s[codex-appserver] Kill failed for %s: %v%s\n",
						colorRed, id, killErr, colorReset)
				}
			}
			// BOUNDED wait — see end_confirm.go for why blocking here
			// indefinitely wedged an entire device (2026-08-27).
			if !waitDoneConfirm(processExited, killConfirmTimeout) {
				fmt.Printf("%s[codex-appserver] Kill unconfirmed for %s after %s — retaining tombstone; a later end verifies process absence%s\n",
					colorRed, id, killConfirmTimeout, colorReset)
				session.markKillUnconfirmed()
				// Deliberately NOT "session <id> not found": the process may
				// still be alive, and the server must keep the device fenced
				// until absence is VERIFIED (see the tombstone branch above).
				return fmt.Errorf("codex app-server session %s kill unconfirmed after %s; session retained pending process-absence verification: %w", id, killConfirmTimeout, errEndUnconfirmed)
			}
		}
	}

	// The process has exited, but the watcher retains the session while it
	// collects artifacts and reserves the terminal publish against ID reuse.
	return nil
}

// Get returns the session for id, or nil if it does not exist.
func (m *CodexAppServerManager) Get(id string) *CodexAppServerSession {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessions[id]
}

// ActiveCount returns the number of currently tracked sessions.
func (m *CodexAppServerManager) ActiveCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.sessions)
}

// CleanupStale runs periodically to end sessions idle for longer than maxAge.
// Call as a goroutine: `go m.CleanupStale(codexAppServerMaxLifetime)`. Without this,
// an orchestrator crash that drops the `codex_appserver_end` signal would
// leak codex children indefinitely — each child holds an OpenAI auth session
// and keeps billing until the OS reaps the process. Mirrors
// SessionManager.CleanupStale.
func (m *CodexAppServerManager) CleanupStale(maxAge time.Duration) {
	ticker := time.NewTicker(codexAppServerCleanupInterval)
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

// endStaleSessions ends any session idle for longer than maxAge.
// Split out from CleanupStale so it can be unit-tested without driving the
// ticker.
func (m *CodexAppServerManager) endStaleSessions(maxAge time.Duration) {
	endIdleSessions(&m.mu, m.sessions, maxAge,
		func(s *CodexAppServerSession) (time.Time, int) {
			return s.StartedAt, liveSessionPID(s.Process, processExitSignal(s.processExited, s.done))
		},
		func(id string, _ *CodexAppServerSession, idle time.Duration) {
			fmt.Printf("%s[codex-appserver] Cleaning up stale session %s (idle for %v)%s\n",
				colorYellow, id, idle, colorReset)
			_ = m.End(id)
		})
}

// ShutdownAll ends every active session. Called during agent shutdown so
// codex children don't outlive the agent and silently consume tokens.
func (m *CodexAppServerManager) ShutdownAll() {
	m.mu.RLock()
	ids := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	m.mu.RUnlock()
	if len(ids) > 0 {
		fmt.Printf("%s[codex-appserver] Shutting down %d active session(s)...%s\n",
			colorYellow, len(ids), colorReset)
	}
	for _, id := range ids {
		_ = m.End(id)
	}
}

func (m *CodexAppServerManager) removeSession(id string) {
	m.mu.Lock()
	if s, ok := m.sessions[id]; ok && s.Process != nil && s.Process.Process != nil {
		globalProcessRegistry.Deregister(s.Process.Process.Pid)
	}
	delete(m.sessions, id)
	m.mu.Unlock()
	releaseLedgerSession(id)
}

// removeSessionIfSame removes id only while it still maps to THIS session.
// A kill-unconfirmed tombstone can be dropped (verified process absence) and
// its ID re-used by a new Start while the old wedged exit watcher is still
// running — an unconditional removal from that watcher would then delete the
// REPLACEMENT session and deregister its PID (Codex P2). Every path that
// holds the session pointer removes through this.//
// It also refuses while a terminal frame is in flight for s: the frame is
// already travelling under this ID, so freeing the ID now would let a
// replacement Start receive it as its own shutdown evidence (Codex P2, round
// 4). The publisher performs the removal itself once delivery completes.
//
// Returns whether id is free of s afterwards — false means either a
// replacement already owns the ID or the release is deferred to the in-flight
// publisher, and in both cases the caller must NOT report this session's
// absence.
func (m *CodexAppServerManager) removeSessionIfSame(id string, s *CodexAppServerSession) bool {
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

// readStream forwards every codex stdout frame as `codex_appserver_message`
// and every stderr line as `codex_appserver_stderr`. stdout frames are
// validated as JSON (so a malformed frame is surfaced as
// `codex_appserver_error` instead of being silently passed through), but the
// original line text is forwarded verbatim — we never edit codex's wire
// format.
//
// Publishing uses a single ordered consumer goroutine that drains a bounded
// queue. Every frame in the Codex IDE stdio protocol is a stateful JSON-RPC
// message (a response correlated by id, a turn-completion notification, an
// approval request); silently dropping one would corrupt the orchestrator's
// session state. So:
//   - Frames are NEVER dropped under normal operation.
//   - Every frame carries a monotonic `Seq`, and the orchestrator MUST order
//     and dedup by `Seq`, NOT by Pub/Sub arrival order. Publish order can
//     legitimately differ from `Seq` order: the stdout and stderr scanners each
//     assign `Seq` (atomic) *before* enqueuing, so the two producers can win the
//     channel race out of `Seq` order, and the fatal-error path below publishes
//     synchronously, bypassing the queue. The only invariants the orchestrator
//     relies on are on `Seq` itself (e.g. `_ended` always carries the highest
//     `Seq`, assigned after streamDone), never on arrival order.
//   - If Pub/Sub stalls for codexAppServerEnqueueTimeout while the queue is
//     full, the manager publishes a fatal codex_appserver_error and force-
//     kills the child. Failing-fast is the only safe response: continuing
//     with dropped frames produces silently-broken sessions.
func (m *CodexAppServerManager) readStream(session *CodexAppServerSession, publishFn PublishFunc) {
	defer close(session.streamDone)

	// Single ordered publisher goroutine. The buffered channel preserves the
	// order frames are *enqueued* and the publisher drains serially, so Pub/Sub
	// retries can't reorder what's already queued. Note this is enqueue order,
	// which can differ from `Seq` order (the two producers race seq-assign vs
	// enqueue); the orchestrator sorts by `Seq`, not by arrival.
	queue := make(chan resultMsg, codexAppServerPublishQueueSize)
	publisherDone := startTrackedTerminalPublisher(queue, publishFn)
	// Close queue after both scanners finish so the publisher goroutine drains
	// every remaining frame before signalling streamDone.
	defer func() {
		close(queue)
		<-publisherDone
	}()

	// enqueue blocks up to codexAppServerEnqueueTimeout for queue space.
	// Returns false if the queue is wedged — caller MUST treat that as
	// session-fatal and stop reading (further reads can't be published in
	// order anyway, and dropping silently breaks the JSON-RPC contract).
	enqueue := func(msg resultMsg) bool {
		select {
		case queue <- msg:
			return true
		case <-time.After(codexAppServerEnqueueTimeout):
			return false
		}
	}

	// failSessionFatally surfaces a queue-stall diagnostic via a synchronous
	// publish (bypassing the wedged queue) and kills the child so waitForExit
	// publishes codex_appserver_ended. The publish is synchronous so the
	// diagnostic is actually emitted before the session is torn down; ordering
	// against the async `_ended` is guaranteed by `Seq`, not by this being
	// synchronous (`_error` here gets a lower `Seq` than `_ended`, which is
	// assigned after streamDone), so the orchestrator can always reconstruct
	// "_error then _ended" regardless of arrival order.
	//
	// CAVEAT: this path's trigger is a wedged/slow Pub/Sub, and this synchronous
	// publish uses the SAME publishFn. If Pub/Sub is genuinely DOWN (not merely
	// slow), this call also blocks for the full publishFn timeout (~30 s) and
	// then fails — so the `_error` diagnostic may itself be dropped and the
	// child-kill is delayed until that timeout elapses (worst case roughly
	// enqueueTimeout + publish timeout before the session dies). The diagnostic
	// only reliably lands when Pub/Sub is responsive-but-slow; a true outage
	// degrades to "child killed late, no diagnostic" — still safe (no dropped
	// JSON-RPC frame is mistaken for a live session), just not observable.
	failSessionFatally := func(reason string, droppedType string) {
		fmt.Printf("%s[codex-appserver] Publish queue stalled for %s — failing session (dropped %s)%s\n",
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
			Type:        "codex_appserver_error",
			BootID:      agentBootID,
			SessionID:   session.ID,
			Seq:         int(seq),
		})
		if session.Process != nil && session.Process.Process != nil {
			_ = session.Process.Process.Kill()
		}
	}

	// publishOrFail is the single gate for non-fatal stream frames. It
	// marshals msg first so we can verify the resulting envelope fits
	// Pub/Sub's 10 MB ceiling (the raw-line pre-check above can pass while
	// JSON-string escaping doubles a frame heavy in '"' / '\' beyond what
	// Pub/Sub will accept). On either an oversize envelope or a stalled
	// publish queue it triggers failSessionFatally and returns false so the
	// scanner stops — silently continuing would risk dropping subsequent
	// JSON-RPC frames the orchestrator is correlating against. The double-
	// marshal (here and again in newSessionPublishFn) is the price of
	// keeping PublishFunc's signature unchanged; marshaling a sub-10 MB
	// envelope is cheap relative to the session-fatal cost of a silent drop.
	publishOrFail := func(msg resultMsg, droppedType string) bool {
		encoded, err := json.Marshal(msg)
		if err != nil {
			failSessionFatally(
				fmt.Sprintf("codex app-server envelope failed to marshal: %v — session terminated", err),
				droppedType,
			)
			return false
		}
		if len(encoded) > codexAppServerMaxPublishSize {
			failSessionFatally(
				fmt.Sprintf(
					"codex app-server envelope marshaled to %d bytes after JSON escaping, exceeding the %d-byte publishable limit — session terminated to avoid silent Pub/Sub rejection",
					len(encoded), codexAppServerMaxPublishSize,
				),
				droppedType,
			)
			return false
		}
		if !enqueue(msg) {
			failSessionFatally("codex app-server publish queue stalled — terminating session to avoid dropping JSON-RPC frames", droppedType)
			return false
		}
		return true
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		// Whatever the reader stops on, a live follow-up still waiting for
		// Codex's answer learns the child is gone (relay_follow_up_jsonrpc.go).
		defer session.liveFollowUps.readerDone(false)
		scanner := bufio.NewScanner(session.Stdout)
		scanner.Buffer(make([]byte, 0, 256*1024), codexAppServerMaxLineSize)
		fmt.Printf("%s[codex-appserver] stdout scanner started for %s%s\n",
			colorCyan, session.ID, colorReset)
		lineCount := 0
		for scanner.Scan() {
			lineCount++
			line := scanner.Text()
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			session.ownIO.note()
			session.noteOutput(trimmed)

			// Pre-publish size check (Finding #4 in the secondary review):
			// Pub/Sub messages have a 10 MB ceiling. A frame larger than
			// codexAppServerMaxFrameSize cannot survive a publish — Pub/Sub
			// rejects oversize messages and the orchestrator would never see
			// that JSON-RPC response (turn-completion, approval request, …),
			// leaving its state machine deadlocked waiting for a frame that
			// never arrives. Fail-fast so the orchestrator gets a diagnostic
			// + session_ended instead of silent hangs.
			if len(trimmed) > codexAppServerMaxFrameSize {
				failSessionFatally(
					fmt.Sprintf(
						"codex emitted a %d-byte frame exceeding the %d-byte publishable limit — session terminated to avoid silent drop",
						len(trimmed), codexAppServerMaxFrameSize,
					),
					"codex_appserver_oversize_frame",
				)
				return
			}

			seq := atomic.AddInt64(&session.seq, 1)

			var probe json.RawMessage
			if err := json.Unmarshal([]byte(trimmed), &probe); err != nil {
				// Non-JSON output on stdout is a protocol violation. Surface
				// it to the orchestrator with a clear type so it isn't
				// confused with a legitimate JSON-RPC frame.
				fmt.Printf("%s[codex-appserver] Non-JSON stdout frame on %s: %v (line=%s)%s\n",
					colorRed, session.ID, err, truncateString(trimmed, 200), colorReset)
				if !publishOrFail(resultMsg{
					ID:          session.ID,
					WorkspaceID: session.WorkspaceID,
					UID:         session.UID,
					Output:      fmt.Sprintf("non-JSON frame on codex app-server stdout: %v", err),
					Status:      "error",
					Ts:          time.Now().UnixMilli(),
					Version:     Version,
					Type:        "codex_appserver_error",
					BootID:      agentBootID,
					SessionID:   session.ID,
					Seq:         int(seq),
				}, "codex_appserver_error") {
					return
				}
				continue
			}
			if lineCount <= 3 {
				fmt.Printf("%s[codex-appserver] stdout[%d] %s: %s%s\n",
					colorCyan, lineCount, session.ID, truncateString(trimmed, 200), colorReset)
			}
			// Passive utilization capture: extract token_count rate_limits
			// into the per-account cache cliagent_usage_codex.go reads from.
			// Side-effect only — does not alter framing or block publish.
			captureCodexRateLimitLineFromProducer(trimmed, time.Now(), currentCodexAccountFingerprint(), session.codexCaptureVersion)
			// A completed turn owes the card a reading taken after that turn
			// started, exactly like a terminal `codex` session's terminal
			// event. The frame shapes live in the usage layer, so this file
			// still knows no JSON-RPC semantics.
			// Pairing is measured against the stdout-only line ordinal:
			// `seq` is shared with the stderr scanner, and diagnostics
			// must not push a turn's two completion shapes apart.
			if shape := codexRunCompletionShape(trimmed); shape != "" {
				session.settleUsageRun(shape, int64(lineCount))
			} else if codexRunProgressFrame(trimmed) {
				session.openUsageRun(time.Now())
			}
			// Live follow-ups: answers to the device's own `turn/steer` and the
			// open server requests. Read only; the frame is forwarded as is.
			session.liveFollowUps.inbound(trimmed)
			if !publishOrFail(resultMsg{
				ID:          session.ID,
				WorkspaceID: session.WorkspaceID,
				UID:         session.UID,
				Output:      trimmed,
				Status:      "success",
				Ts:          time.Now().UnixMilli(),
				Version:     Version,
				Type:        "codex_appserver_message",
				SessionID:   session.ID,
				Seq:         int(seq),
			}, "codex_appserver_message") {
				return
			}
		}
		if err := scanner.Err(); err != nil {
			// ErrTooLong (a single line exceeding codexAppServerMaxLineSize)
			// is session-fatal — the scanner is dead after this and any
			// subsequent JSON-RPC frame would be lost. Same fail-fast
			// applies to any other unexpected scanner error so we don't
			// leave the orchestrator waiting for frames that never come.
			fmt.Printf("%s[codex-appserver] stdout scanner error for %s: %v%s\n",
				colorRed, session.ID, err, colorReset)
			failSessionFatally(
				fmt.Sprintf("codex stdout scanner error: %v — session terminated", err),
				"codex_appserver_scanner_error",
			)
		}
		fmt.Printf("%s[codex-appserver] stdout scanner done for %s (%d lines)%s\n",
			colorYellow, session.ID, lineCount, colorReset)
	}()

	go func() {
		defer wg.Done()
		scanner := bufio.NewScanner(session.Stderr)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		fmt.Printf("%s[codex-appserver] stderr scanner started for %s%s\n",
			colorCyan, session.ID, colorReset)
		for scanner.Scan() {
			line := scanner.Text()
			if strings.TrimSpace(line) == "" {
				continue
			}
			seq := atomic.AddInt64(&session.seq, 1)
			fmt.Printf("%s[codex-appserver] stderr %s: %s%s\n",
				colorYellow, session.ID, truncateString(line, 200), colorReset)
			if !publishOrFail(resultMsg{
				ID:          session.ID,
				WorkspaceID: session.WorkspaceID,
				UID:         session.UID,
				Output:      line,
				Status:      "success",
				Ts:          time.Now().UnixMilli(),
				Version:     Version,
				Type:        "codex_appserver_stderr",
				SessionID:   session.ID,
				Seq:         int(seq),
			}, "codex_appserver_stderr") {
				return
			}
		}
		if err := scanner.Err(); err != nil {
			// Unlike the stdout scanner (which fails the session on a scanner
			// error), a stderr error — including ErrTooLong on a line past the
			// 1 MB cap set above — is deliberately NOT session-fatal. stderr is
			// diagnostic, not protocol-critical: a lost or truncated stderr line
			// cannot deadlock the orchestrator's JSON-RPC state machine the way a
			// dropped stdout frame would. Log and let the session continue.
			fmt.Printf("%s[codex-appserver] stderr scanner error for %s: %v%s\n",
				colorRed, session.ID, err, colorReset)
		}
	}()

	wg.Wait()
}

func (m *CodexAppServerManager) waitForExit(session *CodexAppServerSession, publishFn PublishFunc) {
	// Reap the child via os.Process.Wait, NOT exec.Cmd.Wait. Per the
	// StdoutPipe docs, "it is incorrect to call Wait before all reads from
	// the pipe have completed" — exec.Cmd.Wait closes the parent ends of
	// StdoutPipe/StderrPipe the moment the child exits, which can truncate
	// or abort unread frames still in the OS pipe buffer on Windows.
	var state *os.ProcessState
	if session.Process != nil && session.Process.Process != nil {
		state, _ = session.Process.Process.Wait()
	}
	closeProcessExited(session.processExited)
	stoppedByAgent := session.stopRequested()

	session.mu.Lock()
	session.status = "ended"
	if state != nil {
		session.exitCode = state.ExitCode()
	} else {
		session.exitCode = -1
	}
	exit := session.exitCode
	session.mu.Unlock()

	// Drain the stdout/stderr scanner goroutines BEFORE closing pipes so they
	// see EOF naturally on the OS pipe buffer, including the final frame.
	// readStream's deferred publishWg.Wait() runs before its deferred
	// close(streamDone), so by the time we unblock here the in-flight
	// message frames have already been delivered to publishFn. That preserves
	// the invariant the orchestrator relies on: codex_appserver_ended is
	// strictly the last frame for this session and carries the highest Seq.
	select {
	case <-session.streamDone:
	case <-time.After(codexAppServerStreamDrainTimeout):
		fmt.Printf("%s[codex-appserver] Stream drain timed out for %s — forcing pipe close%s\n",
			colorYellow, session.ID, colorReset)
		session.Stdout.Close()
		session.Stderr.Close()
	}

	// Close the parent ends of every pipe. exec.Cmd.Wait would do this for
	// us; since we bypassed it above we mop up ourselves. closeStdin is
	// idempotent (sync.Once).
	session.closeStdin()
	session.Stdout.Close()
	session.Stderr.Close()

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
		uploadedFiles, uploadErrors, _ = collectSessionArtifactsBounded(m.Config, session.ID, session.WorkspaceID, session.Process.Dir, session.StartedAt, sessionArtifactCollectTimeout)
	}

	seq := atomic.AddInt64(&session.seq, 1)

	// Publish codex_appserver_ended in a goroutine: publishFn can block up to
	// 30 s on Pub/Sub network I/O. Calling it directly here would hold the
	// session slot (delaying removeSession below) and slow EndSession-style
	// callers waiting on session.done. Mirrors session.go's session_ended
	// publish pattern.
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
		Output:         fmt.Sprintf("codex app-server ended (exit code: %d)", exit),
		Status:         "success",
		Ts:             time.Now().UnixMilli(),
		Version:        Version,
		Type:           "codex_appserver_ended",
		SessionID:      session.ID,
		ExitCode:       exit,
		StoppedByAgent: stoppedByAgent,
		Seq:            int(seq),
		Files:          uploadedFiles,
		UploadErrors:   uploadErrors,
	}, func() { m.removeSessionIfSame(session.ID, session) }) {
		fmt.Printf("%s[codex-appserver] Suppressed stale codex_appserver_ended for %s — the ID now belongs to a replacement session%s\n",
			colorYellow, session.ID, colorReset)
	}

	// Closing `done` after the publish goroutine has been launched (but
	// without waiting on it) means End() can unblock and the manager can
	// reclaim the session slot in parallel with the Pub/Sub round-trip.
	close(session.done)

	// The process is gone, so any turns still open — ones that never announced
	// their completion — settle here. Keyed off the session lifecycle and
	// launched after the ended publication so it cannot delay or break it.
	session.settleOpenUsageRuns()

	fmt.Printf("%s[codex-appserver] Session %s ended (exit code: %d)%s\n",
		colorYellow, session.ID, exit, colorReset)

	// No-op while the ended frame is still in flight — the publisher's release
	// callback owns the removal in that case (end_confirm.go).
	m.removeSessionIfSame(session.ID, session)
}

/* --------------------------------------------------------------------------
   argv + env builders
   -------------------------------------------------------------------------- */

// buildCodexAppServerArgs constructs argv for `codex app-server`. Stdio is
// codex's default transport; we still pass `--listen stdio://` explicitly so
// the transport is visible in `ps` output and any future change to codex's
// default cannot silently swap us onto WebSocket or Unix sockets.
//
// extraArgs are forwarded after the built-in transport flags so callers can
// supply codex config overrides (e.g. `-c model="gpt-5.4"`). Tokens that
// would conflict with our transport contract (`app-server`, `--listen`) are
// stripped to keep the orchestrator forgiving.
func buildCodexAppServerArgs(extraArgs []string) []string {
	args := []string{"app-server", "--listen", "stdio://"}
	args = append(args, sanitizeCodexAppServerExtraArgs(extraArgs)...)
	return args
}

// buildCodexAppServerLaunchArgs is the argv a session really starts with:
// buildCodexAppServerArgs, then the override of the app's own MCP server
// (codexSessionToolArgs; nil for none). The override comes last and after
// the caller's arguments were sanitized, which removed every caller override
// of the same server (codexConfigKeyNamesMessagingServer).
func buildCodexAppServerLaunchArgs(extraArgs, messagingArgs []string) []string {
	return append(buildCodexAppServerArgs(extraArgs), messagingArgs...)
}

// codexAgentMessagingServerName is the name the app's own MCP server is
// registered under in a Codex session's launch config. Cross-session
// messaging and the files a person sent are tools of this one server
// (shared-constants SESSION_ATTACHMENTS_MCP_SERVER_NAME). Reserved: a
// caller's override of it never reaches Codex.
const codexAgentMessagingServerName = "aiexpedite"

// codexAgentMessagingExecutable is the binary Codex starts as the MCP server:
// this app itself, by its real path. A variable for tests.
var codexAgentMessagingExecutable = func() string {
	exePath, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = resolved
	}
	return exePath
}

// codexTOMLString writes s as a TOML string for a `-c key=value` override: a
// literal string ('…', nothing escaped, so a Windows path stays as it is and
// the value holds no double quote for a shell shim to mangle), or a basic
// string when s itself holds a single quote. ok is false for a value neither
// can hold (a control character).
func codexTOMLString(s string) (string, bool) {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", false
		}
	}
	if !strings.Contains(s, "'") {
		return "'" + s + "'", true
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`, true
}

// codexAgentMessagingEnvVars are the variables Codex hands on to the MCP
// server besides its default few. Codex does not pass its whole environment
// to a server, and `aiexpedite mcp` needs two things from it: the session's
// owner marker, which the app's local endpoint compares with the session it
// finds for the connecting process (session_endpoint.go), and whatever
// names the app's config directory, where that endpoint is (paths.go).
func codexAgentMessagingEnvVars(goos string, getenv func(string) string) []string {
	vars := []string{sessionOwnerEnvVar}
	var configDir string
	switch goos {
	case "windows":
		configDir = "APPDATA"
	case "darwin":
		// HOME is among Codex's defaults.
	default:
		configDir = "XDG_CONFIG_HOME"
	}
	if configDir != "" && getenv(configDir) != "" {
		vars = append(vars, configDir)
	}
	return vars
}

// codexSessionTools are the features of the app's own MCP server one Codex
// launch gets: the tools of cross-session messaging, of the files a person
// sent to the session, of both or of neither.
type codexSessionTools struct {
	messaging   bool
	attachments bool
}

// signedCodexSessionTools reads them off a start, each from its own signed
// field (signedAgentMessagingEnabled, signedSessionAttachmentsEnabled).
func signedCodexSessionTools(cfg *Config, cmd commandMsg) codexSessionTools {
	return codexSessionTools{
		messaging:   signedAgentMessagingEnabled(cfg, cmd),
		attachments: signedSessionAttachmentsEnabled(cfg, cmd),
	}
}

// codexSessionToolArgs is the launch override that gives a Codex session the
// app's own tools: `-c mcp_servers.aiexpedite.…` entries that register
// `<this app> mcp` (agent_messaging_mcp.go) for this one launch, started for
// the features the session gets and no other. The person's own Codex config
// file is never touched.
//
// The three entries name a command, its arguments and the variables it is
// handed, and nothing else: no sandbox, network, allowed-folder or approval
// setting of the session is among them, with or without the tools. The server
// is only ever a client of the running app, which makes every network call
// itself (session_attachments.go).
//
// It is nil unless the SIGNED start turns a feature on, and nil for a
// read-only session whatever else is signed: such a session reviews untrusted
// content and gets no way to reach another session or a sent file. Codex's
// tool list is fixed at launch, so this is also what turning a feature on or
// off changes at the next start or reconnect.
//
// "Signed" is the caller's to establish: signedCodexSessionTools.
func codexSessionToolArgs(tools codexSessionTools, readOnly bool) []string {
	if (!tools.messaging && !tools.attachments) || readOnly {
		return nil
	}
	command, ok := codexTOMLString(codexAgentMessagingExecutable())
	if !ok || command == "''" {
		fmt.Printf("%s[codex-appserver] This app's own path cannot be written into a launch override: the session starts without AI Expedite's tools%s\n",
			colorYellow, colorReset)
		return nil
	}
	envVars := codexAgentMessagingEnvVars(runtime.GOOS, os.Getenv)
	for i, name := range envVars {
		envVars[i] = "'" + name + "'"
	}
	// Messaging alone is started as it always was; any other set names its
	// features.
	serverArgs := "'" + agentMessagingMCPArg + "'"
	if features := sessionMCPFeatureArg(tools.messaging, tools.attachments); features != "" {
		serverArgs += ", '" + features + "'"
	}
	prefix := "mcp_servers." + codexAgentMessagingServerName + "."
	return []string{
		"-c", prefix + "command=" + command,
		"-c", prefix + "args=[" + serverArgs + "]",
		"-c", prefix + "env_vars=[" + strings.Join(envVars, ", ") + "]",
	}
}

// signedAgentMessagingEnabled is a start's agentMessagingEnabled, when the
// start was signed. A computer with no command secret checks no signature, so
// there the flag is inside no signed payload and counts for nothing: the
// session starts without the messaging tools.
func signedAgentMessagingEnabled(cfg *Config, cmd commandMsg) bool {
	return cmd.AgentMessagingEnabled && cfg != nil && cfg.CommandSecret != ""
}

// codexConfigKeyNamesMessagingServer reports a `key=value` config override
// that would set the reserved messaging server, or the whole table it lives
// in: `mcp_servers.aiexpedite`, anything below it, and `mcp_servers` itself
// (an inline table could carry the entry). Quotes around a key part and the
// case of the letters make no difference to what is refused.
func codexConfigKeyNamesMessagingServer(override string) bool {
	key, _, _ := strings.Cut(override, "=")
	var parts []string
	for _, part := range strings.Split(key, ".") {
		parts = append(parts, strings.ToLower(strings.Trim(strings.TrimSpace(part), `"'`)))
	}
	if parts[0] != "mcp_servers" {
		return false
	}
	return len(parts) == 1 || parts[1] == codexAgentMessagingServerName
}

func sanitizeCodexAppServerExtraArgs(extraArgs []string) []string {
	// codex flags whose NEXT token is their value, not a positional. We must not
	// interpret such a value as a transport override: a caller passing
	// `-c --listen` means the config KEY "--listen", not a real `--listen` flag.
	// Without this guard the old code stripped that value AND skipped the token
	// after it, corrupting the `-c` override and silently dropping an arg.
	valuedFlags := map[string]bool{
		"-c": true, "--config": true,
		"--enable": true, "--disable": true,
		"--ws-auth": true,
	}
	cleaned := make([]string, 0, len(extraArgs))
	skipNext := false // skip the value of a stripped --listen
	keepNext := false // pass through the value of a valued flag verbatim
	for i, a := range extraArgs {
		if skipNext {
			skipNext = false
			continue
		}
		if keepNext {
			keepNext = false
			cleaned = append(cleaned, a)
			continue
		}
		lower := strings.ToLower(a)
		switch {
		case lower == "app-server":
			continue
		case (lower == "-c" || lower == "--config") && i+1 < len(extraArgs) &&
			codexConfigKeyNamesMessagingServer(extraArgs[i+1]):
			// The app's MCP server is its own to register
			// (codexSessionToolArgs): a caller's override of it is dropped
			// with its flag, whether or not this launch gets the server.
			skipNext = true
			continue
		case codexInlineConfigNamesMessagingServer(a):
			continue
		case lower == "--listen":
			// `--listen ws://...` would swap us onto WebSocket transport,
			// breaking the JSONL-over-stdio contract this manager assumes.
			// Drop the flag and its value (skipNext is harmless if it's last).
			skipNext = true
			continue
		case strings.HasPrefix(lower, "--listen="):
			continue
		}
		if valuedFlags[lower] {
			keepNext = true
		}
		cleaned = append(cleaned, a)
	}
	return cleaned
}

// codexInlineConfigNamesMessagingServer is codexConfigKeyNamesMessagingServer
// for an override written as one token: `--config=key=value`, `-c=key=value`
// or `-ckey=value`.
func codexInlineConfigNamesMessagingServer(arg string) bool {
	lower := strings.ToLower(arg)
	for _, prefix := range []string{"--config=", "-c="} {
		if strings.HasPrefix(lower, prefix) {
			return codexConfigKeyNamesMessagingServer(arg[len(prefix):])
		}
	}
	if strings.HasPrefix(lower, "-c") && !strings.HasPrefix(lower, "--") && len(arg) > 2 {
		return codexConfigKeyNamesMessagingServer(arg[2:])
	}
	return false
}

// sanitizeCodexAppServerEnv strips environment variables that would confuse
// codex inside a nested session. We preserve CODEX_HOME and OPENAI_API_KEY
// so the user's existing login / API-key configuration carries over (per the
// OpenAI Codex IDE auth docs).
func sanitizeCodexAppServerEnv(env []string) []string {
	filtered := make([]string, 0, len(env))
	for _, e := range env {
		upper := strings.ToUpper(e)
		// CLAUDE_*: if this agent was launched from a Claude Code shell, the
		// parent Claude env would otherwise leak in and confuse downstream
		// telemetry. CODEX_IDE_*: set by the official VS Code / JetBrains
		// extensions and would tell codex it is running embedded inside that
		// IDE, which is not true here.
		if strings.HasPrefix(upper, "CLAUDECODE=") ||
			strings.HasPrefix(upper, "CLAUDE_") ||
			strings.HasPrefix(upper, "CODEX_IDE_") {
			continue
		}
		filtered = append(filtered, e)
	}
	return filtered
}
