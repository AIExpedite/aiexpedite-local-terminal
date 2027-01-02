package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// ─── fixture ────────────────────────────────────────────────────────────────

// includeFixture is a root checkout whose `.gitignore` is rootIgnore, with a
// default branch on origin whose `.gitignore` is branchIgnore: a worktree is cut
// from the second. rootFiles are untracked files of the root checkout.
func includeFixture(t *testing.T, rootIgnore, branchIgnore string, rootFiles map[string]string) wtFixture {
	t.Helper()
	fx := newWorktreeFixture(t)
	useLineFeeds(t, fx.MainRepo)
	seed := filepath.Join(fx.Base, "seed")
	wtWrite(t, filepath.Join(seed, ".gitignore"), rootIgnore)
	wtWrite(t, filepath.Join(seed, "config", "base.json"), "{}\n")
	wtWrite(t, filepath.Join(seed, ".env.example"), "TOKEN=\n")
	wtMustGit(t, seed, "add", "-f", "-A")
	wtMustGit(t, seed, "commit", "-q", "-m", "the root's rules")
	wtMustGit(t, seed, "push", "-q", "origin", "main")
	wtMustGit(t, fx.MainRepo, "pull", "-q", "origin", "main")
	if branchIgnore != rootIgnore {
		wtWrite(t, filepath.Join(seed, ".gitignore"), branchIgnore)
		wtMustGit(t, seed, "commit", "-q", "-a", "-m", "the branch's rules")
		wtMustGit(t, seed, "push", "-q", "origin", "main")
		wtMustGit(t, fx.MainRepo, "fetch", "-q", "origin")
	}
	for name, body := range rootFiles {
		wtWrite(t, filepath.Join(fx.MainRepo, filepath.FromSlash(name)), body)
	}
	return fx
}

// useLineFeeds has the files of repo, a fresh clone, as they are committed. Setting it is
// not enough: git would take a file it had checked out with CRLF for an edited one.
func useLineFeeds(t *testing.T, repo string) {
	t.Helper()
	wtMustGit(t, repo, "config", "core.autocrlf", "false")
	wtMustGit(t, repo, "read-tree", "--empty")
	wtMustGit(t, repo, "reset", "-q", "--hard")
}

const includeTestSecret = "s3cr3t-value"

// envFixture is the card's own example: the branch does not ignore `.env.local`.
func envFixture(t *testing.T) wtFixture {
	t.Helper()
	return includeFixture(t,
		".env\n.env.local\n.env.link\nconfig/local.json\nbuild/\nsecrets/\n",
		".env\n.env.link\nconfig/local.json\nbuild/\nsecrets/\n",
		map[string]string{
			".env":              "TOKEN=" + includeTestSecret + "\n",
			".env.local":        "LOCAL=" + includeTestSecret + "\n",
			"config/local.json": "{\"local\":true}\n",
			"notes.txt":         "mine\n",
			worktreeIncludeFile: ".env*\nconfig/local.json\n",
		})
}

func mustEnsure(t *testing.T, req worktreeEnsureRequest) worktreeEnsureResult {
	t.Helper()
	res, err := ensureWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("ensureWorktree: %v", err)
	}
	return res
}

func includeReq(fx wtFixture, branch string) worktreeEnsureRequest {
	req := fx.ensureReq(branch)
	req.UseWorktreeInclude = true
	return req
}

// skipsOf is `file: reason` for each skipped file.
func skipsOf(res worktreeEnsureResult) []string {
	var out []string
	for _, s := range res.SeedSkipped {
		out = append(out, s.File+": "+s.Reason)
	}
	return out
}

func assertBody(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Fatalf("%s = %q, %v, want %q", path, got, err, want)
	}
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		t.Fatalf("%s is there, want it not copied", path)
	}
}

// assertNoPatternsLeft checks that no copy of the patterns outlives its use.
func assertNoPatternsLeft(t *testing.T) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(GetConfigDir(), snapshotTempPrefix+"*", "patterns"))
	if err != nil || len(left) != 0 {
		t.Fatalf("pattern files left behind: %v, %v", left, err)
	}
}

// onIncludeListing passes each listing of a creation through fn.
func onIncludeListing(t *testing.T, fn func(args []string, run func() (string, error)) (string, error)) {
	t.Helper()
	prev := worktreeIncludeGit
	worktreeIncludeGit = func(ctx context.Context, dir string, args ...string) (string, error) {
		return fn(args, func() (string, error) { return prev(ctx, dir, args...) })
	}
	t.Cleanup(func() { worktreeIncludeGit = prev })
}

// ─── a new worktree ─────────────────────────────────────────────────────────

func TestEnsureSeedsWhatWorktreeIncludeNames(t *testing.T) {
	fx := envFixture(t)
	makeAbsDirLink(t, filepath.Join(fx.MainRepo, ".env.link"), fx.Base)

	res := mustEnsure(t, includeReq(fx, "feature/include"))

	if !slices.Equal(res.SeededNow, []string{".env", "config/local.json"}) {
		t.Fatalf("seededNow = %q, skipped %v, notes %q", res.SeededNow, res.SeedSkipped, res.Notes)
	}
	if !maps.Equal(res.SeedSources, map[string]string{".env": "worktreeinclude", "config/local.json": "worktreeinclude"}) {
		t.Fatalf("seedSources = %v", res.SeedSources)
	}
	assertBody(t, filepath.Join(res.Path, ".env"), "TOKEN="+includeTestSecret+"\n")
	assertBody(t, filepath.Join(res.Path, "config", "local.json"), "{\"local\":true}\n")
	want := []string{".env.link: link_or_directory", ".env.local: not_ignored_in_worktree"}
	if runtime.GOOS == "windows" {
		want = want[1:] // git lists a junction as a folder, and no folder is named
	}
	if !slices.Equal(skipsOf(res), want) {
		t.Fatalf("seedSkipped = %+v, want %v", res.SeedSkipped, want)
	}
	for _, name := range []string{".env.local", ".env.link", "notes.txt"} {
		assertAbsent(t, filepath.Join(res.Path, name))
	}
	assertBody(t, filepath.Join(res.Path, ".env.example"), "TOKEN=\n")
	if state, err := wtReadState(context.Background(), res.Path); err != nil || state.Dirty {
		t.Fatalf("state = %+v, %v: a coding agent's `git add -A` would commit a seeded file", state, err)
	}
	raw, err := json.Marshal(res)
	if err != nil || strings.Contains(string(raw), includeTestSecret) {
		t.Fatalf("the answer holds a file's contents: %s, %v", raw, err)
	}
	assertNoPatternsLeft(t)
}

// The app is killed right after it copied the files. They are its own, from both
// lists, so nothing in the folder is somebody's and it is made again.
func TestAMakingCutOffAfterTheIncludedFilesIsMadeAgain(t *testing.T) {
	fx := envFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	wtWrite(t, filepath.Join(fx.MainRepo, "config", "owner.json"), "{}\n")
	wtWrite(t, filepath.Join(fx.MainRepo, ".git", "info", "exclude"), "config/owner.json\n")
	req := includeReq(fx, "feature/cut")
	req.CopyUntracked = []string{"config/owner.json"}
	killAppAt(t, req, "seeded", nil)
	assertBody(t, filepath.Join(resolvedReq(t, req).Abs, ".env"), "TOKEN="+includeTestSecret+"\n")

	res := mustEnsure(t, req)

	if !res.Created || !slices.Equal(res.SeededNow, []string{"config/owner.json", ".env", "config/local.json"}) {
		t.Fatalf("created %v, seededNow = %q, skipped %v, notes %q", res.Created, res.SeededNow, res.SeedSkipped, res.Notes)
	}
	if _, unfinished := unfinishedWorktreeAt(fx.MainRepo, resolvedReq(t, req)); unfinished {
		t.Fatal("the worktree still counts as unfinished")
	}
}

