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

// Anthropic 适配器：直连 Messages API 的薄 HTTP 客户端，不依赖官方
// SDK 或 Eino 组件。协议细节（content block 形状、thinking signature、
// cache_control 断点、错误体结构）全部封在本文件内，对外只暴露统一
// Provider 接口；HTTP/SSE/脱敏等共享原语在 transport.go。
//
// 与此前 SDK+Eino 驱动的行为对齐点：
//   - Usage 口径：PromptTokens 只含 input_tokens（不含 cache
//     read/creation），Total = Prompt + Completion；
//   - thinking 与 signature 齐全才回放 thinking block；
//   - 流式中途 error 事件按 502 分类；
//   - 无 API Key 时不发 x-api-key 头（自定义网关可自行注入鉴权），
//     由服务端返回可分类的 APIError。

const defaultAnthropicVersion = "2023-06-01"

// AnthropicConfig 配置 Anthropic 驱动。
type AnthropicConfig struct {
	BaseURL    string // 站点根或带 /v1 后缀均可，默认 https://api.anthropic.com
	APIKey     string
	Version    string // anthropic-version 头，默认 2023-06-01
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
	// 统一成站点根，请求路径自行拼 /v1/messages；
	// 兼容旧配置里 BaseURL 带 /v1 后缀的写法。
	base = strings.TrimSuffix(base, "/v1")
	ver := strings.TrimSpace(cfg.Version)
	if ver == "" {
		ver = defaultAnthropicVersion
	}
	cli := cfg.HTTPClient
	if cli == nil {
		cli = &http.Client{Timeout: 120 * time.Second}
	}
	return &AnthropicProvider{baseURL: base, apiKey: cfg.APIKey, version: ver, client: cli}
}

func (p *AnthropicProvider) Name() string { return "anthropic" }

func (p *AnthropicProvider) Complete(ctx context.Context, req *Request) (*Response, error) {
	st, err := p.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	return CollectStream(st)
}

// Embed：Anthropic 无 embeddings API，与此前驱动一致直接报错。
func (p *AnthropicProvider) Embed(_ context.Context, _ *EmbedRequest) (*EmbedResponse, error) {
	return nil, errors.New("anthropic: embeddings API is not supported")
}

func (p *AnthropicProvider) Stream(ctx context.Context, req *Request) (Stream, error) {
	if req == nil {
		return nil, errors.New("anthropic: nil request")
	}
	payload, err := buildAnthropicRequest(req)
	if err != nil {
		return nil, err
	}
	header := http.Header{
		"Accept":            {"text/event-stream"},
		"Anthropic-Version": {p.version},
	}
	if p.apiKey != "" {
		header.Set("x-api-key", p.apiKey)
	}
	resp, err := postJSON(ctx, p.client, p.baseURL+"/v1/messages", header, payload)
	if err != nil {
		// 连接级错误原样透传：上层按传输错误重试/failover。
		// 不做内部重试，理由见 transport.go。
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, p.parseError(resp.StatusCode, readErrorBody(resp))
	}
	dec := &anthropicStreamDecoder{
		sse:    newSSEReader(resp.Body),
		blocks: make(map[int]*anthropicBlockState),
		apiKey: p.apiKey,
	}
	return newQueuedStream(resp.Body, dec.pull), nil
}

// ---- 请求体 ----

// anthropicRequest 是 Messages API 请求体的线格式，仅本文件可见。
type anthropicRequest struct {
	Model        string                 `json:"model"`
	MaxTokens    int                    `json:"max_tokens"`
	Stream       bool                   `json:"stream"`
	System       []anthropicBlock       `json:"system,omitempty"`
	Messages     []anthropicMessage     `json:"messages"`
	Tools        []anthropicTool        `json:"tools,omitempty"`
	Thinking     *anthropicThinking     `json:"thinking,omitempty"`
	Temperature  *float64               `json:"temperature,omitempty"`
	OutputConfig *anthropicOutputConfig `json:"output_config,omitempty"`
}

type anthropicMessage struct {
	Role    string           `json:"role"`
	Content []anthropicBlock `json:"content"`
}

