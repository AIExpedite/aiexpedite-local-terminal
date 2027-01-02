// File: approval_folder_test.go
// An approval names the folder, and what was approved runs there.
package main

import (
	"os"
	"path/filepath"
	"testing"
)

// approveAfter answers each approval with "Yes" once meanwhile has run, and gives
// the folder that the last one showed.
func approveAfter(t *testing.T, meanwhile func()) *string {
	t.Helper()
	askAboutEverything(t)
	shown := new(string)
	commandApprovalDialogFn = func(_ string, _ []string, folder string, _ int) ApprovalResult {
		*shown = folder
		meanwhile()
		return ApprovalOnce
	}
	return shown
}

// Another command of the same run can `cd` while the dialog is open.
func TestAnApprovedCommandRunsInTheFolderShown(t *testing.T) {
	f := newReceiveFixture(t)
	f.cfg.EnableAllowList = true
	f.run = func(cmd commandMsg) (string, workFolder, error) { return executeTerminalCommand(f.cfg, cmd) }
	work, elsewhere := tempRootDir(t), tempRootDir(t)
	cmd := commandMsg{ID: "c1", Command: "git", Args: []string{"init", "--quiet", "made"}, UID: "u1", WorkspaceID: "ws1", ExecutionID: "approved-folder"}
	t.Cleanup(resetTrackedCwds)
	setTrackedCwd(cwdScopeFor(cmd), work)
	shown := approveAfter(t, func() { setTrackedCwd(cwdScopeFor(cmd), elsewhere) })

	f.deliver(f.frame(cmd))
	f.wantRuns(1)
	if *shown != work {
		t.Errorf("the person was shown %q, want %q", *shown, work)
	}
	if _, err := os.Stat(filepath.Join(work, "made")); err != nil {
		t.Errorf("the command did not run in the folder shown: %v", err)
	}
}

func TestTheApprovalOfAStartShowsItsFolder(t *testing.T) {
	work, home := tempRootDir(t), tempRootDir(t)
	own, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		cmd  commandMsg
		want string
	}{
		"no folder named":            {commandMsg{Type: "session_start", Command: "bash"}, own},
		"its default folder is gone": {commandMsg{Type: "session_start", Command: "bash", Cwd: filepath.Join(work, "gone"), CwdFallback: cwdFallbackDeviceHome}, home},
		"read-only":                  {commandMsg{Type: "session_start", Command: "claude", ReadOnly: true, Cwd: work}, work},
		"a step of a session":        {commandMsg{Type: "session_input", RiskLevel: "destructive", Input: "y"}, ""},
	}
	for _, kind := range sessionStartTypes {
		// Of a high risk, so that every kind asks.
		cases[kind] = struct {
			cmd  commandMsg
			want string
		}{commandMsg{Type: kind, Command: "bash", RiskLevel: "external_write", Cwd: work}, work}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			shown := approveAfter(t, func() {})
			*shown = "nobody was asked"
			cfg := permCfg(true)
			cfg.EnableAllowList, cfg.WorkingDirectory = true, home
			tc.cmd.ID, tc.cmd.SessionID = "c", "s"
			if !gateSessionEntryCommand(t.Context(), nil, nil, tc.cmd, cfg) || *shown != tc.want {
				t.Errorf("the person was shown %q, want %q", *shown, tc.want)
			}
		})
	}
}

// A start that a grant admits for one folder stays in it, however long the answer
// takes.
func TestAGrantedFolderIsCheckedAgainAfterTheApproval(t *testing.T) {
	f := newReceiveFixture(t)
	resetFenceReportForTest(t)
	markFenceReportApplied()
	f.cfg.EnableAllowList = true
	granted, outside := tempRootDir(t), tempRootDir(t)
	work, link := filepath.Join(granted, "work"), filepath.Join(granted, "link")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	makeAbsDirLink(t, link, outside)
	t.Cleanup(func() { _ = os.Remove(work) })
	approveAfter(t, func() {
		if err := swapForLink(work, link); err != nil {
			t.Error(err)
		}
	})

	f.deliver(f.frame(commandMsg{ID: "c1", Type: "session_start", SessionID: "s1", Command: "claude", Args: []string{"hello"},
		Cwd: work, CwdFence: granted, UID: "u1", WorkspaceID: "ws1"}))
	if res := f.results(); len(res) != 1 || res[0].RejectionReason != cwdOutsideGrantFolderRejectionCode {
		t.Fatalf("results = %+v, want one %s refusal", res, cwdOutsideGrantFolderRejectionCode)
	}
}
