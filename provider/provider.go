package provider

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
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

// Provider 统一抽象大模型厂商原生 HTTP/SSE 驱动。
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
}

// ToolCallDelta 表示流式工具调用增量片段。
type ToolCallDelta struct {
	Index     int
	ID        string
	Name      string
	Arguments string
}

// StreamEvent 表示统一流式增量事件。
type StreamEvent struct {
	Type         EventType
	Text         string
	Reasoning    string
	ReasoningSig string
	ToolCall     *ToolCallDelta
	Usage        *Usage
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
		Usage: usage,
	}, nil
}

// Registry 管理多个原生 Provider 的注册与按模型名路由。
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

// readSSEEvent 从 SSE 流中读取单个完整的 (eventName, data) 帧；流结束返回 io.EOF。
func readSSEEvent(scanner *bufio.Scanner) (eventName, data string, err error) {
	var dataLines []string
	hasFrame := false

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if hasFrame {
				return eventName, strings.Join(dataLines, "\n"), nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		hasFrame = true
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return "", "", err
	}
	if hasFrame {
		return eventName, strings.Join(dataLines, "\n"), nil
	}
	return "", "", io.EOF
}

func newSSEScanner(r io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	return sc
}
