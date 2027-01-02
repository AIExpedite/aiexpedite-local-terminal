// File: git_settings.go
// -----------------------------------------------------------------------------
// What the settings of a repository may make git run when this app runs git there.
//
// WHY. A repository's settings (`.git/config`) name programs: a filter for its files,
// a command for ssh, a helper for passwords, a monitor, a hook, a program on the far
// side of a fetch. git runs them without a question. That is right for the person who
// set them. But a coding agent needs to write in `.git` to commit, a checkout can be
// handed over ready made, and this app runs git by itself, as the person, outside the
// sandbox the agent is held in and with nobody watching.
//
// HOW. The person's OWN settings, the global ones and the system's, are theirs, and
// git runs what they name. A program that only the repository's settings name is:
//
//   - switched off, when a command of this app works without it: hooks, the file
//     monitor, a question for a password, a filter that only changes what is committed;
//   - let through, when it is one everybody uses and no more than that: git-lfs, `cat`,
//     `ssh -i <key>`, git's own password helpers;
//   - otherwise a refusal of the call, which names the setting and the way out: to set
//     it in the person's own settings.
//
// git itself lists the settings, so what an `include` brings in counts as well. Two kinds
// of setting name no program and are refused like one: a file that is brought in only for
// some folders or branches, because it is not seen from here, and the name of a remote
// that git would pass on as an option.
//
// WHAT THIS DOES NOT STOP. Who can write the main repository's settings can change
// them between the look and git's start. They can as well wait for the person's own
// next git command, or for their editor's, so that gap is not theirs to gain by. The
// `.git` of a worktree, which a process held in that worktree can write, is never read
// (git_repository.go).
// -----------------------------------------------------------------------------

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// ruleRepositorySettings refuses a git call for a program the repository's own
// settings name.
const ruleRepositorySettings = "repository_settings_name_a_program"

// gitNeverOptions switch off, for every call, what none of them needs: git options
// beat every settings file.
//
//   - Hooks. `git worktree add` runs `post-checkout`, and core.hooksPath is routinely a
//     TRACKED folder: husky sets it, which is a large share of Node repositories. So
//     preparing a worktree ran the repository's code unattended. A coding agent's own
//     git calls are not made here and do run hooks. Newer git also takes hooks from the
//     settings, whatever the folder is, and can switch them off for each event.
//   - The file monitor. It is a program of the repository's, or git's own daemon, which
//     must never be started in a worktree: on a git without the CVE-2026-111760 fix
//     (GHSA-vp2w-7xxj-jvxr) a crafted tree can overwrite `.git`.
//   - Going into submodules, whose settings are their own. What needs to, does so one
//     repository at a time (git_submodules.go).
//   - Housekeeping, a signature on a push, and an `ext::` address, which is a command.
func gitNeverOptions() ([]string, error) {
	hooks, err := emptyGitFolder()
	if err != nil {
		return nil, err
	}
	options := []string{"-c", "core.hooksPath=" + hooks}
	for _, setting := range []string{
		"core.fsmonitor=false",
		"submodule.recurse=false", "fetch.recurseSubmodules=false", "push.recurseSubmodules=no",
		"gc.auto=0", "maintenance.auto=false",
		"push.gpgSign=false",
		"protocol.ext.allow=never",
		"hook.post-checkout.enabled=false", "hook.post-index-change.enabled=false",
		"hook.reference-transaction.enabled=false", "hook.pre-push.enabled=false", "hook.pre-auto-gc.enabled=false",
	} {
		options = append(options, "-c", setting)
	}
	return options, nil
}

// gitSetting is one of git's settings: its section and name in lower case, as git
// lists them.
type gitSetting struct{ key, value string }

// parts is the setting's section, the part in quotes, and its name:
// `filter.lfs.clean` is filter, lfs, clean.
func (s gitSetting) parts() (section, about, name string) {
	section, name, _ = strings.Cut(s.key, ".")
	if i := strings.LastIndex(name, "."); i >= 0 {
		about, name = name[:i], name[i+1:]
	}
	return section, about, name
}

// gitSettingsAnswer is what the settings at one place mean for a call.
type gitSettingsAnswer struct {
	options []string
	err     error
}

