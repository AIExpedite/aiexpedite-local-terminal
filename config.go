// File: config.go
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
)

// configPersistenceMu is the single writer lock for the live Config and its
// on-disk representation. Every mutation that is persisted must hold this
// lock from before changing memory until after the atomic file replacement,
// otherwise concurrent registration, tray, and updater saves can lose fields.
var configPersistenceMu sync.Mutex

// Indirected for failure-path tests. Production always uses the platform's
// atomic same-directory replacement primitive.
var configAtomicReplace = atomicReplaceConfigFile

// Config holds configuration for the agent, loaded from a JSON file.
type Config struct {
	/* ─── Pub/Sub integration ───────────────────────── */
	ProjectID            string `json:"project_id,omitempty"`
	CommandsSubscription string `json:"commands_subscription,omitempty"`
	ResultsTopic         string `json:"results_topic,omitempty"`

	/* ─── (optional) legacy relay mode ──────────────── */
	RelayURL string `json:"relay_url,omitempty"`
	JWT      string `json:"jwt,omitempty"`

	/* ─── mTLS (relay mode) ─────────────────────────── */
	CertFile string `json:"cert_file,omitempty"`
	KeyFile  string `json:"key_file,omitempty"`
	CAFile   string `json:"ca_file,omitempty"`

	/* ─── Local ttyd ────────────────────────────────── */
	LocalTtydPort int `json:"local_ttyd_port,omitempty"` // 0 = this channel's default (local_ports.go)

	// AutoUpdate is the "Automatically update" tray preference. It is a
	// *bool (not a plain bool) tagged WITHOUT omitempty so the value is
	// always written explicitly from this version onward — that is the only
	// way to distinguish "legacy config that predates this feature" (field
	// absent → JSON null after unmarshal → nil pointer) from a user who
	// deliberately turned auto-update off (explicit false). The old plain
	// `bool` + `omitempty` collapsed those two cases, so a legacy hand-edited
	// `auto_update: false` cannot be recovered; every legacy config is
	// therefore treated as enabled (see LoadConfig). Once this version writes
	// the field, a later "unset" can only mean a replaced/rolled-back file.
	//
	// Runtime reads on the Pub/Sub / auto-update goroutines MUST go through
	// IsAutoUpdate() — the tray goroutine writes the toggle while other
	// goroutines read it, so a direct pointer deref there is a data race.
	// autoUpdateRuntime below is the synchronised mirror kept in lockstep by
	// LoadConfig and SetAutoUpdate, mirroring the AllowAllCommands pattern.
	AutoUpdate        *bool       `json:"auto_update"`
	autoUpdateRuntime atomic.Bool // synchronised mirror of *AutoUpdate

	/* ─── File Upload (GCS) ─────────────────────────── */
	StorageBucket    string `json:"storage_bucket,omitempty"`     // Firebase bucket name
	EnableFileUpload bool   `json:"enable_file_upload,omitempty"` // Feature flag

	/* ─── Command Security (Allow List) ────────────── */
	EnableAllowList       bool   `json:"enable_allow_list"`         // Enable command validation (default: true)
	AllowListPath         string `json:"allow_list_path,omitempty"` // Custom path to allow list file (optional)
	ApprovalTimeoutSec    int    `json:"approval_timeout_sec"`      // Seconds before dialog auto-closes (default: 60)
	ApprovalTimeoutAction string `json:"approval_timeout_action"`   // "deny" or "allow" on timeout (default: "deny")
	LogDeniedCommands     bool   `json:"log_denied_commands"`       // Log denied commands for audit (default: true)
	// AllowAllCommands, when true, bypasses every allow-list check and
	// approval dialog — the agent will execute ANY incoming command
	// without prompting. This is a hard security-posture override; the
	// tray toggle requires a confirmation on enable and emits a
	// security-log event so accidental activation is loud.
	//
	// The persisted bool is the canonical on-disk value, but runtime
	// reads on the Pub/Sub goroutine MUST go through IsAllowAllCommands()
	// because the tray-menu goroutine in main.go writes the toggle while
	// Receive callbacks read it for every inbound command — a direct
	// bool access there is a data race (go test -race). The unexported
	// allowAllRuntime atomic.Bool below is the synchronised mirror;
	// LoadConfig and SetAllowAllCommands keep the two in lockstep.
	AllowAllCommands bool        `json:"allow_all_commands,omitempty"`
	allowAllRuntime  atomic.Bool // synchronised mirror of AllowAllCommands

	/* ─── Command Signature Verification ────────────── */
	AgentID       string `json:"agent_id,omitempty"`       // Unique agent identifier for signature verification
	CommandSecret string `json:"command_secret,omitempty"` // HMAC secret for command signature verification

	/* ─── Device Registration ───────────────────────── */
	UserID           string `json:"user_id,omitempty"`           // User ID from registration
	DeviceName       string `json:"device_name,omitempty"`       // Human-readable device name
	RegisteredAt     string `json:"registered_at,omitempty"`     // ISO timestamp of registration
	WorkingDirectory string `json:"working_directory,omitempty"` // Default working directory for commands

	/* ─── Update Preferences ───────────────────────── */
	SkippedVersion string `json:"skipped_version,omitempty"` // Version user chose to skip (won't prompt again)

	/* ─── Auto-update attempt bookkeeping (crash recovery) ─── */
	// When the automatic path is about to install, it records the in-flight
	// attempt id + target version here and Save()s. The installed replacement
	// sets PendingUpdateApplied on its first launch, so a downloaded temporary
	// binary that falls back after a failed copy cannot be mistaken for a
	// durable install merely because it embeds the target Version. Cleared only
	// after service reconciliation succeeds. See resolveInterruptedAttempt.
	PendingUpdateAttemptID string `json:"pending_update_attempt_id,omitempty"`
	PendingUpdateVersion   string `json:"pending_update_version,omitempty"`
	PendingUpdateApplied   bool   `json:"pending_update_applied,omitempty"`

	/* ─── Performance Tuning ─────────────────────────── */
	MaxOutstandingMessages int `json:"max_outstanding_messages,omitempty"` // Parallel message processing (default: 5)
	RateLimitPerSecond     int `json:"rate_limit_per_second,omitempty"`    // Commands per second per user (default: 10)
	RateLimitBurst         int `json:"rate_limit_burst,omitempty"`         // Burst allowance (default: 20)

	/* ─── Workload Identity Federation (GCP Auth) ───── */
	TokenEndpoint     string `json:"token_endpoint,omitempty"`      // Backend URL for OIDC token exchange
	WIFAudience       string `json:"wif_audience,omitempty"`        // GCP Workload Identity Pool audience
	WIFServiceAccount string `json:"wif_service_account,omitempty"` // GCP service account to impersonate

	/* ─── Debug Mode ─────────────────────────────────── */
	DebugMode bool `json:"debug_mode,omitempty"` // Show detailed command/response info

	/* ─── Offline Mode ───────────────────────────────── */
	// OfflineMode persists the user's "Disconnect from cloud" toggle across
	// restarts. When true, StartAgent bypasses the Pub/Sub loop so the agent
	// stays local-only until the user reconnects from the tray menu.
	OfflineMode bool `json:"offline_mode,omitempty"`

	/* ─── Grok ACP — API-key fallback ────────────────── */
	// EnableGrokAPIKeyFallback gates xAI Grok's API-key auth path. When
	// false (default), the Grok ACP manager strips XAI_API_KEY from the
	// child env AND any `--api-key*` / `--auth*` args from the spawn argv —
	// so the orchestrator's ACP authenticate flow can only resolve via the
	// local `grok login` cached token. Set to true on hosts where the user
	// has explicitly opted into API-key billing for this agent.
	EnableGrokAPIKeyFallback bool `json:"enable_grok_api_key_fallback,omitempty"`

	/* ─── Grok ACP — always-approve gate ─────────────── */
	// EnableGrokAlwaysApprove gates Grok's autonomous-tool-execution flags.
	// When false (default), the Grok ACP manager strips `--always-approve`
	// / `--auto-approve` (and equivalent `-c approval.mode=always|auto` /
	// `-c tools.always_approve=true` / `-c tools.auto_approve=true` config
	// overrides) from the spawn argv — so a signed `grok_acp_start` cannot
	// enable autonomous tool execution without an explicit per-workspace
	// opt-in. The feature brief makes approval behaviour conservative by
	// default; flip this only on workspaces where the user has actively
	// chosen to skip per-tool permission prompts.
	EnableGrokAlwaysApprove bool `json:"enable_grok_always_approve,omitempty"`

	/* ─── Coding agent permission modes — the local OK ─ */
	// AllowRemotePermissionModes is the person's "Allow AI Expedite to set
	// permission modes" tray setting (permission_modes.go). ON by default
	// (owner decision 2026-12-02: every computer starts permissive and the
	// person locks down per agent on the web, or all at once here). When on,
	// the web Settings' level applies as signed. When the person turns it
	// off, every coding agent a person drives (chat, voice) asks before it
	// acts, whatever the web says; unattended runs keep running.
	//
	// A pointer so an absent field (a config written before the default
	// changed, which omitted `false`) reads as the default, ON; LoadConfig
	// fills it. An explicit `false` is the person's lock-down and is kept.
	//
	// Runtime reads on the Pub/Sub goroutines MUST go through
	// IsRemotePermissionModesAllowed(): the tray goroutine writes it.
	AllowRemotePermissionModes *bool       `json:"allow_remote_permission_modes"`
	remotePermissionModes      atomic.Bool // synchronised mirror of AllowRemotePermissionModes

	/* ─── Claude Code status-line hook ───────────────── */
	// DisableClaudeStatusLineHook opts out of wiring Claude Code's `statusLine`
	// setting to our hook (the side channel that keeps the CLI Agents tab's
	// rate-limit metrics fresh from interactive usage). Off by default — the
	// hook installs on startup, preserving any existing status line by chaining.
	DisableClaudeStatusLineHook bool `json:"disable_claude_status_line_hook,omitempty"`

	/* ─── Claude Code utilization probe ──────────────── */
	// DisableClaudeUsageProbe opts out of the bounded utilization probe that
	// reads the account's real 5-hour / weekly percentages after a Claude run
	// (cliagent_usage_claudecode_probe.go). Off by default — without it a device
	// that only runs headless Claude sessions never records a fresh numeric
	// reading, because the stream emits usage-less heartbeats and the status-line
	// hook fires only on interactive renders. Set it when the outbound call to
	// Anthropic's OAuth usage endpoint is unwanted; the card then falls back to
	// whatever the stream / status-line capture last observed.
	DisableClaudeUsageProbe bool `json:"disable_claude_usage_probe,omitempty"`

	/* ─── CLI-agent catalog ───────────────────────────── */
	// CliAgentCatalog is the backend-provided projection of the Firestore
	// cliAgent collection. When present it replaces the built-in fallback list
	// for detection and utilization, allowing new CLI agents to appear without
	// a local terminal code change.
	CliAgentCatalog   []cliAgentCatalogEntry `json:"-"`
	cliAgentCatalogMu sync.RWMutex

	/* ─── Setup-tool catalog ──────────────────────────── */
	// SetupToolCatalog is the backend-provided list of tool detect probes
	// (`setupToolCatalog` in the /auth/token response) the machine-info gather
	// reports under tools[id] (setup_tool_catalog.go). Persisted so the probes
	// run from the first gather after a restart. Written only under the config
	// persistence lock (MutateAndSave); readers use activeSetupToolCatalog.
	SetupToolCatalog []setupToolCatalogEntry `json:"setupToolCatalog,omitempty"`
}