// What changed after the copy is somebody's, and the folder stays.
func TestAMakingCutOffKeepsAnIncludedFileThatWasEdited(t *testing.T) {
	fx := envFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	req := includeReq(fx, "feature/cut-edited")
	killAppAt(t, req, "seeded", nil)
	env := filepath.Join(resolvedReq(t, req).Abs, ".env")
	wtWrite(t, env, "TOKEN=edited\n")

	_, err := ensureWorktree(context.Background(), req)

	assertEnsureRule(t, err, ruleIncompleteKeepsWork)
	if !strings.Contains(err.Error(), ".env") {
		t.Fatalf("err = %v, want the file named", err)
	}
	assertBody(t, env, "TOKEN=edited\n")
}

// Without that note the files would count as somebody's after a cut, so an ensure
// that cannot write it copies nothing. What stands in the note's way here keeps it from
// being read too, so the folder waits for the ensure that can.
func TestEnsureCopiesNothingItCouldNotNote(t *testing.T) {
	fx := envFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	setForTest(t, &worktreeMarkPatience, 0)
	req := includeReq(fx, "feature/unnoted")
	wt := resolvedReq(t, req)
	mark, aside := worktreeMarkPath(wt, makingMarkSuffix), filepath.Join(fx.Base, "mark")
	copied := false
	prev := worktreeMakingStep
	setForTest(t, &worktreeMakingStep, func(step string) {
		switch step {
		case "added":
			if err := errors.Join(os.Rename(mark, aside), os.Mkdir(mark, 0o755)); err != nil {
				t.Error(err)
			}
		case "seeded":
			copied = true
		}
	})

	_, err := ensureWorktree(context.Background(), req)

	if err == nil || !strings.Contains(err.Error(), "could not be noted") || copied {
		t.Fatalf("err = %v, copied %v", err, copied)
	}
	assertAbsent(t, filepath.Join(wt.Abs, ".env"))

	worktreeMakingStep = prev
	if err := errors.Join(os.Remove(mark), os.Rename(aside, mark)); err != nil {
		t.Fatal(err)
	}
	if res := mustEnsure(t, req); !res.Created || !slices.Equal(res.SeededNow, []string{".env", "config/local.json"}) {
		t.Fatalf("created %v, seededNow = %q", res.Created, res.SeededNow)
	}
}

func TestEnsureChecksTheOwnersListAgainstTheNewWorktreeToo(t *testing.T) {
	fx := envFixture(t)
	req := fx.ensureReq("feature/owner-list")
	req.CopyUntracked = []string{".env.local", ".env"}

	res := mustEnsure(t, req)

	if !slices.Equal(res.SeededNow, []string{".env"}) || !maps.Equal(res.SeedSources, map[string]string{".env": "owner"}) {
		t.Fatalf("seededNow = %q, seedSources = %v", res.SeededNow, res.SeedSources)
	}
	if want := []worktreeSeedSkip{{File: ".env.local", Source: "owner", Reason: "not_ignored_in_worktree"}}; !slices.Equal(res.SeedSkipped, want) {
		t.Fatalf("seedSkipped = %+v, want %+v", res.SeedSkipped, want)
	}
	assertAbsent(t, filepath.Join(res.Path, ".env.local"))
	// `.worktreeinclude` names it, and nobody asked for that file to be read.
	assertAbsent(t, filepath.Join(res.Path, "config", "local.json"))
}

// The owner's entry wins over a pattern's, and only 32 files are looked at.
func TestEnsureSeedsTheOwnersFilesFirstAndOnly32(t *testing.T) {
	root := map[string]string{worktreeIncludeFile: "*.local\n"}
	for i := range 40 {
		root[fmt.Sprintf("f%02d.local", i)] = "x\n"
	}
	fx := includeFixture(t, "*.local\n", "*.local\n", root)
	req := includeReq(fx, "feature/limit")
	req.CopyUntracked = []string{"f39.local", "f39.local"}

	res := mustEnsure(t, req)

	if len(res.SeededNow) != maxSeedFiles || res.SeededNow[0] != "f39.local" || res.SeededNow[31] != "f30.local" {
		t.Fatalf("seededNow = %q", res.SeededNow)
	}
	if res.SeedSources["f39.local"] != "owner" || res.SeedSources["f00.local"] != "worktreeinclude" {
		t.Fatalf("seedSources = %v", res.SeedSources)
	}
	if len(res.SeedSkipped) != 8 || res.SeedSkipped[0] != (worktreeSeedSkip{File: "f31.local", Source: "worktreeinclude", Reason: "limit_reached"}) {
		t.Fatalf("seedSkipped = %+v", res.SeedSkipped)
	}
}

// A copied .gitignore counts for the files below it and for itself. No copy is in the open
// afterwards, where a coding agent's `git add -A` would commit it.
func TestASeededGitignoreLeavesNoCopyInTheOpen(t *testing.T) {
	const upper, lower, secret, other = "config/.gitignore", "config/sub/.gitignore", "config/secret.env", "config/local.json"
	for _, tc := range []struct {
		name            string
		files           map[string]string // in the root checkout, beside secret and other
		owners          []string
		include         string
		seeded, skipped []string
	}{
		{"its rule is about a file named before it", map[string]string{upper: "!secret.env\n"}, []string{secret, other}, upper + "\n",
			[]string{upper, other}, []string{secret + ": not_ignored_in_worktree"}},
		{"its rule is about itself", map[string]string{upper: "*\n!.gitignore\n"}, []string{secret, upper, other}, "",
			[]string{secret, other}, []string{upper + ": not_ignored_in_worktree"}},
		{"its rule is about one further down", map[string]string{upper: "!sub/\n", lower: "*.log\n", "config/sub/secret.env": "x\n"},
			[]string{lower, "config/sub/secret.env", upper, secret}, "",
			[]string{upper, secret}, []string{lower + ": not_ignored_in_worktree", "config/sub/secret.env: not_ignored_in_worktree"}},
		{"its folder is named like git's answer", map[string]string{"a:1:b/.gitignore": "!secret.env\n", "a:1:b/secret.env": "x\n"},
			[]string{"a:1:b/secret.env", "a:1:b/.gitignore"}, "",
			[]string{"a:1:b/.gitignore"}, []string{"a:1:b/secret.env: not_ignored_in_worktree"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.Contains(tc.owners[0], ":") {
				t.Skip("Windows has no such name")
			}
			root := map[string]string{secret: "TOKEN=" + includeTestSecret + "\n", other: "{}\n", worktreeIncludeFile: tc.include}
			maps.Copy(root, tc.files)
			const ignored = "config/*\na:1:b/*\n"
			fx := includeFixture(t, ignored, ignored, root)
			req := includeReq(fx, "feature/rules")
			req.CopyUntracked = tc.owners

			res := mustEnsure(t, req)

			if out := wtMustGit(t, res.Path, "status", "--porcelain", "--untracked-files=all"); out != "" {
				t.Errorf("git add -A would commit:\n%s", out)
			}
			if !slices.Equal(res.SeededNow, tc.seeded) || !slices.Equal(skipsOf(res), tc.skipped) {
				t.Errorf("seededNow = %q, want %q; seedSkipped = %q, want %q; notes %q", res.SeededNow, tc.seeded, skipsOf(res), tc.skipped, res.Notes)
			}
			for _, name := range tc.seeded {
				assertBody(t, filepath.Join(res.Path, filepath.FromSlash(name)), root[name])
			}
			for _, skip := range tc.skipped {
				name, _, _ := strings.Cut(skip, ": ")
				assertAbsent(t, filepath.Join(res.Path, filepath.FromSlash(name)))
			}
		})
	}
}

