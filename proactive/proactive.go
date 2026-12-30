// Package proactive 实现「主动唤醒与投递」：在没有用户消息时，由定时、
// 外部事件、Webhook 或后台任务完成等触发源唤醒宿主注入的 agent run，
// 经打扰门控判断「是否值得打扰用户」后，再通过宿主注入的投递通道发出通知。
//
// 本包是纯库、零端侧耦合：不 import 任何 UI/通知/agent 实现，
// 所有与宿主的交互都经由小接口注入：
//
//   - Runner：宿主注入实际的 agent 运行（例如包装 agent.Agent.Run，
//     或 DurableRun 的 StartDurableRun/ResumeRun，把 Wakeup.Reason/Payload/
//     Context 拼成输入 prompt，返回要通知用户的文本；返回空字符串表示
//     「没什么可说的」，门控默认会抑制投递）。
//   - ContextProvider：记忆/目标上下文注入点。宿主可在此读取长期记忆、
//     用户目标、待办等，返回文本注入 Wakeup.Context 供 Runner 使用。
//   - Deliverer：宿主实现真实通知（系统通知、IM、邮件等）。也可实现为
//     multiagent.Mailbox.Send，把 Delivery 投进某个 agent 的收件箱，
//     由其 Subscribe 通道响应式唤醒——本包不直接依赖 Mailbox。
//   - Store：投递历史持久化接口，宿主可接 SQLite（实现 Append/Recent
//     即可）；不注入时使用内存实现 MemoryStore。
//   - Judge：打扰门控，默认规则实现见 RuleGate；宿主可注入 LLM 判断。
//
// 与既有包的衔接方式：
//
//   - scheduler：CronTrigger 直接复用 scheduler.ParseSchedule 解析
//     cron/@every/@daily 等表达式；反之，宿主也可把 scheduler 的
//     RunnerFunc 实现为调用 Engine.TriggerNow，让已有定时任务走
//     proactive 的门控与投递管线。两者不互相持有引用。
//   - agent DurableRun：把 Runner 实现为 StartDurableRun/ResumeRun 的
//     包装即可让主动唤醒成为可恢复的持久运行；后台里程碑/任务完成时
//     调用 TaskDoneTrigger.Done（或其 Callback）触发后续唤醒。
//   - multiagent Mailbox：见上 Deliverer；另外宿主可订阅
//     Mailbox.Subscribe 后把消息转发给 EventTrigger.Push，
//     使 agent 间消息成为主动唤醒的触发源。
//
// 典型用法：
//
//	eng, err := proactive.NewEngine(proactive.Config{
//	    Runner:    proactive.RunnerFunc(runAgent),
//	    Deliverer: proactive.DelivererFunc(notifyUser),
//	    Gate:      proactive.GateConfig{QuietHours: &proactive.QuietHours{StartHour: 23, EndHour: 7}},
//	})
//	cron, _ := proactive.NewCronTrigger("morning", "0 9 * * *", "生成今日简报")
//	eng.AddTrigger(cron)
//	eng.Start(ctx)
//	defer eng.Stop()
package proactive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"time"
)

// Wakeup 是一次主动唤醒请求：触发原因 + 载荷 + 注入的上下文。
type Wakeup struct {
	// ID 由 Engine 在为空时自动生成。
	ID string
	// TriggerID 是触发源 ID；手动 TriggerNow 时可为空。
	TriggerID string
	// Kind 是触发源类型：cron / interval / event / webhook / task_done / manual。
	Kind string
	// Reason 是唤醒原因，通常同时作为给 agent 的任务说明（prompt）。
	Reason string
	// Payload 是触发载荷（事件内容、webhook body、任务结果等）。
	Payload string
	// Context 由 ContextProvider 在运行前注入（记忆/目标等），触发源不应填写。
	Context string
	// DedupKey 是触发层去重键（同一触发源内相同 key 只唤醒一次，见各 Trigger）。
	DedupKey string
	// At 是触发时刻；为空时由 Engine 填当前时间。
	At time.Time
	// Metadata 是触发源附加信息（如 scheduled_at、task_id）。
	Metadata map[string]string
}

// Clone 返回 Wakeup 的深拷贝（Metadata 独立）。
func (w Wakeup) Clone() Wakeup {
	if w.Metadata != nil {
		cp := make(map[string]string, len(w.Metadata))
		for k, v := range w.Metadata {
			cp[k] = v
		}
		w.Metadata = cp
	}
	return w
}

// Runner 是宿主注入的 agent 运行：输入 Wakeup，返回要通知用户的文本。
// 返回空字符串（或纯空白）表示无事可报，默认门控会抑制投递。
type Runner interface {
	Run(ctx context.Context, w Wakeup) (string, error)
}

// RunnerFunc 把普通函数适配为 Runner。
type RunnerFunc func(ctx context.Context, w Wakeup) (string, error)

// Run 实现 Runner。
func (f RunnerFunc) Run(ctx context.Context, w Wakeup) (string, error) { return f(ctx, w) }

// ContextProvider 是记忆/目标上下文注入点：在 Runner 运行前被调用，
// 返回文本注入 Wakeup.Context。返回 error 时 Engine 记录审计事件并
// 在无上下文的情况下继续运行（不阻断唤醒）。
type ContextProvider interface {
	Provide(ctx context.Context, w Wakeup) (string, error)
}

