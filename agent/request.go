package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/flint-way/core/tool"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/flint-way/core/provider"
)

// StreamOptions 请求 SSE 流式返回时附加的选项（OpenAI 兼容）。
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// CatRequest API 请求结构。
type CatRequest struct {
	Model         string         `json:"model"`
	Messages      []interface{}  `json:"messages,omitempty"`
	Tools         []ModelTool    `json:"tools,omitempty"`
	ToolChoice    string         `json:"tool_choice,omitempty"`
	Stream        bool           `json:"stream,omitempty"`
	StreamOptions *StreamOptions `json:"stream_options,omitempty"`
}

type ModelTool struct {
	Type     string              `json:"type"`
	Function tool.ToolDefinition `json:"function"`
}

// CatResponse 非流式 API 响应结构（用于摘要等场景）。
type CatResponse struct {
	Choices []struct {
		Message      Message `json:"message"`
		FinishReason string  `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage `json:"usage,omitempty"`
}

type StreamChunk struct {
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content          string           `json:"content,omitempty"`
			ReasoningContent string           `json:"reasoning_content,omitempty"`
			Reasoning        string           `json:"reasoning,omitempty"`
			Role             string           `json:"role"`
			ToolCalls        []StreamToolCall `json:"tool_calls,omitempty"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *Usage `json:"usage,omitempty"`
}

type StreamToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// contentPart OpenAI 多模态 content 的一部分（text 或 image_url）。
type contentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL *struct {
		URL    string `json:"url"`
		Detail string `json:"detail,omitempty"`
	} `json:"image_url,omitempty"`
}

const maxTextAttachmentBytes = 32 * 1024

var supportedImageMimes = map[string]bool{
	"image/jpeg":               true,
	"image/jpg":                true,
	"image/png":                true,
	"image/gif":                true,
	"image/webp":               true,
	"image/x-icon":             true,
	"image/vnd.microsoft.icon": true,
}

func resolveAttachmentMime(att Attachment) string {
	mime := strings.ToLower(strings.TrimSpace(att.Mime))
	if idx := strings.Index(mime, ";"); idx >= 0 {
		mime = strings.TrimSpace(mime[:idx])
	}
	if mime != "" {
		return mime
	}
	if strings.HasPrefix(strings.ToLower(att.Base64), "data:") {
		rest := att.Base64[5:]
		if semi := strings.IndexAny(rest, ";,"); semi > 0 {
			return strings.ToLower(strings.TrimSpace(rest[:semi]))
		}
	}
	return ""
}

func isTextLikeMime(mime string) bool {
	if strings.HasPrefix(mime, "text/") {
		return true
	}
	switch mime {
	case "application/json", "application/xml", "application/javascript",
		"application/x-javascript", "application/yaml", "application/x-yaml",
		"application/toml", "application/sql", "application/x-sh":
		return true
	}
	return strings.HasSuffix(mime, "+json") || strings.HasSuffix(mime, "+xml")
}

func decodeAttachmentText(att Attachment) (string, bool) {
	raw := strings.TrimSpace(att.Base64)
	if raw == "" {
		return "", false
	}
	b64Part := raw
	if strings.HasPrefix(strings.ToLower(raw), "data:") {
		comma := strings.Index(raw, ",")
		if comma < 0 {
			return "", false
		}
		meta := strings.ToLower(raw[:comma])
		payload := raw[comma+1:]
		if strings.Contains(meta, ";base64") {
			b64Part = payload
		} else {
			if utf8.ValidString(payload) && !strings.ContainsRune(payload, 0) {
				return truncLong(payload, maxTextAttachmentBytes), true
			}
			return "", false
		}
	}
	decoded, err := base64.StdEncoding.DecodeString(b64Part)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(b64Part)
		if err != nil {
			return "", false
		}
	}
	if len(decoded) == 0 || bytes.IndexByte(decoded, 0) >= 0 || !utf8.Valid(decoded) {
		return "", false
	}
	return truncLong(string(decoded), maxTextAttachmentBytes), true
}

// messageToOpenAIContentWithOptions 将 Message 转成 OpenAI 接受的 content：无图片附件时返回纯字符串，有图片附件时返回数组。
func messageToOpenAIContentWithOptions(m *Message, stripImages bool) interface{} {
	if len(m.Attachments) == 0 {
		return m.Message
	}

	var textSB strings.Builder
	textSB.WriteString(m.Message)
	var imageParts []contentPart

	for _, att := range m.Attachments {
		mime := resolveAttachmentMime(att)
		name := att.Name
		if name == "" {
			name = "attachment"
		}
		isImage := supportedImageMimes[mime] || att.Kind == AttachmentKindImage

		if strings.TrimSpace(att.Text) != "" {
			labelMime := mime
			if labelMime == "" {
				labelMime = "text/plain"
			}
			fmt.Fprintf(&textSB, "\n\n--- 附件: %s (%s) ---\n%s", name, labelMime, truncLong(att.Text, maxTextAttachmentBytes))
			continue
		}

		imgRef := strings.TrimSpace(att.Base64)
		if imgRef == "" {
			imgRef = strings.TrimSpace(att.URL)
		}
		if imgRef == "" {
			continue
		}

		if !stripImages && isImage {
			imageParts = append(imageParts, contentPart{
				Type: "image_url",
				ImageURL: &struct {
					URL    string `json:"url"`
					Detail string `json:"detail,omitempty"`
				}{URL: imgRef, Detail: "auto"},
			})
			continue
		}
		if !isImage && (isTextLikeMime(mime) || mime == "" || mime == "application/octet-stream") {
			if textContent, ok := decodeAttachmentText(att); ok {
				fmt.Fprintf(&textSB, "\n\n--- 附件: %s (%s) ---\n%s", name, mime, textContent)
				continue
			}
		}
		if mime == "" {
			mime = "unknown"
		}
		fmt.Fprintf(&textSB, "\n\n[附件: %s (%s)，当前模型不支持直接解析该二进制/图片内容]", name, mime)
	}

	if len(imageParts) == 0 {
		return textSB.String()
	}
	parts := make([]contentPart, 0, 1+len(imageParts))
	parts = append(parts, contentPart{Type: "text", Text: textSB.String()})
	parts = append(parts, imageParts...)
	return parts
}

