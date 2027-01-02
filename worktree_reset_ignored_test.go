package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// A branch reset whose target ignores less than the branch did, on real
// repositories.

// exposedTestFiles are the copied files of exposedFixture, each ignored by a rule
// of its own.
var exposedTestFiles = map[string]string{
	".env":              "TOKEN=" + includeTestSecret + "\n",
	"config/local.json": "{\"key\":\"" + includeTestSecret + "\"}\n", // by config/.gitignore
	"secrets/key":       includeTestSecret + "\n",                    // by its folder
	"keep.env":          "KEEP=" + includeTestSecret + "\n",
}

// exposedFixture is the worktree of a feature that is being regenerated, seeded
// with exposedTestFiles, whose remote branch is then pointed at a commit whose
// root .gitignore is after and that has no other.
func exposedFixture(t *testing.T, after string) (fx wtFixture, path, oldTip, target string) {
	t.Helper()
	fx = newWorktreeFixture(t)
	useLineFeeds(t, fx.MainRepo)
	fx.publish(t, func(seed string) {
		wtWrite(t, filepath.Join(seed, ".gitignore"), "/.env\n/keep.env\n/secrets/\n")
		wtWrite(t, filepath.Join(seed, "config", ".gitignore"), "local.json\n")
		wtWrite(t, filepath.Join(seed, "config", "base.json"), "{}\n")
		wtMustGit(t, seed, "add", "-A")
	})
	wtMustGit(t, fx.MainRepo, "pull", "-q", "origin", "main")
	for name, body := range exposedTestFiles {
		wtWrite(t, filepath.Join(fx.MainRepo, filepath.FromSlash(name)), body)
	}
	wtWrite(t, filepath.Join(fx.MainRepo, worktreeIncludeFile), "*.env\nconfig/local.json\n")
	req := exposedReq(fx)
	req.ResetBranchToRemote = false
	created := mustEnsure(t, req)
	if len(created.SeededNow) != len(exposedTestFiles) {
		t.Fatalf("premise: seededNow = %q, skipped %v", created.SeededNow, created.SeedSkipped)
	}
	oldTip = commitIn(t, created.Path, "discarded.txt")
	target = fx.publish(t, func(seed string) {
		wtWrite(t, filepath.Join(seed, ".gitignore"), after)
		wtMustGit(t, seed, "add", ".gitignore")
		wtMustGit(t, seed, "rm", "-q", "config/.gitignore")
	})
	return fx, created.Path, oldTip, target
}

// exposedReq is the reset of exposedFixture's worktree, with both sources.
func exposedReq(fx wtFixture) worktreeEnsureRequest {
	req := fx.resetReq()
	req.UseWorktreeInclude = true
	req.CopyUntracked = []string{"secrets/key"}
	return req
}

// assertExposedFilesIn checks which of exposedTestFiles the worktree holds, each
// with the root's content, and that the root checkout has them all.
func assertExposedFilesIn(t *testing.T, fx wtFixture, path string, want ...string) {
	t.Helper()
	for name, body := range exposedTestFiles {
		assertBody(t, filepath.Join(fx.MainRepo, filepath.FromSlash(name)), body)
		if full := filepath.Join(path, filepath.FromSlash(name)); slices.Contains(want, name) {
			assertBody(t, full, body)
		} else {
			assertAbsent(t, full)
		}
	}
}

// assertTellsNoSecret checks that neither answer nor error holds a file's content,
// and that the app keeps no copy of one.
func assertTellsNoSecret(t *testing.T, res worktreeEnsureResult, err error) {
	t.Helper()
	raw, jerr := json.Marshal(res)
	if jerr != nil || strings.Contains(string(raw), includeTestSecret) {
		t.Fatalf("the answer holds a file's contents: %s, %v", raw, jerr)
	}
	if err != nil && strings.Contains(err.Error(), includeTestSecret) {
		t.Fatalf("the error holds a file's contents: %v", err)
	}
	assertNoSnapshotLeftovers(t)
	assertNoPatternsLeft(t)
}

