package main

import (
	"os"
	"reflect"
	"testing"
	"time"
)

func TestACPDriversListOnlyAgentsWhoseCLIQualifies(t *testing.T) {
	cases := []struct {
		name string
		bins map[string]acpDriverBinary
		want []string
	}{
		{"nothing installed", nil, []string{}},
		{"opencode 2.2.7", map[string]acpDriverBinary{opencodeCliAgentID: installedACPBinary("/b/opencode", "2.2.7")}, []string{"opencode"}},
		{"opencode 2.2.6", map[string]acpDriverBinary{opencodeCliAgentID: installedACPBinary("/b/opencode", "2.2.6")}, []string{}},
		{"opencode 1.19.5", map[string]acpDriverBinary{opencodeCliAgentID: installedACPBinary("/b/opencode", "1.19.5")}, []string{}},
		{"opencode npm launcher", map[string]acpDriverBinary{opencodeCliAgentID: {path: `C:\n\opencode.cmd`, found: true, shim: true, version: "2.3.0"}}, []string{}},
		{"agy 1.5.4", map[string]acpDriverBinary{antigravityCliAgentID: installedACPBinary("/b/agy", "1.5.4")}, []string{"antigravity"}},
		{"agy 1.5.3", map[string]acpDriverBinary{antigravityCliAgentID: installedACPBinary("/b/agy", "1.5.3")}, []string{}},
		{"both", map[string]acpDriverBinary{
			opencodeCliAgentID:    installedACPBinary("/b/opencode", "2.3.0"),
			antigravityCliAgentID: installedACPBinary("/b/agy", "1.5.9"),
		}, []string{"opencode", "antigravity"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pinACPDriverBinaries(t, c.bins)
			got := newACPDriversCapability()
			if got.Protocol != 1 || got.Agents == nil || !reflect.DeepEqual(got.Agents, c.want) {
				t.Fatalf("acpDrivers = %+v, want protocol 1 agents %v", got, c.want)
			}
			if !reflect.DeepEqual(newMachineCapabilities().ACPDrivers, got) {
				t.Fatal("newMachineCapabilities does not report the drivers")
			}
		})
	}
}

// The owner's decision of 2026-11-14 includes Antigravity, under its
// mitigation; turning the constant off is the device-side way out.
func TestAntigravityACPDriverIsIncludedByTheOwnersDecision(t *testing.T) {
	if !antigravityACPDriverIncluded {
		t.Fatal("antigravityACPDriverIncluded is off: ANTIGRAVITY_ACP_RISK_ACCEPTANCE.md includes it")
	}
	profiles := acpDriverProfiles()
	if len(profiles) != 2 || profiles[0] != openCodeACPProfile || profiles[1] != antigravityACPProfile {
		t.Fatalf("drivers = %v", profiles)
	}
}

func TestACPDriversAreRepublishedWhenTheListChanges(t *testing.T) {
	prevCache := machineInfoCache
	prevHook := onMachineCapabilityAdded
	t.Cleanup(func() {
		machineInfoMu.Lock()
		machineInfoCache = prevCache
		machineInfoMu.Unlock()
		onMachineCapabilityAdded = prevHook
	})
	sent := 0
	onMachineCapabilityAdded = func() { sent++ }
	pinACPDriverBinaries(t, nil)
	machineInfoMu.Lock()
	machineInfoCache = &MachineInfo{Capabilities: newMachineCapabilities()}
	machineInfoMu.Unlock()

	if refreshCLIVersionCapabilities() || sent != 0 {
		t.Fatal("an unchanged list was sent again")
	}
	pinACPDriverBinaries(t, map[string]acpDriverBinary{opencodeCliAgentID: installedACPBinary("/b/opencode", "2.2.7")})
	if !refreshCLIVersionCapabilities() || sent != 1 {
		t.Fatalf("an OpenCode upgrade was not sent (sent %d)", sent)
	}
	if got := GetMachineInfo().Capabilities.ACPDrivers.Agents; !reflect.DeepEqual(got, []string{"opencode"}) {
		t.Fatalf("cached drivers = %v", got)
	}
	pinACPDriverBinaries(t, map[string]acpDriverBinary{opencodeCliAgentID: installedACPBinary("/b/opencode", "1.19.5")})
	if !refreshCLIVersionCapabilities() || sent != 2 {
		t.Fatal("a downgrade was not sent")
	}
	if got := GetMachineInfo().Capabilities.ACPDrivers.Agents; len(got) != 0 {
		t.Fatalf("cached drivers after the downgrade = %v", got)
	}
}

