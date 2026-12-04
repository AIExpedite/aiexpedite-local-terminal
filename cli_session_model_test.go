package main

// The model and effort a session's own record names, on discovery rows and on
// a one-shot turn's completion frame: read only where the record names them,
// bounded, and absent from the wire when it does not.

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCliSessionModelAndEffortValues(t *testing.T) {
	for raw, want := range map[string]string{
		" claude-fable-5-2 ":            "claude-fable-5-2",
		"ollama/qwen3.8:27b-mlx":        "ollama/qwen3.8:27b-mlx",
		"<synthetic>":                   "",
		"two words":                     "",
		"--flag":                        "",
		"":                              "",
		strings.Repeat("m", 200):        strings.Repeat("m", 200),
		strings.Repeat("m", 201):        "",
		"gpt-6\nAuthorization: Bearer ": "",
	} {
		if got := cliSessionModelValue(raw); got != want {
			t.Errorf("cliSessionModelValue(%q) = %q, want %q", raw, got, want)
		}
	}
	for raw, want := range map[string]string{
		" High ": "high", "xhigh": "xhigh", "": "", "very high": "", "h1gh": "", strings.Repeat("a", 17): "",
	} {
		if got := cliSessionEffortValue(raw); got != want {
			t.Errorf("cliSessionEffortValue(%q) = %q, want %q", raw, got, want)
		}
	}
}

// A row that names no model or effort carries neither key: an older reader
// sees the row it always has.
func TestCliSessionRowOmitsAnUnknownModel(t *testing.T) {
	raw, _ := json.Marshal(cliSessionRow{SessionID: "s", Editors: []cliSessionEditorRef{}})
	if strings.Contains(string(raw), `"model"`) || strings.Contains(string(raw), `"effort"`) {
		t.Fatalf("row = %s, want no model or effort key", raw)
	}
	raw, _ = json.Marshal(cliSessionRow{SessionID: "s", Model: "gpt-6", Effort: "high"})
	if !strings.Contains(string(raw), `"model":"gpt-6"`) || !strings.Contains(string(raw), `"effort":"high"`) {
		t.Fatalf("row = %s", raw)
	}
	raw, _ = json.Marshal(resultMsg{ID: "x"})
	if strings.Contains(string(raw), "observedModel") || strings.Contains(string(raw), "observedEffort") {
		t.Fatalf("result = %s, want no observed keys", raw)
	}
}

