package main

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// writeShardList writes content as a shard list in the test's temp folder.
func writeShardList(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tests.txt")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// applyShardListForTest runs applyShardListFile with a setter that records,
// rather than sets, the flag: the suite's own test.run is never touched.
func applyShardListForTest(t *testing.T, path string) (pattern string, set bool, err error) {
	t.Helper()
	err = applyShardListFile(path, func(name, value string) error {
		if name != "test.run" {
			t.Fatalf("set %q, want test.run", name)
		}
		pattern, set = value, true
		return nil
	})
	return pattern, set, err
}

func TestShardList_MatchesExactlyTheListedNames(t *testing.T) {
	pattern, set, err := applyShardListForTest(t, writeShardList(t, "TestA\nTestB_Sub\r\nExampleC\nFuzzD\n"))
	if err != nil || !set {
		t.Fatalf("err=%v set=%v, want the flag set", err, set)
	}
	re := regexp.MustCompile(pattern)
	for _, name := range []string{"TestA", "TestB_Sub", "ExampleC", "FuzzD"} {
		if !re.MatchString(name) {
			t.Errorf("%s is listed but not matched", name)
		}
	}
	// A name that only shares a prefix or suffix with a listed one is not in
	// the shard.
	for _, name := range []string{"TestAB", "XTestA", "TestB", "TestB_Sub2", "TestC"} {
		if re.MatchString(name) {
			t.Errorf("%s is not listed but matched", name)
		}
	}
}

func TestShardList_DropsMalformedLines(t *testing.T) {
	pattern, _, err := applyShardListForTest(t, writeShardList(t,
		"TestKept\nok  \tgithub.com/x\t0.1s\nTest.*\nTestA|TestB\n  \nhelper\nTestOther/sub\nTestAlsoKept\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "^(?:TestKept|TestAlsoKept)$"; pattern != want {
		t.Fatalf("pattern = %q, want %q", pattern, want)
	}
}

func TestShardList_QuotesMetacharacters(t *testing.T) {
	if got, want := shardRunPattern([]string{"TestA", "Test.B+"}), `^(?:TestA|Test\.B\+)$`; got != want {
		t.Fatalf("shardRunPattern = %q, want %q", got, want)
	}
}

func TestShardList_EmptyOrUnreadableSetsNothing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.txt")
	cases := []struct {
		name string
		path string
		want error
	}{
		{"empty", writeShardList(t, ""), errShardListEmpty},
		{"only malformed lines", writeShardList(t, "ok\nPASS\n"), errShardListEmpty},
		{"missing", missing, errShardListUnreadable},
		{"no path", "", errShardListUnreadable},
		{"a folder", t.TempDir(), errShardListUnreadable},
	}
	for _, c := range cases {
		_, set, err := applyShardListForTest(t, c.path)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
		if set {
			t.Errorf("%s: set test.run; nothing set would run the whole suite", c.name)
		}
	}
	// The category is a fixed word, never the list's path.
	if errShardListUnreadable.Error() != "shard-list-unreadable" || errShardListEmpty.Error() != "shard-list-empty" {
		t.Fatal("shard list categories changed")
	}
}

func TestShardList_UnsetLeavesTestRunAsGiven(t *testing.T) {
	f := flag.Lookup("test.run")
	if f == nil {
		t.Fatal("no test.run flag")
	}
	before := f.Value.String()
	t.Setenv(testShardListEnv, "")
	os.Unsetenv(testShardListEnv)
	if err := applySuiteShardList(); err != nil {
		t.Fatalf("unset variable: err = %v, want nil", err)
	}
	if got := f.Value.String(); got != before {
		t.Fatalf("test.run = %q, want it left as %q", got, before)
	}
}

func TestShardList_IsNotInheritedByChildren(t *testing.T) {
	f := flag.Lookup("test.run")
	before := f.Value.String()
	t.Cleanup(func() { _ = flag.Set("test.run", before) })
	t.Setenv(testShardListEnv, writeShardList(t, "TestShardList_IsNotInheritedByChildren\n"))
	if err := applySuiteShardList(); err != nil {
		t.Fatal(err)
	}
	if _, ok := os.LookupEnv(testShardListEnv); ok {
		t.Fatal("the shard list variable is still set: a re-executed sub-suite would inherit the filter")
	}
	if got := f.Value.String(); got != "^(?:TestShardList_IsNotInheritedByChildren)$" {
		t.Fatalf("test.run = %q", got)
	}
}
