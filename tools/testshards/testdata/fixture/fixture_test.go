// Package fixture is a tiny suite for the testshards runner's own tests. Its
// TestMain honours AIX_TEST_SHARD_LIST as the desktop app's suite does
// (test_suite_shard_test.go) and prints a "suite teardown:" line like it.
package fixture

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

var namePattern = regexp.MustCompile(`^(Test|Example|Fuzz)\w*$`)

func TestMain(m *testing.M) {
	flag.Parse()
	if path, ok := os.LookupEnv("AIX_TEST_SHARD_LIST"); ok {
		var names []string
		if f, err := os.Open(path); err == nil {
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				if n := strings.TrimSpace(sc.Text()); namePattern.MatchString(n) {
					names = append(names, regexp.QuoteMeta(n))
				}
			}
			f.Close()
		}
		if len(names) == 0 {
			fmt.Fprintln(os.Stderr, "test shard: shard-list-empty")
			os.Exit(2)
		}
		_ = flag.Set("test.run", "^(?:"+strings.Join(names, "|")+")$")
	}
	code := m.Run()
	fmt.Fprintf(os.Stderr, "suite teardown: tests=%d remove-sandbox=0s exit=%d\n", code, code)
	os.Exit(code)
}

// reportTemp records the TEMP this test ran with, for the runner's test.
func reportTemp(t *testing.T) {
	dir := os.Getenv("FIXTURE_REPORT_DIR")
	if dir == "" {
		return
	}
	if err := os.WriteFile(filepath.Join(dir, t.Name()+".txt"), []byte(os.TempDir()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestFixture01(t *testing.T) { reportTemp(t) }

// TestFixture02 fails, when asked.
func TestFixture02(t *testing.T) {
	reportTemp(t)
	if os.Getenv("FIXTURE_FAIL") == "1" {
		t.Fatal("asked to fail")
	}
}
func TestFixture03(t *testing.T) { reportTemp(t) }
func TestFixture04(t *testing.T) { reportTemp(t) }
func TestFixture05(t *testing.T) { reportTemp(t) }
func TestFixture06(t *testing.T) { reportTemp(t) }
func TestFixture07(t *testing.T) { reportTemp(t) }
func TestFixture08(t *testing.T) { reportTemp(t) }
func TestFixture09(t *testing.T) { reportTemp(t) }

// TestFixtureSleepsPastCeiling hangs, when asked, far past any ceiling.
func TestFixtureSleepsPastCeiling(t *testing.T) {
	if os.Getenv("FIXTURE_SLEEP") == "1" {
		time.Sleep(10 * time.Minute)
	}
}

// TestFixtureLeavesALink leaves, when asked, a link in its TEMP pointing at a
// folder outside the run: a junction on Windows, a symlink elsewhere.
func TestFixtureLeavesALink(t *testing.T) {
	target := os.Getenv("FIXTURE_LINK_TARGET")
	if target == "" {
		return
	}
	link := filepath.Join(os.TempDir(), "link-to-outside")
	if runtime.GOOS == "windows" {
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
			t.Fatalf("mklink: %v %s", err, out)
		}
		return
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}
