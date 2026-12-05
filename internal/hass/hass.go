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

const LiveContextTool = "homeassistant__GetLiveContext"

type Client struct {
	URL   string
	Token string
	HTTP  *http.Client
}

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
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("home assistant: %w", unwrap(err))
	}
	return session, nil
}

func unwrap(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

type Tool struct {
	Name        string
	Description string
	schema      *jsonschema.Resolved
	schemaErr   error
}

func (t *Tool) Validate(args map[string]any) error {
	if t.schemaErr != nil {
		return fmt.Errorf("Home Assistant tool %s cannot be used in a routine: %w", t.Name, t.schemaErr)
	}
	if args == nil {
		args = map[string]any{}
	}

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
		tool := &Tool{Name: t.Name, Description: t.Description}
		tool.schema, tool.schemaErr = resolve(t.InputSchema)
		tools[t.Name] = tool
	}
	return tools, nil
}

func resolve(input any) (*jsonschema.Resolved, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("unreadable input schema: %w", err)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, fmt.Errorf("unreadable input schema: %w", err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("unusable input schema: %w", err)
	}
	return resolved, nil
}

type Result struct {
	Text   string
	Failed bool
}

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

func ErrorText(text string) string {
	var reply struct {
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(text), &reply) == nil && reply.Error != "" {
		return reply.Error
	}
	return text
}
