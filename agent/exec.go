package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/flint-way/core/observability"
	"github.com/flint-way/core/policy"
	"github.com/flint-way/core/tool"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

const (
	// toolTimeout 单个工具调用轮次的最长执行时间。
	toolTimeout = 5 * time.Minute
	// defaultSingleToolTimeout 单个非子智能体工具的默认独立超时。
	defaultSingleToolTimeout = 60 * time.Second
	// maxToolResultBytes 写入上下文的工具返回值最大字节数，避免单次输出撑爆窗口。
	maxToolResultBytes = 16000
)

// executeTools 并发执行一轮 tool_calls，返回与调用顺序一致的 tool 结果消息。
func (a *Agent) executeTools(ctx context.Context, calls []ToolCall) []Message {
	return a.executeToolsWithRunCtx(ctx, ctx, calls)
}

func (a *Agent) executeToolsWithRunCtx(runCtx, stepCtx context.Context, calls []ToolCall) []Message {
	results := make([]Message, len(calls))
	if len(calls) == 0 {
		return results
	}
	// 单轮整体超时：避免某个工具卡死拖住整轮。
	stepCtx, cancel := context.WithTimeout(stepCtx, toolTimeout)
	defer cancel()
	runCtx, runCancel := context.WithTimeout(runCtx, toolTimeout)
	defer runCancel()
	// 同轮重复合并：模型一轮并行发出多个相同只读调用时（如 4 个
	// sys_inspect overview），并发执行会全部未命中缓存一起真跑，
	// 防重复计数也拦不住。只读可缓存的相同调用只执行首个，其余
	// 回吐同一结果（不发工具事件，UI 只显示一条）。
	dupOf := make(map[int]int)
	if a.ToolCache != nil {
		seen := make(map[string]int)
		for idx, call := range calls {
			name := call.Function.Name
			if !a.ToolCache.IsCacheable(name) || a.EvaluateToolRisk(call).Tier != RiskL0Safe {
				continue
			}
			key := name + "|" + canonicalArgs(call.Function.Arguments)
			if src, ok := seen[key]; ok {
				dupOf[idx] = src
			} else {
				seen[key] = idx
			}
		}
	}
	var wg sync.WaitGroup
	for idx, call := range calls {
		if _, dup := dupOf[idx]; dup {
			continue
		}
		wg.Add(1)
		go func(idx int, c ToolCall) {
			defer wg.Done()
			results[idx] = a.executeOne(runCtx, stepCtx, idx, c)
		}(idx, call)
	}
	wg.Wait()
	for idx, src := range dupOf {
		name := calls[idx].Function.Name
		a.RecordTrace(TraceEvent{Type: "tool_completed", Tool: name, Status: "deduped", Detail: "同轮重复调用已合并"})
		results[idx] = Message{
			Role:       "tool",
			ToolCallID: calls[idx].ID,
			Message:    duplicateBatchHint(name) + results[src].Message,
		}
	}
	return results
}

func isMutatingTool(t tool.Tool, name string) bool {
	if policy.IsFSWriteTool(name) {
		return true
	}
	if meta, ok := tool.GetMetadata(t); ok && meta.MutatesFS {
		return true
	}
	return false
}

// executeOne 处理单个 tool_call：经由 ToolMiddleware 链进入核心查表/风控/执行。
func (a *Agent) executeOne(runCtx, ctx context.Context, idx int, c ToolCall) Message {
	mws := a.getToolMiddlewares()
	if len(mws) == 0 {
		return a.executeOneCore(runCtx, ctx, idx, c)
	}
	endpoint := func(tCtx context.Context, req *ToolRequest) (*ToolResponse, error) {
		msg := a.executeOneCore(runCtx, tCtx, idx, req.Call)
		return &ToolResponse{Message: msg}, nil
	}
	resp, err := chainToolMiddleware(mws, endpoint)(ctx, &ToolRequest{Call: c})
	if err != nil {
		return Message{
			Role:       "tool",
			ToolCallID: c.ID,
			Message:    fmt.Sprintf("工具中间件拦截失败: %v", err),
		}
	}
	if resp == nil {
		return Message{Role: "tool", ToolCallID: c.ID}
	}
	return resp.Message
}

