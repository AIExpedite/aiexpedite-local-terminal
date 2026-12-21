// whatsapp_normalize.go — whatsmeow events → ingest records.
//
// The ONLY place WhatsApp content is read. It produces whatsAppRecord values
// (the batch record shapes in local/documents/features/whatsapp/WHATSAPP_INTEGRATION.md "Wire contract") and
// nothing else: no log line here or downstream ever carries text, a JID, a
// name or a media detail — the supervisor logs counts and link ids only.
//
// Coverage (shared-constants WHATSAPP_MESSAGE_TYPES): text and captions,
// replies (quotedId), edits, deletes for everyone, reactions, group join /
// leave notices, and media as metadata (mimetype, size, duration, file name,
// a photo's or video's dimensions) — never a location's coordinates.
// Everything else
// (polls, view-once, payments, …) is `unsupported`, so the thread still shows
// that something arrived.
//
// Identity. The cloud hashes (linkId, chatJid, senderJid, waMessageId) into
// the message document id, so the same message must normalize to the same
// JIDs whether it arrives through history sync or live, today or after a
// re-link. Every person (a direct chat, a sender, an operation's target)
// therefore goes through the link's identity resolver
// (whatsapp_identity.go), which hands back the identity first written for
// them; groups pass through unchanged.
//
// Photos and videos. Bytes are downloaded only by the media worker
// (whatsapp_media.go), never here. For an image or a video this file decides
// `media.fetch` from the proto alone (the type's byte cap, the content-type
// allowlist, the history window) and hands the worker a descriptor (direct
// path, media key, hashes) on the record's MediaDescriptor, which is never
// serialized: the outbox seals it into the link's `media` table in the same
// transaction as the record. The media key never leaves this computer.
package main

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// Persisted vocabulary — pinned against shared-constants by
// whatsapp_contract_test.go.
const (
	waRecordConversation = "conversation"
	waRecordMessage      = "message"

	waOpNew      = "new"
	waOpEdit     = "edit"
	waOpRevoke   = "revoke"
	waOpReaction = "reaction"

	waSourceHistory = "history"
	waSourceLive    = "live"

	waTypeText        = "text"
	waTypeImage       = "image"
	waTypeVideo       = "video"
	waTypeAudio       = "audio"
	waTypeVoiceNote   = "voiceNote"
	waTypeDocument    = "document"
	waTypeSticker     = "sticker"
	waTypeLocation    = "location"
	waTypeContact     = "contact"
	waTypeSystem      = "system"
	waTypeUnsupported = "unsupported"

	waChatDirect = "direct"
	waChatGroup  = "group"

	waMaxTextChars = 16 * 1024
	waMaxIDChars   = 256
)

// whatsAppEditFormerWindow is how long after a re-point an edit can still
// target a message stored under the identity it retired: WhatsApp's edit
// window, plus an hour of skew between this computer's clock (a former's
// RetiredAt) and the edit's time - read as the earliest of its stamps
// (whatsAppEditTime), so a clock running ahead only keeps more formers.
const whatsAppEditFormerWindow = whatsmeow.EditWindow + time.Hour

// whatsAppMedia is media METADATA, as the `op: new` record carries it. Bytes
// are downloaded only by the media worker (whatsapp_media.go), and the keys to
// them never leave this computer. Fetch is set for an image or a video only.
type whatsAppMedia struct {
	Mimetype    string `json:"mimetype,omitempty"`
	Size        uint64 `json:"size,omitempty"`
	DurationSec uint32 `json:"durationSec,omitempty"`
	FileName    string `json:"fileName,omitempty"`
	Width       uint32 `json:"width,omitempty"`
	Height      uint32 `json:"height,omitempty"`
	Fetch       string `json:"fetch,omitempty"`
}

// Media vocabulary and limits — pinned against shared-constants
// (WHATSAPP_MEDIA_FETCH, WHATSAPP_MEDIA_LIMITS, WHATSAPP_MEDIA_CONTENT_TYPES)
// by whatsapp_contract_test.go.
const (
	waMediaFetchAuto        = "auto"
	waMediaFetchOnDemand    = "onDemand"
	waMediaFetchTooLarge    = "tooLarge"
	waMediaFetchUnsupported = "unsupported"

	waMediaImageMaxBytes   = 16 * 1024 * 1024
	waMediaVideoMaxBytes   = 64 * 1024 * 1024
	waMediaHistoryAutoDays = 30
)

// whatsAppMediaContentTypes is WHATSAPP_MEDIA_CONTENT_TYPES.
var whatsAppMediaContentTypes = map[string][]string{
	waTypeImage: {"image/jpeg", "image/png", "image/webp", "image/gif"},
	waTypeVideo: {"video/mp4", "video/3gpp", "video/quicktime"},
}

