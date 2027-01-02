//go:build !windows

// The Linux and macOS side of strict_dir.go: pipes, permissions, and folders their
// owner may not write to.
package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Opening a pipe waits for its other end. A process could plant one where a file was
// listed, and the app would hang.
func TestStrictDir_APipeIsRefusedWithoutWaiting(t *testing.T) {
	dir := tempRootDir(t)
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o644); err != nil {
		t.Skipf("cannot make a pipe on this host: %v", err)
	}
	d := openBase(t, dir)
	done := make(chan error, 2)
	go func() {
		_, _, err := d.openFile("pipe")
		done <- err
		_, err = d.dir("pipe")
		done <- err
	}()
	for _, want := range []error{errStrictNotRegular, errStrictNotFolder} {
		select {
		case err := <-done:
			if !errors.Is(err, want) {
				t.Errorf("err = %v, want: %v", err, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the open waits for the pipe's other end")
		}
	}
	if stats, err := linkSafeRemoveAll(filepath.Join(dir, "pipe")); err != nil || stats.Files != 1 {
		t.Errorf("stats %+v, err %v; want the pipe unlinked", stats, err)
	}
}

func TestStrictDir_KeepsTheModeItIsGiven(t *testing.T) {
	old := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(old) })
	dir := tempRootDir(t)
	d := openBase(t, dir)
	for name, mode := range map[string]fs.FileMode{"secret": 0o600, "script": 0o755, "read-only": 0o444} {
		if err := d.writeNewFile(name, []byte(name), mode); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s has mode %v (%v), want %o", name, info.Mode(), err, mode)
		}
	}
	sub, err := d.makeDir("private", 0o700)
	if err != nil {
		t.Fatal(err)
	}
	sub.Close()
	if info, err := os.Stat(filepath.Join(dir, "private")); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the folder has mode %v (%v), want 0700", info.Mode(), err)
	}
}
