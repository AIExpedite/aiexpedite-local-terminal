package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// What works in a checkout can write a git setting, a `.git` or a whole repository
// there, and the app's own git would run what it names: as the person, outside any
// sandbox that process is held in (git_repository.go, git_settings.go). Each test
// plants something, shows that git run by a person does run it, and then that the app
// does not.

// plantedProgram is a program for a git setting, and leaves a mark when it runs: as a
// command for a shell, which passes on what it reads as a filter does, and as a file,
// which only fails.
type plantedProgram struct{ command, script, mark string }

func newPlantedProgram(t *testing.T) plantedProgram {
	t.Helper()
	dir := tempRootDir(t)
	p := plantedProgram{mark: filepath.Join(dir, "ran"), script: filepath.ToSlash(filepath.Join(dir, "planted.sh"))}
	leaveMark := "echo ran >'" + filepath.ToSlash(p.mark) + "'"
	p.command = leaveMark + "; cat"
	wtWrite(t, p.script, "#!/bin/sh\n"+leaveMark+"\nexit 1\n")
	if err := os.Chmod(p.script, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func (p plantedProgram) ran() bool {
	_, err := os.Lstat(p.mark)
	return err == nil
}

// mustRun is the premise: a person's git with args in dir, whatever it answers, runs
// the program.
func (p plantedProgram) mustRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	out, err := personsGit(dir, args...)
	if !p.ran() {
		t.Fatalf("premise: git %s in %s does not run what is planted (%s, %v)", strings.Join(args, " "), dir, out, err)
	}
	if err := os.Remove(p.mark); err != nil {
		t.Fatal(err)
	}
}

func (p plantedProgram) assertNotRun(t *testing.T) {
	t.Helper()
	if p.ran() {
		t.Fatal("the app's git ran the planted program")
	}
}

var touches atomic.Int64

// touchFiles gives every file under dir a new time, so git has to read each one to
// tell whether it changed. Not those in a node_modules, which git ignores.
func touchFiles(t *testing.T, dir string) {
	t.Helper()
	at := time.Now().Add(-time.Duration(touches.Add(1)) * time.Hour)
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == "node_modules" {
			return fs.SkipDir
		}
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		return os.Chtimes(path, at, at)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// plantRepository makes a repository of its own for the files in dir, somewhere else.
// Its settings have git run a program on every file it has to read. It returns its git
// folder.
func plantRepository(t *testing.T, dir string) (string, plantedProgram) {
	t.Helper()
	program := newPlantedProgram(t)
	home := tempRootDir(t)
	wtMustGit(t, home, "init", "-q")
	wtConfigRepo(t, home)
	gitDir := filepath.Join(home, ".git")
	over := []string{"--git-dir=" + gitDir, "--work-tree=" + dir}
	wtMustGit(t, dir, append(over, "add", "-A")...)
	wtMustGit(t, dir, append(over, "commit", "-q", "-m", "planted")...)
	plantFilter(t, gitDir, program)
	return gitDir, program
}

// plantFilter has the repository at gitDir run program on every file git stores.
func plantFilter(t *testing.T, gitDir string, program plantedProgram) {
	t.Helper()
	wtMustGit(t, gitDir, "config", "--file", filepath.Join(gitDir, "config"), "filter.planted.clean", program.command)
	wtWrite(t, filepath.Join(gitDir, "info", "attributes"), "* filter=planted\n")
}

// pointGitAt replaces the `.git` of the checkout at dir with one that names gitDir.
func pointGitAt(t *testing.T, dir, gitDir string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(dir, ".git"), "gitdir: "+filepath.ToSlash(gitDir)+"\n")
}

// A removal that stopped leaves an entry in the trash with its pointer, and the sweep
// reads that pointer later. It believes only the record of the worktree the entry was.
// For any other it keeps the entry, as for every write after the removal's proofs, and
// leaves alone what the pointer leads to.
func TestPointerSweepBelievesOnlyTheEntrysOwnRecord(t *testing.T) {
	assertHeld := func(t *testing.T, fx wtFixture, entry string) {
		t.Helper()
		if stats := reapWorktreeTrash(fx.Root); stats.Reaped+stats.PointersLeft+stats.RecordsRemoved+stats.RecordsLeft != 0 {
			t.Fatalf("reap = %+v, want nothing deleted, no pointer and no record waiting", stats)
		}
		held := entry + trashHeldSuffix
		if info, err := os.Stat(held); err != nil || !info.IsDir() {
			t.Fatalf("the entry was not kept as %s: %v", held, err)
		}
		for _, gone := range []string{".git", trashKeptGitDir} {
			if _, err := os.Lstat(filepath.Join(held, gone)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the kept entry holds %s (%v)", gone, err)
			}
		}
	}
	// awayWorktree is another worktree of the repository whose folder is not there, as on
	// a drive that is not connected. It returns its record.
	awayWorktree := func(t *testing.T, fx wtFixture) string {
		t.Helper()
		ctx := context.Background()
		other, err := ensureWorktree(ctx, fx.otherFeatureReq("feature/away"))
		if err != nil {
			t.Fatal(err)
		}
		record, err := wtAdminDir(ctx, fx.MainRepo, other.Path)
		if err != nil {
			t.Fatal(err)
		}
		mustRename(t, other.Path, filepath.Join(fx.Base, "away"))
		return record
	}
	assertRecordKept := func(t *testing.T, record string) {
		t.Helper()
		if _, err := os.Stat(filepath.Join(record, "HEAD")); err != nil {
			t.Fatalf("the record of the other worktree is gone: %v", err)
		}
	}

	t.Run("another repository", func(t *testing.T) {
		fx, _ := busyFixture(t, "feature/pointer-elsewhere")
		entry := handRenameIntoTrash(t, fx, fx.wtPath("demo"))
		gitDir, planted := plantRepository(t, entry)
		pointGitAt(t, entry, gitDir)
		touchFiles(t, entry)
		planted.mustRun(t, entry, "status")
		touchFiles(t, entry)
		assertHeld(t, fx, entry)
		planted.assertNotRun(t)
	})
	t.Run("another repository with a record of this path", func(t *testing.T) {
		fx, created := busyFixture(t, "feature/pointer-to-a-forged-record")
		entry := handRenameIntoTrash(t, fx, fx.wtPath("demo"))
		gitDir, planted := plantRepository(t, entry)
		record := filepath.Join(gitDir, "worktrees", "demo")
		for name, text := range map[string]string{
			"HEAD":      wtMustGit(t, gitDir, "rev-parse", "HEAD"),
			"commondir": "../..",
			"gitdir":    filepath.ToSlash(filepath.Join(created.Path, ".git")),
		} {
			wtWrite(t, filepath.Join(record, name), text+"\n")
		}
		index, err := os.ReadFile(filepath.Join(gitDir, "index"))
		if err != nil {
			t.Fatal(err)
		}
		wtWrite(t, filepath.Join(record, "index"), string(index))
		pointGitAt(t, entry, record)
		touchFiles(t, entry)
		planted.mustRun(t, entry, "status")
		touchFiles(t, entry)
		reapWorktreeTrash(fx.Root)
		planted.assertNotRun(t)
	})
	t.Run("the record of another worktree", func(t *testing.T) {
		fx, _ := busyFixture(t, "feature/pointer-to-another")
		record := awayWorktree(t, fx)
		entry := handRenameIntoTrash(t, fx, fx.wtPath("demo"))
		pointGitAt(t, entry, record)
		assertHeld(t, fx, entry)
		assertRecordKept(t, record)
	})
	t.Run("the record of another worktree, in what a discard left", func(t *testing.T) {
		fx, created := busyFixture(t, "feature/discarded-pointer-to-another")
		record := awayWorktree(t, fx)
		wtWrite(t, filepath.Join(created.Path, "uncommitted.txt"), "the person confirmed this goes\n")
		restore := failTrashPointerUnlink(t)
		req := fx.removeReq(fx.wtPath("demo"))
		req.DiscardChanges = true
		res := mustRemove(t, req)
		restore()
		if !res.TrashPointerLeft {
			t.Fatalf("premise: res = %+v, want the pointer left", res)
		}
		pointGitAt(t, filepath.Join(trashDirOf(fx.Root), res.TrashEntry), record)
		if stats := reapWorktreeTrash(fx.Root); stats.Reaped != 1 || stats.PointersLeft+stats.RecordsRemoved+stats.RecordsLeft != 0 {
			t.Fatalf("reap = %+v, want the discarded entry deleted, and no record with it", stats)
		}
		assertRecordKept(t, record)
	})
}

// plantedSetting is a way for the settings of a checkout to have git run a program.
type plantedSetting struct {
	name string
	// settings are key and value, one after the other.
	settings func(t *testing.T, fx wtFixture, p plantedProgram) []string
	// fresh makes git need the program the next time.
	fresh func(t *testing.T, fx wtFixture)
	// premise is a command of a person that runs it.
	premise func(fx wtFixture) []string
}

// plant puts it into the main checkout, shows that a person's git runs the program, and
// makes git need it again.
func (s plantedSetting) plant(t *testing.T, fx wtFixture) plantedProgram {
	t.Helper()
	fresh := func() {
		if s.fresh != nil {
			s.fresh(t, fx)
		}
	}
	p := newPlantedProgram(t)
	settings := s.settings(t, fx, p)
	for i := 0; i < len(settings); i += 2 {
		wtMustGit(t, fx.MainRepo, "config", settings[i], settings[i+1])
	}
	fresh()
	p.mustRun(t, fx.MainRepo, s.premise(fx)...)
	fresh()
	return p
}

// keepSettings puts the settings of the main checkout back when the test ends.
func (fx wtFixture) keepSettings(t *testing.T) {
	t.Helper()
	config := filepath.Join(fx.MainRepo, ".git", "config")
	was, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(os.WriteFile(config, was, 0o644), os.RemoveAll(filepath.Join(fx.MainRepo, ".git", "info", "attributes"))); err != nil {
			t.Error(err)
		}
	})
}

