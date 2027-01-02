// File: retired_web_terminal.go
// -----------------------------------------------------------------------------
// Earlier versions of this app started ttyd, a terminal in the browser, on a local
// port. This one does not, and ends a ttyd that such a version did not live to end: it
// keeps listening until the computer restarts.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

// retiredWebTerminals is the port and the tmux session of each channel's ttyd. A channel
// ends only its own: another one's app may be an earlier version that still uses it.
var retiredWebTerminals = map[string]struct{ port, tmuxSession string }{
	"prod": {"7681", "agent"},
	"dev":  {"7691", "agent-dev"},
	"stg":  {"7701", "agent-stg"},
	"beta": {"7711", "agent-beta"},
}

// isRetiredWebTerminal reports whether a ttyd with this command line is one that the
// channel's app started: these options in this order, then one shell or the channel's
// tmux session. Any other ttyd is the person's own.
func isRetiredWebTerminal(channel string, args []string) bool {
	was, ok := retiredWebTerminals[channel]
	if !ok || len(args) < 6 || !slices.Equal(args[1:5], []string{"-p", was.port, "-i", "127.0.0.1"}) {
		return false
	}
	shows := args[5:]
	return len(shows) == 1 || slices.Equal(shows, []string{"tmux", "attach", "-t", "=" + was.tmuxSession}) ||
		slices.Equal(shows, []string{"tmux", "attach", "-t", was.tmuxSession})
}

func endRetiredWebTerminal() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	processes, err := process.ProcessesWithContext(ctx)
	if err != nil {
		fmt.Printf("[web-terminal] Could not look for one that an earlier version left: %v\n", err)
		return
	}
	for _, p := range processes {
		name, err := p.NameWithContext(ctx)
		if err != nil || strings.TrimSuffix(strings.ToLower(name), ".exe") != "ttyd" {
			continue
		}
		if args, err := p.CmdlineSliceWithContext(ctx); err != nil || !isRetiredWebTerminal(EnvName, args) {
			continue
		}
		switch err := p.KillWithContext(ctx); {
		case err == nil:
			fmt.Printf("[web-terminal] Ended the one that an earlier version left (process %d)\n", p.Pid)
		case !errors.Is(err, os.ErrPermission): // another account's is for its own app to end
			fmt.Printf("[web-terminal] Could not end the one that an earlier version left (process %d): %v\n", p.Pid, err)
		}
	}
}
