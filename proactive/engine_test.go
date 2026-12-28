package proactive

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// recorder 记录投递与审计事件。
type recorder struct {
	mu         sync.Mutex
	deliveries []Delivery
	events     []Event
}

func (r *recorder) deliver(_ context.Context, d Delivery) error {
	r.mu.Lock()
	r.deliveries = append(r.deliveries, d)
	r.mu.Unlock()
	return nil
}
func (r *recorder) onEvent(ev Event) {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
}
func (r *recorder) delivered() []Delivery {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Delivery(nil), r.deliveries...)
}
func (r *recorder) kinds() []EventKind {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]EventKind, len(r.events))
	for i, ev := range r.events {
		out[i] = ev.Kind
	}
	return out
}
func (r *recorder) hasKind(k EventKind) bool {
	for _, x := range r.kinds() {
		if x == k {
			return true
		}
	}
	return false
}

func echoRunner(_ context.Context, w Wakeup) (string, error) {
	if w.Payload != "" {
		return "通知: " + w.Payload, nil
	}
	return "通知: " + w.Reason, nil
}

func newTestEngine(t *testing.T, cfg Config) (*Engine, *recorder) {
	t.Helper()
	rec := &recorder{}
	if cfg.Runner == nil {
		cfg.Runner = RunnerFunc(echoRunner)
	}
	if cfg.Deliverer == nil {
		cfg.Deliverer = DelivererFunc(rec.deliver)
	}
	if cfg.OnEvent == nil {
		cfg.OnEvent = rec.onEvent
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eng.Stop)
	return eng, rec
}

func TestEngineValidation(t *testing.T) {
	if _, err := NewEngine(Config{}); err == nil {
		t.Fatal("missing runner/deliverer must error")
	}
	if _, err := NewEngine(Config{Runner: RunnerFunc(echoRunner)}); err == nil {
		t.Fatal("missing deliverer must error")
	}
}

func TestEngineDeliverFlowWithContext(t *testing.T) {
	var gotContext atomic.Value
	eng, rec := newTestEngine(t, Config{
		Runner: RunnerFunc(func(_ context.Context, w Wakeup) (string, error) {
			gotContext.Store(w.Context)
			return "今日简报正文", nil
		}),
		ContextProvider: ContextProviderFunc(func(_ context.Context, _ Wakeup) (string, error) {
			return "记忆: 用户关注 Go 框架；目标: 完成重构", nil
		}),
	})
	if eng.TriggerNow(Wakeup{Reason: "简报"}) {
		t.Fatal("trigger before start must reject")
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(context.Background()); err != nil { // 幂等
		t.Fatal(err)
	}
	if !eng.TriggerNow(Wakeup{Reason: "生成今日简报\n细节忽略", DedupKey: "k1"}) {
		t.Fatal("trigger must accept")
	}
	waitFor(t, "delivery", func() bool { return len(rec.delivered()) == 1 })
	d := rec.delivered()[0]
	if d.Body != "今日简报正文" || d.Title != "生成今日简报" || d.Source != "manual" ||
		d.Kind != "manual" || d.DedupKey != "k1" || d.Hash != ContentHash(d.Body) || d.CreatedAt.IsZero() {
		t.Fatalf("delivery wrong: %+v", d)
	}
	if gotContext.Load() != "记忆: 用户关注 Go 框架；目标: 完成重构" {
		t.Fatalf("context not injected: %v", gotContext.Load())
	}
	hist, err := eng.History(context.Background(), 10)
	if err != nil || len(hist) != 1 || hist[0].ID != d.ID {
		t.Fatalf("history wrong: %v %+v", err, hist)
	}
	for _, k := range []EventKind{EventReceived, EventRunStarted, EventDelivered} {
		if !rec.hasKind(k) {
			t.Fatalf("missing audit event %s in %v", k, rec.kinds())
		}
	}
	if st := eng.Stats(); st.Received != 1 || st.Delivered != 1 {
		t.Fatalf("stats wrong: %+v", st)
	}
}

func TestEngineSuppressEmptyAndDuplicate(t *testing.T) {
	outputs := []string{"", "同一内容", "同一内容", "新内容"}
	var idx atomic.Int64
	eng, rec := newTestEngine(t, Config{
		Runner: RunnerFunc(func(_ context.Context, _ Wakeup) (string, error) {
			return outputs[idx.Add(1)-1], nil
		}),
	})
	_ = eng.Start(context.Background())
	for i := 0; i < 4; i++ {
		eng.TriggerNow(Wakeup{Reason: fmt.Sprint(i)})
		waitFor(t, "processed", func() bool {
			st := eng.Stats()
			return st.Delivered+st.Suppressed == int64(i+1)
		})
	}
	if len(rec.delivered()) != 2 {
		t.Fatalf("delivered=%d want 2", len(rec.delivered()))
	}
	if st := eng.Stats(); st.Suppressed != 2 {
		t.Fatalf("suppressed=%d want 2", st.Suppressed)
	}
}

func TestEngineQuietHoursGate(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 28, 23, 30, 0, 0, time.UTC))
	eng, rec := newTestEngine(t, Config{
		Now:  clock.Now,
		Gate: GateConfig{QuietHours: &QuietHours{StartHour: 23, EndHour: 7}},
	})
	_ = eng.Start(context.Background())
	eng.TriggerNow(Wakeup{Reason: "深夜提醒", Payload: "x"})
	waitFor(t, "suppressed", func() bool { return eng.Stats().Suppressed == 1 })
	if len(rec.delivered()) != 0 {
		t.Fatal("must not deliver in quiet hours")
	}
	clock.Set(time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC))
	eng.TriggerNow(Wakeup{Reason: "晨间提醒", Payload: "x"})
	waitFor(t, "delivered after quiet", func() bool { return len(rec.delivered()) == 1 })
}

