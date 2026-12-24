// whatsapp_supervisor.go — one whatsmeow client per WhatsApp link, and the
// link's lifecycle on this computer.
//
// A link is (linkId, generation). The cloud bumps the generation on every
// pairing, re-link and disconnect; every report this agent sends carries the
// generation it holds, and a 409 WHATSAPP_LINK_FENCED answer means the cloud
// moved on: the session is logged out and wiped, never retried. That is what
// keeps an old agent process from resurrecting a disconnected link.
//
// The outbox belongs to the LINK, not to a generation. A session that ends —
// WhatsApp removed the companion (once its queue drained), the cloud fenced
// the generation, a newer one superseded it, a pairing failed or was
// cancelled — wipes only its session store and leaves the link DORMANT: the
// outbox (rows still queued), its identity table (whatsapp_identity.go) and
// its key stay, so "Link again" uploads what was queued, under the new
// generation, and writes every person under the identity they already had
// (the cloud keeps the link's earlier messages). Only evidence that the link
// is over on this computer deletes them: an unlink, a reconcile that finds it
// unbound or disconnecting, a link start for a different link, or
// deregistration. A fence asks the cloud which it is (reconcileLoop).
//
// State mapping (local/documents/features/whatsapp/WHATSAPP_INTEGRATION.md "Link states"):
//
//	link start accepted             → pairing
//	PairSuccess                     → connecting
//	Connected                       → syncingHistory (history pending) / connected
//	initial history done / 10 min   → connected
//	LoggedOut                       → authExpired  (queue drained, then dormant; no retry)
//	StreamReplaced                  → error WHATSAPP_CONNECT_FAILING (session kept, no retry until restart)
//	TemporaryBan / banned logout    → error WHATSAPP_ACCOUNT_RESTRICTED (no retry)
//	ClientOutdated / 405            → error WHATSAPP_CLIENT_OUTDATED (no retry)
//	30 min failing to connect       → error WHATSAPP_CONNECT_FAILING (keeps retrying)
//
// Restart: links.json is loaded at boot, so a restart resumes every link
// without a cloud command (a dormant one stays dormant); GET
// /device/:agentId/whatsapp/links then reconciles (wipes a link the cloud no
// longer binds to this computer, finishes an unlink that was queued while the
// agent was down).
//
// Disconnect from cloud: while the user has the agent disconnected from the
// cloud (cfg.OfflineMode, the tray toggle) the supervisor is paused — no
// client runs and nothing is posted; links.json keeps every link so a
// reconnect resumes them.
//
// Drain and shutdown: a WhatsApp link registers NO drain work source — it
// must never hold up an agent update. (A confirmed send in flight does, for
// at most one send and its report: its Pub/Sub callback is counted as
// operational work, whatsapp_commands.go.) Shutdown disconnects the clients,
// flushes what the deadline allows and leaves the session and the unflushed
// outbox on disk for the next start.
//
// Media: each link's media worker (whatsapp_media.go) runs beside its
// upload, heartbeat and names loops, is kicked after every ack (a message the
// cloud now holds may be fetched), receives events.MediaRetry, and runs
// __whatsapp_media_fetch__. A live or history revoke takes the target's
// descriptor off in the outbox transaction that queues it
// (writeMediaForRecordTx).
//
// Sends: a confirmed text (whatsapp_send.go) goes out at most once per
// proposal, decided by the link's durable send ledger, and its result is
// reported under the generation of the runner holding the link.
package main

import (
	"context"
	"errors"
	"math/rand/v2"
	"strconv"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// Persisted states and codes — pinned against shared-constants by
// whatsapp_contract_test.go.
const (
	waStatePairingRequired = "pairingRequired"
	waStatePairing         = "pairing"
	waStateConnecting      = "connecting"
	waStateSyncingHistory  = "syncingHistory"
	waStateConnected       = "connected"
	waStateAuthExpired     = "authExpired"
	waStateDisconnecting   = "disconnecting"
	waStateError           = "error"

	waErrAccountRestricted        = "WHATSAPP_ACCOUNT_RESTRICTED"
	waErrConnectFailing           = "WHATSAPP_CONNECT_FAILING"
	waErrClientOutdated           = "WHATSAPP_CLIENT_OUTDATED"
	waErrSecureStorageUnavailable = "WHATSAPP_SECURE_STORAGE_UNAVAILABLE"
	waErrLinkFenced               = "WHATSAPP_LINK_FENCED"

	waSyncKindState      = "state"
	waSyncKindHeartbeat  = "heartbeat"
	waSyncKindPairing    = "pairing"
	waSyncKindBatch      = "batch"
	waSyncKindAck        = "ack"
	waSyncKindSendResult = "sendResult"
	waAckUnlink          = "unlink"

	waPairQR        = "qr"
	waPairPhoneCode = "phoneCode"
)

// Timings. Vars so tests run them fast.
var (
	whatsAppHeartbeatInterval   = 60 * time.Second
	whatsAppHistoryQuiet        = 10 * time.Minute
	whatsAppConnectFailingAfter = 30 * time.Minute
	whatsAppConnectBackoffMin   = 1 * time.Second
	whatsAppConnectBackoffMax   = 5 * time.Minute
	whatsAppUploadBackoffMin    = 2 * time.Second
	whatsAppUploadBackoffMax    = 5 * time.Minute
	// A safety net only: every append wakes the uploader directly.
	whatsAppUploadIdlePoll    = 30 * time.Second
	whatsAppAuthPause         = 60 * time.Second
	whatsAppPairingPayloadTTL = 2 * time.Minute
	whatsAppLogoutTimeout     = 15 * time.Second
	whatsAppControlAttempts   = 6
	whatsAppAckAttempts       = 12
	whatsAppReconcileRetry    = 5 * time.Minute
	whatsAppUpdateDrainFlush  = 10 * time.Second
	// One auth-expiry drain round: the retry loop below re-arms it until
	// the outbox is empty.
	whatsAppAuthFlushTimeout = 2 * time.Minute
	// How often a history chunk held at the outbox caps retries its append.
	whatsAppHistoryRoomPoll = 2 * time.Second
	// Backoff for reopening a link whose stores could not be opened at
	// resume (a locked credential store, a held file).
	whatsAppResumeRetryMin = 30 * time.Second
	whatsAppResumeRetryMax = 10 * time.Minute
	// How often the cloud is asked about dormant links (dormantRecheckLoop).
	whatsAppDormantRecheck = time.Hour
)

// backoffWithJitter doubles from min to max and adds up to 50% jitter.
func backoffWithJitter(attempt int, minD, maxD time.Duration) time.Duration {
	d := minD
	for i := 0; i < attempt && d < maxD; i++ {
		d *= 2
	}
	if d > maxD {
		d = maxD
	}
	return d + time.Duration(rand.Int64N(int64(d)/2+1))
}

/* --------------------------------------------------------------------------
   Supervisor
   -------------------------------------------------------------------------- */

type whatsAppSupervisor struct {
	mu        sync.Mutex
	transport whatsAppTransport
	ctx       context.Context
	cancel    context.CancelFunc
	links     map[string]*whatsAppLinkRunner
	started   bool
	stopped   bool
	// lifecycleMu serializes the link lifecycle: link start, cancel, unlink,
	// reconcile, wipe and cloud pause/resume. Each is a check followed by a
	// wipe/open and a map change; two interleaved could both see no runner,
	// pair two clients on the same stores and leave one untracked. Commands
	// arrive on concurrent Pub/Sub callbacks, so this lock is what keeps
	// "one link per computer" true. Wipes queued on other goroutines
	// (fence, pairing failure, authExpired) take it too: an asynchronous
	// wipe must never interleave with a re-link for the same link.
	// Never taken under mu.
	lifecycleMu sync.Mutex
	// paused: the user disconnected this agent from the cloud. pausedLinks
	// are the links held at the pause; persist keeps them in links.json.
	paused      bool
	pausedLinks []whatsAppLocalLink
	// pendingWipes are links whose deregistration cleanup failed; persist
	// keeps them in links.json (PendingWipe) so the next start retries.
	pendingWipes []whatsAppLocalLink
	// discardsInFlight counts wipes in flight (under mu), so shutdown never
	// exits halfway through deleting a session (key gone, directory still
	// there). A counter, not a WaitGroup: a fenced flush can start a discard
	// while shutdown is already waiting, and WaitGroup forbids Add then.
	discardsInFlight int
	// runnersStopped closes once every runner the last ShutdownAll stopped
	// has finished stopping. On its deadline paths shutdown returns with them
	// still going (the process exits next); a test waits on it before
	// tearing anything down under them.
	runnersStopped chan struct{}
	// sendLocks serializes the sends of one proposal (whatsapp_send.go).
	sendLocks whatsAppSendLocks
}

var globalWhatsAppSupervisor = &whatsAppSupervisor{}

// startWhatsAppSupervisor loads every local link and reconciles with the
// cloud. Safe to call once; later calls are no-ops. An agent that boots
// disconnected from the cloud starts paused: nothing runs until the user
// reconnects (followWhatsAppCloudConnection).
func startWhatsAppSupervisor(cfg *Config) {
	globalWhatsAppSupervisor.startWith(newHTTPWhatsAppTransport(cfg), IsOffline())
}

func (s *whatsAppSupervisor) start(transport whatsAppTransport) {
	s.startWith(transport, false)
}

func (s *whatsAppSupervisor) startWith(transport whatsAppTransport, paused bool) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.mu.Lock()
	if s.started || s.stopped {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.transport = transport
	s.ctx, s.cancel = context.WithCancel(context.Background())
	if s.links == nil {
		s.links = map[string]*whatsAppLinkRunner{}
	}
	s.mu.Unlock()

	local, err := loadWhatsAppLocalLinks()
	if err != nil {
		logWhatsApp("-", "links.json unreadable: "+err.Error())
	}
	local, hadPending := s.retryPendingWipes(local)
	// The interval is read here, on the starting goroutine: the loop never
	// reads the package var (tests change it), so nothing races its restore.
	go s.dormantRecheckLoop(whatsAppDormantRecheck) // skips its ticks while paused
	if paused {
		s.mu.Lock()
		s.paused, s.pausedLinks = true, local
		s.mu.Unlock()
		if hadPending {
			s.persist()
		}
		logWhatsApp("-", "disconnected from cloud; links paused")
		return
	}
	for _, l := range local {
		s.resume(l)
	}
	if hadPending {
		s.persist()
	}
	go s.reconcileLoop()
}

// retryPendingWipes finishes deregistration cleanups an earlier run could
// not complete. It returns the links still to resume; a pending-wipe link
// never is (its registration is gone). Cleanups that fail again stay in
// s.pendingWipes for the next start.
func (s *whatsAppSupervisor) retryPendingWipes(local []whatsAppLocalLink) (live []whatsAppLocalLink, hadPending bool) {
	var pending []whatsAppLocalLink
	for _, l := range local {
		if !l.PendingWipe {
			live = append(live, l)
			continue
		}
		hadPending = true
		if err := deleteWhatsAppLinkSecrets(l.LinkID); err != nil {
			logWhatsApp(l.LinkID, "deregistration cleanup failed again: "+err.Error())
			pending = append(pending, l)
		}
	}
	s.mu.Lock()
	s.pendingWipes = pending
	s.mu.Unlock()
	return live, hadPending
}

// followWhatsAppCloudConnection pauses or resumes the supervisor to match the
// tray's "Disconnect from cloud" state. It reads IsOffline() under the
// lifecycle lock, so toggles racing each other still settle on the last one.
func followWhatsAppCloudConnection() {
	s := globalWhatsAppSupervisor
	if IsOffline() {
		// The tray already reports Disconnected: stop new uploads,
		// heartbeats and state reports at once, even if a reconcile holds
		// the lifecycle lock across its HTTP fetch. The full stop below
		// follows once the lock is free.
		s.requestCloudPause()
	}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.setCloudConnectedLocked(!IsOffline())
}

// requestCloudPause marks the supervisor paused without the lifecycle lock,
// so posts stop even while a reconcile holds it across its fetch. It moves
// no runners: setCloudConnectedLocked completes the stop once the lock is
// free. Safe to call from the tray loop: it never blocks on the network.
func (s *whatsAppSupervisor) requestCloudPause() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started || s.stopped || s.paused {
		return
	}
	s.paused = true
}

