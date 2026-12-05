// Package reminders stores reminders as schedules of kind 'reminder', fires
// them into the outbox without the model, and exposes them as MCP tools.
package reminders

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nsc99/pa/internal/outbox"
	"github.com/nsc99/pa/internal/recur"
)

const (
	// LateAfter marks a reminder as late when it fires this long after its due
	// time (normal scheduling delay is at most one 15 s tick).
	LateAfter = 2 * time.Minute
	// MinNag is the shortest nag interval.
	MinNag = 5 * time.Minute
	// maxFirePerTick bounds one tick; the rest fire on the next tick.
	maxFirePerTick = 100
	maxTitle       = 500
)

// Service implements reminders on Postgres.
type Service struct {
	Pool       *pgxpool.Pool
	DefaultLoc *time.Location
	Now        func() time.Time
	// Notify is called after reminders were queued in the outbox.
	Notify func()
}

type reminder struct {
	ID       int64
	Title    string
	NextAt   *time.Time
	NagAt    *time.Time
	RRule    *string
	TZ       string
	NagEvery time.Duration
	Active   bool
}

const columns = `id, title, next_at, nag_at, rrule, tz, coalesce(extract(epoch from nag_every)::bigint, 0), active`

func scan(row pgx.Row) (reminder, error) {
	var r reminder
	var nagSeconds int64
	err := row.Scan(&r.ID, &r.Title, &r.NextAt, &r.NagAt, &r.RRule, &r.TZ, &nagSeconds, &r.Active)
	r.NagEvery = time.Duration(nagSeconds) * time.Second
	return r, err
}

// location loads the reminder's zone. Zones are validated on write, so an
// error means the row was changed outside the tools or tzdata is missing.
func (r reminder) location() (*time.Location, error) {
	loc, err := time.LoadLocation(r.TZ)
	if err != nil {
		return nil, fmt.Errorf("reminder #%d has an invalid stored time zone %q", r.ID, r.TZ)
	}
	return loc, nil
}

func (r reminder) rule() (*recur.Rule, error) {
	if r.RRule == nil {
		return nil, nil
	}
	return recur.Decode(*r.RRule)
}

// FireDue queues every reminder whose next time or nag time has come. Each
// reminder is fired in its own transaction: outbox row and schedule update
// commit together, so a crash neither loses nor repeats a reminder.
func (s *Service) FireDue(ctx context.Context, now time.Time) error {
	fired := 0
	defer func() {
		if fired > 0 && s.Notify != nil {
			s.Notify()
		}
	}()
	for fired < maxFirePerTick {
		found, err := s.fireOne(ctx, now)
		if err != nil || !found {
			return err
		}
		fired++
	}
	return nil
}

func (s *Service) fireOne(ctx context.Context, now time.Time) (bool, error) {
	found := false
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		r, err := scan(tx.QueryRow(ctx, `select `+columns+` from schedules
			where kind = 'reminder' and active and least(next_at, nag_at) <= $1
			order by least(next_at, nag_at), id
			limit 1 for update skip locked`, now))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		loc, zoneErr := r.location()
		if zoneErr != nil {
			// next_at is an instant, so it still fires on time; only the
			// repeat rule and the displayed dates need the zone.
			slog.Error("reminder has an invalid stored time zone; firing it as a one-off", "schedule_id", r.ID, "tz", r.TZ)
			loc = s.DefaultLoc
		}
		var text string
		nextAt, nagAt := r.NextAt, r.NagAt
		if r.NextAt != nil && !r.NextAt.After(now) {
			text = fmt.Sprintf("⏰ %s (#%d)", r.Title, r.ID)
			if now.Sub(*r.NextAt) > LateAfter {
				text += fmt.Sprintf(", late: was due %s", recur.Format(*r.NextAt, loc, now))
			}
			nextAt = nil
			if zoneErr != nil {
				text += ". Its time zone is invalid, so it will not repeat; set a new time with tz."
			} else if rule, err := r.rule(); err != nil {
				slog.Error("reminder has an invalid stored rule; firing it as a one-off", "schedule_id", r.ID, "error", err)
				text += ". Its repeat rule is invalid, so it will not repeat; set a new one."
			} else if rule != nil {
				if next := rule.Next(now, false); !next.IsZero() {
					nextAt = &next
				}
			}
			nagAt = nil
			if r.NagEvery > 0 {
				nag := now.Add(r.NagEvery)
				nagAt = &nag
			}
		} else {
			text = fmt.Sprintf("⏰ Still open: %s (#%d)", r.Title, r.ID)
			nagAt = nil
			if r.NagEvery > 0 {
				nag := now.Add(r.NagEvery)
				nagAt = &nag
			}
		}
		if _, err := outbox.Enqueue(ctx, tx, text, fmt.Sprintf("schedule:%d", r.ID)); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `update schedules set next_at = $2, nag_at = $3, active = $4 where id = $1`,
			r.ID, nextAt, nagAt, nextAt != nil || nagAt != nil)
		return err
	})
	return found, err
}

