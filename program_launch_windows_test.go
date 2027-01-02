//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// hostileArguments are values that PowerShell or cmd.exe would act on if it
// read them as source. %q is replaced by a command that leaves a file behind.
//
// The bare parameter directly after `--%` matters: that pair is what made
// PowerShell read the quoted arguments behind it as source.
var hostileArguments = []string{
	"plain", "--%", "-Recurse", "| %q", "& %q", "; %q", "", " ", "two words", `back\slash\`, `tail\\`, "it's", "''",
	"-a:b", "-Dx.y=z", "a,b", "(a)", "{a}", "[a]", "@a", "#a", "*", "?", "~", "=", "!x!", "^", "^^", "1",
	"$null", "$env:ComSpec", "%ComSpec%", "100%", "%", "%%", "%cd:~,%",
	"&& %q", "|| %q", "`n%q", "$(%q)", "@(%q)", "'; %q; '", "' & %q & '", "%CMDCMDLINE:~-1%&%q", "^& %q", "> nul & %q", ") & %q & (",
	"\u2019; %q; \u2019", "\u201d & %q", "\u0411 \u0412 \u201a", "na\u00efve", "\U0001F600",
}

// quotedArguments hold double quotes.
var quotedArguments = []string{`"`, `""`, `a"b`, `"a b"`, `\"`, `a\\"b`, `" & %q & "`, `"; %q; "`, `a" "b`}

// withPayload puts a command that creates marker into each argument.
func withPayload(args []string, marker string) []string {
	out := make([]string, len(args))
	for i, arg := range args {
		out[i] = strings.ReplaceAll(arg, "%q", "echo x>"+marker)
	}
	return out
}

// joined is a new slice with the elements of all lists.
func joined(lists ...[]string) []string {
	var out []string
	for _, list := range lists {
		out = append(out, list...)
	}
	return out
}

func testProgram(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return self
}

// wantArguments reads the arguments a child printed as JSON.
func wantArguments(t *testing.T, out string, want []string) {
	t.Helper()
	start := strings.Index(out, "[")
	if start < 0 {
		t.Fatalf("no arguments in %q", out)
	}
	var got []string
	if err := json.NewDecoder(strings.NewReader(out[start:])).Decode(&got); err != nil {
		t.Fatalf("%v in %q", err, out)
	}
	wantSame(t, got, want)
}

