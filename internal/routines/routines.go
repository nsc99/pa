// Package routines stores routines (schedules of kind 'routine'): the model
// drafts one, the user approves it with a code that only Telegram shows, and
// the scheduler runs its steps against Home Assistant without the model.
package routines

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/nsc99/pa/internal/hass"
	"github.com/nsc99/pa/internal/outbox"
	"github.com/nsc99/pa/internal/recur"
)

const (
	// MaxApprovalAttempts wrong codes discard a draft.
	MaxApprovalAttempts = 5
	maxTitle            = 200
	codeLetters         = "ABCDEFGHJKLMNPQRSTUVWXYZ" // no I and O, they read like 1 and 0
)

// Service implements routines on Postgres and Home Assistant.
type Service struct {
	Pool       *pgxpool.Pool
	HA         *hass.Client
	DefaultLoc *time.Location
	Now        func() time.Time
	// Notify is called after messages were queued in the outbox.
	Notify func()
	// StepFailures and RunsFailed may be nil in tests.
	StepFailures prometheus.Counter
	RunsFailed   prometheus.Counter
	// Sleep waits for d or until ctx ends; nil uses a timer.
	Sleep func(ctx context.Context, d time.Duration) error

	mu      sync.Mutex
	running map[int64]bool
	wg      sync.WaitGroup
}

type routine struct {
	ID         int64
	Title      string
	Plan       Plan
	Replaces   *int64
	ApprovedAt *time.Time
	NextAt     *time.Time
	RRule      *string
	TZ         string
	Code       *string
	Attempts   int
	Active     bool
}

const columns = `id, title, steps, replaces, approved_at, next_at, rrule, tz, approval_code, approval_attempts, active`

func scan(row pgx.Row) (routine, error) {
	var r routine
	var steps []byte
	err := row.Scan(&r.ID, &r.Title, &steps, &r.Replaces, &r.ApprovedAt, &r.NextAt, &r.RRule, &r.TZ, &r.Code, &r.Attempts, &r.Active)
	if err == nil {
		if jsonErr := json.Unmarshal(steps, &r.Plan); jsonErr != nil {
			err = fmt.Errorf("routine #%d: stored steps: %w", r.ID, jsonErr)
		}
	}
	return r, err
}

func (r routine) location() *time.Location {
	loc, err := time.LoadLocation(r.TZ)
	if err != nil {
		return time.UTC
	}
	return loc
}

func (r routine) rule() (*recur.Rule, error) {
	if r.RRule == nil {
		return nil, nil
	}
	return recur.Decode(*r.RRule)
}

func (s *Service) notify() {
	if s.Notify != nil {
		s.Notify()
	}
}

func inc(c prometheus.Counter) {
	if c != nil {
		c.Inc()
	}
}

// DraftInput are routine_draft's arguments.
type DraftInput struct {
	Title    string `json:"title" jsonschema:"short name of the routine, e.g. Evening lights"`
	At       string `json:"at" jsonschema:"local date and time YYYY-MM-DDTHH:MM in tz, no offset; for a repeating routine the first occurrence, whose time of day is used for all occurrences"`
	RRule    string `json:"rrule,omitempty" jsonschema:"optional RFC 5545 RRULE without DTSTART, e.g. FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR; omit for a one-off"`
	TZ       string `json:"tz,omitempty" jsonschema:"optional IANA time zone for at; default is the home time zone"`
	Steps    []Step `json:"steps" jsonschema:"the steps in order; each sets exactly one of tool (with args), wait, only_if, message"`
	OnError  string `json:"on_error" jsonschema:"continue: run the remaining steps after a failed step; stop: end the run at the first failure"`
	Replaces int64  `json:"replaces,omitempty" jsonschema:"number of an approved routine this draft changes; the old version keeps running until this one is approved"`
}

