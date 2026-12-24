// whatsapp_sync_client.go — the agent's two HTTP calls to terminal-service's
// WhatsApp front door.
//
//	POST /device/:agentId/whatsapp/sync   state, heartbeat, pairing, batch, ack,
//	                                      sendResult, mediaGrant (synchronous)
//	GET  /device/:agentId/whatsapp/links  the binding this computer should hold
//
// Both carry X-Agent-Timestamp and X-Agent-Signature =
// hex HMAC-SHA256(command_secret, agentId + ":" + timestamp + ":" + sha256hex(rawBody))
// (the GET signs an empty body). Unlike the /online-style agentId:timestamp
// scheme, this binds the BODY, so a captured request cannot be replayed with
// different records inside the timestamp window. terminal-service's
// buildWhatsAppSyncSignedMessage mirrors buildWhatsAppSyncSignedMessage here
// byte for byte; both assert testdata/whatsapp_sync_signature_vectors.json.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	whatsAppSyncHTTPTimeout   = 30 * time.Second
	whatsAppSyncHeaderTS      = "X-Agent-Timestamp"
	whatsAppSyncHeaderSig     = "X-Agent-Signature"
	whatsAppSyncResponseLimit = 64 * 1024
)

// buildDeviceBodySignedMessage is the canonical every body-signed device call
// covers (the WhatsApp front door and the browser-control results).
func buildDeviceBodySignedMessage(agentID string, timestamp int64, rawBody []byte) string {
	sum := sha256.Sum256(rawBody)
	return agentID + ":" + strconv.FormatInt(timestamp, 10) + ":" + hex.EncodeToString(sum[:])
}

// buildWhatsAppSyncSignedMessage is the canonical the WhatsApp sync signature covers.
func buildWhatsAppSyncSignedMessage(agentID string, timestamp int64, rawBody []byte) string {
	return buildDeviceBodySignedMessage(agentID, timestamp, rawBody)
}

// whatsAppSyncResponse is terminal-service's answer. Tolerant reader: every
// field optional.
type whatsAppSyncResponse struct {
	OK       bool   `json:"ok"`
	AckedSeq *int64 `json:"ackedSeq,omitempty"`
	Code     string `json:"code,omitempty"`
	Ignored  bool   `json:"ignored,omitempty"`
}

// whatsAppSyncResult is one attempt's outcome.
type whatsAppSyncResult struct {
	Status     int // 0 = transport error
	Body       whatsAppSyncResponse
	RetryAfter time.Duration
}

// whatsAppBoundLink is one entry of GET /device/:agentId/whatsapp/links.
type whatsAppBoundLink struct {
	LinkID      string `json:"linkId"`
	WorkspaceID string `json:"workspaceID"`
	Generation  int64  `json:"generation"`
	State       string `json:"state"`
}

// whatsAppTransport is the network seam the supervisor uses; tests replace it.
type whatsAppTransport interface {
	Post(ctx context.Context, payload any) whatsAppSyncResult
	BoundLinks(ctx context.Context) ([]whatsAppBoundLink, int, error)
}

// httpWhatsAppTransport signs with the live agent credentials on every call,
// so a rotated secret is picked up without a restart.
type httpWhatsAppTransport struct {
	cfg    *Config
	client *http.Client
}

func newHTTPWhatsAppTransport(cfg *Config) *httpWhatsAppTransport {
	return &httpWhatsAppTransport{cfg: cfg, client: &http.Client{Timeout: whatsAppSyncHTTPTimeout}}
}

func (t *httpWhatsAppTransport) signedRequest(ctx context.Context, method, path string, body []byte) (*http.Request, error) {
	agentID, secret := t.cfg.usageHintCredentials()
	baseURL := getRegistrationURL()
	if agentID == "" || secret == "" || baseURL == "" {
		return nil, fmt.Errorf("unregistered")
	}
	url := fmt.Sprintf("%s/device/%s/whatsapp/%s", baseURL, agentID, path)
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, err
	}
	ts := time.Now().UnixMilli()
	req.Header.Set(whatsAppSyncHeaderTS, strconv.FormatInt(ts, 10))
	req.Header.Set(whatsAppSyncHeaderSig, generateHMAC(buildWhatsAppSyncSignedMessage(agentID, ts, body), secret))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func (t *httpWhatsAppTransport) Post(ctx context.Context, payload any) whatsAppSyncResult {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return whatsAppSyncResult{}
	}
	body := bytes.TrimRight(buf.Bytes(), "\n")
	req, err := t.signedRequest(ctx, http.MethodPost, "sync", body)
	if err != nil {
		return whatsAppSyncResult{}
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return whatsAppSyncResult{}
	}
	defer resp.Body.Close()
	res := whatsAppSyncResult{Status: resp.StatusCode, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	_ = json.NewDecoder(io.LimitReader(resp.Body, whatsAppSyncResponseLimit)).Decode(&res.Body)
	return res
}

