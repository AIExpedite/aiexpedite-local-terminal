package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// What is read from the index file is what git says of it, in every form that git writes.
func TestTheIndexSaysWhatGitSaysOfIt(t *testing.T) {
	dir := filepath.Join(tempRootDir(t), "repo")
	for _, name := range []string{"a.txt", "a/b.txt", "a/b/c.txt", "left/out/x.txt", "left/out/y.txt", "with space/ü.txt", "z"} {
		wtWrite(t, filepath.Join(dir, filepath.FromSlash(name)), name+"\n")
	}
	git := func(args ...string) { t.Helper(); wtMustGit(t, dir, args...) }
	git("init", "-q")
	wtConfigRepo(t, dir)
	git("add", "-A")
	git("commit", "-q", "-m", "files")
	git("update-index", "--add", "--cacheinfo", gitlinkMode+","+wtMustGit(t, dir, "rev-parse", "HEAD")+",sub")
	ctx := inRepository(t, context.Background(), dir)
	gitDir := filepath.Join(dir, ".git")

	for _, step := range []struct {
		name   string
		make   func()
		byGit  bool // the file alone does not say it
		marked []string
	}{
		{name: "as git writes it", make: func() {}},
		{name: "with marks", make: func() {
			git("update-index", "--assume-unchanged", "a.txt")
			git("update-index", "--skip-worktree", "z")
		}, marked: []string{"a.txt", "z"}},
		{name: "version 4", make: func() { git("update-index", "--index-version", "4") }, marked: []string{"a.txt", "z"}},
		{name: "split", make: func() { git("update-index", "--split-index") }, byGit: true, marked: []string{"a.txt", "z"}},
		{name: "in one file again", make: func() { git("update-index", "--no-split-index") }, marked: []string{"a.txt", "z"}},
		{name: "sparse", make: func() { git("sparse-checkout", "set", "--cone", "--sparse-index", "a") }},
	} {
		step.make()
		raw, err := os.ReadFile(filepath.Join(gitDir, "index"))
		mustDo(t, err)
		files, ok := parseIndex(raw)
		if ok == step.byGit {
			t.Errorf("%s: read from the file = %v, want %v", step.name, ok, !step.byGit)
		}
		if step.byGit {
			if files, err = trackedFiles(ctx, dir, gitDir); err != nil {
				t.Fatalf("%s: %v", step.name, err)
			}
		}
		var got, marked []string
		for _, f := range files {
			letter := "H"
			if f.skipped {
				letter = "S"
			}
			if f.assumed {
				letter = string(letter[0] + 'a' - 'A')
			}
			if f.assumed || f.skipped {
				marked = append(marked, f.path)
			}
			got = append(got, letter+" "+f.path)
			if f.gitlink != (f.path == "sub") {
				t.Errorf("%s: gitlink of %s = %v", step.name, f.path, f.gitlink)
			}
		}
		want := splitNul(wtMustGitRaw(t, dir, "ls-files", "-v", "-z", "--sparse"))
		if !slices.Equal(got, want) {
			t.Errorf("%s: read %q, git says %q", step.name, got, want)
		}
		if step.marked != nil && !slices.Equal(marked, step.marked) {
			t.Errorf("%s: marked %q, want %q", step.name, marked, step.marked)
		}
	}
	for cut := range []int{0, 1} {
		raw, err := os.ReadFile(filepath.Join(gitDir, "index"))
		mustDo(t, err)
		if _, ok := parseIndex(raw[:len(raw)/2+cut]); ok {
			t.Error("half an index was read as a whole one")
		}
	}
}
