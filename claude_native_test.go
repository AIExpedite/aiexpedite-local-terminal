package main

// Tests for ClaudeNativeManager. The integration tests drive the manager
// against the test binary re-exec'd in TEST_MOCK_CLI_MODE=claude-native-echo
// (see runMockClaudeNative below + the dispatch in session_integration_test.go)
// so we don't need a real `claude` install.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// runMockClaudeNative mimics `claude --output-format stream-json
// --input-format stream-json`: it reads NDJSON user-message envelopes on stdin
// and, for each one, streams a couple of text_delta frames plus a final result
// frame that echoes the user's content. It writes a startup diagnostic to
// stderr (forwarded as claude_native_stderr) and exits when stdin closes.
func runMockClaudeNative() {
	fmt.Fprintln(os.Stderr, "mock-claude: stream-json session ready")
	reader := bufio.NewReader(os.Stdin)
	for {
		line, err := reader.ReadString('\n')
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			var env struct {
				Type    string `json:"type"`
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			}
			_ = json.Unmarshal([]byte(trimmed), &env)
			content := env.Message.Content
			fmt.Println(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"Echo: "}}}`)
			fmt.Printf(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":%s}}}`+"\n",
				jsonEscapeString(content))
			fmt.Printf(`{"type":"result","subtype":"success","result":%s}`+"\n",
				jsonEscapeString("Echo: "+content))
		}
		if err != nil {
			break // stdin closed
		}
	}
	os.Exit(0)
}

/* -------------------------------------------------------------------------- */
/* Unit tests (no child process)                                              */
/* -------------------------------------------------------------------------- */

func TestClaudeUserEnvelope_Shape(t *testing.T) {
	got := claudeUserEnvelope("sess-1", `hi "there"`)
	var probe struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(got), &probe); err != nil {
		t.Fatalf("envelope is not valid JSON: %v (%s)", err, got)
	}
	if probe.Type != "user" || probe.Message.Role != "user" {
		t.Errorf("unexpected envelope roles: %+v", probe)
	}
	if probe.Message.Content != `hi "there"` {
		t.Errorf("content not round-tripped: %q", probe.Message.Content)
	}
	if probe.SessionID != "sess-1" {
		t.Errorf("session_id mismatch: %q", probe.SessionID)
	}
}

func TestIsClaudeNativeCommand(t *testing.T) {
	for _, ok := range []string{"claude_native_start", "claude_native_send", "claude_native_end"} {
		if !isClaudeNativeCommand(ok) {
			t.Errorf("expected %q to be a claude native command", ok)
		}
	}
	for _, no := range []string{"session_start", "codex_appserver_start", "grok_acp_start", "execute", ""} {
		if isClaudeNativeCommand(no) {
			t.Errorf("expected %q NOT to be a claude native command", no)
		}
	}
}

func TestClaudeNativeManager_Send_NotFound(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	err := m.Send("missing", "hello")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected `not found` error; got %v", err)
	}
}

func TestClaudeNativeManager_Send_Empty(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	id := "empty-fixture"
	m.sessions[id] = &ClaudeNativeSession{ID: id, status: "running", done: make(chan struct{}), streamDone: make(chan struct{})}
	if err := m.Send(id, "   "); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("expected `empty` error; got %v", err)
	}
}

func TestClaudeNativeManager_Send_EndedSession(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	id := "ended-fixture"
	fixture := &ClaudeNativeSession{ID: id, status: "ended", done: make(chan struct{}), streamDone: make(chan struct{})}
	close(fixture.done)
	close(fixture.streamDone)
	m.sessions[id] = fixture
	if err := m.Send(id, "hello"); err == nil || !strings.Contains(err.Error(), "has ended") {
		t.Fatalf("expected `has ended` error; got %v", err)
	}
}

func TestClaudeNativeManager_StartRejectsDuplicateID(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	id := "dupe-fixture"
	m.sessions[id] = &ClaudeNativeSession{ID: id, status: "running", done: make(chan struct{}), streamDone: make(chan struct{})}
	err := m.Start(id, t.TempDir(), nil, "", "ws", "uid", func(resultMsg) {}, nil)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected `already exists` error; got %v", err)
	}
}

func TestClaudeNativeManager_StartRequiresIDAndPublish(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	cwd := t.TempDir()
	if err := m.Start("", cwd, nil, "", "ws", "uid", func(resultMsg) {}, nil); err == nil {
		t.Fatalf("expected error for empty sessionID")
	}
	if err := m.Start("x", cwd, nil, "", "ws", "uid", nil, nil); err == nil {
		t.Fatalf("expected error for nil publishFn")
	}
}