// messageToOpenAIMessage 将 agent Message 转成可序列化给 OpenAI 的消息映射。
func messageToOpenAIMessage(m *Message, stripImages bool) map[string]interface{} {
	msg := map[string]interface{}{
		"role":    m.Role,
		"content": messageToOpenAIContentWithOptions(m, stripImages),
	}
	if m.ToolCallID != "" {
		msg["tool_call_id"] = m.ToolCallID
	}
	if len(m.ToolCalls) > 0 {
		normCalls := make([]ToolCall, len(m.ToolCalls))
		for i, tc := range m.ToolCalls {
			normCalls[i] = tc
			if strings.TrimSpace(normCalls[i].Function.Arguments) == "" {
				normCalls[i].Function.Arguments = "{}"
			}
		}
		msg["tool_calls"] = normCalls
	}
	return msg
}

// attachCacheControl 为单条 OpenAI 格式消息的尾部内容附加 cache_control 断点（带 TTL）。
func attachCacheControl(m map[string]interface{}, ttl string) bool {
	if m == nil {
		return false
	}
	ephemeral := map[string]string{"type": "ephemeral"}
	if ttl == "1h" {
		ephemeral["ttl"] = "1h"
	}
	switch content := m["content"].(type) {
	case string:
		if content == "" {
			return false
		}
		m["content"] = []map[string]interface{}{
			{
				"type":          "text",
				"text":          content,
				"cache_control": ephemeral,
			},
		}
		return true
	case []contentPart:
		if len(content) == 0 {
			return false
		}
		parts := make([]map[string]interface{}, 0, len(content))
		for i, p := range content {
			pm := map[string]interface{}{"type": p.Type}
			if p.Text != "" {
				pm["text"] = p.Text
			}
			if p.ImageURL != nil {
				pm["image_url"] = p.ImageURL
			}
			if i == len(content)-1 {
				pm["cache_control"] = ephemeral
			}
			parts = append(parts, pm)
		}
		m["content"] = parts
		return true
	case []map[string]interface{}:
		if len(content) == 0 {
			return false
		}
		content[len(content)-1]["cache_control"] = ephemeral
		return true
	default:
		return false
	}
}

// buildOpenAIMessages 把 Agent 的消息列表转成 OpenAI 请求格式（兼容旧路径，
// 与 provider 主路径共用同一套断点逻辑）：开启 EnablePromptCache 时附加
// 双断点——冻结前缀末块（静态 system/摘要）与历史滚动断点
// （最后一条可缓存历史消息，动态尾注 system 不打断点）。
func (a *Agent) buildOpenAIMessages(stripImages bool) []interface{} {
	out := make([]interface{}, 0, len(a.Messages))
	raw := make([]map[string]interface{}, 0, len(a.Messages))
	for i := range a.Messages {
		raw = append(raw, messageToOpenAIMessage(&a.Messages[i], stripImages))
	}
	if a.EnablePromptCache {
		ttl := a.effectivePromptCacheTTL()
		// 前缀断点：最后一个冻结前缀 system（静态提示或摘要）。
		for i := len(a.Messages) - 1; i >= 0; i-- {
			if isFrozenPrefixSystem(i, a.Messages[i]) {
				attachCacheControl(raw[i], ttl)
				break
			}
		}
		// 历史滚动断点：与 provider 路径同一共享下标计算。
		if idx := historyCacheIndex(a.Messages); idx > 0 {
			attachCacheControl(raw[idx], ttl)
		}
	}
	for _, m := range raw {
		out = append(out, m)
	}
	return out
}

// buildOpenAIEndpoint 统一拼接 OpenAI 兼容接口 URL，避免 BaseURL 已含 /v1 时重复拼接 /v1/v1。
func buildOpenAIEndpoint(baseURL, path string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if strings.HasSuffix(strings.ToLower(base), "/v1") && strings.HasPrefix(strings.ToLower(path), "/v1/") {
		path = path[3:]
	}
	return base + path
}

func (a *Agent) httpClient() *http.Client {
	if a.Client != nil {
		return a.Client
	}
	return &http.Client{Timeout: 120 * time.Second}
}

// sendMessage 向大模型发送请求（非流式回调，内部复用统一流式实现）。
func (a *Agent) sendMessage(ctx context.Context) (*Message, error) {
	return a.sendMessageStream(ctx, nil)
}

// apiError 带 HTTP 状态码的 API 错误，供重试策略判断与脱敏展示。
type apiError struct {
	StatusCode int
	Code       string
	Msg        string
	RawMsg     string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("LLM API 错误 (HTTP %d): %s", e.StatusCode, e.Msg)
}

// transportError 封装底层网络/流读取异常，对外暴露脱敏后的友好文案，同时保留 Raw 供 errors.Is 与内部日志使用。
type transportError struct {
	Msg      string
	Category ModelErrorCategory
	Raw      error
}

func (e *transportError) Error() string {
	return e.Msg
}

func (e *transportError) Unwrap() error {
	return e.Raw
}

func formatFriendlyTransportError(err error) string {
	if errors.Is(err, context.Canceled) {
		return "请求已取消"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "上游模型服务响应超时，请稍后重试"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "上游模型服务响应超时，请稍后重试"
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "上游模型服务连接意外中断，请稍后重试"
	}
	low := strings.ToLower(err.Error())
	if strings.Contains(low, "eof") {
		return "上游模型服务连接意外中断，请稍后重试"
	}
	for _, kw := range []string{"connection refused", "connection reset", "no such host", "dial tcp", "tls:", "x509:"} {
		if strings.Contains(low, kw) {
			return "无法连接到上游模型服务，请检查网络或服务状态后重试"
		}
	}
	return "上游模型服务网络异常，请稍后重试"
}