func (s *whatsAppSupervisor) setCloudConnected(connected bool) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.setCloudConnectedLocked(connected)
}

// setCloudConnectedLocked: disconnected stops every client and its loops (no
// logout, no wipe, no flush — nothing may leave the computer); connected
// resumes the paused links and reconciles. Caller holds lifecycleMu.
func (s *whatsAppSupervisor) setCloudConnectedLocked(connected bool) {
	s.mu.Lock()
	// An eagerly paused disconnect (requestCloudPause ran while a reconcile
	// held this lock) still owes the full stop below: its runners are held,
	// so paused alone must not trip the early return.
	if !s.started || s.stopped || (s.paused == !connected && (connected || len(s.links) == 0)) {
		s.mu.Unlock()
		return
	}
	if !connected {
		s.paused = true
		// Move the runners into pausedLinks in this one critical section
		// (mu before the runner's lock, as in persist): a persist from a
		// client event racing the pause must see each link as a runner or
		// as paused, never as neither, or it writes a links.json that
		// forgets the link.
		runners := make([]*whatsAppLinkRunner, 0, len(s.links))
		held := make([]whatsAppLocalLink, 0, len(s.links))
		for _, r := range s.links {
			runners = append(runners, r)
			held = append(held, r.localLink())
		}
		s.links = map[string]*whatsAppLinkRunner{}
		s.pausedLinks = held
		s.mu.Unlock()
		for _, r := range runners {
			r.stop(false)
			_ = r.closeStores()
		}
		logWhatsApp("-", "disconnected from cloud; links paused")
		return
	}
	s.paused = false
	local := append([]whatsAppLocalLink(nil), s.pausedLinks...)
	for _, r := range s.links {
		// Still running after an eager pause: its media queue sat idle.
		r.kickMedia()
	}
	s.mu.Unlock()
	logWhatsApp("-", "reconnected to cloud; resuming links")
	for _, l := range local {
		// An eager pause may still hold this link's runner (its full stop
		// is queued behind a reconcile): never pair a second client over it.
		if s.runner(l.LinkID) != nil {
			continue
		}
		s.resume(l)
	}
	s.mu.Lock()
	s.pausedLinks = nil
	s.mu.Unlock()
	go s.reconcileLoop()
}

func (s *whatsAppSupervisor) isPaused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paused
}

// stopping reports that ShutdownAll started: background retries must hand
// the runners over instead of racing it.
func (s *whatsAppSupervisor) stopping() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

func (s *whatsAppSupervisor) runner(linkID string) *whatsAppLinkRunner {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.links[linkID]
}

// persistMu makes "snapshot the map, write links.json" one step: two
// interleaved persists could otherwise land an older snapshot last and re-list
// a link a concurrent wipe just removed.
var whatsAppPersistMu sync.Mutex

func (s *whatsAppSupervisor) persist() {
	whatsAppPersistMu.Lock()
	defer whatsAppPersistMu.Unlock()
	s.mu.Lock()
	out := make([]whatsAppLocalLink, 0, len(s.links)+len(s.pausedLinks))
	for _, r := range s.links {
		out = append(out, r.localLink())
	}
	for _, l := range s.pausedLinks {
		if _, running := s.links[l.LinkID]; !running {
			out = append(out, l)
		}
	}
	out = append(out, s.pendingWipes...)
	s.mu.Unlock()
	if err := saveWhatsAppLocalLinks(out); err != nil {
		logWhatsApp("-", "links.json not saved: "+err.Error())
	}
}

// dormantRecheckLoop asks the cloud about dormant links every
// whatsAppDormantRecheck while this computer holds one. A dormant link sends
// nothing, so it never draws the 409 that kicks a reconcile: without this,
// whatever the cloud does to it - an erase, the access sweep disconnecting a
// removed member's link, a re-link that moved to another computer - would
// reach this computer only at the next agent start, and the link's outbox,
// identity table and key would stay on disk until then. One signed GET per
// tick, and none at all while no link is dormant.
func (s *whatsAppSupervisor) dormantRecheckLoop(every time.Duration) {
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(every):
		}
		if s.isPaused() || !s.holdsDormantLink() {
			continue
		}
		s.reconcileOnce()
	}
}

// holdsDormantLink reports whether any link here is dormant.
func (s *whatsAppSupervisor) holdsDormantLink() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.links {
		if r.isDormant() {
			return true
		}
	}
	return false
}

// reconcileLoop asks the cloud which link this computer should hold and
// retries until it has an answer.
func (s *whatsAppSupervisor) reconcileLoop() {
	for {
		if s.isPaused() || s.reconcileOnce() {
			return
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(whatsAppReconcileRetry):
		}
	}
}

func (s *whatsAppSupervisor) reconcileOnce() bool {
	// The fetch is network I/O with a 30 s timeout: never hold the lifecycle
	// lock across it, or a Disconnect waits behind it while uploads keep
	// leaving. Only the mutation step below needs the lock.
	s.lifecycleMu.Lock()
	if s.isPaused() {
		s.lifecycleMu.Unlock()
		return true // the reconnect starts a fresh reconcile
	}
	// Snapshot which links (and generations) predate the fetch: a link
	// start that completes while BoundLinks is in flight is absent from
	// the response through no fault of its own, and the stale response
	// must not act on it.
	s.mu.Lock()
	ctx := s.ctx
	pre := make(map[string]int64, len(s.links))
	for id, r := range s.links {
		pre[id] = r.generationNow()
	}
	s.mu.Unlock()
	s.lifecycleMu.Unlock()
	bound, status, err := s.transport.BoundLinks(ctx)
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.isPaused() {
		return true // disconnected mid-fetch: skip mutations; the reconnect reconciles
	}
	if err != nil {
		if status == 401 || status == 403 || status == 404 {
			return true // unregistered / revoked: nothing to reconcile against
		}
		return false
	}
	byID := map[string]whatsAppBoundLink{}
	for _, b := range bound {
		byID[b.LinkID] = b
	}
	s.mu.Lock()
	held := make([]*whatsAppLinkRunner, 0, len(s.links))
	for _, r := range s.links {
		held = append(held, r)
	}
	s.mu.Unlock()
	staleResponse := false
	for _, r := range held {
		if gen, ok := pre[r.linkID]; !ok || gen != r.generationNow() {
			// Created or re-linked while the fetch was in flight: the
			// response predates it. Leave it alone; the retry below
			// reconciles it against a fresh response.
			r.log("reconcile response predates this link; will reconcile again")
			staleResponse = true
			delete(byID, r.linkID)
			continue
		}
		b, ok := byID[r.linkID]
		switch {
		case !ok:
			r.log("not bound to this computer any more; wiping")
			s.discard(r, true)
		case b.State == waStateDisconnecting:
			s.unlinkLocked(r.linkID, b.Generation)
		case b.Generation > r.generationNow():
			// A re-pair of this same link: its session is over, its queue
			// and identities are the next generation's.
			if !r.isDormant() {
				r.log("superseded by a newer generation; keeping its outbox for the link start")
				s.retire(r, true)
			}
		}
		delete(byID, r.linkID)
	}
	if staleResponse {
		return false
	}
	// A disconnect queued for a link this agent no longer holds locally: the
	// local cleanup is already done, so confirm it — but only once the
	// cleanup actually succeeded, or the ack strands session material.
	for _, b := range byID {
		if b.State == waStateDisconnecting && validWhatsAppLinkID(b.LinkID) {
			if err := deleteWhatsAppLinkSecrets(b.LinkID); err != nil {
				logWhatsApp(b.LinkID, "reconcile cleanup failed; unlink replay will retry")
				continue
			}
			go s.sendAck(b.LinkID, b.Generation)
		}
	}
	return true
}

// resume restarts a link from links.json. The caller holds lifecycleMu.
//
// A link whose stores cannot be opened now — a locked or unavailable
// credential store, a file another process holds — is NOT wiped: that would
// turn a passing condition into a lost session and lost queued messages. It
// stays held (in s.links, so links.json keeps it and unlink, re-link,
// reconcile and deregistration still reach it) while retryResume reopens it
// with backoff.
func (s *whatsAppSupervisor) resume(l whatsAppLocalLink) {
	r := s.newRunner(l.LinkID, l.WorkspaceID, l.Generation)
	r.state = l.State
	r.historyComplete = l.HistoryComplete
	if l.Dormant {
		// Nothing to open or connect: held, so a link start, unlink,
		// reconcile or deregistration still reaches its files.
		r.stopped, r.dormant = true, true
		r.cancel()
		s.mu.Lock()
		s.links[r.linkID] = r
		s.mu.Unlock()
		return
	}
	if err := r.open(false); err != nil {
		r.log("resume failed; keeping the link and retrying: " + err.Error())
		s.mu.Lock()
		s.links[r.linkID] = r
		s.mu.Unlock()
		go s.retryResume(r, l)
		return
	}
	s.finishResume(r, l)
}

// retryResume reopens a held link's stores with backoff until they open or
// the runner is let go (unlinked, re-linked, wiped, paused, shut down).
func (s *whatsAppSupervisor) retryResume(r *whatsAppLinkRunner, l whatsAppLocalLink) {
	for attempt := 0; ; attempt++ {
		select {
		case <-r.ctx.Done():
			return
		case <-time.After(backoffWithJitter(attempt, whatsAppResumeRetryMin, whatsAppResumeRetryMax)):
		}
		s.lifecycleMu.Lock()
		if r.ctx.Err() != nil || s.stopping() || s.runner(r.linkID) != r {
			s.lifecycleMu.Unlock()
			return
		}
		if s.isPaused() {
			// An eager cloud pause: its full stop is queued and cancels this
			// runner; nothing may connect meanwhile.
			s.lifecycleMu.Unlock()
			continue
		}
		err := r.open(false)
		if err == nil {
			if r.ctx.Err() != nil || s.stopping() {
				// Shut down while opening: shutdown owns the runner and its
				// stores now; nothing starts.
				s.lifecycleMu.Unlock()
				return
			}
			s.finishResume(r, l)
		}
		s.lifecycleMu.Unlock()
		if err == nil {
			r.log("resumed")
			return
		}
		r.log("resume failed again: " + err.Error())
	}
}

// finishResume continues a resume whose stores are open. The caller holds
// lifecycleMu.
func (s *whatsAppSupervisor) finishResume(r *whatsAppLinkRunner, l whatsAppLocalLink) {
	if !r.client.HasSession() {
		// No paired identity: either the agent stopped mid-pairing (the QR
		// died with it) or the store was lost. Neither can continue here.
		next := waStateAuthExpired
		if l.State == waStatePairing || l.State == waStatePairingRequired {
			next = waStatePairingRequired
		}
		s.mu.Lock()
		s.links[r.linkID] = r
		s.mu.Unlock()
		if depth, _ := r.outboxDepth(); depth > 0 {
			// A drain a pause or shutdown cut short, or rows a re-link
			// carried over before its pairing finished: they still upload
			// under this generation before the link goes dormant.
			r.endSession(next)
			return
		}
		r.setState(next, "")
		r.reportState(nil)
		s.retire(r, false)
		return
	}
	s.mu.Lock()
	s.links[r.linkID] = r
	s.mu.Unlock()
	r.startLoops()
	if r.terminalError == "" {
		go r.connectLoop()
	}
}