func TestClaudeNativeManager_StartRequiresValidCwd(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	publishFn := func(resultMsg) {}

	t.Run("empty_cwd_rejected", func(t *testing.T) {
		if err := m.Start("a", "", nil, "", "ws", "uid", publishFn, nil); err == nil || !strings.Contains(err.Error(), "cwd is required") {
			t.Fatalf("expected `cwd is required`; got %v", err)
		}
	})
	t.Run("relative_cwd_rejected", func(t *testing.T) {
		if err := m.Start("b", "./rel", nil, "", "ws", "uid", publishFn, nil); err == nil || !strings.Contains(err.Error(), "absolute path") {
			t.Fatalf("expected `absolute path`; got %v", err)
		}
	})
	t.Run("missing_dir_rejected", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "definitely-missing-xyz123")
		if err := m.Start("c", missing, nil, "", "ws", "uid", publishFn, nil); err == nil || !strings.Contains(err.Error(), "not accessible") {
			t.Fatalf("expected `not accessible`; got %v", err)
		}
	})
	if m.ActiveCount() != 0 {
		t.Errorf("no session should register after rejected Start; got %d", m.ActiveCount())
	}
}

func TestClaudeNativeManager_EndStaleSessions_RetainsWatcherOwnedSession(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	old := &ClaudeNativeSession{ID: "old", status: "running", StartedAt: time.Now().Add(-2 * time.Hour), processExited: make(chan struct{}), done: make(chan struct{}), streamDone: make(chan struct{})}
	fresh := &ClaudeNativeSession{ID: "fresh", status: "running", StartedAt: time.Now(), processExited: make(chan struct{}), done: make(chan struct{}), streamDone: make(chan struct{})}
	// Model an exited process whose watcher is still draining streams/artifacts.
	// Stale GC may request End, but only that watcher may eventually publish the
	// terminal frame and release the ID.
	close(old.processExited)
	close(fresh.processExited)
	m.sessions["old"] = old
	m.sessions["fresh"] = fresh

	m.endStaleSessions(1 * time.Hour)

	if got := m.sessions["old"]; got != old {
		t.Errorf("stale session must remain reserved for its watcher")
	}
	if _, ok := m.sessions["fresh"]; !ok {
		t.Errorf("fresh session should survive")
	}
}

/* -------------------------------------------------------------------------- */
/* Integration tests (mock child process)                                     */
/* -------------------------------------------------------------------------- */

func skipIfUnsupportedOS(t *testing.T) {
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("integration test only runs on win/linux/darwin")
	}
}

// newMockClaudeDir returns a throwaway directory to install the mock `claude`
// binary into. It deliberately does NOT use t.TempDir(): that cleanup FAILS the
// test when RemoveAll cannot delete the directory, and on Windows deleting a
// running image is illegal (unix happily unlinks one). The background
// credential probe spawns the resolved `claude` path (`auth status --json`), so
// a probe still in flight when the test's assertions finish holds the mock
// .exe open for a moment longer — which failed
// TestManagedClaudeSession_StderrAfterResultDoesNotReopenTheTurn on
// windows-latest with "Access is denied" on a test that had otherwise passed.
// Retry briefly, then leave the directory to the suite-wide sandbox teardown
// (TMPDIR/TEMP/TMP point inside it, see sandboxTestConfigDir) rather than
// failing a green test over a transient lock.
func newMockClaudeDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "aix-mock-claude-")
	if err != nil {
		t.Fatalf("create mock claude dir: %v", err)
	}
	t.Cleanup(func() {
		deadline := time.Now().Add(5 * time.Second)
		var rmErr error
		for {
			if rmErr = os.RemoveAll(dir); rmErr == nil {
				return
			}
			if time.Now().After(deadline) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Logf("mock claude dir %s still locked (%v); left for the sandbox teardown", dir, rmErr)
	})
	return dir
}

