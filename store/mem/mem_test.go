package mem

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/flint-way/core/store"
)

func TestMemBundleAllStores(t *testing.T) {
	ctx := context.Background()
	b := NewBundle()
	defer b.Close()

	// SessionStore
	if err := b.Sessions.Create(ctx, &store.SessionRecord{ID: "s1", Title: "test", Model: "gpt-5"}); err != nil {
		t.Fatalf("Create session: %v", err)
	}
	if err := b.Sessions.AppendMessage(ctx, &store.MessageRecord{ID: "m1", SessionID: "s1", Seq: 1, Role: "user", Message: "hi"}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	msgs, err := b.Sessions.GetMessages(ctx, "s1")
	if err != nil || len(msgs) != 1 || msgs[0].Message != "hi" {
		t.Fatalf("GetMessages: got %v, err=%v", msgs, err)
	}
	if err := b.Sessions.SetSummary(ctx, "s1", "sum"); err != nil {
		t.Fatalf("SetSummary: %v", err)
	}
	sess, err := b.Sessions.Get(ctx, "s1")
	if err != nil || sess.Summary != "sum" {
		t.Fatalf("Get session: %+v, err=%v", sess, err)
	}

	// RunStore & MilestoneStore
	if err := b.Runs.Create(ctx, &store.RunRecord{ID: "r1", SessionID: "s1", Status: store.RunStatusRunning, StepIndex: 1}); err != nil {
		t.Fatalf("Create run: %v", err)
	}
	if err := b.Milestones.Save(ctx, &store.MilestoneRecord{ID: "ms1", RunID: "r1", Seq: 1, Title: "M1", Status: store.MilestoneStatusActive}); err != nil {
		t.Fatalf("Save milestone: %v", err)
	}
	if err := b.Milestones.UpdateStatus(ctx, "ms1", store.MilestoneStatusCompleted, `{"ok":true}`); err != nil {
		t.Fatalf("UpdateStatus milestone: %v", err)
	}

	// CheckpointStore
	if err := b.Checkpoints.Save(ctx, &store.CheckpointRecord{ID: "cp1", SessionID: "s1", RunID: "r1", Label: "init", MsgSeq: 1}); err != nil {
		t.Fatalf("Save checkpoint: %v", err)
	}
	cps, err := b.Checkpoints.ListBySession(ctx, "s1")
	if err != nil || len(cps) != 1 {
		t.Fatalf("ListBySession checkpoints: %v, err=%v", cps, err)
	}

	// ExperienceStore
	if err := b.Experiences.Save(ctx, &store.ExperienceRecord{
		ID: "e1", Scope: "project", Category: "git", Status: store.ExperienceStatusDraft,
		Title: "Avoid force push", Content: "Never force push main branch", Tags: []string{"git"},
	}); err != nil {
		t.Fatalf("Save experience: %v", err)
	}
	if err := b.Experiences.UpdateStatus(ctx, "e1", store.ExperienceStatusVerified); err != nil {
		t.Fatalf("UpdateStatus exp: %v", err)
	}
	if err := b.Experiences.RecordFeedback(ctx, "e1", true); err != nil {
		t.Fatalf("RecordFeedback: %v", err)
	}
	found, err := b.Experiences.Search(ctx, "force push", "project", store.ExperienceStatusVerified, 10)
	if err != nil || len(found) != 1 || found[0].HitCount != 1 {
		t.Fatalf("Search exp: %+v, err=%v", found, err)
	}

	// TaskBoardStore CAS
	if err := b.TaskBoard.CreateTask(ctx, &store.BoardTaskRecord{ID: "t1", RootRunID: "r1", Title: "build"}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := b.TaskBoard.ClaimTask(ctx, "t1", "agent-a", 1); err != nil {
		t.Fatalf("ClaimTask agent-a: %v", err)
	}
	if err := b.TaskBoard.ClaimTask(ctx, "t1", "agent-b", 1); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected ErrConflict for stale version, got %v", err)
	}

	// MailboxStore
	if err := b.Mailbox.Send(ctx, &store.AgentMessageRecord{ID: "msg1", RootRunID: "r1", FromAgent: "a", ToAgent: "b", Kind: "note", Payload: "done"}); err != nil {
		t.Fatalf("Send mailbox: %v", err)
	}
	pending, err := b.Mailbox.ListPending(ctx, "b", 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("ListPending: %v, err=%v", pending, err)
	}
	if err := b.Mailbox.Ack(ctx, "msg1"); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	pending2, _ := b.Mailbox.ListPending(ctx, "b", 10)
	if len(pending2) != 0 {
		t.Fatalf("expected 0 pending after ack, got %d", len(pending2))
	}

	// EvalStore, AuditSink, TraceSink
	if err := b.Evals.SaveRun(ctx, &store.EvalRunRecord{ID: "er1", SuiteID: "suite", PassRate: 1.0}); err != nil {
		t.Fatalf("SaveRun eval: %v", err)
	}
	if err := b.Evals.SaveResult(ctx, &store.EvalResultRecord{ID: "res1", EvalRunID: "er1", CaseID: "c1", Passed: true}); err != nil {
		t.Fatalf("SaveResult eval: %v", err)
	}
	if err := b.Audit.Write(ctx, &store.AuditRecord{ID: "a1", RunID: "r1", ToolName: "bash", RiskTier: "L2", Decision: "allow", ArgsMasked: "ls -la"}); err != nil {
		t.Fatalf("Audit Write: %v", err)
	}
	audits, err := b.Audit.Query(ctx, store.AuditQuery{Keyword: "bash"})
	if err != nil || len(audits) != 1 {
		t.Fatalf("Audit Query: %v, err=%v", audits, err)
	}
	if err := b.Traces.Write(ctx, &store.TraceRecord{ID: "tr1", RunID: "r1", Step: 1, EventType: "tool_start"}); err != nil {
		t.Fatalf("Trace Write: %v", err)
	}
	traces, err := b.Traces.ListByRun(ctx, "r1")
	if err != nil || len(traces) != 1 {
		t.Fatalf("Trace ListByRun: %v, err=%v", traces, err)
	}
}

func TestMemConcurrentTaskClaim(t *testing.T) {
	ctx := context.Background()
	b := NewBundle()
	if err := b.TaskBoard.CreateTask(ctx, &store.BoardTaskRecord{ID: "t-race", RootRunID: "r1", Title: "race"}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			err := b.TaskBoard.ClaimTask(ctx, "t-race", "agent", 1)
			if err == nil {
				mu.Lock()
				winners++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if winners != 1 {
		t.Fatalf("expected exactly 1 CAS winner, got %d", winners)
	}
}
