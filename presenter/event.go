package presenter

import (
	"fmt"
	"strings"
	"time"
)

// EventKind 是输入事件类型。只有离散语义事件：流式 delta
// 不在此集合内，传入会被拒绝（冷热分离，见包文档）。
type EventKind string

const (
	EventTurnStarted       EventKind = "turn_started"
	EventRunState          EventKind = "run_state"
	EventContentRef        EventKind = "content_ref" // 正文/思考引用落定（非 delta）
	EventApprovalRequested EventKind = "approval_requested"
	EventApprovalResolved  EventKind = "approval_resolved"
	EventInputQueued       EventKind = "input_queued"
	EventInputConsumed     EventKind = "input_consumed"
	EventInputCleared      EventKind = "input_cleared"
	EventPreempted         EventKind = "preempted"
	EventQueueDeferred     EventKind = "queue_deferred"
	EventInterrupted       EventKind = "interrupted"
	EventStepUpsert        EventKind = "step_upsert"
	EventStepStatus        EventKind = "step_status"
	EventStepRemoved       EventKind = "step_removed"
	EventStepsSnapshot     EventKind = "steps_snapshot" // 全量清单，归约时 diff
	EventErrorRaised       EventKind = "error_raised"
	EventErrorResolved     EventKind = "error_resolved"
	EventAskRequested      EventKind = "ask_requested"
	EventAskResolved       EventKind = "ask_resolved"
	EventReasoningFold     EventKind = "reasoning_fold"
	EventTurnFinished      EventKind = "turn_finished"
)

// RefRole 标识 EventContentRef 的引用归属。
type RefRole string

const (
	RefRoleUser      RefRole = "user"
	RefRoleAssistant RefRole = "assistant"
	RefRoleReasoning RefRole = "reasoning"
)

// Event 是 core → presenter 的离散语义事件信封。扁平结构便于
// JSON 跨端传输；每种 Kind 只读其相关字段。At 由产生端给出，
// presenter 不读时钟，保证归约确定性与可重放。
type Event struct {
	Kind EventKind `json:"kind"`
	At   time.Time `json:"at,omitempty"`

	// 轮次级字段（turn_started / run_state / turn_finished）。
	SessionID string      `json:"session_id,omitempty"`
	TurnID    string      `json:"turn_id,omitempty"`
	RunID     string      `json:"run_id,omitempty"`
	Phase     TurnPhase   `json:"phase,omitempty"`
	Step      int         `json:"step,omitempty"`
	MaxStep   int         `json:"max_step,omitempty"`
	Outcome   TurnOutcome `json:"outcome,omitempty"`
	Reason    string      `json:"reason,omitempty"`

	// content_ref / reasoning_fold。
	RefRole RefRole `json:"ref_role,omitempty"`
	Ref     *Ref    `json:"ref,omitempty"`
	Folded  *bool   `json:"folded,omitempty"`

	// 审批。
	Approval       *PendingApproval `json:"approval,omitempty"`
	ApprovalID     string           `json:"approval_id,omitempty"`
	ApprovalStatus ApprovalStatus   `json:"approval_status,omitempty"`
	Remembered     bool             `json:"remembered,omitempty"`

	// 排队 / 打断。
	Queued      *QueuedItem   `json:"queued,omitempty"`
	QueuedID    string        `json:"queued_id,omitempty"`
	QueuedIDs   []string      `json:"queued_ids,omitempty"`
	ConsumedHow ConsumedHow   `json:"consumed_how,omitempty"`
	Preempt     *PreemptState `json:"preempt,omitempty"`

	// 步骤。
	StepNode   *StepNode  `json:"step_node,omitempty"`
	StepNodes  []StepNode `json:"step_nodes,omitempty"`
	StepID     string     `json:"step_id,omitempty"`
	StepStatus StepStatus `json:"step_status,omitempty"`

	// 错误卡 / 反问卡。
	Error       *ErrorCard        `json:"error,omitempty"`
	ErrorID     string            `json:"error_id,omitempty"`
	ErrorStatus ErrorStatus       `json:"error_status,omitempty"`
	Ask         *AskCard          `json:"ask,omitempty"`
	AskID       string            `json:"ask_id,omitempty"`
	AskStatus   AskStatus         `json:"ask_status,omitempty"`
	Answers     map[string]string `json:"answers,omitempty"`
}