/* -------------------------------------------------------------------------- */

type configJSON Config

func (cfg *Config) MarshalJSON() ([]byte, error) {
	type configWithCatalog struct {
		*configJSON
		CliAgentCatalog *[]cliAgentCatalogEntry `json:"cliAgentCatalog,omitempty"`
	}

	out := configWithCatalog{configJSON: (*configJSON)(cfg)}
	if catalog := cfg.cliAgentCatalogSnapshot(); catalog != nil {
		out.CliAgentCatalog = &catalog
	}
	return json.Marshal(out)
}

func (cfg *Config) UnmarshalJSON(data []byte) error {
	type configWithCatalog struct {
		*configJSON
		CliAgentCatalog *[]cliAgentCatalogEntry `json:"cliAgentCatalog"`
	}

	in := configWithCatalog{configJSON: (*configJSON)(cfg)}
	if err := json.Unmarshal(data, &in); err != nil {
		return err
	}
	cfg.cliAgentCatalogMu.Lock()
	if in.CliAgentCatalog != nil {
		cfg.CliAgentCatalog = cloneCLIAgentCatalog(*in.CliAgentCatalog)
	} else {
		cfg.CliAgentCatalog = nil
	}
	cfg.cliAgentCatalogMu.Unlock()
	return nil
}

