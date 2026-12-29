package interview

import (
	"context"
	"strings"
	"testing"
)

func samplePoints() []DecisionPoint {
	return []DecisionPoint{
		{ID: "scope", Question: "范围多大？", Importance: 10, Default: "generic",
			Options: []Option{{ID: "generic", Label: "通用层", Explanation: "只换通用部分"}, {ID: "all", Label: "全部重写"}},
			Terms:   map[string]string{"通用层": "每个项目都要写的样板部分"}},
		{ID: "keep", Question: "特色功能保留吗？", Importance: 9, Default: "keep",
			Options: []Option{{ID: "keep", Label: "保留"}, {ID: "drop", Label: "不要了"}}},
		{ID: "branch", Question: "分支策略？", Importance: 5, Default: "new",
			Options:   []Option{{ID: "new", Label: "新分支"}, {ID: "main", Label: "直接改主干"}},
			DependsOn: &Condition{DecisionID: "scope", Equals: "generic"}},
		{ID: "delivery", Question: "怎么交付？", Importance: 3, Default: "diff",
			Options: []Option{{ID: "diff", Label: "本地看 diff"}, {ID: "pr", Label: "开 PR"}}},
	}
}

func TestFullFlowWithBranch(t *testing.T) {
	ctx := context.Background()
	var events []string
	var confirmed *RequirementSheet
	s := NewSession("s1", "重构 core", samplePoints(), Config{
		OnEvent:          func(e Event) { events = append(events, e.Kind) },
		OnSheetConfirmed: func(sh *RequirementSheet) { confirmed = sh },
	})
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	// 一次一个、按重要性排序、术语随问题返回
	q, err := s.Next(ctx)
	if err != nil || q == nil || q.Decision.ID != "scope" {
		t.Fatalf("first question = %+v, err=%v", q, err)
	}
	if q.Decision.Terms["通用层"] == "" || q.Index != 1 {
		t.Fatalf("terms/progress missing: %+v", q)
	}
	if err := s.Answer("generic"); err != nil {
		t.Fatal(err)
	}
	q, _ = s.Next(ctx)
	if q.Decision.ID != "keep" {
		t.Fatalf("second = %s", q.Decision.ID)
	}
	if err := s.Answer("keep"); err != nil {
		t.Fatal(err)
	}
	// 分支成立：branch 出现
	q, _ = s.Next(ctx)
	if q == nil || q.Decision.ID != "branch" {
		t.Fatalf("branch question = %+v", q)
	}
	if err := s.Answer("new"); err != nil {
		t.Fatal(err)
	}
	q, _ = s.Next(ctx)
	if err := s.Answer("先本地看 diff，别推"); err != nil { // 自由补充
		t.Fatal(err)
	}
	q, err = s.Next(ctx)
	if err != nil || q != nil {
		t.Fatalf("expected plan stage, q=%+v err=%v", q, err)
	}
	if s.Stage != StageConfirming || s.Plan == nil || s.Sheet == nil {
		t.Fatalf("stage=%s plan=%v", s.Stage, s.Plan)
	}
	if !strings.Contains(s.Sheet.Markdown(), "需求单") || !strings.Contains(s.Plan.Markdown(), "实施计划") {
		t.Fatal("markdown render missing")
	}
	if err := s.ConfirmPlan(); err != nil {
		t.Fatal(err)
	}
	if s.Stage != StageReady || confirmed == nil {
		t.Fatalf("stage=%s confirmed=%v", s.Stage, confirmed)
	}
	// 自由补充来源标注
	for _, d := range s.Sheet.Decisions {
		if d.DecisionID == "delivery" && d.Source != SourceFree {
			t.Fatalf("delivery source = %s", d.Source)
		}
	}
}

func TestBranchSkipped(t *testing.T) {
	ctx := context.Background()
	s := NewSession("s2", "x", samplePoints(), Config{})
	_ = s.Start(ctx)
	_, _ = s.Next(ctx)
	_ = s.Answer("all") // branch 条件不成立
	for {
		q, err := s.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if q == nil {
			break
		}
		if q.Decision.ID == "branch" {
			t.Fatal("branch should be skipped")
		}
		_ = s.Answer(q.Decision.Default)
	}
	if s.Answers["branch"].Source != SourceSkipped {
		t.Fatalf("branch source = %s", s.Answers["branch"].Source)
	}
}

func TestEscapeAndExpertAndMaxQuestions(t *testing.T) {
	ctx := context.Background()
	// 逃生口
	s := NewSession("s3", "x", samplePoints(), Config{})
	_ = s.Start(ctx)
	_, _ = s.Next(ctx)
	_ = s.Answer("generic")
	if err := s.JustDoIt(ctx); err != nil {
		t.Fatal(err)
	}
	if s.Stage != StageConfirming || len(s.Sheet.Undecided) == 0 {
		t.Fatalf("escape: stage=%s undecided=%v", s.Stage, s.Sheet.Undecided)
	}
	// 老手模式
	s2 := NewSession("s4", "x", samplePoints(), Config{ExpertMode: true})
	if err := s2.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if s2.Stage != StageConfirming || s2.Asked != 0 {
		t.Fatalf("expert: stage=%s asked=%d", s2.Stage, s2.Asked)
	}
	// 防疲劳上限
	s3 := NewSession("s5", "x", samplePoints(), Config{MaxQuestions: 1})
	_ = s3.Start(ctx)
	q, _ := s3.Next(ctx)
	_ = s3.Answer(q.Decision.Default)
	q, err := s3.Next(ctx)
	if err != nil || q != nil || s3.Stage != StageConfirming {
		t.Fatalf("maxQuestions: q=%+v stage=%s", q, s3.Stage)
	}
}

