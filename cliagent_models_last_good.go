// cliagent_models_last_good.go — the last model list each coding CLI answered
// with, kept on disk, and the background pass that renews it.
//
// A demand-driven refresh polls every CLI under one 10-second deadline, which
// leaves a slow list (`agy models` asks the network) little or no time. The
// backend replaces its stored entry with whatever the refresh sends, so an
// entry sent without a list erased the models routing needed. A bounded refresh
// therefore publishes the last good list at once and asks the CLI afterwards,
// outside its deadline.
package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// lastGoodCLIAgentModelsMaxAge: an older list is not shown at all.
	lastGoodCLIAgentModelsMaxAge = 7 * 24 * time.Hour
	// lastGoodCLIAgentModelsExhaustiveFor: only a list this recent may still
	// claim to name everything the CLI accepts, which lets routing refuse a
	// model.
	lastGoodCLIAgentModelsExhaustiveFor = 6 * time.Hour
	lastGoodCLIAgentModelsMaxBytes      = 1 << 20
)

type lastGoodCLIAgentModelList struct {
	Version            string                `json:"version,omitempty"`
	AccountFingerprint string                `json:"accountFingerprint,omitempty"`
	FetchedAtMs        int64                 `json:"fetchedAtMs"`
	Exhaustive         bool                  `json:"exhaustive,omitempty"`
	DefaultModel       string                `json:"defaultModel,omitempty"`
	Models             []cliAgentModelDetail `json:"models"`
}

var lastGoodCLIAgentModelsMu sync.Mutex

// lastGoodCLIAgentModelsPath: AIEXPEDITE_CLI_AGENT_MODELS_CACHE overrides it.
func lastGoodCLIAgentModelsPath() string {
	if p := os.Getenv("AIEXPEDITE_CLI_AGENT_MODELS_CACHE"); p != "" {
		return p
	}
	return filepath.Join(GetConfigDir(), "cli_agent_models.json")
}

func readLastGoodCLIAgentModelsLocked() map[string]lastGoodCLIAgentModelList {
	lists := map[string]lastGoodCLIAgentModelList{}
	if !readJSONFileWithin(lastGoodCLIAgentModelsPath(), lastGoodCLIAgentModelsMaxBytes, &lists) || lists == nil {
		return map[string]lastGoodCLIAgentModelList{}
	}
	return lists
}

// rememberCLIAgentModels saves a list a CLI just answered with, under the
// account it was asked for, unless it answered for someone else. An answer that
// is already saved is left alone: the probe cache can outlive a change of
// account.
func rememberCLIAgentModels(agentID string, detected detectedCLIAgent, accountFingerprint string, discovery cliAgentModelDiscovery) {
	if knownAndDifferent(discovery.AccountFingerprint, accountFingerprint) {
		return
	}
	lastGoodCLIAgentModelsMu.Lock()
	defer lastGoodCLIAgentModelsMu.Unlock()
	lists := readLastGoodCLIAgentModelsLocked()
	key, fetchedAtMs := strings.ToLower(agentID), discovery.FetchedAt.UnixMilli()
	if lists[key].FetchedAtMs == fetchedAtMs {
		return
	}
	models := boundedModelDetails(discovery.Models)
	lists[key] = lastGoodCLIAgentModelList{
		Version:            detected.Version,
		AccountFingerprint: firstNonEmpty(accountFingerprint, discovery.AccountFingerprint),
		FetchedAtMs:        fetchedAtMs,
		Exhaustive:         discovery.Exhaustive && len(models) == len(discovery.Models),
		DefaultModel:       discovery.DefaultModel,
		Models:             models,
	}
	_ = writeJSONFileAtomic(lastGoodCLIAgentModelsPath(), lists)
}

// lastGoodCLIAgentModels returns the saved list while it still describes this
// install: recent enough, not signed out, and seen under the same version and
// account as far as both sides name one.
func lastGoodCLIAgentModels(agentID string, detected detectedCLIAgent, usage *cliAgentUsage, now time.Time) (cliAgentModelDiscovery, bool) {
	if usage.Authenticated != nil && !*usage.Authenticated {
		return cliAgentModelDiscovery{}, false
	}
	lastGoodCLIAgentModelsMu.Lock()
	list := readLastGoodCLIAgentModelsLocked()[strings.ToLower(agentID)]
	lastGoodCLIAgentModelsMu.Unlock()
	fetchedAt := time.UnixMilli(list.FetchedAtMs)
	age := now.Sub(fetchedAt)
	if len(list.Models) == 0 || age < 0 || age > lastGoodCLIAgentModelsMaxAge ||
		knownAndDifferent(list.Version, detected.Version) ||
		knownAndDifferent(list.AccountFingerprint, usage.AccountFingerprint) {
		return cliAgentModelDiscovery{}, false
	}
	return cliAgentModelDiscovery{
		Models:       list.Models,
		Exhaustive:   list.Exhaustive && age < lastGoodCLIAgentModelsExhaustiveFor,
		DefaultModel: list.DefaultModel,
		FetchedAt:    fetchedAt,
	}, true
}

