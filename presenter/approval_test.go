package presenter

import (
	"errors"
	"testing"
)

// 1A 四结局：产生 → 批准/拒绝/超时/取消，队列序与阶段语义。
func TestApprovalFourOutcomes(t *testing.T) {
	r := DefaultReducer()
	outcomes := []ApprovalStatus{
		ApprovalApproved, ApprovalRejected, ApprovalTimedOut, ApprovalCancelled,
	}
	for _, outcome := range outcomes {
		v := NewTurnView("s1", "turn1")
		v, patches := mustApply(t, r, v, approvalEvent("a1", 1))
		if len(patches) == 0 {
			t.Fatalf("%s: 产生审批应有补丁", outcome)
		}
		head, ok := v.HeadApproval()
		if !ok || head.ID != "a1" || head.Status != ApprovalPending {
			t.Fatalf("%s: 队首应为待处理 a1, got %+v ok=%v", outcome, head, ok)
		}
		if v.Phase != PhaseWaitingConfirm {
			t.Fatalf("%s: 有待处理审批时阶段应为 waiting_confirm, got %s", outcome, v.Phase)
		}
		v, _ = mustApply(t, r, v, resolvedEvent("a1", outcome, 2))
		if len(v.PendingApprovals()) != 0 {
			t.Fatalf("%s: 结局后不应有待处理审批", outcome)
		}
		if v.Approvals[0].Status != outcome {
			t.Fatalf("结局应为 %s, got %s", outcome, v.Approvals[0].Status)
		}
		if v.Approvals[0].ResolvedAt != at(2) {
			t.Fatalf("%s: ResolvedAt 应记录结局时刻", outcome)
		}
	}
}

func TestApprovalQueueOrder(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	v, _ = mustApply(t, r, v, approvalEvent("a1", 1))
	v, _ = mustApply(t, r, v, approvalEvent("a2", 2))
	v, _ = mustApply(t, r, v, approvalEvent("a3", 3))
	pending := v.PendingApprovals()
	if len(pending) != 3 || pending[0].ID != "a1" || pending[2].ID != "a3" {
		t.Fatalf("队列序应为入队序, got %+v", pending)
	}
	// 先解决队尾，队首不变。
	v, _ = mustApply(t, r, v, resolvedEvent("a3", ApprovalApproved, 4))
	if head, _ := v.HeadApproval(); head.ID != "a1" {
		t.Fatalf("队首应仍为 a1, got %s", head.ID)
	}
}

func TestApprovalL2NeverRememberable(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	ev := approvalEvent("a1", 1)
	ev.Approval.RiskTier = RiskL2Critical
	ev.Approval.Rememberable = true // 产生端写错，归约必须纠正
	v, _ = mustApply(t, r, v, ev)
	if v.Approvals[0].Rememberable {
		t.Fatal("L2 审批 Rememberable 必须被强制纠正为 false")
	}
	// 动作回传带 Remember 也不能记住。
	v, _, err := r.ApplyAction(v, Action{Kind: ActionApprove, TargetID: "a1", Remember: true, At: at(2)})
	if err != nil {
		t.Fatalf("批准失败: %v", err)
	}
	if v.Approvals[0].Remembered {
		t.Fatal("L2 审批不得记录 Remembered")
	}
}

func TestApprovalRememberedOnlyOnApprove(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	v, _ = mustApply(t, r, v, approvalEvent("a1", 1))
	v, _, err := r.ApplyAction(v, Action{Kind: ActionApprove, TargetID: "a1", Remember: true, At: at(2)})
	if err != nil {
		t.Fatalf("批准失败: %v", err)
	}
	if !v.Approvals[0].Remembered || v.Approvals[0].Status != ApprovalApproved {
		t.Fatalf("L1 批准+记住应记录, got %+v", v.Approvals[0])
	}
	// 拒绝时 Remember 无效。
	v2 := NewTurnView("s1", "turn1")
	v2, _ = mustApply(t, r, v2, approvalEvent("a1", 1))
	ev := resolvedEvent("a1", ApprovalRejected, 2)
	ev.Remembered = true
	v2, _ = mustApply(t, r, v2, ev)
	if v2.Approvals[0].Remembered {
		t.Fatal("拒绝结局不得记录 Remembered")
	}
}

func TestApprovalOutOfOrderAndDuplicate(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	// 结局先于产生到达（乱序）：留墓碑，后到产生不复活。
	v, _ = mustApply(t, r, v, resolvedEvent("a1", ApprovalTimedOut, 5))
	v, patches := mustApply(t, r, v, approvalEvent("a1", 1))
	if len(patches) != 0 {
		t.Fatalf("已解决审批的迟到产生事件应无补丁, got %v", patches)
	}
	if v.Approvals[0].Status != ApprovalTimedOut {
		t.Fatalf("状态应保持 timed_out, got %s", v.Approvals[0].Status)
	}
	// 重复结局：首个为准。
	v, patches = mustApply(t, r, v, resolvedEvent("a1", ApprovalApproved, 6))
	if len(patches) != 0 || v.Approvals[0].Status != ApprovalTimedOut {
		t.Fatal("重复结局应幂等，首个结局为准")
	}
}

func TestApprovalExpiryListing(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	v, _ = mustApply(t, r, v, approvalEvent("a1", 1)) // 61s 过期
	v, _ = mustApply(t, r, v, approvalEvent("a2", 100))
	if got := v.ExpiredApprovals(at(30)); len(got) != 0 {
		t.Fatalf("未到期不应列出, got %v", got)
	}
	got := v.ExpiredApprovals(at(61))
	if len(got) != 1 || got[0] != "a1" {
		t.Fatalf("到期应只列 a1, got %v", got)
	}
}

func TestApprovalActionOnResolvedFailsVisibly(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	v, _ = mustApply(t, r, v, approvalEvent("a1", 1))
	v, _ = mustApply(t, r, v, resolvedEvent("a1", ApprovalTimedOut, 2))
	// 批准已超时的审批必须显式报错，不假装成功。
	_, _, err := r.ApplyAction(v, Action{Kind: ActionApprove, TargetID: "a1", At: at(3)})
	if !errors.Is(err, ErrNotPending) {
		t.Fatalf("应返回 ErrNotPending, got %v", err)
	}
	_, _, err = r.ApplyAction(v, Action{Kind: ActionApprove, TargetID: "nope", At: at(3)})
	if !errors.Is(err, ErrNotPending) {
		t.Fatalf("未知审批应返回 ErrNotPending, got %v", err)
	}
}

func TestTurnFinishedCancelsPendingApproval(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	v, _ = mustApply(t, r, v, approvalEvent("a1", 1))
	v, _ = mustApply(t, r, v, Event{Kind: EventTurnFinished, At: at(2), Outcome: OutcomeInterrupted, Reason: "用户停止"})
	if v.Approvals[0].Status != ApprovalCancelled {
		t.Fatalf("轮次结束应取消待处理审批, got %s", v.Approvals[0].Status)
	}
	if !v.Interrupted || v.Phase != PhaseIdle {
		t.Fatalf("中断结局应记录 Interrupted 且阶段 idle, got %+v", v)
	}
}
