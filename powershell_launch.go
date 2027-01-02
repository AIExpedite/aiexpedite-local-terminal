// File: powershell_launch.go
// How the agent launches commands inside PowerShell on Windows so a restrictive
// execution policy (the Windows default `Restricted`, or `AllSigned`) cannot
// stop them, and so a program that never started is reported as a failure.
//
// Three pieces, all process-scoped — nothing here touches the CurrentUser or
// LocalMachine execution policy:
//   - psHostArgs: every PowerShell host the agent spawns runs with
//     `-ExecutionPolicy Bypass`, which applies to that process only.
//   - a command that is a .cmd/.bat shim (`npm` -> npm.cmd) is started without
//     PowerShell (program_launch.go), so the sibling .ps1 (npm.ps1) never loads.
//     This also covers a Group-Policy-pinned policy, where Windows ignores the
//     -ExecutionPolicy flag.
//   - psExitCaptureScript: a final statement that failed because PowerShell
//     could not start the program (not found, or script blocked) reports exit
//     code 1 instead of the $LASTEXITCODE = 0 left over from the reset.
//
// See local/documents/features/terminal/ENVIRONMENT_SETUP.md →
// "Windows execution policy (npm.ps1)".

package main

import "errors"

// errCommandHandedOver marks a failure of the persistent host after it was given
// the command. The command may have taken effect, so no other transport may run
// it again.
var errCommandHandedOver = errors.New("it had already started, so it was not run again")

// psHostPolicyArgs is passed to every powershell.exe / pwsh.exe host the agent
// starts to run commands. `-ExecutionPolicy Bypass` sets the policy for that
// process only (nothing is written to the registry). Without it, a .ps1 the
// command calls — npm.ps1, or `-File` for the temp-file transport — fails under
// the default `Restricted` policy. `-EncodedCommand` exempts only the encoded
// script itself, not the .ps1 files that script calls.
var psHostPolicyArgs = []string{"-ExecutionPolicy", "Bypass"}

// psHostArgs is the argv for a powershell.exe / pwsh.exe host the agent starts
// to run commands: the shared flags, then the transport (`-Command <line>`,
// `-EncodedCommand <b64>`, `-File <path>`, `-Command -`), which must come last.
// `-OutputFormat Text` stops PowerShell from serializing stderr as CLIXML (XML
// error records) when stderr is piped to a non-console parent; without it any
// PowerShell error surfaces as `#< CLIXML <Objs ...>` noise that leaks past
// filterCLIXML back to the user.
func psHostArgs(transport ...string) []string {
	args := make([]string, 0, 6+len(transport))
	args = append(args, "-NoProfile", "-NonInteractive")
	args = append(args, psHostPolicyArgs...)
	args = append(args, "-OutputFormat", "Text")
	return append(args, transport...)
}

// psResetScript runs before the user command in both the persistent host and
// the one-shot fallback. $LASTEXITCODE is only updated when a native program
// runs, and a fresh pwsh.exe can start with a non-zero value, so it is reset.
// $Error is cleared so $Error[0] in psExitCaptureScript cannot be a leftover
// from an earlier command in the long-lived host. $__aix_ok starts true so a
// command that leaves early (`return`) is never promoted.
const psResetScript = "$LASTEXITCODE = 0; $Error.Clear(); $global:__aix_ok = $true\n"

// psStatusCaptureStatement records whether the user command's final statement
// succeeded. It MUST be the very next statement after the user command — any
// statement in between overwrites $?. In the persistent host it goes INSIDE the
// `& { ...; <here> }` block: $? after `& { }` itself is always true.
const psStatusCaptureStatement = "$global:__aix_ok = $?"

// psExitCaptureScript turns the user command's outcome into $__aix_exit. It
// promotes a missing native exit code to 1 only when the final statement failed
// because PowerShell never started the program: the exact error ids
// CommandNotFoundException (not found) and UnauthorizedAccess (script blocked
// by execution policy). Handled errors (try/catch) leave $__aix_ok true; a
// cmdlet's own error carries a suffix (`CommandNotFoundException,Microsoft.
// PowerShell.Commands.GetCommandCommand` for a `Get-Command -ErrorAction
// SilentlyContinue` probe) and does not match; a real non-zero native code is
// never overridden. The error itself reaches the output through the caller's
// stderr (drainStderr, or the fallback's combined pipes).
//
// One line on purpose: the persistent host reads `-Command -` from stdin, where
// a statement split across lines (`if (...) {` newline ...) is not run until a
// blank line follows — the host would hang waiting for it.
const psExitCaptureScript = "$__aix_exit = $LASTEXITCODE; " +
	"if (-not $__aix_ok -and ($null -eq $__aix_exit -or $__aix_exit -eq 0) -and $Error.Count -gt 0 -and " +
	"@('CommandNotFoundException', 'UnauthorizedAccess') -contains $Error[0].FullyQualifiedErrorId) " +
	"{ $__aix_exit = 1 }"

// psCwdProbe prints where the host is now, encoded (decodeBase64PowerShell).
// Plain text goes through the console's legacy code page, which turns a curly
// quote into a straight one and an accented letter into another byte: the path
// that came back could be a different folder's.
const psCwdProbe = "[Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes((Get-Location).Path))"

// psWrapUserCommand wraps one user command for the persistent host.
//
//   - The script block keeps && / || inside the command from consuming the
//     protocol lines that follow it.
//   - psStatusCaptureStatement sits INSIDE the block, right after the command:
//     $? after `& { }` itself is always true, so reading it outside would never
//     see the command fail.
//   - $ErrorActionPreference is scoped to Continue, so a Stop leaked into the
//     host by an earlier command does not change how this one behaves (the
//     one-shot fallback starts every command at Continue). A command that sets
//     Stop itself still gets it: its assignment runs later in the same scope.
//
// The command's stderr is deliberately NOT redirected here (`2>&1`): in
// Windows PowerShell 5.1 that turns every native stderr line into an
// ErrorRecord, and under a Stop the command (or a .ps1 it runs) sets itself the
// first one — git clone progress — becomes terminating, so the rest of the
// command is silently skipped and reported as success. The host's stderr pipe
// is drained in Go instead (powershell_windows.go drainStderr).
//
// One line on purpose, for the same reason as psExitCaptureScript.
func psWrapUserCommand(command string) string {
	return "& { $ErrorActionPreference = 'Continue'; " + command + "; " + psStatusCaptureStatement + " }"
}
