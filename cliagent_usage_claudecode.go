// cliagent_usage_claudecode.go — Claude Code usage parser.
//
// Claude Code exposes no public utilization API and no on-disk usage file.
// What it DOES emit is a structured `rate_limit_event` on its stream-json
// stdout during a session, carrying the exact reset time and utilization per
// window. session.go captures those events into a small on-disk cache
// (cliagent_ratelimit.go); this parser turns the latest snapshot into the
// real five-hour / weekly capacity metrics shown on the CLI Agents tab.
//
// When the cache is absent (no Claude session has run since install, or the
// account isn't a Claude.ai subscription so no rate_limit_event is emitted),
// the metrics fall back to Unknown=true and the UI renders the dashed
// "usage unobservable" gauge — same as before.
//
// CLAUDE_CONFIG_DIR/.credentials.json (or ~/.claude/.credentials.json) is still
// read for account fingerprinting + plan display.
//
// This file owns the CREDENTIAL and AUTH-STATE half of the parser. Its two
// siblings own the rest:
//   - cliagent_usage_claudecode_metrics.go — cache → metric rows.
//   - cliagent_usage_claudecode_probe.go   — the bounded utilization probe that
//     supplies a fresh numeric reading after a run, which neither the heartbeat
//     stream nor the interactive-only status-line hook can do on its own.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

type claudeCodeUsageParser struct{}

// Compile-time proof that what cliAgentUsageRegistry actually stores — a
// *claudeCodeUsageParser — still satisfies the context parser interface.
// runProviderParseSafely selects ParseContext through a TYPE ASSERTION, which
// fails SILENTLY: drop ParseContext or change its signature and the gather
// quietly falls back to Parse, whose context.Background() ignores the 10s budget
// every provider shares serially, leaving the utilization probe free to spend
// its full timeout after that budget is gone.
var _ cliAgentUsageContextParser = (*claudeCodeUsageParser)(nil)

func (claudeCodeUsageParser) Provider() string { return claudeUsageProvider }

// SerialProbeCount is how many bounded children ParseContext may run one after
// another during a gather, so cliAgentUsageGatherReserve can hold back Claude's
// WHOLE serial budget rather than one probe's worth (Codex round 22 on #147: a
// single-window reserve let an earlier model-discovery probe spend time Claude
// still needed, expiring the gather mid-parser — its result discarded and every
// provider behind it reported canceled).
//
// The children, in order: the macOS Keychain `security` read (Darwin only), the
// OAuth usage request when the reading is stale or forced, and `claude auth
// status`. Each is capped at one probe window, so the count IS the reserve in
// probe windows. This is a worst-case holdback — the Keychain item may be absent
// and the usage reading fresh — which is the point: a reserve that assumed the
// cheap path would under-reserve exactly when the expensive one happens.
func (claudeCodeUsageParser) SerialProbeCount() int {
	if runtime.GOOS == "darwin" {
		return 3
	}
	return 2
}

// claudeAuthStatusProbe runs `claude auth status --json`. Its timeout DERIVES
// from the caller's context (the earlier deadline wins): under the gather's
// shared budget the probe ends with the gather instead of holding it past the
// deadline on its own 3s clock — the second Claude probe after the usage
// request, which the discovery reserve alone could not cover (Codex round 19
// on #147). Callers without a gather pass context.Background() and keep the
// full cap.
var claudeAuthStatusProbe = func(ctx context.Context, path string) (bool, bool) {
	if path == "" {
		return false, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, machineInfoProbeTimeout)
	defer cancel()
	probeEnv, _ := prepareClaudeChildEnv(path, os.Environ())
	out, err := runClaudeAuthStatusCommand(ctx, path, probeEnv)
	var status struct {
		LoggedIn *bool `json:"loggedIn"`
	}
	// Claude intentionally exits 1 for a logged-out status while still emitting
	// definitive JSON. Parse stdout first; only treat the command error as
	// inconclusive when no documented status payload was returned.
	if json.Unmarshal(out, &status) == nil && status.LoggedIn != nil {
		return *status.LoggedIn, true
	}
	if err != nil {
		return false, false
	}
	return false, false
}

var runClaudeAuthStatusCommand = func(ctx context.Context, path string, env []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, path, "auth", "status", "--json")
	cmd.Env = env
	// Background probe: the agent is a tray app with no console of its own, so
	// a console child would otherwise flash a window on the user's desktop
	// every time usage/rate-limit collection runs. Same treatment as every
	// other silent probe (see probeVersionArgs in systemInfo.go).
	hideWindow(cmd)
	return cmd.Output()
}

// claudeDotJSON mirrors the (non-secret) `oauthAccount` block Claude Code writes
// to ~/.claude.json — the main config file, distinct from .credentials.json.
// This is the ONLY on-disk place the signed-in account email lives: a
// claude.ai `/login` populates emailAddress / displayName / organizationName
// here, while .credentials.json holds only the OAuth token object (no email).
// Reading it lets the CLI Agents card show `Account: …` for Claude Code, the
// same way Codex surfaces it from ~/.codex/auth.json. Contains NO tokens, so
// it's safe to read alongside the credential probe.
//
// https://code.claude.com/docs/en/authentication documents this layout; note
// that an unhydrated block (Windows Desktop / SSO Team-plan — anthropics/
// claude-code#57026) leaves emailAddress empty, in which case we degrade to no
// account line, exactly as before this fallback existed.
//
// The fields added for the plan chip and the window set (planDisplayName,
// accountUuid, cachedUsageUtilization) are decoded so that a vendor changing
// their TYPE costs only themselves: claudeLooseString reads a non-string as "",
// and the cached reply stays raw until claudeDotJSONUsageWindows decodes it on
// its own. A plain field facing a type change would fail this whole decode and
// take the account label (and claudeApiKeyApproved's answer) down with it.
type claudeDotJSON struct {
	OAuthAccount struct {
		EmailAddress string `json:"emailAddress"`
		DisplayName  string `json:"displayName"`
		// PlanDisplayName is the provider's own name for the plan ("Ultra",
		// "Max", "Team Premium"), which Claude Code fetches from
		// /api/oauth/profile (organization.plan_display_name) and validates
		// before storing — see claudePlanName for why the chip reads it rather
		// than the credential's subscriptionType.
		PlanDisplayName claudeLooseString `json:"planDisplayName"`
		// AccountUUID identifies the signed-in Claude account. DISPLAY-ONLY like
		// the rest of this block: it binds a window set to the account it
		// describes (claudeEffectiveWindowSet) and is never a fingerprint or a
		// cache scope, for the reasons claudeDotJSONFacts gives.
		AccountUUID claudeLooseString `json:"accountUuid"`
		// OrganizationUUID is the organization the login is signed in to. Quotas
		// belong to it, and one account can sign in to several, so it binds a
		// window set exactly as AccountUUID does (claudeAccountBinding).
		// DISPLAY-ONLY identity like AccountUUID.
		OrganizationUUID claudeLooseString `json:"organizationUuid"`
	} `json:"oauthAccount"`
	// CachedUsageUtilization is Claude Code's own copy of the usage endpoint's
	// last reply — `{fetchedAtMs, accountUuid, utilization: <the reply body>}` —
	// and the second source of the account's window set (claudeDotJSONFacts).
	CachedUsageUtilization json.RawMessage `json:"cachedUsageUtilization"`
	// customApiKeyResponses records the user's one-time approve/decline decision
	// for an ANTHROPIC_API_KEY seen in the environment. Each entry is the LAST 20
	// CHARACTERS of the key (Claude Code never stores the full secret). A key that
	// is present in the env but NOT in `approved` is not the active credential —
	// Claude keeps using the stored /login — so its rate_limits still belong to
	// the oauthAccount.
	CustomApiKeyResponses struct {
		Approved []string `json:"approved"`
	} `json:"customApiKeyResponses"`
}

