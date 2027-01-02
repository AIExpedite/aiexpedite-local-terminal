package main

// The receive path as a whole (command_receive.go): what a frame on the command
// topic can and cannot make this computer do. Each test signs a frame the way
// terminal-service does, edits or repeats it, and watches what runs.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"cloud.google.com/go/pubsub/v2"
)

// testDelivery is one delivery of a message; it counts how it was settled.
type testDelivery struct{ acks, nacks int }

func (d *testDelivery) Ack()  { d.acks++ }
func (d *testDelivery) Nack() { d.nacks++ }

// testFrame is one published message: the command it was built from, the bytes
// and the attributes.
type testFrame struct {
	cmd        commandMsg
	data       []byte
	attributes map[string]string
}

// edit changes fields of the published JSON and signs nothing again: what
// somebody who can read and write the topic, and holds no secret, can do.
func (fr testFrame) edit(t *testing.T, fields map[string]any) testFrame {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(fr.data, &m); err != nil {
		t.Fatal(err)
	}
	for k, v := range fields {
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	out := testFrame{data: data, attributes: fr.attributes}
	if err := json.Unmarshal(data, &out.cmd); err != nil {
		t.Fatal(err)
	}
	return out
}

// withoutFrameSignature drops the attribute: exactly what an older
// terminal-service sends.
func (fr testFrame) withoutFrameSignature() testFrame {
	fr.attributes = map[string]string{"agentId": fr.cmd.AgentID}
	return fr
}

// reencoded publishes cmd as it now stands, signing nothing again.
func (fr testFrame) reencoded(t *testing.T) testFrame {
	t.Helper()
	data, err := json.Marshal(fr.cmd)
	if err != nil {
		t.Fatal(err)
	}
	fr.data = data
	return fr
}

// receiveFixture is a registered computer with nothing real behind it: what it
// publishes and what it would run are recorded.
type receiveFixture struct {
	t         *testing.T
	cfg       *Config
	ledgerDir string

	mu            sync.Mutex
	published     []resultMsg
	failPublishes int
	ran           []commandMsg
	// run stands in for the process an execute command starts.
	run func(cmd commandMsg) (string, workFolder, error)
}

func newReceiveFixture(t *testing.T) *receiveFixture {
	t.Helper()
	f := &receiveFixture{t: t, cfg: registeredTransportCfg(), ledgerDir: filepath.Join(t.TempDir(), "ledger")}
	f.cfg.EnableAllowList = false
	f.cfg.EnableFileUpload = false
	f.run = func(cmd commandMsg) (string, workFolder, error) { return "ran " + cmd.ID, workFolder{}, nil }
	setTestOffline(t, false)

	origPublish, origRun, origLedger, origPolicy := publishMsg, executeTerminalCommandFn, globalCommandLedger, globalCommandFramePolicy
	publishMsg = func(_ context.Context, _ *pubsub.Publisher, res resultMsg) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failPublishes > 0 {
			f.failPublishes--
			return errors.New("publish failed")
		}
		f.published = append(f.published, res)
		return nil
	}
	executeTerminalCommandFn = func(_ *Config, cmd commandMsg) (string, workFolder, error) {
		f.mu.Lock()
		f.ran = append(f.ran, cmd)
		run := f.run
		f.mu.Unlock()
		return run(cmd)
	}
	globalCommandLedger = newCommandLedger(func() string { return f.ledgerDir })
	globalCommandFramePolicy = &commandFramePolicy{now: time.Now}
	resetReceiveLimiters()
	t.Cleanup(func() {
		f.closeLedger()
		publishMsg, executeTerminalCommandFn, globalCommandLedger, globalCommandFramePolicy = origPublish, origRun, origLedger, origPolicy
		resetReceiveLimiters()
	})
	return f
}

func resetReceiveLimiters() {
	sigFailMu.Lock()
	sigFailCount, sigFailResetAt = 0, time.Time{}
	sigFailMu.Unlock()
	uidRateMutex.Lock()
	uidRateLimiters = make(map[string]*rateLimiterEntry)
	uidRateMutex.Unlock()
}

