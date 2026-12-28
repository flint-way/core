package context

import (
	stdctx "context"
	"strings"
	"testing"

	"github.com/flint-way/core/provider"
	"github.com/flint-way/core/tool"
	"github.com/flint-way/core/types"
)

func TestModelContextWindowTableAndFallback(t *testing.T) {
	cases := []struct {
		model string
		want  int
		known bool
	}{
		{"claude-sonnet-4-5", 200000, true},
		{"anthropic/claude-opus-4-1", 200000, true},
		{"gpt-4o-mini", 128000, true},
		{"gpt-4.1", 1000000, true},
		{"gemini-2.5-flash", 1000000, true},
		{"deepseek-chat", 64000, true},
		{"qwen-max", 32000, true},
		{"some-unknown-model", UnknownModelContextWindow, false},
		{"", UnknownModelContextWindow, false},
	}
	for _, c := range cases {
		got, known := ModelContextWindow(c.model)
		if got != c.want || known != c.known {
			t.Fatalf("ModelContextWindow(%q) = %d,%v want %d,%v", c.model, got, known, c.want, c.known)
		}
	}
}

func TestResolveCompactionWaterlines(t *testing.T) {
	// 动态窗口：200k * 70% / 30%
	trigger, target := ResolveCompactionWaterlines(200000, 0, 0, 0)
	if trigger != 140000 || target != 60000 {
		t.Fatalf("dynamic waterlines = %d/%d, want 140000/60000", trigger, target)
	}
	// 显式触发水位优先于窗口，目标按 30/70 折算
	trigger, target = ResolveCompactionWaterlines(200000, 10000, 0, 0)
	if trigger != 10000 || target != 4285 {
		t.Fatalf("explicit waterlines = %d/%d, want 10000/4285", trigger, target)
	}
	// 自定义比例
	trigger, target = ResolveCompactionWaterlines(100000, 0, 0.8, 0.25)
	if trigger != 80000 || target != 25000 {
		t.Fatalf("custom waterlines = %d/%d, want 80000/25000", trigger, target)
	}
	// 非法组合校正：trigger 合法保留，target >= trigger 时折算为 trigger/2
	trigger, target = ResolveCompactionWaterlines(100000, 0, 0.3, 0.9)
	if trigger != 30000 || target != 15000 {
		t.Fatalf("invalid-ratio waterlines = %d/%d, want 30000/15000", trigger, target)
	}
	// BudgetForModel 按模型窗口生成，不再写死 24k
	b := BudgetForModel("claude-sonnet-4-5", 0, 0)
	if b.MaxTokens != 140000 || b.TargetTokens != 60000 {
		t.Fatalf("BudgetForModel claude = %d/%d, want 140000/60000", b.MaxTokens, b.TargetTokens)
	}
	b = BudgetForModel("unknown-x", 0, 0)
	if b.MaxTokens != 22400 || b.TargetTokens != 9600 {
		t.Fatalf("BudgetForModel unknown = %d/%d, want 22400/9600", b.MaxTokens, b.TargetTokens)
	}
}

func TestHistoryCacheIndex(t *testing.T) {
	if got := HistoryCacheIndex(nil); got != -1 {
		t.Fatalf("empty history index = %d, want -1", got)
	}
	if got := HistoryCacheIndex([]types.Message{{Role: "system", Message: "s"}}); got != -1 {
		t.Fatalf("system-only index = %d, want -1", got)
	}
	msgs := []types.Message{
		{Role: "user", Message: "u1"},
		{Role: "assistant", ToolCalls: []types.ToolCall{{ID: "t1"}}},
		{Role: "tool", ToolCallID: "t1", Message: "out"},
		{Role: "assistant", Message: ""}, // 空消息不可缓存，跳过
	}
	if got := HistoryCacheIndex(msgs); got != 2 {
		t.Fatalf("index = %d, want 2 (last tool result)", got)
	}
	msgs = append(msgs, types.Message{Role: "user", Message: "u2"})
	if got := HistoryCacheIndex(msgs); got != 4 {
		t.Fatalf("index = %d, want 4 (final user input is stable history)", got)
	}
}

