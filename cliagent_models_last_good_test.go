package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var agyForModels = detectedCLIAgent{Detected: true, Path: "/fake/agy", Version: "1.6.1"}

// stubModelProbe replaces the list commands and starts with nothing remembered.
func stubModelProbe(t *testing.T, runner func(ctx context.Context, args []string) (string, bool)) {
	t.Helper()
	resetCLIAgentModelProbeCache()
	prev := cliAgentModelProbeRunner
	cliAgentModelProbeRunner = func(ctx context.Context, _ string, _ []string, args ...string) (string, bool) {
		return runner(ctx, args)
	}
	t.Cleanup(func() {
		resetCLIAgentModelProbeCache()
		cliAgentModelProbeRunner = prev
	})
}

// attachInRefresh is the demand-driven path: one 10 s deadline, with Claude
// Code and Codex still to be polled behind Antigravity.
func attachInRefresh(t *testing.T, agentID string, detected detectedCLIAgent, usage *cliAgentUsage, now time.Time) {
	t.Helper()
	parsers := cliAgentUsageParserIndex()
	reserve := cliAgentUsageGatherReservesAfter([]cliAgentUsageParser{parsers["antigravity"], parsers["claudeCode"], parsers["codex"]})[0]
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	attachCLIAgentModelDiscoveryBudgeted(ctx, newCLIAgentDiscoveryBudget(ctx), reserve, agentID, detected, usage, "", now)
}

// stubModelAccount makes *signedIn the account agy lists models for.
func stubModelAccount(t *testing.T, signedIn *string) {
	t.Helper()
	prev := cliAgentModelAccounts
	cliAgentModelAccounts = map[string]func(string) string{"antigravity": func(string) string { return *signedIn }}
	t.Cleanup(func() { cliAgentModelAccounts = prev })
}

// refreshAgyModelsFor runs the background pass for a list queued for account.
func refreshAgyModelsFor(t *testing.T, account, home string) {
	t.Helper()
	queueCLIAgentModelRefresh("antigravity", agyForModels, account, home)
	startCLIAgentModelRefresh()
	waitModelRefresh(t)
}

// agyModelsSavedFor: "" asks whether any list is saved.
func agyModelsSavedFor(account string) bool {
	_, ok := lastGoodCLIAgentModels("antigravity", agyForModels, &cliAgentUsage{AccountFingerprint: account}, time.Now())
	return ok
}

func agyModelsCached() bool {
	_, _, cached := lookupCLIAgentModelDiscoveryEntry("antigravity", agyForModels, time.Now())
	return cached
}

func waitModelRefresh(t *testing.T) {
	t.Helper()
	cliAgentModelRefresh.mu.Lock()
	done := cliAgentModelRefresh.done
	cliAgentModelRefresh.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the background refresh did not end")
	}
}

func TestShortRefreshKeepsTheListAndRenewsItInTheBackground(t *testing.T) {
	answer, calls := realAntigravityModels, 0
	stubModelProbe(t, func(context.Context, []string) (string, bool) { calls++; return answer, true })
	now := time.Now().Add(-31 * time.Minute)
	first := &cliAgentUsage{Provider: "antigravity"}
	attachCLIAgentModelDiscovery(context.Background(), "antigravity", agyForModels, first, "", now)

	answer = "new-model\tNew Model\n"
	later := &cliAgentUsage{Provider: "antigravity"}
	attachInRefresh(t, "antigravity", agyForModels, later, time.Now())
	if len(first.ModelDetails) == 0 || !reflect.DeepEqual(later.ModelDetails, first.ModelDetails) || !*later.ModelsExhaustive {
		t.Fatalf("models = %v, want the last good list %v", later.Models, first.Models)
	}
	// Nor when the refresh could spare the time: a list it already has costs none.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	attachCLIAgentModelDiscovery(ctx, "antigravity", agyForModels, &cliAgentUsage{}, "", time.Now())
	if calls != 1 {
		t.Fatalf("probes = %d, want none inside the refresh's deadline", calls)
	}

	startCLIAgentModelRefresh()
	waitModelRefresh(t)
	next := &cliAgentUsage{Provider: "antigravity"}
	attachInRefresh(t, "antigravity", agyForModels, next, time.Now())
	if calls != 2 || !reflect.DeepEqual(next.Models, []string{"new-model"}) {
		t.Fatalf("probes = %d, models = %v, want the renewed list", calls, next.Models)
	}
}

