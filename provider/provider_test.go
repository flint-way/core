package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flint-way/core/tool"
	"github.com/flint-way/core/types"
)

func TestOpenAIStreamSchemaAndEmbed(t *testing.T) {
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &captured)
			if captured["stream"] != true {
				// Complete 走非流式 Generate，返回完整 JSON（与真实 API 一致）。
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"hello world","reasoning_content":"step1 ","tool_calls":[{"id":"c1","type":"function","function":{"name":"echo","arguments":"{\"x\":1}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":4}}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"reasoning_content":"step1 "}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"hello ","tool_calls":[{"index":0,"id":"c1","function":{"name":"echo","arguments":"{\"x\":"}}]}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"world","tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":4}}}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
		case "/embeddings":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"embedding":[0.1,0.2,0.3]}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, APIKey: "sk-test"})
	resp, err := p.Complete(context.Background(), &Request{
		Model:        "gpt-5",
		SystemBlocks: []SystemBlock{{Text: "sys", CacheControl: "ephemeral"}},
		Messages:     []types.Message{{Role: "user", Message: "hi"}},
		Tools:        []tool.ToolDefinition{{Name: "echo", Description: "echo"}},
		Thinking:     &ThinkingConfig{Enabled: true, Effort: "high"},
		ResponseSchema: &JSONSchema{
			Name:   "out",
			Strict: true,
			Schema: map[string]any{"type": "object"},
		},
	})
	if err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
	if resp.Message.Message != "hello world" || resp.Message.Reasoning != "step1 " {
		t.Fatalf("unexpected message: %+v", resp.Message)
	}
	if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].Function.Arguments != `{"x":1}` {
		t.Fatalf("unexpected tool calls: %+v", resp.Message.ToolCalls)
	}
	if resp.Usage.CachedTokens != 4 || resp.Usage.TotalTokens != 15 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
	if captured["reasoning_effort"] != "high" || captured["response_format"] == nil {
		t.Fatalf("missing reasoning_effort or response_format in payload: %v", captured)
	}

	emb, err := p.Embed(context.Background(), &EmbedRequest{Texts: []string{"abc"}})
	if err != nil || len(emb.Embeddings) != 1 || len(emb.Embeddings[0]) != 3 {
		t.Fatalf("Embed failed: %+v, err=%v", emb, err)
	}
}

func TestAnthropicStreamThinkingSigAndCache(t *testing.T) {
	var captured map[string]any
	var gotKey, gotPath, gotVersion string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("x-api-key")
		gotPath = r.URL.Path
		gotVersion = r.Header.Get("anthropic-version")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &captured)

		w.Header().Set("Content-Type", "text/event-stream")
		// 每帧 data 内带 type 字段，与真实 Anthropic API 一致。
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":20,\"cache_read_input_tokens\":12,\"cache_creation_input_tokens\":8}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"ponder\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig_abc\"}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"done\"}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_1\",\"name\":\"read\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"p\\\":\\\"a\\\"}\"}}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":9}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	p := NewAnthropic(AnthropicConfig{BaseURL: srv.URL, APIKey: "ant-key"})
	resp, err := p.Complete(context.Background(), &Request{
		Model:        "claude-sonnet-4",
		SystemBlocks: []SystemBlock{{Text: "base sys", CacheControl: "ephemeral"}},
		Messages:     []types.Message{{Role: "user", Message: "check"}},
		Thinking:     &ThinkingConfig{Enabled: true, BudgetTokens: 2048},
		ResponseSchema: &JSONSchema{
			Name:   "res",
			Schema: map[string]any{"type": "object"},
		},
	})
	if err != nil {
		t.Fatalf("Anthropic Complete failed: %v", err)
	}
	if gotKey != "ant-key" {
		t.Fatalf("expected x-api-key ant-key, got %q", gotKey)
	}
	if gotPath != "/v1/messages" || gotVersion != "2023-06-01" {
		t.Fatalf("unexpected path/version: %s %s", gotPath, gotVersion)
	}
	if resp.Message.Reasoning != "ponder" || resp.Message.ReasoningSig != "sig_abc" || resp.Message.Message != "done" {
		t.Fatalf("unexpected anthropic message: %+v", resp.Message)
	}
	if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].ID != "tu_1" ||
		resp.Message.ToolCalls[0].Function.Name != "read" ||
		resp.Message.ToolCalls[0].Function.Arguments != `{"p":"a"}` {
		t.Fatalf("unexpected anthropic tool calls: %+v", resp.Message.ToolCalls)
	}
	// Usage 口径：Prompt 只含 input_tokens，Total = Prompt + Completion。
	if resp.Usage.PromptTokens != 20 || resp.Usage.CachedTokens != 12 ||
		resp.Usage.CacheCreationTokens != 8 || resp.Usage.CompletionTokens != 9 ||
		resp.Usage.TotalTokens != 29 {
		t.Fatalf("unexpected anthropic usage: %+v", resp.Usage)
	}
	thinking, _ := captured["thinking"].(map[string]any)
	if thinking["type"] != "enabled" || thinking["budget_tokens"] != float64(2048) {
		t.Fatalf("unexpected thinking in payload: %v", captured["thinking"])
	}
	outputCfg, _ := captured["output_config"].(map[string]any)
	format, _ := outputCfg["format"].(map[string]any)
	if format["type"] != "json_schema" || format["schema"] == nil {
		t.Fatalf("unexpected output_config in payload: %v", captured["output_config"])
	}
	// SystemBlocks 的 CacheControl 必须落成 cache_control 断点。
	system, _ := captured["system"].([]any)
	if len(system) != 1 {
		t.Fatalf("unexpected system blocks: %v", captured["system"])
	}
	sysBlk, _ := system[0].(map[string]any)
	cacheCtrl, _ := sysBlk["cache_control"].(map[string]any)
	if sysBlk["text"] != "base sys" || cacheCtrl["type"] != "ephemeral" {
		t.Fatalf("missing cache_control breakpoint: %v", sysBlk)
	}
}