// Why an entry is not copied, one reason each. None of them fails the ensure.
func TestEnsureSaysWhyAFileWasNotSeeded(t *testing.T) {
	fx := includeFixture(t, "*.local\nsub/\n", "*.local\n", map[string]string{
		"good.local": "x\n",
		"big.local":  strings.Repeat("x", maxSeedFileBytes+1),
		"sub/a.env":  "x\n",
	})
	if err := os.Mkdir(filepath.Join(fx.MainRepo, "dir.local"), 0o755); err != nil {
		t.Fatal(err)
	}
	makeAbsDirLink(t, filepath.Join(fx.MainRepo, "link.local"), filepath.Join(fx.MainRepo, "config"))
	wtWrite(t, filepath.Join(fx.MainRepo, "config", "via.local"), "x\n")
	// On the branch, `sub` is a submodule, for whose files git does not answer.
	seed := filepath.Join(fx.Base, "seed")
	wtMustGit(t, seed, "update-index", "--add", "--cacheinfo", "160000,"+wtMustGit(t, seed, "rev-parse", "HEAD")+",sub")
	wtMustGit(t, seed, "commit", "-q", "-m", "a submodule")
	wtMustGit(t, seed, "push", "-q", "origin", "main")
	wtMustGit(t, fx.MainRepo, "fetch", "-q", "origin")

	req := fx.ensureReq("feature/reasons")
	req.CopyUntracked = []string{"good.local", "big.local", "dir.local", "link.local", "link.local/via.local", "gone.local",
		"README.md", "sub/a.env", "../demo/good.local", filepath.Join(fx.MainRepo, "good.local"), "config/.git/x.local", ""}
	res := mustEnsure(t, req)

	want := []string{"big.local: too_large", "dir.local: link_or_directory", "link.local: link_or_directory",
		"link.local/via.local: link_or_directory", "gone.local: not_in_root", "README.md: already_exists", "sub/a.env: ignore_check_failed",
		"../demo/good.local: unsafe_path", req.CopyUntracked[9] + ": unsafe_path", "config/.git/x.local: unsafe_path", ": unsafe_path"}
	if !slices.Equal(skipsOf(res), want) {
		t.Fatalf("seedSkipped =\n%s\nwant\n%s", strings.Join(skipsOf(res), "\n"), strings.Join(want, "\n"))
	}
	if !slices.Equal(res.SeededNow, []string{"good.local"}) || len(res.Notes) < len(want) {
		t.Fatalf("seededNow = %q, notes = %q", res.SeededNow, res.Notes)
	}
}

// `.worktreeinclude` is read from the root checkout as it is on disk, and only
// when it is a plain file.
func TestEnsureReadsOnlyAPlainWorktreeIncludeFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(t *testing.T, fx wtFixture, path string)
	}{
		{"a link", func(t *testing.T, fx wtFixture, path string) {
			target := filepath.Join(fx.Base, "elsewhere")
			wtWrite(t, target, ".env\n")
			if err := os.Symlink(target, path); err != nil {
				makeAbsDirLink(t, path, fx.Base) // Windows without the privilege
			}
		}},
		{"a directory", func(t *testing.T, _ wtFixture, path string) {
			wtWrite(t, filepath.Join(path, "x"), ".env\n")
		}},
		{"over 64 KiB", func(t *testing.T, _ wtFixture, path string) {
			wtWrite(t, path, ".env\n"+strings.Repeat("#", maxWorktreeIncludeBytes))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := includeFixture(t, ".env\n", ".env\n", map[string]string{".env": "x\n"})
			tc.make(t, fx, filepath.Join(fx.MainRepo, worktreeIncludeFile))

			res := mustEnsure(t, includeReq(fx, "feature/unreadable"))

			if want := []worktreeSeedSkip{{File: ".worktreeinclude", Source: "worktreeinclude", Reason: "include_file_unreadable"}}; len(res.SeededNow) != 0 || !slices.Equal(res.SeedSkipped, want) {
				t.Fatalf("seededNow = %q, seedSkipped = %+v, want %+v", res.SeededNow, res.SeedSkipped, want)
			}
		})
	}
}

// A `.worktreeinclude` that only the branch has names nothing.
func TestEnsureNeverReadsTheBranchsWorktreeInclude(t *testing.T) {
	fx := includeFixture(t, ".env\n", ".env\n", map[string]string{".env": "x\n"})
	seed := filepath.Join(fx.Base, "seed")
	wtWrite(t, filepath.Join(seed, worktreeIncludeFile), ".env\n")
	wtMustGit(t, seed, "add", "-A")
	wtMustGit(t, seed, "commit", "-q", "-m", "include")
	wtMustGit(t, seed, "push", "-q", "origin", "main")
	wtMustGit(t, fx.MainRepo, "fetch", "-q", "origin")

	res := mustEnsure(t, includeReq(fx, "feature/branch-include"))

	if _, err := os.Stat(filepath.Join(res.Path, worktreeIncludeFile)); err != nil {
		t.Fatalf("the branch's file is not in the worktree: %v", err)
	}
	if len(res.SeededNow) != 0 || len(res.SeedSkipped) != 0 {
		t.Fatalf("seededNow = %q, seedSkipped = %+v, want nothing", res.SeededNow, res.SeedSkipped)
	}
}

// A folder git ignores as a whole is never walked, so what is in it is not
// found, and a large one costs nothing.
func TestEnsureDoesNotWalkAnIgnoredFolder(t *testing.T) {
	fx := includeFixture(t, ".env\nnode_modules/\n", ".env\nnode_modules/\n",
		map[string]string{".env": "x\n", worktreeIncludeFile: ".env\n"})
	for i := range 3000 {
		name := fmt.Sprintf("%d.js", i)
		if i == 1500 {
			name = ".env"
		}
		wtWrite(t, filepath.Join(fx.MainRepo, "node_modules", "a", name), "x\n")
	}
	var candidateListings, matchings [][]string
	onIncludeListing(t, func(args []string, run func() (string, error)) (string, error) {
		if slices.Contains(args, "--exclude-standard") {
			candidateListings = append(candidateListings, args)
		} else {
			matchings = append(matchings, args)
		}
		return run()
	})

	res := mustEnsure(t, includeReq(fx, "feature/big-folder"))

	if !slices.Equal(res.SeededNow, []string{".env"}) || len(res.SeedSkipped) != 0 {
		t.Fatalf("seededNow = %q, seedSkipped = %+v", res.SeededNow, res.SeedSkipped)
	}
	if len(candidateListings) != 1 || !slices.Contains(candidateListings[0], "--directory") {
		t.Fatalf("listings = %q, want one, with --directory", candidateListings)
	}
	// And the patterns are matched against what was listed, never the whole tree.
	if len(matchings) != 1 || !slices.Contains(matchings[0], "--directory") || !slices.Equal(matchings[0][slices.Index(matchings[0], "--")+1:], []string{".env"}) {
		t.Fatalf("matchings = %q, want one of .env alone", matchings)
	}
}

// A file's name is never read as a pattern of git's.
func TestEnsureSeedsAFileNamedLikeAPattern(t *testing.T) {
	names := []string{"config/[id].local", "-dash.local"}
	if runtime.GOOS != "windows" { // which forbids the first two, and trims a space
		names = append(names, ":(glob)x.local", "back\\slash.local", " space.local")
	}
	root := map[string]string{worktreeIncludeFile: "*.local\n"}
	for _, name := range names {
		root[name] = name + "\n"
	}
	fx := includeFixture(t, "*.local\n", "*.local\n", root)

	res := mustEnsure(t, includeReq(fx, "feature/names"))

	slices.Sort(names)
	if !slices.Equal(res.SeededNow, names) {
		t.Fatalf("seededNow = %q, skipped %+v, want %q", res.SeededNow, res.SeedSkipped, names)
	}
	for _, name := range names {
		assertBody(t, filepath.Join(res.Path, filepath.FromSlash(name)), name+"\n")
	}
	req := includeReq(fx, "feature/names")
	req.Seeded = names
	for _, r := range mustEnsure(t, req).SeedReports {
		if r.State != "present" {
			t.Errorf("report = %+v, want present", r)
		}
	}
}