func (s *whatsAppSupervisor) newRunner(linkID, workspaceID string, generation int64) *whatsAppLinkRunner {
	ctx, cancel := context.WithCancel(s.ctx)
	r := &whatsAppLinkRunner{
		sup: s, linkID: linkID, workspaceID: workspaceID, generation: generation,
		ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), namesWake: make(chan struct{}, 1), seenChats: map[string]bool{},
		state: waStatePairing,
	}
	r.media = r.newMediaWorker()
	return r
}

// newMediaWorker builds the link's media worker over the runner's stores,
// client and transport, each read when used: the stores close and reopen
// under it.
func (r *whatsAppLinkRunner) newMediaWorker() *whatsAppMediaWorker {
	w := newWhatsAppMediaWorker(r.linkID)
	w.outbox = func() *whatsAppOutbox {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.outbox
	}
	w.client = func() whatsAppMediaClient {
		r.mu.Lock()
		defer r.mu.Unlock()
		if mc, ok := r.client.(whatsAppMediaClient); ok && r.client != nil && r.client.IsLoggedIn() {
			return mc
		}
		return nil
	}
	w.transport = func() whatsAppMediaTransport {
		if t, ok := r.sup.transport.(whatsAppMediaTransport); ok {
			return t
		}
		return nil
	}
	w.generation = r.generationNow
	w.fence = r.fence
	w.kickUploader = r.kickUploader
	w.cloudPaused = r.sup.isPaused
	return w
}

// kickMedia wakes the media worker.
func (r *whatsAppLinkRunner) kickMedia() {
	if r.media != nil {
		r.media.kick()
	}
}

// mediaLoop runs the link's media queue until the runner stops.
func (r *whatsAppLinkRunner) mediaLoop() {
	if r.media != nil {
		r.media.run(r.ctx)
	}
}

// discard stops a runner and deletes everything it had on this computer:
// the link is over here. logout=true first removes the companion from the
// phone's Linked devices. The caller holds lifecycleMu. It reports whether
// the local session material (outbox key, session directory) is actually
// gone: callers that confirm to the cloud must withhold their ack until it is.
func (s *whatsAppSupervisor) discard(r *whatsAppLinkRunner, logout bool) error {
	s.trackDiscard(1)
	defer s.trackDiscard(-1)
	return s.discardNow(r, logout)
}

// retire ends a runner's SESSION and leaves its link dormant: the session
// store is wiped, the outbox, identity table and key stay for the next
// generation (see the top of this file). logout=true first removes the
// companion from the phone's Linked devices. The caller holds lifecycleMu.
// A runner that is no longer the link's (a re-link replaced it, or a discard
// removed it, while this was queued) is left alone: its link's files belong
// to the newer runner, or are gone. Reports whether it retired the runner.
func (s *whatsAppSupervisor) retire(r *whatsAppLinkRunner, logout bool) bool {
	s.mu.Lock()
	owned := s.links[r.linkID] == r
	s.mu.Unlock()
	if !owned {
		r.stop(logout)
		_ = r.closeStores()
		r.log("retire skipped: the link moved on while this was queued")
		return false
	}
	s.makeDormant(r, logout)
	return true
}

// makeDormant is retire without the ownership check, for a runner the caller
// is placing as the link's: a link start whose stores did not open. The
// caller holds lifecycleMu.
func (s *whatsAppSupervisor) makeDormant(r *whatsAppLinkRunner, logout bool) {
	r.stop(logout)
	_ = r.closeStores()
	if err := wipeWhatsAppSessionFiles(r.linkID); err != nil {
		// Harmless to leave: the next link start wipes it again before it
		// pairs, and refuses to pair over a session it finds.
		r.log("session store not deleted: " + err.Error())
	}
	r.mu.Lock()
	r.dormant = true
	r.mu.Unlock()
	s.mu.Lock()
	s.links[r.linkID] = r
	s.mu.Unlock()
	s.persist()
	r.log("session ended; the link's outbox is kept for a re-link")
}

// retireAsync is retire on its own goroutine, for the runner's own loops (a
// fence, a pairing failure). The in-flight count is taken BEFORE the
// goroutine starts, so a shutdown that is already waiting cannot miss it.
// The goroutine takes lifecycleMu: it must not run while a link start pairs
// the next generation, and retire's ownership check then spares the new
// runner. reconcile=true then asks the cloud whether the link still exists
// here: a fence says this generation is over, not why — a re-link keeps the
// outbox, a disconnect, an erasure or a move to another computer wipes it.
func (s *whatsAppSupervisor) retireAsync(r *whatsAppLinkRunner, logout, reconcile bool) {
	s.trackDiscard(1)
	go func() {
		defer s.trackDiscard(-1)
		s.lifecycleMu.Lock()
		retired := s.retire(r, logout)
		s.lifecycleMu.Unlock()
		if retired && reconcile && !s.stopping() && !s.isPaused() {
			go s.reconcileLoop()
		}
	}()
}

func (s *whatsAppSupervisor) trackDiscard(delta int) {
	s.mu.Lock()
	s.discardsInFlight += delta
	s.mu.Unlock()
}

// discardNow is the destructive half of discard. The caller holds
// lifecycleMu, so a wipe queued before a re-link runs either fully before
// the link start or fully after it — never through it. In the "after" case
// s.links already points at the new generation's runner, and the key, the
// directory and the map entry belong to it: deleting them would wipe the
// just-paired session, so they are left alone.
func (s *whatsAppSupervisor) discardNow(r *whatsAppLinkRunner, logout bool) error {
	r.stop(logout)
	_ = r.closeStores()
	s.mu.Lock()
	if current := s.links[r.linkID]; current != nil && current != r {
		s.mu.Unlock()
		r.log("wipe skipped: the link was relinked while this wipe was queued")
		return nil
	}
	s.mu.Unlock()
	keyErr := deleteWhatsAppOutboxKey(r.linkID)
	if keyErr != nil {
		r.log("outbox key not deleted: " + keyErr.Error())
	}
	dirErr := wipeWhatsAppLinkDir(r.linkID)
	if dirErr != nil {
		r.log("session directory not deleted: " + dirErr.Error())
	}
	err := errors.Join(keyErr, dirErr)
	s.mu.Lock()
	if s.links[r.linkID] == r {
		delete(s.links, r.linkID)
	}
	kept := s.pausedLinks[:0]
	for _, l := range s.pausedLinks {
		if l.LinkID != r.linkID {
			kept = append(kept, l)
		}
	}
	s.pausedLinks = kept
	if err != nil {
		// The runner is gone, so links.json keeps the link marked
		// PendingWipe and the next start retries the cleanup: an
		// asynchronous wipe (fence, pairing failure) has no caller that
		// would retry it.
		s.forgetPendingWipeLocked(r.linkID)
		l := r.localLink()
		l.PendingWipe = true
		s.pendingWipes = append(s.pendingWipes, l)
	}
	s.mu.Unlock()
	s.persist()
	return err
}

// forgetPendingWipeLocked drops a link's pending-wipe entry. The caller
// holds mu.
func (s *whatsAppSupervisor) forgetPendingWipeLocked(linkID string) {
	kept := s.pendingWipes[:0]
	for _, l := range s.pendingWipes {
		if l.LinkID != linkID {
			kept = append(kept, l)
		}
	}
	s.pendingWipes = kept
}

// dropPendingWipe forgets a pending wipe a replayed cleanup just finished and
// reports whether there was one.
func (s *whatsAppSupervisor) dropPendingWipe(linkID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := len(s.pendingWipes)
	s.forgetPendingWipeLocked(linkID)
	return len(s.pendingWipes) != before
}

// deleteWhatsAppLinkSecrets removes a link's local session material without
// a runner: the outbox key and the session directory. Absent material is
// success; anything else fails so the caller can withhold its ack until a
// replay retries the cleanup.
func deleteWhatsAppLinkSecrets(linkID string) error {
	return errors.Join(deleteWhatsAppOutboxKey(linkID), wipeWhatsAppLinkDir(linkID))
}

/* --------------------------------------------------------------------------
   Commands (whatsapp_commands.go parses and calls these)
   -------------------------------------------------------------------------- */

type whatsAppLinkStartParams struct {
	LinkID      string `json:"linkId"`
	Generation  int64  `json:"generation"`
	WorkspaceID string `json:"workspaceID"`
	Method      string `json:"method"`
	BrowserPub  string `json:"browserPub"`
	PhoneNumber string `json:"phoneNumber,omitempty"`
	// LastAckedSeq is the cloud's replay watermark for the link when this
	// generation began (absent from an older whatsapp-service: 0). The new
	// generation's sequence starts above it.
	LastAckedSeq int64 `json:"lastAckedSeq,omitempty"`
}

// linkStart begins pairing a (new or re-linked) generation. Any older
// session of the same link is logged out and its session store wiped first:
// a re-link always pairs fresh. Its outbox, identity table and key are
// CARRIED OVER: rows an expired session never delivered upload under the new
// generation (records are keyed without the generation, so a row the cloud
// already has collapses), and every person keeps the identity the cloud
// already stores them under. Serialized with every other lifecycle step
// (lifecycleMu).
//
// retry is true only when the supervisor is paused. On reconnect the Pub/Sub
// loop can deliver a queued start before the resume clears the pause; acking
// it then would lose it, because reconciliation never recreates a pairing
// this computer holds no runner for. It is also true once shutdown began, so
// the start is redelivered to the next boot. Every other outcome is final.
func (s *whatsAppSupervisor) linkStart(p whatsAppLinkStartParams) (retry bool) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.isPaused() {
		logWhatsApp(p.LinkID, "link start deferred: disconnected from cloud")
		return true
	}
	if s.stopping() {
		logWhatsApp(p.LinkID, "link start deferred: agent shutting down")
		return true
	}
	if existing := s.runner(p.LinkID); existing != nil {
		if existing.generationNow() >= p.Generation {
			existing.log("duplicate link start ignored")
			return false
		}
		s.retire(existing, true)
	}
	// Another link held by this computer is superseded too: the cloud allows
	// one active link per computer, so a start for a different link means the
	// old one is over.
	s.mu.Lock()
	var others []*whatsAppLinkRunner
	for id, r := range s.links {
		if id != p.LinkID {
			others = append(others, r)
		}
	}
	s.mu.Unlock()
	for _, r := range others {
		s.discard(r, true)
	}

	r := s.newRunner(p.LinkID, p.WorkspaceID, p.Generation)
	if !whatsAppSecureStorageAvailable() {
		r.log("refused: no OS credential store")
		r.setState(waStateError, waErrSecureStorageUnavailable)
		r.reportState(nil)
		return false
	}
	s.mu.Lock()
	pendingWipe := false
	for _, l := range s.pendingWipes {
		pendingWipe = pendingWipe || l.LinkID == p.LinkID
	}
	// A pending wipe of this id would delete the session paired below.
	s.forgetPendingWipeLocked(p.LinkID)
	s.mu.Unlock()
	if pendingWipe {
		// A deregistration's cleanup that never finished: nothing the old
		// registration held may outlive it, so nothing is carried over.
		_ = deleteWhatsAppLinkSecrets(p.LinkID)
	} else if err := wipeWhatsAppSessionFiles(p.LinkID); err != nil {
		r.log("previous session store not deleted: " + err.Error())
	}
	err := r.open(true)
	if err == nil {
		err = r.outbox.EnsureNextAbove(p.LastAckedSeq)
	}
	if err != nil {
		// The link's files are kept (they may hold carried-over rows): the
		// link is held dormant under this generation, so the next "Link
		// again", an unlink or a reconcile still reaches them.
		r.log("pairing could not start: " + err.Error())
		r.setState(waStatePairingRequired, "")
		r.reportState(nil)
		s.makeDormant(r, false)
		return false
	}
	if depth, _ := r.outboxDepth(); depth > 0 {
		r.log("carrying queued rows over to the new generation")
	}
	// Admission is checked under the same lock ShutdownAll snapshots the
	// runners with: a shutdown that began while the credential-store probe or
	// the store open was blocking would otherwise never stop this runner,
	// and an ack would lose the start. Nack it instead; the redelivered start
	// wipes the unpaired session and pairs fresh.
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		r.log("link start deferred: agent shutting down")
		r.stop(false)
		_ = r.closeStores()
		return true
	}
	s.links[r.linkID] = r
	s.mu.Unlock()
	r.setState(waStatePairing, "")
	s.persist()
	r.reportState(nil)
	r.startLoops()
	go r.pair(p.Method, p.BrowserPub, p.PhoneNumber)
	return false
}

