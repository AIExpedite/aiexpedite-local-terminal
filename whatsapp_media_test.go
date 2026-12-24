package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

/* ------------------------------- fakes ---------------------------------- */

// fakeMediaClient serves bytes by direct path; a path in gone answers 410
// (or goneErr when set).
type fakeMediaClient struct {
	mu        sync.Mutex
	files     map[string][]byte
	gone      map[string]bool
	goneErr   error
	fail      error // every download fails with it when set
	downloads int
	reuploads int
	// answer is what the phone answers a re-upload request with: a new path,
	// or "" for "could not".
	answer string
	silent bool // the phone never answers
	worker *whatsAppMediaWorker
	// block, when set, holds every download until it is closed; started
	// lists the paths whose download began.
	block   chan struct{}
	started []string
	// stall, when set, makes every download hang until its context ends, as
	// a CDN that never sends headers or body.
	stall bool
}

func (c *fakeMediaClient) DownloadMedia(ctx context.Context, d *whatsAppMediaDescriptor) ([]byte, error) {
	c.mu.Lock()
	c.started = append(c.started, d.DirectPath)
	block, stall := c.block, c.stall
	c.mu.Unlock()
	if block != nil {
		<-block
	}
	if stall {
		<-ctx.Done()
		c.mu.Lock()
		c.downloads++
		c.mu.Unlock()
		return nil, ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.downloads++
	if c.fail != nil {
		return nil, c.fail
	}
	if c.gone[d.DirectPath] {
		if c.goneErr != nil {
			return nil, c.goneErr
		}
		return nil, whatsmeow.ErrMediaDownloadFailedWith410
	}
	data, ok := c.files[d.DirectPath]
	if !ok {
		return nil, whatsmeow.ErrMediaDownloadFailedWith404
	}
	return bytes.Clone(data), nil
}

func (c *fakeMediaClient) RequestMediaReupload(_ context.Context, d *whatsAppMediaDescriptor) error {
	c.mu.Lock()
	c.reuploads++
	answer, silent, w := c.answer, c.silent, c.worker
	c.mu.Unlock()
	if silent {
		return nil
	}
	evt := &events.MediaRetry{MessageID: types.MessageID(d.WaMessageID)}
	if answer == "" {
		evt.Error = &events.MediaRetryError{Code: 2}
	} else {
		evt.Ciphertext = []byte(answer)
	}
	go w.onMediaRetry(evt)
	return nil
}

func (c *fakeMediaClient) DecryptMediaRetry(evt *events.MediaRetry, _ []byte) (string, error) {
	if evt.Error != nil {
		return "", whatsmeow.ErrMediaNotAvailableOnPhone
	}
	return string(evt.Ciphertext), nil
}

// fakeMediaTransport answers grants with grant(req) and PUTs with putStatus.
type fakeMediaTransport struct {
	mu        sync.Mutex
	grant     func(req whatsAppMediaGrantRequest) whatsAppMediaGrantResult
	putStatus int
	grants    []whatsAppMediaGrantRequest
	puts      [][]byte
	putHdrs   []map[string]string
}

func (t *fakeMediaTransport) RequestMediaGrant(_ context.Context, req whatsAppMediaGrantRequest) whatsAppMediaGrantResult {
	t.mu.Lock()
	t.grants = append(t.grants, req)
	g := t.grant
	t.mu.Unlock()
	if g != nil {
		return g(req)
	}
	return okGrant(req)
}

func okGrant(req whatsAppMediaGrantRequest) whatsAppMediaGrantResult {
	return whatsAppMediaGrantResult{Status: 200, OK: true, URL: "https://storage.googleapis.com/upload", ObjectName: "obj",
		Headers: map[string]string{"Content-Type": req.Mimetype, "x-goog-if-generation-match": "0",
			"x-goog-content-length-range": jsonInt(req.Bytes) + "," + jsonInt(req.Bytes)}}
}

func jsonInt(n int64) string { b, _ := json.Marshal(n); return string(b) }

func (t *fakeMediaTransport) PutMedia(_ context.Context, _ string, headers map[string]string, body []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.puts = append(t.puts, bytes.Clone(body))
	t.putHdrs = append(t.putHdrs, headers)
	if t.putStatus == 0 {
		return 200, nil
	}
	return t.putStatus, nil
}

/* ------------------------------- harness -------------------------------- */

type mediaHarness struct {
	t      *testing.T
	ob     *whatsAppOutbox
	w      *whatsAppMediaWorker
	cli    *fakeMediaClient
	tr     *fakeMediaTransport
	now    time.Time
	fenced int
}

func fastMediaTimings(t *testing.T) {
	t.Helper()
	prev := []time.Duration{whatsAppMediaRetryBackoffMin, whatsAppMediaRetryBackoffMax, whatsAppMediaReuploadTimeout, whatsAppMediaDownloadTimeout}
	whatsAppMediaRetryBackoffMin, whatsAppMediaRetryBackoffMax, whatsAppMediaReuploadTimeout, whatsAppMediaDownloadTimeout = time.Millisecond, 2*time.Millisecond, 300*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() {
		whatsAppMediaRetryBackoffMin, whatsAppMediaRetryBackoffMax, whatsAppMediaReuploadTimeout, whatsAppMediaDownloadTimeout = prev[0], prev[1], prev[2], prev[3]
	})
}

// newMediaHarness opens linkID's outbox in the current test env and a worker
// over it with fakes.
func newMediaHarness(t *testing.T, linkID string) *mediaHarness {
	t.Helper()
	ob, _ := openTestOutbox(t, linkID)
	t.Cleanup(func() { ob.Close() })
	h := &mediaHarness{t: t, ob: ob, cli: &fakeMediaClient{files: map[string][]byte{}, gone: map[string]bool{}},
		tr: &fakeMediaTransport{}, now: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)}
	w := newWhatsAppMediaWorker(linkID)
	w.outbox = func() *whatsAppOutbox { return ob }
	w.client = func() whatsAppMediaClient { return h.cli }
	w.transport = func() whatsAppMediaTransport { return h.tr }
	w.generation = func() int64 { return 4 }
	w.fence = func() { h.fenced++ }
	w.now = func() time.Time { return h.now }
	h.cli.worker = w
	h.w = w
	return h
}

// addMedia queues a photo message with these bytes and returns its msgId.
func (h *mediaHarness) addMedia(id, source string, ts time.Time, data []byte) string {
	h.t.Helper()
	return h.addMediaDeclaring(id, source, ts, data, uint64(len(data)))
}

// addMediaDeclaring is addMedia with the length the message declares (0: none).
func (h *mediaHarness) addMediaDeclaring(id, source string, ts time.Time, data []byte, length uint64) string {
	h.t.Helper()
	sum := sha256.Sum256(data)
	chat := "15550000002@s.whatsapp.net"
	path := "/v/" + id
	h.cli.files[path] = data
	rec := whatsAppRecord{Kind: waRecordMessage, Op: waOpNew, ChatJid: chat, SenderJid: chat, WaMessageID: id,
		WaTimestamp: ts.UnixMilli(), Source: source, Type: waTypeImage,
		Media: &whatsAppMedia{Mimetype: "image/jpeg", Size: length, Fetch: waMediaFetchAuto},
		MediaDescriptor: &whatsAppMediaDescriptor{DirectPath: path, MediaKey: []byte("0123456789abcdef0123456789abcdef"),
			FileSHA256: sum[:], FileLength: length, Mimetype: "image/jpeg", Type: waTypeImage,
			WaTimestamp: ts.UnixMilli(), Source: source, ChatJid: chat, SenderJid: chat, WaMessageID: id,
			RawChat: chat, RawSender: chat}}
	if err := h.ob.Append([]whatsAppRecord{rec}, source == waSourceHistory); err != nil {
		h.t.Fatal(err)
	}
	return whatsAppMessageDocID(h.ob.linkID, chat, chat, id)
}

// ackAll acks everything queued (the cloud holds it).
func (h *mediaHarness) ackAll() {
	h.t.Helper()
	h.ob.mu.Lock()
	next := h.ob.next
	h.ob.mu.Unlock()
	if err := h.ob.Ack(next - 1); err != nil {
		h.t.Fatal(err)
	}
}

func (h *mediaHarness) run() int {
	h.t.Helper()
	return h.w.runOnce(context.Background())
}

// outcomes reads the op:media records queued in the outbox.
func (h *mediaHarness) outcomes() []whatsAppRecord {
	h.t.Helper()
	batch, err := h.ob.Next()
	if err != nil {
		h.t.Fatal(err)
	}
	var out []whatsAppRecord
	if batch == nil {
		return nil
	}
	for _, raw := range batch.Records {
		var rec whatsAppRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			h.t.Fatal(err)
		}
		if rec.Op == waOpMedia {
			out = append(out, rec)
		}
	}
	return out
}

