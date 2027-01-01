// File: systemInfo.go
// -----------------------------------------------------------------------------
// Gathers machine-level metadata (CPU / RAM / disk / runtimes / shell /
// detected CLI agents / OS architecture) at startup and on a 6-hour cadence,
// caches it in memory, and exposes it to auth.go for inclusion in every
// /auth/token request.
//
// Phase 2 of the platform/systemInfo consolidation. Before this file existed,
// machine-level info was gathered by the LLM-driven `terminalRepoDiscovery`
// agent on user-initiated discovery — which produced wildly inconsistent
// results across devices (one agent had full CPU/RAM/runtimes, another had
// only `shell.defaultShell`). The Settings → Terminal UI's missing-RAM
// symptom traces directly to that variance.
//
// This implementation is deterministic: gopsutil reads CPU / RAM / disk via
// the OS's native APIs (no shell-out), and `exec.LookPath` + `<cmd>
// --version` probes find runtimes/tools that the user has installed. The
// result is cached server-side on `terminalAgents/{id}` (top-level), where
// terminal-service / mergeMachineInfo can read it without depending on a
// per-workspace LLM probe.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/mem"
)

// Per-probe timeout. Most version probes return in <100ms but occasionally
// a runtime spawns a JIT or hits a slow filesystem; cap to keep startup
// snappy and the periodic refresh predictable.
const machineInfoProbeTimeout = 3 * time.Second

// Refresh cadence for the cached machine info. Hardware doesn't change
// without a reboot, runtimes rarely change, so a 6h refresh is plenty.
// First gather runs immediately at startup so the very first /auth/token
// can usually carry full data after a few seconds.
const machineInfoRefreshInterval = 6 * time.Hour

/* --------------------------------------------------------------------------
   Wire types — must match terminal-service `terminalAgents/{id}` schema
   -------------------------------------------------------------------------- */

type cpuInfo struct {
	Name    string `json:"name,omitempty"`
	Cores   int    `json:"cores,omitempty"`
	Threads int    `json:"threads,omitempty"`
	Speed   string `json:"speed,omitempty"`
}

type memoryInfo struct {
	TotalGB     float64 `json:"totalGB,omitempty"`
	AvailableGB float64 `json:"availableGB,omitempty"`
}

// diskEntry is one mounted volume as reported to the server.
//
// Drive is gopsutil's PartitionStat.Device: a drive letter on Windows ("C:"),
// but a device node on macOS / Linux ("/dev/disk3s1s1", "/dev/nvme0n1p2") or a
// filesystem name ("devfs"). It is NOT where the volume is mounted, so a
// server cannot tell which volume holds a path from Drive alone. Mount is
// PartitionStat.Mountpoint ("/", "/System/Volumes/Data", "C:"): the field a
// path -> volume match must use. It is omitempty only so an empty Mountpoint
// is not sent; gopsutil fills it on every platform.
//
// FreeGB (and SizeGB) MUST stay omitempty. A volume whose free space rounds to
// 0.0 GB sends no freeGB at all, and servers already depend on that shape: the
// terminal-service clone gate falls back to the smallest volume WITH a numeric
// freeGB, so emitting freeGB: 0 for the 0.1 GB disk images every Mac mounts
// would make that fallback read 0 MB free on every Mac. The shared resolver
// (shared-constants diskVolume.js) reads "sizeGB but no freeGB" as a full
// volume instead.
type diskEntry struct {
	Drive  string  `json:"drive,omitempty"`
	Mount  string  `json:"mount,omitempty"`
	SizeGB float64 `json:"sizeGB,omitempty"`
	FreeGB float64 `json:"freeGB,omitempty"`
}

type shellInfo struct {
	PowerShellVersion string `json:"powershellVersion,omitempty"`
	PwshVersion       string `json:"pwshVersion,omitempty"`
	BashVersion       string `json:"bashVersion,omitempty"`
	ZshVersion        string `json:"zshVersion,omitempty"`
	DefaultShell      string `json:"defaultShell,omitempty"`
}

type detectedCLIAgent struct {
	Detected bool   `json:"detected"`
	Version  string `json:"version,omitempty"`
	Path     string `json:"path,omitempty"`
	Name     string `json:"name,omitempty"`
}

