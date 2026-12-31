package presenter

import (
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"
)

// 抽象压测（1A 硬条件）：只用公开接口（Apply/ApplyAction/Patch）
// 写一个「薄渲染端」原型——它不读 TurnView 内部状态，只吃补丁
// 重建本地状态。若排队+主人打断、步骤树增量都能被同一补丁
// 抽象表达且与权威视图一致，抽象成立；写不出就改接口。
type thinRenderer struct {
	meta      TurnMeta
	approvals map[string]PendingApproval
	queue     map[string]QueuedItem
	steps     map[string]StepNode
	errors    map[string]ErrorCard
	asks      map[string]AskCard
	revision  int64
}

func newThinRenderer() *thinRenderer {
	return &thinRenderer{
		approvals: map[string]PendingApproval{},
		queue:     map[string]QueuedItem{},
		steps:     map[string]StepNode{},
		errors:    map[string]ErrorCard{},
		asks:      map[string]AskCard{},
	}
}

func (tr *thinRenderer) consume(t *testing.T, patches []Patch) {
	t.Helper()
	for _, p := range patches {
		if p.Revision < tr.revision {
			t.Fatalf("补丁 Revision 倒退: %d < %d", p.Revision, tr.revision)
		}
		tr.revision = p.Revision
		switch p.Op {
		case PatchMeta:
			if p.Meta == nil {
				t.Fatal("meta 补丁缺载荷")
			}
			tr.meta = *p.Meta
		case PatchRemove:
			switch p.Entity {
			case EntityApproval:
				delete(tr.approvals, p.ID)
			case EntityQueued:
				delete(tr.queue, p.ID)
			case EntityStep:
				delete(tr.steps, p.ID)
			case EntityError:
				delete(tr.errors, p.ID)
			case EntityAsk:
				delete(tr.asks, p.ID)
			}
		case PatchUpsert:
			switch p.Entity {
			case EntityApproval:
				tr.approvals[p.ID] = *p.Approval
			case EntityQueued:
				tr.queue[p.ID] = *p.Queued
			case EntityStep:
				tr.steps[p.ID] = *p.Step
			case EntityError:
				tr.errors[p.ID] = *p.Error
			case EntityAsk:
				tr.asks[p.ID] = *p.Ask
			}
		}
	}
}

// assertMatches 校验薄渲染端重建状态与权威视图逐项一致。
func (tr *thinRenderer) assertMatches(t *testing.T, v TurnView) {
	t.Helper()
	if tr.revision != v.Revision {
		t.Fatalf("渲染端 Revision %d != 视图 %d", tr.revision, v.Revision)
	}
	if len(tr.approvals) != len(v.Approvals) || len(tr.queue) != len(v.Queue) ||
		len(tr.steps) != len(v.Steps) || len(tr.errors) != len(v.Errors) ||
		len(tr.asks) != len(v.Asks) {
		t.Fatalf("实体数量不一致: renderer a=%d q=%d s=%d e=%d k=%d, view a=%d q=%d s=%d e=%d k=%d",
			len(tr.approvals), len(tr.queue), len(tr.steps), len(tr.errors), len(tr.asks),
			len(v.Approvals), len(v.Queue), len(v.Steps), len(v.Errors), len(v.Asks))
	}
	for _, a := range v.Approvals {
		if tr.approvals[a.ID].Status != a.Status {
			t.Fatalf("审批 %s 状态不一致", a.ID)
		}
	}
	for _, q := range v.Queue {
		if tr.queue[q.ID].Status != q.Status {
			t.Fatalf("排队 %s 状态不一致", q.ID)
		}
	}
	for _, s := range v.Steps {
		got := tr.steps[s.ID]
		if got.Status != s.Status || got.ParentID != s.ParentID || got.ParentMissing != s.ParentMissing {
			t.Fatalf("步骤 %s 不一致: %+v vs %+v", s.ID, got, s)
		}
	}
	if tr.meta.Phase != v.Phase || tr.meta.Outcome != v.Outcome {
		t.Fatalf("meta 不一致: %+v vs phase=%s outcome=%s", tr.meta, v.Phase, v.Outcome)
	}
	if (tr.meta.Preempt == nil) != (v.Preempt == nil) {
		t.Fatal("打断态 meta 不一致")
	}
}

