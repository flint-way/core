package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	eopenai "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	goopenai "github.com/meguminnnnnnnnn/go-openai"

	"github.com/flint-way/core/types"
)

// OpenAIConfig 配置 OpenAI 驱动（内部委托 Eino eino-ext openai 组件）。
type OpenAIConfig struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
	Name       string // 默认 "openai"，可用于自定义兼容网关别名
}

// OpenAIProvider 实现 OpenAI Chat Completions & Embeddings 协议。
// Chat 走 Eino 组件；Embed 因 eino-ext 无现成 embedding 组件，保留直连 HTTP。
type OpenAIProvider struct {
	name    string
	baseURL string
	apiKey  string
	client  *http.Client
	errBody *errorBodyCapture
}

// errorBodyCapture 捕获最近一次 HTTP 错误响应体。SDK 的 APIError 只保留
// message/code，会丢弃网关 metadata.raw 等细节（如 unsupported media type
// 的真实原因），上层降级判定与友好文案需要原始 body。
type errorBodyCapture struct {
	mu   sync.Mutex
	body string
}

func (c *errorBodyCapture) set(b string) {
	c.mu.Lock()
	c.body = b
	c.mu.Unlock()
}

func (c *errorBodyCapture) get() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.body
}

type captureTransport struct {
	base http.RoundTripper
	cap  *errorBodyCapture
}

func (t captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err == nil && resp != nil && resp.StatusCode >= 400 && resp.Body != nil {
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if rerr == nil {
			t.cap.set(string(raw))
			resp.Body = io.NopCloser(bytes.NewReader(raw))
			resp.ContentLength = int64(len(raw))
		}
	}
	return resp, err
}

// NewOpenAI 创建 OpenAI 驱动。
func NewOpenAI(cfg OpenAIConfig) *OpenAIProvider {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "openai"
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	cli := cfg.HTTPClient
	if cli == nil {
		cli = &http.Client{Timeout: 120 * time.Second}
	}
	cap := &errorBodyCapture{}
	wrapped := *cli
	transportBase := wrapped.Transport
	if transportBase == nil {
		transportBase = http.DefaultTransport
	}
	wrapped.Transport = captureTransport{base: transportBase, cap: cap}
	return &OpenAIProvider{
		errBody: cap,
		name:    name,
		baseURL: base,
		apiKey:  cfg.APIKey,
		client:  &wrapped,
	}
}

func (p *OpenAIProvider) Name() string { return p.name }

func (p *OpenAIProvider) endpoint(path string) string {
	if strings.HasSuffix(p.baseURL, "/chat/completions") && path == "/chat/completions" {
		return p.baseURL
	}
	return p.baseURL + path
}

// Complete 走非流式 Generate（与旧直连实现及摘要等调用方的预期一致）。
func (p *OpenAIProvider) Complete(ctx context.Context, req *Request) (*Response, error) {
	cm, opts, err := p.buildChatModel(ctx, req)
	if err != nil {
		return nil, err
	}
	msg, err := cm.Generate(ctx, p.toSchemaMessages(req), opts...)
	if err != nil {
		return nil, p.mapError(err)
	}
	resp := &Response{Message: types.Message{
		Role:      "assistant",
		Message:   msg.Content,
		Reasoning: msg.ReasoningContent,
	}}
	for _, tc := range msg.ToolCalls {
		resp.Message.ToolCalls = append(resp.Message.ToolCalls, types.ToolCall{
			ID:   tc.ID,
			Type: tc.Type,
			Function: types.Function{
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			},
		})
	}
	if msg.ResponseMeta != nil && msg.ResponseMeta.Usage != nil {
		resp.Usage = defaultUsage(msg.ResponseMeta.Usage)
	}
	return resp, nil
}

func (p *OpenAIProvider) Stream(ctx context.Context, req *Request) (Stream, error) {
	cm, opts, err := p.buildChatModel(ctx, req)
	if err != nil {
		return nil, err
	}
	sr, err := cm.Stream(ctx, p.toSchemaMessages(req), opts...)
	if err != nil {
		return nil, p.mapError(err)
	}
	return newEinoStream(sr, nil, nil, p.mapError), nil
}

