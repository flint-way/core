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

// dig 按路径从解码后的 JSON 里取值，路径元素为 string（map 键）或 int（下标）。
func dig(t *testing.T, v any, path ...any) any {
	t.Helper()
	for _, p := range path {
		switch p := p.(type) {
		case string:
			m, ok := v.(map[string]any)
			if !ok {
				t.Fatalf("dig %v: %T is not an object", path, v)
			}
			v = m[p]
		case int:
			arr, ok := v.([]any)
			if !ok || p >= len(arr) {
				t.Fatalf("dig %v: index %d out of range in %v", path, p, v)
			}
			v = arr[p]
		}
	}
	return v
}

// TestAnthropicThinkingSignatureRoundTrip 验证 signature_delta 分帧累积、
// tool_use 参数增量拼装，以及下一轮回放时 thinking block 带 signature
// 还原、连续 tool_result 合并、图片附件与工具 schema 的线格式。
func TestAnthropicThinkingSignatureRoundTrip(t *testing.T) {
	var requests []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var captured map[string]any
		_ = json.Unmarshal(raw, &captured)
		requests = append(requests, captured)

		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":30,\"cache_read_input_tokens\":10,\"cache_creation_input_tokens\":5}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"plan \"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"it\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig_part1_\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"part2\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_9\",\"name\":\"grep\",\"input\":{}}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"q\\\":\\\"sig\\\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\",\\\"n\\\":2}\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":11}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	// BaseURL 带 /v1 后缀也要能用。
	p := NewAnthropic(AnthropicConfig{BaseURL: srv.URL + "/v1", APIKey: "k"})
	temp := 0.5
	resp, err := p.Complete(context.Background(), &Request{
		Model:       "claude-sonnet-4",
		Messages:    []types.Message{{Role: "user", Message: "find it"}},
		Temperature: &temp,
		Tools: []tool.ToolDefinition{
			{Name: "grep", Description: "search", Parameters: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{"q": map[string]any{"type": "string"}},
				"required":             []any{"q"},
				"additionalProperties": false,
			}},
			{Name: "noop", Description: "no params"},
		},
	})
	if err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
	if resp.Message.Reasoning != "plan it" || resp.Message.ReasoningSig != "sig_part1_part2" {
		t.Fatalf("thinking/signature not assembled: %+v", resp.Message)
	}
	if len(resp.Message.ToolCalls) != 1 ||
		resp.Message.ToolCalls[0].Function.Arguments != `{"q":"sig","n":2}` {
		t.Fatalf("tool arguments not assembled: %+v", resp.Message.ToolCalls)
	}
	if resp.Usage != (Usage{PromptTokens: 30, CompletionTokens: 11, TotalTokens: 41, CachedTokens: 10, CacheCreationTokens: 5}) {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
	// 工具 schema 原样透传（含 additionalProperties）；无参数工具补 type:object。
	if got := dig(t, requests[0], "tools", 0, "input_schema", "additionalProperties"); got != false {
		t.Fatalf("input_schema keyword dropped: %v", requests[0]["tools"])
	}
	if got := dig(t, requests[0], "tools", 1, "input_schema", "type"); got != "object" {
		t.Fatalf("nil parameters should become type:object schema: %v", requests[0]["tools"])
	}
	if requests[0]["temperature"] != 0.5 || requests[0]["stream"] != true {
		t.Fatalf("unexpected request head: %v", requests[0])
	}

	// 第二轮：回放 assistant（thinking+signature+tool_use）、两条连续
	// tool 结果、带图片附件的 user 消息，断言请求体线格式。
	_, err = p.Complete(context.Background(), &Request{
		Model: "claude-sonnet-4",
		Messages: []types.Message{
			{Role: "user", Message: "find it"},
			{
				Role:         "assistant",
				Reasoning:    resp.Message.Reasoning,
				ReasoningSig: resp.Message.ReasoningSig,
				ToolCalls:    resp.Message.ToolCalls,
			},
			{Role: "tool", ToolCallID: "tu_9", Message: "hit"},
			{Role: "tool", ToolCallID: "tu_10", Message: "miss"},
			{Role: "user", Message: "see", Attachments: []types.Attachment{
				{Kind: types.AttachmentKindImage, URL: "https://example.com/a.png"},
				{Kind: types.AttachmentKindImage, Mime: "image/jpeg", Base64: "data:image/jpeg;base64,QUJD"},
			}},
		},
	})
	if err != nil {
		t.Fatalf("second Complete failed: %v", err)
	}
	msgs, _ := requests[1]["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("tool results should merge into one user message, got %d messages: %v", len(msgs), msgs)
	}
	assistant := msgs[1]
	if got := dig(t, assistant, "content", 0, "type"); got != "thinking" {
		t.Fatalf("first assistant block should be thinking: %v", assistant)
	}
	if got := dig(t, assistant, "content", 0, "thinking"); got != "plan it" {
		t.Fatalf("thinking text not replayed: %v", assistant)
	}
	if got := dig(t, assistant, "content", 0, "signature"); got != "sig_part1_part2" {
		t.Fatalf("signature not replayed: %v", assistant)
	}
	if got := dig(t, assistant, "content", 1, "type"); got != "tool_use" {
		t.Fatalf("second assistant block should be tool_use: %v", assistant)
	}
	if got := dig(t, assistant, "content", 1, "input", "q"); got != "sig" {
		t.Fatalf("tool_use input not restored as object: %v", assistant)
	}
	toolMsg := msgs[2]
	if dig(t, toolMsg, "role") != "user" ||
		dig(t, toolMsg, "content", 0, "type") != "tool_result" ||
		dig(t, toolMsg, "content", 0, "tool_use_id") != "tu_9" ||
		dig(t, toolMsg, "content", 1, "tool_use_id") != "tu_10" {
		t.Fatalf("tool_result merge wrong: %v", toolMsg)
	}
	userMsg := msgs[3]
	if got := dig(t, userMsg, "content", 1, "source", "type"); got != "url" {
		t.Fatalf("url image source wrong: %v", userMsg)
	}
	if got := dig(t, userMsg, "content", 2, "source", "type"); got != "base64" {
		t.Fatalf("base64 image source wrong: %v", userMsg)
	}
	if got := dig(t, userMsg, "content", 2, "source", "data"); got != "QUJD" {
		t.Fatalf("data URL prefix not stripped: %v", userMsg)
	}
	if got := dig(t, userMsg, "content", 2, "source", "media_type"); got != "image/jpeg" {
		t.Fatalf("media_type wrong: %v", userMsg)
	}
}