// whatsAppMediaContentTypePattern is normalizeWhatsAppMediaContentType's shape.
var whatsAppMediaContentTypePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.+-]*/[a-z0-9][a-z0-9.+-]*$`)

// normalizeWhatsAppMediaContentType mirrors shared-constants: the bare,
// lower-case type ("Video/MP4; codecs=avc1" → "video/mp4"), or "" when it is
// not of the form a/b.
func normalizeWhatsAppMediaContentType(v string) string {
	bare, _, _ := strings.Cut(v, ";")
	bare = strings.ToLower(strings.TrimSpace(bare))
	if !whatsAppMediaContentTypePattern.MatchString(bare) {
		return ""
	}
	return bare
}

// whatsAppMediaMaxBytes is the byte cap of a fetchable type, 0 for any other.
func whatsAppMediaMaxBytes(typ string) uint64 {
	switch typ {
	case waTypeImage:
		return waMediaImageMaxBytes
	case waTypeVideo:
		return waMediaVideoMaxBytes
	}
	return 0
}

// whatsAppMediaFetch decides a photo's or video's `fetch` before any
// download: over the cap → tooLarge; a content type outside the allowlist →
// unsupported; live, or history newer than the window → auto; older history →
// onDemand. A proto with no direct path or media key is made unsupported by
// the caller (normalizeWhatsAppMessage): it can never be downloaded.
func whatsAppMediaFetch(typ, mimetype string, size uint64, source string, waTimestamp int64, now time.Time) string {
	if size > whatsAppMediaMaxBytes(typ) {
		return waMediaFetchTooLarge
	}
	if !slices.Contains(whatsAppMediaContentTypes[typ], normalizeWhatsAppMediaContentType(mimetype)) {
		return waMediaFetchUnsupported
	}
	if source == waSourceHistory && waTimestamp < now.Add(-waMediaHistoryAutoDays*24*time.Hour).UnixMilli() {
		return waMediaFetchOnDemand
	}
	return waMediaFetchAuto
}

// whatsAppMediaDescriptor is what the media worker needs to download, decrypt
// and report one photo or video. It holds the media key: it is never
// serialized into a record (MediaDescriptor is `json:"-"`), never logged, and
// rests only sealed in the link's outbox.db (whatsapp_outbox.go, `media`).
type whatsAppMediaDescriptor struct {
	DirectPath    string `json:"directPath"`
	MediaKey      []byte `json:"mediaKey"`
	FileEncSHA256 []byte `json:"fileEncSHA256"`
	FileSHA256    []byte `json:"fileSHA256"`
	FileLength    uint64 `json:"fileLength"`
	Mimetype      string `json:"mimetype"`
	Type          string `json:"type"`
	WaTimestamp   int64  `json:"waTimestamp"`
	Source        string `json:"source"`
	// The message's address as its records name it: the op:"media" record
	// and the grant carry them.
	ChatJid     string `json:"chatJid"`
	SenderJid   string `json:"senderJid"`
	WaMessageID string `json:"waMessageId"`
	// The message as WhatsApp keys it, for asking the phone to re-upload
	// (SendMediaRetryReceipt): the raw chat and sender, which the identity
	// resolver may have rewritten above.
	RawChat   string `json:"rawChat,omitempty"`
	RawSender string `json:"rawSender,omitempty"`
	FromMe    bool   `json:"fromMe,omitempty"`
	// UnknownTries counts grants answered WHATSAPP_MEDIA_MESSAGE_UNKNOWN.
	UnknownTries int `json:"unknownTries,omitempty"`
}

// whatsAppRecord is one batch record. DeviceSeq is assigned by the outbox.
type whatsAppRecord struct {
	Kind      string `json:"kind"`
	Op        string `json:"op,omitempty"`
	DeviceSeq int64  `json:"deviceSeq"`
	ChatJid   string `json:"chatJid"`
	// conversation
	ChatType string `json:"chatType,omitempty"`
	Name     string `json:"name,omitempty"`
	// MemberCount is how many people a group lists; set only from a history
	// sync (whatsAppHistoryMemberCount), absent otherwise.
	MemberCount int `json:"memberCount,omitempty"`
	// A direct chat's name decision (whatsapp_names.go): the winning name's
	// rank (shared-constants WHATSAPP_NAME_RANKS) and source time (Unix ms);
	// PriorSourceEmpty when the better source sent before is now empty;
	// ClearName when no eligible name is left (never with Name); IsSelf for
	// the linked account's own chat (always with ClearName); NameRefresh for a
	// name-only record, which the cloud applies to an existing chat and never
	// uses to create one.
	NameRank         int   `json:"nameRank,omitempty"`
	SourceUpdatedAt  int64 `json:"sourceUpdatedAt,omitempty"`
	PriorSourceEmpty bool  `json:"priorSourceEmpty,omitempty"`
	ClearName        bool  `json:"clearName,omitempty"`
	IsSelf           bool  `json:"isSelf,omitempty"`
	NameRefresh      bool  `json:"nameRefresh,omitempty"`
	// message
	SenderJid   string         `json:"senderJid,omitempty"`
	FromMe      bool           `json:"fromMe,omitempty"`
	WaMessageID string         `json:"waMessageId,omitempty"`
	WaTimestamp int64          `json:"waTimestamp,omitempty"`
	Source      string         `json:"source,omitempty"`
	CatchUp     bool           `json:"catchUp,omitempty"`
	Type        string         `json:"type,omitempty"`
	Text        string         `json:"text,omitempty"`
	Media       *whatsAppMedia `json:"media,omitempty"`
	QuotedID    string         `json:"quotedId,omitempty"`
	PushName    string         `json:"pushName,omitempty"`
	EditVersion int64          `json:"editVersion,omitempty"`
	ReactorJid  string         `json:"reactorJid,omitempty"`
	// Reaction is a pointer because "" (remove my reaction) is meaningful.
	Reaction *string `json:"reaction,omitempty"`
	// op:"media" (whatsapp_media.go): the attempt, its outcome, the bytes
	// stored and, for failed / unavailable, why.
	Attempt   int    `json:"attempt,omitempty"`
	Outcome   string `json:"outcome,omitempty"`
	Bytes     int64  `json:"bytes,omitempty"`
	ErrorCode string `json:"errorCode,omitempty"`
	// MediaDescriptor travels from normalization to the outbox only, which
	// seals it beside the record. Never serialized.
	MediaDescriptor *whatsAppMediaDescriptor `json:"-"`
}

// whatsAppIdentity is the link's identity resolver (whatsapp_identity.go).
type whatsAppIdentity interface {
	// Canonical is the identity the person addressed by primary (with its
	// alternate address alt, empty when the event carries none) is written
	// under. Anything that is not a person comes back as it is.
	Canonical(primary, alt types.JID) types.JID
	// Learn records that pn and lid are one person.
	Learn(pn, lid types.JID)
	// Resolve is Canonical plus every identity that person was written under
	// before a join re-pointed one of their forms (newest first, never the
	// identity it returns), read in one step. With shared, each former says
	// whether a row outside the person's own pair names it too.
	Resolve(primary, alt types.JID, shared bool) (types.JID, []whatsAppFormer)
}

// whatsAppNormalizeContext is what normalization needs beyond the event.
type whatsAppNormalizeContext struct {
	// OwnJID is the linked account (non-AD), to resolve "my message" targets.
	OwnJID types.JID
	// ReconnectedAt marks live messages older than the last reconnect as
	// catch-up (queued by WhatsApp while this companion was offline).
	ReconnectedAt time.Time
	// Identity resolves every person. Nil (pure mapping tests only): the
	// event's own addresses decide, phone number first.
	Identity whatsAppIdentity
	// Now is this computer's clock, the one a former's RetiredAt is on
	// (whatsAppEditTime). Nil: time.Now.
	Now func() time.Time
}

func (nc whatsAppNormalizeContext) now() time.Time {
	if nc.Now != nil {
		return nc.Now()
	}
	return time.Now()
}

// canonicalUser is the identity a person is written under.
func (nc whatsAppNormalizeContext) canonicalUser(primary, alt types.JID) types.JID {
	if nc.Identity != nil {
		return nc.Identity.Canonical(primary, alt)
	}
	return canonicalWhatsAppUser(primary, alt)
}

// resolveUser is the identity a person is written under and their former
// identities, from ONE resolver step: two separate calls could straddle a
// join and report the identity just used as a former. No formers without a
// resolver.
func (nc whatsAppNormalizeContext) resolveUser(primary, alt types.JID, shared bool) (types.JID, []whatsAppFormer) {
	if nc.Identity != nil {
		return nc.Identity.Resolve(primary, alt, shared)
	}
	return canonicalWhatsAppUser(primary, alt), nil
}

// whatsAppFormerJIDs is the formers' identities.
func whatsAppFormerJIDs(formers []whatsAppFormer) []types.JID {
	var out []types.JID
	for _, f := range formers {
		out = append(out, f.JID)
	}
	return out
}

// whatsAppEditableFormers is the formers that can still hold the target of
// an edit made at editAt (whatsAppEditTime). A message stored under a former
// identity was received before the re-point retired it, and WhatsApp accepts
// an edit only within whatsmeow.EditWindow of sending, so an edit later than
// that after the re-point targets a message under the current identity: a
// copy under the former would only park in the cloud, its text with it.
func whatsAppEditableFormers(formers []whatsAppFormer, editAt int64) []types.JID {
	var out []types.JID
	for _, f := range formers {
		if f.RetiredAt.UnixMilli() > editAt-whatsAppEditFormerWindow.Milliseconds() {
			out = append(out, f.JID)
		}
	}
	return out
}

// whatsAppEditTime is when an edit was made, for comparing with a former's
// RetiredAt: the earliest of its stamps. Its version is the EDITING device's
// clock, which can run ahead; the stanza's timestamp is WhatsApp's server;
// and this computer's clock at receipt is the one RetiredAt is on, so a live
// edit is measured on it whatever this clock's own error. The earliest only
// ever keeps more formers.
func whatsAppEditTime(rec whatsAppRecord, nc whatsAppNormalizeContext) int64 {
	at := min(rec.EditVersion, nc.now().UnixMilli())
	if rec.WaTimestamp > 0 {
		at = min(at, rec.WaTimestamp)
	}
	return at
}

// whatsAppSamePerson: a and b are the same address of a person, device part
// aside.
func whatsAppSamePerson(a, b types.JID) bool {
	fa, okA := whatsAppPersonForm(a)
	fb, okB := whatsAppPersonForm(b)
	return okA && okB && fa == fb
}

// learn passes a history chunk's mapping to the resolver.
func (nc whatsAppNormalizeContext) learn(pn, lid types.JID) {
	if nc.Identity != nil {
		nc.Identity.Learn(pn, lid)
	}
}

// canonicalWhatsAppUser is the resolver-less fallback: device part dropped,
// the phone-number address preferred over a LID when the event carries both.
func canonicalWhatsAppUser(primary, alt types.JID) types.JID {
	j := primary.ToNonAD()
	if j.Server == types.HiddenUserServer && !alt.IsEmpty() && alt.Server == types.DefaultUserServer {
		return alt.ToNonAD()
	}
	return j
}

// whatsAppChatAddress is how an event addresses its chat: the chat JID and,
// for a one-to-one chat, the peer's alternate address when the event carries
// it (SenderAlt for the peer's message, RecipientAlt for mine).
func whatsAppChatAddress(src types.MessageSource) (chat, alt types.JID) {
	chat = src.Chat.ToNonAD()
	if src.IsGroup || chat.Server == types.GroupServer {
		return chat, types.EmptyJID
	}
	if src.IsFromMe {
		return chat, src.RecipientAlt
	}
	return chat, src.SenderAlt
}

func whatsAppChatType(chat types.JID) string {
	if chat.Server == types.GroupServer {
		return waChatGroup
	}
	return waChatDirect
}

func clipWhatsAppText(s string) string {
	if len(s) <= waMaxTextChars {
		return s
	}
	cut := waMaxTextChars
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func clipWhatsAppID(s string) string {
	if len(s) > waMaxIDChars {
		return s[:waMaxIDChars]
	}
	return s
}

// whatsAppSkippableChat: status broadcasts (stories) and newsletters are out of
// scope.
func whatsAppSkippableChat(chat types.JID) bool {
	return chat == types.StatusBroadcastJID || chat.Server == types.BroadcastServer || chat.Server == types.NewsletterServer
}

// normalizeWhatsAppMessage maps one message event (live, or parsed from a
// history sync) to zero or more records.
func normalizeWhatsAppMessage(evt *events.Message, source string, nc whatsAppNormalizeContext) []whatsAppRecord {
	if evt == nil {
		return nil
	}
	rawChat, chatAlt := whatsAppChatAddress(evt.Info.MessageSource)
	if rawChat.IsEmpty() || whatsAppSkippableChat(rawChat) {
		return nil
	}
	msg := evt.Message
	// The chat and the sender are each resolved ONCE, their identity and
	// former identities in one step, and every record and copy below uses
	// those. Whether the sender's formers are named by anyone else too
	// (Shared) matters only to a reaction: it is the one op that takes
	// something off under them.
	isReaction := msg.GetProtocolMessage() == nil && msg.GetReactionMessage() != nil
	// The peer's own message in their 1:1 chat names one person twice
	// (whatsmeow: Chat = from.ToNonAD(), Sender = from, one alternate), and
	// they are resolved once: two resolutions could straddle a join and store
	// the message at (former, identity), a pair no later op targets.
	peerChat := !evt.Info.IsFromMe && whatsAppSamePerson(rawChat, evt.Info.Sender)
	chat, chatFormers := nc.resolveUser(rawChat, chatAlt, isReaction && peerChat)
	sender, senderFormers := chat, chatFormers
	if !peerChat {
		sender, senderFormers = nc.resolveUser(evt.Info.Sender, evt.Info.SenderAlt, isReaction)
	}
	base := whatsAppRecord{
		Kind:        waRecordMessage,
		ChatJid:     chat.String(),
		SenderJid:   sender.String(),
		WaMessageID: clipWhatsAppID(string(evt.Info.ID)),
		WaTimestamp: evt.Info.Timestamp.UnixMilli(),
		Source:      source,
	}
	if msg == nil {
		return nil
	}

	if pm := msg.GetProtocolMessage(); pm != nil {
		target := pm.GetKey()
		switch pm.GetType() {
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			rec := base
			rec.Op = waOpEdit
			rec.WaMessageID = clipWhatsAppID(target.GetID())
			rec.EditVersion = pm.GetTimestampMS()
			if rec.EditVersion == 0 {
				rec.EditVersion = base.WaTimestamp
			}
			text, _, _, _, _ := whatsAppContent(pm.GetEditedMessage())
			rec.Text = clipWhatsAppText(text)
			// Only the author edits: the target's author is this sender. The
			// copies carry the new text, so they go only under formers that
			// can still hold an editable target.
			at := whatsAppEditTime(rec, nc)
			return whatsAppTargetCopies(rec,
				whatsAppEditableFormers(chatFormers, at), whatsAppEditableFormers(senderFormers, at))
		case waE2E.ProtocolMessage_REVOKE:
			rec := base
			rec.Op = waOpRevoke
			rec.WaMessageID = clipWhatsAppID(target.GetID())
			// The target's author is the key's participant (an admin's
			// revoke), else the revoker. A revoke carries no text: every
			// former gets its copy, however long ago it was retired.
			authorFormers := senderFormers
			if p := target.GetParticipant(); p != "" {
				if j, err := types.ParseJID(p); err == nil {
					var author types.JID
					author, authorFormers = nc.resolveUser(j, types.EmptyJID, false)
					rec.SenderJid = author.String()
				}
			}
			return whatsAppTargetCopies(rec, whatsAppFormerJIDs(chatFormers), whatsAppFormerJIDs(authorFormers))
		default:
			// Key shares, history notifications, ephemeral settings: not content.
			return nil
		}
	}

	if rm := msg.GetReactionMessage(); rm != nil {
		rec := base
		rec.Op = waOpReaction
		key := rm.GetKey()
		rec.WaMessageID = clipWhatsAppID(key.GetID())
		rec.ReactorJid = sender.String()
		author, authorAlt := whatsAppReactionTarget(key.GetParticipant(), key.GetFromMe(), evt.Info, rawChat, chatAlt, nc)
		// One resolution per person per event: a reaction to the reactor's
		// own message, or to the peer's in a 1:1 chat, reuses the one above
		// rather than resolving them again across a possible join.
		var authorID types.JID
		var authorFormers []whatsAppFormer
		switch {
		case author == evt.Info.Sender && authorAlt == evt.Info.SenderAlt:
			authorID, authorFormers = sender, senderFormers
		case author == rawChat && authorAlt == chatAlt:
			authorID, authorFormers = chat, chatFormers
		default:
			authorID, authorFormers = nc.resolveUser(author, authorAlt, false)
		}
		rec.SenderJid = authorID.String()
		reaction := rm.GetText()
		rec.Reaction = &reaction
		targets := whatsAppTargetCopies(rec, whatsAppFormerJIDs(chatFormers), whatsAppFormerJIDs(authorFormers))
		out := append([]whatsAppRecord(nil), targets...)
		// A reactor holds one reaction per message, keyed by their identity.
		// One left under a former identity is taken off, or it would show
		// beside every change made since the join. Not under a former another
		// row names too (Shared): a number recycled to someone else is THEIR
		// identity now, and this would take their reaction off. And never
		// under the identity this reaction goes out as, which would take it
		// off itself: Resolve read both in one step, so it cannot list it,
		// but nothing is lost by checking.
		removed := ""
		for _, former := range senderFormers {
			if former.Shared || former.JID.String() == rec.ReactorJid {
				continue
			}
			for _, t := range targets {
				t.ReactorJid = former.JID.String()
				t.Reaction = &removed
				out = append(out, t)
			}
		}
		return out
	}

	rec := base
	rec.Op = waOpNew
	rec.FromMe = evt.Info.IsFromMe
	rec.PushName = evt.Info.PushName
	if source == waSourceLive && !nc.ReconnectedAt.IsZero() && evt.Info.Timestamp.Before(nc.ReconnectedAt) {
		rec.CatchUp = true
	}
	text, typ, media, quoted, desc := whatsAppContent(msg)
	if evt.IsViewOnce {
		// View-once content is never stored, not even its caption.
		text, typ, media, desc = "", waTypeUnsupported, nil, nil
	}
	rec.Text = clipWhatsAppText(text)
	rec.Type = typ
	rec.Media = media
	rec.QuotedID = clipWhatsAppID(quoted)
	if media != nil && (typ == waTypeImage || typ == waTypeVideo) {
		media.Fetch = whatsAppMediaFetch(typ, media.Mimetype, media.Size, source, rec.WaTimestamp, nc.now())
		switch {
		case media.Fetch != waMediaFetchAuto && media.Fetch != waMediaFetchOnDemand:
		case desc == nil:
			// No direct path or media key: nothing here could ever download
			// it. auto would leave the cloud showing "loading" until it went
			// stale; unsupported shows "open WhatsApp to view" at once.
			media.Fetch = waMediaFetchUnsupported
		default:
			desc.WaTimestamp, desc.Source = rec.WaTimestamp, source
			desc.ChatJid, desc.SenderJid, desc.WaMessageID = rec.ChatJid, rec.SenderJid, rec.WaMessageID
			desc.RawChat, desc.RawSender, desc.FromMe = evt.Info.Chat.String(), evt.Info.Sender.String(), evt.Info.IsFromMe
			rec.MediaDescriptor = desc
		}
	}
	return []whatsAppRecord{rec}
}

// whatsAppReactionTarget is the address (primary, alt, as resolveUser
// takes them) of whoever wrote the message a reaction points at. The key's
// FromMe is from the REACTOR's point of view.
func whatsAppReactionTarget(participant string, keyFromMe bool, info types.MessageInfo, rawChat, chatAlt types.JID, nc whatsAppNormalizeContext) (types.JID, types.JID) {
	if participant != "" {
		if j, err := types.ParseJID(participant); err == nil {
			return j, types.EmptyJID
		}
	}
	if keyFromMe {
		return info.Sender, info.SenderAlt // the reactor reacted to their own message
	}
	if info.IsFromMe {
		return rawChat, chatAlt // I reacted to the peer's message in a 1:1 chat
	}
	if !nc.OwnJID.IsEmpty() {
		return nc.OwnJID, types.EmptyJID // the peer reacted to my message
	}
	return rawChat, chatAlt
}

// whatsAppTargetCopies returns rec, an edit, revoke or reaction, then a copy
// aimed at each place an earlier copy of its target may be stored: under a
// former identity (whatsapp_identity.go, Resolve) of the chat - a person's
// 1:1 chat - or of the target's author. The cloud parks a copy whose target
// does not exist, and drops it when the park expires.
func whatsAppTargetCopies(rec whatsAppRecord, chatFormers, authorFormers []types.JID) []whatsAppRecord {
	out := []whatsAppRecord{rec}
	if len(chatFormers) == 0 && len(authorFormers) == 0 {
		return out
	}
	if rec.ChatJid == rec.SenderJid {
		// The peer's own message in their 1:1 chat: the chat and the author
		// are one person, re-pointed together.
		seen := map[string]bool{rec.ChatJid: true}
		for _, f := range append(append([]types.JID(nil), chatFormers...), authorFormers...) {
			if s := f.String(); !seen[s] {
				seen[s] = true
				cp := rec
				cp.ChatJid, cp.SenderJid = s, s
				out = append(out, cp)
			}
		}
		return out
	}
	// A former equal to the record's own chat or author would repeat a
	// record already in out (formers read apart from the identity, across a
	// join, could list it).
	chats := []string{rec.ChatJid}
	for _, f := range chatFormers {
		if s := f.String(); s != rec.ChatJid {
			chats = append(chats, s)
		}
	}
	authors := []string{rec.SenderJid}
	for _, f := range authorFormers {
		if s := f.String(); s != rec.SenderJid {
			authors = append(authors, s)
		}
	}
	for i, c := range chats {
		for j, a := range authors {
			if i == 0 && j == 0 {
				continue
			}
			cp := rec
			cp.ChatJid, cp.SenderJid = c, a
			out = append(out, cp)
		}
	}
	return out
}

// whatsAppContent extracts (text/caption, type, media metadata, quoted id) and,
// for an image or a video, the descriptor the media worker downloads it by
// (without the message's address, which the caller fills). Whether the
// descriptor is kept is the caller's decision (whatsAppMediaFetch).
func whatsAppContent(msg *waE2E.Message) (string, string, *whatsAppMedia, string, *whatsAppMediaDescriptor) {
	if msg == nil {
		return "", waTypeUnsupported, nil, "", nil
	}
	if dwc := msg.GetDocumentWithCaptionMessage(); dwc != nil && dwc.GetMessage() != nil {
		msg = dwc.GetMessage()
	}
	switch {
	case msg.GetConversation() != "":
		return msg.GetConversation(), waTypeText, nil, "", nil
	case msg.GetExtendedTextMessage() != nil:
		m := msg.GetExtendedTextMessage()
		return m.GetText(), waTypeText, nil, m.GetContextInfo().GetStanzaID(), nil
	case msg.GetImageMessage() != nil:
		m := msg.GetImageMessage()
		return m.GetCaption(), waTypeImage,
			&whatsAppMedia{Mimetype: m.GetMimetype(), Size: m.GetFileLength(), Width: m.GetWidth(), Height: m.GetHeight()},
			m.GetContextInfo().GetStanzaID(), whatsAppDescriptorOf(m, waTypeImage, m.GetMimetype(), m.GetFileLength())
	case msg.GetVideoMessage() != nil:
		m := msg.GetVideoMessage()
		return m.GetCaption(), waTypeVideo,
			&whatsAppMedia{Mimetype: m.GetMimetype(), Size: m.GetFileLength(), DurationSec: m.GetSeconds(), Width: m.GetWidth(), Height: m.GetHeight()},
			m.GetContextInfo().GetStanzaID(), whatsAppDescriptorOf(m, waTypeVideo, m.GetMimetype(), m.GetFileLength())
	case msg.GetAudioMessage() != nil:
		m := msg.GetAudioMessage()
		typ := waTypeAudio
		if m.GetPTT() {
			typ = waTypeVoiceNote
		}
		return "", typ, &whatsAppMedia{Mimetype: m.GetMimetype(), Size: m.GetFileLength(), DurationSec: m.GetSeconds()}, m.GetContextInfo().GetStanzaID(), nil
	case msg.GetDocumentMessage() != nil:
		m := msg.GetDocumentMessage()
		return m.GetCaption(), waTypeDocument, &whatsAppMedia{Mimetype: m.GetMimetype(), Size: m.GetFileLength(), FileName: m.GetFileName()}, m.GetContextInfo().GetStanzaID(), nil
	case msg.GetStickerMessage() != nil:
		m := msg.GetStickerMessage()
		return "", waTypeSticker, &whatsAppMedia{Mimetype: m.GetMimetype(), Size: m.GetFileLength()}, m.GetContextInfo().GetStanzaID(), nil
	case msg.GetLocationMessage() != nil:
		// Coordinates are not metadata: never stored.
		return "", waTypeLocation, &whatsAppMedia{}, msg.GetLocationMessage().GetContextInfo().GetStanzaID(), nil
	case msg.GetLiveLocationMessage() != nil:
		return "", waTypeLocation, &whatsAppMedia{}, "", nil
	case msg.GetContactMessage() != nil:
		return "", waTypeContact, &whatsAppMedia{}, msg.GetContactMessage().GetContextInfo().GetStanzaID(), nil
	case msg.GetContactsArrayMessage() != nil:
		return "", waTypeContact, &whatsAppMedia{}, "", nil
	}
	return "", waTypeUnsupported, nil, "", nil
}

// whatsAppDownloadable is the part of an image or video proto a download needs.
type whatsAppDownloadable interface {
	GetDirectPath() string
	GetMediaKey() []byte
	GetFileSHA256() []byte
	GetFileEncSHA256() []byte
}

// whatsAppDescriptorOf copies a photo's or video's download fields. Nil when
// the proto carries no path or key: nothing could be downloaded.
func whatsAppDescriptorOf(m whatsAppDownloadable, typ, mimetype string, length uint64) *whatsAppMediaDescriptor {
	if m.GetDirectPath() == "" || len(m.GetMediaKey()) == 0 {
		return nil
	}
	return &whatsAppMediaDescriptor{
		DirectPath: m.GetDirectPath(), MediaKey: slices.Clone(m.GetMediaKey()),
		FileEncSHA256: slices.Clone(m.GetFileEncSHA256()), FileSHA256: slices.Clone(m.GetFileSHA256()),
		FileLength: length, Mimetype: mimetype, Type: typ,
	}
}

// normalizeWhatsAppGroupInfo turns join / leave notices into system records.
// The participants are not written into the text — the thread says "joined" /
// "left" against the participant as sender, resolved through the store's LID
// mapping so it matches the identity that member's messages normalize to.
//
// A notice is keyed by its verb and its whole-second timestamp, so live
// notices of one verb for one person within one second still merge into one
// message: each event arrives alone, with nothing to number it against
// (normalizeWhatsAppHistory numbers such repeats within a chunk, but not
// repeats a sync splits across chunks).
func normalizeWhatsAppGroupInfo(evt *events.GroupInfo, nc whatsAppNormalizeContext) []whatsAppRecord {
	if evt == nil || evt.JID.IsEmpty() {
		return nil
	}
	chat := evt.JID.ToNonAD().String()
	ts := evt.Timestamp.UnixMilli()
	var out []whatsAppRecord
	add := func(list []types.JID, verb string) {
		for _, p := range list {
			who := nc.canonicalUser(p, types.EmptyJID).String()
			out = append(out, whatsAppRecord{
				Kind: waRecordMessage, Op: waOpNew, ChatJid: chat, SenderJid: who,
				// No WhatsApp id exists for a notification: one is derived from
				// what makes it unique, so a redelivery collapses.
				WaMessageID: "sys-" + verb + "-" + strconv.FormatInt(ts, 10),
				WaTimestamp: ts, Source: waSourceLive, Type: waTypeSystem, Text: verb,
			})
		}
	}
	add(evt.Join, "joined")
	add(evt.Leave, "left")
	return out
}

// whatsAppHistoryStubVerb maps the history-sync stub types we show.
func whatsAppHistoryStubVerb(stub waWeb.WebMessageInfo_StubType) string {
	switch stub {
	case waWeb.WebMessageInfo_GROUP_PARTICIPANT_ADD, waWeb.WebMessageInfo_GROUP_PARTICIPANT_INVITE:
		return "joined"
	case waWeb.WebMessageInfo_GROUP_PARTICIPANT_REMOVE, waWeb.WebMessageInfo_GROUP_PARTICIPANT_LEAVE:
		return "left"
	}
	return ""
}

// whatsAppWebMessageParser is whatsmeow's Client.ParseWebMessage.
type whatsAppWebMessageParser func(chat types.JID, msg *waWeb.WebMessageInfo) (*events.Message, error)

// normalizeWhatsAppHistory maps one history-sync chunk to conversation and
// message records (source: history). Unparseable entries are skipped and
// counted, never logged.
func normalizeWhatsAppHistory(data *waHistorySync.HistorySync, parse whatsAppWebMessageParser, nc whatsAppNormalizeContext) (records []whatsAppRecord, skipped int) {
	if data == nil {
		return nil, 0
	}
	// The chunk's own mappings are learned before anything in it is resolved:
	// whatsmeow stores them on a goroutine of its own, which this chunk's
	// dispatch races, and history messages carry no alternate address.
	for _, m := range data.GetPhoneNumberToLidMappings() {
		pn, errPN := types.ParseJID(m.GetPnJID())
		lid, errLID := types.ParseJID(m.GetLidJID())
		if errPN == nil && errLID == nil {
			nc.learn(pn, lid)
		}
	}
	for _, conv := range data.GetConversations() {
		if pn, lid := whatsAppConversationPair(conv); !pn.IsEmpty() && !lid.IsEmpty() {
			nc.learn(pn, lid)
		}
	}
	// stubIDs lists, per notice key (chat, participant, id), the distinct
	// stubs given that key so far in this chunk.
	stubIDs := map[string][]string{}
	for _, conv := range data.GetConversations() {
		chat, err := types.ParseJID(conv.GetID())
		if err != nil || whatsAppSkippableChat(chat) {
			skipped++
			continue
		}
		// A direct chat is announced under the same identity its messages
		// normalize to, or the two would land in different conversations.
		// Its name is the runner's to fill (whatsapp_names.go ranks it
		// against every other source); a group's name is the chunk's.
		rawChat := chat.ToNonAD()
		chat = nc.canonicalUser(rawChat, types.EmptyJID)
		rec := whatsAppRecord{
			Kind: waRecordConversation, ChatJid: chat.String(), ChatType: whatsAppChatType(chat),
			MemberCount: whatsAppHistoryMemberCount(conv, chat),
		}
		if rec.ChatType == waChatGroup {
			rec.Name = conv.GetName()
			if rec.Name == "" {
				rec.Name = conv.GetDisplayName()
			}
		}
		records = append(records, rec)
		for _, hm := range conv.GetMessages() {
			web := hm.GetMessage()
			if web == nil {
				skipped++
				continue
			}
			if verb := whatsAppHistoryStubVerb(web.GetMessageStubType()); verb != "" {
				ts := int64(web.GetMessageTimestamp()) * 1000
				stubID := web.GetKey().GetID()
				if stubID == "" {
					// No id to tell it by: its content stands in, so the
					// same id-less stub listed twice stays one message while
					// differing ones are still numbered. Never emitted, only
					// compared.
					stubID = "\x00" + web.GetMessageStubType().String() + "|" +
						strings.Join(web.GetMessageStubParameters(), ",")
				}
				// One stub naming one person twice (two forms of them) is one
				// notice for them.
				named := map[string]bool{}
				for _, p := range web.GetMessageStubParameters() {
					who, err := types.ParseJID(p)
					if err != nil {
						continue
					}
					sender := nc.canonicalUser(who, types.EmptyJID).String()
					if named[sender] {
						continue
					}
					named[sender] = true
					// Keyed exactly like the live notice of the same event
					// (normalizeWhatsAppGroupInfo; both timestamps are whole
					// seconds): a notice seen live and then again in a
					// history sync - a re-link's, say - collapses into one.
					id := "sys-" + verb + "-" + strconv.FormatInt(ts, 10)
					// Whole seconds, and two verbs for four stub types, let
					// distinct stubs share that key (X is invited, removed and
					// invited again within one second). They are numbered:
					// the first keeps the live key, the n-th becomes
					// "<key>-n". The stub's own id (its content, without one)
					// decides what is distinct, so one stub listed twice stays
					// one message.
					k := chat.String() + "|" + sender + "|" + id
					n := slices.Index(stubIDs[k], stubID)
					if n < 0 {
						stubIDs[k] = append(stubIDs[k], stubID)
						n = len(stubIDs[k]) - 1
					}
					if n > 0 {
						id += "-" + strconv.Itoa(n+1)
					}
					records = append(records, whatsAppRecord{
						Kind: waRecordMessage, Op: waOpNew, ChatJid: chat.String(),
						SenderJid: sender, WaMessageID: id,
						WaTimestamp: ts, Source: waSourceHistory, Type: waTypeSystem, Text: verb,
					})
				}
				continue
			}
			// whatsmeow parses against the chat as WhatsApp keyed it.
			evt, err := parse(rawChat, web)
			if err != nil || evt == nil {
				skipped++
				continue
			}
			records = append(records, normalizeWhatsAppMessage(evt, waSourceHistory, nc)...)
		}
	}
	return records, skipped
}

// whatsAppHistoryMemberCount is how many people a history-sync group lists
// (its participant list, each entry counted once), which the assistant names
// a group by ("the group 'Design team' (8 people)"). 0, and so absent, for a
// direct chat or a group that lists nobody. Only history carries the whole
// list: a live group event names who joined or left, and asking WhatsApp for
// the list would be a network call per group.
func whatsAppHistoryMemberCount(conv *waHistorySync.Conversation, chat types.JID) int {
	if chat.Server != types.GroupServer {
		return 0
	}
	members := map[string]bool{}
	for _, p := range conv.GetParticipant() {
		if jid := p.GetUserJID(); jid != "" {
			members[jid] = true
		}
	}
	return len(members)
}

// whatsAppConversationPair is the (phone number, LID) pair a history
// conversation names, empty where it names none. The conversation's own id
// is one of the two forms, and usually only the OTHER form's field is set
// (a LID-keyed chat carries pnJID, a phone-keyed one lidJID), so the id
// stands in for whichever field is empty.
func whatsAppConversationPair(conv *waHistorySync.Conversation) (pn, lid types.JID) {
	parse := func(s string) types.JID {
		if s == "" {
			return types.EmptyJID
		}
		j, err := types.ParseJID(s)
		if err != nil {
			return types.EmptyJID
		}
		return j.ToNonAD()
	}
	pn, lid = parse(conv.GetPnJID()), parse(conv.GetLidJID())
	switch id := parse(conv.GetID()); id.Server {
	case types.HiddenUserServer:
		if lid.IsEmpty() {
			lid = id
		}
	case types.DefaultUserServer, types.LegacyUserServer:
		if pn.IsEmpty() {
			pn = id
		}
	}
	return pn, lid
}

// whatsAppConversationRecord announces a chat, under the chat identity its
// messages were normalized to. A direct chat's name decision is applied to
// it by the name book (whatsAppNameDecision.apply).
func whatsAppConversationRecord(chatJid string, isGroup bool) whatsAppRecord {
	chatType := waChatDirect
	if isGroup {
		chatType = waChatGroup
	}
	return whatsAppRecord{Kind: waRecordConversation, ChatJid: chatJid, ChatType: chatType}
}

// whatsAppHistoryMappedPeople is the phone-number JID of every PN/LID pair a
// history chunk lists.
func whatsAppHistoryMappedPeople(data *waHistorySync.HistorySync) []types.JID {
	var out []types.JID
	for _, m := range data.GetPhoneNumberToLidMappings() {
		if pn, err := types.ParseJID(m.GetPnJID()); err == nil {
			out = append(out, pn)
		}
	}
	return out
}

// whatsAppHistoryNameObservations is what a history chunk says about direct
// chats' names (whatsapp_names.go): InlineContacts (full name, first name,
// username), the chunk's Pushnames, and a direct conversation's Name and
// DisplayName (rank 8). Each is only an observation: the book ranks it.
// Groups contribute nothing.
func whatsAppHistoryNameObservations(data *waHistorySync.HistorySync) []whatsAppNameObservation {
	if data == nil {
		return nil
	}
	var out []whatsAppNameObservation
	parse := func(s string) types.JID {
		if s == "" {
			return types.EmptyJID
		}
		j, err := types.ParseJID(s)
		if err != nil {
			return types.EmptyJID
		}
		return j.ToNonAD()
	}
	for _, c := range data.GetInlineContacts() {
		pn, lid := parse(c.GetPnJID()), parse(c.GetLidJID())
		primary, alt := pn, lid
		if primary.IsEmpty() {
			primary, alt = lid, types.EmptyJID
		}
		if primary.IsEmpty() {
			continue
		}
		names := map[string]string{}
		for key, value := range map[string]string{
			waNameInlineFull: c.GetFullName(), waNameInlineFirst: c.GetFirstName(), waNameInlineUser: c.GetUsername(),
		} {
			if value != "" {
				names[key] = value
			}
		}
		out = append(out, whatsAppNameObservation{
			Primary: primary, Alt: alt, Names: names,
			Replace: []string{waNameInlineFull, waNameInlineFirst, waNameInlineUser},
		})
	}
	for _, p := range data.GetPushnames() {
		if who := parse(p.GetID()); !who.IsEmpty() && p.GetPushname() != "" {
			out = append(out, whatsAppNameObservation{Primary: who, Names: map[string]string{waNamePush: p.GetPushname()}})
		}
	}
	for _, conv := range data.GetConversations() {
		chat := parse(conv.GetID())
		if _, person := whatsAppPersonForm(chat); !person {
			continue
		}
		names := map[string]string{}
		if v := conv.GetName(); v != "" {
			names[waNameHistName] = v
		}
		if v := conv.GetDisplayName(); v != "" {
			names[waNameHistDisplay] = v
		}
		if len(names) == 0 {
			continue
		}
		pn, lid := whatsAppConversationPair(conv)
		primary, alt := chat, types.EmptyJID
		if chat == pn {
			alt = lid
		} else if chat == lid {
			alt = pn
		}
		out = append(out, whatsAppNameObservation{Primary: primary, Alt: alt, Names: names})
	}
	return out
}

// normalizeWhatsAppOwnSend is the record of a text this computer sent itself
// (whatsapp_send.go). WhatsApp delivers a companion's own send to none of its
// event handlers, so without this the thread would show it only after a
// later history sync. It is the event whatsmeow would have dispatched for the
// message, normalized like any live one: op new, fromMe, source live, the
// chat and the linked account each resolved through the identity resolver,
// so a history copy of it later collapses into the same message. Never
// catch-up: it was sent just now. Nothing without a linked account.
func normalizeWhatsAppOwnSend(chat types.JID, id string, at time.Time, text string, nc whatsAppNormalizeContext) []whatsAppRecord {
	if nc.OwnJID.IsEmpty() {
		return nil
	}
	evt := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat: chat, Sender: nc.OwnJID, IsFromMe: true, IsGroup: chat.Server == types.GroupServer,
			},
			ID: types.MessageID(id), Timestamp: at,
		},
		Message: &waE2E.Message{Conversation: &text},
	}
	nc.ReconnectedAt = time.Time{}
	return normalizeWhatsAppMessage(evt, waSourceLive, nc)
}