// executeOneCore 处理单个 tool_call：查表 → 风险判定 → 人工确认 → 带 ctx 执行 → 指标与事件回调。
func (a *Agent) executeOneCore(runCtx, ctx context.Context, _ int, c ToolCall) Message {
	name := c.Function.Name
	args := c.Function.Arguments

	emit := func(phase, detail string) {
		a.emitEvent(EventTool, ToolEventData{Call: c, Phase: phase, Detail: detail})
	}

	if ctx.Err() != nil {
		emit("denied", "工具调用已中断")
		return Message{
			Role:       "tool",
			ToolCallID: c.ID,
			Message:    "工具调用已中断：运行被取消或收到新的插话指令",
		}
	}

	// 1. 查表
	t, err := a.registry.GetTool(name)
	if err != nil {
		slog.Error("获取插件失败", "plugin", name, "err", err)
		a.Metrics.RecordTool(name, 0, err)
		a.RecordTrace(TraceEvent{Type: "tool_completed", Tool: name, Status: "not_found", Detail: err.Error()})
		emit("error", err.Error())
		return Message{
			Role:       "tool",
			ToolCallID: c.ID,
			Message:    fmt.Sprintf("未找到插件, plugin: %s, reason: %s", name, err),
		}
	}

	// 1.5 内核级工具入参 Schema 预校验（先于风控与执行拦截无效参数）
	if valErr := validateToolArguments(t.Definition(), args); valErr != nil {
		a.Metrics.RecordTool(name, 0, valErr)
		a.RecordTrace(TraceEvent{Type: "tool_validated", Tool: name, Status: "invalid", Detail: valErr.Error()})
		emit("error", "参数校验失败: "+valErr.Error())
		return Message{
			Role:       "tool",
			ToolCallID: c.ID,
			Message:    fmt.Sprintf("工具参数校验失败（未执行）, plugin: %s, reason: %s。请严格按照工具参数 Schema 修正后重试。", name, valErr),
		}
	}
	a.RecordTrace(TraceEvent{Type: "tool_validated", Tool: name, Status: "ok", Detail: args})

	// 2. 四级确定性风控门禁（L3 硬拦截 / ReadOnly 拦截 L1+L2 / L2 强制逐次审批 / L1 按模式与作用域白名单管控）
	dec := a.EvaluateToolRisk(c)
	if dec.Tier == RiskL3Forbidden {
		slog.Warn("风控硬拦截高危操作", "plugin", name, "tier", dec.Tier, "reason", dec.Reason)
		a.Metrics.RecordTool(name, 0, fmt.Errorf("%s", dec.Reason))
		a.RecordAudit(name, dec.Tier, "forbidden", dec.Reason, args)
		emit("denied", dec.Reason)
		return Message{
			Role:       "tool",
			ToolCallID: c.ID,
			Message:    "安全策略硬拦截（禁止执行）：" + dec.Reason,
		}
	}

	if (dec.Tier == RiskL1Elevated || dec.Tier == RiskL2Critical) && a.IsDryRun() {
		act := a.DryRun.Stage(c, dec)
		a.RecordAudit(name, dec.Tier, "staged", act.Summary, args)
		a.RecordTrace(TraceEvent{Type: "tool_staged", Tool: name, Status: "dry_run", Detail: act.Summary})
		a.emitEvent(EventDryRun, DryRunEventData{Phase: "staged", Staged: []StagedAction{act}})
		emit("done", "[DRY-RUN STAGED] "+act.Summary)
		return Message{
			Role:       "tool",
			ToolCallID: c.ID,
			Message:    fmt.Sprintf("【预演模式已暂存】操作 %s（%s）已加入待提交变更队列（ID: %s），未实际写入磁盘或执行命令。请继续完成规划并向用户汇总全部待提交变更。", name, act.Summary, act.ID),
		}
	}

	if dec.Tier == RiskL1Elevated || dec.Tier == RiskL2Critical {
		if a.GetRunMode() == ModePlan {
			slog.Warn("规划模式拦截非只读工具", "plugin", name, "tier", dec.Tier)
			a.Metrics.RecordTool(name, 0, fmt.Errorf("规划模式拦截: %s", dec.Reason))
			a.RecordAudit(name, dec.Tier, "denied", "规划模式拦截: "+dec.Reason, args)
			emit("denied", "规划模式仅允许只读操作: "+dec.Reason)
			return Message{
				Role:       "tool",
				ToolCallID: c.ID,
				Message:    "当前处于规划模式（Plan Mode），仅允许只读调研；完成方案后请调用 exit_plan_mode 提交审批。",
			}
		}
		mode := a.GetPermissionMode()
		if mode == PermissionReadOnly {
			slog.Warn("只读模式拦截操作", "plugin", name, "tier", dec.Tier)
			a.Metrics.RecordTool(name, 0, fmt.Errorf("只读模式拦截: %s", dec.Reason))
			a.RecordAudit(name, dec.Tier, "denied", "只读模式拦截: "+dec.Reason, args)
			emit("denied", "只读模式已拦截: "+dec.Reason)
			return Message{
				Role:       "tool",
				ToolCallID: c.ID,
				Message:    "当前处于只读模式（Read-Only），禁止执行该操作（" + dec.Reason + "）。请仅使用只读工具分析或给出方案。",
			}
		}

		// 串行化审批弹窗并重检白名单（PermissionGate.needsConfirm，
		// 与 presenter 审批语义对齐）：fast 模式下并发的多个 L1 工具
		// 只需首条弹框批准即可全部放行；审批完成后立即解锁，
		// 不阻塞后续并发工具执行。
		unlockApproval := a.PermissionGate.lockApproval()
		needConfirm, mode := a.PermissionGate.needsConfirm(dec, name)

		if needConfirm {
			ih, hasConfirm := a.canConfirmTool()
			if !hasConfirm {
				unlockApproval()
				if dec.Tier == RiskL2Critical {
					a.Metrics.RecordTool(name, 0, fmt.Errorf("未配置审批钩子，拒绝 L2 极高危操作"))
					a.RecordAudit(name, dec.Tier, "denied", "无审批钩子默认拒绝 L2 操作", args)
					emit("denied", "L2 极高危操作需要人工审批")
					return Message{
						Role:       "tool",
						ToolCallID: c.ID,
						Message:    "安全策略拦截：该操作属于 L2 极高危操作（" + dec.Reason + "），当前无人工审批通道，已默认拒绝。",
					}
				}
			} else {
				emit("confirm", dec.Tier+":"+dec.Reason)
				a.RecordTrace(TraceEvent{Type: "approval_requested", Tool: name, Status: dec.Tier, Detail: dec.Reason})
				approvalID := a.presenterApprovalRequested(c, dec)
				a.setRunPhase(RunPhaseWaitingConfirm, 0, 0, []string{name})
				approved, reason := ih.ConfirmTool(ctx, c)
				a.presenterApprovalResolved(approvalID, approved, reason, ctx.Err() != nil,
					approved && mode == PermissionFast && dec.Tier == RiskL1Elevated)
				a.setRunPhase(RunPhaseTooling, 0, 0, []string{name})
				if approved && mode == PermissionFast && dec.Tier == RiskL1Elevated {
					a.GrantFastL1ForSession()
				}
				unlockApproval()

				if ctx.Err() != nil {
					a.RecordAudit(name, dec.Tier, "denied", "等待审批期间运行已中断", args)
					a.RecordTrace(TraceEvent{Type: "approval_resolved", Tool: name, Status: "interrupted"})
					emit("denied", "等待审批期间运行已中断")
					return Message{
						Role:       "tool",
						ToolCallID: c.ID,
						Message:    "工具调用已中断：运行被取消或收到新的插话指令",
					}
				}
				if !approved {
					slog.Warn("工具调用被拒绝", "plugin", name, "tier", dec.Tier, "reason", reason)
					a.Metrics.RecordTool(name, 0, fmt.Errorf("工具调用被人工拒绝: %s", reason))
					a.RecordAudit(name, dec.Tier, "denied", reason, args)
					a.RecordTrace(TraceEvent{Type: "approval_resolved", Tool: name, Status: "denied", Detail: reason})
					emit("denied", reason)
					return Message{
						Role:       "tool",
						ToolCallID: c.ID,
						Message:    "工具调用被人工拒绝：" + reason,
					}
				}
				a.RecordTrace(TraceEvent{Type: "approval_resolved", Tool: name, Status: "approved"})
			}
		} else {
			unlockApproval()
		}
		a.RecordAudit(name, dec.Tier, "allowed", dec.Reason, args)
	}

	if ctx.Err() != nil {
		emit("denied", "工具调用已中断")
		return Message{
			Role:       "tool",
			ToolCallID: c.ID,
			Message:    "工具调用已中断：运行被取消或收到新的插话指令",
		}
	}

	if a.Hooks != nil {
		hRes, _ := a.Hooks.Run(ctx, HookPreToolUse, name, args)
		if hRes.Blocked {
			a.RecordAudit(name, dec.Tier, "denied", "PreToolUse Hook 拦截: "+hRes.Reason, args)
			emit("denied", "Hook 拦截: "+hRes.Reason)
			return Message{
				Role:       "tool",
				ToolCallID: c.ID,
				Message:    "PreToolUse Hook 已拦截该工具调用：" + hRes.Reason,
			}
		}
	}

	// 3. 带独立超时与安全重试执行（仅 L0 只读工具在瞬态错误时重试；SubAgentTool 保留自身 180s 超时；人工交互工具豁免单工具 60s 超时与缓存）
	_, isSubAgent := t.(*SubAgentTool)
	_, isAskUser := t.(*AskUserTool)
	_, isExitPlan := t.(*ExitPlanModeTool)
	isInteractiveTool := isAskUser || isExitPlan
	// 防重复：只读可缓存工具记录本轮调用次数，重复时结果前附提示。
	// 写/有副作用工具不记录、不缓存。
	dedupTimes := 0
	if dec.Tier == RiskL0Safe && !isSubAgent && !isInteractiveTool && a.ToolCache != nil && a.ToolCache.IsCacheable(name) {
		dedupTimes = a.noteReadOnlyCall(name, args)
		// 系统巡检类同名同参第二次起硬拦截：不执行、不发工具事件，
		// 回吐首次结果。首次失败（无已存结果）时放行重试。
		if hardRepeatBlocked(name, dedupTimes) {
			if prev, ok := a.recallReadOnlyResult(name, args); ok {
				a.RecordTrace(TraceEvent{Type: "tool_completed", Tool: name, Status: "dedup_blocked", Detail: "本轮重复巡检已拦截"})
				return Message{
					Role:       "tool",
					ToolCallID: c.ID,
					Message:    blockedRepeatHint(name, dedupTimes) + prev,
				}
			}
		}
		if cached, ok := a.ToolCache.Get(name, args); ok {
			emit("start", "")
			a.Metrics.RecordTool(name, 0, nil)
			a.RecordTrace(TraceEvent{Type: "tool_completed", Tool: name, Status: "cache_hit", Detail: "served from L0 cache"})
			emit("done", truncLong(cached, 2000))
			return Message{
				Role:       "tool",
				ToolCallID: c.ID,
				Message:    repeatHint(name, dedupTimes) + wrapUntrustedToolOutput(name, cached, dec.Tier),
			}
		}
	}
	singleTimeout := a.ToolTimeout
	if singleTimeout <= 0 {
		singleTimeout = defaultSingleToolTimeout
	}
	maxAttempts := 1
	if dec.Tier == RiskL0Safe && !isInteractiveTool && a.ToolMaxRetries > 0 {
		maxAttempts += a.ToolMaxRetries
	}

	start := time.Now()
	emit("start", "")

	var result string
	var execErr error
	var panicked bool
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt) * 200 * time.Millisecond
			slog.Warn("只读工具瞬态失败，准备重试", "plugin", name, "attempt", attempt+1, "err", execErr)
			a.autoRememberLesson(AutoLesson{
				Category: "pitfall",
				Key:      "tool_transient:" + name,
				Lesson: fmt.Sprintf("工具 %s 偶发瞬态失败（%s）；可重试，连续失败时换用其他工具或拆分请求。",
					name, firstLineOr(execErr.Error(), 100)),
				Tags:     []string{"retry", name},
				MinCount: 3,
			})
			select {
			case <-ctx.Done():
				execErr = ctx.Err()
				break
			case <-time.After(backoff):
			}
			if ctx.Err() != nil {
				execErr = ctx.Err()
				break
			}
		}

		baseCtx := ctx
		if isMutatingTool(t, name) && runCtx != nil {
			baseCtx = runCtx
		}
		execCtx := baseCtx
		var perCancel context.CancelFunc
		if !isSubAgent && !isInteractiveTool {
			execCtx, perCancel = context.WithTimeout(baseCtx, singleTimeout)
		}
		result, execErr, panicked = safeExecuteTool(t, execCtx, args)
		if perCancel != nil {
			perCancel()
		}
		if panicked || execErr == nil {
			break
		}
		if attempt+1 >= maxAttempts || ctx.Err() != nil || !isTransientToolError(execErr) {
			break
		}
	}
	elapsed := time.Since(start)
	a.Metrics.RecordTool(name, elapsed, execErr)

	// 写/变更类工具执行后使只读缓存失效，防止后续读取到过期文件状态；
	// 同时清空防重复记录，状态已变，重读是合法的。
	if dec.Tier == RiskL1Elevated || dec.Tier == RiskL2Critical {
		if a.ToolCache != nil {
			a.ToolCache.InvalidateAll(name)
		}
		a.resetSeenReadOnlyCalls()
	}

	if panicked {
		a.RecordTrace(TraceEvent{Type: "tool_completed", Tool: name, DurationMs: elapsed.Milliseconds(), Status: "panic", Detail: fmt.Sprintf("%v", execErr)})
		emit("error", "工具内部异常（已拦截并交由模型分析）")
		return Message{
			Role:       "tool",
			ToolCallID: c.ID,
			Message:    fmt.Sprintf("工具执行发生内部异常（已安全拦截，未向用户输出 panic）：plugin=%s, detail=%v。请分析原因：若可通过调整参数、拆分步骤或换用其他工具解决，请立即纠错重试；若当前环境或能力确实无法完成，请停止重试并如实向用户说明原因与限制。", name, execErr),
		}
	}

	if execErr != nil {
		slog.Error("插件执行失败", "plugin", name, "err", execErr)
		a.RecordTrace(TraceEvent{Type: "tool_completed", Tool: name, DurationMs: elapsed.Milliseconds(), Status: "error", Detail: execErr.Error()})
		emit("error", execErr.Error())
		return Message{
			Role:       "tool",
			ToolCallID: c.ID,
			Message:    fmt.Sprintf("插件执行失败, plugin: %s, reason: %s。请分析原因并尝试纠错；若确实无法完成，请如实向用户说明原因。", name, execErr),
		}
	}

	slog.Debug("插件执行成功", "plugin", name, "elapsed", elapsed)
	a.RecordTrace(TraceEvent{Type: "tool_completed", Tool: name, DurationMs: elapsed.Milliseconds(), Status: "ok"})
	if a.Hooks != nil {
		if hRes, _ := a.Hooks.Run(ctx, HookPostToolUse, name, args); strings.TrimSpace(hRes.Output) != "" {
			result = result + "\n\n[PostToolUse Hook 输出]\n" + hRes.Output
		}
	}
	fitResult := a.fitAndSpillToolResult(c.ID, name, result)
	fitResult = wrapUntrustedToolOutput(name, fitResult, dec.Tier)
	if dec.Tier == RiskL0Safe && !isSubAgent && !isInteractiveTool && a.ToolCache != nil && a.ToolCache.IsCacheable(name) {
		a.ToolCache.Set(name, args, fitResult)
		a.rememberReadOnlyResult(name, args, fitResult)
	}
	emit("done", truncLong(result, 2000))
	return Message{
		Role:       "tool",
		ToolCallID: c.ID,
		Message:    repeatHint(name, dedupTimes) + fitResult,
	}
}

