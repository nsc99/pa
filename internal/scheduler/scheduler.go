// Package scheduler runs due schedules without the model.
package scheduler

import (
	"context"
	"log/slog"
	"time"
)

// Interval is the tick period.
const Interval = 15 * time.Second

// Job fires everything of one kind that is due at now. A job commits each
// schedule's effect (outbox rows, run log) together with advancing next_at,
// so a crash between ticks neither loses nor repeats work.
type Job struct {
	Name string
	Fire func(ctx context.Context, now time.Time) error
}

// Scheduler ticks its jobs. The first tick runs at start, which catches up on
// everything missed while the service was down.
type Scheduler struct {
	Jobs     []Job
	Interval time.Duration
	Now      func() time.Time
}

// New returns a scheduler with the production interval and clock.
func New(jobs ...Job) *Scheduler {
	return &Scheduler{Jobs: jobs, Interval: Interval, Now: time.Now}
}

// Run ticks until ctx ends.
func (s *Scheduler) Run(ctx context.Context) {
	ticker := time.NewTicker(s.Interval)
	defer ticker.Stop()
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick runs every job once. One failing job does not stop the others.
func (s *Scheduler) Tick(ctx context.Context) {
	now := s.Now()
	for _, job := range s.Jobs {
		if ctx.Err() != nil {
			return
		}
		if err := job.Fire(ctx, now); err != nil && ctx.Err() == nil {
			slog.Error("scheduler job failed", "job", job.Name, "error", err)
		}
	}
}
