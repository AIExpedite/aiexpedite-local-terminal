// File: relay_follow_up_ledger.go
// -----------------------------------------------------------------------------
// Durable follow-up attempt ledger (voice / panel follow-ups, device half;
// VOICE_COMPUTER_RELAY.md "Follow-ups").
//
// A follow-up to a running coding-agent session reaches this device in one of
// two ways:
//
//   - QUEUED: an ordinary relay SEND with turn id `fu_<attemptId>` through the
//     durable turn inbox (relay_turn_inbox.go). On a device that reports
//     relayFollowUps the SEND carries `followUpExpiresAt`; a turn whose expiry
//     (minus followUpSkewMargin) has passed is REFUSED before it can start and
//     answered `relay_turn_ack { outcome: "notWritten", reason: "expired" }`.
//   - LIVE: a signed `relay_follow_up` (envelope `relayfollowup_<attemptId>`)
//     written into the RUNNING CLI as a conversational user message — never on
//     the approval channel. Claude Code takes it as a stream-json user
//     message; Codex as a `turn/steer`, Grok Build as an `_x.ai/interject`,
//     OpenCode (on its ACP driver) as a `_session/steering` and Muse Code (on
//     its MSP driver) as a `turn/steer` naming the running turn, each built by
//     the device itself and settled from the CLI's own answer, and
//     Antigravity (on its ACP driver) as a second `session/prompt` whose write
//     returning is the evidence (relay_follow_up_jsonrpc.go,
//     relay_follow_up_msp.go). Only a kind certified for live follow-ups
//     at the version its session was launched from takes it
//     (liveFollowUpCertified); every other one answers notWritten.
//
// Every live attempt has exactly one durable row, keyed by attempt id:
//
//   accepted  persisted BEFORE any byte is written to the CLI;
//   written   Claude Code: the stdin write returned successfully. Codex and
//             Grok: the CLI answered the request with success;
//   refused   fenced: answered notWritten, and refused forever (also across
//             restarts) — the broker may then deliver the message by a new
//             attempt. Codex and Grok also refuse when the CLI rejected the
//             request at the JSON-RPC request level (nothing reached the
//             conversation);
//   unknown   a write error, no answer in time, or a restart that found the
//             row still accepted: bytes may have reached the CLI, so the
//             broker treats it as uncertain, never as delivered or not
//             written. Only a late success can still make it written.
//
// An attempt still being written or answered in this process is never
// answered from the ledger: a redelivery or a query naming it publishes
// nothing, and the in-flight path answers it.
//
// A repeated attempt id returns its recorded outcome and writes nothing. Rows
// are deleted only when the broker confirms them through `ackedAttemptIds`
// (carried in the signed input of `relay_follow_up_query`); at the cap of
// unconfirmed rows new attempts are refused (ledgerFull). A query for an id
// the ledger never saw is FENCED now (refused) when the broker names this
// ledger's id — rows are kept until confirmed, so absence proves it was never
// seen; a different ledger id (file lost, reinstall) is answered unknown.
// An attempt that cannot be durably fenced (cap reached, write failed) is
// answered unknown, never notWritten: a later delivery of it could still be
// written, so the broker must not resend it under a new attempt.
//
// Exactly ONE agent process owns the ledger, through an exclusive lock on
// `relay-follow-up-ledger.json.lock` held for that process's life (the turn
// inbox's pattern): overlapping processes would otherwise each load their own
// snapshot and overwrite the other's rows. A non-owner never reads or writes
// the ledger; it hands the delivery back (Nack) so the owner answers it.
//
// Follow-up text is never logged.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/pubsub/v2"
)

// Wire values mirrored from shared-constants residentKindsWire.js /
// relayFollowUps.js. Contract-pinned by relay_follow_up_ledger_test.go.
const (
	relayFollowUpCommandType      = "relay_follow_up"
	relayFollowUpQueryCommandType = "relay_follow_up_query"
	relayFollowUpAckResultType    = "relay_follow_up_ack"
	relayFollowUpEnvelopePrefix   = "relayfollowup_"
	relayFollowUpTurnPrefix       = "fu_"

	followUpOutcomeWritten    = "written"
	followUpOutcomeNotWritten = "notWritten"
	followUpOutcomeUnknown    = "unknown"

	followUpReasonExpired              = "expired"
	followUpReasonSessionNotRunning    = "sessionNotRunning"
	followUpReasonConversationMismatch = "conversationMismatch"
	followUpReasonApprovalPending      = "approvalPending"
	followUpReasonNotLiveKind          = "notLiveKind"
	followUpReasonUnseen               = "unseen"
	followUpReasonLedgerFull           = "ledgerFull"

	// CLI_AGENT_IDS.CLAUDE_CODE. Codex and Grok's ids are in
	// relay_follow_up_jsonrpc.go: their app-server and ACP children keep stdin
	// open for the whole session too, and take a live follow-up as a JSON-RPC
	// request once certified (liveFollowUpCertified).
	claudeCodeCliAgentID = "claudeCode"

	followUpProcessedInCurrent = "current"
	followUpProcessedInNext    = "next"
	// RELAY_FOLLOW_UP_PROCESSED_IN.NEXT_PROMPT (3.23.579): OpenCode took the
	// message but holds it until its next prompt (W-O6); terminal-service
	// sends the flush prompt that carries it in.
	followUpProcessedInNextPrompt = "nextPrompt"

	// RELAY_FOLLOW_UP_LIMITS.attemptWindowMs / clockSkewMarginMs.
	followUpAttemptWindow = 120 * time.Second
	followUpSkewMargin    = 15 * time.Second
	// RELAY_ACKED_ATTEMPT_IDS_MAX / RELAY_FOLLOW_UP_QUERY_MAX — over-cap is refused, never truncated.
	followUpAckedMax = 32
	followUpQueryMax = 32

	relayFollowUpLedgerFileName = "relay-follow-up-ledger.json"
	relayFollowUpLedgerVersion  = 1
	// Unconfirmed rows never age out; at this cap new attempts are refused.
	relayFollowUpLedgerMaxRows = 512

	followUpRowAccepted = "accepted"
	followUpRowWritten  = "written"
	followUpRowRefused  = "refused"
	followUpRowUnknown  = "unknown"
)

// liveFollowUpCertified lists the CLIs whose installed version passed the
// live follow-up certification (relay_follow_up_claude_certification_test.go,
// relay_follow_up_codex_certification_test.go,
// relay_follow_up_grok_certification_test.go,
// relay_follow_up_agy_certification_test.go,
// relay_follow_up_musecode_certification_test.go) with the minimum version it
// passed at. A kind not listed answers every live attempt
// notWritten/notLiveKind, so the broker queues.
//
// Codex 0.168.0 and Grok Build 1.0.77 passed their runs on 2026-11-14 (the
// Codex run with its step 8, a steer beside an open approval; the Grok run's
// stranded window held 6 of 10 answers, none answered out of order). Listing
// them here makes a computer ADVERTISE them in liveAgents; nothing is written
// live until the shared-constants broker row is certified too, because the
// broker resolves the follow-up mode from that row before it publishes.
//
// Antigravity 1.5.9 passed its run on 2026-11-15, on its ACP driver only (a
// one-shot `agy` has no running process to write into; the installed version
// counts only where the driver runs it, acpDriverInstalledVersion): a
// follow-up sent as a turn started and one sent mid-command were each taken
// into the running turn once, the running prompt's answer handed the turn
// over (acpHandoverAnswer), and over 10 rounds sent into short turns 9 were
// handed over and 1 arrived after the turn, never into an idle session.
//
// Muse Code 1.4.20 passed its run on 2026-11-16, on its MSP driver only (a
// one-shot `muse exec` has no running process to write into;
// mspDriverInstalledVersion). Muse's answer to a steer does not say where it
// goes, so the device settles one from what Muse does
// (relay_follow_up_msp.go): a follow-up sent as a turn started was run as the
// next turn and answered `next` naming it; one sent mid-command joined the
// running turn, `current`; over 10 near-end rounds 3 were run as the next
// turn and answered so and 7 were refused before a byte was written (the turn
// closes at its final answer), none lost and none misreported.
//
// Claude Code 2.1.322: a message spoken or typed while the agent is working is
// written into the running CLI's stdin instead of waiting for the turn to end.
// Queued delivery was the behaviour the owner asked to remove — a message sat
// as "one message waiting" until the session finished, which is not how the
// CLI itself behaves when you type at it mid-turn.
//
// What the fences still do, and must keep doing: an attempt is refused at the
// stdin boundary under stdinMu when the session is not running, is fenced,
// does not match the conversation, has expired, or has an APPROVAL OPEN
// (ApprovalPending). The last one is not a formality — text written beside an
// open permission prompt can be read by the CLI as the ANSWER to it, which
// would let an unrelated message approve an action nobody approved.
var liveFollowUpCertified = map[string]string{
	claudeCodeCliAgentID:  "2.1.322",
	codexCliAgentID:       "0.168.0",
	grokCliAgentID:        "1.0.77",
	antigravityCliAgentID: "1.5.9",
	museCodeCliAgentID:    "1.4.20",
}

