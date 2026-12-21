package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// Contract pins. The Go agent cannot import shared-constants, so these
// literals are the agent's copy of WHATSAPP_LINK_STATES, WHATSAPP_COMMAND_TYPES,
// WHATSAPP_SYNC_KINDS, the message vocabulary and the error codes it reports
// (shared-constants src/constants/whatsapp.js, tests/whatsapp.test.js pins the
// same strings). A rename on either side is a data migration and an agent
// flag day — change both or neither.
func TestWhatsAppContractPins(t *testing.T) {
	pins := [][2]string{
		{waStatePairingRequired, "pairingRequired"},
		{waStatePairing, "pairing"},
		{waStateConnecting, "connecting"},
		{waStateSyncingHistory, "syncingHistory"},
		{waStateConnected, "connected"},
		{waStateAuthExpired, "authExpired"},
		{waStateDisconnecting, "disconnecting"},
		{waStateError, "error"},
		{whatsAppLinkStartCommand, "__whatsapp_link_start__"},
		{whatsAppLinkCancelCommand, "__whatsapp_link_cancel__"},
		{whatsAppUnlinkCommand, "__whatsapp_unlink__"},
		{whatsAppResyncStateCommand, "__whatsapp_resync_state__"},
		{whatsAppSendTextCommand, "__whatsapp_send_text__"},
		{whatsAppKnownChatsCommand, "__whatsapp_known_chats__"},
		{waSyncKindState, "state"},
		{waSyncKindHeartbeat, "heartbeat"},
		{waSyncKindPairing, "pairing"},
		{waSyncKindBatch, "batch"},
		{waSyncKindAck, "ack"},
		{waSyncKindSendResult, "sendResult"},
		{waSendOutcomeSent, "sent"},
		{waSendOutcomeFailed, "failed"},
		{waSendOutcomeUnknown, "unknown"},
		{waAckUnlink, "unlink"},
		{waPairQR, "qr"},
		{waPairPhoneCode, "phoneCode"},
		{waRecordConversation, "conversation"},
		{waRecordMessage, "message"},
		{waOpNew, "new"},
		{waOpEdit, "edit"},
		{waOpRevoke, "revoke"},
		{waOpReaction, "reaction"},
		{waSourceHistory, "history"},
		{waSourceLive, "live"},
		{waTypeText, "text"},
		{waTypeImage, "image"},
		{waTypeVideo, "video"},
		{waTypeAudio, "audio"},
		{waTypeVoiceNote, "voiceNote"},
		{waTypeDocument, "document"},
		{waTypeSticker, "sticker"},
		{waTypeLocation, "location"},
		{waTypeContact, "contact"},
		{waTypeSystem, "system"},
		{waTypeUnsupported, "unsupported"},
		{waChatDirect, "direct"},
		{waChatGroup, "group"},
		{waErrAccountRestricted, "WHATSAPP_ACCOUNT_RESTRICTED"},
		{waErrConnectFailing, "WHATSAPP_CONNECT_FAILING"},
		{waErrClientOutdated, "WHATSAPP_CLIENT_OUTDATED"},
		{waErrSecureStorageUnavailable, "WHATSAPP_SECURE_STORAGE_UNAVAILABLE"},
		{waErrLinkFenced, "WHATSAPP_LINK_FENCED"},
		// The device's definite send refusals (WHATSAPP_ERROR_CODES).
		{waErrSendStale, "WHATSAPP_SEND_STALE"},
		{waErrSendNotConnected, "WHATSAPP_SEND_NOT_CONNECTED"},
		{waErrSendRecipientUnavailable, "WHATSAPP_SEND_RECIPIENT_UNAVAILABLE"},
		{waErrSendRefused, "WHATSAPP_SEND_REFUSED"},
		{whatsAppProposalIDPattern.String(), "^[A-Za-z0-9]{20}$"}, // WHATSAPP_PROPOSAL_ID_PATTERN
	}
	for _, p := range pins {
		if got, want := p[0], p[1]; got != want {
			t.Errorf("pinned value drifted: %q != %q", got, want)
		}
	}
	if whatsAppPairingHKDFSalt != "aix-whatsapp-pairing-v1" || whatsAppPairingHKDFInfo != "aix-whatsapp-pairing-payload" {
		t.Error("pairing HKDF parameters drifted from WHATSAPP_PAIRING_CRYPTO")
	}
	if whatsAppBatchMaxRecords != 200 || whatsAppBatchMaxBodyBytes != 512*1024 {
		t.Error("batch bounds drifted from WHATSAPP_INGEST_LIMITS")
	}
	if whatsAppCommandParamsMaxBytes != 4096 {
		t.Error("the command parameter bound drifted from WHATSAPP_COMMAND_PARAMS_MAX_BYTES")
	}
	// terminal-service's WHATSAPP_MIN_AGENT_PROTOCOL refuses to pair below
	// this; raising it there before a release reports it locks every
	// computer out of linking. `sendText` is what isWhatsAppSendCapable
	// reads before terminal-service publishes a send, `contactNames` what
	// isWhatsAppContactNamesCapable reads before it publishes the seed.
	capability, _ := json.Marshal(currentWhatsAppCapability())
	if whatsAppAgentProtocol != 2 || !strings.HasSuffix(string(capability), `,"protocol":2,"sendText":true,"contactNames":true,"media":true}`) {
		t.Errorf("capabilities.whatsapp drifted: %s", capability)
	}
	// The sendResult report's keys (the whatsapp-service ingest reads them).
	p := whatsAppSendTextParams{LinkID: "lnk_1", Generation: 3, ProposalID: "AbCdEfGhIjKlMnOpQrSt", Attempt: 2, ChatJid: "x", Text: "y"}
	for _, c := range []struct {
		res  whatsAppSendResult
		want string
	}{
		{whatsAppSendResult{Outcome: waSendOutcomeSent, WaMessageID: "3EB0AB", SentAt: 1_800_000_000_000},
			`{"attempt":2,"generation":3,"kind":"sendResult","linkId":"lnk_1","outcome":"sent","proposalId":"AbCdEfGhIjKlMnOpQrSt","sentAt":1800000000000,"v":1,"waMessageId":"3EB0AB"}`},
		{whatsAppSendFailure(waErrSendStale),
			`{"attempt":2,"errorCode":"WHATSAPP_SEND_STALE","generation":3,"kind":"sendResult","linkId":"lnk_1","outcome":"failed","proposalId":"AbCdEfGhIjKlMnOpQrSt","v":1}`},
		{whatsAppSendResult{Outcome: waSendOutcomeUnknown},
			`{"attempt":2,"generation":3,"kind":"sendResult","linkId":"lnk_1","outcome":"unknown","proposalId":"AbCdEfGhIjKlMnOpQrSt","v":1}`},
	} {
		if raw, _ := json.Marshal(c.res.payload(p, 3)); string(raw) != c.want {
			t.Errorf("sendResult drifted:\n got %s\nwant %s", raw, c.want)
		}
	}
}

