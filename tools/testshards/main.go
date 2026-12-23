// Command testshards runs a package's test suite as several processes, each
// over a contiguous, duration-balanced share of the tests, and ends inside a
// ceiling.
//
// The desktop app's suite runs strictly one test at a time: most tests swap
// package globals or call t.Setenv, so they cannot share a process. Serially
// it takes about two thirds of the 20-minute validation ceiling on Windows, so
// a busier computer pushes it over, and the outer ceiling then kills it before
// Go names the test that was running. testshards compiles the test binary
// once and runs it as N processes, each with:
//
//   - its own TEMP/TMP/TMPDIR under a run folder made for this run (<run>/<i>/t
//     for shard i), so each
//     process makes its own sandbox, child ledger and mock-binary cache there;
//   - its share of the tests in a file named by AIX_TEST_SHARD_LIST, which the
//     suite's TestMain turns into -test.run (a list too long for a command
//     line);
//   - a -test.timeout that lands inside the ceiling, so Go's own panic names a
//     test that runs too long.
//
// Raw output stays in the run folder. What is printed is sanitized: per-shard
// counts, failing top-level test names, one error category per failure and the
// suite's own teardown line, with paths and sk- tokens redacted.
//
// -json <file> also writes the run's results as `go test -json` events, for
// CI to turn into a JUnit report (gotestsum --raw-command). It holds the same
// redacted top-level names, each test's result and seconds, and for a
// failure only a fixed line ("--- FAIL: Name (Ns)" or "testshards:
// timeout(Name)"), never the shard's log: the log may hold paths, tokens and
// whatever a failing test dumped, and CI publishes the file. It is written
// whatever the result, and a file that cannot be written never changes the
// exit code.
//
// CI also divides the suite across jobs. -part 2/5 keeps the second of five
// parts of the full list, and -shards then divides that part into processes.
// Every job works out the same full split, so the parts together hold each
// test once; for that reason a part never reads or writes this computer's
// saved durations. -weights names a committed file of measured durations
// (weights.go) to balance the parts by; without it they are even by count.
// -plan <file> writes the part's test list and stops before any test, for a
// job that runs go test itself with AIX_TEST_SHARD_LIST.
//
//	go run ./tools/testshards -ceiling 20m
//	go run ./tools/testshards -part 1/2 -weights tools/testshards/weights/windows.json
//	go run ./tools/testshards -write-weights <weights file> <go test -json files>
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// shardListEnv names the file holding a shard's tests, one per line. The
// suite's TestMain reads it (test_suite_shard_test.go).
const shardListEnv = "AIX_TEST_SHARD_LIST"

// The run folder's layout. Short names on purpose: every path a test makes
// sits under a shard's TEMP, and deep tests (junctions, git worktrees) already
// come near Windows' 260-character limit under a long TEMP.
const (
	runFolderPrefix = "aixs-"
	// listTempName is the listing's TEMP; a shard's folder is its 1-based
	// index, with its TEMP in shardTempName.
	listTempName  = "l"
	shardTempName = "t"
)

// backstopMargin: the runner kills any shard still running this long before
// the ceiling, and then waits at most this long for it. Never more than half
// the teardown margin, so a shard's own -test.timeout always fires first and
// Go names the running test (backstopLead).
const backstopMargin = 10 * time.Second

type config struct {
	// dir is the package directory `go test -c` builds.
	dir            string
	shards         int
	ceiling        time.Duration
	teardownMargin time.Duration
	race           bool
	// cover builds the test binary with coverage counters, so that a plan
	// compiles the packages `go test -coverprofile` needs next.
	cover bool
	run   string
	keep  bool
	// cacheFile holds per-test durations from the previous run; empty skips
	// reading and writing them.
	cacheFile string
	// jsonFile receives the run's test events; empty writes none.
	jsonFile string
	// part is the share of the suite to run, as "i/n"; empty runs it all.
	part string
	// weightsFile holds the durations the parts are balanced by.
	weightsFile string
	// planFile receives the part's test list; no test is run then.
	planFile string
}

func defaultShards() int {
	return min(4, max(1, runtime.NumCPU()/4))
}

