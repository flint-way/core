package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/flint-way/core/tool"
)

type replayStubTool struct {
	name      string
	mutatesFS bool
	fn        func(ctx context.Context, arg string) (string, error)
}

func (r *replayStubTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{Name: r.name, Description: r.name, Parameters: map[string]any{"type": "object"}}
}
func (r *replayStubTool) Metadata() tool.ToolMetadata {
	if r.mutatesFS {
		return tool.ToolMetadata{Category: tool.CategoryWrite, SideEffect: true, MutatesFS: true}
	}
	return tool.ToolMetadata{Category: tool.CategoryRead, ReadOnly: true}
}
func (r *replayStubTool) Execute(ctx context.Context, arg string) (string, error) {
	return r.fn(ctx, arg)
}

// textRound 构造一轮“模型直接返回文本”的 SSE 数据（回放测试用）。
func textRound(content string) string {
	return "data: {\"choices\":[{\"delta\":{\"content\":\"" + content + "\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
}

// TestReplayChildInheritsConfigButIsIsolated 验证回放子 Agent：继承模型/客户端/工作目录，
// 不继承记忆/RAG/子智能体，Metrics/Cost 独立。
func TestReplayChildInheritsConfigButIsIsolated(t *testing.T) {
	a := newTestAgent(t)
	a.WorkDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(a.WorkDir, "note.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := a.Register(&stubTool{name: "calc"}); err != nil {
		t.Fatal(err)
	}
	if err := a.EnableMultiAgent(); err != nil {
		t.Fatalf("EnableMultiAgent failed: %v", err)
	}
	a.EnableRAGSupport(context.Background(), a.WorkDir) // 若 RAG 已启用，子 Agent 不应继承

	child, err := a.newReplayChild(ReplayOptions{})
	if err != nil {
		t.Fatalf("newReplayChild failed: %v", err)
	}

	if child.Model != a.Model || child.BaseUrl != a.BaseUrl || child.ApiKey != a.ApiKey {
		t.Errorf("child config mismatch: model=%s baseUrl=%s", child.Model, child.BaseUrl)
	}
	if child.WorkDir != a.WorkDir {
		t.Errorf("child WorkDir = %q, want %q", child.WorkDir, a.WorkDir)
	}
	if child.Metrics == a.Metrics {
		t.Error("child Metrics must be independent from parent")
	}
	// 无人值守隔离：Auto 权限、无审批钩子、不继承会话白名单、独立审计日志
	if child.PermissionMode != PermissionAuto {
		t.Errorf("child PermissionMode = %q, want auto", child.PermissionMode)
	}
	if child.GetInteractionHandler() != nil {
		t.Error("child must not inherit approval hooks")
	}
	if len(child.sessionAllowed) != 0 {
		t.Errorf("child sessionAllowed should be empty, got %v", child.sessionAllowed)
	}
	if child.AuditLogPath == a.AuditLogPath {
		t.Error("child should use its own audit log")
	}
	if child.registry == nil || len(child.registry.GetAllTools()) == 0 {
		t.Error("child should inherit normal tools")
	}
	for name := range child.registry.GetAllTools() {
		if name == "researcher" || name == "coder" || name == "reviewer" {
			t.Errorf("replay child should not inherit SubAgentTool %q", name)
		}
	}
	if !child.DisableTrace {
		t.Error("replay child must have DisableTrace=true (avoid polluting traces)")
	}
	// 变体参数生效
	variant, err := a.newReplayChild(ReplayOptions{Model: "other-model", SystemPrompt: "be terse", ToolSet: []string{"calc"}, MaxSteps: 7})
	if err != nil {
		t.Fatalf("newReplayChild(variant) failed: %v", err)
	}
	if variant.Model != "other-model" {
		t.Errorf("variant Model = %q, want other-model", variant.Model)
	}
	if variant.MaxStep != 7 {
		t.Errorf("variant MaxStep = %d, want 7", variant.MaxStep)
	}
	if variant.SystemPrompt != "be terse" {
		t.Errorf("variant SystemPrompt = %q", variant.SystemPrompt)
	}
	if len(variant.registry.GetAllTools()) != 1 {
		t.Errorf("variant tool set should be restricted to [calc], got %v", variant.registry.GetAllTools())
	}
}

