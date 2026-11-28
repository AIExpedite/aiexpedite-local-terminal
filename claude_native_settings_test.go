package main

// Tests for the in-place Claude effort change (claude_native_settings.go)
// against an in-process fake child: the test reads what the device writes to
// the child's stdin and scripts what the child prints on stdout, through the
// session's real readStream.

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeClaudeChild struct {
	t        *testing.T
	session  *ClaudeNativeSession
	stdout   *io.PipeWriter
	mu       sync.Mutex
	frames   []string
	received chan string

	publishedMu sync.Mutex
	published   []resultMsg
}

// newFakeClaudeChild registers a running session on m whose stdio is the
// fake's, and runs the session's real readStream on it.
func newFakeClaudeChild(t *testing.T, m *ClaudeNativeManager, id string) *fakeClaudeChild {
	return newFakeClaudeChildLaunched(t, m, id, "")
}

// newFakeClaudeChildLaunched is newFakeClaudeChild for a child spawned from a
// `claude` of launchedVersion ("" = unknown).
func newFakeClaudeChildLaunched(t *testing.T, m *ClaudeNativeManager, id, launchedVersion string) *fakeClaudeChild {
	t.Helper()
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	session := &ClaudeNativeSession{
		ID:         id,
		Stdin:      stdinW,
		Stdout:     stdoutR,
		Stderr:     io.NopCloser(strings.NewReader("")),
		status:     "running",
		done:       make(chan struct{}),
		streamDone: make(chan struct{}),

		launchedVersion: launchedVersion,
	}
	f := &fakeClaudeChild{t: t, session: session, stdout: stdoutW, received: make(chan string, 16)}
	m.mu.Lock()
	m.sessions[id] = session
	m.mu.Unlock()
	go func() {
		scanner := bufio.NewScanner(stdinR)
		for scanner.Scan() {
			line := scanner.Text()
			f.mu.Lock()
			f.frames = append(f.frames, line)
			f.mu.Unlock()
			f.received <- line
		}
	}()
	go m.readStream(session, func(res resultMsg) {
		f.publishedMu.Lock()
		f.published = append(f.published, res)
		f.publishedMu.Unlock()
	})
	t.Cleanup(func() {
		_ = stdoutW.Close()
		_ = stdinW.Close()
		<-session.streamDone
	})
	return f
}

// print writes one stdout line of the child.
func (f *fakeClaudeChild) print(line string) {
	f.t.Helper()
	if _, err := io.WriteString(f.stdout, line+"\n"); err != nil {
		f.t.Fatalf("child stdout: %v", err)
	}
}

func (f *fakeClaudeChild) next() string {
	f.t.Helper()
	select {
	case line := <-f.received:
		return line
	case <-time.After(5 * time.Second):
		f.t.Fatal("the device wrote nothing to the child")
		return ""
	}
}

func (f *fakeClaudeChild) publishedMessages() []resultMsg {
	f.publishedMu.Lock()
	defer f.publishedMu.Unlock()
	return append([]resultMsg(nil), f.published...)
}

