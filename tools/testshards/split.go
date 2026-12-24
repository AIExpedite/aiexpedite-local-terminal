package main

import (
	"bufio"
	"bytes"
	"errors"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// testNamePattern is the kinds of name `-test.list` prints. The suite's
// TestMain keeps the same pattern for a shard's list (test_suite_shard_test.go).
var testNamePattern = regexp.MustCompile(`^(Test|Example|Fuzz)\w*$`)

// parseTestList reads `-test.list .` stdout and keeps only test names, so the
// trailing `ok` line, or anything else a TestMain prints, is dropped.
func parseTestList(stdout []byte) []string {
	var names []string
	sc := bufio.NewScanner(bytes.NewReader(stdout))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		if name := strings.TrimSpace(sc.Text()); testNamePattern.MatchString(name) {
			names = append(names, name)
		}
	}
	return names
}

// minTestWeight keeps a test measured at 0.00s from weighing nothing: each
// still costs its start-up and its cleanup.
const minTestWeight = 0.005

// part is one job's share of the suite: the index-th, from 1, of total. The
// zero part is the whole suite.
type part struct{ index, total int }

var partPattern = regexp.MustCompile(`^([1-9]\d*)/([1-9]\d*)$`)

// parsePart reads "i/n" with 1 <= i <= n and nothing else: a value read
// loosely could make two jobs run the same part and none run another.
func parsePart(s string) (part, error) {
	m := partPattern.FindStringSubmatch(s)
	if m == nil {
		return part{}, errors.New("malformed part")
	}
	index, ierr := strconv.Atoi(m[1])
	total, terr := strconv.Atoi(m[2])
	if err := errors.Join(ierr, terr); err != nil {
		return part{}, err
	}
	if index > total {
		return part{}, errors.New("part index past the total")
	}
	return part{index: index, total: total}, nil
}

// durationWeights returns the weight of each name: its known duration in
// seconds, or for a name with none unknown, the default of a weights file.
// An unknown of 0 means there is no such default: the median of the known
// durations stands in, so a newly added test does not unbalance the split,
// and with nothing known every name weighs the same and the split is even by
// count.
func durationWeights(durations map[string]float64, names []string, unknown float64) func(string) float64 {
	if unknown == 0 {
		unknown = medianKnown(durations, names)
	}
	return func(name string) float64 {
		if d, ok := durations[name]; ok {
			return math.Max(d, minTestWeight)
		}
		return math.Max(unknown, minTestWeight)
	}
}

// medianKnown is the median known duration of names, 1 with none known.
func medianKnown(durations map[string]float64, names []string) float64 {
	var known []float64
	for _, n := range names {
		if d, ok := durations[n]; ok {
			known = append(known, math.Max(d, minTestWeight))
		}
	}
	if len(known) == 0 {
		return 1
	}
	return median(known)
}

func median(values []float64) float64 {
	s := append([]float64(nil), values...)
	sort.Float64s(s)
	mid := len(s) / 2
	if len(s)%2 == 1 {
		return s[mid]
	}
	return (s[mid-1] + s[mid]) / 2
}

// splitContiguous splits names, in order, into at most n contiguous runs of
// about total/n weight each. Each shard keeps a run of tests in declaration
// order, so a test that depends on its neighbour's leftover state behaves as
// in a serial run. No shard is empty: n is lowered when there are fewer names.
func splitContiguous(names []string, weight func(string) float64, n int) [][]string {
	if len(names) == 0 {
		return nil
	}
	n = max(1, min(n, len(names)))
	weights := make([]float64, len(names))
	total := 0.0
	for i, name := range names {
		weights[i] = weight(name)
		total += weights[i]
	}
	shards := make([][]string, 0, n)
	start, acc := 0, 0.0
	for i := 0; i < n-1; i++ {
		// A cumulative target, so one shard's rounding never carries into
		// the next.
		target := total * float64(i+1) / float64(n)
		end := start + 1
		acc += weights[start]
		// Leave at least one name for every shard still to fill.
		last := len(names) - (n - 1 - i)
		for end < last && math.Abs(acc+weights[end]-target) <= math.Abs(acc-target) {
			acc += weights[end]
			end++
		}
		shards = append(shards, names[start:end])
		start = end
	}
	return append(shards, names[start:])
}
