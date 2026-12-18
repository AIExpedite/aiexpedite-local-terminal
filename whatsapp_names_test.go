package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
)

// fakeNameContacts is whatsmeow as the name book reads it.
type fakeNameContacts struct {
	own, ownLID types.JID
	alternates  map[types.JID]types.JID
	contacts    map[types.JID]types.ContactInfo
	err         error
}

func (f *fakeNameContacts) OwnJID() types.JID                  { return f.own }
func (f *fakeNameContacts) OwnLID() types.JID                  { return f.ownLID }
func (f *fakeNameContacts) AlternateJID(j types.JID) types.JID { return f.alternates[j] }
func (f *fakeNameContacts) Contact(_ context.Context, j types.JID) (types.ContactInfo, error) {
	if f.err != nil {
		return types.ContactInfo{}, f.err
	}
	return f.contacts[j], nil
}
func (f *fakeNameContacts) AllContacts(context.Context) (map[types.JID]types.ContactInfo, error) {
	return f.contacts, f.err
}

var (
	nameBobPN  = types.NewJID("15550000010", types.DefaultUserServer)
	nameBobLID = types.NewJID("900000000000010", types.HiddenUserServer)
	nameMeLID  = types.NewJID("900000000000001", types.HiddenUserServer)
)

type nameBookFixture struct {
	book     *whatsAppNameBook
	store    *memoryWhatsAppNameStore
	contacts *fakeNameContacts
	clock    int64
}

func newNameBookFixture(t *testing.T) *nameBookFixture {
	t.Helper()
	f := &nameBookFixture{
		store: newMemoryWhatsAppNameStore(),
		contacts: &fakeNameContacts{
			own: waMe, alternates: map[types.JID]types.JID{nameBobPN: nameBobLID, nameBobLID: nameBobPN},
			contacts: map[types.JID]types.ContactInfo{},
		},
		clock: 1_000,
	}
	f.book = f.newBook()
	return f
}

// newBook is a book over the same rows: what a restart opens.
func (f *nameBookFixture) newBook() *whatsAppNameBook {
	ir := newWhatsAppIdentityResolver(newMemoryWhatsAppIdentityStore(), f.contacts.AlternateJID)
	b := newWhatsAppNameBook(f.store, ir, f.contacts)
	b.now = func() time.Time { return time.UnixMilli(f.clock) }
	return b
}

func (f *nameBookFixture) tick() { f.clock += 1_000 }

func (f *nameBookFixture) observe(t *testing.T, primary types.JID, names map[string]string) {
	t.Helper()
	f.tick()
	if _, err := f.book.observe([]whatsAppNameObservation{{Primary: primary, Names: names}}); err != nil {
		t.Fatal(err)
	}
}

// refresh returns Bob's name-only record, or nil when nothing is sent, and
// commits the rows like AppendNamed does.
func (f *nameBookFixture) refresh(t *testing.T, peer types.JID) *whatsAppRecord {
	t.Helper()
	records, rows := f.book.refreshRecords([]types.JID{peer})
	if err := f.store.commitNames(rows, nil); err != nil {
		t.Fatal(err)
	}
	if len(records) == 0 {
		return nil
	}
	if len(records) != 1 || !records[0].NameRefresh || records[0].Kind != waRecordConversation {
		t.Fatalf("records = %+v", records)
	}
	return &records[0]
}

func (f *nameBookFixture) known(t *testing.T, chats ...string) {
	t.Helper()
	_, rows, _ := f.book.markKnown(chats)
	if err := f.store.commitNames(rows, nil); err != nil {
		t.Fatal(err)
	}
}

