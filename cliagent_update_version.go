// cliagent_update_version.go — the version rule of the signed `__cli_update__`
// command. It mirrors shared-constants parallelRuns/cliVersions.js
// (isExactCliVersion, parseCliVersion, compareCliVersions): the server and this
// app must agree on what a version is, because the text becomes part of an
// install command here.

package main

import (
	"regexp"
	"strconv"
	"strings"
)

const cliVersionPattern = `\d{1,6}\.\d{1,6}\.\d{1,6}(?:-[0-9A-Za-z][0-9A-Za-z.]{0,40})?`

var (
	exactCLIVersionRe = regexp.MustCompile(`^` + cliVersionPattern + `$`)
	cliVersionAtRe    = regexp.MustCompile(`^v?(` + cliVersionPattern + `)`)
	cliVersionRunRe   = regexp.MustCompile(`\d+|\D+`)
)

// cliVersionTextMax bounds how much of a CLI's own version line is searched.
const cliVersionTextMax = 512

// isExactCLIVersion reports whether value is one version and nothing else: no
// range, tag, path, option or shell text can pass.
func isExactCLIVersion(value string) bool { return exactCLIVersionRe.MatchString(value) }

// cliVersionIn returns the version inside what a CLI prints about itself, or
// "". The shared rule wants no version character on either side of the match,
// which RE2 cannot say (it has no lookahead), so both sides are checked here.
func cliVersionIn(text string) string {
	if len(text) > cliVersionTextMax {
		text = text[:cliVersionTextMax]
	}
	for i := 0; i < len(text); i++ {
		if i > 0 && (isVersionWordByte(text[i-1]) || text[i-1] == '.') {
			continue
		}
		m := cliVersionAtRe.FindStringSubmatchIndex(text[i:])
		if m == nil {
			continue
		}
		if end := i + m[1]; end < len(text) &&
			(isVersionWordByte(text[end]) || text[end] == '.' || text[end] == '-') {
			continue
		}
		return text[i+m[2] : i+m[3]]
	}
	return ""
}

func isVersionWordByte(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// compareCLIVersions orders two exact versions: the three numbers decide, then
// the suffix, whose own numbers compare as numbers ("R9" before "R11"). A
// version without a suffix is newer than the same one with it.
func compareCLIVersions(a, b string) int {
	coreA, suffixA, _ := strings.Cut(a, "-")
	coreB, suffixB, _ := strings.Cut(b, "-")
	partsA, partsB := strings.Split(coreA, "."), strings.Split(coreB, ".")
	for i := 0; i < len(partsA) && i < len(partsB); i++ {
		if c := compareVersionNumbers(partsA[i], partsB[i]); c != 0 {
			return c
		}
	}
	switch {
	case suffixA == suffixB:
		return 0
	case suffixA == "":
		return 1
	case suffixB == "":
		return -1
	}
	runsA := cliVersionRunRe.FindAllString(strings.ToLower(suffixA), -1)
	runsB := cliVersionRunRe.FindAllString(strings.ToLower(suffixB), -1)
	for i := 0; i < len(runsA) && i < len(runsB); i++ {
		if c := compareVersionNumbers(runsA[i], runsB[i]); c != 0 {
			return c
		}
	}
	if len(runsA) != len(runsB) {
		if len(runsA) < len(runsB) {
			return -1
		}
		return 1
	}
	// Equal but for letter case or leading zeros: still two versions.
	return strings.Compare(suffixA, suffixB)
}

// compareVersionNumbers compares as numbers when both are, else as text.
func compareVersionNumbers(a, b string) int {
	na, errA := strconv.ParseUint(a, 10, 64)
	nb, errB := strconv.ParseUint(b, 10, 64)
	if errA != nil || errB != nil {
		return strings.Compare(a, b)
	}
	switch {
	case na < nb:
		return -1
	case na > nb:
		return 1
	}
	return 0
}
