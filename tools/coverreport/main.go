// Command coverreport reports a Go coverage profile in a CI job: the total
// statement coverage, a per-file table and the `go tool cover -func` listing in
// the job summary, and, on a pull request, the changed Go lines no test
// executes, the first 10 of them as notice annotations.
//
// It only describes coverage. It never judges it: there is no threshold, and
// the exit status is 0 whatever the figure is. It fails only when there is no
// profile to read (missing, empty or malformed), so that an empty report is
// never taken to mean "nothing is untested". The same rules as shared-constants'
// scripts/coverage-report.mjs.
//
// Run from the module root, after `go test -coverprofile`. Its arguments are
// the profiles of a suite that ran in several jobs: they are combined into
// coverage.out, where a statement counts as executed when any of them ran it.
// Its other inputs are environment variables:
//
//   - COVER_PROFILE: the one profile to read when no argument is given,
//     default coverage.out;
//   - COVERAGE_BASE: the git revision changed lines are diffed against; unset
//     reports totals only;
//   - TEST_OUTCOME: the test step's outcome; anything but "success" labels the
//     figures incomplete and leaves out the changed lines;
//   - GITHUB_STEP_SUMMARY: the file the summary is appended to; unset prints
//     it to stdout.
//
// It writes the -func listing to coverage-func.txt.
//
//	COVERAGE_BASE=HEAD^1 TEST_OUTCOME=success go run ./tools/coverreport [profile ...]
package main

import (
	"bytes"
	"errors"
	"fmt"
	"go/build"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	defaultProfile = "coverage.out"
	funcListFile   = "coverage-func.txt"
)

func main() {
	if err := run(".", os.Args[1:], os.Getenv, os.Stdout); err != nil {
		fmt.Fprintf(os.Stdout, "::error::%s\n", escapeData("coverreport: "+err.Error()))
		os.Exit(1)
	}
}

// run builds the report for the module in dir from the profiles named, or
// from COVER_PROFILE's with none. Its error means there is no coverage result
// to show; the summary then says why.
func run(dir string, profiles []string, getenv func(string) string, stdout io.Writer) (err error) {
	inDir := func(path string) string {
		if filepath.IsAbs(path) {
			return path
		}
		return filepath.Join(dir, path)
	}
	combine := len(profiles) > 0
	if !combine {
		profile := getenv("COVER_PROFILE")
		if profile == "" {
			profile = defaultProfile
		}
		profiles = []string{profile}
	}
	paths := make([]string, len(profiles))
	for i, profile := range profiles {
		paths[i] = inDir(profile)
	}
	testsPassed := getenv("TEST_OUTCOME") == "success"
	base := getenv("COVERAGE_BASE")
	platform := runtime.GOOS + "/" + runtime.GOARCH

	summary, closeSummary, err := openSummary(getenv("GITHUB_STEP_SUMMARY"), stdout)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := closeSummary(); err == nil {
			err = cerr
		}
	}()

	p, err := readProfiles(paths)
	if err != nil {
		writeNoProfile(summary, platform, paths, testsPassed, err)
		return fmt.Errorf("no coverage result: %w", err)
	}
	// Any later failure (go tool cover, git) also leaves no report; say so in
	// the summary rather than leave it empty.
	defer func() {
		if err != nil {
			fmt.Fprintf(summary, "## Go test coverage (%s)\n\n**No coverage report.** %s\n", platform, err)
		}
	}()
	module, err := readModulePath(filepath.Join(dir, "go.mod"))
	if err != nil {
		return err
	}
	// go tool cover reads one file and refuses a second mode: line, so it
	// gets the combined profile. Written before relativize: it resolves the
	// import paths itself.
	profilePath := paths[0]
	if combine {
		profilePath = inDir(defaultProfile)
		if err := p.writeFile(profilePath); err != nil {
			return err
		}
	}
	if err := p.relativize(module); err != nil {
		return err
	}

	listing, err := coverFunc(dir, profilePath)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, funcListFile), []byte(listing), 0o644); err != nil {
		return err
	}

	platformOnly, err := platformOnlyFiles(dir)
	if err != nil {
		return err
	}

	r := &report{
		platform:     platform,
		files:        p.files(),
		testsPassed:  testsPassed,
		base:         base,
		platformOnly: platformOnly,
		funcListing:  listing,
	}
	if base != "" && testsPassed {
		changed, err := gitChangedLines(dir, base)
		if err != nil {
			return err
		}
		r.diffed = true
		r.changed = changed
		r.uncovered = findUncovered(p.blocks, changed)
	}
	writeSummary(summary, r)
	if r.diffed {
		writeNotices(stdout, r.uncovered)
	}
	return nil
}

// openSummary appends to the step summary file, or writes to stdout without
// one.
func openSummary(path string, stdout io.Writer) (io.Writer, func() error, error) {
	if path == "" {
		return stdout, func() error { return nil }, nil
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, nil, err
	}
	return f, f.Close, nil
}

// writeNoProfile explains a missing profile so the summary is not read as a
// coverage result. A test binary killed by -timeout or a panic writes none.
func writeNoProfile(w io.Writer, platform string, paths []string, testsPassed bool, cause error) {
	fmt.Fprintf(w, "## Go test coverage (%s)\n\n", platform)
	fmt.Fprintf(w, "**No coverage result.** No usable profile in `%s`: %s.\n\n", strings.Join(paths, "`, `"), cause)
	if !testsPassed {
		fmt.Fprintf(w, "The test step did not finish successfully, so it wrote no usable profile. "+
			"This is not a coverage figure; see the test step for the failure.\n")
	}
}

// coverFunc returns `go tool cover -func` over the profile, run in dir so the
// tool resolves the module's import paths and reads its source.
func coverFunc(dir, profilePath string) (string, error) {
	abs, err := filepath.Abs(profilePath)
	if err != nil {
		return "", err
	}
	cmd := exec.Command("go", "tool", "cover", "-func="+abs)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("go tool cover -func: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// platformOnlyFiles lists the tracked non-test Go files that this platform's
// build skips, by file name suffix (_windows.go) or //go:build line, so the
// profile cannot measure them. Files under testdata belong to fixtures, not
// to the module, and are left out.
func platformOnlyFiles(dir string) ([]string, error) {
	cmd := exec.Command("git", "-c", "core.quotePath=false", "ls-files", "-z", "--", "*.go")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}
	return filterPlatformOnly(dir, strings.Split(string(out), "\x00"), build.Default)
}

func filterPlatformOnly(dir string, files []string, ctx build.Context) ([]string, error) {
	var only []string
	for _, f := range files {
		if f == "" || !isMeasurableGo(f) || inTestdata(f) {
			continue
		}
		match, err := ctx.MatchFile(filepath.Join(dir, filepath.FromSlash(path.Dir(f))), path.Base(f))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue // deleted in the working tree
			}
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		if !match {
			only = append(only, f)
		}
	}
	return only, nil
}

func inTestdata(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "testdata" {
			return true
		}
	}
	return false
}
