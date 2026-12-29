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

// Gemini 适配器：直连 generateContent REST/SSE 的薄 HTTP 客户端，
// 不依赖 google.golang.org/genai SDK 或 Eino 组件。协议细节
// （contents/parts 形状、thoughtSignature 往返、schema 方言、
// 错误体结构）全部封在本文件内，对外只暴露统一 Provider 接口；
// HTTP/SSE/脱敏等共享原语在 transport.go。
//
// 与此前 SDK+Eino 驱动的行为对齐点：
//   - Complete 经流式聚合；SystemBlocks 进 systemInstruction；
//   - Messages 里的 system 丢弃，空 user/assistant 跳过；
//   - assistant 的 Reasoning 回放为 thought part，ReasoningSig
//     （wire 上的 base64 原样）同时挂 thought 与每个 functionCall
//     part——Gemini 3 多轮工具调用校验签名，缺失会直接报错，
//     这是命根子；
//   - tool 结果的 functionResponse.name 按 ToolCallID 回查历史
//     函数名（重构前误用 call id，Eino 阶段已修正，这里保持）；
//   - Usage.CompletionTokens 只含 candidatesTokenCount（不含
//     thoughts），Total 用 totalTokenCount 原值；
//   - 无 API Key 时不发 x-goog-api-key 头，由服务端返回可分类错误。

// GeminiConfig 配置 Google Gemini 驱动。
type GeminiConfig struct {
	BaseURL    string // 含版本段，如 https://generativelanguage.googleapis.com/v1beta
	APIKey     string
	HTTPClient *http.Client
}

// GeminiProvider 实现 Google Gemini streamGenerateContent /
// embedContent 协议。
type GeminiProvider struct {
	baseURL string
	apiKey  string
	client  *http.Client
}

// NewGemini 创建 Gemini 驱动。
func NewGemini(cfg GeminiConfig) *GeminiProvider {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = "https://generativelanguage.googleapis.com/v1beta"
	}
	cli := cfg.HTTPClient
	if cli == nil {
		cli = &http.Client{Timeout: 120 * time.Second}
	}
	return &GeminiProvider{baseURL: base, apiKey: cfg.APIKey, client: cli}
}

func (p *GeminiProvider) Name() string { return "gemini" }

func (p *GeminiProvider) Complete(ctx context.Context, req *Request) (*Response, error) {
	st, err := p.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	return CollectStream(st)
}

func (p *GeminiProvider) headers(accept string) http.Header {
	header := http.Header{}
	if accept != "" {
		header.Set("Accept", accept)
	}
	if p.apiKey != "" {
		header.Set("x-goog-api-key", p.apiKey)
	}
	return header
}

// modelPath 拼模型端点路径；容忍模型名带 models/ 前缀。
func (p *GeminiProvider) modelPath(model, action string) string {
	model = strings.TrimPrefix(strings.TrimSpace(model), "models/")
	return fmt.Sprintf("%s/models/%s:%s", p.baseURL, model, action)
}

func (p *GeminiProvider) Stream(ctx context.Context, req *Request) (Stream, error) {
	if req == nil {
		return nil, errors.New("gemini: nil request")
	}
	url := p.modelPath(req.Model, "streamGenerateContent") + "?alt=sse"
	resp, err := postJSON(ctx, p.client, url,
		p.headers("text/event-stream"), p.buildPayload(req))
	if err != nil {
		// 连接级错误原样透传，不做内部重试，理由见 transport.go。
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, p.parseError(resp.StatusCode, readErrorBody(resp))
	}
	dec := &geminiStreamDecoder{
		sse:      newSSEReader(resp.Body),
		provider: p,
		seenSigs: make(map[string]bool),
	}
	return newQueuedStream(resp.Body, dec.pull), nil
}

// ---- 请求体 ----