// TestReplayRecordGetRoundtrip 验证回放结果落盘 / 读取 / 列表。
func TestReplayRecordGetRoundtrip(t *testing.T) {
	a := newTestAgent(t)
	a.TraceDir = t.TempDir()

	res := ReplayResult{
		ReplayID:  "rp-1-run",
		OriginRun: "run",
		Task:      "do x",
		Model:     "m",
		Steps:     3,
		Tokens:    42,
		CostUSD:   0.001,
		ToolSeq:   []string{"read_file", "edit_file", "read_file"},
	}
	a.RecordReplay(res)

	ids := a.ListReplays(10)
	if len(ids) != 1 || ids[0] != "rp-1-run" {
		t.Fatalf("ListReplays = %v, want [rp-1-run]", ids)
	}
	got, ok := a.GetReplay("rp-1-run")
	if !ok {
		t.Fatal("GetReplay not found")
	}
	if got.Task != "do x" || got.Steps != 3 || len(got.ToolSeq) != 3 {
		t.Errorf("roundtrip mismatch: %+v", got)
	}
	if _, ok := a.GetReplay("../etc/passwd"); ok {
		t.Error("GetReplay must reject unsafe ids")
	}
}

// TestDiffReplaysAndOriginProjection 验证 diff 算法与原始 run 投影。
func TestDiffReplaysAndOriginProjection(t *testing.T) {
	x := ReplayResult{ReplayID: "a", ToolSeq: []string{"read_file", "edit_file", "read_file"}, FilesTouched: []string{"x.go"}, Steps: 3, Tokens: 100, CostUSD: 0.01, StopReason: "stop", Answer: "hello world foo bar"}
	y := ReplayResult{ReplayID: "b", ToolSeq: []string{"read_file", "write_file"}, FilesTouched: []string{"x.go", "y.go"}, Steps: 2, Tokens: 80, CostUSD: 0.02, StopReason: "stop", Answer: "hello world foo qux"}

	d := DiffReplays(x, y)
	if d.DivergeStep != 2 {
		t.Errorf("DivergeStep = %d, want 2", d.DivergeStep)
	}
	if d.SameFiles {
		t.Error("SameFiles should be false")
	}
	if len(d.FilesOnlyB) != 1 || d.FilesOnlyB[0] != "y.go" {
		t.Errorf("FilesOnlyB = %v", d.FilesOnlyB)
	}
	if d.StepsDelta != -1 || d.TokensDelta != -20 {
		t.Errorf("deltas: steps=%d tokens=%d", d.StepsDelta, d.TokensDelta)
	}
	if !d.SameStopReason {
		t.Error("SameStopReason should be true")
	}
	if d.AnswerSimilarity <= 0 || d.AnswerSimilarity > 1 {
		t.Errorf("AnswerSimilarity = %f", d.AnswerSimilarity)
	}

	// 原始 run 投影（runCtrl 由 NewAgent 初始化；直接改 runID 即可定向 trace 文件）
	a := newTestAgent(t)
	a.TraceDir = t.TempDir()
	// 模拟一次 run 的 trace 文件：以 RunID 显式落盘（RecordTrace 在 runCtrl 为 nil 时写 general.jsonl）
	a.RecordTrace(TraceEvent{Type: "user_prompt", Status: "ok", Detail: "do x", RunID: "origin-run"})
	a.RecordTrace(TraceEvent{Type: "cost", Status: "ok", Detail: `{"phase":"billed","request_cost":0.005,"session_cost":0.005,"run_cost":0.005}`, RunID: "origin-run"})
	a.RecordTrace(TraceEvent{Type: "llm_response", Status: "ok", Tokens: 15, RunID: "origin-run"})
	a.RecordTrace(TraceEvent{Type: "tool_completed", Status: "ok", Tool: "read_file", RunID: "origin-run"})
	a.RecordTrace(TraceEvent{Type: "tool_completed", Status: "ok", Tool: "edit_file", Detail: `{"path":"x.go"}`, RunID: "origin-run"})
	a.RecordTrace(TraceEvent{Type: "run_finished", Status: "ok", StopReason: "stop", RunID: "origin-run"})

	proj, err := a.OriginRunAsReplay("origin-run")
	if err != nil {
		t.Fatalf("OriginRunAsReplay failed: %v", err)
	}
	if proj.Tokens != 15 || proj.CostUSD != 0.005 {
		t.Errorf("projection tokens=%d cost=%f", proj.Tokens, proj.CostUSD)
	}
	if len(proj.ToolSeq) != 2 || proj.ToolSeq[1] != "edit_file" {
		t.Errorf("projection ToolSeq = %v", proj.ToolSeq)
	}

	dd, err := a.ReplayDiffOrigin(ReplayResult{ReplayID: "rp", OriginRun: "origin-run", ToolSeq: []string{"read_file"}})
	if err != nil {
		t.Fatalf("ReplayDiffOrigin failed: %v", err)
	}
	// ReplayDiffOrigin：A = 原始 run 投影，B = 回放
	if dd.A != "origin-run" || dd.B != "rp" {
		t.Errorf("diff ids = %s / %s", dd.A, dd.B)
	}
	// 原始 ToolSeq=[read_file edit_file]，回放=[read_file]：第 2 步分叉，edit_file 仅 A 有
	if dd.DivergeStep != 2 {
		t.Errorf("DivergeStep = %d, want 2 (second tool differs)", dd.DivergeStep)
	}
	if len(dd.ToolSeqOnlyA) != 1 || dd.ToolSeqOnlyA[0] != "edit_file" {
		t.Errorf("ToolSeqOnlyA = %v", dd.ToolSeqOnlyA)
	}
}