func TestWhatsAppNameRanksEachSourceAboveTheNext(t *testing.T) {
	f := newNameBookFixture(t)
	f.known(t, nameBobPN.String())
	steps := []struct {
		apply func()
		name  string
		rank  int
	}{
		{func() { f.observe(t, nameBobPN, map[string]string{waNameHistDisplay: "Display Bob"}) }, "Display Bob", 8},
		{func() { f.observe(t, nameBobPN, map[string]string{waNameHistName: "History Bob"}) }, "History Bob", 8},
		{func() { f.observe(t, nameBobLID, map[string]string{waNameLidUser: "bob_user"}) }, "bob_user", 7},
		{func() { f.observe(t, nameBobPN, map[string]string{waNamePush: "Bobby"}) }, "Bobby", 6},
		{func() { f.observe(t, nameBobPN, map[string]string{waNameBusiness: "Bob's Bikes"}) }, "Bob's Bikes", 5},
		{func() { f.observe(t, nameBobPN, map[string]string{waNameInlineFirst: "Bob"}) }, "Bob", 4},
		{func() { f.observe(t, nameBobPN, map[string]string{waNameInlineFull: "Bob Inline"}) }, "Bob Inline", 3},
		{func() { f.tick(); f.contacts.contacts[nameBobPN] = types.ContactInfo{Found: true, FirstName: "Robert"} }, "Robert", 2},
		{func() {
			f.tick()
			f.contacts.contacts[nameBobPN] = types.ContactInfo{Found: true, FirstName: "Robert", FullName: "Robert Saved"}
		}, "Robert Saved", 1},
	}
	for i, s := range steps {
		s.apply()
		rec := f.refresh(t, nameBobPN)
		if rec == nil || rec.Name != s.name || rec.NameRank != s.rank || rec.SourceUpdatedAt <= 0 || rec.PriorSourceEmpty {
			t.Fatalf("step %d: record = %+v, want %q rank %d", i, rec, s.name, s.rank)
		}
		if rec.ChatJid != nameBobPN.String() {
			t.Fatalf("step %d: a LID-sourced name must land on the PN-keyed chat, got %s", i, rec.ChatJid)
		}
	}
	// Worse sources changing never replace the saved name.
	f.observe(t, nameBobPN, map[string]string{waNamePush: "Bobby 2", waNameHistName: "Other"})
	if rec := f.refresh(t, nameBobPN); rec != nil {
		t.Fatalf("a worse source replaced the saved name: %+v", rec)
	}
	// Nor across a restart.
	f.book = f.newBook()
	if rec := f.refresh(t, nameBobPN); rec != nil {
		t.Fatalf("a restart re-sent or downgraded: %+v", rec)
	}
}

func TestWhatsAppNameTieBreaks(t *testing.T) {
	f := newNameBookFixture(t)
	f.known(t, nameBobPN.String())
	// Rank 8, same observation: Name beats DisplayName.
	f.observe(t, nameBobPN, map[string]string{waNameHistName: "Name", waNameHistDisplay: "Display"})
	if rec := f.refresh(t, nameBobPN); rec == nil || rec.Name != "Name" {
		t.Fatalf("rank 8 tie = %+v", rec)
	}
	// Within a rank the newer observation wins, newer than what was sent.
	f.observe(t, nameBobPN, map[string]string{waNamePush: "Old push"})
	first := f.refresh(t, nameBobPN)
	f.observe(t, nameBobPN, map[string]string{waNamePush: "New push"})
	second := f.refresh(t, nameBobPN)
	if first == nil || second == nil || second.Name != "New push" || second.SourceUpdatedAt <= first.SourceUpdatedAt {
		t.Fatalf("same-rank refresh = %+v then %+v", first, second)
	}
	// An exact tie keeps the name last sent: the store's push name, equally
	// new, does not replace it.
	row, _ := f.store.nameRow(nameBobPN.String())
	f.contacts.contacts[nameBobPN] = types.ContactInfo{Found: true, PushName: "Store push"}
	f.clock = row.Slots[waNamePush].At
	if rec := f.refresh(t, nameBobPN); rec != nil {
		t.Fatalf("an exact tie replaced the name sent: %+v", rec)
	}
}

