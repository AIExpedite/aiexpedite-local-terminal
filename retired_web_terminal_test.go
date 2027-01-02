package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Only what this app itself once started is ended, and only its own channel's.
func TestWhatIsARetiredWebTerminal(t *testing.T) {
	for _, tc := range []struct {
		line string
		want bool
	}{
		{"ttyd -p 7681 -i 127.0.0.1 tmux attach -t =agent", true},
		{"ttyd -p 7681 -i 127.0.0.1 tmux attach -t agent", true},
		{"/opt/homebrew/bin/ttyd -p 7681 -i 127.0.0.1 /bin/zsh", true},
		{"ttyd -p 7681 -i 127.0.0.1 powershell", true},
		{"ttyd -p 7691 -i 127.0.0.1 tmux attach -t =agent-dev", false},
		{"ttyd -p 7681 -i 127.0.0.1 tmux attach -t =mine", false},
		{"ttyd -p 7681 -i 127.0.0.1 tmux new -A", false},
		{"ttyd -p 7681 -i 127.0.0.1", false},
		{"ttyd -p 8080 -i 127.0.0.1 bash", false},
		{"ttyd -p 7681 -W bash", false},
		{"ttyd -W -p 7681 -i 127.0.0.1 bash", false},
		{"ttyd bash", false},
		{"ttyd", false},
		{"", false},
	} {
		if got := isRetiredWebTerminal("prod", strings.Fields(tc.line)); got != tc.want {
			t.Errorf("%q = %v, want %v", tc.line, got, tc.want)
		}
	}
	if isRetiredWebTerminal("canary", strings.Fields("ttyd -p 7681 -i 127.0.0.1 bash")) {
		t.Error("a channel that had none ends one")
	}
}

// The real thing: three processes, of which one is the app's ttyd.
func TestEndRetiredWebTerminal(t *testing.T) {
	// A channel of the test's own. This computer may run the app, at any version.
	channel, port := EnvName, strconv.Itoa(os.Getpid())
	t.Cleanup(func() {
		EnvName = channel
		delete(retiredWebTerminals, "test")
	})
	EnvName = "test"
	retiredWebTerminals["test"] = struct{ port, tmuxSession string }{port, "agent-test"}

	ttyd := filepath.Join(t.TempDir(), "ttyd")
	if runtime.GOOS == "windows" {
		ttyd += ".exe"
	}
	if err := copyTestBinary(os.Args[0], ttyd); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(filepath.Dir(ttyd), "other"+filepath.Ext(ttyd))
	if err := os.Link(ttyd, other); err != nil {
		t.Fatal(err)
	}
	start := func(program, session string) <-chan struct{} {
		cmd := exec.Command(program, "-p", port, "-i", "127.0.0.1", "tmux", "attach", "-t", session)
		cmd.Env = setEnvVar(os.Environ(), mockCLIEnvVar, "stdin-deaf-hang")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		gone := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(gone)
		}()
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			<-gone
		})
		return gone
	}
	ours := start(ttyd, "=agent-test")
	others := map[string]<-chan struct{}{
		"the person's ttyd": start(ttyd, "=mine"),
		"another program":   start(other, "=agent-test"),
	}

	said := captureStdout(t, endRetiredWebTerminal)
	select {
	case <-ours:
	case <-time.After(30 * time.Second):
		t.Errorf("the app's ttyd still runs; it said %q", said)
	}
	for what, gone := range others {
		select {
		case <-gone:
			t.Errorf("%s was ended; it said %q", what, said)
		default:
		}
	}
	if strings.Count(said, "Ended") != 1 {
		t.Errorf("it said %q", said)
	}
}
