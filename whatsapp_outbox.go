// whatsapp_outbox.go — the encrypted, durable queue between whatsmeow and the
// cloud.
//
// Every normalized record (whatsapp_normalize.go) is appended here BEFORE it is
// uploaded, under a monotonic per-link sequence that is also the record's
// `deviceSeq`. The uploader sends contiguous ranges (≤ 200 records, ≤ the batch
// byte budget) through POST /device/:agentId/whatsapp/sync and deletes rows only
// up to the `ackedSeq` the cloud answers — so a crash, a restart or an outage
// of any length resends exactly what was not durably written, and the cloud's
// idempotent ingest collapses any resend.
//
// Rows are AES-256-GCM sealed under the link's key from the OS credential store
// (whatsapp_keystore.go); the AAD binds each row to its link and sequence, so a
// row copied between links or reordered fails to open. The same file holds the
// link's identity table (whatsapp_identity.go) and its names table
// (whatsapp_names_store.go), indexed by HMAC and sealed under the same key.
// The `media` table (whatsapp_media.go) holds each photo's or video's
// download descriptor, its media key included, sealed under the same key with
// the AAD bound to the link and the message's document id; it is written in
// the same transaction as the message's record.
// The database file therefore holds only ciphertext —
// message text and phone numbers never sit on disk in the clear outside
// whatsmeow's own store.
//
// The one exception is the send ledger (`sends`, whatsapp_send.go): which
// proposals this computer acted on, with WhatsApp's message id and the
// outcome. It holds ids and outcomes only — no text, no chat, no number — and
// is deliberately NOT sealed: a lost key discards the sealed rows, and losing
// the ledger with them would let a proposal already sent be sent again. It
// lives exactly as long as the outbox: across a session's end and a re-link,
// gone with the link's directory.
//
// Caps (WHATSAPP_INGEST_LIMITS OUTBOX_MAX_RECORDS / OUTBOX_MAX_BYTES): past
// them a HISTORY append is refused with errWhatsAppOutboxFull — the supervisor
// then pauses consuming history-sync chunks rather than dropping messages —
// while LIVE records are always accepted.
package main

