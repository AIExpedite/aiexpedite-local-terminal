// whatsapp_names.go — one display name per direct chat, ranked, and "You".
//
// Names come only from what WhatsApp's companion protocol hands this computer.
// No operating-system address book is ever read. Ranks are shared-constants
// WHATSAPP_NAME_RANKS (pinned in whatsapp_contract_test.go); 1 is best:
//
//	1 saved contact full name   whatsmeow Store.Contacts (PN contacts) or a
//	2 saved contact first name  lid_contact app-state mutation
//	3 history InlineContacts full name
//	4 history InlineContacts first name
//	5 verified business name    Store.Contacts, *events.BusinessName
//	6 profile push name         Store.Contacts, *events.PushName, a peer's
//	                            message, a history chunk's Pushnames
//	7 username                  ContactAction, lid_contact, InlineContacts
//	8 history Conversation.Name, then DisplayName, for a direct chat
//
// The winner is the best rank; within a rank the newest observation; on an
// exact tie the name last emitted stays (rank 8 prefers Name to DisplayName
// first). whatsAppNameBook keeps, per person, the sources whatsmeow does not
// store (lid_contact, InlineContacts, history names, observed push and
// business names) and what it last sent the cloud, sealed in the link's
// outbox.db (whatsapp_names_store.go). It sends a name only for a chat the
// cloud holds (known: a message of it was queued, or the cloud listed it in
// the __whatsapp_known_chats__ seed), and only when the winner changes.
//
// The linked account's own chat is recognised by identity alone, its
// canonical identity against Canonical(OwnJID, OwnLID), never by a name. Its
// conversation records carry isSelf and clearName and never a name.
//
// Nothing here logs a name or a JID.
package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"

	"go.mau.fi/whatsmeow/types"
)

// Ranks: shared-constants WHATSAPP_NAME_RANKS.
const (
	waNameRankSavedFull           = 1
	waNameRankSavedFirst          = 2
	waNameRankHistoryInlineFull   = 3
	waNameRankHistoryInlineFirst  = 4
	waNameRankBusiness            = 5
	waNameRankPush                = 6
	waNameRankUsername            = 7
	waNameRankHistoryUnattributed = 8
)

// whatsAppDisplayNameMaxUnits is the cloud's name clamp (256 UTF-16 code
// units, JavaScript's String length), so a clamped name compares equal on
// both sides.
const whatsAppDisplayNameMaxUnits = 256

// Name sources. The store sources are read from whatsmeow's own contact store
// whenever a decision is made; the local ones are kept in the sealed table.
const (
	waNameStoreFull     = "storeFull"
	waNameStoreFirst    = "storeFirst"
	waNameStoreBusiness = "storeBusiness"
	waNameStorePush     = "storePush"

	waNameLidFull     = "lidFull"
	waNameLidFirst    = "lidFirst"
	waNameLidUser     = "lidUser"
	waNameContactUser = "contactUser"
	waNameInlineFull  = "inlineFull"
	waNameInlineFirst = "inlineFirst"
	waNameInlineUser  = "inlineUser"
	waNameBusiness    = "business"
	waNamePush        = "push"
	waNameHistName    = "histName"
	waNameHistDisplay = "histDisplay"
)

// whatsAppNameSources lists every source with its rank, in tie-break order.
var whatsAppNameSources = []struct {
	Key  string
	Rank int
}{
	{waNameStoreFull, waNameRankSavedFull},
	{waNameLidFull, waNameRankSavedFull},
	{waNameStoreFirst, waNameRankSavedFirst},
	{waNameLidFirst, waNameRankSavedFirst},
	{waNameInlineFull, waNameRankHistoryInlineFull},
	{waNameInlineFirst, waNameRankHistoryInlineFirst},
	{waNameStoreBusiness, waNameRankBusiness},
	{waNameBusiness, waNameRankBusiness},
	{waNameStorePush, waNameRankPush},
	{waNamePush, waNameRankPush},
	{waNameContactUser, waNameRankUsername},
	{waNameLidUser, waNameRankUsername},
	{waNameInlineUser, waNameRankUsername},
	{waNameHistName, waNameRankHistoryUnattributed},
	{waNameHistDisplay, waNameRankHistoryUnattributed},
}