func (p *GeminiProvider) buildPayload(req *Request) map[string]any {
	payload := map[string]any{}

	if len(req.SystemBlocks) > 0 {
		var parts []map[string]any
		for _, blk := range req.SystemBlocks {
			if blk.Text != "" {
				parts = append(parts, map[string]any{"text": blk.Text})
			}
		}
		if len(parts) > 0 {
			payload["systemInstruction"] = map[string]any{"parts": parts}
		}
	}

	payload["contents"] = geminiContents(req.Messages)

	if len(req.Tools) > 0 {
		decls := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			decl := map[string]any{"name": t.Name}
			if t.Description != "" {
				decl["description"] = t.Description
			}
			if t.Parameters != nil {
				decl["parameters"] = cleanGeminiSchema(t.Parameters)
			}
			decls = append(decls, decl)
		}
		payload["tools"] = []map[string]any{{"functionDeclarations": decls}}
	}

	genCfg := map[string]any{}
	if req.MaxTokens > 0 {
		genCfg["maxOutputTokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		genCfg["temperature"] = *req.Temperature
	}
	if req.Thinking != nil && req.Thinking.Enabled {
		tc := map[string]any{"includeThoughts": true}
		if req.Thinking.BudgetTokens > 0 {
			tc["thinkingBudget"] = req.Thinking.BudgetTokens
		}
		genCfg["thinkingConfig"] = tc
	}
	if req.ResponseSchema != nil && req.ResponseSchema.Schema != nil {
		genCfg["responseMimeType"] = "application/json"
		genCfg["responseJsonSchema"] = cleanGeminiSchema(req.ResponseSchema.Schema)
	}
	if len(genCfg) > 0 {
		payload["generationConfig"] = genCfg
	}
	return payload
}

// geminiContents 把统一消息转成 contents 数组。
func geminiContents(messages []types.Message) []map[string]any {
	toolNameByID := make(map[string]string)
	for _, m := range messages {
		for _, tc := range m.ToolCalls {
			if tc.ID != "" {
				toolNameByID[tc.ID] = tc.Function.Name
			}
		}
	}

	contents := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		switch m.Role {
		case "system":
			continue
		case "assistant":
			if parts := geminiModelParts(m); len(parts) > 0 {
				contents = append(contents, map[string]any{"role": "model", "parts": parts})
			}
		case "tool":
			part := geminiFunctionResponsePart(m, toolNameByID)
			// 同一轮的多个工具结果合并进同一条 user content。
			if n := len(contents); n > 0 && isFunctionResponseContent(contents[n-1]) {
				contents[n-1]["parts"] = append(contents[n-1]["parts"].([]map[string]any), part)
				continue
			}
			contents = append(contents, map[string]any{"role": "user", "parts": []map[string]any{part}})
		default: // user
			if parts := geminiUserParts(m); len(parts) > 0 {
				contents = append(contents, map[string]any{"role": "user", "parts": parts})
			}
		}
	}
	return contents
}

// geminiModelParts 还原历史 assistant 消息。签名回放规则：
// thought part 与每个 functionCall part 都挂 thoughtSignature；
// 只有文本时挂在文本 part 上，避免签名丢失。
func geminiModelParts(m types.Message) []map[string]any {
	var parts []map[string]any
	sig := m.ReasoningSig
	if m.Reasoning != "" {
		tp := map[string]any{"thought": true, "text": m.Reasoning}
		if sig != "" {
			tp["thoughtSignature"] = sig
		}
		parts = append(parts, tp)
	}
	if m.Message != "" {
		tp := map[string]any{"text": m.Message}
		if sig != "" && m.Reasoning == "" && len(m.ToolCalls) == 0 {
			tp["thoughtSignature"] = sig
		}
		parts = append(parts, tp)
	}
	for _, tc := range m.ToolCalls {
		var argsObj any = map[string]any{}
		if args := normalizeToolArgs(tc.Function.Arguments); args != "{}" {
			_ = json.Unmarshal([]byte(args), &argsObj)
		}
		fc := map[string]any{
			"functionCall": map[string]any{
				"name": tc.Function.Name,
				"args": argsObj,
			},
		}
		if sig != "" {
			fc["thoughtSignature"] = sig
		}
		parts = append(parts, fc)
	}
	return parts
}

func geminiFunctionResponsePart(m types.Message, toolNameByID map[string]string) map[string]any {
	var respObj any = map[string]any{"result": m.Message}
	var parsedMap map[string]any
	if json.Unmarshal([]byte(m.Message), &parsedMap) == nil && parsedMap != nil {
		respObj = parsedMap
	}
	fnName := toolNameByID[m.ToolCallID]
	if fnName == "" {
		fnName = m.ToolCallID
	}
	if fnName == "" {
		fnName = "tool"
	}
	return map[string]any{
		"functionResponse": map[string]any{
			"name":     fnName,
			"response": respObj,
		},
	}
}

func isFunctionResponseContent(content map[string]any) bool {
	if content["role"] != "user" {
		return false
	}
	parts, ok := content["parts"].([]map[string]any)
	if !ok || len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		if _, ok := part["functionResponse"]; !ok {
			return false
		}
	}
	return true
}

