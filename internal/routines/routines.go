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
	"unicode/utf16"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/nsc99/pa/internal/hass"
	"github.com/nsc99/pa/internal/outbox"
	"github.com/nsc99/pa/internal/recur"
)

const (
	MaxApprovalAttempts = 5
	MaxPreview          = 3800
	MaxOpenDrafts       = 3
	DraftTTL            = 24 * time.Hour
	maxTitle            = 200
	codeLetters         = "ABCDEFGHJKLMNPQRSTUVWXYZ"
)

type Service struct {
	Pool       *pgxpool.Pool
	HA         *hass.Client
	DefaultLoc *time.Location
	Now        func() time.Time

	Notify func()

	StepFailures prometheus.Counter
	RunsFailed   prometheus.Counter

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
	DraftedAt  *time.Time
}

const columns = `id, title, steps, replaces, approved_at, next_at, rrule, tz, approval_code, approval_attempts, active, drafted_at`

func scan(row pgx.Row) (routine, error) {
	var r routine
	var steps []byte
	err := row.Scan(&r.ID, &r.Title, &steps, &r.Replaces, &r.ApprovedAt, &r.NextAt, &r.RRule, &r.TZ, &r.Code, &r.Attempts, &r.Active, &r.DraftedAt)
	if err == nil {
		if jsonErr := json.Unmarshal(steps, &r.Plan); jsonErr != nil {
			err = fmt.Errorf("routine #%d: stored steps: %w", r.ID, jsonErr)
		}
	}
	return r, err
}

func (r routine) location() (*time.Location, error) {
	loc, err := time.LoadLocation(r.TZ)
	if err != nil {
		return nil, fmt.Errorf("routine #%d has an invalid stored time zone %q", r.ID, r.TZ)
	}
	return loc, nil
}

