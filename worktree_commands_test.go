package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// ─── fixture ────────────────────────────────────────────────────────────────

type wtFixture struct {
	Base     string
	Root     string // the recorded root (the computer's Default working directory)
	MainRepo string // <Root>/demo — the root checkout
	Remote   string // a bare repository standing in for origin
	Default  string
}

func wtMustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return strings.TrimSpace(wtMustGitRaw(t, dir, args...))
}

func wtConfigRepo(t *testing.T, repo string) {
	t.Helper()
	wtMustGit(t, repo, "config", "user.email", "test@example.invalid")
	wtMustGit(t, repo, "config", "user.name", "AIX Test")
	wtMustGit(t, repo, "config", "commit.gpgsign", "false")
}

func wtWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newWorktreeFixture gives a test a bare "origin", a seed clone that pushes the
// default branch, and a root checkout under a root that stands in for the
// computer's Default working directory.
//
// The layout is built by git ONCE per test binary (wtFixtureTemplate) and
// copied for each test: building it costs eleven git processes, which on
// Windows runners is over a second a test, and some 240 tests use it. A copy
// is then re-pointed at its own origin and its index refreshed, because a
// copied index records the template's file stats (inode, ctime), which a
// stat-trusting read such as `git diff-index HEAD` would otherwise report as
// changed files.
func newWorktreeFixture(t *testing.T) wtFixture {
	t.Helper()
	return newWorktreeFixtureAt(t, tempRootDir(t))
}

// newWorktreeFixtureAt is newWorktreeFixture in a directory the caller owns.
func newWorktreeFixtureAt(t *testing.T, base string) wtFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH")
	}
	tpl, err := wtFixtureTemplate()
	if err != nil {
		t.Fatalf("building the worktree fixture template: %v", err)
	}
	if err := wtCopyTree(tpl.Base, base); err != nil {
		t.Fatalf("copying the worktree fixture template: %v", err)
	}
	fx := wtFixtureIn(base, tpl.Default)
	seed := filepath.Join(base, "seed")
	for _, repo := range []string{seed, fx.MainRepo} {
		wtMustGit(t, repo, "remote", "set-url", "origin", fx.Remote)
		wtMustGit(t, repo, "update-index", "-q", "--refresh")
	}
	return fx
}

// wtFixtureIn names the fixture layout under base.
func wtFixtureIn(base, defaultBranch string) wtFixture {
	return wtFixture{
		Base:     base,
		Default:  defaultBranch,
		Remote:   filepath.Join(base, "remote.git"),
		Root:     filepath.Join(base, "root"),
		MainRepo: filepath.Join(base, "root", "demo"),
	}
}

var (
	wtTemplateOnce sync.Once
	wtTemplate     wtFixture
	wtTemplateErr  error
)

// wtFixtureTemplate builds the fixture layout once. It lives in the test
// binary's temporary directory, which the suite's sandbox removes at exit.
func wtFixtureTemplate() (wtFixture, error) {
	wtTemplateOnce.Do(func() {
		dir, err := os.MkdirTemp("", "wttpl")
		if err != nil {
			wtTemplateErr = err
			return
		}
		if resolved, rerr := filepath.EvalSymlinks(dir); rerr == nil {
			dir = resolved
		}
		wtTemplate, wtTemplateErr = buildWorktreeFixtureAt(dir)
	})
	return wtTemplate, wtTemplateErr
}

func buildWorktreeFixtureAt(base string) (wtFixture, error) {
	fx := wtFixture{Base: base, Default: "main"}
	ctx := context.Background()
	run := func(dir string, args ...string) error {
		if _, err := wtGit(ctx, dir, args...); err != nil {
			return fmt.Errorf("git %s in %s: %w", strings.Join(args, " "), dir, err)
		}
		return nil
	}
	configure := func(repo string) error {
		for _, kv := range [][2]string{
			{"user.email", "test@example.invalid"},
			{"user.name", "AIX Test"},
			{"commit.gpgsign", "false"},
		} {
			if err := run(repo, "config", kv[0], kv[1]); err != nil {
				return err
			}
		}
		return nil
	}
	fx.Remote = filepath.Join(base, "remote.git")
	if err := run(base, "init", "--bare", "--initial-branch=main", fx.Remote); err != nil {
		return fx, err
	}
	seed := filepath.Join(base, "seed")
	if err := run(base, "init", "--initial-branch=main", seed); err != nil {
		return fx, err
	}
	if err := configure(seed); err != nil {
		return fx, err
	}
	for name, body := range map[string]string{"README.md": "demo\n", ".gitignore": "node_modules/\ndist/\n"} {
		if err := os.WriteFile(filepath.Join(seed, name), []byte(body), 0o644); err != nil {
			return fx, err
		}
	}
	for _, args := range [][]string{
		{"add", "-A"},
		{"commit", "-m", "initial"},
		{"remote", "add", "origin", fx.Remote},
		{"push", "-u", "origin", "main"},
	} {
		if err := run(seed, args...); err != nil {
			return fx, err
		}
	}
	fx.Root = filepath.Join(base, "root")
	if err := os.MkdirAll(fx.Root, 0o755); err != nil {
		return fx, err
	}
	if err := run(fx.Root, "clone", fx.Remote, "demo"); err != nil {
		return fx, err
	}
	fx.MainRepo = filepath.Join(fx.Root, "demo")
	return fx, configure(fx.MainRepo)
}

// wtCopyTree copies a directory of regular files and directories, keeping
// each entry's mode and modification time. The template holds nothing else; a
// symlink or other special file is an error rather than a silent skip.
func wtCopyTree(src, dst string) error {
	return wtCopyTreeWith(src, dst, nil)
}

// wtCopyTreeWith is wtCopyTree with a say in each file's bytes: rewrite, when
// set, is asked for every regular file (by its path relative to src) and
// returns the bytes to write, or ok=false to copy the file as it is.
func wtCopyTreeWith(src, dst string, rewrite func(rel string, read func() ([]byte, error)) (data []byte, ok bool, err error)) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			if err := os.MkdirAll(target, info.Mode().Perm()|0o700); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			copied := false
			if rewrite != nil {
				data, ok, rerr := rewrite(rel, func() ([]byte, error) { return os.ReadFile(path) })
				if rerr != nil {
					return rerr
				}
				if ok {
					if err := os.WriteFile(target, data, info.Mode().Perm()|0o200); err != nil {
						return err
					}
					if info.Mode().Perm()&0o200 == 0 {
						if err := os.Chmod(target, info.Mode().Perm()); err != nil {
							return err
						}
					}
					copied = true
				}
			}
			if !copied {
				if err := wtCopyFile(path, target, info.Mode().Perm()); err != nil {
					return err
				}
			}
			if err := os.Chtimes(target, info.ModTime(), info.ModTime()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unexpected file type %s at %s", info.Mode().Type(), path)
		}
		return nil
	})
}

func wtCopyFile(src, dst string, perm fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm|0o200)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if perm&0o200 == 0 {
		return os.Chmod(dst, perm)
	}
	return nil
}

// TestWorktreeFixtureCopyIsIndependentAndClean pins what the copied fixture
// must give every test: its own origin (a push from one copy never reaches
// another or the template), a clean root checkout under a stat-trusting read,
// and a default branch that still tracks origin.
func TestWorktreeFixtureCopyIsIndependentAndClean(t *testing.T) {
	a := newWorktreeFixture(t)
	b := newWorktreeFixture(t)
	tpl, err := wtFixtureTemplate()
	if err != nil {
		t.Fatal(err)
	}
	for _, fx := range []wtFixture{a, b} {
		for _, repo := range []string{filepath.Join(fx.Base, "seed"), fx.MainRepo} {
			if got := wtMustGit(t, repo, "remote", "get-url", "origin"); got != fx.Remote {
				t.Fatalf("%s: origin = %q, want its own %q", repo, got, fx.Remote)
			}
		}
		// diff-index without --cached trusts the index's stat data, so a
		// copied index that still held the template's stats reads as dirty.
		if _, err := wtGit(context.Background(), fx.MainRepo, "diff-index", "--quiet", "HEAD", "--"); err != nil {
			t.Fatalf("the copied root checkout reads as changed: %v", err)
		}
		if got := wtMustGit(t, fx.MainRepo, "rev-parse", "--abbrev-ref", "main@{upstream}"); got != "origin/main" {
			t.Fatalf("main tracks %q, want origin/main", got)
		}
	}
	pushed := a.seedCommit(t, "only-in-a.txt")
	wtMustGit(t, a.MainRepo, "fetch", "origin")
	if got := wtMustGit(t, a.MainRepo, "rev-parse", "origin/main"); got != pushed {
		t.Fatalf("a's root checkout fetched %s, want %s", got, pushed)
	}
	for name, remote := range map[string]string{"another copy": b.Remote, "the template": tpl.Remote} {
		if got := wtMustGit(t, remote, "rev-parse", "refs/heads/main"); got == pushed {
			t.Fatalf("a push to one copy reached %s", name)
		}
	}
}

// seedCommit adds a commit to the default branch on the remote, so a fetch has
// something new to find.
func (fx wtFixture) seedCommit(t *testing.T, name string) string {
	t.Helper()
	seed := filepath.Join(fx.Base, "seed")
	wtWrite(t, filepath.Join(seed, name), name)
	wtMustGit(t, seed, "add", "-A")
	wtMustGit(t, seed, "commit", "-m", "add "+name)
	wtMustGit(t, seed, "push", "origin", "main")
	return wtMustGit(t, seed, "rev-parse", "HEAD")
}

func (fx wtFixture) wtPath(repo string) string {
	// Fixtures name a repository the way a person does. The server appends the
	// discriminator, so the helper does too — a name that already carries one
	// is left alone, so a test can still pin an exact segment.
	if !hasWorktreeRepoDiscriminator(repo) {
		repo += wtTestRepoDiscriminator
	}
	return filepath.Join("aixwt", wtTestFeatureFolder, repo)
}

func (fx wtFixture) ensureReq(branch string) worktreeEnsureRequest {
	no := false
	return worktreeEnsureRequest{
		Root:          fx.Root,
		MainRepo:      fx.MainRepo,
		Path:          fx.wtPath("demo"),
		Branch:        branch,
		DefaultBranch: fx.Default,
		Remote:        "origin",
		Fetch:         &no,
	}
}

// ─── __worktree_ensure__ ────────────────────────────────────────────────────

func TestEnsureWorktreeCreatesFromTheDefaultBranch(t *testing.T) {
	fx := newWorktreeFixture(t)
	res, err := ensureWorktree(context.Background(), fx.ensureReq("feature/new-thing"))
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if !res.Created || !res.Registered {
		t.Fatalf("res = %+v, want created and registered", res)
	}
	if res.Branch != "feature/new-thing" {
		t.Fatalf("branch = %q", res.Branch)
	}
	if res.Dirty {
		t.Fatalf("a fresh worktree should be clean, dirty paths: %v", res.DirtyPaths)
	}
	entries, err := wtListWorktrees(context.Background(), fx.MainRepo)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := wtFindWorktree(entries, res.Path); !ok {
		t.Fatalf("git does not list the worktree at %s", res.Path)
	}
}

// TestEnsureWorktreeAttachesAnExistingLocalBranchWithoutResettingIt is rule 5,
// written as the loss it prevents.
//
// `git worktree add -B` is documented as "create or RESET a branch". The Phase
// 1 transition inherits exactly this state: today's author creates the feature
// branch in the ROOT checkout, so an unpushed local branch of that name is the
// expected starting point. Had -B been used, the branch ref would have moved to
// origin/main and those commits would have lost their only named reference.
func TestEnsureWorktreeAttachesAnExistingLocalBranchWithoutResettingIt(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	wtMustGit(t, fx.MainRepo, "checkout", "-b", "feature/inherited")
	wtWrite(t, filepath.Join(fx.MainRepo, "work.txt"), "unpushed work\n")
	wtMustGit(t, fx.MainRepo, "add", "-A")
	wtMustGit(t, fx.MainRepo, "commit", "-m", "unpushed")
	unpushedSha := wtMustGit(t, fx.MainRepo, "rev-parse", "HEAD")
	wtMustGit(t, fx.MainRepo, "checkout", "main")

	res, err := ensureWorktree(ctx, fx.ensureReq("feature/inherited"))
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if res.Head != unpushedSha {
		t.Fatalf("HEAD = %s, want the inherited unpushed commit %s — the ref was reset", res.Head, unpushedSha)
	}
	after := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/feature/inherited")
	if after != unpushedSha {
		t.Fatalf("the branch ref moved to %s; -B (or a reset) was used", after)
	}
	// The ahead/behind report is what tells the run to reconcile.
	if res.Ahead == 0 && res.Behind == 0 && !res.HasUpstream {
		t.Log("no upstream, as expected for a local-only branch")
	}
}

func TestEnsureWorktreeTracksARemoteOnlyBranch(t *testing.T) {
	fx := newWorktreeFixture(t)
	seed := filepath.Join(fx.Base, "seed")
	wtMustGit(t, seed, "checkout", "-b", "feature/remote-only")
	wtWrite(t, filepath.Join(seed, "remote.txt"), "remote\n")
	wtMustGit(t, seed, "add", "-A")
	wtMustGit(t, seed, "commit", "-m", "remote only")
	remoteSha := wtMustGit(t, seed, "rev-parse", "HEAD")
	wtMustGit(t, seed, "push", "origin", "feature/remote-only")
	wtMustGit(t, seed, "checkout", "main")

	req := fx.ensureReq("feature/remote-only")
	yes := true
	req.Fetch = &yes
	res, err := ensureWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if res.Branch != "feature/remote-only" || res.Head != remoteSha {
		t.Fatalf("res = %+v, want the remote branch's head %s", res, remoteSha)
	}
	if !res.HasUpstream {
		t.Fatal("a branch created with --track should have an upstream")
	}
}

func TestEnsureWorktreeRefusesWhenTheRootHoldsTheBranch(t *testing.T) {
	fx := newWorktreeFixture(t)
	wtMustGit(t, fx.MainRepo, "checkout", "-b", "feature/held-by-root")
	_, err := ensureWorktree(context.Background(), fx.ensureReq("feature/held-by-root"))
	assertEnsureRule(t, err, ruleBranchHeldByRoot)
	want := fmt.Sprintf(`the root checkout %s holds "feature/held-by-root"; clear it with: git -C "%s" switch main`,
		fx.MainRepo, fx.MainRepo)
	if !strings.HasSuffix(err.Error(), want) {
		t.Fatalf("refusal = %v\nwant it to end %s", err, want)
	}

	req := fx.ensureReq("feature/held-by-root")
	req.DefaultBranch = ""
	_, err = ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleBranchHeldByRoot)
	if !strings.HasSuffix(err.Error(), "switch it to its default branch") {
		t.Fatalf("with no default branch to name, the refusal reads: %v", err)
	}
}

