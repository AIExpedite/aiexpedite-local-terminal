package main

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"runtime"
	"slices"
	"strconv"
	"testing"
)

// The relay protocol flags are facts about this BUILD, not about the
// hardware, so a failed CPU or memory probe must never take them down with
// the concurrency hints (capabilitiesInfo). Before the relay the struct was
// allocated only when both probes succeeded, which would have made such a
// machine refuse every relay with DEVICE_UPDATE_REQUIRED.

func TestCapabilities_ReportBothRelayFlags(t *testing.T) {
	caps := newMachineCapabilities()
	applyConcurrencyHints(caps, &cpuInfo{Cores: 8, Threads: 16}, &memoryInfo{TotalGB: 32})

	raw, err := json.Marshal(caps)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["relayTurnInbox"] != true || got["relayAckWatermark"] != true {
		t.Fatalf("capabilities JSON = %s, want relayTurnInbox and relayAckWatermark true", raw)
	}
	if got["recommendedConcurrentTests"] != float64(16) || got["recommendedConcurrentBuilds"] != float64(8) {
		t.Fatalf("capabilities JSON = %s, want the concurrency hints merged in", raw)
	}
}

func TestCapabilities_FailedHardwareProbeKeepsRelayFlags(t *testing.T) {
	cases := []struct {
		name string
		cpu  *cpuInfo
		mem  *memoryInfo
	}{
		{"cpu probe failed", nil, &memoryInfo{TotalGB: 16}},
		{"memory probe failed", &cpuInfo{Cores: 4, Threads: 8}, nil},
		{"both failed", nil, nil},
		{"memory reported zero", &cpuInfo{Cores: 4, Threads: 8}, &memoryInfo{TotalGB: 0}},
	}
	// The ACP drivers listed depend on the CLIs installed on the host, so the
	// pin reads them as absent; systemInfo_acp_test.go covers the list.
	pinACPDriverBinaries(t, nil)
	pinMSPDriverBinary(t, mspDriverBinary{})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			caps := newMachineCapabilities()
			applyConcurrencyHints(caps, tc.cpu, tc.mem)
			if !caps.RelayTurnInbox || !caps.RelayAckWatermark {
				t.Fatalf("caps = %+v, want both relay flags true", *caps)
			}
			// The load / presence sampler is a build fact as well: a machine
			// whose CPU probe failed still takes load samples, and the server
			// must not read a missing flag as "this app cannot report load".
			if !caps.LoadReport {
				t.Fatalf("caps = %+v, want the load-report flag true", *caps)
			}
			if !caps.LoadReportExt {
				t.Fatalf("caps = %+v, want the load-extension flag true", *caps)
			}
			if !caps.OrphanMarkerSweep {
				t.Fatalf("caps = %+v, want the leftover-sweep flag true", *caps)
			}
			if caps.RecommendedConcurrentTests != 0 || caps.RecommendedConcurrentBuilds != 0 {
				t.Fatalf("caps = %+v, want no concurrency hints without both probes", *caps)
			}
			if caps.RelayFollowUps == nil || !caps.RelayFollowUps.AttemptExpiry {
				t.Fatalf("caps = %+v, want the follow-up ledger reported", *caps)
			}
			caps.RelayFollowUps = nil // its ledgerId is per machine
			// WhatsApp is a build fact too, but its secureStorage half depends
			// on the host's credential store, so only its key set is pinned.
			if caps.WhatsApp == nil || !caps.WhatsApp.Supported {
				t.Fatalf("caps = %+v, want the WhatsApp capability reported", *caps)
			}
			waRaw, _ := json.Marshal(&whatsAppCapability{Supported: true, SecureStorage: caps.WhatsApp.SecureStorage, Protocol: 2, SendText: true, ContactNames: true, Media: true})
			// browserControl's routes depend on the OS (applescript on macOS
			// only); browser_contract_test.go pins both lists.
			bcRaw, _ := json.Marshal(&browserControlCapability{Supported: true, Protocol: 3, Routes: browserRoutesFor(runtime.GOOS)})
			// sessionEffortChange lists claudeCode only when the installed
			// `claude` meets the certified minimum (host-dependent); the
			// one-shot kinds always (session_effort_settings_test.go pins both).
			effort := caps.SessionEffortChange
			oneShots := []string{antigravityCliAgentID, opencodeCliAgentID, museCodeCliAgentID}
			if effort == nil || effort.Protocol != 1 || len(effort.Agents) < 3 ||
				!slices.Equal(effort.Agents[len(effort.Agents)-3:], oneShots) {
				t.Fatalf("caps = %+v, want sessionEffortChange with the one-shot kinds", *caps)
			}
			effortRaw, _ := json.Marshal(effort)
			// claudeTurnInterrupt tracks the same installed `claude` minimum.
			if caps.ClaudeTurnInterrupt != slices.Contains(effort.Agents, claudeCodeCliAgentID) {
				t.Fatalf("caps.ClaudeTurnInterrupt = %v, want match with sessionEffortChange claudeCode (%v)", caps.ClaudeTurnInterrupt, effort.Agents)
			}
			claudeInterruptField := ""
			if caps.ClaudeTurnInterrupt {
				claudeInterruptField = `,"claudeTurnInterrupt":true`
			}
			raw, _ := json.Marshal(caps)
			// The literal IS the assertion: this pins the exact wire shape, so
			// adding a capability has to be a deliberate edit here rather than
			// something that rides along silently. `signedExecutionId` joined it
			// with the signed-executionId device half, `signedCommandExpiry` with
			// the signed worktree delivery window, `whatsapp` with the
			// WhatsApp bridge, and its `protocol` (2) with sticky identities and
			// the re-link carry-over, and its `sendText` with the confirmed
			// send (whatsapp_send.go), and its `contactNames` with ranked chat
			// names and the known-chats seed (whatsapp_names.go), and its `media`
			// with photos and videos (whatsapp_media.go); `cliSessionDiscovery` with finding and
			// adopting coding-agent sessions AI Expedite did not start, its
			// `protocol` (2) with startedVia / lastVia, the partial scan kept at
			// the deadline and the outside-writer frame naming the agent, and
			// (3) with a reader for every coding agent, each listed whether or
			// not its CLI is installed here, and (4) with paged discovery
			// (`before` / `next`) across every agent reader;
			// `nativeLaunchArgs` with the one-shot managers applying a START's
			// model and effort to every turn; `openCodeAuthRefusalFrame` with an
			// OpenCode turn that fails on a missing provider key naming the
			// provider in its error frame; `acpDrivers` with OpenCode and
			// Antigravity on their long-lived ACP drivers, and `mspDrivers` with
			// Muse Code on `muse serve` (both always present, an empty list when
			// no installed CLI qualifies); `browserControl` with the AI working
			// in the person's own Chrome (browser_*.go); `relayOriginApprovals`
			// with shared voice/chat sessions (claude_native_approval.go: the
			// app answers a chat turn's Claude prompts itself, a voice turn's
			// wait for a person); the `worktree` block, with its first flag
			// `submoduleProof`, with the removal's submodule and operation
			// proofs (worktree_remove_proofs.go), `scopedBusy` with the
			// feature-folder fence and busy check (worktree_busy.go): true
			// only on a build whose probe works, Linux and macOS (the process
			// scan) and Windows (the rename to trash), `trash` with the
			// rename to trash and its reaper (worktree_trash.go), `diskFloor`
			// with the disk floor of a creation (worktree_disk_floor.go),
			// `branchReset` with the ensure's reset of a regenerated branch
			// (worktree_branch_reset.go), `snapshotRescue` with saving
			// uncommitted work before a removal (worktree_snapshot.go),
			// `discardUnregistered` and `discardReview` with the owner's two
			// discards (worktree_discard.go), `snapshotExpiry` with
			// deleting one named snapshot (worktree_snapshot_delete.go), and
			// `worktreeInclude` with the ignored files a worktree is given
			// (worktree_include.go);
			// `claudeTurnInterrupt` with in-place Claude turn interrupts
			// (claude_native_interrupt.go);
			// `permissionModes` with the signed coding-agent permission level
			// (permission_modes.go): off and the built-in levels here, as no
			// config is loaded and no driver CLI qualifies.
			scopedBusy := scopedBusyOnThisBuild()
			if string(raw) != `{"relayTurnInbox":true,"loadReport":true,"loadReportExt":true,"orphanMarkerSweep":true,"relayAckWatermark":true,"relayPermissionPrompts":true,"relayOriginApprovals":true,"relayCwdFence":true,"nativeLaunchArgs":true,"openCodeAuthRefusalFrame":true,"readOnlySessions":true,"cliSessionDiscovery":{"engines":["claudeCode","codex","grok","opencode","antigravity","museCode"],"protocol":4},"worktreeBuiltIns":true,"worktree":{"submoduleProof":true,"scopedBusy":`+scopedBusy+`,"trash":true,"diskFloor":true,"branchReset":true,"snapshotRescue":true,"discardUnregistered":true,"discardReview":true,"snapshotExpiry":true,"worktreeInclude":true,"restoreSnapshot":false},"signedExecutionId":true,"signedCommandExpiry":true,"whatsapp":`+string(waRaw)+`,"acpDrivers":{"protocol":1,"agents":[]},"mspDrivers":{"protocol":2,"agents":[]},"sessionEffortChange":`+string(effortRaw)+claudeInterruptField+`,"permissionModes":{"version":1,"remoteAllowed":false,"builtIn":{"antigravity":"ask","claudeCode":"ask","codex":"ask","grok":"ask","museCode":"ask","opencode":"ask"}},"browserControl":`+string(bcRaw)+`}` {
				t.Fatalf("capabilities JSON = %s", raw)
			}
		})
	}
}

