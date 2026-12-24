package main

import (
	"bytes"
	"fmt"
	"go/build"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// blocks for a.go: lines 1-2 executed, 3-5 not, line 5 shared with an
// executed block, line 6 not code.
func sampleBlocks() map[string][]block {
	return map[string][]block{"a.go": {
		{startLine: 1, startCol: 1, endLine: 2, endCol: 5, numStmts: 2, count: 1},
		{startLine: 3, startCol: 1, endLine: 5, endCol: 2, numStmts: 2, count: 0},
		{startLine: 5, startCol: 3, endLine: 5, endCol: 9, numStmts: 1, count: 4},
		{startLine: 7, startCol: 1, endLine: 8, endCol: 2, numStmts: 1, count: 0},
	}}
}

func TestFindUncovered(t *testing.T) {
	changed := changedLines{
		"a.go":       {{1, 8}},
		"other.go":   {{1, 3}}, // not in the profile
		"x_linux.go": {{1, 1}},
	}
	got := findUncovered(sampleBlocks(), changed)
	want := []uncoveredRange{
		{"a.go", lineRange{3, 4}}, // 5 is touched by an executed block
		{"a.go", lineRange{7, 8}}, // 6 is not code and breaks the range
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestFindUncoveredSkipsCoveredAndComments(t *testing.T) {
	if got := findUncovered(sampleBlocks(), changedLines{"a.go": {{1, 2}, {6, 6}}}); len(got) != 0 {
		t.Fatalf("covered line and comment line listed: %v", got)
	}
}

func manyRanges(n int) []uncoveredRange {
	var rs []uncoveredRange
	for i := 0; i < n; i++ {
		rs = append(rs, uncoveredRange{"a.go", lineRange{i * 10, i*10 + 1}})
	}
	return rs
}

func TestNoticesCapAndFormat(t *testing.T) {
	var buf bytes.Buffer
	writeNotices(&buf, manyRanges(15))
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != maxNotices {
		t.Fatalf("got %d notices, want %d", len(lines), maxNotices)
	}
	if lines[1] != "::notice file=a.go,line=10,endLine=11::Not executed by any test" {
		t.Fatalf("notice = %q", lines[1])
	}

	buf.Reset()
	writeNotices(&buf, []uncoveredRange{{"we,ird:%\n.go", lineRange{1, 1}}})
	if want := "::notice file=we%2Cird%3A%25%0A.go,line=1,endLine=1::Not executed by any test\n"; buf.String() != want {
		t.Fatalf("escaped notice = %q, want %q", buf.String(), want)
	}
}

func TestSummaryRangeCap(t *testing.T) {
	r := &report{platform: "linux/amd64", testsPassed: true, diffed: true, base: "HEAD^1",
		changed: changedLines{"a.go": {{0, 9999}}}, uncovered: manyRanges(maxSummaryRanges + 7)}
	var buf bytes.Buffer
	writeSummary(&buf, r)
	s := buf.String()
	if n := strings.Count(s, "\n- `a.go` lines "); n != maxSummaryRanges {
		t.Fatalf("listed %d ranges, want %d", n, maxSummaryRanges)
	}
	if !strings.Contains(s, "…and 7 more") {
		t.Fatalf("summary does not say how many more:\n%s", s)
	}
	if !strings.Contains(s, fmt.Sprintf("%d ranges in 1 files", maxSummaryRanges+7)) {
		t.Fatal("summary does not give the full range count")
	}
}

func TestSummaryFileTables(t *testing.T) {
	var files []fileCoverage
	for i := 0; i < 40; i++ {
		// f00.go is the least covered, f39.go the most.
		files = append(files, fileCoverage{path: fmt.Sprintf("f%02d.go", i), stmts: 100, executed: i})
	}
	r := &report{platform: "linux/amd64", files: files, testsPassed: true, diffed: true, base: "HEAD^1",
		changed: changedLines{"f35.go": {{1, 1}}}}
	var buf bytes.Buffer
	writeSummary(&buf, r)
	s := buf.String()
	inline, all, ok := strings.Cut(s, "<details><summary>All 40 files</summary>")
	if !ok {
		t.Fatalf("no full table:\n%s", s)
	}
	_, inline, _ = strings.Cut(inline, "### Files")
	if n := strings.Count(inline, "| `f"); n != lowestFilesInline+1 {
		t.Fatalf("inline table has %d rows, want %d", n, lowestFilesInline+1)
	}
	if !strings.Contains(inline, "`f35.go` (changed)") || !strings.Contains(inline, "`f24.go`") ||
		strings.Contains(inline, "`f25.go`") {
		t.Fatalf("inline table should hold f00-f24 and changed f35:\n%s", inline)
	}
	if strings.Index(inline, "`f00.go`") > strings.Index(inline, "`f01.go`") {
		t.Fatal("inline table is not lowest first")
	}
	all, _, _ = strings.Cut(all, "</details>")
	if n := strings.Count(all, "| `f"); n != 40 {
		t.Fatalf("full table has %d rows, want 40", n)
	}
}

func TestSummaryFailedTests(t *testing.T) {
	r := &report{platform: "linux/amd64", files: []fileCoverage{{"a.go", 10, 5}}, testsPassed: false, base: "HEAD^1"}
	var buf bytes.Buffer
	writeSummary(&buf, r)
	s := buf.String()
	if !strings.Contains(s, "incomplete") {
		t.Fatalf("figures not marked incomplete:\n%s", s)
	}
	if strings.Contains(s, "Changed lines no test executes") {
		t.Fatalf("changed lines listed after a failure:\n%s", s)
	}
	if !strings.Contains(s, "**Total: 50.0%**") {
		t.Fatalf("total missing:\n%s", s)
	}
}

func TestSummaryFuncListingTruncated(t *testing.T) {
	listing := strings.Repeat("x.go:1:\tF\t100.0%\n", maxFuncListingBytes/10)
	var buf bytes.Buffer
	writeFuncListing(&buf, listing)
	if buf.Len() > maxFuncListingBytes+1024 {
		t.Fatalf("listing is %d bytes", buf.Len())
	}
	if !strings.Contains(buf.String(), "truncated") {
		t.Fatal("truncation not noted")
	}
}

// A changed _windows.go file is reported as not measured on this platform,
// not as uncovered.
func TestChangedPlatformOnlyFile(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("agent_windows.go", "package main\n")
	write("agent_linux.go", "package main\n")
	write("tray.go", "//go:build !linux\n\npackage main\n")
	write("agent.go", "package main\n")
	write("agent_windows_test.go", "package main\n")
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH = "linux", "amd64"
	only, err := filterPlatformOnly(dir, []string{
		"agent_windows.go", "agent_linux.go", "tray.go", "agent.go", "agent_windows_test.go",
		"testdata/fixture/x_windows.go",
	}, ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(only) != "[agent_windows.go tray.go]" {
		t.Fatalf("platform-only = %v", only)
	}

	changed := changedLines{"agent_windows.go": {{1, 1}}}
	r := &report{platform: "linux/amd64", files: []fileCoverage{{"agent.go", 1, 1}}, testsPassed: true,
		diffed: true, base: "HEAD^1", changed: changed, platformOnly: only,
		uncovered: findUncovered(map[string][]block{"agent.go": {{1, 1, 1, 2, 1, 1}}}, changed)}
	if len(r.uncovered) != 0 {
		t.Fatalf("platform-only file reported uncovered: %v", r.uncovered)
	}
	var buf bytes.Buffer
	writeSummary(&buf, r)
	s := buf.String()
	if !strings.Contains(s, "Changed files not built on linux/amd64, so not measured here:\n\n- `agent_windows.go`") {
		t.Fatalf("changed platform-only file not called out:\n%s", s)
	}
	if !strings.Contains(s, "Every changed Go line measured on linux/amd64 is executed") {
		t.Fatalf("summary:\n%s", s)
	}
}

// gitRun runs git in dir with a fixed identity and no signing.
func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{
		"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false",
		"-c", "core.autocrlf=false",
	}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func readFixtureProfile(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(fixtureDir, "cover.out"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// End to end: a pull request that adds the fixture's source. Uncovered's
// body and Partial's negative branch are reported; Partial's `if` line is
// not, because an executed block also touches it.
func TestRunEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	copyFile := func(name string) {
		data, err := os.ReadFile(filepath.Join(fixtureDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	copyFile("go.mod")
	gitRun(t, dir, "init", "-q")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-q", "--no-verify", "-m", "base")
	copyFile("fixture.go")
	copyFile("cover.out")
	if err := os.WriteFile(filepath.Join(dir, "fixture_windows.go"), []byte("package coverfixture\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", "fixture.go", "fixture_windows.go")
	gitRun(t, dir, "commit", "-q", "--no-verify", "-m", "change")

	summaryPath := filepath.Join(dir, "summary.md")
	env := map[string]string{
		"COVER_PROFILE":       "cover.out",
		"COVERAGE_BASE":       "HEAD^1",
		"TEST_OUTCOME":        "success",
		"GITHUB_STEP_SUMMARY": summaryPath,
	}
	var stdout bytes.Buffer
	getenv := func(k string) string { return env[k] }
	if err := run(dir, nil, getenv, &stdout); err != nil {
		t.Fatal(err)
	}
	wantNotices := "::notice file=fixture.go,line=12,endLine=15::Not executed by any test\n" +
		"::notice file=fixture.go,line=20,endLine=22::Not executed by any test\n"
	if stdout.String() != wantNotices {
		t.Fatalf("notices:\n%s\nwant:\n%s", stdout.String(), wantNotices)
	}
	summary, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatal(err)
	}
	s := string(summary)
	for _, want := range []string{"**Total: 50.0%**", "- `fixture.go` lines 12–15", "- `fixture.go` lines 20–22",
		"total:", "Uncovered"} {
		if !strings.Contains(s, want) {
			t.Fatalf("summary lacks %q:\n%s", want, s)
		}
	}
	if build.Default.GOOS != "windows" && !strings.Contains(s, "- `fixture_windows.go`") {
		t.Fatalf("summary does not call out fixture_windows.go:\n%s", s)
	}
	listing, err := os.ReadFile(filepath.Join(dir, funcListFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(listing), "total:") {
		t.Fatalf("%s:\n%s", funcListFile, listing)
	}
	if _, err := os.Stat(filepath.Join(dir, defaultProfile)); err == nil {
		t.Fatalf("a run on one profile wrote %s", defaultProfile)
	}

	// The same profile as two shards' halves, given as arguments: the same
	// report, from a combined coverage.out.
	mode, blocks, _ := strings.Cut(readFixtureProfile(t), "\n")
	lines := strings.SplitAfter(strings.TrimSuffix(blocks, "\n"), "\n")
	for i, half := range [][]string{lines[:len(lines)/2], lines[len(lines)/2:]} {
		content := mode + "\n" + strings.Join(half, "")
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("part-%d.out", i+1)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	delete(env, "COVER_PROFILE")
	env["GITHUB_STEP_SUMMARY"] = filepath.Join(dir, "summary-parts.md")
	stdout.Reset()
	if err := run(dir, []string{"part-1.out", "part-2.out"}, getenv, &stdout); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != wantNotices {
		t.Fatalf("two profiles, notices:\n%s\nwant:\n%s", stdout.String(), wantNotices)
	}
	fromParts, err := os.ReadFile(env["GITHUB_STEP_SUMMARY"])
	if err != nil {
		t.Fatal(err)
	}
	if string(fromParts) != s {
		t.Fatalf("two profiles, summary:\n%s\nwant:\n%s", fromParts, s)
	}
	if _, err := os.Stat(filepath.Join(dir, defaultProfile)); err != nil {
		t.Fatalf("no combined profile: %v", err)
	}
}

func TestRunMissingProfile(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{"TEST_OUTCOME": "failure"}
	var stdout bytes.Buffer
	if err := run(dir, nil, func(k string) string { return env[k] }, &stdout); err == nil {
		t.Fatal("missing profile: want an error")
	}
	s := stdout.String()
	if !strings.Contains(s, "**No coverage result.**") || !strings.Contains(s, "did not finish successfully") {
		t.Fatalf("summary does not explain the missing profile:\n%s", s)
	}
	if strings.Contains(s, "Total:") {
		t.Fatalf("summary reports a figure without a profile:\n%s", s)
	}
}

// A failure after the profile is read still leaves a summary that says there
// is no report, not an empty one.
func TestRunLaterFailureExplained(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, defaultProfile), []byte("mode: atomic\nexample.com/other/a.go:1.1,2.2 1 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	err := run(dir, nil, func(k string) string {
		if k == "TEST_OUTCOME" {
			return "success"
		}
		return ""
	}, &stdout)
	if err == nil {
		t.Fatal("profile outside the module: want an error")
	}
	if s := stdout.String(); !strings.Contains(s, "**No coverage report.**") || !strings.Contains(s, "not in module") {
		t.Fatalf("summary does not explain the failure:\n%s", s)
	}
}
