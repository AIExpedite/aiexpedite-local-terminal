// whatsapp_client.go — the whatsmeow adapter behind the whatsAppClient seam.
//
// The supervisor talks to whatsAppClient only, so its state machine is tested
// against a fake that emits real whatsmeow event structs
// (whatsapp_supervisor_test.go). This file is the one place that constructs a
// whatsmeow.Client: the session store is whatsmeow's own sqlstore on the
// agent's cgo-free modernc.org/sqlite driver (registered as "sqlite"; the
// dialect whatsmeow expects is "sqlite3"), in the owner-only link directory.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// whatsAppClient is what the supervisor needs from a WhatsApp client.
type whatsAppClient interface {
	AddEventHandler(func(any))
	Connect() error
	Disconnect()
	Logout(ctx context.Context) error
	IsConnected() bool
	// HasSession reports a paired device identity in the store.
	HasSession() bool
	OwnJID() types.JID
	// AlternateJID is the other address the session store maps a person to:
	// the phone-number JID for a LID, the LID for a phone-number JID, or the
	// empty JID when none is known.
	AlternateJID(j types.JID) types.JID
	// OwnLID is the linked account's LID (non-AD), the empty JID until
	// WhatsApp has told this companion.
	OwnLID() types.JID
	// Contact and AllContacts read whatsmeow's contact store: saved contact
	// names from app-state sync, push names and verified business names.
	// Bounded by whatsAppLIDLookupTimeout. Read for names only
	// (whatsapp_names.go); RedactedPhone is never used.
	Contact(ctx context.Context, jid types.JID) (types.ContactInfo, error)
	AllContacts(ctx context.Context) (map[types.JID]types.ContactInfo, error)
	GetQRChannel(ctx context.Context) (<-chan whatsmeow.QRChannelItem, error)
	PairPhone(ctx context.Context, phone string) (string, error)
	ParseWebMessage(chat types.JID, msg *waWeb.WebMessageInfo) (*events.Message, error)
	// IsLoggedIn reports that WhatsApp authenticated the connection. A
	// connected socket alone does not carry a send.
	IsLoggedIn() bool
	// GenerateMessageID picks the id of a message before it is sent, so the
	// send ledger records the id first (whatsapp_send.go).
	GenerateMessageID() types.MessageID
	// SendText sends one plain text to `to` under id and returns WhatsApp's
	// timestamp for it. classifyWhatsAppSendError reads its errors.
	SendText(ctx context.Context, to types.JID, text string, id types.MessageID) (time.Time, error)
	// Close releases the session database. The client must be disconnected.
	Close() error
}

// whatsAppLIDLookupTimeout bounds one LID ↔ phone-number lookup in the local
// session store.
const whatsAppLIDLookupTimeout = 2 * time.Second

// newWhatsAppClient opens (creating) dir/session.db. A var so tests install a
// fake.
var newWhatsAppClient = openWhatsmeowClient

var whatsAppDevicePropsOnce sync.Once

// configureWhatsAppDeviceProps names the companion "AI Expedite" in the phone's
// Linked devices list, so the person can recognise — and remove — it.
func configureWhatsAppDeviceProps() {
	whatsAppDevicePropsOnce.Do(func() {
		store.SetOSInfo("AI Expedite", [3]uint32{1, 0, 0})
	})
}

type whatsmeowClient struct {
	cli *whatsmeow.Client
	db  *sql.DB
}

func openWhatsmeowClient(dir string) (whatsAppClient, error) {
	configureWhatsAppDeviceProps()
	path := filepath.Join(dir, whatsAppSessionDBName)
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	log := newWhatsAppLogger("store")
	container := sqlstore.NewWithDB(db, "sqlite3", log)
	ctx := context.Background()
	if err := container.Upgrade(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("whatsapp session store: %w", err)
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("whatsapp session store: %w", err)
	}
	cli := whatsmeow.NewClient(device, newWhatsAppLogger("client"))
	cli.EnableAutoReconnect = true
	// Media downloads read whole bodies into memory (io.ReadAll): the bound
	// DownloadMedia puts on the context caps them (whatsAppBoundedMediaTransport).
	cli.SetMediaHTTPClient(&http.Client{Transport: whatsAppBoundedMediaTransport{base: http.DefaultTransport.(*http.Transport).Clone()}})
	return &whatsmeowClient{cli: cli, db: db}, nil
}