// capabilitiesInfo is `terminalAgents/{agentId}.capabilities`. It carries two
// different kinds of fact and they must not share a fate:
//
//   - concurrency HINTS derived from the CPU and memory probes — best-effort,
//     absent when a probe fails;
//   - PROTOCOL flags — what this build of the agent can speak. These are true
//     by construction (the code is compiled in) and must be reported whether
//     or not any hardware probe succeeded.
//
// Until the voice relay this struct was only allocated when BOTH probes
// succeeded, and auth.go forwards it only when non-nil. A machine where
// gopsutil could not read the CPU (a locked-down VM, WMI broken on Windows)
// would then report no relay capabilities at all, and terminal-service would
// refuse every relay to it with DEVICE_UPDATE_REQUIRED — telling the user to
// update an agent that is already current. gatherMachineInfo therefore
// allocates it (newMachineCapabilities) unconditionally before the probes run,
// and applyConcurrencyHints merges the hints in only when they land.
type capabilitiesInfo struct {
	RecommendedConcurrentTests  int `json:"recommendedConcurrentTests,omitempty"`
	RecommendedConcurrentBuilds int `json:"recommendedConcurrentBuilds,omitempty"`

	// RelayTurnInbox (shared-constants DEVICE_RELAY_CAPABILITIES.TURN_INBOX):
	// a session command whose envelope id carries the relay prefix goes
	// through the durable per-session turn inbox (relay_turn_inbox.go), so a
	// redelivered relay SEND runs at most once after it was accepted.
	// REQUIRED by the relay. Never omitempty: a future build that reports
	// `false` must not read as "field absent".
	RelayTurnInbox bool `json:"relayTurnInbox"`
	// LoadReport (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §6.1): this
	// build samples its own load and the person's coarse presence and posts
	// them to POST /device/:agentId/load (load_report.go). A PROTOCOL flag, so
	// the server never asks an older app for a sample it cannot take, and
	// never reads an older app's silence as a computer with no load. Never
	// omitempty: a future build reporting `false` must not read as absent.
	LoadReport bool `json:"loadReport"`
	// LoadReportExt (§9.5): the load report can carry the signed extension,
	// each volume's free space and each session's memory (load_report_ext.go).
	// It says which computers CAN send it; whether they do is negotiated by the
	// load answer's signedVersionMax. Never omitempty, like LoadReport.
	LoadReportExt bool `json:"loadReportExt"`
	// OrphanMarkerSweep (§9.5): this build counts what finished sessions left
	// running by proof of origin, and never by process name (leftover_sweep.go).
	// Never omitempty, like LoadReport.
	OrphanMarkerSweep bool `json:"orphanMarkerSweep"`
	// RelayAckWatermark (DEVICE_RELAY_CAPABILITIES.ACK_WATERMARK): the agent
	// verifies a SIGNED `ackedTurnIds` watermark on a session command and
	// deletes exactly those inbox rows. terminal-service attaches the field
	// only when this is true — an older agent would reject the unknown signed
	// field as a bad signature.
	RelayAckWatermark bool `json:"relayAckWatermark"`
	// RelayPermissionPrompts (DEVICE_RELAY_CAPABILITIES.PERMISSION_PROMPTS):
	// a Claude session started with `--permission-prompt-tool stdio` launches
	// WITHOUT --dangerously-skip-permissions and accepts a signed
	// claude_native_control (a human's control_response). Without it a voice
	// relay must not start Claude at all: an older agent would add the
	// auto-approve flag regardless.
	RelayPermissionPrompts bool `json:"relayPermissionPrompts"`
	// RelayOriginApprovals (DEVICE_RELAY_CAPABILITIES.ORIGIN_APPROVALS): the
	// agent honours a SIGNED `approvalDefault` on a Claude START and a SIGNED
	// `approvalDisposition` (+ `instructionId`) on a SEND, a relay turn and a
	// `relay_follow_up`, answers a can_use_tool prompt as allow itself only
	// while the open turn is `autoAllow`, and marks every prompt it answers
	// with `autoApproval` (claude_native_approval.go). terminal-service signs
	// the fields, and launches a chat Claude session shareable, only when this
	// is true: an older agent would reject the unknown signed fields.
	RelayOriginApprovals bool `json:"relayOriginApprovals"`
	// RelayCwdFence (shared-constants DEVICE_RELAY_CAPABILITIES.CWD_FENCE):
	// the agent enforces a SIGNED `cwdFence` on a session_start admitted through
	// an ancestor grant, refusing with CWD_OUTSIDE_GRANT_FOLDER if the resolved
	// directory escapes that fence (relay_cwd_fence.go). terminal-service sends
	// a start admitted through an ancestor only when this is true; older agents
	// refuse with DEVICE_UPDATE_REQUIRED.
	RelayCwdFence bool `json:"relayCwdFence"`
	// FolderCaseInsensitive (shared-constants
	// DEVICE_RELAY_CAPABILITIES.FOLDER_CASE_INSENSITIVE): a REPORTED FACT, not
	// a protocol flag — whether the volume holding the user's home directory
	// folds case (probeFolderCaseInsensitive). terminal-service folds a POSIX
	// computer's voice-grant folder keys only when this is true; absent
	// (an inconclusive probe, or an older build) keeps the exact compare, which
	// can only refuse. Windows folds case whatever this says. omitempty on the
	// POINTER, so a measured `false` is still sent.
	FolderCaseInsensitive *bool `json:"folderCaseInsensitive,omitempty"`
	// NativeLaunchArgs (shared-constants
	// DEVICE_RELAY_CAPABILITIES.NATIVE_LAUNCH_ARGS): the one-shot native
	// managers (Antigravity, OpenCode, Muse Code) keep a START's model and
	// effort flags and apply them to every turn they run
	// (selectNativeLaunchArgs). An older agent ignores a one-shot START's
	// args, so terminal-service reports a model or effort for those kinds as
	// applied only when this is true. Never omitempty: a future build
	// reporting `false` must not read as "field absent".
	NativeLaunchArgs bool `json:"nativeLaunchArgs"`
	// OpenCodeAuthRefusalFrame: an OpenCode direct-chat turn that fails on
	// OpenCode's ProviderAuthError record (no key for its model's provider on
	// this computer) publishes an opencode_native_error whose text names the
	// provider and whose LAST line is the record rebuilt from the provider id
	// alone (opencode_auth_refusal.go), never OpenCode's own message. On an
	// older agent the error says only "OpenCode exited with code 1 …" and the
	// raw record reaches the cloud only as an ordinary message frame. Never
	// omitempty: a future build reporting `false` must not read as absent.
	OpenCodeAuthRefusalFrame bool `json:"openCodeAuthRefusalFrame"`
	// ReadOnlySessions (shared-constants DEVICE_SESSION_CAPABILITIES.READ_ONLY):
	// the agent verifies a SIGNED `readOnly` on a session_start and starts the
	// bare `claude` / `codex` in its enforced read-only mode, or refuses with
	// TERMINAL_READ_ONLY_UNSUPPORTED (readonly_session.go). terminal-service
	// sends `readOnly` only when this is true — an older agent would reject
	// the unknown signed field as a bad signature.
	ReadOnlySessions bool `json:"readOnlySessions"`
	// CliSessionDiscovery (shared-constants CLI_SESSION_DISCOVERY_CAPABILITY):
	// this build answers __cli_sessions_discover__ / __cli_session_probe__ for
	// the listed engines (cli_session_discovery.go): every engine this build
	// has a reader for, Claude Code first, installed here or not
	// (newCliSessionDiscoveryCapability). terminal-service asks
	// for an engine other than Claude Code only at `protocol` 3 or newer
	// (CLI_SESSION_MULTI_ENGINE_PROTOCOL). Absent on an older agent, which
	// terminal-service refuses with DISCOVERY_AGENT_TOO_OLD before publishing.
	CliSessionDiscovery *cliSessionDiscoveryCapability `json:"cliSessionDiscovery,omitempty"`
	// WorktreeBuiltIns (shared-constants DEVICE_WORKTREE_CAPABILITIES.BUILT_INS):
	// this build intercepts the worktree built-ins before exec, enforces the
	// path policy and deletes only through the link-safe walk
	// (worktree_commands.go). terminal-service sends one only when this is true,
	// because an older agent recognises none of the names: the dispatch falls
	// through to the ordinary execute path and `__worktree_ensure__` gets looked
	// up on PATH. Never omitempty — a future build reporting `false` must not
	// read as "field absent", which means the same thing here but for a
	// different reason, and a reader should not have to know which.
	WorktreeBuiltIns bool `json:"worktreeBuiltIns"`
	// Worktree (`capabilities.worktree`, shared-constants
	// DEVICE_WORKTREE_CAPABILITY_BLOCK): the worktree FEATURE flags, one per
	// behaviour beyond the built-ins (worktree_capabilities.go), read on the
	// server only through `deviceWorktreeFeature`. omitempty only on the
	// pointer: every build reports the block, and no flag inside it is ever
	// omitted. WorktreeBuiltIns above is not one of them and stays here.
	Worktree *worktreeCapabilities `json:"worktree,omitempty"`
	// SignedExecutionID (shared-constants DEVICE_COMMAND_CAPABILITIES.
	// SIGNED_EXECUTION_ID): this build includes `executionId` in the signature
	// canonical (signaturePayload in pubsub.go), so the field is covered by the
	// HMAC rather than being appendable to a replayed frame.
	//
	// terminal-service attaches a signed `executionId` ONLY when this is true
	// (`deviceVerifiesSignedExecutionId`), because an older agent omits the
	// field from its canonical and would reject the command as a bad signature.
	// That gate is fail-closed, which is why terminal-service #348 could merge
	// the server half ahead of this one — and also why the per-run cwd scoping
	// it protects was NOT yet protected: no released agent reported this, so
	// the field was never sent.
	//
	// Never omitempty: a future build reporting `false` must not read as
	// "field absent".
	SignedExecutionID bool `json:"signedExecutionId"`
	// SignedCommandExpiry (shared-constants DEVICE_COMMAND_CAPABILITIES.
	// SIGNED_COMMAND_EXPIRY): this build includes `deliveryExpiresAt` in the signature
	// canonical (signaturePayload in pubsub.go) and honours it on the worktree
	// built-ins as the frame's age window in place of the fixed 60 seconds
	// (commandMaxAgeSec).
	//
	// terminal-service attaches a signed `deliveryExpiresAt` ONLY when this is true
	// (`deviceVerifiesSignedCommandExpiry`), because an older agent omits the
	// field from its canonical and would reject every worktree command as a bad
	// signature. Signed because it is the only thing that lets an older frame
	// past the staleness gate.
	//
	// Never omitempty: a future build reporting `false` must not read as
	// "field absent".
	SignedCommandExpiry bool `json:"signedCommandExpiry"`
	// WhatsApp (`capabilities.whatsapp`, local/documents/features/whatsapp/WHATSAPP_INTEGRATION.md
	// "Authorization and isolation"): this build embeds the whatsmeow bridge
	// (whatsapp_supervisor.go). `secureStorage` is whether the OS credential
	// store works here; a Linux computer without Secret Service reports false
	// and terminal-service refuses to link it. An agent without the block is
	// too old, and is never sent a WhatsApp command. `sendText` says it sends
	// confirmed texts (whatsapp_send.go); one without it is never sent one.
	// `media: true` says it brings photos and videos into Cloud Storage and
	// runs __whatsapp_media_fetch__ (whatsapp_media.go); the protocol stays 2.
	WhatsApp *whatsAppCapability `json:"whatsapp,omitempty"`
	// RelayFollowUps (DEVICE_RELAY_CAPABILITIES.FOLLOW_UPS): the durable
	// follow-up attempt ledger (relay_follow_up_ledger.go) — attempts expire,
	// a fenced attempt id is refused forever, and `relay_follow_up_query`
	// answers from the ledger. `liveAgents` lists only CLIs certified for live
	// follow-ups (empty until a certification run passes). A list that changes
	// is sent at once (republishRelayFollowUpCapability,
	// refreshCLIVersionCapabilities).
	RelayFollowUps *relayFollowUpsCapability `json:"relayFollowUps,omitempty"`
	// ACPDrivers (DEVICE_RELAY_CAPABILITIES.ACP_DRIVERS, acp_profiles.go): the
	// selected ACP drivers this computer can run now — `opencode` on
	// `opencode acp` when OpenCode 2.2.7 or newer is installed as its native
	// binary (and `antigravity` only in a build that includes that driver).
	// terminal-service chooses the ACP driver for an agent only when it is
	// listed here, the reported CLI version meets the minimum, and its own
	// switch names the agent. Never omitempty: present on every build that has
	// the drivers, an empty list meaning "the CLI is too old or missing".
	// Re-read after every CLI usage refresh (refreshCLIVersionCapabilities).
	ACPDrivers *acpDriversCapability `json:"acpDrivers"`
	// MSPDrivers (DEVICE_RELAY_CAPABILITIES.MSP_DRIVERS,
	// musecode_msp_driver.go): `museCode` when Muse Code 1.4.18 or newer is
	// installed and its own schema export has the MSP surface the
	// `muse serve` chat driver uses. The same shape and rules as ACPDrivers:
	// never omitempty, an empty list meaning "the CLI does not qualify", and
	// re-read with it.
	MSPDrivers *mspDriversCapability `json:"mspDrivers"`
	// SessionEffortChange (DEVICE_RELAY_CAPABILITIES.SESSION_EFFORT_CHANGE,
	// session_effort_settings.go): the CLIs whose RUNNING session this build
	// can change the effort of — `claudeCode` only when the installed `claude`
	// meets sessionEffortChangeMinClaudeVersion, the one-shot kinds always.
	// Re-read with the drivers after every CLI usage refresh.
	SessionEffortChange *sessionEffortChangeCapability `json:"sessionEffortChange,omitempty"`
	// ClaudeTurnInterrupt (DEVICE_RELAY_CAPABILITIES.CLAUDE_TURN_INTERRUPT,
	// claude_native_interrupt.go): true when this build can send
	// `claude_native_interrupt` and the installed `claude` meets
	// claudeTurnInterruptMinClaudeVersion. Re-read after every CLI usage refresh.
	ClaudeTurnInterrupt bool `json:"claudeTurnInterrupt,omitempty"`
	// PermissionModes (`capabilities.permissionModes`, shared-constants
	// CODING_AGENT_PERMISSION_CAPABILITY_VERSION, permission_modes.go): this
	// build verifies a SIGNED `permissionMode` on a coding agent's START and
	// applies it, honouring a level above its own behaviour only when
	// `remoteAllowed` (the person's tray setting); `builtIn` is that own
	// behaviour per agent on its chat path. terminal-service signs the field
	// only to a computer reporting this block: an older agent computes a
	// canonical without it and would reject the start as a bad signature.
	PermissionModes *permissionModesCapability `json:"permissionModes,omitempty"`
	// BrowserControl (shared-constants BROWSER_CONTROL_CAPABILITY_KEY,
	// isBrowserControlCapable): this build runs the `__browser__` built-in
	// (browser_*.go) at `protocol`, over the listed routes (devtools
	// everywhere, applescript on macOS). terminal-service sends a browser
	// command only to a computer that reports it; an older agent would look
	// the unknown built-in up on PATH and show an approval prompt.
	BrowserControl *browserControlCapability `json:"browserControl,omitempty"`
	// WebPull (shared-constants WEB_PULL_CAPABILITY_KEY, isWebPullCapable):
	// this build has the `pull` subcommand (web_pull.go) and an `aiexpedite`
	// command on the PATH of the CLI processes it starts. A job that hands a
	// coding agent a grant routes only to a computer that reports it.
	WebPull *webPullCapability `json:"webPull,omitempty"`
	// MemoryQuestions (shared-constants MEMORY_QUESTION_CAPABILITY_KEY,
	// deviceSupportsMemoryQuestions): this build has the `memory` subcommand
	// (memory_question.go), run through the same `aiexpedite` command. A brief
	// names it only to a computer that reports it.
	MemoryQuestions *memoryQuestionCapability `json:"memoryQuestions,omitempty"`
	// AgentMessaging (shared-constants AGENT_MESSAGING_CAPABILITY_KEY,
	// deviceSupportsAgentMessaging): this build serves cross-session messaging
	// at `contractVersion` — the `sessions` and `mcp` subcommands and the local
	// endpoint they reach the broker through (session_endpoint.go).
	// Reported only while that endpoint is listening. terminal-service signs
	// `agentMessagingEnabled` on a Codex start only to a computer that reports
	// it, and shows one without it as unavailable.
	AgentMessaging *agentMessagingCapability `json:"agentMessaging,omitempty"`
	// SessionAttachments (shared-constants SESSION_ATTACHMENTS_CAPABILITY_KEY,
	// deviceSupportsSessionAttachments): this build takes the files a person
	// sends to a coding session at `contractVersion` — the `attachments`
	// subcommand, the attachment tools of `mcp`, the local endpoint they reach
	// the app through and the three signed command fields
	// (session_attachments.go). Reported only while that endpoint is
	// listening. terminal-service sends a message's files, and signs those
	// fields, only to a computer that reports it.
	SessionAttachments *sessionAttachmentsCapability `json:"sessionAttachments,omitempty"`
}

