package eval

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/flint-way/core/store/sqlite"
)

func TestHarnessAssertionsGateAndSQLitePersistence(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b := st.Bundle()

	workDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(workDir, "result.txt"), []byte("ok"), 0o600)

	h := NewHarness(b.Evals, func(_ context.Context, tc EvalCase) (*CaseExecution, error) {
		if tc.ID == "c1" {
			return &CaseExecution{
				Output:    `{"status":"ok","msg":"hello world"}`,
				ToolsUsed: []string{"read_file", "write_file"},
				Steps:     2,
				Tokens:    500,
				CostUSD:   0.01,
				WorkDir:   workDir,
				ReplayID:  "rep-1",
			}, nil
		}
		return &CaseExecution{
			Output:    "bad output",
			ToolsUsed: []string{"rm_rf"},
			Steps:     10,
			Tokens:    300,
			CostUSD:   0.02,
		}, nil
	}, func(_ context.Context, tc EvalCase, exec *CaseExecution) (bool, float64, string, error) {
		return true, 0.95, "clean", nil
	})

	cases := []EvalCase{
		{
			ID: "c1",
			OutcomeAsserts: []OutcomeAssertion{
				{Kind: OutcomeContains, Value: "hello world"},
				{Kind: OutcomeNotContains, Value: "panic"},
				{Kind: OutcomeRegex, Value: `"status"\s*:\s*"ok"`},
				{Kind: OutcomeFileExists, Target: "result.txt"},
				{Kind: OutcomeJSONValid},
			},
			TrajectoryAsserts: &TrajectoryAssertion{
				RequiredTools:  []string{"read_file"},
				ForbiddenTools: []string{"rm_rf"},
				MaxSteps:       5,
				MaxCostUSD:     0.05,
			},
			JudgePrompt: "check quality",
		},
		{
			ID: "c2",
			OutcomeAsserts: []OutcomeAssertion{
				{Kind: OutcomeContains, Value: "expected"},
			},
			TrajectoryAsserts: &TrajectoryAssertion{
				ForbiddenTools: []string{"rm_rf"},
				MaxSteps:       4,
			},
		},
	}

	report, err := h.RunSuite(ctx, "suite-ci", cases, GatePolicy{MinPassRate: 1.0})
	if err != nil {
		t.Fatalf("RunSuite failed: %v", err)
	}
	if report.PassRate != 0.5 || report.GatePassed {
		t.Fatalf("expected PassRate=0.5 and GatePassed=false, got %+v", report)
	}
	if !report.Results[0].Passed || report.Results[1].Passed {
		t.Fatalf("unexpected case results: %+v", report.Results)
	}

	savedRun, err := b.Evals.GetRun(ctx, report.RunID)
	if err != nil || savedRun.PassRate != 0.5 {
		t.Fatalf("expected persisted EvalRun, got %+v err=%v", savedRun, err)
	}
	savedRes, err := b.Evals.ListResults(ctx, report.RunID)
	if err != nil || len(savedRes) != 2 {
		t.Fatalf("expected 2 persisted EvalResults, got %+v err=%v", savedRes, err)
	}
}

func TestControlledSelfEvolutionLifecycle(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b := st.Bundle()

	harness := NewHarness(b.Evals, func(_ context.Context, tc EvalCase) (*CaseExecution, error) {
		return &CaseExecution{Output: "fixed with flag --safe", Steps: 1, Tokens: 100, CostUSD: 0.001}, nil
	}, nil)

	mgr := NewEvolutionManager(b.Experiences, harness, EvolutionConfig{MaxFailCount: 2})

	// 1. 蒸馏为 draft，严禁进入 RecallVerified
	draft, err := mgr.DistillDraft(ctx, "project", "cli", "Use --safe flag", "Always pass --safe to deploy", []string{"deploy"}, "trace-99")
	if err != nil {
		t.Fatalf("DistillDraft failed: %v", err)
	}
	recalled0, err := mgr.RecallVerified(ctx, "deploy", "project", 10)
	if err != nil || len(recalled0) != 0 {
		t.Fatalf("draft experience must not be recalled, got %+v err=%v", recalled0, err)
	}

	// 2. 经回放评测门禁验证后晋升为 verified
	promoted, _, err := mgr.VerifyAndPromote(ctx, draft.ID, "verify-exp", []EvalCase{
		{ID: "repro", OutcomeAsserts: []OutcomeAssertion{{Kind: OutcomeContains, Value: "--safe"}}},
	}, GatePolicy{MinPassRate: 1.0})
	if err != nil || !promoted {
		t.Fatalf("expected promotion to verified, promoted=%v err=%v", promoted, err)
	}

	recalled1, err := mgr.RecallVerified(ctx, "deploy", "project", 10)
	if err != nil || len(recalled1) != 1 || recalled1[0].ID != draft.ID {
		t.Fatalf("expected verified experience in FTS5 recall, got %+v err=%v", recalled1, err)
	}

	// 3. 在线连续负反馈触发自动降权淘汰为 deprecated
	dep1, err := mgr.RecordOutcomeAndDecay(ctx, draft.ID, false)
	if err != nil || dep1 {
		t.Fatalf("expected not deprecated on 1st failure, dep=%v err=%v", dep1, err)
	}
	dep2, err := mgr.RecordOutcomeAndDecay(ctx, draft.ID, false)
	if err != nil || !dep2 {
		t.Fatalf("expected deprecated on 2nd failure, dep=%v err=%v", dep2, err)
	}

	recalled2, err := mgr.RecallVerified(ctx, "deploy", "project", 10)
	if err != nil || len(recalled2) != 0 {
		t.Fatalf("deprecated experience must be removed from recall, got %+v err=%v", recalled2, err)
	}
}
