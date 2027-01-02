package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Modes of the test binary as a child process.
const (
	mockPrintArgvMode  = "print-argv"       // prints the arguments it received
	mockSleepMode      = "record-and-sleep" // records its pid in mockSleepLogEnv, then hangs
	mockLeaveChildMode = "leave-child"      // starts itself in mockSleepMode and exits

	mockArgvLogEnv  = "AIX_MOCK_ARGV_LOG" // mockPrintArgvMode also writes them here
	mockSleepLogEnv = "TEST_MOCK_SLEEP_LOG"
)

func printMockArgv() {
	argv, _ := json.Marshal(os.Args[1:])
	if log := os.Getenv(mockArgvLogEnv); log != "" {
		_ = os.WriteFile(log, argv, 0o600)
	}
	fmt.Println(string(argv))
}

func recordAndSleep() {
	f, err := os.OpenFile(os.Getenv(mockSleepLogEnv), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		os.Exit(3)
	}
	_, _ = fmt.Fprintln(f, os.Getpid())
	_ = f.Close()
	time.Sleep(2 * time.Minute)
}

func leaveChild() {
	child := exec.Command(os.Args[0])
	child.Env = setEnvVar(os.Environ(), mockCLIEnvVar, mockSleepMode)
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	if err := child.Start(); err != nil {
		os.Exit(3)
	}
	fmt.Println("left")
}

func TestProgramProblem(t *testing.T) {
	for _, program := range []string{
		"git", "npm.cmd", "python3.12", "g++", "docker-compose", "7z", "Get-ChildItem", "__env_sign_in__", "démarrer",
		"/usr/local/bin/git", "./run.sh", "../tools/run", ".venv/bin/python", "node_modules/.bin/jest",
		`C:\Program Files (x86)\Tool & Co\it's.exe`, `C:/tools/a.exe`, `\\server\share\tool.exe`, `bin\tool.exe`,
	} {
		if problem := programProblem(program); problem != "" {
			t.Errorf("%q refused: %s", program, problem)
		}
	}
	for _, program := range []string{
		"", " ", "ping ; calc", "ping;calc", "npm test", "git status && calc", "a|b", "a&b", "$(calc)", "$env:ComSpec",
		"`calc`", "@(1)", "{calc}", "git\ncalc", "git\x00", "git\u202e", "git\u00a0status", "\xff", "-rf", "%", "?", "'git'", `"git"`,
		// A separator does not turn a command line into a path.
		`ping ; C:\evil.exe`, "ping ; /bin/evil", "FOO=1 ./run.sh", `C:\a\b.exe" evil`, `C:\a\*.exe`, "/bin/sh\n/bin/evil", "/bin/`calc`", "/bin/a|b",
	} {
		if programProblem(program) == "" {
			t.Errorf("%q accepted as one program", program)
		}
	}
}

// The allow list judges the program that will run, so a command that merely
// starts like an approved one does not match it.
func TestAllowList_JudgesTheProgramNotItsPrefix(t *testing.T) {
	al := &AllowList{}
	allow := func(pattern string) { al.compiled = append(al.compiled, patternToRegex(pattern)) }
	allow("ping *")
	allow(`C:\Program *`)

	if !al.IsAllowed("ping", []string{"example.com"}) {
		t.Error("an approved program is refused")
	}
	for _, program := range []string{"ping ; calc", "ping x", `C:\Program Files\tool.exe`} {
		if al.IsAllowed(program, nil) {
			t.Errorf("%q matched a pattern for another program", program)
		}
	}

	// "Always" for a path with a space is remembered for that program alone.
	tool := `C:\Program Files\tool.exe`
	allow(GeneratePatternFromCommand(tool, []string{"a"}))
	if !al.IsAllowed(tool, []string{"b"}) {
		t.Error("the saved pattern does not match its own program")
	}
	if al.IsAllowed(`C:\Program Files\other.exe`, []string{"b"}) {
		t.Error("the saved pattern matched another program")
	}
}

