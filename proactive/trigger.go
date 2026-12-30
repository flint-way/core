package proactive

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/flint-way/core/scheduler"
)

// EmitFunc 是触发源向 Engine 发射唤醒的回调，返回是否被接受
// （Engine 未运行或队列满时为 false）。
type EmitFunc func(Wakeup) bool

// Trigger 是主动唤醒的触发源。Start 应快速返回（内部自行起 goroutine
// 或仅登记 emit 回调），ctx 取消后触发源必须停止发射。
type Trigger interface {
	ID() string
	Kind() string
	Start(ctx context.Context, emit EmitFunc) error
}

// clockSetter 是可选接口：Engine 若配置了 Now 且触发源实现此接口，
// 会在 Start 前注入同一时钟，保证测试可确定性推进。
type clockSetter interface{ SetClock(now func() time.Time) }

// maxDedupEntries 是去重集容量上限：超限淘汰最旧条目，
// 防永久去重（window<=0）时 key 基数无界增长。
const maxDedupEntries = 4096

// dedupSet 是带窗口的去重集合：同一 key 在窗口内只放行一次。
// window <= 0 表示窗口内永久记住（仍受 maxDedupEntries 上限约束）。
type dedupSet struct {
	mu     sync.Mutex
	window time.Duration
	now    func() time.Time
	seen   map[string]time.Time
}

func newDedupSet(window time.Duration, now func() time.Time) *dedupSet {
	if now == nil {
		now = time.Now
	}
	return &dedupSet{window: window, now: now, seen: make(map[string]time.Time)}
}

// check 记录 key 并返回是否为首次（窗口内重复返回 false）。空 key 恒放行且不记录。
func (d *dedupSet) check(key string) bool {
	if key == "" {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	if d.window > 0 {
		for k, at := range d.seen {
			if now.Sub(at) > d.window {
				delete(d.seen, k)
			}
		}
	}
	if _, ok := d.seen[key]; ok {
		return false
	}
	for len(d.seen) >= maxDedupEntries {
		var oldestKey string
		var oldestAt time.Time
		for k, at := range d.seen {
			if oldestKey == "" || at.Before(oldestAt) {
				oldestKey, oldestAt = k, at
			}
		}
		delete(d.seen, oldestKey)
	}
	d.seen[key] = now
	return true
}

// emitter 保存 Start 时登记的 emit 回调，供 Push/Handler 等外部入口使用。
type emitter struct {
	mu   sync.RWMutex
	emit EmitFunc
	done <-chan struct{}
}

func (e *emitter) bind(ctx context.Context, emit EmitFunc) {
	e.mu.Lock()
	e.emit = emit
	e.done = ctx.Done()
	e.mu.Unlock()
}

// fire 发射唤醒；未 Start 或 ctx 已取消时返回 false。
func (e *emitter) fire(w Wakeup) bool {
	e.mu.RLock()
	emit, done := e.emit, e.done
	e.mu.RUnlock()
	if emit == nil {
		return false
	}
	select {
	case <-done:
		return false
	default:
	}
	return emit(w)
}

func (e *emitter) started() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.emit == nil {
		return false
	}
	select {
	case <-e.done:
		return false
	default:
		return true
	}
}

// ---- 时间触发源（Cron / Interval 共用轮询核心） ----

// timeTrigger 按 next 函数计算的时刻周期发射唤醒。
// 采用短周期轮询 + 可注入时钟，而非长 timer：假时钟推进后即可确定性触发，
// 且系统休眠/时钟跳变后不会补发风暴（错过的时刻直接跳到下一次）。
type timeTrigger struct {
	id     string
	kind   string
	reason string
	next   func(after time.Time) time.Time
	// first 若非零，作为首个触发时刻（Interval 的 FireImmediately 用）。
	first func(now time.Time) time.Time

	mu       sync.Mutex
	now      func() time.Time
	poll     time.Duration
	nextFire time.Time
}

func (t *timeTrigger) ID() string   { return t.id }
func (t *timeTrigger) Kind() string { return t.kind }

// SetClock 注入时钟（主要用于确定性测试）；Engine 也会自动注入。
func (t *timeTrigger) SetClock(now func() time.Time) {
	if now == nil {
		return
	}
	t.mu.Lock()
	t.now = now
	t.mu.Unlock()
}

// SetPollInterval 设置轮询间隔（默认 200ms；测试可用更小值）。
func (t *timeTrigger) SetPollInterval(d time.Duration) {
	if d <= 0 {
		return
	}
	t.mu.Lock()
	t.poll = d
	t.mu.Unlock()
}

