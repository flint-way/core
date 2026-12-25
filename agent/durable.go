package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/flint-way/core/scheduler"
	"github.com/flint-way/core/store"
)

// HandoffSummary 描述单个 Milestone 完成后传递给下一阶段的结构化交接单。
type HandoffSummary struct {
	CompletedGoal string   `json:"completed_goal"`
	KeyChanges    []string `json:"key_changes,omitempty"`
	OpenRisks     []string `json:"open_risks,omitempty"`
	NextStep      string   `json:"next_step,omitempty"`
}

// MilestoneSpec 定义持久化长程任务中的单个显式阶段。
type MilestoneSpec struct {
	ID            string   `json:"id"`
	Title         string   `json:"title"`
	Goal          string   `json:"goal"`
	Preconditions []string `json:"preconditions,omitempty"`
	ExitCriteria  []string `json:"exit_criteria,omitempty"`
	MaxSteps      int64    `json:"max_steps,omitempty"`
	MaxCostUSD    float64  `json:"max_cost_usd,omitempty"`
}

// DurableRunOptions 配置 StartDurableRun 的输入参数。
type DurableRunOptions struct {
	RunID       string
	SessionID   string
	ParentRunID string
	Input       string
	Milestones  []MilestoneSpec
}

// ValidateRunTransition 严格校验持久化 Run 状态机的合法状态流转。
func ValidateRunTransition(from, to store.RunStatus) error {
	if from == to {
		return nil
	}
	allowed := map[store.RunStatus]map[store.RunStatus]bool{
		store.RunStatusPending: {
			store.RunStatusRunning:   true,
			store.RunStatusCancelled: true,
		},
		store.RunStatusRunning: {
			store.RunStatusWaitingApproval: true,
			store.RunStatusWaitingInput:    true,
			store.RunStatusPaused:          true,
			store.RunStatusScheduled:       true,
			store.RunStatusCompleted:       true,
			store.RunStatusFailed:          true,
			store.RunStatusCancelled:       true,
		},
		store.RunStatusWaitingApproval: {
			store.RunStatusRunning:   true,
			store.RunStatusCancelled: true,
			store.RunStatusFailed:    true,
		},
		store.RunStatusWaitingInput: {
			store.RunStatusRunning:   true,
			store.RunStatusCancelled: true,
			store.RunStatusFailed:    true,
		},
		store.RunStatusPaused: {
			store.RunStatusRunning:   true,
			store.RunStatusScheduled: true,
			store.RunStatusCancelled: true,
		},
		store.RunStatusScheduled: {
			store.RunStatusRunning:   true,
			store.RunStatusPaused:    true,
			store.RunStatusCancelled: true,
		},
	}
	if nexts, ok := allowed[from]; ok && nexts[to] {
		return nil
	}
	return fmt.Errorf("durable: invalid run transition %q -> %q", from, to)
}

func (a *Agent) requireDurableStores() error {
	if a.stores.Runs == nil || a.stores.Sessions == nil || a.stores.Milestones == nil {
		return errors.New("durable: RunStore, SessionStore, and MilestoneStore must be configured via WithStores")
	}
	return nil
}

func (a *Agent) isRunPaused(runID string) bool {
	a.durablePauseMu.Lock()
	defer a.durablePauseMu.Unlock()
	return a.pausedRuns[runID]
}

func (a *Agent) setRunPaused(runID string, paused bool) {
	a.durablePauseMu.Lock()
	if a.pausedRuns == nil {
		a.pausedRuns = make(map[string]bool)
	}
	if paused {
		a.pausedRuns[runID] = true
	} else {
		delete(a.pausedRuns, runID)
	}
	a.durablePauseMu.Unlock()
}

