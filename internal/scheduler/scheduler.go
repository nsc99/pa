package scheduler

import (
	"context"
	"log/slog"
	"time"
)

const Interval = 15 * time.Second

type Job struct {
	Name string
	Fire func(ctx context.Context, now time.Time) error
}

type Scheduler struct {
	Jobs     []Job
	Interval time.Duration
	Now      func() time.Time
}

func New(jobs ...Job) *Scheduler {
	return &Scheduler{Jobs: jobs, Interval: Interval, Now: time.Now}
}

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