func TestGeminiStreamAndEmbed(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if strings.HasSuffix(r.URL.Path, ":embedContent") {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"embedding":{"values":[0.5,0.6]}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		// thoughtSignature 挂在 functionCall part 上，与真实 Gemini API 一致。
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"thought\":true,\"text\":\"hmm\"},{\"text\":\"ans\"},{\"functionCall\":{\"name\":\"lookup\",\"args\":{\"q\":\"go\"}},\"thoughtSignature\":\"gsig\"}]}}],\"usageMetadata\":{\"promptTokenCount\":7,\"candidatesTokenCount\":3,\"totalTokenCount\":10,\"cachedContentTokenCount\":2}}\n\n")
	}))
	defer srv.Close()

	p := NewGemini(GeminiConfig{BaseURL: srv.URL, APIKey: "gem-key"})
	resp, err := p.Complete(context.Background(), &Request{
		Model:        "gemini-2.5-pro",
		SystemBlocks: []SystemBlock{{Text: "sys"}},
		Messages:     []types.Message{{Role: "user", Message: "hi"}},
		Thinking:     &ThinkingConfig{Enabled: true, BudgetTokens: 1024},
		ResponseSchema: &JSONSchema{
			Name:   "g",
			Schema: map[string]any{"type": "object"},
		},
	})
	if err != nil {
		t.Fatalf("Gemini Complete failed: %v", err)
	}
	if !strings.Contains(gotPath, "gemini-2.5-pro:streamGenerateContent") {
		t.Fatalf("unexpected path: %s", gotPath)
	}
	if resp.Message.Reasoning != "hmm" || resp.Message.ReasoningSig != "gsig" || resp.Message.Message != "ans" {
		t.Fatalf("unexpected gemini message: %+v", resp.Message)
	}
	if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].Function.Name != "lookup" {
		t.Fatalf("unexpected gemini tool call: %+v", resp.Message.ToolCalls)
	}
	if resp.Usage.CachedTokens != 2 || resp.Usage.TotalTokens != 10 {
		t.Fatalf("unexpected gemini usage: %+v", resp.Usage)
	}

	emb, err := p.Embed(context.Background(), &EmbedRequest{Texts: []string{"hi"}})
	if err != nil || len(emb.Embeddings) != 1 || len(emb.Embeddings[0]) != 2 {
		t.Fatalf("Gemini Embed failed: %+v, err=%v", emb, err)
	}
}

func TestRegistryResolveAndAPIError(t *testing.T) {
	reg := NewRegistry()
	oai := NewOpenAI(OpenAIConfig{BaseURL: "http://127.0.0.1:1"})
	ant := NewAnthropic(AnthropicConfig{BaseURL: "http://127.0.0.1:1"})
	gem := NewGemini(GeminiConfig{BaseURL: "http://127.0.0.1:1"})
	reg.Register(oai)
	reg.Register(ant)
	reg.Register(gem)

	p, m, err := reg.Resolve("claude-sonnet-4")
	if err != nil || p.Name() != "anthropic" || m != "claude-sonnet-4" {
		t.Fatalf("resolve claude failed: p=%v m=%s err=%v", p, m, err)
	}
	p, m, err = reg.Resolve("openai/gpt-5")
	if err != nil || p.Name() != "openai" || m != "gpt-5" {
		t.Fatalf("resolve prefix failed: p=%v m=%s err=%v", p, m, err)
	}
	p, m, err = reg.Resolve("gemini-2.5-flash")
	if err != nil || p.Name() != "gemini" || m != "gemini-2.5-flash" {
		t.Fatalf("resolve gemini failed: p=%v m=%s err=%v", p, m, err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"type":"rate_limit_error","message":"slow down"}}`)
	}))
	defer srv.Close()

	// 带一条 user 消息：适配器在发请求前校验 messages 非空，
	// 空请求到不了 mock 的 429。
	_, err = NewAnthropic(AnthropicConfig{BaseURL: srv.URL}).Complete(context.Background(), &Request{Model: "claude", Messages: []types.Message{{Role: "user", Message: "hi"}}})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || !apiErr.Retryable || !apiErr.Failover || apiErr.StatusCode != 429 {
		t.Fatalf("expected retryable/failover APIError, got %v", err)
	}
}
