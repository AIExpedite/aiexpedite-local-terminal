package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// uploadedConversations is every conversation record uploaded so far.
func uploadedConversations(h *supervisorHarness) []map[string]any {
	var out []map[string]any
	for _, b := range h.transport.find(func(p map[string]any) bool { return p["kind"] == waSyncKindBatch }) {
		for _, r := range b["records"].([]any) {
			if rec := r.(map[string]any); rec["kind"] == waRecordConversation {
				out = append(out, rec)
			}
		}
	}
	return out
}

// waitForConversation waits for an uploaded conversation record matching want.
func waitForConversation(t *testing.T, h *supervisorHarness, what string, want func(map[string]any) bool) map[string]any {
	t.Helper()
	var hit map[string]any
	waitFor(t, what, func() bool {
		for _, rec := range uploadedConversations(h) {
			if want(rec) {
				hit = rec
				return true
			}
		}
		return false
	})
	return hit
}

func noConversation(t *testing.T, h *supervisorHarness, what string, bad func(map[string]any) bool) {
	t.Helper()
	time.Sleep(150 * time.Millisecond)
	for _, rec := range uploadedConversations(h) {
		if bad(rec) {
			t.Fatalf("%s: %v", what, rec)
		}
	}
}

func TestWhatsAppNamesLiveMessagesCarryTheWinnerAndSelfIsYou(t *testing.T) {
	h, c := pairedHarness(t)
	// A peer's message names the chat with their push name (rank 6).
	c.emit(liveMsg(waPeer, waPeer, false, "IN1", &waE2E.Message{Conversation: proto.String("hi")}))
	rec := waitForConversation(t, h, "peer named", func(r map[string]any) bool {
		return r["chatJid"] == waPeer.String() && r["name"] == "Peer"
	})
	if rec["nameRank"].(float64) != waNameRankPush || rec["sourceUpdatedAt"] == nil || rec["isSelf"] != nil {
		t.Fatalf("peer record = %v", rec)
	}
	// A message to yourself: isSelf and clearName, never a name or number.
	c.emit(liveMsg(waMe, waMe, true, "SELF1", &waE2E.Message{Conversation: proto.String("note")}))
	self := waitForConversation(t, h, "self record", func(r map[string]any) bool { return r["chatJid"] == waMe.String() })
	if self["isSelf"] != true || self["clearName"] != true || self["name"] != nil || self["nameRank"] != nil {
		t.Fatalf("self record = %v", self)
	}
	// A group keeps no name decision.
	c.emit(liveMsg(waGroup, waPeer, false, "G1", &waE2E.Message{Conversation: proto.String("all")}))
	grp := waitForConversation(t, h, "group record", func(r map[string]any) bool { return r["chatJid"] == waGroup.String() })
	if grp["isSelf"] != nil || grp["nameRank"] != nil || grp["clearName"] != nil {
		t.Fatalf("group record = %v", grp)
	}
}

func TestWhatsAppNamesContactEditRefreshesAKnownChatWithoutAMessage(t *testing.T) {
	h, c := pairedHarness(t)
	c.emit(liveMsg(waPeer, waPeer, false, "IN1", &waE2E.Message{Conversation: proto.String("hi")}))
	waitForConversation(t, h, "peer known", func(r map[string]any) bool { return r["chatJid"] == waPeer.String() })
	// A full-sync contact is ignored: the AppStateSyncComplete reconcile reads them.
	c.setContact(waPeer, types.ContactInfo{FullName: "Peer Saved"})
	c.emit(&events.Contact{JID: waPeer, Timestamp: waTS, FromFullSync: true, Action: &waSyncAction.ContactAction{FullName: proto.String("Peer Saved")}})
	noConversation(t, h, "full-sync contact", func(r map[string]any) bool { return r["name"] == "Peer Saved" })
	// A SET mutation renames the chat with a name-only record.
	c.emit(&events.Contact{JID: waPeer, Timestamp: waTS.Add(time.Minute), Action: &waSyncAction.ContactAction{FullName: proto.String("Peer Saved")}})
	rec := waitForConversation(t, h, "contact refresh", func(r map[string]any) bool { return r["name"] == "Peer Saved" })
	if rec["nameRefresh"] != true || rec["nameRank"].(float64) != waNameRankSavedFull ||
		int64(rec["sourceUpdatedAt"].(float64)) != waTS.Add(time.Minute).UnixMilli() {
		t.Fatalf("refresh = %v", rec)
	}
}

