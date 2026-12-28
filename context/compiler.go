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
// MaxTokens 是攒批压缩触发水位，TargetTokens 是压完要落到的目标水位：
// 未超触发水位时不做 Tier2/Tier3（前缀冻结纯追加，利于 Prompt Cache），
// 一旦触发则一次性压到目标水位附近，而不是每轮小幅修剪。
type Budget struct {
	MaxTokens       int
	TargetTokens    int
	TriggerRatio    float64
	TargetRatio     float64
	PrefixReserve   int
	TailReserve     int
	ToolSpillChars  int
	KeepRecentTurns int
}

// DefaultBudget 返回生产默认预算配置（按未知模型保守窗口动态计算，
// 已知模型请用 BudgetForModel 按其窗口生成）。
func DefaultBudget() Budget {
	trigger, target := ResolveCompactionWaterlines(UnknownModelContextWindow, 0, 0, 0)
	return Budget{
		MaxTokens:       trigger,
		TargetTokens:    target,
		TriggerRatio:    DefaultCompactTriggerRatio,
		TargetRatio:     DefaultCompactTargetRatio,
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
	// CacheTTL Prompt Cache 断点 TTL（"" = 默认 "1h"；"5m" = 厂商默认短 TTL）。
	CacheTTL   string
	ScratchDir string
	Summarizer func(stdctx.Context, []types.Message) (string, error)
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
	// HistoryCacheIndex 历史滚动 Prompt Cache 断点在 Messages 中的下标，
	// -1 表示无断点。动态尾注追加在断点之后，永不进入缓存前缀。
	HistoryCacheIndex int
	Stats             CompileStats
}

// Compile 执行分层上下文编译：
// 1. 稳定前缀区（System + AGENT.md + Skills 目录 + 排序工具，带 Prompt Cache 断点）
// 2. 历史区三级渐进压缩（Tier 1 落盘 → Tier 2 折叠旧工具 → Tier 3 结构化摘要）
// 3. 动态尾注区（经验 / RAG / Milestone / Todo，独立尾注不破坏前缀缓存）
func Compile(ctx stdctx.Context, input CompileInput, budget Budget) (*CompiledContext, error) {
	def := DefaultBudget()
	if budget.MaxTokens <= 0 {
		budget.MaxTokens = def.MaxTokens
	}
	if budget.TargetTokens <= 0 || budget.TargetTokens >= budget.MaxTokens {
		// 目标水位缺省按触发水位以 target/trigger 比例折算（默认 30/70）。
		_, budget.TargetTokens = ResolveCompactionWaterlines(0, budget.MaxTokens, budget.TriggerRatio, budget.TargetRatio)
	}
	if budget.ToolSpillChars <= 0 {
		budget.ToolSpillChars = def.ToolSpillChars
	}
	if budget.KeepRecentTurns <= 0 {
		budget.KeepRecentTurns = def.KeepRecentTurns
	}
	cacheTTL := NormalizeCacheTTL(input.CacheTTL)

	// 1. 构建稳定前缀区：断点打在最后一块并带 TTL，整段前缀一次缓存。
	var prefixBlocks []provider.SystemBlock
	for _, txt := range []string{input.SystemPrompt, input.AgentMD, input.SkillsIndex} {
		if strings.TrimSpace(txt) != "" {
			prefixBlocks = append(prefixBlocks, provider.SystemBlock{Text: txt})
		}
	}
	if input.EnablePromptCache && len(prefixBlocks) > 0 {
		prefixBlocks[len(prefixBlocks)-1].CacheControl = "ephemeral"
		prefixBlocks[len(prefixBlocks)-1].CacheTTL = cacheTTL
	}

	sortedTools := make([]tool.ToolDefinition, len(input.ToolDefs))
	copy(sortedTools, input.ToolDefs)
	sort.SliceStable(sortedTools, func(i, j int) bool {
		return sortedTools[i].Name < sortedTools[j].Name
	})

	prefixHash := ComputePrefixHash(prefixBlocks, sortedTools)

	// 2. 拷贝非 system 历史消息
	history := make([]types.Message, 0, len(input.History))
	for _, m := range input.History {
		if m.Role == "system" {
			continue
		}
		history = append(history, m)
	}

	var stats CompileStats

	// Tier 1: 大工具输出落盘引用。落盘文本确定性幂等（同输入同输出，
	// 无时间戳/随机值），每次编译结果一致，不打碎已缓存前缀。
	for i := range history {
		if history[i].Role == "tool" && len([]rune(history[i].Message)) > budget.ToolSpillChars {
			spilled, err := spillToolOutput(input.ScratchDir, history[i].ToolCallID, history[i].Message, budget.ToolSpillChars)
			if err == nil && spilled != history[i].Message {
				history[i].Message = spilled
				stats.Tier1Spilled++
			}
		}
	}

	prefixTokens := estimateBlocksTokens(prefixBlocks) + estimateToolsTokens(sortedTools)
	tailText := buildTailNote(input)
	tailTokens := estimateTextTokens(tailText)
	totalTokens := prefixTokens + tailTokens + estimateMessagesTokens(history)

	// 攒批压缩：未超触发水位不做 Tier2/Tier3，历史纯追加、旧消息一字不改；
	// 超过触发水位则一次性压到目标水位附近，之后长时间不再触碰旧消息。
	if totalTokens > budget.MaxTokens {
		targetHistory := budget.TargetTokens - prefixTokens - tailTokens
		if targetHistory < 256 {
			targetHistory = 256
		}

		// Tier 2: 折叠旧轮次成功工具细节（保留最近 KeepRecentTurns 轮及报错信息）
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

		// Tier 3: 仍高于目标水位时，对足够大的最旧历史段做结构化摘要归档，
		// 切分点按目标水位反推（保留段估算 <= 目标），而非固定砍一半。
		if estimateMessagesTokens(history) > targetHistory && len(history) > 2 {
			cutoff := batchSplitIndex(history, targetHistory, budget.KeepRecentTurns)
			if cutoff > 0 && cutoff < len(history) {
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
				summaryMsg := types.Message{Role: "user", Message: summaryText}
				history = append([]types.Message{summaryMsg}, recent...)
				stats.Tier3Summarized = true
			}
		}
	}

	// 历史滚动断点：尾注追加之前计算，断点落在最后一条可缓存历史消息上，
	// 动态尾注永远在断点之后。最后一条 user 输入本身内容稳定、下一轮即
	// 成为历史，故包含在断点内一起缓存（厂商回望窗口可命中上一轮断点）。
	historyCacheIndex := -1
	if input.EnablePromptCache {
		historyCacheIndex = HistoryCacheIndex(history)
	}

	// 3. 动态尾注区（不污染 PrefixBlocks，保证前缀缓存命中）
	if tailText != "" {
		history = append(history, types.Message{Role: "user", Message: tailText})
	}

	stats.EstimatedTokens = prefixTokens + estimateMessagesTokens(history)
	return &CompiledContext{
		PrefixBlocks:      prefixBlocks,
		PrefixHash:        prefixHash,
		SortedTools:       sortedTools,
		Messages:          history,
		HistoryCacheIndex: historyCacheIndex,
		Stats:             stats,
	}, nil
}

// HistoryCacheIndex 返回历史滚动 Prompt Cache 断点应落在的消息下标：
// 最后一条可缓存消息（非 system、内容非空或带工具调用/附件）。
// 调用方须先把动态尾注排除在 msgs 之外（或在本函数结果之后追加尾注），
// 否则每轮变化的尾注会进入缓存前缀导致整段失效。无可缓存消息返回 -1。
func HistoryCacheIndex(msgs []types.Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role == "system" {
			continue
		}
		if strings.TrimSpace(m.Message) == "" && len(m.ToolCalls) == 0 && len(m.Attachments) == 0 {
			continue
		}
		return i
	}
	return -1
}