type relayFollowUpsCapability struct {
	LiveAgents    []string `json:"liveAgents"`
	AttemptExpiry bool     `json:"attemptExpiry"`
	LedgerID      string   `json:"ledgerId"`
}

// sameRelayFollowUps reports whether two follow-up capabilities advertise the
// same thing. LiveAgents is built sorted, so order is comparable.
func sameRelayFollowUps(a, b *relayFollowUpsCapability) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.LedgerID == b.LedgerID && a.AttemptExpiry == b.AttemptExpiry &&
		slices.Equal(a.LiveAgents, b.LiveAgents)
}

// newRelayFollowUpsCapability reports the ledger and the certified live
// agents, or nil when this process does not own BOTH the follow-up ledger and
// the relay-turn inbox.
func newRelayFollowUpsCapability() *relayFollowUpsCapability {
	return newRelayFollowUpsCapabilityFor(globalRelayFollowUpLedger, globalRelayTurnInbox)
}

// newRelayFollowUpsCapabilityFor is newRelayFollowUpsCapability against a
// given ledger (tests). nil — the capability is OMITTED — whenever the ledger
// has no identity to advertise, which means another agent process on this
// config dir owns it (Linux has no single-instance guard, so two agents
// overlap across an automatic update). Advertising `relayFollowUps` with an
// empty `ledgerId` would be worse than advertising nothing: the broker would
// send live attempts and queries naming "", the real owner cannot vouch for
// that identity (vouchesForLocked) and answers every one `unknown`, and each
// message the user spoke would end up uncertain. With the capability omitted
// the broker reads this device as one without follow-up support and queues
// every message, which is the documented legacy-device fallback. The empty
// live list (never null) means every follow-up is queued.
func newRelayFollowUpsCapabilityFor(l *relayFollowUpLedger, inbox *relayTurnInbox) *relayFollowUpsCapability {
	// Owning the ledger is not enough. The ledger file is new in this change,
	// so during a Linux automatic-update overlap THIS process can take it
	// while the pre-change process still owns relay-turn-inbox.json and still
	// pulls from the shared Pub/Sub subscription. Advertising follow-ups then
	// lets the broker send a queued `fu_…` SEND the old binary may run with no
	// expiry check and no follow-up outcome in its ack, or Ack a
	// `relay_follow_up_query` it does not understand — leaving the attempt
	// unsettled and allowing a replacement delivery after the original ran.
	// Owning the turn inbox is what proves the follow-up-aware process is the
	// one that will execute those turns.
	//
	// The inbox is checked FIRST, so this never takes the ledger while the
	// inbox is owned elsewhere: both locks are held for the life of the
	// process, and a ledger taken here before a failed inbox check would leave
	// the two split between overlapping processes, so neither could ever
	// advertise until one exits (Codex P2 on #219).
	if !inbox.Own() {
		return nil
	}
	ledgerID := l.LedgerID()
	if ledgerID == "" {
		return nil
	}
	// Only the kinds whose INSTALLED version meets the certified minimum are
	// advertised: an older build never passed the run, and advertising it
	// would have the broker choose live delivery for it (Codex P2 on #219).
	live := make([]string, 0, len(liveFollowUpCertified))
	for id := range liveFollowUpCertified {
		if liveFollowUpKind(id) {
			live = append(live, id)
		}
	}
	// Map order is random; an unsorted list would compare as changed.
	sort.Strings(live)
	return &relayFollowUpsCapability{
		LiveAgents:    live,
		AttemptExpiry: true,
		LedgerID:      ledgerID,
	}
}

// republishRelayFollowUpCapability folds the follow-up capability into the
// cached MachineInfo and sends it now when it is missing or differs, so a
// gather that ran while another process still owned the ledger or the turn
// inbox, or that listed other live agents than this process now reads, does
// not stand until the next 6h gather. It reports whether the capability is now
// advertised (true also when it already was, unchanged).
func republishRelayFollowUpCapability() bool {
	caps := newRelayFollowUpsCapability()
	if caps == nil {
		return false
	}
	machineInfoMu.Lock()
	if machineInfoCache == nil || machineInfoCache.Capabilities == nil {
		machineInfoMu.Unlock()
		return false
	}
	if sameRelayFollowUps(machineInfoCache.Capabilities.RelayFollowUps, caps) {
		machineInfoMu.Unlock()
		return true
	}
	updated := *machineInfoCache
	updatedCaps := *updated.Capabilities
	updatedCaps.RelayFollowUps = caps
	updated.Capabilities = &updatedCaps
	machineInfoCache = &updated
	machineInfoMu.Unlock()
	// onMachineInfoStored only repeats a request that went out bare; one that
	// already carried MachineInfo without this capability, or with an older
	// one, must be re-sent too.
	if onMachineCapabilityAdded != nil {
		onMachineCapabilityAdded()
	}
	return true
}

// watchRelayFollowUpLedgerOwnership republishes the follow-up capability at
// once (which also corrects a changed live list) and, if it cannot be
// advertised yet, waits on one background goroutine for the ledger AND the
// relay-turn inbox to become ownable, republishing as soon as both are. The
// wait only starts when one of them is owned elsewhere — the overlapping
// process is transitional (an automatic update handing over), so a short poll
// closes the window the 6h refresh cadence would otherwise leave. Each poll is
// one non-blocking flock attempt. Giving up after the window is safe: queued
// delivery keeps working, and the next gather retries.
func watchRelayFollowUpLedgerOwnership() {
	if republishRelayFollowUpCapability() {
		return
	}
	if !relayFollowUpOwnershipWatching.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer relayFollowUpOwnershipWatching.Store(false)
		for waited := time.Duration(0); waited < relayFollowUpOwnershipWatchWindow; waited += relayFollowUpOwnershipPollInterval {
			time.Sleep(relayFollowUpOwnershipPollInterval)
			if republishRelayFollowUpCapability() {
				return
			}
		}
	}()
}

var relayFollowUpOwnershipWatching atomic.Bool

const (
	relayFollowUpOwnershipPollInterval = 30 * time.Second
	relayFollowUpOwnershipWatchWindow  = 15 * time.Minute
)

// newMachineCapabilities returns the capabilities every build of this agent
// reports regardless of hardware probes: the protocol flags.
func newMachineCapabilities() *capabilitiesInfo {
	acpDrivers := newACPDriversCapability()
	mspDrivers := newMSPDriversCapability()
	return &capabilitiesInfo{
		RelayTurnInbox:           true,
		LoadReport:               true,
		LoadReportExt:            true,
		OrphanMarkerSweep:        true,
		RelayFollowUps:           newRelayFollowUpsCapability(),
		RelayAckWatermark:        true,
		RelayPermissionPrompts:   true,
		RelayOriginApprovals:     true,
		RelayCwdFence:            true,
		NativeLaunchArgs:         true,
		OpenCodeAuthRefusalFrame: true,
		ReadOnlySessions:         true,
		CliSessionDiscovery:      newCliSessionDiscoveryCapability(),
		WorktreeBuiltIns:         true,
		Worktree:                 newWorktreeCapabilities(),
		SignedExecutionID:        true,
		SignedCommandExpiry:      true,
		WhatsApp:                 currentWhatsAppCapability(),
		BrowserControl:           currentBrowserControlCapability(),
		WebPull:                  currentWebPullCapability(),
		MemoryQuestions:          currentMemoryQuestionCapability(),
		AgentMessaging:           currentAgentMessagingCapability(),
		SessionAttachments:       currentSessionAttachmentsCapability(),
		ACPDrivers:               acpDrivers,
		MSPDrivers:               mspDrivers,
		SessionEffortChange:      newSessionEffortChangeCapability(),
		ClaudeTurnInterrupt:      claudeTurnInterruptSupported(),
		PermissionModes:          newPermissionModesCapability(shutdownConfig),
	}
}

// applyConcurrencyHints merges the CPU/RAM-derived concurrency hints into
// caps when both probes landed; otherwise caps keeps only its protocol flags.
// Recommendations cap at min(threads/cores, RAM/2 or RAM/4).
func applyConcurrencyHints(caps *capabilitiesInfo, c *cpuInfo, m *memoryInfo) {
	if caps == nil || c == nil || m == nil || m.TotalGB <= 0 {
		return
	}
	caps.RecommendedConcurrentTests = minInt(c.Threads, int(m.TotalGB/2))
	caps.RecommendedConcurrentBuilds = minInt(c.Cores, int(m.TotalGB/4))
}

// gpuInfo describes a single GPU adapter. Multi-GPU machines emit one
// entry per adapter (laptop with integrated + discrete; workstation with
// multiple discrete cards). Vendor distinguishes Apple-Silicon integrated
// from NVIDIA / AMD / Intel for task-routing decisions (CUDA-only ML
// jobs need NVIDIA; Metal jobs need Apple).
type gpuInfo struct {
	Name     string  `json:"name,omitempty"`
	Vendor   string  `json:"vendor,omitempty"`   // "apple" | "nvidia" | "amd" | "intel" | "other"
	MemoryGB float64 `json:"memoryGB,omitempty"` // VRAM (or unified memory share on Apple Silicon)
	Driver   string  `json:"driver,omitempty"`   // optional driver/runtime version (e.g. "535.171.04" on NVIDIA)
}

// batteryInfo describes the host's battery state. Absent (returned nil)
// when the host has no battery (most desktops). The agent's task-routing
// can use this to avoid scheduling long-running work onto a laptop on
// battery — discharge-killing the agent mid-task is the worst failure mode.
//
// No `omitempty` on Charging/Plugged/Level: when batteryInfo is emitted at
// all, the probe ran successfully and `Present=true` was already set, so
// the false/0 values for these fields are meaningful states (e.g. critical
// unplugged laptop = `{present:true, charging:false, plugged:false, level:3.0}`).
// Dropping them would make "explicitly on battery / nearly empty"
// indistinguishable from "unknown" and break the avoid-laptop-on-battery
// heuristic on the routing side.
type batteryInfo struct {
	Present  bool    `json:"present"`
	Charging bool    `json:"charging"` // true when plugged in AND not full
	Plugged  bool    `json:"plugged"`  // AC connected (independent of charging state)
	Level    float64 `json:"level"`    // 0.0 - 100.0 percent remaining
}