func TestCompileHistoryBreakpointExcludesTailAndTTL(t *testing.T) {
	in := CompileInput{
		SystemPrompt:      "sys",
		EnablePromptCache: true,
		History: []types.Message{
			{Role: "user", Message: "u1"},
			{Role: "assistant", Message: "a1"},
			{Role: "user", Message: "u2"},
		},
		TodoReminder: "todo-dynamic",
	}
	c, err := Compile(stdctx.Background(), in, DefaultBudget())
	if err != nil {
		t.Fatal(err)
	}
	// 尾注在断点之后：Messages = u1,a1,u2,tail，断点落在 u2（下标 2）
	if len(c.Messages) != 4 || !strings.Contains(c.Messages[3].Message, "todo-dynamic") {
		t.Fatalf("unexpected compiled messages: %+v", c.Messages)
	}
	if c.HistoryCacheIndex != 2 {
		t.Fatalf("HistoryCacheIndex = %d, want 2 (before dynamic tail)", c.HistoryCacheIndex)
	}
	if c.PrefixBlocks[0].CacheControl != "ephemeral" || c.PrefixBlocks[0].CacheTTL != "1h" {
		t.Fatalf("prefix breakpoint TTL = %+v, want ephemeral/1h default", c.PrefixBlocks[0])
	}
	in.CacheTTL = "5m"
	c, err = Compile(stdctx.Background(), in, DefaultBudget())
	if err != nil {
		t.Fatal(err)
	}
	if c.PrefixBlocks[0].CacheTTL != "5m" {
		t.Fatalf("explicit CacheTTL 5m not honored: %+v", c.PrefixBlocks[0])
	}
	in.EnablePromptCache = false
	c, err = Compile(stdctx.Background(), in, DefaultBudget())
	if err != nil {
		t.Fatal(err)
	}
	if c.HistoryCacheIndex != -1 {
		t.Fatalf("cache disabled index = %d, want -1", c.HistoryCacheIndex)
	}
}

func TestCompileBatchCompactionWaterlines(t *testing.T) {
	var history []types.Message
	for i := 0; i < 20; i++ {
		history = append(history,
			types.Message{Role: "user", Message: strings.Repeat("question context ", 20)},
			types.Message{Role: "assistant", Message: strings.Repeat("answer context ", 20)},
		)
	}
	budget := Budget{MaxTokens: 1000, ToolSpillChars: 4000, KeepRecentTurns: 2}
	// 未超触发水位：不压缩，旧消息一字不改（纯追加保缓存）
	small := CompileInput{SystemPrompt: "sys", History: history[:4]}
	c, err := Compile(stdctx.Background(), small, budget)
	if err != nil {
		t.Fatal(err)
	}
	if c.Stats.Tier2Folded != 0 || c.Stats.Tier3Summarized || len(c.Messages) != 4 {
		t.Fatalf("below trigger must not compact: stats=%+v msgs=%d", c.Stats, len(c.Messages))
	}
	// 超触发水位：一次性压到目标水位（1000*30/70≈428）附近
	big := CompileInput{
		SystemPrompt: "sys",
		History:      history,
		Summarizer: func(_ stdctx.Context, older []types.Message) (string, error) {
			return "[summary]", nil
		},
	}
	c, err = Compile(stdctx.Background(), big, budget)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Stats.Tier3Summarized {
		t.Fatalf("above trigger must batch-summarize: stats=%+v", c.Stats)
	}
	if c.Stats.EstimatedTokens > 700 {
		t.Fatalf("post-compaction estimate %d not near target 428 (trigger 1000)", c.Stats.EstimatedTokens)
	}
	if len(c.Messages) >= len(history)/2 {
		t.Fatalf("batch compaction kept too many messages: %d of %d", len(c.Messages), len(history))
	}
}

func TestTier1SpillDeterministicIdempotent(t *testing.T) {
	dir := t.TempDir()
	body := strings.Repeat("0123456789", 500)
	first, err := spillToolOutput(dir, "", body, 400)
	if err != nil {
		t.Fatal(err)
	}
	second, err := spillToolOutput(dir, "", body, 400)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("Tier1 spill not idempotent:\n%q\n%q", first, second)
	}
	// 无 callID 时文件名来自内容哈希，换目录仅目录部分不同，文件名一致
	other, err := spillToolOutput(t.TempDir(), "", body, 400)
	if err != nil {
		t.Fatal(err)
	}
	nameOf := func(s string) string {
		i := strings.Index(s, "tool_output_")
		if i < 0 {
			return ""
		}
		return s[i : i+len("tool_output_")+12]
	}
	if nameOf(first) == "" || nameOf(first) != nameOf(other) {
		t.Fatalf("spill filename not content-derived: %q vs %q", first, other)
	}
}

func TestPrefixHashDeterministicAcrossMapAndTTL(t *testing.T) {
	tools1 := []tool.ToolDefinition{{Name: "a", Parameters: map[string]any{"type": "object", "properties": map[string]any{"x": 1, "y": 2}}}}
	tools2 := []tool.ToolDefinition{{Name: "a", Parameters: map[string]any{"properties": map[string]any{"y": 2, "x": 1}, "type": "object"}}}
	b1 := []provider.SystemBlock{{Text: "sys", CacheControl: "ephemeral", CacheTTL: "1h"}}
	b2 := []provider.SystemBlock{{Text: "sys", CacheControl: "ephemeral", CacheTTL: "5m"}}
	if ComputePrefixHash(b1, tools1) != ComputePrefixHash(b2, tools2) {
		t.Fatal("prefix hash must be deterministic across map key order and cache metadata")
	}
	b3 := []provider.SystemBlock{{Text: "sys changed"}}
	if ComputePrefixHash(b1, tools1) == ComputePrefixHash(b3, tools1) {
		t.Fatal("prefix hash must change when system text changes")
	}
}