// isDeltaKind 识别热路径 delta 类事件名。它们不属于 EventKind
// 集合，但产生端误传时要给出明确的冷热分离错误而非「未知」。
func isDeltaKind(k EventKind) bool {
	s := strings.ToLower(string(k))
	return strings.Contains(s, "delta") || s == "token" || s == "chunk" || s == "stream"
}

// Validate 做与状态无关的字段完整性检查。Apply 内部会调用；
// 产生端也可提前调用以便在源头暴露问题。
func (e Event) Validate() error {
	if isDeltaKind(e.Kind) {
		return fmt.Errorf("%w: %q", ErrHotPathDelta, e.Kind)
	}
	switch e.Kind {
	case EventTurnStarted, EventRunState, EventInterrupted, EventTurnFinished, EventQueueDeferred:
		return nil
	case EventContentRef:
		if e.Ref == nil || e.Ref.ID == "" {
			return fmt.Errorf("%w: content_ref 缺少 ref.id", ErrInvalidEvent)
		}
		switch e.RefRole {
		case RefRoleUser, RefRoleAssistant, RefRoleReasoning:
			return nil
		}
		return fmt.Errorf("%w: content_ref ref_role 无效 %q", ErrInvalidEvent, e.RefRole)
	case EventReasoningFold:
		if e.Folded == nil {
			return fmt.Errorf("%w: reasoning_fold 缺少 folded", ErrInvalidEvent)
		}
		return nil
	case EventApprovalRequested:
		if e.Approval == nil || e.Approval.ID == "" {
			return fmt.Errorf("%w: approval_requested 缺少 approval.id", ErrInvalidEvent)
		}
		return nil
	case EventApprovalResolved:
		if e.ApprovalID == "" || !e.ApprovalStatus.IsResolved() {
			return fmt.Errorf("%w: approval_resolved 需要 approval_id 与四结局之一", ErrInvalidEvent)
		}
		return nil
	case EventInputQueued:
		if e.Queued == nil || e.Queued.ID == "" {
			return fmt.Errorf("%w: input_queued 缺少 queued.id", ErrInvalidEvent)
		}
		return nil
	case EventInputConsumed, EventInputCleared:
		if e.QueuedID == "" && len(e.QueuedIDs) == 0 {
			return fmt.Errorf("%w: %s 缺少 queued_id(s)", ErrInvalidEvent, e.Kind)
		}
		return nil
	case EventPreempted:
		if e.Preempt == nil {
			return fmt.Errorf("%w: preempted 缺少 preempt", ErrInvalidEvent)
		}
		return nil
	case EventStepUpsert:
		if e.StepNode == nil || e.StepNode.ID == "" {
			return fmt.Errorf("%w: step_upsert 缺少 step_node.id", ErrInvalidEvent)
		}
		return nil
	case EventStepStatus:
		if e.StepID == "" || e.StepStatus == "" {
			return fmt.Errorf("%w: step_status 需要 step_id 与 step_status", ErrInvalidEvent)
		}
		return nil
	case EventStepRemoved:
		if e.StepID == "" {
			return fmt.Errorf("%w: step_removed 缺少 step_id", ErrInvalidEvent)
		}
		return nil
	case EventStepsSnapshot:
		return nil // 空清单 = 清空步骤，合法
	case EventErrorRaised:
		if e.Error == nil || e.Error.ID == "" {
			return fmt.Errorf("%w: error_raised 缺少 error.id", ErrInvalidEvent)
		}
		return nil
	case EventErrorResolved:
		if e.ErrorID == "" || (e.ErrorStatus != ErrorRetried && e.ErrorStatus != ErrorDismissed) {
			return fmt.Errorf("%w: error_resolved 需要 error_id 与 retried/dismissed", ErrInvalidEvent)
		}
		return nil
	case EventAskRequested:
		if e.Ask == nil || e.Ask.ID == "" || len(e.Ask.Questions) == 0 {
			return fmt.Errorf("%w: ask_requested 需要 ask.id 与至少一个问题", ErrInvalidEvent)
		}
		return nil
	case EventAskResolved:
		if e.AskID == "" || (e.AskStatus != AskAnswered && e.AskStatus != AskCancelled) {
			return fmt.Errorf("%w: ask_resolved 需要 ask_id 与 answered/cancelled", ErrInvalidEvent)
		}
		return nil
	default:
		return fmt.Errorf("%w: %q", ErrUnknownEvent, e.Kind)
	}
}
