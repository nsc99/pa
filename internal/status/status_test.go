package status

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nsc99/pa/internal/mcpx"
)

const ownerLogin = "owner-login"

var now = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

// ghIssueJSON is an issue or pull request as GitHub returns it, with a title
// and body that must never reach the output.
func ghIssueJSON(number int, login string, labels []string, pr bool, created time.Time) map[string]any {
	labelObjs := []map[string]any{}
	for _, l := range labels {
		labelObjs = append(labelObjs, map[string]any{"name": l, "color": "ffffff"})
	}
	item := map[string]any{
		"number":     number,
		"title":      fmt.Sprintf("SECRET-TITLE %d", number),
		"body":       "SECRET-BODY private details",
		"state":      "open",
		"created_at": created.Format(time.RFC3339),
		"user":       map[string]any{"login": login},
		"labels":     labelObjs,
	}
	if pr {
		item["pull_request"] = map[string]any{"url": "https://api.github.com/repos/nsc99/lab/pulls/1"}
	}
	return item
}

// fakeGitHub serves the issues endpoint in pages of pageSize and records the
// requests it received.
type fakeGitHub struct {
	mu       sync.Mutex
	pages    [][]map[string]any
	requests []string
	auth     []string
	status   int // non-zero: answer every request with this status
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.URL.Path+"?"+r.URL.RawQuery)
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	if f.status != 0 {
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
		return
	}
	if r.URL.Path != "/repos/nsc99/lab/issues" || r.URL.Query().Get("state") != "open" {
		http.NotFound(w, r)
		return
	}
	page := 1
	fmt.Sscan(r.URL.Query().Get("page"), &page)
	items := []map[string]any{}
	if page-1 < len(f.pages) {
		items = f.pages[page-1]
	}
	_ = json.NewEncoder(w).Encode(items)
}

// fullPage returns 100 plain issues, so pagination continues.
func fullPage(first int) []map[string]any {
	page := make([]map[string]any, 0, githubPageSize)
	for i := range githubPageSize {
		page = append(page, ghIssueJSON(first+i, "someone-else", nil, false, now.AddDate(0, 0, -1)))
	}
	return page
}

func newService(t *testing.T, gh *fakeGitHub, anki http.Handler) *Service {
	t.Helper()
	ghServer := httptest.NewServer(gh)
	t.Cleanup(ghServer.Close)
	ankiServer := httptest.NewServer(anki)
	t.Cleanup(ankiServer.Close)
	return &Service{
		GitHub: &GitHub{BaseURL: ghServer.URL, Repo: "nsc99/lab", OwnerLogin: ownerLogin, HTTP: ghServer.Client()},
		Anki:   &Anki{URL: ankiServer.URL + "/activity", HTTP: ankiServer.Client()},
		Now:    func() time.Time { return now },
	}
}

func TestOpenItemsClassifiesAndNeverLeaksTitlesOrBodies(t *testing.T) {
	first := []map[string]any{
		ghIssueJSON(1, "renovate[bot]", []string{"dependencies"}, true, now.AddDate(0, 0, -3)),
		ghIssueJSON(2, ownerLogin, []string{"bug", "high"}, false, time.Date(2026, 10, 13, 9, 0, 0, 0, time.UTC)),
		ghIssueJSON(3, "Other-Person", nil, true, now.Add(time.Hour)), // created after now: age clamps to 0
	}
	// Full first page with the three above among them, then a short second page.
	gh := &fakeGitHub{pages: [][]map[string]any{append(first, fullPage(4)[:githubPageSize-3]...), {ghIssueJSON(200, "someone-else", nil, false, now)}}}
	s := newService(t, gh, nil)

	items, err := s.GitHub.OpenItems(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != githubPageSize+1 {
		t.Fatalf("got %d items, want %d", len(items), githubPageSize+1)
	}
	if got := items[0]; got.Number != 1 || got.Kind != "pr" || got.Author != "renovate" || got.AgeDays != 3 || got.Opened != "2026-12-02" ||
		!slices.Equal(got.Labels, []string{"dependencies"}) {
		t.Fatalf("renovate pr: %+v", got)
	}
	if got := items[1]; got.Number != 2 || got.Kind != "issue" || got.Author != "owner" || got.AgeDays != 53 || got.Opened != "2026-10-13" ||
		!slices.Equal(got.Labels, []string{"bug", "high"}) {
		t.Fatalf("owner issue: %+v", got)
	}
	if got := items[2]; got.Kind != "pr" || got.Author != "other" || got.AgeDays != 0 {
		t.Fatalf("other pr: %+v", got)
	}
	if got := items[len(items)-1]; got.Number != 200 {
		t.Fatalf("pagination lost the second page: last item %+v", got)
	}

	// The tool output is what the model sees: no titles, bodies or foreign logins.
	text, err := s.openItems(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"SECRET", "Other-Person", "someone-else", ownerLogin, "renovate[bot]"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("output contains %q: %s", forbidden, text)
		}
	}
	if !strings.Contains(text, `"open_count":101`) {
		t.Fatalf("count missing: %s", text[:min(len(text), 200)])
	}

	// Public API, no token, and the requests asked for open items only.
	for i, auth := range gh.auth {
		if auth != "" {
			t.Fatalf("request %d sent Authorization", i)
		}
	}
	if gh.requests[0] != "/repos/nsc99/lab/issues?state=open&per_page=100&page=1" {
		t.Fatalf("first request %q", gh.requests[0])
	}
}

