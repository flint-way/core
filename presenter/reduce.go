package presenter

import "fmt"

// Config 是归约器的上限配置。所有上限都为有界内存服务：
// 待处理项超限显式报错（ErrCapacity），已解决项超限淘汰最旧
// 并发 remove 补丁，任何情况下不静默丢弃待处理项。
type Config struct {
	PreviewRunes        int // Ref 预览裁剪上限（rune）
	MaxPendingApprovals int
	MaxApprovals        int // 含已解决
	MaxWaitingQueue     int
	MaxQueue            int // 含已消费
	MaxSteps            int
	MaxErrors           int
	MaxAsks             int
}

// DefaultConfig 返回生产默认上限（单轮尺度，足够宽松但有界）。
func DefaultConfig() Config {
	return Config{
		PreviewRunes:        280,
		MaxPendingApprovals: 64,
		MaxApprovals:        256,
		MaxWaitingQueue:     128,
		MaxQueue:            512,
		MaxSteps:            512,
		MaxErrors:           128,
		MaxAsks:             64,
	}
}

// Reducer 是纯增量归约器：无状态（仅配置）、无 I/O、不读时钟，
// 同一事件序列永远归约出同一视图，可重放、可并发调用。
type Reducer struct {
	cfg Config
}

// NewReducer 以给定配置创建归约器；零值字段取默认。
func NewReducer(cfg Config) *Reducer {
	d := DefaultConfig()
	if cfg.PreviewRunes <= 0 {
		cfg.PreviewRunes = d.PreviewRunes
	}
	if cfg.MaxPendingApprovals <= 0 {
		cfg.MaxPendingApprovals = d.MaxPendingApprovals
	}
	if cfg.MaxApprovals <= 0 {
		cfg.MaxApprovals = d.MaxApprovals
	}
	if cfg.MaxWaitingQueue <= 0 {
		cfg.MaxWaitingQueue = d.MaxWaitingQueue
	}
	if cfg.MaxQueue <= 0 {
		cfg.MaxQueue = d.MaxQueue
	}
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = d.MaxSteps
	}
	if cfg.MaxErrors <= 0 {
		cfg.MaxErrors = d.MaxErrors
	}
	if cfg.MaxAsks <= 0 {
		cfg.MaxAsks = d.MaxAsks
	}
	return &Reducer{cfg: cfg}
}

// DefaultReducer 返回默认配置的归约器。
func DefaultReducer() *Reducer { return NewReducer(Config{}) }

// Apply 把一个离散语义事件增量归约进视图，返回新视图与增量
// 补丁。纯函数：入参视图永不被修改；无语义变化时返回原视图
// 与空补丁（Revision 不变，幂等重放安全）；事件非法或超限时
// 返回原视图与显式错误。
func (r *Reducer) Apply(v TurnView, ev Event) (TurnView, []Patch, error) {
	if err := ev.Validate(); err != nil {
		return v, nil, err
	}
	next := v.Clone()
	ps := newPatchSet()
	if err := r.dispatch(&next, ev, ps); err != nil {
		return v, nil, err
	}
	if len(ps.patches) == 0 {
		return v, nil, nil
	}
	next.Revision = v.Revision + 1
	if ev.At.After(next.UpdatedAt) {
		next.UpdatedAt = ev.At
	}
	return next, ps.finalize(next), nil
}

// ApplyAll 依次归约事件序列，合并补丁（Revision 逐事件递增）。
// 任一事件失败即停在该事件之前，返回已归约视图与错误。
func (r *Reducer) ApplyAll(v TurnView, events ...Event) (TurnView, []Patch, error) {
	var all []Patch
	for _, ev := range events {
		next, patches, err := r.Apply(v, ev)
		if err != nil {
			return v, all, err
		}
		v = next
		all = append(all, patches...)
	}
	return v, all, nil
}

func (r *Reducer) dispatch(v *TurnView, ev Event, ps *patchSet) error {
	switch ev.Kind {
	case EventTurnStarted:
		return r.applyTurnStarted(v, ev, ps)
	case EventRunState:
		return r.applyRunState(v, ev, ps)
	case EventContentRef:
		return r.applyContentRef(v, ev, ps)
	case EventReasoningFold:
		if v.Reasoning.Folded != *ev.Folded {
			v.Reasoning.Folded = *ev.Folded
			ps.markMeta()
		}
		return nil
	case EventApprovalRequested:
		return r.applyApprovalRequested(v, ev, ps)
	case EventApprovalResolved:
		return r.applyApprovalResolved(v, ev, ps)
	case EventInputQueued:
		return r.applyInputQueued(v, ev, ps)
	case EventInputConsumed:
		return r.applyInputResolved(v, ev, ps, QueuedConsumed)
	case EventInputCleared:
		return r.applyInputResolved(v, ev, ps, QueuedCleared)
	case EventPreempted:
		return r.applyPreempted(v, ev, ps)
	case EventQueueDeferred:
		return r.applyQueueDeferred(v, ev, ps)
	case EventInterrupted:
		if !v.Interrupted || v.InterruptReason != ev.Reason {
			v.Interrupted = true
			v.InterruptReason = ev.Reason
			ps.markMeta()
		}
		return nil
	case EventStepUpsert:
		return r.applyStepUpsert(v, *ev.StepNode, ev, ps)
	case EventStepStatus:
		return r.applyStepStatus(v, ev, ps)
	case EventStepRemoved:
		return r.applyStepRemoved(v, ev, ps)
	case EventStepsSnapshot:
		return r.applyStepsSnapshot(v, ev, ps)
	case EventErrorRaised:
		return r.applyErrorRaised(v, ev, ps)
	case EventErrorResolved:
		return r.applyErrorResolved(v, ev, ps)
	case EventAskRequested:
		return r.applyAskRequested(v, ev, ps)
	case EventAskResolved:
		return r.applyAskResolved(v, ev, ps)
	case EventTurnFinished:
		return r.applyTurnFinished(v, ev, ps)
	default:
		return fmt.Errorf("%w: %q", ErrUnknownEvent, ev.Kind)
	}
}