// CreateInput are reminder_create's arguments.
type CreateInput struct {
	Title    string `json:"title" jsonschema:"what to remind about, as the reminder message should say it"`
	At       string `json:"at" jsonschema:"local date and time YYYY-MM-DDTHH:MM in tz, no offset; for a repeating reminder the first occurrence, whose time of day is used for all occurrences"`
	RRule    string `json:"rrule,omitempty" jsonschema:"optional RFC 5545 RRULE without DTSTART for a repeating reminder, e.g. FREQ=DAILY or FREQ=WEEKLY;BYDAY=MO,TH or FREQ=MONTHLY;BYMONTHDAY=1; omit for a one-off"`
	NagEvery string `json:"nag_every,omitempty" jsonschema:"optional: repeat the reminder at this interval until it is marked done, e.g. 15m, 1h, 1h30m (at least 5m)"`
	TZ       string `json:"tz,omitempty" jsonschema:"optional IANA time zone for at, e.g. Asia/Tokyo; default is the home time zone"`
}

// Create stores a reminder and describes the resolved schedule.
func (s *Service) Create(ctx context.Context, in CreateInput) (string, error) {
	now := s.Now()
	title, err := cleanTitle(in.Title)
	if err != nil {
		return "", err
	}
	loc, err := recur.LoadZone(in.TZ, s.DefaultLoc)
	if err != nil {
		return "", err
	}
	at, err := recur.ParseLocal(in.At, loc)
	if err != nil {
		return "", err
	}
	nag, err := parseNag(in.NagEvery)
	if err != nil {
		return "", err
	}
	next, stored, err := schedule(in.RRule, at, now, loc)
	if err != nil {
		return "", err
	}
	r, err := scan(s.Pool.QueryRow(ctx, `insert into schedules (kind, title, next_at, rrule, tz, nag_every)
		values ('reminder', $1, $2, $3, $4, make_interval(secs => $5::float8))
		returning `+columns, title, next, stored, loc.String(), nagSeconds(nag)))
	if err != nil {
		return "", err
	}
	return "Created " + s.describe(r, now), nil
}

// schedule resolves at and an optional rule body into the first fire time
// and the stored rule text.
func schedule(body string, at, now time.Time, loc *time.Location) (time.Time, *string, error) {
	if strings.TrimSpace(body) == "" {
		if !at.After(now) {
			return time.Time{}, nil, fmt.Errorf("%s is in the past (now: %s)", recur.Format(at, loc, now), recur.Format(now, loc, now))
		}
		return at, nil, nil
	}
	rule, err := recur.NewRule(body, at)
	if err != nil {
		return time.Time{}, nil, err
	}
	var next time.Time
	if at.After(now) {
		next = rule.Next(at, true)
	} else {
		next = rule.Next(now, false)
	}
	if next.IsZero() {
		return time.Time{}, nil, fmt.Errorf("RRULE %s starting %s has no future occurrence", rule.Body, recur.Format(at, loc, now))
	}
	stored := rule.Encode()
	return next, &stored, nil
}

