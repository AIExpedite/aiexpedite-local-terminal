// File: program_launch.go
// -----------------------------------------------------------------------------
// What a command frame may start, and how its arguments reach the program.
//
// A frame names ONE program and its arguments, each already separate. The
// approval check, the dialog and the launch all read that same pair, and no
// launcher turns any part of it back into code:
//
//   - programProblem refuses a `command` that is anything but one program name
//     or path, so what was approved is what starts.
//   - policyCommandLine is the text the allow list judges. A program whose path
//     holds a space is quoted there, so it can never read as a shorter
//     program's arguments.
//   - startableFile finds what Windows can start itself: a console program or a
//     .cmd / .bat file. runProgramFile starts it with its arguments as an array.
//     cmd.exe reads a batch file's arguments again, so those go through
//     batchCommandLine.
//   - powerShellInvocation is for the rest, which is mostly the names only
//     PowerShell knows (a cmdlet, an alias, `cd`). The arguments travel in
//     arrays, outside the command PowerShell parses.
//
// A script still has a way in, and it is an explicit one: a shell as the
// program (`powershell -EncodedCommand …`, `bash -c …`). The allow list and the
// dialog then see a shell.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
)

var (
	// A program name as it stands on PATH: `git`, `python3.12`, `g++`,
	// `docker-compose`, `Get-ChildItem`, `npm.cmd`.
	programNameRe = regexp.MustCompile(`^[\p{L}\p{N}_.][\p{L}\p{M}\p{N}_.+-]*$`)
	driveRe       = regexp.MustCompile(`^[A-Za-z]:$`)
)

// programPathRefused is what no program path holds: the characters Windows file
// names cannot contain, and the PowerShell escape character.
const programPathRefused = "\"*?<>|`"