// linkCancel abandons a pairing in progress.
func (s *whatsAppSupervisor) linkCancel(linkID string, generation int64) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	r := s.runner(linkID)
	if r == nil || r.generationNow() > generation {
		return
	}
	if st := r.currentState(); st != waStatePairing {
		return
	}
	r.log("pairing cancelled")
	s.retire(r, false)
}

// unlink logs the companion out on WhatsApp's side, wipes everything local
// and confirms with an ack carrying the disconnect's generation. Idempotent:
// a redelivered unlink for a link already gone just acks again. Fenced: an
// unlink older than the generation this computer holds (delayed or
// redelivered after a re-link) is ignored — it must never wipe the newer
// session.
func (s *whatsAppSupervisor) unlink(linkID string, generation int64) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.isPaused() {
		// Not acked: the cloud keeps the link disconnecting, and the
		// reconcile after a reconnect replays it.
		logWhatsApp(linkID, "unlink deferred: disconnected from cloud")
		return
	}
	s.unlinkLocked(linkID, generation)
}

func (s *whatsAppSupervisor) unlinkLocked(linkID string, generation int64) {
	if r := s.runner(linkID); r != nil {
		if r.generationNow() > generation {
			r.log("stale unlink ignored")
			return
		}
		r.log("unlinking")
		if err := s.discard(r, true); err != nil {
			// Not acked: the cloud keeps the link disconnecting, so the
			// unlink is replayed (command redelivery, reconcile) and the
			// cleanup retried. Acking now would finish the disconnect
			// while session material still sits on this computer.
			r.log("unlink not confirmed: local cleanup failed, will retry on replay")
			return
		}
	} else if err := deleteWhatsAppLinkSecrets(linkID); err != nil {
		logWhatsApp(linkID, "unlink not confirmed: local cleanup failed, will retry on replay")
		return
	} else if s.dropPendingWipe(linkID) {
		s.persist()
	}
	go s.sendAck(linkID, generation)
}

