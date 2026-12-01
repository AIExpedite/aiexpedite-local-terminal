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
//
// Installed mocks may be hard-linked to the shared per-suite cache and must
// not be modified in place. Calls ownTestChildren (which uses t.Setenv), so
// callers cannot use t.Parallel().
func installMockCLI(t *testing.T, dir, name string) string {
	t.Helper()
	return installMockCLIWithOptions(t, dir, name, true)
}

// installDistinctMockCLI installs a warmed mock CLI binary as a distinct file
// (never hard-linked to the shared cache), for tests that compare file
// identities with os.SameFile. Cannot be used with t.Parallel().
func installDistinctMockCLI(t *testing.T, dir, name string) string {
	t.Helper()
	return installMockCLIWithOptions(t, dir, name, false)
}

func installMockCLIWithOptions(t *testing.T, dir, name string, allowLink bool) string {
	t.Helper()

	dst := filepath.Join(dir, name)
	// Remove any pre-existing dst before linking or copying so O_TRUNC in
	// directCopy can never overwrite a hard-linked shared cache file in place.
	_ = os.Remove(dst)

	if allowLink {
		cached, err := cachedMockBinaryPath(name)
		if err == nil {
			if linkErr := mockBinLinkFn(cached, dst); linkErr == nil {
				ownTestChildren(t)
				return dst
			}
		}
	}

	testExe, exeErr := os.Executable()
	if exeErr != nil {
		t.Fatalf("installMockCLI: locate test executable failed: %s", redactWatchdogField(exeErr.Error(), false))
	}
	if copyErr := copyTestBinary(testExe, dst); copyErr != nil {
		t.Fatalf("installMockCLI: copy mock binary failed: %s", redactWatchdogField(copyErr.Error(), false))
	}
	if warmErr := mockBinWarmupFn(dst); warmErr != nil {
		t.Fatalf("installMockCLI: warm up mock binary failed: %s", redactWatchdogField(warmErr.Error(), false))
	}
	ownTestChildren(t)
	return dst
}
