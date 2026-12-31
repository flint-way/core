package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/flint-way/core/types"
)

// maxQueuedInputs 是排队输入队列容量上限（见 Enqueue 淘汰策略）。
const maxQueuedInputs = 256

type InputMode = types.InputMode

const (
	InputModeSteer    = types.InputModeSteer
	InputModeInject   = types.InputModeInject
	InputModeFollowUp = types.InputModeFollowUp
	InputModePreempt  = types.InputModePreempt
)

type RunPhase = types.RunPhase

const (
	RunPhaseIdle           = types.RunPhaseIdle
	RunPhaseThinking       = types.RunPhaseThinking
	RunPhaseTooling        = types.RunPhaseTooling
	RunPhaseWaitingConfirm = types.RunPhaseWaitingConfirm
	RunPhaseSteering       = types.RunPhaseSteering
	RunPhasePreempting     = types.RunPhasePreempting
	RunPhaseInterrupting   = types.RunPhaseInterrupting
)

// MasterModePolicy 控制主人模式（立即抢占打断）的上下文与队列策略。
type MasterModePolicy struct {
	DiscardPartial  bool
	ClearStaleQueue bool
}

// DefaultMasterModePolicy 返回推荐的主人模式默认策略：丢弃半截回复并清理过期旧队列。
func DefaultMasterModePolicy() MasterModePolicy {
	return MasterModePolicy{
		DiscardPartial:  true,
		ClearStaleQueue: true,
	}
}

type QueuedInput = types.QueuedInput
type EnqueueRequest = types.EnqueueRequest
type RunStatus = types.RunStatus

// ErrInterrupted 表示运行被用户主动中断。
var ErrInterrupted = errors.New("运行已中断")

// IsInterrupted 判断错误是否由主动中断或上下文取消导致。
func IsInterrupted(err error) bool {
	return errors.Is(err, ErrInterrupted) || errors.Is(err, context.Canceled)
}

type runControl struct {
	runID           string
	startedAt       time.Time
	runCancel       context.CancelFunc
	stepCancel      context.CancelFunc
	steerPending    bool
	preemptPending  bool
	preemptCleared  int
	interruptReason string
	phase           RunPhase
	step            int
	maxStep         int
	activeTools     []string
}

func normalizeInputMode(mode InputMode) InputMode {
	switch mode {
	case InputModeSteer, InputModeInject, InputModeFollowUp, InputModePreempt:
		return mode
	default:
		return InputModeInject
	}
}

func (a *Agent) cloneQueueLocked() []QueuedInput {
	if len(a.queuedInputs) == 0 {
		return nil
	}
	out := make([]QueuedInput, len(a.queuedInputs))
	copy(out, a.queuedInputs)
	return out
}

func (a *Agent) notifyQueueChange(snapshot []QueuedInput) {
	a.emitEvent(EventQueue, snapshot)
}

func (a *Agent) notifyRunState(status RunStatus) {
	a.emitEvent(EventRunState, status)
}

// EnqueueInput 将中途引导消息加入待注入队列，返回当前队列长度（不阻塞在 runMu 上）。
func (a *Agent) EnqueueInput(msg string, atts []Attachment) int {
	_, n := a.Enqueue(EnqueueRequest{
		Message:     msg,
		Attachments: atts,
		Mode:        InputModeInject,
	})
	return n
}

// Enqueue 按指定调度模式（steer / inject / followup）将消息加入队列，返回入队项与队列总长度。
func (a *Agent) Enqueue(req EnqueueRequest) (QueuedInput, int) {
	msg := strings.TrimSpace(req.Message)
	if msg == "" {
		return QueuedInput{}, a.QueuedCount()
	}
	mode := normalizeInputMode(req.Mode)
	seq := a.queueSeq.Add(1)
	item := QueuedInput{
		ID:          fmt.Sprintf("q-%d", seq),
		Mode:        mode,
		Message:     msg,
		Attachments: req.Attachments,
		CreatedAt:   time.Now(),
	}

	a.queueMu.Lock()
	// 队列有界：满时淘汰最旧的非 steer/preempt 项（无则淘汰最旧项），
	// 防外部狂灌 followup 无界增长撑爆内存；淘汰经队列事件快照可见。
	var evicted []string
	for len(a.queuedInputs) >= maxQueuedInputs {
		idx := 0
		for i, q := range a.queuedInputs {
			if m := normalizeInputMode(q.Mode); m != InputModeSteer && m != InputModePreempt {
				idx = i
				break
			}
		}
		evicted = append(evicted, a.queuedInputs[idx].ID)
		a.queuedInputs = append(a.queuedInputs[:idx], a.queuedInputs[idx+1:]...)
		a.droppedQueued.Add(1)
	}
	a.queuedInputs = append(a.queuedInputs, item)
	n := len(a.queuedInputs)
	snap := a.cloneQueueLocked()
	a.queueMu.Unlock()

	a.notifyQueueChange(snap)
	a.presenterQueueCleared(evicted...)
	a.presenterQueued(item)
	return item, n
}

