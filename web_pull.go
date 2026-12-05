package main

// Web pull: this computer reads content from the web.
//
// Apart from terminal commands, the platform does not write content onto a
// person's computer. When a coding agent here needs something large (a work
// list, an index, a requirements or design document), the cloud stores it as a
// short-lived GRANT naming this computer, and the brief tells the agent to run
//
//	aiexpedite pull <grantId> <name>
//
// which prints the object to standard output. This file is that subcommand.
// It signs a GET to terminal-service with this computer's own device secret,
// the one every device route already checks. There is no key and no bearer
// URL: the grant id in a brief opens nothing from any other computer.
//
// The signature covers what is being read (buildWebPullSignedBody), so a
// signature made for one object opens only that object. Both sides are pinned
// to testdata/web_pull_signature_vectors.json (shared with terminal-service).
//
// Nothing is written to disk and nothing read is logged.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// webPullArg is the os.Args[1] subcommand that routes into the pull.
const webPullArg = "pull"

// webPullProtocol is reported as capabilities.webPull.protocol
// (shared-constants WEB_PULL_MIN_AGENT_PROTOCOL).
const webPullProtocol = 1

const (
	webPullHTTPTimeout = 90 * time.Second
	// webPullMaxBytes is the largest object a grant may hold (shared-constants
	// WEB_PULL_MAX_OBJECT_BYTES); one more byte than that is a refusal.
	webPullMaxBytes        = 32 * 1024 * 1024
	webPullSignedBodyStart = "web-pull:"
	webPullHashHeader      = "X-Web-Pull-Sha256"
)

// Exit codes of `pull`, so a brief (and a person) can tell the cases apart.
const (
	webPullExitOK           = 0
	webPullExitUsage        = 2
	webPullExitUnregistered = 3
	webPullExitNotFound     = 4
	webPullExitSignature    = 5
	webPullExitUnavailable  = 6
	webPullExitIntegrity    = 7
)