// Contract pin: `worktree` is shared-constants DEVICE_WORKTREE_CAPABILITY_BLOCK
// and `submoduleProof` its DEVICE_WORKTREE_FEATURES.SUBMODULE_PROOF.
// terminal-service reads the flag only through deviceWorktreeFeature, which
// wants a literal true at exactly that place, so renaming either key makes
// every computer read as one without the proofs. The literal IS the assertion
// here, as for worktreeBuiltIns (worktree_hardening_test.go).
func TestCapabilities_ReportSubmoduleProofInTheWorktreeBlock(t *testing.T) {
	raw, err := json.Marshal(newMachineCapabilities())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	block, ok := got["worktree"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities JSON = %s, want a worktree block", raw)
	}
	if block["submoduleProof"] != true {
		t.Fatalf("capabilities JSON = %s, want worktree.submoduleProof true", raw)
	}
	// A flag inside the block is never omitempty: a build that reports false
	// must say so rather than read as an older desktop app.
	off, err := json.Marshal(&worktreeCapabilities{})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(off) != `{"submoduleProof":false,"scopedBusy":false,"trash":false,"diskFloor":false,"branchReset":false,"snapshotRescue":false,"discardUnregistered":false,"discardReview":false,"snapshotExpiry":false,"worktreeInclude":false,"restoreSnapshot":false}` {
		t.Fatalf("worktreeCapabilities{} = %s, want the false flags sent", off)
	}
}

