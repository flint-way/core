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

const defaultAnthropicVersion = "2023-06-01"

// AnthropicConfig 配置 Anthropic 原生 Messages API 驱动。
type AnthropicConfig struct {
	BaseURL    string
	APIKey     string
	Version    string
	HTTPClient *http.Client
}

// AnthropicProvider 实现 Anthropic Messages API HTTP/SSE 协议。
type AnthropicProvider struct {
	baseURL string
	apiKey  string
	version string
	client  *http.Client
}

// NewAnthropic 创建 Anthropic 原生驱动。
func NewAnthropic(cfg AnthropicConfig) *AnthropicProvider {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = "https://api.anthropic.com"
	}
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
	payload := p.buildPayload(req, true)
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	endpoint := p.baseURL + "/v1/messages"
	if strings.HasSuffix(p.baseURL, "/v1") {
		endpoint = p.baseURL + "/messages"
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("anthropic-version", p.version)
	if p.apiKey != "" {
		httpReq.Header.Set("x-api-key", p.apiKey)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
		return nil, parseAnthropicError(resp.StatusCode, raw)
	}
	return &anthropicStream{
		body:    resp.Body,
		scanner: newSSEScanner(resp.Body),
		blocks:  make(map[int]anthropicBlockState),
	}, nil
}

func (p *AnthropicProvider) buildPayload(req *Request, stream bool) map[string]any {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 8192
	}
	payload := map[string]any{
		"model":      req.Model,
		"max_tokens": maxTokens,
		"stream":     stream,
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.Thinking != nil && req.Thinking.Enabled {
		budget := req.Thinking.BudgetTokens
		if budget <= 0 {
			budget = 4096
		}
		payload["thinking"] = map[string]any{
			"type":          "enabled",
			"budget_tokens": budget,
		}
	}

	if len(req.SystemBlocks) > 0 {
		sys := make([]map[string]any, 0, len(req.SystemBlocks))
		for _, blk := range req.SystemBlocks {
			if blk.Text == "" {
				continue
			}
			item := map[string]any{
				"type": "text",
				"text": blk.Text,
			}
			if blk.CacheControl != "" {
				item["cache_control"] = map[string]any{"type": blk.CacheControl}
			}
			sys = append(sys, item)
		}
		if len(sys) > 0 {
			payload["system"] = sys
		}
	}

	msgs := make([]map[string]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		switch m.Role {
		case "system":
			continue
		case "tool":
			// Anthropic 要求 tool_result 放在 role="user" 的 content 数组内
			block := map[string]any{
				"type":        "tool_result",
				"tool_use_id": m.ToolCallID,
				"content":     m.Message,
			}
			if len(msgs) > 0 && msgs[len(msgs)-1]["role"] == "user" {
				if arr, ok := msgs[len(msgs)-1]["content"].([]map[string]any); ok {
					msgs[len(msgs)-1]["content"] = append(arr, block)
					continue
				}
			}
			msgs = append(msgs, map[string]any{
				"role":    "user",
				"content": []map[string]any{block},
			})
		case "assistant":
			var blocks []map[string]any
			if m.Reasoning != "" && m.ReasoningSig != "" {
				blocks = append(blocks, map[string]any{
					"type":      "thinking",
					"thinking":  m.Reasoning,
					"signature": m.ReasoningSig,
				})
			}
			if m.Message != "" {
				blocks = append(blocks, map[string]any{
					"type": "text",
					"text": m.Message,
				})
			}
			for _, tc := range m.ToolCalls {
				var inputObj any = map[string]any{}
				if strings.TrimSpace(tc.Function.Arguments) != "" {
					_ = json.Unmarshal([]byte(tc.Function.Arguments), &inputObj)
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    tc.ID,
					"name":  tc.Function.Name,
					"input": inputObj,
				})
			}
			if len(blocks) == 0 {
				blocks = append(blocks, map[string]any{"type": "text", "text": ""})
			}
			msgs = append(msgs, map[string]any{
				"role":    "assistant",
				"content": blocks,
			})
		default: // user
			var blocks []map[string]any
			if m.Message != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": m.Message})
			}
			for _, att := range m.Attachments {
				if att.Kind == types.AttachmentKindImage && att.Base64 != "" {
					mime := att.Mime
					if mime == "" {
						mime = "image/png"
					}
					blocks = append(blocks, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": mime,
							"data":       att.Base64,
						},
					})
				} else if att.Text != "" {
					blocks = append(blocks, map[string]any{"type": "text", "text": att.Text})
				}
			}
			if len(blocks) == 0 {
				blocks = append(blocks, map[string]any{"type": "text", "text": ""})
			}
			msgs = append(msgs, map[string]any{
				"role":    "user",
				"content": blocks,
			})
		}
	}
	payload["messages"] = msgs

	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.Parameters
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			tools = append(tools, map[string]any{
				"name":         t.Name,
				"description":  t.Description,
				"input_schema": schema,
			})
		}
		payload["tools"] = tools
	}
	if req.ResponseSchema != nil {
		payload["output_config"] = map[string]any{
			"format": map[string]any{
				"type":   "json_schema",
				"schema": req.ResponseSchema.Schema,
			},
		}
	}
	return payload
}