// A new build has no list yet and the refresh has no time to ask: the
// background pass does, instead of leaving it to the six-hour gather.
func TestShortRefreshWithNothingToShowStillAsksInTheBackground(t *testing.T) {
	stubModelProbe(t, func(context.Context, []string) (string, bool) { return realAntigravityModels, true })
	attachInRefresh(t, "antigravity", agyForModels, &cliAgentUsage{Provider: "antigravity"}, time.Now())
	startCLIAgentModelRefresh()
	waitModelRefresh(t)
	usage := &cliAgentUsage{Provider: "antigravity"}
	attachInRefresh(t, "antigravity", agyForModels, usage, time.Now())
	if len(usage.Models) == 0 {
		t.Fatal("the background refresh did not fetch the missing list")
	}
}

func TestFailedProbeKeepsTheLastGoodList(t *testing.T) {
	answerOK := true
	stubModelProbe(t, func(context.Context, []string) (string, bool) { return realAntigravityModels, answerOK })
	now := time.Now()
	attachCLIAgentModelDiscovery(context.Background(), "antigravity", agyForModels, &cliAgentUsage{}, "", now)
	answerOK = false
	usage := &cliAgentUsage{}
	attachCLIAgentModelDiscovery(context.Background(), "antigravity", agyForModels, usage, "", now.Add(7*time.Hour))
	if len(usage.ModelDetails) == 0 {
		t.Fatal("a failed probe dropped the list")
	}
	if *usage.ModelsExhaustive {
		t.Fatal("a seven-hour-old list must not claim to be complete")
	}
}

func TestLastGoodCLIAgentModelsOnlyForTheSameInstall(t *testing.T) {
	resetCLIAgentModelProbeCache()
	t.Cleanup(resetCLIAgentModelProbeCache)
	now := time.Now()
	rememberCLIAgentModels("antigravity", agyForModels, "a",
		cliAgentModelDiscovery{Models: []cliAgentModelDetail{{ID: "m"}}, FetchedAt: now})
	for _, tc := range []struct {
		name, version, account string
		signedOut              bool
		at                     time.Duration
		want                   bool
	}{
		{name: "same", version: "1.6.1", account: "a", want: true},
		{name: "unreadable version and account", want: true},
		{name: "another version", version: "1.6.2", account: "a"},
		{name: "another account", version: "1.6.1", account: "b"},
		{name: "signed out", version: "1.6.1", account: "a", signedOut: true},
		{name: "older than a week", version: "1.6.1", account: "a", at: lastGoodCLIAgentModelsMaxAge + time.Minute},
		{name: "from the future", version: "1.6.1", account: "a", at: -time.Hour},
	} {
		usage := &cliAgentUsage{AccountFingerprint: tc.account}
		if tc.signedOut {
			usage.Authenticated = authBoolPtr(false)
		}
		if _, ok := lastGoodCLIAgentModels("antigravity", detectedCLIAgent{Version: tc.version}, usage, now.Add(tc.at)); ok != tc.want {
			t.Errorf("%s: ok = %v, want %v", tc.name, ok, tc.want)
		}
	}
}

// The probe cache is not kept per account, so it can still hold account A's
// list after a switch to B. That list must not be saved as B's.
func TestLastGoodListIsNotRelabelledAfterAnAccountSwitch(t *testing.T) {
	stubModelProbe(t, func(context.Context, []string) (string, bool) { return realAntigravityModels, true })
	now := time.Now()
	attachCLIAgentModelDiscovery(context.Background(), "antigravity", agyForModels, &cliAgentUsage{AccountFingerprint: "a"}, "", now)
	b := &cliAgentUsage{AccountFingerprint: "b"}
	attachCLIAgentModelDiscovery(context.Background(), "antigravity", agyForModels, b, "", now.Add(time.Minute))
	if _, ok := lastGoodCLIAgentModels("antigravity", agyForModels, b, now.Add(time.Minute)); ok {
		t.Fatal("account A's list was saved for account B")
	}
}