func TestEnsureOnAnotherBranchIsRefusedOnlyWhenAsked(t *testing.T) {
	for name, tc := range map[string]struct {
		move []string
		want string
	}{
		"another branch":  {[]string{"switch", "-c", "feature/other"}, `worktree is on "feature/other", expected "feature/x"`},
		"a detached HEAD": {[]string{"checkout", "--detach"}, `worktree is on a detached HEAD at `},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			ctx := context.Background()
			req := fx.ensureReq("feature/x")
			created, err := ensureWorktree(ctx, req)
			if err != nil {
				t.Fatalf("ensure: %v", err)
			}
			wtMustGit(t, created.Path, tc.move...)

			noted, err := ensureWorktree(ctx, req)
			if err != nil {
				t.Fatalf("without the flag it was refused: %v", err)
			}
			if !slices.ContainsFunc(noted.Notes, func(n string) bool { return strings.Contains(n, `not the expected "feature/x"`) }) {
				t.Fatalf("notes = %q, want the other branch noted", noted.Notes)
			}

			req.RefuseOtherBranch = true
			_, err = ensureWorktree(ctx, req)
			assertEnsureRule(t, err, ruleWrongBranch)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("refusal = %v, want %q", err, tc.want)
			}
		})
	}
}

// git's short name of a branch that shares its name with a tag is
// `heads/<branch>`, which is no other branch.
func TestEnsureKnowsItsBranchBesideATagOfTheSameName(t *testing.T) {
	fx := newWorktreeFixture(t)
	wtMustGit(t, fx.MainRepo, "tag", "feature/x")
	req := fx.ensureReq("feature/x")
	req.RefuseOtherBranch = true
	res, err := ensureWorktree(context.Background(), req)
	if err != nil || res.Branch != "feature/x" {
		t.Fatalf("branch = %q, %v; want feature/x accepted", res.Branch, err)
	}
}

// A branch read that ran out of time says nothing about the branch, so it must
// not refuse the worktree by a rule nobody retries.
func TestEnsureNeverCallsABranchItCouldNotReadTheWrongOne(t *testing.T) {
	fx := newWorktreeFixture(t)
	req := fx.ensureReq("feature/x")
	if _, err := ensureWorktree(context.Background(), req); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	timeOutReadStateCall(t, "symbolic-ref")
	req.RefuseOtherBranch = true
	_, err := ensureWorktree(context.Background(), req)
	if !wtGitTimedOut(err) || worktreePolicyRuleOf(err) != "" {
		t.Fatalf("err = %v, want the timeout", err)
	}
}

// A new branch does not track the default branch, and its counts name the base
// they were taken against.
func TestEnsureCountsANewBranchAgainstTheRightBase(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/x"))
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if created.HasUpstream {
		t.Fatalf("created = %+v, a new branch has no upstream until it is pushed", created)
	}
	if up, err := wtGit(ctx, created.Path, "rev-parse", "--abbrev-ref", "@{u}"); err == nil {
		t.Fatalf("the new branch tracks %s", up)
	}
	commitIn(t, created.Path, "work.txt")

	local, err := ensureWorktree(ctx, fx.ensureReq("feature/x"))
	if err != nil || local.Ahead != 1 || local.Behind != 0 || local.AheadBehindAgainst != "default" {
		t.Fatalf("before the push: %+v, %v; want 1 ahead of the default branch", local, err)
	}
	wtMustGit(t, created.Path, "push", "origin", "HEAD")
	pushed, err := ensureWorktree(ctx, fx.ensureReq("feature/x"))
	if err != nil || pushed.Ahead != 0 || pushed.Behind != 0 || pushed.AheadBehindAgainst != "branch" {
		t.Fatalf("after the push: %+v, %v; want it even with its remote branch", pushed, err)
	}

	// The remote's branch moves on, whatever the default branch does.
	wtMustGit(t, created.Path, "reset", "--hard", "HEAD~1")
	behind, err := ensureWorktree(ctx, fx.ensureReq("feature/x"))
	if err != nil || behind.Ahead != 0 || behind.Behind != 1 || behind.AheadBehindAgainst != "branch" {
		t.Fatalf("behind its remote branch: %+v, %v; want 1 behind", behind, err)
	}

	neither := fx.ensureReq("feature/x")
	neither.DefaultBranch = ""
	wtMustGit(t, fx.MainRepo, "update-ref", "-d", "refs/remotes/origin/feature/x")
	none, err := ensureWorktree(ctx, neither)
	if err != nil || none.Ahead != 0 || none.Behind != 0 || none.AheadBehindAgainst != "" {
		t.Fatalf("with no base: %+v, %v; want zeros with no label", none, err)
	}
}

// Ensure once gave a new branch the default branch as its upstream, and such
// branches are still on computers: one pushed to its own remote branch holds
// nothing unpushed.
func TestRemoveWorktreeReadsAPushedBranchThatTracksTheDefaultAsPushed(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/x"))
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	wtMustGit(t, created.Path, "branch", "--set-upstream-to=origin/main")
	commitIn(t, created.Path, "work.txt")
	if unpushed, _, err := wtUnpushedCommits(ctx, created.Path, "origin", "main"); err != nil || !unpushed {
		t.Fatalf("unpushed = %v, %v; want the commit read as unpushed before its push", unpushed, err)
	}
	wtMustGit(t, created.Path, "push", "origin", "HEAD")
	commitIn(t, created.Path, "later.txt")
	if unpushed, _, err := wtUnpushedCommits(ctx, created.Path, "origin", "main"); err != nil || !unpushed {
		t.Fatalf("unpushed = %v, %v; want a commit made after the push read as unpushed", unpushed, err)
	}
	wtMustGit(t, created.Path, "push", "origin", "HEAD")

	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil || !res.Removed {
		t.Fatalf("remove = %+v, %v", res, err)
	}
	if !slices.Contains(res.ChecksPassed, "nothing_unpushed") || res.RescueOutcome != "" {
		t.Fatalf("res = %+v, want nothing_unpushed and no rescue", res)
	}
}

func TestEnsureWorktreeRefusesAnUnregisteredDirectoryAtThePath(t *testing.T) {
	fx := newWorktreeFixture(t)
	target := filepath.Join(fx.Root, fx.wtPath("demo"))
	wtWrite(t, filepath.Join(target, "someones-file.txt"), "mine\n")
	_, err := ensureWorktree(context.Background(), fx.ensureReq("feature/x"))
	if err == nil {
		t.Fatal("expected a refusal: a directory git does not know about is never clobbered")
	}
	if _, serr := os.Stat(filepath.Join(target, "someones-file.txt")); serr != nil {
		t.Fatalf("the existing directory was touched: %v", serr)
	}
}

func TestEnsureWorktreeRefusesABadPath(t *testing.T) {
	fx := newWorktreeFixture(t)
	for name, path := range map[string]string{
		"outside the root": filepath.Join(fx.Base, "elsewhere"),
		"bare ..":          "aixwt/" + wtTestFeatureFolder + "/..",
		"trailing dot":     "aixwt/" + wtTestFeatureFolder + "/demo.",
	} {
		t.Run(name, func(t *testing.T) {
			req := fx.ensureReq("feature/x")
			req.Path = path
			if _, err := ensureWorktree(context.Background(), req); err == nil {
				t.Fatalf("admitted %q", path)
			} else if worktreePolicyRuleOf(err) == "" {
				t.Fatalf("the refusal should name a policy rule, got: %v", err)
			}
		})
	}
}

// TestEnsureSeedsAllowlistedFilesOnlyAtCreation is rule 7.
//
// Step 4 runs on EVERY refresh and these files are untracked, so re-copying the
// root's version would destroy work git cannot recover. "Copy when the
// destination is absent" is not enough either: an agent that deliberately
// DELETED an allowlisted file would have it silently restored, and the feature
// would run with configuration it had explicitly removed.
func TestEnsureSeedsAllowlistedFilesOnlyAtCreation(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	wtWrite(t, filepath.Join(fx.MainRepo, ".git", "info", "exclude"), ".env.local\n")
	wtWrite(t, filepath.Join(fx.MainRepo, ".env.local"), "ROOT=1\n")

	req := fx.ensureReq("feature/seeded")
	req.CopyUntracked = []string{".env.local"}
	first, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if len(first.SeededNow) != 1 || first.SeededNow[0] != ".env.local" {
		t.Fatalf("seededNow = %v, want the allowlisted file seeded at creation", first.SeededNow)
	}
	seeded := filepath.Join(first.Path, ".env.local")
	if body, rerr := os.ReadFile(seeded); rerr != nil || string(body) != "ROOT=1\n" {
		t.Fatalf("seeded file = %q, %v", body, rerr)
	}

	// The agent edits it, and the root's copy changes too.
	wtWrite(t, seeded, "AGENT=1\n")
	wtWrite(t, filepath.Join(fx.MainRepo, ".env.local"), "ROOT=2\n")

	req.Seeded = []string{".env.local"}
	second, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if second.Created {
		t.Fatal("the second call should have found the worktree, not created it")
	}
	if len(second.SeededNow) != 0 {
		t.Fatalf("seededNow = %v on a refresh; seeding happens ONCE, at creation", second.SeededNow)
	}
	if body, _ := os.ReadFile(seeded); string(body) != "AGENT=1\n" {
		t.Fatalf("the agent's edit was overwritten: %q", body)
	}
	if len(second.SeedReports) != 1 || second.SeedReports[0].State != "differs" {
		t.Fatalf("seedReports = %+v, want the difference REPORTED", second.SeedReports)
	}

	// And a file the agent deliberately deleted stays deleted, reported as
	// missing rather than silently restored.
	if err := os.Remove(seeded); err != nil {
		t.Fatal(err)
	}
	third, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if _, serr := os.Stat(seeded); serr == nil {
		t.Fatal("a deliberately deleted allowlisted file was silently restored")
	}
	if len(third.SeedReports) != 1 || third.SeedReports[0].State != "missing" {
		t.Fatalf("seedReports = %+v, want state missing", third.SeedReports)
	}
}

// TestEnsureCompanionIsDetachedAndAdvancesOnlyWhenSafe is rule 6.
func TestEnsureCompanionIsDetachedAndAdvancesOnlyWhenSafe(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	yes := true

	req := fx.ensureReq("feature/with-companion")
	req.Fetch = &yes
	req.Companions = []worktreeCompanionSpec{{
		MainRepo:      fx.MainRepo,
		Path:          fx.wtPath("lib"),
		DefaultBranch: fx.Default,
		Remote:        "origin",
	}}
	first, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if len(first.Companions) != 1 || !first.Companions[0].Created {
		t.Fatalf("companions = %+v, want one created", first.Companions)
	}
	companion := first.Companions[0].Path
	state, err := wtReadState(ctx, companion)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Detached {
		t.Fatal("a companion must be DETACHED: the root holds the default branch, and git refuses one branch in two worktrees")
	}

	// A new default-branch commit: the companion advances, because it is clean
	// and carries nothing of its own.
	newSha := fx.seedCommit(t, "newer.txt")
	second, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if !second.Companions[0].Advanced || second.Companions[0].Head != newSha {
		t.Fatalf("companion = %+v, want advanced to %s", second.Companions[0], newSha)
	}

	// Now it holds a commit of its own while the working tree looks pristine.
	// "Clean" alone is not enough: re-detaching would leave that commit
	// reachable only through the reflog.
	wtWrite(t, filepath.Join(companion, "companion-work.txt"), "local\n")
	wtMustGit(t, companion, "add", "-A")
	wtMustGit(t, companion, "commit", "-m", "work inside the companion")
	ownSha := wtMustGit(t, companion, "rev-parse", "HEAD")
	fx.seedCommit(t, "newest.txt")

	third, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	got := third.Companions[0]
	if got.Advanced {
		t.Fatal("a diverged companion must be left exactly as it is")
	}
	if !got.Diverged || got.Reason != "left_alone_diverged" {
		t.Fatalf("companion = %+v, want diverged and reported", got)
	}
	if head := wtMustGit(t, companion, "rev-parse", "HEAD"); head != ownSha {
		t.Fatalf("the companion's HEAD moved from %s to %s", ownSha, head)
	}
}

func TestEnsureCompanionWithLocalModificationsIsLeftAlone(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	yes := true
	req := fx.ensureReq("feature/dirty-companion")
	req.Fetch = &yes
	req.Companions = []worktreeCompanionSpec{{
		MainRepo: fx.MainRepo, Path: fx.wtPath("lib"), DefaultBranch: fx.Default, Remote: "origin",
	}}
	first, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	companion := first.Companions[0].Path
	wtWrite(t, filepath.Join(companion, "README.md"), "edited by hand\n")
	fx.seedCommit(t, "later.txt")

	second, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	got := second.Companions[0]
	if got.Advanced || got.Reason != "left_alone_dirty" {
		t.Fatalf("companion = %+v, want left alone and reported as dirty", got)
	}
	if body, _ := os.ReadFile(filepath.Join(companion, "README.md")); string(body) != "edited by hand\n" {
		t.Fatalf("the modification was discarded: %q", body)
	}
}

// ─── provenance marker and depsReady ────────────────────────────────────────

func TestEnsureRecordsAndReconcilesDepsProvenance(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	// A lockfile the install would have come from.
	wtWrite(t, filepath.Join(fx.MainRepo, "package-lock.json"), `{"v":1}`)
	wtMustGit(t, fx.MainRepo, "add", "-A")
	wtMustGit(t, fx.MainRepo, "commit", "-m", "lockfile")
	wtMustGit(t, fx.MainRepo, "push", "origin", "main")

	req := fx.ensureReq("feature/deps")
	req.Deps = []worktreeDepsSpec{{Ecosystem: "npm", Dir: "node_modules", Lockfile: "package-lock.json"}}
	first, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if first.DepsReady {
		t.Fatal("depsReady must be false before anything is installed")
	}
	if first.Deps[0].State != "absent" {
		t.Fatalf("state = %q, want absent", first.Deps[0].State)
	}

	// The install runs, then the server asks for the marker.
	deps := filepath.Join(first.Path, "node_modules", "pkg")
	wtWrite(t, filepath.Join(deps, "index.js"), "module.exports = 1\n")
	req.MarkDeps = true
	marked, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if !marked.Deps[0].Marked || !marked.DepsReady || marked.Deps[0].State != "ready" {
		t.Fatalf("deps = %+v, depsReady = %v", marked.Deps[0], marked.DepsReady)
	}
	if !marked.Deps[0].BaselineComplete || !marked.Deps[0].TreeDigestComplete {
		t.Fatalf("the marker must carry a complete baseline AND a complete content digest: %+v", marked.Deps[0])
	}

	// A lockfile-only change makes it stale, which is the drift npm's own
	// hidden lockfile would also catch — but a virtualenv or `vendor/bundle`
	// would NOT, which is why the platform records its own provenance.
	wtWrite(t, filepath.Join(first.Path, "package-lock.json"), `{"v":2}`)
	req.MarkDeps = false
	stale, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if stale.DepsReady || stale.Deps[0].State != "stale" {
		t.Fatalf("deps = %+v, depsReady = %v, want stale", stale.Deps[0], stale.DepsReady)
	}
}

