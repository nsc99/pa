package outbox

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nsc99/pa/internal/telegram"
)

type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func Enqueue(ctx context.Context, q Querier, text, ref string) (int64, error) {
	if strings.TrimSpace(text) == "" {
		return 0, errors.New("outbox: empty message")
	}
	var id int64
	err := q.QueryRow(ctx, `insert into outbox (text, ref) values ($1, nullif($2, '')) returning id`, text, ref).Scan(&id)
	return id, err
}

type Sender struct {
	Pool        *pgxpool.Pool
	Telegram    *telegram.Client
	ChatID      int64
	Interval    time.Duration
	HealthEvery time.Duration
	OnHealthy   func(time.Time)
	OnFailed    func()

	wake        chan struct{}
	lastHealthy time.Time
}

func NewSender(pool *pgxpool.Pool, tg *telegram.Client, chatID int64, onHealthy func(time.Time)) *Sender {
	return &Sender{Pool: pool, Telegram: tg, ChatID: chatID, Interval: 5 * time.Second, HealthEvery: time.Minute, OnHealthy: onHealthy}
}

func (s *Sender) wakeChan() chan struct{} {
	if s.wake == nil {
		s.wake = make(chan struct{}, 1)
	}
	return s.wake
}

func (s *Sender) Notify() {
	select {
	case s.wakeChan() <- struct{}{}:
	default:
	}
}

func (s *Sender) Run(ctx context.Context) {
	wake := s.wakeChan()
	timer := time.NewTimer(0)
	defer timer.Stop()
	var backoff time.Duration
	var notBefore time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			if time.Now().Before(notBefore) {
				continue
			}
		case <-timer.C:
		}
		wait := s.Interval
		pending, err := s.Deliver(ctx)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			var apiErr *telegram.APIError
			if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
				wait = apiErr.RetryAfter
			} else {
				backoff = min(max(2*backoff, s.Interval), 5*time.Minute)
				wait = backoff
			}
			slog.Error("outbox delivery failed", "error", err, "retry_in", wait)
			notBefore = time.Now().Add(wait)
		default:
			backoff = 0
			notBefore = time.Time{}
			if !pending && time.Since(s.lastHealthy) >= s.HealthEvery {
				if err := s.Telegram.GetMe(ctx); err != nil {
					slog.Warn("telegram health check failed", "error", err)
				} else {
					s.healthy()
				}
			}
		}
		timer.Reset(wait)
	}
}

func (s *Sender) Deliver(ctx context.Context) (pending bool, err error) {
	for {
		var id int64
		var text string
		err := s.Pool.QueryRow(ctx, `select id, text from outbox where sent_at is null and failed_at is null order by id limit 1`).Scan(&id, &text)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return true, err
		}
		messageID, err := s.Telegram.SendMessage(ctx, s.ChatID, text)
		if apiErr := (*telegram.APIError)(nil); errors.As(err, &apiErr) && apiErr.Code == http.StatusBadRequest {
			if err := s.record(ctx, `update outbox set failed_at = now(), error = $2 where id = $1`, id, apiErr.Error()); err != nil {
				return true, err
			}
			slog.Error("outbox message rejected by Telegram; skipped", "outbox_id", id, "error", apiErr)
			if s.OnFailed != nil {
				s.OnFailed()
			}
			continue
		}
		if err != nil {
			return true, err
		}
		err = s.record(ctx, `update outbox set sent_at = now(), telegram_message_id = $2 where id = $1`, id, messageID)
		if err != nil {
			return true, err
		}
		slog.Info("outbox message delivered", "outbox_id", id)
		s.healthy()
	}
}

func (s *Sender) record(ctx context.Context, sql string, args ...any) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, err := s.Pool.Exec(ctx, sql, args...)
	return err
}

func (s *Sender) healthy() {
	s.lastHealthy = time.Now()
	if s.OnHealthy != nil {
		s.OnHealthy(s.lastHealthy)
	}
}
