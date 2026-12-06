package overview

import (
	"strings"
	"testing"
)

const validPrices = `{"m":[{"up_to_input_tokens":100,"input":1,"cache_write":1.25,"cache_read":0.1,"output":5},{"input":2,"cache_write":2.5,"cache_read":0.2,"output":10}]}`

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadConfig(t *testing.T) {
	c, err := LoadConfig(env(map[string]string{
		"DATABASE_URL":         "postgres://r@h/db",
		"EMBED_FRAME_ANCESTOR": "https://lab.example.org/",
		"MODEL_PRICES":         validPrices,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.EmbedFrameAncestor != "https://lab.example.org" || c.NanobotDataDir != "/nanobot" || c.Listen != ":8080" || c.Location.String() != "Europe/Berlin" {
		t.Fatalf("%+v", c)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	_, err := LoadConfig(env(map[string]string{
		"DATABASE_URL":         "postgres://user:SECRETPW@h/db",
		"EMBED_FRAME_ANCESTOR": "http://lab.example.org",
		"TZ_DEFAULT":           "Nowhere/City",
	}))
	if err == nil {
		t.Fatal("want errors")
	}
	for _, want := range []string{"EMBED_FRAME_ANCESTOR", "TZ_DEFAULT", "MODEL_PRICES: required"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "SECRETPW") {
		t.Fatal("config error leaks the database password")
	}
	for _, origin := range []string{"https://lab.example.org/x", "https://u@lab.example.org", "https://lab.example.org?x=1", "lab.example.org", ""} {
		if _, err := parseOrigin(origin); err == nil {
			t.Errorf("parseOrigin(%q) accepted", origin)
		}
	}
}

func TestParsePrices(t *testing.T) {
	for _, bad := range []string{
		`{}`,
		`{"m":[]}`,
		`{"m":[{"input":1,"output":1,"cache_read":1,"cache_write":1,"extra":1}]}`,
		`{"m":[{"up_to_input_tokens":5,"input":1,"output":1,"cache_read":1,"cache_write":1}]}`,
		`{"m":[{"input":1,"output":1,"cache_read":1,"cache_write":1},{"input":1,"output":1,"cache_read":1,"cache_write":1}]}`,
		`{"m":[{"up_to_input_tokens":10,"input":1,"output":1,"cache_read":1,"cache_write":1},{"up_to_input_tokens":5,"input":1,"output":1,"cache_read":1,"cache_write":1},{"input":1,"output":1,"cache_read":1,"cache_write":1}]}`,
		`{"m":[{"input":-1,"output":1,"cache_read":1,"cache_write":1}]}`,
		`not json`,
	} {
		if _, err := ParsePrices(bad); err == nil {
			t.Errorf("ParsePrices(%s) accepted", bad)
		}
	}
	p, err := ParsePrices(validPrices)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		u    Usage
		want float64
	}{
		{Usage{Input: 100, Output: 10, CacheRead: 60, CacheWrite: 20}, (20*1 + 60*0.1 + 20*1.25 + 10*5) / 1e6},
		{Usage{Input: 101, Output: 10, CacheRead: 60, CacheWrite: 20}, (21*2 + 60*0.2 + 20*2.5 + 10*10) / 1e6},
		{Usage{Input: 10, CacheRead: 20}, (20 * 0.1) / 1e6},
	} {
		got, ok := p.Cost("m", tc.u)
		if !ok || got < tc.want-1e-15 || got > tc.want+1e-15 {
			t.Errorf("Cost(%+v) = %v, %v; want %v", tc.u, got, ok, tc.want)
		}
	}
	if _, ok := p.Cost("other", Usage{Input: 1}); ok {
		t.Error("unknown model priced")
	}
}
