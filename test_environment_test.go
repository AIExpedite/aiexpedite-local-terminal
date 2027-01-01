package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// isolateTestUserHome confines home- and installer-based executable/config
// discovery to a test-owned directory. HOME alone is insufficient on Windows,
// where os.UserHomeDir reads USERPROFILE, and an empty PATH alone is
// insufficient for Grok because production deliberately probes GROK_BIN_DIR.
func isolateTestUserHome(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GROK_BIN_DIR", filepath.Join(home, ".grok", "bin"))
	// Muse Code's Windows installer dir is under %LOCALAPPDATA%, not HOME.
	t.Setenv("MUSE_INSTALL_DIR", filepath.Join(home, ".local", "bin"))
}

// useRealUserProfile undoes the suite sandbox's profile redirect for one
// opt-in, real-binary test: the CLIs keep their logins, provider config and
// stores in the real home. The agent's own config dir (baseDir) and temp root
// stay in the sandbox.
func useRealUserProfile(t *testing.T) {
	t.Helper()
	if realHomeAtStartup == "" {
		return
	}
	t.Setenv("HOME", realHomeAtStartup)
	t.Setenv("USERPROFILE", realHomeAtStartup)
	if realAppDataAtStartup != "" {
		t.Setenv("APPDATA", realAppDataAtStartup)
	}
	// OpenCode reads its provider config from XDG_CONFIG_HOME, which the
	// sandbox also redirects; a sandboxed value hides every local provider.
	if strings.HasPrefix(os.Getenv("XDG_CONFIG_HOME"), testSandboxDir) {
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(realHomeAtStartup, ".config"))
	}
	// The real `agy` TestMain took off PATH (pruneRealAntigravityFromPath):
	// an opt-in real-binary run (the agy live certification) needs it back.
	if len(prunedAntigravityPathEntries) > 0 {
		t.Setenv("PATH", strings.Join(append([]string{os.Getenv("PATH")}, prunedAntigravityPathEntries...),
			string(os.PathListSeparator)))
	}
}

// ─────────────────────────── suite-wide sandbox ───────────────────────────
//
// isolateTestUserHome above is opt-in, and opting in is exactly what gets
// forgotten. sandboxTestConfigDir is the package-wide backstop: TestMain calls
// it before a single test runs, so no test can reach the developer's live
// agent install even if it never thinks about paths at all.
//
// The incident it pins: on 2026-08-18 a `go test` run on a developer machine
// overwrote ~/Library/Application Support/AIExpedite/config.json with a test
// fixture (agent_id "agent-1", command_secret "secret",
// pending_update_attempt_id "test-attempt") and appended fixture entries to the
// live security.log. The write path was ordinary — TestExitDrain_* calls
// SetOffline(true, cfg), SetOffline persists through ConfigPath(), and
// ConfigPath() resolved the real directory because baseDir is derived from
// $HOME in init(). The running agent lost its registration and its auto-updater
// wedged reconciling an attempt id that never existed server-side.

var (
	// testSandboxDir is the throwaway home the whole suite runs inside.
	testSandboxDir string
	// realHomeAtStartup / realConfigDirAtStartup are the developer's actual
	// paths, captured before the redirect purely so the guard tests can assert
	// the suite is nowhere near them.
	realHomeAtStartup      string
	realConfigDirAtStartup string
	// realTempAtStartup / realAppDataAtStartup: on Windows os.MkdirTemp lands
	// under %LOCALAPPDATA%\Temp, which is INSIDE the profile by design, so the
	// guard needs the real temp root to tell "under the home" from "under the
	// home's temp"; the real-binary harness restores APPDATA for the CLIs
	// that keep state there.
	realTempAtStartup    string
	realAppDataAtStartup string
)

