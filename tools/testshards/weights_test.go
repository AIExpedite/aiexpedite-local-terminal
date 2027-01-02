package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeTestFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWeights_WriteAveragesRunsAndListsOnlySlowTests(t *testing.T) {
	first := writeTestFile(t, "1.json", `{"Action":"start","Package":"fixture"}
{"Action":"run","Package":"fixture","Test":"TestSlow"}
{"Action":"pass","Package":"fixture","Test":"TestSlow/sub","Elapsed":9}
{"Action":"pass","Package":"fixture","Test":"TestSlow","Elapsed":2}
{"Action":"pass","Package":"fixture","Test":"TestEdge","Elapsed":0.5}
{"Action":"pass","Package":"fixture","Test":"TestQuick","Elapsed":0.1}
{"Action":"skip","Package":"fixture","Test":"TestSkipped","Elapsed":0}
{"Action":"pass","Package":"other","Test":"TestElsewhere","Elapsed":30}
{"Action":"pass","Package":"fixture","Elapsed":40}
`)
	// TestSlow averages 3 s, TestQuick 0.2 s; a failure's time is not used.
	second := writeTestFile(t, "2.json", `{"Action":"pass","Package":"fixture","Test":"TestSlow","Elapsed":4}
{"Action":"pass","Package":"fixture","Test":"TestQuick","Elapsed":0.3}
{"Action":"fail","Package":"fixture","Test":"TestEdge","Elapsed":600}
`)
	out := filepath.Join(t.TempDir(), "weights.json")
	var buf bytes.Buffer
	if code := writeWeights(filepath.Join("testdata", "fixture"), out, []string{first, second}, &buf); code != 0 {
		t.Fatalf("exit = %d: %s", code, buf.String())
	}
	got, err := loadWeights(out)
	if err != nil {
		t.Fatal(err)
	}
	want := weightsFile{Default: 0.1, Seconds: map[string]float64{"TestSlow": 3, "TestEdge": 0.5}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("weights = %+v, want %+v", got, want)
	}
}

func TestWeights_WriteRefusesInputWithNothingToMeasure(t *testing.T) {
	for name, files := range map[string][]string{
		"no file":       nil,
		"missing file":  {filepath.Join(t.TempDir(), "missing.json")},
		"not json":      {writeTestFile(t, "bad.json", "ok  \tfixture\n")},
		"other package": {writeTestFile(t, "other.json", `{"Action":"pass","Package":"other","Test":"TestA","Elapsed":3}`)},
	} {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "weights.json")
			var buf bytes.Buffer
			if code := writeWeights(filepath.Join("testdata", "fixture"), out, files, &buf); code == 0 {
				t.Fatalf("exit = 0: %s", buf.String())
			}
			if _, err := os.Stat(out); err == nil {
				t.Fatal("a weights file was written")
			}
		})
	}
}

func TestWeights_LoadIsStrict(t *testing.T) {
	for name, content := range map[string]string{
		"empty":             "",
		"no default":        `{"seconds":{"TestA":1}}`,
		"negative default":  `{"default":-1,"seconds":{"TestA":1}}`,
		"no tests":          `{"default":1,"seconds":{}}`,
		"zero duration":     `{"default":1,"seconds":{"TestA":0}}`,
		"not a test name":   `{"default":1,"seconds":{"TestA/sub":1}}`,
		"unknown field":     `{"default":1,"seconds":{"TestA":1},"second":{}}`,
		"text after object": `{"default":1,"seconds":{"TestA":1}} {}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadWeights(writeTestFile(t, "weights.json", content)); err != errWeightsMalformed {
				t.Fatalf("err = %v, want %v", err, errWeightsMalformed)
			}
		})
	}
}

// The files CI splits by: a bad edit to one fails here, on any computer, and
// not only in the shards of its own system.
func TestWeights_CommittedFilesLoad(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("weights", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(files, " "); filepath.ToSlash(got) != "weights/linux.json weights/macos.json weights/windows.json" {
		t.Fatalf("weights files = %s", got)
	}
	for _, path := range files {
		if _, err := loadWeights(path); err != nil {
			t.Errorf("%s: %v", path, err)
		}
	}
}
