// opencode_session_sources.go — OpenCode's sessions, for discovery and the
// adoption probe (cli_session_discovery.go), and the writer evidence of a
// session AI Expedite continues (cli_session_outside_writer.go).
//
// OpenCode keeps them under openCodeStorageDir() ($OPENCODE_DATA, else
// $XDG_DATA_HOME/opencode, else ~/.local/share/opencode), in either layout
// openCodeStoreLayout() tells apart:
//
//	opencode.db               SQLite: `session` (OpenCode 1.x) and
//	                          `session_v2` (OpenCode 2, which migrated every
//	                          1.x row into it and left `session` frozen), each
//	                          (id "ses_…", title, directory, time_created,
//	                          time_updated ms, parent_id, time_archived, …)
//	storage/session/<project>/<ses_…>.json
//	                          the legacy JSON store: {"id","title","directory",
//	                          "parentID","time":{"created","updated"}}
//
// Checked against an OpenCode 2 store (both tables present, v2 a superset
// with the same times for migrated rows) and the readers in
// cliagent_usage_opencode_direct_*.go; the legacy layout against
// opencode_native.go's openCodeSessionDirs and OpenCode's own legacy
// format. Both tables and the legacy store are read and merged by id (the
// newest time_updated wins), so neither family can hide the other's
// sessions. A child session (parent_id) or an archived one is not listed.
// The model a session last ran is its row's `model` ({"id","providerID",
// "variant"?}; the variant is its effort, "default" being none), else — most
// OpenCode 2 rows leave it empty — the model of its newest assistant message
// ({"model":{"id","providerID"}} in `session_message`, {"modelID",
// "providerID"} in 1.x's `message`), taken out of the message by SQLite's
// json_extract so nothing else of it is read. The legacy JSON store's session
// record names no model, and none is reported for it.
// OpenCode's own placeholder title ("New session - <date>") is no title.
// The probe of a session a store it could not read in full does not show (a
// database that would not stat, open or parse, or of neither family, or a
// legacy folder or record that would not read) is an error, never "gone".
// Read-only: opencode.db through cliSessionSQLiteDSN (nothing created or
// locked).
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// openCodeLegacySessionMaxBytes bounds one legacy session record.
	openCodeLegacySessionMaxBytes = 256 * 1024
	// openCodeLegacyMaxFiles bounds the legacy listing.
	openCodeLegacyMaxFiles = 20000
	// openCodeSQLiteMaxRows bounds the rows one session table is read for.
	openCodeSQLiteMaxRows = 20000
)

// openCodeStoredSessionIDPattern is the id shape of a session OpenCode keeps
// (`ses_` and its base62 tail): stricter than isValidOpenCodeSessionID's
// argv check, and never one that could walk a path or be a flag.
var openCodeStoredSessionIDPattern = regexp.MustCompile(`^ses_[A-Za-z0-9]{8,64}$`)

func isOpenCodeSessionID(id string) bool { return openCodeStoredSessionIDPattern.MatchString(id) }

// openCodePlaceholderTitle is the title OpenCode gives a session before it
// names one ("New session - 2026-11-19T10:00:00.000Z", "Child session - …").
var openCodePlaceholderTitle = regexp.MustCompile(`^(New|Child) session - \d{4}-\d{2}-\d{2}T`)

// openCodeSessionTables are the session tables, OpenCode 2's first.
var openCodeSessionTables = []string{"session_v2", "session"}

var openCodeSessionReader = &cliSessionReader{
	engine:  cliSessionEngineOpenCode,
	sources: []string{cliSessionSourceOpenCodeStore},
	discover: func(ctx context.Context, req cliSessionDiscoverRequest) cliSessionsDiscoverResult {
		return discoverOpenCodeSessions(ctx, openCodeStorageDir(), req)
	},
	probe: func(ctx context.Context, req cliSessionProbeRequest) cliSessionProbeResult {
		return probeOpenCodeSession(ctx, openCodeStorageDir(), req)
	},
}