func installMockClaude(t *testing.T, mode string) string {
	t.Helper()
	tmpDir := newMockClaudeDir(t)
	mockName := "claude"
	if runtime.GOOS == "windows" {
		mockName += ".exe"
	}
	installMockCLI(t, tmpDir, mockName)
	t.Setenv("PATH", tmpDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(mockCLIEnvVar, mode)
	// resolveExecutable("claude") memoizes via cachedResolveClaudePath, so
	// reset the once/cache to this test's PATH and restore it afterwards —
	// otherwise a second integration test reuses the first test's (now-deleted)
	// tempdir path and fork/exec fails with ENOENT.
	resetCachedClaudePath()
	t.Cleanup(resetCachedClaudePath)
	return tmpDir
}

func TestClaudeNativeLifecycle_StartSendEnd(t *testing.T) {
	skipIfUnsupportedOS(t)
	tmpDir := installMockClaude(t, "claude-native-echo")

	m := NewClaudeNativeManager(nil)
	id := fmt.Sprintf("claude-test-%d", time.Now().UnixNano())

	var mu sync.Mutex
	var captured []resultMsg
	publishFn := func(res resultMsg) {
		mu.Lock()
		defer mu.Unlock()
		captured = append(captured, res)
	}

	// Start with an initial prompt delivered on stdin.
	if err := m.Start(id, tmpDir, nil, "hello world", "ws", "uid", publishFn, nil); err != nil {
		t.Fatalf("Start: %v", err)
	}

	messagesContain := func(want string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, msg := range captured {
			if msg.Type == "claude_native_message" && strings.Contains(msg.Output, want) {
				return true
			}
		}
		return false
	}
	waitFor := func(what string, pred func() bool) {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if pred() {
				return
			}
			time.Sleep(30 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}

	// The first turn's stream-json frames (verbatim) must reach the publish
	// stream, including the echoed prompt content.
	waitFor("first turn echo", func() bool { return messagesContain("hello world") })

	// stderr forwarding.
	waitFor("stderr forwarded", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, msg := range captured {
			if msg.Type == "claude_native_stderr" && strings.Contains(msg.Output, "mock-claude") {
				return true
			}
		}
		return false
	})

	// Second turn via Send.
	if err := m.Send(id, "second turn please"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitFor("second turn echo", func() bool { return messagesContain("second turn please") })

	// End → claude_native_ended must be the terminal frame and the session
	// must be reclaimed.
	if err := m.End(id); err != nil {
		t.Fatalf("End: %v", err)
	}
	waitFor("ended frame", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(captured) > 0 && captured[len(captured)-1].Type == "claude_native_ended"
	})

	mu.Lock()
	last := captured[len(captured)-1]
	mu.Unlock()
	if last.Type != "claude_native_ended" || last.SessionID != id {
		t.Errorf("expected final claude_native_ended for %q; got type=%q session=%q", id, last.Type, last.SessionID)
	}
	if m.ActiveCount() != 0 {
		t.Errorf("expected 0 active sessions after End; got %d", m.ActiveCount())
	}
}

// How many partial-message deltas the claude-native-delta-burst mock prints
// ahead of its assistant recap and result.
const mockClaudeDeltaBurstCount = 40

// The end of a Claude turn arrives as a burst: its deltas, its assistant recap
// and its result within a few milliseconds. Each publish waits for its Pub/Sub
// ack, so a FIFO publisher held the result behind every delta (1-2.3 s on dev,
// 2026-11-13). The recap and the result go out first; every delta is still
// published, in its own order, before the session's ended frame.
func TestClaudeNativeLifecycle_ResultOvertakesQueuedDeltas(t *testing.T) {
	skipIfUnsupportedOS(t)
	tmpDir := installMockClaude(t, "claude-native-delta-burst")

	m := NewClaudeNativeManager(nil)
	id := fmt.Sprintf("claude-burst-%d", time.Now().UnixNano())

	var mu sync.Mutex
	var captured []resultMsg
	release := make(chan struct{})
	var holdOnce sync.Once
	publishFn := func(res resultMsg) {
		// Hold the first Claude frame's publish, as a slow Pub/Sub ack does,
		// while the rest of the burst queues behind it.
		if res.Type == "claude_native_message" {
			holdOnce.Do(func() { <-release })
		}
		mu.Lock()
		defer mu.Unlock()
		captured = append(captured, res)
	}
	if err := m.Start(id, tmpDir, nil, "", "ws", "uid", publishFn, nil); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// The mock prints the whole burst in one write; the scanner queues it in
	// microseconds.
	time.Sleep(750 * time.Millisecond)
	close(release)

	order := func() (deltas []int, recap, result int) {
		mu.Lock()
		defer mu.Unlock()
		recap, result = -1, -1
		for i, msg := range captured {
			if msg.Type != "claude_native_message" {
				continue
			}
			switch {
			case isClaudeStreamDeltaLine(msg.Output):
				deltas = append(deltas, i)
			case strings.Contains(msg.Output, `"type":"assistant"`):
				recap = i
			case strings.Contains(msg.Output, `"type":"result"`):
				result = i
			}
		}
		return deltas, recap, result
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		deltas, _, result := order()
		if len(deltas) == mockClaudeDeltaBurstCount && result >= 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %d deltas, result at %d", len(deltas), result)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := m.End(id); err != nil {
		t.Fatalf("End: %v", err)
	}
	for {
		mu.Lock()
		ended := len(captured) > 0 && captured[len(captured)-1].Type == "claude_native_ended"
		mu.Unlock()
		if ended {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for claude_native_ended")
		}
		time.Sleep(20 * time.Millisecond)
	}

	deltas, recap, result := order()
	if recap < 0 || result < 0 || recap > result {
		t.Fatalf("recap at %d, result at %d: want the recap, then the result", recap, result)
	}
	// At most the one delta already in flight when the burst queued (the held
	// publish) goes before the result; every queued delta waits.
	before := 0
	for _, i := range deltas {
		if i < result {
			before++
		}
	}
	if before > 1 {
		t.Fatalf("%d deltas published before the result (recap at %d, result at %d): the recap and result must skip the queued deltas", before, recap, result)
	}
	mu.Lock()
	defer mu.Unlock()
	prevSeq := 0
	for _, i := range deltas {
		if captured[i].Seq <= prevSeq {
			t.Fatalf("delta seq %d published after seq %d: deltas must keep their order", captured[i].Seq, prevSeq)
		}
		prevSeq = captured[i].Seq
	}
	if captured[result].Seq <= captured[deltas[len(deltas)-1]].Seq {
		t.Fatalf("result seq %d is not after the deltas' (%d): only the publish order may change, never the seq", captured[result].Seq, captured[deltas[len(deltas)-1]].Seq)
	}
}

func TestIsClaudeStreamDeltaLine(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}},"session_id":"s","parent_tool_use_id":null,"uuid":"u"}`, true},
		{`{"type":"stream_event","event":{"type":"message_stop"},"session_id":"s"}`, true},
		// Every frame a reader acts on stays in order.
		{`{"duration_api_ms":20893,"type":"result","subtype":"success","is_error":false,"result":"done"}`, false},
		{`{"type":"result","subtype":"success","result":"done"}`, false},
		{`{"type":"assistant","message":{"content":[{"type":"text","text":"done"}]}}`, false},
		{`{"type":"control_request","request_id":"r1","request":{"subtype":"can_use_tool"}}`, false},
		{`{"type":"system","subtype":"init","session_id":"s"}`, false},
		{`{"type":"user","message":{"content":[{"type":"tool_result"}]}}`, false},
		// A shape it does not recognise stays in order: slower, never wrong.
		{`{"event":{"type":"content_block_delta"},"type":"stream_event"}`, false},
		{`{ "type": "stream_event" }`, false},
		{`mock-claude: not json`, false},
		{``, false},
	}
	for _, c := range cases {
		if got := isClaudeStreamDeltaLine(c.line); got != c.want {
			t.Errorf("isClaudeStreamDeltaLine(%q) = %v, want %v", c.line, got, c.want)
		}
	}
}

func TestClaudeNativeLifecycle_OversizeFrameTerminatesSession(t *testing.T) {
	skipIfUnsupportedOS(t)
	tmpDir := installMockClaude(t, "claude-native-oversize")

	m := NewClaudeNativeManager(nil)
	id := fmt.Sprintf("claude-oversize-%d", time.Now().UnixNano())

	var mu sync.Mutex
	var captured []resultMsg
	publishFn := func(res resultMsg) {
		mu.Lock()
		defer mu.Unlock()
		captured = append(captured, res)
	}

	if err := m.Start(id, tmpDir, nil, "go", "ws", "uid", publishFn, nil); err != nil {
		t.Fatalf("Start: %v", err)
	}

	deadline := time.Now().Add(15 * time.Second)
	sawFatal := false
	for time.Now().Before(deadline) && !sawFatal {
		mu.Lock()
		for _, msg := range captured {
			if msg.Type == "claude_native_error" && strings.Contains(msg.Output, "publishable limit") {
				sawFatal = true
				break
			}
		}
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
	}
	if !sawFatal {
		t.Fatalf("expected a fatal claude_native_error for the oversize frame")
	}
	_ = m.End(id)
}

// A hard-quota rejection surfaced by captureClaudeRateLimitLine must be
// republished as a dedicated `claude_native_ratelimit` frame whose Output
// carries formatClaudeLimitLine. The legacy Claude session path emits this so
// agent-orchestrator-service's detectRateLimit can defer + auto-resume at the
// reset instant; without it native sessions that hit Claude limits finish/fail
// instead of being rescheduled.
func TestClaudeNativeLifecycle_SurfacesRejectedRateLimit(t *testing.T) {
	skipIfUnsupportedOS(t)
	// Isolate the rate-limit cache so the mock's rejected event doesn't pollute
	// this user's real snapshot.
	t.Setenv("AIEXPEDITE_CLAUDE_RL_CACHE", filepath.Join(t.TempDir(), "rl.json"))
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	tmpDir := installMockClaude(t, "claude-native-ratelimit")

	m := NewClaudeNativeManager(nil)
	id := fmt.Sprintf("claude-ratelimit-%d", time.Now().UnixNano())

	var mu sync.Mutex
	var captured []resultMsg
	publishFn := func(res resultMsg) {
		mu.Lock()
		defer mu.Unlock()
		captured = append(captured, res)
	}

	if err := m.Start(id, tmpDir, nil, "trigger", "ws", "uid", publishFn, nil); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = m.End(id) })

	deadline := time.Now().Add(15 * time.Second)
	sawLimit := false
	for time.Now().Before(deadline) && !sawLimit {
		mu.Lock()
		for _, msg := range captured {
			if msg.Type == "claude_native_ratelimit" &&
				strings.Contains(msg.Output, "usage limit") &&
				strings.Contains(msg.Output, "resets at") {
				sawLimit = true
				break
			}
		}
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
	}
	if !sawLimit {
		t.Fatalf("expected a claude_native_ratelimit frame carrying formatClaudeLimitLine text")
	}
}

func TestClaudeNativeLifecycle_StartFailsWhenBinaryMissing(t *testing.T) {
	skipIfUnsupportedOS(t)
	// Point PATH at an empty dir so resolveExecutable("claude") can't find it.
	tmpDir := t.TempDir()
	isolateTestUserHome(t, tmpDir)
	t.Setenv("PATH", tmpDir)
	resetCachedClaudePath()
	t.Cleanup(resetCachedClaudePath)

	m := NewClaudeNativeManager(nil)
	err := m.Start("nobin", t.TempDir(), nil, "hi", "ws", "uid", func(resultMsg) {}, nil)
	if err == nil {
		t.Fatalf("expected Start to fail when `claude` is not on PATH")
	}
}

// seedStaleClaudeObservation writes one real-but-old five-hour reading into the
// probe-isolated cache and returns its observation time. This is the "card is
// frozen" starting state the feature exists to unstick.
func seedStaleClaudeObservation(t *testing.T, cache string) time.Time {
	t.Helper()
	seeded := time.Now().Add(-4 * time.Hour)
	mergeClaudeRateLimitCache(cache, map[string]claudeRateLimitBucket{
		claudeWindowFiveHour: {
			UsedPercentage: 21, ResetsAtMs: time.Now().Add(3 * time.Hour).UnixMilli(),
			ObservedAtMs: seeded.UnixMilli(), Status: "allowed", usageKnown: true,
		},
	}, seeded, "")
	return seeded
}

// startNativeClaudeRun starts a direct (chat-native) run against the mock
// `claude` binary in `mode` and gives it the drain barrier managed runs already
// have (startManagedClaudeSession). Call it AFTER armClaudeUsageProbe, so its
// cleanup runs first (LIFO):
//
//  1. End the run, unless it already ended.
//  2. Wait for the session to leave the manager. ClaudeNativeManager.End
//     returns once the process has exited, but the watcher may still run the
//     abnormal-exit post-run trigger and the artifact collection; removal is
//     its LAST act.
//  3. Require a reset that drains. The trigger counts `settling` on the caller
//     before it spawns, so a drained reset proves the trigger's goroutine
//     finished — removal alone does not.
//
// Without it a direct run's exit path could record a debt, or hold the gate,
// inside the NEXT test and refuse that test's post-run probe for spacing.
func startNativeClaudeRun(t *testing.T, mode string) (*ClaudeNativeManager, string, string) {
	t.Helper()
	return startNativeClaudeRunWith(t, mode, "hello", func(resultMsg) {})
}

// startNativeClaudeRunWith is startNativeClaudeRun for a caller that needs its
// own prompt or publish callback.
func startNativeClaudeRunWith(t *testing.T, mode, prompt string, publish PublishFunc) (*ClaudeNativeManager, string, string) {
	t.Helper()
	tmpDir := installMockClaude(t, mode)
	m := NewClaudeNativeManager(nil)
	id := fmt.Sprintf("claude-native-%d", time.Now().UnixNano())
	if err := m.Start(id, tmpDir, nil, prompt, "ws", "uid", publish, nil); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		if m.Get(id) != nil {
			_ = m.End(id)
		}
		deadline := time.Now().Add(sessionStreamDrainTimeout + sessionArtifactCollectTimeout + 30*time.Second)
		for m.Get(id) != nil {
			if time.Now().After(deadline) {
				t.Errorf("direct session %s never drained — its exit path can still record a post-run debt inside a later test", id)
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		requireClaudeResetDrained(t)
	})
	return m, id, tmpDir
}

// waitForClaudeObservationAfter polls the cache until the five-hour window
// carries a PROBE reading observed after `after`. The probe is deliberately
// asynchronous (it must never delay frame ordering or waitForExit), so polling
// is the only honest way to assert it ran.
//
// Both conditions matter. A heartbeat that names a reset the cache has not seen
// before also writes a bucket with a current ObservedAtMs — but with
// usageObserved=false, so it reports as "unobservable, resets <date>" and moves
// no percentage. Only a real reading unsticks the card, which is exactly the
// distinction the reported bug turned on.
func waitForClaudeObservationAfter(t *testing.T, cache string, after time.Time) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if snap, ok := loadClaudeRateLimitSnapshot(cache); ok {
			b := snap.Buckets[claudeWindowFiveHour]
			if b.Source == claudeRateLimitSourceProbe && b.hasObservedUsage() && b.ObservedAtMs > after.UnixMilli() {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	snap, _ := loadClaudeRateLimitSnapshot(cache)
	t.Fatalf("no probe reading landed after %s; cache=%+v", after.UTC().Format(time.RFC3339Nano), snap.Buckets)
}

// Direct (chat-native) run: a heartbeat-only session that ends with a terminal
// `result` frame must leave the cache with a NEWER observation than it started
// with. Without the probe this is exactly the reported bug — the run succeeds,
// the smokes pass, and latestObservedAt never moves.
func TestClaudeNativeLifecycle_TerminalResultAdvancesUtilization(t *testing.T) {
	skipIfUnsupportedOS(t)
	cache, calls := armClaudeUsageProbe(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"five_hour":{"utilization":37,"resets_at":%d,"status":"allowed"}}`,
			time.Now().Add(3*time.Hour).Unix())
	})
	seeded := seedStaleClaudeObservation(t, cache)
	startNativeClaudeRun(t, "claude-heartbeat-result")

	waitForClaudeObservationAfter(t, cache, seeded)
	if got := atomic.LoadInt64(calls); got != 1 {
		t.Errorf("probe request count=%d, want exactly 1 for a single run", got)
	}

	metric := claudeCodeMetricsFromCache(time.Now(), "")[0]
	if metric.Consumed == nil || *metric.Consumed < 36.9 || *metric.Consumed > 37.1 {
		t.Errorf("five-hour Consumed=%v, want ~37 from the probe reading", metric.Consumed)
	}
}

