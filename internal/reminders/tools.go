package reminders

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nsc99/pa/internal/mcpx"
)

// IDInput identifies one reminder.
type IDInput struct {
	ID int64 `json:"id" jsonschema:"reminder number, shown as (#id) in messages"`
}

// AddTools registers reminder_create, reminder_list, reminder_update and reminder_done.
func (s *Service) AddTools(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "reminder_create",
		Description: "Create a reminder that is sent to the user on Telegram at a local time, once or repeating (RRULE). " +
			"The result echoes the resolved date, e.g. 'Thu 10 Dec, 18:00'; repeat it to the user so a misread date is visible.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in CreateInput) (*mcp.CallToolResult, any, error) {
		return mcpx.Text(s.Create(ctx, in))
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "reminder_list",
		Description: "List active reminders with their next local time, repeat rule and nag state, plus the current local time.",
		Annotations: mcpx.ReadOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return mcpx.Text(s.List(ctx))
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "reminder_update",
		Description: "Change a reminder by number: text, time (at), repeat rule, nag interval; snooze it ('in an hour') " +
			"with snooze_until; skip only its next occurrence with skip_next; or cancel it for good. Omitted fields stay unchanged.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in UpdateInput) (*mcp.CallToolResult, any, error) {
		return mcpx.Text(s.Update(ctx, in))
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "reminder_done",
		Description: "Mark a reminder as done when the user says so (e.g. replies 'done' to '⏰ ... (#12)'). " +
			"Only acknowledges: stops nagging; a one-off is finished; a repeating reminder keeps its schedule unchanged " +
			"(its next occurrence still fires). To skip the next occurrence use reminder_update with skip_next; " +
			"to stop it for good use reminder_update with cancel.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in IDInput) (*mcp.CallToolResult, any, error) {
		return mcpx.Text(s.Done(ctx, in.ID))
	})
}