// ─── __worktree_list__ ──────────────────────────────────────────────────────

func TestListWorktreesReportsStateAndCountsOthersWithoutNamingThem(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	if _, err := ensureWorktree(ctx, fx.ensureReq("feature/listed")); err != nil {
		t.Fatal(err)
	}
	// A worktree the PERSON made, outside aixwt. It must never be named back
	// to the server: a path in the result invites a registry row that targets
	// it, and unknown worktrees are never touched at any level.
	mine := filepath.Join(fx.Base, "my-own-worktree")
	wtMustGit(t, fx.MainRepo, "worktree", "add", "--detach", mine)

	res, err := listWorktrees(ctx, worktreeListRequest{Root: fx.Root, MainRepos: []string{fx.MainRepo}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Worktrees) != 1 {
		t.Fatalf("worktrees = %+v, want exactly ours", res.Worktrees)
	}
	if res.OtherWorktreeCount != 1 {
		t.Fatalf("otherWorktreeCount = %d, want 1", res.OtherWorktreeCount)
	}
	row := res.Worktrees[0]
	if row.Branch != "feature/listed" || row.Dirty || row.RepoFolder != "demo"+wtTestRepoDiscriminator {
		t.Fatalf("row = %+v", row)
	}

	// Dirty and ahead are reported.
	wtWrite(t, filepath.Join(row.Path, "scratch.txt"), "x\n")
	wtMustGit(t, row.Path, "add", "-A")
	wtMustGit(t, row.Path, "commit", "-m", "one ahead")
	wtWrite(t, filepath.Join(row.Path, "untracked.txt"), "y\n")

	res, err = listWorktrees(ctx, worktreeListRequest{Root: fx.Root, MainRepos: []string{fx.MainRepo}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Worktrees[0].Dirty {
		t.Fatal("an untracked file must read as dirty")
	}
}

// ─── __worktree_remove__ ────────────────────────────────────────────────────

func (fx wtFixture) removeReq(path string) worktreeRemoveRequest {
	return worktreeRemoveRequest{
		Root:          fx.Root,
		MainRepo:      fx.MainRepo,
		Path:          path,
		Remote:        "origin",
		DefaultBranch: fx.Default,
	}
}

func TestRemoveWorktreeKeepsAnUncommittedTree(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/dirty"))
	if err != nil {
		t.Fatal(err)
	}
	precious := filepath.Join(created.Path, "not-committed.txt")
	wtWrite(t, precious, "work git cannot recover\n")

	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if res.Removed || !res.Kept || res.KeptReason != keptReasonUncommittedWork {
		t.Fatalf("res = %+v, want kept with %q", res, keptReasonUncommittedWork)
	}
	if _, serr := os.Stat(precious); serr != nil {
		t.Fatalf("uncommitted work was deleted: %v", serr)
	}
}

// Unpushed commits ON A BRANCH do not need rescuing, and the worktree is
// retired anyway.
//
// MEASURED, and it is why this test replaced one that asserted the opposite: a
// worktree checked out on a branch loses nothing when its directory and admin
// record go. `refs/heads/<x>` lives in the shared common directory, survives
// both deletions and survives `reflog expire --expire-unreachable=now --all &&
// gc --prune=now`. The commits are already named.
//
// The old behaviour kept such a worktree as `unpushed_work` for ever whenever
// pushing was off, so nothing was ever cleaned up and a person had to look at a
// directory holding work that was never at risk. Now the retirement completes
// and the report names the branch that holds it.
func TestRemoveWorktreeRetiresUnpushedWorkOntoItsOwnBranch(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/unpushed"))
	if err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(created.Path, "work.txt"), "committed but unpushed\n")
	wtMustGit(t, created.Path, "add", "-A")
	wtMustGit(t, created.Path, "commit", "-m", "unpushed")
	sha := wtMustGit(t, created.Path, "rev-parse", "HEAD")

	// No AllowRescuePush at all: the live sweep sends none, and absent now
	// means "save it locally", not "push it".
	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || res.Kept {
		t.Fatalf("res = %+v, want removed", res)
	}
	if res.RescueOutcome != rescueOutcomeBranchRetained || res.RescueBranch != "feature/unpushed" {
		t.Fatalf("res = %+v, want %q on feature/unpushed", res, rescueOutcomeBranchRetained)
	}
	if res.RescueCommits != 1 {
		t.Fatalf("res.RescueCommits = %d, want 1", res.RescueCommits)
	}
	if res.RescuePushed {
		t.Fatalf("res = %+v, pushed without being asked", res)
	}
	// The work is still named, in the main repository.
	if held := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/feature/unpushed"); held != sha {
		t.Fatalf("feature/unpushed is at %s, want %s", held, sha)
	}
	// NOTHING OF OURS REACHED THE REMOTE.
	if out, rerr := wtGit(ctx, fx.Remote, "for-each-ref", "--format=%(refname)", "refs/heads/aix"); rerr == nil && out != "" {
		t.Fatalf("the remote gained %q without consent", out)
	}
}

func TestRemoveWorktreeKeepsOnABranchMismatch(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	if _, err := ensureWorktree(ctx, fx.ensureReq("feature/actual")); err != nil {
		t.Fatal(err)
	}
	req := fx.removeReq(fx.wtPath("demo"))
	req.Branch = "feature/what-the-server-thinks"
	res, err := removeWorktree(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed || res.KeptReason != keptReasonBranchMismatch {
		t.Fatalf("res = %+v, want kept with %q", res, keptReasonBranchMismatch)
	}
}

// Pushing is OPT-IN. It used to be the default, through an AllowRescuePush
// whose nil meant push — and the hourly sweep sends no such field, so an
// unattended timer was creating a vendor-named branch in the owner's GitHub,
// visible to their whole organisation, for work they never asked us to publish.
func TestRemoveWorktreeRescuePushesOnlyWhenAsked(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/rescued"))
	if err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(created.Path, "work.txt"), "only here\n")
	wtMustGit(t, created.Path, "add", "-A")
	wtMustGit(t, created.Path, "commit", "-m", "only copy")
	sha := wtMustGit(t, created.Path, "rev-parse", "HEAD")

	on := true
	req := fx.removeReq(fx.wtPath("demo"))
	req.AllowRescuePush = &on
	res, err := removeWorktree(ctx, req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.RescuePushed || !res.Removed || !res.AdminDirRemoved {
		t.Fatalf("res = %+v, want rescue pushed then removed", res)
	}
	if res.RescueOutcome != rescueOutcomePushed {
		t.Fatalf("res.RescueOutcome = %q, want %q", res.RescueOutcome, rescueOutcomePushed)
	}
	if _, serr := os.Lstat(created.Path); !os.IsNotExist(serr) {
		t.Fatalf("the worktree directory survived: %v", serr)
	}
	// The commit must be on the remote under aix/rescue/….
	rescued := wtMustGit(t, fx.Remote, "rev-parse", "refs/heads/"+res.RescueBranch)
	if rescued != sha {
		t.Fatalf("rescue ref is at %s, want %s", rescued, sha)
	}
}

// TestRemoveWorktreeNeverPrunesAnotherWorktreesRecord is rule 2.
//
// `git worktree prune` takes NO target operand: it drops the record of every
// worktree whose tree is missing. A person's own worktree on an unmounted drive
// or a disconnected network share looks exactly like that — so the removal
// sequence reads ONE admin directory name by path and removes only that one.
func TestRemoveWorktreeNeverPrunesAnotherWorktreesRecord(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	if _, err := ensureWorktree(ctx, fx.ensureReq("feature/removable")); err != nil {
		t.Fatal(err)
	}
	// A person's worktree whose drive is "unmounted": registered, tree gone.
	mine := filepath.Join(fx.Base, "on-a-removable-drive")
	wtMustGit(t, fx.MainRepo, "worktree", "add", "--detach", mine)
	mineAdmin, err := wtAdminDir(ctx, fx.MainRepo, mine)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := linkSafeRemoveAll(mine); err != nil {
		t.Fatal(err)
	}
	if _, serr := os.Stat(mineAdmin); serr != nil {
		t.Fatalf("premise wrong: the admin record should still be there: %v", serr)
	}

	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || !res.AdminDirRemoved {
		t.Fatalf("res = %+v", res)
	}
	if _, serr := os.Stat(mineAdmin); serr != nil {
		t.Fatalf("the person's worktree record was dropped — prune semantics leaked in: %v", serr)
	}
}

func TestRemoveWorktreeRefusesABadPathNamingTheRule(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	if _, err := ensureWorktree(ctx, fx.ensureReq("feature/safe")); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		path string
		rule string
	}{
		"outside the root":      {filepath.Join(fx.Base, "seed"), rulePathNotUnderRoot},
		"the shared aixwt dir":  {"aixwt/" + wtTestFeatureFolder + "/..", rulePathSegmentCount},
		"the feature folder":    {"aixwt/" + wtTestFeatureFolder + "/.", rulePathSegmentCount},
		"a trailing dot":        {"aixwt/" + wtTestFeatureFolder + "/demo.", rulePathRepoDiscriminator},
		"an all-dots segment":   {"aixwt/" + wtTestFeatureFolder + "/...", rulePathRepoTraversal},
		"nested below the repo": {"aixwt/" + wtTestFeatureFolder + "/demo/src", rulePathSegmentCount},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			res, err := removeWorktree(ctx, fx.removeReq(tc.path))
			if err == nil {
				t.Fatalf("admitted %q (res = %+v)", tc.path, res)
			}
			if got := worktreePolicyRuleOf(err); got != tc.rule {
				t.Fatalf("rule = %q, want %q (%v)", got, tc.rule, err)
			}
		})
	}
	// And nothing was deleted on the way.
	if _, serr := os.Stat(filepath.Join(fx.Root, fx.wtPath("demo"))); serr != nil {
		t.Fatalf("a refused removal deleted something: %v", serr)
	}
}

func TestRemoveWorktreeRefusesALinkedPath(t *testing.T) {
	fx := newWorktreeFixture(t)
	sibling := filepath.Join(fx.Base, "sibling-checkout")
	if err := os.MkdirAll(filepath.Join(sibling, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(sibling, "precious.txt"), "do not delete\n")
	if err := os.MkdirAll(filepath.Join(fx.Root, "aixwt", wtTestFeatureFolder), 0o755); err != nil {
		t.Fatal(err)
	}
	// The link has to stand where the POLICY will walk, which is the
	// discriminated folder name the server derives — not the bare checkout
	// name. Linking the wrong one made this test pass vacuously.
	makeAbsDirLink(t, filepath.Join(fx.Root, "aixwt", wtTestFeatureFolder, "demo"+wtTestRepoDiscriminator), sibling)

	_, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err == nil {
		t.Fatal("admitted a worktree path that is a link into a sibling checkout")
	}
	if got := worktreePolicyRuleOf(err); got != rulePathComponentIsLink {
		t.Fatalf("rule = %q, want %q (%v)", got, rulePathComponentIsLink, err)
	}
	if _, serr := os.Stat(filepath.Join(sibling, "precious.txt")); serr != nil {
		t.Fatalf("the sibling checkout was touched: %v", serr)
	}
}

// TestRemoveWorktreeDeletesLinkSafely puts a junction into the worktree's own
// dependency directory — the common case, not the rare one — and proves the
// sibling survives. The removal renames the folder into the trash and answers;
// the reaper's link-safe walk is what deletes it, so the unlinked link is
// counted on the reap's stats, not the answer's.
func TestRemoveWorktreeDeletesLinkSafely(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/with-junction"))
	if err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(fx.Base, "shared-constants")
	if err := os.MkdirAll(filepath.Join(sibling, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(sibling, "src", "index.js"), "shared\n")
	scope := filepath.Join(created.Path, "node_modules", "@aiexpedite")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatal(err)
	}
	makeAbsDirLink(t, filepath.Join(scope, "shared-constants"), sibling)
	// The junction moves into the trash with the folder, past the original
	// path makeAbsDirLink unlinks at cleanup: the trash is removed link-safely
	// before tempRootDir's own cleanup could follow it.
	cleanTrashLinkSafely(t, fx.Root)

	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || res.Reclaim != trashReclaimDeferred {
		t.Fatalf("res = %+v", res)
	}
	stats := reapWorktreeTrash(fx.Root)
	if stats.Reaped != 1 || stats.Failed != 0 {
		t.Fatalf("reap = %+v, want the entry reaped", stats)
	}
	if stats.Deleted.Links != 1 {
		t.Fatalf("links unlinked = %d, want 1", stats.Deleted.Links)
	}
	if _, serr := os.Stat(filepath.Join(sibling, "src", "index.js")); serr != nil {
		t.Fatalf("the sibling repository was emptied through the junction: %v", serr)
	}
}

// NOTHING USED TO REMOVE THE FEATURE DIRECTORY. The delete takes
// `<root>/aixwt/<feature>/<repo>` and left `<feature>` standing, so even a
// perfect retirement grew `aixwt/` by one dead directory per retired feature
// per computer, for ever.
func TestRemoveWorktreeRemovesTheEmptiedFeatureDirectory(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	if _, err := ensureWorktree(ctx, fx.ensureReq("feature/prune-me")); err != nil {
		t.Fatal(err)
	}
	featureDir := filepath.Join(fx.Root, "aixwt", wtTestFeatureFolder)
	if _, err := os.Stat(featureDir); err != nil {
		t.Fatalf("the fixture never made the feature directory: %v", err)
	}

	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || !res.FeatureDirRemoved {
		t.Fatalf("res = %+v", res)
	}
	if _, serr := os.Stat(featureDir); !os.IsNotExist(serr) {
		t.Fatalf("the emptied feature directory survived: %v", serr)
	}
	// The aixwt root is SHARED and is never the thing being pruned.
	if _, serr := os.Stat(filepath.Join(fx.Root, "aixwt")); serr != nil {
		t.Fatalf("the shared aixwt root was removed: %v", serr)
	}
}

// The emptiness proof is the removal itself, so a sibling repository's
// worktree — or anything a person left in the feature folder — keeps it.
func TestRemoveWorktreeKeepsAFeatureDirectoryThatStillHasSomething(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	if _, err := ensureWorktree(ctx, fx.ensureReq("feature/keep-the-folder")); err != nil {
		t.Fatal(err)
	}
	featureDir := filepath.Join(fx.Root, "aixwt", wtTestFeatureFolder)
	sibling := filepath.Join(featureDir, "other-repo-0a1b2c")
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(sibling, "README.md"), "a sibling worktree\n")

	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed {
		t.Fatalf("res = %+v", res)
	}
	if res.FeatureDirRemoved {
		t.Fatal("reported removing a feature directory that still had a sibling in it")
	}
	if _, serr := os.Stat(filepath.Join(sibling, "README.md")); serr != nil {
		t.Fatalf("the sibling worktree was removed with the feature directory: %v", serr)
	}
}

// ─── __worktree_evict_deps__ ────────────────────────────────────────────────