func (c *whatsmeowClient) AddEventHandler(h func(any)) {
	c.cli.AddEventHandler(func(evt any) { h(evt) })
}
func (c *whatsmeowClient) Connect() error { return c.cli.Connect() }
func (c *whatsmeowClient) Disconnect()    { c.cli.Disconnect() }
func (c *whatsmeowClient) Logout(ctx context.Context) error {
	return c.cli.Logout(ctx)
}
func (c *whatsmeowClient) IsConnected() bool { return c.cli.IsConnected() }
func (c *whatsmeowClient) HasSession() bool  { return c.cli.Store != nil && c.cli.Store.ID != nil }
func (c *whatsmeowClient) OwnJID() types.JID {
	if c.cli.Store == nil || c.cli.Store.ID == nil {
		return types.EmptyJID
	}
	return c.cli.Store.ID.ToNonAD()
}
func (c *whatsmeowClient) AlternateJID(j types.JID) types.JID {
	if c.cli.Store == nil || c.cli.Store.LIDs == nil {
		return types.EmptyJID
	}
	ctx, cancel := context.WithTimeout(context.Background(), whatsAppLIDLookupTimeout)
	defer cancel()
	var alt types.JID
	var err error
	switch j = j.ToNonAD(); j.Server {
	case types.HiddenUserServer:
		alt, err = c.cli.Store.LIDs.GetPNForLID(ctx, j)
	case types.DefaultUserServer:
		alt, err = c.cli.Store.LIDs.GetLIDForPN(ctx, j)
	default:
		return types.EmptyJID
	}
	if err != nil {
		return types.EmptyJID
	}
	return alt
}
func (c *whatsmeowClient) OwnLID() types.JID {
	if c.cli.Store == nil || c.cli.Store.ID == nil {
		return types.EmptyJID
	}
	return c.cli.Store.GetLID().ToNonAD()
}

var errWhatsAppNoContactStore = errors.New("whatsapp contact store unavailable")

func (c *whatsmeowClient) Contact(ctx context.Context, jid types.JID) (types.ContactInfo, error) {
	if c.cli.Store == nil || c.cli.Store.Contacts == nil {
		return types.ContactInfo{}, errWhatsAppNoContactStore
	}
	ctx, cancel := context.WithTimeout(ctx, whatsAppLIDLookupTimeout)
	defer cancel()
	return c.cli.Store.Contacts.GetContact(ctx, jid.ToNonAD())
}

func (c *whatsmeowClient) AllContacts(ctx context.Context) (map[types.JID]types.ContactInfo, error) {
	if c.cli.Store == nil || c.cli.Store.Contacts == nil {
		return nil, errWhatsAppNoContactStore
	}
	ctx, cancel := context.WithTimeout(ctx, whatsAppLIDLookupTimeout)
	defer cancel()
	return c.cli.Store.Contacts.GetAllContacts(ctx)
}

func (c *whatsmeowClient) GetQRChannel(ctx context.Context) (<-chan whatsmeow.QRChannelItem, error) {
	return c.cli.GetQRChannel(ctx)
}

// PairPhone asks WhatsApp for an 8-character code the person types on the
// phone. The display name must be "Browser (OS)".
func (c *whatsmeowClient) PairPhone(ctx context.Context, phone string) (string, error) {
	return c.cli.PairPhone(ctx, phone, true, whatsmeow.PairClientChrome, "Chrome ("+whatsAppOSDisplayName()+")")
}
func (c *whatsmeowClient) ParseWebMessage(chat types.JID, msg *waWeb.WebMessageInfo) (*events.Message, error) {
	return c.cli.ParseWebMessage(chat, msg)
}
func (c *whatsmeowClient) IsLoggedIn() bool                   { return c.cli.IsLoggedIn() }
func (c *whatsmeowClient) GenerateMessageID() types.MessageID { return c.cli.GenerateMessageID() }

