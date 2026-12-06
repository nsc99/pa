package overview

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const fixtureWorkspaceID = "0123456789abcdef0123456789abcdef"

type fixture struct {
	t        *testing.T
	dir      string
	sessions *sql.DB
	usage    *sql.DB
	pos      map[string]int
}

func openWriter(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(250)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func exec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "workspace", ".nanobot"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "workspace", ".nanobot", "workspace-id"), []byte(fixtureWorkspaceID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sessions", fixtureWorkspaceID), 0o700); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, dir: dir, pos: map[string]int{}}
	f.sessions = openWriter(t, filepath.Join(dir, "sessions", fixtureWorkspaceID, "sessions.sqlite3"))
	exec(t, f.sessions, `CREATE TABLE sessions (
		key TEXT PRIMARY KEY, created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
		metadata TEXT NOT NULL, provider_state TEXT, last_archived INTEGER NOT NULL,
		revision INTEGER NOT NULL, generation TEXT NOT NULL,
		title TEXT NOT NULL, preview TEXT NOT NULL, visible_updated_at TEXT)`)
	exec(t, f.sessions, `CREATE TABLE messages (
		session_key TEXT NOT NULL REFERENCES sessions(key) ON DELETE CASCADE,
		position INTEGER NOT NULL, record TEXT NOT NULL,
		PRIMARY KEY (session_key, position))`)
	f.usage = openWriter(t, filepath.Join(dir, "llm_usage.sqlite3"))
	exec(t, f.usage, `CREATE TABLE llm_calls (
		id INTEGER PRIMARY KEY, started_at_ms INTEGER NOT NULL, duration_ms INTEGER NOT NULL,
		provider TEXT NOT NULL, model TEXT NOT NULL, source TEXT NOT NULL, stream INTEGER NOT NULL,
		finish_reason TEXT NOT NULL, input_tokens INTEGER, output_tokens INTEGER, total_tokens INTEGER,
		cache_read_tokens INTEGER, cache_write_tokens INTEGER, reported_tokens INTEGER,
		estimated_tokens INTEGER, generation_ms INTEGER, measured_output_tokens INTEGER,
		ttft_ms INTEGER, timed_requests INTEGER, error_status_code INTEGER, error_kind TEXT)`)
	return f
}

func (f *fixture) message(session string, record map[string]any) {
	f.t.Helper()
	if _, ok := f.pos[session]; !ok {
		exec(f.t, f.sessions, `INSERT INTO sessions VALUES (?, '2026-03-01T00:00:00', '2026-03-01T00:00:00', '{}', NULL, 0, 0, 'g', '', '', NULL)`, session)
	}
	raw, err := json.Marshal(record)
	if err != nil {
		f.t.Fatal(err)
	}
	exec(f.t, f.sessions, `INSERT INTO messages VALUES (?, ?, ?)`, session, f.pos[session], string(raw))
	f.pos[session]++
}

type fixtureCall struct {
	start      time.Time
	durationMs int64
	model      string
	source     string
	finish     string
	in, out    int64
	read       *int64
	write      *int64
	status     *int64
	kind       *string
}

func (f *fixture) call(c fixtureCall) {
	f.t.Helper()
	if c.model == "" {
		c.model = "anthropic/test-model"
	}
	if c.source == "" {
		c.source = "user"
	}
	var in, out any
	if c.finish != "error" {
		in, out = c.in, c.out
	}
	exec(f.t, f.usage, `INSERT INTO llm_calls (started_at_ms, duration_ms, provider, model, source, stream, finish_reason,
		input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, error_status_code, error_kind)
		VALUES (?, ?, 'anthropic', ?, ?, 1, ?, ?, ?, ?, ?, ?, ?)`,
		c.start.UnixMilli(), c.durationMs, c.model, c.source, c.finish, in, out, c.read, c.write, c.status, c.kind)
}

func ptr[T any](v T) *T { return &v }

var testPrices = Prices{"anthropic/test-model": {
	{UpToInputTokens: 100000, Input: 1, CacheWrite: 1.25, CacheRead: 0.1, Output: 5},
	{Input: 2, CacheWrite: 2.5, CacheRead: 0.2, Output: 10},
}}

