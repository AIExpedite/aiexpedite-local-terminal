package main

// One signed command acts at most once (command_ledger.go). The cases drive
// receiveCommand, so what they prove is that the command did not run again, not
// that a map has an entry.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func (f *receiveFixture) rows() []string {
	f.t.Helper()
	entries, err := os.ReadDir(f.ledgerDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		f.t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), commandLedgerRowSuffix) {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestLedger_RepeatedDeliveryRunsOnce(t *testing.T) {
	f := newReceiveFixture(t)
	fr := f.frame(commandMsg{ID: "c1", Command: "deploy", WorkspaceID: "ws-1", UID: "u-1", Cwd: "/work"})
	f.deliver(fr)
	for range 3 {
		if d := f.deliver(fr); d.acks != 1 {
			t.Fatal("a repeat was handed back, so it would come again at once")
		}
	}
	f.wantRuns(1)
	if got := f.results(); len(got) != 1 {
		t.Fatalf("published %d answers, want the one", len(got))
	}

	// Across a restart of the agent.
	f.restart()
	f.deliver(fr)
	f.wantRuns(1)
}

// The signature says nothing about these fields, so they must not make a
// repeated frame look like a new command either.
func TestLedger_EditedRepeatIsStillTheSameCommand(t *testing.T) {
	f := newReceiveFixture(t)
	fr := f.frame(commandMsg{ID: "c1", Command: "deploy", WorkspaceID: "ws-1", UID: "u-1", Cwd: "/work"}).withoutFrameSignature()
	f.deliver(fr)
	f.restart()
	for _, fields := range []map[string]any{{"cwd": "/elsewhere"}, {"workspaceID": "ws-2"}, {"uid": "u-2"}, {"timeoutMs": 5}, {"tty": true}} {
		f.deliver(fr.edit(t, fields))
	}
	f.wantRuns(1)
}

// terminal-service sends one id again, signed anew, when a queued command could
// not start (an update was draining). That is a new command.
func TestLedger_SameIDSignedAgainRuns(t *testing.T) {
	f := newReceiveFixture(t)
	now := time.Now().UnixMilli()
	f.deliver(f.frame(commandMsg{ID: "c1", Command: "deploy", Ts: now - 1000}))
	f.deliver(f.frame(commandMsg{ID: "c1", Command: "deploy", Ts: now}))
	f.wantRuns(2)
}

// The defect itself: a command that ran and could not publish its answer used
// to be handed back and run again.
func TestLedger_FailedPublishSendsTheStoredAnswer(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		t.Run(fmt.Sprintf("restarted=%v", restarted), func(t *testing.T) {
			f := newReceiveFixture(t)
			count := 0
			f.run = func(commandMsg) (string, workFolder, error) {
				count++
				return fmt.Sprintf("run number %d", count), workFolder{}, nil
			}
			fr := f.frame(commandMsg{ID: "c1", Command: "deploy", WorkspaceID: "ws-1", UID: "u-1"})
			f.failPublishes = 2
			if d := f.deliver(fr); d.nacks != 1 {
				t.Fatal("an answer that was not published must be handed back")
			}
			if restarted {
				f.restart()
			}
			if d := f.deliver(fr); d.nacks != 1 {
				t.Fatal("the second failure must be handed back too")
			}
			if d := f.deliver(fr); d.acks != 1 {
				t.Fatal("the answer went out, so the message is done")
			}
			f.wantRuns(1)
			got := f.results()
			if len(got) != 1 || got[0].Output != "run number 1" || got[0].ID != "c1" || got[0].WorkspaceID != "ws-1" {
				t.Fatalf("results = %+v, want the first run's own answer", got)
			}
			f.deliver(fr)
			if len(f.results()) != 1 {
				t.Error("the answer was sent twice")
			}
			// Output is not left lying on the disk once it is out.
			for _, name := range f.rows() {
				raw, err := os.ReadFile(filepath.Join(f.ledgerDir, name))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(raw), "run number") {
					t.Errorf("%s still holds the command's output: %s", name, raw)
				}
			}
		})
	}
}

// A message whose ack deadline passed is not delivered to this process again,
// so its stored answer is sent without being asked for.
func TestLedger_OwedAnswersAreSentOnConnect(t *testing.T) {
	f := newReceiveFixture(t)
	f.failPublishes = 1
	fr := f.frame(commandMsg{ID: "c1", Command: "deploy"})
	f.deliver(fr)
	f.restart()
	globalCommandLedger.publishOwedAnswers(context.Background(), nil)
	globalCommandLedger.publishOwedAnswers(context.Background(), nil)
	if got := f.results(); len(got) != 1 || got[0].Output != "ran c1" {
		t.Fatalf("results = %+v, want the stored answer once", got)
	}
	f.deliver(fr)
	f.wantRuns(1)
	if got := f.results(); len(got) != 1 {
		t.Fatalf("the redelivery sent it again: %+v", got)
	}
}

