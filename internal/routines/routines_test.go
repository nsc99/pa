package routines

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/nsc99/pa/internal/dbtest"
	"github.com/nsc99/pa/internal/hass"
)

func TestMain(m *testing.M) { dbtest.Main(m) }

const token = "test-ha-token"

type haCall struct {
	Tool string
	Args map[string]any
}

type fakeHA struct {
	mu      sync.Mutex
	calls   []haCall
	states  map[string]string
	fail    map[string]string
	authBad int
	broken  bool
}

func (f *fakeHA) record(tool string, args map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, haCall{tool, args})
}

func (f *fakeHA) toolCalls() []haCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []haCall
	for _, c := range f.calls {
		if c.Tool != hass.LiveContextTool {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeHA) intent(name string) mcp.ToolHandler {
	return func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args map[string]any
		_ = json.Unmarshal(req.Params.Arguments, &args)
		f.record(name, args)
		f.mu.Lock()
		failure, failed := f.fail[name]
		f.mu.Unlock()
		if failed {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "Error calling tool: " + failure}}}, nil
		}
		reply := `{"speech":{},"response_type":"action_done","data":{"targets":[],"success":[{"name":"x","type":"entity","id":"light.x"}],"failed":[]}}`
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: reply}}}, nil
	}
}

func (f *fakeHA) liveContext(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct{ Name, Area string }
	_ = json.Unmarshal(req.Params.Arguments, &args)
	f.record(hass.LiveContextTool, map[string]any{"name": args.Name})
	f.mu.Lock()
	defer f.mu.Unlock()
	var yaml strings.Builder
	for name, state := range f.states {
		base, _, _ := strings.Cut(name, "@")
		if strings.EqualFold(base, args.Name) && (args.Area == "" || strings.HasSuffix(name, "@"+args.Area)) {
			area := "Living Room"
			if _, a, ok := strings.Cut(name, "@"); ok {
				area = a
			}
			yaml.WriteString("- names: " + base + "\n  domain: climate\n  state: '" + state + "'\n  areas: " + area + "\n")
		}
	}
	if yaml.Len() == 0 {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: `{"error": "No exposed entities matched name '` + args.Name + `'"}`}}}, nil
	}
	reply, _ := json.Marshal(map[string]string{"result": "Live Context: An overview of the areas and the devices in this smart home:\n" + yaml.String()})
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(reply)}}}, nil
}

func (f *fakeHA) start(t *testing.T) *httptest.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "home-assistant"}, nil)
	server.AddTool(&mcp.Tool{Name: "intent__HassTurnOff", InputSchema: json.RawMessage(`{"type":"object","properties":{
		"name":{"type":"string"},"area":{"type":"string"},"domain":{"type":"array","items":{"type":"string"}}}}`)}, f.intent("intent__HassTurnOff"))
	server.AddTool(&mcp.Tool{Name: "light__HassLightSet", InputSchema: json.RawMessage(`{"type":"object","properties":{
		"name":{"type":"string"},"area":{"type":"string"},"brightness":{"type":"integer","minimum":0,"maximum":100}},"required":["brightness"]}`)}, f.intent("light__HassLightSet"))
	server.AddTool(&mcp.Tool{Name: hass.LiveContextTool, InputSchema: json.RawMessage(`{"type":"object","properties":{
		"name":{"type":"string"},"area":{"type":"string"},"domain":{"anyOf":[{"type":"string"},{"type":"array","items":{"type":"string"}}]}}}`)}, f.liveContext)
	if f.broken {
		server.AddTool(&mcp.Tool{Name: "script__Broken", InputSchema: json.RawMessage(`{"type":"object","properties":{
			"x":{"$ref":"#/$defs/missing"}}}`)}, f.intent("script__Broken"))
	}
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			f.mu.Lock()
			f.authBad++
			f.mu.Unlock()
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return ts
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

type env struct {
	svc   *Service
	pool  *pgxpool.Pool
	ha    *fakeHA
	clock *clock
	loc   *time.Location
	slept []time.Duration
}