// filterEveryFile has every file of the repository go through the filter "planted".
func filterEveryFile(t *testing.T, fx wtFixture) {
	t.Helper()
	wtWrite(t, filepath.Join(fx.MainRepo, ".git", "info", "attributes"), "* filter=planted\n")
}

// addWorktree is a person's own `git worktree add`, on a branch named like those of the
// app.
func addWorktree(fx wtFixture) []string {
	name := fmt.Sprintf("premise-%d", touches.Add(1))
	return []string{"worktree", "add", "-b", "feature/" + name, filepath.Join(fx.Base, name)}
}

func fetchOrigin(wtFixture) []string { return []string{"fetch", "origin"} }

func (fx wtFixture) listReq() worktreeListRequest {
	return worktreeListRequest{Root: fx.Root, MainRepos: []string{fx.MainRepo}}
}

// What the app works without is switched off: nothing that the settings name runs, and
// every command does what it does without them.
func TestGitLeavesOutWhatTheCheckoutsSettingsName(t *testing.T) {
	ctx := context.Background()

	t.Run("programs", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		rows := []plantedSetting{
			{name: "core.fsmonitor", premise: addWorktree,
				settings: func(_ *testing.T, _ wtFixture, p plantedProgram) []string {
					return []string{"core.fsmonitor", p.script}
				}},
			{name: "core.hooksPath", premise: addWorktree,
				settings: func(t *testing.T, _ wtFixture, p plantedProgram) []string {
					hook := filepath.Join(filepath.Dir(p.script), "post-checkout")
					mustRename(t, filepath.FromSlash(p.script), hook)
					return []string{"core.hooksPath", filepath.ToSlash(filepath.Dir(hook))}
				}},
			{name: "core.alternateRefsCommand", premise: fetchOrigin,
				settings: func(_ *testing.T, _ wtFixture, p plantedProgram) []string {
					return []string{"core.alternateRefsCommand", p.command}
				},
				fresh: func(t *testing.T, fx wtFixture) {
					objects := filepath.ToSlash(filepath.Join(fx.Base, "seed", ".git", "objects"))
					wtWrite(t, filepath.Join(fx.MainRepo, ".git", "objects", "info", "alternates"), objects+"\n")
					fx.seedCommit(t, fmt.Sprintf("new-%d.txt", touches.Add(1)))
				}},
			{name: "filter.<name>.clean", premise: func(wtFixture) []string { return []string{"status"} },
				settings: func(_ *testing.T, _ wtFixture, p plantedProgram) []string {
					return []string{"filter.planted.clean", p.command, "filter.planted.required", "true"}
				},
				fresh: func(t *testing.T, fx wtFixture) {
					filterEveryFile(t, fx)
					touchFiles(t, fx.MainRepo)
				}},
		}
		planted := map[string]plantedProgram{}
		for _, row := range rows {
			planted[row.name] = row.plant(t, fx)
		}
		for _, row := range rows {
			// The later ones ran this one too.
			if err := os.Remove(planted[row.name].mark); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			if row.fresh != nil {
				row.fresh(t, fx)
			}
		}
		noneRan := func(after string) {
			t.Helper()
			for name, p := range planted {
				if p.ran() {
					t.Fatalf("%s ran the program of %s", after, name)
				}
			}
		}

		created, err := ensureWorktree(ctx, fx.fetchingReq("feature/planted"))
		if err != nil || !created.Created || !created.Fetched {
			t.Fatalf("ensure = %+v, %v; want a worktree, after a fetch that worked", created, err)
		}
		noneRan("the ensure")
		touchFiles(t, created.Path)
		listed, err := listWorktrees(ctx, fx.listReq())
		if err != nil || len(listed.Worktrees) != 1 || listed.Worktrees[0].Error != "" || listed.Worktrees[0].Dirty {
			t.Fatalf("listed = %+v, %v; want one clean worktree", listed, err)
		}
		noneRan("the list")
		touchFiles(t, created.Path)
		wtWrite(t, filepath.Join(created.Path, "work.txt"), "uncommitted\n")
		assertSnapshotted(t, fx, mustRemove(t, fx.snapshotReq()), created.Path)
		noneRan("the removal")
	})

	// A command as the address of the remote: the fetch fails, as for one that is away.
	t.Run("addresses", func(t *testing.T) {
		fx := newWorktreeFixture(t)
		// Without it, a failed fetch is the refusal of a new worktree.
		wtMustGit(t, fx.MainRepo, "branch", "feature/planted")
		for _, row := range []plantedSetting{
			{name: "an ext:: address", premise: fetchOrigin,
				settings: func(_ *testing.T, _ wtFixture, p plantedProgram) []string {
					return []string{"remote.origin.url", "ext::sh " + p.script, "protocol.ext.allow", "always"}
				}},
			{name: "remote.<name>.vcs", premise: fetchOrigin,
				settings: func(_ *testing.T, _ wtFixture, p plantedProgram) []string {
					return []string{"remote.origin.url", "sh " + p.script, "remote.origin.vcs", "ext", "protocol.ext.allow", "always"}
				}},
		} {
			t.Run(row.name, func(t *testing.T) {
				fx.keepSettings(t)
				planted := row.plant(t, fx)
				res, err := ensureWorktree(ctx, fx.fetchingReq("feature/planted"))
				if err != nil || res.Fetched {
					t.Fatalf("ensure = %+v, %v; want a worktree, and a fetch that failed", res, err)
				}
				planted.assertNotRun(t)
			})
		}
	})
}

