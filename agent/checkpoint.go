package agent

import (
	"fmt"
	"strings"

	"github.com/flint-way/core/sandbox"
)

const defaultMaxCheckpoints = 30

type Checkpoint = sandbox.Checkpoint
type CheckpointSummary = sandbox.CheckpointSummary
type CheckpointDiff = sandbox.CheckpointDiff
type CheckpointManager = sandbox.CheckpointManager

var NewCheckpointManager = sandbox.NewCheckpointManager

func cloneMessages(msgs []Message) []Message { return sandbox.CloneMessages(msgs) }
func cloneSteps(steps []TaskStep) []TaskStep { return sandbox.CloneSteps(steps) }
func countUserTurns(msgs []Message) int      { return sandbox.CountUserTurns(msgs) }
func toCheckpointSummary(cp Checkpoint) CheckpointSummary {
	return sandbox.ToCheckpointSummary(cp)
}
func (a *Agent) saveCheckpointLocked(label string, auto bool) CheckpointSummary {
	if a.Checkpoints == nil {
		a.Checkpoints = NewCheckpointManager(defaultMaxCheckpoints)
	}
	return a.Checkpoints.Save(Checkpoint{
		Label:      label,
		Auto:       auto,
		Model:      a.Model,
		TurnCount:  countUserTurns(a.Messages),
		TokensUsed: a.tokensUsed,
		Messages:   a.Messages,
		Steps:      a.GetSteps(),
	})
}

// SaveCheckpoint 手动保存当前执行状态的检查点。
func (a *Agent) SaveCheckpoint(label string) CheckpointSummary {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if strings.TrimSpace(label) == "" {
		label = fmt.Sprintf("manual:turn-%d", countUserTurns(a.Messages))
	}
	return a.saveCheckpointLocked(label, false)
}

// ListCheckpoints 返回当前会话的检查点列表（最新在前）。
func (a *Agent) ListCheckpoints() []CheckpointSummary {
	if a.Checkpoints == nil {
		return nil
	}
	return a.Checkpoints.List()
}

// RestoreCheckpoint 时间旅行回退到指定检查点（回退前自动保存 "auto:before-restore" 以便撤销回退）。
func (a *Agent) RestoreCheckpoint(id string) (CheckpointSummary, error) {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if a.Checkpoints == nil {
		return CheckpointSummary{}, fmt.Errorf("检查点管理器未初始化")
	}
	cp, ok := a.Checkpoints.Get(id)
	if !ok {
		return CheckpointSummary{}, fmt.Errorf("检查点不存在: %s", id)
	}

	a.saveCheckpointLocked("auto:before-restore", true)
	a.Messages = cloneMessages(cp.Messages)
	a.setSteps(cp.Steps)
	a.tokensUsed = cp.TokensUsed
	_ = a.saveMessages()
	if a.ToolCache != nil {
		a.ToolCache.InvalidateAll("checkpoint_restored")
	}
	a.RecordTrace(TraceEvent{
		Type:   "checkpoint_restored",
		Status: "ok",
		Detail: cp.ID + " " + cp.Label,
	})
	return toCheckpointSummary(cp), nil
}

// ForkFromCheckpoint 从指定检查点分叉出一条全新独立会话并切换过去（不影响原会话历史）。
func (a *Agent) ForkFromCheckpoint(id, newTitle string) (string, error) {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if !a.EnableMemory || a.MemoryStore == nil {
		return "", fmt.Errorf("记忆功能未启用，无法分叉持久化会话")
	}
	if a.Checkpoints == nil {
		return "", fmt.Errorf("检查点管理器未初始化")
	}
	cp, ok := a.Checkpoints.Get(id)
	if !ok {
		return "", fmt.Errorf("检查点不存在: %s", id)
	}

	title := strings.TrimSpace(newTitle)
	if title == "" {
		title = "Fork: " + cp.Label
	}
	forked := a.MemoryStore.Create(title)
	if err := a.MemoryStore.ReplaceMessages(forked.ID, cloneMessages(cp.Messages)); err != nil {
		return "", err
	}
	a.setCurrentSession(forked)
	a.Messages = cloneMessages(cp.Messages)
	a.tokensUsed = cp.TokensUsed
	a.setSteps(cp.Steps)
	a.Checkpoints.Clear()
	a.saveCheckpointLocked("fork:"+cp.Label, false)
	if a.ToolCache != nil {
		a.ToolCache.InvalidateAll("checkpoint_forked")
	}
	return forked.ID, nil
}

// DiffCheckpoints 对比两个检查点之间的消息增减、用户轮次变化、新增工具调用与 Token 差值。
func (a *Agent) DiffCheckpoints(fromID, toID string) (CheckpointDiff, error) {
	if a.Checkpoints == nil {
		return CheckpointDiff{}, fmt.Errorf("检查点管理器未初始化")
	}
	fromCP, ok := a.Checkpoints.Get(fromID)
	if !ok {
		return CheckpointDiff{}, fmt.Errorf("起始检查点不存在: %s", fromID)
	}
	toCP, ok := a.Checkpoints.Get(toID)
	if !ok {
		return CheckpointDiff{}, fmt.Errorf("目标检查点不存在: %s", toID)
	}

	common := 0
	limit := len(fromCP.Messages)
	if len(toCP.Messages) < limit {
		limit = len(toCP.Messages)
	}
	for common < limit {
		fm := fromCP.Messages[common]
		tm := toCP.Messages[common]
		if fm.Role != tm.Role || fm.Message != tm.Message || fm.ToolCallID != tm.ToolCallID {
			break
		}
		common++
	}

	var addedTools []string
	for _, m := range toCP.Messages[common:] {
		for _, tc := range m.ToolCalls {
			if tc.Function.Name != "" {
				addedTools = append(addedTools, tc.Function.Name)
			}
		}
	}

	return CheckpointDiff{
		FromID:          fromID,
		ToID:            toID,
		MessagesAdded:   len(toCP.Messages) - common,
		MessagesRemoved: len(fromCP.Messages) - common,
		UserTurnsDelta:  toCP.TurnCount - fromCP.TurnCount,
		ToolCallsAdded:  addedTools,
		TokensDelta:     toCP.TokensUsed - fromCP.TokensUsed,
	}, nil
}
