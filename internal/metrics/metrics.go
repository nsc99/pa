// Package metrics defines the Prometheus metrics of the lab alert contract.
package metrics

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// OverdueAfter is how late an unfired schedule must be to count as overdue.
const OverdueAfter = 5 * time.Minute

// Metrics holds the instruments other packages update.
type Metrics struct {
	Registry            *prometheus.Registry
	TelegramLastSuccess prometheus.Gauge
	RoutineStepFailures prometheus.Counter // incremented by the routine runner
	RunsFailed          prometheus.Counter // incremented by the routine runner
	OutboxFailed        prometheus.Counter // incremented by the outbox sender
}

// New registers the contract metrics. assistant_schedules_overdue is computed
// from the database on every scrape, so a stuck scheduler still shows up.
func New(pool *pgxpool.Pool) *Metrics {
	m := &Metrics{
		Registry: prometheus.NewRegistry(),
		TelegramLastSuccess: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "assistant_telegram_last_success_timestamp_seconds",
			Help: "Unix time of the last successful Telegram Bot API call while no message was waiting.",
		}),
		RoutineStepFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "assistant_routine_step_failures_total",
			Help: "Routine steps that failed.",
		}),
		RunsFailed: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "assistant_runs_failed_total",
			Help: "Scheduled runs that failed or were skipped.",
		}),
		OutboxFailed: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "assistant_outbox_failed_total",
			Help: "Outbox messages Telegram rejected for good (400); they are not retried.",
		}),
	}
	m.Registry.MustRegister(
		m.TelegramLastSuccess, m.RoutineStepFailures, m.RunsFailed, m.OutboxFailed,
		&overdue{pool: pool},
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return m
}

// Handler serves /metrics. A failed overdue query fails only that metric.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{ErrorHandling: promhttp.ContinueOnError})
}

var overdueDesc = prometheus.NewDesc("assistant_schedules_overdue",
	"Active schedules due more than 5 minutes ago that have not fired.", nil, nil)

type overdue struct{ pool *pgxpool.Pool }

func (o *overdue) Describe(ch chan<- *prometheus.Desc) { ch <- overdueDesc }

func (o *overdue) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	count, err := CountOverdue(ctx, o.pool, time.Now())
	if err != nil {
		slog.Warn("overdue schedules query failed", "error", err)
		ch <- prometheus.NewInvalidMetric(overdueDesc, err)
		return
	}
	ch <- prometheus.MustNewConstMetric(overdueDesc, prometheus.GaugeValue, float64(count))
}

// CountOverdue counts active schedules whose next fire or nag is more than
// OverdueAfter in the past. Routines count only once approved.
func CountOverdue(ctx context.Context, pool *pgxpool.Pool, now time.Time) (int, error) {
	var n int
	err := pool.QueryRow(ctx, `
		select count(*) from schedules
		where active
		  and (kind <> 'routine' or approved_at is not null)
		  and least(next_at, nag_at) < $1`, now.Add(-OverdueAfter)).Scan(&n)
	return n, err
}
