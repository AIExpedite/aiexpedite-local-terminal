package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMuseServe is a pipe-backed MSP host. It answers the calls the client
// makes and records them; usage is the `usage/read` payload and changed the
// `usage/changed` params sent right after `turn/start` (nil = none).
type fakeMuseServe struct {
	mu      sync.Mutex
	methods []string
	usage   json.RawMessage
	changed json.RawMessage
	models  json.RawMessage
	rpcErr  map[string]bool
	// afterTurn is what usage/read answers once a turn has started — the
	// Windows route, where the notification is held until the next request.
	afterTurn json.RawMessage
	turned    bool
	// turnEffort is the reasoningEffort the turn asked for ("" = omitted).
	turnEffort string
}

func (f *fakeMuseServe) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.methods...)
}

// start wires a client to the fake and completes the handshake, exactly as
// startMuseCodeMSP does for a real host.
func (f *fakeMuseServe) start(ctx context.Context, _ string, onNotify func(string, json.RawMessage)) (*museCodeMSPClient, error) {
	clientIn, serverOut := io.Pipe()
	serverIn, clientOut := io.Pipe()
	go f.serve(serverIn, serverOut)
	c := newMuseCodeMSPClient(clientOut, clientIn, onNotify)
	if err := c.handshake(ctx); err != nil {
		_ = clientOut.Close()
		return nil, err
	}
	return c, nil
}

func (f *fakeMuseServe) serve(in io.Reader, out io.WriteCloser) {
	defer out.Close()
	write := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = out.Write(append(b, '\n'))
	}
	scanner := bufio.NewScanner(in)
	for scanner.Scan() {
		var req struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &req) != nil {
			continue
		}
		f.mu.Lock()
		f.methods = append(f.methods, req.Method)
		fail := f.rpcErr[req.Method]
		turned := f.turned
		if req.Method == "turn/start" {
			f.turned = true
			var p struct {
				ReasoningEffort string `json:"reasoningEffort"`
			}
			_ = json.Unmarshal(req.Params, &p)
			f.turnEffort = p.ReasoningEffort
		}
		f.mu.Unlock()
		if req.ID == nil {
			continue
		}
		if fail {
			write(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "error": map[string]any{"code": -32603, "message": "boom"}})
			continue
		}
		var result any = map[string]any{}
		switch req.Method {
		case "initialize":
			result = map[string]any{"serverInfo": map[string]any{"name": "muse", "version": "1.4.0"}}
		case "usage/read":
			if f.usage != nil {
				result = map[string]any{"usage": f.usage}
			} else if turned && f.afterTurn != nil {
				result = map[string]any{"usage": f.afterTurn}
			}
		case "model/list":
			if f.models != nil {
				result = f.models
			}
		case "session/start":
			result = map[string]any{"session": map[string]any{"sessionId": "s-1"}, "viewCursor": "c"}
		case "turn/start":
			// A real host answers every turn/start with a command ack and a
			// session event before usage arrives; send noise first.
			write(map[string]any{"jsonrpc": "2.0", "method": "turn/started", "params": map[string]any{"turnId": "t"}})
			write(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": map[string]any{"status": "accepted"}})
			if f.changed != nil {
				write(map[string]any{"jsonrpc": "2.0", "method": "usage/changed", "params": f.changed})
			}
			continue
		}
		write(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
	}
}

// museUsageJSON is an MSP SubscriptionUsage payload shaped like a real one
// (captured from Muse Code 1.4.0 on 2026-09-29); weekly is over quota.
func museUsageJSON(window, weekly, observed time.Time) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(
		`{"window":{"usedPercent":12,"windowDurationMins":300,"resetsAtMs":%d},"weekly":{"usedPercent":140,"resetsAtMs":%d},"tier":"27681631238169137","observedAtMs":%d}`,
		window.UnixMilli(), weekly.UnixMilli(), observed.UnixMilli()))
}

// museUsageJSONWithTier is museUsageJSON with member (`"tier":…,`, or "" for
// none) in place of its numeric tier id.
func museUsageJSONWithTier(member string, window, weekly, observed time.Time) json.RawMessage {
	return json.RawMessage(strings.Replace(string(museUsageJSON(window, weekly, observed)), `"tier":"27681631238169137",`, member, 1))
}

