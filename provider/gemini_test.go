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

// 命根子：thoughtSignature 多轮往返。第一轮流式拿到签名，
// 第二轮请求必须把签名挂回 thought 与 functionCall part，
// 工具结果的 functionResponse.name 必须是函数名而非 call id。
func TestGeminiThoughtSignatureRoundTrip(t *testing.T) {
	var secondPayload map[string]any
	round := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		round++
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		if round == 1 {
			// 签名在 functionCall part 上，且在下一帧重复出现（去重）。
			fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"thought\":true,\"text\":\"plan\"},{\"functionCall\":{\"name\":\"lookup\",\"args\":{\"q\":\"go\"}},\"thoughtSignature\":\"c2ln\"}]}}]}\n\n")
			fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"\",\"thoughtSignature\":\"c2ln\"}]}}],\"usageMetadata\":{\"promptTokenCount\":7,\"candidatesTokenCount\":3,\"thoughtsTokenCount\":2,\"totalTokenCount\":12,\"cachedContentTokenCount\":2}}\n\n")
			return
		}
		_ = json.Unmarshal(raw, &secondPayload)
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"final\"}]}}]}\n\n")
	}))
	defer srv.Close()

	p := NewGemini(GeminiConfig{BaseURL: srv.URL + "/v1beta", APIKey: "gem-key"})
	req := NewRequest("gemini-3-pro")
	req.Messages = []types.Message{{Role: "user", Message: "hi"}}
	first, err := p.Complete(context.Background(), req)
	if err != nil {
		t.Fatalf("first Complete failed: %v", err)
	}
	if first.Message.ReasoningSig != "c2ln" {
		t.Fatalf("signature not captured exactly once: %q", first.Message.ReasoningSig)
	}
	if len(first.Message.ToolCalls) != 1 || first.Message.ToolCalls[0].Function.Arguments != `{"q":"go"}` {
		t.Fatalf("unexpected tool call: %+v", first.Message.ToolCalls)
	}
	// Usage 口径：completion 不含 thoughts，total 用原值。
	if first.Usage.CompletionTokens != 3 || first.Usage.TotalTokens != 12 || first.Usage.CachedTokens != 2 {
		t.Fatalf("unexpected usage: %+v", first.Usage)
	}

	req2 := NewRequest("gemini-3-pro")
	req2.Messages = []types.Message{
		{Role: "user", Message: "hi"},
		first.Message,
		{Role: "tool", ToolCallID: first.Message.ToolCalls[0].ID, Message: `{"hits":2}`},
	}
	second, err := p.Complete(context.Background(), req2)
	if err != nil {
		t.Fatalf("second Complete failed: %v", err)
	}
	if second.Message.Message != "final" {
		t.Fatalf("unexpected second reply: %+v", second.Message)
	}
	contents, _ := secondPayload["contents"].([]any)
	if len(contents) != 3 {
		t.Fatalf("expected 3 contents: %v", secondPayload["contents"])
	}
	model, _ := contents[1].(map[string]any)
	parts, _ := model["parts"].([]any)
	if model["role"] != "model" || len(parts) != 2 {
		t.Fatalf("unexpected model content: %v", model)
	}
	thought, _ := parts[0].(map[string]any)
	call, _ := parts[1].(map[string]any)
	if thought["thoughtSignature"] != "c2ln" || call["thoughtSignature"] != "c2ln" {
		t.Fatalf("signature not replayed on thought+functionCall: %v", parts)
	}
	toolContent, _ := contents[2].(map[string]any)
	toolParts, _ := toolContent["parts"].([]any)
	fnResp, _ := toolParts[0].(map[string]any)["functionResponse"].(map[string]any)
	if fnResp["name"] != "lookup" {
		t.Fatalf("functionResponse.name must be function name: %v", fnResp)
	}
}

