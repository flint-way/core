package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sort"
	"strings"
	"time"
)

// trimMessage 无摘要的兜底修剪：与 TrimWithSummary 共用攒批切分点，
// 一次性修剪到目标水位/目标条数，而非只砍到上限边缘每轮重复修剪。
func (a *Agent) trimMessage() {
	trigger, target := a.compactionWaterlines()
	overHistory := a.MaxHistory > 0 && len(a.Messages) > a.MaxHistory
	if !overHistory && a.estimateContextTokens() <= trigger {
		return
	}
	outIdx := a.batchSplitIndex(target, a.compactionTargetCount())
	if outIdx <= 1 || outIdx >= len(a.Messages) {
		return
	}
	a.Messages = append([]Message{a.Messages[0]}, a.Messages[outIdx:]...)
}

// 同一 Agent 上的 Run/RunStream/SwitchSession 串行执行，避免并发请求互相踩 Messages。
func (a *Agent) Run(ctx context.Context, input string) (string, error) {
	return a.RunWithAttachments(ctx, input, nil)
}

// RunWithAttachments 带附件的非流式运行入口。
func (a *Agent) RunWithAttachments(ctx context.Context, input string, attachments []Attachment) (string, error) {
	return a.executeRunWithMiddleware(ctx, input, attachments, nil)
}

// RunStream 同 Run，但会把模型增量文本回调给 onChunk，供前端打字机显示。
func (a *Agent) RunStream(ctx context.Context, input string, onChunk func(string)) (string, error) {
	return a.RunStreamWithAttachments(ctx, input, nil, onChunk)
}

// RunStreamWithAttachments 带附件的流式运行入口（线程安全）。
func (a *Agent) RunStreamWithAttachments(ctx context.Context, input string, attachments []Attachment, onChunk func(string)) (string, error) {
	return a.executeRunWithMiddleware(ctx, input, attachments, onChunk)
}

func (a *Agent) executeRunWithMiddleware(ctx context.Context, input string, attachments []Attachment, onChunk func(string)) (string, error) {
	endpoint := func(runCtx context.Context, req *RunRequest) (*RunResult, error) {
		a.runMu.Lock()
		defer a.runMu.Unlock()
		a.prepareRunContext(runCtx, req.Input)
		out, err := a.runLoopCore(runCtx, req.Input, req.Attachments, req.OnChunk)
		return &RunResult{Output: out}, err
	}
	mws := a.getRunMiddlewares()
	if len(mws) == 0 {
		res, err := endpoint(ctx, &RunRequest{Input: input, Attachments: attachments, OnChunk: onChunk})
		return res.Output, err
	}
	res, err := chainRunMiddleware(mws, endpoint)(ctx, &RunRequest{
		Input:       input,
		Attachments: attachments,
		OnChunk:     onChunk,
	})
	if res == nil {
		return "", err
	}
	return res.Output, err
}

// RunWithMemory 带记忆的运行（Run 的别名，保持兼容）
func (a *Agent) RunWithMemory(ctx context.Context, input string) (string, error) {
	return a.Run(ctx, input)
}

func (a *Agent) prepareRunContext(ctx context.Context, input string) {
	if a.Cost != nil {
		a.Cost.ResetRun()
	}
	if err := a.TrimWithSummary(ctx); err != nil {
		slog.Warn("摘要修剪失败，回退普通修剪", "err", err)
		a.trimMessage()
	}
	if a.EnableExperience && a.ExperienceStore != nil {
		a.InjectExperiences(input)
	}
	a.ragMu.RLock()
	ragEnabled := a.EnableRAG && a.AutoInjectRAG
	a.ragMu.RUnlock()
	if ragEnabled {
		a.RetrieveAndInject(ctx, input)
	}
	// 每轮推理前注入当前待办清单（与历史前缀解耦：尾部 upsert，利于 Prompt Cache）
	a.InjectTodoReminder()
	if a.Hooks != nil {
		if res, err := a.Hooks.Run(ctx, HookSessionStart, "session", ""); err == nil && strings.TrimSpace(res.Output) != "" {
			a.Messages = append(a.Messages, Message{
				Role:    "system",
				Message: "[SessionStart Hook]\n" + res.Output,
			})
		}
	}
}