// What the listing cannot do skips `.worktreeinclude`, never the worktree or the
// owner's own list.
func TestEnsureSurvivesAListingItCannotUse(t *testing.T) {
	many := strings.Repeat("a.env\x00", maxIncludeCandidates+1)
	failed := &wtGitError{Args: []string{"ls-files", "--", "a-long-list-of-names"}, Stderr: "fatal: no", Err: errors.New("exit status 128")}
	for _, tc := range []struct {
		name   string
		when   string // the argument of the call that goes wrong
		out    string
		err    error
		reason string
	}{
		{"git fails", "--exclude-standard", "", failed, "listing_failed"},
		{"git fails to match", "--literal-pathspecs", "", failed, "listing_failed"},
		{"too many", "--exclude-standard", many, nil, "too_many_ignored_files"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := envFixture(t)
			onIncludeListing(t, func(args []string, run func() (string, error)) (string, error) {
				if slices.Contains(args, tc.when) {
					return tc.out, tc.err
				}
				return run()
			})
			req := includeReq(fx, "feature/listing")
			req.CopyUntracked = []string{".env"}

			res := mustEnsure(t, req)

			if want := []worktreeSeedSkip{{File: ".worktreeinclude", Source: "worktreeinclude", Reason: tc.reason}}; !slices.Equal(res.SeedSkipped, want) {
				t.Fatalf("seedSkipped = %+v, want %+v", res.SeedSkipped, want)
			}
			if !slices.Equal(res.SeededNow, []string{".env"}) {
				t.Fatalf("seededNow = %q, want the owner's file", res.SeededNow)
			}
			// The command line holds the checkout's path and up to 200 names.
			if notes := strings.Join(res.Notes, "\n"); !strings.Contains(notes, worktreeIncludeFile) || strings.Contains(notes, "a-long-list-of-names") || strings.Contains(notes, fx.MainRepo) {
				t.Fatalf("notes = %q, want why, without git's command line", res.Notes)
			}
			assertNoPatternsLeft(t)
		})
	}
}

// A later ensure copies nothing and compares as git would store the files.
func TestEnsureReportsSeededFilesByBlob(t *testing.T) {
	fx := envFixture(t)
	wtMustGit(t, fx.MainRepo, "config", "core.autocrlf", "true")
	req := includeReq(fx, "feature/reports")
	created := mustEnsure(t, req)
	req.Seeded = created.SeededNow
	env := filepath.Join(created.Path, ".env")

	report := func(want string) {
		t.Helper()
		res := mustEnsure(t, req)
		if res.Created || len(res.SeededNow) != 0 || len(res.SeedSkipped) != 0 {
			t.Fatalf("res = %+v, a later ensure only reports", res)
		}
		if len(res.SeedReports) != 2 || res.SeedReports[0] != (worktreeSeedReport{File: ".env", State: want}) ||
			res.SeedReports[1] != (worktreeSeedReport{File: "config/local.json", State: "present"}) {
			t.Fatalf("seedReports = %+v, want .env %s", res.SeedReports, want)
		}
	}
	report("present")
	wtWrite(t, env, "TOKEN="+includeTestSecret+"\r\n")
	report("present")
	wtWrite(t, env, "TOKEN=edited\n")
	report("differs")
	if err := os.Rename(filepath.Join(fx.MainRepo, ".env"), filepath.Join(fx.Base, "moved")); err != nil {
		t.Fatal(err)
	}
	report("present")
	if err := os.Remove(env); err != nil {
		t.Fatal(err)
	}
	report("missing")
	if err := os.Mkdir(env, 0o755); err != nil {
		t.Fatal(err)
	}
	report("unsafe")
}