// geminiUserParts 拼 user 消息：正文在前、附件在后。图片 base64
// 走 inlineData（容忍 data URL 前缀），图片 URL 走 fileData，
// 其余附件取其文本。
func geminiUserParts(m types.Message) []map[string]any {
	var parts []map[string]any
	if m.Message != "" {
		parts = append(parts, map[string]any{"text": m.Message})
	}
	for _, att := range m.Attachments {
		if att.Kind == types.AttachmentKindImage || strings.HasPrefix(strings.ToLower(att.Mime), "image/") {
			if part := geminiImagePart(att); part != nil {
				parts = append(parts, part)
				continue
			}
		}
		if att.Text != "" {
			parts = append(parts, map[string]any{"text": att.Text})
		}
	}
	return parts
}

func geminiImagePart(att types.Attachment) map[string]any {
	if att.Base64 != "" {
		mime, data := att.Mime, att.Base64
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
		return map[string]any{"inlineData": map[string]any{"mimeType": mime, "data": data}}
	}
	if att.URL != "" {
		part := map[string]any{"fileUri": att.URL}
		if att.Mime != "" {
			part["mimeType"] = att.Mime
		}
		return map[string]any{"fileData": part}
	}
	return nil
}

// ---- Schema 方言清洗 ----

// geminiSchemaKeys 是 Gemini Schema（OpenAPI 3.0 子集）接受的关键字
// 白名单。additionalProperties、$schema、exclusiveMinimum 等
// JSON Schema 关键字不在其中，带过去会被 API 400 拒绝，
// 此前 genai SDK 在转换时静默丢弃，这里保持该行为。
var geminiSchemaKeys = map[string]bool{
	"type": true, "format": true, "description": true, "nullable": true,
	"enum": true, "items": true, "properties": true, "required": true,
	"minItems": true, "maxItems": true, "minimum": true, "maximum": true,
	"minLength": true, "maxLength": true, "pattern": true,
	"minProperties": true, "maxProperties": true, "propertyOrdering": true,
	"title": true, "default": true,
}

// cleanGeminiSchema 把任意 JSON Schema 清洗为 Gemini 方言：
// 白名单过滤、本地 $ref 内联展开、const 转 enum、
// type 数组转 nullable、oneOf 转 anyOf、allOf 简单合并。
// 输入 map 不被修改。
func cleanGeminiSchema(schema map[string]any) map[string]any {
	defs := collectSchemaDefs(schema)
	return cleanSchemaNode(schema, defs, 0)
}

func collectSchemaDefs(schema map[string]any) map[string]any {
	defs := make(map[string]any)
	for _, key := range []string{"$defs", "definitions"} {
		if sub, ok := schema[key].(map[string]any); ok {
			for name, def := range sub {
				defs[name] = def
			}
		}
	}
	return defs
}

func cleanSchemaNode(node map[string]any, defs map[string]any, depth int) map[string]any {
	if node == nil || depth > 32 {
		return map[string]any{"type": "object"}
	}
	// 本地 $ref 内联展开（Gemini 不支持 $ref）；同级关键字覆盖引用目标。
	if ref, ok := node["$ref"].(string); ok {
		if target := resolveLocalRef(ref, defs); target != nil {
			merged := make(map[string]any, len(target)+len(node))
			for k, v := range target {
				merged[k] = v
			}
			for k, v := range node {
				if k != "$ref" {
					merged[k] = v
				}
			}
			return cleanSchemaNode(merged, defs, depth+1)
		}
		// 解析不了的引用：退化为自由对象，不让整个请求 400。
		return map[string]any{"type": "object"}
	}

	out := make(map[string]any, len(node))
	for key, value := range node {
		switch key {
		case "properties":
			if props, ok := value.(map[string]any); ok {
				cleaned := make(map[string]any, len(props))
				for name, sub := range props {
					if subMap, ok := sub.(map[string]any); ok {
						cleaned[name] = cleanSchemaNode(subMap, defs, depth+1)
					}
				}
				out[key] = cleaned
			}
		case "items":
			if subMap, ok := value.(map[string]any); ok {
				out[key] = cleanSchemaNode(subMap, defs, depth+1)
			}
		case "anyOf", "oneOf":
			if list, ok := value.([]any); ok {
				cleaned := make([]any, 0, len(list))
				for _, item := range list {
					if subMap, ok := item.(map[string]any); ok {
						cleaned = append(cleaned, cleanSchemaNode(subMap, defs, depth+1))
					}
				}
				if len(cleaned) > 0 {
					out["anyOf"] = cleaned
				}
			}
		case "allOf":
			if list, ok := value.([]any); ok {
				mergeAllOf(out, list, defs, depth)
			}
		case "const":
			out["enum"] = []any{value}
		case "type":
			cleanSchemaType(out, value)
		default:
			if geminiSchemaKeys[key] {
				out[key] = value
			}
			// 白名单外关键字（additionalProperties、$schema、
			// exclusiveMinimum、examples、not、if/then 等）丢弃。
		}
	}
	return out
}