// NextFire 返回当前计划的下一次触发时刻（未 Start 时为零值）。
func (t *timeTrigger) NextFire() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.nextFire
}

func (t *timeTrigger) clock() func() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.now == nil {
		return time.Now
	}
	return t.now
}

func (t *timeTrigger) Start(ctx context.Context, emit EmitFunc) error {
	nowFn := t.clock()
	t.mu.Lock()
	poll := t.poll
	if poll <= 0 {
		poll = 200 * time.Millisecond
	}
	if t.first != nil {
		t.nextFire = t.first(nowFn())
	} else {
		t.nextFire = t.next(nowFn())
	}
	t.mu.Unlock()

	go func() {
		ticker := time.NewTicker(poll)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			now := nowFn()
			t.mu.Lock()
			due := !t.nextFire.IsZero() && !now.Before(t.nextFire)
			scheduled := t.nextFire
			if due {
				t.nextFire = t.next(now)
			}
			t.mu.Unlock()
			if due {
				emit(Wakeup{
					TriggerID: t.id,
					Kind:      t.kind,
					Reason:    t.reason,
					DedupKey:  fmt.Sprintf("%s@%s", t.id, scheduled.Format(time.RFC3339)),
					At:        now,
					Metadata:  map[string]string{"scheduled_at": scheduled.Format(time.RFC3339)},
				})
			}
		}
	}()
	return nil
}

// CronTrigger 是基于 cron 表达式的定时触发源，复用 scheduler.ParseSchedule
// （支持 5 段 cron、@hourly/@daily/@weekly、@every <duration>）。
type CronTrigger struct {
	*timeTrigger
	spec  string
	sched scheduler.Schedule
}

// NewCronTrigger 创建 cron 触发源；reason 作为唤醒原因/给 agent 的任务说明。
func NewCronTrigger(id, spec, reason string) (*CronTrigger, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("proactive: trigger id 不能为空")
	}
	sched, err := scheduler.ParseSchedule(spec)
	if err != nil {
		return nil, fmt.Errorf("proactive: 无效调度表达式 %q: %w", spec, err)
	}
	return &CronTrigger{
		timeTrigger: &timeTrigger{id: id, kind: "cron", reason: reason, next: sched.Next},
		spec:        spec,
		sched:       sched,
	}, nil
}

// Spec 返回原始调度表达式。
func (t *CronTrigger) Spec() string { return t.spec }

// Next 返回 after 之后的下一次触发时刻（透传 scheduler.Schedule）。
func (t *CronTrigger) Next(after time.Time) time.Time { return t.sched.Next(after) }

// IntervalTrigger 是固定间隔触发源。
type IntervalTrigger struct {
	*timeTrigger
	interval time.Duration
}

// IntervalOption 配置 IntervalTrigger。
type IntervalOption func(*IntervalTrigger)

// WithFireImmediately 使触发源在 Start 后立即触发一次，之后按间隔周期触发。
func WithFireImmediately() IntervalOption {
	return func(t *IntervalTrigger) {
		t.first = func(now time.Time) time.Time { return now }
	}
}

// NewIntervalTrigger 创建间隔触发源；默认首次触发在 Start 后一个 interval。
func NewIntervalTrigger(id string, interval time.Duration, reason string, opts ...IntervalOption) (*IntervalTrigger, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("proactive: trigger id 不能为空")
	}
	if interval <= 0 {
		return nil, fmt.Errorf("proactive: interval 必须大于 0")
	}
	t := &IntervalTrigger{
		timeTrigger: &timeTrigger{
			id: id, kind: "interval", reason: reason,
			next: func(after time.Time) time.Time { return after.Add(interval) },
		},
		interval: interval,
	}
	for _, o := range opts {
		o(t)
	}
	return t, nil
}

// Interval 返回触发间隔。
func (t *IntervalTrigger) Interval() time.Duration { return t.interval }

// ---- 事件触发源 ----

// PushEvent 是外部推送给 EventTrigger 的事件。
type PushEvent struct {
	// Key 是去重键：同一 Key 在去重窗口内只唤醒一次；为空不去重。
	Key string
	// Reason 为空时用触发源的默认 reason。
	Reason   string
	Payload  string
	Metadata map[string]string
}

// EventTrigger 接收宿主 Push 的外部事件（如文件变化、IM 消息、
// Mailbox 转发）。未 Start（或已 Stop）时 Push 返回 false。
type EventTrigger struct {
	id     string
	reason string
	emit   emitter
	dedup  *dedupSet
}