// batchSplitIndex 按目标水位反推摘要切分点：返回最小的 cutoff 使
// history[cutoff:] 估算 <= targetHistory，且切分落在 user 边界
// （避免孤儿 tool 消息），同时尽量保留最近 keepTurns 轮。
// 无需或无法切分时返回 0。
func batchSplitIndex(history []types.Message, targetHistory, keepTurns int) int {
	if len(history) <= 2 {
		return 0
	}
	// 从尾部累积，找到保留段刚好落入目标水位的最早位置。
	suffix := 0
	desired := len(history)
	for i := len(history) - 1; i >= 0; i-- {
		suffix += estimateMessagesTokens(history[i : i+1])
		if suffix > targetHistory {
			desired = i + 1
			break
		}
		desired = i
	}
	// 尽量保留最近 keepTurns 轮：目标水位允许时不切进最近轮次。
	if keepStart := recentTurnStartIndex(history, keepTurns); keepStart > 0 && desired < keepStart {
		if estimateMessagesTokens(history[keepStart:]) <= targetHistory {
			desired = keepStart
		}
	}
	if desired <= 0 {
		desired = 1
	}
	// 向后找 user 边界（保留段更小，仍满足目标水位）；找不到再向前找。
	for i := desired; i < len(history); i++ {
		if history[i].Role == "user" {
			return i
		}
	}
	for i := desired - 1; i > 0; i-- {
		if history[i].Role == "user" {
			return i
		}
	}
	if desired < len(history) && history[desired].Role != "tool" {
		return desired
	}
	return 0
}

// ComputePrefixHash 计算稳定前缀（系统块文本 + 排序后工具定义）的内容哈希，
// 供宿主/agent 观测前缀变化（变化即意味着 Prompt Cache 前缀失效）。
// 只哈希内容，不含 cache_control/TTL 等缓存元数据；工具须已按名排序，
// 工具 schema 的 map 键序由 encoding/json 确定性排序，同内容同哈希。
func ComputePrefixHash(blocks []provider.SystemBlock, tools []tool.ToolDefinition) string {
	h := sha256.New()
	for _, b := range blocks {
		h.Write([]byte(b.Text))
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
				// 无 callID 时用内容哈希命名：确定性幂等，不引入时间戳/随机值，
				// 同一输出重复落盘得到同一路径与同一提示文本。
				sum := sha256.Sum256([]byte(body))
				name = "tool_output_" + hex.EncodeToString(sum[:6])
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
