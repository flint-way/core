package sandbox

import (
	"fmt"
	"github.com/flint-way/core/types"
	"strings"
	"sync"
	"time"
)

const defaultMaxCheckpoints = 30

// Checkpoint 保存某时刻完整的会话消息、步骤清单与 Token 状态快照。
type Checkpoint struct {
	ID           string           `json:"id"`
	Label        string           `json:"label"`
	Auto         bool             `json:"auto"`
	CreatedAt    time.Time        `json:"created_at"`
	Model        string           `json:"model"`
	TurnCount    int              `json:"turn_count"`
	MessageCount int              `json:"message_count"`
	TokensUsed   int64            `json:"tokens_used"`
	Messages     []types.Message  `json:"messages"`
	Steps        []types.TaskStep `json:"steps,omitempty"`
}

// CheckpointSummary 为不含消息体的轻量检查点元数据（供列表展示）。
type CheckpointSummary struct {
	ID           string    `json:"id"`
	Label        string    `json:"label"`
	Auto         bool      `json:"auto"`
	CreatedAt    time.Time `json:"created_at"`
	Model        string    `json:"model"`
	TurnCount    int       `json:"turn_count"`
	MessageCount int       `json:"message_count"`
	TokensUsed   int64     `json:"tokens_used"`
}

// CheckpointDiff 描述两个检查点之间的消息、轮次、工具调用与 Token 变化。
type CheckpointDiff struct {
	FromID          string   `json:"from_id"`
	ToID            string   `json:"to_id"`
	MessagesAdded   int      `json:"messages_added"`
	MessagesRemoved int      `json:"messages_removed"`
	UserTurnsDelta  int      `json:"user_turns_delta"`
	ToolCallsAdded  []string `json:"tool_calls_added,omitempty"`
	TokensDelta     int64    `json:"tokens_delta"`
}

// CheckpointManager 管理会话内的执行时间旅行检查点（环形淘汰，线程安全）。
type CheckpointManager struct {
	mu       sync.Mutex
	maxItems int
	seq      int64
	items    []Checkpoint
}

// NewCheckpointManager 创建检查点管理器（默认最多保留 30 个快照）。
func NewCheckpointManager(maxItems int) *CheckpointManager {
	if maxItems <= 0 {
		maxItems = defaultMaxCheckpoints
	}
	return &CheckpointManager{
		maxItems: maxItems,
	}
}

func CloneMessages(msgs []types.Message) []types.Message {
	if len(msgs) == 0 {
		return nil
	}
	out := make([]types.Message, len(msgs))
	for i, m := range msgs {
		cp := m
		if len(m.ToolCalls) > 0 {
			cp.ToolCalls = make([]types.ToolCall, len(m.ToolCalls))
			copy(cp.ToolCalls, m.ToolCalls)
		}
		if len(m.Attachments) > 0 {
			cp.Attachments = make([]types.Attachment, len(m.Attachments))
			copy(cp.Attachments, m.Attachments)
		}
		out[i] = cp
	}
	return out
}

func CloneSteps(steps []types.TaskStep) []types.TaskStep {
	if len(steps) == 0 {
		return nil
	}
	out := make([]types.TaskStep, len(steps))
	copy(out, steps)
	return out
}

func ToCheckpointSummary(cp Checkpoint) CheckpointSummary {
	return CheckpointSummary{
		ID:           cp.ID,
		Label:        cp.Label,
		Auto:         cp.Auto,
		CreatedAt:    cp.CreatedAt,
		Model:        cp.Model,
		TurnCount:    cp.TurnCount,
		MessageCount: cp.MessageCount,
		TokensUsed:   cp.TokensUsed,
	}
}

// Save 保存一个深拷贝检查点，超出容量时优先淘汰最早的自动检查点。
func (m *CheckpointManager) Save(cp Checkpoint) CheckpointSummary {
	if m == nil {
		return CheckpointSummary{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	m.seq++
	if strings.TrimSpace(cp.ID) == "" {
		cp.ID = fmt.Sprintf("cp-%d-%d", time.Now().UnixMilli(), m.seq)
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now()
	}
	cp.Messages = CloneMessages(cp.Messages)
	cp.Steps = CloneSteps(cp.Steps)
	cp.MessageCount = len(cp.Messages)

	m.items = append(m.items, cp)
	for len(m.items) > m.maxItems {
		evictIdx := -1
		for i, it := range m.items {
			if it.Auto {
				evictIdx = i
				break
			}
		}
		if evictIdx == -1 {
			evictIdx = 0
		}
		m.items = append(m.items[:evictIdx], m.items[evictIdx+1:]...)
	}
	return ToCheckpointSummary(cp)
}

// Get 按 ID 获取检查点深拷贝。
func (m *CheckpointManager) Get(id string) (Checkpoint, bool) {
	if m == nil || strings.TrimSpace(id) == "" {
		return Checkpoint{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, it := range m.items {
		if it.ID == id {
			cp := it
			cp.Messages = CloneMessages(it.Messages)
			cp.Steps = CloneSteps(it.Steps)
			return cp, true
		}
	}
	return Checkpoint{}, false
}

// List 按时间倒序返回全部检查点摘要。
func (m *CheckpointManager) List() []CheckpointSummary {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]CheckpointSummary, 0, len(m.items))
	for i := len(m.items) - 1; i >= 0; i-- {
		out = append(out, ToCheckpointSummary(m.items[i]))
	}
	return out
}

// Clear 清空全部检查点（如切换会话时）。
func (m *CheckpointManager) Clear() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.items = nil
	m.mu.Unlock()
}

func CountUserTurns(msgs []types.Message) int {
	n := 0
	for _, m := range msgs {
		if m.Role == "user" {
			n++
		}
	}
	return n
}