// row reads a media row: its state and whether it still holds a descriptor.
func (h *mediaHarness) row(msgID string) (state string, hasDescriptor bool, attempt int, nextAt int64) {
	h.t.Helper()
	var sealed []byte
	err := h.ob.db.QueryRow(`SELECT state, sealed, attempt, next_at FROM media WHERE msg_id = ?`, msgID).Scan(&state, &sealed, &attempt, &nextAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, 0, 0
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return state, sealed != nil, attempt, nextAt
}

func (h *mediaHarness) oneOutcome(outcome, code string) whatsAppRecord {
	h.t.Helper()
	recs := h.outcomes()
	if len(recs) != 1 || recs[0].Outcome != outcome || recs[0].ErrorCode != code {
		h.t.Fatalf("outcomes = %+v, want one %s %s", recs, outcome, code)
	}
	return recs[0]
}

/* -------------------------------- tests --------------------------------- */

// A row is picked only once the cloud holds its message; then it is stored:
// grant, PUT with exactly the granted headers, op:media record, descriptor
// gone.
func TestWhatsAppMediaOnlyAckedRowsArePicked(t *testing.T) {
	withWhatsAppTestEnv(t)
	fastMediaTimings(t)
	h := newMediaHarness(t, "lnk_media_ack")
	data := []byte("jpeg bytes, decrypted")
	msgID := h.addMedia("M1", waSourceLive, h.now, data)
	if n := h.run(); n != 0 || len(h.tr.grants) != 0 {
		t.Fatalf("an unacked row started: %d", n)
	}
	h.ackAll()
	if n := h.run(); n != 1 {
		t.Fatalf("started %d", n)
	}
	g := h.tr.grants[0]
	if g.V != 1 || g.Kind != waSyncKindMediaGrant || g.LinkID != "lnk_media_ack" || g.Generation != 4 || g.WaMessageID != "M1" ||
		g.ChatJid != "15550000002@s.whatsapp.net" || g.Attempt != 1 || g.Mimetype != "image/jpeg" || g.Bytes != int64(len(data)) {
		t.Fatalf("grant = %+v", g)
	}
	if len(h.tr.puts) != 1 || !bytes.Equal(h.tr.puts[0], data) || h.tr.putHdrs[0]["x-goog-if-generation-match"] != "0" {
		t.Fatalf("put = %v %v", h.tr.puts, h.tr.putHdrs)
	}
	rec := h.oneOutcome(waMediaOutcomeStored, "")
	if rec.Kind != waRecordMessage || rec.Attempt != 1 || rec.Bytes != int64(len(data)) || rec.ChatJid != g.ChatJid || rec.SenderJid != g.SenderJid ||
		rec.WaMessageID != "M1" || rec.WaTimestamp != h.now.UnixMilli() || rec.DeviceSeq == 0 {
		t.Fatalf("record = %+v", rec)
	}
	if state, has, _, _ := h.row(msgID); state != whatsAppMediaRowDone || has {
		t.Fatalf("row after stored: %s %v", state, has)
	}
	// Counted against today's budget.
	if used, _ := h.ob.MediaBudgetUsed(h.now); used != int64(len(data)) {
		t.Fatalf("budget = %d", used)
	}
	if h.run() != 0 {
		t.Fatal("a settled row ran again")
	}
}

// Live before history, history newest first; a request before both.
func TestWhatsAppMediaOrder(t *testing.T) {
	withWhatsAppTestEnv(t)
	h := newMediaHarness(t, "lnk_media_order")
	oldH := h.addMedia("H_OLD", waSourceHistory, h.now.Add(-20*24*time.Hour), []byte("a"))
	newH := h.addMedia("H_NEW", waSourceHistory, h.now.Add(-1*24*time.Hour), []byte("b"))
	live1 := h.addMedia("L1", waSourceLive, h.now, []byte("c"))
	live2 := h.addMedia("L2", waSourceLive, h.now, []byte("d"))
	h.ackAll()
	order := func() []string {
		jobs, err := h.ob.MediaCandidates(h.now, waMediaDailyBytesPerLink, nil, whatsAppMediaCandidateLimit)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, j := range jobs {
			ids = append(ids, j.MsgID)
		}
		return ids
	}
	if got, want := strings.Join(order(), ","), strings.Join([]string{live1, live2, newH, oldH}, ","); got != want {
		t.Fatalf("order\n got %s\nwant %s", got, want)
	}
	if found, err := h.ob.RequestMedia(oldH, 2); err != nil || !found {
		t.Fatal(found, err)
	}
	if got := order(); got[0] != oldH {
		t.Fatalf("a request does not run first: %v", got)
	}
	// Two at once at most.
	if n := h.run(); n != 2 {
		t.Fatalf("started %d at once", n)
	}
}

// A photo that declares no length may be as large as its type's cap, so it
// takes that much of the daily budget while it runs: it waits when less is
// left, two do not share one cap's worth, and what is charged is the real size.
func TestWhatsAppMediaUnknownLengthReservesCap(t *testing.T) {
	withWhatsAppTestEnv(t)
	fastMediaTimings(t)
	h := newMediaHarness(t, "lnk_media_budget_unknown")
	setLeft := func(left int64) {
		for k, v := range map[string]string{whatsAppMediaMetaBudgetDay: whatsAppUTCDay(h.now), whatsAppMediaMetaBudgetBytes: jsonInt(waMediaDailyBytesPerLink - left)} {
			if _, err := h.ob.db.Exec(`INSERT INTO meta (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`, k, v); err != nil {
				t.Fatal(err)
			}
		}
	}
	data := []byte("0123456789")
	h.addMediaDeclaring("U1", waSourceLive, h.now, data, 0)
	h.addMediaDeclaring("U2", waSourceLive, h.now, data, 0)
	h.ackAll()
	setLeft(waMediaImageMaxBytes - 1)
	if jobs, err := h.ob.MediaCandidates(h.now, waMediaImageMaxBytes-1, nil, whatsAppMediaCandidateLimit); err != nil || len(jobs) != 0 {
		t.Fatalf("picked %d rows that may not fit (%v)", len(jobs), err)
	}
	if n := h.run(); n != 0 {
		t.Fatalf("started %d with less than the cap left", n)
	}
	// Rows an earlier build wrote with bytes 0 pass the filter, not fill.
	if _, err := h.ob.db.Exec(`UPDATE media SET bytes = 0`); err != nil {
		t.Fatal(err)
	}
	if n := h.run(); n != 0 {
		t.Fatalf("started %d older rows with less than the cap left", n)
	}
	setLeft(2*waMediaImageMaxBytes - 1)
	if n := h.run(); n != 1 {
		t.Fatalf("started %d, want 1: one cap's worth is left for one photo", n)
	}
	if used, _ := h.ob.MediaBudgetUsed(h.now); used != waMediaDailyBytesPerLink-(2*waMediaImageMaxBytes-1)+int64(len(data)) {
		t.Fatalf("charged %d, want the real size", used)
	}
}

// The daily budget stops the unrequested queue until the next UTC day; each
// link has its own; a person's request passes it and does not spend it.
func TestWhatsAppMediaDailyBudget(t *testing.T) {
	withWhatsAppTestEnv(t)
	fastMediaTimings(t)
	a := newMediaHarness(t, "lnk_media_budget_a")
	b := newMediaHarness(t, "lnk_media_budget_b")
	setUsed := func(h *mediaHarness, used int64) {
		for k, v := range map[string]string{whatsAppMediaMetaBudgetDay: whatsAppUTCDay(h.now), whatsAppMediaMetaBudgetBytes: jsonInt(used)} {
			if _, err := h.ob.db.Exec(`INSERT INTO meta (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`, k, v); err != nil {
				t.Fatal(err)
			}
		}
	}
	setUsed(a, waMediaDailyBytesPerLink-5)
	idA := a.addMedia("A1", waSourceLive, a.now, []byte("0123456789"))
	idB := b.addMedia("B1", waSourceLive, b.now, []byte("0123456789"))
	a.ackAll()
	b.ackAll()
	if n := a.run(); n != 0 {
		t.Fatal("over-budget link started a row")
	}
	if n := b.run(); n != 1 || len(b.outcomes()) != 1 {
		t.Fatal("the other link's budget is not its own")
	}
	// A request passes the budget and does not spend it.
	idA2 := a.addMedia("A2", waSourceLive, a.now, []byte("xyz"))
	a.ackAll()
	if found, _ := a.ob.RequestMedia(idA2, 3); !found {
		t.Fatal("request not applied")
	}
	if n := a.run(); n != 1 {
		t.Fatalf("a request did not pass the budget: %d", n)
	}
	if recs := a.outcomes(); len(recs) != 1 || recs[0].Attempt != 3 || recs[0].Outcome != waMediaOutcomeStored {
		t.Fatalf("requested outcome = %+v", recs)
	}
	if used, _ := a.ob.MediaBudgetUsed(a.now); used != waMediaDailyBytesPerLink-5 {
		t.Fatalf("a request spent the budget: %d", used)
	}
	if state, _, _, _ := a.row(idA); state != whatsAppMediaRowQueued {
		t.Fatalf("budgeted row: %s", state)
	}
	// The next UTC day resets it.
	a.now = time.Date(2026, 12, 22, 0, 0, 1, 0, time.UTC)
	if used, _ := a.ob.MediaBudgetUsed(a.now); used != 0 {
		t.Fatalf("budget did not reset: %d", used)
	}
	if n := a.run(); n != 1 {
		t.Fatal("the new day did not resume the queue")
	}
	if state, has, _, _ := a.row(idA); state != whatsAppMediaRowDone || has {
		t.Fatalf("row after the new day: %s %v", state, has)
	}
	_ = idB
}

// A CDN 403 / 404 / 410 asks the phone once to re-upload; its new path is
// downloaded.
func TestWhatsAppMediaReuploadSucceeds(t *testing.T) {
	for _, cdnErr := range []error{whatsmeow.ErrMediaDownloadFailedWith403, whatsmeow.ErrMediaDownloadFailedWith404, whatsmeow.ErrMediaDownloadFailedWith410} {
		t.Run(cdnErr.Error(), func(t *testing.T) {
			withWhatsAppTestEnv(t)
			fastMediaTimings(t)
			h := newMediaHarness(t, "lnk_media_reup")
			data := []byte("photo")
			msgID := h.addMedia("R1", waSourceHistory, h.now, data)
			h.cli.gone["/v/R1"] = true
			h.cli.goneErr = cdnErr
			h.cli.files["/v/new"] = data
			h.cli.answer = "/v/new"
			h.ackAll()
			h.run()
			if h.cli.reuploads != 1 || h.cli.downloads != 2 {
				t.Fatalf("re-upload requests %d, downloads %d", h.cli.reuploads, h.cli.downloads)
			}
			h.oneOutcome(waMediaOutcomeStored, "")
			if _, has, _, _ := h.row(msgID); has {
				t.Fatal("descriptor kept after stored")
			}
		})
	}
}

// The phone cannot re-upload (or never answers): unavailable, descriptor gone.
func TestWhatsAppMediaReuploadFails(t *testing.T) {
	for _, silent := range []bool{false, true} {
		t.Run(map[bool]string{false: "refused", true: "silent"}[silent], func(t *testing.T) {
			withWhatsAppTestEnv(t)
			fastMediaTimings(t)
			h := newMediaHarness(t, "lnk_media_gone")
			msgID := h.addMedia("G1", waSourceLive, h.now, []byte("x"))
			h.cli.gone["/v/G1"] = true
			h.cli.silent = silent
			h.ackAll()
			h.run()
			if h.cli.reuploads != 1 {
				t.Fatalf("re-upload requests: %d", h.cli.reuploads)
			}
			h.oneOutcome(waMediaOutcomeUnavailable, waErrMediaGone)
			if state, has, _, _ := h.row(msgID); state != whatsAppMediaRowDone || has {
				t.Fatalf("row: %s %v", state, has)
			}
		})
	}
}

// A download the CDN stalls on ends at its deadline and goes the way of
// network trouble: retried, then failed, freeing the worker slot.
func TestWhatsAppMediaStalledDownloadTimesOut(t *testing.T) {
	withWhatsAppTestEnv(t)
	fastMediaTimings(t)
	h := newMediaHarness(t, "lnk_media_stall")
	msgID := h.addMedia("S1", waSourceLive, h.now, []byte("x"))
	h.cli.stall = true
	h.ackAll()
	h.run()
	if h.cli.downloads != 1+waMediaNetRetries {
		t.Fatalf("downloads = %d", h.cli.downloads)
	}
	h.oneOutcome(waMediaOutcomeFailed, waErrMediaDownloadFailed)
	if state, has, _, _ := h.row(msgID); state != whatsAppMediaRowFailed || !has {
		t.Fatalf("row: %s %v", state, has)
	}
}

// Network trouble is retried three times, then failed; the descriptor stays
// for a person's retry, and the row waits for one.
func TestWhatsAppMediaRetriesThenFails(t *testing.T) {
	withWhatsAppTestEnv(t)
	fastMediaTimings(t)
	h := newMediaHarness(t, "lnk_media_fail")
	msgID := h.addMedia("F1", waSourceLive, h.now, []byte("x"))
	h.cli.fail = errors.New("connection reset")
	h.ackAll()
	h.run()
	if h.cli.downloads != 1+waMediaNetRetries {
		t.Fatalf("downloads = %d", h.cli.downloads)
	}
	h.oneOutcome(waMediaOutcomeFailed, waErrMediaDownloadFailed)
	if state, has, _, _ := h.row(msgID); state != whatsAppMediaRowFailed || !has {
		t.Fatalf("row: %s %v", state, has)
	}
	if h.run() != 0 {
		t.Fatal("a failed row ran again on its own")
	}
	// Try again: the request's attempt replaces the device's.
	h.cli.fail = nil
	h.w.request(msgID, 2)
	h.run()
	recs := h.outcomes()
	if last := recs[len(recs)-1]; last.Outcome != waMediaOutcomeStored || last.Attempt != 2 {
		t.Fatalf("retry = %+v", last)
	}

	// The upload side: 5xx grants and failed PUTs end failed too.
	msg2 := h.addMedia("F2", waSourceLive, h.now, []byte("y"))
	h.ackAll()
	h.tr.grant = func(whatsAppMediaGrantRequest) whatsAppMediaGrantResult { return whatsAppMediaGrantResult{Status: 503} }
	before := len(h.tr.grants)
	h.run()
	if got := len(h.tr.grants) - before; got != 1+waMediaNetRetries {
		t.Fatalf("grants = %d", got)
	}
	recs = h.outcomes()
	if last := recs[len(recs)-1]; last.Outcome != waMediaOutcomeFailed || last.ErrorCode != waErrMediaUploadFailed {
		t.Fatalf("upload failure = %+v", last)
	}
	if _, has, _, _ := h.row(msg2); !has {
		t.Fatal("descriptor dropped after failed")
	}
}

// A corrupted download is an integrity failure, never uploaded.
func TestWhatsAppMediaIntegrity(t *testing.T) {
	withWhatsAppTestEnv(t)
	h := newMediaHarness(t, "lnk_media_sha")
	h.addMedia("S1", waSourceLive, h.now, []byte("original"))
	h.cli.files["/v/S1"] = []byte("tampered")
	h.ackAll()
	h.run()
	h.oneOutcome(waMediaOutcomeFailed, waErrMediaIntegrityFailed)
	if len(h.tr.puts) != 0 {
		t.Fatal("tampered bytes uploaded")
	}
}

// A person's Try again raced this job: the cloud refuses attempt 1 as
// staleAttempt before the attempt-2 command arrives. The descriptor stays
// parked (not retried on its own), and the late command fetches it.
func TestWhatsAppMediaStaleAttemptKeepsDescriptorForTheCommand(t *testing.T) {
	withWhatsAppTestEnv(t)
	fastMediaTimings(t)
	h := newMediaHarness(t, "lnk_media_stale")
	msgID := h.addMedia("R1", waSourceLive, h.now, []byte("photo"))
	h.ackAll()
	var asked []int
	h.tr.grant = func(req whatsAppMediaGrantRequest) whatsAppMediaGrantResult {
		asked = append(asked, req.Attempt)
		if req.Attempt < 2 {
			return whatsAppMediaGrantResult{Status: 409, Code: waErrMediaNotEligible, Reason: waMediaRefusalStaleAttempt}
		}
		return okGrant(req)
	}
	h.run()
	if state, has, _, _ := h.row(msgID); !has || state != whatsAppMediaRowFailed {
		t.Fatalf("after staleAttempt: state %q, descriptor %v", state, has)
	}
	if len(h.outcomes()) != 0 {
		t.Fatal("a stale attempt reported an outcome")
	}
	if h.run() != 0 {
		t.Fatal("a parked row ran again without a request")
	}
	if found, err := h.ob.RequestMedia(msgID, 2); err != nil || !found {
		t.Fatalf("late command: found %v err %v", found, err)
	}
	h.run()
	rec := h.oneOutcome(waMediaOutcomeStored, "")
	// One grant per attempt: the one asked before the download serves the PUT.
	if rec.Attempt != 2 || len(asked) != 2 || asked[1] != 2 {
		t.Fatalf("stored attempt %d, grants asked %v", rec.Attempt, asked)
	}
	if h.cli.downloads != 1 {
		t.Fatalf("downloads = %d, want only attempt 2's", h.cli.downloads)
	}
}

// Each grant refusal: an outcome, a drop, or a deferral.
func TestWhatsAppMediaGrantRefusals(t *testing.T) {
	cases := []struct {
		name    string
		res     whatsAppMediaGrantResult
		outcome string // "" = nothing reported
		kept    bool   // descriptor kept
	}{
		{"unsupportedType", whatsAppMediaGrantResult{Status: 409, Code: waErrMediaNotEligible, Reason: waMediaRefusalUnsupportedType}, waMediaOutcomeUnsupported, false},
		{"tooLarge", whatsAppMediaGrantResult{Status: 409, Code: waErrMediaNotEligible, Reason: waMediaRefusalTooLarge}, waMediaOutcomeTooLarge, false},
		{"revoked", whatsAppMediaGrantResult{Status: 409, Code: waErrMediaNotEligible, Reason: waMediaRefusalRevoked}, "", false},
		{"staleAttempt", whatsAppMediaGrantResult{Status: 409, Code: waErrMediaNotEligible, Reason: waMediaRefusalStaleAttempt}, "", true},
		{"notMedia", whatsAppMediaGrantResult{Status: 409, Code: waErrMediaNotEligible, Reason: waMediaRefusalNotMedia}, "", false},
		{"unknown reason", whatsAppMediaGrantResult{Status: 409, Code: waErrMediaNotEligible, Reason: "somethingNew"}, "", false},
		{"message unknown", whatsAppMediaGrantResult{Status: 404, Code: waErrMediaMessageUnknown}, "", true},
		{"rate limited", whatsAppMediaGrantResult{Status: 429, RetryAfter: 30 * time.Second}, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withWhatsAppTestEnv(t)
			fastMediaTimings(t)
			h := newMediaHarness(t, "lnk_media_refusal")
			msgID := h.addMedia("Q1", waSourceLive, h.now, []byte("x"))
			h.ackAll()
			h.tr.grant = func(whatsAppMediaGrantRequest) whatsAppMediaGrantResult { return c.res }
			h.run()
			recs := h.outcomes()
			if c.outcome == "" && len(recs) != 0 || c.outcome != "" && (len(recs) != 1 || recs[0].Outcome != c.outcome) {
				t.Fatalf("outcomes = %+v", recs)
			}
			if _, has, _, _ := h.row(msgID); has != c.kept {
				t.Fatalf("descriptor kept = %v", has)
			}
			if len(h.tr.puts) != 0 {
				t.Fatal("uploaded without a grant")
			}
			if h.cli.downloads != 0 {
				t.Fatal("downloaded before a grant")
			}
			if h.run() != 0 {
				t.Fatal("ran again at once")
			}
		})
	}
	// 404: the row waits with backoff.
	withWhatsAppTestEnv(t)
	h := newMediaHarness(t, "lnk_media_unknown")
	msgID := h.addMedia("U1", waSourceLive, h.now, []byte("x"))
	h.ackAll()
	h.tr.grant = func(whatsAppMediaGrantRequest) whatsAppMediaGrantResult {
		return whatsAppMediaGrantResult{Status: 404, Code: waErrMediaMessageUnknown}
	}
	h.run()
	if _, _, _, nextAt := h.row(msgID); nextAt <= h.now.UnixMilli() {
		t.Fatalf("no backoff: %d", nextAt)
	}
	h.now = h.now.Add(2 * whatsAppMediaUnknownBackoffMax)
	h.tr.grant = nil
	h.run()
	h.oneOutcome(waMediaOutcomeStored, "")
	// 409 LINK_FENCED fences, as every other kind.
	withWhatsAppTestEnv(t)
	h = newMediaHarness(t, "lnk_media_fenced")
	h.addMedia("Z1", waSourceLive, h.now, []byte("x"))
	h.ackAll()
	h.tr.grant = func(whatsAppMediaGrantRequest) whatsAppMediaGrantResult {
		return whatsAppMediaGrantResult{Status: 409, Code: waErrLinkFenced}
	}
	h.run()
	if h.fenced != 1 || len(h.outcomes()) != 0 {
		t.Fatalf("fenced = %d", h.fenced)
	}
}

