//go:build windows

package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// A copy of this binary, built like the released app without a console and
// started by the launcher, prints to a coding agent's pipe and to the console
// of a person's prompt.
func TestPromptOutputOfAnAppWithoutAConsole(t *testing.T) {
	const reportEnv = "AIX_TEST_PROMPT_OUTPUT_REPORT"
	if report := os.Getenv(reportEnv); report != "" {
		given := isOpenHandle(syscall.Stdout) || isOpenHandle(syscall.Stderr)
		stdout, stderr := promptOutput()
		_, outErr := fmt.Fprintln(stdout, "Café out")
		_, errErr := fmt.Fprintln(stderr, "Café err")
		var mode uint32
		consoleErr := windows.GetConsoleMode(windows.Handle(stdout.Fd()), &mode)
		_ = os.WriteFile(report, []byte(fmt.Sprintf("given=%v out=%v err=%v console=%v", given, outErr, errErr, consoleErr)), 0o600)
		return
	}

	dir := t.TempDir()
	app := filepath.Join(dir, "app.exe")
	if err := copyTestBinary(os.Args[0], app); err != nil {
		t.Fatal(err)
	}
	buildWithoutAConsole(t, app)
	if !installWebPullShim("windows", app, filepath.Join(dir, "cli")) {
		t.Fatal("no launcher")
	}
	launcher := filepath.Join(dir, "cli", webPullShimName+".cmd")
	report := filepath.Join(dir, "report.txt")
	t.Setenv(reportEnv, report)

	piped, err := exec.Command(launcher, "-test.run="+t.Name()).CombinedOutput()
	if err != nil || !strings.Contains(string(piped), "Café out\n") || !strings.Contains(string(piped), "Café err\n") {
		t.Errorf("through a pipe: %v\n%s", err, piped)
	}
	_ = os.Remove(report)

	runInAConsoleWindow(t, fmt.Sprintf(`cmd.exe /d /s /c ""%s" -test.run=%s"`, launcher, t.Name()))
	// The report is there because the launcher waits for the app. The prompt
	// gave the app no output, which is what promptOutput is for.
	got, err := os.ReadFile(report)
	if want := "given=false out=<nil> err=<nil> console=<nil>"; err != nil || string(got) != want {
		t.Errorf("at a prompt: %v %s, want %s", err, got, want)
	}
}

// buildWithoutAConsole does to a program what `-ldflags -H=windowsgui` does:
// it changes the subsystem in its header from console (3) to GUI (2).
func buildWithoutAConsole(t *testing.T, path string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var header [4]byte
	if _, err := file.ReadAt(header[:], 0x3c); err != nil {
		t.Fatal(err)
	}
	// After the signature (4 bytes), the file header (20) and 68 bytes of the
	// optional header.
	at := int64(binary.LittleEndian.Uint32(header[:])) + 92
	var subsystem [2]byte
	if _, err := file.ReadAt(subsystem[:], at); err != nil || subsystem != [2]byte{3, 0} {
		t.Fatalf("not a console program: %v, %v", subsystem, err)
	}
	if _, err := file.WriteAt([]byte{2, 0}, at); err != nil {
		t.Fatal(err)
	}
}

// runInAConsoleWindow runs a command as if it had been typed into a new
// (hidden) console window, and waits for it. os/exec would hand it an output of
// ours, so it cannot be used here.
func runInAConsoleWindow(t *testing.T, command string) {
	t.Helper()
	line, err := windows.UTF16PtrFromString(command)
	if err != nil {
		t.Fatal(err)
	}
	start := windows.StartupInfo{Flags: windows.STARTF_USESHOWWINDOW, ShowWindow: windows.SW_HIDE}
	start.Cb = uint32(unsafe.Sizeof(start))
	var process windows.ProcessInformation
	if err := windows.CreateProcess(nil, line, nil, nil, false, windows.CREATE_NEW_CONSOLE, nil, nil, &start, &process); err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(process.Process)
	defer windows.CloseHandle(process.Thread)
	if event, err := windows.WaitForSingleObject(process.Process, 60_000); err != nil || event != windows.WAIT_OBJECT_0 {
		_ = windows.TerminateProcess(process.Process, 1)
		t.Fatalf("the prompt did not end: %d %v", event, err)
	}
}
