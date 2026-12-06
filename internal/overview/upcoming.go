package overview

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const pgMaxConns = 2

func OpenPostgres(ctx context.Context, url string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("DATABASE_URL is not a valid Postgres connection string")
	}
	cfg.MaxConns = pgMaxConns
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	cfg.ConnConfig.RuntimeParams["application_name"] = "assistant-overview"
	return pgxpool.NewWithConfig(ctx, cfg)
}

type Reminder struct {
	ID      int64
	Title   string
	Due     time.Time
	Repeats string
	Nagging bool
}

type Todo struct {
	ID    int64
	Title string
	DueOn *time.Time
}

type Routine struct {
	ID          int64
	Title       string
	Schedule    string
	NextAt      *time.Time
	LastStarted *time.Time
	LastOutcome string
}

type Upcoming struct {
	Reminders        []Reminder
	Todos            []Todo
	Routines         []Routine
	RoutineFailToday int
}

func LoadUpcoming(ctx context.Context, pool *pgxpool.Pool, dayStart time.Time) (Upcoming, error) {
	var u Upcoming
	err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select id, title, least(next_at, nag_at), coalesce(rrule, ''), nag_at is not null
			from schedules
			where kind = 'reminder' and active and coalesce(next_at, nag_at) is not null
			order by least(next_at, nag_at), id
			limit 100`)
		if err != nil {
			return err
		}
		u.Reminders, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Reminder, error) {
			var r Reminder
			var rule string
			err := row.Scan(&r.ID, &r.Title, &r.Due, &rule, &r.Nagging)
			r.Repeats = ruleBody(rule)
			return r, err
		})
		if err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `
			select id, title, due_on
			from todos
			where done_at is null
			order by due_on nulls last, id
			limit 100`)
		if err != nil {
			return err
		}
		u.Todos, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Todo, error) {
			var t Todo
			err := row.Scan(&t.ID, &t.Title, &t.DueOn)
			if t.DueOn != nil {
				y, m, d := t.DueOn.Date()
				local := time.Date(y, m, d, 0, 0, 0, 0, dayStart.Location())
				t.DueOn = &local
			}
			return t, err
		})
		if err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `
			select s.id, s.title, coalesce(s.rrule, ''), s.next_at, r.started_at, coalesce(r.outcome, case when r.id is not null then 'running' end, '')
			from schedules s
			left join lateral (
				select id, started_at, outcome from routine_runs where schedule_id = s.id order by id desc limit 1
			) r on true
			where s.kind = 'routine' and s.active and s.approved_at is not null
			order by s.next_at nulls last, s.id
			limit 100`)
		if err != nil {
			return err
		}
		u.Routines, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Routine, error) {
			var r Routine
			var rule string
			err := row.Scan(&r.ID, &r.Title, &rule, &r.NextAt, &r.LastStarted, &r.LastOutcome)
			r.Schedule = ruleBody(rule)
			return r, err
		})
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `
			select count(*) from routine_runs
			where outcome in ('errors', 'failed', 'interrupted', 'skipped') and coalesce(finished_at, started_at) >= $1`,
			dayStart).Scan(&u.RoutineFailToday)
	})
	return u, err
}

func ruleBody(rule string) string {
	for _, line := range strings.Split(rule, "\n") {
		if body, ok := strings.CutPrefix(line, "RRULE:"); ok {
			return body
		}
	}
	return ""
}