func TestWhatsAppNamesLIDContactLandsOnThePNChat(t *testing.T) {
	h, c := pairedHarness(t)
	lid := types.NewJID("900000000000002", types.HiddenUserServer)
	c.mu.Lock()
	c.alternates = map[types.JID]types.JID{waPeer: lid, lid: waPeer}
	c.mu.Unlock()
	c.emit(liveMsg(waPeer, waPeer, false, "IN1", &waE2E.Message{Conversation: proto.String("hi")}))
	waitForConversation(t, h, "peer known", func(r map[string]any) bool { return r["chatJid"] == waPeer.String() })
	c.emit(&events.AppState{Index: []string{appstate.IndexLIDContact, lid.String()}, SyncActionValue: &waSyncAction.SyncActionValue{
		Timestamp:        proto.Int64(waTS.Add(time.Hour).UnixMilli()),
		LidContactAction: &waSyncAction.LidContactAction{FullName: proto.String("Lid Saved")},
	}})
	rec := waitForConversation(t, h, "lid refresh", func(r map[string]any) bool { return r["name"] == "Lid Saved" })
	if rec["chatJid"] != waPeer.String() {
		t.Fatalf("a lid_contact name opened a second chat: %v", rec)
	}
}

func TestWhatsAppNamesAppStateSyncCompleteReconciles(t *testing.T) {
	h, c := pairedHarness(t)
	c.emit(liveMsg(waPeer, waPeer, false, "IN1", &waE2E.Message{Conversation: proto.String("hi")}))
	waitForConversation(t, h, "peer known", func(r map[string]any) bool { return r["chatJid"] == waPeer.String() })
	// The mass write of a full sync: no per-contact event.
	c.setContact(waPeer, types.ContactInfo{FullName: "Mass Saved"})
	c.emit(&events.AppStateSyncComplete{Name: appstate.WAPatchRegular})
	noConversation(t, h, "another patch", func(r map[string]any) bool { return r["name"] == "Mass Saved" })
	c.emit(&events.AppStateSyncComplete{Name: appstate.WAPatchCriticalUnblockLow})
	rec := waitForConversation(t, h, "reconcile", func(r map[string]any) bool { return r["name"] == "Mass Saved" })
	if rec["nameRefresh"] != true {
		t.Fatalf("reconcile record = %v", rec)
	}
	r := h.sup.runner("lnk_1")
	waitFor(t, "pass recorded done", func() bool {
		return r.outbox.nameMeta(whatsAppNamesMetaReconcilePending) == "" && r.outbox.nameMeta(whatsAppNamesMetaReconcileCursor) == ""
	})
}

func TestWhatsAppNamesPushNameChunkAndBusinessNameRefresh(t *testing.T) {
	h, c := pairedHarness(t)
	other := types.NewJID("15550000003", types.DefaultUserServer)
	c.emit(liveMsg(other, other, true, "OUT1", &waE2E.Message{Conversation: proto.String("hi")}))
	waitForConversation(t, h, "other known", func(r map[string]any) bool { return r["chatJid"] == other.String() })
	c.emit(&events.HistorySync{Data: &waHistorySync.HistorySync{
		SyncType:  waHistorySync.HistorySync_PUSH_NAME.Enum(),
		Pushnames: []*waHistorySync.Pushname{{ID: proto.String(other.String()), Pushname: proto.String("Chunk Push")}},
	}})
	waitForConversation(t, h, "push chunk", func(r map[string]any) bool {
		return r["chatJid"] == other.String() && r["name"] == "Chunk Push" && r["nameRefresh"] == true
	})
	c.emit(&events.BusinessName{JID: other, NewBusinessName: "Other Bikes"})
	waitForConversation(t, h, "business", func(r map[string]any) bool {
		return r["chatJid"] == other.String() && r["name"] == "Other Bikes" && r["nameRank"].(float64) == waNameRankBusiness
	})
	// An own message to the peer carries the peer's winner, not a push name of ours.
	c.emit(&events.Contact{JID: other, Timestamp: waTS, Action: &waSyncAction.ContactAction{FirstName: proto.String("Otto")}})
	c.setContact(other, types.ContactInfo{FirstName: "Otto"})
	c.emit(&events.Contact{JID: other, Timestamp: waTS.Add(time.Second), Action: &waSyncAction.ContactAction{FirstName: proto.String("Otto")}})
	waitForConversation(t, h, "first name", func(r map[string]any) bool { return r["name"] == "Otto" })
}