// WHATSAPP_MEDIA_DISABLED pauses the whole queue for an hour and keeps every
// descriptor; then one row probes.
func TestWhatsAppMediaDisabledPausesQueue(t *testing.T) {
	withWhatsAppTestEnv(t)
	fastMediaTimings(t)
	h := newMediaHarness(t, "lnk_media_off")
	ids := []string{
		h.addMedia("D1", waSourceLive, h.now, []byte("1")),
		h.addMedia("D2", waSourceLive, h.now, []byte("2")),
		h.addMedia("D3", waSourceLive, h.now, []byte("3")),
	}
	h.ackAll()
	h.tr.grant = func(whatsAppMediaGrantRequest) whatsAppMediaGrantResult {
		return whatsAppMediaGrantResult{Status: 409, Code: waErrMediaDisabled}
	}
	h.run()
	for _, id := range ids {
		if state, has, _, _ := h.row(id); state != whatsAppMediaRowQueued || !has {
			t.Fatalf("row changed: %s %v", state, has)
		}
	}
	if len(h.outcomes()) != 0 {
		t.Fatal("reported while disabled")
	}
	// The grant is asked for before the download: media off costs no bytes.
	if h.cli.downloads != 0 {
		t.Fatalf("downloaded %d while media is off", h.cli.downloads)
	}
	h.now = h.now.Add(59 * time.Minute)
	if h.run() != 0 {
		t.Fatal("ran during the pause")
	}
	h.now = h.now.Add(2 * time.Minute)
	if n := h.run(); n != 1 {
		t.Fatalf("probe started %d", n)
	}
	h.tr.grant = nil
	h.now = h.now.Add(2 * time.Hour)
	if n := h.run(); n != 1 {
		t.Fatalf("second probe started %d", n)
	}
	if n := h.run(); n != 2 {
		t.Fatalf("after a granted probe, started %d", n)
	}
}