type relayFollowUpRow struct {
	AttemptID   string `json:"attemptId"`
	FollowUpID  string `json:"followUpId,omitempty"`
	SessionID   string `json:"sessionID,omitempty"`
	State       string `json:"state"`
	Reason      string `json:"reason,omitempty"`
	ProcessedIn string `json:"processedIn,omitempty"`
	// MSPTurnID (Muse Code on MSP) is the turn a written steer was seen
	// running in: the named turn (current), or its own turn (next).
	MSPTurnID string `json:"mspTurnId,omitempty"`
	UpdatedAt int64  `json:"updatedAt"`
	// inFlight marks an answer for an attempt this process is still writing or
	// waiting on the CLI's answer for. Never stored: set only on the copy
	// Begin and Query return, so the caller publishes nothing for it.
	inFlight bool
}

type relayFollowUpLedgerFile struct {
	Version  int    `json:"version"`
	LedgerID string `json:"ledgerId"`
	// CreatedAt (ms) is when THIS ledger identity was minted. It authenticates
	// the identity that BeginForLedger / Query use as an execution fence: the
	// `ledgerId` a delivery names rides OUTSIDE the command signature, so an
	// attacker able to alter a captured, validly signed delivery could rewrite
	// an old ledger's id to the currently advertised one and turn an answer of
	// `unknown` (never written) into a write — a message the previous ledger
	// may already have delivered. The signed `ts` cannot be rewritten, so an
	// attempt this ledger never recorded may only execute (or be fenced
	// `notWritten`) when it was minted after this ledger was, by more than
	// the clock-skew margin (vouchesForLocked), which no earlier ledger can
	// have recorded.
	CreatedAt int64              `json:"createdAt,omitempty"`
	Rows      []relayFollowUpRow `json:"rows"`
}

type relayFollowUpLedger struct {
	mu       sync.Mutex
	path     func() string
	now      func() time.Time
	loaded   bool
	ledgerID string
	// createdAtMs mirrors relayFollowUpLedgerFile.CreatedAt for the live ledger.
	createdAtMs int64
	rows        map[string]*relayFollowUpRow
	// acquireOwnership takes the ledger's cross-process lock without waiting
	// (nil while another process holds it); lockFile stays held for the life
	// of the process once taken.
	acquireOwnership func() *os.File
	lockFile         *os.File
	// inFlight holds the attempts this process accepted and has not settled
	// yet: being written, or waiting for the CLI's answer (Codex and Grok wait
	// up to liveFollowUpAnswerTimeout). In memory only: a restart finds such a
	// row still accepted and makes it unknown (loadLocked).
	inFlight map[string]bool
}

func newRelayFollowUpLedger(path func() string) *relayFollowUpLedger {
	l := &relayFollowUpLedger{path: path, now: time.Now, rows: map[string]*relayFollowUpRow{}, inFlight: map[string]bool{}}
	l.acquireOwnership = func() *os.File {
		return tryAcquireRelayTurnInboxLock(l.path() + ".lock")
	}
	return l
}

// ownLocked makes this process the ledger's exclusive owner (the first call
// that wins the lock), then loads the file fresh under that lock. It reports
// whether this process owns the ledger; a non-owner never reads or writes it.
func (l *relayFollowUpLedger) ownLocked() bool {
	if l.lockFile != nil {
		return true
	}
	f := l.acquireOwnership()
	if f == nil {
		return false
	}
	l.lockFile = f
	l.loaded = false
	l.rows = map[string]*relayFollowUpRow{}
	l.loadLocked()
	return true
}

// Own reports whether this process owns the ledger, taking it when free.
func (l *relayFollowUpLedger) Own() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ownLocked()
}

// release gives up ownership (tests simulating a restart over the same file).
func (l *relayFollowUpLedger) release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lockFile != nil {
		_ = unlockFile(l.lockFile)
		_ = l.lockFile.Close()
		l.lockFile = nil
	}
}

// globalRelayFollowUpLedger is taken only by a process that also owns the
// relay-turn inbox (gateOwnershipOn), so the two process-lifetime locks are
// never split between overlapping agent processes.
var globalRelayFollowUpLedger = newRelayFollowUpLedger(func() string {
	return filepath.Join(GetConfigDir(), relayFollowUpLedgerFileName)
}).gateOwnershipOn(func() bool { return globalRelayTurnInbox.Own() })

// gateOwnershipOn makes the ledger takeable only while owns() reports this
// process owns its companion lock (the relay-turn inbox). Both are held for
// the life of the process once taken, so acquiring the ledger first and then
// failing on the inbox would split them between two overlapping processes
// (Linux has no single-instance guard across an automatic update): neither
// could advertise relayFollowUps, and the ownership watcher would never see
// one process holding both. Lock order is ledger.mu -> inbox.mu; the inbox
// never calls into the ledger.
func (l *relayFollowUpLedger) gateOwnershipOn(owns func() bool) *relayFollowUpLedger {
	acquire := l.acquireOwnership
	l.acquireOwnership = func() *os.File {
		if !owns() {
			return nil
		}
		return acquire()
	}
	return l
}

func newLedgerID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("l%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// loadLocked reads the ledger once. A row still `accepted` was being written
// when the process stopped: the bytes may have reached the CLI, so it becomes
// `unknown` for good.
func (l *relayFollowUpLedger) loadLocked() {
	if l.loaded {
		return
	}
	l.loaded = true
	data, err := os.ReadFile(l.path())
	if err == nil {
		var f relayFollowUpLedgerFile
		if json.Unmarshal(data, &f) == nil && f.LedgerID != "" {
			l.ledgerID = f.LedgerID
			l.createdAtMs = f.CreatedAt
			changed := false
			if l.createdAtMs <= 0 {
				// A file written before the identity carried its minting
				// time. Stamp it NOW: that is the conservative direction —
				// every attempt minted before this load is answered unknown
				// instead of being written or fenced on an identity this
				// ledger cannot vouch for.
				l.createdAtMs = l.now().UnixMilli()
				changed = true
			}
			for i := range f.Rows {
				r := f.Rows[i]
				if r.State == followUpRowAccepted {
					r.State = followUpRowUnknown
					changed = true
				}
				l.rows[r.AttemptID] = &r
			}
			if changed {
				_ = l.persistLocked()
			}
			return
		}
	}
	l.ledgerID = newLedgerID()
	l.createdAtMs = l.now().UnixMilli()
	_ = l.persistLocked()
}

func (l *relayFollowUpLedger) persistLocked() error {
	f := relayFollowUpLedgerFile{Version: relayFollowUpLedgerVersion, LedgerID: l.ledgerID, CreatedAt: l.createdAtMs}
	for _, r := range l.rows {
		f.Rows = append(f.Rows, *r)
	}
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return writeRelayTurnInboxAtomic(l.path(), data)
}

// LedgerID is reported in the relayFollowUps capability; "" from a non-owner,
// so a query naming it is answered unknown rather than fenced.
func (l *relayFollowUpLedger) LedgerID() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.ownLocked() {
		return ""
	}
	return l.ledgerID
}

// outcomeOf answers a row as the broker reads it.
func outcomeOf(r *relayFollowUpRow) string {
	switch r.State {
	case followUpRowWritten:
		return followUpOutcomeWritten
	case followUpRowRefused:
		return followUpOutcomeNotWritten
	default:
		return followUpOutcomeUnknown
	}
}

// followUpAttemptCheck is everything a new live attempt is fenced on, read
// before the row is created. Pure inputs, so the rules are testable.
type followUpAttemptCheck struct {
	Now             time.Time
	ExpiresAtMs     int64
	SignedTsMs      int64
	LiveKind        bool
	SessionRunning  bool
	ConversationOK  bool
	ApprovalPending bool
	// EmptyText: the text is empty or whitespace only (Codex, Grok). Grok
	// would run even an empty interjection (G11), so one is never sent.
	EmptyText bool
	// NoActiveTurn: no client prompt's turn is running on the child (Grok,
	// whose interjection into an idle session starts a turn of its own, G8).
	// Codex enforces the same itself through the signed expectedTurnId. For
	// Muse Code, also a turn whose foreground is done (its steer was dropped
	// there, L5 spec S10).
	NoActiveTurn bool
	// TurnMismatch (Muse Code): a turn runs, but not the one the signed
	// expectedTurnId names.
	TurnMismatch bool
}

// expiresAtMs is the attempt's expiry: the EARLIER of the broker's
// `expiresAt` and the signed `ts` plus the attempt window, so an edited
// (unsigned) expiresAt cannot extend it. 0 when neither is known.
func (c followUpAttemptCheck) expiresAtMs() int64 {
	expires := c.ExpiresAtMs
	if c.SignedTsMs > 0 {
		bound := c.SignedTsMs + followUpAttemptWindow.Milliseconds()
		if expires <= 0 || bound < expires {
			expires = bound
		}
	}
	return expires
}