// A push or business name changed to an ineligible value replaces the old
// local source instead of leaving it to win.
func TestWhatsAppNamesProfileNameChangeReplacesItsSource(t *testing.T) {
	h, c := pairedHarness(t)
	other := types.NewJID("15550000004", types.DefaultUserServer)
	c.emit(liveMsg(other, other, true, "OUT1", &waE2E.Message{Conversation: proto.String("hi")}))
	waitForConversation(t, h, "other known", func(r map[string]any) bool { return r["chatJid"] == other.String() })
	c.emit(&events.PushName{JID: other, NewPushName: "Old Push"})
	waitForConversation(t, h, "push", func(r map[string]any) bool { return r["chatJid"] == other.String() && r["name"] == "Old Push" })
	c.emit(&events.BusinessName{JID: other, NewBusinessName: "Old Bikes"})
	waitForConversation(t, h, "business", func(r map[string]any) bool { return r["chatJid"] == other.String() && r["name"] == "Old Bikes" })
	c.emit(&events.BusinessName{JID: other, OldBusinessName: "Old Bikes", NewBusinessName: ""})
	rec := waitForConversation(t, h, "business dropped", func(r map[string]any) bool {
		return r["chatJid"] == other.String() && r["name"] == "Old Push" && r["priorSourceEmpty"] == true
	})
	if rec["nameRank"].(float64) != waNameRankPush {
		t.Fatalf("fallback = %v", rec)
	}
	c.emit(&events.PushName{JID: other, OldPushName: "Old Push", NewPushName: "-"})
	waitForConversation(t, h, "push dropped", func(r map[string]any) bool { return r["chatJid"] == other.String() && r["clearName"] == true })
}

func TestWhatsAppNamesHistoryNamesAreRankedAndGroupsUnchanged(t *testing.T) {
	h, c := pairedHarness(t)
	web := func(chat types.JID, id string) *waHistorySync.HistorySyncMsg {
		return &waHistorySync.HistorySyncMsg{Message: liveWeb(chat, id)}
	}
	c.emit(&events.HistorySync{Data: &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_RECENT.Enum(),
		Conversations: []*waHistorySync.Conversation{
			{ID: proto.String(waPeer.String()), Name: proto.String("Hist Name"), DisplayName: proto.String("Hist Display"), Messages: []*waHistorySync.HistorySyncMsg{web(waPeer, "H1")}},
			{ID: proto.String(waGroup.String()), Name: proto.String("12345"), Messages: []*waHistorySync.HistorySyncMsg{web(waGroup, "H2")}},
			{ID: proto.String(waMe.String()), Name: proto.String("+1∙∙∙01"), Messages: []*waHistorySync.HistorySyncMsg{web(waMe, "H3")}},
		},
	}})
	peer := waitForConversation(t, h, "history peer", func(r map[string]any) bool { return r["chatJid"] == waPeer.String() && r["name"] != nil })
	if peer["name"] != "Hist Name" || peer["nameRank"].(float64) != waNameRankHistoryUnattributed || peer["nameRefresh"] != nil {
		t.Fatalf("history peer = %v", peer)
	}
	grp := waitForConversation(t, h, "history group", func(r map[string]any) bool { return r["chatJid"] == waGroup.String() })
	if grp["name"] != "12345" || grp["nameRank"] != nil {
		t.Fatalf("history group = %v", grp)
	}
	self := waitForConversation(t, h, "history self", func(r map[string]any) bool { return r["chatJid"] == waMe.String() })
	if self["isSelf"] != true || self["name"] != nil {
		t.Fatalf("history self = %v", self)
	}
}