// Schema 方言清洗：白名单过滤、$ref 内联、const 转 enum、
// type 数组转 nullable；工具参数与结构化输出都走清洗。
func TestGeminiSchemaCleaning(t *testing.T) {
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &captured)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"{}\"}]}}]}\n\n")
	}))
	defer srv.Close()

	p := NewGemini(GeminiConfig{BaseURL: srv.URL})
	req := NewRequest("gemini-2.5-pro")
	req.Messages = []types.Message{{Role: "user", Message: "hi"}}
	req.Tools = []tool.ToolDefinition{{
		Name: "search",
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"$schema":              "https://json-schema.org/draft/2020-12/schema",
			"properties": map[string]any{
				"q":     map[string]any{"type": []any{"string", "null"}, "minLength": 1},
				"mode":  map[string]any{"const": "fast"},
				"limit": map[string]any{"$ref": "#/$defs/limit"},
			},
			"required": []any{"q"},
			"$defs": map[string]any{
				"limit": map[string]any{"type": "integer", "minimum": 1, "exclusiveMinimum": 0},
			},
		},
	}}
	req.ResponseSchema = &JSONSchema{Name: "out", Schema: map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{"ok": map[string]any{"type": "boolean"}},
	}}
	if _, err := p.Complete(context.Background(), req); err != nil {
		t.Fatalf("Complete failed: %v", err)
	}

	tools, _ := captured["tools"].([]any)
	decls, _ := tools[0].(map[string]any)["functionDeclarations"].([]any)
	params, _ := decls[0].(map[string]any)["parameters"].(map[string]any)
	if _, bad := params["additionalProperties"]; bad {
		t.Fatalf("additionalProperties not cleaned: %v", params)
	}
	if _, bad := params["$schema"]; bad {
		t.Fatalf("$schema not cleaned: %v", params)
	}
	if _, bad := params["$defs"]; bad {
		t.Fatalf("$defs not cleaned: %v", params)
	}
	props, _ := params["properties"].(map[string]any)
	q, _ := props["q"].(map[string]any)
	if q["type"] != "string" || q["nullable"] != true {
		t.Fatalf("type array not converted: %v", q)
	}
	mode, _ := props["mode"].(map[string]any)
	if enum, _ := mode["enum"].([]any); len(enum) != 1 || enum[0] != "fast" {
		t.Fatalf("const not converted to enum: %v", mode)
	}
	limit, _ := props["limit"].(map[string]any)
	if limit["type"] != "integer" || limit["minimum"] != float64(1) {
		t.Fatalf("$ref not inlined: %v", limit)
	}
	if _, bad := limit["exclusiveMinimum"]; bad {
		t.Fatalf("exclusiveMinimum not cleaned: %v", limit)
	}

	genCfg, _ := captured["generationConfig"].(map[string]any)
	respSchema, _ := genCfg["responseJsonSchema"].(map[string]any)
	if genCfg["responseMimeType"] != "application/json" || respSchema == nil {
		t.Fatalf("missing structured output config: %v", genCfg)
	}
	if _, bad := respSchema["additionalProperties"]; bad {
		t.Fatalf("response schema not cleaned: %v", respSchema)
	}
}

// 错误分类：HTTP 错误体 status 进 Code；安全拦截显式报错；
// 流中途 error 带状态码分类。
func TestGeminiErrorClassification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		contents, _ := body["contents"].([]any)
		firstText := ""
		if len(contents) > 0 {
			parts, _ := contents[0].(map[string]any)["parts"].([]any)
			if len(parts) > 0 {
				firstText, _ = parts[0].(map[string]any)["text"].(string)
			}
		}
		switch firstText {
		case "blocked":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"promptFeedback\":{\"blockReason\":\"SAFETY\"}}\n\n")
		case "midstream":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"error\":{\"code\":503,\"message\":\"overloaded\",\"status\":\"UNAVAILABLE\"}}\n\n")
		default:
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"code":429,"message":"quota","status":"RESOURCE_EXHAUSTED"}}`)
		}
	}))
	defer srv.Close()

	p := NewGemini(GeminiConfig{BaseURL: srv.URL, APIKey: "gem-secret"})
	mkReq := func(text string) *Request {
		req := NewRequest("gemini-2.5-pro")
		req.Messages = []types.Message{{Role: "user", Message: text}}
		return req
	}

	_, err := p.Complete(context.Background(), mkReq("hi"))
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 429 ||
		apiErr.Code != "RESOURCE_EXHAUSTED" || !apiErr.Retryable {
		t.Fatalf("unexpected HTTP error classification: %v", err)
	}
	if strings.Contains(apiErr.Message, "gem-secret") {
		t.Fatalf("api key leaked: %q", apiErr.Message)
	}

	_, err = p.Complete(context.Background(), mkReq("blocked"))
	if !errors.As(err, &apiErr) || apiErr.Code != "SAFETY" || apiErr.Retryable {
		t.Fatalf("expected safety block APIError, got %v", err)
	}

	_, err = p.Complete(context.Background(), mkReq("midstream"))
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 503 || apiErr.Code != "UNAVAILABLE" || !apiErr.Retryable {
		t.Fatalf("expected mid-stream 503 APIError, got %v", err)
	}
}