// fenceReason is why a new attempt must be refused, or "" to write it.
func (c followUpAttemptCheck) fenceReason() string {
	expires := c.expiresAtMs()
	if expires <= 0 || c.Now.UnixMilli() > expires-followUpSkewMargin.Milliseconds() {
		return followUpReasonExpired
	}
	if !c.LiveKind {
		return followUpReasonNotLiveKind
	}
	if c.EmptyText {
		return followUpReasonCliRefused
	}
	if !c.SessionRunning {
		return followUpReasonSessionNotRunning
	}
	if !c.ConversationOK {
		return followUpReasonConversationMismatch
	}
	if c.ApprovalPending {
		return followUpReasonApprovalPending
	}
	if c.NoActiveTurn {
		return followUpReasonNoActiveTurn
	}
	if c.TurnMismatch {
		return followUpReasonTurnMismatch
	}
	return ""
}

// Begin decides a live attempt. It returns the recorded row for a repeated id
// (write=false), a refused row for a fenced one, or an `accepted` row already
// on disk (write=true) — only then may the caller write to the CLI.
func (l *relayFollowUpLedger) Begin(attemptID, followUpID, sessionID string, check followUpAttemptCheck) (relayFollowUpRow, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.beginLocked(attemptID, followUpID, sessionID, check)
}

// BeginForLedger is Begin for a delivery that names the ledger its broker
// last saw, with the delivery's SIGNED ts. An attempt this ledger never
// recorded, addressed to another ledger (the file was lost, corrupted or
// replaced since) or minted before this ledger existed, may already have been
// written under the old one, so it is answered unknown — like Query — and
// neither recorded nor written.
func (l *relayFollowUpLedger) BeginForLedger(brokerLedgerID string, signedTsMs int64, attemptID, followUpID, sessionID string, check followUpAttemptCheck) (relayFollowUpRow, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.ownLocked() {
		return relayFollowUpRow{AttemptID: attemptID, State: followUpRowUnknown}, false
	}
	if r := l.rows[attemptID]; r == nil && !l.vouchesForLocked(brokerLedgerID, signedTsMs) {
		return relayFollowUpRow{AttemptID: attemptID, FollowUpID: followUpID, SessionID: sessionID, State: followUpRowUnknown}, false
	}
	return l.beginLocked(attemptID, followUpID, sessionID, check)
}

// vouchesForLocked reports whether THIS ledger can speak for an attempt it has
// no row for: whether its absence proves the attempt never executed.
//
// Two conditions, and the second is the authenticated one:
//   - the delivery names this ledger. `ledgerId` is UNSIGNED, so this alone
//     is only a fail-safe narrowing: rewriting it to the advertised id would
//     otherwise promote an attempt from `unknown` to written (live) or to a
//     `notWritten` fence (a query), either of which can deliver the person's
//     message twice when the previous ledger had already written it.
//   - the delivery was minted after this ledger identity was, by MORE than
//     the clock-skew margin. `ts` is SIGNED (signaturePayload), so it cannot
//     be rewritten without invalidating the HMAC. The broker's clock and this
//     device's differ, so the margin is applied in the conservative
//     direction: an attempt an earlier ledger wrote at device time w was
//     minted no later than w + followUpSkewMargin on the broker's clock (the
//     same bound every follow-up expiry fence already relies on, and the one
//     isCommandStaleAfter enforces on a future-dated ts), and w precedes this
//     ledger's minting, so its ts is below createdAt + margin. Only a ts at
//     or after that point proves no earlier ledger can have seen the attempt.
//     The cost is that attempts minted within the margin of a fresh ledger
//     are answered unknown — rare (a lost or replaced ledger file) and on the
//     safe side.
//
// A delivery with no ts at all cannot be placed against the ledger's lifetime
// and is never vouched for; every `fu_…`/`relayfollowup_` producer signs one.
func (l *relayFollowUpLedger) vouchesForLocked(brokerLedgerID string, signedTsMs int64) bool {
	if brokerLedgerID == "" || brokerLedgerID != l.ledgerID {
		return false
	}
	if signedTsMs <= 0 || l.createdAtMs <= 0 {
		return false
	}
	return signedTsMs >= l.createdAtMs+followUpSkewMargin.Milliseconds()
}

func (l *relayFollowUpLedger) beginLocked(attemptID, followUpID, sessionID string, check followUpAttemptCheck) (relayFollowUpRow, bool) {
	if !l.ownLocked() {
		return relayFollowUpRow{AttemptID: attemptID, State: followUpRowUnknown}, false
	}
	if r := l.rows[attemptID]; r != nil {
		out := *r
		out.inFlight = l.inFlight[attemptID]
		return out, false
	}
	now := l.now().UnixMilli()
	r := &relayFollowUpRow{AttemptID: attemptID, FollowUpID: followUpID, SessionID: sessionID, UpdatedAt: now}
	if len(l.rows) >= relayFollowUpLedgerMaxRows {
		// Not recorded: there is no room, so nothing is fenced and a later
		// delivery of this id could still be written — unknown, not notWritten.
		fmt.Printf("%s[follow-up] ledger full: attempt %s answered unknown%s\n", colorYellow, attemptID, colorReset)
		return relayFollowUpRow{AttemptID: attemptID, State: followUpRowUnknown, Reason: followUpReasonLedgerFull}, false
	}
	if reason := check.fenceReason(); reason != "" {
		r.State = followUpRowRefused
		r.Reason = reason
		l.rows[attemptID] = r
		if err := l.persistLocked(); err != nil {
			fmt.Printf("%s[follow-up] ledger write failed for a refusal: %v%s\n", colorYellow, err, colorReset)
			return l.markNotDurableLocked(r), false
		}
		return *r, false
	}
	r.State = followUpRowAccepted
	l.rows[attemptID] = r
	if err := l.persistLocked(); err != nil {
		// Not durable → never written, and the fence would live in memory
		// only: keep the stored row unknown too, so a redelivery in this
		// process is answered uncertain rather than notWritten.
		return l.markNotDurableLocked(r), false
	}
	l.inFlight[attemptID] = true
	return *r, true
}

// RefuseAccepted fences an `accepted` attempt that the stdin boundary refused
// before writing a byte (refuseAtStdin): the row becomes `refused` — answered
// notWritten, and refused for good like any fence. A row in any other state is
// returned unchanged. A fence that does not reach disk is downgraded to
// unknown (markNotDurableLocked).
func (l *relayFollowUpLedger) RefuseAccepted(attemptID, reason string) relayFollowUpRow {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.inFlight, attemptID)
	if !l.ownLocked() {
		return relayFollowUpRow{AttemptID: attemptID, State: followUpRowUnknown}
	}
	r := l.rows[attemptID]
	if r == nil {
		return relayFollowUpRow{AttemptID: attemptID, State: followUpRowUnknown}
	}
	if r.State != followUpRowAccepted {
		return *r
	}
	r.State = followUpRowRefused
	r.Reason = reason
	r.UpdatedAt = l.now().UnixMilli()
	if err := l.persistLocked(); err != nil {
		fmt.Printf("%s[follow-up] ledger write failed for a refusal: %v%s\n", colorYellow, err, colorReset)
		return l.markNotDurableLocked(r)
	}
	return *r
}

// Finish records the write's outcome: written, or unknown on any write error
// (bytes may have reached the CLI).
func (l *relayFollowUpLedger) Finish(attemptID string, writeErr error, processedIn string) relayFollowUpRow {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.inFlight, attemptID)
	if !l.ownLocked() {
		return relayFollowUpRow{AttemptID: attemptID, State: followUpRowUnknown}
	}
	r := l.rows[attemptID]
	if r == nil {
		return relayFollowUpRow{AttemptID: attemptID, State: followUpRowUnknown}
	}
	if writeErr != nil {
		r.State = followUpRowUnknown
	} else {
		r.State = followUpRowWritten
		r.ProcessedIn = processedIn
	}
	r.UpdatedAt = l.now().UnixMilli()
	_ = l.persistLocked()
	return *r
}

// Settle records how the CLI answered a live attempt written as a JSON-RPC
// request (Codex, Grok; relay_follow_up_jsonrpc.go): the `accepted` row
// becomes written (with processedIn), refused (a request-level refusal:
// nothing reached the conversation, so it is fenced for good like any other
// fence) or unknown. A row in any other state is returned unchanged. A refusal
// that does not reach disk is downgraded to unknown (markNotDurableLocked); a
// written or unknown row that does not reach disk stays accepted on disk,
// which a restart reads as unknown, the conservative direction (as Finish).
func (l *relayFollowUpLedger) Settle(attemptID, state, reason, processedIn string) relayFollowUpRow {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.inFlight, attemptID)
	if !l.ownLocked() {
		return relayFollowUpRow{AttemptID: attemptID, State: followUpRowUnknown}
	}
	r := l.rows[attemptID]
	if r == nil {
		return relayFollowUpRow{AttemptID: attemptID, State: followUpRowUnknown}
	}
	if r.State != followUpRowAccepted {
		return *r
	}
	r.State = state
	r.Reason = reason
	if state == followUpRowWritten {
		r.Reason = ""
		r.ProcessedIn = processedIn
	}
	r.UpdatedAt = l.now().UnixMilli()
	if err := l.persistLocked(); err != nil && state == followUpRowRefused {
		fmt.Printf("%s[follow-up] ledger write failed for a refusal: %v%s\n", colorYellow, err, colorReset)
		return l.markNotDurableLocked(r)
	}
	return *r
}

