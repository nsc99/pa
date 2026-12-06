package overview

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nsc99/pa/internal/dbtest"
)

func TestMain(m *testing.M) { dbtest.Main(m) }

func seed(t *testing.T, admin *pgxpool.Pool, now time.Time) {
	t.Helper()
	ctx := context.Background()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`insert into schedules (kind, title, next_at, rrule, tz) values ('reminder', 'Water plants', $1, E'DTSTART;TZID=Europe/Berlin:20260301T080000\nRRULE:FREQ=DAILY', 'Europe/Berlin')`, []any{now.Add(2 * time.Hour)}},
		{`insert into schedules (kind, title, next_at, nag_at) values ('reminder', 'Call back', $1, $2)`, []any{now.Add(24 * time.Hour), now.Add(10 * time.Minute)}},
		{`insert into schedules (kind, title, next_at, active) values ('reminder', 'Cancelled one', $1, false)`, []any{now.Add(time.Hour)}},
		{`insert into schedules (kind, title, steps, next_at, rrule, approved_at) values ('routine', 'Evening lights', '[]', $1, E'DTSTART;TZID=Europe/Berlin:20260301T190000\nRRULE:FREQ=DAILY', $2)`, []any{now.Add(5 * time.Hour), now.Add(-48 * time.Hour)}},
		{`insert into schedules (kind, title, steps, next_at, approval_code, drafted_at) values ('routine', 'Draft only', '[]', $1, 'WXYZ', $2)`, []any{now.Add(time.Hour), now}},
		{`insert into routine_runs (schedule_id, started_at, finished_at, outcome, step_results) values (4, $1, $1, 'ok', '[{"secret":"STEP"}]')`, []any{now.Add(-24 * time.Hour)}},
		{`insert into routine_runs (schedule_id, started_at, finished_at, outcome) values (4, $1, $1, 'errors')`, []any{now.Add(-time.Hour)}},
		{`insert into todos (title, due_on) values ('Buy batteries', $1::date), ('Read docs', null)`, []any{now.Add(24 * time.Hour).Format("2006-01-02")}},
		{`insert into todos (title, done_at) values ('Done already', now())`, nil},
		{`insert into outbox (text) values ('approval code WXYZ')`, nil},
	} {
		if _, err := admin.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
}

func reader(t *testing.T, admin *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	pool, err := OpenPostgres(context.Background(), dbtest.URLAs(admin, dbtest.ReaderRole))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestLoadUpcomingAsReader(t *testing.T) {
	admin := dbtest.New(t)
	berlin, _ := time.LoadLocation("Europe/Berlin")
	now := time.Now().In(berlin)
	seed(t, admin, now)
	up, err := LoadUpcoming(context.Background(), reader(t, admin), midnight(now))
	if err != nil {
		t.Fatal(err)
	}
	if len(up.Reminders) != 2 || up.Reminders[0].Title != "Call back" || !up.Reminders[0].Nagging || up.Reminders[1].Repeats != "FREQ=DAILY" {
		t.Fatalf("reminders: %+v", up.Reminders)
	}
	if len(up.Todos) != 2 || up.Todos[0].Title != "Buy batteries" || up.Todos[0].DueOn == nil || up.Todos[0].DueOn.Location() != berlin || up.Todos[1].DueOn != nil {
		t.Fatalf("todos: %+v", up.Todos)
	}
	if len(up.Routines) != 1 || up.Routines[0].Title != "Evening lights" || up.Routines[0].LastOutcome != "errors" || up.Routines[0].Schedule != "FREQ=DAILY" {
		t.Fatalf("routines: %+v", up.Routines)
	}
	if up.RoutineFailToday != 1 && now.Hour() >= 1 {
		t.Fatalf("routine failures today: %d", up.RoutineFailToday)
	}
}

func TestReaderPrivileges(t *testing.T) {
	admin := dbtest.New(t)
	seed(t, admin, time.Now())
	pool := reader(t, admin)
	ctx := context.Background()
	for _, q := range []string{
		`select approval_code from schedules`,
		`select steps from schedules`,
		`select instruction from schedules`,
		`select last_result from schedules`,
		`select step_results from routine_runs`,
		`select text from outbox`,
		`select * from schema_migrations`,
	} {
		var pgErr *pgconn.PgError
		_, err := pool.Exec(ctx, q)
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Errorf("%s: want permission denied, got %v", q, err)
		}
	}
	for _, q := range []string{
		`insert into todos (title) values ('x')`,
		`update todos set title = 'x'`,
		`delete from todos`,
	} {
		if _, err := pool.Exec(ctx, q); err == nil {
			t.Errorf("%s: reader may write", q)
		}
	}
	var n int
	if err := admin.QueryRow(ctx, `select count(*) from todos where title = 'x'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("todos changed: %d, %v", n, err)
	}
}