// The process died, or panicked, part way through. Nobody can say what the
// command did, so it is never run again.
func TestLedger_InterruptedCommandIsNotRepeated(t *testing.T) {
	t.Run("the process is gone", func(t *testing.T) {
		f := newReceiveFixture(t)
		fr := f.frame(commandMsg{ID: "c1", Command: "deploy"})
		claim, _, _, err := globalCommandLedger.claim(fr.cmd)
		if err != nil || claim == nil {
			t.Fatal(err)
		}
		if err := claim.start(); err != nil {
			t.Fatal(err)
		}
		f.restart()
		f.deliver(fr)
		f.wantRuns(0)
		if got := f.results(); len(got) != 1 || got[0].ErrorCode != interruptedCommandErrorCode || got[0].Status != "error" {
			t.Fatalf("results = %+v, want one interrupted answer", got)
		}
		f.deliver(fr)
		if got := f.results(); len(got) != 1 {
			t.Errorf("answered %d times", len(got))
		}
	})
	t.Run("the handler panicked", func(t *testing.T) {
		f := newReceiveFixture(t)
		f.run = func(commandMsg) (string, workFolder, error) { panic("half way") }
		fr := f.frame(commandMsg{ID: "c1", Command: "deploy"})
		if d := f.deliver(fr); d.nacks != 1 {
			t.Fatal("a panic must hand the message back")
		}
		f.deliver(fr)
		f.wantRuns(1)
		if got := f.results(); len(got) != 1 || got[0].ErrorCode != interruptedCommandErrorCode {
			t.Fatalf("results = %+v, want one interrupted answer", got)
		}
	})
}

// An update runs two agents side by side for a moment. The one that did not
// start the command leaves it alone.
func TestLedger_OverlappingProcessesRunACommandOnce(t *testing.T) {
	f := newReceiveFixture(t)
	fr := f.frame(commandMsg{ID: "c1", Command: "deploy"})
	first := newCommandLedger(func() string { return f.ledgerDir })
	first.boot = "the-other-process"
	t.Cleanup(func() { _ = first.owner.Close() })
	firstClaim, _, _, err := first.claim(fr.cmd)
	if err != nil {
		t.Fatal(err)
	}
	// Both claimed it, and the other one started first.
	second, seen, _, err := globalCommandLedger.claim(fr.cmd)
	if err != nil || seen != commandUnseen {
		t.Fatalf("seen=%v err=%v", seen, err)
	}
	if err := firstClaim.start(); err != nil {
		t.Fatal(err)
	}
	if err := second.start(); !errors.Is(err, errCommandClaimLost) {
		t.Fatalf("start = %v, want the claim lost", err)
	}
	second.handBack()

	// It is running over there: dropped here, and not called interrupted.
	if d := f.deliver(fr); d.acks != 1 {
		t.Error("handed back")
	}
	f.wantRuns(0)
	if got := f.results(); len(got) != 0 {
		t.Fatalf("answered for the other process: %+v", got)
	}
}

func TestLedger_ConcurrentDeliveriesRunOnce(t *testing.T) {
	f := newReceiveFixture(t)
	started, release := make(chan struct{}), make(chan struct{})
	f.run = func(commandMsg) (string, workFolder, error) {
		close(started)
		<-release
		return "done", workFolder{}, nil
	}
	fr := f.frame(commandMsg{ID: "c1", Command: "deploy"})
	var wg sync.WaitGroup
	wg.Go(func() {
		receiveCommand(context.Background(), nil, f.cfg, &testDelivery{}, fr.data, fr.attributes)
	})
	<-started
	for range 3 {
		f.deliver(fr)
	}
	close(release)
	wg.Wait()
	f.wantRuns(1)
	if got := f.results(); len(got) != 1 || got[0].Output != "done" {
		t.Fatalf("results = %+v", got)
	}
}

// The record is on disk before the command does anything.
func TestLedger_RecordedBeforeItActs(t *testing.T) {
	f := newReceiveFixture(t)
	var atStart []string
	f.run = func(commandMsg) (string, workFolder, error) { atStart = f.rows(); return "", workFolder{}, nil }
	f.deliver(f.frame(commandMsg{ID: "c1", Command: "deploy"}))
	if len(atStart) != 1 {
		t.Fatalf("rows when the command ran: %v, want its own", atStart)
	}
}

