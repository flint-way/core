package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/flint-way/core/types"
)

// OpenAI 适配器：直连 Chat Completions / Embeddings 的薄 HTTP 客户端，
// 不依赖 go-openai 或 Eino 组件。协议细节（消息形状、流式 delta、
// 工具调用拼装、错误体结构）全部封在本文件内，对外只暴露统一
// Provider 接口；HTTP/SSE/脱敏等共享原语在 transport.go。
//
// 与此前 SDK+Eino 驱动的行为对齐点：
//   - Complete 走非流式请求，Stream 带 stream_options.include_usage；
//   - SystemBlocks 合并为一条 system；assistant 的 Reasoning 不回传；
//   - Usage 的 CachedTokens 取 prompt_tokens_details.cached_tokens；
//   - 错误消息附带原始响应体（网关 metadata.raw 等细节供上层降级判定）；
//   - 无 API Key 时不发 Authorization 头（兼容网关可自行注入鉴权）。
//
// 兼容网关怪癖容错（真实网关里都出现过）：
//   - tool_calls delta 缺 index：按 id / 出现顺序分配序号；
//   - function.arguments 是 JSON 对象而非字符串：序列化后交付；
//   - function.name 分片到达或整名重复：按前缀关系合并，不重复不截断；
//   - content 是部件数组而非字符串：拼接其中的 text 部件；
//   - error.code 是数字而非字符串：字符串化后进 APIError.Code；
//   - usage 在每个 chunk 重复出现（累计口径）：按字段取最大值合并。

// OpenAIConfig 配置 OpenAI 驱动。
type OpenAIConfig struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
	Name       string // 默认 "openai"，可用于自定义兼容网关别名
}

// OpenAIProvider 实现 OpenAI Chat Completions & Embeddings 协议。
type OpenAIProvider struct {
	name    string
	baseURL string
	apiKey  string
	client  *http.Client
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
	return &OpenAIProvider{name: name, baseURL: base, apiKey: cfg.APIKey, client: cli}
}

func (p *OpenAIProvider) Name() string { return p.name }

// endpoint 拼接请求路径。兼容 BaseURL 直接写到 /chat/completions
// 的旧配置：chat 路径原样使用，embeddings 退回上一级再拼。
func (p *OpenAIProvider) endpoint(path string) string {
	if strings.HasSuffix(p.baseURL, "/chat/completions") {
		if path == "/chat/completions" {
			return p.baseURL
		}
		return strings.TrimSuffix(p.baseURL, "/chat/completions") + path
	}
	return p.baseURL + path
}

func (p *OpenAIProvider) headers(accept string) http.Header {
	header := http.Header{}
	if accept != "" {
		header.Set("Accept", accept)
	}
	if p.apiKey != "" {
		header.Set("Authorization", "Bearer "+p.apiKey)
	}
	return header
}