// toolRoundIdx 与 toolRound 相同，但每个 tool_call 使用独立 index（流解析器按 index 拼接参数，
// 同 index 的多个 call 会被合并成一个名字；回放测试需要两个独立调用）。
func toolRoundIdx(calls ...ToolCall) string {
	var b strings.Builder
	for i, c := range calls {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"index":` + strconv.Itoa(i) + `,"id":"` + c.ID + `","type":"function","function":{"name":"` + c.Function.Name + `","arguments":"` + strings.ReplaceAll(c.Function.Arguments, `"`, `\"`) + `"}}`)
	}
	return "data: {\"choices\":[{\"delta\":{\"tool_calls\":[" + b.String() + "]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"
}

// TestReplayTraceToolDenyUnattendedL2 验证：无人值守回放中，L2 极高危工具因无审批通道被默认拒绝，
// 而 L1 工具在 Auto 模式下自动放行（不需要人工介入）。
func TestReplayTraceToolDenyUnattendedL2(t *testing.T) {
	// 模拟：模型先 write_file（L1，自动放行）→ 再 delete_file（L2，被拒）→ 回合结束
	llm := &scriptedLLM{rounds: []string{
		toolRoundIdx(
			ToolCall{ID: "w", Function: Function{Name: "write_file", Arguments: `{"path":"a.txt","content":"hi"}`}},
			ToolCall{ID: "d", Function: Function{Name: "delete_file", Arguments: `{"path":"a.txt"}`}},
		),
		textRound("done"),
	}}
	a := newScriptedAgent(t, llm)
	a.WorkDir = t.TempDir()
	a.TraceDir = t.TempDir()
	_ = a.Register(&replayStubTool{
		name:      "write_file",
		mutatesFS: true,
		fn: func(_ context.Context, arg string) (string, error) {
			var p struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}
			if err := json.Unmarshal([]byte(arg), &p); err != nil {
				return "", err
			}
			if err := os.WriteFile(filepath.Join(a.WorkDir, p.Path), []byte(p.Content), 0o644); err != nil {
				return "", err
			}
			return "ok", nil
		},
	})
	_ = a.Register(&replayStubTool{
		name:      "delete_file",
		mutatesFS: true,
		fn: func(_ context.Context, arg string) (string, error) {
			var p struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal([]byte(arg), &p); err != nil {
				return "", err
			}
			return "ok", os.Remove(filepath.Join(a.WorkDir, p.Path))
		},
	})
	a.SetInteractionHandler(InteractionFuncs{
		OnConfirmTool: func(_ context.Context, _ ToolCall) (bool, string) {
			t.Error("parent approval hook must not be reachable from replay child")
			return false, "unreachable"
		},
	})
	a.RecordTrace(TraceEvent{Type: "user_prompt", Status: "ok", Detail: "write then delete", RunID: "l2-run"})

	res, err := a.ReplayTrace(context.Background(), "l2-run", ReplayOptions{})
	if err != nil {
		t.Fatalf("ReplayTrace failed: %v", err)
	}
	if res.StopReason != "stop" {
		t.Errorf("StopReason = %s, want stop", res.StopReason)
	}
	if strings.Join(res.ToolSeq, ",") != "write_file,delete_file" {
		t.Fatalf("ToolSeq = %v, want [write_file delete_file]", res.ToolSeq)
	}
	// write 落盘成功；delete 被拒，文件仍在
	if _, err := os.Stat(filepath.Join(a.WorkDir, "a.txt")); err != nil {
		t.Errorf("write_file should have succeeded in replay (L1 auto-approved): %v", err)
	}
	// L2 拒绝应记入回放子 Agent 的独立审计日志
	auditPath := filepath.Join(a.TraceDir, "replays", "audit.jsonl")
	data, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("replay audit log not written: %v", err)
	}
	if !strings.Contains(string(data), `"decision":"denied"`) || !strings.Contains(string(data), "delete_file") {
		t.Errorf("audit log missing L2 denial: %s", data)
	}
}

// TestReplayTraceRunsEndToEndWithMockLLM 验证完整回放链路：读 trace → 构造子 Agent → 跑 mock LLM → 落盘 → 列表。
func TestReplayTraceRunsEndToEndWithMockLLM(t *testing.T) {
	llm := &scriptedLLM{rounds: []string{textRound("replayed answer")}}
	a := newScriptedAgent(t, llm)
	a.WorkDir = t.TempDir()
	a.TraceDir = t.TempDir()
	_ = a.Register(&replayStubTool{
		name: "read_file",
		fn:   func(_ context.Context, _ string) (string, error) { return "ok", nil },
	})
	a.RecordTrace(TraceEvent{Type: "user_prompt", Status: "ok", Detail: "just answer", RunID: "e2e-run"})

	res, err := a.ReplayTrace(context.Background(), "e2e-run", ReplayOptions{})
	if err != nil {
		t.Fatalf("ReplayTrace failed: %v", err)
	}
	if res.OriginRun != "e2e-run" || res.Task != "just answer" {
		t.Errorf("res = %+v", res)
	}
	if !strings.Contains(res.Answer, "replayed answer") {
		t.Errorf("Answer = %q", res.Answer)
	}
	if ids := a.ListReplays(5); len(ids) != 1 || ids[0] != res.ReplayID {
		t.Errorf("ListReplays = %v, want [%s]", ids, res.ReplayID)
	}
	if _, ok := a.GetReplay(res.ReplayID); !ok {
		t.Error("GetReplay should find the persisted replay")
	}
}

// TestReplayTraceMissingTask 验证轨迹无 user_prompt 时报错而不是 panic。
func TestReplayTraceMissingTask(t *testing.T) {
	a := newTestAgent(t)
	a.TraceDir = t.TempDir()
	a.RecordTrace(TraceEvent{Type: "step", Status: "ok", RunID: "empty-run"})

	_, err := a.ReplayTrace(context.Background(), "empty-run", ReplayOptions{})
	if err == nil {
		t.Fatal("expected error for trace without user task")
	}
	if !strings.Contains(err.Error(), "未找到用户任务") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestUserPromptTraceKeptLong 验证 user_prompt 事件不被 512 字节截断。
func TestUserPromptTraceKeptLong(t *testing.T) {
	a := newTestAgent(t)
	a.TraceDir = t.TempDir()
	long := strings.Repeat("任务", 600) // 3600 bytes > 512
	a.RecordTrace(TraceEvent{Type: "user_prompt", Status: "ok", Detail: long, RunID: "long-run"})
	evs, err := a.ReadTrace("long-run")
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Type == "user_prompt" {
			if len([]byte(ev.Detail)) < 3600 {
				t.Errorf("user_prompt truncated: %d bytes", len([]byte(ev.Detail)))
			}
			return
		}
	}
	t.Fatal("user_prompt event not recorded")
}

// TestReplayResultJSONShape 验证落盘 JSON 字段名（前端 types.ts 依赖）。
func TestReplayResultJSONShape(t *testing.T) {
	b, _ := json.Marshal(ReplayResult{ReplayID: "r", OriginRun: "o", Steps: 1})
	s := string(b)
	for _, key := range []string{"replay_id", "origin_run", "steps", "tokens", "cost_usd", "stop_reason", "tool_seq", "files_touched"} {
		if !strings.Contains(s, `"`+key+`"`) {
			t.Errorf("JSON missing key %q: %s", key, s)
		}
	}
}
