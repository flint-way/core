package sqlite

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flint-way/core/store"
	"github.com/flint-way/core/types"
)

func TestSQLiteAllStoresAndPersistence(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "flintway.db")
	auditJSONL := filepath.Join(tmpDir, "audit.jsonl")
	traceDir := filepath.Join(tmpDir, "traces")

	st, err := Open(dbPath, WithAuditJSONL(auditJSONL), WithTraceJSONL(traceDir))
	if err != nil {
		t.Fatalf("Open sqlite: %v", err)
	}
	b := st.Bundle()

	// Session + Messages
	if err := b.Sessions.Create(ctx, &store.SessionRecord{ID: "s1", Title: "SQLite Session", WorkDir: tmpDir, Model: "claude-4"}); err != nil {
		t.Fatalf("Create session: %v", err)
	}
	if err := b.Sessions.AppendMessage(ctx, &store.MessageRecord{
		ID: "m1", SessionID: "s1", Seq: 1, Role: "user", Message: "hello",
		Attachments: []types.Attachment{{Kind: types.AttachmentKindText, Name: "a.txt", Text: "abc"}},
	}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	// Run + Milestone + Checkpoint
	if err := b.Runs.Create(ctx, &store.RunRecord{ID: "r1", SessionID: "s1", Status: store.RunStatusPaused, StepIndex: 3}); err != nil {
		t.Fatalf("Create run: %v", err)
	}
	if err := b.Milestones.Save(ctx, &store.MilestoneRecord{
		ID: "ms1", RunID: "r1", Seq: 1, Title: "Phase 1", Goal: "Build store",
		Preconditions: []string{"init"}, ExitCriteria: []string{"go test passes"}, Status: store.MilestoneStatusActive,
	}); err != nil {
		t.Fatalf("Save milestone: %v", err)
	}
	if err := b.Checkpoints.Save(ctx, &store.CheckpointRecord{ID: "cp1", SessionID: "s1", RunID: "r1", Label: "step3", MsgSeq: 1}); err != nil {
		t.Fatalf("Save checkpoint: %v", err)
	}

	// Experience + FTS5
	if err := b.Experiences.Save(ctx, &store.ExperienceRecord{
		ID: "exp1", Scope: "global", Category: "sqlite", Status: store.ExperienceStatusVerified,
		Title: "Enable WAL mode", Content: "Always enable WAL journal mode for concurrent reads", Tags: []string{"sqlite", "wal"},
	}); err != nil {
		t.Fatalf("Save experience: %v", err)
	}
	if err := b.Experiences.RecordFeedback(ctx, "exp1", true); err != nil {
		t.Fatalf("RecordFeedback: %v", err)
	}
	foundExp, err := b.Experiences.Search(ctx, "WAL", "global", store.ExperienceStatusVerified, 5)
	if err != nil || len(foundExp) != 1 || foundExp[0].HitCount != 1 {
		t.Fatalf("FTS5 Search experience: got %+v, err=%v", foundExp, err)
	}

	// TaskBoard CAS
	if err := b.TaskBoard.CreateTask(ctx, &store.BoardTaskRecord{ID: "t1", RootRunID: "r1", Title: "implement", Deps: []string{}}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := b.TaskBoard.ClaimTask(ctx, "t1", "coder-1", 1); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	if err := b.TaskBoard.ClaimTask(ctx, "t1", "coder-2", 1); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected ErrConflict, got %v", err)
	}

	// Mailbox
	if err := b.Mailbox.Send(ctx, &store.AgentMessageRecord{ID: "am1", RootRunID: "r1", FromAgent: "coder-1", ToAgent: "reviewer-1", Kind: "review", Payload: "PR ready"}); err != nil {
		t.Fatalf("Send mailbox: %v", err)
	}

	// Eval
	if err := b.Evals.SaveRun(ctx, &store.EvalRunRecord{ID: "er1", SuiteID: "core-v2", PassRate: 1.0, TotalTokens: 1200, TotalCostUSD: 0.02}); err != nil {
		t.Fatalf("SaveRun eval: %v", err)
	}
	if err := b.Evals.SaveResult(ctx, &store.EvalResultRecord{ID: "eres1", EvalRunID: "er1", CaseID: "case-1", Passed: true, Tokens: 1200, CostUSD: 0.02}); err != nil {
		t.Fatalf("SaveResult eval: %v", err)
	}

	// Audit (FTS5 + JSONL) & Trace (JSONL)
	if err := b.Audit.Write(ctx, &store.AuditRecord{ID: "au1", RunID: "r1", ToolName: "run_command", RiskTier: "L2", Decision: "allow", ArgsMasked: "go test ./..."}); err != nil {
		t.Fatalf("Audit Write: %v", err)
	}
	audits, err := b.Audit.Query(ctx, store.AuditQuery{Keyword: "run_command"})
	if err != nil || len(audits) != 1 {
		t.Fatalf("Audit FTS5 Query: got %+v, err=%v", audits, err)
	}
	if err := b.Traces.Write(ctx, &store.TraceRecord{ID: "tr1", RunID: "r1", Step: 1, EventType: "content_delta", PayloadJSON: `{"text":"ok"}`}); err != nil {
		t.Fatalf("Trace Write: %v", err)
	}

	if err := b.Close(); err != nil {
		t.Fatalf("Close sqlite: %v", err)
	}

	// Verify JSONL exports
	auditData, err := os.ReadFile(auditJSONL)
	if err != nil || !strings.Contains(string(auditData), "run_command") {
		t.Fatalf("audit JSONL missing: err=%v, data=%s", err, string(auditData))
	}
	traceData, err := os.ReadFile(filepath.Join(traceDir, "r1.jsonl"))
	if err != nil || !strings.Contains(string(traceData), "content_delta") {
		t.Fatalf("trace JSONL missing: err=%v, data=%s", err, string(traceData))
	}

	// Reopen DB and verify durability across process restart
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Reopen sqlite: %v", err)
	}
	defer st2.Close()
	b2 := st2.Bundle()

	msgs, err := b2.Sessions.GetMessages(ctx, "s1")
	if err != nil || len(msgs) != 1 || len(msgs[0].Attachments) != 1 {
		t.Fatalf("Reopened GetMessages: got %+v, err=%v", msgs, err)
	}
	runRec, err := b2.Runs.Get(ctx, "r1")
	if err != nil || runRec.Status != store.RunStatusPaused || runRec.StepIndex != 3 {
		t.Fatalf("Reopened Run: got %+v, err=%v", runRec, err)
	}
	evalRes, err := b2.Evals.ListResults(ctx, "er1")
	if err != nil || len(evalRes) != 1 || !evalRes[0].Passed {
		t.Fatalf("Reopened EvalResults: got %+v, err=%v", evalRes, err)
	}
}