// The background pass asks while A is signed in; B is by the next refresh.
func TestBackgroundAnswerIsFiledUnderTheAccountItWasAskedFor(t *testing.T) {
	stubModelProbe(t, func(context.Context, []string) (string, bool) { return realAntigravityModels, true })
	signedIn := "a"
	stubModelAccount(t, &signedIn)
	attachInRefresh(t, "antigravity", agyForModels, &cliAgentUsage{AccountFingerprint: "a"}, time.Now())
	startCLIAgentModelRefresh()
	waitModelRefresh(t)
	signedIn = "b"
	attachInRefresh(t, "antigravity", agyForModels, &cliAgentUsage{AccountFingerprint: "b"}, time.Now())
	if !agyModelsSavedFor("a") {
		t.Error("account A's answer was not saved for A")
	}
	if agyModelsSavedFor("b") {
		t.Error("account A's answer was saved for account B")
	}
}

// Queued for A, but A was not signed in all the way from the question to the
// answer: nobody can say whose list it is.
func TestBackgroundAnswerIsDroppedAfterAnAccountSwitch(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		whenAsked, whenAnswered string
		asked, failed           bool
	}{
		{name: "someone else before it was asked", whenAsked: "b", whenAnswered: "b"},
		{name: "someone else before it answered", whenAsked: "a", whenAnswered: "b", asked: true},
		{name: "someone else before it failed", whenAsked: "a", whenAnswered: "b", asked: true, failed: true},
		{name: "unreadable before it was asked"},
		{name: "unreadable before it answered", whenAsked: "a", asked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked, signedIn := false, tc.whenAsked
			stubModelProbe(t, func(context.Context, []string) (string, bool) {
				asked, signedIn = true, tc.whenAnswered
				return realAntigravityModels, !tc.failed
			})
			stubModelAccount(t, &signedIn)
			refreshAgyModelsFor(t, "a", "")
			if asked != tc.asked {
				t.Errorf("asked = %v, want %v", asked, tc.asked)
			}
			if agyModelsSavedFor("") {
				t.Error("the list was saved")
			}
			if agyModelsCached() {
				t.Error("the outcome was left in the probe cache")
			}
		})
	}
}

// A card that names no account is not a change of account. The list is then
// filed under whoever gave it, as far as that can be read.
func TestBackgroundAnswerForAnUnnamedAccountIsKept(t *testing.T) {
	for _, signedIn := range []string{"", "b"} {
		stubModelProbe(t, func(context.Context, []string) (string, bool) { return realAntigravityModels, true })
		stubModelAccount(t, &signedIn)
		refreshAgyModelsFor(t, "", "")
		if !agyModelsSavedFor("b") {
			t.Errorf("signed in as %q: the list was not saved", signedIn)
		}
		if agyModelsSavedFor("a") != (signedIn == "") {
			t.Errorf("signed in as %q: saved for account A = %v", signedIn, agyModelsSavedFor("a"))
		}
	}
}

// agy keeps its login in the OS keyring, so its card can name A for a while
// after B signed in. The run's own log says whom it listed the models for.
func TestAntigravityListIsWhoseItsOwnLogSays(t *testing.T) {
	a, b := fingerprintAccount("antigravity", "a@example.com"), fingerprintAccount("antigravity", "b@example.com")
	h := helperIsolateLogIndex(t)
	ranAs, signedIn, next := "b@example.com", a, a
	stubModelProbe(t, func(ctx context.Context, _ []string) (string, bool) {
		processStartHookFrom(ctx)(60701)
		h.write(t, helperLogName(time.Now()), helperPIDBlock(60701)+"authenticated successfully as "+ranAs+"\n", time.Now(), false)
		signedIn = next
		return realAntigravityModels, true
	})
	stubModelAccount(t, &signedIn)

	refreshAgyModelsFor(t, a, h.home)
	if agyModelsSavedFor("") || agyModelsCached() {
		t.Fatal("account B's list was kept for account A")
	}
	// A refresh with the time to ask still shows what agy accepts now.
	attach := func(account string) *cliAgentUsage {
		usage := &cliAgentUsage{AccountFingerprint: account}
		attachCLIAgentModelDiscovery(context.Background(), "antigravity", agyForModels, usage, h.home, time.Now())
		return usage
	}
	if usage := attach(a); len(usage.Models) == 0 || agyModelsSavedFor("") {
		t.Fatalf("models = %v, saved = %v; want them shown but not saved as account A's", usage.Models, agyModelsSavedFor(""))
	}
	if attach(b); !agyModelsSavedFor(b) || agyModelsSavedFor(a) {
		t.Fatal("the list was not saved for account B once its card named it")
	}

	// Someone else signing in right after the run does not take the list over.
	resetCLIAgentModelProbeCache()
	ranAs, next = "a@example.com", b
	refreshAgyModelsFor(t, a, h.home)
	if !agyModelsSavedFor(a) || agyModelsSavedFor(b) {
		t.Fatal("account A's list was not saved as A's")
	}
}

