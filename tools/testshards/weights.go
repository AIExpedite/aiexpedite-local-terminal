package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
)

// ─────────────────────────── committed weights files ───────────────────────────
//
// weights/<system>.json holds measured test durations for -weights, so jobs
// on fresh runners split the suite by time and all split it alike. It is not
// the saved-durations cache (durationsFile): that one lists every test of one
// computer and may be missing or broken without consequence, while a weights
// file is part of the split every job must agree on, so any fault in it is an
// error.

// minListedSeconds is the shortest average duration a weights file lists by
// name. The thousands of shorter tests share its default.
const minListedSeconds = 0.5

type weightsFile struct {
	// Default is the seconds of every test Seconds does not name, new tests
	// included.
	Default float64            `json:"default"`
	Seconds map[string]float64 `json:"seconds"`
}

// The ways a weights file is refused: fixed words, never its path or content.
var (
	errWeightsUnreadable = errors.New("weights-unreadable")
	errWeightsMalformed  = errors.New("weights-malformed")
)

// loadWeights reads a weights file strictly: no unknown field, nothing after
// the object, a positive default and at least one test, each with a test name
// and a positive duration.
func loadWeights(path string) (weightsFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return weightsFile{}, errWeightsUnreadable
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	var wf weightsFile
	if dec.Decode(&wf) != nil {
		return weightsFile{}, errWeightsMalformed
	}
	if _, err := dec.Token(); err != io.EOF {
		return weightsFile{}, errWeightsMalformed
	}
	if wf.Default <= 0 || len(wf.Seconds) == 0 {
		return weightsFile{}, errWeightsMalformed
	}
	for name, s := range wf.Seconds {
		if !testNamePattern.MatchString(name) || s <= 0 {
			return weightsFile{}, errWeightsMalformed
		}
	}
	return wf, nil
}

// writeWeights is -write-weights: it builds a weights file for the package in
// dir from go test -json files and returns the exit code. A person runs it, so
// unlike a run's output its errors name the file at fault.
func writeWeights(dir, path string, eventFiles []string, w io.Writer) int {
	wf, err := measureWeights(dir, eventFiles)
	if err == nil {
		var raw []byte
		if raw, err = json.MarshalIndent(wf, "", "  "); err == nil {
			err = writeFileAtomic(path, append(raw, '\n'))
		}
	}
	if err != nil {
		fmt.Fprintf(w, "testshards: error: weights not written: %v\n", err)
		return 1
	}
	fmt.Fprintf(w, "testshards: weights written: tests=%d default=%gs\n", len(wf.Seconds), wf.Default)
	return 0
}

// measureWeights averages each test over every run in eventFiles. Tests that
// average minListedSeconds or more are listed; the default is the mean of all
// the others, so together they keep their measured total.
func measureWeights(dir string, eventFiles []string) (weightsFile, error) {
	if len(eventFiles) == 0 {
		return weightsFile{}, errors.New("no go test -json file given")
	}
	pkg, err := packagePath(dir)
	if err != nil {
		return weightsFile{}, err
	}
	runs := map[string][]float64{}
	for _, path := range eventFiles {
		if err := addMeasuredRuns(runs, pkg, path); err != nil {
			return weightsFile{}, fmt.Errorf("%s: %w", path, err)
		}
	}
	wf := weightsFile{Seconds: map[string]float64{}}
	short, shortTotal := 0, 0.0
	for name, seconds := range runs {
		sum := 0.0
		for _, s := range seconds {
			sum += s
		}
		mean := sum / float64(len(seconds))
		if mean >= minListedSeconds {
			wf.Seconds[name] = roundTo(mean, 2)
		} else {
			short++
			shortTotal += mean
		}
	}
	if len(wf.Seconds) == 0 {
		return weightsFile{}, fmt.Errorf("no test of %s took %gs or more", pkg, minListedSeconds)
	}
	wf.Default = minTestWeight
	if short > 0 {
		wf.Default = math.Max(roundTo(shortTotal/float64(short), 4), minTestWeight)
	}
	return wf, nil
}

// addMeasuredRuns adds the seconds of each top-level test of pkg that passed
// or was skipped in the event file at path. A failed test's time is left out:
// a timeout or an early exit says nothing about how long it normally takes.
func addMeasuredRuns(runs map[string][]float64, pkg, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	dec := json.NewDecoder(bufio.NewReader(f))
	for {
		var e testEvent
		if err := dec.Decode(&e); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if e.Package != pkg || e.Elapsed == nil || e.Test == "" || strings.Contains(e.Test, "/") {
			continue
		}
		if e.Action == "pass" || e.Action == "skip" {
			runs[e.Test] = append(runs[e.Test], *e.Elapsed)
		}
	}
}

func roundTo(v float64, digits int) float64 {
	scale := math.Pow10(digits)
	return math.Round(v*scale) / scale
}
