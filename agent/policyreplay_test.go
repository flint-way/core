package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestReplayPolicyHistoryAll 写入一批历史审计，验证回放统计与变化分类。
func TestReplayPolicyHistoryAll(t *testing.T) {
	dir := t.TempDir()
	audit := filepath.Join(dir, "audit.jsonl")
	f, err := os.Create(audit)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	rows := []AuditEntry{
		{Timestamp: now.Add(-5 * time.Minute), Tool: "read_file", Tier: RiskL1Elevated, Decision: "allowed", Arguments: `{"path":"C:\\Windows\\win.ini"}`},
		{Timestamp: now.Add(-4 * time.Minute), Tool: "write_file", Tier: RiskL2Critical, Decision: "allowed", Arguments: `{"path":"C:\\tmp\\x.txt"}`},
		{Timestamp: now.Add(-3 * time.Minute), Tool: "run_command", Tier: RiskL1Elevated, Decision: "allowed", Arguments: `{"command":"go","args":"test ./..."}`},
		// 下面两条故意把历史 Tier 写错，制造 tightened / relaxed
		{Timestamp: now.Add(-2 * time.Minute), Tool: "run_command", Tier: RiskL0Safe, Decision: "allowed", Arguments: `{"command":"go","args":"test ./..."}`},    // 实际 L1 → tightened
		{Timestamp: now.Add(-1 * time.Minute), Tool: "run_command", Tier: RiskL2Critical, Decision: "denied", Arguments: `{"command":"go","args":"test ./..."}`}, // 实际 L1 → relaxed
		// 事务态记录应被跳过
		{Timestamp: now, Tool: "write_file", Tier: RiskL1Elevated, Decision: "staged", Arguments: `{"path":"a.txt"}`},
	}
	for _, r := range rows {
		b, _ := json.Marshal(r)
		if _, err := f.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	_ = f.Close()

	a := NewAgent()
	a.WorkDir = dir
	a.AuditLogPath = audit

	rep, err := a.ReplayPolicyHistory()
	if err != nil {
		t.Fatalf("ReplayPolicyHistory failed: %v", err)
	}
	if rep.Total != 5 {
		t.Fatalf("expected total 5, got %d", rep.Total)
	}
	if rep.Skipped != 1 {
		t.Fatalf("expected skipped 1, got %d", rep.Skipped)
	}
	if rep.Tightened != 1 || rep.Relaxed != 1 || rep.Unchanged != 3 {
		t.Fatalf("unexpected counts: tightened=%d relaxed=%d unchanged=%d", rep.Tightened, rep.Relaxed, rep.Unchanged)
	}

	out := FormatPolicyReplayReport(rep)
	for _, want := range []string{"策略回归回放", "收紧 1", "放宽 1", "run_command", "L0_SAFE → L1_ELEVATED"} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing %q:\n%s", want, out)
		}
	}
}

// TestReplayPolicyHistoryEmpty 没有审计文件时应返回空报告且不报错。
func TestReplayPolicyHistoryEmpty(t *testing.T) {
	a := NewAgent()
	a.WorkDir = t.TempDir()
	a.AuditLogPath = filepath.Join(t.TempDir(), "none.jsonl")
	rep, err := a.ReplayPolicyHistory()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rep.Total != 0 {
		t.Fatalf("expected empty, got %d", rep.Total)
	}
	if !strings.Contains(FormatPolicyReplayReport(rep), "暂无") {
		t.Errorf("expected empty hint, got: %s", FormatPolicyReplayReport(rep))
	}
}

// TestReplayPolicyHistoryRotatedFile 验证轮转备份 .1 也会被一并回放。
func TestReplayPolicyHistoryRotatedFile(t *testing.T) {
	dir := t.TempDir()
	audit := filepath.Join(dir, "audit.jsonl")
	older := AuditEntry{Timestamp: time.Now().Add(-time.Hour), Tool: "read_file", Tier: RiskL0Safe, Decision: "allowed", Arguments: `{"path":"README.md"}`}
	b, _ := json.Marshal(older)
	if err := os.WriteFile(audit+".1", append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	newer := AuditEntry{Timestamp: time.Now(), Tool: "read_file", Tier: RiskL0Safe, Decision: "allowed", Arguments: `{"path":"go.mod"}`}
	b, _ = json.Marshal(newer)
	if err := os.WriteFile(audit, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	a := NewAgent()
	a.WorkDir = dir
	a.AuditLogPath = audit
	rep, err := a.ReplayPolicyHistory()
	if err != nil {
		t.Fatal(err)
	}
	if rep.Total != 2 {
		t.Fatalf("expected total 2 (main + .1), got %d", rep.Total)
	}
	if rep.Diffs[0].Timestamp.After(rep.Diffs[1].Timestamp) {
		t.Errorf("diffs should be sorted oldest first")
	}
}
