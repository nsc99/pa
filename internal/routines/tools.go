package routines

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nsc99/pa/internal/mcpx"
)

// IDInput identifies one routine.
type IDInput struct {
	ID int64 `json:"id" jsonschema:"routine number"`
}

// AddTools registers routine_draft, routine_approve, routine_list and routine_cancel.
func (s *Service) AddTools(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "routine_draft",
		Description: "Draft a routine: Home Assistant steps that run at a local time, once or repeating (RRULE), without you. " +
			"Steps: a Home Assistant tool call (tool + args, exactly as in Home Assistant's tool list and schema), " +
			"wait, only_if (continue only if an entity's state matches), or message (text to the user). No loops, no variables. " +
			"The draft is checked against Home Assistant now, then a preview with an approval code goes straight to the user " +
			"on Telegram; you only get the draft number. To change an approved routine, draft a new version with replaces. " +
			"Needs judgment (e.g. 'if rain is forecast') or a sensor trigger: not a routine.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in DraftInput) (*mcp.CallToolResult, any, error) {
		return mcpx.Text(s.Draft(ctx, in))
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "routine_approve",
		Description: "Approve a routine draft with the four-letter code the user received on Telegram and wrote to you " +
			"(e.g. 'approve 12 KXQZ'). Only use a code the user wrote; after 5 wrong codes the draft is discarded.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ApproveInput) (*mcp.CallToolResult, any, error) {
		return mcpx.Text(s.Approve(ctx, in))
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "routine_list",
		Description: "List active routines and drafts waiting for approval, with schedule, steps and last run.",
		Annotations: mcpx.ReadOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return mcpx.Text(s.List(ctx))
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "routine_cancel",
		Description: "Stop a routine for good, or discard a draft. A run in progress finishes.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in IDInput) (*mcp.CallToolResult, any, error) {
		return mcpx.Text(s.Cancel(ctx, in.ID))
	})
}