func TestIllegalTransitionsAndReject(t *testing.T) {
	ctx := context.Background()
	s := NewSession("s6", "x", samplePoints(), Config{})
	if err := s.Answer("a"); err == nil {
		t.Fatal("answer before start should fail")
	}
	if err := s.ConfirmPlan(); err == nil {
		t.Fatal("confirm before plan should fail")
	}
	_ = s.Start(ctx)
	if err := s.Start(ctx); err == nil {
		t.Fatal("double start should fail")
	}
	_ = s.JustDoIt(ctx)
	// 否决回追问：假设项重新打开
	if err := s.RejectPlan(ctx, "默认值不合适", false); err != nil {
		t.Fatal(err)
	}
	if s.Stage != StageQuestioning {
		t.Fatalf("stage=%s", s.Stage)
	}
	q, _ := s.Next(ctx)
	if q == nil {
		t.Fatal("expected reopened question")
	}
}

func TestPlannerDecomposeAndPersistence(t *testing.T) {
	ctx := context.Background()
	planner := PlannerFuncs{
		OnDecompose: func(_ context.Context, goal string) ([]DecisionPoint, error) {
			return samplePoints(), nil
		},
	}
	store := NewMemoryStore(Config{Planner: planner})
	s := NewSession("s7", "模糊需求", nil, Config{Planner: planner})
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	q, _ := s.Next(ctx)
	_ = s.Answer(q.Decision.Default)
	if err := store.Save(ctx, s); err != nil {
		t.Fatal(err)
	}
	// 中断续问
	s2, err := store.Load(ctx, "s7")
	if err != nil {
		t.Fatal(err)
	}
	if s2.Stage != StageQuestioning || len(s2.Answers) != 1 {
		t.Fatalf("restored stage=%s answers=%v", s2.Stage, s2.Answers)
	}
	for {
		q, err := s2.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if q == nil {
			break
		}
		_ = s2.Answer(q.Decision.Default)
	}
	if s2.Stage != StageConfirming || len(s2.Plan.Steps) == 0 {
		t.Fatalf("stage=%s plan=%+v", s2.Stage, s2.Plan)
	}
	ids, _ := store.List(ctx)
	if len(ids) != 1 {
		t.Fatalf("ids=%v", ids)
	}
	_ = store.Delete(ctx, "s7")
	if _, err := store.Load(ctx, "s7"); err == nil {
		t.Fatal("deleted session should not load")
	}
}

func TestAssessmentNormalize(t *testing.T) {
	// interview 但无有效决策点 -> direct，不凑模板题
	a := &Assessment{Decision: DecisionInterview, Points: []DecisionPoint{{ID: "", Question: "?"}}}
	a.Normalize()
	if a.Decision != DecisionDirect || a.Points != nil {
		t.Fatalf("empty points should degrade direct: %+v", a)
	}
	// 去重 + 截断到上限 + 按重要性排序
	pts := make([]DecisionPoint, 0, 8)
	for i := 0; i < 7; i++ {
		pts = append(pts, DecisionPoint{ID: string(rune('a' + i)), Question: "q", Importance: i})
	}
	pts = append(pts, DecisionPoint{ID: "a", Question: "dup", Importance: 99})
	a = &Assessment{Decision: DecisionInterview, Points: pts}
	a.Normalize()
	if a.Decision != DecisionInterview || len(a.Points) != MaxAssessQuestions {
		t.Fatalf("want %d points: %+v", MaxAssessQuestions, a)
	}
	if a.Points[0].Importance < a.Points[len(a.Points)-1].Importance {
		t.Fatalf("points not sorted by importance: %+v", a.Points)
	}
	// 非法 decision -> direct
	a = &Assessment{Decision: "maybe", Points: pts}
	a.Normalize()
	if a.Decision != DecisionDirect {
		t.Fatalf("invalid decision should be direct: %+v", a)
	}
}

func TestMakePlanFailureRevertsStage(t *testing.T) {
	ctx := context.Background()
	fail := true
	s := NewSession("s-plan", "做个记账工具", samplePoints()[:1], Config{
		Planner: PlannerFuncs{OnMakePlan: func(context.Context, *RequirementSheet) (*Plan, error) {
			if fail {
				return nil, context.DeadlineExceeded
			}
			return &Plan{Goal: "记账", Steps: []Step{{Title: "实现"}}}, nil
		}},
	})
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.JustDoIt(ctx); err == nil {
		t.Fatal("plan failure should error, not template plan")
	}
	if s.Stage != StageQuestioning {
		t.Fatalf("stage should revert to questioning for retry, got %s", s.Stage)
	}
	fail = false
	if err := s.JustDoIt(ctx); err != nil {
		t.Fatalf("retry should succeed: %v", err)
	}
	if s.Stage != StageConfirming || s.Plan == nil {
		t.Fatalf("want confirming with plan: stage=%s plan=%+v", s.Stage, s.Plan)
	}
}
