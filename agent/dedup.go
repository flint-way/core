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
	mu      sync.Mutex
	counts  map[string]int
	results map[string]string
}

// noteReadOnlyCall 记录一次只读调用，返回本轮该调用的累计次数（含本次）。
func (a *Agent) noteReadOnlyCall(name, rawArgs string) int {
	key := name + "|" + canonicalArgs(rawArgs)
	a.seenMu.Lock()
	defer a.seenMu.Unlock()
	if a.seenCalls == nil {
		a.seenCalls = &seenReadOnlyCalls{counts: make(map[string]int), results: make(map[string]string)}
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
		a.seenCalls.results = make(map[string]string)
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

// rememberReadOnlyResult 保存只读调用的成功结果，供硬拦截重复调用时
// 原样回吐。ToolCache 只有 30 秒 TTL，模型一轮深度思考就过期，
// 硬拦截不能只靠缓存。
func (a *Agent) rememberReadOnlyResult(name, rawArgs, result string) {
	key := name + "|" + canonicalArgs(rawArgs)
	a.seenMu.Lock()
	defer a.seenMu.Unlock()
	if a.seenCalls == nil {
		a.seenCalls = &seenReadOnlyCalls{counts: make(map[string]int), results: make(map[string]string)}
	}
	a.seenCalls.mu.Lock()
	defer a.seenCalls.mu.Unlock()
	if a.seenCalls.results == nil {
		a.seenCalls.results = make(map[string]string)
	}
	if _, ok := a.seenCalls.results[key]; !ok && len(a.seenCalls.results) >= maxSeenReadOnlyCalls {
		return
	}
	a.seenCalls.results[key] = result
}

// recallReadOnlyResult 取本轮同名同参只读调用的已存结果。
func (a *Agent) recallReadOnlyResult(name, rawArgs string) (string, bool) {
	key := name + "|" + canonicalArgs(rawArgs)
	a.seenMu.Lock()
	defer a.seenMu.Unlock()
	if a.seenCalls == nil {
		return "", false
	}
	a.seenCalls.mu.Lock()
	defer a.seenCalls.mu.Unlock()
	r, ok := a.seenCalls.results[key]
	return r, ok
}

// hardRepeatBlockedTools 本轮内同名同参第二次起硬拦截（不执行、
// 回吐首次结果）的工具：系统巡检类结果在本轮内不会变，重复调用
// 纯属模型空转（真机：打招呼连调 4 次 sys_inspect overview）。
// 软提示（repeatHint）弱模型不听，必须确定性拦截。写操作后
// resetSeenReadOnlyCalls 清空，状态变了可重查。
var hardRepeatBlockedTools = map[string]bool{
	"sys_inspect":    true,
	"pc_system_info": true,
}

func hardRepeatBlocked(name string, times int) bool {
	return times >= 2 && hardRepeatBlockedTools[name]
}

// blockedRepeatHint 硬拦截重复调用时附在首次结果前的强提示。
func blockedRepeatHint(name string, times int) string {
	return fmt.Sprintf("【防重复·已拦截】%s 以相同参数已是本轮第 %d 次调用，系统已拦截执行，以下是首次调用的结果（本轮内不会变化）。禁止再调用 %s 或其他巡检工具，请直接基于已有信息回答用户。\n", name, times, name)
}

// duplicateBatchHint 同一轮并行发出相同只读调用、被合并为一次
// 执行时，附在重复项结果前的提示。
func duplicateBatchHint(name string) string {
	return fmt.Sprintf("【防重复·已合并】本轮重复发出的 %s 相同参数调用已合并为一次执行，以下与首次调用结果相同。不要再重复查询，请基于已有信息推进或直接收尾。\n", name)
}
