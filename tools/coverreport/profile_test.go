package main

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const fixtureDir = "testdata/fixture"

// The total matches `go tool cover -func`'s total: line over the same
// profile, duplicate blocks included.
func TestTotalMatchesGoToolCover(t *testing.T) {
	p, err := readProfile(filepath.Join(fixtureDir, "cover.out"))
	if err != nil {
		t.Fatal(err)
	}
	executed, stmts := total(p.files())
	got := fmt.Sprintf("%.1f%%", percent(executed, stmts))

	cmd := exec.Command("go", "tool", "cover", "-func=cover.out")
	cmd.Dir = fixtureDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go tool cover: %v\n%s", err, out)
	}
	var want string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.HasPrefix(line, "total:") {
			f := strings.Fields(line)
			want = f[len(f)-1]
		}
	}
	if want == "" {
		t.Fatalf("no total: line in\n%s", out)
	}
	if got != want {
		t.Fatalf("total = %s, go tool cover says %s", got, want)
	}
	if stmts != 8 || executed != 4 {
		t.Fatalf("executed/stmts = %d/%d, want 4/8 (duplicates counted once)", executed, stmts)
	}
}

func TestDuplicateBlocksCountOnce(t *testing.T) {
	for _, tc := range []struct {
		mode      string
		counts    []string
		wantCount int64
	}{
		{"atomic", []string{"0", "3", "2"}, 5},
		{"count", []string{"0", "0"}, 0},
		{"set", []string{"0", "1", "1"}, 1},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			src := "mode: " + tc.mode + "\n"
			for _, c := range tc.counts {
				src += "m/a.go:1.1,3.2 4 " + c + "\n"
			}
			p, err := parseProfile(strings.NewReader(src))
			if err != nil {
				t.Fatal(err)
			}
			bs := p.blocks["m/a.go"]
			if len(bs) != 1 {
				t.Fatalf("got %d blocks, want 1", len(bs))
			}
			if bs[0].count != tc.wantCount {
				t.Fatalf("count = %d, want %d", bs[0].count, tc.wantCount)
			}
			if fs := p.files(); fs[0].stmts != 4 {
				t.Fatalf("stmts = %d, want 4", fs[0].stmts)
			}
		})
	}
}

func TestParseProfileErrors(t *testing.T) {
	for name, src := range map[string]string{
		"empty":          "",
		"no mode":        "m/a.go:1.1,3.2 4 1\n",
		"malformed":      "mode: set\nm/a.go:1.1,3.2 4 1\nm/a.go:1.1 4 1\n",
		"bad count":      "mode: set\nm/a.go:1.1,3.2 4 x\n",
		"end before":     "mode: set\nm/a.go:5.1,3.2 4 1\n",
		"mixed modes":    "mode: set\nm/a.go:1.1,3.2 4 1\nmode: count\n",
		"stmts disagree": "mode: set\nm/a.go:1.1,3.2 4 1\nm/a.go:1.1,3.2 5 1\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseProfile(strings.NewReader(src)); err == nil {
				t.Fatal("want an error")
			}
		})
	}
	if _, err := parseProfile(strings.NewReader("mode: set\nm/a.go:1.1,3.2 4 1\nm/a.go:1.1 4 1\n")); err == nil ||
		!strings.Contains(err.Error(), "line 3") {
		t.Fatalf("malformed line error should name line 3, got %v", err)
	}
	if _, err := readProfile(filepath.Join(t.TempDir(), "missing.out")); err == nil {
		t.Fatal("missing file: want an error")
	}
}

func TestRelativize(t *testing.T) {
	p, err := parseProfile(strings.NewReader(
		"mode: set\nexample.com/m/a.go:1.1,2.2 1 1\nexample.com/m/sub/b.go:1.1,2.2 1 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.relativize("example.com/m"); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.blocks["a.go"]; !ok {
		t.Fatalf("a.go missing: %v", p.blocks)
	}
	if _, ok := p.blocks["sub/b.go"]; !ok {
		t.Fatalf("sub/b.go missing: %v", p.blocks)
	}

	p, _ = parseProfile(strings.NewReader("mode: set\nexample.com/other/a.go:1.1,2.2 1 1\n"))
	if err := p.relativize("example.com/m"); err == nil {
		t.Fatal("module prefix mismatch: want an error")
	}
	// A module whose path is a prefix of another's is not a match.
	p, _ = parseProfile(strings.NewReader("mode: set\nexample.com/mx/a.go:1.1,2.2 1 1\n"))
	if err := p.relativize("example.com/m"); err == nil {
		t.Fatal("example.com/mx is not in example.com/m: want an error")
	}
}

func TestReadModulePath(t *testing.T) {
	got, err := readModulePath(filepath.Join(fixtureDir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if got != "example.com/coverfixture" {
		t.Fatalf("module = %q", got)
	}
}
