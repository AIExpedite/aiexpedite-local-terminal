package main

import (
	"bufio"
	"errors"
	"flag"
	"os"
	"regexp"
	"strings"
)

// ─────────────────────────── shard test filter ───────────────────────────
//
// The shard runner (tools/testshards) runs this suite as several processes,
// each over a contiguous share of the tests. It hands each process its share
// as a file named by testShardListEnv, one test name per line, and TestMain
// turns that into the test.run filter here, in process: an anchored filter for
// ~5,000 names is ~230 KB, far past Windows' 32 KB command line.

const testShardListEnv = "AIX_TEST_SHARD_LIST"

// The two ways a shard list fails. Each is a fixed word, never the list's
// path or content.
var (
	errShardListUnreadable = errors.New("shard-list-unreadable")
	errShardListEmpty      = errors.New("shard-list-empty")
)

// shardListNamePattern is the kinds of name `-test.list` prints. Anything else
// in the list is dropped; the runner's incomplete check then counts it as not
// run, so a dropped name still fails the run.
var shardListNamePattern = regexp.MustCompile(`^(Test|Example|Fuzz)\w*$`)

// applySuiteShardList sets test.run from the shard list testShardListEnv
// names, and unsets the variable so no child this suite re-executes (a
// sub-suite with its own -test.run) inherits the filter. With the variable
// unset it does nothing: test.run stays exactly as given.
func applySuiteShardList() error {
	path, ok := os.LookupEnv(testShardListEnv)
	if !ok {
		return nil
	}
	_ = os.Unsetenv(testShardListEnv)
	return applyShardListFile(path, flag.Set)
}

// applyShardListFile reads the list at path and, when it names at least one
// test, sets test.run through set to a filter that matches exactly those
// names. An empty or unreadable list returns its category and sets nothing:
// setting nothing would quietly run the whole suite.
func applyShardListFile(path string, set func(name, value string) error) error {
	if path == "" {
		return errShardListUnreadable
	}
	f, err := os.Open(path)
	if err != nil {
		return errShardListUnreadable
	}
	defer f.Close()
	var names []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		name := strings.TrimSpace(sc.Text())
		if shardListNamePattern.MatchString(name) {
			names = append(names, name)
		}
	}
	if sc.Err() != nil {
		return errShardListUnreadable
	}
	if len(names) == 0 {
		return errShardListEmpty
	}
	if set("test.run", shardRunPattern(names)) != nil {
		return errShardListUnreadable
	}
	return nil
}

// shardRunPattern is ^(?:A|B|…)$ with every name quoted, so TestA never admits
// TestAB. test.run splits its pattern on unbracketed slashes into per-level
// filters; a quoted test name holds no slash, so the whole pattern stays the
// top-level filter and every subtest of a listed test still runs.
func shardRunPattern(names []string) string {
	var b strings.Builder
	b.WriteString("^(?:")
	for i, n := range names {
		if i > 0 {
			b.WriteByte('|')
		}
		b.WriteString(regexp.QuoteMeta(n))
	}
	b.WriteString(")$")
	return b.String()
}