// TestAnthropicErrorClassification 覆盖错误分类语义与密钥脱敏。
func TestAnthropicErrorClassification(t *testing.T) {
	cases := []struct {
		status    int
		errType   string
		retryable bool
		failover  bool
	}{
		{400, "invalid_request_error", false, false},
		{401, "authentication_error", false, false},
		{402, "billing_error", false, true},
		{404, "not_found_error", false, true},
		{429, "rate_limit_error", true, true},
		{500, "api_error", true, true},
		{529, "overloaded_error", true, true},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			// 服务端回显密钥时必须脱敏。
			fmt.Fprintf(w, `{"type":"error","error":{"type":%q,"message":"boom for key ant-secret"}}`, tc.errType)
		}))
		p := NewAnthropic(AnthropicConfig{BaseURL: srv.URL, APIKey: "ant-secret"})
		_, err := p.Complete(context.Background(), &Request{
			Model:    "claude",
			Messages: []types.Message{{Role: "user", Message: "hi"}},
		})
		srv.Close()
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("status %d: expected APIError, got %v", tc.status, err)
		}
		if apiErr.StatusCode != tc.status || apiErr.Code != tc.errType ||
			apiErr.Retryable != tc.retryable || apiErr.Failover != tc.failover {
			t.Fatalf("status %d: unexpected classification %+v", tc.status, apiErr)
		}
		if strings.Contains(apiErr.Message, "ant-secret") {
			t.Fatalf("status %d: api key leaked in error message: %q", tc.status, apiErr.Message)
		}
	}

	// 非 JSON 错误体（网关 HTML）回退到原文。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprint(w, "<html>bad gateway</html>")
	}))
	defer srv.Close()
	_, err := NewAnthropic(AnthropicConfig{BaseURL: srv.URL}).Complete(context.Background(), &Request{
		Model:    "claude",
		Messages: []types.Message{{Role: "user", Message: "hi"}},
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 502 || !apiErr.Retryable ||
		!strings.Contains(apiErr.Message, "bad gateway") {
		t.Fatalf("non-JSON error body mishandled: %v", err)
	}
}

// TestAnthropicStreamErrorEventAndDone 验证流中途 error 事件按
// error.type 还原分类（overloaded_error->503），以及正常流的 EventDone -> io.EOF 结束语义。
func TestAnthropicStreamErrorEventAndDone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n")
		fmt.Fprint(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"overloaded\"}}\n\n")
	}))
	defer srv.Close()

	st, err := NewAnthropic(AnthropicConfig{BaseURL: srv.URL}).Stream(context.Background(), &Request{
		Model:    "claude",
		Messages: []types.Message{{Role: "user", Message: "hi"}},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer st.Close()
	ev, err := st.Next()
	if err != nil || ev.Type != EventTextDelta || ev.Text != "partial" {
		t.Fatalf("expected partial text first, got %+v err=%v", ev, err)
	}
	_, err = st.Next()
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 503 || !apiErr.Retryable || !apiErr.Failover ||
		apiErr.Code != "overloaded_error" {
		t.Fatalf("stream error event mishandled: %v", err)
	}

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv2.Close()
	st2, err := NewAnthropic(AnthropicConfig{BaseURL: srv2.URL}).Stream(context.Background(), &Request{
		Model:    "claude",
		Messages: []types.Message{{Role: "user", Message: "hi"}},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer st2.Close()
	if ev, _ := st2.Next(); ev == nil || ev.Text != "hi" {
		t.Fatalf("expected text event, got %+v", ev)
	}
	if ev, _ := st2.Next(); ev == nil || ev.Type != EventDone {
		t.Fatalf("expected EventDone, got %+v", ev)
	}
	if _, err := st2.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF after EventDone, got %v", err)
	}
}

func TestAnthropicEmbedUnsupportedAndValidation(t *testing.T) {
	p := NewAnthropic(AnthropicConfig{})
	if _, err := p.Embed(context.Background(), &EmbedRequest{Texts: []string{"x"}}); err == nil ||
		!strings.Contains(err.Error(), "not supported") {
		t.Fatalf("Embed should be unsupported, got %v", err)
	}
	if _, err := p.Stream(context.Background(), &Request{Model: "claude"}); err == nil {
		t.Fatalf("empty messages should error before any HTTP call")
	}
	if _, err := p.Stream(context.Background(), &Request{
		Model:    "claude",
		Messages: []types.Message{{Role: "assistant", Message: "hi"}},
	}); err == nil {
		t.Fatalf("assistant-first messages should error")
	}
}

// TestAnthropicCacheTTLAndHistoryBreakpoint 验证 SystemBlock 的 1h TTL
// 与历史滚动断点（HistoryCacheIndex）的位置：tool_result 合并块、
// 图片块都能挂 cache_control；越界/空消息静默跳过。
func TestAnthropicCacheTTLAndHistoryBreakpoint(t *testing.T) {
	var requests []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var captured map[string]any
		_ = json.Unmarshal(raw, &captured)
		requests = append(requests, captured)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()
	p := NewAnthropic(AnthropicConfig{BaseURL: srv.URL, APIKey: "k"})
	ctx := context.Background()

	// 前缀断点 1h + 滚动断点落在第二条 tool_result（合并后第二块）上，1h。
	_, err := p.Complete(ctx, &Request{
		Model: "claude-sonnet-4",
		SystemBlocks: []SystemBlock{
			{Text: "stable prefix", CacheControl: "ephemeral", CacheTTL: "1h"},
			{Text: "volatile", CacheControl: "ephemeral"},
		},
		Messages: []types.Message{
			{Role: "user", Message: "go"},
			{Role: "assistant", ToolCalls: []types.ToolCall{
				{ID: "tu_1", Type: "function", Function: types.Function{Name: "a", Arguments: "{}"}},
				{ID: "tu_2", Type: "function", Function: types.Function{Name: "b", Arguments: "{}"}},
			}},
			{Role: "tool", ToolCallID: "tu_1", Message: "r1"},
			{Role: "tool", ToolCallID: "tu_2", Message: "r2"},
			{Role: "user", Message: "next"},
		},
		HistoryCacheIndex: 3,
		CacheTTL:          "1h",
	})
	if err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
	req := requests[0]
	if got := dig(t, req, "system", 0, "cache_control", "ttl"); got != "1h" {
		t.Fatalf("system 1h ttl missing: %v", req["system"])
	}
	if got := dig(t, req, "system", 1, "cache_control"); got == nil {
		t.Fatalf("second system breakpoint missing: %v", req["system"])
	} else if _, hasTTL := got.(map[string]any)["ttl"]; hasTTL {
		t.Fatalf("default ttl must be omitted: %v", got)
	}
	// messages: user / assistant / 合并的 tool_result user / user
	if got := dig(t, req, "messages", 2, "content", 0, "cache_control"); got != nil {
		t.Fatalf("breakpoint should be on last tool_result only: %v", got)
	}
	ctrl := dig(t, req, "messages", 2, "content", 1, "cache_control")
	ctrlMap, _ := ctrl.(map[string]any)
	if ctrlMap["type"] != "ephemeral" || ctrlMap["ttl"] != "1h" {
		t.Fatalf("rolling breakpoint on tool_result wrong: %v", ctrl)
	}
	if got := dig(t, req, "messages", 3, "content", 0, "cache_control"); got != nil {
		t.Fatalf("breakpoint leaked to later message: %v", got)
	}

	// 滚动断点落在带图片的 user 消息最后一个块（image）上，默认 TTL 不发 ttl。
	_, err = p.Complete(ctx, &Request{
		Model: "claude-sonnet-4",
		Messages: []types.Message{
			{Role: "user", Message: "look", Attachments: []types.Attachment{
				{Kind: types.AttachmentKindImage, URL: "https://example.com/a.png"},
			}},
			{Role: "assistant", Message: "seen"},
			{Role: "user", Message: "ok"},
		},
		HistoryCacheIndex: 0,
	})
	if err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
	req = requests[1]
	if got := dig(t, req, "messages", 0, "content", 0, "cache_control"); got != nil {
		t.Fatalf("breakpoint should be on last block only: %v", got)
	}
	ctrl = dig(t, req, "messages", 0, "content", 1, "cache_control")
	ctrlMap, _ = ctrl.(map[string]any)
	if ctrlMap["type"] != "ephemeral" {
		t.Fatalf("rolling breakpoint on image block wrong: %v", ctrl)
	}
	if _, hasTTL := ctrlMap["ttl"]; hasTTL {
		t.Fatalf("default ttl must be omitted: %v", ctrl)
	}

	// -1 无断点；越界与空消息静默跳过（不报错、无断点）。
	for _, idx := range []int{-1, 99} {
		_, err = p.Complete(ctx, &Request{
			Model:             "claude-sonnet-4",
			Messages:          []types.Message{{Role: "user", Message: "hi"}},
			HistoryCacheIndex: idx,
			CacheTTL:          "1h",
		})
		if err != nil {
			t.Fatalf("HistoryCacheIndex=%d should not error: %v", idx, err)
		}
		last := requests[len(requests)-1]
		if got := dig(t, last, "messages", 0, "content", 0, "cache_control"); got != nil {
			t.Fatalf("HistoryCacheIndex=%d should not set breakpoint: %v", idx, got)
		}
	}
	_, err = p.Complete(ctx, &Request{
		Model: "claude-sonnet-4",
		Messages: []types.Message{
			{Role: "user", Message: "hi"},
			{Role: "assistant", Message: ""},
			{Role: "user", Message: "again"},
		},
		HistoryCacheIndex: 1, // 空 assistant 消息
	})
	if err != nil {
		t.Fatalf("empty history message should not error: %v", err)
	}
	last := requests[len(requests)-1]
	if got := dig(t, last, "messages", 1, "content", 0, "cache_control"); got != nil {
		t.Fatalf("empty message should not carry breakpoint: %v", got)
	}
}
