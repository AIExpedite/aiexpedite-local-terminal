// File: worktree_long_paths_test.go
// -----------------------------------------------------------------------------
// The one setting that a new worktree writes into the person's clone, on Windows.
// -----------------------------------------------------------------------------

package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestLongPathsAreTurnedOnOnlyWhereTheyAreOff(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows only: no other system has the limit")
	}
	for name, tc := range map[string]struct {
		set   []string
		calls int // of git config, for a new folder; one of them reads all settings
	}{
		"never set":              {nil, 3},
		"on":                     {[]string{"core.longpaths", "true"}, 2},
		"on, in another word":    {[]string{"core.longpaths", "yes"}, 2},
		"turned off by somebody": {[]string{"core.longpaths", "false"}, 3},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			if tc.set != nil {
				wtMustGit(t, fx.MainRepo, append([]string{"config"}, tc.set...)...)
			}
			file := filepath.Join(fx.MainRepo, ".git", "config")
			before, err := os.Stat(file)
			if err != nil {
				t.Fatal(err)
			}
			calls := gitCalls(t, func() { mustEnsureRes(t, fx.ensureReq("feature/x")) })
			if calls["config"] != tc.calls {
				t.Errorf("git config ran %d times, want %d (%v)", calls["config"], tc.calls, calls)
			}
			if got := wtMustGit(t, fx.MainRepo, "config", "--local", "--type=bool", "--get", "core.longpaths"); got != "true" {
				t.Errorf("core.longpaths = %q, want true", got)
			}
			after, err := os.Stat(file)
			if err != nil {
				t.Fatal(err)
			}
			if written := !after.ModTime().Equal(before.ModTime()); written != (tc.calls == 3) {
				t.Errorf("the clone's settings were written: %v", written)
			}

			// The next feature finds it on.
			next := fx.ensureReq("feature/y")
			next.Path = filepath.ToSlash(fx.wtPath("api"))
			calls = gitCalls(t, func() { mustEnsureRes(t, next) })
			if now, err := os.Stat(file); err != nil || !now.ModTime().Equal(after.ModTime()) || calls["config"] != 2 {
				t.Errorf("the second folder wrote the settings again (%v, %v)", calls, err)
			}
		})
	}
}
