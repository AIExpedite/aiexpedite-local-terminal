// File: worktree_git_version.go
// -----------------------------------------------------------------------------
// This computer's own verdict on its git, for worktrees
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §4.3, §4.4 step 2, §10; D34).
//
// Two questions, answered here and nowhere else:
//
//   - does git meet the worktree FLOOR (gitMeetsWorktreeFloor)? The floor is
//     2.23.0, the release that brought `git switch` and `git restore`, which a
//     root restore and a snapshot restore use. Below it terminal-service is to
//     place no new worktree on this computer (Not built (T1.14)), and when an
//     ensure asks (`enforceGitFloor`) ensureWorktree refuses to create one,
//     rule git_too_old;
//   - is git patched for the vulnerabilities a branch-controlled `.gitmodules`
//     reaches (gitSubmoduleSafe)? On one that is not, a new worktree's
//     submodules are left out (reason `git_unpatched`) when the ensure asks for
//     the floor to be enforced, and checked out with a note when it does not.
//
// Both are reported under `capabilities.worktree` (gitVersion, gitMeetsFloor,
// gitSubmoduleSafe; worktree_capabilities.go). The server never parses
// `systemInfo.tools.git` to decide either: the verdict is this computer's.
//
// A VERSION THAT DOES NOT PARSE IS UNKNOWN, NEVER OLD. git missing, a probe
// that timed out, or a line this file cannot read reports none of the three
// values and refuses nothing. shared-constants `deviceGitBelowWorktreeFloor`
// (T1.1), the one reader terminal-service is to use (Not built (T1.14)), reads
// an absent `gitMeetsFloor` as not below the floor, so an unknown version
// never turns worktrees off. For the submodules alone an unknown version reads
// as not safe.
//
// A version compare cannot see a fix that a distribution backported (Ubuntu's
// patched 2.43.0, Apple Git's own builds), so such a computer reads as not
// submodule-safe. That limit is stated in plan §4.3; it is not worked around.
// -----------------------------------------------------------------------------

package main

import (
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/mod/semver"
)

// worktreeMinGitVersion mirrors shared-constants WORKTREE_MIN_GIT_VERSION (T1.1),
// the one git floor for new worktrees (D34). There is no second floor
// constant, here or on the server.
const worktreeMinGitVersion = "2.23.0"

// ruleGitTooOld is the policy rule of an ensure that refused to create a worktree
// on a git below worktreeMinGitVersion. It travels to the server in the
// refusal's text, "path policy refused (git_too_old): …", so it is persisted
// vocabulary. T4.1 is to declare it in shared-constants with the other ensure
// refusals, as WORKTREE_ENSURE_REFUSAL_RULES.GIT_TOO_OLD (Not built (T4.1)),
// copying this word exactly; until then this constant and
// TestWorktreeGitFloorContract are its only definition.
const ruleGitTooOld = "git_too_old"

// gitVersionLinePattern reads the line `git --version` prints: the words
// `git version`, then <major>.<minor>, then an optional .<patch>. Whatever
// follows is a distribution's own suffix and is not read: `.windows.1` (Git
// for Windows), ` (Apple Git-154)`, `.vfs.0.0` (the VFS for Git fork).
var gitVersionLinePattern = regexp.MustCompile(`^git version (\d+)\.(\d+)(?:\.(\d+))?`)

// parseGitVersion takes the first <major>.<minor>[.<patch>] that follows the
// words `git version` and returns it as <major>.<minor>.<patch>, a missing
// patch read as 0: `git version 2.47.0.windows.1` gives 2.47.0,
// `git version 2.39.5 (Apple Git-154)` gives 2.39.5, `git version 2.23` gives
// 2.23.0. Anything else does not parse.
//
// The answer is rebuilt from the numbers, so it is always a valid semantic
// version: a leading zero would otherwise make it invalid, and golang.org/x/mod
// /semver orders an invalid version below every valid one, which would read a
// current git as below the floor.
func parseGitVersion(raw string) (string, bool) {
	m := gitVersionLinePattern.FindStringSubmatch(strings.TrimSpace(raw))
	if m == nil {
		return "", false
	}
	var parts [3]int
	for i, digits := range m[1:] {
		if digits == "" {
			continue // the missing patch
		}
		n, err := strconv.Atoi(digits)
		if err != nil {
			return "", false // more digits than any git version has
		}
		parts[i] = n
	}
	return fmt.Sprintf("%d.%d.%d", parts[0], parts[1], parts[2]), true
}

// gitMeetsWorktreeFloor reports whether v, a version parseGitVersion returned,
// is at or above worktreeMinGitVersion. The compare is semantic, never lexical:
// 2.9.5 is below 2.23.0.
func gitMeetsWorktreeFloor(v string) bool {
	return semver.Compare("v"+v, "v"+worktreeMinGitVersion) >= 0
}