// anthropicBlock 是 content block 的并集形状：按 Type 取用对应字段，
// 其余 omitempty 不发出。Text/Thinking/Signature 用指针区分
// “字段缺失”与“空字符串”（空 text block 是合法的占位内容）。
type anthropicBlock struct {
	Type         string              `json:"type"`
	Text         *string             `json:"text,omitempty"`
	Thinking     *string             `json:"thinking,omitempty"`
	Signature    *string             `json:"signature,omitempty"`
	ID           string              `json:"id,omitempty"`
	Name         string              `json:"name,omitempty"`
	Input        json.RawMessage     `json:"input,omitempty"`
	ToolUseID    string              `json:"tool_use_id,omitempty"`
	Content      *string             `json:"content,omitempty"` // tool_result 的文本内容
	Source       *anthropicImageSrc  `json:"source,omitempty"`
	CacheControl *anthropicCacheCtrl `json:"cache_control,omitempty"`
}

type anthropicImageSrc struct {
	Type      string `json:"type"` // base64 | url
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

type anthropicCacheCtrl struct {
	Type string `json:"type"` // 目前只有 ephemeral
	TTL  string `json:"ttl,omitempty"`
}

// cacheControl 构造 Prompt Cache 断点。ttl 为 "" 或 "5m" 时不发 ttl
// 字段（API 默认 5 分钟）；"1h" 等其它取值原样透传。
func cacheControl(ctrlType, ttl string) *anthropicCacheCtrl {
	ctrl := &anthropicCacheCtrl{Type: ctrlType}
	if ttl != "" && ttl != "5m" {
		ctrl.TTL = ttl
	}
	return ctrl
}

type anthropicTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema"`
}

type anthropicThinking struct {
	Type         string `json:"type"` // enabled
	BudgetTokens int    `json:"budget_tokens"`
}

type anthropicOutputConfig struct {
	Format anthropicOutputFormat `json:"format"`
}

type anthropicOutputFormat struct {
	Type   string         `json:"type"` // json_schema
	Schema map[string]any `json:"schema"`
}

func strPtr(s string) *string { return &s }

func textBlock(text string) anthropicBlock {
	return anthropicBlock{Type: "text", Text: strPtr(text)}
}

func buildAnthropicRequest(req *Request) (*anthropicRequest, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 8192
	}
	out := &anthropicRequest{
		Model:       req.Model,
		MaxTokens:   maxTokens,
		Stream:      true,
		Temperature: req.Temperature,
	}
	// SystemBlocks 逐块保留，CacheControl 非空时打 Prompt Cache 断点。
	for _, blk := range req.SystemBlocks {
		if blk.Text == "" {
			continue
		}
		b := textBlock(blk.Text)
		if blk.CacheControl != "" {
			b.CacheControl = cacheControl(blk.CacheControl, blk.CacheTTL)
		}
		out.System = append(out.System, b)
	}
	if req.Thinking != nil && req.Thinking.Enabled {
		budget := req.Thinking.BudgetTokens
		if budget <= 0 {
			budget = 4096
		}
		out.Thinking = &anthropicThinking{Type: "enabled", BudgetTokens: budget}
	}
	if req.ResponseSchema != nil && req.ResponseSchema.Schema != nil {
		out.OutputConfig = &anthropicOutputConfig{Format: anthropicOutputFormat{
			Type:   "json_schema",
			Schema: req.ResponseSchema.Schema,
		}}
	}
	for _, t := range req.Tools {
		out.Tools = append(out.Tools, anthropicTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: anthropicInputSchema(t.Parameters),
		})
	}
	out.Messages = buildAnthropicMessages(req)
	if len(out.Messages) == 0 {
		return nil, errors.New("anthropic: at least one user message is required")
	}
	if out.Messages[0].Role != "user" {
		return nil, errors.New("anthropic: first message must be a user message")
	}
	return out, nil
}

// anthropicInputSchema 把工具参数 schema 原样透传（不丢
// additionalProperties 等关键字），仅在缺失时补 Anthropic 要求的
// type:"object"。复制一份避免改动调用方的 map。
func anthropicInputSchema(params map[string]any) map[string]any {
	schema := make(map[string]any, len(params)+1)
	for k, v := range params {
		schema[k] = v
	}
	if _, ok := schema["type"]; !ok {
		schema["type"] = "object"
	}
	return schema
}

