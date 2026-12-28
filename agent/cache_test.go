package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/flint-way/core/provider"
	"github.com/flint-way/core/types"
)

func TestCompactionWaterlinesDynamicAndExplicit(t *testing.T) {
	// 已知模型按窗口动态算：claude 200k -> 触发 140k / 目标 60k
	a := &Agent{Model: "claude-sonnet-4-5"}
	if trigger, target := a.compactionWaterlines(); trigger != 140000 || target != 60000 {
		t.Fatalf("claude waterlines = %d/%d, want 140000/60000", trigger, target)
	}
	// 未知模型回退保守窗口 32k
	a = &Agent{Model: "totally-unknown"}
	if trigger, target := a.compactionWaterlines(); trigger != 22400 || target != 9600 {
		t.Fatalf("unknown waterlines = %d/%d, want 22400/9600", trigger, target)
	}
	// 显式 MaxContextTokens 优先于动态窗口
	a = &Agent{Model: "claude-sonnet-4-5", MaxContextTokens: 10000}
	if trigger, target := a.compactionWaterlines(); trigger != 10000 || target != 4285 {
		t.Fatalf("explicit waterlines = %d/%d, want 10000/4285", trigger, target)
	}
	// 显式窗口覆盖内置表
	a = &Agent{Model: "claude-sonnet-4-5", ModelContextWindow: 50000}
	if trigger, target := a.compactionWaterlines(); trigger != 35000 || target != 15000 {
		t.Fatalf("window-override waterlines = %d/%d, want 35000/15000", trigger, target)
	}
	// 自定义水位比例
	a = &Agent{Model: "claude-sonnet-4-5", CompactTriggerRatio: 0.8, CompactTargetRatio: 0.25}
	if trigger, target := a.compactionWaterlines(); trigger != 160000 || target != 50000 {
		t.Fatalf("custom-ratio waterlines = %d/%d, want 160000/50000", trigger, target)
	}
	// 默认配置不再写死 24k/20 条
	ag, err := New(WithModel("gpt-4o"))
	if err != nil {
		t.Fatal(err)
	}
	if ag.MaxContextTokens != 0 || ag.MaxHistory != 0 || ag.PromptCacheTTL != "1h" {
		t.Fatalf("defaults = MaxContextTokens %d MaxHistory %d TTL %q, want 0/0/1h",
			ag.MaxContextTokens, ag.MaxHistory, ag.PromptCacheTTL)
	}
	if _, err := New(WithPromptCacheTTL("2h")); err == nil {
		t.Fatal("invalid TTL must be rejected")
	}
	if _, err := New(WithCompactionWaterlines(0.3, 0.7)); err == nil {
		t.Fatal("target >= trigger must be rejected")
	}
}

// captureProvider 记录请求并返回固定流式回复。
type captureProvider struct{ lastReq *provider.Request }

func (c *captureProvider) Name() string { return "openai" }
func (c *captureProvider) Complete(_ context.Context, req *provider.Request) (*provider.Response, error) {
	c.lastReq = req
	return &provider.Response{Message: types.Message{Role: "assistant", Message: "ok"}}, nil
}
func (c *captureProvider) Stream(_ context.Context, req *provider.Request) (provider.Stream, error) {
	c.lastReq = req
	return &fakeStream{events: []*provider.StreamEvent{
		{Type: provider.EventTextDelta, Text: "ok"},
		{Type: provider.EventUsage, Usage: &provider.Usage{PromptTokens: 100, CachedTokens: 900, CacheCreationTokens: 0, TotalTokens: 1100}},
		{Type: provider.EventDone},
	}}, nil
}
func (c *captureProvider) Embed(_ context.Context, _ *provider.EmbedRequest) (*provider.EmbedResponse, error) {
	return &provider.EmbedResponse{}, nil
}