// scopedBusyOnThisBuild is `scopedBusy` as this build must send it, spelled
// for a JSON literal: true exactly on darwin, linux and windows.
func scopedBusyOnThisBuild() string {
	return strconv.FormatBool(scopedBusyWanted())
}

// scopedBusyWanted is whether this build has a busy probe: the process scan
// (darwin, linux) or the rename to trash (windows).
func scopedBusyWanted() bool {
	return runtime.GOOS == "darwin" || runtime.GOOS == "linux" || runtime.GOOS == "windows"
}

// Contract pin: `scopedBusy` is shared-constants
// DEVICE_WORKTREE_FEATURES.SCOPED_BUSY, inside the `worktree` block, and it is
// true exactly on the builds whose probe works: darwin and linux, which scan
// processes (worktree_busy_proc_*.go), and windows, whose rename to trash is
// refused while something holds the folder (worktree_trash_windows.go). A
// build that answered probe_failed on every removal would never be cleaned.
func TestCapabilities_ReportScopedBusyExactlyWhereAProbeRuns(t *testing.T) {
	raw, err := json.Marshal(newMachineCapabilities())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	block, ok := got["worktree"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities JSON = %s, want a worktree block", raw)
	}
	flag, present := block["scopedBusy"]
	if !present {
		t.Fatalf("capabilities JSON = %s, want worktree.scopedBusy sent, true or false", raw)
	}
	want := scopedBusyWanted()
	if flag != want {
		t.Fatalf("worktree.scopedBusy = %v on %s, want %v", flag, runtime.GOOS, want)
	}
	scans := runtime.GOOS == "darwin" || runtime.GOOS == "linux"
	if processCwdScanSupported != scans {
		t.Fatalf("processCwdScanSupported = %v on %s, want %v", processCwdScanSupported, runtime.GOOS, scans)
	}
	if trashRenameIsBusyProbe != (runtime.GOOS == "windows") {
		t.Fatalf("trashRenameIsBusyProbe = %v on %s, want it exactly on windows", trashRenameIsBusyProbe, runtime.GOOS)
	}
}

