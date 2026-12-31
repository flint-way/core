package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIsSimpleChatInput(t *testing.T) {
	yes := []string{"你好", "你好！", " hello~ ", "？", "?", "谢谢", "你能做什么", "好", "ok", "收到"}
	for _, s := range yes {
		if !IsSimpleChatInput(s) {
			t.Errorf("IsSimpleChatInput(%q) = false, want true", s)
		}
	}
	no := []string{"", "你好，帮我看看电脑为什么卡", "帮我查一下系统状态", "写一个排序函数", "怎么打个招呼回复这么慢"}
	for _, s := range no {
		if IsSimpleChatInput(s) {
			t.Errorf("IsSimpleChatInput(%q) = true, want false", s)
		}
	}
	// 确认类短句只跳评估、不禁工具（可能是对提议的放行）。
	if IsDirectAnswerInput("好") || IsDirectAnswerInput("收到") {
		t.Error("ack phrases must not be direct-answer (tool-disabled)")
	}
	if !IsDirectAnswerInput("你好") || !IsDirectAnswerInput("？") {
		t.Error("greeting/question-mark must be direct-answer")
	}
}

// 同轮并行相同只读调用只执行一次（真机：4 个 sys_inspect overview）。
func TestBatchDuplicateReadOnlyMerged(t *testing.T) {
	a := NewAgent()
	a.TraceDir = t.TempDir()
	tool := &countingTool{name: "sys_inspect"}
	_ = a.Register(tool)
	calls := make([]ToolCall, 4)
	for i := range calls {
		calls[i] = ToolCall{ID: string(rune('1' + i)), Function: Function{Name: "sys_inspect", Arguments: `{"action":"overview"}`}}
	}
	res := a.executeTools(context.Background(), calls)
	if tool.calls.Load() != 1 {
		t.Fatalf("sys_inspect executed %d times in one batch, want 1", tool.calls.Load())
	}
	for i, r := range res {
		if !strings.Contains(r.Message, "result:") {
			t.Fatalf("result %d missing body: %q", i, r.Message)
		}
		if r.ToolCallID != calls[i].ID {
			t.Fatalf("result %d ToolCallID = %q, want %q", i, r.ToolCallID, calls[i].ID)
		}
	}
	if !strings.Contains(res[1].Message, "已合并") {
		t.Fatalf("duplicate result should carry merge hint: %q", res[1].Message)
	}
}

// 跨轮重复 sys_inspect 硬拦截：第二次不执行、回吐首次结果；
// 写操作后清空记录，可重新巡检。
func TestSysInspectRepeatHardBlocked(t *testing.T) {
	a := NewAgent()
	a.TraceDir = t.TempDir()
	a.SetPermissionMode(PermissionAuto)
	tool := &countingTool{name: "sys_inspect"}
	wr := &countingTool{name: "write_file"}
	_ = a.Register(tool)
	_ = a.Register(wr)
	call := func(id string) Message {
		return a.executeTools(context.Background(), []ToolCall{
			{ID: id, Function: Function{Name: "sys_inspect", Arguments: `{"action":"overview"}`}},
		})[0]
	}
	first := call("1")
	// 模拟缓存过期（模型深度思考超过 30s TTL）：硬拦截不靠缓存。
	a.ToolCache.InvalidateAll("test")
	second := call("2")
	if tool.calls.Load() != 1 {
		t.Fatalf("repeat sys_inspect executed %d times, want 1 (hard blocked)", tool.calls.Load())
	}
	if !strings.Contains(second.Message, "已拦截") || !strings.Contains(second.Message, "result:") {
		t.Fatalf("blocked result should carry hint + first result: %q", second.Message)
	}
	_ = first
	// 不同参数不拦截。
	_ = a.executeTools(context.Background(), []ToolCall{
		{ID: "3", Function: Function{Name: "sys_inspect", Arguments: `{"action":"ports"}`}},
	})
	if tool.calls.Load() != 2 {
		t.Fatalf("different args should execute, calls=%d", tool.calls.Load())
	}
	// 写操作后状态已变，overview 可重查。
	_ = a.executeTools(context.Background(), []ToolCall{
		{ID: "4", Function: Function{Name: "write_file", Arguments: `{"a":1}`}},
	})
	_ = call("5")
	if tool.calls.Load() != 3 {
		t.Fatalf("after write, sys_inspect should re-execute, calls=%d", tool.calls.Load())
	}
}

// 问候首步禁用工具：请求不带 tools，模型一步直答。
func TestGreetingRunDisablesTools(t *testing.T) {
	var sawTools atomic.Bool
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Tools []json.RawMessage `json:"tools"`
		}
		_ = json.Unmarshal(body, &req)
		if len(req.Tools) > 0 {
			sawTools.Store(true)
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseTextResponse("你好！有什么可以帮你？"))
	}))
	defer srv.Close()

	a := NewAgent()
	a.TraceDir = t.TempDir()
	a.BaseUrl = srv.URL
	a.ApiKey = "test"
	a.Model = "unknown-model"
	_ = a.Register(&countingTool{name: "sys_inspect"})
	out, err := a.Run(context.Background(), "你好")
	if err != nil {
		t.Fatalf("greeting run: %v", err)
	}
	if !strings.Contains(out, "你好") {
		t.Fatalf("unexpected out: %q", out)
	}
	if sawTools.Load() {
		t.Fatal("greeting request must not carry tools")
	}
	if calls.Load() != 1 {
		t.Fatalf("greeting should finish in 1 model call, got %d", calls.Load())
	}
}