func (s *whatsAppSupervisor) sendAck(linkID string, generation int64) {
	payload := map[string]any{"v": 1, "linkId": linkID, "generation": generation, "kind": waSyncKindAck, "command": waAckUnlink}
	for attempt := 0; attempt < whatsAppAckAttempts; attempt++ {
		if s.isPaused() {
			return // the reconcile after a reconnect confirms it
		}
		res := s.transport.Post(s.ctx, payload)
		if res.Status/100 == 2 {
			logWhatsApp(linkID, "unlink confirmed")
			return
		}
		if res.Status == 400 || res.Status == 401 || res.Status == 403 || res.Status == 409 {
			logWhatsApp(linkID, "unlink ack refused: "+res.Body.Code)
			return
		}
		wait := backoffWithJitter(attempt, whatsAppUploadBackoffMin, whatsAppUploadBackoffMax)
		if res.RetryAfter > wait {
			wait = res.RetryAfter
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// resyncState re-reports state and a heartbeat now.
func (s *whatsAppSupervisor) resyncState(linkID string, generation int64) {
	r := s.runner(linkID)
	if r == nil || r.generationNow() != generation {
		return
	}
	if _, open := r.outboxDepth(); !open {
		return // held while its stores cannot be opened: nothing true to report
	}
	r.reportState(nil)
	r.heartbeat()
}

// sendText routes one __whatsapp_send_text__ to the link's runner, which
// sends it at most once (whatsapp_send.go), and reports the result. Sends of
// one proposal are serialized. It returns once the result is reported, or
// known to go unanswered. retry is true while the supervisor is paused
// (disconnected from the cloud: nothing may be posted, so the command waits
// for the resume, like a link start) or shutting down (the next start
// answers it), when the command arrives or by the time its send is done, and
// when the report of a ledger row got no final answer from the cloud (every
// retry failed with a transport error, 429 or 5xx): redelivered, the row is
// reported again. Every other outcome is final.
func (s *whatsAppSupervisor) sendText(p whatsAppSendTextParams, ts int64) (retry bool) {
	tag := whatsAppSendLogTag(p)
	if s.isPaused() {
		logWhatsApp(p.LinkID, tag+" deferred: disconnected from cloud")
		return true
	}
	if s.stopping() {
		logWhatsApp(p.LinkID, tag+" deferred: agent shutting down")
		return true
	}
	// No answer for a link this computer does not hold, or for a generation
	// newer than the one it holds: the device is behind (the link start has
	// not reached it), and a report under its own generation would fence it.
	r := s.runner(p.LinkID)
	if r == nil {
		logWhatsApp(p.LinkID, tag+" not answered: this computer does not hold the link")
		return false
	}
	if p.Generation > r.generationNow() {
		r.log(tag + " not answered: the command is for a newer generation than this computer holds")
		return false
	}
	unlock := s.sendLocks.lock(p.ProposalID)
	res, answer := r.sendText(p, ts)
	unlock()
	if answer {
		if undelivered := s.reportSendResult(p, res); undelivered && res.Recorded {
			// Acked now, the message would read unknown however it went, and
			// nothing would report its row again; redelivered, the ledger
			// answers it without sending. A refusal without a row is acked:
			// its report may have reached the cloud with only the answer
			// lost, and a redelivery, decided afresh, might then send a
			// message the cloud already called failed.
			logWhatsApp(p.LinkID, tag+" result not delivered: left unacked for a redelivery, which reports the recorded outcome")
			return true
		}
	}
	// A pause (the tray pauses at once and stops the links after) or a
	// shutdown that began during the send kept its result from the cloud:
	// nothing is posted while paused, shutdown cancels the posts, and either
	// may close the stores under the send. Acked now, the message would read
	// unknown however it went; redelivered, the ledger answers it.
	return s.isPaused() || s.stopping()
}

// reportSendResult posts a send's result through the runner holding the link
// NOW, under that runner's generation: the front door fences the post on the
// generation, and whatsapp-service then applies the result by proposal id
// and attempt, whatever generation the proposal was made at. A link this
// computer no longer holds gets no report. undelivered is true when the report
// got no final answer from the cloud (postControl), which a redelivery of the
// command could still bring.
func (s *whatsAppSupervisor) reportSendResult(p whatsAppSendTextParams, res whatsAppSendResult) (undelivered bool) {
	r := s.runner(p.LinkID)
	if r == nil {
		logWhatsApp(p.LinkID, whatsAppSendLogTag(p)+" result not reported: this computer no longer holds the link")
		return false
	}
	return !r.postControl(res.payload(p, r.generationNow()))
}

// ShutdownAll disconnects every client and flushes the outboxes within ctx's
// deadline (capped at whatsAppUpdateDrainFlush). Files stay on disk. It never
// outlasts ctx's deadline (Windows gives the whole shutdown 2–4 s, and the
// teardown steps after this one still have to run). An outbox write still
// committing then is waited for at the very end of shutdown instead
// (waitWhatsAppWritesAtExit).
func (s *whatsAppSupervisor) ShutdownAll(ctx context.Context) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	runners := make([]*whatsAppLinkRunner, 0, len(s.links))
	for _, r := range s.links {
		runners = append(runners, r)
	}
	s.mu.Unlock()
	defer s.waitDiscards(ctx)
	// Cancel the supervisor context first: state reports, acks and their
	// retry waits run on it, so one in flight would otherwise hold a
	// runner's loops (waitLoops allows them 10 s) past the deadline. The
	// flush below has its own context.
	if s.cancel != nil {
		s.cancel()
	}
	if len(runners) == 0 {
		return
	}
	flushCtx, cancel := context.WithTimeout(context.Background(), whatsAppUpdateDrainFlush)
	defer cancel()
	if ctx != nil {
		if dl, ok := ctx.Deadline(); ok {
			var c2 context.CancelFunc
			flushCtx, c2 = context.WithDeadline(flushCtx, dl)
			defer c2()
		}
	}
	var wg sync.WaitGroup
	for _, r := range runners {
		wg.Add(1)
		go func(r *whatsAppLinkRunner) {
			defer wg.Done()
			// Stop the upload loop first, so the flush below is the only
			// uploader (two would send the same range twice).
			r.cancel()
			r.waitLoops()
			r.stopClientOnly()
			r.flush(flushCtx)
		}(r)
	}
	stoppedAll := make(chan struct{})
	s.mu.Lock()
	s.runnersStopped = stoppedAll
	s.mu.Unlock()
	go func() { wg.Wait(); close(stoppedAll) }()
	var deadline <-chan struct{}
	if ctx != nil {
		deadline = ctx.Done()
	}
	select {
	case <-stoppedAll:
	case <-deadline:
		// Out of time with a runner still stopping - the usual way a large
		// history Append meets shutdown: the upload loop or the flush waits
		// for the outbox behind it, possibly before the runner's own
		// disconnect. Disconnect every client now, so WhatsApp delivers (and
		// whatsmeow acknowledges) no more history this process would drop,
		// then leave the stores to the process exit (SQLite keeps what it
		// committed) and record the links. A write still committing is waited
		// for at the very end of shutdown (waitWhatsAppWritesAtExit).
		for _, r := range runners {
			r.stopClientOnly()
		}
		logWhatsApp("-", "shutdown deadline reached while links were still stopping; their files stay for the next start")
		s.persist()
		return
	}
	if !closeStoresWithin(runners, deadline) {
		logWhatsApp("-", "shutdown deadline reached while a store was still closing; its files stay for the next start")
	}
	s.persist()
}

// whatsAppShutdownWriteGrace is how long past every other step of shutdown
// the process still waits for an outbox write that is committing (a var so
// tests can shorten it): see waitWhatsAppWritesAtExit.
var whatsAppShutdownWriteGrace = 2 * time.Second

// waitWhatsAppWritesAtExit is the last step of shutdown (gracefulShutdown),
// once every other step has run within its deadline. The process exits next,
// and an outbox write cut short rolls back a history chunk that WhatsApp has
// already delivered and will not send again. So while any outbox - a link's,
// or one a pause or a retire took off its runner - has a write in flight
// (whatsAppWritesInFlight), it waits: at most grace, and only while a write
// lasts. It reports whether none is left; a committed write needs nothing
// more, since SQLite keeps it however the process ends.
func waitWhatsAppWritesAtExit(grace time.Duration) bool {
	if whatsAppWritesInFlight.Load() == 0 {
		return true
	}
	start := time.Now()
	giveUp := time.NewTimer(grace)
	defer giveUp.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for whatsAppWritesInFlight.Load() > 0 {
		select {
		case <-giveUp.C:
			logWhatsApp("-", "an outbox write was still committing "+grace.String()+
				" into the exit; gave up on it - a history chunk being written may be lost until a re-link")
			return false
		case <-tick.C:
		}
	}
	logWhatsApp("-", "waited "+time.Since(start).Round(time.Millisecond).String()+
		" at exit for an outbox write to finish")
	return true
}

// closeStoresWithin closes the runners' stores, giving up at deadline (nil:
// none) and reporting whether they all closed. Closing an outbox waits for a
// write in flight (whatsAppOutbox.Close is a barrier), and a large history
// chunk can still be appending on whatsmeow's goroutine: shutdown must not
// outlast its deadline for it (Windows gives the whole shutdown 2–4 s). The
// write is waited for at the very end instead (waitWhatsAppWritesAtExit).
func closeStoresWithin(runners []*whatsAppLinkRunner, deadline <-chan struct{}) bool {
	closed := make(chan struct{})
	go func() {
		for _, r := range runners {
			_ = r.closeStores()
		}
		close(closed)
	}()
	select {
	case <-closed:
		return true
	case <-deadline:
		return false
	}
}

// waitDiscards waits for wipes already in flight, at most 5 s and never past
// the caller's own deadline (Windows gives the whole shutdown 2–4 s).
func (s *whatsAppSupervisor) waitDiscards(ctx context.Context) {
	deadline := time.Now().Add(5 * time.Second)
	if ctx != nil {
		if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
			deadline = dl
		}
	}
	for time.Now().Before(deadline) {
		s.mu.Lock()
		n := s.discardsInFlight
		s.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// WipeAll logs out and deletes every local link: the computer was
// deregistered, so nothing it held may outlive the registration. A link whose
// cleanup fails stays in links.json marked PendingWipe, so the next start
// retries it instead of orphaning its session material.
func (s *whatsAppSupervisor) WipeAll() {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	// Read before the discards below rewrite links.json: it also lists the
	// paused links, earlier pending wipes and links that failed to load.
	onDisk, err := loadWhatsAppLocalLinks()
	manifestLost := false
	if err != nil {
		// An unreadable links.json must not be replaced by a list that
		// forgets its links: recover their ids from the session
		// directories, and if even that fails leave the file as it is.
		logWhatsApp("-", "links.json unreadable during deregistration: "+err.Error())
		if onDisk, err = listWhatsAppLinkDirs(); err != nil {
			logWhatsApp("-", "session directories unreadable: "+err.Error())
			manifestLost = true
		}
	}
	s.mu.Lock()
	others := append(onDisk, s.pausedLinks...)
	s.pausedLinks, s.pendingWipes = nil, nil
	runners := make([]*whatsAppLinkRunner, 0, len(s.links))
	for _, r := range s.links {
		runners = append(runners, r)
	}
	s.mu.Unlock()
	var pending []whatsAppLocalLink
	done := map[string]bool{}
	for _, r := range runners {
		l := r.localLink()
		done[l.LinkID] = true
		if err := s.discard(r, true); err != nil {
			l.PendingWipe = true
			pending = append(pending, l)
		}
	}
	for _, l := range others {
		if done[l.LinkID] {
			continue
		}
		done[l.LinkID] = true
		if err := deleteWhatsAppLinkSecrets(l.LinkID); err != nil {
			l.PendingWipe = true
			pending = append(pending, l)
		}
	}
	for _, l := range pending {
		logWhatsApp(l.LinkID, "deregistration cleanup failed; retried on the next start")
	}
	s.mu.Lock()
	s.pendingWipes = pending
	s.mu.Unlock()
	if manifestLost {
		return
	}
	s.persist()
}

// whatsAppAgentProtocol is the WhatsApp behaviour this build implements,
// reported as capabilities.whatsapp.protocol. terminal-service refuses to
// pair a computer below its minimum (WHATSAPP_MIN_AGENT_PROTOCOL there), so a
// build whose identities or sequences the cloud cannot rely on never links.
//
//	1 (absent)  the first release: identity chosen per event (a chat could
//	            split between its history and live copies), and a re-link
//	            restarted the sequence and wiped the queue
//	2           one identity per person for the life of the link, the queue
//	            and identities carried over a re-link, the sequence kept
//	            above the cloud's watermark
//
// Pinned by whatsapp_contract_test.go.
const whatsAppAgentProtocol = 2

// whatsAppCapability is what systemInfo.go reports.
type whatsAppCapability struct {
	Supported     bool `json:"supported"`
	SecureStorage bool `json:"secureStorage"`
	Protocol      int  `json:"protocol"`
	// SendText: this build runs __whatsapp_send_text__ (whatsapp_send.go).
	// terminal-service publishes a send only to a computer reporting it
	// (shared-constants isWhatsAppSendCapable); an older agent would read the
	// unknown command as a shell command. Never omitempty: a build that
	// reports false must not read as one too old to say.
	SendText bool `json:"sendText"`
	// ContactNames: this build ranks chat names, labels the linked account's
	// own chat (whatsapp_names.go) and runs __whatsapp_known_chats__.
	// terminal-service publishes the seed only to a computer reporting it
	// (shared-constants isWhatsAppContactNamesCapable). Never omitempty, like
	// SendText.
	ContactNames bool `json:"contactNames"`
	// Media: this build brings photos and videos into Cloud Storage and runs
	// __whatsapp_media_fetch__ (whatsapp_media.go). terminal-service
	// publishes the command only to a computer reporting it
	// (shared-constants isWhatsAppMediaCapable). Never omitempty, like
	// SendText.
	Media bool `json:"media"`
}

func currentWhatsAppCapability() *whatsAppCapability {
	return &whatsAppCapability{Supported: true, SecureStorage: whatsAppSecureStorageAvailable(), Protocol: whatsAppAgentProtocol,
		SendText: true, ContactNames: true, Media: true}
}

/* --------------------------------------------------------------------------
   Runner — one link
   -------------------------------------------------------------------------- */

type whatsAppLinkRunner struct {
	sup         *whatsAppSupervisor
	linkID      string
	workspaceID string

	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}

	mu              sync.Mutex
	generation      int64
	state           string
	errorCode       string
	terminalError   string // a no-retry error: the client is not reconnected
	historyComplete bool
	accountPhone    string
	accountName     string
	client          whatsAppClient
	outbox          *whatsAppOutbox
	// identity is the link's identity resolver over the outbox's table
	// (whatsapp_identity.go); nil while the stores are closed.
	identity *whatsAppIdentityResolver
	// names is the link's name book over the outbox's names table
	// (whatsapp_names.go); nil while the stores are closed. namesWake wakes
	// the reconcile loop (whatsapp_names_sync.go).
	names     *whatsAppNameBook
	namesWake chan struct{}
	// dormant: the session ended and the stores are closed; the link's
	// outbox, identity table and key wait for a re-link (top of this file).
	dormant         bool
	pairSeq         int64
	connectedAt     time.Time
	lastHistoryAt   time.Time
	reconnectedAt   time.Time
	failingSince    time.Time
	reconnects      []time.Time
	lastEventAt     time.Time
	lastErrorAt     time.Time
	historySynced   int64
	liveSynced      int64
	lastAckedSeq    int64
	uploadPausedTil time.Time
	// narrowLimit and narrowTo track a batch the cloud refused with 400:
	// some record up to narrowTo is invalid, but not which. Batches are capped
	// at narrowLimit records, halved on every refusal, until one record alone
	// is refused; only that one is dropped. 0 = full batches.
	narrowLimit int
	narrowTo    int64
	// unsettledTo is the end of a batch whose outcome is unknown - a transport
	// error, a 5xx or a 429 may have come after the cloud applied it - or
	// whose 2xx came but whose local Ack failed. The next batch is capped at
	// it, so the range comes back as an exact replay, acked at its own end. Grown by rows queued since,
	// the retry could instead be refused (400) for one of them and narrowed
	// down to a batch ending below what the lost batch acked, whose replay
	// ack passes its end and renumbers rows the cloud already wrote
	// (rebaseBehindCloud). 0 = no unsettled batch.
	unsettledTo  int64
	seenChats    map[string]bool
	stopped      bool
	loopsStarted bool
	// media is the link's media worker (whatsapp_media.go).
	media *whatsAppMediaWorker
	// loops tracks the upload and heartbeat goroutines, so stop() can wait
	// for them before the stores close: on Windows an outbox file still open
	// in a query cannot be deleted.
	loops sync.WaitGroup
}

func (r *whatsAppLinkRunner) log(event string) { logWhatsApp(r.linkID, event) }

func (r *whatsAppLinkRunner) generationNow() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.generation
}

func (r *whatsAppLinkRunner) currentState() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

func (r *whatsAppLinkRunner) localLink() whatsAppLocalLink {
	r.mu.Lock()
	defer r.mu.Unlock()
	return whatsAppLocalLink{LinkID: r.linkID, WorkspaceID: r.workspaceID, Generation: r.generation, State: r.state, HistoryComplete: r.historyComplete, Dormant: r.dormant}
}

func (r *whatsAppLinkRunner) isDormant() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dormant
}

func (r *whatsAppLinkRunner) setState(state, code string) {
	r.mu.Lock()
	r.state, r.errorCode = state, code
	if code != "" {
		r.lastErrorAt = time.Now()
	}
	r.mu.Unlock()
}

// open prepares the directory, the outbox and the client.
func (r *whatsAppLinkRunner) open(fresh bool) error {
	dir, err := ensureWhatsAppLinkDir(r.linkID)
	if err != nil {
		return err
	}
	ob, discarded, err := openWhatsAppOutbox(dir, r.linkID)
	if err != nil {
		return err
	}
	if discarded {
		r.log("outbox key missing; unreadable rows discarded")
	}
	client, err := newWhatsAppClient(dir)
	if err != nil {
		ob.Close()
		return err
	}
	if fresh && client.HasSession() {
		// A wiped directory cannot hold a session; refuse to reuse one.
		client.Close()
		ob.Close()
		return errors.New("stale session found in a fresh link directory")
	}
	identity := newWhatsAppIdentityResolver(ob, client.AlternateJID)
	names := newWhatsAppNameBook(ob, identity, client)
	client.AddEventHandler(r.handleEvent)
	r.mu.Lock()
	r.client, r.outbox, r.identity, r.names = client, ob, identity, names
	r.mu.Unlock()
	return nil
}

func (r *whatsAppLinkRunner) startLoops() {
	r.mu.Lock()
	if r.loopsStarted {
		r.mu.Unlock()
		return
	}
	r.loopsStarted = true
	r.loops.Add(4)
	r.mu.Unlock()
	go func() { defer r.loops.Done(); r.uploadLoop() }()
	go func() { defer r.loops.Done(); r.heartbeatLoop() }()
	go func() { defer r.loops.Done(); r.namesLoop() }()
	go func() { defer r.loops.Done(); r.mediaLoop() }()
}

// waitLoops waits (bounded) for the upload, heartbeat, names and media goroutines to exit
// after the runner's context was cancelled.
func (r *whatsAppLinkRunner) waitLoops() {
	done := make(chan struct{})
	go func() { r.loops.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		r.log("loops did not stop in time")
	}
}

