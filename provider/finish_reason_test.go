package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/flint-way/core/types"
)

// 三家适配器都必须把截断结束原因上抛为归一化 FinishReasonLength：
// OpenAI finish_reason=length、Anthropic stop_reason=max_tokens、
// Gemini finishReason=MAX_TOKENS。此前三家都丢弃该字段，半截
// 回复被上层当正常完成。
func TestAdaptersSurfaceTruncationFinishReason(t *testing.T) {
	req := func(model string) *Request {
		r := NewRequest(model)
		r.Messages = []types.Message{{Role: "user", Message: "hi"}}
		return r
	}
	assertTruncated := func(t *testing.T, resp *Response, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("Complete failed: %v", err)
		}
		if resp.FinishReason != FinishReasonLength || !resp.Truncated() {
			t.Fatalf("FinishReason = %q, want %q (truncated)", resp.FinishReason, FinishReasonLength)
		}
		if resp.Message.Message != "half" {
			t.Fatalf("partial text lost: %q", resp.Message.Message)
		}
	}

	t.Run("openai stream length", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"half\"},\"finish_reason\":\"length\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()
		p := NewOpenAI(OpenAIConfig{BaseURL: srv.URL + "/v1", APIKey: "k"})
		st, err := p.Stream(context.Background(), req("gpt-5"))
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		resp, err := CollectStream(st)
		assertTruncated(t, resp, err)
	})

	t.Run("openai complete length", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"half"},"finish_reason":"length"}]}`)
		}))
		defer srv.Close()
		p := NewOpenAI(OpenAIConfig{BaseURL: srv.URL + "/v1", APIKey: "k"})
		resp, err := p.Complete(context.Background(), req("gpt-5"))
		assertTruncated(t, resp, err)
	})

	t.Run("anthropic max_tokens", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"half\"}}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":9}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}))
		defer srv.Close()
		p := NewAnthropic(AnthropicConfig{BaseURL: srv.URL, APIKey: "k"})
		resp, err := p.Complete(context.Background(), req("claude-sonnet-4"))
		assertTruncated(t, resp, err)
	})

	t.Run("gemini MAX_TOKENS", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"half\"}]},\"finishReason\":\"MAX_TOKENS\"}]}\n\n")
		}))
		defer srv.Close()
		p := NewGemini(GeminiConfig{BaseURL: srv.URL, APIKey: "k"})
		resp, err := p.Complete(context.Background(), req("gemini-2.5-pro"))
		assertTruncated(t, resp, err)
	})

	t.Run("normal stop is not truncation", func(t *testing.T) {
		for raw, want := range map[string]string{
			"stop": FinishReasonStop, "end_turn": FinishReasonStop,
			"STOP": FinishReasonStop, "tool_calls": FinishReasonToolCalls,
			"tool_use": FinishReasonToolCalls, "SAFETY": FinishReasonContentFilter,
			"": "",
		} {
			if got := NormalizeFinishReason(raw); got != want {
				t.Fatalf("NormalizeFinishReason(%q) = %q, want %q", raw, got, want)
			}
			if IsTruncationFinishReason(raw) {
				t.Fatalf("IsTruncationFinishReason(%q) = true, want false", raw)
			}
		}
	})
}
