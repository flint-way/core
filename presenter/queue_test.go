package presenter

import "testing"

func queuedEvent(id string, mode InputMode, sec int) Event {
	return Event{
		Kind: EventInputQueued, At: at(sec),
		Queued: &QueuedItem{
			ID: id, Mode: mode,
			Ref: Ref{Kind: RefMessage, ID: "msg-" + id, Preview: "排队消息 " + id},
		},
	}
}

func TestQueueLifecycle(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	v, _ = mustApply(t, r, v, queuedEvent("q1", InputSteer, 1))
	v, _ = mustApply(t, r, v, queuedEvent("q2", InputFollowUp, 2))
	if len(v.WaitingQueue()) != 2 {
		t.Fatalf("应有 2 条排队, got %d", len(v.WaitingQueue()))
	}
	v, _ = mustApply(t, r, v, Event{
		Kind: EventInputConsumed, At: at(3), QueuedID: "q1", ConsumedHow: ConsumedSteered,
	})
	if v.Queue[0].Status != QueuedConsumed || v.Queue[0].ConsumedHow != ConsumedSteered {
		t.Fatalf("q1 应被 steer 消费, got %+v", v.Queue[0])
	}
	// 重复入队不复活已消费项。
	v, patches := mustApply(t, r, v, queuedEvent("q1", InputSteer, 4))
	if len(patches) != 0 || v.Queue[0].Status != QueuedConsumed {
		t.Fatal("已消费排队项不得复活")
	}
	// 未知模式归一为 inject（与 core 同口径）。
	v, _ = mustApply(t, r, v, queuedEvent("q3", InputMode("bogus"), 5))
	if v.Queue[2].Mode != InputInject {
		t.Fatalf("未知模式应归一 inject, got %s", v.Queue[2].Mode)
	}
}

// 主人打断：混排 drain 一条不漏、半截丢弃标记、清理计数。
func TestPreemptMixedQueue(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	v, _ = mustApply(t, r, v, queuedEvent("q1", InputSteer, 1))
	v, _ = mustApply(t, r, v, queuedEvent("q2", InputPreempt, 2))
	v, _ = mustApply(t, r, v, queuedEvent("q3", InputFollowUp, 3))
	v, patches := mustApply(t, r, v, Event{
		Kind: EventPreempted, At: at(4),
		Preempt: &PreemptState{
			Step: 3, ConsumedIDs: []string{"q1", "q2"},
			DiscardedPartial: true, ClearedQueueCount: 0,
		},
	})
	if v.Queue[0].Status != QueuedConsumed || v.Queue[1].Status != QueuedConsumed {
		t.Fatalf("drain 项应全部消费, got %+v", v.Queue)
	}
	if v.Queue[2].Status != QueuedWaiting {
		t.Fatal("未 drain 的 followup 应继续排队")
	}
	if v.Preempt == nil || !v.Preempt.DiscardedPartial || v.Preempt.Step != 3 {
		t.Fatalf("打断态应记录丢弃半截与步数, got %+v", v.Preempt)
	}
	if v.Phase != PhasePreempting {
		t.Fatalf("阶段应为 preempting, got %s", v.Phase)
	}
	// 补丁应含两条 queued upsert + 一条 meta。
	var queued, meta int
	for _, p := range patches {
		switch p.Entity {
		case EntityQueued:
			queued++
		case EntityTurn:
			meta++
		}
	}
	if queued != 2 || meta != 1 {
		t.Fatalf("补丁应为 2 queued + 1 meta, got queued=%d meta=%d", queued, meta)
	}
}

// 本轮结束队列未消费：deferred 标记 + 出口原因，绝不消失。
func TestQueueDeferred(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	v, _ = mustApply(t, r, v, queuedEvent("q1", InputFollowUp, 1))
	v, _ = mustApply(t, r, v, queuedEvent("q2", InputFollowUp, 2))
	v, _ = mustApply(t, r, v, Event{
		Kind: EventQueueDeferred, At: at(3), Reason: "completed",
		QueuedIDs: []string{"q1", "q2"},
	})
	if len(v.DeferredQueue()) != 2 {
		t.Fatalf("两条都应 deferred, got %+v", v.Queue)
	}
	if v.DeferredReason != "completed" {
		t.Fatalf("出口原因应记录, got %q", v.DeferredReason)
	}
	// deferred 项仍可被用户取消。
	v, _, err := r.ApplyAction(v, Action{Kind: ActionCancelQueued, TargetID: "q1", At: at(4)})
	if err != nil {
		t.Fatalf("取消 deferred 项失败: %v", err)
	}
	if v.Queue[0].Status != QueuedCleared {
		t.Fatalf("q1 应 cleared, got %s", v.Queue[0].Status)
	}
}

func TestInterruptedState(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	v, _ = mustApply(t, r, v, Event{Kind: EventInterrupted, At: at(1), Reason: "用户停止"})
	if !v.Interrupted || v.InterruptReason != "用户停止" {
		t.Fatalf("中断态应记录, got %+v", v)
	}
	// 快照保留中断语义（历史渲染「已被打断」标记的数据来源）。
	snap := Snapshot(v)
	if !snap.Interrupted || snap.InterruptReason != "用户停止" {
		t.Fatal("快照应保留中断态")
	}
}