import (
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// Caps are vars so tests can reach them without 50 000 rows.
var (
	whatsAppOutboxMaxRecords int64 = 50000
	whatsAppOutboxMaxBytes   int64 = 200 * 1024 * 1024
)

const (
	whatsAppBatchMaxRecords    = 200
	whatsAppBatchMaxBodyBytes  = 512 * 1024
	whatsAppBatchRecordsBudget = 480 * 1024 // leaves room for the envelope
)

var errWhatsAppOutboxFull = errors.New("whatsapp outbox is full")

// whatsAppMaxSeq is the largest sequence the cloud can hold: whatsapp-service
// keeps `lastAckedSeq` as a JavaScript number.
const whatsAppMaxSeq int64 = 1<<53 - 1

// errWhatsAppRebaseOutOfRange refuses a Rebase that would number a row past
// whatsAppMaxSeq.
var errWhatsAppRebaseOutOfRange = errors.New("whatsapp outbox rebase passes the largest sequence")

// errWhatsAppOutboxClosed answers a write after Close.
var errWhatsAppOutboxClosed = errors.New("whatsapp outbox is closed")

// whatsAppWritesInFlight counts the outbox writes (Append, Rebase, a send
// ledger write) inside their transaction right now, on every outbox: a
// link's, or one a pause or a retire has already taken off its runner.
// Shutdown's last step waits for it to reach zero (waitWhatsAppWritesAtExit).
var whatsAppWritesInFlight atomic.Int64

// errWhatsAppOutboxChunkTooLarge is the refusal of a history chunk the EMPTY
// queue cannot take: the chunk alone passes a cap, so no drain will ever
// admit it whole. It wraps errWhatsAppOutboxFull. Append decides it under
// the outbox lock, so an ack racing the refusal cannot make a refusal at the
// cap read as this one.
var errWhatsAppOutboxChunkTooLarge = fmt.Errorf("%w: the chunk alone passes the caps", errWhatsAppOutboxFull)

// whatsAppOutbox is one link's queue, and its identity table
// (whatsapp_identity.go). Both belong to the LINK, not to a generation: a
// re-link keeps them (whatsapp_supervisor.go, linkStart).
type whatsAppOutbox struct {
	mu     sync.Mutex
	db     *sql.DB
	linkID string
	aead   cipher.AEAD
	// cached depth, so a cap check is not a COUNT(*) per message
	count int64
	bytes int64
	next  int64
	// idxKey indexes the identity table; identities caches it (index hex →
	// identity JID).
	idxKey     []byte
	identities map[string]string
	// pendingIdentities are staged identities not yet committed (index hex →
	// identity); see stageIdentities.
	pendingIdentities map[string]string
	// namesKey indexes the names table and keys its name digests; names and
	// namesMeta cache the table and its meta keys (whatsapp_names_store.go).
	namesKey  []byte
	names     map[string]whatsAppNameRow
	namesMeta map[string]string
	// closed: Close ran (under mu, so it waited for any write in flight).
	closed bool
	// writing is set while an Append or a Rebase holds mu (beginWrite), and
	// read without it (WriteInFlight).
	writing atomic.Bool
}

// whatsAppOutboxBatch is a contiguous range ready to upload.
type whatsAppOutboxBatch struct {
	SeqFrom int64
	SeqTo   int64
	Records []json.RawMessage
}

// openWhatsAppOutbox opens (creating) dir/outbox.db with the link's key. An
// outbox or identity table whose key is gone cannot be read, so its rows are
// discarded and a fresh key is minted — reported by discarded=true so the
// caller can log it. The sequence (`next`) survives that discard: the cloud's
// replay watermark does too.
func openWhatsAppOutbox(dir, linkID string) (ob *whatsAppOutbox, discarded bool, err error) {
	path := filepath.Join(dir, whatsAppOutboxDBName)
	// synchronous(FULL): a commit is on disk before Append, Ack or an
	// identity write returns. Under NORMAL an OS crash or power loss can roll
	// back the last commits, and with them `next` and identities the cloud
	// has already acted on: records re-numbered at or below its replay
	// watermark are acked without being written, and a person could be
	// written under a second identity.
	// fullfsync: on macOS fsync() does not flush the drive's cache, so FULL
	// alone is not durable there; with this SQLite uses F_FULLFSYNC for every
	// sync, checkpoints included (other platforms ignore it). On macOS every
	// commit therefore waits for the drive's cache flush, and live messages
	// are one commit each, so catching up after sleep is bounded by the
	// drive's flush rate. That is deliberate: durability first.
	// journal_size_limit: the WAL grows to hold a large transaction (a Rebase,
	// a history chunk at the caps) and by default keeps that size once
	// checkpointed; this truncates it back to 64 MiB when it resets.
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)&_pragma=fullfsync(1)&_pragma=journal_size_limit(67108864)")
	if err != nil {
		return nil, false, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS outbox (
		seq INTEGER PRIMARY KEY,
		history INTEGER NOT NULL,
		size INTEGER NOT NULL,
		nonce BLOB NOT NULL,
		payload BLOB NOT NULL)`); err != nil {
		db.Close()
		return nil, false, err
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT NOT NULL)`); err != nil {
		db.Close()
		return nil, false, err
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS identity (
		k BLOB PRIMARY KEY,
		nonce BLOB NOT NULL,
		payload BLOB NOT NULL)`); err != nil {
		db.Close()
		return nil, false, err
	}
	// The names table (whatsapp_names_store.go): sealed like identity.
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS names (
		k BLOB PRIMARY KEY,
		nonce BLOB NOT NULL,
		payload BLOB NOT NULL)`); err != nil {
		db.Close()
		return nil, false, err
	}
	// The send ledger: ids and outcomes, in the clear (see the top of this
	// file).
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS sends (
		proposal_id TEXT PRIMARY KEY,
		state TEXT,
		wa_message_id TEXT,
		sent_at INTEGER,
		error_code TEXT,
		updated_at INTEGER)`); err != nil {
		db.Close()
		return nil, false, err
	}
	// The media queue (whatsapp_media.go). sealed is NULL once the
	// descriptor is gone (a settled outcome, a revoke): the row stays as a
	// tombstone so a later copy of the message does not queue it again.
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS media (
		msg_id TEXT PRIMARY KEY,
		seq INTEGER,
		priority INTEGER,
		state TEXT,
		attempt INTEGER,
		next_at INTEGER,
		sealed BLOB)`); err != nil {
		db.Close()
		return nil, false, err
	}
	// The worker's pick (MediaCandidates) reads queued rows by priority and
	// sequence; tombstones accumulate, so it must not scan them.
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS media_queue ON media (state, priority, seq)`); err != nil {
		db.Close()
		return nil, false, err
	}
	ob = &whatsAppOutbox{db: db, linkID: linkID}
	if err := ob.loadCounters(); err != nil {
		db.Close()
		return nil, false, err
	}
	identityRows, err := countWhatsAppIdentityRows(db)
	if err != nil {
		db.Close()
		return nil, false, err
	}
	nameRows, err := countWhatsAppNameRows(db)
	if err != nil {
		db.Close()
		return nil, false, err
	}

	mediaRows, err := countWhatsAppMediaDescriptors(db)
	if err != nil {
		db.Close()
		return nil, false, err
	}

	key, keyErr := loadOrCreateWhatsAppOutboxKey(linkID, ob.count == 0 && identityRows == 0 && nameRows == 0 && mediaRows == 0)
	if errors.Is(keyErr, errWhatsAppKeyNotFound) {
		// Rows exist but their key is gone: unreadable by construction. The
		// send ledger is not sealed, and is kept: forgetting it would let a
		// proposal already sent go out again.
		for _, stmt := range []string{`DELETE FROM outbox`, `DELETE FROM identity`, `DELETE FROM names`, `DELETE FROM media`,
			`DELETE FROM meta WHERE k LIKE 'names\_%' ESCAPE '\'`} {
			if _, err := db.Exec(stmt); err != nil {
				db.Close()
				return nil, false, err
			}
		}
		discarded = true
		ob.count, ob.bytes = 0, 0
		key, keyErr = loadOrCreateWhatsAppOutboxKey(linkID, true)
	}
	if keyErr != nil {
		db.Close()
		return nil, false, keyErr
	}
	ob.aead, err = newWhatsAppGCM(key)
	ob.idxKey = deriveWhatsAppIdentityIndexKey(key)
	ob.namesKey = deriveWhatsAppNamesIndexKey(key)
	clear(key)
	if err != nil {
		db.Close()
		return nil, false, err
	}
	if err := ob.loadIdentities(); err != nil {
		db.Close()
		return nil, false, err
	}
	if err := ob.loadNames(); err != nil {
		db.Close()
		return nil, false, err
	}
	return ob, discarded, nil
}