// StartDurableRun 创建并执行支持跨进程暂停与恢复的持久化 Run（含显式 Milestone 阶段图）。
func (a *Agent) StartDurableRun(ctx context.Context, opts DurableRunOptions) (*store.RunRecord, error) {
	if err := a.requireDurableStores(); err != nil {
		return nil, err
	}
	runID := strings.TrimSpace(opts.RunID)
	if runID == "" {
		runID = fmt.Sprintf("run-%d", time.Now().UnixNano())
	}
	sessionID := strings.TrimSpace(opts.SessionID)
	if sessionID == "" {
		sessionID = "sess-" + runID
	}

	// 确保 Session 存在
	if _, err := a.stores.Sessions.Get(ctx, sessionID); errors.Is(err, store.ErrNotFound) {
		if err := a.stores.Sessions.Create(ctx, &store.SessionRecord{
			ID:      sessionID,
			Title:   opts.Input,
			WorkDir: a.WorkDir,
			Model:   a.Model,
		}); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}

	// 创建初始 Pending Run 并流转为 Running
	runRec := &store.RunRecord{
		ID:          runID,
		SessionID:   sessionID,
		ParentRunID: opts.ParentRunID,
		Status:      store.RunStatusPending,
		StepIndex:   0,
	}
	if err := a.stores.Runs.Create(ctx, runRec); err != nil {
		return nil, err
	}
	if err := ValidateRunTransition(runRec.Status, store.RunStatusRunning); err != nil {
		return nil, err
	}
	runRec.Status = store.RunStatusRunning
	if err := a.stores.Runs.Update(ctx, runRec); err != nil {
		return nil, err
	}

	// 持久化 Milestones（若未指定则自动生成单阶段）
	specs := opts.Milestones
	if len(specs) == 0 {
		specs = []MilestoneSpec{{
			ID:    runID + "-ms-1",
			Title: "Main Goal",
			Goal:  opts.Input,
		}}
	}
	milestones := make([]*store.MilestoneRecord, 0, len(specs))
	for i, sp := range specs {
		msID := strings.TrimSpace(sp.ID)
		if msID == "" {
			msID = fmt.Sprintf("%s-ms-%d", runID, i+1)
		}
		ms := &store.MilestoneRecord{
			ID:            msID,
			RunID:         runID,
			Seq:           i + 1,
			Title:         sp.Title,
			Goal:          sp.Goal,
			Preconditions: sp.Preconditions,
			ExitCriteria:  sp.ExitCriteria,
			MaxSteps:      sp.MaxSteps,
			MaxCostUSD:    sp.MaxCostUSD,
			Status:        store.MilestoneStatusPending,
		}
		if err := a.stores.Milestones.Save(ctx, ms); err != nil {
			return nil, err
		}
		milestones = append(milestones, ms)
	}

	a.setRunPaused(runID, false)
	return a.executeDurableMilestones(ctx, runRec, milestones, opts.Input)
}

// PauseRun 发出协作暂停信号并将 Run 持久化为 Paused 状态。
func (a *Agent) PauseRun(ctx context.Context, runID string) error {
	if err := a.requireDurableStores(); err != nil {
		return err
	}
	a.setRunPaused(runID, true)
	rec, err := a.stores.Runs.Get(ctx, runID)
	if err != nil {
		return err
	}
	if rec.Status == store.RunStatusPaused {
		return nil
	}
	if err := ValidateRunTransition(rec.Status, store.RunStatusPaused); err != nil {
		return err
	}
	rec.Status = store.RunStatusPaused
	return a.stores.Runs.Update(ctx, rec)
}

