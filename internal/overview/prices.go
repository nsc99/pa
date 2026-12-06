package overview

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
)

type Tier struct {
	UpToInputTokens int64   `json:"up_to_input_tokens"`
	Input           float64 `json:"input"`
	CacheWrite      float64 `json:"cache_write"`
	CacheRead       float64 `json:"cache_read"`
	Output          float64 `json:"output"`
}

type Prices map[string][]Tier

func ParsePrices(raw string) (Prices, error) {
	if raw == "" {
		return nil, errors.New("required")
	}
	var p Prices
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("not valid JSON of the form {\"<model>\": [{\"up_to_input_tokens\": N, \"input\": X, \"cache_write\": X, \"cache_read\": X, \"output\": X}, ...]}: %w", err)
	}
	if len(p) == 0 {
		return nil, errors.New("names no model")
	}
	models := make([]string, 0, len(p))
	for model := range p {
		models = append(models, model)
	}
	sort.Strings(models)
	for _, model := range models {
		tiers := p[model]
		if len(tiers) == 0 {
			return nil, fmt.Errorf("%s has no price tier", model)
		}
		for i, t := range tiers {
			for _, v := range []float64{t.Input, t.CacheWrite, t.CacheRead, t.Output} {
				if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
					return nil, fmt.Errorf("%s tier %d has a negative or invalid price", model, i+1)
				}
			}
			last := i == len(tiers)-1
			if last && t.UpToInputTokens != 0 {
				return nil, fmt.Errorf("%s: the last tier must not set up_to_input_tokens", model)
			}
			if !last && (t.UpToInputTokens <= 0 || (i > 0 && t.UpToInputTokens <= tiers[i-1].UpToInputTokens)) {
				return nil, fmt.Errorf("%s: tier %d needs an up_to_input_tokens above the previous tier's", model, i+1)
			}
		}
	}
	return p, nil
}

type Usage struct {
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
}

func (u *Usage) Add(o Usage) {
	u.Input += o.Input
	u.Output += o.Output
	u.CacheRead += o.CacheRead
	u.CacheWrite += o.CacheWrite
}

func (p Prices) Cost(model string, u Usage) (float64, bool) {
	tiers, ok := p[model]
	if !ok {
		return 0, false
	}
	tier := tiers[len(tiers)-1]
	for _, t := range tiers[:len(tiers)-1] {
		if u.Input <= t.UpToInputTokens {
			tier = t
			break
		}
	}
	uncached := u.Input - u.CacheRead - u.CacheWrite
	if uncached < 0 {
		uncached = 0
	}
	usd := float64(uncached)*tier.Input + float64(u.CacheRead)*tier.CacheRead +
		float64(u.CacheWrite)*tier.CacheWrite + float64(u.Output)*tier.Output
	return usd / 1e6, true
}