// openCodeWriterEvidence: a live `opencode` naming the session
// (`opencode --session ses_…`) holds it open; its time_updated within
// writerQuietMs is a writer mid-turn.
var openCodeWriterEvidence = cliSessionWriterEvidence{
	validID:        isOpenCodeSessionID,
	isAgentProcess: cliSessionNameIn("opencode"),
	storeClock: func(sessionID string) func() int64 {
		root := openCodeStorageDir()
		return func() int64 {
			ctx, cancel := context.WithTimeout(context.Background(), cliSessionProcessScanBudget)
			defer cancel()
			// Not found reads 0 (unknown) whatever the reason, which
			// lastGoodStoreClock answers with the last good time.
			if s, ok, _ := readOpenCodeSession(ctx, root, sessionID); ok {
				return s.updated
			}
			return 0
		}
	},
}

// openCodeSession is one session as either layout records it.
type openCodeSession struct {
	id, title, directory string
	created, updated     int64
	child, archived      bool
	// The model the session last ran ("<provider>/<model>", as `--model`
	// takes it) and its effort (OpenCode's variant), "" when the store names
	// none (openCodeSessionModel; the legacy JSON store's session record
	// names neither).
	model, effort string
	// modelLent: the model is not this row's own but an older copy's of the
	// same session (the other table's). A newer assistant message outranks it.
	modelLent bool
}

// openCodeModelRecordMaxBytes bounds a session row's `model` value (about 70
// bytes in practice).
const openCodeModelRecordMaxBytes = 4096

// openCodeDefaultVariant is the variant OpenCode records for a session that
// set no effort: its model's own default, which is no level.
const openCodeDefaultVariant = "default"

// openCodeModelID joins a provider and a model the way OpenCode's `--model`
// names one. "" unless both are there and the result is a model id.
func openCodeModelID(provider, model string) string {
	provider, model = strings.TrimSpace(provider), strings.TrimSpace(model)
	if provider == "" || model == "" {
		return ""
	}
	return cliSessionModelValue(provider + "/" + model)
}

// openCodeSessionModel reads a session row's `model` column
// ({"id","providerID","variant"?}, OpenCode 1.x and some OpenCode 2 rows).
func openCodeSessionModel(raw string) (model, effort string) {
	if raw == "" || len(raw) > openCodeModelRecordMaxBytes {
		return "", ""
	}
	var rec struct {
		ID         string `json:"id"`
		ProviderID string `json:"providerID"`
		Variant    string `json:"variant"`
	}
	if json.Unmarshal([]byte(raw), &rec) != nil {
		return "", ""
	}
	if model = openCodeModelID(rec.ProviderID, rec.ID); model == "" {
		return "", ""
	}
	if v := cliSessionEffortValue(rec.Variant); v != openCodeDefaultVariant {
		effort = v
	}
	return model, effort
}

// openCodeMessageModelQueries name the model of a session's newest assistant
// message, per message table: OpenCode 2's `session_message` (type, seq, data
// {"model":{"id","providerID"}}) and OpenCode 1.x's `message` (data
// {"role","modelID","providerID"}). SQLite's json_extract takes the two ids
// out of `data`; the message itself never leaves the database.
var openCodeMessageModelQueries = []struct {
	table string
	cols  []string
	query string
}{
	{"session_message", []string{"session_id", "type", "seq", "data"},
		`SELECT COALESCE(json_extract(data, '$.model.providerID'), ''), COALESCE(json_extract(data, '$.model.id'), '')
			FROM session_message WHERE session_id = ? AND type = 'assistant' ORDER BY seq DESC LIMIT 1`},
	{"message", []string{"session_id", "time_created", "data"},
		`SELECT COALESCE(json_extract(data, '$.providerID'), ''), COALESCE(json_extract(data, '$.modelID'), '')
			FROM message WHERE session_id = ? AND json_extract(data, '$.role') = 'assistant'
			ORDER BY time_created DESC LIMIT 1`},
}