// With no record there would be nothing to recognise a repeat by.
func TestLedger_RefusesWhatItCannotRecord(t *testing.T) {
	f := newReceiveFixture(t)
	writable := globalCommandLedger.writeRow
	globalCommandLedger.writeRow = func(string, []byte, bool) error { return errors.New("no space left on device") }
	fr := f.frame(commandMsg{ID: "c1", Command: "deploy"})
	if d := f.deliver(fr); d.acks != 1 {
		t.Fatal("handed back, so it would spin until the disk has room")
	}
	f.wantRuns(0)
	if got := f.results(); len(got) != 1 || got[0].Status != "error" || !strings.Contains(got[0].Output, "did not run it") {
		t.Fatalf("results = %+v, want a refusal that says so", got)
	}

	// A message to a session running here, and the commands that free the disk,
	// still go through, and are still recognised when repeated.
	for _, cmd := range []commandMsg{
		{ID: "s1", Type: "session_end", SessionID: "sess-1"},
		{ID: "w1", Command: worktreeListCommand, Args: []string{"{}"}},
	} {
		f.reset()
		globalSessionManagerNil(t)
		fr := f.frame(cmd)
		f.deliver(fr)
		if got := f.results(); len(got) != 1 || strings.Contains(got[0].Output, "did not run it") {
			t.Fatalf("%s: results = %+v, want it handled", cmd.ID, got)
		}
		f.deliver(fr)
		if got := f.results(); len(got) != 1 {
			t.Fatalf("%s: a repeat was handled again: %+v", cmd.ID, got)
		}
	}
	globalCommandLedger.writeRow = writable
}

// globalSessionManagerNil takes the session manager away for a test, so a
// session command that reaches dispatch answers with one error and starts
// nothing: one answer is one dispatch.
func globalSessionManagerNil(t *testing.T) {
	t.Helper()
	orig := globalSessionManager
	globalSessionManager = nil
	t.Cleanup(func() { globalSessionManager = orig })
	resetFenceReportForTest(t)
	markFenceReportApplied()
}

func TestLedger_SessionCommandsAreDispatchedOnce(t *testing.T) {
	f := newReceiveFixture(t)
	globalSessionManagerNil(t)
	for _, cmd := range []commandMsg{
		{ID: "a", Type: "session_start", SessionID: "sess-1", Command: "claude"},
		{ID: "b", Type: "session_input", SessionID: "sess-1", Input: "rm -rf build\n"},
		{ID: "c", Type: "session_end", SessionID: "sess-1"},
	} {
		f.reset()
		fr := f.frame(cmd)
		f.deliver(fr)
		f.deliver(fr)
		f.restart()
		f.deliver(fr)
		if got := f.results(); len(got) != 1 {
			t.Errorf("%s: dispatched %d times, want once: %+v", cmd.Type, len(got), got)
		}
	}
}

// A person's No is an answer like any other: asked once, and sent again if it
// did not get out.
func TestLedger_DeniedCommandIsAskedOnce(t *testing.T) {
	f := newReceiveFixture(t)
	f.cfg.EnableAllowList = true
	orig, origList := commandApprovalDialogFn, defaultAllowList
	t.Cleanup(func() { commandApprovalDialogFn, defaultAllowList = orig, origList })
	defaultAllowList = &AllowList{}
	asked := 0
	commandApprovalDialogFn = func(string, []string, string, int) ApprovalResult { asked++; return ApprovalDeny }

	f.failPublishes = 1
	fr := f.frame(commandMsg{ID: "c1", Command: "deploy"})
	f.deliver(fr)
	f.deliver(fr)
	f.deliver(fr)
	f.wantRuns(0)
	if asked != 1 {
		t.Errorf("the person was asked %d times", asked)
	}
	if got := f.results(); len(got) != 1 || got[0].Status != "denied" {
		t.Fatalf("results = %+v, want one denial", got)
	}
}

// A command refused for a passing reason has not acted, so a later delivery may
// still run it.
func TestLedger_HandedBackCommandMayStillRun(t *testing.T) {
	f := newReceiveFixture(t)
	fr := f.frame(commandMsg{ID: "c1", Command: "deploy"})
	claim, _, _, err := globalCommandLedger.claim(fr.cmd)
	if err != nil {
		t.Fatal(err)
	}
	d := &claimedDelivery{commandDelivery: &testDelivery{}, claim: claim}
	d.Nack()
	f.deliver(fr)
	f.wantRuns(1)
}