// Claude Code: the latest assistant record's message.model; a message no
// model produced ("<synthetic>") names none, and nothing else of a message
// leaves.
func TestClaudeTranscriptReportsTheLatestAssistantModel(t *testing.T) {
	dir := t.TempDir()
	id := "11111111-2222-3333-4444-555555555555"
	assistant := func(model, text string) map[string]any {
		return map[string]any{"type": "assistant", "message": map[string]any{
			"role": "assistant", "model": model, "content": []map[string]any{{"type": "text", "text": text}},
		}}
	}
	path := writeTranscript(t, dir, "-w-app", id, time.Now(),
		map[string]any{"type": "user", "cwd": "/w/app", "message": map[string]any{"role": "user", "content": "fix the login test"}},
		assistant("claude-opus-4-7", "ASSISTANT TEXT NEVER LEAVES"),
		assistant("claude-fable-5-2", "more"),
		assistant("<synthetic>", "API Error"),
	)
	info, err := parseClaudeTranscript(id, path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Model != "claude-fable-5-2" {
		t.Fatalf("model = %q, want the latest real one", info.Model)
	}
	row, ok := buildClaudeSessionRow(id, info, nil, nil, claudeDiscoveryEnv{})
	if !ok || row.Model != "claude-fable-5-2" || row.Effort != "" {
		t.Fatalf("row = %+v", row)
	}
	raw, _ := json.Marshal(row)
	if strings.Contains(string(raw), "NEVER LEAVES") {
		t.Fatalf("assistant text left the computer: %s", raw)
	}

	// A transcript with no assistant record names no model.
	path = writeTranscript(t, dir, "-w-app", "aaaaaaaa-2222-3333-4444-555555555555", time.Now(),
		map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": "hello"}})
	if info, err := parseClaudeTranscript("aaaaaaaa-2222-3333-4444-555555555555", path); err != nil || info.Model != "" {
		t.Fatalf("info = %+v, %v", info, err)
	}
}

func codexTurnContext(model string, payload map[string]any) map[string]any {
	p := map[string]any{"cwd": "/w/api", "model": model, "summary": "none"}
	for k, v := range payload {
		p[k] = v
	}
	return map[string]any{"type": "turn_context", "payload": p}
}

// Codex: the newest turn_context in the rollout's tail, else the first
// turn's from the head (before or after its prompt); a rollout with none
// names no model.
func TestCodexDiscoveryReportsTheTurnContextModelAndEffort(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	now := time.Now()
	day := now.Add(-2 * time.Hour)
	// A: the model changed between turns; the newest wins, with its effort.
	writeCodexSessionRollout(t, home, cxA, day, now.Add(-time.Hour), nil,
		codexTurnContext("gpt-6-astra", map[string]any{"effort": "medium"}),
		codexUserEvent("first prompt"),
		codexAssistantItem("ASSISTANT REPLY NEVER LEAVES"),
		codexTurnContext("gpt-6.2-sol", map[string]any{"collaboration_mode": map[string]any{
			"mode": "default", "settings": map[string]any{"model": "gpt-6.2-sol", "reasoning_effort": "High"},
		}}),
		codexUserEvent("second prompt"))
	// B: the turn_context follows the prompt, and the last turn is longer
	// than the tail read: the head's first turn answers.
	long := strings.Repeat("x", codexRolloutTailBytes+1024)
	writeCodexSessionRollout(t, home, cxB, day, now.Add(-2*time.Hour), nil,
		codexUserEvent("only prompt"),
		codexTurnContext("gpt-6-astra", map[string]any{"effort": "low"}),
		codexAssistantItem(long))
	// C: no turn_context (an old rollout), and one whose model is no id.
	writeCodexSessionRollout(t, home, cxC, day, now.Add(-3*time.Hour), nil,
		codexTurnContext("not a model id", map[string]any{"effort": "high"}),
		codexUserEvent("old prompt"))
	pinCliSessionProcesses(t, func() []cliSessionProcess { return nil })
	res := runCliSessionDiscover(context.Background(), codexSessionReader, newCliSessionDiscoverRequest(30, 500))
	if len(res.Rows) != 3 {
		t.Fatalf("rows = %+v", res.Rows)
	}
	a, b, c := res.Rows[0], res.Rows[1], res.Rows[2]
	if a.Model != "gpt-6.2-sol" || a.Effort != "high" || a.Title != "first prompt" {
		t.Fatalf("A = %+v, want the newest turn's model and effort", a)
	}
	if b.Model != "gpt-6-astra" || b.Effort != "low" || b.Title != "only prompt" {
		t.Fatalf("B = %+v, want the first turn's settings from the head", b)
	}
	if c.Model != "" || c.Effort != "" || c.Title != "old prompt" {
		t.Fatalf("C = %+v, want no model", c)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "NEVER LEAVES") || strings.Contains(string(raw), "xxxx") {
		t.Fatalf("conversation content left the computer")
	}
}

// Grok Build: summary.json's current_model_id and reasoning_effort.
func TestGrokDiscoveryReportsTheSummaryModelAndEffort(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GROK_HOME", home)
	now := time.Now()
	folder := writeGrokSession(t, home, "/w/app", gkS1, now.Add(-time.Hour), "Refactor the billing module",
		grokUserChunk("Please split billing.go"), grokAgentChunk("ok"))
	raw, _ := json.Marshal(map[string]any{
		"info": map[string]any{"id": gkS1, "cwd": "/w/app"}, "session_summary": "Refactor the billing module",
		"current_model_id": "grok-4.7", "reasoning_effort": "high",
	})
	if err := os.WriteFile(filepath.Join(folder, "summary.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	writeGrokSession(t, home, "/w/web", gkS2, now.Add(-2*time.Hour), "No model in this summary", grokUserChunk("hi"), grokAgentChunk("ok"))
	pinCliSessionProcesses(t, func() []cliSessionProcess { return nil })
	res := runCliSessionDiscover(context.Background(), grokSessionReader, newCliSessionDiscoverRequest(30, 500))
	byID := map[string]cliSessionRow{}
	for _, r := range res.Rows {
		byID[r.SessionID] = r
	}
	if r := byID[gkS1]; r.Model != "grok-4.7" || r.Effort != "high" {
		t.Fatalf("S1 = %+v", r)
	}
	if r := byID[gkS2]; r.Model != "" || r.Effort != "" || r.Title == "" {
		t.Fatalf("S2 = %+v, want a row with no model", r)
	}
}

// writeOpenCodeModelDB writes an opencode.db whose session tables carry the
// `model` column, with OpenCode 2's and 1.x's message tables.
func writeOpenCodeModelDB(t *testing.T, root string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(root, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		`CREATE TABLE session (id TEXT PRIMARY KEY, parent_id TEXT, directory TEXT, title TEXT, model TEXT,
			time_created INTEGER, time_updated INTEGER, time_archived INTEGER)`,
		`CREATE TABLE session_v2 (id TEXT PRIMARY KEY, parent_id TEXT, directory TEXT, title TEXT, model TEXT,
			time_created INTEGER, time_updated INTEGER, time_archived INTEGER)`,
		`CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, type TEXT, seq INTEGER, time_created INTEGER, data TEXT)`,
		`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
}

func execOpenCodeTestSQL(t *testing.T, root, stmt string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(root, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(stmt, args...); err != nil {
		t.Fatal(err)
	}
}

// OpenCode: the session row's model ({"id","providerID","variant"}), else the
// newest assistant message's, taken out by SQLite; the default variant is no
// effort; a store with neither names none.
func TestOpenCodeDiscoveryReportsTheStoresModel(t *testing.T) {
	root := t.TempDir()
	t.Setenv("OPENCODE_DATA", root)
	writeOpenCodeModelDB(t, root)
	at := func(h int) int64 { return time.Now().Add(-time.Duration(h) * time.Hour).UnixMilli() }
	// ocV1: a 1.x row that names its model and a variant.
	execOpenCodeTestSQL(t, root, `INSERT INTO session VALUES (?, NULL, '/w/one', 'One', ?, ?, ?, NULL)`,
		ocV1, `{"id":"qwen3.8:27b-mlx","providerID":"ollama","variant":"high"}`, at(9), at(1))
	// ocBoth: migrated; OpenCode 2's copy lost the model, the 1.x copy names
	// it with the default variant.
	execOpenCodeTestSQL(t, root, `INSERT INTO session VALUES (?, NULL, '/w/both', 'Both', ?, ?, ?, NULL)`,
		ocBoth, `{"id":"claude-fable-5","providerID":"anthropic","variant":"default"}`, at(9), at(2))
	execOpenCodeTestSQL(t, root, `INSERT INTO session_v2 VALUES (?, NULL, '/w/both', 'Both', NULL, ?, ?, NULL)`, ocBoth, at(9), at(2))
	// ocArch (not archived here): migrated, then run again on another model
	// under OpenCode 2. The 1.x copy's model is stale; the newest message's wins,
	// and the stale copy's effort does not ride along.
	execOpenCodeTestSQL(t, root, `INSERT INTO session VALUES (?, NULL, '/w/sw', 'Switched', ?, ?, ?, NULL)`,
		ocArch, `{"id":"claude-fable-5","providerID":"anthropic","variant":"high"}`, at(9), at(8))
	execOpenCodeTestSQL(t, root, `INSERT INTO session_v2 VALUES (?, NULL, '/w/sw', 'Switched', NULL, ?, ?, NULL)`, ocArch, at(9), at(6))
	execOpenCodeTestSQL(t, root, `INSERT INTO session_message VALUES ('sw', ?, 'assistant', 0, ?, ?)`, ocArch, at(6),
		`{"model":{"id":"gpt-6.2-sol","providerID":"openai"},"content":"ASSISTANT TEXT NEVER LEAVES"}`)
	// ocV2: an OpenCode 2 row with no model; its newest assistant message names it.
	execOpenCodeTestSQL(t, root, `INSERT INTO session_v2 VALUES (?, NULL, '/w/two', 'Two', NULL, ?, ?, NULL)`, ocV2, at(9), at(3))
	for seq, data := range []string{
		`{"text":"USER TEXT NEVER LEAVES","time":{}}`,
		`{"agent":"build","model":{"id":"old-model","providerID":"openai"},"content":"ASSISTANT TEXT NEVER LEAVES"}`,
		`{"agent":"build","model":{"id":"gpt-6.2-sol","providerID":"openai"},"content":"ASSISTANT TEXT NEVER LEAVES"}`,
		`{"outcome":"succeeded"}`,
	} {
		kind := []string{"user", "assistant", "assistant", "idle"}[seq]
		execOpenCodeTestSQL(t, root, `INSERT INTO session_message VALUES (?, ?, ?, ?, ?, ?)`, "m"+string(rune('a'+seq)), ocV2, kind, seq, at(4), data)
	}
	// ocNew: an OpenCode 2 row with neither; one malformed message.
	execOpenCodeTestSQL(t, root, `INSERT INTO session_v2 VALUES (?, NULL, '/w/new', 'New', NULL, ?, ?, NULL)`, ocNew, at(9), at(4))
	execOpenCodeTestSQL(t, root, `INSERT INTO session_message VALUES ('bad', ?, 'assistant', 0, ?, 'not json')`, ocNew, at(4))
	// ocOld: a 1.x row without the model, named by its 1.x message.
	execOpenCodeTestSQL(t, root, `INSERT INTO session VALUES (?, NULL, '/w/old', 'Old', NULL, ?, ?, NULL)`, ocOld, at(9), at(5))
	execOpenCodeTestSQL(t, root, `INSERT INTO message VALUES ('u', ?, ?, ?)`, ocOld, at(7), `{"role":"user","model":{"providerID":"x","modelID":"y"}}`)
	execOpenCodeTestSQL(t, root, `INSERT INTO message VALUES ('a', ?, ?, ?)`, ocOld, at(6), `{"role":"assistant","providerID":"ollama","modelID":"qwen3.8:27b-mlx"}`)

	pinCliSessionProcesses(t, func() []cliSessionProcess { return nil })
	res := runCliSessionDiscover(context.Background(), openCodeSessionReader, newCliSessionDiscoverRequest(30, 500))
	byID := map[string]cliSessionRow{}
	for _, r := range res.Rows {
		byID[r.SessionID] = r
	}
	if len(res.Rows) != 6 {
		t.Fatalf("rows = %+v", res.Rows)
	}
	for id, want := range map[string][2]string{
		ocArch: {"openai/gpt-6.2-sol", ""},
		ocV1:   {"ollama/qwen3.8:27b-mlx", "high"},
		ocBoth: {"anthropic/claude-fable-5", ""},
		ocV2:   {"openai/gpt-6.2-sol", ""},
		ocNew:  {"", ""},
		ocOld:  {"ollama/qwen3.8:27b-mlx", ""},
	} {
		if r := byID[id]; r.Model != want[0] || r.Effort != want[1] {
			t.Errorf("%s = model %q effort %q, want %q %q", id, r.Model, r.Effort, want[0], want[1])
		}
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "NEVER LEAVES") {
		t.Fatalf("message text left the computer: %s", raw)
	}

	// The one-shot turn's read of the same store, by the session's id.
	if model, effort := openCodeObservedModel(ocV1); model != "ollama/qwen3.8:27b-mlx" || effort != "high" {
		t.Fatalf("observed = %q %q", model, effort)
	}
	if model, effort := openCodeObservedModel(ocArch); model != "openai/gpt-6.2-sol" || effort != "" {
		t.Fatalf("observed (switched after migration) = %q %q", model, effort)
	}
	if model, _ := openCodeObservedModel(ocV2); model != "openai/gpt-6.2-sol" {
		t.Fatalf("observed (message) = %q", model)
	}
	if model, effort := openCodeObservedModel(ocNew); model != "" || effort != "" {
		t.Fatalf("observed (none) = %q %q", model, effort)
	}
	if model, _ := openCodeObservedModel("ses_unknownaaaaaaaaaaaaaaaa"); model != "" {
		t.Fatalf("observed (no such session) = %q", model)
	}
	if model, _ := openCodeObservedModel("../../etc/passwd"); model != "" {
		t.Fatalf("observed (not an id) = %q", model)
	}
}

// A store from before the `model` column and the message tables lists as it
// always has, with no model.
func TestOpenCodeDiscoveryWithoutAModelColumnStillLists(t *testing.T) {
	root, _ := openCodeFixture(t)
	t.Setenv("OPENCODE_DATA", root)
	pinCliSessionProcesses(t, func() []cliSessionProcess { return nil })
	res := runCliSessionDiscover(context.Background(), openCodeSessionReader, newCliSessionDiscoverRequest(30, 500))
	if len(res.Rows) != 5 || len(res.SourcesSkipped) != 0 {
		t.Fatalf("result = %+v", res)
	}
	for _, r := range res.Rows {
		if r.Model != "" || r.Effort != "" {
			t.Fatalf("row = %+v, want no model", r)
		}
	}
}

// Muse Code: a listed session's modelId, when the host's listing carries one.
func TestMuseCodeListingReportsAListedModel(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{"sessions": []any{
		map[string]any{"sessionId": muA, "workspaceRoot": "/w/a", "modelId": "muse-spark-1.1"},
		map[string]any{"sessionId": muB, "workspaceRoot": "/w/b"},
		map[string]any{"sessionId": muC, "workspaceRoot": "/w/c", "modelId": "not a model id"},
	}})
	listing, err := parseMuseCodeSessionList(raw)
	if err != nil || len(listing.sessions) != 3 {
		t.Fatalf("listing = %+v, %v", listing, err)
	}
	if listing.sessions[0].model != "muse-spark-1.1" || listing.sessions[1].model != "" || listing.sessions[2].model != "" {
		t.Fatalf("models = %+v", listing.sessions)
	}
}

func TestReadJSONLTailDropsTheCutLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.jsonl")
	if err := os.WriteFile(path, []byte("{\"a\":1}\n{\"b\":2}\n{\"c\":3}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	read := func(max int64) string {
		var lines []string
		if err := readJSONLTail(path, max, func(line []byte) { lines = append(lines, string(line)) }); err != nil {
			t.Fatal(err)
		}
		return strings.Join(lines, "|")
	}
	if got := read(1 << 20); got != `{"a":1}|{"b":2}|{"c":3}` {
		t.Fatalf("whole = %s", got)
	}
	if got := read(12); got != `{"c":3}` {
		t.Fatalf("tail = %s, want only the complete last line", got)
	}
	if got := read(3); got != "" {
		t.Fatalf("tail inside a line = %s", got)
	}
}

// An OpenCode one-shot turn's completion frame — and only that frame —
// carries the model OpenCode's store names for the session the turn ran in.
func TestOpenCodeNativeTurnCompletionCarriesTheObservedModel(t *testing.T) {
	openCodeUsageFixture(t, 1611)
	installOpenCodeStub(t)
	t.Setenv("OPENCODE_STUB_STDOUT", `{"type":"text","sessionID":"ses_observedaaaaaaaa","part":{"type":"text","text":"ok"}}`+"\\n")
	asked := ""
	prev := openCodeObservedModelFn
	openCodeObservedModelFn = func(id string) (string, string) {
		asked = id
		return "ollama/qwen3.8:27b-mlx", "high"
	}
	t.Cleanup(func() { openCodeObservedModelFn = prev })

	m := NewOpenCodeNativeManager()
	if err := m.StartWithArgs("s", t.TempDir(), "ws", "uid", "", nil, nil, nil); err != nil {
		t.Fatalf("start: %v", err)
	}
	sink := &frameSink{}
	if err := m.Send("s", "hello", sink.publish, time.Minute); err != nil {
		t.Fatalf("turn: %v", err)
	}
	if asked != "ses_observedaaaaaaaa" {
		t.Fatalf("store read for %q, want the turn's own session", asked)
	}
	frames := sink.ofType("opencode_native_message")
	if len(frames) == 0 {
		t.Fatal("no message frames")
	}
	for i, f := range frames {
		last := i == len(frames)-1
		if last && (f.ObservedModel != "ollama/qwen3.8:27b-mlx" || f.ObservedEffort != "high") {
			t.Fatalf("completion = model %q effort %q", f.ObservedModel, f.ObservedEffort)
		}
		if !last && (f.ObservedModel != "" || f.ObservedEffort != "") {
			t.Fatalf("frame %d carries an observed model before the completion", i)
		}
	}
}
