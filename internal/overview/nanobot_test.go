package overview

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPreview(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
		reply          bool
	}{
		{"plain", "hello there", "hello there", false},
		{"runtime context", "hi\n\n" + runtimeContextTag + "\nCurrent project: x\n[/Runtime Context]", "hi", false},
		{"whitespace", "  a\n\tb   c ", "a b c", false},
		{"reply", "[Reply to bot: secret answer]\nthanks", "thanks", true},
		{"reply with brackets in bot text", "[Reply to bot: a]\nb]\nc]\nmine", "mine", true},
		{"reply without own text", "[Reply to bot: a]\nb]", "", true},
		{"reply ending in bracket", "[Reply to bot: a]\n[x]", "", true},
		{"reply tag only", "[Reply to bot: only]", "", true},
		{"reply quoting the runtime context tag", "[Reply to bot: see " + runtimeContextTag + " leaked bot text]\nmine\n\n" + runtimeContextTag + "\nCurrent project: x\n[/Runtime Context]", "mine", true},
		{"long", strings.Repeat("ab ", 40), strings.TrimSpace(strings.Repeat("ab ", 27))[:79] + "…", false},
		{"runes", strings.Repeat("ä", 100), strings.Repeat("ä", 79) + "…", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, reply := Preview(tc.in)
			if got != tc.want || reply != tc.reply {
				t.Fatalf("Preview(%q) = %q, %v; want %q, %v", tc.in, got, reply, tc.want, tc.reply)
			}
		})
	}
}

func loadFixture(t *testing.T, f *fixture, now time.Time) []Turn {
	t.Helper()
	n := Nanobot{DataDir: f.dir}
	calls, err := n.LoadCalls(context.Background(), t0.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	turns, err := n.LoadTurns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return Attribute(turns, calls, testPrices, now)
}

func TestTurns(t *testing.T) {
	f := newFixture(t)
	f.standard()
	turns := loadFixture(t, f, t0.Add(2*time.Hour))
	if len(turns) != 5 {
		t.Fatalf("got %d turns, want 5: %+v", len(turns), turns)
	}
	a, b, c, d, sub := turns[0], turns[1], turns[2], turns[3], turns[4]

	if a.Channel != "telegram" || a.Preview != "please list my reminders" || a.Reply || a.Outcome != "ok" || a.Failed {
		t.Fatalf("turn a: %+v", a)
	}
	if len(a.Rounds) != 1 || strings.Join(a.Rounds[0].Names, ",") != "mcp_routines_reminder_list" || !a.Rounds[0].Known || a.Rounds[0].Duration != 1500*time.Millisecond {
		t.Fatalf("turn a rounds: %+v", a.Rounds)
	}
	if a.Usage != (Usage{Input: 11000, Output: 150, CacheRead: 8000, CacheWrite: 1000}) {
		t.Fatalf("turn a usage: %+v", a.Usage)
	}
	wantCost := (1000*1 + 3000*0.1 + 1000*1.25 + 50*5 + 1000*1 + 5000*0.1 + 100*5) / 1e6
	if diff := a.Cost - wantCost; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("turn a cost %v, want %v", a.Cost, wantCost)
	}
	if !a.End.Equal(t0.Add(4 * time.Second)) {
		t.Fatalf("turn a end %v", a.End)
	}

	if !b.Reply || b.Preview != "yes do it" || b.Outcome != "error: overloaded" || !b.Failed || len(b.Calls) != 2 {
		t.Fatalf("turn b: %+v", b)
	}

	if c.Preview != "what is in this photo? word and a very long question that goes on and on beyond…" || c.Unpriced != 1 || c.Cost != 0 || len(c.Calls) != 1 {
		t.Fatalf("turn c: %q %+v", c.Preview, c)
	}

	if d.Outcome != "unfinished" || !d.Failed || d.Preview != "an unfinished question" {
		t.Fatalf("turn d: %+v", d)
	}

	if sub.Channel != "subagent" || sub.Preview != "" {
		t.Fatalf("subagent turn must have no preview: %+v", sub)
	}
}

func TestTurnInProgress(t *testing.T) {
	f := newFixture(t)
	f.standard()
	turns := loadFixture(t, f, t0.Add(32*time.Minute))
	if d := turns[3]; d.Outcome != "in progress" || d.Failed {
		t.Fatalf("turn d: %+v", d)
	}
}

func TestMissingDatabases(t *testing.T) {
	n := Nanobot{DataDir: t.TempDir()}
	if _, err := n.LoadCalls(context.Background(), t0); !errors.Is(err, ErrNoData) {
		t.Fatalf("LoadCalls: %v", err)
	}
	if _, err := n.LoadTurns(context.Background()); !errors.Is(err, ErrNoData) {
		t.Fatalf("LoadTurns: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(n.DataDir, "workspace", ".nanobot"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(n.DataDir, "workspace", ".nanobot", "workspace-id"), []byte("../../etc"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := n.LoadTurns(context.Background()); err == nil || errors.Is(err, ErrNoData) {
		t.Fatalf("a malformed workspace-id must fail: %v", err)
	}
}

func TestReaderNeverBlocksWriter(t *testing.T) {
	f := newFixture(t)
	f.standard()
	n := Nanobot{DataDir: f.dir}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	var readErr error
	reads := 0
	wg.Add(1)
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			if _, err := n.LoadCalls(context.Background(), t0.Add(-time.Hour)); err != nil {
				readErr = err
				return
			}
			if _, err := n.LoadTurns(context.Background()); err != nil {
				readErr = err
				return
			}
			reads++
		}
	}()
	writes := 0
	for ctx.Err() == nil {
		f.call(fixtureCall{start: t0.Add(time.Duration(writes) * time.Millisecond), finish: "stop", in: 1, out: 1})
		f.message("telegram:chat-a", map[string]any{"role": "user", "timestamp": stamp(t0), "content": "x"})
		writes++
	}
	wg.Wait()
	if readErr != nil {
		t.Fatalf("reader failed after %d reads: %v", reads, readErr)
	}
	if reads == 0 || writes == 0 {
		t.Fatalf("reads %d, writes %d", reads, writes)
	}
}

func TestReaderDoesNotWriteTheDatabase(t *testing.T) {
	f := newFixture(t)
	f.standard()
	path := filepath.Join(f.dir, "llm_usage.sqlite3")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := openReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := reader.QueryRow("select count(*) from llm_calls").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := f.usage.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Exec("insert into llm_calls (started_at_ms, duration_ms, provider, model, source, stream, finish_reason) values (1, 1, 'p', 'm', 'user', 0, 'stop')"); err == nil {
		t.Fatal("read-only connection accepted an insert")
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("closing the reader as the last connection changed the database file")
	}
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Fatalf("the reader removed or never saw the WAL: %v", err)
	}
}

func TestClosedDatabaseOnReadOnlyFiles(t *testing.T) {
	f := newFixture(t)
	f.standard()
	if err := f.usage.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.sessions.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "llm_usage.sqlite3-wal")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("closing the last writer must remove the WAL: %v", err)
	}
	var dirs []string
	err := filepath.WalkDir(f.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		return os.Chmod(path, 0o444)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, d := range dirs {
			_ = os.Chmod(d, 0o755)
		}
	})
	n := Nanobot{DataDir: f.dir}
	if _, err := n.LoadCalls(context.Background(), t0); !errors.Is(err, ErrNoWAL) {
		t.Fatalf("LoadCalls: %v", err)
	}
	if _, err := n.LoadTurns(context.Background()); !errors.Is(err, ErrNoWAL) {
		t.Fatalf("LoadTurns: %v", err)
	}
}
