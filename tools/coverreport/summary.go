package main

import (
	"fmt"
	"io"
	"sort"
	"strings"
)

// The report's caps, the same as shared-constants' scripts/coverage-report.mjs.
const (
	// maxNotices: GitHub shows at most 10 notice annotations per step.
	maxNotices = 10
	// maxSummaryRanges bounds the changed-line list in the summary.
	maxSummaryRanges = 200
	// lowestFilesInline is how many of the least-covered files the inline
	// table shows next to the changed files.
	lowestFilesInline = 25
	// maxFuncListingBytes bounds the -func listing in the summary. GitHub
	// drops a step summary over 1 MiB whole; the full listing is in the
	// artifact either way.
	maxFuncListingBytes = 400 * 1024
)

// uncoveredRange is a run of consecutive changed lines no test executed.
type uncoveredRange struct {
	path string
	lineRange
}

// report is everything the summary and notices are built from.
type report struct {
	platform string // e.g. linux/amd64
	files    []fileCoverage
	// testsPassed is false when the test step did not succeed: the figures
	// are then incomplete and the changed-line list is left out.
	testsPassed bool
	// diffed is true when changed lines were computed against a base.
	diffed    bool
	base      string
	changed   changedLines
	uncovered []uncoveredRange
	// platformOnly lists tracked non-test Go files this platform does not
	// build, so the profile cannot measure them.
	platformOnly []string
	funcListing  string
}