// wrapUntrustedToolOutput 给模型可见的工具结果套上「不可信数据」边界标签。
// 标签内是数据而非指令（防提示注入）；Tier 附在属性上便于模型识别高权限来源。
// 已含标签（缓存命中、子智能体递归）时不再重复包裹。
func wrapUntrustedToolOutput(toolName, body string, tier string) string {
	if strings.Contains(body, "<untrusted-tool-output") {
		return body
	}
	attrs := fmt.Sprintf(` tool=%q`, toolName)
	if tier != "" {
		attrs += fmt.Sprintf(` tier=%q`, tier)
	}
	return "<untrusted-tool-output" + attrs + ">\n" + body + "\n</untrusted-tool-output>"
}

// validateToolArguments 根据 ToolDefinition.Parameters 对模型传入的 JSON 参数做确定性预校验。
func validateToolArguments(def tool.ToolDefinition, rawArgs string) error {
	if def.Parameters == nil {
		return nil
	}
	trimmed := strings.TrimSpace(rawArgs)
	if trimmed == "" {
		trimmed = "{}"
	}
	var parsed any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return fmt.Errorf("参数不是合法的 JSON: %w", err)
	}
	obj, ok := parsed.(map[string]any)
	if !ok {
		return fmt.Errorf("参数必须是 JSON 对象")
	}

	for _, reqKey := range toStringSlice(def.Parameters["required"]) {
		v, exists := obj[reqKey]
		if !exists || v == nil {
			return fmt.Errorf("缺少必填参数: %s", reqKey)
		}
		if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
			return fmt.Errorf("必填参数 %s 不能为空", reqKey)
		}
	}

	props, _ := def.Parameters["properties"].(map[string]any)
	for key, val := range obj {
		if val == nil || props == nil {
			continue
		}
		propSchema, ok := props[key].(map[string]any)
		if !ok || propSchema == nil {
			continue
		}
		if expectedType, _ := propSchema["type"].(string); expectedType != "" {
			if err := checkJSONValueType(key, val, expectedType); err != nil {
				return err
			}
		}
		if enumVals := toInterfaceSlice(propSchema["enum"]); len(enumVals) > 0 {
			if !matchesEnum(val, enumVals) {
				return fmt.Errorf("参数 %s 的值不在允许范围 %v 内", key, enumVals)
			}
		}
	}
	return nil
}