// stop ends the runner's loops and its client.
func (r *whatsAppLinkRunner) stop(logout bool) {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return
	}
	r.stopped = true
	client := r.client
	r.mu.Unlock()
	r.cancel()
	r.waitLoops()
	if client == nil {
		return
	}
	if logout && client.HasSession() {
		ctx, cancel := context.WithTimeout(context.Background(), whatsAppLogoutTimeout)
		if !client.IsConnected() {
			_ = client.Connect()
		}
		if err := client.Logout(ctx); err != nil {
			r.log("logout not confirmed by WhatsApp; remove 'AI Expedite' from Linked devices on the phone")
		}
		cancel()
	}
	client.Disconnect()
}

func (r *whatsAppLinkRunner) stopClientOnly() {
	r.mu.Lock()
	client := r.client
	r.mu.Unlock()
	if client != nil {
		client.Disconnect()
	}
}

func (r *whatsAppLinkRunner) closeStores() error {
	r.mu.Lock()
	client, ob := r.client, r.outbox
	r.client, r.outbox, r.identity, r.names = nil, nil, nil, nil
	r.mu.Unlock()
	var errs []error
	if ob != nil {
		errs = append(errs, ob.Close())
	}
	if client != nil {
		errs = append(errs, client.Close())
	}
	return errors.Join(errs...)
}

// fence handles 409 WHATSAPP_LINK_FENCED: the cloud no longer accepts this
// generation. Terminal for the session — logged out, wiped, never retried.
// The link's outbox stays until a reconcile says whether the link itself is
// over here: a "Link again" fences the old generation too, and its queued
// rows are the new one's to upload.
func (r *whatsAppLinkRunner) fence() {
	r.log("fenced by the cloud; ending this session")
	r.sup.retireAsync(r, true, true)
}

/* -------------------------------- pairing -------------------------------- */

func (r *whatsAppLinkRunner) pair(method, browserPub, phone string) {
	r.mu.Lock()
	client := r.client
	r.mu.Unlock()
	if client == nil {
		return
	}
	qr, err := client.GetQRChannel(r.ctx)
	if err != nil {
		r.log("pairing could not start: " + err.Error())
		r.pairingFailed()
		return
	}
	if err := client.Connect(); err != nil {
		r.log("pairing connect failed: " + err.Error())
		r.pairingFailed()
		return
	}
	phoneRequested := false
	for {
		select {
		case <-r.ctx.Done():
			return
		case item, ok := <-qr:
			if !ok {
				return
			}
			switch {
			case item.Event == whatsmeow.QRChannelEventCode:
				if method == waPairPhoneCode {
					if phoneRequested {
						continue // the phone code stays valid; QR refreshes are not shown
					}
					phoneRequested = true
					code, err := client.PairPhone(r.ctx, phone)
					phone = ""
					if err != nil {
						r.log("phone-code pairing refused by WhatsApp")
						r.pairingFailed()
						return
					}
					r.postPairing(browserPub, waPairPhoneCode, code, whatsAppPairingPayloadTTL)
					continue
				}
				r.postPairing(browserPub, waPairQR, item.Code, item.Timeout)
			case item == whatsmeow.QRChannelSuccess:
				return // PairSuccess / Connected events carry the state
			default:
				r.log("pairing ended: " + item.Event)
				r.pairingFailed()
				return
			}
		}
	}
}

func (r *whatsAppLinkRunner) pairingFailed() {
	r.setState(waStatePairingRequired, "")
	r.reportState(nil)
	r.sup.retireAsync(r, false, false)
}

func (r *whatsAppLinkRunner) postPairing(browserPub, method, code string, ttl time.Duration) {
	if ttl <= 0 || ttl > whatsAppPairingPayloadTTL {
		ttl = whatsAppPairingPayloadTTL
	}
	expiresAt := time.Now().Add(ttl).UnixMilli()
	sealed, err := sealWhatsAppPairing(browserPub, whatsAppPairingPlaintext{Method: method, Code: code, ExpiresAt: expiresAt})
	if err != nil {
		r.log("pairing payload not sealed: " + err.Error())
		r.pairingFailed()
		return
	}
	r.mu.Lock()
	r.pairSeq++
	seq, gen := r.pairSeq, r.generation
	r.mu.Unlock()
	r.postControl(map[string]any{
		"v": 1, "linkId": r.linkID, "generation": gen, "kind": waSyncKindPairing,
		"seq": seq, "method": method, "ephemeralPub": sealed.EphemeralPub, "iv": sealed.IV,
		"ciphertext": sealed.Ciphertext, "expiresAt": expiresAt,
	})
	r.log("pairing payload sent")
}

/* -------------------------------- events --------------------------------- */

func (r *whatsAppLinkRunner) handleEvent(raw any) {
	r.mu.Lock()
	r.lastEventAt = time.Now()
	stopped := r.stopped
	r.mu.Unlock()
	if stopped {
		return
	}
	switch evt := raw.(type) {
	case *events.PairSuccess:
		r.mu.Lock()
		r.accountPhone = evt.ID.User
		r.accountName = evt.BusinessName
		r.mu.Unlock()
		r.setState(waStateConnecting, "")
		r.sup.persist()
		r.reportState(nil)
		r.log("paired")
	case *events.Connected:
		r.mu.Lock()
		now := time.Now()
		if !r.connectedAt.IsZero() {
			r.reconnects = append(r.reconnects, now)
		}
		r.connectedAt, r.reconnectedAt, r.failingSince = now, now, time.Time{}
		next := waStateSyncingHistory
		if r.historyComplete {
			next = waStateConnected
		}
		r.mu.Unlock()
		r.setState(next, "")
		r.sup.persist()
		r.reportState(nil)
		r.log("connected")
		r.scheduleNamesReconcile()
	case *events.Contact, *events.AppState, *events.PushName, *events.BusinessName, *events.AppStateSyncComplete:
		r.onNameEvent(evt)
	case *events.HistorySync:
		r.onHistorySync(evt.Data)
	case *events.Message:
		r.onLiveMessage(evt)
	case *events.GroupInfo:
		r.appendLive(normalizeWhatsAppGroupInfo(evt, r.normalizeContext()))
	case *events.MediaRetry:
		if r.media != nil {
			r.media.onMediaRetry(evt)
		}
	case *events.LoggedOut:
		if evt.Reason == events.ConnectFailureUnknownLogout {
			r.terminal(waStateError, waErrAccountRestricted)
			return
		}
		r.authExpired()
	case *events.StreamReplaced:
		// Another client connected with this same session. The identity is
		// still valid, so nothing is wiped; reconnecting would only knock the
		// other client off in turn, so this one stops until the agent
		// restarts (or the person disconnects / links again).
		r.terminal(waStateError, waErrConnectFailing)
	case *events.TemporaryBan:
		r.terminal(waStateError, waErrAccountRestricted)
	case *events.ClientOutdated:
		r.terminal(waStateError, waErrClientOutdated)
	case *events.ConnectFailure:
		switch evt.Reason {
		case events.ConnectFailureLoggedOut, events.ConnectFailureMainDeviceGone:
			r.authExpired()
		case events.ConnectFailureTempBanned, events.ConnectFailureUnknownLogout:
			r.terminal(waStateError, waErrAccountRestricted)
		case events.ConnectFailureClientOutdated:
			r.terminal(waStateError, waErrClientOutdated)
		default:
			r.noteFailing()
		}
	case *events.Disconnected:
		r.noteFailing()
	}
}

func (r *whatsAppLinkRunner) noteFailing() {
	r.mu.Lock()
	if r.failingSince.IsZero() {
		r.failingSince = time.Now()
	}
	r.mu.Unlock()
}

// terminal records a no-retry error: the client is disconnected and not
// reconnected; the session stays so a person can still Disconnect cleanly.
func (r *whatsAppLinkRunner) terminal(state, code string) {
	r.mu.Lock()
	r.terminalError = code
	client := r.client
	r.mu.Unlock()
	r.setState(state, code)
	r.sup.persist()
	r.reportState(nil)
	r.log("stopped: " + code)
	if client != nil {
		go client.Disconnect()
	}
}

// authExpired: WhatsApp removed this companion. The session is useless; what
// is already in the outbox still uploads (same generation), then the link
// goes dormant. Only "Link again" (a new generation) recovers.
func (r *whatsAppLinkRunner) authExpired() {
	r.log("authentication expired")
	r.endSession(waStateAuthExpired)
}

// endSession ends a session that cannot continue — expired, or a resumed
// link with no paired identity — reporting state. Rows already queued keep
// uploading under this generation until the outbox is empty; then the session
// store is wiped and the link goes dormant, its (empty) outbox and identity
// table kept for a re-link.
func (r *whatsAppLinkRunner) endSession(state string) {
	r.mu.Lock()
	r.terminalError = state
	client := r.client
	r.mu.Unlock()
	r.setState(state, "")
	r.sup.persist()
	r.reportState(nil)
	// Counted as a wipe in flight from now: shutdown cancels the supervisor
	// context (ending the flush below) and then waits for the wipe.
	r.sup.trackDiscard(1)
	go func() {
		defer r.sup.trackDiscard(-1)
		// The flush is the only uploader from here on.
		r.cancel()
		r.waitLoops()
		if client != nil {
			client.Disconnect()
		}
		ctx, cancel := context.WithTimeout(r.sup.ctx, whatsAppAuthFlushTimeout)
		r.flush(ctx)
		cancel()
		// The session is dead but the outbox is device-authenticated, so
		// rows the bounded flush could not deliver stay queued: keep
		// draining. Only an empty outbox goes dormant below (a fence ends
		// the drain first and keeps the rows for the re-link that caused
		// it). A closed one is not empty:
		// a cloud pause or shutdown closed the stores under this drain, the
		// rows are still on disk, and the next resume drains them.
		for attempt := 0; ; attempt++ {
			depth, open := r.outboxDepth()
			if !open {
				r.log("stores closed while draining; the outbox stays for the next start")
				return
			}
			if depth == 0 {
				break
			}
			if r.sup.ctx.Err() != nil || r.sup.stopping() {
				return // shutdown owns the runner now; files stay for next boot
			}
			if cur := r.sup.runner(r.linkID); cur != r {
				r.log("relinked while draining; the new generation owns cleanup")
				return
			}
			select {
			case <-r.sup.ctx.Done():
				return
			case <-time.After(backoffWithJitter(attempt, whatsAppUploadBackoffMin, whatsAppUploadBackoffMax)):
			}
			ctx, cancel := context.WithTimeout(r.sup.ctx, whatsAppAuthFlushTimeout)
			r.flush(ctx)
			cancel()
		}
		// Serialized like retireAsync: "Link again" may have paired the
		// next generation while the flush ran, and retire must spare it.
		r.sup.lifecycleMu.Lock()
		defer r.sup.lifecycleMu.Unlock()
		r.sup.retire(r, false)
	}()
}

// outboxDepth is the queued rows still needing delivery. open is false once
// the stores are closed: a closed outbox is not a drained one.
func (r *whatsAppLinkRunner) outboxDepth() (depth int64, open bool) {
	r.mu.Lock()
	ob := r.outbox
	r.mu.Unlock()
	if ob == nil {
		return 0, false
	}
	return ob.Depth(), true
}

// connectLoop connects a resumed link, backing off on failure. whatsmeow's own
// auto-reconnect takes over once connected.
func (r *whatsAppLinkRunner) connectLoop() {
	for attempt := 0; ; attempt++ {
		r.mu.Lock()
		client, terminal := r.client, r.terminalError
		r.mu.Unlock()
		if client == nil || terminal != "" || r.ctx.Err() != nil {
			return
		}
		if client.IsConnected() {
			return
		}
		r.setState(waStateConnecting, "")
		if err := client.Connect(); err == nil {
			return
		}
		r.noteFailing()
		select {
		case <-r.ctx.Done():
			return
		case <-time.After(backoffWithJitter(attempt, whatsAppConnectBackoffMin, whatsAppConnectBackoffMax)):
		}
	}
}

