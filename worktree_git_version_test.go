package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"golang.org/x/mod/semver"
)

// pinWorktreeGitVersion makes worktreeGitVersion answer (v, ok) for one test
// and returns how many times it was asked, so a test can prove a path never
// read the version at all.
func pinWorktreeGitVersion(t *testing.T, v string, ok bool) *int {
	t.Helper()
	prev := worktreeGitVersion
	calls := new(int)
	worktreeGitVersion = func() (string, bool) {
		*calls++
		return v, ok
	}
	t.Cleanup(func() { worktreeGitVersion = prev })
	return calls
}

// ─── parseGitVersion ─────────────────────────────────────────────────────────

// The lines `git --version` really prints on the platforms the desktop app
// runs on, and the forks people install.
func TestParseGitVersionReadsWhatGitPrints(t *testing.T) {
	for _, tc := range []struct{ name, raw, want string }{
		{"Git for Windows", "git version 2.47.0.windows.1", "2.47.0"},
		{"Git for Windows, a second build", "git version 2.49.0.windows.2", "2.49.0"},
		{"Apple Git (Xcode)", "git version 2.39.5 (Apple Git-154)", "2.39.5"},
		{"Ubuntu 24.04", "git version 2.43.0", "2.43.0"},
		{"Ubuntu 22.04", "git version 2.34.1", "2.34.1"},
		{"Debian 10", "git version 2.20.1", "2.20.1"},
		{"the VFS for Git fork", "git version 2.50.1.vfs.0.0", "2.50.1"},
		{"a short form: the missing patch is 0", "git version 2.23", "2.23.0"},
		{"a release candidate reads as its release", "git version 2.45.0.rc1", "2.45.0"},
		{"the line as the probe hands it over", "  git version 2.45.2\r\n", "2.45.2"},
		{"a leading zero is rebuilt away", "git version 2.047.00", "2.47.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseGitVersion(tc.raw)
			if !ok || got != tc.want {
				t.Fatalf("parseGitVersion(%q) = %q, %v; want %q", tc.raw, got, ok, tc.want)
			}
			// Always a valid semantic version: x/mod/semver orders an invalid one
			// below every valid one, which would read a current git as old.
			if !semver.IsValid("v" + got) {
				t.Fatalf("parseGitVersion(%q) = %q, which is not a valid semantic version", tc.raw, got)
			}
		})
	}
}

// Anything else is unknown, which reports nothing and refuses nothing.
func TestParseGitVersionRefusesAnythingElse(t *testing.T) {
	for _, raw := range []string{
		"",
		"   ",
		"garbage",
		"git version",
		"git version ",
		"git version abc",
		"git version 2",
		"git version .47.0",
		"version 2.47.0",
		"Git version 2.47.0",
		"hub version 2.14.2",
		"warning: could not read config\ngit version 2.47.0",
		"git version 99999999999999999999.1.0",
	} {
		if got, ok := parseGitVersion(raw); ok {
			t.Errorf("parseGitVersion(%q) = %q, true; want no parse", raw, got)
		}
	}
}

// ─── the floor ───────────────────────────────────────────────────────────────

func TestGitMeetsWorktreeFloor(t *testing.T) {
	for _, tc := range []struct {
		v    string
		want bool
	}{
		{"2.17.1", false}, // Ubuntu 18.04
		{"2.22.5", false},
		{"2.23.0", true}, // the floor itself
		{"2.23.1", true},
		{"2.49.0", true},
		// Semantic, never lexical: as text "2.9.5" sorts after "2.23.0".
		{"2.9.5", false},
		{"2.100.0", true},
		{"3.0.0", true},
	} {
		if got := gitMeetsWorktreeFloor(tc.v); got != tc.want {
			t.Errorf("gitMeetsWorktreeFloor(%q) = %v, want %v", tc.v, got, tc.want)
		}
	}
	// The short form reaches the floor through the parse.
	if v, ok := parseGitVersion("git version 2.23"); !ok || !gitMeetsWorktreeFloor(v) {
		t.Fatalf("git version 2.23 parses to %q, %v; want it at the floor", v, ok)
	}
}