func (s *Service) displayLocation(r routine) (*time.Location, string) {
	loc, err := r.location()
	if err != nil {
		return s.DefaultLoc, fmt.Sprintf(" (invalid stored time zone %q, shown in %s)", r.TZ, s.DefaultLoc)
	}
	if loc.String() != s.DefaultLoc.String() {
		return loc, " (" + loc.String() + ")"
	}
	return loc, ""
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

type DraftInput struct {
	Title    string `json:"title" jsonschema:"short name of the routine, e.g. Evening lights"`
	At       string `json:"at" jsonschema:"local date and time YYYY-MM-DDTHH:MM in tz, no offset; for a repeating routine the first occurrence, whose time of day is used for all occurrences"`
	RRule    string `json:"rrule,omitempty" jsonschema:"optional RFC 5545 RRULE without DTSTART, e.g. FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR; omit for a one-off"`
	TZ       string `json:"tz,omitempty" jsonschema:"optional IANA time zone for at; default is the home time zone"`
	Steps    []Step `json:"steps" jsonschema:"the steps in order; each sets exactly one of tool (with args), wait, only_if, message"`
	OnError  string `json:"on_error" jsonschema:"continue: run the remaining steps after a failed step; stop: end the run at the first failure"`
	Replaces int64  `json:"replaces,omitempty" jsonschema:"number of an approved routine this draft changes; the old version keeps running until this one is approved"`
}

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
		if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtext('routine_drafts'))`); err != nil {
			return err
		}
		if err := expireDrafts(ctx, tx, now); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `select id from schedules where kind = 'routine' and active and approved_at is null order by id`)
		if err != nil {
			return err
		}
		open, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		if len(open) >= MaxOpenDrafts {
			ids := make([]string, len(open))
			for i, id := range open {
				ids[i] = fmt.Sprintf("#%d", id)
			}
			return fmt.Errorf("there are already %d routine drafts waiting for approval (%s); ask the user to approve one or discard one with routine_cancel first",
				len(open), strings.Join(ids, ", "))
		}
		r, err = scan(tx.QueryRow(ctx, `insert into schedules (kind, title, steps, replaces, next_at, rrule, tz, approval_code, drafted_at)
			values ('routine', $1, $2, $3, $4, $5, $6, $7, $8) returning `+columns,
			title, steps, replaces, next, stored, loc.String(), code, now))
		if err != nil {
			return err
		}
		preview := s.preview(r, entities, now)
		if n := utf16Len(preview); n > MaxPreview {
			return fmt.Errorf("the preview of this routine is %d characters, Telegram shows at most %d; shorten the messages or use fewer steps", n, MaxPreview)
		}
		ref := fmt.Sprintf("schedule:%d", r.ID)
		if _, err := outbox.Enqueue(ctx, tx, preview, ref); err != nil {
			return err
		}
		_, err = outbox.Enqueue(ctx, tx, fmt.Sprintf("Code for routine #%d (type it, do not reply to this message): %s", r.ID, code), ref)
		return err
	})
	if err != nil {
		return "", err
	}
	s.notify()
	return fmt.Sprintf("Draft #%d %q was sent to the user on Telegram with an approval code. It runs only after approval: "+
		"when the user tells you the code, call routine_approve with id %d and that code. You do not know the code; never guess it. "+
		"The code expires in %s.",
		r.ID, r.Title, r.ID, formatDuration(DraftTTL)), nil
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func expireDrafts(ctx context.Context, db execer, now time.Time) error {
	_, err := db.Exec(ctx, `update schedules set active = false, approval_code = null, next_at = null
		where kind = 'routine' and active and approved_at is null and drafted_at <= $1`, now.Add(-DraftTTL))
	return err
}

func utf16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

func (s *Service) preview(r routine, entities map[int]hass.Entity, now time.Time) string {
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
	fmt.Fprintf(&b, "To approve, write: approve %d <code from the next message>", r.ID)
	return b.String()
}

func (s *Service) when(r routine, now time.Time) string {
	loc, zone := s.displayLocation(r)
	if r.NextAt == nil {
		return "no further runs"
	}
	text := recur.Format(*r.NextAt, loc, now) + zone
	rule, err := r.rule()
	if err != nil {
		text += ", stored repeat rule is invalid, so it will not repeat"
	}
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

type ApproveInput struct {
	ID   int64  `json:"id" jsonschema:"routine draft number"`
	Code string `json:"code" jsonschema:"the four-letter approval code exactly as the user wrote it"`
}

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
		case r.DraftedAt == nil || now.Sub(*r.DraftedAt) >= DraftTTL:
			refusal = fmt.Errorf("routine draft #%d expired %s after it was drafted and is discarded; draft it again", r.ID, formatDuration(DraftTTL))
			_, err := tx.Exec(ctx, `update schedules set approval_code = null, active = false, next_at = null where id = $1`, r.ID)
			return err
		}
		if !strings.EqualFold(strings.TrimSpace(in.Code), *r.Code) {
			r.Attempts++
			if r.Attempts >= MaxApprovalAttempts {
				refusal = fmt.Errorf("wrong code; routine draft #%d is discarded after %d wrong codes, draft it again", r.ID, r.Attempts)
				_, err = tx.Exec(ctx, `update schedules set approval_attempts = $2, approval_code = null, active = false, next_at = null where id = $1`, r.ID, r.Attempts)
			} else {
				refusal = fmt.Errorf("wrong code for routine draft #%d; ask the user to type the code from the code message", r.ID)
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
		if r.Replaces != nil {
			var oldActive bool
			err := tx.QueryRow(ctx, `select active and approved_at is not null from schedules where id = $1 for update`, *r.Replaces).Scan(&oldActive)
			if err != nil {
				return err
			}
			if !oldActive {
				var by *int64
				if err := tx.QueryRow(ctx, `select max(id) from schedules where replaces = $1 and approved_at is not null`, *r.Replaces).Scan(&by); err != nil {
					return err
				}
				refusal = fmt.Errorf("routine #%d is no longer active, so draft #%d cannot replace it; draft #%d is discarded", *r.Replaces, r.ID, r.ID)
				if by != nil {
					refusal = fmt.Errorf("routine #%d was already replaced by #%d, so draft #%d is discarded; draft again with replaces %d", *r.Replaces, *by, r.ID, *by)
				}
				_, err = tx.Exec(ctx, `update schedules set approval_code = null, active = false, next_at = null where id = $1`, r.ID)
				return err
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

func (s *Service) Cancel(ctx context.Context, id int64) (string, error) {
	var result string
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		r, err := scan(tx.QueryRow(ctx, `select `+columns+` from schedules where id = $1 and kind = 'routine' for update`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("there is no routine #%d", id)
		}
		if err != nil {
			return err
		}
		stopped, err := tx.Exec(ctx, `update routine_runs set finished_at = $2, outcome = 'cancelled' where schedule_id = $1 and finished_at is null`, r.ID, s.Now())
		if err != nil {
			return err
		}
		if !r.Active && stopped.RowsAffected() == 0 {
			return fmt.Errorf("routine #%d is already finished or cancelled", r.ID)
		}
		if _, err := tx.Exec(ctx, `update schedules set active = false, next_at = null, approval_code = null where id = $1`, r.ID); err != nil {
			return err
		}
		switch {
		case r.ApprovedAt == nil:
			result = fmt.Sprintf("Discarded routine draft #%d %q.", r.ID, r.Title)
		default:
			result = fmt.Sprintf("Cancelled routine #%d %q; it will not run again.", r.ID, r.Title)
		}
		if stopped.RowsAffected() > 0 {
			result += " The run in progress stops before its next step; a step already running finishes."
		}
		return nil
	})
	return result, err
}

func (s *Service) List(ctx context.Context) (string, error) {
	now := s.Now()
	rows, err := s.Pool.Query(ctx, `select `+columns+` from schedules
		where kind = 'routine' and active and (approved_at is not null or drafted_at > $1)
		order by approved_at is null, next_at nulls last, id`, now.Add(-DraftTTL))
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
		loc, _ := s.displayLocation(r)
		if last, ok, err := s.lastRun(ctx, r.ID, loc, now); err != nil {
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

func (s *Service) describe(r routine, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Routine #%d %q", r.ID, r.Title)
	if r.ApprovedAt == nil && r.DraftedAt != nil {
		loc, _ := s.displayLocation(r)
		fmt.Fprintf(&b, " (draft, waiting for the approval code until %s)", recur.Format(r.DraftedAt.Add(DraftTTL), loc, now))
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