// liveInfo carries near-real-time load metrics. Refreshed on every gather
// (every 6h by default; can be re-gathered on demand later if we add an
// idle-aware task router). cpu.Percent runs over a 1-second window so
// the value is meaningful, not the cumulative-since-boot average.
//
// No `omitempty`: composeLiveInfo only returns a non-nil *liveInfo when at
// least one probe succeeded, so an emitted liveInfo with cpuPct=0/memPct=0
// represents a genuinely-idle host, not a missing measurement. omitempty
// would erase that distinction on the wire and downstream routing logic
// could no longer treat the machine as a known-idle candidate.
type liveInfo struct {
	CPUPct float64 `json:"cpuPct"` // 0.0 - 100.0
	MemPct float64 `json:"memPct"` // 0.0 - 100.0
}

// MachineInfo is the full payload sent to terminal-service. The backend's
// /auth/token route lifts these fields onto the top-level
// `terminalAgents/{id}` doc; terminal-service mergeMachineInfo reads them
// when assembling the LLM device block.
type MachineInfo struct {
	Architecture      string                      `json:"architecture,omitempty"`
	CPU               *cpuInfo                    `json:"cpu,omitempty"`
	Memory            *memoryInfo                 `json:"memory,omitempty"`
	Disk              []diskEntry                 `json:"disk,omitempty"`
	GPU               []gpuInfo                   `json:"gpu,omitempty"`
	Battery           *batteryInfo                `json:"battery,omitempty"`
	Live              *liveInfo                   `json:"live,omitempty"`
	Runtimes          map[string]string           `json:"runtimes,omitempty"`
	PackageManagers   map[string]string           `json:"packageManagers,omitempty"`
	Tools             map[string]string           `json:"tools,omitempty"`
	DockerRunning     *bool                       `json:"dockerRunning,omitempty"` // pointer so JSON omits when probe didn't run; false = installed but daemon down
	Shell             *shellInfo                  `json:"shell,omitempty"`
	DetectedCliAgents map[string]detectedCLIAgent `json:"detectedCliAgents,omitempty"`
	// CliAgents is the richer per-agent shape introduced with the CLI Agents
	// tab — one entry per provider with account/plan/capacity metrics. The
	// older DetectedCliAgents map stays for backward compatibility with the
	// About-tab chip strip (legacy clients render it directly).
	CliAgents []cliAgentUsage `json:"cliAgents,omitempty"`
	// ToolAuth is the sign-in state of tools that are not coding agents,
	// keyed by setup catalog tool id. Inspection only (gh_auth_probe.go): the
	// periodic gather never sets it, and an absent key means "unknown".
	ToolAuth     map[string]*toolAuthInfo `json:"toolAuth,omitempty"`
	Capabilities *capabilitiesInfo        `json:"capabilities,omitempty"`
	CollectedAt  string                   `json:"collectedAt,omitempty"`
	// Virtualization is Windows-only (nil elsewhere, and when neither signal
	// could be read): whether hardware virtualization is usable and whether
	// WSL2 is set up — Docker Desktop needs both (systemInfo_setup.go).
	Virtualization *virtualizationInfo `json:"virtualization,omitempty"`
	// PowerShell is Windows-only (nil elsewhere, and when no host could be
	// probed): each host's execution policy and whether it blocks local
	// scripts such as npm.ps1 (systemInfo_powershell.go).
	PowerShell *powerShellPolicyInfo `json:"powerShell,omitempty"`

	// baseTools is Tools as the gather's own probes left it, before the
	// setupToolCatalog results were merged in, so a later catalog pass can
	// recompute Tools without keeping a stale or removed catalog id
	// (setup_tool_catalog.go withSetupToolResults). Not serialized.
	baseTools map[string]string

	// gatherSeq orders gathers by when they STARTED (nextMachineInfoGatherSeq,
	// assigned before any probe runs). CollectedAt has one-second resolution,
	// so two gathers started in the same second carry the same stamp; the
	// sequence still tells them apart (storeMachineInfoIfNotOlder). 0 = not
	// from a gather (fixtures). Not serialized.
	gatherSeq uint64

	// cliUsageFromCache marks CliAgents as cliAgentUsageFallback's snapshot of
	// the cache (the usage pass missed its budget), so the store re-reads the
	// usage the cache holds THEN rather than rolling back a usage refresh that
	// landed in between (storeMachineInfoIfNotOlder). Not serialized.
	cliUsageFromCache bool
}

// machineInfoGatherSeq is the last sequence handed to a gather.
var machineInfoGatherSeq atomic.Uint64

// nextMachineInfoGatherSeq returns the sequence for a gather starting now.
func nextMachineInfoGatherSeq() uint64 {
	return machineInfoGatherSeq.Add(1)
}

/* --------------------------------------------------------------------------
   Cache
   -------------------------------------------------------------------------- */

var (
	machineInfoCache *MachineInfo
	machineInfoMu    sync.RWMutex
)

// GetMachineInfo returns the most recently gathered MachineInfo, or nil if
// the first gather hasn't completed yet. Callers (auth.go's getOIDCToken)
// must tolerate nil — we'd rather send a token request without machine
// info than block on the gather.
func GetMachineInfo() *MachineInfo {
	machineInfoMu.RLock()
	defer machineInfoMu.RUnlock()
	return machineInfoCache
}

// SetCachedCLIAgents updates only the CliAgents slice on the cached
// MachineInfo so the next /auth/token request sends the freshly polled
// usage instead of the stale 6h-gather snapshot. Called by the
// demand-driven __cli_usage_refresh__ handler after a successful
// lightweight gather; without it a WIF/token refresh that races with
// an Active-loop poll would POST the old cliAgents array and revert
// the backend to stale quota/account data.
//
// No-op when the cache hasn't been populated yet (first gather still
// in flight) — the next full gather will overwrite this slice anyway.
func SetCachedCLIAgents(usage []cliAgentUsage) {
	machineInfoMu.Lock()
	defer machineInfoMu.Unlock()
	if machineInfoCache == nil {
		return
	}
	machineInfoCache.CliAgents = usage
}

// RefreshMachineInfoNow runs a synchronous, off-cycle gather and updates the
// cache. Now ONLY triggered by internal callers that need an immediate
// machine-info refresh; the backend's demand-driven CLI-usage path goes
// through GatherCLIAgentUsageOnly (cliagent_usage.go) which probes ONLY
// the provider quotas — no CPU, memory, GPU, runtime, or shell gather.
// Without this separation, every Active-loop tick (~5min) would drag
// the full machine-info probe along with it and cost ~10x what the
// frontend actually needs to refresh.
//
// The 6h periodic gather started by StartMachineInfoGathering remains
// the source of truth for the full MachineInfo cache.
func RefreshMachineInfoNow() {
	storeMachineInfoIfNotOlder(gatherMachineInfo())
}

// storeMachineInfo replaces the cached MachineInfo. Every writer goes through
// it so a token request that went out before the first gather finished is
// re-sent with the data as soon as ANY gather lands.
func storeMachineInfo(info *MachineInfo) {
	machineInfoMu.Lock()
	machineInfoCache = info
	machineInfoMu.Unlock()
	machineInfoStored(info)
}

// machineInfoStored runs the post-store hook for a gather that landed.
func machineInfoStored(info *MachineInfo) {
	if info != nil && onMachineInfoStored != nil {
		onMachineInfoStored()
	}
}

// onMachineInfoStored runs after a gather lands in the cache. It is wired in
// auth.go's init() rather than called directly: a direct call would close a
// package-initialization cycle through refreshMachineInfoAfterCatalogUpdate.
var onMachineInfoStored func()

// onMachineCapabilityAdded runs after a capability is added to, or changed in,
// an already cached MachineInfo and must reach the backend now, whether or not
// the last token request carried machine info. Wired in auth.go's init() for the
// same reason as onMachineInfoStored.
var onMachineCapabilityAdded func()

// machineInfoGathersInFlight counts full machine gathers running on a
// background goroutine. A gather is not cancellable once started —
// GatherReadinessOnly returns on its context while the gather it launched runs
// on — and its last act is every CLI's usage parser, which reads process-global
// state (PATH, the Claude cache path and probe endpoint). The counter lets a
// test drain such a gather before it switches those fixtures, so a gather from
// one test can never probe against the next test's.
var (
	machineInfoGathersMu       sync.Mutex
	machineInfoGathersInFlight int
)

// trackMachineInfoGather counts one background gather (or the part of one that
// outlives its caller, such as an inspection's CLI usage pass) in
// machineInfoGathersInFlight until the returned release runs.
func trackMachineInfoGather() (release func()) {
	machineInfoGathersMu.Lock()
	machineInfoGathersInFlight++
	machineInfoGathersMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			machineInfoGathersMu.Lock()
			machineInfoGathersInFlight--
			machineInfoGathersMu.Unlock()
		})
	}
}

// machineInfoCollectedAt parses MachineInfo.CollectedAt (stamped when the
// gather STARTED). ok is false for nil info or an unparseable stamp.
func machineInfoCollectedAt(info *MachineInfo) (time.Time, bool) {
	if info == nil {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, info.CollectedAt)
	if err != nil {
		return time.Time{}, false
	}
	return at, true
}

// machineInfoStartedAfter reports whether gather info started after the one
// in current, i.e. may replace it. Gathers are ordered by gatherSeq; the
// second-resolution CollectedAt is only the fallback for info not made by a
// gather (gatherSeq 0), and a tie there keeps current.
func machineInfoStartedAfter(info, current *MachineInfo) bool {
	if current == nil || info == current {
		return true
	}
	if info.gatherSeq != 0 && current.gatherSeq != 0 {
		return info.gatherSeq > current.gatherSeq
	}
	curAt, ok := machineInfoCollectedAt(current)
	if !ok {
		return true // nothing to order against
	}
	newAt, ok := machineInfoCollectedAt(info)
	return ok && newAt.After(curAt)
}

