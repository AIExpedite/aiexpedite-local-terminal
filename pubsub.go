// File: pubsub.go
package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/rand"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"

	"cloud.google.com/go/pubsub/v2"
	"github.com/getlantern/systray"
	"golang.org/x/mod/semver"
	"golang.org/x/oauth2"
	"golang.org/x/time/rate"
	"google.golang.org/api/option"
)

/* --------------------------------------------------------------------------
   Console Color Output
   -------------------------------------------------------------------------- */

// ANSI color codes for console output
const (
	colorReset   = "\033[0m"
	colorCyan    = "\033[36m" // Received commands
	colorGreen   = "\033[32m" // Success output
	colorYellow  = "\033[33m" // Warnings
	colorRed     = "\033[31m" // Errors
	colorMagenta = "\033[35m" // System messages
	colorBlue    = "\033[34m" // Info/metadata
)

const (
	maxPubSubCommandMessageBytes = 1024 * 1024
	maxPubSubCatalogMessageBytes = maxOIDCTokenResponseBytes
)

// colorPrefix wraps a prefix with color codes for console output
func colorPrefix(prefix, color string) string {
	return color + prefix + colorReset
}

/* --------------------------------------------------------------------------
   Sensitive Data Redaction
   -------------------------------------------------------------------------- */

var (
	// Compiled regex patterns for sensitive data detection
	sensitivePatterns     []*regexp.Regexp
	sensitivePatternsOnce sync.Once

	// urlCredentialPattern matches the whole userinfo of any `scheme://...@`
	// URL: `user:secret`, a bare token (`https://<PAT>@github.com`), an empty
	// user (`https://:token@`), and a secret containing `@` (greedy to the last
	// `@` of the authority). Seen in database connection strings and in git
	// remotes echoed by a native program's stderr (`fatal: unable to access
	// 'https://x:tok@...'`). It stops at whitespace and `/`: neither can appear
	// unencoded in a URL's userinfo, and stopping there keeps a match from
	// running across lines or into a path. A credential-free URL is unchanged.
	urlCredentialPattern = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.\-]*)://[^\s/]+@`)
)

// initSensitivePatterns compiles regex patterns once
func initSensitivePatterns() {
	sensitivePatternsOnce.Do(func() {
		patterns := []string{
			// Passwords in various formats
			`(?i)(password|passwd|pwd)\s*[=:]\s*\S+`,
			`(?i)(-p|--password)\s+\S+`,
			// API keys, tokens, secrets
			`(?i)(token|api_key|apikey|api-key|secret|secret_key|secretkey|auth_key|authkey)\s*[=:]\s*\S+`,
			// Bearer tokens
			`(?i)Bearer\s+[A-Za-z0-9\-_.~+/]+=*`,
			// AWS credentials
			`(?i)(aws_access_key_id|aws_secret_access_key|aws_session_token)\s*[=:]\s*\S+`,
			`AKIA[0-9A-Z]{16}`, // AWS Access Key ID pattern
			// Private keys
			`(?i)-----BEGIN\s+(RSA\s+)?PRIVATE\s+KEY-----`,
			// GitHub tokens
			`gh[pousr]_[A-Za-z0-9_]{36,}`,
			// Generic secrets in JSON
			`(?i)"(password|secret|token|api_key|apikey)":\s*"[^"]+`,
		}

		sensitivePatterns = make([]*regexp.Regexp, 0, len(patterns))
		for _, p := range patterns {
			if re, err := regexp.Compile(p); err == nil {
				sensitivePatterns = append(sensitivePatterns, re)
			}
		}
	})
}

// redactSensitiveData replaces sensitive patterns in a string with [REDACTED]
func redactSensitiveData(s string) string {
	initSensitivePatterns()

	// Applied on its own, before the generic replacer below, which would cut a
	// match at its first `:` and lose the scheme.
	result := urlCredentialPattern.ReplaceAllString(s, "${1}://[REDACTED]@")
	for _, re := range sensitivePatterns {
		result = re.ReplaceAllStringFunc(result, func(match string) string {
			// For patterns like "password=xxx", keep the key visible
			if idx := strings.IndexAny(match, "=:"); idx != -1 {
				return match[:idx+1] + "[REDACTED]"
			}
			// For patterns like "Bearer xxx", keep the prefix
			if strings.HasPrefix(strings.ToLower(match), "bearer ") {
				return "Bearer [REDACTED]"
			}
			return "[REDACTED]"
		})
	}
	return result
}

// redactArgs redacts sensitive data from command arguments
func redactArgs(args []string) []string {
	result := make([]string, len(args))
	for i, arg := range args {
		result[i] = redactSensitiveData(arg)
	}
	return result
}

// redactCommandForLog creates a safe string for logging a command
func redactCommandForLog(cmd string, args []string) string {
	return redactSensitiveData(cmd) + " " + strings.Join(redactArgs(args), " ")
}

// makeRejectionResult builds the resultMsg sent back to the backend when a
// command is refused (allowlist deny, stale, rate-limit, unauthorized). The
// backend's persistRejection() reads command/args/cwd off this message and
// writes to workspace/{id}/rejected_terminal_commands. Without echoing
// command/args here every captured rejection is "we denied something for
// some reason" — diagnostically useless, exactly what 108 prod records
// looked like before this fix.
//
// Command and args are passed through redactSensitiveData/redactArgs so
// secrets the LLM put on the command line (Bearer tokens, passwords in
// connection strings, *_TOKEN env vars) are scrubbed before they hit
// Firestore.
//
// Cwd carries the requested cwd from the inbound command — for rejections
// the command never ran, so the post-execution `getTrackedCwd()` value
// would either be empty or describe an unrelated previous session.
func makeRejectionResult(cmd commandMsg, agentID, status, reason, output string) resultMsg {
	res := resultMsg{
		ID:              cmd.ID,
		WorkspaceID:     cmd.WorkspaceID,
		UID:             cmd.UID,
		AgentID:         agentID,
		Output:          output,
		Status:          status,
		Ts:              time.Now().UnixMilli(),
		Version:         Version,
		Cwd:             cmd.Cwd,
		Command:         redactSensitiveData(cmd.Command),
		Args:            redactRejectionArgs(cmd),
		RejectionReason: reason,
		BootID:          agentBootID,
	}
	// Session-routed commands need Type/SessionID set so the backend can
	// correlate the rejection with the session document. The rejection Type
	// is derived from cmd.Type so codex_appserver_* / grok_acp_* rejections
	// (allowlist deny / stale / rate-limited / signature failure) come back
	// labeled with their family-specific error type rather than the generic
	// session_error — each orchestrator-side protocol handler can then route
	// them without having to special-case SessionID prefixes.
	if cmd.Type != "" && cmd.SessionID != "" {
		res.Type = rejectionResultType(cmd.Type)
		res.SessionID = cmd.SessionID
	}
	// A refused effort change answers as its own settings result, never as the
	// kind's error frame: the backend reads a session's error frame as the
	// session failing, and a change the device never ran must not end it.
	if isSessionSettingsCommand(cmd.Type) {
		res.EffortChange = rejectedEffortChange(cmd)
	}
	return res
}

// redactRejectionArgs scrubs cmd.Args before they land in the rejected-command
// record. The generic per-arg redactSensitiveData regex catches inline
// secrets (`--api-key=xai-…`, bearer tokens, etc.) but cannot see across two
// adjacent argv tokens — for `--api-key xai-…` the secret sits in the next
// arg as a bare value that matches no pattern, so the key would otherwise be
// persisted to the rejected-command record even though the approval-dialog
// path already redacts it via redactGrokACPArgsForLog. Route grok_acp_start
// rejections through the same family-specific masker so the dialog and
// rejection paths agree; everything else falls back to redactArgs.
//
// A WhatsApp command's one argument (whatsapp_commands.go) is the person's
// own data — a confirmed message and its chat, a phone number, the browser's
// pairing key — which no pattern-based redaction can tell apart, so none of
// it is echoed. The command name still is.
func redactRejectionArgs(cmd commandMsg) []string {
	if cmd.Type == "grok_acp_start" {
		return redactGrokACPArgsForLog(cmd.Args)
	}
	if isWhatsAppCommand(cmd.Command) {
		return []string{}
	}
	return redactArgs(cmd.Args)
}

// rejectionResultType maps an inbound command Type to the result Type used
// when the command is rejected. Centralised so adding a new family of
// interactive commands only requires updating one switch.
func rejectionResultType(cmdType string) string {
	// Before the kind checks: a settings command answers as its own result.
	if isSessionSettingsCommand(cmdType) {
		return cmdType + sessionSettingsResultSuffix
	}
	if isCodexAppServerCommand(cmdType) {
		return "codex_appserver_error"
	}
	if isGrokACPCommand(cmdType) {
		return "grok_acp_error"
	}
	if p := acpDriverProfileForCommand(cmdType); p != nil {
		return p.resultTypes.Error
	}
	if isClaudeNativeCommand(cmdType) {
		return "claude_native_error"
	}
	if isAntigravityNativeCommand(cmdType) {
		return "antigravity_native_error"
	}
	if isOpenCodeNativeCommand(cmdType) {
		return "opencode_native_error"
	}
	if isMuseCodeNativeCommand(cmdType) {
		return museCodeNativeSpec.frameType("error")
	}
	return "session_error"
}

/* --------------------------------------------------------------------------
   Command Staleness Check
   -------------------------------------------------------------------------- */

// maxCommandAgeSec is the maximum age (in seconds) a command can have before
// being rejected as stale. This prevents processing old queued commands when
// the terminal reconnects after being offline.
const maxCommandAgeSec = 60 // 1 minute

// isCommandStale checks if a command's timestamp is older than maxCommandAgeSec.
// Also rejects commands with future-dated timestamps (clock skew > 60 s) to
// prevent an attacker from bypassing the staleness check with a far-future ts.
func isCommandStale(cmdTs int64) bool {
	return isCommandStaleAfter(cmdTs, maxCommandAgeSec, maxCommandAgeSec)
}

// isCommandStaleAfter is isCommandStale with the windows the command's own
// protocol defines, bounding age and future skew INDEPENDENTLY.
//
// Follow-up deliveries carry a 120 s attempt window, so the generic 60 s age
// gate would Ack them as "stale" before the handler could emit the
// `relay_turn_ack` / `relay_follow_up_ack` the broker waits on, leaving the
// message stuck until the broker's own deadline. They keep a bounded window
// (commandMaxAgeSec) rather than no window at all.
//
// Widening the age allowance must NOT widen the future-skew allowance with
// it. The follow-up fences (fenceReason / followUpTurnExpired) read the
// device clock against the signed ts plus the attempt window, so admitting a
// ts up to 135 s in the device's future would let the original delivery run
// that much past the broker's real attempt window — after the broker had
// expired it and queued a replacement, delivering the person's message twice.
// The future bound therefore stays at the clock skew each protocol tolerates
// (commandMaxFutureSkewSec), never the age window.
func isCommandStaleAfter(cmdTs int64, maxAgeSec, maxFutureSkewSec int) bool {
	if cmdTs == 0 {
		return false // No timestamp - allow for backwards compatibility
	}
	now := time.Now().UnixMilli()
	ageMs := now - cmdTs
	// Reject if too old OR if too far in the future (abnormal clock skew)
	return ageMs > int64(maxAgeSec)*1000 || ageMs < -int64(maxFutureSkewSec)*1000
}

// pubsubReceiveBusy counts the sub.Receive callbacks running right now, and
// pubsubReceiveSlots is the configured MaxOutstandingMessages they share. A
// stale rejection reports both, so "every slot was busy" (delivery queued
// behind long handlers) can be told apart from "offline or idle" without
// device logs. A snapshot at the moment of refusal, not at the moment delivery
// lagged, and it includes the rejecting callback itself.
var (
	pubsubReceiveBusy  atomic.Int32
	pubsubReceiveSlots atomic.Int32
)

func pubsubReceiveOccupancy() (busy, slots int) {
	return int(pubsubReceiveBusy.Load()), int(pubsubReceiveSlots.Load())
}

// staleCommandRejectionMessage is the text a stale refusal carries back to the
// server. It names the window actually applied (commandMaxAgeSec), not the
// generic constant, and keeps the literal "too old" prefix the server-side
// error queries match on.
func staleCommandRejectionMessage(ageSec int64, maxAgeSec, busySlots, receiveSlots int) string {
	return fmt.Sprintf(
		"Command rejected: too old (%d seconds, max %d seconds; %d of %d receive slots busy). Terminal may have been offline.",
		ageSec, maxAgeSec, busySlots, receiveSlots,
	)
}

// commandMaxAgeSec is the staleness window for one command. A follow-up
// attempt (a live `relay_follow_up`, a reconciliation query, or a queued
// `relayturn_fu_…` SEND) must still reach its handler inside its own attempt
// window plus the clock-skew margin; the handler then fences it on the SIGNED
// expiry (fenceReason / followUpTurnExpired), so nothing is replayable beyond
// what that fence already allows. Past this window the broker has expired the
// attempt itself, so the generic rejection is harmless again.
//
// A worktree built-in (isWorktreeDeviceCommand) carrying a signed
// `deliveryExpiresAt` later than its ts gets that window instead:
// terminal-service sets it to the time it will wait for the answer, so a frame
// that reached this device late — receive slots busy, a short connectivity gap
// — still runs while the server is waiting. It is capped at
// maxSignedCommandWindow and honoured on NO other command, so a future server
// sending the field elsewhere widens nothing.
//
// The gate runs before verifySignature, so a tampered `deliveryExpiresAt`
// passes it — and then fails the signature as `unauthorized`. That holds
// because worktree commands never run unsigned (worktree_dispatch.go refuses
// them when CommandSecret is empty).
func commandMaxAgeSec(cmd commandMsg) int {
	if isFollowUpProtocolCommand(cmd) {
		return int((followUpAttemptWindow + followUpSkewMargin).Seconds())
	}
	if isWorktreeDeviceCommand(cmd.Command) && cmd.DeliveryExpiresAt > cmd.Ts {
		window := time.Duration(cmd.DeliveryExpiresAt-cmd.Ts) * time.Millisecond
		if window > maxSignedCommandWindow {
			window = maxSignedCommandWindow
		}
		return int(window / time.Second)
	}
	return maxCommandAgeSec
}

// maxSignedCommandWindow bounds a signed `deliveryExpiresAt` window, whatever
// the frame says. terminal-service's longest worktree wait
// (WORKTREE_COMMAND_TIMEOUT_MS) is 10 minutes, below its 15-minute
// stale-in-flight reaper, so nothing legitimate asks for more.
const maxSignedCommandWindow = 10 * time.Minute

// commandMaxFutureSkewSec is how far into this device's future one command's
// timestamp may sit. A follow-up's own fences are decided against that signed
// ts, so it tolerates only the clock skew those fences already allow
// (followUpSkewMargin) — independently of the longer age window above.
//
// A worktree built-in's signed `deliveryExpiresAt` is the second case where the
// two are independent: it lengthens how OLD the frame may be, never how far in
// the future its ts may sit, which stays at the generic 60 seconds.
func commandMaxFutureSkewSec(cmd commandMsg) int {
	if isFollowUpProtocolCommand(cmd) {
		return int(followUpSkewMargin.Seconds())
	}
	return maxCommandAgeSec
}

/* --------------------------------------------------------------------------
   Per-UID Rate Limiting
   -------------------------------------------------------------------------- */

type rateLimiterEntry struct {
	limiter    *rate.Limiter
	lastAccess time.Time
}

var (
	// Per-UID rate limiters: 10 commands/second with burst of 20
	uidRateLimiters      = make(map[string]*rateLimiterEntry)
	uidRateMutex         sync.RWMutex
	rateLimiterCleanupOn sync.Once
)

/* --------------------------------------------------------------------------
   Tracked Working Directory
   Persists the last known cwd across commands so that cd changes
   are remembered even when the server sends the same default cwd.

   Keyed by sender, not process-wide. One package variable meant one cwd per
   agent process, so a `cd` from any command moved the cwd for every later
   one-off command whoever sent it — already wrong before parallel runs,
   because the chat and voice sessions are unbounded and coexist with a Ship
   run. The cwd is therefore held against the most specific identity the
   command carries (its execution, else its session), and the old process-wide
   value survives as the last fallback for a command that carries neither.
   That fallback is not a leftover: it is still every one-off `execute` the
   current server publishes, which keeps today's behaviour unchanged.

   Deliberately NOT keyed by command id (that would reset the cwd on every
   command and defeat the `cd` persistence this cache exists for) and not by
   workspace+uid (two runs in the same workspace would still collide).
   -------------------------------------------------------------------------- */

// cwdScope is the identity a tracked cwd belongs to. Its zero value is the
// process-wide default.
type cwdScope struct {
	executionID string
	sessionID   string
	// cwdSigned marks a frame whose `cwd` is covered by the HMAC (an env-setup
	// step or a read-only session — exactly signatureCwd's condition). A tracked
	// cwd must never override such a frame: the signed cwd is the authority.
	//
	// This was written when `executionID` arrived UNSIGNED, so that an attacker
	// with topic-write but no key could append one to a REPLAYED signed frame
	// without disturbing its signature. That specific hole is now closed — the
	// id is part of the canonical, so appending one breaks the signature — but
	// the flag is KEPT, because its rule is not only an anti-tamper measure: a
	// legitimate run whose remembered directory differs from the cwd the owner
	// approved must still not move an approved, disk-gated step. Removing it
	// would change behaviour for honest commands, not just hostile ones.
	cwdSigned bool
}

// cwdScopeFor derives the scope from one inbound command.
func cwdScopeFor(cmd commandMsg) cwdScope {
	return cwdScope{
		executionID: cmd.ExecutionID,
		sessionID:   cmd.SessionID,
		// cwdIsSigned, not `signatureCwd(cmd) != ""`: a read-only start with no
		// cwd signs an EMPTY cwd, and testing the string would read that as
		// unsigned and allow the substitution this flag exists to prevent.
		cwdSigned: cwdIsSigned(cmd),
	}
}

// keys returns the scope's lookup keys, most specific first, always ending in
// the process-wide default (""). The prefixes keep an execution id from
// colliding with a session id that happens to share its text, and each
// identifier is length-bounded here: this is the one place BOTH the read and
// the write path derive their keys, so the bound cannot be sidestepped by a
// scope built elsewhere (session_artifacts.go builds one from a session id).
func (s cwdScope) keys() []string {
	keys := make([]string, 0, 2)
	if s.executionID != "" {
		keys = append(keys, "exec:"+boundedScopeID(s.executionID))
	}
	if s.sessionID != "" {
		keys = append(keys, "session:"+boundedScopeID(s.sessionID))
	}
	// The "" key belongs to frames carrying NO identity, and it is the ONLY
	// key they have. An identified sender must never read it.
	//
	// setTrackedCwd writes keys()[0] alone, so an identified scope can never
	// have WRITTEN "" — which makes a fallback to it pure cross-contamination:
	// the "" entry holds whatever the last unidentified command did, i.e. some
	// other sender's directory. Falling through to it is how a run ends up
	// executing in another feature's worktree with a clean exit code, and it
	// is reachable whenever a sender's own entry is absent: never set, expired,
	// evicted, or declined because the map was full.
	//
	// Losing the lookup instead costs only memory of an earlier `cd`: the
	// caller then uses the cwd the server sent, which is the pre-cache
	// behaviour. Forgetful is recoverable; wrong directory is not.
	if len(keys) == 0 {
		keys = append(keys, "")
	}
	return keys
}

// boundedScopeID keeps one scope key short.
//
// trackedCwdMaxEntries bounds the NUMBER of entries, never their bytes, and a
// scope key is built from identifiers the sender chose, so 512 near-megabyte
// ids is ~512 MB plus overhead — enough to exhaust a desktop agent.
//
// This was written when `executionID` arrived UNSIGNED, which is what made that
// flood cheap: a topic writer with no HMAC key could append a distinct
// near-megabyte id to each REPLAYED signed command and reach setTrackedCwd with
// it. That premise is gone — the id is part of the signature canonical now (see
// signaturePayload), and `sessionID` has always been in it — so on an agent
// that verifies, a keyless writer can no longer vary either identifier on a
// replay without the frame being rejected outright.
//
// The bound is KEPT, because signing is not what makes it hold. Verification
// runs only when a command secret is configured; an agent without one takes
// every id as given (the strict-mode block in the message handler is skipped
// whole). And the key holder is not outside the threat model either: the
// sibling terminal-service PR adds a `maxLength` to its route schema, but that
// bounds only traffic that passes through OUR server, and a bound the device
// cannot verify is not a bound the device may rely on.
//
// An overlong id is replaced by a digest of itself rather than truncated:
// truncation maps two different senders onto ONE key, and sharing a tracked cwd
// between senders is precisely the bug the per-sender keying exists to prevent.
// The digest is 71 characters, well inside the bound, and is stable, so the
// read and write paths keep agreeing on the key.
func boundedScopeID(id string) string {
	if len(id) <= trackedCwdMaxScopeIDLen {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "sha256:" + hex.EncodeToString(sum[:])
}

type trackedCwdEntry struct {
	cwd        string
	lastAccess time.Time
}

const (
	// trackedCwdTTL is how long an idle scope keeps its cwd. It matches the
	// per-UID rate limiters above, and a run that is still sending commands
	// refreshes its entry on every read and write.
	trackedCwdTTL = 1 * time.Hour
	// trackedCwdMaxEntries bounds the map between sweeps. One run at a time
	// plus a handful of chat/voice sessions is the real concurrency, so 512
	// scopes is far past it; at the cap an insert drops an entry that has
	// already outlived the TTL, and is declined when there is none to drop
	// (see evictExpiredTrackedCwdLocked), rather than growing the map.
	trackedCwdMaxEntries = 512
	// trackedCwdMaxScopeIDLen bounds the LENGTH of a retained scope identifier,
	// which trackedCwdMaxEntries does not (boundedScopeID has the attack it
	// closes). A real execution id is a 20-character Firestore auto id and a
	// session id is of the same order, so 128 characters is already several
	// times anything legitimate, while keeping every key — and therefore the
	// whole map — bounded in bytes as well as in count.
	trackedCwdMaxScopeIDLen = 128
)

var (
	// trackedCwds holds one entry per scope key. The "" key is the
	// process-wide default the single variable used to be.
	trackedCwds         = make(map[string]*trackedCwdEntry)
	trackedCwdLock      sync.Mutex
	trackedCwdCleanupOn sync.Once
)

// getTrackedCwd returns the cwd tracked for scope, falling back to its session
// and then to the process-wide default. A plain mutex rather than an RWMutex:
// every read refreshes lastAccess, so there is no read-only path to optimize.
func getTrackedCwd(scope cwdScope) string {
	// keys() hashes an over-long id (boundedScopeID), and the ids are
	// attacker-sized: unsigned, with no inbound length guard, on a transport
	// that allows megabytes. Derive the keys BEFORE taking the lock, or every
	// command's lookup holds the global mutex across that hash.
	keys := scope.keys()
	now := time.Now()
	trackedCwdLock.Lock()
	defer trackedCwdLock.Unlock()
	for _, key := range keys {
		if entry, ok := trackedCwds[key]; ok && entry.cwd != "" {
			entry.lastAccess = now
			return entry.cwd
		}
	}
	return ""
}

// getTrackedCwdExact returns only the cwd recorded against scope's OWN most
// specific key — the same key setTrackedCwd writes — with no fallback to its
// session or to the process-wide default.
//
// This is the "did THIS sender's command `cd` somewhere?" question, which the
// fallback chain cannot answer: a hit on a fallback key is some other sender's
// directory, and resolveWorkDir has already considered that chain before the
// command ran. Only commandUploadScanRoot asks it.
func getTrackedCwdExact(scope cwdScope) string {
	key := scope.keys()[0] // hashed outside the lock; see getTrackedCwd
	now := time.Now()
	trackedCwdLock.Lock()
	defer trackedCwdLock.Unlock()
	if entry, ok := trackedCwds[key]; ok && entry.cwd != "" {
		entry.lastAccess = now
		return entry.cwd
	}
	return ""
}

// trackedCwdsWithin reports whether any tracked cwd, of any scope, is inside
// one of dirs: the busy check a removal runs (worktree_busy.go, busy reason
// `recent_cwd`).
//
// It NEVER writes lastAccess. getTrackedCwd refreshes an entry on every read,
// so a check that read through it on every maintenance pass would keep a dead
// entry alive for ever, and its folder busy for ever with it. An entry this
// check sees still ages out on its TTL.
//
// The comparison is string work only (pathIdentityKey, isPathWithin), so
// nothing slow runs under trackedCwdLock.
func trackedCwdsWithin(dirs ...string) bool {
	keys := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if d != "" {
			keys = append(keys, pathIdentityKey(d))
		}
	}
	if len(keys) == 0 {
		return false
	}
	trackedCwdLock.Lock()
	defer trackedCwdLock.Unlock()
	for _, entry := range trackedCwds {
		if entry == nil || entry.cwd == "" {
			continue
		}
		cwd := pathIdentityKey(entry.cwd)
		for _, k := range keys {
			if isPathWithin(k, cwd) {
				return true
			}
		}
	}
	return false
}

// setTrackedCwd records cwd against the most specific key scope carries, so a
// `cd` only ever moves its own sender's later commands.
func setTrackedCwd(scope cwdScope, cwd string) {
	if cwd == "" {
		return
	}
	startTrackedCwdCleanup()

	key := scope.keys()[0]
	now := time.Now()

	// Printed after trackedCwdLock is released, never under it. This defer is
	// registered BEFORE the unlock defer so it runs after it.
	var declined string
	defer func() {
		if declined != "" {
			fmt.Print(declined)
		}
	}()

	trackedCwdLock.Lock()
	defer trackedCwdLock.Unlock()
	if entry, ok := trackedCwds[key]; ok {
		entry.cwd = cwd
		entry.lastAccess = now
		return
	}
	if len(trackedCwds) >= trackedCwdMaxEntries && !evictExpiredTrackedCwdLocked(now.Add(-trackedCwdTTL)) {
		declined = noteDeclinedTrackedCwdLocked(now)
		return
	}
	trackedCwds[key] = &trackedCwdEntry{cwd: cwd, lastAccess: now}
}

// evictExpiredTrackedCwdLocked drops the least recently used entry IF that
// entry has already outlived the TTL, and reports whether it made room.
// Callers hold trackedCwdLock. The process-wide default is evictable like any
// other key — it is a cache, and the next command that carries no identity
// repopulates it.
//
// It deliberately refuses to evict a LIVE entry, which plain LRU did not. A
// live run's tracked cwd is not recomputable cache data: 512 distinct inserts
// after that run's latest command made it the LRU victim well inside the
// 1-hour TTL, and the run's next command then fell through to its session, to
// the process-wide cwd or to the configured default and SILENTLY RAN IN THE
// WRONG DIRECTORY — a `git commit`, an `npm test` or a `rm` against another
// feature's worktree, with a successful exit code and nothing in the log
// saying why. Because the scope identifier is unsigned (see boundedScopeID) an
// attacker with topic-write can manufacture those inserts, and a busy
// workspace can reach the cap with no attacker at all.
//
// Declining the new entry instead is the safe failure. The newcomer only loses
// `cd` persistence: its commands still run in the directory the server sent,
// which is what every one-off command did before this cache existed, so a
// declined insert can never put a command somewhere it was not asked to run.
// The cost therefore falls on the scope arriving into a full map rather than on
// the run already working, and one lifetime rule (the TTL) decides everything
// that may be dropped — the cap only stops growth.
func evictExpiredTrackedCwdLocked(cutoff time.Time) bool {
	oldestKey := ""
	var oldest time.Time
	found := false
	for key, entry := range trackedCwds {
		if !found || entry.lastAccess.Before(oldest) {
			oldestKey, oldest, found = key, entry.lastAccess, true
		}
	}
	if !found || !oldest.Before(cutoff) {
		return false
	}
	delete(trackedCwds, oldestKey)
	return true
}

// trackedCwdDeclineLoggedAt throttles the notice below: under a manufactured
// burst every insert declines, and one line each would bury the log an operator
// needs to read. Guarded by trackedCwdLock, like the map itself.
var trackedCwdDeclineLoggedAt time.Time

// noteDeclinedTrackedCwdLocked decides whether this decline is worth logging
// and RETURNS the line, or "" to stay quiet. The caller prints it after
// releasing the lock: trackedCwdLock serializes every tracked-cwd read and
// write, so doing stdout I/O under it blocks every command's cwd lookup behind
// whatever is consuming stdout.
//
// Reports, at most once a minute, that the cache
// is full of live scopes. Declining is safe but it is not normal — the real
// concurrency is one run plus a handful of sessions — so it has to be visible
// rather than silent.
func noteDeclinedTrackedCwdLocked(now time.Time) string {
	if !trackedCwdDeclineLoggedAt.IsZero() && now.Sub(trackedCwdDeclineLoggedAt) < time.Minute {
		return ""
	}
	trackedCwdDeclineLoggedAt = now
	return fmt.Sprintf("%s[aiexpedite] tracked cwd cache full of active scopes (%d); new senders keep the cwd they were sent until one expires%s\n",
		colorYellow, len(trackedCwds), colorReset)
}

// resetTrackedCwds forgets every scope. Tests only: nothing in the agent needs
// to drop every sender's cwd at once.
func resetTrackedCwds() {
	trackedCwdLock.Lock()
	defer trackedCwdLock.Unlock()
	trackedCwds = make(map[string]*trackedCwdEntry)
	trackedCwdDeclineLoggedAt = time.Time{}
}

// sweepTrackedCwdsBefore drops every scope whose last read or write predates
// cutoff, and reports how many it dropped.
func sweepTrackedCwdsBefore(cutoff time.Time) int {
	trackedCwdLock.Lock()
	defer trackedCwdLock.Unlock()
	removed := 0
	for key, entry := range trackedCwds {
		if entry.lastAccess.Before(cutoff) {
			delete(trackedCwds, key)
			removed++
		}
	}
	return removed
}

// startTrackedCwdCleanup evicts scopes idle for trackedCwdTTL every minute —
// the same shape as startRateLimiterCleanup, started from the same kind of
// place (the only call that can grow the map). The lifetime is a TTL rather
// than an event because nothing signals the end: there are seven session
// managers, each deleting from its own map, and an execution never announces
// its end at all.
func startTrackedCwdCleanup() {
	trackedCwdCleanupOn.Do(func() {
		go func() {
			ticker := time.NewTicker(1 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					sweepTrackedCwdsBefore(time.Now().Add(-trackedCwdTTL))
				case <-shutdownChan:
					return
				}
			}
		}()
	})
}

// startRateLimiterCleanup launches a background goroutine that removes stale entries every minute.
// The goroutine exits when shutdownChan is closed.
func startRateLimiterCleanup() {
	rateLimiterCleanupOn.Do(func() {
		go func() {
			ticker := time.NewTicker(1 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					cutoff := time.Now().Add(-1 * time.Hour)
					uidRateMutex.Lock()
					for uid, entry := range uidRateLimiters {
						if entry.lastAccess.Before(cutoff) {
							delete(uidRateLimiters, uid)
						}
					}
					uidRateMutex.Unlock()
				case <-shutdownChan:
					return
				}
			}
		}()
	})
}

// getUIDRateLimiter returns or creates a rate limiter for the given UID
func getUIDRateLimiter(uid string, cfg *Config) *rate.Limiter {
	startRateLimiterCleanup()

	now := time.Now()

	// Fast path: check under read lock first.
	uidRateMutex.RLock()
	entry, exists := uidRateLimiters[uid]
	uidRateMutex.RUnlock()

	if exists {
		// lastAccess is updated under the write lock below to avoid a separate
		// lock acquisition that could race with eviction or concurrent creates.
		uidRateMutex.Lock()
		// Re-check: entry may have been evicted between the RUnlock and Lock.
		if e, ok := uidRateLimiters[uid]; ok {
			e.lastAccess = now
			uidRateMutex.Unlock()
			return e.limiter
		}
		// Entry was evicted — fall through to create a new one below
		// (mutex is still held; do not unlock before the creation block)
		defer uidRateMutex.Unlock()
	} else {
		uidRateMutex.Lock()
		defer uidRateMutex.Unlock()

		// Double-check after acquiring write lock
		if entry, exists = uidRateLimiters[uid]; exists {
			entry.lastAccess = now
			return entry.limiter
		}
	}

	// Use config values with defaults
	rateLimit := cfg.RateLimitPerSecond
	if rateLimit <= 0 {
		rateLimit = 10
	}
	burst := cfg.RateLimitBurst
	if burst <= 0 {
		burst = 20
	}

	// Safety cap: evict one entry if the map exceeds the limit.
	// Prevents unbounded memory growth when many distinct UIDs are seen.
	// Use a random eviction (first key in Go's randomised map iteration) rather
	// than a full O(N) scan for the oldest entry: at 10,000 entries a linear scan
	// under the write lock would block all concurrent message handlers for an
	// observable period.  Random eviction is good enough — the background cleanup
	// goroutine (startRateLimiterCleanup) removes genuinely stale entries every
	// 10 minutes, so in practice the cap is only hit by unusual traffic patterns.
	const maxRateLimiterEntries = 10000
	if len(uidRateLimiters) >= maxRateLimiterEntries {
		for evictUID := range uidRateLimiters {
			delete(uidRateLimiters, evictUID)
			break
		}
	}

	limiter := rate.NewLimiter(rate.Limit(rateLimit), burst)
	uidRateLimiters[uid] = &rateLimiterEntry{limiter: limiter, lastAccess: now}
	return limiter
}

// checkRateLimit checks if a command should be rate-limited
// Returns true if the command is allowed, false if rate-limited
func checkRateLimit(uid string, agentID string, cfg *Config) bool {
	key := uid
	if key == "" {
		key = agentID
	}
	if key == "" {
		return true // No identity at all — allow (edge case)
	}
	limiter := getUIDRateLimiter(key, cfg)
	return limiter.Allow()
}

/*
--------------------------------------------------------------------------

	Signature failure rate limiting
	--------------------------------------------------------------------------
*/
var (
	sigFailCount   int64
	sigFailResetAt time.Time
	sigFailMu      sync.Mutex
)

const maxSigFailsPerMinute = 10

// isSigFailRateLimited returns true if too many signature failures have occurred recently.
// When true, the caller should silently ACK without publishing a response.
func isSigFailRateLimited() bool {
	sigFailMu.Lock()
	defer sigFailMu.Unlock()
	now := time.Now()
	if now.After(sigFailResetAt) {
		sigFailCount = 0
		sigFailResetAt = now.Add(time.Minute)
	}
	sigFailCount++
	return sigFailCount > maxSigFailsPerMinute
}

/* --------------------------------------------------------------------------
   Command Signature Verification (HMAC-SHA256)
   -------------------------------------------------------------------------- */

// signaturePayload matches the exact JSON structure used by Node.js signCommand()
// Field order must match: id, command, args, ts, type, sessionID, input, signal,
// refreshId, riskLevel, executionId, cwd, conversationId, ackedTurnIds,
// cliAgentCatalog, deliveryExpiresAt, cwdFence, approvalDefault,
// approvalDisposition, instructionId, permissionMode, agentMessagingEnabled,
// sessionAttachmentsEnabled, sessionHasAttachments, attachmentImageIds,
// readOnly
//
// That list is a contract, not a description. Go marshals struct fields in
// DECLARATION order, so moving any line below changes the canonical bytes and
// invalidates every signature carrying the fields involved — a failure that
// surfaces as an unexplained "invalid command signature" on live traffic, not
// as a compile error. `executionId` is the newest entry and belongs between
// riskLevel and cwd (terminal-service #348); that position is pinned by
// TestSignedExecutionID_SitsBetweenRiskLevelAndCwd so a reorder fails in CI
// instead.
//
// refreshId is signed so an adversary that can alter a signed
// __cli_usage_refresh__ command cannot swap the correlation id without
// invalidating the HMAC — protecting the backend's stale-result guard
// (cliUsageInFlightRefreshId mismatch drop) from a replay/tamper bypass.
//
// refreshId uses `omitempty` so non-refresh commands (which don't carry one)
// produce the same canonical JSON as the pre-refreshId signing format. That
// preserves signature verification across the agent/service upgrade window:
// a new agent receiving a normal command from an older Node producer (no
// refreshId in the signed shape) still matches, and a new Node producer
// sending a non-refresh command to an older agent (also without refreshId)
// still matches. Only the new __cli_usage_refresh__ command carries the
// field, and both ends include it.
type signaturePayload struct {
	ID        string   `json:"id"`
	Command   string   `json:"command"`
	Args      []string `json:"args"`
	Ts        int64    `json:"ts"`
	Type      string   `json:"type"`
	SessionID string   `json:"sessionID"`
	Input     string   `json:"input"`
	Signal    string   `json:"signal"`
	RefreshID string   `json:"refreshId,omitempty"`
	// riskLevel is signed and omitempty so non-env-setup commands (which never
	// carry one) produce the identical canonical JSON as the pre-riskLevel
	// format — preserving signature compatibility across the agent/service
	// upgrade window, exactly like refreshId. Only env-setup steps set it, and
	// both ends include it. Signing it prevents a "destructive"→"" downgrade
	// that would skip native approval.
	RiskLevel string `json:"riskLevel,omitempty"`
	// executionId is signed for the same reason riskLevel is, and it MUST sit
	// here — between riskLevel and cwd. Go marshals in declaration order and
	// the Node signer appends in the order
	//   refreshId, riskLevel, executionId, cwd, conversationId, ackedTurnIds,
	//   deliveryExpiresAt, expectedTurnId, cwdFence, readOnly
	// (hmac.util.js), so moving this line silently invalidates every signature
	// that carries the field.
	//
	// WHY IT IS SIGNED. The device keys its per-execution tracked cwd on this
	// id (cwdScope). While it arrived unsigned, an attacker with topic-write
	// but no key could take a REPLAYED signed frame, append a victim run's
	// execution id, and have the device resolve the command against that run's
	// remembered directory — the signature still verified, because the field
	// was not part of it. terminal-service #348 closed that by signing it and
	// capability-gating the attachment; this is the device half, without which
	// the field was never sent at all.
	//
	// `omitempty` on BOTH sides makes the invariant "present in frame =>
	// present in canonical", so appending an id to a signed frame now breaks
	// the signature instead of riding along with it. Commands that carry no
	// execution id produce the identical canonical they did before this field
	// existed, which is what preserves verification across the upgrade window
	// — the same property refreshId and riskLevel rely on.
	ExecutionID string `json:"executionId,omitempty"`
	// cwd is signed ONLY for env-setup dispatches (riskLevel-bearing commands)
	// and read-only session starts, mirroring the Node signer's gated branch in
	// hmac.util.js. An env-setup clone/destructive step whose target is a
	// relative path resolves against cwd on this device, and a read-only review
	// session reads whatever directory it starts in, so an unsigned cwd would
	// let a tampered or replayed command keep a valid signature while
	// redirecting an approved, disk-gated step onto a different directory than
	// the user approved, or pointing a review at files it was never given.
	//
	// THIS FIELD WAS MISSING and that absence was a live outage, not a latent
	// one: terminal-service has signed {riskLevel, cwd} since env-setup shipped
	// (its PR #87), while this struct signed only riskLevel — so every env-setup
	// step that carried BOTH fields computed a different canonical on the two
	// sides and was rejected here as a bad signature. Steps without a cwd
	// matched by accident of omitempty.
	//
	// Populate it ONLY when RiskLevel is set or ReadOnly is true (signatureCwd):
	// ordinary execute/session commands carry a cwd too, and the Node signer
	// does not sign cwd for those — including it unconditionally would break
	// every signed command that has a working directory.
	Cwd string `json:"cwd,omitempty"`
	// conversationId selects durable local chat context for Antigravity starts.
	// It affects execution just like signed Args, so it must be authenticated.
	// omitempty preserves the existing signature shape for every other command.
	ConversationID string `json:"conversationId,omitempty"`
	// ackedTurnIds is the relay broker's signed watermark (commandMsg
	// AckedTurnIds). Node's signCommand appends `canonical.ackedTurnIds` right
	// after conversationId, and only for a non-empty array; omitempty drops
	// both a nil and an empty slice here, so every command without a watermark
	// keeps its byte-identical pre-relay canonical and an older signer / newer
	// agent (or the reverse) still agree. terminal-service attaches the field
	// only to a device reporting capabilities.relayAckWatermark, because an
	// older agent would compute a canonical without it and reject the command.
	AckedTurnIds    []string        `json:"ackedTurnIds,omitempty"`
	CliAgentCatalog json.RawMessage `json:"cliAgentCatalog,omitempty"`
	// DeliveryExpiresAt is a worktree frame's signed delivery window
	// (commandMsg DeliveryExpiresAt). Node's signCommand appends
	// `canonical.deliveryExpiresAt` after ackedTurnIds and before cwdFence,
	// only for a positive integer; omitempty drops zero here, so every frame without it keeps its byte-identical
	// canonical. CliAgentCatalog sits between the two on this side only, and
	// only on __cli_usage_refresh__, which never carries an expiry.
	// terminal-service sends the field only to a device reporting
	// capabilities.signedCommandExpiry — an older agent would compute a
	// canonical without it and reject the command.
	DeliveryExpiresAt int64 `json:"deliveryExpiresAt,omitempty"`
	// ExpectedTurnID is a live Codex follow-up's running turn (commandMsg
	// ExpectedTurnID), written into the `turn/steer` the device builds, so
	// Codex itself refuses the message once that turn has ended. Unsigned, it
	// could be swapped for a later turn's id and move the message there. Node's
	// signCommand appends `canonical.expectedTurnId` after deliveryExpiresAt
	// and before cwdFence, only for a non-empty string; omitempty drops "" here,
	// so every other command keeps its byte-identical canonical.
	// terminal-service sends it only on a `relay_follow_up` to a device that
	// lists `codex` in its live follow-up agents — an older agent computes a
	// canonical without it and rejects the command.
	ExpectedTurnID string `json:"expectedTurnId,omitempty"`
	// CwdFence is the signed folder boundary for a start admitted through an
	// ancestor grant (relay_cwd_fence.go). If the command's real directory
	// escapes that boundary (e.g. symlink escape), the agent refuses the command
	// with CWD_OUTSIDE_GRANT_FOLDER. Node's signCommand appends `canonical.cwdFence`
	// immediately before `readOnly`.
	CwdFence string `json:"cwdFence,omitempty"`
	// ApprovalDefault, ApprovalDisposition and InstructionID decide how a
	// shared Claude session's tool-use prompts are answered
	// (claude_native_approval.go): `approvalDefault` on a START, the other two
	// on a SEND, a relay turn and a `relay_follow_up`. Signed, because an
	// `autoAllow` makes this device answer a prompt as allow with no person
	// asked — an injected or upgraded value would let a voice turn run
	// unconfirmed actions. Node's signCommand appends them after cwdFence and
	// before readOnly, in this order, each only when a non-empty string;
	// omitempty keeps every other command's canonical byte-identical.
	// terminal-service sends them only to a device reporting
	// capabilities.relayOriginApprovals — an older agent computes a canonical
	// without them and rejects the command. Pinned by
	// TestSignedApprovalFields_SitBetweenCwdFenceAndReadOnly.
	ApprovalDefault     string `json:"approvalDefault,omitempty"`
	ApprovalDisposition string `json:"approvalDisposition,omitempty"`
	InstructionID       string `json:"instructionId,omitempty"`
	// permissionMode is a coding agent START's level ("ask" | "autoEdits" |
	// "fullAuto"), resolved per agent by terminal-service (permission_modes.go).
	// Signed, because it decides whether the agent asks a person before it
	// edits files or runs commands: an injected `fullAuto` would run a session
	// unasked, a stripped one would quietly drop a lowering. Node's signCommand
	// appends it after instructionId and before readOnly, only when a non-empty
	// string; omitempty keeps every other command's canonical byte-identical.
	// terminal-service sends it only to a device reporting
	// capabilities.permissionModes — an older agent computes a canonical
	// without it and rejects the command. Pinned by
	// TestSignedPermissionMode_SitsBetweenInstructionIdAndReadOnly.
	PermissionMode string `json:"permissionMode,omitempty"`
	// agentMessagingEnabled tells a `codex_appserver_start` to register the
	// cross-session messaging MCP server for that launch (commandMsg
	// AgentMessagingEnabled, codexSessionToolArgs). Signed, because it
	// decides whether the session gets tools that reach the person's other
	// sessions: an injected `true` would hand them to a session whose policy
	// says no, a stripped one would quietly take them away. Node's signCommand
	// appends `canonical.agentMessagingEnabled = true` after permissionMode
	// and before readOnly, and only when exactly true; omitempty drops false
	// here, so every other command keeps its byte-identical canonical.
	// terminal-service sends it only to a device reporting
	// capabilities.agentMessaging — an older agent computes a canonical
	// without it and rejects the command. Pinned by
	// TestSignedAgentMessagingEnabled_SitsBetweenPermissionModeAndReadOnly.
	AgentMessagingEnabled bool `json:"agentMessagingEnabled,omitempty"`
	// The three fields of the files a person sent to a coding session
	// (session_attachments.go; commandMsg has what each one does). Signed,
	// because each decides what this app does: an injected
	// sessionAttachmentsEnabled would hand a Codex session tools its policy
	// withholds, a stripped sessionHasAttachments would let a picture an agent
	// prints through unfiltered, and a swapped attachmentImageIds would show
	// the agent another file. Node's signCommand appends them after
	// agentMessagingEnabled and before readOnly, in this order: each flag only
	// when exactly true, the ids only as a non-empty list. omitempty drops
	// false and an empty list here, so every other command keeps its
	// byte-identical canonical. terminal-service sends them only to a device
	// reporting capabilities.sessionAttachments — an older agent computes a
	// canonical without them and rejects the command. Both sides are pinned to
	// testdata/session_attachments_command_vectors.json
	// (TestSignedSessionAttachmentFields_MatchTheSharedVectors).
	SessionAttachmentsEnabled bool     `json:"sessionAttachmentsEnabled,omitempty"`
	SessionHasAttachments     bool     `json:"sessionHasAttachments,omitempty"`
	AttachmentImageIds        []string `json:"attachmentImageIds,omitempty"`
	// readOnly asks for an ENFORCED read-only session (readonly_session.go).
	// Signed so it can be neither stripped (a read-only review would run
	// writable) nor injected. Node's signCommand appends `canonical.readOnly =
	// true` LAST, and only when true; omitempty drops false here, so every
	// other command keeps its byte-identical canonical. terminal-service sends
	// the field only to a device reporting capabilities.readOnlySessions — an
	// older agent computes a canonical without it and rejects the command as a
	// bad signature instead of running it writable. MUST stay the last field.
	ReadOnly bool `json:"readOnly,omitempty"`
}

// verifySignature verifies the HMAC-SHA256 signature of a command
// Returns true if signature is valid, false otherwise
func verifySignature(cmd commandMsg, secret string) bool {
	signatureData, err := signatureCanonical(cmd)
	if err != nil {
		return false
	}

	// Compute expected signature
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(signatureData)
	expectedSig := hex.EncodeToString(mac.Sum(nil))

	// Constant-time comparison to prevent timing attacks
	return hmac.Equal([]byte(expectedSig), []byte(cmd.Signature))
}

// signatureCanonical is the exact byte string Node's signCommand() HMACs
// (JSON.stringify of its canonical object) for cmd.
func signatureCanonical(cmd commandMsg) ([]byte, error) {
	// Create canonical representation matching backend signCommand()
	// Use struct to ensure consistent JSON key ordering (id, command, args, ts)
	args := cmd.Args
	if args == nil {
		args = []string{}
	}

	payload := signaturePayload{
		ID:        cmd.ID,
		Command:   cmd.Command,
		Args:      args,
		Ts:        cmd.Ts,
		Type:      cmd.Type,
		SessionID: cmd.SessionID,
		Input:     cmd.Input,
		Signal:    cmd.Signal,
		RefreshID: cmd.RefreshID,
		RiskLevel: cmd.RiskLevel,
		// Ungated, unlike Cwd: the Node signer includes executionId whenever the
		// command carries one, so this must too or the two canonicals diverge.
		ExecutionID: cmd.ExecutionID,
		// Gated to match the Node signer — see the field comment.
		Cwd:                 signatureCwd(cmd),
		ConversationID:      cmd.ConversationID,
		AckedTurnIds:        cmd.AckedTurnIds,
		CliAgentCatalog:     cliAgentCatalogSignatureJSON(cmd),
		DeliveryExpiresAt:   cmd.DeliveryExpiresAt,
		ExpectedTurnID:      cmd.ExpectedTurnID,
		CwdFence:            cmd.CwdFence,
		ApprovalDefault:     cmd.ApprovalDefault,
		ApprovalDisposition: cmd.ApprovalDisposition,
		InstructionID:       cmd.InstructionID,
		PermissionMode:      cmd.PermissionMode,
		// Ungated: Node signs the flag whenever the command carries it as true.
		AgentMessagingEnabled: cmd.AgentMessagingEnabled,
		// Ungated as well: whatever the command carries is what was signed.
		SessionAttachmentsEnabled: cmd.SessionAttachmentsEnabled,
		SessionHasAttachments:     cmd.SessionHasAttachments,
		AttachmentImageIds:        cmd.AttachmentImageIds,
		ReadOnly:                  cmd.ReadOnly,
	}

	// Use json.NewEncoder with SetEscapeHTML(false) to match Node.js JSON.stringify behavior.
	// Go's json.Marshal escapes &, <, > as \u0026, \u003c, \u003e by default,
	// but Node.js does not. This caused signature mismatches for commands containing &.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return nil, err
	}
	// Encode appends a trailing newline — strip it to match JSON.stringify output
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// signatureCwd returns the cwd to include in the signature canonical: the
// command's cwd for env-setup (riskLevel-bearing) commands and read-only
// session starts, empty for everything else. Node's signCommand adds
// `canonical.cwd` only when riskLevel is set or readOnly is true, so the gate
// must be identical on both sides. terminal-service sends readOnly only to an
// agent reporting capabilities.readOnlySessions (this build or later), so no
// older agent ever sees a read-only start with a signed cwd.
func signatureCwd(cmd commandMsg) string {
	if !cwdIsSigned(cmd) {
		return ""
	}
	return cmd.Cwd
}

// cwdIsSigned is the GATE signatureCwd applies, named so it can be asked
// without inspecting the resulting string. `signatureCwd(cmd) != ""` is NOT the
// same question: a read-only start carrying no cwd signs an empty one, which
// would read as unsigned and let a tracked cwd be substituted for it
// (cwdScope.cwdSigned). One definition, two callers.
func cwdIsSigned(cmd commandMsg) bool {
	return cmd.RiskLevel != "" || cmd.ReadOnly
}

func cliAgentCatalogSignatureJSON(cmd commandMsg) json.RawMessage {
	if len(cmd.rawCliAgentCatalog) > 0 {
		return append(json.RawMessage(nil), cmd.rawCliAgentCatalog...)
	}
	if cmd.CliAgentCatalog == nil {
		return nil
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(cmd.CliAgentCatalog); err != nil {
		return nil
	}
	return append(json.RawMessage(nil), bytes.TrimRight(buf.Bytes(), "\n")...)
}

// argsToJSON converts args slice to JSON array string
func argsToJSON(args []string) string {
	if args == nil || len(args) == 0 {
		return "[]"
	}
	bytes, err := json.Marshal(args)
	if err != nil {
		return "[]"
	}
	return string(bytes)
}

// cliSmokeCommand / cliSmokeResultType are the operational command the
// CLI-maintenance flow dispatches around a CLI upgrade and its correlated
// result. Registered in allowlist.go's Internal Commands block next to
// __ping__, admitted as demand traffic by isInternalDemandCommand, and
// answered by handleCLISmokeCommand.
const (
	cliSmokeCommand    = "__cli_smoke__"
	cliSmokeResultType = "__cli_smoke_result__"
)

func pubSubMessageSizeLimit(cmd commandMsg) int {
	if cmd.Command == "__cli_usage_refresh__" {
		return maxPubSubCatalogMessageBytes
	}
	return maxPubSubCommandMessageBytes
}

// isInternalDemandCommand reports whether cmd is a server-internal, read-only
// demand command (CLI-usage refresh, environment inspection, a CLI smoke
// probe, or a WhatsApp command — whatsapp_commands.go, whose confirmed send
// applies the staleness rule itself). These are exempt from staleness and rate-limiting because they are
// dispatched by the backend's own state machines (not the LLM) and MUST always
// run so the correlated result clears the backend's in-flight / pending marker.
func isInternalDemandCommand(command string) bool {
	return command == "__cli_usage_refresh__" || command == "__env_inspect__" ||
		command == cliSmokeCommand || isWhatsAppCommand(command) ||
		command == cliSessionsDiscoverCommand || command == cliSessionProbeCommand
}

func commandPayloadTooLargeMessage(sizeBytes, limitBytes int) string {
	return fmt.Sprintf("Command rejected: payload size %d bytes exceeds %d byte limit", sizeBytes, limitBytes)
}

/* Incoming command payload (matches backend publishCommand struct) */
type commandMsg struct {
	ID          string   `json:"id"`
	Command     string   `json:"command"`
	Args        []string `json:"args"`
	Cwd         string   `json:"cwd,omitempty"` // Working directory for command execution
	WorkspaceID string   `json:"workspaceID"`   // Workspace scope for file uploads
	UID         string   `json:"uid"`
	Ts          int64    `json:"ts"`
	AgentID     string   `json:"agentId,omitempty"`   // Target agent for signature verification
	Signature   string   `json:"signature,omitempty"` // HMAC-SHA256 signature of command
	TimeoutMs   int64    `json:"timeoutMs,omitempty"` // Execution timeout in milliseconds (default: 120000)
	// DeliveryExpiresAt (epoch ms) is the end of the window in which a worktree
	// built-in may still start, set by terminal-service to the time it waits
	// for the answer. SIGNED (see signaturePayload.DeliveryExpiresAt) and
	// honoured only on worktree built-ins, capped at maxSignedCommandWindow
	// (commandMaxAgeSec). Not `expiresAt`: that tag is the follow-up
	// protocol's unsigned attempt expiry (FollowUpAttemptExpiresAt).
	DeliveryExpiresAt int64 `json:"deliveryExpiresAt,omitempty"`
	// CLI usage refresh: carries the backend's refreshId so __cli_usage_refresh_result__
	// can echo it back. Stored as `cliUsageInFlightRefreshId` on the agent doc;
	// stale results (mismatched refreshId) are dropped by the results subscriber.
	RefreshID string `json:"refreshId,omitempty"`
	// Optional database-backed CLI-agent catalog. When included, it is signed
	// with the command payload and applied before usage probing.
	CliAgentCatalog []cliAgentCatalogEntry `json:"cliAgentCatalog,omitempty"`

	// Session fields (for interactive CLI agent sessions)
	Type      string `json:"type,omitempty"`      // "execute"|"session_start"|"session_input"|"session_signal"|"session_end"|"codex_appserver_start"|"codex_appserver_send"|"codex_appserver_end"|"grok_acp_start"|"grok_acp_send"|"grok_acp_end"
	SessionID string `json:"sessionID,omitempty"` // Unique session identifier
	Input     string `json:"input,omitempty"`     // stdin text for session_input; raw JSON-RPC frame for codex_appserver_send / grok_acp_send
	Signal    string `json:"signal,omitempty"`    // "interrupt"|"kill" for session_signal

	// ExecutionID scopes a one-off command's tracked cwd to the run that sent
	// it (see the Tracked Working Directory block).
	//
	// SIGNED, as of this build — it is part of the signature canonical (see
	// signaturePayload). It was previously unsigned correlation metadata like
	// WorkspaceID/UID, and that is exactly what made it the first
	// unauthenticated cwd selector: an attacker with topic-write but no key
	// could append a victim run's id to a replayed signed frame. Still
	// OPTIONAL: a server that does not send it falls through to SessionID and
	// then to the process-wide default, so its absence never refuses or
	// changes a command, and a command without one signs the same canonical it
	// always did.
	ExecutionID string `json:"executionId,omitempty"`

	// Environment Setup plan attribution + risk. RiskLevel is SIGNED (see
	// signaturePayload) so an attacker who can alter a signed command cannot
	// downgrade a "destructive" step to bypass the on-device native approval
	// dialog. PlanID/StepID are unsigned correlation metadata for the audit
	// trail (like WorkspaceID/UID, which are also unsigned).
	RiskLevel string `json:"riskLevel,omitempty"` // env-setup step risk (mirrors shared-constants RISK_LEVELS)
	PlanID    string `json:"planId,omitempty"`    // env-setup plan id (audit correlation)
	StepID    string `json:"stepId,omitempty"`    // env-setup step id (audit correlation)

	// Durable CLI conversation id to RESUME on a session start whose kind keeps
	// its conversation on this device's filesystem (antigravity_native_start,
	// opencode_native_start, musecode_native_start). Empty = start a fresh
	// conversation.
	//
	// Claude needs no equivalent field: its resume travels as an ordinary
	// `--resume=<id>` entry in Args, which is already signed.
	//
	// SIGNED (see signaturePayload): changing it can select unrelated persisted
	// chat context, so a tampered selector must invalidate the command HMAC.
	ConversationID string `json:"conversationId,omitempty"`

	// AckedTurnIds is the relay broker's watermark: the relay turn ids (NOT
	// envelope ids) of this session whose `relay_turn_ack` the broker has
	// recorded. After the command's HMAC verifies, exactly those turn inbox
	// rows are deleted (relay_turn_inbox.go). SIGNED (see signaturePayload):
	// an unsigned or edited watermark could otherwise delete the row that
	// stops a redelivered SEND from running twice. More than
	// relayAckWatermarkMax entries refuses the whole command.
	AckedTurnIds []string `json:"ackedTurnIds,omitempty"`

	// Follow-ups (relay_follow_up_ledger.go). UNSIGNED metadata: a queued
	// follow-up turn's expiry on a relay SEND, and a live attempt's ids,
	// expiry and the ledger identity its broker last saw. Both expiries are
	// bounded by the signed `ts`, so editing them cannot extend an attempt;
	// the text rides in the signed `input` and the attempt id in the signed
	// envelope id.
	//
	// `ledgerId` decides whether an attempt the ledger has no row for may
	// execute, so it is never trusted on its own: relayFollowUpLedger
	// .vouchesForLocked requires the SIGNED `ts` to be later than the ledger
	// identity's own minting time plus the clock-skew margin as well. Rewriting `ledgerId` to the
	// currently advertised id therefore cannot promote an attempt minted
	// under a replaced ledger from `unknown` to a write or to a `notWritten`
	// fence.
	FollowUpExpiresAt int64 `json:"followUpExpiresAt,omitempty"`
	// ExpectedTurnID is the Codex turn a live follow-up steers into
	// (`turn/steer` expectedTurnId). SIGNED (see signaturePayload
	// .ExpectedTurnID), unlike the metadata around it.
	ExpectedTurnID           string `json:"expectedTurnId,omitempty"`
	FollowUpAttemptID        string `json:"attemptId,omitempty"`
	FollowUpID               string `json:"followUpId,omitempty"`
	FollowUpAttemptExpiresAt int64  `json:"expiresAt,omitempty"`
	FollowUpLedgerID         string `json:"ledgerId,omitempty"`

	// Tty opts an execute/session command into the PTY path (macOS/Linux only)
	// for interactive/TUI CLIs (e.g. agy). Default false = the hardened pipe
	// path. Unsigned metadata (like WorkspaceID/UID): flipping it cannot bypass
	// approval or run a different command — git and test runners are forced back
	// onto pipes regardless, and Windows rejects tty outright. See
	// EXECUTION_LIVENESS_REDESIGN.md → PTY mode.
	Tty bool `json:"tty,omitempty"`

	// CwdFallback lets a session_start whose folder terminal-service chose as a
	// DEFAULT (the saved Default working directory, or the device home) start in
	// this computer's own working folder when that folder no longer exists. The
	// only value is cwdFallbackDeviceHome; see session_start_dir.go. Unsigned
	// metadata like Tty: it names no path, never moves a coding agent, and is
	// ignored on read-only and signed-cwd starts.
	CwdFallback string `json:"cwdFallback,omitempty"`

	// CwdFence is the signed folder boundary for a start admitted through an
	// ancestor grant (relay_cwd_fence.go). If the command's real directory
	// escapes that boundary (e.g. symlink escape), the agent refuses the command
	// with CWD_OUTSIDE_GRANT_FOLDER. SIGNED (see signaturePayload.CwdFence).
	CwdFence string `json:"cwdFence,omitempty"`

	// Shared-session approvals (claude_native_approval.go). SIGNED (see
	// signaturePayload.ApprovalDefault): `approvalDefault` on a Claude START,
	// `approvalDisposition` + `instructionId` on a Claude SEND, a relay turn
	// and a `relay_follow_up`. "autoAllow" | "askPerson"; anything else asks.
	ApprovalDefault     string `json:"approvalDefault,omitempty"`
	ApprovalDisposition string `json:"approvalDisposition,omitempty"`
	InstructionID       string `json:"instructionId,omitempty"`

	// PermissionMode is a coding agent START's signed level (permission_modes.go,
	// CODING_AGENT_PERMISSION_MODES): "ask" | "autoEdits" | "fullAuto", already
	// resolved per agent by terminal-service. Empty (an older server) keeps
	// today's behaviour exactly. Honoured above this app's own behaviour only
	// once the person allowed remote permission modes here; a lowering always
	// applies. SIGNED (see signaturePayload.PermissionMode).
	PermissionMode string `json:"permissionMode,omitempty"`

	// AgentMessagingEnabled on a `codex_appserver_start` registers the
	// cross-session messaging MCP server for that launch (`aiexpedite mcp`,
	// codexSessionToolArgs): Codex's tool list is fixed when it starts, so
	// terminal-service decides it per start from the session's policy. Absent
	// or false, and on a read-only start, the session gets no such tools.
	// Every other command type ignores it. SIGNED (see
	// signaturePayload.AgentMessagingEnabled).
	AgentMessagingEnabled bool `json:"agentMessagingEnabled,omitempty"`

	// The files a person sent to a coding session (session_attachments.go).
	// All three are SIGNED (see signaturePayload.SessionAttachmentsEnabled),
	// and a command that was not signed is never believed: read them through
	// signedSessionAttachmentsEnabled, signedSessionHasAttachments and
	// signedAttachmentImageIds, never directly.
	//
	// SessionAttachmentsEnabled on a `codex_appserver_start` registers the
	// attachment tools for that launch (`aiexpedite mcp`,
	// codexSessionToolArgs), as AgentMessagingEnabled does for messaging.
	// Every other command type ignores it: the other agents reach the same
	// operations through `aiexpedite attachments`.
	SessionAttachmentsEnabled bool `json:"sessionAttachmentsEnabled,omitempty"`
	// SessionHasAttachments on any start says the session it continues was
	// given files before, so its output is filtered from the first line.
	SessionHasAttachments bool `json:"sessionHasAttachments,omitempty"`
	// AttachmentImageIds on a send are the pictures this app fetches a
	// preview of and puts on the turn: at most four ids of files the person
	// sent to this session.
	AttachmentImageIds []string `json:"attachmentImageIds,omitempty"`

	// ReadOnly asks for an ENFORCED read-only coding-agent session
	// (readonly_session.go): only a generic session_start of the bare `claude`
	// or `codex` honours it; every other command carrying it is refused
	// (TERMINAL_READ_ONLY_UNSUPPORTED) and never runs writable. SIGNED (see
	// signaturePayload.ReadOnly).
	ReadOnly bool `json:"readOnly,omitempty"`

	rawCliAgentCatalog json.RawMessage
}

func (cmd *commandMsg) UnmarshalJSON(data []byte) error {
	type commandMsgJSON commandMsg
	var decoded commandMsgJSON
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*cmd = commandMsg(decoded)

	var raw struct {
		CliAgentCatalog json.RawMessage `json:"cliAgentCatalog"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if len(raw.CliAgentCatalog) > 0 {
		cmd.rawCliAgentCatalog = append(json.RawMessage(nil), raw.CliAgentCatalog...)
	}
	return nil
}

/* Outgoing result payload (matches backend publishResult struct) */
type resultMsg struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspaceID,omitempty"` // Workspace scope for audit trail
	UID         string `json:"uid"`
	AgentID     string `json:"agentId,omitempty"` // Agent ID for version updates on ping
	Output      string `json:"output"`
	Status      string `json:"status"` // "success" | "partial" | "error" | "denied" | "rate_limited" | "unauthorized"
	Ts          int64  `json:"ts"`
	Version     string `json:"version,omitempty"` // Terminal app version
	Cwd         string `json:"cwd,omitempty"`     // Working directory: post-execution for success results, requested cwd for rejections
	// Set on a session_started frame only when the session started somewhere
	// other than the folder it was asked for (session_start_dir.go): the folder
	// asked for, and why it could not be used. Cwd then names the folder used.
	CwdFallbackFrom   string        `json:"cwdFallbackFrom,omitempty"`
	CwdFallbackReason string        `json:"cwdFallbackReason,omitempty"`
	Files             []FileInfo    `json:"files,omitempty"`        // Uploaded file metadata
	UploadErrors      []UploadError `json:"uploadErrors,omitempty"` // File upload failures
	RejectionReason   string        `json:"rejectionReason,omitempty"`
	// Echoed back on rejections so terminal-service's persistRejection() can
	// store what the AI agent actually tried. Empty otherwise — successful
	// results don't need to repeat the command. Both are passed through
	// redactSensitiveData() before send so credentials/tokens that the LLM
	// embedded in args (e.g. `git push https://x:TOKEN@host/...`) don't end
	// up in the rejected_terminal_commands collection.
	Command string   `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`

	// Session fields (for interactive CLI agent sessions)
	Type      string `json:"type,omitempty"`      // "result"|"stream"|"prompt"|"session_ended"|"codex_appserver_started"|"codex_appserver_message"|"codex_appserver_stderr"|"codex_appserver_error"|"codex_appserver_ended"|"grok_acp_started"|"grok_acp_message"|"grok_acp_stderr"|"grok_acp_error"|"grok_acp_ended"|"__cli_usage_refresh_result__"
	SessionID string `json:"sessionID,omitempty"` // Session identifier
	ExitCode  int    `json:"exitCode,omitempty"`  // Process exit code (for session_ended / codex_appserver_ended / grok_acp_ended)
	// StoppedByAgent is true on an ended frame when this app stopped the
	// process itself (End: a person, the platform or the idle cleanup), so a
	// non-zero ExitCode is the kill's, not the CLI's. Absent for a CLI that
	// exited on its own and for a process killed because it failed.
	StoppedByAgent bool   `json:"stoppedByAgent,omitempty"`
	PromptText     string `json:"promptText,omitempty"` // The question/approval text from CLI
	PromptType     string `json:"promptType,omitempty"` // "permission"|"question"|"unknown"
	Seq            int    `json:"seq,omitempty"`        // Ordering sequence number for streaming
	// FailureCategory classifies a failed one-shot Antigravity turn (set only
	// on antigravity_native_error; antigravity_turn_failure.go). One of
	// shared-constants ANTIGRAVITY_TURN_FAILURE_CATEGORIES; absent for errors
	// outside that table. Readers ignore it when unknown.
	FailureCategory string `json:"failureCategory,omitempty"`
	// EffortChange is a `<prefix>_settings_result` frame's answer
	// (session_effort_settings.go): the change id, the level really in force,
	// when it applies, and an error code. Absent on every other frame.
	EffortChange *effortChangeResult `json:"effortChange,omitempty"`
	// LaunchEffort is the effort level a one-shot turn's argv carried, on
	// that turn's completion message frame (empty when it carried none).
	// terminal-service promotes a pending effort change to applied from it.
	LaunchEffort string `json:"launchEffort,omitempty"`
	// ObservedModel / ObservedEffort are the model a one-shot turn ran and
	// its effort, as the CLI's own session store names them after the turn,
	// on that turn's completion message frame. Set only where the CLI's
	// output names no model and its store does (OpenCode:
	// openCodeObservedModel); absent otherwise. terminal-service shows them
	// on the session's rows. Display only; a reader that does not know the
	// fields ignores them.
	ObservedModel  string `json:"observedModel,omitempty"`
	ObservedEffort string `json:"observedEffort,omitempty"`

	// __cli_usage_refresh_result__ payload — populated only when
	// Type == "__cli_usage_refresh_result__". The backend's results
	// subscriber routes on Type and reads these directly.
	RefreshID string `json:"refreshId,omitempty"`
	// Pointer (not bool) because the zero value `false` is meaningful —
	// it's how the handled-failure path (provider timeout/panic) tells
	// the backend to set cliUsageLastFailedAt. A non-pointer bool with
	// `omitempty` would drop `success: false` from the marshaled JSON,
	// so the backend would see an absent field and fall through to its
	// legacy "no explicit signal" handling instead of the failure
	// branch. nil = field absent (non-refresh result), &true / &false =
	// explicit success/failure on a refresh result.
	Success *bool `json:"success,omitempty"`
	// No omitempty — an empty cliAgents slice ("agent has zero CLI
	// providers installed") is a legitimate successful poll, not the
	// same as "field absent". The backend's result handler treats the
	// presence of the array as the signal to advance
	// cliUsageLastCheckedAt; omitempty would force every empty-success
	// poll down the handled-failure path.
	CliAgents      []cliAgentUsage      `json:"cliAgents"`
	Errors         []cliAgentUsageError `json:"errors"`
	ReceiptVersion int                  `json:"receiptVersion,omitempty"`
	ChallengeTs    int64                `json:"challengeTs,omitempty"`
	Receipt        string               `json:"receipt,omitempty"`

	// __env_inspect_result__ payload — populated only when
	// Type == "__env_inspect_result__". Carries the read-only workstation
	// readiness report (state + friendly findings + full specs) for the
	// Environment Setup capability. Echoes RefreshID so terminal-service can
	// correlate the response with its pending inspection request.
	Readiness *ReadinessReport `json:"readiness,omitempty"`

	// Coding-session discovery (cli_session_discovery.go,
	// cli_session_outside_writer.go, shared-constants cliSessionDiscovery.js):
	// populated only on __cli_sessions_discover_result__,
	// __cli_session_probe_result__ and claude_native_outside_writer.
	CliSessions   *cliSessionsDiscoverResult `json:"cliSessions,omitempty"`
	Probe         *cliSessionProbeResult     `json:"probe,omitempty"`
	OutsideWriter *cliSessionOutsideWriter   `json:"outsideWriter,omitempty"`

	// __cli_smoke_result__ payload — populated only when
	// Type == cliSmokeResultType. Metric-only BY CONSTRUCTION: status, a
	// closed-enum errorCategory, the marker verdict, a duration, the fixed argv
	// SHAPE ID, and `diagnostic` — a value from the closed cliSmokeDiagnostic*
	// set in cliagent_smoke.go. Read that block for the members rather than
	// trusting a list here: a transcribed copy is how a closed set and its
	// documentation drift apart.
	//
	// NO text the CLI authored is published — or retained anywhere. The child's
	// stdout and stderr are read only to choose between those constants and are
	// then discarded; they are not logged either (see the retention note in
	// cliagent_smoke.go: the agent log is uploadable, and a denylist
	// redactor cannot see a raw config fragment, a private path, a short
	// password, or an unfamiliar credential format). An early revision carried a
	// capped + redacted `stderrTail` here; it was removed for exactly that
	// reason and must not come back. The prompt, the marker nonce, the resolved
	// argv values and any config content are likewise never present — nor is
	// the Codex `--output-last-message` file, which is read for the marker
	// verdict and deleted with the probe's temp dir.
	//
	// Echoes RefreshID so the maintenance flow can correlate the response with
	// its pending request.
	Smoke *cliSmokeResult `json:"smoke,omitempty"`

	// Structured terminal error code. Kept separate from Output so consumers
	// never infer GROK_NOT_AUTHENTICATED from free-form CLI text.
	ErrorCode string `json:"errorCode,omitempty"`

	// BootID names the agent process that produced this frame (a random id
	// per process start, session_ledger.go). Set on pongs, session error
	// frames and rejections, so terminal-service can tell a same-boot
	// "session not found" (session-level) from one after a restart.
	BootID string `json:"bootId,omitempty"`

	// Durable CLI conversation id for a resident kind whose conversation lives
	// on THIS device's filesystem and whose id the cloud cannot otherwise learn.
	//
	// Antigravity is the only such kind today. Claude publishes its `session_id`
	// inside the stream-json `system init` frame that claude_native_message
	// already forwards verbatim, and Grok's arrives in the ACP handshake the
	// ai-service tool reads — both are observable server-side without a
	// dedicated field. `agy` mints its own UUID and records it only in
	// ~/.gemini/antigravity-cli/cache/last_conversations.json, so without this
	// field terminal-service has nothing to commit and an Antigravity session can
	// never become conversation-resumable (its per-session eligibility predicate
	// fails closed on the missing snapshot).
	//
	// Published on antigravity_native_message only AFTER a turn is known to have
	// succeeded, matching where NativeConversationID itself is adopted: an id
	// captured from a failed turn would resume a conversation containing a
	// hidden turn the UI and the replay transcript never saw.
	ConversationID string `json:"conversationId,omitempty"`

	// RelayTurnID is the relay turn a `relay_turn_ack` frame acknowledges
	// (relay_turn_inbox.go). Set on that frame type only.
	RelayTurnID string `json:"relayTurnId,omitempty"`

	// The device's annotations on an ACP-family MESSAGE frame
	// (shared-constants ACP_HANDOVER_FIELD / ACP_STEER_OUTCOME_FIELD; set by
	// relay_follow_up_jsonrpc.go, only on a session taking live follow-ups).
	// Output stays the CLI's line, verbatim.
	//
	//   AcpHandoverTo    Antigravity: on the answer to a running prompt that
	//                    a follow-up prompt the device wrote took over, that
	//                    prompt's id — the turn carries on under it.
	//   AcpSteerOutcome  OpenCode: on the answer to a device-written
	//                    `_session/steering`, the follow-up ledger's outcome.
	AcpHandoverTo   string `json:"acpHandoverTo,omitempty"`
	AcpSteerOutcome string `json:"acpSteerOutcome,omitempty"`

	// AutoApproval (shared-constants CODING_SESSION_AUTO_APPROVAL_FIELD): on a
	// Claude `can_use_tool` control_request this device answered as allow
	// itself (an `autoAllow` turn of a shared session), which instruction's
	// turn allowed it. The stored chunk is the audit record of that
	// auto-approval; terminal-service checks it against the instruction
	// record. Output stays the CLI's line, verbatim.
	AutoApproval *claudeAutoApprovalMark `json:"autoApproval,omitempty"`

	// Follow-up answers (relay_follow_up_ledger.go): one attempt's durable
	// outcome on `relay_follow_up_ack`, and a refused queued follow-up turn's
	// outcome on `relay_turn_ack`. Never the follow-up text.
	FollowUpAttemptID   string `json:"attemptId,omitempty"`
	FollowUpID          string `json:"followUpId,omitempty"`
	FollowUpOutcome     string `json:"outcome,omitempty"`
	FollowUpReason      string `json:"reason,omitempty"`
	FollowUpProcessedIn string `json:"processedIn,omitempty"`
	FollowUpLedgerID    string `json:"ledgerId,omitempty"`
	// FollowUpMSPTurnID (Muse Code on MSP): the MSP turn a written steer was
	// seen running in. With processedIn `next` it is the turn Muse ran it
	// as, which terminal-service binds as the follow-up's turn.
	FollowUpMSPTurnID string `json:"followUpMspTurnId,omitempty"`
}

/*
--------------------------------------------------------------------------

	StartPubSubLoop – reconnection wrapper with exponential backoff
	--------------------------------------------------------------------------
*/
// pubsubLoopRunning prevents duplicate StartPubSubLoop goroutines from stacking
// up when the tray "Reconnect to cloud" toggle fires while a previous loop is
// still alive (e.g., waiting on offlineChan). Without this guard, repeated
// toggles would spin up N goroutines all racing to Subscribe on the same
// subscription and fighting for the same offlineChan token.
var pubsubLoopRunning sync.Mutex

// unusableRegistrationReason reports whether a config that CLAIMS a registration
// is missing the transport settings that registration itself writes, and why.
//
// This is the difference between "never registered" and "registered, but the
// credentials on disk cannot be used". The first is a normal state the tray
// already handles. The second is a trap: IsRegistered() is true, so the tray
// shows "Register Device" ticked and disabled, while StartPubSubLoop returns
// immediately — the device accepts no work and offers the user no way out.
//
// A registration writes agent id, secret, project id, subscription, topic and
// the WIF fields together (registration.go), so any one of them missing means
// the stored registration is incomplete, not merely stale.
func unusableRegistrationReason(cfg *Config) (string, bool) {
	if cfg == nil || !cfg.IsRegistered() {
		// Never registered (or half-written credentials): the ordinary
		// unregistered path already prompts, and clearing here would throw away
		// a secret whose partner fields may simply not be needed yet.
		return "", false
	}
	switch {
	case cfg.ProjectID == "":
		return "This terminal's saved registration is missing its cloud project.", true
	case cfg.CommandsSubscription == "":
		return "This terminal's saved registration is missing its command subscription.", true
	case cfg.ResultsTopic == "":
		return "This terminal's saved registration is missing its results topic.", true
	}
	return "", false
}

// invalidateRegistration drops the stored credentials, re-enables the tray's
// "Register Device" item and tells the user what happened. It is the single
// recovery path for a registration that cannot be used — whether the service
// disowned it ("Unknown agent") or the local copy is incomplete.
//
// The credentials go together: leaving a partial set behind is what produces
// the ticked-but-broken tray state this function exists to escape.
func invalidateRegistration(cfg *Config, reason string) {
	if cfg == nil {
		return
	}
	fmt.Printf("%s[pubsub] %s%s\n", colorRed, reason, colorReset)
	fmt.Printf("%s[pubsub] Clearing local registration. Please re-register the device.%s\n", colorYellow, colorReset)

	// A deregistered computer keeps no WhatsApp session: log every link out
	// and wipe it before the credentials go.
	globalWhatsAppSupervisor.WipeAll()
	// Nor a file a person sent to a coding session: the staged originals go,
	// and every transfer under way ends (session_attachment_store.go).
	appSessionAttachmentStore().removeAllSoon()

	if err := cfg.MutateAndSave(ConfigPath(), func() {
		cfg.AgentID = ""
		cfg.CommandSecret = ""
		cfg.UserID = ""
		cfg.RegisteredAt = ""
		cfg.TokenEndpoint = ""
		cfg.WIFAudience = ""
		cfg.WIFServiceAccount = ""
	}); err != nil {
		fmt.Printf("[pubsub] Failed to save config: %v\n", err)
	}

	// Non-blocking: the tray reads one signal and re-enables the menu item.
	select {
	case RegistrationInvalidChan <- true:
	default:
	}

	if IsSystrayReady() {
		ShowErrorDialog("Terminal Disconnected",
			reason+"\n\nPlease click 'Register Device' in the tray menu to reconnect.")
		systray.SetTooltip(EnvDisplayName + " – Not Registered")
	}
}

func StartPubSubLoop(cfg *Config) {
	fmt.Println("[pubsub] StartPubSubLoop called")
	fmt.Printf("[pubsub] Config: ProjectID=%s, Subscription=%s, Topic=%s\n", cfg.ProjectID, cfg.CommandsSubscription, cfg.ResultsTopic)

	if cfg.ProjectID == "" {
		fmt.Println("[pubsub] disabled – project_id empty")
		// A device that has never registered belongs here: the tray already
		// offers "Register Device" and there is nothing to repair. But a config
		// that CLAIMS a registration and cannot transport is a dead end — the
		// tray shows Register Device ticked and disabled, so the user has no way
		// back. Route it into the same recovery the service's "Unknown agent"
		// verdict uses.
		if reason, unusable := unusableRegistrationReason(cfg); unusable {
			invalidateRegistration(cfg, reason)
		}
		return
	}

	// Only one reconnection loop at a time. TryLock so a second call becomes
	// a no-op instead of blocking — the live loop is already responsible for
	// picking up the online signal we just sent on offlineChan.
	if !pubsubLoopRunning.TryLock() {
		fmt.Println("[pubsub] loop already running, skipping duplicate start")
		return
	}
	defer pubsubLoopRunning.Unlock()

	// While this loop runs the computer stays awake, so it can hear the work
	// it is given; "Disconnect from cloud" lets it sleep (keep_awake.go). The
	// loop ends at shutdown or when the registration is gone.
	keepAwakeSetConnected(true)
	defer keepAwakeSetConnected(false)

	// Reconnection loop with exponential backoff
	backoff := time.Second        // Initial: 1 second
	maxBackoff := 5 * time.Minute // Max: 5 minutes

	for {
		// Check for shutdown
		select {
		case <-shutdownChan:
			fmt.Println("[pubsub] shutdown signal received")
			return
		default:
		}

		// Check if offline mode is enabled
		if IsOffline() {
			fmt.Println("[pubsub] offline mode - waiting to come online...")
			select {
			case <-shutdownChan:
				return
			case online := <-offlineChan:
				if !online {
					continue // Still offline
				}
				fmt.Println("[pubsub] coming online...")
				backoff = time.Second // Reset backoff
			}
		}

		// Attempt connection
		connStart := time.Now()
		err := runPubSubConnection(cfg)

		// Check if we went offline intentionally
		if IsOffline() {
			fmt.Println("[pubsub] disconnected (offline mode)")
			continue
		}

		if err == nil {
			// Clean shutdown
			return
		}

		// Reset backoff if the connection was healthy for a while (transient blip)
		if time.Since(connStart) > 30*time.Second {
			backoff = time.Second
		}

		fmt.Printf("[pubsub] connection lost: %v\n", err)

		// Check if this is an "Unknown agent" error - means registration is invalid
		errStr := err.Error()
		if strings.Contains(errStr, "Unknown agent") || strings.Contains(errStr, "invalid_client") {
			invalidateRegistration(cfg, "This terminal's connection was removed via the website.")
			// Stop the Pub/Sub loop - user needs to re-register
			return
		}

		fmt.Printf("[pubsub] reconnecting in %v...\n", backoff)
		if IsSystrayReady() {
			systray.SetTooltip(EnvDisplayName + " – Reconnecting...")
		}

		// Wait for backoff or shutdown/offline signal
		select {
		case <-shutdownChan:
			return
		case offline := <-offlineChan:
			if offline {
				fmt.Println("[pubsub] going offline...")
				continue
			}
		case <-time.After(backoff):
		}

		// Exponential backoff with jitter (1s → 1.5s → 2.25s → ... → 5min max)
		backoff = time.Duration(float64(backoff) * 1.5)
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
		// Add ±25% jitter to prevent thundering herd when multiple terminals reconnect
		jitter := time.Duration(rand.Int63n(int64(backoff)/2)) - backoff/4
		backoff += jitter
	}
}

// gatherCLIUsageForRefresh is the refresh's gather; a var so tests can stand
// in for the providers.
var gatherCLIUsageForRefresh = GatherCLIAgentUsageOnly

// handleCLIUsageRefreshCommand handles the demand-driven
// __cli_usage_refresh__ command from the backend's Active/Idle state
// machine. It always publishes a __cli_usage_refresh_result__ message
// (success or handled-failure) so the backend's in-flight marker is
// never orphaned.
//
// Wrapped in defer-recover so a panic in the dispatch path itself (not
// just per-provider) still surfaces a failure result and clears the
// server-side in-flight state. Without this, a panicking handler would
// leave the device's cliUsageInFlightSince stuck until the 60s timeout.
//
// Returns nil on a clean completion (result published OR offline-skip),
// non-nil when the result publish itself failed. The caller uses this
// to decide ack vs nack: a failed publish must nack so Pub/Sub
// redelivers the command and the backend's in-flight marker isn't left
// stuck waiting for a result that will never arrive.
func handleCLIUsageRefreshCommand(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, cfg *Config) (publishErr error) {
	persistCLIAgentCatalogUpdate(cfg, cmd.CliAgentCatalog, "pubsub", "refresh command")
	defer func() {
		if r := recover(); r != nil {
			fmt.Printf("%s[pubsub] CLI usage refresh handler failed%s\n", colorRed, colorReset)
			res := makeCLIUsageRefreshFailureResult(cmd, cfg, "usage collection failed")
			if err := publishMsg(ctx, topic, res); err != nil {
				fmt.Printf("%s[pubsub] Failed to publish panic refresh result: %v%s\n", colorRed, err, colorReset)
				publishErr = err
			}
		}
	}()

	if IsOffline() {
		// Don't publish a result in offline mode — the backend's
		// guards already short-circuit dispatch in this case, and any
		// in-flight marker on the server is the result of a race that
		// the next scheduler tick will resolve. Logging only.
		fmt.Println("[pubsub] CLI usage refresh ignored — offline mode")
		return nil
	}

	// A __cli_usage_refresh__ is sent for the Refresh button, for opening the
	// CLI Agents tab, and by terminal-service's own active-refresh loop, so any
	// readiness answer cached for latency must be bypassed for this gather.
	// Otherwise a user who just ran `opencode /connect` and pressed Refresh
	// would keep seeing the pre-auth chip until the TTL lapsed — the exact
	// "must not require deleting and re-adding the computer" failure. Version
	// probes stay cached: they are keyed on the binary, which a login does not
	// change.
	SetOpenCodeReadinessForceProbe(true)
	// A CLICK (the signed live-probe arg) asks every provider for its current
	// usage before gathering, and re-lists models with the time the slowest
	// list needs (cliagent_usage_live_probe.go). Automatic refreshes keep the
	// model cache: resetting it on each of them relaunched `agy models` every
	// five minutes while the tab was open, and that list never fits the bounded
	// gather's two-second probe anyway.
	if cliUsageRefreshWantsLiveProbe(cmd) {
		runCLIUsageLiveProbes(ctx)
	}
	// Claude's utilization probe is forced only for a reason
	// (claudeUsageRefreshForceReason): a CLICK bypasses its minimum interval,
	// which exists to bound background traffic, not to hold back a reading the
	// user just asked for. An automatic refresh — terminal-service's Active
	// loop, opening the tab — is forced as `debt` only while a run's refresh is
	// owed, which bypasses nothing and is charged to that debt's budget; with
	// nothing owed it is not forced at all and follows the staleness TTL.
	// Forcing every automatic refresh walked past the 60 s floor and the failure
	// backoff on an endpoint rate-limited per account, and the 429s it earned
	// were what kept the card's numbers unobservable after a passing smoke.
	//
	// The ticket rides on THIS gather's context rather than a process-global
	// flag. Claude's parser reaches the same code from the routine six-hour
	// machine-info gather, and a package-level flag lets that gather claim the
	// bypass we just armed — leaving this refresh unforced, skipping the join
	// that covers an in-flight probe, and signing the pre-refresh snapshot.
	//
	// Codex gets the equivalent: its parser runs a forced rollout reconcile that
	// bypasses the per-account interval (never the single flight), so a run that
	// just finished is reflected in the reading this receipt signs.
	//
	// The gather also produces a signed receipt, so a capture generation a
	// parser discovers while reading (a Claude status-line commit made by another
	// process) is reserved for THIS receipt instead of queueing its own usage
	// hint. Once the result is published it leaves one confirmation hint, due
	// after the backend's cooldown; if signing or publishing fails it is
	// released into the ordinary hint lifecycle (cliagent_usage_propagate.go).
	usageCtx, reservation := withCLIUsageReceiptReservation(WithCodexUsageForceRefresh(WithClaudeUsageForceProbe(ctx, claudeUsageRefreshForceReason(cmd))))
	published := false
	var publishedUsage []cliAgentUsage
	defer func() { settleCLIUsageReceipt(reservation, published, publishedUsage) }()
	usage, errs := gatherCLIUsageForRefresh(usageCtx)
	// success is "we polled successfully", NOT "we found something". An
	// agent with zero providers installed (or zero providers that
	// matched our parsers) is a legitimate empty poll — the backend
	// should still advance cliUsageLastCheckedAt and clear any prior
	// failure marker. Only treat as failure when at least one provider
	// threw (panic / context cancel / parse error).
	success := len(errs) == 0
	receipt, normalizedUsage, normalizedErrors, receiptErr := prepareCLIUsageRefreshResult(cfg.CommandSecret, cmd.RefreshID, cmd.Ts, success, usage, errs)
	if receiptErr != nil {
		res := makeCLIUsageRefreshFailureResult(cmd, cfg, "usage result rejected")
		if err := publishMsg(ctx, topic, res); err != nil {
			return err
		}
		return nil
	}

	res := resultMsg{
		ID:             cmd.ID,
		WorkspaceID:    cmd.WorkspaceID,
		UID:            cmd.UID,
		AgentID:        cfg.AgentID,
		Ts:             time.Now().UnixMilli(),
		Version:        Version,
		Type:           "__cli_usage_refresh_result__",
		RefreshID:      cmd.RefreshID,
		Success:        &success,
		CliAgents:      normalizedUsage,
		Errors:         normalizedErrors,
		ReceiptVersion: 1,
		ChallengeTs:    cmd.Ts,
		Receipt:        receipt,
	}
	if err := publishMsg(ctx, topic, res); err != nil {
		fmt.Printf("%s[pubsub] Failed to publish refresh result: %v%s\n", colorRed, err, colorReset)
		return err
	}
	published, publishedUsage = true, normalizedUsage
	return nil
}

// prepareCLIUsageRefreshResult validates and signs the exact provider snapshot
// that will be published. Only that normalized snapshot may replace the shared
// MachineInfo cache; otherwise a later /auth/token request could persist data
// that the signed refresh rejected.
func prepareCLIUsageRefreshResult(secret, refreshID string, challengeTs int64, success bool, usage []cliAgentUsage, errs []cliAgentUsageError) (string, []cliAgentUsage, []cliAgentUsageError, error) {
	receipt, normalizedUsage, normalizedErrors, err := signCLIUsageRefreshReceipt(secret, refreshID, challengeTs, success, usage, errs)
	if err == nil && success {
		SetCachedCLIAgents(normalizedUsage)
		// The refresh re-read every CLI's version, which can change what this
		// computer reports (the ACP drivers, the live follow-up list). Off
		// this goroutine, and a no-op unless something changed.
		scheduleCLIVersionCapabilitiesRefresh()
	}
	return receipt, normalizedUsage, normalizedErrors, err
}

// handleCLISmokeCommand fulfils the signed `__cli_smoke__` operational command
// the CLI-maintenance flow runs on both sides of a CLI upgrade. It runs the
// no-tools, non-interactive probe for the named CLI (cliSmokeProviders in
// cliagent_smoke.go: claudeCode, grok, codex) and publishes exactly one correlated
// `__cli_smoke_result__`.
//
// Which CLI to smoke travels as the FIRST ARG rather than a new top-level
// field: Args are already inside the HMAC payload, so the target cannot be
// swapped without invalidating the signature, and the canonical signing shape
// stays byte-identical to every other argv-carrying command. An unknown (or
// missing) cliId resolves to provider_unavailable inside runCLISmoke and never
// falls through to generic execute.
//
// Modeled on handleCLIUsageRefreshCommand: always publishes a result — even on
// panic — so the backend's pending marker is never orphaned, and returns
// non-nil only when the publish itself failed (caller nacks so Pub/Sub
// redelivers).
func handleCLISmokeCommand(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, cfg *Config) (publishErr error) {
	cliID := ""
	if len(cmd.Args) > 0 {
		cliID = cmd.Args[0]
	}
	defer func() {
		if r := recover(); r != nil {
			fmt.Printf("%s[pubsub] panic in CLI smoke handler: %v%s\n", colorRed, r, colorReset)
			res := makeCLISmokeResult(cmd, cfg, cliSmokeResult{
				CliID:         cliID,
				Status:        cliSmokeStatusFailed,
				ErrorCategory: cliUsageErrorInternal,
			})
			if err := publishMsg(ctx, topic, res); err != nil {
				publishErr = err
			}
		}
	}()

	result, replayed := runCLISmoke(ctx, cliID)
	if replayed {
		// No second inference turn was spent on the user's own subscription
		// window: this call either replayed the cooldown's verdict or shared a
		// concurrent run's. Log it so a harness that retries too aggressively
		// is visible on the device.
		fmt.Printf("%s[pubsub] CLI smoke for %q answered without spending a turn (%s)%s\n",
			colorYellow, cliID, result.Status, colorReset)
	}
	res := makeCLISmokeResult(cmd, cfg, result)
	if err := publishMsg(ctx, topic, res); err != nil {
		fmt.Printf("%s[pubsub] Failed to publish CLI smoke result: %v%s\n", colorRed, err, colorReset)
		return err
	}
	return nil
}

// makeCLISmokeResult builds the published payload. Status mirrors the probe's
// own verdict; everything descriptive lives in the metric-only Smoke object,
// and Output stays EMPTY — no CLI stdout, prompt, marker or argv ever rides
// out on this message.
func makeCLISmokeResult(cmd commandMsg, cfg *Config, smoke cliSmokeResult) resultMsg {
	agentID := cmd.AgentID
	if cfg != nil && cfg.AgentID != "" {
		agentID = cfg.AgentID
	}
	status := "error"
	if smoke.Status == cliSmokeStatusSuccess {
		status = "success"
	}
	return resultMsg{
		ID:          cmd.ID,
		WorkspaceID: cmd.WorkspaceID,
		UID:         cmd.UID,
		AgentID:     agentID,
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		Type:        cliSmokeResultType,
		RefreshID:   cmd.RefreshID,
		Status:      status,
		Smoke:       &smoke,
	}
}

// handleEnvInspectCommand fulfils a read-only __env_inspect__ demand command
// from terminal-service's Environment Setup flow. It gathers full machine info,
// derives a friendly readiness report, and publishes an __env_inspect_result__
// carrying the report + echoing RefreshID for correlation. Read-only — never
// mutates the workstation, so no allowlist/approval gating applies.
//
// Modeled on handleCLIUsageRefreshCommand: always publishes a result (even on
// panic) so the backend's pending-inspection marker is never orphaned, and
// returns non-nil only when the publish itself failed (caller nacks so Pub/Sub
// redelivers).
func handleEnvInspectCommand(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, cfg *Config) (publishErr error) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Printf("%s[pubsub] panic in env inspect handler: %v%s\n", colorRed, r, colorReset)
			res := makeEnvInspectResult(cmd, cfg, evaluateReadiness(nil))
			if err := publishMsg(ctx, topic, res); err != nil {
				publishErr = err
			}
		}
	}()

	// Bound the gather so a hung probe can't stall the inspection round trip.
	// terminal-service stops waiting 25 s after it creates the inspection, so
	// this stays at 20 s; a gather that misses it reports recent cached details
	// instead (GatherReadinessOnly).
	gatherCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	report := GatherReadinessOnly(gatherCtx)
	res := makeEnvInspectResult(cmd, cfg, report)
	if err := publishMsg(ctx, topic, res); err != nil {
		fmt.Printf("%s[pubsub] Failed to publish env inspect result: %v%s\n", colorRed, err, colorReset)
		return err
	}
	return nil
}

func makeEnvInspectResult(cmd commandMsg, cfg *Config, report ReadinessReport) resultMsg {
	agentID := cmd.AgentID
	if cfg != nil && cfg.AgentID != "" {
		agentID = cfg.AgentID
	}
	return resultMsg{
		ID:          cmd.ID,
		WorkspaceID: cmd.WorkspaceID,
		UID:         cmd.UID,
		AgentID:     agentID,
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		Type:        "__env_inspect_result__",
		RefreshID:   cmd.RefreshID,
		Status:      "success",
		Readiness:   &report,
	}
}

func makeCLIUsageRefreshFailureResult(cmd commandMsg, cfg *Config, message string) resultMsg {
	failure := false
	agentID := cmd.AgentID
	if cfg != nil && cfg.AgentID != "" {
		agentID = cfg.AgentID
	}
	secret := ""
	if cfg != nil {
		secret = cfg.CommandSecret
	}
	errs := []cliAgentUsageError{{Provider: "_dispatch", ErrorCategory: cliUsageErrorInternal}}
	receipt, agents, normalizedErrors, receiptErr := signCLIUsageRefreshReceipt(secret, cmd.RefreshID, cmd.Ts, false, nil, errs)
	receiptVersion := 1
	challengeTs := cmd.Ts
	if receiptErr != nil {
		agents, normalizedErrors = []cliAgentUsage{}, errs
		receiptVersion, challengeTs = 0, 0
	}
	return resultMsg{
		ID:             cmd.ID,
		WorkspaceID:    cmd.WorkspaceID,
		UID:            cmd.UID,
		AgentID:        agentID,
		Ts:             time.Now().UnixMilli(),
		Version:        Version,
		Type:           "__cli_usage_refresh_result__",
		RefreshID:      cmd.RefreshID,
		Success:        &failure,
		CliAgents:      agents,
		Errors:         normalizedErrors,
		ReceiptVersion: receiptVersion,
		ChallengeTs:    challengeTs,
		Receipt:        receipt,
	}
}

func publishCLIUsageRefreshFailure(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, cfg *Config, message string) error {
	fmt.Printf("%s[pubsub] CLI usage refresh rejected: %s%s\n", colorRed, message, colorReset)
	return publishMsg(ctx, topic, makeCLIUsageRefreshFailureResult(cmd, cfg, message))
}

func canPublishSignedCLIUsageFailure(cmd commandMsg, cfg *Config) bool {
	return cfg != nil && cfg.CommandSecret != "" && verifySignature(cmd, cfg.CommandSecret)
}

// pongResult is the answer to a __ping__. Every pong names this agent
// process's boot, so terminal-service can tell a transient drop (same boot)
// from a restart (new boot); see session_ledger.go.
func pongResult(cmd commandMsg) resultMsg {
	return resultMsg{
		ID:          cmd.ID,
		WorkspaceID: cmd.WorkspaceID,
		UID:         cmd.UID,
		AgentID:     cmd.AgentID,
		Output:      "pong",
		Status:      "success",
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		BootID:      agentBootID,
	}
}

// publishMsg marshals res and publishes it on topic using ctx.
// Logs and returns any error so callers can decide whether to ack or nack.
// publishMsg is a var, not a plain func, so tests can observe what a handler
// published without standing up a real Pub/Sub topic (a nil topic silently
// succeeds, which would make "published exactly one correlated result"
// unassertable). Same seam style as runClaudeAuthStatusCommand.
var publishMsg = func(ctx context.Context, topic *pubsub.Publisher, res resultMsg) error {
	if topic == nil {
		return nil
	}
	bytes, err := json.Marshal(res)
	if err != nil {
		fmt.Printf("%s[aiexpedite] Failed to marshal result: %v%s\n", colorRed, err, colorReset)
		return err
	}
	if _, err := topic.Publish(ctx, &pubsub.Message{Data: bytes}).Get(ctx); err != nil {
		fmt.Printf("%s[aiexpedite] Publish error: %v%s\n", colorRed, err, colorReset)
		return err
	}
	return nil
}

/*
--------------------------------------------------------------------------

	runPubSubConnection – handles a single connection attempt
	Returns nil on clean shutdown, error on connection failure
	--------------------------------------------------------------------------
*/
func runPubSubConnection(cfg *Config) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Every (re)connection must learn the fenced sessions again before it
	// runs session commands: a Move can land while the link is down. The
	// first connection of the process starts unapplied already, and its
	// boot /online may be accepted before this point, so only a later
	// connection resets (fenced_sessions.go).
	beginFenceReportConnection(cfg)

	// Listen for shutdown or offline signal.
	// ctx.Done() arm ensures this goroutine exits when the connection ends
	// normally (e.g. sub.Receive returns), preventing a goroutine leak.
	//
	// When offline is signaled we cancel the receive context immediately so
	// sub.Receive returns and the loop stops processing inbound messages —
	// this is what guarantees no late pong escapes after disconnect.
	go func() {
		select {
		case <-shutdownChan:
			fmt.Println("[pubsub] shutdown received — cancelling subscription context")
			cancel()
		case offline := <-offlineChan:
			if offline {
				fmt.Println("[pubsub] offline signal received — cancelling subscription context")
				// State may already be set by the caller; calling SetOffline
				// here is idempotent and ensures any concurrent ping handler
				// sees IsOffline() == true on its next check.
				SetOffline(true)
				cancel()
			} else {
				// Re-queue the online signal for the main loop
				select {
				case offlineChan <- false:
				default:
				}
			}
		case <-ctx.Done():
			// Connection ended cleanly; nothing to do, just exit.
		}
	}()

	fmt.Println("[pubsub] creating Pub/Sub client...")

	// Build client options - use WIF if configured, otherwise fall back to ADC
	var clientOpts []option.ClientOption
	if IsWIFConfigured(cfg) {
		fmt.Println("[pubsub] using Workload Identity Federation for authentication")
		tokenSource := NewWIFTokenSource(cfg)
		// Wrap with ReuseTokenSource to cache and auto-refresh tokens
		clientOpts = append(clientOpts, option.WithTokenSource(
			oauth2.ReuseTokenSource(nil, tokenSource),
		))
	} else {
		fmt.Println("[pubsub] using Application Default Credentials (ADC)")
	}

	client, err := pubsub.NewClient(ctx, cfg.ProjectID, clientOpts...)
	if err != nil {
		return fmt.Errorf("client creation failed: %w", err)
	}
	defer client.Close()

	fmt.Println("[pubsub] client created successfully")

	// v2 requires fully-qualified resource names.
	subName := fmt.Sprintf("projects/%s/subscriptions/%s", cfg.ProjectID, cfg.CommandsSubscription)
	topicName := fmt.Sprintf("projects/%s/topics/%s", cfg.ProjectID, cfg.ResultsTopic)

	sub := client.Subscriber(subName)
	// Use configurable MaxOutstandingMessages for parallel processing.
	// (v2 is always asynchronous — the v1 Synchronous flag no longer exists.)
	sub.ReceiveSettings.MaxOutstandingMessages = cfg.MaxOutstandingMessages
	if sub.ReceiveSettings.MaxOutstandingMessages <= 0 {
		sub.ReceiveSettings.MaxOutstandingMessages = 10 // Default to 10 for faster stale-command drain
	}
	fmt.Printf("[pubsub] MaxOutstandingMessages set to %d\n", sub.ReceiveSettings.MaxOutstandingMessages)
	pubsubReceiveSlots.Store(int32(sub.ReceiveSettings.MaxOutstandingMessages))

	topic := client.Publisher(topicName)

	// Every outside-writer watcher publishes through this connection from now
	// on, one a resume starts later with its session's older publisher
	// included, and every running watcher repeats its last state on it: a
	// frame published while the link was down (an `idle` that releases a held
	// message) is never lost for good (cli_session_outside_writer.go). The
	// publisher is set here, before any command is received; only the repeat
	// runs in the background.
	outsideWriterPublish := newSessionPublishFn(topic, "[outside-writer]")
	setCliOutsideWriterPublisher(outsideWriterPublish)
	go resendCliSessionOutsideWriterStates(outsideWriterPublish)

	fmt.Printf("[pubsub] connected to subscription: %s\n", cfg.CommandsSubscription)
	if IsSystrayReady() {
		systray.SetTooltip(EnvDisplayName + " – Connected")
	}

	fmt.Printf("[pubsub] listening for commands on: %s\n", cfg.CommandsSubscription)
	err = sub.Receive(ctx, func(ctx context.Context, m *pubsub.Message) {
		// Counted first, so a stale rejection can say how many receive slots
		// were occupied when it refused (staleCommandRejectionMessage).
		pubsubReceiveBusy.Add(1)
		defer pubsubReceiveBusy.Add(-1)
		// Panic recovery to prevent app crash on unhandled errors
		defer func() {
			if r := recover(); r != nil {
				fmt.Printf("[pubsub] PANIC in message handler: %v\n", r)
				m.Nack() // Let Pub/Sub redeliver
			}
		}()

		// Reject oversized messages as a defense against memory exhaustion from
		// malformed or unexpectedly large Pub/Sub messages.
		//
		// Sized to accommodate large positional args — specifically the
		// kickoff-brief pattern in ai-service's TerminalWithFeatureDetailsTool,
		// which passes a verbatim feature spec (tens to hundreds of KB) as
		// args[0] so claude can be seeded with the signed-off doc without
		// AI paraphrasing. Briefs over ~78 KB were previously silently dropped
		// here and stranded the session at status=starting forever.
		//
		// 1 MB matches the next natural ceiling for normal commands:
		// Firestore's per-document cap, which terminal-service hits when it
		// writes args onto the terminalSession doc. If something ever exceeds
		// 1 MB the Firestore write will throw a clear error instead of the
		// silent pubsub drop.
		//
		// CLI usage refresh commands can carry the database-backed catalog and
		// do not write args to terminalSession, so they share the larger bounded
		// catalog cap used by /auth/token. Anything beyond that cap is rejected
		// before normal processing, with a refresh failure result when possible
		// so the backend's in-flight marker is not orphaned.
		if len(m.Data) > maxPubSubCatalogMessageBytes {
			fmt.Printf("%s[aiexpedite] Oversized message rejected (%d bytes)%s\n",
				colorRed, len(m.Data), colorReset)

			// Surface the rejection to terminal-service so the session
			// fails fast with a clear error instead of stranding at
			// status=starting forever — that silent-drop mode is exactly
			// what raising the 64 KB cap was meant to fix, so we don't
			// want to re-introduce it for payloads above 1 MB.
			//
			// Best-effort parse: pubsub already caps payloads at 10 MB,
			// so the memory cost of unmarshaling a rejected message is
			// bounded. If the JSON is malformed, or if the command is neither
			// a refresh nor session-routed command, fall through to the bare
			// ack because we have nothing to fail.
			var cmd commandMsg
			if err := json.Unmarshal(m.Data, &cmd); err == nil {
				message := commandPayloadTooLargeMessage(len(m.Data), maxPubSubCatalogMessageBytes)
				if cmd.Command == "__cli_usage_refresh__" {
					if !canPublishSignedCLIUsageFailure(cmd, cfg) {
						m.Ack()
						return
					}
					release, allowed := beginTrackedRejectionPublish()
					if !allowed {
						m.Nack()
						return
					}
					defer release()
					if err := publishCLIUsageRefreshFailure(ctx, topic, cmd, cfg, message); err != nil {
						m.Nack()
					} else {
						m.Ack()
					}
					return
				}
				if cmd.SessionID != "" {
					release, allowed := beginTrackedRejectionPublish()
					if !allowed {
						m.Nack()
						return
					}
					defer release()
					publishSessionError(ctx, topic, cmd, message)
				}
			}

			m.Ack() // Ack so it isn't redelivered forever
			return
		}

		// Parse command silently (verbose logging removed in v0.4.12)
		var cmd commandMsg
		if err := json.Unmarshal(m.Data, &cmd); err != nil {
			fmt.Printf("%s[aiexpedite] Bad command payload: %v%s\n", colorRed, err, colorReset)
			if len(m.Data) > maxPubSubCommandMessageBytes {
				m.Ack()
				return
			}
			m.Nack()
			return
		}
		if messageSizeLimit := pubSubMessageSizeLimit(cmd); len(m.Data) > messageSizeLimit {
			fmt.Printf("%s[aiexpedite] Oversized message rejected (%d bytes)%s\n",
				colorRed, len(m.Data), colorReset)

			message := commandPayloadTooLargeMessage(len(m.Data), messageSizeLimit)
			if cmd.Command == "__cli_usage_refresh__" {
				if !canPublishSignedCLIUsageFailure(cmd, cfg) {
					m.Ack()
					return
				}
				release, allowed := beginTrackedRejectionPublish()
				if !allowed {
					m.Nack()
					return
				}
				defer release()
				if err := publishCLIUsageRefreshFailure(ctx, topic, cmd, cfg, message); err != nil {
					m.Nack()
				} else {
					m.Ack()
				}
				return
			}
			if cmd.SessionID != "" {
				release, allowed := beginTrackedRejectionPublish()
				if !allowed {
					m.Nack()
					return
				}
				defer release()
				publishSessionError(ctx, topic, cmd, message)
			}
			m.Ack()
			return
		}

		// ─── Offline Guard ───────────────────────────────────────────────
		// Once the agent is in offline mode (user clicked "Disconnect from
		// cloud" or graceful shutdown is in progress), suppress ALL command
		// processing — including pings. A late pong arriving after the
		// backend has set offlineSince would otherwise resurrect this device
		// in the eyes of /device/has-online and reservation.service. We Ack
		// to drain the message from the subscription instead of Nacking,
		// since Nacking would just trigger redelivery and a hot loop.
		if IsOffline() {
			fmt.Printf("%s[pubsub] Offline mode — suppressing %s (id=%s) and Acking%s\n",
				colorYellow, cmd.Command, cmd.ID, colorReset)
			m.Ack()
			return
		}
		// ─────────────────────────────────────────────────────────────────

		// ─── Priority Ping Handler ───────────────────────────────────────
		// Process pings BEFORE staleness/rate-limit/signature checks so that
		// online-status pings are never delayed by a backlog of stale commands
		// in the Pub/Sub queue.
		if cmd.Command == "__ping__" {
			// Defense-in-depth: re-check IsOffline immediately before
			// publishing the pong. SetOffline can flip while we're in this
			// handler, and a stale pong is the exact failure mode that
			// resurrects a disconnected device.
			if IsOffline() {
				fmt.Printf("%s[pubsub] Offline mode — dropping ping pong (id=%s)%s\n",
					colorYellow, cmd.ID, colorReset)
				m.Ack()
				return
			}
			res := pongResult(cmd)
			if err := publishMsg(ctx, topic, res); err != nil {
				fmt.Printf("%s[aiexpedite] Ping publish error: %v%s\n", colorRed, err, colorReset)
			}
			m.Ack()
			return
		}
		// ─────────────────────────────────────────────────────────────────

		// ─── Command Staleness Check ──────────────────────────────────────
		// Reject commands older than maxCommandAgeSec to prevent processing
		// stale queued commands when terminal reconnects after being offline.
		//
		// Exempt server-internal demand commands (__cli_usage_refresh__,
		// __env_inspect__): they MUST always publish a correlated result
		// carrying refreshId so the backend can clear its in-flight / pending
		// marker. A generic "stale" rejection here would orphan that marker and
		// block the loop until its timeout. See isInternalDemandCommand.
		//
		// Follow-up protocol messages keep their own (longer) window for the
		// reason commandMaxAgeSec documents.
		maxAgeSec := commandMaxAgeSec(cmd)
		if !isInternalDemandCommand(cmd.Command) && isCommandStaleAfter(cmd.Ts, maxAgeSec, commandMaxFutureSkewSec(cmd)) {
			ageSec := (time.Now().UnixMilli() - cmd.Ts) / 1000
			busy, slots := pubsubReceiveOccupancy()
			fmt.Printf("%s[aiexpedite] Stale command rejected (age: %ds, max: %ds, receive slots busy: %d of %d)%s\n",
				colorYellow, ageSec, maxAgeSec, busy, slots, colorReset)

			// Send stale response back to user
			res := makeRejectionResult(
				cmd,
				cfg.AgentID,
				"stale",
				"STALE",
				staleCommandRejectionMessage(ageSec, maxAgeSec, busy, slots),
			)
			releasePublish, allowed := beginTrackedRejectionPublish()
			if !allowed {
				m.Nack()
				return
			}
			defer releasePublish()
			// The browser front door waits on its own result, not the topic.
			globalBrowserDispatcher.refuseBeforeAdmission(cmd, cfg.AgentID, cfg.CommandSecret,
				browserErrCommandTimeout, browserStaleRefusal)
			if err := publishMsg(ctx, topic, res); err != nil {
				m.Nack()
			} else {
				m.Ack()
			}
			return
		}
		// ─────────────────────────────────────────────────────────────────

		// ─── Per-UID Rate Limiting ─────────────────────────────────────────
		// Exempt server-internal demand commands for the same reason as the
		// staleness check above — a "rate_limited" rejection would not carry
		// refreshId and would orphan the backend's in-flight / pending marker.
		//
		// Follow-up protocol commands are exempt as well: the broker needs a
		// protocol answer (relay_follow_up_ack / an outcome-bearing
		// relay_turn_ack) for each of them, and a generic rejection carries
		// none, so a limiter exhausted by other traffic could leave an attempt
		// unsettled until it expires. They are bounded at the source (at most
		// a handful pending per session) and still face the signature check.
		// A browser `stop` is exempt too: a person must always be able to halt
		// the agent in their Chrome, however busy the limiter is.
		if !isInternalDemandCommand(cmd.Command) && !isFollowUpProtocolCommand(cmd) && !isBrowserStopCommand(cmd) && !checkRateLimit(cmd.UID, cmd.AgentID, cfg) {
			fmt.Printf("%s[aiexpedite] Rate limit exceeded%s\n", colorYellow, colorReset)

			// Send rate_limited response back to user for immediate feedback
			res := makeRejectionResult(
				cmd,
				cfg.AgentID,
				"rate_limited",
				"RATE_LIMITED",
				"Command rate limit exceeded. Please wait before retrying.",
			)
			releasePublish, allowed := beginTrackedRejectionPublish()
			if !allowed {
				m.Nack()
				return
			}
			defer releasePublish()
			// The browser front door waits on its own result, not the topic.
			globalBrowserDispatcher.refuseBeforeAdmission(cmd, cfg.AgentID, cfg.CommandSecret,
				browserErrDeviceOffline, browserRateLimitedRefusal)
			if err := publishMsg(ctx, topic, res); err != nil {
				m.Nack()
			} else {
				m.Ack()
			}
			return
		}
		// ─────────────────────────────────────────────────────────────────

		// ─── Command Signature Verification ──────────────────────────────
		// If agent has a secret configured, ALL commands MUST be signed (strict mode)
		if cfg.CommandSecret != "" {
			// Check if command is targeted at this agent.
			// With per-agent subscriptions this should rarely happen — silently ack
			// instead of publishing a competing "unauthorized" result that races
			// with the correct agent's response.
			if cmd.AgentID != "" && cmd.AgentID != cfg.AgentID {
				fmt.Printf("%s[aiexpedite] Ignoring command for different agent (got %s, I am %s)%s\n",
					colorYellow, cmd.AgentID, cfg.AgentID, colorReset)
				m.Ack()
				return
			}

			// Verify signature (strict mode - no signature = reject)
			if cmd.Signature == "" {
				fmt.Printf("%s[aiexpedite] Command missing signature%s\n", colorRed, colorReset)
				if isSigFailRateLimited() {
					fmt.Printf("%s[aiexpedite] Rate-limiting unauthorized responses%s\n", colorYellow, colorReset)
					m.Ack()
					return
				}
				res := makeRejectionResult(
					cmd,
					cfg.AgentID,
					"unauthorized",
					"UNAUTHORIZED",
					"Command rejected: signature required but not provided",
				)
				releasePublish, allowed := beginTrackedRejectionPublish()
				if !allowed {
					m.Nack()
					return
				}
				defer releasePublish()
				if err := publishMsg(ctx, topic, res); err != nil {
					m.Nack()
				} else {
					m.Ack()
				}
				return
			}

			if !verifySignature(cmd, cfg.CommandSecret) {
				fmt.Printf("%s[aiexpedite] Invalid command signature%s\n", colorRed, colorReset)
				if isSigFailRateLimited() {
					fmt.Printf("%s[aiexpedite] Rate-limiting unauthorized responses%s\n", colorYellow, colorReset)
					m.Ack()
					return
				}
				res := makeRejectionResult(
					cmd,
					cfg.AgentID,
					"unauthorized",
					"UNAUTHORIZED",
					"Command rejected: invalid signature",
				)
				releasePublish, allowed := beginTrackedRejectionPublish()
				if !allowed {
					m.Nack()
					return
				}
				defer releasePublish()
				if err := publishMsg(ctx, topic, res); err != nil {
					m.Nack()
				} else {
					m.Ack()
				}
				return
			}
			// Signature verified - proceed silently
		}
		// ─────────────────────────────────────────────────────────────────

		// ─── Relay Ack Watermark ─────────────────────────────────────────
		// A signed `ackedTurnIds` names relay turns whose ack the broker has
		// recorded; delete exactly those inbox rows (relay_turn_inbox.go).
		// Over-cap is refused outright — truncating would keep rows the
		// broker believes confirmed. Applied only when the HMAC above covered
		// it: with no command secret nothing is authenticated, so the rows
		// are left to TTL / teardown.
		if len(cmd.AckedTurnIds) > 0 {
			if err := checkRelayAckWatermark(cmd); err != nil {
				fmt.Printf("%s[relay-inbox] %v%s\n", colorRed, err, colorReset)
				res := makeRejectionResult(
					cmd,
					cfg.AgentID,
					"error",
					"ACK_WATERMARK_TOO_LARGE",
					"Command rejected: "+err.Error(),
				)
				releasePublish, allowed := beginTrackedRejectionPublish()
				if !allowed {
					m.Nack()
					return
				}
				defer releasePublish()
				if err := publishMsg(ctx, topic, res); err != nil {
					m.Nack()
				} else {
					m.Ack()
				}
				return
			}
			applyRelayAckWatermark(globalRelayTurnInbox, cmd, cfg.CommandSecret != "")
		}
		// ─────────────────────────────────────────────────────────────────

		// ─── Read-Only Gate ──────────────────────────────────────────────
		// A command that asks to run read-only and cannot — any type but a
		// generic session_start, a TTY, a resume, anything but the bare
		// `claude` / `codex`, Codex on Windows — is refused HERE, before work
		// admission, the internal demand commands, the approval dialog and
		// every dispatcher, so no route runs it writable. A __ping__ is
		// answered above and runs nothing. Applied in unsigned mode too:
		// refusing an unauthenticated readOnly can only make the agent safer.
		if refuseReadOnlyCommand(ctx, topic, m, cmd, cfg) {
			return
		}
		// ─────────────────────────────────────────────────────────────────

		// ─── Update-Drain Admission Gate ─────────────────────────────────
		// While an automatic update is draining this device, refuse NEW work
		// starts (one-shot execute + every *_start session family) but keep
		// delivering continuation / operational traffic so accepted sessions
		// can finish. This is the single admission boundary — see drain.go.
		// For accepted work starts, releaseWork counts the work for exactly
		// this callback's lifetime so ActiveWork() holds the drain open until
		// the one-shot completes (or the session is handed to its manager).
		admitted, releaseWork := admitWork(cmd)
		if !admitted {
			if releaseWork == nil {
				// Replacement already owns the sealed drain. Nack the message so
				// Pub/Sub keeps and redelivers it to the replacement process.
				m.Nack()
				return
			}
			defer releaseWork()
			fmt.Printf("%s[pubsub] Draining for update — refusing new work start %q (type=%q, id=%s)%s\n",
				colorYellow, cmd.Command, cmd.Type, cmd.ID, colorReset)
			if cmd.Command == browserDeviceCommand && cfg.CommandSecret != "" {
				// The browser front door waits on its own result, not the topic.
				globalBrowserDispatcher.refuseWhileDraining(cmd)
			}
			res := makeRejectionResult(
				cmd,
				cfg.AgentID,
				"draining",
				"AGENT_DRAINING",
				"Device is finishing current work before updating; new work is temporarily unavailable. Please retry.",
			)
			if err := publishMsg(ctx, topic, res); err != nil {
				m.Nack()
			} else {
				m.Ack()
			}
			return
		}
		if releaseWork != nil {
			defer releaseWork()
		}
		// ─────────────────────────────────────────────────────────────────

		if cmd.Command == "__cli_usage_refresh__" {
			// Demand-driven CLI usage refresh from the backend's
			// Active/Idle state machine (see terminal-service's
			// cliUsageActiveLoop.service.js). We gather CLI-usage ONLY
			// — no CPU/memory/runtime probing — and publish a
			// __cli_usage_refresh_result__ message carrying the
			// refreshId so the backend can drop stale results and
			// clear the in-flight marker.
			//
			// IMPORTANT: always publish a result, even on failure. The
			// backend's in-flight marker would otherwise stick until
			// the 60s timeout and the next scheduled tick.
			//
			// Nack on publish failure so Pub/Sub redelivers the
			// command — otherwise a transient publish error would
			// leave the backend's cliUsageInFlightSince stuck and the
			// next scheduler tick blocked behind the in-flight guard.
			if err := handleCLIUsageRefreshCommand(ctx, topic, cmd, cfg); err != nil {
				m.Nack()
			} else {
				m.Ack()
			}
			return
		}

		if cmd.Command == cliSmokeCommand {
			// CLI-maintenance smoke probe (pre/post CLI upgrade). Spends at
			// most one inference turn — the per-CLI cooldown inside
			// runCLISmoke replays the last verdict for a caller that asks
			// again too soon, so a retry storm cannot drain the user's own
			// subscription quota. Like the other demand commands it always
			// publishes a correlated result; nack on publish failure so
			// Pub/Sub redelivers rather than orphaning the pending marker.
			if err := handleCLISmokeCommand(ctx, topic, cmd, cfg); err != nil {
				m.Nack()
			} else {
				m.Ack()
			}
			return
		}

		if isWhatsAppCommand(cmd.Command) {
			// Personal WhatsApp commands (whatsapp_commands.go). The
			// device reports back over POST /device/:agentId/whatsapp/sync,
			// so nothing is published here. A link start is acked only once
			// its runner is persisted and pairing has begun (a crash before
			// that redelivers it), a confirmed send once its outcome is
			// recorded and reported (whatsapp_send.go); the others once the
			// supervisor has them. A link start or a send that lands before a
			// reconnect clears the pause is nacked so it is redelivered rather
			// than dropped.
			//
			// A send acts for the person in their own WhatsApp, so like a
			// worktree or browser command it never runs unsigned (its result
			// could not be signed either): refused when this agent holds no
			// command secret.
			if cmd.Command == whatsAppSendTextCommand && cfg.CommandSecret == "" {
				logWhatsApp("-", "send refused: this agent has no command secret, so the command is unauthenticated")
				m.Ack()
				return
			}
			// Only terminal-service's WhatsApp front door publishes these
			// (isWhatsAppFrontDoorCommand); one from a generic command path is
			// dropped, never retried.
			if !isWhatsAppFrontDoorCommand(cmd) {
				logWhatsApp("-", "command "+cmd.Command+" refused: not published by the WhatsApp front door")
				m.Ack()
				return
			}
			if handleWhatsAppCommand(cmd) {
				m.Ack()
			} else {
				m.Nack()
			}
			return
		}

		if cmd.Command == browserDeviceCommand {
			// Browser control (browser_commands.go): the AI working in the
			// person's own Chrome. Signed like every command and refused when
			// this agent holds no command secret (its result could not be
			// signed). The op runs on its own goroutine and reports over POST
			// /device/:agentId/browser/result, so nothing is published here and
			// the message is acked at once; a redelivery is recognised by its
			// commandId and ignored.
			//
			// Only terminal-service's browser front door publishes these
			// (isBrowserFrontDoorCommand); one from a generic command path is
			// dropped, never run and never retried.
			if cfg.CommandSecret == "" {
				fmt.Printf("%s[browser] refused: this agent has no command secret%s\n", colorYellow, colorReset)
			} else if !isBrowserFrontDoorCommand(cmd) {
				fmt.Printf("%s[browser] refused: not published by the browser front door%s\n", colorYellow, colorReset)
			} else {
				handleBrowserCommand(cmd)
			}
			m.Ack()
			return
		}

		if cmd.Command == "__env_inspect__" {
			// Read-only workstation inspection for the Environment Setup
			// capability. Gathers machine info + readiness verdict and
			// publishes an __env_inspect_result__ carrying the report. Like
			// __cli_usage_refresh__ it always publishes a result so the
			// backend's pending marker never sticks; nack on publish failure
			// so Pub/Sub redelivers.
			if err := handleEnvInspectCommand(ctx, topic, cmd, cfg); err != nil {
				m.Nack()
			} else {
				m.Ack()
			}
			return
		}

		if cmd.Command == cliSessionsDiscoverCommand || cmd.Command == cliSessionProbeCommand {
			// Read-only coding-session discovery / probe (cli_session_discovery.go).
			// Always publishes one correlated result; nack on a publish
			// failure so Pub/Sub redelivers.
			handler := handleCliSessionsDiscoverCommand
			if cmd.Command == cliSessionProbeCommand {
				handler = handleCliSessionProbeCommand
			}
			if err := handler(ctx, topic, cmd, cfg); err != nil {
				m.Nack()
			} else {
				m.Ack()
			}
			return
		}

		// ─── Interactive Session Routing ─────────────────────────────────
		// Route session_* and codex_appserver_* commands to their respective
		// managers instead of shell execution. Long-running entry-point
		// commands (session_start and codex_appserver_start) are gated
		// through the allowlist + user approval dialog before dispatch; all
		// other interactive commands (session_input / session_signal /
		// session_end / codex_appserver_send / codex_appserver_end) flow
		// through directly because they target an already-allowed session.
		if cmd.Type != "" && cmd.Type != "execute" {
			// A session fenced by a Move / max-park end (reported on /online,
			// fenced_sessions.go) accepts nothing but its END: its run has
			// moved on, so a late input must not drive the old CLI.
			// Until an /online fence report is accepted on this connection
			// the fence set may be incomplete: hold (then Nack) everything
			// but END.
			if holdForFenceReport(ctx, m, cmd, fenceReportGateWait) {
				return
			}
			if refuseFencedSessionCommand(ctx, topic, m, cmd, cfg) {
				return
			}
			if refuseCwdOutsideFence(ctx, topic, m, cmd, cfg) {
				return
			}
			if proceed := gateSessionEntryCommand(ctx, topic, m, cmd, cfg); !proceed {
				return
			}
			if !handleSessionCommand(ctx, topic, cmd, cfg) {
				m.Nack()
				return
			}
			m.Ack()
			return
		}
		// ─────────────────────────────────────────────────────────────────

		// ─── Command Allow List Validation ───────────────────────────────
		// A high-risk (destructive) Environment Setup step ALWAYS shows the
		// native approval dialog — in addition to the chat-side scoped
		// confirmation the backend already enforced — even if the raw command
		// would otherwise be allowlisted. The riskLevel is HMAC-signed so it
		// can't be stripped to skip this gate. See requiresNativeApprovalForStep.
		//
		// The setup checklist's built-in device commands (env_setup_commands.go)
		// are not raw command lines, so the allow list does not apply to them;
		// they take the native dialog exactly when their effective risk demands
		// it — always for a sign-in (external_write).
		gate := executeApprovalGate(cfg, defaultAllowList, cmd)
		setupDeviceCmd := gate.DeviceCommand
		if gate.Needed {
			// Command not in allow list (or high-risk step) - show approval dialog

			// Get timeout settings from config
			timeoutSec := cfg.ApprovalTimeoutSec
			if timeoutSec <= 0 {
				timeoutSec = 60
			}

			// Show approval dialog. Bracket it as active work so an automatic
			// update never restarts the process while the user is still
			// reading the dialog (drain.go).
			trackApprovalStart()
			result := commandApprovalDialogFn(gate.DialogCommand, gate.DialogArgs, timeoutSec)
			trackApprovalEnd()

			// Resolve the allow-on-timeout policy — deliberately NOT honored for
			// destructive Environment Setup steps (see applyTimeoutPolicy).
			result = applyTimeoutPolicy(result, cfg, gate.PolicyCommand)

			switch result {
			case ApprovalDeny:
				fmt.Printf("%s[aiexpedite] Command denied by user%s\n", colorYellow, colorReset)

				// Send denial result back to backend
				res := makeRejectionResult(
					cmd,
					cfg.AgentID,
					"denied",
					"ALLOWLIST_DENIED",
					"Command denied by user: not in allow list",
				)
				if err := publishMsg(ctx, topic, res); err != nil {
					m.Nack()
				} else {
					m.Ack()
				}
				return

			case ApprovalAlways:
				// defaultAllowList can be nil here when the allowlist is
				// disabled and this dialog was reached solely via
				// requiresNativeApprovalForStep (forced-native high-risk step) —
				// InitAllowList is skipped in that config. Guard persistence
				// like the session path does rather than panic (which would
				// nack/redeliver the setup step forever).
				// A device command is not a command line, so there is no pattern
				// to remember (and a sign-in prompts every time regardless).
				if defaultAllowList != nil && !setupDeviceCmd {
					pattern := GeneratePatternFromCommand(cmd.Command, cmd.Args)
					if err := defaultAllowList.AddPattern(pattern); err != nil {
						fmt.Printf("%s[aiexpedite] Failed to add pattern to allow list: %v%s\n", colorYellow, err, colorReset)
					}
				}
				// Fall through to execute

			case ApprovalOnce:
				// User approved - proceed silently
			}
		}
		// ─────────────────────────────────────────────────────────────────

		// Display decoded command in green with ">" prefix
		cmdDisplay := cmd.Command
		if len(cmd.Args) > 0 {
			cmdDisplay += " " + strings.Join(cmd.Args, " ")
		}
		// Decode Base64-encoded PowerShell commands for readability
		if strings.ToLower(cmd.Command) == "powershell" && len(cmd.Args) >= 2 {
			if strings.ToLower(cmd.Args[0]) == "-encodedcommand" {
				cmdDisplay = decodeBase64PowerShell(cmd.Args[1])
			}
		}
		// Always redact sensitive data before printing — debug mode shows more
		// detail but still must not leak credentials to the console.
		fmt.Printf("%s> %s%s\n", colorGreen, redactSensitiveData(cmdDisplay), colorReset)

		// Debug mode: show raw command details (redacted)
		if cfg.DebugMode {
			redactedArgs := make([]string, len(cmd.Args))
			for i, a := range cmd.Args {
				redactedArgs[i] = redactSensitiveData(a)
			}
			fmt.Printf("%s[DEBUG] Raw command: %s%s\n", colorMagenta, redactSensitiveData(cmd.Command), colorReset)
			fmt.Printf("%s[DEBUG] Args: %v%s\n", colorMagenta, redactedArgs, colorReset)
			fmt.Printf("%s[DEBUG] Cwd: %s%s\n", colorMagenta, cmd.Cwd, colorReset)
		}

		// Capture command start time for the file-upload mtime filter — any
		// media file written under workDir during this command's lifetime
		// gets picked up, regardless of which subdirectory the framework or
		// the user's custom config chose.
		cmdStartedAt := time.Now()

		// Execute command (silently - no internal logs). Routes tty=true to the
		// PTY path; all other commands take the hardened pipe path. The setup
		// checklist's device commands are intercepted here and never exec'd.
		var out string
		var execErr error
		// ranIn is the working directory the command actually ran in, as
		// resolveWorkDir decided it — the authoritative value the result and
		// the upload scan below are both derived from, never a second lookup.
		// A device command never execs, so it has none.
		var ranIn string
		if setupDeviceCmd {
			devCtx, devCancel := context.WithTimeout(context.Background(), resolveExecTimeout(cmd.TimeoutMs))
			out, execErr = runInterceptedDeviceCommand(devCtx, cfg, cmd)
			devCancel()
		} else {
			out, ranIn, execErr = executeTerminalCommand(cfg, cmd)
		}

		// Debug mode: show raw output details (redacted)
		if cfg.DebugMode {
			fmt.Printf("%s[DEBUG] Output length: %d bytes%s\n", colorMagenta, len(out), colorReset)
			// The error embeds the command's output (ExitCodeError), stderr included.
			errText := "<nil>"
			if execErr != nil {
				errText = redactSensitiveData(execErr.Error())
			}
			fmt.Printf("%s[DEBUG] Error: %s%s\n", colorMagenta, errText, colorReset)
			// Show raw output with visible control characters (redacted)
			fmt.Printf("%s[DEBUG] Raw output (quoted): %q%s\n", colorMagenta, redactSensitiveData(out), colorReset)
		}

		// Show output or terminal error — always redact before printing to
		// the local console so that credentials in error messages (e.g. a
		// failed psql connection string) are never written to the screen.
		if execErr != nil {
			fmt.Printf("%s%s%s\n", colorRed, redactSensitiveData(execErr.Error()), colorReset)
			if out != "" {
				fmt.Println(redactSensitiveData(out))
			}
		} else if out != "" {
			fmt.Println(redactSensitiveData(out))
		}

		// Redact sensitive data from output before publishing to Pub/Sub. A
		// device command's JSON was redacted value by value before encoding
		// (runEnvSetupDeviceCommand); a whole-output pass would let a `\S+`
		// pattern run across JSON punctuation and corrupt the document.
		redactedOut := redactSensitiveData(out)
		if setupDeviceCmd {
			redactedOut = out
		}

		res := resultMsg{
			ID:          cmd.ID,
			WorkspaceID: cmd.WorkspaceID,
			UID:         cmd.UID,
			Output:      redactedOut,
			Status:      "success",
			Ts:          time.Now().UnixMilli(),
			Version:     Version,
			Cwd:         reportedCommandCwd(cwdScopeFor(cmd), ranIn),
		}
		if execErr != nil {
			res.Status = "error"
			res.Output = redactSensitiveData(execErr.Error()) + "\n" + redactedOut
		}

		// File upload integration. Note: this block intentionally runs even
		// when res.Status == "error". A failing UI test that captured a
		// screenshot right before crashing is exactly the case where we
		// MOST want the image to reach the orchestrator — gating on a
		// successful exit code was the previous behavior, and it dropped
		// screenshots from the crashes we most needed to debug.
		if cfg.EnableFileUpload && !setupDeviceCmd {
			// Resolve a single scan dir from the AUTHORITATIVE directory the
			// command ran in (commandUploadScanRoot): the sender's own
			// post-`cd` cwd when it has one, else `ranIn` itself. A signed
			// cwd is still answered from `ranIn` alone — no longer because the
			// scope selector is unauthenticated (`executionID` is signed now),
			// but because an approved, disk-gated step must be scanned where
			// its signed cwd put it, whoever chose the scope.
			// Roots are never scanned together — walking the default home
			// tree on top of the real exec dir would sweep up unrelated fresh
			// media and make detection expensive. A command the
			// feature-folder fence refused walks nothing at all
			// (commandArtifactScanRoot).
			var files []string
			if effectiveDir, scan := commandArtifactScanRoot(cfg, cmd, ranIn, execErr); scan {
				files = scanCommandArtifacts(cmd.ID, effectiveDir, cmdStartedAt, sessionArtifactCollectTimeout)
			}
			if len(files) > 0 {
				// Security: Block file upload if workspaceID is missing
				workspaceID := extractWorkspaceID(cmd)
				if workspaceID == "" {
					fmt.Println("[file-upload] BLOCKED - no workspaceID provided (security: refusing to upload to default bucket)")
				} else {
					fmt.Printf("[file-upload] Detected %d output files, uploading to GCS (workspace: %s)...\n", len(files), workspaceID)

					// Get reusable GCS client (much faster than creating per command)
					// Use a background context for uploads: the message handler ctx may be
					// cancelled mid-upload by the Pub/Sub library if acknowledgement takes
					// too long, which would silently abort the transfer.
					uploadCtx, uploadCancel := context.WithTimeout(context.Background(), 5*time.Minute)
					// Explicit call rather than defer: defer inside the sub.Receive
					// callback goroutine would not fire until the receive loop exits,
					// leaking the context for the entire Pub/Sub connection lifetime.
					storageClient, storageErr := GetStorageClient(uploadCtx)
					if storageErr != nil {
						uploadCancel()
						fmt.Printf("[file-upload] Failed to get storage client: %v\n", storageErr)
					} else {
						// Don't close - client is reused globally

						// Create logger
						logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

						// Upload files
						uploadResult := UploadFiles(
							uploadCtx,
							storageClient,
							cfg.StorageBucket,
							files,
							workspaceID,
							cmd.ID,
							logger,
						)
						uploadCancel()

						res.Files = uploadResult.Successful
						res.UploadErrors = uploadResult.Failed

						if len(uploadResult.Failed) > 0 && len(uploadResult.Successful) > 0 {
							res.Status = "partial"
						} else if len(uploadResult.Failed) > 0 && len(uploadResult.Successful) == 0 {
							res.Status = "error"
							res.Output += fmt.Sprintf("\n[file-upload] All file uploads failed: %d errors", len(uploadResult.Failed))
						}

						fmt.Printf("[file-upload] Upload complete: %d successful, %d failed\n",
							len(uploadResult.Successful), len(uploadResult.Failed))
						for _, ue := range uploadResult.Failed {
							fmt.Printf("[file-upload] FAILED: %s - %s\n", ue.File, ue.Error)
						}
					}
				}
			}
		}

		// Publish result using a background context to ensure delivery even during
		// shutdown — the message handler's ctx may be cancelled before we finish.
		// Explicit cancel (not defer): defer inside sub.Receive callback goroutines
		// does not fire until the receive loop exits, leaking the context.
		publishCtx, publishCancel := context.WithTimeout(context.Background(), 30*time.Second)
		pubErr := publishMsg(publishCtx, topic, res)
		publishCancel()
		if pubErr != nil {
			// Publish failed — Nack so Pub/Sub redelivers and the agent retries.
			m.Nack()
			return
		}
		m.Ack()
	})

	// Return nil on clean shutdown, error otherwise
	if ctx.Err() != nil && !IsOffline() {
		return nil // Clean shutdown
	}
	return err
}

/* --------------------------------------------------------------------------
   PowerShell CLIXML Handling
   -------------------------------------------------------------------------- */

// filterCLIXML removes CLIXML blocks from output, keeping only meaningful content.
// CLIXML is PowerShell's XML format for progress/verbose messages on stderr.
func filterCLIXML(content string) string {
	lines := strings.Split(content, "\n")
	var filtered []string
	inCLIXML := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)

		// Start of CLIXML block
		if strings.HasPrefix(trimmed, "#< CLIXML") {
			inCLIXML = true
			continue
		}

		// End of CLIXML block (closing tag)
		if inCLIXML && strings.HasPrefix(trimmed, "</Objs>") {
			inCLIXML = false
			continue
		}

		// Skip lines inside CLIXML
		if inCLIXML {
			continue
		}

		// Keep non-CLIXML content
		filtered = append(filtered, line)
	}

	return strings.Join(filtered, "\n")
}

/* --------------------------------------------------------------------------
   PowerShell Command Encoding
   -------------------------------------------------------------------------- */

// encodeForPowerShell converts a script to Base64 UTF-16LE format for use with
// PowerShell's -EncodedCommand parameter. This prevents all shell escaping issues
// with special characters like $, `, ", ', etc.
func encodeForPowerShell(script string) string {
	// Convert to UTF-16LE (PowerShell's expected encoding)
	utf16leRunes := utf16.Encode([]rune(script))
	bytes := make([]byte, len(utf16leRunes)*2)
	for i, r := range utf16leRunes {
		bytes[i*2] = byte(r)
		bytes[i*2+1] = byte(r >> 8)
	}
	return base64.StdEncoding.EncodeToString(bytes)
}

// decodeBase64PowerShell decodes a Base64 UTF-16LE encoded PowerShell script.
// Returns the decoded script or an error indicator if decoding fails.
func decodeBase64PowerShell(encoded string) string {
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "[decode error]"
	}
	// Convert UTF-16LE to string
	if len(decoded)%2 != 0 {
		return "[invalid encoding]"
	}
	u16s := make([]uint16, len(decoded)/2)
	for i := 0; i < len(u16s); i++ {
		u16s[i] = uint16(decoded[i*2]) | uint16(decoded[i*2+1])<<8
	}
	return string(utf16.Decode(u16s))
}

// decodeBase64PowerShellStrict is the same as decodeBase64PowerShell but returns
// a real error instead of a magic sentinel string. Used by the stdin-pipe
// fallback path where a decode failure must abort the call rather than be
// silently forwarded to PowerShell as a literal "[decode error]" script.
func decodeBase64PowerShellStrict(encoded string) (string, error) {
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("base64 decode: %w", err)
	}
	if len(decoded)%2 != 0 {
		return "", errors.New("invalid UTF-16LE encoding: odd byte length")
	}
	u16s := make([]uint16, len(decoded)/2)
	for i := 0; i < len(u16s); i++ {
		u16s[i] = uint16(decoded[i*2]) | uint16(decoded[i*2+1])<<8
	}
	return string(utf16.Decode(u16s)), nil
}

// encodedCommandFallbackThreshold is the maximum -EncodedCommand argument
// length we'll pass to powershell.exe before falling back to the temp-file
// path. Windows CreateProcess caps lpCommandLine at 32767 chars; 30000 leaves
// ~2KB headroom for the executable path, the leading flags, and a safety
// margin.
const encodedCommandFallbackThreshold = 30000

// Indirection points for tests: the dispatcher in runEncodedPowerShellCommand
// calls these vars rather than the implementations directly so unit tests can
// swap in spies to assert which transport was selected.
var (
	runEncodedPowerShellViaArgFn      = runEncodedPowerShellViaArg
	runPowerShellCommandViaTempFileFn = runPowerShellCommandViaTempFile
	runLocalCommandFallbackFn         = runLocalCommandFallback
)

// runEncodedPowerShellCommand executes a Base64-encoded PowerShell script.
// This is the most reliable way to execute PowerShell commands as it completely
// bypasses all shell escaping issues.
//
// When the encoded script is small enough to fit in a Windows command line
// (<=encodedCommandFallbackThreshold chars) it goes through the standard
// -EncodedCommand argument path. Above that, Windows' CreateProcess cmdline
// cap (~32767 chars) starts rejecting the spawn with "The filename or
// extension is too long", so we decode the script to a temp .ps1 file and
// invoke `powershell.exe -File <path>` instead. The transport differs but
// the semantics (one-shot fresh process, default/empty stdin for any child
// tools spawned by the script, CLIXML filtering, error shape) are identical.
//
// onStart (may be nil) is called with the wrapper process's PID as soon as it
// starts, so an armed Antigravity capture can resolve the agy it runs.
func runEncodedPowerShellCommand(encodedScript string, workDir string, timeout time.Duration, onStart func(pid int)) (string, error) {
	if len(encodedScript) > encodedCommandFallbackThreshold {
		script, decodeErr := decodeBase64PowerShellStrict(encodedScript)
		if decodeErr != nil {
			return "", fmt.Errorf("powershell temp-file fallback: decode failed: %w", decodeErr)
		}
		fmt.Printf("%s[aiexpedite] PowerShell script %d chars encoded — routing via temp .ps1 file (over -EncodedCommand cmdline limit)%s\n", colorCyan, len(encodedScript), colorReset)
		return runPowerShellCommandViaTempFileFn(script, workDir, timeout, onStart)
	}
	return runEncodedPowerShellViaArgFn(encodedScript, workDir, timeout, onStart)
}

// runEncodedPowerShellViaArg invokes powershell.exe with the script passed as
// the -EncodedCommand argument. This is the fast path used for any script
// whose encoded form fits comfortably under the Windows cmdline limit.
// It captures stdout and stderr separately and filters CLIXML progress
// messages to avoid false "exit status 1" errors when commands produce valid
// output.
func runEncodedPowerShellViaArg(encodedScript string, workDir string, timeout time.Duration, onStart func(pid int)) (string, error) {
	// psHostArgs carries `-OutputFormat Text` (no CLIXML stderr) and the
	// process-scoped bypass: -EncodedCommand exempts only this script from
	// execution policy, not the .ps1 files it calls (npm.ps1).
	psArgs := psHostArgs("-EncodedCommand", encodedScript)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	c := exec.CommandContext(ctx, "powershell.exe", psArgs...)
	hideWindow(c)
	// Headless hardening: authoritative non-interactive git/editor/credential env.
	// Command text is base64-encoded here, so no test-runner detection is
	// possible; the git safety overlay still applies.
	hardenNonAgentCommand(c, "")
	if workDir != "" {
		c.Dir = workDir
	}

	// Capture stdout and stderr separately to handle CLIXML filtering
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr

	// Register/deregister the PID so the orphan scanner doesn't flag this
	// short-lived spawn as an orphan if it overlaps with a scan cycle.
	if startErr := c.Start(); startErr != nil {
		return "", startErr
	}
	if c.Process != nil {
		globalProcessRegistry.Register(c.Process.Pid, "pubsub:powershell-encoded")
		defer globalProcessRegistry.Deregister(c.Process.Pid)
	}
	notifyProcessStart(onStart, c)
	err := c.Wait()

	return assemblePowerShellOutput(stdout.String(), stderr.String(), err)
}

// runPowerShellCommandViaTempFile writes the (already decoded) script to a
// temp .ps1 file and invokes `powershell.exe -File <path>`. Used as a
// fallback when the Base64-encoded script is too large to fit on the Windows
// command line.
//
// We deliberately do NOT pipe the script through stdin to `-Command -`:
// PowerShell reading source from stdin shares that pipe with any child
// process started by the script (python, node, ssh, credential prompts,
// etc.), and a child reading stdin can consume the remaining PowerShell
// source instead of seeing the default/empty stdin it would have had on the
// -EncodedCommand path. The temp-file transport preserves the original
// stdin semantics. Error/output semantics match runEncodedPowerShellViaArg
// exactly.
func runPowerShellCommandViaTempFile(script string, workDir string, timeout time.Duration, onStart func(pid int)) (string, error) {
	tmp, err := os.CreateTemp("", "aiexpedite-ps-*.ps1")
	if err != nil {
		return "", fmt.Errorf("powershell temp-file fallback: create temp: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	// UTF-8 BOM tells Windows PowerShell 5.x to read the file as UTF-8
	// rather than the legacy ANSI codepage, so non-ASCII characters in the
	// script survive intact.
	if _, err := tmp.Write([]byte{0xEF, 0xBB, 0xBF}); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("powershell temp-file fallback: write BOM: %w", err)
	}
	if _, err := tmp.WriteString(script); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("powershell temp-file fallback: write script: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("powershell temp-file fallback: close temp: %w", err)
	}

	// psHostArgs' process-scoped bypass matters twice here: `-File` itself is
	// subject to the execution policy (under the default `Restricted` the temp
	// .ps1 would not run at all), and so is any .ps1 the script calls.
	psArgs := psHostArgs("-File", tmpPath)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	c := exec.CommandContext(ctx, "powershell.exe", psArgs...)
	hideWindow(c)
	// Headless hardening: authoritative non-interactive git/editor/credential env.
	hardenNonAgentCommand(c, "")
	if workDir != "" {
		c.Dir = workDir
	}

	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr

	if startErr := c.Start(); startErr != nil {
		return "", startErr
	}
	if c.Process != nil {
		globalProcessRegistry.Register(c.Process.Pid, "pubsub:powershell-tempfile")
		defer globalProcessRegistry.Deregister(c.Process.Pid)
	}
	notifyProcessStart(onStart, c)

	waitErr := c.Wait()
	return assemblePowerShellOutput(stdout.String(), stderr.String(), waitErr)
}

// assemblePowerShellOutput combines stdout/stderr from a one-shot PowerShell
// spawn, filters CLIXML noise out of stderr, and applies the shared
// error-suppression rule: a non-zero exit whose stderr was entirely CLIXML
// progress chatter is cosmetic, not a real failure.
func assemblePowerShellOutput(stdoutStr, stderrStr string, runErr error) (string, error) {
	filteredStderr := filterCLIXML(stderrStr)

	output := stdoutStr
	if strings.TrimSpace(filteredStderr) != "" {
		output += "\n" + filteredStderr
	}

	var finalErr error
	if runErr != nil {
		hasOnlyCLIXML := stderrStr != "" && strings.TrimSpace(filteredStderr) == ""
		if hasOnlyCLIXML {
			finalErr = nil
		} else {
			finalErr = runErr
		}
	}
	return output, finalErr
}

/* --------------------------------------------------------------------------
   cmd.exe Routing for Bash-Style Commands
   On Windows, commands containing && or || are routed through cmd.exe which
   natively supports these operators, avoiding PowerShell < 7 compatibility issues.
   -------------------------------------------------------------------------- */

// isBashStyleCommand detects commands that use bash/cmd syntax incompatible
// with PowerShell < 7, such as && chaining or || chaining.
func isBashStyleCommand(cmdLine string) bool {
	return strings.Contains(cmdLine, " && ") || strings.Contains(cmdLine, " || ")
}

// isPowerShellSpecificCommand checks if a command requires PowerShell.
// These are PowerShell cmdlets and syntax that do not work in cmd.exe.
func isPowerShellSpecificCommand(cmd string) bool {
	cmdLower := strings.ToLower(strings.TrimSpace(cmd))

	// Already explicitly prefixed with powershell
	if strings.HasPrefix(cmdLower, "powershell ") || strings.HasPrefix(cmdLower, "pwsh ") {
		return true
	}

	// PowerShell cmdlets follow Verb-Noun pattern
	psVerbs := []string{
		"get-", "set-", "new-", "remove-", "invoke-",
		"select-", "where-", "foreach-", "format-",
		"write-", "read-", "test-", "start-", "stop-",
		"import-", "export-", "add-", "clear-", "out-",
		"measure-", "sort-", "group-", "compare-",
		"convertto-", "convertfrom-",
	}

	// Check the first token of the command
	firstToken := cmdLower
	if idx := strings.IndexAny(cmdLower, " ;|"); idx != -1 {
		firstToken = cmdLower[:idx]
	}

	for _, verb := range psVerbs {
		if strings.HasPrefix(firstToken, verb) {
			return true
		}
	}

	// PowerShell-specific syntax
	if strings.Contains(cmdLower, "$env:") || strings.Contains(cmdLower, "$_") {
		return true
	}

	return false
}

// runViaShell executes a bash-style (&&/||) command on Windows by spawning a
// one-shot PowerShell process. Prefers pwsh.exe (PS 7+, supports && natively)
// and falls back to powershell.exe only when pwsh.exe is not on PATH.
// powershell.exe is used in preference to cmd.exe so that a failed `cd` (e.g.
// to a non-existent path) sets a non-zero exit code and the error propagates —
// cmd.exe's `cd` exits 0 even on failure, masking the problem.
func runViaShell(cmdLine string, workDir string, timeout time.Duration, onStart func(pid int)) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	psExe := getFallbackPSExe() // prefers pwsh.exe when available
	c := exec.CommandContext(ctx, psExe, psHostArgs("-Command", cmdLine)...)
	hideWindow(c)
	// Headless hardening: authoritative non-interactive git/editor/credential env
	// so git/ssh/credential prompts fail fast rather than blocking.
	hardenNonAgentCommand(c, cmdLine)
	if workDir != "" {
		c.Dir = workDir
	}

	// Use Start/Wait instead of CombinedOutput so we can register the PID
	// with the orphan scanner. CombinedOutput would block before we can
	// access c.Process.
	var combined bytes.Buffer
	c.Stdout = &combined
	c.Stderr = &combined
	if err := c.Start(); err != nil {
		return "", err
	}
	if c.Process != nil {
		globalProcessRegistry.Register(c.Process.Pid, "pubsub:shell")
		defer globalProcessRegistry.Deregister(c.Process.Pid)
	}
	notifyProcessStart(onStart, c)
	err := c.Wait()
	return combined.String(), err
}

// runLocalCommandUnix executes a command directly on macOS/Linux, with no
// PowerShell/cmd.exe wrapping. Stdout and stderr are combined. The process PID
// is registered with the orphan scanner for the lifetime of the command.
//
// Commands arrive already-shaped by the terminal-service normalizer:
//   - direct executables (`git status`, `npm run build`) run as-is
//   - shell built-ins and operator-wrapped commands arrive as `bash -c "..."`
//
// Working-directory tracking across calls (Windows persistent-PS behavior) is
// intentionally not implemented here; each Unix invocation starts fresh from
// `workDir`, which matches typical Unix shell semantics.
func runLocalCommandUnix(cmd string, args []string, workDir string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	c := exec.CommandContext(ctx, cmd, args...)
	hideWindow(c)
	if workDir != "" {
		c.Dir = workDir
	}

	// Headless hardening: authoritative non-interactive git/editor/credential
	// env, EOF stdin, and detachment from any controlling terminal so git/ssh/
	// credential helpers fail fast instead of prompting on /dev/tty and hanging.
	hardenNonAgentCommand(c, effectiveCommandLine(cmd, args))
	// Unix reaps the whole detached process group on timeout. Windows must keep
	// exec.CommandContext's default Process.Kill callback; its process-group
	// helper is intentionally a no-op.
	configureCommandCancellation(c)

	var combined bytes.Buffer
	c.Stdout = &combined
	c.Stderr = &combined

	if startErr := c.Start(); startErr != nil {
		return "", startErr
	}
	if c.Process != nil {
		globalProcessRegistry.Register(c.Process.Pid, "pubsub:unix")
		defer globalProcessRegistry.Deregister(c.Process.Pid)
	}
	// Do not arm until Start succeeds. Arming in runLocalCommand made the
	// immediate probe race ahead of the child and also created a capture for a
	// command that never spawned at all. The capture holds agy's PID: the
	// child's own for a direct `agy …`, resolved from a `bash -c` wrapper.
	capture := armAntigravityCaptureForCommand("local execute", cmd, args)
	if c.Process != nil {
		capture.SetStarted(cmd, c.Process.Pid)
	}
	defer capture.Finish()
	err := c.Wait()
	return combined.String(), err
}

/*
runLocalCommand executes the command using persistent PowerShell for low latency.

	timeoutMs controls the maximum execution time. If 0, defaults to 120 seconds.
*/
// resolveExecTimeout normalizes a caller-supplied timeout (ms) to a bounded
// duration: default 120s when unset, capped at 4h so an unbounded caller cannot
// pin a Pub/Sub receive goroutine (exhausting MaxOutstandingMessages) forever.
func resolveExecTimeout(timeoutMs int64) time.Duration {
	if timeoutMs <= 0 {
		timeoutMs = 120000
	}
	const maxTimeoutMs = 4 * 60 * 60 * 1000 // 4 hours (accommodates long codex runs)
	if timeoutMs > maxTimeoutMs {
		timeoutMs = maxTimeoutMs
	}
	return time.Duration(timeoutMs) * time.Millisecond
}

// resolveWorkDir picks the working directory for a command with tracked-cwd
// support:
//  1. explicit cwd that differs from the config default → use it (user changed settings)
//  2. cwd equals the config default → prefer tracked cwd (user may have cd'd)
//  3. no cwd → tracked cwd or config default
//
// scope is whose tracked cwd steps 2 and 3 may read — the sender's own, so
// another run's `cd` cannot answer here.
func resolveWorkDir(cfg *Config, cwd string, scope cwdScope) string {
	workDir := cwd
	// A signed cwd is authoritative: never substitute a tracked one for it.
	// Ordinary execute frames do not sign `cwd`, so `cd` persistence below is
	// unaffected — there is nothing to protect on those.
	if scope.cwdSigned {
		if workDir == "" && cfg != nil {
			workDir = cfg.WorkingDirectory
		}
		return workDir
	}
	if workDir != "" && cfg != nil && strings.EqualFold(workDir, cfg.WorkingDirectory) {
		if tc := getTrackedCwd(scope); tc != "" {
			workDir = tc
		}
	}
	if workDir == "" {
		if tc := getTrackedCwd(scope); tc != "" {
			workDir = tc
		} else if cfg != nil {
			workDir = cfg.WorkingDirectory
		}
	}
	return workDir
}

// executeTerminalCommand is the single dispatch point for an `execute` command.
// It routes an opt-in tty=true request to the PTY path (macOS/Linux, eligible
// agent commands only) and everything else to the hardened pipe path. Git and
// test runners are forced onto pipes even when tty=true (design guardrail).
//
// It returns the working directory the command actually ran in alongside its
// output. The resolution happens exactly ONCE here, and the caller is handed
// the answer rather than looking the tracked cwd up a second time: the
// post-command upload scan used to re-query that map, and re-deriving a
// security-relevant value is how the two diverged (commandUploadScanRoot).
func executeTerminalCommand(cfg *Config, cmd commandMsg) (string, string, error) {
	// Re-read PATH first so a tool the previous setup step installed resolves
	// here without an agent restart (path_refresh.go). Every transport below —
	// PTY, one-shot shells, the persistent PowerShell (re-synced in Execute) —
	// spawns from this process's PATH.
	refreshCommandPath()
	scope := cwdScopeFor(cmd)
	workDir := resolveWorkDir(cfg, cmd.Cwd, scope)
	// The feature-folder fence (worktree_busy.go): the directory is registered
	// BEFORE anything runs, so a removal of the feature folder it is in
	// answers busy `command` while it runs, and a command inside a folder a
	// removal holds is refused here, having run nothing.
	liveKey := liveWorkDirCommandKey(cmd.ID)
	if err := registerLiveWorkDir(liveKey, workDir); err != nil {
		return "", workDir, err
	}
	defer releaseLiveWorkDir(liveKey)
	// PTY is an allowlist: only a recognized resident TUI agent may run under a
	// PTY. Everything else (git, test runners, bash/sh/PowerShell, ssh, …) stays
	// on the hardened pipe path even with tty=true, so unsigned tty can't flip a
	// utility off the headless hardening.
	if cmd.Tty && isPTYEligibleCommand(cmd.Command, cmd.Args) {
		out, err := runTTYCommandIn(cmd, workDir)
		return out, workDir, err
	}
	out, err := runLocalCommandIn(cmd.Command, cmd.Args, workDir, cmd.TimeoutMs, scope)
	return out, workDir, err
}

// commandUploadScanRoot picks the single directory the post-command upload scan
// walks for media this command produced.
//
// resolved is the authoritative working directory executeTerminalCommand ran
// the command in. A SIGNED cwd (env-setup step, read-only start) is answered
// from it alone.
//
// The original reason was tamper: `executionID` was excluded from the HMAC, so
// a topic writer with no key could append or alter one on a REPLAYED signed
// frame and have that choice decide the scan root. Signing the field closed
// that path (see signaturePayload), but the rule stands on its own, because an
// attacker was never the only way a wrong scope got picked: reading the tracked
// map here lets a directory REMEMBERED from an earlier `cd` under the same
// honest scope answer for a step whose cwd the owner signed. Either way the
// scan misses the command's real artifacts, or walks and uploads fresh media
// out of an unrelated directory, on the Unix, TTY and encoded-PowerShell routes
// that never refresh the tracked entry. The signed cwd is the authority for
// where the command ran, so it is also the authority for where its output is
// looked for (the same reasoning keeps cwdScope.cwdSigned).
//
// For an ordinary frame the precedence is unchanged in effect — a `cd` the
// command performed still wins — but it is read from the sender's OWN key
// (getTrackedCwdExact), which is the only key setTrackedCwd writes. A hit on a
// fallback key is another sender's directory, and resolveWorkDir already
// weighed that chain before the command ran, so `resolved` is the better
// answer: it is also where an explicit cwd that differs from the configured
// default actually took the command.
func commandUploadScanRoot(cfg *Config, scope cwdScope, resolved string) string {
	if !scope.cwdSigned {
		if tracked := getTrackedCwdExact(scope); tracked != "" {
			return tracked
		}
	}
	if resolved != "" {
		return resolved
	}
	if cfg != nil {
		return cfg.WorkingDirectory
	}
	return ""
}

// commandArtifactScanRoot is the directory the post-command upload scan walks
// for the execute command cmd, which executeTerminalCommand answered with
// ranIn and execErr (commandUploadScanRoot), or false when the scan walks
// nothing.
//
// A command the feature-folder fence refused (featureFolderFencedError,
// worktree_busy.go) ran nothing, so it made nothing to collect, and the
// directory it was refused in is inside a feature folder Computer Maintenance
// is deleting at that moment: the one folder the fence exists to keep the
// desktop app out of. A walk there opens its directories while the removal
// moves them, and on Windows a directory the walk holds open refuses the
// removal's rename to trash (worktree_trash.go), so the folder would be asked
// about again for nothing. So no root at all: not ranIn, and not the tracked or
// configured directory commandUploadScanRoot falls back to either. Any other
// failure still scans, because a failing command is often the one whose
// screenshot matters most.
func commandArtifactScanRoot(cfg *Config, cmd commandMsg, ranIn string, execErr error) (string, bool) {
	var fenced *featureFolderFencedError
	if errors.As(execErr, &fenced) {
		return "", false
	}
	return commandUploadScanRoot(cfg, cwdScopeFor(cmd), ranIn), true
}

// scanOutputFilesSinceFn is the walk scanCommandArtifacts runs. It is a
// variable so a test can stand in a walk that finds files and is then cut
// short by the bound, which a real directory cannot be made to do on cue.
var scanOutputFilesSinceFn = scanOutputFilesSince

// scanCommandArtifacts returns the media a finished one-shot command wrote
// under dir (commandUploadScanRoot) for the caller to upload, and logs what
// the scan did.
//
// The scan is bounded by timeout (the caller passes
// sessionArtifactCollectTimeout, the session scans' bound). It runs before the
// command's result is published, and it used to run on a Background context
// with no limit at all, so a command sent without a cwd walked the whole home
// folder for as long as that took. The bound is cooperative: the walk checks
// it before each entry, so a single system call that hangs still holds the
// scan. A scan the bound cut short returns nothing, whatever it had found by
// then, so nothing is uploaded from a partial list.
func scanCommandArtifacts(cmdID, dir string, startedAt time.Time, timeout time.Duration) []string {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	files, refusal := scanOutputFilesSinceFn(ctx, dir, startedAt)
	if refusal != "" {
		// Said instead of the "scanned" line below, which would report a scan
		// that never ran as one that found nothing.
		fmt.Printf("[file-upload] Command %s: skipping media scan of %s: it is %s; artifacts are collected only from a project folder\n",
			cmdID, dir, refusal)
		return nil
	}
	if ctx.Err() != nil {
		// Said instead of the "scanned" line below, which would report a walk
		// the bound stopped as a complete one, and before the zero-file
		// return, so a scan stopped before its first match says so too.
		fmt.Printf("[file-upload] Command %s: media scan of %s did not finish within %s (%d file(s) found so far, none uploaded)\n",
			cmdID, dir, timeout, len(files))
		return nil
	}
	// Always log the scan outcome so a zero-file result is diagnosable rather
	// than silent (mirrors the session path).
	fmt.Printf("[file-upload] Command %s: scanned %s since %s → %d media file(s)\n",
		cmdID, dir, startedAt.Format(time.RFC3339), len(files))
	if len(files) == 0 {
		return nil
	}
	return files
}

// reportedCommandCwd is the cwd echoed back on the result for diagnostics: the
// tracked value for an ordinary frame, so the server sees where a `cd` left the
// sender, and the authoritative resolved directory for a signed one.
//
// A signed frame's tracked entry is no longer attacker-selectable — `executionID`
// is part of the signature canonical — but it is still some earlier command's
// remembered directory, and an approved, disk-gated step must be reported as
// having run where its signed cwd said it would (see commandUploadScanRoot).
func reportedCommandCwd(scope cwdScope, resolved string) string {
	if scope.cwdSigned {
		return resolved
	}
	return getTrackedCwd(scope)
}

// runTTYCommandIn runs an eligible command under a pseudo-terminal in the
// already-resolved workDir and returns its normalized, model-safe output. On
// Windows this fails fast with a clear captured error (ConPTY deferred).
func runTTYCommandIn(cmd commandMsg, workDir string) (string, error) {
	timeout := resolveExecTimeout(cmd.TimeoutMs)
	// Apply the same one-shot argv shaping StartSession uses for an eligible PTY
	// agent so a tty=true `execute` request returns a result instead of dropping
	// into the interactive TUI and hanging until the prompt timeout. agy/
	// antigravity need `--print --dangerously-skip-permissions <prompt>`.
	ptyCommand, ptyArgs := shapePTYExecArgs(cmd.Command, cmd.Args)
	out, aborted, abortMsg, err := runPTYCommand(
		ptyCommand, ptyArgs, workDir, nil, timeout, DefaultPTYPromptTimeout, nil)
	if err != nil {
		return out, err
	}
	if aborted {
		return out, errors.New(abortMsg)
	}
	return out, nil
}

// shapePTYExecArgs applies the same one-shot CLI argv shaping StartSession uses
// (buildInteractiveCLIArgs) for a PTY-eligible agent, so a tty=true `execute`
// request reaches the agent's non-interactive `--print` path rather than
// launching the raw interactive TUI. Only antigravity (agy/antigravity) needs
// shaping — `--dangerously-skip-permissions --print <prompt>`; other eligible
// commands pass through unchanged.
//
// Two eligible shapes are handled: a direct agy invocation (`agy fix this`),
// and a shell-wrapped single-agent payload (`bash -c "agy fix this"`, how
// terminal-service ships operator-joined commands). The shell-wrapped form must
// ALSO be shaped: its base command is the shell so isAntigravityCommand misses
// it, but isPTYEligibleCommand routes it here on the payload's first token, and
// without shaping the inner agy drops into the interactive TUI and hangs until
// the prompt timeout instead of returning a one-shot result.
func shapePTYExecArgs(command string, args []string) (string, []string) {
	if isAntigravityCommand(command) {
		return command, buildAntigravityInteractiveArgs(args)
	}
	return command, shapeShellWrappedPTYArgs(command, args)
}

// shapeShellWrappedPTYArgs applies antigravity one-shot shaping to a
// shell-wrapped single-agent PTY payload (`bash -c "agy …"`), returning args
// with the inner agy given `--dangerously-skip-permissions --print <prompt>`.
// A DIRECT agy/antigravity invocation is already shaped by its caller
// (buildInteractiveCLIArgs on the session_start path, shapePTYExecArgs'
// antigravity branch on the execute path), so this only rewrites the `-c`
// payload of a shell wrapper and leaves everything else (including
// already-shaped direct argv) untouched. isPTYEligibleCommand has already
// cleared the payload of shell chaining, so its first token is the whole
// program and the remainder is preserved verbatim as the literal prompt.
func shapeShellWrappedPTYArgs(command string, args []string) []string {
	// Use the raw payload: the trimmed form drops the newline of a trailing
	// backslash-newline and leaves a dangling `\` that bash would pass as an
	// extra argument.
	if payload, ok := shellDashCPayloadRaw(command, args); ok {
		if shaped, ok := shapeAntigravityShellPayload(command, shellWrapperFlagsFor(command, args), payload); ok {
			return replaceDashCPayload(args, shaped)
		}
	}
	return args
}

// shapeAntigravityShellPayload rewrites a shell `-c` payload whose leading token
// is agy/antigravity so the inner invocation gains the one-shot
// `--dangerously-skip-permissions --print <prompt>` shaping, returning the
// rewritten payload and true. It returns ("", false) when the first token is
// not an antigravity command, or when the payload has unterminated shell
// quotes (leave the original payload alone so bash reports the syntax error
// rather than inventing a valid permission-skipping invocation).
//
// shellCmd is the wrapper executable (bash/dash/sh/…) so dialect-specific
// expansions (brace expansion) are only rejected when that shell performs them.
//
// Tokenization strips protective quotes/escapes and tracks whether each word
// contains unescaped `$` / “ ` “ (bash would expand them). Rebuild preserves
// expansion per prompt fragment so `agy "$TASK"` still expands while
// `agy '$(cmd)'` and `agy "\$(cmd)"` stay literal — never OR-ing expand across
// mixed fragments into one double-quoted blob that reactivates substitutions.
func shapeAntigravityShellPayload(shellCmd string, wrapper shellWrapperFlags, payload string) (string, bool) {
	posixMode, noBraceExpand, noGlob := wrapper.posix, wrapper.noBrace, wrapper.noGlob
	// A startup file runs before the payload and its contents are invisible to
	// us. POSIX mode suppresses the sourcing itself, so this stays false there.
	startupFiles := shellRunsStartupFiles(shellCmd) && !posixMode
	zshEquals := shellSupportsZshEquals(shellCmd)
	words, err := shellWords(payload, shellWordOptions{
		// A `+B` wrapper flag is only trustworthy when no startup file can undo
		// it: with `set -B` in $BASH_ENV, `bash +B -c 'printf "[%s]" {a,b}'`
		// prints `[a][b]` again (verified on 5.2.21). When the file is
		// unreadable, keep brace expansion classified as active so the payload
		// declines rather than freezing an expansion the shell would perform.
		braceExpand: shellSupportsBraceExpansion(shellCmd) && !(noBraceExpand && !startupFiles),
		// Same reasoning for `set -f` / `-o noglob`: a startup file can `set +f`
		// and put globbing back (verified on 5.2.21), so only trust the wrapper
		// flag when no such file can run.
		noGlob:      noGlob && !startupFiles,
		dollarQuote: shellSupportsDollarQuote(shellCmd),
		// A startup file can go either way here — `set -o posix` in $BASH_ENV
		// makes `bash -c 'printf "[%s]" HOME=~'` print a literal `HOME=~`, while
		// a no-op $BASH_ENV leaves it expanding to $HOME (both verified on
		// 5.2.21). Unknowable state resolves the same way as brace expansion and
		// globbing: assume the shell expands and decline, rather than freezing a
		// value the shell would have substituted.
		assignTilde:       shellSupportsAssignTilde(shellCmd) && !posixMode,
		colonTilde:        shellSupportsColonTildePrefix(shellCmd),
		legacyArith:       shellSupportsLegacyArith(shellCmd),
		pwdTilde:          shellSupportsPwdTilde(shellCmd),
		failUnknownTilde:  shellFailsUnknownTildeLogin(shellCmd),
		homeTildeNeedsEnv: shellBareTildeNeedsHome(shellCmd),
		startupFiles:      startupFiles,
		zshPatterns:       shellSupportsZshEquals(shellCmd),
	})
	if err != nil {
		// Malformed shell (unterminated quote, etc.) — do not reshape into a
		// runnable agy command.
		return "", false
	}
	if len(words) == 0 || !isAntigravityCommand(words[0].Value) {
		return "", false
	}
	// `agy --version` / `agy models` are diagnostics, not prompts — leave them
	// exactly as the caller wrote them (see isAntigravityDiagnosticInvocation).
	callerValues := make([]string, 0, len(words)-1)
	for _, w := range words[1:] {
		callerValues = append(callerValues, w.Value)
	}
	if isAntigravityDiagnosticInvocation(callerValues) {
		return "", false
	}
	// A `--print` that runs out of argv leaves agy's string flag without a
	// value, and the CLI exits with `flag needs an argument: -print`. Inventing
	// an empty prompt would turn that error into a permission-skipping model
	// run. Same for an equals-form safety flag whose value is not a Go boolean:
	// agy rejects `--continue=maybe` outright, so stripping it would run a
	// prompt the caller never got.
	if barePrint, invalidBool, diagnostic, _ := scanAntigravityCallerArgs(callerValues); barePrint || invalidBool || diagnostic {
		return "", false
	}
	flags, promptFrags, trailing, hasPrompt, ok := partitionAntigravityCallerShellWords(words[1:], zshEquals)
	if !ok {
		return "", false
	}
	// Unquoted expansions cannot be rebuilt as double-quoted tokens without
	// changing bash word-splitting / pathname-expansion / empty-expand semantics
	// (e.g. `agy $OPTIONAL` with OPTIONAL='*.go' must glob; `agy --add-dir $ROOT
	// task` with unset ROOT makes `task` the flag value). Leave those payloads
	// unshaped. Double-quoted multi-field expansions (`"$@"`, `"${arr[@]}"`)
	// also cannot ride inside one --print value (bash would re-split them into
	// multiple argv tokens after --print). Single-field double-quoted forms
	// (`"$TASK"`, `--add-dir "$ROOT"`) still reshape on bash — but NOT on zsh,
	// where .zshenv can have declared any name an array (see
	// hasQuotedZshNamedParamExpand).
	checkWord := func(f shellWord) bool {
		if f.hasUnquotedExpand() || f.hasQuotedMultiWordExpand() || f.hasExpandWithBackslash() {
			return false
		}
		if zshEquals && (f.hasZshEqualsSub() || f.hasQuotedZshNamedParamExpand()) {
			return false
		}
		return true
	}
	// The command word is rebuilt like every other token, so it has to satisfy
	// the same rules. Unquoted expansions are the sharp case: `$BIN/agy` with
	// BIN='/tmp/my dir' splits and fails in the original command, but quoting it
	// on rebuild would resolve `/tmp/my dir/agy` and run it with
	// --dangerously-skip-permissions (stub-agy diff on bash 5.2.21). Quoted
	// expansions (`"$BIN"/agy`) do not split and still reshape.
	if !checkWord(words[0]) {
		return "", false
	}
	for _, f := range flags {
		if !checkWord(f) {
			return "", false
		}
	}
	if hasPrompt {
		for _, f := range promptFrags {
			if !checkWord(f) {
				return "", false
			}
		}
	}
	for _, f := range trailing {
		if !checkWord(f) {
			return "", false
		}
	}
	parts := make([]string, 0, 2+len(flags)+2+len(trailing))
	// The command word needs the same segment-aware quoting as everything else:
	// emitting its raw value turns a quoted-literal path such as
	// `/tmp/'$(touch marker)'/agy` into a live command substitution.
	parts = append(parts, quoteShellWord(words[0]), "--dangerously-skip-permissions")
	for _, f := range flags {
		// Flag tokens (and their values) keep per-segment expand, e.g.
		// --add-dir "$ROOT"'$(evil)' must not OR Expand across segments.
		parts = append(parts, quoteShellWord(f))
	}
	if hasPrompt {
		parts = append(parts, "--print", quoteAntigravityPrintFragments(promptFrags))
	}
	// Unknown tokens after an explicit --print (e.g. --PRINT) must stay on the
	// command line so agy keeps its own positional/unknown-option behavior —
	// same rule as partitionAntigravityCallerArgs / buildAntigravityInteractiveArgs.
	for _, f := range trailing {
		parts = append(parts, quoteShellWord(f))
	}
	return strings.Join(parts, " "), true
}

// partitionAntigravityCallerShellWords peels known leading agy flags off words
// and returns prompt fragments (preserving per-word Expand and Segments).
// Mirrors partitionAntigravityCallerArgs: an explicit --print / --print=value
// consumes exactly one prompt value so trailing options like --conversation
// stay flags; without --print, the remainder is the prompt. Tokens that remain
// after an explicit print value (unknown options, positionals) are returned as
// trailing so the reshaper can append them after --print.
func partitionAntigravityCallerShellWords(words []shellWord, zshEquals bool) (flags, prompt, trailing []shellWord, hasPrompt, ok bool) {
	i := 0
	var printFrags []shellWord
	gotPrint := false
	// dangling holds a recognized valued flag that arrived without its operand
	// (mirrors partitionAntigravityCallerArgs): it must stay behind the prompt
	// so the rebuilt command cannot let it swallow --print.
	var dangling []shellWord
	// postFlags keeps flags that followed the explicit print value in place;
	// hoisting them would reverse shell expansion order (see
	// partitionAntigravityCallerArgs).
	var postFlags []shellWord
	addFlag := func(tokens ...shellWord) {
		if gotPrint {
			postFlags = append(postFlags, tokens...)
			return
		}
		flags = append(flags, tokens...)
	}
	for i < len(words) {
		a := canonicalAntigravityFlag(words[i].Value)
		// `--` ends flag parsing and is dropped from the arguments, so the
		// prompt starts after it (`agy -- review` has the prompt `review`).
		if a == antigravityFlagTerminator {
			// Dropped only when it starts the implicit prompt; after an explicit
			// print value it must stay so the trailing positionals are not
			// re-exposed to flag parsing.
			if !gotPrint {
				i++
			}
			break
		}
		// Exact lowercase CLI spellings only (same case-sensitive rule as
		// partitionAntigravityCallerArgs). --PRINT is prompt text.

		if name, _, ok := splitAntigravityEqualsFlag(a); ok {
			name = canonicalAntigravityFlag(name)
			if isAntigravityPrintFlag(name) {
				// --print=value: peel value with segment metadata after '='.
				// Continue so later recognized flags are not swallowed.
				if discardsExpandingPrint(printFrags, zshEquals) ||
					reordersAcrossPostFlags(postFlags, shellWordAfterEquals(words[i]), zshEquals) {
					return nil, nil, nil, false, false
				}
				printFrags = []shellWord{shellWordAfterEquals(words[i])}
				gotPrint = true
				i++
				continue
			}
			// `-c` is agy's documented short alias for --continue, and Go's
			// flag package accepts `-c=true` for booleans, so the equals form
			// must be stripped here too or the cross-chat-contamination guard
			// is bypassed.
			if name == "--dangerously-skip-permissions" || name == "--continue" || name == "-c" {
				// Dropping the word also drops whatever its value expanded to,
				// and the shell had already evaluated it: bash runs
				// `agy --continue="${x:=false}" "$x"` with the prompt `false`,
				// while the stripped rebuild leaves x unset and the prompt empty
				// (stub-agy diff on 5.2.21). Decline instead of silently
				// changing the prompt.
				if discardsExpandingPrint([]shellWord{words[i]}, zshEquals) {
					return nil, nil, nil, false, false
				}
				i++
				continue
			}
			if antigravityValuedFlags[name] || antigravityBoolFlags[name] {
				addFlag(words[i])
				i++
				continue
			}
			break
		}

		if isAntigravityPrintFlag(a) {
			// Exactly one value token (or explicit empty when bare --print).
			// A second explicit print discards the first value; that is fine for
			// literals (agy also keeps the last one) but not when the discarded
			// word expanded: the shell evaluated it left-to-right, so dropping
			// `--print "${x:=review}"` from `agy --print "${x:=review}" --print
			// "$x"` leaves x unset and the prompt empty (verified against bash
			// 5.2.21 with a stub agy). Decline instead.
			if discardsExpandingPrint(printFrags, zshEquals) {
				return nil, nil, nil, false, false
			}
			// The final prompt is emitted before postFlags, so a print that
			// arrives *after* a state-mutating flag operand would be evaluated
			// too early: bash runs `agy --print first --add-dir "${x:=dir}"
			// --print "$x"` with the prompt `dir`, while the rebuilt
			// `--print "$x" --add-dir "${x:=dir}"` yields an empty prompt
			// (stub-agy diff on 5.2.21). Decline when either side expands.
			var next shellWord
			if i+1 < len(words) {
				next = words[i+1]
			}
			if reordersAcrossPostFlags(postFlags, next, zshEquals) {
				return nil, nil, nil, false, false
			}
			i++
			gotPrint = true
			if i < len(words) {
				printFrags = []shellWord{words[i]}
				i++
			} else {
				printFrags = []shellWord{{Value: "", Expand: false}}
			}
			continue
		}

		if antigravityBoolFlags[a] {
			if a == "--dangerously-skip-permissions" || a == "--continue" || a == "-c" {
				// Same reasoning as the equals form: a quoted/expanding spelling
				// of the flag word cannot be dropped without losing its
				// evaluation.
				if discardsExpandingPrint([]shellWord{words[i]}, zshEquals) {
					return nil, nil, nil, false, false
				}
				i++
				continue
			}
			addFlag(words[i])
			i++
			continue
		}

		if antigravityValuedFlags[a] {
			if i+1 >= len(words) {
				// Valued flag with no operand — keep it after the prompt so the
				// rebuild cannot emit `--conversation --print <prompt>`.
				dangling = append(dangling, words[i])
				i++
				continue
			}
			addFlag(words[i], words[i+1])
			i += 2
			continue
		}

		break
	}
	if gotPrint {
		// Anything not recognized after an explicit print value must remain on
		// the reshaped command (unknown options, positionals).
		trailing := append([]shellWord{}, postFlags...)
		trailing = append(trailing, words[i:]...)
		return flags, printFrags, append(trailing, dangling...), true, true
	}
	if i < len(words) {
		// An implicit prompt is folded into one --print value, so any expansion
		// inside it is evaluated in a different argv position than the caller
		// wrote. Two ways that changes behaviour, both verified on agy 1.1.12:
		//
		//   - flag position: with FLAG=--print, `agy "$FLAG" review` is really
		//     `agy --print review` (prompt "review"), not the prompt
		//     "--print review".
		//   - anywhere at all: agy pre-scans its whole argv for --help /
		//     --version, so with HELP=--help `agy review "$HELP"` prints the
		//     usage banner, while the folded `--print "review --help"` runs the
		//     prompt instead.
		//
		// The value is unknowable, so decline for any expanding fragment. An
		// explicit `--print "$TASK"` stays shaped: it is already one argv token
		// there, so the rebuild reproduces the caller's own layout.
		for _, w := range words[i:] {
			if discardsExpandingPrint([]shellWord{w}, zshEquals) {
				return nil, nil, nil, false, false
			}
		}
		return flags, words[i:], dangling, true, true
	}
	return flags, nil, dangling, false, true
}

// reordersAcrossPostFlags reports a later explicit print whose value would be
// hoisted ahead of already-collected post-print flags, where the move could
// change what the shell computes. Harmless when neither side expands.
func reordersAcrossPostFlags(postFlags []shellWord, next shellWord, zshEquals bool) bool {
	if len(postFlags) == 0 {
		return false
	}
	return discardsExpandingPrint(postFlags, zshEquals) ||
		discardsExpandingPrint([]shellWord{next}, zshEquals)
}

// discardsExpandingPrint reports whether replacing these already-collected
// print fragments would throw away a shell expansion the original command had
// already performed.
func discardsExpandingPrint(frags []shellWord, zshEquals bool) bool {
	for _, f := range frags {
		if f.Expand {
			return true
		}
		// zsh's default EQUALS lookup runs on a word-initial `=` even though no
		// segment is marked expandable: `zsh -c 'agy --print =missing --print
		// review'` aborts with `missing not found` before agy starts, so
		// dropping that value would turn a shell error into a model run.
		if zshEquals && f.hasZshEqualsSub() {
			return true
		}
		for _, seg := range f.effectiveSegments() {
			if seg.Expand {
				return true
			}
		}
	}
	return false
}

// quoteAntigravityPrintFragments serializes one or more prompt tokens into a
// single bash -c argument for --print. Expansion eligibility is retained per
// quoted segment (within and across whitespace-delimited words): mixed
// `"$TASK"'$(evil)'` rebuilds as adjacent quoted pieces so the single-quoted
// substitution stays inert instead of OR-ing Expand into one double-quoted blob.
// Multi-segment expand words also stay per-segment even when peers are plain
// (`"$"'(touch …)' more` must not flatten into `"$(touch …) more"`).
func quoteAntigravityPrintFragments(frags []shellWord) string {
	if len(frags) == 0 {
		return `""`
	}
	if len(frags) == 1 {
		return quoteShellWord(frags[0])
	}

	anyExpand := false
	needsPerWord := false
	vals := make([]string, len(frags))
	for i, f := range frags {
		vals[i] = f.Value
		segs := mergeAdjacentShellSegments(f.effectiveSegments())
		segExpandCount := 0
		for _, seg := range segs {
			if seg.Expand {
				anyExpand = true
				segExpandCount++
			} else if strings.ContainsAny(seg.Value, "$`") {
				// Literal segment still carries $ / ` — cannot double-quote a
				// joined blob with expanding peers.
				needsPerWord = true
			}
		}
		// Multiple segments with any expand: quote boundaries are lexical for
		// `$` / `$(…)` / `$name` — never flatten this word into a joined blob.
		if len(segs) > 1 && segExpandCount > 0 {
			needsPerWord = true
		}
	}
	// All-literal (including single-quoted $(...) segments): join + single-quote.
	// Pure single-seg expanding (or plain text with expand peers): join + one
	// quote pass. Mixed / multi-seg expand: per-word quoteShellWord.
	if !anyExpand || !needsPerWord {
		return quoteAntigravityShellArg(strings.Join(vals, " "), anyExpand)
	}

	// Per-word quoting with " " between words; each word may further split
	// into per-segment adjacent quotes.
	var b strings.Builder
	for i, f := range frags {
		if i > 0 {
			b.WriteString(`" "`)
		}
		b.WriteString(quoteShellWord(f))
	}
	return b.String()
}

// quoteShellWord serializes one shell word. When the word is built from
// concatenated quote segments with mixed expand (e.g. `"$TASK"'$(evil)'` or
// `"$"'(touch …)'`), each segment is quoted independently and juxtaposed so
// bash re-joins them into one argv token without gluing an expandable `$`
// onto a following literal to form `$(…)`, `${…}`, or `$name…`.
// Multiple Expand segments are also quoted separately: `"$""${TASK}"` must
// stay `"$""${TASK}"`, not `"$${TASK}"` (which would expand `$$` as PID).
func quoteShellWord(w shellWord) string {
	segs := mergeAdjacentShellSegments(w.effectiveSegments())
	if len(segs) <= 1 {
		return quoteAntigravityShellArg(w.Value, w.Expand)
	}
	anyExpand := false
	for _, seg := range segs {
		if seg.Expand {
			anyExpand = true
			break
		}
	}
	// Pure-literal multi-seg: one single-quote pass on the joined value.
	// Any expand (pure multi-seg expand or mixed): always per-segment so
	// quote boundaries that split `$` / `${…}` / `$(…)` stay intact.
	if !anyExpand {
		return quoteAntigravityShellArg(w.Value, false)
	}
	var b strings.Builder
	for _, seg := range segs {
		b.WriteString(quoteAntigravityShellArg(seg.Value, seg.Expand))
	}
	return b.String()
}

// mergeAdjacentShellSegments joins consecutive *literal* segments that share
// the same Unquoted flag so rebuild quoting stays compact
// (`$`+`(cmd)` escaped literals → one single-quoted blob). Expandable
// segments are never merged: their quote-region boundaries are lexical for
// `$` / ` (` (`"$""${TASK}"` must not become "$${TASK}").
func mergeAdjacentShellSegments(segs []shellSegment) []shellSegment {
	if len(segs) <= 1 {
		return segs
	}
	out := make([]shellSegment, 0, len(segs))
	cur := segs[0]
	for i := 1; i < len(segs); i++ {
		// Only glue pure-literal neighbours. Expandable regions keep their
		// original segment splits from the tokenizer.
		if !cur.Expand && !segs[i].Expand && segs[i].Unquoted == cur.Unquoted {
			cur.Value += segs[i].Value
			continue
		}
		out = append(out, cur)
		cur = segs[i]
	}
	out = append(out, cur)
	return out
}

// shellWordAfterEquals returns the portion of w after the first '=' as a new
// shellWord, preserving segment Expand and Unquoted metadata for the value
// region. Used for --print=value forms so concatenated quote segments and
// dialect checks (e.g. zsh EQUALS on a peeled `=ls` value) survive the peel.
func shellWordAfterEquals(w shellWord) shellWord {
	eq := strings.IndexByte(w.Value, '=')
	if eq < 0 {
		return w
	}
	skip := eq + 1
	val := w.Value[skip:]
	segs := sliceShellSegmentsAfter(w.effectiveSegments(), skip)
	anyExpand := false
	for _, seg := range segs {
		if seg.Expand {
			anyExpand = true
		}
	}
	return shellWord{Value: val, Expand: anyExpand, Segments: segs}
}

// sliceShellSegmentsAfter drops the first skip bytes of the concatenated
// segment stream, splitting a boundary segment if needed. Expand and Unquoted
// are copied onto the residual slice so hasZshEqualsSub / expand checks still
// see the original quote context (e.g. unquoted `=ls` from `--print==ls`).
func sliceShellSegmentsAfter(segs []shellSegment, skip int) []shellSegment {
	if skip <= 0 {
		return segs
	}
	var out []shellSegment
	seen := 0
	for _, seg := range segs {
		if seen+len(seg.Value) <= skip {
			seen += len(seg.Value)
			continue
		}
		if seen < skip {
			out = append(out, shellSegment{
				Value:    seg.Value[skip-seen:],
				Expand:   seg.Expand,
				Unquoted: seg.Unquoted,
			})
			seen = skip
			continue
		}
		out = append(out, seg)
	}
	return out
}

// shellSegment is one quote/unquoted region within a shellWord. Concatenated
// forms like `"$TASK"'$(cmd)'` are one word with two segments so rebuild can
// keep each region's expansion semantics.
type shellSegment struct {
	Value  string
	Expand bool
	// Unquoted is true when this segment was written outside quotes. Combined
	// with Expand, that means bash applies word-splitting and pathname
	// expansion to the result — semantics a double-quoted rebuild would lose.
	Unquoted bool
}

// shellWord is one whitespace-delimited token from shellWords. Value is the
// joined semantic text (quotes/escapes stripped). Expand is true when any
// segment contains unescaped `$` / “ ` “ from an unquoted or double-quoted
// context. Segments retain per-region expand so mixed concatenation stays safe.
type shellWord struct {
	Value    string
	Expand   bool
	Segments []shellSegment
}

// effectiveSegments returns Segments, or a single synthetic segment when the
// word was built without segment tracking (defensive).
func (w shellWord) effectiveSegments() []shellSegment {
	if len(w.Segments) > 0 {
		return w.Segments
	}
	return []shellSegment{{Value: w.Value, Expand: w.Expand}}
}

// hasUnquotedExpand reports whether any segment carries an unescaped `$` / `
// written outside quotes (IFS word-split / pathname expansion apply).
func (w shellWord) hasUnquotedExpand() bool {
	for _, seg := range w.effectiveSegments() {
		if seg.Expand && seg.Unquoted {
			return true
		}
	}
	return false
}

// hasQuotedMultiWordExpand reports double-quoted expansions that still yield
// multiple fields (`"$@"`, `"${name[@]}"`, `"${!name[@]}"`, …). Putting those
// inside a single rebuilt --print "…" leaves only the first field as the flag
// value and spills the rest as positional args — decline reshape instead.
// Unquoted multi-field forms are already covered by hasUnquotedExpand.
func (w shellWord) hasQuotedMultiWordExpand() bool {
	for _, seg := range w.effectiveSegments() {
		if !seg.Expand || seg.Unquoted {
			continue
		}
		if shellExpandIsMultiWord(seg.Value) {
			return true
		}
	}
	return false
}

// hasExpandWithBackslash reports expandable segments that contain a backslash
// inside expansion grammar — parameter expansions ("${x%\}}" pattern escapes)
// as well as command / arithmetic / backtick substitutions
// ("$(printf '\141')").
// quoteAntigravityShellArg with allowExpand doubles every `\` for double-quote
// safety, which changes PE meaning (`${x%\}}` → `${x%\\}}`). Decline reshape
// rather than rewrite expansion syntax.
//
// Literal backslashes outside `${…}` (e.g. "$ROOT\docs") are safe: doubling
// `\` in double quotes still yields one literal backslash for non-special
// followers, so those prompts still reshape.
func (w shellWord) hasExpandWithBackslash() bool {
	for _, seg := range w.effectiveSegments() {
		if seg.Expand && shellExpandHasParamBackslash(seg.Value) {
			return true
		}
	}
	return false
}

// shellExpandHasParamBackslash reports whether s contains a `\` inside any
// balanced `${…}` body, `$(…)` / `$((…))` substitution, or backtick
// substitution — every construct whose body is code the shell re-parses, where
// the double-quote-safe doubling of `\` would change its meaning.
//
// `${x%\}}` would become `${x%\\}}` (different PE pattern), and
// `"$(printf '\141')"` would become `"$(printf '\\141')"`, which supplies the
// literal `\141` instead of `a` (verified against bash 5.2.21 with a stub agy).
// Literal backslashes outside these bodies (e.g. "$ROOT\docs") stay safe:
// doubling `\` inside double quotes still yields one literal backslash for
// non-special followers, so those prompts keep reshaping.
func shellExpandHasParamBackslash(s string) bool {
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '`':
			// Backtick substitution: body runs to the next unescaped backtick.
			for j := i + 1; j < len(s); j++ {
				if s[j] == '\\' {
					return true
				}
				if s[j] == '`' {
					i = j
					break
				}
			}
		case s[i] == '$' && i+1 < len(s) && s[i+1] == '(':
			close := shellSubstCloseParen(s, i+1)
			if close < 0 {
				// Unbalanced `$(` — any trailing `\` is still body material.
				return strings.Contains(s[i+2:], `\`)
			}
			if strings.Contains(s[i+2:close], `\`) {
				return true
			}
			i = close
		case s[i] == '$' && i+1 < len(s) && s[i+1] == '{':
			close := shellParamCloseBrace(s, i+2)
			if close < 0 {
				// Unmatched `${` — any trailing `\` is still PE-body material.
				return strings.Contains(s[i+2:], `\`)
			}
			if strings.Contains(s[i+2:close], `\`) {
				return true
			}
			i = close
		}
	}
	return false
}

// hasZshEqualsSub reports an unquoted word-initial `=` command equals
// substitution (`=ls` → /bin/ls under zsh EQUALS). Rebuilding as a single-quoted
// --print value freezes the `=` and changes the prompt; callers must decline
// reshape on zsh when this is set.
//
// Classification uses segment Unquoted, not the stripped Value alone:
//   - `\=ls` — tokenizer writes the escaped `=` with wasEscaped (Unquoted=false),
//     so this is literal even though Value is "=ls".
//   - `"=ls"` / `'=ls'` — quoted leading `=` (Unquoted=false) is literal.
//   - `”=ls` / `""=ls` — empty leading quotes contribute no bytes; the unquoted
//     `=` that follows is still word-initial EQUALS after quote removal.
func (w shellWord) hasZshEqualsSub() bool {
	if len(w.Value) < 2 || w.Value[0] != '=' {
		return false
	}
	// Locate the segment that contributes the leading '=' of the joined value.
	// Skip empty segments from '' / "" so ''=ls is still word-initial EQUALS.
	for _, seg := range w.effectiveSegments() {
		if len(seg.Value) == 0 {
			continue
		}
		// First non-empty segment owns the first byte of w.Value.
		return seg.Unquoted && seg.Value[0] == '='
	}
	return false
}

// hasQuotedZshNamedParamExpand reports double-quoted expansions that reference
// a zsh parameter *by name* (`"$TASK"`, `"${path}"`, `"${(U)TASK}"`, …).
//
// zsh sources `.zshenv` on every invocation — including non-interactive
// `zsh -c` — so any name may have been declared an array (`TASK=(fix bug)`)
// before our payload runs, on top of the built-in arrays (`argv`, `path`, …).
// Nothing in the payload proves a name is scalar, and an array riding inside
// one rebuilt `--print "…"` value spills its trailing elements into argv
// (`--print fix bug` → prompt "fix" plus a stray positional "bug"). So decline
// the reshape for every named reference and run the caller's command verbatim.
//
// Provably single-field forms still reshape: `$(cmd)` / `$((expr))`
// substitutions, `${#name}` counts, and positional / non-name specials
// (`$1`, `${1}`, `$?`, `$*`, …). Unquoted expansions are already covered by
// hasUnquotedExpand; this is zsh-only (callers gate on shellSupportsZshEquals),
// so bash payloads like `agy "$TASK"` keep their --print shaping.
func (w shellWord) hasQuotedZshNamedParamExpand() bool {
	for _, seg := range w.effectiveSegments() {
		if !seg.Expand || seg.Unquoted {
			continue
		}
		if shellExpandHasZshNamedParam(seg.Value) {
			return true
		}
	}
	return false
}

// shellExpandIsMultiWord reports whether s contains a bash/zsh expansion that
// produces multiple fields even when double-quoted: $@ / ${@…} / ${name[@]…}
// and zsh ${(s…)/(@)/f/z…} parameter flags. Nested ${…} bodies are extracted
// with balanced braces so "${x:-${@:1}}" is classified as multi-word (not
// truncated at the inner }).
//
// Ordinary zsh array params (`$argv`, `$path`, …) are handled separately by
// shellExpandHasZshOrdinaryArray so bash `$path` scalars still reshape.
func shellExpandIsMultiWord(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '$' || i+1 >= len(s) {
			continue
		}
		next := s[i+1]
		if next == '@' {
			return true
		}
		if next != '{' {
			continue
		}
		close := shellParamCloseBrace(s, i+2)
		if close < 0 {
			continue
		}
		if shellParamBodyIsMultiWord(s[i+2 : close]) {
			return true
		}
		i = close // continue after the matched '}'
	}
	return false
}

// shellExpandHasZshNamedParam reports whether s references a zsh parameter by
// name — the forms that cannot be proven scalar because `.zshenv` may have
// declared the name an array. `$(cmd)` / `$((expr))` bodies are skipped: they
// are one field when double-quoted no matter what they reference internally.
func shellExpandHasZshNamedParam(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '$' || i+1 >= len(s) {
			continue
		}
		next := s[i+1]
		switch {
		case next == '(':
			// $(cmd) and $((expr)) — skip the balanced body.
			close := shellSubstCloseParen(s, i+1)
			if close < 0 {
				// Unbalanced substitution — decline rather than guess.
				return true
			}
			i = close
		case next == '{':
			close := shellParamCloseBrace(s, i+2)
			if close < 0 {
				return true
			}
			if shellParamBodyHasName(s[i+2 : close]) {
				return true
			}
			i = close
		case isShellNameStartByte(next):
			// Unbraced $name / $name[…] / $name:… .
			return true
		}
	}
	return false
}

// shellParamBodyHasName reports whether a ${…} body (without braces) references
// a parameter by name, as opposed to a positional / special parameter or a
// length-count form.
//
// The parameter slot is parsed on its own so a literal operator operand does
// not count as a name: `${1:-review}` references the positional `1` with a
// one-field literal default and still reshapes, while `${1:-$TASK}` does not
// (the operand's own expansion is inspected recursively). PE flags (`(U)`) and
// the `=`/`^`/`!` markers are peeled first; anything still starting with a name
// character — including subscripted `name[…]` — is a name. `${#…}` is exempt:
// a length / element count is always a single field.
func shellParamBodyHasName(body string) bool {
	if body == "" || body[0] == '#' {
		return false
	}
	// ${(flags)name…}
	if body[0] == '(' {
		if _, rest, ok := splitZshPEFlagPrefix(body); ok {
			body = rest
			if body == "" {
				return false
			}
		}
	}
	// ${=name} / ${^name} / ${==name} shorthands.
	for len(body) > 0 && (body[0] == '=' || body[0] == '^') {
		body = body[1:]
	}
	if body == "" {
		return false
	}
	// Indirect ${!name} resolves to a parameter we cannot see — never provable.
	if body[0] == '!' {
		return true
	}
	if isShellNameStartByte(body[0]) {
		return true
	}
	// Positional (`1`, `12`) or special (`*`, `@`, `?`, `$`, `-`, …) slot: skip
	// it, then inspect the operator remainder for nested expansions only.
	i := 0
	for i < len(body) && body[i] >= '0' && body[i] <= '9' {
		i++
	}
	if i == 0 {
		i = 1 // single-byte special parameter
	}
	return shellExpandHasZshNamedParam(body[i:])
}

// shellSubstCloseParen returns the index of the ')' that balances the '(' at
// openIdx (so `$((expr))` closes on its outer paren), or -1 when unmatched.
func shellSubstCloseParen(s string, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// shellParamCloseBrace returns the index of the closing '}' for a ${…} body
// starting at bodyStart (first byte after '{'), or -1 if unmatched. Only nested
// `${…}` raises the depth: bash closes a PE at the first `}` even when the
// operand holds literal braces (`"${x:-a{b}c}"` → `a{bc}`).
func shellParamCloseBrace(s string, bodyStart int) int {
	depth := 1
	for j := bodyStart; j < len(s); j++ {
		switch s[j] {
		case '{':
			if j > 0 && s[j-1] == '$' {
				depth++
			}
		case '}':
			depth--
			if depth == 0 {
				return j
			}
		}
	}
	return -1
}

// shellParamBodyIsMultiWord reports whether a ${…} body (without braces) is a
// multi-field expansion: @ with optional operators, name[@] / !name[@],
// prefix-name expansion ${!prefix@}, zsh ${(flags)…} split/array flags, or a
// nested multi-field form in an operator value (${x:+$@}, ${x:-${a[@]}}, …).
//
// Literal text in operator words that merely contains the substring "[@]"
// (e.g. ${x:-foo[@]}) is NOT multi-field — only a structural array subscript
// on the parameter (or nested ${…[@]…} / $@ in the operand) is.
func shellParamBodyIsMultiWord(body string) bool {
	if body == "" {
		return false
	}
	// Zsh ${(flags)param}: a leading parenthesized flag list. Split/array
	// flags still yield multiple fields when double-quoted
	// (`"${(s.:.)TASK}"` → fix bug; `"${(@)arr}"` → separate elements).
	// Single-field flags ((U), (L), (j:…:), …) are stripped so the name is
	// classified normally.
	if body[0] == '(' {
		if flags, rest, ok := splitZshPEFlagPrefix(body); ok {
			if zshPEFlagsAreMultiWord(flags) {
				return true
			}
			body = rest
			if body == "" {
				return false
			}
		}
	}
	// Zsh ${=spec} / ${==spec} SH_WORD_SPLIT and ${^spec} RC_EXPAND_PARAM
	// shorthands are multi-field even inside double quotes.
	if body[0] == '=' || body[0] == '^' {
		return true
	}
	hadBang := false
	// Indirect / nameref / prefix-name forms start with '!': ${!name[@]},
	// ${!prefix@}. Strip one leading '!' then classify the remainder.
	if body[0] == '!' {
		hadBang = true
		body = body[1:]
		if body == "" {
			return false
		}
	}
	if body[0] == '@' {
		// ${@}, ${@:1}, ${@#pat}, …
		return true
	}

	// Parse the parameter name / special, then optional [subscript].
	i := 0
	switch {
	case body[0] >= '0' && body[0] <= '9':
		for i < len(body) && body[i] >= '0' && body[i] <= '9' {
			i++
		}
	case (body[0] >= 'a' && body[0] <= 'z') || (body[0] >= 'A' && body[0] <= 'Z') || body[0] == '_':
		for i < len(body) && (isShellNameByte(body[i])) {
			i++
		}
	case body[0] == '*':
		// ${*} / ${*:…} — single field when double-quoted.
		i = 1
	default:
		// Other specials (# ? $ ! - _) or unparseable: only nested $ expansions
		// in the remainder can be multi-field.
		return shellExpandIsMultiWord(body)
	}

	if i < len(body) && body[i] == '[' {
		// Find matching ']' (subscripts are rarely nested; scan for first ]).
		if close := strings.IndexByte(body[i+1:], ']'); close >= 0 {
			sub := body[i+1 : i+1+close]
			if sub == "@" {
				// name[@], name[@]:offset, !name[@], …
				return true
			}
			i = i + 1 + close + 1
		}
	}

	// Prefix-name expansion ${!prefix@} (quoted) yields multiple matching
	// names. After stripping '!' and parsing name, a bare trailing '@' (not
	// inside [...]) is the prefix form — not bare indirect ${!name}.
	if hadBang && i < len(body) && body[i] == '@' {
		return true
	}

	// Bare / operator indirect ${!name}, ${!name:…}, ${!prefix*}: the
	// referent is unknown statically. When it is @ / * / an array
	// (`ref=@; "${!ref}"` → fix bug), double-quoted expansion is multi-field
	// and must not ride inside one --print value. Decline all remaining
	// indirect forms rather than assume a scalar.
	if hadBang {
		return true
	}

	// Operator / remainder text: recurse only for nested $ expansions so
	// literal operator defaults like foo[@] stay single-field.
	if i < len(body) {
		return shellExpandIsMultiWord(body[i:])
	}
	return false
}

// splitZshPEFlagPrefix peels a leading zsh ${(flags)…} flag list off a ${…}
// body. body must start with '('. Returns the flags (without parens), the
// remainder after the closing ')', and true when a balanced list is found.
func splitZshPEFlagPrefix(body string) (flags, rest string, ok bool) {
	if body == "" || body[0] != '(' {
		return "", body, false
	}
	depth := 0
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return body[1:i], body[i+1:], true
			}
		}
	}
	return "", body, false
}

// zshPEFlagsAreMultiWord reports zsh parameter-expansion flags that still
// produce multiple fields when the expansion is double-quoted.
//
//	@     — array elements as separate words ("${(@)a}")
//	=     — documented as forcing SH_WORD_SPLIT rules. zsh 5.9 actually rejects
//	        a parenthesized `=` outright ("error in flags near position 4"),
//	        which aborts the command before agy runs — so either reading
//	        diverges from a frozen --print value and must decline.
//	s/S   — split on a string ("${(s.:.)TASK}")
//	f/F   — split on newlines
//	z/Z   — shell-word split
//	0     — split on NUL
//	P     — indirection: expands the parameter *named* by the value, which we
//	        cannot resolve statically. An array referent joins inside double
//	        quotes ("${(P)1}" with 1=arr gives one field), but a referent of
//	        `@` / `name[@]` re-splits: `zsh script @ fix bug` yields three
//	        fields on 5.9. Same treatment as bash's indirect ${!name}.
//
// Join (j) and case (U/L) flags stay single-field.
func zshPEFlagsAreMultiWord(flags string) bool {
	i := 0
	for i < len(flags) {
		c := flags[i]
		switch c {
		case '@', '=', 'P', 's', 'S', 'f', 'F', 'z', 'Z', '0':
			return true
		case ':':
			// Orphan :arg: payload — skip to its closer.
			i++
			for i < len(flags) && flags[i] != ':' {
				i++
			}
			if i < len(flags) {
				i++
			}
		default:
			i++
			// Flag argument form letter:arg: (e.g. j:/: join — single-field).
			if i < len(flags) && flags[i] == ':' {
				i++
				for i < len(flags) && flags[i] != ':' {
					i++
				}
				if i < len(flags) {
					i++
				}
			}
		}
	}
	return false
}

// isShellNameStartByte reports a valid first character of a shell variable
// name (digits are positional parameters, not names).
func isShellNameStartByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

// isShellNameByte reports a valid character inside a bash variable name.
func isShellNameByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

// shellWords splits a shell-style command line into argument values, applying
// a POSIX-ish subset of quote and backslash rules (single quotes, double
// quotes, and backslash escapes outside single quotes). Enough for the
// operator-joined `bash -c "agy …"` payloads we reshape — not a full shell.
//
// shellWordOptions controls dialect-sensitive tokenization rules.
type shellWordOptions struct {
	// braceExpand is true when the wrapper shell performs brace expansion
	// (bash/zsh/ksh). POSIX sh/dash leave braces literal.
	braceExpand bool
	// dollarQuote is true when the wrapper supports ANSI-C ($'…') / locale
	// ($"…") quoting (bash/zsh/ksh). POSIX sh/dash treat $'…' as a literal
	// dollar concatenated with a quoted string.
	dollarQuote bool
	// assignTilde is true when the wrapper expands ~ after unquoted
	// assignment `=` / `:` (bash/zsh/ksh: HOME=~, PATH=/bin:~/x). POSIX
	// dash/ash leave those forms literal; word-initial ~/x still expands
	// on all shells and is gated separately.
	assignTilde bool
	// colonTilde is true when an unquoted ':' ends a word-initial tilde-prefix
	// (`agy ~:x` → `$HOME:x`). True on the bash family including bash-as-sh;
	// dash keeps the ':' in the login name.
	colonTilde bool
	// legacyArith is true when the wrapper evaluates bash-style `$[…]`
	// arithmetic. Dash/ash leave `$[…]` as literal `$` + text; treating `[`
	// as expansion there declines reshape and leaves interactive agy waiting.
	legacyArith bool
	// noGlob is true when the wrapper disabled pathname generation (`bash -f`,
	// `-o noglob`), so `*`, `?` and `[…]` are ordinary literals.
	noGlob bool
	// zshPatterns is true for zsh wrappers, whose pattern rules are stricter
	// than bash's: `.zshenv` may `setopt EXTENDED_GLOB` (turning unquoted `#`,
	// `^` and mid-word `~` into pathname-generation operators), and an
	// unmatched `[` is a fatal `bad pattern` error rather than literal text.
	zshPatterns bool
	// startupFiles is true when the wrapper may source a startup file before
	// running the payload (zsh always reads .zshenv; bash reads $BASH_ENV for
	// non-interactive shells). Such a file can define variables this process
	// cannot see — notably OLDPWD, which decides whether `~-` expands.
	startupFiles bool
	// pwdTilde is true when the wrapper expands word-initial `~+` / `~-`
	// (PWD/OLDPWD). Bash/zsh/ksh do; dash/ash leave them literal.
	pwdTilde bool
	// failUnknownTilde is true when an unknown `~user` is a shell error
	// (zsh) rather than a literal word (bash/dash). Decline reshape so the
	// wrapper still fails instead of launching agy with a frozen name.
	failUnknownTilde bool
	// homeTildeNeedsEnv is true for dash-family shells, which leave bare ~
	// literal when HOME is unset or empty. Bash can fall back to passwd data.
	homeTildeNeedsEnv bool
}

// shellBareTildeNeedsHome reports whether bare ~ expansion depends on HOME.
// Dash-family shells do not use the passwd-database fallback that bash uses.
func shellBareTildeNeedsHome(command string) bool {
	base := shellCommandBase(command)
	switch base {
	case "dash", "ash", "busybox":
		return true
	case "sh":
		return !shellShIsBashFamily(command)
	default:
		return false
	}
}

// shellSupportsBraceExpansion reports whether the named shell executable
// performs brace expansion on unquoted `{a,b}` / `file{1,2}` forms.
// Explicit dash/ash/busybox leave braces literal. Bare `sh` is ambiguous
// (/bin/sh may be bash — which still brace-expands when invoked as sh — or
// dash), so we resolve like dollar-quote: bash-family or unknown → true
// (decline reshape) rather than freezing `file{1,2}` as a literal prompt.
func shellSupportsBraceExpansion(command string) bool {
	base := shellCommandBase(command)
	switch base {
	case "dash", "ash", "busybox":
		return false
	case "sh":
		return shellShIsBashFamily(command)
	default:
		// bash, zsh, ksh, and unknown → assume brace expansion exists.
		return true
	}
}

// shellSupportsAssignTilde reports whether the named shell expands ~ in
// assignment-like positions (HOME=~, PATH=/bin:~/x). Bash/zsh/ksh do; dash/ash
// pass those forms literally. Word-initial ~/x is POSIX and is handled
// elsewhere.
//
// `sh` is POSIX regardless of the implementation behind it: assignment-word
// tilde expansion on ordinary arguments is a bash extension disabled in POSIX
// mode, so bash-backed `sh` passes `HOME=~` literally (verified on bash 5.2.21
// via both a `sh` symlink and `bash --posix`). Treating it as bash-family would
// decline the reshape and leave agy waiting in the TUI.
func shellSupportsAssignTilde(command string) bool {
	switch shellCommandBase(command) {
	case "dash", "ash", "busybox", "sh":
		return false
	default:
		return true
	}
}

// shellForcesPosixMode reports whether the bash wrapper starts in POSIX mode,
// which disables the bash extensions this reshaper cares about: assignment-word
// tilde expansion and $BASH_ENV sourcing (both verified on bash 5.2.21).
//
// Three activation paths, all confirmed to leave `HOME=~` literal:
//   - argv before the `-c` payload: `bash --posix -c`, `bash -o posix -c`
//     (flags after `-c` belong to the payload's own argv, not the wrapper).
//   - $POSIXLY_CORRECT in the inherited environment.
//   - an inherited $SHELLOPTS listing `posix`.
//
// Only bash reads these; `sh` is already POSIX and other shells ignore them.
func shellForcesPosixMode(command string, args []string) bool {
	switch shellCommandBase(command) {
	case "bash", "sh":
	default:
		return false
	}
	// Options apply left to right, so the last one wins: `bash -o posix +o posix
	// -c` is NOT posix (5.2.21 prints `[HOME=/tmp]` for that wrapper).
	argvPosix := false
	for i, a := range args {
		if a == "-c" {
			break
		}
		switch {
		case a == "--posix":
			argvPosix = true
		case (a == "-o" || a == "+o") && i+1 < len(args) && args[i+1] == "posix":
			argvPosix = a == "-o"
		}
	}
	if argvPosix {
		return true
	}
	// Env-activated POSIX mode is not cancelled by a `+o posix` wrapper flag:
	// `POSIXLY_CORRECT=1 bash +o posix -c 'printf "[%s]" HOME=~'` still prints a
	// literal `HOME=~`, so this check stays independent of the argv state.
	// An exported-but-empty POSIXLY_CORRECT still starts bash in POSIX mode
	// (verified: `env POSIXLY_CORRECT= HOME=/tmp bash -c 'printf %s HOME=~'`
	// prints a literal `HOME=~`), so presence is what matters, not the value.
	if _, ok := os.LookupEnv("POSIXLY_CORRECT"); ok {
		return true
	}
	for _, opt := range strings.Split(os.Getenv("SHELLOPTS"), ":") {
		if opt == "posix" {
			return true
		}
	}
	return false
}

// shellArgsDisableBraceExpand reports whether the wrapper's own argv turns
// brace expansion off (`bash +B -c …`, `bash +o braceexpand -c …`). Verified on
// bash 5.2.21: both pass a literal `{a,b}`, while `-B` / the default expands.
// Only flags before the `-c` payload count. The `+` forms are bash/zsh/ksh
// spellings; shells that never brace-expand are already handled by dialect.
// shellWrapperFlags captures the option state the wrapper's own argv selects
// before its `-c` payload.
type shellWrapperFlags struct {
	posix   bool
	noBrace bool
	noGlob  bool
}

// shellWrapperFlagsFor computes that state for one wrapper invocation.
func shellWrapperFlagsFor(command string, args []string) shellWrapperFlags {
	return shellWrapperFlags{
		posix:   shellForcesPosixMode(command, args),
		noBrace: shellArgsDisableBraceExpand(args) && !shellOptsListsOption(command, "braceexpand"),
		noGlob:  shellArgsDisableGlob(command, args) || shellOptsListsOption(command, "noglob"),
	}
}

// shellOptsListsOption reports an inherited $SHELLOPTS that names opt. Bash
// re-enables every option listed there after applying the invocation flags, so
// `env SHELLOPTS=braceexpand bash +B -c 'printf "[%s]" {a,b}'` prints `[a][b]`
// on 5.2.21 (the `+B` cannot be trusted) and `env SHELLOPTS=noglob bash -c
// 'printf "[%s]" f*'` prints `[f*]` with no `-f` at all.
//
// $SHELLOPTS is a bash variable: dash and zsh ignore it entirely (verified —
// both still glob under `SHELLOPTS=noglob`), so this only applies to
// bash-family wrappers. Bare `sh` resolves like the other dialect checks.
//
// Note the asymmetry: SHELLOPTS only turns options *on*, so it can override a
// `+B` disable but never undoes `-f`.
func shellOptsListsOption(command, opt string) bool {
	switch shellCommandBase(command) {
	case "bash":
	case "sh":
		if !shellShIsBashFamily(command) {
			return false
		}
	default:
		return false
	}
	for _, entry := range strings.Split(os.Getenv("SHELLOPTS"), ":") {
		if entry == opt {
			return true
		}
	}
	return false
}

// shellArgsSkipStartupFiles reports a wrapper that will not read its startup
// files at all. zsh's `-f` (--no-rcs) does exactly that: with `setopt
// EXTENDED_GLOB` in .zshenv, `zsh -c 'printf "[%s]" foo#'` globs while
// `zsh -f -c` prints a literal `foo#` (verified on zsh 5.9). Bash's --norc only
// covers interactive rc files — $BASH_ENV still runs — so it does not count.

// shellArgsDisableGlob reports whether the wrapper turned pathname generation
// off (`bash -f -c …`, `bash -o noglob -c …`, `dash -f -c …`). Verified on bash
// 5.2.21 and dash 0.5.12: `-f` passes a literal `f*`, and `-f +f` globs again
// (last wins). zsh is excluded from the single-letter form on purpose — there
// `-f` means "skip startup files", not noglob, and `zsh -f -c` still globs —
// but the long `-o noglob` spelling applies everywhere.
func shellArgsDisableGlob(command string, args []string) bool {
	letterIsNoGlob := shellCommandBase(command) != "zsh"
	disabled := false
	for i, a := range args {
		if a == "-c" {
			break
		}
		switch {
		case (a == "-o" || a == "+o") && i+1 < len(args) && args[i+1] == "noglob":
			disabled = a == "-o"
		case letterIsNoGlob && isCompactShellOptionGroup(a) && strings.ContainsRune(a[1:], 'f'):
			disabled = a[0] == '-'
		}
	}
	return disabled
}

// Options apply left to right, so the last one wins: `bash +B -B -c` still
// brace-expands (5.2.21 passes `a` and `b`).
func shellArgsDisableBraceExpand(args []string) bool {
	disabled := false
	for i, a := range args {
		if a == "-c" {
			break
		}
		switch {
		case (a == "-o" || a == "+o") && i+1 < len(args) && args[i+1] == "braceexpand":
			disabled = a == "+o"
		case isCompactShellOptionGroup(a) && strings.ContainsRune(a[1:], 'B'):
			// Single-letter options combine: `bash +BH -c` passes a literal
			// `{a,b}` while `-BH` expands (verified on 5.2.21).
			disabled = a[0] == '+'
		}
	}
	return disabled
}

// isCompactShellOptionGroup reports a `-abc` / `+abc` single-letter option
// bundle (the form `set` accepts at invocation). Long options (`--posix`) and
// non-letter operands are excluded, so callers can test the letters directly.
func isCompactShellOptionGroup(a string) bool {
	if len(a) < 2 || (a[0] != '-' && a[0] != '+') {
		return false
	}
	for i := 1; i < len(a); i++ {
		if (a[i] < 'a' || a[i] > 'z') && (a[i] < 'A' || a[i] > 'Z') {
			return false
		}
	}
	return true
}

// shellSkipContinuations returns the index of the next byte at or after idx,
// stepping over backslash-newline line continuations (which the shell deletes
// before any expansion runs).
func shellSkipContinuations(s string, idx int) int {
	for idx+1 < len(s) && s[idx] == '\\' && s[idx+1] == '\n' {
		idx += 2
	}
	return idx
}

// shellStripContinuations removes backslash-newline pairs so a classifier sees
// the bytes the shell will actually act on: the continued sequence
// `{1.` + backslash-newline + `.3}` is `{1..3}` and expands to 1 2 3.
func shellStripContinuations(s string) string {
	if !strings.Contains(s, "\\\n") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && s[i+1] == '\n' {
			i++
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// shellRunsStartupFiles reports whether the wrapper may source a startup file
// before running its `-c` payload, which can define variables (notably
// OLDPWD) that this process cannot observe.
//
//   - zsh always reads a startup file, even non-interactively and even under
//     `-f` / --no-rcs: /etc/zshenv (Debian/Ubuntu: /etc/zsh/zshenv) is
//     unconditional. Verified on zsh 5.9 — with `setopt EXTENDED_GLOB` there,
//     `zsh -f -c 'printf "[%s]" foo#'` still glob-expands, so `-f` narrows the
//     hazard to the user file but never removes it.
//   - bash reads $BASH_ENV for non-interactive shells. $ENV is *not* a bash
//     signal here: verified on bash 5.2.21 that `env ENV=… bash -c`, a
//     bash-backed `sh -c`, and `bash --posix -c` all ignore it (POSIX sources
//     $ENV only for interactive shells).
//   - dash/ash read $ENV for interactive shells only — `dash -c` sources
//     nothing.
//   - ksh88-era shells did source $ENV non-interactively, so keep it as a
//     signal for ksh / unrecognized shells.
func shellRunsStartupFiles(command string) bool {
	switch shellCommandBase(command) {
	case "dash", "ash", "busybox":
		return false
	case "zsh":
		return true
	case "bash":
		return os.Getenv("BASH_ENV") != ""
	case "sh":
		// bash invoked as `sh` starts in POSIX mode and ignores $BASH_ENV
		// (verified: `env -u OLDPWD BASH_ENV=… sh -c 'printf %s ~-'` prints a
		// literal `~-`); dash-as-sh sources nothing for `-c` either.
		return false
	default:
		// ksh and unknown shells.
		return os.Getenv("BASH_ENV") != "" || os.Getenv("ENV") != ""
	}
}

// shellSupportsColonTildePrefix reports whether an unquoted ':' terminates a
// *word-initial* tilde-prefix (`agy ~:x` → `$HOME:x`). Unlike assignment-word
// tildes this survives POSIX mode, so bash-backed `sh` still does it — resolve
// the implementation the same way brace expansion does.
func shellSupportsColonTildePrefix(command string) bool {
	return shellSupportsBraceExpansion(command)
}

// shellSupportsZshEquals reports whether the named shell performs zsh-style
// equals substitution (`=cmd` → absolute path of cmd) under the default EQUALS
// option. Only zsh does this; bash/dash leave `=cmd` literal.
func shellSupportsZshEquals(command string) bool {
	base := shellCommandBase(command)
	return base == "zsh" || strings.HasPrefix(base, "zsh")
}

// shellSupportsDollarQuote reports whether the named shell supports ANSI-C
// ($'…') and locale ($"…") quoting. Explicit dash/ash/busybox do not. Bare
// `sh` is ambiguous (/bin/sh may be bash or dash), so we resolve symlinks /
// PATH when possible; if the implementation cannot be determined we assume
// dollar-quoting exists (decline reshape) rather than treating $'…' as a
// literal "$…" that would mis-shape bash-as-sh.
func shellSupportsDollarQuote(command string) bool {
	base := shellCommandBase(command)
	switch base {
	case "dash", "ash", "busybox":
		return false
	case "sh":
		return shellShIsBashFamily(command)
	default:
		// bash, zsh, ksh, and unknown → assume dollar-quoting exists.
		return true
	}
}

// shellSupportsLegacyArith reports whether the named shell evaluates bash
// legacy `$[…]` arithmetic. Dash/ash leave those forms literal. Bare `sh`
// resolves like dollar-quote/brace (bash-as-sh still has `$[…]`).
func shellSupportsLegacyArith(command string) bool {
	// Same dialect split as dollar-quote for practical purposes.
	return shellSupportsDollarQuote(command)
}

// shellSupportsPwdTilde reports whether the named shell expands word-initial
// `~+` / `~-` to PWD/OLDPWD. Bash/zsh/ksh do; dash/ash leave them literal.
// Bare `sh` resolves like brace/assign-tilde.
func shellSupportsPwdTilde(command string) bool {
	return shellSupportsBraceExpansion(command)
}

// shellFailsUnknownTildeLogin reports whether the named shell treats an
// unquoted unknown `~user` as an expansion failure (zsh: "no such user or
// named directory") rather than a literal word (bash/dash). Only zsh.
func shellFailsUnknownTildeLogin(command string) bool {
	return shellSupportsZshEquals(command)
}

// shellCommandBase returns the lowercased executable basename without .exe.
func shellCommandBase(command string) string {
	base := strings.ToLower(filepath.Base(filepath.ToSlash(command)))
	return strings.TrimSuffix(base, ".exe")
}

// shellShIsBashFamily resolves what `sh` actually is. Dash-family → false
// (literal braces / $'…'). Bash-family or unresolvable → true (decline
// reshape for brace expansion and ANSI-C quotes rather than assume dash).
func shellShIsBashFamily(command string) bool {
	path := command
	// Bare "sh": locate on PATH so EvalSymlinks can see /bin/sh → dash|bash.
	if !strings.ContainsAny(filepath.ToSlash(command), "/") {
		if p, err := exec.LookPath(command); err == nil {
			path = p
		} else {
			return true // ambiguous
		}
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		resolved = path
	}
	base := shellCommandBase(resolved)
	switch {
	case base == "dash", base == "ash", base == "busybox":
		return false
	case base == "bash", strings.HasPrefix(base, "bash"),
		base == "zsh", strings.HasPrefix(base, "zsh"),
		base == "ksh", strings.HasPrefix(base, "ksh"):
		return true
	default:
		// Still named "sh" after resolve (e.g. macOS /bin/sh is bash-based
		// but not a symlink) — treat as bash-family rather than dash.
		return true
	}
}

// Returns an error when a quote remains open at end-of-input (unterminated
// syntax), when unquoted parentheses appear (bash rejects unmatched ones; we
// do not parse subshells/groups), when unquoted glob / expanding-brace / tilde
// metacharacters appear (we cannot rebuild without losing expansion), or
// when ANSI-C / locale quoting ($'…' / $"…") appears on dollarQuote shells (we
// do not implement those forms; dash/sh leave $'…' as literal '$'+quoted text).
// Mid-word `~` (not word-initial and not after an unquoted assign separator)
// and non-expanding brace forms (`{foo}`) are ordinary literals.
// Assignment-like tilde positions require an unquoted `=` (`HOME=~`) or an
// unquoted `:` after such an `=` (`PATH=/bin:~/x`); quoted separators
// (`'HOME='~`) and bare `foo:~` stay literal. Brace-expansion / dollar-quote
// rejection is gated by opts (dash/sh leave both features off). An unquoted
// `#` at a word boundary ends tokenization (shell comment).
// Backslash-newline line continuations (quoted or unquoted) drop both chars and
// do not start a word (so a following `#` stays a comment).
// Escaped `$` / “ ` “ inside an open `${…}` declines reshape (segment splits
// would break the expansion syntax on rebuild).
// `$` + line-continuation(s) + quote is treated as ANSI-C / locale quoting
// (bash joins them before quote recognition).
// Callers must not turn rejected payloads into a valid command.
func shellWords(s string, opts shellWordOptions) ([]shellWord, error) {
	var words []shellWord
	var segs []shellSegment
	var segCur strings.Builder
	inSingle, inDouble := false, false
	escaped := false
	wordStarted := false
	segStarted := false
	// segExpand is true once an unescaped $ or ` is written in this segment's
	// expansion-eligible context (unquoted / double-quoted).
	segExpand := false
	// segUnquoted is true when the current segment was written outside quotes.
	segUnquoted := false
	// paramDepth counts open ${…} parameter expansions the same way as
	// shellParamCloseBrace: +1 on the `{` of a `${`, -1 on each `}`. Only `${`
	// nests — bash closes a PE at the first `}` regardless of literal braces in
	// the operand (`"${x:-{}"` is the one-character argument `{`), so a bare `{`
	// must not increment the depth.
	// Escaped \$ / \` inside a still-open PE declines reshape.
	paramDepth := 0
	// pendingParamBrace is set after an expandable `$` whose next significant
	// byte is `{`. The following `{` opens (or nests) a PE brace region.
	pendingParamBrace := false
	// sawUnquotedAssign is true once this word has written an unquoted '='
	// that follows a valid unquoted assignment name (HOME=…, not 1foo=… or
	// 'HOME'=…). Bash only tilde-expands after ':' inside such words, so a
	// colon without a prior valid assignment (`foo:~`) stays literal.
	sawUnquotedAssign := false
	// endsWithUnquotedAssignSep is set when the most recent character written
	// into this word was an unquoted '=' (after a valid name) or ':' (after
	// sawUnquotedAssign). Quoted separators ('HOME='~) must not activate tilde
	// expansion — only the resulting byte value is not enough.
	endsWithUnquotedAssignSep := false
	// assignName tracks unquoted bytes before the first unquoted '='. Quoted
	// content before that '=' sets assignNamePolluted so 'HOME'=~ is not
	// treated as an assignment.
	var assignName strings.Builder
	assignNamePolluted := false

	// wordPrefixIsTildeExpandPosition reports whether a following unquoted '~'
	// would tilde-expand: after a valid unquoted assignment '=', or after an
	// unquoted ':' only when the word is already assignment-like.
	wordPrefixIsTildeExpandPosition := func() bool {
		return endsWithUnquotedAssignSep
	}

	flushSeg := func() {
		if segStarted {
			segs = append(segs, shellSegment{Value: segCur.String(), Expand: segExpand, Unquoted: segUnquoted})
			segCur.Reset()
			segStarted = false
			segExpand = false
			segUnquoted = false
		}
	}
	flushWord := func() {
		flushSeg()
		if !wordStarted && len(segs) == 0 {
			return
		}
		var val strings.Builder
		anyExpand := false
		for _, seg := range segs {
			val.WriteString(seg.Value)
			if seg.Expand {
				anyExpand = true
			}
		}
		words = append(words, shellWord{
			Value:    val.String(),
			Expand:   anyExpand,
			Segments: segs,
		})
		segs = nil
		wordStarted = false
		sawUnquotedAssign = false
		endsWithUnquotedAssignSep = false
		assignName.Reset()
		assignNamePolluted = false
	}
	// writeSegWithContext appends c. wasEscaped marks a backslash-escaped byte in an
	// otherwise unquoted context (e.g. HOME\=~): bash treats that byte as
	// literal and does NOT use it as an assignment separator / tilde trigger.
	writeSegWithContext := func(c byte, expandable bool, wasEscaped bool) {
		unquotedCtx := !inSingle && !inDouble && !wasEscaped
		// Starting an expansion after literal content: split so a later
		// Expand=true rebuild cannot re-activate earlier escaped $ / `.
		if expandable && segStarted && !segExpand {
			flushSeg()
		}
		if !segStarted {
			// Escaped bytes are protected from shell substitutions just like
			// quoted bytes. Preserve that distinction for dialect checks such as
			// zsh's word-initial EQUALS expansion (`=cmd`, but not `\=cmd`).
			segUnquoted = unquotedCtx
		}
		if unquotedCtx {
			if c == '=' {
				// Only a valid unquoted assignment LHS activates tilde-after-=
				// (HOME=~, HOME+=~ expand; 1foo=~ and 'HOME'=~ stay literal).
				// Compound += leaves a trailing + on assignName. -= is NOT a
				// bash assignment operator (isValidBashAssignLHS rejects it).
				if !sawUnquotedAssign && !assignNamePolluted && isValidBashAssignLHS(assignName.String()) {
					sawUnquotedAssign = true
					endsWithUnquotedAssignSep = true
				} else if sawUnquotedAssign {
					// name=value=… — further '=' is just value content; still
					// not a fresh assign-sep for tilde (value continues).
					endsWithUnquotedAssignSep = false
				} else {
					endsWithUnquotedAssignSep = false
				}
			} else if c == ':' && sawUnquotedAssign {
				endsWithUnquotedAssignSep = true
			} else {
				// Any other unquoted byte ends the "separator just written" state.
				endsWithUnquotedAssignSep = false
				if !sawUnquotedAssign {
					assignName.WriteByte(c)
				}
			}
		} else {
			// Quoted / escaped content never leaves an unquoted assign sep.
			endsWithUnquotedAssignSep = false
			if !sawUnquotedAssign {
				// Quoted or escaped bytes before a later '=' mean the prefix is
				// not a pure unquoted assignment name ('HOME'=~, H\OME=~).
				assignNamePolluted = true
			}
		}
		segCur.WriteByte(c)
		segStarted = true
		wordStarted = true
		if expandable {
			segExpand = true
		}
	}
	writeSeg := func(c byte, expandable bool) {
		writeSegWithContext(c, expandable, false)
	}
	// writeEscapedExpansion writes a literal $ or ` that was backslash-escaped
	// in its own Expand=false segment. Flushes both before (if current segment
	// is expanding — e.g. "$TASK\$(cmd)") and after, so escaped dollars never
	// share a segment with expandable content in either order.
	//
	// Returns false when the escape sits inside an open ${…} parameter
	// expansion: splitting there rebuilds invalid quote nests
	// (`"${TASK:-"'$(…)}'`). Callers must leave those payloads unshaped.
	writeEscapedExpansion := func(c byte) bool {
		if paramDepth > 0 {
			return false
		}
		if segStarted && segExpand {
			flushSeg()
		}
		writeSegWithContext(c, false, true)
		flushSeg()
		return true
	}
	// noteParamBrace runs after writing '{': only a `${` opens or nests a
	// parameter expansion. A bare `{` inside a PE operand is ordinary text to
	// bash — `"${x:-{}"` (x unset) is the single argument `{`, and
	// `"${x:-a{b}c}"` is `a{bc}` — so counting it would leave paramDepth stuck
	// open and decline reshape for valid payloads.
	noteParamBrace := func() {
		if pendingParamBrace {
			paramDepth++
		}
		pendingParamBrace = false
	}
	noteParamClose := func(c byte) {
		if c == '}' && paramDepth > 0 {
			paramDepth--
		}
	}
	// markPendingParamBrace records that an expandable `$` is followed by `{`
	// (after line continuations); the `{` itself increments paramDepth.
	markPendingParamBrace := func(next byte) {
		if next == '{' {
			pendingParamBrace = true
		}
	}

	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			// Unquoted line continuation: backslash-newline is deleted entirely
			// (bash joins physical lines; do not keep a literal newline).
			// wordStarted was intentionally NOT set when the backslash was seen,
			// so a following `#` at the next line remains a comment.
			if c == '\n' {
				escaped = false
				continue
			}
			// Backslash-escaped content is literal — including \$ and \`.
			// wasEscaped=true so e.g. HOME\=~ does not open an assignment
			// separator at the escaped '=' (bash passes HOME=~ literally).
			if c == '$' || c == '`' {
				if !writeEscapedExpansion(c) {
					return nil, fmt.Errorf("unsupported escaped expansion inside parameter expansion")
				}
			} else {
				writeSegWithContext(c, false, true)
			}
			escaped = false
			continue
		}
		if inSingle {
			if c == '\'' {
				// Close single-quoted segment (may be empty '').
				if !segStarted {
					segs = append(segs, shellSegment{Value: "", Expand: false})
				} else {
					flushSeg()
				}
				inSingle = false
				wordStarted = true
			} else {
				// Single-quoted: literal, no expansion.
				writeSeg(c, false)
			}
			continue
		}
		if inDouble {
			if c == '\\' && i+1 < len(s) {
				next := s[i+1]
				// bash double-quote escapes: \, ", $, `, newline — remove the
				// backslash and keep the next char as literal (so \$ → $),
				// except line continuation (backslash-newline) removes both.
				if next == '$' || next == '`' {
					i++
					if !writeEscapedExpansion(next) {
						return nil, fmt.Errorf("unsupported escaped expansion inside parameter expansion")
					}
					continue
				}
				if next == '\n' {
					i++
					// Line continuation inside double quotes: drop \ and newline.
					continue
				}
				if next == '\\' || next == '"' {
					i++
					writeSeg(next, false)
					continue
				}
			}
			if c == '"' {
				// Quotes inside an open ${…} are part of the expansion operand
				// (`"${x:-"foo bar"}"`), not word delimiters. We do not track
				// that nested quoting state — decline reshape rather than
				// exit double-quote mode and split the word.
				if paramDepth > 0 {
					return nil, fmt.Errorf("unsupported nested quotes inside parameter expansion")
				}
				if !segStarted {
					segs = append(segs, shellSegment{Value: "", Expand: false})
				} else {
					flushSeg()
				}
				inDouble = false
				wordStarted = true
				continue
			}
			// Double-quoted: unescaped $ / ` are expandable only when bash would
			// actually expand them; a lone trailing `$` (`cost$`, `"$"`) is
			// literal. Brace/glob/tilde do not expand inside double quotes, but
			// `{`/`}` still nest paramDepth inside an open ${…}.
			if c == '$' {
				j := nextAfterLineContinuations(s, i+1)
				expandable := j < len(s) && shellDollarStartsExpand(s[j], opts.legacyArith)
				writeSeg(c, expandable)
				if expandable {
					markPendingParamBrace(s[j])
				}
			} else {
				writeSeg(c, c == '`')
				if c == '{' {
					noteParamBrace()
				}
			}
			noteParamClose(c)
			continue
		}
		switch c {
		case '\\':
			// Do not set wordStarted here: a line-continuation backslash must
			// not turn a following `#` into mid-word content. writeSeg (when
			// an escaped character actually contributes) sets wordStarted.
			escaped = true
		case '\'':
			flushSeg() // start a new single-quoted segment
			inSingle = true
			wordStarted = true
		case '"':
			flushSeg() // start a new double-quoted segment
			inDouble = true
			wordStarted = true
		case ' ', '\t', '\n':
			// POSIX/bash IFS whitespace is space, tab, newline only — not CR.
			// A literal `\r` stays inside the word (bash/dash pass one field).
			flushWord()
		case '#':
			// Unquoted # at a word boundary starts a shell comment — stop.
			// Mid-word (# after content or concatenated after a quote close
			// with wordStarted still true) is literal.
			if !wordStarted {
				flushWord()
				return words, nil
			}
			if opts.zshPatterns {
				// zsh EXTENDED_GLOB (settable from the .zshenv we cannot read)
				// makes a mid-word `#` a pathname-generation operator: with the
				// option on, `agy foo#` expands to the matching files and a
				// non-matching `agy zzz#` aborts with "no matches found".
				// Freezing it into a quoted --print value would suppress both.
				return nil, fmt.Errorf("unsupported unquoted shell expansion %q", c)
			}
			writeSeg(c, false)
		case '^':
			// Same story as `#`: with EXTENDED_GLOB, `^pat` is zsh's
			// "everything except" operator. Literal on every other shell.
			if opts.zshPatterns {
				return nil, fmt.Errorf("unsupported unquoted shell expansion %q", c)
			}
			writeSeg(c, false)
		case '(', ')':
			// We do not parse subshells/groups. Unquoted parens are either
			// unmatched (bash syntax error) or full shell syntax we would
			// mis-reshape — leave the original payload alone.
			return nil, fmt.Errorf("unsupported unquoted shell metacharacter %q", c)
		case '*', '?':
			// Unquoted glob patterns expand before agy sees the argv.
			// Rebuilding would single-quote them and freeze the pattern —
			// unless the wrapper turned pathname generation off.
			if !opts.noGlob {
				return nil, fmt.Errorf("unsupported unquoted shell expansion %q", c)
			}
			writeSeg(c, false)
		case '[':
			// Only a complete bracket expression ([…]) is pathname expansion.
			// Unmatched `[` (e.g. `[draft`) is literal in bash/dash — keep it
			// so eligible one-shots still gain --print rather than hanging in
			// the interactive TUI.
			// zsh is stricter than bash/dash: an unmatched `[` aborts the whole
			// command with `bad pattern: [draft` (verified on zsh 5.9, also for
			// mid-word `foo[bar`), so any unquoted `[` declines there.
			if !opts.noGlob && (opts.zshPatterns || looksLikeUnquotedBracketGlob(s, i)) {
				return nil, fmt.Errorf("unsupported unquoted shell expansion %q", c)
			}
			writeSeg(c, false)
		case ']':
			// A lone unquoted ] is literal (it does not open a glob).
			writeSeg(c, false)
		case '~':
			// Word-initial tilde (`~/x`, `~user`) is POSIX — expands on bash
			// and dash when the whole tilde-prefix is unquoted; decline reshape
			// only then. Quoted prefixes (`~"root"`, `~'u'ser`) stay literal
			// so eligible one-shots still gain --print.
			// Assignment-position tilde (`HOME=~`, `PATH=/bin:~/x`) is
			// bash/zsh/ksh only (opts.assignTilde). Dash leaves those literal
			// so we still reshape with --print rather than hanging interactive.
			// Position alone is not enough: `HOME=~"root"` and
			// `PATH=/bin:~no_such_user/x` stay literal in bash — use the same
			// prefix/login validation as word-initial tildes before declining.
			// Mid-word forms without that context (`foo~bar`, `foo:~`) are
			// ordinary literals on all shells.
			if !wordStarted {
				// The bash family ends a tilde-prefix at an unquoted ':' anywhere
				// in the word, not just in assignment values: `bash -c 'agy ~:x'`
				// passes `$HOME:x`. This survives POSIX mode, so bash-as-sh does
				// it too (opts.colonTilde, not opts.assignTilde). Dash keeps
				// `~:x` literal so those payloads still reshape with --print.
				if looksLikeExpandingWordInitialTilde(s, i, opts, opts.colonTilde) {
					return nil, fmt.Errorf("unsupported unquoted shell expansion %q", c)
				}
				writeSeg(c, false)
				continue
			}
			if opts.zshPatterns {
				// Mid-word `~` is EXTENDED_GLOB's "except" operator on zsh (`a~b`).
				// Word-initial tildes are handled above.
				return nil, fmt.Errorf("unsupported unquoted shell expansion %q", c)
			}
			// Assignment-position: ':' ends each tilde-prefix the same as '/'
			// (PATH=~: → PATH=$HOME:). Word-initial tildes only end on '/'.
			if opts.assignTilde && wordPrefixIsTildeExpandPosition() &&
				looksLikeExpandingWordInitialTilde(s, i, opts, true) {
				return nil, fmt.Errorf("unsupported unquoted shell expansion %q", c)
			}
			writeSeg(c, false)
		case '{':
			// Brace expansion (`file{1,2}`, `{a,b}`, `{1..3}`) runs before
			// agy sees argv on bash/zsh/ksh — decline reshape. Dash/sh leave
			// braces literal (opts.braceExpand false). Non-expanding forms
			// like `{foo}` (no comma / `..`) are ordinary literals.
			// Inside ${…} (or the PE-opening `{` after `$`) this is PE syntax /
			// PE body content — track depth and do not treat as brace-expand.
			if !(pendingParamBrace || paramDepth > 0) && opts.braceExpand &&
				looksLikeUnquotedBraceExpansion(s, i, opts.zshPatterns) {
				return nil, fmt.Errorf("unsupported unquoted shell expansion %q", c)
			}
			writeSeg(c, false)
			noteParamBrace()
		case '}':
			// Closing brace alone is literal; expanding forms are rejected
			// when the opening `{` is seen. Still close ${…} paramDepth so a
			// later escaped \$ outside the expansion is not mis-attributed
			// (e.g. `${ROOT}\$dir`).
			writeSeg(c, false)
			noteParamClose(c)
		case '=', ':':
			// zsh MAGIC_EQUAL_SUBST (settable from the unreadable .zshenv)
			// extends equals-substitution to the *value* side of any
			// assignment-like word, not just word-initial `=cmd`: with the
			// option on, `agy review foo==ls` passes `foo=/usr/bin/ls` and
			// `p=a:==ls` fails with `=ls not found` (verified on zsh 5.9), while
			// both are literal without it. A ':' only opens a fresh value
			// segment inside a word that already has an unquoted assignment
			// separator. (`foo=~` needs no special case: mid-word `~` already
			// declines on zsh as an EXTENDED_GLOB operator.)
			// The second `=` may sit past a line continuation, which zsh deletes
			// first: `foo=` + backslash-newline + `=ls` is `foo==ls` and
			// substitutes (verified on zsh 5.9 with MAGIC_EQUAL_SUBST).
			if next := shellSkipContinuations(s, i+1); opts.zshPatterns &&
				next < len(s) && s[next] == '=' && (c == '=' || sawUnquotedAssign) {
				return nil, fmt.Errorf("unsupported unquoted shell expansion %q", c)
			}
			writeSeg(c, false)
		default:
			// ANSI-C ($'…') / locale ($"…") quoting: not implemented on bash-
			// family shells — reject so we never rebuild $'(touch …)' into an
			// expandable substitution. Dash/POSIX sh lack dollar-quotes and
			// treat $'text' as literal '$' + quoted text; keep that path.
			// A bare `$` that does not start an expansion (`cost$`, `foo$.`) is
			// literal so we can still reshape instead of declining for
			// "unquoted expand".
			if c == '$' {
				j := nextAfterLineContinuations(s, i+1)
				if j < len(s) && (s[j] == '\'' || s[j] == '"') {
					if opts.dollarQuote {
						return nil, fmt.Errorf("unsupported ANSI-C or locale quoted string")
					}
					// Non-dollar-quote shell: leading $ is an ordinary literal
					// character before the quote (dash yields value "$text").
					writeSeg(c, false)
					continue
				}
				expandable := j < len(s) && shellDollarStartsExpand(s[j], opts.legacyArith)
				writeSeg(c, expandable)
				if expandable {
					markPendingParamBrace(s[j])
				}
				continue
			}
			writeSeg(c, c == '`')
		}
	}
	if inSingle || inDouble {
		return nil, fmt.Errorf("unterminated quote in shell payload")
	}
	if escaped {
		// Trailing backslash is kept as a literal.
		writeSeg('\\', false)
	}
	flushWord()
	return words, nil
}

// nextAfterLineContinuations returns the index of the next byte in s at or after
// i once unquoted backslash-newline pairs are skipped (bash deletes them before
// other tokenization). Returns len(s) when only continuations remain.
func nextAfterLineContinuations(s string, i int) int {
	for i+1 < len(s) && s[i] == '\\' && s[i+1] == '\n' {
		i += 2
	}
	return i
}

// shellDollarStartsExpand reports whether b can begin an expansion after '$'
// (parameter name, special parameter, ${…}, $(…), $((…)), $$; and `$[…]` when
// legacyArith is true). A lone or otherwise non-expanding '$' is left literal.
// `$[…]` is bash's legacy arithmetic form (still evaluated in double quotes on
// bash 5.x); without recognizing it on bash the reshaper would single-quote
// the token and freeze the expression. On dash/ash, `$[` is literal — do not
// mark expand (that would decline reshape for unquoted `$[1+2` and leave
// interactive agy waiting).
func shellDollarStartsExpand(b byte, legacyArith bool) bool {
	switch b {
	case '{', '(', '@', '*', '#', '?', '-', '!', '_', '$':
		return true
	case '[':
		return legacyArith
	}
	if b >= '0' && b <= '9' {
		return true
	}
	if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') {
		return true
	}
	return false
}

// looksLikeExpandingWordInitialTilde reports whether s[tildeIdx] ('~') starts
// a tilde expansion the wrapper shell would actually perform. The tilde-prefix
// runs from '~' through the first unquoted '/', or through the end of the word
// when there is no '/'. When colonEndsPrefix is true (assignment-position
// tilde after '=' / ':'), an unquoted ':' also ends the prefix — bash expands
// PATH=~: to PATH=$HOME:. Expansion requires every character of that prefix to
// be unquoted and unescaped. Forms like `~"root"`, `~'user'`, and `~us\er`
// keep the tilde literal — return false so reshape can still add --print.
//
// Even a fully unquoted `~name` is only expanding when the login resolves on
// bash/dash (unknown names stay literal). On zsh (opts.failUnknownTilde)
// unknown names fail the expansion — decline reshape. Bare `~` / `~/path`
// always expand via HOME (POSIX). Bare `~+` expands when pwdTilde; bare `~-`
// only when pwdTilde and OLDPWD is non-empty (bash leaves `~-` literal when
// OLDPWD is unset/empty).
func looksLikeExpandingWordInitialTilde(s string, tildeIdx int, opts shellWordOptions, colonEndsPrefix bool) bool {
	if tildeIdx < 0 || tildeIdx >= len(s) || s[tildeIdx] != '~' {
		return false
	}
	// '~' itself is unquoted (caller is in the unquoted branch). Collect the
	// login / special body; any quote or escape in it cancels expansion.
	var login strings.Builder
	for j := tildeIdx + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			// Backslash-newline is a line continuation the shell deletes
			// entirely, so the prefix continues on the next line: the two-line
			// payload `~\<newline>/brief` expands to $HOME/brief on bash and
			// dash (verified on 5.2.21 / 0.5.12). Skip both bytes rather than
			// treating this as a quoted character.
			if j+1 < len(s) && s[j+1] == '\n' {
				j++
				continue
			}
			// Any other backslash quotes the next character → not all-unquoted.
			return false
		case '\'', '"':
			// Quoted material in the prefix (e.g. ~"root") → literal tilde.
			return false
		case '/':
			// Unquoted slash ends the tilde-prefix.
			return shellTildePrefixExpands(login.String(), opts)
		case ':':
			// bash/zsh/ksh end a tilde-prefix at an unquoted ':' — both in
			// assignment values (PATH=~: → $HOME:) and in ordinary words
			// (`agy ~:x` → `$HOME:x`, verified on bash 5.2.21). Dash keeps the
			// ':' in the login name, where it never resolves, so the tilde stays
			// literal there (callers pass colonEndsPrefix=false).
			if colonEndsPrefix {
				return shellTildePrefixExpands(login.String(), opts)
			}
			login.WriteByte(':')
		case ' ', '\t', '\n':
			// Unquoted IFS ends the word.
			return shellTildePrefixExpands(login.String(), opts)
		default:
			login.WriteByte(s[j])
		}
	}
	return shellTildePrefixExpands(login.String(), opts)
}

// shellTildePrefixExpands reports whether an unquoted tilde-prefix body
// (characters after '~', without a trailing path) would expand on this host.
// Empty → HOME (`~`, `~/x`). Bare `~+` expands via PWD when pwdTilde is true
// (bash/zsh/ksh; dash leaves it literal). Bare `~-` expands only when
// pwdTilde and OLDPWD is non-empty — bash 5.x passes literal `~-` when
// OLDPWD is unset/empty, so those should still reshape with --print.
// Stack index zero (`~+0` / `~-0`, including leading zeros) always resolves
// to the current directory on those shells even in a fresh process — decline
// reshape. Non-zero `~+N` / `~-N` need a live directory-stack entry we cannot
// see, so they reshape. Known logins expand via user.Lookup; unknown logins
// stay literal on bash/dash (reshape) but fail on zsh (opts.failUnknownTilde).
func shellTildePrefixExpands(login string, opts shellWordOptions) bool {
	if login == "" {
		if !opts.homeTildeNeedsEnv {
			return true
		}
		// Presence, not value: dash 0.5.12 with an exported-but-empty HOME still
		// expands (`HOME= dash -c 'printf "[%s]" ~ ~/x'` gives `[]` and `[/x]`),
		// while an unset HOME leaves both literal.
		_, ok := os.LookupEnv("HOME")
		return ok
	}
	// Bash/zsh PWD form. Dash: literal (pwdTilde false).
	if login == "+" {
		return opts.pwdTilde
	}
	// ~- needs a usable OLDPWD; otherwise bash leaves the token literal.
	// Our environment is not the whole story: a startup file the wrapper
	// sources first (zsh's .zshenv, bash's $BASH_ENV) can export OLDPWD, and
	// then `agy ~-` expands even though this process sees nothing — verified on
	// bash 5.2.21 (`env -u OLDPWD BASH_ENV=… bash -c 'printf %s ~-'` → /var).
	// Treat it as expanding whenever such a file may run.
	if login == "-" {
		if !opts.pwdTilde {
			return false
		}
		if opts.startupFiles {
			return true
		}
		return shellOldPwdIsUsable(os.Getenv("OLDPWD"))
	}
	if opts.pwdTilde && isPwdTildeStackZero(login) {
		return true
	}
	// Non-zero stack indices (`~+1`, `~-2`) need a directory stack this process
	// cannot see. A fresh `bash -c` has only entry 0, but a startup file can
	// push onto it — with $BASH_ENV running `pushd /tmp`, bash 5.2.21 expands
	// `~+1` to the pre-push directory. Decline reshape when that is possible.
	if opts.pwdTilde && opts.startupFiles && isPwdTildeStackIndex(login) {
		return true
	}
	_, err := user.Lookup(login)
	if err == nil {
		return true
	}
	// Unknown login: bash/dash leave literal; zsh fails the expansion.
	return opts.failUnknownTilde
}

// shellOldPwdIsUsable reports whether an inherited $OLDPWD would survive bash's
// startup validation and therefore make `~-` expand. Bash requires an absolute
// path naming an existing directory and silently clears anything else —
// verified on 5.2.21 that `OLDPWD=/no/such`, `OLDPWD=rel` and
// `OLDPWD=/etc/hosts` all leave `~-` literal, while a real directory expands.
func shellOldPwdIsUsable(v string) bool {
	if v == "" {
		return false
	}
	if !strings.HasPrefix(v, "/") && !filepath.IsAbs(v) {
		return false
	}
	info, err := os.Stat(v)
	return err == nil && info.IsDir()
}

// isPwdTildeStackIndex reports whether login is a bash-style directory-stack
// reference (`+N` / `-N`, any index).
func isPwdTildeStackIndex(login string) bool {
	if len(login) < 2 || (login[0] != '+' && login[0] != '-') {
		return false
	}
	for i := 1; i < len(login); i++ {
		if login[i] < '0' || login[i] > '9' {
			return false
		}
	}
	return true
}

// isPwdTildeStackZero reports whether login is a bash-style directory-stack
// index of zero after `~` (`+0`, `-0`, `+00`, …). Index 0 always exists and
// expands to the current directory; non-zero indices may be missing and are
// left to reshape as literals.
func isPwdTildeStackZero(login string) bool {
	if len(login) < 2 || (login[0] != '+' && login[0] != '-') {
		return false
	}
	for i := 1; i < len(login); i++ {
		if login[i] != '0' {
			return false
		}
	}
	return true
}

// looksLikeUnquotedBracketGlob reports whether s[openIdx] (must be '[') starts
// an unquoted bracket expression […] that bash treats as a pathname pattern.
// Unmatched `[` is a literal character (`agy review [draft` reshapes), so only
// a matching unquoted `]` within the same word makes the word expandable.
//
// Any closing `]` counts — including the degenerate `[]`, `[!]`, `[^]` and
// `[]]` forms. Bash's glob detector does not validate the class body, so those
// words still go through pathname expansion and their behaviour depends on
// shell options we cannot preserve: with `failglob` (inherited through an
// exported BASHOPTS, verified on bash 5.2.21) `agy [!]` aborts with
// `no match: [!]` before agy ever runs, and with `nullglob` the word would
// vanish entirely. Rebuilding them as a quoted `--print '[!]'` value would
// instead launch a permission-skipping agy run, so decline the reshape.
//
// Quote/escape-aware: spaces inside quotes or after a backslash (`[a" "b]`,
// `[a\ b]`) stay in the same word, and a quoted/escaped `]` does not close the
// expression. Unquoted IFS whitespace ends the shell word (CR is not IFS
// whitespace — same as shellWords), leaving the `[` unmatched and literal.
func looksLikeUnquotedBracketGlob(s string, openIdx int) bool {
	if openIdx < 0 || openIdx >= len(s) || s[openIdx] != '[' {
		return false
	}
	inSingle, inDouble := false, false
	escaped := false
	for j := openIdx + 1; j < len(s); j++ {
		c := s[j]
		if escaped {
			// Escaped byte is a literal class member, never the closer.
			escaped = false
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if c == '\\' && j+1 < len(s) {
				j++ // skip escaped byte inside double quotes
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		switch c {
		case '\\':
			escaped = true
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case ' ', '\t', '\n':
			// Unquoted IFS whitespace ends the shell word — `[` stays literal.
			return false
		case ']':
			// Closed bracket expression → bash globs the word.
			return true
		}
	}
	return false
}

// looksLikeUnquotedBraceExpansion reports whether s[openIdx] (must be '{')
// starts a bash brace-expansion pattern in the current unquoted word: a
// matching `}` with an active list `,` or a *valid* sequence `..` form.
// Invalid sequences such as `{foo..bar}` or `{1..x}` are ordinary literals in
// bash (endpoints must be integers or single letters). Bash performs brace
// expansion before quote removal, so separators inside quoted segments do not
// count, but quoted text may appear between unquoted separators
// (`{a,'b'}` expands; `{foo}` does not). Nested braces are tracked at depth;
// unquoted whitespace ends the scan (word boundary).
// braceCCL widens the test for zsh wrappers, where the BRACE_CCL option (which
// .zshenv or the unconditional /etc/zshenv may set) expands a brace group with
// neither a comma nor `..`: with it on, `zsh -c 'printf "[%s]" x{ab}y'` prints
// `[xay][xby]`, while default zsh and bash print `[x{ab}y]` (verified on 5.9 /
// 5.2.21). Any balanced group therefore has to decline on zsh.
func looksLikeUnquotedBraceExpansion(s string, openIdx int, braceCCL bool) bool {
	if openIdx < 0 || openIdx >= len(s) || s[openIdx] != '{' {
		return false
	}
	depth := 0
	inSingle, inDouble := false, false
	escaped := false
	listActive := false // unquoted `,` at depth 1
	seqDots := false    // unquoted `..` at depth 1 (validated on close)
	for j := openIdx; j < len(s); j++ {
		c := s[j]
		if escaped {
			escaped = false
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if c == '\\' && j+1 < len(s) {
				j++ // skip escaped byte inside double quotes
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		switch c {
		case '\\':
			// Backslash-newline is deleted by the shell, so it does not quote
			// the next byte and does not break up `..`.
			if j+1 < len(s) && s[j+1] == '\n' {
				j++
				continue
			}
			escaped = true
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case ' ', '\t', '\n':
			// IFS whitespace only (not CR) — same as shellWords.
			return false
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				if listActive || braceCCL {
					return true
				}
				if seqDots {
					// Validate the body the shell will see, with continuations
					// already removed (`{1.\<newline>.3}` is `{1..3}`).
					return isValidBashBraceSequenceBody(shellStripContinuations(s[openIdx+1 : j]))
				}
				return false
			}
		case ',':
			if depth == 1 {
				listActive = true
			}
		case '.':
			// The second '.' may sit past a line continuation.
			if next := shellSkipContinuations(s, j+1); depth == 1 && next < len(s) && s[next] == '.' {
				seqDots = true
				j = next // consume second '.'
			}
		}
	}
	return false
}

// isValidBashBraceSequenceBody reports whether body (contents inside `{…}`,
// without braces) is a bash sequence expression that actually expands:
// `start..end` or `start..end..incr` where start/end are both integers or both
// single ASCII letters. `{foo..bar}` and `{1..x}` stay literal in bash.
func isValidBashBraceSequenceBody(body string) bool {
	// Nested braces / list commas are not pure sequence forms; list form is
	// handled separately via listActive. Be conservative on nested content.
	if strings.ContainsAny(body, "{},") {
		// Nested `{…}` with `..` somewhere — treat as expansion-active so we
		// never freeze a real nested expand into a quoted literal.
		return strings.Contains(body, "..")
	}
	parts := strings.Split(body, "..")
	if len(parts) != 2 && len(parts) != 3 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
	}
	if !braceSeqEndpointOK(parts[0]) || !braceSeqEndpointOK(parts[1]) {
		return false
	}
	// Both integers or both single letters — mixed types do not expand.
	if braceSeqIsAlpha(parts[0]) != braceSeqIsAlpha(parts[1]) {
		return false
	}
	if len(parts) == 3 && !braceSeqIncrOK(parts[2]) {
		return false
	}
	return true
}

func braceSeqIsAlpha(s string) bool {
	return len(s) == 1 && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z'))
}

func braceSeqEndpointOK(s string) bool {
	if braceSeqIsAlpha(s) {
		return true
	}
	// Integers may have an optional leading + or - (bash `{+1..+3}` expands).
	return braceSeqSignedIntOK(s)
}

func braceSeqIncrOK(s string) bool {
	// Increment is an integer (optional leading + or -). Zero is allowed: bash
	// uses the default step of 1 when the increment is 0 (`{1..3..0}` → 1 2 3).
	return braceSeqSignedIntOK(s)
}

// braceSeqSignedIntOK reports whether s is a non-empty decimal integer with an
// optional leading + or - sign (bash brace-sequence endpoints/increments).
func braceSeqSignedIntOK(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	if s[0] == '-' || s[0] == '+' {
		i = 1
	}
	if i >= len(s) {
		return false
	}
	for ; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isValidBashAssignName reports whether s is a POSIX/bash shell variable name
// suitable for an assignment word (`NAME=value`): [A-Za-z_][A-Za-z0-9_]*.
func isValidBashAssignName(s string) bool {
	if s == "" {
		return false
	}
	c0 := s[0]
	if c0 != '_' && (c0 < 'a' || c0 > 'z') && (c0 < 'A' || c0 > 'Z') {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// isValidBashAssignLHS reports whether s is a valid assignment left-hand side
// as accumulated before the '=' character. Covers plain NAME and compound
// assignment NAME+ (i.e. NAME+=value), which activate tilde expansion after
// the '=' (HOME+=~ → HOME+=/home/…). NAME-= is NOT a bash assignment operator
// (HOME-=~ is a literal argument), so trailing '-' is rejected.
// Indexed forms (A[0]=) hit the unquoted '[' path earlier and already decline.
func isValidBashAssignLHS(s string) bool {
	if isValidBashAssignName(s) {
		return true
	}
	if n := len(s); n >= 2 {
		last := s[n-1]
		// Only += is a compound assignment in bash (not -=).
		if last == '+' {
			return isValidBashAssignName(s[:n-1])
		}
	}
	return false
}

// shellArgMeta is the set of characters that force quoting when serializing a
// token into a bash -c payload. Without this, an unquoted prompt like
// `review;id` becomes two shell statements (`;` is a command separator).
// Covers whitespace, quotes/escapes, expansions, control operators, globbing,
// grouping, comments, history, and tilde.
const shellArgMeta = " \t\n\r\"'\\$`;&|<>*?[](){}#!~"

// quoteAntigravityShellArg quotes s for inclusion in a bash -c string.
// allowExpand=true: double-quote and leave $ / ` unescaped so parameter /
// command expansion still runs (needed for wrappers like agy "$TASK").
// allowExpand=false: prefer single quotes so $ stays literal.
func quoteAntigravityShellArg(s string, allowExpand bool) string {
	if s == "" {
		return `""`
	}
	if !strings.ContainsAny(s, shellArgMeta) {
		return s
	}
	if allowExpand {
		// Double-quote; escape \ and " only. Do NOT escape $ or ` — bash must
		// still expand them inside the rebuilt -c payload.
		var b strings.Builder
		b.Grow(len(s) + 2)
		b.WriteByte('"')
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c == '\\' || c == '"' {
				b.WriteByte('\\')
			}
			b.WriteByte(c)
		}
		b.WriteByte('"')
		return b.String()
	}
	// Literal: single quotes preserve $ and ` exactly (bash single-quote rules).
	if !strings.Contains(s, "'") {
		return "'" + s + "'"
	}
	// Value contains single quotes — fall back to double quotes with full
	// escapes including $ and ` so nothing expands.
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' || c == '"' || c == '$' || c == '`' {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	b.WriteByte('"')
	return b.String()
}

// replaceDashCPayload returns a copy of args with the string following the first
// `-c` flag replaced by payload, mirroring how shellDashCPayload locates it.
func replaceDashCPayload(args []string, payload string) []string {
	out := make([]string, len(args))
	copy(out, args)
	for i, a := range out {
		if a == "-c" && i+1 < len(out) {
			out[i+1] = payload
			return out
		}
	}
	return out
}

// scope names the sender whose tracked cwd this command reads and writes; the
// zero value is the process-wide default (see cwdScope).
//
// It resolves the working directory and hands off to runLocalCommandIn.
// executeTerminalCommand calls that directly, with the cwd it already resolved,
// so a command's directory is derived exactly once (see
// commandUploadScanRoot).
func runLocalCommand(cfg *Config, cmd string, args []string, cwd string, timeoutMs int64, scope cwdScope) (string, error) {
	return runLocalCommandIn(cmd, args, resolveWorkDir(cfg, cwd, scope), timeoutMs, scope)
}

// runLocalCommandIn runs one execute in an already-resolved working directory.
func runLocalCommandIn(cmd string, args []string, workDir string, timeoutMs int64, scope cwdScope) (string, error) {
	timeout := resolveExecTimeout(timeoutMs)

	// Unix (macOS/Linux): exec the command directly. The terminal-service
	// already wraps shell-bound commands (built-ins, &&/||, pipes) in
	// `bash -c "..."` before dispatch, so here we just run cmd + args with
	// no PowerShell/cmd.exe involvement. Without this branch, Unix agents
	// fall through to the Windows fallback path and try to exec
	// powershell.exe, which doesn't exist on macOS/Linux.
	//
	// A DIRECT `agy …` takes that bare-exec route on Windows too: the CLI is a
	// console app that streams, and wrapping it in PowerShell breaks the stream.
	// The predicate here is deliberately isAntigravityCommand and NOT the
	// wrapper superset commandRunsAntigravity — a `powershell -EncodedCommand
	// <agy …>` sent down this route would be exec'd as a literal program on the
	// bare path, losing CLIXML filtering, the temp-file fallback for oversized
	// scripts and hardenNonAgentCommand. Wrapped payloads keep their PowerShell
	// transport and get their quota capture armed inside
	// runLocalCommandWindows instead.
	if runtime.GOOS != "windows" || isAntigravityCommand(cmd) {
		return runLocalCommandUnix(cmd, args, workDir, timeout)
	}
	return runLocalCommandWindows(cmd, args, workDir, timeout, scope)
}

// runLocalCommandWindows runs one execute through the Windows transport chain:
// encoded PowerShell (argument or temp .ps1), a dedicated process for the
// streaming CLI agents, a one-shot hardened process for test runners,
// `runViaShell`, or the persistent PowerShell instance with its restart and
// one-shot fallbacks.
//
// Split out of runLocalCommand — which now holds only the route decision — for
// one reason: every one of those transports can spawn `agy` (terminal-service
// ships a Windows execute as `powershell -EncodedCommand <base64>`, whatever the
// payload), and there was no single place to arm the quota capture around them.
// It carries no build tag, so a test can drive the whole chain on any OS through
// the runEncodedPowerShellViaArgFn / runPowerShellCommandViaTempFileFn seams.
func runLocalCommandWindows(cmd string, args []string, workDir string, timeout time.Duration, scope cwdScope) (string, error) {
	// One arm covers the whole chain below: every transport runs synchronously
	// inside this window, and the fallbacks are sequential rather than
	// concurrent, so a failover cannot double-arm. Unlike the Unix path there is
	// no post-Start hook to hang this on — the transports own their own
	// processes — so the window opens before the child does. That is not one
	// wasted probe: PowerShell startup alone is 300-800ms, and until a port is
	// memoized every tick is a full discovery attempt over both install trees,
	// so the pre-server window is several log scans (the immediate probe plus
	// the 250ms ramp, then one per steady interval), bounded by the poller's own
	// attempt/duration caps. It also buys no guarantee: a server that binds and
	// exits between two ticks is never sampled, and with no memoized port the
	// tail window is skipped too. What it does buy is that a sequential failover
	// through the chain below cannot double-arm.
	//
	// Every transport hands its wrapper PID to the capture as soon as it
	// starts (onStart), and the persistent PowerShell hands its host's: the
	// capture's resolver then finds the agy process that wrapper runs, so the
	// run's settle can read agy's own log block.
	capture := armAntigravityCaptureForCommand("windows execute", cmd, args)
	defer capture.Finish()
	onStart := capture.SetWrapper

	// Check if this is an encoded PowerShell command (already Base64 encoded by terminal-service)
	isEncodedPowerShell := strings.ToLower(cmd) == "powershell" &&
		len(args) >= 2 &&
		strings.ToLower(args[0]) == "-encodedcommand"

	if isEncodedPowerShell {
		return runEncodedPowerShellCommand(args[1], workDir, timeout, onStart)
	}

	// Check if this is a regular PowerShell command with -Command that needs encoding
	// This handles legacy commands that weren't encoded by terminal-service
	isPowerShellCommand := strings.ToLower(cmd) == "powershell" &&
		len(args) >= 2 &&
		strings.ToLower(args[0]) == "-command"

	if isPowerShellCommand {
		// Encode the script locally to prevent escaping issues
		script := strings.Join(args[1:], " ")
		encoded := encodeForPowerShell(script)
		return runEncodedPowerShellCommand(encoded, workDir, timeout, onStart)
	}

	// Non-PowerShell commands. classifyLine (the original name) drives every
	// routing decision below.
	classifyLine := buildPowerShellCommandLine(cmd, args)

	// CLI coding agents (claude, codex) use interactive/streaming output
	// that doesn't work with persistent PowerShell stdin pipes.
	// Always spawn a new powershell.exe process for these commands.
	// This branch runs before shim resolution and launches from the original
	// name: cachedResolveClaudePath rewrites the first len("claude") characters
	// of the line. It relies on the host's process-scoped execution-policy bypass.
	cmdLower := strings.ToLower(cmd)
	isCLIAgent := cmdLower == "claude" || cmdLower == "codex"
	if isCLIAgent {
		fmt.Printf("%s[aiexpedite] Using dedicated process for CLI agent: %s%s\n", colorCyan, cmd, colorReset)
		agentLine := classifyLine
		// Resolve full path for claude since it may not be in fallback PowerShell's PATH.
		// Result is cached after the first resolution to avoid repeated PATH lookups and
		// filesystem scans on every Claude command.
		if strings.HasPrefix(cmdLower, "claude") {
			claudePath := cachedResolveClaudePath()
			if claudePath != "" && claudePath != "claude" {
				agentLine = claudePath + agentLine[6:] // 6 = len("claude")
			}
		}
		return runLocalCommandFallbackFn(agentLine, workDir, timeout, onStart, scope)
	}

	// cmdLine is what every remaining transport runs. It differs from
	// classifyLine only when preferBatchShim swaps a bare name for its .cmd/.bat
	// shim (`npm` -> `npm.cmd`), so PowerShell never loads npm.ps1 under a
	// restrictive execution policy. `npm test` is still a test runner, but it
	// runs as `npm.cmd test`.
	cmdLine := classifyLine
	if launch := preferBatchShim(cmd, args); launch != cmd {
		fmt.Printf("%s[aiexpedite] Launching %s instead of %s (skips its .ps1 under a restrictive execution policy)%s\n",
			colorCyan, launch, cmd, colorReset)
		cmdLine = buildPowerShellCommandLine(launch, args)
	}

	// Test runners need per-command non-interactive defaults (CI=1,
	// FORCE_COLOR=0, NO_COLOR=1, PYTHONUNBUFFERED=1). The long-lived persistent
	// PowerShell fixes its env at startup and cannot inject them per command, so
	// route a detected test runner through a one-shot hardened process instead —
	// runLocalCommandFallback calls hardenNonAgentCommand, which layers
	// testRunnerEnvDefaults UNDER the authoritative git/editor safety overlay.
	// See EXECUTION_LIVENESS_REDESIGN.md → test-runner profile.
	if isTestRunnerCommand(classifyLine) {
		fmt.Printf("%s[aiexpedite] Using one-shot hardened process for test runner: %s%s\n",
			colorCyan, cmd, colorReset)
		return runLocalCommandFallbackFn(cmdLine, workDir, timeout, onStart, scope)
	}

	// Route bash-style commands (containing && or ||) through a one-shot
	// PowerShell process on Windows when the persistent PS instance is not
	// available. pwsh.exe is preferred (supports && natively); powershell.exe
	// is the fallback when pwsh.exe is not on PATH.
	if runtime.GOOS == "windows" && isBashStyleCommand(classifyLine) && !isPowerShellSpecificCommand(cmd) && !IsPersistentPSPwsh() {
		fmt.Printf("%s[aiexpedite] Routing bash-style command via one-shot powershell.exe (persistent PS unavailable)%s\n", colorCyan, colorReset)
		return runViaShell(cmdLine, workDir, timeout, onStart)
	}

	// Try persistent PowerShell first (much faster - avoids 300-800ms startup)
	ps, err := GetPowerShell()
	if err != nil {
		fmt.Printf("%s[aiexpedite] Persistent PowerShell unavailable, using fallback%s\n", colorYellow, colorReset)
		return runLocalCommandFallbackFn(cmdLine, workDir, timeout, onStart, scope)
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	capture.SetWrapper(ps.HostPID())
	output, hostCwd, err := ps.Execute(ctx, cmdLine, workDir)
	if err != nil {
		// ExitCodeError means the command ran but exited non-zero — the PS
		// process itself is fine, so don't restart or retry.
		if _, isExitErr := err.(*ExitCodeError); isExitErr {
			return output, err
		}

		// Process-level failure: try restarting PS once then retry.
		if restartErr := RestartPowerShell(); restartErr != nil {
			fmt.Printf("%s[aiexpedite] PowerShell restart failed, using fallback%s\n", colorYellow, colorReset)
			return runLocalCommandFallbackFn(cmdLine, workDir, timeout, onStart, scope)
		}

		ps, err = GetPowerShell()
		if err != nil {
			return runLocalCommandFallbackFn(cmdLine, workDir, timeout, onStart, scope)
		}
		capture.SetWrapper(ps.HostPID())

		// Reuse the original context so the retry does not exceed the
		// caller-requested timeout.  Creating a fresh full-timeout context here
		// could allow the command to run for up to 2× the requested duration.
		output, hostCwd, err = ps.Execute(ctx, cmdLine, workDir)
		if err != nil {
			return runLocalCommandFallbackFn(cmdLine, workDir, timeout, onStart, scope)
		}
	}

	// Record THIS command's own resulting cwd against its scope.
	//
	// hostCwd comes back from Execute, captured under the host's execution
	// mutex. Re-reading the shared host here (GetTrackedCwd) would be a race:
	// the persistent PowerShell is shared by every Pub/Sub callback, so a
	// second command could run — or restart the host — between Execute
	// returning and the read, and this command would then record the OTHER
	// command's directory and later run in the wrong worktree.
	if hostCwd != "" {
		setTrackedCwd(scope, hostCwd)
	}

	return output, nil
}

// fallbackPSExe caches the resolved PowerShell executable path so that
// runLocalCommandFallback does not re-run exec.LookPath on every invocation.
var (
	fallbackPSExe     string
	fallbackPSExeOnce sync.Once
)

func getFallbackPSExe() string {
	fallbackPSExeOnce.Do(func() {
		fallbackPSExe = "powershell.exe"
		if _, err := exec.LookPath("pwsh.exe"); err == nil {
			fallbackPSExe = "pwsh.exe"
		}
	})
	return fallbackPSExe
}

// claudePathCache caches the resolved Claude executable path so that the PATH
// lookup and filesystem scan in resolveClaudePath are not repeated on every
// Claude command invocation.
//
// Guarded by a mutex rather than a sync.Once because the memo must be
// REFRESHABLE. This agent outlives a Claude Code upgrade — the update runs as
// an ordinary command inside a session, nothing restarts us — and an upgrade
// can move the binary: the Windows layout is literally version-scoped
// (%APPDATA%\Claude\claude-code\<version>\claude.exe), so 2.1.237 -> 2.1.251
// is a different path. A once-only memo pinned the pre-upgrade path for the
// rest of the process's life, which made the post-update smoke validate the
// OLD install (or report it missing) instead of the newly installed one — the
// exact thing that smoke exists to check. See refreshCachedClaudePath.
var (
	claudePathMu     sync.Mutex
	claudePathCached string
	claudePathKnown  bool
)

// cachedResolveClaudePath returns the Claude executable path, resolving it on
// first call and reusing the result until something explicitly refreshes it.
func cachedResolveClaudePath() string {
	claudePathMu.Lock()
	defer claudePathMu.Unlock()
	if !claudePathKnown {
		claudePathCached = resolveClaudePath()
		claudePathKnown = true
	}
	return claudePathCached
}

// refreshCachedClaudePath re-runs resolution, replaces the memo and returns the
// fresh path.
//
// Called from the CLI-maintenance smoke, which runs at most once per cooldown
// window (15 minutes), so the memo still absorbs the per-command lookups it
// exists for. The fresh answer is written back into the SHARED memo rather than
// kept private to the smoke on purpose: a smoke that just validated the newly
// installed binary must not leave interactive sessions launching the
// pre-upgrade one.
func refreshCachedClaudePath() string {
	resolved := resolveClaudePath()
	claudePathMu.Lock()
	claudePathCached = resolved
	claudePathKnown = true
	claudePathMu.Unlock()
	return resolved
}

// resetCachedClaudePath drops the memo so the next caller re-resolves.
// Test-only seam.
func resetCachedClaudePath() {
	claudePathMu.Lock()
	claudePathCached = ""
	claudePathKnown = false
	claudePathMu.Unlock()
}

// buildFallbackProbeCommand wraps a user command line for the one-shot fallback
// PowerShell so it (a) PRESERVES the user command's native exit code and (b)
// still reports the final working directory for cd tracking.
//
// The status and exit code must be captured IMMEDIATELY after the user command
// — before the Write-Host/Get-Location cwd probe runs — because those trailing
// cmdlets succeed and would otherwise reset the effective exit status, making
// `powershell -Command` exit 0 and mask a failing native command such as
// `npm test` / `pytest` as success. psExitCaptureScript also turns a program
// that never started (not found, or its .ps1 blocked by execution policy) into
// exit 1; its error text is already in the combined output. $LASTEXITCODE is
// $null when the command ran no native process (a pure cmdlet that did not fail
// terminally); treat that as success. A terminating error aborts before the
// probe, so PS already exits non-zero (cwd tracking is best-effort and skipped
// in that case).
//
// psResetScript runs BEFORE the user command, mirroring the persistent host in
// powershell_windows.go. The user command runs at top level here (no `& { }`),
// so the status capture follows it directly.
func buildFallbackProbeCommand(cmdLine, sentinel string) string {
	return psResetScript +
		cmdLine +
		"\n" + psStatusCaptureStatement +
		"\n" + psExitCaptureScript +
		"\nWrite-Host '" + sentinel + "'" +
		"\n(Get-Location).Path" +
		"\nif ($null -eq $__aix_exit) { exit 0 } else { exit $__aix_exit }"
}

// runLocalCommandFallback uses traditional process spawning (slow but reliable).
// Prefers pwsh.exe (PowerShell 7+) when available for better compatibility.
// After the command runs, it queries the final working directory so that cd
// commands are tracked even through the fallback path.
func runLocalCommandFallback(cmdLine string, workDir string, timeout time.Duration, onStart func(pid int), scope cwdScope) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	psExe := getFallbackPSExe()

	// Append a pwd probe so we can track directory changes from this process.
	// The sentinel line lets us split user output from the directory result.
	const cwdSentinel = "<<<AIX_CWD_PROBE>>>"
	probeCmd := buildFallbackProbeCommand(cmdLine, cwdSentinel)

	c := exec.CommandContext(ctx, psExe, psHostArgs("-Command", probeCmd)...)
	hideWindow(c)
	// Headless hardening: authoritative non-interactive git/editor/credential env.
	hardenNonAgentCommand(c, cmdLine)
	if workDir != "" {
		c.Dir = workDir
	}

	// Use Start/Wait instead of CombinedOutput so the PID is registered
	// with the orphan scanner while the command runs.
	var combined bytes.Buffer
	c.Stdout = &combined
	c.Stderr = &combined
	if startErr := c.Start(); startErr != nil {
		return "", startErr
	}
	if c.Process != nil {
		globalProcessRegistry.Register(c.Process.Pid, "pubsub:fallback")
		defer globalProcessRegistry.Deregister(c.Process.Pid)
	}
	notifyProcessStart(onStart, c)
	err := c.Wait()
	rawOut := combined.Bytes()
	out := string(rawOut)

	// Extract and strip the cwd probe from the output.
	if idx := strings.Index(out, cwdSentinel); idx != -1 {
		remainder := strings.TrimLeft(out[idx+len(cwdSentinel):], "\r\n")
		// remainder is: <newline><cwd path><newline>
		lines := strings.SplitN(remainder, "\n", 2)
		if len(lines) >= 1 {
			cwd := strings.TrimRight(lines[0], "\r\n ")
			if cwd != "" {
				setTrackedCwd(scope, cwd)
			}
		}
		out = out[:idx]
	}

	return strings.TrimRight(out, "\r\n"), err
}

// resolveClaudePath finds the full path to claude.exe
// Claude Code CLI is typically installed in %APPDATA%\Claude\claude-code\<version>\claude.exe
func resolveClaudePath() string {
	// First check if claude is in PATH
	if path, err := exec.LookPath("claude"); err == nil {
		return path
	}
	if path, err := exec.LookPath("claude.exe"); err == nil {
		return path
	}

	// Check common Claude Code installation locations
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "claude"
	}

	// Claude Code CLI location: %APPDATA%\Claude\claude-code\<version>\claude.exe
	claudeCodeDir := filepath.Join(homeDir, "AppData", "Roaming", "Claude", "claude-code")
	if entries, err := os.ReadDir(claudeCodeDir); err == nil {
		// Find the latest version directory using semver comparison so that
		// v1.10.0 correctly ranks higher than v1.9.0 (lexicographic > fails here).
		var latestVersion string
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			name := entry.Name()
			// Normalise: semver.Compare requires a leading "v"
			candidate := name
			if !strings.HasPrefix(candidate, "v") {
				candidate = "v" + candidate
			}
			if latestVersion == "" {
				latestVersion = name
				continue
			}
			existing := latestVersion
			if !strings.HasPrefix(existing, "v") {
				existing = "v" + existing
			}
			if semver.Compare(candidate, existing) > 0 {
				latestVersion = name
			}
		}
		if latestVersion != "" {
			claudePath := filepath.Join(claudeCodeDir, latestVersion, "claude.exe")
			if _, err := os.Stat(claudePath); err == nil {
				fmt.Printf("%s[aiexpedite] Found Claude Code at: %s%s\n", colorCyan, claudePath, colorReset)
				return claudePath
			}
		}
	}

	// Fallback to just "claude" and hope it's in PATH
	return "claude"
}

// needsQuoting reports whether a command-line argument must be wrapped in
// double-quotes before being embedded in a PowerShell command string.
// Quotes are required when the arg contains spaces, literal double-quotes,
// or PowerShell metacharacters that would be misinterpreted without quoting.
// buildPowerShellCommandLine joins cmd and args into one PowerShell command
// line, quoting args that contain spaces or special shell characters that
// PowerShell would misinterpret. Embedded double quotes are doubled.
func buildPowerShellCommandLine(cmd string, args []string) string {
	cmdLine := cmd
	for _, arg := range args {
		if needsQuoting(arg) {
			cmdLine += " \"" + strings.ReplaceAll(arg, "\"", "\"\"") + "\""
		} else {
			cmdLine += " " + arg
		}
	}
	return cmdLine
}

func needsQuoting(s string) bool {
	for _, r := range s {
		switch r {
		case ' ', '\t', '\n', '\r', '"', '\'', '`', '$', '&', '|', '<', '>', '(', ')', '{', '}', ';', ',', '@', '#':
			return true
		}
	}
	return false
}

/* --------------------------------------------------------------------------
   Path Safety Validation
   -------------------------------------------------------------------------- */

// isPathSafeUnder validates that path is within baseDir to prevent traversal.
// A separator is appended to the base before prefix-matching so that
// "/tmp2/file" is not incorrectly accepted when the base is "/tmp".
// Relative paths in path are resolved relative to baseDir.
func isPathSafeUnder(path, baseDir string) bool {
	// Resolve path relative to baseDir (handles both relative and absolute)
	var abs string
	if filepath.IsAbs(path) {
		abs = filepath.Clean(path)
	} else {
		abs = filepath.Clean(filepath.Join(baseDir, path))
	}
	base := filepath.Clean(baseDir) + string(filepath.Separator)
	absWithSep := abs + string(filepath.Separator)
	// Windows paths are case-insensitive - normalize to lowercase to prevent bypass
	if runtime.GOOS == "windows" {
		absWithSep = strings.ToLower(absWithSep)
		base = strings.ToLower(base)
	}
	return strings.HasPrefix(absWithSep, base)
}

/* --------------------------------------------------------------------------
   File Upload Helper Functions
   -------------------------------------------------------------------------- */

// mediaExtensions is the whitelist of file extensions eligible for upload.
// Kept narrow on purpose — we want screenshots, video captures, and test
// recordings, NOT test reports, source maps, or random JSON blobs that happen
// to land in the workdir while a command runs.
var mediaExtensions = map[string]struct{}{
	".png":  {},
	".jpg":  {},
	".jpeg": {},
	".gif":  {},
	".webp": {},
	".webm": {},
	".mp4":  {},
	".mov":  {},
}

// ignoredDirs are directory names pruned from the walk regardless of depth.
// The mtime filter would already exclude pre-existing files inside these
// trees, but pruning the walk saves 10-100x on repos with large dependency
// caches. Restricted to dependency/cache trees only — generic build-output
// directories (dist, build, out, target, bin, obj) are NOT pruned because
// test frameworks routinely write screenshots/videos under those paths and
// the upload feature is meant to discover them.
var ignoredDirs = map[string]struct{}{
	"node_modules":  {},
	".git":          {},
	".hg":           {},
	".svn":          {},
	".next":         {},
	".nuxt":         {},
	".turbo":        {},
	".cache":        {},
	".parcel-cache": {},
	".pytest_cache": {},
	".mypy_cache":   {},
	".ruff_cache":   {},
	".tox":          {},
	".venv":         {},
	"venv":          {},
	"__pycache__":   {},
	"vendor":        {},
}

// sensitiveBasenamePrefixes is a deny-list of basename prefixes that look
// like deliberately disguised credential files (e.g. "id_rsa.jpg",
// ".env.png", "credentials.mov"). Extension whitelisting alone doesn't
// catch a base64-encoded secret renamed to <something>.png; this is
// defense-in-depth against the user accidentally — or maliciously —
// dropping such a file into a workdir we're about to ship to GCS.
//
// Matched case-insensitively against the file basename (without
// directory) via simple HasPrefix comparison. Unicode-lookalike attacks
// (e.g. Cyrillic "е" in place of Latin "e") are NOT defended against —
// the primary control is the user not dropping credential files into
// their repo; this list catches the common-typo case.
var sensitiveBasenamePrefixes = []string{
	".env",
	"id_rsa",
	"id_dsa",
	"id_ecdsa",
	"id_ed25519",
	".npmrc",
	".pypirc",
	".netrc",
	".aws",
	".gcp",
	".kube",
	"credentials",
	"service-account",
	"service_account",
	"secret",
}

// mtimeSkew is the slack we subtract from the session start time to avoid
// dropping files written within a millisecond of session start due to clock
// rounding or filesystem timestamp resolution (HFS+ is 1s, FAT32 is 2s).
const mtimeSkew = 5 * time.Second

// maxUploadFiles caps total uploads per command/session.  Without a cap, a
// repo dropping hundreds of screenshots per run could exhaust memory and GCS
// quota. The mtime filter already excludes pre-existing files, so 50 is
// generous for a single test run.
const maxUploadFiles = 50

// detectOutputFilesSince finds media files newly written under workDir during
// the current command/session. Files are kept if:
//  1. Extension is in mediaExtensions (PNG, JPG, GIF, WEBP, WEBM, MP4, MOV)
//  2. Basename does not match any sensitiveBasenamePrefixes pattern
//  3. ModTime >= sessionStart - mtimeSkew
//  4. Path stays within workDir (no symlink escape)
//  5. Not inside an ignored dependency/cache directory (node_modules, .git, etc.)
//
// Nothing is walked when workDir is a filesystem root, the home folder or a
// folder that contains it (artifactScanRootRefusal).
//
// This replaces an older heuristic that scanned a hardcoded list of
// framework-specific directories (test-results/, test-results-ui/). The
// mtime-based approach catches screenshots wherever a framework or custom
// config writes them — cypress/screenshots/, wdio-output/, artifacts/,
// .maestro/output/, or anywhere else the user has configured — without
// requiring the Go binary to know about every framework.
//
// sessionStart should be the time the command (or interactive session)
// started. Pass time.Time{} (zero) to disable the mtime filter and accept
// any matching media file under workDir — only used by tests; production
// callers always pass a real start time.
func detectOutputFilesSince(workDir string, sessionStart time.Time) []string {
	return detectOutputFilesSinceCtx(context.Background(), workDir, sessionStart)
}

// detectOutputFilesSinceCtx is detectOutputFilesSince with a cancellable walk.
// The post-session scan runs under a hard deadline (see
// sessionArtifactCollectTimeout); when that deadline expires the caller stops
// waiting, so the walk must stop too — otherwise an abandoned goroutine keeps
// stat-ing a huge or network-mounted tree, and worse, goes on to upload
// objects nobody will ever reference (Codex P2, round 4).
//
// A refused root is logged here. The command and session paths call
// scanOutputFilesSince instead, so they can report the refusal against their
// own id rather than print "scanned … → 0" for a scan that never ran.
func detectOutputFilesSinceCtx(ctx context.Context, workDir string, sessionStart time.Time) []string {
	files, refusal := scanOutputFilesSince(ctx, workDir, sessionStart)
	if refusal != "" {
		fmt.Printf("[file-upload] Skipping media scan of %s: it is %s; artifacts are collected only from a project folder\n", workDir, refusal)
	}
	return files
}

// scanOutputFilesSince is the walk behind detectOutputFilesSinceCtx. When
// artifactScanRootRefusal refuses the root it walks nothing and returns the
// reason; otherwise the reason is "".
func scanOutputFilesSince(ctx context.Context, workDir string, sessionStart time.Time) ([]string, string) {
	files := []string{}

	if workDir == "" {
		return files, ""
	}

	absBase, err := filepath.Abs(workDir)
	if err != nil {
		fmt.Printf("[file-upload] Cannot resolve workDir %q: %v\n", workDir, err)
		return files, ""
	}

	// Never walk a filesystem root, the home folder or a folder above it. This
	// is asked here and again once symlinks are resolved, because either
	// spelling can be the one that names the home folder.
	if refusal := artifactScanRootRefusal(absBase); refusal != "" {
		return files, refusal
	}

	// Resolve symlinks before walking. filepath.WalkDir does NOT descend into
	// symlinked directories, so if workDir itself (or any ancestor in the
	// path) is a symlink — common when the user's repo lives under a
	// symlinked path like /var → /private/var on macOS, or when CI mounts a
	// workspace via symlink — the walk would return nothing. EvalSymlinks
	// resolves the entire chain to a canonical real path. If resolution
	// fails (e.g., the workdir was deleted between command dispatch and
	// session end), fall through to the original absBase so the walk's own
	// error handling reports the not-exist condition.
	if resolved, resolveErr := filepath.EvalSymlinks(absBase); resolveErr == nil {
		if resolved != absBase {
			if refusal := artifactScanRootRefusal(resolved); refusal != "" {
				return files, refusal
			}
		}
		absBase = resolved
	} else if !errors.Is(resolveErr, fs.ErrNotExist) {
		fmt.Printf("[file-upload] Cannot resolve symlinks for %q: %v\n", absBase, resolveErr)
	}

	cutoff := time.Time{}
	if !sessionStart.IsZero() {
		cutoff = sessionStart.Add(-mtimeSkew)
	}

	// Several folders are read at once (artifact_scan_walk.go): the same
	// folders pruned and files kept, in the same order, as one at a time.
	found, walkErr := walkArtifactCandidates(ctx, absBase, cutoff)
	if walkErr != nil {
		fmt.Printf("[file-upload] Walk error in %s: %v\n", absBase, walkErr)
	}
	return append(files, found...), ""
}

// extractWorkspaceID extracts workspaceID from command message
// Returns empty string if not provided - caller must handle this case
func extractWorkspaceID(cmd commandMsg) string {
	return cmd.WorkspaceID
}

/* --------------------------------------------------------------------------
   Global Session Manager
   -------------------------------------------------------------------------- */

// globalSessionManager is the package-level SessionManager instance,
// initialized in StartAgent (agent.go).
var globalSessionManager *SessionManager

// globalCodexAppServerManager is the package-level CodexAppServerManager
// instance, initialized in StartAgent (agent.go). Sessions launched here
// drive Codex via its JSON-RPC stdio app-server protocol (separate code path
// from the existing `codex exec` CLI integration in session.go).
var globalCodexAppServerManager *CodexAppServerManager

// globalGrokACPManager is the package-level GrokACPManager instance,
// initialized in StartAgent (agent.go). Sessions launched here drive xAI
// Grok Build CLI via its ACP (Agent Client Protocol) JSON-RPC stdio
// interface (`grok agent stdio`), preferring the user's local `grok login`
// cached token over an API-key fallback so usage ties to the terminal
// computer user's Grok / X account.
var globalGrokACPManager *GrokACPManager

// globalClaudeNativeManager is the package-level ClaudeNativeManager instance,
// initialized in StartAgent (agent.go). Sessions launched here drive Claude
// Code in structured `--output-format stream-json` mode and forward its frames
// verbatim as `claude_native_*` chunks (separate code path from the generic
// display-text `stream` integration in session.go).
var globalClaudeNativeManager *ClaudeNativeManager

// globalAntigravityNativeManager is the package-level AntigravityNativeManager
// instance, initialized in StartAgent (agent.go). Sessions use one-shot agy
// stream-json stdin with exact `--conversation <id>` resume and publish
// antigravity_native_* chunks for the frontend native chat path.
var globalAntigravityNativeManager *AntigravityNativeManager

// globalOpenCodeNativeManager is the package-level OpenCodeNativeManager
// instance, initialized in StartAgent (agent.go). Sessions use one-shot
// `opencode run --format json` with exact `--session <id>` resume and publish
// opencode_native_* chunks for the frontend native chat path.
var globalOpenCodeNativeManager *OpenCodeNativeManager

// globalMuseCodeNativeManager drives Meta Muse Code chat: one `muse exec
// --json` child per turn with exact `--session-id <uuid>` resume, publishing
// musecode_native_* chunks. Built on the shared one-shot core.
var globalMuseCodeNativeManager *oneShotNativeManager

/* --------------------------------------------------------------------------
   handleSessionCommand — routes session_* commands to the SessionManager
   -------------------------------------------------------------------------- */

// shouldGateExecuteCommand reports whether the inbound `execute` command
// must be routed through the allow-list / approval-dialog flow. Returns
// false (skip gating) when the operator disabled allow-list enforcement,
// flipped the AllowAllCommands tray override, the allow-list is not yet
// initialised, OR the command already matches a permitted pattern.
// Centralising the boolean keeps handleMessage readable and gives the
// AllowAllCommands bypass a single unit-testable seam.
func shouldGateExecuteCommand(cfg *Config, al *AllowList, cmd string, args []string) bool {
	// AllowAllCommands is read via the synchronised accessor — the
	// tray-menu goroutine in main.go writes the toggle while Receive
	// callbacks land here on Pub/Sub goroutines, so a direct field
	// access would be a data race (go test -race).
	if !cfg.EnableAllowList || cfg.IsAllowAllCommands() || al == nil {
		return false
	}
	return !al.IsAllowed(cmd, args)
}

// approvalGate is the approval decision for one inbound `execute` command.
type approvalGate struct {
	Needed        bool       // show the native approval dialog
	DeviceCommand bool       // a setup checklist device command (env_setup_commands.go)
	DialogCommand string     // what the dialog shows
	DialogArgs    []string   //
	PolicyCommand commandMsg // what applyTimeoutPolicy judges (effective risk)
}

// executeApprovalGate decides whether an execute command needs the native
// approval dialog. Ordinary commands: when the allow list does not permit them
// or their signed riskLevel forces native approval. The setup checklist's device
// commands are not raw command lines, so the allow list does not apply; they are
// gated by their EFFECTIVE risk alone (a sign-in is always external_write), and
// a sign-in's dialog shows the argv it will run.
func executeApprovalGate(cfg *Config, al *AllowList, cmd commandMsg) approvalGate {
	g := approvalGate{DialogCommand: cmd.Command, DialogArgs: cmd.Args, PolicyCommand: cmd}
	if isWorktreeDeviceCommand(cmd.Command) {
		// Intercepted before exec. The worktree built-ins are sent by the
		// hourly Computer Maintenance sweep
		// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §9.2) - unattended,
		// on a tick - so a native dialog would simply block them forever.
		// Their safety boundary is the signed dispatch, the path policy, the
		// device-side proofs and the link-safe delete walk, not a prompt (see
		// worktree_commands.go).
		//
		// So the exemption holds ONLY in signed mode, where that boundary
		// actually exists. Unsigned, the dialog goes back on, and the handler
		// refuses outright as well (runInterceptedDeviceCommand) - the same
		// signed-mode-only reasoning the OpenCode synthesised-shape approval
		// below already applies.
		g.DeviceCommand = true
		g.Needed = cfg == nil || cfg.CommandSecret == ""
		if !g.Needed {
			g.DialogArgs = nil
		}
		return g
	}
	if isEnvSetupDeviceCommand(cmd.Command) {
		g.DeviceCommand = true
		g.Needed = envSetupCommandNeedsApproval(cmd)
		g.DialogCommand, g.DialogArgs = envSetupApprovalDisplay(cmd)
		g.PolicyCommand.RiskLevel = effectiveEnvSetupRisk(cmd)
		return g
	}
	g.Needed = shouldGateExecuteCommand(cfg, al, cmd.Command, cmd.Args) || requiresNativeApprovalForStep(cmd)
	return g
}

// commandApprovalDialogFn is an indirection over ShowCommandApprovalDialog so
// the approval-dialog branches (which otherwise shell out to native OS UI and
// can't run headless) are stubbable in tests. Production keeps the real dialog.
var commandApprovalDialogFn = ShowCommandApprovalDialog

// requiresNativeApprovalForStep forces the on-device native approval dialog for
// a high-risk Environment Setup step regardless of the allow-list or the
// AllowAllCommands override. Destructive steps (disk cleanup, permanent
// deletion, broad package updates) AND external/credential writes (CLI-agent /
// gh / git sign-in and config) require BOTH the chat-side scoped confirmation
// (enforced server-side by terminal-service's approval gate) AND this native
// approval, per the feature's safety model. Mirrors requiresNativeApproval() in
// shared-constants. The riskLevel is HMAC-signed (see signaturePayload) so it
// cannot be stripped to skip the gate.
func requiresNativeApprovalForStep(cmd commandMsg) bool {
	return cmd.RiskLevel == "destructive" || cmd.RiskLevel == "external_write"
}

// applyTimeoutPolicy resolves a native-approval dialog result under the
// operator's allow-on-timeout setting. A timeout (or explicit deny) is upgraded
// to a one-time approval ONLY when allow-on-timeout is configured AND the step
// is not a destructive Environment Setup step. Destructive cleanup/delete steps
// must never auto-approve on an unattended dialog, so for them a deny stays a
// deny regardless of the allow-on-timeout convenience — matching the feature's
// safety model (destructive requires an explicit local confirmation).
func applyTimeoutPolicy(result ApprovalResult, cfg *Config, cmd commandMsg) ApprovalResult {
	if result == ApprovalDeny &&
		cfg.ApprovalTimeoutAction == "allow" &&
		!requiresNativeApprovalForStep(cmd) {
		return ApprovalOnce
	}
	return result
}

// gateSessionEntryCommand applies the allowlist + user-approval dialog flow
// to the long-running entry-point commands (session_start and
// codex_appserver_start). For all other interactive commands it is a no-op
// pass-through — those target an already-allowed session and don't need to
// re-prompt.
//
// Returns true if processing should continue (handleSessionCommand should
// dispatch), false if a rejection has already been published and the inbound
// pub/sub message has been acked. Centralising this here removes the
// 40-line duplicate block that used to live inline for each entry kind.
func gateSessionEntryCommand(ctx context.Context, topic *pubsub.Publisher, m *pubsub.Message, cmd commandMsg, cfg *Config) bool {
	// A high-risk Environment Setup step (signed destructive/external_write —
	// e.g. an interactive CLI-agent / gh / git sign-in launched as
	// session_start) ALWAYS shows the native approval dialog, exactly like the
	// execute path's requiresNativeApprovalForStep gate. It therefore bypasses
	// the AllowAllCommands / disabled-allowlist / already-allowlisted
	// short-circuits below, so an interactive auth/setup flow can't skip local
	// approval. The riskLevel is HMAC-signed so it can't be stripped.
	forceNative := requiresNativeApprovalForStep(cmd)

	// AllowAllCommands short-circuits before any allow-list / dialog work
	// so session entry points behave the same as the execute path when
	// the operator has flipped the tray bypass. Read via the synchronised
	// accessor — see shouldGateExecuteCommand for the rationale.
	if !forceNative {
		if cfg.IsAllowAllCommands() {
			return true
		}
		if !cfg.EnableAllowList || defaultAllowList == nil {
			return true
		}
	}

	var allowCommand string
	var allowArgs []string
	// dialogArgs is what we show the user in the approval dialog. It
	// usually equals allowArgs, but for grok_acp_start with API-key
	// fallback enabled we pass the redacted form so an `--api-key xai-…`
	// value the orchestrator passed through doesn't leak into the
	// dialog text (the platform dialogs concatenate argv for display).
	var dialogArgs []string
	var denyOutput string
	// persistOnAlways controls whether an "Always" click persists an allow-list
	// pattern for this entry. Defaults to true; the grok_acp_start path forces
	// it false (see that case) so "Always" degrades to a one-time approval
	// there — persisting `grok *` would reopen the raw-execute bypass the grok
	// short-circuit exists to prevent.
	persistOnAlways := true

	switch cmd.Type {
	case "session_start":
		allowCommand = cmd.Command
		allowArgs = cmd.Args
		// OpenCode: gate against the SYNTHESISED argv the session path will
		// actually exec, exactly as codex_appserver_start / claude_native_start
		// do for their entry kinds. buildOpenCodeInteractiveArgs forces
		// `run --format json` and strips any token that would re-enter the
		// interactive TUI, so an orchestration start arriving as
		// `opencode --model <m> "<prompt>"` becomes
		// `run --format json --model <m>` — which is what the narrow
		// `opencode run --format json *` allowlist entry matches, and what the
		// dialog must display. Gating the RAW args instead would leave the
		// entry unmatched and hang a headless run at the approval dialog.
		//
		// The prompt is deliberately absent: it now travels on the child's
		// stdin, so the dialog no longer renders prompt text (which could carry
		// a credential, a private path, or a maintenance smoke's marker nonce).
		//
		// The effort is shown as the platform asked for it (`--variant`). On
		// OpenCode 2 the session path re-spells it inside `--model` after
		// approval (opencode_variant.go), from OpenCode's live model list. That
		// list is not read here, because reading it can start OpenCode's
		// background service before the person has approved anything.
		if isOpenCodeCommand(cmd.Command) {
			// The promoted maintenance-smoke control token is stripped FIRST so
			// it is never displayed in the dialog nor matched against a pattern.
			cleaned, promoted := extractOpenCodeMaintenanceSmokeControl(cmd.Args)
			if promoted || openCodeMaintenanceSmokeRequest(cleaned) {
				// A maintenance smoke's child argv comes from the LADDER, not
				// from its wire tokens (`--pure` is consumed by validation), so
				// gate and display exactly what StartSession will exec.
				allowArgs = buildOpenCodeRunArgs(openCodeRunShapeNoSession, "")
			} else {
				allowArgs, _ = buildOpenCodeInteractiveArgs(cleaned)
			}
			// Approve the synthesised shape inside session_start ONLY in signed
			// mode (cfg.CommandSecret != ""). In unsigned mode, an unauthenticated
			// sender must still go through the approval dialog.
			if cfg.CommandSecret != "" && !forceNative && isOpenCodeSynthesizedRun(allowArgs) {
				return true
			}
			// "Always" must NOT persist for OpenCode — same reasoning as
			// grok_acp_start below. GeneratePatternFromCommand ignores args and
			// returns `<cmd> *`, so a single "Always" click on any dialog-gated
			// opencode invocation (a diagnostic like `opencode models`, an
			// `opencode serve`, or a signed high-risk setup step) would persist
			// a blanket `opencode *` — permanently pre-approving the bare
			// interactive TUI and every raw invocation. Treat "Always" as one-time.
			persistOnAlways = false
		}
		// Muse Code: identical reasoning — gate the synthesised `exec --json
		// --disable-approval …` argv, approve it in signed mode, never persist
		// "Always" (it would write a blanket `muse *`).
		if isMuseCodeCommand(cmd.Command) {
			allowArgs = buildMuseCodeInteractiveArgs(cmd.Args)
			if cfg.CommandSecret != "" && !forceNative && isMuseCodeSynthesizedRun(allowArgs) {
				return true
			}
			persistOnAlways = false
		}
		dialogArgs = allowArgs
		// A read-only start never execs the caller's argv but the fixed
		// read-only shape (readonly_session.go): SHOW that. The allowlist still
		// matches the caller's request — the read-only shape only ever narrows
		// it, so a request already allowed stays allowed without a dialog.
		//
		// "Always" never persists for a read-only start: the person approved
		// the visibly read-only invocation, but GeneratePatternFromCommand
		// stores a blanket `<cmd> *`, which would pre-approve every later
		// WRITABLE run of the same CLI. One-time, like the synthesised entry
		// points above.
		if cmd.ReadOnly {
			if roArgs, _, _, err := buildReadOnlySessionArgs(cmd.Command, cmd.Args); err == nil {
				dialogArgs = roArgs
			}
			persistOnAlways = false
		}
		denyOutput = "Command denied by user: not in allow list"
	case "codex_appserver_start":
		// Gate against the synthesised `codex app-server …` argv the manager
		// will actually exec so the default `codex *` allowlist entry covers
		// app-server access without operators having to maintain a parallel
		// allowlist for the new entry kind.
		allowCommand = "codex"
		allowArgs = buildCodexAppServerLaunchArgs(
			codexAppServerPermissionArgs(cfg, cmd.Args, cmd.PermissionMode),
			codexSessionToolArgs(signedCodexSessionTools(cfg, cmd), cmd.ReadOnly),
		)
		dialogArgs = allowArgs
		denyOutput = "codex app-server denied by user: not in allow list"
	case "claude_native_start":
		// Gate against the synthesised `claude …stream-json…` argv the manager
		// will actually exec so the default `claude *` allowlist entry covers
		// native-chat access without a parallel allowlist for the new entry
		// kind. buildClaudeInteractiveArgs also strips -p/--print, matching the
		// launch shape (its extracted prompt is delivered on stdin, not argv).
		allowCommand = "claude"
		// The argv the manager will exec, the signed permission level applied
		// (permission_modes.go). A level the launch cannot honour is refused by
		// the manager before any spawn, so there is nothing to approve here.
		var permErr error
		allowArgs, _, permErr = claudePermissionArgsFor(cfg, cmd.Args, cmd.PermissionMode)
		if permErr != nil {
			return true
		}
		dialogArgs = allowArgs
		denyOutput = "claude native session denied by user: not in allow list"
	case "antigravity_native_start":
		// Gate against `agy` so the default `agy *` / `antigravity *` allowlist
		// entry covers native-chat access. The actual per-turn argv is built
		// later in Send; Start only registers the logical session. Gate/display
		// the SAME argv shape runOneShot will execute — including the leading
		// --dangerously-skip-permissions — so a narrowed allowlist (e.g.
		// `agy --print *`) cannot approve a command that then silently runs with
		// auto-approved tool permissions the operator never saw. The START's
		// model and effort are part of that shape: every turn carries them.
		allowCommand = "agy"
		allowArgs = buildAntigravityNativeGateArgs(antigravityNativeLaunchArgs(cmd.Args))
		dialogArgs = allowArgs
		denyOutput = "antigravity native session denied by user: not in allow list"
	case "opencode_native_start":
		if cfg.CommandSecret != "" && !forceNative {
			return true
		}
		// The effort is shown as the platform asked for it; see session_start
		// above for why OpenCode 2's spelling is not computed before approval.
		allowCommand = "opencode"
		allowArgs = buildOpenCodeNativeTurnArgs("", openCodeNativeLaunchArgs(cmd.Args))
		dialogArgs = allowArgs
		denyOutput = "opencode native session denied by user: not in allow list"
	case "musecode_native_start":
		// Same policy as opencode_native_start: signed mode approves the
		// synthesised argv (the manager owns execution); unsigned mode shows the
		// dialog. "Always" never persists: GeneratePatternFromCommand would
		// write a blanket `muse *`, pre-approving the bare TUI and every raw
		// `muse` execute (allowlist.go deliberately has no muse entry).
		if cfg.CommandSecret != "" && !forceNative {
			return true
		}
		allowCommand = "muse"
		allowArgs = buildMuseCodeNativeGateArgs(museCodeNativeLaunchArgs(cmd.Args))
		dialogArgs = allowArgs
		denyOutput = "muse code native session denied by user: not in allow list"
		persistOnAlways = false
	case "grok_acp_start":
		// Unlike codex_appserver_start, grok_acp_start is NOT gated through
		// the shared execute allowlist or approval dialog WHEN signing is
		// enforced. Two reasons:
		//
		//   1. The default allowlist intentionally omits bare `grok` so a
		//      signed raw `execute` of `grok …` cannot bypass the ACP
		//      manager's EnableGrokAPIKeyFallback / EnableGrokAlwaysApprove
		//      / env-sanitisation gates. Adding a `grok agent stdio *`
		//      entry to satisfy grok_acp_start would re-open exactly that
		//      bypass for any execute carrying those same args.
		//
		//   2. ACP approvals are routed inside the manager + orchestrator
		//      (permission/request → orchestrator → per-workspace prompt),
		//      so the session-entry dialog is redundant. The manager still
		//      enforces argv/env sanitisation regardless of the gate.
		//
		// On "Always" the persisted pattern would also be `grok *` — i.e.
		// it would permanently neuter (1). Short-circuiting here avoids
		// both the global match and the Always-persist path.
		//
		// BUT when signature verification is disabled (cfg.CommandSecret
		// empty — the pre/unregistered mode the upstream check at line ~940
		// permits), nothing has authenticated the inbound command, so a
		// stray pubsub message could otherwise launch a Grok session
		// without ANY local gate. Fall back to the same allowlist +
		// approval-dialog path session_start uses in that mode so the
		// human operator still gets a prompt before spawn. The synthesised
		// `grok …` argv mirrors what the manager will actually exec,
		// keeping the dialog's display text and the persisted Always
		// pattern truthful.
		//
		// forceNative overrides this short-circuit: a signed high-risk step
		// (external_write sign-in/config) must still get the native dialog even
		// in signed mode — the manager's argv/env sanitisation still applies.
		if cfg.CommandSecret != "" && !forceNative {
			return true
		}
		allowCommand = "grok"
		var buildErr error
		alwaysApprove := cfg.EnableGrokAlwaysApprove
		if level := acpStartPermissionMode(cfg, grokACPProfile, cmd.PermissionMode); level != "" {
			alwaysApprove = level == permissionModeFullAuto
		}
		allowArgs, buildErr = buildGrokACPArgs(cmd.Args, alwaysApprove)
		if buildErr != nil {
			// The manager will publish the authoritative start refusal before
			// spawn. Do not render the rejected raw argv in an approval dialog:
			// it may contain prompt/config-file operands and no executable action
			// remains for the user to approve.
			return true
		}
		dialogArgs = redactGrokACPArgsForLog(allowArgs)
		denyOutput = "grok ACP session denied by user: not in allow list"
		// NEVER persist an allow-list entry for a Grok ACP session. Both paths
		// that reach here (unsigned mode, or a signed forced-native high-risk
		// step) set allowCommand="grok", so an "Always" click would persist
		// `grok *` (GeneratePatternFromCommand) — permanently allow-listing a
		// bare `grok` and reopening the raw `execute grok …` bypass this
		// short-circuit exists to close (a later raw execute would skip the ACP
		// manager's API-key/env-sanitisation gates). Treat "Always" as one-time.
		persistOnAlways = false
	case openCodeACPProfile.commandTypes.Start, antigravityACPProfile.commandTypes.Start,
		museCodeMSPProfile.commandTypes.Start:
		// The selected drivers (acp_profiles.go, musecode_msp_driver.go): the
		// profile owns the argv (exactly `<cli> acp`, or `muse serve
		// --disable-request-user-input`; START args are refused) and the
		// environment, so a SIGNED start needs no allowlist entry, as
		// grok_acp_start's does not. Unsigned (or a signed high-risk step),
		// the person sees the dialog with the argv that will run. "Always"
		// never persists: it would write a blanket `opencode *` / `agy *` /
		// `muse *`.
		if cfg.CommandSecret != "" && !forceNative {
			return true
		}
		p := acpDriverProfileForCommand(cmd.Type)
		allowCommand = p.cliName
		// The argv that will run, the decided permission level included
		// (agy's full-auto skip flag, permission_modes.go).
		allowArgs, _ = p.buildArgs(nil, ACPStartOptions{PermissionMode: acpStartPermissionMode(cfg, p, cmd.PermissionMode)})
		dialogArgs = allowArgs
		denyOutput = p.noun + " session denied by user: not in allow list"
		persistOnAlways = false
	default:
		// Mid-session interactive commands don't re-prompt — unless the step
		// itself is signed high-risk, in which case fall through to the native
		// dialog using the raw command/args.
		if !forceNative {
			return true
		}
		allowCommand = cmd.Command
		allowArgs = cmd.Args
		dialogArgs = allowArgs
		denyOutput = "Command denied by user: high-risk step requires approval"
	}

	// A non-high-risk step that's already allowlisted needs no dialog; a
	// high-risk step is never allowed to skip it (defaultAllowList may be nil
	// when the allowlist is disabled — guarded by !forceNative above).
	if !forceNative && defaultAllowList.IsAllowed(allowCommand, allowArgs) {
		return true
	}

	timeoutSec := cfg.ApprovalTimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	// Bracket the open dialog as active work so a pending automatic update
	// waits for the user's answer rather than restarting under the dialog.
	trackApprovalStart()
	result := commandApprovalDialogFn(allowCommand, dialogArgs, timeoutSec)
	trackApprovalEnd()
	// Deny/timeout honours the allow-on-timeout convenience ONLY for
	// non-high-risk steps — destructive/external_write never auto-approve on an
	// unattended dialog (see applyTimeoutPolicy).
	result = applyTimeoutPolicy(result, cfg, cmd)
	switch result {
	case ApprovalDeny:
		fmt.Printf("%s[aiexpedite] %s denied by user%s\n", colorYellow, cmd.Type, colorReset)
		res := makeRejectionResult(
			cmd,
			cfg.AgentID,
			"denied",
			"ALLOWLIST_DENIED",
			denyOutput,
		)
		if m != nil {
			if err := publishMsg(ctx, topic, res); err != nil {
				m.Nack()
			} else {
				m.Ack()
			}
		} else {
			_ = publishMsg(ctx, topic, res)
		}
		return false
	case ApprovalAlways:
		// defaultAllowList can be nil on the forceNative path when the
		// allowlist is disabled — skip persistence rather than panic. The
		// grok_acp_start path also opts out (persistOnAlways=false) so "Always"
		// never persists `grok *` and reopens the raw-execute bypass.
		if persistOnAlways && defaultAllowList != nil {
			pattern := GeneratePatternFromCommand(allowCommand, allowArgs)
			if err := defaultAllowList.AddPattern(pattern); err != nil {
				fmt.Printf("%s[aiexpedite] Failed to add pattern to allow list: %v%s\n", colorYellow, err, colorReset)
			}
		}
	}
	return true
}

// newSessionPublishFn returns a PublishFunc that marshals each resultMsg and
// publishes it via the supplied Pub/Sub topic. logPrefix is used in error
// logs so the source ([session] vs. [codex-appserver]) stays distinguishable.
//
// Each publish uses a fresh context.Background() (not the sub.Receive
// callback ctx) because the callback ctx is cancelled once the inbound
// message is acked — which happens immediately after session_start returns,
// while stream / session_ended frames are published for minutes afterward.
// A cancelled context would silently drop every subsequent message.
// sessionPublishFnFor is the publish function the generic session path uses: a
// variable so a test can capture its frames (session_started, stream,
// session_ended) without a Pub/Sub topic.
var sessionPublishFnFor = newSessionPublishFn

func newSessionPublishFn(topic *pubsub.Publisher, logPrefix string) PublishFunc {
	return func(res resultMsg) {
		data, err := json.Marshal(res)
		if err != nil {
			fmt.Printf("%s%s Failed to marshal result: %v%s\n", colorRed, logPrefix, err, colorReset)
			return
		}
		pubCtx, pubCancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, pubErr := topic.Publish(pubCtx, &pubsub.Message{Data: data}).Get(pubCtx)
		pubCancel()
		if pubErr != nil {
			fmt.Printf("%s%s Failed to publish result: %v%s\n", colorRed, logPrefix, pubErr, colorReset)
		}
	}
}

// handleSessionCommand handles interactive session commands (session_*,
// codex_appserver_*, grok_acp_*). It publishes results back via the
// provided Pub/Sub topic. cfg is threaded through so per-family handlers
// can apply config-driven policy (e.g. grok's API-key gate, workspace
// containment root) without reaching for a package-level config getter.
//
// A command whose envelope id carries the relay prefix is a relayed voice
// turn: it goes through the durable turn inbox HERE, before any per-kind
// routing, so every native family and the generic PTY path share one
// at-most-once-after-acceptance check (relay_turn_inbox.go).
//
// It returns false only for a relay turn this process must hand back: another
// agent process owns the turn inbox, so the caller Nacks and Pub/Sub
// redelivers to the owner.
func handleSessionCommand(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, cfg *Config) bool {
	// A live follow-up attempt or a reconciliation query: answered from the
	// durable follow-up ledger, never routed to a kind's SEND.
	if cmd.Type == relayFollowUpCommandType || cmd.Type == relayFollowUpQueryCommandType {
		return handleRelayFollowUpCommand(ctx, topic, cmd, cfg)
	}
	if turnID, ok := relayTurnIDFromEnvelope(cmd.ID); ok && cmd.SessionID != "" {
		agentID := cmd.AgentID
		if agentID == "" && cfg != nil {
			agentID = cfg.AgentID
		}
		// A queued follow-up turn (`fu_…`) past its expiry, or addressed to a
		// session fenced off this computer, never starts — unless it was
		// accepted earlier (re-acked as usual) or a delivery of it is still in
		// flight here (handed back until it settles). The expiry is decided
		// under the same lock as the claim, so a delivery that passed the
		// fence and a later duplicate past the deadline can never both act;
		// the session's state is read just before the claim, outside that lock.
		// The expiry and the session's fence are checked again at acceptance
		// (followUpTurnAcceptRefusal): the manager can wait on the session's
		// locks after the claim, past the deadline or past a fencing.
		var refuse, refuseAtAccept func(time.Time) string
		if strings.HasPrefix(turnID, relayFollowUpTurnPrefix) {
			refuse = func(now time.Time) string { return followUpTurnRefusal(cmd, turnID, now) }
			refuseAtAccept = func(now time.Time) string { return followUpTurnAcceptRefusal(cmd, turnID, now) }
		}
		return runFencedRelayTurn(ctx, globalRelayTurnInbox, cmd, turnID, agentID, refuse, refuseAtAccept,
			func(reason string) {
				pubCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if err := publishMsg(pubCtx, topic, refusedFollowUpTurnAck(cmd, turnID, agentID, reason)); err != nil {
					logSession(cmd.SessionID, "%s[follow-up] Failed to publish a refused turn's answer: %v%s\n", colorRed, err, colorReset)
				}
			},
			func(r relayTurnRow) { publishRelayTurnAck(topic, r) },
			func(dctx context.Context) { dispatchSessionCommand(dctx, topic, cmd, cfg) })
	}
	dispatchSessionCommand(ctx, topic, cmd, cfg)
	return true
}

// dispatchSessionCommand is the per-kind router behind handleSessionCommand.
func dispatchSessionCommand(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, cfg *Config) {
	// Defense in depth: the receive loop already refused these
	// (refuseReadOnlyCommand). Re-checked here, ahead of every per-family
	// manager, so no route into this router can run a read-only request
	// writable.
	if reason := readOnlyCommandRefusal(cmd); reason != "" {
		agentID := ""
		if cfg != nil {
			agentID = cfg.AgentID
		}
		if err := publishMsg(ctx, topic, readOnlyRefusalResult(cmd, agentID, reason)); err != nil {
			logSession(cmd.SessionID, "%s[session] Failed to publish read-only refusal: %v%s\n", colorRed, err, colorReset)
		}
		return
	}
	// An effort change in a running session (any kind's `<prefix>_settings`):
	// one answer frame, never a turn and never a restart.
	if isSessionSettingsCommand(cmd.Type) {
		handleSessionSettingsCommand(ctx, topic, cmd, cfg)
		return
	}
	// A one-shot coding agent's START whose signed level asks: refused before
	// its manager (permission_modes.go). Those launches run with approvals
	// off, so they can honour only full auto.
	if refuseOneShotStartForPermission(ctx, topic, cmd, cfg) {
		return
	}
	if isCodexAppServerCommand(cmd.Type) {
		handleCodexAppServerCommand(ctx, topic, cmd, cfg)
		return
	}
	if isClaudeNativeCommand(cmd.Type) {
		handleClaudeNativeCommand(ctx, topic, cmd)
		return
	}
	if isAntigravityNativeCommand(cmd.Type) {
		handleAntigravityNativeCommand(ctx, topic, cmd, cfg)
		return
	}
	if isOpenCodeNativeCommand(cmd.Type) {
		// Typed-nil guard: a nil *OpenCodeNativeManager inside the interface
		// would read as initialized.
		var target oneShotNativeCommandTarget
		if globalOpenCodeNativeManager != nil {
			target = globalOpenCodeNativeManager
		}
		handleOneShotNativeCommand(ctx, topic, cmd, target, openCodeNativeKind)
		return
	}
	if isMuseCodeNativeCommand(cmd.Type) {
		var target oneShotNativeCommandTarget
		if globalMuseCodeNativeManager != nil {
			target = globalMuseCodeNativeManager
		}
		handleOneShotNativeCommand(ctx, topic, cmd, target, museCodeNativeSpec.nativeFrameKind)
		return
	}
	if isACPFamilyCommand(cmd.Type) {
		handleACPCommand(ctx, topic, cmd, cfg)
		return
	}

	if globalSessionManager == nil {
		publishSessionError(ctx, topic, cmd, "session manager not initialized")
		return
	}

	publishFn := sessionPublishFnFor(topic, "[session]")

	switch cmd.Type {
	case "session_start":
		if cmd.SessionID == "" {
			publishSessionError(ctx, topic, cmd, "sessionID is required for session_start")
			return
		}

		logSession(cmd.SessionID, "%s[session] Starting session %s for command: %s%s\n",
			colorCyan, cmd.SessionID, cmd.Command, colorReset)

		// The terminal frame may wait for the answer this handler publishes
		// below, and only this handler publishes one. Declared BEFORE the start,
		// because the session does not exist until StartSession builds it.
		globalSessionManager.ExpectStartAck(cmd.SessionID)

		var err error
		// Set only when the session starts somewhere other than cmd.Cwd.
		var startedIn, startFallbackFrom, startFallbackReason string
		if cmd.ReadOnly {
			// The ENFORCED read-only shape (readonly_session.go): fixed argv,
			// PATH-resolved executable outside cwd. The raw caller args go in —
			// no maintenance-control promotion applies to claude / codex, and
			// the read-only builder keeps only their model / effort flags.
			err = globalSessionManager.StartSessionReadOnly(
				cmd.SessionID,
				cmd.Command,
				cmd.Args,
				cmd.Cwd,
				cmd.WorkspaceID,
				cmd.UID,
				cmd.TimeoutMs,
				publishFn,
			)
		} else {
			// A start folder that no longer exists is refused here with a typed
			// error naming it, or, for a default folder terminal-service marked,
			// replaced by this computer's own working folder
			// (session_start_dir.go). A coding agent is never moved.
			startDir, fallbackFrom, fallbackReason, dirErr := resolveSessionStartDir(cfg, cmd)
			if typed := sessionStartDirErrorFrom(dirErr); typed != nil {
				logSession(cmd.SessionID, "%s[session] Session %s not started: %v%s\n",
					colorYellow, cmd.SessionID, typed, colorReset)
				publishSessionErrorWithCode(ctx, topic, cmd,
					fmt.Sprintf("failed to start session: %v", typed), sessionStartDirMissingErrorCode)
				globalSessionManager.MarkSessionStartAcknowledged(cmd.SessionID)
				return
			}
			if fallbackFrom != "" {
				startFallbackFrom, startFallbackReason = fallbackFrom, fallbackReason
				logSession(cmd.SessionID, "%s[session] Session %s: working folder %s is %s on this computer; starting in %s (this computer's own working folder) instead%s\n",
					colorYellow, cmd.SessionID, fallbackFrom, strings.ReplaceAll(fallbackReason, "_", " "), startDir, colorReset)
			}
			startedIn = startDir
			// cmd.ConversationID is the SIGNED exact-resume seed (empty on an
			// ordinary start) — see cli_conversation_resume.go.
			// cmd.PermissionMode is the SIGNED coding-agent level
			// (permission_modes.go); empty keeps today's argv.
			err = globalSessionManager.StartSessionResumingWithPermission(
				cmd.SessionID,
				cmd.Command,
				sessionStartArgsForCommand(cmd),
				startDir,
				cmd.WorkspaceID,
				cmd.UID,
				cmd.TimeoutMs,
				cmd.Tty,
				cmd.ConversationID,
				cmd.PermissionMode,
				publishFn,
			)
		}
		// EVERY path out of here marks the start acknowledged, and every one of
		// them marks it AFTER its publish has returned. The barrier means "the
		// frame answering this start is out", so marking before a publish would
		// leave exactly the window it exists to close: waitForExit could send
		// session_ended during the start publish's own duration.
		//
		// A failed start is an answer too. Without marking on these paths the
		// terminal frame would wait out its whole budget for an acknowledgement
		// that is never coming.
		if err != nil {
			msg := fmt.Sprintf("failed to start session: %v", err)
			if readOnlySessionErrorFrom(err) != nil {
				publishSessionErrorWithCode(ctx, topic, cmd, msg, readOnlyUnsupportedErrorCode)
				globalSessionManager.MarkSessionStartAcknowledged(cmd.SessionID)
				return
			}
			if typed := grokAuthErrorFrom(err); typed != nil {
				publishSessionErrorWithCode(ctx, topic, cmd, msg, typed.Code)
				globalSessionManager.MarkSessionStartAcknowledged(cmd.SessionID)
				return
			}
			if typed := permissionModeErrorFrom(err); typed != nil {
				publishSessionErrorWithCode(ctx, topic, cmd, msg, typed.Code)
				globalSessionManager.MarkSessionStartAcknowledged(cmd.SessionID)
				return
			}
			publishSessionError(ctx, topic, cmd, msg)
			globalSessionManager.MarkSessionStartAcknowledged(cmd.SessionID)
			return
		}

		// Publish session_started acknowledgment
		started := resultMsg{
			ID:          cmd.ID,
			WorkspaceID: cmd.WorkspaceID,
			UID:         cmd.UID,
			Output:      "Session started",
			Status:      "success",
			Ts:          time.Now().UnixMilli(),
			Version:     Version,
			Type:        "session_started",
			SessionID:   cmd.SessionID,
		}
		if startFallbackFrom != "" {
			started.Cwd = startedIn
			started.CwdFallbackFrom = startFallbackFrom
			started.CwdFallbackReason = startFallbackReason
		}
		publishFn(started)
		// The start frame is OUT. Only now may a terminal frame follow it.
		globalSessionManager.MarkSessionStartAcknowledged(cmd.SessionID)

	case "session_input":
		if cmd.SessionID == "" {
			publishSessionError(ctx, topic, cmd, "sessionID is required for session_input")
			return
		}

		logSession(cmd.SessionID, "%s[session] Sending input to session %s%s\n",
			colorBlue, cmd.SessionID, colorReset)

		// A relay turn is accepted inside SendInputAccepting, under the
		// session lock, right before the input is written.
		if err := globalSessionManager.SendInputAccepting(cmd.SessionID, cmd.Input, relayTurnAcceptor(ctx)); err != nil {
			publishSessionError(ctx, topic, cmd, fmt.Sprintf("failed to send input: %v", err))
			return
		}

	case "session_signal":
		if cmd.SessionID == "" {
			publishSessionError(ctx, topic, cmd, "sessionID is required for session_signal")
			return
		}

		logSession(cmd.SessionID, "%s[session] Sending signal '%s' to session %s%s\n",
			colorYellow, cmd.Signal, cmd.SessionID, colorReset)

		if err := globalSessionManager.SignalSession(cmd.SessionID, cmd.Signal); err != nil {
			publishSessionError(ctx, topic, cmd, fmt.Sprintf("failed to send signal: %v", err))
			return
		}

	case "session_end":
		if cmd.SessionID == "" {
			publishSessionError(ctx, topic, cmd, "sessionID is required for session_end")
			return
		}

		logSession(cmd.SessionID, "%s[session] Ending session %s%s\n",
			colorYellow, cmd.SessionID, colorReset)

		if err := globalSessionManager.EndSession(cmd.SessionID); err != nil {
			publishSessionError(ctx, topic, cmd, fmt.Sprintf("failed to end session: %v", err))
			return
		}

	default:
		publishSessionError(ctx, topic, cmd, fmt.Sprintf("unknown session command type: %s", cmd.Type))
	}
}

// sessionStartArgsForCommand promotes the updater's reserved, signed maintenance
// smoke prompt envelope (Grok's, or OpenCode's) into the private in-process
// control consumed by SessionManager. StartSession validates the exact argv
// contract; promoting a RECOGNIZABLE-but-malformed reserved request makes it
// fail closed there rather than quietly run as an ordinary session.
//
// An argv that already carries the control token is left alone, and an argv that
// is not a reserved envelope passes through untouched — which is how ordinary
// Grok and OpenCode sessions keep working, and why a caller flag such as
// `--model x` can never become a refusal (it is outside OpenCode's reserved
// token vocabulary, so the request is simply not maintenance traffic).
func sessionStartArgsForCommand(cmd commandMsg) []string {
	switch {
	case isGrokCommand(cmd.Command):
		if _, explicit := extractGrokMaintenanceSmokeControl(cmd.Args); explicit {
			return cmd.Args
		}
		if !grokMaintenanceSmokeRequest(cmd.Args) {
			return cmd.Args
		}
		return prependSessionStartControlArg(grokMaintenanceSmokeControlArg, cmd.Args)
	case isOpenCodeCommand(cmd.Command):
		if _, explicit := extractOpenCodeMaintenanceSmokeControl(cmd.Args); explicit {
			return cmd.Args
		}
		if !openCodeMaintenanceSmokeRequest(cmd.Args) {
			return cmd.Args
		}
		return prependSessionStartControlArg(openCodeMaintenanceSmokeControlArg, cmd.Args)
	}
	return cmd.Args
}

// prependSessionStartControlArg returns a COPY of args led by the private
// control token. A copy because commandMsg.Args is still read by the publish
// paths after dispatch.
func prependSessionStartControlArg(control string, args []string) []string {
	out := make([]string, 0, len(args)+1)
	out = append(out, control)
	return append(out, args...)
}

// publishSessionError publishes an error result for a session command.
func publishSessionError(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, errMsg string) {
	publishSessionErrorWithCode(ctx, topic, cmd, errMsg, "")
}

// publishSessionErrorWithCode is the session_start counterpart of
// publishGrokACPError: keep GROK_NOT_AUTHENTICATED on errorCode so consumers
// never have to infer it from free-form Output text.
func publishSessionErrorWithCode(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, errMsg, errorCode string) {
	logSession(cmd.SessionID, "%s[session] Error: %s%s\n", colorRed, errMsg, colorReset)

	res := resultMsg{
		ID:          cmd.ID,
		WorkspaceID: cmd.WorkspaceID,
		UID:         cmd.UID,
		Output:      errMsg,
		Status:      "error",
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		BootID:      agentBootID,
		Type:        "session_error",
		SessionID:   cmd.SessionID,
	}
	if errorCode != "" {
		res.ErrorCode = errorCode
	}
	if err := publishMsg(ctx, topic, res); err != nil {
		logSession(cmd.SessionID, "%s[session] Failed to publish error: %v%s\n", colorRed, err, colorReset)
	}
}

/* --------------------------------------------------------------------------
   Codex app-server (JSON-RPC over stdio) command routing
   -------------------------------------------------------------------------- */

// isCodexAppServerCommand returns true if cmdType is one of the Codex IDE
// app-server command kinds. Centralised so the dispatch in handleSessionCommand
// and any future tray/UI consumers stay in sync.
func isCodexAppServerCommand(cmdType string) bool {
	switch cmdType {
	case "codex_appserver_start", "codex_appserver_send", "codex_appserver_end":
		return true
	}
	return false
}

// handleCodexAppServerCommand dispatches codex_appserver_* commands to the
// CodexAppServerManager. Mirrors handleSessionCommand's shape — a single
// publishFn is shared with the manager so it can stream JSON-RPC frames
// (responses, notifications, server-initiated approval requests) back via
// Pub/Sub for the duration of the session.
func handleCodexAppServerCommand(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, cfg *Config) {
	if globalCodexAppServerManager == nil {
		publishCodexAppServerError(ctx, topic, cmd, "codex app-server manager not initialized")
		return
	}

	publishFn := newSessionPublishFn(topic, "[codex-appserver]")

	switch cmd.Type {
	case "codex_appserver_start":
		if cmd.SessionID == "" {
			publishCodexAppServerError(ctx, topic, cmd, "sessionID is required for codex_appserver_start")
			return
		}

		fmt.Printf("%s[codex-appserver] Starting session %s (workspace=%s)%s\n",
			colorCyan, cmd.SessionID, cmd.WorkspaceID, colorReset)

		// The signed coding-agent level becomes the launch's approval and
		// sandbox defaults (permission_modes.go); empty keeps today's argv.
		// The signed messaging and sent-files flags add the app's own MCP
		// server override, after everything the caller sent
		// (codexSessionToolArgs). They change nothing else of the launch.
		err := globalCodexAppServerManager.StartWithMessaging(
			cmd.SessionID,
			cmd.Cwd,
			codexAppServerPermissionArgs(cfg, cmd.Args, cmd.PermissionMode),
			codexSessionToolArgs(signedCodexSessionTools(cfg, cmd), cmd.ReadOnly),
			cmd.WorkspaceID,
			cmd.UID,
			publishFn,
		)
		if err != nil {
			publishCodexAppServerError(ctx, topic, cmd, fmt.Sprintf("failed to start codex app-server: %v", err))
			return
		}

		// Mirror session_started: a synchronous ack so the orchestrator can
		// proceed to send the JSON-RPC `initialize` request as soon as the
		// pipe is up. The first codex_appserver_message will follow once
		// codex emits its initialize response on stdout.
		publishFn(resultMsg{
			ID:          cmd.ID,
			WorkspaceID: cmd.WorkspaceID,
			UID:         cmd.UID,
			Output:      "Codex app-server started",
			Status:      "success",
			Ts:          time.Now().UnixMilli(),
			Version:     Version,
			Type:        "codex_appserver_started",
			SessionID:   cmd.SessionID,
		})

	case "codex_appserver_send":
		if cmd.SessionID == "" {
			publishCodexAppServerError(ctx, topic, cmd, "sessionID is required for codex_appserver_send")
			return
		}
		if cmd.Input == "" {
			publishCodexAppServerError(ctx, topic, cmd, "input (JSON-RPC frame) is required for codex_appserver_send")
			return
		}

		if err := globalCodexAppServerManager.SendAccepting(cmd.SessionID, cmd.Input, relayTurnAcceptor(ctx)); err != nil {
			publishCodexAppServerError(ctx, topic, cmd, fmt.Sprintf("failed to send to codex app-server: %v", err))
			return
		}

	case "codex_appserver_end":
		if cmd.SessionID == "" {
			publishCodexAppServerError(ctx, topic, cmd, "sessionID is required for codex_appserver_end")
			return
		}

		fmt.Printf("%s[codex-appserver] Ending session %s%s\n",
			colorYellow, cmd.SessionID, colorReset)

		if err := globalCodexAppServerManager.End(cmd.SessionID); err != nil {
			publishCodexAppServerError(ctx, topic, cmd, fmt.Sprintf("failed to end codex app-server session: %v", err))
			return
		}

	default:
		publishCodexAppServerError(ctx, topic, cmd, fmt.Sprintf("unknown codex app-server command type: %s", cmd.Type))
	}
}

// publishCodexAppServerError surfaces a synchronous failure (bad request,
// manager not ready, send failure) back to the orchestrator as a
// `codex_appserver_error` frame so it can fail the in-flight call without
// waiting for a timeout.
func publishCodexAppServerError(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, errMsg string) {
	fmt.Printf("%s[codex-appserver] Error: %s%s\n", colorRed, errMsg, colorReset)

	res := resultMsg{
		ID:          cmd.ID,
		WorkspaceID: cmd.WorkspaceID,
		UID:         cmd.UID,
		Output:      errMsg,
		Status:      "error",
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		BootID:      agentBootID,
		Type:        "codex_appserver_error",
		SessionID:   cmd.SessionID,
	}
	if err := publishMsg(ctx, topic, res); err != nil {
		fmt.Printf("%s[codex-appserver] Failed to publish error: %v%s\n", colorRed, err, colorReset)
	}
}

/* --------------------------------------------------------------------------
   Claude native (stream-json over stdio) command routing
   -------------------------------------------------------------------------- */

// isClaudeNativeCommand returns true if cmdType is one of the Claude native
// command kinds. Same shape as isCodexAppServerCommand / isGrokACPCommand.
func isClaudeNativeCommand(cmdType string) bool {
	switch cmdType {
	case "claude_native_start", "claude_native_send", "claude_native_end", "claude_native_control", claudeNativeInterruptCommandType:
		return true
	}
	return false
}

// handleClaudeNativeCommand dispatches claude_native_* commands to the
// ClaudeNativeManager. Unlike codex/grok (which forward opaque JSON-RPC frames
// the orchestrator constructs), Claude turns are plain user text: `start`
// carries the optional initial prompt in cmd.Input, `send` carries the next
// user turn's text, and the manager wraps both in the NDJSON user envelope.
func handleClaudeNativeCommand(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg) {
	if globalClaudeNativeManager == nil {
		publishClaudeNativeError(ctx, topic, cmd, "claude native manager not initialized")
		return
	}

	publishFn := newSessionPublishFn(topic, "[claude-native]")

	switch cmd.Type {
	case "claude_native_start":
		if cmd.SessionID == "" {
			publishClaudeNativeError(ctx, topic, cmd, "sessionID is required for claude_native_start")
			return
		}

		fmt.Printf("%s[claude-native] Starting session %s (workspace=%s)%s\n",
			colorCyan, cmd.SessionID, cmd.WorkspaceID, colorReset)

		// Fire the started ack from inside Start (after readers are wired but
		// before the initial prompt is written) so the ack is guaranteed to
		// precede any claude_native_message frames — consumers that initialize
		// state on the started frame rely on that ordering.
		onStarted := func() {
			publishFn(resultMsg{
				ID:          cmd.ID,
				WorkspaceID: cmd.WorkspaceID,
				UID:         cmd.UID,
				Output:      "Claude native started",
				Status:      "success",
				Ts:          time.Now().UnixMilli(),
				Version:     Version,
				Type:        "claude_native_started",
				SessionID:   cmd.SessionID,
			})
		}

		err := globalClaudeNativeManager.StartForAgentWithApproval(
			cmd.AgentID, // names this agent on the outside-writer frame when the config has no id
			cmd.SessionID,
			cmd.Cwd,
			cmd.Args,
			cmd.Input, // optional initial user prompt (plain text)
			cmd.WorkspaceID,
			cmd.UID,
			// Signed: the session's default approval disposition, and the
			// initial prompt's instruction (claude_native_approval.go).
			// permissionMode: the signed coding-agent level (permission_modes.go).
			claudeStartApproval{Default: cmd.ApprovalDefault, InstructionID: cmd.InstructionID, PermissionMode: cmd.PermissionMode},
			publishFn,
			onStarted,
		)
		if err != nil {
			code := ""
			if typed := permissionModeErrorFrom(err); typed != nil {
				code = typed.Code
			}
			publishClaudeNativeErrorWithCode(ctx, topic, cmd, fmt.Sprintf("failed to start claude native: %v", err), code)
			return
		}

	case "claude_native_send":
		if cmd.SessionID == "" {
			publishClaudeNativeError(ctx, topic, cmd, "sessionID is required for claude_native_send")
			return
		}
		if cmd.Input == "" {
			publishClaudeNativeError(ctx, topic, cmd, "input (user turn text) is required for claude_native_send")
			return
		}

		// A relay turn runs under the disposition its inbox row recorded at
		// its first claim, so a redelivered copy can never change it.
		if err := globalClaudeNativeManager.SendTurn(cmd.SessionID, cmd.Input, relayTurnAcceptor(ctx), claudeSendApproval(ctx, cmd)); err != nil {
			publishClaudeNativeError(ctx, topic, cmd, fmt.Sprintf("failed to send to claude native: %v", err))
			return
		}

	case "claude_native_control":
		// A human's answer to a tool-use approval (control_response). Never a
		// user turn: SendControl refuses anything but a control_response.
		if cmd.SessionID == "" || cmd.Input == "" {
			publishClaudeNativeError(ctx, topic, cmd, "sessionID and input are required for claude_native_control")
			return
		}
		if err := globalClaudeNativeManager.SendControl(cmd.SessionID, cmd.Input); err != nil {
			publishClaudeNativeError(ctx, topic, cmd, fmt.Sprintf("failed to answer claude native approval: %v", err))
			return
		}

	case claudeNativeInterruptCommandType:
		if cmd.SessionID == "" || cmd.Input == "" {
			fmt.Printf("%s[claude-native] Ignoring %s: sessionID and input are required%s\n",
				colorYellow, claudeNativeInterruptCommandType, colorReset)
			return
		}
		in, err := parseClaudeInterruptInput(cmd.Input)
		if err != nil {
			fmt.Printf("%s[claude-native] Ignoring %s for %s: %v%s\n",
				colorYellow, claudeNativeInterruptCommandType, cmd.SessionID, err, colorReset)
			return
		}
		if err := globalClaudeNativeManager.Interrupt(cmd.SessionID, in.InterruptID); err != nil {
			fmt.Printf("%s[claude-native] Interrupt failed for %s: %v%s\n",
				colorYellow, cmd.SessionID, err, colorReset)
			return
		}

	case "claude_native_end":
		if cmd.SessionID == "" {
			publishClaudeNativeError(ctx, topic, cmd, "sessionID is required for claude_native_end")
			return
		}

		fmt.Printf("%s[claude-native] Ending session %s%s\n",
			colorYellow, cmd.SessionID, colorReset)

		if err := globalClaudeNativeManager.End(cmd.SessionID); err != nil {
			publishClaudeNativeError(ctx, topic, cmd, fmt.Sprintf("failed to end claude native session: %v", err))
			return
		}

	default:
		publishClaudeNativeError(ctx, topic, cmd, fmt.Sprintf("unknown claude native command type: %s", cmd.Type))
	}
}

// publishClaudeNativeError surfaces a synchronous failure back to the
// orchestrator as a `claude_native_error` frame.
func publishClaudeNativeError(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, errMsg string) {
	publishClaudeNativeErrorWithCode(ctx, topic, cmd, errMsg, "")
}

// publishClaudeNativeErrorWithCode is publishClaudeNativeError with a typed
// errorCode (CODING_AGENT_PERMISSION_NO_APPROVAL_CHANNEL), so consumers never
// infer it from the text.
func publishClaudeNativeErrorWithCode(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, errMsg, errorCode string) {
	fmt.Printf("%s[claude-native] Error: %s%s\n", colorRed, errMsg, colorReset)

	res := resultMsg{
		ID:          cmd.ID,
		WorkspaceID: cmd.WorkspaceID,
		UID:         cmd.UID,
		Output:      errMsg,
		Status:      "error",
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		BootID:      agentBootID,
		Type:        "claude_native_error",
		SessionID:   cmd.SessionID,
		ErrorCode:   errorCode,
	}
	if err := publishMsg(ctx, topic, res); err != nil {
		fmt.Printf("%s[claude-native] Failed to publish error: %v%s\n", colorRed, err, colorReset)
	}
}

/* --------------------------------------------------------------------------
   Antigravity native (stream-json + --conversation resume) routing
   -------------------------------------------------------------------------- */

// antigravityNativePublisher builds the publisher handleAntigravityNativeCommand
// streams a session's frames through. A var so a test can drive the handler
// without a Pub/Sub topic — the seam publishMsg is for one-off results.
var antigravityNativePublisher = newSessionPublishFn

// handleAntigravityNativeCommand dispatches antigravity_native_* commands to
// the AntigravityNativeManager. Start registers a logical session (no process);
// Send runs one-shot agy stream-json with exact --conversation resume; End cancels
// any in-flight turn and drops the logical session.
func handleAntigravityNativeCommand(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, cfg *Config) {
	if globalAntigravityNativeManager == nil {
		publishAntigravityNativeError(ctx, topic, cmd, "antigravity native manager not initialized")
		// Start commands leave a cloud-side `starting` session + reservation;
		// emit ended so the orchestrator can tear them down.
		if cmd.Type == "antigravity_native_start" && cmd.SessionID != "" {
			publishFn := antigravityNativePublisher(topic, "[antigravity-native]")
			publishTerminalResult(publishFn, resultMsg{
				ID:          cmd.ID,
				WorkspaceID: cmd.WorkspaceID,
				UID:         cmd.UID,
				Output:      "antigravity native manager not initialized",
				Status:      "error",
				Ts:          time.Now().UnixMilli(),
				Version:     Version,
				Type:        "antigravity_native_ended",
				SessionID:   cmd.SessionID,
				ExitCode:    -1,
			})
		}
		return
	}

	publishFn := antigravityNativePublisher(topic, "[antigravity-native]")

	switch cmd.Type {
	case "antigravity_native_start":
		if cmd.SessionID == "" {
			publishAntigravityNativeError(ctx, topic, cmd, "sessionID is required for antigravity_native_start")
			return
		}

		fmt.Printf("%s[antigravity-native] Starting session %s (workspace=%s)%s\n",
			colorCyan, cmd.SessionID, cmd.WorkspaceID, colorReset)

		onStarted := func() {
			publishFn(resultMsg{
				ID:          cmd.ID,
				WorkspaceID: cmd.WorkspaceID,
				UID:         cmd.UID,
				Output:      "Antigravity native started",
				Status:      "success",
				Ts:          time.Now().UnixMilli(),
				Version:     Version,
				Type:        "antigravity_native_started",
				SessionID:   cmd.SessionID,
			})
		}

		// cmd.Args are signed (signaturePayload.Args); the manager keeps only
		// their model and effort and applies them to every turn.
		err := globalAntigravityNativeManager.StartWithArgs(
			cmd.SessionID,
			cmd.Cwd,
			cmd.WorkspaceID,
			cmd.UID,
			cmd.ConversationID,
			cmd.Args,
			publishFn,
			onStarted,
		)
		if err == nil {
			// A start that continues an existing conversation in place is
			// watched for another writer of it (cli_session_outside_writer.go).
			watchOneShotResumedSession(cliSessionEngineAntigravity, cmd, globalAntigravityNativeManager, publishFn)
		}
		if err != nil {
			// Only emit antigravity_native_ended when no local session exists.
			// A residual "already exists" path (or any Start error after a live
			// session is registered) must not release the cloud reservation
			// while the manager can still accept Sends — that desync breaks
			// later turns after Pub/Sub redelivery / terminal-service retries.
			// (Start itself treats redelivery as an idempotent started ack.)
			publishAntigravityNativeError(ctx, topic, cmd, fmt.Sprintf("failed to start antigravity native: %v", err))
			if globalAntigravityNativeManager.Get(cmd.SessionID) == nil {
				publishFn(resultMsg{
					ID:          cmd.ID,
					WorkspaceID: cmd.WorkspaceID,
					UID:         cmd.UID,
					Output:      redactAgentSecrets(fmt.Sprintf("start failed: %v", err)),
					Status:      "error",
					Ts:          time.Now().UnixMilli(),
					Version:     Version,
					Type:        "antigravity_native_ended",
					SessionID:   cmd.SessionID,
					ExitCode:    -1,
				})
			}
			return
		}

	case "antigravity_native_send":
		if cmd.SessionID == "" {
			publishAntigravityNativeError(ctx, topic, cmd, "sessionID is required for antigravity_native_send")
			return
		}
		if strings.TrimSpace(cmd.Input) == "" {
			// Reject whitespace-only sends here too: Send() trims and returns
			// "input is empty" before it holds a session, and the error filter
			// below only re-publishes not-found/ended — so a spaces-only turn
			// would otherwise leave the chat stuck running with no terminal frame.
			publishAntigravityNativeError(ctx, topic, cmd, "input (user turn text) is required for antigravity_native_send")
			return
		}

		// Send is synchronous for the duration of the one-shot process so
		// Pub/Sub ack semantics match "turn accepted" after completion frames
		// are published. Run in-process; turn timeouts are enforced inside Send.
		timeout := time.Duration(0)
		if cmd.TimeoutMs > 0 {
			timeout = time.Duration(cmd.TimeoutMs) * time.Millisecond
		}
		// SendTurn fires the relay acceptance once the session moved
		// idle→running for this turn — Send blocks for the whole turn, so
		// acceptance after it returned would leave a crash mid-turn looking
		// like a turn that never started.
		if err := globalAntigravityNativeManager.SendTurn(cmd.SessionID, cmd.Input, publishFn, timeout, relayTurnAcceptor(ctx)); err != nil {
			// Send publishes antigravity_native_error for ordinary turn failures
			// (timeout, empty response, oversize). Publish here only when Send
			// could not (missing/ended session) so the UI never stays stuck
			// running without a terminal frame. "session ended during turn" is
			// covered by antigravity_native_ended from End — do not double-fire.
			msg := err.Error()
			if strings.Contains(msg, "not found") ||
				strings.Contains(msg, relayAcceptanceNotRecorded) ||
				(strings.Contains(msg, "has ended") && !strings.Contains(msg, "during turn")) {
				publishAntigravityNativeError(ctx, topic, cmd, fmt.Sprintf("failed to send to antigravity native: %v", err))
			}
			return
		}

	case "antigravity_native_end":
		if cmd.SessionID == "" {
			publishAntigravityNativeError(ctx, topic, cmd, "sessionID is required for antigravity_native_end")
			return
		}

		fmt.Printf("%s[antigravity-native] Ending session %s%s\n",
			colorYellow, cmd.SessionID, colorReset)

		// Start accounting before End removes the session from its manager, so
		// ActiveWork cannot observe a zero between local teardown and the final
		// cloud-owned terminal frame.
		trackTerminalPublishStart()
		defer trackTerminalPublishEnd()
		if err := globalAntigravityNativeManager.End(cmd.SessionID); err != nil {
			// An UNCONFIRMED end (kill/turn-drain timed out; tombstone
			// retained; process may be alive) must NOT surface as ended —
			// that frame is shutdown evidence and the server releases the
			// device claim on it. Publish an error instead; the server keeps
			// the fence and the next retried end re-probes (end_confirm.go).
			if errors.Is(err, errEndUnconfirmed) {
				publishAntigravityNativeError(ctx, topic, cmd, fmt.Sprintf("end unconfirmed: %v", err))
				return
			}
			// A STALE end (the session was replaced under us and the ID now
			// belongs to a live replacement) publishes NOTHING: every frame we
			// could emit carries cmd.SessionID, so an error frame would be
			// misattributed to the replacement just as an ended frame would.
			// The end itself succeeded — the session we captured is gone.
			if errors.Is(err, errEndStaleSession) {
				fmt.Printf("%s[antigravity-native] Withholding every frame for %s — %v%s\n",
					colorYellow, cmd.SessionID, err, colorReset)
				return
			}
			// Still publish ended so the cloud can release reservations even if
			// the local session was already gone (idempotent teardown).
			publishFn(resultMsg{
				ID:          cmd.ID,
				WorkspaceID: cmd.WorkspaceID,
				UID:         cmd.UID,
				Output:      fmt.Sprintf("end: %v", err),
				Status:      "success",
				Ts:          time.Now().UnixMilli(),
				Version:     Version,
				Type:        "antigravity_native_ended",
				SessionID:   cmd.SessionID,
				ExitCode:    0,
			})
			return
		}
		publishFn(resultMsg{
			ID:          cmd.ID,
			WorkspaceID: cmd.WorkspaceID,
			UID:         cmd.UID,
			Output:      "Antigravity native ended",
			Status:      "success",
			Ts:          time.Now().UnixMilli(),
			Version:     Version,
			Type:        "antigravity_native_ended",
			SessionID:   cmd.SessionID,
			ExitCode:    0,
		})

	default:
		publishAntigravityNativeError(ctx, topic, cmd, fmt.Sprintf("unknown antigravity native command type: %s", cmd.Type))
	}
}

// publishAntigravityNativeError surfaces a synchronous failure back to the
// orchestrator as an `antigravity_native_error` frame.
func publishAntigravityNativeError(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, errMsg string) {
	fmt.Printf("%s[antigravity-native] Error: %s%s\n", colorRed, errMsg, colorReset)

	res := resultMsg{
		ID:          cmd.ID,
		WorkspaceID: cmd.WorkspaceID,
		UID:         cmd.UID,
		Output:      redactAgentSecrets(errMsg),
		Status:      "error",
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		BootID:      agentBootID,
		Type:        "antigravity_native_error",
		SessionID:   cmd.SessionID,
	}
	if err := publishMsg(ctx, topic, res); err != nil {
		fmt.Printf("%s[antigravity-native] Failed to publish error: %v%s\n", colorRed, err, colorReset)
	}
}

/* --------------------------------------------------------------------------
   ACP family (JSON-RPC over stdio) command routing: Grok, OpenCode, Antigravity
   -------------------------------------------------------------------------- */

// isGrokACPCommand returns true if cmdType is one of the Grok ACP command
// kinds. Same shape as isCodexAppServerCommand; both families share the
// JSON-RPC stdio dispatcher pattern.
func isGrokACPCommand(cmdType string) bool {
	switch cmdType {
	case "grok_acp_start", "grok_acp_send", "grok_acp_end":
		return true
	}
	return false
}

// isACPFamilyCommand reports a command of any ACP-family driver: Grok's, or a
// selected driver's (OpenCode, Antigravity; acp_profiles.go).
func isACPFamilyCommand(cmdType string) bool {
	return isGrokACPCommand(cmdType) || acpDriverProfileForCommand(cmdType) != nil
}

// acpFamilyRoute is the profile and manager an ACP-family command goes to. The
// manager is nil before the agent has initialised it.
func acpFamilyRoute(cmdType string) (*acpAgentProfile, *ACPManager) {
	if isGrokACPCommand(cmdType) {
		return grokACPProfile, globalGrokACPManager
	}
	if p := acpDriverProfileForCommand(cmdType); p != nil {
		return p, acpDriverManagerFor(p)
	}
	return nil, nil
}

// handleGrokACPCommand dispatches grok_acp_* commands to the GrokACPManager.
// cfg drives Grok's per-session policy: the API-key fallback gate
// (Config.EnableGrokAPIKeyFallback) and the always-approve gate
// (Config.EnableGrokAlwaysApprove). Session cwd containment is rooted at the
// start cwd itself (see ACPManager.Start), not at Config.WorkingDirectory.
func handleGrokACPCommand(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, cfg *Config) {
	handleACPCommand(ctx, topic, cmd, cfg)
}

// handleACPCommand dispatches an ACP-family command to its agent's manager.
// Mirrors handleCodexAppServerCommand's shape — a single publishFn is shared
// with the manager so it can stream JSON-RPC frames (responses, session/update
// notifications, server-initiated approval requests) back via Pub/Sub for the
// duration of the session.
//
// A signed START needs no allowlist entry (gateSessionEntryCommand): the
// profile owns the argv and the environment, and the selected drivers refuse
// any START args. Only terminal-service publishes their SENDs (the handshake,
// the prompt it wraps a person's text in, and the answers to the CLI's own
// requests); the client-frame fence (acp_fence.go) refuses anything else.
func handleACPCommand(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, cfg *Config) {
	p, m := acpFamilyRoute(cmd.Type)
	if p == nil {
		return
	}
	if m == nil {
		publishACPError(ctx, topic, cmd, p, fmt.Sprintf("%s manager not initialized", p.noun), "")
		return
	}

	publishFn := newSessionPublishFn(topic, p.logTag)

	switch cmd.Type {
	case p.commandTypes.Start:
		if cmd.SessionID == "" {
			publishACPError(ctx, topic, cmd, p, fmt.Sprintf("sessionID is required for %s", cmd.Type), "")
			return
		}

		fmt.Printf("%s%s Starting session %s (workspace=%s)%s\n",
			colorCyan, p.logTag, cmd.SessionID, cmd.WorkspaceID, colorReset)

		opts := ACPStartOptions{TimeoutMs: cmd.TimeoutMs}
		if p == grokACPProfile {
			opts.AllowAPIKeyFallback = cfg != nil && cfg.EnableGrokAPIKeyFallback
			opts.AllowAlwaysApprove = cfg != nil && cfg.EnableGrokAlwaysApprove
		}
		// The signed coding-agent level (permission_modes.go): Grok's
		// --always-approve, OpenCode's rules, the one session mode the fence
		// lets Antigravity / Muse Code switch to. Empty keeps today's launch.
		opts.PermissionMode = acpStartPermissionMode(cfg, p, cmd.PermissionMode)
		if p == grokACPProfile && opts.PermissionMode != "" {
			opts.AllowAlwaysApprove = opts.PermissionMode == permissionModeFullAuto
		}

		err := m.Start(
			cmd.SessionID,
			cmd.Cwd,
			cmd.Args,
			cmd.WorkspaceID,
			cmd.UID,
			opts,
			publishFn,
		)
		if err != nil {
			// Keep the "failed to start <noun>:" prefix so terminal-service's
			// start-refusal settler releases the session/device claim. A typed
			// errorCode (GROK_NOT_AUTHENTICATED, ACP_CLI_TOO_OLD,
			// ACP_CONFIG_OVERLAY_INVALID) is what downstream classifies on.
			publishACPError(ctx, topic, cmd, p, fmt.Sprintf("failed to start %s: %v", p.noun, err), acpTypedErrorCode(err))
			return
		}

		// Synchronous ack so terminal-service can send the ACP `initialize`
		// request as soon as the pipe is up. The first message frame follows
		// once the CLI answers it on stdout. The first-frame watchdog arms
		// itself when that first request reaches the child (acp_family.go
		// armFirstFrameWatchdog), not here: a session whose handshake runs
		// with its first message can sit idle for minutes first.
		publishFn(resultMsg{
			ID:          cmd.ID,
			WorkspaceID: cmd.WorkspaceID,
			UID:         cmd.UID,
			Output:      p.startedOutput,
			Status:      "success",
			Ts:          time.Now().UnixMilli(),
			Version:     Version,
			Type:        p.resultTypes.Started,
			SessionID:   cmd.SessionID,
		})

	case p.commandTypes.Send:
		if cmd.SessionID == "" {
			publishACPError(ctx, topic, cmd, p, fmt.Sprintf("sessionID is required for %s", cmd.Type), "")
			return
		}
		if cmd.Input == "" {
			publishACPError(ctx, topic, cmd, p, fmt.Sprintf("input (JSON-RPC frame) is required for %s", cmd.Type), "")
			return
		}

		if err := m.SendAccepting(cmd.SessionID, cmd.Input, relayTurnAcceptor(ctx)); err != nil {
			publishACPError(ctx, topic, cmd, p, fmt.Sprintf("failed to send to %s: %v", p.noun, err), acpTypedErrorCode(err))
			return
		}

	case p.commandTypes.End:
		if cmd.SessionID == "" {
			publishACPError(ctx, topic, cmd, p, fmt.Sprintf("sessionID is required for %s", cmd.Type), "")
			return
		}

		fmt.Printf("%s%s Ending session %s%s\n",
			colorYellow, p.logTag, cmd.SessionID, colorReset)

		if err := m.End(cmd.SessionID); err != nil {
			publishACPError(ctx, topic, cmd, p, fmt.Sprintf("failed to end %s session: %v", p.noun, err), "")
			return
		}

	default:
		publishACPError(ctx, topic, cmd, p, fmt.Sprintf("unknown %s command type: %s", p.noun, cmd.Type), "")
	}
}

// publishGrokACPError surfaces a synchronous failure (bad request, manager
// not ready, send failure) back to the orchestrator as a `grok_acp_error`
// frame so it can fail the in-flight call without waiting for a timeout.
func publishGrokACPError(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, errMsg string, errorCode string) {
	publishACPError(ctx, topic, cmd, grokACPProfile, errMsg, errorCode)
}

// publishACPError surfaces a synchronous failure of an ACP-family command as
// its agent's `<kind>_acp_error` frame.
func publishACPError(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, p *acpAgentProfile, errMsg string, errorCode string) {
	fmt.Printf("%s%s Error: %s%s\n", colorRed, p.logTag, errMsg, colorReset)

	res := resultMsg{
		ID:          cmd.ID,
		WorkspaceID: cmd.WorkspaceID,
		UID:         cmd.UID,
		Output:      errMsg,
		Status:      "error",
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		BootID:      agentBootID,
		Type:        p.resultTypes.Error,
		SessionID:   cmd.SessionID,
	}
	if errorCode != "" {
		res.ErrorCode = errorCode
	}
	if err := publishMsg(ctx, topic, res); err != nil {
		fmt.Printf("%s%s Failed to publish error: %v%s\n", colorRed, p.logTag, err, colorReset)
	}
}

/* --------------------------------------------------------------------------
   Shared one-shot native routing (OpenCode, and the oneshot_native.go specs)
   -------------------------------------------------------------------------- */

// oneShotNativeCommandTarget is what handleOneShotNativeCommand drives:
// OpenCodeNativeManager and every oneShotNativeManager.
//
// StartWithArgs is handed the START's args: they are part of the command's
// HMAC canonical (signaturePayload.Args, signed for every command type), and
// the manager keeps only their model and effort flags for every turn
// (selectNativeLaunchArgs). That is the device half of the
// `nativeLaunchArgs` capability (capabilitiesInfo.NativeLaunchArgs).
type oneShotNativeCommandTarget interface {
	StartWithArgs(id, cwd, workspaceID, uid, resumeSessionID string, startArgs []string, publishFn PublishFunc, onStarted func()) error
	Send(id, text string, publishFn PublishFunc, turnTimeout time.Duration) error
	End(id string) error
	HasSession(id string) bool
}

// handleOneShotNativeCommand dispatches <prefix>_{start,send,end} for a kind
// whose logical session outlives its per-turn child. Start registers a session
// (no process), Send runs one turn and streams each event as its own chunk,
// End cancels any in-flight turn and drops the session. Lifecycle rules:
// redelivered starts re-ack without releasing the reservation; a start failure
// publishes ended only when no local session exists; whitespace-only sends are
// rejected here (Send's own refusal would publish nothing); and an end
// publishes ended even when the session is already gone, except for an
// unconfirmed or stale end (end_confirm.go). mgr is nil when the manager was
// never initialized.
func handleOneShotNativeCommand(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, mgr oneShotNativeCommandTarget, spec nativeFrameKind) {
	dispatchOneShotNativeCommandAccepting(cmd, mgr, spec, newSessionPublishFn(topic, spec.LogTag), func(errMsg string) {
		publishOneShotNativeError(ctx, topic, cmd, spec, errMsg)
	}, relayTurnAcceptor(ctx))
}

// relayTurnSender is a one-shot target that can report the moment it owns a
// turn (the session went idle→running). Every production manager implements
// it; a target that does not is treated as owning the turn once Send returned
// nil.
type relayTurnSender interface {
	SendTurn(id, text string, publishFn PublishFunc, turnTimeout time.Duration, onAccepted func() error) error
}

// Every one-shot manager must satisfy relayTurnSender; a signature drift
// would silently fall back to accepting after the whole turn finished.
var (
	_ relayTurnSender = (*OpenCodeNativeManager)(nil)
	_ relayTurnSender = (*AntigravityNativeManager)(nil)
	_ relayTurnSender = (*oneShotNativeManager)(nil)
)

// dispatchOneShotNativeCommand is handleOneShotNativeCommand without the
// Pub/Sub binding, so the lifecycle rules are testable with plain callbacks.
func dispatchOneShotNativeCommand(cmd commandMsg, mgr oneShotNativeCommandTarget, spec nativeFrameKind, publishFn PublishFunc, publishErr func(string)) {
	dispatchOneShotNativeCommandAccepting(cmd, mgr, spec, publishFn, publishErr, nil)
}

// dispatchOneShotNativeCommandAccepting is dispatchOneShotNativeCommand with
// the relay acceptance callback (nil for an ordinary command).
func dispatchOneShotNativeCommandAccepting(cmd commandMsg, mgr oneShotNativeCommandTarget, spec nativeFrameKind, publishFn PublishFunc, publishErr func(string), onAccepted func() error) {
	kind := strings.ToLower(spec.DisplayName) + " native"
	ended := func(output, status string, exitCode int) resultMsg {
		return resultMsg{
			ID:          cmd.ID,
			WorkspaceID: cmd.WorkspaceID,
			UID:         cmd.UID,
			Output:      output,
			Status:      status,
			Ts:          time.Now().UnixMilli(),
			Version:     Version,
			Type:        spec.frameType("ended"),
			SessionID:   cmd.SessionID,
			ExitCode:    exitCode,
		}
	}
	startType, sendType, endType := spec.FramePrefix+"_start", spec.FramePrefix+"_send", spec.FramePrefix+"_end"

	if mgr == nil {
		publishErr(kind + " manager not initialized")
		// A start leaves a cloud-side `starting` session + reservation.
		if cmd.Type == startType && cmd.SessionID != "" {
			publishTerminalResult(publishFn, ended(kind+" manager not initialized", "error", -1))
		}
		return
	}

	switch cmd.Type {
	case startType:
		if cmd.SessionID == "" {
			publishErr("sessionID is required for " + startType)
			return
		}
		fmt.Printf("%s%s Starting session %s (workspace=%s)%s\n",
			colorCyan, spec.LogTag, cmd.SessionID, cmd.WorkspaceID, colorReset)
		onStarted := func() {
			publishFn(resultMsg{
				ID:          cmd.ID,
				WorkspaceID: cmd.WorkspaceID,
				UID:         cmd.UID,
				Output:      spec.DisplayName + " native started",
				Status:      "success",
				Ts:          time.Now().UnixMilli(),
				Version:     Version,
				Type:        spec.frameType("started"),
				SessionID:   cmd.SessionID,
			})
		}
		err := mgr.StartWithArgs(cmd.SessionID, cmd.Cwd, cmd.WorkspaceID, cmd.UID, cmd.ConversationID, cmd.Args, publishFn, onStarted)
		if err != nil {
			publishErr(fmt.Sprintf("failed to start %s: %v", kind, err))
			if !mgr.HasSession(cmd.SessionID) {
				publishFn(ended(redactAgentSecrets(fmt.Sprintf("start failed: %v", err)), "error", -1))
			}
		} else if ts, ok := mgr.(oneShotTurnState); ok {
			// A start that continues an existing conversation in place is
			// watched for another writer of it (cli_session_outside_writer.go).
			watchOneShotResumedSession(oneShotEngineFor(spec.FramePrefix), cmd, ts, publishFn)
		}

	case sendType:
		if cmd.SessionID == "" {
			publishErr("sessionID is required for " + sendType)
			return
		}
		if strings.TrimSpace(cmd.Input) == "" {
			publishErr("input (user turn text) is required for " + sendType)
			return
		}
		timeout := time.Duration(0)
		if cmd.TimeoutMs > 0 {
			timeout = time.Duration(cmd.TimeoutMs) * time.Millisecond
		}
		var sendErr error
		if rs, ok := mgr.(relayTurnSender); ok {
			sendErr = rs.SendTurn(cmd.SessionID, cmd.Input, publishFn, timeout, onAccepted)
		} else if sendErr = mgr.Send(cmd.SessionID, cmd.Input, publishFn, timeout); sendErr == nil && onAccepted != nil {
			_ = onAccepted()
		}
		if err := sendErr; err != nil {
			// Send publishes its own error frame for ordinary turn failures;
			// publish here only when it could not.
			msg := err.Error()
			if strings.Contains(msg, "not found") ||
				strings.Contains(msg, "already has a turn in flight") ||
				strings.Contains(msg, relayAcceptanceNotRecorded) ||
				(strings.Contains(msg, "has ended") && !strings.Contains(msg, "during turn")) {
				publishErr(fmt.Sprintf("failed to send to %s: %v", kind, err))
			}
		}

	case endType:
		if cmd.SessionID == "" {
			publishErr("sessionID is required for " + endType)
			return
		}
		fmt.Printf("%s%s Ending session %s%s\n", colorYellow, spec.LogTag, cmd.SessionID, colorReset)
		trackTerminalPublishStart()
		defer trackTerminalPublishEnd()
		if err := mgr.End(cmd.SessionID); err != nil {
			if errors.Is(err, errEndUnconfirmed) {
				publishErr(fmt.Sprintf("end unconfirmed: %v", err))
				return
			}
			if errors.Is(err, errEndStaleSession) {
				fmt.Printf("%s%s Withholding every frame for %s: %v%s\n",
					colorYellow, spec.LogTag, cmd.SessionID, err, colorReset)
				return
			}
			publishFn(ended(fmt.Sprintf("end: %v", err), "success", 0))
			return
		}
		publishFn(ended(spec.DisplayName+" native ended", "success", 0))

	default:
		publishErr(fmt.Sprintf("unknown %s command type: %s", kind, cmd.Type))
	}
}

// publishOneShotNativeError surfaces a synchronous failure as <prefix>_error.
func publishOneShotNativeError(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, spec nativeFrameKind, errMsg string) {
	fmt.Printf("%s%s Error: %s%s\n", colorRed, spec.LogTag, errMsg, colorReset)
	res := resultMsg{
		ID:          cmd.ID,
		WorkspaceID: cmd.WorkspaceID,
		UID:         cmd.UID,
		Output:      redactAgentSecrets(errMsg),
		Status:      "error",
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		BootID:      agentBootID,
		Type:        spec.frameType("error"),
		SessionID:   cmd.SessionID,
	}
	if err := publishMsg(ctx, topic, res); err != nil {
		fmt.Printf("%s%s Failed to publish error: %v%s\n", colorRed, spec.LogTag, err, colorReset)
	}
}

// notifyProcessStart hands a started transport's PID to its onStart hook.
func notifyProcessStart(onStart func(pid int), c *exec.Cmd) {
	if onStart != nil && c != nil && c.Process != nil {
		onStart(c.Process.Pid)
	}
}