// A direct run that never reaches a terminal `result` frame — killed, timed out,
// a stream failure, or an exit mid-turn — still consumed quota, so the exit path
// must make its own attempt. Mirrors
// TestManagedClaudeSession_KilledRunStillProbesOnSessionEnd: both execution
// paths have to cover the abnormal exit, not just the managed one.
func TestClaudeNativeLifecycle_KilledRunStillProbesOnExit(t *testing.T) {
	skipIfUnsupportedOS(t)
	cache, _ := armClaudeUsageProbe(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"five_hour":{"utilization":72,"resets_at":%d,"status":"allowed"}}`,
			time.Now().Add(3*time.Hour).Unix())
	})
	seeded := seedStaleClaudeObservation(t, cache)
	m, id, _ := startNativeClaudeRun(t, "claude-heartbeat-hang")
	// Let the usage-less heartbeat land, then kill the run mid-turn.
	time.Sleep(200 * time.Millisecond)
	if err := m.End(id); err != nil {
		t.Fatalf("End: %v", err)
	}

	waitForClaudeObservationAfter(t, cache, seeded)
}

// Direct run that ends on its terminal `result` frame: exactly one request, and
// no post-run debt left behind. See waitForNoOutstandingClaudeUsageDebt for what
// an unconditional exit trigger costs — single-flight collapses overlapping
// requests, never the debt, so a second OAuth call gets scheduled a minute later
// for a run nothing else happened on.
func TestClaudeNativeLifecycle_SettledTurnLeavesNoTrailingDebt(t *testing.T) {
	skipIfUnsupportedOS(t)
	cache, calls := armClaudeUsageProbe(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"five_hour":{"utilization":37,"resets_at":%d,"status":"allowed"}}`,
			time.Now().Add(3*time.Hour).Unix())
	})
	seeded := seedStaleClaudeObservation(t, cache)
	// A production-shaped interval, so a debt left outstanding stays outstanding
	// rather than being paid instantly by a zero-interval retry.
	t.Setenv(claudeUsageProbeMinIntervalEnv, "60000")
	startNativeClaudeRun(t, "claude-heartbeat-result-linger")

	waitForClaudeObservationAfter(t, cache, seeded)
	waitForNoOutstandingClaudeUsageDebt(t, 5*time.Second, 1500*time.Millisecond)
	if got := atomic.LoadInt64(calls); got != 1 {
		t.Errorf("probe request count=%d, want exactly 1 for a single settled turn", got)
	}
}

