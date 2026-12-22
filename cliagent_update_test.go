package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2"
)

// updateBench is a computer whose CLI version is a variable and whose
// installers are a function: no test here starts a process.
type updateBench struct {
	mu        sync.Mutex
	installed string
	calls     []cliUpdateCall
	refreshes int
	smokes    int
	smoke     cliSmokeResult
	// onRun stands in for npm; nil installs whatever version is asked for.
	onRun func(b *updateBench, call cliUpdateCall) cliUpdateReply
}

func (b *updateBench) version() string { b.mu.Lock(); defer b.mu.Unlock(); return b.installed }

func (b *updateBench) installs() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, c := range b.calls {
		if !c.Capture {
			n++
		}
	}
	return n
}

func versionWord(call cliUpdateCall) string {
	last := call.Args[len(call.Args)-1]
	return last[strings.LastIndex(last, "@")+1:]
}

func swap[T any](t *testing.T, target *T, value T) {
	t.Helper()
	old := *target
	*target = value
	t.Cleanup(func() { *target = old })
}

// newUpdateBench is Codex 1.0.0 from npm, healthy and idle.
func newUpdateBench(t *testing.T) *updateBench {
	t.Helper()
	b := &updateBench{installed: "1.0.0", smoke: cliSmokeResult{CliID: "codex", Status: cliSmokeStatusSuccess}}
	f := fakeInstall{goos: "linux", home: "/home/dev",
		links: []string{"/p/bin/codex", "/p/lib/node_modules/@openai/codex/bin/codex.js"},
		files: map[string]string{"/p/bin/npm": "", "/p/lib/node_modules/@openai/codex/package.json": "{}"}}
	swap(t, &cliUpdateHost, f.host)
	provider := cliSmokeProviders["codex"]
	original := provider
	provider.resolvePath = func() string { return "/p/bin/codex" }
	provider.probeVersion = func(string) string {
		if v := b.version(); v != "" {
			return "codex-cli " + v
		}
		return ""
	}
	cliSmokeProviders["codex"] = provider
	t.Cleanup(func() { cliSmokeProviders["codex"] = original })
	swap(t, &cliUpdateSmoke, func(context.Context, string) cliSmokeResult { b.smokes++; return b.smoke })
	swap(t, &cliUpdateInUse, func(string) bool { return false })
	swap(t, &cliUpdateProbeSleep, func() {})
	swap(t, &refreshMachineInfoAfterCatalogUpdate, func() { b.refreshes++ })
	swap(t, &runCLIUpdateCommand, func(_ context.Context, call cliUpdateCall) cliUpdateReply {
		b.mu.Lock()
		b.calls = append(b.calls, call)
		b.mu.Unlock()
		if call.Capture {
			return cliUpdateReply{stdout: []byte(versionWordOf(call.Args[1]) + "\n")}
		}
		if b.onRun != nil {
			return b.onRun(b, call)
		}
		b.mu.Lock()
		b.installed = versionWord(call)
		b.mu.Unlock()
		return cliUpdateReply{}
	})
	resetCLIUpdateRuns()
	t.Cleanup(resetCLIUpdateRuns)
	return b
}

func versionWordOf(pkg string) string { return pkg[strings.LastIndex(pkg, "@")+1:] }

func resetCLIUpdateRuns() {
	cliUpdateMu.Lock()
	cliUpdateCurrent, cliUpdateRuns, cliUpdateOrder = nil, map[string]*cliUpdateRun{}, nil
	cliUpdateMu.Unlock()
}

func (b *updateBench) set(v string) { b.mu.Lock(); b.installed = v; b.mu.Unlock() }

func updateCmd(id string, args ...string) commandMsg {
	return commandMsg{ID: id, WorkspaceID: "ws-1", UID: "uid-1", RefreshID: "refresh-" + id, Command: cliUpdateCommand, Args: args}
}

var signedCfg = &Config{AgentID: "agent-9", CommandSecret: "secret"}

func TestRunCLIUpdate_MovesToTheExactVersion(t *testing.T) {
	b := newUpdateBench(t)
	got := runCLIUpdate(context.Background(), []string{"codex", "1.2.0"})
	if got.Outcome != "updated" || got.Diagnostic != "" || got.Method != "npm" || got.FromVersion != "1.0.0" ||
		got.ToVersion != "1.2.0" || got.InstalledVersion != "1.2.0" || got.Smoke == nil {
		t.Fatalf("got %+v", got)
	}
	if b.installs() != 1 || b.refreshes != 1 {
		t.Fatalf("installs %d, refreshes %d; want 1 and 1", b.installs(), b.refreshes)
	}
}