// claudeOAuthCredentials mirrors .credentials.json: the account identifiers
// older/API-key layouts write at the top level, plus the nested `claudeAiOauth`
// object Claude Code writes for a claude.ai subscription login. The access
// token (ExpiresAt) auto-refreshes silently in the real ~/.claude using
// RefreshToken, so its short expiry is NOT a re-login signal.
//
// RefreshTokenExpiresAt is NOT the re-authentication deadline either, and must
// never be read as one. Observed on a healthy, actively used Max login: a
// credential written at 17:31 carried RefreshTokenExpiresAt 20:58 and ExpiresAt
// 01:31 — the refresh stamp was SHORTER than the access stamp, and both were
// hours out. Claude Code rolls both forward on each silent refresh and only
// rewrites the file when it refreshes, so any idle stretch leaves both stamps in
// the past while `claude auth status` still reports a signed-in session. Treating
// the stamp as a deadline reported "Login expired" on a working login and (via
// the error notice) blanked every usage bar on the card.
//
// Nothing on disk distinguishes "logged out" from "idle since the last
// refresh", so the live `claude auth status --json` probe is the only
// authoritative signal — the credential file answers only "is there a login
// here, and can it renew itself". RefreshTokenExpiresAt is therefore parsed
// (documenting the field we deliberately ignore) but never consulted.
//
// SubscriptionType is the plan CODE Claude Code stores with the login ("max",
// "pro", …). It is the plan chip's FALLBACK, not its source: the code is
// internal and lags the provider's naming — an Ultra account (renamed from Max
// 20x on 2026-10-30) still carries "max", and Max 5x and Ultra are
// indistinguishable by it. The provider's own display name lives in
// ~/.claude.json (claudeDotJSON.OAuthAccount.PlanDisplayName), and
// claudePlanName prefers it; this value, verbatim and lowercase as before, is
// what the chip shows when that is absent or invalid.
type claudeOAuthCredentials struct {
	Account       string `json:"account"`
	Email         string `json:"email"`
	Organization  string `json:"organization"`
	ClaudeAiOauth struct {
		AccessToken           string `json:"accessToken"`
		RefreshToken          string `json:"refreshToken"`
		ExpiresAt             int64  `json:"expiresAt"`
		RefreshTokenExpiresAt int64  `json:"refreshTokenExpiresAt"`
		SubscriptionType      string `json:"subscriptionType"`
	} `json:"claudeAiOauth"`
}

// claudeCredentialAccount is the stable, per-config-dir identity used for
// fingerprinting and cache scoping. Empty for the common claude.ai login, whose
// credential carries only the OAuth token object.
func (c claudeOAuthCredentials) claudeCredentialAccount() string {
	return firstNonEmpty(c.Email, c.Account, c.Organization)
}

// hasSubscriptionLogin reports whether the credential carries a claude.ai
// subscription login at all — the only kind of login a plan belongs to. An
// API-key install has no claudeAiOauth block, and a plan name left in
// ~/.claude.json by an earlier subscription login must not be shown for it.
func (c claudeOAuthCredentials) hasSubscriptionLogin() bool {
	oauth := c.ClaudeAiOauth
	return oauth.AccessToken != "" || oauth.RefreshToken != "" || oauth.SubscriptionType != ""
}

// claudePlanDisplayNamePattern is the rule Claude Code itself applies before it
// stores organization.plan_display_name as oauthAccount.planDisplayName (it logs
// `plan_display_name_rejected` and stores null otherwise): 1–40 characters,
// letters and digits with inner spaces, dots, pluses and hyphens. Applied again
// here because the file is shared and any program can write it, and the value
// is published verbatim — in the signed receipt among them.
var claudePlanDisplayNamePattern = regexp.MustCompile(`^[\p{L}\p{N}](?:[\p{L}\p{N} .+-]{0,38}[\p{L}\p{N}+])?$`)

// claudePlanName is the plan chip: the provider's display name verbatim
// ("Ultra", "Max", "Team Premium") when it is present and passes Claude Code's
// own validation, otherwise the credential's subscriptionType exactly as before
// (lowercase, e.g. "max"), and "" when neither is known.
//
// No plan-name table, on purpose: the provider renamed its plans on 2026-10-30
// without changing the internal code, and a table here would have to be
// re-released for every rename. The consumers tell the two forms apart by case
// (a display name has capitals; a legacy code is all lowercase), so a computer
// still on an older agent keeps reading sensibly during a mixed rollout.
func claudePlanName(displayName, subscriptionType string) string {
	if claudePlanDisplayNamePattern.MatchString(displayName) {
		return displayName
	}
	return subscriptionType
}

// claudeKeychainReader returns the raw Claude credential JSON from the platform
// credential store used when Claude Code does NOT persist it to
// ~/.claude/.credentials.json — on macOS the login lives in the encrypted
// Keychain, not on disk (https://code.claude.com/docs/en/authentication).
// Overridable in tests.
var claudeKeychainReader = readClaudeKeychainCredential

