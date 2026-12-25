package main

// Workspace memory: a coding agent on this computer, or the person at its
// prompt, asks what the workspace remembers.
//
//	aiexpedite memory <grantId> "<question>"
//
// The id names a GRANT that terminal-service made for one run or session: which
// computer may ask, in which workspace, and for which person. One computer can
// run sessions of several people and workspaces at once, so it cannot know by
// itself whose question it is. The id is no secret: only this computer's own
// device secret can sign a question for it, as with `pull` (web_pull.go).
//
// The signature covers the grant and the exact question
// (buildMemoryQuestionSignedBody). Both sides are pinned to
// testdata/memory_question_signature_vectors.json (shared with terminal-service).
//
// The sentences around the records come from the server and are printed as they
// are. A record's own words were written by other people, so each of its parts
// is one indented line: it cannot start a line of its own.
//
// Nothing is written to disk, and neither a question nor an answer is logged.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// memoryQuestionArg is the os.Args[1] subcommand that asks the memory.
const memoryQuestionArg = "memory"

// memoryQuestionProtocol is reported as capabilities.memoryQuestions.protocol
// (shared-constants MEMORY_QUESTION_MIN_AGENT_PROTOCOL).
const memoryQuestionProtocol = 1

const (
	// The memory may have to start first, and terminal-service gives it 30 s.
	memoryQuestionHTTPTimeout     = 60 * time.Second
	memoryQuestionMaxAnswerBytes  = 256 * 1024
	memoryQuestionSignedBodyStart = "memory-question:"
	// Every refusal of terminal-service has a code that starts like this
	// (shared-constants MEMORY_QUESTION_ERROR_CODES).
	memoryQuestionCodeStart = "MEMORY_QUESTION_"
)

// Exit codes of `memory`: those of `pull`, and one for a memory that is off.
const (
	memoryExitOK           = webPullExitOK // answered, also when nothing fits
	memoryExitUsage        = webPullExitUsage
	memoryExitUnregistered = webPullExitUnregistered
	memoryExitGrant        = webPullExitNotFound
	memoryExitSignature    = webPullExitSignature
	memoryExitUnavailable  = webPullExitUnavailable
	memoryExitOff          = 8
)

// memoryExitByCode is the exit code for each refusal of terminal-service. One
// that this build does not know yet exits as "could not look".
var memoryExitByCode = map[string]int{
	"MEMORY_QUESTION_INVALID":           memoryExitUsage,
	"MEMORY_QUESTION_GRANT_NOT_FOUND":   memoryExitGrant,
	"MEMORY_QUESTION_GRANT_ENDED":       memoryExitGrant,
	"MEMORY_QUESTION_ALREADY_USED":      memoryExitGrant,
	"MEMORY_QUESTION_LIMIT_REACHED":     memoryExitGrant,
	"MEMORY_QUESTION_SIGNATURE_INVALID": memoryExitSignature,
	"MEMORY_QUESTION_NOT_AVAILABLE":     memoryExitOff,
}

// buildMemoryQuestionSignedBody is what a question's signature covers in place
// of its body (terminal-service memoryQuestionSignature.util.js).
func buildMemoryQuestionSignedBody(grantID string, rawBody []byte) []byte {
	sum := sha256.Sum256(rawBody)
	return []byte(memoryQuestionSignedBodyStart + grantID + ":" + hex.EncodeToString(sum[:]))
}

// memoryRecord is one record of an answer. Moments are instants: this computer
// writes them in its own time zone.
type memoryRecord struct {
	Kind   string   `json:"kind"`
	Title  string   `json:"title"`
	Text   string   `json:"text"`
	Status string   `json:"status"`
	At     string   `json:"at"`
	AsOf   string   `json:"asOf"`
	Who    []string `json:"who"`
	Link   string   `json:"link"`
}

// memoryAnswer is terminal-service's answer. Tolerant reader: every field is
// optional, and `null` reads as empty.
type memoryAnswer struct {
	Before  string         `json:"before"`
	Records []memoryRecord `json:"records"`
	After   string         `json:"after"`
	Since   string         `json:"since"`
	AsOf    string         `json:"asOf"`
}

// runMemoryQuestionCommand is `<binary> memory <grantId> "<question>"`: the
// records and what was searched on stdout. When there is no answer, one
// sentence on stderr says why, and so does the exit code.
func runMemoryQuestionCommand(args []string, stdout, stderr io.Writer, deps webPullDeps) int {
	// A question without quotes arrives as several words.
	question := ""
	if len(args) > 1 {
		question = strings.TrimSpace(strings.Join(args[1:], " "))
	}
	// The id has the shape of a pull's grant (shared-constants isMemoryQuestionGrantId).
	if question == "" || !isWebPullGrantID(args[0]) {
		fmt.Fprintln(stderr, `usage: aiexpedite memory <id> "<question>"`)
		fmt.Fprintln(stderr, "The id comes with the task: copy the command from there.")
		return memoryExitUsage
	}
	grantID := args[0]

	agentID, secret, err := deps.credentials()
	base := strings.TrimRight(deps.baseURL(), "/")
	if err != nil || agentID == "" || secret == "" || base == "" {
		fmt.Fprintln(stderr, "memory: this computer is not connected to AI Expedite")
		return memoryExitUnregistered
	}

	now := deps.now()
	body, err := json.Marshal(map[string]string{
		"question": question,
		"timeZone": now.Format("-07:00"),
	})
	if err != nil {
		fmt.Fprintln(stderr, "memory: could not build the request")
		return memoryExitUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), memoryQuestionHTTPTimeout)
	defer cancel()
	target := fmt.Sprintf("%s/device/%s/memory/%s", base, url.PathEscape(agentID), grantID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		fmt.Fprintln(stderr, "memory: could not build the request")
		return memoryExitUnavailable
	}
	ts := now.UnixMilli()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(whatsAppSyncHeaderTS, strconv.FormatInt(ts, 10))
	req.Header.Set(whatsAppSyncHeaderSig, generateHMAC(
		buildDeviceBodySignedMessage(agentID, ts, buildMemoryQuestionSignedBody(grantID, body)), secret))

	// A redirect is never followed, so the question goes to no other host.
	client := *deps.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintln(stderr, "memory: could not reach AI Expedite, so nothing was looked up; try again")
		return memoryExitUnavailable
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, memoryQuestionMaxAnswerBytes+1))
	if err != nil || len(raw) > memoryQuestionMaxAnswerBytes {
		fmt.Fprintln(stderr, "memory: the answer did not arrive whole; try again")
		return memoryExitUnavailable
	}
	if resp.StatusCode != http.StatusOK {
		sentence, code := memoryRefusal(resp.StatusCode, raw)
		fmt.Fprintln(stderr, sentence)
		return code
	}
	// Every answer says what was searched. One that does not is no answer.
	var answer memoryAnswer
	if err := json.Unmarshal(raw, &answer); err != nil || answer.After == "" {
		fmt.Fprintln(stderr, "memory: the answer could not be read; try again")
		return memoryExitUnavailable
	}
	if _, err := io.WriteString(stdout, answer.text(now.Location())); err != nil {
		return memoryExitUnavailable
	}
	return memoryExitOK
}