func TestRunCLIUpdate_RefusalsInstallNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		prep func(t *testing.T, b *updateBench)
		want string
	}{
		{"no version", []string{"codex"}, nil, cliUpdateDiagInvalidRequest},
		{"an extra word", []string{"codex", "1.2.0", "--force"}, nil, cliUpdateDiagInvalidRequest},
		{"a tag", []string{"codex", "latest"}, nil, cliUpdateDiagInvalidVersion},
		{"an option", []string{"codex", "--help"}, nil, cliUpdateDiagInvalidVersion},
		{"a CLI we do not know", []string{"bash", "1.2.0"}, nil, cliUpdateDiagUnknownCLI},
		{"a CLI that updates itself", []string{"antigravity", "1.2.0"}, nil, cliUpdateDiagUnknownCLI},
		{"an older version", []string{"codex", "0.9.9"}, nil, cliUpdateDiagDowngradeRefused},
		{"not installed", []string{"codex", "1.2.0"}, func(_ *testing.T, b *updateBench) { b.set("") }, cliUpdateDiagBinaryMissing},
		{"in use", []string{"codex", "1.2.0"}, func(t *testing.T, _ *updateBench) {
			swap(t, &cliUpdateInUse, func(string) bool { return true })
		}, cliUpdateDiagInUse},
		{"an install we do not recognise", []string{"codex", "1.2.0"}, func(t *testing.T, _ *updateBench) {
			swap(t, &cliUpdateHost, fakeInstall{goos: "linux", links: []string{"/opt/codex"}}.host)
		}, cliUpdateDiagUnsupportedInstall},
		{"a version npm does not have", []string{"codex", "1.2.0"}, func(t *testing.T, _ *updateBench) {
			swap(t, &runCLIUpdateCommand, func(_ context.Context, call cliUpdateCall) cliUpdateReply {
				if !call.Capture {
					t.Error("installed a version npm does not have")
				}
				return cliUpdateReply{stderr: []byte("npm error code E404"), err: errors.New("exit 1")}
			})
		}, cliUpdateDiagVersionNotAvailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newUpdateBench(t)
			if tc.prep != nil {
				tc.prep(t, b)
			}
			got := runCLIUpdate(context.Background(), tc.args)
			if got.Outcome != "refused" || got.Diagnostic != tc.want {
				t.Fatalf("got %+v, want refused/%s", got, tc.want)
			}
			if b.installs() != 0 || b.smokes != 0 || b.refreshes != 0 {
				t.Fatalf("a refusal did work: installs %d, smokes %d, refreshes %d", b.installs(), b.smokes, b.refreshes)
			}
		})
	}
}

func TestRunCLIUpdate_EqualIsAlreadyCurrentWithoutATurn(t *testing.T) {
	b := newUpdateBench(t)
	got := runCLIUpdate(context.Background(), []string{"codex", "1.0.0"})
	if got.Outcome != "alreadyCurrent" || got.InstalledVersion != "1.0.0" || len(b.calls) != 0 || b.smokes != 0 {
		t.Fatalf("got %+v, calls %d, smokes %d", got, len(b.calls), b.smokes)
	}
}