// The rate-limit rejection path must be untouched by the probe wiring: a
// rejected run still publishes the `claude_native_ratelimit` frame that
// agent-orchestrator-service's detectRateLimit defers and auto-resumes on.
func TestClaudeNativeLifecycle_RejectionFrameSurvivesProbeWiring(t *testing.T) {
	skipIfUnsupportedOS(t)
	_, _ = armClaudeUsageProbe(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"five_hour":{"utilization":1.0,"resets_at":%d,"status":"rejected"}}`,
			time.Now().Add(45*time.Minute).Unix())
	})
	var mu sync.Mutex
	var captured []resultMsg
	startNativeClaudeRunWith(t, "claude-native-ratelimit", "trigger", func(res resultMsg) {
		mu.Lock()
		defer mu.Unlock()
		captured = append(captured, res)
	})

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		for _, msg := range captured {
			if msg.Type == "claude_native_ratelimit" &&
				strings.Contains(msg.Output, "usage limit") &&
				strings.Contains(msg.Output, "resets at") {
				mu.Unlock()
				return
			}
		}
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatal("expected the claude_native_ratelimit frame to still publish unchanged")
}

// A follow-up turn on a live session must reopen the utilization debt. The
// stdout scanner is the only other writer of turnSettled and it clears the flag
// per line — so a session that emitted `result`, accepted a follow-up, and was
// then killed before producing its next frame still looked "settled" to
// waitForExit, which skipped the abnormal-exit probe and dropped that turn's
// quota from the card.
func TestClaudeNativeWriteUserTurnClearsSettledTurn(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	session := &ClaudeNativeSession{
		ID:            "followup-turn",
		status:        "running",
		Stdin:         nopWriteCloser{},
		processExited: make(chan struct{}),
		done:          make(chan struct{}),
		streamDone:    make(chan struct{}),
	}
	// The prior turn ended on its `result` frame, exactly as readStream leaves it.
	session.turnSettled.Store(true)

	if err := m.writeUserTurn(session, "one more thing"); err != nil {
		t.Fatalf("writeUserTurn: %v", err)
	}
	if session.turnSettled.Load() {
		t.Fatal("turnSettled must be cleared when a follow-up turn is accepted, " +
			"otherwise an abnormal exit before the next frame skips the utilization probe")
	}
}

// The device's own settings answers (request ids prefixed `aix-settings-`)
// are consumed and never published; every other control_response (an
// approval's) is forwarded exactly as before.
func TestClaudeNativeReadStream_ConsumesOnlyDeviceSettingsResponses(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	child := newFakeClaudeChild(t, m, "s-stream")
	device := `{"type":"control_response","response":{"subtype":"success","request_id":"aix-settings-chg12345-get","response":{"applied":{"effort":"high"}}}}`
	approval := `{"type":"control_response","response":{"subtype":"success","request_id":"req-approval-1","response":{"behavior":"allow"}}}`
	// An assistant line that merely mentions the prefix is not a control_response.
	mention := `{"type":"assistant","message":{"content":[{"type":"text","text":"aix-settings-x"}]}}`
	child.print(device)
	child.print(approval)
	child.print(mention)
	deadline := time.Now().Add(5 * time.Second)
	for len(child.publishedMessages()) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("published %d frames, want 2", len(child.publishedMessages()))
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	msgs := child.publishedMessages()
	if len(msgs) != 2 || msgs[0].Output != approval || msgs[1].Output != mention {
		var outs []string
		for _, msg := range msgs {
			outs = append(outs, msg.Output)
		}
		t.Fatalf("published %q, want the approval and the assistant line verbatim", outs)
	}
	for _, msg := range msgs {
		if msg.Type != "claude_native_message" {
			t.Fatalf("type %q, want claude_native_message", msg.Type)
		}
	}
}

// The feature-folder fence (worktree_busy.go): the Claude session registers its
// directory before the CLI starts and releases it when it ends, or when the CLI
// then fails to start; a start inside a folder Computer Maintenance is
// removing is refused with nothing started.
func TestClaudeNativeSessionHoldsItsWorkDirInTheFence(t *testing.T) {
	skipIfUnsupportedOS(t)
	tmpDir := installMockClaude(t, "claude-native-echo")
	before := liveWorkDirKeys()

	m := NewClaudeNativeManager(nil)
	id := fmt.Sprintf("claude-fence-%d", time.Now().UnixNano())
	if err := m.Start(id, tmpDir, nil, "", "ws", "uid", func(resultMsg) {}, nil); err != nil {
		t.Fatalf("Start: %v", err)
	}
	assertLiveWorkDir(t, id, tmpDir)
	if err := m.End(id); err != nil {
		t.Fatalf("End: %v", err)
	}
	waitLiveWorkDirReleased(t, id)
	assertNoNewLiveWorkDirs(t, before)

	fenced := t.TempDir()
	fenceDirForTest(t, fenced)
	refused := id + "-fenced"
	assertFenceRefusal(t, m.Start(refused, fenced, nil, "", "ws", "uid", func(resultMsg) {}, nil))
	if m.Get(refused) != nil {
		t.Fatal("a refused start left a session")
	}
	assertNoNewLiveWorkDirs(t, before)

	// Admitted, registered, and then the CLI cannot run. The resolved path is
	// memoized, so it is read again from the PATH that now finds this one.
	installUnlaunchableCLI(t, "claude")
	resetCachedClaudePath()
	unlaunchable := id + "-unlaunchable"
	assertLaunchFailed(t, m.Start(unlaunchable, tmpDir, nil, "", "ws", "uid", func(resultMsg) {}, nil))
	if m.Get(unlaunchable) != nil {
		t.Fatal("a start whose CLI never ran left a session")
	}
	assertNoNewLiveWorkDirs(t, before)
}

// Which frames keep a session out of the idle cleanup: a person's turn and
// answer, and what Claude prints — except the keep-alives an idle session
// prints too.
func TestClaudeNativeSession_WhatCountsAsActivity(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	child := newFakeClaudeChild(t, m, "s-activity")
	for i, tc := range []struct {
		name string
		do   func() error
		want bool
	}{
		{"keep_alive frame", func() error { child.print(`{"type":"keep_alive"}`); return nil }, false},
		{"result frame", func() error { child.print(`{"type":"result","subtype":"success"}`); return nil }, true},
		{"user turn", func() error { return m.Send("s-activity", "hello") }, true},
		{"control answer", func() error {
			return m.SendControl("s-activity", `{"type":"control_response","response":{"subtype":"success","request_id":"r1","response":{"behavior":"allow"}}}`)
		}, true},
	} {
		child.session.setIdle(7 * time.Hour)
		if err := tc.do(); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if i < 2 {
			// A frame is published after its activity was noted.
			deadline := time.Now().Add(5 * time.Second)
			for len(child.publishedMessages()) <= i {
				if time.Now().After(deadline) {
					t.Fatalf("%s was not published", tc.name)
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
		if got := child.session.idleFor(time.Time{}) < time.Hour; got != tc.want {
			t.Errorf("%s: counted as activity = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// startMockClaudeForStop starts a session on the test binary in mode and waits
// for its first frame.
func startMockClaudeForStop(t *testing.T, mode string) (*ClaudeNativeManager, string, *frameLog) {
	t.Helper()
	skipIfUnsupportedOS(t)
	ownTestChildren(t)
	tmpDir := installMockClaude(t, mode)
	m := NewClaudeNativeManager(nil)
	id := fmt.Sprintf("claude-stop-%d", time.Now().UnixNano())
	log := &frameLog{}
	if err := m.Start(id, tmpDir, nil, "", "ws", "uid", log.publish, nil); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitForFrame(t, log, "claude_native_message", "mock/ready")
	return m, id, log
}

func TestClaudeNativeEnd_ForceKilledSessionSaysTheAppStoppedIt(t *testing.T) {
	prev := claudeNativeGracefulShutdownWait
	claudeNativeGracefulShutdownWait = 200 * time.Millisecond
	t.Cleanup(func() { claudeNativeGracefulShutdownWait = prev })
	m, id, log := startMockClaudeForStop(t, mockIgnoresStopMode)

	if err := m.End(id); err != nil {
		t.Fatalf("End: %v", err)
	}

	ended := waitForFrame(t, log, "claude_native_ended", "")
	if !ended.StoppedByAgent || ended.ExitCode == 0 {
		t.Errorf("stoppedByAgent = %v, exit code = %d; want true and the kill's non-zero code", ended.StoppedByAgent, ended.ExitCode)
	}
	if wire, err := json.Marshal(ended); err != nil || !strings.Contains(string(wire), `"stoppedByAgent":true`) {
		t.Errorf("wire frame %s (%v) does not carry stoppedByAgent", wire, err)
	}
}

func TestClaudeNativeEnded_CrashCarriesNoStopFlag(t *testing.T) {
	_, _, log := startMockClaudeForStop(t, mockExitsOneMode)

	ended := waitForFrame(t, log, "claude_native_ended", "")
	if ended.StoppedByAgent || ended.ExitCode != 1 {
		t.Errorf("stoppedByAgent = %v, exit code = %d; want false and 1", ended.StoppedByAgent, ended.ExitCode)
	}
	if wire, err := json.Marshal(ended); err != nil || strings.Contains(string(wire), "stoppedByAgent") {
		t.Errorf("wire frame %s (%v) must omit stoppedByAgent", wire, err)
	}
}

func TestClaudeNativeEnded_StalledWriterKillCarriesNoStopFlag(t *testing.T) {
	prev := claudeNativeStdinWriteBudget
	claudeNativeStdinWriteBudget = 100 * time.Millisecond
	t.Cleanup(func() { claudeNativeStdinWriteBudget = prev })
	m, id, log := startMockClaudeForStop(t, mockIgnoresStopMode)

	// Larger than any pipe buffer, to a child that never reads.
	if err := m.Send(id, strings.Repeat("x", 4<<20)); err == nil || !strings.Contains(err.Error(), "timeout writing") {
		t.Fatalf("Send = %v, want a stalled write", err)
	}

	if ended := waitForFrame(t, log, "claude_native_ended", ""); ended.StoppedByAgent {
		t.Error("a kill after a stalled write was reported as a deliberate stop")
	}
}
