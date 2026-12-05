package todos

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nsc99/pa/internal/dbtest"
)

func TestMain(m *testing.M) { dbtest.Main(m) }

func TestTodoLifecycle(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/Berlin")
	// 23:30 UTC on 9 Dec is already 10 Dec in Berlin.
	now := time.Date(2026, 12, 9, 23, 30, 0, 0, time.UTC)
	s := &Service{Pool: dbtest.New(t), DefaultLoc: loc, Now: func() time.Time { return now }}
	ctx := context.Background()

	out, err := s.Add(ctx, AddInput{Title: "Renew passport", DueOn: "2026-12-09"})
	if err != nil || out != `Added #1 "Renew passport", due Wed 9 Dec (overdue)` {
		t.Fatalf("add: %q, %v", out, err)
	}
	if _, err := s.Add(ctx, AddInput{Title: "Buy milk"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(ctx, AddInput{Title: "Tax return", DueOn: "2027-05-31"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(ctx, AddInput{Title: "x", DueOn: "31.05.2027"}); err == nil {
		t.Fatal("bad date accepted")
	}
	list, err := s.List(ctx, ListInput{})
	want := "Today: Thu 10 Dec.\n" +
		`#1 "Renew passport", due Wed 9 Dec (overdue)` + "\n" +
		`#3 "Tax return", due Mon 31 May 2027` + "\n" +
		`#2 "Buy milk"`
	if err != nil || list != want {
		t.Fatalf("list:\n%s\nwant:\n%s (%v)", list, want, err)
	}

	done := true
	if out, err := s.Update(ctx, UpdateInput{ID: 2, Done: &done}); err != nil || !strings.Contains(out, "done Thu 10 Dec, 00:30") {
		t.Fatalf("done: %q, %v", out, err)
	}
	empty := ""
	if out, err := s.Update(ctx, UpdateInput{ID: 1, DueOn: &empty}); err != nil || strings.Contains(out, "due") {
		t.Fatalf("clear due: %q, %v", out, err)
	}
	if list, _ := s.List(ctx, ListInput{}); strings.Contains(list, "Buy milk") {
		t.Fatalf("done todo listed: %s", list)
	}
	if list, _ := s.List(ctx, ListInput{IncludeDone: true}); !strings.HasSuffix(list, `#2 "Buy milk", done Thu 10 Dec, 00:30`) {
		t.Fatalf("include_done: %s", list)
	}
	if _, err := s.Update(ctx, UpdateInput{ID: 42}); err == nil || !strings.Contains(err.Error(), "no todo #42") {
		t.Fatalf("unknown id: %v", err)
	}
}