// readClaudeKeychainCredential reads the macOS Keychain generic-password item
// Claude Code stores its credential JSON under. No-op (nil,false) off Darwin or
// on any error, so callers transparently fall back to "no credential" on Linux/
// Windows (where the on-disk file IS authoritative) and on a fresh macOS box.
//
// The `security` call runs under machineInfoProbeTimeout so a locked Keychain or
// an access prompt can't hang the 10s/20s usage/inspect gather contexts (it would
// otherwise leave stuck processes on __env_inspect__ timeouts); on timeout we
// return "no credential" and fall through to the on-disk file.
//
// Its deadline DERIVES from the caller's context (the earlier one wins), like
// claudeAuthStatusProbe: this is the FIRST of Claude's serial bounded children in
// a gather, so an independent 3s clock here could run on past a gather deadline
// that expired during an earlier provider (Codex round 22 on #147). Callers
// without a gather pass context.Background() and keep the full cap.
func readClaudeKeychainCredential(ctx context.Context) ([]byte, bool) {
	if runtime.GOOS != "darwin" {
		return nil, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, machineInfoProbeTimeout)
	defer cancel()
	keychainCmd := exec.CommandContext(
		ctx, "security", "find-generic-password", "-s", "Claude Code-credentials", "-w",
	)
	hideWindow(keychainCmd) // no-op off Windows; kept uniform with the other probes
	out, err := keychainCmd.Output()
	if err != nil {
		return nil, false
	}
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 {
		return nil, false
	}
	return trimmed, true
}

// readClaudeCredentialsRaw returns the raw Claude credential JSON — from the
// macOS Keychain when it holds the active login, otherwise from the on-disk
// .credentials.json. (nil,false) when neither yields a credential.
//
// On macOS the active login lives in the encrypted Keychain, and an upgraded box
// can still carry a STALE ~/.claude/.credentials.json left behind by an older
// Claude Code that wrote credentials to disk. So on Darwin we PREFER the Keychain
// credential — reading the stale file instead would fingerprint the wrong account
// or raise a false expired-login banner. claudeKeychainReader is a no-op off
// Darwin (and on a Mac with no Keychain item), so Linux/Windows and file-only
// installs transparently fall through to the on-disk file.
//
// The Keychain is only consulted for the DEFAULT config dir. The macOS Keychain
// item ("Claude Code-credentials") is a single shared entry that reflects the
// default account, so when a non-default CLAUDE_CONFIG_DIR selects a side-by-side
// profile (per Claude's env-vars docs), reading the Keychain would misattribute
// that profile's quota and auth-expiry notice to the default account. For a
// non-default profile we read only its on-disk file, and report "no credential"
// when it is absent instead of guessing.
func readClaudeCredentialsRaw(ctx context.Context, base string) ([]byte, bool) {
	raw, _, ok := readClaudeCredentialsRawStamped(ctx, base)
	return raw, ok
}

// claudeCredStamp identifies the CONTENTS of the credential file without
// keeping any of them: modification time and size. Claude Code rewrites the
// file whenever it refreshes the access token, so a changed stamp is the signal
// that a token the usage probe saw expire (or answered 401) has been replaced.
// Zero for a Keychain credential, which has no file to stamp.
type claudeCredStamp struct {
	modNs int64
	size  int64
}

func (s claudeCredStamp) isZero() bool { return s.modNs == 0 && s.size == 0 }

// readClaudeCredentialsRawStamped is readClaudeCredentialsRaw plus the stamp of
// the file it read, taken from the SAME open handle so the stamp describes the
// bytes returned. No extra read: one open, one fstat.
func readClaudeCredentialsRawStamped(ctx context.Context, base string) ([]byte, claudeCredStamp, bool) {
	if usingDefaultClaudeConfigDir() {
		if raw, ok := claudeKeychainReader(ctx); ok {
			return raw, claudeCredStamp{}, true
		}
	}
	f, err := os.Open(expandHome(base, ".credentials.json"))
	if err != nil {
		return nil, claudeCredStamp{}, false
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, claudeCredStamp{}, false
	}
	stamp := claudeCredStamp{}
	if info, err := f.Stat(); err == nil {
		stamp = claudeCredStamp{modNs: info.ModTime().UnixNano(), size: info.Size()}
	}
	return raw, stamp, true
}

// usingDefaultClaudeConfigDir reports whether Claude Code is resolving to its
// default ~/.claude config dir (CLAUDE_CONFIG_DIR unset/empty) — the only case
// where the shared macOS Keychain credential is guaranteed to belong to the
// account we're inspecting.
func usingDefaultClaudeConfigDir() bool {
	return os.Getenv("CLAUDE_CONFIG_DIR") == ""
}

// claudeCredentialExpiry describes what the on-disk credential can honestly say
// about the login: the access token's expiry stamp, and whether the credential
// carries a refresh token (so Claude Code renews it without a re-login).
//
// A renewable credential's stamp is informational ONLY — the card labels it
// "(renews automatically)" and no code path may turn it into an expired verdict.
// This matches the Codex parser, which reports the access-token expiry for a
// refreshable credential and never flips authState on it.
func claudeCredentialExpiry(creds claudeOAuthCredentials) (deadlineMs int64, renewable bool) {
	oauth := creds.ClaudeAiOauth
	return oauth.ExpiresAt, oauth.RefreshToken != ""
}

// claudeCredentialsUpdatedAt is when the stored claude.ai login was last
// renewed, epoch milliseconds: the credential file's own time, but only while
// the access token in it is unexpired. The file can be rewritten without a
// working login, so its time alone proves nothing. 0 (unknown) for a Keychain
// login, which has no file to stamp.
func claudeCredentialsUpdatedAt(creds claudeOAuthCredentials, stamp claudeCredStamp, now time.Time) int64 {
	oauth := creds.ClaudeAiOauth
	if stamp.isZero() || oauth.AccessToken == "" || oauth.ExpiresAt <= now.UnixMilli() {
		return 0
	}
	return max(time.Unix(0, stamp.modNs).UnixMilli(), 0)
}