// Contract pin: `trash` is shared-constants DEVICE_WORKTREE_FEATURES.TRASH,
// inside the `worktree` block, sent as a literal true on every build: the
// removal renames into the trash on every one (worktree_trash.go). The literal
// IS the assertion.
func TestCapabilities_ReportTrashInTheWorktreeBlock(t *testing.T) {
	block := worktreeBlockOf(t, newMachineCapabilities())
	if flag, present := block["trash"]; !present || flag != true {
		t.Fatalf("worktree block = %v, want trash: true", block)
	}
}

// Contract pin: `branchReset` is shared-constants
// DEVICE_WORKTREE_FEATURES.BRANCH_RESET, inside the `worktree` block. The literal
// IS the assertion.
func TestCapabilities_ReportBranchResetInTheWorktreeBlock(t *testing.T) {
	block := worktreeBlockOf(t, newMachineCapabilities())
	if flag, present := block["branchReset"]; !present || flag != true {
		t.Fatalf("worktree block = %v, want branchReset: true", block)
	}
}

// Contract pin: `snapshotRescue` is shared-constants
// DEVICE_WORKTREE_FEATURES.SNAPSHOT_RESCUE, inside the `worktree` block, sent as
// a literal true on every build (worktree_snapshot.go). terminal-service asks
// for a snapshot only of a computer that sends it. The literal IS the assertion.
func TestCapabilities_ReportSnapshotRescueInTheWorktreeBlock(t *testing.T) {
	block := worktreeBlockOf(t, newMachineCapabilities())
	if flag, present := block["snapshotRescue"]; !present || flag != true {
		t.Fatalf("worktree block = %v, want snapshotRescue: true", block)
	}
}

// Contract pin: `discardUnregistered` and `discardReview` are shared-constants
// DEVICE_WORKTREE_FEATURES.DISCARD_UNREGISTERED and DISCARD_REVIEW, inside the
// `worktree` block (worktree_discard.go). An owner is offered each Discard only
// for a computer that sends its flag. The literals ARE the assertion.
func TestCapabilities_ReportTheDiscardsInTheWorktreeBlock(t *testing.T) {
	block := worktreeBlockOf(t, newMachineCapabilities())
	for _, name := range []string{"discardUnregistered", "discardReview"} {
		if flag, present := block[name]; !present || flag != true {
			t.Errorf("worktree block = %v, want %s: true", block, name)
		}
	}
}

// Contract pin: `snapshotExpiry` is shared-constants
// DEVICE_WORKTREE_FEATURES.SNAPSHOT_EXPIRY, inside the `worktree` block.
// terminal-service sends `__worktree_snapshot_delete__` only to a computer that
// sends it. The literal IS the assertion.
func TestCapabilities_ReportSnapshotExpiryInTheWorktreeBlock(t *testing.T) {
	block := worktreeBlockOf(t, newMachineCapabilities())
	if flag, present := block["snapshotExpiry"]; !present || flag != true {
		t.Fatalf("worktree block = %v, want snapshotExpiry: true", block)
	}
}

// Contract pin: `worktreeInclude` is shared-constants
// DEVICE_WORKTREE_FEATURES.WORKTREE_INCLUDE. terminal-service names files for a
// new worktree only to a computer that sends it (worktree_include.go).
func TestCapabilities_ReportWorktreeIncludeInTheWorktreeBlock(t *testing.T) {
	block := worktreeBlockOf(t, newMachineCapabilities())
	if flag, present := block["worktreeInclude"]; !present || flag != true {
		t.Fatalf("worktree block = %v, want worktreeInclude: true", block)
	}
}

// Contract pin: `restoreSnapshot` is shared-constants
// DEVICE_WORKTREE_FEATURES.RESTORE_SNAPSHOT. terminal-service names a snapshot to
// restore only to a computer that sends it (worktree_restore.go), which is one
// whose git meets the floor.
func TestCapabilities_ReportRestoreSnapshotOnlyOnAGitThatMeetsTheFloor(t *testing.T) {
	for _, tc := range []struct {
		version string
		parsed  bool
		want    bool
	}{
		{"2.23.0", true, true},
		{"2.56.1", true, true},
		{"2.22.9", true, false},
		{"", false, false},
	} {
		pinWorktreeGitVersion(t, tc.version, tc.parsed)
		block := worktreeBlockOf(t, gatheredCapabilities(t))
		if got, present := block["restoreSnapshot"]; !present || got != tc.want {
			t.Errorf("git %q: worktree block = %v, want restoreSnapshot: %v", tc.version, block, tc.want)
		}
	}
}