func (a *Agent) runLoopCore(ctx context.Context, input string, attachments []Attachment, onChunk func(string)) (finalOut string, finalErr error) {
	runStart := time.Now()
	a.resetSeenReadOnlyCalls()
	runCtx, finishRun := a.beginRun(ctx)
	defer finishRun()
	a.presenterTurnStarted(input)

	stopReason := "completed"
	defer func() {
		status := "ok"
		detail := ""
		if finalErr != nil {
			status = "error"
			detail = finalErr.Error()
			if IsInterrupted(finalErr) {
				stopReason = "interrupted"
			} else if stopReason == "completed" {
				stopReason = "error"
			}
		}
		a.RecordTrace(TraceEvent{
			Type:       "run_finished",
			DurationMs: time.Since(runStart).Milliseconds(),
			Status:     status,
			Detail:     detail,
			StopReason: stopReason,
		})
		// Stop 钩子：本轮 Run 结束（含中断/错误）后触发；stdout 记入日志，不改变已产出的结果
		if a.Hooks != nil {
			payload := fmt.Sprintf(`{"stop_reason":%q,"status":%q,"detail":%q}`, stopReason, status, detail)
			if res, herr := a.Hooks.Run(context.Background(), HookStop, "stop", payload); herr != nil {
				slog.Warn("Stop Hook 执行失败", "err", herr)
			} else if strings.TrimSpace(res.Output) != "" {
				slog.Info("Stop Hook 输出", "output", truncate(res.Output, 500))
			}
		}
	}()

	// presenter 轮次收口：注册在 queue_deferred 出口检查之前，
	// 故在其之后执行——deferred 标记先入投影，快照再冻结落盘。
	defer a.presenterTurnFinished(input, &finalOut, &finalErr, &stopReason)

	// 出口队列检查：无论从哪个出口结束（模型错误、步数/时长/
	// 死循环软着陆、中断、token/美元预算、panic 恢复、正常完成
	// 时的竞态入队），只要队列里还剩未消费的排队输入（尤其
	// followup），就随 queue_deferred 事件回吐全部剩余项，
	// 绝不静默丢弃。项仍留在队列里，上层可在 run_state 变
	// idle 后自动开下一轮续跑。注册顺序保证本 defer 在 panic
	// 恢复之后、run_finished 记录之前执行。
	defer func() {
		items := a.ListQueuedInputs()
		if len(items) == 0 {
			return
		}
		reason := stopReason
		errText := ""
		if finalErr != nil {
			errText = finalErr.Error()
			if IsInterrupted(finalErr) {
				reason = "interrupted"
			} else {
				reason = "model_error"
				var me *ModelError
				if !errors.As(finalErr, &me) {
					reason = "error"
				}
			}
		}
		a.emitEvent(EventQueueDeferred, QueueDeferredEventData{
			RunID:  a.GetRunStatus().RunID,
			Reason: reason,
			Error:  errText,
			Items:  items,
		})
		a.RecordTrace(TraceEvent{
			Type:   "queue_deferred",
			Status: reason,
			Detail: fmt.Sprintf("queued=%d", len(items)),
		})
	}()

	defer func() {
		if r := recover(); r != nil {
			stack := string(debug.Stack())
			if len(stack) > 1200 {
				stack = stack[:1200]
			}
			slog.Error("Agent 主循环捕获 panic，已拦截并交由模型诊断", "recover", r, "stack", stack)
			if runCtx.Err() != nil {
				stopReason = "interrupted"
				finalOut = ""
				finalErr = a.wrapInterruptError(runCtx.Err())
				return
			}
			stopReason = "panic_recovered"
			diagOut := a.recoverWithModelDiagnosis(runCtx, fmt.Sprintf("%v", r), onChunk)
			finalOut = diagOut
			finalErr = nil
		}
	}()

	userContent := input
	if a.EnableFileMentions {
		userContent = ExpandFileMentions(a.WorkDir, input)
	}
	if a.Checkpoints != nil {
		a.saveCheckpointLocked(fmt.Sprintf("auto:turn-%d", countUserTurns(a.Messages)+1), true)
	}
	a.Messages = append(a.Messages, Message{
		Role:        "user",
		Message:     userContent,
		Attachments: attachments,
	})
	_ = a.saveMessages()
	// 记录用户任务原文（供 ReplayTrace 提取；Detail 经 sanitizeTraceDetail 脱敏 + 截断）
	a.RecordTrace(TraceEvent{Type: "user_prompt", Status: "ok", Detail: input})
	// UserPromptSubmit 钩子：在用户消息落盘后、首次推理前触发；stdout 作为额外上下文注入 system 消息
	if a.Hooks != nil {
		if res, herr := a.Hooks.Run(runCtx, HookUserPromptSubmit, "prompt", userContent); herr == nil && strings.TrimSpace(res.Output) != "" {
			a.Messages = append(a.Messages, Message{
				Role:    "system",
				Message: "[UserPromptSubmit Hook]\n" + res.Output,
			})
			_ = a.saveMessages()
		}
	}

	injectOne := func(q QueuedInput) {
		qMsg := q.Message
		if a.EnableFileMentions {
			qMsg = ExpandFileMentions(a.WorkDir, qMsg)
		}
		a.Messages = append(a.Messages, Message{
			Role:        "user",
			Message:     qMsg,
			Attachments: q.Attachments,
		})
		a.emitEvent(EventInputInjected, q)
		_ = a.saveMessages()
	}

	injectByModes := func(modes ...InputMode) int {
		queued := a.drainQueuedByModes(modes...)
		for _, q := range queued {
			injectOne(q)
		}
		return len(queued)
	}

	var full strings.Builder
	maxSteps := int(a.MaxStep)
	unlimited := maxSteps <= 0
	if unlimited {
		maxSteps = 0
	}
	initialMaxSteps := maxSteps
	lastFP := ""
	repeatCount := 0
	var recentFPs []string
	consecutiveErrRounds := 0
	doomStrikes := 0
	const maxDoomStrikes = 3
	nearLimitWarned := false
	durationExceeded := false
	doomLoopExceeded := false
	actualSteps := 0
	extendBudget := func(delta int) {
		if unlimited || delta <= 0 {
			return
		}
		maxSteps += delta
	}
	// followUpBudget 排队 followup 是用户排的新一轮任务，给它
	// 一整轮步数预算而不是 1 步（1 步连工具调用+作答都走不完，
	// 会立刻再次软着陆把 followup 变相丢弃）。
	followUpBudget := func() int {
		if initialMaxSteps > 0 {
			return initialMaxSteps
		}
		return 1
	}
	// resetTurnState 软着陆后续跑新一轮（followup/抢占/插话在
	// 软着陆期间到达）前重置本轮状态：步数与时长预算按新一轮
	// 重新计，死循环计数清零。token/美元预算是会话级累计，
	// 不重置。full 输出累积保留（与 followup 正常续跑一致）。
	resetTurnState := func() {
		runStart = time.Now()
		a.resetSeenReadOnlyCalls()
		if !unlimited {
			maxSteps = initialMaxSteps
		}
		lastFP = ""
		repeatCount = 0
		recentFPs = nil
		consecutiveErrRounds = 0
		doomStrikes = 0
		nearLimitWarned = false
		durationExceeded = false
		doomLoopExceeded = false
		actualSteps = 0
		stopReason = "completed"
	}

	// nextTurn 是软着陆后续跑的回跳点：步数耗尽/死循环/超时
	// 软着陆完成（或被抢占/插话打断）后，若队列里还有
	// followup 或抢占/插话项，注入后跳回主循环按新一轮续跑，
	// 而不是结束 Run 把排队消息丢在队列里。
nextTurn:
	for i := 0; unlimited || i < maxSteps; i++ {
		if runCtx.Err() != nil {
			stopReason = "interrupted"
			return "", a.wrapInterruptError(runCtx.Err())
		}
		if a.MaxRunDuration > 0 && time.Since(runStart) >= a.MaxRunDuration {
			durationExceeded = true
			break
		}
		actualSteps = i + 1
		if a.TokenBudget > 0 && a.tokensUsed >= a.TokenBudget {
			stopReason = "token_budget_exceeded"
			// 预算耗尽前先把当前思考现场保存成检查点（带 trunc 标签，便于 /ckpt list 识别并续跑）
			snap := a.saveCheckpointLocked(fmt.Sprintf("auto:token-trunc:turn-%d-step-%d", countUserTurns(a.Messages), i), true)
			a.RecordTrace(TraceEvent{
				Type:   "token_budget_snapshot",
				Step:   i,
				Status: "saved",
				Detail: fmt.Sprintf("checkpoint=%s tokens=%d/%d", snap.ID, a.tokensUsed, a.TokenBudget),
				Tokens: int(a.tokensUsed),
			})
			a.emitEvent(EventCost, map[string]interface{}{
				"phase":       "token_budget_exceeded",
				"checkpoint":  snap.ID,
				"tokens_used": a.tokensUsed,
				"budget":      a.TokenBudget,
			})
			return "", fmt.Errorf("会话 token 预算已用尽（预算 %d，已用 %d，思考快照已保存为检查点 %s，可调大 TOKEN_BUDGET 后 /ckpt restore 续跑），请调大 TOKEN_BUDGET 或精简上下文", a.TokenBudget, a.tokensUsed, snap.ID)
		}

		// 若步前已有 preempt、steer 或 inject 消息，先注入上下文再发起推理
		injectedThisStep := 0
		if preempted, cleared := a.consumePreemptPending(); preempted {
			queued := a.drainQueuedByModes(InputModePreempt, InputModeSteer, InputModeInject)
			for _, q := range queued {
				injectOne(q)
			}
			injectedThisStep = len(queued)
			a.emitPreempt(i+1, queued, false, cleared)
			extendBudget(len(queued))
		} else if a.consumeSteerPending() {
			n := injectByModes(InputModeSteer, InputModeInject)
			injectedThisStep = n
			extendBudget(n)
		} else if n := injectByModes(InputModePreempt, InputModeSteer, InputModeInject); n > 0 {
			injectedThisStep = n
			extendBudget(n)
		}

		// 循环内攒批压缩：单轮长工具链涨过触发水位（默认窗口 70%）时
		// 一次性压到目标水位；未触发时旧消息一字不改，保 Prompt Cache 前缀。
		if trigger, _ := a.compactionWaterlines(); a.estimateContextTokens() > trigger {
			beforeMsgs := len(a.Messages)
			if err := a.TrimWithSummary(runCtx); err != nil {
				slog.Warn("循环内摘要压缩失败，回退普通修剪", "err", err)
				a.trimMessage()
			}
			a.RecordTrace(TraceEvent{
				Type:   "context_trimmed",
				Step:   i + 1,
				Detail: fmt.Sprintf("messages: %d -> %d", beforeMsgs, len(a.Messages)),
			})
			_ = a.saveMessages()
		}

		if !unlimited && maxSteps >= 4 && i == maxSteps-2 && !nearLimitWarned {
			nearLimitWarned = true
			a.Messages = append(a.Messages, Message{
				Role:    "system",
				Message: "【步数提醒】剩余可执行步数不多，请停止非必要的重复探索，尽快收敛并汇总当前结果。",
			})
		}

		a.setRunPhase(RunPhaseThinking, i+1, maxSteps, nil)
		stepCtx, finishStep := a.beginStep(runCtx)
		stepStreamed := false
		llmStart := time.Now()
		onStepChunk := func(chunk string) {
			stepStreamed = true
			full.WriteString(chunk)
			if onChunk != nil {
				onChunk(chunk)
			}
		}
		// 简单对话直答：问候/致谢/身份询问等首步禁用工具，模型
		// 拿不到工具定义就不会先 sys_inspect 巡检一圈再回你好，
		// 一步出结果。步前有插话注入时输入已不是纯问候，恢复工具；
		// 后续 followup 轮次（i>0）同样恢复。
		var reply *Message
		var err error
		if i == 0 && injectedThisStep == 0 && len(attachments) == 0 && IsDirectAnswerInput(input) {
			reply, err = a.sendMessageStreamNoTools(stepCtx, onStepChunk)
		} else {
			reply, err = a.sendMessageStream(stepCtx, onStepChunk)
		}
		finishStep()
		llmStatus := "ok"
		llmDetail := ""
		if err != nil {
			llmStatus = "error"
			llmDetail = err.Error()
		} else if reply != nil && len(reply.ToolCalls) > 0 {
			llmDetail = fmt.Sprintf("tool_calls=%d", len(reply.ToolCalls))
		}
		a.RecordTrace(TraceEvent{
			Type:       "model_called",
			Step:       i + 1,
			Model:      a.Model,
			DurationMs: time.Since(llmStart).Milliseconds(),
			Status:     llmStatus,
			Detail:     llmDetail,
		})
		if err == nil && reply != nil && strings.TrimSpace(reply.Reasoning) != "" {
			a.RecordTrace(TraceEvent{
				Type:       "reasoning",
				Step:       i + 1,
				Model:      a.Model,
				DurationMs: time.Since(llmStart).Milliseconds(),
				Status:     "ok",
				Detail:     reply.Reasoning,
			})
		}

		if err != nil {
			// 0. 主人模式/立即抢占（Preempt）：取消当前流、按策略丢弃半截回复并立即转向新指示重答
			if preempted, cleared := a.consumePreemptPending(); preempted && runCtx.Err() == nil {
				policy := a.GetMasterModePolicy()
				if policy.DiscardPartial {
					full.Reset()
				} else if reply != nil && (strings.TrimSpace(reply.Message) != "" || strings.TrimSpace(reply.Reasoning) != "") {
					partial := *reply
					partial.ToolCalls = nil
					if strings.TrimSpace(partial.Message) != "" {
						partial.Message += "\n[已打断]"
					}
					a.Messages = append(a.Messages, partial)
					_ = a.saveMessages()
				}
				queued := a.drainQueuedByModes(InputModePreempt, InputModeSteer, InputModeInject)
				for _, q := range queued {
					injectOne(q)
				}
				a.emitPreempt(i+1, queued, policy.DiscardPartial, cleared)
				if len(queued) == 0 {
					extendBudget(1)
				} else {
					extendBudget(len(queued))
				}
				repeatCount = 0
				lastFP = ""
				recentFPs = nil
				consecutiveErrRounds = 0
				doomStrikes = 0
				if !policy.DiscardPartial && stepStreamed && onChunk != nil {
					onChunk("\n\n")
					full.WriteString("\n\n")
				}
				continue
			}

			// 1. 实时插话（Steer）触发的软打断：保留已有部分文本并立即转向处理新指示
			if a.consumeSteerPending() && runCtx.Err() == nil {
				if reply != nil && (strings.TrimSpace(reply.Message) != "" || strings.TrimSpace(reply.Reasoning) != "") {
					partial := *reply
					partial.ToolCalls = nil
					if strings.TrimSpace(partial.Message) != "" {
						partial.Message += "\n[已转向处理新指示]"
					}
					a.Messages = append(a.Messages, partial)
					_ = a.saveMessages()
				}
				n := injectByModes(InputModeSteer, InputModeInject)
				if n == 0 {
					extendBudget(1)
				} else {
					extendBudget(n)
				}
				repeatCount = 0
				lastFP = ""
				if stepStreamed && onChunk != nil {
					onChunk("\n\n")
					full.WriteString("\n\n")
				}
				continue
			}

			// 2. 硬中断（Interrupt / 外部 ctx 取消）：安全落盘已输出的部分回复后返回 ErrInterrupted
			if runCtx.Err() != nil {
				if reply != nil && (strings.TrimSpace(reply.Message) != "" || strings.TrimSpace(reply.Reasoning) != "") {
					partial := *reply
					partial.ToolCalls = nil
					if strings.TrimSpace(partial.Message) != "" {
						partial.Message += "\n[已中断]"
					}
					a.Messages = append(a.Messages, partial)
					_ = a.saveMessages()
				}
				return "", a.wrapInterruptError(runCtx.Err())
			}

			slog.Error("大模型请求失败", "step", i+1, "err", err)
			// 分类错误原样上抛（连接/超时/401/429/5xx/空响应/截断…），
			// 上层据 Category 出人话错误卡，绝不吞成空白成功。
			// 排队 followup 不在此自动续跑（模型刚失败，续跑大概率
			// 同样失败且会把原错误埋掉）：由出口队列检查随
			// queue_deferred 事件回吐并保留在队列里。
			return full.String(), asModelError(err)
		}

		a.Messages = append(a.Messages, *reply)
		_ = a.saveMessages()

		if len(reply.ToolCalls) == 0 {
			repeatCount = 0
			lastFP = ""
			if preempted, cleared := a.consumePreemptPending(); preempted && runCtx.Err() == nil {
				policy := a.GetMasterModePolicy()
				if policy.DiscardPartial {
					if len(a.Messages) > 0 && a.Messages[len(a.Messages)-1].Role == "assistant" {
						a.Messages = a.Messages[:len(a.Messages)-1]
						_ = a.saveMessages()
					}
					full.Reset()
				}
				queued := a.drainQueuedByModes(InputModePreempt, InputModeSteer, InputModeInject)
				for _, q := range queued {
					injectOne(q)
				}
				a.emitPreempt(i+1, queued, policy.DiscardPartial, cleared)
				extendBudget(max(1, len(queued)))
				recentFPs = nil
				consecutiveErrRounds = 0
				doomStrikes = 0
				continue
			}
			if n := injectByModes(InputModePreempt, InputModeSteer, InputModeInject); n > 0 {
				extendBudget(n)
				if full.Len() > 0 && onChunk != nil {
					onChunk("\n\n")
					full.WriteString("\n\n")
				}
				continue
			}
			if next, ok := a.popNextFollowUp(); ok {
				injectOne(next)
				extendBudget(followUpBudget())
				if full.Len() > 0 && onChunk != nil {
					onChunk("\n\n")
					full.WriteString("\n\n")
				}
				continue
			}
			if strings.TrimSpace(reply.Message) == "" {
				// 无工具调用且正文为空：即使此前步骤流过半截话
				// （如「我来创建…」）也属未完成，标空响应错误，
				// 保留已流出的 partial 供前端在错误卡上方展示。
				stopReason = "empty_response"
				return full.String(), emptyResponseError("")
			}
			if onChunk != nil {
				return full.String(), nil
			}
			return reply.Message, nil
		}

		// 工具执行前检查是否刚收到立即抢占或实时插话
		if preempted, cleared := a.consumePreemptPending(); preempted && runCtx.Err() == nil {
			policy := a.GetMasterModePolicy()
			lastIdx := len(a.Messages) - 1
			if lastIdx >= 0 && a.Messages[lastIdx].Role == "assistant" {
				if policy.DiscardPartial || strings.TrimSpace(a.Messages[lastIdx].Message) == "" {
					a.Messages = a.Messages[:lastIdx]
				} else {
					a.Messages[lastIdx].ToolCalls = nil
					a.Messages[lastIdx].Message += "\n[已打断]"
				}
				_ = a.saveMessages()
			}
			if policy.DiscardPartial {
				full.Reset()
			}
			queued := a.drainQueuedByModes(InputModePreempt, InputModeSteer, InputModeInject)
			for _, q := range queued {
				injectOne(q)
			}
			a.emitPreempt(i+1, queued, policy.DiscardPartial, cleared)
			extendBudget(max(1, len(queued)))
			repeatCount = 0
			lastFP = ""
			recentFPs = nil
			consecutiveErrRounds = 0
			doomStrikes = 0
			continue
		}

		// 工具执行前检查是否刚收到实时插话：若已触发 Steer，避免执行过时工具并剥离未配对的 ToolCalls
		if a.consumeSteerPending() && runCtx.Err() == nil {
			lastIdx := len(a.Messages) - 1
			if lastIdx >= 0 && a.Messages[lastIdx].Role == "assistant" {
				if strings.TrimSpace(a.Messages[lastIdx].Message) != "" {
					a.Messages[lastIdx].ToolCalls = nil
					a.Messages[lastIdx].Message += "\n[已转向处理新指示]"
				} else {
					a.Messages = a.Messages[:lastIdx]
				}
				_ = a.saveMessages()
			}
			n := injectByModes(InputModeSteer, InputModeInject)
			extendBudget(n)
			repeatCount = 0
			lastFP = ""
			continue
		}

		toolNames := make([]string, len(reply.ToolCalls))
		for idx, tc := range reply.ToolCalls {
			toolNames[idx] = tc.Function.Name
		}
		slog.Info("大模型决定调用工具", "step", i+1, "count", len(reply.ToolCalls))
		a.setRunPhase(RunPhaseTooling, i+1, maxSteps, toolNames)
		toolCtx, finishToolStep := a.beginStep(runCtx)
		toolResults := a.executeToolsWithRunCtx(runCtx, toolCtx, reply.ToolCalls)
		finishToolStep()
		a.Messages = append(a.Messages, toolResults...)

		if preempted, cleared := a.consumePreemptPending(); preempted && runCtx.Err() == nil {
			policy := a.GetMasterModePolicy()
			if policy.DiscardPartial {
				full.Reset()
			}
			queued := a.drainQueuedByModes(InputModePreempt, InputModeSteer, InputModeInject)
			for _, q := range queued {
				injectOne(q)
			}
			a.emitPreempt(i+1, queued, policy.DiscardPartial, cleared)
			_ = a.saveMessages()
			extendBudget(max(1, len(queued)))
			repeatCount = 0
			lastFP = ""
			recentFPs = nil
			consecutiveErrRounds = 0
			doomStrikes = 0
			continue
		}

		// Doom Loop 检测：连续 3 轮相同指纹、A-B-A-B 交替死循环、或连续 3 轮工具全报错时注入纠偏提示
		triggeredDoomThisStep := false
		fp := toolCallFingerprint(reply.ToolCalls)
		fpChanged := fp != lastFP
		if fp == lastFP && fp != "" {
			repeatCount++
		} else {
			lastFP = fp
			repeatCount = 1
		}
		if repeatCount >= 3 {
			slog.Warn("检测到连续重复工具调用，注入纠偏提示", "fingerprint", fp)
			a.RecordTrace(TraceEvent{Type: "doom_loop_triggered", Step: i + 1, Status: "repeat", Detail: fp})
			a.Messages = append(a.Messages, Message{
				Role:    "system",
				Message: "【系统纠偏】你已连续 3 轮执行完全相同的工具调用。请停止重复操作，更换排查思路、调整参数，或直接向用户说明当前遇到的阻塞原因。",
			})
			repeatCount = 0
			doomStrikes++
			triggeredDoomThisStep = true
		}

		if fp != "" {
			recentFPs = append(recentFPs, fp)
			if len(recentFPs) > 4 {
				recentFPs = recentFPs[len(recentFPs)-4:]
			}
			if len(recentFPs) == 4 && recentFPs[0] == recentFPs[2] && recentFPs[1] == recentFPs[3] && recentFPs[0] != recentFPs[1] {
				slog.Warn("检测到 A-B-A-B 交替工具循环，注入纠偏提示", "fpA", recentFPs[0], "fpB", recentFPs[1])
				a.RecordTrace(TraceEvent{Type: "doom_loop_triggered", Step: i + 1, Status: "alternating", Detail: recentFPs[0] + " <-> " + recentFPs[1]})
				a.Messages = append(a.Messages, Message{
					Role:    "system",
					Message: "【系统纠偏】检测到你在两个工具操作间交替循环且未取得新进展。请停止重复切换，直接基于已有信息收敛答案或说明阻塞原因。",
				})
				recentFPs = nil
				doomStrikes++
				triggeredDoomThisStep = true
			}
		}

		allErrThisRound := allToolErrors(toolResults)
		if allErrThisRound {
			consecutiveErrRounds++
			if consecutiveErrRounds >= 3 {
				slog.Warn("检测到连续多轮工具全部失败，注入刹车提示", "rounds", consecutiveErrRounds)
				a.RecordTrace(TraceEvent{Type: "doom_loop_triggered", Step: i + 1, Status: "consecutive_errors"})
				a.Messages = append(a.Messages, Message{
					Role:    "system",
					Message: "【系统纠偏】工具已连续多轮执行失败，请停止盲目重试，分析根因或直接如实向用户说明阻塞原因。",
				})
				consecutiveErrRounds = 0
				doomStrikes++
				triggeredDoomThisStep = true
			}
		} else {
			consecutiveErrRounds = 0
			if fpChanged && !triggeredDoomThisStep {
				doomStrikes = 0
			}
		}

		_ = a.saveMessages()
		if runCtx.Err() != nil {
			return "", a.wrapInterruptError(runCtx.Err())
		}
		if doomStrikes >= maxDoomStrikes {
			doomLoopExceeded = true
			break
		}
		if a.consumeSteerPending() {
			n := injectByModes(InputModeSteer, InputModeInject)
			extendBudget(n)
		} else if n := injectByModes(InputModeSteer, InputModeInject); n > 0 {
			extendBudget(n)
		}

		// 若设置了显式 MaxStep 且本步即将耗尽：在仍有进展时自适应扩容，或交由 OnStepBudgetReached 回调决定
		if !unlimited && i+1 >= maxSteps {
			if a.AdaptiveSteps && !triggeredDoomThisStep && !allErrThisRound {
				chunk := a.StepExtendSize
				if chunk <= 0 {
					chunk = 20
				}
				maxSteps += chunk
				nearLimitWarned = false
				a.RecordTrace(TraceEvent{
					Type:   "step_budget_extended",
					Step:   i + 1,
					Status: "adaptive",
					Detail: fmt.Sprintf("+%d -> %d", chunk, maxSteps),
				})
			} else if ih, ok := a.canExtendStepBudget(); ok {
				if extra := ih.ExtendStepBudget(i+1, maxSteps); extra > 0 {
					maxSteps += extra
					nearLimitWarned = false
					a.RecordTrace(TraceEvent{
						Type:   "step_budget_extended",
						Step:   i + 1,
						Status: "hook",
						Detail: fmt.Sprintf("+%d -> %d", extra, maxSteps),
					})
				}
			}
		}
	}
	// 美元预算闸门：会话硬限 → 中止；单 Run 限 → 中止本次 Run
	if a.Cost != nil {
		if a.Cost.HardLimitExceeded() {
			stopReason = "cost_hard_limit_exceeded"
			s := a.Cost.Snapshot()
			return "", fmt.Errorf("会话美元预算已用尽（硬限 $%.4f，已用 $%.4f），请调高 COST_HARD_LIMIT_USD 或新建会话", s.HardLimit, s.SessionCost)
		}
		if a.Cost.PerRunExceeded() {
			stopReason = "cost_per_run_exceeded"
			s := a.Cost.Snapshot()
			return "", fmt.Errorf("本次 Run 美元预算已用尽（单次限 $%.4f，本次已用 $%.4f）", s.PerRunLimit, s.RunCost)
		}
	}

	// 步数上限、死循环熔断或运行总时长软着陆：禁止继续调用工具，请求模型汇总已完成内容与未完成原因，避免直接报错丢弃前序工作
	wrapPrompt := "【步数上限软着陆】已达到本轮工具调用步数上限，请不要再调用任何工具，直接基于目前已收集到的全部信息与结果，清晰总结已完成的工作、当前结论以及尚未完成的部分（如有）。"
	if doomLoopExceeded {
		stopReason = "doom_loop_wrapup"
		wrapPrompt = "【死循环熔断软着陆】系统检测到连续多次重复调用或工具报错仍未收敛，已自动熔断工具循环。请不要再调用任何工具，直接基于目前已收集到的信息，向用户总结已完成内容、当前阻塞原因与后续建议。"
		slog.Warn("多次触发 Doom Loop 仍未收敛，触发无工具软着陆总结", "strikes", doomStrikes)
	} else if durationExceeded {
		stopReason = "max_duration_wrapup"
		wrapPrompt = "【运行超时软着陆】已达到单次运行最长时长预算，请不要再调用任何工具，直接基于目前已收集到的全部信息与结果，清晰总结已完成的工作、当前结论以及尚未完成的部分（如有）。"
		slog.Warn("达到运行总时长预算，触发无工具软着陆总结", "max_duration", a.MaxRunDuration)
	} else {
		stopReason = "max_step_wrapup"
		slog.Warn("达到步数上限，触发无工具软着陆总结", "max_steps", maxSteps)
	}
	wrapPromptIdx := len(a.Messages)
	a.Messages = append(a.Messages, Message{
		Role:    "system",
		Message: wrapPrompt,
	})
	_ = a.saveMessages()
	if full.Len() > 0 && onChunk != nil {
		onChunk("\n\n")
		full.WriteString("\n\n")
	}
	if actualSteps <= 0 {
		actualSteps = maxSteps
	}
	a.setRunPhase(RunPhaseThinking, actualSteps, maxSteps, nil)
	// 软着陆纳入 step 取消域：此前直接用 runCtx，抢占/插话在
	// 总结生成期间无法打断（stepCancel 已释放），新指令只能等
	// 总结跑完甚至被丢弃。现在与普通 step 一样 beginStep，
	// Preempt/Steer 立即取消总结流并转向新指令续跑。
	wrapCtx, finishWrapStep := a.beginStep(runCtx)
	wrapReply, wrapErr := a.sendMessageStreamNoTools(wrapCtx, func(chunk string) {
		full.WriteString(chunk)
		if onChunk != nil {
			onChunk(chunk)
		}
	})
	finishWrapStep()
	// 软着陆提示只对总结请求有效：总结结束（或被打断）后从
	// 历史移除，否则「不要再调用任何工具」会污染续跑的
	// followup/抢占轮次乃至下一轮对话。总结正文保留。
	if wrapPromptIdx >= 0 && wrapPromptIdx < len(a.Messages) &&
		a.Messages[wrapPromptIdx].Role == "system" &&
		a.Messages[wrapPromptIdx].Message == wrapPrompt {
		a.Messages = append(a.Messages[:wrapPromptIdx], a.Messages[wrapPromptIdx+1:]...)
		_ = a.saveMessages()
	}

	// 软着陆期间（或刚结束时）到达的抢占：按策略处理半截总结，
	// drain 全部混排项注入后按新一轮续跑。
	if preempted, cleared := a.consumePreemptPending(); preempted && runCtx.Err() == nil {
		policy := a.GetMasterModePolicy()
		if policy.DiscardPartial {
			full.Reset()
		} else if wrapReply != nil && strings.TrimSpace(wrapReply.Message) != "" {
			partial := *wrapReply
			partial.ToolCalls = nil
			if wrapErr != nil {
				partial.Message += "\n[已打断]"
			}
			a.Messages = append(a.Messages, partial)
			_ = a.saveMessages()
			if onChunk != nil {
				onChunk("\n\n")
				full.WriteString("\n\n")
			}
		}
		queued := a.drainQueuedByModes(InputModePreempt, InputModeSteer, InputModeInject)
		for _, q := range queued {
			injectOne(q)
		}
		a.emitPreempt(actualSteps, queued, policy.DiscardPartial, cleared)
		resetTurnState()
		goto nextTurn
	}
	// 软着陆期间到达的插话：保留已生成的总结（半截标注），
	// 注入插话后按新一轮续跑。
	if a.consumeSteerPending() && runCtx.Err() == nil {
		if wrapReply != nil && strings.TrimSpace(wrapReply.Message) != "" {
			partial := *wrapReply
			partial.ToolCalls = nil
			if wrapErr != nil {
				partial.Message += "\n[已转向处理新指示]"
			}
			a.Messages = append(a.Messages, partial)
			_ = a.saveMessages()
		}
		if n := injectByModes(InputModeSteer, InputModeInject); n > 0 {
			if full.Len() > 0 && onChunk != nil {
				onChunk("\n\n")
				full.WriteString("\n\n")
			}
			resetTurnState()
			goto nextTurn
		}
		// 插话项已被用户撤回：落回下面的正常软着陆出口。
	}
	if wrapErr == nil && wrapReply != nil && strings.TrimSpace(wrapReply.Message) != "" {
		wrapReply.ToolCalls = nil
		a.Messages = append(a.Messages, *wrapReply)
		_ = a.saveMessages()
		// 软着陆期间排队的 inject/followup 不能随 Run 结束被
		// 丢弃：注入后按新一轮续跑（步数/时长预算重新计）。
		if n := injectByModes(InputModePreempt, InputModeSteer, InputModeInject); n > 0 {
			if onChunk != nil {
				onChunk("\n\n")
				full.WriteString("\n\n")
			}
			resetTurnState()
			goto nextTurn
		}
		if next, ok := a.popNextFollowUp(); ok {
			injectOne(next)
			if onChunk != nil {
				onChunk("\n\n")
				full.WriteString("\n\n")
			}
			resetTurnState()
			goto nextTurn
		}
		if onChunk != nil {
			return full.String(), nil
		}
		return wrapReply.Message, nil
	}
	if wrapErr != nil {
		if runCtx.Err() != nil {
			// 软着陆期间被硬中断：与主循环一致返回 ErrInterrupted。
			return "", a.wrapInterruptError(runCtx.Err())
		}
		if errors.Is(wrapErr, context.Canceled) {
			// step 域软取消但抢占/插话项已被撤回：继续当前任务，
			// 不把软取消误报成模型错误。
			resetTurnState()
			goto nextTurn
		}
		// 软着陆总结本身失败（连接/限流/空响应/截断…）：保留分类
		// 错误上抛，不要压成「超出循环次数上限」把真因吞掉。
		// 排队 followup 由出口队列检查回吐并保留，不自动续跑。
		slog.Error("软着陆总结请求失败", "err", wrapErr)
		return full.String(), asModelError(wrapErr)
	}
	// 软着陆总结为空：排队项仍先续跑，没有才报步数/熔断错误。
	if n := injectByModes(InputModePreempt, InputModeSteer, InputModeInject); n > 0 {
		resetTurnState()
		goto nextTurn
	}
	if next, ok := a.popNextFollowUp(); ok {
		injectOne(next)
		resetTurnState()
		goto nextTurn
	}
	if doomLoopExceeded {
		return "", fmt.Errorf("检测到连续工具循环未收敛，已触发安全熔断")
	}
	if durationExceeded {
		return "", fmt.Errorf("超出单次运行最长时间预算: %s", a.MaxRunDuration)
	}
	return "", fmt.Errorf("超出循环次数上限: %d次", maxSteps)
}

