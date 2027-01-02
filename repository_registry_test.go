package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// askAboutRepositories answers every approval dialog of the test with answer, and
// returns the command lines that the dialogs showed.
func askAboutRepositories(t *testing.T, answer *ApprovalResult) *[]string {
	t.Helper()
	var mu sync.Mutex
	asked := &[]string{}
	was := commandApprovalDialogFn
	commandApprovalDialogFn = func(command string, args []string, _ string, _ int) ApprovalResult {
		mu.Lock()
		defer mu.Unlock()
		*asked = append(*asked, strings.Join(slices.Concat([]string{command}, args), " "))
		return *answer
	}
	t.Cleanup(func() { commandApprovalDialogFn = was })
	return asked
}

// newRepositoryRegistry is a registry in a folder of its own, used by every gate of the
// test.
func newRepositoryRegistry(t *testing.T) *repositoryRegistry {
	t.Helper()
	file := filepath.Join(t.TempDir(), repositoryRegistryFileName)
	was := globalRepositoryRegistry
	globalRepositoryRegistry = &repositoryRegistry{path: func() string { return file }}
	t.Cleanup(func() { globalRepositoryRegistry = was })
	return globalRepositoryRegistry
}

// The lists of a person who lets git run, and of one who does not.
func gitAllowed() repositoryGate    { return gateWithList("git *") }
func gitNotAllowed() repositoryGate { return gateWithList("claude *") }

func gateWithList(pattern string) repositoryGate {
	return repositoryGate{cfg: &Config{EnableAllowList: true},
		list: &AllowList{patterns: []string{pattern}, compiled: []*regexp.Regexp{patternToRegex(pattern)}}}
}

// A repository needs what the same git command needs as a command line: the allow list,
// or a person. What only looks or cleans up never asks.
func TestARepositoryNeedsTheAllowListOrAPerson(t *testing.T) {
	fx := newWorktreeFixture(t)
	repo, err := openGitRepository(context.Background(), fx.MainRepo)
	if err != nil {
		t.Fatal(err)
	}
	registry, answer := newRepositoryRegistry(t), ApprovalDeny
	asked := askAboutRepositories(t, &answer)
	const makes, looks = true, false
	admit := func(what string, gate repositoryGate, mayAsk, want bool, dialogs int) {
		t.Helper()
		before := len(*asked)
		err := gate.admit(registry, repo, mayAsk)
		if got := worktreePolicyRuleOf(err); (err == nil) != want || (!want && got != ruleRepositoryNotAllowed) {
			t.Errorf("%s: %v, want allowed = %v", what, err, want)
		}
		if got := (*asked)[before:]; len(got) != dialogs {
			t.Errorf("%s: %d dialogs, want %d", what, len(got), dialogs)
		} else if dialogs > 0 && (!strings.HasPrefix(got[0], "git -C ") || !strings.Contains(got[0], filepath.Base(fx.MainRepo))) {
			t.Errorf("%s: the dialog shows %q, want the repository", what, got[0])
		}
	}

	admit("nobody allowed it", gitNotAllowed(), looks, false, 0)
	admit("a person says no", gitNotAllowed(), makes, false, 1)
	admit("just said no", gitNotAllowed(), makes, false, 0)
	admit("no is no for a look too", gitNotAllowed(), looks, false, 0)
	for denied := range registry.denied {
		registry.denied[denied] = time.Now().Add(-repositoryDenialLasts)
	}
	answer = ApprovalOnce
	admit("asked again later, yes this once", gitNotAllowed(), makes, true, 1)
	admit("once is not always", gitNotAllowed(), looks, false, 0)

	everything := gitNotAllowed()
	everything.cfg.SetAllowAllCommands(true)
	for name, gate := range map[string]repositoryGate{
		"the allow list lets git run":  gitAllowed(),
		"every command is allowed":     everything,
		"the allow list is turned off": {cfg: &Config{}, list: gitNotAllowed().list},
	} {
		admit(name, gate, looks, true, 0)
	}
	admit("the allow list no longer lets git run", gitNotAllowed(), looks, false, 0)

	answer = ApprovalAlways
	admit("yes for good", gitNotAllowed(), makes, true, 1)
	admit("allowed for good", gitNotAllowed(), looks, true, 0)
	known, found, err := registry.find(allowedRepository{Checkout: mustRealDir(t, fx.MainRepo)})
	if err != nil || !found || known.By != allowedByPerson || known.GitDir != mustRealDir(t, repo.shared) {
		t.Errorf("remembered as %+v, %v, %v", known, found, err)
	}

	// The same checkout with its commits in another folder: what was allowed is not this.
	known.GitDir = mustRealDir(t, fx.Root)
	if err := registry.remember(known); err != nil {
		t.Fatal(err)
	}
	admit("leads to another repository", gitAllowed(), looks, false, 0)
	if err := gitAllowed().admit(registry, repo, looks); err == nil || !strings.Contains(err.Error(), known.GitDir) {
		t.Errorf("refused with %v, want the folder it led to", err)
	}
	answer = ApprovalDeny
	admit("a person looks at the change", gitAllowed(), makes, false, 1)
	registry.denied = nil
	answer = ApprovalAlways
	admit("and takes it", gitAllowed(), makes, true, 1)
	admit("so it is the one that is allowed now", gitNotAllowed(), looks, true, 0)
}

