// Package telegram is the minimal Bot API client assistant-tools needs.
// nanobot owns getUpdates; this client only sends.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
	"unicode/utf16"
)

// MaxTextLength is Telegram's limit for a message text, in UTF-16 code units.
const MaxTextLength = 4096

// Client calls the Bot API. Errors never contain the token.
type Client struct {
	BaseURL string // https://api.telegram.org; tests point it at httptest
	Token   string
	HTTP    *http.Client
}

// New returns a client for the public Bot API.
func New(token string) *Client {
	return &Client{BaseURL: "https://api.telegram.org", Token: token, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// APIError is a Bot API error reply.
type APIError struct {
	Method      string
	Code        int
	Description string
	RetryAfter  time.Duration // set for 429 Too Many Requests
}

func (e *APIError) Error() string {
	return fmt.Sprintf("telegram %s: %d %s", e.Method, e.Code, e.Description)
}

// SendMessage sends plain text (no parse mode) and returns the message ID.
func (c *Client) SendMessage(ctx context.Context, chatID int64, text string) (int64, error) {
	var msg struct {
		MessageID int64 `json:"message_id"`
	}
	err := c.call(ctx, "sendMessage", map[string]any{
		"chat_id":              chatID,
		"text":                 Truncate(text),
		"link_preview_options": map[string]bool{"is_disabled": true},
	}, &msg)
	return msg.MessageID, err
}

// GetMe checks that the token works and Telegram is reachable.
func (c *Client) GetMe(ctx context.Context) error {
	var me struct {
		ID int64 `json:"id"`
	}
	return c.call(ctx, "getMe", map[string]any{}, &me)
}

func (c *Client) call(ctx context.Context, method string, params any, result any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/bot"+c.Token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("telegram %s: invalid request", method)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		// *url.Error quotes the request URL, which contains the token.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("telegram %s: %w", method, err)
	}
	defer resp.Body.Close()
	var reply struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return fmt.Errorf("telegram %s: HTTP %d with unreadable body", method, resp.StatusCode)
	}
	if !reply.OK {
		code := reply.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		return &APIError{Method: method, Code: code, Description: reply.Description, RetryAfter: time.Duration(reply.Parameters.RetryAfter) * time.Second}
	}
	if err := json.Unmarshal(reply.Result, result); err != nil {
		return fmt.Errorf("telegram %s: unexpected result: %w", method, err)
	}
	return nil
}

// Truncate shortens text to fit one Telegram message. Telegram counts UTF-16
// code units, so a character outside the BMP (most emoji) counts twice.
func Truncate(text string) string {
	units, cut := 0, -1
	for i, r := range text {
		n := utf16.RuneLen(r)
		if n < 0 {
			n = 1 // invalid UTF-8 is sent as U+FFFD
		}
		if units+n > MaxTextLength-1 && cut < 0 {
			cut = i // room for "…" (one unit) is kept before this rune
		}
		units += n
		if units > MaxTextLength {
			return text[:cut] + "…"
		}
	}
	return text
}