// The runner's loops are never started: the link's own pass (a connect
// schedules one) would otherwise race the cursor this test plants, and name
// the page before it.
func TestWhatsAppNamesReconcileResumesFromItsCursor(t *testing.T) {
	_, _ = withWhatsAppTestEnv(t)
	sup := &whatsAppSupervisor{links: map[string]*whatsAppLinkRunner{}}
	sup.ctx, sup.cancel = context.WithCancel(context.Background())
	defer sup.cancel()
	sup.transport = &fakeWATransport{}
	r := sup.newRunner("lnk_names_cursor", "ws", 1)
	ob, _ := openTestOutbox(t, "lnk_names_cursor")
	defer ob.Close()
	c := &fakeWAClient{}
	book := newWhatsAppNameBook(ob, newWhatsAppIdentityResolver(ob, c.AlternateJID), c)
	r.mu.Lock()
	r.client, r.outbox, r.names = c, ob, book
	r.mu.Unlock()
	peers := []types.JID{
		types.NewJID("15550000021", types.DefaultUserServer),
		types.NewJID("15550000022", types.DefaultUserServer),
		types.NewJID("15550000023", types.DefaultUserServer),
	}
	var jids []string
	for _, p := range peers {
		jids = append(jids, p.String())
		c.setContact(p, types.ContactInfo{FullName: "Saved " + p.User})
	}
	// Seeded, but the pass did not run yet (a restart before it began).
	_, rows, _ := r.names.markKnown(jids)
	if err := ob.commitNames(rows, nil); err != nil {
		t.Fatal(err)
	}
	keys := ob.knownNameKeys()
	// A pass that already committed its first page before the restart.
	if err := ob.commitNames(nil, map[string]string{
		whatsAppNamesMetaReconcilePending: "1", whatsAppNamesMetaReconcileCursor: keys[0],
	}); err != nil {
		t.Fatal(err)
	}
	if !r.reconcileNames(r.ctx) {
		t.Fatal("pass did not finish")
	}
	batch, err := ob.Next()
	if err != nil || batch == nil {
		t.Fatalf("no name refreshes queued: %+v %v", batch, err)
	}
	var named, want []string
	for _, raw := range batch.Records {
		var rec whatsAppRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatal(err)
		}
		if !rec.NameRefresh {
			t.Fatalf("not a name-only record: %s", raw)
		}
		named = append(named, rec.ChatJid)
	}
	for _, k := range keys[1:] {
		row, _ := ob.nameRowByKey(k)
		want = append(want, row.JID)
	}
	slices.Sort(named)
	slices.Sort(want)
	if !slices.Equal(named, want) {
		t.Fatalf("pass resumed past the cursor named %v, want %v", named, want)
	}
	if ob.nameMeta(whatsAppNamesMetaReconcileCursor) != "" {
		t.Fatal("cursor kept after the pass")
	}
}

// uploadedConversationsAfter waits for n name-only records and returns them.
func uploadedConversationsAfter(t *testing.T, h *supervisorHarness, n int) []map[string]any {
	t.Helper()
	var out []map[string]any
	waitFor(t, "name refreshes", func() bool {
		out = out[:0]
		for _, rec := range uploadedConversations(h) {
			if rec["nameRefresh"] == true {
				out = append(out, rec)
			}
		}
		return len(out) >= n
	})
	time.Sleep(100 * time.Millisecond)
	out = out[:0]
	for _, rec := range uploadedConversations(h) {
		if rec["nameRefresh"] == true {
			out = append(out, rec)
		}
	}
	return out
}

func TestWhatsAppNamesKnownChatsSeedReportsSeeded(t *testing.T) {
	h, c := pairedHarness(t)
	other := types.NewJID("15550000031", types.DefaultUserServer)
	c.setContact(other, types.ContactInfo{FullName: "Seeded Saved"})
	part0, part1, total := 0, 1, 2
	h.sup.knownChats(whatsAppKnownChatsParams{LinkID: "lnk_1", Generation: 2, SeedID: "s1", Part: &part1, Total: &total, ChatJids: []string{other.String()}})
	r := h.sup.runner("lnk_1")
	waitForConversation(t, h, "seeded chat named", func(r map[string]any) bool { return r["chatJid"] == other.String() && r["name"] == "Seeded Saved" })
	if r.contactNamesReport()["seeded"] != false {
		t.Fatal("seeded with part 0 missing")
	}
	// A stale generation is fenced.
	h.sup.knownChats(whatsAppKnownChatsParams{LinkID: "lnk_1", Generation: 1, SeedID: "s1", Part: &part0, ChatJids: nil})
	time.Sleep(50 * time.Millisecond)
	if r.contactNamesReport()["seeded"] != false {
		t.Fatal("a fenced part completed the seed")
	}
	h.sup.knownChats(whatsAppKnownChatsParams{LinkID: "lnk_1", Generation: 2, SeedID: "s1", Part: &part0, ChatJids: nil})
	if r.contactNamesReport()["seeded"] != true {
		t.Fatal("not seeded with every part held")
	}
	r.heartbeat()
	hb := h.transport.find(func(p map[string]any) bool { return p["kind"] == waSyncKindHeartbeat })
	if names, _ := hb[len(hb)-1]["contactNames"].(map[string]any); names["seeded"] != true {
		t.Fatalf("heartbeat contactNames = %v", hb[len(hb)-1]["contactNames"])
	}
}

