// File: command_ledger.go
// -----------------------------------------------------------------------------
// One signed command acts at most once on this computer.
//
// A valid signature says terminal-service wrote a command. It does not say this
// is the first time the command arrived: Pub/Sub delivers at least once, and a
// command whose answer could not be published comes again. This ledger is what
// makes the second arrival recognisable, across a restart too.
//
//   - A command is claimed before anything about it takes effect, under a name
//     derived from the exact bytes its signature covers. The bare id is not
//     enough: terminal-service legitimately sends one id again with a new
//     timestamp (a queue drained after an update), and that is a new command.
//   - The claim is on disk before the command acts (start). If it cannot be
//     written, the command is refused, because nothing could recognise it later.
//   - The answer is on disk before it is published (store), so an answer that
//     could not be delivered is sent again and the command is not run again. It
//     is erased as soon as it is out.
//   - A command whose process died part way is answered as interrupted. Nobody
//     can say whether it took effect, so it is never repeated.
//
// A row stays for as long as its command could still be admitted, and then some
// (commandLedgerRetention, commandLedgerRow.Until): by the time it is gone, the
// command is too old to run.
//
// A relay turn and a live follow-up keep their own ledgers, whose protocol
// needs a repeated delivery answered rather than dropped (relay_turn_inbox.go,
// relay_follow_up_ledger.go). A ping starts nothing.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/pubsub/v2"
)

const (
	commandLedgerDirName = "command-ledger"
	commandLedgerVersion = 1

	// commandLedgerRetention is how long a command is remembered. It has to
	// outlast every admission window. The longest is the one for demand commands,
	// which reaches as far ahead of this computer's clock as behind it
	// (demandCommandMaxAge): one dated that far ahead can be admitted for twice
	// that long.
	commandLedgerRetention = 2*demandCommandMaxAge + time.Hour

	// commandLedgerCrowded is the number of rows above which a sweep also drops
	// rows younger than the retention, oldest first, but never one whose command
	// could still be admitted (commandLedgerRow.Until). Only authenticated
	// commands get a row, so only a very busy computer gets here.
	commandLedgerCrowded      = 20000
	commandLedgerMinRetention = time.Hour

	commandLedgerSweepInterval = 10 * time.Minute

	// commandLedgerLockWait bounds the wait for the lock an overlapping agent
	// process may hold for the length of one small write.
	commandLedgerLockWait = 5 * time.Second

	commandLedgerRowSuffix   = ".json"
	commandLedgerOwnerSuffix = ".owner"
	commandLedgerLockName    = "ledger.lock"
)

// demandCommandMaxAge is how old a demand command may be. Those are exempt
// from the ordinary freshness check (isInternalDemandCommand) because their
// answer has to reach the cloud even from a computer whose clock is out, which
// left them without any limit at all. Nothing legitimate is this old: the topic
// keeps a command for ten minutes.
const demandCommandMaxAge = 23 * time.Hour

// Row states on disk. A command with no row has not acted.
const (
	// commandRowStarted: about to act, or acting, or acted without being able to
	// say so.
	commandRowStarted = "started"
	// commandRowFinished: settled. Result is present while the answer still has
	// to be published.
	commandRowFinished = "finished"
)

type commandLedgerRow struct {
	Version   int    `json:"version"`
	ID        string `json:"id"`
	Ts        int64  `json:"ts"`
	Boot      string `json:"boot"`
	State     string `json:"state"`
	UpdatedAt int64  `json:"updatedAt"`
	// Until is when the command is too old to be admitted (commandAdmittedUntil).
	// Zero, as in a row that cannot be read, says nothing about that.
	Until int64 `json:"until,omitempty"`
	// Result is an answer that has not been published. Redacted like every
	// result (redactSensitiveData), readable by this user only, and removed once
	// it is out.
	Result *resultMsg `json:"result,omitempty"`
}

// commandLedgerRowOf is cmd's row in one state.
func commandLedgerRowOf(cmd commandMsg, state string) commandLedgerRow {
	return commandLedgerRow{ID: cmd.ID, Ts: cmd.Ts, Until: commandAdmittedUntil(cmd).UnixMilli(), State: state}
}