// buildAnthropicMessages 把统一消息转成 Anthropic 线格式，并按
// req.HistoryCacheIndex 在指定历史消息的最后一个内容块上打滚动
// Prompt Cache 断点（与 SystemBlocks 的前缀断点合计不超过 API
// 上限 4 个）。下标越界、指向被丢弃的 system 消息或空消息时
// 静默跳过，不报错。
func buildAnthropicMessages(req *Request) []anthropicMessage {
	msgs := req.Messages
	out := make([]anthropicMessage, 0, len(msgs))
	// markBreakpoint 给刚写入的块打滚动断点（仅当它属于断点消息）。
	markBreakpoint := func(srcIndex int, block *anthropicBlock) {
		if srcIndex == req.HistoryCacheIndex && block != nil {
			block.CacheControl = cacheControl("ephemeral", req.CacheTTL)
		}
	}
	for i, m := range msgs {
		switch m.Role {
		case "system":
			// system 内容只走 SystemBlocks，Messages 里的 system 丢弃。
			continue
		case "tool":
			block := anthropicBlock{
				Type:      "tool_result",
				ToolUseID: m.ToolCallID,
				Content:   strPtr(m.Message),
			}
			// Anthropic 要求同一轮的 tool_result 全部放在一条 user
			// 消息里：连续的 tool 消息合并为一条。
			if n := len(out); n > 0 && out[n-1].Role == "user" && isToolResultMessage(out[n-1]) {
				out[n-1].Content = append(out[n-1].Content, block)
				markBreakpoint(i, &out[n-1].Content[len(out[n-1].Content)-1])
				continue
			}
			out = append(out, anthropicMessage{Role: "user", Content: []anthropicBlock{block}})
			markBreakpoint(i, &out[len(out)-1].Content[0])
		case "assistant":
			blocks := assistantBlocks(m)
			out = append(out, anthropicMessage{Role: "assistant", Content: blocks})
			markBreakpoint(i, lastRealBlock(out[len(out)-1].Content))
		default: // user
			blocks := userBlocks(m)
			out = append(out, anthropicMessage{Role: "user", Content: blocks})
			markBreakpoint(i, lastRealBlock(out[len(out)-1].Content))
		}
	}
	return out
}

// lastRealBlock 返回最后一个真实内容块的指针；消息只有占位空
// text block（源消息为空）时返回 nil，滚动断点随之跳过。
func lastRealBlock(blocks []anthropicBlock) *anthropicBlock {
	if len(blocks) == 0 {
		return nil
	}
	last := &blocks[len(blocks)-1]
	if len(blocks) == 1 && last.Type == "text" && last.Text != nil && *last.Text == "" {
		return nil
	}
	return last
}

func isToolResultMessage(m anthropicMessage) bool {
	for _, b := range m.Content {
		if b.Type != "tool_result" {
			return false
		}
	}
	return len(m.Content) > 0
}

// assistantBlocks 还原历史 assistant 消息。thinking 必须带 signature
// 回放（API 会校验），两者缺一则整块丢弃，与此前驱动一致。
func assistantBlocks(m types.Message) []anthropicBlock {
	var blocks []anthropicBlock
	if m.Reasoning != "" && m.ReasoningSig != "" {
		blocks = append(blocks, anthropicBlock{
			Type:      "thinking",
			Thinking:  strPtr(m.Reasoning),
			Signature: strPtr(m.ReasoningSig),
		})
	}
	if m.Message != "" {
		blocks = append(blocks, textBlock(m.Message))
	}
	for _, tc := range m.ToolCalls {
		blocks = append(blocks, anthropicBlock{
			Type:  "tool_use",
			ID:    tc.ID,
			Name:  tc.Function.Name,
			Input: json.RawMessage(normalizeToolArgs(tc.Function.Arguments)),
		})
	}
	if len(blocks) == 0 {
		blocks = append(blocks, textBlock(""))
	}
	return blocks
}

// userBlocks 拼 user 消息：正文在前、附件在后。图片附件转 image
// block（base64 优先，其次 URL），其余附件取其文本。
func userBlocks(m types.Message) []anthropicBlock {
	var blocks []anthropicBlock
	if m.Message != "" {
		blocks = append(blocks, textBlock(m.Message))
	}
	for _, att := range m.Attachments {
		if att.Kind == types.AttachmentKindImage || strings.HasPrefix(strings.ToLower(att.Mime), "image/") {
			if src := anthropicImageSource(att); src != nil {
				blocks = append(blocks, anthropicBlock{Type: "image", Source: src})
				continue
			}
		}
		if att.Text != "" {
			blocks = append(blocks, textBlock(att.Text))
		}
	}
	if len(blocks) == 0 {
		blocks = append(blocks, textBlock(""))
	}
	return blocks
}

