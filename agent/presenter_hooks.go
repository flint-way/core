package agent

import (
	"errors"
	"strings"
	"time"

	"github.com/flint-way/core/presenter"
)

// 本文件是 presenter 产生端的显式钩子：总线负载不足以判定
// 结局的语义（工具审批批准/拒绝、反问回答、计划审批、轮次
// 结局与错误卡、队列清理）在此于源头产生 presenter 事件。
// 桥未启用时全部为无操作，现有行为零变化。

// presenterTurnStarted 在 runLoopCore 入口调用：开新轮并落
// 用户消息引用（正文引用制，只带预览与字节数）。
func (a *Agent) presenterTurnStarted(input string) {
	b := a.presenterBridge()
	if b == nil {
		return
	}
	status := a.GetRunStatus()
	now := time.Now()
	_, _ = b.Apply(presenter.Event{
		Kind: presenter.EventTurnStarted, At: now,
		SessionID: a.CurrentSessionID(),
		TurnID:    status.RunID, RunID: status.RunID,
	})
	if strings.TrimSpace(input) != "" {
		ref := presenter.Ref{
			Kind: presenter.RefMessage, ID: status.RunID + ":user",
			Preview: input, SizeBytes: int64(len(input)),
		}
		_, _ = b.Apply(presenter.Event{
			Kind: presenter.EventContentRef, At: now,
			RefRole: presenter.RefRoleUser, Ref: &ref,
		})
	}
}

// presenterTurnFinished 在 runLoopCore 出口 defer 调用（须在
// queue_deferred 出口检查之前注册、之后执行，保证 deferred
// 标记先进快照）。结局口径与 queue_deferred Reason 对齐；
// 失败必出错误卡（人话标题+建议+原始错误引用），绝不静默。
func (a *Agent) presenterTurnFinished(input string, finalOut *string, finalErr *error, stopReason *string) {
	b := a.presenterBridge()
	if b == nil {
		return
	}
	now := time.Now()
	out, err, reason := *finalOut, *finalErr, *stopReason
	outcome, card := presenterOutcome(err, reason)

	bodyBytes := len(input) + len(out)
	if reasoning := a.lastAssistantReasoning(); reasoning != "" {
		bodyBytes += len(reasoning)
		ref := presenter.Ref{
			Kind: presenter.RefReasoning, ID: b.turnID() + ":reasoning",
			Preview: reasoning, SizeBytes: int64(len(reasoning)),
		}
		_, _ = b.Apply(presenter.Event{
			Kind: presenter.EventContentRef, At: now,
			RefRole: presenter.RefRoleReasoning, Ref: &ref,
		})
	}
	if out != "" {
		ref := presenter.Ref{
			Kind: presenter.RefMessage, ID: b.turnID() + ":assistant",
			Preview: out, SizeBytes: int64(len(out)),
		}
		_, _ = b.Apply(presenter.Event{
			Kind: presenter.EventContentRef, At: now,
			RefRole: presenter.RefRoleAssistant, Ref: &ref,
		})
	}
	if card != nil {
		card.ID = b.turnID() + ":error"
		if card.DetailRef.ID != "" {
			card.DetailRef.ID = card.ID + ":detail"
		}
		card.RaisedAt = now
		_, _ = b.Apply(presenter.Event{
			Kind: presenter.EventErrorRaised, At: now, Error: card,
		})
	}
	if outcome == presenter.OutcomeInterrupted {
		_, _ = b.Apply(presenter.Event{
			Kind: presenter.EventInterrupted, At: now,
			Reason: a.GetRunStatus().LastInterruptReason,
		})
	}
	_, _ = b.apply(presenter.Event{
		Kind: presenter.EventTurnFinished, At: now,
		Outcome: outcome, Reason: reason,
	}, bodyBytes)
}

func (b *PresenterBridge) turnID() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.view.TurnID
}

// lastAssistantReasoning 取本轮最后一条助手消息的思考文本
// （仅作引用预览/体积记账；思考 delta 本身不进 presenter）。
func (a *Agent) lastAssistantReasoning() string {
	for i := len(a.Messages) - 1; i >= 0; i-- {
		m := a.Messages[i]
		if m.Role == "user" {
			break
		}
		if m.Role == "assistant" && strings.TrimSpace(m.Reasoning) != "" {
			return m.Reasoning
		}
	}
	return ""
}

