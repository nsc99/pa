package recur

import (
	"errors"
	"fmt"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/teambition/rrule-go"
)

var localLayouts = []string{"2006-01-02T15:04", "2006-01-02T15:04:05", "2006-01-02 15:04", "2006-01-02 15:04:05"}

func ParseLocal(s string, loc *time.Location) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, layout := range localLayouts {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("time %q must be local wall-clock time YYYY-MM-DDTHH:MM, without offset", s)
}

func ParseDate(s string) (time.Time, error) {
	t, err := time.Parse("2006-01-02", strings.TrimSpace(s))
	if err != nil {
		return time.Time{}, fmt.Errorf("date %q must be YYYY-MM-DD", s)
	}
	return t, nil
}

func LoadZone(name string, fallback *time.Location) (*time.Location, error) {
	if name == "" {
		return fallback, nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil || name == "Local" {
		return nil, fmt.Errorf("unknown time zone %q, use an IANA name such as Europe/Berlin", name)
	}
	return loc, nil
}

func Format(t time.Time, loc *time.Location, now time.Time) string {
	t = t.In(loc)
	if t.Year() != now.In(loc).Year() {
		return t.Format("Mon 2 Jan 2006, 15:04")
	}
	return t.Format("Mon 2 Jan, 15:04")
}

func FormatDate(d time.Time, now time.Time) string {
	if d.Year() != now.Year() {
		return d.Format("Mon 2 Jan 2006")
	}
	return d.Format("Mon 2 Jan")
}

type Rule struct {
	Body    string
	DTStart time.Time
	rule    *rrule.RRule
}

func NewRule(body string, dtstart time.Time) (*Rule, error) {
	body = strings.TrimSpace(strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(body)), "RRULE:"))
	if body == "" {
		return nil, errors.New("empty RRULE")
	}
	if strings.ContainsAny(body, "\n\r") || strings.Contains(body, "DTSTART") {
		return nil, errors.New("RRULE must be a single rule without DTSTART; the start comes from the time given")
	}
	opt, err := rrule.StrToROptionInLocation(body, dtstart.Location())
	if err != nil {
		return nil, fmt.Errorf("invalid RRULE %q: %v", body, err)
	}
	if opt.Freq == rrule.SECONDLY || opt.Freq == rrule.MINUTELY {
		return nil, errors.New("RRULE frequency must be HOURLY or slower")
	}
	opt.Dtstart = dtstart.Truncate(time.Second)
	r, err := rrule.NewRRule(*opt)
	if err != nil {
		return nil, fmt.Errorf("invalid RRULE %q: %v", body, err)
	}
	return &Rule{Body: body, DTStart: opt.Dtstart, rule: r}, nil
}

func (r *Rule) Next(t time.Time, inclusive bool) time.Time {
	return r.rule.After(t, inclusive)
}

func (r *Rule) Encode() string {
	return fmt.Sprintf("DTSTART;TZID=%s:%s\nRRULE:%s", r.DTStart.Location(), r.DTStart.Format("20060102T150405"), r.Body)
}

func Decode(stored string) (*Rule, error) {
	head, body, ok := strings.Cut(stored, "\nRRULE:")
	value, found := strings.CutPrefix(head, "DTSTART;")
	if !ok || !found {
		return nil, fmt.Errorf("stored rule %q is not DTSTART;TZID=...\\nRRULE:...", stored)
	}
	dtstart, err := rrule.StrToDtStart(value, time.UTC)
	if err != nil {
		return nil, fmt.Errorf("stored rule DTSTART: %v", err)
	}
	return NewRule(body, dtstart)
}

func First(body string, at, now time.Time, loc *time.Location) (time.Time, *string, error) {
	if strings.TrimSpace(body) == "" {
		if !at.After(now) {
			return time.Time{}, nil, fmt.Errorf("%s is in the past (now: %s)", Format(at, loc, now), Format(now, loc, now))
		}
		return at, nil, nil
	}
	rule, err := NewRule(body, at)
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
		return time.Time{}, nil, fmt.Errorf("RRULE %s starting %s has no future occurrence", rule.Body, Format(at, loc, now))
	}
	stored := rule.Encode()
	return next, &stored, nil
}