func liveWeb(chat types.JID, id string) *waWeb.WebMessageInfo {
	return &waWeb.WebMessageInfo{Key: &waCommon.MessageKey{RemoteJID: proto.String(chat.String()), ID: proto.String(id)},
		MessageTimestamp: proto.Uint64(1_800_000_000), Message: &waE2E.Message{Conversation: proto.String("old")}}
}

// A page the outbox has some room for, but not all of, waits for the uploader
// to drain and is then stored whole: the pass never spins and never drops it.
func TestWhatsAppNamesReconcileWaitsForRoomForAWholePage(t *testing.T) {
	h, c := pairedHarness(t)
	r := h.sup.runner("lnk_1")
	prevMax, prevPoll := whatsAppOutboxMaxRecords, whatsAppHistoryRoomPoll
	whatsAppOutboxMaxRecords, whatsAppHistoryRoomPoll = 4, 5*time.Millisecond
	defer func() { whatsAppOutboxMaxRecords, whatsAppHistoryRoomPoll = prevMax, prevPoll }()
	var jids []string
	for _, u := range []string{"15550000031", "15550000032", "15550000033"} {
		p := types.NewJID(u, types.DefaultUserServer)
		jids = append(jids, p.String())
		c.setContact(p, types.ContactInfo{FullName: "Saved " + u})
	}
	_, rows, _ := r.names.markKnown(jids)
	// Two records already queued: room is left, but not for a page of three.
	if err := r.outbox.AppendNamed([]whatsAppRecord{
		textRecord("15550000039@s.whatsapp.net", "Q1", "a"),
		textRecord("15550000039@s.whatsapp.net", "Q2", "b"),
	}, false, rows, nil); err != nil {
		t.Fatal(err)
	}
	if !r.reconcileNames(r.ctx) {
		t.Fatal("pass did not finish")
	}
	if got := len(uploadedConversationsAfter(t, h, 3)); got < 3 {
		t.Fatalf("name refreshes = %d", got)
	}
}