// Steer 发送实时插话指令：以 InputModeSteer 入队，并在运行中立即软打断当前 step 以转向。
// 返回入队项以及是否触发了运行中的软打断。
func (a *Agent) Steer(msg string, atts []Attachment) (QueuedInput, bool) {
	item, _ := a.Enqueue(EnqueueRequest{
		Message:     msg,
		Attachments: atts,
		Mode:        InputModeSteer,
	})
	if item.ID == "" {
		return QueuedInput{}, false
	}
	steered := a.triggerSteerCancel()
	return item, steered
}

// SetMasterMode 开启或关闭「主人模式」，并可选配置抢占策略（默认 DiscardPartial=true, ClearStaleQueue=true）。
func (a *Agent) SetMasterMode(enabled bool, policy ...MasterModePolicy) {
	p := DefaultMasterModePolicy()
	if len(policy) > 0 {
		p = policy[0]
	}
	a.ctrlMu.Lock()
	a.masterMode = enabled
	a.masterPolicySet = true
	a.masterPolicy = p
	a.ctrlMu.Unlock()

	a.notifyRunState(a.GetRunStatus())
}

// IsMasterMode 返回当前是否开启了主人模式。
func (a *Agent) IsMasterMode() bool {
	a.ctrlMu.Lock()
	defer a.ctrlMu.Unlock()
	return a.masterMode
}

// GetMasterModePolicy 返回当前生效的抢占策略。
func (a *Agent) GetMasterModePolicy() MasterModePolicy {
	a.ctrlMu.Lock()
	defer a.ctrlMu.Unlock()
	if !a.masterPolicySet {
		return DefaultMasterModePolicy()
	}
	return a.masterPolicy
}

// Preempt 立即抢占打断当前正在进行的 LLM 输出、审批等待或只读工具，并转向新指令重新回答。
func (a *Agent) Preempt(msg string, atts []Attachment) (QueuedInput, bool) {
	trimmed := strings.TrimSpace(msg)
	if trimmed == "" {
		return QueuedInput{}, false
	}

	policy := a.GetMasterModePolicy()
	cleared := 0
	var clearedIDs []string
	if policy.ClearStaleQueue {
		a.queueMu.Lock()
		if len(a.queuedInputs) > 0 {
			kept := make([]QueuedInput, 0, len(a.queuedInputs))
			for _, q := range a.queuedInputs {
				if normalizeInputMode(q.Mode) == InputModePreempt {
					kept = append(kept, q)
				} else {
					cleared++
					clearedIDs = append(clearedIDs, q.ID)
				}
			}
			a.queuedInputs = kept
		}
		a.queueMu.Unlock()
		a.presenterQueueCleared(clearedIDs...)
	}

	item, _ := a.Enqueue(EnqueueRequest{
		Message:     trimmed,
		Attachments: atts,
		Mode:        InputModePreempt,
	})
	if item.ID == "" {
		return QueuedInput{}, false
	}
	preempted := a.triggerPreemptCancel(cleared)
	return item, preempted
}

// SubmitInput 统一端侧输入入口：若指定 InputModePreempt 或开启了主人模式且正在运行，则自动触发立即抢占。
func (a *Agent) SubmitInput(req EnqueueRequest) (QueuedInput, bool) {
	if req.Mode == InputModePreempt || (a.IsMasterMode() && a.IsRunning()) {
		return a.Preempt(req.Message, req.Attachments)
	}
	if req.Mode == InputModeSteer {
		return a.Steer(req.Message, req.Attachments)
	}
	item, _ := a.Enqueue(req)
	return item, false
}