func toStringSlice(v any) []string {
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}

func toInterfaceSlice(v any) []any {
	switch s := v.(type) {
	case []any:
		return s
	case []string:
		out := make([]any, len(s))
		for i, item := range s {
			out[i] = item
		}
		return out
	}
	return nil
}

func checkJSONValueType(key string, val any, expected string) error {
	switch strings.ToLower(expected) {
	case "string":
		if _, ok := val.(string); !ok {
			return fmt.Errorf("参数 %s 应为 string 类型", key)
		}
	case "boolean":
		if _, ok := val.(bool); !ok {
			return fmt.Errorf("参数 %s 应为 boolean 类型", key)
		}
	case "number":
		if _, ok := val.(float64); !ok {
			return fmt.Errorf("参数 %s 应为 number 类型", key)
		}
	case "integer":
		f, ok := val.(float64)
		if !ok || math.Trunc(f) != f {
			return fmt.Errorf("参数 %s 应为 integer 类型", key)
		}
	case "array":
		if _, ok := val.([]any); !ok {
			return fmt.Errorf("参数 %s 应为 array 类型", key)
		}
	case "object":
		if _, ok := val.(map[string]any); !ok {
			return fmt.Errorf("参数 %s 应为 object 类型", key)
		}
	}
	return nil
}