func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := &Config{}
	if err := json.Unmarshal(b, cfg); err != nil {
		return nil, err
	}
	// SkippedVersion is compared against live semver from GitHub. If the
	// on-disk value is not a well-formed semver (stale from a malformed
	// release body, hand-edited, or corrupted) it would silently suppress
	// all future update prompts because the `==` check would only match an
	// equally malformed remote value. Clear it so the user is re-prompted
	// the next time a real update is available.
	if cfg.SkippedVersion != "" && !isValidSemver(cfg.SkippedVersion) {
		cfg.SkippedVersion = ""
	}
	SetCLIAgentCatalog(cfg.cliAgentCatalogSnapshot())
	SetSetupToolCatalog(cfg.SetupToolCatalog)
	// Mirror the persisted AllowAllCommands bool into the atomic so the
	// first Pub/Sub Receive callback (which reads via IsAllowAllCommands)
	// sees the same value the user toggled in a previous session.
	cfg.allowAllRuntime.Store(cfg.AllowAllCommands)
	if cfg.AllowRemotePermissionModes == nil {
		allowed := true
		cfg.AllowRemotePermissionModes = &allowed
	}
	cfg.remotePermissionModes.Store(*cfg.AllowRemotePermissionModes)

	// Auto-update preference: a nil pointer means the field was absent — a
	// config written by a version that predates this feature. We cannot tell
	// a legacy hand-edited opt-out apart from absence (the old format omitted
	// the field when false), so absence is treated as ENABLED, matching the
	// default-on product decision. Rewrite the file so the value becomes
	// explicit from now on; a best-effort failure here is harmless (the
	// runtime mirror below still reflects the intended value, and the next
	// successful Save persists it).
	if cfg.AutoUpdate == nil {
		enabled := true
		cfg.AutoUpdate = &enabled
		if err := cfg.Save(path); err != nil {
			// Non-fatal: the in-memory value is authoritative for this run.
			_ = err
		}
	}
	cfg.autoUpdateRuntime.Store(*cfg.AutoUpdate)

	// A non-prod config still on the old shared ttyd port was written by an
	// older DefaultConfig(), not chosen by the user; move it to the channel's
	// own port so it stops fighting the prod agent for 7681. Persist so the
	// tray's Open Terminal link and the next load agree; a failed save only
	// costs a repeat migration next start.
	if port, migrated := migrateLegacyTtydPort(EnvName, cfg.LocalTtydPort); migrated {
		fmt.Printf("[config] local_ttyd_port %d is the shared legacy default; using %d for the %s channel\n",
			cfg.LocalTtydPort, port, EnvName)
		cfg.LocalTtydPort = port
		if err := cfg.Save(path); err != nil {
			_ = err
		}
	}
	return cfg, nil
}