// The probe cache is not kept per account: for a while after a switch to B it
// still gives A's list, which must not rule out a model B has.
func TestCachedListIsCompleteOnlyForItsOwnAccount(t *testing.T) {
	stubModelProbe(t, func(context.Context, []string) (string, bool) { return realAntigravityModels, true })
	signedIn := "a"
	stubModelAccount(t, &signedIn)
	refreshAgyModelsFor(t, "a", "")
	for account, complete := range map[string]bool{"a": true, "b": false, "": true} {
		usage := &cliAgentUsage{AccountFingerprint: account}
		attachInRefresh(t, "antigravity", agyForModels, usage, time.Now())
		if len(usage.Models) == 0 || *usage.ModelsExhaustive != complete {
			t.Errorf("card of account %q: models = %v, want them with complete = %v", account, usage.Models, complete)
		}
	}
}

// Claude Code answers the same whoever is signed in, and its account cannot be
// read without a child process.
func TestBackgroundRefreshKeepsAListThatIsEveryones(t *testing.T) {
	stubModelProbe(t, func(context.Context, []string) (string, bool) { return claudeInitializeAnswer(t), true })
	claude := detectedCLIAgent{Detected: true, Path: "/fake/claude", Version: "2.1.354"}
	queueCLIAgentModelRefresh("claudeCode", claude, "a", "")
	startCLIAgentModelRefresh()
	waitModelRefresh(t)
	if _, ok := lastGoodCLIAgentModels("claudeCode", claude, &cliAgentUsage{AccountFingerprint: "a"}, time.Now()); !ok {
		t.Fatal("the list was dropped")
	}
}

func TestEveryCLIAskedInTheBackgroundSaysWhoseListItGives(t *testing.T) {
	stubModelProbe(t, func(context.Context, []string) (string, bool) { return "", false })
	for _, parser := range cliAgentUsageRegistry() {
		attachCLIAgentModelDiscoveryBudgeted(context.Background(), &cliAgentDiscoveryBudget{}, 0,
			parser.Provider(), detectedCLIAgent{Detected: true, Path: "/fake/cli"}, &cliAgentUsage{}, "", time.Now())
	}
	cliAgentModelRefresh.mu.Lock()
	defer cliAgentModelRefresh.mu.Unlock()
	if len(cliAgentModelRefresh.pending) == 0 {
		t.Fatal("no CLI was queued")
	}
	for agentID := range cliAgentModelRefresh.pending {
		if _, ok := cliAgentModelAccounts[agentID]; !ok {
			t.Errorf("cliAgentModelAccounts does not say whose list %s gives", agentID)
		}
	}
}

