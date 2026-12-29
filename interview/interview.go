// Package interview 实现特色功能 9「反问式人格 / 需求摸底模式」。
//
// 面向不熟悉领域的任务，agent 不直接开干，而是走明确阶段：
//
//	模糊需求输入 → 模型拆解决策点 → 逐个追问确认 → 输出实施计划 → 用户确认 → 交给执行
//
// 设计要点：
//   - 一次只问一个问题，问题按决策重要性排序；每个问题给 2-5 个选项，
//     允许自由补充；术语附通俗解释，随问题一起返回给宿主渲染。
//   - 分支：决策点可声明依赖条件（某决策点取某答案时才出现/跳过），
//     回答后动态增删后续问题。
//   - 防疲劳：MaxQuestions 上限，超限部分用默认值并标注为假设；
//     逃生口 JustDoIt（直接做）与 ExpertMode（老手跳过全部追问）。
//   - 产出结构化需求单 RequirementSheet 与实施计划 Plan（均为结构化类型，
//     附 Markdown 渲染），用户确认计划后才进入 ready 交给执行。
//   - 会话可 JSON 序列化，经 Store 接口持久化，中断后可续问；
//     需求单确认时经 OnSheetConfirmed 回调沉淀到宿主记忆。
//
// 模型接入：Planner 接口由宿主注入（内部可调用 core provider/agent），
// 负责把模糊需求拆成决策点、基于需求单生成计划；未注入 Planner 时
// 调用方直接提供决策点列表，计划由内置模板确定性生成。
// 本包零端侧耦合：提问渲染、选项 UI、执行交接都归宿主。
package interview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Stage 访谈阶段。
type Stage string

const (
	StageIntake      Stage = "intake"      // 已收到模糊需求，待拆解
	StageDecompose   Stage = "decompose"   // 模型拆解决策点中
	StageQuestioning Stage = "questioning" // 逐个追问
	StagePlanning    Stage = "planning"    // 生成实施计划
	StageConfirming  Stage = "confirming"  // 等待用户确认计划
	StageReady       Stage = "ready"       // 计划已确认，可交给执行
	StageAborted     Stage = "aborted"     // 用户放弃
)

// Option 决策点的一个选项，Explanation 用通俗话说明选它意味着什么。
type Option struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Explanation string `json:"explanation,omitempty"`
}

// Condition 分支条件：当 DecisionID 的答案等于 Equals（或不等于 NotEquals）
// 时该决策点才出现。两者都为空表示无条件。
type Condition struct {
	DecisionID string `json:"decision_id"`
	Equals     string `json:"equals,omitempty"`
	NotEquals  string `json:"not_equals,omitempty"`
}

// DecisionPoint 一个待定决策点。
type DecisionPoint struct {
	ID         string            `json:"id"`
	Question   string            `json:"question"`
	Why        string            `json:"why,omitempty"`        // 为什么要问（重要性说明）
	Importance int               `json:"importance,omitempty"` // 越大越先问
	Options    []Option          `json:"options,omitempty"`    // 2-5 个；为空表示纯自由回答
	Terms      map[string]string `json:"terms,omitempty"`      // 术语 -> 通俗解释
	Default    string            `json:"default,omitempty"`    // 默认选项 ID 或默认文本
	DependsOn  *Condition        `json:"depends_on,omitempty"`
}

// AnswerSource 答案来源。
type AnswerSource string

const (
	SourceChosen  AnswerSource = "chosen"  // 用户选了选项
	SourceFree    AnswerSource = "free"    // 用户自由补充
	SourceAssumed AnswerSource = "assumed" // 默认值假设（超限/逃生/老手）
	SourceSkipped AnswerSource = "skipped" // 分支不成立，未出现
)

// Answer 一个决策点的最终取值。
type Answer struct {
	DecisionID string       `json:"decision_id"`
	Value      string       `json:"value"` // 选项 ID 或自由文本
	Label      string       `json:"label,omitempty"`
	Source     AnswerSource `json:"source"`
}

