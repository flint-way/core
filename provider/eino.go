package provider

import (
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"

	"github.com/flint-way/core/tool"
	"github.com/flint-way/core/types"
)

// 本文件是 types.Message / Request 与 Eino schema.Message 之间的共享适配层。
// 三家驱动（openai/anthropic/gemini）只负责各自的 Config、Option 与错误映射，
// 消息形状与流式事件的转换语义统一收敛在这里，避免三处漂移。

// toJSONSchema 把 map 形式的 JSON Schema 转成 Eino 使用的 *jsonschema.Schema。
// 经 JSON 往返，未知关键字会落入 Schema.Extras 并在序列化时原样带出。
func toJSONSchema(m map[string]any) (*jsonschema.Schema, error) {
	if m == nil {
		return nil, nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// toSchemaTools 把统一 ToolDefinition 转成 Eino ToolInfo。
// Parameters 为 nil 时不设 ParamsOneOf（与旧实现发送 parameters:null 一致）；
// Anthropic 侧由 SDK 补 type:"object"。
func toSchemaTools(defs []tool.ToolDefinition) ([]*schema.ToolInfo, error) {
	if len(defs) == 0 {
		return nil, nil
	}
	out := make([]*schema.ToolInfo, 0, len(defs))
	for _, d := range defs {
		ti := &schema.ToolInfo{Name: d.Name, Desc: d.Description}
		if d.Parameters != nil {
			s, err := toJSONSchema(d.Parameters)
			if err != nil {
				return nil, err
			}
			ti.ParamsOneOf = schema.NewParamsOneOfByJSONSchema(s)
		}
		out = append(out, ti)
	}
	return out, nil
}

// normalizeToolArgs 保证工具参数是合法 JSON 对象字符串。
// 旧 Anthropic/Gemini 实现对空/非法参数回退为 {}，这里保持该行为，
// 否则 Eino 组件在转换时会直接报错。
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

func toSchemaToolCalls(calls []types.ToolCall, normalizeArgs bool) []schema.ToolCall {
	if len(calls) == 0 {
		return nil
	}
	out := make([]schema.ToolCall, 0, len(calls))
	for _, c := range calls {
		args := c.Function.Arguments
		if normalizeArgs {
			args = normalizeToolArgs(args)
		}
		out = append(out, schema.ToolCall{
			ID:   c.ID,
			Type: "function",
			Function: schema.FunctionCall{
				Name:      c.Function.Name,
				Arguments: args,
			},
		})
	}
	return out
}

// imagePart 把图片附件转成 Eino 输入图片部件；无 URL 也无 Base64 时返回 nil。
func imagePart(att types.Attachment) *schema.MessageInputPart {
	mime := att.Mime
	if mime == "" {
		mime = "image/png"
	}
	img := &schema.MessageInputImage{}
	img.MIMEType = mime
	switch {
	case att.Base64 != "":
		b64 := att.Base64
		img.Base64Data = &b64
	case att.URL != "":
		url := att.URL
		img.URL = &url
	default:
		return nil
	}
	return &schema.MessageInputPart{Type: schema.ChatMessagePartTypeImageURL, Image: img}
}

// userInputParts 把 user 消息的正文与附件转成多模态部件（正文在前，附件在后，
// 与旧实现拼 parts 的顺序一致）。非图片附件只取其 Text。
func userInputParts(m types.Message) []schema.MessageInputPart {
	parts := make([]schema.MessageInputPart, 0, len(m.Attachments)+1)
	if m.Message != "" {
		parts = append(parts, schema.MessageInputPart{Type: schema.ChatMessagePartTypeText, Text: m.Message})
	}
	for _, att := range m.Attachments {
		if att.Kind == types.AttachmentKindImage || strings.HasPrefix(strings.ToLower(att.Mime), "image/") {
			if p := imagePart(att); p != nil {
				parts = append(parts, *p)
				continue
			}
		}
		if att.Text != "" {
			parts = append(parts, schema.MessageInputPart{Type: schema.ChatMessagePartTypeText, Text: att.Text})
		}
	}
	return parts
}

// joinSystemBlocks 把 SystemBlocks 合并为单条 system 文本（OpenAI/Gemini 用；
// Anthropic 逐块保留以支持 CacheControl 断点）。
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

func float32Ptr(f *float64) *float32 {
	if f == nil {
		return nil
	}
	v := float32(*f)
	return &v
}

// usageConverter 把 Eino TokenUsage 转成统一 Usage。
// 各厂商口径差异（Anthropic prompt 是否含缓存、Gemini completion 是否含 thoughts）
// 由各驱动的 converter 负责还原旧语义。
type usageConverter func(u *schema.TokenUsage) Usage

func defaultUsage(u *schema.TokenUsage) Usage {
	return Usage{
		PromptTokens:        u.PromptTokens,
		CompletionTokens:    u.CompletionTokens,
		TotalTokens:         u.TotalTokens,
		CachedTokens:        u.PromptTokenDetails.CachedTokens,
		CacheCreationTokens: u.PromptTokenDetails.CacheWriteTokens,
	}
}

// einoStream 把 Eino 的 *schema.StreamReader[*schema.Message] 适配为统一 Stream。
//
// 关键语义：
//   - Usage 按字段取跨 chunk 最大值合并后逐次发出快照。Anthropic 的
//     message_start 只带 input/cache、message_delta 只带 output，单 chunk
//     直接发出会让下游（取最后一个 Usage 事件）拿到残缺值。
//   - ToolCallDelta.Index：组件给了 Index 就用它（OpenAI/Claude 增量）；
//     没给（Gemini 整块调用）则按出现顺序递增分配。
//   - 流结束先发 EventDone，下一次 Next 返回 io.EOF，与旧三家行为一致。
type einoStream struct {
	sr         *schema.StreamReader[*schema.Message]
	pending    []*StreamEvent
	done       bool
	usage      schema.TokenUsage
	hasUsage   bool
	nextToolIx int
	toolIxByID map[string]int

	extractSig func(msg *schema.Message) string
	convert    usageConverter
	mapErr     func(err error) error
}

func newEinoStream(sr *schema.StreamReader[*schema.Message], extractSig func(*schema.Message) string, convert usageConverter, mapErr func(error) error) *einoStream {
	if convert == nil {
		convert = defaultUsage
	}
	if mapErr == nil {
		mapErr = func(err error) error { return err }
	}
	return &einoStream{
		sr:         sr,
		toolIxByID: make(map[string]int),
		extractSig: extractSig,
		convert:    convert,
		mapErr:     mapErr,
	}
}

func (s *einoStream) Close() error {
	if s.sr != nil {
		s.sr.Close()
	}
	return nil
}

func (s *einoStream) Next() (*StreamEvent, error) {
	for {
		if len(s.pending) > 0 {
			ev := s.pending[0]
			s.pending = s.pending[1:]
			return ev, nil
		}
		if s.done {
			return nil, io.EOF
		}
		msg, err := s.sr.Recv()
		if errors.Is(err, io.EOF) {
			s.done = true
			return &StreamEvent{Type: EventDone}, nil
		}
		if err != nil {
			s.done = true
			return nil, s.mapErr(err)
		}
		if msg == nil {
			continue
		}
		s.enqueue(msg)
	}
}

func (s *einoStream) enqueue(msg *schema.Message) {
	if msg.ReasoningContent != "" {
		s.pending = append(s.pending, &StreamEvent{Type: EventReasoningDelta, Reasoning: msg.ReasoningContent})
	}
	if s.extractSig != nil {
		if sig := s.extractSig(msg); sig != "" {
			s.pending = append(s.pending, &StreamEvent{Type: EventReasoningSig, ReasoningSig: sig})
		}
	}
	if msg.Content != "" {
		s.pending = append(s.pending, &StreamEvent{Type: EventTextDelta, Text: msg.Content})
	}
	for _, tc := range msg.ToolCalls {
		s.pending = append(s.pending, &StreamEvent{
			Type: EventToolCallDelta,
			ToolCall: &ToolCallDelta{
				Index:     s.toolIndex(tc),
				ID:        tc.ID,
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			},
		})
	}
	if msg.ResponseMeta != nil && msg.ResponseMeta.Usage != nil {
		s.mergeUsage(msg.ResponseMeta.Usage)
		u := s.convert(&s.usage)
		s.pending = append(s.pending, &StreamEvent{Type: EventUsage, Usage: &u})
	}
}

func (s *einoStream) toolIndex(tc schema.ToolCall) int {
	if tc.Index != nil {
		if *tc.Index >= s.nextToolIx {
			s.nextToolIx = *tc.Index + 1
		}
		if tc.ID != "" {
			s.toolIxByID[tc.ID] = *tc.Index
		}
		return *tc.Index
	}
	if tc.ID != "" {
		if ix, ok := s.toolIxByID[tc.ID]; ok {
			return ix
		}
	}
	ix := s.nextToolIx
	s.nextToolIx++
	if tc.ID != "" {
		s.toolIxByID[tc.ID] = ix
	}
	return ix
}

func (s *einoStream) mergeUsage(u *schema.TokenUsage) {
	if !s.hasUsage {
		s.usage = *u
		s.hasUsage = true
		return
	}
	if u.PromptTokens > s.usage.PromptTokens {
		s.usage.PromptTokens = u.PromptTokens
	}
	if u.CompletionTokens > s.usage.CompletionTokens {
		s.usage.CompletionTokens = u.CompletionTokens
	}
	if u.TotalTokens > s.usage.TotalTokens {
		s.usage.TotalTokens = u.TotalTokens
	}
	if u.PromptTokenDetails.CachedTokens > s.usage.PromptTokenDetails.CachedTokens {
		s.usage.PromptTokenDetails.CachedTokens = u.PromptTokenDetails.CachedTokens
	}
	if u.PromptTokenDetails.CacheWriteTokens > s.usage.PromptTokenDetails.CacheWriteTokens {
		s.usage.PromptTokenDetails.CacheWriteTokens = u.PromptTokenDetails.CacheWriteTokens
	}
	if u.CompletionTokensDetails.ReasoningTokens > s.usage.CompletionTokensDetails.ReasoningTokens {
		s.usage.CompletionTokensDetails.ReasoningTokens = u.CompletionTokensDetails.ReasoningTokens
	}
}
