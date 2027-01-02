//go:build linux || darwin

package main

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Opening a pipe nobody writes to waits for good, so it is never opened.
func TestEnsureNeverOpensAPipe(t *testing.T) {
	fx := envFixture(t)
	if err := syscall.Mkfifo(filepath.Join(fx.MainRepo, ".env.pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(fx.MainRepo, ".git", "info", "exclude"), ".env.pipe\n")
	req := fx.ensureReq("feature/pipe")
	req.CopyUntracked = []string{".env.pipe"}

	done := make(chan []string, 1)
	go func() {
		res, err := ensureWorktree(t.Context(), req)
		if err != nil {
			t.Errorf("ensureWorktree: %v", err)
		}
		done <- skipsOf(res)
	}()
	select {
	case got := <-done:
		if len(got) != 1 || got[0] != ".env.pipe: link_or_directory" {
			t.Fatalf("seedSkipped = %v", got)
		}
	case <-time.After(time.Minute):
		t.Fatal("the ensure is still waiting for the pipe")
	}
}
