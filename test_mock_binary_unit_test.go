package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestMockBinary_InstallReusesCacheAndWarmsOnce(t *testing.T) {
	name := "mock-cache-unit"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}

	mockBinCacheMu.Lock()
	delete(mockBinCache, name)
	mockBinCacheMu.Unlock()

	origWarm := mockBinWarmupFn
	warmCount := 0
	mockBinWarmupFn = func(path string) error {
		warmCount++
		return origWarm(path)
	}
	t.Cleanup(func() { mockBinWarmupFn = origWarm })

	dir1 := t.TempDir()
	dir2 := t.TempDir()
	p1 := installMockCLI(t, dir1, name)
	p2 := installMockCLI(t, dir2, name)

	if warmCount != 1 {
		t.Fatalf("expected 1 warm-up for repeated installMockCLI(%q), got %d", name, warmCount)
	}

	for _, p := range []string{p1, p2} {
		cmd := exec.Command(p)
		cmd.Env = setEnvVar(os.Environ(), mockCLIEnvVar, mockCLIWarmupMode)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("mock %s failed to run: %v (output=%q)", p, err, out)
		}
	}
}

func TestMockBinary_LinkFailureFallsBackToCopy(t *testing.T) {
	name := "mock-link-fallback"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}

	origLink := mockBinLinkFn
	mockBinLinkFn = func(oldname, newname string) error {
		return errors.New("forced link failure")
	}
	t.Cleanup(func() { mockBinLinkFn = origLink })

	dir := t.TempDir()
	p := installMockCLI(t, dir, name)

	cmd := exec.Command(p)
	cmd.Env = setEnvVar(os.Environ(), mockCLIEnvVar, mockCLIWarmupMode)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fallback copy %s failed to run: %v (output=%q)", p, err, out)
	}
}

func TestMockBinary_CopyTestBinaryProducesIdenticalExecutable(t *testing.T) {
	src, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	name := "copied-exe"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	dst := filepath.Join(t.TempDir(), name)
	if err := copyTestBinary(src, dst); err != nil {
		t.Fatalf("copyTestBinary: %v", err)
	}

	srcBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	dstBytes, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(srcBytes, dstBytes) {
		t.Fatal("copyTestBinary output is not byte-identical to source")
	}

	cmd := exec.Command(dst)
	cmd.Env = setEnvVar(os.Environ(), mockCLIEnvVar, mockCLIWarmupMode)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("copied executable failed to run: %v (output=%q)", err, out)
	}
}

func TestMockBinary_InstallOverExistingDstDoesNotCorruptCache(t *testing.T) {
	name := "mock-existing-dst"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}

	dir := t.TempDir()
	dst := installMockCLI(t, dir, name)

	cached, err := cachedMockBinaryPath(name)
	if err != nil {
		t.Fatalf("cachedMockBinaryPath: %v", err)
	}
	wantBytes, err := os.ReadFile(cached)
	if err != nil {
		t.Fatalf("read cached binary: %v", err)
	}

	// Force os.Link to fail on the second install over the same dst; directCopy
	// must not truncate the hard-linked shared cache file in place.
	origLink := mockBinLinkFn
	mockBinLinkFn = func(oldname, newname string) error {
		return errors.New("forced link failure")
	}
	t.Cleanup(func() { mockBinLinkFn = origLink })

	dst2 := installMockCLI(t, dir, name)
	if dst2 != dst {
		t.Fatalf("dst mismatch: got %q, want %q", dst2, dst)
	}
	gotBytes, err := os.ReadFile(cached)
	if err != nil {
		t.Fatalf("read cached binary after reinstall: %v", err)
	}
	if !bytes.Equal(gotBytes, wantBytes) {
		t.Fatal("shared cached binary was modified when reinstalling over existing dst")
	}

	cmd := exec.Command(dst2)
	cmd.Env = setEnvVar(os.Environ(), mockCLIEnvVar, mockCLIWarmupMode)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("reinstalled mock failed to run: %v (output=%q)", err, out)
	}
}