// ListQueuedInputs 返回当前排队消息快照（不阻塞在 runMu 上）。
func (a *Agent) ListQueuedInputs() []QueuedInput {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	return a.cloneQueueLocked()
}

// RemoveQueuedInput 按 ID 删除一条排队消息。
func (a *Agent) RemoveQueuedInput(id string) bool {
	if id == "" {
		return false
	}
	a.queueMu.Lock()
	idx := -1
	for i, q := range a.queuedInputs {
		if q.ID == id {
			idx = i
			break
		}
	}
	if idx == -1 {
		a.queueMu.Unlock()
		return false
	}
	a.queuedInputs = append(a.queuedInputs[:idx], a.queuedInputs[idx+1:]...)
	snap := a.cloneQueueLocked()
	a.queueMu.Unlock()

	a.notifyQueueChange(snap)
	a.presenterQueueCleared(id)
	return true
}

// UpdateQueuedInput 按 ID 修改排队消息文本。
func (a *Agent) UpdateQueuedInput(id, msg string) bool {
	msg = strings.TrimSpace(msg)
	if id == "" || msg == "" {
		return false
	}
	a.queueMu.Lock()
	var updatedItem QueuedInput
	updated := false
	for i := range a.queuedInputs {
		if a.queuedInputs[i].ID == id {
			a.queuedInputs[i].Message = msg
			updatedItem = a.queuedInputs[i]
			updated = true
			break
		}
	}
	if !updated {
		a.queueMu.Unlock()
		return false
	}
	snap := a.cloneQueueLocked()
	a.queueMu.Unlock()

	a.notifyQueueChange(snap)
	a.presenterQueued(updatedItem) // 重复入队回吐：归约更新预览
	return true
}

// PromoteQueuedInput 将指定排队项提升为 InputModeSteer 并移至队首；若正在运行则立即触发软打断。
func (a *Agent) PromoteQueuedInput(id string) bool {
	if id == "" {
		return false
	}
	a.queueMu.Lock()
	idx := -1
	for i, q := range a.queuedInputs {
		if q.ID == id {
			idx = i
			break
		}
	}
	if idx == -1 {
		a.queueMu.Unlock()
		return false
	}
	item := a.queuedInputs[idx]
	item.Mode = InputModeSteer
	rest := append([]QueuedInput{}, a.queuedInputs[:idx]...)
	rest = append(rest, a.queuedInputs[idx+1:]...)
	a.queuedInputs = append([]QueuedInput{item}, rest...)
	snap := a.cloneQueueLocked()
	a.queueMu.Unlock()

	a.notifyQueueChange(snap)
	a.presenterQueued(item) // 模式提升为 steer（投影内位置不变）
	a.triggerSteerCancel()
	return true
}

// DrainQueuedInputs 取出并清空所有待注入消息。
func (a *Agent) DrainQueuedInputs() []QueuedInput {
	a.queueMu.Lock()
	if len(a.queuedInputs) == 0 {
		a.queueMu.Unlock()
		return nil
	}
	out := a.cloneQueueLocked()
	a.queuedInputs = nil
	a.queueMu.Unlock()

	a.notifyQueueChange(nil)
	ids := make([]string, 0, len(out))
	for _, q := range out {
		ids = append(ids, q.ID)
	}
	a.presenterQueueCleared(ids...)
	return out
}

// ClearQueuedInputs 清空待注入队列。
func (a *Agent) ClearQueuedInputs() {
	a.queueMu.Lock()
	ids := make([]string, 0, len(a.queuedInputs))
	for _, q := range a.queuedInputs {
		ids = append(ids, q.ID)
	}
	a.queuedInputs = nil
	a.queueMu.Unlock()
	if len(ids) > 0 {
		a.notifyQueueChange(nil)
		a.presenterQueueCleared(ids...)
	}
}

// QueuedCount 返回当前排队等待注入的消息数。
func (a *Agent) QueuedCount() int {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	return len(a.queuedInputs)
}

