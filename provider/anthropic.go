package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	eclaude "github.com/cloudwego/eino-ext/components/model/claude"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

const defaultAnthropicVersion = "2023-06-01"

// Eino claude 组件在 schema.Message.Extra 里存放 thinking 与其 signature 的键。
// 组件只导出了 GetThinking，signature 的键未导出，这里按组件源码约定直接读写。
const (
	claudeThinkingKey    = "_eino_claude_thinking"
	claudeThinkingSigKey = "_eino_claude_thinking_signature"
)

// AnthropicConfig 配置 Anthropic 驱动（内部委托 Eino eino-ext claude 组件）。
type AnthropicConfig struct {
	BaseURL    string
	APIKey     string
	Version    string
	HTTPClient *http.Client
}

// AnthropicProvider 实现 Anthropic Messages API 协议。
type AnthropicProvider struct {
	baseURL string
	apiKey  string
	version string
	client  *http.Client
}

// NewAnthropic 创建 Anthropic 驱动。
func NewAnthropic(cfg AnthropicConfig) *AnthropicProvider {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = "https://api.anthropic.com"
	}
	// Eino/Anthropic SDK 的 BaseURL 是站点根，路径自行拼 v1/messages；
	// 旧实现允许 BaseURL 带 /v1 后缀，这里剥掉以保持兼容。
	base = strings.TrimSuffix(base, "/v1")
	ver := strings.TrimSpace(cfg.Version)
	if ver == "" {
		ver = defaultAnthropicVersion
	}
	cli := cfg.HTTPClient
	if cli == nil {
		cli = &http.Client{Timeout: 120 * time.Second}
	}
	return &AnthropicProvider{
		baseURL: base,
		apiKey:  cfg.APIKey,
		version: ver,
		client:  cli,
	}
}

func (p *AnthropicProvider) Name() string { return "anthropic" }

func (p *AnthropicProvider) Complete(ctx context.Context, req *Request) (*Response, error) {
	st, err := p.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	return CollectStream(st)
}

func (p *AnthropicProvider) Embed(_ context.Context, _ *EmbedRequest) (*EmbedResponse, error) {
	return nil, errors.New("anthropic: embeddings API is not supported")
}

func (p *AnthropicProvider) Stream(ctx context.Context, req *Request) (Stream, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 8192
	}
	apiKey := p.apiKey
	if apiKey == "" {
		// Anthropic SDK 在无 key 时直接构造失败（或回退读环境变量/本地 profile）。
		// 旧实现无 key 时照常发请求、由服务端返回可分类的 APIError，
		// 且自定义网关可能自行注入鉴权；用占位 key 保持该行为。
		apiKey = "unused"
	}
	cfg := &eclaude.Config{
		BaseURL:     &p.baseURL,
		APIKey:      apiKey,
		Model:       req.Model,
		MaxTokens:   maxTokens,
		Temperature: float32Ptr(req.Temperature),
		HTTPClient:  p.httpClient(),
	}
	if req.Thinking != nil && req.Thinking.Enabled {
		budget := req.Thinking.BudgetTokens
		if budget <= 0 {
			budget = 4096
		}
		cfg.Thinking = &eclaude.Thinking{Enable: true, BudgetTokens: budget}
	}
	if req.ResponseSchema != nil {
		s, err := toJSONSchema(req.ResponseSchema.Schema)
		if err != nil {
			return nil, err
		}
		cfg.ResponseFormat = &eclaude.ResponseFormat{Schema: s}
	}

	cm, err := eclaude.NewChatModel(ctx, cfg)
	if err != nil {
		return nil, err
	}
	tools, err := toSchemaTools(req.Tools)
	if err != nil {
		return nil, err
	}
	var opts []model.Option
	if len(tools) > 0 {
		opts = append(opts, model.WithTools(tools))
	}
	sr, err := cm.Stream(ctx, p.toSchemaMessages(req), opts...)
	if err != nil {
		return nil, p.mapError(err)
	}
	return newEinoStream(sr, extractClaudeSig, anthropicUsage, p.mapError), nil
}

