//go:build windows

package main

// An agent on Windows asks for an original from Windows PowerShell 5.1, the
// shell that changes a binary printed to it and reads a command's output in
// the console's code page. What `aiexpedite attachments get` prints there is
// one line of JSON in plain ASCII with a path in it; the file at that path is
// the original byte for byte, also when the folder's name is not ASCII.

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

// powershellAsksForAnOriginal is what an agent would type, twice: the answer
// read from the command, and the answer redirected to a file (which Windows
// PowerShell 5.1 writes as UTF-16). It hashes the file at each printed path.
const powershellAsksForAnOriginal = `$ErrorActionPreference = 'Stop'
$id = $env:TEST_POWERSHELL_ATTACHMENT

$printed = aiexpedite attachments get $id
$firstExit = $LASTEXITCODE
$first = ($printed | Out-String) | ConvertFrom-Json
if (-not $first.path) { throw "no path was printed: $printed" }

aiexpedite attachments get $id > $env:TEST_POWERSHELL_REDIRECTED
$secondExit = $LASTEXITCODE
$second = (Get-Content -Raw -LiteralPath $env:TEST_POWERSHELL_REDIRECTED) | ConvertFrom-Json
if (-not $second.path) { throw "no path was redirected" }

$result = [ordered]@{
    version     = $PSVersionTable.PSVersion.ToString()
    printed     = ($printed | Out-String)
    firstExit   = $firstExit
    firstPath   = $first.path
    firstSha256 = $first.sha256
    firstHash   = (Get-FileHash -LiteralPath $first.path -Algorithm SHA256).Hash
    firstBytes  = (Get-Item -LiteralPath $first.path).Length
    secondExit  = $secondExit
    secondPath  = $second.path
    secondHash  = (Get-FileHash -LiteralPath $second.path -Algorithm SHA256).Hash
}
[System.IO.File]::WriteAllText($env:TEST_POWERSHELL_RESULT, ($result | ConvertTo-Json -Compress), (New-Object System.Text.UTF8Encoding($false)))
`

