// Package todos stores the user's todo list and exposes it as MCP tools.
package todos

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nsc99/pa/internal/mcpx"
	"github.com/nsc99/pa/internal/recur"
)

const maxTitle = 500

// Service implements todos on Postgres.
type Service struct {
	Pool       *pgxpool.Pool
	DefaultLoc *time.Location
	Now        func() time.Time
}

type todo struct {
	ID     int64
	Title  string
	DueOn  *time.Time
	DoneAt *time.Time
}

const columns = `id, title, due_on, done_at`

func scan(row pgx.Row) (todo, error) {
	var t todo
	err := row.Scan(&t.ID, &t.Title, &t.DueOn, &t.DoneAt)
	return t, err
}

// AddInput are todo_add's arguments.
type AddInput struct {
	Title string `json:"title" jsonschema:"what to do"`
	DueOn string `json:"due_on,omitempty" jsonschema:"optional due date YYYY-MM-DD"`
}

// ListInput are todo_list's arguments.
type ListInput struct {
	IncludeDone bool `json:"include_done,omitempty" jsonschema:"also list todos completed in the last 30 days"`
}

// UpdateInput are todo_update's arguments. Omitted fields stay unchanged.
type UpdateInput struct {
	ID    int64   `json:"id" jsonschema:"todo number"`
	Title *string `json:"title,omitempty" jsonschema:"new text"`
	DueOn *string `json:"due_on,omitempty" jsonschema:"new due date YYYY-MM-DD; empty string removes it"`
	Done  *bool   `json:"done,omitempty" jsonschema:"true marks it done, false reopens it"`
}

// AddTools registers todo_add, todo_list and todo_update.
func (s *Service) AddTools(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "todo_add",
		Description: "Add a todo, optionally with a due date. The result echoes the resolved date, e.g. 'Thu 10 Dec'.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in AddInput) (*mcp.CallToolResult, any, error) {
		return mcpx.Text(s.Add(ctx, in))
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "todo_list",
		Description: "List open todos (overdue and dated ones first) with today's date; optionally recently completed ones.",
		Annotations: mcpx.ReadOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ListInput) (*mcp.CallToolResult, any, error) {
		return mcpx.Text(s.List(ctx, in))
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "todo_update",
		Description: "Change a todo by number: text, due date, or mark it done / reopen it.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in UpdateInput) (*mcp.CallToolResult, any, error) {
		return mcpx.Text(s.Update(ctx, in))
	})
}

// Add stores a todo.
func (s *Service) Add(ctx context.Context, in AddInput) (string, error) {
	title, err := cleanTitle(in.Title)
	if err != nil {
		return "", err
	}
	due, err := parseDue(in.DueOn)
	if err != nil {
		return "", err
	}
	t, err := scan(s.Pool.QueryRow(ctx, `insert into todos (title, due_on) values ($1, $2) returning `+columns, title, due))
	if err != nil {
		return "", err
	}
	return "Added " + s.describe(t, s.today()), nil
}

// List describes open todos, and recently done ones when asked.
func (s *Service) List(ctx context.Context, in ListInput) (string, error) {
	today := s.today()
	rows, err := s.Pool.Query(ctx, `select `+columns+` from todos
		where done_at is null or ($1 and done_at > now() - interval '30 days')
		order by done_at is not null, due_on nulls last, id`, in.IncludeDone)
	if err != nil {
		return "", err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (todo, error) { return scan(row) })
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Today: %s.\n", recur.FormatDate(today, today))
	if len(list) == 0 {
		b.WriteString("No todos.")
	}
	for _, t := range list {
		b.WriteString(s.describe(t, today))
		b.WriteString("\n")
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

// Update changes one todo.
func (s *Service) Update(ctx context.Context, in UpdateInput) (string, error) {
	var result string
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		t, err := scan(tx.QueryRow(ctx, `select `+columns+` from todos where id = $1 for update`, in.ID))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("there is no todo #%d", in.ID)
		}
		if err != nil {
			return err
		}
		if in.Title != nil {
			if t.Title, err = cleanTitle(*in.Title); err != nil {
				return err
			}
		}
		if in.DueOn != nil {
			if t.DueOn, err = parseDue(*in.DueOn); err != nil {
				return err
			}
		}
		if in.Done != nil {
			switch {
			case *in.Done && t.DoneAt == nil:
				now := s.Now()
				t.DoneAt = &now
			case !*in.Done:
				t.DoneAt = nil
			}
		}
		_, err = tx.Exec(ctx, `update todos set title = $2, due_on = $3, done_at = $4 where id = $1`, t.ID, t.Title, t.DueOn, t.DoneAt)
		result = "Updated " + s.describe(t, s.today())
		return err
	})
	return result, err
}

func (s *Service) today() time.Time {
	y, m, d := s.Now().In(s.DefaultLoc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func (s *Service) describe(t todo, today time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#%d %q", t.ID, t.Title)
	if t.DueOn != nil {
		due := time.Date(t.DueOn.Year(), t.DueOn.Month(), t.DueOn.Day(), 0, 0, 0, 0, time.UTC)
		fmt.Fprintf(&b, ", due %s", recur.FormatDate(due, today))
		if t.DoneAt == nil && due.Before(today) {
			b.WriteString(" (overdue)")
		}
	}
	if t.DoneAt != nil {
		fmt.Fprintf(&b, ", done %s", recur.Format(*t.DoneAt, s.DefaultLoc, s.Now()))
	}
	return b.String()
}

func parseDue(s string) (*time.Time, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	d, err := recur.ParseDate(s)
	if err != nil {
		return nil, err
	}
	return &d, nil
}

func cleanTitle(title string) (string, error) {
	title = strings.Join(strings.Fields(title), " ")
	if title == "" {
		return "", errors.New("title is empty")
	}
	if len([]rune(title)) > maxTitle {
		return "", fmt.Errorf("title is longer than %d characters", maxTitle)
	}
	return title, nil
}