// A PUT answered 412 (the create-only object exists) is stored, not retried.
func TestWhatsAppMediaPut412IsStored(t *testing.T) {
	withWhatsAppTestEnv(t)
	h := newMediaHarness(t, "lnk_media_412")
	h.addMedia("P1", waSourceLive, h.now, []byte("x"))
	h.ackAll()
	h.tr.putStatus = 412
	h.run()
	if len(h.tr.puts) != 1 {
		t.Fatalf("puts = %d", len(h.tr.puts))
	}
	h.oneOutcome(waMediaOutcomeStored, "")
}

// Plaintext never touches the disk: no temp file, nothing beside outbox.db,
// and the bytes appear nowhere in the link directory.
func TestWhatsAppMediaPlaintextNeverOnDisk(t *testing.T) {
	_, root := withWhatsAppTestEnv(t)
	tmp := t.TempDir()
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	t.Setenv("TMPDIR", tmp)
	h := newMediaHarness(t, "lnk_media_disk")
	data := []byte("PLAINTEXT-MARKER-" + strings.Repeat("z", 4096))
	h.addMedia("K1", waSourceLive, h.now, data)
	h.ackAll()
	h.run()
	h.oneOutcome(waMediaOutcomeStored, "")
	if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
		t.Fatalf("temp files: %v", entries)
	}
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if name := info.Name(); !strings.HasPrefix(name, whatsAppOutboxDBName) {
			t.Errorf("unexpected file %s", name)
		}
		raw, _ := os.ReadFile(path)
		if bytes.Contains(raw, []byte("PLAINTEXT-MARKER")) || bytes.Contains(raw, []byte("0123456789abcdef0123456789abcdef")) {
			t.Errorf("plaintext or media key in %s", info.Name())
		}
		return nil
	})
}

// A revoke, live or history, takes the descriptor off in its own append.
func TestWhatsAppMediaRevokeDeletesDescriptor(t *testing.T) {
	for _, history := range []bool{false, true} {
		withWhatsAppTestEnv(t)
		h := newMediaHarness(t, "lnk_media_revoke")
		msgID := h.addMedia("V1", waSourceLive, h.now, []byte("x"))
		chat := "15550000002@s.whatsapp.net"
		revoke := whatsAppRecord{Kind: waRecordMessage, Op: waOpRevoke, ChatJid: chat, SenderJid: chat, WaMessageID: "V1", Source: waSourceLive}
		if err := h.ob.Append([]whatsAppRecord{revoke}, history); err != nil {
			t.Fatal(err)
		}
		if state, has, _, _ := h.row(msgID); state != whatsAppMediaRowDone || has {
			t.Fatalf("history=%v: row after revoke: %s %v", history, state, has)
		}
		h.ackAll()
		if h.run() != 0 {
			t.Fatal("revoked media ran")
		}
		// A later copy of the message does not queue it again.
		h.addMedia("V1", waSourceHistory, h.now, []byte("x"))
		if _, has, _, _ := h.row(msgID); has {
			t.Fatal("a later copy re-queued revoked media")
		}
		// A revoke landing while a job runs: the job reports nothing.
		id2 := h.addMedia("V2", waSourceLive, h.now, []byte("y"))
		h.ackAll()
		jobs, _ := h.ob.MediaCandidates(h.now, waMediaDailyBytesPerLink, nil, whatsAppMediaCandidateLimit)
		if err := h.ob.Append([]whatsAppRecord{{Kind: waRecordMessage, Op: waOpRevoke, ChatJid: chat, SenderJid: chat, WaMessageID: "V2"}}, false); err != nil {
			t.Fatal(err)
		}
		before := len(h.outcomes())
		for _, j := range jobs {
			if j.MsgID == id2 {
				h.w.process(context.Background(), h.ob, j)
			}
		}
		if len(h.outcomes()) != before {
			t.Fatal("revoked mid-job, still reported")
		}
	}
}