// gitSubmoduleFix is one vulnerability that a branch-controlled `.gitmodules`
// reaches through `git submodule update --init --recursive`, and the releases
// that fix it.
type gitSubmoduleFix struct {
	cve string
	// notOn lists the GOOS values the vulnerability cannot reach. Empty means
	// every platform, and a platform this build does not know is never in it,
	// so an unknown platform is held to every fix. GOOS is where the desktop
	// app runs, not how git was built: the git on a Windows PATH can be a
	// native Win32 program (Git for Windows) or a POSIX one with POSIX file
	// names (Cygwin, MSYS2), so a reason that holds only for a native Win32 git
	// never puts "windows" here (CVE-2025-48384 below). No row uses it today.
	notOn []string
	// fixedIn holds, per minor line, the first release of that line that
	// carries the fix (gitHasFix says how a line that is not listed is read).
	fixedIn []string
}

// gitSubmoduleFixes are the submodule vulnerabilities gitSubmoduleSafe requires
// to be fixed. Every number was checked against git's own release notes
// (`Documentation/RelNotes/<version>.adoc` in git.git) and git's advisories
// (github.com/git/git/security/advisories) on 2026-12-01:
//
//   - CVE-2022-39253 (GHSA-3wp6-j8xr-qw85): 2.30.6 "addresses the security
//     issues CVE-2022-39253 and CVE-2022-39260"; 2.31.5, 2.32.4, 2.33.5,
//     2.34.5, 2.35.5, 2.36.3 and 2.38.1 each "merges the security fix that
//     appears in v2.30.6"; 2.37.4 "includes the same security fixes as in
//     v2.30.6". It is a clone that dereferences symbolic links, reached "via a
//     submodule from any source" with --recurse-submodules, and its fix made
//     `protocol.file.allow` default to "user" (worktree_submodules.go relies on
//     that default).
//   - CVE-2024-32002 (GHSA-8h77-4q3w-gfgv): 2.39.4 "addresses the security
//     issues CVE-2024-32002, …"; 2.40.2, 2.41.1, 2.42.2, 2.43.4, 2.44.1 and
//     2.45.1 each "merges up the fix that appears in v2.39.4". git's notes
//     restrict it to "case-insensitive filesystems that support symbolic
//     links"; it is held on every platform, because a Linux volume can fold
//     case too.
//   - CVE-2025-48384 (GHSA-vwqx-4fm8-6qc9): 2.43.7 "includes fixes for …
//     CVE-2025-48384"; 2.44.4, 2.45.4, 2.46.4, 2.47.3, 2.48.2, 2.49.1 and
//     2.50.1 each merge up the fixes that appear in v2.43.7. A submodule path
//     ending in a carriage return. It is held on every platform, Windows
//     included, although the build plan's table exempted Windows: git's notes
//     and the advisory name no platform, and Git for Windows' own
//     v2.50.1.windows.1 notes list it as addressed. A native Win32 git (Git
//     for Windows) cannot create a file name ending in a carriage return, but
//     a Cygwin or MSYS2 git found first on a Windows PATH maps that character
//     into the Unicode private-use range and can, and GOOS cannot tell the two
//     apart. Holding it there changes no verdict: every release that carries
//     the CVE-2026-111760 fix below carries this one.
//   - CVE-2026-111760 (GHSA-vp2w-7xxj-jvxr), published 2026-11-10, after the
//     build plan's table was written: 2.50.2 "addresses the security issues
//     CVE-2026-111760, …", "Recursive clones are susceptible to Remote Code
//     Execution … overwriting a gitfile (used for submodules)"; 2.51.3, 2.52.1,
//     2.53.1, 2.54.1, 2.55.1 and 2.56.1 each "merges up the fix that appears in
//     v2.50.2". The same releases fix CVE-2026-113408 (a clone from a server
//     that advertises a path-traversing unborn HEAD), so this row covers it too.
//
// A version compare cannot see a backported fix (the file header), and a fix
// published after this build is not here: the release that carries a new row
// is the one that knows about it.
var gitSubmoduleFixes = []gitSubmoduleFix{
	{
		cve:     "CVE-2022-39253",
		fixedIn: []string{"2.30.6", "2.31.5", "2.32.4", "2.33.5", "2.34.5", "2.35.5", "2.36.3", "2.37.4", "2.38.1"},
	},
	{
		cve:     "CVE-2024-32002",
		fixedIn: []string{"2.39.4", "2.40.2", "2.41.1", "2.42.2", "2.43.4", "2.44.1", "2.45.1"},
	},
	{
		cve:     "CVE-2025-48384",
		fixedIn: []string{"2.43.7", "2.44.4", "2.45.4", "2.46.4", "2.47.3", "2.48.2", "2.49.1", "2.50.1"},
	},
	{
		cve:     "CVE-2026-111760",
		fixedIn: []string{"2.50.2", "2.51.3", "2.52.1", "2.53.1", "2.54.1", "2.55.1", "2.56.1"},
	},
}