// programProblem says why program cannot be the one program a frame starts, or
// returns "" when it can.
//
// Everything a shell would act on is refused rather than quoted. Quoting alone
// would make it harmless, but a caller that sent `npm test && npm run build`
// meant a script, and deserves to hear that instead of "not recognized".
func programProblem(program string) string {
	if program == "" {
		return "it is empty"
	}
	if strings.IndexFunc(program, func(r rune) bool { return r == unicode.ReplacementChar || !unicode.IsPrint(r) }) >= 0 {
		return "it holds a control or invisible character"
	}
	first := program
	if sep := strings.IndexAny(program, `/\`); sep >= 0 {
		// A path may hold spaces (`C:\Program Files\…`), but not before its
		// first separator: that is a command line whose argument is a path.
		if strings.ContainsAny(program, programPathRefused) {
			return "its path holds a character no program path has"
		}
		if first = program[:sep]; first == "" || driveRe.MatchString(first) {
			return ""
		}
	}
	if !programNameRe.MatchString(first) {
		return "it holds a space or a character only a shell would act on"
	}
	return ""
}

// programRefusal is the sentence for a frame programProblem refused.
func programRefusal(problem string) string {
	return "Command rejected: `command` must be one program name or path, and " + problem +
		". Send the arguments in `args`, and a script through a shell (`powershell -EncodedCommand`, `bash -c`)."
}

// policyCommandLine is the text the allow list judges for one program and its
// arguments.
func policyCommandLine(program string, args []string) string {
	if strings.IndexFunc(program, unicode.IsSpace) >= 0 {
		program = `"` + program + `"`
	}
	return strings.Join(append([]string{program}, args...), " ")
}

/* --------------------------------------------------------------------------
   PowerShell
   -------------------------------------------------------------------------- */

// powerShellParameterRe matches the arguments that are handed over bare: a
// cmdlet reads a quoted `-Recurse` as a value, not as its parameter. A native
// program receives the same text either way.
var powerShellParameterRe = regexp.MustCompile(`^-[A-Za-z][A-Za-z0-9]*(:\$(?i:true|false|null))?$`)

// powerShellVerbatim is the argument that makes PowerShell stop parsing. It is
// looked for in the value, so quoting does not help: the arguments after it
// reach a program unquoted and with `%NAME%` expanded, and after a bare
// parameter they were even read as source.
const powerShellVerbatim = "--%"

var errPowerShellArgument = errors.New("an argument is `" + powerShellVerbatim + "`, which PowerShell would act on instead of passing it on")

// powerShellInvocation is the PowerShell source that runs program with args,
// none of which PowerShell reads as source.
//
// The values are collected in arrays first and handed over by splatting
// (`& 'x' @values`). In the command itself PowerShell gives some values a
// meaning even when they are quoted; in an array a literal is only text.
func powerShellInvocation(program string, args []string) (string, error) {
	var arrays strings.Builder
	command := "& " + powerShellLiteral(program)
	for i, n := 0, 1; i < len(args); n++ {
		if powerShellParameterRe.MatchString(args[i]) {
			command += " " + args[i]
			i++
			continue
		}
		var values []string
		for ; i < len(args) && !powerShellParameterRe.MatchString(args[i]); i++ {
			if args[i] == powerShellVerbatim {
				return "", errPowerShellArgument
			}
			values = append(values, powerShellLiteral(args[i]))
		}
		fmt.Fprintf(&arrays, "$__aix_args%d = @(%s); ", n, strings.Join(values, ", "))
		command += fmt.Sprintf(" @__aix_args%d", n)
	}
	return arrays.String() + command, nil
}

// powerShellLiteral is the PowerShell expression for exactly s, on one line and
// in printable ASCII.
//
// Inside single quotes only a quote ends the literal, and PowerShell counts the
// curly ones (U+2018 to U+201B) as quotes too. Any character outside printable
// ASCII is therefore written as its code. That also covers a host that decodes
// its input with a legacy code page, where a byte of an ordinary letter can
// turn into a curly quote, and a line break, which the persistent host would
// wait on (psExitCaptureScript).
func powerShellLiteral(s string) string {
	printable := func(r rune) bool { return r >= 0x20 && r <= 0x7e }
	if strings.IndexFunc(s, func(r rune) bool { return !printable(r) }) < 0 {
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	// Starts with a string, so that + joins text and never adds numbers.
	var b strings.Builder
	b.WriteString("('")
	quoted := true
	for _, r := range s {
		if printable(r) {
			if !quoted {
				b.WriteString("+'")
				quoted = true
			}
			if r == '\'' {
				b.WriteByte('\'')
			}
			b.WriteRune(r)
			continue
		}
		if quoted {
			b.WriteByte('\'')
			quoted = false
		}
		for _, unit := range utf16.Encode([]rune{r}) {
			fmt.Fprintf(&b, "+[char]%d", unit)
		}
	}
	if quoted {
		b.WriteByte('\'')
	}
	b.WriteByte(')')
	return b.String()
}

/* --------------------------------------------------------------------------
   Batch files
   -------------------------------------------------------------------------- */

var errBatchArgument = errors.New("an argument holds a line break, which cannot be passed to a Windows batch file (.cmd / .bat)")

// batchCommandLine is the cmd.exe command line that runs one batch file with
// exactly these arguments.
//
// Windows starts a .cmd or .bat file by handing the whole line to cmd.exe,
// which reads `&`, `|`, `%` and quotes its own way. os/exec quotes for ordinary
// programs, so an argument like `" & calc & "` became a second command. The
// rules here are the ones Rust's standard library settled on for the same
// problem (CVE-2024-24576):
//
//   - an argument with anything but plain characters is quoted, and a quote in
//     it is doubled;
//   - `%` is followed by `%cd:~,%`, which expands to nothing and keeps the `%`
//     from starting a variable. It needs command extensions, hence /e:on;
//   - a line break cannot be expressed, so it is refused.
func batchCommandLine(batch string, args []string) (string, error) {
	if batch == "" || strings.ContainsAny(batch, "\"\r\n\x00") || strings.HasSuffix(batch, `\`) {
		return "", fmt.Errorf("%q is not a batch file path", batch)
	}
	var b strings.Builder
	b.WriteString(`/e:on /v:off /d /s /c ""`)
	writeBatchText(&b, batch)
	b.WriteByte('"')
	for _, arg := range args {
		if strings.ContainsAny(arg, "\r\n\x00") {
			return "", errBatchArgument
		}
		b.WriteByte(' ')
		quote := arg == "" || strings.HasSuffix(arg, `\`) || strings.IndexFunc(arg, batchNeedsQuotes) >= 0
		if quote {
			b.WriteByte('"')
		}
		trailing := writeBatchText(&b, arg)
		if quote {
			b.WriteString(strings.Repeat(`\`, trailing))
			b.WriteByte('"')
		}
	}
	b.WriteByte('"')
	return b.String(), nil
}

// writeBatchText writes s with its quotes and percent signs made inert, and
// returns how many backslashes it ended with. Backslashes before a quote are
// doubled, or the program would read the quote as escaped.
func writeBatchText(b *strings.Builder, s string) (trailing int) {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			trailing++
			b.WriteByte('\\')
			continue
		case '"':
			b.WriteString(strings.Repeat(`\`, trailing))
			b.WriteByte('"')
		case '%':
			b.WriteString(`%%cd:~,`)
		}
		b.WriteByte(s[i])
		trailing = 0
	}
	return trailing
}

// batchNeedsQuotes reports a character that cmd.exe might act on outside
// quotes. Everything in ASCII not known to be plain counts, and so do the C1
// controls.
func batchNeedsQuotes(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return false
	case r < 0x80:
		return !strings.ContainsRune(`#$*+-./:?@\_`, r)
	}
	return r <= 0x9f
}

