// Package recur turns the model's local times and RRULEs into instants.
//
// Times are wall-clock times in a schedule's IANA zone. Recurrences are
// evaluated in that zone, so "every day at 8" stays at 08:00 local across DST.
package recur

import (
	"errors"
	"fmt"
	"strings"
	"time"
	_ "time/tzdata" // the image has no zoneinfo; zones must not depend on the host

	"github.com/teambition/rrule-go"
)

var localLayouts = []string{"2006-01-02T15:04", "2006-01-02T15:04:05", "2006-01-02 15:04", "2006-01-02 15:04:05"}

// ParseLocal parses a wall-clock time such as 2026-12-10T18:00 in loc.
// An offset or zone in the input is rejected: the zone comes from the schedule.
func ParseLocal(s string, loc *time.Location) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, layout := range localLayouts {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("time %q must be local wall-clock time YYYY-MM-DDTHH:MM, without offset", s)
}

// ParseDate parses YYYY-MM-DD.
func ParseDate(s string) (time.Time, error) {
	t, err := time.Parse("2006-01-02", strings.TrimSpace(s))
	if err != nil {
		return time.Time{}, fmt.Errorf("date %q must be YYYY-MM-DD", s)
	}
	return t, nil
}

// LoadZone resolves an IANA zone name, using fallback for "".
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

// Format renders t in loc the way tool results echo it: "Thu 10 Dec, 18:00",
// with the year added when it is not the year of now.
func Format(t time.Time, loc *time.Location, now time.Time) string {
	t = t.In(loc)
	if t.Year() != now.In(loc).Year() {
		return t.Format("Mon 2 Jan 2006, 15:04")
	}
	return t.Format("Mon 2 Jan, 15:04")
}

// FormatDate renders a calendar date: "Thu 10 Dec", with the year when it differs from now's.
func FormatDate(d time.Time, now time.Time) string {
	if d.Year() != now.Year() {
		return d.Format("Mon 2 Jan 2006")
	}
	return d.Format("Mon 2 Jan")
}

// Rule is an RRULE anchored at a DTSTART in a zone.
type Rule struct {
	Body    string // RRULE value without the "RRULE:" prefix, e.g. FREQ=DAILY
	DTStart time.Time
	rule    *rrule.RRule
}

// NewRule validates body (an RFC 5545 RRULE value, optionally prefixed with
// "RRULE:") and anchors it at dtstart, whose location is the rule's zone.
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

// Next returns the first occurrence after t (or at t when inclusive), or the
// zero time when the rule has ended.
func (r *Rule) Next(t time.Time, inclusive bool) time.Time {
	return r.rule.After(t, inclusive)
}

// Encode stores the rule as RFC 5545 text: DTSTART;TZID=<zone>:<local>\nRRULE:<body>.
func (r *Rule) Encode() string {
	return fmt.Sprintf("DTSTART;TZID=%s:%s\nRRULE:%s", r.DTStart.Location(), r.DTStart.Format("20060102T150405"), r.Body)
}

// Decode parses the output of Encode.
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

// First resolves a first time at (wall clock in loc) and an optional RRULE
// body into the first fire time and the stored rule text (nil for a one-off).
// A one-off must be in the future; a rule fires at its first occurrence that
// is not in the past.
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