// claudeAuthNotice returns a card notice + severity when the credential ITSELF
// proves the login is unusable — an access-token-only credential (no refresh
// token) whose token has already expired, which nothing can renew.
//
// A renewable credential never produces a notice here: its stamps go stale
// whenever Claude Code has been idle, so the only trustworthy sign-out signal is
// the live `claude auth status` probe in Parse. There is deliberately no
// "expires soon" warning any more — with the refresh stamp discredited, no field
// on disk states a future re-login date, and an access token's few-hour expiry
// would fire the warning permanently.
func claudeAuthNotice(creds claudeOAuthCredentials, now time.Time) (string, string) {
	deadlineMs, renewable := claudeCredentialExpiry(creds)
	if renewable || deadlineMs <= 0 {
		return "", "" // renewable, API-key, or unexpected layout — don't guess
	}
	if !time.UnixMilli(deadlineMs).After(now) {
		return "Claude login has expired — run `claude` on the terminal computer and sign in (/login) again.", "error"
	}
	return "", ""
}

// applyClaudeAuthState publishes the auth state the CREDENTIAL supports, and
// reports whether a usable credential was found at all. Parse then lets the live
// probe override this in either direction.
func applyClaudeAuthState(usage *cliAgentUsage, creds claudeOAuthCredentials, now time.Time) bool {
	if usage == nil {
		return false
	}
	oauth := creds.ClaudeAiOauth
	if oauth.AccessToken == "" && oauth.RefreshToken == "" {
		return false
	}
	usage.Authenticated = authBoolPtr(true)
	usage.AuthState = "authenticated"
	usage.LoginExpirationState = loginExpirationNotReported
	deadlineMs, renewable := claudeCredentialExpiry(creds)
	if deadlineMs <= 0 {
		if renewable {
			usage.LoginExpirationState = loginExpirationRefreshable
		}
		return true
	}
	deadline := time.UnixMilli(deadlineMs).UTC()
	usage.LoginExpiresAt = deadline.Format(time.RFC3339)
	if renewable {
		// Renewable: report the stamp so the row is not permanently blank, but
		// leave the login authenticated past it — the next request renews it.
		usage.LoginExpirationState = loginExpirationRefreshable
		return true
	}
	usage.LoginExpirationState = loginExpirationKnown
	if !deadline.After(now) {
		usage.Authenticated = authBoolPtr(false)
		usage.AuthState = "expired"
	}
	return true
}

// claudeDeadlinePassed reports whether the published login deadline is in the
// past. Unparseable/absent stamps read as "not passed" so a formatting change
// can never manufacture an expiry.
func claudeDeadlinePassed(usage *cliAgentUsage, now time.Time) bool {
	if usage == nil || usage.LoginExpiresAt == "" {
		return false
	}
	deadline, err := time.Parse(time.RFC3339, usage.LoginExpiresAt)
	if err != nil {
		return false
	}
	return !deadline.After(now)
}

func (p claudeCodeUsageParser) Parse(home string, detected detectedCLIAgent, now time.Time) (*cliAgentUsage, bool) {
	return p.ParseContext(context.Background(), home, detected, now)
}

