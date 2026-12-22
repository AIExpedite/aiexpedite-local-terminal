// cliagent_update.go — the signed `__cli_update__` operational command: move
// one installed coding-agent CLI to one exact version, check it, and put the
// previous version back when the check fails.
//
// terminal-service sends it at night, to versions already approved on our own
// computers. Nobody is at the computer, so there is no approval dialog: the
// name carries the authority, as `__cli_smoke__` and the worktree built-ins do.
// That is why it never runs unsigned, never runs late (commandMaxAgeSec), and
// takes nothing from the wire but a CLI id and a version. The install command
// is this app's own (cliagent_update_methods.go).
//
// THE ANSWER IS HONEST ABOUT WHAT IS ON DISK. `updated` means the new version
// answered and nothing showed it broken. `rolledBack` means the previous
// version is there and answers. `failed` means neither can be claimed.
// `refused` means nothing was changed.
//
// RETENTION: the rule of cliagent_smoke.go applies. No installer output, path,
// argv or config text is published or logged, only codes this app wrote, ids,
// parsed versions and a duration.

package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"cloud.google.com/go/pubsub/v2"
)

// Wire names: shared-constants parallelRuns/cliVersions.js.
const (
	cliUpdateCommand    = "__cli_update__"
	cliUpdateResultType = "__cli_update_result__"

	cliUpdateOutcomeUpdated        = "updated"
	cliUpdateOutcomeAlreadyCurrent = "alreadyCurrent"
	cliUpdateOutcomeRolledBack     = "rolledBack"
	cliUpdateOutcomeFailed         = "failed"
	cliUpdateOutcomeRefused        = "refused"
)

// The CLOSED set of diagnostics, like cliSmokeDiagnostic*: codes chosen here,
// never text an installer wrote.
const (
	cliUpdateDiagUnsigned            = "unsigned"
	cliUpdateDiagInvalidRequest      = "invalid_request" // not exactly [cliAgentId, version]
	cliUpdateDiagInvalidVersion      = "invalid_version"
	cliUpdateDiagUnknownCLI          = "unknown_cli"
	cliUpdateDiagBinaryMissing       = "binary_missing" // absent, or it cannot say its version
	cliUpdateDiagUnsupportedInstall  = "unsupported_install"
	cliUpdateDiagVersionNotAvailable = "version_not_available"
	cliUpdateDiagDowngradeRefused    = "downgrade_refused"
	cliUpdateDiagInUse               = "in_use"
	cliUpdateDiagUpdateRunning       = "update_running" // another update holds this computer
	cliUpdateDiagInstallFailed       = "install_failed"
	cliUpdateDiagInstallTimeout      = "install_timeout"
	cliUpdateDiagVersionMismatch     = "version_mismatch"
	cliUpdateDiagSmokeFailed         = "smoke_failed"
	cliUpdateDiagRollbackFailed      = "rollback_failed"
	// The new version is broken or unproven and this install method cannot
	// bring the old one back (Homebrew).
	cliUpdateDiagRollbackUnavailable = "rollback_unavailable"
	cliUpdateDiagInternal            = "internal"
)

// cliUpdateResult is the entire published payload.
type cliUpdateResult struct {
	CliID            string          `json:"cliId"`
	Method           string          `json:"method,omitempty"`
	FromVersion      string          `json:"fromVersion,omitempty"`
	ToVersion        string          `json:"toVersion,omitempty"`
	InstalledVersion string          `json:"installedVersion,omitempty"`
	Outcome          string          `json:"outcome"`
	Diagnostic       string          `json:"diagnostic,omitempty"`
	Smoke            *cliSmokeResult `json:"smoke,omitempty"`
	DurationMs       int64           `json:"durationMs"`
}

/* --------------------------------------------------------------------------
   Seams
   -------------------------------------------------------------------------- */

var (
	cliUpdateHost  = thisCLIInstallHost
	cliUpdateSmoke = func(ctx context.Context, cliID string) cliSmokeResult {
		result, _ := runCLISmoke(ctx, cliID)
		return result
	}
	cliUpdateInUse      = cliHasLiveSession
	cliUpdateProbeSleep = func() { time.Sleep(2 * time.Second) }
)

