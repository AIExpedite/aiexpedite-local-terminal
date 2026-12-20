package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strconv"
	"strings"
)

// lineRange is an inclusive range of line numbers.
type lineRange struct{ start, end int }

// changedLines maps a repository-relative file to its added lines, in order.
type changedLines map[string][]lineRange

// isMeasurableGo reports whether a path is Go source a coverage profile can
// measure: a .go file that is not a test.
func isMeasurableGo(path string) bool {
	return strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go")
}

// gitDiffArgs is the fixed argument list for the changed-line diff. The
// prefixes and quotePath are pinned so a developer's git config (noprefix,
// external diff, colour) cannot change what parseDiff reads.
func gitDiffArgs(base string) ([]string, error) {
	if base == "" {
		return nil, errors.New("no base revision")
	}
	if strings.HasPrefix(base, "-") {
		return nil, fmt.Errorf("base revision %q starts with '-'", base)
	}
	return []string{
		"-c", "core.quotePath=false",
		"diff", "--unified=0", "--no-color", "--no-ext-diff",
		"--src-prefix=a/", "--dst-prefix=b/",
		base, "--", "*.go", ":!*_test.go",
	}, nil
}

// gitChangedLines runs git in dir and returns the Go lines added since base.
// git is run directly with a fixed argument list; no shell sees base.
func gitChangedLines(dir, base string) (changedLines, error) {
	args, err := gitDiffArgs(base)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git diff %s: %w: %s", base, err, strings.TrimSpace(stderr.String()))
	}
	return parseDiff(bytes.NewReader(out))
}

// parseDiff reads `git diff --unified=0` output and returns the added line
// ranges of every measurable Go file. A deleted file, a pure deletion
// (+c,0) and a file that is not measurable Go add nothing.
//
// Each hunk's body is consumed by the line counts in its header, so an added
// line whose text starts with "++ " (shown as "+++ ...") is never mistaken
// for the next file's header.
func parseDiff(r io.Reader) (changedLines, error) {
	out := changedLines{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	current := ""            // "" while the current file is skipped
	oldLeft, newLeft := 0, 0 // body lines still to come in the current hunk
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if oldLeft > 0 || newLeft > 0 {
			switch {
			case strings.HasPrefix(line, "-") && oldLeft > 0:
				oldLeft--
				continue
			case strings.HasPrefix(line, "+") && newLeft > 0:
				newLeft--
				continue
			case strings.HasPrefix(line, `\`): // "\ No newline at end of file"
				continue
			}
			return nil, fmt.Errorf("diff: hunk in %q ends early at %q", current, line)
		}
		switch {
		case strings.HasPrefix(line, "diff --git "):
			current = ""
		case strings.HasPrefix(line, "+++ "):
			name, err := diffPath(strings.TrimPrefix(line, "+++ "))
			if err != nil {
				return nil, err
			}
			current = ""
			if name != "" && isMeasurableGo(name) {
				current = name
			}
		case strings.HasPrefix(line, "@@ "):
			h, err := parseHunkHeader(line)
			if err != nil {
				return nil, err
			}
			oldLeft, newLeft = h.oldCount, h.added.end-h.added.start+1
			if current != "" && newLeft > 0 {
				out[current] = append(out[current], h.added)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if oldLeft > 0 || newLeft > 0 {
		return nil, fmt.Errorf("diff: hunk in %q is cut short", current)
	}
	for f, rs := range out {
		sort.Slice(rs, func(i, j int) bool { return rs[i].start < rs[j].start })
		out[f] = rs
	}
	return out, nil
}

// diffPath turns the name on a "+++ " line into a repository path: "" for
// /dev/null (a deleted file), the b/ prefix removed, C-quoted names unquoted.
func diffPath(s string) (string, error) {
	s = strings.TrimRight(s, "\r")
	if s == "/dev/null" {
		return "", nil
	}
	if strings.HasPrefix(s, `"`) {
		u, err := strconv.Unquote(s)
		if err != nil {
			return "", fmt.Errorf("diff: cannot unquote file name %s", s)
		}
		s = u
	}
	// git diff appends a tab after a name with a trailing space.
	s = strings.TrimRight(s, "\t")
	name, ok := strings.CutPrefix(s, "b/")
	if !ok {
		return "", fmt.Errorf("diff: file name %q has no b/ prefix", s)
	}
	return name, nil
}

// hunkHeader is "@@ -a[,b] +c[,d] @@": b removed lines, and the added lines
// c..c+d-1 (an empty range, end < start, when d == 0).
type hunkHeader struct {
	oldCount int
	added    lineRange
}

// parseHunkHeader reads a hunk header. A missing ,count means one line.
func parseHunkHeader(line string) (hunkHeader, error) {
	bad := fmt.Errorf("diff: malformed hunk header %q", line)
	fields := strings.Fields(line)
	if len(fields) < 4 || fields[0] != "@@" || fields[3] != "@@" ||
		!strings.HasPrefix(fields[1], "-") || !strings.HasPrefix(fields[2], "+") {
		return hunkHeader{}, bad
	}
	_, oldCount, err := parseHunkRange(fields[1][1:])
	if err != nil {
		return hunkHeader{}, bad
	}
	start, count, err := parseHunkRange(fields[2][1:])
	if err != nil {
		return hunkHeader{}, bad
	}
	return hunkHeader{oldCount: oldCount, added: lineRange{start: start, end: start + count - 1}}, nil
}

// parseHunkRange reads "start[,count]".
func parseHunkRange(s string) (start, count int, err error) {
	startStr, countStr, hasCount := strings.Cut(s, ",")
	if start, err = strconv.Atoi(startStr); err != nil || start < 0 {
		return 0, 0, errors.New("bad start")
	}
	count = 1
	if hasCount {
		if count, err = strconv.Atoi(countStr); err != nil || count < 0 {
			return 0, 0, errors.New("bad count")
		}
	}
	return start, count, nil
}