func TestRunCLIUpdate_FailuresPutTheOldVersionBack(t *testing.T) {
	failed := cliUpdateReply{err: errors.New("exit 1")}
	for _, tc := range []struct {
		name          string
		onRun         func(b *updateBench, call cliUpdateCall) cliUpdateReply
		outcome, diag string
		installs      int
	}{
		{"install failed, nothing changed", func(*updateBench, cliUpdateCall) cliUpdateReply { return failed },
			"rolledBack", cliUpdateDiagInstallFailed, 1},
		{"install timed out half-way", func(b *updateBench, call cliUpdateCall) cliUpdateReply {
			if versionWord(call) == "1.2.0" {
				b.set("")
				return cliUpdateReply{err: errors.New("killed"), timedOut: true}
			}
			b.set(versionWord(call))
			return cliUpdateReply{}
		}, "rolledBack", cliUpdateDiagInstallTimeout, 2},
		{"another version arrived", func(b *updateBench, call cliUpdateCall) cliUpdateReply {
			if versionWord(call) == "1.2.0" {
				b.set("1.3.0")
			} else {
				b.set(versionWord(call))
			}
			return cliUpdateReply{}
		}, "rolledBack", cliUpdateDiagVersionMismatch, 2},
		{"the old one does not come back", func(b *updateBench, _ cliUpdateCall) cliUpdateReply { b.set(""); return failed },
			"failed", cliUpdateDiagRollbackFailed, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newUpdateBench(t)
			b.onRun = tc.onRun
			got := runCLIUpdate(context.Background(), []string{"codex", "1.2.0"})
			if got.Outcome != tc.outcome || got.Diagnostic != tc.diag || got.InstalledVersion != b.version() {
				t.Fatalf("got %+v, want %s/%s with %q", got, tc.outcome, tc.diag, b.version())
			}
			if b.installs() != tc.installs || b.refreshes != 1 {
				t.Fatalf("installs %d, refreshes %d; want %d and 1", b.installs(), b.refreshes, tc.installs)
			}
		})
	}
}

func TestRunCLIUpdate_AnInstallerThatComplainsButInstalledIsJudgedByTheVersion(t *testing.T) {
	b := newUpdateBench(t)
	b.onRun = func(b *updateBench, call cliUpdateCall) cliUpdateReply {
		b.set(versionWord(call))
		return cliUpdateReply{err: errors.New("exit 1")}
	}
	if got := runCLIUpdate(context.Background(), []string{"codex", "1.2.0"}); got.Outcome != "updated" || b.smokes != 1 {
		t.Fatalf("got %+v, smokes %d", got, b.smokes)
	}
}

func TestRunCLIUpdate_SmokeClasses(t *testing.T) {
	for diag, broken := range map[string]bool{
		cliSmokeDiagnosticFlagRejected: true, cliSmokeDiagnosticFramingRejected: true, cliSmokeDiagnosticNoEnvelope: true,
		cliSmokeDiagnosticNoOutput: true, cliSmokeDiagnosticLaunchError: true, cliSmokeDiagnosticBinaryMissing: true,
		cliSmokeDiagnosticTimeout: true, cliSmokeDiagnosticMarkerMismatch: true,
		cliSmokeDiagnosticNotLoggedIn: false, cliSmokeDiagnosticAuthError: false, cliSmokeDiagnosticProviderError: false,
		cliSmokeDiagnosticInternal: false,
	} {
		t.Run(diag, func(t *testing.T) {
			b := newUpdateBench(t)
			b.smoke = cliSmokeResult{CliID: "codex", Status: cliSmokeStatusFailed, Diagnostic: diag}
			got := runCLIUpdate(context.Background(), []string{"codex", "1.2.0"})
			want, wantDiag, version := "updated", "", "1.2.0"
			if broken {
				want, wantDiag, version = "rolledBack", cliUpdateDiagSmokeFailed, "1.0.0"
			}
			if got.Outcome != want || got.Diagnostic != wantDiag || got.InstalledVersion != version || got.Smoke == nil || got.Smoke.Diagnostic != diag {
				t.Fatalf("got %+v, want %s at %s", got, want, version)
			}
		})
	}
}

func TestRunCLIUpdate_ASlowFirstStartIsNotABrokenVersion(t *testing.T) {
	b := newUpdateBench(t)
	provider := cliSmokeProviders["codex"]
	probe, silent := provider.probeVersion, 6
	provider.probeVersion = func(p string) string {
		if b.version() == "1.2.0" && silent > 0 {
			silent--
			return ""
		}
		return probe(p)
	}
	cliSmokeProviders["codex"] = provider
	if got := runCLIUpdate(context.Background(), []string{"codex", "1.2.0"}); got.Outcome != "updated" || b.installs() != 1 {
		t.Fatalf("got %+v, installs %d", got, b.installs())
	}
}