// ─── submodule safety ────────────────────────────────────────────────────────

var everyDesktopOS = []string{"windows", "darwin", "linux"}

// cardSubmoduleFixes are the three rows the build plan's card T1.13 lists,
// taken from gitSubmoduleFixes by CVE rather than transcribed, so the card's
// cases below run against the verified production numbers.
func cardSubmoduleFixes(t *testing.T) []gitSubmoduleFix {
	t.Helper()
	var rows []gitSubmoduleFix
	for _, fix := range gitSubmoduleFixes {
		switch fix.cve {
		case "CVE-2022-39253", "CVE-2024-32002", "CVE-2025-48384":
			rows = append(rows, fix)
		}
	}
	if len(rows) != 3 {
		t.Fatalf("found %d of the card's three rows in gitSubmoduleFixes", len(rows))
	}
	return rows
}

// The card's own cases, held against the card's three rows. Every release
// number in those rows matched git's release notes; the Platforms column did
// not. CVE-2025-48384 is held on Windows too (gitSubmoduleFixes says why), so
// the card's two Windows cases, 2.39.4 and 2.45.1, read false here where the
// card wrote true. Every other case is as the card wrote it.
func TestGitSubmoduleSafeOnTheCardsThreeRows(t *testing.T) {
	rows := cardSubmoduleFixes(t)
	for _, tc := range []struct {
		v    string
		goos []string
		want bool
	}{
		{"2.38.0", everyDesktopOS, false},
		{"2.39.3", everyDesktopOS, false},
		{"2.39.4", []string{"windows"}, false}, // the card: true
		{"2.39.4", []string{"darwin", "linux"}, false},
		{"2.43.6", []string{"linux"}, false},
		{"2.43.7", []string{"linux"}, true},
		{"2.44.4", []string{"darwin"}, true},
		{"2.45.4", []string{"darwin"}, true},
		{"2.46.4", []string{"darwin"}, true},
		{"2.47.3", []string{"darwin"}, true},
		{"2.48.2", []string{"darwin"}, true},
		{"2.49.1", []string{"darwin"}, true},
		{"2.50.0", []string{"linux"}, false},
		{"2.50.1", []string{"linux"}, true},
		{"2.45.1", []string{"windows"}, false}, // the card: true
	} {
		for _, goos := range tc.goos {
			if got := gitSubmoduleSafeAgainst(tc.v, goos, rows); got != tc.want {
				t.Errorf("against the card's rows, %s on %s = %v, want %v", tc.v, goos, got, tc.want)
			}
		}
	}
}

// CVE-2025-48384 is held on Windows as everywhere else. A native Win32 git
// (Git for Windows) cannot create a file name ending in a carriage return, but
// a Cygwin or MSYS2 git found first on a Windows PATH can, and GOOS cannot tell
// the two apart. So against the card's three rows a git with the first two
// fixes and not this one (2.45.1; the 2.45 line has it from 2.45.4) is unsafe
// on every platform, and the release that carries it is safe on every one.
func TestGitSubmoduleSafeHoldsTheCarriageReturnFixOnWindows(t *testing.T) {
	rows := cardSubmoduleFixes(t)
	for _, goos := range everyDesktopOS {
		if gitSubmoduleSafeAgainst("2.45.1", goos, rows) {
			t.Errorf("2.45.1 on %s read as safe against the card's rows; it lacks the CVE-2025-48384 fix", goos)
		}
		if !gitSubmoduleSafeAgainst("2.45.4", goos, rows) {
			t.Errorf("2.45.4 on %s read as unsafe against the card's rows; it carries all three fixes", goos)
		}
	}
}

