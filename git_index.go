// File: git_index.go
// -----------------------------------------------------------------------------
// What a checkout's index says of the files it tracks, read without starting git.
//
// A removal asks it about every folder, and nearly always the answer is that there is
// nothing to look at. An index this does not understand is read with git instead
// (trackedFiles), so a wrong guess about the format costs one git call and nothing else.
// -----------------------------------------------------------------------------

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
)

// trackedFile is one entry of an index.
type trackedFile struct {
	path string // with forward slashes; a folder that a sparse index folds up ends in one
	// assumed and skipped are the two marks that have git report the file as unchanged,
	// whatever is on disk: assume-unchanged and skip-worktree.
	assumed, skipped bool
	gitlink          bool // a submodule's commit
}

// trackedFiles is the index of the checkout at dir, whose git directory is gitDir.
func trackedFiles(ctx context.Context, dir, gitDir string) ([]trackedFile, error) {
	raw, err := readIndexFile(filepath.Join(gitDir, "index"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err == nil {
		if files, ok := parseIndex(raw); ok {
			return files, nil
		}
	}
	out, err := wtRunGitRaw(ctx, dir, wtGitTimeout, append([]string{"GIT_DIR=" + gitDir, "GIT_WORK_TREE=" + dir}, wtReadOnlyGitEnv...),
		"ls-files", "-v", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	var files []trackedFile
	for _, rec := range splitNul(out) { // <letter> <mode> <id> <stage>, a tab, the path
		about, path, _ := strings.Cut(rec, "\t")
		if len(about) < 3 {
			return nil, errors.New("git ls-files answered " + rec)
		}
		letter := about[0]
		files = append(files, trackedFile{path: path, assumed: letter >= 'a' && letter <= 'z',
			skipped: letter == 'S' || letter == 's', gitlink: strings.HasPrefix(about[2:], gitlinkMode+" ")})
	}
	return files, nil
}

// parseIndex reads the entries of an index file, versions 2 to 4. ok is false for one that
// it does not understand to its last byte, and for one whose entries are partly in
// another file.
func parseIndex(raw []byte) (files []trackedFile, ok bool) {
	for _, idSize := range []int{20, 32} {
		if files, ok = parseIndexWith(raw, idSize); ok {
			return files, true
		}
	}
	return nil, false
}

func parseIndexWith(raw []byte, idSize int) ([]trackedFile, bool) {
	const header, stat = 12, 40
	end := len(raw) - idSize // the checksum
	if end < header || !bytes.HasPrefix(raw, []byte("DIRC")) {
		return nil, false
	}
	version, count := binary.BigEndian.Uint32(raw[4:]), int(binary.BigEndian.Uint32(raw[8:]))
	if version < 2 || version > 4 || count < 0 || count > end/(stat+idSize) {
		return nil, false
	}
	files := make([]trackedFile, 0, count)
	at, name := header, []byte(nil)
	for range count {
		start := at
		if at += stat + idSize + 2; at+2 > end {
			return nil, false
		}
		mode, flags := binary.BigEndian.Uint32(raw[start+24:]), binary.BigEndian.Uint16(raw[at-2:])
		f := trackedFile{assumed: flags&0x8000 != 0, gitlink: mode>>12 == 0xe}
		if flags&0x4000 != 0 {
			if version < 3 {
				return nil, false
			}
			f.skipped = binary.BigEndian.Uint16(raw[at:])&0x4000 != 0
			at += 2
		}
		kept := 0
		if version == 4 { // the name begins like the one before it, less so many bytes
			drop, n := indexVarint(raw[at:end])
			if n == 0 || drop > len(name) {
				return nil, false
			}
			at, kept = at+n, len(name)-drop
		}
		length := bytes.IndexByte(raw[at:end], 0)
		if length < 0 {
			return nil, false
		}
		name = append(name[:kept:kept], raw[at:at+length]...)
		at += length + 1
		if version < 4 { // filled up with zeros to a multiple of eight
			at = start + (at-start+7)/8*8
		}
		f.path = string(name)
		files = append(files, f)
	}
	for at < end {
		if at+8 > end {
			return nil, false
		}
		// An extension in small letters changes what the entries mean. The one of a sparse
		// index does not for what is read here.
		if sign := raw[at : at+4]; (sign[0] < 'A' || sign[0] > 'Z') && string(sign) != "sdir" {
			return nil, false
		}
		at += 8 + int(binary.BigEndian.Uint32(raw[at+4:]))
	}
	return files, at == end
}

// indexVarint is a number as version 4 of an index writes it, and how many bytes it took.
func indexVarint(raw []byte) (value, size int) {
	for i, c := range raw {
		if i == 5 {
			break
		}
		value = value<<7 | int(c&0x7f)
		if c&0x80 == 0 {
			return value, i + 1
		}
		value++
	}
	return 0, 0
}