func defaultCacheFile() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "aix-testshards", "durations.json")
}

func main() {
	cfg := config{dir: ".", cacheFile: defaultCacheFile()}
	flag.IntVar(&cfg.shards, "shards", defaultShards(), "number of shard processes")
	flag.DurationVar(&cfg.ceiling, "ceiling", 20*time.Minute, "the whole run, compile included, ends inside this")
	flag.DurationVar(&cfg.teardownMargin, "teardown-margin", 150*time.Second, "time each shard keeps for its teardown and the summary")
	flag.BoolVar(&cfg.race, "race", false, "build the test binary with the race detector")
	flag.StringVar(&cfg.run, "run", "", "run only tests matching this regular expression")
	flag.BoolVar(&cfg.keep, "keep", false, "keep the run folder and the raw shard logs")
	flag.StringVar(&cfg.jsonFile, "json", "", "write go test -json events (top-level tests, fixed failure text) to this file")
	flag.BoolVar(&cfg.cover, "cover", false, "build the test binary with coverage counters")
	flag.StringVar(&cfg.part, "part", "", "run only part i of n of the suite, as i/n; ignores this computer's saved durations")
	flag.StringVar(&cfg.weightsFile, "weights", "", "balance the parts by the durations in this file (needs -part)")
	flag.StringVar(&cfg.planFile, "plan", "", "write the part's test names to this file and run no test (needs -part)")
	weightsOut := flag.String("write-weights", "", "write a weights file from the go test -json files given as arguments, and run no test")
	flag.Parse()
	if *weightsOut != "" {
		os.Exit(writeWeights(cfg.dir, *weightsOut, flag.Args(), os.Stdout))
	}
	if flag.NArg() > 0 {
		cfg.dir = flag.Arg(0)
	}
	os.Exit(run(cfg, os.Stdout))
}

// run runs the suite and returns the exit code: 0 only when every shard
// exited 0 and every listed test ran exactly once. With cfg.jsonFile it
// also writes the test events, on every path, refusals included.
func run(cfg config, w io.Writer) int {
	start := time.Now()
	code, r := runShards(cfg, w, start)
	var results []shardResult
	if r != nil {
		results = r.results
	}
	// One figure for the report and the closing line, so they agree.
	elapsed := time.Since(start)
	if cfg.jsonFile != "" {
		writeReport(cfg, w, results, code, elapsed)
	}
	if r != nil {
		status := "ok"
		if code != 0 {
			status = "FAIL"
		}
		fmt.Fprintf(w, "testshards: %s elapsed=%s\n", status, formatSeconds(elapsed))
	}
	return code
}

// runShards is run without the report and the closing line. It returns the
// runner, holding the shards it ran, or nil when it refused before making
// one.
func runShards(cfg config, w io.Writer, start time.Time) (int, *runner) {
	var filter *regexp.Regexp
	if cfg.run != "" {
		re, err := regexp.Compile(cfg.run)
		if err != nil {
			fmt.Fprintln(w, "testshards: error: bad -run expression")
			return 2, nil
		}
		filter = re
	}
	var (
		p       part
		weights weightsFile
	)
	if cfg.part == "" {
		if cfg.weightsFile != "" || cfg.planFile != "" {
			fmt.Fprintln(w, "testshards: error: -weights and -plan need -part")
			return 2, nil
		}
	} else {
		var err error
		if p, err = parsePart(cfg.part); err != nil {
			fmt.Fprintln(w, "testshards: error: bad -part, want i/n with 1 <= i <= n")
			return 2, nil
		}
		if cfg.planFile != "" && cfg.jsonFile != "" {
			fmt.Fprintln(w, "testshards: error: -plan runs no test, so it has no -json report")
			return 2, nil
		}
		if cfg.weightsFile != "" {
			if weights, err = loadWeights(cfg.weightsFile); err != nil {
				fmt.Fprintf(w, "testshards: FAIL error: %v\n", err)
				return 1, nil
			}
		}
		// Jobs that split by different durations could both skip a test.
		cfg.cacheFile = ""
	}
	if cfg.shards < 1 {
		cfg.shards = 1
	}
	// No shard could get a positive timeout: refuse before compiling.
	if cfg.ceiling <= cfg.teardownMargin {
		fmt.Fprintln(w, "testshards: FAIL error: ceiling-too-short")
		return 1, nil
	}

	root, err := os.MkdirTemp("", runFolderPrefix)
	if err != nil {
		fmt.Fprintln(w, "testshards: FAIL error: run-folder-unavailable")
		return 1, nil
	}
	r := &runner{cfg: cfg, part: p, weights: weights, root: root, deadline: start.Add(cfg.ceiling), w: w}
	code := r.run(filter)
	r.finish()
	return code, r
}