// memoryRefusal is what to say, and how to exit, when there is no answer.
// terminal-service words its own refusals. Everything else is an answer of
// something on the way, or of a server without this route.
func memoryRefusal(status int, raw []byte) (string, int) {
	var refusal struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &refusal)
	if sentence := claudeWindowDisplayText(refusal.Message); sentence != "" &&
		strings.HasPrefix(refusal.Code, memoryQuestionCodeStart) {
		if exit, known := memoryExitByCode[refusal.Code]; known {
			return sentence, exit
		}
		return sentence, memoryExitUnavailable
	}
	switch status {
	case http.StatusNotFound:
		return "memory: AI Expedite does not take questions from a computer yet, so nothing was looked up", memoryExitOff
	case http.StatusRequestEntityTooLarge:
		return "memory: the question is too long", memoryExitUsage
	case http.StatusTooManyRequests:
		return "memory: too many requests at once; ask again in a minute", memoryExitUnavailable
	default:
		return fmt.Sprintf("memory: the server answered %d, so nothing was looked up; try again", status), memoryExitUnavailable
	}
}

// text lays an answer out for a terminal, in plain characters:
//
//  1. Sign in with passkeys
//     Decision | Decided | Thu, Dec 3, 2026 | Ana Li
//     Magic links are gone, because mail scanners opened them.
//     https://...
func (answer memoryAnswer) text(zone *time.Location) string {
	var blocks []string
	if before := claudeWindowDisplayText(answer.Before); before != "" {
		blocks = append(blocks, before)
	}
	for i, record := range answer.Records {
		facts := []string{record.Kind, record.Status, memoryDay(record.At, zone), strings.Join(record.Who, ", ")}
		if checked := memoryMoment(record.AsOf, zone); checked != "" {
			facts = append(facts, "as of "+checked+", not checked again")
		}
		lines := []string{fmt.Sprintf("%d. %s", i+1, claudeWindowDisplayText(record.Title))}
		for _, part := range []string{joinShown(facts, " | "), record.Text, record.Link} {
			if part = claudeWindowDisplayText(part); part != "" {
				lines = append(lines, "   "+part)
			}
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	said := []string{answer.After}
	if day := memoryDay(answer.Since, zone); day != "" {
		said = append(said, "The records go back to "+day+".")
	}
	if moment := memoryMoment(answer.AsOf, zone); moment != "" {
		said = append(said, "Changes up to "+moment+" are included.")
	}
	blocks = append(blocks, joinShown(said, " "))
	return strings.Join(blocks, "\n\n") + "\n"
}

// joinShown joins what is left of the parts once each is one line of visible
// characters (claudeWindowDisplayText).
func joinShown(parts []string, separator string) string {
	var shown []string
	for _, part := range parts {
		if part = claudeWindowDisplayText(part); part != "" {
			shown = append(shown, part)
		}
	}
	return strings.Join(shown, separator)
}

// memoryDay is an instant's day in the computer's time zone, or "" when there
// is none. memoryMoment is the same with its time.
func memoryDay(instant string, zone *time.Location) string {
	return formatInstant(instant, zone, "Mon, Jan 2, 2006")
}

func memoryMoment(instant string, zone *time.Location) string {
	return formatInstant(instant, zone, "Mon, Jan 2, 2006, 3:04 PM MST")
}

func formatInstant(instant string, zone *time.Location, layout string) string {
	at, err := time.Parse(time.RFC3339, instant)
	if err != nil {
		return ""
	}
	return at.In(zone).Format(layout)
}

// memoryQuestionCapability is capabilities.memoryQuestions (shared-constants
// deviceSupportsMemoryQuestions): this build has the `memory` subcommand.
type memoryQuestionCapability struct {
	Supported bool `json:"supported"`
	Protocol  int  `json:"protocol"`
}

// currentMemoryQuestionCapability reports the subcommand only while the
// `aiexpedite` command is in place, for the reason currentWebPullCapability does.
func currentMemoryQuestionCapability() *memoryQuestionCapability {
	if !webPullShimReady() {
		return nil
	}
	return &memoryQuestionCapability{Supported: true, Protocol: memoryQuestionProtocol}
}