// A sealed descriptor opens only under its own link and message id.
func TestWhatsAppMediaDescriptorAAD(t *testing.T) {
	withWhatsAppTestEnv(t)
	h := newMediaHarness(t, "lnk_media_aad")
	msgID := h.addMedia("A1", waSourceLive, h.now, []byte("x"))
	var sealed []byte
	if err := h.ob.db.QueryRow(`SELECT sealed FROM media WHERE msg_id = ?`, msgID).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if d, err := h.ob.openMedia(msgID, sealed); err != nil || d.WaMessageID != "A1" {
		t.Fatalf("own row does not open: %v", err)
	}
	if _, err := h.ob.openMedia("someOtherMessage", sealed); err == nil {
		t.Fatal("opened under another message id")
	}
	other := &whatsAppOutbox{linkID: "lnk_other", aead: h.ob.aead}
	if _, err := other.openMedia(msgID, sealed); err == nil {
		t.Fatal("opened under another link")
	}
	if bytes.Contains(sealed, []byte("0123456789abcdef")) || bytes.Contains(sealed, []byte("/v/A1")) {
		t.Fatal("descriptor stored in the clear")
	}
}

// A fetch for a message with no descriptor here is ignored and counted.
func TestWhatsAppMediaUnknownRequestCounted(t *testing.T) {
	withWhatsAppTestEnv(t)
	h := newMediaHarness(t, "lnk_media_req")
	h.w.request("nope", 2)
	if !strings.Contains(h.w.counts(), "unknownRequests=1") {
		t.Fatalf("counts = %s", h.w.counts())
	}
	if h.run() != 0 {
		t.Fatal("ran something")
	}
}

// A Rebase moves a queued message's media row with it.
func TestWhatsAppMediaRebaseMovesRow(t *testing.T) {
	withWhatsAppTestEnv(t)
	h := newMediaHarness(t, "lnk_media_rebase")
	msgID := h.addMedia("RB", waSourceLive, h.now, []byte("x"))
	var before, after int64
	_ = h.ob.db.QueryRow(`SELECT seq FROM media WHERE msg_id = ?`, msgID).Scan(&before)
	if _, err := h.ob.Rebase(before + 100); err != nil {
		t.Fatal(err)
	}
	_ = h.ob.db.QueryRow(`SELECT seq FROM media WHERE msg_id = ?`, msgID).Scan(&after)
	if after != before+101 {
		t.Fatalf("media seq %d → %d", before, after)
	}
}

// A grant's expiresAt: Unix milliseconds (what whatsapp-service sends), or an
// ISO string; anything else reads as unknown.
func TestWhatsAppMediaExpiresAtDecodes(t *testing.T) {
	for raw, want := range map[string]int64{
		`1800000000000`:              1800000000000,
		`"2027-01-15T08:00:00.000Z"`: time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC).UnixMilli(),
		`"soon"`:                     0,
		`null`:                       0,
		`{}`:                         0,
	} {
		var body struct {
			ExpiresAt whatsAppMediaExpiresAt `json:"expiresAt"`
		}
		if err := json.Unmarshal([]byte(`{"expiresAt":`+raw+`}`), &body); err != nil || int64(body.ExpiresAt) != want {
			t.Errorf("%s: %d %v, want %d", raw, body.ExpiresAt, err, want)
		}
	}
}

// The HTTP transport: the grant is a signed sync call with the contract body;
// answers and refusals decode as whatsapp-service sends them; the PUT sends
// exactly the granted headers and the bytes.
func TestWhatsAppMediaHTTPTransport(t *testing.T) {
	var gotBody map[string]any
	var gotSig string
	answers := []struct {
		status int
		body   string
		header string
	}{
		{200, `{"ok":true,"url":"https://storage.googleapis.com/u","objectName":"o","headers":{"Content-Type":"image/jpeg","x-goog-if-generation-match":"0","x-goog-content-length-range":"3,3"},"expiresAt":1800000000000}`, ""},
		{409, `{"code":"WHATSAPP_MEDIA_NOT_ELIGIBLE","message":"m","reason":"tooLarge"}`, ""},
		{409, `{"code":"WHATSAPP_MEDIA_DISABLED","message":"m"}`, ""},
		{404, `{"code":"WHATSAPP_MEDIA_MESSAGE_UNKNOWN","message":"m"}`, ""},
		{429, `{"code":"RATE_LIMITED"}`, "17"},
		{200, `{"ok":true,"url":"http://plain.example/u"}`, ""},
	}
	i := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		gotSig = r.Header.Get(whatsAppSyncHeaderSig)
		a := answers[i]
		i++
		if a.header != "" {
			w.Header().Set("Retry-After", a.header)
		}
		w.WriteHeader(a.status)
		_, _ = w.Write([]byte(a.body))
	}))
	defer srv.Close()
	t.Setenv("TERMINAL_SERVICE_URL", strings.Replace(srv.URL, "127.0.0.1", "localhost", 1))
	tr := newHTTPWhatsAppTransport(&Config{AgentID: "agent-1", CommandSecret: "secret"})
	req := whatsAppMediaGrantRequest{V: 1, LinkID: "lnk_1", Generation: 2, Kind: waSyncKindMediaGrant, ChatJid: "c", SenderJid: "s",
		WaMessageID: "w", Attempt: 1, Mimetype: "image/jpeg", Bytes: 3}

	res := tr.RequestMediaGrant(context.Background(), req)
	if res.Status != 200 || !res.OK || res.URL != "https://storage.googleapis.com/u" || res.ObjectName != "o" || res.ExpiresAt != 1800000000000 ||
		res.Headers["x-goog-content-length-range"] != "3,3" || classifyWhatsAppMediaGrant(res) != whatsAppGrantUpload {
		t.Fatalf("grant = %+v", res)
	}
	if gotBody["kind"] != "mediaGrant" || gotBody["linkId"] != "lnk_1" || gotBody["bytes"] != float64(3) || gotSig == "" {
		t.Fatalf("request body %v sig %q", gotBody, gotSig)
	}
	for _, want := range []whatsAppMediaGrantAction{whatsAppGrantTooLarge, whatsAppGrantDisabled, whatsAppGrantUnknown, whatsAppGrantRateLimited, whatsAppGrantRetry} {
		res := tr.RequestMediaGrant(context.Background(), req)
		if got := classifyWhatsAppMediaGrant(res); got != want {
			t.Fatalf("answer %d: action %d, want %d (%+v)", i, got, want, res)
		}
		if want == whatsAppGrantRateLimited && res.RetryAfter != 17*time.Second {
			t.Fatalf("Retry-After = %v", res.RetryAfter)
		}
	}

	var putHdr http.Header
	var putBody []byte
	put := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		putHdr, putBody = r.Header.Clone(), nil
		putBody, _ = io.ReadAll(r.Body)
		if r.Method != http.MethodPut {
			w.WriteHeader(405)
			return
		}
		w.WriteHeader(412)
	}))
	defer put.Close()
	status, err := tr.PutMedia(context.Background(), put.URL, map[string]string{"Content-Type": "image/jpeg",
		"x-goog-if-generation-match": "0", "x-goog-content-length-range": "3,3"}, []byte("abc"))
	if err != nil || status != 412 || string(putBody) != "abc" || putHdr.Get("X-Goog-If-Generation-Match") != "0" ||
		putHdr.Get("Content-Type") != "image/jpeg" || putHdr.Get("X-Goog-Content-Length-Range") != "3,3" ||
		putHdr.Get(whatsAppSyncHeaderSig) != "" {
		t.Fatalf("put: %d %v %q %v", status, err, putBody, putHdr)
	}
}