// eligibleWhatsAppName is shared-constants isEligibleWhatsAppDisplayName,
// plus the clamp: it returns the trimmed, clamped name, or ok false for blank
// text, the "-" placeholder, a masked number (RedactedPhone's "∙"), a JID, or
// text whose letters and digits are all digits (a phone number, a LID).
func eligibleWhatsAppName(value string) (string, bool) {
	name := strings.TrimSpace(value)
	if name == "" || name == "-" || strings.ContainsRune(name, '∙') {
		return "", false
	}
	if at := strings.IndexByte(name, '@'); at > 0 && at == strings.LastIndexByte(name, '@') &&
		at < len(name)-1 && !strings.ContainsFunc(name, unicode.IsSpace) {
		return "", false // one "@" between two space-free parts: a JID
	}
	alnum, digits := 0, 0
	for _, r := range name {
		switch {
		case unicode.IsDigit(r):
			alnum++
			digits++
		case unicode.IsLetter(r) || unicode.IsNumber(r):
			alnum++
		}
	}
	if alnum > 0 && alnum == digits {
		return "", false
	}
	return clampWhatsAppName(name), true
}

func clampWhatsAppName(name string) string {
	units := 0
	for i, r := range name {
		n := utf16.RuneLen(r)
		if n < 0 {
			n = 1
		}
		if units+n > whatsAppDisplayNameMaxUnits {
			return name[:i]
		}
		units += n
	}
	return name
}

// whatsAppNameDecision is what one conversation record says about its name.
type whatsAppNameDecision struct {
	Name             string
	Rank             int
	At               int64
	PriorSourceEmpty bool
	Clear            bool
	IsSelf           bool
}

// apply writes the decision onto a conversation record.
func (d whatsAppNameDecision) apply(rec *whatsAppRecord) {
	rec.Name, rec.NameRank, rec.SourceUpdatedAt = d.Name, d.Rank, d.At
	rec.PriorSourceEmpty, rec.ClearName, rec.IsSelf = d.PriorSourceEmpty, d.Clear, d.IsSelf
	if d.Clear || d.IsSelf {
		rec.Name, rec.NameRank, rec.SourceUpdatedAt, rec.PriorSourceEmpty = "", 0, 0, false
		rec.ClearName = true
	}
}

// whatsAppNameContacts is what the book reads from whatsmeow.
type whatsAppNameContacts interface {
	OwnJID() types.JID
	OwnLID() types.JID
	AlternateJID(types.JID) types.JID
	Contact(ctx context.Context, jid types.JID) (types.ContactInfo, error)
	AllContacts(ctx context.Context) (map[types.JID]types.ContactInfo, error)
}

// whatsAppNameIdentity is the identity resolver as the book uses it.
type whatsAppNameIdentity interface {
	Canonical(primary, alt types.JID) types.JID
	Resolve(primary, alt types.JID, shared bool) (types.JID, []whatsAppFormer)
	Learn(pn, lid types.JID)
}

// whatsAppContactLookup answers one person's whatsmeow contact; ok false when
// the store could not be read (a decision is then not made at all: an
// unreadable store must not read as an emptied source).
type whatsAppContactLookup func(types.JID) (types.ContactInfo, bool)

// errWhatsAppContactsUnreadable: whatsmeow's contact store did not answer, so
// nothing was decided.
var errWhatsAppContactsUnreadable = errors.New("contact store not readable")

// whatsAppNameBook ranks names and decides what to send. All of its state is
// the store's rows: it holds none of its own, so a restart loses nothing.
type whatsAppNameBook struct {
	// mu makes "read the row, decide, write the row" one step per book.
	mu       sync.Mutex
	store    whatsAppNameStore
	identity whatsAppNameIdentity
	contacts whatsAppNameContacts
	now      func() time.Time
}

func newWhatsAppNameBook(store whatsAppNameStore, identity whatsAppNameIdentity, contacts whatsAppNameContacts) *whatsAppNameBook {
	return &whatsAppNameBook{store: store, identity: identity, contacts: contacts, now: time.Now}
}

