package main

// Tests for the idle limit every session manager shares (session_lifetime.go).
// The stop flag on the ended frame is tested beside each process-backed
// manager.

import (
	"io"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

const testIdleLimit = 6 * time.Hour

func (l *sessionLifetime) setIdle(d time.Duration) {
	at := time.Now().Add(-d)
	l.lastActivity.Store(&at)
}

// exitWhenStopped plays the exit watcher of a hand-built session: its process
// exits as soon as End asks it to.
func exitWhenStopped(t *testing.T, l *sessionLifetime, processExited chan struct{}) {
	t.Helper()
	testOver := make(chan struct{})
	t.Cleanup(func() { close(testOver) })
	go func() {
		for !l.stopRequested() {
			select {
			case <-testOver:
				return
			case <-time.After(time.Millisecond):
			}
		}
		close(processExited)
	}()
}

type idleManagerCase struct {
	name string
	// add registers one session started at startedAt, and returns its
	// lifetime, its manager's cleanup scan and whether the scan ended it.
	add func(t *testing.T, startedAt time.Time) (l *sessionLifetime, scan func(time.Duration), ended func() bool)
}

func idleManagerCases() []idleManagerCase {
	return []idleManagerCase{
		{"claude native", func(t *testing.T, startedAt time.Time) (*sessionLifetime, func(time.Duration), func() bool) {
			m := NewClaudeNativeManager(nil)
			s := &ClaudeNativeSession{ID: "s", status: "running", StartedAt: startedAt, Stdin: nopWriteCloser{},
				processExited: make(chan struct{}), done: make(chan struct{})}
			m.sessions["s"] = s
			exitWhenStopped(t, &s.sessionLifetime, s.processExited)
			return &s.sessionLifetime, m.endStaleSessions, s.stopRequested
		}},
		{"codex app-server", func(t *testing.T, startedAt time.Time) (*sessionLifetime, func(time.Duration), func() bool) {
			m := NewCodexAppServerManager(nil)
			s := &CodexAppServerSession{ID: "s", status: "running", StartedAt: startedAt, Stdin: nopWriteCloser{},
				processExited: make(chan struct{}), done: make(chan struct{})}
			m.sessions["s"] = s
			exitWhenStopped(t, &s.sessionLifetime, s.processExited)
			return &s.sessionLifetime, m.endStaleSessions, s.stopRequested
		}},
		{"acp family", func(t *testing.T, startedAt time.Time) (*sessionLifetime, func(time.Duration), func() bool) {
			m := NewGrokACPManager(nil)
			s := &ACPSession{ID: "s", status: "running", StartedAt: startedAt, Stdin: nopWriteCloser{},
				processExited: make(chan struct{}), done: make(chan struct{})}
			m.sessions["s"] = s
			exitWhenStopped(t, &s.sessionLifetime, s.processExited)
			return &s.sessionLifetime, m.endStaleSessions, s.stopRequested
		}},
		{"generic session", func(t *testing.T, startedAt time.Time) (*sessionLifetime, func(time.Duration), func() bool) {
			sm := NewSessionManager(nil)
			s := &CLISession{ID: "s", Status: "running", StartedAt: startedAt, Process: &exec.Cmd{},
				processExited: make(chan struct{}), done: make(chan struct{})}
			sm.sessions["s"] = s
			exitWhenStopped(t, &s.sessionLifetime, s.processExited)
			return &s.sessionLifetime, sm.endStaleSessions, s.stopRequested
		}},
		{"antigravity native", func(_ *testing.T, startedAt time.Time) (*sessionLifetime, func(time.Duration), func() bool) {
			m := NewAntigravityNativeManager(nil)
			s := &AntigravityNativeSession{ID: "s", status: "idle", StartedAt: startedAt}
			m.sessions["s"] = s
			return &s.sessionLifetime, m.endStaleSessions, func() bool { return m.Get("s") == nil }
		}},
		{"opencode native", func(_ *testing.T, startedAt time.Time) (*sessionLifetime, func(time.Duration), func() bool) {
			m := NewOpenCodeNativeManager()
			s := &OpenCodeNativeSession{ID: "s", status: "idle", StartedAt: startedAt}
			m.sessions["s"] = s
			return &s.sessionLifetime, m.endStaleSessions, func() bool { return m.Get("s") == nil }
		}},
		{"one-shot native", func(_ *testing.T, startedAt time.Time) (*sessionLifetime, func(time.Duration), func() bool) {
			m := newOneShotNativeManager(museCodeNativeSpec)
			s := &oneShotNativeSession{ID: "s", status: "idle", StartedAt: startedAt}
			m.sessions["s"] = s
			return &s.sessionLifetime, m.endStaleSessions, func() bool { return m.Get("s") == nil }
		}},
	}
}

func TestIdleLimit_EveryManager(t *testing.T) {
	for _, mc := range idleManagerCases() {
		for _, tc := range []struct {
			name    string
			prepare func(*sessionLifetime)
			want    bool
		}{
			{"used 1 minute ago is kept", func(l *sessionLifetime) { l.setIdle(time.Minute) }, false},
			{"last used 7 hours ago is ended", func(l *sessionLifetime) { l.setIdle(7 * time.Hour) }, true},
			{"no recorded activity counts from the start", func(*sessionLifetime) {}, true},
		} {
			t.Run(mc.name+"/"+tc.name, func(t *testing.T) {
				l, scan, ended := mc.add(t, time.Now().Add(-7*time.Hour))
				tc.prepare(l)
				scan(testIdleLimit)
				if got := ended(); got != tc.want {
					t.Errorf("ended = %v, want %v", got, tc.want)
				}
				// Every End records the stop, so output that arrives late
				// cannot postpone the retry of an unconfirmed one.
				if got := l.stopRequested(); got != tc.want {
					t.Errorf("stop requested = %v, want %v", got, tc.want)
				}
			})
		}
	}
}

// An open turn is no exemption: one that is silent for the whole limit (here,
// one waiting for an approval) would otherwise leak.
func TestIdleLimit_EndsATurnSilentForTheWholeLimit(t *testing.T) {
	m := NewClaudeNativeManager(nil)
	s := &ClaudeNativeSession{ID: "s", status: "running", StartedAt: time.Now().Add(-8 * time.Hour),
		Stdin: nopWriteCloser{}, processExited: make(chan struct{}), done: make(chan struct{})}
	m.sessions["s"] = s
	if err := m.Send("s", "go"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	s.pendingApprovals.Add(1)
	s.setIdle(7 * time.Hour)
	exitWhenStopped(t, &s.sessionLifetime, s.processExited)

	m.endStaleSessions(testIdleLimit)

	if !s.stopRequested() {
		t.Error("a turn silent for 7 hours was kept")
	}
}

// Ending one session takes time. Whatever happens to the OTHER idle session
// meanwhile must be seen before that one is ended too.
func TestEndIdleSessions_ChecksAgainJustBeforeEachEnd(t *testing.T) {
	describe := func(s *ClaudeNativeSession) (time.Time, int) { return s.StartedAt, 0 }
	idle := func() *ClaudeNativeSession {
		return &ClaudeNativeSession{StartedAt: time.Now().Add(-7 * time.Hour)}
	}
	for _, tc := range []struct {
		name      string
		meanwhile func(mu *sync.RWMutex, sessions map[string]*ClaudeNativeSession, other string)
	}{
		{"a turn arrived", func(_ *sync.RWMutex, sessions map[string]*ClaudeNativeSession, other string) {
			sessions[other].noteActivity()
		}},
		{"the ID was re-taken", func(mu *sync.RWMutex, sessions map[string]*ClaudeNativeSession, other string) {
			mu.Lock()
			defer mu.Unlock()
			sessions[other] = idle()
		}},
		{"the session is gone", func(mu *sync.RWMutex, sessions map[string]*ClaudeNativeSession, other string) {
			mu.Lock()
			defer mu.Unlock()
			delete(sessions, other)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.RWMutex
			sessions := map[string]*ClaudeNativeSession{"a": idle(), "b": idle()}
			var ended []string
			endIdleSessions(&mu, sessions, testIdleLimit, describe, func(id string, _ *ClaudeNativeSession, _ time.Duration) {
				ended = append(ended, id)
				tc.meanwhile(&mu, sessions, map[string]string{"a": "b", "b": "a"}[id])
			})
			if len(ended) != 1 {
				t.Errorf("ended %v, want only the first one", ended)
			}
		})
	}
}

func TestSessionLifetime_IgnoresActivityAfterAStopRequest(t *testing.T) {
	var l sessionLifetime
	l.setIdle(7 * time.Hour)
	l.requestStop()
	l.noteActivity()
	l.noteOutput(`{"type":"assistant"}`)
	if got := l.idleFor(time.Now()); got < testIdleLimit {
		t.Errorf("idle for %v: a session being stopped postponed its own cleanup", got)
	}
}

func TestIsIdleSessionFrame(t *testing.T) {
	for line, want := range map[string]bool{
		`{"type":"keep_alive"}`: true,
		`{"jsonrpc":"2.0","method":"account/rateLimits/updated","params":{}}`:                   true,
		`{"method":"remoteControl/status/changed","params":{},"emittedAtMs":1}`:                 true,
		`{"jsonrpc":"2.0","method":"usage/changed","params":{}}`:                                true,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"keep_alive"}]}}`:      false,
		`{"type":"assistant","message":{"content":"{\"type\":\"keep_alive\"}"}}`:                false,
		`{"method":"item/started","params":{"item":{"type":"keep_alive","m":"usage/changed"}}}`: false,
		`{"type":"result","subtype":"success"}`:                                                 false,
		`waiting for keep_alive`:                                                                false,
		``:                                                                                      false,
	} {
		if got := isIdleSessionFrame(line); got != want {
			t.Errorf("isIdleSessionFrame(%s) = %v, want %v", line, got, want)
		}
	}
}

// A shell command may report its progress on stderr only, and PowerShell's
// CLIXML noise is filtered before it counts.
func TestGenericSession_OutputThatCountsAsActivity(t *testing.T) {
	for _, tc := range []struct {
		name, stdout, stderr string
		wantActive           bool
	}{
		{"stdout line", "building\n", "", true},
		{"stderr line", "", "10% done\n", true},
		{"filtered CLIXML", "", "#< CLIXML\n<Objs Version=\"1.1\"></Objs>\n", false},
		{"idle frame", "{\"type\":\"keep_alive\"}\n", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm := NewSessionManager(nil)
			s := &CLISession{ID: "s", Command: "sh", Status: "running", Stdin: nopWriteCloser{},
				Stdout:     io.NopCloser(strings.NewReader(tc.stdout)),
				Stderr:     io.NopCloser(strings.NewReader(tc.stderr)),
				done:       make(chan struct{}),
				streamDone: make(chan struct{})}
			s.setIdle(7 * time.Hour)
			sm.readOutputStream(s, func(resultMsg) {})
			if active := s.idleFor(time.Time{}) < testIdleLimit; active != tc.wantActive {
				t.Errorf("active = %v, want %v", active, tc.wantActive)
			}
		})
	}
}

// The JSON-RPC managers count a frame they send and a frame the child prints.
func TestJSONRPCSessions_FramesThatCountAsActivity(t *testing.T) {
	const (
		request = `{"jsonrpc":"2.0","id":1,"method":"mock/request"}`
		answer  = `{"jsonrpc":"2.0","id":1,"result":{}}`
	)
	drop := func(resultMsg) {}
	for _, mgr := range []struct {
		name string
		// add registers a session whose child prints stdout, and returns its
		// lifetime, its reader and its sender.
		add       func(stdout string) (l *sessionLifetime, read func(), send func() error)
		idleFrame string
	}{
		{"codex app-server", func(stdout string) (*sessionLifetime, func(), func() error) {
			m := NewCodexAppServerManager(nil)
			s := &CodexAppServerSession{ID: "s", status: "running", Stdin: nopWriteCloser{},
				Stdout: io.NopCloser(strings.NewReader(stdout)), Stderr: io.NopCloser(strings.NewReader("")),
				done: make(chan struct{}), streamDone: make(chan struct{})}
			m.sessions["s"] = s
			return &s.sessionLifetime, func() { m.readStream(s, drop) }, func() error { return m.Send("s", request) }
		}, `{"method":"remoteControl/status/changed","params":{}}`},
		{"acp family", func(stdout string) (*sessionLifetime, func(), func() error) {
			m := NewGrokACPManager(nil)
			s := &ACPSession{ID: "s", status: "running", Stdin: nopWriteCloser{},
				Stdout: io.NopCloser(strings.NewReader(stdout)), Stderr: io.NopCloser(strings.NewReader("")),
				done: make(chan struct{}), streamDone: make(chan struct{}), firstFrame: make(chan struct{})}
			m.sessions["s"] = s
			return &s.sessionLifetime, func() { m.readStream(s, drop) }, func() error { return m.Send("s", request) }
		}, `{"jsonrpc":"2.0","method":"usage/changed","params":{}}`},
	} {
		for _, tc := range []struct {
			name, stdout string
			send, want   bool
		}{
			{"frame sent", "", true, true},
			{"frame printed", answer + "\n", false, true},
			{"idle frame printed", mgr.idleFrame + "\n", false, false},
		} {
			t.Run(mgr.name+"/"+tc.name, func(t *testing.T) {
				l, read, send := mgr.add(tc.stdout)
				l.setIdle(7 * time.Hour)
				if tc.send {
					if err := send(); err != nil {
						t.Fatalf("Send: %v", err)
					}
				} else {
					read()
				}
				if got := l.idleFor(time.Time{}) < testIdleLimit; got != tc.want {
					t.Errorf("counted as activity = %v, want %v", got, tc.want)
				}
			})
		}
	}
}

func TestGenericSession_InputCountsAsActivity(t *testing.T) {
	sm := NewSessionManager(nil)
	s := &CLISession{ID: "s", Command: "sh", Status: "running", Stdin: nopWriteCloser{}}
	s.setIdle(7 * time.Hour)
	sm.sessions["s"] = s
	if err := sm.SendInput("s", "ls"); err != nil {
		t.Fatalf("SendInput: %v", err)
	}
	if s.idleFor(time.Time{}) >= testIdleLimit {
		t.Error("accepted input did not count as activity")
	}
}

// The one-process-per-turn managers count a turn starting and each child
// starting or ending.
func TestOneShotSessions_TurnStepsCountAsActivity(t *testing.T) {
	ag, oc, one := &AntigravityNativeSession{}, &OpenCodeNativeSession{}, &oneShotNativeSession{}
	for _, s := range []struct {
		name  string
		l     *sessionLifetime
		steps map[string]func()
	}{
		{"antigravity", &ag.sessionLifetime, map[string]func(){
			"turn": func() { ag.beginTurn() }, "child started": func() { ag.setActiveProcess(nil, nil) }, "child ended": ag.clearActiveProcess}},
		{"opencode", &oc.sessionLifetime, map[string]func(){
			"turn": func() { oc.beginTurn() }, "child started": func() { oc.setActiveProcess(nil, nil) }, "child ended": oc.clearActiveProcess}},
		{"one-shot", &one.sessionLifetime, map[string]func(){
			"turn": func() { one.beginTurn() }, "child started": func() { one.setActiveProcess(nil, nil) }, "child ended": one.clearActiveProcess}},
	} {
		for step, run := range s.steps {
			s.l.setIdle(7 * time.Hour)
			run()
			if s.l.idleFor(time.Time{}) >= testIdleLimit {
				t.Errorf("%s: %s did not count as activity", s.name, step)
			}
		}
	}
}