// Patterns as people write them. git does the matching; this checks that it is
// handed the patterns whole, in more than one call.
func TestMatchWorktreeInclude(t *testing.T) {
	root := map[string]string{"a.env": "", "b.env": "", "config/a.env": "", "config/deep/a.env": "", "#odd.env": ""}
	for i := range includeBatchPaths {
		root[fmt.Sprintf("config/many/%03d.env", i)] = ""
	}
	fx := includeFixture(t, "*.env\n", "*.env\n", root)
	for _, tc := range []struct {
		name, patterns string
		want           []string
	}{
		{"a byte-order mark and CRLF", "\ufeff# mine\r\n\r\n/a.env\r\n", []string{"a.env"}},
		{"anchored", "config/a.env\n", []string{"config/a.env"}},
		{"any depth", "**/a.env\n", []string{"a.env", "config/a.env", "config/deep/a.env"}},
		{"negated", "*.env\n!a.env\n!config/many/*.env\n", []string{"#odd.env", "b.env"}},
		{"an escaped #", "\\#odd.env\n", []string{"#odd.env"}},
		{"a folder", "config/deep/\n", []string{"config/deep/a.env"}},
		{"a folder, and one of its files excepted", "config/deep/*\n!config/deep/a.env\n", nil},
		{"past the first call", "config/many/000.env\nconfig/many/199.env\n", []string{"config/many/000.env", "config/many/199.env"}},
		{"only comments", "# nothing\n\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wtWrite(t, filepath.Join(fx.MainRepo, worktreeIncludeFile), tc.patterns)
			got, err := worktreeIncludeMatches(context.Background(), wtGitReadRaw, fx.MainRepo, resolvedReq(t, fx.ensureReq("feature/x")), fx.MainRepo, maxIncludeCandidates)
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("matches = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
	assertNoPatternsLeft(t)
}

func TestReadWorktreeIncludePatterns(t *testing.T) {
	repo := tempRootDir(t)
	wtWrite(t, filepath.Join(repo, worktreeIncludeFile), "\ufeff/a.env\r\n\r\n# mine\r\n  \n!b.env\n")
	file, err := readWorktreeIncludePatterns(repo, resolvedWorktreePath{Abs: filepath.Join(repo, "wt")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = linkSafeRemoveAll(filepath.Dir(file)) }()
	assertBody(t, file, "/a.env\n!b.env\n")
	if info, err := os.Stat(file); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("mode = %v, %v, want 0600", info.Mode(), err)
	}
}

// For a file `.env` git also looks into a folder `.env.d`, where it lists a
// repository whole. Only the files git ignores one by one are ever named.
func TestMatchWorktreeIncludeNamesOnlyTheCandidates(t *testing.T) {
	fx := includeFixture(t, ".env\n", ".env\n", map[string]string{
		".env": "x\n", ".env.d/nested/a": "x\n", worktreeIncludeFile: "*\n"})
	wtMustGit(t, filepath.Join(fx.MainRepo, ".env.d", "nested"), "init", "-q")

	got, err := worktreeIncludeMatches(context.Background(), wtGitReadRaw, fx.MainRepo, resolvedReq(t, fx.ensureReq("feature/x")), fx.MainRepo, maxIncludeCandidates)
	if err != nil || !slices.Equal(got, []string{".env"}) {
		t.Fatalf("matches = %q, %v, want .env alone", got, err)
	}
}

// The names of one call stay far below what a Windows command line holds.
func TestMatchWorktreeIncludeBoundsEachCall(t *testing.T) {
	name := strings.Repeat("n", 240)
	var list strings.Builder
	for i := range 500 {
		fmt.Fprintf(&list, "%s%03d\x00", name, i)
	}
	calls, seen := 0, 0
	git := func(_ context.Context, _ string, args ...string) (string, error) {
		if slices.Contains(args, "--exclude-standard") {
			return list.String(), nil
		}
		calls++
		seen += len(args) - slices.Index(args, "--") - 1
		if size := len(strings.Join(args, " ")); size > 20_000 {
			t.Errorf("a call of %d characters", size)
		}
		return "", nil
	}
	if _, err := matchWorktreeInclude(context.Background(), git, "repo", "patterns", 500); err != nil || calls < 2 || seen != 500 {
		t.Fatalf("%d calls, %d names, %v", calls, seen, err)
	}
}

// git before 2.26 exits 0 for a file whose last matching pattern says "not
// ignored" too, so the pattern decides, and not the exit code.
func TestPathIsIgnoredReadsThePattern(t *testing.T) {
	for _, tc := range []struct {
		file, pattern, name string
		want                bool
	}{
		{".gitignore", "!/.env", ".env", false},
		{"C:/me/my-ignores", "!.env", ".env", false},
		{".gitignore", "/.env", ".env", true},
		{"config/.gitignore", "\\!odd", "config/!odd", true},
		{"config:1:x/.gitignore", "!.env", "config:1:x/.env", false},
		{"config:1:!x/.gitignore", "*", "config:1:!x/.env", true},
	} {
		answer := strings.Join([]string{tc.file, "3", tc.pattern, "./" + tc.name}, "\x00") + "\x00"
		git := func(string, ...string) (string, error) { return answer, nil }
		if got, err := pathIsIgnored(tc.name, git); err != nil || got != tc.want {
			t.Errorf("%q: ignored = %v, %v, want %v", answer, got, err, tc.want)
		}
	}
	for _, answer := range []string{"", ".gitignore\x003\x00/.env\x00"} {
		if got, err := pathIsIgnored(".env", func(string, ...string) (string, error) { return answer, nil }); err == nil {
			t.Errorf("%q: ignored = %v, want an error", answer, got)
		}
	}
	// git's "no" is exit code 1. On Windows a git killed at its deadline has it too.
	exit := exec.Command("git", "config", "--get", "aix.no-such-key").Run()
	for _, timedOut := range []bool{false, true} {
		git := func(string, ...string) (string, error) { return "", &wtGitError{Err: exit, TimedOut: timedOut} }
		if got, err := pathIsIgnored(".env", git); got || (err != nil) != timedOut {
			t.Errorf("timed out %v: ignored = %v, %v", timedOut, got, err)
		}
	}
}

// ─── a removal's snapshot ───────────────────────────────────────────────────

// includeRemoval is envFixture's worktree, seeded, and a removal request that
// saves what `.worktreeinclude` names.
func includeRemoval(t *testing.T, branch string) (wtFixture, string, worktreeRemoveRequest) {
	t.Helper()
	fx := envFixture(t)
	created := mustEnsure(t, includeReq(fx, branch))
	req := fx.snapshotReq()
	req.UseWorktreeInclude = true
	return fx, created.Path, req
}

func TestSnapshotSavesTheIgnoredFilesItsOwnerDeclared(t *testing.T) {
	fx, path, req := includeRemoval(t, "feature/snapshot-include")
	edited := "TOKEN=" + includeTestSecret + "-edited\n"
	wtWrite(t, filepath.Join(path, ".env"), edited)
	wtWrite(t, filepath.Join(path, "build", "out.js"), "built\n")
	wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n")

	res := mustRemove(t, req)

	assertSnapshotted(t, fx, res, path)
	if got := wtMustGitRaw(t, fx.MainRepo, "show", res.SnapshotRef+":.env"); got != edited {
		t.Fatalf(".env in the snapshot = %q", got)
	}
	assertNotSaved(t, fx, res.SnapshotRef, "config/local.json") // still the root's copy
	assertNotSaved(t, fx, res.SnapshotRef, "build/out.js")
	if !slices.Equal(res.SnapshotPaths, []string{".env", "untracked.txt"}) || *res.SnapshotBytes != int64(len(edited)+len("work\n")) {
		t.Fatalf("snapshotPaths = %q, snapshotBytes = %d", res.SnapshotPaths, *res.SnapshotBytes)
	}
	if *res.IgnoredDropped != 2 {
		t.Fatalf("ignoredDropped = %d, want config/local.json and build/", *res.IgnoredDropped)
	}
	raw, err := json.Marshal(res)
	if err != nil || strings.Contains(string(raw), includeTestSecret) {
		t.Fatalf("the answer holds a file's contents: %s, %v", raw, err)
	}
	assertNoPatternsLeft(t)
}

// git calls this tree clean, and it still holds the only copy of an edit.
func TestSnapshotOfATreeWhoseOnlyWorkIsADeclaredFile(t *testing.T) {
	fx, path, req := includeRemoval(t, "feature/snapshot-only-env")
	wtWrite(t, filepath.Join(path, ".env"), "TOKEN=edited\n")

	res := mustRemove(t, req)

	assertSnapshotted(t, fx, res, path)
	if !slices.Equal(res.SnapshotPaths, []string{".env"}) || !hasCheck(res, "ignored_files_snapshotted") {
		t.Fatalf("res = %+v, want .env saved alone", res)
	}

	// And a deletion of the snapshot finds and deletes it like any other.
	del := worktreeSnapshotDeleteRequest{Root: fx.Root, MainRepo: fx.MainRepo, Path: fx.wtPath("demo"), Ref: res.SnapshotRef, Commit: res.SnapshotCommit}
	want := worktreeSnapshotDeleteResult{Ref: res.SnapshotRef, Found: true, Matched: true, Deleted: true}
	if got := mustSendSnapshotDelete(t, del); got != want || len(snapshotRefsOf(t, fx)) != 0 {
		t.Fatalf("answer = %+v, refs = %v, want it deleted", got, snapshotRefsOf(t, fx))
	}
}

// Nothing declared is work here, so there is no snapshot: each file is the
// root's copy, but for its line endings, or was not asked for.
func TestSnapshotIsNotTakenOfTheRootsOwnCopies(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		ask  func(*worktreeRemoveRequest)
	}{
		{"unchanged", "TOKEN=" + includeTestSecret + "\n", nil},
		{"other line endings", "TOKEN=" + includeTestSecret + "\r\n", nil},
		{"edited, and not asked for", "TOKEN=edited\n", func(r *worktreeRemoveRequest) { r.UseWorktreeInclude = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx, path, req := includeRemoval(t, "feature/snapshot-same")
			wtMustGit(t, fx.MainRepo, "config", "core.autocrlf", "true")
			wtWrite(t, filepath.Join(path, ".env"), tc.body)
			if tc.ask != nil {
				tc.ask(&req)
			}
			res := mustRemove(t, req)
			assertRemoved(t, res, path)
			if refs := snapshotRefsOf(t, fx); len(refs) != 0 || res.SnapshotRef != "" {
				t.Fatalf("res = %+v, refs = %v, want no snapshot", res, refs)
			}
		})
	}
}

// The owner's own list, with a file no pattern finds, in a folder git ignores as
// a whole, and one in a repository inside such a folder. A name that is no
// ignored plain file of the worktree costs nothing.
func TestSnapshotSavesTheOwnersListedFiles(t *testing.T) {
	fx, path, req := includeRemoval(t, "feature/snapshot-owner")
	req.UseWorktreeInclude = false
	wtWrite(t, filepath.Join(path, "secrets", "key"), "k\n")
	wtWrite(t, filepath.Join(path, "secrets", "other"), "o\n")
	wtWrite(t, filepath.Join(path, "secrets", "big"), strings.Repeat("x", maxSeedFileBytes+1))
	nested := filepath.Join(path, "build", "tool")
	wtWrite(t, filepath.Join(nested, "x.env"), "x\n")
	wtMustGit(t, nested, "init", "-q")
	makeAbsDirLink(t, filepath.Join(path, "secrets", "link"), fx.Base)
	req.IncludeFiles = []string{"secrets/key", "build/tool/x.env", "secrets/key", "secrets/big", "secrets/link", "secrets/link/seed/README.md",
		"secrets", "gone.env", "README.md", "../demo/.env", "secrets/.git/x", ""}

	res := mustRemove(t, req)

	assertSnapshotted(t, fx, res, path)
	if !slices.Equal(res.SnapshotPaths, []string{"build/tool/x.env", "secrets/key"}) {
		t.Fatalf("snapshotPaths = %q", res.SnapshotPaths)
	}
}

// A folder that holds a tracked file in the root checkout alone. The creation found the
// file there, and in the worktree git prints the folder, and not the file in it.
func TestSnapshotFindsAFileWhoseFolderIsTrackedInTheRootOnly(t *testing.T) {
	fx := envFixture(t)
	wtWrite(t, filepath.Join(fx.MainRepo, "secrets", "tracked.txt"), "x\n")
	wtWrite(t, filepath.Join(fx.MainRepo, "secrets", "key"), "k\n")
	wtMustGit(t, fx.MainRepo, "add", "-f", "secrets/tracked.txt")
	wtMustGit(t, fx.MainRepo, "commit", "-q", "-m", "only here")
	wtWrite(t, filepath.Join(fx.MainRepo, worktreeIncludeFile), "secrets/key\n")
	created := mustEnsure(t, includeReq(fx, "feature/snapshot-root-folder"))
	if !slices.Equal(created.SeededNow, []string{"secrets/key"}) {
		t.Fatalf("premise: seededNow = %q, skipped %v", created.SeededNow, created.SeedSkipped)
	}
	wtWrite(t, filepath.Join(created.Path, "secrets", "key"), "edited\n")
	req := fx.snapshotReq()
	req.UseWorktreeInclude = true

	res := mustRemove(t, req)

	assertSnapshotted(t, fx, res, created.Path)
	if !slices.Equal(res.SnapshotPaths, []string{"secrets/key"}) {
		t.Fatalf("snapshotPaths = %q", res.SnapshotPaths)
	}
}

// A file git tracks is never one of these, even where the root checkout, on
// another branch, has other content: this tree holds no work.
func TestSnapshotIsNotTakenOfATrackedFileTheOwnerLists(t *testing.T) {
	fx, path, req := includeRemoval(t, "feature/snapshot-tracked")
	wtWrite(t, filepath.Join(fx.MainRepo, "README.md"), "another branch's\n")
	req.IncludeFiles = []string{"README.md"}
	res := mustRemove(t, req)
	assertRemoved(t, res, path)
	if refs := snapshotRefsOf(t, fx); len(refs) != 0 || res.SnapshotRef != "" {
		t.Fatalf("res = %+v, refs = %v, want no snapshot", res, refs)
	}
}

func TestSnapshotRefusesAListOverTheLimit(t *testing.T) {
	fx, path, req := includeRemoval(t, "feature/snapshot-list")
	req.IncludeFiles = make([]string, maxSeedFiles+1)
	if _, err := removeWorktree(context.Background(), req); err == nil {
		t.Fatal("33 files were accepted")
	}
	assertStillRegistered(t, fx, path)
}

// A declared file that is written while it is being saved stops the removal, as
// any other file does.
func TestSnapshotIsBusyWhenADeclaredFileChanges(t *testing.T) {
	t.Run("after it was added", func(t *testing.T) {
		fx, path, req := includeRemoval(t, "feature/snapshot-env-late")
		wtWrite(t, filepath.Join(path, ".env"), "TOKEN=one\n")
		onSnapshotAdd(t, func(worktree string) { wtWrite(t, filepath.Join(worktree, ".env"), "TOKEN=two\n") })
		res := mustRemove(t, req)
		if !res.Busy || res.BusyReason != worktreeBusyChanging {
			t.Fatalf("res = %+v, want busy changing", res)
		}
		assertNotSnapshotted(t, fx, res, path)
	})
	t.Run("after the rename", func(t *testing.T) {
		fx, path, req := includeRemoval(t, "feature/snapshot-env-trash")
		wtWrite(t, filepath.Join(path, ".env"), "TOKEN=one\n")
		prev := worktreeRemoveAfterTrashRename
		worktreeRemoveAfterTrashRename = func(entry string) { wtWrite(t, filepath.Join(entry, ".env"), "TOKEN=two\n") }
		t.Cleanup(func() { worktreeRemoveAfterTrashRename = prev })
		res := mustRemove(t, req)
		if !res.Busy || res.BusyReason != worktreeBusyChanging {
			t.Fatalf("res = %+v, want busy changing", res)
		}
		assertNotSnapshotted(t, fx, res, path)
		assertBody(t, filepath.Join(path, ".env"), "TOKEN=two\n")
	})
	t.Run("gone before it was added", func(t *testing.T) {
		fx, path, req := includeRemoval(t, "feature/snapshot-env-gone")
		wtWrite(t, filepath.Join(path, ".env"), "TOKEN=one\n")
		stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
			if slices.Contains(args, "add") {
				_ = os.Remove(filepath.Join(path, ".env"))
			}
			return run()
		})
		res := mustRemove(t, req)
		if !res.Busy || res.BusyReason != worktreeBusyChanging {
			t.Fatalf("res = %+v, want busy changing", res)
		}
		assertNotSnapshotted(t, fx, res, path)
	})
}

