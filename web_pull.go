package main

// Web pull: this computer reads content from the web.
//
// Apart from terminal commands, the platform does not write content onto a
// person's computer. When a coding agent here needs something large (a work
// list, an index, a requirements or design document), the cloud stores it as a
// short-lived GRANT naming this computer, and the brief tells the agent to run
//
//	aiexpedite pull <grantId> <name>
//
// which prints the object to standard output. This file is that subcommand.
// It signs a GET to terminal-service with this computer's own device secret,
// the one every device route already checks. There is no key and no bearer
// URL: the grant id in a brief opens nothing from any other computer.
//
// The signature covers what is being read (buildWebPullSignedBody), so a
// signature made for one object opens only that object. Both sides are pinned
// to testdata/web_pull_signature_vectors.json (shared with terminal-service).
//
// `pull` prints TEXT only. An object that is not text is refused, and there is
// no option to write one to a file: a shell that redirects standard output can
// change bytes (Windows PowerShell 5.1 turns 256 of them into 522), and this
// command writes nothing onto the computer. A file a person sent to a session
// is read by the running app instead (session_attachments.go), through the
// same one fetch: fetchWebPullObject.
//
// Nothing is written to disk by `pull` and nothing read is logged.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// webPullArg is the os.Args[1] subcommand that routes into the pull.
const webPullArg = "pull"

// webPullProtocol is reported as capabilities.webPull.protocol
// (shared-constants WEB_PULL_MIN_AGENT_PROTOCOL).
const webPullProtocol = 1

const (
	webPullHTTPTimeout = 90 * time.Second
	// webPullMaxBytes is the largest object a grant may hold (shared-constants
	// WEB_PULL_MAX_OBJECT_BYTES); one more byte than that is a refusal.
	webPullMaxBytes        = 32 * 1024 * 1024
	webPullSignedBodyStart = "web-pull:"
	webPullHashHeader      = "X-Web-Pull-Sha256"
)

// Exit codes of `pull`, so a brief (and a person) can tell the cases apart.
const (
	webPullExitOK           = 0
	webPullExitUsage        = 2
	webPullExitUnregistered = 3
	webPullExitNotFound     = 4
	webPullExitSignature    = 5
	webPullExitUnavailable  = 6
	webPullExitIntegrity    = 7
	// The object arrived intact and is not text: nothing of it is printed.
	webPullExitNotText = 8
)