// List describes all active reminders, soonest first.
func (s *Service) List(ctx context.Context) (string, error) {
	now := s.Now()
	rows, err := s.Pool.Query(ctx, `select `+columns+` from schedules
		where kind = 'reminder' and active
		order by least(next_at, nag_at) nulls last, id`)
	if err != nil {
		return "", err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (reminder, error) { return scan(row) })
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Now: %s (%s).\n", recur.Format(now, s.DefaultLoc, now), s.DefaultLoc)
	if len(list) == 0 {
		b.WriteString("No active reminders.")
	}
	for _, r := range list {
		b.WriteString(s.describe(r, now))
		b.WriteString("\n")
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

// UpdateInput are reminder_update's arguments. Omitted fields stay unchanged.
type UpdateInput struct {
	ID          int64   `json:"id" jsonschema:"reminder number, shown as (#id) in messages"`
	Title       *string `json:"title,omitempty" jsonschema:"new text"`
	At          *string `json:"at,omitempty" jsonschema:"move the reminder: new local date and time YYYY-MM-DDTHH:MM (for a repeating reminder the new first occurrence and time of day); reactivates a finished reminder"`
	RRule       *string `json:"rrule,omitempty" jsonschema:"new RRULE without DTSTART; empty string makes it a one-off"`
	NagEvery    *string `json:"nag_every,omitempty" jsonschema:"new nag interval such as 30m; empty string stops nagging"`
	TZ          *string `json:"tz,omitempty" jsonschema:"IANA time zone for at; only together with at"`
	SnoozeUntil *string `json:"snooze_until,omitempty" jsonschema:"local date and time YYYY-MM-DDTHH:MM to remind again once, e.g. for 'in an hour' after a reminder fired; the regular schedule stays as it is"`
	SkipNext    bool    `json:"skip_next,omitempty" jsonschema:"true skips the next occurrence of a repeating reminder, e.g. 'not tomorrow'; the series continues after it"`
	Cancel      bool    `json:"cancel,omitempty" jsonschema:"true stops the reminder for good, including all future repeats"`
}

// Update changes a reminder in place, keeping its number.
func (s *Service) Update(ctx context.Context, in UpdateInput) (string, error) {
	now := s.Now()
	var result string
	err := s.modify(ctx, in.ID, func(r *reminder) error {
		if in.Cancel {
			r.NextAt, r.NagAt, r.Active = nil, nil, false
			result = fmt.Sprintf("Cancelled #%d %q; it will not fire again.", r.ID, r.Title)
			return nil
		}
		if !r.Active && in.At == nil && in.SnoozeUntil == nil {
			return fmt.Errorf("reminder #%d is finished; give at to schedule it again", r.ID)
		}
		loc, zoneErr := r.location()
		if in.TZ != nil {
			if in.At == nil {
				return errors.New("tz can only be changed together with at")
			}
			var err error
			if loc, err = recur.LoadZone(*in.TZ, s.DefaultLoc); err != nil {
				return err
			}
		} else if zoneErr != nil {
			return fmt.Errorf("%w; give at and tz", zoneErr)
		}
		if in.Title != nil {
			title, err := cleanTitle(*in.Title)
			if err != nil {
				return err
			}
			r.Title = title
		}
		if in.NagEvery != nil {
			nag, err := parseNag(*in.NagEvery)
			if err != nil {
				return err
			}
			r.NagEvery = nag
			if nag == 0 {
				r.NagAt = nil
			}
		}
		if in.At != nil || in.RRule != nil {
			current, err := r.rule()
			if err != nil {
				return fmt.Errorf("reminder #%d has an invalid stored rule; give at and rrule", r.ID)
			}
			body := ""
			if in.RRule != nil {
				body = *in.RRule
			} else if current != nil {
				body = current.Body
			}
			var start time.Time
			switch {
			case in.At != nil:
				if start, err = recur.ParseLocal(*in.At, loc); err != nil {
					return err
				}
				r.NagAt = nil // a moved reminder no longer nags about the old time
			case strings.TrimSpace(body) == "" && r.NextAt != nil:
				// A one-off at the next time; DTSTART is usually in the past.
				start = *r.NextAt
			case strings.TrimSpace(body) == "":
				return fmt.Errorf("reminder #%d has no next time; give at", r.ID)
			case current != nil:
				start = current.DTStart
			case r.NextAt != nil:
				start = *r.NextAt
			default:
				return fmt.Errorf("reminder #%d has already fired; give at", r.ID)
			}
			next, stored, err := schedule(body, start.In(loc), now, loc)
			if err != nil {
				return err
			}
			r.NextAt, r.RRule, r.TZ, r.Active = &next, stored, loc.String(), true
		}
		if in.SkipNext {
			if in.At != nil || in.RRule != nil {
				return errors.New("skip_next cannot be combined with at or rrule")
			}
			rule, err := r.rule()
			if err != nil || rule == nil {
				return fmt.Errorf("reminder #%d does not repeat; use at to move it or cancel to drop it", r.ID)
			}
			if r.NextAt == nil {
				return fmt.Errorf("reminder #%d has no further occurrence to skip", r.ID)
			}
			skipped := *r.NextAt
			r.NextAt = nil
			if next := rule.Next(skipped, false); !next.IsZero() {
				r.NextAt = &next
			}
			r.Active = r.NextAt != nil || r.NagAt != nil
			result = fmt.Sprintf("Skipped %s. ", recur.Format(skipped, loc, now))
		}
		if in.SnoozeUntil != nil {
			until, err := recur.ParseLocal(*in.SnoozeUntil, loc)
			if err != nil {
				return err
			}
			if !until.After(now) {
				return fmt.Errorf("snooze_until %s is in the past", recur.Format(until, loc, now))
			}
			r.NagAt, r.Active = &until, true
		}
		result += "Updated " + s.describe(*r, now)
		return nil
	})
	return result, err
}

// Done acknowledges a reminder: it stops nagging and a one-off is finished.
// It never moves a repeating schedule: after a fire next_at already points at
// the next occurrence. Skipping one is reminder_update skip_next.
func (s *Service) Done(ctx context.Context, id int64) (string, error) {
	now := s.Now()
	var result string
	err := s.modify(ctx, id, func(r *reminder) error {
		if !r.Active {
			return fmt.Errorf("reminder #%d is already finished", r.ID)
		}
		r.NagAt = nil
		if r.RRule == nil {
			r.NextAt = nil
		}
		r.Active = r.NextAt != nil
		if !r.Active {
			result = fmt.Sprintf("Done: #%d %q is finished.", r.ID, r.Title)
		} else {
			result = "Acknowledged; schedule unchanged, next: " + s.describe(*r, now)
		}
		return nil
	})
	return result, err
}

// modify loads a reminder for update, applies change and writes it back.
func (s *Service) modify(ctx context.Context, id int64, change func(*reminder) error) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		r, err := scan(tx.QueryRow(ctx, `select `+columns+` from schedules where id = $1 and kind = 'reminder' for update`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("there is no reminder #%d", id)
		}
		if err != nil {
			return err
		}
		if err := change(&r); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `update schedules set title = $2, next_at = $3, nag_at = $4, rrule = $5, tz = $6,
			nag_every = make_interval(secs => $7::float8), active = $8 where id = $1`,
			r.ID, r.Title, r.NextAt, r.NagAt, r.RRule, r.TZ, nagSeconds(r.NagEvery), r.Active)
		return err
	})
}

