// File: auth.go
// Workload Identity Federation authentication for GCP services.
// Exchanges agent credentials for short-lived GCP access tokens.
package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/sync/singleflight"
)

// authHTTPClient is used for all WIF token-exchange HTTP calls.
// http.DefaultClient has no timeout and can hang indefinitely on slow endpoints.
var authHTTPClient = &http.Client{Timeout: 30 * time.Second}

const maxOIDCTokenResponseBytes = 2 * 1024 * 1024

var refreshMachineInfoAfterCatalogUpdate = func() {
	go RefreshMachineInfoNow()
}

func persistCLIAgentCatalogUpdate(cfg *Config, entries []cliAgentCatalogEntry, logScope, source string) bool {
	if cfg == nil || entries == nil {
		return false
	}
	changed := false
	if err := cfg.MutateAndSave(ConfigPath(), func() {
		changed = cfg.UpdateCLIAgentCatalog(entries)
	}); err != nil {
		fmt.Printf("%s[%s] Failed to persist CLI-agent catalog from %s: %v%s\n", colorYellow, logScope, source, err, colorReset)
	}
	if !changed {
		return false
	}
	refreshMachineInfoAfterCatalogUpdate()
	return true
}

/* --------------------------------------------------------------------------
   WIF Token Source - Implements oauth2.TokenSource for GCP authentication
   -------------------------------------------------------------------------- */

// WIFTokenSource provides OAuth2 tokens via Workload Identity Federation.
// It exchanges agent credentials (agentId + secret) for:
// 1. An OIDC token from our backend
// 2. A GCP access token via the Security Token Service
type WIFTokenSource struct {
	cfg *Config

	// Mutex for thread-safe token refresh
	mu sync.Mutex

	// Cached token to avoid unnecessary refreshes
	cachedToken *oauth2.Token

	// sfg ensures only one token refresh is in-flight at a time.
	// When multiple goroutines all find the token expired simultaneously,
	// singleflight collapses them into a single HTTP round-trip and shares
	// the result, preventing a thundering herd of WIF refresh calls.
	sfg singleflight.Group
}

// tokenRequestMu serializes /auth/token requests across EVERY token source in
// the process, from the machine-info read through the response. The backend
// records each request's machine info as it lands, so a re-send carrying a
// newly added capability must not race an older in-flight request that
// snapshotted the capability-less cache: if the older one completed last it
// would overwrite the update until the next refresh. It is process-wide, not
// per source, because production runs independent sources (Pub/Sub and GCS)
// and the re-send goes through only one of them; serialized, it reads the
// cache only after every older request has finished.
var tokenRequestMu sync.Mutex

// tokenSourceAwaitingMachineInfo is the token source whose last /auth/token
// request went out before the first machine-info gather finished, or nil.
//
// terminal-service starts a newly paired computer's automatic onboarding
// (readiness inspection -> repository discovery -> enablement) only from a
// token request that carries a machine-info baseline. The first request after
// pairing races the startup gather, and on Windows the gather (dozens of
// version probes plus every CLI's usage parser) routinely loses -- so the
// computer sat at "new" with nothing started until the next token refresh,
// up to an hour later (prod AIX3, 2026-09-25).
var tokenSourceAwaitingMachineInfo atomic.Pointer[WIFTokenSource]

// testHookAfterMachineInfoRead runs in getOIDCToken right after the cache read,
// where a gather landing after a nil read used to be lost. Test seam only;
// always nil in production.
var testHookAfterMachineInfoRead func()

// resendTokenRequestWithMachineInfo repeats the /auth/token request of a token
// source that sent one without machine info, now that the cache is populated.
// Only the request's side effect matters (the backend records the machine and
// may start onboarding); the returned ID token is discarded, and the cached
// access token is left alone. At most one re-send per bare request.
func resendTokenRequestWithMachineInfo() {
	ts := tokenSourceAwaitingMachineInfo.Swap(nil)
	if ts == nil {
		return
	}
	go func() {
		if _, err := ts.getOIDCToken(); err != nil {
			fmt.Printf("[auth] Re-sending the token request with machine info failed: %v\n", err)
		}
	}()
}

// lastTokenSource is the token source that most recently sent an /auth/token
// request, or nil before the first one.
var lastTokenSource atomic.Pointer[WIFTokenSource]