func anthropicImageSource(att types.Attachment) *anthropicImageSrc {
	if att.Base64 != "" {
		mime := att.Mime
		data := att.Base64
		// 容忍 data URL 形式的 Base64：剥掉前缀，media_type 以
		// 前缀声明为准（此前驱动会直接报错）。
		if rest, ok := strings.CutPrefix(data, "data:"); ok {
			if meta, payload, found := strings.Cut(rest, ","); found {
				if mt, _, _ := strings.Cut(meta, ";"); mt != "" {
					mime = mt
				}
				data = payload
			}
		}
		if mime == "" {
			mime = "image/png"
		}
		return &anthropicImageSrc{Type: "base64", MediaType: mime, Data: data}
	}
	if att.URL != "" {
		return &anthropicImageSrc{Type: "url", URL: att.URL}
	}
	return nil
}

// ---- 流式解码 ----

// anthropicUsageWire 是 usage 对象的线格式。message_start 带
// input/cache，message_delta 带 output（新版也可能带全量），
// 解码器按字段取最大值合并，两种形状都兼容。
type anthropicUsageWire struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

func (u *anthropicUsageWire) toUsage() Usage {
	return Usage{
		PromptTokens:        u.InputTokens,
		CompletionTokens:    u.OutputTokens,
		CachedTokens:        u.CacheReadInputTokens,
		CacheCreationTokens: u.CacheCreationInputTokens,
	}
}

type anthropicErrorWire struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// anthropicStreamEvent 是 SSE data 帧的并集形状，按 Type 分发。
type anthropicStreamEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		Usage *anthropicUsageWire `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		Thinking  string          `json:"thinking"`
		Signature string          `json:"signature"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		Signature   string `json:"signature"`
		PartialJSON string `json:"partial_json"`
		// StopReason 仅 message_delta 携带（max_tokens=输出上限
		// 截断），此前被丢弃导致半截回复被当正常完成。
		StopReason string `json:"stop_reason"`
	} `json:"delta"`
	Usage *anthropicUsageWire `json:"usage"`
	Error *anthropicErrorWire `json:"error"`
}

type anthropicBlockState struct {
	kind      string
	toolIndex int // tool_use 块对应的统一 ToolCallDelta.Index（按出现顺序）
}

// anthropicStreamDecoder 把 Messages API 的 SSE 帧逐帧翻译为统一
// StreamEvent，供 queuedStream 拉取。
type anthropicStreamDecoder struct {
	sse       *sseReader
	blocks    map[int]*anthropicBlockState
	toolCount int
	usage     Usage
	apiKey    string // 仅用于错误消息脱敏
}

// pull 解码下一帧；ping/未知事件返回零事件继续拉取，
// message_stop 或连接关闭返回 io.EOF。
func (d *anthropicStreamDecoder) pull() ([]*StreamEvent, error) {
	frame, err := d.sse.Next()
	if err != nil {
		return nil, err
	}
	if len(frame.Data) == 0 {
		return nil, nil
	}
	var ev anthropicStreamEvent
	if err := json.Unmarshal(frame.Data, &ev); err != nil {
		return nil, fmt.Errorf("anthropic: decode stream event: %w", err)
	}
	// 以 data 内的 type 为准；个别网关只写 SSE event 名，做兜底。
	if ev.Type == "" {
		ev.Type = frame.Name
	}
	switch ev.Type {
	case "message_start":
		if ev.Message != nil && ev.Message.Usage != nil {
			return []*StreamEvent{d.usageEvent(ev.Message.Usage)}, nil
		}
	case "content_block_start":
		return d.blockStart(&ev), nil
	case "content_block_delta":
		return d.blockDelta(&ev), nil
	case "message_delta":
		var events []*StreamEvent
		if ev.Usage != nil {
			events = append(events, d.usageEvent(ev.Usage))
		}
		if ev.Delta != nil {
			if fr := NormalizeFinishReason(ev.Delta.StopReason); fr != "" {
				events = append(events, &StreamEvent{Type: EventDone, FinishReason: fr})
			}
		}
		return events, nil
	case "message_stop":
		return nil, io.EOF
	case "error":
		// 流已建立（HTTP 200）后中途报错：按 error.type 还原状态
		// （rate_limit_error->429、authentication_error->401…），
		// 识别不了才按 502 分类，不把分类压没。
		code, msg := "", ""
		if ev.Error != nil {
			code, msg = ev.Error.Type, ev.Error.Message
		}
		return nil, classifyHTTPStatus("anthropic", statusFromErrorCode(code, http.StatusBadGateway), code,
			sanitizeErrorMessage(msg, d.apiKey))
	}
	// ping、content_block_stop 及未知事件：忽略，向前兼容新事件类型。
	return nil, nil
}

