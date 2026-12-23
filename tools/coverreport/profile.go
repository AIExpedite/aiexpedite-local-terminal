package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
)

// block is one statement block of a Go coverage profile:
//
//	file:startLine.startCol,endLine.endCol numStmts count
type block struct {
	startLine, startCol int
	endLine, endCol     int
	numStmts            int
	count               int64
}

// profile is a parsed coverage profile, keyed by the file name exactly as the
// profile writes it (a module import path such as example.com/m/x.go).
type profile struct {
	mode   string
	blocks map[string][]block
}

// fileCoverage is one file's statement totals.
type fileCoverage struct {
	path            string
	stmts, executed int
}

func (f fileCoverage) percent() float64 { return percent(f.executed, f.stmts) }

// percent is executed/stmts as a percentage, 0 for a file with no statements,
// which is how `go tool cover -func` prints an empty total.
func percent(executed, stmts int) float64 {
	if stmts == 0 {
		return 0
	}
	return 100 * float64(executed) / float64(stmts)
}

// readProfile parses the profile at path. A missing, empty or malformed file
// is an error: an empty report must never be read as "nothing is untested".
func readProfile(path string) (*profile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	p, err := parseProfile(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return p, nil
}

// readProfiles reads the profiles at paths into one, as if a single run had
// written it: a block several of them list counts once, executed when any
// copy ran. Every file must be readable, and all must share one mode, since
// set counts cannot be added to the others.
func readProfiles(paths []string) (*profile, error) {
	combined := &profile{blocks: map[string][]block{}}
	for i, path := range paths {
		p, err := readProfile(path)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			combined.mode = p.mode
		} else if p.mode != combined.mode {
			return nil, fmt.Errorf("%s: mode %q differs from %q", path, p.mode, combined.mode)
		}
		for file, bs := range p.blocks {
			combined.blocks[file] = append(combined.blocks[file], bs...)
		}
	}
	if err := combined.merge(); err != nil {
		return nil, err
	}
	return combined, nil
}

// writeFile writes the profile to path in the format go test writes: one
// mode line, then the blocks, sorted by file and position.
func (p *profile) writeFile(path string) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "mode: %s\n", p.mode)
	files := make([]string, 0, len(p.blocks))
	for file := range p.blocks {
		files = append(files, file)
	}
	sort.Strings(files)
	for _, file := range files {
		for _, b := range p.blocks[file] {
			fmt.Fprintf(&buf, "%s:%d.%d,%d.%d %d %d\n",
				file, b.startLine, b.startCol, b.endLine, b.endCol, b.numStmts, b.count)
		}
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

func parseProfile(r io.Reader) (*profile, error) {
	p := &profile{blocks: map[string][]block{}}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimRight(sc.Text(), "\r")
		if lineNo == 1 {
			mode, ok := strings.CutPrefix(line, "mode: ")
			if !ok || mode == "" {
				return nil, fmt.Errorf("line 1: want \"mode: <set|count|atomic>\", got %q", line)
			}
			p.mode = mode
			continue
		}
		if line == "" {
			continue
		}
		// `go test -coverprofile` over several packages writes one mode
		// line; a profile concatenated by hand repeats it. Either is fine as
		// long as the modes agree.
		if mode, ok := strings.CutPrefix(line, "mode: "); ok {
			if mode != p.mode {
				return nil, fmt.Errorf("line %d: mode %q differs from %q", lineNo, mode, p.mode)
			}
			continue
		}
		file, b, err := parseBlockLine(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNo, err)
		}
		p.blocks[file] = append(p.blocks[file], b)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if lineNo == 0 {
		return nil, errors.New("profile is empty")
	}
	if err := p.merge(); err != nil {
		return nil, err
	}
	return p, nil
}

// merge sorts every file's blocks and folds repeats into one (mergeBlocks).
func (p *profile) merge() error {
	for file, bs := range p.blocks {
		merged, err := mergeBlocks(bs, p.mode)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		p.blocks[file] = merged
	}
	return nil
}