func (fx wtFixture) evictReq(dirs ...string) worktreeEvictDepsRequest {
	return worktreeEvictDepsRequest{
		Root: fx.Root, MainRepo: fx.MainRepo, Path: fx.wtPath("demo"), Dirs: dirs,
	}
}

// markDirForTest records a provenance marker the way `prepare` would.
func markDirForTest(t *testing.T, wtPath, rel string) {
	t.Helper()
	wt, err := resolveWorktreePath(filepath.Dir(filepath.Dir(filepath.Dir(wtPath))), wtPath)
	if err != nil {
		t.Fatal(err)
	}
	cand, err := resolveInsideWorktree(wt, rel)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := recordDepsMarker(wt, worktreeDepsSpec{Ecosystem: "npm", Dir: rel}, cand.Abs, "lockdigest"); err != nil {
		t.Fatal(err)
	}
}

func TestEvictDepsKeepsADirectoryWithNoMarker(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/evict"))
	if err != nil {
		t.Fatal(err)
	}
	// Build output the agent produced inside its own CLI session: ignored by
	// git, large, rebuildable — and with NO baseline, so not evictable.
	wtWrite(t, filepath.Join(created.Path, "dist", "bundle.js"), "built\n")

	res, err := evictWorktreeDeps(ctx, fx.evictReq("dist"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Evicted) != 0 || len(res.Kept) != 1 || res.Kept[0].Reason != evictReasonNoMarker {
		t.Fatalf("res = %+v, want kept with %q", res, evictReasonNoMarker)
	}
	if _, serr := os.Stat(filepath.Join(created.Path, "dist", "bundle.js")); serr != nil {
		t.Fatalf("markerless build output was deleted: %v", serr)
	}
}

func TestEvictDepsKeepsADirectoryGitDoesNotIgnore(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/evict-unignored"))
	if err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(created.Path, "generated", "a.js"), "x\n")
	markDirForTest(t, created.Path, "generated")

	res, err := evictWorktreeDeps(ctx, fx.evictReq("generated"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Kept) != 1 || res.Kept[0].Reason != evictReasonNotIgnored {
		t.Fatalf("res = %+v, want kept with %q", res, evictReasonNotIgnored)
	}
}

func TestEvictDepsKeepsADirectoryHoldingTrackedFiles(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	// A repository that commits a generated bundle on purpose, inside a path
	// that is also gitignored by pattern. A single tracked file inside
	// disqualifies the whole directory.
	wtWrite(t, filepath.Join(fx.MainRepo, "dist", "committed.js"), "on purpose\n")
	wtMustGit(t, fx.MainRepo, "add", "-f", "dist/committed.js")
	wtMustGit(t, fx.MainRepo, "commit", "-m", "commit a generated bundle on purpose")
	wtMustGit(t, fx.MainRepo, "push", "origin", "main")

	created, err := ensureWorktree(ctx, fx.ensureReq("feature/tracked-dist"))
	if err != nil {
		t.Fatal(err)
	}
	markDirForTest(t, created.Path, "dist")
	res, err := evictWorktreeDeps(ctx, fx.evictReq("dist"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Kept) != 1 || res.Kept[0].Reason != evictReasonTrackedContent {
		t.Fatalf("res = %+v, want kept with %q", res, evictReasonTrackedContent)
	}
	if _, serr := os.Stat(filepath.Join(created.Path, "dist", "committed.js")); serr != nil {
		t.Fatalf("a tracked file was deleted: %v", serr)
	}
}

// TestEvictDepsKeepsATouchedTree is the "creation marker is not enough" rule: an
// agent that patched an ignored dependency to debug it passes every other
// check.
func TestEvictDepsKeepsATouchedTree(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/touched"))
	if err != nil {
		t.Fatal(err)
	}
	patched := filepath.Join(created.Path, "node_modules", "pkg", "index.js")
	wtWrite(t, patched, "original\n")
	markDirForTest(t, created.Path, "node_modules")

	// The agent patches it to debug something.
	wtWrite(t, patched, "patched by the agent to debug\n")

	res, err := evictWorktreeDeps(ctx, fx.evictReq("node_modules"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Evicted) != 0 || len(res.Kept) != 1 {
		t.Fatalf("res = %+v, want kept", res)
	}
	if res.Kept[0].Reason != evictReasonBaselineMismatch {
		t.Fatalf("reason = %q, want %q", res.Kept[0].Reason, evictReasonBaselineMismatch)
	}
	if res.Kept[0].Diff == nil || res.Kept[0].Diff.Total == 0 {
		t.Fatalf("the diff must be reported: %+v", res.Kept[0])
	}
	if res.Kept[0].Export == "" {
		t.Fatal("what can be saved is exported before the directory is kept")
	}
	if body, _ := os.ReadFile(patched); string(body) != "patched by the agent to debug\n" {
		t.Fatalf("the patched file was deleted or changed: %q", body)
	}
}

// TestEvictDepsSeesADeletionInsideAnIgnoredTree is why a MANIFEST and not bare
// mtimes: an mtime comparison can only see entries that still exist.
func TestEvictDepsSeesADeletionInsideAnIgnoredTree(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/deleted-dep"))
	if err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(created.Path, "node_modules", "pkg", "a.js"), "a\n")
	wtWrite(t, filepath.Join(created.Path, "node_modules", "pkg", "b.js"), "b\n")
	markDirForTest(t, created.Path, "node_modules")
	if err := os.Remove(filepath.Join(created.Path, "node_modules", "pkg", "b.js")); err != nil {
		t.Fatal(err)
	}

	res, err := evictWorktreeDeps(ctx, fx.evictReq("node_modules"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Kept) != 1 || res.Kept[0].Reason != evictReasonBaselineMismatch {
		t.Fatalf("res = %+v, want the deletion to be seen", res)
	}
	if len(res.Kept[0].Diff.Deleted) != 1 {
		t.Fatalf("diff = %+v, want one deletion", res.Kept[0].Diff)
	}
}

func TestEvictDepsRemovesAnUntouchedMarkedTree(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/evictable"))
	if err != nil {
		t.Fatal(err)
	}
	deps := filepath.Join(created.Path, "node_modules")
	wtWrite(t, filepath.Join(deps, "pkg", "index.js"), "dependency\n")
	// A junction into a sibling checkout, where one actually lives.
	sibling := filepath.Join(fx.Base, "sibling")
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(sibling, "keep.js"), "keep\n")
	if err := os.MkdirAll(filepath.Join(deps, "@aiexpedite"), 0o755); err != nil {
		t.Fatal(err)
	}
	makeAbsDirLink(t, filepath.Join(deps, "@aiexpedite", "shared"), sibling)
	markDirForTest(t, created.Path, "node_modules")

	// A dry run proves the verdict without deleting.
	dry := fx.evictReq("node_modules")
	dry.DryRun = true
	dryRes, err := evictWorktreeDeps(ctx, dry)
	if err != nil {
		t.Fatal(err)
	}
	if len(dryRes.Evictable) != 1 || len(dryRes.Evicted) != 0 || !dryRes.DepsReady {
		t.Fatalf("dry run = %+v, kept = %+v, want evictable and nothing deleted", dryRes, dryRes.Kept)
	}
	if _, serr := os.Stat(filepath.Join(deps, "pkg", "index.js")); serr != nil {
		t.Fatalf("a dry run deleted something: %v", serr)
	}

	res, err := evictWorktreeDeps(ctx, fx.evictReq("node_modules"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Evicted) != 1 || len(res.Kept) != 0 {
		t.Fatalf("res = %+v, want one eviction", res)
	}
	if res.DepsReady {
		t.Fatal("depsReady must go false so the next start rebuilds rather than trusting a half-tree")
	}
	if _, serr := os.Lstat(deps); !os.IsNotExist(serr) {
		t.Fatalf("node_modules survived: %v", serr)
	}
	// The worktree itself is intact and resumable: the path, the branch and
	// the tracked files are all still there.
	if _, serr := os.Stat(filepath.Join(created.Path, "README.md")); serr != nil {
		t.Fatalf("the worktree's tracked files went with the dependencies: %v", serr)
	}
	if branch := wtMustGit(t, created.Path, "symbolic-ref", "--short", "HEAD"); branch != "feature/evictable" {
		t.Fatalf("branch = %q", branch)
	}
	// And the sibling checkout survived the junction.
	if _, serr := os.Stat(filepath.Join(sibling, "keep.js")); serr != nil {
		t.Fatalf("the sibling checkout was emptied through the junction: %v", serr)
	}
	// The marker went with it, so a later pass cannot approve a rebuilt tree
	// against a stale baseline.
	if marker, _ := readDepsMarker(deps); marker != nil {
		t.Fatal("the provenance marker outlived the directory")
	}
}

func TestEvictDepsRefusesAPathOutsideTheWorktree(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	if _, err := ensureWorktree(ctx, fx.ensureReq("feature/evict-escape")); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{
		"climbing out": "../../../demo/node_modules",
		"absolute":     filepath.Join(fx.MainRepo, "node_modules"),
		"the worktree": ".",
		"a .. segment": "node_modules/..",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := evictWorktreeDeps(ctx, fx.evictReq(dir)); err == nil {
				t.Fatalf("admitted %q", dir)
			} else if worktreePolicyRuleOf(err) == "" {
				t.Fatalf("the refusal should name a policy rule, got: %v", err)
			}
		})
	}
}

func TestEvictDepsRefusesALinkedDependencyDirectory(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/linked-deps"))
	if err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(fx.Base, "shared-node-modules")
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(sibling, "keep.js"), "keep\n")
	makeAbsDirLink(t, filepath.Join(created.Path, "node_modules"), sibling)

	if _, err := evictWorktreeDeps(ctx, fx.evictReq("node_modules")); err == nil {
		t.Fatal("admitted a dependency directory that is itself a link")
	} else if got := worktreePolicyRuleOf(err); got != rulePathComponentIsLink {
		t.Fatalf("rule = %q, want %q (%v)", got, rulePathComponentIsLink, err)
	}
	if _, serr := os.Stat(filepath.Join(sibling, "keep.js")); serr != nil {
		t.Fatalf("the link target was touched: %v", serr)
	}
}

// TestRemoveDetachedCompanionRescuesItsOwnCommits covers the shape that has no
// branch and therefore no upstream.
//
// A companion is DETACHED, and a detached HEAD can hold commits an earlier run
// made while the working tree looks pristine — that is exactly the "diverged
// companion" ensure reports and leaves alone. A removal that only checked
// `@{u}..HEAD` would find no upstream, conclude nothing, and delete the only
// copy of those commits.
// THE CASE THAT ACTUALLY NEEDS RESCUING: a DETACHED companion.
//
// Measured, and it is the only real loss case. A branch worktree's commits
// survive removal on their own ref; a detached worktree's HEAD and reflog live
// in the admin directory that step 2 deletes, and the object was measurably
// pruned afterwards. So this is where a ref has to be created - and it is
// created LOCALLY, in the main repository, never pushed.
func TestRemoveDetachedCompanionSavesItsCommitsLocally(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	companion, sha := fx.detachedCompanionWithACommit(t, "feature/companion-removal", "left-behind.txt")

	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("lib")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || res.Kept {
		t.Fatalf("res = %+v, want removed", res)
	}
	if res.RescueOutcome != rescueOutcomeBranchCreated || res.RescuePushed {
		t.Fatalf("res = %+v, want %q and no push", res, rescueOutcomeBranchCreated)
	}
	if !strings.HasPrefix(res.RescueBranch, "aix/rescue/") {
		t.Fatalf("res.RescueBranch = %q, want an aix/rescue/ ref", res.RescueBranch)
	}
	// The ref is in the MAIN repository and holds the companion's own commit.
	if held := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/"+res.RescueBranch); held != sha {
		t.Fatalf("%s is at %s, want %s", res.RescueBranch, held, sha)
	}
	if _, serr := os.Lstat(companion); !os.IsNotExist(serr) {
		t.Fatalf("the companion directory survived: %v", serr)
	}
	// NOTHING OF OURS REACHED THE REMOTE.
	assertNoRescueRefOnTheRemote(t, fx)
}

// A ref already taken BY ANOTHER COMMIT gets a name of its own, and the first
// ref is never moved.
//
// `git branch <name> <sha>` creates and never resets, which is the same rule
// createWorktree applies to `worktree add -B`: moving a ref can discard the
// only name a commit had. So a second retirement of the same (feature,
// repository) has to disambiguate instead.
func TestRemoveDetachedCompanionDisambiguatesATakenRescueRef(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	_, firstSha := fx.detachedCompanionWithACommit(t, "feature/twice", "first.txt")

	first, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("lib")))
	if err != nil {
		t.Fatalf("first removeWorktree: %v", err)
	}
	if first.RescueOutcome != rescueOutcomeBranchCreated {
		t.Fatalf("first = %+v, want %q", first, rescueOutcomeBranchCreated)
	}

	// The same feature folder and repository again, at a DIFFERENT commit.
	_, secondSha := fx.detachedCompanionWithACommit(t, "feature/twice", "second.txt")
	if secondSha == firstSha {
		t.Fatal("premise wrong: the second companion must hold a different commit")
	}
	second, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("lib")))
	if err != nil {
		t.Fatalf("second removeWorktree: %v", err)
	}
	if !second.Removed || second.RescueOutcome != rescueOutcomeBranchCreated {
		t.Fatalf("second = %+v, want removed and %q", second, rescueOutcomeBranchCreated)
	}
	if second.RescueBranch == first.RescueBranch {
		t.Fatalf("both retirements used %q; the second must take a name of its own", first.RescueBranch)
	}
	// Each ref holds its own commit, and the first was not moved.
	if held := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/"+first.RescueBranch); held != firstSha {
		t.Fatalf("%s moved to %s, want %s", first.RescueBranch, held, firstSha)
	}
	if held := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/"+second.RescueBranch); held != secondSha {
		t.Fatalf("%s is at %s, want %s", second.RescueBranch, held, secondSha)
	}
}

// A SECOND retirement at the SAME commit is idempotent: `git branch` refuses a
// name that exists even when it already points at the commit asked for, so an
// "already exists" has to read as success or every repeat retirement would be
// kept for ever.
func TestRemoveDetachedCompanionIsIdempotentAtTheSameCommit(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	_, sha := fx.detachedCompanionWithACommit(t, "feature/again", "once.txt")

	first, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("lib")))
	if err != nil {
		t.Fatalf("first removeWorktree: %v", err)
	}
	// Re-made and detached at exactly the same commit, so the ref this
	// retirement wants already exists and already holds it.
	fx.detachedCompanionAt(t, "feature/again", sha)
	second, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("lib")))
	if err != nil {
		t.Fatalf("second removeWorktree: %v", err)
	}
	if !second.Removed || second.Kept {
		t.Fatalf("second = %+v, want removed", second)
	}
	if second.RescueBranch != first.RescueBranch {
		t.Fatalf("second took %q, want the existing %q", second.RescueBranch, first.RescueBranch)
	}
}