func TestEnsureResetTakesOutTheRootsCopiesItsTargetDoesNotIgnore(t *testing.T) {
	fx, path, oldTip, target := exposedFixture(t, "/keep.env\n")
	var atTheMove []string
	prev := worktreeResetBeforeMove
	worktreeResetBeforeMove = func() {
		for name := range exposedTestFiles {
			if _, err := os.Lstat(filepath.Join(path, filepath.FromSlash(name))); err == nil {
				atTheMove = append(atTheMove, name)
			}
		}
	}
	t.Cleanup(func() { worktreeResetBeforeMove = prev })

	res, err := ensureWorktree(context.Background(), exposedReq(fx))

	assertResetTo(t, fx, res, err, target)
	if !slices.Equal(atTheMove, []string{"keep.env"}) {
		t.Fatalf("in the worktree when the branch moved: %q; an app killed there leaves them in the open", atTheMove)
	}
	assertExposedFilesIn(t, fx, path, "keep.env")
	want := []worktreeSeedSkip{
		{File: "secrets/key", Source: "owner", Reason: "not_ignored_in_worktree"},
		{File: ".env", Source: "worktreeinclude", Reason: "not_ignored_in_worktree"},
		{File: "config/local.json", Source: "worktreeinclude", Reason: "not_ignored_in_worktree"},
	}
	if !slices.Equal(res.SeedSkipped, want) || len(res.SeededNow) != 0 {
		t.Fatalf("seedSkipped = %+v, seededNow = %q, want %+v", res.SeedSkipped, res.SeededNow, want)
	}
	if notes := strings.Join(res.Notes, "\n"); !strings.Contains(notes, "secrets/key, .env, config/local.json") || strings.Contains(notes, "keep.env") {
		t.Fatalf("notes = %q, want the three files named", res.Notes)
	}
	if res.BranchResetFrom != oldTip || localBranchSha(t, fx, fx.rescueRef()) != oldTip {
		t.Fatalf("res = %+v, want the old tip saved", res)
	}
	assertTellsNoSecret(t, res, err)
	assertRemovable(t, fx)
}

// Files nobody else has, or that are not plain files, are a person's to decide on.
func TestEnsureResetRefusesAFileOnlyThisWorktreeHas(t *testing.T) {
	for name, tc := range map[string]struct {
		file   string
		change func(t *testing.T, fx wtFixture, path string)
		ask    func(*worktreeEnsureRequest)
	}{
		"an edited copy": {file: ".env", change: func(t *testing.T, _ wtFixture, path string) {
			wtWrite(t, filepath.Join(path, ".env"), "TOKEN="+includeTestSecret+"-edited\n")
		}},
		"an edited copy in a folder": {file: "config/local.json", change: func(t *testing.T, _ wtFixture, path string) {
			wtWrite(t, filepath.Join(path, "config", "local.json"), "{\"edited\":\""+includeTestSecret+"\"}\n")
		}},
		"one the root checkout does not have": {file: "secrets/mine", change: func(t *testing.T, _ wtFixture, path string) {
			wtWrite(t, filepath.Join(path, "secrets", "mine"), includeTestSecret)
		}, ask: func(r *worktreeEnsureRequest) { r.CopyUntracked = append(r.CopyUntracked, "secrets/mine") }},
		"a link": {file: "secrets/link", change: func(t *testing.T, fx wtFixture, path string) {
			makeAbsDirLink(t, filepath.Join(path, "secrets", "link"), filepath.Join(fx.Base, "seed"))
		}, ask: func(r *worktreeEnsureRequest) { r.CopyUntracked = append(r.CopyUntracked, "secrets/link") }},
	} {
		t.Run(name, func(t *testing.T) {
			fx, path, oldTip, _ := exposedFixture(t, "/keep.env\n")
			tc.change(t, fx, path)
			before := treeOf(t, path)
			req := exposedReq(fx)
			if tc.ask != nil {
				tc.ask(&req)
			}

			res, err := ensureWorktree(context.Background(), req)

			assertEnsureRule(t, err, ruleResetBlockedDirty)
			if !strings.Contains(err.Error(), tc.file) || !strings.Contains(err.Error(), "does not ignore") || strings.Contains(err.Error(), "keep.env") {
				t.Fatalf("the refusal does not name %s and why: %v", tc.file, err)
			}
			assertNotReset(t, fx, res, oldTip)
			assertSameTree(t, "the worktree", before, treeOf(t, path))
			assertTellsNoSecret(t, res, err)
		})
	}
}