// httpClient 返回带适配 Transport 的客户端副本：
//   - 请求侧覆写 anthropic-version（SDK 默认写死 2023-06-01，
//     AdditionalHeaderFields 只能追加会产生重复头）；
//   - 响应侧补 x-should-retry: false，禁用 Anthropic SDK 内置重试
//     （默认 2 次）。重试/熔断由上层按 APIError 分类统一决策，
//     SDK 内部重试会放大延迟并掩盖 failover 时机。
//
// 连接级错误（无响应）SDK 仍会重试，Eino 未暴露 MaxRetries 开关，无法在此关闭。
func (p *AnthropicProvider) httpClient() *http.Client {
	cli := *p.client
	base := cli.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	version := p.version
	cli.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.Header.Set("anthropic-version", version)
		resp, err := base.RoundTrip(r)
		if err == nil && resp != nil && resp.Header.Get("x-should-retry") == "" {
			resp.Header.Set("x-should-retry", "false")
		}
		return resp, err
	})
	return &cli
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// toSchemaMessages 把统一请求转成 Eino 消息。语义对齐旧直连实现：
// SystemBlocks 逐块成为 system 消息，CacheControl 非空时打 cache 断点；
// Messages 里的 system 角色丢弃；tool 结果走 tool 角色（组件负责合并
// 相邻 tool_result 并放入 user 消息）；assistant 的 thinking+signature
// 经 Extra 回传（两者齐全才回传，与旧实现一致）。
func (p *AnthropicProvider) toSchemaMessages(req *Request) []*schema.Message {
	msgs := make([]*schema.Message, 0, len(req.SystemBlocks)+len(req.Messages))
	for _, blk := range req.SystemBlocks {
		if blk.Text == "" {
			continue
		}
		msg := &schema.Message{Role: schema.System, Content: blk.Text}
		if blk.CacheControl != "" {
			// CacheControl 目前只有 "ephemeral" 一种取值，映射为组件的
			// cache breakpoint（默认 5m TTL）。
			msg = eclaude.SetMessageCacheControl(msg, nil)
		}
		msgs = append(msgs, msg)
	}
	for _, m := range req.Messages {
		switch m.Role {
		case "system":
			continue
		case "tool":
			msgs = append(msgs, &schema.Message{
				Role:       schema.Tool,
				Content:    m.Message,
				ToolCallID: m.ToolCallID,
			})
		case "assistant":
			msg := &schema.Message{
				Role:      schema.Assistant,
				Content:   m.Message,
				ToolCalls: toSchemaToolCalls(m.ToolCalls, true),
			}
			if m.Reasoning != "" && m.ReasoningSig != "" {
				msg.ReasoningContent = m.Reasoning
				msg.Extra = map[string]any{
					claudeThinkingKey:    m.Reasoning,
					claudeThinkingSigKey: m.ReasoningSig,
				}
			}
			msgs = append(msgs, msg)
		default: // user
			msg := &schema.Message{Role: schema.User, Content: m.Message}
			if len(m.Attachments) > 0 {
				if parts := userInputParts(m); len(parts) > 0 {
					msg.Content = ""
					msg.UserInputMultiContent = parts
				}
			}
			msgs = append(msgs, msg)
		}
	}
	return msgs
}

func extractClaudeSig(msg *schema.Message) string {
	if msg == nil || msg.Extra == nil {
		return ""
	}
	sig, _ := msg.Extra[claudeThinkingSigKey].(string)
	return sig
}

// anthropicUsage 还原旧 Usage 口径：PromptTokens 只含 input_tokens
// （不含 cache read/creation），Total = Prompt + Completion。
// Eino 组件的 PromptTokens 是三者之和，下游计价/指标按旧口径调校，故在此扣除。
func anthropicUsage(u *schema.TokenUsage) Usage {
	out := defaultUsage(u)
	out.PromptTokens = u.PromptTokens - u.PromptTokenDetails.CachedTokens - u.PromptTokenDetails.CacheWriteTokens
	if out.PromptTokens < 0 {
		out.PromptTokens = 0
	}
	out.TotalTokens = out.PromptTokens + out.CompletionTokens
	return out
}

// mapError 把 Anthropic SDK 错误映射为统一 APIError。
// 流式中途的 error 事件 SDK 给出的 StatusCode 是响应状态（200），
// 旧实现统一按 502 分类，这里保持：状态码 <400 时按 502 处理。
func (p *AnthropicProvider) mapError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		status := apiErr.StatusCode
		if status < 400 {
			status = http.StatusBadGateway
		}
		msg := anthropicErrorMessage(apiErr)
		return classifyHTTPStatus("anthropic", status, string(apiErr.Type()), msg)
	}
	return err
}

func anthropicErrorMessage(apiErr *anthropic.Error) string {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if raw := apiErr.RawJSON(); raw != "" {
		if json.Unmarshal([]byte(raw), &parsed) == nil && parsed.Error.Message != "" {
			return parsed.Error.Message
		}
		return strings.TrimSpace(raw)
	}
	if apiErr.Request != nil && apiErr.Response != nil {
		return apiErr.Error()
	}
	return http.StatusText(apiErr.StatusCode)
}