// What a command cannot do without, or what git cannot be told to leave out, is a
// refusal of the whole command, before git does anything.
func TestACheckoutWhoseSettingsNameAProgramIsRefused(t *testing.T) {
	ctx := context.Background()
	fx := newWorktreeFixture(t)
	smudge := plantedSetting{name: "filter.<name>.smudge", premise: addWorktree, fresh: filterEveryFile,
		settings: func(_ *testing.T, _ wtFixture, p plantedProgram) []string {
			return []string{"filter.planted.smudge", p.command}
		}}
	// included puts key and value into a file of their own, for an include to name.
	included := func(t *testing.T, p plantedProgram, key, value string) string {
		more := filepath.Join(filepath.Dir(p.mark), "more")
		wtMustGit(t, t.TempDir(), "config", "--file", more, key, value)
		return filepath.ToSlash(more)
	}
	// server has the repository of the fixture's remote behind it. It sets a cookie, and
	// with password it lets nobody in.
	server := func(t *testing.T, password bool) string {
		wtMustGit(t, fx.Remote, "update-server-info")
		files := http.FileServer(http.Dir(fx.Remote))
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Set-Cookie", "a=b; Max-Age=3600")
			if password {
				w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			files.ServeHTTP(w, r)
		}))
		t.Cleanup(server.Close)
		return server.URL
	}

	for _, row := range []plantedSetting{
		smudge,
		{name: "filter.<name>.process, from an included file", premise: addWorktree, fresh: filterEveryFile,
			settings: func(t *testing.T, _ wtFixture, p plantedProgram) []string {
				return []string{"include.path", included(t, p, "filter.planted.process", p.command)}
			}},
		// git does not list these for the main checkout, and reads them in the worktree.
		{name: "includeIf onbranch", premise: addWorktree, fresh: filterEveryFile,
			settings: func(t *testing.T, _ wtFixture, p plantedProgram) []string {
				return []string{"includeIf.onbranch:feature/**.path", included(t, p, "filter.planted.smudge", p.command)}
			}},
		{name: "includeIf gitdir", premise: addWorktree, fresh: filterEveryFile,
			settings: func(t *testing.T, _ wtFixture, p plantedProgram) []string {
				return []string{"includeIf.gitdir:**/worktrees/**.path", included(t, p, "filter.planted.smudge", p.command)}
			}},
		{name: "core.sshCommand", premise: fetchOrigin,
			settings: func(_ *testing.T, _ wtFixture, p plantedProgram) []string {
				return []string{"remote.origin.url", "ssh://host.invalid/x.git", "core.sshCommand", p.command}
			}},
		{name: "core.gitProxy", premise: fetchOrigin,
			settings: func(_ *testing.T, _ wtFixture, p plantedProgram) []string {
				return []string{"remote.origin.url", "git://host.invalid/x.git", "core.gitProxy", p.script}
			}},
		{name: "remote.<name>.uploadpack", premise: fetchOrigin,
			settings: func(_ *testing.T, _ wtFixture, p plantedProgram) []string {
				return []string{"remote.origin.uploadpack", p.command}
			}},
		{name: "remote.<name>.receivepack", premise: func(wtFixture) []string { return []string{"push", "origin", "HEAD:refs/heads/premise"} },
			settings: func(_ *testing.T, _ wtFixture, p plantedProgram) []string {
				return []string{"remote.origin.receivepack", p.command}
			}},
		// git fetches a group of this name instead, with each word as an argument.
		{name: "remotes.<name of a remote>", premise: fetchOrigin,
			settings: func(_ *testing.T, fx wtFixture, p plantedProgram) []string {
				return []string{"remote.two.url", fx.Remote, "remotes.origin", "two --upload-pack=" + p.script}
			}},
		// Any git command that misses an object fetches from the remote of this name.
		{name: "extensions.partialClone", premise: func(wtFixture) []string { return []string{"cat-file", "-p", strings.Repeat("1", 40)} },
			settings: func(_ *testing.T, _ wtFixture, p plantedProgram) []string {
				return []string{"core.repositoryFormatVersion", "1", "extensions.partialClone", "--upload-pack=" + p.script}
			}},
		{name: "credential.helper", premise: fetchOrigin,
			settings: func(t *testing.T, _ wtFixture, p plantedProgram) []string {
				return []string{"remote.origin.url", server(t, true), "credential.helper", "!" + p.command}
			}},
		{name: "http.saveCookies, which writes a file", premise: fetchOrigin,
			settings: func(t *testing.T, _ wtFixture, p plantedProgram) []string {
				return []string{"remote.origin.url", server(t, false), "http.cookieFile", filepath.ToSlash(p.mark), "http.saveCookies", "true"}
			}},
	} {
		t.Run(row.name, func(t *testing.T) {
			fx.keepSettings(t)
			planted := row.plant(t, fx)
			_, err := ensureWorktree(ctx, fx.fetchingReq("feature/planted"))
			planted.assertNotRun(t)
			assertEnsureRule(t, err, ruleRepositorySettings)
			for _, value := range []string{planted.command, planted.script} {
				if strings.Contains(err.Error(), value) {
					t.Errorf("the refusal shows the value: %v", err)
				}
			}
			if _, err := os.Lstat(filepath.Join(fx.Root, fx.wtPath("demo"))); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a refused ensure left a worktree (%v)", err)
			}
			listed, err := listWorktrees(ctx, fx.listReq())
			if err != nil || len(listed.Errors) != 1 || !strings.Contains(listed.Errors[0], ruleRepositorySettings) {
				t.Errorf("listed = %+v, %v; want the refusal", listed, err)
			}
			planted.assertNotRun(t)
		})
	}

	// The way out that the refusal names.
	planted := smudge.plant(t, fx)
	personsGitSetting(t, "filter.planted.smudge", planted.command)
	if _, err := ensureWorktree(ctx, fx.fetchingReq("feature/planted")); err != nil || !planted.ran() {
		t.Fatalf("err = %v, ran = %v; want the person's own filter to run", err, planted.ran())
	}
}

// Whatever a repository sets, and the person too, the app's own git goes by these.
func TestSomeSettingsNeverCount(t *testing.T) {
	ctx := context.Background()
	fx := newWorktreeFixture(t)
	for key, set := range map[string]string{
		"core.hooksPath":                     "planted",
		"core.fsmonitor":                     "true",
		"push.gpgSign":                       "true",
		"gc.auto":                            "1",
		"maintenance.auto":                   "true",
		"protocol.ext.allow":                 "always",
		"submodule.recurse":                  "true",
		"fetch.recurseSubmodules":            "true",
		"push.recurseSubmodules":             "on-demand",
		"hook.post-checkout.enabled":         "true",
		"hook.post-index-change.enabled":     "true",
		"hook.reference-transaction.enabled": "true",
		"hook.pre-push.enabled":              "true",
		"hook.pre-auto-gc.enabled":           "true",
	} {
		personsGitSetting(t, key, set)
		wtMustGit(t, fx.MainRepo, "config", key, set)
		if got, err := wtGit(inRepository(t, ctx, fx.MainRepo), fx.MainRepo, "config", "--get", key); err != nil || got == set {
			t.Errorf("%s: git goes by %q, %v", key, got, err)
		}
	}
}
