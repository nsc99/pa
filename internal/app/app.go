// Package app wires assistant-tools together: MCP endpoints, scheduler,
// outbox sender, health and metrics.
package app

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nsc99/pa/internal/config"
	"github.com/nsc99/pa/internal/hass"
	"github.com/nsc99/pa/internal/mcpx"
	"github.com/nsc99/pa/internal/metrics"
	"github.com/nsc99/pa/internal/outbox"
	"github.com/nsc99/pa/internal/reminders"
	"github.com/nsc99/pa/internal/routines"
	"github.com/nsc99/pa/internal/scheduler"
	"github.com/nsc99/pa/internal/telegram"
	"github.com/nsc99/pa/internal/todos"
)

// Version is reported to MCP clients.
const Version = "0.1.0"

const routinesInstructions = "Reminders, todos and Home Assistant routines of the user. Times are local wall-clock times YYYY-MM-DDTHH:MM in the " +
	"user's home time zone unless tz is given. Reminder messages on Telegram end with (#id); when the user replies " +
	"to one, use that id. Repeat the resolved dates from tool results to the user."

const statusInstructions = "Read-only status tools for scheduled checks."

// App is one assistant-tools process. Packages for routines and status
// checks add their tools to Routines / Status and their scheduler jobs to
// Scheduler before Run.
type App struct {
	Config    config.Config
	Pool      *pgxpool.Pool
	Metrics   *metrics.Metrics
	Telegram  *telegram.Client
	Sender    *outbox.Sender
	Scheduler *scheduler.Scheduler
	Runner    *routines.Service // executes routine runs in the background
	Routines  *mcpx.Endpoint    // /routines/mcp
	Status    *mcpx.Endpoint    // /status/mcp
}

// New builds the app on a migrated database.
func New(cfg config.Config, pool *pgxpool.Pool, tg *telegram.Client) *App {
	m := metrics.New(pool)
	sender := outbox.NewSender(pool, tg, cfg.TelegramUserID, func(t time.Time) {
		m.TelegramLastSuccess.Set(float64(t.Unix()))
	})
	rem := &reminders.Service{Pool: pool, DefaultLoc: cfg.DefaultLocation, Now: time.Now, Notify: sender.Notify}
	todo := &todos.Service{Pool: pool, DefaultLoc: cfg.DefaultLocation, Now: time.Now}
	runner := &routines.Service{
		Pool: pool, HA: hass.New(cfg.HAMCPURL, cfg.HAToken), DefaultLoc: cfg.DefaultLocation, Now: time.Now,
		Notify: sender.Notify, StepFailures: m.RoutineStepFailures, RunsFailed: m.RunsFailed,
	}

	routinesEP := mcpx.NewEndpoint("/routines/mcp", "assistant-routines", Version, routinesInstructions)
	rem.AddTools(routinesEP.Server)
	todo.AddTools(routinesEP.Server)
	runner.AddTools(routinesEP.Server)
	status := mcpx.NewEndpoint("/status/mcp", "assistant-status", Version, statusInstructions)

	return &App{
		Config:   cfg,
		Pool:     pool,
		Metrics:  m,
		Telegram: tg,
		Sender:   sender,
		Scheduler: scheduler.New(
			scheduler.Job{Name: "reminders", Fire: rem.FireDue},
			scheduler.Job{Name: "routines", Fire: runner.FireDue},
		),
		Runner:   runner,
		Routines: routinesEP,
		Status:   status,
	}
}

// Handler serves the MCP endpoints and /healthz (MCP_LISTEN).
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mcpx.Mount(mux, a.Routines, a.Status)
	mux.HandleFunc("GET /healthz", a.healthz)
	return mux
}

// MetricsHandler serves /metrics and /healthz (METRICS_LISTEN). kubelet
// probes this listener: MCP_LISTEN is loopback-only.
func (a *App) MetricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", a.Metrics.Handler())
	mux.HandleFunc("GET /healthz", a.healthz)
	return mux
}

// healthz reports whether Postgres answers; everything else recovers on its own.
func (a *App) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := a.Pool.Ping(ctx); err != nil {
		http.Error(w, "database unreachable", http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte("ok\n"))
}

// Run serves HTTP and runs the scheduler and sender until ctx ends, then
// stops accepting requests, lets in-flight ones finish and stops the loops.
func (a *App) Run(ctx context.Context) error {
	mcpListener, err := net.Listen("tcp", a.Config.MCPListen)
	if err != nil {
		return err
	}
	metricsListener, err := net.Listen("tcp", a.Config.MetricsListen)
	if err != nil {
		mcpListener.Close()
		return err
	}
	servers := []*http.Server{newServer(a.Handler()), newServer(a.MetricsHandler())}
	failed := make(chan error, len(servers))
	for i, l := range []net.Listener{mcpListener, metricsListener} {
		go func() {
			if err := servers[i].Serve(l); !errors.Is(err, http.ErrServerClosed) {
				failed <- err
			}
		}()
	}
	slog.Info("assistant-tools listening", "mcp", mcpListener.Addr().String(), "metrics", metricsListener.Addr().String())

	loopCtx, stopLoops := context.WithCancel(context.WithoutCancel(ctx))
	var loops sync.WaitGroup
	loops.Go(func() { a.Scheduler.Run(loopCtx) })
	loops.Go(func() { a.Sender.Run(loopCtx) })

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-failed:
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, s := range servers {
		if err := s.Shutdown(shutdownCtx); err != nil && runErr == nil {
			runErr = err
		}
	}
	stopLoops()
	loops.Wait()
	a.Runner.Wait() // runs stop at their next wait or step and resume after a restart
	return runErr
}

func newServer(h http.Handler) *http.Server {
	return &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 120 * time.Second}
}
