package reminders

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nsc99/pa/internal/dbtest"
)

func TestMain(m *testing.M) { dbtest.Main(m) }

type fixture struct {
	t    *testing.T
	pool *pgxpool.Pool
	svc  *Service
	loc  *time.Location
	now  time.Time
}

func newFixture(t *testing.T, now string) *fixture {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, pool: dbtest.New(t), loc: loc}
	f.set(now)
	f.svc = &Service{Pool: f.pool, DefaultLoc: loc, Now: func() time.Time { return f.now }}
	return f
}

// set moves the clock to a Berlin wall-clock time.
func (f *fixture) set(local string) {
	t, err := time.ParseInLocation("2006-01-02T15:04", local, f.loc)
	if err != nil {
		f.t.Fatal(err)
	}
	f.now = t
}

func (f *fixture) fire() []string {
	f.t.Helper()
	ctx := context.Background()
	if err := f.svc.FireDue(ctx, f.now); err != nil {
		f.t.Fatal(err)
	}
	rows, err := f.pool.Query(ctx, `update outbox set sent_at = now() where sent_at is null returning text`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var texts []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			f.t.Fatal(err)
		}
		texts = append(texts, s)
	}
	return texts
}

func (f *fixture) state(id int64) reminder {
	f.t.Helper()
	r, err := scan(f.pool.QueryRow(context.Background(), `select `+columns+` from schedules where id = $1`, id))
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fixture) create(in CreateInput) (string, int64) {
	f.t.Helper()
	out, err := f.svc.Create(context.Background(), in)
	if err != nil {
		f.t.Fatal(err)
	}
	var id int64
	if err := f.pool.QueryRow(context.Background(), `select max(id) from schedules`).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return out, id
}