// Wherever git finds a rule that still covers a file, the file stays.
func TestEnsureResetLeavesAFileThatStaysIgnored(t *testing.T) {
	all := []string{".env", "config/local.json", "secrets/key", "keep.env"}
	t.Run("by info/exclude", func(t *testing.T) {
		fx, path, _, target := exposedFixture(t, "")
		wtWrite(t, filepath.Join(fx.MainRepo, ".git", "info", "exclude"), "*.env\n/config/local.json\n/secrets/\n")
		edited := filepath.Join(path, "secrets", "other")
		wtWrite(t, edited, "nobody else has this\n")
		req := exposedReq(fx)
		req.CopyUntracked = append(req.CopyUntracked, "secrets/other")
		res, err := ensureWorktree(context.Background(), req)
		assertResetTo(t, fx, res, err, target)
		assertBody(t, edited, "nobody else has this\n")
		assertExposedFilesIn(t, fx, path, all...)
		if len(res.SeedSkipped) != 0 || strings.Contains(strings.Join(res.Notes, "\n"), "taken out") {
			t.Fatalf("res = %+v, want nothing taken out", res)
		}
	})
	t.Run("by core.excludesFile", func(t *testing.T) {
		fx, path, _, target := exposedFixture(t, "")
		rules := filepath.Join(fx.Base, "my-ignores")
		wtWrite(t, rules, "*.env\nlocal.json\nkey\n")
		wtMustGit(t, fx.MainRepo, "config", "core.excludesFile", filepath.ToSlash(rules))
		res, err := ensureWorktree(context.Background(), exposedReq(fx))
		assertResetTo(t, fx, res, err, target)
		assertExposedFilesIn(t, fx, path, all...)
	})
}

// git looks for a relative core.excludesFile from the root of the worktree, where the
// target can bring it, change it, or not have it.
func TestEnsureResetReadsARelativeExcludesFile(t *testing.T) {
	const rules = "*.env\nlocal.json\nkey\n"
	all := []string{".env", "config/local.json", "secrets/key", "keep.env"}
	setting := func(t *testing.T, fx wtFixture, file string) {
		wtMustGit(t, fx.MainRepo, "config", "core.excludesFile", file)
	}
	for name, tc := range map[string]struct {
		file    string
		prepare func(t *testing.T, fx wtFixture, path string)
		target  func(t *testing.T, seed string)
		want    []string
	}{
		"that no commit tracks": {file: "local.ignore", want: all, prepare: func(t *testing.T, _ wtFixture, path string) {
			wtWrite(t, filepath.Join(path, "local.ignore"), rules+"/local.ignore\n")
		}},
		"beside the worktree": {file: "../my-ignores", want: all, prepare: func(t *testing.T, _ wtFixture, path string) {
			wtWrite(t, filepath.Join(filepath.Dir(path), "my-ignores"), rules)
		}},
		"that the target brings": {file: "tools/ignores", want: all, target: func(t *testing.T, seed string) {
			wtWrite(t, filepath.Join(seed, "tools", "ignores"), rules)
		}},
		"that the target does not have": {file: "tools/ignores", want: nil, prepare: func(t *testing.T, _ wtFixture, path string) {
			wtWrite(t, filepath.Join(path, "tools", "ignores"), rules)
			commitIn(t, path, "tools/more.txt")
		}},
		"that says less in the target": {file: "tools/ignores", want: []string{"keep.env"}, prepare: func(t *testing.T, _ wtFixture, path string) {
			wtWrite(t, filepath.Join(path, "tools", "ignores"), rules)
			commitIn(t, path, "tools/more.txt")
		}, target: func(t *testing.T, seed string) {
			wtWrite(t, filepath.Join(seed, "tools", "ignores"), "/keep.env\n")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			fx, path, _, target := exposedFixture(t, "")
			setting(t, fx, tc.file)
			if tc.prepare != nil {
				tc.prepare(t, fx, path)
			}
			if tc.target != nil {
				target = fx.publish(t, func(seed string) {
					tc.target(t, seed)
					wtMustGit(t, seed, "add", "-A")
				})
			}
			res, err := ensureWorktree(context.Background(), exposedReq(fx))
			assertResetTo(t, fx, res, err, target)
			assertExposedFilesIn(t, fx, path, tc.want...)
			if len(res.SeedSkipped) != len(exposedTestFiles)-len(tc.want) {
				t.Fatalf("seedSkipped = %+v, want the files that are not there", res.SeedSkipped)
			}
			assertTellsNoSecret(t, res, err)
		})
	}

	// It is the only file that differs, so no .gitignore says that anything changed.
	t.Run("that alone changes", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		useLineFeeds(t, fx.MainRepo)
		setting(t, fx, "ignores")
		rulesAre := func(text string) string {
			return fx.publish(t, func(seed string) {
				wtWrite(t, filepath.Join(seed, "ignores"), text)
				wtMustGit(t, seed, "add", "-A")
			})
		}
		rulesAre("/.env\n/keep.env\n")
		wtMustGit(t, fx.MainRepo, "pull", "-q", "origin", "main")
		req := fx.resetReq()
		req.ResetBranchToRemote, req.CopyUntracked = false, []string{".env", "keep.env"}
		for _, name := range req.CopyUntracked {
			wtWrite(t, filepath.Join(fx.MainRepo, name), exposedTestFiles[name])
		}
		path := mustEnsure(t, req).Path
		commitIn(t, path, "discarded.txt")
		target := rulesAre("/keep.env\n")
		req.ResetBranchToRemote = true
		res, err := ensureWorktree(context.Background(), req)
		assertResetTo(t, fx, res, err, target)
		assertAbsent(t, filepath.Join(path, ".env"))
		assertBody(t, filepath.Join(path, "keep.env"), exposedTestFiles["keep.env"])
		if !slices.Equal(skipsOf(res), []string{".env: not_ignored_in_worktree"}) {
			t.Fatalf("seedSkipped = %+v", res.SeedSkipped)
		}
	})

	// A copy that is taken out itself ignores nothing any more, and when the branch
	// did not move it has to be back before a file that it alone ignores.
	t.Run("that is taken out too", func(t *testing.T) {
		fx, path, oldTip, target := exposedFixture(t, "")
		setting(t, fx, "secrets/ignores")
		for _, checkout := range []string{fx.MainRepo, path} {
			wtWrite(t, filepath.Join(checkout, "secrets", "ignores"), rules+"notes.txt\n")
			wtWrite(t, filepath.Join(checkout, "notes.txt"), includeTestSecret)
		}
		req := exposedReq(fx)
		req.CopyUntracked = append(req.CopyUntracked, "secrets/ignores", "notes.txt")
		before := treeOf(t, path)
		lock := gitIndexOf(t, path) + ".lock"
		prev := worktreeResetBeforeMove
		worktreeResetBeforeMove = func() { wtWrite(t, lock, "") }
		t.Cleanup(func() { worktreeResetBeforeMove = prev })
		_, err := ensureWorktree(context.Background(), req)
		assertEnsureRule(t, err, ruleResetIncomplete)
		if localBranchSha(t, fx, resetTestBranch) != oldTip {
			t.Fatal("premise: the branch moved")
		}
		assertSameTree(t, "the worktree", before, treeOf(t, path))

		worktreeResetBeforeMove = prev
		if err := os.Remove(lock); err != nil {
			t.Fatal(err)
		}
		res, err := ensureWorktree(context.Background(), req)
		assertResetTo(t, fx, res, err, target)
		assertExposedFilesIn(t, fx, path)
		assertAbsent(t, filepath.Join(path, "secrets", "ignores"))
		assertAbsent(t, filepath.Join(path, "notes.txt"))
		if len(res.SeedSkipped) != len(exposedTestFiles)+2 {
			t.Fatalf("seedSkipped = %+v, want all six", res.SeedSkipped)
		}
	})
}