// gitSubmoduleSafe reports whether v, a version parseGitVersion returned,
// carries every fix in gitSubmoduleFixes that reaches goos. A version that is
// not a valid one is never safe.
func gitSubmoduleSafe(v, goos string) bool {
	return gitSubmoduleSafeAgainst(v, goos, gitSubmoduleFixes)
}

// gitSubmoduleSafeAgainst is gitSubmoduleSafe over a given list of fixes, so a
// test can hold a version against some of the rows.
func gitSubmoduleSafeAgainst(v, goos string, fixes []gitSubmoduleFix) bool {
	if !semver.IsValid("v" + v) {
		return false
	}
	for _, fix := range fixes {
		if slices.Contains(fix.notOn, goos) {
			continue
		}
		if !gitHasFix(v, fix.fixedIn) {
			return false
		}
	}
	return true
}

// gitHasFix reports whether v carries a fix released as fixedIn: v is at least
// the listed release of its own minor line, or, with none listed for that
// line, at least the newest listed release. So a line older than every listed
// one never has it (it never got the fix), and a line newer than every listed
// one has it from its first release (it was cut after the fix).
func gitHasFix(v string, fixedIn []string) bool {
	version := "v" + v
	line := semver.MajorMinor(version)
	newest := ""
	for _, release := range fixedIn {
		fixed := "v" + release
		if semver.MajorMinor(fixed) == line {
			return semver.Compare(version, fixed) >= 0
		}
		if newest == "" || semver.Compare(fixed, newest) > 0 {
			newest = fixed
		}
	}
	return newest != "" && semver.Compare(version, newest) >= 0
}

// worktreeGitVersion is this computer's git version as parseGitVersion reads
// it, or false when git is not on PATH or its `--version` line does not parse.
// It is the test seam.
//
// cachedProbeVersion caches the reading per binary (path, mtime, size), so
// nothing is spawned after the first call until git itself changes. A probe
// that never got a fair answer (a cold binary under an antivirus scan) is not
// cached; it reads "" here, which reports nothing this time and is asked again
// next time.
var worktreeGitVersion = func() (string, bool) {
	path, err := exec.LookPath("git")
	if err != nil {
		return "", false
	}
	return parseGitVersion(cachedProbeVersion(path))
}

// worktreeGitFloorGate decides whether a NEW worktree may be created on this
// computer's git (§4.4 step 2, D34). The two creation points call it, the
// ensure's `!wt.Exists` branch and a companion's `worktree add`, and nothing
// else does: listing, removal, eviction and the reuse of an existing worktree
// never read the version.
//
//   - a version that does not parse: no note and no refusal, because an unknown
//     version is never treated as old;
//   - at or above the floor: nothing;
//   - below it, with enforce (the request's `enforceGitFloor`, which
//     terminal-service is to send only under TERMINAL_WORKTREE_GIT_FLOOR=enforce,
//     Not built (T1.14)): policyRefusal(ruleGitTooOld, …). The caller returns
//     it before it creates anything;
//   - below it, without enforce: the note "git_too_old: git <v> is below
//     2.23.0", and the caller creates the worktree as before.
//
// The detail names a version and never a path, because the refusal travels to
// the server.
func worktreeGitFloorGate(enforce bool) (note string, err error) {
	v, ok := worktreeGitVersion()
	if !ok || gitMeetsWorktreeFloor(v) {
		return "", nil
	}
	detail := fmt.Sprintf("git %s is below %s", v, worktreeMinGitVersion)
	if enforce {
		return "", policyRefusal(ruleGitTooOld, detail)
	}
	return ruleGitTooOld + ": " + detail, nil
}

// applyWorktreeGitVerdict sets the git facts of `capabilities.worktree` from
// worktreeGitVersion: gitVersion, gitMeetsFloor and gitSubmoduleSafe when the
// version parses, and none of the three when it does not. The machine-info
// gather calls it after newMachineCapabilities, never inside it: the protocol
// flags are facts about this build and stand before any probe runs, and
// `worktreeBuiltIns` never depends on git. restoreSnapshot is the one flag that
// does, so it is set here.
func applyWorktreeGitVerdict(caps *capabilitiesInfo) {
	if caps == nil || caps.Worktree == nil {
		return
	}
	block := caps.Worktree
	v, ok := worktreeGitVersion()
	block.RestoreSnapshot = ok && gitMeetsWorktreeFloor(v)
	if !ok {
		block.GitVersion, block.GitMeetsFloor, block.GitSubmoduleSafe = "", nil, nil
		return
	}
	meetsFloor := gitMeetsWorktreeFloor(v)
	submoduleSafe := gitSubmoduleSafe(v, currentGOOS())
	block.GitVersion = v
	block.GitMeetsFloor = &meetsFloor
	block.GitSubmoduleSafe = &submoduleSafe
}