// SettlePlaced records a Muse Code steer as written, where Muse was seen
// running it: in the turn it named (current) or as its own turn (next), the
// MSP turn mspTurnID. Otherwise as Settle.
func (l *relayFollowUpLedger) SettlePlaced(attemptID, processedIn, mspTurnID string) relayFollowUpRow {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.inFlight, attemptID)
	if !l.ownLocked() {
		return relayFollowUpRow{AttemptID: attemptID, State: followUpRowUnknown}
	}
	r := l.rows[attemptID]
	if r == nil {
		return relayFollowUpRow{AttemptID: attemptID, State: followUpRowUnknown}
	}
	if r.State != followUpRowAccepted {
		return *r
	}
	r.State = followUpRowWritten
	r.Reason = ""
	r.ProcessedIn = processedIn
	r.MSPTurnID = mspTurnID
	r.UpdatedAt = l.now().UnixMilli()
	_ = l.persistLocked()
	return *r
}

// LateWritten records a success the CLI answered after the attempt had
// already been answered unknown for want of an answer: late evidence of
// receipt can only lift unknown to written (SR accepts unknown → written). A
// row the broker has since confirmed away is answered written without being
// stored again. ok is false when there is nothing to publish: the row is in
// another state, or the upgrade did not reach disk (it then stays unknown).
// mspTurnID (Muse Code) is the turn the steer was seen running in.
func (l *relayFollowUpLedger) LateWritten(attemptID, followUpID, sessionID, processedIn, mspTurnID string) (relayFollowUpRow, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.ownLocked() {
		return relayFollowUpRow{}, false
	}
	r := l.rows[attemptID]
	if r == nil {
		return relayFollowUpRow{AttemptID: attemptID, FollowUpID: followUpID, SessionID: sessionID,
			State: followUpRowWritten, ProcessedIn: processedIn, MSPTurnID: mspTurnID, UpdatedAt: l.now().UnixMilli()}, true
	}
	if r.State != followUpRowUnknown {
		return relayFollowUpRow{}, false
	}
	prev := *r
	r.State = followUpRowWritten
	r.Reason = ""
	r.ProcessedIn = processedIn
	r.MSPTurnID = mspTurnID
	r.UpdatedAt = l.now().UnixMilli()
	if err := l.persistLocked(); err != nil {
		*r = prev
		return relayFollowUpRow{}, false
	}
	return *r, true
}

// EndInFlight marks an attempt as no longer in flight in this process. Every
// settling path clears it already; this is the backstop the handler defers.
func (l *relayFollowUpLedger) EndInFlight(attemptID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.inFlight, attemptID)
}

// Query answers one attempt id: its recorded outcome; an id never seen is
// fenced now when this ledger can vouch for its absence (vouchesForLocked),
// else it is unknown.
func (l *relayFollowUpLedger) Query(attemptID, brokerLedgerID string, signedTsMs int64) relayFollowUpRow {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.ownLocked() {
		return relayFollowUpRow{AttemptID: attemptID, State: followUpRowUnknown}
	}
	if r := l.rows[attemptID]; r != nil {
		out := *r
		out.inFlight = l.inFlight[attemptID]
		return out
	}
	if !l.vouchesForLocked(brokerLedgerID, signedTsMs) {
		return relayFollowUpRow{AttemptID: attemptID, State: followUpRowUnknown}
	}
	if len(l.rows) >= relayFollowUpLedgerMaxRows {
		return relayFollowUpRow{AttemptID: attemptID, State: followUpRowUnknown}
	}
	r := &relayFollowUpRow{AttemptID: attemptID, State: followUpRowRefused, Reason: followUpReasonUnseen, UpdatedAt: l.now().UnixMilli()}
	l.rows[attemptID] = r
	if err := l.persistLocked(); err != nil {
		return l.markNotDurableLocked(r)
	}
	return *r
}

// markNotDurableLocked downgrades a fence that did not reach disk, in the
// stored row as well as in the answer. The fence would otherwise live in
// memory only: after a restart it is gone and a redelivered envelope could be
// written. A `notWritten` answer would let the broker resend under a new
// attempt, and the person would get the message twice — so every answer for
// this id, now and after a redelivery, is `unknown`: the person decides.
func (l *relayFollowUpLedger) markNotDurableLocked(r *relayFollowUpRow) relayFollowUpRow {
	r.State = followUpRowUnknown
	r.Reason = ""
	r.UpdatedAt = l.now().UnixMilli()
	return *r
}