func TestEngineDebounceMerge(t *testing.T) {
	var runs atomic.Int64
	var payloads sync.Map
	eng, rec := newTestEngine(t, Config{
		Debounce: 50 * time.Millisecond,
		Runner: RunnerFunc(func(_ context.Context, w Wakeup) (string, error) {
			runs.Add(1)
			payloads.Store(w.TriggerID, w.Payload)
			return "合并通知 " + w.TriggerID + " " + w.Payload, nil
		}),
	})
	_ = eng.Start(context.Background())
	for _, p := range []string{"a", "b", "c"} {
		eng.TriggerNow(Wakeup{TriggerID: "src1", Reason: "变化", Payload: p})
	}
	eng.TriggerNow(Wakeup{TriggerID: "src2", Reason: "其他", Payload: "z"})
	waitFor(t, "two deliveries", func() bool { return len(rec.delivered()) == 2 })
	if runs.Load() != 2 {
		t.Fatalf("runs=%d want 2 (src1 merged into one)", runs.Load())
	}
	p, _ := payloads.Load("src1")
	if p != "a\nb\nc" {
		t.Fatalf("merged payload=%q want a\\nb\\nc", p)
	}
	if st := eng.Stats(); st.Merged != 2 {
		t.Fatalf("merged=%d want 2", st.Merged)
	}
	if !rec.hasKind(EventMerged) {
		t.Fatal("missing merged audit event")
	}
}

func TestEngineRetryRunnerThenSuccess(t *testing.T) {
	var attempts atomic.Int64
	eng, rec := newTestEngine(t, Config{
		MaxRetries:   2,
		RetryBackoff: time.Millisecond,
		Runner: RunnerFunc(func(_ context.Context, _ Wakeup) (string, error) {
			if attempts.Add(1) < 3 {
				return "", errors.New("transient")
			}
			return "最终成功", nil
		}),
	})
	_ = eng.Start(context.Background())
	eng.TriggerNow(Wakeup{Reason: "x"})
	waitFor(t, "delivery after retries", func() bool { return len(rec.delivered()) == 1 })
	if attempts.Load() != 3 {
		t.Fatalf("attempts=%d want 3", attempts.Load())
	}
}

func TestEngineRunnerPanicAndExhaustedRetries(t *testing.T) {
	var mode atomic.Int64
	eng, rec := newTestEngine(t, Config{
		MaxRetries:   1,
		RetryBackoff: time.Millisecond,
		Runner: RunnerFunc(func(_ context.Context, w Wakeup) (string, error) {
			if mode.Load() == 0 {
				panic("boom")
			}
			return "恢复了 " + w.Payload, nil
		}),
	})
	_ = eng.Start(context.Background())
	eng.TriggerNow(Wakeup{Reason: "x"})
	waitFor(t, "run failed", func() bool { return eng.Stats().Failed == 1 })
	if !rec.hasKind(EventRunFailed) {
		t.Fatal("missing run_failed event")
	}
	mode.Store(1)
	eng.TriggerNow(Wakeup{Reason: "y", Payload: "p"})
	waitFor(t, "delivery after panic", func() bool { return len(rec.delivered()) == 1 })
}

func TestEngineDeliveryFailureNotRecorded(t *testing.T) {
	var deliverAttempts atomic.Int64
	eng, rec := newTestEngine(t, Config{
		MaxRetries:   1,
		RetryBackoff: time.Millisecond,
		Deliverer: DelivererFunc(func(_ context.Context, _ Delivery) error {
			deliverAttempts.Add(1)
			return errors.New("channel down")
		}),
	})
	_ = eng.Start(context.Background())
	eng.TriggerNow(Wakeup{Reason: "x", Payload: "p"})
	waitFor(t, "delivery failed", func() bool { return eng.Stats().Failed == 1 })
	if deliverAttempts.Load() != 2 {
		t.Fatalf("deliver attempts=%d want 2", deliverAttempts.Load())
	}
	hist, _ := eng.History(context.Background(), 10)
	if len(hist) != 0 {
		t.Fatalf("failed delivery must not be recorded: %+v", hist)
	}
	if !rec.hasKind(EventDeliveryFailed) {
		t.Fatal("missing delivery_failed event")
	}
}

