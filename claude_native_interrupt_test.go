package main

import (
	"strings"
	"testing"
	"time"
)

func TestClaudeInterrupt_WritesControlRequestConsumesResponseAndAllowsNextTurn(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	child := newFakeClaudeChildLaunched(t, m, "s-int", "2.1.330")

	if err := m.Interrupt("s-int", "stop-12345"); err != nil {
		t.Fatalf("Interrupt failed: %v", err)
	}
	got := child.next()
	want := `{"type":"control_request","request_id":"aix-interrupt-stop-12345","request":{"subtype":"interrupt"}}`
	if got != want {
		t.Fatalf("interrupt frame = %s\nwant %s", got, want)
	}

	// Child emits control_response for aix-interrupt-*; readStream must swallow
	// it (never publish to chat).
	child.print(successResponse("aix-interrupt-stop-12345", ""))
	// Child then emits a normal result frame settling the interrupted turn.
	child.print(`{"type":"result","subtype":"success","is_error":false,"result":"interrupted"}`)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if child.session.turnSettled.Load() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !child.session.turnSettled.Load() {
		t.Fatal("expected turnSettled to become true after result frame")
	}

	for _, msg := range child.publishedMessages() {
		if strings.Contains(msg.Output, claudeInterruptRequestIDPrefix) {
			t.Fatalf("interrupt control_response must not be forwarded to chat: %s", msg.Output)
		}
	}

	// Session stays alive and accepts another turn afterwards.
	if err := m.Send("s-int", "follow-up after stop"); err != nil {
		t.Fatalf("Send after interrupt failed: %v", err)
	}
	nextFrame := child.next()
	if !strings.Contains(nextFrame, "follow-up after stop") {
		t.Fatalf("expected follow-up user envelope, got %s", nextFrame)
	}
}

// A Stop redelivered after a follow-up has started must not stop that turn,
// whether its first delivery interrupted a turn or found the session idle. A
// new Stop still works.
func TestClaudeInterrupt_RedeliveredIDNeverStopsALaterTurn(t *testing.T) {
	for name, idleAtFirstDelivery := range map[string]bool{"first interrupted a turn": false, "first found it idle": true} {
		t.Run(name, func(t *testing.T) {
			m := NewClaudeNativeManager(nil)
			child := newFakeClaudeChildLaunched(t, m, "s-redeliver", "2.1.330")
			child.session.turnSettled.Store(idleAtFirstDelivery)

			if err := m.Interrupt("s-redeliver", "stop-first"); err != nil {
				t.Fatalf("first delivery failed: %v", err)
			}
			if !idleAtFirstDelivery {
				if got := child.next(); !strings.Contains(got, "aix-interrupt-stop-first") {
					t.Fatalf("first delivery wrote %s, want its interrupt", got)
				}
			}
			child.session.turnSettled.Store(true)
			if err := m.Send("s-redeliver", "follow-up"); err != nil {
				t.Fatalf("Send failed: %v", err)
			}
			if got := child.next(); !strings.Contains(got, "follow-up") {
				t.Fatalf("expected the follow-up turn, got %s", got)
			}

			if err := m.Interrupt("s-redeliver", "stop-first"); err != nil {
				t.Fatalf("redelivery should be a no-op, got %v", err)
			}
			if err := m.Interrupt("s-redeliver", "stop-second"); err != nil {
				t.Fatalf("new Stop failed: %v", err)
			}
			// Frames arrive in write order, so a redelivered interrupt would
			// be read here before the new one.
			if got := child.next(); !strings.Contains(got, "aix-interrupt-stop-second") {
				t.Fatalf("next frame = %s, want only the new Stop's interrupt", got)
			}
		})
	}
}

func TestClaudeInterrupt_NoOpWhenIdleOrEndedOrMissing(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	if err := m.Interrupt("does-not-exist", "stop-12345"); err != nil {
		t.Fatalf("missing session should be a no-op, got %v", err)
	}

	child := newFakeClaudeChildLaunched(t, m, "s-idle", "2.1.330")
	child.session.turnSettled.Store(true)
	if err := m.Interrupt("s-idle", "stop-12345"); err != nil {
		t.Fatalf("idle session interrupt failed: %v", err)
	}
	select {
	case unexpected := <-child.received:
		t.Fatalf("expected no frame written when idle, got %s", unexpected)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestClaudeInterrupt_RefusesUncertifiedVersionAndBadInput(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	_ = newFakeClaudeChildLaunched(t, m, "s-old", "2.1.329")
	if err := m.Interrupt("s-old", "stop-12345"); err == nil {
		t.Fatal("expected uncertified Claude version to be refused")
	}

	for _, bad := range []string{
		``,
		`{}`,
		`{"interruptId":"bad id with spaces"}`,
		`{"interruptId":"stop-12345","extra":true}`,
		`{"interruptId":"stop-12345"}{}`,
	} {
		if _, err := parseClaudeInterruptInput(bad); err == nil {
			t.Fatalf("parseClaudeInterruptInput(%q) succeeded, want error", bad)
		}
	}
	if in, err := parseClaudeInterruptInput(`{"interruptId":"stop_abc-123"}`); err != nil || in.InterruptID != "stop_abc-123" {
		t.Fatalf("valid input failed: %+v, %v", in, err)
	}
}

func TestClaudeInterrupt_DrainAndCommandRouting(t *testing.T) {
	if !isClaudeNativeCommand(claudeNativeInterruptCommandType) {
		t.Fatal("claude_native_interrupt must be recognized as a Claude native command")
	}
	if !isDrainPassThrough(commandMsg{Type: claudeNativeInterruptCommandType}) {
		t.Fatal("claude_native_interrupt must pass through while draining")
	}
	if claudeTurnInterruptCertified("") || claudeTurnInterruptCertified("2.1.329") {
		t.Fatal("versions below 2.1.330 must not be certified")
	}
	if !claudeTurnInterruptCertified("2.1.330") || !claudeTurnInterruptCertified("2.1.358") {
		t.Fatal("versions >= 2.1.330 must be certified")
	}
}
