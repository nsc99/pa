package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

const token = "123456:TEST-TOKEN"

func TestSendMessage(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot"+token+"/sendMessage" {
			t.Errorf("path %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":77}}`))
	}))
	defer server.Close()
	c := &Client{BaseURL: server.URL, Token: token, HTTP: server.Client()}
	id, err := c.SendMessage(context.Background(), 42, "hello")
	if err != nil || id != 77 {
		t.Fatalf("id %d, err %v", id, err)
	}
	if got["chat_id"] != float64(42) || got["text"] != "hello" || got["parse_mode"] != nil {
		t.Fatalf("unexpected params %v", got)
	}
}

func TestErrorsCarryRetryAfterAndNoToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 7","parameters":{"retry_after":7}}`))
	}))
	c := &Client{BaseURL: server.URL, Token: token, HTTP: server.Client()}
	_, err := c.SendMessage(context.Background(), 42, "x")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != 429 || apiErr.RetryAfter != 7*time.Second {
		t.Fatalf("got %v", err)
	}
	server.Close()
	// Transport errors from net/http quote the URL; the client must strip it.
	err = c.GetMe(context.Background())
	if err == nil || strings.Contains(err.Error(), "TEST-TOKEN") {
		t.Fatalf("transport error missing or leaks the token: %v", err)
	}
}

func TestTruncate(t *testing.T) {
	for _, char := range []string{"ä", "😀"} { // 1 and 2 UTF-16 units
		long := strings.Repeat(char, MaxTextLength+1)
		got := Truncate(long)
		if n := len(utf16.Encode([]rune(got))); n > MaxTextLength || n < MaxTextLength-2 || !strings.HasSuffix(got, "…") {
			t.Fatalf("%s: %d UTF-16 units", char, n)
		}
	}
	exact := strings.Repeat("😀", MaxTextLength/2)
	if Truncate(exact) != exact {
		t.Fatal("text at the limit changed")
	}
	if Truncate("short") != "short" {
		t.Fatal("short text changed")
	}
}
