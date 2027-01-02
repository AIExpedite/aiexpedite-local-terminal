//go:build linux
// +build linux

// File: approval_linux.go
// Linux-specific command approval dialog using zenity or kdialog
package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

const (
	approvalDialogTitle = "AI Expedite - Command Approval"
	approvalDialogIntro = "An agent wants to execute a command not in your allow list:\n\n"

	// approvalLineWidth is where the command is broken into lines. Left to
	// themselves, zenity lets a long word run off the screen and kdialog does not
	// wrap at all, so the end of a command could be out of sight.
	approvalLineWidth = 70
)

// ShowCommandApprovalDialog displays a Linux dialog via zenity or kdialog
func ShowCommandApprovalDialog(cmd string, args []string, folder string, timeoutSec int) ApprovalResult {
	message := approvalDialogIntro + breakLines(approvalDialogText(cmd, args, folder), approvalLineWidth)

	// Try zenity first (GTK - most common)
	if _, err := exec.LookPath("zenity"); err == nil {
		return showZenityDialog(message, timeoutSec)
	}

	// Fall back to kdialog (KDE)
	if _, err := exec.LookPath("kdialog"); err == nil {
		return showKdialogDialog(message, timeoutSec)
	}

	fmt.Println("[security] No dialog tool (zenity/kdialog) found")
	return ApprovalNoAnswer
}

// breakLines breaks s into lines of at most width characters, after a space
// where there is one. A line break of the command itself shows as a mark
// (visibleText), so these are not taken for one.
func breakLines(s string, width int) string {
	var lines []string
	for _, line := range strings.Split(s, "\n") {
		rest := []rune(line)
		for len(rest) > width {
			cut := width
			for cut > 1 && rest[cut-1] != ' ' {
				cut--
			}
			if cut == 1 {
				cut = width // one word longer than a line
			}
			lines = append(lines, string(rest[:cut]))
			rest = rest[cut:]
		}
		lines = append(lines, string(rest))
	}
	return strings.Join(lines, "\n")
}

func showZenityDialog(message string, timeoutSec int) ApprovalResult {
	// zenity --question with extra button for "Always"
	out, err := exec.Command("zenity",
		"--question",
		"--title="+approvalDialogTitle,
		zenityPlainText, "--text="+message+
			"\n\n"+
			"Yes = Allow once\n"+
			"Always = Always allow\n"+
			"No = Deny",
		"--extra-button=Always",
		"--ok-label=Yes",
		"--cancel-label=No",
		// A key pressed while the dialog opens must not approve.
		"--default-cancel",
		fmt.Sprintf("--timeout=%d", timeoutSec),
		"--width=500",
	).Output()
	// zenity returns the extra button's text in stdout
	if strings.TrimSpace(string(out)) == "Always" {
		return ApprovalAlways
	}
	return dialogAnswer(err)
}

func showKdialogDialog(message string, timeoutSec int) ApprovalResult {
	// A list, whose choice kdialog prints. Its box with three buttons answers with
	// an exit code, and "Always" would share 1 with a kdialog whose desktop session
	// ended; it also preselects "Yes".
	const deny = "No, deny it"
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSec)*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "kdialog",
		"--title", approvalDialogTitle,
		"--default", deny,
		"--menu", kdialogText(message),
		"no", deny,
		"once", "Yes, allow it once",
		"always", "Always allow it",
	).Output()
	if err != nil {
		return dialogAnswer(err)
	}
	switch strings.TrimSpace(string(out)) {
	case "always":
		return ApprovalAlways
	case "once":
		return ApprovalOnce
	}
	return ApprovalDeny
}

// dialogAnswer reads how a dialog ended: 0 is its OK button and 1 its Cancel
// button. Anything else means it timed out (5 in zenity) or never showed.
func dialogAnswer(err error) ApprovalResult {
	var exit *exec.ExitError
	switch {
	case err == nil:
		return ApprovalOnce
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return ApprovalDeny
	}
	fmt.Printf("[security] No answer from the approval dialog: %v\n", err)
	return ApprovalNoAnswer
}
