package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/flint-way/core/tool"
	"github.com/flint-way/core/types"
)

// EventType 定义统一流式事件类别。
type EventType string

const (
	EventTextDelta      EventType = "text_delta"
	EventReasoningDelta EventType = "reasoning_delta"
	EventReasoningSig   EventType = "reasoning_sig"
	EventToolCallDelta  EventType = "tool_call_delta"
	EventUsage          EventType = "usage"
	EventDone           EventType = "done"
)

// Provider 统一抽象大模型厂商驱动。三家适配器都是自研薄 HTTP
// 客户端（anthropic.go / openai.go / gemini.go），不依赖任何厂商
// SDK 或 Eino 模型组件；协议细节封在各自文件里，共享传输原语见
// transport.go，接口与类型不泄漏任何厂商类型。添加模型时按协议
// 名从 Registry 选适配器，宿主零感知；新厂商 = 新加一个适配器文件。
type Provider interface {
	Name() string
	Stream(ctx context.Context, req *Request) (Stream, error)
	Complete(ctx context.Context, req *Request) (*Response, error)
	Embed(ctx context.Context, req *EmbedRequest) (*EmbedResponse, error)
}

// Stream 表示大模型流式响应迭代器；结束时 Next() 返回 (nil, io.EOF)。
type Stream interface {
	Next() (*StreamEvent, error)
	Close() error
}

// SystemBlock 表示支持逐块标记 Prompt Cache 断点的系统提示词片段。
type SystemBlock struct {
	Text         string `json:"text"`
	CacheControl string `json:"cache_control,omitempty"` // 例如 "ephemeral"
	CacheTTL     string `json:"cache_ttl,omitempty"`     // "" 或 "5m" = 默认 5 分钟；"1h" = 1 小时
}

// JSONSchema 描述原生结构化输出（Structured Output）约束。
type JSONSchema struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Schema      map[string]any `json:"schema"`
	Strict      bool           `json:"strict,omitempty"`
}

// ThinkingConfig 统一思考模式配置。
type ThinkingConfig struct {
	Enabled      bool   `json:"enabled"`
	BudgetTokens int    `json:"budget_tokens,omitempty"` // Anthropic / Gemini
	Effort       string `json:"effort,omitempty"`        // OpenAI: low | medium | high
}

// Request 描述统一模型推理请求。
type Request struct {
	Model          string
	SystemBlocks   []SystemBlock
	Messages       []types.Message
	Tools          []tool.ToolDefinition
	ResponseSchema *JSONSchema
	Thinking       *ThinkingConfig
	MaxTokens      int
	Temperature    *float64
	// HistoryCacheIndex 是历史滚动 Prompt Cache 断点的位置：
	// -1 = 无滚动断点；>=0 = 在 Messages[该下标] 的最后一个内容块
	// 打 cache_control 断点。注意零值 0 表示断点在第一条消息，
	// 不需要断点时必须显式设 -1。
	HistoryCacheIndex int
	CacheTTL          string // 滚动断点的 TTL，语义同 SystemBlock.CacheTTL
}

// Prompt Cache TTL 取值（SystemBlock.CacheTTL / Request.CacheTTL）。
const (
	CacheTTL5m = "5m" // 厂商默认 5 分钟
	CacheTTL1h = "1h" // 1 小时
)

// NewRequest 构造带安全默认值的请求：HistoryCacheIndex=-1（无滚动断点）。
// 直接用结构体字面量构造时注意零值 0 表示断点在第一条消息，
// 不需要滚动断点必须显式设 -1，推荐统一走本构造器。
func NewRequest(model string) *Request {
	return &Request{Model: model, HistoryCacheIndex: -1}
}

// ToolCallDelta 表示流式工具调用增量片段。
type ToolCallDelta struct {
	Index     int
	ID        string
	Name      string
	Arguments string
}

// 归一化后的生成结束原因（StreamEvent.FinishReason /
// Response.FinishReason 的取值口径，跨厂商契约，不要随意改名）：
// OpenAI finish_reason、Anthropic stop_reason、Gemini finishReason
// 都映射到这组值，未知厂商值小写原样透传。
const (
	FinishReasonStop          = "stop"           // 正常结束（stop / end_turn / STOP…）
	FinishReasonLength        = "length"         // 输出上限截断（length / max_tokens / MAX_TOKENS）
	FinishReasonToolCalls     = "tool_calls"     // 工具调用结束（tool_calls / tool_use）
	FinishReasonContentFilter = "content_filter" // 安全拦截（content_filter / SAFETY / refusal…）
)