var (
	webPullGrantIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
	webPullNamePattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// isWebPullGrantID mirrors shared-constants isWebPullGrantId.
func isWebPullGrantID(grantID string) bool {
	return webPullGrantIDPattern.MatchString(grantID)
}

// isWebPullObjectName mirrors shared-constants isWebPullObjectName: a short
// file-like name that can never leave its grant's folder.
func isWebPullObjectName(name string) bool {
	return webPullNamePattern.MatchString(name) && !strings.Contains(name, "..")
}

// buildWebPullSignedBody is what a pull's signature covers in place of a body
// (terminal-service webPullSignature.util.js).
func buildWebPullSignedBody(grantID, name string) []byte {
	return []byte(webPullSignedBodyStart + grantID + ":" + name)
}

// webPullDeps are the pull's seams, replaced in tests.
type webPullDeps struct {
	credentials func() (agentID, secret string, err error)
	baseURL     func() string
	client      *http.Client
	now         func() time.Time
}

// webPullCredentialsFromConfig reads only the two fields a pull needs, straight
// from the config file. It deliberately does not go through LoadConfig, which
// migrates and may rewrite the file: a pull runs beside the live app and must
// never write its config.
func webPullCredentialsFromConfig() (string, string, error) {
	raw, err := os.ReadFile(ConfigPath())
	if err != nil {
		return "", "", err
	}
	var cfg struct {
		AgentID       string `json:"agent_id"`
		CommandSecret string `json:"command_secret"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return "", "", err
	}
	return cfg.AgentID, cfg.CommandSecret, nil
}

// webPullBaseURL resolves the terminal-service endpoint by the same rule as
// getRegistrationURL (an override only when https, or http to loopback), but
// silently: that function prints its warning to stdout, and a pull's stdout
// carries the object and nothing else.
func webPullBaseURL() string {
	if override := os.Getenv("TERMINAL_SERVICE_URL"); override != "" && isAllowedRegistrationURL(override) {
		return override
	}
	return EnvAPIEndpoint
}

func defaultWebPullDeps() webPullDeps {
	return webPullDeps{
		credentials: webPullCredentialsFromConfig,
		baseURL:     webPullBaseURL,
		client:      &http.Client{Timeout: webPullHTTPTimeout},
		now:         time.Now,
	}
}

/* --------------------------------------------------------------------------
   The one fetch
   -------------------------------------------------------------------------- */

// webPullExpectation is what the reader already knows of an object.
type webPullExpectation struct {
	// maxBytes is the most the object may hold: one byte more is a failure.
	maxBytes int64
	// bytes, unless negative, is the object's exact size.
	bytes int64
	// sha256, unless empty, is the object's hash as the reader was told it
	// beforehand. The server's own header is checked in any case.
	sha256 string
}

// webPullObject is what arrived, once every check passed.
type webPullObject struct {
	bytes  int64
	sha256 string
	// contentType is the media type alone, lower case, or "".
	contentType string
}

// webPullFailure is why a fetch gave no object.
type webPullFailure int

const (
	// This computer has no agent id, no device secret or no endpoint.
	webPullFailureUnregistered webPullFailure = iota + 1
	// The request could not be built.
	webPullFailureRequest
	// No answer came: the network, or the wait ran out.
	webPullFailureUnreachable
	// 404: the grant has ended, was read out, or is not for this computer.
	webPullFailureNotFound
	// 401: the signature was not accepted.
	webPullFailureSignature
	// Any other answer that is not 200.
	webPullFailureStatus
	// The object stopped arriving part-way.
	webPullFailureInterrupted
	// The object is larger than the reader allows.
	webPullFailureTooLarge
	// The bytes are not the ones the server, or the reader, named.
	webPullFailureIntegrity
	// The writer did not take the bytes.
	webPullFailureWrite
)

// webPullError is a failed fetch. It carries nothing of the object, of the
// address or of the signature.
type webPullError struct {
	kind webPullFailure
	// status is the HTTP status of an answer that is not 200.
	status int
	// code is the `code` of that answer's JSON body, when it has one.
	code string
}

// webPullRefusalMaxBytes is what is read of an answer that is not the object.
const webPullRefusalMaxBytes = 4096

// webPullSink hands the bytes on and remembers whether the writer took them,
// so a writer's failure is told apart from a download that stopped.
type webPullSink struct {
	dst    io.Writer
	failed bool
}

func (s *webPullSink) Write(p []byte) (int, error) {
	n, err := s.dst.Write(p)
	if err != nil {
		s.failed = true
	}
	return n, err
}

// fetchWebPullObject reads one object of a grant and checks it: the ONE way
// this computer reads from a grant, for `pull`, for a preview and for an
// original alike.
//
// The bytes go to dst as they arrive, through a hasher. They are the object
// only when this returns no failure: the size is within what the reader
// allows, the hash is the one in the server's X-Web-Pull-Sha256 header, and
// both are what the reader expected where it said so. Until then dst holds
// bytes nobody may use, so a caller writes them where nothing reads them yet
// (a buffer, a temporary file).
//
// The request is signed with the device secret for this one object and goes to
// the address it was signed for: a redirect is never followed.
func fetchWebPullObject(ctx context.Context, deps webPullDeps, grantID, name string, dst io.Writer, expect webPullExpectation) (webPullObject, *webPullError) {
	agentID, secret, err := deps.credentials()
	base := strings.TrimRight(deps.baseURL(), "/")
	if err != nil || agentID == "" || secret == "" || base == "" {
		return webPullObject{}, &webPullError{kind: webPullFailureUnregistered}
	}

	target := fmt.Sprintf("%s/device/%s/pull/%s/%s",
		base, url.PathEscape(agentID), grantID, name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return webPullObject{}, &webPullError{kind: webPullFailureRequest}
	}
	ts := deps.now().UnixMilli()
	req.Header.Set(whatsAppSyncHeaderTS, strconv.FormatInt(ts, 10))
	req.Header.Set(whatsAppSyncHeaderSig, generateHMAC(
		buildDeviceBodySignedMessage(agentID, ts, buildWebPullSignedBody(grantID, name)), secret))

	// A grant's object is read at this URL and nowhere else: a redirect is
	// never followed, so the signature is never replayed to another host.
	client := *deps.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := client.Do(req)
	if err != nil {
		return webPullObject{}, &webPullError{kind: webPullFailureUnreachable}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		failure := &webPullError{kind: webPullFailureStatus, status: resp.StatusCode, code: readWebPullRefusalCode(resp.Body)}
		switch resp.StatusCode {
		case http.StatusNotFound:
			failure.kind = webPullFailureNotFound
		case http.StatusUnauthorized:
			failure.kind = webPullFailureSignature
		}
		return webPullObject{}, failure
	}

	// No more goes to dst than the object may hold. Where its size is known,
	// a byte more is not the object at all.
	limit, tooMany := expect.maxBytes, webPullFailureTooLarge
	if expect.bytes >= 0 && expect.bytes <= limit {
		limit, tooMany = expect.bytes, webPullFailureIntegrity
	}
	if resp.ContentLength > limit {
		return webPullObject{}, &webPullError{kind: tooMany}
	}
	hasher := sha256.New()
	sink := &webPullSink{dst: dst}
	received, err := io.Copy(io.MultiWriter(hasher, sink), io.LimitReader(resp.Body, limit))
	switch {
	case sink.failed:
		return webPullObject{}, &webPullError{kind: webPullFailureWrite}
	case err != nil:
		return webPullObject{}, &webPullError{kind: webPullFailureInterrupted}
	case expect.bytes >= 0 && received != expect.bytes:
		return webPullObject{}, &webPullError{kind: webPullFailureIntegrity}
	}
	if received == limit {
		// One byte more is what shows there was more. It goes nowhere.
		var more [1]byte
		if n, _ := io.ReadFull(resp.Body, more[:]); n > 0 {
			return webPullObject{}, &webPullError{kind: tooMany}
		}
	}
	sum := hex.EncodeToString(hasher.Sum(nil))
	named := strings.ToLower(strings.TrimSpace(resp.Header.Get(webPullHashHeader)))
	if named == "" || named != sum || (expect.sha256 != "" && expect.sha256 != sum) {
		return webPullObject{}, &webPullError{kind: webPullFailureIntegrity}
	}
	contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		contentType = ""
	}
	return webPullObject{bytes: received, sha256: sum, contentType: strings.ToLower(contentType)}, nil
}

// readWebPullRefusalCode reads the `code` of an answer that is not the object,
// or "". Nothing else of that answer is kept.
func readWebPullRefusalCode(body io.Reader) string {
	raw, err := io.ReadAll(io.LimitReader(body, webPullRefusalMaxBytes))
	if err != nil {
		return ""
	}
	var refusal struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(raw, &refusal) != nil {
		return ""
	}
	return refusal.Code
}

/* --------------------------------------------------------------------------
   The command
   -------------------------------------------------------------------------- */

// isWebPullText reports bytes a terminal can be handed as they are: UTF-8
// text without a NUL. Everything a brief points `pull` at is that (a work
// list, an index, a document); a picture or an archive is not.
func isWebPullText(object []byte) bool {
	return utf8.Valid(object) && !bytes.ContainsRune(object, 0)
}

// pullFailure is the line `pull` prints for a failed fetch and the exit code
// that goes with it.
func (e *webPullError) pullFailure() (string, int) {
	switch e.kind {
	case webPullFailureUnregistered:
		return "pull: this computer is not connected to AI Expedite", webPullExitUnregistered
	case webPullFailureRequest:
		return "pull: could not build the request", webPullExitUnavailable
	case webPullFailureUnreachable:
		return "pull: could not reach AI Expedite; try again", webPullExitUnavailable
	case webPullFailureNotFound:
		return "pull: nothing to read (the grant has ended, was already read, or is not for this computer)", webPullExitNotFound
	case webPullFailureSignature:
		return "pull: the request was not accepted; check this computer's clock and that the app is signed in", webPullExitSignature
	case webPullFailureStatus:
		return fmt.Sprintf("pull: the server answered %d; try again", e.status), webPullExitUnavailable
	case webPullFailureInterrupted:
		return "pull: the download was interrupted; try again", webPullExitUnavailable
	case webPullFailureTooLarge:
		return "pull: the object is larger than a grant may hold", webPullExitIntegrity
	case webPullFailureIntegrity:
		return "pull: the object did not arrive intact; try again", webPullExitIntegrity
	}
	return "pull: the object could not be read; try again", webPullExitUnavailable
}

// runWebPullCommand is `<binary> pull <grantId> <name>`: the object on stdout,
// one line on stderr when it fails, and an exit code that says why.
func runWebPullCommand(args []string, stdout, stderr io.Writer, deps webPullDeps) int {
	if len(args) != 2 {
		fmt.Fprintln(stderr, "usage: aiexpedite pull <grantId> <name>")
		return webPullExitUsage
	}
	grantID, name := args[0], args[1]
	if !isWebPullGrantID(grantID) || !isWebPullObjectName(name) {
		fmt.Fprintln(stderr, "pull: the grant id or the name is not valid")
		return webPullExitUsage
	}

	// The whole object is read and checked before a byte is printed, so a
	// reader never acts on a truncated or altered object.
	ctx, cancel := context.WithTimeout(context.Background(), webPullHTTPTimeout)
	defer cancel()
	var object bytes.Buffer
	if _, failure := fetchWebPullObject(ctx, deps, grantID, name, &object,
		webPullExpectation{maxBytes: webPullMaxBytes, bytes: -1}); failure != nil {
		line, exit := failure.pullFailure()
		fmt.Fprintln(stderr, line)
		return exit
	}
	if !isWebPullText(object.Bytes()) {
		fmt.Fprintln(stderr, "pull: the object is not text, and pull prints text only")
		return webPullExitNotText
	}
	if _, err := stdout.Write(object.Bytes()); err != nil {
		return webPullExitUnavailable
	}
	return webPullExitOK
}

// webPullCapability is capabilities.webPull (shared-constants
// isWebPullCapable): this build has the `pull` subcommand and puts an
// `aiexpedite` command on the PATH of the CLI processes it starts.
type webPullCapability struct {
	Supported bool `json:"supported"`
	Protocol  int  `json:"protocol"`
}

// currentWebPullCapability reports web pull only while the `aiexpedite`
// command is in place: a job is routed here on this report, and its brief's
// command must work.
func currentWebPullCapability() *webPullCapability {
	if !webPullShimReady() {
		return nil
	}
	return &webPullCapability{Supported: true, Protocol: webPullProtocol}
}