// resolveLocalRef 解析 #/$defs/Name 与 #/definitions/Name 形式的引用。
func resolveLocalRef(ref string, defs map[string]any) map[string]any {
	for _, prefix := range []string{"#/$defs/", "#/definitions/"} {
		if name, ok := strings.CutPrefix(ref, prefix); ok {
			if def, ok := defs[name].(map[string]any); ok {
				return def
			}
			return nil
		}
	}
	return nil
}

// cleanSchemaType 处理 type 的两种形状：字符串原样；
// 数组（["string","null"]）拆成主类型 + nullable。
func cleanSchemaType(out map[string]any, value any) {
	switch t := value.(type) {
	case string:
		out["type"] = t
	case []any:
		for _, item := range t {
			name, _ := item.(string)
			if name == "null" {
				out["nullable"] = true
			} else if name != "" {
				if _, exists := out["type"]; !exists {
					out["type"] = name
				}
			}
		}
	}
}

// mergeAllOf 把 allOf 各分支的清洗结果浅合并进 out：
// properties/required 合并，其余键先到先得。
func mergeAllOf(out map[string]any, list []any, defs map[string]any, depth int) {
	for _, item := range list {
		subMap, ok := item.(map[string]any)
		if !ok {
			continue
		}
		cleaned := cleanSchemaNode(subMap, defs, depth+1)
		for key, value := range cleaned {
			switch key {
			case "properties":
				existing, _ := out[key].(map[string]any)
				if existing == nil {
					existing = make(map[string]any)
					out[key] = existing
				}
				for name, prop := range value.(map[string]any) {
					if _, exists := existing[name]; !exists {
						existing[name] = prop
					}
				}
			case "required":
				existing, _ := out[key].([]any)
				out[key] = append(existing, value.([]any)...)
			default:
				if _, exists := out[key]; !exists {
					out[key] = value
				}
			}
		}
	}
}

// ---- 流式解码 ----