func TestOpenItemsFailsInsteadOfTruncating(t *testing.T) {
	var pages [][]map[string]any
	for i := range githubMaxPages {
		pages = append(pages, fullPage(i*githubPageSize+1))
	}
	gh := &fakeGitHub{pages: pages}
	s := newService(t, gh, nil)
	if _, err := s.GitHub.OpenItems(context.Background(), now); err == nil || !strings.Contains(err.Error(), "more than 1000") {
		t.Fatalf("err %v", err)
	}
	if len(gh.requests) != githubMaxPages {
		t.Fatalf("%d requests, want %d", len(gh.requests), githubMaxPages)
	}

	gh = &fakeGitHub{status: http.StatusForbidden}
	s = newService(t, gh, nil)
	if _, err := s.GitHub.OpenItems(context.Background(), now); err == nil || err.Error() != "github issues: HTTP 403" {
		t.Fatalf("err %v", err)
	}
}

func ankiFixture(studyDay string, reviewsToday int, days int) map[string]any {
	day, _ := time.Parse(time.DateOnly, studyDay)
	cells := []map[string]any{}
	for i := days - 1; i >= 0; i-- {
		cells = append(cells, map[string]any{"date": day.AddDate(0, 0, -i).Format(time.DateOnly), "reviews": i})
	}
	cells[len(cells)-1]["reviews"] = reviewsToday
	return map[string]any{
		"days": cells, "study_day": studyDay, "rollover_hour": 4, "timezone": "Europe/Berlin", "study_streak": 4,
		"last_successful_sync": "2026-12-05T10:00:00Z", "stale": false, "sync_ok": true,
	}
}

func TestAnkiActivitySummary(t *testing.T) {
	var gotPath string
	anki := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewEncoder(w).Encode(ankiFixture("2026-12-05", 12, 8))
	})
	s := newService(t, &fakeGitHub{}, anki)
	summary, err := s.Anki.Activity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/activity" {
		t.Fatalf("path %q", gotPath)
	}
	if summary.StudyDay != "2026-12-05" || summary.ReviewsToday != 12 || summary.StudyStreak != 4 || summary.Stale || !summary.SyncOK {
		t.Fatalf("summary %+v", summary)
	}
	if len(summary.LastSevenDays) != 7 || summary.LastSevenDays[0].Date != "2026-11-29" || summary.LastSevenDays[6].Reviews != 12 {
		t.Fatalf("last 7 days %+v", summary.LastSevenDays)
	}
	if summary.LastSuccessfulSync.IsZero() {
		t.Fatal("last sync missing")
	}
}

func TestAnkiActivityErrorsAndStale(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
		wantErr string
	}{
		{"no snapshot", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"no successful sync yet"}`))
		}, "anki activity: HTTP 503"},
		{"study day missing", func(w http.ResponseWriter, r *http.Request) {
			fixture := ankiFixture("2026-12-05", 1, 3)
			fixture["study_day"] = "2026-12-06"
			_ = json.NewEncoder(w).Encode(fixture)
		}, "no cell for study day 2026-12-06"},
		{"garbage", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("<html>")) }, "unreadable response"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newService(t, &fakeGitHub{}, tc.handler)
			_, err := s.Anki.Activity(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err %v, want %q", err, tc.wantErr)
			}
		})
	}

	stale := ankiFixture("2026-12-05", 0, 2)
	stale["stale"] = true
	stale["sync_ok"] = false
	s := newService(t, &fakeGitHub{}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(stale)
	}))
	summary, err := s.Anki.Activity(context.Background())
	if err != nil || !summary.Stale || summary.SyncOK {
		t.Fatalf("stale snapshot: %+v, %v", summary, err)
	}
}

// Both tools, called over MCP the way nanobot calls them.
func TestToolsOverMCP(t *testing.T) {
	gh := &fakeGitHub{pages: [][]map[string]any{{ghIssueJSON(7, "renovate[bot]", []string{"dependencies"}, true, now)}}}
	anki := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(ankiFixture("2026-12-05", 0, 7))
	})
	s := newService(t, gh, anki)
	endpoint := mcpx.NewEndpoint("/status/mcp", "test", "0", "")
	s.AddTools(endpoint.Server)
	server := httptest.NewServer(endpoint.Handler())
	t.Cleanup(server.Close)

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: server.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })

	call := func(name string) string {
		t.Helper()
		res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: map[string]any{}})
		if err != nil || res.IsError {
			t.Fatalf("%s: %v, %+v", name, err, res)
		}
		return res.Content[0].(*mcp.TextContent).Text
	}
	if text := call("github_open_items"); !strings.Contains(text, `"kind":"pr"`) || !strings.Contains(text, `"author":"renovate"`) {
		t.Fatalf("github_open_items: %s", text)
	}
	if text := call("anki_activity"); !strings.Contains(text, `"reviews_today":0`) || !strings.Contains(text, `"study_day":"2026-12-05"`) {
		t.Fatalf("anki_activity: %s", text)
	}
}