// describe renders one reminder for tool results, with resolved local dates.
func (s *Service) describe(r reminder, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#%d %q", r.ID, r.Title)
	if !r.Active {
		b.WriteString(": finished")
		return b.String()
	}
	loc, err := r.location()
	zone := ""
	switch {
	case err != nil:
		loc = s.DefaultLoc
		zone = fmt.Sprintf(" (invalid time zone %q, shown in %s)", r.TZ, loc)
	case loc.String() != s.DefaultLoc.String():
		zone = " (" + loc.String() + ")"
	}
	rule, _ := r.rule()
	if r.NextAt != nil {
		fmt.Fprintf(&b, ": %s%s", recur.Format(*r.NextAt, loc, now), zone)
	}
	if rule != nil {
		fmt.Fprintf(&b, ", repeats %s", rule.Body)
		if r.NextAt != nil {
			var then []string
			t := *r.NextAt
			for range 2 {
				if t = rule.Next(t, false); t.IsZero() {
					break
				}
				then = append(then, recur.Format(t, loc, now))
			}
			if len(then) > 0 {
				fmt.Fprintf(&b, " (then %s)", strings.Join(then, "; "))
			}
		} else {
			b.WriteString(", no further occurrences")
		}
	}
	if r.NagEvery > 0 {
		fmt.Fprintf(&b, ", nags every %s until done", formatDuration(r.NagEvery))
	}
	if r.NagAt != nil {
		fmt.Fprintf(&b, "; waiting for done, next nudge %s%s", recur.Format(*r.NagAt, loc, now), zone)
	}
	return b.String()
}

func cleanTitle(title string) (string, error) {
	title = strings.Join(strings.Fields(title), " ")
	if title == "" {
		return "", errors.New("title is empty")
	}
	if len([]rune(title)) > maxTitle {
		return "", fmt.Errorf("title is longer than %d characters", maxTitle)
	}
	return title, nil
}

func parseNag(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("nag_every %q must look like 15m, 1h or 1h30m", s)
	}
	if d < MinNag {
		return 0, fmt.Errorf("nag_every must be at least %s", formatDuration(MinNag))
	}
	return d.Truncate(time.Second), nil
}

func nagSeconds(d time.Duration) *float64 {
	if d <= 0 {
		return nil
	}
	s := d.Seconds()
	return &s
}

// formatDuration renders 30m, 1h, 1h30m instead of 30m0s, 1h0m0s, 1h30m0s.
func formatDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