// presenterOutcome 把 loop 出口（finalErr + stopReason）映射
// 成轮次结局与错误卡。软着陆（步数/死循环/时长）有总结
// 正文，不出错误卡；中断不出错误卡（打断标记承载语义）；
// 其余失败一律出卡。
func presenterOutcome(err error, stopReason string) (presenter.TurnOutcome, *presenter.ErrorCard) {
	if err != nil && IsInterrupted(err) {
		return presenter.OutcomeInterrupted, nil
	}
	switch stopReason {
	case "max_step_wrapup":
		if err == nil {
			return presenter.OutcomeMaxStepWrapup, nil
		}
	case "doom_loop_wrapup":
		if err == nil {
			return presenter.OutcomeDoomLoopWrapup, nil
		}
	case "max_duration_wrapup":
		if err == nil {
			return presenter.OutcomeMaxDurationWrap, nil
		}
	}
	if err == nil {
		if stopReason == "panic_recovered" {
			return presenter.OutcomeError, &presenter.ErrorCard{
				Category:   presenter.ErrCatInternal,
				Title:      "已从内部异常恢复",
				Suggestion: "本轮发生内部异常并已生成诊断说明；如结果不完整可重试原任务。",
				Retryable:  true,
				Status:     presenter.ErrorActive,
			}
		}
		return presenter.OutcomeCompleted, nil
	}
	var me *ModelError
	if errors.As(err, &me) {
		return presenter.OutcomeModelError, &presenter.ErrorCard{
			Category:   presenter.ErrorCategory(me.Category),
			Title:      me.Title(),
			Suggestion: me.Suggestion(),
			DetailRef: presenter.Ref{
				Kind: presenter.RefErrorRaw, ID: "error:detail",
				Preview: me.Detail, SizeBytes: int64(len(me.Detail)),
			},
			StatusCode: me.StatusCode,
			Retryable:  me.Retryable,
			Status:     presenter.ErrorActive,
		}
	}
	cat := presenter.ErrCatInternal
	title := "本轮执行失败"
	suggestion := "重试原任务；持续失败时展开原始错误排查。"
	if strings.Contains(stopReason, "budget") || strings.Contains(stopReason, "cost_") {
		cat = presenter.ErrCatQuota
		title = "预算已用尽"
		suggestion = "调高预算或新建会话后重试。"
	}
	detail := err.Error()
	return presenter.OutcomeError, &presenter.ErrorCard{
		Category:   cat,
		Title:      title,
		Suggestion: suggestion,
		DetailRef: presenter.Ref{
			Kind: presenter.RefErrorRaw, ID: "error:detail",
			Preview: detail, SizeBytes: int64(len(detail)),
		},
		Status: presenter.ErrorActive,
	}
}

// --- 工具审批 ---

// presenterApprovalRequested 在 ConfirmTool 阻塞前调用，返回
// 审批 ID（桥未启用返回空，resolved 钩子随之无操作）。
// Rememberable 只对可记住的 L1 开放；L2 归约层还会强制纠正。
func (a *Agent) presenterApprovalRequested(call ToolCall, dec PolicyDecision) string {
	b := a.presenterBridge()
	if b == nil {
		return ""
	}
	id := call.ID
	if id == "" {
		id = b.nextID("approval")
	}
	name := call.Function.Name
	approval := &presenter.PendingApproval{
		ID:       id,
		Kind:     presenter.ApprovalTool,
		ToolName: name,
		Title:    "需要批准：" + name,
		Summary:  dec.Reason,
		ArgsRef: presenter.Ref{
			Kind: presenter.RefToolArgs, ID: id + ":args",
			Preview:   call.Function.Arguments,
			SizeBytes: int64(len(call.Function.Arguments)),
		},
		RiskTier:     presenter.RiskTier(dec.Tier),
		Rememberable: dec.AllowSessionTrust && dec.Tier == RiskL1Elevated,
		Status:       presenter.ApprovalPending,
		RequestedAt:  time.Now(),
	}
	_, _ = b.Apply(presenter.Event{
		Kind: presenter.EventApprovalRequested, At: approval.RequestedAt,
		Approval: approval,
	})
	return id
}

