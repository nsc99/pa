package overview

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	_ "time/tzdata"
)

type Config struct {
	DatabaseURL        string
	NanobotDataDir     string
	Listen             string
	Location           *time.Location
	EmbedFrameAncestor string
	Prices             Prices
}

func LoadConfig(getenv func(string) string) (Config, error) {
	c := Config{
		DatabaseURL:    getenv("DATABASE_URL"),
		NanobotDataDir: withDefault(getenv("NANOBOT_DATA_DIR"), "/nanobot"),
		Listen:         withDefault(getenv("LISTEN"), ":8080"),
	}
	var errs []error
	if strings.TrimSpace(c.DatabaseURL) == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}
	loc, err := time.LoadLocation(withDefault(getenv("TZ_DEFAULT"), "Europe/Berlin"))
	if err != nil {
		errs = append(errs, fmt.Errorf("TZ_DEFAULT: %w", err))
	}
	c.Location = loc
	origin, err := parseOrigin(getenv("EMBED_FRAME_ANCESTOR"))
	if err != nil {
		errs = append(errs, fmt.Errorf("EMBED_FRAME_ANCESTOR %w", err))
	}
	c.EmbedFrameAncestor = origin
	c.Prices, err = ParsePrices(getenv("MODEL_PRICES"))
	if err != nil {
		errs = append(errs, fmt.Errorf("MODEL_PRICES: %w", err))
	}
	return c, errors.Join(errs...)
}

func parseOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("must be an https origin such as https://lab.example.org")
	}
	return "https://" + u.Host, nil
}

func withDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