// SendText sends the text as a plain `conversation` message under the id the
// ledger already recorded: whatsmeow sends under SendRequestExtra.ID rather
// than an id of its own, and waits for WhatsApp's acknowledgement (bounded by
// ctx).
func (c *whatsmeowClient) SendText(ctx context.Context, to types.JID, text string, id types.MessageID) (time.Time, error) {
	resp, err := c.cli.SendMessage(ctx, to, &waE2E.Message{Conversation: &text}, whatsmeow.SendRequestExtra{ID: id})
	if err != nil {
		return time.Time{}, err
	}
	return resp.Timestamp, nil
}
func (c *whatsmeowClient) Close() error { return c.db.Close() }

// whatsmeowClient is the media worker's WhatsApp (whatsapp_media.go).
var _ whatsAppMediaClient = (*whatsmeowClient)(nil)

// DownloadMedia downloads and decrypts one photo or video into memory with
// whatsmeow's Download, from the descriptor's fields.
func (c *whatsmeowClient) DownloadMedia(ctx context.Context, d *whatsAppMediaDescriptor) ([]byte, error) {
	ctx = context.WithValue(ctx, whatsAppMediaDownloadLimitKey{}, whatsAppMediaDownloadLimit(d))
	switch d.Type {
	case waTypeImage:
		return c.cli.Download(ctx, &waE2E.ImageMessage{
			DirectPath: proto.String(d.DirectPath), MediaKey: d.MediaKey, FileEncSHA256: d.FileEncSHA256,
			FileSHA256: d.FileSHA256, FileLength: proto.Uint64(d.FileLength), Mimetype: proto.String(d.Mimetype),
		})
	case waTypeVideo:
		return c.cli.Download(ctx, &waE2E.VideoMessage{
			DirectPath: proto.String(d.DirectPath), MediaKey: d.MediaKey, FileEncSHA256: d.FileEncSHA256,
			FileSHA256: d.FileSHA256, FileLength: proto.Uint64(d.FileLength), Mimetype: proto.String(d.Mimetype),
		})
	}
	return nil, whatsmeow.ErrUnknownMediaType
}

// errWhatsAppMediaDownloadTooLarge: the CDN answered with more bytes than the
// descriptor's length (capped by its type's) allows.
var errWhatsAppMediaDownloadTooLarge = errors.New("whatsapp media download exceeds its bound")

type whatsAppMediaDownloadLimitKey struct{}

// whatsAppMediaDownloadLimit bounds the encrypted body of one download: the
// declared length (never above the type's cap, whatsAppMediaBoundBytes), plus
// AES-CBC padding and the 10-byte MAC. A sender's message cannot make the
// agent buffer more.
func whatsAppMediaDownloadLimit(d *whatsAppMediaDescriptor) int64 {
	return whatsAppMediaBoundBytes(d) + 32
}

// whatsAppBoundedMediaTransport is whatsmeow's media HTTP transport with the
// limit DownloadMedia puts on the request context enforced: a larger
// Content-Length is refused before any read, and a body read past the limit
// fails. Both fail on the body's first read, never in RoundTrip: net/http
// would wrap a RoundTrip error in a *url.Error, a net.Error whatsmeow retries
// five times with backoff. Requests without a limit (none today) pass through.
type whatsAppBoundedMediaTransport struct{ base http.RoundTripper }

func (t whatsAppBoundedMediaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	limit, ok := req.Context().Value(whatsAppMediaDownloadLimitKey{}).(int64)
	if !ok || limit <= 0 {
		return resp, nil
	}
	left := limit
	if resp.ContentLength > limit {
		left = -1 // refused before any byte is read
	}
	resp.Body = &whatsAppLimitedBody{rc: resp.Body, left: left}
	return resp, nil
}

type whatsAppLimitedBody struct {
	rc   io.ReadCloser
	left int64
}

func (b *whatsAppLimitedBody) Read(p []byte) (int, error) {
	if b.left < 0 {
		return 0, errWhatsAppMediaDownloadTooLarge
	}
	if int64(len(p)) > b.left+1 {
		p = p[:b.left+1]
	}
	n, err := b.rc.Read(p)
	b.left -= int64(n)
	if b.left < 0 {
		return 0, errWhatsAppMediaDownloadTooLarge
	}
	return n, err
}