// settingsOptions is what git is told so that it does not run what the settings of the
// repository at place name, or the refusal of the call. intoSubmodules: the command
// makes git go into the submodules itself, so theirs count too.
func (r *gitRepository) settingsOptions(ctx context.Context, place gitPlace, intoSubmodules bool) ([]string, error) {
	places := []gitPlace{place}
	if intoSubmodules {
		dirs, overflow, err := findSubmoduleGitDirs(place.gitDir)
		if err != nil || overflow {
			return nil, errors.Join(err, fmt.Errorf("the settings of the submodules in %s could not all be looked at", place.gitDir))
		}
		for _, d := range dirs {
			places = append(places, gitPlace{gitDir: d.Dir, shared: d.Dir})
		}
	}
	var options []string
	for _, p := range places {
		more, err := r.settingsAt(ctx, p)
		if err != nil {
			return nil, err
		}
		options = append(options, more...)
	}
	return options, nil
}

// programWords are parts of every setting this file looks at, and of every one that
// brings in others. git takes the name of a setting only as it stands in the file, in
// any case. `remotes` is in the address of every ordinary fetch, so that one is looked
// for where a section starts.
var programWords = [][]byte{[]byte("include"), []byte("filter"), []byte("command"), []byte("helper"), []byte("proxy"),
	[]byte("askpass"), []byte("pack"), []byte("vcs"), []byte("lfs"), []byte("savecookies"), []byte("trace"),
	[]byte("storepath"), []byte("[remotes")}

// leadingDash finds a value, or a name in quotes, that may start with a dash.
var leadingDash = regexp.MustCompile(`[=".][\s"\\]*-`)

// mayNameAProgram reports whether the text of a settings file can hold anything that this
// file looks at. git is not asked about one that cannot: a start of git costs more than
// all the rest here, and most repositories name nothing.
func mayNameAProgram(text []byte) bool {
	lower := bytes.ToLower(text)
	return slices.ContainsFunc(programWords, func(word []byte) bool { return bytes.Contains(lower, word) }) || leadingDash.Match(text)
}

func (r *gitRepository) settingsAt(ctx context.Context, place gitPlace) ([]string, error) {
	text, err := readGitSettings(filepath.Join(place.shared, "config"))
	if err != nil {
		return nil, err
	}
	ownText, err := readGitSettings(filepath.Join(place.gitDir, "config.worktree"))
	if err != nil {
		return nil, err
	}
	text = slices.Concat(text, []byte{0}, ownText)
	if !mayNameAProgram(text) {
		return nil, nil
	}
	look := fmt.Sprintf("%s %x", place.gitDir, sha256.Sum256(text))
	r.mu.Lock()
	known, ok := r.looked[look]
	r.mu.Unlock()
	if ok {
		return known.options, known.err
	}

	settings, err := listGitSettings(ctx, r.folder.path, place, "--local")
	if err != nil {
		return nil, fmt.Errorf("listing the repository's settings: %w", err)
	}
	// A worktree's own file counts only with an extension, and git lists a file that is
	// not there as an error.
	if len(ownText) > 0 && slices.ContainsFunc(settings, func(s gitSetting) bool { return s.key == "extensions.worktreeconfig" && gitTrue(s.value) }) {
		own, err := listGitSettings(ctx, r.folder.path, place, "--worktree")
		if err != nil {
			return nil, fmt.Errorf("listing the worktree's settings: %w", err)
		}
		settings = append(settings, own...)
	}
	var answer gitSettingsAnswer
	answer.options, answer.err = judgeGitSettings(settings, func() (map[gitSetting]bool, error) { return r.personsSettings(ctx, place) })
	var refused *worktreePolicyError
	if answer.err != nil && !errors.As(answer.err, &refused) {
		return nil, answer.err
	}
	// A file that an include names can change while this one does not.
	if !slices.ContainsFunc(settings, func(s gitSetting) bool { return strings.HasPrefix(s.key, "include") }) {
		r.mu.Lock()
		if r.looked == nil {
			r.looked = map[string]gitSettingsAnswer{}
		}
		r.looked[look] = answer
		r.mu.Unlock()
	}
	return answer.options, answer.err
}

// readGitSettings is the text of one of git's settings files, nothing when there is none.
func readGitSettings(file string) ([]byte, error) {
	text, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("reading the repository's settings: %w", err)
	}
	return text, nil
}