func TestPowerShellInvocation(t *testing.T) {
	for _, tc := range []struct {
		program string
		args    []string
		want    string
	}{
		{"Get-Location", nil, `& 'Get-Location'`},
		{`C:\it's\a.ps1`, []string{"; calc", "$(calc)", "a&b", ""}, `$__aix_args1 = @('; calc', '$(calc)', 'a&b', ''); & 'C:\it''s\a.ps1' @__aix_args1`},
		// A cmdlet needs its parameters bare; everything close to one stays text.
		{"Get-ChildItem", []string{"-Recurse", "-Force:$false", `C:\x`, "b", "-Name", "c"}, `$__aix_args3 = @('C:\x', 'b'); $__aix_args5 = @('c'); & 'Get-ChildItem' -Recurse -Force:$false @__aix_args3 -Name @__aix_args5`},
		{"x", []string{"--flag", "-", "-a;calc", "-a:$(calc)", "-Force:$evil", "-a\n"}, `$__aix_args1 = @('--flag', '-', '-a;calc', '-a:$(calc)', '-Force:$evil', ('-a'+[char]10)); & 'x' @__aix_args1`},
		// A curly quote ends a PowerShell literal like a straight one.
		{"echo", []string{"a\u2019; calc", "\u2019'", "a\nb", "\U0001F600"}, `$__aix_args1 = @(('a'+[char]8217+'; calc'), (''+[char]8217+''''), ('a'+[char]10+'b'), (''+[char]55357+[char]56832)); & 'echo' @__aix_args1`},
	} {
		got, err := powerShellInvocation(tc.program, tc.args)
		if err != nil || got != tc.want {
			t.Errorf("powerShellInvocation(%q, %q)\n got %s (%v)\nwant %s", tc.program, tc.args, got, err, tc.want)
		}
		if strings.ContainsFunc(got, func(r rune) bool { return r < 0x20 || r > 0x7e }) {
			t.Errorf("%q is not one line of printable ASCII", got)
		}
	}
	if line, err := powerShellInvocation("x", []string{"a", "--%", "-b", "| calc"}); err == nil {
		t.Errorf("the stop-parsing argument was accepted: %s", line)
	}
}

