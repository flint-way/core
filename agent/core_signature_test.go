package agent

import (
	"context"
	"encoding/json"
	"github.com/flint-way/core/tool"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type countingTool struct {
	name  string
	calls atomic.Int32
}

func (c *countingTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        c.name,
		Description: "test counting tool",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"a": map[string]any{"type": "integer"},
				"b": map[string]any{"type": "integer"},
			},
		},
	}
}

func (c *countingTool) Execute(_ context.Context, argument string) (string, error) {
	n := c.calls.Add(1)
	return "result:" + argument + "#" + string(rune('0'+n)), nil
}

func sseTextResponse(text string) string {
	b, _ := json.Marshal(text)
	return "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":" + string(b) + "}}]}\n\ndata: [DONE]\n\n"
}

func TestModelRouterFailoverAndCircuitBreaker(t *testing.T) {
	var primaryCalls atomic.Int32
	var secondaryCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &req)

		switch req.Model {
		case "primary-free":
			primaryCalls.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded"}}`))
		case "backup-free":
			secondaryCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(sseTextResponse("ok from backup")))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	a := NewAgent()
	a.TraceDir = t.TempDir()
	a.BaseUrl = srv.URL
	a.defaultBaseURL = srv.URL
	a.ApiKey = "test-key"
	a.defaultAPIKey = "test-key"
	a.Model = "primary-free"
	a.AvailableModels = []string{"primary-free", "backup-free"}
	a.EnableModelFailover(60 * time.Second)

	var failoverEvents []FailoverEvent
	a.Subscribe(func(ev Event) {
		if ev.Type == EventFailover {
			if fe, ok := ev.Data.(FailoverEvent); ok {
				failoverEvents = append(failoverEvents, fe)
			}
		}
	})

	out, err := a.Run(context.Background(), "hello")
	if err != nil {
		t.Fatalf("expected failover to succeed, got err: %v", err)
	}
	if out != "ok from backup" {
		t.Fatalf("unexpected output: %q", out)
	}
	if primaryCalls.Load() != 1 || secondaryCalls.Load() != 1 {
		t.Fatalf("expected 1 primary and 1 secondary call, got primary=%d secondary=%d", primaryCalls.Load(), secondaryCalls.Load())
	}
	if len(failoverEvents) != 1 || failoverEvents[0].FromModel != "primary-free" || failoverEvents[0].ToModel != "backup-free" {
		t.Fatalf("unexpected failover events: %+v", failoverEvents)
	}
	if !a.Router.IsCircuitOpen("primary-free") {
		t.Fatal("expected primary-free circuit to be open after 429")
	}

	// 验证熔断冷却期间，下一次请求直接跳过 primary-free
	a.Model = "primary-free"
	out2, err := a.Run(context.Background(), "hello again")
	if err != nil || out2 != "ok from backup" {
		t.Fatalf("expected direct route to healthy backup, got out=%q err=%v", out2, err)
	}
	if primaryCalls.Load() != 1 {
		t.Fatalf("expected primary-free to stay skipped during cooldown, got calls=%d", primaryCalls.Load())
	}
	if secondaryCalls.Load() != 2 {
		t.Fatalf("expected secondaryCalls=2, got %d", secondaryCalls.Load())
	}

	health := a.GetModelHealth()
	if len(health) < 2 {
		t.Fatalf("expected health snapshot for at least 2 models, got %+v", health)
	}
}

func TestModelRouterNoFailoverAfterPartialEmit(t *testing.T) {
	var backupCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &req)
		if req.Model == "backup-free" {
			backupCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(sseTextResponse("should not happen")))
			return
		}
		// 先输出一个 chunk 再异常断开流，模拟半截输出后断流
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// 强行劫持并关闭连接，触发读取流错误
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}
	}))
	defer srv.Close()

	a := NewAgent()
	a.TraceDir = t.TempDir()
	a.BaseUrl = srv.URL
	a.defaultBaseURL = srv.URL
	a.Model = "primary-free"
	a.AvailableModels = []string{"primary-free", "backup-free"}
	a.EnableModelFailover(60 * time.Second)

	_, err := a.RunStream(context.Background(), "hello", func(string) {})
	if err == nil {
		t.Fatal("expected error when stream breaks mid-output")
	}
	if backupCalls.Load() != 0 {
		t.Fatalf("must not failover after partial output was emitted, backupCalls=%d", backupCalls.Load())
	}
}