// listGitSettings is the settings of one level: --local is a repository's own file and
// all it includes, --worktree that of one worktree, --global and --system the person's.
func listGitSettings(ctx context.Context, dir string, place gitPlace, level string) ([]gitSetting, error) {
	out, _, err := runGitCall(ctx, dir, wtGitTimeout, gitCall{env: place.env()}, "", "config", level, "--includes", "--list", "-z")
	if err != nil {
		return nil, err
	}
	return parseGitSettings(out), nil
}

// parseGitSettings reads what `git config --list -z` prints.
func parseGitSettings(out string) []gitSetting {
	var settings []gitSetting
	for _, rec := range splitNul(out) {
		key, value, given := strings.Cut(rec, "\n")
		if !given {
			value = "true" // what git takes a name without a value for
		}
		settings = append(settings, gitSetting{key: key, value: value})
	}
	return settings
}

// personsSettings is what the person's own settings hold. git lists none when there is
// no such file, and that is an error to it; one that ran out of time is one here too.
func (r *gitRepository) personsSettings(ctx context.Context, place gitPlace) (map[gitSetting]bool, error) {
	r.mu.Lock()
	known := r.persons
	r.mu.Unlock()
	if known != nil {
		return known, nil
	}
	persons := map[gitSetting]bool{}
	for _, level := range []string{"--global", "--system"} {
		settings, err := listGitSettings(ctx, r.folder.path, place, level)
		if wtGitTimedOut(err) {
			return nil, err
		}
		for _, s := range settings {
			persons[s] = true
		}
	}
	r.mu.Lock()
	r.persons = persons
	r.mu.Unlock()
	return persons, nil
}

// judgeGitSettings goes through a repository's own settings. It returns the options
// that switch off what a command works without, or the refusal.
func judgeGitSettings(settings []gitSetting, persons func() (map[gitSetting]bool, error)) ([]string, error) {
	var named []gitSetting
	for _, s := range settings {
		if namesUnknownProgram(s) {
			named = append(named, s)
		}
	}
	if len(named) == 0 {
		return nil, nil
	}
	theirs, err := persons()
	if err != nil {
		return nil, fmt.Errorf("reading this person's git settings: %w", err)
	}
	var options []string
	off := func(key, value string) { options = append(options, "-c", key+"="+value) }
	for _, s := range named {
		section, about, name := s.parts()
		if section == "includeif" {
			// git reads the file in a worktree, or on another branch, and not from here. The
			// person's own setting is no answer: the same path can lead elsewhere there.
			return nil, policyRefusal(ruleRepositorySettings, fmt.Sprintf(
				"this checkout's own git settings bring in a file only for some folders or branches (%s), so what it makes git run there cannot be looked at first. Bring it in for all of them, with include.path, or in the person's own settings",
				redactSensitiveData(s.key)))
		}
		if theirs[s] {
			continue
		}
		switch {
		case section == "remotes" && !isRemote(strings.TrimPrefix(s.key, "remotes."), settings, theirs):
			// A group that no command of this app fetches.
		case strings.Contains(about, "="):
			// Nothing on git's command line can name it.
			return nil, settingsRefusal(s)
		case section == "hook":
			off("hook."+about+".enabled", "false")
		case s.key == "core.askpass":
			off("core.askPass", "")
		case s.key == "core.alternaterefscommand":
			off("core.alternateRefsCommand", "true") // the program `true`: no refs
		case section == "filter" && name == "clean":
			// It changes only what git stores of a file. Without it a file may look edited
			// that is not, and is kept; none looks unchanged that is edited.
			off("filter."+about+".clean", "")
			off("filter."+about+".required", "false")
		default:
			return nil, settingsRefusal(s)
		}
	}
	return options, nil
}

// isRemote reports whether one of these settings is about a remote of this name.
func isRemote(name string, settings []gitSetting, theirs map[gitSetting]bool) bool {
	about := func(s gitSetting) bool { return strings.HasPrefix(s.key, "remote."+name+".") }
	if slices.ContainsFunc(settings, about) {
		return true
	}
	for s := range theirs {
		if about(s) {
			return true
		}
	}
	return false
}

// settingsRefusal names the setting and never its value, which can hold a password.
func settingsRefusal(s gitSetting) error {
	key := redactSensitiveData(s.key)
	return policyRefusal(ruleRepositorySettings, fmt.Sprintf(
		"this checkout's own git settings name a program for git to run, or a file for it to write (%s), and only the person's own settings may. To allow it on this computer, set the same value there: git config --global %s <value>",
		key, key))
}