// EnsureNextAbove makes every sequence handed out from now on greater than
// acked, the cloud's replay watermark for this link (`lastAckedSeq`, which a
// re-link never resets). The cloud acks a batch at or below that watermark as
// a replay WITHOUT writing it, so a sequence restarted below it would lose
// every record up to it — which is exactly what an outbox lost with its
// directory (an earlier build, a key that vanished with its rows) would do.
func (ob *whatsAppOutbox) EnsureNextAbove(acked int64) error {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return errWhatsAppOutboxClosed
	}
	if acked < ob.next {
		return nil
	}
	next := acked + 1
	if _, err := ob.db.Exec(`INSERT INTO meta (k, v) VALUES ('next', ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`,
		strconv.FormatInt(next, 10)); err != nil {
		return err
	}
	ob.next = next
	return nil
}

// Rebase renumbers the queued rows above `above`, the cloud's replay
// watermark, when the outbox still holds rows at or below it, and reports how
// many rows moved.
//
// The cloud acks a batch at or below its watermark as a replay WITHOUT
// writing it. An ack past the batch's own end therefore says the cloud holds
// sequences this batch never reached. Usually they are an earlier numbering
// of this outbox: outbox.db was rolled back or restored from a backup where
// linkStart's EnsureNextAbove could not see it, and deleting the batch on
// that ack would lose every record in it. Rarely, two uploaders overlapped on
// one link and the other one sent these rows first; the re-send is then
// idempotent. (A batch whose 2xx was lost, or whose local Ack failed, is not
// this: the uploader retries it as exactly the same range, so it comes back
// as an exact replay.)
//
// Rebase moves every queued row up by the same amount - order kept, the
// oldest landing just above the watermark - and raises `next` past them, in
// one transaction. Each row is re-sealed under its new sequence (the AAD
// binds it), with its payload's deviceSeq rewritten to match.
func (ob *whatsAppOutbox) Rebase(above int64) (int64, error) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return 0, errWhatsAppOutboxClosed
	}
	defer ob.beginWrite()()
	var minSeq, maxSeq sql.NullInt64
	if err := ob.db.QueryRow(`SELECT MIN(seq), MAX(seq) FROM outbox`).Scan(&minSeq, &maxSeq); err != nil {
		return 0, err
	}
	if !minSeq.Valid || minSeq.Int64 > above {
		return 0, nil
	}
	if above >= whatsAppMaxSeq {
		return 0, errWhatsAppRebaseOutOfRange
	}
	// `next` is past every queued row (loadCounters), so it moves by the
	// same amount and stays past them.
	shift := above + 1 - minSeq.Int64
	next := ob.next + shift
	if next > whatsAppMaxSeq {
		return 0, errWhatsAppRebaseOutOfRange
	}
	tx, err := ob.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	type sealedRow struct {
		seq            int64
		nonce, payload []byte
	}
	var moved int64
	// Highest first, so a row's new sequence is never one a row not yet
	// moved still holds; a page at a time, so a full outbox is never in
	// memory at once.
	cursor := maxSeq.Int64
	for {
		rows, err := tx.Query(`SELECT seq, nonce, payload FROM outbox WHERE seq <= ? ORDER BY seq DESC LIMIT ?`,
			cursor, whatsAppBatchMaxRecords)
		if err != nil {
			return 0, err
		}
		var page []sealedRow
		for rows.Next() {
			var row sealedRow
			if err := rows.Scan(&row.seq, &row.nonce, &row.payload); err != nil {
				rows.Close()
				return 0, err
			}
			page = append(page, row)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, err
		}
		if len(page) == 0 {
			break
		}
		for _, row := range page {
			opened, err := ob.aead.Open(nil, row.nonce, row.payload, ob.aad(row.seq))
			if err != nil {
				return 0, fmt.Errorf("outbox row %d does not open: %w", row.seq, err)
			}
			seq := row.seq + shift
			plain, err := withWhatsAppDeviceSeq(opened, seq)
			clear(opened)
			if err != nil {
				return 0, fmt.Errorf("outbox row %d: %w", row.seq, err)
			}
			nonce := make([]byte, ob.aead.NonceSize())
			if _, err := rand.Read(nonce); err != nil {
				return 0, err
			}
			sealed := ob.aead.Seal(nil, nonce, plain, ob.aad(seq))
			clear(plain)
			if _, err := tx.Exec(`UPDATE outbox SET seq = ?, size = ?, nonce = ?, payload = ? WHERE seq = ?`,
				seq, len(sealed), nonce, sealed, row.seq); err != nil {
				return 0, err
			}
			moved++
		}
		cursor = page[len(page)-1].seq - 1
	}
	// A queued message's media row names it by sequence: it moves with it.
	if _, err := tx.Exec(`UPDATE media SET seq = seq + ? WHERE seq >= ?`, shift, minSeq.Int64); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`INSERT INTO meta (k, v) VALUES ('next', ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`,
		strconv.FormatInt(next, 10)); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	ob.next = next
	return moved, ob.loadCountersLocked()
}