// A late or replayed fetch never lowers a row's attempt, and a refusal for an
// older attempt does not drop the descriptor a newer request still needs.
func TestWhatsAppMediaAttemptNeverMovesBack(t *testing.T) {
	withWhatsAppTestEnv(t)
	h := newMediaHarness(t, "lnk_media_attempt")
	msgID := h.addMedia("AT", waSourceLive, h.now, []byte("x"))
	h.w.request(msgID, 3)
	h.w.request(msgID, 2)
	if _, _, attempt, _ := h.row(msgID); attempt != 3 {
		t.Fatalf("attempt = %d, want 3", attempt)
	}
	if err := h.ob.DropMedia(msgID, 2); err != nil {
		t.Fatal(err)
	}
	if _, has, _, _ := h.row(msgID); !has {
		t.Fatal("an older attempt's refusal dropped the descriptor")
	}
	if err := h.ob.DeferMedia(msgID, 2, h.now.Add(time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	if _, _, _, nextAt := h.row(msgID); nextAt != 0 {
		t.Fatalf("an older attempt deferred the request: next_at %d", nextAt)
	}
	if err := h.ob.DropMedia(msgID, 3); err != nil {
		t.Fatal(err)
	}
	if _, has, _, _ := h.row(msgID); has {
		t.Fatal("descriptor kept")
	}
}

// A write the outbox refuses pauses the queue rather than picking the same
// row again at once.
func TestWhatsAppMediaStoreErrorPausesQueue(t *testing.T) {
	withWhatsAppTestEnv(t)
	fastMediaTimings(t)
	h := newMediaHarness(t, "lnk_media_storeerr")
	h.addMedia("SE", waSourceLive, h.now, []byte("x"))
	h.ackAll()
	jobs, err := h.ob.MediaCandidates(h.now, waMediaDailyBytesPerLink, nil, whatsAppMediaCandidateLimit)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("candidates %d %v", len(jobs), err)
	}
	h.ob.Close()
	h.w.settle(h.ob, jobs[0], waMediaOutcomeStored, 1, "")
	h.w.mu.Lock()
	paused := h.w.pausedUntil.After(h.now)
	h.w.mu.Unlock()
	if !paused {
		t.Fatal("queue not paused after a failed outcome write")
	}
}

// Network retries that run out while WhatsApp is disconnected defer the row
// instead of reporting failed.
func TestWhatsAppMediaOfflineDefersInsteadOfFailing(t *testing.T) {
	withWhatsAppTestEnv(t)
	fastMediaTimings(t)
	h := newMediaHarness(t, "lnk_media_offline")
	msgID := h.addMedia("OF", waSourceLive, h.now, []byte("x"))
	h.ackAll()
	h.w.client = func() whatsAppMediaClient { return nil } // WhatsApp dropped
	jobs, _ := h.ob.MediaCandidates(h.now, waMediaDailyBytesPerLink, nil, whatsAppMediaCandidateLimit)
	if len(jobs) != 1 {
		t.Fatalf("candidates = %d", len(jobs))
	}
	h.w.failOrDefer(h.ob, jobs[0], waErrMediaDownloadFailed)
	if recs := h.outcomes(); len(recs) != 0 {
		t.Fatalf("outcomes = %+v", recs)
	}
	if state, has, _, nextAt := h.row(msgID); state != whatsAppMediaRowQueued || !has || nextAt <= h.now.UnixMilli() {
		t.Fatalf("row: %s %v %d", state, has, nextAt)
	}
}

// The bounded media transport refuses a declared Content-Length above the
// request's limit and stops a body that runs past it; without a limit it
// passes through.
func TestWhatsAppBoundedMediaTransport(t *testing.T) {
	big := bytes.Repeat([]byte("z"), 4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chunked" {
			w.(http.Flusher).Flush() // no Content-Length
		}
		_, _ = w.Write(big)
	}))
	defer srv.Close()
	cl := &http.Client{Transport: whatsAppBoundedMediaTransport{base: http.DefaultTransport}}
	get := func(path string, limit int64) ([]byte, error) {
		ctx := context.Background()
		if limit > 0 {
			ctx = context.WithValue(ctx, whatsAppMediaDownloadLimitKey{}, limit)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
		resp, err := cl.Do(req)
		if err != nil {
			// A RoundTrip error would reach whatsmeow as a net.Error, which
			// it retries: the bound must fail on the body instead.
			t.Fatalf("%s: request failed: %v", path, err)
		}
		defer resp.Body.Close()
		return io.ReadAll(resp.Body)
	}
	for _, path := range []string{"/sized", "/chunked"} {
		if _, err := get(path, 100); !errors.Is(err, errWhatsAppMediaDownloadTooLarge) {
			t.Fatalf("%s over the limit: %v", path, err)
		}
		if data, err := get(path, int64(len(big))); err != nil || len(data) != len(big) {
			t.Fatalf("%s at the limit: %d %v", path, len(data), err)
		}
		if data, err := get(path, 0); err != nil || len(data) != len(big) {
			t.Fatalf("%s unbounded: %d %v", path, len(data), err)
		}
	}
	d := &whatsAppMediaDescriptor{Type: waTypeImage, FileLength: 1000}
	if got := whatsAppMediaDownloadLimit(d); got != 1032 {
		t.Fatalf("limit = %d", got)
	}
	d.FileLength = 0
	if got := whatsAppMediaDownloadLimit(d); got != waMediaImageMaxBytes+32 {
		t.Fatalf("limit without a length = %d", got)
	}
}

// A body over its bound is an integrity failure (the declared length lied),
// never buffered further or uploaded.
func TestWhatsAppMediaOversizedDownload(t *testing.T) {
	withWhatsAppTestEnv(t)
	fastMediaTimings(t)
	h := newMediaHarness(t, "lnk_media_oversize")
	h.addMedia("OV", waSourceLive, h.now, []byte("x"))
	h.ackAll()
	h.cli.fail = errWhatsAppMediaDownloadTooLarge
	h.run()
	h.oneOutcome(waMediaOutcomeFailed, waErrMediaIntegrityFailed)
	if h.cli.downloads != 1 || len(h.tr.puts) != 0 {
		t.Fatalf("downloads %d puts %d", h.cli.downloads, len(h.tr.puts))
	}
}

// A grant naming anything but Cloud Storage over https is not used.
func TestWhatsAppMediaUploadURLAllowed(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://storage.googleapis.com/b/o?X-Goog-Signature=s": true,
		"https://bucket.storage.googleapis.com/o":               true,
		"http://storage.googleapis.com/b/o":                     false,
		"https://storage.googleapis.com.evil.example/o":         false,
		"https://evilstorage.googleapis.com/o":                  false,
		"https://user:pw@storage.googleapis.com/o":              false,
		"https://example.com/o":                                 false,
		"":                                                      false,
	} {
		if got := whatsAppMediaUploadURLAllowed(raw); got != want {
			t.Errorf("%q: %v, want %v", raw, got, want)
		}
	}
}

// Logs never carry a URL's path or query (a CDN direct path with its
// signature, a signed upload URL).
func TestRedactWhatsAppLogURLs(t *testing.T) {
	in := `Failed to download media: Get "https://mmg.whatsapp.net/v/t62.7118-24/123_456.enc?ccb=11-4&oh=01_Q5Aa&oe=6789&hash=abc": EOF`
	out := redactWhatsAppLog(in)
	for _, leak := range []string{"/v/t62", "oh=01_Q5Aa", "hash=abc", "123_456"} {
		if strings.Contains(out, leak) {
			t.Fatalf("leaked %q in %q", leak, out)
		}
	}
	if !strings.Contains(out, "https://mmg.whatsapp.net/[path]") {
		t.Fatalf("host lost: %q", out)
	}
}

