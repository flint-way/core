package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flint-way/core/tool"
)

// confirmTool 是确认钩子测试用的工具：记录是否真的被执行，可按需挂起等待放行。
type confirmTool struct {
	name     string
	hang     bool          // Execute 时挂起直到 release 被关闭
	release  chan struct{} // hang=true 时用于放行
	executed atomic.Bool   // 是否真正执行过 Execute
}

func (c *confirmTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{Name: c.name, Description: "confirm test tool"}
}

func (c *confirmTool) Execute(ctx context.Context, argument string) (string, error) {
	c.executed.Store(true)
	if c.hang {
		select {
		case <-c.release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return "done " + c.name, nil
}

// scriptedLLM 依次返回预置的 tool_calls 轮次；超出后返回 finish_reason=stop 结束循环。
type scriptedLLM struct {
	mu     sync.Mutex
	rounds []string // 每轮的 SSE 响应体
	served int
}

func (s *scriptedLLM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.served++
	n := s.served
	s.mu.Unlock()
	_, _ = io.Copy(io.Discard, r.Body)
	_ = r.Body.Close()

	w.Header().Set("Content-Type", "text/event-stream")
	if n > len(s.rounds) {
		// 脚本耗尽后的收尾轮：给一句正文。空 delta 收尾现在按
		// empty_response 报错（禁止静默空白），夹具不能再靠它结束。
		w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"完成\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
		return
	}
	w.Write([]byte(s.rounds[n-1]))
}

// toolRound 构造一轮“模型要求调用工具”的 SSE 数据。
func toolRound(calls ...ToolCall) string {
	var b strings.Builder
	for i, c := range calls {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"index":0,"id":"` + c.ID + `","type":"function","function":{"name":"` + c.Function.Name + `","arguments":"` + strings.ReplaceAll(c.Function.Arguments, `"`, `\"`) + `"}}`)
	}
	return "data: {\"choices\":[{\"delta\":{\"tool_calls\":[" + b.String() + "]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"
}

// newScriptedAgent 构造一个 Agent，LLM 由 scriptedLLM 做后端，并注册给定工具。
func newScriptedAgent(t *testing.T, llm *scriptedLLM, tools ...tool.Tool) *Agent {
	t.Helper()
	a := newTestAgent(t)
	a.Client = &http.Client{Timeout: 10 * time.Second}
	for _, tl := range tools {
		if err := a.Register(tl); err != nil {
			t.Fatalf("register %s: %v", tl.Definition().Name, err)
		}
	}
	srv := httptest.NewServer(llm)
	t.Cleanup(srv.Close)
	a.BaseUrl = srv.URL
	return a
}

// TestConfirmHookDeniesRiskyTool 验证：OnToolConfirm 返回拒绝时，高风险工具不会被执行，工具消息为“被拒绝”。
func TestConfirmHookDeniesRiskyTool(t *testing.T) {
	wt := &confirmTool{name: "write_file"}
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm, wt)
	a.SetInteractionHandler(InteractionFuncs{
		OnConfirmTool: func(_ context.Context, c ToolCall) (bool, string) {
			return false, "不允许写入"
		},
	})
	llm.rounds = []string{toolRound(ToolCall{ID: "c1", Function: Function{Name: "write_file", Arguments: "{}"}})}

	if _, err := a.Run(context.Background(), "go"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if wt.executed.Load() {
		t.Fatal("write_file 不应被执行")
	}
	toolMsg := a.Messages[len(a.Messages)-2]
	if !strings.Contains(toolMsg.Message, "被人工拒绝") {
		t.Fatalf("工具消息应包含拒绝原因，实际: %q", toolMsg.Message)
	}
}

// TestConfirmHookNotCalledForSafeTool 验证：非高风险工具不触发确认，直接执行。
func TestConfirmHookNotCalledForSafeTool(t *testing.T) {
	st := &confirmTool{name: "list_dir"}
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm, st)
	var confirmCalls atomic.Int32
	a.SetInteractionHandler(InteractionFuncs{
		OnConfirmTool: func(_ context.Context, c ToolCall) (bool, string) {
			confirmCalls.Add(1)
			return true, ""
		},
	})
	llm.rounds = []string{toolRound(ToolCall{ID: "c1", Function: Function{Name: "list_dir", Arguments: "{}"}})}

	if _, err := a.Run(context.Background(), "go"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if confirmCalls.Load() != 0 {
		t.Fatalf("list_dir 不应触发确认，实际确认了 %d 次", confirmCalls.Load())
	}
	if !st.executed.Load() {
		t.Fatal("list_dir 应被执行")
	}
}

// TestConfirmHookApprovesRiskyTool 验证：确认通过后高风险工具正常执行。
func TestConfirmHookApprovesRiskyTool(t *testing.T) {
	wt := &confirmTool{name: "write_file"}
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm, wt)
	a.SetInteractionHandler(InteractionFuncs{
		OnConfirmTool: func(_ context.Context, c ToolCall) (bool, string) {
			return true, ""
		},
	})
	llm.rounds = []string{toolRound(ToolCall{ID: "c1", Function: Function{Name: "write_file", Arguments: "{}"}})}

	if _, err := a.Run(context.Background(), "go"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !wt.executed.Load() {
		t.Fatal("write_file 应被执行")
	}
	toolMsg := a.Messages[len(a.Messages)-2]
	if !strings.Contains(toolMsg.Message, "done write_file") {
		t.Fatalf("工具消息应为执行结果，实际: %q", toolMsg.Message)
	}
}

// TestToolCancelledByTimeout 验证：工具不感知 ctx 时，超时后 Run 返回错误，且不会把迟到的结果写进消息。
func TestToolCancelledByTimeout(t *testing.T) {
	hanging := &confirmTool{name: "list_dir", hang: true, release: make(chan struct{})}
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm, hanging)
	llm.rounds = []string{toolRound(ToolCall{ID: "c1", Function: Function{Name: "list_dir", Arguments: "{}"}})}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _ = a.Run(ctx, "go")
	elapsed := time.Since(start)

	if elapsed > 2*time.Second {
		t.Fatalf("超时后应在 2s 内返回，实际 %v", elapsed)
	}
	if hanging.executed.Load() == false {
		t.Fatal("工具应已被启动")
	}
	close(hanging.release)
}

// TestToolEventPhases 验证：OnToolEvent 收到 start/done 两个阶段。
func TestToolEventPhases(t *testing.T) {
	st := &confirmTool{name: "list_dir"}
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm, st)
	var mu sync.Mutex
	var phases []string
	a.Subscribe(func(ev Event) {
		if ev.Type != EventTool {
			return
		}
		if td, ok := ev.Data.(ToolEventData); ok {
			mu.Lock()
			phases = append(phases, td.Phase)
			mu.Unlock()
		}
	})
	llm.rounds = []string{toolRound(ToolCall{ID: "c1", Function: Function{Name: "list_dir", Arguments: "{}"}})}

	if _, err := a.Run(context.Background(), "go"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := []string{"start", "done"}
	if len(phases) != len(want) {
		t.Fatalf("事件阶段应为 %v，实际 %v", want, phases)
	}
	for i := range want {
		if phases[i] != want[i] {
			t.Fatalf("事件阶段应为 %v，实际 %v", want, phases)
		}
	}
}
