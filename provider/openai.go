package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/flint-way/core/types"
)

// OpenAIConfig 配置 OpenAI 原生 HTTP/SSE 驱动。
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

// NewOpenAI 创建 OpenAI 原生驱动。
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
	return &OpenAIProvider{
		name:    name,
		baseURL: base,
		apiKey:  cfg.APIKey,
		client:  cli,
	}
}

func (p *OpenAIProvider) Name() string { return p.name }

func (p *OpenAIProvider) endpoint(path string) string {
	if strings.HasSuffix(p.baseURL, "/chat/completions") && path == "/chat/completions" {
		return p.baseURL
	}
	return p.baseURL + path
}

func (p *OpenAIProvider) Complete(ctx context.Context, req *Request) (*Response, error) {
	st, err := p.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	return CollectStream(st)
}

func (p *OpenAIProvider) Stream(ctx context.Context, req *Request) (Stream, error) {
	payload := p.buildChatPayload(req, true)
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint("/chat/completions"), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
		return nil, parseOpenAIError(p.name, resp.StatusCode, raw)
	}
	return &openAIStream{
		body:    resp.Body,
		scanner: newSSEScanner(resp.Body),
	}, nil
}

func (p *OpenAIProvider) Embed(ctx context.Context, req *EmbedRequest) (*EmbedResponse, error) {
	model := req.Model
	if model == "" {
		model = "text-embedding-3-small"
	}
	body, err := json.Marshal(map[string]any{
		"model": model,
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

func (p *OpenAIProvider) buildChatPayload(req *Request, stream bool) map[string]any {
	msgs := make([]map[string]any, 0, len(req.SystemBlocks)+len(req.Messages))
	if len(req.SystemBlocks) > 0 {
		var sb strings.Builder
		for i, blk := range req.SystemBlocks {
			if i > 0 {
				sb.WriteString("\n\n")
			}
			sb.WriteString(blk.Text)
		}
		if text := sb.String(); text != "" {
			msgs = append(msgs, map[string]any{
				"role":    "system",
				"content": text,
			})
		}
	}

	for _, m := range req.Messages {
		item := map[string]any{"role": m.Role}
		if m.ToolCallID != "" {
			item["tool_call_id"] = m.ToolCallID
		}
		if len(m.ToolCalls) > 0 {
			item["tool_calls"] = m.ToolCalls
		}
		if len(m.Attachments) > 0 {
			parts := make([]map[string]any, 0, len(m.Attachments)+1)
			if m.Message != "" {
				parts = append(parts, map[string]any{"type": "text", "text": m.Message})
			}
			for _, att := range m.Attachments {
				switch att.Kind {
				case types.AttachmentKindImage:
					url := att.URL
					if url == "" && att.Base64 != "" {
						mime := att.Mime
						if mime == "" {
							mime = "image/png"
						}
						url = "data:" + mime + ";base64," + att.Base64
					}
					if url != "" {
						parts = append(parts, map[string]any{
							"type":      "image_url",
							"image_url": map[string]any{"url": url},
						})
					}
				default:
					if att.Text != "" {
						parts = append(parts, map[string]any{"type": "text", "text": att.Text})
					}
				}
			}
			item["content"] = parts
		} else {
			item["content"] = m.Message
		}
		msgs = append(msgs, item)
	}

	payload := map[string]any{
		"model":    req.Model,
		"messages": msgs,
		"stream":   stream,
	}
	if stream {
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
			tools = append(tools, map[string]any{
				"type":     "function",
				"function": t,
			})
		}
		payload["tools"] = tools
	}
	if req.ResponseSchema != nil {
		payload["response_format"] = map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name":        req.ResponseSchema.Name,
				"description": req.ResponseSchema.Description,
				"schema":      req.ResponseSchema.Schema,
				"strict":      req.ResponseSchema.Strict,
			},
		}
	}
	return payload
}

type openAIStream struct {
	body    io.ReadCloser
	scanner *bufio.Scanner
	pending []*StreamEvent
	done    bool
}

func (s *openAIStream) Close() error {
	if s.body != nil {
		return s.body.Close()
	}
	return nil
}

func (s *openAIStream) Next() (*StreamEvent, error) {
	for {
		if len(s.pending) > 0 {
			ev := s.pending[0]
			s.pending = s.pending[1:]
			return ev, nil
		}
		if s.done {
			return nil, io.EOF
		}

		_, data, err := readSSEEvent(s.scanner)
		if err != nil {
			return nil, err
		}
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			s.done = true
			return &StreamEvent{Type: EventDone}, nil
		}

		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					Reasoning        string `json:"reasoning"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens        int `json:"prompt_tokens"`
				CompletionTokens    int `json:"completion_tokens"`
				TotalTokens         int `json:"total_tokens"`
				PromptTokensDetails *struct {
					CachedTokens int `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		if len(chunk.Choices) > 0 {
			d := chunk.Choices[0].Delta
			if r := d.ReasoningContent; r != "" {
				s.pending = append(s.pending, &StreamEvent{Type: EventReasoningDelta, Reasoning: r})
			} else if d.Reasoning != "" {
				s.pending = append(s.pending, &StreamEvent{Type: EventReasoningDelta, Reasoning: d.Reasoning})
			}
			if d.Content != "" {
				s.pending = append(s.pending, &StreamEvent{Type: EventTextDelta, Text: d.Content})
			}
			for _, tc := range d.ToolCalls {
				s.pending = append(s.pending, &StreamEvent{
					Type: EventToolCallDelta,
					ToolCall: &ToolCallDelta{
						Index:     tc.Index,
						ID:        tc.ID,
						Name:      tc.Function.Name,
						Arguments: tc.Function.Arguments,
					},
				})
			}
		}
		if chunk.Usage != nil {
			u := &Usage{
				PromptTokens:     chunk.Usage.PromptTokens,
				CompletionTokens: chunk.Usage.CompletionTokens,
				TotalTokens:      chunk.Usage.TotalTokens,
			}
			if chunk.Usage.PromptTokensDetails != nil {
				u.CachedTokens = chunk.Usage.PromptTokensDetails.CachedTokens
			}
			s.pending = append(s.pending, &StreamEvent{Type: EventUsage, Usage: u})
		}
	}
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

var _ = errors.Is