// encodePowerShellCommand is a script as -EncodedCommand takes it: base64 of
// its UTF-16, so no quoting rule of any shell applies to it.
func encodePowerShellCommand(script string) string {
	units := utf16.Encode([]rune(script))
	raw := make([]byte, 2*len(units))
	for i, unit := range units {
		binary.LittleEndian.PutUint16(raw[2*i:], unit)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// readUTF16File reads a file Windows PowerShell 5.1 wrote with `>`.
func readUTF16File(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 2 || raw[0] != 0xff || raw[1] != 0xfe {
		t.Fatalf("the redirected output is not UTF-16 with a byte order mark: % x", raw[:min(len(raw), 8)])
	}
	units := make([]uint16, 0, len(raw)/2)
	for i := 2; i+1 < len(raw); i += 2 {
		units = append(units, binary.LittleEndian.Uint16(raw[i:]))
	}
	return string(utf16.Decode(units))
}

func TestSessionAttachments_AnOriginalThroughWindowsPowerShell(t *testing.T) {
	shell, err := exec.LookPath("powershell.exe")
	if err != nil {
		t.Skip("no Windows PowerShell on this computer")
	}
	const bootID = "boot-powershell"
	f := newAttachmentFixture(t)
	// A cache folder as a person's profile can name it: not ASCII, with a
	// space. It has a short folder of its own, because Windows PowerShell 5.1
	// opens no path of 260 characters or more and t.TempDir carries the
	// test's name.
	base, err := os.MkdirTemp("", "aix-ps-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	f.cacheDir = filepath.Join(base, "Zo\u00eb B\u00fcro \u6587\u4ef6", "cache")
	// The file that a shell damages: every byte value, twice.
	var data []byte
	for value := 0; value < 512; value++ {
		data = append(data, byte(value))
	}
	file := testDocument()
	file.original, file.extension = data, ".bin"
	f.cloud.add(file)
	want := filepath.Join(f.sessionDir(), file.id+".bin")
	if n := len(utf16.Encode([]rune(want))); n >= 260 {
		t.Fatalf("the path under test is %d characters long, more than Windows PowerShell 5.1 opens", n)
	}

	ledger := newRealLedger(t, filepath.Join(t.TempDir(), spawnLedgerFileName), bootID)
	f.endpoint.identify = sessionCallerIdentifier{
		sessionOf: ledger.SessionOfProcess,
		ownerOf:   func(sessionID string) string { return sessionOwnerValue(bootID, sessionID) },
		record: func(sessionID string) (sessionCallerRecord, bool) {
			return sessionCallerRecord{WorkspaceID: testMessagingWorkspace}, sessionID == testMessagingSession
		},
	}.identify
	address, _ := serveTestMessagingEndpoint(t, f.endpoint)

	// The launcher an agent's shell finds on PATH (web_pull_shim.go), in front
	// of this test binary, which then runs the command itself.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launcherDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(launcherDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range webPullShimScripts("windows", self) {
		if err := os.WriteFile(filepath.Join(launcherDir, name), content, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	work := t.TempDir()
	redirected, resultPath := filepath.Join(work, "redirected.txt"), filepath.Join(work, "result.json")

	var env []string
	for _, entry := range os.Environ() {
		if name, _, _ := strings.Cut(entry, "="); !strings.EqualFold(name, "PATH") {
			env = append(env, entry)
		}
	}
	env = append(env, "PATH="+launcherDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	env = setEnvVar(env, mockCLIEnvVar, mockSessionAttachmentsCommandMode)
	env = setEnvVar(env, sessionOwnerEnvVar, sessionOwnerValue(bootID, testMessagingSession))
	env = setEnvVar(env, mockAgentMessagingAddressEnv, address)
	env = setEnvVar(env, "TEST_POWERSHELL_ATTACHMENT", file.id)
	env = setEnvVar(env, "TEST_POWERSHELL_REDIRECTED", redirected)
	env = setEnvVar(env, "TEST_POWERSHELL_RESULT", resultPath)

	// Started as a session's process is: suspended, recorded, then resumed, so
	// everything it starts belongs to the session.
	cmd := exec.Command(shell, "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
		"-EncodedCommand", encodePowerShellCommand(powershellAsksForAnOriginal))
	cmd.Env = env
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	hideWindow(cmd)
	prepareOwnedStart(cmd)
	ledger.BeginSpawn(testMessagingSession)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ledger.TrackProcess(testMessagingSession, cmd.Process, startedSuspended(cmd))
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("Windows PowerShell failed (%v):\n%s", err, output.String())
		}
	case <-time.After(4 * time.Minute):
		_ = cmd.Process.Kill()
		<-exited
		t.Fatalf("Windows PowerShell did not finish:\n%s", output.String())
	}

	raw, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatalf("Windows PowerShell wrote no result (%v):\n%s", err, output.String())
	}
	var result struct {
		Version     string
		Printed     string
		FirstExit   int
		FirstPath   string
		FirstSha256 string
		FirstHash   string
		FirstBytes  int64
		SecondExit  int
		SecondPath  string
		SecondHash  string
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("the result is %q (%v)", raw, err)
	}
	if !strings.HasPrefix(result.Version, "5.") {
		t.Skipf("powershell.exe is version %s here, not Windows PowerShell 5.1", result.Version)
	}

	if result.FirstExit != 0 || result.SecondExit != 0 {
		t.Fatalf("the command exited %d and %d", result.FirstExit, result.SecondExit)
	}
	if result.FirstPath != want || result.SecondPath != want {
		t.Fatalf("Windows PowerShell read the paths %q and %q, want %q", result.FirstPath, result.SecondPath, want)
	}
	hash := strings.ToUpper(sha256Hex(data))
	if result.FirstHash != hash || result.SecondHash != hash || result.FirstBytes != int64(len(data)) ||
		result.FirstSha256 != sha256Hex(data) {
		t.Fatalf("Get-FileHash gave %s and %s for %d bytes (the answer said %s), want %s for %d",
			result.FirstHash, result.SecondHash, result.FirstBytes, result.FirstSha256, hash, len(data))
	}
	if got, err := os.ReadFile(want); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the staged file differs from the original (%v)", err)
	}

	// What was printed is one line of ASCII: the folder's name is escaped, so
	// no code page can change it, and no byte of the file is in it.
	for name, printed := range map[string]string{"read from the command": result.Printed, "redirected to a file": readUTF16File(t, redirected)} {
		line := strings.TrimRight(printed, "\r\n")
		if strings.ContainsAny(line, "\r\n") || !strings.Contains(strings.ToLower(line), `zo\u00eb b\u00fcro \u6587\u4ef6`) {
			t.Errorf("%s: the output is %q", name, printed)
		}
		for _, r := range line {
			if r < 0x20 || r > 0x7e {
				t.Errorf("%s: the output holds %q", name, r)
				break
			}
		}
	}

	// One transfer: the second request found the staged file. Both told the chat.
	for i := 0; i < 2; i++ {
		if outcome := f.cloud.outcome(); outcome["delivered"] != true || outcome["transfer"] != sessionAttachmentTransferOriginal {
			t.Fatalf("the outcome is %v", outcome)
		}
	}
	if pulls := f.cloud.pullCount(); pulls != 1 {
		t.Fatalf("the file was transferred %d times", pulls)
	}
}