// The pick orders and filters in SQL and opens only what it returns: history
// newest first across the whole queue (not within a scan window), running rows
// skipped, rows over the budget left skipped for smaller ones; requests pass
// a spent budget.
func TestWhatsAppMediaCandidatesSQL(t *testing.T) {
	withWhatsAppTestEnv(t)
	h := newMediaHarness(t, "lnk_media_pick")
	var ids []string // oldest first
	for i := 0; i < 3*whatsAppMediaCandidateLimit; i++ {
		ids = append(ids, h.addMedia("H"+jsonInt(int64(i)), waSourceHistory, h.now.Add(-time.Duration(100-i)*time.Hour), []byte("x")))
	}
	big := h.addMedia("BIG", waSourceLive, h.now, bytes.Repeat([]byte("b"), 100))
	h.ackAll()
	pick := func(left int64, skip []string) []string {
		t.Helper()
		jobs, err := h.ob.MediaCandidates(h.now, left, skip, whatsAppMediaCandidateLimit)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, j := range jobs {
			if j.Desc == nil || j.Desc.WaMessageID == "" {
				t.Fatalf("job %s not opened", j.MsgID)
			}
			got = append(got, j.MsgID)
		}
		return got
	}
	newest := func(n int) []string {
		var out []string
		for i := len(ids) - 1; i >= 0 && len(out) < n; i-- {
			out = append(out, ids[i])
		}
		return out
	}
	want := append([]string{big}, newest(whatsAppMediaCandidateLimit-1)...)
	if got := pick(waMediaDailyBytesPerLink, nil); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("pick\n got %v\nwant %v", got, want)
	}
	// Running rows are skipped; the window moves on.
	if got := pick(waMediaDailyBytesPerLink, []string{big, ids[len(ids)-1]}); got[0] != ids[len(ids)-2] || len(got) != whatsAppMediaCandidateLimit {
		t.Fatalf("skip: %v", got)
	}
	// 50 bytes left: the 100-byte live row waits, the 1-byte rows go.
	if got := pick(50, nil); got[0] == big || len(got) != whatsAppMediaCandidateLimit {
		t.Fatalf("budget filter: %v", got)
	}
	// Spent: only a request.
	if got := pick(0, nil); len(got) != 0 {
		t.Fatalf("spent budget picked %v", got)
	}
	if found, _ := h.ob.RequestMedia(ids[0], 2); !found {
		t.Fatal("request not applied")
	}
	if got := pick(0, nil); len(got) != 1 || got[0] != ids[0] {
		t.Fatalf("request under a spent budget: %v", got)
	}
	// Each priority's query walks an index, never a sort of every queued row.
	for index, order := range map[string]string{"media_queue": "seq", "media_history": "wa_ts DESC, seq DESC"} {
		rows, err := h.ob.db.Query(`EXPLAIN QUERY PLAN SELECT msg_id, seq, attempt, sealed FROM media INDEXED BY `+index+`
			WHERE state = ? AND priority = ? AND sealed IS NOT NULL AND seq <= ? AND next_at <= ? AND msg_id NOT IN (?) AND bytes <= ?
			ORDER BY `+order+` LIMIT ?`, whatsAppMediaRowQueued, 2, 1<<40, 1<<40, "x", 1<<40, 8)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			_ = rows.Scan(&id, &parent, &notused, &detail)
			plan = append(plan, detail)
		}
		rows.Close()
		if p := strings.Join(plan, "; "); !strings.Contains(p, "USING INDEX media_") || strings.Contains(p, "TEMP B-TREE") {
			t.Fatalf("ORDER BY %s: plan %q", order, p)
		}
	}
}

