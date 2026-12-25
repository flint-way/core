package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flint-way/core/tool"
)

// fakeVerifier 可编程的验证器：控制通过/失败并记录调用次数。
type fakeVerifier struct {
	ok    bool
	calls int
}

func (f *fakeVerifier) Verify(_ context.Context, _ string) VerifyResult {
	f.calls++
	return VerifyResult{Configured: true, Command: "fake", OK: f.ok, ExitCode: map[bool]int{true: 0, false: 1}[f.ok], Output: "fake output"}
}

// realFileWriteTool 走真实磁盘写入但不经 FileSandbox 的最小工具，配合 FileHistory 钩子模拟 bootstrap 装配。
type realFileWriteTool struct {
	history interface {
		RecordBeforeWrite(string)
	}
	calls int
}

func (r *realFileWriteTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "write_file",
		Description: "writes to disk",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    map[string]any{"type": "string"},
				"content": map[string]any{"type": "string"},
			},
			"required": []string{"path", "content"},
		},
	}
}

func (r *realFileWriteTool) Execute(_ context.Context, argument string) (string, error) {
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", err
	}
	r.calls++
	if r.history != nil {
		r.history.RecordBeforeWrite(args.Path)
	}
	if err := os.WriteFile(args.Path, []byte(args.Content), 0o644); err != nil {
		return "", err
	}
	return "written " + args.Path, nil
}

func TestCommitStagedVerifiedRollsBackOnVerifyFailure(t *testing.T) {
	dir := t.TempDir()
	a := NewAgent()
	a.DisableTrace = true
	a.WorkDir = dir
	_ = a.SetPermissionMode(PermissionAuto)

	h := newTestHistory()
	wt := &realFileWriteTool{history: h}
	_ = a.Register(wt)
	a.FileHistoryMark = h.Mark
	a.FileHistoryUndoTo = h.UndoTo
	fv := &fakeVerifier{ok: false}
	a.Verifier = fv

	// 预先存在的文件，事务内会被改坏
	target := filepath.Join(dir, "x.txt")
	if err := os.WriteFile(target, []byte("ORIGINAL"), 0o644); err != nil {
		t.Fatal(err)
	}

	a.SetDryRun(true)
	res := a.executeTools(context.Background(), []ToolCall{
		{ID: "c1", Function: Function{Name: "write_file", Arguments: `{"path":"` + filepath.ToSlash(target) + `","content":"BROKEN"}`}},
	})
	if len(a.ListStaged()) != 1 || wt.calls != 0 {
		t.Fatalf("dry-run should stage without executing, staged=%d calls=%d", len(a.ListStaged()), wt.calls)
	}
	_ = res

	outcome, err := a.CommitStagedVerified(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if outcome == nil || len(outcome.Results) != 1 {
		t.Fatalf("expected 1 result, got %+v", outcome)
	}
	if fv.calls != 1 {
		t.Fatalf("verifier should run exactly once, got %d", fv.calls)
	}
	if outcome.Verify == nil || outcome.Verify.OK {
		t.Fatalf("verify should be reported as failed, got %+v", outcome.Verify)
	}
	if !outcome.RolledBack || !outcome.Results[0].RolledBack {
		t.Fatalf("commit should be marked rolled back, outcome=%+v result=%+v", outcome, outcome.Results[0])
	}
	if got := readFileT(t, target); got != "ORIGINAL" {
		t.Fatalf("file must be restored to ORIGINAL, got %q", got)
	}
	// 失败信息应进入对话上下文供模型自修
	last := a.Messages[len(a.Messages)-1]
	if last.Role != "tool" || !strings.Contains(last.Message, "预演提交已回滚") || !strings.Contains(last.Message, "fake output") {
		t.Fatalf("expected verify-failure context message, got role=%s msg=%q", last.Role, last.Message)
	}
}

func TestCommitStagedVerifiedKeepsChangesWhenVerifyPasses(t *testing.T) {
	dir := t.TempDir()
	a := NewAgent()
	a.DisableTrace = true
	a.WorkDir = dir
	_ = a.SetPermissionMode(PermissionAuto)

	h := newTestHistory()
	_ = a.Register(&realFileWriteTool{history: h})
	a.FileHistoryMark = h.Mark
	a.FileHistoryUndoTo = h.UndoTo
	a.Verifier = &fakeVerifier{ok: true}

	target := filepath.Join(dir, "y.txt")
	a.SetDryRun(true)
	_ = a.executeTools(context.Background(), []ToolCall{
		{ID: "c1", Function: Function{Name: "write_file", Arguments: `{"path":"` + filepath.ToSlash(target) + `","content":"KEPT"}`}},
	})

	outcome, err := a.CommitStagedVerified(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Verify == nil || !outcome.Verify.OK || outcome.RolledBack {
		t.Fatalf("verify should pass without rollback, got %+v", outcome)
	}
	if got := readFileT(t, target); got != "KEPT" {
		t.Fatalf("file should keep committed content, got %q", got)
	}
}

func TestCommitStagedNoVerifierKeepsLegacyBehavior(t *testing.T) {
	dir := t.TempDir()
	a := NewAgent()
	a.DisableTrace = true
	a.WorkDir = dir
	_ = a.SetPermissionMode(PermissionAuto)
	_ = a.Register(&stagedWriteTool{name: "write_file"})
	a.SetDryRun(true)
	_ = a.executeTools(context.Background(), []ToolCall{
		{ID: "c1", Function: Function{Name: "write_file", Arguments: `{"path":"a.txt","content":"x"}`}},
	})
	outcome, err := a.CommitStagedVerified(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Verify != nil {
		t.Fatalf("legacy: Verify must be nil when Verifier is not configured, got %+v", outcome.Verify)
	}
	if len(outcome.Results) != 1 || outcome.Results[0].Error != "" {
		t.Fatalf("legacy commit result unexpected: %+v", outcome.Results)
	}
}

// newTestHistory 用 tool/builtin 的真实 FileHistory（避免 agent 包测试直接 import builtin 造成依赖倒置，
// 这里用最小手写实现模拟相同语义）。
func newTestHistory() *testHistory {
	return &testHistory{}
}

type testHistory struct {
	stack []testSnap
}

type testSnap struct {
	path    string
	existed bool
	content []byte
}

func (h *testHistory) RecordBeforeWrite(p string) {
	s := testSnap{path: p}
	if b, err := os.ReadFile(p); err == nil {
		s.existed = true
		s.content = append([]byte(nil), b...)
	}
	h.stack = append(h.stack, s)
}

func (h *testHistory) Mark() int { return len(h.stack) }

func (h *testHistory) UndoTo(mark int) ([]string, []string) {
	if mark > len(h.stack) {
		mark = len(h.stack)
	}
	pending := h.stack[mark:]
	h.stack = h.stack[:mark]
	var restored, errs []string
	for i := len(pending) - 1; i >= 0; i-- {
		s := pending[i]
		if !s.existed {
			_ = os.Remove(s.path)
			restored = append(restored, "removed "+s.path)
			continue
		}
		if err := os.WriteFile(s.path, s.content, 0o644); err != nil {
			errs = append(errs, s.path+": "+err.Error())
			continue
		}
		restored = append(restored, "restored "+s.path)
	}
	return restored, errs
}

func readFileT(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