type anthropicBlockState struct {
	kind      string
	toolIndex int
}

type anthropicStream struct {
	body      io.ReadCloser
	scanner   *bufio.Scanner
	blocks    map[int]anthropicBlockState
	toolCount int
	usage     Usage
	pending   []*StreamEvent
	done      bool
}

func (s *anthropicStream) Close() error {
	if s.body != nil {
		return s.body.Close()
	}
	return nil
}

func (s *anthropicStream) Next() (*StreamEvent, error) {
	for {
		if len(s.pending) > 0 {
			ev := s.pending[0]
			s.pending = s.pending[1:]
			return ev, nil
		}
		if s.done {
			return nil, io.EOF
		}

		evName, data, err := readSSEEvent(s.scanner)
		if err != nil {
			return nil, err
		}
		if data == "" {
			continue
		}

		switch evName {
		case "message_start":
			var msg struct {
				Message struct {
					Usage *struct {
						InputTokens              int `json:"input_tokens"`
						CacheReadInputTokens     int `json:"cache_read_input_tokens"`
						CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
					} `json:"usage"`
				} `json:"message"`
			}
			if json.Unmarshal([]byte(data), &msg) == nil && msg.Message.Usage != nil {
				u := msg.Message.Usage
				s.usage.PromptTokens = u.InputTokens
				s.usage.CachedTokens = u.CacheReadInputTokens
				s.usage.CacheCreationTokens = u.CacheCreationInputTokens
			}

		case "content_block_start":
			var blk struct {
				Index        int `json:"index"`
				ContentBlock struct {
					Type string `json:"type"`
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"content_block"`
			}
			if json.Unmarshal([]byte(data), &blk) == nil {
				state := anthropicBlockState{kind: blk.ContentBlock.Type}
				if blk.ContentBlock.Type == "tool_use" {
					state.toolIndex = s.toolCount
					s.toolCount++
					s.pending = append(s.pending, &StreamEvent{
						Type: EventToolCallDelta,
						ToolCall: &ToolCallDelta{
							Index: state.toolIndex,
							ID:    blk.ContentBlock.ID,
							Name:  blk.ContentBlock.Name,
						},
					})
				}
				s.blocks[blk.Index] = state
			}

		case "content_block_delta":
			var d struct {
				Index int `json:"index"`
				Delta struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					Thinking    string `json:"thinking"`
					Signature   string `json:"signature"`
					PartialJSON string `json:"partial_json"`
				} `json:"delta"`
			}
			if json.Unmarshal([]byte(data), &d) == nil {
				switch d.Delta.Type {
				case "text_delta":
					if d.Delta.Text != "" {
						s.pending = append(s.pending, &StreamEvent{Type: EventTextDelta, Text: d.Delta.Text})
					}
				case "thinking_delta":
					if d.Delta.Thinking != "" {
						s.pending = append(s.pending, &StreamEvent{Type: EventReasoningDelta, Reasoning: d.Delta.Thinking})
					}
				case "signature_delta":
					if d.Delta.Signature != "" {
						s.pending = append(s.pending, &StreamEvent{Type: EventReasoningSig, ReasoningSig: d.Delta.Signature})
					}
				case "input_json_delta":
					if state, ok := s.blocks[d.Index]; ok && state.kind == "tool_use" {
						s.pending = append(s.pending, &StreamEvent{
							Type: EventToolCallDelta,
							ToolCall: &ToolCallDelta{
								Index:     state.toolIndex,
								Arguments: d.Delta.PartialJSON,
							},
						})
					}
				}
			}

		case "message_delta":
			var md struct {
				Usage *struct {
					OutputTokens int `json:"output_tokens"`
				} `json:"usage"`
			}
			if json.Unmarshal([]byte(data), &md) == nil && md.Usage != nil {
				s.usage.CompletionTokens = md.Usage.OutputTokens
				s.usage.TotalTokens = s.usage.PromptTokens + s.usage.CompletionTokens
				uCopy := s.usage
				s.pending = append(s.pending, &StreamEvent{Type: EventUsage, Usage: &uCopy})
			}

		case "message_stop":
			s.done = true
			return &StreamEvent{Type: EventDone}, nil

		case "error":
			var er struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.Unmarshal([]byte(data), &er)
			return nil, classifyHTTPStatus("anthropic", http.StatusBadGateway, er.Error.Type, er.Error.Message)
		}
	}
}

func parseAnthropicError(status int, raw []byte) error {
	var parsed struct {
		Error struct {
			Type    string `json:"type"`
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
	return classifyHTTPStatus("anthropic", status, parsed.Error.Type, msg)
}
