package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/flint-way/core/store"
)

// OutcomeKind 定义结果断言类型。
type OutcomeKind string

const (
	OutcomeContains    OutcomeKind = "contains"
	OutcomeNotContains OutcomeKind = "not_contains"
	OutcomeRegex       OutcomeKind = "regex"
	OutcomeFileExists  OutcomeKind = "file_exists"
	OutcomeJSONValid   OutcomeKind = "json_valid"
)

// OutcomeAssertion 定义对执行产出的确定性断言。
type OutcomeAssertion struct {
	Kind   OutcomeKind `json:"kind"`
	Target string      `json:"target,omitempty"` // file_exists 时为相对路径
	Value  string      `json:"value,omitempty"`
}

// TrajectoryAssertion 定义对工具调用轨迹与资源消耗的断言。
type TrajectoryAssertion struct {
	RequiredTools  []string `json:"required_tools,omitempty"`
	ForbiddenTools []string `json:"forbidden_tools,omitempty"`
	MaxSteps       int      `json:"max_steps,omitempty"`
	MaxTokens      int64    `json:"max_tokens,omitempty"`
	MaxCostUSD     float64  `json:"max_cost_usd,omitempty"`
}

// EvalCase 定义单个评测用例。
type EvalCase struct {
	ID                string               `json:"id"`
	Task              string               `json:"task"`
	FixtureDir        string               `json:"fixture_dir,omitempty"`
	OutcomeAsserts    []OutcomeAssertion   `json:"outcome_asserts,omitempty"`
	TrajectoryAsserts *TrajectoryAssertion `json:"trajectory_asserts,omitempty"`
	JudgePrompt       string               `json:"judge_prompt,omitempty"`
}

// CaseExecution 描述单个评测用例的实际运行输出与轨迹指标。
type CaseExecution struct {
	Output    string   `json:"output"`
	ToolsUsed []string `json:"tools_used,omitempty"`
	Steps     int      `json:"steps"`
	Tokens    int64    `json:"tokens"`
	CostUSD   float64  `json:"cost_usd"`
	ReplayID  string   `json:"replay_id,omitempty"`
	WorkDir   string   `json:"work_dir,omitempty"`
	Err       error    `json:"-"`
}

// CaseRunner 执行单个评测用例。
type CaseRunner func(ctx context.Context, tc EvalCase) (*CaseExecution, error)

// JudgeFunc 可选的 LLM-as-a-Judge 评审回调。
type JudgeFunc func(ctx context.Context, tc EvalCase, exec *CaseExecution) (passed bool, score float64, reason string, err error)

// GatePolicy 定义 CI 回归门禁阈值。
type GatePolicy struct {
	MinPassRate     float64 `json:"min_pass_rate"`
	MaxTotalCostUSD float64 `json:"max_total_cost_usd,omitempty"`
	MaxTotalTokens  int64   `json:"max_total_tokens,omitempty"`
}

// CaseResult 记录单个评测用例的详细断言结果。
type CaseResult struct {
	CaseID      string   `json:"case_id"`
	Passed      bool     `json:"passed"`
	Failures    []string `json:"failures,omitempty"`
	JudgeScore  float64  `json:"judge_score,omitempty"`
	JudgeReason string   `json:"judge_reason,omitempty"`
	Tokens      int64    `json:"tokens"`
	CostUSD     float64  `json:"cost_usd"`
	ReplayID    string   `json:"replay_id,omitempty"`
}

// EvalReport 汇总一次评测套件的通过率、资源消耗与门禁判定。
type EvalReport struct {
	RunID          string       `json:"run_id"`
	SuiteID        string       `json:"suite_id"`
	PassRate       float64      `json:"pass_rate"`
	TotalTokens    int64        `json:"total_tokens"`
	TotalCostUSD   float64      `json:"total_cost_usd"`
	GatePassed     bool         `json:"gate_passed"`
	GateViolations []string     `json:"gate_violations,omitempty"`
	Results        []CaseResult `json:"results"`
}

// Harness 负责执行评测套件、评估断言、校验门禁并持久化评测记录。
type Harness struct {
	store  store.EvalStore
	runner CaseRunner
	judge  JudgeFunc
}

// NewHarness 创建评测执行引擎。
func NewHarness(evalStore store.EvalStore, runner CaseRunner, judge JudgeFunc) *Harness {
	return &Harness{
		store:  evalStore,
		runner: runner,
		judge:  judge,
	}
}