// openCodeFillMessageModels names the model of each session in ids that its
// row did not (OpenCode 2 leaves the row's `model` empty for most sessions),
// or names only through an older copy of the session (modelLent): the one its
// newest assistant message ran. Best effort and bounded by ctx: a
// table of another shape, a message that is not JSON, or ctx ending leaves the
// session without a model, never the listing without the session.
func openCodeFillMessageModels(ctx context.Context, db *sql.DB, sessions map[string]openCodeSession, ids []string) {
	for _, q := range openCodeMessageModelQueries {
		if !hasAll(sqliteColumns(ctx, db, q.table), q.cols...) {
			continue
		}
		stmt, err := db.PrepareContext(ctx, q.query)
		if err != nil {
			continue
		}
		for _, id := range ids {
			if ctx.Err() != nil {
				break
			}
			s := sessions[id]
			if s.model != "" && !s.modelLent {
				continue
			}
			var provider, model sql.NullString
			if stmt.QueryRowContext(ctx, id).Scan(&provider, &model) != nil {
				continue
			}
			named := openCodeModelID(provider.String, model.String)
			if named == "" {
				continue
			}
			if named != s.model {
				// The lent effort was the other model's.
				s.effort = ""
			}
			s.model, s.modelLent = named, false
			sessions[id] = s
		}
		_ = stmt.Close()
	}
}

// openCodeSQLiteSessions reads the session tables of opencode.db, merged by
// id: the session onlyID names, else those updated at or after sinceMs,
// newest first. Each table is read until it has given `listable` sessions
// discovery lists (neither a child nor archived; 0: no such cap), or
// openCodeSQLiteMaxRows rows. A child or an archived row is read as well — a
// newer one outranks a stale copy of the same session in the other table or
// the JSON store — but never counts toward the cap in a listed session's
// place. cut is true when a table was left unread past its cap. recognised is
// false when the database has neither table in a shape this build knows. err
// is a database that would not open, or ctx ending. In the read of one session
// (onlyID) it is also the first table, or row, that could not be read: that
// may be where the session is kept, so its absence from what was read proves
// nothing (the other table is still read, and a row it gives still counts). A
// listing skips such a table or row, as it always has.
func openCodeSQLiteSessions(ctx context.Context, dbPath string, sinceMs int64, listable int, onlyID string, before *cliSessionCursor) (sessions map[string]openCodeSession, recognised, cut, hitMaxRows bool, err error) {
	db, err := openCliSessionSQLite(ctx, dbPath)
	if err != nil {
		return nil, false, false, false, err
	}
	defer db.Close()
	sessions = map[string]openCodeSession{}
	var unread error
	noteUnread := func(e error) {
		if onlyID != "" && unread == nil {
			unread = e
		}
	}
	// The sessions discovery lists, in the order read: the ones whose model is
	// then looked up where their row names none.
	var listedIDs []string
	defer func() {
		if ctx.Err() == nil {
			openCodeFillMessageModels(ctx, db, sessions, listedIDs)
		}
	}()
	var hasV2 bool
	for _, table := range openCodeSessionTables {
		// An absent table reads as no columns and no error; an error is a
		// table that may be there but could not be read.
		cols, cerr := sqliteTableColumns(ctx, db, table)
		if cerr != nil {
			if ctx.Err() != nil {
				return sessions, recognised, cut, hitMaxRows, ctx.Err()
			}
			noteUnread(cerr)
		}
		if !hasAll(cols, "id", "title", "directory", "time_updated") {
			continue
		}
		recognised = true
		if table == "session_v2" {
			hasV2 = true
		}
		col := func(name, fallback string) string {
			if cols[name] {
				return name
			}
			return fallback
		}
		query := fmt.Sprintf(`SELECT id, COALESCE(title, ''), COALESCE(directory, ''), COALESCE(%s, 0), COALESCE(time_updated, 0),
			%s, %s, %s FROM %q`,
			col("time_created", "0"),
			openCodeNotEmpty(cols, "parent_id"), openCodeNotEmpty(cols, "time_archived"),
			openCodeTextColumn(cols, "model"), table)
		args := []any{}
		if onlyID != "" {
			query += ` WHERE id = ?`
			args = append(args, onlyID)
		} else if before != nil {
			query += ` WHERE time_updated >= ? AND (time_updated < ? OR (time_updated = ? AND id > ?))`
			args = append(args, sinceMs, before.Ts, before.Ts, before.ID)
			if table == "session" && hasV2 {
				// Never let a frozen 1.x row resurface on a later page when a
				// newer copy of the same session exists in session_v2.
				query += ` AND NOT EXISTS (SELECT 1 FROM "session_v2" v2 WHERE v2.id = "session".id AND COALESCE(v2.time_updated, 0) > COALESCE("session".time_updated, 0))`
			}
			query += ` ORDER BY time_updated DESC, id LIMIT ?`
			args = append(args, openCodeSQLiteMaxRows)
		} else {
			query += ` WHERE time_updated >= ? ORDER BY time_updated DESC, id LIMIT ?`
			args = append(args, sinceMs, openCodeSQLiteMaxRows)
		}
		rows, qerr := db.QueryContext(ctx, query, args...)
		if qerr != nil {
			if ctx.Err() != nil {
				return sessions, recognised, cut, hitMaxRows, ctx.Err()
			}
			noteUnread(qerr)
			continue
		}
		read, listed := 0, 0
		for rows.Next() {
			read++
			var s openCodeSession
			var modelRecord string
			if serr := rows.Scan(&s.id, &s.title, &s.directory, &s.created, &s.updated, &s.child, &s.archived, &modelRecord); serr != nil {
				noteUnread(serr)
				continue
			}
			if !isOpenCodeSessionID(s.id) {
				continue
			}
			s.model, s.effort = openCodeSessionModel(modelRecord)
			if prev, seen := sessions[s.id]; !seen || s.updated > prev.updated {
				sessions[s.id] = s
			} else if prev.model == "" && s.model != "" {
				// The same session in the other table (OpenCode 2 migrated
				// every 1.x row): the copy that names the model lends it,
				// until a message of the session names the one it ran since.
				prev.model, prev.effort, prev.modelLent = s.model, s.effort, true
				sessions[s.id] = prev
			}
			if s.child || s.archived {
				continue
			}
			listed++
			listedIDs = append(listedIDs, s.id)
			if listable > 0 && listed >= listable {
				cut = true
				break
			}
		}
		rerr := rows.Err()
		rows.Close()
		if rerr != nil && ctx.Err() != nil {
			return sessions, recognised, cut, hitMaxRows, ctx.Err()
		}
		if rerr != nil {
			noteUnread(rerr)
		}
		if onlyID == "" && read >= openCodeSQLiteMaxRows {
			cut = true
			hitMaxRows = true
		}
	}
	return sessions, recognised, cut, hitMaxRows, unread
}