var (
	webPullGrantIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
	webPullNamePattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// isWebPullGrantID mirrors shared-constants isWebPullGrantId.
func isWebPullGrantID(grantID string) bool {
	return webPullGrantIDPattern.MatchString(grantID)
}

// isWebPullObjectName mirrors shared-constants isWebPullObjectName: a short
// file-like name that can never leave its grant's folder.
func isWebPullObjectName(name string) bool {
	return webPullNamePattern.MatchString(name) && !strings.Contains(name, "..")
}

// buildWebPullSignedBody is what a pull's signature covers in place of a body
// (terminal-service webPullSignature.util.js).
func buildWebPullSignedBody(grantID, name string) []byte {
	return []byte(webPullSignedBodyStart + grantID + ":" + name)
}

// webPullDeps are the pull's seams, replaced in tests.
type webPullDeps struct {
	credentials func() (agentID, secret string, err error)
	baseURL     func() string
	client      *http.Client
	now         func() time.Time
}

// webPullCredentialsFromConfig reads only the two fields a pull needs, straight
// from the config file. It deliberately does not go through LoadConfig, which
// migrates and may rewrite the file: a pull runs beside the live app and must
// never write its config.
func webPullCredentialsFromConfig() (string, string, error) {
	raw, err := os.ReadFile(ConfigPath())
	if err != nil {
		return "", "", err
	}
	var cfg struct {
		AgentID       string `json:"agent_id"`
		CommandSecret string `json:"command_secret"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return "", "", err
	}
	return cfg.AgentID, cfg.CommandSecret, nil
}

// webPullBaseURL resolves the terminal-service endpoint by the same rule as
// getRegistrationURL (an override only when https, or http to loopback), but
// silently: that function prints its warning to stdout, and a pull's stdout
// carries the object and nothing else.
func webPullBaseURL() string {
	if override := os.Getenv("TERMINAL_SERVICE_URL"); override != "" && isAllowedRegistrationURL(override) {
		return override
	}
	return EnvAPIEndpoint
}

func defaultWebPullDeps() webPullDeps {
	return webPullDeps{
		credentials: webPullCredentialsFromConfig,
		baseURL:     webPullBaseURL,
		client:      &http.Client{Timeout: webPullHTTPTimeout},
		now:         time.Now,
	}
}

// runWebPullCommand is `<binary> pull <grantId> <name>`: the object on stdout,
// one line on stderr when it fails, and an exit code that says why.
func runWebPullCommand(args []string, stdout, stderr io.Writer, deps webPullDeps) int {
	if len(args) != 2 {
		fmt.Fprintln(stderr, "usage: aiexpedite pull <grantId> <name>")
		return webPullExitUsage
	}
	grantID, name := args[0], args[1]
	if !isWebPullGrantID(grantID) || !isWebPullObjectName(name) {
		fmt.Fprintln(stderr, "pull: the grant id or the name is not valid")
		return webPullExitUsage
	}

	agentID, secret, err := deps.credentials()
	base := strings.TrimRight(deps.baseURL(), "/")
	if err != nil || agentID == "" || secret == "" || base == "" {
		fmt.Fprintln(stderr, "pull: this computer is not connected to AI Expedite")
		return webPullExitUnregistered
	}

	target := fmt.Sprintf("%s/device/%s/pull/%s/%s",
		base, url.PathEscape(agentID), grantID, name)
	ctx, cancel := context.WithTimeout(context.Background(), webPullHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		fmt.Fprintln(stderr, "pull: could not build the request")
		return webPullExitUnavailable
	}
	ts := deps.now().UnixMilli()
	req.Header.Set(whatsAppSyncHeaderTS, strconv.FormatInt(ts, 10))
	req.Header.Set(whatsAppSyncHeaderSig, generateHMAC(
		buildDeviceBodySignedMessage(agentID, ts, buildWebPullSignedBody(grantID, name)), secret))

	// A grant's object is read at this URL and nowhere else: a redirect is
	// never followed, so the signature is never replayed to another host.
	client := *deps.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintln(stderr, "pull: could not reach AI Expedite; try again")
		return webPullExitUnavailable
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusNotFound:
		fmt.Fprintln(stderr, "pull: nothing to read (the grant has ended, was already read, or is not for this computer)")
		return webPullExitNotFound
	case resp.StatusCode == http.StatusUnauthorized:
		fmt.Fprintln(stderr, "pull: the request was not accepted; check this computer's clock and that the app is signed in")
		return webPullExitSignature
	default:
		fmt.Fprintf(stderr, "pull: the server answered %d; try again\n", resp.StatusCode)
		return webPullExitUnavailable
	}

	// The whole object is read and checked before a byte is printed, so a
	// reader never acts on a truncated or altered object.
	body, err := io.ReadAll(io.LimitReader(resp.Body, webPullMaxBytes+1))
	if err != nil {
		fmt.Fprintln(stderr, "pull: the download was interrupted; try again")
		return webPullExitUnavailable
	}
	if len(body) > webPullMaxBytes {
		fmt.Fprintln(stderr, "pull: the object is larger than a grant may hold")
		return webPullExitIntegrity
	}
	want := strings.ToLower(strings.TrimSpace(resp.Header.Get(webPullHashHeader)))
	sum := sha256.Sum256(body)
	if want == "" || want != hex.EncodeToString(sum[:]) {
		fmt.Fprintln(stderr, "pull: the object did not arrive intact; try again")
		return webPullExitIntegrity
	}
	if _, err := stdout.Write(body); err != nil {
		return webPullExitUnavailable
	}
	return webPullExitOK
}

// webPullCapability is capabilities.webPull (shared-constants
// isWebPullCapable): this build has the `pull` subcommand and puts an
// `aiexpedite` command on the PATH of the CLI processes it starts.
type webPullCapability struct {
	Supported bool `json:"supported"`
	Protocol  int  `json:"protocol"`
}

// currentWebPullCapability reports web pull only while the `aiexpedite`
// command is in place: a job is routed here on this report, and its brief's
// command must work.
func currentWebPullCapability() *webPullCapability {
	if !webPullShimReady() {
		return nil
	}
	return &webPullCapability{Supported: true, Protocol: webPullProtocol}
}
