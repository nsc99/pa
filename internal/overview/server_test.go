package overview

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nsc99/pa/internal/dbtest"
)

func get(t *testing.T, srv *httptest.Server, path string) (*http.Response, string) {
	t.Helper()
	resp, err := http.Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func TestServer(t *testing.T) {
	admin := dbtest.New(t)
	berlin, _ := time.LoadLocation("Europe/Berlin")
	now := t0.Add(2 * time.Hour)
	seed(t, admin, now)
	f := newFixture(t)
	f.standard()
	s := NewServer(Source{
		Pool:     reader(t, admin),
		Nanobot:  Nanobot{DataDir: f.dir},
		Prices:   testPrices,
		Location: berlin,
		Now:      func() time.Time { return now },
	}, "https://lab.example.org")
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	resp, body := get(t, srv, "/")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/: %d", resp.StatusCode)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") || !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("/ CSP: %q", csp)
	}
	for _, want := range []string{
		"Water plants", "Call back", "(nagging)", "Buy batteries", "Read docs", "Evening lights", "errors",
		"please list my reminders", "yes do it", "mcp_routines_reminder_list", "≈1.5 s", "error: overloaded",
		"unfinished", "Cost (estimate)", "Estimated, not billed", "+1 unpriced",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/ lacks %q", want)
		}
	}
	for _, leak := range []string{"BOT-REPLY", "TOOL-ARG", "TOOL-RESULT", "SUBAGENT-TASK", "IMAGE-PATH", "WXYZ", "STEP", "Draft only", "Cancelled one", "Done already", "Runtime Context", "working-memory", "chat-a"} {
		if strings.Contains(body, leak) {
			t.Errorf("/ shows %q", leak)
		}
	}

	resp, body = get(t, srv, "/embed")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/embed: %d", resp.StatusCode)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.HasSuffix(csp, "frame-ancestors https://lab.example.org") {
		t.Fatalf("/embed CSP: %q", csp)
	}
	for _, want := range []string{"Call back", `href="/" target="_top"`, "prefers-color-scheme:dark", "(est.)"} {
		if !strings.Contains(body, want) {
			t.Errorf("/embed lacks %q", want)
		}
	}
	if strings.Contains(body, "please list my reminders") {
		t.Error("/embed shows activity previews")
	}

	resp, body = get(t, srv, "/healthz")
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(body) != "ok" {
		t.Fatalf("/healthz: %d %q", resp.StatusCode, body)
	}
	if resp, _ := get(t, srv, "/other"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("/other: %d", resp.StatusCode)
	}
}

func TestServerWithoutNanobotData(t *testing.T) {
	admin := dbtest.New(t)
	s := NewServer(Source{
		Pool:     reader(t, admin),
		Nanobot:  Nanobot{DataDir: t.TempDir()},
		Prices:   testPrices,
		Location: time.UTC,
		Now:      time.Now,
	}, "https://lab.example.org")
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	resp, body := get(t, srv, "/")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "No data yet: nanobot has not written sessions.sqlite3.") || !strings.Contains(body, "No data yet: nanobot has not written llm_usage.sqlite3.") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
}