// Registration (POST /auth/token) lifts `capabilities` onto the agent doc;
// the relay flags must ride on it even when the gather had no CPU/memory.
func TestCapabilities_RegistrationCarriesRelayFlags(t *testing.T) {
	isolateMachineInfo(t)
	mi := baselineMachineInfo()
	mi.CPU = nil // a failed CPU probe
	mi.Capabilities = newMachineCapabilities()
	applyConcurrencyHints(mi.Capabilities, mi.CPU, mi.Memory)
	storeMachineInfo(mi)

	rec, srv := newTokenRequestRecorder(t)
	ts := NewWIFTokenSource(&Config{AgentID: "agent-1", CommandSecret: "secret", TokenEndpoint: srv.URL})
	if _, err := ts.getOIDCToken(); err != nil {
		t.Fatalf("getOIDCToken failed: %v", err)
	}
	payloads := rec.snapshot()
	if len(payloads) == 0 {
		t.Fatal("no token request recorded")
	}
	caps, ok := payloads[0]["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("registration payload lacks capabilities: %v", payloads[0])
	}
	if caps["relayTurnInbox"] != true || caps["relayAckWatermark"] != true {
		t.Fatalf("registration capabilities = %v, want both relay flags true", caps)
	}
	// terminal-service claims a model or effort as applied for Antigravity,
	// OpenCode and Muse Code only on a device reporting this (shared-constants
	// DEVICE_RELAY_CAPABILITIES.NATIVE_LAUNCH_ARGS). It must reach the agent
	// doc through the same registration payload as the relay flags.
	if caps["nativeLaunchArgs"] != true {
		t.Fatalf("registration capabilities = %v, want nativeLaunchArgs true", caps)
	}
	// terminal-service reads a provider from an OpenCode turn's error frame
	// only on a device that writes the sanitized record there.
	if caps["openCodeAuthRefusalFrame"] != true {
		t.Fatalf("registration capabilities = %v, want openCodeAuthRefusalFrame true", caps)
	}
	// The worktree block reaches the agent doc the same way, as a nested
	// object: `capabilities.worktree.submoduleProof` there is how a computer
	// shows it runs the removal's submodule proofs.
	if block, ok := caps["worktree"].(map[string]any); !ok || block["submoduleProof"] != true {
		t.Fatalf("registration capabilities = %v, want worktree.submoduleProof true", caps)
	}
}

// ─── the git verdict (T1.13) ─────────────────────────────────────────────────

// gatheredCapabilities is the protocol flags with the git verdict applied, as
// gatherMachineInfoBounded builds them, without the rest of the gather (whose
// CLI usage pass reads the network).
func gatheredCapabilities(t *testing.T) *capabilitiesInfo {
	t.Helper()
	caps := newMachineCapabilities()
	applyWorktreeGitVerdict(caps)
	return caps
}

// worktreeBlockOf is `capabilities.worktree` as the server receives it.
func worktreeBlockOf(t *testing.T, caps *capabilitiesInfo) map[string]any {
	t.Helper()
	raw, err := json.Marshal(caps)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	block, ok := got["worktree"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities JSON = %s, want a worktree block", raw)
	}
	if got["worktreeBuiltIns"] != true {
		t.Fatalf("capabilities JSON = %s; worktreeBuiltIns must stay true whatever git says", raw)
	}
	return block
}

func TestCapabilities_ReportTheGitVerdictWhenTheVersionParses(t *testing.T) {
	const v = "2.47.0"
	pinWorktreeGitVersion(t, v, true)
	block := worktreeBlockOf(t, gatheredCapabilities(t))
	if block["gitVersion"] != v {
		t.Fatalf("worktree block = %v, want gitVersion %q", block, v)
	}
	if block["gitMeetsFloor"] != gitMeetsWorktreeFloor(v) {
		t.Fatalf("worktree block = %v, want gitMeetsFloor %v", block, gitMeetsWorktreeFloor(v))
	}
	if block["gitSubmoduleSafe"] != gitSubmoduleSafe(v, currentGOOS()) {
		t.Fatalf("worktree block = %v, want gitSubmoduleSafe %v", block, gitSubmoduleSafe(v, currentGOOS()))
	}
	if block["submoduleProof"] != true {
		t.Fatalf("worktree block = %v; the git facts sit beside the flags, not in place of them", block)
	}
}