// closeLedger lets go of the file this process holds open, as its exit would.
func (f *receiveFixture) closeLedger() {
	l := globalCommandLedger
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.owner != nil {
		_ = l.owner.Close()
		l.owner = nil
	}
}

// restart replaces the agent process: a new boot, with only the disk carried
// over.
func (f *receiveFixture) restart() {
	f.closeLedger()
	globalCommandLedger = newCommandLedger(func() string { return f.ledgerDir })
	globalCommandLedger.boot = fmt.Sprintf("boot-after-restart-%d", time.Now().UnixNano())
}

// frame signs cmd as terminal-service does: the command signature and the
// signature over the published bytes.
func (f *receiveFixture) frame(cmd commandMsg) testFrame {
	f.t.Helper()
	if cmd.AgentID == "" {
		cmd.AgentID = f.cfg.AgentID
	}
	if cmd.Ts == 0 {
		cmd.Ts = time.Now().UnixMilli()
	}
	if cmd.Args == nil {
		cmd.Args = []string{}
	}
	canonical, err := signatureCanonical(cmd)
	if err != nil {
		f.t.Fatal(err)
	}
	cmd.Signature = generateHMAC(string(canonical), f.cfg.CommandSecret)
	data, err := json.Marshal(cmd)
	if err != nil {
		f.t.Fatal(err)
	}
	mac := commandFrameMAC(commandCredentialsOf(f.cfg), data)
	return testFrame{cmd: cmd, data: data, attributes: map[string]string{
		"agentId":                      cmd.AgentID,
		commandFrameSignatureAttribute: commandFrameSignaturePrefix + hex.EncodeToString(mac),
	}}
}

func (f *receiveFixture) deliver(fr testFrame) *testDelivery {
	f.t.Helper()
	d := &testDelivery{}
	receiveCommand(context.Background(), nil, f.cfg, d, fr.data, fr.attributes)
	if d.acks+d.nacks != 1 {
		f.t.Fatalf("a delivery was settled %d times (acks %d, nacks %d), want exactly once", d.acks+d.nacks, d.acks, d.nacks)
	}
	return d
}

func (f *receiveFixture) results() []resultMsg {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]resultMsg(nil), f.published...)
}

func (f *receiveFixture) runs() []commandMsg {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]commandMsg(nil), f.ran...)
}

func (f *receiveFixture) reset() {
	f.mu.Lock()
	f.published, f.ran = nil, nil
	f.mu.Unlock()
	resetReceiveLimiters()
}

func (f *receiveFixture) wantRuns(n int) {
	f.t.Helper()
	if got := len(f.runs()); got != n {
		f.t.Fatalf("the command ran %d times, want %d", got, n)
	}
}

/* ---------------------------- Fail closed -------------------------------- */

