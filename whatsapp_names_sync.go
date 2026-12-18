// whatsapp_names_sync.go — the link runner's side of chat names
// (whatsapp_names.go): name events in, name records out, the resumable
// reconcile pass and the __whatsapp_known_chats__ seed.
//
// Reconcile runs after app-state's critical_unblock_low sync completes (where
// whatsmeow mass-writes the saved contacts without an event per contact),
// after every connect, and once the known-chats seed is complete. It walks
// the known chats in pages of whatsAppNamesReconcilePage, appending name-only
// records for the ones whose winner changed; each page commits with its
// cursor, so a restart or an outbox at its caps resumes the pass instead of
// dropping it, and it waits for room like a history chunk, so live messages
// go first. No line here logs a name or a JID.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// whatsAppNamesReconcilePage is how many known chats one reconcile page
// decides and commits together.
const whatsAppNamesReconcilePage = 200

// whatsAppNamesRetryAfter spaces a reconcile pass that could not run (the
// contact store unreadable, an outbox write refused) from its retry.
var whatsAppNamesRetryAfter = 30 * time.Second

// whatsAppKnownChatsCommand is shared-constants WHATSAPP_COMMAND_TYPES.KNOWN_CHATS.
const whatsAppKnownChatsCommand = "__whatsapp_known_chats__"

// whatsAppKnownChatsParams is one part of the cloud's list of the link's
// direct chats. The last part carries total; parts are numbered from 0.
type whatsAppKnownChatsParams struct {
	LinkID     string   `json:"linkId"`
	Generation int64    `json:"generation"`
	SeedID     string   `json:"seedId"`
	Part       *int     `json:"part"`
	Total      *int     `json:"total,omitempty"`
	ChatJids   []string `json:"chatJids"`
}

// whatsAppNamesSeed is the seed's progress in meta: the parts held of one
// seedId, and its total once the last part came.
type whatsAppNamesSeed struct {
	ID    string `json:"id"`
	Parts []int  `json:"parts"`
	Total int    `json:"total,omitempty"`
}

func (s whatsAppNamesSeed) complete() bool {
	if s.Total <= 0 {
		return false
	}
	for i := 0; i < s.Total; i++ {
		if !slices.Contains(s.Parts, i) {
			return false
		}
	}
	return true
}

// whatsAppKnownChatsMaxParts bounds a part number and a total: the cloud
// packs about 100 chats a part.
const whatsAppKnownChatsMaxParts = 100000

func parseWhatsAppKnownChatsParams(cmd commandMsg) (whatsAppKnownChatsParams, error) {
	var p whatsAppKnownChatsParams
	if len(cmd.Args) != 1 {
		return p, errors.New("expected one JSON argument")
	}
	if len(cmd.Args[0]) > whatsAppCommandParamsMaxBytes {
		return p, errors.New("parameters exceed the command bound")
	}
	if err := json.Unmarshal([]byte(cmd.Args[0]), &p); err != nil {
		return p, errors.New("argument is not JSON")
	}
	switch {
	case !validWhatsAppLinkID(p.LinkID) || p.Generation <= 0:
		return p, errors.New("missing linkId / generation")
	case p.SeedID == "" || len(p.SeedID) > 64:
		return p, errors.New("missing or malformed seedId")
	case p.Part == nil || *p.Part < 0 || *p.Part >= whatsAppKnownChatsMaxParts:
		return p, errors.New("missing or malformed part")
	case p.Total != nil && (*p.Total <= *p.Part || *p.Total > whatsAppKnownChatsMaxParts):
		return p, errors.New("malformed total")
	}
	return p, nil
}

// knownChats applies one seed part to the link's runner, fenced by
// generation like __whatsapp_resync_state__.
func (s *whatsAppSupervisor) knownChats(p whatsAppKnownChatsParams) {
	r := s.runner(p.LinkID)
	if r == nil || r.generationNow() != p.Generation {
		return
	}
	r.applyKnownChats(p)
}

/* ------------------------------- the runner ------------------------------ */

func (r *whatsAppLinkRunner) nameStores() (*whatsAppNameBook, *whatsAppOutbox, whatsAppClient) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.names, r.outbox, r.client
}