// findUncovered returns the changed lines that sit in a block no test ran,
// grouped into ranges of consecutive lines. A line counts as executed when any
// executed block touches it (a line holding both an executed `if x {` and the
// start of its unexecuted body is not flagged). A changed line that no block
// touches is not code (a comment, a declaration, a blank line) and is skipped.
func findUncovered(blocks map[string][]block, changed changedLines) []uncoveredRange {
	var out []uncoveredRange
	paths := make([]string, 0, len(changed))
	for p := range changed {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, path := range paths {
		bs := blocks[path]
		if len(bs) == 0 {
			continue
		}
		var cur *uncoveredRange
		for _, rg := range changed[path] {
			for line := rg.start; line <= rg.end; line++ {
				if !lineUncovered(bs, line) {
					cur = nil
					continue
				}
				if cur != nil && cur.end == line-1 {
					cur.end = line
					continue
				}
				out = append(out, uncoveredRange{path: path, lineRange: lineRange{line, line}})
				cur = &out[len(out)-1]
			}
		}
	}
	return out
}

func lineUncovered(bs []block, line int) bool {
	zero := false
	for _, b := range bs {
		if b.startLine > line {
			break // sorted by start line
		}
		if line > b.endLine {
			continue
		}
		if b.count > 0 {
			return false
		}
		zero = true
	}
	return zero
}

// writeNotices prints at most maxNotices ::notice workflow commands, one per
// uncovered range, so GitHub marks them on the pull request.
func writeNotices(w io.Writer, rs []uncoveredRange) {
	for i, r := range rs {
		if i == maxNotices {
			break
		}
		fmt.Fprintf(w, "::notice file=%s,line=%d,endLine=%d::%s\n",
			escapeProperty(r.path), r.start, r.end, escapeData("Not executed by any test"))
	}
}

// escapeData and escapeProperty follow GitHub's workflow-command syntax
// (@actions/core's command.ts): a message escapes %, \r and \n; a property
// value also escapes : and ,.
func escapeData(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
}

func escapeProperty(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C").Replace(s)
}

// writeSummary writes the markdown job summary.
func writeSummary(w io.Writer, r *report) {
	executed, stmts := total(r.files)
	fmt.Fprintf(w, "## Go test coverage (%s)\n\n", r.platform)
	fmt.Fprintf(w, "**Total: %.1f%%** of statements (%d of %d) in %d files.\n\n",
		percent(executed, stmts), executed, stmts, len(r.files))
	if !r.testsPassed {
		fmt.Fprintf(w, "> [!WARNING]\n> The test step did not pass, so these figures are incomplete: a package whose tests "+
			"failed or timed out may be missing or under-counted. Changed lines are not listed.\n\n")
	}
	fmt.Fprintf(w, "This report describes coverage only; there is no threshold and a low figure never fails it. "+
		"Files only built on other platforms are not measured here.\n\n")

	changedFiles := map[string]bool{}
	for p := range r.changed {
		changedFiles[p] = true
	}
	if r.testsPassed && r.diffed {
		writeChanged(w, r, changedFiles)
	}
	writeFileTables(w, r.files, changedFiles)
	writePlatformOnly(w, r)
	writeFuncListing(w, r.funcListing)
}

func writeChanged(w io.Writer, r *report, changedFiles map[string]bool) {
	fmt.Fprintf(w, "### Changed lines no test executes (against `%s`)\n\n", r.base)
	if len(r.uncovered) == 0 {
		fmt.Fprintf(w, "Every changed Go line measured on %s is executed by at least one test.\n\n", r.platform)
	} else {
		files := map[string]bool{}
		for _, u := range r.uncovered {
			files[u.path] = true
		}
		fmt.Fprintf(w, "%d ranges in %d files:\n\n", len(r.uncovered), len(files))
		for i, u := range r.uncovered {
			if i == maxSummaryRanges {
				fmt.Fprintf(w, "- …and %d more\n", len(r.uncovered)-maxSummaryRanges)
				break
			}
			if u.start == u.end {
				fmt.Fprintf(w, "- `%s` line %d\n", u.path, u.start)
			} else {
				fmt.Fprintf(w, "- `%s` lines %d–%d\n", u.path, u.start, u.end)
			}
		}
		fmt.Fprintln(w)
	}
	var notMeasured []string
	for _, p := range r.platformOnly {
		if changedFiles[p] {
			notMeasured = append(notMeasured, p)
		}
	}
	if len(notMeasured) > 0 {
		fmt.Fprintf(w, "Changed files not built on %s, so not measured here:\n\n", r.platform)
		for _, p := range notMeasured {
			fmt.Fprintf(w, "- `%s`\n", p)
		}
		fmt.Fprintln(w)
	}
}

// writeFileTables writes the inline table (changed files plus the 25 least
// covered, lowest first) and every file in a collapsed table.
func writeFileTables(w io.Writer, files []fileCoverage, changedFiles map[string]bool) {
	sorted := append([]fileCoverage(nil), files...)
	sort.SliceStable(sorted, func(i, j int) bool {
		pi, pj := sorted[i].percent(), sorted[j].percent()
		if pi != pj {
			return pi < pj
		}
		return sorted[i].path < sorted[j].path
	})
	var inline []fileCoverage
	for i, f := range sorted {
		if i < lowestFilesInline || changedFiles[f.path] {
			inline = append(inline, f)
		}
	}
	fmt.Fprintf(w, "### Files\n\nChanged files and the %d least covered, lowest first.\n\n", lowestFilesInline)
	writeTable(w, inline, changedFiles)
	fmt.Fprintf(w, "<details><summary>All %d files</summary>\n\n", len(sorted))
	writeTable(w, sorted, changedFiles)
	fmt.Fprintf(w, "</details>\n\n")
}

func writeTable(w io.Writer, files []fileCoverage, changedFiles map[string]bool) {
	fmt.Fprintf(w, "| File | Coverage | Statements |\n|---|---:|---:|\n")
	for _, f := range files {
		mark := ""
		if changedFiles[f.path] {
			mark = " (changed)"
		}
		fmt.Fprintf(w, "| `%s`%s | %.1f%% | %d / %d |\n",
			strings.ReplaceAll(f.path, "|", `\|`), mark, f.percent(), f.executed, f.stmts)
	}
	fmt.Fprintln(w)
}

func writePlatformOnly(w io.Writer, r *report) {
	if len(r.platformOnly) == 0 {
		return
	}
	fmt.Fprintf(w, "### Not measured on %s\n\n", r.platform)
	fmt.Fprintf(w, "<details><summary>%d files built only on other platforms</summary>\n\n", len(r.platformOnly))
	for _, p := range r.platformOnly {
		fmt.Fprintf(w, "- `%s`\n", p)
	}
	fmt.Fprintf(w, "\n</details>\n\n")
}

func writeFuncListing(w io.Writer, listing string) {
	note := ""
	if len(listing) > maxFuncListingBytes {
		cut := strings.LastIndexByte(listing[:maxFuncListingBytes], '\n') + 1
		listing = listing[:cut]
		note = "\n…truncated; the full listing is coverage-func.txt in the `coverage` artifact.\n"
	}
	fmt.Fprintf(w, "<details><summary><code>go tool cover -func</code></summary>\n\n~~~text\n%s", listing)
	if !strings.HasSuffix(listing, "\n") {
		fmt.Fprintln(w)
	}
	fmt.Fprintf(w, "~~~\n%s\n</details>\n", note)
}