// RequirementSheet 结构化需求单。
type RequirementSheet struct {
	Goal      string    `json:"goal"`
	Decisions []Answer  `json:"decisions"`
	Undecided []string  `json:"undecided,omitempty"` // 假设项 ID，执行时需留意
	CreatedAt time.Time `json:"created_at"`
}

// Markdown 渲染需求单。
func (s *RequirementSheet) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "## 需求单\n\n目标：%s\n\n", s.Goal)
	for _, d := range s.Decisions {
		label := d.Label
		if label == "" {
			label = d.Value
		}
		fmt.Fprintf(&b, "- **%s**：%s（%s）\n", d.DecisionID, label, sourceText(d.Source))
	}
	if len(s.Undecided) > 0 {
		fmt.Fprintf(&b, "\n以下为默认值假设，执行中如不合适可调整：%s\n", strings.Join(s.Undecided, "、"))
	}
	return b.String()
}

func sourceText(s AnswerSource) string {
	switch s {
	case SourceChosen:
		return "用户选择"
	case SourceFree:
		return "用户补充"
	case SourceAssumed:
		return "默认值假设"
	case SourceSkipped:
		return "不适用"
	}
	return string(s)
}

// Step 实施计划的一步。
type Step struct {
	Title      string   `json:"title"`
	Detail     string   `json:"detail,omitempty"`
	DependsOn  []string `json:"depends_on,omitempty"`
	Acceptance string   `json:"acceptance,omitempty"`
}

// Plan 结构化实施计划。
type Plan struct {
	Goal       string   `json:"goal"`
	InScope    []string `json:"in_scope,omitempty"`
	OutOfScope []string `json:"out_of_scope,omitempty"`
	Steps      []Step   `json:"steps"`
	Tradeoffs  []string `json:"tradeoffs,omitempty"`
	Acceptance []string `json:"acceptance,omitempty"`
	Risks      []string `json:"risks,omitempty"`
}

// Markdown 渲染实施计划。
func (p *Plan) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "## 实施计划\n\n目标：%s\n", p.Goal)
	if len(p.InScope) > 0 {
		b.WriteString("\n### 范围\n")
		for _, s := range p.InScope {
			fmt.Fprintf(&b, "- 做：%s\n", s)
		}
		for _, s := range p.OutOfScope {
			fmt.Fprintf(&b, "- 不做：%s\n", s)
		}
	}
	b.WriteString("\n### 步骤\n")
	for i, st := range p.Steps {
		fmt.Fprintf(&b, "%d. **%s**", i+1, st.Title)
		if st.Detail != "" {
			fmt.Fprintf(&b, "：%s", st.Detail)
		}
		if st.Acceptance != "" {
			fmt.Fprintf(&b, "（验收：%s）", st.Acceptance)
		}
		b.WriteString("\n")
	}
	if len(p.Tradeoffs) > 0 {
		b.WriteString("\n### 取舍\n")
		for _, t := range p.Tradeoffs {
			fmt.Fprintf(&b, "- %s\n", t)
		}
	}
	if len(p.Acceptance) > 0 {
		b.WriteString("\n### 验收方式\n")
		for _, a := range p.Acceptance {
			fmt.Fprintf(&b, "- %s\n", a)
		}
	}
	if len(p.Risks) > 0 {
		b.WriteString("\n### 风险\n")
		for _, r := range p.Risks {
			fmt.Fprintf(&b, "- %s\n", r)
		}
	}
	return b.String()
}

// Decision 自动反问评估结论：直接做，还是先反问摸清需求。
type Decision string

const (
	DecisionDirect    Decision = "direct"    // 指令明确/范围小/低风险，直接执行
	DecisionInterview Decision = "interview" // 模糊/高风险/多决策点，先反问
)

// MaxAssessQuestions 自动反问的问题数上限：评估时按任务自适应产出
// 1-MaxAssessQuestions 个决策点，只问从上下文/记忆/项目推断不出的。
const MaxAssessQuestions = 5