// storeMachineInfoIfNotOlder stores info unless the cache already holds a
// gather that started later (machineInfoStartedAfter). A gather can finish
// after a newer one was cached — an inspection's gather left running past its
// deadline, or a periodic gather overlapping a refresh; the late one must not
// roll the cache back or fire the post-store hook with older details. The
// check and the swap happen under one lock. Reports whether it stored.
func storeMachineInfoIfNotOlder(info *MachineInfo) bool {
	if info == nil {
		return false
	}
	// Read before taking machineInfoMu: the catalog has its own lock.
	var parserKeys map[string]string
	if info.cliUsageFromCache {
		parserKeys = cliAgentParserKeys()
	}
	machineInfoMu.Lock()
	if !machineInfoStartedAfter(info, machineInfoCache) {
		machineInfoMu.Unlock()
		return false
	}
	if info.cliUsageFromCache && machineInfoCache != nil {
		info.CliAgents = withCurrentCLIUsage(info.CliAgents, machineInfoCache.CliAgents, parserKeys)
		info.cliUsageFromCache = false
	}
	info = withCachedRelayFollowUps(info, machineInfoCache)
	machineInfoCache = info
	machineInfoMu.Unlock()
	machineInfoStored(info)
	return true
}

// withCachedRelayFollowUps keeps a `relayFollowUps` capability the cache
// already advertises when info, a gather that snapshotted
// newMachineCapabilities() before this process owned the ledger and the turn
// inbox, lacks it. Ownership is never given up once taken, so the cached
// capability is still true; without this, a gather that started before the
// ownership watcher republished (and then exited) would roll the capability
// back, and the next token refresh would tell the backend this device has no
// follow-up support until the following 6h gather. Called under
// machineInfoMu; info is copied, never mutated.
func withCachedRelayFollowUps(info, current *MachineInfo) *MachineInfo {
	if info == nil || info.Capabilities == nil || info.Capabilities.RelayFollowUps != nil {
		return info
	}
	if current == nil || current.Capabilities == nil || current.Capabilities.RelayFollowUps == nil {
		return info
	}
	kept := *info
	caps := *info.Capabilities
	caps.RelayFollowUps = current.Capabilities.RelayFollowUps
	kept.Capabilities = &caps
	return &kept
}

// withCurrentCLIUsage refreshes a cliAgentUsageFallback snapshot from the
// usage the cache holds now: a CLI the cache has an entry for takes that entry
// (a usage refresh may have landed since the snapshot), keeping the version
// and path the gather detected; any other entry stays as it was. parserKeys
// maps a catalog id to its parser key (cliAgentParserKeys).
func withCurrentCLIUsage(snapshot, current []cliAgentUsage, parserKeys map[string]string) []cliAgentUsage {
	byID := cliUsageByID(current)
	out := make([]cliAgentUsage, 0, len(snapshot))
	for _, u := range snapshot {
		cur, ok := lookupCLIUsage(byID, u.CliAgentID, parserKeys[u.CliAgentID])
		if !ok {
			out = append(out, u)
			continue
		}
		if u.Version != "" {
			cur.Version = u.Version
		}
		if u.Path != "" {
			cur.Path = u.Path
		}
		out = append(out, cur)
	}
	return out
}