// parseBlockLine parses "file:a.b,c.d n count". The file name may itself hold
// a colon (a Windows drive letter), so the last colon splits it off.
func parseBlockLine(line string) (string, block, error) {
	bad := func() (string, block, error) {
		return "", block{}, fmt.Errorf("malformed block %q", line)
	}
	colon := strings.LastIndexByte(line, ':')
	if colon <= 0 {
		return bad()
	}
	file, rest := line[:colon], line[colon+1:]
	fields := strings.Fields(rest)
	if len(fields) != 3 {
		return bad()
	}
	start, end, ok := strings.Cut(fields[0], ",")
	if !ok {
		return bad()
	}
	var b block
	var err error
	if b.startLine, b.startCol, err = parsePos(start); err != nil {
		return bad()
	}
	if b.endLine, b.endCol, err = parsePos(end); err != nil {
		return bad()
	}
	if b.numStmts, err = strconv.Atoi(fields[1]); err != nil || b.numStmts < 0 {
		return bad()
	}
	if b.count, err = strconv.ParseInt(fields[2], 10, 64); err != nil || b.count < 0 {
		return bad()
	}
	if b.endLine < b.startLine {
		return bad()
	}
	return file, b, nil
}

func parsePos(s string) (int, int, error) {
	l, c, ok := strings.Cut(s, ".")
	if !ok {
		return 0, 0, errors.New("no column")
	}
	line, err := strconv.Atoi(l)
	if err != nil {
		return 0, 0, err
	}
	col, err := strconv.Atoi(c)
	if err != nil {
		return 0, 0, err
	}
	return line, col, nil
}

// mergeBlocks sorts a file's blocks and folds repeats of the same block into
// one, the way `go tool cover` does (golang.org/x/tools/cover): set mode ORs
// the counts, count and atomic add them. Either way a block counts once in
// the totals, executed when any copy of it ran.
func mergeBlocks(bs []block, mode string) ([]block, error) {
	sort.Slice(bs, func(i, j int) bool {
		a, b := bs[i], bs[j]
		if a.startLine != b.startLine {
			return a.startLine < b.startLine
		}
		if a.startCol != b.startCol {
			return a.startCol < b.startCol
		}
		if a.endLine != b.endLine {
			return a.endLine < b.endLine
		}
		return a.endCol < b.endCol
	})
	out := bs[:0]
	for _, b := range bs {
		if n := len(out); n > 0 {
			last := &out[n-1]
			if last.startLine == b.startLine && last.startCol == b.startCol &&
				last.endLine == b.endLine && last.endCol == b.endCol {
				if last.numStmts != b.numStmts {
					return nil, fmt.Errorf("block %d.%d,%d.%d listed with %d and %d statements",
						b.startLine, b.startCol, b.endLine, b.endCol, last.numStmts, b.numStmts)
				}
				if mode == "set" {
					if b.count > 0 {
						last.count = 1
					}
				} else {
					last.count += b.count
				}
				continue
			}
		}
		out = append(out, b)
	}
	return out, nil
}

// relativize rewrites the profile's import-path file names to paths relative
// to the module root, the paths git and GitHub annotations use. A file outside
// the module is an error: its lines could never be matched to a change.
func (p *profile) relativize(module string) error {
	prefix := strings.TrimSuffix(module, "/") + "/"
	rel := make(map[string][]block, len(p.blocks))
	for file, bs := range p.blocks {
		r, ok := strings.CutPrefix(file, prefix)
		if !ok || r == "" {
			return fmt.Errorf("profile file %q is not in module %q", file, module)
		}
		rel[r] = bs
	}
	p.blocks = rel
	return nil
}

// files returns per-file totals, sorted by path.
func (p *profile) files() []fileCoverage {
	out := make([]fileCoverage, 0, len(p.blocks))
	for path, bs := range p.blocks {
		fc := fileCoverage{path: path}
		for _, b := range bs {
			fc.stmts += b.numStmts
			if b.count > 0 {
				fc.executed += b.numStmts
			}
		}
		out = append(out, fc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out
}

// total is the profile's statement coverage across every file, the figure
// `go tool cover -func` prints on its total: line.
func total(files []fileCoverage) (executed, stmts int) {
	for _, f := range files {
		executed += f.executed
		stmts += f.stmts
	}
	return executed, stmts
}

// readModulePath returns the module line of the go.mod at path.
func readModulePath(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if m, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			m, _, _ = strings.Cut(m, "//")
			m = strings.Trim(strings.TrimSpace(m), `"`)
			if m != "" {
				return m, nil
			}
		}
	}
	return "", fmt.Errorf("%s: no module line", path)
}