// The sync signature canonical, asserted against the vectors terminal-service
// verifies too (testdata/whatsapp_sync_signature_vectors.json in both repos).
func TestWhatsAppSyncSignatureVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/whatsapp_sync_signature_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Vectors []struct {
			Name, AgentID, Secret, Body, SignedMessage, Signature string
			Timestamp                                             int64
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Vectors) == 0 {
		t.Fatal("no vectors")
	}
	for _, v := range file.Vectors {
		msg := buildWhatsAppSyncSignedMessage(v.AgentID, v.Timestamp, []byte(v.Body))
		if msg != v.SignedMessage {
			t.Errorf("%s: canonical %q, want %q", v.Name, msg, v.SignedMessage)
		}
		if sig := generateHMAC(msg, v.Secret); sig != v.Signature {
			t.Errorf("%s: signature %s, want %s", v.Name, sig, v.Signature)
		}
	}
}

// Every WhatsApp command skips the generic staleness and rate-limit gates and
// passes a drain (whatsapp_commands.go, isWhatsAppCommand): their refusals
// answer on the results topic, which whatsapp-service never reads. The send
// applies the staleness rule itself (whatsapp_send_test.go).
func TestWhatsAppCommandsAreOperationalDemand(t *testing.T) {
	for _, c := range []string{whatsAppLinkStartCommand, whatsAppLinkCancelCommand, whatsAppUnlinkCommand, whatsAppResyncStateCommand, whatsAppSendTextCommand,
		whatsAppKnownChatsCommand, whatsAppMediaFetchCommand} {
		if !isInternalDemandCommand(c) {
			t.Errorf("%s must skip staleness / rate limits", c)
		}
		if !isOperationalCommand(c) {
			t.Errorf("%s must pass a drain", c)
		}
	}
	if isWhatsAppCommand("__whatsapp_unknown__") {
		t.Error("unknown WhatsApp command accepted")
	}
}