// openCodeTextColumn is a column read as text (” for NULL, or when the table
// has no such column).
func openCodeTextColumn(cols map[string]bool, name string) string {
	if !cols[name] {
		return "''"
	}
	return fmt.Sprintf("COALESCE(CAST(%s AS TEXT), '')", name)
}

// openCodeNotEmpty is an SQL truth value for "column holds a value", or 0
// when the table has no such column.
func openCodeNotEmpty(cols map[string]bool, name string) string {
	if !cols[name] {
		return "0"
	}
	return fmt.Sprintf("(%s IS NOT NULL AND %s <> '' AND %s <> 0)", name, name, name)
}

// openCodeLegacySessions reads storage/session/<project>/<ses_…>.json (and
// the older storage/session/info/ spelling). complete is false when ctx ended
// or the listing cap was reached first. In the read of one session (onlyID),
// err is the first folder or record that is there but could not be read: the
// store's folder that would not list, or a record of that session that would
// not open or read (its permissions, an I/O error) or is not one this build
// knows (empty, over its bound, not JSON, naming another session). That may
// be where the session is kept, so its absence from what was read proves
// nothing; a record of it read in another project still counts. A listing
// passes over such a folder or record, as it always has.
func openCodeLegacySessions(ctx context.Context, root string, onlyID string) (sessions map[string]openCodeSession, found, complete bool, err error) {
	sessions = map[string]openCodeSession{}
	noteUnread := func(e error) {
		if onlyID != "" {
			cliSessionNoteReadErr(&err, e)
		}
	}
	base := filepath.Join(root, "storage", "session")
	projects, listErr := os.ReadDir(base)
	if listErr != nil {
		noteUnread(listErr)
		return sessions, false, true, err
	}
	found, complete = true, true
	files := 0
	for _, p := range projects {
		if !p.IsDir() {
			continue
		}
		dir := filepath.Join(base, p.Name())
		var names []string
		if onlyID != "" {
			names = []string{onlyID + ".json"}
		} else {
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				names = append(names, e.Name())
			}
		}
		for _, name := range names {
			if ctx.Err() != nil || files >= openCodeLegacyMaxFiles {
				return sessions, found, false, err
			}
			id, ok := strings.CutSuffix(name, ".json")
			if !ok || !isOpenCodeSessionID(id) {
				continue
			}
			files++
			var rec struct {
				ID        string `json:"id"`
				Title     string `json:"title"`
				Directory string `json:"directory"`
				ParentID  string `json:"parentID"`
				Time      struct {
					Created  float64 `json:"created"`
					Updated  float64 `json:"updated"`
					Archived float64 `json:"archived"`
				} `json:"time"`
			}
			path := filepath.Join(dir, name)
			readErr := readJSONFileWithinErr(path, openCodeLegacySessionMaxBytes, &rec)
			if readErr == nil && rec.ID != id {
				readErr = errCliSessionUnrecognised // a record of another session, or of none
			}
			if readErr != nil {
				noteUnread(readErr) // no such file is no error: the session is kept elsewhere, or nowhere
				continue
			}
			s := openCodeSession{
				id: id, title: rec.Title, directory: rec.Directory,
				created: cliSessionEpochMs(rec.Time.Created), updated: cliSessionEpochMs(rec.Time.Updated),
				child: rec.ParentID != "", archived: rec.Time.Archived > 0,
			}
			if s.updated == 0 {
				s.updated = newestFileMs(path)
			}
			if prev, seen := sessions[id]; !seen || s.updated > prev.updated {
				sessions[id] = s
			}
		}
	}
	return sessions, found, complete, err
}