func TestWhatsAppNameFallsBackWhenTheBetterSourceEmpties(t *testing.T) {
	f := newNameBookFixture(t)
	f.known(t, nameBobPN.String())
	f.observe(t, nameBobPN, map[string]string{waNamePush: "Bobby"})
	f.tick()
	f.contacts.contacts[nameBobPN] = types.ContactInfo{Found: true, FullName: "Robert Saved", PushName: "Bobby"}
	saved := f.refresh(t, nameBobPN)
	if saved == nil || saved.NameRank != 1 {
		t.Fatalf("saved = %+v", saved)
	}
	// A restart (a re-link wiped whatsmeow's store): the saved name is gone.
	f.book = f.newBook()
	f.contacts.contacts = map[types.JID]types.ContactInfo{}
	f.tick()
	rec := f.refresh(t, nameBobPN)
	if rec == nil || rec.Name != "Bobby" || rec.NameRank != 6 || !rec.PriorSourceEmpty || rec.SourceUpdatedAt <= saved.SourceUpdatedAt {
		t.Fatalf("fallback = %+v (saved at %d)", rec, saved.SourceUpdatedAt)
	}
	// Nothing eligible left: clearName, never a name.
	if _, err := f.book.observe([]whatsAppNameObservation{{Primary: nameBobPN, Names: map[string]string{}, Replace: []string{waNamePush}}}); err != nil {
		t.Fatal(err)
	}
	clr := f.refresh(t, nameBobPN)
	if clr == nil || !clr.ClearName || clr.Name != "" || clr.NameRank != 0 {
		t.Fatalf("clear = %+v", clr)
	}
	if again := f.refresh(t, nameBobPN); again != nil {
		t.Fatalf("clear repeated: %+v", again)
	}
}

func TestWhatsAppNameOnlyForKnownChats(t *testing.T) {
	f := newNameBookFixture(t)
	f.observe(t, nameBobPN, map[string]string{waNamePush: "Bobby"})
	if rec := f.refresh(t, nameBobPN); rec != nil {
		t.Fatalf("a chat the cloud does not hold got a name: %+v", rec)
	}
	f.known(t, nameBobLID.String()) // the cloud lists it by either form
	if rec := f.refresh(t, nameBobPN); rec == nil || rec.Name != "Bobby" {
		t.Fatalf("after the seed = %+v", rec)
	}
}

func TestWhatsAppNameRefusesIneligibleNames(t *testing.T) {
	f := newNameBookFixture(t)
	f.known(t, nameBobPN.String())
	f.observe(t, nameBobPN, map[string]string{waNamePush: "-", waNameHistName: "+1∙∙∙∙80", waNameHistDisplay: "15550000010"})
	f.contacts.contacts[nameBobPN] = types.ContactInfo{Found: true, FullName: "  ", RedactedPhone: "+1∙∙∙80", PushName: "15550000010@s.whatsapp.net"}
	if rec := f.refresh(t, nameBobPN); rec != nil {
		t.Fatalf("an ineligible name was sent: %+v", rec)
	}
}

func TestWhatsAppNameSelfChatIsYouByIdentity(t *testing.T) {
	f := newNameBookFixture(t)
	// The account's own push name never names anything.
	f.observe(t, waMe, map[string]string{waNamePush: "Dan"})
	f.contacts.contacts[waMe] = types.ContactInfo{Found: true, PushName: "Dan", FullName: "Me Saved"}
	conv, rows := f.book.conversationRecords(waMe, true)
	if len(conv) != 1 || !conv[0].IsSelf || !conv[0].ClearName || conv[0].Name != "" || conv[0].NameRank != 0 {
		t.Fatalf("self record = %+v", conv)
	}
	if err := f.store.commitNames(rows, nil); err != nil {
		t.Fatal(err)
	}
	// Every later record for the chat still says isSelf.
	conv, _ = f.book.conversationRecords(waMe, true)
	if len(conv) != 1 || !conv[0].IsSelf || conv[0].Name != "" {
		t.Fatalf("self record again = %+v", conv)
	}
	// A peer whose name says "You" is not the self-chat.
	f.observe(t, nameBobPN, map[string]string{waNamePush: "You"})
	conv, _ = f.book.conversationRecords(nameBobPN, true)
	if len(conv) != 1 || conv[0].IsSelf || conv[0].Name != "You" {
		t.Fatalf("peer named You = %+v", conv)
	}
}

func TestWhatsAppNameSelfChatLearnedLateByLID(t *testing.T) {
	f := newNameBookFixture(t)
	f.known(t, nameMeLID.String())
	if rec := f.refresh(t, nameMeLID); rec != nil {
		t.Fatalf("before the own LID is known: %+v", rec)
	}
	f.contacts.ownLID = nameMeLID
	rec := f.refresh(t, nameMeLID)
	if rec == nil || !rec.IsSelf || !rec.ClearName || rec.Name != "" {
		t.Fatalf("after the own LID is known = %+v", rec)
	}
	if again := f.refresh(t, nameMeLID); again != nil {
		t.Fatalf("isSelf repeated: %+v", again)
	}
}