// ParseContext is the real implementation. Claude Code joins the small set of
// providers that perform optional bounded I/O during a refresh (see
// cliAgentUsageContextParser): the utilization probe must be able to honor the
// gather deadline rather than spend its own timeout after the budget is gone.
func (p claudeCodeUsageParser) ParseContext(ctx context.Context, home string, detected detectedCLIAgent, now time.Time) (*cliAgentUsage, bool) {
	base := claudeConfigDir(home)
	if base == "" {
		return nil, false
	}

	usage := &cliAgentUsage{
		Provider:    p.Provider(),
		Name:        firstNonEmpty(detected.Name, "Claude Code"),
		Version:     detected.Version,
		Path:        detected.Path,
		DataSource:  "rate_limit_event",
		CollectedAt: now.UTC().Format(time.RFC3339),
	}

	// Read AND decode the credential ONCE (file, or macOS Keychain), then use the
	// decoded value for the account fingerprint, the plan chip (whether there is
	// a subscription plan at all, and its code when the provider's display name
	// is unavailable — see claudePlanName), and the auth-expiry notice — one
	// shape, so those three can never disagree.
	credentialFound := false
	credentialUsable := false
	// Whether the notice on the card was authored from the credential's own
	// expiry. Only that notice may be withdrawn by a definite signed-in probe —
	// a notice from any other source is not this block's to clear.
	authNoticeApplied := false
	// The utilization probe needs the same access token this block already
	// decoded. Carrying it forward is not a micro-optimization: on macOS
	// readClaudeCredentialsRaw shells out to `security` under a 3s timeout, and
	// the providers in GatherCLIAgentUsageOnly share ONE 10s context serially —
	// a second spawn here could push this parser past the whole budget and drop
	// every provider ordered after it from the signed refresh.
	oauthAccessToken := ""
	// The account the rate-limit cache is scoped to as of THIS credential read,
	// carried to the probe below so its locked 429/merge guards judge an allowed
	// write target that is at-or-older than the token they are judging. Sampled
	// here and not at the probe because the whole remaining scan runs in between:
	// a `/login` to another account plus a writer re-scoping the snapshot in that
	// gap would otherwise let the probe name the NEW account as an allowed target
	// while still speaking for this one, and the merge would clear the new
	// account's fresh buckets as a transition away from it. See
	// claudeUsageProbeIdentity.scope. One small local JSON read, of the same file
	// this parser loads a few lines further down.
	cacheScopeAtCredentialRead := claudeRateLimitCacheScope()
	// Claude Code's own config (~/.claude.json, or $CLAUDE_CONFIG_DIR's), read
	// ONCE for the whole gather (claudeDotJSONFactsFor caches it by stamp): the
	// plan chip's display name, the account label, the signed-in account a
	// window set is bound to, and Claude Code's own cached usage reply. Display
	// evidence only — never a fingerprint or a cache scope.
	//
	// Sampled HERE, before the credential read, for the scope's reason: the
	// account it names is carried to the probe as the account the reply's
	// window set describes, so it must never be able to name a login NEWER than
	// the token the request carries (claudeUsageProbeIdentity.accountUUID).
	dot := claudeDotJSONFactsFor(home)
	// The token's expiry and the credential file's stamp travel to the probe
	// with the token, so it can refuse to send one it can see has expired and
	// notice when Claude Code has rewritten it — from this same read.
	oauthExpiresAtMs := int64(0)
	credStamp := claudeCredStamp{}
	if raw, stamp, ok := readClaudeCredentialsRawStamped(ctx, base); ok {
		credentialFound = true
		credStamp = stamp
		creds := claudeOAuthCredentials{}
		if json.Unmarshal(raw, &creds) == nil {
			credentialUsable = applyClaudeAuthState(usage, creds, now)
			usage.Account = creds.claudeCredentialAccount()
			// The plan belongs to a subscription login, so a credential without
			// one reports none — however the shared dotfile names a plan.
			if creds.hasSubscriptionLogin() {
				usage.Plan = claudePlanName(dot.planDisplayName, creds.ClaudeAiOauth.SubscriptionType)
			}
			oauthAccessToken = creds.ClaudeAiOauth.AccessToken
			oauthExpiresAtMs = creds.ClaudeAiOauth.ExpiresAt
			usage.CredentialsUpdatedAt = claudeCredentialsUpdatedAt(creds, stamp, now)

			// Auth notice for a credential that cannot renew itself. Chat-direct
			// Claude spawns `claude --output-format stream-json` with env
			// credentials stripped (claude_auth_detect.go) so it MUST use the
			// claude.ai subscription login — an unusable one stalls the session on
			// a `/login` it can't show headlessly. Surface it in this regular usage
			// scan so the dashboard prompts a re-login first. A definite signed-in
			// probe below withdraws it; only a lapsed NON-renewable credential can
			// raise it, so a renewable login going idle never does.
			if notice, severity := claudeAuthNotice(creds, now); notice != "" {
				usage.Notice = notice
				usage.NoticeSeverity = severity
				authNoticeApplied = true
			}
		}
	}

	// The account from .credentials.json is the ONLY identity used for scoping —
	// it is stable per config dir. Everything downstream (the published/dedup
	// fingerprint AND the rate-limit cache read) uses this one identity so they
	// can never disagree.
	credsAccount := usage.Account

	// .credentials.json carries only the OAuth token object, so the account
	// above is almost always empty. The signed-in email lives in ~/.claude.json's
	// oauthAccount block — surface it as the card's DISPLAY label so the account
	// line shows like Codex's, exactly the same feature the ticket asked for.
	//
	// DISPLAY ONLY — never a fingerprint, and never used to scope/gate the cached
	// metrics. Claude's status-line/stream telemetry does NOT include the session's
	// authenticated account (anthropics/claude-code#17909), and ~/.claude.json is a
	// single shared file any concurrent session rewrites on `/login`. So there is
	// no reliable way to tie a captured window to a specific account: reading the
	// dotfile at capture time can stamp one session's usage with another session's
	// login. We therefore treat the email as "the account currently signed in on
	// this device" and leave the metrics DEVICE-scoped (the credential-only
	// fingerprint is empty for claude.ai, so gatherCLIAgentUsage device-scopes it).
	// In the common single-account case the label and the device's own captures
	// agree; in the rare concurrent/just-switched multi-account case the label may
	// momentarily lead the cached numbers until the next capture — a bounded,
	// self-healing display skew, not a cross-account data leak (the metrics are
	// this device's own usage regardless of which email is shown).
	if usage.Account == "" {
		usage.Account = firstNonEmpty(dot.email, dot.displayName) // label only
	}

	// One identity for publish + dedup + cache scope: the credential account.
	// Empty for the common claude.ai login, in which case gatherCLIAgentUsage
	// device-scopes the fingerprint and the cache read is unscoped ("") — matching
	// what the status-line hook / stream-capture wrote.
	usage.AccountFingerprint = fingerprintAccount(p.Provider(), credsAccount)
	// A run that stayed under quota leaves only usage-less heartbeats behind, and
	// those deliberately cannot advance the cached observation — so a device that
	// never renders Claude's interactive status line would report the same
	// `latestObservedAt` forever. Spend one bounded probe when the reading has
	// aged past the staleness TTL (or when a user-initiated refresh forced it),
	// and re-read ONLY when it actually wrote something.
	//
	// Freshness is asked PER DISPLAYED ROW (stalestClaudeRowObservation), not as
	// "the newest reading anywhere": the status-line hook refreshes only
	// five_hour/seven_day, so a scalar newest-anything lets frequent interactive
	// renders report the card as fresh while the weekly-split or Fable row sits at
	// an hours-old reading. Rows that were never observed, and rows our own probe
	// has already shown it cannot supply, are excluded there so this can never
	// become a per-gather probe loop.
	// Sampled BEFORE the load, and handed down: the startup replay runs on its own
	// goroutine and can persist a covering reading — clearing the debt in the same
	// write — between this load and the seed inside refreshClaudeUsageIfStaleFrom. A
	// generation sampled inside the seed already includes such a refresh, so nothing
	// would report that the view below is superseded, and this gather would publish
	// the pre-replay reading for the whole staleness TTL.
	generation := claudeUsageProbe.refreshGeneration()
	// A dual-channel hook's newer readings join the own cache first, so the
	// generation published below versions the rows this view selects; the
	// commit is discovered by observeCLIUsageGeneration like any other.
	importPinnedClaudeObservations(usage.AccountFingerprint)
	// The view reads Claude Code's config through os.UserHomeDir(); the rows
	// published below must describe the SAME account the plan and label above
	// were read for, so this gather's read replaces it. One file in production,
	// where `home` is that directory.
	view := loadMergedClaudeRateLimitView(usage.AccountFingerprint)
	view.dot = dot
	// A credential rewrite the run-debt schedule is waiting on (an expired token
	// or a 401) makes its pending rung due now rather than at the age backoff.
	nudgeClaudeCredentialChanged(credStamp)
	if refreshClaudeUsageIfStaleAs(ctx, generation, now, claudeSnapshotFreshness(view, now), claudeUsageProbeIdentity{
		token:       oauthAccessToken,
		fingerprint: usage.AccountFingerprint,
		scope:       cacheScopeAtCredentialRead,
		scopePinned: true,
		accountUUID: dot.accountUUID,
		orgUUID:     dot.orgUUID,
		expiresAtMs: oauthExpiresAtMs,
		credStamp:   credStamp,
	}) {
		view = loadMergedClaudeRateLimitView(usage.AccountFingerprint)
		view.dot = dot
	}
	// Again once the gather's seed may have restored a persisted wait and
	// re-armed its rung: in a fresh process the call above finds no wait to
	// compare against, so a credential rewritten before the restart would
	// otherwise leave that rung standing until its time. A no-op when the call
	// above already claimed this stamp's nudge.
	nudgeClaudeCredentialChanged(credStamp)
	// The rows of the account's reported window set when one is known, today's
	// three otherwise (claudeCodeMetricsFromView). The receipt and /auth/token
	// carry whatever this returns: no new field, only rows within the receipt's
	// existing bounds.
	usage.Metrics = claudeCodeMetricsFromView(view, now)
	// The generation these rows were read from, signed in the receipt so the
	// backend records which Claude commit it applied. A generation this read is
	// the first to see — a status-line hook commit from another process — is
	// reserved for the receipt inside a signed refresh, and hinted otherwise
	// (cliagent_usage_propagate.go). Reading it changes no value, observation
	// time or probe decision above.
	usage.UsageGeneration = view.generation
	observeCLIUsageGeneration(ctx, p.Provider(), view.generation)
	// `claude auth status --json` is the only authoritative signal, so it decides
	// in BOTH directions. It previously could not clear a credential-derived
	// "expired" (`else if usage.AuthState != "expired"`), which is exactly the
	// state a stale-but-valid credential produces — a definite loggedIn:true was
	// discarded, the card read "Login expired", and the error notice blanked
	// every usage bar below it.
	if loggedIn, known := claudeAuthStatusProbe(ctx, detected.Path); known {
		if !loggedIn {
			usage.Authenticated = authBoolPtr(false)
			usage.AuthState = "missing"
			usage.LoginExpiresAt = ""
			usage.LoginExpirationState = loginExpirationNotReported
			usage.Notice = "Claude is not signed in on this computer — run `claude` and sign in (/login) on the terminal computer."
			usage.NoticeSeverity = "error"
		} else {
			usage.Authenticated = authBoolPtr(true)
			usage.AuthState = "authenticated"
			if authNoticeApplied {
				// The credential's own expiry notice described a session the
				// probe just proved is live. Drop it — leaving it would keep the
				// card's "Login expired" chip and (below) blank the metrics.
				usage.Notice = ""
				usage.NoticeSeverity = ""
			}
			if usage.LoginExpirationState == loginExpirationKnown && claudeDeadlinePassed(usage, now) {
				// An access-token-only credential whose stamp has lapsed, on a
				// session the probe says is live: the file is behind the CLI, not
				// the CLI behind the file. Publishing the passed stamp would let
				// the card re-derive "Expired" from a date the probe just
				// contradicted, so report no deadline instead of a wrong one.
				usage.LoginExpiresAt = ""
				usage.LoginExpirationState = loginExpirationNotReported
			}
		}
	} else if !credentialUsable && (credentialFound || strings.TrimSpace(detected.Path) != "") {
		usage.Authenticated = authBoolPtr(false)
		usage.AuthState = "missing"
		usage.LoginExpiresAt = ""
		usage.LoginExpirationState = loginExpirationNotReported
		usage.Notice = "Claude credentials are unavailable on this computer — run `claude` and sign in (/login) on the terminal computer."
		usage.NoticeSeverity = "error"
	}
	if usage.NoticeSeverity == "error" {
		usage.Metrics = utilizationMetricsUnknown(usage.Metrics)
	}

	return usage, true
}