func (b *whatsAppLimitedBody) Close() error { return b.rc.Close() }

// RequestMediaReupload sends a media retry receipt for the message as
// WhatsApp keys it (its raw chat and sender).
func (c *whatsmeowClient) RequestMediaReupload(ctx context.Context, d *whatsAppMediaDescriptor) error {
	chat, err := types.ParseJID(d.RawChat)
	if err != nil {
		return err
	}
	sender, err := types.ParseJID(d.RawSender)
	if err != nil {
		return err
	}
	info := &types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsFromMe: d.FromMe, IsGroup: chat.Server == types.GroupServer},
		ID:            types.MessageID(d.WaMessageID),
	}
	return c.cli.SendMediaRetryReceipt(ctx, info, d.MediaKey)
}

// DecryptMediaRetry reads the phone's answer: the new direct path, or an
// error when it could not re-upload.
func (c *whatsmeowClient) DecryptMediaRetry(evt *events.MediaRetry, mediaKey []byte) (string, error) {
	notif, err := whatsmeow.DecryptMediaRetryNotification(evt, mediaKey)
	if err != nil {
		return "", err
	}
	if notif.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS || notif.GetDirectPath() == "" {
		return "", errors.New("the phone could not re-upload the media")
	}
	return notif.GetDirectPath(), nil
}

// classifyWhatsAppSendError sorts SendText's error into the outcome reported
// for it (whatsapp_send.go): nil is sent; a definite refusal is failed, with
// the code saying why; anything else is unknown.
//
// Only an answer WhatsApp gave is definite, because whatsmeow writes the
// message node part-way through SendMessage, and a timeout or a dropped
// connection on either side of that write reads the same. These are:
//   - ErrServerReturnedError: WhatsApp answered the message itself with an
//     error code, so it was refused. WHATSAPP_SEND_REFUSED.
//   - An info query's coded answer (*IQError, ErrNotInGroup, ErrGroupNotFound):
//     whatsmeow queries only BEFORE it sends (the group's members, the
//     recipient's LID and devices, prekeys), so nothing went out. Not a
//     member, no such group, gone (403 / 404 / 410) is
//     WHATSAPP_SEND_RECIPIENT_UNAVAILABLE; any other code is
//     WHATSAPP_SEND_REFUSED.
//   - ErrRecipientADJID, ErrUnknownServer: an address whatsmeow refuses
//     before sending anything. WHATSAPP_SEND_RECIPIENT_UNAVAILABLE.
//   - ErrNotLoggedIn: refused before anything else, with no paired identity.
//     WHATSAPP_SEND_NOT_CONNECTED.
//
// Everything else is unknown, and is never sent again: a context deadline,
// ErrMessageTimedOut, a disconnect (whatsmeow retries the frame once after a
// reconnect, so even ErrNotConnected can follow a write that reached
// WhatsApp), a socket error, and any local failure this list does not name.
func classifyWhatsAppSendError(err error) (outcome, code string) {
	var iq *whatsmeow.IQError
	switch {
	case err == nil:
		return waSendOutcomeSent, ""
	case errors.Is(err, whatsmeow.ErrServerReturnedError):
		return waSendOutcomeFailed, waErrSendRefused
	case errors.Is(err, whatsmeow.ErrNotInGroup), errors.Is(err, whatsmeow.ErrGroupNotFound),
		errors.Is(err, whatsmeow.ErrRecipientADJID), errors.Is(err, whatsmeow.ErrUnknownServer):
		return waSendOutcomeFailed, waErrSendRecipientUnavailable
	case errors.Is(err, whatsmeow.ErrNotLoggedIn):
		return waSendOutcomeFailed, waErrSendNotConnected
	case errors.As(err, &iq) && iq.Code != 0:
		switch iq.Code {
		case 403, 404, 410:
			return waSendOutcomeFailed, waErrSendRecipientUnavailable
		}
		return waSendOutcomeFailed, waErrSendRefused
	}
	return waSendOutcomeUnknown, ""
}