// readOpenCodeSession is one session from whichever layout holds it. err says
// a layout that could hold it is on disk, or may be, but was not read in full
// for it: a database that would not stat, open or read (its permissions, an
// I/O error, a file the driver cannot parse) or is of neither family, a
// legacy folder or record that would not read or is not one this build knows
// (openCodeLegacySessions), or a read that ctx or the legacy listing's cap
// cut short. A session such a layout does not show may still be kept there,
// so not found then proves nothing: the probe answers that it could not
// check, never that the session is gone.
func readOpenCodeSession(ctx context.Context, root, id string) (best openCodeSession, found bool, err error) {
	if root == "" || !isOpenCodeSessionID(id) {
		return openCodeSession{}, false, nil
	}
	dbPath := filepath.Join(root, "opencode.db")
	if fi, statErr := os.Stat(dbPath); statErr == nil && fi.Mode().IsRegular() {
		rows, recognised, _, _, dbErr := openCodeSQLiteSessions(ctx, dbPath, 0, 0, id, nil)
		if s, ok := rows[id]; ok {
			best, found = s, true
		}
		switch {
		case dbErr != nil:
			err = dbErr
		case !recognised:
			err = errCliSessionUnrecognised
		}
	} else {
		cliSessionNoteReadErr(&err, statErr) // no such file: OpenCode made no database
	}
	legacy, _, complete, legacyErr := openCodeLegacySessions(ctx, root, id)
	if s, ok := legacy[id]; ok && (!found || s.updated > best.updated) {
		best, found = s, true
	}
	if err == nil {
		err = legacyErr
	}
	if !complete && err == nil {
		err = ctx.Err()
		if err == nil {
			err = errOpenCodeLegacyListingCut
		}
	}
	return best, found, err
}

