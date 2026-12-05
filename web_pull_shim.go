package main

// The `aiexpedite` command a coding agent runs.
//
// A brief says `aiexpedite pull <grantId> <name>`, but this app's binary has
// another name per platform and release channel. So the app keeps a small
// launcher named `aiexpedite` in a folder of its own and puts that folder first
// on the PATH of every process it starts (refreshCommandPath). The launcher is
// a two-line script that runs this binary with the same arguments: never a
// link, so nothing that deletes the folder can follow it anywhere.
//
// On Windows there are two launchers, because the shells differ: `aiexpedite.cmd`
// for PowerShell and cmd, and an extensionless `aiexpedite` shell script for
// Git Bash, which does not look for `.cmd`.

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
)

const webPullShimName = "aiexpedite"

// webPullShimInstalled is true once this run has put the launcher in place.
var webPullShimInstalled atomic.Bool

// webPullShimDir is the folder that holds only the launcher.
func webPullShimDir() string {
	return filepath.Join(GetConfigDir(), "cli")
}

// webPullShimReady reports whether the launcher was installed by this run.
func webPullShimReady() bool {
	return webPullShimInstalled.Load()
}

// shQuote single-quotes a string for a POSIX shell.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// webPullShimScripts returns the launcher files (name -> content) for one
// platform, running the binary at exePath.
func webPullShimScripts(goos, exePath string) map[string][]byte {
	shPath := exePath
	if goos == "windows" {
		// Git Bash takes a Windows path with forward slashes.
		shPath = strings.ReplaceAll(exePath, `\`, "/")
	}
	scripts := map[string][]byte{
		webPullShimName: []byte("#!/bin/sh\nexec " + shQuote(shPath) + " \"$@\"\n"),
	}
	if goos == "windows" {
		// A percent sign in a batch file starts a variable: double it.
		cmdPath := strings.ReplaceAll(exePath, "%", "%%")
		scripts[webPullShimName+".cmd"] = []byte("@echo off\r\n\"" + cmdPath + "\" %*\r\n")
	}
	return scripts
}

// installWebPullShim writes the launcher into dir, rewriting a file only when
// its content differs (the binary moves when the app updates). It reports
// whether every launcher file is in place.
func installWebPullShim(goos, exePath, dir string) bool {
	if exePath == "" || dir == "" {
		return false
	}
	// A path with a quote or a line break cannot be written into the batch
	// launcher safely; such an install simply does not offer web pull.
	if strings.ContainsAny(exePath, "\"\r\n") {
		return false
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false
	}
	for name, content := range webPullShimScripts(goos, exePath) {
		target := filepath.Join(dir, name)
		if existing, err := os.ReadFile(target); err == nil && bytes.Equal(existing, content) {
			continue
		}
		if err := os.WriteFile(target, content, 0o700); err != nil {
			return false
		}
		// WriteFile keeps an existing file's mode: make sure it can run.
		if goos != "windows" {
			if err := os.Chmod(target, 0o700); err != nil {
				return false
			}
		}
	}
	return true
}

// ensureWebPullShim installs the launcher for this binary. Called once at
// startup; a failure only means this computer does not report web pull.
func ensureWebPullShim() {
	exePath, err := os.Executable()
	if err != nil {
		webPullShimInstalled.Store(false)
		return
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = resolved
	}
	webPullShimInstalled.Store(installWebPullShim(runtime.GOOS, exePath, webPullShimDir()))
}

// withWebPullShimFirst puts the launcher's folder first on a PATH list,
// removing any other occurrence of it.
func withWebPullShimFirst(path, sep, dir string, caseInsensitive bool) string {
	if dir == "" {
		return path
	}
	key := pathEntryKey(dir, caseInsensitive)
	out := []string{dir}
	for _, entry := range splitPathList(path, sep) {
		if pathEntryKey(entry, caseInsensitive) == key {
			continue
		}
		out = append(out, entry)
	}
	return strings.Join(out, sep)
}
