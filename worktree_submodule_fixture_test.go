package main

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// The submodule fixtures (newSubmoduleWorktree, newNestedSubmoduleWorktree) are
// built by git and ensure ONCE per test binary and copied for each test.
// Building one costs some forty git processes and a submodule clone, close to
// three seconds a test on Windows (four for the nested one), and some
// thirty-five tests use them.
//
// A copy differs from a layout built in place in exactly one way: the commit
// that adds the submodule records the TEMPLATE's url in `.gitmodules`, because
// that commit is copied, not made again. Everything else that names a path
// (each repository's config, the worktree's `.git` file, its admin record's
// `gitdir`, the submodule's own remote) is rewritten to the copy while it is
// copied, and a global `url.<copy>.insteadOf <template>` sends any read of the
// recorded url to the copy's own repositories, so no test can reach the
// template or another test's copy through it. HOME is sandboxed for the whole
// test binary, so the global setting never reaches a real config.
// TestSubmoduleFixtureCopyMatchesTheBuiltOne holds a copy against the layout
// built in place.

// wtSubmoduleTemplateBranch is the branch the templates are ensured on; each
// copy renames it to the branch its test asked for.
const wtSubmoduleTemplateBranch = "feature/fixture-template"

type wtWorktreeTemplate struct {
	mu    sync.Mutex
	built bool
	base  string
	rel   string // the worktree, relative to base
	live  string // the one copy whose url redirect is set, until its test ends
}

var (
	wtSubmoduleTemplate       wtWorktreeTemplate
	wtNestedSubmoduleTemplate wtWorktreeTemplate
)

// ensureBuilt builds the template with the first test that needs it. A build
// that fails fails that test and is tried again by the next one.
func (tpl *wtWorktreeTemplate) ensureBuilt(t *testing.T, build func(t *testing.T, fx wtFixture, branch string) string) {
	t.Helper()
	tpl.mu.Lock()
	defer tpl.mu.Unlock()
	if tpl.built {
		return
	}
	dir, err := os.MkdirTemp("", "wtsubtpl")
	if err != nil {
		t.Fatal(err)
	}
	if resolved, rerr := filepath.EvalSymlinks(dir); rerr == nil {
		dir = resolved
	}
	fx := newWorktreeFixtureAt(t, dir)
	path := build(t, fx, wtSubmoduleTemplateBranch)
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		t.Fatal(err)
	}
	tpl.base, tpl.rel, tpl.built = dir, rel, true
}

// copyFor gives the test its own copy of the template, on branch, and returns
// the fixture and the worktree's path.
func (tpl *wtWorktreeTemplate) copyFor(t *testing.T, branch string, build func(t *testing.T, fx wtFixture, branch string) string) (wtFixture, string) {
	t.Helper()
	tpl.ensureBuilt(t, build)
	base := tempRootDir(t)
	if err := wtCopyTreeWith(tpl.base, base, wtPathRewriter(tpl.base, base)); err != nil {
		t.Fatalf("copying the submodule fixture template: %v", err)
	}
	fx := wtFixtureIn(base, "main")
	allowLocalSubmoduleClones(t, fx)
	// One live copy of a template at a time. The redirect is global and keyed
	// by the template's url, so with two set git would send both copies'
	// reads to whichever it lists first. A test that needs two such
	// worktrees at once builds the second in place (buildSubmoduleWorktree).
	release, err := tpl.claim(base)
	if err != nil {
		t.Fatal(err)
	}
	redirect := "url." + filepath.ToSlash(base) + "/.insteadOf"
	t.Cleanup(func() {
		_, _ = wtGit(context.Background(), base, "config", "--global", "--unset", redirect)
		release()
	})
	wtMustGit(t, base, "config", "--global", redirect, filepath.ToSlash(tpl.base)+"/")
	path := filepath.Join(base, tpl.rel)
	// A copied index records the template's file stats; see newWorktreeFixture.
	for _, repo := range []string{
		filepath.Join(base, "seed"), fx.MainRepo, path,
		filepath.Join(path, "sub"), filepath.Join(base, "sub-seed"),
		filepath.Join(path, "sub", "inner"), filepath.Join(base, "inner-seed"),
	} {
		if _, err := os.Stat(repo); err != nil {
			continue // the plain template has no inner repository
		}
		wtMustGit(t, repo, "update-index", "-q", "--refresh")
	}
	if branch != wtSubmoduleTemplateBranch {
		wtMustGit(t, path, "branch", "-m", wtSubmoduleTemplateBranch, branch)
	}
	return fx, path
}

