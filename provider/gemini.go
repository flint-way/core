package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	egemini "github.com/cloudwego/eino-ext/components/model/gemini"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"google.golang.org/genai"
)

// Eino gemini 组件在 Extra 里存放 thought signature 的键（未导出，
// 读写约定见组件 message_extra.go；导出读取入口是 GetThoughtSignatureFromExtra）。
const geminiThoughtSigKey = "gemini_thought_signature"

// GeminiConfig 配置 Google Gemini 驱动（内部委托 Eino eino-ext gemini 组件）。
type GeminiConfig struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
}

// GeminiProvider 实现 Google Gemini generateContent / streamGenerateContent /
// embedContent 协议。Chat 走 Eino 组件（底层 google.golang.org/genai SDK）；
// Embed 因 eino-ext 无现成 embedding 组件，保留直连 HTTP。
type GeminiProvider struct {
	baseURL string // 旧语义：含版本段，如 https://generativelanguage.googleapis.com/v1beta
	apiKey  string
	client  *http.Client

	once     sync.Once
	genaiCli *genai.Client
	genaiErr error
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
	return &GeminiProvider{
		baseURL: base,
		apiKey:  cfg.APIKey,
		client:  cli,
	}
}

func (p *GeminiProvider) Name() string { return "gemini" }

func (p *GeminiProvider) Complete(ctx context.Context, req *Request) (*Response, error) {
	st, err := p.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	return CollectStream(st)
}

func (p *GeminiProvider) Stream(ctx context.Context, req *Request) (Stream, error) {
	cli, err := p.genaiClient(ctx)
	if err != nil {
		return nil, err
	}
	cfg := &egemini.Config{
		Client:      cli,
		Model:       req.Model,
		Temperature: float32Ptr(req.Temperature),
	}
	if req.MaxTokens > 0 {
		maxTokens := req.MaxTokens
		cfg.MaxTokens = &maxTokens
	}
	if req.Thinking != nil && req.Thinking.Enabled {
		tc := &genai.ThinkingConfig{IncludeThoughts: true}
		if req.Thinking.BudgetTokens > 0 {
			budget := int32(req.Thinking.BudgetTokens)
			tc.ThinkingBudget = &budget
		}
		cfg.ThinkingConfig = tc
	}
	if req.ResponseSchema != nil {
		s, err := toJSONSchema(req.ResponseSchema.Schema)
		if err != nil {
			return nil, err
		}
		cfg.ResponseJSONSchema = s
	}

	cm, err := egemini.NewChatModel(ctx, cfg)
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
	return newEinoStream(sr, extractGeminiSig, geminiUsage, p.mapError), nil
}

// genaiClient 懒构造并缓存 genai SDK 客户端。
// BaseURL 旧语义含版本段（.../v1beta），SDK 需要拆成 BaseURL + APIVersion；
// 未带版本段的自定义地址按 v1beta 拼路径（与直连 Google 的实际路径一致）。
func (p *GeminiProvider) genaiClient(ctx context.Context) (*genai.Client, error) {
	p.once.Do(func() {
		base, version := p.baseURL, "v1beta"
		for _, suffix := range []string{"/v1beta", "/v1"} {
			if strings.HasSuffix(base, suffix) {
				base = strings.TrimSuffix(base, suffix)
				version = strings.TrimPrefix(suffix, "/")
				break
			}
		}
		apiKey := p.apiKey
		if apiKey == "" {
			// genai SDK 在无 key 时直接构造失败（或回退读环境变量）。
			// 旧实现无 key 时照常发请求、由服务端返回可分类的 APIError，
			// 且自定义网关可能自行注入鉴权；用占位 key 保持该行为。
			apiKey = "unused"
		}
		attempts := int32(1)
		p.genaiCli, p.genaiErr = genai.NewClient(ctx, &genai.ClientConfig{
			APIKey:     apiKey,
			Backend:    genai.BackendGeminiAPI,
			HTTPClient: p.client,
			HTTPOptions: genai.HTTPOptions{
				BaseURL:    base,
				APIVersion: version,
				// 禁用 SDK 内置重试：重试/熔断由上层按 APIError 分类统一决策。
				RetryOptions: &genai.HTTPRetryOptions{Attempts: &attempts},
			},
		})
	})
	return p.genaiCli, p.genaiErr
}

// toSchemaMessages 把统一请求转成 Eino 消息。语义对齐旧直连实现：
// SystemBlocks 合并为一条 system（组件只把首条 system 当 SystemInstruction）；
// Messages 里的 system 角色丢弃；空的 user/assistant 消息跳过；
// assistant 的 Reasoning 走 ReasoningContent（组件转 thought part），
// ReasoningSig 解码后同时放消息 Extra 与每个 toolCall Extra
// （旧实现把 signature 放在 thought 与每个 functionCall part 上）。
// tool 结果按 ToolCallID 回查历史里的函数名填 ToolName——Gemini 的
// functionResponse 需要的是函数名，旧实现误用 call id，这里顺带修正。
func (p *GeminiProvider) toSchemaMessages(req *Request) []*schema.Message {
	toolNameByID := make(map[string]string)
	for _, m := range req.Messages {
		for _, tc := range m.ToolCalls {
			if tc.ID != "" {
				toolNameByID[tc.ID] = tc.Function.Name
			}
		}
	}

	msgs := make([]*schema.Message, 0, len(req.Messages)+1)
	if text := joinSystemBlocks(req.SystemBlocks); text != "" {
		msgs = append(msgs, &schema.Message{Role: schema.System, Content: text})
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
				ToolName:   toolNameByID[m.ToolCallID],
			})
		case "assistant":
			if m.Message == "" && m.Reasoning == "" && len(m.ToolCalls) == 0 {
				continue
			}
			msg := &schema.Message{
				Role:             schema.Assistant,
				Content:          m.Message,
				ReasoningContent: m.Reasoning,
				ToolCalls:        toSchemaToolCalls(m.ToolCalls, true),
			}
			if sig := decodeGeminiSig(m.ReasoningSig); len(sig) > 0 {
				msg.Extra = map[string]any{geminiThoughtSigKey: sig}
				for i := range msg.ToolCalls {
					msg.ToolCalls[i].Extra = map[string]any{geminiThoughtSigKey: sig}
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
			if msg.Content == "" && len(msg.UserInputMultiContent) == 0 {
				continue
			}
			msgs = append(msgs, msg)
		}
	}
	return msgs
}