var t0 = time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC)

func stamp(t time.Time) string { return t.Format("2006-01-02T15:04:05.000000+00:00") }

func naive(t time.Time) string { return t.Format("2006-01-02T15:04:05.000000") }

func (f *fixture) standard() {
	const tg = "telegram:chat-a"
	f.message(tg, map[string]any{"role": "user", "timestamp": stamp(t0),
		"content": "please list my reminders\n\n" + runtimeContextTag + "\nCurrent project: \"/home/x\"\n[/Runtime Context]"})
	f.message(tg, map[string]any{"role": "assistant", "content": "", "timestamp": naive(t0.Add(4 * time.Second)),
		"tool_calls": []any{map[string]any{"id": "t1", "type": "function",
			"function": map[string]any{"name": "mcp_routines_reminder_list", "arguments": `{"filter":"TOOL-ARG"}`}}}})
	f.message(tg, map[string]any{"role": "tool", "tool_call_id": "t1", "name": "mcp_routines_reminder_list", "content": "TOOL-RESULT", "timestamp": naive(t0.Add(4 * time.Second))})
	f.message(tg, map[string]any{"role": "assistant", "content": "BOT-REPLY one", "timestamp": naive(t0.Add(4 * time.Second)), "latency_ms": 4000})
	f.call(fixtureCall{start: t0.Add(100 * time.Millisecond), durationMs: 900, finish: "tool_calls", in: 5000, out: 50, read: ptr[int64](3000), write: ptr[int64](1000)})
	f.call(fixtureCall{start: t0.Add(2500 * time.Millisecond), durationMs: 1000, finish: "stop", in: 6000, out: 100, read: ptr[int64](5000), write: ptr[int64](0)})

	b := t0.Add(10 * time.Minute)
	f.message(tg, map[string]any{"role": "user", "content": "Continue the active task from the working-memory checkpoint above.", "_hidden_history": true, "timestamp": naive(b)})
	f.message(tg, map[string]any{"role": "user", "timestamp": stamp(b),
		"content": "[Reply to bot: BOT-REPLY quoted]\nwith a ]\ninside]\nyes do it\n\n" + runtimeContextTag + "\nx\n[/Runtime Context]"})
	f.message(tg, map[string]any{"role": "assistant", "content": "[Assistant reply unavailable due to model error.]", "timestamp": naive(b.Add(3 * time.Second)), "latency_ms": 3000})
	f.call(fixtureCall{start: b.Add(100 * time.Millisecond), durationMs: 50, finish: "error", status: ptr[int64](529)})
	f.call(fixtureCall{start: b.Add(1500 * time.Millisecond), durationMs: 50, finish: "error", kind: ptr("overloaded")})

	c := t0.Add(20 * time.Minute)
	long := "what is in this photo? " + "word " + "and a very long question that goes on and on beyond the eighty character limit for sure"
	f.message(tg, map[string]any{"role": "user", "timestamp": stamp(c), "content": []any{
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "file:///media/IMAGE-PATH.jpg"}},
		map[string]any{"type": "text", "text": long},
	}})
	f.message(tg, map[string]any{"role": "assistant", "content": "BOT-REPLY three", "timestamp": naive(c.Add(2 * time.Second)), "latency_ms": 2000})
	f.call(fixtureCall{start: c.Add(200 * time.Millisecond), durationMs: 1000, model: "anthropic/unpriced", finish: "stop", in: 100, out: 10})
	f.call(fixtureCall{start: c.Add(time.Minute), durationMs: 5000, source: "dream", finish: "stop", in: 1000, out: 100})

	f.message(tg, map[string]any{"role": "user", "timestamp": stamp(t0.Add(30 * time.Minute)), "content": "an unfinished question"})

	f.message("subagent:abc", map[string]any{"role": "user", "timestamp": stamp(t0.Add(40 * time.Minute)), "content": "SUBAGENT-TASK details"})
	f.message("subagent:abc", map[string]any{"role": "assistant", "content": "BOT-REPLY sub", "timestamp": naive(t0.Add(41 * time.Minute)), "latency_ms": 1000})
}
