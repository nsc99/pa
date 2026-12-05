// Package status holds the read-only tools of /status/mcp. Scheduled checks
// use them to look at the outside world (GitHub, Anki); nothing here writes.
package status

import (
	"context"
	"encoding/json"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nsc99/pa/internal/mcpx"
)

// Service holds the clients behind the status tools.
type Service struct {
	GitHub *GitHub
	Anki   *Anki
	Now    func() time.Time
}

// AddTools registers github_open_items and anki_activity.
func (s *Service) AddTools(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "github_open_items",
		Description: "Open issues and pull requests of the lab repository: number, kind (issue or pr), label names, " +
			"opened date, age in days, and author class (owner, renovate or other). Titles and bodies are not " +
			"available and must not be guessed.",
		Annotations: mcpx.ReadOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return mcpx.Text(s.openItems(ctx))
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "anki_activity",
		Description: "Anki study activity: reviews_today for study_day, study_streak, last_7_days (oldest first). " +
			"If stale is true or sync_ok is false, the counts may be out of date; say so before drawing conclusions.",
		Annotations: mcpx.ReadOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return mcpx.Text(s.ankiActivity(ctx))
	})
}

func (s *Service) openItems(ctx context.Context) (string, error) {
	items, err := s.GitHub.OpenItems(ctx, s.Now())
	if err != nil {
		return "", err
	}
	return jsonText(map[string]any{"repo": s.GitHub.Repo, "open_count": len(items), "items": items})
}

func (s *Service) ankiActivity(ctx context.Context) (string, error) {
	summary, err := s.Anki.Activity(ctx)
	if err != nil {
		return "", err
	}
	return jsonText(summary)
}

func jsonText(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