// cliHasLiveSession reports whether this app itself runs a session of the CLI.
// terminal-service fences and drains first; this is the second line. A one-shot
// `execute` that happens to start a CLI carries no CLI name here and is not
// seen, nor is a CLI the person started in their own terminal.
func cliHasLiveSession(cliID string) bool {
	switch cliID {
	case "claudeCode":
		if m := globalClaudeNativeManager; m != nil && m.ActiveCount() > 0 {
			return true
		}
	case "codex":
		if m := globalCodexAppServerManager; m != nil && m.ActiveCount() > 0 {
			return true
		}
	case "grok":
		if m := globalGrokACPManager; m != nil && m.ActiveCount() > 0 {
			return true
		}
	case "opencode":
		if m := globalOpenCodeNativeManager; m != nil && m.ActiveCount() > 0 {
			return true
		}
		if m := globalOpenCodeACPManager; m != nil && m.ActiveCount() > 0 {
			return true
		}
	}
	sm := globalSessionManager
	if sm == nil {
		return false
	}
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	for _, session := range sm.sessions {
		if session != nil && commandBaseName(session.Command) == cliUpdateSpecs[cliID].binary {
			return true
		}
	}
	return false
}

/* --------------------------------------------------------------------------
   The update
   -------------------------------------------------------------------------- */

// runCLIUpdate does the whole thing for a request that is already known to be
// signed. The caller holds the one-at-a-time slot.
func runCLIUpdate(ctx context.Context, args []string) (result cliUpdateResult) {
	started := time.Now()
	result = cliUpdateResult{Outcome: cliUpdateOutcomeRefused}
	defer func() {
		if r := recover(); r != nil {
			// The kind of panic only: its text could name a path. The outcome
			// already says whether the computer may have changed.
			fmt.Printf("%s[pubsub] panic in CLI update (%T)%s\n", colorRed, r, colorReset)
			result.Diagnostic = cliUpdateDiagInternal
		}
		result.DurationMs = time.Since(started).Milliseconds()
	}()
	refuse := func(diagnostic string) cliUpdateResult {
		result.Diagnostic = diagnostic
		return result
	}

	if len(args) > 0 {
		result.CliID = args[0]
	}
	if len(args) != 2 {
		return refuse(cliUpdateDiagInvalidRequest)
	}
	cliID, target := args[0], args[1]
	provider, hasProvider := cliSmokeProviders[cliID]
	if _, known := cliUpdateSpecs[cliID]; !known || !hasProvider {
		return refuse(cliUpdateDiagUnknownCLI)
	}
	if !isExactCLIVersion(target) {
		return refuse(cliUpdateDiagInvalidVersion)
	}
	result.ToVersion = target

	// Asked three times: on a busy computer a healthy CLI can miss one probe.
	from := ""
	for try := 0; try < 3 && from == ""; try++ {
		if try > 0 {
			cliUpdateProbeSleep()
		}
		from = probeInstalledCLIVersion(provider)
	}
	if from == "" {
		return refuse(cliUpdateDiagBinaryMissing)
	}
	result.FromVersion, result.InstalledVersion = from, from
	install, supported := detectCLIInstall(cliUpdateHost(), cliID, provider.resolvePath())
	result.Method = install.method
	switch order := compareCLIVersions(target, from); {
	case order == 0:
		// Whatever the install method: the answer is already true, and no turn
		// is spent on proving it.
		result.Outcome = cliUpdateOutcomeAlreadyCurrent
		return result
	case order < 0:
		return refuse(cliUpdateDiagDowngradeRefused)
	}
	if !supported {
		return refuse(cliUpdateDiagUnsupportedInstall)
	}
	if cliUpdateInUse(cliID) {
		return refuse(cliUpdateDiagInUse)
	}
	if !install.versionOffered(ctx, target) {
		return refuse(cliUpdateDiagVersionNotAvailable)
	}
	savesCopy := install.method == cliInstallNative && cliID == "opencode"
	if savesCopy {
		if saveOpenCodeCopy(install.real) != nil {
			// Nothing was changed, and nothing could be put back.
			return refuse(cliUpdateDiagRollbackUnavailable)
		}
		defer os.Remove(savedOpenCodeCopy(install.real))
	}
	// Asked again: refreshing a catalog can take minutes.
	if cliUpdateInUse(cliID) {
		return refuse(cliUpdateDiagInUse)
	}

	// From here on the computer may have changed, so no path may say `refused`
	// and the cloud must hear about the version that is there at the end.
	result.Outcome, result.Diagnostic = cliUpdateOutcomeFailed, cliUpdateDiagInternal
	result.InstalledVersion = ""
	defer refreshMachineInfoAfterCatalogUpdate()
	restoreConfig := keepGrokAutoUpdate(install, cliUpdateHost().homeFile(grokConfigRel))
	defer restoreConfig()

	reply := install.run(ctx, install.installCommand(target), cliUpdateInstallTimeout)
	result.InstalledVersion = awaitCLIVersion(provider, target)
	problem := ""
	switch {
	case result.InstalledVersion == target:
		// The version decides, not the exit code: an installer can put the CLI
		// in place and still complain about something else.
	case reply.timedOut:
		problem = cliUpdateDiagInstallTimeout
	case reply.err != nil:
		problem = cliUpdateDiagInstallFailed
	default:
		problem = cliUpdateDiagVersionMismatch
	}
	if problem == "" {
		smoke := cliUpdateSmoke(ctx, cliID)
		result.Smoke = &smoke
		if !smokeShowsBrokenCLI(smoke) {
			result.Outcome, result.Diagnostic = cliUpdateOutcomeUpdated, ""
			return result
		}
		problem = cliUpdateDiagSmokeFailed
	}

	if result.InstalledVersion == from {
		// The installer changed nothing, so the previous version is still the
		// one in place.
		result.Outcome, result.Diagnostic = cliUpdateOutcomeRolledBack, problem
		return result
	}
	if !install.canRollBack() {
		result.Diagnostic = cliUpdateDiagRollbackUnavailable
		return result
	}
	if savesCopy {
		_ = restoreOpenCodeCopy(install.real)
	} else {
		runner := install.launcher
		if install.real != install.launcher && cliUpdateHost().exists(install.real) {
			runner = install.real
		}
		install.run(ctx, install.rollbackCommand(from, runner), cliUpdateInstallTimeout)
	}
	// Only the version found on disk says whether it worked.
	result.InstalledVersion = awaitCLIVersion(provider, from)
	if result.InstalledVersion == from {
		result.Outcome, result.Diagnostic = cliUpdateOutcomeRolledBack, problem
		return result
	}
	result.Diagnostic = cliUpdateDiagRollbackFailed
	return result
}