// usageEvent 合并一帧 usage 并发出完整快照。
func (d *anthropicStreamDecoder) usageEvent(w *anthropicUsageWire) *StreamEvent {
	mergeUsageSnapshot(&d.usage, w.toUsage())
	d.usage.TotalTokens = d.usage.PromptTokens + d.usage.CompletionTokens
	u := d.usage
	return &StreamEvent{Type: EventUsage, Usage: &u}
}

func (d *anthropicStreamDecoder) blockStart(ev *anthropicStreamEvent) []*StreamEvent {
	blk := ev.ContentBlock
	if blk == nil {
		return nil
	}
	state := &anthropicBlockState{kind: blk.Type}
	d.blocks[ev.Index] = state
	switch blk.Type {
	case "text":
		if blk.Text != "" {
			return []*StreamEvent{{Type: EventTextDelta, Text: blk.Text}}
		}
	case "thinking":
		var events []*StreamEvent
		if blk.Thinking != "" {
			events = append(events, &StreamEvent{Type: EventReasoningDelta, Reasoning: blk.Thinking})
		}
		if blk.Signature != "" {
			events = append(events, &StreamEvent{Type: EventReasoningSig, ReasoningSig: blk.Signature})
		}
		return events
	case "tool_use":
		state.toolIndex = d.toolCount
		d.toolCount++
		delta := &ToolCallDelta{Index: state.toolIndex, ID: blk.ID, Name: blk.Name}
		// 块起始帧的 input 通常是空对象 {}，真正的参数走
		// input_json_delta 增量；非空时作为首段参数发出。
		if input := strings.TrimSpace(string(blk.Input)); input != "" && input != "{}" {
			delta.Arguments = input
		}
		return []*StreamEvent{{Type: EventToolCallDelta, ToolCall: delta}}
	}
	// redacted_thinking 与未知块类型：记录状态但不产生事件。
	return nil
}

func (d *anthropicStreamDecoder) blockDelta(ev *anthropicStreamEvent) []*StreamEvent {
	delta := ev.Delta
	if delta == nil {
		return nil
	}
	switch delta.Type {
	case "text_delta":
		if delta.Text != "" {
			return []*StreamEvent{{Type: EventTextDelta, Text: delta.Text}}
		}
	case "thinking_delta":
		if delta.Thinking != "" {
			return []*StreamEvent{{Type: EventReasoningDelta, Reasoning: delta.Thinking}}
		}
	case "signature_delta":
		// signature 可能分多帧到达，逐帧发出由上层累积进
		// ReasoningSig，回放时整体还原到 thinking block。
		if delta.Signature != "" {
			return []*StreamEvent{{Type: EventReasoningSig, ReasoningSig: delta.Signature}}
		}
	case "input_json_delta":
		if delta.PartialJSON == "" {
			return nil
		}
		return []*StreamEvent{{Type: EventToolCallDelta, ToolCall: &ToolCallDelta{
			Index:     d.toolIndexFor(ev.Index),
			Arguments: delta.PartialJSON,
		}}}
	}
	// citations_delta 等未知增量：忽略。
	return nil
}

// toolIndexFor 返回内容块对应的工具序号；增量帧先于起始帧到达
// （个别网关）时现场分配，保证参数不丢。
func (d *anthropicStreamDecoder) toolIndexFor(blockIndex int) int {
	if state, ok := d.blocks[blockIndex]; ok && state.kind == "tool_use" {
		return state.toolIndex
	}
	state := &anthropicBlockState{kind: "tool_use", toolIndex: d.toolCount}
	d.toolCount++
	d.blocks[blockIndex] = state
	return state.toolIndex
}

// ---- 错误映射 ----

// parseError 把非 2xx 响应体映射为统一 APIError。
// Anthropic 错误体形状：{"type":"error","error":{"type":...,"message":...}}；
// 解析不出时回退到脱敏后的原文，再回退到状态文本。
func (p *AnthropicProvider) parseError(status int, raw []byte) error {
	var parsed struct {
		Error *anthropicErrorWire `json:"error"`
	}
	_ = json.Unmarshal(raw, &parsed)
	code, msg := "", ""
	if parsed.Error != nil {
		code, msg = parsed.Error.Type, parsed.Error.Message
	}
	if msg == "" {
		msg = string(raw)
	}
	msg = sanitizeErrorMessage(msg, p.apiKey)
	if msg == "" {
		msg = http.StatusText(status)
	}
	return classifyHTTPStatus("anthropic", status, code, msg)
}
