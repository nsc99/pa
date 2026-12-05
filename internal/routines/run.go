package routines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/nsc99/pa/internal/hass"
	"github.com/nsc99/pa/internal/outbox"
	"github.com/nsc99/pa/internal/recur"
)

const (
	// SkipAfter: an occurrence this late (after downtime) is skipped with a
	// message instead of run; a run that cannot continue within this time
	// after a restart is stopped.
	SkipAfter = 30 * time.Minute
	// callTimeout bounds one Home Assistant call. Calls are not cancelled on
	// shutdown, so their result is recorded.
	callTimeout     = 20 * time.Second
	maxStartPerTick = 100
	maxResult       = 500
)

// entry is one element of routine_runs.step_results, written before the
// step's effect (status started) and after it.
type entry struct {
	Step       int        `json:"step"`   // 1-based
	Status     string     `json:"status"` // started, ok, failed, unmet
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Until      *time.Time `json:"until,omitempty"` // wait: when it ends
	Result     string     `json:"result,omitempty"`
	Error      string     `json:"error,omitempty"`
}

// FireDue is the scheduler job: it starts runs for approved routines that
// are due (or skips them when more than SkipAfter late) and executes every
// unfinished run that is not already executing in this process, which
// resumes runs interrupted by a restart.
func (s *Service) FireDue(ctx context.Context, now time.Time) error {
	queued := false
	for range maxStartPerTick {
		found, skipped, err := s.startOne(ctx, now)
		if err != nil {
			return err
		}
		if !found {
			break
		}
		queued = queued || skipped
	}
	if queued {
		s.notify()
	}
	rows, err := s.Pool.Query(ctx, `select id from routine_runs where finished_at is null order by id`)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range ids {
		s.launch(ctx, id)
	}
	return nil
}

// startOne turns one due occurrence into a routine_runs row and advances
// next_at in the same transaction.
func (s *Service) startOne(ctx context.Context, now time.Time) (found, skipped bool, err error) {
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		r, err := scan(tx.QueryRow(ctx, `select `+columns+` from schedules
			where kind = 'routine' and active and approved_at is not null and next_at <= $1
			order by next_at, id limit 1 for update skip locked`, now))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		due := *r.NextAt
		var next *time.Time
		if rule, err := r.rule(); err != nil {
			slog.Error("routine has an invalid stored rule; running it as a one-off", "schedule_id", r.ID, "error", err)
		} else if rule != nil {
			if t := rule.Next(now, false); !t.IsZero() {
				next = &t
			}
		}
		if _, err := tx.Exec(ctx, `update schedules set next_at = $2, active = $3 where id = $1`, r.ID, next, next != nil); err != nil {
			return err
		}
		if now.Sub(due) > SkipAfter {
			skipped = true
			text := fmt.Sprintf("⏭ Routine #%d %q skipped: it was due %s and assistant-tools could not run it within %s.",
				r.ID, r.Title, recur.Format(due, r.location(), now), formatDuration(SkipAfter))
			if _, err := outbox.Enqueue(ctx, tx, text, fmt.Sprintf("schedule:%d", r.ID)); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `insert into routine_runs (schedule_id, due_at, started_at, finished_at, outcome)
				values ($1, $2, $3, $3, 'skipped')`, r.ID, due, now)
			return err
		}
		_, err = tx.Exec(ctx, `insert into routine_runs (schedule_id, due_at, started_at) values ($1, $2, $3)`, r.ID, due, now)
		return err
	})
	if err == nil && skipped {
		inc(s.RunsFailed)
	}
	return found, skipped, err
}

// launch executes a run in the background unless it already executes.
func (s *Service) launch(ctx context.Context, id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running == nil {
		s.running = map[int64]bool{}
	}
	if s.running[id] {
		return
	}
	s.running[id] = true
	s.wg.Go(func() {
		defer func() {
			s.mu.Lock()
			delete(s.running, id)
			s.mu.Unlock()
		}()
		if err := s.execute(ctx, id); err != nil && ctx.Err() == nil {
			slog.Error("routine run failed to record", "run_id", id, "error", err)
		}
	})
}

// Wait blocks until all runs started by this process have returned. Runs
// return when their context ends (in a wait or between steps).
func (s *Service) Wait() { s.wg.Wait() }