// probeInstalledCLIVersion asks the CLI on disk now. Both caches are dropped:
// a Windows .cmd launcher keeps its size and can keep its time while the
// package behind it changes.
func probeInstalledCLIVersion(provider cliSmokeProvider) string {
	launcher := provider.resolvePath()
	if launcher == "" {
		return ""
	}
	forgetCachedProbeVersion(launcher)
	return cliVersionIn(provider.probeVersion(launcher))
}

// How often awaitCLIVersion asks: a CLI that answers with another version, and
// one that gives no answer at all.
const (
	cliUpdateMismatchTries = 3
	cliUpdateSilentTries   = 15
)

// awaitCLIVersion probes until the CLI reports want. Silence gets more patience
// than a wrong answer: the first start of a new 200 MB binary is scanned by the
// OS and, on a busy computer, can outlast several probes. Reading that as a
// broken version would undo a good update.
func awaitCLIVersion(provider cliSmokeProvider, want string) string {
	version, mismatches := "", 0
	for try := 0; try < cliUpdateSilentTries && mismatches < cliUpdateMismatchTries; try++ {
		if try > 0 {
			cliUpdateProbeSleep()
		}
		version = probeInstalledCLIVersion(provider)
		if version == want {
			break
		}
		if version != "" {
			mismatches++
		}
	}
	return version
}

// smokeShowsBrokenCLI reports whether a smoke failed because of the CLI itself.
// An expired login, a provider outage or a fault of ours says nothing about the
// version, and rolling back would not cure it.
func smokeShowsBrokenCLI(smoke cliSmokeResult) bool {
	if smoke.Status == cliSmokeStatusSuccess {
		return false
	}
	switch smoke.Diagnostic {
	case cliSmokeDiagnosticFlagRejected, cliSmokeDiagnosticFramingRejected,
		cliSmokeDiagnosticNoEnvelope, cliSmokeDiagnosticNoOutput,
		cliSmokeDiagnosticLaunchError, cliSmokeDiagnosticBinaryMissing,
		cliSmokeDiagnosticTimeout, cliSmokeDiagnosticMarkerMismatch:
		return true
	}
	return false
}

/* --------------------------------------------------------------------------
   One at a time, and one run per command
   -------------------------------------------------------------------------- */

// cliUpdateRun is one command's run. done closes when its answer was published
// (or could not be); result and publishErr are only read after that.
type cliUpdateRun struct {
	done       chan struct{}
	result     cliUpdateResult
	publishErr error
}

// cliUpdateRemembered bounds the answers kept for a redelivery. In memory only:
// after an app restart a redelivery is an unknown command, refused once it is
// past its delivery window.
const cliUpdateRemembered = 16

var (
	cliUpdateMu      sync.Mutex
	cliUpdateCurrent *cliUpdateRun
	cliUpdateRuns    = map[string]*cliUpdateRun{}
	cliUpdateOrder   []string
)