// Pushing a detached companion's commits still works, on request.
func TestRemoveDetachedCompanionPushesWhenAsked(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	_, sha := fx.detachedCompanionWithACommit(t, "feature/companion-push", "pushed.txt")

	on := true
	req := fx.removeReq(fx.wtPath("lib"))
	req.AllowRescuePush = &on
	res, err := removeWorktree(ctx, req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.RescuePushed || !res.Removed {
		t.Fatalf("res = %+v, want rescue pushed then removed", res)
	}
	if rescued := wtMustGit(t, fx.Remote, "rev-parse", "refs/heads/"+res.RescueBranch); rescued != sha {
		t.Fatalf("rescue ref is at %s, want the companion's own commit %s", rescued, sha)
	}
}

// assertNoRescueRefOnTheRemote is the half of invariant 4 that is easy to
// forget: it is not enough that we did not MEAN to push, the remote has to be
// empty of our refs.
func assertNoRescueRefOnTheRemote(t *testing.T, fx wtFixture) {
	t.Helper()
	out, err := wtGit(context.Background(), fx.Remote, "for-each-ref", "--format=%(refname)", "refs/heads/aix")
	if err != nil {
		t.Fatalf("reading the remote's refs: %v", err)
	}
	if out != "" {
		t.Fatalf("the remote gained %q without consent", out)
	}
}

// detachedCompanionWithACommit builds the companion these tests need: detached
// at <remote>/<default>, holding one commit that exists nowhere else. Returns
// its path and that commit's sha.
func (fx wtFixture) detachedCompanionWithACommit(t *testing.T, branch, file string) (string, string) {
	t.Helper()
	companion := fx.ensureDetachedCompanion(t, branch)
	wtWrite(t, filepath.Join(companion, file), "the only copy\n")
	wtMustGit(t, companion, "add", "-A")
	wtMustGit(t, companion, "commit", "-m", "work nobody pushed")
	return companion, wtMustGit(t, companion, "rev-parse", "HEAD")
}

// detachedCompanionAt re-makes the companion and leaves it detached at sha,
// with no commit of its own.
func (fx wtFixture) detachedCompanionAt(t *testing.T, branch, sha string) string {
	t.Helper()
	companion := fx.ensureDetachedCompanion(t, branch)
	wtMustGit(t, companion, "checkout", "--detach", sha)
	return companion
}

func (fx wtFixture) ensureDetachedCompanion(t *testing.T, branch string) string {
	t.Helper()
	ctx := context.Background()
	yes := true
	req := fx.ensureReq(branch)
	req.Fetch = &yes
	req.Companions = []worktreeCompanionSpec{{
		MainRepo: fx.MainRepo, Path: fx.wtPath("lib"), DefaultBranch: fx.Default, Remote: "origin",
	}}
	created, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	companion := created.Companions[0].Path
	if state, serr := wtReadState(ctx, companion); serr != nil || !state.Detached {
		t.Fatalf("premise wrong: the companion should be detached (%+v, %v)", state, serr)
	}
	return companion
}

// ─── __worktree_remove__ with discardChanges (a confirmed feature delete) ────

func TestRemoveWorktreeDiscardChangesRemovesAnUncommittedTree(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/discard-dirty"))
	if err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(created.Path, "not-committed.txt"), "the person was told\n")

	req := fx.removeReq(fx.wtPath("demo"))
	req.DiscardChanges = true
	res, err := removeWorktree(ctx, req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || res.Kept || !res.AdminDirRemoved || !res.ChangesDiscarded {
		t.Fatalf("res = %+v, want removed with changes discarded", res)
	}
	if res.RescuePushed {
		t.Fatal("discardChanges must not push a rescue branch")
	}
	if _, serr := os.Lstat(created.Path); !os.IsNotExist(serr) {
		t.Fatalf("the worktree directory survived: %v", serr)
	}
}

func TestRemoveWorktreeDiscardChangesRemovesUnpushedWorkWithoutRescue(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/discard-unpushed"))
	if err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(created.Path, "work.txt"), "committed, never pushed\n")
	wtMustGit(t, created.Path, "add", "-A")
	wtMustGit(t, created.Path, "commit", "-m", "unpushed")

	req := fx.removeReq(fx.wtPath("demo"))
	req.DiscardChanges = true
	res, err := removeWorktree(ctx, req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || res.RescuePushed || !res.ChangesDiscarded {
		t.Fatalf("res = %+v, want removed, no rescue push, changes discarded", res)
	}
}

func TestRemoveWorktreeDiscardChangesStillRefusesALinkedPath(t *testing.T) {
	fx := newWorktreeFixture(t)
	sibling := filepath.Join(fx.Base, "sibling-checkout")
	if err := os.MkdirAll(filepath.Join(sibling, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(sibling, "precious.txt"), "do not delete\n")
	if err := os.MkdirAll(filepath.Join(fx.Root, "aixwt", wtTestFeatureFolder), 0o755); err != nil {
		t.Fatal(err)
	}
	makeAbsDirLink(t, filepath.Join(fx.Root, "aixwt", wtTestFeatureFolder, "demo"+wtTestRepoDiscriminator), sibling)

	req := fx.removeReq(fx.wtPath("demo"))
	req.DiscardChanges = true
	if _, err := removeWorktree(context.Background(), req); err == nil {
		t.Fatal("discardChanges admitted a worktree path that is a link into a sibling checkout")
	}
	if _, serr := os.Stat(filepath.Join(sibling, "precious.txt")); serr != nil {
		t.Fatalf("the sibling checkout was touched: %v", serr)
	}
}

func TestRemoveWorktreeDiscardChangesStillKeepsOnABranchMismatch(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/discard-actual"))
	if err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(created.Path, "dirty.txt"), "x\n")
	req := fx.removeReq(fx.wtPath("demo"))
	req.DiscardChanges = true
	req.Branch = "feature/what-the-server-thinks"
	res, err := removeWorktree(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed || res.KeptReason != keptReasonBranchMismatch {
		t.Fatalf("res = %+v, want kept with %q", res, keptReasonBranchMismatch)
	}
}

// ─── the git floor (T1.13) ──────────────────────────────────────────────────

// wtTestGitBelowFloor is a git under worktreeMinGitVersion (Debian 10 ships
// 2.20.1).
const wtTestGitBelowFloor = "2.20.0"

// Contract pin: `enforceGitFloor` is the request field terminal-service sends. The literal IS the assertion; a rename would leave
// every computer creating worktrees below the floor under `enforce`, because
// an unknown field is ignored.
func TestEnsureRequestDecodesEnforceGitFloor(t *testing.T) {
	var req worktreeEnsureRequest
	if err := decodeEnvSetupArgs([]string{`{"enforceGitFloor":true}`}, &req); err != nil || !req.EnforceGitFloor {
		t.Fatalf("enforceGitFloor did not decode: %+v, %v", req, err)
	}
	var absent worktreeEnsureRequest
	if err := decodeEnvSetupArgs([]string{`{}`}, &absent); err != nil || absent.EnforceGitFloor {
		t.Fatalf("an absent enforceGitFloor must read as false: %+v, %v", absent, err)
	}
}

// wtGitFloorNote is the note an ensure carries for a worktree it created on
// wtTestGitBelowFloor without enforceGitFloor.
func wtGitFloorNote() string {
	return ruleGitTooOld + ": git " + wtTestGitBelowFloor + " is below " + worktreeMinGitVersion
}

// assertNothingCreatedAt proves a refused creation left no trace of the
// worktree at rel: no folder under the root, no worktree registered there, no
// admin record naming it, and no branch.
func assertNothingCreatedAt(t *testing.T, fx wtFixture, rel, branch string) {
	t.Helper()
	ctx := context.Background()
	abs := filepath.Join(fx.Root, rel)
	if _, err := os.Lstat(filepath.Dir(abs)); !os.IsNotExist(err) {
		t.Fatalf("the feature folder %s exists (%v); a refusal creates nothing", filepath.Dir(abs), err)
	}
	entries, err := wtListWorktrees(ctx, fx.MainRepo)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := wtFindWorktree(entries, abs); ok {
		t.Fatalf("git registered a worktree at %s", abs)
	}
	if admin, err := findAdminDirForPath(fx.MainRepo, abs); err != nil || admin != "" {
		t.Fatalf("an admin record names %s: %q (%v)", abs, admin, err)
	}
	if branch != "" {
		if exists, err := wtLocalBranchExists(ctx, fx.MainRepo, branch); err != nil || exists {
			t.Fatalf("branch %s exists = %v (%v); a refusal creates no branch", branch, exists, err)
		}
	}
}

func TestEnsureRefusesANewWorktreeBelowTheGitFloorWhenAsked(t *testing.T) {
	fx := newWorktreeFixture(t)
	pinWorktreeGitVersion(t, wtTestGitBelowFloor, true)

	req := fx.ensureReq("feature/old-git")
	req.EnforceGitFloor = true
	res, err := ensureWorktree(context.Background(), req)
	if rule := worktreePolicyRuleOf(err); rule != ruleGitTooOld {
		t.Fatalf("rule = %q, want %q (err: %v)", rule, ruleGitTooOld, err)
	}
	if res.Created || res.Registered {
		t.Fatalf("res = %+v, want nothing created", res)
	}
	// The refusal travels to the server: it names the version, never a path.
	assertNoLocalPaths(t, "the git_too_old refusal", err.Error(), fx.Base, fx.MainRepo)
	assertNothingCreatedAt(t, fx, req.Path, req.Branch)
}

// Without the flag nothing is refused (every ensure today's server sends, and
// what T1.14's observe position is to send, Not built (T1.14)): the worktree
// is created as before, and the ensure says why it would not be.
func TestEnsureCreatesBelowTheGitFloorWithANoteWithoutTheFlag(t *testing.T) {
	fx := newWorktreeFixture(t)
	pinWorktreeGitVersion(t, wtTestGitBelowFloor, true)

	res, err := ensureWorktree(context.Background(), fx.ensureReq("feature/old-git"))
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if !res.Created || !res.Registered || res.Branch != "feature/old-git" {
		t.Fatalf("res = %+v, want the worktree created on feature/old-git", res)
	}
	if !slices.Contains(res.Notes, wtGitFloorNote()) {
		t.Fatalf("notes = %q, want %q", res.Notes, wtGitFloorNote())
	}
}

// A version that does not parse is unknown, never old: with the flag, the
// worktree is still created, and nothing is said about git.
func TestEnsureWithAnUnparsedGitVersionNeverRefuses(t *testing.T) {
	fx := newWorktreeFixture(t)
	pinWorktreeGitVersion(t, "", false)

	req := fx.ensureReq("feature/unknown-git")
	req.EnforceGitFloor = true
	res, err := ensureWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("ensure refused on an unknown git version: %v", err)
	}
	if !res.Created {
		t.Fatalf("res = %+v, want the worktree created", res)
	}
	for _, note := range res.Notes {
		if strings.HasPrefix(note, ruleGitTooOld) {
			t.Fatalf("notes = %q; an unknown version says nothing about the floor", res.Notes)
		}
	}
}

// Only the creation of a NEW worktree is gated. An existing one is reused, and
// listed and removed, below the floor and with the flag, and none of those
// paths reads the version at all.
func TestEnsureReusesListsAndRemovesAnExistingWorktreeBelowTheGitFloor(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	req := fx.ensureReq("feature/existing")
	created, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}

	calls := pinWorktreeGitVersion(t, wtTestGitBelowFloor, true)
	req.EnforceGitFloor = true
	reused, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("an existing worktree was refused below the git floor: %v", err)
	}
	if reused.Created || !reused.Registered || reused.Head != created.Head {
		t.Fatalf("reused = %+v, want the existing worktree at %s", reused, created.Head)
	}
	if slices.Contains(reused.Notes, wtGitFloorNote()) {
		t.Fatalf("notes = %q; the reuse of an existing worktree is not gated", reused.Notes)
	}

	listed, err := listWorktrees(ctx, worktreeListRequest{Root: fx.Root, MainRepos: []string{fx.MainRepo}})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(listed.Worktrees) != 1 {
		t.Fatalf("listed = %+v, want the one worktree", listed.Worktrees)
	}

	removed, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if !removed.Removed {
		t.Fatalf("removed = %+v, want the worktree removed below the git floor", removed)
	}
	if *calls != 0 {
		t.Fatalf("reuse, listing and removal read the git version %d time(s); only a creation may", *calls)
	}
}

// A registered worktree whose folder is gone is RECREATED, which is a creation,
// so the flag refuses it, and before the stale admin record is cleared: git's
// bookkeeping is left exactly as it was.
func TestEnsureRefusesRecreatingBelowTheGitFloorBeforeTheStaleRecordIsCleared(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	req := fx.ensureReq("feature/gone")
	created, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	adminBefore, err := findAdminDirForPath(fx.MainRepo, created.Path)
	if err != nil || adminBefore == "" {
		t.Fatalf("precondition: no admin record for %s (%v)", created.Path, err)
	}
	// Deleted by hand, NOT with `git worktree remove`, so the admin record
	// stays. The fixture's worktree holds no link.
	if err := os.RemoveAll(created.Path); err != nil {
		t.Fatal(err)
	}

	pinWorktreeGitVersion(t, wtTestGitBelowFloor, true)
	req.EnforceGitFloor = true
	_, err = ensureWorktree(ctx, req)
	if rule := worktreePolicyRuleOf(err); rule != ruleGitTooOld {
		t.Fatalf("rule = %q, want %q (err: %v)", rule, ruleGitTooOld, err)
	}
	if _, serr := os.Stat(created.Path); serr == nil {
		t.Fatal("the worktree folder was recreated below the git floor")
	}
	if adminAfter, err := findAdminDirForPath(fx.MainRepo, created.Path); err != nil || adminAfter != adminBefore {
		t.Fatalf("the stale admin record was touched: %q before, %q after (%v)", adminBefore, adminAfter, err)
	}
}

// A NEW companion passes the same floor. With the flag it is refused with the
// rule as its reason and nothing created, while the ensure of the worktree
// that exists goes on.
func TestEnsureCompanionBelowTheGitFloorReportsTheRuleAsItsReason(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	req := fx.ensureReq("feature/with-companion")
	if _, err := ensureWorktree(ctx, req); err != nil {
		t.Fatalf("ensure: %v", err)
	}

	pinWorktreeGitVersion(t, wtTestGitBelowFloor, true)
	req.EnforceGitFloor = true
	req.Companions = []worktreeCompanionSpec{{
		MainRepo: fx.MainRepo, Path: fx.wtPath("lib"), DefaultBranch: fx.Default, Remote: "origin",
	}}
	res, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("the ensure of an existing worktree failed on its companion: %v", err)
	}
	if len(res.Companions) != 1 {
		t.Fatalf("companions = %+v, want one", res.Companions)
	}
	got := res.Companions[0]
	if got.Reason != ruleGitTooOld || got.Created || got.Error == "" {
		t.Fatalf("companion = %+v, want refused with reason %q", got, ruleGitTooOld)
	}
	companionAbs := filepath.Join(fx.Root, fx.wtPath("lib"))
	if _, serr := os.Lstat(companionAbs); !os.IsNotExist(serr) {
		t.Fatalf("the companion folder exists (%v); a refusal creates nothing", serr)
	}
	entries, err := wtListWorktrees(ctx, fx.MainRepo)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := wtFindWorktree(entries, companionAbs); ok {
		t.Fatal("git registered the refused companion")
	}
}