// contactNamesReport is the state and heartbeat reports' contactNames: the
// cloud's signal that this agent ranks names, and whether it holds the whole
// known-chats seed. Nil while the stores are closed.
func (r *whatsAppLinkRunner) contactNamesReport() map[string]any {
	_, ob, _ := r.nameStores()
	if ob == nil {
		return nil
	}
	return map[string]any{"seeded": ob.nameMeta(whatsAppNamesMetaSeeded) == "1"}
}

// observeNames records observations and sends a name-only refresh for the
// known chats among the people they changed, and among also.
func (r *whatsAppLinkRunner) observeNames(obs []whatsAppNameObservation, also ...types.JID) {
	book, _, _ := r.nameStores()
	if book == nil || (len(obs) == 0 && len(also) == 0) {
		return
	}
	peers, err := book.observe(obs)
	if err != nil {
		r.log("contact names not stored: " + err.Error())
	}
	seen := make(map[types.JID]bool, len(peers)+len(also))
	for _, peer := range peers {
		seen[peer] = true
	}
	for _, j := range also {
		if peer, ok := book.canonical(j, types.EmptyJID); ok && !seen[peer] {
			seen[peer] = true
			peers = append(peers, peer)
		}
	}
	r.refreshNames(peers)
}

// refreshNames appends name-only records for the known chats among peers
// whose decision changed.
func (r *whatsAppLinkRunner) refreshNames(peers []types.JID) {
	book, ob, _ := r.nameStores()
	if book == nil || ob == nil || len(peers) == 0 {
		return
	}
	var appended []whatsAppRecord
	if _, err := book.commitRefresh(peers, false, func(records []whatsAppRecord, rows []whatsAppNameRow) error {
		if len(records) == 0 && len(rows) == 0 {
			return nil
		}
		appended = records
		return ob.AppendNamed(records, false, rows, nil)
	}); err != nil {
		r.log("contact names not stored: " + err.Error())
		return
	}
	if len(appended) > 0 {
		r.liveAppended(appended)
	}
}

// appendLiveNamed queues one live message's records, led by its chat's
// conversation record (withConversationRecord), with the name rows that go
// with them, all under the book's lock.
func (r *whatsAppLinkRunner) appendLiveNamed(records []whatsAppRecord, isGroup bool) {
	_, ob, _ := r.nameStores()
	if ob == nil {
		return
	}
	var stored []whatsAppRecord
	if err := r.withConversationRecord(records, isGroup, func(recs []whatsAppRecord, rows []whatsAppNameRow) error {
		if len(recs) == 0 && len(rows) == 0 {
			return nil
		}
		if err := ob.AppendNamed(recs, false, rows, nil); err != nil {
			return err
		}
		stored = recs
		return nil
	}); err != nil {
		r.log("live records not stored: " + err.Error())
		return
	}
	if len(stored) > 0 {
		r.liveAppended(stored)
	}
}

// onNameEvent routes whatsmeow's name events into the book.
func (r *whatsAppLinkRunner) onNameEvent(raw any) {
	switch evt := raw.(type) {
	case *events.Contact:
		// A full sync's contacts arrive as one mass write and the
		// AppStateSyncComplete reconcile reads them; a nil Action is a
		// non-SET mutation (deletions are not followed).
		if evt.FromFullSync || evt.Action == nil {
			return
		}
		act := evt.Action
		pn, _ := whatsAppPersonForm(evt.JID)
		if lid, err := types.ParseJID(act.GetLidJID()); err == nil && lid.Server == types.HiddenUserServer {
			r.learnPair(pn, lid)
		}
		names := map[string]string{}
		if u := act.GetUsername(); u != "" {
			names[waNameContactUser] = u
		}
		r.observeNames([]whatsAppNameObservation{{
			Primary: evt.JID, Names: names, Replace: []string{waNameContactUser},
			Stamps: map[string]string{waNameStoreFull: act.GetFullName(), waNameStoreFirst: act.GetFirstName()},
			At:     whatsAppEventMillis(evt.Timestamp),
		}}, evt.JID)
	case *events.AppState:
		if len(evt.Index) < 2 || evt.Index[0] != appstate.IndexLIDContact || evt.SyncActionValue == nil {
			return
		}
		act := evt.GetLidContactAction()
		lid, err := types.ParseJID(evt.Index[1])
		if act == nil || err != nil || lid.Server != types.HiddenUserServer {
			return
		}
		names := map[string]string{}
		for key, value := range map[string]string{
			waNameLidFull: act.GetFullName(), waNameLidFirst: act.GetFirstName(), waNameLidUser: act.GetUsername(),
		} {
			if value != "" {
				names[key] = value
			}
		}
		r.observeNames([]whatsAppNameObservation{{
			Primary: lid, Names: names, Replace: []string{waNameLidFull, waNameLidFirst, waNameLidUser},
			At: evt.GetTimestamp(),
		}})
	// A profile or business name change replaces its source: a new value
	// that is ineligible (the "-" placeholder, or empty) drops the old one
	// rather than leaving it to win.
	case *events.PushName:
		r.observeNames([]whatsAppNameObservation{{
			Primary: evt.JID, Alt: evt.JIDAlt, Names: map[string]string{waNamePush: evt.NewPushName},
			Replace: []string{waNamePush},
		}})
	case *events.BusinessName:
		r.observeNames([]whatsAppNameObservation{{
			Primary: evt.JID, Names: map[string]string{waNameBusiness: evt.NewBusinessName},
			Replace: []string{waNameBusiness},
		}})
	case *events.AppStateSyncComplete:
		if evt.Name == appstate.WAPatchCriticalUnblockLow {
			r.scheduleNamesReconcile()
		}
	}
}