func (p *OpenAIProvider) buildChatModel(ctx context.Context, req *Request) (*eopenai.ChatModel, []model.Option, error) {
	// ResponseFormat 在 Eino openai 组件里只有 Config 入口、无 per-request
	// Option，因此按请求构造 ChatModel（构造不发网络请求，开销可忽略）。
	cfg := &eopenai.ChatModelConfig{
		APIKey:      p.apiKey,
		HTTPClient:  p.client,
		BaseURL:     strings.TrimSuffix(p.baseURL, "/chat/completions"),
		Model:       req.Model,
		Temperature: float32Ptr(req.Temperature),
	}
	if req.MaxTokens > 0 {
		maxTokens := req.MaxTokens
		cfg.MaxTokens = &maxTokens
	}
	if req.Thinking != nil && req.Thinking.Enabled && req.Thinking.Effort != "" {
		cfg.ReasoningEffort = eopenai.ReasoningEffortLevel(req.Thinking.Effort)
	}
	if req.ResponseSchema != nil {
		s, err := toJSONSchema(req.ResponseSchema.Schema)
		if err != nil {
			return nil, nil, err
		}
		cfg.ResponseFormat = &eopenai.ChatCompletionResponseFormat{
			Type: eopenai.ChatCompletionResponseFormatTypeJSONSchema,
			JSONSchema: &eopenai.ChatCompletionResponseFormatJSONSchema{
				Name:        req.ResponseSchema.Name,
				Description: req.ResponseSchema.Description,
				JSONSchema:  s,
				Strict:      req.ResponseSchema.Strict,
			},
		}
	}

	cm, err := eopenai.NewChatModel(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	tools, err := toSchemaTools(req.Tools)
	if err != nil {
		return nil, nil, err
	}
	var opts []model.Option
	if len(tools) > 0 {
		opts = append(opts, model.WithTools(tools))
	}
	return cm, opts, nil
}

// toSchemaMessages 把统一请求转成 Eino 消息。语义对齐旧直连实现：
// SystemBlocks 合并为一条 system；assistant 的 Reasoning 不回传
// （旧实现不发送 reasoning_content）；附件走多模态部件。
func (p *OpenAIProvider) toSchemaMessages(req *Request) []*schema.Message {
	msgs := make([]*schema.Message, 0, len(req.Messages)+1)
	if text := joinSystemBlocks(req.SystemBlocks); text != "" {
		msgs = append(msgs, &schema.Message{Role: schema.System, Content: text})
	}
	for _, m := range req.Messages {
		msg := &schema.Message{
			Role:       schema.RoleType(m.Role),
			Content:    m.Message,
			ToolCallID: m.ToolCallID,
			ToolCalls:  toSchemaToolCalls(m.ToolCalls, false),
		}
		if len(m.Attachments) > 0 && (m.Role == "user" || m.Role == "tool") {
			if parts := userInputParts(m); len(parts) > 0 {
				msg.Content = ""
				msg.UserInputMultiContent = parts
			}
		}
		msgs = append(msgs, msg)
	}
	return msgs
}

// mapError 把 Eino/go-openai 的 SDK 错误映射为统一 APIError，
// 保留 Retryable/Failover 分类语义；非 API 错误（网络等）原样返回。
func (p *OpenAIProvider) mapError(err error) error {
	if err == nil {
		return nil
	}
	rawBody := ""
	if p.errBody != nil {
		rawBody = p.errBody.get()
	}
	var apiErr *eopenai.APIError
	if errors.As(err, &apiErr) && apiErr.HTTPStatusCode > 0 {
		return classifyHTTPStatus(p.name, apiErr.HTTPStatusCode, stringifyCode(apiErr.Code), apiErr.Message+" "+rawBody)
	}
	var rawErr *goopenai.APIError
	if errors.As(err, &rawErr) && rawErr.HTTPStatusCode > 0 {
		return classifyHTTPStatus(p.name, rawErr.HTTPStatusCode, stringifyCode(rawErr.Code), rawErr.Message+" "+rawBody)
	}
	var reqErr *goopenai.RequestError
	if errors.As(err, &reqErr) && reqErr.HTTPStatusCode > 0 {
		msg := strings.TrimSpace(string(reqErr.Body))
		if msg == "" {
			msg = reqErr.HTTPStatus
		}
		return classifyHTTPStatus(p.name, reqErr.HTTPStatusCode, "", msg)
	}
	return err
}

func stringifyCode(code any) string {
	if code == nil {
		return ""
	}
	if s, ok := code.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", code)
}

// Embed 保留直连 HTTP：eino-ext/components/model/openai 无 embedding 组件
// （acl 库里有，但不属于组件层），直连可保持端点与错误形状不变。
func (p *OpenAIProvider) Embed(ctx context.Context, req *EmbedRequest) (*EmbedResponse, error) {
	modelName := req.Model
	if modelName == "" {
		modelName = "text-embedding-3-small"
	}
	body, err := json.Marshal(map[string]any{
		"model": modelName,
		"input": req.Texts,
	})
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint("/embeddings"), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, parseOpenAIError(p.name, resp.StatusCode, raw)
	}
	var parsed struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	out := &EmbedResponse{Embeddings: make([][]float32, 0, len(parsed.Data))}
	for _, d := range parsed.Data {
		out.Embeddings = append(out.Embeddings, d.Embedding)
	}
	return out, nil
}

func parseOpenAIError(providerName string, status int, raw []byte) error {
	var parsed struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &parsed)
	msg := parsed.Error.Message
	if msg == "" {
		msg = strings.TrimSpace(string(raw))
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	return classifyHTTPStatus(providerName, status, parsed.Error.Code, msg)
}