// A send command's parameters are checked for shape before anything else:
// one JSON object of at most WHATSAPP_COMMAND_PARAMS_MAX_BYTES, a link and a
// generation, a 20-character proposal id, an attempt from 1, a chat and a
// text. Unknown fields are ignored (a newer whatsapp-service may add some).
func TestParseWhatsAppSendTextParams(t *testing.T) {
	good := `{"linkId":"lnk_1","generation":2,"proposalId":"AbCdEfGhIjKlMnOpQrSt","attempt":1,"chatJid":"15550000002@s.whatsapp.net","text":"see you at 6","later":true}`
	p, err := parseWhatsAppSendTextParams(commandMsg{Args: []string{good}})
	if err != nil || p.LinkID != "lnk_1" || p.Generation != 2 || p.ProposalID != "AbCdEfGhIjKlMnOpQrSt" || p.Attempt != 1 ||
		p.ChatJid != "15550000002@s.whatsapp.net" || p.Text != "see you at 6" {
		t.Fatalf("parse: %+v %v", p, err)
	}
	// The bound is in UTF-8 bytes: 4096 of them pass, one more does not.
	base := `{"linkId":"lnk_1","generation":2,"proposalId":"AbCdEfGhIjKlMnOpQrSt","attempt":1,"chatJid":"1@s.whatsapp.net","text":""}`
	// n more bytes of text, mostly two-byte "é": measured in UTF-16 units it
	// would look half as long.
	fill := func(n int) string {
		return strings.Replace(base, `"text":""`, `"text":"`+strings.Repeat("é", n/2)+strings.Repeat("x", n%2)+`"`, 1)
	}
	atBound := fill(whatsAppCommandParamsMaxBytes - len(base))
	if len(atBound) != whatsAppCommandParamsMaxBytes {
		t.Fatalf("test setup: %d bytes", len(atBound))
	}
	if _, err := parseWhatsAppSendTextParams(commandMsg{Args: []string{atBound}}); err != nil {
		t.Fatalf("parameters at the bound refused: %v", err)
	}
	if _, err := parseWhatsAppSendTextParams(commandMsg{Args: []string{fill(whatsAppCommandParamsMaxBytes - len(base) + 1)}}); err == nil {
		t.Fatal("parameters past the bound accepted")
	}
	for name, bad := range map[string][]string{
		"no argument":       nil,
		"two arguments":     {good, good},
		"not JSON":          {"not json"},
		"bad link id":       {strings.Replace(good, `"lnk_1"`, `"../x"`, 1)},
		"generation 0":      {strings.Replace(good, `"generation":2`, `"generation":0`, 1)},
		"short proposal id": {strings.Replace(good, `"AbCdEfGhIjKlMnOpQrSt"`, `"AbCdEfGhIjKlMnOpQrS"`, 1)},
		"proposal id shape": {strings.Replace(good, `"AbCdEfGhIjKlMnOpQrSt"`, `"AbCdEfGhIjKlMnOpQr-t"`, 1)},
		"attempt 0":         {strings.Replace(good, `"attempt":1`, `"attempt":0`, 1)},
		"attempt missing":   {strings.Replace(good, `"attempt":1,`, ``, 1)},
		"empty chat":        {strings.Replace(good, `"15550000002@s.whatsapp.net"`, `""`, 1)},
		"empty text":        {strings.Replace(good, `"see you at 6"`, `""`, 1)},
		"text not a string": {strings.Replace(good, `"see you at 6"`, `7`, 1)},
	} {
		if _, err := parseWhatsAppSendTextParams(commandMsg{Args: bad}); err == nil {
			t.Errorf("%s: accepted %v", name, bad)
		}
	}
}