func formatFriendlyStreamError(err error) string {
	if errors.Is(err, context.Canceled) {
		return "请求已取消"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "上游模型流式响应超时，请稍后重试"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "上游模型流式响应超时，请稍后重试"
	}
	return "上游模型流式响应意外中断，请稍后重试"
}

func formatFriendlyAPIError(statusCode int, rawBody string) string {
	extracted := extractAPIErrorDetail(rawBody)
	switch statusCode {
	case 400, 422:
		low := strings.ToLower(extracted)
		switch {
		case strings.Contains(low, "context") || strings.Contains(low, "token") || strings.Contains(low, "too long") || strings.Contains(low, "maximum length"):
			return "对话上下文超过当前模型上限（" + extracted + "），已尝试自动压缩；仍失败请新建对话或换大窗口模型"
		case strings.Contains(low, "image") || strings.Contains(low, "vision") || strings.Contains(low, "multimodal") || strings.Contains(low, "media"):
			return "当前模型不支持图片/附件输入（" + extracted + "），已尝试降级为纯文本；仍失败请移除图片或换多模态模型"
		case strings.Contains(low, "tool") || strings.Contains(low, "function") || strings.Contains(low, "schema"):
			return "当前模型不接受工具定义/参数格式（" + extracted + "），请换支持工具调用的模型"
		case extracted != "":
			return "请求被模型拒绝（400：" + extracted + "）"
		}
		return "请求被模型拒绝（400，上游未给出具体原因）；常见为上下文过长、图片不被支持或工具格式不兼容，可新建对话或换模型重试"
	case 401:
		return "API 密钥无效或已过期，请检查 .env 中的 API_KEY"
	case 402:
		return "当前模型账户额度不足，请切换免费模型或充值"
	case 403:
		return "无权访问该模型或地区受限"
	case 404:
		if extracted != "" {
			low := strings.ToLower(extracted)
			if strings.Contains(low, "image") || strings.Contains(low, "vision") || strings.Contains(low, "multimodal") {
				return "当前模型不支持图片输入（" + extracted + "），已尝试降级为纯文本；仍失败请移除图片或换多模态模型"
			}
			return "模型或接口不存在（404：" + extracted + "）"
		}
		return "模型名称或接口地址（BASE_URL）不存在"
	case 429:
		if extracted != "" {
			return "请求过于频繁或触发限流，请稍后再试（" + extracted + "）"
		}
		return "请求过于频繁或触发限流，请稍后再试"
	default:
		if statusCode >= 500 {
			return "上游模型服务暂时不可用，请稍后重试"
		}
		if extracted != "" {
			return extracted
		}
		return fmt.Sprintf("服务返回 HTTP %d", statusCode)
	}
}

