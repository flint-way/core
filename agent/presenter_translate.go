package agent

import (
	"time"

	"github.com/flint-way/core/presenter"
)

// 本文件把现有 agent 事件总线事件翻译成 presenter 离散语义
// 事件。翻译口径（与显式钩子分工，同一语义只走一条路，
// 防双计）：
//
//	run_state       -> run_state（新 RunID 自动开新轮；idle 忽略，
//	                   轮次结局以 turn_finished 钩子为准）
//	                   phase=interrupting 另发 interrupted
//	input_injected  -> input_consumed（how 按 mode）
//	preempt         -> preempted（混排 drain 项逐 ID 对账）
//	queue_deferred  -> queue_deferred（deferred 项不消失）
//	steps           -> steps_snapshot（update_steps 全量清单）
//	queue           -> 仅补入队/更新（移除靠 injected/preempt/
//	                   显式清理钩子判定，见 presenter_hooks.go）
//	reasoning       -> 忽略（流式 delta，热路径冷热分离）
//	tool/ask_user/plan -> 忽略（审批/反问/计划审批走显式钩子，
//	                   总线负载不足以判定结局，硬猜会误报）
//	其余（retry/failover/cost/trace/task/subagent/dryrun/
//	todo/lesson/schedule/presenter）-> 忽略：todo 是跨轮模型
//	记忆而非本轮步骤树，其余为运维/计量信号，不进语义投影。

// HandleEvent 是事件总线订阅入口（Agent.EnablePresenter 自动
// 装配；独立桥也可手动喂事件）。未知/热路径事件静默忽略是
// 翻译层职责，不算静默失败；归约错误经更新 Err 广播。
func (b *PresenterBridge) HandleEvent(ev Event) {
	if b == nil {
		return
	}
	for _, pev := range b.translate(ev) {
		_, _ = b.Apply(pev)
	}
}

func (b *PresenterBridge) translate(ev Event) []presenter.Event {
	at := ev.Timestamp
	if at.IsZero() {
		at = time.Now()
	}
	switch ev.Type {
	case EventRunState:
		status, ok := ev.Data.(RunStatus)
		if !ok {
			return nil
		}
		return b.translateRunState(status, at)
	case EventInputInjected:
		q, ok := ev.Data.(QueuedInput)
		if !ok || q.ID == "" {
			return nil
		}
		how := presenter.ConsumedInjected
		switch normalizeInputMode(q.Mode) {
		case InputModeSteer:
			how = presenter.ConsumedSteered
		case InputModePreempt:
			how = presenter.ConsumedPreempted
		}
		return []presenter.Event{{
			Kind: presenter.EventInputConsumed, At: at,
			QueuedID: q.ID, ConsumedHow: how,
		}}
	case EventPreempt:
		data, ok := ev.Data.(PreemptEventData)
		if !ok {
			return nil
		}
		ids := make([]string, 0, len(data.Items))
		for _, item := range data.Items {
			if item.ID != "" {
				ids = append(ids, item.ID)
			}
		}
		return []presenter.Event{{
			Kind: presenter.EventPreempted, At: at, RunID: data.RunID,
			Preempt: &presenter.PreemptState{
				At: at, Step: data.Step, ConsumedIDs: ids,
				DiscardedPartial:  data.DiscardedPartial,
				ClearedQueueCount: data.ClearedQueueCount,
			},
		}}
	case EventQueueDeferred:
		data, ok := ev.Data.(QueueDeferredEventData)
		if !ok {
			return nil
		}
		ids := make([]string, 0, len(data.Items))
		for _, item := range data.Items {
			if item.ID != "" {
				ids = append(ids, item.ID)
			}
		}
		return []presenter.Event{{
			Kind: presenter.EventQueueDeferred, At: at, RunID: data.RunID,
			QueuedIDs: ids, Reason: data.Reason,
		}}
	case EventSteps:
		steps, ok := ev.Data.([]TaskStep)
		if !ok {
			return nil
		}
		nodes := make([]presenter.StepNode, 0, len(steps))
		for _, s := range steps {
			nodes = append(nodes, presenter.StepNode{
				Title:  s.Title,
				Status: presenterStepStatus(s.Status),
			})
		}
		return []presenter.Event{{
			Kind: presenter.EventStepsSnapshot, At: at, StepNodes: nodes,
		}}
	case EventQueue:
		items, ok := ev.Data.([]QueuedInput)
		if !ok {
			return nil
		}
		// 只补新增/变更：显式钩子已入队的重复回吐经归约幂等
		// 无补丁；移除不在此判定（drain 后注入与用户删除在
		// 快照 diff 上不可区分，误判会把消费标成清理）。
		out := make([]presenter.Event, 0, len(items))
		for _, item := range items {
			if item.ID == "" {
				continue
			}
			q := presenterQueuedItem(item)
			out = append(out, presenter.Event{
				Kind: presenter.EventInputQueued, At: at, Queued: &q,
			})
		}
		return out
	default:
		return nil
	}
}