// resendTokenRequestWithCapabilityChange repeats the /auth/token request now,
// even when the last one already carried machine info, so a capability added or
// changed in the cached MachineInfo after that request (the follow-up ledger
// becoming owned once an overlapping process exits, or a recovered CLI version)
// reaches the backend instead of waiting for an unrelated token refresh. It
// also consumes a pending bare-request re-send, which this request supersedes.
// Before any request has gone out there is nothing to repeat: the first one
// reads the updated cache.
func resendTokenRequestWithCapabilityChange() {
	ts := tokenSourceAwaitingMachineInfo.Swap(nil)
	if ts == nil {
		ts = lastTokenSource.Load()
	}
	if ts == nil {
		return
	}
	go func() {
		if _, err := ts.getOIDCToken(); err != nil {
			fmt.Printf("[auth] Re-sending the token request with updated capabilities failed: %v\n", err)
		}
	}()
}

func init() {
	onMachineInfoStored = resendTokenRequestWithMachineInfo
	onMachineCapabilityAdded = resendTokenRequestWithCapabilityChange
}

// NewWIFTokenSource creates a new token source for Workload Identity Federation.
func NewWIFTokenSource(cfg *Config) *WIFTokenSource {
	return &WIFTokenSource{cfg: cfg}
}

// Token returns a valid OAuth2 token, refreshing if necessary.
// This implements the oauth2.TokenSource interface.
//
// The mutex is held only for the cache check and the final store, not across
// the HTTP calls.  Holding the lock during two sequential remote round-trips
// (each with a 30 s timeout) would block every concurrent caller — including
// the Pub/Sub client's internal token refresh — for up to 60 seconds.
func (ts *WIFTokenSource) Token() (*oauth2.Token, error) {
	// Fast path: return cached token under read-equivalent check.
	ts.mu.Lock()
	if ts.cachedToken != nil && ts.cachedToken.Valid() {
		if time.Until(ts.cachedToken.Expiry) > 5*time.Minute {
			tok := ts.cachedToken
			ts.mu.Unlock()
			return tok, nil
		}
	}
	ts.mu.Unlock()

	// Slow path: use singleflight so that only one goroutine performs the two
	// sequential HTTP round-trips (OIDC + STS) when multiple callers find the
	// token expired at the same time.  Without this, MaxOutstandingMessages=5
	// goroutines could each fire 3 HTTP calls simultaneously — a thundering herd
	// that spikes backend load and wastes WIF quota.
	v, err, _ := ts.sfg.Do("refresh", func() (interface{}, error) {
		// Step 1: Get OIDC token from our backend
		idToken, err := ts.getOIDCToken()
		if err != nil {
			return nil, fmt.Errorf("failed to get OIDC token: %w", err)
		}

		// Step 2: Exchange OIDC token for GCP access token via STS
		accessToken, expiry, err := ts.exchangeForGCPToken(idToken)
		if err != nil {
			return nil, fmt.Errorf("failed to exchange token: %w", err)
		}

		newToken := &oauth2.Token{
			AccessToken: accessToken,
			TokenType:   "Bearer",
			Expiry:      expiry,
		}

		// Store under lock; keep whichever token expires later so we don't
		// regress to a shorter-lived one if two refreshes somehow raced.
		ts.mu.Lock()
		if ts.cachedToken == nil || newToken.Expiry.After(ts.cachedToken.Expiry) {
			ts.cachedToken = newToken
		} else {
			newToken = ts.cachedToken
		}
		ts.mu.Unlock()

		return newToken, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*oauth2.Token), nil
}

/* --------------------------------------------------------------------------
   Step 1: Get OIDC Token from Backend
   -------------------------------------------------------------------------- */

// oidcTokenResponse is the response from POST /auth/token
type oidcTokenResponse struct {
	IDToken         string                 `json:"id_token"`
	ExpiresIn       int                    `json:"expires_in"`
	TokenType       string                 `json:"token_type"`
	Error           string                 `json:"error,omitempty"`
	ErrorDesc       string                 `json:"error_description,omitempty"`
	CliAgentCatalog []cliAgentCatalogEntry `json:"cliAgentCatalog,omitempty"`
	// SetupToolCatalog: the tool detect probes for the computer setup
	// checklist. nil = absent (an older backend); stored like cliAgentCatalog.
	SetupToolCatalog []setupToolCatalogEntry `json:"setupToolCatalog,omitempty"`
	// CommandFrameSignature is the version of the whole-frame signature
	// terminal-service puts on EVERY command it publishes
	// (command_frame_signature.go). 0 = absent (an older backend, or one whose
	// instances do not all sign yet).
	CommandFrameSignature int `json:"commandFrameSignature,omitempty"`
}

// getOIDCToken requests an OIDC ID token from our backend.
// Authentication is done via HMAC signature of agentId:timestamp.
func (ts *WIFTokenSource) getOIDCToken() (string, error) {
	if ts.cfg.TokenEndpoint == "" {
		return "", fmt.Errorf("token endpoint not configured")
	}
	if ts.cfg.AgentID == "" || ts.cfg.CommandSecret == "" {
		return "", fmt.Errorf("agent credentials not configured")
	}

	tokenRequestMu.Lock()
	defer tokenRequestMu.Unlock()

	// Generate timestamp and signature
	timestamp := time.Now().UnixMilli()
	signature := generateHMAC(fmt.Sprintf("%s:%d", ts.cfg.AgentID, timestamp), ts.cfg.CommandSecret)

	// Build request payload. Include the agent's current OS, hostname, and
	// version so the backend can detect when credentials have been moved to a
	// different machine (e.g. config copied from a Windows box to a Mac). The
	// /auth/token route refreshes these on the global agent doc and flags the
	// per-workspace discovery cache as stale when platform actually flips —
	// otherwise the LLM keeps reading the original OS from Firestore and
	// generates the wrong shell syntax.
	payload := map[string]interface{}{
		"agentId":    ts.cfg.AgentID,
		"timestamp":  timestamp,
		"signature":  signature,
		"platform":   runtime.GOOS,
		"deviceName": getDeviceName(),
		"version":    Version,
	}

	// Embed machine-level metadata (CPU/RAM/disk/runtimes/shell/cliAgents/
	// architecture) gathered by systemInfo.go's background goroutine. The
	// backend lifts these fields onto the top-level `terminalAgents/{id}`
	// doc — Phase 2 of the platform/systemInfo consolidation. Before this,
	// machine info was gathered by an LLM-driven discovery probe that was
	// non-deterministic across devices (the missing-RAM-on-some-devices
	// bug). The Go-side gather is deterministic.
	//
	// The cache may be nil if the first gather hasn't completed yet (rare —
	// only on the very first /auth/token after startup, before the gather
	// goroutine returns). In that case we send the request without these
	// fields and terminal-service falls back to the legacy workspace
	// systemInfo path.
	// Arm the re-send BEFORE reading the cache. Arming after a nil read left a
	// lost-wakeup window: a gather landing between the read and the arm found
	// nothing pending, this request still went out bare, and nothing re-sent it
	// until the next gather hours later. Armed first, a gather that lands at
	// any point after this line either shows up in the read below (and the arm
	// is withdrawn) or finds the arm and re-sends (see
	// resendTokenRequestWithMachineInfo); at worst both, which is one spare
	// request.
	tokenSourceAwaitingMachineInfo.Store(ts)
	lastTokenSource.Store(ts)
	mi := GetMachineInfo()
	if testHookAfterMachineInfoRead != nil {
		testHookAfterMachineInfoRead()
	}
	if mi != nil {
		// This request carries it, so no re-send is needed.
		tokenSourceAwaitingMachineInfo.CompareAndSwap(ts, nil)
	}
	if mi != nil {
		payload["architecture"] = mi.Architecture
		if mi.CPU != nil {
			payload["cpu"] = mi.CPU
		}
		if mi.Memory != nil {
			payload["memory"] = mi.Memory
		}
		if len(mi.Disk) > 0 {
			payload["disk"] = mi.Disk
		}
		if len(mi.Runtimes) > 0 {
			payload["runtimes"] = mi.Runtimes
		}
		if len(mi.PackageManagers) > 0 {
			payload["packageManagers"] = mi.PackageManagers
		}
		if len(mi.Tools) > 0 {
			payload["tools"] = mi.Tools
		}
		if mi.Shell != nil {
			payload["shell"] = mi.Shell
		}
		if len(mi.DetectedCliAgents) > 0 {
			payload["detectedCliAgents"] = mi.DetectedCliAgents
		}
		if mi.CliAgents != nil {
			// Richer per-provider usage shape consumed by the CLI Agents tab.
			// Send explicit [] snapshots too so the backend can clear stale
			// utilization when a device no longer detects any CLI agents.
			// Sent alongside detectedCliAgents (not in place of it) so legacy
			// clients keep rendering the About-tab chip strip.
			payload["cliAgents"] = mi.CliAgents
		}
		if mi.Capabilities != nil {
			payload["capabilities"] = mi.Capabilities
		}
		if mi.CollectedAt != "" {
			payload["collectedAt"] = mi.CollectedAt
		}
		// Tier 1+2 additions (machine task-routability hints).
		// An empty list clears a card that is no longer there; nil says nothing.
		if mi.GPU != nil {
			payload["gpu"] = mi.GPU
		}
		if mi.Battery != nil {
			payload["battery"] = mi.Battery
		}
		if mi.Live != nil {
			payload["live"] = mi.Live
		}
		if mi.DockerRunning != nil {
			payload["dockerRunning"] = *mi.DockerRunning
		}
		if mi.Virtualization != nil {
			payload["virtualization"] = mi.Virtualization
		}
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("failed to marshal request: %w", err)
	}

	// Make request to backend
	resp, err := authHTTPClient.Post(ts.cfg.TokenEndpoint, "application/json", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	// Token responses can include the CLI-agent catalog, so keep a bounded but
	// larger read window than the small STS/impersonation responses below.
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxOIDCTokenResponseBytes+1))
	if err != nil {
		return "", fmt.Errorf("failed to read response: %w", err)
	}
	if len(respBody) > maxOIDCTokenResponseBytes {
		return "", fmt.Errorf("token response exceeds %d bytes", maxOIDCTokenResponseBytes)
	}

	var tokenResp oidcTokenResponse
	if err := json.Unmarshal(respBody, &tokenResp); err != nil {
		return "", fmt.Errorf("failed to decode response: %w", err)
	}

	// Check for errors
	if resp.StatusCode != http.StatusOK {
		if tokenResp.Error != "" {
			return "", fmt.Errorf("%s: %s", tokenResp.Error, tokenResp.ErrorDesc)
		}
		return "", fmt.Errorf("token request failed with status %d", resp.StatusCode)
	}

	persistCLIAgentCatalogUpdate(ts.cfg, tokenResp.CliAgentCatalog, "auth", "token response")
	persistSetupToolCatalogUpdate(ts.cfg, tokenResp.SetupToolCatalog, "auth", "token response")

	if tokenResp.IDToken == "" {
		return "", fmt.Errorf("empty id_token in response")
	}
	globalCommandFramePolicy.learn(tokenResp.CommandFrameSignature)

	return tokenResp.IDToken, nil
}