func extractAPIErrorDetail(rawBody string) string {
	trimmed := strings.TrimSpace(rawBody)
	if trimmed == "" {
		return ""
	}
	var outer struct {
		Error *struct {
			Message  string          `json:"message"`
			Code     json.RawMessage `json:"code"`
			Param    string          `json:"param"`
			Metadata *struct {
				Raw          string `json:"raw"`
				ProviderName string `json:"provider_name"`
			} `json:"metadata"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(trimmed), &outer); err == nil {
		if outer.Error != nil {
			if outer.Error.Metadata != nil && strings.TrimSpace(outer.Error.Metadata.Raw) != "" {
				var inner struct {
					Error *struct {
						Message string `json:"message"`
					} `json:"error"`
					Message string `json:"message"`
				}
				if err2 := json.Unmarshal([]byte(outer.Error.Metadata.Raw), &inner); err2 == nil {
					if inner.Error != nil && strings.TrimSpace(inner.Error.Message) != "" {
						return strings.TrimSpace(inner.Error.Message)
					}
					if strings.TrimSpace(inner.Message) != "" {
						return strings.TrimSpace(inner.Message)
					}
				}
			}
			if outer.Error.Metadata != nil && strings.TrimSpace(outer.Error.Metadata.Raw) != "" {
				raw := strings.TrimSpace(outer.Error.Metadata.Raw)
				if len(raw) > 240 {
					raw = raw[:240] + "..."
				}
				prov := strings.TrimSpace(outer.Error.Metadata.ProviderName)
				if prov != "" {
					return prov + ": " + raw
				}
				return raw
			}
			if strings.TrimSpace(outer.Error.Message) != "" {
				msg := strings.TrimSpace(outer.Error.Message)
				if outer.Error.Param != "" {
					msg += " (param=" + outer.Error.Param + ")"
				}
				if len(outer.Error.Code) > 0 && string(outer.Error.Code) != "null" {
					msg += " (code=" + string(outer.Error.Code) + ")"
				}
				return msg
			}
		}
		if strings.TrimSpace(outer.Message) != "" {
			return strings.TrimSpace(outer.Message)
		}
	}
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		if len(trimmed) > 240 {
			return trimmed[:240] + "..."
		}
		return trimmed
	}
	if len(trimmed) > 160 {
		trimmed = trimmed[:160] + "..."
	}
	return trimmed
}

func isMediaUnsupportedError(err error) bool {
	status, raw := 0, ""
	var me *ModelError
	var ae *apiError
	switch {
	case errors.As(err, &me):
		status, raw = me.StatusCode, me.Detail+" "+me.Message
	case errors.As(err, &ae):
		status, raw = ae.StatusCode, ae.RawMsg+" "+ae.Msg
	}
	if status != 400 && status != 404 && status != 422 {
		return false
	}
	low := strings.ToLower(raw)
	for _, kw := range []string{"image", "vision", "multimodal", "media type", "attachment"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func isContextLengthError(err error) bool {
	status, raw := 0, ""
	var me *ModelError
	var ae *apiError
	switch {
	case errors.As(err, &me):
		status, raw = me.StatusCode, me.Detail+" "+me.Message
	case errors.As(err, &ae):
		status, raw = ae.StatusCode, ae.RawMsg+" "+ae.Msg
	default:
		raw = err.Error()
	}
	if status != 0 && status != 400 && status != 413 && status != 422 {
		return false
	}
	low := strings.ToLower(raw)
	for _, kw := range []string{"context_length", "context length", "maximum context", "too many tokens", "token limit", "prompt is too long", "input is too long", "exceeds the maximum"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

// forceCompactForRetry 上下文超限时强制压缩：折叠早期工具输出并只保留系统提示+最近消息。
func (a *Agent) forceCompactForRetry() {
	a.MicroCompact(6)
	if len(a.Messages) > 14 {
		dropped := a.Messages[1 : len(a.Messages)-12]
		keep := a.Messages[len(a.Messages)-12:]
		for len(keep) > 0 && keep[0].Role == "tool" {
			keep = keep[1:]
		}
		var sb strings.Builder
		sb.WriteString("【上下文压缩】更早对话已压缩，以下是被省略的用户请求要点，继续任务时以此为准：")
		for _, m := range dropped {
			if m.Role == "user" && strings.TrimSpace(m.Message) != "" {
				sb.WriteString("\n- " + truncLong(m.Message, 200))
			}
		}
		a.Messages = append([]Message{a.Messages[0], Message{Role: "system", Message: sb.String()}}, keep...)
	}
}

// sanitizeMessages 清理严格供应商（如 GLM 1214 messages 参数非法）不接受的形状：
// 空内容消息、孤儿 tool、连续同角色 user/assistant 合并、tool_calls 缺 id/参数补齐。
func sanitizeMessages(in []Message) []Message {
	known := map[string]bool{}
	for _, m := range in {
		for _, tc := range m.ToolCalls {
			if tc.ID != "" {
				known[tc.ID] = true
			}
		}
	}
	// tool 必须紧跟带对应 tool_calls 的 assistant，否则转成普通 user 文本
	var out []Message
	pending := map[string]bool{}
	for _, m := range in {
		if m.Role == "tool" {
			if m.ToolCallID == "" || !known[m.ToolCallID] || !pending[m.ToolCallID] {
				if strings.TrimSpace(m.Message) != "" {
					out = append(out, Message{Role: "user", Message: "【工具结果】" + truncLong(m.Message, 2000)})
				}
				continue
			}
			delete(pending, m.ToolCallID)
		} else if len(pending) > 0 {
			// 上一轮 tool_calls 没等齐结果就来了新消息：补占位 tool 结果
			for id := range pending {
				out = append(out, Message{Role: "tool", ToolCallID: id, Message: "（无结果）"})
			}
			pending = map[string]bool{}
		}
		if strings.TrimSpace(m.Message) == "" && len(m.ToolCalls) == 0 && len(m.Attachments) == 0 {
			continue
		}
		for i := range m.ToolCalls {
			if m.ToolCalls[i].ID == "" {
				m.ToolCalls[i].ID = fmt.Sprintf("call_%d_%d", len(out), i)
			}
			if strings.TrimSpace(m.ToolCalls[i].Function.Arguments) == "" || !json.Valid([]byte(m.ToolCalls[i].Function.Arguments)) {
				m.ToolCalls[i].Function.Arguments = "{}"
			}
		}
		out = append(out, m)
		for _, tc := range m.ToolCalls {
			pending[tc.ID] = true
		}
	}
	for id := range pending {
		out = append(out, Message{Role: "tool", ToolCallID: id, Message: "（无结果）"})
	}
	return out
}

func isMessagesIllegalError(err error) bool {
	s := err.Error()
	return strings.Contains(s, "1214") || strings.Contains(s, "messages 参数非法") || strings.Contains(strings.ToLower(s), "messages parameter")
}

// flattenToolHistory 把 tool_calls/tool 历史压成普通文本，绕过严格供应商的 messages 校验。
func (a *Agent) flattenToolHistory() {
	var out []Message
	for _, m := range a.Messages {
		if m.Role == "tool" {
			out = append(out, Message{Role: "user", Message: "【工具结果】" + truncLong(m.Message, 3000)})
			continue
		}
		if len(m.ToolCalls) > 0 {
			var names []string
			for _, tc := range m.ToolCalls {
				names = append(names, tc.Function.Name)
			}
			text := m.Message
			if text == "" {
				text = "（调用了工具：" + strings.Join(names, ", ") + "）"
			}
			out = append(out, Message{Role: "assistant", Message: text})
			continue
		}
		out = append(out, m)
	}
	a.Messages = out
}

func (a *Agent) hasImageAttachments() bool {
	for _, m := range a.Messages {
		for _, att := range m.Attachments {
			if (att.Base64 != "" || att.URL != "" || att.Path != "") && supportedImageMimes[resolveAttachmentMime(att)] {
				return true
			}
		}
	}
	return false
}

// isRetryable 判断错误是否值得重试：网络类错误或 429/5xx 服务端错误；上下文取消/超时不重试。
func isRetryable(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var me *ModelError
	if errors.As(err, &me) {
		// ctx 取消/总时限已在上方排除；网络层超时仍可重试（与旧口径一致）。
		if me.Category == ModelErrCanceled {
			return false
		}
		return me.Retryable
	}
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.StatusCode == 429 || ae.StatusCode >= 500
	}
	var pe *provider.APIError
	if errors.As(err, &pe) {
		return pe.Retryable
	}
	// 非 API 错误视为网络/传输类错误（Do 阶段失败），可重试
	return true
}

// isFailoverEligible 判断错误是否适合自动故障转移到备用模型。
// 上下文取消/超时、以及 401/403/400 参数错误等不做盲目转移；429/5xx/402/404 及网络传输错误可转移。
func isFailoverEligible(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var me *ModelError
	if errors.As(err, &me) {
		switch me.Category {
		case ModelErrRateLimit, ModelErrServer, ModelErrQuota, ModelErrNotFound, ModelErrConnection, ModelErrEmptyResponse, ModelErrTruncated:
			// 截断换输出上限更大的模型才有意义；已流出半截文本时
			// 上层 emitted 判定会拦住 failover，不会重复输出。
			return true
		default:
			return false
		}
	}
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.StatusCode == 429 || ae.StatusCode >= 500 || ae.StatusCode == 402 || ae.StatusCode == 404
	}
	var pe *provider.APIError
	if errors.As(err, &pe) {
		return pe.Failover
	}
	return true
}

const (
	llmMaxAttempts = 3                      // 总尝试次数 = 1 次原始 + 2 次重试
	llmRetryBase   = 500 * time.Millisecond // 首次重试退避基数（线性递增）
)

// sendMessageStream 向大模型发送流式请求，并将文本增量实时回调给 onChunk。
// 对可重试错误（网络/429/5xx）做指数退避重试；一旦已开始输出内容则不再重试，避免重复。
func (a *Agent) sendMessageStream(ctx context.Context, onChunk func(string)) (*Message, error) {
	return a.sendMessageStreamWithOptions(ctx, onChunk, false)
}

// sendMessageStreamNoTools 向大模型发送禁用工具的纯文本总结请求（用于步数上限软着陆或异常恢复）。
func (a *Agent) sendMessageStreamNoTools(ctx context.Context, onChunk func(string)) (*Message, error) {
	return a.sendMessageStreamWithOptions(ctx, onChunk, true)
}

func (a *Agent) sendMessageStreamWithOptions(ctx context.Context, onChunk func(string), disableTools bool) (*Message, error) {
	mws := a.getModelMiddlewares()
	if len(mws) == 0 {
		return a.sendMessageStreamCore(ctx, onChunk, disableTools)
	}
	endpoint := func(mCtx context.Context, req *ModelRequest) (*ModelResponse, error) {
		msg, err := a.sendMessageStreamCore(mCtx, req.OnChunk, req.DisableTools)
		return &ModelResponse{Message: msg}, err
	}
	resp, err := chainModelMiddleware(mws, endpoint)(ctx, &ModelRequest{
		Model:        a.Model,
		Messages:     a.Messages,
		DisableTools: disableTools,
		OnChunk:      onChunk,
	})
	if resp == nil {
		return nil, err
	}
	return resp.Message, err
}

func (a *Agent) sendMessageStreamCore(ctx context.Context, onChunk func(string), disableTools bool) (*Message, error) {
	// billedModel 记录本次请求最终使用的模型（含故障转移），供 defer 中的成本核算使用。
	billedModel := a.Model
	start := time.Now()
	var usage Usage
	var reqErr error
	defer func() {
		// 成本核算：按最终使用的模型计价，累加进 Metrics（按模型分账）与 CostTracker（会话/Run 闸门）
		if a.Cost != nil {
			if cost := a.Cost.PricerCost(billedModel, usage); cost > 0 {
				usage.CostUSD = cost
			}
		}
		usage = usage.WithModel(billedModel)
		a.Metrics.RecordLLM(usage, time.Since(start), reqErr)
		// 每轮 cache_read/总输入 命中率可观测；真实 usage 反馈校准估算系数，
		// 使水位触发判断随模型 tokenizer 差异自适应。
		if usage.TotalInputTokens() > 0 {
			slog.Debug("prompt cache 命中率", "model", billedModel,
				"cache_read", usage.CachedPromptTokens(),
				"cache_creation", usage.CacheCreationInputTokens,
				"total_input", usage.TotalInputTokens(),
				"hit_rate", usage.CacheHitRate())
		}
		a.calibrateTokenEstimate(usage)
		if a.Cost != nil {
			if ev := a.Cost.Record(billedModel, usage); ev != nil {
				a.emitEvent(EventCost, *ev)
			}
		}
		// 会话级 token 预算累计（TotalTokens 缺失时用 prompt+completion 兜底）
		if usage.TotalTokens > 0 {
			a.tokensUsed += int64(usage.TotalTokens)
		} else {
			a.tokensUsed += int64(usage.PromptTokens + usage.CompletionTokens)
		}
	}()

	// 若启用了多模型路由器且配置了多个可用模型，按健康度选路并在 429/5xx/402/404/网络异常时自动故障转移。
	preferredModel := a.Model
	if a.Router != nil {
		role := "executor"
		if a.GetRunMode() == ModePlan {
			role = "planner"
		}
		if rm := strings.TrimSpace(a.Router.ModelForRole(role)); rm != "" {
			preferredModel = rm
		}
	}
	if a.Router != nil && a.Router.IsEnabled() && len(a.AvailableModels) > 1 {
		candidates := a.Router.PickCandidates(preferredModel, a.AvailableModels)
		if len(candidates) > 0 {
			prevModel := a.Model
			var lastErr error
			for idx, candidate := range candidates {
				if idx > 0 {
					reason := ""
					if lastErr != nil {
						reason = lastErr.Error()
					}
					cooldownSec := int(a.Router.Cooldown().Seconds())
					a.RecordTrace(TraceEvent{
						Type:   "model_failover",
						Model:  candidate,
						Status: "switched",
						Detail: fmt.Sprintf("%s -> %s: %s", prevModel, candidate, reason),
					})
					a.emitEvent(EventFailover, FailoverEvent{
						FromModel:   prevModel,
						ToModel:     candidate,
						Reason:      reason,
						CooldownSec: cooldownSec,
						Timestamp:   time.Now(),
					})
					a.autoRememberLesson(AutoLesson{
						Category: "pitfall",
						Key:      "model_failover:" + prevModel + "->" + candidate,
						Lesson: fmt.Sprintf("模型 %s 在本轮请求失败（%s），已自动切换到 %s；后续同任务优先直接使用 %s 或检查 %s 的可用性。",
							prevModel, firstLineOr(reason, 120), candidate, candidate, prevModel),
						Tags: []string{"failover", prevModel, candidate},
					})
					a.Model = candidate
					a.applyModelEndpointLocked(candidate)
				} else if candidate != a.Model {
					// 主模型处于熔断冷却期时，直接切换至健康候选模型
					a.Model = candidate
					a.applyModelEndpointLocked(candidate)
				}

				baseURL, apiKey := a.resolveModelEndpoint(candidate)
				billedModel = candidate
				attempts := 1
				if idx == len(candidates)-1 {
					attempts = llmMaxAttempts
				}
				candStart := time.Now()
				var lastElapsed time.Duration
				for attempt := 0; attempt < attempts; attempt++ {
					if attempt > 0 {
						backoff := time.Duration(attempt) * llmRetryBase
						reason := ""
						if lastErr != nil {
							reason = truncLong(lastErr.Error(), 160)
						}
						a.emitEvent(EventRetry, RetryEventData{
							Model:       candidate,
							Attempt:     attempt,
							MaxAttempts: attempts - 1,
							DelayMs:     backoff.Milliseconds(),
							ElapsedMs:   lastElapsed.Milliseconds(),
							Reason:      reason,
						})
						slog.Warn("LLM 请求失败，准备重试", "model", candidate, "attempt", attempt+1, "backoff", backoff, "err", lastErr)
						select {
						case <-ctx.Done():
							reqErr = ctx.Err()
							return nil, reqErr
						case <-time.After(backoff):
						}
					}
					attemptStart := time.Now()
					msg, u, emitted, err := a.sendMessageOnceForTarget(ctx, candidate, baseURL, apiKey, onChunk, false, disableTools)
					usage = u
					billedModel = candidate
					if err == nil {
						a.Router.RecordSuccess(candidate, time.Since(candStart))
						return msg, nil
					}
					if !emitted && isMediaUnsupportedError(err) && a.hasImageAttachments() {
						slog.Warn("当前模型不支持图片输入，自动降级为纯文本附件说明重试", "model", candidate, "err", err)
						msg2, u2, emitted2, err2 := a.sendMessageOnceForTarget(ctx, candidate, baseURL, apiKey, onChunk, true, disableTools)
						usage = u2
						if err2 == nil {
							a.Router.RecordSuccess(candidate, time.Since(candStart))
							return msg2, nil
						}
						err = err2
						msg = msg2
						emitted = emitted2
					}
					if !emitted && isMessagesIllegalError(err) {
					slog.Warn("messages 参数被拒，压平工具历史后重试", "model", candidate, "err", err)
					a.flattenToolHistory()
					msg2, u2, emitted2, err2 := a.sendMessageOnceForTarget(ctx, candidate, baseURL, apiKey, onChunk, true, disableTools)
					usage = u2
					if err2 == nil {
						a.Router.RecordSuccess(candidate, time.Since(candStart))
						return msg2, nil
					}
					err, msg, emitted = err2, msg2, emitted2
				}
				if !emitted && isMessagesIllegalError(err) {
			slog.Warn("messages 参数被拒，压平工具历史后重试", "err", err)
			a.flattenToolHistory()
			msg2, u2, emitted2, err2 := a.sendMessageOnce(ctx, onChunk, true, disableTools)
			usage = u2
			if err2 == nil {
				return msg2, nil
			}
			err, msg, emitted = err2, msg2, emitted2
		}
		if !emitted && isContextLengthError(err) {
						slog.Warn("上下文超过模型上限，自动压缩后重试", "model", candidate, "err", err)
						a.forceCompactForRetry()
						msg2, u2, emitted2, err2 := a.sendMessageOnceForTarget(ctx, candidate, baseURL, apiKey, onChunk, true, disableTools)
						usage = u2
						if err2 == nil {
							a.Router.RecordSuccess(candidate, time.Since(candStart))
							return msg2, nil
						}
						err, msg, emitted = err2, msg2, emitted2
					}
					lastErr = err
					lastElapsed = time.Since(attemptStart)
					if emitted || !isFailoverEligible(err) {
						reqErr = err
						return msg, err
					}
					if attempt+1 >= attempts || !isRetryable(err) {
						break
					}
				}
				a.Router.RecordFailure(candidate, lastErr)
				prevModel = candidate
			}
			reqErr = fmt.Errorf("所有候选模型均失败: %w", lastErr)
			return nil, reqErr
		}
	}

	var lastErr error
	var lastElapsed time.Duration
	for attempt := 0; attempt < llmMaxAttempts; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt) * llmRetryBase
			reason := ""
			if lastErr != nil {
				reason = truncLong(lastErr.Error(), 160)
			}
			a.emitEvent(EventRetry, RetryEventData{
				Model:       a.Model,
				Attempt:     attempt,
				MaxAttempts: llmMaxAttempts - 1,
				DelayMs:     backoff.Milliseconds(),
				ElapsedMs:   lastElapsed.Milliseconds(),
				Reason:      reason,
			})
			slog.Warn("LLM 请求失败，准备重试", "attempt", attempt+1, "backoff", backoff, "err", lastErr)
			select {
			case <-ctx.Done():
				reqErr = ctx.Err()
				return nil, reqErr
			case <-time.After(backoff):
			}
		}
		attemptStart := time.Now()
		msg, u, emitted, err := a.sendMessageOnce(ctx, onChunk, false, disableTools)
		usage = u
		billedModel = a.Model
		if err == nil {
			return msg, nil
		}
		if !emitted && isMediaUnsupportedError(err) && a.hasImageAttachments() {
			slog.Warn("当前模型不支持图片输入，自动降级为纯文本附件说明重试", "err", err)
			msg2, u2, emitted2, err2 := a.sendMessageOnce(ctx, onChunk, true, disableTools)
			usage = u2
			if err2 == nil {
				return msg2, nil
			}
			err = err2
			msg = msg2
			emitted = emitted2
		}
		if !emitted && isContextLengthError(err) {
			slog.Warn("上下文超过模型上限，自动压缩后重试", "err", err)
			a.forceCompactForRetry()
			msg2, u2, emitted2, err2 := a.sendMessageOnce(ctx, onChunk, true, disableTools)
			usage = u2
			if err2 == nil {
				return msg2, nil
			}
			err, msg, emitted = err2, msg2, emitted2
		}
		lastErr = err
		lastElapsed = time.Since(attemptStart)
		// 已输出部分内容或不可重试的错误：立即失败，不再重试，并保留已输出的部分消息
		if emitted || !isRetryable(err) {
			reqErr = err
			return msg, err
		}
	}
	reqErr = fmt.Errorf("重试 %d 次后仍失败: %w", llmMaxAttempts-1, lastErr)
	return nil, reqErr
}

// sendMessageOnce 单次请求尝试。返回 emitted 表示是否已向 onChunk 输出过内容。
func (a *Agent) sendMessageOnce(ctx context.Context, onChunk func(string), stripImages bool, disableTools bool) (*Message, Usage, bool, error) {
	return a.sendMessageOnceForTarget(ctx, a.Model, a.BaseUrl, a.ApiKey, onChunk, stripImages, disableTools)
}

func (a *Agent) sendMessageOnceForTarget(ctx context.Context, model, baseURL, apiKey string, onChunk func(string), stripImages bool, disableTools bool) (*Message, Usage, bool, error) {
	if a.providers != nil {
		if prov, resolvedModel, err := a.providers.Resolve(model); err == nil {
			return a.sendMessageViaProvider(ctx, prov, resolvedModel, onChunk, stripImages, disableTools)
		}
	}
	// 未注册 Provider 时的默认路径：OpenAI 兼容网关，
	// 经 provider.NewOpenAI 薄适配层驱动。
	prov := provider.NewOpenAI(provider.OpenAIConfig{
		BaseURL:    openAIProviderBaseURL(baseURL),
		APIKey:     apiKey,
		HTTPClient: a.httpClient(),
	})
	return a.sendMessageViaProvider(ctx, prov, model, onChunk, stripImages, disableTools)
}

// openAIProviderBaseURL 把 Agent.BaseUrl 语义（主机根或含 /v1）归一为
// provider 适配层语义（含 /v1 前缀），与旧手写路径拼 /v1/chat/completions
// 的行为一致，避免存量配置的请求路径变化。
func openAIProviderBaseURL(baseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" || strings.HasSuffix(strings.ToLower(base), "/v1") ||
		strings.HasSuffix(strings.ToLower(base), "/chat/completions") {
		return base
	}
	return base + "/v1"
}

func (a *Agent) sendMessageViaProvider(ctx context.Context, prov provider.Provider, model string, onChunk func(string), stripImages bool, disableTools bool) (*Message, Usage, bool, error) {
	var usage Usage
	emitted := false

	// 三区构造（与 context 编译器同一套语义）：
	// 1. 冻结前缀区：静态 system（Messages[0]）+ 压缩摘要 -> SystemBlocks，
	//    断点打在最后一块并带 TTL，整段前缀一次缓存；
	// 2. 历史区：非 system 消息纯追加，滚动断点落在最后一条可缓存消息；
	// 3. 动态尾注区：其余 system 消息（经验/RAG/待办/钩子/纠偏等每轮易变）
	//    移到历史之后以 user 尾注发送，永不进入缓存前缀——否则尾注一变，
	//    其后的整段历史缓存全部失效。OpenAI/Gemini 侧同样受益于稳定顺序。
	var sysBlocks []provider.SystemBlock
	var msgs []Message
	var tailNotes []Message
	for i, m := range a.Messages {
		if m.Role == "system" {
			if m.Message == "" {
				continue
			}
			if isFrozenPrefixSystem(i, m) {
				sysBlocks = append(sysBlocks, provider.SystemBlock{Text: m.Message})
			} else {
				tailNotes = append(tailNotes, Message{Role: "user", Message: m.Message})
			}
			continue
		}
		if len(m.Attachments) > 0 {
			// 附件语义（文本附件解码内联、非图片降级说明、图片保留）由
			// core 特色层预处理，provider/Eino 只接收归一后的消息。
			cp := m
			switch content := messageToOpenAIContentWithOptions(&m, stripImages).(type) {
			case string:
				cp.Message = content
				cp.Attachments = nil
			case []contentPart:
				var imgs []Attachment
				for _, att := range m.Attachments {
					mime := resolveAttachmentMime(att)
					if supportedImageMimes[mime] || att.Kind == AttachmentKindImage {
						imgs = append(imgs, att)
					}
				}
				if len(content) > 0 {
					cp.Message = content[0].Text
				}
				cp.Attachments = imgs
			}
			msgs = append(msgs, cp)
			continue
		}
		msgs = append(msgs, m)
	}

	var toolDefs []tool.ToolDefinition
	if !disableTools {
		for _, mt := range a.GetToolDefinitions() {
			toolDefs = append(toolDefs, mt.Function)
		}
		// 工具顺序固定（GetToolDefinitions 已按名排序，此处再兜底排序，
		// 含 MCP 工具在内顺序与注册顺序无关，保证前缀逐字稳定）。
		sort.SliceStable(toolDefs, func(i, j int) bool { return toolDefs[i].Name < toolDefs[j].Name })
	}

	// 前缀哈希可观测：变化即缓存前缀失效，计数进 metrics 并打日志定位易变注入。
	if a.recordPrefixHash(sysBlocks, toolDefs) {
		slog.Info("prompt cache 稳定前缀已变化，缓存将重新建立",
			"prefix_changes", a.Metrics.Snapshot().PrefixHashChanges)
	}

	req := provider.NewRequest(model)
	req.SystemBlocks = sysBlocks
	req.Tools = toolDefs
	if a.EnablePromptCache {
		ttl := a.effectivePromptCacheTTL()
		if len(sysBlocks) > 0 {
			sysBlocks[len(sysBlocks)-1].CacheControl = "ephemeral"
			sysBlocks[len(sysBlocks)-1].CacheTTL = ttl
		}
		// 滚动断点在尾注追加之前计算，尾注永远在断点之后。
		req.HistoryCacheIndex = historyCacheIndex(msgs)
		req.CacheTTL = ttl
	}
	req.Messages = sanitizeMessages(append(msgs, tailNotes...))
	// 记录发送前估算（含前缀与工具），供 usage 反馈校准。
	a.lastRequestEstimate = estimateMessagesTokens(a.Messages) + len(toolDefs)*64

	st, err := prov.Stream(ctx, req)
	if err != nil {
		var pe *provider.APIError
		if errors.As(err, &pe) {
			return nil, usage, false, newModelErrorFromProvider(pe)
		}
		return nil, usage, false, newTransportModelError(err, false)
	}
	defer st.Close()

	var textBuf strings.Builder
	var reasonBuf strings.Builder
	var sigBuf strings.Builder
	toolMap := make(map[int]*ToolCall)
	finishReason := ""

	for {
		ev, err := st.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var pe *provider.APIError
			if errors.As(err, &pe) {
				err = newModelErrorFromProvider(pe)
			} else {
				err = newTransportModelError(err, true)
			}
			return &Message{
				Role:         "assistant",
				Message:      textBuf.String(),
				Reasoning:    reasonBuf.String(),
				ReasoningSig: sigBuf.String(),
			}, usage, emitted, err
		}
		if ev == nil {
			continue
		}
		switch ev.Type {
		case provider.EventTextDelta:
			if ev.Text != "" {
				emitted = true
				textBuf.WriteString(ev.Text)
				if onChunk != nil {
					onChunk(ev.Text)
				}
			}
		case provider.EventReasoningDelta:
			if ev.Reasoning != "" {
				reasonBuf.WriteString(ev.Reasoning)
				a.emitEvent(EventReasoning, ev.Reasoning)
			}
		case provider.EventReasoningSig:
			if ev.ReasoningSig != "" {
				sigBuf.WriteString(ev.ReasoningSig)
			}
		case provider.EventToolCallDelta:
			if ev.ToolCall != nil {
				tc, ok := toolMap[ev.ToolCall.Index]
				if !ok {
					tc = &ToolCall{Type: "function"}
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
		case provider.EventUsage:
			if ev.Usage != nil {
				usage.PromptTokens = ev.Usage.PromptTokens
				usage.CompletionTokens = ev.Usage.CompletionTokens
				usage.TotalTokens = ev.Usage.TotalTokens
				usage.CacheReadInputTokens = ev.Usage.CachedTokens
				usage.CacheCreationInputTokens = ev.Usage.CacheCreationTokens
			}
		case provider.EventDone:
			if ev.FinishReason != "" {
				finishReason = provider.NormalizeFinishReason(ev.FinishReason)
			}
		}
	}

	// 空响应绝不静默成功：流已结束却无文本、无有效工具调用
	// （网关截断/模型空转/只有 reasoning），按 empty_response 报错，
	// 上层重试耗尽后以分类错误返回，前端出错误卡而非空白回合。
	hasToolCall := false
	for _, tc := range toolMap {
		if strings.TrimSpace(tc.Function.Name) != "" {
			hasToolCall = true
			break
		}
	}
	// 输出上限截断绝不静默成功：finish_reason=length/max_tokens/
	// MAX_TOKENS 时正文或工具参数是半截。保留已流出的半截文本供
	// 前端在错误卡上方展示，工具调用一律不执行（参数可能被截）。
	if provider.IsTruncationFinishReason(finishReason) {
		var partialCalls []ToolCall
		if len(toolMap) > 0 {
			indices := make([]int, 0, len(toolMap))
			for idx := range toolMap {
				indices = append(indices, idx)
			}
			sort.Ints(indices)
			for _, idx := range indices {
				partialCalls = append(partialCalls, *toolMap[idx])
			}
		}
		return &Message{
			Role:         "assistant",
			Message:      textBuf.String(),
			Reasoning:    reasonBuf.String(),
			ReasoningSig: sigBuf.String(),
			ToolCalls:    partialCalls,
		}, usage, emitted, truncatedResponseError(finishReason, hasToolCall)
	}
	if strings.TrimSpace(textBuf.String()) == "" && !hasToolCall {
		detail := "模型流已结束，但没有返回文本，也没有发起工具调用"
		if strings.TrimSpace(reasonBuf.String()) != "" {
			detail = "模型只返回了思考过程，没有返回正文，也没有发起工具调用"
		}
		return &Message{
			Role:         "assistant",
			Message:      textBuf.String(),
			Reasoning:    reasonBuf.String(),
			ReasoningSig: sigBuf.String(),
		}, usage, emitted, emptyResponseError(detail)
	}

	var toolCalls []ToolCall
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
	return &Message{
		Role:         "assistant",
		Message:      textBuf.String(),
		Reasoning:    reasonBuf.String(),
		ReasoningSig: sigBuf.String(),
		ToolCalls:    toolCalls,
	}, usage, emitted, nil
}