// withWhatsAppDeviceSeq rewrites a record's deviceSeq and keeps every other
// field as it was stored.
func withWhatsAppDeviceSeq(plain []byte, seq int64) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(plain, &fields); err != nil {
		return nil, err
	}
	fields["deviceSeq"] = json.RawMessage(strconv.FormatInt(seq, 10))
	return json.Marshal(fields)
}

func (ob *whatsAppOutbox) loadCounters() error {
	row := ob.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(size), 0), COALESCE(MAX(seq), 0) FROM outbox`)
	var maxSeq int64
	if err := row.Scan(&ob.count, &ob.bytes, &maxSeq); err != nil {
		return err
	}
	// `next` survives acks that emptied the table, so a sequence is never reused.
	var stored string
	err := ob.db.QueryRow(`SELECT v FROM meta WHERE k = 'next'`).Scan(&stored)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		ob.next = maxSeq + 1
	case err != nil:
		return err
	default:
		n, perr := strconv.ParseInt(stored, 10, 64)
		if perr != nil {
			return perr
		}
		ob.next = max(n, maxSeq+1)
	}
	return nil
}

func (ob *whatsAppOutbox) aad(seq int64) []byte {
	return []byte(ob.linkID + ":" + strconv.FormatInt(seq, 10))
}

// Append assigns each record the next sequence (its deviceSeq), seals it and
// stores the lot in one transaction. A history append is refused whole with
// errWhatsAppOutboxFull when the queued rows PLUS this chunk would pass the
// caps — admitting a chunk on its starting depth alone could overshoot them
// by the whole chunk. The staged rows roll back, so a refused chunk leaves
// the queue exactly as it was and the caller retries it later; a chunk the
// empty queue refuses is errWhatsAppOutboxChunkTooLarge instead, which no
// wait can cure. Live appends always land.
func (ob *whatsAppOutbox) Append(records []whatsAppRecord, history bool) error {
	if len(records) == 0 {
		return nil
	}
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return errWhatsAppOutboxClosed
	}
	defer ob.beginWrite()()
	return ob.appendLocked(records, history, nil)
}

// appendLocked is Append's transaction. with, when set, runs first in the same
// transaction, and its error rolls the whole of it back: the records land
// together with what it writes, or neither does (RecordSendOutcome). The
// caller holds mu and a write (beginWrite), on an outbox not closed.
func (ob *whatsAppOutbox) appendLocked(records []whatsAppRecord, history bool, with func(*sql.Tx) error) error {
	tx, err := ob.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if with != nil {
		if err := with(tx); err != nil {
			return err
		}
	}
	seq := ob.next
	var addedBytes int64
	for i := range records {
		records[i].DeviceSeq = seq
		plain, err := json.Marshal(records[i])
		if err != nil {
			return err
		}
		nonce := make([]byte, ob.aead.NonceSize())
		if _, err := rand.Read(nonce); err != nil {
			return err
		}
		sealed := ob.aead.Seal(nil, nonce, plain, ob.aad(seq))
		clear(plain)
		if _, err := tx.Exec(`INSERT INTO outbox (seq, history, size, nonce, payload) VALUES (?, ?, ?, ?, ?)`,
			seq, boolToInt(history), len(sealed), nonce, sealed); err != nil {
			return err
		}
		if err := ob.writeMediaForRecordTx(tx, &records[i]); err != nil {
			return err
		}
		addedBytes += int64(len(sealed))
		seq++
	}
	if history && (ob.count+int64(len(records)) > whatsAppOutboxMaxRecords || ob.bytes+addedBytes > whatsAppOutboxMaxBytes) {
		if ob.count == 0 {
			return errWhatsAppOutboxChunkTooLarge
		}
		return errWhatsAppOutboxFull
	}
	if _, err := tx.Exec(`INSERT INTO meta (k, v) VALUES ('next', ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`,
		strconv.FormatInt(seq, 10)); err != nil {
		return err
	}
	// Staged identities commit with the records that use them
	// (stageIdentities). Inside a savepoint: if the identity table refuses,
	// only that part rolls back and stays staged for the next Append - the
	// records themselves must never be lost to it.
	wroteIdentities := false
	if len(ob.pendingIdentities) > 0 {
		if _, err := tx.Exec(`SAVEPOINT identities`); err == nil {
			if ob.writePendingIdentitiesLocked(tx) == nil {
				_, err = tx.Exec(`RELEASE identities`)
				wroteIdentities = err == nil
			}
			if !wroteIdentities {
				if _, err := tx.Exec(`ROLLBACK TO identities`); err != nil {
					return err
				}
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if wroteIdentities {
		clear(ob.pendingIdentities)
	}
	ob.next = seq
	ob.count += int64(len(records))
	ob.bytes += addedBytes
	return nil
}

// Next returns the oldest contiguous range that fits one batch, or a nil
// batch when the outbox is empty.
func (ob *whatsAppOutbox) Next() (*whatsAppOutboxBatch, error) {
	return ob.NextUpTo(whatsAppBatchMaxRecords)
}

// NextUpTo is Next with at most maxRecords records (never more than one
// batch allows): the uploader narrows a refused batch down with it.
func (ob *whatsAppOutbox) NextUpTo(maxRecords int) (*whatsAppOutboxBatch, error) {
	if maxRecords <= 0 || maxRecords > whatsAppBatchMaxRecords {
		maxRecords = whatsAppBatchMaxRecords
	}
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return nil, errWhatsAppOutboxClosed
	}
	rows, err := ob.db.Query(`SELECT seq, nonce, payload FROM outbox ORDER BY seq LIMIT ?`, maxRecords)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch *whatsAppOutboxBatch
	budget := whatsAppBatchRecordsBudget
	for rows.Next() {
		var seq int64
		var nonce, payload []byte
		if err := rows.Scan(&seq, &nonce, &payload); err != nil {
			return nil, err
		}
		plain, err := ob.aead.Open(nil, nonce, payload, ob.aad(seq))
		if err != nil {
			return nil, fmt.Errorf("outbox row %d does not open: %w", seq, err)
		}
		if batch != nil && (seq != batch.SeqTo+1 || len(plain) > budget) {
			break // keep ranges contiguous and inside the byte budget
		}
		if batch == nil {
			batch = &whatsAppOutboxBatch{SeqFrom: seq}
		}
		batch.SeqTo = seq
		batch.Records = append(batch.Records, plain)
		budget -= len(plain)
	}
	return batch, rows.Err()
}

// Ack deletes every row up to and including seq.
func (ob *whatsAppOutbox) Ack(seq int64) error {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return errWhatsAppOutboxClosed
	}
	if _, err := ob.db.Exec(`DELETE FROM outbox WHERE seq <= ?`, seq); err != nil {
		return err
	}
	return ob.loadCountersLocked()
}

func (ob *whatsAppOutbox) loadCountersLocked() error {
	row := ob.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(size), 0) FROM outbox`)
	return row.Scan(&ob.count, &ob.bytes)
}