// A media table from an earlier build (no wa_ts, no bytes) gains the columns
// on open; its rows read 0 and keep working.
func TestWhatsAppMediaSchemaMigrates(t *testing.T) {
	withWhatsAppTestEnv(t)
	const linkID = "lnk_media_migrate"
	dir, err := ensureWhatsAppLinkDir(linkID)
	if err != nil {
		t.Fatal(err)
	}
	old, err := sql.Open("sqlite", filepath.Join(dir, whatsAppOutboxDBName))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE media (msg_id TEXT PRIMARY KEY, seq INTEGER, priority INTEGER, state TEXT, attempt INTEGER, next_at INTEGER, sealed BLOB)`,
		`CREATE INDEX media_queue ON media (state, priority, seq)`,
		`INSERT INTO media VALUES ('tomb', 1, 1, 'done', 1, 0, NULL)`,
	} {
		if _, err := old.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	old.Close()
	h := newMediaHarness(t, linkID)
	var waTS, n int64
	if err := h.ob.db.QueryRow(`SELECT wa_ts, bytes FROM media WHERE msg_id = 'tomb'`).Scan(&waTS, &n); err != nil || waTS != 0 || n != 0 {
		t.Fatalf("old row: %d %d %v", waTS, n, err)
	}
	// Idempotent: a second pass adds nothing and fails on nothing.
	if err := ensureWhatsAppMediaSchema(h.ob.db); err != nil {
		t.Fatal(err)
	}
	id := h.addMedia("MG", waSourceHistory, h.now, []byte("abc"))
	if err := h.ob.db.QueryRow(`SELECT wa_ts, bytes FROM media WHERE msg_id = ?`, id).Scan(&waTS, &n); err != nil || waTS != h.now.Unix() || n != 3 {
		t.Fatalf("new row: %d %d %v", waTS, n, err)
	}
	h.ackAll()
	if h.run() != 1 {
		t.Fatal("migrated table does not run")
	}
}

// Downloads in flight never hold more than one capped video and one capped
// photo: a second large video waits for the first, a photo runs beside it.
func TestWhatsAppMediaMemoryBound(t *testing.T) {
	withWhatsAppTestEnv(t)
	fastMediaTimings(t)
	h := newMediaHarness(t, "lnk_media_memory")
	chat := "15550000002@s.whatsapp.net"
	add := func(id, typ, mimetype string, declared uint64) {
		t.Helper()
		data := []byte(id)
		sum := sha256.Sum256(data)
		h.cli.files["/v/"+id] = data
		rec := whatsAppRecord{Kind: waRecordMessage, Op: waOpNew, ChatJid: chat, SenderJid: chat, WaMessageID: id,
			WaTimestamp: h.now.UnixMilli(), Source: waSourceLive, Type: typ,
			Media: &whatsAppMedia{Mimetype: mimetype, Size: declared, Fetch: waMediaFetchAuto},
			MediaDescriptor: &whatsAppMediaDescriptor{DirectPath: "/v/" + id, MediaKey: []byte("0123456789abcdef0123456789abcdef"),
				FileSHA256: sum[:], FileLength: declared, Mimetype: mimetype, Type: typ, WaTimestamp: h.now.UnixMilli(),
				Source: waSourceLive, ChatJid: chat, SenderJid: chat, WaMessageID: id}}
		if err := h.ob.Append([]whatsAppRecord{rec}, false); err != nil {
			t.Fatal(err)
		}
	}
	add("V1", waTypeVideo, "video/mp4", waMediaVideoMaxBytes)
	add("V2", waTypeVideo, "video/mp4", waMediaVideoMaxBytes-1)
	add("P1", waTypeImage, "image/jpeg", waMediaImageMaxBytes)
	h.ackAll()
	h.cli.block = make(chan struct{})
	if n := h.w.fill(context.Background()); n != 2 {
		t.Fatalf("started %d", n)
	}
	h.w.mu.Lock()
	holding := h.w.holding
	h.w.mu.Unlock()
	if holding != whatsAppMediaMemoryBytes {
		t.Fatalf("holding %d, want one video and one photo (%d)", holding, int64(whatsAppMediaMemoryBytes))
	}
	close(h.cli.block)
	h.w.jobs.Wait()
	h.cli.mu.Lock()
	first := append([]string(nil), h.cli.started...)
	h.cli.mu.Unlock()
	if len(first) != 2 || !slices.Contains(first, "/v/V1") || !slices.Contains(first, "/v/P1") {
		t.Fatalf("first downloads %v, want V1 and P1", first)
	}
	// The second video starts once the first ended; nothing is held after.
	h.run()
	h.cli.mu.Lock()
	started := append([]string(nil), h.cli.started...)
	h.cli.mu.Unlock()
	if len(started) != 3 || started[2] != "/v/V2" {
		t.Fatalf("downloads %v", started)
	}
	if h.w.holding != 0 {
		t.Fatalf("holding %d after every job ended", h.w.holding)
	}
}

// The loop wakes when a pause or a backoff ends, not at the next idle poll.
func TestWhatsAppMediaWakesWhenPauseEnds(t *testing.T) {
	withWhatsAppTestEnv(t)
	fastMediaTimings(t)
	prevPoll, prevMin := whatsAppMediaIdlePoll, whatsAppMediaMinWake
	whatsAppMediaIdlePoll, whatsAppMediaMinWake = time.Hour, time.Millisecond
	t.Cleanup(func() { whatsAppMediaIdlePoll, whatsAppMediaMinWake = prevPoll, prevMin })

	h := newMediaHarness(t, "lnk_media_wake")
	if got := h.w.nextWake(); got != time.Hour {
		t.Fatalf("idle wake %v", got)
	}
	// A row's backoff, and a pause, each shorten the sleep to their end.
	msgID := h.addMedia("W1", waSourceLive, h.now, []byte("x"))
	if err := h.ob.DeferMedia(msgID, 1, h.now.Add(20*time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	if got := h.w.nextWake(); got != 20*time.Minute {
		t.Fatalf("backoff wake %v", got)
	}
	h.w.mu.Lock()
	h.w.pausedUntil = h.now.Add(5 * time.Minute)
	h.w.mu.Unlock()
	if got := h.w.nextWake(); got != 5*time.Minute {
		t.Fatalf("pause wake %v", got)
	}
	h.w.mu.Lock()
	h.w.pausedUntil = time.Time{}
	h.w.mu.Unlock()
	if err := h.ob.DeferMedia(msgID, 1, time.Time{}, nil); err != nil {
		t.Fatal(err)
	}

	// End to end on the real clock: a 429 with a short Retry-After is
	// retried when it ends, well inside the hour-long idle poll.
	h.w.now = time.Now
	h.ackAll()
	var grants int
	h.tr.grant = func(req whatsAppMediaGrantRequest) whatsAppMediaGrantResult {
		grants++
		if grants == 1 {
			return whatsAppMediaGrantResult{Status: 429, RetryAfter: 50 * time.Millisecond}
		}
		return okGrant(req)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.w.run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if state, _, _, _ := h.row(msgID); state == whatsAppMediaRowDone {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("not retried after the Retry-After pause")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	h.oneOutcome(waMediaOutcomeStored, "")
}

// A grant already expired (or about to) is asked for once more before the
// PUT; a second expiring grant (a clock that is off) is used anyway.
func TestWhatsAppMediaExpiringGrantIsRenewedOnce(t *testing.T) {
	for _, c := range []struct {
		name      string
		expiresAt []time.Duration // per grant, from now; 0 = unknown
		grants    int
	}{
		{"fresh", []time.Duration{15 * time.Minute}, 1},
		{"unknown expiry", []time.Duration{0}, 1},
		{"expired", []time.Duration{-time.Second, 15 * time.Minute}, 2},
		{"inside the margin", []time.Duration{whatsAppMediaGrantExpiryMargin / 2, 15 * time.Minute}, 2},
		{"expired twice", []time.Duration{-time.Second, -time.Second, 15 * time.Minute}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			withWhatsAppTestEnv(t)
			fastMediaTimings(t)
			h := newMediaHarness(t, "lnk_media_expiry")
			h.addMedia("E1", waSourceLive, h.now, []byte("x"))
			h.ackAll()
			n := 0
			h.tr.grant = func(req whatsAppMediaGrantRequest) whatsAppMediaGrantResult {
				g := okGrant(req)
				if d := c.expiresAt[min(n, len(c.expiresAt)-1)]; d != 0 {
					g.ExpiresAt = whatsAppMediaExpiresAt(h.now.Add(d).UnixMilli())
				}
				n++
				return g
			}
			h.run()
			if len(h.tr.grants) != c.grants || len(h.tr.puts) != 1 {
				t.Fatalf("grants %d puts %d", len(h.tr.grants), len(h.tr.puts))
			}
			h.oneOutcome(waMediaOutcomeStored, "")
		})
	}
}

// A 401 / 403 grant pauses the whole queue, as the uploader does, rather
// than asking again for every other row; the rows keep their descriptors.
func TestWhatsAppMediaAuthRefusalPausesQueue(t *testing.T) {
	withWhatsAppTestEnv(t)
	fastMediaTimings(t)
	h := newMediaHarness(t, "lnk_media_auth")
	ids := []string{
		h.addMedia("AU1", waSourceLive, h.now, []byte("1")),
		h.addMedia("AU2", waSourceLive, h.now, []byte("2")),
		h.addMedia("AU3", waSourceLive, h.now, []byte("3")),
	}
	h.ackAll()
	h.tr.grant = func(whatsAppMediaGrantRequest) whatsAppMediaGrantResult { return whatsAppMediaGrantResult{Status: 401} }
	h.run()
	if n := h.run(); n != 0 {
		t.Fatalf("started %d during the pause", n)
	}
	if len(h.tr.grants) != waMediaConcurrentDownloads {
		t.Fatalf("grants = %d, want only the first fill's", len(h.tr.grants))
	}
	for _, id := range ids {
		if state, has, _, _ := h.row(id); state != whatsAppMediaRowQueued || !has {
			t.Fatalf("row changed: %s %v", state, has)
		}
	}
	h.tr.grant = nil
	h.now = h.now.Add(whatsAppAuthPause + time.Second)
	h.run()
	h.run()
	if recs := h.outcomes(); len(recs) != 3 {
		t.Fatalf("after the pause: %d outcomes", len(recs))
	}
}

// A grant that succeeds after the other running job paused the queue leaves
// that pause (and a disabled pause's probe) in place.
func TestWhatsAppMediaGrantKeepsAnotherJobsPause(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refusal whatsAppMediaGrantResult
		pause   time.Duration
		// after is how many of the two rows left start once the pause ends.
		after int
	}{
		{"rate limited", whatsAppMediaGrantResult{Status: 429, RetryAfter: 10 * time.Minute}, 10 * time.Minute, 2},
		{"auth", whatsAppMediaGrantResult{Status: 401}, whatsAppAuthPause, 2},
		{"disabled", whatsAppMediaGrantResult{Status: 409, Code: waErrMediaDisabled}, whatsAppMediaDisabledPause, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withWhatsAppTestEnv(t)
			fastMediaTimings(t)
			h := newMediaHarness(t, "lnk_media_two_grants")
			for _, id := range []string{"TG1", "TG2", "TG3"} {
				h.addMedia(id, waSourceLive, h.now, []byte(id))
			}
			h.ackAll()
			paused := func() bool {
				h.w.mu.Lock()
				defer h.w.mu.Unlock()
				return h.w.pausedUntil.After(h.now)
			}
			var calls atomic.Int32
			h.tr.grant = func(req whatsAppMediaGrantRequest) whatsAppMediaGrantResult {
				if calls.Add(1) == 1 {
					return tc.refusal
				}
				// Answered only once the refusal has paused the queue.
				for end := time.Now().Add(10 * time.Second); !paused(); time.Sleep(time.Millisecond) {
					if time.Now().After(end) {
						t.Error("the refused grant never paused the queue")
						break
					}
				}
				return okGrant(req)
			}
			if n := h.run(); n != 2 {
				t.Fatalf("started %d, want 2", n)
			}
			h.oneOutcome(waMediaOutcomeStored, "")
			h.tr.grant = nil
			h.now = h.now.Add(tc.pause - time.Second)
			if n := h.run(); n != 0 {
				t.Fatalf("started %d during the pause", n)
			}
			h.now = h.now.Add(2 * time.Second)
			if n := h.run(); n != tc.after {
				t.Fatalf("after the pause, started %d, want %d", n, tc.after)
			}
		})
	}
}

// "Disconnect from cloud" marks the supervisor paused before the runners
// stop: no new network stage starts after the click, and the row stays
// queued, with no outcome, until the reconnect.
func TestWhatsAppMediaCloudPauseStopsNextStage(t *testing.T) {
	photo := []byte("photo")
	for _, tc := range []struct {
		name string
		// arrange makes the click land during a stage of the job.
		arrange                               func(h *mediaHarness, click func())
		started, grants, downloads, reuploads int
	}{
		{"before the job", func(_ *mediaHarness, click func()) { click() }, 0, 0, 0, 0},
		{"during the grant", func(h *mediaHarness, click func()) {
			h.tr.grant = func(req whatsAppMediaGrantRequest) whatsAppMediaGrantResult { click(); return okGrant(req) }
		}, 1, 1, 0, 0},
		{"during a grant that fails", func(h *mediaHarness, click func()) {
			h.tr.grant = func(whatsAppMediaGrantRequest) whatsAppMediaGrantResult {
				click()
				return whatsAppMediaGrantResult{Status: 503}
			}
		}, 1, 1, 0, 0},
		{"during the download", func(h *mediaHarness, click func()) {
			h.w.client = func() whatsAppMediaClient { return clickOnDownload{h.cli, click} }
		}, 1, 1, 1, 0},
		{"during a download that is gone", func(h *mediaHarness, click func()) {
			h.cli.gone["/v/CP1"] = true
			h.w.client = func() whatsAppMediaClient { return clickOnDownload{h.cli, click} }
		}, 1, 1, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withWhatsAppTestEnv(t)
			fastMediaTimings(t)
			h := newMediaHarness(t, "lnk_media_cloud_pause")
			var paused atomic.Bool
			h.w.cloudPaused = paused.Load
			id := h.addMedia("CP1", waSourceLive, h.now, photo)
			h.ackAll()
			tc.arrange(h, func() { paused.Store(true) })
			if n := h.run(); n != tc.started {
				t.Fatalf("started %d, want %d", n, tc.started)
			}
			if g, d, r := len(h.tr.grants), h.cli.downloads, h.cli.reuploads; g != tc.grants || d != tc.downloads || r != tc.reuploads || len(h.tr.puts) != 0 {
				t.Fatalf("grants=%d downloads=%d reuploads=%d puts=%d", g, d, r, len(h.tr.puts))
			}
			if recs := h.outcomes(); len(recs) != 0 {
				t.Fatalf("an outcome was reported while disconnected: %+v", recs)
			}
			if state, has, _, _ := h.row(id); state != whatsAppMediaRowQueued || !has {
				t.Fatalf("row = %q, descriptor %v; want it queued", state, has)
			}

			// Reconnected: the same row goes through.
			paused.Store(false)
			h.tr.grant = nil
			delete(h.cli.gone, "/v/CP1")
			h.w.client = func() whatsAppMediaClient { return h.cli }
			h.run()
			h.oneOutcome(waMediaOutcomeStored, "")
		})
	}
}

// clickOnDownload runs click while a download is in flight.
type clickOnDownload struct {
	*fakeMediaClient
	click func()
}

func (c clickOnDownload) DownloadMedia(ctx context.Context, d *whatsAppMediaDescriptor) ([]byte, error) {
	c.click()
	return c.fakeMediaClient.DownloadMedia(ctx, d)
}