func (b *PresenterBridge) translateRunState(status RunStatus, at time.Time) []presenter.Event {
	if status.Phase == RunPhaseIdle || status.Phase == "" {
		// idle 是 Run 收尾信号；结局/错误卡/快照由
		// turn_finished 钩子统一收口，此处不抢跑。
		return nil
	}
	var out []presenter.Event
	b.mu.Lock()
	needStart := status.RunID != "" && (!b.hasView || b.view.RunID != status.RunID || !b.active)
	b.mu.Unlock()
	if needStart {
		// 显式 turn_started 钩子可能随后到达补用户引用；
		// 先开轮保证后续事件有处落，两序收敛一致。
		out = append(out, presenter.Event{
			Kind: presenter.EventTurnStarted, At: at,
			TurnID: status.RunID, RunID: status.RunID,
		})
	}
	out = append(out, presenter.Event{
		Kind: presenter.EventRunState, At: at, RunID: status.RunID,
		Phase: presenter.TurnPhase(status.Phase),
		Step:  status.Step, MaxStep: status.MaxStep,
	})
	if status.Phase == RunPhaseInterrupting {
		out = append(out, presenter.Event{
			Kind: presenter.EventInterrupted, At: at,
			Reason: status.LastInterruptReason,
		})
	}
	return out
}

// presenterStepStatus 对齐 core 步骤状态字符串（todo 的
// completed 一并归一，防御性兼容）。
func presenterStepStatus(s string) presenter.StepStatus {
	switch s {
	case "in_progress":
		return presenter.StepInProgress
	case "done", "completed":
		return presenter.StepDone
	case "failed":
		return presenter.StepFailed
	case "skipped":
		return presenter.StepSkipped
	default:
		return presenter.StepPending
	}
}

// presenterQueuedItem 把 core 排队输入投影成引用制队列项：
// 正文只带引用 ID + 预览（归约时裁剪）+ 字节数，不存副本；
// 附件同理（无 ID 时以名称为引用 ID，端侧按名回源）。
func presenterQueuedItem(item QueuedInput) presenter.QueuedItem {
	q := presenter.QueuedItem{
		ID:   item.ID,
		Mode: presenter.InputMode(normalizeInputMode(item.Mode)),
		Ref: presenter.Ref{
			Kind: presenter.RefMessage, ID: item.ID + ":message",
			Preview: item.Message, SizeBytes: int64(len(item.Message)),
		},
		Status:   presenter.QueuedWaiting,
		QueuedAt: item.CreatedAt,
	}
	for _, att := range item.Attachments {
		id := att.ID
		if id == "" {
			id = att.Name
		}
		if id == "" {
			continue
		}
		q.AttachmentRefs = append(q.AttachmentRefs, presenter.Ref{
			Kind: presenter.RefAttachment, ID: id,
			Preview: att.Name, SizeBytes: att.SizeBytes,
		})
	}
	return q
}

// queuedInputFromPresenter 是 pending 记账用的逆投影（只保留
// 回放所需字段；正文预览即回放预览，原文在 core 队列中）。
func queuedInputFromPresenter(q presenter.QueuedItem) QueuedInput {
	item := QueuedInput{
		ID:        q.ID,
		Mode:      InputMode(q.Mode),
		Message:   q.Ref.Preview,
		CreatedAt: q.QueuedAt,
	}
	for _, ref := range q.AttachmentRefs {
		item.Attachments = append(item.Attachments, Attachment{
			ID: ref.ID, Name: ref.Preview, SizeBytes: ref.SizeBytes,
		})
	}
	return item
}
