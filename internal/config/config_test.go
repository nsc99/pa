package config

import (
	"strings"
	"testing"
)

func env(overrides map[string]string) func(string) string {
	base := map[string]string{
		"DATABASE_URL":       "postgres://assistant@db/assistant",
		"TELEGRAM_TOKEN":     "123:secret-token",
		"TELEGRAM_USER_ID":   "42",
		"HA_MCP_URL":         "https://home.example.org/api/mcp/assist",
		"HA_TOKEN":           "ha-secret",
		"GITHUB_REPO":        "owner/lab",
		"GITHUB_OWNER_LOGIN": "owner",
		"ANKI_ACTIVITY_URL":  "https://lab.example.org/anki/activity",
	}
	for k, v := range overrides {
		base[k] = v
	}
	return func(k string) string { return base[k] }
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.MCPListen != "127.0.0.1:8080" || c.MetricsListen != ":9090" || c.DefaultLocation.String() != "Europe/Berlin" || c.TelegramUserID != 42 {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestLoadRejectsInvalidValuesWithoutEchoingSecrets(t *testing.T) {
	_, err := Load(env(map[string]string{
		"TELEGRAM_TOKEN":   "",
		"TELEGRAM_USER_ID": "@someone",
		"HA_MCP_URL":       "https://user:ha-secret@home.example.org/api/mcp/assist",
		"GITHUB_REPO":      "lab",
		"TZ_DEFAULT":       "Mars/Olympus",
	}))
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"TELEGRAM_TOKEN", "TELEGRAM_USER_ID", "HA_MCP_URL", "GITHUB_REPO", "TZ_DEFAULT"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %s: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "ha-secret") {
		t.Fatalf("error leaks a secret: %v", err)
	}
}