// claudeConfigDir resolves the Claude config dir using the same precedence Parse
// uses (CLAUDE_CONFIG_DIR override, then ~/.claude). Empty when neither resolves.
func claudeConfigDir(home string) string {
	return firstNonEmpty(os.Getenv("CLAUDE_CONFIG_DIR"), expandHome(home, ".claude"))
}

// claudeDotJSONPath resolves Claude Code's main config file, ~/.claude.json. It
// sits at the HOME root next to the ~/.claude dir, NOT inside it — but when
// CLAUDE_CONFIG_DIR selects a side-by-side profile, .claude.json moves into
// that dir alongside .credentials.json. Empty when neither resolves.
func claudeDotJSONPath(home string) string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return expandHome(dir, ".claude.json")
	}
	return expandHome(home, ".claude.json")
}

// claudeDotJSONFacts is what one read of ~/.claude.json says about the login it
// currently holds, or the zero value when the file is absent, unparseable or
// unhydrated. Used ONLY for DISPLAY — the card's account label (email
// preferred, display name as a fallback), the plan chip — and as EVIDENCE about
// the account's window set: never as a fingerprint. ~/.claude.json is shared
// and mutable (any session's `/login` rewrites it), so it must not scope the
// cache or drive cross-device dedup; Parse fingerprints by the stable credential
// account instead.
type claudeDotJSONFacts struct {
	email       string
	displayName string
	// planDisplayName is oauthAccount.planDisplayName, "" unless it passes
	// claudePlanDisplayNamePattern.
	planDisplayName string
	accountUUID     string
	orgUUID         string
	// usageWindows is the window set Claude Code's own cached usage reply
	// reports (claudeDotJSONUsageWindows), or nil.
	usageWindows *claudeWindowSet
}

// claudeDotJSONMaxBytes bounds the read. The file is ~100 KB on a busy profile
// (it keeps per-project state); anything near this is not Claude Code's config,
// and reads as absent rather than being loaded whole every gather.
const claudeDotJSONMaxBytes = 32 << 20

// claudeDotJSONCache keeps the last parse, keyed by path and the file's stamp.
// The parser, the probe's account sample and every freshness check read this
// file, and it is large; with the stamp unchanged they share one parse, so a
// gather reads it at most once. A rewrite changes the stamp — Claude Code
// rewrites the file whenever it changes it — and the next read parses afresh.
var claudeDotJSONCache struct {
	mu    sync.Mutex
	path  string
	stamp claudeCredStamp
	facts claudeDotJSONFacts
}

// resetClaudeDotJSONCache forgets the cached parse — for a test that rewrites
// the file faster than its stamp can move.
func resetClaudeDotJSONCache() {
	claudeDotJSONCache.mu.Lock()
	claudeDotJSONCache.path, claudeDotJSONCache.stamp, claudeDotJSONCache.facts = "", claudeCredStamp{}, claudeDotJSONFacts{}
	claudeDotJSONCache.mu.Unlock()
}

// claudeCurrentDotJSONFacts is claudeDotJSONFactsFor the user's home, for the
// callers that do not carry one (the probe, the freshness checks).
func claudeCurrentDotJSONFacts() claudeDotJSONFacts {
	home, _ := os.UserHomeDir()
	return claudeDotJSONFactsFor(home)
}