// Depth is the number of not-yet-acked records (diagnostics.outboxDepth).
func (ob *whatsAppOutbox) Depth() int64 {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	return ob.count
}

// beginWrite marks a write in flight, on this outbox and across every outbox
// (whatsAppWritesInFlight), and returns what ends it. Caller holds mu.
func (ob *whatsAppOutbox) beginWrite() (end func()) {
	ob.writing.Store(true)
	whatsAppWritesInFlight.Add(1)
	return func() {
		whatsAppWritesInFlight.Add(-1)
		ob.writing.Store(false)
	}
}

// WriteInFlight reports whether an Append or a Rebase is inside its
// transaction right now. It never waits for one, unlike every call that
// takes mu.
func (ob *whatsAppOutbox) WriteInFlight() bool {
	return ob.writing.Load()
}

// HasRoomForHistory reports whether a history append would be accepted.
func (ob *whatsAppOutbox) HasRoomForHistory() bool {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	return ob.count < whatsAppOutboxMaxRecords && ob.bytes < whatsAppOutboxMaxBytes
}

// Close waits for a write in flight (every write holds mu for its whole
// transaction) and refuses later ones. A re-link opens the same file under a
// new handle right after the old session's stores close: an Append still
// committing on the old handle would otherwise land after the new handle read
// `next`, and the two would hand out the same sequences.
func (ob *whatsAppOutbox) Close() error {
	if ob == nil || ob.db == nil {
		return nil
	}
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return nil
	}
	ob.closed = true
	// Best effort: identities staged since the last Append (a history chunk's
	// learned aliases, say) must not die with this handle.
	if len(ob.pendingIdentities) > 0 {
		if tx, err := ob.db.Begin(); err == nil {
			if ob.writePendingIdentitiesLocked(tx) == nil && tx.Commit() == nil {
				clear(ob.pendingIdentities)
			} else {
				_ = tx.Rollback()
			}
		}
	}
	return ob.db.Close()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