/* --------------------------------------------------------------------------
   Step 2: Exchange OIDC Token for GCP Access Token via STS
   -------------------------------------------------------------------------- */

// stsTokenResponse is the response from GCP Security Token Service
type stsTokenResponse struct {
	AccessToken     string `json:"access_token"`
	IssuedTokenType string `json:"issued_token_type"`
	TokenType       string `json:"token_type"`
	ExpiresIn       int    `json:"expires_in"`
	Error           string `json:"error,omitempty"`
	ErrorDesc       string `json:"error_description,omitempty"`
}

// exchangeForGCPToken exchanges an OIDC token for a GCP access token.
// This is a two-step process:
// 1. Exchange OIDC token for a federated STS token
// 2. Use the federated token to impersonate the service account
func (ts *WIFTokenSource) exchangeForGCPToken(idToken string) (string, time.Time, error) {
	if ts.cfg.WIFAudience == "" {
		return "", time.Time{}, fmt.Errorf("WIF audience not configured")
	}
	if ts.cfg.WIFServiceAccount == "" {
		return "", time.Time{}, fmt.Errorf("WIF service account not configured")
	}

	// Step 1: Exchange OIDC token for federated STS token
	federatedToken, err := ts.getFederatedToken(idToken)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to get federated token: %w", err)
	}

	// Step 2: Impersonate service account using federated token
	accessToken, expiry, err := ts.impersonateServiceAccount(federatedToken)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to impersonate service account: %w", err)
	}

	return accessToken, expiry, nil
}

