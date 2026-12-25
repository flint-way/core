package context

import (
	stdctx "context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/flint-way/core/provider"
	"github.com/flint-way/core/tool"
	"github.com/flint-way/core/types"
)

// Budget 定义分层上下文编译器的 Token 与压缩水位线。
type Budget struct {
	MaxTokens       int
	PrefixReserve   int
	TailReserve     int
	ToolSpillChars  int
	KeepRecentTurns int
}

// DefaultBudget 返回生产默认预算配置。
func DefaultBudget() Budget {
	return Budget{
		MaxTokens:       24000,
		PrefixReserve:   4000,
		TailReserve:     2000,
		ToolSpillChars:  4000,
		KeepRecentTurns: 4,
	}
}

// CompileInput 描述待编译上下文的全部静态与动态输入。
type CompileInput struct {
	SystemPrompt      string
	AgentMD           string
	SkillsIndex       string
	ToolDefs          []tool.ToolDefinition
	History           []types.Message
	Experiences       string
	RAGSnippets       string
	MilestoneState    string
	TodoReminder      string
	EnablePromptCache bool
	ScratchDir        string
	Summarizer        func(stdctx.Context, []types.Message) (string, error)
}

// CompileStats 记录本次编译的 Token 估算与三级压缩命中统计。
type CompileStats struct {
	EstimatedTokens int  `json:"estimated_tokens"`
	Tier1Spilled    int  `json:"tier1_spilled"`
	Tier2Folded     int  `json:"tier2_folded"`
	Tier3Summarized bool `json:"tier3_summarized"`
}

// CompiledContext 表示编译后的稳定前缀、排序工具与压缩消息序列。
type CompiledContext struct {
	PrefixBlocks []provider.SystemBlock
	PrefixHash   string
	SortedTools  []tool.ToolDefinition
	Messages     []types.Message
	Stats        CompileStats
}

// Compile 执行分层上下文编译：
// 1. 稳定前缀区（System + AGENT.md + Skills 目录 + 排序工具，带 Prompt Cache 断点）
// 2. 历史区三级渐进压缩（Tier 1 落盘 → Tier 2 折叠旧工具 → Tier 3 结构化摘要）
// 3. 动态尾注区（经验 / RAG / Milestone / Todo，独立尾注不破坏前缀缓存）
func Compile(ctx stdctx.Context, input CompileInput, budget Budget) (*CompiledContext, error) {
	if budget.MaxTokens <= 0 {
		budget.MaxTokens = DefaultBudget().MaxTokens
	}
	if budget.ToolSpillChars <= 0 {
		budget.ToolSpillChars = DefaultBudget().ToolSpillChars
	}
	if budget.KeepRecentTurns <= 0 {
		budget.KeepRecentTurns = DefaultBudget().KeepRecentTurns
	}

	// 1. 构建稳定前缀区
	var prefixBlocks []provider.SystemBlock
	for _, txt := range []string{input.SystemPrompt, input.AgentMD, input.SkillsIndex} {
		if strings.TrimSpace(txt) != "" {
			prefixBlocks = append(prefixBlocks, provider.SystemBlock{Text: txt})
		}
	}
	if input.EnablePromptCache && len(prefixBlocks) > 0 {
		prefixBlocks[len(prefixBlocks)-1].CacheControl = "ephemeral"
	}

	sortedTools := make([]tool.ToolDefinition, len(input.ToolDefs))
	copy(sortedTools, input.ToolDefs)
	sort.Slice(sortedTools, func(i, j int) bool {
		return sortedTools[i].Name < sortedTools[j].Name
	})

	prefixHash := computePrefixHash(prefixBlocks, sortedTools)

	// 2. 拷贝非 system 历史消息
	history := make([]types.Message, 0, len(input.History))
	for _, m := range input.History {
		if m.Role == "system" {
			continue
		}
		history = append(history, m)
	}

	var stats CompileStats

	// Tier 1: 大工具输出落盘引用
	for i := range history {
		if history[i].Role == "tool" && len([]rune(history[i].Message)) > budget.ToolSpillChars {
			spilled, err := spillToolOutput(input.ScratchDir, history[i].ToolCallID, history[i].Message, budget.ToolSpillChars)
			if err == nil {
				history[i].Message = spilled
				stats.Tier1Spilled++
			}
		}
	}

	// 计算历史区可用 Token 预算
	prefixTokens := estimateBlocksTokens(prefixBlocks) + estimateToolsTokens(sortedTools)
	tailText := buildTailNote(input)
	tailTokens := estimateTextTokens(tailText)
	historyBudget := budget.MaxTokens - prefixTokens - tailTokens
	if historyBudget < 512 {
		historyBudget = 512
	}

	// Tier 2: 超预算时折叠旧轮次成功只读/常规工具细节（保留最近 KeepRecentTurns 轮及报错信息）
	if estimateMessagesTokens(history) > historyBudget {
		cutoff := recentTurnStartIndex(history, budget.KeepRecentTurns)
		for i := 0; i < cutoff; i++ {
			if history[i].Role == "tool" && !looksLikeToolError(history[i].Message) {
				summary := foldToolOutput(history[i].ToolCallID, history[i].Message)
				if len(summary) < len(history[i].Message) {
					history[i].Message = summary
					stats.Tier2Folded++
				}
			}
		}
	}

	// Tier 3: 仍超预算时对最旧历史段做结构化摘要归档
	if estimateMessagesTokens(history) > historyBudget && len(history) > 2 {
		cutoff := recentTurnStartIndex(history, budget.KeepRecentTurns)
		if cutoff <= 0 || cutoff >= len(history) {
			cutoff = len(history) / 2
		}
		if cutoff > 0 {
			older := history[:cutoff]
			recent := history[cutoff:]
			var summaryText string
			if input.Summarizer != nil {
				if s, err := input.Summarizer(ctx, older); err == nil && strings.TrimSpace(s) != "" {
					summaryText = s
				}
			}
			if summaryText == "" {
				summaryText = deterministicStructuredSummary(older)
			}
			summaryMsg := types.Message{
				Role:    "user",
				Message: summaryText,
			}
			history = append([]types.Message{summaryMsg}, recent...)
			stats.Tier3Summarized = true
		}
	}

	// 3. 动态尾注区（不污染 PrefixBlocks，保证前缀缓存命中）
	if tailText != "" {
		history = append(history, types.Message{
			Role:    "user",
			Message: tailText,
		})
	}

	stats.EstimatedTokens = prefixTokens + estimateMessagesTokens(history)
	return &CompiledContext{
		PrefixBlocks: prefixBlocks,
		PrefixHash:   prefixHash,
		SortedTools:  sortedTools,
		Messages:     history,
		Stats:        stats,
	}, nil
}

