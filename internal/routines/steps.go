package routines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nsc99/pa/internal/hass"
)

const (
	maxSteps   = 20
	maxMessage = 1000
	// MaxWait bounds the waits of one routine, so a run ends well before a
	// daily routine is due again.
	MaxWait = 2 * time.Hour
)

// Step is one step of a routine. Exactly one of Tool, Wait, OnlyIf and
// Message is set.
type Step struct {
	Tool    string         `json:"tool,omitempty" jsonschema:"a Home Assistant tool to call, by its exact name in Home Assistant's tool list, e.g. intent__HassTurnOff"`
	Args    map[string]any `json:"args,omitempty" jsonschema:"arguments for tool, matching its input schema"`
	Wait    string         `json:"wait,omitempty" jsonschema:"pause before the next step, e.g. 30s, 10m, 1h (all waits of a routine together at most 2h)"`
	OnlyIf  *Condition     `json:"only_if,omitempty" jsonschema:"continue only if an entity's current state matches; otherwise the routine ends here without error"`
	Message string         `json:"message,omitempty" jsonschema:"send this text to the user on Telegram"`
}

// Condition compares an exposed entity's current state.
type Condition struct {
	Name  string   `json:"name" jsonschema:"entity name or alias as Home Assistant shows it"`
	Area  string   `json:"area,omitempty" jsonschema:"area name, needed when several entities share the name"`
	State string   `json:"state,omitempty" jsonschema:"expected state, e.g. on, off, heat (case-insensitive)"`
	Above *float64 `json:"above,omitempty" jsonschema:"numeric state must be greater than this"`
	Below *float64 `json:"below,omitempty" jsonschema:"numeric state must be less than this"`
}

// Plan is what schedules.steps stores for a routine.
type Plan struct {
	Steps   []Step `json:"steps"`
	OnError string `json:"on_error"` // continue | stop
}

type kind int

const (
	kindTool kind = iota
	kindWait
	kindCondition
	kindMessage
)

func (st Step) kind() kind {
	switch {
	case st.Wait != "":
		return kindWait
	case st.OnlyIf != nil:
		return kindCondition
	case st.Message != "":
		return kindMessage
	default:
		return kindTool
	}
}

func (st Step) waitDuration() time.Duration {
	d, _ := time.ParseDuration(strings.TrimSpace(st.Wait))
	return d
}

// check validates the plan without Home Assistant and normalises it.
func (p *Plan) check() error {
	switch p.OnError {
	case "continue", "stop":
	default:
		return errors.New(`on_error must be "continue" (run the remaining steps after a failed step) or "stop"`)
	}
	if len(p.Steps) == 0 {
		return errors.New("a routine needs at least one step")
	}
	if len(p.Steps) > maxSteps {
		return fmt.Errorf("a routine has at most %d steps", maxSteps)
	}
	var waited time.Duration
	for i := range p.Steps {
		st := &p.Steps[i]
		st.Tool = strings.TrimSpace(st.Tool)
		st.Message = strings.TrimSpace(st.Message)
		set := 0
		for _, present := range []bool{st.Tool != "", st.Wait != "", st.OnlyIf != nil, st.Message != ""} {
			if present {
				set++
			}
		}
		if set != 1 {
			return fmt.Errorf("step %d: set exactly one of tool, wait, only_if, message", i+1)
		}
		if st.Args != nil && st.Tool == "" {
			return fmt.Errorf("step %d: args belong to a tool step", i+1)
		}
		switch st.kind() {
		case kindWait:
			d, err := time.ParseDuration(strings.TrimSpace(st.Wait))
			if err != nil || d < time.Second {
				return fmt.Errorf("step %d: wait %q must be a duration like 30s, 10m or 1h", i+1, st.Wait)
			}
			st.Wait = formatDuration(d.Truncate(time.Second))
			waited += d
		case kindCondition:
			c := st.OnlyIf
			c.Name, c.Area, c.State = strings.TrimSpace(c.Name), strings.TrimSpace(c.Area), strings.TrimSpace(c.State)
			if c.Name == "" {
				return fmt.Errorf("step %d: only_if needs the entity name", i+1)
			}
			numeric := c.Above != nil || c.Below != nil
			if (c.State == "") == !numeric {
				return fmt.Errorf("step %d: only_if needs either state or above/below", i+1)
			}
			if c.Above != nil && c.Below != nil && *c.Above >= *c.Below {
				return fmt.Errorf("step %d: only_if above must be less than below", i+1)
			}
		case kindMessage:
			if len([]rune(st.Message)) > maxMessage {
				return fmt.Errorf("step %d: message is longer than %d characters", i+1, maxMessage)
			}
		}
	}
	if waited > MaxWait {
		return fmt.Errorf("the waits add up to %s; at most %s", formatDuration(waited), formatDuration(MaxWait))
	}
	return nil
}