// The follow-up ledger's installed version for OpenCode and Antigravity is the
// ACP driver's: a CLI the driver does not run has no live version at all.
func TestLiveFollowUpInstalledVersionReadsTheACPDriver(t *testing.T) {
	pinACPDriverBinaries(t, map[string]acpDriverBinary{
		opencodeCliAgentID:    installedACPBinary("/b/opencode", "2.3.0"),
		antigravityCliAgentID: installedACPBinary("/b/agy", "1.5.9"),
	})
	if v := liveFollowUpInstalledVersion(opencodeCliAgentID); v != "2.3.0" {
		t.Fatalf("opencode = %q", v)
	}
	if v := liveFollowUpInstalledVersion(antigravityCliAgentID); v != "1.5.9" {
		t.Fatalf("antigravity = %q", v)
	}
	pinACPDriverBinaries(t, map[string]acpDriverBinary{opencodeCliAgentID: installedACPBinary("/b/opencode", "1.19.5")})
	if v := liveFollowUpInstalledVersion(opencodeCliAgentID); v != "" {
		t.Fatalf("a 1.x OpenCode reads as live version %q", v)
	}
}

// pinCLIVersionCapabilitiesRefresh counts the capability re-reads scheduled
// during a test.
func pinCLIVersionCapabilitiesRefresh(t *testing.T) *int {
	t.Helper()
	n := 0
	prev := scheduleCLIVersionCapabilitiesRefresh
	scheduleCLIVersionCapabilitiesRefresh = func() { n++ }
	t.Cleanup(func() { scheduleCLIVersionCapabilitiesRefresh = prev })
	return &n
}

// A START that finds the CLI below its driver's minimum re-reads the drivers,
// so terminal-service stops choosing a driver this computer cannot run.
func TestATooOldStartRepublishesTheDrivers(t *testing.T) {
	scheduled := pinCLIVersionCapabilitiesRefresh(t)
	pinACPDriverBinaries(t, map[string]acpDriverBinary{opencodeCliAgentID: installedACPBinary("/b/opencode", "2.3.0")})
	if _, err := prepareACPDriverBinary(openCodeACPProfile, "OpenCode"); err != nil || *scheduled != 0 {
		t.Fatalf("an eligible CLI: %v, %d re-reads", err, *scheduled)
	}
	pinACPDriverBinaries(t, map[string]acpDriverBinary{opencodeCliAgentID: installedACPBinary("/b/opencode", "2.2.6")})
	if _, err := prepareACPDriverBinary(openCodeACPProfile, "OpenCode"); err == nil || *scheduled != 1 {
		t.Fatalf("a too-old CLI: %v, %d re-reads", err, *scheduled)
	}
}

// A successful CLI usage refresh re-read every CLI's version, so it re-reads
// the drivers too.
func TestAUsageRefreshRepublishesTheDrivers(t *testing.T) {
	scheduled := pinCLIVersionCapabilitiesRefresh(t)
	if _, _, _, err := prepareCLIUsageRefreshResult("secret", "refresh-1", time.Now().UnixMilli(), true, []cliAgentUsage{}, nil); err != nil {
		t.Fatal(err)
	}
	if *scheduled != 1 {
		t.Fatalf("%d re-reads after a usage refresh", *scheduled)
	}
	if _, _, _, err := prepareCLIUsageRefreshResult("secret", "refresh-2", time.Now().UnixMilli(), false, nil, nil); err != nil {
		t.Fatal(err)
	}
	if *scheduled != 1 {
		t.Fatal("a failed usage refresh re-read the drivers")
	}
}

