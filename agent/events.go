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
)

// PreemptEventData 携带主人模式/立即抢占打断事件的负载。
type PreemptEventData struct {
	RunID             string `json:"run_id,omitempty"`
	Step              int    `json:"step"`
	NewMessage        string `json:"new_message"`
	DiscardedPartial  bool   `json:"discarded_partial"`
	ClearedQueueCount int    `json:"cleared_queue_count,omitempty"`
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
