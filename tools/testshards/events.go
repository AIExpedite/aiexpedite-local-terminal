package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ─────────────────────────── the -json event file ───────────────────────────
//
// The same line-per-event format `go test -json` (test2json) writes, so a
// tool that reads one reads the other; CI turns it into JUnit with gotestsum.
// It carries what the console summary already prints and nothing more: the
// top-level test names (redacted), each one's result and seconds, and for a
// failure only a fixed line built from that, never the shard's log. Subtests
// are not in it: the runner reads only top-level result lines.

// testEvent is one test2json event. The field order is fixed (it is the
// struct's), so a line can be matched without parsing it as JSON
// (.github/scripts/check-test-reports.sh does).
type testEvent struct {
	Time    string   `json:"Time"`
	Action  string   `json:"Action"`
	Package string   `json:"Package"`
	Test    string   `json:"Test,omitempty"`
	Elapsed *float64 `json:"Elapsed,omitempty"`
	Output  string   `json:"Output,omitempty"`
}

// buildEvents lists the run's events: each shard's tests in the order their
// result lines appeared, shard by shard, each as run (+ output for a
// failure) + its result; the test a -test.timeout panic named, when it has
// no result line, as run + output + fail; then the package's result. A
// listed test with no result line otherwise gets no event: it never ran, so
// it neither passed nor failed. Every event carries now as its Time.
func buildEvents(pkg string, results []shardResult, code int, elapsed time.Duration, now time.Time) []testEvent {
	stamp := now.UTC().Format(time.RFC3339)
	var events []testEvent
	add := func(action, test string, elapsed *float64, output string) {
		events = append(events, testEvent{Time: stamp, Action: action, Package: pkg, Test: test, Elapsed: elapsed, Output: output})
	}
	for _, res := range results {
		reported := map[string]bool{}
		for _, tr := range res.output.results {
			name := redactName(tr.name)
			reported[tr.name] = true
			add("run", name, nil, "")
			if tr.action == "fail" {
				add("output", name, nil, "--- FAIL: "+name+" ("+strconv.FormatFloat(tr.seconds, 'f', 2, 64)+"s)\n")
			}
			add(tr.action, name, seconds(tr.seconds), "")
		}
		if t := res.output.timedOut; t != "" && !reported[t] {
			name := redactName(t)
			add("run", name, nil, "")
			add("output", name, nil, "testshards: timeout("+name+")\n")
			add("fail", name, seconds(res.output.timedOutSeconds), "")
		}
	}
	action := "pass"
	if code != 0 {
		action = "fail"
	}
	add(action, "", seconds(roundedSeconds(elapsed)), "")
	return events
}

func seconds(s float64) *float64 { return &s }

// writeEvents writes the run's events to path, one JSON object per line.
func writeEvents(path, pkg string, results []shardResult, code int, elapsed time.Duration, now time.Time) error {
	var buf bytes.Buffer
	for _, e := range buildEvents(pkg, results, code, elapsed, now) {
		line, err := json.Marshal(e)
		if err != nil {
			return err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return writeFileAtomic(path, buf.Bytes())
}

// packagePathTimeout bounds go list, which runs after the shards: a hung go
// command must not hold the runner past its ceiling.
const packagePathTimeout = 30 * time.Second

// packagePath is the import path of the package in dir, as go list prints
// it. There is no fallback: a report whose Package varied between runs
// would split one test's history in two.
func packagePath(dir string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), packagePathTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "list", "-f", "{{.ImportPath}}")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(string(out))
	if p == "" || strings.ContainsAny(p, "\r\n") {
		return "", errors.New("go list printed no single import path")
	}
	return p, nil
}

// writeFileAtomic writes data to path through a temporary file in the same
// folder and a rename, making the folder first: a reader never sees half a
// file.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}
