// cliagent_usage_antigravity_redaction_test.go — the decoded script never
// escapes the classifier.
//
// Classifying a Windows execute now DECODES the command's payload, which is a
// user's prompt and may carry credentials, tokens and file contents. The only
// thing that may leave cliagent_usage_antigravity_command.go is a bool: no log
// line, no cache field, no published usage entry, whether the payload matched
// or not. A leak here would be worse than the staleness this feature fixes —
// the agent log is uploaded with diagnostics and the cache is read by the
// signed usage refresh.
package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

// helperSecretScript is a payload of exactly the shape the smoke sends, with
// two distinct secrets: one in an argument, one in the prompt body.
const helperSecretScriptSecret = "sk-live-DO-NOT-LEAK-0987654321"
const helperSecretScriptToken = "ghp-DO-NOT-LEAK-abcdefghij"

func helperSecretScript(program string) string {
	return `Set-Location C:\tmp; & '` + program + `' --api-key ` + helperSecretScriptSecret +
		` -p "deploy with token ` + helperSecretScriptToken + `"`
}

// The matching case: the payload really does spawn agy, so it IS decoded, IS
// classified, and a capture IS armed — and still nothing of it is written
// anywhere.
func TestAntigravityClassify_MatchingPayloadNeverEscapes(t *testing.T) {
	home, cache := helperIsolateAntigravityCapture(t, "20ms")
	base := filepath.Join(home, ".gemini", "antigravity-cli")
	helperStartCaptureServer(t, base, helperQuotaJSON, helperStatusJSON)

	args := []string{"-NoProfile", "-NonInteractive", "-EncodedCommand",
		encodeForPowerShell(helperSecretScript(`C:\t\agy.cmd`))}

	logged := captureStdout(t, func() {
		if !commandRunsAntigravity("powershell.exe", args) {
			t.Error("a wrapped agy payload must classify as a spawn")
		}
		release := armAntigravityCaptureForCommand("windows execute", "powershell.exe", args).Finish
		helperAwaitSnapshot(t, cache, time.Time{}, "a capture under the wrapped payload")
		helperStopCapture(t, release)
	})

	helperAssertNoSecrets(t, "the agent log", logged)

	raw, err := os.ReadFile(cache)
	if err != nil {
		t.Fatalf("read cache: %v", err)
	}
	helperAssertNoSecrets(t, "the quota cache", string(raw))

	// The run-completion freshness state is written by the same armed run and
	// is uploaded with diagnostics just like the cache, so it carries the same
	// allowlist: timestamps, counters and a hashed fingerprint only. Asserted
	// on the SERIALIZED bytes, not the struct.
	if freshness, readErr := os.ReadFile(antigravityFreshnessPath()); readErr == nil {
		helperAssertNoSecrets(t, "the freshness state", string(freshness))
		var decodedState map[string]json.RawMessage
		if err := json.Unmarshal(freshness, &decodedState); err != nil {
			t.Fatalf("freshness state is not a JSON object: %v", err)
		}
		allowedState := map[string]bool{
			"schemaVersion": true, "runFloorMs": true, "refreshOwedFloorMs": true,
			"refreshOwedAtMs": true, "lastPaidAtMs": true, "attempts": true,
			"gated": true, "accountFingerprint": true, "outcome": true,
			"nextAttemptAtMs": true,
		}
		for key := range decodedState {
			if !allowedState[key] {
				t.Errorf("unexpected persisted freshness field %q", key)
			}
		}
	}

	// The persisted snapshot is still exactly the allowlist after a
	// Windows-wrapped capture — the transport must not widen what is cached.
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("cache is not a JSON object: %v", err)
	}
	allowedTop := map[string]bool{
		"schemaVersion": true, "observedAt": true, "observedAtMs": true, "accountFingerprint": true,
		"account": true, "plan": true, "buckets": true, "storedLoginRead": true,
	}
	for key := range decoded {
		if !allowedTop[key] {
			t.Errorf("unexpected persisted field %q after a wrapped capture", key)
		}
	}

	// And the entry the signed refresh publishes carries none of it either.
	usage, ok := antigravityUsageParser{}.Parse(home, detectedCLIAgent{Detected: true}, time.Now())
	if !ok {
		t.Fatal("Parse failed")
	}
	published, err := json.Marshal(usage)
	if err != nil {
		t.Fatalf("marshal usage: %v", err)
	}
	helperAssertNoSecrets(t, "the published usage entry", string(published))
}

