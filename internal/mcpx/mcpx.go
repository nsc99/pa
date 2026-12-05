package mcpx

import (
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Endpoint struct {
	Path   string
	Server *mcp.Server
}

func NewEndpoint(path, name, version, instructions string) *Endpoint {
	server := mcp.NewServer(&mcp.Implementation{Name: name, Version: version}, &mcp.ServerOptions{
		Instructions: instructions,
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
	})
	return &Endpoint{Path: path, Server: server}
}

func (e *Endpoint) Handler() http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return e.Server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
}

func Mount(mux *http.ServeMux, endpoints ...*Endpoint) {
	for _, e := range endpoints {
		mux.Handle(e.Path, e.Handler())
	}
}

func Text(text string, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
}

var ReadOnly = &mcp.ToolAnnotations{ReadOnlyHint: true}