// errOpenCodeLegacyListingCut: the legacy store held more than
// openCodeLegacyMaxFiles to look through, so it was not read in full.
var errOpenCodeLegacyListingCut = errors.New("opencode legacy session store not read in full")

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// openCodeRowTitle is a session's title: the one OpenCode shows, unless it is
// still OpenCode's placeholder.
func openCodeRowTitle(s openCodeSession) (string, string, int64) {
	title := strings.TrimSpace(s.title)
	if openCodePlaceholderTitle.MatchString(title) {
		title = ""
	}
	return cliSessionTitleOf(title, s.updated, "", "")
}

// discoverOpenCodeSessions lists the sessions updated within the request's
// look-back, newest first.
func discoverOpenCodeSessions(ctx context.Context, root string, req cliSessionDiscoverRequest) cliSessionsDiscoverResult {
	res := newCliSessionsResult(cliSessionEngineOpenCode, req.now)
	src := cliSessionSourceOpenCodeStore
	if root == "" {
		res.skip(src, cliSessionSkipNotFound)
		return res
	}
	if _, err := os.Stat(root); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			res.skip(src, cliSessionSkipNotFound)
		} else {
			res.skip(src, cliSessionSkipUnreadable)
		}
		return res
	}
	since := req.since().UnixMilli()
	merged := map[string]openCodeSession{}
	add := func(rows map[string]openCodeSession) {
		for id, s := range rows {
			if prev, seen := merged[id]; !seen || s.updated > prev.updated {
				merged[id] = s
			}
		}
	}
	dbPath := filepath.Join(root, "opencode.db")
	haveDB, recognised, timedOut, capped, hitMaxRows := fileExists(dbPath), false, false, false, false
	if haveDB {
		// One listable session past the cap tells a store holding more of them
		// than maxRows.
		rows, ok, cut, maxHit, err := openCodeSQLiteSessions(ctx, dbPath, since, req.maxRows+1, "", req.before)
		switch {
		case err != nil && ctx.Err() != nil:
			timedOut = true
			recognised = ok
			add(rows)
		case err != nil:
			res.skip(src, cliSessionSkipUnreadable)
			return res
		default:
			recognised, capped, hitMaxRows = ok, cut, maxHit
			add(rows)
		}
	}
	legacy, haveLegacy, complete, _ := openCodeLegacySessions(ctx, root, "")
	if req.before != nil && haveDB && recognised && len(legacy) > 0 {
		candidates := map[string]openCodeSession{}
		for id, s := range legacy {
			if s.updated < since || s.child || s.archived || !cliSessionCursorIsOlder(s.updated, s.id, req.before) {
				continue
			}
			if prev, seen := merged[id]; seen && prev.updated >= s.updated {
				continue
			}
			candidates[id] = s
		}
		if len(candidates) > 0 {
			stale, err := openCodeSQLiteNewerIDs(ctx, dbPath, candidates)
			if err != nil {
				if ctx.Err() != nil {
					timedOut = true
				} else {
					res.skip(src, cliSessionSkipUnreadable)
					return res
				}
			}
			for id := range stale {
				delete(legacy, id)
			}
		}
	}
	add(legacy)
	if !complete {
		timedOut = true
	}
	if !haveDB && !haveLegacy {
		res.SourcesChecked = append(res.SourcesChecked, src) // OpenCode has kept no session yet
		return res
	}
	if haveDB && !recognised {
		// A database of neither family: whatever the legacy tree holds is
		// listed, and the answer says the newest sessions may be missing.
		res.skip(src, cliSessionSkipUnrecognised)
		res.listingIncomplete = true
		if !haveLegacy {
			return res
		}
	}
	res.SourcesChecked = append(res.SourcesChecked, src)
	running := cliSessionRunningByID(openCodeWriterEvidence)
	sessions := make([]openCodeSession, 0, len(merged))
	for _, s := range merged {
		if s.updated >= since && !s.child && !s.archived {
			sessions = append(sessions, s)
		}
	}
	page, hasMore, lastCursor := cliSessionPageEntries(
		sessions,
		req.before,
		req.maxRows,
		func(s openCodeSession) int64 { return s.updated },
		func(s openCodeSession) string { return s.id },
	)
	if timedOut || hitMaxRows {
		res.listingIncomplete = true
	}
	// A table read that stopped at its cap may have left sessions unread.
	if hasMore || capped {
		res.Truncated = true
	}
	for _, s := range page {
		row := cliSessionRow{
			SessionID:    s.id,
			Cwd:          s.directory,
			LastActiveAt: s.updated,
			Editors:      []cliSessionEditorRef{},
			Resumable:    true,
			Running:      cliSessionRowRunning(running[s.id], s.updated, req.now),
		}
		row.Title, row.TitleSource, row.TitleSavedAt = openCodeRowTitle(s)
		row.Model, row.Effort = s.model, s.effort
		res.Rows = append(res.Rows, row)
	}
	if !res.listingIncomplete && (hasMore || capped) && lastCursor != "" {
		res.Next = lastCursor
	}
	if timedOut {
		res.Truncated = true
		res.skip(src, cliSessionSkipTimeout)
	}
	return res
}