// claim makes base the template's one live copy, or says which copy still is.
func (tpl *wtWorktreeTemplate) claim(base string) (release func(), err error) {
	tpl.mu.Lock()
	defer tpl.mu.Unlock()
	if tpl.live != "" {
		return nil, fmt.Errorf("a copy of this submodule fixture is still live at %s: one test may hold one copy; build a second in place", tpl.live)
	}
	tpl.live = base
	return func() {
		tpl.mu.Lock()
		defer tpl.mu.Unlock()
		tpl.live = ""
	}, nil
}

// wtPathRewriter rewrites the template's base path to the copy's in every file
// that names it, in both separator forms. Three kinds of file are copied as
// they are: object stores (compressed, and content-addressed), an index
// (binary; it holds no absolute path), and a `.gitmodules` in a work tree,
// which must stay equal to the committed one or the tree reads as modified.
func wtPathRewriter(from, to string) func(rel string, read func() ([]byte, error)) ([]byte, bool, error) {
	pairs := [][2][]byte{{[]byte(filepath.ToSlash(from)), []byte(filepath.ToSlash(to))}}
	if filepath.ToSlash(from) != from {
		pairs = append(pairs, [2][]byte{[]byte(from), []byte(to)})
		// A config file writes each backslash of a value twice.
		escape := func(path string) []byte { return []byte(strings.ReplaceAll(path, `\`, `\\`)) }
		pairs = append(pairs, [2][]byte{escape(from), escape(to)})
	}
	return func(rel string, read func() ([]byte, error)) ([]byte, bool, error) {
		name := filepath.Base(rel)
		if name == ".gitmodules" || name == "index" || wtUnderObjects(rel) {
			return nil, false, nil
		}
		data, err := read()
		if err != nil {
			return nil, false, err
		}
		changed := false
		for _, pair := range pairs {
			if bytes.Contains(data, pair[0]) {
				data = bytes.ReplaceAll(data, pair[0], pair[1])
				changed = true
			}
		}
		return data, changed, nil
	}
}

func wtUnderObjects(rel string) bool {
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if part == "objects" {
			return true
		}
	}
	return false
}

// wtFixtureShape reads what a test can observe of a submodule fixture, with
// the fixture's own base path replaced by a fixed word: every repository's
// config, branch and refs, the worktree list, the status of each work tree and
// the submodule's state. Commit ids are left out: each build makes its own.
func wtFixtureShape(t *testing.T, base, path string, repos []string) []string {
	t.Helper()
	var shape []string
	add := func(label, out string) {
		for _, form := range []string{filepath.ToSlash(base), base} {
			out = strings.ReplaceAll(out, form, "<base>")
		}
		lines := strings.Split(out, "\n")
		sort.Strings(lines)
		for _, line := range lines {
			shape = append(shape, label+": "+line)
		}
	}
	for _, repo := range repos {
		rel, err := filepath.Rel(base, repo)
		if err != nil {
			t.Fatal(err)
		}
		label := filepath.ToSlash(rel)
		add(label+" config", wtMustGit(t, repo, "config", "--local", "--list"))
		add(label+" refs", wtMustGit(t, repo, "for-each-ref", "--format=%(refname) %(upstream)"))
		add(label+" head", wtMustGit(t, repo, "rev-parse", "--abbrev-ref", "HEAD"))
		if bare := wtMustGit(t, repo, "rev-parse", "--is-bare-repository"); bare == "false" {
			add(label+" status", wtMustGit(t, repo, "status", "--porcelain", "--untracked-files=all"))
		}
	}
	main := filepath.Join(base, "root", "demo")
	worktrees := wtMustGit(t, main, "worktree", "list", "--porcelain")
	var kept []string
	for _, line := range strings.Split(worktrees, "\n") {
		if !strings.HasPrefix(line, "HEAD ") {
			kept = append(kept, line)
		}
	}
	add("worktrees", strings.Join(kept, "\n"))
	// The first column is the submodule's state: a space is "checked out at
	// the recorded commit".
	for _, line := range strings.Split(wtMustGitRaw(t, path, "submodule", "status", "--recursive"), "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 {
			shape = append(shape, "submodule: "+line[:1]+" "+fields[1])
		}
	}
	return shape
}

// wtMustGitRaw is wtMustGit without trimming, for output whose leading column
// is a space.
func wtMustGitRaw(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := wtGitReadRaw(context.Background(), dir, args...)
	if err != nil {
		t.Fatalf("git %s in %s: %v", strings.Join(args, " "), dir, err)
	}
	return out
}

// wtFilesNaming lists the files under base whose bytes hold needle, outside
// object stores.
func wtFilesNaming(t *testing.T, base, needle string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(base, path)
		if d.IsDir() || wtUnderObjects(rel) {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if bytes.Contains(data, []byte(needle)) {
			found = append(found, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// A copied submodule fixture is what the built one is: the same configs, refs,
// branches, worktree records, clean trees and checked-out submodules. The
// built one is the template itself, which git and ensure made in place and
// nothing has touched since. Without this, a copy could drift from what ensure
// really makes and every test on it would be proving something about a layout
// the desktop app never produces.
func TestSubmoduleFixtureCopyMatchesTheBuiltOne(t *testing.T) {
	repos := func(base, path string, extra ...string) []string {
		list := []string{filepath.Join(base, "remote.git"), filepath.Join(base, "seed"),
			filepath.Join(base, "root", "demo"), path, filepath.Join(path, "sub"),
			filepath.Join(base, "sub.git"), filepath.Join(base, "sub-seed")}
		for _, rel := range extra {
			if filepath.IsAbs(rel) {
				list = append(list, rel)
			} else {
				list = append(list, filepath.Join(base, rel))
			}
		}
		return list
	}

	t.Run("one submodule", func(t *testing.T) {
		copied := newSubmoduleWorktree(t, wtSubmoduleTemplateBranch)
		tpl := &wtSubmoduleTemplate
		builtPath := filepath.Join(tpl.base, tpl.rel)
		want := wtFixtureShape(t, tpl.base, builtPath, repos(tpl.base, builtPath))
		got := wtFixtureShape(t, copied.fx.Base, copied.path, repos(copied.fx.Base, copied.path))
		wtAssertSameShape(t, want, got)
		if len(want) < 40 {
			t.Fatalf("the shape read is too thin to mean anything: %d lines", len(want))
		}
	})

	t.Run("a nested submodule", func(t *testing.T) {
		copied := newNestedSubmoduleWorktree(t, wtSubmoduleTemplateBranch)
		tpl := &wtNestedSubmoduleTemplate
		builtPath := filepath.Join(tpl.base, tpl.rel)
		inner := func(path string) string { return filepath.Join(path, "sub", "inner") }
		want := wtFixtureShape(t, tpl.base, builtPath,
			repos(tpl.base, builtPath, inner(builtPath), "inner.git", "inner-seed"))
		got := wtFixtureShape(t, copied.fx.Base, copied.path,
			repos(copied.fx.Base, copied.path, inner(copied.path), "inner.git", "inner-seed"))
		wtAssertSameShape(t, want, got)
		if _, err := os.Stat(filepath.Join(copied.inner, "inner.txt")); err != nil {
			t.Fatalf("the copy's nested submodule is not checked out: %v", err)
		}
		if copied.innerSeed != filepath.Join(copied.fx.Base, "inner-seed") {
			t.Fatalf("the copy names its inner seed as %q", copied.innerSeed)
		}
	})
}

func wtAssertSameShape(t *testing.T, want, got []string) {
	t.Helper()
	if strings.Join(want, "\n") == strings.Join(got, "\n") {
		return
	}
	in := func(lines []string) map[string]bool {
		set := map[string]bool{}
		for _, line := range lines {
			set[line] = true
		}
		return set
	}
	wantSet, gotSet := in(want), in(got)
	for _, line := range want {
		if !gotSet[line] {
			t.Errorf("only the built fixture has: %s", line)
		}
	}
	for _, line := range got {
		if !wantSet[line] {
			t.Errorf("only the copy has: %s", line)
		}
	}
	t.FailNow()
}

// A copy is its own: nothing in it names the template except the committed
// `.gitmodules`, a read through the url `.gitmodules` records lands on the
// copy's own submodule remote, and a push from one copy reaches neither the
// template nor a later copy. Each copy lives in its own subtest, because only
// one may be live at a time (see copyFor).
func TestSubmoduleFixtureCopyIsIndependent(t *testing.T) {
	// recordedHead reads the submodule remote's main through the url the
	// copy's `.gitmodules` records, which is the template's.
	recordedHead := func(t *testing.T, sw submoduleWorktree) string {
		t.Helper()
		recorded := wtMustGit(t, sw.path, "config", "--file", ".gitmodules", "submodule.sub.url")
		if !strings.Contains(recorded, filepath.Base(wtSubmoduleTemplate.base)) {
			t.Fatalf("fixture: .gitmodules records %q, expected the template's url", recorded)
		}
		fields := strings.Fields(wtMustGit(t, sw.fx.Base, "ls-remote", recorded, "refs/heads/main"))
		if len(fields) == 0 {
			t.Fatalf("a read through the recorded url %q named no main", recorded)
		}
		return fields[0]
	}
	var firstBase, pushed string

	t.Run("a copy and the template", func(t *testing.T) {
		first := newSubmoduleWorktree(t, "feature/copy-one")
		tplBase := wtSubmoduleTemplate.base
		firstBase = first.fx.Base
		if first.fx.Base == tplBase {
			t.Fatalf("the copy is the template: %q", tplBase)
		}
		for _, rel := range wtFilesNaming(t, first.fx.Base, filepath.Base(tplBase)) {
			if filepath.Base(rel) != ".gitmodules" {
				t.Errorf("%s in the copy still names the template", rel)
			}
		}
		if got := wtMustGit(t, first.sub, "remote", "get-url", "origin"); got != filepath.ToSlash(first.subRemote) {
			t.Fatalf("the copy's submodule fetches from %q, want its own remote %q", got, filepath.ToSlash(first.subRemote))
		}
		if got := wtMustGit(t, first.path, "rev-parse", "--abbrev-ref", "HEAD"); got != "feature/copy-one" {
			t.Fatalf("the copy is on %q, want its test's branch", got)
		}

		// A commit pushed to this copy's submodule remote.
		wtWrite(t, filepath.Join(first.subSeed, "only-first.txt"), "only in the first copy")
		wtMustGit(t, first.subSeed, "add", "-A")
		wtMustGit(t, first.subSeed, "commit", "-m", "only in the first copy")
		pushed = wtMustGit(t, first.subSeed, "rev-parse", "HEAD")
		wtMustGit(t, first.subSeed, "push", "origin", "main")
		if got := wtMustGit(t, first.subRemote, "rev-parse", "refs/heads/main"); got != pushed {
			t.Fatalf("the copy's submodule remote is at %s, want the pushed %s", got, pushed)
		}
		if got := wtMustGit(t, filepath.Join(tplBase, "sub.git"), "rev-parse", "refs/heads/main"); got == pushed {
			t.Fatal("a push in a copy reached the template's submodule remote")
		}
		// Only the copy's own remote holds the pushed commit.
		if got := recordedHead(t, first); got != pushed {
			t.Fatalf("a read through the recorded url found %s, want the copy's own %s", got, pushed)
		}

		// A second copy while this one is live would share its redirect.
		if release, err := wtSubmoduleTemplate.claim("a second copy"); err == nil {
			release()
			t.Fatal("a second copy could be claimed while the first was live")
		}
	})

	t.Run("the next copy", func(t *testing.T) {
		if pushed == "" {
			t.Skip("the first copy did not get as far as its push")
		}
		second := newSubmoduleWorktree(t, "feature/copy-two")
		if second.fx.Base == firstBase {
			t.Fatal("two copies share a base")
		}
		own := wtMustGit(t, second.subRemote, "rev-parse", "refs/heads/main")
		if own == pushed {
			t.Fatal("a push in one copy reached the next copy's submodule remote")
		}
		if got := recordedHead(t, second); got != own {
			t.Fatalf("a read through the recorded url found %s, want this copy's own %s", got, own)
		}
	})
}
