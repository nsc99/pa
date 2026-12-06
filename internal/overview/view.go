package overview

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	costDays      = 14
	activityTurns = 40
	embedItems    = 5
)

type Day struct {
	Date        time.Time
	Calls       int
	FailedCalls int
	Turns       int
	TurnCost    float64
	ChatCost    float64
	OtherCost   float64
	Unpriced    int
}

func (d Day) Total() float64 { return d.ChatCost + d.OtherCost }

func (d Day) PerTurn() float64 {
	if d.Turns == 0 {
		return 0
	}
	return d.TurnCost / float64(d.Turns)
}

type Item struct {
	When  *time.Time
	Date  bool
	Kind  string
	Title string
}

type Page struct {
	Now         time.Time
	Upcoming    Upcoming
	UpcomingErr string
	Turns       []Turn
	ActivityErr string
	Days        []Day
	CostErr     string
	Today       Day
	TodayFailed int
	Items       []Item
	Home        string
}

type Source struct {
	Pool     *pgxpool.Pool
	Nanobot  Nanobot
	Prices   Prices
	Location *time.Location
	Now      func() time.Time
}

func (s Source) Build(ctx context.Context) Page {
	now := s.Now().In(s.Location)
	today := midnight(now)
	since := today.AddDate(0, 0, -(costDays - 1))
	p := Page{Now: now}

	up, err := LoadUpcoming(ctx, s.Pool, today)
	if err != nil {
		slog.Error("load upcoming", "error", err)
		p.UpcomingErr = "Postgres is not reachable or refused the query; see the pod log."
	}
	p.Upcoming = up

	calls, err := s.Nanobot.LoadCalls(ctx, since)
	if err != nil {
		p.CostErr = sqliteMessage("llm_usage.sqlite3", err)
	}
	turns, err := s.Nanobot.LoadTurns(ctx)
	if err != nil {
		p.ActivityErr = sqliteMessage("sessions.sqlite3", err)
	}
	turns = Attribute(turns, calls, s.Prices, now)

	days := make([]Day, costDays)
	for i := range days {
		days[i].Date = since.AddDate(0, 0, i)
	}
	dayIndex := func(t time.Time) int {
		d := midnight(t.In(s.Location))
		for i := range days {
			if days[i].Date.Equal(d) {
				return i
			}
		}
		return -1
	}
	for _, c := range calls {
		i := dayIndex(c.StartedAt)
		if i < 0 {
			continue
		}
		days[i].Calls++
		if c.Failed() {
			days[i].FailedCalls++
		}
		cost, ok := s.Prices.Cost(c.Model, c.Usage)
		switch {
		case !ok && c.Usage != (Usage{}):
			days[i].Unpriced++
		case c.Source == "user":
			days[i].ChatCost += cost
		default:
			days[i].OtherCost += cost
		}
	}
	var recent []Turn
	for _, t := range turns {
		if t.Start.Before(since) {
			continue
		}
		if i := dayIndex(t.Start); i >= 0 && t.Channel != "automation" {
			days[i].Turns++
			days[i].TurnCost += t.Cost
		}
		if t.Failed && !t.Start.Before(today) {
			p.TodayFailed++
		}
		recent = append(recent, t)
	}
	sort.SliceStable(recent, func(i, j int) bool { return recent[i].Start.After(recent[j].Start) })
	if len(recent) > activityTurns {
		recent = recent[:activityTurns]
	}
	p.Turns = recent
	for i := len(days) - 1; i >= 0; i-- {
		p.Days = append(p.Days, days[i])
	}
	p.Today = days[len(days)-1]
	p.TodayFailed += up.RoutineFailToday
	p.Items = items(up, embedItems)
	return p
}

func items(up Upcoming, n int) []Item {
	var dated, undated []Item
	for _, r := range up.Reminders {
		due := r.Due
		dated = append(dated, Item{When: &due, Kind: "reminder", Title: r.Title})
	}
	for _, r := range up.Routines {
		if r.NextAt != nil {
			dated = append(dated, Item{When: r.NextAt, Kind: "routine", Title: r.Title})
		}
	}
	for _, t := range up.Todos {
		if t.DueOn != nil {
			dated = append(dated, Item{When: t.DueOn, Date: true, Kind: "todo", Title: t.Title})
		} else {
			undated = append(undated, Item{Kind: "todo", Title: t.Title})
		}
	}
	sort.SliceStable(dated, func(i, j int) bool { return dated[i].When.Before(*dated[j].When) })
	all := append(dated, undated...)
	if len(all) > n {
		all = all[:n]
	}
	return all
}

func midnight(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

func sqliteMessage(file string, err error) string {
	if errors.Is(err, ErrNoData) {
		return "No data yet: nanobot has not written " + file + "."
	}
	if errors.Is(err, ErrNoWAL) {
		return "nanobot is not running: " + file + " has no -wal/-shm files, which the read-only mount cannot create. It is readable again once nanobot runs."
	}
	slog.Error("read nanobot database", "file", file, "error", err)
	return "Could not read nanobot's " + file + "; see the pod log."
}