// Below the floor the verdict is SENT as false: shared-constants
// deviceGitBelowWorktreeFloor, the reader terminal-service is to use (Not
// built (T1.14)), reads an absent gitMeetsFloor as not below the floor, so
// omitting a false would hide exactly the computer the floor is for.
func TestCapabilities_SendAGitBelowTheFloorAsFalse(t *testing.T) {
	pinWorktreeGitVersion(t, "2.20.0", true)
	block := worktreeBlockOf(t, gatheredCapabilities(t))
	for _, field := range []string{"gitMeetsFloor", "gitSubmoduleSafe"} {
		if got, present := block[field]; !present || got != false {
			t.Fatalf("worktree block = %v, want %s sent as false", block, field)
		}
	}
	if block["gitVersion"] != "2.20.0" {
		t.Fatalf("worktree block = %v, want gitVersion 2.20.0", block)
	}
}

// git missing, a transient probe or an unknown line: all three are absent,
// never false, and a verdict an earlier reading set is cleared.
func TestCapabilities_OmitTheGitVerdictWhenTheVersionDoesNotParse(t *testing.T) {
	pinWorktreeGitVersion(t, "2.47.0", true)
	caps := gatheredCapabilities(t)
	pinWorktreeGitVersion(t, "", false)
	applyWorktreeGitVerdict(caps)
	worktreeBlockOf(t, caps) // worktreeBuiltIns still true
	raw, err := json.Marshal(caps.Worktree)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(raw) != `{"submoduleProof":true,"scopedBusy":`+scopedBusyOnThisBuild()+`,"trash":true,"diskFloor":true,"branchReset":true,"snapshotRescue":true,"discardUnregistered":true,"discardReview":true,"snapshotExpiry":true,"worktreeInclude":true,"restoreSnapshot":false}` {
		t.Fatalf("worktree block = %s, want no git field at all", raw)
	}
}

// Contract pin of the wire shape: `gitVersion`, `gitMeetsFloor` and
// `gitSubmoduleSafe` are shared-constants DEVICE_WORKTREE_GIT_FIELDS, and
// shared-constants deviceGitBelowWorktreeFloor reads `gitMeetsFloor` at
// exactly this place. terminal-service is to read it through that function and
// to send `enforceGitFloor` only where `gitVersion` is present (Not built
// (T1.14)). The literal IS the assertion.
func TestCapabilities_GitVerdictWireShape(t *testing.T) {
	pinWorktreeGitVersion(t, "2.56.1", true)
	raw, err := json.Marshal(gatheredCapabilities(t).Worktree)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(raw) != `{"submoduleProof":true,"scopedBusy":`+scopedBusyOnThisBuild()+`,"trash":true,"diskFloor":true,"branchReset":true,"snapshotRescue":true,"discardUnregistered":true,"discardReview":true,"snapshotExpiry":true,"worktreeInclude":true,"restoreSnapshot":true,"gitVersion":"2.56.1","gitMeetsFloor":true,"gitSubmoduleSafe":true}` {
		t.Fatalf("worktree block = %s", raw)
	}
}

// The verdict reaches the agent doc through the registration payload, nested in
// the worktree block, which is where the card's acceptance reads it.
func TestCapabilities_RegistrationCarriesTheGitVerdict(t *testing.T) {
	isolateMachineInfo(t)
	pinWorktreeGitVersion(t, "2.47.0", true)
	mi := baselineMachineInfo()
	mi.Capabilities = gatheredCapabilities(t)
	storeMachineInfo(mi)

	rec, srv := newTokenRequestRecorder(t)
	ts := NewWIFTokenSource(&Config{AgentID: "agent-1", CommandSecret: "secret", TokenEndpoint: srv.URL})
	if _, err := ts.getOIDCToken(); err != nil {
		t.Fatalf("getOIDCToken failed: %v", err)
	}
	payloads := rec.snapshot()
	if len(payloads) == 0 {
		t.Fatal("no token request recorded")
	}
	caps, ok := payloads[0]["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("registration payload lacks capabilities: %v", payloads[0])
	}
	block, ok := caps["worktree"].(map[string]any)
	if !ok || block["gitVersion"] != "2.47.0" || block["gitMeetsFloor"] != true {
		t.Fatalf("registration capabilities = %v, want worktree.gitVersion 2.47.0 and gitMeetsFloor true", caps)
	}
	if _, present := block["gitSubmoduleSafe"]; !present {
		t.Fatalf("registration capabilities = %v, want worktree.gitSubmoduleSafe reported", caps)
	}
}

