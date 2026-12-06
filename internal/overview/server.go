package overview

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

//go:embed templates/*.html
var templateFS embed.FS

const buildTimeout = 15 * time.Second

type Server struct {
	source   Source
	ancestor string
	pages    *template.Template
}

func NewServer(source Source, frameAncestor string) *Server {
	loc := source.Location
	funcs := template.FuncMap{
		"when":    func(t time.Time) string { return when(t.In(loc), source.Now().In(loc)) },
		"whenPtr": func(t *time.Time) string { return when(t.In(loc), source.Now().In(loc)) },
		"day":     func(t time.Time) string { return t.In(loc).Format("Mon 2 Jan") },
		"dayPtr":  func(t *time.Time) string { return t.In(loc).Format("Mon 2 Jan") },
		"clock":   func(t time.Time) string { return t.In(loc).Format("Mon 2 Jan 15:04") },
		"usd":     usd,
		"tokens":  tokens,
		"dur":     dur,
		"join":    strings.Join,
	}
	return &Server{
		source:   source,
		ancestor: frameAncestor,
		pages:    template.Must(template.New("").Funcs(funcs).ParseFS(templateFS, "templates/*.html")),
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		s.render(w, r, "overview.html", "'none'")
	})
	mux.HandleFunc("GET /embed", func(w http.ResponseWriter, r *http.Request) {
		s.render(w, r, "embed.html", s.ancestor)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "ok")
	})
	return mux
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name, ancestors string) {
	ctx, cancel := context.WithTimeout(r.Context(), buildTimeout)
	defer cancel()
	page := s.source.Build(ctx)
	var buf bytes.Buffer
	if err := s.pages.ExecuteTemplate(&buf, name, page); err != nil {
		slog.Error("render page", "page", name, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors "+ancestors)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	_, _ = w.Write(buf.Bytes())
}

func when(t, now time.Time) string {
	switch {
	case sameDay(t, now):
		return "today " + t.Format("15:04")
	case sameDay(t, now.AddDate(0, 0, 1)):
		return "tomorrow " + t.Format("15:04")
	case sameDay(t, now.AddDate(0, 0, -1)):
		return "yesterday " + t.Format("15:04")
	default:
		return t.Format("Mon 2 Jan 15:04")
	}
}

func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

func usd(v float64) string {
	switch {
	case v == 0:
		return "$0"
	case v < 0.01:
		return fmt.Sprintf("$%.4f", v)
	case v < 1:
		return fmt.Sprintf("$%.3f", v)
	default:
		return fmt.Sprintf("$%.2f", v)
	}
}

func tokens(v int64) string {
	switch {
	case v >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(v)/1e6)
	case v >= 10_000:
		return fmt.Sprintf("%dk", v/1000)
	case v >= 1000:
		return fmt.Sprintf("%.1fk", float64(v)/1e3)
	default:
		return fmt.Sprintf("%d", v)
	}
}

func dur(d time.Duration) string {
	if d < 10*time.Second {
		return fmt.Sprintf("%.1f s", d.Seconds())
	}
	return d.Round(time.Second).String()
}
