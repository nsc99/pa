package recur

import (
	"testing"
	"time"
)

func berlin(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func TestDailyRuleKeepsLocalTimeAcrossDST(t *testing.T) {
	loc := berlin(t)
	start, err := ParseLocal("2027-03-26T08:00", loc)
	if err != nil {
		t.Fatal(err)
	}
	rule, err := NewRule("FREQ=DAILY", start)
	if err != nil {
		t.Fatal(err)
	}
	// Berlin switches to summer time on Sun 28 Mar 2027.
	got := rule.Next(start, true)
	for i := 0; i < 5; i++ {
		if local := got.In(loc); local.Hour() != 8 || local.Minute() != 0 {
			t.Fatalf("occurrence %d at %s, want 08:00 local", i, local)
		}
		got = rule.Next(got, false)
	}
	before, _ := ParseLocal("2027-03-27T08:00", loc)
	after, _ := ParseLocal("2027-03-28T08:00", loc)
	if d := rule.Next(before, false).Sub(before); d != 23*time.Hour || !rule.Next(before, false).Equal(after) {
		t.Fatalf("DST day should be 23h long, got %s", d)
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	loc := berlin(t)
	start, _ := ParseLocal("2026-12-10T18:00", loc)
	rule, err := NewRule("RRULE:freq=weekly;byday=TH,MO", start)
	if err != nil {
		t.Fatal(err)
	}
	stored := rule.Encode()
	if stored != "DTSTART;TZID=Europe/Berlin:20261210T180000\nRRULE:FREQ=WEEKLY;BYDAY=TH,MO" {
		t.Fatalf("unexpected encoding %q", stored)
	}
	decoded, err := Decode(stored)
	if err != nil {
		t.Fatal(err)
	}
	if !decoded.DTStart.Equal(start) || decoded.DTStart.Location().String() != "Europe/Berlin" {
		t.Fatalf("dtstart %s", decoded.DTStart)
	}
	next := decoded.Next(start, false)
	if want, _ := ParseLocal("2026-12-14T18:00", loc); !next.Equal(want) {
		t.Fatalf("next %s, want %s", next, want)
	}
}

func TestRuleRejectsUnsafeInput(t *testing.T) {
	start := time.Date(2026, 12, 10, 18, 0, 0, 0, berlin(t))
	for _, body := range []string{"", "FREQ=MINUTELY", "FREQ=SECONDLY", "DTSTART:20260101T000000\nRRULE:FREQ=DAILY", "FREQ=SOMETIMES", "BYDAY=MO"} {
		if _, err := NewRule(body, start); err == nil {
			t.Errorf("rule %q accepted", body)
		}
	}
}

func TestUntilIsLocal(t *testing.T) {
	loc := berlin(t)
	start, _ := ParseLocal("2026-12-10T18:00", loc)
	rule, err := NewRule("FREQ=DAILY;UNTIL=20261212T180000", start)
	if err != nil {
		t.Fatal(err)
	}
	last, _ := ParseLocal("2026-12-12T18:00", loc)
	if got := rule.Next(last, true); !got.Equal(last) {
		t.Fatalf("UNTIL must include the local 18:00 occurrence, got %s", got)
	}
	if got := rule.Next(last, false); !got.IsZero() {
		t.Fatalf("rule should end, got %s", got)
	}
}

func TestParseLocalRejectsOffsets(t *testing.T) {
	loc := berlin(t)
	if _, err := ParseLocal("2026-12-10T18:00+01:00", loc); err == nil {
		t.Fatal("offset accepted")
	}
	got, err := ParseLocal(" 2026-12-10 18:00 ", loc)
	if err != nil || got.Hour() != 18 || got.Location() != loc {
		t.Fatalf("got %s, %v", got, err)
	}
}

func TestFormat(t *testing.T) {
	loc := berlin(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	at := time.Date(2026, 12, 10, 17, 0, 0, 0, time.UTC)
	if got := Format(at, loc, now); got != "Thu 10 Dec, 18:00" {
		t.Fatalf("got %q", got)
	}
	if got := Format(at.AddDate(1, 0, 0), loc, now); got != "Fri 10 Dec 2027, 18:00" {
		t.Fatalf("got %q", got)
	}
	if got := FormatDate(time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), now); got != "Thu 10 Dec" {
		t.Fatalf("got %q", got)
	}
}
