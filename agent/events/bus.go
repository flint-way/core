package events

import (
	"bytes"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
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
	// EventPresenter 携带 presenter 语义投影增量
	// （agent.PresenterUpdate：Patch/Reset 全量/快照）。
	// 仅在 Agent.EnablePresenter 后发布；未启用时事件流不变。
	EventPresenter EventType = "presenter"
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

const (
	// subscriberQueueSize 是每个订阅者的有界投递队列容量；满时
	// 新事件对该订阅者丢弃并计数，绝不阻塞 Publish（agent loop）。
	subscriberQueueSize = 256
	// publishGrace 是 Publish 等待单个「未滞后」订阅者完成投递的
	// 上限：正常订阅者（UI 转发/回调反馈入队等）在宽限内同步完成，
	// 保持既有同步语义；超时即标记滞后，后续 Publish 不再等待，
	// 事件经其专属队列异步串行投递，慢订阅者最多拖住 loop 一次宽限。
	publishGrace = 50 * time.Millisecond
)

type delivery struct {
	ev  Event
	ack chan struct{}
}

// subscriber 是单个订阅者的串行投递通道：专属 goroutine 保证
// 同一订阅者事件有序、panic 隔离，且慢回调只堵自己的队列。
type subscriber struct {
	fn         func(Event)
	queue      chan delivery
	done       chan struct{}
	lagging    atomic.Bool
	dropped    atomic.Int64
	workerGoid atomic.Int64 // 投递 goroutine id，供重入 Publish 检测
}

// currentGoid 返回当前 goroutine id（仅用于事件总线重入检测）。
func currentGoid() int64 {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	// 形如 "goroutine 123 [running]:"
	fields := bytes.Fields(buf[:n])
	if len(fields) < 2 {
		return -1
	}
	id, err := strconv.ParseInt(string(fields[1]), 10, 64)
	if err != nil {
		return -1
	}
	return id
}

func (s *subscriber) run() {
	s.workerGoid.Store(currentGoid())
	for {
		select {
		case <-s.done:
			return
		case d := <-s.queue:
			// 取消订阅后不再投递排队事件（ack 照常关闭防 Publish 误等）。
			select {
			case <-s.done:
				close(d.ack)
				return
			default:
			}
			start := time.Now()
			func() {
				defer func() { _ = recover() }()
				s.fn(d.ev)
			}()
			close(d.ack)
			// 仅当本次投递足够快且队列已排空才解除滞后；持续慢的
			// 订阅者保持滞后，Publish 对其始终零等待。
			if len(s.queue) == 0 && time.Since(start) < publishGrace/2 {
				s.lagging.Store(false)
			}
		}
	}
}

// EventBus 为并发安全、支持 panic 隔离的轻量级事件总线，供上层桥接统一订阅 Core 状态通知。
// Publish 不会被慢订阅者同步阻塞：每订阅者有界队列（满则丢弃+计数），
// 未滞后订阅者在 publishGrace 内同步完成投递以保持回调反馈语义。
type EventBus struct {
	mu          sync.RWMutex
	nextID      int64
	subscribers map[int64]*subscriber
	dropped     atomic.Int64
}

// NewEventBus 创建事件总线实例。
func NewEventBus() *EventBus {
	return &EventBus{
		subscribers: make(map[int64]*subscriber),
	}
}

// Subscribe 注册事件监听器，返回幂等的取消订阅函数。
// 取消后排队未投递的事件被丢弃，投递 goroutine 退出。
func (b *EventBus) Subscribe(fn func(Event)) (unsubscribe func()) {
	if b == nil || fn == nil {
		return func() {}
	}
	sub := &subscriber{
		fn:    fn,
		queue: make(chan delivery, subscriberQueueSize),
		done:  make(chan struct{}),
	}
	b.mu.Lock()
	if b.subscribers == nil {
		b.subscribers = make(map[int64]*subscriber)
	}
	b.nextID++
	id := b.nextID
	b.subscribers[id] = sub
	b.mu.Unlock()
	go sub.run()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subscribers, id)
			b.mu.Unlock()
			close(sub.done)
		})
	}
}

// Publish 广播事件给当前所有订阅者。慢订阅者只堵自己的有界队列：
// 首次超时后标记滞后，后续 Publish 对其零等待；队列满则丢弃并计数
// （见 DroppedEvents），loop 永不被无限阻塞。
func (b *EventBus) Publish(ev Event) {
	if b == nil {
		return
	}
	b.mu.RLock()
	if len(b.subscribers) == 0 {
		b.mu.RUnlock()
		return
	}
	subs := make([]*subscriber, 0, len(b.subscribers))
	for _, sub := range b.subscribers {
		subs = append(subs, sub)
	}
	b.mu.RUnlock()

	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now()
	}
	for _, sub := range subs {
		ack := make(chan struct{})
		select {
		case sub.queue <- delivery{ev: ev, ack: ack}:
		default:
			sub.dropped.Add(1)
			b.dropped.Add(1)
			continue
		}
		if sub.lagging.Load() {
			continue
		}
		// 重入：订阅者回调内再次 Publish（如 tool 事件回调里
		// EnqueueInput 触发 queue 事件）。等待自身 ack 会自死锁
		// 到宽限超时并误标滞后、错过注入窗口；对自身只入队不等待，
		// 当前回调返回后由 worker 串行投递。
		if gid := currentGoid(); gid > 0 && gid == sub.workerGoid.Load() {
			continue
		}
		timer := time.NewTimer(publishGrace)
		select {
		case <-ack:
			timer.Stop()
		case <-timer.C:
			sub.lagging.Store(true)
		}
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

// DroppedEvents 返回因订阅者队列满被丢弃的事件总数（慢订阅者指标）。
func (b *EventBus) DroppedEvents() int64 {
	if b == nil {
		return 0
	}
	return b.dropped.Load()
}