// isolateMuseCode points every Muse file this package reads or writes at temp
// paths and restores the protocol seam afterwards.
func isolateMuseCode(t *testing.T) (home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("META_API_KEY", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("MUSE_AUTH_PATH", "")
	t.Setenv("AIEXPEDITE_MUSECODE_USAGE_LIVE_CACHE", filepath.Join(t.TempDir(), "musecode_usage_live.json"))
	t.Setenv("AIEXPEDITE_MUSECODE_MODELS_CACHE", filepath.Join(t.TempDir(), "musecode_models.json"))
	t.Setenv("AIEXPEDITE_MUSECODE_AUTH_STATE", filepath.Join(t.TempDir(), "musecode_auth_state.json"))
	orig := startMuseCodeMSPFn
	t.Cleanup(func() { startMuseCodeMSPFn = orig })
	return home
}

func writeMuseConfig(t *testing.T, home, name, body string) {
	t.Helper()
	dir := filepath.Join(home, ".config", "muse")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

const museAuthFixture = `{"schema_version":1,"providers":{"meta":{"access_token":"SECRET-TOKEN","api_key":"SECRET-KEY","user_email":"Dev@Example.com","user_full_name":"Dev User","mechanism":"oauth"}}}`

/* --------------------------------- Parser --------------------------------- */

func TestMuseCodeParser_IdentityModelAndUnknownQuota(t *testing.T) {
	home := isolateMuseCode(t)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	writeMuseConfig(t, home, "auth.json", museAuthFixture)
	writeMuseConfig(t, home, "settings.json", `{"schema_version":1,"provider":"meta","model":"muse-spark-1.3","reasoning_effort":"high"}`)
	now := time.Date(2026, 9, 29, 19, 0, 0, 0, time.UTC)

	usage, ok := museCodeUsageParser{}.Parse(home, detectedCLIAgent{Detected: true, Version: "1.4.0-R4302.1", Path: "/x/muse"}, now)
	if !ok || usage == nil {
		t.Fatal("parser must always emit an entry")
	}
	if usage.Account != "Dev@Example.com" || usage.AccountFingerprint != museCodeAccountFingerprint("dev@example.com") {
		t.Fatalf("account=%q fp=%q", usage.Account, usage.AccountFingerprint)
	}
	if usage.Model != "muse-spark-1.3" {
		t.Fatalf("model=%q", usage.Model)
	}
	if usage.AuthState != museCodeAuthReady {
		t.Fatalf("authState=%q", usage.AuthState)
	}
	b, _ := json.Marshal(usage)
	if strings.Contains(string(b), "SECRET") {
		t.Fatalf("a credential reached the snapshot: %s", b)
	}
	if len(usage.Metrics) != 2 || !usage.Metrics[0].Unknown || !usage.Metrics[1].Unknown ||
		usage.Metrics[0].Kind != limitKindSession || usage.Metrics[1].Kind != limitKindWeekly {
		t.Fatalf("without a reading both windows must read Unknown, got %#v", usage.Metrics)
	}
}

func TestMuseCodeParser_MuseAuthPathOverride(t *testing.T) {
	home := isolateMuseCode(t)
	path := filepath.Join(t.TempDir(), "elsewhere.json")
	if err := os.WriteFile(path, []byte(museAuthFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MUSE_AUTH_PATH", path)
	usage, _ := museCodeUsageParser{}.Parse(home, detectedCLIAgent{Detected: true}, time.Now())
	if usage.AuthState != museCodeAuthReady || usage.Account != "Dev@Example.com" {
		t.Fatalf("MUSE_AUTH_PATH ignored: %#v", usage)
	}
}

func TestMuseCodeParser_MetricsFromLiveReading(t *testing.T) {
	home := isolateMuseCode(t)
	writeMuseConfig(t, home, "auth.json", museAuthFixture)
	now := time.Date(2026, 9, 29, 19, 0, 0, 0, time.UTC)
	reading, ok := parseMuseCodeSubscriptionUsage(museUsageJSON(now.Add(2*time.Hour), now.Add(5*24*time.Hour), now.Add(-time.Minute)))
	if !ok {
		t.Fatal("fixture must parse")
	}
	reading.AccountKey = museCodeAccountFingerprint("dev@example.com")
	if !saveMuseCodeUsageLive(reading) {
		t.Fatal("save failed")
	}

	usage, _ := museCodeUsageParser{}.Parse(home, detectedCLIAgent{Detected: true}, now)
	if len(usage.Metrics) != 2 {
		t.Fatalf("metrics=%#v", usage.Metrics)
	}
	session, weekly := usage.Metrics[0], usage.Metrics[1]
	if session.Unknown || *session.Consumed != 12 || *session.Remaining != 88 || session.Label != "5-hour session window" {
		t.Fatalf("session=%#v", session)
	}
	if session.ResetAt != now.Add(2*time.Hour).UTC().Format(time.RFC3339) || session.ObservedAt == "" {
		t.Fatalf("session times=%q/%q", session.ResetAt, session.ObservedAt)
	}
	if weekly.Unknown || *weekly.Consumed != 100 || *weekly.Remaining != 0 {
		t.Fatalf("an over-quota 140%% must clamp to fully used, got %#v", weekly)
	}
	if usage.DataSource != "muse usage/read" {
		t.Fatalf("dataSource=%q", usage.DataSource)
	}

	// Once the 5-hour window has reset, its old figure describes a window
	// that no longer exists.
	later, _ := museCodeUsageParser{}.Parse(home, detectedCLIAgent{Detected: true}, now.Add(3*time.Hour))
	if !later.Metrics[0].Unknown || later.Metrics[0].ObservedAt == "" || later.Metrics[1].Unknown {
		t.Fatalf("after the window reset: %#v", later.Metrics)
	}
}

func TestMuseCodeParser_ReadingOfAnotherAccountIsIgnored(t *testing.T) {
	home := isolateMuseCode(t)
	writeMuseConfig(t, home, "auth.json", museAuthFixture)
	now := time.Now()
	reading, _ := parseMuseCodeSubscriptionUsage(museUsageJSON(now.Add(time.Hour), now.Add(48*time.Hour), now))
	reading.AccountKey = museCodeAccountFingerprint("someone-else@example.com")
	saveMuseCodeUsageLive(reading)

	usage, _ := museCodeUsageParser{}.Parse(home, detectedCLIAgent{Detected: true}, now)
	if !usage.Metrics[0].Unknown || !usage.Metrics[1].Unknown {
		t.Fatalf("another account's reading was shown: %#v", usage.Metrics)
	}
}

func TestParseMuseCodeSubscriptionUsage_RejectsIncompletePayloads(t *testing.T) {
	for _, raw := range []string{``, `{}`, `null`, `{"window":{"usedPercent":1,"windowDurationMins":300,"resetsAtMs":1},"weekly":{"usedPercent":1,"resetsAtMs":1}}`,
		`{"window":{"usedPercent":-1,"windowDurationMins":300,"resetsAtMs":1},"weekly":{"usedPercent":1,"resetsAtMs":1},"observedAtMs":1}`} {
		if _, ok := parseMuseCodeSubscriptionUsage(json.RawMessage(raw)); ok {
			t.Errorf("accepted %q", raw)
		}
	}
}

/* ---------------------------------- Tier ---------------------------------- */

// saveMuseServeReading commits a serve reading observed at `at` for accountKey.
func saveMuseServeReading(t *testing.T, accountKey, tierMember string, at time.Time) {
	t.Helper()
	r, ok := parseMuseCodeSubscriptionUsage(museUsageJSONWithTier(tierMember, at.Add(time.Hour), at.Add(48*time.Hour), at))
	if !ok {
		t.Fatalf("tier %q cost the quota reading", tierMember)
	}
	r.AccountKey = accountKey
	if !saveMuseCodeUsageLive(r) {
		t.Fatal("save failed")
	}
}

const museServeTierID = `"tier":"27681631238169137",`

// The Refresh probe's surface: the numeric id a real host sent is no plan, a
// name is, and neither an odd tier nor the cache's own key in the payload
// touches the quota or fills the name.
func TestMuseCodeServeTier_ANameIsThePlanAndAnIDIsNot(t *testing.T) {
	for name, c := range map[string]struct{ member, plan string }{
		"the captured id":         {museServeTierID, ""},
		"a name":                  {`"tier":"Muse Code Power Usage",`, museRunTierName},
		"missing":                 {``, ""},
		"an object":               {`"tier":{"id":"x"},`, ""},
		"the cache's key":         {`"tierName":"Injected",`, ""},
		"the cache's key, no str": {`"tierName":5,`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			home := isolateMuseCodeHome(t)
			writeMuseConfig(t, home, "auth.json", museAuthFixture)
			now := time.Now()
			fake := &fakeMuseServe{usage: museUsageJSONWithTier(c.member, now.Add(time.Hour), now.Add(72*time.Hour), now)}
			startMuseCodeMSPFn = fake.start
			if outcome := probeMuseCodeUsageLive(context.Background(), detectedCLIAgent{Detected: true, Path: "/x/muse"}, time.Now); outcome != liveProbeOutcomeOK {
				t.Fatalf("outcome=%q", outcome)
			}
			usage, _ := museCodeUsageParser{}.Parse(home, detectedCLIAgent{Detected: true}, now)
			if usage.Plan != c.plan || usage.Metrics[0].Unknown || *usage.Metrics[0].Consumed != 12 {
				t.Fatalf("plan=%q want %q, metrics=%#v", usage.Plan, c.plan, usage.Metrics)
			}
		})
	}
}

// A later reading that names no tier updates the quota and keeps the name.
func TestMuseCodeServeTier_AReadingWithoutANameKeepsTheAccountsLastOne(t *testing.T) {
	home := isolateMuseCodeHome(t)
	writeMuseConfig(t, home, "auth.json", museAuthFixture)
	if !newMuseCodeRunUsageCapture().Line(museRunUsageRecord, museRunUsageAsOf) {
		t.Fatal("capture")
	}
	at := museRunUsageAsOf
	for _, member := range []string{museServeTierID, ``} {
		at = at.Add(10 * time.Minute)
		saveMuseServeReading(t, museDevAccountKey(), member, at)
		got, _ := loadMuseCodeUsageLive(museDevAccountKey())
		if got.TierName != museRunTierName || got.ObservedAtMs != at.UnixMilli() || got.Weekly.UsedPercent != 140 {
			t.Fatalf("after tier %q: %#v", member, got)
		}
	}
}

func TestMuseCodeServeTier_ANameNeverCrossesAccounts(t *testing.T) {
	isolateMuseCode(t)
	at := time.Now()
	const named = `"tier":"Muse Code Power Usage",`
	saveMuseServeReading(t, "A", named, at)
	saveMuseServeReading(t, "B", museServeTierID, at.Add(time.Second))
	if b, _ := loadMuseCodeUsageLive("B"); b.TierName != "" {
		t.Fatalf("account B shows account A's plan %q", b.TierName)
	}
	if a, _ := loadMuseCodeUsageLive("A"); a.TierName != museRunTierName {
		t.Fatalf("account A lost its plan: %#v", a)
	}

	// Every keychain login shares this key, so it inherits nothing.
	saveMuseServeReading(t, museCodeUnknownAccountKey, named, at.Add(2*time.Second))
	if d, _ := loadMuseCodeUsageLive(museCodeUnknownAccountKey); d.TierName != museRunTierName {
		t.Fatalf("a keychain login's own name was not kept: %#v", d)
	}
	saveMuseServeReading(t, museCodeUnknownAccountKey, museServeTierID, at.Add(3*time.Second))
	if d, _ := loadMuseCodeUsageLive(museCodeUnknownAccountKey); d.TierName != "" {
		t.Fatalf("a keychain login inherited %q", d.TierName)
	}
}

// A cached name that would not pass the check is not published, does not break
// the signed receipt, and is dropped by the next write.
func TestMuseCodeServeTier_AnInvalidCachedNameIsNeitherPublishedNorKept(t *testing.T) {
	home := isolateMuseCodeHome(t)
	writeMuseConfig(t, home, "auth.json", museAuthFixture)
	now := time.Now()
	reading := museCacheReadingJSON(museDevAccountKey(), now.Add(-time.Minute), now.Add(time.Hour), now.Add(72*time.Hour))
	oversized := strings.Repeat("Muse Pro ", 40) + "end"
	writeMuseCacheFile(t, museCacheFileJSON(nil, strings.Replace(reading, `{`, `{"tierName":"`+oversized+`",`, 1)))
	if got, _ := loadMuseCodeUsageLive(museDevAccountKey()); got.TierName != oversized {
		t.Fatalf("fixture: the cache does not hold the oversized name: %#v", got)
	}

	usage, _ := museCodeUsageParser{}.Parse(home, detectedCLIAgent{Detected: true}, now)
	if usage.Plan != "" || !museCodeUsageMetricsNumeric(usage.Metrics) {
		t.Fatalf("plan=%q metrics=%#v", usage.Plan, usage.Metrics)
	}
	if _, _, _, err := signCLIUsageRefreshReceipt("secret", "r1", now.UnixMilli(), true, []cliAgentUsage{*usage}, nil); err != nil {
		t.Fatalf("the receipt did not sign: %v", err)
	}

	saveMuseServeReading(t, museDevAccountKey(), museServeTierID, now)
	if got, _ := loadMuseCodeUsageLive(museDevAccountKey()); got.TierName != "" {
		t.Fatalf("the invalid name was carried forward: %#v", got)
	}
}

/* --------------------------------- Probe ---------------------------------- */

func TestProbeMuseCodeUsageLive_TurnThenFirstUsageChanged(t *testing.T) {
	home := isolateMuseCode(t)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	writeMuseConfig(t, home, "auth.json", museAuthFixture)
	now := time.Now()
	fake := &fakeMuseServe{
		changed: museUsageJSON(now.Add(time.Hour), now.Add(72*time.Hour), now),
		models:  json.RawMessage(`{"providerId":"meta","profileId":"tbh","source":"providerCatalog","models":[{"modelId":"muse-spark-1.3","displayLabel":"muse-spark-1.3","isDefault":false,"variants":["minimal","low","high","max"]},{"modelId":"muse-spark-1.3-contributor","displayLabel":"muse-spark-1.3-contributor","isDefault":true,"variants":["low","high"]}]}`),
	}
	startMuseCodeMSPFn = fake.start

	// A signed-out mark from an earlier refusal: a reading clears it (how a
	// keychain login, which leaves no file to stamp, comes back).
	recordMuseCodeSignedOut(time.Now().Add(-time.Minute), t.TempDir(), func(string) string { return "" })
	outcome := probeMuseCodeUsageLive(context.Background(), detectedCLIAgent{Detected: true, Version: "1.4.0", Path: "/x/muse"}, time.Now)
	if outcome != liveProbeOutcomeOK {
		t.Fatalf("outcome=%q, calls=%v", outcome, fake.seen())
	}
	if museCodeSignedOutMarked() {
		t.Fatal("a probe reading must clear the signed-out mark")
	}
	want := []string{"initialize", "initialized", "model/list", "usage/read", "session/start", "turn/start"}
	if got := fake.seen(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("calls=%v, want %v", got, want)
	}
	cached, ok := loadMuseCodeUsageLive(museCodeAccountFingerprint("dev@example.com"))
	if !ok || cached.Window.UsedPercent != 12 || cached.Weekly.UsedPercent != 140 {
		t.Fatalf("cached=%#v ok=%v", cached, ok)
	}
	fake.mu.Lock()
	effort := fake.turnEffort
	fake.mu.Unlock()
	if effort != "low" {
		t.Fatalf("the default model advertises only low/high, yet the turn asked for %q", effort)
	}
	models, fresh, ok := loadMuseCodeModelsCache("1.4.0", museCodeAccountFingerprint("dev@example.com"), time.Now())
	if !ok || !fresh || len(models.Models) != 2 || models.DefaultModel != "muse-spark-1.3-contributor" || !models.Exhaustive {
		t.Fatalf("models=%#v fresh=%v ok=%v", models, fresh, ok)
	}

	// A second click inside the minimum interval spends no turn.
	startMuseCodeMSPFn = func(context.Context, string, func(string, json.RawMessage)) (*museCodeMSPClient, error) {
		t.Fatal("a click inside the minimum interval must not start muse serve")
		return nil, nil
	}
	if again := probeMuseCodeUsageLive(context.Background(), detectedCLIAgent{Detected: true, Path: "/x/muse"}, time.Now); again != liveProbeOutcomeCooldown {
		t.Fatalf("second click=%q", again)
	}
}

func TestProbeMuseCodeUsageLive_ObservedUsageNeedsNoTurn(t *testing.T) {
	isolateMuseCode(t)
	now := time.Now()
	fake := &fakeMuseServe{usage: museUsageJSON(now.Add(time.Hour), now.Add(72*time.Hour), now)}
	startMuseCodeMSPFn = fake.start
	if outcome := probeMuseCodeUsageLive(context.Background(), detectedCLIAgent{Detected: true, Path: "/x/muse"}, time.Now); outcome != liveProbeOutcomeOK {
		t.Fatalf("outcome=%q", outcome)
	}
	for _, method := range fake.seen() {
		if method == "turn/start" || method == "session/start" {
			t.Fatalf("a host that already observed usage must not be sent a turn: %v", fake.seen())
		}
	}
	// No identity on disk: the reading is scoped to this device's one account.
	if _, ok := loadMuseCodeUsageLive(museCodeUnknownAccountKey); !ok {
		t.Fatal("reading was not cached under the device key")
	}
}

func TestProbeMuseCodeUsageLive_PollsWhenTheNotificationIsHeld(t *testing.T) {
	isolateMuseCode(t)
	orig := museCodeUsagePollInterval
	museCodeUsagePollInterval = 10 * time.Millisecond
	t.Cleanup(func() { museCodeUsagePollInterval = orig })
	now := time.Now()
	fake := &fakeMuseServe{afterTurn: museUsageJSON(now.Add(time.Hour), now.Add(72*time.Hour), now)}
	startMuseCodeMSPFn = fake.start
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if got := probeMuseCodeUsageLive(ctx, detectedCLIAgent{Detected: true, Path: "/x/muse"}, time.Now); got != liveProbeOutcomeOK {
		t.Fatalf("got %q, calls=%v", got, fake.seen())
	}
	reads := 0
	for _, m := range fake.seen() {
		if m == "usage/read" {
			reads++
		}
	}
	if reads < 2 {
		t.Fatalf("the reading must come from a poll after the turn (usage/read x%d)", reads)
	}
}

func TestMuseCodeProbeEffort(t *testing.T) {
	discovery := cliAgentModelDiscovery{
		DefaultModel: "b",
		Models: []cliAgentModelDetail{
			{ID: "a", Efforts: []string{"minimal", "low", "high"}},
			{ID: "b", Efforts: []string{"low", "high"}},
			{ID: "c"},
		},
	}
	cases := []struct {
		name      string
		discovery cliAgentModelDiscovery
		listed    bool
		settings  string
		want      string
	}{
		{"settings model listed", discovery, true, "a", "minimal"},
		{"settings model unknown: catalog default", discovery, true, "zzz", "low"},
		{"no settings: catalog default", discovery, true, "", "low"},
		{"model without efforts: omit", discovery, true, "c", ""},
		{"no default: cheapest effort every model accepts", cliAgentModelDiscovery{Models: []cliAgentModelDetail{
			{ID: "a", Efforts: []string{"minimal", "low", "high"}}, {ID: "b", Efforts: []string{"low", "high"}}}}, true, "", "low"},
		{"no common effort: omit", cliAgentModelDiscovery{Models: []cliAgentModelDetail{
			{ID: "a", Efforts: []string{"minimal"}}, {ID: "b", Efforts: []string{"high"}}}}, true, "", ""},
		{"list unavailable: omit", cliAgentModelDiscovery{}, false, "a", ""},
	}
	for _, tc := range cases {
		if got := museCodeProbeEffort(tc.discovery, tc.listed, tc.settings); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestMuseCodeLiveProbeConverse_AccountSwitchDuringTurnCachesNothing(t *testing.T) {
	isolateMuseCode(t)
	now := time.Now()
	fake := &fakeMuseServe{changed: museUsageJSON(now.Add(time.Hour), now.Add(72*time.Hour), now)}
	readings := make(chan json.RawMessage, 1)
	client, err := fake.start(context.Background(), "", func(method string, params json.RawMessage) {
		if method == "usage/changed" {
			select {
			case readings <- params:
			default:
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got := museCodeLiveProbeConverse(ctx, client, readings, museCodeProbeTurn{
		AccountKey:  "old-account",
		SameAccount: func() bool { return false },
	})
	if got != liveProbeOutcomeAccountChanged {
		t.Fatalf("got %q", got)
	}
	if _, ok := loadMuseCodeUsageLive("old-account"); ok {
		t.Fatal("an unattributable reading was cached under the old account")
	}
	fake.mu.Lock()
	effort := fake.turnEffort
	fake.mu.Unlock()
	if effort != "" {
		t.Fatalf("no effort was chosen, yet the turn sent %q", effort)
	}
}

func TestProbeMuseCodeUsageLive_FailureOutcomes(t *testing.T) {
	t.Run("spawn failure", func(t *testing.T) {
		isolateMuseCode(t)
		startMuseCodeMSPFn = func(context.Context, string, func(string, json.RawMessage)) (*museCodeMSPClient, error) {
			return nil, errors.New("no binary")
		}
		if got := probeMuseCodeUsageLive(context.Background(), detectedCLIAgent{Detected: true, Path: "/x/muse"}, time.Now); got != liveProbeOutcomeSpawnFailed {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("turn rejected", func(t *testing.T) {
		isolateMuseCode(t)
		fake := &fakeMuseServe{rpcErr: map[string]bool{"turn/start": true}}
		startMuseCodeMSPFn = fake.start
		if got := probeMuseCodeUsageLive(context.Background(), detectedCLIAgent{Detected: true, Path: "/x/muse"}, time.Now); got != liveProbeOutcomeRPCError {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("no usage ever arrives", func(t *testing.T) {
		isolateMuseCode(t)
		fake := &fakeMuseServe{}
		startMuseCodeMSPFn = fake.start
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		if got := probeMuseCodeUsageLive(ctx, detectedCLIAgent{Detected: true, Path: "/x/muse"}, time.Now); got != liveProbeOutcomeTimeout {
			t.Fatalf("got %q", got)
		}
		if _, ok := loadMuseCodeUsageLive(museCodeUnknownAccountKey); ok {
			t.Fatal("nothing observed, yet a reading was cached")
		}
	})
}

func TestRunCLIUsageLiveProbes_IncludesMuseCode(t *testing.T) {
	stubLiveProbes(t)
	orig := probeMuseCodeUsageLiveFn
	t.Cleanup(func() { probeMuseCodeUsageLiveFn = orig })
	detect := liveProbeDetectedAgents
	liveProbeDetectedAgents = func() map[string]detectedCLIAgent {
		m := detect()
		m["museCode"] = detectedCLIAgent{Detected: true, Path: "muse"}
		return m
	}
	var warmedAfter bool
	var probed bool
	probeMuseCodeUsageLiveFn = func(context.Context, detectedCLIAgent, func() time.Time) string {
		probed = true
		return liveProbeOutcomeOK
	}
	warmCLIAgentModelDiscoveryFn = func(_ context.Context, id string, _ detectedCLIAgent, _ string) {
		if id == "museCode" {
			warmedAfter = probed
		}
	}
	outcomes := runCLIUsageLiveProbes(context.Background())
	if outcomes["museCode"] != liveProbeOutcomeOK {
		t.Fatalf("outcomes=%v", outcomes)
	}
	if !warmedAfter {
		t.Fatal("Muse's model list must be warmed after its probe, which refreshes it")
	}
}

/* --------------------------------- Models --------------------------------- */

func TestDiscoverMuseCodeModels_CacheThenHostThenStaleFallback(t *testing.T) {
	isolateMuseCode(t)
	calls := 0
	fake := &fakeMuseServe{models: json.RawMessage(`{"providerId":"meta","profileId":"tbh","source":"providerCatalog","models":[{"modelId":"muse-spark-1.3","displayLabel":"muse-spark-1.3","isDefault":true,"variants":["minimal","xhigh","bogus"]}]}`)}
	startMuseCodeMSPFn = func(ctx context.Context, l string, n func(string, json.RawMessage)) (*museCodeMSPClient, error) {
		calls++
		return fake.start(ctx, l, n)
	}
	agent := detectedCLIAgent{Detected: true, Version: "1.4.0", Path: "/x/muse"}

	got, ok := discoverCLIAgentModels(context.Background(), "musecode", agent, "")
	if !ok || calls != 1 || len(got.Models) != 1 || strings.Join(got.Models[0].Efforts, ",") != "minimal,xhigh" || got.DefaultModel != "muse-spark-1.3" {
		t.Fatalf("got=%#v ok=%v calls=%d", got, ok, calls)
	}
	// Fresh on disk: no second host.
	if _, ok := discoverMuseCodeModels(context.Background(), agent); !ok || calls != 1 {
		t.Fatalf("a fresh saved list must not start muse serve (calls=%d)", calls)
	}
	// A different installed version invalidates the saved list; a host that
	// cannot start then reports nothing rather than another build's list.
	startMuseCodeMSPFn = func(context.Context, string, func(string, json.RawMessage)) (*museCodeMSPClient, error) {
		return nil, errors.New("down")
	}
	if _, ok := discoverMuseCodeModels(context.Background(), detectedCLIAgent{Detected: true, Version: "1.5.0"}); ok {
		t.Fatal("another version's list was reused")
	}
}

func TestMuseCodeAccountFor_Precedence(t *testing.T) {
	home := isolateMuseCode(t)
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }

	if got := museCodeAccountFor(home, getenv); got != (museCodeAccount{}) {
		t.Fatalf("nothing on disk must be the unknown account, got %#v", got)
	}
	writeMuseConfig(t, home, "auth.json", `{"providers":{"meta":{"api_key":"KEY-ONE"}}}`)
	one := museCodeAccountFor(home, getenv)
	if one.Email != "" || one.Fingerprint != museCodeAPIKeyFingerprint("KEY-ONE") {
		t.Fatalf("stored API key: %#v", one)
	}
	writeMuseConfig(t, home, "auth.json", `{"providers":{"meta":{"api_key":"KEY-TWO"}}}`)
	if two := museCodeAccountFor(home, getenv); two.Fingerprint == one.Fingerprint || two.Fingerprint == "" {
		t.Fatal("two API keys must be two accounts")
	}
	writeMuseConfig(t, home, "auth.json", museAuthFixture)
	if got := museCodeAccountFor(home, getenv); got.Email != "Dev@Example.com" || got.Fingerprint != museCodeAccountFingerprint("dev@example.com") {
		t.Fatalf("an OAuth email wins over the stored key: %#v", got)
	}
	env["META_API_KEY"] = "ENV-KEY"
	if got := museCodeAccountFor(home, getenv); got.Email != "" || got.Fingerprint != museCodeAPIKeyFingerprint("ENV-KEY") {
		t.Fatalf("META_API_KEY overrides the stored login and must not borrow its email: %#v", got)
	}
	if strings.Contains(museCodeAPIKeyFingerprint("ENV-KEY"), "ENV-KEY") {
		t.Fatal("the fingerprint must not contain the key")
	}
}

func TestMuseCodeAccountFor_FirstCredentialFileDecides(t *testing.T) {
	home := isolateMuseCode(t)
	writeMuseConfig(t, home, "auth.json", museAuthFixture) // stale OAuth login
	keyFile := filepath.Join(t.TempDir(), "key.json")
	if err := os.WriteFile(keyFile, []byte(`{"providers":{"meta":{"api_key":"ACTIVE-KEY"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MUSE_AUTH_PATH", keyFile)
	got := museCodeAccountFor(home, os.Getenv)
	if got.Email != "" || got.Fingerprint != museCodeAPIKeyFingerprint("ACTIVE-KEY") {
		t.Fatalf("MUSE_AUTH_PATH's key must decide, not the lower-priority email: %#v", got)
	}
}

func TestMuseCodeAccountFor_ActiveFileWithoutIdentityIsUnknown(t *testing.T) {
	home := isolateMuseCode(t)
	writeMuseConfig(t, home, "auth.json", museAuthFixture) // stale lower-priority login
	active := filepath.Join(t.TempDir(), "active.json")
	if err := os.WriteFile(active, []byte(`{"providers":{"meta":{"access_token":"T"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MUSE_AUTH_PATH", active)
	if got := museCodeAccountFor(home, os.Getenv); got != (museCodeAccount{}) {
		t.Fatalf("an active file that names nobody must leave the account unknown, got %#v", got)
	}
	t.Setenv("MUSE_AUTH_PATH", filepath.Join(t.TempDir(), "missing.json"))
	if got := museCodeAccountFor(home, os.Getenv); got.Email != "Dev@Example.com" {
		t.Fatalf("a MUSE_AUTH_PATH that does not exist falls through, got %#v", got)
	}
}

func TestMuseCode_AccountSwitchMidProbeSavesNoModelCatalog(t *testing.T) {
	isolateMuseCode(t)
	t.Setenv("META_API_KEY", "OLD")
	oldKey := museCodeAPIKeyFingerprint("OLD")
	now := time.Now()
	fake := &fakeMuseServe{
		usage:  museUsageJSON(now.Add(time.Hour), now.Add(72*time.Hour), now),
		models: json.RawMessage(`{"source":"providerCatalog","models":[{"modelId":"m","variants":["low"]}]}`),
	}
	// The login switches while the host starts.
	startMuseCodeMSPFn = func(ctx context.Context, l string, n func(string, json.RawMessage)) (*museCodeMSPClient, error) {
		os.Setenv("META_API_KEY", "NEW")
		return fake.start(ctx, l, n)
	}
	agent := detectedCLIAgent{Detected: true, Path: "/x/muse", Version: "1.4.0"}
	if got := probeMuseCodeUsageLive(context.Background(), agent, time.Now); got != liveProbeOutcomeAccountChanged {
		t.Fatalf("probe outcome %q", got)
	}
	if _, _, ok := loadMuseCodeModelsCache("1.4.0", oldKey, now); ok {
		t.Fatal("the probe saved another account's catalog under the old account")
	}
	if _, ok := loadMuseCodeUsageLive(oldKey); ok {
		t.Fatal("the probe saved another account's reading under the old account")
	}

	os.Setenv("META_API_KEY", "OLD")
	if _, ok := discoverMuseCodeModels(context.Background(), agent); ok {
		t.Fatal("after a switch the answer must be inconclusive, or the in-memory cache files it under the old key")
	}
	if _, _, ok := loadMuseCodeModelsCache("1.4.0", oldKey, now); ok {
		t.Fatal("discovery saved another account's catalog under the old account")
	}
}

func TestMuseCodeUsageLiveCache_KeepsOneReadingPerAccount(t *testing.T) {
	isolateMuseCode(t)
	base := time.Now()
	save := func(key string, at time.Time) {
		r, ok := parseMuseCodeSubscriptionUsage(museUsageJSON(at.Add(time.Hour), at.Add(48*time.Hour), at))
		if !ok {
			t.Fatal("fixture")
		}
		r.AccountKey = key
		if !saveMuseCodeUsageLive(r) {
			t.Fatal("save failed")
		}
	}
	save("A", base)
	save("B", base.Add(time.Second))
	save("A", base.Add(2*time.Second))
	a, okA := loadMuseCodeUsageLive("A")
	if _, okB := loadMuseCodeUsageLive("B"); !okA || !okB || a.ObservedAtMs != base.Add(2*time.Second).UnixMilli() {
		t.Fatalf("A→B→A must keep both accounts, A at its latest reading (okA=%v)", okA)
	}
	for i := 0; i < museCodeUsageLiveMaxAccounts; i++ {
		save(fmt.Sprintf("acct-%02d", i), base.Add(time.Duration(10+i)*time.Second))
	}
	if _, ok := loadMuseCodeUsageLive("B"); ok {
		t.Fatal("past the cap the oldest reading must be dropped")
	}
	if _, ok := loadMuseCodeUsageLive(fmt.Sprintf("acct-%02d", museCodeUsageLiveMaxAccounts-1)); !ok {
		t.Fatal("the newest reading must be kept")
	}
}

func TestProbeMuseCodeUsageLive_APIKeyAccountsDoNotShareACooldown(t *testing.T) {
	isolateMuseCode(t)
	now := time.Now()
	t.Setenv("META_API_KEY", "KEY-ONE")
	fake := &fakeMuseServe{usage: museUsageJSON(now.Add(time.Hour), now.Add(72*time.Hour), now)}
	startMuseCodeMSPFn = fake.start
	if got := probeMuseCodeUsageLive(context.Background(), detectedCLIAgent{Detected: true, Path: "/x/muse"}, time.Now); got != liveProbeOutcomeOK {
		t.Fatalf("first key: %q", got)
	}
	t.Setenv("META_API_KEY", "KEY-TWO")
	if got := probeMuseCodeUsageLive(context.Background(), detectedCLIAgent{Detected: true, Path: "/x/muse"}, time.Now); got != liveProbeOutcomeOK {
		t.Fatalf("a different key inherited the first key's cooldown: %q", got)
	}
	usage, _ := museCodeUsageParser{}.Parse(t.TempDir(), detectedCLIAgent{Detected: true}, now)
	if usage.AccountFingerprint != museCodeAPIKeyFingerprint("KEY-TWO") || usage.Metrics[0].Unknown {
		t.Fatalf("the current key's own reading must be shown: %#v", usage)
	}
}

func TestMuseCodeModelCaches_AreScopedToTheAccount(t *testing.T) {
	isolateMuseCode(t)
	now := time.Now()
	saveMuseCodeModelsCache("1.4.0", "account-a", cliAgentModelDiscovery{Models: []cliAgentModelDetail{{ID: "m"}}}, now)
	if _, _, ok := loadMuseCodeModelsCache("1.4.0", "account-b", now); ok {
		t.Fatal("another account's saved catalog was reused")
	}
	if _, fresh, ok := loadMuseCodeModelsCache("1.4.0", "account-a", now); !ok || !fresh {
		t.Fatal("the account's own catalog must be reused")
	}
	agent := detectedCLIAgent{Detected: true, Path: "/x/muse", Version: "1.4.0"}
	t.Setenv("META_API_KEY", "KEY-ONE")
	a := cliAgentModelProbeCacheKey("museCode", agent)
	t.Setenv("META_API_KEY", "KEY-TWO")
	if b := cliAgentModelProbeCacheKey("museCode", agent); a == b {
		t.Fatal("the in-memory model cache key must change with the account")
	}
	if cliAgentModelProbeCacheKey("codex", agent) != "codex\x00/x/muse\x001.4.0" {
		t.Fatal("other agents' cache keys must be unchanged")
	}
}

func TestParseMuseCodeModelList_NonProviderCatalogIsAFloor(t *testing.T) {
	got, ok := parseMuseCodeModelList(json.RawMessage(`{"source":"bundledCatalog","models":[{"modelId":"a","displayLabel":"A"},{"modelId":"a"}]}`))
	if !ok || got.Exhaustive || len(got.Models) != 1 || got.Models[0].Label != "A" {
		t.Fatalf("got=%#v ok=%v", got, ok)
	}
	if _, ok := parseMuseCodeModelList(json.RawMessage(`{"source":"providerCatalog","models":[]}`)); ok {
		t.Fatal("an empty catalog is inconclusive")
	}
}

/* ---------------------------------- Misc ---------------------------------- */

func TestMuseCodeServeBinary_PrefersTheRealBuildBesideTheLauncher(t *testing.T) {
	dir := t.TempDir()
	launcher := filepath.Join(dir, "muse.cmd")
	_ = os.WriteFile(launcher, []byte("@echo off"), 0o755)
	if got := museCodeServeBinary(launcher); got != launcher {
		t.Fatalf("no version file: got %q", got)
	}
	_ = os.WriteFile(filepath.Join(dir, ".muse-version"), []byte("1.4.0-R4302.1\n"), 0o644)
	if got := museCodeServeBinary(launcher); got != launcher {
		t.Fatalf("version file but no build: got %q", got)
	}
	name := "muse-bin-1.4.0-R4302.1"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	_ = os.WriteFile(filepath.Join(dir, name), []byte("bin"), 0o755)
	if got := museCodeServeBinary(launcher); got != filepath.Join(dir, name) {
		t.Fatalf("got %q", got)
	}
}

func TestNewMuseCodeCommandID_IsUUIDv7(t *testing.T) {
	id := newMuseCodeCommandID()
	if len(id) != 36 || id[14] != '7' || !strings.ContainsAny(string(id[19]), "89ab") {
		t.Fatalf("not a v7 UUID: %q", id)
	}
	if a, b := newMuseCodeCommandID(), newMuseCodeCommandID(); a == b {
		t.Fatal("ids repeat")
	}
}