// Whatever time a command is dated, and however many rows there are, its row stays
// until the command is too old to be admitted.
func TestLedger_ARowOutlivesTheAdmissionOfItsCommand(t *testing.T) {
	for name, tc := range map[string]struct {
		command string
		ahead   time.Duration // of this computer's clock
		window  time.Duration
	}{
		"an ordinary command":              {"deploy", 0, maxCommandAgeSec * time.Second},
		"an ordinary command, dated ahead": {"deploy", maxCommandAgeSec * time.Second, maxCommandAgeSec * time.Second},
		"a worktree command":               {worktreeRemoveCommand, 0, maxSignedCommandWindow},
		"a demand command":                 {cliSmokeCommand, 0, demandCommandMaxAge},
		"a demand command, dated ahead":    {cliSmokeCommand, demandCommandMaxAge, demandCommandMaxAge},
	} {
		for room, rows := range map[string]int{"with room": commandLedgerCrowded, "with too many rows": 0} {
			t.Run(name+" "+room, func(t *testing.T) {
				f := newReceiveFixture(t)
				l, handled := globalCommandLedger, time.Now()
				now, dated := handled, handled.Add(tc.ahead)
				l.crowded, l.now = rows, func() time.Time { return now }
				cmd := f.frame(commandMsg{ID: "c1", Command: tc.command, Ts: dated.UnixMilli(),
					DeliveryExpiresAt: dated.Add(maxSignedCommandWindow).UnixMilli()}).cmd
				seenAt := func(at time.Time) commandSeen {
					now = at
					l.mu.Lock()
					l.lastSweep = time.Time{}
					l.sweepLocked()
					l.mu.Unlock()
					seen, _ := l.lookup(cmd)
					return seen
				}
				claim, _, _, err := l.claim(cmd)
				mustDo(t, err)
				mustDo(t, claim.start())
				mustDo(t, claim.store(resultMsg{ID: "c1"}))
				claim.settle()

				last := dated.Add(tc.window)
				if seen := seenAt(last); seen != commandSettled {
					t.Errorf("seen = %v after %v, and it could still be admitted", seen, last.Sub(handled))
				}
				gone := handled.Add(commandLedgerRetention + time.Minute)
				if rows == 0 {
					gone = last.Add(commandLedgerMinRetention + time.Minute)
				}
				if seen := seenAt(gone); seen != commandUnseen {
					t.Errorf("seen = %v after %v, want its row gone", seen, gone.Sub(handled))
				}
			})
		}
	}
}

func TestLedger_ADemandCommandIsAnsweredOnceOnABusyComputer(t *testing.T) {
	f := newReceiveFixture(t)
	now := time.Now()
	globalCommandLedger.crowded, globalCommandLedger.now = 0, func() time.Time { return now }
	probe := f.frame(commandMsg{ID: "u1", Command: cliSmokeCommand, Args: []string{"noSuchAgent"}, RefreshID: "r1"})
	f.deliver(probe)
	now = now.Add(2 * time.Hour)
	f.deliver(f.frame(commandMsg{ID: "later", Command: "deploy"}))
	f.deliver(probe)
	if got := f.results(); len(got) != 2 || got[0].RefreshID != "r1" || got[1].ID != "later" {
		t.Fatalf("results = %+v, want one answer to each command", got)
	}
}

func TestLedger_RowsAreSweptAfterTheirRetention(t *testing.T) {
	f := newReceiveFixture(t)
	now := time.Now()
	globalCommandLedger.now = func() time.Time { return now }
	old := f.frame(commandMsg{ID: "old", Command: "deploy"})
	f.deliver(old)
	if len(f.rows()) != 1 {
		t.Fatalf("rows = %v", f.rows())
	}
	// Well past the 60 seconds a command may be old, the row is still there.
	now = now.Add(commandLedgerRetention - time.Minute)
	f.deliver(f.frame(commandMsg{ID: "later", Command: "deploy"}))
	if len(f.rows()) != 2 {
		t.Fatalf("a row was swept before its retention: %v", f.rows())
	}
	now = now.Add(2*time.Minute + commandLedgerSweepInterval)
	f.deliver(f.frame(commandMsg{ID: "latest", Command: "deploy"}))
	if got := len(f.rows()); got > 1 {
		t.Errorf("%d rows left, want the expired ones gone", got)
	}
}