func TestEngineContextProviderErrorContinues(t *testing.T) {
	eng, rec := newTestEngine(t, Config{
		ContextProvider: ContextProviderFunc(func(_ context.Context, _ Wakeup) (string, error) {
			return "", errors.New("memory down")
		}),
	})
	_ = eng.Start(context.Background())
	eng.TriggerNow(Wakeup{Reason: "x", Payload: "p"})
	waitFor(t, "delivery despite context error", func() bool { return len(rec.delivered()) == 1 })
	if !rec.hasKind(EventContextError) {
		t.Fatal("missing context_error event")
	}
}

func TestEngineLifecycleAndTriggerManagement(t *testing.T) {
	eng, rec := newTestEngine(t, Config{})
	ev, _ := NewEventTrigger("ev", "事件", 0)
	if err := eng.AddTrigger(ev); err != nil {
		t.Fatal(err)
	}
	if err := eng.AddTrigger(ev); err == nil {
		t.Fatal("duplicate trigger id must error")
	}
	if got := eng.Triggers(); len(got) != 1 || got[0] != "ev" {
		t.Fatalf("triggers=%v", got)
	}
	_ = eng.Start(context.Background())
	if !ev.Push(PushEvent{Key: "1", Payload: "p1"}) {
		t.Fatal("push must accept while running")
	}
	waitFor(t, "event delivery", func() bool { return len(rec.delivered()) == 1 })
	if rec.delivered()[0].Source != "ev" {
		t.Fatalf("source=%s want ev", rec.delivered()[0].Source)
	}

	// 运行中新增触发源立即生效；移除后不再发射。
	ev2, _ := NewEventTrigger("ev2", "事件2", 0)
	if err := eng.AddTrigger(ev2); err != nil {
		t.Fatal(err)
	}
	if !ev2.Push(PushEvent{Payload: "p2"}) {
		t.Fatal("dynamically added trigger must work")
	}
	waitFor(t, "second delivery", func() bool { return len(rec.delivered()) == 2 })
	if !eng.RemoveTrigger("ev2") || eng.RemoveTrigger("ev2") {
		t.Fatal("remove semantics wrong")
	}
	if ev2.Push(PushEvent{Payload: "p3"}) {
		t.Fatal("removed trigger must not fire")
	}

	eng.Stop()
	eng.Stop() // 幂等
	if eng.Running() || eng.TriggerNow(Wakeup{Reason: "x"}) {
		t.Fatal("stopped engine must reject")
	}
	// 重启后触发源与历史保留（去重仍生效：相同内容被抑制）。
	_ = eng.Start(context.Background())
	if !ev.Push(PushEvent{Key: "2", Payload: "p1"}) {
		t.Fatal("push after restart must accept")
	}
	waitFor(t, "duplicate suppressed after restart", func() bool { return eng.Stats().Suppressed == 1 })
	eng.Stop()
}

func TestEngineConcurrentTriggerNow(t *testing.T) {
	eng, rec := newTestEngine(t, Config{QueueSize: 128})
	_ = eng.Start(context.Background())
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			eng.TriggerNow(Wakeup{Reason: "并发", Payload: fmt.Sprintf("p-%d", i)})
		}(i)
	}
	wg.Wait()
	waitFor(t, "50 deliveries", func() bool { return len(rec.delivered()) == 50 })
	seen := map[string]bool{}
	for _, d := range rec.delivered() {
		if seen[d.Body] {
			t.Fatalf("duplicate body %q", d.Body)
		}
		seen[d.Body] = true
		if !strings.HasPrefix(d.Body, "通知: p-") {
			t.Fatalf("unexpected body %q", d.Body)
		}
	}
}

func TestEngineCustomJudgeAndStore(t *testing.T) {
	store := NewMemoryStore(0)
	eng, rec := newTestEngine(t, Config{
		Store: store,
		Judge: JudgeFunc(func(_ context.Context, c Candidate) Decision {
			if strings.Contains(c.Output, "重要") {
				return Decision{Allow: true, Code: "important", Reason: "LLM 判断重要"}
			}
			return Decision{Code: "trivial", Reason: "不重要"}
		}),
		Runner: RunnerFunc(func(_ context.Context, w Wakeup) (string, error) { return w.Payload, nil }),
	})
	_ = eng.Start(context.Background())
	eng.TriggerNow(Wakeup{Reason: "a", Payload: "琐事"})
	eng.TriggerNow(Wakeup{Reason: "b", Payload: "重要事项"})
	waitFor(t, "custom judge delivery", func() bool { return len(rec.delivered()) == 1 })
	if rec.delivered()[0].Body != "重要事项" || store.Len() != 1 {
		t.Fatalf("delivered=%+v store=%d", rec.delivered(), store.Len())
	}
}
