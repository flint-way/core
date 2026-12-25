package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/flint-way/core/tool"
)

// mockLLMConfig mock LLM 的行为配置
type mockLLMConfig struct {
	content string // assistant 直接返回的文本（不触发工具调用）
}

// newMockLLMServer 起一个本地 OpenAI 兼容 /v1/chat/completions 的非流式 mock 服务。
// 子 Agent 内部 sendMessage 走 SSE（stream:true），这里按 SSE 格式回包。
func newMockLLMServer(t *testing.T, cfg mockLLMConfig) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		writeChunk := func(payload map[string]any) {
			b, _ := json.Marshal(payload)
			_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
			if f != nil {
				f.Flush()
			}
		}
		// 角色块
		writeChunk(map[string]any{
			"choices": []any{map[string]any{
				"index": 0,
				"delta": map[string]any{"role": "assistant", "content": ""},
			}},
		})
		// 内容块
		writeChunk(map[string]any{
			"choices": []any{map[string]any{
				"index": 0,
				"delta": map[string]any{"content": cfg.content},
			}},
		})
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if f != nil {
			f.Flush()
		}
	}))
}

// stubTool 测试用最小工具实现
type stubTool struct {
	name string
}

func (s *stubTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{Name: s.name, Description: "stub"}
}

func (s *stubTool) Execute(ctx context.Context, argument string) (string, error) {
	return "ok", nil
}
