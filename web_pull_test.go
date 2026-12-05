package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	testPullGrant  = "0123456789abcdef0123456789abcdef"
	testPullAgent  = "agent-1"
	testPullSecret = "secret"
	testPullBody   = `{"files":["src/a.js"]}`
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestWebPullSignatureVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/web_pull_signature_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Vectors []struct {
			Name, AgentID, Secret, GrantID, Object, SignedBody, SignedMessage, Signature string
			Timestamp                                                                    int64
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Vectors) == 0 {
		t.Fatal("no vectors")
	}
	for _, v := range file.Vectors {
		body := buildWebPullSignedBody(v.GrantID, v.Object)
		if string(body) != v.SignedBody {
			t.Errorf("%s: signed body %q, want %q", v.Name, body, v.SignedBody)
		}
		msg := buildDeviceBodySignedMessage(v.AgentID, v.Timestamp, body)
		if msg != v.SignedMessage {
			t.Errorf("%s: canonical %q, want %q", v.Name, msg, v.SignedMessage)
		}
		if sig := generateHMAC(msg, v.Secret); sig != v.Signature {
			t.Errorf("%s: signature %s, want %s", v.Name, sig, v.Signature)
		}
	}
}

func TestWebPullNameAndGrantShapes(t *testing.T) {
	if !isWebPullGrantID(testPullGrant) {
		t.Error("a 32-hex id was refused")
	}
	for _, id := range []string{"", strings.ToUpper(testPullGrant), testPullGrant[1:], testPullGrant + "0", "../x"} {
		if isWebPullGrantID(id) {
			t.Errorf("grant id %q was accepted", id)
		}
	}
	for _, name := range []string{"worklist.json", "a", "design-doc_2.md"} {
		if !isWebPullObjectName(name) {
			t.Errorf("name %q was refused", name)
		}
	}
	for _, name := range []string{"", ".", "..", ".hidden", "a/b", `a\b`, "a..b", "UPPER.json", "a b", strings.Repeat("x", 65)} {
		if isWebPullObjectName(name) {
			t.Errorf("name %q was accepted", name)
		}
	}
}

// pullServer answers like terminal-service: it verifies the signature the way
// the route does and serves the object with its hash.
func pullServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "/device/" + testPullAgent + "/pull/" + testPullGrant + "/worklist.json"
		if r.Method != http.MethodGet || r.URL.Path != want {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		ts, err := strconv.ParseInt(r.Header.Get(whatsAppSyncHeaderTS), 10, 64)
		if err != nil {
			t.Errorf("no timestamp header")
		}
		msg := buildDeviceBodySignedMessage(testPullAgent, ts, buildWebPullSignedBody(testPullGrant, "worklist.json"))
		if r.Header.Get(whatsAppSyncHeaderSig) != generateHMAC(msg, testPullSecret) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func pullDeps(baseURL string) webPullDeps {
	return webPullDeps{
		credentials: func() (string, string, error) { return testPullAgent, testPullSecret, nil },
		baseURL:     func() string { return baseURL },
		client:      &http.Client{Timeout: 5 * time.Second},
		now:         time.Now,
	}
}

func runPull(t *testing.T, deps webPullDeps, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runWebPullCommand(args, &stdout, &stderr, deps)
	return code, stdout.String(), stderr.String()
}

func TestWebPullPrintsTheObjectAndNothingElse(t *testing.T) {
	srv := pullServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(webPullHashHeader, sha256Hex([]byte(testPullBody)))
		_, _ = w.Write([]byte(testPullBody))
	})
	code, stdout, stderr := runPull(t, pullDeps(srv.URL), testPullGrant, "worklist.json")
	if code != webPullExitOK || stdout != testPullBody || stderr != "" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestWebPullSignsWithTheConfiguredSecret(t *testing.T) {
	srv := pullServer(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("a wrongly signed request reached the handler")
	})
	deps := pullDeps(srv.URL)
	deps.credentials = func() (string, string, error) { return testPullAgent, "another-secret", nil }
	code, stdout, _ := runPull(t, deps, testPullGrant, "worklist.json")
	if code != webPullExitSignature || stdout != "" {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
}