func (r *whatsAppLinkRunner) normalizeContext() whatsAppNormalizeContext {
	r.mu.Lock()
	defer r.mu.Unlock()
	nc := whatsAppNormalizeContext{ReconnectedAt: r.reconnectedAt}
	if client := r.client; client != nil {
		nc.OwnJID = client.OwnJID()
	}
	if r.identity != nil {
		nc.Identity = r.identity
	}
	return nc
}

// appendHistoryChunk stores records, waiting for the uploader when the
// outbox is at its caps. A chunk that alone exceeds the absolute caps is
// split: no drain could ever admit it whole, so retrying it unchanged would
// spin forever. Returns the admitted prefix length (a single record that
// even the empty queue refuses is logged, skipped and counted); a short
// return means the runner stopped or the outbox failed, and the caller must
// not count the rest as synced.
//
// Direct chats' names are decided as each part is written
// (appendHistoryNamed), never before a wait for room.
func (r *whatsAppLinkRunner) appendHistoryChunk(ob *whatsAppOutbox, records []whatsAppRecord) int {
	admitted := 0
	for admitted < len(records) {
		rest := records[admitted:]
		// At the cap, wait without offering the chunk: an offer names it
		// (contact lookups under the name book's lock) only to be refused.
		// An empty queue always has room, so the halving below still sees
		// its refusals.
		err := errWhatsAppOutboxFull
		if ob.HasRoomForHistory() {
			err = r.appendHistoryNamed(ob, rest)
		}
		if err == nil {
			return len(records)
		}
		if !errors.Is(err, errWhatsAppOutboxFull) {
			r.log("history chunk not stored: " + err.Error())
			return admitted
		}
		// Decided by Append under the outbox lock: the queue was empty at
		// the refusal, so the chunk alone passes a cap. A separate depth
		// read could see an ack that landed after a refusal at the cap.
		tooLarge := errors.Is(err, errWhatsAppOutboxChunkTooLarge)
		if len(rest) == 1 && tooLarge {
			// Only an EMPTY queue refusing a single record means the record
			// alone passes the byte cap: no drain can ever admit it, and
			// wedging history on it would be worse than logging it. A
			// singleton refused at the cap waits for room below like any
			// chunk — skipping it would drop the record and could let the
			// final chunk mark history complete without it.
			r.log("history record exceeds the outbox caps; skipped")
			return admitted + 1
		}
		if int64(len(rest)) > whatsAppOutboxMaxRecords || tooLarge {
			// Unsatisfiable whole: more records than the cap allows, or a
			// chunk the empty queue still refuses (its sealed bytes alone
			// pass the byte cap). Halving always terminates — a single
			// record fits an empty queue.
			half := len(rest) / 2
			if got := r.appendHistoryChunk(ob, rest[:half]); got < half {
				return admitted + got
			}
			admitted += half
			continue
		}
		// At the cap: wait for the uploader to make room, then retry the
		// same chunk — history consumption pauses, messages are not dropped.
		// Append refuses a chunk that would overshoot the caps, so the
		// queue never passes them however large one chunk is.
		r.kickUploader()
		select {
		case <-r.ctx.Done():
			return admitted
		case <-time.After(whatsAppHistoryRoomPoll):
		}
	}
	return admitted
}

// onHistorySync appends one chunk. When the outbox is at its cap this BLOCKS
// whatsmeow's event loop until the uploader makes room — pausing history
// consumption rather than dropping messages.
func (r *whatsAppLinkRunner) onHistorySync(data *waHistorySync.HistorySync) {
	if data == nil {
		return
	}
	switch data.GetSyncType() {
	case waHistorySync.HistorySync_INITIAL_BOOTSTRAP, waHistorySync.HistorySync_RECENT, waHistorySync.HistorySync_FULL:
	case waHistorySync.HistorySync_PUSH_NAME:
		// Read from the chunk itself: whatsmeow stores its push names on a
		// goroutine of its own, racing this dispatch.
		r.observeNames(whatsAppHistoryNameObservations(data))
		return
	default:
		return // status, non-blocking data: not messages
	}
	r.mu.Lock()
	client := r.client
	r.lastHistoryAt = time.Now()
	ob := r.outbox
	r.mu.Unlock()
	if client == nil || ob == nil {
		return
	}
	records, skipped := normalizeWhatsAppHistory(data, client.ParseWebMessage, r.normalizeContext())
	// Observed after the chunk's own PN/LID mappings were learned, so each
	// name lands on the identity the chunk's chats were written under. The
	// mapped people are refreshed too: a pair can join a known chat to a name
	// kept under its LID, and the chunk may say nothing else about them.
	r.observeNames(whatsAppHistoryNameObservations(data), whatsAppHistoryMappedPeople(data)...)
	admitted := r.appendHistoryChunk(ob, records)
	whole := admitted == len(records)
	records = records[:admitted]
	r.mu.Lock()
	r.historySynced += int64(countWhatsAppMessages(records))
	r.mu.Unlock()
	if skipped > 0 {
		r.log("history chunk: some entries skipped")
	}
	r.kickUploader()
	if data.GetSyncType() != waHistorySync.HistorySync_FULL && data.GetProgress() >= 100 {
		if !whole {
			// A pause, shutdown or outbox failure cut the final chunk
			// short: its suffix was never queued, so the sync is not
			// complete and must not be persisted or reported as such.
			r.log("final history chunk only partly stored; history not marked complete")
			return
		}
		r.completeHistory()
	}
}

func (r *whatsAppLinkRunner) completeHistory() {
	r.mu.Lock()
	if r.historyComplete {
		r.mu.Unlock()
		return
	}
	r.historyComplete = true
	state := r.state
	r.mu.Unlock()
	if state == waStateSyncingHistory {
		r.setState(waStateConnected, "")
	}
	r.sup.persist()
	r.reportState(map[string]any{"historySyncComplete": true})
	r.log("history sync complete")
}

func (r *whatsAppLinkRunner) onLiveMessage(evt *events.Message) {
	if !evt.Info.IsGroup && !evt.Info.IsFromMe && evt.Info.PushName != "" {
		// The peer's profile name, ranked by the book (whatsapp_names.go).
		r.observeNames([]whatsAppNameObservation{{
			Primary: evt.Info.Sender, Alt: evt.Info.SenderAlt, Names: map[string]string{waNamePush: evt.Info.PushName},
		}})
	}
	records := normalizeWhatsAppMessage(evt, waSourceLive, r.normalizeContext())
	r.appendLiveNamed(records, evt.Info.IsGroup)
}

// withConversationRecord hands store one live message's records, led by its
// chat's record the first time this runner sees the chat live, and whenever a
// direct chat's name decision changed (the book's winner, for incoming and own
// messages alike, or isSelf for the linked account's own chat). The rows mark
// the chat known and must commit with the records, so store runs under the
// book's lock (commitConversation). A text this computer sent itself is queued
// this way too (whatsapp_send.go). It returns store's error.
func (r *whatsAppLinkRunner) withConversationRecord(records []whatsAppRecord, isGroup bool, store func([]whatsAppRecord, []whatsAppNameRow) error) error {
	if len(records) == 0 {
		return store(records, nil)
	}
	chat := records[0].ChatJid
	r.mu.Lock()
	first := !r.seenChats[chat]
	r.seenChats[chat] = true
	book := r.names
	r.mu.Unlock()
	jid, err := types.ParseJID(chat)
	if book == nil || err != nil {
		if first {
			records = append([]whatsAppRecord{whatsAppConversationRecord(chat, isGroup)}, records...)
		}
		return store(records, nil)
	}
	return book.commitConversation(jid, first, records, store)
}

func (r *whatsAppLinkRunner) appendLive(records []whatsAppRecord) {
	if len(records) == 0 {
		return
	}
	r.mu.Lock()
	ob := r.outbox
	r.mu.Unlock()
	if ob == nil {
		return
	}
	if err := ob.Append(records, false); err != nil {
		r.log("live message not stored: " + err.Error())
		return
	}
	r.liveAppended(records)
}

// liveAppended counts live records just stored in the outbox and wakes the
// uploader for them.
func (r *whatsAppLinkRunner) liveAppended(records []whatsAppRecord) {
	r.mu.Lock()
	r.liveSynced += int64(countWhatsAppMessages(records))
	r.mu.Unlock()
	r.kickUploader()
}

func countWhatsAppMessages(records []whatsAppRecord) int {
	n := 0
	for _, rec := range records {
		if rec.Kind == waRecordMessage && rec.Op == waOpNew {
			n++
		}
	}
	return n
}

/* -------------------------------- uploads -------------------------------- */

func (r *whatsAppLinkRunner) kickUploader() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *whatsAppLinkRunner) uploadLoop() {
	attempt := 0
	for {
		wait := whatsAppUploadIdlePoll
		sent, outcome := r.uploadOnce(r.ctx)
		switch outcome {
		case whatsAppUploadRetry:
			wait = backoffWithJitter(attempt, whatsAppUploadBackoffMin, whatsAppUploadBackoffMax)
			if sent.RetryAfter > wait {
				wait = sent.RetryAfter
			}
			attempt++
		case whatsAppUploadSent:
			attempt = 0
			wait = 0
		case whatsAppUploadStop:
			return
		default:
			attempt = 0
		}
		if wait == 0 {
			if r.ctx.Err() != nil {
				return
			}
			continue
		}
		select {
		case <-r.ctx.Done():
			return
		case <-r.wake:
		case <-time.After(wait):
		}
	}
}

type whatsAppUploadOutcome int

const (
	whatsAppUploadIdle whatsAppUploadOutcome = iota
	whatsAppUploadSent
	whatsAppUploadRetry
	whatsAppUploadStop
)

