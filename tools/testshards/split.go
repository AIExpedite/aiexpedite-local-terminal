package main

import (
	"bufio"
	"bytes"
	"math"
	"regexp"
	"sort"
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

// durationWeights returns the weight of each name: its saved duration in
// seconds, or the median of the known ones for a name never measured, so a
// newly added test does not unbalance the split. With nothing known every
// name weighs the same, and the split is even by count.
func durationWeights(durations map[string]float64, names []string) func(string) float64 {
	var known []float64
	for _, n := range names {
		if d, ok := durations[n]; ok {
			known = append(known, math.Max(d, minTestWeight))
		}
	}
	unknown := 1.0
	if len(known) > 0 {
		unknown = median(known)
	}
	return func(name string) float64 {
		if d, ok := durations[name]; ok {
			return math.Max(d, minTestWeight)
		}
		return unknown
	}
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