// Every way a config can be short of a registration keeps the agent off the
// command topic. A project id and ambient Google credentials are not enough.
func TestCommandChannel_RefusedWithoutACompleteRegistration(t *testing.T) {
	t.Setenv(pubsubEmulatorHostEnv, "")
	t.Cleanup(drainRegistrationInvalidChan)
	for name, tc := range map[string]struct {
		mutate     func(*Config)
		reregister bool
	}{
		"only a project, by hand": {func(c *Config) {
			c.AgentID, c.CommandSecret = "", ""
			c.TokenEndpoint, c.WIFAudience, c.WIFServiceAccount = "", "", ""
		}, false},
		"no secret":         {func(c *Config) { c.CommandSecret = "" }, false},
		"no agent id":       {func(c *Config) { c.AgentID = "" }, false},
		"no project":        {func(c *Config) { c.ProjectID = "" }, true},
		"no subscription":   {func(c *Config) { c.CommandsSubscription = "" }, true},
		"no results topic":  {func(c *Config) { c.ResultsTopic = "" }, true},
		"no token endpoint": {func(c *Config) { c.TokenEndpoint = "" }, true},
		"no audience":       {func(c *Config) { c.WIFAudience = "" }, true},
		"no cloud account":  {func(c *Config) { c.WIFServiceAccount = "" }, true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := registeredTransportCfg()
			tc.mutate(cfg)
			problem := commandChannelRefusal(cfg)
			if problem == nil {
				t.Fatal("the agent would subscribe")
			}
			if problem.reregister != tc.reregister {
				t.Errorf("reregister = %v, want %v (%s)", problem.reregister, tc.reregister, problem.reason)
			}
			// Credentials on this computer never stand in for the registration.
			key := filepath.Join(t.TempDir(), "key.json")
			if err := os.WriteFile(key, []byte(`{"type":"service_account"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", key)
			if opts, err := commandChannelOptions(cfg); !errors.Is(err, errCommandChannelUnconfigured) || opts != nil {
				t.Fatalf("commandChannelOptions = %v, %v; want no identity at all", opts, err)
			}
			if err := runPubSubConnection(cfg); !errors.Is(err, errCommandChannelUnconfigured) {
				t.Fatalf("runPubSubConnection = %v, want a refusal before any client", err)
			}
			// A registration that cannot be used is cleared, or the tray would offer
			// no way to register again.
			had := cfg.AgentID
			StartPubSubLoop(cfg)
			if cleared := cfg.AgentID != had; cleared != tc.reregister {
				t.Errorf("the registration was cleared: %v, want %v", cleared, tc.reregister)
			}
		})
	}
	if commandChannelRefusal(nil) == nil {
		t.Error("no configuration at all would subscribe")
	}
	if problem := commandChannelRefusal(registeredTransportCfg()); problem != nil {
		t.Errorf("a complete registration is refused: %s", problem.reason)
	}
}

// The emulator is the one way to run without the cloud identity, and it lifts
// nothing else: a secret is still required, and it must be on this computer.
func TestCommandChannel_EmulatorOnlyOnThisComputer(t *testing.T) {
	noWIF := registeredTransportCfg()
	noWIF.TokenEndpoint, noWIF.WIFAudience, noWIF.WIFServiceAccount = "", "", ""
	unregistered := registeredTransportCfg()
	unregistered.CommandSecret = ""

	for _, host := range []string{"localhost:8085", "127.0.0.1:8085", "[::1]:8085"} {
		t.Setenv(pubsubEmulatorHostEnv, host)
		if problem := commandChannelRefusal(noWIF); problem != nil {
			t.Errorf("%s: refused: %s", host, problem.reason)
		}
		if opts, err := commandChannelOptions(noWIF); err != nil || opts != nil {
			t.Errorf("%s: options = %v, %v; want the emulator's own", host, opts, err)
		}
		if commandChannelRefusal(unregistered) == nil {
			t.Errorf("%s: an emulator let an unregistered agent subscribe", host)
		}
	}
	for _, host := range []string{"pubsub.example.com:8085", "10.0.0.7:8085", "localhost.example.com:8085", "0.0.0.0:8085"} {
		t.Setenv(pubsubEmulatorHostEnv, host)
		for name, cfg := range map[string]*Config{"registered": registeredTransportCfg(), "no cloud identity": noWIF} {
			if commandChannelRefusal(cfg) == nil {
				t.Errorf("%s (%s): the agent would talk to an emulator elsewhere", host, name)
			}
		}
	}
}

// What the console says about it at the start.
func TestConnectionInstructions(t *testing.T) {
	t.Setenv(pubsubEmulatorHostEnv, "")
	unregistered, offline := registeredTransportCfg(), registeredTransportCfg()
	unregistered.CommandSecret = ""
	offline.OfflineMode = true
	for _, tc := range []struct {
		name      string
		cfg       *Config
		says, not string
	}{
		{"connected", registeredTransportCfg(), "On ", "tray"},
		{"not registered", unregistered, "→ Register Device", "On "},
		{"disconnected by the person", offline, "→ Disconnect from cloud", "On "},
	} {
		said := captureStdout(t, func() { showConnectionInstructions(tc.cfg) })
		if !strings.Contains(said, tc.says) || strings.Contains(said, tc.not) {
			t.Errorf("%s: it says %s", tc.name, said)
		}
		for _, line := range strings.Split(strings.TrimSpace(said), "\n") {
			if got := utf8.RuneCountInString(line); got != 62 {
				t.Errorf("%s: a line of %d in a box of 62: %s", tc.name, got, line)
			}
		}
	}
}

func TestReceive_NothingRunsWithoutCredentials(t *testing.T) {
	f := newReceiveFixture(t)
	signed := f.frame(commandMsg{ID: "c1", Command: "whoami"})
	for name, drop := range map[string]func(){
		"no secret":   func() { f.cfg.CommandSecret = "" },
		"no agent id": func() { f.cfg.AgentID = "" },
	} {
		f.cfg = registeredTransportCfg()
		drop()
		for _, fr := range []testFrame{signed, signed.edit(t, map[string]any{"signature": nil}), signed.edit(t, map[string]any{"agentId": nil, "signature": nil})} {
			if d := f.deliver(fr); d.acks != 1 {
				t.Errorf("%s: handed back, so it would be delivered again at once", name)
			}
		}
	}
	f.wantRuns(0)
	if got := f.results(); len(got) != 0 {
		t.Fatalf("an unregistered agent answered: %+v", got)
	}
}

/* --------------------------- Authentication ------------------------------ */

func TestReceive_SignedCommandRuns(t *testing.T) {
	f := newReceiveFixture(t)
	d := f.deliver(f.frame(commandMsg{ID: "c1", Command: "whoami", WorkspaceID: "ws-1", UID: "u-1", Cwd: "/work"}))
	f.wantRuns(1)
	if d.acks != 1 || len(f.results()) != 1 || f.results()[0].Status != "success" || f.results()[0].Output != "ran c1" {
		t.Fatalf("acks=%d results=%+v", d.acks, f.results())
	}
}

func TestReceive_UnauthenticatedFramesRunNothing(t *testing.T) {
	f := newReceiveFixture(t)
	base := f.frame(commandMsg{ID: "c1", Command: "whoami", Type: "session_input", SessionID: "sess-9", Input: "hello"})
	other := registeredTransportCfg()
	other.CommandSecret = "another secret"
	forged := (&receiveFixture{t: t, cfg: other}).frame(commandMsg{ID: "c2", Command: "whoami"})

	for name, tc := range map[string]struct {
		fr     testFrame
		answer string // "" = no answer at all
	}{
		"no signature":           {base.edit(t, map[string]any{"signature": nil}), "signature required"},
		"another secret":         {forged, "invalid signature"},
		"another command":        {base.edit(t, map[string]any{"command": "shutdown"}), "invalid signature"},
		"for another computer":   {base.edit(t, map[string]any{"agentId": "someone-else"}), ""},
		"not even JSON":          {testFrame{data: []byte("{not json")}, ""},
		"a changed frame digest": {testFrame{data: base.data, attributes: map[string]string{commandFrameSignatureAttribute: "v2=" + strings.Repeat("00", 32)}}, "invalid frame signature"},
		"a garbled frame digest": {testFrame{data: base.data, attributes: map[string]string{commandFrameSignatureAttribute: "v2=zz"}}, "invalid frame signature"},
	} {
		t.Run(name, func(t *testing.T) {
			f.t = t
			f.reset()
			d := f.deliver(tc.fr)
			f.wantRuns(0)
			if d.acks != 1 {
				t.Errorf("handed back: the same bytes would be delivered again at once, for as long as the topic keeps them")
			}
			got := f.results()
			if tc.answer == "" {
				if len(got) != 0 {
					t.Fatalf("answered: %+v", got)
				}
				return
			}
			if len(got) != 1 || got[0].Status != "unauthorized" || !strings.Contains(got[0].Output, tc.answer) {
				t.Fatalf("results = %+v, want one unauthorized answer saying %q", got, tc.answer)
			}
			// A result typed as a session's error ends that session in the cloud.
			if got[0].Type != "" || got[0].SessionID != "" || got[0].Command != "" || got[0].Cwd != "" {
				t.Errorf("the answer repeats what the forged frame claimed: %+v", got[0])
			}
		})
	}
}

// The fields that the command signature alone does not cover. An edit of any of them
// leaves a frame that the frame signature does not match.
func TestReceive_EditedUnsignedFieldsAreRefused(t *testing.T) {
	f := newReceiveFixture(t)
	base := f.frame(commandMsg{ID: "c1", Command: "whoami", WorkspaceID: "ws-1", UID: "u-1", Cwd: "/work/a", TimeoutMs: 1000})
	for name, fields := range map[string]map[string]any{
		"working directory": {"cwd": "/home/victim/.ssh"},
		"workspace":         {"workspaceID": "ws-attacker"},
		"person":            {"uid": "u-attacker"},
		"terminal":          {"tty": true},
		"timeout":           {"timeoutMs": 86400000},
		"target dropped":    {"agentId": nil},
		"an added field":    {"cwdFallback": "/"},
	} {
		t.Run(name, func(t *testing.T) {
			f.t = t
			f.reset()
			edited := base.edit(t, fields)
			if !verifySignature(edited.cmd, f.cfg.CommandSecret) {
				t.Fatal("the command signature covers this field already, so the case proves nothing")
			}
			f.deliver(edited)
			f.wantRuns(0)
			if got := f.results(); len(got) != 1 || got[0].Status != "unauthorized" {
				t.Fatalf("results = %+v, want one unauthorized answer", got)
			}
		})
	}
	// The frame itself was never the problem.
	f.t = t
	f.reset()
	f.deliver(base)
	f.wantRuns(1)
}

// Dropping the attribute makes a frame look like an older terminal-service's.
// Once this one has said over HTTPS that it signs every frame, that is refused.
func TestReceive_FrameSignatureCannotBeStrippedOnceRequired(t *testing.T) {
	f := newReceiveFixture(t)
	edited := f.frame(commandMsg{ID: "c1", Command: "whoami", Cwd: "/work"}).edit(t, map[string]any{"cwd": "/elsewhere"}).withoutFrameSignature()
	rereads := 0
	globalCommandFramePolicy.reread = func() error { rereads++; return nil }

	globalCommandFramePolicy.learn(commandFrameSignatureVersion)
	f.deliver(edited)
	f.deliver(edited)
	f.wantRuns(0)
	if got := f.results(); len(got) != 2 || !strings.Contains(got[0].Output, "frame signature required") {
		t.Fatalf("results = %+v, want two refusals", got)
	}
	if rereads != 1 {
		t.Errorf("terminal-service was asked %d times within a minute, want once", rereads)
	}
}

// A terminal-service rolled back to a version that does not sign frames must
// not lock this computer out until the next hourly token.
func TestReceive_FrameSignaturePolicyFollowsARollback(t *testing.T) {
	f := newReceiveFixture(t)
	globalCommandFramePolicy.learn(commandFrameSignatureVersion)
	globalCommandFramePolicy.reread = func() error { globalCommandFramePolicy.learn(0); return nil }
	f.deliver(f.frame(commandMsg{ID: "c1", Command: "whoami"}).withoutFrameSignature())
	f.wantRuns(1)

	// An answer that cannot be read changes nothing.
	f.reset()
	globalCommandFramePolicy = &commandFramePolicy{now: time.Now, reread: func() error { return errors.New("offline") }}
	globalCommandFramePolicy.learn(commandFrameSignatureVersion)
	f.deliver(f.frame(commandMsg{ID: "c2", Command: "whoami"}).withoutFrameSignature())
	f.wantRuns(0)
}

func TestReceive_PingIsAnsweredOnlyWhenSigned(t *testing.T) {
	f := newReceiveFixture(t)
	ping := f.frame(commandMsg{ID: "p1", Command: "__ping__"})
	f.deliver(ping.edit(t, map[string]any{"signature": nil}))
	f.deliver(ping.edit(t, map[string]any{"signature": strings.Repeat("0", 64)}))
	if got := f.results(); len(got) != 0 {
		t.Fatalf("a forged ping was answered, which marks this computer online: %+v", got)
	}
	f.deliver(ping)
	if got := f.results(); len(got) != 1 || got[0].Output != "pong" {
		t.Fatalf("results = %+v, want one pong", got)
	}
	// An old ping still is: it proves the computer is there now.
	f.reset()
	f.deliver(f.frame(commandMsg{ID: "p2", Command: "__ping__", Ts: time.Now().Add(-5 * time.Minute).UnixMilli()}))
	if got := f.results(); len(got) != 1 || got[0].Output != "pong" {
		t.Fatalf("results = %+v, want a pong for a ping that waited in the queue", got)
	}
}

func TestReceive_OfflineSettlesWithoutAnswering(t *testing.T) {
	f := newReceiveFixture(t)
	setTestOffline(t, true)
	if d := f.deliver(f.frame(commandMsg{ID: "c1", Command: "whoami"})); d.acks != 1 {
		t.Error("handed back while offline")
	}
	f.wantRuns(0)
	if got := f.results(); len(got) != 0 {
		t.Fatalf("answered while offline: %+v", got)
	}
}

/* ------------------------------ Limits ----------------------------------- */

// A frame that names a person spends that person's limit only when it is theirs.
func TestReceive_ForgedFramesCannotSpendSomebodysRateLimit(t *testing.T) {
	f := newReceiveFixture(t)
	f.cfg.RateLimitPerSecond, f.cfg.RateLimitBurst = 1, 2
	victim := "u-victim"
	for i := range 200 {
		f.deliver(f.frame(commandMsg{ID: fmt.Sprintf("x%d", i), Command: "whoami", UID: victim}).edit(t, map[string]any{"signature": strings.Repeat("0", 64)}))
	}
	if got := len(f.results()); got != maxSigFailsPerMinute {
		t.Errorf("200 forged frames were answered %d times, want at most %d a minute", got, maxSigFailsPerMinute)
	}
	uidRateMutex.RLock()
	_, charged := uidRateLimiters[victim]
	uidRateMutex.RUnlock()
	if charged {
		t.Error("a forged frame was charged to the person it named")
	}
	f.deliver(f.frame(commandMsg{ID: "real", Command: "whoami", UID: victim}))
	f.wantRuns(1)
}

func TestReceive_RateLimitStillHoldsForSignedCommands(t *testing.T) {
	f := newReceiveFixture(t)
	f.cfg.RateLimitPerSecond, f.cfg.RateLimitBurst = 1, 2
	for i := range 5 {
		f.deliver(f.frame(commandMsg{ID: fmt.Sprintf("c%d", i), Command: "whoami", UID: "u-1"}))
	}
	if got := len(f.runs()); got < 2 || got > 3 {
		t.Fatalf("%d of 5 commands ran with a burst of 2", got)
	}
}

func TestReceive_StaleCommands(t *testing.T) {
	f := newReceiveFixture(t)
	now := time.Now()
	for name, ts := range map[string]int64{
		"too old":           now.Add(-2 * time.Minute).UnixMilli(),
		"from the future":   now.Add(2 * time.Minute).UnixMilli(),
		"before the epoch":  -1,
		"the epoch's start": 1,
	} {
		f.reset()
		f.deliver(f.frame(commandMsg{ID: name, Command: "whoami", Ts: ts}))
		if got := f.results(); len(got) != 1 || got[0].Status != "stale" {
			t.Errorf("%s: results = %+v, want one stale refusal", name, got)
		}
		f.wantRuns(0)
	}

	// No timestamp at all never ages, so it is stale too.
	f.reset()
	cmd := commandMsg{ID: "none", Command: "whoami", AgentID: f.cfg.AgentID, Args: []string{}}
	canonical, err := signatureCanonical(cmd)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Signature = generateHMAC(string(canonical), f.cfg.CommandSecret)
	f.deliver(testFrame{cmd: cmd}.reencoded(t))
	f.wantRuns(0)
}

// Demand commands skip the ordinary age check, which left a captured one
// valid for ever.
func TestReceive_DemandCommandHasAnAgeLimit(t *testing.T) {
	f := newReceiveFixture(t)
	for _, age := range []time.Duration{demandCommandMaxAge + time.Minute, -demandCommandMaxAge - time.Minute} {
		if d := f.deliver(f.frame(commandMsg{ID: "u1", Command: cliSmokeCommand, Args: []string{"noSuchAgent"}, RefreshID: "r1", Ts: time.Now().Add(-age).UnixMilli()})); d.acks != 1 {
			t.Error("handed back")
		}
	}
	if got := f.results(); len(got) != 0 {
		t.Fatalf("a day-old demand command was answered: %+v", got)
	}
	// One that waited out a long sleep still is.
	f.deliver(f.frame(commandMsg{ID: "u2", Command: cliSmokeCommand, Args: []string{"noSuchAgent"}, RefreshID: "r2", Ts: time.Now().Add(-9 * time.Minute).UnixMilli()}))
	if got := f.results(); len(got) != 1 || got[0].RefreshID != "r2" {
		t.Fatalf("results = %+v, want the one correlated answer", got)
	}
}

func TestReceive_OversizedCommandNeedsASignatureToBeAnswered(t *testing.T) {
	f := newReceiveFixture(t)
	big := f.frame(commandMsg{ID: "c1", Type: "session_start", SessionID: "sess-1", Command: "claude", Input: strings.Repeat("x", maxPubSubCommandMessageBytes+1)})
	f.deliver(big.edit(t, map[string]any{"signature": nil}))
	if got := f.results(); len(got) != 1 || got[0].SessionID != "" {
		t.Fatalf("results = %+v: an unsigned frame ended the session it named", got)
	}
	f.reset()
	f.deliver(big)
	if got := f.results(); len(got) != 1 || got[0].SessionID != "sess-1" || !strings.Contains(got[0].Output, "exceeds") {
		t.Fatalf("results = %+v, want the session's own error", got)
	}
}

// A frame whose `command` is a command line names no program to approve or to
// start, whatever the allow list says.
func TestReceive_RefusesACommandThatIsNotOneProgram(t *testing.T) {
	for _, sessionID := range []string{"", "s1"} {
		t.Run("session "+sessionID, func(t *testing.T) {
			f := newReceiveFixture(t)
			cmd := commandMsg{ID: "c1", Command: "ping ; calc", UID: "u1", WorkspaceID: "ws1"}
			if sessionID != "" {
				cmd.Type, cmd.SessionID = "session_start", sessionID
				markFenceReportApplied()
				t.Cleanup(resetFenceReport)
			}
			f.cfg.EnableAllowList = true
			origList, origDialog := defaultAllowList, commandApprovalDialogFn
			t.Cleanup(func() { defaultAllowList, commandApprovalDialogFn = origList, origDialog })
			defaultAllowList = &AllowList{}
			defaultAllowList.compiled = append(defaultAllowList.compiled, patternToRegex("ping *"))
			commandApprovalDialogFn = func(string, []string, string, int) ApprovalResult {
				t.Error("the person was asked about a command that cannot run")
				return ApprovalOnce
			}

			d := f.deliver(f.frame(cmd))
			if d.acks != 1 || d.nacks != 0 {
				t.Errorf("acks=%d nacks=%d, want one ack", d.acks, d.nacks)
			}
			f.wantRuns(0)
			res := f.results()
			if len(res) != 1 || res[0].Status != "denied" || res[0].RejectionReason != "INVALID_COMMAND" || res[0].SessionID != sessionID {
				t.Fatalf("results = %+v, want one INVALID_COMMAND refusal", res)
			}
		})
	}
}