// The usage refresh re-reads the live follow-up list too, so a version check
// that failed once recovers without waiting for the next full gather.
func TestAUsageRefreshRecoversTheLiveFollowUpList(t *testing.T) {
	coldFakeGrok(t, "grok 1.0.122")
	pinACPDriverBinaries(t, nil)
	sent := pinFollowUpCapabilityPublish(t, &capabilitiesInfo{})
	caps := newMachineCapabilities()
	if caps.RelayFollowUps == nil || len(caps.RelayFollowUps.LiveAgents) != 0 {
		t.Fatalf("the failed probe's capability = %+v", caps.RelayFollowUps)
	}
	machineInfoMu.Lock()
	machineInfoCache = &MachineInfo{Capabilities: caps}
	machineInfoMu.Unlock()

	if !refreshCLIVersionCapabilities() || *sent != 1 {
		t.Fatalf("the recovered list was not sent once (sent %d)", *sent)
	}
	if got := cachedLiveAgents(t); !reflect.DeepEqual(got, []string{"grok"}) {
		t.Fatalf("liveAgents = %v", got)
	}
	if refreshCLIVersionCapabilities() || *sent != 1 {
		t.Fatalf("an unchanged list was sent again (%d)", *sent)
	}
}

func TestADriverAndLiveListChangeSendOnce(t *testing.T) {
	coldFakeGrok(t, "grok 1.0.122")
	pinACPDriverBinaries(t, nil)
	sent := pinFollowUpCapabilityPublish(t, &capabilitiesInfo{})
	caps := newMachineCapabilities()
	machineInfoMu.Lock()
	machineInfoCache = &MachineInfo{Capabilities: caps}
	machineInfoMu.Unlock()
	pinACPDriverBinaries(t, map[string]acpDriverBinary{opencodeCliAgentID: installedACPBinary("/b/opencode", "2.2.7")})

	if !refreshCLIVersionCapabilities() || *sent != 1 {
		t.Fatalf("two changes sent %d times, want 1", *sent)
	}
	got := GetMachineInfo().Capabilities
	if !reflect.DeepEqual(got.ACPDrivers.Agents, []string{"opencode"}) || !reflect.DeepEqual(cachedLiveAgents(t), []string{"grok"}) {
		t.Fatalf("drivers = %v, liveAgents = %v", got.ACPDrivers.Agents, cachedLiveAgents(t))
	}
}

// Without ownership there is no follow-up capability to compare: the cached one
// stays, and another change is still sent.
func TestARefreshWithoutTheLedgerKeepsTheFollowUpCapability(t *testing.T) {
	for _, c := range []struct {
		name   string
		cached *relayFollowUpsCapability
	}{
		{"cached", &relayFollowUpsCapability{LiveAgents: []string{"grok"}, AttemptExpiry: true, LedgerID: "ledger-1"}},
		{"none cached", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			pinLiveFollowUpKinds(t, map[string]string{})
			pinACPDriverBinaries(t, nil)
			sent := pinFollowUpCapabilityPublish(t, &capabilitiesInfo{})
			ledger := globalRelayFollowUpLedger
			// A ledger already owned never asks again.
			ledger.release()
			owned := ledger.acquireOwnership
			ledger.acquireOwnership = func() *os.File { return nil }
			t.Cleanup(func() { ledger.acquireOwnership = owned })
			caps := newMachineCapabilities()
			caps.RelayFollowUps = c.cached
			machineInfoMu.Lock()
			machineInfoCache = &MachineInfo{Capabilities: caps}
			machineInfoMu.Unlock()

			if refreshCLIVersionCapabilities() || *sent != 0 {
				t.Fatalf("an unchanged refresh sent %d times", *sent)
			}
			pinACPDriverBinaries(t, map[string]acpDriverBinary{opencodeCliAgentID: installedACPBinary("/b/opencode", "2.2.7")})
			if !refreshCLIVersionCapabilities() || *sent != 1 {
				t.Fatalf("a driver change was sent %d times, want 1", *sent)
			}
			if got := GetMachineInfo().Capabilities.RelayFollowUps; got != c.cached {
				t.Fatalf("follow-up capability = %+v, want the cached %+v", got, c.cached)
			}
		})
	}
}
