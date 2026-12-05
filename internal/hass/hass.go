// Package hass is the client for Home Assistant's MCP server
// (/api/mcp/assist). Routines call its tools without the model.
//
// The entities exposed to voice assistants in Home Assistant are the
// permission list: this client can call only the tools that server offers.
package hass

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.yaml.in/yaml/v3"
)

// LiveContextTool is the read-only tool that reports entity states.
const LiveContextTool = "homeassistant__GetLiveContext"

// Client opens one short MCP session per operation. Home Assistant's MCP
// server keeps no state between requests, so nothing is lost by that.
type Client struct {
	URL   string
	Token string
	HTTP  *http.Client
}

// New returns a client with a request timeout.
func New(url, token string) *Client {
	return &Client{URL: url, Token: token, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

type bearer struct {
	token string
	next  http.RoundTripper
}

func (b *bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

func (c *Client) connect(ctx context.Context) (*mcp.ClientSession, error) {
	base := c.HTTP
	if base == nil {
		base = http.DefaultClient
	}
	next := base.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	httpClient := *base
	httpClient.Transport = &bearer{token: c.Token, next: next}
	client := mcp.NewClient(&mcp.Implementation{Name: "assistant-tools", Version: "0.1.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             c.URL,
		HTTPClient:           &httpClient,
		MaxRetries:           -1, // a retried POST could switch a light twice
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("home assistant: %w", unwrap(err))
	}
	return session, nil
}

// unwrap drops *url.Error's request URL from messages; the URL holds no
// secret today, but errors end up in Telegram messages and logs.
func unwrap(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// Tool is one Home Assistant tool with its compiled argument schema.
type Tool struct {
	Name        string
	Description string
	schema      *jsonschema.Resolved
}

// Validate checks args against the tool's input schema.
func (t *Tool) Validate(args map[string]any) error {
	if args == nil {
		args = map[string]any{}
	}
	// Round-trip through JSON so numbers and nested values have JSON types.
	raw, err := json.Marshal(args)
	if err != nil {
		return err
	}
	var instance any
	if err := json.Unmarshal(raw, &instance); err != nil {
		return err
	}
	if err := t.schema.Validate(instance); err != nil {
		return fmt.Errorf("arguments for %s do not match its schema: %v", t.Name, err)
	}
	return nil
}

// Tools lists the tools Home Assistant currently offers, by name.
func (c *Client) Tools(ctx context.Context) (map[string]*Tool, error) {
	session, err := c.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer session.Close()
	tools := map[string]*Tool{}
	for t, err := range session.Tools(ctx, nil) {
		if err != nil {
			return nil, fmt.Errorf("home assistant tools/list: %w", unwrap(err))
		}
		raw, err := json.Marshal(t.InputSchema)
		if err != nil {
			return nil, err
		}
		var schema jsonschema.Schema
		if err := json.Unmarshal(raw, &schema); err != nil {
			return nil, fmt.Errorf("home assistant tool %s: unreadable input schema: %w", t.Name, err)
		}
		resolved, err := schema.Resolve(nil)
		if err != nil {
			return nil, fmt.Errorf("home assistant tool %s: unusable input schema: %w", t.Name, err)
		}
		tools[t.Name] = &Tool{Name: t.Name, Description: t.Description, schema: resolved}
	}
	return tools, nil
}

// Result is a tool's answer. Failed is set when Home Assistant reports an
// error, either as an MCP tool error or inside an intent response.
type Result struct {
	Text   string
	Failed bool
}

// Call runs one tool.
func (c *Client) Call(ctx context.Context, name string, args map[string]any) (Result, error) {
	session, err := c.connect(ctx)
	if err != nil {
		return Result{}, err
	}
	defer session.Close()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return Result{}, fmt.Errorf("home assistant %s: %w", name, unwrap(err))
	}
	var parts []string
	for _, content := range res.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			parts = append(parts, text.Text)
		}
	}
	text := strings.Join(parts, "\n")
	return Result{Text: text, Failed: res.IsError || intentFailed(text)}, nil
}

// intentFailed reads an intent response ({"response_type": ..., "data":
// {"failed": [...]}}): HA answers some failures without an MCP error.
func intentFailed(text string) bool {
	var reply struct {
		ResponseType string `json:"response_type"`
		Data         struct {
			Failed []json.RawMessage `json:"failed"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(text), &reply) != nil {
		return false
	}
	return reply.ResponseType == "error" || len(reply.Data.Failed) > 0
}

// Entity is one entry of GetLiveContext's overview.
type Entity struct {
	Names  string `yaml:"names"`
	Domain string `yaml:"domain"`
	State  string `yaml:"state"`
	Areas  string `yaml:"areas"`
}

func (e Entity) String() string {
	if e.Areas == "" {
		return fmt.Sprintf("%s (%s)", e.Names, e.Domain)
	}
	return fmt.Sprintf("%s (%s in %s)", e.Names, e.Domain, e.Areas)
}

// Lookup returns the one exposed entity that matches name (and area, if
// given). Zero or several matches are an error that names the candidates.
func (c *Client) Lookup(ctx context.Context, name, area string) (Entity, error) {
	args := map[string]any{"name": name}
	if area != "" {
		args["area"] = area
	}
	res, err := c.Call(ctx, LiveContextTool, args)
	if err != nil {
		return Entity{}, err
	}
	if res.Failed {
		return Entity{}, fmt.Errorf("home assistant found no entity %q: %s", name, ErrorText(res.Text))
	}
	entities, err := ParseLiveContext(res.Text)
	if err != nil {
		return Entity{}, err
	}
	switch len(entities) {
	case 1:
		return entities[0], nil
	case 0:
		return Entity{}, fmt.Errorf("home assistant found no entity %q", name)
	default:
		names := make([]string, len(entities))
		for i, e := range entities {
			names[i] = e.String()
		}
		return Entity{}, fmt.Errorf("%q matches several entities, give an area: %s", name, strings.Join(names, "; "))
	}
}

// ParseLiveContext reads GetLiveContext's result: JSON {"result": "<header
// line>\n<YAML list of entities>"}.
func ParseLiveContext(text string) ([]Entity, error) {
	var reply struct {
		Result string `json:"result"`
	}
	if err := json.Unmarshal([]byte(text), &reply); err != nil || reply.Result == "" {
		return nil, errors.New("home assistant live context: unexpected reply")
	}
	_, list, _ := strings.Cut(reply.Result, "\n")
	var entities []Entity
	if err := yaml.Unmarshal([]byte(list), &entities); err != nil {
		return nil, fmt.Errorf("home assistant live context: %v", err)
	}
	return entities, nil
}

// ErrorText extracts {"error": "..."} or returns the text as is.
func ErrorText(text string) string {
	var reply struct {
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(text), &reply) == nil && reply.Error != "" {
		return reply.Error
	}
	return text
}