// The pass compares these accounts with the one on the CLI's usage card, so
// both must name a login the same way.
func TestModelAccountsAreTheOnesTheUsageCardsName(t *testing.T) {
	agySettings := func(t *testing.T, home string) {
		helperWriteJSON(t, filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"), map[string]any{"email": "a@example.com"})
	}
	agyReading := func(storedLogin bool) func(*testing.T, string) {
		return func(t *testing.T, _ string) {
			helperWriteJSON(t, antigravityQuotaCachePath(), antigravityQuotaSnapshot{
				ObservedAt: time.Now().UTC().Format(time.RFC3339), StoredLoginRead: storedLogin,
				Account: "b@example.com", AccountFingerprint: fingerprintAccount("antigravity", "b@example.com"),
				Buckets: []antigravityQuotaBucket{{Group: "Gemini Models", Window: "weekly", RemainingFraction: 0.4, ResetTime: "2126-08-14T00:00:00Z"}},
			})
		}
	}
	for _, tc := range []struct {
		name   string
		parser cliAgentUsageParser
		signIn []func(*testing.T, string)
	}{
		{"antigravity, named by its settings", antigravityUsageParser{}, []func(*testing.T, string){agySettings}},
		{"antigravity, named by its last reading", antigravityUsageParser{}, []func(*testing.T, string){agyReading(false)}},
		{"antigravity, settings older than the stored login", antigravityUsageParser{}, []func(*testing.T, string){agySettings, agyReading(true)}},
		{"antigravity, another account's reading", antigravityUsageParser{}, []func(*testing.T, string){agySettings, agyReading(false)}},
		{"antigravity, legacy config", antigravityUsageParser{}, []func(*testing.T, string){func(t *testing.T, home string) {
			helperWriteJSON(t, filepath.Join(home, ".agy", "config.json"), map[string]any{"account": "a@example.com"})
		}}},
		{"grok", grokUsageParser{}, []func(*testing.T, string){func(t *testing.T, home string) {
			helperWriteJSON(t, filepath.Join(home, ".grok", "auth.json"), map[string]any{"user_id": "acct-1"})
		}}},
		{"grok in GROK_HOME", grokUsageParser{}, []func(*testing.T, string){func(t *testing.T, home string) {
			helperWriteJSON(t, filepath.Join(home, ".grok", "auth.json"), map[string]any{"user_id": "acct-1"})
			t.Setenv("GROK_HOME", helperGrokHomeWithAccount(t, "acct-2"))
		}}},
		{"muse code", museCodeUsageParser{}, []func(*testing.T, string){func(t *testing.T, home string) {
			writeMuseConfig(t, home, "auth.json", museAuthFixture)
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateMuseCode(t)
			t.Setenv("GROK_HOME", "")
			home := helperIsolateLogIndex(t).home
			for _, signIn := range tc.signIn {
				signIn(t, home)
			}
			usage, ok := tc.parser.Parse(home, detectedCLIAgent{Detected: true}, time.Now())
			if !ok || usage.AccountFingerprint == "" {
				t.Fatal("the usage card names no account")
			}
			if got := cliAgentModelAccountNow(tc.parser.Provider(), home, ""); got != usage.AccountFingerprint {
				t.Errorf("model list account = %q, usage card = %q", got, usage.AccountFingerprint)
			}
		})
	}
}

func TestOpenCodeKeepsItsLastModels(t *testing.T) {
	resetCLIAgentModelProbeCache()
	t.Cleanup(resetCLIAgentModelProbeCache)
	now := time.Now()
	detected := detectedCLIAgent{Detected: true, Path: "/fake/opencode", Version: "2.0.0"}
	attachCLIAgentModelDiscovery(context.Background(), "opencode", detected, &cliAgentUsage{Models: []string{"ollama/qwen"}}, "", now)

	unasked := &cliAgentUsage{AuthState: openCodeAuthUnknown}
	attachCLIAgentModelDiscovery(context.Background(), "opencode", detected, unasked, "", now.Add(time.Hour))
	if !reflect.DeepEqual(unasked.Models, []string{"ollama/qwen"}) || len(unasked.ModelDetails) != 1 || unasked.Model != "ollama/qwen" || *unasked.ModelsExhaustive {
		t.Fatalf("got %#v, want the last models", unasked)
	}
	// Carrying a list is not seeing it again: it still ages out.
	if _, ok := lastGoodCLIAgentModels("opencode", detected, unasked, now.Add(lastGoodCLIAgentModelsMaxAge+time.Minute)); ok {
		t.Fatal("a carried list was saved as a new answer")
	}
	none := &cliAgentUsage{Authenticated: authBoolPtr(false), AuthState: openCodeAuthUnauthenticated}
	attachCLIAgentModelDiscovery(context.Background(), "opencode", detected, none, "", now.Add(time.Hour))
	if none.Models != nil || none.ModelDetails != nil {
		t.Fatalf("no usable provider is an answer, not a gap: %#v", none)
	}
}

func TestCodexListNeedsNoTimeBudget(t *testing.T) {
	resetCLIAgentModelProbeCache()
	t.Cleanup(resetCLIAgentModelProbeCache)
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(`model = "gpt-6"`), 0o600); err != nil {
		t.Fatal(err)
	}
	usage := &cliAgentUsage{}
	attachCLIAgentModelDiscoveryBudgeted(context.Background(), &cliAgentDiscoveryBudget{}, 0, "codex", detectedCLIAgent{Detected: true, Path: "/fake/codex"}, usage, "", time.Now())
	if !reflect.DeepEqual(usage.Models, []string{"gpt-6"}) {
		t.Fatalf("models = %v, want Codex's local list with the budget spent", usage.Models)
	}
}

// A Refresh click ends the background child before it asks the CLIs itself,
// holds new passes back meanwhile, and keeps the last good list.
func TestRefreshClickStopsTheBackgroundRefresh(t *testing.T) {
	started, ended := make(chan struct{}), false
	block := false
	stubModelProbe(t, func(ctx context.Context, _ []string) (string, bool) {
		if block {
			close(started)
			<-ctx.Done()
			time.Sleep(20 * time.Millisecond)
			ended = true
			return "", false
		}
		return realAntigravityModels, true
	})
	stubLiveProbes(t)
	attachCLIAgentModelDiscovery(context.Background(), "antigravity", agyForModels, &cliAgentUsage{}, "", time.Now())
	block = true
	queueCLIAgentModelRefresh("antigravity", agyForModels, "", "")
	startCLIAgentModelRefresh()
	<-started

	probeAntigravityQuotaLiveFn = func(context.Context, string, string) string {
		if !ended {
			t.Error("the click started agy while the background child was running")
		}
		queueCLIAgentModelRefresh("antigravity", agyForModels, "", "")
		startCLIAgentModelRefresh()
		cliAgentModelRefresh.mu.Lock()
		defer cliAgentModelRefresh.mu.Unlock()
		if cliAgentModelRefresh.done != nil {
			t.Error("a background pass started during the click")
		}
		return liveProbeOutcomeOK
	}
	runCLIUsageLiveProbes(context.Background())
	if !ended {
		t.Fatal("the click did not stop the background child")
	}
	if _, _, cached := lookupCLIAgentModelDiscoveryEntry("antigravity", agyForModels, time.Now()); cached {
		t.Error("the click must ask again, not read the half-hour cache")
	}
	if _, ok := lastGoodCLIAgentModels("antigravity", agyForModels, &cliAgentUsage{}, time.Now()); !ok {
		t.Error("the click dropped the last good list")
	}
	if cliAgentModelRefresh.paused {
		t.Error("the background refresh stayed paused after the click")
	}
}

func TestUsageRefreshStartsTheBackgroundRefreshOncePublished(t *testing.T) {
	asked := 0
	stubModelProbe(t, func(context.Context, []string) (string, bool) { asked++; return realAntigravityModels, true })
	prevGather := gatherCLIUsageForRefresh
	t.Cleanup(func() { gatherCLIUsageForRefresh = prevGather })
	gatherCLIUsageForRefresh = func(context.Context) ([]cliAgentUsage, []cliAgentUsageError) {
		queueCLIAgentModelRefresh("antigravity", agyForModels, "", "")
		return []cliAgentUsage{{Provider: "antigravity", CollectedAt: "now"}}, nil
	}
	stubRefreshPublish(t, func(resultMsg) bool {
		if asked != 0 {
			t.Error("the CLI was asked before the refresh was published")
		}
		return false
	})
	if err := handleCLIUsageRefreshCommand(context.Background(), nil, commandMsg{ID: "c1", RefreshID: "r1", Ts: 1}, &Config{CommandSecret: "s", AgentID: "a"}); err != nil {
		t.Fatal(err)
	}
	waitModelRefresh(t)
	if asked != 1 {
		t.Fatalf("asked = %d, want one background probe", asked)
	}
}

/* ------------------------------- Claude Code ------------------------------- */

func claudeInitializeAnswer(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/claude_initialize_models_2.1.354.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestClaudeModelsComeFromTheCLIsOwnAnswer(t *testing.T) {
	stubModelProbe(t, func(ctx context.Context, args []string) (string, bool) {
		if !reflect.DeepEqual(args, claudeModelsArgs) || ctx.Value(cliAgentModelProbeStdinKey{}) != claudeModelsQuestion {
			t.Errorf("unexpected probe %v", args)
		}
		return claudeInitializeAnswer(t), true
	})
	usage := &cliAgentUsage{Provider: "claudeCode", CollectedAt: "now"}
	attachCLIAgentModelDiscovery(context.Background(), "claudecode", detectedCLIAgent{Detected: true, Path: "/fake/claude"}, usage, "", time.Now())
	scale := []string{"low", "medium", "high", "xhigh", "max"}
	want := []cliAgentModelDetail{
		{ID: "fable", Label: "Fable", Efforts: scale},
		{ID: "opus", Label: "Opus", Efforts: scale},
		{ID: "sonnet", Label: "Sonnet", Efforts: scale},
		{ID: "haiku", Label: "Haiku", Efforts: scale},
		{ID: "claude-fable-5-2", Label: "Fable 5.2", Efforts: scale},
		{ID: "claude-opus-5-6", Label: "Opus 5.6", Efforts: scale},
		{ID: "claude-sonnet-5-6", Label: "Sonnet 5.6", Efforts: scale},
		{ID: "claude-haiku-5-5", Label: "Haiku 5.5", Efforts: scale},
	}
	if !reflect.DeepEqual(usage.ModelDetails, want) || *usage.ModelsExhaustive {
		t.Fatalf("details = %#v", usage.ModelDetails)
	}
	if _, err := canonicalProvider(*usage); err != nil {
		t.Fatalf("the receipt rejects the list: %v", err)
	}
}

func TestParseClaudeModelsEdges(t *testing.T) {
	answer := func(rows ...claudeModelRow) string {
		raw, err := json.Marshal(map[string]any{"response": map[string]any{
			"request_id": claudeModelsRequestID, "response": map[string]any{"models": rows},
		}})
		if err != nil {
			t.Fatal(err)
		}
		return "a warning on stderr\n" + string(raw) + "\n"
	}
	got, ok := parseClaudeModels(answer(
		claudeModelRow{Value: "opus", ResolvedModel: "my-gateway-model", DisplayName: "Opus", Description: "Custom model", SupportsEffort: true, SupportedEffortLevels: []string{"high", "low"}},
		claudeModelRow{Value: "sonnet", ResolvedModel: "my-gateway-model", DisplayName: "Sonnet", Description: "Custom model", SupportsEffort: true},
		claudeModelRow{Value: "haiku", ResolvedModel: "claude-haiku-4-5", DisplayName: "Haiku", Description: "Haiku 4.5 · Fast"},
	))
	want := []cliAgentModelDetail{
		{ID: "fable", Label: "Fable"},
		{ID: "opus", Label: "Opus", Efforts: []string{"low", "high"}},
		{ID: "sonnet", Label: "Sonnet"},
		{ID: "haiku", Label: "Haiku", NoEffort: true},
		{ID: "my-gateway-model", Efforts: []string{"low", "high"}},
		{ID: "claude-haiku-4-5", Label: "Haiku 4.5", NoEffort: true},
	}
	if !ok || !reflect.DeepEqual(got.Models, want) {
		t.Fatalf("got %#v", got.Models)
	}
	if got, _ := parseClaudeModels(answer(claudeModelRow{Value: "haiku", ResolvedModel: "x"})); got.Models[3].NoEffort {
		t.Error("an answer that names no scale at all has not said a model takes none")
	}
	other := strings.Replace(claudeInitializeAnswer(t), claudeModelsRequestID, "someone-else", 1)
	if _, ok := parseClaudeModels(other); ok {
		t.Error("the answer to another request was read")
	}
}

func TestClaudeModelsFallBackToHelpThenToTheAliases(t *testing.T) {
	helpOK := true
	stubModelProbe(t, func(_ context.Context, args []string) (string, bool) {
		if args[0] == "--help" {
			return realClaudeHelp, helpOK
		}
		return "error: unknown option '--bare'", false
	})
	claude := detectedCLIAgent{Detected: true, Path: "/fake/claude"}
	usage := &cliAgentUsage{}
	attachCLIAgentModelDiscovery(context.Background(), "claudecode", claude, usage, "", time.Now())
	if len(usage.ModelDetails) != len(claudeModelAliases) || len(usage.ModelDetails[0].Efforts) == 0 {
		t.Fatalf("details = %#v, want the aliases with the help scale", usage.ModelDetails)
	}

	resetCLIAgentModelProbeCache()
	helpOK = false
	usage = &cliAgentUsage{}
	attachCLIAgentModelDiscovery(context.Background(), "claudecode", claude, usage, "", time.Now())
	if !reflect.DeepEqual(usage.ModelDetails, claudeModelAliases) {
		t.Fatalf("details = %#v, want the bare aliases", usage.ModelDetails)
	}
	if _, ok := lastGoodCLIAgentModels("claudecode", claude, usage, time.Now()); ok {
		t.Fatal("the fixed aliases were saved as an answer")
	}
}

func TestRunCLIAgentModelProbeFeedsStdin(t *testing.T) {
	// The mock echoes its input, read to the end, and fails without one.
	env := setEnvVar(os.Environ(), mockCLIEnvVar, "codex-reads-stdin")
	out, ok := runCLIAgentModelProbe(withCLIAgentModelProbeStdin(context.Background(), "the question\n"), os.Args[0], env)
	if !ok || !strings.Contains(out, "echo: the question") {
		t.Fatalf("ok=%v out=%q, want the input the command was given", ok, out)
	}
}

/* -------------------------------- Muse Code -------------------------------- */

func TestMuseCodeModelQuestionHasATimeLimit(t *testing.T) {
	isolateMuseCode(t)
	bounded := false
	startMuseCodeMSPFn = func(ctx context.Context, _ string, _ func(string, json.RawMessage)) (*museCodeMSPClient, error) {
		_, bounded = ctx.Deadline()
		return nil, context.DeadlineExceeded
	}
	discoverMuseCodeModels(context.Background(), detectedCLIAgent{Detected: true, Path: "/fake/muse"})
	if !bounded {
		t.Fatal("a muse host that never answers would hold up the whole gather")
	}
}

// An old list is still shown when `muse serve` cannot answer, but it may no
// longer rule a model out.
func TestOnlyAFreshMuseCodeListIsComplete(t *testing.T) {
	isolateMuseCode(t)
	saved := time.Now()
	saveMuseCodeModelsCache("1.4.0", "account", cliAgentModelDiscovery{Models: []cliAgentModelDetail{{ID: "m"}}, Exhaustive: true}, saved)
	for _, c := range []struct {
		at       time.Time
		complete bool
	}{{saved, true}, {saved.Add(museCodeModelsCacheMaxAge), false}} {
		list, fresh, ok := loadMuseCodeModelsCache("1.4.0", "account", c.at)
		if !ok || len(list.Models) != 1 || list.Exhaustive != c.complete || fresh != c.complete {
			t.Errorf("after %s: list = %+v, fresh = %v, ok = %v", c.at.Sub(saved), list, fresh, ok)
		}
	}
}

func TestMuseCodeSavedModelsSurviveAnUnreadableVersion(t *testing.T) {
	isolateMuseCode(t)
	now := time.Now()
	saveMuseCodeModelsCache("1.4.0", "account", cliAgentModelDiscovery{Models: []cliAgentModelDetail{{ID: "m"}}}, now)
	if _, fresh, ok := loadMuseCodeModelsCache("", "account", now); !ok || !fresh {
		t.Error("an unreadable version hid the saved list")
	}
	if _, _, ok := loadMuseCodeModelsCache("1.5.0", "account", now); ok {
		t.Error("another version's list was reused")
	}
}