// ResumeRun 从 SQLite/Store 加载持久化状态并从断点 Milestone 精确续跑（支持跨进程全新 Agent 实例）。
func (a *Agent) ResumeRun(ctx context.Context, runID string) (*store.RunRecord, error) {
	if err := a.requireDurableStores(); err != nil {
		return nil, err
	}
	runRec, err := a.stores.Runs.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	if err := ValidateRunTransition(runRec.Status, store.RunStatusRunning); err != nil {
		return nil, err
	}
	runRec.Status = store.RunStatusRunning
	if err := a.stores.Runs.Update(ctx, runRec); err != nil {
		return nil, err
	}
	a.setRunPaused(runID, false)

	// 恢复会话消息到当前 Agent
	persistedMsgs, err := a.stores.Sessions.GetMessages(ctx, runRec.SessionID)
	if err == nil && len(persistedMsgs) > 0 {
		restored := make([]Message, 0, len(persistedMsgs))
		for _, pm := range persistedMsgs {
			restored = append(restored, Message{
				Role:        pm.Role,
				Message:     pm.Message,
				Reasoning:   pm.Reasoning,
				Attachments: pm.Attachments,
				ToolCalls:   pm.ToolCalls,
				ToolCallID:  pm.ToolCallID,
			})
		}
		a.runMu.Lock()
		a.Messages = restored
		a.runMu.Unlock()
	}

	milestones, err := a.stores.Milestones.ListByRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	return a.executeDurableMilestones(ctx, runRec, milestones, "")
}

// ScheduleRun 将 Run 置为 Scheduled 状态并在 scheduler 上注册自动唤醒续跑任务。
func (a *Agent) ScheduleRun(ctx context.Context, runID string, scheduleExpr string, sched *scheduler.Scheduler) error {
	if err := a.requireDurableStores(); err != nil {
		return err
	}
	if sched == nil {
		return errors.New("durable: scheduler is nil")
	}
	runRec, err := a.stores.Runs.Get(ctx, runID)
	if err != nil {
		return err
	}
	if err := ValidateRunTransition(runRec.Status, store.RunStatusScheduled); err != nil {
		return err
	}
	runRec.Status = store.RunStatusScheduled
	if err := a.stores.Runs.Update(ctx, runRec); err != nil {
		return err
	}

	jobID := "wakeup-" + runID
	return sched.Add(scheduler.JobSpec{
		ID:       jobID,
		Name:     "Wakeup Run " + runID,
		Schedule: scheduleExpr,
		Prompt:   runID,
		Enabled:  true,
		Metadata: map[string]string{"run_id": runID},
	})
}

// GetRunState 查询持久化 Run 及其所有 Milestone 阶段状态。
func (a *Agent) GetRunState(ctx context.Context, runID string) (*store.RunRecord, []*store.MilestoneRecord, error) {
	if err := a.requireDurableStores(); err != nil {
		return nil, nil, err
	}
	runRec, err := a.stores.Runs.Get(ctx, runID)
	if err != nil {
		return nil, nil, err
	}
	ms, err := a.stores.Milestones.ListByRun(ctx, runID)
	if err != nil {
		return nil, nil, err
	}
	return runRec, ms, nil
}

