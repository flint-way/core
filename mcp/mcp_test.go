package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTPClientJSONAndSSEReconnect(t *testing.T) {
	var initCount atomic.Int32
	var listCount atomic.Int32
	var expiredOnce atomic.Bool
	var closed atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodDelete {
			closed.Store(true)
			w.WriteHeader(http.StatusNoContent)
			return
		}

		raw, _ := io.ReadAll(r.Body)
		// 原手写实现内部的 rpcRequest 类型已随 mark3labs 传输层移除，
		// mock 改用本地结构体解析请求（仅 mock 形态调整）。
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		_ = json.Unmarshal(raw, &req)

		switch req.Method {
		case "initialize":
			n := initCount.Add(1)
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("sid-%d", n))
			w.Header().Set("Content-Type", "application/json")
			// mark3labs client 会校验 initialize 结果的 protocolVersion
			// （旧手写实现不校验），mock 补齐协议字段（仅 mock 形态调整）。
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"remote-mcp","version":"1.2.3"}}}`, req.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			lc := listCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if lc == 1 {
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"tools":[{"name":"ping","description":"ping tool","inputSchema":{"type":"object"}}]}}`, req.ID)
			} else {
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"tools":[{"name":"ping","description":"ping tool"},{"name":"pong","description":"pong tool"}]}}`, req.ID)
			}
		case "tools/call":
			// 首次调用模拟 404 会话过期，触发自动重连
			if !expiredOnce.Swap(true) {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.Header.Get("Mcp-Session-Id") != "sid-2" {
				t.Fatalf("expected reconnected sid-2, got %q", r.Header.Get("Mcp-Session-Id"))
			}
			// 返回 SSE 流响应
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"sse-ok\"}]}}\n\n", req.ID)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	cli, err := NewHTTPClient(ctx, HTTPConfig{
		Endpoint:    srv.URL,
		BearerToken: "tok-123",
	})
	if err != nil {
		t.Fatalf("NewHTTPClient failed: %v", err)
	}

	if info := cli.ServerInfo(); info.Name != "remote-mcp" || info.Version != "1.2.3" {
		t.Fatalf("unexpected serverInfo: %+v", info)
	}
	if tools := cli.Tools(); len(tools) != 1 || tools[0].Name != "ping" {
		t.Fatalf("unexpected initial tools: %+v", tools)
	}

	// Call 触发 404 自动重连并以 SSE 返回结果
	out, err := cli.Call(ctx, "ping", map[string]any{"a": 1})
	if err != nil || out != "sse-ok" {
		t.Fatalf("Call failed: out=%q err=%v", out, err)
	}
	if initCount.Load() != 2 {
		t.Fatalf("expected 2 initialize calls after 404 reconnect, got %d", initCount.Load())
	}

	// RefreshTools 热刷新
	refreshed, err := cli.RefreshTools(ctx)
	if err != nil || len(refreshed) != 2 {
		t.Fatalf("RefreshTools failed: %+v, err=%v", refreshed, err)
	}

	// ToolWrapper 适配
	w := NewToolWrapper(cli, refreshed[0])
	if w.Metadata().DefaultTier != "L1_ELEVATED" || w.Definition().Name != "ping" {
		t.Fatalf("unexpected wrapper metadata/def: %+v %+v", w.Metadata(), w.Definition())
	}

	if err := cli.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if !closed.Load() {
		t.Fatalf("expected DELETE session close request")
	}
}

// TestStdioHelperProcess 是 stdio 测试的子进程入口：以
// MCP_STDIO_HELPER=1 运行时充当最小 MCP stdio 服务端。
func TestStdioHelperProcess(t *testing.T) {
	if os.Getenv("MCP_STDIO_HELPER") != "1" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	enc := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		var req struct {
			ID     *int64 `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil || req.ID == nil {
			continue // 通知类消息无响应
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]any{"name": "stdio-mcp", "version": "0.1.0"},
			}
		case "tools/list":
			result = map[string]any{"tools": []any{
				map[string]any{
					"name":        "echo",
					"description": "echo tool",
					"inputSchema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"text": map[string]any{"type": "string"},
						},
						"required": []any{"text"},
					},
				},
				map[string]any{"name": "fail", "description": "failing tool", "inputSchema": map[string]any{"type": "object"}},
			}}
		case "tools/call":
			if req.Params.Name == "fail" {
				result = map[string]any{
					"isError": true,
					"content": []any{map[string]any{"type": "text", "text": "bad thing"}},
				}
			} else {
				result = map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "echo-ok"}},
				}
			}
		default:
			continue
		}
		_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
	}
	os.Exit(0)
}

func TestStdioClientViaMCPGo(t *testing.T) {
	ctx := context.Background()
	cli, err := NewStdioClient(ctx, StdioConfig{
		Command:     os.Args[0],
		Args:        []string{"-test.run=TestStdioHelperProcess"},
		Env:         []string{"MCP_STDIO_HELPER=1"},
		InitTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewStdioClient failed: %v", err)
	}
	defer cli.Close()

	if info := cli.ServerInfo(); info.Name != "stdio-mcp" || info.Version != "0.1.0" {
		t.Fatalf("unexpected serverInfo: %+v", info)
	}
	tools := cli.Tools()
	if len(tools) != 2 || tools[0].Name != "echo" {
		t.Fatalf("unexpected tools: %+v", tools)
	}
	props, _ := tools[0].InputSchema["properties"].(map[string]any)
	if tools[0].InputSchema["type"] != "object" || props["text"] == nil {
		t.Fatalf("unexpected echo inputSchema: %+v", tools[0].InputSchema)
	}

	out, err := cli.Call(ctx, "echo", map[string]any{"text": "hi"})
	if err != nil || out != "echo-ok" {
		t.Fatalf("Call echo: out=%q err=%v", out, err)
	}

	// 工具 IsError 还原为旧错误文案（文本内容而非整个结果 JSON）。
	if _, err := cli.Call(ctx, "fail", nil); err == nil ||
		!strings.Contains(err.Error(), "mcp: tool fail error: bad thing") {
		t.Fatalf("Call fail: unexpected err=%v", err)
	}

	// 未知工具：刷新后仍不存在则报错。
	if _, err := cli.Call(ctx, "nope", nil); err == nil ||
		!strings.Contains(err.Error(), "tool not found") {
		t.Fatalf("Call nope: unexpected err=%v", err)
	}

	w := NewToolWrapper(cli, tools[0])
	out, err = w.Execute(ctx, `{"text":"hi"}`)
	if err != nil || out != "echo-ok" {
		t.Fatalf("wrapper Execute: out=%q err=%v", out, err)
	}
}
