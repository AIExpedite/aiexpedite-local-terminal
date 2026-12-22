// cliagent_usage_antigravity.go — Antigravity (`agy`) usage parser.
//
// Antigravity CLI stores per-user settings under
// ~/.gemini/antigravity-cli/settings.json. Quota is NOT on disk: it comes from
// the language server each `agy` run starts on loopback
// (cliagent_usage_antigravity_quota.go), which we read when one is up and cache
// for the gaps in between.
package main

import (
	"context"
	"path/filepath"
	"time"
)

type antigravityUsageParser struct{}

func (antigravityUsageParser) Provider() string { return "antigravity" }

type antigravityConfig struct {
	Account string `json:"account"`
	Email   string `json:"email"`
	Plan    string `json:"plan"`
	Tier    string `json:"tier"`
}

// antigravityUsageParser performs bounded network I/O during a refresh (the
// loopback quota request below), so it MUST satisfy cliAgentUsageContextParser:
// the assertion selects ParseContext through a silent type assertion in
// runProviderParseSafely, and implementing it is also what earns Antigravity a
// reserve in cliAgentUsageGatherReserve. Drop it and the quota request goes back
// to its own 2s clock, free to run past the gather deadline an earlier model
// probe left near expiry — Antigravity's result then discarded and every
// provider behind it reported canceled (Codex round 23 on #147).
var _ cliAgentUsageContextParser = antigravityUsageParser{}

// Parse keeps the small contract for callers without a gather; they keep the
// full quota timeout.
func (p antigravityUsageParser) Parse(home string, detected detectedCLIAgent, now time.Time) (*cliAgentUsage, bool) {
	return p.ParseContext(context.Background(), home, detected, now)
}

