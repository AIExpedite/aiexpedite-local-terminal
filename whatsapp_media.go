// whatsapp_media.go — brings a link's photos and videos into Cloud Storage.
//
// Normalization (whatsapp_normalize.go) decides each photo's or video's
// `fetch` from the proto and, for auto and onDemand, hands the outbox a
// download descriptor (direct path, media key, hashes) that the outbox seals
// into the link's `media` table in the same transaction as the message's
// record. This worker then, per row:
//
//  1. waits until the cloud holds the message: a row is picked only once its
//     message's sequence is acked (the outbox no longer queues it);
//  2. downloads and decrypts the bytes with whatsmeow, IN MEMORY ONLY (never
//     a file), and checks their length and SHA-256;
//  3. asks whatsapp-service for a signed create-only upload URL (`kind:
//     mediaGrant`) and PUTs the bytes with exactly the granted headers;
//  4. appends an `op: media` record with the outcome to the outbox, which
//     carries it to the cloud like any other record (crash-safe resends).
//
// Order: a person's request (__whatsapp_media_fetch__) first, then live
// media oldest first, then history newest first; at most
// waMediaConcurrentDownloads at once. Without a request, a link uploads at
// most waMediaDailyBytesPerLink per UTC day (meta media_budget_day /
// media_budget_bytes); a request is exempt.
//
// A CDN 403 / 404 / 410 (an expired or deleted direct path) asks the phone
// once to re-upload (a media retry receipt,
// answered by events.MediaRetry with a new direct path); without one the
// outcome is unavailable. Network errors and 5xx answers are retried
// waMediaNetRetries times with backoff, then the outcome is failed.
//
// The descriptor is deleted (its row kept as a tombstone, without it) after
// stored, unavailable, tooLarge and unsupported, after a grant refused as
// revoked / notMedia, and on a revoke; it is kept after failed, after a grant
// refused as staleAttempt (the newer attempt's command still needs it) and
// while an onDemand row waits for a request. The media key never leaves
// this computer. Logs carry the link id and counts only, never a JID, a path
// or a file name.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// Wire vocabulary — pinned against shared-constants by
// whatsapp_contract_test.go.
const (
	waOpMedia                 = "media"
	waSyncKindMediaGrant      = "mediaGrant"
	whatsAppMediaFetchCommand = "__whatsapp_media_fetch__"

	// WHATSAPP_MEDIA_OUTCOMES
	waMediaOutcomeStored      = "stored"
	waMediaOutcomeTooLarge    = "tooLarge"
	waMediaOutcomeUnsupported = "unsupported"
	waMediaOutcomeUnavailable = "unavailable"
	waMediaOutcomeFailed      = "failed"

	// WHATSAPP_MEDIA_STATES (the cloud's; the device never writes them)
	waMediaStatePending     = "pending"
	waMediaStateNotFetched  = "notFetched"
	waMediaStateTooLarge    = "tooLarge"
	waMediaStateUnsupported = "unsupported"
	waMediaStateStored      = "stored"
	waMediaStateUnavailable = "unavailable"
	waMediaStateFailed      = "failed"

	// WHATSAPP_MEDIA_GRANT_REFUSAL_REASONS
	waMediaRefusalUnsupportedType = "unsupportedType"
	waMediaRefusalTooLarge        = "tooLarge"
	waMediaRefusalRevoked         = "revoked"
	waMediaRefusalStaleAttempt    = "staleAttempt"
	waMediaRefusalNotMedia        = "notMedia"

	// WHATSAPP_ERROR_CODES
	waErrMediaMessageUnknown  = "WHATSAPP_MEDIA_MESSAGE_UNKNOWN"
	waErrMediaNotEligible     = "WHATSAPP_MEDIA_NOT_ELIGIBLE"
	waErrMediaDisabled        = "WHATSAPP_MEDIA_DISABLED"
	waErrMediaDownloadFailed  = "WHATSAPP_MEDIA_DOWNLOAD_FAILED"
	waErrMediaUploadFailed    = "WHATSAPP_MEDIA_UPLOAD_FAILED"
	waErrMediaIntegrityFailed = "WHATSAPP_MEDIA_INTEGRITY_FAILED"
	waErrMediaGone            = "WHATSAPP_MEDIA_GONE"

	// WHATSAPP_MEDIA_LIMITS
	waMediaDailyBytesPerLink   int64 = 2 * 1024 * 1024 * 1024
	waMediaConcurrentDownloads       = 2
	waMediaMaxAttempt                = 10000
)

// The media table's local row states (never sent anywhere).
const (
	whatsAppMediaRowQueued   = "queued"   // the worker brings it in
	whatsAppMediaRowOnDemand = "onDemand" // waits for a person's request
	whatsAppMediaRowFailed   = "failed"   // descriptor kept; waits for a request
	whatsAppMediaRowDone     = "done"     // tombstone: no descriptor
)

// Priorities: lower runs first.
const (
	whatsAppMediaPriorityRequested = 0
	whatsAppMediaPriorityLive      = 1
	whatsAppMediaPriorityHistory   = 2
)

// meta keys of the daily budget.
const (
	whatsAppMediaMetaBudgetDay   = "media_budget_day"
	whatsAppMediaMetaBudgetBytes = "media_budget_bytes"
)

// whatsAppMediaMemoryBytes bounds the bytes the downloads in flight may hold:
// the sum of their whatsAppMediaBoundBytes stays at or under one video at its
// cap plus one photo at its cap. A download holds its encrypted body and its
// decrypted copy at once, so the worker's peak is about twice this (160 MiB)
// rather than two capped videos' 256 MiB. A photo always fits beside any one
// video, so skipping a row that does not fit never starves it: it starts once
// the other video ends.
const whatsAppMediaMemoryBytes = waMediaVideoMaxBytes + waMediaImageMaxBytes

// whatsAppMediaBoundBytes is the most one download may bring in: its
// declared length, never above its type's cap (the cap when none is declared).
func whatsAppMediaBoundBytes(d *whatsAppMediaDescriptor) int64 {
	n := whatsAppMediaMaxBytes(d.Type)
	if d.FileLength > 0 && d.FileLength < n {
		n = d.FileLength
	}
	return int64(n)
}

// Network retries before the outcome is failed.
const waMediaNetRetries = 3

