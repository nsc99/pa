package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nsc99/pa/internal/config"
	"github.com/nsc99/pa/internal/dbtest"
	"github.com/nsc99/pa/internal/telegram"
)

func TestMain(m *testing.M) { dbtest.Main(m) }

type fakeTelegram struct {
	mu       sync.Mutex
	messages []map[string]any
	getMe    int
}

func (f *fakeTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/sendMessage"):
		var params map[string]any
		_ = json.NewDecoder(r.Body).Decode(&params)
		f.messages = append(f.messages, params)
		_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":1}}`)
	case strings.HasSuffix(r.URL.Path, "/getMe"):
		f.getMe++
		_, _ = io.WriteString(w, `{"ok":true,"result":{"id":1,"is_bot":true}}`)
	default:
		http.NotFound(w, r)
	}
}

func testApp(t *testing.T) (*App, *fakeTelegram, *httptest.Server) {
	t.Helper()
	loc, _ := time.LoadLocation("Europe/Berlin")
	fake := &fakeTelegram{}
	tgServer := httptest.NewServer(fake)
	t.Cleanup(tgServer.Close)
	tg := &telegram.Client{BaseURL: tgServer.URL, Token: "1:test", HTTP: tgServer.Client()}
	a := New(config.Config{TelegramUserID: 4242, DefaultLocation: loc}, dbtest.New(t), tg)
	server := httptest.NewServer(a.Handler())
	t.Cleanup(server.Close)
	return a, fake, server
}

func connect(t *testing.T, url string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: url}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

func call(t *testing.T, s *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

func TestReminderEndToEnd(t *testing.T) {
	a, fake, server := testApp(t)
	ctx := context.Background()
	session := connect(t, server.URL+"/routines/mcp")

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	want := []string{"reminder_create", "reminder_done", "reminder_list", "reminder_update", "routine_approve", "routine_cancel", "routine_draft", "routine_list", "todo_add", "todo_list", "todo_update"}
	if !slices.Equal(names, want) {
		t.Fatalf("tools %v, want %v", names, want)
	}

	at := time.Now().In(a.Config.DefaultLocation).Add(time.Hour).Truncate(time.Minute)
	text, isErr := call(t, session, "reminder_create", map[string]any{"title": "Call the dentist", "at": at.Format("2006-01-02T15:04"), "nag_every": "30m"})
	if isErr || !strings.Contains(text, at.Format("Mon 2 Jan")) || !strings.Contains(text, at.Format("15:04")) {
		t.Fatalf("create: %q", text)
	}
	if text, isErr := call(t, session, "reminder_create", map[string]any{"title": "x", "at": "tomorrow"}); !isErr || !strings.Contains(text, "YYYY-MM-DD") {
		t.Fatalf("invalid time should be a tool error the model can read, got %q", text)
	}
	if _, isErr := call(t, session, "reminder_create", map[string]any{"at": "2030-01-01T10:00"}); !isErr {
		t.Fatal("missing title accepted")
	}

	a.Scheduler.Now = func() time.Time { return at.Add(10 * time.Second) }
	a.Scheduler.Tick(ctx)
	if pending, err := a.Sender.Deliver(ctx); err != nil || pending {
		t.Fatalf("deliver: pending %v, %v", pending, err)
	}
	if len(fake.messages) != 1 || fake.messages[0]["chat_id"] != float64(4242) || fake.messages[0]["text"] != "⏰ Call the dentist (#1)" {
		t.Fatalf("telegram got %v", fake.messages)
	}

	text, _ = call(t, session, "reminder_done", map[string]any{"id": 1})
	if !strings.Contains(text, "is finished") {
		t.Fatalf("done: %q", text)
	}
	text, _ = call(t, session, "todo_add", map[string]any{"title": "Buy milk", "due_on": "2030-01-02"})
	if text != `Added #1 "Buy milk", due Wed 2 Jan 2030` {
		t.Fatalf("todo_add: %q", text)
	}

	metricsServer := httptest.NewServer(a.MetricsHandler())
	defer metricsServer.Close()
	metrics := get(t, metricsServer.URL+"/metrics")
	for _, re := range []string{
		`(?m)^assistant_telegram_last_success_timestamp_seconds [1-9]`,
		`(?m)^assistant_schedules_overdue 0$`,
		`(?m)^assistant_routine_step_failures_total 0$`,
		`(?m)^assistant_runs_failed_total 0$`,
		`(?m)^assistant_outbox_failed_total 0$`,
	} {
		if !regexp.MustCompile(re).MatchString(metrics) {
			t.Errorf("metrics missing %s", re)
		}
	}
}

func TestOverdueMetricAndHealth(t *testing.T) {
	a, _, server := testApp(t)
	ctx := context.Background()
	if body := get(t, server.URL+"/healthz"); body != "ok\n" {
		t.Fatalf("healthz %q", body)
	}

	if _, err := a.Pool.Exec(ctx, `insert into schedules (kind, title, next_at) values ('reminder', 'x', now() - interval '10 minutes'),
		('routine', 'unapproved', now() - interval '1 hour')`); err != nil {
		t.Fatal(err)
	}
	metricsServer := httptest.NewServer(a.MetricsHandler())
	defer metricsServer.Close()
	if body := get(t, metricsServer.URL+"/healthz"); body != "ok\n" {
		t.Fatalf("metrics listener healthz %q", body)
	}
	metrics := get(t, metricsServer.URL+"/metrics")
	if !strings.Contains(metrics, "\nassistant_schedules_overdue 1\n") {
		t.Fatalf("overdue metric wrong:\n%s", metrics)
	}
	a.Pool.Close()
	resp, err := http.Get(server.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("healthz with closed pool: %d", resp.StatusCode)
	}
}

func TestStatusEndpointListsReadOnlyTools(t *testing.T) {
	_, _, server := testApp(t)
	session := connect(t, server.URL+"/status/mcp")
	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("%s is not marked read-only", tool.Name)
		}
	}
	slices.Sort(names)
	if want := []string{"anki_activity", "github_open_items"}; !slices.Equal(names, want) {
		t.Fatalf("tools %v, want %v", names, want)
	}
}

func get(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d %s", url, resp.StatusCode, body)
	}
	return string(body)
}
