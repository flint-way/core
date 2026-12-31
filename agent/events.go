package agent

import (
	"github.com/flint-way/core/agent/events"
	"time"
)

// EventType 定义 Core 层统一事件总线发布的事件类型。
type EventType = events.EventType

const (
	EventReasoning     = events.EventReasoning
	EventTool          = events.EventTool
	EventSteps         = events.EventSteps
	EventRunState      = events.EventRunState
	EventQueue         = events.EventQueue
	EventInputInjected = events.EventInputInjected
	EventFailover      = events.EventFailover
	EventRetry         = events.EventRetry
	EventTrace         = events.EventTrace
	EventTask          = events.EventTask
	EventPlan          = events.EventPlan
	EventAskUser       = events.EventAskUser
	EventSubAgent      = events.EventSubAgent
	EventDryRun        = events.EventDryRun
	EventCost          = events.EventCost
	EventLesson        = events.EventLesson
	EventTodo          = events.EventTodo
	EventSchedule      = events.EventSchedule
	EventPreempt       = events.EventPreempt
	EventQueueDeferred = events.EventQueueDeferred
	EventPresenter     = events.EventPresenter
)

// PreemptItem 是 PreemptEventData.Items 的一项：本次抢占从队列
// drain 并注入上下文的单条排队输入（按队列顺序）。
type PreemptItem struct {
	ID      string    `json:"id"`
	Mode    InputMode `json:"mode"`
	Message string    `json:"message,omitempty"`
}

// PreemptEventData 携带主人模式/立即抢占打断事件的负载。
//
// Items 带本次 drain 的全部排队项（steer/inject/preempt 混排时
// 一条不漏，按队列顺序），上层按 ID 对账移除/标记队列气泡；
// 只看 NewMessage 会把混排的其它项误认成已消失。NewMessage
// 保持向后兼容字段，取 Items 中首个 preempt 项的文本（不是
// 队首项——队首可能是更早入队的 steer），无 preempt 项时为空。
type PreemptEventData struct {
	RunID             string        `json:"run_id,omitempty"`
	Step              int           `json:"step"`
	NewMessage        string        `json:"new_message"`
	Items             []PreemptItem `json:"items,omitempty"`
	DiscardedPartial  bool          `json:"discarded_partial"`
	ClearedQueueCount int           `json:"cleared_queue_count,omitempty"`
}

// QueueDeferredEventData 携带「本轮结束但队列仍有未消费排队
// 输入」事件的负载。Items 仍留在 core 队列里（未被删除），
// 上层可据此在 run_state 变 idle 后自动开启下一轮续跑，或
// 保留队列气泡等用户手动处理；Reason 为出口原因：
// interrupted / model_error / error / completed /
// max_step_wrapup / doom_loop_wrapup / max_duration_wrapup 等。
type QueueDeferredEventData struct {
	RunID  string        `json:"run_id,omitempty"`
	Reason string        `json:"reason"`
	Error  string        `json:"error,omitempty"`
	Items  []QueuedInput `json:"items"`
}

// emitPreempt 统一构造并发布抢占事件：Items 带全部 drain 项，
// NewMessage 取首个 preempt 项文本。loop 的每个抢占出口都走
// 这里，避免各出口口径漂移导致混排项在 UI 丢失。
func (a *Agent) emitPreempt(step int, queued []QueuedInput, discardedPartial bool, cleared int) {
	data := PreemptEventData{
		RunID:             a.GetRunStatus().RunID,
		Step:              step,
		DiscardedPartial:  discardedPartial,
		ClearedQueueCount: cleared,
	}
	for _, q := range queued {
		mode := normalizeInputMode(q.Mode)
		data.Items = append(data.Items, PreemptItem{ID: q.ID, Mode: mode, Message: q.Message})
		if data.NewMessage == "" && mode == InputModePreempt {
			data.NewMessage = q.Message
		}
	}
	a.emitEvent(EventPreempt, data)
}

// DryRunEventData 携带预演沙箱生命周期事件：暂存、提交、验证、回滚。
type DryRunEventData struct {
	Phase           string         `json:"phase"`
	Staged          []StagedAction `json:"staged,omitempty"`
	CommitCount     int            `json:"commit_count,omitempty"`
	Verify          *VerifyResult  `json:"verify,omitempty"`
	RolledBack      bool           `json:"rolled_back"`
	RollbackDetails []string       `json:"rollback_details,omitempty"`
	RollbackErrors  []string       `json:"rollback_errors,omitempty"`
}

// ToolEventData 携带工具执行阶段事件的负载。
type ToolEventData struct {
	Call   ToolCall `json:"call"`
	Phase  string   `json:"phase"`
	Detail string   `json:"detail"`
}

// RetryEventData 携带同模型请求重试事件的负载。
type RetryEventData = events.RetryEventData

// Event 为 Core 统一事件总线的标准信封。
type Event = events.Event

// EventBus 为并发安全、支持 panic 隔离的轻量级事件总线。
type EventBus = events.EventBus

// NewEventBus 创建事件总线实例。
var NewEventBus = events.NewEventBus

// Subscribe 订阅 Agent Core 统一事件流，返回取消订阅函数。
func (a *Agent) Subscribe(fn func(Event)) func() {
	if a == nil || a.Events == nil {
		return func() {}
	}
	return a.Events.Subscribe(fn)
}

func (a *Agent) emitEvent(typ EventType, data any) {
	if a == nil || a.Events == nil {
		return
	}
	a.Events.Publish(Event{
		Type:      typ,
		Timestamp: time.Now(),
		Data:      data,
	})
}
