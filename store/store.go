package store

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/flint-way/core/presenter"
	"github.com/flint-way/core/types"
)

var (
	// ErrNotFound 表示请求的记录不存在。
	ErrNotFound = errors.New("store: not found")
	// ErrConflict 表示乐观锁版本号冲突或资源已被占用。
	ErrConflict = errors.New("store: conflict")
)

// RunStatus 表示持久化 Run 状态机的状态。
type RunStatus string

const (
	RunStatusPending         RunStatus = "pending"
	RunStatusRunning         RunStatus = "running"
	RunStatusWaitingApproval RunStatus = "waiting_approval"
	RunStatusWaitingInput    RunStatus = "waiting_input"
	RunStatusPaused          RunStatus = "paused"
	RunStatusScheduled       RunStatus = "scheduled"
	RunStatusCompleted       RunStatus = "completed"
	RunStatusFailed          RunStatus = "failed"
	RunStatusCancelled       RunStatus = "cancelled"
)

// MilestoneStatus 表示长程子任务阶段的状态。
type MilestoneStatus string

const (
	MilestoneStatusPending   MilestoneStatus = "pending"
	MilestoneStatusActive    MilestoneStatus = "active"
	MilestoneStatusCompleted MilestoneStatus = "completed"
	MilestoneStatusFailed    MilestoneStatus = "failed"
	MilestoneStatusSkipped   MilestoneStatus = "skipped"
)

// ExperienceStatus 表示经验条目的生命周期状态。
type ExperienceStatus string

const (
	ExperienceStatusDraft      ExperienceStatus = "draft"
	ExperienceStatusVerified   ExperienceStatus = "verified"
	ExperienceStatusDeprecated ExperienceStatus = "deprecated"
)

// BoardTaskStatus 表示共享任务板任务状态。
type BoardTaskStatus string

const (
	BoardTaskStatusOpen       BoardTaskStatus = "open"
	BoardTaskStatusClaimed    BoardTaskStatus = "claimed"
	BoardTaskStatusInProgress BoardTaskStatus = "in_progress"
	BoardTaskStatusDone       BoardTaskStatus = "done"
	BoardTaskStatusFailed     BoardTaskStatus = "failed"
	BoardTaskStatusBlocked    BoardTaskStatus = "blocked"
)

// SessionRecord 表示会话元数据。
type SessionRecord struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	WorkDir   string    `json:"work_dir"`
	Model     string    `json:"model"`
	Summary   string    `json:"summary,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// MessageRecord 表示持久化消息条目。
type MessageRecord struct {
	ID          string             `json:"id"`
	SessionID   string             `json:"session_id"`
	Seq         int                `json:"seq"`
	Role        string             `json:"role"`
	Message     string             `json:"content,omitempty"`
	Reasoning   string             `json:"reasoning,omitempty"`
	Attachments []types.Attachment `json:"attachments,omitempty"`
	ToolCalls   []types.ToolCall   `json:"tool_calls,omitempty"`
	ToolCallID  string             `json:"tool_call_id,omitempty"`
	TokenCount  int                `json:"token_count,omitempty"`
	CreatedAt   time.Time          `json:"created_at"`
}

// RunRecord 表示持久化 Run 状态机记录。
type RunRecord struct {
	ID                 string     `json:"id"`
	SessionID          string     `json:"session_id"`
	ParentRunID        string     `json:"parent_run_id,omitempty"`
	Status             RunStatus  `json:"status"`
	StepIndex          int        `json:"step_index"`
	PendingToolJSON    string     `json:"pending_tool_json,omitempty"`
	QueuedInputsJSON   string     `json:"queued_inputs_json,omitempty"`
	DryRunSnapshotJSON string     `json:"dryrun_snapshot_json,omitempty"`
	BudgetUsedJSON     string     `json:"budget_used_json,omitempty"`
	LeaseUntil         *time.Time `json:"lease_until,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
}

