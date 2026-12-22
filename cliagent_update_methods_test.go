package main

import (
	"path"
	"slices"
	"strings"
	"testing"
)

func TestIsExactCLIVersion(t *testing.T) {
	for _, ok := range []string{"2.1.354", "0.179.0", "1.5.1-R11278.1", "1.0.0-beta.2", "999999.0.1"} {
		if !isExactCLIVersion(ok) {
			t.Errorf("%q was refused", ok)
		}
	}
	for _, bad := range []string{
		"", "latest", "2.1", "v2.1.3", "^2.1.3", "2.1.x", "2.1.3 ", " 2.1.3", "2.1.3\n", "2.1.3+build",
		"2.1.3-", "2.1.3--x", "2.1.3-.x", "2.1.3-a-b", "2.1.3;ls", "2.1.3 --force", "1234567.0.0",
		"2.1.3-" + strings.Repeat("a", 42), "https://x/2.1.3", "٢.1.3",
	} {
		if isExactCLIVersion(bad) {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestCLIVersionIn(t *testing.T) {
	for text, want := range map[string]string{
		"codex-cli 0.179.0":                    "0.179.0",
		"2.1.354 (Claude Code)":                "2.1.354",
		"grok 1.0.116 (d45bc0d81417) [stable]": "1.0.116",
		"opencode v2.5.1":                      "2.5.1",
		"1.5.1-R11278.1":                       "1.5.1-R11278.1",
		"":                                     "",
		"1.2":                                  "",
		"1.2.3.4":                              "",
		"x1.2.3":                               "",
		"1.2.3-a-b":                            "",
	} {
		if got := cliVersionIn(text); got != want {
			t.Errorf("cliVersionIn(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestCompareCLIVersions(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"1.2.3", "1.2.3", 0}, {"1.10.0", "1.9.9", 1}, {"1.2.3", "2.0.0", -1},
		{"1.0.0-beta", "1.0.0", -1}, {"1.0.0-R11", "1.0.0-R9", 1}, {"1.0.0-a.1", "1.0.0-a", 1},
	} {
		if got := compareCLIVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("compare(%s, %s) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
		if got := compareCLIVersions(tc.b, tc.a); got != -tc.want {
			t.Errorf("compare(%s, %s) = %d, want %d", tc.b, tc.a, got, -tc.want)
		}
	}
}

// fakeInstall is a computer drawn as data, so every OS is tested on any OS.
type fakeInstall struct {
	goos      string
	home      string
	links     []string          // the chain, launcher first
	files     map[string]string // path -> content
	onPath    map[string]string
	npmPrefix string
	readOnly  bool
}

func (f fakeInstall) host() cliInstallHost {
	return cliInstallHost{
		goos: f.goos, homes: []string{f.home},
		chain:     func(string) []string { return slices.Clone(f.links) },
		exists:    func(p string) bool { _, ok := f.files[p]; return ok },
		read:      func(p string) string { return f.files[p] },
		writable:  func(string) bool { return !f.readOnly },
		lookPath:  func(name string) string { return f.onPath[name] },
		npmPrefix: func(string) string { return f.npmPrefix },
	}
}

const (
	grokNativeConfig = "[cli]\ninstaller = \"internal\"\n"
	coreReceipt      = `{"source":{"tap":"homebrew/core"}}`
	caskReceipt      = `{"source":{"tap":"homebrew/cask"}}`
)

func TestDetectCLIInstall(t *testing.T) {
	const wingetPkgs = `C:\Users\dev\AppData\Local\Microsoft\WinGet\Packages\`
	winget := map[string]string{"winget": `C:\Users\dev\AppData\Local\Microsoft\WindowsApps\winget.exe`}
	cases := []struct {
		name, cliID         string
		f                   fakeInstall
		method, pkg, manage string // method "" = unsupported
	}{
		{name: "claude native mac", cliID: "claudeCode", method: "native", f: fakeInstall{goos: "darwin", home: "/Users/dev",
			links: []string{"/Users/dev/.local/bin/claude", "/Users/dev/.local/share/claude/versions/2.1.354"}}},
		{name: "claude native linux through another link", cliID: "claudeCode", method: "native", f: fakeInstall{goos: "linux", home: "/home/dev",
			links: []string{"/usr/local/bin/claude", "/home/dev/.local/bin/claude", "/home/dev/.local/share/claude/versions/2.1.354"}}},
		{name: "claude linked straight to one version", cliID: "claudeCode", f: fakeInstall{goos: "linux", home: "/home/dev",
			links: []string{"/usr/local/bin/claude", "/home/dev/.local/share/claude/versions/2.1.354"}}},
		{name: "claude native windows", cliID: "claudeCode", method: "native", f: fakeInstall{goos: "windows", home: `C:\Users\dev`,
			links: []string{`C:\Users\Dev\.local\bin\claude.exe`},
			files: map[string]string{`C:\Users\dev\.local\share\claude\versions`: ""}}},
		{name: "claude managed by the desktop app", cliID: "claudeCode", f: fakeInstall{goos: "windows", home: `C:\Users\dev`,
			links: []string{`C:\Users\dev\AppData\Roaming\Claude\claude-code\2.1.3\claude.exe`}}},
		{name: "claude cask", cliID: "claudeCode", method: "brew", pkg: "claude-code", manage: "/opt/homebrew/bin/brew", f: fakeInstall{goos: "darwin", home: "/Users/dev",
			links: []string{"/opt/homebrew/bin/claude", "/opt/homebrew/Caskroom/claude-code/2.1.3/claude"},
			files: map[string]string{"/opt/homebrew/bin/brew": "", "/opt/homebrew/Caskroom/claude-code/.metadata/INSTALL_RECEIPT.json": caskReceipt}}},
		{name: "opencode formula", cliID: "opencode", method: "brew", pkg: "opencode", manage: "/opt/homebrew/bin/brew", f: fakeInstall{goos: "darwin", home: "/Users/dev",
			links: []string{"/opt/homebrew/bin/opencode", "/opt/homebrew/Cellar/opencode/2.5.1/bin/opencode"},
			files: map[string]string{"/opt/homebrew/bin/brew": "", "/opt/homebrew/Cellar/opencode/2.5.1/INSTALL_RECEIPT.json": coreReceipt}}},
		{name: "opencode formula from another tap", cliID: "opencode", f: fakeInstall{goos: "darwin", home: "/Users/dev",
			links: []string{"/opt/homebrew/bin/opencode", "/opt/homebrew/Cellar/opencode/2.5.1/bin/opencode"},
			files: map[string]string{"/opt/homebrew/bin/brew": "", "/opt/homebrew/Cellar/opencode/2.5.1/INSTALL_RECEIPT.json": `{"source":{"tap":"vendor/tap"}}`}}},
		{name: "npm in the homebrew prefix is npm", cliID: "codex", method: "npm", pkg: "@openai/codex", manage: "/opt/homebrew/bin/npm", f: fakeInstall{goos: "darwin", home: "/Users/dev",
			links: []string{"/opt/homebrew/bin/codex", "/opt/homebrew/lib/node_modules/@openai/codex/bin/codex.js"},
			files: map[string]string{"/opt/homebrew/bin/npm": "", "/opt/homebrew/lib/node_modules/@openai/codex/package.json": "{}"}}},
		{name: "npm under nvm uses that node's npm", cliID: "claudeCode", method: "npm", pkg: "@anthropic-ai/claude-code", manage: "/home/dev/.nvm/versions/node/v24.14.0/bin/npm", f: fakeInstall{goos: "linux", home: "/home/dev",
			links:     []string{"/home/dev/.nvm/versions/node/v24.14.0/bin/claude", "/home/dev/.nvm/versions/node/v24.14.0/lib/node_modules/@anthropic-ai/claude-code/bin/claude.exe"},
			files:     map[string]string{"/home/dev/.nvm/versions/node/v24.14.0/bin/npm": "", "/home/dev/.nvm/versions/node/v24.14.0/lib/node_modules/@anthropic-ai/claude-code/package.json": "{}"},
			onPath:    map[string]string{"npm": "/usr/bin/npm"},
			npmPrefix: "/usr"}},
		{name: "npm user prefix, the PATH npm owns it", cliID: "opencode", method: "npm", pkg: "@opencode/cli", manage: "/usr/bin/npm", f: fakeInstall{goos: "linux", home: "/home/dev",
			links:  []string{"/home/dev/.npm-global/bin/opencode", "/home/dev/.npm-global/lib/node_modules/@opencode/cli/bin/opencode"},
			files:  map[string]string{"/home/dev/.npm-global/lib/node_modules/@opencode/cli/package.json": "{}"},
			onPath: map[string]string{"npm": "/usr/bin/npm"}, npmPrefix: "/home/dev/.npm-global"}},
		{name: "npm user prefix, the PATH npm has another", cliID: "opencode", f: fakeInstall{goos: "linux", home: "/home/dev",
			links:  []string{"/home/dev/.npm-global/bin/opencode", "/home/dev/.npm-global/lib/node_modules/opencode-ai/bin/opencode"},
			files:  map[string]string{"/home/dev/.npm-global/lib/node_modules/opencode-ai/package.json": "{}"},
			onPath: map[string]string{"npm": "/usr/bin/npm"}, npmPrefix: "/usr"}},
		{name: "npm root-owned", cliID: "codex", f: fakeInstall{goos: "linux", home: "/home/dev", readOnly: true,
			links: []string{"/usr/local/bin/codex", "/usr/local/lib/node_modules/@openai/codex/bin/codex.js"},
			files: map[string]string{"/usr/local/bin/npm": "", "/usr/local/lib/node_modules/@openai/codex/package.json": "{}"}}},
		{name: "a look-alike npm package", cliID: "codex", f: fakeInstall{goos: "linux", home: "/home/dev",
			links: []string{"/usr/local/bin/codex", "/usr/local/lib/node_modules/@openai/codex-extra/bin/codex.js"},
			files: map[string]string{"/usr/local/bin/npm": ""}}},
		{name: "pnpm", cliID: "codex", f: fakeInstall{goos: "linux", home: "/home/dev",
			links: []string{"/home/dev/.local/share/pnpm/codex", "/home/dev/.local/share/pnpm/global/5/node_modules/@openai/codex/bin/codex.js"}}},
		{name: "npm shim, nvm for windows", cliID: "claudeCode", method: "npm", pkg: "@anthropic-ai/claude-code", manage: `C:\nvm4w\nodejs\npm.cmd`, f: fakeInstall{goos: "windows", home: `C:\Users\dev`,
			links: []string{`C:\nvm4w\nodejs\claude.cmd`, `C:\Users\dev\AppData\Local\nvm\v24.14.0\claude.cmd`},
			files: map[string]string{`C:\nvm4w\nodejs\claude.cmd`: `"%dp0%\node_modules\@anthropic-ai\claude-code\bin\claude.exe" %*`,
				`C:\nvm4w\nodejs\npm.cmd`: "", `C:\nvm4w\nodejs\node_modules\@anthropic-ai\claude-code\package.json`: "{}"}}},
		{name: "npm shim, appdata prefix", cliID: "codex", method: "npm", pkg: "@openai/codex", manage: `C:\Program Files\nodejs\npm.cmd`, f: fakeInstall{goos: "windows", home: `C:\Users\dev`,
			links: []string{`C:\Users\dev\AppData\Roaming\npm\codex.CMD`},
			files: map[string]string{`C:\Users\dev\AppData\Roaming\npm\codex.CMD`: `"%dp0%\node_modules\@openai\codex\bin\codex.js" %*`,
				`C:\Users\dev\AppData\Roaming\npm\node_modules\@openai\codex\package.json`: "{}"},
			onPath: map[string]string{"npm": `C:\Program Files\nodejs\npm.cmd`}, npmPrefix: `c:\users\dev\appdata\roaming\npm`}},
		{name: "a cmd that is not npm's", cliID: "codex", f: fakeInstall{goos: "windows", home: `C:\Users\dev`,
			links: []string{`C:\tools\codex.cmd`}, files: map[string]string{`C:\tools\codex.cmd`: `@echo off`}}},
		{name: "winget", cliID: "codex", method: "winget", pkg: "OpenAI.Codex", manage: winget["winget"], f: fakeInstall{goos: "windows", home: `C:\Users\dev`, onPath: winget,
			links: []string{`C:\Users\dev\AppData\Local\Microsoft\WinGet\Links\codex.exe`, wingetPkgs + `OpenAI.Codex_Microsoft.Winget.Source_8wekyb3d8bbwe\codex.exe`}}},
		{name: "winget from another source", cliID: "codex", f: fakeInstall{goos: "windows", home: `C:\Users\dev`, onPath: winget,
			links: []string{wingetPkgs + `OpenAI.Codex_Some.Other.Source\codex.exe`}}},
		{name: "grok native", cliID: "grok", method: "native", f: fakeInstall{goos: "darwin", home: "/Users/dev",
			links: []string{"/Users/dev/.local/bin/grok", "/Users/dev/.grok/bin/grok", "/Users/dev/.grok/bin/../downloads/grok-1.0.116-macos-aarch64"},
			files: map[string]string{"/Users/dev/.grok/config.toml": grokNativeConfig}}},
		{name: "grok filled by its npm package", cliID: "grok", f: fakeInstall{goos: "linux", home: "/home/dev",
			links: []string{"/home/dev/.grok/bin/grok", "/home/dev/.grok/downloads/grok-1.0.116"},
			files: map[string]string{"/home/dev/.grok/config.toml": "[cli]\ninstaller = \"npm\"\n"}}},
		{name: "grok native windows", cliID: "grok", method: "native", f: fakeInstall{goos: "windows", home: `C:\Users\dev`,
			links: []string{`C:\Users\dev\.grok\bin\grok.exe`}, files: map[string]string{`C:\Users\dev\.grok\config.toml`: strings.ReplaceAll(grokNativeConfig, "\n", "\r\n")}}},
		{name: "opencode native", cliID: "opencode", method: "native", f: fakeInstall{goos: "linux", home: "/home/dev",
			links: []string{"/home/dev/.opencode/bin/opencode"}}},
		{name: "codex standalone", cliID: "codex", f: fakeInstall{goos: "darwin", home: "/Users/dev",
			links: []string{"/Users/dev/.local/bin/codex", "/Users/dev/.codex/packages/standalone/releases/0.179.0/bin/codex"}}},
		{name: "a binary copied by hand", cliID: "opencode", f: fakeInstall{goos: "linux", home: "/home/dev", links: []string{"/usr/local/bin/opencode"}}},
		{name: "launcher that leads nowhere", cliID: "opencode", f: fakeInstall{goos: "linux", home: "/home/dev"}},
		{name: "antigravity is not in the table", cliID: "antigravity", f: fakeInstall{goos: "linux", home: "/home/dev", links: []string{"/home/dev/.local/bin/agy"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			launcher := "launcher"
			if len(tc.f.links) > 0 {
				launcher = tc.f.links[0]
			}
			got, ok := detectCLIInstall(tc.f.host(), tc.cliID, launcher)
			if ok != (tc.method != "") || got.method != tc.method || got.pkg != tc.pkg || got.manager != tc.manage {
				t.Fatalf("got ok=%v %+v, want method %q pkg %q manager %q", ok, got, tc.method, tc.pkg, tc.manage)
			}
		})
	}
}

func TestInstallCommands(t *testing.T) {
	wingetWords := "--id OpenAI.Codex --exact --version V --source winget --silent --accept-source-agreements --accept-package-agreements --disable-interactivity"
	for _, tc := range []struct {
		install      cliInstall
		path         string
		up, back     string
		cannotGoBack bool
	}{
		{cliInstall{cliID: "claudeCode", method: "native", launcher: "/l/claude"}, "/l/claude", "install V", "install --force V", false},
		{cliInstall{cliID: "grok", method: "native", launcher: "/l/grok"}, "/l/grok", "update --version V", "update --version V", false},
		{cliInstall{cliID: "opencode", method: "native", launcher: "/l/opencode"}, "/l/opencode", "upgrade V --method curl", "", false},
		{cliInstall{cliID: "codex", method: "npm", manager: "/p/bin/npm", prefix: "/p", pkg: "@openai/codex"}, "/p/bin/npm",
			"install -g --prefix /p --no-audit --no-fund --loglevel=error @openai/codex@V",
			"install -g --prefix /p --no-audit --no-fund --loglevel=error @openai/codex@V", false},
		{cliInstall{cliID: "codex", method: "winget", manager: "winget.exe", pkg: "OpenAI.Codex"}, "winget.exe",
			"upgrade " + wingetWords, "install " + wingetWords + " --force", false},
		{cliInstall{cliID: "codex", method: "brew", manager: "/b/brew", pkg: "codex", cask: true}, "/b/brew", "upgrade --cask codex", "", true},
		{cliInstall{cliID: "opencode", method: "brew", manager: "/b/brew", pkg: "opencode"}, "/b/brew", "upgrade --formula opencode", "", true},
		{cliInstall{cliID: "codex", method: "native"}, "", "", "", false},
	} {
		up := tc.install.installCommand("9.8.7")
		back := tc.install.rollbackCommand("9.8.7", tc.install.launcher)
		words := func(c cliUpdateCall) string { return strings.ReplaceAll(strings.Join(c.Args, " "), "9.8.7", "V") }
		if up.Path != tc.path || words(up) != tc.up || words(back) != tc.back || tc.install.canRollBack() == tc.cannotGoBack {
			t.Errorf("%s/%s: up %q %q, back %q", tc.install.cliID, tc.install.method, up.Path, words(up), words(back))
		}
	}
}

// Every CLI in the table must have a smoke provider: that is where its path and
// version come from.
func TestCLIUpdateSpecs_HaveASmokeProvider(t *testing.T) {
	for cliID, spec := range cliUpdateSpecs {
		if _, ok := cliSmokeProviders[cliID]; !ok || spec.binary == "" || path.Base(spec.binary) != spec.binary {
			t.Errorf("%s has no smoke provider or no binary name", cliID)
		}
	}
}
