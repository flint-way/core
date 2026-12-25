package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/flint-way/core/store"
	"github.com/flint-way/core/store/mem"
	"github.com/flint-way/core/store/sqlite"
	"github.com/flint-way/core/tool"
)

type v2EchoTool struct{}

func (e *v2EchoTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "v2_echo",
		Description: "echo test tool",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"msg": map[string]any{"type": "string"},
			},
			"required": []string{"msg"},
		},
	}
}

func (e *v2EchoTool) Execute(_ context.Context, arg string) (string, error) {
	return "echo:" + arg, nil
}

func TestV2NewZeroEnvAndStores(t *testing.T) {
	t.Setenv("MODEL", "should-not-leak")
	t.Setenv("API_KEY", "secret-should-not-leak")
	t.Setenv("BASE_URL", "http://should-not-leak")

	ag, err := New(
		WithModel("explicit-model"),
		WithEndpoint("http://127.0.0.1:9999", "explicit-key"),
		WithStores(mem.NewBundle()),
		WithPermissionMode(PermissionAuto),
	)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer ag.Close()

	if ag.Model != "explicit-model" || ag.ApiKey != "explicit-key" || ag.BaseUrl != "http://127.0.0.1:9999" {
		t.Fatalf("unexpected config: model=%q apiKey=%q baseURL=%q", ag.Model, ag.ApiKey, ag.BaseUrl)
	}

	// 验证未显式传 WithModel 时也不会从 env 泄漏
	agBlank, err := New()
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer agBlank.Close()
	if agBlank.Model != "" || agBlank.ApiKey != "" {
		t.Fatalf("New() leaked env vars: model=%q apiKey=%q", agBlank.Model, agBlank.ApiKey)
	}

	// 验证 SQLite Store 注入并在 Agent.Close() 时关闭
	dbPath := filepath.Join(t.TempDir(), "agent.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	agSQL, err := New(WithStores(st.Bundle()))
	if err != nil {
		t.Fatalf("New with sqlite: %v", err)
	}
	ctx := context.Background()
	if err := agSQL.Stores().Sessions.Create(ctx, &store.SessionRecord{ID: "s-v2", Title: "v2"}); err != nil {
		t.Fatalf("Sessions.Create: %v", err)
	}
	if err := agSQL.Close(); err != nil {
		t.Fatalf("Agent.Close: %v", err)
	}
}

func TestV2ThreeLayerMiddlewareOnionOrder(t *testing.T) {
	var callNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			// 第一轮返回 tool_call
			chunk1 := map[string]any{
				"choices": []any{map[string]any{
					"delta": map[string]any{
						"tool_calls": []any{map[string]any{
							"index": 0,
							"id":    "call_1",
							"type":  "function",
							"function": map[string]any{
								"name":      "v2_echo",
								"arguments": `{"msg":"ping"}`,
							},
						}},
					},
				}},
			}
			b1, _ := json.Marshal(chunk1)
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b1)
			return
		}
		// 第二轮返回最终答案
		chunk2 := map[string]any{
			"choices": []any{map[string]any{
				"delta": map[string]any{"content": "final-ok"},
			}},
		}
		b2, _ := json.Marshal(chunk2)
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b2)
	}))
	defer srv.Close()

	var trace []string
	ag, err := New(
		WithModel("mock-model"),
		WithEndpoint(srv.URL, "mock-key"),
		WithPermissionMode(PermissionAuto),
		WithTools(&v2EchoTool{}),
		WithRunMiddleware(
			func(next RunNext) RunNext {
				return func(ctx context.Context, req *RunRequest) (*RunResult, error) {
					trace = append(trace, "run1:in")
					res, err := next(ctx, req)
					trace = append(trace, "run1:out")
					return res, err
				}
			},
			func(next RunNext) RunNext {
				return func(ctx context.Context, req *RunRequest) (*RunResult, error) {
					trace = append(trace, "run2:in")
					res, err := next(ctx, req)
					trace = append(trace, "run2:out")
					return res, err
				}
			},
		),
		WithModelMiddleware(func(next ModelNext) ModelNext {
			return func(ctx context.Context, req *ModelRequest) (*ModelResponse, error) {
				trace = append(trace, "model:in")
				resp, err := next(ctx, req)
				trace = append(trace, "model:out")
				return resp, err
			}
		}),
		WithToolMiddleware(func(next ToolNext) ToolNext {
			return func(ctx context.Context, req *ToolRequest) (*ToolResponse, error) {
				trace = append(trace, "tool:in:"+req.Call.Function.Name)
				resp, err := next(ctx, req)
				trace = append(trace, "tool:out:"+req.Call.Function.Name)
				return resp, err
			}
		}),
	)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer ag.Close()

	out, err := ag.Run(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if out != "final-ok" {
		t.Fatalf("expected final-ok, got %q", out)
	}

	want := []string{
		"run1:in",
		"run2:in",
		"model:in",
		"model:out",
		"tool:in:v2_echo",
		"tool:out:v2_echo",
		"model:in",
		"model:out",
		"run2:out",
		"run1:out",
	}
	if !reflect.DeepEqual(trace, want) {
		t.Fatalf("middleware trace mismatch:\n got: %v\nwant: %v", trace, want)
	}
}