// Draft validates a routine against Home Assistant, stores it unapproved and
// sends the preview with the approval code to Telegram. The result never
// contains the code.
func (s *Service) Draft(ctx context.Context, in DraftInput) (string, error) {
	now := s.Now()
	title := strings.Join(strings.Fields(in.Title), " ")
	if title == "" {
		return "", errors.New("title is empty")
	}
	if len([]rune(title)) > maxTitle {
		return "", fmt.Errorf("title is longer than %d characters", maxTitle)
	}
	loc, err := recur.LoadZone(in.TZ, s.DefaultLoc)
	if err != nil {
		return "", err
	}
	at, err := recur.ParseLocal(in.At, loc)
	if err != nil {
		return "", err
	}
	next, stored, err := recur.First(in.RRule, at, now, loc)
	if err != nil {
		return "", err
	}
	plan := Plan{Steps: in.Steps, OnError: in.OnError}
	if err := plan.check(); err != nil {
		return "", err
	}
	var replaces *int64
	if in.Replaces != 0 {
		old, err := s.load(ctx, s.Pool, in.Replaces)
		if err != nil {
			return "", err
		}
		if !old.Active || old.ApprovedAt == nil {
			return "", fmt.Errorf("routine #%d is not an active approved routine", old.ID)
		}
		replaces = &old.ID
	}
	entities, err := checkHA(ctx, s.HA, plan)
	if err != nil {
		return "", err
	}
	code, err := newCode()
	if err != nil {
		return "", err
	}
	steps, err := json.Marshal(plan)
	if err != nil {
		return "", err
	}
	var r routine
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var err error
		r, err = scan(tx.QueryRow(ctx, `insert into schedules (kind, title, steps, replaces, next_at, rrule, tz, approval_code)
			values ('routine', $1, $2, $3, $4, $5, $6, $7) returning `+columns,
			title, steps, replaces, next, stored, loc.String(), code))
		if err != nil {
			return err
		}
		_, err = outbox.Enqueue(ctx, tx, s.preview(r, entities, code, now), fmt.Sprintf("schedule:%d", r.ID))
		return err
	})
	if err != nil {
		return "", err
	}
	s.notify()
	return fmt.Sprintf("Draft #%d %q was sent to the user on Telegram with an approval code. It runs only after approval: "+
		"when the user tells you the code, call routine_approve with id %d and that code. You do not know the code; never guess it.",
		r.ID, r.Title, r.ID), nil
}

// preview is the Telegram message for a draft.
func (s *Service) preview(r routine, entities map[int]hass.Entity, code string, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "New routine #%d %q", r.ID, r.Title)
	if r.Replaces != nil {
		fmt.Fprintf(&b, ", replaces #%d", *r.Replaces)
	}
	b.WriteString("\n")
	b.WriteString(s.when(r, now))
	b.WriteString("\n")
	for i, st := range r.Plan.Steps {
		fmt.Fprintf(&b, "%d. %s", i+1, st)
		if e, ok := entities[i]; ok {
			fmt.Fprintf(&b, " (%s, now %s)", e, e.State)
		}
		b.WriteString("\n")
	}
	if r.Plan.OnError == "continue" {
		b.WriteString("If a step fails: continue with the next step.\n")
	} else {
		b.WriteString("If a step fails: stop.\n")
	}
	fmt.Fprintf(&b, "To approve, reply: approve %d %s", r.ID, code)
	return b.String()
}

// when renders the schedule: "Mon 7 Dec, 22:30, repeats FREQ=... (then ...)".
func (s *Service) when(r routine, now time.Time) string {
	loc := r.location()
	zone := ""
	if loc.String() != s.DefaultLoc.String() {
		zone = " (" + loc.String() + ")"
	}
	if r.NextAt == nil {
		return "no further runs"
	}
	text := recur.Format(*r.NextAt, loc, now) + zone
	rule, _ := r.rule()
	if rule != nil {
		text += ", repeats " + rule.Body
		var then []string
		t := *r.NextAt
		for range 2 {
			if t = rule.Next(t, false); t.IsZero() {
				break
			}
			then = append(then, recur.Format(t, loc, now))
		}
		if len(then) > 0 {
			text += " (then " + strings.Join(then, "; ") + ")"
		}
	}
	return text
}