func (a *Agent) drainQueuedByModes(modes ...InputMode) []QueuedInput {
	if len(modes) == 0 {
		return nil
	}
	want := make(map[InputMode]bool, len(modes))
	for _, m := range modes {
		want[m] = true
	}

	a.queueMu.Lock()
	if len(a.queuedInputs) == 0 {
		a.queueMu.Unlock()
		return nil
	}
	var matched []QueuedInput
	var remaining []QueuedInput
	for _, q := range a.queuedInputs {
		if want[normalizeInputMode(q.Mode)] {
			matched = append(matched, q)
		} else {
			remaining = append(remaining, q)
		}
	}
	if len(matched) == 0 {
		a.queueMu.Unlock()
		return nil
	}
	a.queuedInputs = remaining
	snap := a.cloneQueueLocked()
	a.queueMu.Unlock()

	a.notifyQueueChange(snap)
	return matched
}

func (a *Agent) popNextFollowUp() (QueuedInput, bool) {
	a.queueMu.Lock()
	if len(a.queuedInputs) == 0 {
		a.queueMu.Unlock()
		return QueuedInput{}, false
	}
	idx := -1
	for i, q := range a.queuedInputs {
		if normalizeInputMode(q.Mode) == InputModeFollowUp {
			idx = i
			break
		}
	}
	if idx == -1 {
		a.queueMu.Unlock()
		return QueuedInput{}, false
	}
	item := a.queuedInputs[idx]
	a.queuedInputs = append(a.queuedInputs[:idx], a.queuedInputs[idx+1:]...)
	snap := a.cloneQueueLocked()
	a.queueMu.Unlock()

	a.notifyQueueChange(snap)
	return item, true
}

// Interrupt 主动硬中断当前正在进行的运行，不阻塞在 runMu 上。
// 返回 true 表示确实有运行中的任务被触发取消。
func (a *Agent) Interrupt(reason string) bool {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "用户主动中断"
	}

	a.ctrlMu.Lock()
	if a.runCtrl == nil || a.runCtrl.runCancel == nil {
		a.ctrlMu.Unlock()
		return false
	}
	a.runCtrl.interruptReason = reason
	a.runCtrl.phase = RunPhaseInterrupting
	cancel := a.runCtrl.runCancel
	a.ctrlMu.Unlock()

	cancel()
	a.RecordTrace(TraceEvent{Type: "interrupt_requested", Detail: reason})
	a.notifyRunState(a.GetRunStatus())
	return true
}

// IsRunning 返回当前是否有 Run/RunStream 正在执行。
func (a *Agent) IsRunning() bool {
	a.ctrlMu.Lock()
	defer a.ctrlMu.Unlock()
	return a.runCtrl != nil
}

// GetRunStatus 返回当前运行状态与排队长度快照。
func (a *Agent) GetRunStatus() RunStatus {
	a.queueMu.Lock()
	qLen := len(a.queuedInputs)
	a.queueMu.Unlock()

	a.ctrlMu.Lock()
	defer a.ctrlMu.Unlock()
	if a.runCtrl == nil {
		return RunStatus{
			Phase:      RunPhaseIdle,
			QueueLen:   qLen,
			MasterMode: a.masterMode,
		}
	}
	toolsCopy := append([]string(nil), a.runCtrl.activeTools...)
	return RunStatus{
		RunID:               a.runCtrl.runID,
		Phase:               a.runCtrl.phase,
		Step:                a.runCtrl.step,
		MaxStep:             a.runCtrl.maxStep,
		ActiveTools:         toolsCopy,
		QueueLen:            qLen,
		MasterMode:          a.masterMode,
		StartedAt:           a.runCtrl.startedAt,
		LastInterruptReason: a.runCtrl.interruptReason,
	}
}

func (a *Agent) beginRun(parentCtx context.Context) (context.Context, func()) {
	runCtx, runCancel := context.WithCancel(parentCtx)
	seq := a.queueSeq.Add(1)
	ctrl := &runControl{
		runID:     fmt.Sprintf("run-%d", seq),
		startedAt: time.Now(),
		runCancel: runCancel,
		phase:     RunPhaseThinking,
	}

	a.ctrlMu.Lock()
	a.runCtrl = ctrl
	a.ctrlMu.Unlock()
	if !a.DisableTrace {
		pruneOldTraces(a.traceDir(), defaultMaxTraceFiles)
	}
	a.RecordTrace(TraceEvent{Type: "run_started", RunID: ctrl.runID, Model: a.Model})
	a.notifyRunState(a.GetRunStatus())

	finish := func() {
		runCancel()
		a.ctrlMu.Lock()
		if a.runCtrl == ctrl {
			a.runCtrl = nil
		}
		a.ctrlMu.Unlock()
		a.notifyRunState(a.GetRunStatus())
	}
	return runCtx, finish
}

