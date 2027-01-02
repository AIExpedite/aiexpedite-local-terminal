package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// judgedSetting is a setting of a repository and what this app makes of it: nothing (""),
// the options that switch it off, or a refusal.
type judgedSetting struct{ key, value, want string }

const refusedSetting = "refused"

// judgedSettings are the everyday values of every setting that can name a program, and
// what lies just beyond them.
var judgedSettings = []judgedSetting{
	{"filter.lfs.clean", "git-lfs clean -- %f", ""},
	{"filter.lfs.smudge", "git-lfs smudge -- %f", ""},
	{"filter.lfs.smudge", "git-lfs smudge --skip -- %f", ""},
	{"filter.lfs.smudge", "git lfs smudge %f", ""},
	{"filter.lfs.process", "git-lfs filter-process", ""},
	{"filter.lfs.process", "git-lfs filter-process --skip", ""},
	{"filter.git-crypt.smudge", `"git-crypt" smudge`, ""},
	{"filter.git-crypt-key.smudge", "git-crypt smudge --key-name=key", ""},
	{"filter.same.smudge", "cat", ""},
	{"filter.none.smudge", "", ""},
	{"filter.lfs.smudge", "git-lfs smudge -- %f; planted", refusedSetting},
	{"filter.lfs.smudge", "git-lfs smudge $(planted)", refusedSetting},
	{"filter.lfs.process", "./git-lfs filter-process", refusedSetting},
	{"filter.git-crypt.smudge", "/planted/git-crypt smudge", refusedSetting},
	{"filter.git-crypt.smudge", `"/planted/git-crypt" smudge`, refusedSetting},
	{"filter.git-crypt.smudge", "git-crypt smudge; planted", refusedSetting},
	{"filter.same.smudge", "cat planted", refusedSetting},
	{"filter.any.smudge", "planted", refusedSetting},
	{"filter.any.process", "planted", refusedSetting},
	{"filter.any.clean", "planted", "filter.any.clean= filter.any.required=false"},
	{"filter.a=b.clean", "planted", refusedSetting},
	{"filter.a.b.clean", "planted", "filter.a.b.clean= filter.a.b.required=false"},

	{"credential.helper", "", ""},
	{"credential.helper", "manager", ""},
	{"credential.helper", "osxkeychain", ""},
	{"credential.helper", "store", ""},
	{"credential.helper", "cache --timeout=3600", ""},
	{"credential.https://github.com.helper", "!gh auth git-credential", ""},
	{"credential.https://gitlab.com.helper", "!glab auth git-credential", ""},
	{"credential.helper", "!aws codecommit credential-helper $@", ""},
	{"credential.helper", "!planted", refusedSetting},
	{"credential.helper", "!gh auth git-credential; planted", refusedSetting},
	{"credential.helper", "/planted", refusedSetting},
	{"credential.helper", "./planted", refusedSetting},
	{"credential.helper", "store --file=/planted", refusedSetting},
	{"credential.helper", "cache --timeout=1 --socket=/planted", refusedSetting},
	{"credential.https://github.com.helper", "!f() { planted; }; f", refusedSetting},
	{"credential.githubhelper", "planted", refusedSetting},
	{"credential.https://x.uihelper", "planted", refusedSetting},
	{"credential.dpapistorepath", "/planted", refusedSetting},
	{"credential.plaintextstorepath", "", ""},
	{"credential.trace", "1", ""},
	{"credential.trace", "/planted", refusedSetting},
	{"credential.trace", `C:\planted`, refusedSetting},
	{"credential.username", "me", ""},

	{"core.sshcommand", "", ""},
	{"core.sshcommand", "ssh", ""},
	{"core.sshcommand", "ssh -i ~/.ssh/key", ""},
	{"core.sshcommand", "ssh -i C:/Users/me/.ssh/key -F /dev/null", ""},
	{"core.sshcommand", `ssh -i "$HOME/my keys/one" -o IdentitiesOnly=yes`, ""},
	{"core.sshcommand", `ssh -i '/my keys/one' -o "IdentitiesOnly yes"`, ""},
	{"core.sshcommand", "ssh -oStrictHostKeyChecking=accept-new -o UserKnownHostsFile=/dev/null", ""},
	{"core.sshcommand", "ssh -p 2222 -l me -4 -v -C", ""},
	{"core.sshcommand", "planted", refusedSetting},
	{"core.sshcommand", "./ssh", refusedSetting},
	{"core.sshcommand", "/planted/ssh", refusedSetting},
	{"core.sshcommand", "PLANTED=1 ssh", refusedSetting},
	{"core.sshcommand", "ssh; planted", refusedSetting},
	{"core.sshcommand", "ssh & planted", refusedSetting},
	{"core.sshcommand", "ssh\nplanted", refusedSetting},
	{"core.sshcommand", "ssh $(planted)", refusedSetting},
	{"core.sshcommand", "ssh -i `planted`", refusedSetting},
	{"core.sshcommand", `ssh -i "$(planted)"`, refusedSetting},
	{"core.sshcommand", "ssh -i 'planted", refusedSetting},
	{"core.sshcommand", "ssh -i $PLANTED", refusedSetting},
	{"core.sshcommand", "ssh -i", refusedSetting},
	{"core.sshcommand", "ssh -o ProxyCommand=planted", refusedSetting},
	{"core.sshcommand", "ssh -oProxyCommand=planted", refusedSetting},
	{"core.sshcommand", `ssh -o "proxycommand planted"`, refusedSetting},
	{"core.sshcommand", "ssh -o PermitLocalCommand=yes -o LocalCommand=planted", refusedSetting},
	{"core.sshcommand", "ssh -o KnownHostsCommand=planted", refusedSetting},
	{"core.sshcommand", "ssh -o PKCS11Provider=/planted", refusedSetting},
	{"core.sshcommand", "ssh -o SecurityKeyProvider=/planted", refusedSetting},
	{"core.sshcommand", "ssh -o UserKnownHostsFile=/planted", refusedSetting},
	{"core.sshcommand", "ssh -F /planted", refusedSetting},
	{"core.sshcommand", "ssh -I /planted", refusedSetting},
	{"core.sshcommand", "ssh -E /planted", refusedSetting},
	{"core.sshcommand", "ssh planted", refusedSetting},

	{"core.gitproxy", "", ""},
	{"core.gitproxy", "none", ""},
	{"core.gitproxy", "none for example.com", ""},
	{"core.gitproxy", "planted for example.com", refusedSetting},
	{"core.askpass", "", ""},
	{"core.askpass", "planted", "core.askPass="},
	{"core.alternaterefscommand", "planted", "core.alternateRefsCommand=true"},
	{"hook.any.command", "planted", "hook.any.enabled=false"},
	{"hook.a=b.command", "planted", refusedSetting},

	{"remote.origin.uploadpack", "git-upload-pack", ""},
	{"remote.origin.uploadpack", "planted", refusedSetting},
	{"remote.origin.uploadpack", "git-upload-pack; planted", refusedSetting},
	{"remote.origin.receivepack", "git-receive-pack", ""},
	{"remote.origin.receivepack", "planted", refusedSetting},
	{"remote.origin.vcs", "hg", ""},
	{"remote.origin.vcs", "../planted", refusedSetting},
	{"remote.-planted.url", "https://example.com", refusedSetting},
	{"remote.--upload-pack=planted.url", "https://example.com", refusedSetting},
	{"remote.origin.url", "https://example.com/-", ""},
	{"remotes.every", "one two", ""},
	{"remotes.origin", "one planted", refusedSetting},
	{"remotes.theirs", "one planted", refusedSetting},
	{"branch.main.remote", "origin", ""},
	{"branch.main.remote", "--upload-pack=planted", refusedSetting},
	{"branch.-main.pushremote", "-planted", refusedSetting},
	{"remote.pushdefault", "-planted", refusedSetting},
	{"extensions.partialclone", "origin", ""},
	{"extensions.partialclone", "-planted", refusedSetting},
	{"http.savecookies", "false", ""},
	{"http.savecookies", "true", refusedSetting},
	{"http.https://example.com.savecookies", "1", refusedSetting},

	{"lfs.https://example.com/info/lfs.access", "basic", ""},
	{"lfs.customtransfer.any.path", "planted", refusedSetting},
	{"lfs.extension.any.clean", "planted", refusedSetting},
	{"lfs.extension.any.smudge", "planted", refusedSetting},

	// Not seen from here, whoever else sets it.
	{"includeif.onbranch:x.path", "planted", refusedSetting},
	{"includeif.gitdir:/x/.path", "theirs", refusedSetting},

	// The person names it as well, and then it is theirs; another value is not.
	{"filter.theirs.smudge", "theirs --smudge", ""},
	{"filter.theirs.smudge", "planted --smudge", refusedSetting},
	{"filter.theirs.clean", "theirs --clean", ""},
	{"core.sshcommand", "theirs", ""},

	// No command of this app runs these.
	{"alias.status", "!planted", ""},
	{"core.editor", "planted", ""},
	{"core.pager", "planted", ""},
	{"diff.external", "planted", ""},
	{"merge.any.driver", "planted", ""},
	{"gpg.program", "planted", ""},
}