// claudeDotJSONFactsFor reads the facts from the config file claudeDotJSONPath
// resolves for `home` — $CLAUDE_CONFIG_DIR/.claude.json when that override is
// set — through the stamp cache above. Never an error: an absent file, or one
// this process has never managed to read, is the zero value.
//
// A file that EXISTS but cannot be read or parsed right now keeps the last
// good parse of the same path. Claude Code rewrites this file all the time, and
// a read landing mid-write (or meeting a Windows sharing violation) is a
// transient fact about the read, not about the account: dropping to the zero
// value would flip the plan chip to the credential's code — and the window set
// to none — for that one gather, churning the published snapshot twice. The
// stale stamp stays recorded, so the next read retries the parse.
func claudeDotJSONFactsFor(home string) claudeDotJSONFacts {
	path := claudeDotJSONPath(home)
	if path == "" {
		return claudeDotJSONFacts{}
	}
	info, err := os.Stat(path)
	if err != nil {
		return claudeDotJSONFacts{}
	}
	stamp := claudeCredStamp{modNs: info.ModTime().UnixNano(), size: info.Size()}
	claudeDotJSONCache.mu.Lock()
	cachedPath, cached := claudeDotJSONCache.path, claudeDotJSONCache.facts
	if cachedPath == path && claudeDotJSONCache.stamp == stamp {
		claudeDotJSONCache.mu.Unlock()
		return cached
	}
	claudeDotJSONCache.mu.Unlock()

	facts, readStamp, ok := readClaudeDotJSONFacts(path)
	if !ok {
		if cachedPath == path {
			return cached
		}
		return claudeDotJSONFacts{}
	}
	claudeDotJSONCache.mu.Lock()
	claudeDotJSONCache.path, claudeDotJSONCache.stamp, claudeDotJSONCache.facts = path, readStamp, facts
	claudeDotJSONCache.mu.Unlock()
	return facts
}

// readClaudeDotJSONFacts parses the file, reporting the stamp of the handle the
// bytes came from so the cache keys the parse to exactly what was read. The
// handle is closed before this returns: Claude Code replaces the file while it
// runs, and on Windows an open handle can make that replace fail.
func readClaudeDotJSONFacts(path string) (claudeDotJSONFacts, claudeCredStamp, bool) {
	f, err := os.Open(path)
	if err != nil {
		return claudeDotJSONFacts{}, claudeCredStamp{}, false
	}
	stamp := claudeCredStamp{}
	if info, err := f.Stat(); err == nil {
		stamp = claudeCredStamp{modNs: info.ModTime().UnixNano(), size: info.Size()}
	}
	raw, err := io.ReadAll(io.LimitReader(f, claudeDotJSONMaxBytes+1))
	_ = f.Close()
	if err != nil || len(raw) > claudeDotJSONMaxBytes {
		return claudeDotJSONFacts{}, claudeCredStamp{}, false
	}
	cfg := claudeDotJSON{}
	if json.Unmarshal(raw, &cfg) != nil {
		return claudeDotJSONFacts{}, claudeCredStamp{}, false
	}
	account := strings.TrimSpace(string(cfg.OAuthAccount.AccountUUID))
	org := strings.TrimSpace(string(cfg.OAuthAccount.OrganizationUUID))
	facts := claudeDotJSONFacts{
		email:        cfg.OAuthAccount.EmailAddress,
		displayName:  cfg.OAuthAccount.DisplayName,
		accountUUID:  account,
		orgUUID:      org,
		usageWindows: claudeDotJSONUsageWindows(cfg.CachedUsageUtilization, account, org),
	}
	if name := string(cfg.OAuthAccount.PlanDisplayName); claudePlanDisplayNamePattern.MatchString(name) {
		facts.planDisplayName = name
	}
	return facts, stamp, true
}

// claudeDotJSONUsageWindows is the window set in Claude Code's own cached copy
// of the usage reply (`cachedUsageUtilization`), or nil.
//
// Why it is read at all: an agent that cannot probe — offline mode, the
// `disable_claude_usage_probe` opt-out, an expired credential, or simply not
// probed since its upgrade — would otherwise never learn the account's window
// set and keep publishing the previous plan's rows (an Ultra account's
// five-hour window). Claude Code refreshes this copy whenever it shows usage,
// so it costs no request and works offline.
//
// For the WINDOW SET only. Its values never become readings: they keep the
// provenance, freshness and generation rules of the writers that own them, and
// a second, unversioned source of numbers would undo all three. The set is
// derived exactly as the probe derives its own (claudeUsageReplyWindows — the
// same ids, the same rows), stamped at `fetchedAtMs`, and only when the copy
// belongs to the account signed in now: its `accountUuid` must equal the
// config's oauthAccount.accountUuid, both present. Absent, malformed, another
// account's, or a field whose type changed: ignored silently — never an error,
// and never a reason the receipt could fail. Re-read every gather (through the
// stamp cache), never persisted: a probe set persisted later with a newer
// instant supersedes it (claudeEffectiveWindowSet).
func claudeDotJSONUsageWindows(raw json.RawMessage, accountUUID, orgUUID string) *claudeWindowSet {
	if len(raw) == 0 || accountUUID == "" {
		return nil
	}
	var cached struct {
		FetchedAtMs json.RawMessage   `json:"fetchedAtMs"`
		AccountUUID claudeLooseString `json:"accountUuid"`
		Utilization json.RawMessage   `json:"utilization"`
	}
	if json.Unmarshal(raw, &cached) != nil ||
		strings.TrimSpace(string(cached.AccountUUID)) != accountUUID ||
		len(cached.Utilization) == 0 || len(cached.Utilization) > claudeUsageProbeMaxBody {
		return nil
	}
	var fetchedAt float64
	if json.Unmarshal(cached.FetchedAtMs, &fetchedAt) != nil || fetchedAt <= 0 {
		return nil
	}
	var decoded claudeUsageProbeResponse
	if json.Unmarshal(cached.Utilization, &decoded) != nil {
		return nil
	}
	_, set := claudeUsageReplyWindows(decoded, int64(fetchedAt))
	if set != nil {
		// The copy carries no organization of its own, but Claude Code clears it
		// on every login (an organization switch included), so the one present
		// was fetched for the login the config names now.
		set.Account, set.Org = claudeAccountRef(accountUUID), claudeOrgRef(orgUUID)
	}
	return set
}

