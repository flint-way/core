package context

import "strings"

// 攒批压缩水位线默认值（占模型上下文窗口的比例）：
// 估算用量涨到触发水位才一次性压到目标水位，压完冻结前缀纯追加，
// 避免每轮小改旧消息反复打碎 Prompt Cache 前缀。
const (
	DefaultCompactTriggerRatio = 0.70
	DefaultCompactTargetRatio  = 0.30
	// UnknownModelContextWindow 未知模型的保守窗口假设（Token）。
	UnknownModelContextWindow = 32000
	// DefaultCacheTTL Prompt Cache 断点默认 TTL（1 小时，跨轮次/短暂停顿仍可命中）。
	DefaultCacheTTL = "1h"
)

// modelWindowRule 一条模型族前缀 → 上下文窗口（Token）的保守内置规则，
// 按顺序匹配，先命中先生效（具体前缀必须排在宽泛前缀之前）。
// 数值取各模型族公开窗口的保守下限：宁可早压缩，不可撑爆窗口。
type modelWindowRule struct {
	prefix string
	window int
}

var modelWindowRules = []modelWindowRule{
	{"claude", 200000},
	{"gpt-5", 272000},
	{"gpt-4.1", 1000000},
	{"gpt-4o", 128000},
	{"gpt-4-turbo", 128000},
	{"gpt-4-32k", 32768},
	{"gpt-4", 8192},
	{"gpt-3.5", 16000},
	{"chatgpt-4o", 128000},
	{"o1", 200000},
	{"o3", 200000},
	{"o4", 200000},
	{"gemini", 1000000},
	{"deepseek", 64000},
	{"qwen-max", 32000},
	{"qwen-plus", 128000},
	{"qwen-turbo", 128000},
	{"qwen-long", 128000},
	{"qwen", 32000},
	{"glm-4", 128000},
	{"glm", 32000},
	{"kimi", 128000},
	{"moonshot-v1-8k", 8000},
	{"moonshot-v1-32k", 32000},
	{"moonshot", 128000},
	{"llama-3.1", 128000},
	{"llama-3.2", 128000},
	{"llama-3.3", 128000},
	{"llama-4", 128000},
	{"llama", 8000},
	{"mistral", 128000},
	{"mixtral", 32000},
	{"grok", 128000},
	{"command", 128000},
	{"doubao", 128000},
	{"minimax", 128000},
	{"ernie", 32000},
	{"hunyuan", 32000},
	{"spark", 32000},
}

// ModelContextWindow 按模型族前缀匹配返回保守的上下文窗口（Token）。
// 模型名可带厂商前缀（"anthropic/claude-sonnet-4"），匹配前会剥离。
// known=false 表示未命中内置表，返回 UnknownModelContextWindow 保守假设，
// 宿主可用显式窗口/预算覆盖。
func ModelContextWindow(model string) (window int, known bool) {
	name := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	if name == "" {
		return UnknownModelContextWindow, false
	}
	for _, rule := range modelWindowRules {
		if strings.HasPrefix(name, rule.prefix) {
			return rule.window, true
		}
	}
	return UnknownModelContextWindow, false
}

// NormalizeWaterlineRatios 校正触发/目标水位比例：非法组合回退默认值，
// 保证 0 < target < trigger <= 1。
func NormalizeWaterlineRatios(triggerRatio, targetRatio float64) (float64, float64) {
	if triggerRatio <= 0 || triggerRatio > 1 {
		triggerRatio = DefaultCompactTriggerRatio
	}
	if targetRatio <= 0 || targetRatio >= triggerRatio {
		targetRatio = DefaultCompactTargetRatio
		if targetRatio >= triggerRatio {
			targetRatio = triggerRatio / 2
		}
	}
	return triggerRatio, targetRatio
}

// ResolveCompactionWaterlines 计算攒批压缩的触发/目标水位（Token）。
// explicitTrigger > 0 时以其为触发水位（宿主显式预算优先于动态窗口），
// 目标水位按 target/trigger 比例折算；否则按 window 的比例计算。
// window <= 0 时使用未知模型保守窗口。
func ResolveCompactionWaterlines(window, explicitTrigger int, triggerRatio, targetRatio float64) (trigger, target int) {
	triggerRatio, targetRatio = NormalizeWaterlineRatios(triggerRatio, targetRatio)
	if explicitTrigger > 0 {
		trigger = explicitTrigger
		target = int(float64(trigger) * targetRatio / triggerRatio)
	} else {
		if window <= 0 {
			window = UnknownModelContextWindow
		}
		trigger = int(float64(window) * triggerRatio)
		target = int(float64(window) * targetRatio)
	}
	if trigger < 128 {
		trigger = 128
	}
	if target < 64 {
		target = 64
	}
	if target >= trigger {
		target = trigger / 2
	}
	return trigger, target
}

// BudgetForModel 按模型窗口动态生成编译预算：MaxTokens 为触发水位，
// TargetTokens 为攒批压缩的目标水位，不再写死固定值。
func BudgetForModel(model string, triggerRatio, targetRatio float64) Budget {
	window, _ := ModelContextWindow(model)
	trigger, target := ResolveCompactionWaterlines(window, 0, triggerRatio, targetRatio)
	b := DefaultBudget()
	b.MaxTokens = trigger
	b.TargetTokens = target
	b.TriggerRatio, b.TargetRatio = NormalizeWaterlineRatios(triggerRatio, targetRatio)
	return b
}

// NormalizeCacheTTL 校正 Prompt Cache TTL：仅接受 "5m" / "1h"，
// 空值或非法值回退默认 "1h"（"5m" 与厂商默认等价，作为显式短 TTL 的表达）。
func NormalizeCacheTTL(ttl string) string {
	switch strings.TrimSpace(ttl) {
	case "5m":
		return "5m"
	case "1h":
		return "1h"
	default:
		return DefaultCacheTTL
	}
}