// sandboxTestConfigDir redirects the process-wide config/data and temp
// directories (and the environment they are derived from) into a fresh
// sandbox. It returns the sandbox's removal; TestMain runs it as the last
// phase of its bounded teardown (runSuiteTeardown), after the children that
// hold sandbox files open are ended, because os.Exit skips deferred calls.
func sandboxTestConfigDir() (removeSandbox func() (failures int, err error)) {
	// os.UserHomeDir, not $HOME: on Windows the home is %USERPROFILE% and HOME
	// is unset outside Git Bash, which left this empty from PowerShell — so the
	// harness never restored the real profile and Codex reported no models.
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		realHomeAtStartup = home
	} else {
		realHomeAtStartup = os.Getenv("HOME")
	}
	// Resolved like the sandbox below: on the Windows CI runners %TEMP% is
	// the 8.3 form (C:\Users\RUNNER~1\AppData\Local\Temp) while the sandbox
	// is created in the long form, and the containment check would otherwise
	// miss that the sandbox IS under the real temp root.
	realTempAtStartup = os.TempDir()
	if resolved, err := filepath.EvalSymlinks(realTempAtStartup); err == nil {
		realTempAtStartup = resolved
	}
	realAppDataAtStartup = os.Getenv("APPDATA")
	realConfigDirAtStartup = baseDir

	dir, err := os.MkdirTemp("", "aix-agent-test-home-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandboxTestConfigDir: cannot create temp home: %v\n", err)
		os.Exit(1)
	}
	// macOS hands out /var/folders/... which is a symlink to /private/var/...
	// Resolve it so containment checks compare like with like — production code
	// that round-trips a path through the filesystem gets the resolved form.
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	testSandboxDir = dir

	// Redirect both the resolved baseDir and the environment it came from.
	// The env vars are not redundant: production code that reaches for
	// os.UserHomeDir() instead of GetConfigDir() needs them, and so do the
	// child processes tests spawn from os.Args[0] — a child re-runs init() in a
	// fresh process and would otherwise resolve the developer's real directory
	// no matter what this process set baseDir to.
	appData := filepath.Join(dir, "AppData", "Roaming")
	xdgConfigHome := filepath.Join(dir, ".config")
	tempDir := filepath.Join(dir, "tmp")
	childrenDir := filepath.Join(dir, "children")
	mockBinDir := filepath.Join(dir, "mockbin")
	for _, sub := range []string{tempDir, childrenDir, mockBinDir} {
		if err := os.MkdirAll(sub, 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "sandboxTestConfigDir: cannot create %s: %v\n", sub, err)
			os.Exit(1)
		}
	}
	setEnvOrDie(testChildDirEnv, childrenDir)
	setEnvOrDie("HOME", dir)
	setEnvOrDie("USERPROFILE", dir) // os.UserHomeDir on Windows
	setEnvOrDie("APPDATA", appData)
	setEnvOrDie("XDG_CONFIG_HOME", xdgConfigHome)
	setEnvOrDie("TMPDIR", tempDir)
	setEnvOrDie("TEMP", tempDir)
	setEnvOrDie("TMP", tempDir)

	fenceSandboxFromEnclosingRepositories(dir)

	// The originals of sent files are staged under the per-user cache folder
	// (session_attachment_store.go). On Windows that is %LOCALAPPDATA%, which
	// none of the variables above moves, and moving it for the whole suite
	// would take the Go build cache and PowerShell's own folders along. The
	// store's own seam is moved instead; only the app stages, never a child.
	cacheDir := filepath.Join(dir, "cache")
	sessionAttachmentCacheDir = func() (string, error) { return cacheDir, nil }

	baseDir = resolveBaseDir(runtime.GOOS, EnvConfigSuffix, dir, appData, xdgConfigHome)
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "sandboxTestConfigDir: cannot create %s: %v\n", baseDir, err)
		os.Exit(1)
	}

	// Link-safe, never os.RemoveAll: a fixture can leave a junction or a
	// symlink in the sandbox that points outside it, even at the real
	// profile, and os.RemoveAll descends a Windows junction
	// (worktree_linksafe_delete.go). The error is returned, never printed
	// here: it carries the sandbox path.
	return func() (int, error) {
		worktreeParentWalkCeiling = ""
		return removeSandboxTree(dir)
	}
}

