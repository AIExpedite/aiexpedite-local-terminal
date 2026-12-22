// cliagent_update_methods.go — how one coding-agent CLI is installed on this
// computer, and the fixed commands that move that kind of install to an exact
// version (`__cli_update__`, cliagent_update.go).
//
// Detection reads the resolved launcher and nothing else decides: a CLI can be
// installed twice, and only the copy this app starts matters. Every rule names
// one layout we know, and a layout no rule names is unsupported. A wrong guess
// would install a second copy beside the one in use and report nonsense.
//
// Not here, because no documented command installs an exact version:
//   - Antigravity and Muse Code, which update themselves.
//   - Codex from its vendor's standalone installer (~/.codex/packages). `codex
//     update` takes no version; only the vendor's downloaded script does, and
//     this app does not run downloaded scripts.
//   - pnpm, bun, yarn and volta installs, and desktop-app-managed copies.

package main

import (
	"path"
	"regexp"
	"strings"
)

// The install methods, as shared-constants CLI_INSTALL_METHODS spells them.
const (
	cliInstallNative = "native"
	cliInstallNpm    = "npm"
	cliInstallWinget = "winget"
	cliInstallBrew   = "brew"
)

// cliUpdateSpec is one row of the provider table: the exact packages each
// package manager knows this CLI by, and whether the vendor's own installer
// takes an exact version.
type cliUpdateSpec struct {
	binary       string
	native       bool
	npmPackages  []string
	brewFormulae []string
	brewCasks    []string
	wingetID     string
}

var cliUpdateSpecs = map[string]cliUpdateSpec{
	"claudeCode": {
		binary:      "claude",
		native:      true,
		npmPackages: []string{"@anthropic-ai/claude-code"},
		brewCasks:   []string{"claude-code", "claude-code@latest"},
		wingetID:    "Anthropic.ClaudeCode",
	},
	"codex": {
		binary:      "codex",
		npmPackages: []string{"@openai/codex"},
		brewCasks:   []string{"codex"},
		wingetID:    "OpenAI.Codex",
	},
	"grok": {
		binary:      "grok",
		native:      true,
		npmPackages: []string{"@xai-official/grok"},
		wingetID:    "xAI.GrokBuild",
	},
	"opencode": {
		binary: "opencode",
		native: true,
		// OpenCode 2.x is published as @opencode/cli; opencode-ai stops at 1.x.
		// The package already installed is the one that is updated.
		npmPackages:  []string{"@opencode/cli", "opencode-ai"},
		brewFormulae: []string{"opencode"},
		wingetID:     "Anomaly.OpenCode",
	},
}

// cliInstall is one recognised install. Paths are native to this OS.
type cliInstall struct {
	cliID    string
	method   string
	launcher string // what this app starts
	real     string // the file behind it
	pkg      string // npm package, brew formula or cask, winget id
	cask     bool
	prefix   string // npm global prefix
	manager  string // the npm, brew or winget to run; "" for native
}

// canRollBack is false for Homebrew only: it serves the current version and no
// other, so once it replaced a version nothing can bring that one back.
func (i cliInstall) canRollBack() bool { return i.method != cliInstallBrew }

// cliInstallHost is everything detection may ask about the computer, as
// functions, so every OS's layout is tested on any OS.
type cliInstallHost struct {
	goos  string
	homes []string // the home directory, and its real path when that differs
	// chain is the launcher followed through its symlinks, one path per step.
	chain    func(string) []string
	exists   func(string) bool
	read     func(string) string
	writable func(string) bool
	// lookPath finds a package manager on PATH, "" when it is not there.
	lookPath func(string) string
	// npmPrefix answers `npm prefix -g` for one npm.
	npmPrefix func(npm string) string
}

func (h cliInstallHost) windows() bool { return h.goos == "windows" }