func (r *Reducer) applyTurnStarted(v *TurnView, ev Event, ps *patchSet) error {
	changed := false
	if ev.SessionID != "" && v.SessionID != ev.SessionID {
		v.SessionID = ev.SessionID
		changed = true
	}
	if ev.TurnID != "" && v.TurnID != ev.TurnID {
		v.TurnID = ev.TurnID
		changed = true
	}
	if ev.RunID != "" && v.RunID != ev.RunID {
		v.RunID = ev.RunID
		changed = true
	}
	if v.StartedAt.IsZero() && !ev.At.IsZero() {
		v.StartedAt = ev.At
		changed = true
	}
	if v.Outcome == "" {
		v.Outcome = OutcomeRunning
		changed = true
	}
	if changed {
		ps.markMeta()
	}
	return nil
}

func (r *Reducer) applyRunState(v *TurnView, ev Event, ps *patchSet) error {
	changed := false
	if ev.RunID != "" && v.RunID != ev.RunID {
		v.RunID = ev.RunID
		changed = true
	}
	if ev.Phase != "" && v.Phase != ev.Phase {
		v.Phase = ev.Phase
		changed = true
	}
	if ev.Step != 0 && v.Step != ev.Step {
		v.Step = ev.Step
		changed = true
	}
	if ev.MaxStep != 0 && v.MaxStep != ev.MaxStep {
		v.MaxStep = ev.MaxStep
		changed = true
	}
	if changed {
		ps.markMeta()
	}
	return nil
}

func (r *Reducer) applyContentRef(v *TurnView, ev Event, ps *patchSet) error {
	ref := *ev.Ref
	ref.Preview = capPreview(ref.Preview, r.cfg.PreviewRunes)
	switch ev.RefRole {
	case RefRoleUser:
		if v.UserRef != ref {
			v.UserRef = ref
			ps.markMeta()
		}
	case RefRoleAssistant:
		if v.AssistantRef != ref {
			v.AssistantRef = ref
			ps.markMeta()
		}
	case RefRoleReasoning:
		if v.Reasoning.Ref != ref || !v.Reasoning.Present {
			v.Reasoning.Ref = ref
			v.Reasoning.Present = true
			ps.markMeta()
		}
	}
	return nil
}

func (r *Reducer) applyTurnFinished(v *TurnView, ev Event, ps *patchSet) error {
	outcome := ev.Outcome
	if outcome == "" {
		outcome = OutcomeCompleted
	}
	changed := false
	if v.Outcome != outcome {
		v.Outcome = outcome
		changed = true
	}
	if v.Phase != PhaseIdle {
		v.Phase = PhaseIdle
		changed = true
	}
	if v.FinishedAt.IsZero() && !ev.At.IsZero() {
		v.FinishedAt = ev.At
		changed = true
	}
	if outcome == OutcomeInterrupted && !v.Interrupted {
		v.Interrupted = true
		if v.InterruptReason == "" {
			v.InterruptReason = ev.Reason
		}
		changed = true
	}
	// 轮次结束时仍待处理的审批不可能再被批准：以取消结局
	// 收口并注明原因，绝不让审批卡悬空在历史里。
	for i := range v.Approvals {
		if v.Approvals[i].Status == ApprovalPending {
			v.Approvals[i].Status = ApprovalCancelled
			if v.Approvals[i].Reason == "" {
				v.Approvals[i].Reason = "本轮已结束"
			}
			v.Approvals[i].ResolvedAt = ev.At
			ps.upsertApproval(v.Approvals[i])
			changed = true
		}
	}
	// 仍待回答的反问同理收口。
	for i := range v.Asks {
		if v.Asks[i].Status == AskPending {
			v.Asks[i].Status = AskCancelled
			v.Asks[i].AnsweredAt = ev.At
			ps.upsertAsk(v.Asks[i])
			changed = true
		}
	}
	if changed {
		ps.markMeta()
	}
	return nil
}