func brewBench(t *testing.T, current string) *updateBench {
	t.Helper()
	b := newUpdateBench(t)
	swap(t, &cliUpdateHost, fakeInstall{goos: "darwin", home: "/Users/dev",
		links: []string{"/b/bin/codex", "/b/Caskroom/codex/1.0.0/codex"},
		files: map[string]string{"/b/bin/brew": "", "/b/Caskroom/codex/.metadata/INSTALL_RECEIPT.json": caskReceipt}}.host)
	swap(t, &runCLIUpdateCommand, func(_ context.Context, call cliUpdateCall) cliUpdateReply {
		b.calls = append(b.calls, call)
		switch call.Args[0] {
		case "info":
			return cliUpdateReply{stdout: []byte(`{"formulae":[],"casks":[{"version":"` + current + `"}]}`)}
		case "upgrade":
			b.set(current)
		}
		return cliUpdateReply{}
	})
	return b
}

func TestRunCLIUpdate_HomebrewOnlyWhenItsCurrentVersionIsTheOne(t *testing.T) {
	b := brewBench(t, "1.3.0")
	if got := runCLIUpdate(context.Background(), []string{"codex", "1.2.0"}); got.Outcome != "refused" || got.Diagnostic != cliUpdateDiagVersionNotAvailable || b.version() != "1.0.0" {
		t.Fatalf("got %+v at %s", got, b.version())
	}
	b = brewBench(t, "1.2.0")
	if got := runCLIUpdate(context.Background(), []string{"codex", "1.2.0"}); got.Outcome != "updated" || got.Method != "brew" {
		t.Fatalf("got %+v", got)
	}
	var order []string
	for _, c := range b.calls {
		order = append(order, c.Args[0])
	}
	if strings.Join(order, " ") != "update info upgrade" {
		t.Fatalf("brew ran %v; the catalog must be fresh before it is asked", order)
	}
}

func TestRunCLIUpdate_HomebrewCannotGoBackAndSaysSo(t *testing.T) {
	b := brewBench(t, "1.2.0")
	b.smoke = cliSmokeResult{Status: cliSmokeStatusFailed, Diagnostic: cliSmokeDiagnosticNoEnvelope}
	got := runCLIUpdate(context.Background(), []string{"codex", "1.2.0"})
	if got.Outcome != "failed" || got.Diagnostic != cliUpdateDiagRollbackUnavailable || got.InstalledVersion != "1.2.0" {
		t.Fatalf("got %+v", got)
	}
}

func TestHandleCLIUpdateCommand_PublishesOneCorrelatedResult(t *testing.T) {
	newUpdateBench(t)
	published := capturePublishes(t)
	if err := handleCLIUpdateCommand(context.Background(), nil, updateCmd("a", "codex", "1.2.0"), signedCfg); err != nil {
		t.Fatal(err)
	}
	if len(*published) != 1 {
		t.Fatalf("published %d results", len(*published))
	}
	res := (*published)[0]
	if res.Type != "__cli_update_result__" || res.ID != "a" || res.RefreshID != "refresh-a" || res.AgentID != "agent-9" ||
		res.UID != "uid-1" || res.Status != "success" || res.Output != "" || res.Smoke != nil || res.Update == nil {
		t.Fatalf("got %+v", res)
	}
	raw, _ := json.Marshal(res.Update)
	var keys map[string]any
	_ = json.Unmarshal(raw, &keys)
	for _, key := range []string{"cliId", "method", "fromVersion", "toVersion", "installedVersion", "outcome", "smoke", "durationMs"} {
		if _, ok := keys[key]; !ok {
			t.Errorf("update has no %q: %s", key, raw)
		}
	}
}

func TestHandleCLIUpdateCommand_UnsignedIsRefused(t *testing.T) {
	b := newUpdateBench(t)
	published := capturePublishes(t)
	for i, cfg := range []*Config{nil, {AgentID: "agent-9"}} {
		if err := handleCLIUpdateCommand(context.Background(), nil, updateCmd("a", "codex", "1.2.0"), cfg); err != nil {
			t.Fatal(err)
		}
		if res := (*published)[i]; res.Status != "error" || res.Update.Outcome != "refused" || res.Update.Diagnostic != cliUpdateDiagUnsigned {
			t.Fatalf("got %+v", res.Update)
		}
	}
	if len(b.calls) != 0 {
		t.Fatal("an unsigned command started a process")
	}
}