// writeReport writes the event file. A report that cannot be written prints
// one fixed line, no path, and leaves the exit code as it is: CI's check step
// is where a missing report shows.
func writeReport(cfg config, w io.Writer, results []shardResult, code int, elapsed time.Duration) {
	pkg, err := packagePath(cfg.dir)
	if err == nil {
		err = writeEvents(cfg.jsonFile, pkg, results, code, elapsed, time.Now())
	}
	if err != nil {
		fmt.Fprintln(w, "testshards: test report not written")
	}
}

type runner struct {
	cfg config
	// part is the share to run, the zero part for the whole suite; weights
	// is what -weights named, empty without it.
	part     part
	weights  weightsFile
	root     string
	deadline time.Time
	w        io.Writer
	// untornShards counts the shards that left their sandbox as found:
	// nothing may delete under it.
	untornShards int
	// results holds every shard's run, once they have all ended.
	results []shardResult
}

// backstopLead is how long before the ceiling the backstop fires.
func (r *runner) backstopLead() time.Duration {
	return min(backstopMargin, r.cfg.teardownMargin/2)
}

func (r *runner) backstop() time.Time { return r.deadline.Add(-r.backstopLead()) }

func (r *runner) run(filter *regexp.Regexp) int {
	bin, ok := r.build()
	if !ok {
		fmt.Fprintln(r.w, "testshards: FAIL error: build-failed")
		return 1
	}
	if r.shardTimeout() <= 0 {
		fmt.Fprintln(r.w, "testshards: FAIL error: ceiling-too-short")
		return 1
	}
	listed, ok := r.list(bin)
	if !ok {
		fmt.Fprintln(r.w, "testshards: FAIL error: list-failed")
		return 1
	}
	names := listed
	if filter != nil {
		names = nil
		for _, n := range listed {
			if filter.MatchString(n) {
				names = append(names, n)
			}
		}
		if len(names) == 0 && r.part.total == 0 {
			fmt.Fprintln(r.w, "testshards: no test matches -run")
			return 0
		}
	}
	saved := loadDurations(r.cfg.cacheFile)
	weight := durationWeights(saved, names, 0)
	if r.part.total > 0 {
		weight = durationWeights(r.weights.Seconds, names, r.weights.Default)
		parts := splitContiguous(names, weight, r.part.total)
		// Fewer tests than parts leaves this or another job nothing to run.
		if len(parts) != r.part.total {
			fmt.Fprintln(r.w, "testshards: FAIL error: more-parts-than-tests")
			return 1
		}
		if !coversExactlyOnce(names, parts) {
			fmt.Fprintln(r.w, "testshards: FAIL error: split-incomplete")
			return 1
		}
		all := len(names)
		names = parts[r.part.index-1]
		fmt.Fprintf(r.w, "testshards: part=%d/%d tests=%d of %d\n", r.part.index, r.part.total, len(names), all)
	}
	if r.cfg.planFile != "" {
		if writeFileAtomic(r.cfg.planFile, shardList(names)) != nil {
			fmt.Fprintln(r.w, "testshards: FAIL error: plan-not-written")
			return 1
		}
		return 0
	}
	lists := splitContiguous(names, weight, r.cfg.shards)
	if !coversExactlyOnce(names, lists) {
		fmt.Fprintln(r.w, "testshards: FAIL error: split-incomplete")
		return 1
	}
	timeout := r.shardTimeout()
	if timeout <= 0 {
		fmt.Fprintln(r.w, "testshards: FAIL error: ceiling-too-short")
		return 1
	}
	fmt.Fprintf(r.w, "testshards: tests=%d shards=%d shard-timeout=%s\n", len(names), len(lists), formatSeconds(timeout))

	results := make([]shardResult, len(lists))
	var wg sync.WaitGroup
	for i, tests := range lists {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = r.runShard(bin, i, tests, timeout)
		}()
	}
	wg.Wait()
	r.results = results

	code := 0
	measured := map[string]float64{}
	for _, res := range results {
		writeShardSummary(r.w, res, len(results))
		if !res.ok() {
			code = 1
		}
		if res.sandboxKept() {
			r.untornShards++
		}
		for name, d := range res.output.durations() {
			measured[name] = d
		}
	}
	saveDurations(r.cfg.cacheFile, listed, saved, measured)
	return code
}

