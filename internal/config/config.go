// Package config reads the assistant-tools settings from the environment.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // the image has no zoneinfo; zones must not depend on the host
)

// Config is the complete runtime configuration. Every field is set by the lab
// Deployment; only the listen addresses and the time zone have defaults.
type Config struct {
	DatabaseURL      string
	TelegramToken    string
	TelegramUserID   int64
	HAMCPURL         string
	HAToken          string
	GitHubRepo       string // owner/name
	GitHubOwnerLogin string
	AnkiActivityURL  string
	DefaultLocation  *time.Location
	MCPListen        string
	MetricsListen    string
}

// Load reads the configuration through getenv (os.Getenv in production).
// Errors name the variable but never echo secret values.
func Load(getenv func(string) string) (Config, error) {
	c := Config{
		DatabaseURL:      getenv("DATABASE_URL"),
		TelegramToken:    getenv("TELEGRAM_TOKEN"),
		HAMCPURL:         getenv("HA_MCP_URL"),
		HAToken:          getenv("HA_TOKEN"),
		GitHubRepo:       getenv("GITHUB_REPO"),
		GitHubOwnerLogin: getenv("GITHUB_OWNER_LOGIN"),
		AnkiActivityURL:  getenv("ANKI_ACTIVITY_URL"),
		MCPListen:        withDefault(getenv("MCP_LISTEN"), "127.0.0.1:8080"),
		MetricsListen:    withDefault(getenv("METRICS_LISTEN"), ":9090"),
	}
	var errs []error
	for _, required := range []struct{ name, value string }{
		{"DATABASE_URL", c.DatabaseURL},
		{"TELEGRAM_TOKEN", c.TelegramToken},
		{"HA_TOKEN", c.HAToken},
		{"GITHUB_OWNER_LOGIN", c.GitHubOwnerLogin},
	} {
		if strings.TrimSpace(required.value) == "" {
			errs = append(errs, fmt.Errorf("%s is required", required.name))
		}
	}
	id, err := strconv.ParseInt(getenv("TELEGRAM_USER_ID"), 10, 64)
	if err != nil || id <= 0 {
		errs = append(errs, errors.New("TELEGRAM_USER_ID must be a positive numeric Telegram user ID"))
	}
	c.TelegramUserID = id
	for _, u := range []struct{ name, value string }{
		{"HA_MCP_URL", c.HAMCPURL},
		{"ANKI_ACTIVITY_URL", c.AnkiActivityURL},
	} {
		if err := checkURL(u.value); err != nil {
			errs = append(errs, fmt.Errorf("%s %w", u.name, err))
		}
	}
	if owner, name, ok := strings.Cut(c.GitHubRepo, "/"); !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		errs = append(errs, errors.New("GITHUB_REPO must have the form owner/name"))
	}
	tz := withDefault(getenv("TZ_DEFAULT"), "Europe/Berlin")
	c.DefaultLocation, err = time.LoadLocation(tz)
	if err != nil {
		errs = append(errs, fmt.Errorf("TZ_DEFAULT: %w", err))
	}
	return c, errors.Join(errs...)
}

func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return errors.New("must be an http(s) URL without credentials")
	}
	return nil
}

func withDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