func (a *Agent) executeDurableMilestones(ctx context.Context, runRec *store.RunRecord, milestones []*store.MilestoneRecord, baseInput string) (*store.RunRecord, error) {
	var prevHandoff *HandoffSummary
	for _, ms := range milestones {
		if ms.Status == store.MilestoneStatusCompleted || ms.Status == store.MilestoneStatusSkipped {
			if ms.HandoffJSON != "" {
				var hs HandoffSummary
				if json.Unmarshal([]byte(ms.HandoffJSON), &hs) == nil {
					prevHandoff = &hs
				}
			}
			continue
		}

		// 检查是否收到协作暂停信号
		if a.isRunPaused(runRec.ID) {
			_ = a.persistSessionMessages(ctx, runRec.SessionID)
			if err := a.markRunPaused(ctx, runRec); err != nil {
				return runRec, err
			}
			return runRec, nil
		}

		if err := a.stores.Milestones.UpdateStatus(ctx, ms.ID, store.MilestoneStatusActive, ""); err != nil {
			return runRec, err
		}

		prompt := buildMilestonePrompt(baseInput, ms, prevHandoff)
		out, runErr := a.Run(ctx, prompt)
		runRec.StepIndex++
		_ = a.persistSessionMessages(ctx, runRec.SessionID)

		if runErr != nil {
			_ = a.stores.Milestones.UpdateStatus(ctx, ms.ID, store.MilestoneStatusFailed, "")
			runRec.Status = store.RunStatusFailed
			_ = a.stores.Runs.Update(ctx, runRec)
			return runRec, runErr
		}

		hs := HandoffSummary{
			CompletedGoal: ms.Title,
			KeyChanges:    []string{truncateDurableSummary(out, 240)},
			NextStep:      "proceed to next milestone",
		}
		hsBytes, _ := json.Marshal(hs)
		if err := a.stores.Milestones.UpdateStatus(ctx, ms.ID, store.MilestoneStatusCompleted, string(hsBytes)); err != nil {
			return runRec, err
		}
		prevHandoff = &hs

		if a.stores.Checkpoints != nil {
			a.runMu.Lock()
			msgCount := len(a.Messages)
			a.runMu.Unlock()
			_ = a.stores.Checkpoints.Save(ctx, &store.CheckpointRecord{
				ID:        fmt.Sprintf("%s-cp-%d", runRec.ID, ms.Seq),
				SessionID: runRec.SessionID,
				RunID:     runRec.ID,
				Label:     "milestone:" + ms.Title,
				MsgSeq:    msgCount,
			})
		}

		if err := a.stores.Runs.Update(ctx, runRec); err != nil {
			return runRec, err
		}

		// 在 Milestone 边界再次检查暂停信号（例如 RunMiddleware 中触发了 PauseRun）
		if a.isRunPaused(runRec.ID) {
			if err := a.markRunPaused(ctx, runRec); err != nil {
				return runRec, err
			}
			return runRec, nil
		}
	}

	if err := ValidateRunTransition(runRec.Status, store.RunStatusCompleted); err == nil {
		runRec.Status = store.RunStatusCompleted
		if err := a.stores.Runs.Update(ctx, runRec); err != nil {
			return runRec, err
		}
	}
	return runRec, nil
}

func (a *Agent) markRunPaused(ctx context.Context, runRec *store.RunRecord) error {
	if runRec.Status == store.RunStatusPaused {
		return a.stores.Runs.Update(ctx, runRec)
	}
	if err := ValidateRunTransition(runRec.Status, store.RunStatusPaused); err != nil {
		return err
	}
	runRec.Status = store.RunStatusPaused
	return a.stores.Runs.Update(ctx, runRec)
}

func (a *Agent) persistSessionMessages(ctx context.Context, sessionID string) error {
	if a.stores.Sessions == nil {
		return nil
	}
	a.runMu.Lock()
	msgs := append([]Message(nil), a.Messages...)
	a.runMu.Unlock()

	recs := make([]*store.MessageRecord, 0, len(msgs))
	for i, m := range msgs {
		recs = append(recs, &store.MessageRecord{
			ID:          fmt.Sprintf("%s-m-%d", sessionID, i+1),
			SessionID:   sessionID,
			Seq:         i + 1,
			Role:        m.Role,
			Message:     m.Message,
			Reasoning:   m.Reasoning,
			Attachments: m.Attachments,
			ToolCalls:   m.ToolCalls,
			ToolCallID:  m.ToolCallID,
		})
	}
	return a.stores.Sessions.ReplaceMessages(ctx, sessionID, recs)
}

func buildMilestonePrompt(baseInput string, ms *store.MilestoneRecord, prev *HandoffSummary) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("[Milestone %d: %s]\n目标: %s\n", ms.Seq, ms.Title, ms.Goal))
	if baseInput != "" && ms.Seq == 1 {
		sb.WriteString("总任务背景: " + baseInput + "\n")
	}
	if len(ms.ExitCriteria) > 0 {
		sb.WriteString("退出条件: " + strings.Join(ms.ExitCriteria, "; ") + "\n")
	}
	if prev != nil {
		sb.WriteString(fmt.Sprintf("\n[上一阶段交接单 (%s)]\n摘要: %s\n", prev.CompletedGoal, strings.Join(prev.KeyChanges, "; ")))
	}
	return sb.String()
}

func truncateDurableSummary(s string, maxRunes int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxRunes {
		return string(r)
	}
	return string(r[:maxRunes]) + "..."
}
