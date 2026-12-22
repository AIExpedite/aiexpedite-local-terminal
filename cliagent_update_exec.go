// cliagent_update_exec.go — running the package managers and vendor installers
// `__cli_update__` uses, and the small file work around them.
//
// Nothing an installer prints is kept: installs run with their output on the
// null device, and the few questions whose answer we need (a version from
// `npm view`, `brew info`) are read into a bounded buffer, reduced to a version
// or a yes / no, and dropped.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	cliUpdateInstallTimeout = 8 * time.Minute
	cliUpdateBrewRefresh    = 5 * time.Minute
	cliUpdateQueryTimeout   = 60 * time.Second
	cliUpdatePrefixTimeout  = 15 * time.Second
	cliUpdateMaxCapture     = 1 << 20

	grokConfigRel = ".grok/config.toml"
)

// cliUpdateCall is one child process. Args never came from the command, except
// for the validated version.
type cliUpdateCall struct {
	Path    string
	Args    []string
	Env     []string
	Capture bool // keep bounded output; only for questions, never for installs
	Timeout time.Duration
}

type cliUpdateReply struct {
	stdout, stderr []byte
	err            error
	timedOut       bool
}

// runCLIUpdateCommand is the one way this feature starts a process. A var, so
// no test ever runs a real installer (TestMain refuses by default).
var runCLIUpdateCommand = execCLIUpdateCommand

func execCLIUpdateCommand(ctx context.Context, call cliUpdateCall) cliUpdateReply {
	ctx, cancel := context.WithTimeout(ctx, call.Timeout)
	defer cancel()
	// newOpenCodeCmd is the shared launcher: a native binary directly, a
	// Windows .cmd (npm.cmd) through cmd.exe with every word as data.
	cmd, err := newOpenCodeCmd(ctx, openCodeLaunch{Path: call.Path, Args: call.Args, Env: call.Env})
	if err != nil {
		return cliUpdateReply{err: err}
	}
	// Its own session, so quitting this app does not take a half-done install
	// down with it, and so a timeout can kill the installer's children too.
	detachControllingTTY(cmd)
	cmd.Cancel = func() error { killOpenCodeProcessTree(cmd); return nil }
	cmd.WaitDelay = 5 * time.Second
	stdout, stderr := &boundedBuffer{limit: cliUpdateMaxCapture}, &boundedBuffer{limit: cliSmokeMaxStderr}
	if call.Capture {
		cmd.Stdout, cmd.Stderr = stdout, stderr
	}
	if err := cmd.Start(); err != nil {
		return cliUpdateReply{err: err}
	}
	// `claude install` looks like a stray `claude` to the orphan scanner.
	globalProcessRegistry.Register(cmd.Process.Pid, "cli-update")
	defer globalProcessRegistry.Deregister(cmd.Process.Pid)
	err = cmd.Wait()
	return cliUpdateReply{
		stdout: stdout.Bytes(), stderr: stderr.Bytes(), err: err,
		timedOut: errors.Is(ctx.Err(), context.DeadlineExceeded),
	}
}

// cliUpdateForeignEnv are provider credentials and controls a package manager
// has no use for. Its install scripts would otherwise be able to read them.
var cliUpdateForeignEnv = []string{
	"ANTHROPIC_", "CLAUDE_", "CLAUDECODE", "OPENAI_", "CODEX_", "XAI_", "GROK_", "OPENCODE_",
	"GEMINI_", "GOOGLE_API_", "GOOGLE_GENERATIVE_", "META_API_",
}

// env is the child's environment: the CLI's own sanitised one for a vendor
// installer, a keyless one for a package manager. The directories of the
// manager and the launcher come first on PATH, so npm finds the node beside it
// and an installer that looks for its own command finds it already there.
func (i cliInstall) env() []string {
	env := os.Environ()
	switch {
	case i.method != cliInstallNative:
		env = stripEnvPrefixes(env, cliUpdateForeignEnv)
	case i.cliID == "claudeCode":
		env, _ = prepareClaudeChildEnv("claude", env)
	case i.cliID == "grok":
		env = sanitizeGrokMaintenanceSmokeEnv(env)
	case i.cliID == "opencode":
		env = sanitizeOpenCodeEnv(env)
	}
	if i.method == cliInstallBrew {
		// Only this package, no questions. Homebrew's own refresh is off
		// because the flow has just run `brew update` itself: a refresh between
		// `brew info` and `brew upgrade` could move on to another version.
		for _, name := range []string{
			"HOMEBREW_NO_AUTO_UPDATE", "HOMEBREW_NO_ASK", "HOMEBREW_NO_INSTALL_CLEANUP",
			"HOMEBREW_NO_INSTALLED_DEPENDENTS_CHECK", "HOMEBREW_NO_ENV_HINTS",
		} {
			env = setEnvVar(env, name, "1")
		}
	}
	dirs := []string{}
	if i.manager != "" {
		dirs = append(dirs, filepath.Dir(i.manager))
	}
	dirs = append(dirs, filepath.Dir(i.launcher), cliUpdateEnvValue(env, "PATH"))
	return setEnvVar(env, "PATH", strings.Join(dirs, string(os.PathListSeparator)))
}