// Without the flag a worktree and its companion are both created below the
// floor, and the ensure carries the note once: it is about this computer's git,
// not about either worktree.
func TestEnsureBelowTheGitFloorCarriesItsNoteOnceForAWorktreeAndACompanion(t *testing.T) {
	fx := newWorktreeFixture(t)
	pinWorktreeGitVersion(t, wtTestGitBelowFloor, true)

	req := fx.ensureReq("feature/old-git-companion")
	req.Companions = []worktreeCompanionSpec{{
		MainRepo: fx.MainRepo, Path: fx.wtPath("lib"), DefaultBranch: fx.Default, Remote: "origin",
	}}
	res, err := ensureWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if !res.Created || len(res.Companions) != 1 || !res.Companions[0].Created {
		t.Fatalf("res = %+v, want the worktree and its companion created", res)
	}
	count := 0
	for _, note := range res.Notes {
		if note == wtGitFloorNote() {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("notes = %q, want %q exactly once", res.Notes, wtGitFloorNote())
	}
}

// ─── the busy answer on the wire ────────────────────────────────────────────

// Through the device command, as terminal-service sends it: `minIdleMs` in the
// request reaches the idle proof, and the busy answer is the JSON
// shared-constants classifyWorktreeRemoveAnswer reads (`busy` a literal true,
// `removed` and `kept` false, `busyReason`, and `busyObservedAgeMs` a number
// when the age is not zero). Without `minIdleMs` the same folder is removed.
func TestWorktreeRemoveCommandCarriesMinIdleAndTheBusyAnswer(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/on-the-wire"))
	if err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(created.Path, "work.txt"), "committed just now\n")
	wtMustGit(t, created.Path, "add", "-A")
	wtMustGit(t, created.Path, "commit", "-m", "just now")

	run := func(minIdleMs int64) map[string]any {
		t.Helper()
		req := map[string]any{
			"root": fx.Root, "mainRepo": fx.MainRepo, "path": fx.wtPath("demo"),
			"remote": "origin", "defaultBranch": fx.Default,
		}
		if minIdleMs != 0 {
			req["minIdleMs"] = minIdleMs
		}
		args, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		out, err := runWorktreeDeviceCommand(ctx, commandMsg{Command: worktreeRemoveCommand, Args: []string{string(args)}})
		if err != nil {
			t.Fatalf("%s: %v", worktreeRemoveCommand, err)
		}
		var answer map[string]any
		if err := json.Unmarshal([]byte(out), &answer); err != nil {
			t.Fatalf("answer %q: %v", out, err)
		}
		return answer
	}

	busy := run(3600000)
	if busy["busy"] != true || busy["removed"] != false || busy["kept"] != false ||
		busy["busyReason"] != worktreeBusyRecentGitActivity {
		t.Fatalf("answer = %v, want busy %q", busy, worktreeBusyRecentGitActivity)
	}
	if age, present := busy["busyObservedAgeMs"]; present {
		if n, ok := age.(float64); !ok || n <= 0 || n >= 60000 {
			t.Fatalf("busyObservedAgeMs = %v, want a number of milliseconds under a minute", age)
		}
	}
	if detail, _ := busy["detail"].(string); detail == "" {
		t.Fatalf("answer = %v, want a detail sentence", busy)
	}
	if _, err := os.Stat(created.Path); err != nil {
		t.Fatalf("a busy answer removed the folder: %v", err)
	}

	removed := run(0)
	if removed["removed"] != true || removed["kept"] != false {
		t.Fatalf("answer = %v, want removed", removed)
	}
	if _, present := removed["busy"]; present {
		t.Fatalf("a removed answer carried busy: %v", removed)
	}
}

// ─── a branch git still records in another worktree ─────────────────────────

// The other feature folders of the same root the holder tests place a worktree
// in: an earlier placement of the feature, and the one being prepared now. The
// two share the feature's key (a1b2c3d4e5f6) under different slugs, as when a
// feature's title changed; wtTestAnotherFeatureFolder is a different feature.
const (
	wtTestOldFeatureFolder     = "old-a1b2c3d4e5f6"
	wtTestNewFeatureFolder     = "new-a1b2c3d4e5f6"
	wtTestAnotherFeatureFolder = "another-0f1e2d3c4b5a"
)

func (fx wtFixture) featureReq(featureFolder, branch string) worktreeEnsureRequest {
	req := fx.ensureReq(branch)
	req.Path = filepath.Join("aixwt", featureFolder, "demo"+wtTestRepoDiscriminator)
	return req
}

// vanishedHolder ensures branch at the old feature folder and deletes that
// folder by hand, NOT with `git worktree remove`, so git's record of it stays
// and still holds the branch. It returns the old path and its admin record.
func (fx wtFixture) vanishedHolder(t *testing.T, branch string) (string, string) {
	t.Helper()
	created, err := ensureWorktree(context.Background(), fx.featureReq(wtTestOldFeatureFolder, branch))
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	admin, err := findAdminDirForPath(fx.MainRepo, created.Path)
	if err != nil || admin == "" {
		t.Fatalf("premise: no admin record for %s (%v)", created.Path, err)
	}
	if err := os.RemoveAll(filepath.Dir(created.Path)); err != nil {
		t.Fatal(err)
	}
	return created.Path, admin
}

// assertBranchHeldRefusal checks the refusal names the rule, and that the
// holder's admin record was left exactly where it was.
func assertBranchHeldRefusal(t *testing.T, err error, admin string) {
	t.Helper()
	if rule := worktreePolicyRuleOf(err); rule != ruleBranchHeldByWorktree {
		t.Fatalf("rule = %q, want %q (err: %v)", rule, ruleBranchHeldByWorktree, err)
	}
	if admin == "" {
		return
	}
	if _, serr := os.Stat(admin); serr != nil {
		t.Fatalf("the holder's admin record %s was touched by a refusal: %v", admin, serr)
	}
}

// The regression: a registered worktree whose folder was deleted is recreated
// on its branch. The ensure clears its own stale record, and the list it
// checks the branch against is read AFTER that clear; the list from before it
// named this very path as the holder and refused ("already holds").
func TestEnsureRecreatesARegisteredWorktreeWhoseFolderIsGoneOnItsBranch(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	req := fx.ensureReq("feature/gone")
	created, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if err := os.RemoveAll(created.Path); err != nil {
		t.Fatal(err)
	}

	again, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("recreating = %v, want it created", err)
	}
	if !again.Created || again.Branch != "feature/gone" || again.Head != created.Head {
		t.Fatalf("again = %+v, want created on feature/gone at %s", again, created.Head)
	}
	if !slices.ContainsFunc(again.Notes, func(n string) bool { return strings.Contains(n, "recreating") }) {
		t.Fatalf("notes = %v, want the recreation noted", again.Notes)
	}
}

// A commit only on the local branch survives the recreation: the branch is
// attached unchanged, never reset with -B.
func TestEnsureRecreationKeepsAnUnpushedCommit(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	req := fx.ensureReq("feature/unpushed")
	created, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	wtConfigRepo(t, created.Path)
	wtWrite(t, filepath.Join(created.Path, "work.txt"), "only here\n")
	wtMustGit(t, created.Path, "add", "-A")
	wtMustGit(t, created.Path, "commit", "-m", "unpushed work")
	commit := wtMustGit(t, created.Path, "rev-parse", "HEAD")
	if err := os.RemoveAll(created.Path); err != nil {
		t.Fatal(err)
	}

	again, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("recreating: %v", err)
	}
	if again.Head != commit {
		t.Fatalf("head = %s, want the unpushed commit %s", again.Head, commit)
	}
	if tip := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/feature/unpushed"); tip != commit {
		t.Fatalf("the branch moved to %s, want %s", tip, commit)
	}
}

// A platform worktree at another path (an earlier placement of the feature)
// whose folder is gone still holds the branch in git's records. Its record is
// cleared, noted, and the branch attached at the new path. With the list read
// before that clear, createWorktree would still refuse.
func TestEnsureClearsAVanishedPlatformHolderAtAnotherPath(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	oldPath, _ := fx.vanishedHolder(t, "feature/moved")
	oldHead := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/feature/moved")

	res, err := ensureWorktree(ctx, fx.featureReq(wtTestNewFeatureFolder, "feature/moved"))
	if err != nil {
		t.Fatalf("ensure at the new path = %v, want it created", err)
	}
	if !res.Created || res.Branch != "feature/moved" || res.Head != oldHead {
		t.Fatalf("res = %+v, want created on feature/moved at %s", res, oldHead)
	}
	if admin, err := findAdminDirForPath(fx.MainRepo, oldPath); err != nil || admin != "" {
		t.Fatalf("the vanished holder's record is still there: %q (%v)", admin, err)
	}
	if !slices.ContainsFunc(res.Notes, func(n string) bool {
		return strings.Contains(n, oldPath) && strings.Contains(n, "cleared")
	}) {
		t.Fatalf("notes = %v, want one naming the cleared record %s", res.Notes, oldPath)
	}
}

// A vanished holder placed under an earlier Default working directory (another
// root) is a platform worktree of ITS root: the path policy is run on the
// root three levels above it, that root's trash is checked, and its record is
// cleared.
func TestEnsureClearsAVanishedPlatformHolderUnderAnotherRoot(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	oldRoot := tempRootDir(t)
	oldReq := fx.featureReq(wtTestOldFeatureFolder, "feature/old-root")
	oldReq.Root = oldRoot
	created, err := ensureWorktree(ctx, oldReq)
	if err != nil {
		t.Fatalf("ensure under the old root: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(oldRoot, "aixwt")); err != nil {
		t.Fatal(err)
	}

	res, err := ensureWorktree(ctx, fx.featureReq(wtTestNewFeatureFolder, "feature/old-root"))
	if err != nil || !res.Created || res.Branch != "feature/old-root" {
		t.Fatalf("ensure under the new root = %+v, %v; want it created on feature/old-root", res, err)
	}
	if admin, err := findAdminDirForPath(fx.MainRepo, created.Path); err != nil || admin != "" {
		t.Fatalf("the old root's record is still there: %q (%v)", admin, err)
	}
}

// A locked record is the owner's protection (a worktree on an unmounted
// drive): it is refused and left alone, and nothing is created.
func TestEnsureRefusesALockedVanishedHolder(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.featureReq(wtTestOldFeatureFolder, "feature/locked"))
	if err != nil {
		t.Fatal(err)
	}
	admin, err := findAdminDirForPath(fx.MainRepo, created.Path)
	if err != nil || admin == "" {
		t.Fatalf("premise: no admin record (%v)", err)
	}
	wtMustGit(t, fx.MainRepo, "worktree", "lock", created.Path)
	if err := os.RemoveAll(filepath.Dir(created.Path)); err != nil {
		t.Fatal(err)
	}

	newReq := fx.featureReq(wtTestNewFeatureFolder, "feature/locked")
	_, err = ensureWorktree(ctx, newReq)
	assertBranchHeldRefusal(t, err, admin)
	if !strings.Contains(err.Error(), "locked") {
		t.Fatalf("the refusal should say it may be locked: %v", err)
	}
	assertNothingCreatedAt(t, fx, newReq.Path, "")
}

// A gone worktree that is not a platform path (a person's own, another
// tool's) is never cleared: the refusal tells its owner to prune.
func TestEnsureRefusesAVanishedHolderThatIsNotAPlatformWorktree(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	elsewhere := filepath.Join(fx.Base, "elsewhere", "x")
	wtMustGit(t, fx.MainRepo, "worktree", "add", "-b", "feature/theirs", elsewhere, "origin/main")
	admin, err := findAdminDirForPath(fx.MainRepo, elsewhere)
	if err != nil || admin == "" {
		t.Fatalf("premise: no admin record (%v)", err)
	}
	if err := os.RemoveAll(filepath.Dir(elsewhere)); err != nil {
		t.Fatal(err)
	}

	req := fx.ensureReq("feature/theirs")
	_, err = ensureWorktree(ctx, req)
	assertBranchHeldRefusal(t, err, admin)
	if !strings.Contains(err.Error(), "git worktree prune") {
		t.Fatalf("the refusal should name git worktree prune: %v", err)
	}
	assertNothingCreatedAt(t, fx, req.Path, "")
}