// in is the row in another state, with the answer that is owed there.
func (r commandLedgerRow) in(state string, owed *resultMsg) commandLedgerRow {
	r.State, r.Result = state, owed
	return r
}

type commandLedger struct {
	dir  func() string
	boot string
	now  func() time.Time
	// crowded is commandLedgerCrowded; a test takes fewer.
	crowded int
	// writeRow persists one row; durable asks for it to survive a power loss. A
	// seam, so a test can fail the disk.
	writeRow func(path string, data []byte, durable bool) error

	mu sync.Mutex
	// running holds the claims this process has taken and not settled.
	running map[string]*commandClaim
	// unrecorded remembers commands that ran although their row could not be
	// written (commandRunsUnrecorded), for as long as this process lives.
	unrecorded map[string]time.Time
	owner      *os.File
	lastSweep  time.Time
}

func newCommandLedger(dir func() string) *commandLedger {
	return &commandLedger{
		dir:        dir,
		boot:       agentBootID,
		now:        time.Now,
		crowded:    commandLedgerCrowded,
		writeRow:   writeCommandLedgerRow,
		running:    make(map[string]*commandClaim),
		unrecorded: make(map[string]time.Time),
	}
}

var globalCommandLedger = newCommandLedger(func() string {
	return filepath.Join(GetConfigDir(), commandLedgerDirName)
})