func wantSame(t *testing.T, got, want []string) {
	t.Helper()
	for i := range want {
		if i >= len(got) || got[i] != want[i] {
			t.Fatalf("argument %d did not arrive as sent: want %q\n got %q\nwant %q", i, want[i], got, want)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("%d arguments arrived, %d were sent: %q", len(got), len(want), got)
	}
}

func wantNoMarker(t *testing.T, marker string) {
	t.Helper()
	if _, err := os.Stat(marker); err == nil {
		t.Error("an argument ran as a command")
	}
}

// Every value reaches PowerShell as itself. Checked for both editions in one
// process each, by comparing the bytes of the string PowerShell ends up with.
func TestPowerShellLiteral_IsTheValueItself(t *testing.T) {
	values := joined(hostileArguments, quotedArguments, []string{
		"a\nb", "a\r\nb", "\t", "\x1b[31m", "\x00", "\u2018\u2019\u201a\u201b\u201c\u201d\u201e", strings.Repeat("'", 50),
	})
	var script strings.Builder
	for _, v := range values {
		script.WriteString("[Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes(" + powerShellLiteral(v) + "))\n")
	}
	for _, host := range []string{"powershell.exe", "pwsh.exe"} {
		t.Run(host, func(t *testing.T) {
			if _, err := exec.LookPath(host); err != nil {
				t.Skipf("%s is not installed", host)
			}
			file := filepath.Join(t.TempDir(), "literals.ps1")
			if err := os.WriteFile(file, []byte(script.String()), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command(host, psHostArgs("-File", file)...).CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			var got []string
			for _, line := range strings.Split(strings.TrimSuffix(strings.ReplaceAll(string(out), "\r", ""), "\n"), "\n") {
				got = append(got, decodeBase64PowerShell(line))
			}
			wantSame(t, got, values)
		})
	}
}

// What goes to PowerShell arrives there as sent: through the real persistent
// host of both editions and through the one-shot one.
func TestPowerShellInvocation_ArgumentsAreNeverSource(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	// A script prints its arguments, one encoded line each.
	script := filepath.Join(dir, "it's a script.ps1")
	const source = "foreach ($a in $args) { '=' + [Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes([string]$a)) }\n"
	if err := os.WriteFile(script, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	want := []string{"a\nb"}
	for _, arg := range withPayload(joined(hostileArguments, quotedArguments), marker) {
		if arg != powerShellVerbatim {
			want = append(want, arg)
		}
	}
	line, err := powerShellInvocation(script, want)
	if err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, out string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		var got []string
		for _, l := range strings.Fields(out) {
			got = append(got, decodeBase64PowerShell(strings.TrimPrefix(l, "=")))
		}
		wantSame(t, got, want)
		wantNoMarker(t, marker)
	}
	for _, exe := range []string{"powershell.exe", "pwsh.exe"} {
		t.Run(exe, func(t *testing.T) {
			if _, err := exec.LookPath(exe); err != nil {
				t.Skipf("%s is not installed", exe)
			}
			ps, err := newPersistentPowerShellWithExe(exe)
			if err != nil {
				t.Fatal(err)
			}
			defer ps.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			out, _, err := ps.Execute(ctx, line, dir)
			check(t, out, err)
		})
	}
	t.Run("one-shot host", func(t *testing.T) {
		out, err := runLocalCommandFallback(line, "", dir, 60*time.Second, nil, cwdScope{})
		check(t, out, err)
	})
}

// A cmdlet still gets its parameters, with literal values.
func TestPowerShellInvocation_CmdletParametersBind(t *testing.T) {
	ps, err := GetPowerShell()
	if err != nil {
		t.Skipf("no PowerShell: %v", err)
	}
	t.Cleanup(ShutdownPowerShell)
	line, err := powerShellInvocation("Join-Path", []string{"-Path", `C:\a b`, "-ChildPath", "$(x)'; y"})
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := ps.Execute(context.Background(), line, "")
	if want := `C:\a b\$(x)'; y`; err != nil || strings.TrimSpace(out) != want {
		t.Errorf("got %q (%v), want %q", out, err, want)
	}
}

// The whole execute route for a real program.
func TestRunLocalCommandWindows_ArgumentsArriveAsSent(t *testing.T) {
	t.Setenv(mockCLIEnvVar, mockPrintArgvMode)
	t.Cleanup(ShutdownPowerShell)
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	args := withPayload(joined([]string{"a\nb"}, hostileArguments, quotedArguments), marker)

	out, err := runLocalCommandWindows(testProgram(t), args, dir, 60*time.Second, cwdScope{})
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	wantArguments(t, out, args)

	// The program itself is no source either, should a caller ever skip
	// programProblem.
	if out, err := runLocalCommandWindows("ping ; echo x>"+marker, nil, dir, 60*time.Second, cwdScope{}); err == nil {
		t.Errorf("a command line ran as a program: %s", out)
	}
	// What only PowerShell can run does not get the value it would act on.
	if out, err := runLocalCommandWindows("Write-Output", []string{"--%", "-x", "| echo x>" + marker}, dir, 60*time.Second, cwdScope{}); !errors.Is(err, errPowerShellArgument) {
		t.Errorf("out=%q err=%v, want %v", out, err, errPowerShellArgument)
	}
	wantNoMarker(t, marker)
}

// A folder can be named like a piece of PowerShell. Curly quotes are legal in a
// folder name and end a PowerShell literal like a straight one.
func TestPersistentPowerShell_FolderNameIsNotSource(t *testing.T) {
	root := t.TempDir()
	t.Cleanup(ShutdownPowerShell)
	for _, name := range []string{"a\u2019; mkdir ran; \u2019b", "a'; mkdir ran; 'b", "a$(mkdir ran)"} {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		ps, err := GetPowerShell()
		if err != nil {
			t.Skipf("no PowerShell: %v", err)
		}
		out, hostCwd, err := ps.Execute(context.Background(), psCwdProbe, dir)
		if ranIn := decodeBase64PowerShell(strings.TrimSpace(out)); err != nil || ranIn != dir || hostCwd != dir {
			t.Errorf("ran in %q and reported %q (%v), want %q", ranIn, hostCwd, err, dir)
		}
		// The one-shot host tracks where a command ended up, too.
		scope := cwdScope{executionID: "folder-name-test"}
		if _, err := runLocalCommandFallback("$null", "", dir, 60*time.Second, nil, scope); err != nil || getTrackedCwdExact(scope) != dir {
			t.Errorf("one-shot host: tracked %q (%v), want %q", getTrackedCwdExact(scope), err, dir)
		}
	}
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, _ error) error {
		if d != nil && d.Name() == "ran" {
			t.Errorf("a folder name ran as a command: %s", path)
		}
		return nil
	})
}