// Assessment 一次评估调用的产出：是否需要反问、理由，以及需要时
// 基于当前任务动态生成的决策点（禁止模板题库）。宿主用一次模型
// 调用同时产出三者，避免「先判断、再拆解」两次调用。
type Assessment struct {
	Decision Decision        `json:"decision"`
	Reason   string          `json:"reason,omitempty"`
	Points   []DecisionPoint `json:"points,omitempty"`
}

// Normalize 校验并收敛评估结果：decision 非法或 interview 却无有效
// 决策点时降为 direct（宿主据此直接执行，不回退模板题库）；
// 决策点去重、截断到 MaxAssessQuestions、按重要性排序。
func (a *Assessment) Normalize() {
	seen := map[string]bool{}
	points := a.Points[:0]
	for _, p := range a.Points {
		p.ID = strings.TrimSpace(p.ID)
		p.Question = strings.TrimSpace(p.Question)
		if p.ID == "" || p.Question == "" || seen[p.ID] {
			continue
		}
		seen[p.ID] = true
		if len(p.Options) > 5 {
			p.Options = p.Options[:5]
		}
		points = append(points, p)
		if len(points) >= MaxAssessQuestions {
			break
		}
	}
	a.Points = points
	if a.Decision != DecisionInterview || len(a.Points) == 0 {
		a.Decision = DecisionDirect
		a.Points = nil
		return
	}
	sort.SliceStable(a.Points, func(i, j int) bool {
		return a.Points[i].Importance > a.Points[j].Importance
	})
}

// Planner 由宿主注入的大模型能力：拆解决策点、生成计划。
type Planner interface {
	Decompose(ctx context.Context, goal string) ([]DecisionPoint, error)
	MakePlan(ctx context.Context, sheet *RequirementSheet) (*Plan, error)
}

// PlannerFuncs 函数适配器。OnDecompose 为 nil 时 Decompose 报错；
// OnMakePlan 为 nil 时走 DefaultPlan 模板兜底（见其注释）。
type PlannerFuncs struct {
	OnDecompose func(ctx context.Context, goal string) ([]DecisionPoint, error)
	OnMakePlan  func(ctx context.Context, sheet *RequirementSheet) (*Plan, error)
}

func (f PlannerFuncs) Decompose(ctx context.Context, goal string) ([]DecisionPoint, error) {
	if f.OnDecompose == nil {
		return nil, errors.New("interview: no decomposer configured")
	}
	return f.OnDecompose(ctx, goal)
}

func (f PlannerFuncs) MakePlan(ctx context.Context, sheet *RequirementSheet) (*Plan, error) {
	if f.OnMakePlan == nil {
		return DefaultPlan(sheet), nil
	}
	return f.OnMakePlan(ctx, sheet)
}

// DefaultPlan 基于需求单确定性生成兜底计划（无模型时可用）。
// 注意：这是模板计划，仅供显式选择离线兜底的宿主（cli/web 存量
// 路径）；要求问题/计划贴合任务的宿主应在 Planner 里返回错误，
// 让用户重试或直接执行，不要用它冒充模型产出。
func DefaultPlan(sheet *RequirementSheet) *Plan {
	p := &Plan{Goal: sheet.Goal}
	for _, d := range sheet.Decisions {
		if d.Source == SourceSkipped {
			continue
		}
		label := d.Label
		if label == "" {
			label = d.Value
		}
		p.InScope = append(p.InScope, fmt.Sprintf("%s：%s", d.DecisionID, label))
	}
	p.Steps = []Step{
		{Title: "按需求单实现", Detail: "逐项落实需求单中的决策", Acceptance: "需求单每项均有对应产出"},
		{Title: "验证", Detail: "按验收方式逐项核对", Acceptance: "验收清单全部通过"},
	}
	if len(sheet.Undecided) > 0 {
		p.Risks = append(p.Risks, "以下决策为默认值假设，可能需要返工："+strings.Join(sheet.Undecided, "、"))
	}
	p.Acceptance = []string{"产出与需求单逐项对照一致"}
	return p
}