// A folder that ignores itself by a file no commit tracks, as tools make them: the
// reset leaves that file, so nothing in the folder comes into the open.
func TestEnsureResetKeepsAFileUnderAnUntrackedGitignore(t *testing.T) {
	fx, path, _, target := exposedFixture(t, "/.env\n/keep.env\n/config/local.json\n")
	wtWrite(t, filepath.Join(path, "secrets", ".gitignore"), "*\n")
	edited := filepath.Join(path, "secrets", "key")
	wtWrite(t, edited, "nobody else has this\n")
	res, err := ensureWorktree(context.Background(), exposedReq(fx))
	assertResetTo(t, fx, res, err, target)
	assertBody(t, edited, "nobody else has this\n")
	if len(res.SeedSkipped) != 0 {
		t.Fatalf("seedSkipped = %+v, want nothing taken out", res.SeedSkipped)
	}
}

// Where the disk tells capitals apart, folders that differ in them alone each have their
// own rules.
func TestEnsureResetTellsFoldersApartByTheirCapitals(t *testing.T) {
	const after = "/.env\n/keep.env\n/config/local.json\n/secrets/\n"
	for name, tracked := range map[string]string{"both untracked": "", "one tracked by the target": "Upper"} {
		t.Run(name, func(t *testing.T) {
			fx, path, _, target := exposedFixture(t, after)
			if _, err := os.Lstat(filepath.Join(path, ".GIT")); err == nil {
				t.Skip("this disk does not tell capitals apart")
			}
			req := exposedReq(fx)
			if tracked != "" {
				target = fx.publish(t, func(seed string) {
					wtWrite(t, filepath.Join(seed, tracked, ".gitignore"), "other\n")
					wtMustGit(t, seed, "add", "-A")
				})
			}
			for _, dir := range []string{"Upper", "upper"} {
				if dir == tracked {
					continue
				}
				wtWrite(t, filepath.Join(path, dir, ".gitignore"), "*\n")
				wtWrite(t, filepath.Join(path, dir, "token"), "nobody else has this\n")
				req.CopyUntracked = append(req.CopyUntracked, dir+"/token")
			}
			res, err := ensureWorktree(context.Background(), req)
			assertResetTo(t, fx, res, err, target)
			for _, name := range req.CopyUntracked[1:] {
				assertBody(t, filepath.Join(path, filepath.FromSlash(name)), "nobody else has this\n")
			}
			if len(res.SeedSkipped) != 0 {
				t.Fatalf("seedSkipped = %+v, want nothing taken out", res.SeedSkipped)
			}
		})
	}
}