func whatsAppEventMillis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func (r *whatsAppLinkRunner) learnPair(pn, lid types.JID) {
	r.mu.Lock()
	identity := r.identity
	r.mu.Unlock()
	if identity != nil && !pn.IsEmpty() && !lid.IsEmpty() {
		identity.Learn(pn, lid)
	}
}

// appendHistoryNamed stores one history (part-)chunk, its direct chats'
// conversation records named from the book at the moment of the write
// (commitNamedHistory), with the name rows that go with them.
func (r *whatsAppLinkRunner) appendHistoryNamed(ob *whatsAppOutbox, records []whatsAppRecord) error {
	book, _, _ := r.nameStores()
	if book == nil {
		return ob.Append(records, true)
	}
	return book.commitNamedHistory(records, func(named []whatsAppRecord, rows []whatsAppNameRow) error {
		return ob.AppendNamed(named, true, rows, nil)
	})
}

/* ------------------------------- reconcile ------------------------------- */

// scheduleNamesReconcile records that a pass is due (it survives a restart)
// and wakes the names loop.
func (r *whatsAppLinkRunner) scheduleNamesReconcile() {
	_, ob, _ := r.nameStores()
	if ob == nil {
		return
	}
	if ob.nameMeta(whatsAppNamesMetaReconcilePending) != "1" {
		if err := ob.commitNames(nil, map[string]string{whatsAppNamesMetaReconcilePending: "1"}); err != nil {
			r.log("contact names reconcile not recorded: " + err.Error())
		}
	}
	select {
	case r.namesWake <- struct{}{}:
	default:
	}
}

// namesLoop runs reconcile passes: one owed from before a restart first, then
// one per wake. A pass that could not finish is retried later.
func (r *whatsAppLinkRunner) namesLoop() {
	if _, ob, _ := r.nameStores(); ob != nil && ob.nameMeta(whatsAppNamesMetaReconcilePending) == "1" {
		select {
		case r.namesWake <- struct{}{}:
		default:
		}
	}
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-r.namesWake:
		}
		if r.reconcileNames(r.ctx) {
			continue
		}
		select {
		case <-r.ctx.Done():
			return
		case <-time.After(whatsAppNamesRetryAfter):
			select {
			case r.namesWake <- struct{}{}:
			default:
			}
		}
	}
}