// NewEventTrigger 创建事件触发源；dedupWindow <=0 表示去重键永久有效。
func NewEventTrigger(id, reason string, dedupWindow time.Duration) (*EventTrigger, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("proactive: trigger id 不能为空")
	}
	return &EventTrigger{id: id, reason: reason, dedup: newDedupSet(dedupWindow, nil)}, nil
}

func (t *EventTrigger) ID() string   { return t.id }
func (t *EventTrigger) Kind() string { return "event" }

// SetClock 注入去重窗口所用时钟。
func (t *EventTrigger) SetClock(now func() time.Time) {
	if now != nil {
		t.dedup.now = now
	}
}

// Start 实现 Trigger：仅登记 emit 回调。
func (t *EventTrigger) Start(ctx context.Context, emit EmitFunc) error {
	t.emit.bind(ctx, emit)
	return nil
}

// Push 推送一个事件；返回是否被接受（去重命中/未启动/队列满为 false）。
func (t *EventTrigger) Push(ev PushEvent) bool {
	if !t.emit.started() {
		return false
	}
	if !t.dedup.check(ev.Key) {
		return false
	}
	reason := ev.Reason
	if reason == "" {
		reason = t.reason
	}
	return t.emit.fire(Wakeup{
		TriggerID: t.id,
		Kind:      "event",
		Reason:    reason,
		Payload:   ev.Payload,
		DedupKey:  ev.Key,
		Metadata:  ev.Metadata,
	})
}

// ---- Webhook 触发源 ----

// WebhookTrigger 提供 http.Handler 入口，由宿主挂载到自己的 HTTP 服务
// （本包不监听端口）。可选 token 校验：请求头 X-Proactive-Token 或
// Authorization: Bearer <token>，常数时间比较。
//
// 请求体：Content-Type 为 application/json 时解析
// {"reason","payload","dedup_key","metadata"}；否则整段 body 作为 payload，
// dedup_key 可经查询参数 ?dedup_key= 传入。响应 JSON：
// 202 {"accepted":true} / 200 {"accepted":false,"duplicate":true} /
// 401 token 不符 / 405 非 POST / 503 Engine 未运行。
type WebhookTrigger struct {
	id     string
	reason string
	token  string
	emit   emitter
	dedup  *dedupSet
}

// WebhookOption 配置 WebhookTrigger。
type WebhookOption func(*WebhookTrigger)

// WithWebhookToken 设置校验 token（为空不校验）。
func WithWebhookToken(token string) WebhookOption {
	return func(t *WebhookTrigger) { t.token = token }
}

// WithWebhookDedupWindow 设置 dedup_key 去重窗口（默认永久）。
func WithWebhookDedupWindow(d time.Duration) WebhookOption {
	return func(t *WebhookTrigger) { t.dedup.window = d }
}

// NewWebhookTrigger 创建 webhook 触发源。
func NewWebhookTrigger(id, reason string, opts ...WebhookOption) (*WebhookTrigger, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("proactive: trigger id 不能为空")
	}
	t := &WebhookTrigger{id: id, reason: reason, dedup: newDedupSet(0, nil)}
	for _, o := range opts {
		o(t)
	}
	return t, nil
}

func (t *WebhookTrigger) ID() string   { return t.id }
func (t *WebhookTrigger) Kind() string { return "webhook" }

// SetClock 注入去重窗口所用时钟。
func (t *WebhookTrigger) SetClock(now func() time.Time) {
	if now != nil {
		t.dedup.now = now
	}
}

// Start 实现 Trigger：仅登记 emit 回调，HTTP 入口见 Handler。
func (t *WebhookTrigger) Start(ctx context.Context, emit EmitFunc) error {
	t.emit.bind(ctx, emit)
	return nil
}

type webhookBody struct {
	Reason   string            `json:"reason"`
	Payload  string            `json:"payload"`
	DedupKey string            `json:"dedup_key"`
	Metadata map[string]string `json:"metadata"`
}

const maxWebhookBody = 64 << 10