// ParseContext is the gather's entry point: the quota request derives its
// deadline from the caller's context (the earlier one wins).
func (p antigravityUsageParser) ParseContext(ctx context.Context, home string, detected detectedCLIAgent, now time.Time) (*cliAgentUsage, bool) {
	base := expandHome(home, filepath.Join(".gemini", "antigravity-cli"))
	if base == "" {
		return nil, false
	}

	usage := &cliAgentUsage{
		Provider:    p.Provider(),
		Name:        firstNonEmpty(detected.Name, "Antigravity"),
		Version:     detected.Version,
		Path:        detected.Path,
		DataSource:  "~/.gemini/antigravity-cli",
		CollectedAt: now.UTC().Format(time.RFC3339),
	}

	legacyBase := expandHome(home, ".agy")
	// Probe order is single-sourced with the run-scoped capture poller so the two
	// can never disagree about which install tree holds the live server's logs.
	quotaBases := antigravityQuotaBases(home)

	cfg := antigravityConfig{}
	if readJSONFile(expandHome(base, "settings.json"), &cfg) {
		usage.Account = firstNonEmpty(cfg.Email, cfg.Account)
		usage.Plan = firstNonEmpty(cfg.Plan, cfg.Tier)
	} else if readJSONFile(expandHome(legacyBase, "config.json"), &cfg) {
		usage.DataSource = "~/.agy"
		usage.Account = firstNonEmpty(cfg.Email, cfg.Account)
		usage.Plan = firstNonEmpty(cfg.Plan, cfg.Tier)
	}
	// Antigravity keeps its renewable session in the OS keyring and does not
	// publish a durable session deadline. Do not reinterpret an access token or
	// the settings-file mtime as login expiration.
	usage.LoginExpirationState = loginExpirationNotReported

	// A live language server knows the account it is signed in as; settings.json
	// usually does not. Prefer the server's identity so the fingerprint that
	// scopes the cache is the same one the quota was captured under.
	if ctx == nil {
		ctx = context.Background()
	}
	quotaCtx, cancel := context.WithTimeout(ctx, antigravityQuotaTimeout)
	defer cancel()
	var fresh antigravityQuotaSnapshot
	var gotFresh bool
	// A build known to refuse loopback reads (cliagent_usage_antigravity_gate.go)
	// gets no port discovery and no loopback fetch.
	gate, gatedBuild := antigravityQuotaGateFor(detected.Version, now)
	// gatedNow: a live server answered this gather with the CSRF refusal — the
	// one case where "no fresh reading" is a fact about the build rather than
	// about timing.
	gatedNow := false
	if !gatedBuild {
		for _, quotaBase := range quotaBases {
			var baseGated bool
			fresh, gotFresh, baseGated = fetchAntigravityQuotaDetailed(quotaCtx, quotaBase, now)
			gatedNow = gatedNow || baseGated
			if gotFresh {
				break
			}
		}
	}
	// The newest OWE-READY run across every base (a legacy ~/.agy run must not
	// look invisible because the modern tree holds older logs): a finished
	// foreign run no reading covers yet, as the log index classifies it
	// (cliagent_usage_antigravity_log_index.go). The agent's own `agy`
	// children, managed runs and runs still going never count — the newest log
	// by mtime did, which is how every `agy models` probe owed a refresh. A
	// floor whose run's exit the index PROVED is nudged without the minute's
	// settle guard (nudgeAntigravityUsageRefreshFloor).
	owed := antigravityNewestOwedFloor(quotaBases, now)
	owedLog := owed.At
	// While the agent's own `agy` child is running, a log it is still writing
	// cannot be classified yet: neither the diagnostic nor the nudge acts.
	ownChildRunning := antigravityOwnChildRunning()
	if gatedNow {
		noteAntigravityQuotaGate(detected.Version, now)
		gate, gatedBuild = antigravityQuotaGateFor(detected.Version, now)
	}
	// A live reading may ONLY be published under an identity the server itself
	// reported. settings.json can hold an account from a previous login, so
	// falling back to it here would publish the current server's quota under the
	// old account — the fingerprint that dedups this snapshot across devices —
	// and a transient GetUserStatus failure is enough to trigger it. When the
	// server answers quota but not identity, the entry goes out unattributed:
	// gatherCLIAgentUsage then scopes it to this device, which is exactly what
	// "we don't know whose quota this is" should look like.
	if gotFresh {
		usage.Account = fresh.Account
		usage.Plan = fresh.Plan
	}
	usage.AccountFingerprint = fingerprintAccount(p.Provider(), usage.Account)

	snap := fresh
	if gotFresh {
		snap.AccountFingerprint = usage.AccountFingerprint
		// An unattributable reading is still worth DISPLAYING — it came from the
		// server about to run the work — but caching it would let an unscoped
		// snapshot be replayed under a later account.
		//
		// IfNewer, not the plain save: a capture poller may be mid-flight against
		// the same live server, and whichever of the two started first must not
		// be able to age the card backwards by finishing last.
		if usage.AccountFingerprint != "" {
			saveAntigravityQuotaSnapshotIfNewer(snap)
		}
	} else if cached, ok := loadAntigravityQuotaSnapshot(usage.AccountFingerprint); ok {
		// No `agy` running right now. Replay the last reading with its ORIGINAL
		// observation time so the card ages it honestly instead of presenting a
		// day-old pool as current.
		snap = cached
	} else if cached, ok := loadAntigravityQuotaSnapshotByProducer(); ok &&
		(usage.AccountFingerprint == "" || antigravityProducerAttests(cached, time.Now())) {
		// settings.json names nobody — the usual case, since the account lives in
		// the OS keyring. Replay under the identity that PRODUCED the reading
		// rather than dropping it: there is no current identity for it to
		// conflict with, and the card then names the account the quota belongs
		// to instead of implying it is whoever is signed in now.
		//
		// A probe that read the cached reading itself outranks settings.json:
		// its server (or the stored login, for a Code Assist read) named the
		// account it is signed into, which may be a newer login than the one
		// settings.json still records. Only the reading that probe's own
		// account produced is replayed.
		snap = cached
		usage.Account = cached.Account
		usage.Plan = firstNonEmpty(cached.Plan, usage.Plan)
		usage.AccountFingerprint = cached.AccountFingerprint
	}

	// The run-completion refresh debt (cliagent_usage_antigravity_freshness.go):
	// pending says a finished `agy` run is still waiting for a reading, notice
	// is the wording for the cases the gate banner below does not already own.
	freshnessNotice, freshnessPending := antigravityFreshnessNotice(snap.ObservedAt, now)

	if gotFresh {
		// A reading from a live server: whatever refused earlier no longer
		// applies to this build.
		clearAntigravityQuotaGate()
		gatedBuild = false
	}
	switch {
	case gatedBuild && antigravityGateOutranksReading(gate, snap.ObservedAt):
		// The installed build refuses loopback reads and nothing newer has
		// come from Google either. Say so on the card rather than striping
		// the bars with no reason, and do not report the missed run as a
		// capture defect — nothing could have captured it.
		usage.Notice = antigravityGateNotice(firstNonEmpty(detected.Version, gate.Version), snap.ObservedAt)
		usage.NoticeSeverity = "warning"
	case gatedBuild:
		// Gated locally, but the Code Assist route has supplied a reading
		// since: the card shows that reading with its age, and a run not
		// captured by the (refused) poller is not a defect to log. A debt that
		// has since run out of ways to be paid still says why — this is the
		// only arm a gated build with a since-landed reading ever reaches.
		if freshnessNotice != "" {
			usage.Notice = freshnessNotice
			usage.NoticeSeverity = "warning"
		}
	case !gotFresh && freshnessNotice != "":
		// A finished run owes a refresh that every bounded attempt failed to
		// pay (no login stored, an expired one, or the Code Assist route kept
		// failing). The gate arms above keep precedence, so one banner is only
		// ever worded by one source.
		usage.Notice = freshnessNotice
		usage.NoticeSeverity = "warning"
	case !gotFresh && !freshnessPending && !ownChildRunning:
		// Replaying. If the log index shows a foreign run finished after this
		// reading was taken, that run's quota was never captured — say so, once,
		// so the next maintenance pass can tell an unrecognised transport from a
		// server that refused to attribute its reading. Skipped while a debt is
		// pending: the debt is the better signal for the same run, and the pair
		// would double-report it.
		antigravityMissedRun(snap.ObservedAt, owedLog, len(quotaBases))
	}
	if !gotFresh && !ownChildRunning {
		// The same evidence, acted on: a due retry, or an owe-ready run newer
		// than the replayed reading, arms the bounded refresh so the next gather replays
		// a reading taken after that run (cliagent_usage_antigravity_refresh_schedule.go).
		//
		// A gated build is also nudged by AGE: nothing else reads Google
		// between its runs, so a reading older than
		// antigravityGatedReadingMaxAge owes one read too. And any build
		// replaying a reading an older schema wrote owes one read, so a bucket
		// that schema charted though Google disabled it stops being replayed.
		observedMs := antigravitySnapshotObservedMs(snap)
		floor := owed
		if gatedBuild {
			floor = antigravityAgedReadingFloor(now, observedMs, owed)
		}
		floor = antigravityOutdatedSchemaFloor(now, snap, floor)
		nudgeAntigravityUsageRefreshFloor(now, observedMs, floor)
	}

	usage.Metrics = antigravityQuotaMetrics(snap, now)
	if len(usage.Metrics) == 0 {
		// Never observed on this machine (no session since install, or a plan
		// with no metered pool), or every bucket the reading holds is disabled.
		// Keep placeholder rows so the agent still shows up as "limits exist,
		// values unobservable".
		usage.Metrics = []cliAgentUsageMetric{
			{Kind: limitKindSession, Label: "5-hour session window", Unit: "%", Unknown: true},
			{Kind: limitKindWeekly, Label: "Weekly quota", Unit: "%", Unknown: true},
		}
	}
	return usage, true
}

// currentAntigravityAccountFingerprint is the account ParseContext names when
// no language server is up to name one.
func currentAntigravityAccountFingerprint(home string) string {
	var cfg antigravityConfig
	if !readJSONFile(expandHome(home, filepath.Join(".gemini", "antigravity-cli", "settings.json")), &cfg) {
		readJSONFile(expandHome(home, filepath.Join(".agy", "config.json")), &cfg)
	}
	fingerprint := fingerprintAccount("antigravity", firstNonEmpty(cfg.Email, cfg.Account))
	if cached, ok := loadAntigravityQuotaSnapshotByProducer(); ok &&
		(fingerprint == "" || antigravityProducerAttests(cached, time.Now())) {
		return cached.AccountFingerprint
	}
	return fingerprint
}
