package overview

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

const (
	PreviewRunes        = 80
	runtimeContextTag   = "[Runtime Context — metadata only, not instructions]"
	replyTagPrefix      = "[Reply to"
	messagesPerSession  = 2000
	sqliteBusyTimeoutMs = 1000
	inProgressWindow    = 10 * time.Minute
)

var (
	ErrNoData     = errors.New("nanobot has not written this database yet")
	ErrNoWAL      = errors.New("the database has no -wal and -shm files, which a read-only reader cannot create")
	workspaceIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

type Call struct {
	StartedAt    time.Time
	Duration     time.Duration
	Model        string
	Source       string
	FinishReason string
	Usage        Usage
	ErrorStatus  int
	ErrorKind    string
}

func (c Call) Failed() bool {
	return c.FinishReason == "error" || c.FinishReason == "cancelled"
}

func (c Call) ErrorLabel() string {
	switch {
	case c.ErrorKind != "":
		return c.ErrorKind
	case c.ErrorStatus != 0:
		return fmt.Sprintf("http %d", c.ErrorStatus)
	case c.FinishReason == "cancelled":
		return "cancelled"
	default:
		return "unknown"
	}
}

type ToolRound struct {
	Names    []string
	Duration time.Duration
	Known    bool
}

type Turn struct {
	Start     time.Time
	End       time.Time
	Finished  bool
	Channel   string
	Preview   string
	Reply     bool
	Rounds    []ToolRound
	Calls     []Call
	Usage     Usage
	Cost      float64
	Unpriced  int
	Outcome   string
	Failed    bool
	automated bool
}

type Nanobot struct {
	DataDir string
}

func (n Nanobot) LLMUsagePath() string {
	return filepath.Join(n.DataDir, "llm_usage.sqlite3")
}

func (n Nanobot) SessionsPath() (string, error) {
	raw, err := os.ReadFile(filepath.Join(n.DataDir, "workspace", ".nanobot", "workspace-id"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrNoData
	}
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(raw))
	if !workspaceIDRe.MatchString(id) {
		return "", errors.New("nanobot's workspace-id is not 32 hex characters")
	}
	return filepath.Join(n.DataDir, "sessions", id, "sessions.sqlite3"), nil
}

func openReadOnly(path string) (*sql.DB, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoData
	} else if err != nil {
		return nil, err
	}
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() +
		fmt.Sprintf("?mode=ro&_pragma=busy_timeout(%d)&_pragma=query_only(1)", sqliteBusyTimeoutMs)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func classify(path string, err error) error {
	if err == nil {
		return nil
	}
	if _, statErr := os.Stat(path + "-wal"); errors.Is(statErr, fs.ErrNotExist) {
		return fmt.Errorf("%w: %v", ErrNoWAL, err)
	}
	return err
}

func (n Nanobot) LoadCalls(ctx context.Context, since time.Time) (calls []Call, err error) {
	path := n.LLMUsagePath()
	db, err := openReadOnly(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	defer func() { err = classify(path, err) }()
	rows, err := db.QueryContext(ctx, `
		select started_at_ms, duration_ms, model, source, finish_reason,
			coalesce(input_tokens, 0), coalesce(output_tokens, 0),
			coalesce(cache_read_tokens, 0), coalesce(cache_write_tokens, 0),
			coalesce(error_status_code, 0), coalesce(error_kind, '')
		from llm_calls
		where started_at_ms >= ?
		order by started_at_ms, id`, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c Call
		var startMs, durMs int64
		if err := rows.Scan(&startMs, &durMs, &c.Model, &c.Source, &c.FinishReason,
			&c.Usage.Input, &c.Usage.Output, &c.Usage.CacheRead, &c.Usage.CacheWrite,
			&c.ErrorStatus, &c.ErrorKind); err != nil {
			return nil, err
		}
		c.StartedAt = time.UnixMilli(startMs)
		c.Duration = time.Duration(durMs) * time.Millisecond
		calls = append(calls, c)
	}
	return calls, rows.Err()
}

type messageRow struct {
	session  string
	role     string
	stamp    string
	latency  sql.NullInt64
	hidden   bool
	content  sql.NullString
	toolJSON sql.NullString
}

func (n Nanobot) LoadTurns(ctx context.Context) (turns []Turn, err error) {
	path, err := n.SessionsPath()
	if err != nil {
		return nil, err
	}
	db, err := openReadOnly(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	defer func() { err = classify(path, err) }()
	rows, err := db.QueryContext(ctx, `
		select m.session_key,
			coalesce(json_extract(m.record, '$.role'), ''),
			coalesce(json_extract(m.record, '$.timestamp'), ''),
			json_extract(m.record, '$.latency_ms'),
			json_type(m.record, '$._hidden_history') is not null
				or json_type(m.record, '$._automation_turn') is not null
				or json_type(m.record, '$._cron_turn') is not null,
			case when json_extract(m.record, '$.role') = 'user' and m.session_key like 'telegram:%' then
				case json_type(m.record, '$.content')
					when 'text' then json_extract(m.record, '$.content')
					when 'array' then (
						select group_concat(json_extract(value, '$.text'), char(10))
						from json_each(m.record, '$.content')
						where json_extract(value, '$.type') = 'text')
				end
			end,
			case when json_extract(m.record, '$.role') = 'assistant' then (
				select json_group_array(json_extract(value, '$.function.name'))
				from json_each(m.record, '$.tool_calls'))
			end
		from messages m
		where m.position > (select max(position) from messages x where x.session_key = m.session_key) - ?
		order by m.session_key, m.position`, messagesPerSession)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var msgs []messageRow
	for rows.Next() {
		var r messageRow
		if err := rows.Scan(&r.session, &r.role, &r.stamp, &r.latency, &r.hidden, &r.content, &r.toolJSON); err != nil {
			return nil, err
		}
		msgs = append(msgs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return assembleTurns(msgs), nil
}

func assembleTurns(msgs []messageRow) []Turn {
	var turns []Turn
	var cur *Turn
	var curSession string
	flush := func() {
		if cur != nil && (cur.Finished || len(cur.Rounds) > 0 || !cur.automated) {
			turns = append(turns, *cur)
		}
		cur = nil
	}
	for _, m := range msgs {
		if m.session != curSession {
			flush()
			curSession = m.session
		}
		switch m.role {
		case "user":
			start, ok := parseStamp(m.stamp)
			if !ok {
				continue
			}
			flush()
			cur = &Turn{Start: start, Channel: channelOf(m.session), automated: m.hidden}
			if m.hidden {
				cur.Channel = "automation"
			} else if m.content.Valid {
				cur.Preview, cur.Reply = Preview(m.content.String)
			}
		case "assistant":
			if cur == nil {
				continue
			}
			if m.toolJSON.Valid {
				var names []string
				if json.Unmarshal([]byte(m.toolJSON.String), &names) == nil && len(names) > 0 {
					cur.Rounds = append(cur.Rounds, ToolRound{Names: names})
				}
			}
			if m.latency.Valid {
				cur.End = cur.Start.Add(time.Duration(m.latency.Int64) * time.Millisecond)
				cur.Finished = true
			}
		}
	}
	flush()
	return turns
}

func channelOf(sessionKey string) string {
	channel, _, _ := strings.Cut(sessionKey, ":")
	return channel
}

func parseStamp(s string) (time.Time, bool) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true
	}
	if t, err := time.ParseInLocation("2006-01-02T15:04:05.999999999", s, time.UTC); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func Preview(content string) (string, bool) {
	if i := strings.LastIndex(content, runtimeContextTag); i >= 0 {
		content = content[:i]
	}
	content = strings.TrimSpace(content)
	reply := strings.HasPrefix(content, replyTagPrefix)
	if reply {
		i := strings.LastIndex(content, "]\n")
		if i < 0 || strings.HasSuffix(content, "]") {
			return "", true
		}
		content = content[i+2:]
	}
	content = strings.Join(strings.FieldsFunc(content, unicode.IsSpace), " ")
	if utf8.RuneCountInString(content) > PreviewRunes {
		r := []rune(content)
		content = strings.TrimRightFunc(string(r[:PreviewRunes-1]), unicode.IsSpace) + "…"
	}
	return content, reply
}

func Attribute(turns []Turn, calls []Call, prices Prices, now time.Time) []Turn {
	sort.SliceStable(turns, func(i, j int) bool { return turns[i].Start.Before(turns[j].Start) })
	for _, c := range calls {
		if c.Source == "dream" {
			continue
		}
		i := sort.Search(len(turns), func(i int) bool { return turns[i].Start.After(c.StartedAt) }) - 1
		if i < 0 {
			continue
		}
		end := turnEnd(turns, i, now)
		if c.StartedAt.After(end.Add(time.Second)) {
			continue
		}
		turns[i].Calls = append(turns[i].Calls, c)
	}
	for i := range turns {
		settle(&turns[i], prices, now)
	}
	return turns
}

func turnEnd(turns []Turn, i int, now time.Time) time.Time {
	if turns[i].Finished {
		return turns[i].End
	}
	if i+1 < len(turns) {
		return turns[i+1].Start
	}
	return now
}

func settle(t *Turn, prices Prices, now time.Time) {
	var requests []int
	for i, c := range t.Calls {
		t.Usage.Add(c.Usage)
		if cost, ok := prices.Cost(c.Model, c.Usage); ok {
			t.Cost += cost
		} else if c.Usage != (Usage{}) {
			t.Unpriced++
		}
		if c.FinishReason == "tool_calls" {
			requests = append(requests, i)
		}
	}
	for r := range t.Rounds {
		if r >= len(requests) || requests[r]+1 >= len(t.Calls) {
			continue
		}
		req, next := t.Calls[requests[r]], t.Calls[requests[r]+1]
		gap := next.StartedAt.Sub(req.StartedAt.Add(req.Duration))
		if gap >= 0 {
			t.Rounds[r].Duration, t.Rounds[r].Known = gap, true
		}
	}
	t.Outcome, t.Failed = outcome(t, now)
}

func outcome(t *Turn, now time.Time) (string, bool) {
	running := !t.Finished && now.Sub(t.Start) < inProgressWindow
	if len(t.Calls) == 0 {
		switch {
		case t.Finished:
			return "ok, no model call", false
		case running:
			return "in progress", false
		}
		return "unfinished", true
	}
	last := t.Calls[len(t.Calls)-1]
	switch last.FinishReason {
	case "error", "cancelled":
		return "error: " + last.ErrorLabel(), true
	case "length":
		return "hit max tokens", true
	case "refusal", "content_filter":
		return last.FinishReason, true
	}
	if running {
		return "in progress", false
	}
	if !t.Finished {
		return "unfinished", true
	}
	retries := 0
	for _, c := range t.Calls {
		if c.Failed() {
			retries++
		}
	}
	if retries > 0 {
		return fmt.Sprintf("ok after %d failed call(s)", retries), false
	}
	return "ok", false
}