// A declared file that was the root's copy when the files to save were listed is
// in no snapshot, so no status would show a later edit of it.
func TestSnapshotIsBusyWhenAnUnchangedDeclaredFileIsEditedLate(t *testing.T) {
	beforeTheLastLook := func(t *testing.T, path string, edit func(worktree string)) {
		prev := worktreeRemoveBeforeCheck
		worktreeRemoveBeforeCheck = func(check string) {
			if check == "folder_not_in_use_before_delete" {
				edit(path)
			}
		}
		t.Cleanup(func() { worktreeRemoveBeforeCheck = prev })
	}
	afterTheRename := func(t *testing.T, _ string, edit func(worktree string)) { onTrashRename(t, edit) }
	for _, tc := range []struct {
		name string
		env  string // what `.env` holds before the removal; "" leaves the root's copy
		late func(t *testing.T, path string, edit func(worktree string))
	}{
		{"beside a file that is saved", "TOKEN=edited\n", beforeTheLastLook},
		{"in a tree with nothing to save", "", beforeTheLastLook},
		{"after the rename, beside a file that is saved", "TOKEN=edited\n", afterTheRename},
		{"after the rename, in a tree with nothing to save", "", afterTheRename},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx, path, req := includeRemoval(t, "feature/snapshot-late-edit")
			if tc.env != "" {
				wtWrite(t, filepath.Join(path, ".env"), tc.env)
			}
			ran := false
			tc.late(t, path, func(worktree string) {
				if !ran {
					ran = true
					wtWrite(t, filepath.Join(worktree, "config", "local.json"), "{\"late\":true}\n")
				}
			})
			res := mustRemove(t, req)
			if !ran {
				t.Fatal("the premise never ran")
			}
			assertRemoveBusy(t, res, worktreeBusyChanging)
			assertNotSnapshotted(t, fx, res, path)
			assertBody(t, filepath.Join(path, "config", "local.json"), "{\"late\":true}\n")

			res = mustRemove(t, req) // the next one saves it
			assertSnapshotted(t, fx, res, path)
			if !slices.Contains(res.SnapshotPaths, "config/local.json") {
				t.Fatalf("snapshotPaths = %q", res.SnapshotPaths)
			}
		})
	}
}

// The only work of a tree with a submodule, which the check after the rename
// reads at its new path.
func TestSnapshotOfADeclaredFileBesideASubmodule(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/snapshot-env-sub")
	wtWrite(t, filepath.Join(sw.fx.MainRepo, ".git", "info", "exclude"), "*.env\n")
	wtWrite(t, filepath.Join(sw.path, "a.env"), "mine\n")
	req := sw.fx.snapshotReq()
	req.IncludeFiles = []string{"a.env", "sub/b.env"}

	res := mustRemove(t, req)

	assertSnapshotted(t, sw.fx, res, sw.path)
	if !slices.Equal(res.SnapshotPaths, []string{"a.env"}) {
		t.Fatalf("snapshotPaths = %q", res.SnapshotPaths)
	}
}

// Saving a declared file is no reason to delete a repository made over tracked
// files, whose history no snapshot holds.
func TestSnapshotOfADeclaredFileKeepsARepositoryOverTrackedFiles(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/snapshot-env-nested", map[string]string{"lib/a.txt": "a\n"}, nil)
	wtWrite(t, filepath.Join(fx.MainRepo, ".git", "info", "exclude"), "*.env\n")
	wtMustGit(t, filepath.Join(path, "lib"), "init", "-q")
	wtWrite(t, filepath.Join(path, "lib", "b.env"), "mine\n")
	req := fx.snapshotReq()
	req.IncludeFiles = []string{"lib/b.env"}

	assertSnapshotKept(t, fx, mustRemove(t, req), path, keptCodeNestedRepository)
}