/* --------------------------------------------------------------------------
   Starting a program file
   -------------------------------------------------------------------------- */

// powerShellNames are PowerShell's own aliases and functions, of both editions.
// It prefers them to a program on PATH, so they stay with it: `rm -Recurse` must
// not become Git's rm.exe.
var powerShellNames = nameSet(`
	% ? ac asnp cat cd cd.. cd~ cfs chdir clc clear clhy cli clp cls clv cnsn
	compare copy cp cpi cpp curl cvpa dbp del diff dir dnsn ebp echo epal epcsv
	epsn erase etsn exsn fc fhx fl foreach ft fw gal gbp gc gci gcb gcm gcs gdr
	gerr ghy gi gin gjb gl gm gmo gp gps gpv group gsn gsnp gsv gtz gu gv gwmi h
	help history icm iex ihy ii importsystemmodules ipal ipcsv ipmo ipsn irm ise
	iwmi iwr kill lp ls man md measure mi mkdir more mount move mp mv nal ndr ni
	nmo npssc nsn nv ogv oh oss pause popd prompt ps pushd pwd r rbp rcjb rcsn rd
	rdr ren ri rjb rm rmdir rmo rni rnp rp rsn rsnp rujb rv rvpa rwmi sajb sal
	saps sasv sbp sc scb select set shcm si sl sleep sls sort sp spjb spps spsv
	start stz sujb sv swmi tabexpansion2 tee trcm type wget where wjb write`)

// rawLinePrograms read their command line as it was typed, quotes included.
// PowerShell knows them and passes their arguments in the form they expect.
var rawLinePrograms = nameSet("cmd cscript find sqlcmd wscript")

func nameSet(names string) map[string]bool {
	set := map[string]bool{}
	for _, name := range strings.Fields(names) {
		set[name] = true
	}
	return set
}

// lookPathFn resolves a bare command name the way Go's exec does (PATHEXT on
// Windows, which does not include .PS1). Test seam.
var lookPathFn = exec.LookPath

// resolveProgramFile is the file program names, or "" when there is none.
func resolveProgramFile(program, workDir string) string {
	if workDir != "" && isRelativeExplicitPath(program) {
		program = filepath.Join(workDir, program)
	}
	file, err := lookPathFn(program)
	if err != nil {
		return ""
	}
	return file
}