func requestIDOf(t *testing.T, line string) string {
	t.Helper()
	var frame struct {
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal([]byte(line), &frame); err != nil {
		t.Fatalf("not a JSON frame: %q", line)
	}
	return frame.RequestID
}

func successResponse(requestID, body string) string {
	if body == "" {
		return `{"type":"control_response","response":{"subtype":"success","request_id":"` + requestID + `"}}`
	}
	return `{"type":"control_response","response":{"subtype":"success","request_id":"` + requestID + `","response":` + body + `}}`
}

type setEffortOutcome struct {
	effort string
	err    error
}

func runSetEffort(m *ClaudeNativeManager, id, changeID, effort string) chan setEffortOutcome {
	done := make(chan setEffortOutcome, 1)
	go func() {
		applied, err := m.SetEffort(id, changeID, effort)
		done <- setEffortOutcome{applied, err}
	}()
	return done
}

func effortCode(err error) string {
	var e *effortChangeError
	if errors.As(err, &e) {
		return e.code
	}
	return ""
}

func TestClaudeSetEffort_WritesExactlyTheTwoFramesAndAnswersTheReadBack(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	child := newFakeClaudeChild(t, m, "s-effort")
	done := runSetEffort(m, "s-effort", "chg12345", "high")

	apply := child.next()
	get := child.next()
	if want := `{"type":"control_request","request_id":"aix-settings-chg12345-apply","request":{"subtype":"apply_flag_settings","settings":{"effortLevel":"high"}}}`; apply != want {
		t.Fatalf("apply frame = %s\nwant %s", apply, want)
	}
	if want := `{"type":"control_request","request_id":"aix-settings-chg12345-get","request":{"subtype":"get_settings"}}`; get != want {
		t.Fatalf("get frame = %s\nwant %s", get, want)
	}
	child.print(successResponse(requestIDOf(t, apply), ""))
	child.print(successResponse(requestIDOf(t, get), `{"effective":{},"applied":{"model":"claude-opus-5-5","effort":"high"}}`))

	got := <-done
	if got.err != nil || got.effort != "high" {
		t.Fatalf("SetEffort = %q, %v; want high, nil", got.effort, got.err)
	}
	// The device's own answers are never forwarded to the chat.
	time.Sleep(50 * time.Millisecond)
	for _, msg := range child.publishedMessages() {
		if strings.Contains(msg.Output, claudeSettingsRequestIDPrefix) {
			t.Fatalf("a settings response was forwarded: %s", msg.Output)
		}
	}
}

func TestClaudeSetEffort_ReadBackDrivesTheAnswer(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	child := newFakeClaudeChild(t, m, "s-mismatch")
	done := runSetEffort(m, "s-mismatch", "chg-mismatch", "max")
	apply, get := child.next(), child.next()
	child.print(successResponse(requestIDOf(t, apply), ""))
	child.print(successResponse(requestIDOf(t, get), `{"applied":{"effort":"xhigh"}}`))

	got := <-done
	if effortCode(got.err) != effortChangeErrMismatch {
		t.Fatalf("err = %v, want mismatch", got.err)
	}
	var e *effortChangeError
	errors.As(got.err, &e)
	if e.effort != "xhigh" {
		t.Fatalf("mismatch effort = %q, want the applied xhigh", e.effort)
	}
}

func TestClaudeSetEffort_ErrorResponseSurfaces(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	child := newFakeClaudeChild(t, m, "s-error")
	done := runSetEffort(m, "s-error", "chg-error1", "low")
	apply, get := child.next(), child.next()
	child.print(`{"type":"control_response","response":{"subtype":"error","request_id":"` + requestIDOf(t, apply) + `","error":"Unknown subtype"}}`)
	child.print(successResponse(requestIDOf(t, get), `{"applied":{"effort":"medium"}}`))

	got := <-done
	if effortCode(got.err) != effortChangeErrControl {
		t.Fatalf("err = %v, want control_error", got.err)
	}
	var e *effortChangeError
	errors.As(got.err, &e)
	if e.effort != "medium" {
		t.Fatalf("refused change reports effort %q, want the read-back medium", e.effort)
	}
}

func TestClaudeSetEffort_TimeoutReleasesStdinAndKeepsTheSession(t *testing.T) {
	prev := claudeSettingsAnswerTimeout
	claudeSettingsAnswerTimeout = 100 * time.Millisecond
	t.Cleanup(func() { claudeSettingsAnswerTimeout = prev })

	m := NewClaudeNativeManager(nil)
	child := newFakeClaudeChild(t, m, "s-timeout")
	done := runSetEffort(m, "s-timeout", "chg-timeout", "high")
	child.next()
	child.next()

	got := <-done
	if effortCode(got.err) != effortChangeErrTimeout {
		t.Fatalf("err = %v, want timeout", got.err)
	}
	if !child.session.stdinMu.TryLock() {
		t.Fatal("stdinMu is still held after the timeout")
	}
	child.session.stdinMu.Unlock()
	if child.session.Status() != "running" {
		t.Fatalf("status = %q, want the session left running", child.session.Status())
	}
	// A late answer is still the device's: consumed, never forwarded.
	child.print(successResponse("aix-settings-chg-timeout-get", `{"applied":{"effort":"high"}}`))
	child.print(`{"type":"result","subtype":"success","result":"ok"}`)
	deadline := time.Now().Add(5 * time.Second)
	for {
		msgs := child.publishedMessages()
		if len(msgs) > 0 {
			for _, msg := range msgs {
				if strings.Contains(msg.Output, claudeSettingsRequestIDPrefix) {
					t.Fatalf("a late settings response was forwarded: %s", msg.Output)
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the result frame after the late answer was never forwarded")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestClaudeSetEffort_RefusesBeforeWriting(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	child := newFakeClaudeChild(t, m, "s-refuse")
	cases := []struct {
		name, id, changeID, effort, code string
	}{
		{"level outside the set", "s-refuse", "chg12345", "ultra", effortChangeErrUnsupportedLevel},
		{"auto is not a level", "s-refuse", "chg12345", "auto", effortChangeErrUnsupportedLevel},
		{"injection", "s-refuse", "chg12345", `high","permissionMode":"bypassPermissions`, effortChangeErrUnsupportedLevel},
		{"bad change id", "s-refuse", "short", "high", effortChangeErrInvalidInput},
		{"unknown session", "nope", "chg12345", "high", effortChangeErrSessionNotFound},
	}
	for _, tc := range cases {
		if _, err := m.SetEffort(tc.id, tc.changeID, tc.effort); effortCode(err) != tc.code {
			t.Fatalf("%s: err = %v, want %s", tc.name, err, tc.code)
		}
	}
	select {
	case line := <-child.received:
		t.Fatalf("a refused change wrote to the child: %s", line)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestClaudeSetEffort_RefusesASessionLaunchedBelowTheCertifiedCLI(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	child := newFakeClaudeChildLaunched(t, m, "s-old", "2.1.300")
	if _, err := m.SetEffort("s-old", "chg12345", "high"); effortCode(err) != effortChangeErrControl {
		t.Fatalf("err = %v, want control_error", err)
	}
	select {
	case line := <-child.received:
		t.Fatalf("wrote to an uncertified CLI: %s", line)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestClaudeAppliedEffort_ReadsDefensively(t *testing.T) {
	cases := map[string]string{
		`{"applied":{"effort":"HIGH"}}`:     "high",
		`{"applied":{"effortLevel":"low"}}`: "low",
		`{"applied":{"effort":null}}`:       "",
		`{"applied":"high"}`:                "",
		`{}`:                                "",
		``:                                  "",
		`not json`:                          "",
	}
	for raw, want := range cases {
		if got := claudeAppliedEffort(json.RawMessage(raw)); got != want {
			t.Fatalf("claudeAppliedEffort(%s) = %q, want %q", raw, got, want)
		}
	}
}