// slash makes a path comparable: forward slashes on every OS.
func (h cliInstallHost) slash(p string) string {
	if h.windows() {
		p = strings.ReplaceAll(p, `\`, "/")
	}
	return path.Clean(p)
}

// native turns a compared path back into one this OS accepts everywhere.
func (h cliInstallHost) native(p string) string {
	if h.windows() {
		return strings.ReplaceAll(p, "/", `\`)
	}
	return p
}

// key folds case on Windows, where paths differ only by case.
func (h cliInstallHost) key(p string) string {
	if h.windows() {
		return strings.ToLower(p)
	}
	return p
}

func (h cliInstallHost) same(a, b string) bool { return h.key(h.slash(a)) == h.key(h.slash(b)) }

// inHome reports whether p is <home>/<rel>, or below it when rel ends in "/".
func (h cliInstallHost) inHome(p, rel string) bool {
	for _, home := range h.homes {
		if home == "" {
			continue
		}
		want := h.key(h.slash(home) + "/" + rel)
		if strings.HasSuffix(rel, "/") && strings.HasPrefix(h.key(p), want) || h.key(p) == want {
			return true
		}
	}
	return false
}

func (h cliInstallHost) homeFile(rel string) string {
	if len(h.homes) == 0 || h.homes[0] == "" {
		return ""
	}
	return h.native(h.slash(h.homes[0]) + "/" + rel)
}

// detectCLIInstall says how the CLI behind launcher is installed. ok is false
// for anything it does not recognise with certainty.
func detectCLIInstall(h cliInstallHost, cliID, launcher string) (cliInstall, bool) {
	spec, known := cliUpdateSpecs[cliID]
	if !known || launcher == "" {
		return cliInstall{}, false
	}
	steps := h.chain(launcher)
	if len(steps) == 0 {
		return cliInstall{}, false
	}
	base := cliInstall{cliID: cliID, launcher: launcher, real: steps[len(steps)-1]}
	for i := range steps {
		steps[i] = h.slash(steps[i])
	}
	for _, detect := range []func(cliInstallHost, cliUpdateSpec, cliInstall, []string) (cliInstall, bool){
		detectBrewInstall, detectNpmInstall, detectWingetInstall, detectNativeInstall,
	} {
		if found, ok := detect(h, spec, base, steps); ok {
			return found, true
		}
	}
	return cliInstall{}, false
}

var brewKegRe = regexp.MustCompile(`^(.+)/(Cellar|Caskroom)/([^/]+)/([^/]+)/`)

// detectBrewInstall recognises Homebrew's own formula or cask. The receipt must
// name Homebrew's tap: a vendor tap can carry the same token with versions
// `brew info` answers for differently.
func detectBrewInstall(h cliInstallHost, spec cliUpdateSpec, base cliInstall, steps []string) (cliInstall, bool) {
	m := brewKegRe.FindStringSubmatch(steps[len(steps)-1])
	if h.windows() || m == nil {
		return cliInstall{}, false
	}
	prefix, token := m[1], m[3]
	base.cask = m[2] == "Caskroom"
	allowed, tap := spec.brewFormulae, "homebrew/core"
	receipt := prefix + "/Cellar/" + token + "/" + m[4] + "/INSTALL_RECEIPT.json"
	if base.cask {
		allowed, tap = spec.brewCasks, "homebrew/cask"
		receipt = prefix + "/Caskroom/" + token + "/.metadata/INSTALL_RECEIPT.json"
	}
	brew := prefix + "/bin/brew"
	if !containsString(allowed, token) || brewReceiptTap(h.read(receipt)) != tap || !h.exists(brew) {
		return cliInstall{}, false
	}
	base.method, base.pkg, base.manager = cliInstallBrew, token, brew
	return base, true
}

// detectNpmInstall recognises an npm GLOBAL install: <prefix>/lib/node_modules
// on Unix, and the .cmd launcher npm writes into the prefix itself on Windows.
func detectNpmInstall(h cliInstallHost, spec cliUpdateSpec, base cliInstall, steps []string) (cliInstall, bool) {
	var prefix, modules, ownNpm string
	if h.windows() {
		launcher := steps[0]
		if !strings.EqualFold(path.Ext(launcher), ".cmd") {
			return cliInstall{}, false
		}
		prefix = path.Dir(launcher)
		modules, ownNpm = prefix+"/node_modules", prefix+"/npm.cmd"
		shim := h.key(strings.ReplaceAll(h.read(base.launcher), `\`, "/"))
		for _, pkg := range spec.npmPackages {
			if strings.Contains(shim, "node_modules/"+pkg+"/") {
				base.pkg = pkg
				break
			}
		}
	} else {
		before, after, found := strings.Cut(steps[len(steps)-1], "/node_modules/")
		if !found || !strings.HasSuffix(before, "/lib") {
			return cliInstall{}, false
		}
		prefix = strings.TrimSuffix(before, "/lib")
		modules, ownNpm = before+"/node_modules", prefix+"/bin/npm"
		for _, pkg := range spec.npmPackages {
			if strings.HasPrefix(after, pkg+"/") {
				base.pkg = pkg
				break
			}
		}
	}
	if base.pkg == "" || prefix == "" ||
		!h.exists(h.native(modules+"/"+base.pkg+"/package.json")) || !h.writable(h.native(modules)) {
		return cliInstall{}, false
	}
	// The npm that owns this prefix. Another node's npm would build for the
	// wrong runtime, so the one on PATH is used only when it says the prefix is
	// its own (a user prefix such as %APPDATA%\npm has no npm inside it).
	manager := h.native(ownNpm)
	if !h.exists(manager) {
		manager = h.lookPath("npm")
		if manager == "" || !h.same(h.npmPrefix(manager), prefix) {
			return cliInstall{}, false
		}
	}
	base.method, base.prefix, base.manager = cliInstallNpm, h.native(prefix), manager
	return base, true
}

// detectWingetInstall recognises a portable package from winget's own source;
// that source's identifier is part of the install directory's name.
func detectWingetInstall(h cliInstallHost, spec cliUpdateSpec, base cliInstall, steps []string) (cliInstall, bool) {
	if !h.windows() || spec.wingetID == "" {
		return cliInstall{}, false
	}
	dir := "/appdata/local/microsoft/winget/packages/" +
		strings.ToLower(spec.wingetID) + "_microsoft.winget.source_8wekyb3d8bbwe/"
	if !strings.Contains(h.key(steps[len(steps)-1]), dir) {
		return cliInstall{}, false
	}
	manager := h.lookPath("winget")
	if manager == "" {
		return cliInstall{}, false
	}
	base.method, base.pkg, base.manager = cliInstallWinget, spec.wingetID, manager
	return base, true
}

// detectNativeInstall recognises the vendor's own installer by the place that
// installer writes to. The launcher this app starts must run through the path
// the installer replaces, or an update would not reach it.
func detectNativeInstall(h cliInstallHost, spec cliUpdateSpec, base cliInstall, steps []string) (cliInstall, bool) {
	if !spec.native {
		return cliInstall{}, false
	}
	through := func(rel string) bool {
		for _, step := range steps {
			if h.inHome(step, rel) {
				return true
			}
		}
		return false
	}
	real := steps[len(steps)-1]
	ok := false
	switch base.cliID {
	case "claudeCode":
		if h.windows() {
			ok = through(".local/bin/claude.exe") && h.exists(h.homeFile(".local/share/claude/versions"))
		} else {
			ok = through(".local/bin/claude") && strings.Contains(real, "/share/claude/versions/")
		}
	case "grok":
		// Grok's npm package fills ~/.grok/bin too, and says so in its config.
		ok = tomlCLIValue(h.read(h.homeFile(grokConfigRel)), "installer") == `"internal"`
		if h.windows() {
			ok = ok && through(".grok/bin/grok.exe")
		} else {
			ok = ok && through(".grok/bin/grok") && h.inHome(real, ".grok/downloads/")
		}
	case "opencode":
		// OpenCode's own installer is a bash script, so never on Windows.
		ok = !h.windows() && h.inHome(real, ".opencode/bin/opencode")
	}
	if !ok {
		return cliInstall{}, false
	}
	base.method = cliInstallNative
	return base, true
}

// installCommand is the fixed table of install commands, by (method, cli).
// `version` is the only variable word and has passed isExactCLIVersion. Every
// flag was seen in the tool's own help or run against a real install; see
// CLI_AGENT_INTEGRATION.md, "Moving a CLI to an exact version".
func (i cliInstall) installCommand(version string) cliUpdateCall {
	switch i.method {
	case cliInstallNpm:
		return cliUpdateCall{Path: i.manager, Args: []string{"install", "-g", "--prefix", i.prefix,
			"--no-audit", "--no-fund", "--loglevel=error", i.pkg + "@" + version}}
	case cliInstallWinget:
		return cliUpdateCall{Path: i.manager, Args: append([]string{"upgrade"}, i.wingetArgs(version)...)}
	case cliInstallBrew:
		// No version word: the caller has checked that Homebrew's current
		// version is the one asked for.
		return cliUpdateCall{Path: i.manager, Args: []string{"upgrade", i.brewKindFlag(), i.pkg}}
	case cliInstallNative:
		switch i.cliID {
		case "claudeCode":
			return cliUpdateCall{Path: i.launcher, Args: []string{"install", version}}
		case "grok":
			return cliUpdateCall{Path: i.launcher, Args: []string{"update", "--version", version}}
		case "opencode":
			return cliUpdateCall{Path: i.launcher, Args: []string{"upgrade", version, "--method", "curl"}}
		}
	}
	return cliUpdateCall{}
}

// rollbackCommand puts the previous version back. runner is a binary of a
// native CLI known to work: the previous version's own file when it is still
// there, because the new one may be the thing that is broken. OpenCode's native
// install is restored from a saved copy instead (cliagent_update_exec.go), and
// Homebrew has no way back.
func (i cliInstall) rollbackCommand(version, runner string) cliUpdateCall {
	switch i.method {
	case cliInstallNpm:
		return i.installCommand(version)
	case cliInstallWinget:
		// `upgrade` refuses an older version; `install --force` does not look
		// at what is installed.
		return cliUpdateCall{Path: i.manager,
			Args: append(append([]string{"install"}, i.wingetArgs(version)...), "--force")}
	case cliInstallNative:
		switch i.cliID {
		case "claudeCode":
			// Without --force Claude Code reports success and keeps the newer
			// version active.
			return cliUpdateCall{Path: runner, Args: []string{"install", "--force", version}}
		case "grok":
			return cliUpdateCall{Path: runner, Args: []string{"update", "--version", version}}
		}
	}
	return cliUpdateCall{}
}

func (i cliInstall) wingetArgs(version string) []string {
	return []string{"--id", i.pkg, "--exact", "--version", version, "--source", "winget", "--silent",
		"--accept-source-agreements", "--accept-package-agreements", "--disable-interactivity"}
}

func (i cliInstall) brewKindFlag() string {
	if i.cask {
		return "--cask"
	}
	return "--formula"
}
