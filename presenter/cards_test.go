package presenter

import (
	"errors"
	"testing"
)

func errorEvent(id string, sec int) Event {
	return Event{
		Kind: EventErrorRaised, At: at(sec),
		Error: &ErrorCard{
			ID: id, Category: ErrCatRateLimit,
			Title: "请求被限流（429）", Suggestion: "等一会儿再重试",
			DetailRef:  Ref{Kind: RefErrorRaw, ID: "raw-" + id, Preview: "HTTP 429 ..."},
			StatusCode: 429, Retryable: true,
		},
	}
}

func TestErrorCardLifecycle(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	v, _ = mustApply(t, r, v, errorEvent("e1", 1))
	if v.Errors[0].Status != ErrorActive || !v.Errors[0].Retryable {
		t.Fatalf("错误卡应活跃且可重试, got %+v", v.Errors[0])
	}
	// 重试动作收口。
	v, _, err := r.ApplyAction(v, Action{Kind: ActionRetryError, TargetID: "e1", At: at(2)})
	if err != nil {
		t.Fatalf("重试动作失败: %v", err)
	}
	if v.Errors[0].Status != ErrorRetried {
		t.Fatalf("应 retried, got %s", v.Errors[0].Status)
	}
	// 已收口的错误卡不复活、不重复处理。
	v, patches := mustApply(t, r, v, errorEvent("e1", 3))
	if len(patches) != 0 || v.Errors[0].Status != ErrorRetried {
		t.Fatal("已重试错误卡不得复活")
	}
	_, _, err = r.ApplyAction(v, Action{Kind: ActionDismissError, TargetID: "e1", At: at(4)})
	if !errors.Is(err, ErrNotPending) {
		t.Fatalf("重复处理应 ErrNotPending, got %v", err)
	}
}

func TestErrorCardNonRetryable(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	ev := errorEvent("e1", 1)
	ev.Error.Category = ErrCatAuth
	ev.Error.Retryable = false
	v, _ = mustApply(t, r, v, ev)
	_, _, err := r.ApplyAction(v, Action{Kind: ActionRetryError, TargetID: "e1", At: at(2)})
	if err == nil {
		t.Fatal("不可重试的错误卡重试动作应报错")
	}
	// 关闭可以。
	v, _, err = r.ApplyAction(v, Action{Kind: ActionDismissError, TargetID: "e1", At: at(3)})
	if err != nil || v.Errors[0].Status != ErrorDismissed {
		t.Fatalf("关闭应成功, err=%v status=%s", err, v.Errors[0].Status)
	}
}

func askEvent(id string, sec int) Event {
	return Event{
		Kind: EventAskRequested, At: at(sec),
		Ask: &AskCard{
			ID: id,
			Questions: []AskQuestion{
				{Question: "用哪种方案？", Options: []string{"A", "B"}},
				{Question: "范围？", Options: []string{"小", "大"}, MultiSelect: true},
			},
		},
	}
}

func TestAskCardLifecycle(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	v, _ = mustApply(t, r, v, askEvent("k1", 1))
	if v.Asks[0].Status != AskPending {
		t.Fatal("反问卡应 pending")
	}
	if v.Asks[0].Questions[0].ID != "q0" || v.Asks[0].Questions[1].ID != "q1" {
		t.Fatalf("问题 ID 应按位置补齐, got %+v", v.Asks[0].Questions)
	}
	// 答案不全显式报错。
	_, _, err := r.ApplyAction(v, Action{
		Kind: ActionAnswerAsk, TargetID: "k1", At: at(2),
		Answers: map[string]string{"q0": "A"},
	})
	if err == nil {
		t.Fatal("答案不全应报错")
	}
	v, _, err = r.ApplyAction(v, Action{
		Kind: ActionAnswerAsk, TargetID: "k1", At: at(3),
		Answers: map[string]string{"q0": "A", "q1": "小"},
	})
	if err != nil {
		t.Fatalf("回答失败: %v", err)
	}
	if v.Asks[0].Status != AskAnswered || v.Asks[0].Answers["q0"] != "A" {
		t.Fatalf("答案应回填, got %+v", v.Asks[0])
	}
	// 重复产生不复活已回答卡。
	v, patches := mustApply(t, r, v, askEvent("k1", 4))
	if len(patches) != 0 || v.Asks[0].Status != AskAnswered {
		t.Fatal("已回答反问卡不得复活")
	}
}

func TestReasoningFoldAndContentRefs(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	if !v.Reasoning.Folded || v.Reasoning.Present {
		t.Fatal("思考默认折叠且未出现")
	}
	// 思考引用落定（非 delta）：Present 置位，仍折叠。
	v, _ = mustApply(t, r, v, Event{
		Kind: EventContentRef, At: at(1), RefRole: RefRoleReasoning,
		Ref: &Ref{Kind: RefReasoning, ID: "think-1", Preview: "先想想…"},
	})
	if !v.Reasoning.Present || !v.Reasoning.Folded {
		t.Fatalf("思考应出现且保持折叠, got %+v", v.Reasoning)
	}
	// 展开/折叠动作。
	v, _, err := r.ApplyAction(v, Action{Kind: ActionToggleFold, At: at(2)})
	if err != nil || v.Reasoning.Folded {
		t.Fatalf("展开失败 err=%v folded=%v", err, v.Reasoning.Folded)
	}
	// 正文引用制：只带引用不带正文。
	v, _ = mustApply(t, r, v, Event{
		Kind: EventContentRef, At: at(3), RefRole: RefRoleAssistant,
		Ref: &Ref{Kind: RefMessage, ID: "msg-1", Preview: "答案开头", SizeBytes: 4096},
	})
	if v.AssistantRef.ID != "msg-1" || v.AssistantRef.SizeBytes != 4096 {
		t.Fatalf("助手引用应落定, got %+v", v.AssistantRef)
	}
}
