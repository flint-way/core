package proactive

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Config 是 Engine 的配置。Runner 与 Deliverer 必填，其余有合理默认。
type Config struct {
	// Runner 宿主注入的 agent 运行（必填）。
	Runner Runner
	// Deliverer 宿主注入的通知投递（必填）。
	Deliverer Deliverer
	// Judge 打扰门控；为 nil 时用 NewRuleGate(Gate)。
	Judge Judge
	// Gate 是默认规则门控的配置（Judge 非 nil 时忽略）。
	Gate GateConfig
	// ContextProvider 记忆/目标上下文注入点，可为 nil。
	ContextProvider ContextProvider
	// Store 投递历史存储；为 nil 时用 NewMemoryStore(1000)（重启即失）。
	// 宿主应注入 NewFileStore 或 SQLite 实现以跨重启保留去重/限频
	// 状态，否则重启后同一内容/DedupKey 会被重复投递。
	Store Store
	// OnEvent 审计事件回调，同步调用；不应阻塞、不要在其中调用 Stop。
	OnEvent func(Event)
	// Debounce 是触发合并窗口：窗口内同一触发源的多次唤醒合并为一次运行
	//（Payload 拼接、Metadata["merged_count"] 记录合并数）。0 不合并。
	Debounce time.Duration
	// MaxRetries 是 Runner / Deliverer 失败后的额外重试次数（各自独立计数）。
	MaxRetries int
	// RetryBackoff 是重试退避基数（指数增长，上限 30s）；默认 200ms。
	RetryBackoff time.Duration
	// RunTimeout 是单次 Runner 调用的超时，0 不限。
	RunTimeout time.Duration
	// QueueSize 是唤醒队列容量，满时新唤醒被丢弃并审计；默认 64。
	QueueSize int
	// HistoryLimit 是每次门控判断读取的历史条数上限；默认 200。
	HistoryLimit int
	// TitleFunc 自定义投递标题；默认取 Wakeup.Reason 首行（截断 60 字）。
	TitleFunc func(w Wakeup, output string) string
	// Now 注入时钟（测试确定性）；同时注入给实现 SetClock 的触发源。
	Now func() time.Time
}

// Stats 是 Engine 的累计计数快照。
type Stats struct {
	Received   int64 // 入队接受的唤醒数
	Merged     int64 // 被 debounce 合并掉的唤醒数
	Suppressed int64 // 被门控抑制的次数
	Delivered  int64 // 成功投递次数
	Failed     int64 // Runner 或 Deliverer 重试耗尽次数
	Dropped    int64 // 队列满丢弃数
}

// Engine 串联触发源 → 上下文注入 → Runner → 门控 → 投递 → 历史记录。
// 单 worker 串行处理唤醒，保证门控历史判断的一致性；
// 所有公开方法并发安全。Start/Stop 幂等，Stop 后可再次 Start。
type Engine struct {
	cfg   Config
	judge Judge
	store Store
	now   func() time.Time

	mu       sync.Mutex
	triggers map[string]Trigger
	order    []string
	cancels  map[string]context.CancelFunc
	running  bool
	runCtx   context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	queue    chan Wakeup

	seq   atomic.Int64
	stats struct {
		received, merged, suppressed, delivered, failed, dropped atomic.Int64
	}
}

// NewEngine 创建 Engine 并校验必填项。
func NewEngine(cfg Config) (*Engine, error) {
	if cfg.Runner == nil {
		return nil, fmt.Errorf("proactive: Config.Runner 不能为空")
	}
	if cfg.Deliverer == nil {
		return nil, fmt.Errorf("proactive: Config.Deliverer 不能为空")
	}
	judge := cfg.Judge
	if judge == nil {
		judge = NewRuleGate(cfg.Gate)
	}
	store := cfg.Store
	if store == nil {
		store = NewMemoryStore(1000)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 64
	}
	if cfg.HistoryLimit <= 0 {
		cfg.HistoryLimit = 200
	}
	if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	}
	if cfg.RetryBackoff <= 0 {
		cfg.RetryBackoff = 200 * time.Millisecond
	}
	return &Engine{
		cfg: cfg, judge: judge, store: store, now: now,
		triggers: make(map[string]Trigger),
		cancels:  make(map[string]context.CancelFunc),
	}, nil
}