// writeProgramHeader writes the headers of a Windows program of one subsystem
// (2 is windowed, 3 is console).
func writeProgramHeader(t *testing.T, path string, subsystem byte) string {
	t.Helper()
	b := make([]byte, 0x80+4+20+70)
	copy(b, "MZ")
	b[0x3c] = 0x80
	copy(b[0x80:], "PE\x00\x00")
	b[0x80+4+20+68] = subsystem
	if err := os.WriteFile(path, b, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestStartableFile(t *testing.T) {
	dir := t.TempDir()
	console := writeProgramHeader(t, filepath.Join(dir, "git.exe"), 3)
	windowed := writeProgramHeader(t, filepath.Join(dir, "notepad.exe"), 2)
	broken := filepath.Join(dir, "broken.exe")
	if err := os.WriteFile(broken, []byte("MZ"), 0o755); err != nil {
		t.Fatal(err)
	}
	const npm, cmd = `C:\Program Files\nodejs\npm.cmd`, `C:\Windows\System32\cmd.exe`
	stubLookPath(t, map[string]string{
		"git": console, "sort": console, "sort.exe": console, "cmd": console, cmd: console,
		"notepad": windowed, "broken": broken, "npm": npm, "RM": `C:\tools\rm.cmd`, "script": `C:\tools\script.ps1`,
	})
	for program, want := range map[string]string{
		"git":           console,
		"npm":           npm,
		"sort.exe":      console,
		"sort":          "", // PowerShell's own alias
		"RM":            "",
		"cmd":           "", // reads its command line raw
		cmd:             "",
		"notepad":       "", // PowerShell does not wait for a window
		"script":        "",
		"broken":        "",
		"Get-ChildItem": "",
	} {
		if got := startableFile(program, ""); got != want {
			t.Errorf("startableFile(%q) = %q, want %q", program, got, want)
		}
	}
}

// Windows runs a .cmd or .bat file through cmd.exe, which reads the arguments
// again, and npm installs every tool as one. So a launch with computed arguments
// is either guarded or listed here with the reason it needs no guard.
func TestEveryComputedLaunchIsGuarded(t *testing.T) {
	const fixed = "its arguments are fixed"
	unguarded := map[string]string{
		"browserRunOut":                   "a system program",
		"startAndWatch":                   "Chrome or a system program",
		"openBrowser":                     "a system program",
		"runGhAuthStatus":                 fixed,
		"runCLIAgentModelProbe":           fixed,
		"runSetupProbe":                   fixed,
		"probeVersionArgsWithEnvOutcome":  fixed,
		"probeCodexRateLimitsLive":        fixed,
		"runOutputProbe":                  fixed,
		"runProcessScanCommand":           fixed,
		"newOpenCodeCmd":                  "a batch file takes openCodeShimCommand",
		"startSelfReplaceProcess":         "this app",
		"newPersistentPowerShellWithExe":  "PowerShell",
		"runEncodedPowerShellViaArg":      "PowerShell",
		"runPowerShellCommandViaTempFile": "PowerShell",
		"runLocalCommandFallback":         "PowerShell",
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, file := range files {
		// Off Windows no launch goes through cmd.exe.
		if strings.HasSuffix(file, "_test.go") || strings.Contains(file, "_darwin") || strings.Contains(file, "_unix") || strings.Contains(file, "_other") || file == "whatsapp_keystore_cli.go" {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range parsed.Decls {
			for name, body := range namedBodies(decl) {
				computed, guarded := false, false
				ast.Inspect(body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					switch fun := call.Fun.(type) {
					case *ast.Ident:
						guarded = guarded || fun.Name == "guardBatchLaunch"
					case *ast.SelectorExpr:
						pkg, _ := fun.X.(*ast.Ident)
						computed = computed || pkg != nil && pkg.Name == "exec" && strings.HasPrefix(fun.Sel.Name, "Command") && call.Ellipsis.IsValid()
					}
					return true
				})
				if !computed {
					continue
				}
				seen[name] = true
				if _, listed := unguarded[name]; listed == guarded {
					t.Errorf("%s: %s starts a program with computed arguments: guarded=%v, listed as needing no guard=%v", file, name, guarded, listed)
				}
			}
		}
	}
	for name := range unguarded {
		if !seen[name] {
			t.Errorf("%s is listed but starts nothing with computed arguments", name)
		}
	}
}

// namedBodies is the functions one declaration holds: itself, or those a
// package variable is set to.
func namedBodies(decl ast.Decl) map[string]ast.Node {
	bodies := map[string]ast.Node{}
	switch d := decl.(type) {
	case *ast.FuncDecl:
		bodies[d.Name.Name] = d
	case *ast.GenDecl:
		for _, spec := range d.Specs {
			if v, ok := spec.(*ast.ValueSpec); ok {
				for i, value := range v.Values {
					if i < len(v.Names) {
						bodies[v.Names[i].Name] = value
					}
				}
			}
		}
	}
	return bodies
}

func TestBatchCommandLine(t *testing.T) {
	got, err := batchCommandLine(`C:\Program Files\nodejs\npm.cmd`, []string{"run", "x&calc", `a"b`, "100%", `dir\`, "", `\"`})
	want := `/e:on /v:off /d /s /c ""C:\Program Files\nodejs\npm.cmd" run "x&calc" "a""b" "100%%cd:~,%" "dir\\" "" "\\""""`
	if err != nil || got != want {
		t.Errorf("batchCommandLine\n got %s (%v)\nwant %s", got, err, want)
	}
	for _, arg := range []string{"a\nb", "a\r", "a\x00b"} {
		if line, err := batchCommandLine(`C:\x.cmd`, []string{arg}); err == nil {
			t.Errorf("argument %q accepted: %s", arg, line)
		}
	}
	for _, batch := range []string{"", `C:\a".cmd`, `C:\dir\`, "C:\\a\n.cmd"} {
		if line, err := batchCommandLine(batch, nil); err == nil {
			t.Errorf("batch file %q accepted: %s", batch, line)
		}
	}
}

func TestApprovalDialogText(t *testing.T) {
	if got := approvalDialogText("git", []string{"status"}, ""); got != "git status" {
		t.Errorf("plain command shown as %q", got)
	}
	// The script is what the person approves, not its encoding.
	for _, flag := range []string{"-EncodedCommand", "-enc", "-e", "-ec", "/EncodedCommand"} {
		got := approvalDialogText("powershell", []string{"-NoProfile", flag, encodeForPowerShell(`Remove-Item C:\x`)}, "")
		if want := "powershell -NoProfile " + flag + ` Remove-Item C:\x`; got != want {
			t.Errorf("%s shown as %q, want %q", flag, got, want)
		}
	}
	// A right-to-left override, a line break and padding cannot hide anything.
	got := approvalDialogText("git", []string{"a\u202eb\r\nc\rd"}, "/work\u202e\n/x")
	if got != "git a<U+202E>b ↵ c<U+000D>d\n\nIn this folder:\n/work<U+202E> ↵ /x" {
		t.Errorf("invisible characters shown as %q", got)
	}
	padding := strings.Repeat(" ", 5000)
	long := approvalDialogText("git", []string{padding + "--upload-pack=calc"}, "/work/"+padding+"/end")
	if strings.Count(long, "more characters") != 2 || !strings.Contains(long, "--upload-pack=calc\n") || !strings.HasSuffix(long, "/end") {
		t.Errorf("the end of a long command or folder is hidden: %q", long)
	}
}