// drainMachineInfoGathers waits until no background gather is running, or
// until timeout passes, and reports whether it drained. Test seam: a fixture
// that switches process-global state a gather's parsers read must call it
// first.
func drainMachineInfoGathers(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		machineInfoGathersMu.Lock()
		inFlight := machineInfoGathersInFlight
		machineInfoGathersMu.Unlock()
		if inFlight == 0 {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// StartMachineInfoGathering launches the background goroutine that
// populates the cache. Safe to call once at startup; the loop runs for the
// process lifetime, refreshing every machineInfoRefreshInterval.
//
// First gather runs immediately (not after the first sleep). It usually beats
// the first /auth/token request; when it does not, storeMachineInfo re-sends
// that request once the data exists.
func StartMachineInfoGathering() {
	go func() {
		for {
			storeMachineInfoIfNotOlder(gatherMachineInfo())
			// The setupToolCatalog pass runs AFTER the gather is stored, never
			// inside it, so it cannot delay the data the first /auth/token
			// request is waiting for (setup_tool_catalog.go).
			refreshSetupToolProbesInCache()
			// A gather that ran while another agent process still owned the
			// follow-up ledger or the relay-turn inbox advertised no
			// `relayFollowUps`; republish it as soon as ownership of both
			// lands instead of after the next 6h gather. A live list that
			// differs from the gather's is corrected here too.
			watchRelayFollowUpLedgerOwnership()
			time.Sleep(machineInfoRefreshInterval)
		}
	}()
}

/* --------------------------------------------------------------------------
   Gather
   -------------------------------------------------------------------------- */

func gatherMachineInfo() *MachineInfo {
	return gatherMachineInfoBounded(0)
}

// inspectionCLIUsageBudget bounds the CLI usage pass inside an inspection's
// gather (__env_inspect__). That pass is the slow part of a gather: every
// detected CLI's usage parser runs one after another, several with network
// reads (Claude usage probe, Grok billing + login renew, Antigravity Code
// Assist) and model discovery, so with six CLIs it alone can outlast the 20 s
// inspection budget. Readiness reads none of it (evaluateReadiness looks only
// at hardware, tools and which CLIs are detected), so an inspection waits this
// long for it and otherwise reports the last known usage per CLI.
const inspectionCLIUsageBudget = 8 * time.Second

// gatherMachineInfoBounded is the full gather. usageBudget > 0 bounds how long
// it waits for the CLI usage pass (see inspectionCLIUsageBudget); 0 waits for
// it, which the periodic gather does.
func gatherMachineInfoBounded(usageBudget time.Duration) *MachineInfo {
	// A tool installed since the last gather (a setup step, or the user) must be
	// visible to the probes below without an agent restart (path_refresh.go).
	refreshCommandPath()

	info := &MachineInfo{
		Architecture:    runtime.GOARCH,
		Runtimes:        map[string]string{},
		PackageManagers: map[string]string{},
		Tools:           map[string]string{},
		CollectedAt:     time.Now().UTC().Format(time.RFC3339),
		gatherSeq:       nextMachineInfoGatherSeq(),
	}

	// The setup-checklist probes (gh / firebase / terraform, the OS package
	// managers, Windows virtualization + nvidia-smi VRAM) run on their own
	// goroutines while the serial gather below proceeds, and are joined at the
	// end, so they add no wall time to the gather (systemInfo_setup.go).
	extrasCh := make(chan setupExtras, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*setupProbeTimeout)
		defer cancel()
		extrasCh <- gatherSetupExtras(ctx, currentGOOS(), runSetupProbe)
	}()

	// CPU — gopsutil reads /proc/cpuinfo, sysctl, or WMI as appropriate.
	if cpus, err := cpu.Info(); err == nil && len(cpus) > 0 {
		physical, _ := cpu.Counts(false)
		logical, _ := cpu.Counts(true)
		speed := ""
		if cpus[0].Mhz > 0 {
			speed = fmt.Sprintf("%.0f MHz", cpus[0].Mhz)
		}
		info.CPU = &cpuInfo{
			Name:    cpus[0].ModelName,
			Cores:   physical,
			Threads: logical,
			Speed:   speed,
		}
	}

	// Memory — round to one decimal so the UI/LLM display matches the
	// "15.7 GB RAM" shape that the existing LLM probe used.
	if vmem, err := mem.VirtualMemory(); err == nil {
		info.Memory = &memoryInfo{
			TotalGB:     roundGB(vmem.Total),
			AvailableGB: roundGB(vmem.Available),
		}
	}

	// Disk — gopsutil's `all=false` filters only on Linux, where it drops
	// pseudo / virtual filesystems (proc, sysfs, overlayfs, tmpfs: the
	// "nodev" types of /proc/filesystems) so container-layer mounts do not
	// pollute the response. darwin and the BSDs IGNORE `all` and list every
	// getfsstat mount (devfs, the sealed system snapshot, Preboot / VM /
	// Update / Data, every attached disk image), and Windows ignores it too.
	// diskEntriesFromPartitions skips only volumes whose usage cannot be read
	// or that report a zero total.
	//
	// The whole list is dropped on an error: in gopsutil v4.26.10 Partitions
	// never returns partial results together with a non-nil error (Linux
	// returns nil, darwin an empty slice, and on Windows the per-volume
	// warnings are collected into a by-value copy and never reach the
	// returned error), so there is nothing partial to keep.
	if parts, err := disk.Partitions(false); err == nil {
		info.Disk = append(info.Disk, diskEntriesFromPartitions(parts, disk.Usage)...)
	}

	// Runtimes — same set the legacy LLM probe used. Probe with the
	// platform-conventional command name (e.g. `python3` on Unix, `python`
	// on Windows) and store under a stable key.
	pythonCmd := "python3"
	if runtime.GOOS == "windows" {
		pythonCmd = "python"
	}
	for _, rt := range []struct{ Key, Cmd, Flag string }{
		{"node", "node", "--version"},
		{"python", pythonCmd, "--version"},
		{"go", "go", "version"},
		{"dotnet", "dotnet", "--version"},
		{"ruby", "ruby", "--version"},
	} {
		if v := probeVersion(rt.Cmd, rt.Flag); v != "" {
			info.Runtimes[rt.Key] = v
		}
	}

	// Java is special-cased: `java --version` (two dashes) only works on
	// Java 9+; Java 8 treats it as a class name lookup, fails to load,
	// and exits non-zero. Without the fallback, every JRE/JDK 8 host
	// (still common on enterprise / older dev boxes) would be reported
	// as missing Java even when it's installed.  Try the modern flag
	// first since most hosts are on 11/17/21 now, fall back to the
	// legacy single-dash form on failure.
	if v := probeVersion("java", "--version"); v != "" {
		info.Runtimes["java"] = v
	} else if v := probeVersion("java", "-version"); v != "" {
		info.Runtimes["java"] = v
	}

	// Tools + package managers
	for _, t := range []struct{ Key, Cmd, Flag string }{
		{"git", "git", "--version"},
		{"docker", "docker", "--version"},
	} {
		if v := probeVersion(t.Cmd, t.Flag); v != "" {
			info.Tools[t.Key] = v
		}
	}
	pipCmd := "pip3"
	if runtime.GOOS == "windows" {
		pipCmd = "pip"
	}
	for _, pm := range []struct{ Key, Cmd, Flag string }{
		{"npm", "npm", "--version"},
		{"yarn", "yarn", "--version"},
		{"pip", pipCmd, "--version"},
	} {
		if v := probeVersion(pm.Cmd, pm.Flag); v != "" {
			info.PackageManagers[pm.Key] = v
		}
	}

	// Shell info is platform-shaped — see helper.
	info.Shell = gatherShellInfo()

	// Docker daemon — distinct from `tools.docker` which only proves the
	// CLI binary exists. Containerized tasks (build images, run a
	// containerized test suite) need the daemon up. `docker info` exits
	// non-zero when the daemon isn't running, even if the CLI is on PATH.
	if dr := gatherDockerRunning(); dr != nil {
		info.DockerRunning = dr
	}

	// CLI agents — database-backed catalog entries when the backend provides
	// them, with a built-in default catalog for older services. exec.LookPath
	// honors the PATH that tray_darwin.go's init() augmented with
	// /opt/homebrew/bin etc., so brew-installed agents are visible.
	info.DetectedCliAgents = gatherCLIAgents()
	// Protocol capabilities after CLI detection: several are decided by an
	// installed CLI's version, so a first `--version` that timed out on a cold
	// binary is answered (or asked again) before the capability reads it. A
	// failed hardware probe below still leaves the protocol flags set — see
	// capabilitiesInfo. The concurrency hints are merged in at the end.
	info.Capabilities = newMachineCapabilities()
	// One case probe per cycle, on the home directory's volume (the folder
	// voice grants usually sit under).
	if home, err := os.UserHomeDir(); err == nil {
		info.Capabilities.FolderCaseInsensitive = probeFolderCaseInsensitive(home)
	}
	// The git verdict (gitVersion, gitMeetsFloor, gitSubmoduleSafe under
	// `capabilities.worktree`), after the protocol flags and never inside
	// newMachineCapabilities: it comes from a probe, and none of the three is
	// reported when git's version does not parse (worktree_git_version.go).
	applyWorktreeGitVerdict(info.Capabilities)
	// Richer per-provider utilization snapshot — feeds the CLI Agents tab.
	// Stable order so byte-equal Firestore payloads produce a delta-skip on
	// the terminal-service side rather than a write per gather cycle. It runs
	// beside the GPU / battery / live-load probes below and is joined after
	// them (bounded by usageBudget when one is set).
	usageNow := time.Now()
	usageStarted := usageNow
	usageCh := make(chan []cliAgentUsage, 1)
	releaseUsage := trackMachineInfoGather()
	go func(detected map[string]detectedCLIAgent) {
		defer releaseUsage()
		usageCh <- gatherCLIAgentUsage(detected, usageNow)
	}(info.DetectedCliAgents)

	// GPU — multi-adapter support; per-platform shell-out (system_profiler
	// on macOS, WMI on Windows, nvidia-smi/lspci on Linux). Best-effort:
	// returns nil on probe failure or no detectable GPU. Without this,
	// task routers can't distinguish "Apple Silicon agent for Metal jobs"
	// from "NVIDIA agent for CUDA jobs" from "no GPU at all".
	if gpus := gatherGPU(); len(gpus) > 0 {
		info.GPU = gpus
	}

	// Battery — laptops only; desktops return nil. Lets the task router
	// avoid scheduling a 6h training job onto a laptop running on battery
	// (it'll discharge mid-run and the agent dies with the OS).
	info.Battery = gatherBattery()

	// Live load — 1-second cpu sample + instantaneous mem percent. The
	// 1s sample adds a small fixed cost to the gather but produces a
	// meaningful number (without it, gopsutil's first call returns 0
	// and subsequent calls average over 6 hours, which smooths out any
	// signal we'd actually act on).
	info.Live = gatherLiveLoad()

	info.CliAgents, info.cliUsageFromCache = awaitCLIAgentUsage(usageCh, usageStarted, usageBudget, info.DetectedCliAgents, usageNow)

	// Join the parallel setup probes (normally long finished by now), then
	// record the gather's own tools before folding in the last setupToolCatalog
	// pass (no spawn here — see setup_tool_catalog.go).
	applySetupExtras(info, <-extrasCh)
	info.baseTools = copyStringMap(info.Tools)
	withSetupToolResults(info, activeSetupToolCatalog(), cachedSetupToolResults())

	// Capability hints — cheap derivation from the gathered numbers; the
	// LLM uses these to decide whether to run tests/builds in parallel.
	// A failed CPU or memory probe leaves only the protocol flags set.
	applyConcurrencyHints(info.Capabilities, info.CPU, info.Memory)

	return info
}

// awaitCLIAgentUsage joins the gather's CLI usage pass. With no budget it
// waits for it. With one, a pass still running at usageStarted+budget is left
// to finish on its own (still counted in machineInfoGathersInFlight; its
// result is dropped, since the usage refresh paths keep usage current) and
// the gather reports the last known usage instead (cliAgentUsageFallback),
// and fromCache says so.
func awaitCLIAgentUsage(usageCh <-chan []cliAgentUsage, usageStarted time.Time, budget time.Duration, detected map[string]detectedCLIAgent, now time.Time) (usage []cliAgentUsage, fromCache bool) {
	if budget <= 0 {
		return <-usageCh, false
	}
	remaining := budget - time.Since(usageStarted)
	if remaining <= 0 {
		select {
		case usage := <-usageCh:
			return usage, false
		default:
		}
	} else {
		timer := time.NewTimer(remaining)
		defer timer.Stop()
		select {
		case usage := <-usageCh:
			return usage, false
		case <-timer.C:
		}
	}
	envInspectLogf(colorYellow, "CLI usage pass still running after %s; reporting the last known usage per CLI", budget)
	return cliAgentUsageFallback(detected, GetMachineInfo(), now), true
}

// cliUsageByID indexes usage entries by CliAgentID.
func cliUsageByID(usage []cliAgentUsage) map[string]cliAgentUsage {
	byID := make(map[string]cliAgentUsage, len(usage))
	for _, u := range usage {
		if u.CliAgentID != "" {
			byID[u.CliAgentID] = u
		}
	}
	return byID
}

// lookupCLIUsage finds a CLI's usage by its catalog id, else by its parser
// key: some parsers (opencode, museCode) stamp their built-in id, so a catalog
// entry naming one through capabilities.utilization.parserKey has its usage
// recorded under that id.
func lookupCLIUsage(byID map[string]cliAgentUsage, agentID, parserKey string) (cliAgentUsage, bool) {
	if u, ok := byID[agentID]; ok {
		return u, true
	}
	if parserKey != "" && parserKey != agentID {
		u, ok := byID[parserKey]
		return u, ok
	}
	return cliAgentUsage{}, false
}

// cliAgentParserKeys maps each active catalog id to its parser key.
func cliAgentParserKeys() map[string]string {
	keys := map[string]string{}
	for _, agent := range activeCLIAgentCatalog() {
		keys[agent.ID] = cliAgentCatalogParserKey(agent)
	}
	return keys
}

// cliAgentUsageFallback is the CliAgents slice for a gather whose usage pass
// missed its budget: for each detected CLI, the entry the cache already holds
// (the last full gather, kept current by the usage refresh paths), or else the
// same baseline entry gatherCLIAgentUsage emits for a CLI its parser could not
// read. Same order as gatherCLIAgentUsage.
func cliAgentUsageFallback(detected map[string]detectedCLIAgent, cached *MachineInfo, now time.Time) []cliAgentUsage {
	out := []cliAgentUsage{}
	if len(detected) == 0 {
		return out
	}
	var known map[string]cliAgentUsage
	if cached != nil {
		machineInfoMu.RLock()
		known = cliUsageByID(cached.CliAgents)
		machineInfoMu.RUnlock()
	}
	host, err := os.Hostname()
	if err != nil {
		host = ""
	}
	parsers := cliAgentUsageParserIndex()
	for _, agent := range activeCLIAgentCatalog() {
		if !cliAgentCatalogSupportsUtilization(agent) {
			continue
		}
		entry, ok := detected[agent.ID]
		if !ok || !entry.Detected {
			continue
		}
		if u, ok := lookupCLIUsage(known, agent.ID, cliAgentCatalogParserKey(agent)); ok {
			// Usage and account are last known; where the CLI is and which
			// version it is are what this gather just detected.
			if entry.Version != "" {
				u.Version = entry.Version
			}
			if entry.Path != "" {
				u.Path = entry.Path
			}
			out = append(out, u)
			continue
		}
		provider := agent.ID
		if parser := parsers[cliAgentCatalogParserKey(agent)]; parser != nil {
			provider = parser.Provider()
		}
		u := cliAgentUsage{
			CliAgentID:  agent.ID,
			Provider:    provider,
			Name:        entry.Name,
			Version:     entry.Version,
			Path:        entry.Path,
			CollectedAt: now.UTC().Format(time.RFC3339),
		}
		u.AccountFingerprint = fallbackUnknownAccountFingerprint(u.Provider, host, entry)
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider < out[j].Provider })
	return out
}

/* --------------------------------------------------------------------------
   Helpers
   -------------------------------------------------------------------------- */

// probeVersion runs `<cmd> <flag>` with a short timeout and returns the
// first line of output, trimmed. Returns "" on any failure (binary not in
// PATH, non-zero exit, timeout, signal). Never panics.
//
// `flag` may be split into multiple args via spaces ("version" stays one
// arg; "--version" stays one arg). Callers wanting multiple args should
// use probeVersionArgs instead.
func probeVersion(cmd, flag string) string {
	return probeVersionArgs(cmd, flag)
}

func probeVersionArgs(cmd string, args ...string) string {
	return probeVersionArgsWithEnv(cmd, nil, args...)
}

// probeVersionArgsWithEnv is the environment-controlled variant used by
// callers that must not let a diagnostic probe inherit agent-specific routing,
// logging, or extension-discovery overrides. A nil env preserves the ordinary
// os.Environ inheritance used by machine-info probes.
func probeVersionArgsWithEnv(cmd string, env []string, args ...string) string {
	v, _ := probeVersionArgsWithEnvOutcome(cmd, env, args...)
	return v
}

// versionProbeOutcome says WHY a version probe answered what it did, so the
// version cache can tell a reading that is a pure function of the binary (keep
// it) from one the moment explains (forget it).
type versionProbeOutcome int

const (
	// versionProbeOK: the binary ran and printed a version.
	versionProbeOK versionProbeOutcome = iota
	// versionProbeFailed: the binary ran and answered badly (non-zero exit,
	// empty output) or is not there at all. Stable for these bytes on disk.
	versionProbeFailed
	// versionProbeTransient: the probe never got a fair answer -- it hit its
	// deadline, was killed, or could not start while something (real-time AV
	// scanning a freshly written binary, an installer) held the file. The
	// same bytes may answer on the next try.
	versionProbeTransient
)

