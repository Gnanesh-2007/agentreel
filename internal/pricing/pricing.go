// Package pricing turns token counts into dollars.
package pricing

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

//go:embed prices.json
var defaultJSON []byte

// Price is dollars per million tokens.
type Price struct {
	Input  float64 `json:"input_per_mtok"`
	Output float64 `json:"output_per_mtok"`
}

type Table struct {
	Fallback Price            `json:"fallback"`
	Models   map[string]Price `json:"models"`
}

func parse(data []byte) (*Table, error) {
	var t Table
	if err := json.Unmarshal(data, &t); err != nil {
		return nil, err
	}
	if t.Fallback.Input <= 0 && t.Fallback.Output <= 0 {
		return nil, fmt.Errorf("price table needs a non-zero \"fallback\" price, otherwise unknown models would cost nothing")
	}
	norm := make(map[string]Price, len(t.Models))
	for k, v := range t.Models {
		norm[strings.ToLower(k)] = v
	}
	t.Models = norm
	return &t, nil
}

// Default returns the built-in (approximate) table.
func Default() *Table {
	t, err := parse(defaultJSON)
	if err != nil {
		panic("pricing: embedded prices.json is invalid: " + err.Error())
	}
	return t
}

// Load reads a user table. It replaces the built-in one entirely.
func Load(path string) (*Table, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	t, err := parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return t, nil
}

// Lookup finds the price for a model by longest prefix; known is false when the fallback was used.
func (t *Table) Lookup(model string) (p Price, known bool) {
	m := strings.ToLower(model)
	if i := strings.LastIndex(m, "/"); i >= 0 { // "openai/gpt-4o" style router names
		m = m[i+1:]
	}
	best := ""
	for prefix := range t.Models {
		if strings.HasPrefix(m, prefix) && len(prefix) > len(best) {
			best = prefix
		}
	}
	if best == "" {
		return t.Fallback, false
	}
	return t.Models[best], true
}

// Cost is the dollar cost of a call. known is false when the fallback price was used.
func (t *Table) Cost(model string, inTokens, outTokens int) (usd float64, known bool) {
	p, known := t.Lookup(model)
	return (float64(inTokens)*p.Input + float64(outTokens)*p.Output) / 1e6, known
}