// A pattern that says "not ignored" is the last one to match `.env` here, and git
// names it as the match.
func TestEnsureResetReadsANegatedPattern(t *testing.T) {
	fx, path, _, target := exposedFixture(t, "*.env\n!/.env\n/config/*.json\n!base.json\n/secrets/\n")
	res, err := ensureWorktree(context.Background(), exposedReq(fx))
	assertResetTo(t, fx, res, err, target)
	assertExposedFilesIn(t, fx, path, "keep.env", "config/local.json", "secrets/key")
	if !slices.Equal(skipsOf(res), []string{".env: not_ignored_in_worktree"}) {
		t.Fatalf("seedSkipped = %+v", res.SeedSkipped)
	}
}

// A folder that holds a tracked file in the root checkout alone: here git prints
// the folder, and not the file in it.
func TestEnsureResetFindsAFileWhoseFolderIsTrackedInTheRootOnly(t *testing.T) {
	fx, path, _, _ := exposedFixture(t, "/keep.env\n/secrets/\n")
	wtWrite(t, filepath.Join(fx.MainRepo, "secrets", "tracked.txt"), "x\n")
	wtMustGit(t, fx.MainRepo, "add", "-f", "secrets/tracked.txt")
	wtMustGit(t, fx.MainRepo, "commit", "-q", "-m", "only here")
	wtWrite(t, filepath.Join(fx.MainRepo, worktreeIncludeFile), "secrets/key\n")
	wtWrite(t, filepath.Join(path, "secrets", "key"), "edited\n")
	target := fx.publish(t, func(seed string) {
		wtWrite(t, filepath.Join(seed, ".gitignore"), "/keep.env\n/.env\n/config/local.json\n")
		wtMustGit(t, seed, "add", ".gitignore")
	})
	req := exposedReq(fx)
	req.CopyUntracked = nil
	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleResetBlockedDirty)

	wtWrite(t, filepath.Join(path, "secrets", "key"), exposedTestFiles["secrets/key"])
	res, err := ensureWorktree(context.Background(), req)
	assertResetTo(t, fx, res, err, target)
	assertExposedFilesIn(t, fx, path, ".env", "config/local.json", "keep.env")
}

// The branch did not move, so what was taken out is back: this worktree's own
// bytes, which are not the root's where a line ends.
func TestEnsureResetThatFailsPutsTheFilesBack(t *testing.T) {
	fx, path, oldTip, target := exposedFixture(t, "/keep.env\n")
	wtMustGit(t, fx.MainRepo, "config", "core.autocrlf", "true")
	env, crlf := filepath.Join(path, ".env"), strings.ReplaceAll(exposedTestFiles[".env"], "\n", "\r\n")
	wtWrite(t, env, crlf)
	written := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := errors.Join(os.Chtimes(env, written, written), os.Chmod(env, 0o600)); err != nil {
		t.Fatal(err)
	}
	before := treeOf(t, path)
	lock := gitIndexOf(t, path) + ".lock"
	prev := worktreeResetBeforeMove
	worktreeResetBeforeMove = func() {
		assertAbsent(t, env)
		wtWrite(t, lock, "")
	}
	t.Cleanup(func() { worktreeResetBeforeMove = prev })

	res, err := ensureWorktree(context.Background(), exposedReq(fx))

	assertEnsureRule(t, err, ruleResetIncomplete)
	if res.BranchReset || len(res.SeedSkipped) != 0 || strings.Contains(err.Error(), "taken out") || localBranchSha(t, fx, resetTestBranch) != oldTip {
		t.Fatalf("res = %+v, err = %v, want nothing moved and nothing left out", res, err)
	}
	assertSameTree(t, "the worktree", before, treeOf(t, path))
	assertTellsNoSecret(t, res, err)
	assertBody(t, env, crlf)
	if info, err := os.Stat(env); err != nil || !info.ModTime().Equal(written) || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("info = %+v, %v, want its own time and mode", info, err)
	}

	// The next ensure carries it out.
	worktreeResetBeforeMove = prev
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	res, err = ensureWorktree(context.Background(), exposedReq(fx))
	assertResetTo(t, fx, res, err, target)
	assertExposedFilesIn(t, fx, path, "keep.env")
}

