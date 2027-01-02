package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

// What terminal-service publishes is accepted here, and no byte of it can be
// changed. Its tests check the same file (testdata, identical in both repositories).
func TestCommandFrameSignature_SharedVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/command_frame_signature_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Vectors []struct{ Name, AgentID, Secret, Data, CommandFrameSignature string } `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Vectors) == 0 {
		t.Fatal("no vectors")
	}
	for _, v := range file.Vectors {
		attributes := map[string]string{"agentId": v.AgentID, commandFrameSignatureAttribute: v.CommandFrameSignature}
		authenticate := func(data string) commandAuth {
			var cmd commandMsg
			if err := json.Unmarshal([]byte(data), &cmd); err != nil {
				t.Fatalf("%s: %v", v.Name, err)
			}
			return authenticateCommand(cmd, []byte(data), attributes, commandCredentials{agentID: v.AgentID, secret: v.Secret}, true)
		}
		if got := authenticate(v.Data); got != commandAuthenticated {
			t.Errorf("%s = %q, want it accepted", v.Name, got.rejection())
		}
		// Not in the command signature, so only this one notices.
		edited := strings.Replace(v.Data, `"workspaceID":"`, `"workspaceID":"x`, 1)
		if got := authenticate(edited); edited == v.Data || got != commandAuthBadFrameSignature {
			t.Errorf("%s with another workspace = %q, want the frame signature refused", v.Name, got.rejection())
		}
	}
}

// The reply to this computer's own token request decides whether a frame must be
// signed whole. A frame that is not makes it ask again, so that a terminal-service
// that was rolled back does not lock it out.
func TestCommandFramePolicy_IsWhatTheTokenReplySays(t *testing.T) {
	f := newReceiveFixture(t)
	var signs atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reply := map[string]any{"id_token": "token", "expires_in": 3600}
		if signs.Load() {
			reply["commandFrameSignature"] = 2
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(srv.Close)
	saved := lastTokenSource.Load()
	t.Cleanup(func() { lastTokenSource.Store(saved) })
	f.cfg.TokenEndpoint = srv.URL
	globalCommandFramePolicy.reread = rereadTokenReply

	for _, want := range []bool{false, true} {
		signs.Store(want)
		if _, err := NewWIFTokenSource(f.cfg).getOIDCToken(); err != nil {
			t.Fatal(err)
		}
		if got := globalCommandFramePolicy.Required(); got != want {
			t.Errorf("a reply that says it: %v; required: %v", want, got)
		}
	}
	signs.Store(false)
	f.deliver(f.frame(commandMsg{ID: "c1", Command: "whoami"}).withoutFrameSignature())
	f.wantRuns(1)
}
