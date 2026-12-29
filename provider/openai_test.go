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

	"github.com/flint-way/core/types"
)

// 流式请求必须带 stream_options.include_usage，且历史消息形状
// （system 合并、tool_call_id、tool_calls、附件部件）与旧驱动一致。
func TestOpenAIStreamIncludeUsageAndHistoryShape(t *testing.T) {
	var captured map[string]any
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &captured)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1,\"total_tokens\":4}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := NewOpenAI(OpenAIConfig{BaseURL: srv.URL + "/v1", APIKey: "sk-test"})
	req := NewRequest("gpt-5")
	req.SystemBlocks = []SystemBlock{{Text: "sys-a"}, {Text: "sys-b"}}
	req.Messages = []types.Message{
		{Role: "user", Message: "look", Attachments: []types.Attachment{
			{Kind: types.AttachmentKindImage, Mime: "image/png", Base64: "aGk="},
		}},
		{Role: "assistant", Reasoning: "secret-thought", ToolCalls: []types.ToolCall{
			{ID: "c1", Function: types.Function{Name: "echo", Arguments: `{"x":1}`}},
		}},
		{Role: "tool", ToolCallID: "c1", Message: "result"},
	}
	resp, err := func() (*Response, error) {
		st, err := p.Stream(context.Background(), req)
		if err != nil {
			return nil, err
		}
		return CollectStream(st)
	}()
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if resp.Message.Message != "ok" || resp.Usage.TotalTokens != 4 {
		t.Fatalf("unexpected resp: %+v usage %+v", resp.Message, resp.Usage)
	}
	if gotAuth != "Bearer sk-test" {
		t.Fatalf("unexpected auth header: %q", gotAuth)
	}
	opts, _ := captured["stream_options"].(map[string]any)
	if captured["stream"] != true || opts["include_usage"] != true {
		t.Fatalf("missing stream/include_usage: %v", captured)
	}
	msgs, _ := captured["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("expected 4 messages, got %v", captured["messages"])
	}
	sys, _ := msgs[0].(map[string]any)
	if sys["role"] != "system" || sys["content"] != "sys-a\n\nsys-b" {
		t.Fatalf("system not merged: %v", sys)
	}
	user, _ := msgs[1].(map[string]any)
	parts, _ := user["content"].([]any)
	if len(parts) != 2 {
		t.Fatalf("expected text+image parts: %v", user)
	}
	img, _ := parts[1].(map[string]any)
	imgURL, _ := img["image_url"].(map[string]any)
	if imgURL["url"] != "data:image/png;base64,aGk=" {
		t.Fatalf("unexpected image part: %v", img)
	}
	assistant, _ := msgs[2].(map[string]any)
	if _, leaked := assistant["reasoning_content"]; leaked {
		t.Fatalf("assistant reasoning must not be replayed: %v", assistant)
	}
	toolMsg, _ := msgs[3].(map[string]any)
	if toolMsg["tool_call_id"] != "c1" || toolMsg["content"] != "result" {
		t.Fatalf("unexpected tool message: %v", toolMsg)
	}
}

// 兼容网关怪癖：tool_calls 缺 index、arguments 是对象、
// name 分片、content 是部件数组、usage 每帧重复。
func TestOpenAIGatewayQuirks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// 无 index、name 分片 "ec"、arguments 对象。
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"id\":\"c1\",\"function\":{\"name\":\"ec\",\"arguments\":{\"x\":1}}}]}}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1,\"total_tokens\":6}}\n\n")
		// 同 id 续片：name 后半 "ho"，arguments 字符串增量。
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"id\":\"c1\",\"function\":{\"name\":\"ho\",\"arguments\":\"\"}}]}}]}\n\n")
		// content 部件数组 + usage 累计更新。
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":[{\"type\":\"text\",\"text\":\"done\"}]}}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7,\"prompt_tokens_details\":{\"cached_tokens\":3}}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := NewOpenAI(OpenAIConfig{BaseURL: srv.URL})
	st, err := p.Stream(context.Background(), NewRequest("gpt-5"))
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	resp, err := CollectStream(st)
	if err != nil {
		t.Fatalf("CollectStream failed: %v", err)
	}
	if resp.Message.Message != "done" {
		t.Fatalf("unexpected content: %q", resp.Message.Message)
	}
	if len(resp.Message.ToolCalls) != 1 {
		t.Fatalf("expected 1 tool call: %+v", resp.Message.ToolCalls)
	}
	tc := resp.Message.ToolCalls[0]
	if tc.ID != "c1" || tc.Function.Name != "echo" || tc.Function.Arguments != `{"x":1}` {
		t.Fatalf("quirk tool call not assembled: %+v", tc)
	}
	if resp.Usage.TotalTokens != 7 || resp.Usage.CachedTokens != 3 {
		t.Fatalf("usage not merged by max: %+v", resp.Usage)
	}
}

// 错误分类：HTTP 错误带数字 code + 原始体附带；流中途 error 按错误码还原状态（overloaded->503）。
func TestOpenAIErrorClassification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		if body["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"error\":{\"code\":\"overloaded\",\"message\":\"try later\"}}\n\n")
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"code":42901,"message":"slow down","metadata":{"raw":"upstream detail"}}}`)
	}))
	defer srv.Close()

	p := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, APIKey: "sk-secret"})
	_, err := p.Complete(context.Background(), NewRequest("gpt-5"))
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected APIError, got %v", err)
	}
	if apiErr.StatusCode != 429 || apiErr.Code != "42901" || !apiErr.Retryable || !apiErr.Failover {
		t.Fatalf("unexpected classification: %+v", apiErr)
	}
	if !strings.Contains(apiErr.Message, "upstream detail") {
		t.Fatalf("raw body detail not preserved: %q", apiErr.Message)
	}
	if strings.Contains(apiErr.Message, "sk-secret") {
		t.Fatalf("api key leaked in error: %q", apiErr.Message)
	}

	st, err := p.Stream(context.Background(), NewRequest("gpt-5"))
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	_, err = CollectStream(st)
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 503 || apiErr.Code != "overloaded" || !apiErr.Retryable {
		t.Fatalf("expected mid-stream 503 APIError, got %v", err)
	}
}