// A reconcile page that waited for outbox room reads contacts when it is
// written: a saved name edited during the wait is neither overwritten nor
// re-sent under its old value. A contact store that stops answering fails the
// page without moving the cursor, so the retry still names it.
func TestWhatsAppNamesReconcileReadsContactsAfterItsWait(t *testing.T) {
	_, _ = withWhatsAppTestEnv(t)
	prevMax, prevPoll := whatsAppOutboxMaxRecords, whatsAppHistoryRoomPoll
	whatsAppOutboxMaxRecords, whatsAppHistoryRoomPoll = 2, 5*time.Millisecond
	defer func() { whatsAppOutboxMaxRecords, whatsAppHistoryRoomPoll = prevMax, prevPoll }()
	sup := &whatsAppSupervisor{links: map[string]*whatsAppLinkRunner{}}
	sup.ctx, sup.cancel = context.WithCancel(context.Background())
	defer sup.cancel()
	sup.transport = &fakeWATransport{}
	r := sup.newRunner("lnk_names_wait", "ws", 1)
	ob, _ := openTestOutbox(t, "lnk_names_wait")
	defer ob.Close()
	c := &fakeWAClient{}
	book := newWhatsAppNameBook(ob, newWhatsAppIdentityResolver(ob, c.AlternateJID), c)
	r.mu.Lock()
	r.client, r.outbox, r.names = c, ob, book
	r.mu.Unlock()
	c.setContact(nameBobPN, types.ContactInfo{FullName: "Old Bob"})
	_, rows, _ := book.markKnown([]string{nameBobPN.String()})
	if err := ob.AppendNamed([]whatsAppRecord{
		textRecord("15550000099@s.whatsapp.net", "L1", "x"), textRecord("15550000099@s.whatsapp.net", "L2", "x"),
	}, false, rows, nil); err != nil {
		t.Fatal(err)
	}
	start := func() chan bool {
		done := make(chan bool, 1)
		go func() { done <- r.reconcileNames(r.ctx) }()
		time.Sleep(50 * time.Millisecond) // the page is waiting for room
		return done
	}
	finish := func(done chan bool) bool {
		t.Helper()
		select {
		case ok := <-done:
			return ok
		case <-time.After(5 * time.Second):
			t.Fatal("pass never returned")
			return false
		}
	}

	done := start()
	c.setContact(nameBobPN, types.ContactInfo{FullName: "New Bob"})
	c.mu.Lock()
	c.contactsErr = errWhatsAppNoContactStore
	c.mu.Unlock()
	if err := ob.Ack(2); err != nil {
		t.Fatal(err)
	}
	if finish(done) {
		t.Fatal("a pass that could not read its contacts reported done")
	}
	if row, _ := ob.nameRow(nameBobPN.String()); row.Emitted != nil || ob.nameMeta(whatsAppNamesMetaReconcileCursor) != "" {
		t.Fatalf("the unread page was passed over: %+v", row)
	}
	c.mu.Lock()
	c.contactsErr = nil
	c.mu.Unlock()
	if !finish(start()) {
		t.Fatal("retry did not finish")
	}
	if got := queuedNames(t, ob); !slices.Equal(got, []string{"New Bob"}) {
		t.Fatalf("queued names = %v", got)
	}

	// Again at the cap, with the edit's own event committing during the wait.
	if err := ob.Append([]whatsAppRecord{textRecord("15550000099@s.whatsapp.net", "L3", "x")}, false); err != nil {
		t.Fatal(err)
	}
	done = start()
	c.setContact(nameBobPN, types.ContactInfo{FullName: "Newest Bob"})
	r.refreshNames([]types.JID{nameBobPN})
	if got := queuedNames(t, ob); !slices.Equal(got, []string{"New Bob", "Newest Bob"}) {
		t.Fatalf("queued names after the edit = %v", got)
	}
	batch, err := ob.Next()
	if err != nil || batch == nil {
		t.Fatal(err)
	}
	if err := ob.Ack(batch.SeqTo); err != nil {
		t.Fatal(err)
	}
	if !finish(done) {
		t.Fatal("pass did not finish")
	}
	if got := queuedNames(t, ob); len(got) != 0 {
		t.Fatalf("the pass re-sent %v after the edit", got)
	}
}

// queuedNames is the names on the name-only records in the outbox's next batch.
func queuedNames(t *testing.T, ob *whatsAppOutbox) []string {
	t.Helper()
	batch, err := ob.Next()
	if err != nil {
		t.Fatal(err)
	}
	if batch == nil {
		return nil
	}
	var out []string
	for _, raw := range batch.Records {
		var rec whatsAppRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatal(err)
		}
		if rec.NameRefresh {
			out = append(out, rec.Name)
		}
	}
	return out
}

// Parts are applied on goroutines of their own (one per command), and the
// cloud sends up to 8 back to back: every part must count, or the seed never
// completes. 64 parts make the lost update a reliable failure, not a rare one.
func TestWhatsAppNamesKnownChatsPartsAppliedConcurrentlyAllCount(t *testing.T) {
	h, _ := pairedHarness(t)
	r := h.sup.runner("lnk_1")
	const parts = 64
	total := parts
	var wg sync.WaitGroup
	for i := 0; i < parts; i++ {
		part := i
		p := whatsAppKnownChatsParams{LinkID: "lnk_1", Generation: 2, SeedID: "s-race", Part: &part,
			ChatJids: []string{types.NewJID(fmt.Sprintf("155500010%02d", i), types.DefaultUserServer).String()}}
		if i == parts-1 {
			p.Total = &total
		}
		wg.Add(1)
		go func() { defer wg.Done(); h.sup.knownChats(p) }()
	}
	wg.Wait()
	if r.contactNamesReport()["seeded"] != true {
		t.Fatalf("seed state after concurrent parts = %s", r.outbox.nameMeta(whatsAppNamesMetaSeed))
	}
}

