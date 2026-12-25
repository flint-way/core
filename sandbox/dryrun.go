package sandbox

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/flint-way/core/agent/observability"
	"github.com/flint-way/core/agent/policy"
	"github.com/flint-way/core/types"
)

// StagedAction 描述预演模式下被暂存的写/执行操作。
type StagedAction struct {
	ID        string    `json:"id"`
	Tool      string    `json:"tool"`
	Arguments string    `json:"arguments"`
	Tier      string    `json:"tier"`
	Reason    string    `json:"reason"`
	Summary   string    `json:"summary"`
	CreatedAt time.Time `json:"created_at"`
}

// CommitResult 描述提交暂存操作后的单条执行结果。
type CommitResult struct {
	ID      string `json:"id"`
	Tool    string `json:"tool"`
	Summary string `json:"summary"`
	Output  string `json:"output,omitempty"`
	Error   string `json:"error,omitempty"`
	// RolledBack 该操作已被验证失败触发的回滚撤销（文件已恢复到提交前状态）。
	RolledBack bool `json:"rolled_back,omitempty"`
}

// CommitOutcome 是 CommitStaged 的完整结果：逐条执行结果 + 验证结论 + 回滚明细。
type CommitOutcome struct {
	Results []CommitResult `json:"results"`
	// Verify 验证结论；Verifier 未配置时 Configured=false。
	Verify *VerifyResult `json:"verify,omitempty"`
	// RolledBack 本次提交是否因验证失败被整体回滚。
	RolledBack bool `json:"rolled_back"`
	// RollbackDetails 回滚时每个文件的恢复说明。
	RollbackDetails []string `json:"rollback_details,omitempty"`
	// RollbackErrors 回滚失败的文件（需人工处理）。
	RollbackErrors []string `json:"rollback_errors,omitempty"`
}

// DryRunManager 管理预演沙箱开关与待提交变更队列（线程安全）。
type DryRunManager struct {
	mu      sync.Mutex
	enabled bool
	seq     int64
	staged  []StagedAction
}

// NewDryRunManager 创建预演模式管理器（默认关闭）。
func NewDryRunManager() *DryRunManager {
	return &DryRunManager{}
}

func (m *DryRunManager) IsEnabled() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.enabled
}

func (m *DryRunManager) SetEnabled(v bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.enabled = v
	m.mu.Unlock()
}

func SummarizeStagedCall(name, rawArgs string) string {
	args := policy.ParseArgsMap(rawArgs)
	var target string
	for _, k := range []string{"path", "file", "target", "command", "cmd", "dir"} {
		if v := policy.StrArg(args, k); v != "" {
			target = v
			break
		}
	}
	if target != "" {
		return fmt.Sprintf("%s(%s)", name, observability.TruncLong(target, 120))
	}
	trimmed := strings.TrimSpace(rawArgs)
	if trimmed == "" || trimmed == "{}" {
		return name + "()"
	}
	return fmt.Sprintf("%s(%s)", name, observability.TruncLong(trimmed, 120))
}

// Stage 将一次高风险工具调用暂存到队列，返回生成的 StagedAction。
func (m *DryRunManager) Stage(call types.ToolCall, dec policy.PolicyDecision) StagedAction {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	act := StagedAction{
		ID:        fmt.Sprintf("stg-%d", m.seq),
		Tool:      call.Function.Name,
		Arguments: call.Function.Arguments,
		Tier:      dec.Tier,
		Reason:    dec.Reason,
		Summary:   SummarizeStagedCall(call.Function.Name, call.Function.Arguments),
		CreatedAt: time.Now(),
	}
	m.staged = append(m.staged, act)
	return act
}

// StageRaw 追加一条已构造好的 StagedAction（不递增 seq、不做摘要），供 StageForTest 使用。
func (m *DryRunManager) StageRaw(act StagedAction) StagedAction {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged = append(m.staged, act)
	return act
}

// List 返回当前暂存队列的副本。
func (m *DryRunManager) List() []StagedAction {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.staged) == 0 {
		return nil
	}
	out := make([]StagedAction, len(m.staged))
	copy(out, m.staged)
	return out
}

// TakeAll 原子取出并清空当前全部暂存操作。
func (m *DryRunManager) TakeAll() []StagedAction {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.staged) == 0 {
		return nil
	}
	out := make([]StagedAction, len(m.staged))
	copy(out, m.staged)
	m.staged = nil
	return out
}

// Discard 清空暂存队列并返回丢弃条数。
func (m *DryRunManager) Discard() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.staged)
	m.staged = nil
	return n
}