func (cfg *Config) UpdateCLIAgentCatalog(entries []cliAgentCatalogEntry) bool {
	if entries == nil {
		return false
	}
	normalized := normalizeCLIAgentCatalog(entries)

	cfg.cliAgentCatalogMu.Lock()
	changed := !reflect.DeepEqual(cfg.CliAgentCatalog, normalized)
	cfg.CliAgentCatalog = cloneCLIAgentCatalog(normalized)
	cfg.cliAgentCatalogMu.Unlock()

	SetCLIAgentCatalog(normalized)
	return changed
}

func (cfg *Config) cliAgentCatalogSnapshot() []cliAgentCatalogEntry {
	cfg.cliAgentCatalogMu.RLock()
	defer cfg.cliAgentCatalogMu.RUnlock()
	return cloneCLIAgentCatalog(cfg.CliAgentCatalog)
}

// IsAllowAllCommands returns the live AllowAllCommands flag using an
// atomic load. Pub/Sub Receive callbacks MUST call this rather than
// reading cfg.AllowAllCommands directly — the tray-menu goroutine in
// main.go writes the toggle, so unsynchronised reads from a different
// goroutine are a data race.
func (cfg *Config) IsAllowAllCommands() bool {
	return cfg.allowAllRuntime.Load()
}

// SetAllowAllCommands publishes a new AllowAllCommands value to
// concurrent readers AND keeps the persisted bool in sync so the next
// Save() writes the right thing. Call this from the tray goroutine
// AFTER a successful cfg.Save() so disk and in-memory state remain
// consistent on a failing write.
func (cfg *Config) SetAllowAllCommands(v bool) {
	cfg.AllowAllCommands = v
	cfg.allowAllRuntime.Store(v)
}