// Complete 走非流式请求并聚合 choices[0].message，
// 与此前驱动（Eino Generate）及摘要等调用方的预期一致。
func (p *OpenAIProvider) Complete(ctx context.Context, req *Request) (*Response, error) {
	if req == nil {
		return nil, errors.New("openai: nil request")
	}
	resp, err := postJSON(ctx, p.client, p.endpoint("/chat/completions"),
		p.headers("application/json"), p.buildChatPayload(req, false))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, p.parseError(resp.StatusCode, readErrorBody(resp), true)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Choices []struct {
			Message      openAIMessageWire `json:"message"`
			FinishReason string            `json:"finish_reason"`
		} `json:"choices"`
		Usage *openAIUsageWire `json:"usage"`
		Error *openAIErrorWire `json:"error"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("openai: decode response: %w", err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		// 个别网关 HTTP 200 里塞 error 对象。
		return nil, p.streamError(parsed.Error)
	}
	out := &Response{Message: types.Message{Role: "assistant"}}
	if len(parsed.Choices) > 0 {
		out.FinishReason = NormalizeFinishReason(parsed.Choices[0].FinishReason)
		msg := parsed.Choices[0].Message
		out.Message.Message = msg.Content.text()
		out.Message.Reasoning = msg.reasoning()
		for _, tc := range msg.ToolCalls {
			out.Message.ToolCalls = append(out.Message.ToolCalls, types.ToolCall{
				ID:   tc.ID,
				Type: tc.TypeOrDefault(),
				Function: types.Function{
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments.text(),
				},
			})
		}
	}
	if parsed.Usage != nil {
		out.Usage = parsed.Usage.toUsage()
	}
	return out, nil
}

func (p *OpenAIProvider) Stream(ctx context.Context, req *Request) (Stream, error) {
	if req == nil {
		return nil, errors.New("openai: nil request")
	}
	resp, err := postJSON(ctx, p.client, p.endpoint("/chat/completions"),
		p.headers("text/event-stream"), p.buildChatPayload(req, true))
	if err != nil {
		// 连接级错误原样透传，不做内部重试，理由见 transport.go。
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, p.parseError(resp.StatusCode, readErrorBody(resp), true)
	}
	dec := &openAIStreamDecoder{
		sse:        newSSEReader(resp.Body),
		provider:   p,
		toolIxByID: make(map[string]int),
		toolNames:  make(map[int]string),
	}
	return newQueuedStream(resp.Body, dec.pull), nil
}

// ---- 请求体 ----

func (p *OpenAIProvider) buildChatPayload(req *Request, stream bool) map[string]any {
	msgs := make([]map[string]any, 0, len(req.Messages)+1)
	if text := joinSystemBlocks(req.SystemBlocks); text != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": text})
	}
	toolNames := map[string]string{}
	for _, m := range req.Messages {
		for _, tc := range m.ToolCalls {
			toolNames[tc.ID] = tc.Function.Name
		}
	}
	for _, m := range req.Messages {
		item := openAIMessage(m)
		if m.Role == "tool" && toolNames[m.ToolCallID] != "" {
			item["name"] = toolNames[m.ToolCallID]
		}
		msgs = append(msgs, item)
	}

	payload := map[string]any{
		"model":    req.Model,
		"messages": msgs,
		"stream":   stream,
	}
	if stream {
		// 不带 include_usage 时官方 API 流式不返回 usage，
		// 计量与缓存命中统计会全丢。
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	if req.MaxTokens > 0 {
		payload["max_tokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.Thinking != nil && req.Thinking.Enabled && req.Thinking.Effort != "" {
		payload["reasoning_effort"] = req.Thinking.Effort
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			fn := map[string]any{"name": t.Name}
			if t.Description != "" {
				fn["description"] = t.Description
			}
			if t.Parameters != nil {
				fn["parameters"] = t.Parameters
			}
			tools = append(tools, map[string]any{"type": "function", "function": fn})
		}
		payload["tools"] = tools
	}
	if req.ResponseSchema != nil {
		schema := map[string]any{
			"name":   req.ResponseSchema.Name,
			"schema": req.ResponseSchema.Schema,
			"strict": req.ResponseSchema.Strict,
		}
		if req.ResponseSchema.Description != "" {
			schema["description"] = req.ResponseSchema.Description
		}
		payload["response_format"] = map[string]any{
			"type":        "json_schema",
			"json_schema": schema,
		}
	}
	return payload
}

// openAIMessage 把统一消息转成 Chat Completions 线格式。
// assistant 的 Reasoning 不回传（与此前驱动一致）；
// user/tool 带附件时走多模态部件（正文在前、附件在后）。
func openAIMessage(m types.Message) map[string]any {
	item := map[string]any{"role": m.Role}
	if m.ToolCallID != "" {
		item["tool_call_id"] = m.ToolCallID
	}
	if len(m.ToolCalls) > 0 {
		calls := make([]map[string]any, 0, len(m.ToolCalls))
		for _, tc := range m.ToolCalls {
			typ := tc.Type
			if typ == "" {
				typ = "function"
			}
			calls = append(calls, map[string]any{
				"id":   tc.ID,
				"type": typ,
				"function": map[string]any{
					"name":      tc.Function.Name,
					"arguments": tc.Function.Arguments,
				},
			})
		}
		item["tool_calls"] = calls
	}
	if len(m.Attachments) > 0 && (m.Role == "user" || m.Role == "tool") {
		if parts := openAIContentParts(m); len(parts) > 0 {
			item["content"] = parts
			return item
		}
	}
	if len(m.ToolCalls) > 0 && m.Message == "" {
		return item
	}
	item["content"] = m.Message
	return item
}

// openAIContentParts 拼多模态 content 部件：图片走 image_url
// （base64 拼 data URL，URL 原样），其余附件取其文本。
func openAIContentParts(m types.Message) []map[string]any {
	parts := make([]map[string]any, 0, len(m.Attachments)+1)
	if m.Message != "" {
		parts = append(parts, map[string]any{"type": "text", "text": m.Message})
	}
	for _, att := range m.Attachments {
		if att.Kind == types.AttachmentKindImage || strings.HasPrefix(strings.ToLower(att.Mime), "image/") {
			if url := openAIImageURL(att); url != "" {
				parts = append(parts, map[string]any{
					"type":      "image_url",
					"image_url": map[string]any{"url": url},
				})
				continue
			}
		}
		if att.Text != "" {
			parts = append(parts, map[string]any{"type": "text", "text": att.Text})
		}
	}
	return parts
}

func openAIImageURL(att types.Attachment) string {
	if att.Base64 != "" {
		if strings.HasPrefix(att.Base64, "data:") {
			return att.Base64
		}
		mime := att.Mime
		if mime == "" {
			mime = "image/png"
		}
		return "data:" + mime + ";base64," + att.Base64
	}
	return att.URL
}

// ---- 线格式（响应侧） ----

// openAIText 容忍字符串与部件数组两种 content 形状。
type openAIText struct{ value string }

func (t *openAIText) UnmarshalJSON(raw []byte) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if raw[0] == '"' {
		return json.Unmarshal(raw, &t.value)
	}
	if raw[0] == '[' {
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(raw, &parts); err != nil {
			return nil // 形状不认识就当空，不让整帧解码失败
		}
		var sb strings.Builder
		for _, part := range parts {
			sb.WriteString(part.Text)
		}
		t.value = sb.String()
		return nil
	}
	// 对象等其它形状（arguments 怪癖）：原样序列化交付。
	t.value = string(raw)
	return nil
}

func (t openAIText) text() string { return t.value }

type openAIToolCallWire struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string     `json:"name"`
		Arguments openAIText `json:"arguments"`
	} `json:"function"`
}

func (tc openAIToolCallWire) TypeOrDefault() string {
	if tc.Type == "" {
		return "function"
	}
	return tc.Type
}

type openAIMessageWire struct {
	Content          openAIText           `json:"content"`
	ReasoningContent string               `json:"reasoning_content"`
	Reasoning        string               `json:"reasoning"`
	ToolCalls        []openAIToolCallWire `json:"tool_calls"`
}

// reasoning 取思考文本：reasoning_content（DeepSeek 等）优先，
// reasoning（部分网关）兜底。
func (m openAIMessageWire) reasoning() string {
	if m.ReasoningContent != "" {
		return m.ReasoningContent
	}
	return m.Reasoning
}

type openAIUsageWire struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u *openAIUsageWire) toUsage() Usage {
	out := Usage{
		PromptTokens:     u.PromptTokens,
		CompletionTokens: u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
	}
	if u.PromptTokensDetails != nil {
		out.CachedTokens = u.PromptTokensDetails.CachedTokens
	}
	if out.TotalTokens == 0 {
		out.TotalTokens = out.PromptTokens + out.CompletionTokens
	}
	return out
}

type openAIErrorWire struct {
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
	Type    string          `json:"type"`
}

// codeString 把 code 统一成字符串：官方是字符串，
// 部分网关给数字或 null。
func (e *openAIErrorWire) codeString() string {
	raw := strings.TrimSpace(string(e.Code))
	if raw == "" || raw == "null" {
		return e.Type
	}
	var s string
	if err := json.Unmarshal(e.Code, &s); err == nil {
		if s != "" {
			return s
		}
		return e.Type
	}
	return raw
}

// ---- 流式解码 ----

type openAIChunkWire struct {
	Choices []struct {
		Delta openAIMessageWire `json:"delta"`
		// 个别网关非流式形状混在流里：message 代替 delta。
		Message *openAIMessageWire `json:"message"`
		// finish_reason 在最后一帧给出（length=输出上限截断），
		// 此前被丢弃导致半截回复被当正常完成。
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *openAIUsageWire `json:"usage"`
	Error *openAIErrorWire `json:"error"`
}

type openAIStreamDecoder struct {
	sse        *sseReader
	provider   *OpenAIProvider
	usage      Usage
	nextToolIx int
	toolIxByID map[string]int
	toolNames  map[int]string
}

// pull 解码下一帧；[DONE] 或连接关闭返回 io.EOF，
// 空帧/心跳注释由 sseReader 吞掉后继续拉取。
func (d *openAIStreamDecoder) pull() ([]*StreamEvent, error) {
	frame, err := d.sse.Next()
	if err != nil {
		return nil, err
	}
	data := strings.TrimSpace(string(frame.Data))
	if data == "" {
		return nil, nil
	}
	if data == "[DONE]" {
		return nil, io.EOF
	}
	var chunk openAIChunkWire
	if err := json.Unmarshal(frame.Data, &chunk); err != nil {
		// 个别网关在流里塞非 JSON 心跳行：跳过而不是断流，
		// 与重构前直连实现一致。
		return nil, nil
	}
	if chunk.Error != nil && chunk.Error.Message != "" {
		return nil, d.provider.streamError(chunk.Error)
	}
	var events []*StreamEvent
	if len(chunk.Choices) > 0 {
		delta := chunk.Choices[0].Delta
		if chunk.Choices[0].Message != nil {
			delta = *chunk.Choices[0].Message
		}
		if r := delta.reasoning(); r != "" {
			events = append(events, &StreamEvent{Type: EventReasoningDelta, Reasoning: r})
		}
		if text := delta.Content.text(); text != "" {
			events = append(events, &StreamEvent{Type: EventTextDelta, Text: text})
		}
		for _, tc := range delta.ToolCalls {
			ix := d.toolIndex(tc)
			events = append(events, &StreamEvent{
				Type: EventToolCallDelta,
				ToolCall: &ToolCallDelta{
					Index:     ix,
					ID:        tc.ID,
					Name:      d.mergeToolName(ix, tc.Function.Name),
					Arguments: tc.Function.Arguments.text(),
				},
			})
		}
	}
	if chunk.Usage != nil {
		mergeUsageSnapshot(&d.usage, chunk.Usage.toUsage())
		u := d.usage
		events = append(events, &StreamEvent{Type: EventUsage, Usage: &u})
	}
	if len(chunk.Choices) > 0 && chunk.Choices[0].FinishReason != nil {
		if fr := NormalizeFinishReason(*chunk.Choices[0].FinishReason); fr != "" {
			events = append(events, &StreamEvent{Type: EventDone, FinishReason: fr})
		}
	}
	return events, nil
}

// toolIndex 决定工具调用序号：网关给了 index 就用它；
// 缺失时按 id 复用、否则按出现顺序分配。
func (d *openAIStreamDecoder) toolIndex(tc openAIToolCallWire) int {
	if tc.Index != nil {
		ix := *tc.Index
		if ix >= d.nextToolIx {
			d.nextToolIx = ix + 1
		}
		if tc.ID != "" {
			d.toolIxByID[tc.ID] = ix
		}
		return ix
	}
	if tc.ID != "" {
		if ix, ok := d.toolIxByID[tc.ID]; ok {
			return ix
		}
	}
	ix := d.nextToolIx
	d.nextToolIx++
	if tc.ID != "" {
		d.toolIxByID[tc.ID] = ix
	}
	return ix
}

// mergeToolName 合并分片到达的函数名并返回迄今完整名
// （下游对 Name 是覆盖语义）。整名重复或前缀增长时取较长者，
// 真分片（互不为前缀）时拼接。
func (d *openAIStreamDecoder) mergeToolName(ix int, name string) string {
	if name == "" {
		return ""
	}
	acc := d.toolNames[ix]
	switch {
	case acc == "" || strings.HasPrefix(name, acc):
		acc = name
	case strings.HasPrefix(acc, name):
		// 网关把整名又发了一遍或发了前缀：保持已有完整名。
	default:
		acc += name
	}
	d.toolNames[ix] = acc
	return acc
}

// ---- Embed ----

func (p *OpenAIProvider) Embed(ctx context.Context, req *EmbedRequest) (*EmbedResponse, error) {
	modelName := req.Model
	if modelName == "" {
		modelName = "text-embedding-3-small"
	}
	resp, err := postJSON(ctx, p.client, p.endpoint("/embeddings"),
		p.headers("application/json"),
		map[string]any{"model": modelName, "input": req.Texts})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, p.parseError(resp.StatusCode, readErrorBody(resp), false)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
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

// ---- 错误映射 ----

// parseError 把非 2xx 响应体映射为统一 APIError。
// appendRaw 时把原始体附在消息后（与此前驱动一致：SDK 错误会丢
// 网关 metadata.raw 等细节，上层降级判定需要原文子串）。
func (p *OpenAIProvider) parseError(status int, raw []byte, appendRaw bool) error {
	var parsed struct {
		Error *openAIErrorWire `json:"error"`
	}
	_ = json.Unmarshal(raw, &parsed)
	code, msg := "", ""
	if parsed.Error != nil {
		code, msg = parsed.Error.codeString(), parsed.Error.Message
	}
	if msg == "" {
		msg = strings.TrimSpace(string(raw))
	} else if appendRaw {
		if rawText := strings.TrimSpace(string(raw)); rawText != "" {
			msg = msg + " " + rawText
		}
	}
	msg = sanitizeErrorMessage(msg, p.apiKey)
	if msg == "" {
		msg = http.StatusText(status)
	}
	return classifyHTTPStatus(p.name, status, code, msg)
}

// streamError 处理流建立后（HTTP 200）中途到达的 error 对象：
// 优先按错误码还原状态（429 限流/401 鉴权…），识别不了才按
// 502 分类（可重试、可 failover），不把分类一律压没。
func (p *OpenAIProvider) streamError(e *openAIErrorWire) error {
	msg := sanitizeErrorMessage(e.Message, p.apiKey)
	status := statusFromErrorCode(e.codeString(), http.StatusBadGateway)
	if msg == "" {
		msg = http.StatusText(status)
	}
	return classifyHTTPStatus(p.name, status, e.codeString(), msg)
}