// Holding CVE-2025-48384 on Windows changes no verdict of the whole table,
// because every release that carries the CVE-2026-111760 fix carries it too.
// Checked over every release from 2.0.0 to 2.60.9 against the table with the
// former Windows exemption put back.
func TestHoldingTheCarriageReturnFixOnWindowsChangesNoVerdict(t *testing.T) {
	exempted := slices.Clone(gitSubmoduleFixes)
	found := false
	for i := range exempted {
		if exempted[i].cve == "CVE-2025-48384" {
			exempted[i].notOn = []string{"windows"}
			found = true
		}
	}
	if !found {
		t.Fatal("CVE-2025-48384 is not in gitSubmoduleFixes")
	}
	for minor := 0; minor <= 60; minor++ {
		for patch := 0; patch <= 9; patch++ {
			v := fmt.Sprintf("2.%d.%d", minor, patch)
			if got, before := gitSubmoduleSafe(v, "windows"), gitSubmoduleSafeAgainst(v, "windows", exempted); got != before {
				t.Errorf("%s on windows = %v; with the Windows exemption it was %v", v, got, before)
			}
		}
	}
}

// The whole table, with CVE-2026-111760 (published 2026-11-10, after the card
// was written): a recursive-clone code execution fixed only in 2.50.2, 2.51.3,
// 2.52.1, 2.53.1, 2.54.1, 2.55.1 and 2.56.1, on every platform. All ten of the
// card's `true` cases read `false` against it; they are the second group below.
func TestGitSubmoduleSafeOnTheWholeTable(t *testing.T) {
	for _, tc := range []struct {
		v    string
		goos []string
		want bool
	}{
		// The fourth row's own boundaries, on every platform.
		{"2.50.1", everyDesktopOS, false},
		{"2.50.2", everyDesktopOS, true},
		{"2.51.2", everyDesktopOS, false},
		{"2.51.3", everyDesktopOS, true},
		{"2.52.0", everyDesktopOS, false},
		{"2.52.1", everyDesktopOS, true},
		{"2.53.0", everyDesktopOS, false},
		{"2.53.1", everyDesktopOS, true},
		{"2.54.0", everyDesktopOS, false},
		{"2.54.1", everyDesktopOS, true},
		{"2.55.0", everyDesktopOS, false},
		{"2.55.1", everyDesktopOS, true},
		{"2.56.0", everyDesktopOS, false},
		{"2.56.1", everyDesktopOS, true},
		// A line cut after the fix has it from its first release.
		{"2.57.0", everyDesktopOS, true},
		{"3.0.0", everyDesktopOS, true},
		// The card's ten `true` cases. The two on Windows (2.39.4, 2.45.1)
		// already lack the CVE-2025-48384 fix; the other eight hold against
		// the card's three rows and fail the fourth.
		{"2.39.4", []string{"windows"}, false},
		{"2.43.7", []string{"linux"}, false},
		{"2.44.4", []string{"darwin"}, false},
		{"2.45.4", []string{"darwin"}, false},
		{"2.46.4", []string{"darwin"}, false},
		{"2.47.3", []string{"darwin"}, false},
		{"2.48.2", []string{"darwin"}, false},
		{"2.49.1", []string{"darwin"}, false},
		{"2.50.1", []string{"linux"}, false},
		{"2.45.1", []string{"windows"}, false},
		// The card's `false` cases stay false.
		{"2.38.0", everyDesktopOS, false},
		{"2.39.3", everyDesktopOS, false},
		{"2.43.6", []string{"linux"}, false},
		{"2.50.0", []string{"linux"}, false},
		// This computer's git when this was written.
		{"2.49.0", everyDesktopOS, false},
	} {
		for _, goos := range tc.goos {
			if got := gitSubmoduleSafe(tc.v, goos); got != tc.want {
				t.Errorf("gitSubmoduleSafe(%s, %s) = %v, want %v", tc.v, goos, got, tc.want)
			}
		}
	}
}