// Where the verdict is set (the build plan's trap 10): the gather applies it
// after newMachineCapabilities has set the protocol flags, and
// newMachineCapabilities never reads git. A test cannot run the gather itself,
// whose CLI usage pass reads the network, so the source says it.
func TestGatherAppliesTheGitVerdictAfterTheProtocolFlags(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "systemInfo.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse systemInfo.go: %v", err)
	}
	funcs := map[string]*ast.FuncDecl{}
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
			funcs[fn.Name.Name] = fn
		}
	}
	gather, build := funcs["gatherMachineInfoBounded"], funcs["newMachineCapabilities"]
	if gather == nil || build == nil {
		t.Fatal("gatherMachineInfoBounded or newMachineCapabilities is not in systemInfo.go")
	}
	readsGit := map[string]bool{"applyWorktreeGitVerdict": true, "worktreeGitVersion": true, "parseGitVersion": true}
	ast.Inspect(build, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok && readsGit[id.Name] {
				t.Errorf("newMachineCapabilities calls %s; the protocol flags never depend on git", id.Name)
			}
		}
		return true
	})

	var flagsAt, verdictAt []token.Pos
	ast.Inspect(gather, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			if len(node.Lhs) == 1 && len(node.Rhs) == 1 && isSelector(node.Lhs[0], "info", "Capabilities") {
				if call, ok := node.Rhs[0].(*ast.CallExpr); ok && isIdent(call.Fun, "newMachineCapabilities") {
					flagsAt = append(flagsAt, node.Pos())
				}
			}
		case *ast.CallExpr:
			if isIdent(node.Fun, "applyWorktreeGitVerdict") && len(node.Args) == 1 && isSelector(node.Args[0], "info", "Capabilities") {
				verdictAt = append(verdictAt, node.Pos())
			}
		}
		return true
	})
	if len(flagsAt) != 1 || len(verdictAt) != 1 {
		t.Fatalf("gatherMachineInfoBounded sets the protocol flags %d time(s) and applies the git verdict %d time(s); want once each",
			len(flagsAt), len(verdictAt))
	}
	if verdictAt[0] < flagsAt[0] {
		t.Fatalf("the git verdict (%s) is applied before the protocol flags are set (%s)",
			fset.Position(verdictAt[0]), fset.Position(flagsAt[0]))
	}
}

// Several capabilities are decided by an installed CLI's version, so the
// gather detects the CLIs first: a first `--version` that timed out is then
// answered before the capability reads it. Read from the source because a full
// gather reads the network.
func TestGatherDetectsTheCLIsBeforeTheCapabilities(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "systemInfo.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse systemInfo.go: %v", err)
	}
	at := map[string][]token.Pos{}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name.Name != "gatherMachineInfoBounded" {
			continue
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if id, ok := call.Fun.(*ast.Ident); ok {
					at[id.Name] = append(at[id.Name], call.Pos())
				}
			}
			return true
		})
	}
	detect, build := at["gatherCLIAgents"], at["newMachineCapabilities"]
	if len(detect) != 1 || len(build) != 1 {
		t.Fatalf("gatherMachineInfoBounded calls gatherCLIAgents %d time(s) and newMachineCapabilities %d time(s); want once each",
			len(detect), len(build))
	}
	if build[0] < detect[0] {
		t.Fatalf("the capabilities (%s) are built before the CLIs are detected (%s)",
			fset.Position(build[0]), fset.Position(detect[0]))
	}
}

func isIdent(expr ast.Expr, name string) bool {
	id, ok := expr.(*ast.Ident)
	return ok && id.Name == name
}

func isSelector(expr ast.Expr, x, sel string) bool {
	s, ok := expr.(*ast.SelectorExpr)
	return ok && isIdent(s.X, x) && s.Sel.Name == sel
}