func (a *Agent) beginStep(runCtx context.Context) (context.Context, func()) {
	stepCtx, stepCancel := context.WithCancel(runCtx)
	var shouldCancel bool
	a.ctrlMu.Lock()
	if a.runCtrl != nil {
		a.runCtrl.stepCancel = stepCancel
		shouldCancel = a.runCtrl.steerPending || a.runCtrl.preemptPending
	}
	a.ctrlMu.Unlock()
	if shouldCancel {
		stepCancel()
	}

	finish := func() {
		stepCancel()
		a.ctrlMu.Lock()
		if a.runCtrl != nil {
			a.runCtrl.stepCancel = nil
		}
		a.ctrlMu.Unlock()
	}
	return stepCtx, finish
}

func (a *Agent) triggerSteerCancel() bool {
	a.ctrlMu.Lock()
	if a.runCtrl == nil {
		a.ctrlMu.Unlock()
		return false
	}
	a.runCtrl.steerPending = true
	a.runCtrl.phase = RunPhaseSteering
	cancel := a.runCtrl.stepCancel
	a.ctrlMu.Unlock()

	if cancel != nil {
		cancel()
	}
	a.RecordTrace(TraceEvent{Type: "steer_received"})
	a.notifyRunState(a.GetRunStatus())
	return true
}

func (a *Agent) consumeSteerPending() bool {
	a.ctrlMu.Lock()
	defer a.ctrlMu.Unlock()
	if a.runCtrl == nil || !a.runCtrl.steerPending {
		return false
	}
	a.runCtrl.steerPending = false
	return true
}

func (a *Agent) triggerPreemptCancel(cleared int) bool {
	a.ctrlMu.Lock()
	if a.runCtrl == nil {
		a.ctrlMu.Unlock()
		return false
	}
	a.runCtrl.preemptPending = true
	a.runCtrl.preemptCleared += cleared
	a.runCtrl.phase = RunPhasePreempting
	cancel := a.runCtrl.stepCancel
	a.ctrlMu.Unlock()

	if cancel != nil {
		cancel()
	}
	a.RecordTrace(TraceEvent{Type: "preempt_received"})
	a.notifyRunState(a.GetRunStatus())
	return true
}

func (a *Agent) consumePreemptPending() (bool, int) {
	a.ctrlMu.Lock()
	defer a.ctrlMu.Unlock()
	if a.runCtrl == nil || !a.runCtrl.preemptPending {
		return false, 0
	}
	a.runCtrl.preemptPending = false
	cleared := a.runCtrl.preemptCleared
	a.runCtrl.preemptCleared = 0
	return true, cleared
}

func (a *Agent) setRunPhase(phase RunPhase, step, maxStep int, activeTools []string) {
	a.ctrlMu.Lock()
	if a.runCtrl == nil {
		a.ctrlMu.Unlock()
		return
	}
	a.runCtrl.phase = phase
	if step > 0 {
		a.runCtrl.step = step
	}
	if maxStep > 0 {
		a.runCtrl.maxStep = maxStep
	}
	a.runCtrl.activeTools = append([]string(nil), activeTools...)
	a.ctrlMu.Unlock()

	a.notifyRunState(a.GetRunStatus())
}

func (a *Agent) wrapInterruptError(err error) error {
	a.ctrlMu.Lock()
	var reason string
	if a.runCtrl != nil {
		reason = a.runCtrl.interruptReason
	}
	a.ctrlMu.Unlock()

	base := err
	if base == nil {
		base = context.Canceled
	}
	if reason != "" {
		return fmt.Errorf("%w: %s (%w)", ErrInterrupted, reason, base)
	}
	return fmt.Errorf("%w (%w)", ErrInterrupted, base)
}

// DroppedQueuedInputs 返回因队列满被淘汰的排队输入总数。
func (a *Agent) DroppedQueuedInputs() int64 {
	if a == nil {
		return 0
	}
	return a.droppedQueued.Load()
}
