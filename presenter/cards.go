package presenter

import "time"

// ErrorCategory 与 core 模型错误分类字符串对齐（跨端契约），
// 另加 tool/internal 覆盖非模型失败。端侧按分类选图标/色，
// 标题与建议由产生端按 core 口径填入，三端文案一致。
type ErrorCategory string

const (
	ErrCatConnection    ErrorCategory = "connection"
	ErrCatTimeout       ErrorCategory = "timeout"
	ErrCatAuth          ErrorCategory = "auth"
	ErrCatForbidden     ErrorCategory = "forbidden"
	ErrCatQuota         ErrorCategory = "quota"
	ErrCatNotFound      ErrorCategory = "not_found"
	ErrCatRateLimit     ErrorCategory = "rate_limit"
	ErrCatServer        ErrorCategory = "server"
	ErrCatBadRequest    ErrorCategory = "bad_request"
	ErrCatEmptyResponse ErrorCategory = "empty_response"
	ErrCatTruncated     ErrorCategory = "truncated"
	ErrCatCanceled      ErrorCategory = "canceled"
	ErrCatTool          ErrorCategory = "tool"
	ErrCatInternal      ErrorCategory = "internal"
	ErrCatUnknown       ErrorCategory = "unknown"
)

// ErrorStatus 是错误卡生命周期：活跃 → 已重试 / 已关闭。
// 失败必须出声：错误卡在被用户处理前一直留在投影里。
type ErrorStatus string

const (
	ErrorActive    ErrorStatus = "active"
	ErrorRetried   ErrorStatus = "retried"
	ErrorDismissed ErrorStatus = "dismissed"
)

// ErrorCard 是错误卡投影：人话标题 + 建议动作 + 原始错误引用
// （折叠展示）。Retryable 为真时端侧提供重试动作。
type ErrorCard struct {
	ID         string        `json:"id"`
	Category   ErrorCategory `json:"category"`
	Title      string        `json:"title"`
	Suggestion string        `json:"suggestion,omitempty"`
	DetailRef  Ref           `json:"detail_ref,omitempty"`
	StatusCode int           `json:"status_code,omitempty"`
	Retryable  bool          `json:"retryable,omitempty"`
	Status     ErrorStatus   `json:"status"`
	RaisedAt   time.Time     `json:"raised_at,omitempty"`
	ResolvedAt time.Time     `json:"resolved_at,omitempty"`
}

// AskStatus 是反问卡生命周期。
type AskStatus string

const (
	AskPending   AskStatus = "pending"
	AskAnswered  AskStatus = "answered"
	AskCancelled AskStatus = "cancelled"
)

// AskQuestion 是反问卡中的一个结构化问题。ID 由产生端给出或
// 归约时按位置补齐（q0/q1…），答案按 ID 对账。
type AskQuestion struct {
	ID          string   `json:"id"`
	Question    string   `json:"question"`
	Options     []string `json:"options,omitempty"`
	MultiSelect bool     `json:"multi_select,omitempty"`
}

// AskCard 是反问卡投影：问题与选项是语义内容本身（非正文
// 副本），直接携带；答案回填后保留在快照中供历史渲染。
type AskCard struct {
	ID         string            `json:"id"`
	Questions  []AskQuestion     `json:"questions"`
	Status     AskStatus         `json:"status"`
	Answers    map[string]string `json:"answers,omitempty"`
	AskedAt    time.Time         `json:"asked_at,omitempty"`
	AnsweredAt time.Time         `json:"answered_at,omitempty"`
}

// ReasoningFold 是思考折叠的语义状态：思考正文走引用制，
// presenter 只管「有没有思考、是否折叠」。默认折叠。
type ReasoningFold struct {
	Ref     Ref  `json:"ref,omitempty"`
	Present bool `json:"present,omitempty"`
	Folded  bool `json:"folded"`
}

func (v *TurnView) findError(id string) int {
	for i := range v.Errors {
		if v.Errors[i].ID == id {
			return i
		}
	}
	return -1
}

func (v *TurnView) findAsk(id string) int {
	for i := range v.Asks {
		if v.Asks[i].ID == id {
			return i
		}
	}
	return -1
}