// RunSuite 执行评测套件并校验 CI 门禁。
func (h *Harness) RunSuite(ctx context.Context, suiteID string, cases []EvalCase, gate GatePolicy) (*EvalReport, error) {
	if h == nil || h.runner == nil {
		return nil, errors.New("eval: CaseRunner is nil")
	}
	if len(cases) == 0 {
		return nil, errors.New("eval: empty cases")
	}

	runID := fmt.Sprintf("eval-%d", time.Now().UnixNano())
	report := &EvalReport{
		RunID:   runID,
		SuiteID: suiteID,
		Results: make([]CaseResult, 0, len(cases)),
	}

	passedCount := 0
	for _, tc := range cases {
		execRes, err := h.runner(ctx, tc)
		if execRes == nil {
			execRes = &CaseExecution{}
		}
		if err != nil && execRes.Err == nil {
			execRes.Err = err
		}

		res := CaseResult{
			CaseID:   tc.ID,
			Passed:   true,
			Tokens:   execRes.Tokens,
			CostUSD:  execRes.CostUSD,
			ReplayID: execRes.ReplayID,
		}
		if execRes.Err != nil {
			res.Passed = false
			res.Failures = append(res.Failures, "runner error: "+execRes.Err.Error())
		}

		for _, oa := range tc.OutcomeAsserts {
			if msg := checkOutcome(oa, execRes); msg != "" {
				res.Passed = false
				res.Failures = append(res.Failures, msg)
			}
		}
		if tc.TrajectoryAsserts != nil {
			for _, msg := range checkTrajectory(tc.TrajectoryAsserts, execRes) {
				res.Passed = false
				res.Failures = append(res.Failures, msg)
			}
		}
		if tc.JudgePrompt != "" && h.judge != nil {
			jPass, jScore, jReason, jErr := h.judge(ctx, tc, execRes)
			res.JudgeScore = jScore
			res.JudgeReason = jReason
			if jErr != nil {
				res.Passed = false
				res.Failures = append(res.Failures, "judge error: "+jErr.Error())
			} else if !jPass {
				res.Passed = false
				res.Failures = append(res.Failures, "judge failed: "+jReason)
			}
		}

		if res.Passed {
			passedCount++
		}
		report.TotalTokens += res.Tokens
		report.TotalCostUSD += res.CostUSD
		report.Results = append(report.Results, res)
	}

	report.PassRate = float64(passedCount) / float64(len(cases))
	report.GatePassed = true
	if report.PassRate < gate.MinPassRate {
		report.GatePassed = false
		report.GateViolations = append(report.GateViolations,
			fmt.Sprintf("pass_rate %.2f < min_pass_rate %.2f", report.PassRate, gate.MinPassRate))
	}
	if gate.MaxTotalCostUSD > 0 && report.TotalCostUSD > gate.MaxTotalCostUSD {
		report.GatePassed = false
		report.GateViolations = append(report.GateViolations,
			fmt.Sprintf("total_cost_usd %.4f > max %.4f", report.TotalCostUSD, gate.MaxTotalCostUSD))
	}
	if gate.MaxTotalTokens > 0 && report.TotalTokens > gate.MaxTotalTokens {
		report.GatePassed = false
		report.GateViolations = append(report.GateViolations,
			fmt.Sprintf("total_tokens %d > max %d", report.TotalTokens, gate.MaxTotalTokens))
	}

	if h.store != nil {
		now := time.Now().UTC()
		if err := h.store.SaveRun(ctx, &store.EvalRunRecord{
			ID:           runID,
			SuiteID:      suiteID,
			PassRate:     report.PassRate,
			TotalTokens:  report.TotalTokens,
			TotalCostUSD: report.TotalCostUSD,
			CreatedAt:    now,
		}); err != nil {
			return report, err
		}
		for i, r := range report.Results {
			details, _ := json.Marshal(r)
			if err := h.store.SaveResult(ctx, &store.EvalResultRecord{
				ID:          fmt.Sprintf("%s-res-%d", runID, i+1),
				EvalRunID:   runID,
				CaseID:      r.CaseID,
				Passed:      r.Passed,
				Summary:     strings.Join(r.Failures, "; "),
				DetailsJSON: string(details),
				Tokens:      r.Tokens,
				CostUSD:     r.CostUSD,
				ReplayID:    r.ReplayID,
				CreatedAt:   now,
			}); err != nil {
				return report, err
			}
		}
	}

	return report, nil
}

func checkOutcome(oa OutcomeAssertion, exec *CaseExecution) string {
	switch oa.Kind {
	case OutcomeContains:
		if !strings.Contains(exec.Output, oa.Value) {
			return fmt.Sprintf("outcome contains failed: missing %q", oa.Value)
		}
	case OutcomeNotContains:
		if strings.Contains(exec.Output, oa.Value) {
			return fmt.Sprintf("outcome not_contains failed: found %q", oa.Value)
		}
	case OutcomeRegex:
		re, err := regexp.Compile(oa.Value)
		if err != nil {
			return fmt.Sprintf("outcome invalid regex %q: %v", oa.Value, err)
		}
		if !re.MatchString(exec.Output) {
			return fmt.Sprintf("outcome regex failed: %q", oa.Value)
		}
	case OutcomeFileExists:
		base := exec.WorkDir
		p := oa.Target
		if base != "" && !filepath.IsAbs(p) {
			p = filepath.Join(base, p)
		}
		if _, err := os.Stat(p); err != nil {
			return fmt.Sprintf("outcome file_exists failed for %q: %v", p, err)
		}
	case OutcomeJSONValid:
		var js any
		if err := json.Unmarshal([]byte(exec.Output), &js); err != nil {
			return fmt.Sprintf("outcome json_valid failed: %v", err)
		}
	}
	return ""
}

func checkTrajectory(ta *TrajectoryAssertion, exec *CaseExecution) []string {
	var failures []string
	used := make(map[string]bool, len(exec.ToolsUsed))
	for _, t := range exec.ToolsUsed {
		used[t] = true
	}
	for _, req := range ta.RequiredTools {
		if !used[req] {
			failures = append(failures, fmt.Sprintf("trajectory missing required tool %q", req))
		}
	}
	for _, forb := range ta.ForbiddenTools {
		if used[forb] {
			failures = append(failures, fmt.Sprintf("trajectory used forbidden tool %q", forb))
		}
	}
	if ta.MaxSteps > 0 && exec.Steps > ta.MaxSteps {
		failures = append(failures, fmt.Sprintf("trajectory steps %d > max_steps %d", exec.Steps, ta.MaxSteps))
	}
	if ta.MaxTokens > 0 && exec.Tokens > ta.MaxTokens {
		failures = append(failures, fmt.Sprintf("trajectory tokens %d > max_tokens %d", exec.Tokens, ta.MaxTokens))
	}
	if ta.MaxCostUSD > 0 && exec.CostUSD > ta.MaxCostUSD {
		failures = append(failures, fmt.Sprintf("trajectory cost %.4f > max_cost_usd %.4f", exec.CostUSD, ta.MaxCostUSD))
	}
	return failures
}