func newEnv(t *testing.T) *env {
	t.Helper()
	loc, _ := time.LoadLocation("Europe/Berlin")
	e := &env{
		pool:  dbtest.New(t),
		ha:    &fakeHA{states: map[string]string{"Heating": "heat", "Lamp@Kitchen": "on", "Lamp@Hall": "off"}, fail: map[string]string{}},
		clock: &clock{t: time.Date(2026, 12, 7, 12, 0, 0, 0, loc)},
		loc:   loc,
	}
	ts := e.ha.start(t)
	e.svc = &Service{
		Pool: e.pool, HA: &hass.Client{URL: ts.URL, Token: token, HTTP: ts.Client()}, DefaultLoc: loc, Now: e.clock.Now,
		StepFailures: prometheus.NewCounter(prometheus.CounterOpts{Name: "steps"}),
		RunsFailed:   prometheus.NewCounter(prometheus.CounterOpts{Name: "runs"}),
	}

	e.svc.Sleep = func(ctx context.Context, d time.Duration) error {
		e.slept = append(e.slept, d)
		e.clock.Set(e.clock.Now().Add(d))
		return ctx.Err()
	}
	return e
}

func (e *env) outbox(t *testing.T) []string {
	t.Helper()
	rows, _ := e.pool.Query(context.Background(), `select text from outbox order by id`)
	texts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return texts
}

var codeRE = regexp.MustCompile(`^Code for routine #(\d+) \(type it, do not reply to this message\): ([A-Z]{4})$`)

func (e *env) draftApproved(t *testing.T, in DraftInput) int64 {
	t.Helper()
	ctx := context.Background()
	if in.At == "" {
		in.At = "2026-12-07T22:30"
	}
	if in.Title == "" {
		in.Title = "Evening"
	}
	if _, err := e.svc.Draft(ctx, in); err != nil {
		t.Fatal(err)
	}
	texts := e.outbox(t)
	m := codeRE.FindStringSubmatch(texts[len(texts)-1])
	if m == nil {
		t.Fatalf("no code in %q", texts[len(texts)-1])
	}
	var id int64
	_ = json.Unmarshal([]byte(m[1]), &id)
	if _, err := e.svc.Approve(ctx, ApproveInput{ID: id, Code: strings.ToLower(m[2])}); err != nil {
		t.Fatal(err)
	}
	return id
}

func (e *env) fire(t *testing.T, at time.Time) {
	t.Helper()
	e.clock.Set(at)
	if err := e.svc.FireDue(context.Background(), at); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
}

func ptr[T any](v T) *T { return &v }

func TestDraftValidatesAgainstHomeAssistant(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	base := DraftInput{Title: "Evening", At: "2026-12-07T22:30", RRule: "FREQ=DAILY", OnError: "continue"}
	for _, tc := range []struct {
		steps []Step
		want  string
	}{
		{[]Step{{Tool: "intent__HassUnlock", Args: map[string]any{"name": "Door"}}}, `no tool "intent__HassUnlock"; available: homeassistant__GetLiveContext, intent__HassTurnOff, light__HassLightSet`},
		{[]Step{{Tool: "light__HassLightSet", Args: map[string]any{"area": "Kitchen"}}}, "do not match its schema"},
		{[]Step{{Tool: "light__HassLightSet", Args: map[string]any{"brightness": "high"}}}, "do not match its schema"},
		{[]Step{{OnlyIf: &Condition{Name: "Lamp", State: "on"}}}, "matches several entities"},
		{[]Step{{OnlyIf: &Condition{Name: "Sauna", State: "on"}}}, "No exposed entities matched name 'Sauna'"},
		{[]Step{{Wait: "1h"}, {Wait: "90m"}}, "waits add up to 2h30m"},
		{[]Step{{Wait: "10m", Message: "x"}}, "exactly one of"},
		{nil, "at least one step"},
	} {
		in := base
		in.Steps = tc.steps
		if _, err := e.svc.Draft(ctx, in); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("steps %+v: error %v, want %q", tc.steps, err, tc.want)
		}
	}
	in := base
	in.OnError = ""
	in.Steps = []Step{{Wait: "1m"}}
	if _, err := e.svc.Draft(ctx, in); err == nil || !strings.Contains(err.Error(), "on_error") {
		t.Errorf("missing on_error: %v", err)
	}
	if texts := e.outbox(t); len(texts) != 0 {
		t.Fatalf("invalid drafts sent %v", texts)
	}
	if e.ha.authBad != 0 {
		t.Fatal("client did not send the bearer token")
	}
}