func cliUpdateEnvValue(env []string, key string) string {
	for _, e := range env {
		name, value, _ := strings.Cut(e, "=")
		if name == key || runtime.GOOS == "windows" && strings.EqualFold(name, key) {
			return value
		}
	}
	return ""
}

func (i cliInstall) run(ctx context.Context, call cliUpdateCall, timeout time.Duration) cliUpdateReply {
	call.Env, call.Timeout = i.env(), timeout
	return runCLIUpdateCommand(ctx, call)
}

func (i cliInstall) ask(ctx context.Context, timeout time.Duration, args ...string) cliUpdateReply {
	return i.run(ctx, cliUpdateCall{Path: i.manager, Args: args, Capture: true}, timeout)
}

// versionOffered reports whether the package manager can install exactly this
// version. It answers false only on a clear "no": a registry that cannot be
// reached is for the install itself to report. Homebrew is the exception,
// because it installs whatever is current and the check IS the pin.
func (i cliInstall) versionOffered(ctx context.Context, version string) bool {
	switch i.method {
	case cliInstallNpm:
		reply := i.ask(ctx, cliUpdateQueryTimeout, "view", i.pkg+"@"+version, "version")
		if reply.err == nil {
			// An older npm answers a version it does not have with nothing and
			// exit 0, a newer one with E404.
			return cliVersionIn(string(reply.stdout)) == version
		}
		text := string(reply.stdout) + string(reply.stderr)
		return !strings.Contains(text, "E404") && !strings.Contains(text, "ETARGET")
	case cliInstallBrew:
		// `brew info` answers from the local copy of the catalog, which can be
		// days old, so it is refreshed first.
		if i.run(ctx, cliUpdateCall{Path: i.manager, Args: []string{"update"}}, cliUpdateBrewRefresh).err != nil {
			return false
		}
		reply := i.ask(ctx, cliUpdateQueryTimeout, "info", "--json=v2", i.brewKindFlag(), i.pkg)
		return reply.err == nil && brewCurrentVersion(reply.stdout, i.cask) == version
	}
	return true
}

func brewCurrentVersion(raw []byte, cask bool) string {
	var info struct {
		Formulae []struct {
			Versions struct {
				Stable string `json:"stable"`
			} `json:"versions"`
		} `json:"formulae"`
		Casks []struct {
			Version string `json:"version"`
		} `json:"casks"`
	}
	if json.Unmarshal(raw, &info) != nil {
		return ""
	}
	if cask && len(info.Casks) == 1 {
		return info.Casks[0].Version
	}
	if !cask && len(info.Formulae) == 1 {
		return info.Formulae[0].Versions.Stable
	}
	return ""
}

func brewReceiptTap(raw string) string {
	var receipt struct {
		Source struct {
			Tap string `json:"tap"`
		} `json:"source"`
	}
	if json.Unmarshal([]byte(raw), &receipt) != nil {
		return ""
	}
	return receipt.Source.Tap
}

/* --------------------------------------------------------------------------
   Grok's config file
   -------------------------------------------------------------------------- */