// IsRemotePermissionModesAllowed returns the live "Allow AI Expedite to set
// permission modes" setting (an atomic load: the tray goroutine writes it).
// LoadConfig and SetRemotePermissionModesAllowed keep it in step with the
// persisted field, mirroring IsAllowAllCommands.
func (cfg *Config) IsRemotePermissionModesAllowed() bool {
	if cfg == nil {
		return false
	}
	return cfg.remotePermissionModes.Load()
}

// SetRemotePermissionModesAllowed publishes a new value to concurrent readers
// and keeps the persisted field in sync for the next Save(). Call inside the
// MutateAndSave that persists it.
func (cfg *Config) SetRemotePermissionModesAllowed(v bool) {
	cfg.AllowRemotePermissionModes = &v
	cfg.remotePermissionModes.Store(v)
}

// IsAutoUpdate returns the live "Automatically update" preference using an
// atomic load. The auto-update scheduler and any goroutine other than the
// tray writer MUST call this rather than dereferencing cfg.AutoUpdate
// directly — the tray-menu goroutine writes the toggle, so an unsynchronised
// read from a different goroutine is a data race (go test -race).
func (cfg *Config) IsAutoUpdate() bool {
	return cfg.autoUpdateRuntime.Load()
}

// SetAutoUpdate publishes a new auto-update value to concurrent readers AND
// keeps the persisted pointer in sync so the next Save() writes the right
// thing. Call from the tray goroutine AFTER a successful cfg.Save() so disk
// and in-memory state stay consistent on a failing write — mirroring
// SetAllowAllCommands.
func (cfg *Config) SetAutoUpdate(v bool) {
	if cfg.AutoUpdate == nil {
		cfg.AutoUpdate = new(bool)
	}
	*cfg.AutoUpdate = v
	cfg.autoUpdateRuntime.Store(v)
}

// SetAndSaveAutoUpdate updates the persisted and runtime preference as one
// operation. If writing fails, both in-memory representations return to the
// last successfully persisted value.
func (cfg *Config) SetAndSaveAutoUpdate(v bool, path string) error {
	configPersistenceMu.Lock()
	defer configPersistenceMu.Unlock()
	previous := cfg.IsAutoUpdate()
	if cfg.AutoUpdate == nil {
		cfg.AutoUpdate = new(bool)
	}
	*cfg.AutoUpdate = v
	if err := cfg.saveLocked(path); err != nil {
		*cfg.AutoUpdate = previous
		return err
	}
	cfg.autoUpdateRuntime.Store(v)
	return nil
}

func (cfg *Config) Save(path string) error {
	configPersistenceMu.Lock()
	defer configPersistenceMu.Unlock()
	return cfg.saveLocked(path)
}

// MutateAndSave serializes an in-memory config mutation with its durable
// write. Callers must put every field change that belongs to the save inside
// mutate; Save alone cannot protect a mutation performed before it acquires
// the writer lock.
func (cfg *Config) MutateAndSave(path string, mutate func()) error {
	configPersistenceMu.Lock()
	defer configPersistenceMu.Unlock()
	mutate()
	return cfg.saveLocked(path)
}

// MutateAndSaveRollback is MutateAndSave with an in-memory rollback that runs
// under the same lock when persistence fails. This prevents another writer
// from observing or saving a mutation that never became durable.
func (cfg *Config) MutateAndSaveRollback(path string, mutate, rollback func()) error {
	configPersistenceMu.Lock()
	defer configPersistenceMu.Unlock()
	mutate()
	if err := cfg.saveLocked(path); err != nil {
		rollback()
		return err
	}
	return nil
}