// ConfirmAcked deletes exactly the rows the broker confirmed. An accepted
// row (a write in progress) is kept whatever the watermark says.
func (l *relayFollowUpLedger) ConfirmAcked(attemptIDs []string) (int, error) {
	if len(attemptIDs) > followUpAckedMax {
		return 0, fmt.Errorf("ackedAttemptIds carries %d ids, more than the %d allowed", len(attemptIDs), followUpAckedMax)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.ownLocked() {
		return 0, fmt.Errorf("another agent process owns the follow-up ledger")
	}
	n := 0
	for _, id := range attemptIDs {
		if r := l.rows[id]; r != nil && r.State != followUpRowAccepted {
			delete(l.rows, id)
			n++
		}
	}
	if n > 0 {
		_ = l.persistLocked()
	}
	return n, nil
}

/* --------------------------------------------------------------------------
   Commands (called from pubsub.go handleSessionCommand)
   -------------------------------------------------------------------------- */

// relayFollowUpPayload is the unsigned metadata a live attempt carries; the
// text rides in the signed `input`, the attempt id in the signed envelope id.
type relayFollowUpPayload struct {
	AttemptID  string `json:"attemptId"`
	FollowUpID string `json:"followUpId"`
	ExpiresAt  int64  `json:"expiresAt"`
	LedgerID   string `json:"ledgerId"`
}

// relayFollowUpQuery is the SIGNED input of relay_follow_up_query.
type relayFollowUpQuery struct {
	AttemptIDs      []string `json:"attemptIds"`
	LedgerID        string   `json:"ledgerId"`
	AckedAttemptIDs []string `json:"ackedAttemptIds"`
}

func relayFollowUpAttemptIDFromEnvelope(id string) (string, bool) {
	if !strings.HasPrefix(id, relayFollowUpEnvelopePrefix) || len(id) <= len(relayFollowUpEnvelopePrefix) {
		return "", false
	}
	return id[len(relayFollowUpEnvelopePrefix):], true
}

func relayFollowUpAckFrame(cmd commandMsg, agentID string, r relayFollowUpRow, ledgerID string) resultMsg {
	return resultMsg{
		ID:                  relayFollowUpEnvelopePrefix + r.AttemptID,
		WorkspaceID:         cmd.WorkspaceID,
		UID:                 cmd.UID,
		AgentID:             agentID,
		Status:              "success",
		Ts:                  time.Now().UnixMilli(),
		Version:             Version,
		BootID:              agentBootID,
		Type:                relayFollowUpAckResultType,
		SessionID:           cmd.SessionID,
		FollowUpAttemptID:   r.AttemptID,
		FollowUpID:          r.FollowUpID,
		FollowUpOutcome:     outcomeOf(&r),
		FollowUpReason:      r.Reason,
		FollowUpProcessedIn: r.ProcessedIn,
		FollowUpMSPTurnID:   r.MSPTurnID,
		FollowUpLedgerID:    ledgerID,
	}
}

// liveFollowUpKind reports whether a kind is certified for live follow-ups at
// its installed version: Claude Code (a stream-json user message), Codex
// (`turn/steer`) and Grok Build (`_x.ai/interject`) can be, each once it is in
// liveFollowUpCertified. The other kinds run one process per turn, so there is
// no running CLI to write into.
//
// Membership in liveFollowUpCertified is not on its own certification: the
// run passes against ONE version, and an older build of the same CLI was
// never exercised. So the installed version is compared against the recorded
// minimum, and anything that cannot be established — an unparseable minimum,
// an unreadable or unparseable installed version — fails closed to queued
// delivery (Codex P2 on #219).
func liveFollowUpKind(cliAgentID string) bool {
	return liveFollowUpVersionCertified(cliAgentID, liveFollowUpInstalledVersion(cliAgentID))
}

// liveFollowUpVersionCertified reports whether version (major.minor.patch)
// meets the certified minimum for cliAgentID. An empty version, or an
// unparseable minimum, fails closed.
func liveFollowUpVersionCertified(cliAgentID, version string) bool {
	minVersion, ok := liveFollowUpCertified[cliAgentID]
	if !ok || semverRe.FindStringSubmatch(minVersion) == nil {
		return false
	}
	return version != "" && compareSemver(version, minVersion) >= 0
}

// cliLaunchVersion reads the version of the binary a session of cliAgentID is
// about to spawn, plus the (path, mtime, size) identity it was read from, so
// confirmCliLaunchVersion can check that exact binary is what started. It
// probes only while that kind is certified for live follow-ups at all, so an
// uncertified kind never pays a `--version` spawn per session start.
func cliLaunchVersion(cliAgentID, executable string) (string, versionProbeKey) {
	if _, ok := liveFollowUpCertified[cliAgentID]; !ok || executable == "" {
		return "", versionProbeKey{}
	}
	followUpProbeVersion(cliAgentID, executable)
	v, key, ok := peekCachedProbeVersionIdentity(executable)
	m := semverRe.FindStringSubmatch(v)
	if !ok || m == nil {
		return "", versionProbeKey{}
	}
	return m[0], key
}

// confirmCliLaunchVersion keeps the version cliLaunchVersion read only when
// the binary on disk still has the identity it was read from once the child
// has started. An upgrade landing between the probe and the spawn makes the
// launched build unknown, which fails closed to queued delivery.
func confirmCliLaunchVersion(executable, version string, key versionProbeKey) string {
	if version == "" {
		return ""
	}
	info, err := os.Stat(executable)
	if err != nil || key != (versionProbeKey{Path: executable, ModUnix: info.ModTime().UnixNano(), Size: info.Size()}) {
		return ""
	}
	return version
}

// followUpProbeVersion is the cached `--version` read behind both follow-up
// version checks. Grok has one probe (grokProbeVersion): a plain spawn would
// hand it the inherited environment, and on Windows would cache "" for an npm
// `grok.cmd` under the key every other reader shares.
func followUpProbeVersion(cliAgentID, path string) string {
	if cliAgentID == grokCliAgentID {
		return grokProbeVersion(path)
	}
	return cachedProbeVersion(path)
}

// liveFollowUpInstalledVersion is the installed major.minor.patch of a
// certified CLI, or "" when it cannot be read. A var so the ledger tests and
// the certification run can pin a version instead of spawning the real CLI.
// The probe is the shared (path, mtime, size) cache, so an accepted attempt
// spawns `--version` only after the binary actually changed.
var liveFollowUpInstalledVersion = func(cliAgentID string) string {
	var path string
	switch cliAgentID {
	case claudeCodeCliAgentID:
		path = resolveClaudePath()
	case codexCliAgentID:
		path = resolveExecutable("codex")
	case grokCliAgentID:
		// resolveExecutable falls back to Grok's installer directory.
		path = resolveExecutable("grok")
	case opencodeCliAgentID, antigravityCliAgentID:
		// Live only on the ACP driver: a version the driver does not run (or
		// a build without the driver) is no version at all here.
		return acpDriverInstalledVersion(cliAgentID)
	case museCodeCliAgentID:
		// Live only on the MSP driver, likewise.
		return mspDriverInstalledVersion()
	default:
		return ""
	}
	if path == "" {
		return ""
	}
	m := semverRe.FindStringSubmatch(followUpProbeVersion(cliAgentID, path))
	if m == nil {
		return ""
	}
	return m[0]
}

// handleRelayFollowUpCommand answers a live attempt or a reconciliation query.
// It always publishes an answer per attempt; it never interrupts, ends or
// restarts the running turn. It returns false only when another agent process
// owns the ledger: the caller must Nack so Pub/Sub hands it to the owner.
func handleRelayFollowUpCommand(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, cfg *Config) bool {
	ledger := globalRelayFollowUpLedger
	if !ledger.Own() {
		fmt.Printf("%s[follow-up] Another agent process owns the follow-up ledger — handing %s back%s\n", colorYellow, cmd.ID, colorReset)
		return false
	}
	agentID := cmd.AgentID
	if agentID == "" && cfg != nil {
		agentID = cfg.AgentID
	}
	publish := func(r relayFollowUpRow) {
		pubCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := publishMsg(pubCtx, topic, relayFollowUpAckFrame(cmd, agentID, r, ledger.LedgerID())); err != nil {
			fmt.Printf("%s[follow-up] failed to publish the answer for %s: %v%s\n", colorRed, r.AttemptID, err, colorReset)
		}
	}

	if cmd.Type == relayFollowUpQueryCommandType {
		var q relayFollowUpQuery
		if err := json.Unmarshal([]byte(cmd.Input), &q); err != nil || len(q.AttemptIDs) > followUpQueryMax {
			fmt.Printf("%s[follow-up] malformed or over-cap query refused%s\n", colorYellow, colorReset)
			return true
		}
		if _, err := ledger.ConfirmAcked(q.AckedAttemptIDs); err != nil {
			fmt.Printf("%s[follow-up] %v%s\n", colorYellow, err, colorReset)
		}
		for _, id := range q.AttemptIDs {
			// An attempt still being written or answered here is answered by
			// that path, never from the ledger: its `accepted` row reads as
			// unknown and would make a delivered message uncertain.
			if r := ledger.Query(id, q.LedgerID, cmd.Ts); !r.inFlight {
				publish(r)
			}
		}
		return true
	}

	attemptID, ok := relayFollowUpAttemptIDFromEnvelope(cmd.ID)
	if !ok {
		return true
	}
	p := relayFollowUpPayload{
		AttemptID:  cmd.FollowUpAttemptID,
		FollowUpID: cmd.FollowUpID,
		ExpiresAt:  cmd.FollowUpAttemptExpiresAt,
		LedgerID:   cmd.FollowUpLedgerID,
	}
	// The unsigned metadata must name the signed attempt. A mismatch is
	// refused through the ledger like any fence, so the attempt id stays
	// refused: a later, genuine delivery of it is never written after the
	// broker was told it was not.
	metadataMatches := p.AttemptID == "" || p.AttemptID == attemptID
	target := liveFollowUpTargetFor(cmd.SessionID)
	check := target.attemptCheck(cmd, p, metadataMatches)
	row, write := ledger.BeginForLedger(p.LedgerID, cmd.Ts, attemptID, p.FollowUpID, cmd.SessionID, check)
	if !write {
		// A redelivery while the first delivery is still being written or
		// answered here publishes nothing: that delivery answers it.
		if !row.inFlight {
			publish(row)
		}
		return true
	}
	defer ledger.EndInFlight(attemptID)
	if target.claude != nil {
		writeClaudeLiveFollowUp(publish, ledger, cmd, attemptID, check, target.claude)
		return true
	}
	writeJSONRPCLiveFollowUp(publish, ledger, cmd, attemptID, p, check, target)
	return true
}

// liveFollowUpTarget is the session a live attempt names, in whichever of the
// managers that can take one holds it. All nil: no such session here.
type liveFollowUpTarget struct {
	claude *ClaudeNativeSession
	codex  *CodexAppServerSession
	grok   *GrokACPSession
	// acp is an OpenCode or Antigravity session on its ACP driver, or a Muse
	// Code session on its MSP driver, and acpManager the manager (its
	// profile) that holds it.
	acp        *ACPSession
	acpManager *ACPManager
}

func liveFollowUpTargetFor(sessionID string) liveFollowUpTarget {
	if globalClaudeNativeManager != nil {
		if s := globalClaudeNativeManager.Get(sessionID); s != nil {
			return liveFollowUpTarget{claude: s}
		}
	}
	if globalCodexAppServerManager != nil {
		if s := globalCodexAppServerManager.Get(sessionID); s != nil {
			return liveFollowUpTarget{codex: s}
		}
	}
	if globalGrokACPManager != nil {
		if s := globalGrokACPManager.Get(sessionID); s != nil {
			return liveFollowUpTarget{grok: s}
		}
	}
	for _, m := range acpDriverManagers() {
		if s := m.Get(sessionID); s != nil {
			return liveFollowUpTarget{acp: s, acpManager: m}
		}
	}
	return liveFollowUpTarget{}
}

// attemptCheck is everything a new live attempt on this target is fenced on
// (spec §2.3), read before the ledger row is created.
func (t liveFollowUpTarget) attemptCheck(cmd commandMsg, p relayFollowUpPayload, metadataMatches bool) followUpAttemptCheck {
	check := followUpAttemptCheck{Now: time.Now(), ExpiresAtMs: p.ExpiresAt, SignedTsMs: cmd.Ts}
	// A fenced session (moved or max-parked off this computer) takes nothing
	// but its END, so it is not running for a follow-up.
	fenced := isSessionFenced(cmd.SessionID)
	// Every kind is gated on the version the running child was LAUNCHED from,
	// not the one installed now: an in-place upgrade must not make a session
	// started from an older, uncertified build live-eligible (Codex P2 on
	// #219).
	switch {
	case t.claude != nil:
		s := t.claude
		check.LiveKind = liveFollowUpVersionCertified(claudeCodeCliAgentID, s.launchedVersion)
		check.SessionRunning = s.Status() == "running" && !fenced
		// A relay session id is bound to one CLI conversation (a resume is a
		// new session id), so the session being this one is the match.
		check.ConversationOK = metadataMatches
		check.ApprovalPending = s.pendingApprovals.Load() > 0
	case t.codex != nil:
		s := t.codex
		check.LiveKind = s.liveFollowUps != nil && liveFollowUpVersionCertified(codexCliAgentID, s.launchedVersion)
		check.EmptyText = strings.TrimSpace(cmd.Input) == ""
		check.SessionRunning = s.Status() == "running" && !fenced
		// The thread and the turn the steer names ride in the signature; Codex
		// itself refuses a steer whose turn is not the one running.
		check.ConversationOK = metadataMatches && cmd.ConversationID != "" && cmd.ExpectedTurnID != ""
		check.ApprovalPending = s.liveFollowUps.approvalPending()
	case t.grok != nil:
		s := t.grok
		check.LiveKind = s.liveFollowUps != nil && liveFollowUpVersionCertified(grokCliAgentID, s.launchedVersion)
		check.EmptyText = strings.TrimSpace(cmd.Input) == ""
		check.SessionRunning = s.Status() == "running" && !fenced
		// The signed conversation must be the ACP session this child is on.
		check.ConversationOK = metadataMatches && cmd.ConversationID != "" && cmd.ConversationID == s.liveFollowUps.acpSession()
		check.ApprovalPending = s.liveFollowUps.approvalPending()
		check.NoActiveTurn = !s.liveFollowUps.grokTurnRunning()
	case t.acp != nil && t.acpManager != nil && isMSPDriverKind(t.acpManager.profile.cliAgentID):
		s := t.acp
		check.LiveKind = s.liveFollowUps != nil && liveFollowUpVersionCertified(museCodeCliAgentID, s.launchedVersion)
		check.EmptyText = strings.TrimSpace(cmd.Input) == ""
		check.SessionRunning = s.Status() == "running" && !fenced
		// The signed conversation must be the session this host serves, and
		// the signed expectedTurnId must name a turn: Muse itself refuses a
		// steer into any other (L5 spec §4.3).
		check.ConversationOK = metadataMatches && cmd.ConversationID != "" && cmd.ExpectedTurnID != "" &&
			cmd.ConversationID == s.liveFollowUps.mspSession()
		check.ApprovalPending = s.liveFollowUps.approvalPending()
		// A turn whose final answer has completed (or whose foreground is
		// done) takes no steer: Muse dropped the ones it read there.
		running, closing := s.liveFollowUps.mspTurn()
		check.NoActiveTurn = running == "" || closing
		check.TurnMismatch = !check.NoActiveTurn && running != cmd.ExpectedTurnID
	case t.acp != nil && t.acpManager != nil:
		s := t.acp
		kind := t.acpManager.profile.cliAgentID
		// OpenCode steers only on a session whose `initialize` advertised it,
		// whatever its version said (L3/L4 spec §2.2).
		check.LiveKind = s.liveFollowUps != nil && liveFollowUpVersionCertified(kind, s.launchedVersion) &&
			(kind != opencodeCliAgentID || s.liveFollowUps.steeringAdvertised())
		check.EmptyText = strings.TrimSpace(cmd.Input) == ""
		check.SessionRunning = s.Status() == "running" && !fenced
		// The signed conversation must be the ACP session this child is on.
		check.ConversationOK = metadataMatches && cmd.ConversationID != "" && cmd.ConversationID == s.liveFollowUps.acpSession()
		check.ApprovalPending = s.liveFollowUps.approvalPending()
		// Never into an idle session: a steer there adds nothing (OpenCode
		// answers promptRequired) and a prompt there starts a turn of its own
		// (Antigravity). The broker queues it as the next turn instead.
		check.NoActiveTurn = !s.liveFollowUps.clientTurnRunning()
	}
	return check
}

// writeClaudeLiveFollowUp writes an accepted Claude Code attempt as a
// stream-json user message; the stdin write returning is its evidence.
func writeClaudeLiveFollowUp(publish func(relayFollowUpRow), ledger *relayFollowUpLedger, cmd commandMsg, attemptID string, check followUpAttemptCheck, session *ClaudeNativeSession) {
	// The fence is decided again at the stdin boundary, under stdinMu right
	// before the write: SendAccepting can wait there behind another stdin
	// write (up to its write timeout), and the check above may pass up to the
	// skew margin before the broker's expiry, so without this the message
	// could be written after the broker expired the attempt and queued a
	// replacement. processedIn is read there too: a `result` already read
	// means the running turn ended, so the agent takes this message as a new
	// turn.
	processedIn := followUpProcessedInCurrent
	var refusedAtStdin *relayFollowUpRow
	// The follow-up's signed disposition is applied under stdinMu, after the
	// fence below passes and BEFORE its text is written: an asking (voice)
	// follow-up lowers the open turn first, so no prompt it raises can be
	// answered under the turn's earlier allow (claude_native_approval.go).
	err := globalClaudeNativeManager.SendTurn(cmd.SessionID, cmd.Input, func() error {
		recheck := check
		recheck.Now = time.Now()
		recheck.ApprovalPending = session.pendingApprovals.Load() > 0
		// The session's own state is re-read here too, not carried over from
		// the pre-lock snapshot: /online records a fenced id BEFORE it ends
		// the session asynchronously, so a session fenced (moved or
		// max-parked) off this computer while this write waited on stdinMu
		// would otherwise still be written to (Codex P2 on #219). Both reads
		// are leaf locks — the session's own mutex, already taken under
		// stdinMu by the writer, and the fenced-id set — so neither can
		// deadlock against the manager here.
		recheck.SessionRunning = session.Status() == "running" && !isSessionFenced(cmd.SessionID)
		if reason := recheck.fenceReason(); reason != "" {
			row := ledger.RefuseAccepted(attemptID, reason)
			refusedAtStdin = &row
			return errFollowUpRefusedAtStdin
		}
		if session.turnSettled.Load() {
			processedIn = followUpProcessedInNext
		}
		return nil
	}, claudeFollowUpApprovalOf(cmd))
	if refusedAtStdin != nil {
		publish(*refusedAtStdin)
		return
	}
	publish(ledger.Finish(attemptID, err, processedIn))
}

// writeJSONRPCLiveFollowUp writes an accepted Codex or Grok attempt as the
// request the device builds itself (relay_follow_up_jsonrpc.go) and settles it
// from the CLI's own answer. Neither CLI de-duplicates the request, so the
// ledger row is what keeps it at most once.
func writeJSONRPCLiveFollowUp(publish func(relayFollowUpRow), ledger *relayFollowUpLedger, cmd commandMsg, attemptID string, p relayFollowUpPayload, check followUpAttemptCheck, target liveFollowUpTarget) {
	rpcID := relayLiveFollowUpRPCID(attemptID)
	var (
		kind    string
		tracker *liveFollowUpTracker
		status  func() string
		send    func(id, payload string, accept func() error) error
		frame   string
		err     error
	)
	switch {
	case target.codex != nil && globalCodexAppServerManager != nil:
		kind, tracker, status, send = codexCliAgentID, target.codex.liveFollowUps, target.codex.Status, globalCodexAppServerManager.SendAccepting
		frame, err = codexSteerFrame(rpcID, cmd.ConversationID, cmd.ExpectedTurnID, p.FollowUpID, cmd.Input)
	case target.grok != nil && globalGrokACPManager != nil:
		kind, tracker, status, send = grokCliAgentID, target.grok.liveFollowUps, target.grok.Status, globalGrokACPManager.SendAccepting
		frame, err = grokInterjectFrame(rpcID, cmd.ConversationID, cmd.Input, attemptID)
	case target.acp != nil && target.acpManager != nil:
		// The device's own frame: written past the client-frame fence, which
		// no client may use to send OpenCode's steering (sendDeviceFrame).
		kind, tracker, status, send = target.acpManager.profile.cliAgentID, target.acp.liveFollowUps, target.acp.Status, target.acpManager.sendDeviceFrame
		switch kind {
		case opencodeCliAgentID:
			frame, err = openCodeSteerFrame(rpcID, cmd.ConversationID, cmd.Input)
		case antigravityCliAgentID:
			// A prompt, not a follow-up request: its answer is a turn's end.
			rpcID = relayFollowUpPromptRPCID(attemptID)
			frame, err = antigravityFollowUpPromptFrame(rpcID, cmd.ConversationID, cmd.Input)
		case museCodeCliAgentID:
			// Muse takes only a UUIDv7 commandId: one derived from the
			// attempt and its signed ts, so a redelivery carries the same.
			commandID, ok := mspFollowUpCommandID(attemptID, cmd.Ts)
			if !ok {
				publish(ledger.RefuseAccepted(attemptID, followUpReasonCliRefused))
				return
			}
			frame, err = mspSteerFrame(rpcID, cmd.ConversationID, cmd.ExpectedTurnID, commandID, cmd.Input)
		default:
			publish(ledger.RefuseAccepted(attemptID, followUpReasonNotLiveKind))
			return
		}
	default:
		publish(ledger.RefuseAccepted(attemptID, followUpReasonSessionNotRunning))
		return
	}
	if err != nil {
		publish(ledger.RefuseAccepted(attemptID, followUpReasonCliRefused))
		return
	}
	// The fence is decided again at the stdin boundary, under stdinMu right
	// before the write, for the same reasons as Claude Code's. The tracker's
	// part (an open client-bound request; for Grok, the running turn) is read
	// in the same step that registers the answer waiter and, for Grok, records
	// the interjection on the running prompt.
	var answer <-chan liveFollowUpAnswer
	var refusedAtStdin *relayFollowUpRow
	// Muse Code: the steer's commandId, by which its own userMessage item and
	// turn are recognised (awaitMSPPlacement).
	mspCommandID := ""
	if kind == museCodeCliAgentID {
		mspCommandID, _ = mspFollowUpCommandID(attemptID, cmd.Ts)
	}
	err = send(cmd.SessionID, frame, func() error {
		recheck := check
		recheck.Now = time.Now()
		recheck.SessionRunning = status() == "running" && !isSessionFenced(cmd.SessionID)
		ch, reason := tracker.admitLiveWriteFor(rpcID, attemptID, cmd.Input, cmd.ExpectedTurnID, func(s liveWriteState) string {
			c := recheck
			c.SessionRunning = c.SessionRunning && !s.Closed
			c.ApprovalPending = s.ApprovalPending
			c.NoActiveTurn = s.NoActiveTurn
			c.TurnMismatch = s.TurnMismatch
			return c.fenceReason()
		})
		if reason != "" {
			row := ledger.RefuseAccepted(attemptID, reason)
			refusedAtStdin = &row
			return errFollowUpRefusedAtStdin
		}
		answer = ch
		if mspCommandID != "" {
			tracker.mspWatchSteer(rpcID, mspCommandID, cmd.ExpectedTurnID)
		}
		return nil
	})
	if refusedAtStdin != nil {
		publish(*refusedAtStdin)
		return
	}
	if err != nil {
		if answer == nil {
			// Refused before the stdin boundary (the session ended, or its
			// Send rejected the frame): nothing was written.
			tracker.forget(rpcID)
			reason := followUpReasonCliRefused
			if status() != "running" {
				reason = followUpReasonSessionNotRunning
			}
			publish(ledger.RefuseAccepted(attemptID, reason))
			return
		}
		// The write itself failed: some bytes may have reached the CLI.
		tracker.forget(rpcID)
		publish(ledger.Settle(attemptID, followUpRowUnknown, followUpReasonWriteFailed, ""))
		return
	}
	timer := time.NewTimer(liveFollowUpAnswerTimeout)
	defer timer.Stop()
	if kind == antigravityCliAgentID {
		// agy processes every prompt written to it, as a steer or as the next
		// turn, and answers it only when that turn ends: the write returning
		// is the evidence (L3/L4 spec §2.6). The RUNNING prompt's answer says
		// which: `end_turn` means agy handed the turn over and this prompt
		// carries it on, `current` (acpHandoverAnswer: with or without
		// `usage`); an error or another stopReason ended that turn for a
		// reason of its own, so agy runs this prompt as the next turn,
		// `next`, settled under this prompt's own id. No answer in time: the
		// turn is still running with this prompt queued into it.
		processedIn := followUpProcessedInCurrent
		select {
		case a := <-answer:
			if !a.Exited && !acpHandoverAnswer(a.Frame) {
				processedIn = followUpProcessedInNext
			}
		case <-timer.C:
		}
		publish(ledger.Settle(attemptID, followUpRowWritten, "", processedIn))
		return
	}
	select {
	case a := <-answer:
		if kind == museCodeCliAgentID {
			settleMSPLiveFollowUp(publish, ledger, tracker, rpcID, attemptID, p.FollowUpID, cmd.SessionID, a, check)
			return
		}
		publish(settleLiveFollowUpAnswer(ledger, kind, attemptID, a))
	case <-timer.C:
		// No answer yet: unknown now, and a success that still arrives within
		// the attempt window (plus the skew margin) lifts it to written.
		tracker.markLate(rpcID)
		publish(ledger.Settle(attemptID, followUpRowUnknown, followUpReasonNoAnswer, ""))
		deadline := time.UnixMilli(check.expiresAtMs()).Add(followUpSkewMargin)
		go awaitLateLiveFollowUpAnswer(publish, ledger, tracker, kind, rpcID, attemptID, p.FollowUpID, cmd.SessionID, answer, deadline)
	}
}

// settleLiveFollowUpAnswer records the CLI's answer (or the child's exit) on
// the attempt's row. A written Codex or Grok attempt always joined the turn
// that was running: Codex enforces that through expectedTurnId, and the Grok
// answer hold keeps a stranded interjection's reply inside that turn. A
// written OpenCode steer joined it too, unless its answer was read after that
// turn's own: OpenCode then holds it for the next prompt (W-O6, `nextPrompt`).
func settleLiveFollowUpAnswer(ledger *relayFollowUpLedger, kind, attemptID string, a liveFollowUpAnswer) relayFollowUpRow {
	if a.Exited {
		return ledger.Settle(attemptID, followUpRowUnknown, followUpReasonNoAnswer, "")
	}
	v := classifyLiveFollowUpAnswerFor(kind, a)
	processedIn := ""
	if v.State == followUpRowWritten {
		processedIn = liveFollowUpProcessedIn(kind, a)
	}
	return ledger.Settle(attemptID, v.State, v.Reason, processedIn)
}

// settleMSPLiveFollowUp settles a Muse Code steer from Muse's answer AND from
// what Muse then does. A refusal, an unrecognised answer or the host's exit is
// settled at once, as for the other kinds. A steer Muse took for the running
// turn is settled only once Muse is seen running it: written `current` when
// its userMessage is in that turn, written `next` (with Muse's turn id for
// it) when Muse runs it as a turn of its own, and `unknown` (unplaced) when
// neither is seen by the attempt's expiry or soon after that turn ended. The
// attempt stays in flight meanwhile, so a redelivery publishes nothing. A
// placement seen after the unknown, while the broker can still take it,
// lifts it to written.
func settleMSPLiveFollowUp(publish func(relayFollowUpRow), ledger *relayFollowUpLedger, tracker *liveFollowUpTracker, rpcID, attemptID, followUpID, sessionID string, a liveFollowUpAnswer, check followUpAttemptCheck) {
	if a.Exited {
		tracker.forget(rpcID)
		publish(ledger.Settle(attemptID, followUpRowUnknown, followUpReasonNoAnswer, ""))
		return
	}
	v := classifyMSPSteerAnswer(a.Frame, a.ExpectedTurnID)
	if v.State != followUpRowWritten {
		tracker.forget(rpcID)
		publish(ledger.Settle(attemptID, v.State, v.Reason, ""))
		return
	}
	expires := time.UnixMilli(check.expiresAtMs())
	if pl, ok := tracker.awaitMSPPlacement(rpcID, expires, true); ok {
		tracker.forget(rpcID)
		if pl.exited {
			publish(ledger.Settle(attemptID, followUpRowUnknown, followUpReasonNoAnswer, ""))
			return
		}
		publish(ledger.SettlePlaced(attemptID, pl.processedIn, pl.turnID))
		return
	}
	publish(ledger.Settle(attemptID, followUpRowUnknown, followUpReasonUnplaced, ""))
	go func() {
		defer tracker.forget(rpcID)
		pl, ok := tracker.awaitMSPPlacement(rpcID, expires.Add(followUpSkewMargin), false)
		if !ok || pl.exited {
			return
		}
		if row, ok := ledger.LateWritten(attemptID, followUpID, sessionID, pl.processedIn, pl.turnID); ok {
			fmt.Printf("%s[follow-up] attempt %s seen running after it was answered unknown: written%s\n", colorCyan, attemptID, colorReset)
			publish(row)
		}
	}()
}

// liveFollowUpProcessedIn is where a written attempt went: the running turn,
// or (OpenCode) held for the next prompt.
func liveFollowUpProcessedIn(kind string, a liveFollowUpAnswer) string {
	if kind == opencodeCliAgentID && a.AfterPrompt {
		return followUpProcessedInNextPrompt
	}
	return followUpProcessedInCurrent
}

// awaitLateLiveFollowUpAnswer keeps listening, after the answer timeout, for
// an answer that can only add evidence of receipt: a late success turns the
// unknown row into written and is answered again; a late error, or the child
// exiting, leaves it unknown.
func awaitLateLiveFollowUpAnswer(publish func(relayFollowUpRow), ledger *relayFollowUpLedger, tracker *liveFollowUpTracker, kind, rpcID, attemptID, followUpID, sessionID string, answer <-chan liveFollowUpAnswer, deadline time.Time) {
	defer tracker.forget(rpcID)
	wait := time.Until(deadline)
	if wait <= 0 {
		return
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case a := <-answer:
		if a.Exited || classifyLiveFollowUpAnswerFor(kind, a).State != followUpRowWritten {
			return
		}
		processedIn, mspTurnID := liveFollowUpProcessedIn(kind, a), ""
		if isMSPDriverKind(kind) {
			// Muse's answer does not say where the steer runs: only seeing
			// it run does.
			pl, ok := tracker.awaitMSPPlacement(rpcID, deadline, false)
			if !ok || pl.exited {
				return
			}
			processedIn, mspTurnID = pl.processedIn, pl.turnID
		}
		if row, ok := ledger.LateWritten(attemptID, followUpID, sessionID, processedIn, mspTurnID); ok {
			fmt.Printf("%s[follow-up] attempt %s answered after the timeout: written%s\n", colorCyan, attemptID, colorReset)
			publish(row)
		}
	case <-timer.C:
	}
}

// errFollowUpRefusedAtStdin aborts a live write whose fence failed at the
// stdin boundary; nothing was written, and the ledger already holds the fence.
var errFollowUpRefusedAtStdin = errors.New("follow-up attempt refused at the stdin boundary")

// followUpTurnExpired reports whether a queued follow-up turn (`fu_…`) must be
// refused before it starts: its expiry (bounded by the signed ts) has passed.
//
// `followUpExpiresAt` rides OUTSIDE the signature, so a missing or stripped
// value must not lift the deadline — a `fu_…` SEND is admitted for the whole
// attempt window plus the skew margin (commandMaxAgeSec), which outlives the
// broker's own expiry, so an unfenced delivery could run a message the broker
// has already expired and replaced. When the field is absent the deadline
// therefore comes from the SIGNED ts plus the attempt window, the same bound
// fenceReason applies. Only a command with no timestamp at all (the
// backwards-compatible case isCommandStaleAfter also admits) has no deadline
// to apply; a `fu_…` turn id is only ever minted by a follow-up-aware broker,
// which always signs a ts.
func followUpTurnExpired(cmd commandMsg, turnID string, now time.Time) bool {
	if !strings.HasPrefix(turnID, relayFollowUpTurnPrefix) {
		return false
	}
	if cmd.FollowUpExpiresAt <= 0 && cmd.Ts <= 0 {
		return false
	}
	return followUpAttemptCheck{Now: now, ExpiresAtMs: cmd.FollowUpExpiresAt, SignedTsMs: cmd.Ts, LiveKind: true,
		SessionRunning: true, ConversationOK: true}.fenceReason() == followUpReasonExpired
}

// followUpTurnAcceptRefusal is the part of followUpTurnRefusal decided AGAIN
// at the acceptance boundary, or "" to accept. A manager can wait on a
// session lock between the claim and acceptance, so both of these can land in
// between: the attempt's expiry passes (the broker may already have queued a
// replacement), or the session is fenced off this computer — /online records a
// fenced id BEFORE it ends the session asynchronously, so a dispatch can
// otherwise win the session lock and write into a CLI that has already moved
// (Codex P2 on #219).
//
// Only checks that take NO session-manager lock belong here, because the
// manager calls the acceptor while holding its own: the expiry is pure, and
// isSessionFenced takes only the fenced-id set's own leaf lock.
func followUpTurnAcceptRefusal(cmd commandMsg, turnID string, now time.Time) string {
	if !strings.HasPrefix(turnID, relayFollowUpTurnPrefix) {
		return ""
	}
	if followUpTurnExpired(cmd, turnID, now) {
		return followUpReasonExpired
	}
	if isSessionFenced(cmd.SessionID) {
		return followUpReasonSessionNotRunning
	}
	return ""
}

// followUpTurnRefusal is why a queued follow-up turn (`fu_…`) that is neither
// accepted nor in flight must not start, or "" to run it: its expiry passed
// (followUpTurnExpired), its session was fenced off this computer (moved or
// max-parked), whose CLI must take nothing more but its END, or the session
// is gone from this device altogether. It takes session-manager locks, so
// runFencedRelayTurn reads it before the claim, never under the inbox lock.
func followUpTurnRefusal(cmd commandMsg, turnID string, now time.Time) string {
	if !strings.HasPrefix(turnID, relayFollowUpTurnPrefix) {
		return ""
	}
	if followUpTurnExpired(cmd, turnID, now) {
		return followUpReasonExpired
	}
	if isSessionFenced(cmd.SessionID) || followUpTurnTargetGone(cmd) {
		return followUpReasonSessionNotRunning
	}
	return ""
}

// followUpTurnTargetGone reports that this device DEFINITELY no longer holds
// the session a queued follow-up turn names — it ended normally rather than
// being fenced. Dispatching it anyway would fail inside the kind's SEND, which
// publishes a kind-specific error frame without ever invoking the acceptance
// callback, so the broker would get neither an acceptance nor an
// outcome-bearing `relay_turn_ack` and could not settle or requeue the
// person's message until its own deadline. Refusing here answers
// notWritten/sessionNotRunning instead, and the broker requeues at once.
//
// A session the manager still retains after its child exited (status "ended":
// waitForExit flips it before artifact collection and the terminal frame, and
// a generic session can linger as a tombstone) is gone too, because every
// kind's SEND refuses an ended session before invoking the callback.
//
// It only ever reports a session the owning manager is live and certain about.
// An unrecognised command type, an uninitialised manager, or a session the
// manager still holds in any other state (including one that is merely
// starting or idle) reads as present, so a session that can still accept the
// turn is never raced.
func followUpTurnTargetGone(cmd commandMsg) bool {
	if cmd.SessionID == "" {
		return false
	}
	switch {
	case isClaudeNativeCommand(cmd.Type):
		return globalClaudeNativeManager != nil && managedSessionGone(globalClaudeNativeManager.Get(cmd.SessionID))
	case isCodexAppServerCommand(cmd.Type):
		return globalCodexAppServerManager != nil && managedSessionGone(globalCodexAppServerManager.Get(cmd.SessionID))
	case isGrokACPCommand(cmd.Type):
		return globalGrokACPManager != nil && managedSessionGone(globalGrokACPManager.Get(cmd.SessionID))
	case acpDriverManagerForCommand(cmd.Type) != nil:
		return managedSessionGone(acpDriverManagerForCommand(cmd.Type).Get(cmd.SessionID))
	case isAntigravityNativeCommand(cmd.Type):
		return globalAntigravityNativeManager != nil && managedSessionGone(globalAntigravityNativeManager.Get(cmd.SessionID))
	case isOpenCodeNativeCommand(cmd.Type):
		return globalOpenCodeNativeManager != nil && managedSessionGone(globalOpenCodeNativeManager.Get(cmd.SessionID))
	case isMuseCodeNativeCommand(cmd.Type):
		return globalMuseCodeNativeManager != nil && managedSessionGone(globalMuseCodeNativeManager.Get(cmd.SessionID))
	case cmd.Type == "session_input":
		return globalSessionManager != nil && cliSessionGone(globalSessionManager.GetSession(cmd.SessionID))
	default:
		return false
	}
}

// managedSessionGone reports that a kind manager's Get found no session, or a
// retained one whose child has exited.
func managedSessionGone[T any, S interface {
	*T
	Status() string
}](session S) bool {
	return session == nil || session.Status() == "ended"
}

// cliSessionGone is managedSessionGone for a generic managed session, whose
// status is guarded by its own mutex.
func cliSessionGone(session *CLISession) bool {
	if session == nil {
		return true
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.Status == "ended"
}

// isFollowUpProtocolCommand reports whether a command belongs to the follow-up
// protocol: a live attempt, a reconciliation query, or a queued follow-up turn
// (`relayturn_fu_…`). These carry the 120 s attempt window rather than the
// generic 60 s command-staleness window.
func isFollowUpProtocolCommand(cmd commandMsg) bool {
	if cmd.Type == relayFollowUpCommandType || cmd.Type == relayFollowUpQueryCommandType {
		return true
	}
	turnID, ok := relayTurnIDFromEnvelope(cmd.ID)
	return ok && strings.HasPrefix(turnID, relayFollowUpTurnPrefix)
}

// refusedFollowUpTurnAck answers a refused queued follow-up turn (expired, or
// its session fenced): it never ran.
func refusedFollowUpTurnAck(cmd commandMsg, turnID, agentID, reason string) resultMsg {
	frame := relayTurnAckFrame(relayTurnRow{
		SessionID:   cmd.SessionID,
		TurnID:      turnID,
		EnvelopeID:  cmd.ID,
		WorkspaceID: cmd.WorkspaceID,
		AgentID:     agentID,
		UID:         cmd.UID,
	})
	frame.FollowUpOutcome = followUpOutcomeNotWritten
	frame.FollowUpReason = reason
	return frame
}
