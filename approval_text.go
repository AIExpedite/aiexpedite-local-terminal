// File: approval_text.go
// What the approval dialogs show and what they answer. One text for every
// platform's dialog, so a person is never asked about less than what will run.

package main

import (
	"fmt"
	"os"
	"strings"
	"unicode"
)

// ApprovalResult represents the user's decision
type ApprovalResult int

const (
	ApprovalDeny ApprovalResult = iota
	ApprovalOnce
	ApprovalAlways
	// ApprovalNoAnswer: the time ran out, or no dialog could be shown.
	// applyTimeoutPolicy decides what it counts as.
	ApprovalNoAnswer
)

// How much of a long text the dialog shows: its start and its end, with a count
// of what is left out between them. Showing only the start let padding push the
// part that matters out of sight.
const (
	approvalTextHead = 400
	approvalTextTail = 200
)

// approvalDialogText is what an approval dialog asks about: program and args, and
// the folder they start in, unless it is empty. A script that travels encoded is
// shown decoded.
func approvalDialogText(program string, args []string, folder string) string {
	shown := append([]string{}, args...)
	if base := commandBaseName(program); base == "powershell" || base == "pwsh" {
		for i := 1; i < len(shown); i++ {
			if !isEncodedCommandFlag(shown[i-1]) {
				continue
			}
			if script, err := decodeBase64PowerShellStrict(shown[i]); err == nil {
				shown[i] = script
			}
		}
	}
	text := shownInDialog(policyCommandLine(program, shown))
	if folder != "" {
		text += "\n\nIn this folder:\n" + shownInDialog(folder)
	}
	return text
}

// shownInDialog is s as a dialog shows it: nothing invisible, and not too long.
func shownInDialog(s string) string {
	text := []rune(visibleText(s))
	if len(text) <= approvalTextHead+approvalTextTail {
		return string(text)
	}
	return fmt.Sprintf("%s\n\n[… %d more characters …]\n\n%s",
		string(text[:approvalTextHead]), len(text)-approvalTextHead-approvalTextTail, string(text[len(text)-approvalTextTail:]))
}

// startFolder is the folder that a process started in dir runs in. Without one it
// is this app's own.
func startFolder(dir string) string {
	if dir == "" {
		dir, _ = os.Getwd()
	}
	return dir
}

// isEncodedCommandFlag reports PowerShell's -EncodedCommand in any spelling it
// accepts: -ec, or any shortening down to -e.
func isEncodedCommandFlag(arg string) bool {
	name := strings.ToLower(strings.TrimLeft(arg, "-/"))
	return name != arg && name != "" && (name == "ec" || strings.HasPrefix("encodedcommand", name))
}

// visibleText makes every character of s take up room on screen: a line break
// becomes a mark, and a control or invisible character its code. A right-to-left
// override could otherwise reorder what the person reads.
func visibleText(s string) string {
	var b strings.Builder
	for _, r := range strings.ReplaceAll(s, "\r\n", "\n") {
		switch {
		case r == '\n':
			b.WriteString(" ↵ ")
		case unicode.IsPrint(r):
			b.WriteRune(r)
		default:
			fmt.Fprintf(&b, "<U+%04X>", r)
		}
	}
	return b.String()
}