func TestWhatsAppNameSeedMarksASplitSelfRow(t *testing.T) {
	f := newNameBookFixture(t)
	f.contacts.ownLID = nameMeLID
	f.contacts.alternates[waMe], f.contacts.alternates[nameMeLID] = nameMeLID, waMe
	records, _, peers := f.book.markKnown([]string{waMe.String(), nameMeLID.String(), "120363000000000001@g.us", "nonsense"})
	if len(peers) != 1 || peers[0] != waMe {
		t.Fatalf("peers = %v", peers)
	}
	if len(records) != 1 || records[0].ChatJid != nameMeLID.String() || !records[0].IsSelf || !records[0].NameRefresh {
		t.Fatalf("records = %+v", records)
	}
}

func TestWhatsAppNameUnreadableStoreDecidesNothing(t *testing.T) {
	f := newNameBookFixture(t)
	f.known(t, nameBobPN.String())
	f.contacts.contacts[nameBobPN] = types.ContactInfo{Found: true, FullName: "Robert Saved"}
	if rec := f.refresh(t, nameBobPN); rec == nil || rec.NameRank != 1 {
		t.Fatalf("saved = %+v", rec)
	}
	f.contacts.err = errors.New("locked")
	if rec := f.refresh(t, nameBobPN); rec != nil {
		t.Fatalf("an unreadable store read as an emptied source: %+v", rec)
	}
}

func TestWhatsAppNamesSeedCompleteness(t *testing.T) {
	s := whatsAppNamesSeed{ID: "s1", Parts: []int{2, 0}}
	if s.complete() {
		t.Fatal("complete without a total")
	}
	s.Total = 3
	if s.complete() {
		t.Fatal("complete with part 1 missing")
	}
	s.Parts = append(s.Parts, 1)
	if !s.complete() {
		t.Fatal("not complete with every part")
	}
}

