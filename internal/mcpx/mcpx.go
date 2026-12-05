// Package mcpx mounts MCP servers (one per endpoint) on HTTP.
//
// Each Endpoint is the tool registry of one URL: feature packages add their
// tools to Endpoint.Server with mcp.AddTool. assistant-tools serves
// /routines/mcp (reminders, todos, routines) and /status/mcp (read-only status
// tools for checks).
package mcpx

import (
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Endpoint is an MCP server at a path.
type Endpoint struct {
	Path   string
	Server *mcp.Server
}

// NewEndpoint creates an empty MCP server. It always advertises the tools
// capability, so tools/list works even before any tool is added.
func NewEndpoint(path, name, version, instructions string) *Endpoint {
	server := mcp.NewServer(&mcp.Implementation{Name: name, Version: version}, &mcp.ServerOptions{
		Instructions: instructions,
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
	})
	return &Endpoint{Path: path, Server: server}
}

// Handler serves the endpoint over streamable HTTP. Stateless: a restart of
// assistant-tools does not invalidate nanobot's connection, and the tools
// never call back into the client.
func (e *Endpoint) Handler() http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return e.Server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
}

// Mount registers every endpoint on mux.
func Mount(mux *http.ServeMux, endpoints ...*Endpoint) {
	for _, e := range endpoints {
		mux.Handle(e.Path, e.Handler())
	}
}

// Text turns a tool's text answer or error into a typed-handler result. An
// error becomes a tool error the model can read and correct.
func Text(text string, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
}

// ReadOnly marks a tool that changes nothing.
var ReadOnly = &mcp.ToolAnnotations{ReadOnlyHint: true}