// A platform this build does not know is held to every fix, including one a row
// exempts the known platforms from; and a version that is not one is never
// safe.
func TestGitSubmoduleSafeFailsClosed(t *testing.T) {
	// No row of gitSubmoduleFixes is limited to some platforms today, so the
	// exemption is held against a row of this test's own: one that cannot
	// reach macOS or Linux, the shape a Windows-only vulnerability would take.
	windowsOnly := []gitSubmoduleFix{{
		cve:     "a vulnerability only Windows has",
		notOn:   []string{"darwin", "linux"},
		fixedIn: []string{"2.50.2"},
	}}
	for goos, want := range map[string]bool{"darwin": true, "linux": true, "windows": false, "freebsd": false, "": false} {
		if got := gitSubmoduleSafeAgainst("2.50.1", goos, windowsOnly); got != want {
			t.Errorf("2.50.1 on %q against a row that cannot reach darwin or linux = %v, want %v", goos, got, want)
		}
	}
	if !gitSubmoduleSafe("2.56.1", "freebsd") {
		t.Fatal("2.56.1 carries every fix and should be safe on any platform")
	}
	// An unparsed line, as `git --version` prints it, is not a version either:
	// the verdict is taken only from parseGitVersion's answer.
	for _, v := range []string{"", "garbage", "v2.56.1", "2.56.1.windows.1", "git version 2.56.1"} {
		if gitSubmoduleSafe(v, "linux") {
			t.Errorf("gitSubmoduleSafe(%q) = true; a version that is not one is never safe", v)
		}
	}
}

// The rule every row is read by, checked over the table itself: each listed
// release carries its fix and the patch before it does not; the line below the
// oldest listed one never got it; and the line after the newest listed one has
// it from its first release.
func TestGitHasFixOverEveryRow(t *testing.T) {
	for _, fix := range gitSubmoduleFixes {
		t.Run(fix.cve, func(t *testing.T) {
			if len(fix.fixedIn) == 0 {
				t.Fatal("a row with no release would hold every version to nothing")
			}
			lines := map[string]bool{}
			oldest, newest := "", ""
			for _, release := range fix.fixedIn {
				version := "v" + release
				if !semver.IsValid(version) {
					t.Fatalf("%s is not a valid version", release)
				}
				line := semver.MajorMinor(version)
				if lines[line] {
					t.Fatalf("two releases listed for the %s line; the rule reads only the first", line)
				}
				lines[line] = true
				if oldest == "" || semver.Compare(version, oldest) < 0 {
					oldest = version
				}
				if newest == "" || semver.Compare(version, newest) > 0 {
					newest = version
				}

				if !gitHasFix(release, fix.fixedIn) {
					t.Errorf("%s does not carry the fix it is listed for", release)
				}
				if before := previousPatch(t, release); gitHasFix(before, fix.fixedIn) {
					t.Errorf("%s, the patch before the listed %s, reads as fixed", before, release)
				}
			}
			if below := lineBelow(t, oldest); gitHasFix(below, fix.fixedIn) {
				t.Errorf("%s, on a line older than every listed one, reads as fixed", below)
			}
			if above := nextLine(t, newest); !gitHasFix(above, fix.fixedIn) {
				t.Errorf("%s, on a line cut after the newest listed one, reads as unfixed", above)
			}
		})
	}
}

func splitVersion(t *testing.T, v string) (major, minor, patch int) {
	t.Helper()
	if _, err := fmt.Sscanf(strings.TrimPrefix(v, "v"), "%d.%d.%d", &major, &minor, &patch); err != nil {
		t.Fatalf("%s: %v", v, err)
	}
	return major, minor, patch
}

func previousPatch(t *testing.T, v string) string {
	major, minor, patch := splitVersion(t, v)
	if patch == 0 {
		t.Fatalf("%s is a .0 release; a fix is listed for a maintenance release", v)
	}
	return fmt.Sprintf("%d.%d.%d", major, minor, patch-1)
}

func lineBelow(t *testing.T, v string) string {
	major, minor, _ := splitVersion(t, v)
	return fmt.Sprintf("%d.%d.99", major, minor-1)
}

func nextLine(t *testing.T, v string) string {
	major, minor, _ := splitVersion(t, v)
	return fmt.Sprintf("%d.%d.0", major, minor+1)
}

// ─── the gate ────────────────────────────────────────────────────────────────

