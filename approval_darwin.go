//go:build darwin
// +build darwin

// File: approval_darwin.go
// macOS-specific command approval dialog using osascript
package main

import (
	"fmt"
	"os/exec"
	"strings"
)

// ShowCommandApprovalDialog displays a macOS dialog via osascript
// Buttons: [No] [Always] [Yes]
func ShowCommandApprovalDialog(cmd string, args []string, folder string, timeoutSec int) ApprovalResult {
	displayCmd := approvalDialogText(cmd, args, folder)

	// Escape special characters for AppleScript
	displayCmd = strings.ReplaceAll(displayCmd, `\`, `\\`)
	displayCmd = strings.ReplaceAll(displayCmd, `"`, `\"`)
	displayCmd = strings.ReplaceAll(displayCmd, "\n", `\n`)
	displayCmd = strings.ReplaceAll(displayCmd, "\r", `\r`)

	script := fmt.Sprintf(`
		display dialog "An agent wants to execute a command not in your allow list:\n\n%s\n\nYes = Allow once\nAlways = Always allow\nNo = Deny" buttons {"No", "Always", "Yes"} default button "No" with icon caution with title "AI Expedite - Command Approval" giving up after %d
	`, displayCmd, timeoutSec)

	out, err := exec.Command("osascript", "-e", script).Output()
	if err != nil {
		fmt.Printf("[security] osascript dialog error: %v\n", err)
		return ApprovalNoAnswer
	}

	result := string(out)
	switch {
	case strings.Contains(result, "gave up:true"):
		return ApprovalNoAnswer
	case strings.Contains(result, "Yes"):
		return ApprovalOnce
	case strings.Contains(result, "Always"):
		return ApprovalAlways
	default: // "No"
		return ApprovalDeny
	}
}