// A history chunk waiting for outbox room is named when it is written: a
// saved name a contact event commits during the wait is kept, and is the
// name the chunk carries (decided before the wait, the chunk's older row
// would have overwritten it).
func TestWhatsAppNamesHistoryChunkNamedWhenWrittenNotBeforeItsWait(t *testing.T) {
	_, _ = withWhatsAppTestEnv(t)
	prevMax, prevPoll := whatsAppOutboxMaxRecords, whatsAppHistoryRoomPoll
	whatsAppOutboxMaxRecords, whatsAppHistoryRoomPoll = 2, 5*time.Millisecond
	defer func() { whatsAppOutboxMaxRecords, whatsAppHistoryRoomPoll = prevMax, prevPoll }()
	sup := &whatsAppSupervisor{links: map[string]*whatsAppLinkRunner{}}
	sup.ctx, sup.cancel = context.WithCancel(context.Background())
	defer sup.cancel()
	sup.transport = &fakeWATransport{}
	r := sup.newRunner("lnk_hist_names", "ws", 1)
	ob, _ := openTestOutbox(t, "lnk_hist_names")
	defer ob.Close()
	f := newNameBookFixture(t)
	book := newWhatsAppNameBook(ob, newWhatsAppIdentityResolver(newMemoryWhatsAppIdentityStore(), f.contacts.AlternateJID), f.contacts)
	r.mu.Lock()
	r.outbox, r.names = ob, book
	r.mu.Unlock()
	if err := ob.Append([]whatsAppRecord{textRecord("15550000099@s.whatsapp.net", "L1", "x"), textRecord("15550000099@s.whatsapp.net", "L2", "x")}, false); err != nil {
		t.Fatal(err)
	}
	chat := nameBobPN.String()
	got := make(chan int, 1)
	go func() {
		got <- r.appendHistoryChunk(ob, []whatsAppRecord{whatsAppConversationRecord(chat, false), textRecord(chat, "H1", "old")})
	}()
	time.Sleep(50 * time.Millisecond) // the chunk is waiting for room
	if _, err := book.observe([]whatsAppNameObservation{{Primary: nameBobPN, Names: map[string]string{waNameLidFull: "Saved Bob"}}}); err != nil {
		t.Fatal(err)
	}
	if err := ob.Ack(2); err != nil {
		t.Fatal(err)
	}
	select {
	case n := <-got:
		if n != 2 {
			t.Fatalf("admitted %d of 2", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("chunk never admitted")
	}
	if row, _ := ob.nameRow(chat); row.Slots[waNameLidFull].Name != "Saved Bob" || !row.Known {
		t.Fatalf("the saved name committed during the wait was lost: %+v", row)
	}
	batch, err := ob.Next()
	if err != nil || batch == nil || !strings.Contains(string(batch.Records[0]), `"Saved Bob"`) {
		t.Fatalf("the chunk did not carry the name current at its write: %+v %v", batch, err)
	}
}

// A lid_contact that arrives before its PN/LID mapping names the known
// phone-number chat as soon as a history chunk supplies the mapping, though
// the chunk says nothing else about the person.
func TestWhatsAppNamesHistoryMappingJoinsAnEarlierLIDContact(t *testing.T) {
	h, c := pairedHarness(t)
	lid := types.NewJID("900000000000002", types.HiddenUserServer)
	c.emit(liveMsg(waPeer, waPeer, false, "IN1", &waE2E.Message{Conversation: proto.String("hi")}))
	waitForConversation(t, h, "peer known", func(r map[string]any) bool { return r["chatJid"] == waPeer.String() })
	c.emit(&events.AppState{Index: []string{appstate.IndexLIDContact, lid.String()}, SyncActionValue: &waSyncAction.SyncActionValue{
		Timestamp:        proto.Int64(waTS.Add(time.Hour).UnixMilli()),
		LidContactAction: &waSyncAction.LidContactAction{FullName: proto.String("Lid Saved")},
	}})
	noConversation(t, h, "named before the mapping", func(r map[string]any) bool { return r["name"] == "Lid Saved" })
	c.emit(&events.HistorySync{Data: &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_RECENT.Enum(),
		PhoneNumberToLidMappings: []*waHistorySync.PhoneNumberToLIDMapping{
			{PnJID: proto.String(waPeer.String()), LidJID: proto.String(lid.String())},
		},
	}})
	rec := waitForConversation(t, h, "joined name", func(r map[string]any) bool { return r["name"] == "Lid Saved" })
	if rec["chatJid"] != waPeer.String() || rec["nameRefresh"] != true || rec["nameRank"].(float64) != waNameRankSavedFull {
		t.Fatalf("joined record = %v", rec)
	}
}