func TestAbstractStressThinRenderer(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	tr := newThinRenderer()
	feed := func(ev Event) {
		var patches []Patch
		v, patches = mustApply(t, r, v, ev)
		tr.consume(t, patches)
		tr.assertMatches(t, v)
	}

	// 原型一：排队 + 主人打断（混排 drain、deferred）。
	feed(Event{Kind: EventTurnStarted, At: at(0), RunID: "run1"})
	feed(queuedEvent("q1", InputSteer, 1))
	feed(queuedEvent("q2", InputPreempt, 2))
	feed(queuedEvent("q3", InputFollowUp, 3))
	feed(Event{Kind: EventPreempted, At: at(4), Preempt: &PreemptState{
		Step: 2, ConsumedIDs: []string{"q1", "q2"}, DiscardedPartial: true,
	}})
	feed(Event{Kind: EventQueueDeferred, At: at(5), Reason: "interrupted", QueuedIDs: []string{"q3"}})

	// 原型二：步骤树增量（子先于父、全量 diff、父移除降级）。
	feed(stepEvent("c1", "p1", "子步骤", StepInProgress, 6))
	feed(stepEvent("p1", "", "父步骤", StepInProgress, 7))
	feed(Event{Kind: EventStepStatus, At: at(8), StepID: "c1", StepStatus: StepDone})
	feed(Event{Kind: EventStepsSnapshot, At: at(9), StepNodes: []StepNode{
		{ID: "p1", Title: "父步骤", Status: StepDone},
		{ID: "c1", ParentID: "p1", Title: "子步骤", Status: StepDone},
		{ID: "p2", Title: "收尾", Status: StepPending},
	}})
	feed(Event{Kind: EventStepRemoved, At: at(10), StepID: "p1"})

	// 审批/错误/反问同抽象收口。
	feed(approvalEvent("a1", 11))
	feed(errorEvent("e1", 12))
	feed(askEvent("k1", 13))
	var patches []Patch
	var err error
	v, patches, err = r.ApplyAction(v, Action{Kind: ActionApprove, TargetID: "a1", At: at(14)})
	if err != nil {
		t.Fatalf("批准失败: %v", err)
	}
	tr.consume(t, patches)
	tr.assertMatches(t, v)
	feed(Event{Kind: EventTurnFinished, At: at(15), Outcome: OutcomeInterrupted, Reason: "用户停止"})
}

// 负载压测：长轮次事件洪流下待处理项不丢、Revision 单调、
// 快照可往返。模拟 200 步全量清单反复更新 + 审批/队列 churn。
func TestLoadStressLongTurn(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn-long")
	sec := 0
	next := func() int { sec++; return sec }

	steps := make([]StepNode, 200)
	for i := range steps {
		steps[i] = StepNode{ID: fmt.Sprintf("st-%d", i), Title: fmt.Sprintf("步骤%d", i), Status: StepPending}
	}
	for round := 0; round < 50; round++ {
		for i := range steps {
			if i < (round+1)*4 {
				steps[i].Status = StepDone
			}
		}
		v, _ = mustApply(t, r, v, Event{
			Kind: EventStepsSnapshot, At: at(next()), StepNodes: steps,
		})
		// 每轮一对审批产生/解决、一对排队/消费。
		aid := fmt.Sprintf("a-%d", round)
		qid := fmt.Sprintf("q-%d", round)
		v, _ = mustApply(t, r, v, approvalEvent(aid, next()))
		v, _ = mustApply(t, r, v, resolvedEvent(aid, ApprovalApproved, next()))
		v, _ = mustApply(t, r, v, queuedEvent(qid, InputInject, next()))
		v, _ = mustApply(t, r, v, Event{
			Kind: EventInputConsumed, At: at(next()), QueuedID: qid, ConsumedHow: ConsumedInjected,
		})
	}
	if done, total := v.StepProgress(); done != 200 || total != 200 {
		t.Fatalf("200 步应全 done, got %d/%d", done, total)
	}
	if len(v.PendingApprovals()) != 0 || len(v.WaitingQueue()) != 0 {
		t.Fatal("churn 后不应残留待处理项")
	}
	snap := Snapshot(v)
	data, err := EncodeSnapshot(snap)
	if err != nil {
		t.Fatalf("长轮次快照编码失败: %v", err)
	}
	if _, err := DecodeSnapshot(data); err != nil {
		t.Fatalf("长轮次快照解码失败: %v", err)
	}
	t.Logf("长轮次: revision=%d 快照=%d 字节", v.Revision, len(data))
}

