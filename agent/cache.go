package agent

import (
	"strings"

	ctxcompile "github.com/flint-way/core/context"
	"github.com/flint-way/core/provider"
	"github.com/flint-way/core/tool"
)

// 本文件是真实请求路径的缓存/压缩共享原语层：水位线、窗口、断点下标、
// 前缀哈希全部委托 context 编译器包的同一套实现，compiler 与 agent
// 主路径共用一份逻辑，不再两套漂移。compiler 本体是无状态快照变换
// （供宿主离线编译），agent 主路径是状态化会话（持久化/检查点/钩子），
// 故不把 Compile 整包塞进主循环，只共享其纯函数原语。

// effectivePromptCacheTTL 返回生效的 Prompt Cache TTL（默认 1h）。
func (a *Agent) effectivePromptCacheTTL() string {
	return ctxcompile.NormalizeCacheTTL(a.PromptCacheTTL)
}

// modelContextWindow 返回当前模型的上下文窗口：显式覆盖优先，
// 其次内置模型族表，未知模型回退保守假设。
func (a *Agent) modelContextWindow() int {
	if a.ModelContextWindow > 0 {
		return a.ModelContextWindow
	}
	window, _ := ctxcompile.ModelContextWindow(a.Model)
	return window
}

// compactionWaterlines 返回攒批压缩触发/目标水位（Token）。
// 显式 MaxContextTokens 优先于按模型窗口动态计算；水位比例可配置。
func (a *Agent) compactionWaterlines() (trigger, target int) {
	return ctxcompile.ResolveCompactionWaterlines(
		a.modelContextWindow(), a.MaxContextTokens,
		a.CompactTriggerRatio, a.CompactTargetRatio)
}

// estimateContextTokens 校准后的上下文 Token 估算（usage 反馈缩放）。
func (a *Agent) estimateContextTokens() int {
	est := estimateMessagesTokens(a.Messages)
	if a.tokenEstimateScale > 0 {
		est = int(float64(est) * a.tokenEstimateScale)
	}
	return est
}

// calibrateTokenEstimate 用一轮真实 usage 反馈校准字节估算系数（EMA 平滑，
// 钳制在 [0.5, 2.5] 防异常 usage 把水位判断带偏）。
func (a *Agent) calibrateTokenEstimate(usage Usage) {
	actual := usage.TotalInputTokens()
	est := a.lastRequestEstimate
	if actual <= 0 || est <= 0 {
		return
	}
	ratio := float64(actual) / float64(est)
	if ratio < 0.5 {
		ratio = 0.5
	}
	if ratio > 2.5 {
		ratio = 2.5
	}
	if a.tokenEstimateScale <= 0 {
		a.tokenEstimateScale = ratio
	} else {
		a.tokenEstimateScale = a.tokenEstimateScale*0.7 + ratio*0.3
	}
}

// isFrozenPrefixSystem 判断 system 消息是否属于冻结前缀区：
// Messages[0] 静态系统提示与压缩摘要（摘要只在攒批压缩时变化）。
// 其余 system 消息（经验/RAG/待办/钩子/纠偏/步数提醒等）都是动态尾注，
// 请求构造时移到历史之后，永不进入缓存前缀。
func isFrozenPrefixSystem(index int, m Message) bool {
	if m.Role != "system" {
		return false
	}
	return index == 0 || strings.HasPrefix(m.Message, summaryMessagePrefix)
}

// historyCacheIndex 计算历史滚动断点下标（委托 compiler 共享实现）。
// msgs 须为不含动态尾注的历史段；最后一条 user 输入内容稳定、下一轮
// 即成为历史，故包含在断点内（厂商回望窗口可命中上一轮断点位置）。
func historyCacheIndex(msgs []Message) int {
	return ctxcompile.HistoryCacheIndex(msgs)
}

// recordPrefixHash 计算并记录稳定前缀哈希，变化时返回 true。
func (a *Agent) recordPrefixHash(blocks []provider.SystemBlock, tools []tool.ToolDefinition) bool {
	if a.Metrics == nil {
		return false
	}
	return a.Metrics.RecordPrefixHash(ctxcompile.ComputePrefixHash(blocks, tools))
}

// batchSplitIndex 按目标水位反推摘要切分点：保留段（system 前缀 +
// 摘要占位 + Messages[outIdx:]）估算尽量落到 target 以下，
// 切分落在 user/assistant 边界以避免孤儿 tool 消息。
// 同时满足条数硬上限时保留段条数不超过 targetCount（>0 时）。
// 无法切分（无可摘要段）返回 -1。
func (a *Agent) batchSplitIndex(target, targetCount int) int {
	msgs := a.Messages
	n := len(msgs)
	if n <= 2 {
		return -1
	}
	// 前缀固定开销：冻结 system + 摘要占位（约 200 Token）。
	fixed := 200
	for i, m := range msgs {
		if isFrozenPrefixSystem(i, m) {
			fixed += estimateMessagesTokens(msgs[i : i+1])
		}
	}
	budget := target - fixed
	if budget < 128 {
		budget = 128
	}
	// 从尾部累积，找到保留段刚好落入目标水位的最早位置。
	suffix := 0
	desired := n
	for i := n - 1; i >= 1; i-- {
		suffix += estimateMessagesTokens(msgs[i : i+1])
		if suffix > budget {
			desired = i + 1
			break
		}
		desired = i
	}
	if targetCount > 0 && n-desired > targetCount {
		desired = n - targetCount
	}
	if desired < 2 {
		desired = 2
	}
	if desired >= n {
		desired = n - 1
	}
	// 向后找 user/assistant 边界（保留更少，仍满足目标）；找不到向前找。
	for i := desired; i < n; i++ {
		if msgs[i].Role == "user" || msgs[i].Role == "assistant" {
			return i
		}
	}
	for i := desired - 1; i >= 2; i-- {
		if msgs[i].Role == "user" || msgs[i].Role == "assistant" {
			return i
		}
	}
	return -1
}

// compactionTargetCount 条数硬上限对应的攒批目标保留条数（0 = 无条数上限）。
func (a *Agent) compactionTargetCount() int {
	if a.MaxHistory <= 0 {
		return 0
	}
	triggerRatio, targetRatio := ctxcompile.NormalizeWaterlineRatios(a.CompactTriggerRatio, a.CompactTargetRatio)
	target := int(float64(a.MaxHistory) * targetRatio / triggerRatio)
	if target < 4 {
		target = 4
	}
	if target >= a.MaxHistory {
		target = a.MaxHistory - 1
	}
	if target < 2 {
		target = 2
	}
	return target
}