// namesUnknownProgram reports whether s makes git run something that is not one of
// the programs everybody uses. The list is of what the git commands of this app can
// come to: not an editor, a pager or a program for showing or merging differences.
func namesUnknownProgram(s gitSetting) bool {
	section, about, name := s.parts()
	value := strings.TrimSpace(s.value)
	switch section {
	case "includeif":
		return true
	case "remotes":
		// A group of remotes. `git fetch <remote>` takes a group of that name first, and
		// starts a git for each of its words with the word as an argument: an option, or
		// the group itself, without an end.
		return true
	case "remote":
		// git passes the name on in some commands, and the promisor remote's in any that
		// misses an object.
		if strings.HasPrefix(about, "-") {
			return true
		}
	case "credential":
		// Git Credential Manager runs a program for its windows, and takes folders to keep
		// passwords in.
		if name != "helper" && (strings.HasSuffix(name, "helper") || strings.HasSuffix(name, "storepath")) {
			return value != ""
		}
	}
	switch section + "." + name {
	case "branch.remote", "branch.pushremote", "remote.pushdefault", "extensions.partialclone":
		return strings.HasPrefix(value, "-")
	case "filter.clean", "filter.smudge", "filter.process":
		return !everydayFilter(value)
	case "credential.helper":
		return !everydayCredentialHelper(value)
	case "core.sshcommand":
		return !everydaySSHCommand(value)
	case "core.askpass", "core.alternaterefscommand":
		return value != ""
	case "core.gitproxy":
		return value != "" && value != "none" && !strings.HasPrefix(value, "none for ")
	case "hook.command":
		return true
	case "remote.uploadpack":
		return value != "git-upload-pack" && value != "git upload-pack"
	case "remote.receivepack":
		return value != "git-receive-pack" && value != "git receive-pack"
	case "remote.vcs":
		// git runs `git-remote-<value>`.
		return !plainProgramName.MatchString(value)
	case "http.savecookies":
		// No program, but a file anywhere, written with what the server sent.
		return gitTrue(value)
	case "credential.trace":
		// The same, with the log of Git Credential Manager.
		return strings.ContainsAny(value, `/\`)
	case "lfs.path", "lfs.clean", "lfs.smudge":
		about = strings.ToLower(about)
		return strings.HasPrefix(about, "customtransfer.") || strings.HasPrefix(about, "extension.")
	}
	return false
}

// gitTrue reports whether git takes value for true. What it would not take for either
// counts as true here: both who ask look closer then.
func gitTrue(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "false", "no", "off", "0":
		return false
	}
	return true
}

var (
	// plainProgramName is a name that is looked up among the installed programs, and no
	// path and nothing for a shell.
	plainProgramName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_+.-]*$`)
	gitLFSFilter     = regexp.MustCompile(`^git[- ]lfs (?:clean|(?:smudge|filter-process)(?: --skip)?)(?: --)?(?: %f)?$`)
	gitCryptFilter   = regexp.MustCompile(`^(?:"([^"$` + "`" + `]+)"|([A-Za-z0-9_./:-]+)) +(?:clean|smudge)(?: +--key-name=[A-Za-z0-9_-]+)?$`)
	credentialCache  = regexp.MustCompile(`^cache +--timeout[= ][0-9]+$`)
)

// everydayFilter: git-lfs, git-crypt as it is installed here, and `cat`.
func everydayFilter(command string) bool {
	command = strings.Join(strings.Fields(command), " ")
	if command == "" || command == "cat" || gitLFSFilter.MatchString(command) {
		return true
	}
	m := gitCryptFilter.FindStringSubmatch(command)
	return m != nil && isInstalledProgram(strings.ReplaceAll(m[1]+m[2], `\\`, `\`), "git-crypt")
}

// everydayCredentialHelper: a helper by its name, which git finds among its own
// programs or the installed ones, and the commands that well-known tools give. Not one
// that is told a file to write passwords to.
func everydayCredentialHelper(helper string) bool {
	switch helper {
	case "", "!gh auth git-credential", "!glab auth git-credential", "!aws codecommit credential-helper $@":
		return true
	}
	return plainProgramName.MatchString(helper) || credentialCache.MatchString(helper)
}

// isInstalledProgram reports whether program is name itself, or the path of the
// program that name finds.
func isInstalledProgram(program, name string) bool {
	if program == name || (runtime.GOOS == "windows" && strings.EqualFold(program, name+".exe")) {
		return true
	}
	if !filepath.IsAbs(program) {
		return false
	}
	info, err := os.Stat(program)
	if err != nil {
		return false
	}
	places := []string{}
	if found, err := exec.LookPath(name); err == nil {
		places = append(places, found)
	}
	if name == "ssh" && runtime.GOOS == "windows" {
		// Windows' own, which its users name by its path to get past git's.
		places = append(places, filepath.Join(os.Getenv("SystemRoot"), "System32", "OpenSSH", "ssh.exe"))
	}
	return slices.ContainsFunc(places, func(place string) bool {
		installed, err := os.Stat(place)
		return err == nil && os.SameFile(installed, info)
	})
}

// sshPlainOptions are ssh's options without a value that run nothing.
var sshPlainOptions = []string{"-4", "-6", "-a", "-C", "-q", "-T", "-v", "-vv", "-vvv", "-x"}

// sshHarmlessSettings are the names `ssh -o` may set here: none of them is a command,
// a library, or a file that ssh writes what it is sent to.
var sshHarmlessSettings = []string{"addkeystoagent", "addressfamily", "batchmode", "certificatefile", "checkhostip", "ciphers",
	"compression", "connectionattempts", "connecttimeout", "gssapiauthentication", "hostkeyalgorithms", "identitiesonly",
	"identityagent", "identityfile", "ipqos", "kbdinteractiveauthentication", "kexalgorithms", "loglevel", "macs",
	"passwordauthentication", "port", "preferredauthentications", "pubkeyacceptedalgorithms", "pubkeyacceptedkeytypes",
	"pubkeyauthentication", "serveralivecountmax", "serveraliveinterval", "stricthostkeychecking", "tcpkeepalive", "user"}

// everydaySSHCommand: ssh itself with another key, or other options that run nothing.
// git gives the whole value to a shell.
func everydaySSHCommand(command string) bool {
	words, ok := plainShellWords(command)
	if !ok || len(words) == 0 || !isInstalledProgram(words[0], "ssh") {
		return len(words) == 0 && ok
	}
	for i := 1; i < len(words); i++ {
		word := words[i]
		if slices.Contains(sshPlainOptions, word) {
			continue
		}
		if len(word) < 2 || word[0] != '-' {
			return false
		}
		option, value := word[:2], word[2:]
		if value == "" {
			if i++; i == len(words) {
				return false
			}
			value = words[i]
		}
		switch option {
		case "-i", "-l", "-p":
		case "-F":
			if !isNoFile(value) {
				return false
			}
		case "-o":
			name, set, _ := strings.Cut(strings.Replace(value, " ", "=", 1), "=")
			name = strings.ToLower(strings.TrimSpace(name))
			if name == "userknownhostsfile" || name == "globalknownhostsfile" {
				if !isNoFile(strings.TrimSpace(set)) {
					return false
				}
			} else if !slices.Contains(sshHarmlessSettings, name) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func isNoFile(name string) bool {
	return name == "/dev/null" || strings.EqualFold(name, "none") || strings.EqualFold(name, "nul")
}

// plainShellWords splits a command that a shell would read as plain words: letters,
// digits and what paths are made of, quotes with nothing in them that the shell
// replaces, and the home folder. ok is false for anything else.
func plainShellWords(command string) (words []string, ok bool) {
	const plain = "_./:=,@%+-~"
	var word strings.Builder
	inWord := false
	for i := 0; i < len(command); i++ {
		c := command[i]
		switch {
		case c == ' ' || c == '\t':
			if inWord {
				words, inWord = append(words, word.String()), false
				word.Reset()
			}
			continue
		case c == '\'' || c == '"':
			end := strings.IndexByte(command[i+1:], c)
			if end < 0 {
				return nil, false
			}
			quoted := command[i+1 : i+1+end]
			if strings.ContainsAny(quoted, "\r\n") || (c == '"' && strings.ContainsAny(strings.ReplaceAll(quoted, "$HOME/", "/"), "$`\\")) {
				return nil, false
			}
			word.WriteString(quoted)
			i += end + 1
		case strings.HasPrefix(command[i:], "$HOME/"):
			word.WriteString("$HOME")
			i += len("$HOME") - 1
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', strings.IndexByte(plain, c) >= 0:
			word.WriteByte(c)
		default:
			return nil, false
		}
		inWord = true
	}
	if inWord {
		words = append(words, word.String())
	}
	return words, true
}
