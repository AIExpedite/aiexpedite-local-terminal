package main

import "testing"

// A settings command refused before its handler ran answers as its own
// settings result with its change id and `rejected`, never as the kind's
// error frame (which the backend reads as the session failing).
func TestRejectedSettingsCommandAnswersAsItsOwnResult(t *testing.T) {
	cmd := commandMsg{
		ID:        "cmd-1",
		Type:      claudeNativeSettingsCommandType,
		SessionID: "sess-1",
		Input:     `{"changeId":"chg12345","effort":"high"}`,
	}
	res := makeRejectionResult(cmd, "agent-1", "stale", "stale", "stale command")
	if res.Type != "claude_native_settings_result" {
		t.Fatalf("Type = %q, want claude_native_settings_result", res.Type)
	}
	if res.EffortChange == nil || res.EffortChange.ChangeID != "chg12345" || res.EffortChange.Error != effortChangeErrRejected {
		t.Fatalf("EffortChange = %+v, want changeId chg12345 and error rejected", res.EffortChange)
	}

	cmd.Type = openCodeNativeSettingsCommandType
	cmd.Input = `not json`
	res = makeRejectionResult(cmd, "agent-1", "denied", "denied", "denied")
	if res.Type != "opencode_native_settings_result" {
		t.Fatalf("Type = %q, want opencode_native_settings_result", res.Type)
	}
	if res.EffortChange == nil || res.EffortChange.ChangeID != "" || res.EffortChange.Error != effortChangeErrRejected {
		t.Fatalf("EffortChange = %+v, want no change id and error rejected", res.EffortChange)
	}

	// Every other command keeps its kind's error frame and carries no effortChange.
	cmd.Type = "claude_native_send"
	res = makeRejectionResult(cmd, "agent-1", "stale", "stale", "stale")
	if res.Type != "claude_native_error" || res.EffortChange != nil {
		t.Fatalf("send rejection = %q %+v, want claude_native_error and no effortChange", res.Type, res.EffortChange)
	}
}