// claudeEnvAuthActive reports whether the ACTIVE credential for this Claude
// session is an env credential rather than the stored /login — i.e. whether the
// captured rate_limits belong to a different account than the ~/.claude.json
// oauthAccount and must therefore NOT be scoped to it.
//
// This is only meaningful where the current process IS the Claude session — the
// status-line hook, which Claude Code spawns as a child of the session and which
// therefore inherits that session's environment. The daemon paths (Parse /
// gather, and the stream-capture in captureClaudeRateLimitLine) deliberately do
// NOT consult this: the daemon's env reflects the shell it was launched from,
// not the driver-launched sessions it parses, and those sessions strip these
// vars — so treating a stray daemon-shell key as "this account is env-auth"
// would wrongly blank the stored subscription account.
//
// Presence of the env var is NOT sufficient — it must actually WIN Claude's
// authentication precedence (https://code.claude.com/docs/en/authentication),
// which ranks credentials above the stored /login (#6) as:
//   - #1 cloud / alternate provider selectors (see env-vars reference) — routes
//     inference off the first-party subscription: BEDROCK, VERTEX, FOUNDRY,
//     ANTHROPIC_AWS (Claude Platform on AWS), and MANTLE (Bedrock Mantle).
//   - #2 ANTHROPIC_AUTH_TOKEN — always wins when set (bearer token, no approval).
//   - #3 ANTHROPIC_API_KEY — wins only ONCE APPROVED. In interactive mode (the
//     only mode that renders a status line) the user is prompted once to
//     approve/decline and the choice is remembered in .claude.json's
//     customApiKeyResponses. A present-but-declined (or not-yet-approved) key is
//     ignored and Claude keeps billing the subscription — so those rate_limits
//     DO belong to the oauthAccount and must stay scoped to it.
//   - #5 CLAUDE_CODE_OAUTH_TOKEN — a long-lived subscription token (claude
//     setup-token) that may belong to a DIFFERENT account than the stored
//     /login, and still emits subscription rate_limits — so it too must unscope.
//
// #4 apiKeyHelper is deliberately not handled: it lives in settings.json rather
// than the environment, and it supplies an API-key credential (Console/API
// billing) which does not emit the subscription 5h/weekly rate_limits this
// capture path records — so there is nothing to misattribute.
func claudeEnvAuthActive() bool {
	// #1 cloud / alternate provider selection. Every CLAUDE_CODE_USE_* provider
	// selector from https://code.claude.com/docs/en/env-vars must be covered so
	// provider-session rate_limits never merge into the stored /login card.
	if os.Getenv("CLAUDE_CODE_USE_BEDROCK") != "" ||
		os.Getenv("CLAUDE_CODE_USE_VERTEX") != "" ||
		os.Getenv("CLAUDE_CODE_USE_FOUNDRY") != "" ||
		os.Getenv("CLAUDE_CODE_USE_ANTHROPIC_AWS") != "" ||
		os.Getenv("CLAUDE_CODE_USE_MANTLE") != "" {
		return true
	}
	// #2 bearer token, and #5 long-lived OAuth token: both outrank the stored
	// /login unconditionally when set.
	if os.Getenv("ANTHROPIC_AUTH_TOKEN") != "" || os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") != "" {
		return true
	}
	// #3 API key: active only once approved.
	key := os.Getenv("ANTHROPIC_API_KEY")
	if key == "" {
		return false
	}
	home, _ := os.UserHomeDir()
	return claudeApiKeyApproved(home, key)
}

// claudeApiKeyApproved reports whether the given ANTHROPIC_API_KEY has been
// approved as the active credential, per ~/.claude.json's customApiKeyResponses
// (whose entries are the key's last 20 characters — the form Claude Code
// persists). Returns false when the file/field is absent or the key isn't listed
// as approved: the safe default is to keep attributing to the stored /login so a
// declined or not-yet-approved key never blanks real subscription usage.
func claudeApiKeyApproved(home, key string) bool {
	path := claudeDotJSONPath(home)
	if path == "" {
		return false
	}
	cfg := claudeDotJSON{}
	if !readJSONFile(path, &cfg) {
		return false
	}
	// Claude stores key.slice(-20): the last 20 chars, or the whole key if shorter.
	suffix := key
	if len(key) > 20 {
		suffix = key[len(key)-20:]
	}
	for _, approved := range cfg.CustomApiKeyResponses.Approved {
		if approved == suffix {
			return true
		}
	}
	return false
}

// currentClaudeAccountFingerprint returns the fingerprint used to SCOPE the
// on-disk rate-limit cache to the account that produced a capture. It reads ONLY
// the stable, per-config-dir credential (email/account/organization) — never the
// shared ~/.claude.json oauthAccount.
//
// Why not fall back to ~/.claude.json here (unlike Parse's display/dedup path):
// this feeds the LIVE writers — the status-line hook (called on every render)
// and the stream-capture — and ~/.claude.json is a single shared file that any
// interactive session rewrites on `/login`. Scoping a live capture by it would
// let a concurrent `/login` in a second session misattribute the first session's
// rate limits to the newly written account, and mergeClaudeRateLimitCache drops
// the prior account's buckets on that fingerprint flip. The credential is stable
// per config dir and can't be swapped out mid-render.
//
// Returns "" when the credential carries no account — the common claude.ai
// login. The cache is then unscoped, matching the behavior before this feature;
// Parse reads it with the same "" so the windows still display.
func currentClaudeAccountFingerprint() string {
	fingerprint, _ := currentClaudeAccountFingerprintResolved()
	return fingerprint
}

// currentClaudeAccountFingerprintResolved is currentClaudeAccountFingerprint
// plus whether the credential was actually read and parsed. Only then is an
// empty fingerprint the accountless claude.ai login rather than a credential
// read that transiently failed; both otherwise resolve to the same "".
func currentClaudeAccountFingerprintResolved() (fingerprint string, resolved bool) {
	home, _ := os.UserHomeDir()
	base := claudeConfigDir(home)
	if base == "" {
		return "", false
	}
	account := ""
	if raw, ok := readClaudeCredentialsRaw(context.Background(), base); ok {
		creds := claudeOAuthCredentials{}
		if json.Unmarshal(raw, &creds) == nil {
			account, resolved = creds.claudeCredentialAccount(), true
		}
	}
	return fingerprintAccount("claudeCode", account), resolved
}