// reconcileNames runs one pass from the stored cursor to the end. done is
// false when it has to be tried again (the stores closed, the contact store
// unreadable, a write refused, the runner stopping).
func (r *whatsAppLinkRunner) reconcileNames(ctx context.Context) (done bool) {
	book, ob, client := r.nameStores()
	if book == nil || ob == nil || client == nil {
		return true // nothing open; the next open schedules its own pass
	}
	// One whole-store read: it proves the store readable and fills whatsmeow's
	// contact cache, so the per-person reads below are cheap. The result is
	// not kept: a page can wait minutes for outbox room, and names from before
	// the wait would overwrite what live contact events committed meanwhile.
	if _, err := client.AllContacts(ctx); err != nil {
		// An unreadable store must not read as every saved name gone.
		r.log("contact names reconcile: contact store not readable; retrying")
		return false
	}
	keys := ob.knownNameKeys()
	cursor := ob.nameMeta(whatsAppNamesMetaReconcileCursor)
	start := 0
	if cursor != "" {
		start = sort.SearchStrings(keys, cursor)
		if start < len(keys) && keys[start] == cursor {
			start++
		}
	}
	sent := 0
	for i := start; i < len(keys); i += whatsAppNamesReconcilePage {
		page := keys[i:min(i+whatsAppNamesReconcilePage, len(keys))]
		var peers []types.JID
		for _, k := range page {
			if row, ok := ob.nameRowByKey(k); ok {
				if j, err := types.ParseJID(row.JID); err == nil {
					peers = append(peers, j)
				}
			}
		}
		meta := map[string]string{whatsAppNamesMetaReconcileCursor: page[len(page)-1]}
		stored := 0
		for {
			if ctx.Err() != nil {
				return false
			}
			// Decided (contacts read included) only once there is room, and
			// written under the book's lock: a page decided before a wait
			// for room would write rows older than what live name events
			// committed meanwhile.
			err := errWhatsAppOutboxFull
			if ob.HasRoomForHistory() {
				stored, err = book.commitRefresh(peers, true, func(records []whatsAppRecord, rows []whatsAppNameRow) error {
					return ob.AppendNamed(records, true, rows, meta)
				})
			}
			if err == nil {
				break
			}
			if !errors.Is(err, errWhatsAppOutboxFull) {
				r.log("contact names reconcile page not stored: " + err.Error())
				return false
			}
			// At the cap, or with room for less than the page: let the
			// uploader drain before retrying the same page (live messages
			// go first; the cursor has not moved, so nothing is dropped).
			r.kickUploader()
			select {
			case <-ctx.Done():
				return false
			case <-time.After(whatsAppHistoryRoomPoll):
			}
		}
		if stored > 0 {
			sent += stored
			r.kickUploader()
		}
	}
	end := map[string]string{whatsAppNamesMetaReconcileCursor: ""}
	if len(r.namesWake) == 0 {
		end[whatsAppNamesMetaReconcilePending] = ""
	}
	if err := ob.commitNames(nil, end); err != nil {
		r.log("contact names reconcile end not recorded: " + err.Error())
	}
	if sent > 0 {
		r.log("contact names reconciled")
	}
	return true
}

/* ----------------------------- the seed part ----------------------------- */

// applyKnownChats marks a seed part's chats known, records the part, and
// refreshes those chats' names. When every part of the seedId is held the
// seed is complete and a full reconcile runs.
func (r *whatsAppLinkRunner) applyKnownChats(p whatsAppKnownChatsParams) {
	book, ob, _ := r.nameStores()
	if book == nil || ob == nil {
		return
	}
	complete := false
	records, peers, err := book.commitKnown(p.ChatJids, func(records []whatsAppRecord, rows []whatsAppNameRow) error {
		// Read and extended under the book's lock: parts arrive on
		// goroutines of their own, and two parts each writing back the
		// seed state they read would lose one of them.
		var seed whatsAppNamesSeed
		if raw := ob.nameMeta(whatsAppNamesMetaSeed); raw != "" {
			_ = json.Unmarshal([]byte(raw), &seed)
		}
		if seed.ID != p.SeedID {
			seed = whatsAppNamesSeed{ID: p.SeedID}
		}
		if !slices.Contains(seed.Parts, *p.Part) {
			seed.Parts = append(seed.Parts, *p.Part)
		}
		if p.Total != nil {
			seed.Total = *p.Total
		}
		encoded, err := json.Marshal(seed)
		if err != nil {
			return err
		}
		meta := map[string]string{whatsAppNamesMetaSeed: string(encoded)}
		done := seed.complete()
		if done {
			meta[whatsAppNamesMetaSeeded] = "1"
		}
		if err := ob.AppendNamed(records, false, rows, meta); err != nil {
			return err
		}
		complete = done
		return nil
	})
	if err != nil {
		r.log("known chats part not stored: " + err.Error())
		return
	}
	if len(records) > 0 {
		r.liveAppended(records)
	}
	if complete {
		r.log("known chats seed complete")
		r.scheduleNamesReconcile()
		return
	}
	// One contact lookup per chat in the part, not a whole-store read per
	// part: a large link's seed arrives as many parts.
	r.refreshNames(peers)
}