// shardTimeout is each shard's -test.timeout: what is left of the ceiling
// minus the teardown margin.
func (r *runner) shardTimeout() time.Duration {
	return time.Until(r.deadline) - r.cfg.teardownMargin
}

// build compiles the test binary once into the run folder. Its output goes to
// build.log only: it holds paths.
func (r *runner) build() (string, bool) {
	bin := filepath.Join(r.root, "suite.test")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	args := []string{"test", "-c", "-o", bin}
	if r.cfg.race {
		args = append(args, "-race")
	}
	if r.cfg.cover {
		args = append(args, "-cover")
	}
	args = append(args, ".")
	ctx, cancel := context.WithDeadline(context.Background(), r.backstop())
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = r.cfg.dir
	log, err := os.Create(filepath.Join(r.root, "build.log"))
	if err != nil {
		return "", false
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Run(); err != nil {
		return "", false
	}
	return bin, true
}

// list runs `-test.list .`, which also runs the suite's TestMain (its
// sandbox, child ledger and teardown), so it gets a TEMP of its own in the
// run folder like a shard. Only stdout is read; the teardown summary goes to
// stderr, which goes to the null device: no pipe a leftover child could hold
// open. Stdout is a pipe, bounded by WaitDelay, and the backstop kills the
// whole tree as it does a shard's.
func (r *runner) list(bin string) ([]string, bool) {
	tmp := filepath.Join(r.root, listTempName)
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return nil, false
	}
	ctx, cancel := context.WithDeadline(context.Background(), r.backstop())
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-test.list", ".")
	cmd.Dir = r.cfg.dir
	cmd.Env = shardEnv(tmp, "")
	prepareTreeKill(cmd)
	cmd.Cancel = func() error { return killTree(cmd) }
	cmd.WaitDelay = r.backstopLead()
	out, err := cmd.Output()
	if err != nil {
		return nil, false
	}
	names := parseTestList(out)
	return names, len(names) > 0
}

// shardList is the content of the file shardListEnv names.
func shardList(tests []string) []byte {
	return []byte(strings.Join(tests, "\n") + "\n")
}

// runShard runs one shard to its end, or until the backstop kills its tree.
func (r *runner) runShard(bin string, index int, tests []string, timeout time.Duration) shardResult {
	res := shardResult{index: index, tests: tests}
	dir := filepath.Join(r.root, strconv.Itoa(index+1))
	tmp := filepath.Join(dir, shardTempName)
	listFile := filepath.Join(dir, "tests.txt")
	logFile := filepath.Join(dir, "output.log")
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		res.startErr = true
		return res
	}
	if err := os.WriteFile(listFile, shardList(tests), 0o600); err != nil {
		res.startErr = true
		return res
	}
	log, err := os.Create(logFile)
	if err != nil {
		res.startErr = true
		return res
	}

	ctx, cancel := context.WithDeadline(context.Background(), r.backstop())
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-test.v", "-test.timeout="+timeout.String())
	cmd.Dir = r.cfg.dir
	cmd.Env = shardEnv(tmp, listFile)
	// A file, not a pipe: a descendant still holding the output cannot keep
	// Wait from returning.
	cmd.Stdout, cmd.Stderr = log, log
	prepareTreeKill(cmd)
	cmd.Cancel = func() error { return killTree(cmd) }
	cmd.WaitDelay = r.backstopLead()

	started := time.Now()
	runErr := cmd.Run()
	res.elapsed = time.Since(started)
	_ = log.Close()
	res.killed = ctx.Err() != nil
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			res.exitCode = exitErr.ExitCode()
		} else if cmd.ProcessState == nil {
			res.startErr = true
			res.exitCode = -1
		} else {
			res.exitCode = cmd.ProcessState.ExitCode()
		}
	}
	if f, err := os.Open(logFile); err == nil {
		res.output = parseShardOutput(f)
		_ = f.Close()
	}
	return res
}