// A reset that stopped half way has written the target's .gitignore already. Put
// back there, the file would lie in the open.
func TestEnsureResetThatStopsHalfWayLeavesTheFileOut(t *testing.T) {
	fx, path, _, _ := exposedFixture(t, "/keep.env\n")
	prev := worktreeResetBeforeMove
	worktreeResetBeforeMove = func() {
		wtWrite(t, filepath.Join(path, ".gitignore"), "/keep.env\n")
		wtWrite(t, gitIndexOf(t, path)+".lock", "")
	}
	t.Cleanup(func() { worktreeResetBeforeMove = prev })

	res, err := ensureWorktree(context.Background(), exposedReq(fx))

	assertEnsureRule(t, err, ruleResetIncomplete)
	assertExposedFilesIn(t, fx, path, "keep.env", "config/local.json")
	if !strings.Contains(err.Error(), "still in the root checkout: secrets/key, .env") {
		t.Fatalf("the error does not say where the files are: %v", err)
	}
	assertTellsNoSecret(t, res, err)
}

// Files with rules can be ignored by one another, in any order, or by themselves alone.
// What was taken out goes back all the same, and stays out where that is no longer so.
func TestEnsureResetThatFailsPutsTheRulesBack(t *testing.T) {
	const secret = includeTestSecret + "\n"
	for name, tc := range map[string]struct {
		excludes      string            // core.excludesFile
		before, after string            // the root .gitignore of the branch and of the target
		files         map[string]string // in both checkouts, ignored before and not after
	}{
		"one below the other": {before: "/rules/.gitignore\n", files: map[string]string{
			"rules/.gitignore": "/sub/.gitignore\n", "rules/sub/.gitignore": "*.key\n", "rules/sub/a.key": secret,
		}},
		"each ignores the other": {excludes: "tools/ignores", after: "!.gitignore\n", files: map[string]string{
			"tools/.gitignore": "/ignores\n", "tools/ignores": ".gitignore\n/a.key\n", "a.key": secret,
		}},
		"one that ignores itself": {excludes: "ignores", after: "!/ignores\n", files: map[string]string{
			"ignores": "/ignores\n/a.key\n", "a.key": secret,
		}},
	} {
		for _, backwards := range []bool{false, true} {
			if backwards && len(tc.files) == 2 {
				continue // one file with rules has no order
			}
			t.Run(fmt.Sprintf("%s, named backwards %v", name, backwards), func(t *testing.T) {
				fx := newWorktreeFixture(t)
				useLineFeeds(t, fx.MainRepo)
				if tc.excludes != "" {
					wtMustGit(t, fx.MainRepo, "config", "core.excludesFile", tc.excludes)
				}
				rulesAre := func(text string) string {
					return fx.publish(t, func(seed string) {
						wtWrite(t, filepath.Join(seed, ".gitignore"), text)
						wtMustGit(t, seed, "add", "-A")
					})
				}
				rulesAre(tc.before)
				wtMustGit(t, fx.MainRepo, "pull", "-q", "origin", "main")
				req := fx.resetReq()
				req.ResetBranchToRemote = false
				path := mustEnsure(t, req).Path
				oldTip := commitIn(t, path, "discarded.txt")
				rulesAre(tc.after)
				for name, body := range tc.files {
					wtWrite(t, filepath.Join(fx.MainRepo, filepath.FromSlash(name)), body)
					wtWrite(t, filepath.Join(path, filepath.FromSlash(name)), body)
				}
				req.ResetBranchToRemote = true
				req.CopyUntracked = slices.Sorted(maps.Keys(tc.files))
				if backwards {
					slices.Reverse(req.CopyUntracked)
				}
				before, lock := treeOf(t, path), gitIndexOf(t, path)+".lock"
				prev := worktreeResetBeforeMove
				t.Cleanup(func() { worktreeResetBeforeMove = prev })
				failsWhen := func(halfWay func()) error {
					worktreeResetBeforeMove = func() {
						for name := range tc.files {
							assertAbsent(t, filepath.Join(path, filepath.FromSlash(name)))
						}
						halfWay()
						wtWrite(t, lock, "")
					}
					res, err := ensureWorktree(context.Background(), req)
					assertEnsureRule(t, err, ruleResetIncomplete)
					if localBranchSha(t, fx, resetTestBranch) != oldTip {
						t.Fatal("premise: the branch moved")
					}
					assertTellsNoSecret(t, res, err)
					if err := os.Remove(lock); err != nil {
						t.Fatal(err)
					}
					return err
				}

				failsWhen(func() {})
				assertSameTree(t, "the worktree", before, treeOf(t, path))

				err := failsWhen(func() { wtWrite(t, filepath.Join(path, ".gitignore"), tc.after) })
				for name, body := range tc.files {
					assertAbsent(t, filepath.Join(path, filepath.FromSlash(name)))
					assertBody(t, filepath.Join(fx.MainRepo, filepath.FromSlash(name)), body)
					if !strings.Contains(err.Error(), name) {
						t.Errorf("err = %v, want %s named", err, name)
					}
				}
			})
		}
	}
}

