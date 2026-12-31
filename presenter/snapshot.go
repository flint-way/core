package presenter

import (
	"encoding/json"
	"fmt"
	"time"
)

// CurrentSchemaVersion 是 TurnViewSnapshot 的当前 schema 版本。
// 演进规则：只加可选字段不升版；改语义/删字段才升版，且旧版
// 必须能只读降级（未知字段忽略、缺失字段取默认）。
const CurrentSchemaVersion = 1

// TurnViewSnapshot 是一轮结束/打断时落盘的最小语义快照：
// 状态枚举 + 引用 ID，不存正文副本。历史渲染直读快照，
// 重启恢复靠它重建投影。
type TurnViewSnapshot struct {
	SchemaVersion int         `json:"schema_version"`
	SessionID     string      `json:"session_id,omitempty"`
	TurnID        string      `json:"turn_id"`
	RunID         string      `json:"run_id,omitempty"`
	Revision      int64       `json:"revision,omitempty"`
	Phase         TurnPhase   `json:"phase,omitempty"`
	Outcome       TurnOutcome `json:"outcome,omitempty"`
	Step          int         `json:"step,omitempty"`
	MaxStep       int         `json:"max_step,omitempty"`

	UserRef      Ref           `json:"user_ref,omitempty"`
	AssistantRef Ref           `json:"assistant_ref,omitempty"`
	Reasoning    ReasoningFold `json:"reasoning"`

	Approvals []PendingApproval `json:"approvals,omitempty"`
	Queue     []QueuedItem      `json:"queue,omitempty"`
	Steps     []StepNode        `json:"steps,omitempty"`
	Errors    []ErrorCard       `json:"errors,omitempty"`
	Asks      []AskCard         `json:"asks,omitempty"`

	Preempt         *PreemptState `json:"preempt,omitempty"`
	Interrupted     bool          `json:"interrupted,omitempty"`
	InterruptReason string        `json:"interrupt_reason,omitempty"`
	DeferredReason  string        `json:"deferred_reason,omitempty"`

	StartedAt  time.Time `json:"started_at,omitempty"`
	FinishedAt time.Time `json:"finished_at,omitempty"`

	// Tombstone 为真表示原始内容已被清理：引用预览已抹除，
	// 只保留结构与状态（墓碑），历史渲染走悬空占位。
	Tombstone bool      `json:"tombstone,omitempty"`
	DeletedAt time.Time `json:"deleted_at,omitempty"`

	// Degraded 只在解码时置位（不落盘）：快照来自更高版本，
	// 已按只读降级读入，端侧应提示「部分状态可能不完整」，
	// 且不得把降级结果回写覆盖原快照。
	Degraded bool `json:"-"`
}

// Snapshot 把活投影冻结为落盘快照。已消费/已清理的排队项不
// 进快照（历史只需 deferred 与打断语义）；其余实体整组保留，
// 已解决审批保留结局供历史渲染。
func Snapshot(v TurnView) TurnViewSnapshot {
	s := TurnViewSnapshot{
		SchemaVersion:   CurrentSchemaVersion,
		SessionID:       v.SessionID,
		TurnID:          v.TurnID,
		RunID:           v.RunID,
		Revision:        v.Revision,
		Phase:           v.Phase,
		Outcome:         v.Outcome,
		Step:            v.Step,
		MaxStep:         v.MaxStep,
		UserRef:         v.UserRef,
		AssistantRef:    v.AssistantRef,
		Reasoning:       v.Reasoning,
		Approvals:       append([]PendingApproval(nil), v.Approvals...),
		Steps:           append([]StepNode(nil), v.Steps...),
		Errors:          append([]ErrorCard(nil), v.Errors...),
		Interrupted:     v.Interrupted,
		InterruptReason: v.InterruptReason,
		DeferredReason:  v.DeferredReason,
		StartedAt:       v.StartedAt,
		FinishedAt:      v.FinishedAt,
	}
	for _, q := range v.Queue {
		if q.Status == QueuedWaiting || q.Status == QueuedDeferred {
			q.AttachmentRefs = append([]Ref(nil), q.AttachmentRefs...)
			s.Queue = append(s.Queue, q)
		}
	}
	s.Asks = make([]AskCard, len(v.Asks))
	for i, a := range v.Asks {
		a.Questions = append([]AskQuestion(nil), a.Questions...)
		if a.Answers != nil {
			answers := make(map[string]string, len(a.Answers))
			for k, val := range a.Answers {
				answers[k] = val
			}
			a.Answers = answers
		}
		s.Asks[i] = a
	}
	if v.Preempt != nil {
		p := *v.Preempt
		p.ConsumedIDs = append([]string(nil), v.Preempt.ConsumedIDs...)
		s.Preempt = &p
	}
	return s
}

// RestoreOptions 控制快照恢复为活投影时的语义。
type RestoreOptions struct {
	// KeepPendingApprovals 为真时保留待处理审批（仅当 core
	// 确认工具调用仍可执行时使用）。默认假：重启后待处理审批
	// 以取消结局收口并注明「重启恢复」，绝不假装仍可批准。
	KeepPendingApprovals bool
	// Now 是恢复时刻（写进取消结局的 ResolvedAt）。零值表示
	// 不写时间，保持纯函数确定性。
	Now time.Time
}