func TestHandleCLIUpdateCommand_PanicStillPublishesOnce(t *testing.T) {
	for _, during := range []string{"before the install", "during the install"} {
		t.Run(during, func(t *testing.T) {
			b := newUpdateBench(t)
			want := "failed"
			if during == "before the install" {
				want = "refused"
				swap(t, &cliUpdateInUse, func(string) bool { panic("/Users/dev/secret") })
			} else {
				b.onRun = func(*updateBench, cliUpdateCall) cliUpdateReply { panic("/Users/dev/secret") }
			}
			published := capturePublishes(t)
			if err := handleCLIUpdateCommand(context.Background(), nil, updateCmd("a", "codex", "1.2.0"), signedCfg); err != nil {
				t.Fatal(err)
			}
			if len(*published) != 1 || (*published)[0].Update.Outcome != want || (*published)[0].Update.Diagnostic != cliUpdateDiagInternal {
				t.Fatalf("published %+v", *published)
			}
			// The slot is free again.
			if _, mine := beginCLIUpdate("next"); !mine {
				t.Fatal("a panic kept the update slot")
			}
		})
	}
}

func TestHandleCLIUpdateCommand_OneAtATimeAndARedeliveryNeverInstallsTwice(t *testing.T) {
	b := newUpdateBench(t)
	entered, release := make(chan struct{}), make(chan struct{})
	b.onRun = func(b *updateBench, call cliUpdateCall) cliUpdateReply {
		close(entered)
		<-release
		b.set(versionWord(call))
		return cliUpdateReply{}
	}
	var mu sync.Mutex
	var published []resultMsg
	swap(t, &publishMsg, func(_ context.Context, _ *pubsub.Publisher, res resultMsg) error {
		mu.Lock()
		defer mu.Unlock()
		published = append(published, res)
		return nil
	})
	first := updateCmd("a", "codex", "1.2.0")
	done := make(chan error, 2)
	go func() { done <- handleCLIUpdateCommand(context.Background(), nil, first, signedCfg) }()
	<-entered
	// Another command meanwhile is refused at once.
	if err := handleCLIUpdateCommand(context.Background(), nil, updateCmd("b", "codex", "1.2.0"), signedCfg); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(published) != 1 || published[0].Update.Diagnostic != cliUpdateDiagUpdateRunning || published[0].Update.CliID != "codex" {
		t.Fatalf("published %+v", published)
	}
	mu.Unlock()
	// The same command meanwhile waits for the first and adds nothing.
	go func() { done <- handleCLIUpdateCommand(context.Background(), nil, first, signedCfg) }()
	select {
	case <-done:
		t.Fatal("a redelivery did not wait for the running update")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if len(published) != 2 {
		t.Fatalf("published %d results, want one per command", len(published))
	}
	// After it ended, the same command gets the same answer again.
	if err := handleCLIUpdateCommand(context.Background(), nil, first, signedCfg); err != nil {
		t.Fatal(err)
	}
	if len(published) != 3 || published[2].Update.Outcome != "updated" || b.installs() != 1 {
		t.Fatalf("redelivery: %+v, installs %d", published[len(published)-1].Update, b.installs())
	}
}

func TestHandleCLIUpdateCommand_FailedPublishIsRetriedWithoutASecondInstall(t *testing.T) {
	b := newUpdateBench(t)
	fail := true
	swap(t, &publishMsg, func(context.Context, *pubsub.Publisher, resultMsg) error {
		if fail {
			return errors.New("offline")
		}
		return nil
	})
	cmd := updateCmd("a", "codex", "1.2.0")
	if isKnownCLIUpdate(cmd) {
		t.Fatal("an update never seen would skip the staleness gate")
	}
	if handleCLIUpdateCommand(context.Background(), nil, cmd, signedCfg) == nil {
		t.Fatal("a lost answer was acknowledged")
	}
	other := cmd
	other.Command = "git"
	if !isKnownCLIUpdate(cmd) || isKnownCLIUpdate(other) || isKnownCLIUpdate(updateCmd("b", "codex", "1.2.0")) {
		t.Fatal("only the redelivery of this update may pass the staleness gate late")
	}
	fail = false
	if err := handleCLIUpdateCommand(context.Background(), nil, cmd, signedCfg); err != nil || b.installs() != 1 {
		t.Fatalf("err %v, installs %d", err, b.installs())
	}
}

func TestHandleCLIUpdateCommand_OutlivesTheReceiveLoop(t *testing.T) {
	b := newUpdateBench(t)
	published := capturePublishes(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	run := runCLIUpdateCommand
	swap(t, &runCLIUpdateCommand, func(ctx context.Context, call cliUpdateCall) cliUpdateReply {
		if ctx.Err() != nil {
			t.Error("the installer was started under a cancelled context")
		}
		return run(ctx, call)
	})
	if err := handleCLIUpdateCommand(ctx, nil, updateCmd("a", "codex", "1.2.0"), signedCfg); err != nil ||
		(*published)[0].Update.Outcome != "updated" || b.version() != "1.2.0" {
		t.Fatalf("err %v, published %+v", err, *published)
	}
}

func TestCLIUpdateCommand_StaleDeliveryNeverRuns(t *testing.T) {
	aged := func(age, window time.Duration) commandMsg {
		ts := time.Now().Add(-age).UnixMilli()
		return commandMsg{Command: cliUpdateCommand, Ts: ts, DeliveryExpiresAt: ts + window.Milliseconds()}
	}
	if isInternalDemandCommand(cliUpdateCommand) {
		t.Fatal("the update is exempt from the staleness gate")
	}
	if !staleUnderOwnWindow(aged(3*time.Hour, 24*time.Hour)) || !staleUnderOwnWindow(aged(61*time.Second, 0)) {
		t.Fatal("a late update was admitted")
	}
	if staleUnderOwnWindow(aged(90*time.Second, 120*time.Second)) {
		t.Fatal("an update inside its signed window was refused")
	}
}

func TestCLIUpdateCommand_IsAWorkStartForTheDrain(t *testing.T) {
	resetDrainState(t)
	t.Cleanup(func() { resetDrainState(t) })
	cmd := updateCmd("a", "codex", "1.2.0")
	admitted, release := admitWork(cmd)
	if !admitted || release == nil || ActiveWork() != 1 {
		t.Fatal("a running update must hold this app's own update back")
	}
	release()
	closeAdmission("attempt")
	if admitted, _ := admitWork(cmd); admitted {
		t.Fatal("an update was admitted while this app is about to restart")
	}
}

func TestCLIUpdateCommand_IsOnTheInternalAllowlist(t *testing.T) {
	if !strings.Contains(defaultAllowlistText(t), "\n"+cliUpdateCommand+"\n") {
		t.Fatal("missing from allowlist.go's Internal Commands")
	}
}

func defaultAllowlistText(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("allowlist.go")
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(raw), "\r\n", "\n")
}

func TestCLIHasLiveSession(t *testing.T) {
	swap(t, &globalSessionManager, &SessionManager{sessions: map[string]*CLISession{"s": {Command: `C:\npm\codex.cmd`}}})
	if !cliHasLiveSession("codex") || cliHasLiveSession("grok") {
		t.Fatal("a running codex session must block codex and nothing else")
	}
}

func TestCLIUpdateCapability_ListsOnlyWhatItCanMove(t *testing.T) {
	newUpdateBench(t)
	for cliID, original := range cliSmokeProviders {
		if cliID == "codex" {
			continue
		}
		stub := original
		stub.resolvePath = func() string { return "" }
		cliSmokeProviders[cliID] = stub
		t.Cleanup(func() { cliSmokeProviders[cliID] = original })
	}
	got := detectCLIUpdateCapability()
	raw, _ := json.Marshal(got)
	if string(raw) != `{"version":1,"agents":{"codex":{"method":"npm"}}}` {
		t.Fatalf("got %s", raw)
	}
	swap(t, &cliUpdateHost, fakeInstall{goos: "linux", links: []string{"/opt/codex"}}.host)
	empty := detectCLIUpdateCapability()
	if len(empty.Agents) != 0 || sameCLIUpdateCapability(got, empty) || !sameCLIUpdateCapability(got, got) {
		t.Fatalf("got %+v", empty)
	}
}

func TestCLIUpdateEnv_PackageManagersGetNoProviderKeys(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "k1")
	t.Setenv("OPENAI_API_KEY", "k2")
	t.Setenv("XAI_API_KEY", "k3")
	install := cliInstall{method: cliInstallNpm, manager: filepath.Join("node", "bin", "npm"), launcher: filepath.Join("p", "codex")}
	env := install.env()
	for _, entry := range env {
		if strings.Contains(entry, "_API_KEY=k") {
			t.Errorf("npm got %s", strings.SplitN(entry, "=", 2)[0])
		}
	}
	if !strings.HasPrefix(cliUpdateEnvValue(env, "PATH"), filepath.Join("node", "bin")+string(os.PathListSeparator)) {
		t.Error("npm must find the node beside it first")
	}
}