func TestModelRouterRoleModelForSummarize(t *testing.T) {
	var seenModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &req)
		seenModel = req.Model
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"summary ok"}}]}`))
	}))
	defer srv.Close()

	a := NewAgent()
	a.BaseUrl = srv.URL
	a.defaultBaseURL = srv.URL
	a.Model = "main-model"
	a.EnableModelFailover(60 * time.Second)
	a.Router.SetModelRole("summarize", "fast-summary-model")

	sum := &Summarizer{Agent: a}
	out, err := sum.Summarize(context.Background(), []Message{
		{Role: "user", Message: "第一轮需求"},
		{Role: "assistant", Message: "第一轮回复"},
	})
	if err != nil {
		t.Fatalf("Summarize failed: %v", err)
	}
	if out != "summary ok" || seenModel != "fast-summary-model" {
		t.Fatalf("expected summarize role model 'fast-summary-model', got model=%q out=%q", seenModel, out)
	}
}

func TestExperienceStoreCrossSessionPersistAndInject(t *testing.T) {
	globalFile := filepath.Join(t.TempDir(), "global-exp.jsonl")
	wsDir := t.TempDir()

	a1 := NewAgent()
	a1.TraceDir = t.TempDir()
	n1 := a1.EnableExperiences(globalFile, wsDir)
	if n1 != 0 {
		t.Fatalf("expected 0 initial experiences, got %d", n1)
	}

	toolImpl, err := a1.registry.GetTool("remember_lesson")
	if err != nil {
		t.Fatalf("expected remember_lesson tool to be registered: %v", err)
	}
	res, err := toolImpl.Execute(context.Background(), `{"lesson":"本项目在 Windows PowerShell 5.1 下不能使用 && 连接命令","category":"pitfall","scope":"workspace","tags":["powershell","windows"]}`)
	if err != nil {
		t.Fatalf("remember_lesson failed: %v", err)
	}
	if !strings.Contains(res, "已记住经验") {
		t.Fatalf("unexpected tool output: %s", res)
	}

	// 同内容去重更新
	_, err = a1.ExperienceStore.Remember(Experience{
		Lesson:   "本项目在 Windows PowerShell 5.1 下不能使用 && 连接命令",
		Category: "pitfall",
		Scope:    "workspace",
		Tags:     []string{"shell"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(a1.ExperienceStore.List("workspace")); got != 1 {
		t.Fatalf("expected deduplicated count=1, got %d", got)
	}

	// 新建 Agent 实例，验证跨会话持久化加载与上下文注入
	var capturedSystem []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		// 动态尾注（经验等）以 user 尾注发送以保 Prompt Cache 前缀，
		// 故按内容而非角色捕获全部消息。
		capturedSystem = nil
		for _, m := range req.Messages {
			capturedSystem = append(capturedSystem, m.Content)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sseTextResponse("done")))
	}))
	defer srv.Close()

	a2 := NewAgent()
	a2.TraceDir = t.TempDir()
	a2.BaseUrl = srv.URL
	a2.Model = "mock-free"
	n2 := a2.EnableExperiences(globalFile, wsDir)
	if n2 != 1 {
		t.Fatalf("expected 1 persisted experience on reload, got %d", n2)
	}

	if _, err := a2.Run(context.Background(), "帮我写一条 powershell 命令"); err != nil {
		t.Fatal(err)
	}
	if _, err := a2.Run(context.Background(), "再执行一次 powershell 测试"); err != nil {
		t.Fatal(err)
	}

	expSysCount := 0
	for _, s := range capturedSystem {
		if strings.Contains(s, experienceMarker) && strings.Contains(s, "PowerShell 5.1") {
			expSysCount++
		}
	}
	if expSysCount != 1 {
		t.Fatalf("expected exactly 1 injected experience tail message (no duplication), got %d (%v)", expSysCount, capturedSystem)
	}
}

func TestCheckpointSaveRestoreForkAndDiff(t *testing.T) {
	round := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		round++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sseTextResponse("reply-" + string(rune('0'+round)))))
	}))
	defer srv.Close()

	a := NewAgent()
	a.TraceDir = t.TempDir()
	a.BaseUrl = srv.URL
	a.Model = "mock-free"
	if err := a.EnableMemorySupport(t.TempDir()); err != nil {
		t.Fatal(err)
	}

	if _, err := a.Run(context.Background(), "turn 1"); err != nil {
		t.Fatal(err)
	}
	cp1 := a.SaveCheckpoint("after-turn-1")

	if _, err := a.Run(context.Background(), "turn 2"); err != nil {
		t.Fatal(err)
	}
	cp2 := a.SaveCheckpoint("after-turn-2")

	diff, err := a.DiffCheckpoints(cp1.ID, cp2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if diff.MessagesAdded != 2 || diff.UserTurnsDelta != 1 {
		t.Fatalf("unexpected diff: %+v", diff)
	}

	// 从 cp1 分叉新会话，原会话保留 2 轮，分叉会话仅 1 轮
	origID := a.CurrentSessionID()
	forkID, err := a.ForkFromCheckpoint(cp1.ID, "experiment-fork")
	if err != nil {
		t.Fatal(err)
	}
	if forkID == origID {
		t.Fatal("forked session ID must differ from original")
	}
	if countUserTurns(a.Messages) != 1 {
		t.Fatalf("expected 1 user turn in forked session, got %d", countUserTurns(a.Messages))
	}

	// 切回原会话并测试 RestoreCheckpoint（含 auto:before-restore）
	if err := a.SwitchSession(origID); err != nil {
		t.Fatal(err)
	}
	if countUserTurns(a.Messages) != 2 {
		t.Fatalf("expected 2 user turns in original session, got %d", countUserTurns(a.Messages))
	}
	cpOrig := a.SaveCheckpoint("orig-2-turns")
	if _, err := a.Run(context.Background(), "turn 3"); err != nil {
		t.Fatal(err)
	}
	if countUserTurns(a.Messages) != 3 {
		t.Fatalf("expected 3 user turns, got %d", countUserTurns(a.Messages))
	}
	if _, err := a.RestoreCheckpoint(cpOrig.ID); err != nil {
		t.Fatal(err)
	}
	if countUserTurns(a.Messages) != 2 {
		t.Fatalf("expected 2 user turns after restore, got %d", countUserTurns(a.Messages))
	}

	// 验证 auto:before-restore 存在，支持撤销回退
	var beforeRestoreID string
	for _, cp := range a.ListCheckpoints() {
		if cp.Label == "auto:before-restore" {
			beforeRestoreID = cp.ID
			break
		}
	}
	if beforeRestoreID == "" {
		t.Fatal("expected auto:before-restore checkpoint to be created")
	}
	if _, err := a.RestoreCheckpoint(beforeRestoreID); err != nil {
		t.Fatal(err)
	}
	if countUserTurns(a.Messages) != 3 {
		t.Fatalf("expected 3 user turns after undoing restore, got %d", countUserTurns(a.Messages))
	}
}

// TestTokenBudgetTruncationSavesSnapshot 验证：会话 token 预算耗尽时，
// 当前思考现场（Messages + Reasoning + Steps + tokensUsed）被保存为带
// "auto:token-trunc:" 前缀的自动检查点，trace 里留有 token_budget_snapshot 事件，
// 调大 TOKEN_BUDGET 后可用 /ckpt restore 续跑。
func TestTokenBudgetTruncationSavesSnapshot(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "text/event-stream")
		// 第 1、2 次调用返回 tool_call 驱动多步；第 3 次（restore 后续跑）返回纯文本收尾
		if calls <= 2 {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"Time\",\"arguments\":\"{}\"}}]}}]}\n\n"))
		} else {
			_, _ = w.Write([]byte(sseTextResponse("partial-thought")))
		}
		_, _ = w.Write([]byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":20,\"total_tokens\":120}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := NewAgent()
	a.TraceDir = t.TempDir()
	a.BaseUrl = srv.URL
	a.Model = "mock-free"
	a.TokenBudget = 150
	// 首轮进入循环时 tokensUsed=0 → 不截断；首轮 LLM 返回 usage 120；第二步循环开头检查 120<150 仍放行；
	// 第二次 LLM 又返回 120 → 累计 240 ≥ 150；第三步循环开头命中截断分支。
	// 让 mock 每次都返回 tool_call 以驱动多步（避免 reply 无 tool_calls 直接结束）。
	a.MaxStep = 3
	if err := a.EnableMemorySupport(t.TempDir()); err != nil {
		t.Fatal(err)
	}

	// 第 1 轮：每次 LLM 120 tokens，两次调用后累计 240 ≥ 150 → 第三步循环开头截断并保存快照
	_, err := a.Run(context.Background(), "turn 1")
	if err == nil || !strings.Contains(err.Error(), "token 预算已用尽") {
		t.Fatalf("expected token budget error, got %v", err)
	}
	if !strings.Contains(err.Error(), "思考快照已保存为检查点") {
		t.Fatalf("error should mention saved snapshot checkpoint, got %v", err)
	}
	var snapID string
	for _, cp := range a.ListCheckpoints() {
		if strings.HasPrefix(cp.Label, "auto:token-trunc:") {
			snapID = cp.ID
			if !cp.Auto {
				t.Fatal("truncation snapshot must be an auto checkpoint")
			}
			if cp.TokensUsed < 150 {
				t.Fatalf("snapshot should record tokens_used >= budget, got %d", cp.TokensUsed)
			}
			break
		}
	}
	if snapID == "" {
		t.Fatal("expected auto:token-trunc: checkpoint after budget exhausted")
	}

	// trace 里应有 token_budget_snapshot 事件指向该检查点（事件落在当轮 run 的 trace 文件里）
	var sawTrace bool
	runIDs, _ := a.ListRecentTraces(10)
	for _, rid := range runIDs {
		evs, err := a.ReadTrace(rid)
		if err != nil {
			continue
		}
		for _, ev := range evs {
			if ev.Type == "token_budget_snapshot" && strings.Contains(ev.Detail, snapID) {
				sawTrace = true
			}
		}
	}
	if !sawTrace {
		t.Fatalf("expected token_budget_snapshot trace event referencing %s", snapID)
	}

	// 调大预算 → restore 快照 → 可继续 Run
	a.TokenBudget = 100000
	if _, err := a.RestoreCheckpoint(snapID); err != nil {
		t.Fatal(err)
	}
	if len(a.Messages) == 0 || !strings.Contains(a.Messages[1].Message, "turn 1") {
		t.Fatalf("restored messages should retain the pending user turn, got %+v", a.Messages)
	}
	if _, err := a.Run(context.Background(), "turn 2"); err != nil {
		t.Fatalf("run after restore should succeed: %v", err)
	}
}

func TestToolCacheHitAndWriteInvalidation(t *testing.T) {
	a := NewAgent()
	a.TraceDir = t.TempDir()
	a.SetPermissionMode(PermissionAuto)

	ro := &countingTool{name: "read_file"}
	wr := &countingTool{name: "write_file"}
	tm := &countingTool{name: "Time"}
	_ = a.Register(ro)
	_ = a.Register(wr)
	_ = a.Register(tm)

	// 1. 首次调用 read_file -> miss 并缓存
	res1 := a.executeTools(context.Background(), []ToolCall{
		{ID: "1", Function: Function{Name: "read_file", Arguments: `{"b":2,"a":1}`}},
	})
	// 2. 相同语义不同 key 顺序 -> 命中缓存，底层不重复执行
	res2 := a.executeTools(context.Background(), []ToolCall{
		{ID: "2", Function: Function{Name: "read_file", Arguments: `{"a":1,"b":2}`}},
	})
	if ro.calls.Load() != 1 {
		t.Fatalf("expected read_file to execute once (cache hit on 2nd), got calls=%d", ro.calls.Load())
	}
	// 缓存命中结果与首次一致，但防重复会在结果前附提示前缀
	if !strings.HasPrefix(res2[0].Message, "【防重复】") || !strings.HasSuffix(res2[0].Message, res1[0].Message) {
		t.Fatalf("expected cached result with dedup hint prefix, got %q vs %q", res1[0].Message, res2[0].Message)
	}

	// 3. 执行写工具 write_file -> 使缓存失效
	_ = a.executeTools(context.Background(), []ToolCall{
		{ID: "3", Function: Function{Name: "write_file", Arguments: `{"a":1}`}},
	})
	// 4. 再次调用 read_file -> 缓存已失效，重新执行；写后重读合法，不应再带防重复提示
	res4 := a.executeTools(context.Background(), []ToolCall{
		{ID: "4", Function: Function{Name: "read_file", Arguments: `{"a":1,"b":2}`}},
	})
	if ro.calls.Load() != 2 {
		t.Fatalf("expected read_file to re-execute after write invalidation, got calls=%d", ro.calls.Load())
	}
	if strings.Contains(res4[0].Message, "【防重复】") {
		t.Fatalf("expected no dedup hint after write invalidation, got %q", res4[0].Message)
	}

	// 5. 非缓存工具 Time 每次都执行
	_ = a.executeTools(context.Background(), []ToolCall{
		{ID: "5", Function: Function{Name: "Time", Arguments: `{}`}},
	})
	_ = a.executeTools(context.Background(), []ToolCall{
		{ID: "6", Function: Function{Name: "Time", Arguments: `{}`}},
	})
	if tm.calls.Load() != 2 {
		t.Fatalf("expected Time tool to bypass cache, got calls=%d", tm.calls.Load())
	}

	stats := a.ToolCacheStats()
	if stats.Hits != 1 || stats.Invalidations != 1 {
		t.Fatalf("unexpected cache stats: %+v", stats)
	}
}