// A vanished platform holder git lists, but whose admin record's back-pointer
// cannot be matched to it, is refused with nothing removed. (A gitdir without
// its `/.git` suffix: git lists the path, findAdminDirForPath finds no record
// naming `<path>/.git`.)
func TestEnsureRefusesAVanishedHolderWhoseRecordCannotBeMatched(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	oldPath, admin := fx.vanishedHolder(t, "feature/unmatched")
	if err := os.WriteFile(filepath.Join(admin, "gitdir"), []byte(filepath.ToSlash(oldPath)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	entries, err := wtListWorktrees(ctx, fx.MainRepo)
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := wtFindWorktree(entries, oldPath); !ok || e.Branch != "feature/unmatched" {
		if os.Getenv("CI") != "" {
			t.Fatalf("this git does not list a record whose gitdir lacks /.git at its path (%+v); CI must run this test", entries)
		}
		t.Skipf("this git does not list a record whose gitdir lacks /.git at its path (%+v)", entries)
	}
	if found, _ := findAdminDirForPath(fx.MainRepo, oldPath); found != "" {
		t.Fatalf("premise: the record still matches %s", oldPath)
	}

	req := fx.featureReq(wtTestNewFeatureFolder, "feature/unmatched")
	_, err = ensureWorktree(ctx, req)
	assertBranchHeldRefusal(t, err, admin)
	if !strings.Contains(err.Error(), "could not be found") {
		t.Fatalf("the refusal should say the record could not be found: %v", err)
	}
	assertNothingCreatedAt(t, fx, req.Path, "")
}

// A blank branch never matches a detached record: the ensure answers "branch
// is required" and clears nothing.
func TestEnsureWithABlankBranchClearsNoDetachedRecord(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	detached := filepath.Join(fx.Root, "aixwt", wtTestOldFeatureFolder, "demo"+wtTestRepoDiscriminator)
	wtMustGit(t, fx.MainRepo, "worktree", "add", "--detach", detached, "origin/main")
	admin, err := findAdminDirForPath(fx.MainRepo, detached)
	if err != nil || admin == "" {
		t.Fatalf("premise: no admin record (%v)", err)
	}
	if err := os.RemoveAll(filepath.Dir(detached)); err != nil {
		t.Fatal(err)
	}

	_, err = ensureWorktree(ctx, fx.featureReq(wtTestNewFeatureFolder, "  "))
	if err == nil || !strings.Contains(err.Error(), "branch is required") {
		t.Fatalf("err = %v, want branch is required", err)
	}
	if _, serr := os.Stat(admin); serr != nil {
		t.Fatalf("the detached record was cleared: %v", serr)
	}
}

// A worktree on disk holding the branch is never moved or cleared, even when
// it is an earlier placement of the same feature: it may hold uncommitted
// work.
func TestEnsureRefusesABranchHeldByAWorktreeOnDisk(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	live, err := ensureWorktree(ctx, fx.featureReq(wtTestOldFeatureFolder, "feature/live"))
	if err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(live.Path, "uncommitted.txt"), "work\n")
	admin, err := findAdminDirForPath(fx.MainRepo, live.Path)
	if err != nil || admin == "" {
		t.Fatalf("premise: no admin record (%v)", err)
	}

	req := fx.featureReq(wtTestNewFeatureFolder, "feature/live")
	_, err = ensureWorktree(ctx, req)
	assertBranchHeldRefusal(t, err, admin)
	if !strings.Contains(err.Error(), live.Path) || !strings.Contains(err.Error(), "is checked out") {
		t.Fatalf("the refusal should name the holder: %v", err)
	}
	if _, serr := os.Stat(filepath.Join(live.Path, "uncommitted.txt")); serr != nil {
		t.Fatalf("the holder's files were touched: %v", serr)
	}
	if state, serr := wtReadState(ctx, live.Path); serr != nil || state.Branch != "feature/live" {
		t.Fatalf("the holder is no longer on its branch: %+v (%v)", state, serr)
	}
	assertNothingCreatedAt(t, fx, req.Path, "")
}

// A removal holding the vanished holder's feature folder may still read its
// record (worktree_trash.go): the creation is refused under the hold's own
// sentence, and the record is left.
func TestEnsureRefusesWhileARemovalHoldsTheVanishedHoldersFeatureFolder(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	oldPath, admin := fx.vanishedHolder(t, "feature/fenced")
	release, hit, ok := fenceFeatureFolder(filepath.Dir(oldPath))
	if !ok {
		t.Fatalf("premise: the fence was refused (%s)", hit)
	}
	t.Cleanup(release)

	req := fx.featureReq(wtTestNewFeatureFolder, "feature/fenced")
	_, err := ensureWorktree(ctx, req)
	if err == nil || !strings.Contains(err.Error(), "while a removal is working in its feature folder") {
		t.Fatalf("err = %v, want the creation hold's refusal", err)
	}
	if _, serr := os.Stat(admin); serr != nil {
		t.Fatalf("the record was cleared under a removal's fence: %v", serr)
	}
	release()
	if _, err := ensureWorktree(ctx, req); err != nil {
		t.Fatalf("ensure once the removal let go = %v, want it created", err)
	}
}

// fakeSubmoduleRepo puts a submodule repository under admin's `modules/`, where
// git keeps an initialized submodule's objects; a commit made in it and never
// pushed exists only there once the worktree's folder is gone.
func fakeSubmoduleRepo(t *testing.T, admin string) string {
	t.Helper()
	head := filepath.Join(admin, "modules", "lib", "HEAD")
	wtWrite(t, head, "ref: refs/heads/main\n")
	return head
}

// A vanished holder whose record keeps submodule repositories is refused with
// nothing removed: clearing the record would delete those repositories and
// any commit made only in them.
func TestEnsureRefusesAVanishedHolderWhoseRecordKeepsSubmoduleRepositories(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	_, admin := fx.vanishedHolder(t, "feature/submodules")
	head := fakeSubmoduleRepo(t, admin)

	req := fx.featureReq(wtTestNewFeatureFolder, "feature/submodules")
	_, err := ensureWorktree(ctx, req)
	assertBranchHeldRefusal(t, err, admin)
	if !strings.Contains(err.Error(), "submodule repositories") {
		t.Fatalf("the refusal should name the submodule repositories: %v", err)
	}
	if _, serr := os.Stat(head); serr != nil {
		t.Fatalf("the submodule repository was removed: %v", serr)
	}
	assertNothingCreatedAt(t, fx, req.Path, "")
}

// The same holds for the ensure's own path: a stale record of the worktree
// being recreated is not cleared while it keeps submodule repositories.
func TestEnsureRecreationKeepsARecordWithSubmoduleRepositories(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	req := fx.ensureReq("feature/own-submodules")
	created, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	admin, err := findAdminDirForPath(fx.MainRepo, created.Path)
	if err != nil || admin == "" {
		t.Fatalf("premise: no admin record (%v)", err)
	}
	head := fakeSubmoduleRepo(t, admin)
	if err := os.RemoveAll(created.Path); err != nil {
		t.Fatal(err)
	}

	_, err = ensureWorktree(ctx, req)
	assertStaleRecordKeepsWorkRefusal(t, err, admin)
	if !strings.Contains(err.Error(), "submodule repositories") {
		t.Fatalf("recreating = %v, want a refusal naming the submodule repositories", err)
	}
	if _, serr := os.Stat(head); serr != nil {
		t.Fatalf("the submodule repository was removed: %v", serr)
	}
}

// A vanished holder stopped in a conflicted `git merge --autostash` keeps the
// stashed edits only through MERGE_AUTOSTASH in its admin record: the record is
// refused with nothing removed, so that reference survives.
func TestEnsureRefusesAVanishedHolderStoppedInAMergeWithAnAutostash(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.featureReq(wtTestOldFeatureFolder, "feature/autostash"))
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	wt := created.Path
	wtMustGit(t, wt, "switch", "-q", "-c", "side")
	wtWrite(t, filepath.Join(wt, "conflict.txt"), "side\n")
	wtMustGit(t, wt, "add", "conflict.txt")
	wtMustGit(t, wt, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "side")
	wtMustGit(t, wt, "switch", "-q", "feature/autostash")
	wtWrite(t, filepath.Join(wt, "conflict.txt"), "ours\n")
	wtMustGit(t, wt, "add", "conflict.txt")
	wtMustGit(t, wt, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "ours")
	wtWrite(t, filepath.Join(wt, "dirty.txt"), "uncommitted\n")
	wtMustGit(t, wt, "add", "dirty.txt")
	if _, merr := wtGit(ctx, wt, "-c", "user.name=t", "-c", "user.email=t@t", "merge", "--autostash", "side"); merr == nil {
		t.Fatal("premise: the merge should stop on its conflict")
	}
	admin, err := findAdminDirForPath(fx.MainRepo, wt)
	if err != nil || admin == "" {
		t.Fatalf("premise: no admin record (%v)", err)
	}
	autostash := filepath.Join(admin, "MERGE_AUTOSTASH")
	if _, serr := os.Stat(autostash); serr != nil {
		t.Fatalf("premise: no MERGE_AUTOSTASH: %v", serr)
	}
	if err := os.RemoveAll(filepath.Dir(wt)); err != nil {
		t.Fatal(err)
	}

	req := fx.featureReq(wtTestNewFeatureFolder, "feature/autostash")
	_, err = ensureWorktree(ctx, req)
	assertBranchHeldRefusal(t, err, admin)
	if !strings.Contains(err.Error(), "stopped git operation") {
		t.Fatalf("the refusal should name the stopped operation: %v", err)
	}
	if _, serr := os.Stat(autostash); serr != nil {
		t.Fatalf("the autostash reference was removed: %v", serr)
	}
	assertNothingCreatedAt(t, fx, req.Path, "")
}

// The same holds for the ensure's own path: a stale record of the worktree
// being recreated is not cleared while it keeps a stopped operation's state.
func TestEnsureRecreationKeepsARecordWithAStoppedOperation(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	req := fx.ensureReq("feature/own-operation")
	created, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	admin, err := findAdminDirForPath(fx.MainRepo, created.Path)
	if err != nil || admin == "" {
		t.Fatalf("premise: no admin record (%v)", err)
	}
	marker := filepath.Join(admin, "rebase-merge", "autostash")
	wtWrite(t, marker, created.Head+"\n")
	if err := os.RemoveAll(created.Path); err != nil {
		t.Fatal(err)
	}

	_, err = ensureWorktree(ctx, req)
	assertStaleRecordKeepsWorkRefusal(t, err, admin)
	if !strings.Contains(err.Error(), "stopped git operation") {
		t.Fatalf("recreating = %v, want a refusal naming the stopped operation", err)
	}
	if _, serr := os.Stat(marker); serr != nil {
		t.Fatalf("the operation state was removed: %v", serr)
	}
}

// stageNewFile stages a new file in the worktree at wt and returns the blob id
// git wrote for it, reachable only through that worktree's index.
func stageNewFile(t *testing.T, wt string) string {
	t.Helper()
	wtWrite(t, filepath.Join(wt, "staged.txt"), "staged only\n")
	wtMustGit(t, wt, "add", "staged.txt")
	blob, err := wtGit(context.Background(), wt, "rev-parse", ":staged.txt")
	if err != nil {
		t.Fatalf("premise: no staged blob: %v", err)
	}
	return blob
}

// A vanished holder whose index keeps a staged change is refused with nothing
// removed: the index in its admin record is the only place the staged file's
// name and blob are reachable from.
func TestEnsureRefusesAVanishedHolderWithStagedChanges(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.featureReq(wtTestOldFeatureFolder, "feature/staged"))
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	blob := stageNewFile(t, created.Path)
	admin, err := findAdminDirForPath(fx.MainRepo, created.Path)
	if err != nil || admin == "" {
		t.Fatalf("premise: no admin record (%v)", err)
	}
	if err := os.RemoveAll(filepath.Dir(created.Path)); err != nil {
		t.Fatal(err)
	}

	req := fx.featureReq(wtTestNewFeatureFolder, "feature/staged")
	_, err = ensureWorktree(ctx, req)
	assertBranchHeldRefusal(t, err, admin)
	if !strings.Contains(err.Error(), "staged changes") {
		t.Fatalf("the refusal should name the staged changes: %v", err)
	}
	if out, gerr := wtGit(ctx, admin, "--git-dir="+admin, "ls-files", "-s", "--", "staged.txt"); gerr != nil || !strings.Contains(out, blob) {
		t.Fatalf("the staged entry is gone from the index: %q (%v)", out, gerr)
	}
	assertNothingCreatedAt(t, fx, req.Path, "")
}

// The same holds for the ensure's own path: a stale record of the worktree
// being recreated is not cleared while its index keeps staged changes.
func TestEnsureRecreationKeepsARecordWithStagedChanges(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	req := fx.ensureReq("feature/own-staged")
	created, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	stageNewFile(t, created.Path)
	admin, err := findAdminDirForPath(fx.MainRepo, created.Path)
	if err != nil || admin == "" {
		t.Fatalf("premise: no admin record (%v)", err)
	}
	if err := os.RemoveAll(created.Path); err != nil {
		t.Fatal(err)
	}

	_, err = ensureWorktree(ctx, req)
	assertStaleRecordKeepsWorkRefusal(t, err, admin)
	if !strings.Contains(err.Error(), "staged changes") {
		t.Fatalf("recreating = %v, want a refusal naming the staged changes", err)
	}
	if _, serr := os.Stat(filepath.Join(admin, "index")); serr != nil {
		t.Fatalf("the index was removed: %v", serr)
	}
}

// A stale record whose HEAD is detached at a commit no branch, remote or tag
// holds is not cleared: that commit is reachable only through the record.
func TestEnsureRecreationKeepsARecordDetachedAtAnUnsavedCommit(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	req := fx.ensureReq("feature/own-detached")
	created, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	wtConfigRepo(t, created.Path)
	wtMustGit(t, created.Path, "checkout", "--detach")
	wtWrite(t, filepath.Join(created.Path, "detached.txt"), "only on a detached HEAD\n")
	wtMustGit(t, created.Path, "add", "-A")
	wtMustGit(t, created.Path, "commit", "-m", "detached work")
	admin, err := findAdminDirForPath(fx.MainRepo, created.Path)
	if err != nil || admin == "" {
		t.Fatalf("premise: no admin record (%v)", err)
	}
	if err := os.RemoveAll(created.Path); err != nil {
		t.Fatal(err)
	}

	_, err = ensureWorktree(ctx, req)
	assertStaleRecordKeepsWorkRefusal(t, err, admin)
	if !strings.Contains(err.Error(), "detached") {
		t.Fatalf("recreating = %v, want a refusal naming the detached commit", err)
	}
}

// A stale record that keeps refs of its own (refs/worktree/*) is not cleared:
// the commit such a ref names may be reachable from nothing else.
func TestEnsureRecreationKeepsARecordWithItsOwnRefs(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	req := fx.ensureReq("feature/own-refs")
	created, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	wtMustGit(t, created.Path, "update-ref", "refs/worktree/keep", "HEAD")
	admin, err := findAdminDirForPath(fx.MainRepo, created.Path)
	if err != nil || admin == "" {
		t.Fatalf("premise: no admin record (%v)", err)
	}
	if _, serr := os.Stat(filepath.Join(admin, "refs", "worktree", "keep")); serr != nil {
		t.Skipf("this git keeps refs/worktree/keep somewhere else (%v)", serr)
	}
	if err := os.RemoveAll(created.Path); err != nil {
		t.Fatal(err)
	}

	_, err = ensureWorktree(ctx, req)
	assertStaleRecordKeepsWorkRefusal(t, err, admin)
	if !strings.Contains(err.Error(), "refs of its own") {
		t.Fatalf("recreating = %v, want a refusal naming the record's refs", err)
	}
}

// In a reftable repository a worktree's own refs live in tables under
// `<adminDir>/reftable/`, not as files under `refs/`, and git makes the tables
// with every worktree. A record is refused for the ref in them, and for nothing
// once that ref is gone.
func TestAdminRecordKeepsWorkRefusesAReftableRecord(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if _, err := wtGit(ctx, base, "init", "--ref-format=reftable", repo); err != nil {
		t.Skipf("this git cannot create a reftable repository (%v)", err)
	}
	wtConfigRepo(t, repo)
	wtWrite(t, filepath.Join(repo, "a.txt"), "a\n")
	wtMustGit(t, repo, "add", "-A")
	wtMustGit(t, repo, "commit", "-m", "init")
	wt := filepath.Join(base, "wt")
	wtMustGit(t, repo, "worktree", "add", "-b", "feature/rt", wt)
	wtWrite(t, filepath.Join(wt, "b.txt"), "b\n")
	wtMustGit(t, wt, "add", "-A")
	wtMustGit(t, wt, "commit", "-m", "kept only by a worktree ref")
	wtMustGit(t, wt, "update-ref", "refs/worktree/keep", "HEAD")
	wtMustGit(t, wt, "reset", "--hard", "HEAD~1")
	admin, err := findAdminDirForPath(repo, wt)
	if err != nil || admin == "" {
		t.Fatalf("premise: no admin record (%v)", err)
	}
	if _, serr := os.Stat(filepath.Join(admin, "reftable")); serr != nil {
		t.Skipf("this git keeps the worktree's refs somewhere else (%v)", serr)
	}
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}

	why, err := adminRecordKeepsWorkError(inRepository(t, ctx, repo), admin)
	if err != nil || why == nil || !strings.Contains(why.Error(), "refs/worktree/keep") {
		t.Fatalf("adminRecordKeepsWorkError = %v, %v, want a refusal naming refs/worktree/keep", why, err)
	}
	wtMustGit(t, repo, "--git-dir="+admin, "update-ref", "-d", "refs/worktree/keep")
	if why, err := adminRecordKeepsWorkError(inRepository(t, ctx, repo), admin); why != nil || err != nil {
		t.Fatalf("adminRecordKeepsWorkError = %v, %v, want nothing without that ref", why, err)
	}
}

