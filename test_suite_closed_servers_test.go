// File: test_suite_closed_servers_test.go
// -----------------------------------------------------------------------------
// No test reaches a real server. The app has addresses built in: its own service, the
// releases, the sign-in, and the usage pages of the coding agents. TestMain points them
// at a server that is not there before any test runs, and refuses every other connection
// that leaves this computer. A test that needs a server starts its own.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// closedServer is an address on this computer where nothing listens.
const closedServer = "127.0.0.1:1"

var errNoRealServer = errors.New("a test reaches no real server")

// closeRealServers leaves no built-in address of a real server in this process.
func closeRealServers() {
	EnvAPIEndpoint = "http://" + closedServer + "/terminal"
	claudeUsageProbeEndpoint = "http://" + closedServer + "/api/oauth/usage"
	antigravityCodeAssistEndpoint = "http://" + closedServer + "/v1internal:retrieveUserQuotaSummary"
	antigravityUserinfoEndpoint = "http://" + closedServer + "/oauth2/v3/userinfo"
	grokBillingLiveURL = "http://" + closedServer + "/v1/billing?format=credits"

	// Every client without a transport of its own uses this one, and so do the libraries
	// for Cloud Storage and WhatsApp, which copy it.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == closedServer || !onThisComputer(address) {
			return nil, fmt.Errorf("%w (%s)", errNoRealServer, address)
		}
		return dial(ctx, network, address)
	}
	http.DefaultTransport = transport
}

func onThisComputer(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

func TestNoRealServerIsLeftInATest(t *testing.T) {
	for _, env := range []string{"TERMINAL_SERVICE_URL", claudeUsageProbeEndpointEnv, antigravityCodeAssistURLEnv, antigravityUserinfoURLEnv} {
		t.Setenv(env, "")
	}
	for name, address := range map[string]string{
		"registration": getRegistrationURL(),
		"web pull":     webPullBaseURL(),
		"Claude usage": claudeUsageProbeURL(),
		"Antigravity":  antigravityPinnedURL(antigravityCodeAssistURLEnv, antigravityCodeAssistEndpoint),
		"its account":  antigravityPinnedURL(antigravityUserinfoURLEnv, antigravityUserinfoEndpoint),
		"Grok usage":   grokBillingLiveURL,
	} {
		if u, err := url.Parse(address); err != nil || u.Host != closedServer {
			t.Errorf("%s goes to %s", name, address)
		}
	}
	for name, client := range map[string]*http.Client{
		"registration": registrationClient, "sign-in": authHTTPClient, "releases": updateHTTPClient,
		"downloads": updateDownloadClient, "attestations": attestationVerifyClient,
		"WhatsApp media": whatsAppMediaPutClient, "the default": http.DefaultClient,
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://server.invalid/", nil)
		mustDo(t, err)
		resp, err := client.Do(req)
		cancel()
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, errNoRealServer) {
			t.Errorf("the client of %s can leave this computer: %v", name, err)
		}
	}
}

// A client with a transport of its own is not stopped by the one that closeRealServers
// puts in place, so its address has to be closed there.
func TestEveryTransportOfItsOwnIsKnown(t *testing.T) {
	known := map[string]string{
		"claudeUsageProbeClient":      "claudeUsageProbeEndpoint",
		"antigravityCodeAssistClient": "antigravityCodeAssistEndpoint and antigravityUserinfoEndpoint",
		"grokBillingLiveClient":       "grokBillingLiveURL",
		"antigravityLoopbackClient":   "asks the program on this computer only",
	}
	files, err := filepath.Glob("*.go")
	mustDo(t, err)
	seen := map[string]bool{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		mustDo(t, err)
		for _, decl := range parsed.Decls {
			for name, body := range namedBodies(decl) {
				ast.Inspect(body, func(n ast.Node) bool {
					lit, ok := n.(*ast.CompositeLit)
					if !ok {
						return true
					}
					if kind, ok := lit.Type.(*ast.SelectorExpr); ok && kind.Sel.Name == "Transport" {
						if seen[name] = true; known[name] == "" {
							t.Errorf("%s: %s has a transport of its own: where does closeRealServers close its address?", file, name)
						}
					}
					return true
				})
			}
		}
	}
	for name := range known {
		if !seen[name] {
			t.Errorf("%s has no transport of its own any more", name)
		}
	}
}