// NormalizeFinishReason 把厂商原始结束原因映射为归一化口径；
// 空输入返回空。截断判定只认 FinishReasonLength，避免上层
// 各自维护一份厂商字符串表漏掉某家。
func NormalizeFinishReason(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "length", "max_tokens", "max_output_tokens", "max_completion_tokens":
		return FinishReasonLength
	case "stop", "end_turn", "stop_sequence", "eos":
		return FinishReasonStop
	case "tool_calls", "tool_use", "function_call":
		return FinishReasonToolCalls
	case "content_filter", "safety", "recitation", "blocklist",
		"prohibited_content", "spii", "refusal", "blocked":
		return FinishReasonContentFilter
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// IsTruncationFinishReason 判断结束原因（归一化值或厂商原始值）
// 是否为输出上限截断。
func IsTruncationFinishReason(reason string) bool {
	return NormalizeFinishReason(reason) == FinishReasonLength
}

// StreamEvent 表示统一流式增量事件。
type StreamEvent struct {
	Type         EventType
	Text         string
	Reasoning    string
	ReasoningSig string
	ToolCall     *ToolCallDelta
	Usage        *Usage
	// FinishReason 仅 EventDone 事件携带：归一化结束原因。
	// 截断（FinishReasonLength）时正文/工具参数可能不完整，
	// 上层必须显式报错，不得当正常完成。
	FinishReason string
}

// Usage 记录单次调用的 Token 消耗与缓存命中统计。
type Usage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	CachedTokens        int `json:"cached_tokens,omitempty"`
	CacheCreationTokens int `json:"cache_creation_tokens,omitempty"`
}

// Response 表示聚合后的完整模型响应。
type Response struct {
	Message types.Message
	Usage   Usage
	// FinishReason 归一化结束原因（见 FinishReason* 常量），
	// 厂商未给出时为空。截断时 Message 是不完整半截。
	FinishReason string
}

// Truncated 报告本次生成是否因输出上限被截断。
func (r *Response) Truncated() bool {
	return r != nil && IsTruncationFinishReason(r.FinishReason)
}

// EmbedRequest 描述文本向量化请求。
type EmbedRequest struct {
	Model string
	Texts []string
}

// EmbedResponse 描述文本向量化结果。
type EmbedResponse struct {
	Embeddings [][]float32
}

// APIError 表示标准化后的厂商 HTTP 错误，供重试与跨厂商熔断使用。
type APIError struct {
	StatusCode int
	Provider   string
	Code       string
	Message    string
	Retryable  bool
	Failover   bool
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s api error (%d/%s): %s", e.Provider, e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("%s api error (%d): %s", e.Provider, e.StatusCode, e.Message)
}

// statusFromErrorCode 把流中途 error 对象的错误码映射回 HTTP 状态，
// 避免 429/401 等被一律压成 502 丢掉分类；无法识别时用 fallback。
// code 可能是数字字符串（OpenAI 兼容网关）或类型名
// （rate_limit_error / authentication_error / overloaded_error…）。
func statusFromErrorCode(code string, fallback int) int {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		return fallback
	}
	if n, err := strconv.Atoi(code); err == nil {
		if n >= 400 && n <= 599 {
			return n
		}
		return fallback
	}
	switch {
	case strings.Contains(code, "rate_limit") || strings.Contains(code, "too_many_requests"):
		return http.StatusTooManyRequests
	case strings.Contains(code, "authentication") || strings.Contains(code, "invalid_api_key") || strings.Contains(code, "unauthorized"):
		return http.StatusUnauthorized
	case strings.Contains(code, "permission") || strings.Contains(code, "forbidden"):
		return http.StatusForbidden
	case strings.Contains(code, "not_found") || strings.Contains(code, "model_not_found"):
		return http.StatusNotFound
	case strings.Contains(code, "quota") || strings.Contains(code, "billing") || strings.Contains(code, "insufficient"):
		return http.StatusPaymentRequired
	case strings.Contains(code, "overloaded"):
		return http.StatusServiceUnavailable
	case strings.Contains(code, "invalid_request") || strings.Contains(code, "bad_request"):
		return http.StatusBadRequest
	case strings.Contains(code, "timeout") || strings.Contains(code, "deadline"):
		return http.StatusGatewayTimeout
	default:
		return fallback
	}
}

func classifyHTTPStatus(providerName string, status int, code, msg string) *APIError {
	retryable := status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
	failover := retryable || status == http.StatusPaymentRequired || status == http.StatusNotFound
	return &APIError{
		StatusCode: status,
		Provider:   providerName,
		Code:       code,
		Message:    msg,
		Retryable:  retryable,
		Failover:   failover,
	}
}