// 并发安全：同一 Reducer 并发归约不同视图（纯函数无共享状态）。
func TestReducerConcurrentUse(t *testing.T) {
	r := DefaultReducer()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			v := NewTurnView("s1", fmt.Sprintf("turn-%d", g))
			for i := 0; i < 200; i++ {
				next, _, err := r.Apply(v, stepEvent(
					fmt.Sprintf("s-%d", i%20), "", "步骤", StepInProgress, i))
				if err != nil {
					t.Errorf("并发归约失败: %v", err)
					return
				}
				v = next
			}
		}(g)
	}
	wg.Wait()
}

// 归约延迟 p95 ≤ 5ms（1A benchmark 叫停线）在大状态下成立。
func TestReduceLatencyP95(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	steps := make([]StepNode, 200)
	for i := range steps {
		steps[i] = StepNode{ID: fmt.Sprintf("st-%d", i), Title: "步骤", Status: StepPending}
	}
	v, _ = mustApply(t, r, v, Event{Kind: EventStepsSnapshot, At: at(1), StepNodes: steps})
	for i := 0; i < 32; i++ {
		v, _ = mustApply(t, r, v, approvalEvent(fmt.Sprintf("a-%d", i), 2+i))
	}

	const samples = 500
	durations := make([]time.Duration, 0, samples)
	for i := 0; i < samples; i++ {
		ev := Event{
			Kind: EventStepStatus, At: at(100 + i),
			StepID: fmt.Sprintf("st-%d", i%200), StepStatus: StepInProgress,
		}
		start := time.Now()
		next, _, err := r.Apply(v, ev)
		durations = append(durations, time.Since(start))
		if err != nil {
			t.Fatalf("归约失败: %v", err)
		}
		v = next
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p95 := durations[int(float64(samples)*0.95)]
	t.Logf("归约 p50=%v p95=%v max=%v", durations[samples/2], p95, durations[samples-1])
	if p95 > 5*time.Millisecond {
		t.Fatalf("归约 p95 %v 超过 5ms 叫停线", p95)
	}
}

func BenchmarkReduceStepStatus(b *testing.B) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	steps := make([]StepNode, 200)
	for i := range steps {
		steps[i] = StepNode{ID: fmt.Sprintf("st-%d", i), Title: "步骤", Status: StepPending}
	}
	v, _, _ = r.Apply(v, Event{Kind: EventStepsSnapshot, At: at(1), StepNodes: steps})
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		next, _, err := r.Apply(v, Event{
			Kind: EventStepStatus, At: at(2),
			StepID: fmt.Sprintf("st-%d", i%200), StepStatus: StepInProgress,
		})
		if err != nil {
			b.Fatal(err)
		}
		v = next
	}
}

func BenchmarkReduceStepsSnapshot(b *testing.B) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	steps := make([]StepNode, 200)
	for i := range steps {
		steps[i] = StepNode{ID: fmt.Sprintf("st-%d", i), Title: "步骤", Status: StepPending}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		steps[i%200].Status = StepDone
		next, _, err := r.Apply(v, Event{Kind: EventStepsSnapshot, At: at(2), StepNodes: steps})
		if err != nil {
			b.Fatal(err)
		}
		v = next
	}
}
