package pricing

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLongestPrefixWins(t *testing.T) {
	tb := Default()
	mini, known := tb.Lookup("gpt-4o-mini-2024-07-18")
	full, _ := tb.Lookup("gpt-4o-2024-08-06")
	if !known || mini.Input != 0.15 || full.Input != 2.5 {
		t.Errorf("gpt-4o-mini must not be priced as gpt-4o: mini=%+v full=%+v", mini, full)
	}
	if p, _ := tb.Lookup("openai/GPT-4o"); p.Input != 2.5 {
		t.Errorf("router prefixes and case should be ignored: %+v", p)
	}
}

func TestUnknownModelUsesConservativeFallback(t *testing.T) {
	tb := Default()
	usd, known := tb.Cost("some-new-model-9", 1_000_000, 1_000_000)
	if known {
		t.Error("model should be unknown")
	}
	if want := tb.Fallback.Input + tb.Fallback.Output; math.Abs(usd-want) > 1e-9 || usd < 10 {
		t.Errorf("fallback cost = %v, want %v (and never near zero)", usd, want)
	}
}

func TestCostMath(t *testing.T) {
	tb := &Table{Fallback: Price{1, 1}, Models: map[string]Price{"m": {Input: 3, Output: 15}}}
	usd, known := tb.Cost("m-1", 2_000_000, 100_000)
	if !known || math.Abs(usd-(6+1.5)) > 1e-9 {
		t.Errorf("usd = %v known=%v", usd, known)
	}
}

func TestLoadRejectsTableWithoutFallback(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.json")
	os.WriteFile(bad, []byte(`{"models":{"m":{"input_per_mtok":1,"output_per_mtok":1}}}`), 0o644)
	if _, err := Load(bad); err == nil || !strings.Contains(err.Error(), "fallback") {
		t.Errorf("a table with no fallback would make unknown models free; err = %v", err)
	}
	good := filepath.Join(dir, "good.json")
	os.WriteFile(good, []byte(`{"fallback":{"input_per_mtok":9,"output_per_mtok":9},"models":{"My-Model":{"input_per_mtok":2,"output_per_mtok":4}}}`), 0o644)
	tb, err := Load(good)
	if err != nil {
		t.Fatal(err)
	}
	if p, known := tb.Lookup("my-model-v2"); !known || p.Output != 4 {
		t.Errorf("custom table not used: %+v %v", p, known)
	}
}