// writeShim writes the kind of batch file npm puts on PATH for a tool.
func writeShim(t *testing.T, path, program string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte("@ECHO off\r\nSETLOCAL\r\n"+program+" %*\r\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// cmd.exe reads a batch file's arguments again. They still arrive as sent, on
// the execute route and for a session's child alike.
func TestBatchLaunch_ArgumentsAreNeverCommands(t *testing.T) {
	t.Setenv(mockCLIEnvVar, mockPrintArgvMode)
	// A folder name cmd.exe has opinions about.
	dir := filepath.Join(t.TempDir(), "a & b (100%) %ComSpec%")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "ran")
	shim := writeShim(t, filepath.Join(dir, "tool.cmd"), `"`+testProgram(t)+`"`)
	args, quoted := withPayload(hostileArguments, marker), withPayload(quotedArguments, marker)
	sessionChild := func(batch string, args ...string) (string, error) {
		c := exec.Command(batch, args...)
		hideWindow(c)
		c.Dir = dir
		guardBatchLaunch(c)
		out, err := c.CombinedOutput()
		return string(out), err
	}

	t.Run("execute", func(t *testing.T) {
		out, err := runLocalCommandWindows(shim, args, dir, 60*time.Second, cwdScope{})
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		wantArguments(t, out, args)
	})
	t.Run("session child", func(t *testing.T) {
		out, err := sessionChild(shim, args...)
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		wantArguments(t, out, args)
	})
	// Each alone, so that one argument cannot cover for another.
	t.Run("one at a time", func(t *testing.T) {
		var wg sync.WaitGroup
		slots := make(chan struct{}, 8)
		for _, arg := range joined(args, quoted) {
			wg.Add(1)
			slots <- struct{}{}
			go func() {
				defer func() { <-slots; wg.Done() }()
				out, err := sessionChild(shim, arg)
				var got []string
				if jsonErr := json.Unmarshal([]byte(out), &got); err != nil || jsonErr != nil {
					t.Errorf("%q: %v: %s", arg, err, out)
				} else if !strings.Contains(arg, `"`) && !reflect.DeepEqual(got, []string{arg}) {
					t.Errorf("%q arrived as %q", arg, got)
				}
			}()
		}
		wg.Wait()
	})
	// A doubled quote is one quote to the C runtime, which Node uses like most
	// programs behind a batch file. Go's own parser reads it differently.
	t.Run("quotes", func(t *testing.T) {
		if _, err := exec.LookPath("node"); err != nil {
			t.Skip("node is not installed")
		}
		all := joined(quoted, args)
		nodeShim := writeShim(t, filepath.Join(dir, "print.cmd"), `node -e "console.log(JSON.stringify(process.argv.slice(1)))" --`)
		out, err := sessionChild(nodeShim, all...)
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		wantArguments(t, out, all)
	})
	t.Run("line break", func(t *testing.T) {
		if out, err := sessionChild(shim, "a\r\necho x>"+marker); err == nil {
			t.Errorf("an argument with a line break was passed to a batch file: %s", out)
		}
	})
	wantNoMarker(t, marker)
}

// PowerShell prefers its own names to a program on PATH, and the table knows
// them all.
func TestPowerShellNames_CoverBothEditions(t *testing.T) {
	const list = "Get-ChildItem alias:, function: | ForEach-Object Name"
	for _, exe := range []string{"powershell.exe", "pwsh.exe"} {
		out, err := exec.Command(exe, psHostArgs("-Command", list)...).Output()
		if err != nil {
			t.Logf("%s: %v", exe, err)
			continue
		}
		for _, name := range strings.Fields(strings.ToLower(string(out))) {
			// Not a name a program file could have on PATH.
			if strings.ContainsAny(name, `-:\`) {
				continue
			}
			if !powerShellNames[name] {
				t.Errorf("%s answers %q itself", exe, name)
			}
		}
	}
}

// startsIn waits for children in mockSleepMode to record themselves in log, and
// ends them with the test.
func startsIn(t *testing.T, log string) []int {
	t.Helper()
	var pids []int
	for deadline := time.Now().Add(15 * time.Second); len(pids) == 0 && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		raw, _ := os.ReadFile(log)
		for _, field := range strings.Fields(string(raw)) {
			pid, _ := strconv.Atoi(field)
			pids = append(pids, pid)
			t.Cleanup(func() { _ = KillProcessTree(pid) })
		}
	}
	return pids
}

// A command that ran out of time may have done its work. It is not run again by
// another transport, and what it started is ended.
func TestRunLocalCommandWindows_TimedOutCommandRunsOnce(t *testing.T) {
	self, dir := testProgram(t), t.TempDir()
	// Only PowerShell runs a script, so this one takes the persistent host.
	script := filepath.Join(dir, "slow.ps1")
	if err := os.WriteFile(script, []byte("& "+powerShellLiteral(self)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, program string }{
		{"program", self},
		{"batch file", writeShim(t, filepath.Join(dir, "slow.cmd"), `"`+self+`"`)},
		{"persistent host", script},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "starts")
			ShutdownPowerShell()
			t.Cleanup(ShutdownPowerShell)
			t.Setenv(mockCLIEnvVar, mockSleepMode)
			t.Setenv(mockSleepLogEnv, log)
			// Started before the timeout begins to count.
			if _, err := GetPowerShell(); err != nil {
				t.Skipf("no PowerShell: %v", err)
			}
			launches := withSpiedFallback(t)

			out, err := runLocalCommandWindows(tc.program, nil, dir, 3*time.Second, cwdScope{})
			if err == nil || !strings.Contains(err.Error(), "timed out") {
				t.Errorf("out=%q err=%v, want a timeout", out, err)
			}
			pids := startsIn(t, log)
			if len(pids) != 1 || len(*launches) != 0 {
				t.Fatalf("started %d times and handed over %d times, want once and never", len(pids), len(*launches))
			}
			for deadline := time.Now().Add(10 * time.Second); grokTestProcessAlive(pids[0]); time.Sleep(50 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the timed-out command is still running")
				}
			}
		})
	}
}

// A program that leaves a background process behind is done when it exits,
// although that process still holds its output.
func TestRunLocalCommandWindows_LeftoverProcessDoesNotHoldUpTheAnswer(t *testing.T) {
	log := filepath.Join(t.TempDir(), "starts")
	t.Setenv(mockCLIEnvVar, mockLeaveChildMode)
	t.Setenv(mockSleepLogEnv, log)

	start := time.Now()
	out, err := runLocalCommandWindows(testProgram(t), nil, t.TempDir(), 60*time.Second, cwdScope{})
	took := time.Since(start)
	pids := startsIn(t, log)
	if err != nil || out != "left" {
		t.Errorf("out=%q err=%v, want the program's own answer", out, err)
	}
	if took > 30*time.Second {
		t.Errorf("the answer took %s", took)
	}
	if len(pids) != 1 || !grokTestProcessAlive(pids[0]) {
		t.Errorf("the background process (%v) was ended", pids)
	}
}
