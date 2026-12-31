package presenter

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// 冷热分离：delta 类事件显式拒绝，未知事件显式拒绝。
func TestColdHotSeparation(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	for _, kind := range []EventKind{"text_delta", "reasoning_delta", "token", "chunk"} {
		_, _, err := r.Apply(v, Event{Kind: kind, At: at(1)})
		if !errors.Is(err, ErrHotPathDelta) {
			t.Fatalf("delta 事件 %q 应 ErrHotPathDelta, got %v", kind, err)
		}
	}
	_, _, err := r.Apply(v, Event{Kind: EventKind("bogus"), At: at(1)})
	if !errors.Is(err, ErrUnknownEvent) {
		t.Fatalf("未知事件应 ErrUnknownEvent, got %v", err)
	}
	// 字段不完整显式拒绝。
	_, _, err = r.Apply(v, Event{Kind: EventApprovalRequested, At: at(1)})
	if !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("缺字段应 ErrInvalidEvent, got %v", err)
	}
}

// 纯函数：Apply 不修改入参；同序列重放结果确定一致。
func TestReducerPurityAndDeterminism(t *testing.T) {
	r := DefaultReducer()
	events := []Event{
		approvalEvent("a1", 1),
		queuedEvent("q1", InputPreempt, 2),
		stepEvent("s1", "", "调研", StepInProgress, 3),
		errorEvent("e1", 4),
	}
	base := NewTurnView("s1", "turn1")
	frozen := base.Clone()

	v1, p1, err := r.ApplyAll(base, events...)
	if err != nil {
		t.Fatalf("归约失败: %v", err)
	}
	if !reflect.DeepEqual(base, frozen) {
		t.Fatal("Apply 修改了入参视图（纯函数破坏）")
	}
	v2, p2, err := r.ApplyAll(NewTurnView("s1", "turn1"), events...)
	if err != nil {
		t.Fatalf("重放失败: %v", err)
	}
	if !reflect.DeepEqual(v1, v2) || !reflect.DeepEqual(p1, p2) {
		t.Fatal("同事件序列重放结果应完全一致")
	}
	// 补丁 Revision 单调递增且与视图版本对齐。
	last := int64(0)
	for _, p := range p1 {
		if p.Revision < last {
			t.Fatalf("补丁 Revision 应单调, got %d after %d", p.Revision, last)
		}
		last = p.Revision
	}
	if last != v1.Revision {
		t.Fatalf("末批补丁 Revision 应等于视图 Revision %d, got %d", v1.Revision, last)
	}
}

// 预览裁剪：长预览按 rune 上限裁剪，快照不存正文副本。
func TestPreviewCapping(t *testing.T) {
	r := NewReducer(Config{PreviewRunes: 10})
	v := NewTurnView("s1", "turn1")
	ev := approvalEvent("a1", 1)
	ev.Approval.Summary = strings.Repeat("长", 100)
	ev.Approval.ArgsRef.Preview = strings.Repeat("x", 100)
	v, _ = mustApply(t, r, v, ev)
	if got := len([]rune(v.Approvals[0].Summary)); got > 11 {
		t.Fatalf("摘要预览应裁剪到 10 rune+省略号, got %d", got)
	}
	if got := len([]rune(v.Approvals[0].ArgsRef.Preview)); got > 11 {
		t.Fatalf("参数预览应裁剪, got %d", got)
	}
}

// 容量有界：待处理超限显式报错且状态不变；已解决可淘汰。
func TestCapacityBounds(t *testing.T) {
	r := NewReducer(Config{MaxPendingApprovals: 2, MaxApprovals: 3})
	v := NewTurnView("s1", "turn1")
	v, _ = mustApply(t, r, v, approvalEvent("a1", 1))
	v, _ = mustApply(t, r, v, approvalEvent("a2", 2))
	next, _, err := r.Apply(v, approvalEvent("a3", 3))
	if !errors.Is(err, ErrCapacity) {
		t.Fatalf("待处理超限应 ErrCapacity, got %v", err)
	}
	if !reflect.DeepEqual(next, v) {
		t.Fatal("超限失败时视图应原样返回")
	}
	// 解决一个后可继续入队；总量超限淘汰已解决并发 remove。
	v, _ = mustApply(t, r, v, resolvedEvent("a1", ApprovalApproved, 4))
	v, _ = mustApply(t, r, v, approvalEvent("a3", 5))
	v, _ = mustApply(t, r, v, resolvedEvent("a2", ApprovalRejected, 6))
	v, patches := mustApply(t, r, v, approvalEvent("a4", 7))
	var removed bool
	for _, p := range patches {
		if p.Op == PatchRemove && p.Entity == EntityApproval && p.ID == "a1" {
			removed = true
		}
	}
	if !removed {
		t.Fatalf("总量超限应淘汰最旧已解决并 remove, patches=%+v", patches)
	}
	if len(v.Approvals) != 3 {
		t.Fatalf("总量应守住上限 3, got %d", len(v.Approvals))
	}
}