// uploadOnce sends the oldest batch. 2xx acks, unless the ack passes the
// batch's own end (rebaseBehindCloud); 400 narrows the refused range down by
// halves until a single record is refused, and drops only that one (a bad
// record must neither wedge the queue nor take the valid records around it
// with it); 401/403 pauses uploads; 409 fences; 429, 5xx and transport errors
// are retried with backoff, as exactly the same range (unsettledTo): the
// cloud may have applied it, and a lost 2xx then comes back as an exact
// replay, acked at the batch's own end.
func (r *whatsAppLinkRunner) uploadOnce(ctx context.Context) (whatsAppSyncResult, whatsAppUploadOutcome) {
	r.mu.Lock()
	ob, gen, paused := r.outbox, r.generation, time.Now().Before(r.uploadPausedTil)
	limit, unsettledTo := r.narrowLimit, r.unsettledTo
	r.mu.Unlock()
	if ob == nil {
		return whatsAppSyncResult{}, whatsAppUploadStop
	}
	if paused || r.sup.isPaused() {
		return whatsAppSyncResult{}, whatsAppUploadIdle
	}
	batch, err := ob.NextUpTo(limit)
	if err != nil {
		r.log("outbox read failed: " + err.Error())
		return whatsAppSyncResult{}, whatsAppUploadRetry
	}
	if batch == nil {
		return whatsAppSyncResult{}, whatsAppUploadIdle
	}
	if unsettledTo > 0 {
		if batch.SeqFrom > unsettledTo {
			// The unsettled range is gone from the queue: nothing to repeat.
			r.mu.Lock()
			r.unsettledTo = 0
			r.mu.Unlock()
		} else if batch.SeqTo > unsettledTo {
			// A batch is a contiguous range: record i holds SeqFrom+i.
			batch.Records = batch.Records[:unsettledTo-batch.SeqFrom+1]
			batch.SeqTo = unsettledTo
		}
	}
	res := r.sup.transport.Post(ctx, map[string]any{
		"v": 1, "linkId": r.linkID, "generation": gen, "kind": waSyncKindBatch,
		"seqFrom": batch.SeqFrom, "seqTo": batch.SeqTo, "records": batch.Records,
	})
	// Only a 2xx, a 400 or a 409 says what the cloud did with the range. A
	// 401/403 is refused before ingest and settles nothing (an earlier
	// unknown outcome stays unknown); any other answer, or none, leaves this
	// range's outcome unknown until the same range is sent again.
	r.mu.Lock()
	switch {
	case res.Status/100 == 2 || res.Status == 400 || res.Status == 409:
		r.unsettledTo = 0
	case res.Status == 401 || res.Status == 403:
	default:
		r.unsettledTo = max(r.unsettledTo, batch.SeqTo)
	}
	r.mu.Unlock()
	switch {
	case res.Status/100 == 2:
		acked := batch.SeqTo
		if res.Body.AckedSeq != nil {
			if *res.Body.AckedSeq > batch.SeqTo {
				return res, r.rebaseBehindCloud(ob, batch, *res.Body.AckedSeq)
			}
			acked = *res.Body.AckedSeq
		}
		ackErr := ob.Ack(acked)
		if ackErr != nil {
			r.log("outbox ack failed: " + ackErr.Error())
		}
		r.mu.Lock()
		if ackErr != nil {
			// The cloud holds the range but the rows are still queued, as if
			// its 2xx had been lost: send exactly it again (unsettledTo), so
			// it comes back as a replay acked at its own end and the Ack is
			// retried - rather than grown by rows queued since, refused for
			// one of them, narrowed below that end and renumbered.
			r.unsettledTo = max(r.unsettledTo, acked)
		}
		r.lastAckedSeq = max(r.lastAckedSeq, acked)
		if r.narrowLimit > 0 && acked >= r.narrowTo {
			// The whole refused range went through: the refusal did not
			// reproduce, so nothing is dropped and full batches resume.
			r.narrowLimit, r.narrowTo = 0, 0
		}
		r.mu.Unlock()
		if ackErr == nil {
			// Messages the cloud now holds may have media to bring in.
			r.kickMedia()
		}
		// A failing Ack (a full disk, say) backs off rather than posting the
		// same range again at once.
		if acked < batch.SeqFrom || ackErr != nil {
			return res, whatsAppUploadRetry
		}
		return res, whatsAppUploadSent
	case res.Status == 400:
		// Some record in this range is invalid, but the answer does not
		// say which. Dropping the range, or even its head, would silently
		// lose valid messages the cloud never ingested: halve the batch
		// until one record alone is refused, and drop only that record.
		if len(batch.Records) == 1 {
			r.log("record refused as invalid (" + res.Body.Code + "); dropping it")
			_ = ob.Ack(batch.SeqFrom)
			r.mu.Lock()
			r.narrowLimit, r.narrowTo = 0, 0
			r.mu.Unlock()
			return res, whatsAppUploadRetry
		}
		r.log("batch refused as invalid (" + res.Body.Code + "); narrowing it down")
		r.mu.Lock()
		r.narrowLimit, r.narrowTo = len(batch.Records)/2, batch.SeqTo
		r.mu.Unlock()
		return res, whatsAppUploadRetry
	case res.Status == 401 || res.Status == 403:
		r.mu.Lock()
		r.uploadPausedTil = time.Now().Add(whatsAppAuthPause)
		r.mu.Unlock()
		return res, whatsAppUploadIdle
	case res.Status == 409:
		r.fence()
		return res, whatsAppUploadStop
	default:
		return res, whatsAppUploadRetry
	}
}

// rebaseBehindCloud answers an ack past the batch's own end: the cloud acked
// the batch as a replay and wrote none of it, because it holds sequences this
// batch never reached. Usually they are an earlier numbering of this outbox
// (outbox.db rolled back or restored; see Rebase); rarely, a second uploader
// overlapped this one on the link and sent these rows first, and the re-send
// is idempotent. A batch whose 2xx was lost, or whose local Ack failed, does
// not end up here: it is retried as the same range (unsettledTo) and comes
// back acked at its own end. The queued rows move above the watermark and go again, rather than
// being deleted.
func (r *whatsAppLinkRunner) rebaseBehindCloud(ob *whatsAppOutbox, batch *whatsAppOutboxBatch, watermark int64) whatsAppUploadOutcome {
	moved, err := ob.Rebase(watermark)
	if err != nil {
		r.log("outbox renumbering failed: " + err.Error())
		return whatsAppUploadRetry
	}
	r.log("the cloud acked through " + strconv.FormatInt(watermark, 10) +
		", past this batch (" + strconv.FormatInt(batch.SeqFrom, 10) + ".." + strconv.FormatInt(batch.SeqTo, 10) +
		"): it holds sequences the batch never reached (an earlier numbering of this outbox, or a second uploader); renumbered " +
		strconv.FormatInt(moved, 10) + " queued records above it")
	r.mu.Lock()
	r.lastAckedSeq = max(r.lastAckedSeq, watermark)
	// The narrowing (a 400's) named sequences that no longer exist.
	r.narrowLimit, r.narrowTo = 0, 0
	r.mu.Unlock()
	r.kickMedia()
	if moved == 0 {
		return whatsAppUploadRetry
	}
	return whatsAppUploadSent
}

// flush uploads until the outbox is empty or ctx ends.
func (r *whatsAppLinkRunner) flush(ctx context.Context) {
	for ctx.Err() == nil {
		res, outcome := r.uploadOnce(ctx)
		switch outcome {
		case whatsAppUploadSent:
			continue
		case whatsAppUploadRetry:
			wait := max(res.RetryAfter, whatsAppUploadBackoffMin)
			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
		default:
			return
		}
	}
}

/* ----------------------------- state reports ----------------------------- */

func (r *whatsAppLinkRunner) diagnostics() map[string]any {
	r.mu.Lock()
	cutoff := time.Now().Add(-24 * time.Hour)
	kept := r.reconnects[:0]
	for _, t := range r.reconnects {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	r.reconnects = kept
	d := map[string]any{
		"clientVersion":         whatsAppClientVersion(),
		"agentVersion":          Version,
		"reconnectCount24h":     len(kept),
		"historyMessagesSynced": r.historySynced,
		"liveMessagesSynced":    r.liveSynced,
		"lastAckedSeq":          r.lastAckedSeq,
	}
	if !r.lastEventAt.IsZero() {
		d["lastEventAt"] = r.lastEventAt.UnixMilli()
	}
	if r.errorCode != "" {
		d["lastErrorCode"] = r.errorCode
		d["lastErrorAt"] = r.lastErrorAt.UnixMilli()
	}
	ob := r.outbox
	r.mu.Unlock()
	// Depth waits for the outbox lock, which a long Append or Rebase holds:
	// asked under r.mu, a heartbeat would hold every event (handleEvent takes
	// r.mu first) behind that write.
	if ob != nil {
		d["outboxDepth"] = ob.Depth()
	}
	return d
}

// reportState posts the current state (best effort, bounded retries).
func (r *whatsAppLinkRunner) reportState(extra map[string]any) {
	r.mu.Lock()
	payload := map[string]any{
		"v": 1, "linkId": r.linkID, "generation": r.generation, "kind": waSyncKindState, "state": r.state,
	}
	if r.errorCode != "" {
		payload["errorCode"] = r.errorCode
	}
	if r.accountPhone != "" {
		payload["accountPhone"] = r.accountPhone
	}
	if r.accountName != "" {
		payload["accountName"] = r.accountName
	}
	if r.historyComplete {
		payload["historySyncComplete"] = true
	}
	r.mu.Unlock()
	if names := r.contactNamesReport(); names != nil {
		payload["contactNames"] = names
	}
	for k, v := range extra {
		payload[k] = v
	}
	payload["diagnostics"] = r.diagnostics()
	r.postControl(payload)
}

// postControl sends a non-batch report with a few retries. 409 fences.
// answered is whether the cloud gave the report a final answer: accepted,
// fenced (409) or refused (400, 401, 403). It is false when every attempt
// failed with a transport error, 429 or 5xx, or a pause or a shutdown cut
// the attempts short.
func (r *whatsAppLinkRunner) postControl(payload map[string]any) (answered bool) {
	for attempt := 0; attempt < whatsAppControlAttempts; attempt++ {
		if r.sup.isPaused() {
			return false
		}
		res := r.sup.transport.Post(r.sup.ctx, payload)
		switch {
		case res.Status/100 == 2:
			return true
		case res.Status == 409:
			r.fence()
			return true
		case res.Status == 400 || res.Status == 401 || res.Status == 403:
			r.log("report refused: " + res.Body.Code)
			return true
		}
		wait := backoffWithJitter(attempt, whatsAppUploadBackoffMin, 30*time.Second)
		if res.RetryAfter > wait {
			wait = res.RetryAfter
		}
		select {
		case <-r.sup.ctx.Done():
			return false
		case <-time.After(wait):
		}
	}
	return false
}

func (r *whatsAppLinkRunner) heartbeat() {
	if r.sup.isPaused() {
		return
	}
	r.mu.Lock()
	gen := r.generation
	r.mu.Unlock()
	payload := map[string]any{
		"v": 1, "linkId": r.linkID, "generation": gen, "kind": waSyncKindHeartbeat, "diagnostics": r.diagnostics(),
	}
	if names := r.contactNamesReport(); names != nil {
		payload["contactNames"] = names
	}
	res := r.sup.transport.Post(r.ctx, payload)
	switch {
	case res.Status == 409:
		r.fence()
	case res.Status/100 == 2:
		r.mu.Lock()
		r.uploadPausedTil = time.Time{} // credentials work again
		r.mu.Unlock()
	}
}

// heartbeatLoop sends the 60 s heartbeat and runs the two timers: history
// "quiet" completion and the 30-minute connect-failing report.
func (r *whatsAppLinkRunner) heartbeatLoop() {
	t := time.NewTicker(whatsAppHeartbeatInterval)
	defer t.Stop()
	r.heartbeat()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-t.C:
		}
		r.heartbeat()
		r.checkTimers(time.Now())
	}
}

func (r *whatsAppLinkRunner) checkTimers(now time.Time) {
	r.mu.Lock()
	state, failingSince, code := r.state, r.failingSince, r.errorCode
	terminal := r.terminalError
	lastHistory := r.lastHistoryAt
	if lastHistory.IsZero() {
		lastHistory = r.connectedAt
	}
	connected := r.client != nil && r.client.IsConnected()
	r.mu.Unlock()
	if state == waStateSyncingHistory && !lastHistory.IsZero() && now.Sub(lastHistory) >= whatsAppHistoryQuiet {
		r.completeHistory()
	}
	if connected {
		r.mu.Lock()
		r.failingSince = time.Time{}
		r.mu.Unlock()
		if state == waStateError && code == waErrConnectFailing {
			next := waStateConnected
			if !r.localLink().HistoryComplete {
				next = waStateSyncingHistory
			}
			r.setState(next, "")
			r.reportState(nil)
		}
		return
	}
	// A terminal error (outdated client, restricted account) needs an
	// upgrade or account action, not a retry: failingSince may predate it
	// from an earlier transient failure, but the terminal code must stand.
	if terminal == "" && !failingSince.IsZero() && now.Sub(failingSince) >= whatsAppConnectFailingAfter && code != waErrConnectFailing {
		r.setState(waStateError, waErrConnectFailing)
		r.reportState(nil)
		r.log("still failing to connect; retrying")
	}
}
