package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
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
		var req rpcRequest
		_ = json.Unmarshal(raw, &req)

		switch req.Method {
		case "initialize":
			n := initCount.Add(1)
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("sid-%d", n))
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"serverInfo":{"name":"remote-mcp","version":"1.2.3"}}}`, req.ID)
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