// usageHintCredentials reads the live agent id and command secret under the
// writer lock, so the usage propagator (cliagent_usage_propagate.go) picks up a
// rotated secret or a fresh registration on its next send and never reads a
// half-written pair.
func (cfg *Config) usageHintCredentials() (agentID, secret string) {
	configPersistenceMu.Lock()
	defer configPersistenceMu.Unlock()
	return cfg.AgentID, cfg.CommandSecret
}

// WithPersistenceLock provides a consistent snapshot for updater bookkeeping
// reads that must not interleave with another config mutation.
func (cfg *Config) WithPersistenceLock(read func()) {
	configPersistenceMu.Lock()
	defer configPersistenceMu.Unlock()
	read()
}

func (cfg *Config) saveLocked(path string) error {
	b, err := json.MarshalIndent(cfg, "", "    ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return configAtomicReplace(tmpPath, path)
}

// IsRegistered returns true if the device has been registered with the backend.
func (cfg *Config) IsRegistered() bool {
	return cfg.AgentID != "" && cfg.CommandSecret != ""
}

func DefaultConfig() *Config {
	// Get user home directory for default working directory
	homeDir, _ := os.UserHomeDir()

	// "Automatically update" defaults ON. Uses a local so the *bool field holds
	// an explicit value (a fresh install writes the preference explicitly).
	autoUpdateDefault := true

	cfg := &Config{
		ProjectID:            "", // MUST be filled by the user for Pub/Sub mode
		CommandsSubscription: "terminal-commands-sub",
		ResultsTopic:         "terminal-results",

		LocalTtydPort: defaultTtydPortFor(EnvName),
		AutoUpdate:    &autoUpdateDefault, // "Automatically update" is enabled by default

		// File upload defaults
		StorageBucket:    "aix-core-dev-app-s1e4.firebasestorage.app",
		EnableFileUpload: true,

		// Command security defaults
		EnableAllowList:       true,   // Security enabled by default
		ApprovalTimeoutSec:    60,     // 60 second timeout for approval dialog
		ApprovalTimeoutAction: "deny", // Deny on timeout (safer default)
		LogDeniedCommands:     true,   // Log all denied commands for audit

		// Signature verification defaults (empty = disabled until agent is registered)
		AgentID:       "",
		CommandSecret: "",

		// Working directory defaults to user home
		WorkingDirectory: homeDir,

		// Performance tuning defaults
		MaxOutstandingMessages: 5,  // Process 5 messages in parallel
		RateLimitPerSecond:     10, // 10 commands/second per user
		RateLimitBurst:         20, // Burst of 20

		// Offline mode defaults to false (connected to cloud)
		OfflineMode: false,
	}
	// Keep the runtime mirror in lockstep with the default preference so a
	// DefaultConfig() used without a subsequent LoadConfig (fresh install,
	// tests) still reports auto-update enabled via IsAutoUpdate().
	cfg.autoUpdateRuntime.Store(cfg.AutoUpdate != nil && *cfg.AutoUpdate)
	// Same for "Allow AI Expedite to set permission modes" (on by default):
	// sets the persisted value and its runtime mirror.
	cfg.SetRemotePermissionModesAllowed(true)
	return cfg
}

// Validate makes sure *one* transport (Pub/Sub or relay) is configured.
func (cfg *Config) Validate() error {
	pubsubConfigured := cfg.ProjectID != "" &&
		cfg.CommandsSubscription != "" &&
		cfg.ResultsTopic != ""

	relayConfigured := cfg.RelayURL != ""

	switch {
	case pubsubConfigured && relayConfigured:
		return errors.New("both Pub/Sub and Relay are configured – choose one")
	case !pubsubConfigured && !relayConfigured:
		return errors.New("neither Pub/Sub nor Relay is configured")
	case pubsubConfigured:
		return nil // good
	default: // relayConfigured only
		if cfg.JWT == "" {
			return errors.New("relay_url set but jwt missing")
		}
		return nil
	}
}