// theirSettings are the person's own.
var theirSettings = map[gitSetting]bool{
	{"filter.theirs.smudge", "theirs --smudge"}:  true,
	{"filter.theirs.clean", "theirs --clean"}:    true,
	{"core.sshcommand", "theirs"}:                true,
	{"remote.theirs.url", "https://example.com"}: true,
	{"includeif.gitdir:/x/.path", "theirs"}:      true,
}

func TestWhatTheSettingsOfARepositoryMayName(t *testing.T) {
	remote := gitSetting{"remote.origin.url", "https://example.com"}
	for _, s := range judgedSettings {
		options, err := judgeGitSettings([]gitSetting{remote, {s.key, s.value}},
			func() (map[gitSetting]bool, error) { return theirSettings, nil })
		got := strings.Join(options, " ")
		for i, word := range options {
			if (i%2 == 0) != (word == "-c") {
				t.Errorf("%s = %q gives the options %q, want each after a -c", s.key, s.value, options)
			}
		}
		got = strings.TrimPrefix(strings.ReplaceAll(" "+got, " -c ", " "), " ")
		if err != nil {
			got = refusedSetting
			if rule := worktreePolicyRuleOf(err); rule != ruleRepositorySettings {
				t.Errorf("%s = %q: %v, want the rule %s", s.key, s.value, err, ruleRepositorySettings)
			}
			// A value can hold a password.
			if text := err.Error(); !strings.Contains(text, s.key) || strings.Contains(text, s.value) {
				t.Errorf("%s = %q is refused with %q, want the name and not the value", s.key, s.value, text)
			}
		}
		if got != s.want {
			t.Errorf("%s = %q: %q, want %q", s.key, s.value, got, s.want)
		}
	}

	cannot := errors.New("no")
	if _, err := judgeGitSettings([]gitSetting{{"filter.any.clean", "planted"}},
		func() (map[gitSetting]bool, error) { return nil, cannot }); !errors.Is(err, cannot) {
		t.Errorf("with the person's settings unread: %v, want that error", err)
	}
}