// CollectStream 消费完整 Stream 并聚合为单一 Response。
func CollectStream(st Stream) (*Response, error) {
	if st == nil {
		return nil, errors.New("provider: nil stream")
	}
	defer st.Close()

	var textBuf strings.Builder
	var reasonBuf strings.Builder
	var sigBuf strings.Builder
	toolMap := make(map[int]*types.ToolCall)
	var usage Usage
	finishReason := ""

	for {
		ev, err := st.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if ev == nil {
			continue
		}
		switch ev.Type {
		case EventTextDelta:
			textBuf.WriteString(ev.Text)
		case EventReasoningDelta:
			reasonBuf.WriteString(ev.Reasoning)
		case EventReasoningSig:
			sigBuf.WriteString(ev.ReasoningSig)
		case EventToolCallDelta:
			if ev.ToolCall != nil {
				tc, ok := toolMap[ev.ToolCall.Index]
				if !ok {
					tc = &types.ToolCall{Type: "function"}
					toolMap[ev.ToolCall.Index] = tc
				}
				if ev.ToolCall.ID != "" {
					tc.ID = ev.ToolCall.ID
				}
				if ev.ToolCall.Name != "" {
					tc.Function.Name = ev.ToolCall.Name
				}
				if ev.ToolCall.Arguments != "" {
					tc.Function.Arguments += ev.ToolCall.Arguments
				}
			}
		case EventUsage:
			if ev.Usage != nil {
				usage = *ev.Usage
			}
		case EventDone:
			if ev.FinishReason != "" {
				finishReason = NormalizeFinishReason(ev.FinishReason)
			}
		}
	}

	var toolCalls []types.ToolCall
	if len(toolMap) > 0 {
		indices := make([]int, 0, len(toolMap))
		for idx := range toolMap {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for _, idx := range indices {
			toolCalls = append(toolCalls, *toolMap[idx])
		}
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	return &Response{
		Message: types.Message{
			Role:         "assistant",
			Message:      textBuf.String(),
			Reasoning:    reasonBuf.String(),
			ReasoningSig: sigBuf.String(),
			ToolCalls:    toolCalls,
		},
		Usage:        usage,
		FinishReason: finishReason,
	}, nil
}

// Registry 管理多个 Provider 的注册与按模型名路由。
type Registry struct {
	mu        sync.RWMutex
	providers map[string]Provider
}

// NewRegistry 创建空 Provider 注册表。
func NewRegistry() *Registry {
	return &Registry{
		providers: make(map[string]Provider),
	}
}

// Register 注册或覆盖指定名称的 Provider。
func (r *Registry) Register(p Provider) {
	if r == nil || p == nil {
		return
	}
	r.mu.Lock()
	r.providers[strings.ToLower(strings.TrimSpace(p.Name()))] = p
	r.mu.Unlock()
}

// Get 按名称查找 Provider。
func (r *Registry) Get(name string) (Provider, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	p, ok := r.providers[strings.ToLower(strings.TrimSpace(name))]
	r.mu.RUnlock()
	return p, ok
}

// Resolve 根据模型名解析 Provider 与实际下游模型名。
// 支持显式前缀 "anthropic/claude-sonnet-4" 或按模型前缀自动推断（claude-* / gemini-* / 默认 openai）。
func (r *Registry) Resolve(model string) (Provider, string, error) {
	if r == nil {
		return nil, "", errors.New("provider: nil registry")
	}
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return nil, "", errors.New("provider: empty model")
	}

	if idx := strings.Index(trimmed, "/"); idx > 0 {
		prefix := strings.ToLower(trimmed[:idx])
		subModel := trimmed[idx+1:]
		if p, ok := r.Get(prefix); ok {
			return p, subModel, nil
		}
	}

	lower := strings.ToLower(trimmed)
	var targetName string
	switch {
	case strings.HasPrefix(lower, "claude"):
		targetName = "anthropic"
	case strings.HasPrefix(lower, "gemini"):
		targetName = "gemini"
	default:
		targetName = "openai"
	}

	if p, ok := r.Get(targetName); ok {
		return p, trimmed, nil
	}
	return nil, "", fmt.Errorf("provider: no registered provider for model %q (expected %q)", model, targetName)
}

// normalizeToolArgs 保证工具参数是合法 JSON 对象字符串：
// 空/非法参数回退为 {}，供需要结构化参数的适配器
// （Anthropic tool_use.input、Gemini functionCall.args）使用。
func normalizeToolArgs(args string) string {
	trimmed := strings.TrimSpace(args)
	if trimmed == "" {
		return "{}"
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return "{}"
	}
	return args
}

// joinSystemBlocks 把 SystemBlocks 合并为单条 system 文本
// （OpenAI 用；Anthropic 逐块保留以支持 CacheControl 断点，
// Gemini 逐块进 systemInstruction）。
func joinSystemBlocks(blocks []SystemBlock) string {
	var sb strings.Builder
	for _, blk := range blocks {
		if blk.Text == "" {
			continue
		}
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(blk.Text)
	}
	return sb.String()
}