// removeSandboxTree removes path without ever descending a link, and, unlike
// linkSafeRemoveAll alone, keeps going past an entry it cannot remove (a file
// some process still holds open on Windows), as os.RemoveAll did, so one held
// file leaves only itself and its parent folders behind. It returns how many
// entries could not be removed and the first error.
func removeSandboxTree(path string) (failures int, firstErr error) {
	_, firstErr = linkSafeRemoveAll(path)
	if firstErr == nil {
		return 0, nil
	}
	// Re-read after the partial delete: only a real directory is descended.
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		return 1, firstErr
	}
	if !info.IsDir() || isWorktreeLink(info, path) {
		return 1, firstErr
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return 1, firstErr
	}
	for _, e := range entries {
		if n, _ := removeSandboxTree(filepath.Join(path, e.Name())); n > 0 {
			failures += n
		}
	}
	if failures == 0 {
		// Every child went this time; the folder itself is what is left.
		if _, err := linkSafeRemoveAll(path); err == nil {
			return 0, nil
		}
		failures = 1
	}
	return failures, firstErr
}

// fenceSandboxFromEnclosingRepositories makes the suite independent of WHERE
// the sandbox was created. A terminal-managed run puts TEMP inside the coding
// agent's own worktree, and a home folder can be a dotfiles repository; either
// way a `.git` sits above every fixture, and without a fence every
// __worktree_ensure__ under test is refused as parent_inside_repository.
//
// Must run AFTER HOME/USERPROFILE point at the sandbox: the core.longpaths
// write below is to the SANDBOX's global config, never the developer's.
func fenceSandboxFromEnclosingRepositories(dir string) {
	// The Go walk: a `.git` above the sandbox cannot reach a test, and one a
	// test creates inside it is still found. Production leaves this empty.
	worktreeParentWalkCeiling = dir
	// Git's own discovery: a git command run in a non-repository fixture folder
	// (fx.Base, the control worktrees) cannot find an enclosing repository.
	setEnvOrDie("GIT_CEILING_DIRECTORIES", dir)

	// Windows only, and required: the fixture's `git push` into remote.git runs
	// before any worktree exists, so createWorktree's own core.longpaths write
	// comes too late, and in a deep temp folder the push failed with
	// "Filename too long". No git on PATH: skipped, and the git fixtures skip
	// on their own. Git present but the write failing: setup fails, because a
	// silently missing setting brings the flake back.
	if runtime.GOOS != "windows" {
		return
	}
	if _, err := exec.LookPath("git"); err != nil {
		return
	}
	if out, err := exec.Command("git", "config", "--global", "core.longpaths", "true").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "sandboxTestConfigDir: cannot set the sandbox's global core.longpaths: %v: %s\n", err, out)
		os.Exit(1)
	}
}

// prunedAntigravityPathEntries are the PATH entries pruneRealAntigravityFromPath
// removed, kept so a test can assert the pruning happened. Never printed: they
// are paths on the developer's computer.
var prunedAntigravityPathEntries []string

// antigravityPathKeepTools are the tools the suite itself runs. A PATH entry
// holding one of them is kept even when it also holds `agy` (a macOS
// /usr/local/bin with git in it), so on such a computer a real `agy` stays
// visible, exactly as before this pruning existed.
var antigravityPathKeepTools = []string{"git", "go", "node", "npm", "sh", "bash", "pwsh", "powershell"}