func (b *whatsAppNameBook) nowMs() int64 { return b.now().UnixMilli() }

// canonical is the identity a person's chat is written under, or ok false for
// anything that is not a person.
func (b *whatsAppNameBook) canonical(primary, alt types.JID) (types.JID, bool) {
	if _, ok := whatsAppPersonForm(primary); !ok {
		return types.EmptyJID, false
	}
	return b.identity.Canonical(primary, alt), true
}

// isSelf compares a canonical identity with the linked account's own.
func (b *whatsAppNameBook) isSelf(canonical types.JID) bool {
	own, ok := whatsAppPersonForm(b.contacts.OwnJID())
	if !ok {
		return false
	}
	ownLID, lidOK := whatsAppPersonForm(b.contacts.OwnLID())
	if !lidOK {
		ownLID = types.EmptyJID
	}
	if canonical == own || (lidOK && canonical == ownLID) {
		return true
	}
	return canonical == b.identity.Canonical(own, ownLID)
}

// liveLookup reads one person's contact from whatsmeow's store.
func (b *whatsAppNameBook) liveLookup() whatsAppContactLookup {
	return func(j types.JID) (types.ContactInfo, bool) {
		ctx, cancel := context.WithTimeout(context.Background(), whatsAppLIDLookupTimeout)
		defer cancel()
		info, err := b.contacts.Contact(ctx, j)
		return info, err == nil
	}
}

// rowLocked is a person's row, with the local sources kept under an identity
// a join has since retired taken in. A lid_contact seen before its PN/LID pair
// was known is stored under the LID; once the pair is learned the resolver
// re-points the LID to the phone number's identity, and only that row is read
// from then on. Each retired row is taken in once (Joined), the newer value
// winning per source: taken in again, it would bring back a name since
// emptied. It is left as it was, because the cloud may still hold a chat under
// it. joined reports that the row changed and has to be committed.
//
// A former identity that no longer resolves to this person (a phone number
// someone else has now) is never read: its names may be theirs. pending holds
// rows changed but not committed yet (observe), read in place of the store's.
func (b *whatsAppNameBook) rowLocked(peer types.JID, pending map[types.JID]*whatsAppNameRow) (row whatsAppNameRow, joined bool) {
	row, _ = b.store.nameRow(peer.String())
	row.JID = peer.String()
	id, formers := b.identity.Resolve(peer, types.EmptyJID, false)
	if id != peer {
		return row, false // itself a retired identity
	}
	for _, f := range formers {
		key := f.JID.String()
		if slices.Contains(row.Joined, key) || b.identity.Canonical(f.JID, types.EmptyJID) != peer {
			continue
		}
		var retired whatsAppNameRow
		if p := pending[f.JID]; p != nil {
			retired = *p
		} else {
			retired, _ = b.store.nameRow(key)
		}
		if len(retired.Slots) == 0 {
			continue
		}
		if row.Slots == nil {
			row.Slots = map[string]whatsAppNameSlot{}
		}
		for source, slot := range retired.Slots {
			if have, ok := row.Slots[source]; !ok || slot.At > have.At {
				row.Slots[source] = slot
			}
		}
		row.Joined = append(row.Joined, key)
		joined = true
	}
	return row, joined
}

/* ------------------------------ observations ----------------------------- */

// whatsAppNameObservation is one name a source gave for a person. Replace
// lists sources the observation speaks for in full: each is set to its value
// in Names, or emptied when absent (a lid_contact SET replaces the contact).
// Sources only in Names are set and never emptied.
type whatsAppNameObservation struct {
	Primary types.JID
	Alt     types.JID
	Names   map[string]string
	Replace []string
	// At is the source's own time (Unix ms), or 0 for this computer's clock.
	At int64
	// Stamps carries the time of a store-backed change (a SET Contact
	// mutation's timestamp) for the store sources, so their winner is dated
	// by the mutation rather than by when it was first read.
	Stamps map[string]string
}

