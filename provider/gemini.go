package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/flint-way/core/types"
)

// GeminiConfig 配置 Google Gemini 原生 REST/SSE 驱动。
type GeminiConfig struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
}

// GeminiProvider 实现 Google Gemini generateContent / streamGenerateContent / embedContent 协议。
type GeminiProvider struct {
	baseURL string
	apiKey  string
	client  *http.Client
}

// NewGemini 创建 Gemini 原生驱动。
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
	payload := p.buildPayload(req)
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("%s/models/%s:streamGenerateContent?alt=sse", p.baseURL, req.Model)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if p.apiKey != "" {
		httpReq.Header.Set("x-goog-api-key", p.apiKey)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
		return nil, parseGeminiError(resp.StatusCode, raw)
	}
	return &geminiStream{
		body:    resp.Body,
		scanner: newSSEScanner(resp.Body),
	}, nil
}

func (p *GeminiProvider) Embed(ctx context.Context, req *EmbedRequest) (*EmbedResponse, error) {
	model := req.Model
	if model == "" {
		model = "text-embedding-004"
	}
	out := &EmbedResponse{Embeddings: make([][]float32, 0, len(req.Texts))}
	for _, txt := range req.Texts {
		body, err := json.Marshal(map[string]any{
			"model": "models/" + model,
			"content": map[string]any{
				"parts": []map[string]any{{"text": txt}},
			},
		})
		if err != nil {
			return nil, err
		}
		url := fmt.Sprintf("%s/models/%s:embedContent", p.baseURL, model)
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

	contents := make([]map[string]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		switch m.Role {
		case "system":
			continue
		case "assistant":
			var parts []map[string]any
			if m.Reasoning != "" {
				tp := map[string]any{
					"thought": true,
					"text":    m.Reasoning,
				}
				if m.ReasoningSig != "" {
					tp["thoughtSignature"] = m.ReasoningSig
				}
				parts = append(parts, tp)
			}
			if m.Message != "" {
				parts = append(parts, map[string]any{"text": m.Message})
			}
			for _, tc := range m.ToolCalls {
				var argsObj any = map[string]any{}
				if strings.TrimSpace(tc.Function.Arguments) != "" {
					_ = json.Unmarshal([]byte(tc.Function.Arguments), &argsObj)
				}
				fc := map[string]any{
					"functionCall": map[string]any{
						"name": tc.Function.Name,
						"args": argsObj,
					},
				}
				if m.ReasoningSig != "" {
					fc["thoughtSignature"] = m.ReasoningSig
				}
				parts = append(parts, fc)
			}
			if len(parts) > 0 {
				contents = append(contents, map[string]any{"role": "model", "parts": parts})
			}
		case "tool":
			var respObj any = map[string]any{"result": m.Message}
			var parsedMap map[string]any
			if json.Unmarshal([]byte(m.Message), &parsedMap) == nil {
				respObj = parsedMap
			}
			fnName := m.ToolCallID
			if fnName == "" {
				fnName = "tool"
			}
			part := map[string]any{
				"functionResponse": map[string]any{
					"name":     fnName,
					"response": respObj,
				},
			}
			if len(contents) > 0 && contents[len(contents)-1]["role"] == "user" {
				if arr, ok := contents[len(contents)-1]["parts"].([]map[string]any); ok {
					contents[len(contents)-1]["parts"] = append(arr, part)
					continue
				}
			}
			contents = append(contents, map[string]any{"role": "user", "parts": []map[string]any{part}})
		default: // user
			var parts []map[string]any
			if m.Message != "" {
				parts = append(parts, map[string]any{"text": m.Message})
			}
			for _, att := range m.Attachments {
				if att.Kind == types.AttachmentKindImage && att.Base64 != "" {
					mime := att.Mime
					if mime == "" {
						mime = "image/png"
					}
					parts = append(parts, map[string]any{
						"inlineData": map[string]any{
							"mimeType": mime,
							"data":     att.Base64,
						},
					})
				} else if att.Text != "" {
					parts = append(parts, map[string]any{"text": att.Text})
				}
			}
			if len(parts) > 0 {
				contents = append(contents, map[string]any{"role": "user", "parts": parts})
			}
		}
	}
	payload["contents"] = contents

	if len(req.Tools) > 0 {
		decls := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			decls = append(decls, map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.Parameters,
			})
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
	if req.ResponseSchema != nil {
		genCfg["responseMimeType"] = "application/json"
		genCfg["responseSchema"] = req.ResponseSchema.Schema
	}
	if len(genCfg) > 0 {
		payload["generationConfig"] = genCfg
	}
	return payload
}

type geminiStream struct {
	body      io.ReadCloser
	scanner   *bufio.Scanner
	toolCount int
	pending   []*StreamEvent
	done      bool
}

func (s *geminiStream) Close() error {
	if s.body != nil {
		return s.body.Close()
	}
	return nil
}

func (s *geminiStream) Next() (*StreamEvent, error) {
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
			if err == io.EOF {
				s.done = true
				return &StreamEvent{Type: EventDone}, nil
			}
			return nil, err
		}
		if data == "" {
			continue
		}

		var chunk struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text             string `json:"text"`
						Thought          bool   `json:"thought"`
						ThoughtSignature string `json:"thoughtSignature"`
						FunctionCall     *struct {
							Name string         `json:"name"`
							Args map[string]any `json:"args"`
						} `json:"functionCall"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
			UsageMetadata *struct {
				PromptTokenCount        int `json:"promptTokenCount"`
				CandidatesTokenCount    int `json:"candidatesTokenCount"`
				TotalTokenCount         int `json:"totalTokenCount"`
				CachedContentTokenCount int `json:"cachedContentTokenCount"`
			} `json:"usageMetadata"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		if len(chunk.Candidates) > 0 {
			for _, part := range chunk.Candidates[0].Content.Parts {
				if part.ThoughtSignature != "" {
					s.pending = append(s.pending, &StreamEvent{Type: EventReasoningSig, ReasoningSig: part.ThoughtSignature})
				}
				if part.Thought && part.Text != "" {
					s.pending = append(s.pending, &StreamEvent{Type: EventReasoningDelta, Reasoning: part.Text})
				} else if part.Text != "" {
					s.pending = append(s.pending, &StreamEvent{Type: EventTextDelta, Text: part.Text})
				}
				if part.FunctionCall != nil {
					argsBytes, _ := json.Marshal(part.FunctionCall.Args)
					idx := s.toolCount
					s.toolCount++
					s.pending = append(s.pending, &StreamEvent{
						Type: EventToolCallDelta,
						ToolCall: &ToolCallDelta{
							Index:     idx,
							ID:        fmt.Sprintf("call_gemini_%d", idx),
							Name:      part.FunctionCall.Name,
							Arguments: string(argsBytes),
						},
					})
				}
			}
		}
		if chunk.UsageMetadata != nil {
			um := chunk.UsageMetadata
			s.pending = append(s.pending, &StreamEvent{
				Type: EventUsage,
				Usage: &Usage{
					PromptTokens:     um.PromptTokenCount,
					CompletionTokens: um.CandidatesTokenCount,
					TotalTokens:      um.TotalTokenCount,
					CachedTokens:     um.CachedContentTokenCount,
				},
			})
		}
	}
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