// tomlCLIValue reads one plain `key = value` of the [cli] table, as written.
func tomlCLIValue(text, key string) string {
	inCLI := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			inCLI = line == "[cli]"
			continue
		}
		if name, value, found := strings.Cut(line, "="); found && inCLI && strings.TrimSpace(name) == key {
			value, _, _ = strings.Cut(value, "#")
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// withoutAutoUpdateLines compares what is left of the file. Line endings do not
// count: Grok's Windows installer writes CRLF and its updater writes the file
// back with LF.
func withoutAutoUpdateLines(text string) string {
	var kept []string
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if name, _, found := strings.Cut(line, "="); found && strings.TrimSpace(name) == "auto_update" {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimRight(strings.Join(kept, "\n"), "\r\n")
}

// keepGrokAutoUpdate returns a function that undoes Grok's side effect:
// `grok update --version` turns the person's own auto-update off in
// ~/.grok/config.toml. The file is put back only when that line is the one
// thing that changed, so nothing anybody else wrote meanwhile is lost.
func keepGrokAutoUpdate(install cliInstall, configPath string) func() {
	if install.cliID != "grok" || install.method != cliInstallNative {
		return func() {}
	}
	before, err := os.ReadFile(configPath)
	if err != nil {
		return func() {}
	}
	return func() {
		after, err := os.ReadFile(configPath)
		if err != nil || string(after) == string(before) ||
			withoutAutoUpdateLines(string(after)) != withoutAutoUpdateLines(string(before)) {
			return
		}
		// Written through the existing file: it keeps its mode, and a dotfiles
		// symlink stays a symlink.
		_ = os.WriteFile(configPath, before, 0o600)
	}
}

/* --------------------------------------------------------------------------
   OpenCode's saved copy
   -------------------------------------------------------------------------- */

// OpenCode's native installer replaces its one file in place and keeps no old
// version, and an old copy asked to install its own version does nothing. So
// the previous file is saved beside it and renamed back.

func savedOpenCodeCopy(real string) string {
	return filepath.Join(filepath.Dir(real), ".opencode-aiexpedite-previous")
}

func saveOpenCodeCopy(real string) error {
	saved := savedOpenCodeCopy(real)
	info, err := os.Stat(real)
	if err != nil {
		return err
	}
	src, err := os.Open(real)
	if err != nil {
		return err
	}
	defer src.Close()
	_ = os.Remove(saved)
	dst, err := os.OpenFile(saved, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	if closeErr := dst.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(saved)
	}
	return err
}

func restoreOpenCodeCopy(real string) error { return os.Rename(savedOpenCodeCopy(real), real) }

/* --------------------------------------------------------------------------
   This computer
   -------------------------------------------------------------------------- */

// thisCLIInstallHost answers detection's questions about the real computer.
func thisCLIInstallHost() cliInstallHost {
	homes := []string{}
	if home, err := os.UserHomeDir(); err == nil {
		homes = append(homes, home)
		if real, err := filepath.EvalSymlinks(home); err == nil && real != home {
			homes = append(homes, real)
		}
	}
	return cliInstallHost{
		goos:     runtime.GOOS,
		homes:    homes,
		chain:    symlinkChain,
		exists:   func(p string) bool { _, err := os.Stat(p); return p != "" && err == nil },
		read:     readSmallFile,
		writable: dirWritable,
		lookPath: func(name string) string {
			found, err := exec.LookPath(name)
			if err != nil || !filepath.IsAbs(found) {
				return ""
			}
			return found
		},
		npmPrefix: func(npm string) string {
			install := cliInstall{method: cliInstallNpm, manager: npm, launcher: npm}
			reply := install.ask(context.Background(), cliUpdatePrefixTimeout, "prefix", "-g")
			if reply.err != nil {
				return ""
			}
			return firstNonEmptyLine(reply.stdout)
		},
	}
}

// readSmallFile reads a config, receipt or launcher script. A file past the
// bound is none of those (a launcher may be a 200 MB binary) and reads as "".
func readSmallFile(p string) string {
	info, err := os.Stat(p)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return ""
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return string(raw)
}

// symlinkChain is the launcher, each link it goes through, and last the real
// file. Nil when it leads nowhere.
func symlinkChain(launcher string) []string {
	real, err := filepath.EvalSymlinks(launcher)
	if err != nil {
		return nil
	}
	steps := []string{launcher}
	for current := launcher; len(steps) < 16; {
		target, err := os.Readlink(current)
		if err != nil {
			break
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(current), target)
		}
		steps = append(steps, target)
		current = target
	}
	if steps[len(steps)-1] != real {
		steps = append(steps, real)
	}
	return steps
}

// cliUpdateLogLine is all this app logs about an update: ids, versions and the
// codes it chose itself.
func cliUpdateLogLine(result cliUpdateResult) string {
	return fmt.Sprintf("%s: %s -> %s by %s: %s %s", result.CliID, result.FromVersion,
		result.ToVersion, result.Method, result.Outcome, result.Diagnostic)
}