// observe records observations and returns the canonical peers whose row
// changed (a person who is the linked account is never given a name).
func (b *whatsAppNameBook) observe(obs []whatsAppNameObservation) ([]types.JID, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	changed := map[types.JID]*whatsAppNameRow{}
	var order []types.JID
	for _, o := range obs {
		peer, ok := b.canonical(o.Primary, o.Alt)
		if !ok || b.isSelf(peer) {
			continue
		}
		row, dirty := changed[peer], false
		if row == nil {
			r, joined := b.rowLocked(peer, changed)
			row, dirty = &r, joined
		}
		at := o.At
		if at <= 0 {
			at = b.nowMs()
		}
		for _, key := range o.Replace {
			if _, given := o.Names[key]; !given && row.Slots[key].Name != "" {
				delete(row.Slots, key)
				dirty = true
			}
		}
		for key, value := range o.Names {
			name, eligible := eligibleWhatsAppName(value)
			switch {
			case !eligible && slices.Contains(o.Replace, key) && row.Slots[key].Name != "":
				delete(row.Slots, key)
				dirty = true
			case eligible && row.Slots[key].Name != name:
				if row.Slots == nil {
					row.Slots = map[string]whatsAppNameSlot{}
				}
				row.Slots[key] = whatsAppNameSlot{Name: name, At: at}
				dirty = true
			}
		}
		for key, value := range o.Stamps {
			name, eligible := eligibleWhatsAppName(value)
			if !eligible {
				continue
			}
			d := b.store.nameDigest(name)
			if row.Stamps[key].Digest != d {
				if row.Stamps == nil {
					row.Stamps = map[string]whatsAppNameStamp{}
				}
				row.Stamps[key] = whatsAppNameStamp{Digest: d, At: at}
				dirty = true
			}
		}
		if dirty {
			if _, seen := changed[peer]; !seen {
				order = append(order, peer)
			}
			changed[peer] = row
		}
	}
	if len(order) == 0 {
		return nil, nil
	}
	rows := make([]whatsAppNameRow, 0, len(order))
	for _, peer := range order {
		rows = append(rows, *changed[peer])
	}
	if err := b.store.commitNames(rows, nil); err != nil {
		return nil, err
	}
	return order, nil
}

/* -------------------------------- decisions ------------------------------ */

type whatsAppNameCandidate struct {
	Key  string
	Rank int
	Name string
	At   int64
	idx  int
}

// candidatesLocked gathers a person's eligible names: the local sources from
// the row and the store sources from whatsmeow (both of the person's forms,
// the phone-number form first). A store source is dated by its stamp while
// its value is unchanged and restamped now when it changes; stamps of
// vanished values are dropped. dirty reports a stamp change.
func (b *whatsAppNameBook) candidatesLocked(row *whatsAppNameRow, peer types.JID, lookup whatsAppContactLookup) (out []whatsAppNameCandidate, dirty, ok bool) {
	forms := []types.JID{peer}
	if alt, isPerson := whatsAppPersonForm(b.contacts.AlternateJID(peer)); isPerson && alt != peer {
		forms = append(forms, alt)
	}
	slices.SortStableFunc(forms, func(a, c types.JID) int {
		if a.Server == c.Server {
			return 0
		}
		if a.Server == types.DefaultUserServer {
			return -1
		}
		return 1
	})
	store := map[string]string{}
	for _, form := range forms {
		info, read := lookup(form)
		if !read {
			return nil, false, false
		}
		for key, value := range map[string]string{
			waNameStoreFull: info.FullName, waNameStoreFirst: info.FirstName,
			waNameStoreBusiness: info.BusinessName, waNameStorePush: info.PushName,
		} {
			if _, have := store[key]; have {
				continue
			}
			if name, eligible := eligibleWhatsAppName(value); eligible {
				store[key] = name
			}
		}
	}
	now := b.nowMs()
	for idx, src := range whatsAppNameSources {
		var name string
		var at int64
		if strings.HasPrefix(src.Key, "store") {
			value, have := store[src.Key]
			stamp, stamped := row.Stamps[src.Key]
			if !have {
				if stamped {
					delete(row.Stamps, src.Key)
					dirty = true
				}
				continue
			}
			d := b.store.nameDigest(value)
			if !stamped || stamp.Digest != d {
				stamp = whatsAppNameStamp{Digest: d, At: now}
				if row.Stamps == nil {
					row.Stamps = map[string]whatsAppNameStamp{}
				}
				row.Stamps[src.Key] = stamp
				dirty = true
			}
			name, at = value, stamp.At
		} else {
			slot, have := row.Slots[src.Key]
			if !have {
				continue
			}
			var eligible bool
			if name, eligible = eligibleWhatsAppName(slot.Name); !eligible {
				continue
			}
			at = slot.At
		}
		out = append(out, whatsAppNameCandidate{Key: src.Key, Rank: src.Rank, Name: name, At: at, idx: idx})
	}
	return out, dirty, true
}

