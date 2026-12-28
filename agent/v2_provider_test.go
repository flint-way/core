package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	mcpclient "github.com/flint-way/core/mcp"
	"github.com/flint-way/core/provider"
)

func TestV2ProviderCrossVendorFailoverAndRemoteMCP(t *testing.T) {
	// 1. 远程 Streamable HTTP MCP 服务端
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "mcp-v2")
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req["method"] {
		case "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"mock-mcp","version":"1.0"}}}`, req["id"])
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"tools":[{"name":"remote_ping","description":"remote ping","inputSchema":{"type":"object"}}]}}`, req["id"])
		case "tools/call":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"content":[{"type":"text","text":"pong-from-mcp"}]}}`, req["id"])
		}
	}))
	defer mcpSrv.Close()

	// 2. Anthropic Mock（持续返回 503 触发故障转移，避免重试消耗）
	var antCalls atomic.Int32
	antSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		antCalls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"error":{"type":"overloaded_error","message":"overloaded"}}`)
	}))
	defer antSrv.Close()

	// 3. OpenAI Mock（第一轮调用 remote_ping，第二轮输出最终答案）
	var oaiTurn atomic.Int32
	oaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := oaiTurn.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tc_1\",\"function\":{\"name\":\"remote_ping\",\"arguments\":\"{}\"}}]}}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"failover-and-mcp-ok\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer oaiSrv.Close()

	antProv := provider.NewAnthropic(provider.AnthropicConfig{BaseURL: antSrv.URL, APIKey: "k1"})
	oaiProv := provider.NewOpenAI(provider.OpenAIConfig{BaseURL: oaiSrv.URL, APIKey: "k2"})

	ag, err := New(
		WithModel("claude-sonnet-4"),
		WithAvailableModels("claude-sonnet-4", "gpt-5"),
		WithProviders(antProv, oaiProv),
		WithPermissionMode(PermissionAuto),
	)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer ag.Close()

	ag.EnableModelFailover(30 * time.Second)

	n, err := ag.EnableRemoteMCP(context.Background(), mcpclient.HTTPConfig{Endpoint: mcpSrv.URL})
	if err != nil || n != 1 {
		t.Fatalf("EnableRemoteMCP failed: n=%d err=%v", n, err)
	}

	out, err := ag.Run(context.Background(), "ping remote mcp")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if out != "failover-and-mcp-ok" {
		t.Fatalf("unexpected output: %q", out)
	}
	if antCalls.Load() == 0 {
		t.Fatalf("expected anthropic provider to be called before failover")
	}
}