func allToolErrors(results []Message) bool {
	if len(results) == 0 {
		return false
	}
	for _, r := range results {
		msg := strings.TrimSpace(r.Message)
		if !strings.HasPrefix(msg, "插件执行失败") &&
			!strings.HasPrefix(msg, "工具参数校验失败") &&
			!strings.HasPrefix(msg, "工具执行发生内部异常") &&
			!strings.HasPrefix(msg, "安全策略") &&
			!strings.HasPrefix(msg, "当前处于只读模式") {
			return false
		}
	}
	return true
}

// recoverWithModelDiagnosis 在主循环意外 panic 被拦截后，交由模型分析能否完成并向用户如实说明原因（绝不向用户输出 panic 堆栈）。
func (a *Agent) recoverWithModelDiagnosis(ctx context.Context, detail string, onChunk func(string)) string {
	a.Messages = append(a.Messages, Message{
		Role:    "system",
		Message: fmt.Sprintf("【系统异常恢复】上一步执行触发了内部异常（已安全拦截，未向用户输出 panic）：%s。请不要调用工具，直接分析该异常对当前任务的影响：如果换个方式或参数可以继续完成，请说明建议方案；如果当前确实无法完成，请如实向用户说明原因与限制。", detail),
	})
	_ = a.saveMessages()

	reply, err := a.sendMessageStreamNoTools(ctx, onChunk)
	if err == nil && reply != nil && strings.TrimSpace(reply.Message) != "" {
		reply.ToolCalls = nil
		a.Messages = append(a.Messages, *reply)
		_ = a.saveMessages()
		return reply.Message
	}
	fallback := "当前操作触发了内部异常，系统已安全拦截。该步骤暂时无法直接完成，请检查输入参数或运行环境后重试。"
	if onChunk != nil {
		onChunk(fallback)
	}
	return fallback
}

func toolCallFingerprint(calls []ToolCall) string {
	if len(calls) == 0 {
		return ""
	}
	parts := make([]string, len(calls))
	for i, c := range calls {
		parts[i] = c.Function.Name + ":" + strings.TrimSpace(c.Function.Arguments)
	}
	sort.Strings(parts)
	return strings.Join(parts, "|")
}