func mustRealDir(t *testing.T, path string) string {
	t.Helper()
	real, err := realDirPath(path)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

// Two runs that start together are one question.
func TestARepositoryIsAskedAboutOnce(t *testing.T) {
	fx := newWorktreeFixture(t)
	repo, err := openGitRepository(context.Background(), fx.MainRepo)
	if err != nil {
		t.Fatal(err)
	}
	for _, answer := range []ApprovalResult{ApprovalDeny, ApprovalAlways} {
		registry := newRepositoryRegistry(t)
		asked := askAboutRepositories(t, &answer)
		results := make(chan error, 4)
		for range cap(results) {
			go func() { results <- gitNotAllowed().admit(registry, repo, true) }()
		}
		for range cap(results) {
			if err := <-results; (err == nil) != (answer == ApprovalAlways) {
				t.Errorf("after the answer %v: %v", answer, err)
			}
		}
		if len(*asked) != 1 {
			t.Errorf("%d dialogs for the answer %v, want one", len(*asked), answer)
		}
	}
}

func TestADamagedListOfRepositories(t *testing.T) {
	fx := newWorktreeFixture(t)
	repo, err := openGitRepository(context.Background(), fx.MainRepo)
	if err != nil {
		t.Fatal(err)
	}
	registry, answer := newRepositoryRegistry(t), ApprovalAlways
	askAboutRepositories(t, &answer)
	// What it held is lost and is asked again; it does not stop everything for good.
	wtWrite(t, registry.path(), `{"repositories": [`)
	if err := gitNotAllowed().admit(registry, repo, false); worktreePolicyRuleOf(err) != ruleRepositoryNotAllowed {
		t.Errorf("with a damaged list: %v, want refused", err)
	}
	if err := gitNotAllowed().admit(registry, repo, true); err != nil {
		t.Errorf("after a yes: %v", err)
	}
	if err := gitNotAllowed().admit(registry, repo, false); err != nil {
		t.Errorf("and then: %v", err)
	}

	// One that cannot be read says nothing about what it holds.
	if err := os.Remove(registry.path()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(registry.path(), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, gate := range map[string]repositoryGate{"git is allowed": gitAllowed(), "it is not": gitNotAllowed()} {
		if err := gate.admit(registry, repo, false); err == nil || worktreePolicyRuleOf(err) != "" {
			t.Errorf("with a list that cannot be read, and %s: %v, want that error", name, err)
		}
	}
}

// Every command asks before git runs, for each repository that it names.
func TestEveryCommandAsksForItsRepository(t *testing.T) {
	fx := newWorktreeFixture(t)
	path, _, _ := fx.regenerated(t)
	fx.wantedByEvict(t, path)
	second := filepath.Join(fx.Root, "second")
	wtMustGit(t, fx.Base, "clone", fx.Remote, second)
	registry, answer := newRepositoryRegistry(t), ApprovalDeny
	asked := askAboutRepositories(t, &answer)
	ctx := withRepositoryGate(context.Background(), gitNotAllowed())
	refusedBy := func(what, said string) {
		t.Helper()
		if !strings.Contains(said, ruleRepositoryNotAllowed) {
			t.Errorf("%s says %q, want the repository refused", what, said)
		}
	}

	for _, c := range fx.worktreeCommands() {
		registry.denied, *asked = nil, nil
		refusedBy(c.name, c.said(ctx))
		if makes := strings.HasPrefix(c.name, "ensure"); (len(*asked) == 1) != makes || len(*asked) > 1 {
			t.Errorf("%s opened %d dialogs", c.name, len(*asked))
		}
	}
	assertStillThere(t, path)
	*asked = nil
	_, err := deleteWorktreeSnapshot(ctx, worktreeSnapshotDeleteRequest{Root: fx.Root, MainRepo: fx.MainRepo, Path: fx.wtPath("demo")})
	refusedBy("deleting a snapshot", fmt.Sprint(err))
	if len(*asked) != 0 {
		t.Errorf("deleting a snapshot opened a dialog")
	}

	// The first repository is allowed, the one of a companion is not.
	first, err := openGitRepository(ctx, fx.MainRepo)
	if err != nil {
		t.Fatal(err)
	}
	answer = ApprovalAlways
	if err := gitNotAllowed().admit(registry, first, true); err != nil {
		t.Fatal(err)
	}
	answer, *asked = ApprovalDeny, nil
	req := fx.ensureReq(resetTestBranch)
	req.Companions = []worktreeCompanionSpec{{MainRepo: second, Path: fx.wtPath("second"), DefaultBranch: fx.Default}}
	res, err := ensureWorktree(ctx, req)
	if err != nil || len(res.Companions) != 1 {
		t.Fatalf("res = %+v, %v", res, err)
	}
	refusedBy("a companion", res.Companions[0].Error)
	if len(*asked) != 1 || !strings.Contains((*asked)[0], "second") {
		t.Errorf("asked %q, want once about the companion's repository", *asked)
	}
	if _, err := os.Lstat(filepath.Join(fx.Root, fx.wtPath("second"))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the companion is there: %v", err)
	}
	list := fx.listReq()
	list.MainRepos = append(list.MainRepos, second)
	listed, err := listWorktrees(ctx, list)
	if err != nil || len(listed.Worktrees) == 0 {
		t.Errorf("list = %+v, %v", listed, err)
	}
	refusedBy("a second repository in a list", strings.Join(listed.Errors, "\n"))
}

// A command that arrives carries the lists of this computer.
func TestTheDispatchDecidesForARepository(t *testing.T) {
	fx := newWorktreeFixture(t)
	newRepositoryRegistry(t)
	wasList := defaultAllowList
	t.Cleanup(func() { defaultAllowList = wasList })
	cfg := &Config{EnableAllowList: true, CommandSecret: "secret"}
	for _, tc := range []struct {
		gate repositoryGate
		want string
	}{
		{gitNotAllowed(), ruleRepositoryNotAllowed},
		{gitAllowed(), ""},
	} {
		defaultAllowList = tc.gate.list
		out, err := runInterceptedDeviceCommand(context.Background(), cfg, commandMsg{Command: worktreeListCommand,
			Args: []string{string(mustJSON(t, fx.listReq()))}})
		if err != nil || !strings.Contains(out, tc.want) || (tc.want == "" && strings.Contains(out, ruleRepositoryNotAllowed)) {
			t.Errorf("out = %q, %v; want %q", out, err, tc.want)
		}
	}
}