func TestWebPullRefusalsPrintNothing(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   int
	}{
		{"not found", http.StatusNotFound, webPullExitNotFound},
		{"unavailable", http.StatusServiceUnavailable, webPullExitUnavailable},
		{"rate limited", http.StatusTooManyRequests, webPullExitUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := pullServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"code":"X","secretish":"do not print"}`))
			})
			code, stdout, stderr := runPull(t, pullDeps(srv.URL), testPullGrant, "worklist.json")
			if code != tc.want || stdout != "" {
				t.Fatalf("code=%d stdout=%q", code, stdout)
			}
			if strings.Contains(stderr, "do not print") {
				t.Fatalf("the response body was echoed: %q", stderr)
			}
		})
	}
}

func TestWebPullRefusesAnObjectThatDoesNotMatchItsHash(t *testing.T) {
	for name, hash := range map[string]string{
		"wrong hash": sha256Hex([]byte("something else")),
		"no hash":    "",
	} {
		t.Run(name, func(t *testing.T) {
			srv := pullServer(t, func(w http.ResponseWriter, _ *http.Request) {
				if hash != "" {
					w.Header().Set(webPullHashHeader, hash)
				}
				_, _ = w.Write([]byte(testPullBody))
			})
			code, stdout, _ := runPull(t, pullDeps(srv.URL), testPullGrant, "worklist.json")
			if code != webPullExitIntegrity || stdout != "" {
				t.Fatalf("code=%d stdout=%q", code, stdout)
			}
		})
	}
}

func TestWebPullNeverFollowsARedirect(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the redirect was followed, signature %q", r.Header.Get(whatsAppSyncHeaderSig))
	}))
	defer other.Close()
	srv := pullServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/elsewhere", http.StatusFound)
	})
	code, stdout, _ := runPull(t, pullDeps(srv.URL), testPullGrant, "worklist.json")
	if code != webPullExitUnavailable || stdout != "" {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
}

func TestWebPullUsageAndRegistration(t *testing.T) {
	called := false
	deps := pullDeps("http://127.0.0.1:1")
	deps.credentials = func() (string, string, error) { called = true; return "", "", nil }
	for _, args := range [][]string{{}, {testPullGrant}, {testPullGrant, "a", "b"}, {"nope", "worklist.json"}, {testPullGrant, "../secret"}} {
		if code, stdout, _ := runPull(t, deps, args...); code != webPullExitUsage || stdout != "" {
			t.Errorf("args %v: code=%d stdout=%q", args, code, stdout)
		}
	}
	if called {
		t.Error("a malformed request read the credentials")
	}
	if code, _, _ := runPull(t, deps, testPullGrant, "worklist.json"); code != webPullExitUnregistered {
		t.Errorf("an unregistered computer exited %d", code)
	}
}

func TestWebPullShimScripts(t *testing.T) {
	unix := webPullShimScripts("linux", "/opt/AI Expedite/it's/agent")
	if len(unix) != 1 {
		t.Fatalf("unix launchers: %v", unix)
	}
	if got, want := string(unix["aiexpedite"]), "#!/bin/sh\nexec '/opt/AI Expedite/it'\\''s/agent' \"$@\"\n"; got != want {
		t.Errorf("unix launcher %q, want %q", got, want)
	}
	win := webPullShimScripts("windows", `C:\Users\A B\App\100%\agent.exe`)
	if got, want := string(win["aiexpedite.cmd"]), "@echo off\r\n\"C:\\Users\\A B\\App\\100%%\\agent.exe\" %*\r\n"; got != want {
		t.Errorf("cmd launcher %q, want %q", got, want)
	}
	if got, want := string(win["aiexpedite"]), "#!/bin/sh\nexec 'C:/Users/A B/App/100%/agent.exe' \"$@\"\n"; got != want {
		t.Errorf("bash launcher %q, want %q", got, want)
	}
}

func TestInstallWebPullShim(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cli")
	if !installWebPullShim("linux", "/opt/agent-v1", dir) {
		t.Fatal("install failed")
	}
	first, err := os.ReadFile(filepath.Join(dir, "aiexpedite"))
	if err != nil || !strings.Contains(string(first), "/opt/agent-v1") {
		t.Fatalf("launcher %q, err %v", first, err)
	}
	// The binary moved (an update): the launcher follows it.
	if !installWebPullShim("linux", "/opt/agent-v2", dir) {
		t.Fatal("reinstall failed")
	}
	second, _ := os.ReadFile(filepath.Join(dir, "aiexpedite"))
	if !strings.Contains(string(second), "/opt/agent-v2") {
		t.Fatalf("launcher was not rewritten: %q", second)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("the launcher folder holds %d entries", len(entries))
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			t.Fatalf("%s is a link", entry.Name())
		}
	}
	for _, bad := range []string{"", "/opt/a\"b", "/opt/a\nb"} {
		if installWebPullShim("linux", bad, filepath.Join(t.TempDir(), "x")) {
			t.Errorf("path %q was installed", bad)
		}
	}
}

func TestWithWebPullShimFirst(t *testing.T) {
	if got := withWebPullShimFirst("/usr/bin:/cli:/bin", ":", "/cli", false); got != "/cli:/usr/bin:/bin" {
		t.Errorf("unix: %q", got)
	}
	if got := withWebPullShimFirst(`C:\Windows;c:\APP\cli\;C:\x`, ";", `C:\App\cli`, true); got != `C:\App\cli;C:\Windows;C:\x` {
		t.Errorf("windows: %q", got)
	}
	if got := withWebPullShimFirst("/usr/bin", ":", "", false); got != "/usr/bin" {
		t.Errorf("no folder: %q", got)
	}
}

func TestWebPullCapabilityFollowsTheLauncher(t *testing.T) {
	previous := webPullShimInstalled.Load()
	defer webPullShimInstalled.Store(previous)

	webPullShimInstalled.Store(false)
	if currentWebPullCapability() != nil {
		t.Error("web pull was reported with no launcher")
	}
	webPullShimInstalled.Store(true)
	capability := currentWebPullCapability()
	if capability == nil || !capability.Supported || capability.Protocol != webPullProtocol {
		t.Fatalf("capability %+v", capability)
	}
	encoded, _ := json.Marshal(capabilitiesInfo{WebPull: capability})
	if !strings.Contains(string(encoded), `"webPull":{"supported":true,"protocol":1}`) {
		t.Errorf("wire shape: %s", encoded)
	}
}

// The endpoint is resolved without a word on stdout: a pull's stdout is the
// object. (getRegistrationURL prints its warning there.)
func TestWebPullBaseURLIsSilentAndKeepsTheOverrideRule(t *testing.T) {
	realStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	t.Setenv("TERMINAL_SERVICE_URL", "http://evil.example.com")
	refused := webPullBaseURL()
	t.Setenv("TERMINAL_SERVICE_URL", "https://dev.example.com/terminal")
	accepted := webPullBaseURL()
	t.Setenv("TERMINAL_SERVICE_URL", "")
	unset := webPullBaseURL()
	_ = w.Close()
	os.Stdout = realStdout
	var printed bytes.Buffer
	_, _ = printed.ReadFrom(r)

	if printed.Len() != 0 {
		t.Errorf("stdout received %q", printed.String())
	}
	if refused != EnvAPIEndpoint || unset != EnvAPIEndpoint {
		t.Errorf("refused=%q unset=%q, want %q", refused, unset, EnvAPIEndpoint)
	}
	if accepted != "https://dev.example.com/terminal" {
		t.Errorf("accepted=%q", accepted)
	}
	if deps := defaultWebPullDeps(); deps.baseURL() != EnvAPIEndpoint {
		t.Errorf("default deps resolved %q", deps.baseURL())
	}
}
