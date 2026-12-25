package types

import "time"

// AttachmentKind 定义多模态附件的标准化类别。
type AttachmentKind string

const (
	AttachmentKindImage    AttachmentKind = "image"
	AttachmentKindDocument AttachmentKind = "document"
	AttachmentKindText     AttachmentKind = "text"
	AttachmentKindBinary   AttachmentKind = "binary"
)

// Attachment 多模态附件（图片/文档/文本/二进制）。
type Attachment struct {
	ID        string            `json:"id,omitempty"`
	Kind      AttachmentKind    `json:"kind,omitempty"`
	Name      string            `json:"name"`
	Mime      string            `json:"mime"`
	Path      string            `json:"-"`
	URL       string            `json:"url,omitempty"`
	Base64    string            `json:"base64,omitempty"`
	Text      string            `json:"text,omitempty"`
	SizeBytes int64             `json:"size_bytes,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

// Function 描述一次模型请求调用的工具函数名与 JSON 参数。
type Function struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolCall 描述一次模型发起的工具调用。
type ToolCall struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

// Message 表示会话中的单条对话消息。
type Message struct {
	Role         string       `json:"role"`
	Message      string       `json:"content,omitempty"`
	Reasoning    string       `json:"reasoning,omitempty"`
	ReasoningSig string       `json:"reasoning_signature,omitempty"`
	Attachments  []Attachment `json:"attachments,omitempty"`
	ToolCalls    []ToolCall   `json:"tool_calls,omitempty"`
	ToolCallID   string       `json:"tool_call_id,omitempty"`
}

// TaskStep 表示任务执行清单中的单个步骤。
type TaskStep struct {
	Title  string `json:"title"`
	Status string `json:"status"` // pending | in_progress | done | failed
}

// TodoItem 待办清单中的单个条目。
type TodoItem struct {
	Content string `json:"content"`
	Status  string `json:"status"` // pending | in_progress | completed
}

// InputMode 定义中途输入消息的调度策略。
type InputMode string

const (
	InputModeSteer    InputMode = "steer"
	InputModeInject   InputMode = "inject"
	InputModeFollowUp InputMode = "followup"
	InputModePreempt  InputMode = "preempt"
)

// RunPhase 表示 Agent 当前的运行时阶段。
type RunPhase string

const (
	RunPhaseIdle           RunPhase = "idle"
	RunPhaseThinking       RunPhase = "thinking"
	RunPhaseTooling        RunPhase = "tooling"
	RunPhaseWaitingConfirm RunPhase = "waiting_confirm"
	RunPhaseSteering       RunPhase = "steering"
	RunPhasePreempting     RunPhase = "preempting"
	RunPhaseInterrupting   RunPhase = "interrupting"
)

// QueuedInput 表示运行中途插入或排队的用户引导消息。
type QueuedInput struct {
	ID          string       `json:"id,omitempty"`
	Mode        InputMode    `json:"mode,omitempty"`
	Message     string       `json:"message"`
	Attachments []Attachment `json:"attachments,omitempty"`
	CreatedAt   time.Time    `json:"created_at,omitempty"`
}

// EnqueueRequest 描述一次入队请求。
type EnqueueRequest struct {
	Message     string       `json:"message"`
	Attachments []Attachment `json:"attachments,omitempty"`
	Mode        InputMode    `json:"mode,omitempty"`
}

// RunStatus 描述当前 Agent 运行态快照，供 CLI/Desktop/Web 实时观测。
type RunStatus struct {
	RunID               string    `json:"run_id,omitempty"`
	Phase               RunPhase  `json:"phase"`
	Step                int       `json:"step"`
	MaxStep             int       `json:"max_step"`
	ActiveTools         []string  `json:"active_tools,omitempty"`
	QueueLen            int       `json:"queue_len"`
	MasterMode          bool      `json:"master_mode,omitempty"`
	StartedAt           time.Time `json:"started_at,omitempty"`
	LastInterruptReason string    `json:"last_interrupt_reason,omitempty"`
}
