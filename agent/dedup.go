package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// 防重复工作：记录本轮已执行的只读工具调用（工具名+规范化参数）。
// ToolCache 的 TTL 只有 30 秒，模型每步思考常超过这个时长，重复读同一
// 文件/重复 grep 时缓存已过期、且命中时也不提示，模型意识不到自己在
// 重复。本记录与 TTL 无关：同一只读调用在本轮出现第二次起，结果前
// 附提示让模型基于已有信息推进；写操作执行后清空（状态已变，重读合法）。

const maxSeenReadOnlyCalls = 512

type seenReadOnlyCalls struct {
	mu     sync.Mutex
	counts map[string]int
}

// noteReadOnlyCall 记录一次只读调用，返回本轮该调用的累计次数（含本次）。
func (a *Agent) noteReadOnlyCall(name, rawArgs string) int {
	key := name + "|" + canonicalArgs(rawArgs)
	a.seenMu.Lock()
	defer a.seenMu.Unlock()
	if a.seenCalls == nil {
		a.seenCalls = &seenReadOnlyCalls{counts: make(map[string]int)}
	}
	a.seenCalls.mu.Lock()
	defer a.seenCalls.mu.Unlock()
	if _, ok := a.seenCalls.counts[key]; !ok && len(a.seenCalls.counts) >= maxSeenReadOnlyCalls {
		return 1 // 记录已满：不再追踪新调用，避免无界增长
	}
	a.seenCalls.counts[key]++
	return a.seenCalls.counts[key]
}

// resetSeenReadOnlyCalls 清空本轮只读调用记录（新一轮开始、写操作后）。
func (a *Agent) resetSeenReadOnlyCalls() {
	a.seenMu.Lock()
	defer a.seenMu.Unlock()
	if a.seenCalls != nil {
		a.seenCalls.mu.Lock()
		a.seenCalls.counts = make(map[string]int)
		a.seenCalls.mu.Unlock()
	}
}

func canonicalArgs(rawArgs string) string {
	trimmed := strings.TrimSpace(rawArgs)
	if trimmed == "" {
		trimmed = "{}"
	}
	var parsed any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
		if norm, err := json.Marshal(parsed); err == nil {
			return string(norm)
		}
	}
	return trimmed
}

// repeatHint 生成重复只读调用的提示前缀；首次调用返回空串。
func repeatHint(name string, times int) string {
	if times < 2 {
		return ""
	}
	return fmt.Sprintf("【防重复】%s 以相同参数已是本轮第 %d 次调用，结果与上次相同。不要再重复查询，请基于已有信息推进或直接收尾给出结论。\n", name, times)
}