// Whoever deletes a feature, or a folder that git does not know, was told that ignored
// files go too. So neither reads, saves or waits for a declared one, and the answer is the
// one without them.
func TestConfirmedDeletesNeverLookAtDeclaredFiles(t *testing.T) {
	sources := map[string]any{"includeFiles": []string{".env"}, "useWorktreeInclude": true}
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, path string)
		ask     map[string]any
	}{
		"unregistered": {func(t *testing.T, path string) { mustDo(t, os.Remove(filepath.Join(path, ".git"))) },
			map[string]any{"discardUnregistered": true}},
		"changes": {func(t *testing.T, path string) { wtWrite(t, filepath.Join(path, "untracked.txt"), "work\n") },
			map[string]any{"discardChanges": true}},
	} {
		t.Run(name, func(t *testing.T) {
			discard := func(extra map[string]any) map[string]any {
				fx, path, _ := includeRemoval(t, "feature/discard-declared")
				tc.prepare(t, path)
				wtWrite(t, filepath.Join(path, ".env"), "TOKEN=edited\n")
				ask := maps.Clone(tc.ask)
				maps.Copy(ask, extra)
				late := false
				onTrashRename(t, func(entry string) {
					late = true
					wtWrite(t, filepath.Join(entry, ".env"), "TOKEN=late\n")
				})
				answer, err := wireRemove(t, fx, fx.wtPath("demo"), ask)
				mustDo(t, err)
				assertAbsent(t, path)
				if refs := snapshotRefsOf(t, fx); answer["removed"] != true || len(refs) != 0 || !late && name != "unregistered" {
					t.Fatalf("answer = %v, refs = %v, want removed and nothing saved", answer, refs)
				}
				reapWorktreeTrash(fx.Root)
				if left := trashEntryNames(t, fx.Root); len(left) != 0 {
					t.Fatalf("the reaper left %v", left)
				}
				return answer
			}
			without, with := discard(nil), discard(sources)
			if !slices.Equal(slices.Sorted(maps.Keys(without)), slices.Sorted(maps.Keys(with))) ||
				fmt.Sprint(without["checksPassed"]) != fmt.Sprint(with["checksPassed"]) || fmt.Sprint(without["dirtyPaths"]) != fmt.Sprint(with["dirtyPaths"]) {
				t.Fatalf("the answer changed:\n%v\n%v", without, with)
			}
		})
	}
}

// No status shows a changed `.env`. So its owner is told of it before they give the folder
// up, and what they give up is what they were told of.
func TestAReviewNamesAChangedDeclaredFile(t *testing.T) {
	fx, path, _ := includeRemoval(t, "feature/review-declared")
	rel, env := fx.wtPath("demo"), filepath.Join(path, ".env")
	ask := func(extra map[string]any) map[string]any {
		t.Helper()
		maps.Copy(extra, map[string]any{"includeFiles": []string{".env"}, "useWorktreeInclude": true})
		answer, err := wireRemove(t, fx, rel, extra)
		mustDo(t, err)
		return answer
	}
	reportOf := func(answer map[string]any) map[string]any {
		t.Helper()
		report, _ := answer["report"].(map[string]any)
		if report == nil || answer["removed"] == true {
			t.Fatalf("answer = %v, want a report and the folder", answer)
		}
		return report
	}
	assertNamesEnv := func(report map[string]any) {
		t.Helper()
		if fmt.Sprintf("%v %v %v", report["dirtyCount"], report["dirtySample"], report["keptReason"]) != "1 [!! .env] uncommitted_work" {
			t.Fatalf("report = %v, want .env named, and counted", report)
		}
	}
	discard := func(report map[string]any) map[string]any {
		t.Helper()
		return ask(map[string]any{"discardUncommitted": true, "expectDigest": report["digest"], "expectHead": report["head"]})
	}
	review := func() map[string]any { t.Helper(); return reportOf(ask(map[string]any{"reportOnly": true})) }

	untouched := review()
	if untouched["dirtyCount"] != 0.0 || untouched["keptReason"] != nil || untouched["digest"] != reviewOf(t, fx, rel).Digest {
		t.Fatalf("report = %v, want the one that is given without declared files", untouched)
	}
	wtWrite(t, env, "TOKEN=edited\n")
	edited := review()
	assertNamesEnv(edited)
	if reviewOf(t, fx, rel).Digest != untouched["digest"] {
		t.Fatal("a server that names no declared files gets another digest than before")
	}

	for why, report := range map[string]map[string]any{"it was the root's copy then": untouched, "it was edited again": edited} {
		wtWrite(t, env, "TOKEN=edited again\n")
		answer := discard(report)
		if answer["keptCode"] != keptCodeChangedSinceReview {
			t.Fatalf("%s: answer = %v, want it kept for that", why, answer)
		}
		assertNamesEnv(reportOf(answer))
	}

	late := true
	onTrashRename(t, func(entry string) {
		if late {
			late = false
			wtWrite(t, filepath.Join(entry, ".env"), "TOKEN=late\n")
		}
	})
	answer := discard(review())
	if raw, err := os.ReadFile(env); late || err != nil || string(raw) != "TOKEN=late\n" || answer["keptCode"] != keptCodeChangedSinceReview {
		t.Fatalf("answer = %v, .env = %q (%v), want the folder back with what was written during the move", answer, raw, err)
	}
	if answer = discard(reportOf(answer)); answer["removed"] != true {
		t.Fatalf("answer = %v, want it removed", answer)
	}
	assertAbsent(t, path)
	if refs := snapshotRefsOf(t, fx); len(refs) != 0 {
		t.Fatalf("a discard saved %v", refs)
	}
}

// The owner is told when it cannot be known whether there is such a file, and can give the
// folder up all the same.
func TestAReviewSaysThatDeclaredFilesCannotBeListed(t *testing.T) {
	fx, path, _ := includeRemoval(t, "feature/review-unlisted")
	wtWrite(t, filepath.Join(path, ".env"), "TOKEN=edited\n")
	req := fx.removeReq(fx.wtPath("demo"))
	req.ReportOnly, req.UseWorktreeInclude = true, true
	named := mustRemove(t, req).Report
	var out string
	var err error
	stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
		if slices.Contains(args, "--exclude-standard") {
			return out, "", err
		}
		return run()
	})

	err = &wtGitError{Args: []string{"test"}, Err: errors.New("killed"), TimedOut: true}
	assertRemoveBusy(t, mustRemove(t, req), worktreeBusyStatusTimeout)

	out, err = strings.Repeat("a.env\x00", maxIncludeCandidatesAtRemoval+1), nil
	res := mustRemove(t, req)
	if res.Report == nil || *res.Report.DirtyCount != 0 || res.Report.KeptCode != keptCodeSnapshotTooLarge || !strings.Contains(res.Detail, ".env") {
		t.Fatalf("res = %+v, report = %+v, want it said", res, res.Report)
	}
	for _, report := range []*worktreeRemoveReport{named, res.Report} {
		discard := fx.discardReq(fx.wtPath("demo"), report)
		discard.UseWorktreeInclude = true
		if got := mustRemove(t, discard); got.Removed != (report != named) {
			t.Fatalf("res = %+v, want it removed only with the review that said so", got)
		}
	}
	assertAbsent(t, path)
}

// git answers for no path in a submodule: that names no work, and stops nothing.
func TestIgnoredFilesToSaveSkipsASubmodulesFile(t *testing.T) {
	fx, path, _ := includeRemoval(t, "feature/snapshot-in-submodule")
	wtMustGit(t, path, "update-index", "--add", "--cacheinfo", "160000,"+wtMustGit(t, path, "rev-parse", "HEAD")+",sub")
	wtWrite(t, filepath.Join(path, "sub", "a.env"), "x\n")
	wtWrite(t, filepath.Join(path, "secrets", "key"), "k\n")
	wt, err := resolveWorktreePath(fx.Root, path)
	if err != nil {
		t.Fatal(err)
	}
	save, err := ignoredFilesToSave(context.Background(), fx.MainRepo, wt, worktreeRemoveRequest{IncludeFiles: []string{"sub/a.env", "secrets/key"}})
	if err != nil || !slices.Equal(save, []string{"secrets/key"}) {
		t.Fatalf("save = %q, %v, want secrets/key alone", save, err)
	}
}