// decodeGeminiSig 把 ReasoningSig 还原为 signature 原始字节。
// 本驱动输出的 ReasoningSig 是 base64（与 wire 上的 thoughtSignature 一致），
// 旧直连实现存的也是 wire 原样字符串，故统一按 base64 解码；
// 解码失败时退回字符串字节，保证不丢数据。
func decodeGeminiSig(sig string) []byte {
	if sig == "" {
		return nil
	}
	if decoded, err := base64.StdEncoding.DecodeString(sig); err == nil && len(decoded) > 0 {
		return decoded
	}
	return []byte(sig)
}

// extractGeminiSig 从 chunk 的各处 Extra 收集 thought signature 并编码为
// base64 存入 ReasoningSig。组件的存放位置：functionCall part 的签名在
// ToolCall.Extra，文本等输出 part 的签名在 AssistantGenMultiContent[i].Extra，
// 无输出 part 时在消息 Extra。同一 chunk 多处同值只取一份。
func extractGeminiSig(msg *schema.Message) string {
	if msg == nil {
		return ""
	}
	seen := make(map[string]bool)
	var sigs []string
	collect := func(extra map[string]any) {
		sig, ok := egemini.GetThoughtSignatureFromExtra(extra)
		if !ok || len(sig) == 0 {
			return
		}
		encoded := base64.StdEncoding.EncodeToString(sig)
		if !seen[encoded] {
			seen[encoded] = true
			sigs = append(sigs, encoded)
		}
	}
	for i := range msg.ToolCalls {
		collect(msg.ToolCalls[i].Extra)
	}
	for i := range msg.AssistantGenMultiContent {
		collect(msg.AssistantGenMultiContent[i].Extra)
	}
	collect(msg.Extra)
	return strings.Join(sigs, "")
}

// geminiUsage 还原旧 Usage 口径：CompletionTokens 只含 candidatesTokenCount。
// Eino 组件把 thoughtsTokenCount 也计入 Completion，下游按旧口径调校，故扣除。
func geminiUsage(u *schema.TokenUsage) Usage {
	out := defaultUsage(u)
	out.CompletionTokens = u.CompletionTokens - u.CompletionTokensDetails.ReasoningTokens
	if out.CompletionTokens < 0 {
		out.CompletionTokens = 0
	}
	return out
}

// mapError 把 genai SDK 错误映射为统一 APIError；非 API 错误原样返回。
// 注意：Gemini 的 HTTP 错误经流迭代器在 Recv 时才暴露（旧实现 Stream 时返回），
// CollectStream/agent 两条路径都已处理 Next 错误。
func (p *GeminiProvider) mapError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr genai.APIError
	if errors.As(err, &apiErr) && apiErr.Code > 0 {
		return classifyHTTPStatus("gemini", apiErr.Code, apiErr.Status, apiErr.Message)
	}
	var apiErrPtr *genai.APIError
	if errors.As(err, &apiErrPtr) && apiErrPtr.Code > 0 {
		return classifyHTTPStatus("gemini", apiErrPtr.Code, apiErrPtr.Status, apiErrPtr.Message)
	}
	return err
}

// Embed 保留直连 HTTP：eino-ext 无现成 embedding 组件，直连可保持
// 逐条 embedContent 的端点与错误形状不变。
func (p *GeminiProvider) Embed(ctx context.Context, req *EmbedRequest) (*EmbedResponse, error) {
	modelName := req.Model
	if modelName == "" {
		modelName = "text-embedding-004"
	}
	out := &EmbedResponse{Embeddings: make([][]float32, 0, len(req.Texts))}
	for _, txt := range req.Texts {
		body, err := json.Marshal(map[string]any{
			"model": "models/" + modelName,
			"content": map[string]any{
				"parts": []map[string]any{{"text": txt}},
			},
		})
		if err != nil {
			return nil, err
		}
		url := fmt.Sprintf("%s/models/%s:embedContent", p.baseURL, modelName)
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if p.apiKey != "" {
			httpReq.Header.Set("x-goog-api-key", p.apiKey)
		}
		resp, err := p.client.Do(httpReq)
		if err != nil {
			return nil, err
		}
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, parseGeminiError(resp.StatusCode, raw)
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

func parseGeminiError(status int, raw []byte) error {
	var parsed struct {
		Error struct {
			Status  string `json:"status"`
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
	return classifyHTTPStatus("gemini", status, parsed.Error.Status, msg)
}
