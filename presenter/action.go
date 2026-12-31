package presenter

import (
	"context"
	"fmt"
	"time"
)

// ActionKind 是用户在端侧做出的决策动作。presenter 只校验与
// 归约动作语义，不执行工具——执行由 core 经 ActionHandler 完成。
type ActionKind string

const (
	ActionApprove      ActionKind = "approve"
	ActionReject       ActionKind = "reject"
	ActionAnswerAsk    ActionKind = "answer_ask"
	ActionRetryError   ActionKind = "retry_error"
	ActionDismissError ActionKind = "dismiss_error"
	ActionCancelQueued ActionKind = "cancel_queued"
	ActionToggleFold   ActionKind = "toggle_reasoning_fold"
)

// Action 是一次用户决策。Remember 仅对可记住的审批有效
// （L2 强制忽略）；Answers 按问题 ID 对账。
type Action struct {
	Kind     ActionKind        `json:"kind"`
	TargetID string            `json:"target_id,omitempty"`
	Reason   string            `json:"reason,omitempty"`
	Remember bool              `json:"remember,omitempty"`
	Answers  map[string]string `json:"answers,omitempty"`
	At       time.Time         `json:"at,omitempty"`
}

// ActionHandler 是动作回传接口：端侧把用户决策交给 core 执行
// （批准后真正跑工具、回答后唤醒等待中的 loop 等）。三端共用
// 同一接口，超时/取消语义不再各写一份。
type ActionHandler interface {
	HandleAction(ctx context.Context, action Action) error
}

// ValidateAction 校验动作对当前视图是否合法。目标不存在或已
// 收口（如批准已超时的审批）显式返回 ErrNotPending，端侧据此
// 提示用户，而不是假装成功。
func ValidateAction(v TurnView, a Action) error {
	switch a.Kind {
	case ActionApprove, ActionReject:
		idx := v.findApproval(a.TargetID)
		if idx < 0 || v.Approvals[idx].Status != ApprovalPending {
			return fmt.Errorf("%w: 审批 %q", ErrNotPending, a.TargetID)
		}
		return nil
	case ActionAnswerAsk:
		idx := v.findAsk(a.TargetID)
		if idx < 0 || v.Asks[idx].Status != AskPending {
			return fmt.Errorf("%w: 反问 %q", ErrNotPending, a.TargetID)
		}
		for _, q := range v.Asks[idx].Questions {
			if _, ok := a.Answers[q.ID]; !ok {
				return fmt.Errorf("%w: 反问 %q 问题 %q 未回答", ErrInvalidEvent, a.TargetID, q.ID)
			}
		}
		return nil
	case ActionRetryError, ActionDismissError:
		idx := v.findError(a.TargetID)
		if idx < 0 || v.Errors[idx].Status != ErrorActive {
			return fmt.Errorf("%w: 错误卡 %q", ErrNotPending, a.TargetID)
		}
		if a.Kind == ActionRetryError && !v.Errors[idx].Retryable {
			return fmt.Errorf("%w: 错误卡 %q 不可重试", ErrInvalidEvent, a.TargetID)
		}
		return nil
	case ActionCancelQueued:
		idx := v.findQueued(a.TargetID)
		if idx < 0 || (v.Queue[idx].Status != QueuedWaiting && v.Queue[idx].Status != QueuedDeferred) {
			return fmt.Errorf("%w: 排队输入 %q", ErrNotPending, a.TargetID)
		}
		return nil
	case ActionToggleFold:
		return nil
	default:
		return fmt.Errorf("%w: %q", ErrUnknownAction, a.Kind)
	}
}

// ApplyAction 把用户动作归约进视图（乐观本地收口）：批准/拒绝
// 立即落入结局，后到 core 的 approval_resolved 事件幂等无-op；
// 若 core 执行失败，应以 error_raised 事件把失败出声，而不是
// 回滚审批状态。返回新视图与补丁，语义与 Reducer.Apply 一致。
func (r *Reducer) ApplyAction(v TurnView, a Action) (TurnView, []Patch, error) {
	if err := ValidateAction(v, a); err != nil {
		return v, nil, err
	}
	switch a.Kind {
	case ActionApprove:
		return r.Apply(v, Event{
			Kind: EventApprovalResolved, At: a.At,
			ApprovalID: a.TargetID, ApprovalStatus: ApprovalApproved,
			Reason: a.Reason, Remembered: a.Remember,
		})
	case ActionReject:
		return r.Apply(v, Event{
			Kind: EventApprovalResolved, At: a.At,
			ApprovalID: a.TargetID, ApprovalStatus: ApprovalRejected,
			Reason: a.Reason,
		})
	case ActionAnswerAsk:
		return r.Apply(v, Event{
			Kind: EventAskResolved, At: a.At,
			AskID: a.TargetID, AskStatus: AskAnswered, Answers: a.Answers,
		})
	case ActionRetryError:
		return r.Apply(v, Event{
			Kind: EventErrorResolved, At: a.At,
			ErrorID: a.TargetID, ErrorStatus: ErrorRetried,
		})
	case ActionDismissError:
		return r.Apply(v, Event{
			Kind: EventErrorResolved, At: a.At,
			ErrorID: a.TargetID, ErrorStatus: ErrorDismissed,
		})
	case ActionCancelQueued:
		return r.Apply(v, Event{
			Kind: EventInputCleared, At: a.At, QueuedID: a.TargetID,
		})
	case ActionToggleFold:
		folded := !v.Reasoning.Folded
		return r.Apply(v, Event{Kind: EventReasoningFold, At: a.At, Folded: &folded})
	default:
		return v, nil, fmt.Errorf("%w: %q", ErrUnknownAction, a.Kind)
	}
}