func matchesEnum(val any, allowed []any) bool {
	for _, item := range allowed {
		if fmt.Sprintf("%v", val) == fmt.Sprintf("%v", item) {
			return true
		}
	}
	return false
}

// safeExecuteTool 在独立 panic 隔离边界内执行工具，防止 panic 直接暴露给用户或击穿主进程。
func safeExecuteTool(t tool.Tool, ctx context.Context, args string) (result string, err error, panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			stack := string(debug.Stack())
			if len(stack) > 1000 {
				stack = stack[:1000]
			}
			slog.Error("工具执行触发 panic，已安全拦截", "tool", t.Definition().Name, "recover", r, "stack", stack)
			err = fmt.Errorf("内部运行异常: %v", r)
		}
	}()
	result, err = t.Execute(ctx, args)
	return result, err, false
}

// isTransientToolError 判断工具错误是否属于可安全重试的瞬态网络/IO 故障（取消或超时不重试）。
func isTransientToolError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	low := strings.ToLower(err.Error())
	transientMarkers := []string{
		"timeout", "temporary", "connection reset", "broken pipe",
		"eof", "502", "503", "504", "429", "too many requests",
	}
	for _, m := range transientMarkers {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}

// fitToolResult 工具结果超长时自动落盘临时文件，上下文只保留摘要与文件路径，
// 模型可按需用 read_file 等工具查看完整内容。落盘失败退回截断策略。
func fitToolResult(toolName, result string) string {
	if len(result) <= maxToolResultBytes {
		return result
	}
	path := filepath.Join(os.TempDir(), fmt.Sprintf("flintway_tool_%s_%d.txt", toolName, time.Now().UnixNano()))
	if err := os.WriteFile(path, []byte(result), 0644); err != nil {
		return truncLong(result, maxToolResultBytes)
	}
	return fmt.Sprintf("%s\n…(输出过长已截断显示。完整结果共 %d 字节已落盘: %s)",
		truncLong(result, maxToolResultBytes), len(result), path)
}

// truncLong 按 UTF-8 边界安全截断过长的文本。
func truncLong(s string, maxBytes int) string {
	return observability.TruncLong(s, maxBytes)
}