// isBatchFile judges by the extension, as Windows does. Not with filepath.Ext:
// on Linux and macOS it does not split at `\`, and the seam-driven tests feed it
// Windows paths.
func isBatchFile(file string) bool {
	base := file[strings.LastIndexAny(file, `/\`)+1:]
	ext := base[strings.LastIndex(base, ".")+1:]
	return strings.EqualFold(ext, "cmd") || strings.EqualFold(ext, "bat")
}

// isConsoleProgram reports whether file is a Windows program that uses a
// console, from the subsystem its header names.
func isConsoleProgram(file string) bool {
	f, err := os.Open(file)
	if err != nil {
		return false
	}
	defer f.Close()

	var dos [64]byte
	if _, err := io.ReadFull(f, dos[:]); err != nil || string(dos[:2]) != "MZ" {
		return false
	}
	// The signature, the file header and the optional header up to Subsystem,
	// which has the same place in 32-bit and 64-bit programs.
	const subsystemAt = 4 + 20 + 68
	var header [subsystemAt + 2]byte
	if _, err := f.ReadAt(header[:], int64(binary.LittleEndian.Uint32(dos[0x3c:]))); err != nil || string(header[:4]) != "PE\x00\x00" {
		return false
	}
	const consoleSubsystem = 3
	return binary.LittleEndian.Uint16(header[subsystemAt:]) == consoleSubsystem
}

// startableFile is the file to start for program without PowerShell, or "" when
// program is PowerShell's to run: one of its own names, a script (.ps1), or a
// windowed program, which it does not wait for.
//
// An npm-installed tool is a batch file (`npm` is npm.cmd), and it is started as
// that file: PowerShell would pick its .ps1 twin, which a restrictive execution
// policy blocks.
func startableFile(program, workDir string) string {
	if powerShellNames[strings.ToLower(program)] || rawLinePrograms[commandBaseName(program)] {
		return ""
	}
	if file := resolveProgramFile(program, workDir); isBatchFile(file) || isConsoleProgram(file) {
		return file
	}
	return ""
}

// programOutputLimit caps what one command may print. A larger answer could not
// be published, and an unbounded buffer would take the computer's memory.
const programOutputLimit = 10 << 20

// runProgramFile runs a console program or a batch file to completion and
// returns what it printed. effective is the plain command, for
// hardenNonAgentCommand.
func runProgramFile(file string, args []string, effective, workDir string, timeout time.Duration, onStart func(pid int), scope cwdScope) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	c := exec.CommandContext(ctx, file, args...)
	hideWindow(c)
	c.Dir = workDir
	hardenNonAgentCommand(c, effective)
	// A PowerShell this program starts keeps the process-scoped policy it had as
	// a grandchild of the agent's own host (psHostPolicyArgs).
	c.Env = setEnvVar(c.Env, "PSExecutionPolicyPreference", "Bypass")
	guardBatchLaunch(c)
	bindProgramTree(c)

	combined := &boundedBuffer{limit: programOutputLimit}
	c.Stdout = combined
	c.Stderr = combined
	if err := c.Start(); err != nil {
		return "", err
	}
	globalProcessRegistry.Register(c.Process.Pid, "pubsub:program")
	defer globalProcessRegistry.Deregister(c.Process.Pid)
	notifyProcessStart(onStart, c)
	err := c.Wait()
	switch {
	case err != nil && ctx.Err() != nil:
		err = fmt.Errorf("command timed out after %s", timeout)
	case errors.Is(err, exec.ErrWaitDelay):
		// The program is done. What it left running (`adb start-server`) still
		// holds its output, which nobody waits for.
		err = nil
	}
	// A program cannot move its sender, who is still where it started.
	if workDir != "" {
		setTrackedCwd(scope, workDir)
	}
	out := strings.TrimRight(string(combined.Bytes()), "\r\n")
	if len(combined.Bytes()) >= programOutputLimit {
		out += "\n[output truncated: exceeded 10 MB limit]"
	}
	return out, err
}
