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

// The probe cache does not know the account, so it can still hold account A's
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
	a, b := &cliAgentUsage{AccountFingerprint: "a"}, &cliAgentUsage{AccountFingerprint: "b"}
	attachInRefresh(t, "antigravity", agyForModels, a, time.Now())
	startCLIAgentModelRefresh()
	waitModelRefresh(t)
	attachInRefresh(t, "antigravity", agyForModels, b, time.Now())
	if _, ok := lastGoodCLIAgentModels("antigravity", agyForModels, a, time.Now()); !ok {
		t.Error("account A's answer was not saved for A")
	}
	if _, ok := lastGoodCLIAgentModels("antigravity", agyForModels, b, time.Now()); ok {
		t.Error("account A's answer was saved for account B")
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