// run is the state of one execution.
type run struct {
	id      int64
	r       routine
	dueAt   time.Time
	entries []entry
}

// store writes a context that survives shutdown, so a step's result is
// recorded even when the process is stopping.
func store(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

func (s *Service) execute(ctx context.Context, id int64) error {
	var run run
	var results []byte
	var scheduleID int64
	var dueAt *time.Time
	var startedAt time.Time
	err := s.Pool.QueryRow(ctx, `select schedule_id, due_at, started_at, step_results from routine_runs where id = $1 and finished_at is null`,
		id).Scan(&scheduleID, &dueAt, &startedAt, &results)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // finished meanwhile
	}
	if err != nil {
		return err
	}
	run.id, run.dueAt = id, startedAt
	if dueAt != nil {
		run.dueAt = *dueAt
	}
	if err := json.Unmarshal(results, &run.entries); err != nil {
		return fmt.Errorf("run %d: stored step results: %w", id, err)
	}
	if run.r, err = s.load(ctx, s.Pool, scheduleID); err != nil {
		return err
	}
	steps := run.r.Plan.Steps
	next := len(run.entries)
	// when the next action was supposed to happen
	expected := run.dueAt
	if next > 0 {
		last := run.entries[next-1]
		switch {
		case last.Status != "started":
			if last.FinishedAt != nil {
				expected = *last.FinishedAt
			}
		case last.Step > len(steps):
			return s.finish(ctx, &run, "failed", "its stored progress does not match its steps")
		case steps[last.Step-1].kind() == kindTool:
			return s.finish(ctx, &run, "interrupted", fmt.Sprintf(
				"assistant-tools restarted during step %d (%s), so its outcome is unknown. The remaining steps did not run.",
				last.Step, steps[last.Step-1]))
		default: // a wait or condition: run it again
			next--
			if last.Until != nil {
				expected = *last.Until
			} else {
				expected = last.StartedAt
			}
		}
	}
	if late := s.Now().Sub(expected); late > SkipAfter && next < len(steps) {
		return s.finish(ctx, &run, "interrupted", fmt.Sprintf(
			"assistant-tools could not continue it within %s; steps %d to %d did not run.", formatDuration(SkipAfter), next+1, len(steps)))
	}

	// Steps recorded before a restart count as if they ran now.
	hadErrors := false
	for _, e := range run.entries[:next] {
		switch e.Status {
		case "unmet":
			return s.finish(ctx, &run, outcome(hadErrors), "")
		case "failed":
			hadErrors = true
			if run.r.Plan.OnError == "stop" {
				return s.finish(ctx, &run, "failed", "")
			}
		}
	}
	for i := next; i < len(steps); i++ {
		if ctx.Err() != nil {
			return nil // resumed by the next process
		}
		var resume *entry
		if i < len(run.entries) {
			resume = &run.entries[i]
		}
		e, err := s.step(ctx, &run, i, resume)
		if err != nil {
			return err
		}
		if e == nil {
			return nil // interrupted by shutdown during a wait
		}
		switch e.Status {
		case "unmet":
			return s.finish(ctx, &run, outcome(hadErrors), "")
		case "failed":
			hadErrors = true
			if run.r.Plan.OnError == "stop" {
				return s.finish(ctx, &run, "failed", "")
			}
		}
	}
	return s.finish(ctx, &run, outcome(hadErrors), "")
}

func outcome(hadErrors bool) string {
	if hadErrors {
		return "errors"
	}
	return "ok"
}