func whatsAppOSDisplayName() string {
	switch runtime.GOOS {
	case "windows":
		return "Windows"
	case "darwin":
		return "Mac OS"
	default:
		return "Linux"
	}
}

// whatsAppClientVersion is the whatsmeow module version compiled in
// (diagnostics.clientVersion), so a protocol break is attributable.
func whatsAppClientVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range info.Deps {
			if dep.Path == "go.mau.fi/whatsmeow" {
				return dep.Version
			}
		}
	}
	return "unknown"
}

/* --------------------------------------------------------------------------
   Logging — linkId and event kinds only
   -------------------------------------------------------------------------- */

// whatsAppJIDPattern masks WhatsApp addresses (phone numbers, LIDs, groups,
// a business's hosted devices) in any whatsmeow line that quotes one,
// including legacy group JIDs ("creator-timestamp@g.us").
var whatsAppJIDPattern = regexp.MustCompile(`\+?[0-9]{5,}(?:-[0-9]+)?(?:[.:][0-9]+)*@(?:s\.whatsapp\.net|lid|g\.us|c\.us|broadcast|newsletter|hosted\.lid|hosted)`)

// whatsAppSignalAddressPattern masks a device's Signal protocol address, the
// number with no server ("15551234567:3", a LID's "123456789012345_1:3"),
// which whatsmeow and libsignal quote when a message cannot be encrypted or
// decrypted for that device.
var whatsAppSignalAddressPattern = regexp.MustCompile(`\b[0-9]{5,}(?:_[0-9]+)?:[0-9]+\b`)

// whatsAppPairCodePattern is the 8-character phone pairing code ("ABCD-EFGH").
var whatsAppPairCodePattern = regexp.MustCompile(`\b[A-Z0-9]{4}-[A-Z0-9]{4}\b`)

// whatsAppURLPathPattern is a URL's path and query: a media CDN URL (a
// direct path with its oh= / oe= signature, the file hash) or a signed upload
// URL that whatsmeow or a net/http error quotes. The host is kept.
var whatsAppURLPathPattern = regexp.MustCompile(`(https?://[^/\s"']+)[/?][^\s"']*`)

// redactWhatsAppLog is redactAgentSecrets (which masks QR refs) plus pair codes,
// WhatsApp addresses and URL paths.
func redactWhatsAppLog(s string) string {
	out := whatsAppURLPathPattern.ReplaceAllString(s, "$1/[path]")
	out = redactAgentSecrets(out)
	out = whatsAppPairCodePattern.ReplaceAllString(out, "[pair-code]")
	out = whatsAppJIDPattern.ReplaceAllString(out, "[jid]")
	return whatsAppSignalAddressPattern.ReplaceAllString(out, "[jid]")
}

// whatsAppLogSink receives every WhatsApp log line after redaction. A var so
// tests capture the lines without swapping the process-wide os.Stdout.
var whatsAppLogSink = func(line string) { fmt.Println(line) }

func logWhatsApp(linkID, event string) {
	whatsAppLogSink(redactWhatsAppLog(fmt.Sprintf("%s[whatsapp] link=%s %s%s", colorCyan, linkID, event, colorReset)))
}

// whatsAppLogger wraps whatsmeow's logger at INFO-and-above (debug lines carry
// protocol frames) and redacts every line.
type whatsAppLogger struct{ module string }

func newWhatsAppLogger(module string) waLog.Logger { return whatsAppLogger{module: module} }

func (l whatsAppLogger) emit(level, msg string, args ...any) {
	whatsAppLogSink(redactWhatsAppLog(fmt.Sprintf("[whatsapp/%s] %s %s", l.module, level, fmt.Sprintf(msg, args...))))
}
func (l whatsAppLogger) Warnf(msg string, args ...any)  { l.emit("WARN", msg, args...) }
func (l whatsAppLogger) Errorf(msg string, args ...any) { l.emit("ERROR", msg, args...) }
func (l whatsAppLogger) Infof(msg string, args ...any)  { l.emit("INFO", msg, args...) }
func (l whatsAppLogger) Debugf(string, ...any)          {}
func (l whatsAppLogger) Sub(module string) waLog.Logger {
	return whatsAppLogger{module: l.module + "/" + module}
}