func TestKeepGrokAutoUpdate(t *testing.T) {
	grok := cliInstall{cliID: "grok", method: cliInstallNative}
	before := "[cli]\ninstaller = \"internal\"\nauto_update = true\n\n[ui]\ntheme = \"x\"\n"
	for name, tc := range map[string]struct{ after, want string }{
		"only the switch changed":  {strings.Replace(before, "= true", "= false", 1), before},
		"something else did too":   {"[cli]\nauto_update = false\n", "[cli]\nauto_update = false\n"},
		"the switch was added new": {before + "auto_update = false\n", before},
	} {
		t.Run(name, func(t *testing.T) {
			config := filepath.Join(t.TempDir(), "config.toml")
			_ = os.WriteFile(config, []byte(before), 0o600)
			restore := keepGrokAutoUpdate(grok, config)
			_ = os.WriteFile(config, []byte(tc.after), 0o600)
			restore()
			if got, _ := os.ReadFile(config); string(got) != tc.want {
				t.Fatalf("config is %q, want %q", got, tc.want)
			}
		})
	}
}

// Seen on Windows: the installer wrote CRLF, `grok update` wrote LF back.
func TestKeepGrokAutoUpdate_WindowsLineEndings(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.toml")
	before := "[cli]\r\ninstaller = \"internal\"\r\n"
	_ = os.WriteFile(config, []byte(before), 0o600)
	restore := keepGrokAutoUpdate(cliInstall{cliID: "grok", method: cliInstallNative}, config)
	_ = os.WriteFile(config, []byte("[cli]\ninstaller = \"internal\"\nauto_update = false\n"), 0o600)
	restore()
	if got, _ := os.ReadFile(config); string(got) != before {
		t.Fatalf("config is %q, want %q", got, before)
	}
}