// Edited between the plan and the move, after another was taken out already.
func TestEnsureResetSeesAFileEditedWhileItWasPrepared(t *testing.T) {
	fx, path, oldTip, _ := exposedFixture(t, "/keep.env\n")
	late := filepath.Join(path, "config", "local.json")
	ran := false
	beforeHeadRead(t, path, 3, func() { ran = true; wtWrite(t, late, "{\"late\":true}\n") })

	res, err := ensureWorktree(context.Background(), exposedReq(fx))

	if !ran {
		t.Fatal("the premise never ran")
	}
	assertEnsureRule(t, err, ruleResetBlockedDirty)
	if !strings.Contains(err.Error(), "config/local.json") || res.BranchReset || localBranchSha(t, fx, resetTestBranch) != oldTip {
		t.Fatalf("res = %+v, err = %v, want the file named and nothing moved", res, err)
	}
	assertBody(t, late, "{\"late\":true}\n")
	assertBody(t, filepath.Join(path, ".env"), exposedTestFiles[".env"])
	assertBody(t, filepath.Join(path, "secrets", "key"), exposedTestFiles["secrets/key"])
}

// A folder that became a link before the move: what is behind it is not the
// worktree's, also when it is the root checkout's content.
func TestEnsureResetTakesNothingOutThroughALink(t *testing.T) {
	fx, path, oldTip, _ := exposedFixture(t, "/keep.env\n")
	outside := filepath.Join(fx.Base, "outside")
	ran := false
	beforeHeadRead(t, path, 3, func() {
		ran = true
		if err := os.Rename(filepath.Join(path, "config"), outside); err != nil {
			t.Fatal(err)
		}
		makeAbsDirLink(t, filepath.Join(path, "config"), outside)
	})

	res, err := ensureWorktree(context.Background(), exposedReq(fx))

	if !ran {
		t.Fatal("the premise never ran")
	}
	assertBody(t, filepath.Join(outside, "local.json"), exposedTestFiles["config/local.json"])
	assertEnsureRule(t, err, ruleResetBlockedDirty)
	if !strings.Contains(err.Error(), "config/local.json") || res.BranchReset || localBranchSha(t, fx, resetTestBranch) != oldTip {
		t.Fatalf("res = %+v, err = %v, want the file named and nothing moved", res, err)
	}
	assertBody(t, filepath.Join(path, ".env"), exposedTestFiles[".env"])
	assertTellsNoSecret(t, res, err)
}