// AddTrigger 注册触发源；Engine 运行中注册会立即启动该触发源。
// ID 重复返回 error。
func (e *Engine) AddTrigger(t Trigger) error {
	if t == nil || strings.TrimSpace(t.ID()) == "" {
		return fmt.Errorf("proactive: trigger 不能为空且 ID 必填")
	}
	e.mu.Lock()
	if _, ok := e.triggers[t.ID()]; ok {
		e.mu.Unlock()
		return fmt.Errorf("proactive: trigger ID 重复: %s", t.ID())
	}
	e.triggers[t.ID()] = t
	e.order = append(e.order, t.ID())
	running, runCtx := e.running, e.runCtx
	e.mu.Unlock()
	if running {
		if err := e.startTrigger(runCtx, t); err != nil {
			e.RemoveTrigger(t.ID())
			return err
		}
	}
	return nil
}

// RemoveTrigger 注销触发源并停止其发射（取消其专属 ctx）。
func (e *Engine) RemoveTrigger(id string) bool {
	e.mu.Lock()
	if _, ok := e.triggers[id]; !ok {
		e.mu.Unlock()
		return false
	}
	delete(e.triggers, id)
	for i, x := range e.order {
		if x == id {
			e.order = append(e.order[:i], e.order[i+1:]...)
			break
		}
	}
	cancel := e.cancels[id]
	delete(e.cancels, id)
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return true
}

// Triggers 返回已注册触发源 ID（注册顺序）。
func (e *Engine) Triggers() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.order...)
}

func (e *Engine) startTrigger(parent context.Context, t Trigger) error {
	if cs, ok := t.(clockSetter); ok && e.cfg.Now != nil {
		cs.SetClock(e.cfg.Now)
	}
	ctx, cancel := context.WithCancel(parent)
	e.mu.Lock()
	e.cancels[t.ID()] = cancel
	e.mu.Unlock()
	if err := t.Start(ctx, e.emit); err != nil {
		cancel()
		e.audit(Event{Kind: EventTriggerError, TriggerID: t.ID(), Err: err})
		return fmt.Errorf("proactive: 启动触发源 %s 失败: %w", t.ID(), err)
	}
	return nil
}

// Start 启动 worker 与全部触发源。重复 Start 为 no-op。
// 任一触发源启动失败则回滚（停止 worker 与已启动触发源）并返回 error。
func (e *Engine) Start(ctx context.Context) error {
	e.mu.Lock()
	if e.running {
		e.mu.Unlock()
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	e.runCtx, e.cancel = runCtx, cancel
	e.queue = make(chan Wakeup, e.cfg.QueueSize)
	e.done = make(chan struct{})
	e.running = true
	triggers := make([]Trigger, 0, len(e.order))
	for _, id := range e.order {
		triggers = append(triggers, e.triggers[id])
	}
	done, queue := e.done, e.queue
	e.mu.Unlock()

	go e.worker(runCtx, queue, done)
	for _, t := range triggers {
		if err := e.startTrigger(runCtx, t); err != nil {
			e.Stop()
			return err
		}
	}
	return nil
}

// Stop 停止全部触发源与 worker 并等待退出；在途 Runner 的 ctx 被取消。
// 重复 Stop 为 no-op。Stop 后可再次 Start（去重集合与历史保留）。
func (e *Engine) Stop() {
	e.mu.Lock()
	if !e.running {
		e.mu.Unlock()
		return
	}
	e.running = false
	cancel, done := e.cancel, e.done
	e.cancel, e.runCtx, e.queue, e.done = nil, nil, nil, nil
	e.cancels = make(map[string]context.CancelFunc)
	e.mu.Unlock()
	cancel()
	<-done
}

// Running 返回 Engine 是否运行中。
func (e *Engine) Running() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running
}

// TriggerNow 手动发射一次唤醒（宿主可把 scheduler.RunnerFunc 接到这里）。
// Engine 未运行或队列满时返回 false。
func (e *Engine) TriggerNow(w Wakeup) bool {
	if w.Kind == "" {
		w.Kind = "manual"
	}
	return e.emit(w)
}

// History 查询投递历史（最新在前），limit <=0 用 Config.HistoryLimit。
func (e *Engine) History(ctx context.Context, limit int) ([]Delivery, error) {
	if limit <= 0 {
		limit = e.cfg.HistoryLimit
	}
	return e.store.Recent(ctx, limit)
}