// A damaged row still says that its command was started.
func TestLedger_UnreadableRowIsNotForgotten(t *testing.T) {
	f := newReceiveFixture(t)
	fr := f.frame(commandMsg{ID: "c1", Command: "deploy"})
	f.deliver(fr)
	for _, name := range f.rows() {
		if err := os.WriteFile(filepath.Join(f.ledgerDir, name), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.restart()
	f.deliver(fr)
	f.wantRuns(1)

	// Nor does a ledger with too many rows take it for one that is too old.
	now := time.Now().Add(2 * time.Hour)
	globalCommandLedger.crowded, globalCommandLedger.now = 0, func() time.Time { return now }
	for _, name := range f.rows() {
		wtWrite(t, filepath.Join(f.ledgerDir, name), "{")
	}
	f.deliver(f.frame(commandMsg{ID: "later", Command: "deploy"}))
	f.deliver(fr)
	f.wantRuns(2)
}

// A relay turn has its own inbox, whose row goes once the broker has confirmed
// the ack. A captured SEND must not run again after that, inside its freshness
// window.
func TestLedger_ConfirmedRelayTurnCannotBeReplayed(t *testing.T) {
	f := newReceiveFixture(t)
	globalSessionManagerNil(t)
	origInbox := globalRelayTurnInbox
	globalRelayTurnInbox = newRelayTurnInbox(func() string { return filepath.Join(t.TempDir(), relayTurnInboxFileName) })
	t.Cleanup(func() { globalRelayTurnInbox.release(); globalRelayTurnInbox = origInbox })

	send := f.frame(commandMsg{ID: relayTurnEnvelopePrefix + "t1", Type: "session_input", SessionID: "sess-1", Input: "deploy it"})
	decision, _ := globalRelayTurnInbox.Begin(send.cmd, "t1", f.cfg.AgentID)
	if decision != relayTurnRun {
		t.Fatalf("decision = %v", decision)
	}
	if _, ok, err := globalRelayTurnInbox.Accept("sess-1", "t1"); !ok || err != nil {
		t.Fatalf("accept: %v %v", ok, err)
	}
	globalRelayTurnInbox.Finish("sess-1", "t1")
	rememberRelayTurn(send.cmd)

	// Until it is confirmed, the broker publishes the SEND again to get its ack.
	f.deliver(send)
	if got := f.results(); len(got) != 0 {
		for _, r := range got {
			if r.Type == "session_error" {
				t.Fatalf("an accepted turn was dispatched again: %+v", got)
			}
		}
	}

	f.reset()
	if n := globalRelayTurnInbox.ConfirmAcked("sess-1", []string{"t1"}); n != 1 {
		t.Fatalf("confirmed %d rows", n)
	}
	f.deliver(send)
	if got := f.results(); len(got) != 0 {
		t.Fatalf("a confirmed turn was handled again: %+v", got)
	}
	if rows := globalRelayTurnInbox.snapshot(); len(rows) != 0 {
		t.Fatalf("the replay claimed a new row: %+v", rows)
	}
}

// The broker's confirmation can arrive while the turn is still being
// dispatched, and the row is then gone by the time the dispatch returns.
func TestLedger_RelayTurnConfirmedDuringDispatchIsRemembered(t *testing.T) {
	f := newReceiveFixture(t)
	origInbox := globalRelayTurnInbox
	globalRelayTurnInbox = newRelayTurnInbox(func() string { return filepath.Join(t.TempDir(), relayTurnInboxFileName) })
	t.Cleanup(func() { globalRelayTurnInbox.release(); globalRelayTurnInbox = origInbox })

	send := f.frame(commandMsg{ID: relayTurnEnvelopePrefix + "t1", Type: "session_input", SessionID: "sess-1", Input: "deploy it"})
	globalRelayTurnInbox.Begin(send.cmd, "t1", f.cfg.AgentID)
	if _, ok, err := globalRelayTurnInbox.Accept("sess-1", "t1"); !ok || err != nil {
		t.Fatalf("accept: %v %v", ok, err)
	}
	globalRelayTurnInbox.ConfirmAcked("sess-1", []string{"t1"})
	globalRelayTurnInbox.Finish("sess-1", "t1")
	if rows := globalRelayTurnInbox.snapshot(); len(rows) != 0 {
		t.Fatalf("rows = %+v, want the confirmed one gone", rows)
	}
	rememberRelayTurn(send.cmd)
	if !relayTurnReplayed(send.cmd) {
		t.Fatal("the turn was forgotten: a replay of its SEND would run it again")
	}

	// A turn no manager accepted may still run on a later delivery.
	refused := f.frame(commandMsg{ID: relayTurnEnvelopePrefix + "t2", Type: "session_input", SessionID: "sess-1", Input: "later"})
	globalRelayTurnInbox.Begin(refused.cmd, "t2", f.cfg.AgentID)
	globalRelayTurnInbox.Finish("sess-1", "t2")
	rememberRelayTurn(refused.cmd)
	if relayTurnReplayed(refused.cmd) {
		t.Error("a turn that never started was written off")
	}
}