func TestHasRefTables(t *testing.T) {
	admin := t.TempDir()
	if hasRefTables(admin) {
		t.Fatal("a record without reftable/ has tables")
	}
	if err := os.Mkdir(filepath.Join(admin, "reftable"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !hasRefTables(admin) {
		t.Fatal("a record with reftable/ has no tables")
	}
}

// Commits left only in the record's HEAD reflog (here one amended away) do not
// block a recreation: a working worktree's reflog routinely holds them, and git's
// own prune drops them too. The branch's tip is attached unchanged.
func TestEnsureRecreationClearsARecordWhoseOnlyExtraCommitsAreInItsReflog(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	req := fx.ensureReq("feature/own-amended")
	created, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	wtConfigRepo(t, created.Path)
	wtWrite(t, filepath.Join(created.Path, "work.txt"), "first\n")
	wtMustGit(t, created.Path, "add", "-A")
	wtMustGit(t, created.Path, "commit", "-m", "first try")
	wtWrite(t, filepath.Join(created.Path, "work.txt"), "second\n")
	wtMustGit(t, created.Path, "add", "-A")
	wtMustGit(t, created.Path, "commit", "--amend", "-m", "second try")
	tip := wtMustGit(t, created.Path, "rev-parse", "HEAD")
	if err := os.RemoveAll(created.Path); err != nil {
		t.Fatal(err)
	}

	again, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("recreating = %v, want it created", err)
	}
	if again.Head != tip {
		t.Fatalf("head = %s, want the amended tip %s", again.Head, tip)
	}
}

// assertStaleRecordKeepsWorkRefusal checks a recreation's refusal names the
// rule and the admin record it left, and that the record is still there.
func assertStaleRecordKeepsWorkRefusal(t *testing.T, err error, admin string) {
	t.Helper()
	if rule := worktreePolicyRuleOf(err); rule != ruleStaleRecordKeepsWork {
		t.Fatalf("rule = %q, want %q (err: %v)", rule, ruleStaleRecordKeepsWork, err)
	}
	if !strings.Contains(err.Error(), admin) || !strings.Contains(err.Error(), "git worktree prune") {
		t.Fatalf("the refusal should name the record %s and the remedy: %v", admin, err)
	}
	if _, serr := os.Stat(admin); serr != nil {
		t.Fatalf("the admin record %s was touched by a refusal: %v", admin, serr)
	}
}

// Two DIFFERENT features hold the same branch, and the holder's folder is
// gone: nothing is cleared. Its record still names the branch, the branch ref
// is where it was, and the refusal says the branch is another feature's and
// leaves git worktree prune to a person.
func TestEnsureRefusesAVanishedHolderOfAnotherFeature(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	const branch = "feature/shared-title"
	oldPath, admin := fx.vanishedHolder(t, branch)
	tip := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/"+branch)

	req := fx.featureReq(wtTestAnotherFeatureFolder, branch)
	_, err := ensureWorktree(ctx, req)
	assertBranchHeldRefusal(t, err, admin)
	for _, want := range []string{"another feature's worktree", oldPath, "git worktree prune", "a person may decide"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the refusal should say %q: %v", want, err)
		}
	}
	if found, ferr := findAdminDirForPath(fx.MainRepo, oldPath); ferr != nil || found != admin {
		t.Fatalf("the holder's record = %q (%v), want it left at %s", found, ferr, admin)
	}
	entries, lerr := wtListWorktrees(ctx, fx.MainRepo)
	if lerr != nil {
		t.Fatal(lerr)
	}
	if e, ok := wtFindWorktree(entries, oldPath); !ok || e.Branch != branch {
		t.Fatalf("git no longer records %s on %s: %+v", oldPath, branch, entries)
	}
	if now := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/"+branch); now != tip {
		t.Fatalf("the branch moved from %s to %s", tip, now)
	}
	assertNothingCreatedAt(t, fx, req.Path, "")
}

// The same feature whose repository folder moved (another repository folder
// name in the same feature folder): the vanished record is that feature's own,
// so it is cleared and the branch attached at the new path.
func TestEnsureClearsAVanishedHolderOfTheSameFeatureWhoseRepositoryFolderMoved(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	const branch = "feature/repo-moved"
	oldReq := fx.featureReq(wtTestOldFeatureFolder, branch)
	oldReq.Path = filepath.Join("aixwt", wtTestOldFeatureFolder, "olddemo"+wtTestRepoDiscriminator)
	created, err := ensureWorktree(ctx, oldReq)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if err := os.RemoveAll(created.Path); err != nil {
		t.Fatal(err)
	}

	res, err := ensureWorktree(ctx, fx.featureReq(wtTestOldFeatureFolder, branch))
	if err != nil || !res.Created || res.Branch != branch {
		t.Fatalf("ensure at the moved repository folder = %+v, %v; want it created on %s", res, err, branch)
	}
	if admin, ferr := findAdminDirForPath(fx.MainRepo, created.Path); ferr != nil || admin != "" {
		t.Fatalf("the old record is still there: %q (%v)", admin, ferr)
	}
}

// A write an earlier removal of the vanished holder's path kept in the trash
// is still reported when that holder's record is cleared: the record was the
// last thing that pointed at it.
func TestEnsureClearingAVanishedHolderNotesItsHeldTrashEntry(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	const branch = "feature/held-trash"
	oldPath, _ := fx.vanishedHolder(t, branch)
	holderWt, err := resolveWorktreePath(fx.Root, oldPath)
	if err != nil {
		t.Fatal(err)
	}
	name, err := trashEntryName(holderWt, 1<<40)
	if err != nil {
		t.Fatal(err)
	}
	held := name + trashHeldSuffix
	if err := os.MkdirAll(filepath.Join(trashDirOf(fx.Root), held), 0o755); err != nil {
		t.Fatal(err)
	}

	res, err := ensureWorktree(ctx, fx.featureReq(wtTestNewFeatureFolder, branch))
	if err != nil || !res.Created {
		t.Fatalf("ensure = %+v, %v; want it created", res, err)
	}
	if !slices.ContainsFunc(res.Notes, func(n string) bool {
		return strings.Contains(n, oldPath) && strings.Contains(n, held)
	}) {
		t.Fatalf("notes = %v, want one naming %s kept for %s", res.Notes, held, oldPath)
	}
}

// ─── the checkout's origin (worktree_origin_check.go) ───────────────────────

// fetchingReq is ensureReq as terminal-service sends it: no `fetch`, which the
// device reads as true.
func (fx wtFixture) fetchingReq(branch string) worktreeEnsureRequest {
	req := fx.ensureReq(branch)
	req.Fetch = nil
	return req
}

func readGitConfig(t *testing.T, repo string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repo, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// readRemoteConfig is the repository's remote.* settings. A creation may write
// other keys (core.longpaths on Windows, createWorktree), so a test that
// creates a worktree compares only what the origin checks could have touched.
func readRemoteConfig(t *testing.T, repo string) string {
	t.Helper()
	return wtMustGit(t, repo, "config", "--local", "--get-regexp", `^remote\.`)
}

func assertEnsureRule(t *testing.T, err error, want string) {
	t.Helper()
	if got := worktreePolicyRuleOf(err); got != want {
		t.Fatalf("rule = %q, want %q (err: %v)", got, want, err)
	}
}

// takeOriginOffline points origin at a path that is not there, and drops the
// tracking refs the clone brought, unless keepRefs.
func (fx wtFixture) takeOriginOffline(t *testing.T, keepRefs bool) {
	t.Helper()
	wtMustGit(t, fx.MainRepo, "remote", "set-url", "origin", filepath.Join(fx.Base, "gone.git"))
	if !keepRefs {
		fx.dropTrackingRefs(t)
	}
}

func (fx wtFixture) dropTrackingRefs(t *testing.T) {
	t.Helper()
	wtMustGit(t, fx.MainRepo, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	wtMustGit(t, fx.MainRepo, "update-ref", "-d", "refs/remotes/origin/"+fx.Default)
}

func TestEnsureRefusesACheckoutWithNoRemote(t *testing.T) {
	fx := newWorktreeFixture(t)
	wtMustGit(t, fx.MainRepo, "remote", "remove", "origin")
	before := readGitConfig(t, fx.MainRepo)

	_, err := ensureWorktree(context.Background(), fx.fetchingReq("feature/x"))
	assertEnsureRule(t, err, ruleRemoteMissing)
	assertNothingCreatedAt(t, fx, fx.wtPath("demo"), "feature/x")
	if after := readGitConfig(t, fx.MainRepo); after != before {
		t.Fatalf("the repository's configuration changed:\n%s\nwas:\n%s", after, before)
	}
}

// Work on that branch could never be pushed, so a branch that exists only here
// is no reason to go ahead; and it is left exactly as it was.
func TestEnsureRefusesNoRemoteEvenWithALocalFeatureBranch(t *testing.T) {
	fx := newWorktreeFixture(t)
	wtMustGit(t, fx.MainRepo, "branch", "feature/local")
	tip := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/feature/local")
	wtMustGit(t, fx.MainRepo, "remote", "remove", "origin")

	_, err := ensureWorktree(context.Background(), fx.fetchingReq("feature/local"))
	assertEnsureRule(t, err, ruleRemoteMissing)
	assertNothingCreatedAt(t, fx, fx.wtPath("demo"), "")
	if got := wtMustGit(t, fx.MainRepo, "rev-parse", "refs/heads/feature/local"); got != tip {
		t.Fatalf("the local branch moved from %s to %s", tip, got)
	}
}

func TestEnsureOfflineWithoutTheBaseRefIsFetchFailed(t *testing.T) {
	fx := newWorktreeFixture(t)
	fx.takeOriginOffline(t, false)

	_, err := ensureWorktree(context.Background(), fx.fetchingReq("feature/x"))
	assertEnsureRule(t, err, ruleFetchFailed)
	if !strings.Contains(err.Error(), "gone.git") {
		t.Fatalf("the refusal should carry git's own error, got: %v", err)
	}
	if strings.Contains(err.Error(), "invalid reference") {
		t.Fatalf("git's raw error reached the run: %v", err)
	}
	assertNothingCreatedAt(t, fx, fx.wtPath("demo"), "feature/x")
}

func TestEnsureOfflineWithTheBaseRefCreatesWithANote(t *testing.T) {
	fx := newWorktreeFixture(t)
	fx.takeOriginOffline(t, true)

	res, err := ensureWorktree(context.Background(), fx.fetchingReq("feature/x"))
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if !res.Created || res.Fetched {
		t.Fatalf("res = %+v, want created and not fetched", res)
	}
	if !slices.ContainsFunc(res.Notes, func(n string) bool { return strings.HasPrefix(n, "fetch failed: ") }) {
		t.Fatalf("notes = %v, want the failed fetch", res.Notes)
	}
}

func TestEnsureRefusesABaseBranchTheRemoteDoesNotHave(t *testing.T) {
	fx := newWorktreeFixture(t)
	req := fx.fetchingReq("feature/x")
	req.DefaultBranch = "dev"

	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleBaseBranchMissing)
	assertNothingCreatedAt(t, fx, fx.wtPath("demo"), "feature/x")
}

// A single-branch clone's refspec names only its own branch, so the general
// fetch succeeds without the base; the remote has it, so the ensure goes ahead.
func TestEnsureFetchesTheBaseBranchASingleBranchCloneLacks(t *testing.T) {
	fx := newWorktreeFixture(t)
	seed := filepath.Join(fx.Base, "seed")
	wtMustGit(t, seed, "push", "origin", "main:refs/heads/dev")
	wtMustGit(t, fx.MainRepo, "config", "remote.origin.fetch", "+refs/heads/main:refs/remotes/origin/main")
	before := readRemoteConfig(t, fx.MainRepo)

	req := fx.fetchingReq("")
	req.DefaultBranch, req.Detach = "dev", true
	res, err := ensureWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if !res.Created || !res.Fetched {
		t.Fatalf("res = %+v, want created and fetched", res)
	}
	if after := readRemoteConfig(t, fx.MainRepo); after != before {
		t.Fatalf("the clone's remote configuration changed:\n%s\nwas:\n%s", after, before)
	}
}

// Every refusal comes before the stale admin record of a worktree whose folder
// is gone is cleared, so git's bookkeeping survives it. The branch is deleted
// from git's refs, so the recreation needs its base again.
func TestEnsureOriginRefusalsKeepAStaleRecord(t *testing.T) {
	for rule, breakOrigin := range map[string]func(*testing.T, wtFixture, *worktreeEnsureRequest){
		ruleRemoteMissing: func(t *testing.T, fx wtFixture, _ *worktreeEnsureRequest) {
			wtMustGit(t, fx.MainRepo, "remote", "remove", "origin")
		},
		ruleFetchFailed: func(t *testing.T, fx wtFixture, _ *worktreeEnsureRequest) {
			fx.takeOriginOffline(t, false)
		},
		ruleBaseBranchMissing: func(_ *testing.T, _ wtFixture, req *worktreeEnsureRequest) {
			req.DefaultBranch = "dev"
		},
	} {
		t.Run(rule, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			ctx := context.Background()
			req := fx.fetchingReq("feature/gone")
			created, err := ensureWorktree(ctx, req)
			if err != nil {
				t.Fatalf("ensure: %v", err)
			}
			admin, err := findAdminDirForPath(fx.MainRepo, created.Path)
			if err != nil || admin == "" {
				t.Fatalf("precondition: no admin record for %s (%v)", created.Path, err)
			}
			if err := os.RemoveAll(created.Path); err != nil {
				t.Fatal(err)
			}
			wtMustGit(t, fx.MainRepo, "update-ref", "-d", "refs/heads/feature/gone")
			breakOrigin(t, fx, &req)

			_, err = ensureWorktree(ctx, req)
			assertEnsureRule(t, err, rule)
			if after, err := findAdminDirForPath(fx.MainRepo, created.Path); err != nil || after != admin {
				t.Fatalf("the stale admin record was touched: %q before, %q after (%v)", admin, after, err)
			}
		})
	}
}

// A worktree that stands may hold uncommitted work, so it is reused whatever
// became of the remote.
func TestEnsureReusesAnExistingWorktreeWithoutARemote(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	if _, err := ensureWorktree(ctx, fx.fetchingReq("feature/x")); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	wtMustGit(t, fx.MainRepo, "remote", "remove", "origin")

	res, err := ensureWorktree(ctx, fx.fetchingReq("feature/x"))
	if err != nil {
		t.Fatalf("reuse: %v", err)
	}
	if res.Created || res.Fetched || !res.Registered {
		t.Fatalf("res = %+v, want the existing worktree, unfetched", res)
	}
}