// step runs steps[i] and records it. It returns nil without error when ctx
// ended during a wait; the wait resumes in the next process.
func (s *Service) step(ctx context.Context, run *run, i int, resume *entry) (*entry, error) {
	st := run.r.Plan.Steps[i]
	now := s.Now()
	e := entry{Step: i + 1, Status: "started", StartedAt: now}
	if resume != nil {
		e = *resume
	}
	switch st.kind() {
	case kindMessage:
		e.Status = "ok"
		s.finished(&e)
		err := s.save(ctx, run, i, e, func(tx pgx.Tx) error {
			_, err := outbox.Enqueue(ctx, tx, st.Message, fmt.Sprintf("schedule:%d", run.r.ID))
			return err
		})
		if err == nil {
			s.notify()
		}
		return &e, err

	case kindWait:
		if e.Until == nil {
			until := now.Add(st.waitDuration())
			e.Until = &until
			if err := s.save(ctx, run, i, e, nil); err != nil {
				return nil, err
			}
		}
		if err := s.sleep(ctx, e.Until.Sub(s.Now())); err != nil {
			return nil, nil
		}
		e.Status = "ok"

	case kindCondition:
		if err := s.save(ctx, run, i, e, nil); err != nil {
			return nil, err
		}
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
		entity, err := s.HA.Lookup(callCtx, st.OnlyIf.Name, st.OnlyIf.Area)
		cancel()
		met := false
		if err == nil {
			e.Result = fmt.Sprintf("%s is %s", entity, entity.State)
			met, err = st.OnlyIf.met(entity.State)
		}
		switch {
		case err != nil:
			e.Status, e.Error = "failed", err.Error()
		case met:
			e.Status = "ok"
		default:
			e.Status = "unmet"
		}

	default: // Home Assistant tool
		if err := s.save(ctx, run, i, e, nil); err != nil {
			return nil, err
		}
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
		res, err := s.HA.Call(callCtx, st.Tool, st.Args)
		cancel()
		switch {
		case err != nil:
			e.Status, e.Error = "failed", err.Error()
		case res.Failed:
			e.Status, e.Error = "failed", truncate(hass.ErrorText(res.Text))
		default:
			e.Status, e.Result = "ok", truncate(res.Text)
		}
	}

	s.finished(&e)
	if e.Status != "failed" {
		return &e, s.save(ctx, run, i, e, nil)
	}
	inc(s.StepFailures)
	text := fmt.Sprintf("⚠️ Routine #%d %q, step %d (%s) failed: %s", run.r.ID, run.r.Title, i+1, st, e.Error)
	if run.r.Plan.OnError == "stop" && i+1 < len(run.r.Plan.Steps) {
		text += " The remaining steps did not run."
	}
	err := s.save(ctx, run, i, e, func(tx pgx.Tx) error {
		_, err := outbox.Enqueue(ctx, tx, text, fmt.Sprintf("schedule:%d", run.r.ID))
		return err
	})
	if err == nil {
		s.notify()
	}
	return &e, err
}

func (s *Service) finished(e *entry) {
	t := s.Now()
	e.FinishedAt = &t
}

// save sets entry i and writes all entries, together with extra (e.g. an
// outbox row) in one transaction.
func (s *Service) save(ctx context.Context, run *run, i int, e entry, extra func(pgx.Tx) error) error {
	entries := append(run.entries[:i:i], e)
	raw, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	ctx, cancel := store(ctx)
	defer cancel()
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `update routine_runs set step_results = $2 where id = $1`, run.id, raw); err != nil {
			return err
		}
		if extra != nil {
			return extra(tx)
		}
		return nil
	})
	if err == nil {
		run.entries = entries
	}
	return err
}

// finish records the outcome; a reason is sent to the user as a message
// (failed or interrupted runs).
func (s *Service) finish(ctx context.Context, run *run, outcome, reason string) error {
	ctx, cancel := store(ctx)
	defer cancel()
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `update routine_runs set finished_at = $2, outcome = $3 where id = $1`, run.id, s.Now(), outcome); err != nil {
			return err
		}
		if reason == "" {
			return nil
		}
		text := fmt.Sprintf("⚠️ Routine #%d %q stopped: %s", run.r.ID, run.r.Title, reason)
		_, err := outbox.Enqueue(ctx, tx, text, fmt.Sprintf("schedule:%d", run.r.ID))
		return err
	})
	if err != nil {
		return err
	}
	if reason != "" {
		s.notify()
	}
	if outcome == "failed" || outcome == "interrupted" {
		inc(s.RunsFailed)
	}
	slog.Info("routine run finished", "run_id", run.id, "schedule_id", run.r.ID, "outcome", outcome)
	return nil
}

func (s *Service) sleep(ctx context.Context, d time.Duration) error {
	if s.Sleep != nil {
		return s.Sleep(ctx, d)
	}
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func truncate(s string) string {
	runes := []rune(s)
	if len(runes) <= maxResult {
		return s
	}
	return string(runes[:maxResult-1]) + "…"
}