func TestParseWhatsAppKnownChatsParams(t *testing.T) {
	ok := commandMsg{Args: []string{`{"linkId":"lnk_1","generation":2,"seedId":"abc","part":0,"total":1,"chatJids":["1@s.whatsapp.net"],"extra":1}`}}
	if p, err := parseWhatsAppKnownChatsParams(ok); err != nil || *p.Part != 0 || *p.Total != 1 || len(p.ChatJids) != 1 {
		t.Fatalf("p = %+v, err = %v", p, err)
	}
	for _, bad := range []string{
		`{"linkId":"lnk_1","generation":2,"part":0,"chatJids":[]}`,
		`{"linkId":"lnk_1","generation":2,"seedId":"abc","chatJids":[]}`,
		`{"linkId":"lnk_1","generation":2,"seedId":"abc","part":-1,"chatJids":[]}`,
		`{"linkId":"lnk_1","generation":2,"seedId":"abc","part":3,"total":3,"chatJids":[]}`,
		`{"linkId":"lnk_1","generation":0,"seedId":"abc","part":0,"chatJids":[]}`,
		`not json`,
	} {
		if _, err := parseWhatsAppKnownChatsParams(commandMsg{Args: []string{bad}}); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	big := `{"linkId":"lnk_1","generation":2,"seedId":"abc","part":0,"chatJids":["` + string(bytes.Repeat([]byte("1"), whatsAppCommandParamsMaxBytes)) + `"]}`
	if _, err := parseWhatsAppKnownChatsParams(commandMsg{Args: []string{big}}); err == nil {
		t.Error("accepted params past the command bound")
	}
	if !isWhatsAppCommand(whatsAppKnownChatsCommand) {
		t.Error("the seed is not a WhatsApp command")
	}
}

/* ------------------------------ the sealed table ----------------------------- */

func TestWhatsAppNamesTableIsSealedAndCommitsWithItsRecords(t *testing.T) {
	ks, _ := withWhatsAppTestEnv(t)
	ob, dir := openTestOutbox(t, "lnk_names")
	row := whatsAppNameRow{JID: "15550000010@s.whatsapp.net", Known: true,
		Slots: map[string]whatsAppNameSlot{waNameLidFull: {Name: "Very Secret Name", At: 5}}}
	if err := ob.AppendNamed([]whatsAppRecord{textRecord(row.JID, "A", "hi")}, false, []whatsAppNameRow{row},
		map[string]string{whatsAppNamesMetaSeeded: "1"}); err != nil {
		t.Fatal(err)
	}
	// A history append the caps refuse writes no name row either.
	prev := whatsAppOutboxMaxRecords
	whatsAppOutboxMaxRecords = 1
	refused := whatsAppNameRow{JID: "15550000011@s.whatsapp.net", Known: true}
	if err := ob.AppendNamed([]whatsAppRecord{textRecord(refused.JID, "B", "x")}, true, []whatsAppNameRow{refused}, nil); !errors.Is(err, errWhatsAppOutboxFull) {
		t.Fatalf("err = %v", err)
	}
	whatsAppOutboxMaxRecords = prev
	if _, found := ob.nameRow(refused.JID); found {
		t.Fatal("a refused append left its name row")
	}
	if err := ob.Close(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{whatsAppOutboxDBName, whatsAppOutboxDBName + "-wal"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err == nil && (bytes.Contains(raw, []byte("Very Secret Name")) || bytes.Contains(raw, []byte("15550000010"))) {
			t.Fatalf("%s holds a name or a number in the clear", name)
		}
	}
	// Reopened (a restart, a dormant link): the row and the seed survive.
	ob, _ = openTestOutbox(t, "lnk_names")
	got, found := ob.nameRow(row.JID)
	if !found || !got.Known || got.Slots[waNameLidFull].Name != "Very Secret Name" || ob.nameMeta(whatsAppNamesMetaSeeded) != "1" {
		t.Fatalf("after reopen: %+v found=%v", got, found)
	}
	if keys := ob.knownNameKeys(); len(keys) != 1 {
		t.Fatalf("known keys = %v", keys)
	}
	ob.Close()
	// The key lost: the rows are unreadable and discarded with the outbox's.
	if err := ks.Delete("lnk_names"); err != nil {
		t.Fatal(err)
	}
	ob, _ = openTestOutbox(t, "lnk_names")
	defer ob.Close()
	if _, found := ob.nameRow(row.JID); found || ob.nameMeta(whatsAppNamesMetaSeeded) != "" {
		t.Fatal("names survived the key's loss")
	}
}

// A live message's conversation record and its rows are stored under the
// book's lock: a name observed meanwhile commits after them, so the live
// path's older copy of the row never overwrites it.
func TestWhatsAppNameCommitConversationHoldsTheBookThroughStore(t *testing.T) {
	f := newNameBookFixture(t)
	f.tick()
	observed := make(chan error, 1)
	err := f.book.commitConversation(nameBobPN, true, nil, func(records []whatsAppRecord, rows []whatsAppNameRow) error {
		if len(records) != 1 || len(rows) != 1 || !rows[0].Known {
			t.Fatalf("records = %+v, rows = %+v", records, rows)
		}
		go func() {
			_, err := f.book.observe([]whatsAppNameObservation{{Primary: nameBobPN, Names: map[string]string{waNamePush: "Bob"}}})
			observed <- err
		}()
		select {
		case err := <-observed:
			t.Fatalf("an observation committed while the live rows were being stored (err %v)", err)
		case <-time.After(50 * time.Millisecond):
		}
		return f.store.commitNames(rows, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-observed; err != nil {
		t.Fatal(err)
	}
	row, found := f.store.nameRow(nameBobPN.String())
	if !found || !row.Known || row.Slots[waNamePush].Name != "Bob" {
		t.Fatalf("row = %+v: the observation was lost or the chat is not known", row)
	}
}

// A lid_contact name stored before the person's PN/LID pair was known reaches
// their phone-number chat once the pair is learned, and is taken in only once.
func TestWhatsAppNameTakesInTheRetiredIdentitysSourcesOnJoin(t *testing.T) {
	f := newNameBookFixture(t)
	f.contacts.alternates = nil // nothing has mapped Bob's two forms yet
	f.known(t, nameBobPN.String())
	f.observe(t, nameBobPN, map[string]string{waNamePush: "Bobby"})
	if rec := f.refresh(t, nameBobPN); rec == nil || rec.Name != "Bobby" {
		t.Fatalf("before the join: %+v", rec)
	}
	f.observe(t, nameBobLID, map[string]string{waNameLidFull: "Bob Saved", waNamePush: "Robby"})
	if rec := f.refresh(t, nameBobPN); rec != nil {
		t.Fatalf("named before anything joined them: %+v", rec)
	}
	f.observe(t, nameBobPN, map[string]string{waNamePush: "Bobster"}) // newer than the LID row's
	f.book.identity.Learn(nameBobPN, nameBobLID)
	rec := f.refresh(t, nameBobPN)
	if rec == nil || rec.Name != "Bob Saved" || rec.NameRank != waNameRankSavedFull || rec.ChatJid != nameBobPN.String() {
		t.Fatalf("after the join: %+v", rec)
	}
	row, _ := f.store.nameRow(nameBobPN.String())
	if row.Slots[waNamePush].Name != "Bobster" {
		t.Fatalf("an older push name replaced a newer one: %+v", row.Slots)
	}
	// The saved name is emptied: the retired row must not bring it back.
	f.tick()
	if _, err := f.book.observe([]whatsAppNameObservation{{
		Primary: nameBobLID, Replace: []string{waNameLidFull, waNameLidFirst, waNameLidUser},
	}}); err != nil {
		t.Fatal(err)
	}
	if rec := f.refresh(t, nameBobPN); rec == nil || rec.Name != "Bobster" || !rec.PriorSourceEmpty {
		t.Fatalf("after the saved name was emptied: %+v", rec)
	}
	if rec := f.refresh(t, nameBobPN); rec != nil {
		t.Fatalf("the emptied name came back: %+v", rec)
	}
}

// Both halves of a join can come in one batch: the second observation carries
// the pair, and takes in what the first only just put under the LID.
func TestWhatsAppNameJoinWithinOneBatchKeepsBothNames(t *testing.T) {
	f := newNameBookFixture(t)
	f.contacts.alternates = nil
	f.known(t, nameBobPN.String())
	if _, err := f.book.observe([]whatsAppNameObservation{
		{Primary: nameBobLID, Names: map[string]string{waNameLidFull: "Bob Saved"}},
		{Primary: nameBobPN, Alt: nameBobLID, Names: map[string]string{waNamePush: "Bobby"}},
	}); err != nil {
		t.Fatal(err)
	}
	row, _ := f.store.nameRow(nameBobPN.String())
	if row.Slots[waNameLidFull].Name != "Bob Saved" || row.Slots[waNamePush].Name != "Bobby" || !row.Known {
		t.Fatalf("row = %+v", row)
	}
}

// A LID that moves to another phone number retires the old number's identity,
// but that number still resolves to itself and may be someone else's now: its
// names are not taken in.
func TestWhatsAppNameJoinNeverTakesAnotherNumbersNames(t *testing.T) {
	f := newNameBookFixture(t)
	f.contacts.alternates = nil
	newPN := types.NewJID("15550000011", types.DefaultUserServer)
	f.known(t, nameBobPN.String(), newPN.String())
	f.book.identity.Learn(nameBobPN, nameBobLID)
	f.observe(t, nameBobPN, map[string]string{waNamePush: "Old Number"})
	f.book.identity.Learn(newPN, nameBobLID)
	if rec := f.refresh(t, newPN); rec != nil {
		t.Fatalf("named from another number's row: %+v", rec)
	}
}

// The join a row records as taken in is durable with the row: were only the
// row kept across a crash, names later filed under the LID would be lost.
func TestWhatsAppNameJoinIsDurableWithItsRow(t *testing.T) {
	_, _ = withWhatsAppTestEnv(t)
	ob, _ := openTestOutbox(t, "lnk_names_join")
	defer ob.Close()
	ir := newWhatsAppIdentityResolver(ob, nil)
	ir.Canonical(nameBobPN, types.EmptyJID)
	ir.Canonical(nameBobLID, types.EmptyJID)
	ir.Learn(nameBobPN, nameBobLID)
	if err := ob.commitNames([]whatsAppNameRow{{JID: nameBobPN.String(), Known: true, Joined: []string{nameBobLID.String()}}}, nil); err != nil {
		t.Fatal(err)
	}
	ob.mu.Lock()
	ob.pendingIdentities = nil // a crash: what is only staged is gone
	err := ob.loadIdentities()
	ob.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := ob.lookupIdentity(nameBobLID.String()); id != nameBobPN.String() {
		t.Fatalf("the LID's identity after a restart = %q", id)
	}
	if err := ob.loadNames(); err != nil {
		t.Fatal(err)
	}
	if row, _ := ob.nameRow(nameBobPN.String()); len(row.Joined) != 1 {
		t.Fatalf("row after a restart = %+v", row)
	}
}
