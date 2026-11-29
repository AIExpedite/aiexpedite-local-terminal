//go:build claudelive

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// Certification run for the in-place effort change with a real Claude Code
// CLI: the evidence for sessionEffortChangeMinClaudeVersion (shared-constants
// SESSION_EFFORT_CHANGE_MIN_CLI_VERSION). Raise the minimum only after this
// passes on the CLI version in question. Run by hand on a machine with a
// signed-in `claude`:
//
//	CLAUDE_LIVE_CERT=1 go test -tags claudelive -run TestClaudeLiveSessionEffortCertification .
//
// It is never part of `go test ./...`. It spends a few small turns.
//
// It checks, on ONE running session: the change is applied and read back
// (apply_flag_settings, then get_settings' applied.effort), the CLI's own
// session id is unchanged, no settings answer reaches the chat stream, and the
// next turn still sees the earlier context.
func TestClaudeLiveSessionEffortCertification(t *testing.T) {
	if os.Getenv("CLAUDE_LIVE_CERT") != "1" {
		t.Skip("set CLAUDE_LIVE_CERT=1 to run the live certification")
	}
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skip("no claude CLI on PATH")
	}
	t.Logf("installed claude %q (certifying against minimum %s)",
		liveFollowUpInstalledVersion(claudeCodeCliAgentID), sessionEffortChangeMinClaudeVersion)

	var mu sync.Mutex
	var frames []resultMsg
	publish := func(res resultMsg) {
		mu.Lock()
		frames = append(frames, res)
		mu.Unlock()
	}
	messages := func() []string {
		mu.Lock()
		defer mu.Unlock()
		var out []string
		for _, f := range frames {
			if f.Type == "claude_native_message" {
				out = append(out, f.Output)
			}
		}
		return out
	}
	results := func() []string {
		var out []string
		for _, line := range messages() {
			if strings.Contains(line, `"type":"result"`) {
				out = append(out, line)
			}
		}
		return out
	}
	waitResults := func(n int) {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Minute); len(results()) < n; {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for turn %d's result", n)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	sessionIDs := func() map[string]bool {
		ids := map[string]bool{}
		for _, line := range messages() {
			var frame struct {
				SessionID string `json:"session_id"`
			}
			if json.Unmarshal([]byte(line), &frame) == nil && frame.SessionID != "" {
				ids[frame.SessionID] = true
			}
		}
		return ids
	}

	m := NewClaudeNativeManager(nil)
	id := fmt.Sprintf("effort-cert-%d", time.Now().UnixNano())
	if err := m.Start(id, t.TempDir(), nil, "", "ws", "uid", publish, nil); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = m.End(id) })
	session := m.Get(id)

	if err := m.Send(id, "Remember the code word PELICAN-7. Reply with just OK."); err != nil {
		t.Fatalf("first turn: %v", err)
	}
	waitResults(1)
	before := sessionIDs()

	for i, level := range []string{"low", "high"} {
		applied, err := m.SetEffort(id, fmt.Sprintf("cert%08d", i), level)
		if err != nil || applied != level {
			t.Fatalf("SetEffort(%s) = %q, %v", level, applied, err)
		}
	}
	if m.Get(id) != session || session.Status() != "running" {
		t.Fatal("the effort change replaced or ended the session")
	}

	if err := m.Send(id, "What was the code word? Reply with just the word."); err != nil {
		t.Fatalf("second turn: %v", err)
	}
	waitResults(2)
	if last := results()[1]; !strings.Contains(last, "PELICAN-7") {
		t.Fatalf("the next turn lost the earlier context: %s", last)
	}
	after := sessionIDs()
	if len(before) != 1 || len(after) != 1 {
		t.Fatalf("session ids before %v, after %v: want one, unchanged", before, after)
	}
	for sid := range before {
		if !after[sid] {
			t.Fatalf("the CLI's session id changed: before %v, after %v", before, after)
		}
	}
	for _, line := range messages() {
		if strings.Contains(line, claudeSettingsRequestIDPrefix) && strings.Contains(line, `"control_response"`) {
			t.Fatalf("a settings answer reached the chat stream: %s", line)
		}
	}
	t.Log("in-place effort change certified on this CLI version; record it in sessionEffortChangeMinClaudeVersion")
}