// Timings. Vars so tests run them fast.
var (
	whatsAppMediaRetryBackoffMin = 2 * time.Second
	whatsAppMediaRetryBackoffMax = 1 * time.Minute
	whatsAppMediaReuploadTimeout = 60 * time.Second
	// whatsAppMediaDownloadTimeout bounds one DownloadMedia call (whatsmeow's
	// own retries included), so a CDN that stalls on headers or the body
	// frees its worker slot and reaches the retry / failure handling instead
	// of holding the slot until the runner stops. Generous: a 64 MiB video
	// on a slow line.
	whatsAppMediaDownloadTimeout   = 10 * time.Minute
	whatsAppMediaDisabledPause     = time.Hour
	whatsAppMediaRateLimitPause    = time.Minute
	whatsAppMediaIdlePoll          = time.Minute
	whatsAppMediaNotConnectedDefer = time.Minute
	whatsAppMediaStoreErrorPause   = time.Minute
	whatsAppMediaUnknownBackoffMin = time.Minute
	whatsAppMediaUnknownBackoffMax = 6 * time.Hour
	// A grant expiring within this is asked for again before its PUT.
	whatsAppMediaGrantExpiryMargin = time.Minute
	// A message the cloud still does not know after this many grants (it was
	// refused at ingest, say) is given up: its descriptor is dropped.
	whatsAppMediaUnknownMaxTries = 12
)

// whatsAppMediaIDPattern is shared-constants MEDIA_ID_SEGMENT, a message's
// document id as the fetch command carries it.
var whatsAppMediaIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)

// whatsAppMessageDocID is the cloud's message document id
// (shared-constants / whatsapp-service messageId):
// base64url(sha256(linkId|chatJid|senderJid|waMessageId)), no padding.
func whatsAppMessageDocID(linkID, chatJid, senderJid, waMessageID string) string {
	sum := sha256.Sum256([]byte(linkID + "|" + chatJid + "|" + senderJid + "|" + waMessageID))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func whatsAppUTCDay(t time.Time) string { return t.UTC().Format("2006-01-02") }

/* --------------------------------------------------------------------------
   Seams: the WhatsApp client and the network
   -------------------------------------------------------------------------- */

// whatsAppMediaClient is what the worker needs from WhatsApp. The whatsmeow
// adapter implements it (whatsapp_client.go); tests fake it.
type whatsAppMediaClient interface {
	// DownloadMedia downloads and decrypts one photo or video into memory.
	DownloadMedia(ctx context.Context, d *whatsAppMediaDescriptor) ([]byte, error)
	// RequestMediaReupload asks the phone to upload the media again (a media
	// retry receipt); the answer arrives as *events.MediaRetry.
	RequestMediaReupload(ctx context.Context, d *whatsAppMediaDescriptor) error
	// DecryptMediaRetry reads that answer: the new direct path, or an error
	// when the phone could not re-upload.
	DecryptMediaRetry(evt *events.MediaRetry, mediaKey []byte) (string, error)
}

// whatsAppMediaTransport is the network the worker needs. The HTTP transport
// implements it (whatsapp_sync_client.go); tests fake it.
type whatsAppMediaTransport interface {
	RequestMediaGrant(ctx context.Context, req whatsAppMediaGrantRequest) whatsAppMediaGrantResult
	// PutMedia PUTs body to url with exactly headers; the HTTP status, or an
	// error when no answer came.
	PutMedia(ctx context.Context, url string, headers map[string]string, body []byte) (int, error)
}

// whatsAppMediaGrantRequest is the `kind: mediaGrant` body.
type whatsAppMediaGrantRequest struct {
	V           int    `json:"v"`
	LinkID      string `json:"linkId"`
	Generation  int64  `json:"generation"`
	Kind        string `json:"kind"`
	ChatJid     string `json:"chatJid"`
	SenderJid   string `json:"senderJid"`
	WaMessageID string `json:"waMessageId"`
	Attempt     int    `json:"attempt"`
	Mimetype    string `json:"mimetype"`
	Bytes       int64  `json:"bytes"`
}

// whatsAppMediaGrantResult is a grant's answer: 200 { ok, url, objectName,
// headers, expiresAt }, or a refusal { code, message, reason? }.
type whatsAppMediaGrantResult struct {
	Status     int // 0 = transport error
	OK         bool
	URL        string
	ObjectName string
	Headers    map[string]string
	ExpiresAt  whatsAppMediaExpiresAt
	Code       string
	Reason     string
	RetryAfter time.Duration
}

// whatsAppMediaExpiresAt is a grant's expiresAt as Unix milliseconds.
// whatsapp-service sends a number; an ISO-8601 string is read too. Anything
// else reads as 0 (unknown), which never refuses a grant.
type whatsAppMediaExpiresAt int64

func (e *whatsAppMediaExpiresAt) UnmarshalJSON(raw []byte) error {
	*e = 0
	var n json.Number
	if err := json.Unmarshal(raw, &n); err == nil {
		if ms, err := n.Int64(); err == nil {
			*e = whatsAppMediaExpiresAt(ms)
		} else if f, err := n.Float64(); err == nil {
			*e = whatsAppMediaExpiresAt(int64(f))
		}
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			*e = whatsAppMediaExpiresAt(t.UnixMilli())
		}
	}
	return nil
}

// expiring: the grant's URL is past, or within whatsAppMediaGrantExpiryMargin
// of, its expiresAt. An unknown expiresAt (0) never is.
func (res whatsAppMediaGrantResult) expiring(now time.Time) bool {
	return res.ExpiresAt > 0 && now.Add(whatsAppMediaGrantExpiryMargin).UnixMilli() >= int64(res.ExpiresAt)
}

// whatsAppMediaGrantAction is what the worker does with a grant's answer.
type whatsAppMediaGrantAction int

const (
	whatsAppGrantUpload      whatsAppMediaGrantAction = iota // PUT the bytes
	whatsAppGrantRetry                                       // network / 5xx: retry with backoff
	whatsAppGrantUnknown                                     // 404: the cloud does not hold the message yet
	whatsAppGrantUnsupported                                 // outcome unsupported
	whatsAppGrantTooLarge                                    // outcome tooLarge
	whatsAppGrantDrop                                        // drop the descriptor, report nothing
	whatsAppGrantStale                                       // a newer attempt is coming: keep, wait for its command
	whatsAppGrantDisabled                                    // pause the whole queue
	whatsAppGrantFenced                                      // the generation is fenced
	whatsAppGrantRateLimited                                 // 429: wait Retry-After
	whatsAppGrantAuthPaused                                  // 401 / 403: wait, as the uploader does
)

// classifyWhatsAppMediaGrant maps a grant's answer to the worker's action.
// A refusal reason this build does not know reads as revoked: drop, report
// nothing.
func classifyWhatsAppMediaGrant(res whatsAppMediaGrantResult) whatsAppMediaGrantAction {
	switch {
	case res.Status/100 == 2:
		if res.URL == "" {
			return whatsAppGrantRetry
		}
		return whatsAppGrantUpload
	case res.Status == 404 && res.Code == waErrMediaMessageUnknown:
		return whatsAppGrantUnknown
	case res.Status == 409 && res.Code == waErrMediaNotEligible:
		switch res.Reason {
		case waMediaRefusalUnsupportedType:
			return whatsAppGrantUnsupported
		case waMediaRefusalTooLarge:
			return whatsAppGrantTooLarge
		case waMediaRefusalStaleAttempt:
			return whatsAppGrantStale
		}
		return whatsAppGrantDrop
	case res.Status == 409 && res.Code == waErrMediaDisabled:
		return whatsAppGrantDisabled
	case res.Status == 409:
		return whatsAppGrantFenced // WHATSAPP_LINK_FENCED, as every other kind
	case res.Status == 429:
		return whatsAppGrantRateLimited
	case res.Status == 401 || res.Status == 403:
		return whatsAppGrantAuthPaused
	}
	return whatsAppGrantRetry
}