func TestRequestCacheBreakpointsAndDynamicTail(t *testing.T) {
	ag, err := New(WithModel("gpt-4o"), WithPromptCache(true))
	if err != nil {
		t.Fatal(err)
	}
	cp := &captureProvider{}
	ag.providers.Register(cp)
	ag.Messages = []Message{
		{Role: "system", Message: "static system"},
		{Role: "user", Message: "u1"},
		{Role: "assistant", Message: "a1"},
		{Role: "system", Message: todoMarker + "\n1. [待办] x"},
		{Role: "user", Message: "u2"},
	}
	if _, err := ag.sendMessage(context.Background()); err != nil {
		t.Fatal(err)
	}
	req := cp.lastReq
	if req == nil {
		t.Fatal("provider not called")
	}
	// 前缀区只有静态 system，断点带默认 1h TTL
	if len(req.SystemBlocks) != 1 || req.SystemBlocks[0].Text != "static system" {
		t.Fatalf("system blocks = %+v, want only static prefix", req.SystemBlocks)
	}
	if req.SystemBlocks[0].CacheControl != "ephemeral" || req.SystemBlocks[0].CacheTTL != "1h" {
		t.Fatalf("prefix breakpoint = %+v, want ephemeral/1h", req.SystemBlocks[0])
	}
	// 历史 u1,a1,u2 + 动态尾注（todo 转 user 尾注）；滚动断点落在 u2（下标 2），
	// 尾注在断点之后，永不进入缓存前缀。
	if len(req.Messages) != 4 {
		t.Fatalf("messages = %+v, want 3 history + 1 tail note", req.Messages)
	}
	if req.Messages[3].Role != "user" || !strings.Contains(req.Messages[3].Message, todoMarker) {
		t.Fatalf("dynamic tail not moved after history: %+v", req.Messages[3])
	}
	if req.HistoryCacheIndex != 2 || req.CacheTTL != "1h" {
		t.Fatalf("history breakpoint = idx %d ttl %q, want 2/1h", req.HistoryCacheIndex, req.CacheTTL)
	}
	// 每轮命中率进 metrics：cache_read 900 / 总输入 (100+900) = 0.9
	snap := ag.Metrics.Snapshot()
	if snap.LastCacheHitRate < 0.89 || snap.LastCacheHitRate > 0.91 {
		t.Fatalf("last hit rate = %f, want 0.9", snap.LastCacheHitRate)
	}
	// 前缀不变时哈希变化计数为 0；改静态 system 后再发一轮应计 1 次。
	if snap.PrefixHashChanges != 0 {
		t.Fatalf("prefix changes = %d, want 0", snap.PrefixHashChanges)
	}
	ag.Messages[0].Message = "static system v2"
	if _, err := ag.sendMessage(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := ag.Metrics.Snapshot().PrefixHashChanges; got != 1 {
		t.Fatalf("prefix changes after system edit = %d, want 1", got)
	}
}

func TestRequestNoCacheByDefault(t *testing.T) {
	ag, err := New(WithModel("gpt-4o"))
	if err != nil {
		t.Fatal(err)
	}
	cp := &captureProvider{}
	ag.providers.Register(cp)
	ag.Messages = []Message{
		{Role: "system", Message: "static"},
		{Role: "user", Message: "u1"},
	}
	if _, err := ag.sendMessage(context.Background()); err != nil {
		t.Fatal(err)
	}
	if cp.lastReq.HistoryCacheIndex != -1 {
		t.Fatalf("cache disabled HistoryCacheIndex = %d, want -1", cp.lastReq.HistoryCacheIndex)
	}
	if len(cp.lastReq.SystemBlocks) == 1 && cp.lastReq.SystemBlocks[0].CacheControl != "" {
		t.Fatalf("cache disabled must not mark breakpoint: %+v", cp.lastReq.SystemBlocks[0])
	}
}

func TestTrimWithSummaryBatchWaterline(t *testing.T) {
	var summaryCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		summaryCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"阶段摘要"}}]}`)
	}))
	defer srv.Close()

	a := NewAgent()
	a.BaseUrl = srv.URL
	a.ApiKey = "test"
	a.Model = "unknown-model"
	a.MaxContextTokens = 3000 // 触发 3000，目标约 1285
	a.Messages = []Message{{Role: "system", Message: "static"}}
	for i := 0; i < 15; i++ {
		a.Messages = append(a.Messages,
			Message{Role: "user", Message: strings.Repeat("question ", 40)},
			Message{Role: "assistant", Message: strings.Repeat("answer ", 40)},
		)
	}
	before := a.estimateContextTokens()
	if before <= 3000 {
		t.Fatalf("fixture estimate %d must exceed trigger 3000", before)
	}
	if err := a.TrimWithSummary(context.Background()); err != nil {
		t.Fatal(err)
	}
	if summaryCalls.Load() == 0 {
		t.Fatal("expected summary call above trigger")
	}
	after := a.estimateContextTokens()
	if after > 1800 {
		t.Fatalf("post-compaction estimate %d not near target 1285 (before %d)", after, before)
	}
	if len(a.Messages) >= 16 {
		t.Fatalf("batch compaction kept too many messages: %d", len(a.Messages))
	}
	if a.Messages[1].Role != "system" || !strings.HasPrefix(a.Messages[1].Message, summaryMessagePrefix) {
		t.Fatalf("summary must be frozen prefix second block: %+v", a.Messages[1])
	}
	if got := a.Metrics.Snapshot().Compactions; got != 1 {
		t.Fatalf("compactions metric = %d, want 1", got)
	}
	// 压完冻结：再次调用（未涨回触发水位）不应再压缩、不应改旧消息。
	snapshot := append([]Message(nil), a.Messages...)
	calls := summaryCalls.Load()
	if err := a.TrimWithSummary(context.Background()); err != nil {
		t.Fatal(err)
	}
	if summaryCalls.Load() != calls || len(a.Messages) != len(snapshot) {
		t.Fatal("below trigger must not re-compact")
	}
	for i := range snapshot {
		if a.Messages[i].Message != snapshot[i].Message {
			t.Fatalf("message %d mutated below trigger", i)
		}
	}
}

func TestSpillDeterministicWithoutCallID(t *testing.T) {
	a := NewAgent()
	a.ScratchDir = t.TempDir()
	longOut := strings.Repeat("line content here\n", 300)
	first := a.fitAndSpillToolResult("", "run_command", longOut)
	second := a.fitAndSpillToolResult("", "run_command", longOut)
	if first != second {
		t.Fatalf("spill text not deterministic:\n%q\n%q", first, second)
	}
}
