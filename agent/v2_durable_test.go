package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flint-way/core/provider"
	"github.com/flint-way/core/scheduler"
	"github.com/flint-way/core/store"
	"github.com/flint-way/core/store/sqlite"
)

func TestV2DurableRunPauseAndCrossProcessResume(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "durable.db")

	var modelCalls atomic.Int32
	var secondInput string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := modelCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ms1-done\"}}]}\n\n")
		} else {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ms2-done\"}}]}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	// 进程 A：执行 Milestone 1 后触发 PauseRun
	st1, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("Open sqlite 1: %v", err)
	}
	var agA *Agent
	agA, err = New(
		WithModel("gpt-5"),
		WithProviders(provider.NewOpenAI(provider.OpenAIConfig{BaseURL: srv.URL, APIKey: "k"})),
		WithStores(st1.Bundle()),
		WithRunMiddleware(func(next RunNext) RunNext {
			return func(rCtx context.Context, req *RunRequest) (*RunResult, error) {
				res, err := next(rCtx, req)
				// Milestone 1 执行完后发出协作暂停
				_ = agA.PauseRun(rCtx, "run-durable-1")
				return res, err
			}
		}),
	)
	if err != nil {
		t.Fatalf("New agA: %v", err)
	}

	rec1, err := agA.StartDurableRun(ctx, DurableRunOptions{
		RunID:     "run-durable-1",
		SessionID: "sess-durable-1",
		Input:     "build and verify",
		Milestones: []MilestoneSpec{
			{ID: "ms-1", Title: "Design", Goal: "Write design"},
			{ID: "ms-2", Title: "Verify", Goal: "Run tests"},
		},
	})
	if err != nil {
		t.Fatalf("StartDurableRun failed: %v", err)
	}
	if rec1.Status != store.RunStatusPaused || rec1.StepIndex != 1 {
		t.Fatalf("expected Paused at StepIndex=1, got status=%s step=%d", rec1.Status, rec1.StepIndex)
	}
	_ = agA.Close()

	// 进程 B：重开 SQLite + 全新 Agent 实例从断点 ResumeRun
	st2, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("Open sqlite 2: %v", err)
	}
	agB, err := New(
		WithModel("gpt-5"),
		WithProviders(provider.NewOpenAI(provider.OpenAIConfig{BaseURL: srv.URL, APIKey: "k"})),
		WithStores(st2.Bundle()),
		WithRunMiddleware(func(next RunNext) RunNext {
			return func(rCtx context.Context, req *RunRequest) (*RunResult, error) {
				secondInput = req.Input
				return next(rCtx, req)
			}
		}),
	)
	if err != nil {
		t.Fatalf("New agB: %v", err)
	}
	defer agB.Close()

	rec2, err := agB.ResumeRun(ctx, "run-durable-1")
	if err != nil {
		t.Fatalf("ResumeRun failed: %v", err)
	}
	if rec2.Status != store.RunStatusCompleted || rec2.StepIndex != 2 {
		t.Fatalf("expected Completed at StepIndex=2, got status=%s step=%d", rec2.Status, rec2.StepIndex)
	}
	if modelCalls.Load() != 2 {
		t.Fatalf("expected exactly 2 model calls across pause/resume, got %d", modelCalls.Load())
	}
	if !strings.Contains(secondInput, "ms1-done") || !strings.Contains(secondInput, "Verify") {
		t.Fatalf("expected Milestone 2 prompt to contain HandoffSummary from ms1, got %q", secondInput)
	}

	_, milestones, err := agB.GetRunState(ctx, "run-durable-1")
	if err != nil || len(milestones) != 2 {
		t.Fatalf("GetRunState failed: %v", err)
	}
	if milestones[0].Status != store.MilestoneStatusCompleted || milestones[1].Status != store.MilestoneStatusCompleted {
		t.Fatalf("expected both milestones completed: %+v", milestones)
	}
}

func TestV2ScheduleRunWakeupAndTransitions(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"woken-up-ok\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	var ag *Agent
	ag, err = New(
		WithModel("gpt-5"),
		WithProviders(provider.NewOpenAI(provider.OpenAIConfig{BaseURL: srv.URL, APIKey: "k"})),
		WithStores(st.Bundle()),
		WithRunMiddleware(func(next RunNext) RunNext {
			return func(rCtx context.Context, req *RunRequest) (*RunResult, error) {
				if strings.Contains(req.Input, "[Milestone 1: Step 1]") {
					_ = ag.PauseRun(rCtx, "run-sched-1")
				}
				return next(rCtx, req)
			}
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()

	rec, err := ag.StartDurableRun(ctx, DurableRunOptions{
		RunID:     "run-sched-1",
		SessionID: "sess-sched-1",
		Milestones: []MilestoneSpec{
			{ID: "s1", Title: "Step 1", Goal: "First"},
			{ID: "s2", Title: "Step 2", Goal: "Second"},
		},
	})
	if err != nil || rec.Status != store.RunStatusPaused {
		t.Fatalf("expected initial pause, got %+v err=%v", rec, err)
	}

	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	sched := scheduler.New(func(sCtx context.Context, job scheduler.JobSpec) (string, error) {
		res, err := ag.ResumeRun(sCtx, job.Prompt)
		if err != nil {
			return "", err
		}
		return string(res.Status), nil
	})
	sched.SetClock(func() time.Time { return now })

	if err := ag.ScheduleRun(ctx, "run-sched-1", "@every 5m", sched); err != nil {
		t.Fatalf("ScheduleRun failed: %v", err)
	}

	// 推进时钟 5 分钟并 Tick 唤醒
	now = now.Add(5 * time.Minute)
	sched.Tick(ctx)

	finalRec, _, err := ag.GetRunState(ctx, "run-sched-1")
	if err != nil || finalRec.Status != store.RunStatusCompleted {
		t.Fatalf("expected Completed after scheduler wakeup, got %+v err=%v", finalRec, err)
	}

	// 校验终态不可再转回 Running
	if err := ValidateRunTransition(store.RunStatusCompleted, store.RunStatusRunning); err == nil {
		t.Fatalf("expected error for Completed -> Running transition")
	}
}