// Event 审计事件。
type Event struct {
	Kind       string    `json:"kind"` // stage/question/answer/escape/plan/confirmed/aborted
	Stage      Stage     `json:"stage"`
	DecisionID string    `json:"decision_id,omitempty"`
	Detail     string    `json:"detail,omitempty"`
	At         time.Time `json:"at"`
}

// Config 会话配置。
type Config struct {
	Planner          Planner
	MaxQuestions     int  // 防疲劳上限，<=0 表示不限（默认 8）
	ExpertMode       bool // 老手模式：跳过全部追问，默认值填充
	OnEvent          func(Event)
	OnSheetConfirmed func(*RequirementSheet) // 需求单确认后沉淀记忆的回调
	Now              func() time.Time
}

// Question 当前待答问题（含进度与术语解释，供宿主渲染）。
type Question struct {
	Decision DecisionPoint
	Index    int // 第几个（从 1 起，按预计总数）
	Total    int // 预计问题总数（分支可能增减）
}

// Session 一次需求摸底会话。非并发安全，宿主串行驱动。
type Session struct {
	ID        string            `json:"id"`
	Goal      string            `json:"goal"`
	Stage     Stage             `json:"stage"`
	Points    []DecisionPoint   `json:"points"`
	Answers   map[string]Answer `json:"answers"`
	Asked     int               `json:"asked"`
	Sheet     *RequirementSheet `json:"sheet,omitempty"`
	Plan      *Plan             `json:"plan,omitempty"`
	Feedback  string            `json:"feedback,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
	UpdatedAt time.Time         `json:"updated_at"`

	cfg Config `json:"-"`
}

// NewSession 创建会话（stage=intake）。points 非空时跳过模型拆解直接可用。
func NewSession(id, goal string, points []DecisionPoint, cfg Config) *Session {
	if cfg.MaxQuestions == 0 {
		cfg.MaxQuestions = 8
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	s := &Session{
		ID: id, Goal: goal, Stage: StageIntake,
		Points: points, Answers: map[string]Answer{},
		CreatedAt: cfg.Now(), UpdatedAt: cfg.Now(), cfg: cfg,
	}
	return s
}

// AttachConfig 恢复持久化会话后重新注入配置（Planner/回调不序列化）。
func (s *Session) AttachConfig(cfg Config) {
	if cfg.MaxQuestions == 0 {
		cfg.MaxQuestions = 8
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	s.cfg = cfg
	if s.Answers == nil {
		s.Answers = map[string]Answer{}
	}
}

func (s *Session) emit(kind, decisionID, detail string) {
	s.UpdatedAt = s.cfg.Now()
	if s.cfg.OnEvent != nil {
		s.cfg.OnEvent(Event{Kind: kind, Stage: s.Stage, DecisionID: decisionID, Detail: detail, At: s.UpdatedAt})
	}
}

func (s *Session) setStage(st Stage) {
	s.Stage = st
	s.emit("stage", "", string(st))
}

// Start 进入拆解：有预置决策点直接追问；否则调用 Planner.Decompose。
// ExpertMode 时跳过追问直接生成计划。
func (s *Session) Start(ctx context.Context) error {
	if s.Stage != StageIntake {
		return fmt.Errorf("interview: Start in stage %s", s.Stage)
	}
	if len(s.Points) == 0 {
		if s.cfg.Planner == nil {
			return errors.New("interview: no decision points and no planner")
		}
		s.setStage(StageDecompose)
		pts, err := s.cfg.Planner.Decompose(ctx, s.Goal)
		if err != nil {
			s.Stage = StageIntake
			return err
		}
		s.Points = pts
	}
	sort.SliceStable(s.Points, func(i, j int) bool {
		return s.Points[i].Importance > s.Points[j].Importance
	})
	if s.cfg.ExpertMode {
		s.fillAssumed()
		return s.makePlan(ctx)
	}
	s.setStage(StageQuestioning)
	return nil
}

func (s *Session) conditionMet(c *Condition) (decided, met bool) {
	if c == nil {
		return true, true
	}
	ans, ok := s.Answers[c.DecisionID]
	if !ok {
		return false, false
	}
	if c.Equals != "" {
		return true, ans.Value == c.Equals
	}
	if c.NotEquals != "" {
		return true, ans.Value != c.NotEquals
	}
	return true, true
}

// pending 返回下一个待问决策点；分支不成立的自动标记 skipped。
func (s *Session) pending() *DecisionPoint {
	for i := range s.Points {
		p := &s.Points[i]
		if _, done := s.Answers[p.ID]; done {
			continue
		}
		decided, met := s.conditionMet(p.DependsOn)
		if decided && !met {
			s.Answers[p.ID] = Answer{DecisionID: p.ID, Source: SourceSkipped}
			continue
		}
		if !decided {
			continue
		}
		return p
	}
	return nil
}

func (s *Session) remaining() int {
	n := 0
	for i := range s.Points {
		if _, done := s.Answers[s.Points[i].ID]; !done {
			n++
		}
	}
	return n
}

// Next 返回当前问题；追问结束（问完或达上限）时自动生成计划并返回 nil。
func (s *Session) Next(ctx context.Context) (*Question, error) {
	if s.Stage != StageQuestioning {
		return nil, fmt.Errorf("interview: Next in stage %s", s.Stage)
	}
	p := s.pending()
	if p == nil || (s.cfg.MaxQuestions > 0 && s.Asked >= s.cfg.MaxQuestions) {
		s.fillAssumed()
		if err := s.makePlan(ctx); err != nil {
			return nil, err
		}
		return nil, nil
	}
	s.emit("question", p.ID, p.Question)
	return &Question{Decision: *p, Index: s.Asked + 1, Total: s.Asked + s.remaining()}, nil
}

// Answer 回答当前问题：value 为选项 ID 或自由文本。
func (s *Session) Answer(value string) error {
	if s.Stage != StageQuestioning {
		return fmt.Errorf("interview: Answer in stage %s", s.Stage)
	}
	p := s.pending()
	if p == nil {
		return errors.New("interview: no pending question")
	}
	ans := Answer{DecisionID: p.ID, Value: value, Source: SourceFree}
	for _, o := range p.Options {
		if o.ID == value {
			ans.Source = SourceChosen
			ans.Label = o.Label
			break
		}
	}
	s.Answers[p.ID] = ans
	s.Asked++
	s.emit("answer", p.ID, value)
	return nil
}

// JustDoIt 逃生口「直接做/别问了」：剩余问题用默认值填充，直接出计划。
func (s *Session) JustDoIt(ctx context.Context) error {
	if s.Stage != StageQuestioning {
		return fmt.Errorf("interview: JustDoIt in stage %s", s.Stage)
	}
	s.emit("escape", "", "just-do-it")
	s.fillAssumed()
	return s.makePlan(ctx)
}

// Abort 放弃会话。
func (s *Session) Abort() {
	s.setStage(StageAborted)
	s.emit("aborted", "", "")
}

func (s *Session) fillAssumed() {
	for i := range s.Points {
		p := &s.Points[i]
		if _, done := s.Answers[p.ID]; done {
			continue
		}
		decided, met := s.conditionMet(p.DependsOn)
		if decided && !met {
			s.Answers[p.ID] = Answer{DecisionID: p.ID, Source: SourceSkipped}
			continue
		}
		ans := Answer{DecisionID: p.ID, Value: p.Default, Source: SourceAssumed}
		for _, o := range p.Options {
			if o.ID == p.Default {
				ans.Label = o.Label
			}
		}
		s.Answers[p.ID] = ans
	}
}

func (s *Session) buildSheet() *RequirementSheet {
	sheet := &RequirementSheet{Goal: s.Goal, CreatedAt: s.cfg.Now()}
	for i := range s.Points {
		ans := s.Answers[s.Points[i].ID]
		sheet.Decisions = append(sheet.Decisions, ans)
		if ans.Source == SourceAssumed {
			sheet.Undecided = append(sheet.Undecided, ans.DecisionID)
		}
	}
	return sheet
}

func (s *Session) makePlan(ctx context.Context) error {
	prev := s.Stage
	s.setStage(StagePlanning)
	s.Sheet = s.buildSheet()
	var (
		plan *Plan
		err  error
	)
	if s.cfg.Planner != nil {
		plan, err = s.cfg.Planner.MakePlan(ctx, s.Sheet)
		if err != nil {
			// 计划生成失败不留死状态：回退到进入前的阶段，宿主可
			// 原样重试（questioning 时 Next/JustDoIt 再次触发规划，
			// confirming 时旧计划仍在、可再次提修改意见）。
			if prev == StageIntake || prev == StageDecompose {
				prev = StageQuestioning
			}
			s.Stage = prev
			return err
		}
	}
	if plan == nil {
		plan = DefaultPlan(s.Sheet)
	}
	s.Plan = plan
	s.emit("plan", "", plan.Goal)
	s.setStage(StageConfirming)
	return nil
}

// ConfirmPlan 用户确认计划，进入 ready，可交给执行。
func (s *Session) ConfirmPlan() error {
	if s.Stage != StageConfirming {
		return fmt.Errorf("interview: ConfirmPlan in stage %s", s.Stage)
	}
	s.setStage(StageReady)
	s.emit("confirmed", "", "")
	if s.cfg.OnSheetConfirmed != nil && s.Sheet != nil {
		s.cfg.OnSheetConfirmed(s.Sheet)
	}
	return nil
}

// RejectPlan 用户否决计划并给反馈：回到追问（可改答案需新建会话）或重新规划。
// replan=true 时基于反馈重新生成计划；否则回到 questioning 继续追问未决项。
func (s *Session) RejectPlan(ctx context.Context, feedback string, replan bool) error {
	if s.Stage != StageConfirming {
		return fmt.Errorf("interview: RejectPlan in stage %s", s.Stage)
	}
	s.Feedback = feedback
	s.emit("rejected", "", feedback)
	if replan {
		return s.makePlan(ctx)
	}
	// 把假设项重新打开追问
	for id, ans := range s.Answers {
		if ans.Source == SourceAssumed {
			delete(s.Answers, id)
		}
	}
	s.Asked = 0
	s.setStage(StageQuestioning)
	return nil
}

// MarshalJSON/UnmarshalJSON 经标准 encoding/json 即可（cfg 不序列化）。
func (s *Session) Snapshot() ([]byte, error) { return json.Marshal(s) }

// RestoreSnapshot 从快照恢复会话，cfg 重新注入。
func RestoreSnapshot(data []byte, cfg Config) (*Session, error) {
	var s Session
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	s.AttachConfig(cfg)
	return &s, nil
}

// Store 会话持久化接口，宿主可接 store/sqlite 实现。
type Store interface {
	Save(ctx context.Context, s *Session) error
	Load(ctx context.Context, id string) (*Session, error)
	List(ctx context.Context) ([]string, error)
	Delete(ctx context.Context, id string) error
}

// MemoryStore 内存实现（测试/单机）。
type MemoryStore struct {
	mu   sync.Mutex
	data map[string][]byte
	cfg  Config
}

func NewMemoryStore(cfg Config) *MemoryStore {
	return &MemoryStore{data: map[string][]byte{}, cfg: cfg}
}

func (m *MemoryStore) Save(_ context.Context, s *Session) error {
	b, err := s.Snapshot()
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[s.ID] = b
	return nil
}

func (m *MemoryStore) Load(_ context.Context, id string) (*Session, error) {
	m.mu.Lock()
	b, ok := m.data[id]
	m.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("interview: session %s not found", id)
	}
	return RestoreSnapshot(b, m.cfg)
}

func (m *MemoryStore) List(_ context.Context) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]string, 0, len(m.data))
	for id := range m.data {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

func (m *MemoryStore) Delete(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, id)
	return nil
}