// whatsAppNameWinner is the best rank, then the newest time; on an exact tie
// rank 8 prefers Name to DisplayName and every other rank keeps the name last
// emitted (emittedDigest), then the source order.
func whatsAppNameWinner(cands []whatsAppNameCandidate, digest func(string) string, emittedDigest string) *whatsAppNameCandidate {
	var best *whatsAppNameCandidate
	for i := range cands {
		c := &cands[i]
		if best == nil || c.Rank < best.Rank || (c.Rank == best.Rank && c.At > best.At) {
			best = c
			continue
		}
		if c.Rank != best.Rank || c.At != best.At || c.Rank == waNameRankHistoryUnattributed {
			continue
		}
		if emittedDigest != "" && digest(c.Name) == emittedDigest && digest(best.Name) != emittedDigest {
			best = c
		}
	}
	return best
}

// decideLocked works out what the person's conversation record should say
// now, and the row recording it as emitted. emit is false when the cloud
// already holds exactly this. ok is false when whatsmeow's store could not be
// read: nothing is decided.
func (b *whatsAppNameBook) decideLocked(row *whatsAppNameRow, peer types.JID, lookup whatsAppContactLookup) (d whatsAppNameDecision, emit, dirty, ok bool) {
	retained := row.Emitted
	if b.isSelf(peer) {
		if retained != nil && retained.Self {
			return whatsAppNameDecision{IsSelf: true, Clear: true}, false, false, true
		}
		row.Emitted = &whatsAppNameEmitted{Self: true, Cleared: true}
		return whatsAppNameDecision{IsSelf: true, Clear: true}, true, true, true
	}
	cands, dirty, ok := b.candidatesLocked(row, peer, lookup)
	if !ok {
		return d, false, false, false
	}
	emitted := ""
	if retained != nil && !retained.Cleared {
		emitted = retained.Digest
	}
	w := whatsAppNameWinner(cands, b.store.nameDigest, emitted)
	if w == nil {
		if retained == nil || retained.Cleared {
			return whatsAppNameDecision{}, false, dirty, true
		}
		row.Emitted = &whatsAppNameEmitted{Cleared: true, At: retained.At}
		return whatsAppNameDecision{Clear: true}, true, true, true
	}
	digest := b.store.nameDigest(w.Name)
	if retained != nil && !retained.Cleared && !retained.Self && retained.Digest == digest && retained.Rank == w.Rank {
		return whatsAppNameDecision{Name: w.Name, Rank: w.Rank, At: retained.At}, false, dirty, true
	}
	d = whatsAppNameDecision{Name: w.Name, Rank: w.Rank, At: w.At}
	if retained != nil && !retained.Cleared && !retained.Self {
		switch {
		case w.Rank > retained.Rank:
			// The better source this computer sent before is empty now.
			d.PriorSourceEmpty = true
			d.At = max(b.nowMs(), retained.At+1)
		case w.Rank == retained.Rank && d.At <= retained.At:
			d.At = retained.At + 1
		}
	}
	if d.At <= 0 {
		d.At = b.nowMs()
	}
	row.Emitted = &whatsAppNameEmitted{Rank: d.Rank, At: d.At, Digest: digest}
	return d, true, true, true
}

/* ------------------------------ record paths ----------------------------- */