func TestParseWhatsAppCommandParams(t *testing.T) {
	ok := commandMsg{Args: []string{`{"linkId":"lnk_1","generation":2,"method":"qr","browserPub":"x"}`}}
	if p, err := parseWhatsAppCommandParams(ok); err != nil || p.LinkID != "lnk_1" || p.Generation != 2 || p.LastAckedSeq != 0 {
		t.Fatalf("parse: %+v %v", p, err)
	}
	// whatsapp-service sends the link's replay watermark with a link start.
	withSeq := commandMsg{Args: []string{`{"linkId":"lnk_1","generation":3,"method":"qr","browserPub":"x","lastAckedSeq":4812}`}}
	if p, err := parseWhatsAppCommandParams(withSeq); err != nil || p.LastAckedSeq != 4812 {
		t.Fatalf("parse lastAckedSeq: %+v %v", p, err)
	}
	for _, bad := range [][]string{nil, {"not json"}, {`{"linkId":"../x","generation":1}`}, {`{"linkId":"lnk","generation":0}`}, {"{}", "{}"}} {
		if _, err := parseWhatsAppCommandParams(commandMsg{Args: bad}); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
}

// Every WhatsApp command comes from terminal-service's front door, which
// publishes under the device scope; a generic command path carries the
// caller's workspace, and its WhatsApp command is refused.
func TestWhatsAppCommandsOnlyFromTheFrontDoor(t *testing.T) {
	for _, c := range []struct {
		workspaceID string
		want        bool
	}{
		{"__device__", true},
		{"ws-1", false},
		{"", false},
		{"__DEVICE__", false},
	} {
		cmd := commandMsg{Command: whatsAppSendTextCommand, WorkspaceID: c.workspaceID}
		if got := isWhatsAppFrontDoorCommand(cmd); got != c.want {
			t.Errorf("workspaceID %q: got %v, want %v", c.workspaceID, got, c.want)
		}
	}
}

// shared-constants WHATSAPP_NAME_RANKS, and the conversation record's name
// fields as whatsapp-service reads them (normalize.util.js).
func TestWhatsAppNameContractPins(t *testing.T) {
	ranks := map[string]int{
		"SAVED_FULL": waNameRankSavedFull, "SAVED_FIRST": waNameRankSavedFirst,
		"HISTORY_INLINE_FULL": waNameRankHistoryInlineFull, "HISTORY_INLINE_FIRST": waNameRankHistoryInlineFirst,
		"BUSINESS": waNameRankBusiness, "PUSH": waNameRankPush, "USERNAME": waNameRankUsername,
		"HISTORY_UNATTRIBUTED": waNameRankHistoryUnattributed,
	}
	want := map[string]int{"SAVED_FULL": 1, "SAVED_FIRST": 2, "HISTORY_INLINE_FULL": 3, "HISTORY_INLINE_FIRST": 4,
		"BUSINESS": 5, "PUSH": 6, "USERNAME": 7, "HISTORY_UNATTRIBUTED": 8}
	for k, v := range want {
		if ranks[k] != v {
			t.Errorf("rank %s = %d, want %d", k, ranks[k], v)
		}
	}
	if whatsAppDisplayNameMaxUnits != 256 {
		t.Error("the name clamp drifted from WHATSAPP_DISPLAY_NAME_MAX_CHARS")
	}
	rec := whatsAppRecord{Kind: waRecordConversation, ChatJid: "1@s.whatsapp.net", ChatType: waChatDirect, Name: "Ana",
		NameRank: 1, SourceUpdatedAt: 5, PriorSourceEmpty: true, NameRefresh: true}
	raw, _ := json.Marshal(rec)
	if string(raw) != `{"kind":"conversation","deviceSeq":0,"chatJid":"1@s.whatsapp.net","chatType":"direct","name":"Ana","nameRank":1,"sourceUpdatedAt":5,"priorSourceEmpty":true,"nameRefresh":true}` {
		t.Errorf("conversation record drifted: %s", raw)
	}
	self := whatsAppSelfRefreshRecord("1@lid")
	raw, _ = json.Marshal(self)
	if string(raw) != `{"kind":"conversation","deviceSeq":0,"chatJid":"1@lid","chatType":"direct","clearName":true,"isSelf":true,"nameRefresh":true}` {
		t.Errorf("self record drifted: %s", raw)
	}
}

// The eligibility vectors of shared-constants tests/whatsapp.test.js
// (isEligibleWhatsAppDisplayName): both sides refuse exactly these.
func TestWhatsAppNameEligibilityVectors(t *testing.T) {
	for _, name := range []string{"Will Chen", "  Ana  ", "O'Brien", "Zoë", "李雷", "Agent 007", "R2-D2", "🙂", "John @ Work", "You"} {
		if _, ok := eligibleWhatsAppName(name); !ok {
			t.Errorf("%q refused", name)
		}
	}
	for _, name := range []string{"", "   ", "\t\n", "-", " - ", "+1\u2219\u2219\u2219\u2219\u2219\u2219\u2219\u221980", "\u2219\u2219\u2219",
		"15551234567", "+1 (555) 123-4567", "123456789012345", "15551234567@s.whatsapp.net", "123456789012345@lid",
		"123456789012345:3@lid", "someone@example.com"} {
		if _, ok := eligibleWhatsAppName(name); ok {
			t.Errorf("%q accepted", name)
		}
	}
	if got, _ := eligibleWhatsAppName("  Ana  "); got != "Ana" {
		t.Errorf("not trimmed: %q", got)
	}
	long := strings.Repeat("a", 300)
	if got, _ := eligibleWhatsAppName(long); len(got) != 256 {
		t.Errorf("not clamped: %d", len(got))
	}
	if got, _ := eligibleWhatsAppName(strings.Repeat("🙂", 200)); len([]rune(got)) != 128 {
		t.Errorf("clamp counts UTF-16 units: %d runes", len([]rune(got)))
	}
}

// shared-constants "Media" (whatsapp.js) and the WHATSAPP_MEDIA_* error
// codes: the command, the sync kind, the op, the fetch decisions, the cloud's
// states, the outcomes, the grant refusal reasons, the limits and the
// message document id. A rename on either side is an agent flag day.
func TestWhatsAppMediaContractPins(t *testing.T) {
	pins := [][2]string{
		{whatsAppMediaFetchCommand, "__whatsapp_media_fetch__"}, // WHATSAPP_COMMAND_TYPES.MEDIA_FETCH
		{waSyncKindMediaGrant, "mediaGrant"},                    // WHATSAPP_SYNC_KINDS.MEDIA_GRANT
		{waOpMedia, "media"},                                    // WHATSAPP_MESSAGE_OPS.MEDIA
		// WHATSAPP_MEDIA_FETCH
		{waMediaFetchAuto, "auto"},
		{waMediaFetchOnDemand, "onDemand"},
		{waMediaFetchTooLarge, "tooLarge"},
		{waMediaFetchUnsupported, "unsupported"},
		// WHATSAPP_MEDIA_STATES
		{waMediaStatePending, "pending"},
		{waMediaStateNotFetched, "notFetched"},
		{waMediaStateTooLarge, "tooLarge"},
		{waMediaStateUnsupported, "unsupported"},
		{waMediaStateStored, "stored"},
		{waMediaStateUnavailable, "unavailable"},
		{waMediaStateFailed, "failed"},
		// WHATSAPP_MEDIA_OUTCOMES
		{waMediaOutcomeStored, "stored"},
		{waMediaOutcomeTooLarge, "tooLarge"},
		{waMediaOutcomeUnsupported, "unsupported"},
		{waMediaOutcomeUnavailable, "unavailable"},
		{waMediaOutcomeFailed, "failed"},
		// WHATSAPP_MEDIA_GRANT_REFUSAL_REASONS
		{waMediaRefusalUnsupportedType, "unsupportedType"},
		{waMediaRefusalTooLarge, "tooLarge"},
		{waMediaRefusalRevoked, "revoked"},
		{waMediaRefusalStaleAttempt, "staleAttempt"},
		{waMediaRefusalNotMedia, "notMedia"},
		// WHATSAPP_ERROR_CODES
		{waErrMediaMessageUnknown, "WHATSAPP_MEDIA_MESSAGE_UNKNOWN"},
		{waErrMediaNotEligible, "WHATSAPP_MEDIA_NOT_ELIGIBLE"},
		{waErrMediaDisabled, "WHATSAPP_MEDIA_DISABLED"},
		{waErrMediaDownloadFailed, "WHATSAPP_MEDIA_DOWNLOAD_FAILED"},
		{waErrMediaUploadFailed, "WHATSAPP_MEDIA_UPLOAD_FAILED"},
		{waErrMediaIntegrityFailed, "WHATSAPP_MEDIA_INTEGRITY_FAILED"},
		{waErrMediaGone, "WHATSAPP_MEDIA_GONE"},
		{whatsAppMediaIDPattern.String(), "^[A-Za-z0-9_-]{1,256}$"}, // MEDIA_ID_SEGMENT
	}
	for _, p := range pins {
		if got, want := p[0], p[1]; got != want {
			t.Errorf("pinned value drifted: %q != %q", got, want)
		}
	}
	// WHATSAPP_MEDIA_LIMITS
	if waMediaImageMaxBytes != 16*1024*1024 || waMediaVideoMaxBytes != 64*1024*1024 || waMediaHistoryAutoDays != 30 ||
		waMediaDailyBytesPerLink != 2*1024*1024*1024 || waMediaConcurrentDownloads != 2 || waMediaMaxAttempt != 10000 {
		t.Error("media limits drifted from WHATSAPP_MEDIA_LIMITS")
	}
	// WHATSAPP_MEDIA_CONTENT_TYPES
	if got := strings.Join(whatsAppMediaContentTypes[waTypeImage], ","); got != "image/jpeg,image/png,image/webp,image/gif" {
		t.Errorf("image content types drifted: %s", got)
	}
	if got := strings.Join(whatsAppMediaContentTypes[waTypeVideo], ","); got != "video/mp4,video/3gpp,video/quicktime" {
		t.Errorf("video content types drifted: %s", got)
	}
	// normalizeWhatsAppMediaContentType mirrors shared-constants.
	for in, want := range map[string]string{"Video/MP4; codecs=avc1": "video/mp4", " image/JPEG ": "image/jpeg", "jpeg": "", "": "", "a/b/c": ""} {
		if got := normalizeWhatsAppMediaContentType(in); got != want {
			t.Errorf("normalize(%q) = %q, want %q", in, got, want)
		}
	}
	// messageId(linkId, chatJid, senderJid, waMessageId): the vector of
	// shared-constants and whatsapp-service.
	if got := whatsAppMessageDocID("link-1", "15551234567@s.whatsapp.net", "15557654321@s.whatsapp.net", "3EB0C767D26A1B2E3F4A"); got != "r9ZApASFcfjTjZyjZE3_aNpxFcXOVzj07xpCPOGAX58" {
		t.Errorf("message document id drifted: %s", got)
	}
	// The op:"media" record as whatsapp-service reads it.
	rec := whatsAppRecord{Kind: waRecordMessage, Op: waOpMedia, DeviceSeq: 7, ChatJid: "1@s.whatsapp.net", SenderJid: "2@s.whatsapp.net",
		WaMessageID: "3EB0", WaTimestamp: 5, Attempt: 2, Outcome: waMediaOutcomeStored, Bytes: 1234,
		MediaDescriptor: &whatsAppMediaDescriptor{MediaKey: []byte("secret")}}
	raw, _ := json.Marshal(rec)
	if string(raw) != `{"kind":"message","op":"media","deviceSeq":7,"chatJid":"1@s.whatsapp.net","senderJid":"2@s.whatsapp.net","waMessageId":"3EB0","waTimestamp":5,"attempt":2,"outcome":"stored","bytes":1234}` {
		t.Errorf("op:media record drifted: %s", raw)
	}
	rec.Outcome, rec.Bytes, rec.ErrorCode = waMediaOutcomeFailed, 0, waErrMediaDownloadFailed
	raw, _ = json.Marshal(rec)
	if !strings.HasSuffix(string(raw), `"attempt":2,"outcome":"failed","errorCode":"WHATSAPP_MEDIA_DOWNLOAD_FAILED"}`) {
		t.Errorf("op:media failure drifted: %s", raw)
	}
	// The mediaGrant body.
	raw, _ = json.Marshal(whatsAppMediaGrantRequest{V: 1, LinkID: "lnk_1", Generation: 3, Kind: waSyncKindMediaGrant, ChatJid: "c", SenderJid: "s",
		WaMessageID: "w", Attempt: 1, Mimetype: "image/jpeg", Bytes: 10})
	if string(raw) != `{"v":1,"linkId":"lnk_1","generation":3,"kind":"mediaGrant","chatJid":"c","senderJid":"s","waMessageId":"w","attempt":1,"mimetype":"image/jpeg","bytes":10}` {
		t.Errorf("mediaGrant body drifted: %s", raw)
	}
	// The op:new media metadata (WHATSAPP_MEDIA_FIELDS minus the device-only ones).
	raw, _ = json.Marshal(whatsAppMedia{Mimetype: "image/jpeg", Size: 1, Width: 2, Height: 3, Fetch: waMediaFetchAuto})
	if string(raw) != `{"mimetype":"image/jpeg","size":1,"width":2,"height":3,"fetch":"auto"}` {
		t.Errorf("media metadata drifted: %s", raw)
	}
}

// A fetch command: one bounded JSON object, a link and a generation, a
// document id of MEDIA_ID_SEGMENT's shape and an attempt from 1 to
// MAX_ATTEMPT.
func TestParseWhatsAppMediaFetchParams(t *testing.T) {
	good := `{"linkId":"lnk_1","generation":2,"msgId":"r9ZApASFcfjTjZyjZE3_aNpxFcXOVzj07xpCPOGAX58","attempt":3,"later":1}`
	p, err := parseWhatsAppMediaFetchParams(commandMsg{Args: []string{good}})
	if err != nil || p.LinkID != "lnk_1" || p.Generation != 2 || p.MsgID != "r9ZApASFcfjTjZyjZE3_aNpxFcXOVzj07xpCPOGAX58" || p.Attempt != 3 {
		t.Fatalf("parse: %+v %v", p, err)
	}
	for name, bad := range map[string][]string{
		"no argument":  nil,
		"not JSON":     {"nope"},
		"too large":    {strings.Replace(good, `"later":1`, `"later":"`+strings.Repeat("x", whatsAppCommandParamsMaxBytes)+`"`, 1)},
		"bad link":     {strings.Replace(good, `"lnk_1"`, `"../x"`, 1)},
		"generation 0": {strings.Replace(good, `"generation":2`, `"generation":0`, 1)},
		"msgId shape":  {strings.Replace(good, `"r9ZApASFcfjTjZyjZE3_aNpxFcXOVzj07xpCPOGAX58"`, `"a/b"`, 1)},
		"msgId empty":  {strings.Replace(good, `"r9ZApASFcfjTjZyjZE3_aNpxFcXOVzj07xpCPOGAX58"`, `""`, 1)},
		"attempt 0":    {strings.Replace(good, `"attempt":3`, `"attempt":0`, 1)},
		"attempt high": {strings.Replace(good, `"attempt":3`, `"attempt":10001`, 1)},
	} {
		if _, err := parseWhatsAppMediaFetchParams(commandMsg{Args: bad}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