// MilestoneRecord 表示长程子任务阶段记录。
type MilestoneRecord struct {
	ID            string          `json:"id"`
	RunID         string          `json:"run_id"`
	Seq           int             `json:"seq"`
	Title         string          `json:"title"`
	Goal          string          `json:"goal"`
	Preconditions []string        `json:"preconditions,omitempty"`
	ExitCriteria  []string        `json:"exit_criteria,omitempty"`
	MaxSteps      int64           `json:"max_steps,omitempty"`
	MaxCostUSD    float64         `json:"max_cost_usd,omitempty"`
	Status        MilestoneStatus `json:"status"`
	HandoffJSON   string          `json:"handoff_json,omitempty"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

// CheckpointRecord 表示会话时间旅行检查点记录。
type CheckpointRecord struct {
	ID          string    `json:"id"`
	SessionID   string    `json:"session_id"`
	RunID       string    `json:"run_id,omitempty"`
	Label       string    `json:"label"`
	MsgSeq      int       `json:"msg_seq"`
	MetricsJSON string    `json:"metrics_json,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// ExperienceRecord 表示经验库条目（支持 draft/verified/deprecated 生命周期）。
type ExperienceRecord struct {
	ID            string           `json:"id"`
	Scope         string           `json:"scope"`
	Category      string           `json:"category"`
	Status        ExperienceStatus `json:"status"`
	Title         string           `json:"title"`
	Content       string           `json:"content"`
	Tags          []string         `json:"tags,omitempty"`
	SourceTraceID string           `json:"source_trace_id,omitempty"`
	HitCount      int64            `json:"hit_count"`
	FailCount     int64            `json:"fail_count"`
	ExpiresAt     *time.Time       `json:"expires_at,omitempty"`
	CreatedAt     time.Time        `json:"created_at"`
	UpdatedAt     time.Time        `json:"updated_at"`
}

// BoardTaskRecord 表示多智能体共享任务板条目。
type BoardTaskRecord struct {
	ID           string          `json:"id"`
	RootRunID    string          `json:"root_run_id"`
	Title        string          `json:"title"`
	Description  string          `json:"description"`
	Status       BoardTaskStatus `json:"status"`
	OwnerAgentID string          `json:"owner_agent_id,omitempty"`
	Deps         []string        `json:"deps,omitempty"`
	Artifact     string          `json:"artifact,omitempty"`
	Version      int64           `json:"version"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

// AgentMessageRecord 表示 Actor 点对点邮箱消息。
type AgentMessageRecord struct {
	ID        string     `json:"id"`
	RootRunID string     `json:"root_run_id"`
	FromAgent string     `json:"from_agent"`
	ToAgent   string     `json:"to_agent"`
	Kind      string     `json:"kind"`
	Payload   string     `json:"payload"`
	AckedAt   *time.Time `json:"acked_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

// EvalRunRecord 表示评测套件执行批次记录。
type EvalRunRecord struct {
	ID           string    `json:"id"`
	SuiteID      string    `json:"suite_id"`
	PassRate     float64   `json:"pass_rate"`
	TotalTokens  int64     `json:"total_tokens"`
	TotalCostUSD float64   `json:"total_cost_usd"`
	CreatedAt    time.Time `json:"created_at"`
}

// EvalResultRecord 表示单个评测用例结果。
type EvalResultRecord struct {
	ID          string    `json:"id"`
	EvalRunID   string    `json:"eval_run_id"`
	CaseID      string    `json:"case_id"`
	Passed      bool      `json:"passed"`
	Summary     string    `json:"summary,omitempty"`
	DetailsJSON string    `json:"details_json,omitempty"`
	Tokens      int64     `json:"tokens"`
	CostUSD     float64   `json:"cost_usd"`
	ReplayID    string    `json:"replay_id,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// AuditRecord 表示风控审计记录（敏感字段已脱敏）。
type AuditRecord struct {
	ID         string    `json:"id"`
	RunID      string    `json:"run_id,omitempty"`
	AgentID    string    `json:"agent_id,omitempty"`
	ToolName   string    `json:"tool_name"`
	RiskTier   string    `json:"risk_tier"`
	Decision   string    `json:"decision"`
	ArgsMasked string    `json:"args_masked,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// TraceRecord 表示运行态轨迹事件记录。
type TraceRecord struct {
	ID          string    `json:"id"`
	RunID       string    `json:"run_id"`
	Step        int       `json:"step"`
	EventType   string    `json:"event_type"`
	PayloadJSON string    `json:"payload_json,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// AuditQuery 定义审计检索过滤条件。
type AuditQuery struct {
	RunID    string `json:"run_id,omitempty"`
	ToolName string `json:"tool_name,omitempty"`
	Keyword  string `json:"keyword,omitempty"`
	Limit    int    `json:"limit,omitempty"`
}

// SessionStore 管理会话与消息持久化。
type SessionStore interface {
	Create(ctx context.Context, s *SessionRecord) error
	Get(ctx context.Context, id string) (*SessionRecord, error)
	List(ctx context.Context, limit int) ([]*SessionRecord, error)
	Delete(ctx context.Context, id string) error
	AppendMessage(ctx context.Context, msg *MessageRecord) error
	ReplaceMessages(ctx context.Context, sessionID string, msgs []*MessageRecord) error
	GetMessages(ctx context.Context, sessionID string) ([]*MessageRecord, error)
	SetSummary(ctx context.Context, sessionID string, summary string) error
}

// RunStore 管理持久化 Run 状态机。
type RunStore interface {
	Create(ctx context.Context, run *RunRecord) error
	Get(ctx context.Context, id string) (*RunRecord, error)
	Update(ctx context.Context, run *RunRecord) error
	ListBySession(ctx context.Context, sessionID string) ([]*RunRecord, error)
	ListByStatus(ctx context.Context, status RunStatus, limit int) ([]*RunRecord, error)
}

// MilestoneStore 管理长程阶段记录。
type MilestoneStore interface {
	Save(ctx context.Context, m *MilestoneRecord) error
	ListByRun(ctx context.Context, runID string) ([]*MilestoneRecord, error)
	UpdateStatus(ctx context.Context, id string, status MilestoneStatus, handoffJSON string) error
}

// CheckpointStore 管理时间旅行检查点。
type CheckpointStore interface {
	Save(ctx context.Context, cp *CheckpointRecord) error
	Get(ctx context.Context, id string) (*CheckpointRecord, error)
	ListBySession(ctx context.Context, sessionID string) ([]*CheckpointRecord, error)
	Delete(ctx context.Context, id string) error
}

// ExperienceStore 管理跨会话经验库及生命周期状态。
type ExperienceStore interface {
	Save(ctx context.Context, exp *ExperienceRecord) error
	Get(ctx context.Context, id string) (*ExperienceRecord, error)
	List(ctx context.Context, scope string, status ExperienceStatus) ([]*ExperienceRecord, error)
	Search(ctx context.Context, query string, scope string, status ExperienceStatus, limit int) ([]*ExperienceRecord, error)
	UpdateStatus(ctx context.Context, id string, status ExperienceStatus) error
	RecordFeedback(ctx context.Context, id string, success bool) error
	Delete(ctx context.Context, id string) error
}

// TaskBoardStore 管理多智能体共享任务板。
type TaskBoardStore interface {
	CreateTask(ctx context.Context, task *BoardTaskRecord) error
	GetTask(ctx context.Context, id string) (*BoardTaskRecord, error)
	ListTasks(ctx context.Context, rootRunID string) ([]*BoardTaskRecord, error)
	ClaimTask(ctx context.Context, taskID, ownerAgentID string, expectedVersion int64) error
	UpdateStatus(ctx context.Context, taskID string, status BoardTaskStatus, artifact string) error
}

// MailboxStore 管理 Actor 点对点异步消息。
type MailboxStore interface {
	Send(ctx context.Context, msg *AgentMessageRecord) error
	ListPending(ctx context.Context, toAgent string, limit int) ([]*AgentMessageRecord, error)
	Ack(ctx context.Context, messageID string) error
}

// EvalStore 管理评测批次与用例结果。
type EvalStore interface {
	SaveRun(ctx context.Context, run *EvalRunRecord) error
	SaveResult(ctx context.Context, res *EvalResultRecord) error
	GetRun(ctx context.Context, id string) (*EvalRunRecord, error)
	ListRuns(ctx context.Context, suiteID string, limit int) ([]*EvalRunRecord, error)
	ListResults(ctx context.Context, evalRunID string) ([]*EvalResultRecord, error)
}

// AuditSink 管理风控审计写入与检索。
type AuditSink interface {
	Write(ctx context.Context, rec *AuditRecord) error
	Query(ctx context.Context, q AuditQuery) ([]*AuditRecord, error)
}

// TraceSink 管理运行轨迹写入与查询。
type TraceSink interface {
	Write(ctx context.Context, rec *TraceRecord) error
	ListByRun(ctx context.Context, runID string) ([]*TraceRecord, error)
}

// Bundle 聚合全部领域窄接口存储实现。
type Bundle struct {
	Sessions    SessionStore
	Runs        RunStore
	Milestones  MilestoneStore
	Checkpoints CheckpointStore
	Experiences ExperienceStore
	TaskBoard   TaskBoardStore
	Mailbox     MailboxStore
	Evals       EvalStore
	Audit       AuditSink
	Traces      TraceSink
	// Presenter 是 TurnViewSnapshot 快照存储（presenter 语义
	// 投影落盘）；nil 表示未装配，agent 启用 presenter 时
	// 可另行注入。sqlite/mem 实现均已装配。
	Presenter presenter.SnapshotStore
	Closer    io.Closer
}

// Close 释放底层存储资源（如 SQLite 连接）。
func (b Bundle) Close() error {
	if b.Closer != nil {
		return b.Closer.Close()
	}
	return nil
}