// Restore 把快照重建为活投影（历史渲染或重启恢复）。
func (s TurnViewSnapshot) Restore(opts RestoreOptions) TurnView {
	v := TurnView{
		SessionID: s.SessionID, TurnID: s.TurnID, RunID: s.RunID,
		Revision: s.Revision, Phase: s.Phase, Outcome: s.Outcome,
		Step: s.Step, MaxStep: s.MaxStep,
		UserRef: s.UserRef, AssistantRef: s.AssistantRef, Reasoning: s.Reasoning,
		Approvals:       append([]PendingApproval(nil), s.Approvals...),
		Steps:           append([]StepNode(nil), s.Steps...),
		Errors:          append([]ErrorCard(nil), s.Errors...),
		Interrupted:     s.Interrupted,
		InterruptReason: s.InterruptReason,
		DeferredReason:  s.DeferredReason,
		StartedAt:       s.StartedAt,
		FinishedAt:      s.FinishedAt,
	}
	if v.Phase == "" {
		v.Phase = PhaseIdle
	}
	if v.Outcome == "" {
		v.Outcome = OutcomeCompleted
	}
	for _, q := range s.Queue {
		q.AttachmentRefs = append([]Ref(nil), q.AttachmentRefs...)
		v.Queue = append(v.Queue, q)
	}
	v.Asks = make([]AskCard, len(s.Asks))
	for i, a := range s.Asks {
		a.Questions = append([]AskQuestion(nil), a.Questions...)
		if a.Answers != nil {
			answers := make(map[string]string, len(a.Answers))
			for k, val := range a.Answers {
				answers[k] = val
			}
			a.Answers = answers
		}
		v.Asks[i] = a
	}
	if s.Preempt != nil {
		p := *s.Preempt
		p.ConsumedIDs = append([]string(nil), s.Preempt.ConsumedIDs...)
		v.Preempt = &p
	}
	if !opts.KeepPendingApprovals {
		for i := range v.Approvals {
			if v.Approvals[i].Status == ApprovalPending {
				v.Approvals[i].Status = ApprovalCancelled
				if v.Approvals[i].Reason == "" {
					v.Approvals[i].Reason = "重启恢复：原工具调用已失效"
				}
				v.Approvals[i].ResolvedAt = opts.Now
			}
		}
		for i := range v.Asks {
			if v.Asks[i].Status == AskPending {
				v.Asks[i].Status = AskCancelled
				v.Asks[i].AnsweredAt = opts.Now
			}
		}
	}
	return v
}

// EncodeSnapshot 序列化快照（JSON）。Degraded 快照禁止回写，
// 防止旧版本把新版本字段洗掉。
func EncodeSnapshot(s TurnViewSnapshot) ([]byte, error) {
	if s.Degraded {
		return nil, fmt.Errorf("%w: 降级快照只读，禁止回写", ErrInvalidSnapshot)
	}
	if s.TurnID == "" {
		return nil, fmt.Errorf("%w: 缺少 turn_id", ErrInvalidSnapshot)
	}
	if s.SchemaVersion == 0 {
		s.SchemaVersion = CurrentSchemaVersion
	}
	return json.Marshal(s)
}

// DecodeSnapshot 反序列化快照并做版本降级处理：
//   - schema_version 缺失（0，旧版）：按当前结构读入，缺失
//     字段取默认，不报错；
//   - 高于当前版本：未知字段忽略、已知字段照读，Degraded 置位；
//   - 负版本或 JSON 损坏：显式报错，绝不返回半成品冒充成功。
func DecodeSnapshot(data []byte) (TurnViewSnapshot, error) {
	var s TurnViewSnapshot
	if err := json.Unmarshal(data, &s); err != nil {
		return TurnViewSnapshot{}, fmt.Errorf("%w: %v", ErrInvalidSnapshot, err)
	}
	if s.SchemaVersion < 0 {
		return TurnViewSnapshot{}, fmt.Errorf("%w: schema_version=%d", ErrInvalidSnapshot, s.SchemaVersion)
	}
	if s.TurnID == "" {
		return TurnViewSnapshot{}, fmt.Errorf("%w: 缺少 turn_id", ErrInvalidSnapshot)
	}
	if s.SchemaVersion > CurrentSchemaVersion {
		s.Degraded = true
	}
	if s.SchemaVersion == 0 {
		s.SchemaVersion = CurrentSchemaVersion
	}
	// 缺失字段默认：旧版快照可能没有 outcome/phase/reasoning。
	if s.Outcome == "" {
		s.Outcome = OutcomeCompleted
	}
	if s.Phase == "" {
		s.Phase = PhaseIdle
	}
	for i := range s.Approvals {
		if s.Approvals[i].Status == "" {
			s.Approvals[i].Status = ApprovalCancelled
			if s.Approvals[i].Reason == "" {
				s.Approvals[i].Reason = "旧版快照无结局记录"
			}
		}
	}
	for i := range s.Steps {
		s.Steps[i].Status = normalizeStepStatus(s.Steps[i].Status)
	}
	return s, nil
}