type geminiChunkWire struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text             string `json:"text"`
				Thought          bool   `json:"thought"`
				ThoughtSignature string `json:"thoughtSignature"`
				FunctionCall     *struct {
					ID   string         `json:"id"`
					Name string         `json:"name"`
					Args map[string]any `json:"args"`
				} `json:"functionCall"`
			} `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	UsageMetadata *struct {
		PromptTokenCount        int `json:"promptTokenCount"`
		CandidatesTokenCount    int `json:"candidatesTokenCount"`
		TotalTokenCount         int `json:"totalTokenCount"`
		CachedContentTokenCount int `json:"cachedContentTokenCount"`
	} `json:"usageMetadata"`
	Error *geminiErrorWire `json:"error"`
}

type geminiErrorWire struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Status  string `json:"status"`
}

type geminiStreamDecoder struct {
	sse       *sseReader
	provider  *GeminiProvider
	toolCount int
	usage     Usage
	seenSigs  map[string]bool
	emitted   bool // 是否已产出过内容事件（安全拦截判定用）
}

// pull 解码下一帧；连接关闭返回 io.EOF。
func (d *geminiStreamDecoder) pull() ([]*StreamEvent, error) {
	frame, err := d.sse.Next()
	if err != nil {
		return nil, err
	}
	if len(frame.Data) == 0 {
		return nil, nil
	}
	var chunk geminiChunkWire
	if err := json.Unmarshal(frame.Data, &chunk); err != nil {
		return nil, fmt.Errorf("gemini: decode stream event: %w", err)
	}
	if chunk.Error != nil && chunk.Error.Message != "" {
		// 流建立后中途报错：带状态码用状态码，否则按 502 分类。
		status := chunk.Error.Code
		if status <= 0 {
			status = http.StatusBadGateway
		}
		return nil, classifyHTTPStatus("gemini", status, chunk.Error.Status,
			sanitizeErrorMessage(chunk.Error.Message, d.provider.apiKey))
	}

	var events []*StreamEvent
	if len(chunk.Candidates) > 0 {
		for _, part := range chunk.Candidates[0].Content.Parts {
			// 签名是整块值不是增量：同一签名在多个 part/chunk
			// 重复出现时只发一次，否则上层累积会把签名拼坏。
			if part.ThoughtSignature != "" && !d.seenSigs[part.ThoughtSignature] {
				d.seenSigs[part.ThoughtSignature] = true
				events = append(events, &StreamEvent{
					Type: EventReasoningSig, ReasoningSig: part.ThoughtSignature,
				})
			}
			if part.Text != "" {
				if part.Thought {
					events = append(events, &StreamEvent{Type: EventReasoningDelta, Reasoning: part.Text})
				} else {
					events = append(events, &StreamEvent{Type: EventTextDelta, Text: part.Text})
				}
			}
			if part.FunctionCall != nil {
				args := part.FunctionCall.Args
				if args == nil {
					args = map[string]any{}
				}
				argsBytes, _ := json.Marshal(args)
				ix := d.toolCount
				d.toolCount++
				id := part.FunctionCall.ID
				if id == "" {
					id = fmt.Sprintf("call_gemini_%d", ix)
				}
				events = append(events, &StreamEvent{
					Type: EventToolCallDelta,
					ToolCall: &ToolCallDelta{
						Index:     ix,
						ID:        id,
						Name:      part.FunctionCall.Name,
						Arguments: string(argsBytes),
					},
				})
			}
		}
	}
	if len(events) > 0 {
		d.emitted = true
	}
	// 安全拦截且没有任何内容产出：显式报错而不是交一个空回复，
	// 上层才能给用户可理解的文案。已有内容后被截断则保留内容。
	if !d.emitted && chunk.PromptFeedback != nil && chunk.PromptFeedback.BlockReason != "" {
		return nil, classifyHTTPStatus("gemini", http.StatusBadRequest,
			chunk.PromptFeedback.BlockReason, "gemini: prompt blocked: "+chunk.PromptFeedback.BlockReason)
	}
	if chunk.UsageMetadata != nil {
		um := chunk.UsageMetadata
		mergeUsageSnapshot(&d.usage, Usage{
			PromptTokens:     um.PromptTokenCount,
			CompletionTokens: um.CandidatesTokenCount,
			TotalTokens:      um.TotalTokenCount,
			CachedTokens:     um.CachedContentTokenCount,
		})
		u := d.usage
		events = append(events, &StreamEvent{Type: EventUsage, Usage: &u})
	}
	// finishReason 在最后一帧给出（MAX_TOKENS=输出上限截断），
	// 此前解析了却没上抛，半截回复被当正常完成。放在 emitted
	// 判定之后：只有结束原因、没有任何内容时不算已产出内容。
	if len(chunk.Candidates) > 0 {
		if fr := NormalizeFinishReason(chunk.Candidates[0].FinishReason); fr != "" {
			events = append(events, &StreamEvent{Type: EventDone, FinishReason: fr})
		}
	}
	return events, nil
}

// ---- Embed ----

// Embed 逐条调用 embedContent，保持既有端点与错误形状。
func (p *GeminiProvider) Embed(ctx context.Context, req *EmbedRequest) (*EmbedResponse, error) {
	modelName := strings.TrimPrefix(strings.TrimSpace(req.Model), "models/")
	if modelName == "" {
		modelName = "text-embedding-004"
	}
	out := &EmbedResponse{Embeddings: make([][]float32, 0, len(req.Texts))}
	for _, txt := range req.Texts {
		resp, err := postJSON(ctx, p.client, p.modelPath(modelName, "embedContent"),
			p.headers("application/json"),
			map[string]any{
				"model":   "models/" + modelName,
				"content": map[string]any{"parts": []map[string]any{{"text": txt}}},
			})
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, p.parseError(resp.StatusCode, readErrorBody(resp))
		}
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		var parsed struct {
			Embedding struct {
				Values []float32 `json:"values"`
			} `json:"embedding"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, err
		}
		out.Embeddings = append(out.Embeddings, parsed.Embedding.Values)
	}
	return out, nil
}

// ---- 错误映射 ----

// parseError 把非 2xx 响应体映射为统一 APIError。
// Gemini 错误体形状：{"error":{"code":429,"message":...,"status":"RESOURCE_EXHAUSTED"}}。
func (p *GeminiProvider) parseError(status int, raw []byte) error {
	var parsed struct {
		Error *geminiErrorWire `json:"error"`
	}
	_ = json.Unmarshal(raw, &parsed)
	code, msg := "", ""
	if parsed.Error != nil {
		code, msg = parsed.Error.Status, parsed.Error.Message
	}
	if msg == "" {
		msg = string(raw)
	}
	msg = sanitizeErrorMessage(msg, p.apiKey)
	if msg == "" {
		msg = http.StatusText(status)
	}
	return classifyHTTPStatus("gemini", status, code, msg)
}
