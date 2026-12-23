package main

import (
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"testing"
)

func testNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("Test%05d", i)
	}
	return names
}

func flatten(shards [][]string) []string {
	var all []string
	for _, s := range shards {
		all = append(all, s...)
	}
	return all
}

func TestSplit_EveryNameInExactlyOneShardInOrder(t *testing.T) {
	names := testNames(101)
	for n := 1; n <= 7; n++ {
		shards := splitContiguous(names, func(string) float64 { return 1 }, n)
		if len(shards) != n {
			t.Fatalf("n=%d: %d shards", n, len(shards))
		}
		if !reflect.DeepEqual(flatten(shards), names) {
			t.Fatalf("n=%d: shards do not hold every name once, in order", n)
		}
		if !coversExactlyOnce(names, shards) {
			t.Fatalf("n=%d: coversExactlyOnce rejected a correct split", n)
		}
	}
}

// Parts, then processes within a part: together they hold every name once
// and in order, however the weights fall.
func TestSplit_PartsThenProcessesHoldEveryNameOnceInOrder(t *testing.T) {
	names := testNames(101)
	rng := rand.New(rand.NewPCG(3, 4))
	durations := map[string]float64{}
	for _, n := range names[:60] {
		durations[n] = rng.Float64() * 20
	}
	weight := durationWeights(durations, names, 0.02)
	for total := 1; total <= 6; total++ {
		for procs := 1; procs <= 3; procs++ {
			parts := splitContiguous(names, weight, total)
			if len(parts) != total {
				t.Fatalf("total=%d: %d parts", total, len(parts))
			}
			var all [][]string
			for _, p := range parts {
				all = append(all, splitContiguous(p, weight, procs)...)
			}
			if !reflect.DeepEqual(flatten(all), names) {
				t.Fatalf("total=%d procs=%d: the processes do not hold every name once, in order", total, procs)
			}
		}
	}
}

func TestSplit_CoverageCheckCatchesALostOrRepeatedName(t *testing.T) {
	names := testNames(4)
	if coversExactlyOnce(names, [][]string{names[:2], names[3:]}) {
		t.Error("a lost name passed")
	}
	if coversExactlyOnce(names, [][]string{names[:3], names[2:]}) {
		t.Error("a repeated name passed")
	}
}

func TestSplit_ListingParserKeepsOnlyTestNames(t *testing.T) {
	stdout := []byte("TestA\r\nExampleB\nFuzzC\nok  \tgithub.com/x\t0.2s\n[security] note\nBenchmarkD\n\nTest-E\nTestF\n")
	if got, want := parseTestList(stdout), []string{"TestA", "ExampleB", "FuzzC", "TestF"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("parseTestList = %v, want %v", got, want)
	}
}

// The measured shape of the Windows run: thousands of tests under a second,
// a long tail up to 11 s.
func TestSplit_MeasuredShapeWeightsBalanceWithinTenPercent(t *testing.T) {
	names := testNames(5076)
	rng := rand.New(rand.NewPCG(1, 2))
	durations := map[string]float64{}
	for _, n := range names {
		switch r := rng.Float64(); {
		case r < 0.80:
			durations[n] = rng.Float64() * 0.1
		case r < 0.97:
			durations[n] = 0.1 + rng.Float64()*0.9
		default:
			durations[n] = 1 + rng.Float64()*10
		}
	}
	weight := durationWeights(durations, names, 0)
	total := 0.0
	for _, n := range names {
		total += weight(n)
	}
	for _, n := range []int{2, 3, 4} {
		shards := splitContiguous(names, weight, n)
		want := total / float64(n)
		for i, s := range shards {
			sum := 0.0
			for _, name := range s {
				sum += weight(name)
			}
			if math.Abs(sum-want) > 0.1*want {
				t.Errorf("n=%d shard %d weighs %.1fs, want within 10%% of %.1fs", n, i, sum, want)
			}
		}
	}
}

func TestSplit_FewerTestsThanShardsLeavesNoShardEmpty(t *testing.T) {
	names := testNames(3)
	shards := splitContiguous(names, func(string) float64 { return 1 }, 8)
	if len(shards) != 3 {
		t.Fatalf("%d shards for 3 tests, want 3", len(shards))
	}
	for i, s := range shards {
		if len(s) == 0 {
			t.Fatalf("shard %d is empty", i)
		}
	}
	// One heavy test first must still leave a name for every later shard.
	heavy := splitContiguous(testNames(4), func(n string) float64 {
		if n == "Test00000" {
			return 1000
		}
		return 1
	}, 3)
	for i, s := range heavy {
		if len(s) == 0 {
			t.Fatalf("heavy-first split: shard %d is empty", i)
		}
	}
	if splitContiguous(nil, func(string) float64 { return 1 }, 4) != nil {
		t.Fatal("no names must give no shards")
	}
}

func TestSplit_UnknownNameGetsTheMedianWeight(t *testing.T) {
	durations := map[string]float64{"TestA": 1, "TestB": 3, "TestC": 10, "TestGone": 100}
	weight := durationWeights(durations, []string{"TestA", "TestB", "TestC", "TestNew"}, 0)
	if got := weight("TestNew"); got != 3 {
		t.Fatalf("unknown name weighs %v, want the median 3", got)
	}
	if got := weight("TestC"); got != 10 {
		t.Fatalf("known name weighs %v, want 10", got)
	}
	// A weights file's default replaces the median.
	if got := durationWeights(durations, []string{"TestA", "TestNew"}, 0.25)("TestNew"); got != 0.25 {
		t.Fatalf("unknown name weighs %v, want the given default 0.25", got)
	}
	// Nothing known: every name weighs the same, an even split by count.
	even := durationWeights(nil, []string{"TestA", "TestB"}, 0)
	if even("TestA") != even("TestB") {
		t.Fatal("with no durations the split must be even by count")
	}
}

func TestSplit_SavedDurationsDropNamesNoLongerListed(t *testing.T) {
	path := t.TempDir() + "/durations.json"
	saveDurations(path, []string{"TestA", "TestB"},
		map[string]float64{"TestB": 2, "TestGone": 9},
		map[string]float64{"TestA": 1})
	got := loadDurations(path)
	if want := map[string]float64{"TestA": 1, "TestB": 2}; !reflect.DeepEqual(got, want) {
		t.Fatalf("saved = %v, want %v", got, want)
	}
	// An unwritable cache is ignored, never fatal.
	saveDurations(path+"/not-a-dir/durations.json", []string{"TestA"}, nil, map[string]float64{"TestA": 1})
	if loadDurations(t.TempDir()+"/missing.json") != nil {
		t.Fatal("a missing cache must read as nothing known")
	}
}