/* --------------------------------------------------------------------------
   The media table (outbox.db)
   -------------------------------------------------------------------------- */

// whatsAppMediaJob is one row picked for work, its descriptor opened.
type whatsAppMediaJob struct {
	MsgID    string
	Seq      int64
	Priority int
	Attempt  int
	Desc     *whatsAppMediaDescriptor
}

// errWhatsAppMediaRowGone: the row lost its descriptor (a revoke) while a job
// worked on it.
var errWhatsAppMediaRowGone = errors.New("whatsapp media row has no descriptor")

// ensureWhatsAppMediaSchema creates the media table and its indexes, and adds
// the columns a database written by an earlier build of this feature lacks.
//
// sealed is NULL once the descriptor is gone (a settled outcome, a revoke):
// the row stays as a tombstone so a later copy of the message does not queue
// it again. wa_ts (the message's timestamp, Unix seconds) and bytes (its
// whatsAppMediaBoundBytes: the declared length, or the type's cap when none is
// declared) sit in the clear beside priority, state and seq so the pick orders
// and filters in SQL and opens only the rows it chose; the cloud holds the
// timestamp and any declared length already (waTimestamp, media.size). A row added
// before the columns existed reads 0 for both: it sorts last in history and
// passes the budget filter (fill still holds it to the budget).
func ensureWhatsAppMediaSchema(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS media (
		msg_id TEXT PRIMARY KEY,
		seq INTEGER,
		priority INTEGER,
		state TEXT,
		attempt INTEGER,
		next_at INTEGER,
		sealed BLOB,
		wa_ts INTEGER NOT NULL DEFAULT 0,
		bytes INTEGER NOT NULL DEFAULT 0)`); err != nil {
		return err
	}
	cols, err := sqliteTableColumns(context.Background(), db, "media")
	if err != nil {
		return err
	}
	for _, col := range []string{"wa_ts", "bytes"} {
		if cols[col] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE media ADD COLUMN ` + col + ` INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	// The pick (MediaCandidates) walks queued rows in order and stops at its
	// limit; tombstones accumulate, so it must not scan them. media_queue
	// serves requested and live (by sequence), media_history history
	// (newest first, read backwards).
	for _, stmt := range []string{
		`CREATE INDEX IF NOT EXISTS media_queue ON media (state, priority, seq)`,
		`CREATE INDEX IF NOT EXISTS media_history ON media (state, priority, wa_ts, seq)`,
		// MediaNextDue: the earliest backoff still ahead.
		`CREATE INDEX IF NOT EXISTS media_due ON media (state, next_at)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

func countWhatsAppMediaDescriptors(db *sql.DB) (int64, error) {
	var n int64
	err := db.QueryRow(`SELECT COUNT(*) FROM media WHERE sealed IS NOT NULL`).Scan(&n)
	return n, err
}

// mediaAAD binds a sealed descriptor to its link and its message document id.
func (ob *whatsAppOutbox) mediaAAD(msgID string) []byte {
	return []byte(ob.linkID + ":media:" + msgID)
}

// sealMedia seals a descriptor: nonce || ciphertext.
func (ob *whatsAppOutbox) sealMedia(msgID string, d *whatsAppMediaDescriptor) ([]byte, error) {
	plain, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	nonce := make([]byte, ob.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return ob.aead.Seal(nonce, nonce, plain, ob.mediaAAD(msgID)), nil
}

// openMedia opens a sealed descriptor under its own link and message only.
func (ob *whatsAppOutbox) openMedia(msgID string, sealed []byte) (*whatsAppMediaDescriptor, error) {
	n := ob.aead.NonceSize()
	if len(sealed) < n {
		return nil, errors.New("sealed descriptor too short")
	}
	plain, err := ob.aead.Open(nil, sealed[:n], sealed[n:], ob.mediaAAD(msgID))
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	var d whatsAppMediaDescriptor
	if err := json.Unmarshal(plain, &d); err != nil {
		return nil, err
	}
	return &d, nil
}

// writeMediaForRecordTx is appendLocked's hook, inside its transaction: an
// `op: new` photo or video with a descriptor (fetch auto or onDemand) queues
// a row; a revoke takes the target's descriptor off (a tombstone, so a later
// copy of the message does not queue it again).
func (ob *whatsAppOutbox) writeMediaForRecordTx(tx *sql.Tx, rec *whatsAppRecord) error {
	if rec.Kind != waRecordMessage {
		return nil
	}
	switch rec.Op {
	case waOpNew:
		d := rec.MediaDescriptor
		if d == nil || rec.Media == nil {
			return nil
		}
		var state string
		switch rec.Media.Fetch {
		case waMediaFetchAuto:
			state = whatsAppMediaRowQueued
		case waMediaFetchOnDemand:
			state = whatsAppMediaRowOnDemand
		default:
			return nil
		}
		priority := whatsAppMediaPriorityLive
		if rec.Source == waSourceHistory {
			priority = whatsAppMediaPriorityHistory
		}
		msgID := whatsAppMessageDocID(ob.linkID, rec.ChatJid, rec.SenderJid, rec.WaMessageID)
		sealed, err := ob.sealMedia(msgID, d)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO media (msg_id, seq, priority, state, attempt, next_at, sealed, wa_ts, bytes) VALUES (?, ?, ?, ?, 1, 0, ?, ?, ?)
			ON CONFLICT(msg_id) DO NOTHING`, msgID, rec.DeviceSeq, priority, state, sealed, rec.WaTimestamp/1000, whatsAppMediaBoundBytes(d))
		return err
	case waOpRevoke:
		msgID := whatsAppMessageDocID(ob.linkID, rec.ChatJid, rec.SenderJid, rec.WaMessageID)
		_, err := tx.Exec(`INSERT INTO media (msg_id, seq, priority, state, attempt, next_at, sealed) VALUES (?, ?, ?, ?, 1, 0, NULL)
			ON CONFLICT(msg_id) DO UPDATE SET state = excluded.state, sealed = NULL`,
			msgID, rec.DeviceSeq, whatsAppMediaPriorityLive, whatsAppMediaRowDone)
		return err
	}
	return nil
}

// mediaAckedThroughLocked is the highest sequence the cloud holds: every row
// below the oldest one still queued (rows leave the outbox only on an ack),
// or everything handed out when nothing is queued. Unlike the runner's
// lastAckedSeq it survives a restart.
func (ob *whatsAppOutbox) mediaAckedThroughLocked() (int64, error) {
	var minSeq sql.NullInt64
	if err := ob.db.QueryRow(`SELECT MIN(seq) FROM outbox`).Scan(&minSeq); err != nil {
		return 0, err
	}
	if minSeq.Valid {
		return minSeq.Int64 - 1, nil
	}
	return ob.next - 1, nil
}

// whatsAppMediaCandidateLimit bounds the rows one pick reads and opens: a
// few per download slot, so a row skipped for the budget or for memory
// (fill) still leaves others to start.
const whatsAppMediaCandidateLimit = 4 * waMediaConcurrentDownloads

// MediaCandidates is up to limit queued rows the worker may start now, in
// order: requested (by sequence), then live oldest first, then history
// newest first. Only rows whose message the cloud holds and whose backoff
// passed, none in skip (the rows already running); unrequested rows only
// while budgetLeft is positive, and only those no larger than it. The order
// and the filters are SQL over plain columns: only the rows returned are
// opened. A row whose descriptor no longer opens is tombstoned.
func (ob *whatsAppOutbox) MediaCandidates(now time.Time, budgetLeft int64, skip []string, limit int) ([]whatsAppMediaJob, error) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return nil, errWhatsAppOutboxClosed
	}
	acked, err := ob.mediaAckedThroughLocked()
	if err != nil {
		return nil, err
	}
	notIn := ""
	if len(skip) > 0 {
		notIn = ` AND msg_id NOT IN (?` + strings.Repeat(`, ?`, len(skip)-1) + `)`
	}
	type pick struct {
		msgID   string
		seq     int64
		prio    int
		attempt int
		sealed  []byte
	}
	var picked []pick
	for _, q := range []struct {
		priority int
		budgeted bool
		index    string
		order    string
	}{
		{whatsAppMediaPriorityRequested, false, `media_queue`, `seq`},
		{whatsAppMediaPriorityLive, true, `media_queue`, `seq`},
		{whatsAppMediaPriorityHistory, true, `media_history`, `wa_ts DESC, seq DESC`},
	} {
		if len(picked) >= limit || (q.budgeted && budgetLeft <= 0) {
			break
		}
		// INDEXED BY: the planner would otherwise take media_queue for its
		// seq range and sort every queued history row.
		query := `SELECT msg_id, seq, attempt, sealed FROM media INDEXED BY ` + q.index + `
			WHERE state = ? AND priority = ? AND sealed IS NOT NULL AND seq <= ? AND next_at <= ?` + notIn
		args := []any{whatsAppMediaRowQueued, q.priority, acked, now.UnixMilli()}
		for _, id := range skip {
			args = append(args, id)
		}
		if q.budgeted {
			query += ` AND bytes <= ?`
			args = append(args, budgetLeft)
		}
		query += ` ORDER BY ` + q.order + ` LIMIT ?`
		args = append(args, limit-len(picked))
		rows, err := ob.db.Query(query, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			p := pick{prio: q.priority}
			if err := rows.Scan(&p.msgID, &p.seq, &p.attempt, &p.sealed); err != nil {
				rows.Close()
				return nil, err
			}
			picked = append(picked, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	jobs := make([]whatsAppMediaJob, 0, len(picked))
	for _, p := range picked {
		d, err := ob.openMedia(p.msgID, p.sealed)
		if err != nil {
			_, _ = ob.db.Exec(`UPDATE media SET state = ?, sealed = NULL WHERE msg_id = ?`, whatsAppMediaRowDone, p.msgID)
			continue
		}
		jobs = append(jobs, whatsAppMediaJob{MsgID: p.msgID, Seq: p.seq, Priority: p.prio, Attempt: p.attempt, Desc: d})
	}
	return jobs, nil
}

// MediaNextDue is when the earliest queued row's backoff after now ends, or
// zero when none waits on one.
func (ob *whatsAppOutbox) MediaNextDue(now time.Time) (time.Time, error) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return time.Time{}, errWhatsAppOutboxClosed
	}
	var at sql.NullInt64
	if err := ob.db.QueryRow(`SELECT MIN(next_at) FROM media WHERE state = ? AND next_at > ?`,
		whatsAppMediaRowQueued, now.UnixMilli()).Scan(&at); err != nil || !at.Valid {
		return time.Time{}, err
	}
	return time.UnixMilli(at.Int64), nil
}

// MediaBudgetUsed is the bytes uploaded on the link's own initiative on the
// UTC day of now: a stored day other than today reads as 0.
func (ob *whatsAppOutbox) MediaBudgetUsed(now time.Time) (int64, error) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return 0, errWhatsAppOutboxClosed
	}
	return ob.mediaBudgetUsedLocked(ob.db.QueryRow, now)
}

func (ob *whatsAppOutbox) mediaBudgetUsedLocked(query func(string, ...any) *sql.Row, now time.Time) (int64, error) {
	var day, used string
	err := query(`SELECT v FROM meta WHERE k = ?`, whatsAppMediaMetaBudgetDay).Scan(&day)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && day != whatsAppUTCDay(now)) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	err = query(`SELECT v FROM meta WHERE k = ?`, whatsAppMediaMetaBudgetBytes).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(used, 10, 64)
}

// RequestMedia is a person's request (__whatsapp_media_fetch__): the row
// takes the request's attempt (never a lower one) and goes to the front of
// the queue, budget or not. found is false for a message with no descriptor here.
func (ob *whatsAppOutbox) RequestMedia(msgID string, attempt int) (found bool, err error) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return false, errWhatsAppOutboxClosed
	}
	defer ob.beginWrite()()
	// MAX: a late or replayed command never lowers the attempt (whatsapp-service
	// would refuse the lower one as staleAttempt, and the descriptor would go).
	res, err := ob.db.Exec(`UPDATE media SET attempt = MAX(attempt, ?), priority = ?, state = ?, next_at = 0 WHERE msg_id = ? AND sealed IS NOT NULL`,
		attempt, whatsAppMediaPriorityRequested, whatsAppMediaRowQueued, msgID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// DeferMedia moves a row's next try to nextAt, re-sealing its descriptor
// when d is set (a new direct path, a count). A row a newer request moved
// past attempt keeps its own next try.
func (ob *whatsAppOutbox) DeferMedia(msgID string, attempt int, nextAt time.Time, d *whatsAppMediaDescriptor) error {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return errWhatsAppOutboxClosed
	}
	defer ob.beginWrite()()
	var at int64
	if !nextAt.IsZero() {
		at = nextAt.UnixMilli()
	}
	if d == nil {
		_, err := ob.db.Exec(`UPDATE media SET next_at = ? WHERE msg_id = ? AND sealed IS NOT NULL AND attempt <= ?`, at, msgID, attempt)
		return err
	}
	sealed, err := ob.sealMedia(msgID, d)
	if err != nil {
		return err
	}
	_, err = ob.db.Exec(`UPDATE media SET next_at = CASE WHEN attempt <= ? THEN ? ELSE next_at END, sealed = ? WHERE msg_id = ? AND sealed IS NOT NULL`,
		attempt, at, sealed, msgID)
	return err
}

// ParkMedia keeps a row's descriptor and takes it out of the queue until a
// person's request (RequestMedia) moves it, unless a newer request already
// moved the row past attempt. Nothing is reported.
func (ob *whatsAppOutbox) ParkMedia(msgID string, attempt int) error {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return errWhatsAppOutboxClosed
	}
	defer ob.beginWrite()()
	_, err := ob.db.Exec(`UPDATE media SET state = ?, next_at = 0 WHERE msg_id = ? AND sealed IS NOT NULL AND attempt <= ?`,
		whatsAppMediaRowFailed, msgID, attempt)
	return err
}

// DropMedia deletes a row's descriptor and reports nothing, unless a newer
// request moved the row past attempt (that request's job decides).
func (ob *whatsAppOutbox) DropMedia(msgID string, attempt int) error {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return errWhatsAppOutboxClosed
	}
	defer ob.beginWrite()()
	_, err := ob.db.Exec(`UPDATE media SET state = ?, sealed = NULL WHERE msg_id = ? AND attempt <= ?`, whatsAppMediaRowDone, msgID, attempt)
	return err
}

// SettleMedia appends a job's `op: media` record and settles its row in one
// transaction: the descriptor is deleted for every outcome but failed, which
// keeps it for a person's retry. budgetBytes, when positive, is added to
// today's budget. A row a newer request moved to a higher attempt is left
// queued (the record still goes: the cloud ignores a lower attempt). A row
// that lost its descriptor meanwhile (a revoke) reports nothing:
// errWhatsAppMediaRowGone.
func (ob *whatsAppOutbox) SettleMedia(job whatsAppMediaJob, outcome string, size int64, errorCode string, budgetBytes int64, now time.Time) error {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return errWhatsAppOutboxClosed
	}
	defer ob.beginWrite()()
	d := job.Desc
	rec := whatsAppRecord{
		Kind: waRecordMessage, Op: waOpMedia, ChatJid: d.ChatJid, SenderJid: d.SenderJid, WaMessageID: d.WaMessageID,
		WaTimestamp: d.WaTimestamp, Attempt: job.Attempt, Outcome: outcome, ErrorCode: errorCode,
	}
	if outcome == waMediaOutcomeStored {
		rec.Bytes = size
	}
	return ob.appendLocked([]whatsAppRecord{rec}, false, func(tx *sql.Tx) error {
		var attempt int
		var gone bool
		err := tx.QueryRow(`SELECT attempt, sealed IS NULL FROM media WHERE msg_id = ?`, job.MsgID).Scan(&attempt, &gone)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && gone) {
			return errWhatsAppMediaRowGone
		}
		if err != nil {
			return err
		}
		if attempt <= job.Attempt {
			if outcome == waMediaOutcomeFailed {
				_, err = tx.Exec(`UPDATE media SET state = ?, next_at = 0 WHERE msg_id = ?`, whatsAppMediaRowFailed, job.MsgID)
			} else {
				_, err = tx.Exec(`UPDATE media SET state = ?, sealed = NULL WHERE msg_id = ?`, whatsAppMediaRowDone, job.MsgID)
			}
			if err != nil {
				return err
			}
		}
		if budgetBytes <= 0 {
			return nil
		}
		used, err := ob.mediaBudgetUsedLocked(tx.QueryRow, now)
		if err != nil {
			return err
		}
		for k, v := range map[string]string{
			whatsAppMediaMetaBudgetDay:   whatsAppUTCDay(now),
			whatsAppMediaMetaBudgetBytes: strconv.FormatInt(used+budgetBytes, 10),
		} {
			if _, err := tx.Exec(`INSERT INTO meta (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`, k, v); err != nil {
				return err
			}
		}
		return nil
	})
}

/* --------------------------------------------------------------------------
   The worker
   -------------------------------------------------------------------------- */

// whatsAppMediaWorker runs one link's media queue.
type whatsAppMediaWorker struct {
	linkID       string
	outbox       func() *whatsAppOutbox
	client       func() whatsAppMediaClient
	transport    func() whatsAppMediaTransport
	generation   func() int64
	fence        func()
	kickUploader func()
	// cloudPaused: the user disconnected this computer from the cloud. The
	// runner's context may outlive that click (requestCloudPause).
	cloudPaused func() bool
	now         func() time.Time
	wake        chan struct{}

	mu       sync.Mutex
	inflight map[string]bool
	// reserved is the most budget the running unrequested jobs may use (their
	// whatsAppMediaBoundBytes); a stored job is charged its real size.
	reserved int64
	// holding is the whatsAppMediaBoundBytes of the running jobs
	// (whatsAppMediaMemoryBytes bounds it).
	holding int64
	// pausedUntil: a 429, a 401 / 403, a store error or
	// WHATSAPP_MEDIA_DISABLED. probing: after a
	// disabled pause, one row at a time until a grant succeeds.
	pausedUntil time.Time
	probing     bool
	fenced      bool
	waiters     map[types.MessageID]chan *events.MediaRetry
	jobs        sync.WaitGroup
	// Counts, for the log.
	stored, failed, unavailable, dropped, fetchUnknown int64
}

func newWhatsAppMediaWorker(linkID string) *whatsAppMediaWorker {
	return &whatsAppMediaWorker{
		linkID: linkID, now: time.Now, wake: make(chan struct{}, 1),
		inflight: map[string]bool{}, waiters: map[types.MessageID]chan *events.MediaRetry{},
	}
}

func (w *whatsAppMediaWorker) log(event string) { logWhatsApp(w.linkID, event) }

func (w *whatsAppMediaWorker) kick() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// halted reports that no new network stage (grant, download, re-upload
// request, PUT) may start: ctx ended, or the user disconnected from the
// cloud. The job then ends without an outcome and its row stays queued.
func (w *whatsAppMediaWorker) halted(ctx context.Context) bool {
	return ctx.Err() != nil || (w.cloudPaused != nil && w.cloudPaused())
}

// run is the media loop: it starts what may start, then sleeps until kicked
// (an ack, a request, a finished job), a pause or a row's backoff ends, or
// the idle poll. It returns once ctx ends and every job it started has
// returned.
func (w *whatsAppMediaWorker) run(ctx context.Context) {
	defer w.jobs.Wait()
	for ctx.Err() == nil {
		w.fill(ctx)
		t := time.NewTimer(w.nextWake())
		select {
		case <-ctx.Done():
		case <-w.wake:
		case <-t.C:
		}
		t.Stop()
	}
}

// whatsAppMediaMinWake floors run's sleep, so nothing can make it spin.
var whatsAppMediaMinWake = 100 * time.Millisecond

// nextWake is how long run sleeps unless kicked: the idle poll, or less when
// a pause (a 429's Retry-After, WHATSAPP_MEDIA_DISABLED, a store error) or a
// queued row's backoff ends sooner.
func (w *whatsAppMediaWorker) nextWake() time.Duration {
	now := w.now()
	wait := whatsAppMediaIdlePoll
	w.mu.Lock()
	if w.pausedUntil.After(now) {
		wait = min(wait, w.pausedUntil.Sub(now))
	}
	w.mu.Unlock()
	if ob := w.outbox(); ob != nil {
		if at, err := ob.MediaNextDue(now); err == nil && !at.IsZero() {
			wait = min(wait, at.Sub(now))
		}
	}
	return max(wait, whatsAppMediaMinWake)
}

// runOnce starts what may start and waits for it (tests).
func (w *whatsAppMediaWorker) runOnce(ctx context.Context) int {
	n := w.fill(ctx)
	w.jobs.Wait()
	return n
}

// fill starts jobs up to the concurrency (one while probing) and reports how
// many it started.
func (w *whatsAppMediaWorker) fill(ctx context.Context) int {
	ob := w.outbox()
	if ob == nil || w.transport == nil || w.transport() == nil || w.halted(ctx) {
		return 0
	}
	now := w.now()
	w.mu.Lock()
	if w.fenced || now.Before(w.pausedUntil) {
		w.mu.Unlock()
		return 0
	}
	capacity := waMediaConcurrentDownloads
	if w.probing {
		capacity = 1
	}
	free := capacity - len(w.inflight)
	reserved := w.reserved
	running := make([]string, 0, len(w.inflight))
	for id := range w.inflight {
		running = append(running, id)
	}
	w.mu.Unlock()
	if free <= 0 {
		return 0
	}
	used, err := ob.MediaBudgetUsed(now)
	if err != nil {
		return 0
	}
	used += reserved
	jobs, err := ob.MediaCandidates(now, waMediaDailyBytesPerLink-used, running, whatsAppMediaCandidateLimit)
	if err != nil {
		return 0
	}
	started := 0
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, j := range jobs {
		if started >= free {
			// Candidates not started do not keep their media keys in memory.
			for _, rest := range jobs[i:] {
				clear(rest.Desc.MediaKey)
			}
			break
		}
		if w.inflight[j.MsgID] {
			clear(j.Desc.MediaKey)
			continue
		}
		hold := whatsAppMediaBoundBytes(j.Desc)
		var reserve int64
		if j.Priority != whatsAppMediaPriorityRequested {
			reserve = hold // the cap when no length is declared
			if used+reserve > waMediaDailyBytesPerLink {
				clear(j.Desc.MediaKey)
				continue // waits for the next UTC day (or a request)
			}
		}
		if len(w.inflight) > 0 && w.holding+hold > whatsAppMediaMemoryBytes {
			clear(j.Desc.MediaKey)
			continue // waits for memory: a smaller row may go first
		}
		used += reserve
		w.inflight[j.MsgID] = true
		w.reserved += reserve
		w.holding += hold
		started++
		w.jobs.Add(1)
		go func(j whatsAppMediaJob, reserve, hold int64) {
			defer w.jobs.Done()
			w.process(ctx, ob, j)
			w.mu.Lock()
			delete(w.inflight, j.MsgID)
			w.reserved -= reserve
			w.holding -= hold
			w.mu.Unlock()
			w.kick()
		}(j, reserve, hold)
	}
	return started
}

// request applies a person's fetch command. Unknown msgIds are counted.
func (w *whatsAppMediaWorker) request(msgID string, attempt int) {
	ob := w.outbox()
	if ob == nil {
		return
	}
	found, err := ob.RequestMedia(msgID, attempt)
	if err != nil {
		w.log("media request not stored: " + err.Error())
		return
	}
	if !found {
		w.mu.Lock()
		w.fetchUnknown++
		n := w.fetchUnknown
		w.mu.Unlock()
		w.log("media request for a message with no descriptor here ignored (" + strconv.FormatInt(n, 10) + " so far)")
		return
	}
	w.kick()
}

// onMediaRetry routes the phone's answer to the job waiting for it.
func (w *whatsAppMediaWorker) onMediaRetry(evt *events.MediaRetry) {
	if evt == nil {
		return
	}
	w.mu.Lock()
	ch := w.waiters[evt.MessageID]
	w.mu.Unlock()
	if ch != nil {
		select {
		case ch <- evt:
		default:
		}
	}
}

// sleep waits d or until ctx ends; false when ctx ended.
func whatsAppMediaSleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// process runs one job to its outcome (or a deferral).
func (w *whatsAppMediaWorker) process(ctx context.Context, ob *whatsAppOutbox, job whatsAppMediaJob) {
	d := job.Desc
	defer clear(d.MediaKey)
	if d.FileLength > whatsAppMediaMaxBytes(d.Type) {
		w.settle(ob, job, waMediaOutcomeTooLarge, 0, "")
		return
	}
	mimetype := normalizeWhatsAppMediaContentType(d.Mimetype)
	if !slices.Contains(whatsAppMediaContentTypes[d.Type], mimetype) {
		w.settle(ob, job, waMediaOutcomeUnsupported, 0, "")
		return
	}
	cli := w.client()
	if cli == nil {
		w.deferRow(ob, job, w.now().Add(whatsAppMediaNotConnectedDefer), nil)
		return
	}
	// With the length declared, ask for the grant before downloading: a
	// refusal (media off in the cloud, a revoke, a newer attempt, a fenced
	// link) then costs no download, and the hourly probe while media is off
	// moves no bytes. The same grant serves the PUT (the bytes must match the
	// declared length anyway).
	var pre *whatsAppMediaPreGrant
	if d.FileLength > 0 {
		res, ok := w.grant(ctx, ob, job, mimetype, int64(d.FileLength))
		if !ok {
			return
		}
		pre = &whatsAppMediaPreGrant{res: res, size: int64(d.FileLength)}
	}
	data, ok := w.download(ctx, ob, cli, job)
	if !ok {
		return
	}
	defer clear(data)
	if uint64(len(data)) > whatsAppMediaMaxBytes(d.Type) {
		w.settle(ob, job, waMediaOutcomeTooLarge, 0, "")
		return
	}
	sum := sha256.Sum256(data)
	if (d.FileLength > 0 && uint64(len(data)) != d.FileLength) || (len(d.FileSHA256) > 0 && !bytes.Equal(sum[:], d.FileSHA256)) {
		w.settle(ob, job, waMediaOutcomeFailed, 0, waErrMediaIntegrityFailed)
		return
	}
	w.upload(ctx, ob, job, mimetype, data, pre)
}

// download brings the bytes into memory, asking the phone once to re-upload
// on a CDN 403 / 404 / 410 (whatsmeow does not retry those). ok is false when the job ended without bytes (settled,
// or cut short).
func (w *whatsAppMediaWorker) download(ctx context.Context, ob *whatsAppOutbox, cli whatsAppMediaClient, job whatsAppMediaJob) ([]byte, bool) {
	d := job.Desc
	reuploaded := false
	for try := 0; ; try++ {
		if w.halted(ctx) {
			return nil, false
		}
		dctx, cancel := context.WithTimeout(ctx, whatsAppMediaDownloadTimeout)
		data, err := cli.DownloadMedia(dctx, d)
		cancel()
		if err == nil {
			return data, true
		}
		if ctx.Err() != nil {
			return nil, false
		}
		switch {
		case errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403), errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404),
			errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410):
			if reuploaded {
				w.settle(ob, job, waMediaOutcomeUnavailable, 0, waErrMediaGone)
				return nil, false
			}
			if w.halted(ctx) {
				return nil, false
			}
			reuploaded = true
			path, rerr := w.reupload(ctx, cli, d)
			if ctx.Err() != nil {
				return nil, false
			}
			if rerr != nil {
				w.settle(ob, job, waMediaOutcomeUnavailable, 0, waErrMediaGone)
				return nil, false
			}
			d.DirectPath = path
			// The new path outlives this run: a later retry starts from it.
			w.deferRow(ob, job, time.Time{}, d)
			try = -1
			continue
		case errors.Is(err, errWhatsAppMediaDownloadTooLarge):
			// More bytes than the message declared: its length lied. With no
			// declared length, more than the type's cap.
			if d.FileLength > 0 {
				w.settle(ob, job, waMediaOutcomeFailed, 0, waErrMediaIntegrityFailed)
			} else {
				w.settle(ob, job, waMediaOutcomeTooLarge, 0, "")
			}
			return nil, false
		case errors.Is(err, whatsmeow.ErrInvalidMediaSHA256), errors.Is(err, whatsmeow.ErrInvalidMediaEncSHA256),
			errors.Is(err, whatsmeow.ErrInvalidMediaHMAC), errors.Is(err, whatsmeow.ErrTooShortFile):
			w.settle(ob, job, waMediaOutcomeFailed, 0, waErrMediaIntegrityFailed)
			return nil, false
		}
		if try >= waMediaNetRetries {
			w.failOrDefer(ob, job, waErrMediaDownloadFailed)
			return nil, false
		}
		if !whatsAppMediaSleep(ctx, backoffWithJitter(try, whatsAppMediaRetryBackoffMin, whatsAppMediaRetryBackoffMax)) {
			return nil, false
		}
	}
}

// reupload asks the phone to upload the media again and waits for its
// answer: the new direct path.
func (w *whatsAppMediaWorker) reupload(ctx context.Context, cli whatsAppMediaClient, d *whatsAppMediaDescriptor) (string, error) {
	id := types.MessageID(d.WaMessageID)
	ch := make(chan *events.MediaRetry, 1)
	w.mu.Lock()
	w.waiters[id] = ch
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		if w.waiters[id] == ch {
			delete(w.waiters, id)
		}
		w.mu.Unlock()
	}()
	if err := cli.RequestMediaReupload(ctx, d); err != nil {
		return "", err
	}
	t := time.NewTimer(whatsAppMediaReuploadTimeout)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-t.C:
		return "", errors.New("no re-upload answer in time")
	case evt := <-ch:
		path, err := cli.DecryptMediaRetry(evt, d.MediaKey)
		if err == nil && path == "" {
			err = errors.New("re-upload carried no path")
		}
		return path, err
	}
}

// grant asks for the job's upload grant for size bytes until one is given
// (ok) or the job ends: a refusal settles, parks, drops or defers the row, or
// pauses the queue, and network trouble is retried waMediaNetRetries times.
func (w *whatsAppMediaWorker) grant(ctx context.Context, ob *whatsAppOutbox, job whatsAppMediaJob, mimetype string, size int64) (whatsAppMediaGrantResult, bool) {
	d := job.Desc
	tr := w.transport()
	req := whatsAppMediaGrantRequest{
		V: 1, LinkID: w.linkID, Kind: waSyncKindMediaGrant, ChatJid: d.ChatJid, SenderJid: d.SenderJid,
		WaMessageID: d.WaMessageID, Attempt: job.Attempt, Mimetype: mimetype, Bytes: size,
	}
	for try := 0; ; try++ {
		if w.halted(ctx) {
			return whatsAppMediaGrantResult{}, false
		}
		req.Generation = w.generation()
		res := tr.RequestMediaGrant(ctx, req)
		if ctx.Err() != nil {
			return res, false
		}
		switch classifyWhatsAppMediaGrant(res) {
		case whatsAppGrantUpload:
			// Ends a probe, whose pause has already run out. A pause still
			// running was set by the other job while this grant was in
			// flight: it stands.
			w.mu.Lock()
			if !w.now().Before(w.pausedUntil) {
				w.probing = false
			}
			w.mu.Unlock()
			return res, true
		case whatsAppGrantUnknown:
			d.UnknownTries++
			if d.UnknownTries >= whatsAppMediaUnknownMaxTries {
				w.drop(ob, job)
				return res, false
			}
			w.deferRow(ob, job, w.now().Add(backoffWithJitter(d.UnknownTries-1, whatsAppMediaUnknownBackoffMin, whatsAppMediaUnknownBackoffMax)), d)
			return res, false
		case whatsAppGrantUnsupported:
			w.settle(ob, job, waMediaOutcomeUnsupported, 0, "")
			return res, false
		case whatsAppGrantTooLarge:
			w.settle(ob, job, waMediaOutcomeTooLarge, 0, "")
			return res, false
		case whatsAppGrantDrop:
			w.drop(ob, job)
			return res, false
		case whatsAppGrantStale:
			// A person's Load / Try again moved the cloud past this attempt
			// and its __whatsapp_media_fetch__ has not reached us yet. The
			// descriptor is the only way to fetch the media: keep it, parked
			// like a failed row, for that command (RequestMedia) to requeue.
			w.park(ob, job)
			return res, false
		case whatsAppGrantDisabled:
			w.mu.Lock()
			w.pausedUntil, w.probing = w.now().Add(whatsAppMediaDisabledPause), true
			w.mu.Unlock()
			w.log("media is off in the cloud; the queue pauses")
			return res, false
		case whatsAppGrantFenced:
			w.mu.Lock()
			w.fenced = true
			w.mu.Unlock()
			if w.fence != nil {
				w.fence()
			}
			return res, false
		case whatsAppGrantRateLimited:
			wait := res.RetryAfter
			if wait <= 0 {
				wait = whatsAppMediaRateLimitPause
			}
			w.pause(wait)
			return res, false
		case whatsAppGrantAuthPaused:
			// The whole queue, as the uploader pauses: the next row would
			// only be refused too.
			w.pause(whatsAppAuthPause)
			return res, false
		}
		// A transport error or a 5xx.
		if try >= waMediaNetRetries {
			w.failOrDefer(ob, job, waErrMediaUploadFailed)
			return res, false
		}
		if !whatsAppMediaSleep(ctx, backoffWithJitter(try, whatsAppMediaRetryBackoffMin, whatsAppMediaRetryBackoffMax)) {
			return res, false
		}
	}
}

// whatsAppMediaPreGrant is a grant asked for before the download, for the
// declared length.
type whatsAppMediaPreGrant struct {
	res  whatsAppMediaGrantResult
	size int64
}

// upload PUTs the bytes under a grant (pre, asked before the download, when
// set), retrying a PUT that did not land under a new grant.
func (w *whatsAppMediaWorker) upload(ctx context.Context, ob *whatsAppOutbox, job whatsAppMediaJob, mimetype string, data []byte, pre *whatsAppMediaPreGrant) {
	tr := w.transport()
	size := int64(len(data))
	regranted := false
	for try := 0; ; try++ {
		var res whatsAppMediaGrantResult
		if pre != nil && pre.size == size {
			res, pre = pre.res, nil
		} else {
			pre = nil
			var ok bool
			if res, ok = w.grant(ctx, ob, job, mimetype, size); !ok {
				return
			}
		}
		if res.expiring(w.now()) {
			if !regranted {
				// A dead URL would only fail the PUT: ask once more (the
				// same attempt; whatsapp-service reuses its record). Not a
				// network retry.
				regranted = true
				var ok bool
				if res, ok = w.grant(ctx, ob, job, mimetype, size); !ok {
					return
				}
			}
			if res.expiring(w.now()) {
				// Expiring again at once: this computer's clock is off.
				// Storage judges the URL by its own.
				w.log("media grant reads as expiring twice; uploading anyway (clock skew?)")
			}
		}
		if w.halted(ctx) {
			return
		}
		status, err := tr.PutMedia(ctx, res.URL, res.Headers, data)
		if ctx.Err() != nil {
			return
		}
		// 412: the create-only object exists (an earlier PUT of this
		// attempt landed); the cloud confirms by its metadata.
		if err == nil && (status/100 == 2 || status == http.StatusPreconditionFailed) {
			var budget int64
			if job.Priority != whatsAppMediaPriorityRequested {
				budget = size
			}
			w.settleBudget(ob, job, waMediaOutcomeStored, size, "", budget)
			return
		}
		// A PUT that did not land.
		if try >= waMediaNetRetries {
			w.failOrDefer(ob, job, waErrMediaUploadFailed)
			return
		}
		if !whatsAppMediaSleep(ctx, backoffWithJitter(try, whatsAppMediaRetryBackoffMin, whatsAppMediaRetryBackoffMax)) {
			return
		}
	}
}

// failOrDefer ends a job whose network retries ran out: failed, unless
// WhatsApp is no longer connected (the computer went offline, say), when the
// row waits for the connection instead of failing every queued photo.
func (w *whatsAppMediaWorker) failOrDefer(ob *whatsAppOutbox, job whatsAppMediaJob, code string) {
	if w.client() == nil {
		w.deferRow(ob, job, w.now().Add(whatsAppMediaNotConnectedDefer), nil)
		return
	}
	w.settle(ob, job, waMediaOutcomeFailed, 0, code)
}

func (w *whatsAppMediaWorker) settle(ob *whatsAppOutbox, job whatsAppMediaJob, outcome string, size int64, code string) {
	w.settleBudget(ob, job, outcome, size, code, 0)
}

func (w *whatsAppMediaWorker) settleBudget(ob *whatsAppOutbox, job whatsAppMediaJob, outcome string, size int64, code string, budget int64) {
	err := ob.SettleMedia(job, outcome, size, code, budget, w.now())
	if errors.Is(err, errWhatsAppMediaRowGone) {
		return // revoked meanwhile: nothing to report
	}
	if err != nil {
		w.log("media outcome not stored: " + err.Error())
		w.pauseAfterStoreError()
		return
	}
	w.mu.Lock()
	switch outcome {
	case waMediaOutcomeStored:
		w.stored++
	case waMediaOutcomeFailed:
		w.failed++
	case waMediaOutcomeUnavailable:
		w.unavailable++
	}
	w.mu.Unlock()
	if w.kickUploader != nil {
		w.kickUploader()
	}
}

// deferRow moves the job's row to its next try. A row that cannot be moved
// (the store refuses a write) would be picked again at once: the queue
// pauses instead.
func (w *whatsAppMediaWorker) deferRow(ob *whatsAppOutbox, job whatsAppMediaJob, at time.Time, d *whatsAppMediaDescriptor) {
	if err := ob.DeferMedia(job.MsgID, job.Attempt, at, d); err != nil {
		w.log("media retry not stored: " + err.Error())
		w.pauseAfterStoreError()
	}
}

// pauseAfterStoreError pauses the queue after a failed write to the outbox:
// the row is unchanged and would otherwise be downloaded again at once, in a
// loop, while the disk stays full.
func (w *whatsAppMediaWorker) pauseAfterStoreError() { w.pause(whatsAppMediaStoreErrorPause) }

// pause stops new jobs for d (never shortening a longer pause).
func (w *whatsAppMediaWorker) pause(d time.Duration) {
	w.mu.Lock()
	if until := w.now().Add(d); until.After(w.pausedUntil) {
		w.pausedUntil = until
	}
	w.mu.Unlock()
}

func (w *whatsAppMediaWorker) park(ob *whatsAppOutbox, job whatsAppMediaJob) {
	if err := ob.ParkMedia(job.MsgID, job.Attempt); err != nil {
		w.log("media descriptor not parked: " + err.Error())
		w.pauseAfterStoreError()
	}
}

func (w *whatsAppMediaWorker) drop(ob *whatsAppOutbox, job whatsAppMediaJob) {
	if err := ob.DropMedia(job.MsgID, job.Attempt); err != nil {
		w.log("media descriptor not dropped: " + err.Error())
		w.pauseAfterStoreError()
		return
	}
	w.mu.Lock()
	w.dropped++
	w.mu.Unlock()
}

// counts is the worker's tallies (diagnostics, tests).
func (w *whatsAppMediaWorker) counts() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return fmt.Sprintf("stored=%d failed=%d unavailable=%d dropped=%d unknownRequests=%d",
		w.stored, w.failed, w.unavailable, w.dropped, w.fetchUnknown)
}