func TestWorktreeGitFloorGate(t *testing.T) {
	t.Run("a version that does not parse never refuses", func(t *testing.T) {
		pinWorktreeGitVersion(t, "", false)
		for _, enforce := range []bool{false, true} {
			if note, err := worktreeGitFloorGate(enforce); note != "" || err != nil {
				t.Fatalf("enforce=%v: note %q, err %v; want neither", enforce, note, err)
			}
		}
	})
	t.Run("at the floor nothing is said", func(t *testing.T) {
		pinWorktreeGitVersion(t, worktreeMinGitVersion, true)
		for _, enforce := range []bool{false, true} {
			if note, err := worktreeGitFloorGate(enforce); note != "" || err != nil {
				t.Fatalf("enforce=%v: note %q, err %v; want neither", enforce, note, err)
			}
		}
	})
	t.Run("below it, enforce refuses with the rule", func(t *testing.T) {
		pinWorktreeGitVersion(t, "2.20.0", true)
		note, err := worktreeGitFloorGate(true)
		if note != "" || worktreePolicyRuleOf(err) != ruleGitTooOld {
			t.Fatalf("note %q, err %v; want a %s refusal", note, err, ruleGitTooOld)
		}
		var pe *worktreePolicyError
		if !errors.As(err, &pe) || pe.Detail == "" {
			t.Fatalf("err = %#v; a refusal the server acts on carries a detail", err)
		}
	})
	t.Run("below it, without enforce, a note", func(t *testing.T) {
		pinWorktreeGitVersion(t, "2.20.0", true)
		note, err := worktreeGitFloorGate(false)
		if err != nil || !strings.HasPrefix(note, ruleGitTooOld+": ") {
			t.Fatalf("note %q, err %v; want a %s note and no refusal", note, err, ruleGitTooOld)
		}
	})
}

// Contract pin. The literals ARE the assertion here, as for the other worktree
// vocabulary: the floor is shared-constants WORKTREE_MIN_GIT_VERSION (T1.1);
// the rule word is persisted, and until T4.1 declares it as
// WORKTREE_ENSURE_REFUSAL_RULES.GIT_TOO_OLD (Not built (T4.1)) this test and
// ruleGitTooOld are its only definition, which T4.1 copies exactly;
// terminal-service is to read it from the parentheses of the refusal's text
// with T4.6's named-refusal pattern (Not built (T4.6)); and the note is the
// card's text. Renaming any of them is a contract change.
func TestWorktreeGitFloorContract(t *testing.T) {
	if worktreeMinGitVersion != "2.23.0" {
		t.Fatalf("worktreeMinGitVersion = %q, want shared-constants WORKTREE_MIN_GIT_VERSION 2.23.0", worktreeMinGitVersion)
	}
	if ruleGitTooOld != "git_too_old" {
		t.Fatalf("ruleGitTooOld = %q, want git_too_old", ruleGitTooOld)
	}
	pinWorktreeGitVersion(t, "2.20.0", true)
	if note, _ := worktreeGitFloorGate(false); note != "git_too_old: git 2.20.0 is below 2.23.0" {
		t.Fatalf("note = %q", note)
	}
	if _, err := worktreeGitFloorGate(true); err == nil || err.Error() != "path policy refused (git_too_old): git 2.20.0 is below 2.23.0" {
		t.Fatalf("refusal = %v", err)
	}
}

// The seam's real body reads the same `git --version` line the gather reports
// as systemInfo.tools.git, so the reported gitVersion is the version in that
// line (the card's Accepted when), and the capability block carries it.
func TestWorktreeGitVersionReadsTheGitOnPath(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH")
	}
	raw := probeVersion("git", "--version")
	want, ok := parseGitVersion(raw)
	if !ok {
		t.Fatalf("this computer's `git --version` (%q) does not parse", raw)
	}
	got, gotOK := worktreeGitVersion()
	if !gotOK || got != want {
		t.Fatalf("worktreeGitVersion() = %q, %v; want %q, read from %q", got, gotOK, want, raw)
	}

	caps := newMachineCapabilities()
	applyWorktreeGitVerdict(caps)
	block := caps.Worktree
	if block.GitVersion != want || block.GitMeetsFloor == nil || block.GitSubmoduleSafe == nil {
		t.Fatalf("capabilities.worktree = %+v, want this computer's %s with both verdicts", *block, want)
	}
	reported, err := json.Marshal(block)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	t.Logf("%q reports capabilities.worktree %s", raw, reported)
}
