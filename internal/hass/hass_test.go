package hass

import (
	"encoding/json"
	"testing"
)

// The format GetLiveContext returns in HA 2026.11 (homeassistant/llm.py):
// JSON {"result": header + "\n" + yaml_util.dump(list of entity dicts)}.
const liveContext = "Live Context: An overview of the areas and the devices in this smart home:\n" +
	"- names: Ceiling, Living room light\n  domain: light\n  state: 'on'\n  areas: Living Room\n  attributes:\n    brightness_pct: '40'\n" +
	"- names: Outdoor temperature\n  domain: sensor\n  state: '4.5'\n  attributes:\n    unit_of_measurement: °C\n"

func TestParseLiveContext(t *testing.T) {
	raw, _ := json.Marshal(map[string]string{"result": liveContext})
	got, err := ParseLiveContext(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	want := []Entity{
		{Names: "Ceiling, Living room light", Domain: "light", State: "on", Areas: "Living Room"},
		{Names: "Outdoor temperature", Domain: "sensor", State: "4.5"},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v", got)
	}
	if _, err := ParseLiveContext(`{"error":"x"}`); err == nil {
		t.Fatal("error reply parsed")
	}
}

func TestIntentFailed(t *testing.T) {
	for text, want := range map[string]bool{
		`{"speech":{},"response_type":"action_done","data":{"targets":[],"success":[{"name":"x"}],"failed":[]}}`: false,
		`{"speech":{},"response_type":"action_done","data":{"success":[],"failed":[{"name":"x"}]}}`:              true,
		`{"response_type":"error","data":{"code":"no_valid_targets"}}`:                                           true,
		`not json`: false,
	} {
		if got := intentFailed(text); got != want {
			t.Errorf("intentFailed(%s) = %v", text, got)
		}
	}
}