// commandLedgerKey names a command by the SHA-256 of what its signature
// covers. Fields outside the signature never take part: otherwise editing one
// would make a replay look like a command never seen before.
func commandLedgerKey(cmd commandMsg) (string, error) {
	canonical, err := signatureCanonical(cmd)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

/* --------------------------------------------------------------------------
   Seen before?
   -------------------------------------------------------------------------- */

// commandSeen is what the ledger knows about a command that arrived.
type commandSeen int

const (
	// commandUnseen: never claimed, or handed back before it acted.
	commandUnseen commandSeen = iota
	// commandRunning: another delivery of it is being handled right now.
	commandRunning
	// commandSettled: it was handled and its answer is out.
	commandSettled
	// commandUnpublished: it was handled; the stored answer never got out.
	commandUnpublished
	// commandInterrupted: the process that started it is gone, or gave up part
	// way. Whether it took effect is unknown.
	commandInterrupted
)

// lookup reports whether cmd has been handled, and the stored answer when one
// is still owed. It takes no claim.
func (l *commandLedger) lookup(cmd commandMsg) (commandSeen, *resultMsg) {
	key, err := commandLedgerKey(cmd)
	if err != nil {
		return commandUnseen, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.seenLocked(key)
}

func (l *commandLedger) seenLocked(key string) (commandSeen, *resultMsg) {
	if l.running[key] != nil {
		return commandRunning, nil
	}
	if _, ok := l.unrecorded[key]; ok {
		return commandSettled, nil
	}
	row, ok := l.readRow(key)
	if !ok {
		return commandUnseen, nil
	}
	switch {
	case row.State == commandRowFinished && row.Result != nil:
		return commandUnpublished, row.Result
	case row.State == commandRowFinished:
		return commandSettled, nil
	case row.Boot != l.boot && l.ownerAlive(row.Boot):
		// An overlapping agent process (an update handing over) has it.
		return commandRunning, nil
	}
	return commandInterrupted, nil
}

// readRow reads one row. A row that exists and cannot be read is reported as
// started by nobody: the file's presence is the fact that matters, and the safe
// reading of a damaged one is that its command may have run.
func (l *commandLedger) readRow(key string) (commandLedgerRow, bool) {
	raw, err := os.ReadFile(l.rowPath(key))
	if errors.Is(err, os.ErrNotExist) {
		return commandLedgerRow{}, false
	}
	var row commandLedgerRow
	if err != nil || json.Unmarshal(raw, &row) != nil ||
		(row.State != commandRowStarted && row.State != commandRowFinished) {
		return commandLedgerRow{State: commandRowStarted}, true
	}
	return row, true
}

func (l *commandLedger) rowPath(key string) string {
	return filepath.Join(l.dir(), key+commandLedgerRowSuffix)
}

/* --------------------------------------------------------------------------
   Claiming
   -------------------------------------------------------------------------- */

// commandClaim is this process's exclusive right to act on one command.
type commandClaim struct {
	ledger *commandLedger
	key    string
	row    commandLedgerRow
	// state is "" until the command is about to act, then the row's state.
	state string
	// closed: settled or handed back; every later call is a no-op.
	closed bool
}

// claim takes cmd for this delivery. nil with a reason other than
// commandUnseen means another delivery got there first.
func (l *commandLedger) claim(cmd commandMsg) (*commandClaim, commandSeen, *resultMsg, error) {
	key, err := commandLedgerKey(cmd)
	if err != nil {
		return nil, commandUnseen, nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if seen, res := l.seenLocked(key); seen != commandUnseen {
		return nil, seen, res, nil
	}
	c := &commandClaim{ledger: l, key: key, row: commandLedgerRowOf(cmd, "")}
	l.running[key] = c
	return c, commandUnseen, nil, nil
}

// errCommandClaimLost: an overlapping agent process started the command
// between this one's claim and its start.
var errCommandClaimLost = errors.New("another agent process already started this command")

// start records on disk that the command is about to act. Nothing it does may
// happen before this returns nil.
func (c *commandClaim) start() error {
	if c == nil {
		return nil
	}
	l := c.ledger
	l.mu.Lock()
	defer l.mu.Unlock()
	if c.closed || c.state != "" {
		return nil
	}
	release, err := l.lockDirLocked()
	if err != nil {
		return err
	}
	defer release()
	if _, exists := l.readRow(c.key); exists {
		return errCommandClaimLost
	}
	if err := l.writeLocked(c.key, c.row.in(commandRowStarted, nil), true); err != nil {
		return err
	}
	c.state = commandRowStarted
	l.sweepLocked()
	return nil
}

// runUnrecorded lets a command act without a row (commandRunsUnrecorded). It
// is still recognised while this process lives.
func (c *commandClaim) runUnrecorded() {
	if c == nil {
		return
	}
	c.ledger.mu.Lock()
	defer c.ledger.mu.Unlock()
	c.ledger.unrecorded[c.key] = c.ledger.now()
}

// store keeps the command's answer until it is published.
func (c *commandClaim) store(res resultMsg) error {
	if c == nil {
		return nil
	}
	l := c.ledger
	l.mu.Lock()
	defer l.mu.Unlock()
	if c.closed {
		return nil
	}
	if err := l.writeLocked(c.key, c.row.in(commandRowFinished, &res), true); err != nil {
		return err
	}
	c.state = commandRowFinished
	return nil
}

// settle closes the claim for good: the command is answered, or needs no
// answer. A stored answer is erased.
func (c *commandClaim) settle() {
	if c == nil {
		return
	}
	l := c.ledger
	l.mu.Lock()
	defer l.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	delete(l.running, c.key)
	if err := l.writeLocked(c.key, c.row.in(commandRowFinished, nil), false); err != nil {
		// Remembered in memory instead, so a repeat is still recognised here.
		l.unrecorded[c.key] = l.now()
		fmt.Printf("%s[ledger] Could not record command %s as done: %v%s\n", colorYellow, c.row.ID, err, colorReset)
	}
}

// handBack ends this delivery without an answer, for a message that will be
// delivered again. A command that has not acted is forgotten, so the next
// delivery runs it. One that has started, or whose answer is owed, keeps its
// row, and the next delivery is answered from it.
func (c *commandClaim) handBack() {
	if c == nil {
		return
	}
	l := c.ledger
	l.mu.Lock()
	defer l.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	delete(l.running, c.key)
}

// claimedDelivery settles a command's claim together with its message, so a
// handler that acks or hands back a message does the right thing with the claim
// without knowing there is one.
type claimedDelivery struct {
	commandDelivery
	claim *commandClaim
}

func (d *claimedDelivery) Ack() {
	d.claim.settle()
	d.commandDelivery.Ack()
}

func (d *claimedDelivery) Nack() {
	d.claim.handBack()
	d.commandDelivery.Nack()
}

/* --------------------------------------------------------------------------
   Files
   -------------------------------------------------------------------------- */

func (l *commandLedger) writeLocked(key string, row commandLedgerRow, durable bool) error {
	if err := l.ownLocked(); err != nil {
		return err
	}
	row.Version = commandLedgerVersion
	row.Boot = l.boot
	row.UpdatedAt = l.now().UnixMilli()
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	return l.writeRow(l.rowPath(key), raw, durable)
}

// writeCommandLedgerRow replaces one row atomically.
func writeCommandLedgerRow(path string, data []byte, durable bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".row-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, err = tmp.Write(data)
	if err == nil && durable {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = atomicReplaceConfigFile(name, path)
	}
	if err != nil {
		_ = os.Remove(name)
		return err
	}
	if durable {
		// The new name has to reach the disk too. Not every system can sync a
		// folder; Windows cannot, and its rename above waited for the disk.
		if d, err := os.Open(dir); err == nil {
			_ = d.Sync()
			_ = d.Close()
		}
	}
	return nil
}

// ownLocked takes this process's liveness lock: a file named after this boot,
// held open and locked until the process exits. Another agent process reads a
// started row's boot and tries that lock to learn whether its owner still runs.
func (l *commandLedger) ownLocked() error {
	if l.owner != nil {
		return nil
	}
	dir := l.dir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, l.boot+commandLedgerOwnerSuffix), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if ok, err := tryLockFileExclusive(f); !ok {
		_ = f.Close()
		return fmt.Errorf("cannot lock the command ledger for this process: %v", err)
	}
	l.owner = f
	return nil
}

// ownerAlive reports whether the agent process that wrote a row still runs.
func (l *commandLedger) ownerAlive(boot string) bool {
	if boot == "" || strings.ContainsAny(boot, `/\`) {
		return false
	}
	f, err := os.OpenFile(filepath.Join(l.dir(), boot+commandLedgerOwnerSuffix), os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	free, err := tryLockFileExclusive(f)
	if free {
		_ = unlockFile(f)
		return false
	}
	return err == nil
}

// lockDirLocked takes the lock two overlapping agent processes share around
// "is there a row, and if not, write one".
func (l *commandLedger) lockDirLocked() (func(), error) {
	dir := l.dir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, commandLedgerLockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(commandLedgerLockWait)
	for {
		ok, err := tryLockFileExclusive(f)
		if ok {
			return func() {
				_ = unlockFile(f)
				_ = f.Close()
			}, nil
		}
		if err != nil || time.Now().After(deadline) {
			_ = f.Close()
			if err == nil {
				err = errors.New("timed out")
			}
			return nil, fmt.Errorf("cannot lock the command ledger: %w", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// sweepLocked drops what can no longer matter: rows past their retention, the
// liveness files of processes that are gone, and temporary files a crash left.
func (l *commandLedger) sweepLocked() {
	now := l.now()
	if !l.lastSweep.IsZero() && now.Sub(l.lastSweep) < commandLedgerSweepInterval {
		return
	}
	l.lastSweep = now
	for key, at := range l.unrecorded {
		if now.Sub(at) > commandLedgerRetention {
			delete(l.unrecorded, key)
		}
	}
	entries, err := os.ReadDir(l.dir())
	if err != nil {
		return
	}
	type aged struct {
		key string
		at  time.Time
	}
	var kept []aged
	for _, e := range entries {
		name := e.Name()
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		age := now.Sub(info.ModTime())
		path := filepath.Join(l.dir(), name)
		switch {
		case strings.HasSuffix(name, commandLedgerRowSuffix):
			key := strings.TrimSuffix(name, commandLedgerRowSuffix)
			if l.running[key] != nil {
				continue
			}
			if age > commandLedgerRetention {
				_ = os.Remove(path)
			} else {
				kept = append(kept, aged{key, info.ModTime()})
			}
		case strings.HasSuffix(name, commandLedgerOwnerSuffix):
			boot := strings.TrimSuffix(name, commandLedgerOwnerSuffix)
			if boot != l.boot && age > commandLedgerMinRetention && !l.ownerAlive(boot) {
				_ = os.Remove(path)
			}
		case strings.HasSuffix(name, ".tmp"):
			if age > commandLedgerMinRetention {
				_ = os.Remove(path)
			}
		}
	}
	if len(kept) <= l.crowded {
		return
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].at.Before(kept[j].at) })
	for _, r := range kept[:len(kept)-l.crowded] {
		if now.Sub(r.at) <= commandLedgerMinRetention {
			return
		}
		if row, _ := l.readRow(r.key); row.Until == 0 || now.UnixMilli() <= row.Until {
			continue
		}
		_ = os.Remove(l.rowPath(r.key))
	}
}

/* --------------------------------------------------------------------------
   Which commands the ledger covers
   -------------------------------------------------------------------------- */

// commandHasOwnLedger reports the commands whose own durable protocol answers
// a repeated delivery: a relay turn's SEND, which the broker publishes again
// with the same signature until it sees the ack, and the follow-up protocol.
func commandHasOwnLedger(cmd commandMsg) bool {
	if isFollowUpProtocolCommand(cmd) {
		return true
	}
	_, relay := relayTurnIDFromEnvelope(cmd.ID)
	return relay && cmd.SessionID != ""
}

// commandRunsUnrecorded reports the commands that act even when the ledger
// cannot be written. A repeat of one is still recognised for as long as this
// process lives; what is lost is recognising it after a restart. That is
// acceptable for two kinds only:
//
//   - the worktree commands that read or free disk space. A full disk is the
//     likeliest reason a row cannot be written, and refusing these would keep it
//     full. Each finds nothing left to do the second time;
//   - traffic that starts nothing (isDrainPassThrough): a message to a session
//     running here, its interrupt, its end, a browser stop. The sessions end
//     with this process, and a person must be able to stop one on a full disk.
func commandRunsUnrecorded(cmd commandMsg) bool {
	switch cmd.Command {
	case worktreeListCommand, worktreeRemoveCommand, worktreeEvictDepsCommand, worktreeSnapshotDeleteCommand:
		return true
	}
	return isDrainPassThrough(cmd)
}

// demandCommandOutOfDate is the freshness check for a demand command, which
// the ordinary one exempts. Both directions, like isCommandStaleAfter: a frame
// dated far ahead would outlive its row.
func demandCommandOutOfDate(cmd commandMsg, now time.Time) bool {
	return now.Sub(time.UnixMilli(cmd.Ts)).Abs() > demandCommandMaxAge
}

// commandAdmittedUntil is the last moment at which the two freshness checks let
// cmd in. Like them it counts from the command's own timestamp, so it holds for
// one that is dated ahead of this computer's clock, and when that clock is set.
func commandAdmittedUntil(cmd commandMsg) time.Time {
	window := time.Duration(commandMaxAgeSec(cmd)) * time.Second
	if isInternalDemandCommand(cmd.Command) {
		window = demandCommandMaxAge
	}
	return time.UnixMilli(cmd.Ts).Add(window)
}

/* --------------------------------------------------------------------------
   Answering a repeat
   -------------------------------------------------------------------------- */

// interruptedCommandErrorCode marks the answer to a command that was started
// and never finished.
const interruptedCommandErrorCode = "COMMAND_INTERRUPTED"

// interruptedCommandResult answers a command whose outcome nobody can know.
func interruptedCommandResult(cmd commandMsg, agentID string) resultMsg {
	res := resultMsg{
		ID:          cmd.ID,
		WorkspaceID: cmd.WorkspaceID,
		UID:         cmd.UID,
		AgentID:     agentID,
		Output: "The AI Expedite app on this computer stopped while it was handling this command, " +
			"so the command may or may not have taken effect. It was not run again.",
		Status:    "error",
		Ts:        time.Now().UnixMilli(),
		Version:   Version,
		BootID:    agentBootID,
		ErrorCode: interruptedCommandErrorCode,
	}
	if cmd.Type != "" && cmd.SessionID != "" {
		res.Type = rejectionResultType(cmd.Type)
		res.SessionID = cmd.SessionID
	}
	if isSessionSettingsCommand(cmd.Type) {
		res.EffortChange = rejectedEffortChange(cmd)
	}
	return res
}

// answerRepeatedCommand settles a delivery of a command the ledger already
// knows. It never runs anything.
func (l *commandLedger) answerRepeatedCommand(ctx context.Context, topic *pubsub.Publisher, m commandDelivery, cmd commandMsg, agentID string, seen commandSeen, stored *resultMsg) {
	var res resultMsg
	switch seen {
	case commandUnpublished:
		fmt.Printf("%s[ledger] Command %s already ran: sending its stored answer, not running it again%s\n", colorYellow, cmd.ID, colorReset)
		res = *stored
	case commandInterrupted:
		fmt.Printf("%s[ledger] Command %s was interrupted: answering that, not running it again%s\n", colorYellow, cmd.ID, colorReset)
		res = interruptedCommandResult(cmd, agentID)
	default:
		fmt.Printf("%s[ledger] Dropped a repeated delivery of command %s%s\n", colorYellow, cmd.ID, colorReset)
		m.Ack()
		return
	}
	release, allowed := beginTrackedRejectionPublish()
	if !allowed {
		m.Nack()
		return
	}
	defer release()
	if err := publishMsg(ctx, topic, res); err != nil {
		m.Nack()
		return
	}
	l.markAnswered(cmd)
	m.Ack()
}

// markAnswered records that a repeated command's answer is out.
func (l *commandLedger) markAnswered(cmd commandMsg) {
	key, err := commandLedgerKey(cmd)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.writeLocked(key, commandLedgerRowOf(cmd, commandRowFinished), false); err != nil {
		l.unrecorded[key] = l.now()
	}
}

// publishOwedAnswers sends every stored answer no delivery is going to ask
// for: the message behind it was already settled, or its deadline passed while
// the command ran.
func (l *commandLedger) publishOwedAnswers(ctx context.Context, topic *pubsub.Publisher) {
	l.mu.Lock()
	entries, err := os.ReadDir(l.dir())
	l.mu.Unlock()
	if err != nil {
		return
	}
	for _, e := range entries {
		key, isRow := strings.CutSuffix(e.Name(), commandLedgerRowSuffix)
		if !isRow || ctx.Err() != nil {
			continue
		}
		l.mu.Lock()
		if l.running[key] != nil {
			l.mu.Unlock()
			continue
		}
		row, ok := l.readRow(key)
		if !ok || row.Result == nil || (row.Boot != l.boot && l.ownerAlive(row.Boot)) {
			l.mu.Unlock()
			continue
		}
		// Claimed while it is out, so a redelivery does not send it as well.
		c := &commandClaim{ledger: l, key: key, row: row, state: commandRowFinished}
		l.running[key] = c
		l.mu.Unlock()

		if err := publishMsg(ctx, topic, *row.Result); err != nil {
			c.handBack()
			return
		}
		fmt.Printf("[ledger] Sent the stored answer of command %s\n", row.ID)
		c.settle()
	}
}

// commandLedgerFlushInterval is how often stored answers are looked for while
// connected.
const commandLedgerFlushInterval = 5 * time.Minute

// keepPublishingOwedAnswers runs publishOwedAnswers now and then for the life
// of one connection.
func (l *commandLedger) keepPublishingOwedAnswers(ctx context.Context, topic *pubsub.Publisher) {
	ticker := time.NewTicker(commandLedgerFlushInterval)
	defer ticker.Stop()
	for {
		l.publishOwedAnswers(ctx, topic)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