// pruneRealAntigravityFromPath drops every PATH entry holding a real `agy`, so
// a developer's install behaves like the CI runners, which have none. Without
// it a non-Antigravity test that spawns a classified `agy` creates a debt that
// is WORKED (the shipped 5 s retry, minute-long rungs) instead of retired as
// "not installed", and that worker outlives the test. Tests that need `agy`
// put their own first on PATH (helperFakeAgyOnPath / helperMockAgyOnPath).
// Empty entries are left as they are. It returns how many entries it removed
// and how many it kept because they also hold a needed tool.
func pruneRealAntigravityFromPath() (removed, keptForTools int) {
	entries := filepath.SplitList(os.Getenv("PATH"))
	kept := make([]string, 0, len(entries))
	prunedAntigravityPathEntries = nil
	for _, entry := range entries {
		if entry == "" || !pathDirHoldsCommand(entry, "agy") {
			kept = append(kept, entry)
			continue
		}
		holdsTool := false
		for _, tool := range antigravityPathKeepTools {
			if pathDirHoldsCommand(entry, tool) {
				holdsTool = true
				break
			}
		}
		if holdsTool {
			keptForTools++
			kept = append(kept, entry)
			continue
		}
		prunedAntigravityPathEntries = append(prunedAntigravityPathEntries, entry)
	}
	if removed = len(prunedAntigravityPathEntries); removed > 0 {
		setEnvOrDie("PATH", strings.Join(kept, string(os.PathListSeparator)))
	}
	return removed, keptForTools
}

// pathDirHoldsCommand reports whether dir holds an executable file named
// command (with its Windows spellings).
func pathDirHoldsCommand(dir, command string) bool {
	names := []string{command}
	if runtime.GOOS == "windows" {
		names = []string{command + ".exe", command + ".cmd", command + ".bat", command}
	}
	for _, name := range names {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

func setEnvOrDie(key, value string) {
	if err := os.Setenv(key, value); err != nil {
		fmt.Fprintf(os.Stderr, "sandboxTestConfigDir: cannot set %s: %v\n", key, err)
		os.Exit(1)
	}
}

// setTestOffline pins the offline flag under offlineMutex for one test and
// restores it on cleanup. It writes the flag directly rather than calling
// SetOffline, which also releases the reconnect drain, signals offlineChan
// and logs a transition.
func setTestOffline(t *testing.T, offline bool) {
	t.Helper()
	offlineMutex.Lock()
	was := isOffline
	isOffline = offline
	offlineMutex.Unlock()
	t.Cleanup(func() {
		offlineMutex.Lock()
		isOffline = was
		offlineMutex.Unlock()
	})
}

// captureStdout redirects os.Stdout for the duration of fn and returns whatever
// was written. Used to prove what actually reaches this device's log, rather
// than trusting the call site to be well-behaved.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	return captureProcessOutput(t, fn, &os.Stdout)
}

// captureStdoutStderr is captureStdout for BOTH streams: everything a
// terminal-managed run would publish as command output.
func captureStdoutStderr(t *testing.T, fn func()) string {
	t.Helper()
	return captureProcessOutput(t, fn, &os.Stdout, &os.Stderr)
}

// captureProcessOutput points every stream in streams at one pipe while fn
// runs, then restores them and returns what was written.
//
// The cleanup is also deferred, for a fn that exits early through t.Fatal:
// the streams are put back so later tests do not write into this pipe, and both
// ends are closed so neither the descriptors nor the reader goroutine leak.
// A second Close on the normal path is harmless.
func captureProcessOutput(t *testing.T, fn func(), streams ...**os.File) string {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	originals := make([]*os.File, len(streams))
	for i, s := range streams {
		originals[i], *s = *s, writer
	}
	restore := func() {
		for i, s := range streams {
			*s = originals[i]
		}
	}
	defer func() {
		restore()
		_ = writer.Close()
		_ = reader.Close()
	}()

	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(reader)
		done <- string(b)
	}()

	fn()

	restore()
	_ = writer.Close()
	captured := <-done
	_ = reader.Close()
	return captured
}