// Seen on Windows: the vendor's installer leaves its directory off PATH.
func TestResolveClaudePath_FindsTheInstallerCopyOffPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", t.TempDir())
	if got := resolveClaudePath(); got != "claude" {
		t.Fatalf("with no install: %q", got)
	}
	name := "claude"
	if runtime.GOOS == "windows" {
		name = "claude.exe"
	}
	want := filepath.Join(home, ".local", "bin", name)
	_ = os.MkdirAll(filepath.Dir(want), 0o755)
	_ = os.WriteFile(want, []byte("stub"), 0o755)
	if got := resolveClaudePath(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestOpenCodeCopy_ComesBackAsItWas(t *testing.T) {
	real := filepath.Join(t.TempDir(), "opencode")
	_ = os.WriteFile(real, []byte("old"), 0o755)
	if err := saveOpenCodeCopy(real); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(real, []byte("new and broken"), 0o755)
	if err := restoreOpenCodeCopy(real); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(real)
	info, _ := os.Stat(real)
	if string(raw) != "old" || runtime.GOOS != "windows" && info.Mode().Perm() != 0o755 {
		t.Fatalf("restored %q with mode %v", raw, info.Mode())
	}
}

// The real runner, on a harmless shell line: no output is kept
// unless asked for, and a timeout is told apart from a failure.
func TestExecCLIUpdateCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh")
	}
	run := func(script string, capture bool, timeout time.Duration) cliUpdateReply {
		return execCLIUpdateCommand(context.Background(), cliUpdateCall{
			Path: "/bin/sh", Args: []string{"-c", script}, Env: os.Environ(), Capture: capture, Timeout: timeout})
	}
	if r := run("echo hello", true, 10*time.Second); r.err != nil || strings.TrimSpace(string(r.stdout)) != "hello" {
		t.Fatalf("got %+v", r)
	}
	if r := run("echo hello; exit 3", false, 10*time.Second); r.err == nil || r.timedOut || len(r.stdout) != 0 {
		t.Fatalf("got %+v", r)
	}
	if r := run("sleep 30 & sleep 30", true, 200*time.Millisecond); !r.timedOut || r.err == nil {
		t.Fatalf("got %+v", r)
	}
}
