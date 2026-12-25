package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPricerLookupExactAndPattern(t *testing.T) {
	p := NewPricer()
	if _, ok := p.Lookup("deepseek-chat"); !ok {
		t.Fatal("deepseek-chat should have exact price")
	}
	// 正则匹配：带版本后缀的模型名应命中 ^gpt-4o-mini
	pr, ok := p.Lookup("gpt-4o-mini-2024-07-18")
	if !ok || pr.Input != 0.15 {
		t.Fatalf("gpt-4o-mini-2024-07-18 pattern miss: ok=%v price=%+v", ok, pr)
	}
	if _, ok := p.Lookup("totally-unknown-model"); ok {
		t.Fatal("unknown model should not be priced")
	}
}

func TestPricerCostUSDWithCache(t *testing.T) {
	p := NewPricer()
	// deepseek-chat: input 0.14, cache_read 0.014, output 0.28 ($/1M)
	u := Usage{
		PromptTokens:        1_000_000,
		CompletionTokens:    100_000,
		PromptTokensDetails: &PromptTokensDetails{CachedTokens: 400_000},
	}
	got := p.CostUSD("deepseek-chat", u)
	// 600k uncached × 0.14 + 400k cached × 0.014 + 100k output × 0.28 = 84 + 5.6 + 28 = 117.6 (per 1M) → 0.1176 USD
	want := 0.1176
	if diff := got - want; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("CostUSD = %v, want %v", got, want)
	}
}

func TestPricerCostUSDUnmappedIsZero(t *testing.T) {
	p := NewPricer()
	if got := p.CostUSD("no-such-model", Usage{PromptTokens: 99999, CompletionTokens: 999}); got != 0 {
		t.Fatalf("unmapped model cost = %v, want 0", got)
	}
}

func TestLoadPricingMergesUserFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pricing.json")
	user := `{
	  "models": {"deepseek-chat": {"input": 9.99, "output": 9.99}},
	  "patterns": [{"pattern": "^my-local", "price": {"input": 0.01, "output": 0.02}}]
	}`
	if err := os.WriteFile(path, []byte(user), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPricing(path)
	if err != nil {
		t.Fatal(err)
	}
	if pr, _ := p.Lookup("deepseek-chat"); pr.Input != 9.99 {
		t.Fatalf("user override not applied: %+v", pr)
	}
	if pr, ok := p.Lookup("my-local-7b"); !ok || pr.Output != 0.02 {
		t.Fatalf("user pattern miss: ok=%v %+v", ok, pr)
	}
	// 内置项仍可用
	if _, ok := p.Lookup("gpt-4o"); !ok {
		t.Fatal("builtin entry lost after merge")
	}
	if p.Source() != path {
		t.Fatalf("Source = %q, want %q", p.Source(), path)
	}
}

func TestCostTrackerLimitsAndPhases(t *testing.T) {
	tr := NewCostTracker(CostLimits{SoftLimitUSD: 1, HardLimitUSD: 5, PerRunUSD: 3})
	// 每次 1.0 USD：1M prompt deepseek-chat ≈ 0.14... 用大数凑
	big := Usage{PromptTokens: 7_000_000, CompletionTokens: 0} // ≈ 0.98 USD
	ev := tr.Record("deepseek-chat", big)
	if ev == nil || ev.Phase != "billed" {
		t.Fatalf("first record phase = %+v", ev)
	}
	ev = tr.Record("deepseek-chat", big) // ≈1.96 → soft
	if ev == nil || ev.Phase != "soft_limit" {
		t.Fatalf("expected soft_limit, got %+v", ev)
	}
	if tr.HardLimitExceeded() {
		t.Fatal("hard limit should not be exceeded yet")
	}
	for i := 0; i < 4; i++ { // → ≈6.86 > 5
		ev = tr.Record("deepseek-chat", big)
	}
	if !tr.HardLimitExceeded() {
		t.Fatalf("hard limit should be exceeded, session=%v", tr.Snapshot().SessionCost)
	}
	if ev == nil || ev.Phase != "hard_limit" && ev.Phase != "per_run" {
		t.Fatalf("expected hard/per_run phase, got %+v", ev)
	}
	if !tr.PerRunExceeded() {
		t.Fatal("per-run should be exceeded")
	}
	tr.ResetRun()
	if tr.PerRunExceeded() {
		t.Fatal("ResetRun should clear per-run flag")
	}
	if !tr.HardLimitExceeded() {
		t.Fatal("ResetRun must not clear session hard limit")
	}
	tr.ResetSession()
	if tr.HardLimitExceeded() || tr.Snapshot().SessionCost != 0 {
		t.Fatal("ResetSession should clear everything")
	}
}