// ContextProviderFunc 把普通函数适配为 ContextProvider。
type ContextProviderFunc func(ctx context.Context, w Wakeup) (string, error)

// Provide 实现 ContextProvider。
func (f ContextProviderFunc) Provide(ctx context.Context, w Wakeup) (string, error) {
	return f(ctx, w)
}

// Delivery 是一次实际投递给用户的通知。
type Delivery struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Body  string `json:"body"`
	// Source 是来源触发源 ID（手动触发时为 "manual" 或 Wakeup.TriggerID）。
	Source string `json:"source"`
	// Kind 是触发源类型，见 Wakeup.Kind。
	Kind string `json:"kind"`
	// WakeupID 是产生本次投递的唤醒 ID。
	WakeupID string `json:"wakeup_id"`
	// DedupKey 透传 Wakeup.DedupKey。
	DedupKey string `json:"dedup_key,omitempty"`
	// Hash 是 Body 规范化（TrimSpace）后的 SHA-256 十六进制摘要，供门控去重。
	Hash      string            `json:"hash"`
	CreatedAt time.Time         `json:"created_at"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

// Clone 返回 Delivery 的深拷贝。
func (d Delivery) Clone() Delivery {
	if d.Metadata != nil {
		cp := make(map[string]string, len(d.Metadata))
		for k, v := range d.Metadata {
			cp[k] = v
		}
		d.Metadata = cp
	}
	return d
}

// ContentHash 计算文本规范化后的去重摘要。
func ContentHash(s string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(s)))
	return hex.EncodeToString(sum[:])
}

// Deliverer 是宿主实现的通知投递通道（系统通知/IM/邮件/Mailbox 等）。
// 返回 error 时 Engine 按 Config.MaxRetries 重试；最终失败则不写入
// 投递历史（避免门控把未送达内容当作已投递而去重抑制）。
type Deliverer interface {
	Deliver(ctx context.Context, d Delivery) error
}

// DelivererFunc 把普通函数适配为 Deliverer。
type DelivererFunc func(ctx context.Context, d Delivery) error

// Deliver 实现 Deliverer。
func (f DelivererFunc) Deliver(ctx context.Context, d Delivery) error { return f(ctx, d) }

// Store 是投递历史持久化接口。宿主可接 SQLite 等实现；
// Engine 用 Recent 读取历史供门控判断（去重/限频/最小间隔）。
type Store interface {
	// Append 记录一次成功投递。
	Append(ctx context.Context, d Delivery) error
	// Recent 返回最近的投递记录，按 CreatedAt 倒序（最新在前）；
	// limit <= 0 表示全部。
	Recent(ctx context.Context, limit int) ([]Delivery, error)
}

// MemoryStore 是 Store 的内存实现，并发安全。
type MemoryStore struct {
	mu    sync.RWMutex
	max   int
	items []Delivery // 追加顺序（旧→新）
}

// NewMemoryStore 创建内存历史存储；max > 0 时只保留最近 max 条，<=0 不限。
func NewMemoryStore(max int) *MemoryStore { return &MemoryStore{max: max} }

// Append 实现 Store。
func (s *MemoryStore) Append(_ context.Context, d Delivery) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = append(s.items, d.Clone())
	if s.max > 0 && len(s.items) > s.max {
		s.items = append([]Delivery(nil), s.items[len(s.items)-s.max:]...)
	}
	return nil
}

// Recent 实现 Store，返回最新在前的拷贝。
func (s *MemoryStore) Recent(_ context.Context, limit int) ([]Delivery, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := len(s.items)
	if limit > 0 && limit < n {
		n = limit
	}
	out := make([]Delivery, 0, n)
	for i := len(s.items) - 1; i >= len(s.items)-n; i-- {
		out = append(out, s.items[i].Clone())
	}
	return out, nil
}

// Len 返回当前保存的投递条数。
func (s *MemoryStore) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.items)
}

// EventKind 是 Engine 审计事件类型。
type EventKind string

const (
	EventReceived       EventKind = "received"        // 收到唤醒并入队
	EventDropped        EventKind = "dropped"         // 队列满被丢弃
	EventMerged         EventKind = "merged"          // debounce 合并了后续唤醒
	EventContextError   EventKind = "context_error"   // ContextProvider 失败（继续运行）
	EventRunStarted     EventKind = "run_started"     // 开始执行 Runner
	EventRunFailed      EventKind = "run_failed"      // Runner 重试耗尽仍失败
	EventSuppressed     EventKind = "suppressed"      // 门控抑制投递
	EventDelivered      EventKind = "delivered"       // 投递成功并记录历史
	EventDeliveryFailed EventKind = "delivery_failed" // Deliverer 重试耗尽仍失败
	EventStoreError     EventKind = "store_error"     // 历史读写失败
	EventTriggerError   EventKind = "trigger_error"   // 触发源 Start 失败
)

// Event 是 Engine 的审计事件，经 Config.OnEvent 同步回调。
// OnEvent 不应阻塞，也不应在回调内调用 Engine.Stop（会与 worker 互等）。
type Event struct {
	Kind      EventKind
	WakeupID  string
	TriggerID string
	// Detail 是人类可读说明（抑制原因、合并数量等）。
	Detail string
	// Decision 在 EventSuppressed 时携带门控决策。
	Decision *Decision
	// Delivery 在 EventDelivered / EventDeliveryFailed 时携带投递内容。
	Delivery *Delivery
	Err      error
	At       time.Time
}