// getFederatedToken exchanges an OIDC token for a federated STS token.
func (ts *WIFTokenSource) getFederatedToken(idToken string) (string, error) {
	// GCP STS endpoint
	stsURL := "https://sts.googleapis.com/v1/token"

	// Build form data for token exchange
	formData := url.Values{
		"grant_type":           {"urn:ietf:params:oauth:grant-type:token-exchange"},
		"audience":             {ts.cfg.WIFAudience},
		"subject_token_type":   {"urn:ietf:params:oauth:token-type:jwt"},
		"subject_token":        {idToken},
		"requested_token_type": {"urn:ietf:params:oauth:token-type:access_token"},
		"scope":                {"https://www.googleapis.com/auth/cloud-platform"},
	}

	// Make request to STS
	resp, err := authHTTPClient.PostForm(stsURL, formData)
	if err != nil {
		return "", fmt.Errorf("STS request failed: %w", err)
	}
	defer resp.Body.Close()

	// Read response (64 KB cap — STS responses are always small)
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return "", fmt.Errorf("failed to read STS response: %w", err)
	}

	var stsResp stsTokenResponse
	if err := json.Unmarshal(respBody, &stsResp); err != nil {
		return "", fmt.Errorf("failed to decode STS response: %w", err)
	}

	// Check for errors
	if resp.StatusCode != http.StatusOK {
		if stsResp.Error != "" {
			return "", fmt.Errorf("STS error: %s - %s", stsResp.Error, stsResp.ErrorDesc)
		}
		return "", fmt.Errorf("STS request failed with status %d: %s", resp.StatusCode, string(respBody))
	}

	if stsResp.AccessToken == "" {
		return "", fmt.Errorf("empty access_token in STS response")
	}

	return stsResp.AccessToken, nil
}