// openCodeSQLiteNewerIDs reports which candidate legacy session IDs have a
// strictly newer record in opencode.db (for example one filtered out by a
// `before` cursor, or an archived/child row), so a stale legacy JSON copy
// cannot resurface on a later page.
func openCodeSQLiteNewerIDs(ctx context.Context, dbPath string, candidates map[string]openCodeSession) (map[string]bool, error) {
	db, err := openCliSessionSQLite(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	stale := map[string]bool{}
	for _, table := range openCodeSessionTables {
		cols, cerr := sqliteTableColumns(ctx, db, table)
		if cerr != nil {
			if ctx.Err() != nil {
				return stale, ctx.Err()
			}
			continue
		}
		if !hasAll(cols, "id", "time_updated") {
			continue
		}
		stmt, perr := db.PrepareContext(ctx, fmt.Sprintf(`SELECT 1 FROM %q WHERE id = ? AND COALESCE(time_updated, 0) > ? LIMIT 1`, table))
		if perr != nil {
			if ctx.Err() != nil {
				return stale, ctx.Err()
			}
			return stale, perr
		}
		for id, cand := range candidates {
			if stale[id] {
				continue
			}
			var hit int
			if qerr := stmt.QueryRowContext(ctx, id, cand.updated).Scan(&hit); qerr == nil {
				stale[id] = true
			} else if ctx.Err() != nil {
				_ = stmt.Close()
				return stale, ctx.Err()
			}
		}
		_ = stmt.Close()
	}
	return stale, nil
}

// probeOpenCodeSession answers the probe of one session: found is there (and
// resumable unless archived), and not found in a store read in full is gone.
// Not found in a store that could not be read in full (readOpenCodeSession's
// error) says so instead: whether the session exists is unknown, so the
// answer is an error, which terminal-service reads as a session it could not
// check, never as one that is gone.
func probeOpenCodeSession(ctx context.Context, root string, req cliSessionProbeRequest) cliSessionProbeResult {
	res := cliSessionProbeResult{SessionID: req.sessionID, Writers: []cliSessionWriter{}, OpenInEditors: []string{}, TitleSource: cliSessionTitleNone}
	if !isOpenCodeSessionID(req.sessionID) {
		res.Error = cliSessionErrBadRequest
		return res
	}
	res.Writers = cliSessionProcessWriters(openCodeWriterEvidence, req.sessionID)
	s, found, err := readOpenCodeSession(ctx, root, req.sessionID)
	switch {
	case found:
		res.Exists = true
		res.Resumable = !s.archived
		res.TranscriptWrittenAt = s.updated
		res.Title, res.TitleSource, _ = openCodeRowTitle(s)
	case err != nil:
		res.Error = cliSessionErrInternal
		if ctx.Err() != nil {
			res.Error = cliSessionErrTimeout
		}
		return res
	}
	res.Exists = res.Exists || len(res.Writers) > 0
	return res
}
