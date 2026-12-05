// Command assistant-tools serves the assistant's MCP tools and fires
// reminders without the model. Configuration: see internal/config.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nsc99/pa/internal/app"
	"github.com/nsc99/pa/internal/config"
	"github.com/nsc99/pa/internal/db"
	"github.com/nsc99/pa/internal/telegram"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("assistant-tools stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	startCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pool, err := db.Open(startCtx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Migrate(startCtx, pool); err != nil {
		return err
	}
	cancel()

	return app.New(cfg, pool, telegram.New(cfg.TelegramToken)).Run(ctx)
}