// impersonateServiceAccount uses a federated token to get an access token for a service account.
func (ts *WIFTokenSource) impersonateServiceAccount(federatedToken string) (string, time.Time, error) {
	// IAM Credentials API endpoint for generating access tokens
	impersonateURL := fmt.Sprintf(
		"https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/%s:generateAccessToken",
		ts.cfg.WIFServiceAccount,
	)

	// Request body
	reqBody := map[string]interface{}{
		"scope": []string{"https://www.googleapis.com/auth/cloud-platform"},
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to marshal request: %w", err)
	}

	// Create request with federated token as bearer
	req, err := http.NewRequest("POST", impersonateURL, bytes.NewReader(body))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+federatedToken)
	req.Header.Set("Content-Type", "application/json")

	// Make request
	resp, err := authHTTPClient.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("impersonation request failed: %w", err)
	}
	defer resp.Body.Close()

	// Read response (64 KB cap — impersonation responses are always small)
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to read response: %w", err)
	}

	// Check for errors
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("impersonation failed with status %d: %s", resp.StatusCode, string(respBody))
	}

	// Parse response
	var impersonateResp struct {
		AccessToken string `json:"accessToken"`
		ExpireTime  string `json:"expireTime"` // RFC3339 format
	}
	if err := json.Unmarshal(respBody, &impersonateResp); err != nil {
		return "", time.Time{}, fmt.Errorf("failed to decode response: %w", err)
	}

	if impersonateResp.AccessToken == "" {
		return "", time.Time{}, fmt.Errorf("empty access token in response")
	}

	// Parse expiry time
	expiry, err := time.Parse(time.RFC3339, impersonateResp.ExpireTime)
	if err != nil {
		// Default to 1 hour if parsing fails
		expiry = time.Now().Add(1 * time.Hour)
	}

	return impersonateResp.AccessToken, expiry, nil
}

/* --------------------------------------------------------------------------
   Helper Functions
   -------------------------------------------------------------------------- */

// generateHMAC creates an HMAC-SHA256 signature for authentication.
func generateHMAC(data, secret string) string {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(data))
	return hex.EncodeToString(h.Sum(nil))
}

// IsWIFConfigured returns true if Workload Identity Federation is configured.
func IsWIFConfigured(cfg *Config) bool {
	return cfg.TokenEndpoint != "" &&
		cfg.WIFAudience != "" &&
		cfg.WIFServiceAccount != "" &&
		cfg.AgentID != "" &&
		cfg.CommandSecret != ""
}