// conversationRecords is the conversation record(s) to queue with a direct
// chat's message records: the chat's own record with its name decision (or
// isSelf), plus a name-only isSelf record for each former identity of the
// linked account's own chat. The chat is marked known in the returned rows,
// which must commit with the records (AppendNamed). first asks for the chat's
// record even when its name has not changed (the runner's first sight of
// it). Groups get no decision.
func (b *whatsAppNameBook) conversationRecords(chat types.JID, first bool) (records []whatsAppRecord, rows []whatsAppNameRow) {
	if chat.Server == types.GroupServer {
		if first {
			records = append(records, whatsAppConversationRecord(chat.String(), true))
		}
		return records, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.conversationRecordsLocked(chat, first)
}

// commitConversation leads a live message's records with its chat's
// conversation record(s) (conversationRecords) and hands them, with the rows
// to commit, to store while still holding the book, as commitRefresh does: no
// observation can commit a newer row for the chat between the decision and
// its write, which this older copy would then overwrite. store writes the
// outbox (lock order book, then outbox). On an error nothing was stored.
func (b *whatsAppNameBook) commitConversation(chat types.JID, first bool, records []whatsAppRecord, store func([]whatsAppRecord, []whatsAppNameRow) error) error {
	if chat.Server == types.GroupServer {
		conv, _ := b.conversationRecords(chat, first)
		return store(append(conv, records...), nil)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	conv, rows := b.conversationRecordsLocked(chat, first)
	return store(append(conv, records...), rows)
}

// commitNamedHistory names a history chunk's direct conversation records and
// hands the chunk, with the rows to commit, to store while still holding the
// book. A chunk can wait minutes for outbox room; decided before that wait,
// its rows would overwrite names live events committed meanwhile. On an error
// nothing was stored and the chunk can be offered again.
func (b *whatsAppNameBook) commitNamedHistory(records []whatsAppRecord, store func([]whatsAppRecord, []whatsAppNameRow) error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]whatsAppRecord, 0, len(records))
	var rows []whatsAppNameRow
	for _, rec := range records {
		if rec.Kind != waRecordConversation || rec.ChatType != waChatDirect {
			out = append(out, rec)
			continue
		}
		chat, err := types.ParseJID(rec.ChatJid)
		if err != nil {
			out = append(out, rec)
			continue
		}
		conv, rws := b.conversationRecordsLocked(chat, true)
		if len(conv) == 0 {
			out = append(out, rec)
			continue
		}
		conv[0].MemberCount = rec.MemberCount
		out = append(out, conv...)
		rows = append(rows, rws...)
	}
	return store(out, rows)
}

func (b *whatsAppNameBook) conversationRecordsLocked(chat types.JID, first bool) (records []whatsAppRecord, rows []whatsAppNameRow) {
	row, joined := b.rowLocked(chat, nil)
	newlyKnown := !row.Known
	row.Known = true
	d, emit, dirty, ok := b.decideLocked(&row, chat, b.liveLookup())
	if first || (ok && emit) {
		rec := whatsAppConversationRecord(chat.String(), false)
		if ok && (emit || d.IsSelf) {
			d.apply(&rec)
		}
		records = append(records, rec)
	}
	if ok && emit && d.IsSelf {
		records = append(records, b.selfFormerRecordsLocked(chat)...)
	}
	if newlyKnown || joined || dirty || (ok && emit) {
		rows = append(rows, row)
	}
	return records, rows
}

// selfFormerRecordsLocked marks the linked account's former identities (a PN
// and a LID self row from before they were joined) as the self-chat too.
func (b *whatsAppNameBook) selfFormerRecordsLocked(chat types.JID) []whatsAppRecord {
	_, formers := b.identity.Resolve(chat, types.EmptyJID, false)
	var out []whatsAppRecord
	for _, f := range formers {
		if f.JID == chat || f.JID.Server == types.GroupServer {
			continue
		}
		out = append(out, whatsAppSelfRefreshRecord(f.JID.String()))
	}
	return out
}

func whatsAppSelfRefreshRecord(chatJid string) whatsAppRecord {
	rec := whatsAppConversationRecord(chatJid, false)
	whatsAppNameDecision{IsSelf: true, Clear: true}.apply(&rec)
	rec.NameRefresh = true
	return rec
}