// Stats 返回累计计数快照。
func (e *Engine) Stats() Stats {
	return Stats{
		Received:   e.stats.received.Load(),
		Merged:     e.stats.merged.Load(),
		Suppressed: e.stats.suppressed.Load(),
		Delivered:  e.stats.delivered.Load(),
		Failed:     e.stats.failed.Load(),
		Dropped:    e.stats.dropped.Load(),
	}
}

func (e *Engine) emit(w Wakeup) bool {
	e.mu.Lock()
	running, queue := e.running, e.queue
	e.mu.Unlock()
	if !running {
		return false
	}
	if w.ID == "" {
		w.ID = fmt.Sprintf("w-%d-%d", e.now().UnixNano(), e.seq.Add(1))
	}
	if w.At.IsZero() {
		w.At = e.now()
	}
	select {
	case queue <- w.Clone():
		e.stats.received.Add(1)
		e.audit(Event{Kind: EventReceived, WakeupID: w.ID, TriggerID: w.TriggerID, Detail: w.Reason})
		return true
	default:
		e.stats.dropped.Add(1)
		e.audit(Event{Kind: EventDropped, WakeupID: w.ID, TriggerID: w.TriggerID, Detail: "队列已满"})
		return false
	}
}

func (e *Engine) audit(ev Event) {
	if e.cfg.OnEvent == nil {
		return
	}
	if ev.At.IsZero() {
		ev.At = e.now()
	}
	e.cfg.OnEvent(ev)
}

func (e *Engine) worker(ctx context.Context, queue chan Wakeup, done chan struct{}) {
	defer close(done)
	var pending []Wakeup
	for {
		var w Wakeup
		if len(pending) > 0 {
			w, pending = pending[0], pending[1:]
		} else {
			select {
			case <-ctx.Done():
				return
			case w = <-queue:
			}
		}
		if e.cfg.Debounce > 0 {
			w, pending = e.collect(ctx, queue, w, pending)
		}
		if ctx.Err() != nil {
			return
		}
		e.process(ctx, w)
	}
}

// collect 在 debounce 窗口内合并同触发源唤醒，其余暂存 pending。
func (e *Engine) collect(ctx context.Context, queue chan Wakeup, first Wakeup, pending []Wakeup) (Wakeup, []Wakeup) {
	timer := time.NewTimer(e.cfg.Debounce)
	defer timer.Stop()
	merged := 0
	for {
		select {
		case <-ctx.Done():
			return first, pending
		case <-timer.C:
			if merged > 0 {
				if first.Metadata == nil {
					first.Metadata = map[string]string{}
				}
				first.Metadata["merged_count"] = fmt.Sprint(merged)
				e.stats.merged.Add(int64(merged))
				e.audit(Event{Kind: EventMerged, WakeupID: first.ID, TriggerID: first.TriggerID,
					Detail: fmt.Sprintf("合并 %d 次后续唤醒", merged)})
			}
			return first, pending
		case w := <-queue:
			if w.TriggerID != "" && w.TriggerID == first.TriggerID {
				merged++
				if w.Payload != "" {
					if first.Payload != "" {
						first.Payload += "\n"
					}
					first.Payload += w.Payload
				}
				if w.Reason != "" && w.Reason != first.Reason {
					first.Reason += "；" + w.Reason
				}
			} else {
				pending = append(pending, w)
			}
		}
	}
}

