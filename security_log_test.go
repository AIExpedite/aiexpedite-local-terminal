package main

import (
	"sync"
	"testing"
)

// resetSecurityLoggerForTest gives the test a logger that has never run: the
// next LogSecurityEvent opens security.log in the then-current config dir. The
// file the test opens is closed, and the suite's own logger, handle and closed
// flag are put back, in t.Cleanup.
func resetSecurityLoggerForTest(t *testing.T) {
	t.Helper()
	secLogMu.Lock()
	origLogger, origFile, origClosed := secLogger, secLogFile, secLogClosed
	secLogger, secLogFile, secLogClosed = nil, nil, false
	secLogMu.Unlock()
	secLogOnce = sync.Once{}
	t.Cleanup(func() {
		secLogMu.Lock()
		if secLogFile != nil && secLogFile != origFile {
			_ = secLogFile.Close()
		}
		secLogger, secLogFile, secLogClosed = origLogger, origFile, origClosed
		secLogMu.Unlock()
		secLogOnce = sync.Once{}
		if origLogger != nil {
			// The suite's logger had been set up: keep it from being set up
			// again over the restored handle.
			secLogOnce.Do(func() {})
		}
	})
}