// Not knowing whether a declared file holds work keeps the folder.
func TestSnapshotKeepsAFolderWhoseDeclaredFilesCannotBeListed(t *testing.T) {
	gitFails := func(timedOut bool) error {
		return &wtGitError{Args: []string{"test"}, Stderr: "fatal: no", Err: errors.New("exit status 128"), TimedOut: timedOut}
	}
	fx, path, req := includeRemoval(t, "feature/snapshot-unlisted")
	req.IncludeFiles = []string{".env"}
	wtWrite(t, filepath.Join(path, ".env"), "TOKEN=edited\n")
	for _, tc := range []struct {
		name, when, out string
		err             error
		code            string // "" is busy: it is asked again
	}{
		{"git fails", "ls-files", "", gitFails(false), keptCodeSnapshotFailed},
		{"too many", "--exclude-standard", strings.Repeat("a.env\x00", maxIncludeCandidatesAtRemoval+1), nil, keptCodeSnapshotTooLarge},
		{"out of time", "ls-files", "", gitFails(true), ""},
		{"the ignore check fails", "check-ignore", "", gitFails(false), keptCodeSnapshotFailed},
		{"the ignore check runs out of time", "check-ignore", "", gitFails(true), ""},
		{"the add fails", "update-index", "", gitFails(false), keptCodeSnapshotFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
				if slices.Contains(args, tc.when) {
					return tc.out, "", tc.err
				}
				return run()
			})
			res := mustRemove(t, req)
			if tc.code == "" {
				assertRemoveBusy(t, res, worktreeBusyStatusTimeout)
				assertNotSnapshotted(t, fx, res, path)
				return
			}
			assertSnapshotKept(t, fx, res, path, tc.code)
		})
	}
}

// A `.worktreeinclude` no creation reads names nothing at a removal either, and
// a folder of somebody else's that git ignores stops neither.
func TestSnapshotIsNotStoppedByWhatNamesNoFile(t *testing.T) {
	t.Run("a directory for a pattern file", func(t *testing.T) {
		fx, path, req := includeRemoval(t, "feature/snapshot-dir-include")
		include := filepath.Join(fx.MainRepo, worktreeIncludeFile)
		if err := errors.Join(os.Remove(include), os.Mkdir(include, 0o755)); err != nil {
			t.Fatal(err)
		}
		assertRemoved(t, mustRemove(t, req), path)
	})
	t.Run("an ignored folder nobody may read", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("every folder is readable here")
		}
		_, path, req := includeRemoval(t, "feature/snapshot-unreadable")
		data := filepath.Join(path, "build")
		if err := os.Mkdir(data, 0); err != nil {
			t.Fatal(err)
		}
		res := mustRemove(t, req)
		t.Cleanup(func() {
			// Wherever the removal moved it.
			_ = filepath.WalkDir(filepath.Dir(filepath.Dir(filepath.Dir(path))), func(p string, d os.DirEntry, err error) error {
				if d != nil && d.IsDir() && d.Name() == "build" {
					_ = os.Chmod(p, 0o755)
				}
				return nil
			})
		})
		if !res.Removed {
			t.Fatalf("res = %+v, want removed", res)
		}
	})
}

// ─── the wire ───────────────────────────────────────────────────────────────

// Through the device command, as terminal-service sends and reads it (T6.3).
// The names and words are stored by terminal-service: the literals ARE the
// assertion.
func TestWorktreeIncludeOnTheWire(t *testing.T) {
	fx := envFixture(t)
	send := func(command string, extra map[string]any) map[string]any {
		t.Helper()
		args := map[string]any{"root": fx.Root, "mainRepo": fx.MainRepo, "path": fx.wtPath("demo"), "remote": "origin", "defaultBranch": fx.Default}
		maps.Copy(args, extra)
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		out, err := runWorktreeDeviceCommand(context.Background(), commandMsg{Command: command, Args: []string{string(raw)}})
		if err != nil {
			t.Fatalf("%s: %v", command, err)
		}
		var answer map[string]any
		if err := json.Unmarshal([]byte(out), &answer); err != nil {
			t.Fatalf("answer %q: %v", out, err)
		}
		return answer
	}

	created := send(worktreeEnsureCommand, map[string]any{"branch": "feature/wire", "fetch": false,
		"copyUntracked": []string{".env.local", "config/local.json"}, "useWorktreeInclude": true})
	for field, want := range map[string]string{
		"seededNow":   `["config/local.json",".env"]`,
		"seedSources": `{".env":"worktreeinclude","config/local.json":"owner"}`,
		"seedSkipped": `[{"file":".env.local","reason":"not_ignored_in_worktree","source":"owner"}]`,
	} {
		if got, err := json.Marshal(created[field]); err != nil || string(got) != want {
			t.Errorf("%s = %s, %v, want %s", field, got, err, want)
		}
	}

	path, _ := created["path"].(string)
	wtWrite(t, filepath.Join(path, ".env"), "TOKEN=edited\n")
	wtWrite(t, filepath.Join(path, "secrets", "key"), "k\n")
	removed := send(worktreeRemoveCommand, map[string]any{"snapshotUncommitted": true, "useWorktreeInclude": true, "includeFiles": []string{"secrets/key"}})
	if removed["removed"] != true || fmt.Sprint(removed["snapshotPaths"]) != "[.env secrets/key]" {
		t.Fatalf("answer = %v, want both files saved", removed)
	}
}

// git exits 0 when it leaves out a file whose name it refuses, as this one.
func TestSnapshotKeepsAFolderForADeclaredFileThatGitRefuses(t *testing.T) {
	const name = "conf/git~1" // what Windows calls a .git there
	fx := includeFixture(t, "git~1\n", "git~1\n", nil)
	created := mustEnsure(t, includeReq(fx, "feature/refused-name"))
	wtWrite(t, filepath.Join(created.Path, name), "only here\n")
	req := fx.snapshotReq()
	req.IncludeFiles = []string{name}

	res := mustRemove(t, req)

	assertKept(t, res, keptReasonUncommittedWork, keptCodeSnapshotFailed, created.Path)
	if !strings.Contains(res.Detail, "git did not take "+name) {
		t.Errorf("detail = %s", res.Detail)
	}
	// No status lists the file, and the answer does not say that there is nothing.
	if res.DirtyCount == nil || *res.DirtyCount != 1 || !slices.Equal(res.DirtyPaths, []string{"!! " + name}) {
		t.Errorf("dirtyCount = %v, dirtyPaths = %q", res.DirtyCount, res.DirtyPaths)
	}
	if refs := snapshotRefsOf(t, fx); len(refs) != 0 {
		t.Errorf("a folder that stayed left the snapshots %v", refs)
	}
}

// The snapshot of a worktree holds no file of another one inside it.
func TestADeclaredFileOfAWorktreeInside(t *testing.T) {
	for _, c := range []struct {
		name, outer, inner string // what each .env holds, "" for the root's
		kept               bool
	}{
		{name: "its own", inner: "TOKEN=only here\n", kept: true},
		{name: "the root's"},
		{name: "the outer one's", outer: "TOKEN=edited\n", inner: "TOKEN=edited\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			isolateTrashRoots(t)
			fx, path, req := includeRemoval(t, "feature/inside")
			ignoredPlace(t, fx)
			inner := addInnerWorktree(t, fx, path, "helper", "helper")
			roots, err := os.ReadFile(filepath.Join(fx.MainRepo, ".env"))
			mustDo(t, err)
			for dir, body := range map[string]string{path: c.outer, inner: c.inner} {
				if body == "" {
					body = string(roots)
				}
				wtWrite(t, filepath.Join(dir, ".env"), body)
			}
			review, files, code := fx.removeReq(fx.wtPath("demo")), 0, ""
			review.ReportOnly, review.UseWorktreeInclude = true, true
			if c.kept {
				files, code = 1, keptCodeNestedRepository
			}
			if seen := mustRemove(t, review); seen.Report.KeptCode != code || !strings.Contains(seen.Detail, fmt.Sprintf("with %d uncommitted file(s)", files)) {
				t.Fatalf("report = %+v, detail = %s", seen.Report, seen.Detail)
			}

			res := mustRemove(t, req)

			if !c.kept {
				assertRemoved(t, res, path)
				return
			}
			assertKept(t, res, keptReasonUncommittedWork, keptCodeNestedRepository, path)
			if !strings.Contains(res.Detail, ".env") || !strings.Contains(res.Detail, "helper") {
				t.Errorf("detail = %s", res.Detail)
			}
		})
	}
}