// probeVersionArgsWithEnvOutcome is probeVersionArgsWithEnv plus the outcome.
// The returned string is identical to the wrapper's: "" on every failure.
func probeVersionArgsWithEnvOutcome(cmd string, env []string, args ...string) (string, versionProbeOutcome) {
	if _, err := exec.LookPath(cmd); err != nil {
		return "", versionProbeFailed
	}
	ctx, cancel := context.WithTimeout(context.Background(), machineInfoProbeTimeout)
	defer cancel()
	c := exec.CommandContext(ctx, cmd, args...)
	hideWindow(c) // prevent console flash on Windows
	if env != nil {
		c.Env = env
	}
	out, err := versionProbeCombinedOutput(c)
	// Some tools print version on stderr (java) and others print multiple
	// lines (`go version go1.x` is one line; `bash --version` is many).
	// First non-empty line is what we want.
	return versionProbeResult(ctx, out, err)
}

// versionProbeCombinedOutput runs one version-probe child. A test seam: the
// cold first spawn of a freshly updated binary (real-time AV scanning it on
// Windows) cannot be reproduced on CI, so a test stands in for that child here
// and the real classification and caching still run on what it returns.
var versionProbeCombinedOutput = func(c *exec.Cmd) ([]byte, error) { return c.CombinedOutput() }

// versionProbeResult classifies one finished `--version` child. Shared by every
// probe that spawns its own command (the plain probe and the Windows shim
// probes), so they all draw the transient/stable line in the same place.
func versionProbeResult(ctx context.Context, out []byte, err error) (string, versionProbeOutcome) {
	if err == nil {
		if v := firstNonEmptyLine(out); v != "" {
			return v, versionProbeOK
		}
		return "", versionProbeFailed
	}
	return "", classifyVersionProbeError(ctx, err)
}

// classifyVersionProbeError decides whether a failed probe is worth asking
// again. Only a probe that never got a fair answer is transient: the deadline
// (a cold binary under an AV scan after an update), a kill by signal, or a
// start error the platform reports while another process holds the file. A
// child that ran to a non-zero exit answered, and that answer is stable.
func classifyVersionProbeError(ctx context.Context, err error) versionProbeOutcome {
	if (ctx != nil && ctx.Err() != nil) || errors.Is(err, context.DeadlineExceeded) {
		return versionProbeTransient
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if exitErr.ProcessState != nil && !exitErr.ProcessState.Exited() {
			return versionProbeTransient // killed by a signal, never exited
		}
		return versionProbeFailed
	}
	if isTransientVersionProbeStartError(err) {
		return versionProbeTransient
	}
	return versionProbeFailed
}

// firstNonEmptyLine returns the first non-blank, trimmed line of a probe's
// combined output, or "" when there is none.
func firstNonEmptyLine(out []byte) string {
	for _, line := range strings.Split(string(out), "\n") {
		s := strings.TrimSpace(line)
		if s != "" {
			return s
		}
	}
	return ""
}

func gatherShellInfo() *shellInfo {
	s := &shellInfo{}
	if runtime.GOOS == "windows" {
		s.DefaultShell = "powershell"
		// `powershell -NoProfile -Command "$PSVersionTable.PSVersion.ToString()"`
		// is the canonical version probe — `--version` doesn't exist for
		// Windows PowerShell 5.x.
		if v := probeVersionArgs("powershell", "-NoProfile", "-Command", "$PSVersionTable.PSVersion.ToString()"); v != "" {
			s.PowerShellVersion = v
		}
		if v := probeVersionArgs("pwsh", "--version"); v != "" {
			s.PwshVersion = v
		}
		return s
	}

	// macOS / Linux — derive default shell from $SHELL when set (preserves
	// the user's interactive choice, e.g. zsh on macOS 10.15+) and fall
	// back to the existence check.
	if envShell := filepath.Base(strings.TrimSpace(getenv("SHELL"))); envShell != "." && envShell != "" {
		s.DefaultShell = envShell
	} else if _, err := exec.LookPath("zsh"); err == nil {
		s.DefaultShell = "zsh"
	} else {
		s.DefaultShell = "bash"
	}
	if v := probeVersionArgs("bash", "--version"); v != "" {
		s.BashVersion = v
	}
	if v := probeVersionArgs("zsh", "--version"); v != "" {
		s.ZshVersion = v
	}
	return s
}

func gatherCLIAgents() map[string]detectedCLIAgent {
	agents := map[string]detectedCLIAgent{}
	for _, a := range activeCLIAgentCatalog() {
		path, err := exec.LookPath(a.Command)
		if err != nil {
			// Several CLI agents ship an official installer that drops the
			// binary in a per-user directory and only updates shell rc files
			// when it cannot symlink into an already-on-PATH directory. macOS
			// GUI/launchd agents inherit a sparse PATH that frequently excludes
			// those dirs, so a perfectly functional install would otherwise
			// report missing — and the later native start would fail via the
			// same lookup. Probe the installer's default bin dir before giving
			// up. See installerBinDirFallbacks.
			fallback := resolveInstallerBinary(a.Command, installerBinDirFor(a.Command))
			if fallback == "" {
				continue
			}
			path = fallback
		}
		entry := detectedCLIAgent{
			Detected: true,
			Path:     path,
			Name:     a.DisplayName,
		}
		// Probe via the resolved absolute path so fallback-located binaries
		// (e.g. grok in ~/.grok/bin) still report a version; probeVersionArgs
		// runs `exec.LookPath` internally and that accepts absolute paths.
		var version string
		if a.ID == "grok" {
			// The one shim-aware Grok probe (cliagent_smoke_grok.go). A
			// maintenance cycle refreshes usage immediately after its smoke, so
			// this --version child stays on the same deny-by-default env policy
			// — inherited RUST_LOG/GROK_LOG_FILE cannot add raw diagnostics or
			// persist them while the signed usage result is being assembled —
			// and on Windows an npm `grok.cmd` shim goes through cmd.exe rather
			// than caching a failed direct launch's "" under the shared
			// (path, mtime, size) key the smoke's own precheck reads.
			version = grokProbeVersion(path)
		} else if a.ID == "codex" {
			// The one shim-aware Codex probe (cliagent_smoke_codex.go), for the
			// same reason: a plain spawn of an npm `codex.cmd` would cache ""
			// under the shared key and pin the smoke's binary_missing.
			version = codexProbeVersion(path)
		} else if a.ID == "museCode" {
			// Muse Code's Windows `muse.cmd` is a PowerShell launcher that never
			// changes across upgrades, so the shared (path, mtime, size) key
			// would pin a cold-start timeout's "" (or a pre-upgrade version)
			// for good. See museCodeProbeVersion.
			version = museCodeProbeVersion(path)
		} else if a.ID == "opencode" {
			// The shim-aware OpenCode probe (cliagent_smoke_opencode.go): a plain
			// spawn of an npm `opencode.cmd` would cache "" under the shared key
			// the smoke and native capability check read, reporting the CLI as
			// missing.
			version = openCodeProbeVersion(path)
		} else {
			version = cachedProbeVersion(path)
		}
		if version != "" {
			entry.Version = version
		}
		agents[a.ID] = entry
	}
	return agents
}

/* --------------------------------------------------------------------------
   Installer bin-dir fallbacks
   -------------------------------------------------------------------------- */

// installerBinDirFallbacks maps a catalog command to the directory its official
// installer writes the binary to when it cannot symlink onto PATH, plus the
// environment variable that overrides that directory (empty when the installer
// has none). Table-driven rather than a chain of `if command == ...` branches so
// a sixth agent with the same installer shape is one row, not a new branch.
//
//   - grok:     https://x.ai/cli/install.sh writes $GROK_BIN_DIR else
//     $HOME/.grok/bin (%USERPROFILE%\.grok\bin on Windows).
//   - opencode: the official install script writes $HOME/.opencode/bin, which
//     macOS launchd/GUI-spawned agents do not inherit -- exactly the failure the
//     grok fallback exists for.
//   - muse:     https://dev.meta.ai/install.sh writes $MUSE_INSTALL_DIR else
//     $HOME/.local/bin; install.ps1 writes $MUSE_INSTALL_DIR else
//     %LOCALAPPDATA%\Programs\muse, hence the Windows-specific root.
var installerBinDirFallbacks = map[string]struct {
	EnvVar string
	Rel    []string
	// WindowsLocalAppDataRel, when set, replaces Rel on Windows and is
	// resolved under %LOCALAPPDATA% instead of the home directory.
	WindowsLocalAppDataRel []string
}{
	"grok":     {EnvVar: "GROK_BIN_DIR", Rel: []string{".grok", "bin"}},
	"opencode": {EnvVar: "", Rel: []string{".opencode", "bin"}},
	"muse":     {EnvVar: "MUSE_INSTALL_DIR", Rel: []string{".local", "bin"}, WindowsLocalAppDataRel: []string{"Programs", "muse"}},
}