func TestDraftSendsCodeOnlyToTelegram(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	result, err := e.svc.Draft(ctx, DraftInput{
		Title: "Evening", At: "2026-12-07T22:30", RRule: "FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR", OnError: "continue",
		Steps: []Step{
			{Tool: "intent__HassTurnOff", Args: map[string]any{"area": "Living Room", "domain": []string{"light"}}},
			{Wait: "600s"},
			{OnlyIf: &Condition{Name: "heating", State: "heat"}},
			{Tool: "light__HassLightSet", Args: map[string]any{"area": "Bedroom", "brightness": 20}},
			{Message: "Good night"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	texts := e.outbox(t)
	if len(texts) != 2 {
		t.Fatalf("outbox %v", texts)
	}
	preview := texts[0]
	m := codeRE.FindStringSubmatch(texts[1])
	if m == nil || strings.Contains(result, m[2]) || !strings.Contains(result, "Draft #1") {
		t.Fatalf("result %q must name the draft but not the code; code message %q", result, texts[1])
	}
	if strings.Contains(preview, m[2]) || !strings.HasSuffix(preview, "To approve, write: approve 1 <code from the next message>") {
		t.Fatalf("a reply to the preview must not carry the code: %q", preview)
	}
	for _, want := range []string{
		`New routine #1 "Evening"`,
		"Mon 7 Dec, 22:30, repeats FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR (then Tue 8 Dec, 22:30; Wed 9 Dec, 22:30)",
		`1. intent__HassTurnOff {"area":"Living Room","domain":["light"]}`,
		"2. wait 10m",
		"3. only if heating is heat, otherwise stop (Heating (climate in Living Room), now heat)",
		`5. message: "Good night"`,
		"If a step fails: continue",
	} {
		if !strings.Contains(preview, want) {
			t.Errorf("preview lacks %q:\n%s", want, preview)
		}
	}

	e.fire(t, time.Date(2026, 12, 7, 22, 30, 5, 0, e.loc))
	if calls := e.ha.toolCalls(); len(calls) != 0 {
		t.Fatalf("unapproved draft ran: %v", calls)
	}
	list, _ := e.svc.List(ctx)
	if !strings.Contains(list, "draft, waiting for the approval code") {
		t.Fatalf("list: %s", list)
	}
}

func TestApprove(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	in := DraftInput{Title: "Evening", At: "2026-12-07T22:30", OnError: "stop", Steps: []Step{{Message: "hi"}}}
	if _, err := e.svc.Draft(ctx, in); err != nil {
		t.Fatal(err)
	}
	code := codeRE.FindStringSubmatch(e.outbox(t)[1])[2]
	wrong := "ZZZZ"
	if code == wrong {
		wrong = "YYYY"
	}
	if _, err := e.svc.Approve(ctx, ApproveInput{ID: 1, Code: wrong}); err == nil || !strings.Contains(err.Error(), "wrong code") {
		t.Fatalf("wrong code: %v", err)
	}
	res, err := e.svc.Approve(ctx, ApproveInput{ID: 1, Code: " " + strings.ToLower(code) + " "})
	if err != nil || !strings.Contains(res, "Approved") || !strings.Contains(res, "Mon 7 Dec, 22:30") {
		t.Fatalf("approve: %q %v", res, err)
	}
	if _, err := e.svc.Approve(ctx, ApproveInput{ID: 1, Code: code}); err == nil || !strings.Contains(err.Error(), "already approved") {
		t.Fatalf("second approve: %v", err)
	}

	if _, err := e.svc.Draft(ctx, in); err != nil {
		t.Fatal(err)
	}
	code = codeRE.FindStringSubmatch(e.outbox(t)[3])[2]
	wrong = "ZZZZ"
	if code == wrong {
		wrong = "YYYY"
	}
	for i := range MaxApprovalAttempts {
		_, err := e.svc.Approve(ctx, ApproveInput{ID: 2, Code: wrong})
		if i == MaxApprovalAttempts-1 && (err == nil || !strings.Contains(err.Error(), "discarded")) {
			t.Fatalf("attempt %d: %v", i+1, err)
		}
	}
	if _, err := e.svc.Approve(ctx, ApproveInput{ID: 2, Code: code}); err == nil || !strings.Contains(err.Error(), "discarded") {
		t.Fatalf("right code after discard: %v", err)
	}

	in.Replaces = 1
	in.Title = "Evening v2"
	e.draftApproved(t, in)
	list, _ := e.svc.List(ctx)
	if strings.Contains(list, "#1 ") || !strings.Contains(list, `Routine #3 "Evening v2" (replaces #1)`) {
		t.Fatalf("list after replace: %s", list)
	}
	if _, err := e.svc.Draft(ctx, in); err == nil || !strings.Contains(err.Error(), "not an active approved routine") {
		t.Fatalf("replacing a replaced routine: %v", err)
	}
	if res, err := e.svc.Cancel(ctx, 3); err != nil || !strings.Contains(res, "Cancelled routine #3") {
		t.Fatalf("cancel: %q %v", res, err)
	}
}

func TestRunStepsWithoutModel(t *testing.T) {
	e := newEnv(t)
	id := e.draftApproved(t, DraftInput{RRule: "FREQ=DAILY", OnError: "continue", Steps: []Step{
		{Tool: "intent__HassTurnOff", Args: map[string]any{"area": "Living Room", "domain": []string{"light"}}},
		{Wait: "10m"},
		{Tool: "light__HassLightSet", Args: map[string]any{"area": "Bedroom", "brightness": 20}},
		{OnlyIf: &Condition{Name: "Heating", State: "HEAT"}},
		{Message: "Lights are off"},
	}})
	sent := len(e.outbox(t))
	e.fire(t, time.Date(2026, 12, 7, 22, 30, 10, 0, e.loc))

	calls := e.ha.toolCalls()
	if len(calls) != 2 || calls[0].Tool != "intent__HassTurnOff" || calls[1].Tool != "light__HassLightSet" || calls[1].Args["brightness"] != float64(20) {
		t.Fatalf("HA calls %+v", calls)
	}
	if len(e.slept) != 1 || e.slept[0] != 10*time.Minute {
		t.Fatalf("slept %v", e.slept)
	}
	if texts := e.outbox(t)[sent:]; len(texts) != 1 || texts[0] != "Lights are off" {
		t.Fatalf("messages %v", texts)
	}
	var outcome string
	var results []entry
	var next time.Time
	ctx := context.Background()
	_ = e.pool.QueryRow(ctx, `select outcome, step_results from routine_runs`).Scan(&outcome, &results)
	_ = e.pool.QueryRow(ctx, `select next_at from schedules where id = $1`, id).Scan(&next)
	if outcome != "ok" || len(results) != 5 || results[1].Until == nil || results[3].Result != "Heating (climate in Living Room) is heat" {
		t.Fatalf("outcome %s, results %+v", outcome, results)
	}
	if !next.Equal(time.Date(2026, 12, 8, 22, 30, 0, 0, e.loc)) {
		t.Fatalf("next_at %v", next)
	}
	list, _ := e.svc.List(ctx)
	if !strings.Contains(list, "last run: Mon 7 Dec, 22:30, ok") {
		t.Fatalf("list: %s", list)
	}
}

func TestConditionUnmetEndsRun(t *testing.T) {
	e := newEnv(t)
	e.draftApproved(t, DraftInput{OnError: "stop", Steps: []Step{
		{OnlyIf: &Condition{Name: "Lamp", Area: "Hall", State: "on"}},
		{Tool: "intent__HassTurnOff", Args: map[string]any{"name": "Lamp"}},
	}})
	e.fire(t, time.Date(2026, 12, 7, 22, 30, 10, 0, e.loc))
	if calls := e.ha.toolCalls(); len(calls) != 0 {
		t.Fatalf("ran despite unmet condition: %v", calls)
	}
	var outcome string
	_ = e.pool.QueryRow(context.Background(), `select outcome from routine_runs`).Scan(&outcome)
	if outcome != "ok" {
		t.Fatalf("outcome %s", outcome)
	}
}

func TestFailedStep(t *testing.T) {
	for _, onError := range []string{"continue", "stop"} {
		t.Run(onError, func(t *testing.T) {
			e := newEnv(t)
			e.draftApproved(t, DraftInput{OnError: onError, Steps: []Step{
				{Tool: "intent__HassTurnOff", Args: map[string]any{"area": "Attic"}},
				{Message: "after"},
			}})
			e.ha.fail["intent__HassTurnOff"] = "no area named Attic"
			sent := len(e.outbox(t))
			e.fire(t, time.Date(2026, 12, 7, 22, 30, 10, 0, e.loc))
			texts := e.outbox(t)[sent:]
			want := `⚠️ Routine #1 "Evening", step 1 (intent__HassTurnOff {"area":"Attic"}) failed: Error calling tool: no area named Attic`
			if len(texts) == 0 || !strings.HasPrefix(texts[0], want) {
				t.Fatalf("messages %q", texts)
			}
			var outcome string
			_ = e.pool.QueryRow(context.Background(), `select outcome from routine_runs`).Scan(&outcome)
			steps := testutil.ToFloat64(e.svc.StepFailures)
			runs := testutil.ToFloat64(e.svc.RunsFailed)
			if onError == "continue" {
				if len(texts) != 2 || texts[1] != "after" || outcome != "errors" || steps != 1 || runs != 0 {
					t.Fatalf("messages %q, outcome %s, metrics %v/%v", texts, outcome, steps, runs)
				}
			} else if len(texts) != 1 || !strings.HasSuffix(texts[0], "The remaining steps did not run.") || outcome != "failed" || steps != 1 || runs != 1 {
				t.Fatalf("messages %q, outcome %s, metrics %v/%v", texts, outcome, steps, runs)
			}
		})
	}
}

func TestLateRoutineIsSkipped(t *testing.T) {
	e := newEnv(t)
	id := e.draftApproved(t, DraftInput{RRule: "FREQ=DAILY", OnError: "stop", Steps: []Step{{Tool: "intent__HassTurnOff", Args: map[string]any{"name": "x"}}}})
	sent := len(e.outbox(t))
	e.fire(t, time.Date(2026, 12, 7, 23, 1, 0, 0, e.loc))
	if calls := e.ha.toolCalls(); len(calls) != 0 {
		t.Fatalf("late routine ran: %v", calls)
	}
	texts := e.outbox(t)[sent:]
	if len(texts) != 1 || !strings.Contains(texts[0], `Routine #1 "Evening" skipped: it was due Mon 7 Dec, 22:30`) {
		t.Fatalf("messages %q", texts)
	}
	var next time.Time
	_ = e.pool.QueryRow(context.Background(), `select next_at from schedules where id = $1`, id).Scan(&next)
	if !next.Equal(time.Date(2026, 12, 8, 22, 30, 0, 0, e.loc)) || testutil.ToFloat64(e.svc.RunsFailed) != 1 {
		t.Fatalf("next_at %v, runs failed %v", next, testutil.ToFloat64(e.svc.RunsFailed))
	}

	e.fire(t, time.Date(2026, 12, 8, 22, 59, 0, 0, e.loc))
	if calls := e.ha.toolCalls(); len(calls) != 1 {
		t.Fatalf("calls %v", calls)
	}
}

func (e *env) insertRun(t *testing.T, id int64, due time.Time, results []entry) {
	t.Helper()
	raw, _ := json.Marshal(results)
	if _, err := e.pool.Exec(context.Background(), `insert into routine_runs (schedule_id, due_at, started_at, step_results) values ($1, $2, $2, $3)`, id, due, raw); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryAfterRestart(t *testing.T) {
	steps := []Step{
		{Tool: "intent__HassTurnOff", Args: map[string]any{"name": "Lamp"}},
		{Wait: "10m"},
		{Message: "done"},
	}
	due := time.Date(2026, 12, 7, 22, 30, 0, 0, time.UTC)

	t.Run("tool call without result stops", func(t *testing.T) {
		e := newEnv(t)
		id := e.draftApproved(t, DraftInput{At: "2026-12-08T22:30", OnError: "continue", Steps: steps})
		e.insertRun(t, id, due, []entry{{Step: 1, Status: "started", StartedAt: due}})
		sent := len(e.outbox(t))
		e.fire(t, due.Add(time.Minute))
		texts := e.outbox(t)[sent:]
		if len(e.ha.toolCalls()) != 0 || len(texts) != 1 || !strings.Contains(texts[0], "restarted during step 1 (intent__HassTurnOff") {
			t.Fatalf("calls %v, messages %q", e.ha.toolCalls(), texts)
		}
	})

	t.Run("wait resumes until its end", func(t *testing.T) {
		e := newEnv(t)
		id := e.draftApproved(t, DraftInput{At: "2026-12-08T22:30", OnError: "continue", Steps: steps})
		until := due.Add(10 * time.Minute)
		end := due
		e.insertRun(t, id, due, []entry{
			{Step: 1, Status: "ok", StartedAt: due, FinishedAt: &end},
			{Step: 2, Status: "started", StartedAt: due, Until: &until},
		})
		sent := len(e.outbox(t))
		e.fire(t, due.Add(4*time.Minute))
		texts := e.outbox(t)[sent:]
		if len(e.ha.toolCalls()) != 0 || len(e.slept) != 1 || e.slept[0] != 6*time.Minute || len(texts) != 1 || texts[0] != "done" {
			t.Fatalf("calls %v, slept %v, messages %q", e.ha.toolCalls(), e.slept, texts)
		}
	})

	t.Run("too late to continue", func(t *testing.T) {
		e := newEnv(t)
		id := e.draftApproved(t, DraftInput{At: "2026-12-08T22:30", OnError: "continue", Steps: steps})
		until := due.Add(10 * time.Minute)
		e.insertRun(t, id, due, []entry{
			{Step: 1, Status: "ok", StartedAt: due, FinishedAt: &due},
			{Step: 2, Status: "started", StartedAt: due, Until: &until},
		})
		sent := len(e.outbox(t))
		e.fire(t, due.Add(2*time.Hour))
		texts := e.outbox(t)[sent:]
		if len(texts) != 1 || !strings.Contains(texts[0], "steps 2 to 3 did not run") {
			t.Fatalf("messages %q", texts)
		}
	})
}

func TestShutdownDuringWait(t *testing.T) {
	e := newEnv(t)
	e.draftApproved(t, DraftInput{OnError: "stop", Steps: []Step{{Wait: "5m"}, {Message: "later"}}})
	ctx, cancel := context.WithCancel(context.Background())
	e.svc.Sleep = func(ctx context.Context, _ time.Duration) error { cancel(); return ctx.Err() }
	at := time.Date(2026, 12, 7, 22, 30, 0, 0, e.loc)
	e.clock.Set(at)
	if err := e.svc.FireDue(ctx, at); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	var open bool
	_ = e.pool.QueryRow(context.Background(), `select finished_at is null from routine_runs`).Scan(&open)
	if !open {
		t.Fatal("run finished despite shutdown")
	}
	e.svc.Sleep = nil
	e.fire(t, at.Add(6*time.Minute))
	if texts := e.outbox(t); texts[len(texts)-1] != "later" {
		t.Fatalf("messages %q", texts)
	}
}

func TestConditionNumeric(t *testing.T) {
	c := Condition{Name: "t", Above: ptr(18.0), Below: ptr(22.0)}
	for state, want := range map[string]bool{"20.5": true, "18": false, "23": false} {
		if got, err := c.met(state); err != nil || got != want {
			t.Errorf("met(%s) = %v, %v", state, got, err)
		}
	}
	if _, err := c.met("unavailable"); err == nil {
		t.Error("non-numeric state accepted")
	}
}

func TestDraftSizeLimits(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	long := strings.Repeat("ü", 999)
	in := DraftInput{Title: "Long", At: "2026-12-07T22:30", OnError: "stop", Steps: []Step{{Message: long}, {Message: long}, {Message: long}, {Message: long}}}
	if _, err := e.svc.Draft(ctx, in); err == nil || !strings.Contains(err.Error(), "at most 3800") {
		t.Fatalf("long preview: %v", err)
	}
	in.Steps = []Step{{Tool: "intent__HassTurnOff", Args: map[string]any{"name": strings.Repeat("x", 600)}}}
	if _, err := e.svc.Draft(ctx, in); err == nil || !strings.Contains(err.Error(), "at most 500 bytes") {
		t.Fatalf("large args: %v", err)
	}
	var drafts int
	_ = e.pool.QueryRow(ctx, `select count(*) from schedules`).Scan(&drafts)
	if texts := e.outbox(t); len(texts) != 0 || drafts != 0 {
		t.Fatalf("rejected drafts left %d rows and messages %q", drafts, texts)
	}
}

func TestCancelStopsRunInProgress(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.draftApproved(t, DraftInput{OnError: "stop", Steps: []Step{
		{Wait: "1h"},
		{Tool: "intent__HassTurnOff", Args: map[string]any{"name": "Lamp"}},
	}})
	var result string
	e.svc.Sleep = func(ctx context.Context, d time.Duration) error {
		var err error
		if result, err = e.svc.Cancel(ctx, id); err != nil {
			t.Error(err)
		}
		e.clock.Set(e.clock.Now().Add(d))
		return nil
	}
	e.fire(t, time.Date(2026, 12, 7, 22, 30, 0, 0, e.loc))
	if calls := e.ha.toolCalls(); len(calls) != 0 {
		t.Fatalf("cancelled run still called HA: %v", calls)
	}
	var outcome string
	var results []entry
	_ = e.pool.QueryRow(ctx, `select outcome, step_results from routine_runs`).Scan(&outcome, &results)
	if outcome != "cancelled" || len(results) != 1 || results[0].Status != "started" || !strings.Contains(result, "stops before its next step") {
		t.Fatalf("outcome %s, results %+v, cancel %q", outcome, results, result)
	}
	if _, err := e.svc.Cancel(ctx, id); err == nil {
		t.Fatal("second cancel accepted")
	}
}

func TestApproveRefusesReplacingAReplacedRoutine(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	in := DraftInput{Title: "Evening", At: "2026-12-07T22:30", OnError: "stop", Steps: []Step{{Message: "hi"}}}
	old := e.draftApproved(t, in)
	in.Replaces = old
	var codes []string
	for range 2 {
		if _, err := e.svc.Draft(ctx, in); err != nil {
			t.Fatal(err)
		}
		texts := e.outbox(t)
		codes = append(codes, codeRE.FindStringSubmatch(texts[len(texts)-1])[2])
	}
	if _, err := e.svc.Approve(ctx, ApproveInput{ID: 2, Code: codes[0]}); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.Approve(ctx, ApproveInput{ID: 3, Code: codes[1]})
	if err == nil || !strings.Contains(err.Error(), "routine #1 was already replaced by #2, so draft #3 is discarded") {
		t.Fatalf("second replacement: %v", err)
	}
	var active int
	_ = e.pool.QueryRow(ctx, `select count(*) from schedules where active`).Scan(&active)
	if active != 1 {
		t.Fatalf("%d active routines, want only #2", active)
	}
}

func TestDraftsExpireAndAreCapped(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	in := DraftInput{Title: "Evening", At: "2026-12-09T22:30", OnError: "stop", Steps: []Step{{Message: "hi"}}}
	for range MaxOpenDrafts {
		if _, err := e.svc.Draft(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	codes := map[int64]string{}
	for _, text := range e.outbox(t) {
		if m := codeRE.FindStringSubmatch(text); m != nil {
			var id int64
			_ = json.Unmarshal([]byte(m[1]), &id)
			codes[id] = m[2]
		}
	}
	sent := len(e.outbox(t))
	if _, err := e.svc.Draft(ctx, in); err == nil || !strings.Contains(err.Error(), "already 3 routine drafts waiting for approval (#1, #2, #3)") {
		t.Fatalf("fourth draft: %v", err)
	}
	if len(e.outbox(t)) != sent {
		t.Fatal("refused draft sent messages")
	}
	if _, err := e.svc.Cancel(ctx, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Draft(ctx, in); err != nil {
		t.Fatalf("draft after discarding one: %v", err)
	}
	list, _ := e.svc.List(ctx)
	if !strings.Contains(list, "waiting for the approval code until Tue 8 Dec, 12:00") {
		t.Fatalf("list: %s", list)
	}

	e.clock.Set(e.clock.Now().Add(DraftTTL - time.Minute))
	if _, err := e.svc.Approve(ctx, ApproveInput{ID: 2, Code: codes[2]}); err != nil {
		t.Fatalf("approve before expiry: %v", err)
	}
	e.clock.Set(e.clock.Now().Add(2 * time.Minute))
	_, err := e.svc.Approve(ctx, ApproveInput{ID: 1, Code: codes[1]})
	if err == nil || !strings.Contains(err.Error(), "routine draft #1 expired 24h after it was drafted and is discarded") {
		t.Fatalf("approve after expiry: %v", err)
	}
	if _, err := e.svc.Approve(ctx, ApproveInput{ID: 1, Code: codes[1]}); err == nil || !strings.Contains(err.Error(), "was discarded") {
		t.Fatalf("approve after discard: %v", err)
	}
	if list, _ = e.svc.List(ctx); strings.Contains(list, "#4") || !strings.Contains(list, "Routine #2") {
		t.Fatalf("list after expiry: %s", list)
	}
	e.fire(t, e.clock.Now())
	var open int
	_ = e.pool.QueryRow(ctx, `select count(*) from schedules where active and approved_at is null or approval_code is not null`).Scan(&open)
	if open != 0 {
		t.Fatalf("%d expired drafts still open after a scheduler tick", open)
	}
	for range MaxOpenDrafts {
		if _, err := e.svc.Draft(ctx, in); err != nil {
			t.Fatalf("expired drafts still count against the cap: %v", err)
		}
	}
}

func TestUnusableToolSchemaFailsOnlyItsSteps(t *testing.T) {
	e := newEnv(t)
	e.ha.broken = true
	e.svc.HA = &hass.Client{URL: e.ha.start(t).URL, Token: token}
	ctx := context.Background()
	in := DraftInput{Title: "Evening", At: "2026-12-07T22:30", OnError: "stop", Steps: []Step{
		{Tool: "light__HassLightSet", Args: map[string]any{"area": "Kitchen", "brightness": 30}},
	}}
	if _, err := e.svc.Draft(ctx, in); err != nil {
		t.Fatalf("a broken unrelated tool blocked the draft: %v", err)
	}
	in.Steps = append(in.Steps, Step{Tool: "script__Broken", Args: map[string]any{"x": 1}})
	_, err := e.svc.Draft(ctx, in)
	if err == nil || !strings.Contains(err.Error(), "step 2: Home Assistant tool script__Broken cannot be used in a routine: unusable input schema") ||
		strings.Contains(err.Error(), "step 1") {
		t.Fatalf("draft using the broken tool: %v", err)
	}
}

func TestInvalidStoredScheduleIsReported(t *testing.T) {
	for _, tc := range []struct {
		name, column, value, want string
	}{
		{"rule", "rrule", "garbage", `its stored schedule is invalid (stored rule "garbage"`},
		{"zone", "tz", "Mars/Olympus", `its stored schedule is invalid (routine #1 has an invalid stored time zone "Mars/Olympus")`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			ctx := context.Background()
			id := e.draftApproved(t, DraftInput{RRule: "FREQ=DAILY", OnError: "stop", Steps: []Step{{Tool: "intent__HassTurnOff", Args: map[string]any{"name": "x"}}}})
			if _, err := e.pool.Exec(ctx, `update schedules set `+tc.column+` = $2 where id = $1`, id, tc.value); err != nil {
				t.Fatal(err)
			}
			list, _ := e.svc.List(ctx)
			if tc.column == "tz" && !strings.Contains(list, `invalid stored time zone "Mars/Olympus", shown in Europe/Berlin`) ||
				tc.column == "rrule" && !strings.Contains(list, "stored repeat rule is invalid") {
				t.Fatalf("list hides the invalid schedule: %s", list)
			}
			sent := len(e.outbox(t))
			e.fire(t, time.Date(2026, 12, 7, 22, 30, 5, 0, e.loc))
			texts := e.outbox(t)[sent:]
			if len(texts) != 1 || !strings.Contains(texts[0], `Routine #1 "Evening" will not run again: `+tc.want) ||
				!strings.Contains(texts[0], "The run due Mon 7 Dec, 22:30 is its last") {
				t.Fatalf("messages %q", texts)
			}
			var active bool
			_ = e.pool.QueryRow(ctx, `select active from schedules where id = $1`, id).Scan(&active)
			if calls := e.ha.toolCalls(); len(calls) != 1 || active {
				t.Fatalf("calls %v, still active %v", calls, active)
			}
		})
	}
}