// presenterApprovalResolved 在 ConfirmTool 返回后立即调用。
// interrupted（等待期间运行被取消）走取消结局，不冒充拒绝。
func (a *Agent) presenterApprovalResolved(id string, approved bool, reason string, interrupted, remembered bool) {
	b := a.presenterBridge()
	if b == nil || id == "" {
		return
	}
	status := presenter.ApprovalApproved
	switch {
	case interrupted:
		status = presenter.ApprovalCancelled
		if reason == "" {
			reason = "等待审批期间运行已中断"
		}
	case !approved:
		status = presenter.ApprovalRejected
	}
	_, _ = b.Apply(presenter.Event{
		Kind: presenter.EventApprovalResolved, At: time.Now(),
		ApprovalID: id, ApprovalStatus: status,
		Reason: reason, Remembered: remembered && approved,
	})
}

// --- 计划审批 ---

func (a *Agent) presenterPlanApprovalRequested(plan string) string {
	b := a.presenterBridge()
	if b == nil {
		return ""
	}
	id := b.nextID("plan")
	approval := &presenter.PendingApproval{
		ID:      id,
		Kind:    presenter.ApprovalPlan,
		Title:   "需要批准：实施计划",
		Summary: "规划模式方案提交审批，批准后切回执行模式",
		ArgsRef: presenter.Ref{
			Kind: presenter.RefPlan, ID: id + ":plan",
			Preview: plan, SizeBytes: int64(len(plan)),
		},
		Rememberable: false,
		Status:       presenter.ApprovalPending,
		RequestedAt:  time.Now(),
	}
	_, _ = b.Apply(presenter.Event{
		Kind: presenter.EventApprovalRequested, At: approval.RequestedAt,
		Approval: approval,
	})
	return id
}

func (a *Agent) presenterPlanApprovalResolved(id string, approved bool, feedback string) {
	b := a.presenterBridge()
	if b == nil || id == "" {
		return
	}
	status := presenter.ApprovalApproved
	if !approved {
		status = presenter.ApprovalRejected
	}
	_, _ = b.Apply(presenter.Event{
		Kind: presenter.EventApprovalResolved, At: time.Now(),
		ApprovalID: id, ApprovalStatus: status, Reason: feedback,
	})
}

// --- 反问 ---

func (a *Agent) presenterAskRequested(req AskUserRequest) string {
	b := a.presenterBridge()
	if b == nil {
		return ""
	}
	id := b.nextID("ask")
	questions := make([]presenter.AskQuestion, 0, len(req.Questions))
	for i, q := range req.Questions {
		questions = append(questions, presenter.AskQuestion{
			ID:          "q" + itoa(int64(i)),
			Question:    q.Question,
			Options:     append([]string(nil), q.Options...),
			MultiSelect: q.MultiSelect,
		})
	}
	_, _ = b.Apply(presenter.Event{
		Kind: presenter.EventAskRequested, At: time.Now(),
		Ask: &presenter.AskCard{
			ID: id, Questions: questions,
			Status: presenter.AskPending, AskedAt: time.Now(),
		},
	})
	return id
}

// presenterAskResolved 收口反问。答案键兼容两种端侧约定：
// 问题原文或 q<序号>，统一归一为 q<序号> 对账。
func (a *Agent) presenterAskResolved(id string, req AskUserRequest, resp AskUserResponse, err error) {
	b := a.presenterBridge()
	if b == nil || id == "" {
		return
	}
	ev := presenter.Event{
		Kind: presenter.EventAskResolved, At: time.Now(), AskID: id,
	}
	if err != nil {
		ev.AskStatus = presenter.AskCancelled
		ev.Reason = err.Error()
	} else {
		ev.AskStatus = presenter.AskAnswered
		ev.Answers = make(map[string]string, len(resp.Answers))
		for k, v := range resp.Answers {
			key := k
			for i, q := range req.Questions {
				if k == q.Question {
					key = "q" + itoa(int64(i))
					break
				}
			}
			ev.Answers[key] = v
		}
	}
	_, _ = b.Apply(ev)
}

// --- 队列显式钩子（清理/编辑/提升/淘汰在源头判定） ---

func (a *Agent) presenterQueued(item QueuedInput) {
	b := a.presenterBridge()
	if b == nil || item.ID == "" {
		return
	}
	q := presenterQueuedItem(item)
	_, _ = b.Apply(presenter.Event{
		Kind: presenter.EventInputQueued, At: time.Now(), Queued: &q,
	})
}

func (a *Agent) presenterQueueCleared(ids ...string) {
	b := a.presenterBridge()
	if b == nil || len(ids) == 0 {
		return
	}
	_, _ = b.Apply(presenter.Event{
		Kind: presenter.EventInputCleared, At: time.Now(), QueuedIDs: ids,
	})
}