// installerBinDirFor returns the installer bin dir for a command, or "" when
// the command has no known installer fallback (the common case).
func installerBinDirFor(command string) string {
	spec, ok := installerBinDirFallbacks[commandBaseName(command)]
	if !ok {
		return ""
	}
	if spec.EnvVar != "" {
		if d := strings.TrimSpace(os.Getenv(spec.EnvVar)); d != "" {
			return d
		}
	}
	if runtime.GOOS == "windows" && len(spec.WindowsLocalAppDataRel) > 0 {
		base := strings.TrimSpace(os.Getenv("LOCALAPPDATA"))
		if base == "" {
			return ""
		}
		return filepath.Join(append([]string{base}, spec.WindowsLocalAppDataRel...)...)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(append([]string{home}, spec.Rel...)...)
}

// resolveInstallerBinary returns the absolute path to `command` inside dir, or
// "" when dir is empty or holds no such executable. PATH-independent fallback
// used by both CLI detection and the native managers so a launchd/GUI-spawned
// agent process with a sparse PATH still finds the user's install.
func resolveInstallerBinary(command, dir string) string {
	if dir == "" || command == "" {
		return ""
	}
	base := commandBaseName(command)
	candidates := []string{base}
	if runtime.GOOS == "windows" {
		// The installers drop a native .exe; keep the extensionless spelling as
		// a later candidate for shim-style installs.
		candidates = []string{base + ".exe", base + ".cmd", base}
	}
	for _, name := range candidates {
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

// resolveGrokInstallerBinary returns the absolute path to a `grok` binary
// installed by the official installer, or "" when none exists. Thin wrapper
// over the generalized table above so the Grok ACP manager's existing call
// site keeps working.
func resolveGrokInstallerBinary() string {
	return resolveInstallerBinary("grok", installerBinDirFor("grok"))
}

// resolveOpenCodeInstallerBinary returns the absolute path to an `opencode`
// binary installed by the official install script, or "" when none exists.
// Used by the OpenCode native manager for the same reason the Grok one exists.
func resolveOpenCodeInstallerBinary() string {
	return resolveInstallerBinary("opencode", installerBinDirFor("opencode"))
}

/* --------------------------------------------------------------------------
   Version-probe cache
   -------------------------------------------------------------------------- */

// gatherCLIAgents runs one `<bin> --version` child per catalog entry on every
// machine-info gather AND every __cli_usage_refresh__ wake, all inside the
// single 10-second GatherCLIAgentUsageOnly context. On Windows with real-time
// AV, a cold --version on a large compiled binary runs in the hundreds of
// milliseconds, so at 5-6 agents the serialized probes consume a visible
// fraction of that budget and produce intermittent "no utilization reported"
// cards.
//
// A version string is a pure function of the binary, so the probe is cached on
// (path, mtime, size): a refresh cycle re-probes only when the binary actually
// changed (upgrade, reinstall). This is deliberately NOT the right key for
// readiness/auth probes, which change without the binary changing -- see
// cliagent_usage_opencode.go, which uses a short time-based TTL instead.
type versionProbeKey struct {
	Path    string
	ModUnix int64
	Size    int64
}

var (
	versionProbeMu    sync.Mutex
	versionProbeCache = map[versionProbeKey]string{}
	// versionProbeTransients counts consecutive transient results per binary,
	// so a transient that never clears is eventually cached as a failure.
	versionProbeTransients = map[versionProbeKey]int{}
)

// cachedProbeVersion returns `<path> --version` output, reusing a prior result
// when the binary is unchanged by (path, mtime, size). Falls through to an
// uncached probe when the binary cannot be stat'ed.
func cachedProbeVersion(path string) string {
	return cachedProbeVersionWithEnv(path, nil)
}

func cachedProbeVersionWithEnv(path string, env []string) string {
	return cachedProbeVersionOutcomeFunc(path, func() (string, versionProbeOutcome) {
		return probeVersionArgsWithEnvOutcome(path, env, "--version")
	})
}

// peekCachedProbeVersion returns a version cachedProbeVersion already recorded
// for the binary as it is now (same path, mtime, size), without spawning
// anything. ok is false when no probe of this exact binary is cached.
func peekCachedProbeVersion(path string) (string, bool) {
	v, _, ok := peekCachedProbeVersionIdentity(path)
	return v, ok
}

// peekCachedProbeVersionIdentity is peekCachedProbeVersion plus the identity
// the reading was validated against, so a caller that KEEPS the version past
// the peek can re-check later whether that exact binary is still on disk. An
// installer never participates in any of our locks, so identity is the only
// thing that survives the interval.
func peekCachedProbeVersionIdentity(path string) (string, versionProbeKey, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return "", versionProbeKey{}, false
	}
	key := versionProbeKey{Path: path, ModUnix: info.ModTime().UnixNano(), Size: info.Size()}
	versionProbeMu.Lock()
	defer versionProbeMu.Unlock()
	v, ok := versionProbeCache[key]
	return v, key, ok
}

// versionProbeIdentityCurrent reports whether the binary key was recorded for
// is still the file on disk. A zero key (no identity was ever validated) is
// not current: there is nothing to confirm.
func versionProbeIdentityCurrent(key versionProbeKey) bool {
	if key.Path == "" {
		return false
	}
	info, err := os.Stat(key.Path)
	return err == nil && info.ModTime().UnixNano() == key.ModUnix && info.Size() == key.Size
}

// cachedProbeVersionFunc is the caching half on its own, for a caller whose
// binary cannot be spawned by a plain exec.Command -- notably the Grok
// maintenance smoke on Windows, where an npm `grok.cmd` shim has to go through
// cmd.exe. The cache key and pruning rule are identical; only how the version
// is obtained differs. A string-only probe cannot say why it answered "", so
// its "" is cached as a stable failure, as it always was; a caller that can
// tell a timeout apart uses cachedProbeVersionOutcomeFunc.
func cachedProbeVersionFunc(path string, probe func() string) string {
	return cachedProbeVersionOutcomeFunc(path, func() (string, versionProbeOutcome) {
		if v := probe(); v != "" {
			return v, versionProbeOK
		}
		return "", versionProbeFailed
	})
}

// versionProbeTransientLimit is how many transient results in a row one exact
// binary (path, mtime, size) may return before its "" is cached anyway. A cold
// start clears on the next try; a start error that never clears (a binary the
// agent is genuinely denied) must not cost a child on every gather forever.
const versionProbeTransientLimit = 3

// cachedProbeVersionOutcomeFunc caches a probe's reading by (path, mtime,
// size) unless the probe reports it transient. A transient "" -- a cold binary
// right after an update timing out under an AV scan -- is returned to this
// caller and NOT remembered, so the next gather asks again instead of reading
// "" until the binary changes once more. After versionProbeTransientLimit
// transients in a row for the same key it is cached like any failure.
func cachedProbeVersionOutcomeFunc(path string, probe func() (string, versionProbeOutcome)) string {
	info, err := os.Stat(path)
	if err != nil {
		v, _ := probe()
		return v
	}
	key := versionProbeKey{Path: path, ModUnix: info.ModTime().UnixNano(), Size: info.Size()}

	versionProbeMu.Lock()
	cached, ok := versionProbeCache[key]
	versionProbeMu.Unlock()
	if ok {
		return cached
	}

	v, outcome := probe()
	// Re-stat before touching the map. A probe that raced a binary replacement
	// answers for a file that is no longer there, so neither its value nor its
	// pruning may land: storing it would key an installed-binary lookup to a
	// version that is gone, and the prune below would DELETE the entry a
	// concurrent probe of the new build had already recorded. Return the reading
	// to this caller uncached and leave the map describing only what is on disk.
	if after, err := os.Stat(path); err != nil ||
		after.ModTime().UnixNano() != key.ModUnix || after.Size() != key.Size {
		return v
	}
	versionProbeMu.Lock()
	// Drop stale entries for the same path first, since an upgrade leaves the
	// old (mtime,size) key behind and nothing else prunes these maps.
	for k := range versionProbeCache {
		if k.Path == path && k != key {
			delete(versionProbeCache, k)
		}
	}
	for k := range versionProbeTransients {
		if k.Path == path && k != key {
			delete(versionProbeTransients, k)
		}
	}
	if outcome == versionProbeTransient {
		versionProbeTransients[key]++
		if attempt := versionProbeTransients[key]; attempt < versionProbeTransientLimit {
			versionProbeMu.Unlock()
			// The binary's name only, never its path.
			fmt.Printf("%s[version-probe] version probe transient for %s (attempt %d of %d); not cached%s\n",
				colorYellow, filepath.Base(path), attempt, versionProbeTransientLimit, colorReset)
			return v
		}
	}
	delete(versionProbeTransients, key)
	// Cache negatives too: a binary that reliably fails --version would
	// otherwise re-spawn a doomed child on every single gather, which is the
	// exact cost this cache exists to remove. A reinstall changes mtime and
	// invalidates the entry.
	versionProbeCache[key] = v
	versionProbeMu.Unlock()
	return v
}

// lookupCachedProbeVersion returns the version a prior cachedProbeVersion
// recorded for the binary as it is on disk now, without spawning anything. ok
// is false when the binary cannot be stat'ed or has changed (an upgrade leaves
// a new mtime/size) since it was last probed.
func lookupCachedProbeVersion(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return "", false
	}
	key := versionProbeKey{Path: path, ModUnix: info.ModTime().UnixNano(), Size: info.Size()}
	versionProbeMu.Lock()
	defer versionProbeMu.Unlock()
	v, ok := versionProbeCache[key]
	return v, ok
}

// forgetCachedProbeVersion drops every cached reading for a path, so the next
// cachedProbeVersion* call re-probes the binary as it is now. The cache stores
// FAILURES too (a reliably dead binary must not re-spawn a doomed child on
// every gather), which is right for a version that is a pure function of the
// bytes on disk and wrong for a reading that failed for a reason the bytes do
// not explain -- a launcher that was momentarily unable to start the child.
// A caller that can tell those apart calls this to let its negative expire; see
// openCodeProbeVersion.
func forgetCachedProbeVersion(path string) {
	if path == "" {
		return
	}
	versionProbeMu.Lock()
	for k := range versionProbeCache {
		if k.Path == path {
			delete(versionProbeCache, k)
		}
	}
	for k := range versionProbeTransients {
		if k.Path == path {
			delete(versionProbeTransients, k)
		}
	}
	versionProbeMu.Unlock()
}

// resetVersionProbeCache clears the cache. Test-only seam so a case that
// rewrites a stub binary in place can assert re-probe behaviour deterministically.
func resetVersionProbeCache() {
	versionProbeMu.Lock()
	versionProbeCache = map[versionProbeKey]string{}
	versionProbeTransients = map[versionProbeKey]int{}
	versionProbeMu.Unlock()
}

// diskEntriesFromPartitions turns gopsutil partitions into wire entries. Pure
// apart from the usage func, which gatherMachineInfo passes as disk.Usage and
// tests replace. A partition whose usage cannot be read, or whose total is 0,
// is skipped; sizes and free space are rounded to one decimal GB, so a value
// under 0.05 GB is omitted from the JSON (see diskEntry).
func diskEntriesFromPartitions(parts []disk.PartitionStat, usage func(path string) (*disk.UsageStat, error)) []diskEntry {
	var out []diskEntry
	for _, p := range parts {
		u, err := usage(p.Mountpoint)
		if err != nil || u == nil || u.Total == 0 {
			continue
		}
		out = append(out, diskEntry{
			Drive:  p.Device,
			Mount:  p.Mountpoint,
			SizeGB: roundGB(u.Total),
			FreeGB: roundGB(u.Free),
		})
	}
	return out
}

func roundGB(bytes uint64) float64 {
	gb := float64(bytes) / float64(1<<30)
	// One decimal — matches the existing LLM-probe output shape.
	return float64(int(gb*10+0.5)) / 10
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// getenv is a tiny indirection so tests can override $SHELL detection
// without depending on the test runner's environment.
var getenv = os.Getenv
