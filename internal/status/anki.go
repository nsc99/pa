package status

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Anki reads the study activity that the anker exporter publishes at
// /activity. The URL is the lab ingress path in front of it.
type Anki struct {
	URL  string // ANKI_ACTIVITY_URL
	HTTP *http.Client
}

// NewAnki returns a client for ANKI_ACTIVITY_URL.
func NewAnki(url string) *Anki {
	return &Anki{URL: url, HTTP: &http.Client{Timeout: 15 * time.Second}}
}

// AnkiDay is one study day.
type AnkiDay struct {
	Date    string `json:"date"` // study-day label, YYYY-MM-DD
	Reviews int    `json:"reviews"`
}

// AnkiSummary is what a check needs from the activity: today, the streak and
// the last week. Stale or !SyncOK means the counts may be out of date.
type AnkiSummary struct {
	StudyDay           string    `json:"study_day"`
	ReviewsToday       int       `json:"reviews_today"`
	StudyStreak        int       `json:"study_streak"`
	LastSevenDays      []AnkiDay `json:"last_7_days"` // oldest first, today last
	LastSuccessfulSync time.Time `json:"last_successful_sync"`
	Stale              bool      `json:"stale"`
	SyncOK             bool      `json:"sync_ok"`
}

// activityResponse mirrors the fields of anker's /activity that are used. The
// endpoint also returns the timezone and rollover hour, which the check does
// not need.
type activityResponse struct {
	Days               []AnkiDay `json:"days"`
	StudyDay           string    `json:"study_day"`
	StudyStreak        int       `json:"study_streak"`
	LastSuccessfulSync time.Time `json:"last_successful_sync"`
	Stale              bool      `json:"stale"`
	SyncOK             bool      `json:"sync_ok"`
}

// Activity fetches the activity and reduces it to a summary.
func (a *Anki) Activity(ctx context.Context) (AnkiSummary, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return AnkiSummary{}, fmt.Errorf("anki activity: invalid request")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return AnkiSummary{}, fmt.Errorf("anki activity: request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		// 503 means the exporter has no snapshot yet.
		return AnkiSummary{}, fmt.Errorf("anki activity: HTTP %d", resp.StatusCode)
	}
	var raw activityResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&raw); err != nil {
		return AnkiSummary{}, fmt.Errorf("anki activity: unreadable response: %w", err)
	}
	today := -1
	for i, d := range raw.Days {
		if d.Date == raw.StudyDay {
			today = i
		}
	}
	if today < 0 {
		return AnkiSummary{}, fmt.Errorf("anki activity: no cell for study day %s", raw.StudyDay)
	}
	first := max(today-6, 0)
	return AnkiSummary{
		StudyDay:           raw.StudyDay,
		ReviewsToday:       raw.Days[today].Reviews,
		StudyStreak:        raw.StudyStreak,
		LastSevenDays:      raw.Days[first : today+1],
		LastSuccessfulSync: raw.LastSuccessfulSync,
		Stale:              raw.Stale,
		SyncOK:             raw.SyncOK,
	}, nil
}