/* --------------------------------------------------------------------------
   The send ledger (whatsapp_send.go)
   -------------------------------------------------------------------------- */

// whatsAppSendRecord is one proposal's row in the send ledger.
type whatsAppSendRecord struct {
	State       string // whatsAppSendAttempting / Sent / Failed / Unknown
	WaMessageID string // chosen before the send
	SentAt      int64  // sent: WhatsApp's timestamp, Unix ms
	ErrorCode   string // failed: why
	UpdatedAt   int64  // Unix ms
}

// GetSend reads a proposal's row; found is false when the ledger has none.
func (ob *whatsAppOutbox) GetSend(proposalID string) (rec whatsAppSendRecord, found bool, err error) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return rec, false, errWhatsAppOutboxClosed
	}
	var state, waMessageID, errorCode sql.NullString
	var sentAt, updatedAt sql.NullInt64
	err = ob.db.QueryRow(`SELECT state, wa_message_id, sent_at, error_code, updated_at FROM sends WHERE proposal_id = ?`, proposalID).
		Scan(&state, &waMessageID, &sentAt, &errorCode, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, false, nil
	}
	if err != nil {
		return rec, false, err
	}
	return whatsAppSendRecord{State: state.String, WaMessageID: waMessageID.String, SentAt: sentAt.Int64,
		ErrorCode: errorCode.String, UpdatedAt: updatedAt.Int64}, true, nil
}