// The non-matching case, which is the more dangerous one: a payload that is NOT
// agy is still fully decoded before the answer comes back "no", so a classifier
// that logged what it rejected would leak every command the device ever runs.
func TestAntigravityClassify_NonMatchingPayloadNeverEscapes(t *testing.T) {
	helperIsolateAntigravityCapture(t, "1h")

	args := []string{"-NoProfile", "-EncodedCommand",
		encodeForPowerShell(helperSecretScript(`C:\t\npm.cmd`))}

	logged := captureStdout(t, func() {
		if commandRunsAntigravity("powershell.exe", args) {
			t.Error("an npm payload must not classify as an agy spawn")
		}
		// Arming is the other half: a no-op release must also be silent.
		armAntigravityCaptureForCommand("windows execute", "powershell.exe", args).Finish()
	})
	helperAssertNoSecrets(t, "the agent log", logged)
	if got := antigravityCaptureArms.Load(); got != 0 {
		t.Errorf("arms=%d, want 0 for a payload that never spawns agy", got)
	}
}

// helperAssertNoSecrets fails with the surface named, so a failure says WHERE
// the payload escaped rather than only that it did.
func helperAssertNoSecrets(t *testing.T, surface, body string) {
	t.Helper()
	for _, secret := range []string{
		helperSecretScriptSecret, helperSecretScriptToken,
		"--api-key", "deploy with token", `C:\tmp`,
	} {
		if strings.Contains(body, secret) {
			t.Errorf("%s leaked %q from the classified payload:\n%s", surface, secret, body)
		}
	}
}

// The retry schedule and the gather's nudge add one persisted field and a few
// log lines. The field is a single epoch-millisecond int, and neither surface
// may carry a path, an account, a port or log text — the state file and the
// agent log are both uploaded with diagnostics.
func TestAntigravityRefreshSchedule_PersistsAndLogsMetricsOnly(t *testing.T) {
	_, cache := helperIsolateAntigravityFreshness(t)
	home := t.TempDir()
	now := time.Now()
	observed := now.Add(-time.Hour).Truncate(time.Second)
	helperWriteAntigravityCache(t, cache, observed)
	base := filepath.Join(home, ".gemini", "antigravity-cli")
	const port = "54452"
	helperWriteAntigravityLog(t, base, "secret-run.log",
		"server.go:584] Language server listening on random port at "+port+" for HTTP\n"+helperSecretScript("agy")+"\n")
	logAt := now.Add(-5 * time.Minute)
	if err := os.Chtimes(filepath.Join(antigravityLogDir(base), "secret-run.log"), logAt, logAt); err != nil {
		t.Fatal(err)
	}
	helperStubAntigravityCodeAssistOutcome(t, func() string { return liveProbeOutcomeCodeAssistHTTPError })
	antigravityRefreshMinInterval = time.Nanosecond

	logged := captureStdout(t, func() {
		nudgeAntigravityUsageRefresh(now, observed.UnixMilli(), antigravityNewestRunLog(base))
		antigravityUsageRefreshWaitIdle()
		// And the restart path's own line, for a booked rung in the future.
		stopAntigravityRunDebtRetry()
		payOwedAntigravityUsageRefresh()
		antigravityUsageRefreshWaitIdle()
	})
	for _, line := range []string{"refresh owed", "retry scheduled", "schedule resumed after restart"} {
		if !strings.Contains(logged, line) {
			t.Fatalf("the %q line was not logged: %q", line, logged)
		}
	}

	raw, err := os.ReadFile(antigravityFreshnessPath())
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	// The port is checked on the log only: five digits can occur inside any
	// epoch-millisecond value, and the state file's keys are pinned below.
	for surface, body := range map[string]string{"the agent log": logged, "the freshness state": string(raw)} {
		helperAssertNoSecrets(t, surface, body)
		for _, forbidden := range []string{home, base, "secret-run", "ada@example.com", "Language server"} {
			if strings.Contains(body, forbidden) {
				t.Errorf("%s leaked %q:\n%s", surface, forbidden, body)
			}
		}
	}
	if strings.Contains(logged, port) {
		t.Errorf("the agent log leaked the port:\n%s", logged)
	}
	allowed := map[string]bool{
		"schemaVersion": true, "runFloorMs": true, "refreshOwedFloorMs": true,
		"refreshOwedAtMs": true, "lastPaidAtMs": true, "attempts": true,
		"gated": true, "accountFingerprint": true, "outcome": true,
		"nextAttemptAtMs": true,
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("state is not a JSON object: %v", err)
	}
	for key := range decoded {
		if !allowed[key] {
			t.Errorf("unexpected persisted freshness field %q", key)
		}
	}
	var next int64
	if err := json.Unmarshal(decoded["nextAttemptAtMs"], &next); err != nil || next <= now.UnixMilli() {
		t.Errorf("nextAttemptAtMs=%s, want one future epoch-millisecond int", decoded["nextAttemptAtMs"])
	}
}

