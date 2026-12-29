package events

import (
	"sync"
	"time"
)

// EventType 定义 Core 层统一事件总线发布的事件类型。
type EventType string

const (
	EventReasoning     EventType = "reasoning"
	EventTool          EventType = "tool"
	EventSteps         EventType = "steps"
	EventRunState      EventType = "run_state"
	EventQueue         EventType = "queue"
	EventInputInjected EventType = "input_injected"
	EventFailover      EventType = "failover"
	EventRetry         EventType = "retry"
	EventTrace         EventType = "trace"
	EventTask          EventType = "task"
	EventPlan          EventType = "plan"
	EventAskUser       EventType = "ask_user"
	EventSubAgent      EventType = "subagent"
	EventDryRun        EventType = "dryrun"
	EventCost          EventType = "cost"
	EventLesson        EventType = "lesson"
	EventTodo          EventType = "todo"
	EventSchedule      EventType = "schedule"
	EventPreempt       EventType = "preempt"
	// EventQueueDeferred 本轮 Run 结束时队列里仍有未消费的排队
	// 输入（followup 等）：随事件回吐全部剩余项，上层据此决定
	// 是否自动开启下一轮，绝不让排队消息静默消失。
	EventQueueDeferred EventType = "queue_deferred"
)

// RetryEventData 携带同模型请求重试事件的负载。
type RetryEventData struct {
	Model       string `json:"model"`
	Attempt     int    `json:"attempt"`
	MaxAttempts int    `json:"max_attempts"`
	DelayMs     int64  `json:"delay_ms"`
	ElapsedMs   int64  `json:"elapsed_ms"`
	Reason      string `json:"reason"`
}

// Event 为 Core 统一事件总线的标准信封。
type Event struct {
	Type      EventType `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	Data      any       `json:"data,omitempty"`
}

// EventBus 为并发安全、支持 panic 隔离的轻量级事件总线，供上层桥接统一订阅 Core 状态通知。
type EventBus struct {
	mu          sync.RWMutex
	nextID      int64
	subscribers map[int64]func(Event)
}

// NewEventBus 创建事件总线实例。
func NewEventBus() *EventBus {
	return &EventBus{
		subscribers: make(map[int64]func(Event)),
	}
}

// Subscribe 注册事件监听器，返回幂等的取消订阅函数。
func (b *EventBus) Subscribe(fn func(Event)) (unsubscribe func()) {
	if b == nil || fn == nil {
		return func() {}
	}
	b.mu.Lock()
	if b.subscribers == nil {
		b.subscribers = make(map[int64]func(Event))
	}
	b.nextID++
	id := b.nextID
	b.subscribers[id] = fn
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subscribers, id)
			b.mu.Unlock()
		})
	}
}

// Publish 广播事件给当前所有订阅者（释放锁后调用，且每个订阅者独立 recover 防 panic 污染主循环）。
func (b *EventBus) Publish(ev Event) {
	if b == nil {
		return
	}
	b.mu.RLock()
	if len(b.subscribers) == 0 {
		b.mu.RUnlock()
		return
	}
	listeners := make([]func(Event), 0, len(b.subscribers))
	for _, fn := range b.subscribers {
		listeners = append(listeners, fn)
	}
	b.mu.RUnlock()

	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now()
	}
	for _, fn := range listeners {
		func() {
			defer func() {
				_ = recover()
			}()
			fn(ev)
		}()
	}
}

// SubscriberCount 返回当前活跃订阅者数量。
func (b *EventBus) SubscriberCount() int {
	if b == nil {
		return 0
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.subscribers)
}