// Handler 返回可挂载到宿主 HTTP 服务的处理器。
func (t *WebhookTrigger) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON := func(status int, v map[string]any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(v)
		}
		if r.Method != http.MethodPost {
			writeJSON(http.StatusMethodNotAllowed, map[string]any{"accepted": false, "error": "method not allowed"})
			return
		}
		if t.token != "" {
			got := r.Header.Get("X-Proactive-Token")
			if got == "" {
				got = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			}
			if subtle.ConstantTimeCompare([]byte(got), []byte(t.token)) != 1 {
				writeJSON(http.StatusUnauthorized, map[string]any{"accepted": false, "error": "invalid token"})
				return
			}
		}
		if !t.emit.started() {
			writeJSON(http.StatusServiceUnavailable, map[string]any{"accepted": false, "error": "engine not running"})
			return
		}

		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBody))
		if err != nil {
			writeJSON(http.StatusRequestEntityTooLarge, map[string]any{"accepted": false, "error": "body too large"})
			return
		}
		body := webhookBody{Reason: t.reason, DedupKey: r.URL.Query().Get("dedup_key")}
		if strings.Contains(r.Header.Get("Content-Type"), "application/json") && len(raw) > 0 {
			var parsed webhookBody
			if err := json.Unmarshal(raw, &parsed); err != nil {
				writeJSON(http.StatusBadRequest, map[string]any{"accepted": false, "error": "invalid json"})
				return
			}
			body = parsed
			if body.Reason == "" {
				body.Reason = t.reason
			}
			if body.DedupKey == "" {
				body.DedupKey = r.URL.Query().Get("dedup_key")
			}
		} else {
			body.Payload = string(raw)
		}

		if !t.dedup.check(body.DedupKey) {
			writeJSON(http.StatusOK, map[string]any{"accepted": false, "duplicate": true})
			return
		}
		accepted := t.emit.fire(Wakeup{
			TriggerID: t.id,
			Kind:      "webhook",
			Reason:    body.Reason,
			Payload:   body.Payload,
			DedupKey:  body.DedupKey,
			Metadata:  body.Metadata,
		})
		if !accepted {
			writeJSON(http.StatusServiceUnavailable, map[string]any{"accepted": false, "error": "queue full or engine stopped"})
			return
		}
		writeJSON(http.StatusAccepted, map[string]any{"accepted": true})
	})
}

// ---- 后台任务完成触发源 ----

// TaskDoneTrigger 在后台任务完成时唤醒（如 DurableRun 里程碑完成、
// 长耗时工具任务结束）。同一 taskID 只唤醒一次（去重）。
type TaskDoneTrigger struct {
	id            string
	reason        string
	notifyOnError bool
	emit          emitter
	dedup         *dedupSet
}

// TaskDoneOption 配置 TaskDoneTrigger。
type TaskDoneOption func(*TaskDoneTrigger)

// WithNotifyOnError 控制任务失败时是否也唤醒（默认 true，错误信息进入 Payload）。
func WithNotifyOnError(v bool) TaskDoneOption {
	return func(t *TaskDoneTrigger) { t.notifyOnError = v }
}

// NewTaskDoneTrigger 创建任务完成触发源。
func NewTaskDoneTrigger(id, reason string, opts ...TaskDoneOption) (*TaskDoneTrigger, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("proactive: trigger id 不能为空")
	}
	t := &TaskDoneTrigger{id: id, reason: reason, notifyOnError: true, dedup: newDedupSet(0, nil)}
	for _, o := range opts {
		o(t)
	}
	return t, nil
}

func (t *TaskDoneTrigger) ID() string   { return t.id }
func (t *TaskDoneTrigger) Kind() string { return "task_done" }

// Start 实现 Trigger：仅登记 emit 回调。
func (t *TaskDoneTrigger) Start(ctx context.Context, emit EmitFunc) error {
	t.emit.bind(ctx, emit)
	return nil
}

// Done 报告任务完成并触发唤醒，返回是否被接受。
// result 作为 Payload；err 非 nil 且 notifyOnError 时 Payload 附带错误说明，
// Metadata["status"] 为 "error"（成功为 "ok"）。
func (t *TaskDoneTrigger) Done(taskID, result string, err error) bool {
	if !t.emit.started() {
		return false
	}
	if err != nil && !t.notifyOnError {
		// 仍登记去重，避免同一任务随后以成功重复唤醒语义混乱——不登记：
		// 失败被静默后允许宿主重试任务并以成功唤醒。
		return false
	}
	if !t.dedup.check(taskID) {
		return false
	}
	status := "ok"
	payload := result
	if err != nil {
		status = "error"
		if payload != "" {
			payload += "\n"
		}
		payload += "error: " + err.Error()
	}
	return t.emit.fire(Wakeup{
		TriggerID: t.id,
		Kind:      "task_done",
		Reason:    t.reason,
		Payload:   payload,
		DedupKey:  taskID,
		Metadata:  map[string]string{"task_id": taskID, "status": status},
	})
}

// Callback 返回可直接注册为后台任务完成回调的函数。
func (t *TaskDoneTrigger) Callback(taskID string) func(result string, err error) {
	return func(result string, err error) { t.Done(taskID, result, err) }
}