// helperANSI strips the terminal colour codes the agent log carries.
var helperANSI = regexp.MustCompile(string(rune(0x1b)) + `\[[0-9;]*m`)

// helperMetricsOnlyLine is the shape every NEW log line of the utilization
// capture must have: a fixed lowercase label, then integer counters only.
var helperMetricsOnlyLine = regexp.MustCompile(`^[a-z\-\[\] ]+: ([a-zA-Z]+=-?\d+ ?)+$`)

// Strict redaction for the new lines: a reply planted with secrets in its
// keys, windows, status / reason strings and an account, plus a 300 KB body,
// logs its shape as integers and nothing else; the discovery hold counter and
// the shutdown drain line are counters too.
func TestAntigravityUtilizationLines_MetricsOnly(t *testing.T) {
	helperIsolateLogIndex(t)
	antigravityQuotaShapesLogged.mu.Lock()
	antigravityQuotaShapesLogged.seen = nil
	antigravityQuotaShapesLogged.mu.Unlock()

	const secret = "sk-live-DO-NOT-LEAK-0987654321"
	big := strings.Repeat("x", 300*1024)
	raw := `{"response":{"status":"` + secret + `","reason":"` + secret + `","groups":[{"displayName":"` + secret + `","buckets":[
	  {"bucketId":"` + secret + `","window":"` + secret + `","remainingFraction":0.5,"resetTime":"` + secret + `"},
	  {"bucketId":"ada@example.com","window":"5h","displayName":"` + big + `"}]}]}}`
	var reply struct {
		Response struct {
			Groups []antigravityQuotaGroupWire `json:"groups"`
		} `json:"response"`
	}
	if err := json.Unmarshal([]byte(raw), &reply); err != nil {
		t.Fatal(err)
	}

	origDrain := antigravityShutdownDrain
	antigravityShutdownDrain = 10 * time.Millisecond
	defer func() { antigravityShutdownDrain = origDrain }()
	logged := captureStdout(t, func() {
		_, shape, _ := antigravitySnapshotFromGroups(reply.Response.Groups, time.Now(), nil)
		logAntigravityQuotaShapeOnce(shape)
		logAntigravityQuotaShapeOnce(shape) // once per distinct shape
		antigravityApplyDiscovery(antigravityDiscoveryResult{heldOwed: 2}, time.Now())
		antigravityFreshnessInFlight.Add(1)
		drainAntigravityUsageWrites(context.Background())
		antigravityFreshnessInFlight.Add(-1)
	})

	var lines []string
	for _, line := range strings.Split(helperANSI.ReplaceAllString(logged, ""), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) != 3 {
		t.Fatalf("lines=%q, want the shape (once), the hold counter and the drain line", lines)
	}
	for _, line := range lines {
		if !helperMetricsOnlyLine.MatchString(line) {
			t.Errorf("line %q is not metrics-only", line)
		}
		for _, leak := range []string{secret, "ada@", "xxxx"} {
			if strings.Contains(line, leak) {
				t.Errorf("line %q leaked %q", line, leak)
			}
		}
	}
}