// Asked for neither source, a reset answers what it always did.
func TestEnsureResetWithoutASourceLooksForNoFile(t *testing.T) {
	fx, path, _, target := exposedFixture(t, "/keep.env\n")
	prev := resetIgnoreCheckGit
	resetIgnoreCheckGit = func(context.Context, string, time.Duration, []string, string, ...string) (string, string, error) {
		t.Error("git was asked about the target's rules")
		return "", "", nil
	}
	t.Cleanup(func() { resetIgnoreCheckGit = prev })

	res, err := ensureWorktree(context.Background(), fx.resetReq())

	assertEnsureRule(t, err, ruleResetIncomplete)
	if !strings.Contains(err.Error(), ".env") || strings.Contains(err.Error(), "taken out") || res.BranchReset || res.SeedSkipped != nil {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if localBranchSha(t, fx, resetTestBranch) != target {
		t.Fatal("want the branch moved, as before")
	}
	assertExposedFilesIn(t, fx, path, ".env", "config/local.json", "secrets/key", "keep.env")
}

// Not knowing is no answer: nothing moves, and the next ensure asks again.
func TestEnsureResetWaitsForGitsAnswerAboutItsTarget(t *testing.T) {
	fx, path, oldTip, target := exposedFixture(t, "/keep.env\n")
	before := treeOf(t, path)
	for name, answer := range map[string]struct {
		out string
		err error
	}{
		"git fails":     {"", &wtGitError{Args: []string{"test"}, Stderr: "fatal: no", Err: errors.New("exit status 128")}},
		"out of time":   {"", &wtGitError{Args: []string{"test"}, Err: errors.New("killed"), TimedOut: true}},
		"half a record": {".gitignore\x001\x00", nil},
	} {
		t.Run(name, func(t *testing.T) {
			prev := resetIgnoreCheckGit
			resetIgnoreCheckGit = func(context.Context, string, time.Duration, []string, string, ...string) (string, string, error) {
				return answer.out, "", answer.err
			}
			t.Cleanup(func() { resetIgnoreCheckGit = prev })
			res, err := ensureWorktree(context.Background(), exposedReq(fx))
			if err == nil || worktreePolicyRuleOf(err) != "" || !strings.Contains(err.Error(), "origin/"+resetTestBranch) {
				t.Fatalf("err = %v, want an error without a rule", err)
			}
			assertNotReset(t, fx, res, oldTip)
			assertSameTree(t, "the worktree", before, treeOf(t, path))
			assertTellsNoSecret(t, res, err)
		})
	}
	res, err := ensureWorktree(context.Background(), exposedReq(fx))
	assertResetTo(t, fx, res, err, target)
}

// A file the target tracks stays the overwrite check's case, the root's own copy
// included.
func TestEnsureResetLeavesAFileItsTargetTracksToTheOverwriteCheck(t *testing.T) {
	fx, path, oldTip, _ := exposedFixture(t, "/keep.env\n")
	fx.publish(t, func(seed string) {
		wtWrite(t, filepath.Join(seed, ".env"), exposedTestFiles[".env"])
		wtMustGit(t, seed, "add", "-f", ".env")
	})
	res, err := ensureWorktree(context.Background(), exposedReq(fx))
	assertEnsureRule(t, err, ruleResetBlockedIgnoredOverwrite)
	assertNotReset(t, fx, res, oldTip)
	assertExposedFilesIn(t, fx, path, ".env", "config/local.json", "secrets/key", "keep.env")
}

// A name that no file here can have names nothing: a pattern in the owner's list, or
// a name longer than this file system takes.
func TestEnsureResetPassesANameNoFileCanHave(t *testing.T) {
	fx, path, _, target := exposedFixture(t, "/.env\n/keep.env\n/config/local.json\n")
	req := exposedReq(fx)
	req.CopyUntracked = append(req.CopyUntracked, "config/*.env?", "secrets/"+strings.Repeat("n", 300))
	res, err := ensureWorktree(context.Background(), req)
	assertResetTo(t, fx, res, err, target)
	assertExposedFilesIn(t, fx, path, ".env", "config/local.json", "keep.env")
}

// A `.worktreeinclude` no creation reads names nothing here either.
func TestEnsureResetPassesAnIncludeFileNoCreationReads(t *testing.T) {
	fx, path, _, _ := exposedFixture(t, "/keep.env\n/secrets/\n")
	include := filepath.Join(fx.MainRepo, worktreeIncludeFile)
	if err := errors.Join(os.Remove(include), os.Mkdir(include, 0o755)); err != nil {
		t.Fatal(err)
	}
	_, err := ensureWorktree(context.Background(), exposedReq(fx))
	assertEnsureRule(t, err, ruleResetIncomplete) // as without a source
	assertExposedFilesIn(t, fx, path, ".env", "config/local.json", "secrets/key", "keep.env")
}