func (e *Engine) process(ctx context.Context, w Wakeup) {
	if e.cfg.ContextProvider != nil {
		text, err := callSafely(func() (string, error) { return e.cfg.ContextProvider.Provide(ctx, w) })
		if err != nil {
			e.audit(Event{Kind: EventContextError, WakeupID: w.ID, TriggerID: w.TriggerID, Err: err})
		} else {
			w.Context = text
		}
	}

	e.audit(Event{Kind: EventRunStarted, WakeupID: w.ID, TriggerID: w.TriggerID, Detail: w.Reason})
	output, err := e.runWithRetry(ctx, w)
	if err != nil {
		if ctx.Err() == nil {
			e.stats.failed.Add(1)
			e.audit(Event{Kind: EventRunFailed, WakeupID: w.ID, TriggerID: w.TriggerID, Err: err})
		}
		return
	}

	history, err := e.store.Recent(ctx, e.cfg.HistoryLimit)
	if err != nil {
		e.audit(Event{Kind: EventStoreError, WakeupID: w.ID, TriggerID: w.TriggerID, Err: err})
		history = nil
	}
	decision := e.judge.Judge(ctx, Candidate{Wakeup: w, Output: output, Now: e.now(), History: history})
	if !decision.Allow {
		e.stats.suppressed.Add(1)
		d := decision
		e.audit(Event{Kind: EventSuppressed, WakeupID: w.ID, TriggerID: w.TriggerID,
			Detail: decision.Reason, Decision: &d})
		return
	}

	body := strings.TrimSpace(output)
	source := w.TriggerID
	if source == "" {
		source = "manual"
	}
	delivery := Delivery{
		ID:        fmt.Sprintf("d-%d-%d", e.now().UnixNano(), e.seq.Add(1)),
		Title:     e.title(w, output),
		Body:      body,
		Source:    source,
		Kind:      w.Kind,
		WakeupID:  w.ID,
		DedupKey:  w.DedupKey,
		Hash:      ContentHash(body),
		CreatedAt: e.now(),
		Metadata:  w.Metadata,
	}
	if err := e.deliverWithRetry(ctx, delivery); err != nil {
		if ctx.Err() == nil {
			e.stats.failed.Add(1)
			d := delivery
			e.audit(Event{Kind: EventDeliveryFailed, WakeupID: w.ID, TriggerID: w.TriggerID, Delivery: &d, Err: err})
		}
		return
	}
	if err := e.store.Append(ctx, delivery); err != nil {
		e.audit(Event{Kind: EventStoreError, WakeupID: w.ID, TriggerID: w.TriggerID, Err: err})
	}
	e.stats.delivered.Add(1)
	d := delivery
	e.audit(Event{Kind: EventDelivered, WakeupID: w.ID, TriggerID: w.TriggerID, Delivery: &d})
}

func (e *Engine) title(w Wakeup, output string) string {
	if e.cfg.TitleFunc != nil {
		if t := strings.TrimSpace(e.cfg.TitleFunc(w, output)); t != "" {
			return t
		}
	}
	title := strings.TrimSpace(strings.SplitN(w.Reason, "\n", 2)[0])
	if title == "" {
		title = "主动通知"
	}
	if r := []rune(title); len(r) > 60 {
		title = string(r[:60]) + "…"
	}
	return title
}

func (e *Engine) runWithRetry(ctx context.Context, w Wakeup) (string, error) {
	var err error
	var out string
	for attempt := 0; attempt <= e.cfg.MaxRetries; attempt++ {
		if attempt > 0 && !e.sleep(ctx, attempt) {
			return "", ctx.Err()
		}
		runCtx := ctx
		var cancel context.CancelFunc
		if e.cfg.RunTimeout > 0 {
			runCtx, cancel = context.WithTimeout(ctx, e.cfg.RunTimeout)
		}
		out, err = callSafely(func() (string, error) { return e.cfg.Runner.Run(runCtx, w) })
		if cancel != nil {
			cancel()
		}
		if err == nil {
			return out, nil
		}
		if ctx.Err() != nil {
			return "", err
		}
	}
	return "", err
}

func (e *Engine) deliverWithRetry(ctx context.Context, d Delivery) error {
	var err error
	for attempt := 0; attempt <= e.cfg.MaxRetries; attempt++ {
		if attempt > 0 && !e.sleep(ctx, attempt) {
			return ctx.Err()
		}
		_, err = callSafely(func() (struct{}, error) { return struct{}{}, e.cfg.Deliverer.Deliver(ctx, d.Clone()) })
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
	}
	return err
}

// sleep 按指数退避等待，ctx 取消返回 false。
func (e *Engine) sleep(ctx context.Context, attempt int) bool {
	backoff := e.cfg.RetryBackoff << (attempt - 1)
	if backoff > 30*time.Second || backoff <= 0 {
		backoff = 30 * time.Second
	}
	timer := time.NewTimer(backoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// callSafely 把宿主回调的 panic 转为 error，避免拖垮 worker。
func callSafely[T any](fn func() (T, error)) (out T, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("proactive: 回调 panic: %v", r)
		}
	}()
	return fn()
}