// refreshRecords is the name-only records for known peers whose decision
// changed, and the rows to commit with them.
func (b *whatsAppNameBook) refreshRecords(peers []types.JID) (records []whatsAppRecord, rows []whatsAppNameRow) {
	b.mu.Lock()
	defer b.mu.Unlock()
	records, rows, _ = b.refreshRecordsLocked(peers, false)
	return records, rows
}

// commitRefresh decides peers' name-only records and hands them, with their
// rows, to store while still holding the book: no observation can commit a
// newer row for the same person between the decision and its write (which
// the stale row would then overwrite). Contacts are read under the lock too:
// whatsmeow stores a contact before it emits the event, so what is read here
// is never older than a name an event already committed. store writes the
// outbox (lock order book, then outbox, as in observe). A peer whose contact
// cannot be read is skipped, or with whole set fails the call
// (errWhatsAppContactsUnreadable). It returns how many records were stored;
// on an error nothing was.
func (b *whatsAppNameBook) commitRefresh(peers []types.JID, whole bool, store func([]whatsAppRecord, []whatsAppNameRow) error) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	records, rows, err := b.refreshRecordsLocked(peers, whole)
	if err != nil {
		return 0, err
	}
	if err := store(records, rows); err != nil {
		return 0, err
	}
	return len(records), nil
}

func (b *whatsAppNameBook) refreshRecordsLocked(peers []types.JID, whole bool) (records []whatsAppRecord, rows []whatsAppNameRow, err error) {
	lookup := b.liveLookup()
	for _, peer := range peers {
		if row, _ := b.store.nameRow(peer.String()); !row.Known {
			continue // the cloud holds no chat for them: nothing is sent
		}
		row, joined := b.rowLocked(peer, nil)
		d, emit, dirty, ok := b.decideLocked(&row, peer, lookup)
		if !ok {
			if whole {
				return nil, nil, errWhatsAppContactsUnreadable
			}
			continue
		}
		if emit {
			rec := whatsAppConversationRecord(peer.String(), false)
			d.apply(&rec)
			rec.NameRefresh = true
			records = append(records, rec)
			if d.IsSelf {
				records = append(records, b.selfFormerRecordsLocked(peer)...)
			}
		}
		if emit || joined || dirty {
			rows = append(rows, row)
		}
	}
	return records, rows, nil
}

// markKnown records chats the cloud holds (a seed part). A chat whose
// canonical identity is the linked account's own, listed under another form,
// gets a name-only isSelf record under the JID the cloud listed.
func (b *whatsAppNameBook) markKnown(chatJids []string) (records []whatsAppRecord, rows []whatsAppNameRow, peers []types.JID) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.markKnownLocked(chatJids)
}

// commitKnown is markKnown with store called while the book is still held,
// so seed parts applied concurrently are serialized: each reads and extends
// the seed state the previous one committed, and no row is written over a
// newer one. It returns the stored records and the parts' peers.
func (b *whatsAppNameBook) commitKnown(chatJids []string, store func([]whatsAppRecord, []whatsAppNameRow) error) ([]whatsAppRecord, []types.JID, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	records, rows, peers := b.markKnownLocked(chatJids)
	if err := store(records, rows); err != nil {
		return nil, nil, err
	}
	return records, peers, nil
}

func (b *whatsAppNameBook) markKnownLocked(chatJids []string) (records []whatsAppRecord, rows []whatsAppNameRow, peers []types.JID) {
	seen := map[types.JID]bool{}
	for _, s := range chatJids {
		raw, err := types.ParseJID(s)
		if err != nil {
			continue
		}
		form, ok := whatsAppPersonForm(raw)
		if !ok {
			continue // groups and anything else: never tracked
		}
		peer, _ := b.canonical(form, types.EmptyJID)
		if form != peer && b.isSelf(peer) {
			records = append(records, whatsAppSelfRefreshRecord(form.String()))
		}
		if seen[peer] {
			continue
		}
		seen[peer] = true
		peers = append(peers, peer)
		row, _ := b.store.nameRow(peer.String())
		if row.Known {
			continue
		}
		row.JID, row.Known = peer.String(), true
		rows = append(rows, row)
	}
	return records, rows, peers
}