func expect(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("messages %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("message %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestOneOffEchoesDateAndFiresOnce(t *testing.T) {
	f := newFixture(t, "2026-12-05T10:00")
	out, id := f.create(CreateInput{Title: "  Call the   dentist ", At: "2026-12-10T18:00"})
	if !strings.Contains(out, `"Call the dentist": Thu 10 Dec, 18:00`) {
		t.Fatalf("result %q does not echo the resolved date", out)
	}
	if _, err := f.svc.Create(context.Background(), CreateInput{Title: "x", At: "2026-12-05T09:00"}); err == nil || !strings.Contains(err.Error(), "in the past") {
		t.Fatalf("past one-off accepted: %v", err)
	}
	f.set("2026-12-10T17:59")
	expect(t, f.fire())
	f.set("2026-12-10T18:00")
	expect(t, f.fire(), "⏰ Call the dentist (#"+itoa(id)+")")
	expect(t, f.fire())
	if r := f.state(id); r.Active || r.NextAt != nil {
		t.Fatalf("fired one-off still active: %+v", r)
	}
	if _, err := f.svc.Done(context.Background(), id); err == nil {
		t.Fatal("done on a finished reminder should fail")
	}
}

func TestNagUntilDone(t *testing.T) {
	f := newFixture(t, "2026-12-05T10:00")
	_, id := f.create(CreateInput{Title: "Take pills", At: "2026-12-05T12:00", NagEvery: "30m"})
	f.set("2026-12-05T12:00")
	expect(t, f.fire(), "⏰ Take pills (#"+itoa(id)+")")
	f.set("2026-12-05T12:29")
	expect(t, f.fire())
	f.set("2026-12-05T12:30")
	expect(t, f.fire(), "⏰ Still open: Take pills (#"+itoa(id)+")")
	list, err := f.svc.List(context.Background())
	if err != nil || !strings.Contains(list, "waiting for done, next nudge Sat 5 Dec, 13:00") {
		t.Fatalf("list %q, %v", list, err)
	}
	out, err := f.svc.Done(context.Background(), id)
	if err != nil || !strings.Contains(out, "is finished") {
		t.Fatalf("done: %q, %v", out, err)
	}
	f.set("2026-12-05T14:00")
	expect(t, f.fire())
}

func TestDailyStaysAtLocalTimeAcrossDST(t *testing.T) {
	f := newFixture(t, "2027-03-26T07:00")
	out, id := f.create(CreateInput{Title: "Stretch", At: "2027-03-27T08:00", RRule: "FREQ=DAILY"})
	if !strings.Contains(out, "Sat 27 Mar, 08:00, repeats FREQ=DAILY (then Sun 28 Mar, 08:00; Mon 29 Mar, 08:00)") {
		t.Fatalf("result %q", out)
	}
	f.set("2027-03-27T08:00")
	expect(t, f.fire(), "⏰ Stretch (#"+itoa(id)+")")
	next := f.state(id).NextAt
	if next == nil || next.In(f.loc).Format("2006-01-02 15:04 MST") != "2027-03-28 08:00 CEST" {
		t.Fatalf("next after DST change: %v", next)
	}
	if utc := next.UTC().Format("15:04"); utc != "06:00" {
		t.Fatalf("summer time 08:00 should be 06:00 UTC, got %s", utc)
	}
}

func TestMissedDuringDowntimeFiresOnceMarkedLate(t *testing.T) {
	f := newFixture(t, "2026-12-05T07:00")
	_, daily := f.create(CreateInput{Title: "Water plants", At: "2026-12-05T08:00", RRule: "FREQ=DAILY"})
	_, once := f.create(CreateInput{Title: "Bin day", At: "2026-12-06T19:00"})
	// The service was down from 07:00 on the 5th until 10:30 on the 7th.
	f.set("2026-12-07T10:30")
	got := f.fire()
	expect(t, got,
		"⏰ Water plants (#"+itoa(daily)+"), late: was due Sat 5 Dec, 08:00",
		"⏰ Bin day (#"+itoa(once)+"), late: was due Sun 6 Dec, 19:00")
	if next := f.state(daily).NextAt; next == nil || next.In(f.loc).Format("2006-01-02 15:04") != "2026-12-08 08:00" {
		t.Fatalf("daily should resume tomorrow, got %v", next)
	}
	// One tick of normal delay is not late.
	f.set("2026-12-08T08:01")
	expect(t, f.fire(), "⏰ Water plants (#"+itoa(daily)+")")
}

// Regression: "done" after a fire must not drop the next occurrence.
func TestDoneAfterFireKeepsNextOccurrence(t *testing.T) {
	f := newFixture(t, "2026-12-05T07:00")
	ctx := context.Background()
	_, id := f.create(CreateInput{Title: "Pills", At: "2026-12-05T08:00", RRule: "FREQ=DAILY", NagEvery: "30m"})
	f.set("2026-12-05T08:00")
	expect(t, f.fire(), "⏰ Pills (#"+itoa(id)+")")
	for range 2 { // a second done must not skip either
		out, err := f.svc.Done(ctx, id)
		if err != nil || !strings.Contains(out, "Sun 6 Dec, 08:00") {
			t.Fatalf("done: %q, %v", out, err)
		}
	}
	f.set("2026-12-05T09:00")
	expect(t, f.fire())
	f.set("2026-12-06T08:00")
	expect(t, f.fire(), "⏰ Pills (#"+itoa(id)+")")
}

func TestSkipNextIsExplicit(t *testing.T) {
	f := newFixture(t, "2026-12-05T10:00") // Saturday
	ctx := context.Background()
	_, id := f.create(CreateInput{Title: "Weekly review", At: "2026-12-06T18:00", RRule: "FREQ=WEEKLY"})
	out, err := f.svc.Update(ctx, UpdateInput{ID: id, SkipNext: true})
	if err != nil || !strings.Contains(out, "Skipped Sun 6 Dec, 18:00") || !strings.Contains(out, "Sun 13 Dec, 18:00") {
		t.Fatalf("skip: %q, %v", out, err)
	}
	_, once := f.create(CreateInput{Title: "x", At: "2026-12-07T18:00"})
	if _, err := f.svc.Update(ctx, UpdateInput{ID: once, SkipNext: true}); err == nil {
		t.Fatal("skip_next on a one-off accepted")
	}
}

func TestUpdateSnoozeMoveAndCancel(t *testing.T) {
	f := newFixture(t, "2026-12-05T10:00")
	ctx := context.Background()
	_, id := f.create(CreateInput{Title: "Call mum", At: "2026-12-05T11:00", RRule: "FREQ=WEEKLY;BYDAY=SA"})
	f.set("2026-12-05T11:00")
	expect(t, f.fire(), "⏰ Call mum (#"+itoa(id)+")")
	// "in an hour"
	if _, err := f.svc.Update(ctx, UpdateInput{ID: id, SnoozeUntil: ptr("2026-12-05T12:00")}); err != nil {
		t.Fatal(err)
	}
	f.set("2026-12-05T12:00")
	expect(t, f.fire(), "⏰ Still open: Call mum (#"+itoa(id)+")")
	expect(t, f.fire())
	// Move the series to Sundays 17:30 in Tokyo.
	out, err := f.svc.Update(ctx, UpdateInput{ID: id, At: ptr("2026-12-06T17:30"), RRule: ptr("FREQ=WEEKLY;BYDAY=SU"), TZ: ptr("Asia/Tokyo")})
	if err != nil || !strings.Contains(out, "Sun 6 Dec, 17:30 (Asia/Tokyo), repeats FREQ=WEEKLY;BYDAY=SU") {
		t.Fatalf("move: %q, %v", out, err)
	}
	if _, err := f.svc.Update(ctx, UpdateInput{ID: id, TZ: ptr("Asia/Tokyo")}); err == nil {
		t.Fatal("tz without at accepted")
	}
	// Make it a one-off at its next time.
	out, err = f.svc.Update(ctx, UpdateInput{ID: id, RRule: ptr("")})
	if err != nil || strings.Contains(out, "repeats") {
		t.Fatalf("one-off: %q, %v", out, err)
	}
	out, err = f.svc.Update(ctx, UpdateInput{ID: id, Cancel: true})
	if err != nil || !strings.Contains(out, "Cancelled") {
		t.Fatalf("cancel: %q, %v", out, err)
	}
	f.set("2026-12-31T00:00")
	expect(t, f.fire())
	if _, err := f.svc.Update(ctx, UpdateInput{ID: id, Title: ptr("x")}); err == nil {
		t.Fatal("title change on a finished reminder accepted without at")
	}
	if _, err := f.svc.Update(ctx, UpdateInput{ID: 999}); err == nil || !strings.Contains(err.Error(), "no reminder #999") {
		t.Fatalf("unknown id: %v", err)
	}
}

func TestOneOffFromOldSeriesStartsAtNextTime(t *testing.T) {
	f := newFixture(t, "2026-11-01T10:00")
	_, id := f.create(CreateInput{Title: "Bins", At: "2026-11-02T19:00", RRule: "FREQ=WEEKLY"})
	f.set("2026-11-30T19:00")
	f.fire()                  // next_at moves to Mon 7 Dec
	f.set("2026-12-05T10:00") // DTSTART is a month in the past
	out, err := f.svc.Update(context.Background(), UpdateInput{ID: id, RRule: ptr("")})
	if err != nil || strings.Contains(out, "repeats") || !strings.Contains(out, "Mon 7 Dec, 19:00") {
		t.Fatalf("one-off: %q, %v", out, err)
	}
}

func TestInvalidStoredZoneFailsTheReminderVisibly(t *testing.T) {
	f := newFixture(t, "2026-12-05T07:00")
	ctx := context.Background()
	_, id := f.create(CreateInput{Title: "Stretch", At: "2026-12-05T08:00", RRule: "FREQ=DAILY"})
	if _, err := f.pool.Exec(ctx, `update schedules set tz = 'Mars/Olympus' where id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if out, err := f.svc.Update(ctx, UpdateInput{ID: id, Title: ptr("x")}); err == nil || !strings.Contains(err.Error(), "invalid stored time zone") {
		t.Fatalf("update with a broken zone: %q, %v", out, err)
	}
	f.set("2026-12-05T08:00")
	expect(t, f.fire(), "⏰ Stretch (#"+itoa(id)+"). Its time zone is invalid, so it will not repeat; set a new time with tz.")
	if r := f.state(id); r.Active {
		t.Fatalf("reminder with a broken zone keeps repeating: %+v", r)
	}
}

func TestInputValidation(t *testing.T) {
	f := newFixture(t, "2026-12-05T10:00")
	for _, in := range []CreateInput{
		{Title: "", At: "2026-12-10T18:00"},
		{Title: "x", At: "2026-12-10T18:00+01:00"},
		{Title: "x", At: "2026-12-10T18:00", NagEvery: "1m"},
		{Title: "x", At: "2026-12-10T18:00", NagEvery: "often"},
		{Title: "x", At: "2026-12-10T18:00", TZ: "Berlin"},
		{Title: "x", At: "2026-12-10T18:00", RRule: "FREQ=MINUTELY"},
		{Title: "x", At: "2026-12-01T18:00", RRule: "FREQ=DAILY;COUNT=2"},
	} {
		if _, err := f.svc.Create(context.Background(), in); err == nil {
			t.Errorf("accepted %+v", in)
		}
	}
}

func TestConcurrentTicksFireEachReminderOnce(t *testing.T) {
	f := newFixture(t, "2026-12-05T10:00")
	for i := 0; i < 20; i++ {
		f.create(CreateInput{Title: "r" + itoa(int64(i)), At: "2026-12-05T11:00"})
	}
	f.set("2026-12-05T11:00")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := f.svc.FireDue(context.Background(), f.now); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	var n int
	if err := f.pool.QueryRow(context.Background(), `select count(*) from outbox`).Scan(&n); err != nil || n != 20 {
		t.Fatalf("outbox rows %d, want 20 (%v)", n, err)
	}
}

func TestFormatDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{30 * time.Minute: "30m", time.Hour: "1h", 90 * time.Minute: "1h30m", 10 * time.Hour: "10h"} {
		if got := formatDuration(d); got != want {
			t.Errorf("%s -> %q, want %q", d, got, want)
		}
	}
}

func ptr(s string) *string { return &s }

func itoa(i int64) string { return strconv.FormatInt(i, 10) }