// beginCLIUpdate hands out the slot. run is this command's record; mine says
// the caller must do the work. Neither means another update is running.
func beginCLIUpdate(id string) (run *cliUpdateRun, mine bool) {
	cliUpdateMu.Lock()
	defer cliUpdateMu.Unlock()
	if run = cliUpdateRuns[id]; run != nil {
		return run, false
	}
	if cliUpdateCurrent != nil {
		return nil, false
	}
	run = &cliUpdateRun{done: make(chan struct{})}
	cliUpdateCurrent = run
	cliUpdateRuns[id] = run
	cliUpdateOrder = append(cliUpdateOrder, id)
	if len(cliUpdateOrder) > cliUpdateRemembered {
		delete(cliUpdateRuns, cliUpdateOrder[0])
		cliUpdateOrder = cliUpdateOrder[1:]
	}
	return run, true
}

// isKnownCLIUpdate reports whether this is a redelivery of an update this app
// has started. An install easily outlasts the delivery window, so if its answer
// could not be published, the redelivery that asks for it again is always late.
// It can only wait for the run or repeat its answer, never start one. The
// signature is still checked after this.
func isKnownCLIUpdate(cmd commandMsg) bool {
	if cmd.Command != cliUpdateCommand {
		return false
	}
	cliUpdateMu.Lock()
	defer cliUpdateMu.Unlock()
	return cliUpdateRuns[cmd.ID] != nil
}

func endCLIUpdate(run *cliUpdateRun, result cliUpdateResult, publishErr error) {
	cliUpdateMu.Lock()
	run.result, run.publishErr = result, publishErr
	cliUpdateCurrent = nil
	cliUpdateMu.Unlock()
	close(run.done)
}

// handleCLIUpdateCommand runs one `__cli_update__` and publishes exactly one
// answer for it, even on panic. It returns non-nil only when the publish
// failed; the caller nacks, and the redelivery gets the remembered answer
// published again without a second install.
//
// SHUTDOWN. The work and its answer do not follow the receive loop's context:
// stopping an installer halfway is the one thing that can leave no usable CLI.
// The app's own auto-update waits for this callback (drain.go counts it as a
// work start) and refuses the command while it is draining. When the person
// quits the app the installer finishes by itself; only the answer is lost, and
// the next report shows the version.
func handleCLIUpdateCommand(ctx context.Context, topic *pubsub.Publisher, cmd commandMsg, cfg *Config) error {
	ctx = context.WithoutCancel(ctx)
	publish := func(result cliUpdateResult) error {
		if err := publishMsg(ctx, topic, makeCLIUpdateResult(cmd, cfg, result)); err != nil {
			fmt.Printf("%s[pubsub] Failed to publish CLI update result: %v%s\n", colorRed, err, colorReset)
			return err
		}
		return nil
	}
	refused := func(diagnostic string) cliUpdateResult {
		result := cliUpdateResult{Outcome: cliUpdateOutcomeRefused, Diagnostic: diagnostic}
		if len(cmd.Args) > 0 {
			result.CliID = cmd.Args[0]
		}
		return result
	}
	// SIGNED MODE ONLY, as for the worktree built-ins (worktree_dispatch.go):
	// with no command secret nothing has verified this frame.
	if cfg == nil || cfg.CommandSecret == "" {
		return publish(refused(cliUpdateDiagUnsigned))
	}

	run, mine := beginCLIUpdate(cmd.ID)
	if run == nil {
		return publish(refused(cliUpdateDiagUpdateRunning))
	}
	if !mine {
		select {
		case <-run.done:
			// Finished before: this delivery exists because its answer or its
			// ack was lost, so say it again.
			return publish(run.result)
		default:
		}
		// Still running: the first delivery answers for both.
		<-run.done
		return run.publishErr
	}

	var result cliUpdateResult
	var publishErr error
	defer func() { endCLIUpdate(run, result, publishErr) }()
	// A panic inside is already an answer (runCLIUpdate recovers).
	result = runCLIUpdate(ctx, cmd.Args)
	fmt.Printf("%s[pubsub] CLI update %s%s\n", colorCyan, cliUpdateLogLine(result), colorReset)
	publishErr = publish(result)
	return publishErr
}

// makeCLIUpdateResult builds the published payload, shaped like
// makeCLISmokeResult's: everything lives in the Update object and Output stays
// empty.
func makeCLIUpdateResult(cmd commandMsg, cfg *Config, update cliUpdateResult) resultMsg {
	res := makeCLISmokeResult(cmd, cfg, cliSmokeResult{})
	res.Type, res.Smoke, res.Update = cliUpdateResultType, nil, &update
	res.Status = "error"
	if update.Outcome == cliUpdateOutcomeUpdated || update.Outcome == cliUpdateOutcomeAlreadyCurrent {
		res.Status = "success"
	}
	return res
}