// knownAndDifferent: a version or account nobody could read is not a change.
func knownAndDifferent(a, b string) bool {
	return a != "" && b != "" && a != b
}

// cliAgentModelAccounts reads the fingerprint of the account each CLI lists
// models for now, as its usage card carries it, from files alone: no child
// process, no request. nil says the list is the same for everyone. The
// background pass does not ask a CLI missing here once its card names an
// account. Tests replace it.
var cliAgentModelAccounts = map[string]func(home string) string{
	"antigravity": currentAntigravityAccountFingerprint,
	"claudecode":  nil, // --bare uses no login
	"grok":        func(home string) string { return grokAccountFingerprintFor(grokModelsHomeBase(home)) },
	"musecode":    func(string) string { return currentMuseCodeAccountFingerprint() },
}

// cliAgentModelAccountNow is the fingerprint of the account agentID lists models
// for now, "" when nobody can tell. A list that is everyone's is also `wanted`'s.
func cliAgentModelAccountNow(agentID, home, wanted string) string {
	read, listed := cliAgentModelAccounts[strings.ToLower(agentID)]
	if read != nil {
		return read(home)
	}
	if listed {
		return wanted
	}
	return ""
}

/* --------------------------------------------------------------------------
   Background refresh
   -------------------------------------------------------------------------- */

type cliAgentModelRefreshItem struct {
	agentID            string
	detected           detectedCLIAgent
	accountFingerprint string
	home               string
}

// cliAgentModelRefresh is the one background pass. It asks one CLI at a time,
// each with a list command's full timeout, and the next refresh publishes what
// it learned from the probe cache.
var cliAgentModelRefresh struct {
	mu      sync.Mutex
	pending map[string]cliAgentModelRefreshItem
	paused  bool
	cancel  context.CancelFunc
	// done is non-nil while a pass runs and closes when it ends.
	done chan struct{}
}

// queueCLIAgentModelRefresh notes an agent whose list a bounded refresh could
// not renew. startCLIAgentModelRefresh asks it once that refresh is published.
func queueCLIAgentModelRefresh(agentID string, detected detectedCLIAgent, accountFingerprint, home string) {
	r := &cliAgentModelRefresh
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending == nil {
		r.pending = map[string]cliAgentModelRefreshItem{}
	}
	r.pending[strings.ToLower(agentID)] = cliAgentModelRefreshItem{
		agentID: agentID, detected: detected, accountFingerprint: accountFingerprint, home: home,
	}
}

// startCLIAgentModelRefresh starts the pass for the queued agents. An agent it
// does not get to is queued again by the next refresh that needs it.
func startCLIAgentModelRefresh() {
	r := &cliAgentModelRefresh
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.pending) == 0 || r.paused || r.done != nil || IsShutdownInProgress() || IsOffline() {
		return
	}
	items := r.pending
	r.pending = nil
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r.cancel, r.done = cancel, done
	go func() {
		defer func() {
			cancel()
			r.mu.Lock()
			r.cancel, r.done = nil, nil
			r.mu.Unlock()
			close(done)
		}()
		for _, item := range items {
			if ctx.Err() != nil || IsShutdownInProgress() {
				return
			}
			// Two `agy` children started in one second share a log file.
			if strings.EqualFold(item.agentID, "antigravity") && antigravityOwnChildRunning() {
				continue
			}
			safeLiveProbe(func() string {
				answer, ok := refreshCLIAgentModelDiscoveryFor(ctx, item.accountFingerprint, item.agentID, item.detected, item.home, time.Now())
				if ok && len(answer.Models) > 0 {
					// Saved now, not by the next refresh: someone else may be
					// signed in by then.
					rememberCLIAgentModels(item.agentID, item.detected, item.accountFingerprint, answer)
				}
				return ""
			})
		}
	}()
}

// pauseCLIAgentModelRefresh stops the background pass, waits for its child to
// end and holds new passes back until resume. A Refresh click asks every CLI
// itself, and two children of `agy` or `grok` must not run at once.
func pauseCLIAgentModelRefresh(ctx context.Context) (resume func()) {
	r := &cliAgentModelRefresh
	r.mu.Lock()
	r.paused, r.pending = true, nil
	done := r.done
	if done != nil {
		r.cancel()
	}
	r.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	return func() {
		r.mu.Lock()
		r.paused = false
		r.mu.Unlock()
	}
}