// PutSendAttempting claims a proposal before its send: a row `attempting`
// under the message id the send will use, on disk (synchronous FULL) before
// this returns. A proposal that already has a row is left as it is, and put
// is false: what that row records is the answer.
func (ob *whatsAppOutbox) PutSendAttempting(proposalID, waMessageID string) (put bool, err error) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return false, errWhatsAppOutboxClosed
	}
	defer ob.beginWrite()()
	res, err := ob.db.Exec(`INSERT INTO sends (proposal_id, state, wa_message_id, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(proposal_id) DO NOTHING`, proposalID, whatsAppSendAttempting, waMessageID, time.Now().UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// errWhatsAppSendNotAttempting refuses an outcome for a proposal whose row is
// not `attempting`: an outcome, once recorded, is final.
var errWhatsAppSendNotAttempting = errors.New("whatsapp send ledger: the proposal has no attempt to settle")

// RecordSendOutcome settles a claimed send as sent (with WhatsApp's time),
// failed (with its code) or unknown. Only an `attempting` row moves.
//
// queue, the sent message's own records (whatsapp_send.go, step 4), is
// appended as live records in the same transaction: the outcome and the
// message land together or not at all. Committed one after the other, a stop
// between the two would leave a `sent` row whose message never reached the
// outbox, and nothing would queue it again: a repeat of the command reports
// the row and sends nothing, and WhatsApp echoes none of this client's own
// sends.
func (ob *whatsAppOutbox) RecordSendOutcome(proposalID, state string, sentAt int64, errorCode string, queue []whatsAppRecord) error {
	return ob.RecordSendOutcomeNamed(proposalID, state, sentAt, errorCode, queue, nil)
}

// RecordSendOutcomeNamed is RecordSendOutcome with the name rows that go with
// the queued conversation record (whatsapp_names_store.go), in the same
// transaction.
func (ob *whatsAppOutbox) RecordSendOutcomeNamed(proposalID, state string, sentAt int64, errorCode string, queue []whatsAppRecord, nameRows []whatsAppNameRow) error {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return errWhatsAppOutboxClosed
	}
	defer ob.beginWrite()()
	var sent, code any // NULL unless set
	if sentAt > 0 {
		sent = sentAt
	}
	if errorCode != "" {
		code = errorCode
	}
	settle := func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE sends SET state = ?, sent_at = ?, error_code = ?, updated_at = ? WHERE proposal_id = ? AND state = ?`,
			state, sent, code, time.Now().UnixMilli(), proposalID, whatsAppSendAttempting)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return errWhatsAppSendNotAttempting
		}
		return nil
	}
	if len(queue) > 0 {
		sealed, err := ob.sealNameRows(nameRows)
		if err != nil {
			return err
		}
		if err := ob.appendLocked(queue, false, func(tx *sql.Tx) error {
			if err := settle(tx); err != nil {
				return err
			}
			return writeWhatsAppNamesTx(tx, sealed, nil)
		}); err != nil {
			return err
		}
		ob.cacheNamesLocked(sealed, nil)
		return nil
	}
	tx, err := ob.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := settle(tx); err != nil {
		return err
	}
	return tx.Commit()
}