// shardEnv is this process's environment with TEMP, TMP and TMPDIR pointed
// at tmp and the shard list named, or removed when listFile is empty.
func shardEnv(tmp, listFile string) []string {
	var env []string
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(key) {
		case "TEMP", "TMP", "TMPDIR", shardListEnv:
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "TEMP="+tmp, "TMP="+tmp, "TMPDIR="+tmp)
	if listFile != "" {
		env = append(env, shardListEnv+"="+listFile)
	}
	return env
}

// coversExactlyOnce reports whether the lists, together, hold every name
// exactly once.
func coversExactlyOnce(names []string, lists [][]string) bool {
	seen := make(map[string]int, len(names))
	for _, l := range lists {
		for _, n := range l {
			seen[n]++
		}
	}
	if len(seen) != len(names) {
		return false
	}
	for _, n := range names {
		if seen[n] != 1 {
			return false
		}
	}
	return true
}

// finish removes the run folder unless it must stay. It walks the folder
// first without following anything: os.RemoveAll descends a Windows junction,
// so a folder holding any link is kept, as is one a shard left its sandbox
// in (its children may still be alive). It never prints a path.
func (r *runner) finish() {
	if r.cfg.keep {
		fmt.Fprintf(r.w, "testshards: kept run folder %s in the temp folder (-keep)\n", filepath.Base(r.root))
		return
	}
	links, err := countLinks(r.root)
	switch {
	case err != nil:
		fmt.Fprintln(r.w, "testshards: kept the run folder: it could not be walked")
		return
	case links > 0 || r.untornShards > 0:
		fmt.Fprintf(r.w, "testshards: kept the run folder: links=%d shards-not-torn-down=%d\n", links, r.untornShards)
		return
	}
	if removeWithRetry(r.root) != nil {
		fmt.Fprintln(r.w, "testshards: run folder not fully removed")
	}
}

// countLinks counts the symlinks and junctions under root, following none.
// Since Go 1.23 a junction reads as a plain directory, so os.Readlink is what
// tells it apart (as the suite's isWorktreeLink does).
func countLinks(root string) (int, error) {
	n := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		if d.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			n++
			return nil
		}
		if d.IsDir() && runtime.GOOS == "windows" {
			if _, lerr := os.Readlink(path); lerr == nil {
				n++
				return fs.SkipDir
			}
		}
		return nil
	})
	return n, err
}

// removeWithRetry removes path, trying again briefly: antivirus can hold a
// file it is scanning for a moment.
func removeWithRetry(path string) error {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		if err = os.RemoveAll(path); err == nil {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return err
}

// durationsFile is the saved per-test durations: test names and seconds
// only.
type durationsFile struct {
	Seconds map[string]float64 `json:"seconds"`
}

func loadDurations(path string) map[string]float64 {
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var f durationsFile
	if json.Unmarshal(raw, &f) != nil {
		return nil
	}
	return f.Seconds
}

// saveDurations writes, for every listed test, its measured duration or else
// its saved one; a name no longer listed is dropped. A cache that cannot be
// written is ignored: durations only balance the next split.
func saveDurations(path string, listed []string, saved, measured map[string]float64) {
	if path == "" || len(measured) == 0 {
		return
	}
	out := durationsFile{Seconds: make(map[string]float64, len(listed))}
	for _, n := range listed {
		if d, ok := measured[n]; ok {
			out.Seconds[n] = d
		} else if d, ok := saved[n]; ok {
			out.Seconds[n] = d
		}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return
	}
	_ = writeFileAtomic(path, raw)
}