func computePrefixHash(blocks []provider.SystemBlock, tools []tool.ToolDefinition) string {
	h := sha256.New()
	for _, b := range blocks {
		h.Write([]byte(b.Text))
		h.Write([]byte{0})
		h.Write([]byte(b.CacheControl))
		h.Write([]byte{0})
	}
	if tb, err := json.Marshal(tools); err == nil {
		h.Write(tb)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func spillToolOutput(scratchDir, callID, body string, maxChars int) (string, error) {
	runes := []rune(body)
	headLen := maxChars / 4
	if headLen < 120 {
		headLen = 120
	}
	tailLen := headLen
	if headLen+tailLen >= len(runes) {
		return body, nil
	}
	head := string(runes[:headLen])
	tail := string(runes[len(runes)-tailLen:])

	var fileHint string
	if strings.TrimSpace(scratchDir) != "" {
		if err := os.MkdirAll(scratchDir, 0o755); err == nil {
			name := strings.ReplaceAll(callID, "/", "_")
			if name == "" {
				name = "tool_output"
			}
			fullPath := filepath.Join(scratchDir, name+".txt")
			if writeErr := os.WriteFile(fullPath, []byte(body), 0o600); writeErr == nil {
				fileHint = fmt.Sprintf("完整输出已落盘: %s\n", fullPath)
			}
		}
	}
	return fmt.Sprintf("[Tier1 落盘摘要 | 原长 %d 字符]\n%s--- 头部 ---\n%s\n--- 尾部 ---\n%s", len(runes), fileHint, head, tail), nil
}

func recentTurnStartIndex(msgs []types.Message, keepTurns int) int {
	turns := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			turns++
			if turns >= keepTurns {
				return i
			}
		}
	}
	return 0
}

func looksLikeToolError(body string) bool {
	lower := strings.ToLower(body)
	return strings.Contains(lower, "error") || strings.Contains(lower, "failed") || strings.Contains(body, "失败")
}

func foldToolOutput(callID, body string) string {
	firstLine := strings.TrimSpace(strings.SplitN(body, "\n", 2)[0])
	runes := []rune(firstLine)
	if len(runes) > 80 {
		firstLine = string(runes[:80]) + "..."
	}
	return fmt.Sprintf("[Tier2 已折叠工具输出 id=%s 原长=%d 字符] %s", callID, len([]rune(body)), firstLine)
}

func deterministicStructuredSummary(msgs []types.Message) string {
	var users, tools []string
	for _, m := range msgs {
		switch m.Role {
		case "user":
			if s := firstRunes(strings.TrimSpace(m.Message), 80); s != "" {
				users = append(users, s)
			}
		case "assistant":
			for _, tc := range m.ToolCalls {
				tools = append(tools, tc.Function.Name)
			}
		}
	}
	return fmt.Sprintf("[Tier3 结构化历史摘要]\n- 已完成目标/请求: %s\n- 调用工具轨迹(%d次): %s\n- 待续事项: 请结合最近轮次继续执行当前目标。",
		strings.Join(users, " | "), len(tools), strings.Join(tools, ", "))
}

func buildTailNote(input CompileInput) string {
	var parts []string
	if s := strings.TrimSpace(input.Experiences); s != "" {
		parts = append(parts, "[经验召回]\n"+s)
	}
	if s := strings.TrimSpace(input.RAGSnippets); s != "" {
		parts = append(parts, "[知识库检索]\n"+s)
	}
	if s := strings.TrimSpace(input.MilestoneState); s != "" {
		parts = append(parts, "[当前阶段]\n"+s)
	}
	if s := strings.TrimSpace(input.TodoReminder); s != "" {
		parts = append(parts, "[待办提醒]\n"+s)
	}
	return strings.Join(parts, "\n\n")
}

func firstRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}

func estimateTextTokens(s string) int {
	if s == "" {
		return 0
	}
	return len([]byte(s))/3 + 1
}

func estimateBlocksTokens(blocks []provider.SystemBlock) int {
	total := 0
	for _, b := range blocks {
		total += estimateTextTokens(b.Text)
	}
	return total
}

func estimateToolsTokens(tools []tool.ToolDefinition) int {
	if len(tools) == 0 {
		return 0
	}
	b, _ := json.Marshal(tools)
	return len(b)/3 + 1
}

func estimateMessagesTokens(msgs []types.Message) int {
	total := 0
	for _, m := range msgs {
		total += estimateTextTokens(m.Message) + estimateTextTokens(m.Reasoning) + 8
	}
	return total
}
