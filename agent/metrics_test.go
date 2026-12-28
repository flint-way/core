package agent

import (
	"encoding/json"
	"errors"
	"math"
	"sync"
	"testing"
	"time"
)

func TestMetricsConcurrentSnapshot(t *testing.T) {
	m := NewMetrics()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var err error
			if i%4 == 0 {
				err = errors.New("boom")
			}
			m.RecordLLM(Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}, 10*time.Millisecond, err)
			m.RecordTool("read_file", 5*time.Millisecond, err)
		}(i)
	}
	wg.Wait()

	snap := m.Snapshot()
	if snap.TotalRequests != 20 || snap.FailedRequests != 5 {
		t.Fatalf("unexpected request counts: %+v", snap)
	}
	if snap.TotalTokens != 300 {
		t.Fatalf("expected 300 total tokens, got %d", snap.TotalTokens)
	}
	ts, ok := snap.Tools["read_file"]
	if !ok || ts.Calls != 20 || ts.Success != 15 || ts.Failures != 5 {
		t.Fatalf("unexpected tool stat: %+v", ts)
	}
}

func TestMetricsPromptCacheParsingAndHitRate(t *testing.T) {
	// 1. OpenAI / DeepSeek 格式：usage.prompt_tokens_details.cached_tokens
	var openaiUsage Usage
	if err := json.Unmarshal([]byte(`{
		"prompt_tokens": 1000,
		"completion_tokens": 100,
		"total_tokens": 1100,
		"prompt_tokens_details": {"cached_tokens": 800}
	}`), &openaiUsage); err != nil {
		t.Fatalf("unmarshal openai usage: %v", err)
	}
	if openaiUsage.CachedPromptTokens() != 800 {
		t.Fatalf("expected 800 cached tokens, got %d", openaiUsage.CachedPromptTokens())
	}

	// 2. Anthropic 兼容格式：cache_read_input_tokens / cache_creation_input_tokens
	var anthropicUsage Usage
	if err := json.Unmarshal([]byte(`{
		"prompt_tokens": 1000,
		"completion_tokens": 50,
		"total_tokens": 1050,
		"cache_read_input_tokens": 600,
		"cache_creation_input_tokens": 200
	}`), &anthropicUsage); err != nil {
		t.Fatalf("unmarshal anthropic usage: %v", err)
	}
	if anthropicUsage.CachedPromptTokens() != 600 {
		t.Fatalf("expected 600 cache read tokens, got %d", anthropicUsage.CachedPromptTokens())
	}

	m := NewMetrics()
	m.RecordLLM(openaiUsage, 20*time.Millisecond, nil)
	m.RecordLLM(anthropicUsage, 30*time.Millisecond, nil)

	snap := m.Snapshot()
	if snap.CachedPromptTokens != 1400 {
		t.Fatalf("expected 1400 cached prompt tokens, got %d", snap.CachedPromptTokens)
	}
	if snap.CacheCreationTokens != 200 {
		t.Fatalf("expected 200 cache creation tokens, got %d", snap.CacheCreationTokens)
	}
	// 总输入口径：OpenAI prompt 已含 cached（1000）；Anthropic prompt 不含
	// cache_read/cache_creation（1000+600+200=1800）。命中率=1400/2800=0.5。
	if math.Abs(snap.CacheHitRate-0.5) > 1e-6 {
		t.Fatalf("expected cache hit rate 0.5, got %f", snap.CacheHitRate)
	}
	if math.Abs(snap.LastCacheHitRate-600.0/1800.0) > 1e-6 {
		t.Fatalf("expected last-round hit rate %f, got %f", 600.0/1800.0, snap.LastCacheHitRate)
	}
}

// TestMetricsCostByModel 验证按模型分账：有 modelName 记入对应桶，缺失时归入 "unknown"。
func TestMetricsCostByModel(t *testing.T) {
	m := NewMetrics()
	u1 := Usage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100, CostUSD: 0.002}
	u1 = u1.WithModel("deepseek-chat")
	u2 := Usage{PromptTokens: 500, CompletionTokens: 50, TotalTokens: 550, CostUSD: 0.001}
	// u2.modelName 故意留空 → 应归入 "unknown"
	m.RecordLLM(u1, 10*time.Millisecond, nil)
	m.RecordLLM(u2, 10*time.Millisecond, nil)
	snap := m.Snapshot()
	if math.Abs(snap.CostUSD-0.003) > 1e-9 {
		t.Fatalf("expected total cost 0.003, got %f", snap.CostUSD)
	}
	if math.Abs(snap.CostByModel["deepseek-chat"]-0.002) > 1e-9 {
		t.Fatalf("expected deepseek-chat cost 0.002, got %f", snap.CostByModel["deepseek-chat"])
	}
	if math.Abs(snap.CostByModel["unknown"]-0.001) > 1e-9 {
		t.Fatalf("expected unknown cost 0.001, got %f", snap.CostByModel["unknown"])
	}
}