// git is asked for the settings only when the text of the file can hold one that counts.
// However a setting is written, git reads the same.
func TestAFileThatNamesAProgramIsAlwaysLookedAt(t *testing.T) {
	type written struct {
		text string
		gitSetting
	}
	var all []written
	for _, s := range judgedSettings {
		if !namesUnknownProgram(gitSetting{s.key, s.value}) {
			continue
		}
		section, about, name := gitSetting{key: s.key}.parts()
		if about != "" {
			section += fmt.Sprintf(" %q", about)
		}
		value := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s.value)
		all = append(all, written{fmt.Sprintf("[%s]\n\t%s = \"%s\"\n", section, name, value), gitSetting{s.key, s.value}})
	}
	for _, w := range []written{
		{"[FILTER \"any\"] SMUDGE=planted\n", gitSetting{"filter.any.smudge", "planted"}},
		{"[filter.any]\nprocess\n", gitSetting{"filter.any.process", ""}},
		{"[Core]\n\tSSHcommand = \\\nplanted\n", gitSetting{"core.sshcommand", "planted"}},
		{"[IncludeIf \"onbranch:x\"]\n\tpath = planted\n", gitSetting{"includeif.onbranch:x.path", "planted"}},
		{"[remotes]\n\torigin = one two\n", gitSetting{"remotes.origin", "one two"}},
		{"[remote \"\\-x\"]\n\turl = y\n", gitSetting{"remote.-x.url", "y"}},
		{"[remote.-x]\n\turl = y\n", gitSetting{"remote.-x.url", "y"}},
		{"[branch \"main\"]\n\tremote = \\\n  \"\"\"-x\"\n", gitSetting{"branch.main.remote", "-x"}},
		{"[extensions]\n\tpartialClone\t=\t\"\"-x\n", gitSetting{"extensions.partialclone", "-x"}},
	} {
		if !namesUnknownProgram(w.gitSetting) && w.value != "" {
			t.Errorf("%s = %q is not looked at", w.key, w.value)
		}
		all = append(all, w)
	}

	file := filepath.Join(t.TempDir(), "config")
	var text, want strings.Builder
	for _, w := range all {
		if !mayNameAProgram([]byte(w.text)) {
			t.Errorf("git would not be asked about %q", w.text)
		}
		text.WriteString(w.text)
		if want.WriteString(w.key); w.value != "" {
			want.WriteString("\n" + w.value)
		}
		want.WriteString("\x00")
	}
	if err := os.WriteFile(file, []byte(text.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	// git reads each of them as the setting that is named here.
	got, err := personsGit(t.TempDir(), "config", "--file", file, "--list", "-z")
	if err != nil {
		t.Fatal(err)
	}
	gotRecs, wantRecs := strings.Split(strings.TrimSuffix(got, "\x00"), "\x00"), strings.Split(strings.TrimSuffix(want.String(), "\x00"), "\x00")
	if len(gotRecs) != len(wantRecs) {
		t.Fatalf("git lists %d settings, want %d", len(gotRecs), len(wantRecs))
	}
	for i := range wantRecs {
		if gotRecs[i] != wantRecs[i] {
			t.Errorf("git reads %q as %q, want %q", all[i].text, gotRecs[i], wantRecs[i])
		}
	}

	for _, plain := range []string{"", "[core]\n\trepositoryformatversion = 0\n\tfilemode = false\n\tbare = false\n\tlogallrefupdates = true\n\tsymlinks = false\n\tignorecase = true\n" +
		"[remote \"origin\"]\n\turl = https://github.com/some-one/some-thing.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n" +
		"[branch \"feature/some-thing\"]\n\tremote = origin\n\tmerge = refs/heads/feature/some-thing\n[user]\n\tname = Some One\n"} {
		if mayNameAProgram([]byte(plain)) {
			t.Errorf("git is asked about an ordinary file: %q", plain)
		}
	}
}