func newCode() (string, error) {
	b := make([]byte, 4)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(codeLetters))))
		if err != nil {
			return "", err
		}
		b[i] = codeLetters[n.Int64()]
	}
	return string(b), nil
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (s *Service) load(ctx context.Context, q querier, id int64) (routine, error) {
	r, err := scan(q.QueryRow(ctx, `select `+columns+` from schedules where id = $1 and kind = 'routine'`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return r, fmt.Errorf("there is no routine #%d", id)
	}
	return r, err
}

// ApproveInput are routine_approve's arguments.
type ApproveInput struct {
	ID   int64  `json:"id" jsonschema:"routine draft number"`
	Code string `json:"code" jsonschema:"the four-letter approval code exactly as the user wrote it"`
}

// Approve activates a draft when the code matches. Wrong codes count; after
// MaxApprovalAttempts the draft is discarded.
func (s *Service) Approve(ctx context.Context, in ApproveInput) (string, error) {
	now := s.Now()
	var result string
	var refusal error
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		r, err := scan(tx.QueryRow(ctx, `select `+columns+` from schedules where id = $1 and kind = 'routine' for update`, in.ID))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("there is no routine #%d", in.ID)
		}
		if err != nil {
			return err
		}
		switch {
		case r.ApprovedAt != nil:
			return fmt.Errorf("routine #%d is already approved", r.ID)
		case !r.Active || r.Code == nil:
			return fmt.Errorf("routine draft #%d was discarded; draft it again", r.ID)
		}
		if !strings.EqualFold(strings.TrimSpace(in.Code), *r.Code) {
			r.Attempts++
			if r.Attempts >= MaxApprovalAttempts {
				refusal = fmt.Errorf("wrong code; routine draft #%d is discarded after %d wrong codes, draft it again", r.ID, r.Attempts)
				_, err = tx.Exec(ctx, `update schedules set approval_attempts = $2, approval_code = null, active = false, next_at = null where id = $1`, r.ID, r.Attempts)
			} else {
				refusal = fmt.Errorf("wrong code for routine draft #%d; ask the user for the code in the draft message", r.ID)
				_, err = tx.Exec(ctx, `update schedules set approval_attempts = $2 where id = $1`, r.ID, r.Attempts)
			}
			return err
		}
		if r.NextAt != nil && !r.NextAt.After(now) {
			rule, err := r.rule()
			if err != nil {
				return err
			}
			r.NextAt = nil
			if rule != nil {
				if next := rule.Next(now, false); !next.IsZero() {
					r.NextAt = &next
				}
			}
			if r.NextAt == nil {
				return fmt.Errorf("routine draft #%d has no future run left; draft it again with a new time", r.ID)
			}
		}
		r.ApprovedAt, r.Code = &now, nil
		if _, err := tx.Exec(ctx, `update schedules set approved_at = $2, approval_code = null, next_at = $3 where id = $1`, r.ID, now, r.NextAt); err != nil {
			return err
		}
		if r.Replaces != nil {
			if _, err := tx.Exec(ctx, `update schedules set active = false, next_at = null where id = $1 and kind = 'routine'`, *r.Replaces); err != nil {
				return err
			}
			result = fmt.Sprintf("Approved; routine #%d replaces #%d, which will not run again. ", r.ID, *r.Replaces)
		} else {
			result = "Approved. "
		}
		result += s.describe(r, now)
		return nil
	})
	if err != nil {
		return "", err
	}
	return result, refusal
}

// Cancel stops a routine or discards a draft. A run in progress finishes.
func (s *Service) Cancel(ctx context.Context, id int64) (string, error) {
	r, err := s.load(ctx, s.Pool, id)
	if err != nil {
		return "", err
	}
	if !r.Active {
		return "", fmt.Errorf("routine #%d is already finished or cancelled", r.ID)
	}
	if _, err := s.Pool.Exec(ctx, `update schedules set active = false, next_at = null, approval_code = null where id = $1`, r.ID); err != nil {
		return "", err
	}
	if r.ApprovedAt == nil {
		return fmt.Sprintf("Discarded routine draft #%d %q.", r.ID, r.Title), nil
	}
	return fmt.Sprintf("Cancelled routine #%d %q; it will not run again.", r.ID, r.Title), nil
}

// List describes active routines and pending drafts with their last run.
func (s *Service) List(ctx context.Context) (string, error) {
	now := s.Now()
	rows, err := s.Pool.Query(ctx, `select `+columns+` from schedules
		where kind = 'routine' and active
		order by approved_at is null, next_at nulls last, id`)
	if err != nil {
		return "", err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (routine, error) { return scan(row) })
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Now: %s (%s).\n", recur.Format(now, s.DefaultLoc, now), s.DefaultLoc)
	if len(list) == 0 {
		b.WriteString("No routines.")
	}
	for _, r := range list {
		b.WriteString(s.describe(r, now))
		if last, ok, err := s.lastRun(ctx, r.ID, r.location(), now); err != nil {
			return "", err
		} else if ok {
			b.WriteString("\n  last run: " + last)
		}
		b.WriteString("\n")
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

func (s *Service) lastRun(ctx context.Context, id int64, loc *time.Location, now time.Time) (string, bool, error) {
	var started time.Time
	var outcome *string
	err := s.Pool.QueryRow(ctx, `select started_at, outcome from routine_runs where schedule_id = $1 order by id desc limit 1`, id).Scan(&started, &outcome)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	state := "in progress"
	if outcome != nil {
		state = *outcome
	}
	return recur.Format(started, loc, now) + ", " + state, true, nil
}

// describe renders a routine for tool results.
func (s *Service) describe(r routine, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Routine #%d %q", r.ID, r.Title)
	if r.ApprovedAt == nil {
		b.WriteString(" (draft, waiting for the approval code)")
	}
	if r.Replaces != nil {
		fmt.Fprintf(&b, " (replaces #%d)", *r.Replaces)
	}
	b.WriteString(": " + s.when(r, now) + "; on_error " + r.Plan.OnError)
	for i, st := range r.Plan.Steps {
		fmt.Fprintf(&b, "\n  %d. %s", i+1, st)
	}
	return b.String()
}
