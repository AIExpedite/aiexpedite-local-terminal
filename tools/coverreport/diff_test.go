package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func readDiffFixture(t *testing.T, name string) changedLines {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "diffs", name))
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseDiff(strings.NewReader(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestParseDiff(t *testing.T) {
	for _, tc := range []struct {
		file string
		want changedLines
	}{
		// +9,0 adds nothing; a deleted file (+++ /dev/null) adds nothing.
		{"deletion.diff", changedLines{}},
		// "+42" with no count is one line.
		{"single-line.diff", changedLines{"session.go": {{42, 42}}}},
		// +83,0 is a pure deletion between two hunks that add lines.
		{"multi-hunk.diff", changedLines{
			"pubsub.go":  {{6, 7}, {32, 34}},
			"session.go": {{2, 2}},
		}},
		// A rename reports the new name; a 100% rename has no hunks.
		{"rename.diff", changedLines{"new_name.go": {{12, 13}}}},
		// README.md and agent_test.go are not measurable Go.
		{"non-go.diff", changedLines{"agent.go": {{8, 8}}}},
	} {
		t.Run(tc.file, func(t *testing.T) {
			got := readDiffFixture(t, tc.file)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParseDiffCRLF(t *testing.T) {
	src := "diff --git a/a.go b/a.go\r\n--- a/a.go\r\n+++ b/a.go\r\n@@ -1,0 +2,2 @@\r\n+x\r\n+y\r\n"
	got, err := parseDiff(strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	if want := (changedLines{"a.go": {{2, 3}}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestParseDiffQuotedName(t *testing.T) {
	src := "diff --git \"a/sp\\303\\251cial.go\" \"b/sp\\303\\251cial.go\"\n--- \"a/sp\\303\\251cial.go\"\n+++ \"b/sp\\303\\251cial.go\"\n@@ -1 +1 @@\n-x\n+y\n"
	got, err := parseDiff(strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	if want := (changedLines{"spécial.go": {{1, 1}}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestParseDiffMalformedHunk(t *testing.T) {
	src := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +x,2 @@\n"
	if _, err := parseDiff(strings.NewReader(src)); err == nil {
		t.Fatal("want an error")
	}
}

func TestGitDiffArgsRefusesOptionBase(t *testing.T) {
	for _, base := range []string{"-p", "--output=/tmp/x", ""} {
		if _, err := gitDiffArgs(base); err == nil {
			t.Fatalf("base %q: want an error", base)
		}
		if _, err := gitChangedLines(".", base); err == nil {
			t.Fatalf("gitChangedLines(%q): want an error", base)
		}
	}
	args, err := gitDiffArgs("HEAD^1")
	if err != nil {
		t.Fatal(err)
	}
	// The base is one argument, before the pathspec separator.
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
		}
	}
	if sep < 1 || args[sep-1] != "HEAD^1" {
		t.Fatalf("base not passed as the argument before --: %q", args)
	}
}

// An added line whose text starts with "++ " shows as "+++ ..." in the diff
// and must be read as a body line, not as the next file's header.
func TestParseDiffBodyLooksLikeHeader(t *testing.T) {
	src := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -3 +3,3 @@\n--- old\n+++ new\n+@@ not a hunk\n+x\n\\ No newline at end of file\n" +
		"diff --git a/b.go b/b.go\n--- a/b.go\n+++ b/b.go\n@@ -0,0 +1 @@\n+y\n"
	got, err := parseDiff(strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	if want := (changedLines{"a.go": {{3, 5}}, "b.go": {{1, 1}}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestParseDiffTruncatedHunk(t *testing.T) {
	for name, src := range map[string]string{
		"cut short":   "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,0 +1,3 @@\n+x\n",
		"ends early":  "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,0 +1,3 @@\n+x\ndiff --git a/b.go b/b.go\n",
		"bad old len": "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,x +1 @@\n+x\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseDiff(strings.NewReader(src)); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}
