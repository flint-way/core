package presenter

import "time"

// TurnPhase 与 core RunPhase 字符串对齐（跨端契约）。
type TurnPhase string

const (
	PhaseIdle           TurnPhase = "idle"
	PhaseThinking       TurnPhase = "thinking"
	PhaseTooling        TurnPhase = "tooling"
	PhaseWaitingConfirm TurnPhase = "waiting_confirm"
	PhaseSteering       TurnPhase = "steering"
	PhasePreempting     TurnPhase = "preempting"
	PhaseInterrupting   TurnPhase = "interrupting"
)

// TurnOutcome 是本轮结局。running 表示进行中；其余与 core
// 出口原因对齐（queue_deferred 的 Reason 同口径）。
type TurnOutcome string

const (
	OutcomeRunning         TurnOutcome = "running"
	OutcomeCompleted       TurnOutcome = "completed"
	OutcomeInterrupted     TurnOutcome = "interrupted"
	OutcomeModelError      TurnOutcome = "model_error"
	OutcomeError           TurnOutcome = "error"
	OutcomeMaxStepWrapup   TurnOutcome = "max_step_wrapup"
	OutcomeDoomLoopWrapup  TurnOutcome = "doom_loop_wrapup"
	OutcomeMaxDurationWrap TurnOutcome = "max_duration_wrapup"
)

// TurnView 是一轮对话的活语义投影：三端实时渲染的唯一状态
// 来源。Revision 随每次有效归约单调递增，Patch 带同一
// Revision，端侧据此检测丢包/乱序并请求全量对账。
type TurnView struct {
	SessionID string      `json:"session_id,omitempty"`
	TurnID    string      `json:"turn_id,omitempty"`
	RunID     string      `json:"run_id,omitempty"`
	Revision  int64       `json:"revision"`
	Phase     TurnPhase   `json:"phase"`
	Outcome   TurnOutcome `json:"outcome"`
	Step      int         `json:"step,omitempty"`
	MaxStep   int         `json:"max_step,omitempty"`

	// 正文引用制：用户/助手消息本体在消息存储中，这里只带引用。
	UserRef      Ref           `json:"user_ref,omitempty"`
	AssistantRef Ref           `json:"assistant_ref,omitempty"`
	Reasoning    ReasoningFold `json:"reasoning"`

	Approvals []PendingApproval `json:"approvals,omitempty"`
	Queue     []QueuedItem      `json:"queue,omitempty"`
	Steps     []StepNode        `json:"steps,omitempty"`
	Errors    []ErrorCard       `json:"errors,omitempty"`
	Asks      []AskCard         `json:"asks,omitempty"`

	// Preempt 是最近一次主人打断结果；Interrupted/InterruptReason
	// 记录整轮中断。DeferredReason 记录队列 deferred 出口原因。
	Preempt         *PreemptState `json:"preempt,omitempty"`
	Interrupted     bool          `json:"interrupted,omitempty"`
	InterruptReason string        `json:"interrupt_reason,omitempty"`
	DeferredReason  string        `json:"deferred_reason,omitempty"`

	StartedAt  time.Time `json:"started_at,omitempty"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
	UpdatedAt  time.Time `json:"updated_at,omitempty"`
}

// NewTurnView 创建一轮的初始投影。
func NewTurnView(sessionID, turnID string) TurnView {
	return TurnView{
		SessionID: sessionID,
		TurnID:    turnID,
		Phase:     PhaseIdle,
		Outcome:   OutcomeRunning,
		Reasoning: ReasoningFold{Folded: true},
	}
}

// Finished 报告本轮是否已落入终局结局。
func (v TurnView) Finished() bool {
	return v.Outcome != "" && v.Outcome != OutcomeRunning
}

// TurnMeta 是 Patch 中携带的轮次级标量快照（阶段/结局/打断态），
// 端侧收到即整组替换，不逐字段对账。
type TurnMeta struct {
	SessionID       string        `json:"session_id,omitempty"`
	TurnID          string        `json:"turn_id,omitempty"`
	RunID           string        `json:"run_id,omitempty"`
	Phase           TurnPhase     `json:"phase"`
	Outcome         TurnOutcome   `json:"outcome"`
	Step            int           `json:"step,omitempty"`
	MaxStep         int           `json:"max_step,omitempty"`
	UserRef         Ref           `json:"user_ref,omitempty"`
	AssistantRef    Ref           `json:"assistant_ref,omitempty"`
	Reasoning       ReasoningFold `json:"reasoning"`
	Preempt         *PreemptState `json:"preempt,omitempty"`
	Interrupted     bool          `json:"interrupted,omitempty"`
	InterruptReason string        `json:"interrupt_reason,omitempty"`
	DeferredReason  string        `json:"deferred_reason,omitempty"`
	StartedAt       time.Time     `json:"started_at,omitempty"`
	FinishedAt      time.Time     `json:"finished_at,omitempty"`
}

func (v TurnView) meta() TurnMeta {
	m := TurnMeta{
		SessionID: v.SessionID, TurnID: v.TurnID, RunID: v.RunID,
		Phase: v.Phase, Outcome: v.Outcome, Step: v.Step, MaxStep: v.MaxStep,
		UserRef: v.UserRef, AssistantRef: v.AssistantRef, Reasoning: v.Reasoning,
		Interrupted: v.Interrupted, InterruptReason: v.InterruptReason,
		DeferredReason: v.DeferredReason,
		StartedAt:      v.StartedAt, FinishedAt: v.FinishedAt,
	}
	if v.Preempt != nil {
		p := *v.Preempt
		p.ConsumedIDs = append([]string(nil), v.Preempt.ConsumedIDs...)
		m.Preempt = &p
	}
	return m
}

// Clone 深拷贝投影。归约纯函数语义靠它保证：Apply 永不修改
// 入参视图，端侧可安全保留旧 Revision 做对比/回滚。
func (v TurnView) Clone() TurnView {
	out := v
	out.Approvals = append([]PendingApproval(nil), v.Approvals...)
	if v.Queue != nil {
		out.Queue = make([]QueuedItem, len(v.Queue))
		for i, q := range v.Queue {
			q.AttachmentRefs = append([]Ref(nil), q.AttachmentRefs...)
			out.Queue[i] = q
		}
	}
	out.Steps = append([]StepNode(nil), v.Steps...)
	out.Errors = append([]ErrorCard(nil), v.Errors...)
	if v.Asks != nil {
		out.Asks = make([]AskCard, len(v.Asks))
	}
	for i, a := range v.Asks {
		a.Questions = make([]AskQuestion, len(a.Questions))
		for j, q := range v.Asks[i].Questions {
			q.Options = append([]string(nil), q.Options...)
			a.Questions[j] = q
		}
		if a.Answers != nil {
			answers := make(map[string]string, len(a.Answers))
			for k, val := range a.Answers {
				answers[k] = val
			}
			a.Answers = answers
		}
		out.Asks[i] = a
	}
	if v.Preempt != nil {
		p := *v.Preempt
		p.ConsumedIDs = append([]string(nil), v.Preempt.ConsumedIDs...)
		out.Preempt = &p
	}
	return out
}