func (t *httpWhatsAppTransport) BoundLinks(ctx context.Context) ([]whatsAppBoundLink, int, error) {
	req, err := t.signedRequest(ctx, http.MethodGet, "links", []byte{})
	if err != nil {
		return nil, 0, err
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, resp.StatusCode, fmt.Errorf("links: HTTP %d", resp.StatusCode)
	}
	var body struct {
		Links []whatsAppBoundLink `json:"links"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, whatsAppSyncResponseLimit)).Decode(&body); err != nil {
		return nil, resp.StatusCode, err
	}
	return body.Links, resp.StatusCode, nil
}

// whatsAppMediaPutTimeout bounds one PUT of a photo or video (at most
// waMediaVideoMaxBytes) to Cloud Storage.
const whatsAppMediaPutTimeout = 10 * time.Minute

// whatsAppMediaPutClient carries the PUTs. No agent credentials ride on it:
// the signed URL is the whole authorization. A redirect is never followed:
// the bytes go to the granted host or nowhere.
var whatsAppMediaPutClient = &http.Client{
	Timeout:       whatsAppMediaPutTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// whatsAppMediaUploadHost is the only host a grant may send the bytes to:
// Cloud Storage's V4 signed URLs (path style, or a bucket's virtual host).
// A var so tests point it at their server.
var whatsAppMediaUploadHost = "storage.googleapis.com"

// whatsAppMediaUploadURLAllowed: https, no credentials in the URL, and the
// Cloud Storage host. A grant naming anything else is not used.
func whatsAppMediaUploadURLAllowed(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	host := u.Hostname()
	return host == whatsAppMediaUploadHost || strings.HasSuffix(host, "."+whatsAppMediaUploadHost)
}

// The HTTP transport is the media worker's network (whatsapp_media.go).
var _ whatsAppMediaTransport = (*httpWhatsAppTransport)(nil)

// RequestMediaGrant asks for a signed, create-only upload URL for one photo
// or video attempt (`kind: mediaGrant`, synchronous), signed like every other
// sync call. 200 { ok, url, objectName, headers, expiresAt }; a refusal
// { code, message, reason? } (classifyWhatsAppMediaGrant reads it).
func (t *httpWhatsAppTransport) RequestMediaGrant(ctx context.Context, grant whatsAppMediaGrantRequest) whatsAppMediaGrantResult {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(grant); err != nil {
		return whatsAppMediaGrantResult{}
	}
	body := bytes.TrimRight(buf.Bytes(), "\n")
	req, err := t.signedRequest(ctx, http.MethodPost, "sync", body)
	if err != nil {
		return whatsAppMediaGrantResult{}
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return whatsAppMediaGrantResult{}
	}
	defer resp.Body.Close()
	res := whatsAppMediaGrantResult{Status: resp.StatusCode, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	var answer struct {
		OK         bool                   `json:"ok"`
		URL        string                 `json:"url"`
		ObjectName string                 `json:"objectName"`
		Headers    map[string]string      `json:"headers"`
		ExpiresAt  whatsAppMediaExpiresAt `json:"expiresAt"`
		Code       string                 `json:"code"`
		Reason     string                 `json:"reason"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, whatsAppSyncResponseLimit)).Decode(&answer)
	res.OK, res.URL, res.ObjectName, res.Headers, res.ExpiresAt = answer.OK, answer.URL, answer.ObjectName, answer.Headers, answer.ExpiresAt
	res.Code, res.Reason = answer.Code, answer.Reason
	if res.Status/100 == 2 && (!answer.OK || !whatsAppMediaUploadURLAllowed(answer.URL)) {
		// Not a grant this agent can use: retried like a server error.
		res.Status, res.URL = http.StatusBadGateway, ""
	}
	return res
}

// PutMedia PUTs the bytes, from memory, with exactly the granted headers
// (Content-Type, x-goog-if-generation-match: 0, x-goog-content-length-range).
func (t *httpWhatsAppTransport) PutMedia(ctx context.Context, url string, headers map[string]string, body []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.ContentLength = int64(len(body))
	resp, err := whatsAppMediaPutClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, whatsAppSyncResponseLimit))
	return resp.StatusCode, nil
}

// parseRetryAfter reads delta-seconds (the only form terminal-service sends).
func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0
	}
	if n > 3600 {
		n = 3600
	}
	return time.Duration(n) * time.Second
}