// The published usage entry and each metric keep exactly today's fields: the
// capture's evidence, shape counters and attempt marks never leave the device.
func TestAntigravityUtilization_PublishedShapeUnchanged(t *testing.T) {
	jsonNames := func(v any) string {
		typ := reflect.TypeOf(v)
		names := make([]string, 0, typ.NumField())
		for i := 0; i < typ.NumField(); i++ {
			names = append(names, strings.Split(typ.Field(i).Tag.Get("json"), ",")[0])
		}
		sort.Strings(names)
		return strings.Join(names, " ")
	}
	for _, tc := range []struct {
		name string
		v    any
		want string
	}{
		{"cliAgentUsage", cliAgentUsage{}, "account accountFingerprint authState authenticated cliAgentId collectedAt credentialsUpdatedAt dataSource loginExpirationState loginExpiresAt metrics model modelDetails models modelsExhaustive name notice noticeSeverity noticeUrl path plan provider usageGeneration version"},
		{"cliAgentUsageMetric", cliAgentUsageMetric{}, "consumed kind label model observedAt remaining resetAt total unit unknown"},
	} {
		if got := jsonNames(tc.v); got != tc.want {
			t.Errorf("%s fields=%q, want %q", tc.name, got, tc.want)
		}
	}
}

// The login renewal adds one persisted field — loginRenewedAtMs, an
// epoch-millisecond int — and two log lines, the renewal's and the debt's
// close-out. Both lines are closed-set codes and integers: no path, email,
// PID, port or token.
func TestAntigravityLoginRenewal_PersistsAndLogsMetricsOnly(t *testing.T) {
	helperIsolateAntigravityFreshness(t)
	helperIsolateLogIndex(t)
	setExpiry := helperMutableAntigravityKeyring(t, time.Now().Add(-time.Minute))
	helperIsolateLoginRenewal(t, func(ctx context.Context) (string, bool) {
		processStartHookFrom(ctx)(54452)
		setExpiry(time.Now().Add(time.Hour))
		return realAntigravityModels, true
	})
	helperStubAntigravityCodeAssistOutcomeCtx(t, func(ctx context.Context) string {
		if !antigravityStoredLoginUsable(context.Background(), time.Now()) {
			tok, _ := antigravityStoredToken(context.Background())
			noteAntigravityCodeAssistTokenExpiry(ctx, tok.Expiry.UnixMilli())
			return liveProbeOutcomeCodeAssistTokenExpired
		}
		return liveProbeOutcomeCodeAssistHTTPError
	})
	helperOwedDebt(t, antigravityUsageFreshness{})

	logged := captureStdout(t, func() { antigravityPayRunDebtPass(1, true) })
	raw, err := os.ReadFile(antigravityFreshnessPath())
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("state is not a JSON object: %v", err)
	}
	var renewedAt int64
	if err := json.Unmarshal(decoded["loginRenewedAtMs"], &renewedAt); err != nil || renewedAt <= 0 {
		t.Errorf("loginRenewedAtMs=%s, want one epoch-millisecond int", decoded["loginRenewedAtMs"])
	}

	// Close-out on a terminal outcome, so its line is in the log too.
	helperStubAntigravityCodeAssistOutcome(t, func() string { return liveProbeOutcomeCodeAssistNoLogin })
	logged += captureStdout(t, func() { antigravityPayRunDebtPass(1, true) })

	renewal := regexp.MustCompile(`^\[antigravity-freshness\] Stored login renewal finished \((renewed|still_expired|spaced|unavailable)\)$`)
	closed := regexp.MustCompile(`^\[antigravity-freshness\] Run refresh closed \(route=(settle|nudge|adopted) outcome=[a-z_]+ runToReadSec=-?\d+ attempts=\d+ renewals=\d+\)$`)
	var sawRenewal, sawClosed bool
	for _, line := range strings.Split(helperANSI.ReplaceAllString(logged, ""), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.Contains(line, "Stored login renewal"):
			sawRenewal = true
			if !renewal.MatchString(line) {
				t.Errorf("renewal line is not closed-set: %q", line)
			}
		case strings.Contains(line, "Run refresh closed"):
			sawClosed = true
			if !closed.MatchString(line) {
				t.Errorf("close-out line is not closed-set and integers: %q", line)
			}
		}
	}
	if !sawRenewal || !sawClosed {
		t.Fatalf("renewal=%v closeOut=%v, want both lines logged: %q", sawRenewal, sawClosed, logged)
	}
	for _, forbidden := range []string{"54452", "access-renew-secret", "never-read", "@", "/opt/agy", `\`} {
		if strings.Contains(logged, forbidden) {
			t.Errorf("the agent log leaked %q:\n%s", forbidden, logged)
		}
	}
}

// The cold-start lines added for update survival: the version probe's transient
// notice and the capture's discovery-ramp restart. Neither may carry the install
// path, a token, the account or log text — only the binary's name and a fixed
// internal label.
func TestAntigravityColdStartLines_CarryNoSecrets(t *testing.T) {
	dir := filepath.Join(t.TempDir(), helperSecretScriptToken)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "agy"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	agy := filepath.Join(dir, name)
	if err := os.WriteFile(agy, []byte("updated build"), 0o755); err != nil {
		t.Fatal(err)
	}
	helperColdVersionProbeOnce(t, "agy", "agy version 1.2.3")

	logged := captureStdout(t, func() { cachedProbeVersion(agy) })
	if !strings.Contains(logged, "version probe transient") {
		t.Errorf("the transient version probe was not logged:\n%s", logged)
	}
	_, rampLogged := helperRunLateStartedCapture(t)
	if !strings.Contains(rampLogged, "Capture discovery ramp restarted") {
		t.Errorf("the ramp restart was not logged:\n%s", rampLogged)
	}
	logged += rampLogged

	helperAssertNoSecrets(t, "cold-start log", logged)
	for _, private := range []string{dir, "ada@example.com", "Ada Lovelace", "Language server listening"} {
		if strings.Contains(logged, private) {
			t.Errorf("cold-start log leaks %q:\n%s", private, logged)
		}
	}
}

// A disabled bucket's description, remaining amount and fraction never reach
// the agent log, the cache or the signed refresh; its allowlisted display name
// is clamped in the cache and never becomes a published row label.
func TestAntigravityDisabledBucket_NeverLeaks(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "agyq.json")
	helperIsolateAntigravityQuotaState(t, cache)
	longName := "Disabled-Label-" + strings.Repeat("x", 200)
	reply := `{"response":{"groups":[{"displayName":"Gemini Models","buckets":[
    {"bucketId":"gemini-5h","window":"5h","remainingFraction":0.9,"resetTime":"2126-08-12T04:37:41Z"},
    {"bucketId":"gemini-weekly","displayName":"` + longName + `","window":"weekly","disabled":true,
     "remainingFraction":0.314159,"remainingAmount":"` + helperSecretScriptSecret + `",
     "description":"` + helperSecretScriptToken + `","resetTime":"2126-08-14T14:17:13Z"}]}]}}`

	var snap antigravityQuotaSnapshot
	logged := captureStdout(t, func() {
		var shape antigravityQuotaShape
		var ok bool
		snap, shape, ok = antigravitySnapshotFromGroups(helperGroupsJSON(t, reply), time.Now(), nil)
		if !ok {
			t.Error("want an observation")
		}
		logAntigravityQuotaShapeOnce(shape)
		snap.Account = "ada@example.com"
		snap.AccountFingerprint = fingerprintAccount("antigravity", snap.Account)
		saveAntigravityQuotaSnapshot(snap)
	})
	helperAssertNoSecrets(t, "agent log", logged)

	raw, err := os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	helperAssertNoSecrets(t, "cache", string(raw))
	if strings.Contains(string(raw), "0.314159") {
		t.Error("the cache holds the disabled bucket's fraction")
	}
	cached, _ := cachedAntigravityQuotaSnapshot()
	if len(cached.DisabledBuckets) != 1 || len(cached.DisabledBuckets[0].DisplayName) != antigravityQuotaMaxBucketFieldBytes {
		t.Errorf("disabled=%+v, want the display name clamped to %d bytes", cached.DisabledBuckets, antigravityQuotaMaxBucketFieldBytes)
	}

	metrics := antigravityQuotaMetrics(cached, time.Now())
	_, signed, _, err := signCLIUsageRefreshReceipt("secret", "refresh-1", 1, true,
		[]cliAgentUsage{{Provider: "antigravity", Metrics: metrics}}, nil)
	if err != nil {
		t.Fatalf("the rows were rejected from the signed refresh: %v", err)
	}
	body, _ := json.Marshal(signed)
	helperAssertNoSecrets(t, "signed refresh", string(body))
	if strings.Contains(string(body), "Disabled-Label") || strings.Contains(string(body), "0.314159") {
		t.Errorf("the signed refresh carries the disabled bucket: %s", body)
	}
	for _, m := range metrics {
		if strings.Contains(m.Label, "Disabled-Label") {
			t.Errorf("row label %q names the disabled bucket", m.Label)
		}
	}
}