// checkHA validates tool steps against Home Assistant's current tool list
// and resolves conditions to one entity. It returns the current state of
// each condition's entity for the preview, indexed by step.
func checkHA(ctx context.Context, ha *hass.Client, p Plan) (map[int]hass.Entity, error) {
	tools, err := ha.Tools(ctx)
	if err != nil {
		return nil, err
	}
	entities := map[int]hass.Entity{}
	var errs []error
	for i, st := range p.Steps {
		switch st.kind() {
		case kindTool:
			tool, ok := tools[st.Tool]
			if !ok {
				names := make([]string, 0, len(tools))
				for name := range tools {
					names = append(names, name)
				}
				slices.Sort(names)
				errs = append(errs, fmt.Errorf("step %d: Home Assistant has no tool %q; available: %s", i+1, st.Tool, strings.Join(names, ", ")))
				continue
			}
			if err := tool.Validate(st.Args); err != nil {
				errs = append(errs, fmt.Errorf("step %d: %w", i+1, err))
			}
		case kindCondition:
			if _, ok := tools[hass.LiveContextTool]; !ok {
				errs = append(errs, fmt.Errorf("step %d: Home Assistant does not offer %s, so conditions cannot be checked", i+1, hass.LiveContextTool))
				continue
			}
			e, err := ha.Lookup(ctx, st.OnlyIf.Name, st.OnlyIf.Area)
			if err != nil {
				errs = append(errs, fmt.Errorf("step %d: %w", i+1, err))
				continue
			}
			entities[i] = e
		}
	}
	return entities, errors.Join(errs...)
}

// met evaluates a condition against an entity's state.
func (c *Condition) met(state string) (bool, error) {
	if c.State != "" {
		return strings.EqualFold(strings.TrimSpace(state), c.State), nil
	}
	value, err := strconv.ParseFloat(strings.TrimSpace(state), 64)
	if err != nil {
		return false, fmt.Errorf("state %q of %s is not a number", state, c.Name)
	}
	if c.Above != nil && !(value > *c.Above) {
		return false, nil
	}
	if c.Below != nil && !(value < *c.Below) {
		return false, nil
	}
	return true, nil
}

// String renders the step for previews, lists and error messages.
func (st Step) String() string {
	switch st.kind() {
	case kindWait:
		return "wait " + st.Wait
	case kindCondition:
		return "only if " + st.OnlyIf.String() + ", otherwise stop"
	case kindMessage:
		return fmt.Sprintf("message: %q", st.Message)
	default:
		args, _ := json.Marshal(st.Args)
		if st.Args == nil {
			args = []byte("{}")
		}
		return st.Tool + " " + string(args)
	}
}

func (c *Condition) String() string {
	name := c.Name
	if c.Area != "" {
		name += " in " + c.Area
	}
	var parts []string
	if c.State != "" {
		parts = append(parts, "is "+c.State)
	}
	if c.Above != nil {
		parts = append(parts, "is above "+strconv.FormatFloat(*c.Above, 'f', -1, 64))
	}
	if c.Below != nil {
		parts = append(parts, "is below "+strconv.FormatFloat(*c.Below, 'f', -1, 64))
	}
	return name + " " + strings.Join(parts, " and ")
}

// formatDuration renders 30m, 1h, 1h30m instead of 30m0s, 1h0m0s, 1h30m0s.
func formatDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
