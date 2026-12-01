package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

var (
	mockBinCacheMu sync.Mutex
	mockBinCache   = make(map[string]string)

	// Test seams for unit-testing cache reuse and hard-link fallback.
	mockBinLinkFn   = os.Link
	mockBinWarmupFn = warmTestBinary
)

func warmTestBinary(path string) error {
	warm := exec.Command(path)
	warm.Env = setEnvVar(os.Environ(), mockCLIEnvVar, mockCLIWarmupMode)
	_, err := warm.CombinedOutput()
	return err
}

func cachedMockBinaryPath(name string) (string, error) {
	mockBinCacheMu.Lock()
	defer mockBinCacheMu.Unlock()

	if cached, ok := mockBinCache[name]; ok {
		if _, err := os.Stat(cached); err == nil {
			return cached, nil
		}
		delete(mockBinCache, name)
	}

	if testSandboxDir == "" {
		return "", os.ErrNotExist
	}
	cacheDir := filepath.Join(testSandboxDir, "mockbin")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", err
	}

	testExe, err := os.Executable()
	if err != nil {
		return "", err
	}

	cached := filepath.Join(cacheDir, filepath.Base(name))
	if err := copyTestBinary(testExe, cached); err != nil {
		return "", err
	}
	if err := mockBinWarmupFn(cached); err != nil {
		_ = os.Remove(cached)
		return "", err
	}
	mockBinCache[name] = cached
	return cached, nil
}

// installMockCLI installs a warmed mock CLI binary named `name` into `dir`
// (hard-linked from the per-suite cache when possible, falling back to a
// direct copy + warm-up), tags spawned children with t.Name(), and returns the
// installed path.
func installMockCLI(t *testing.T, dir, name string) string {
	t.Helper()

	dst := filepath.Join(dir, name)
	cached, err := cachedMockBinaryPath(name)
	if err == nil {
		if linkErr := mockBinLinkFn(cached, dst); linkErr == nil {
			ownTestChildren(t)
			return dst
		}
	}

	testExe, exeErr := os.Executable()
	if exeErr != nil {
		t.Fatalf("installMockCLI: locate test executable failed")
	}
	if copyErr := copyTestBinary(testExe, dst); copyErr != nil {
		t.Fatalf("installMockCLI: copy mock binary failed")
	}
	if warmErr := mockBinWarmupFn(dst); warmErr != nil {
		t.Fatalf("installMockCLI: warm up mock binary failed")
	}
	ownTestChildren(t)
	return dst
}
