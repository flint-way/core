package agent

import (
	"fmt"
	"github.com/flint-way/core/tool"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// PermissionReadOnly 只读模式：拦截所有高风险写/执行工具。
	PermissionReadOnly = "readonly"
	// PermissionAsk 默认模式：高风险工具需人工确认（支持会话级白名单）。
	PermissionAsk = "ask"
	// PermissionFast 快速审查模式：首次非高危 L1 操作确认一次，批准后本会话自动放行全部 L1；L2 仍逐次审批。
	PermissionFast = "fast"
	// PermissionAuto 自动模式：高风险工具自动放行。
	PermissionAuto = "auto"

	// ScopeFastL1 会话级“全部非高危(L1)放行”白名单标识。
	ScopeFastL1 = "*:L1_ELEVATED"
)

type Agent struct {
	SystemPrompt       string    `json:"systemPrompt"`
	Model              string    `json:"model"`
	BaseUrl            string    `json:"baseUrl"`
	ApiKey             string    `json:"apiKey"`
	Messages           []Message `json:"messages"`
	Client             *http.Client
	registry           *tool.Registry
	MaxStep            int64         `json:"max_step"` // <=0 表示不限步数（受 Doom Loop 熔断、MaxRunDuration 与 TokenBudget 兜底）
	SubAgentMaxStep    int64         `json:"sub_agent_max_step,omitempty"`
	SubAgentMaxDepth   int           `json:"sub_agent_max_depth,omitempty"`  // 子智能体嵌套深度上限；0 = 不限
	SubAgentConcurrent int           `json:"sub_agent_concurrent,omitempty"` // 同时运行的子智能体数上限；0 = 不限
	subAgentSem        chan struct{} // 并发槽位信号量，EnableMultiAgent 时按 SubAgentConcurrent 初始化
	AdaptiveSteps      bool          `json:"adaptive_steps,omitempty"`
	StepExtendSize     int           `json:"step_extend_size,omitempty"`
	MaxHistory         int           `json:"max_history"`
	MaxContextTokens   int           `json:"max_context_tokens"`
	Profile            string        `json:"profile"`
	WorkDir            string        `json:"work_dir,omitempty"`
	AuditLogPath       string        `json:"-"`
	EnableFileMentions bool          `json:"enable_file_mentions"`
	MemoryStore        *MemoryStore  `json:"-"`
	CurrentSession     *Session      `json:"-"`
	EnableMemory       bool          `json:"enable_memory"`
	ragMu              sync.RWMutex
	RAGStore           *RAGStore `json:"-"`
	EnableRAG          bool      `json:"enable_rag"`
	AutoInjectRAG      bool      `json:"auto_inject_rag"`
	RAGDir             string    `json:"rag_dir"`
	Metrics            *Metrics  `json:"-"`
	// Cost 美元成本跟踪器（nil = 不计费）。由 bootstrap 装配；每轮 LLM 请求后 Record，触线发 EventCost。
	Cost *CostTracker `json:"-"`

	// TokenBudget 单会话 token 预算（0 = 不限）。超限时 runLoopCore 直接中止并提示。
	TokenBudget int64 `json:"token_budget"`
	// tokensUsed 当前会话已消耗 token 数（NewSession/SwitchSession 时清零）。
	tokensUsed int64
	// runCostStart 本次 Run 起点的会话成本（用于 per_run 闸门）。
	runCostStart float64

	// ToolTimeout 单工具默认超时（<=0 时回退默认 60s；SubAgentTool 使用自身 180s 超时）。
	ToolTimeout time.Duration `json:"-"`
	// MaxRunDuration 单次 Run 的最大总时长预算（<=0 表示不限，默认 10m；超限触发软着陆总结）。
	MaxRunDuration time.Duration `json:"-"`
	// ToolMaxRetries 只读工具（L0_SAFE）瞬态失败最大重试次数。
	ToolMaxRetries int `json:"tool_max_retries,omitempty"`

	// Skills 渐进式技能注册表（由 EnableSkills 初始化）。
	Skills *SkillRegistry `json:"-"`

	// Router 多模型健康路由与自动故障转移器（由 EnableModelFailover 初始化）。
	Router *ModelRouter `json:"-"`

	// ExperienceStore 跨会话经验与避坑记忆存储（由 EnableExperiences 初始化）。
	ExperienceStore  *ExperienceStore `json:"-"`
	EnableExperience bool             `json:"enable_experience"`
	lessonCounts     *autoLessonCounter

	// Checkpoints 会话内时间旅行检查点管理器（支持保存、回退、分叉与 Diff）。
	Checkpoints *CheckpointManager `json:"-"`

	// ToolCache 确定性 L0 只读工具缓存（写操作自动失效）。
	ToolCache *ToolCache `json:"-"`

	// DryRun 预演沙箱管理器（拦截写操作进入暂存队列，支持一键原子提交或丢弃）。
	DryRun *DryRunManager `json:"-"`

	// Verifier 预演提交后的项目级验证器（由 bootstrap 按 .flintway/verify.json 注入；nil = 不验证）。
	// CommitStaged 执行完暂存操作后调用；验证失败且配置为 rollback 时回滚本次提交涉及的全部文件。
	Verifier Verifier `json:"-"`
	// ReloadVerifier 在工作目录变化后重新读取 .flintway/verify.json 并刷新 Verifier（由 bootstrap 绑定）。
	ReloadVerifier func() bool `json:"-"`
	// FileHistoryMark 返回文件快照栈当前深度（事务起点标记），由 bootstrap 绑定到 FileSandbox.History.Mark。
	FileHistoryMark func() int `json:"-"`
	// FileHistoryUndoTo 回滚到 FileHistoryMark 记录的深度，由 bootstrap 绑定到 FileSandbox.History.UndoTo。
	FileHistoryUndoTo func(mark int) (restored []string, errs []string) `json:"-"`

	// ToolDiscovery 动态工具发现控制器（超出阈值时仅挂载核心工具，通过 search_tools 按需解锁）。
	ToolDiscovery *ToolDiscovery `json:"-"`

	// ScratchDir 大工具输出落盘目录（为空时回退 ~/.flintway/scratch）。
	ScratchDir string `json:"-"`
	// EnablePromptCache 是否在请求静态 system 消息上附加 cache_control 断点。
	EnablePromptCache bool `json:"enable_prompt_cache,omitempty"`

	// Events 统一事件总线（广播推理、工具、状态、队列、容灾与轨迹事件，保留各 On* 回调兼容）。
	Events *EventBus `json:"-"`

	// Tasks 后台命令与守护进程管理器。
	Tasks *TaskManager `json:"-"`

	// Hooks 声明式生命周期钩子引擎（仅宿主 Profile 启用）。
	Hooks *HookEngine `json:"-"`

	// 异步子智能体结果缓存。
	subAgentsMu sync.RWMutex
	subAgents   map[string]SubAgentRunResult

	// 运行模式（execute / plan）与并发安全交互处理器。
	runModeMu     sync.RWMutex
	runMode       string
	LastPlan      string `json:"last_plan,omitempty"`
	interactionMu sync.RWMutex
	interaction   InteractionHandler

	// mcpMu / mcpClients 记录已启动的 MCP 客户端，供 Agent.Close() 优雅回收子进程。
	mcpMu      sync.Mutex
	mcpClients []*MCPClient

	// TraceDir 运行态 JSONL 轨迹目录（默认 ~/.flintway/traces）。
	TraceDir string `json:"-"`
	// DisableTrace 关闭磁盘轨迹记录。
	DisableTrace bool `json:"-"`

	// UndoLastFileChange 撤销最近一次磁盘文件改动（由 bootstrap 绑定到 FileSandbox.History）。
	UndoLastFileChange func() (string, error)

	// ChangeWorkDir 动态切换工作区目录（由 bootstrap 绑定）。
	ChangeWorkDir func(dir string) (string, error)

	// 任务步骤清单
	stepsMu      sync.RWMutex
	CurrentSteps []TaskStep
	// 任务待办清单（todo_write 工具维护；每轮推理前以 system 提醒注入上下文）
	todoMu      sync.RWMutex
	currentTodo []TodoItem

	// 高风险工具集合（需要人工确认）；nil 表示用默认集合。
	riskyTools map[string]bool

	// 权限与会话级白名单
	permMu         sync.RWMutex
	confirmMu      sync.Mutex
	PermissionMode string
	sessionAllowed map[string]bool

	// 中途插队引导队列（使用独立锁，避免阻塞在 runMu 上）
	queueMu      sync.Mutex
	queuedInputs []QueuedInput
	queueSeq     atomic.Int64

	// 运行态与中断/插话控制句柄（使用独立锁，绝不阻塞在 runMu 上）
	ctrlMu          sync.Mutex
	runCtrl         *runControl
	masterMode      bool
	masterPolicySet bool
	masterPolicy    MasterModePolicy

	otlpMu       sync.RWMutex
	otlpExporter *OTLPExporter

	// 可选模型与自定义端点列表
	AvailableModels     []string
	defaultBaseURL      string
	defaultAPIKey       string
	usingCustomEndpoint bool
	modelEndpoints      map[string]ModelEndpoint
	modelGroups         []ModelGroup
	modelStorePath      string

	// runMu 串行化 Run/RunStream，保护 Messages 和会话切换。
	runMu sync.Mutex
}

// GetMetrics 返回当前运行时指标快照。
func (a *Agent) GetMetrics() MetricsSnapshot {
	return a.Metrics.Snapshot()
}

// SetSystemPrompt 更新系统提示词，并把 Messages[0] 同步为新的 system 消息（与 Run 互斥）。
func (a *Agent) SetSystemPrompt(prompt string) error {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	a.SystemPrompt = prompt
	if len(a.Messages) > 0 && a.Messages[0].Role == "system" {
		a.Messages[0].Message = prompt
	} else {
		a.Messages = append([]Message{{Role: "system", Message: prompt}}, a.Messages...)
	}
	return nil
}

func (a *Agent) Register(t tool.Tool) error {
	err := a.registry.Register(t)
	if err != nil {
		return fmt.Errorf("注册失败, %w", err)
	}
	return nil
}

// GetAllToolDefinitions 返回所有已注册工具的定义（按名称排序，不受动态发现过滤影响）。
func (a *Agent) GetAllToolDefinitions() []ModelTool {
	toolsMap := a.registry.GetAllTools()
	names := make([]string, 0, len(toolsMap))
	for name := range toolsMap {
		names = append(names, name)
	}
	sort.Strings(names)
	definitions := make([]ModelTool, 0, len(names))
	for _, name := range names {
		definitions = append(definitions, ModelTool{
			Type:     "function",
			Function: toolsMap[name].Definition(),
		})
	}
	return definitions
}

func (a *Agent) GetToolDefinitions() []ModelTool {
	all := a.GetAllToolDefinitions()
	if a.ToolDiscovery != nil {
		return a.ToolDiscovery.FilterDefinitions(all)
	}
	return all
}

// NewAgent 构造 Agent，配置从环境变量读取：MODEL/MODELS/API_KEY/BASE_URL/MAX_STEP/MAX_RUN_DURATION/SYSTEM_PROMPT
func NewAgent() *Agent {
	maxStep, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("MAX_STEP")), 10, 64)
	if err != nil || maxStep <= 0 {
		maxStep = 0 // 默认不限步数，由 Doom Loop 熔断、MaxRunDuration 与 TokenBudget 兜底
	}
	maxRunDuration := 10 * time.Minute
	if rawDur := strings.TrimSpace(os.Getenv("MAX_RUN_DURATION")); rawDur != "" {
		if rawDur == "0" {
			maxRunDuration = 0
		} else if d, dErr := time.ParseDuration(rawDur); dErr == nil && d >= 0 {
			maxRunDuration = d
		}
	}
	cwd, _ := os.Getwd()
	systemPrompt := os.Getenv("SYSTEM_PROMPT")
	if systemPrompt == "" {
		systemPrompt = ComposeSystemPrompt(cwd)
	}
	model, models := parseAvailableModels(os.Getenv("MODEL"), os.Getenv("MODELS"))
	baseURL := strings.TrimRight(os.Getenv("BASE_URL"), "/")
	apiKey := os.Getenv("API_KEY")
	tokenBudget, _ := strconv.ParseInt(os.Getenv("TOKEN_BUDGET"), 10, 64)
	if tokenBudget < 0 {
		tokenBudget = 0
	}
	ag := &Agent{
		SystemPrompt:       systemPrompt,
		Model:              model,
		AvailableModels:    models,
		ApiKey:             apiKey,
		BaseUrl:            baseURL,
		defaultBaseURL:     baseURL,
		defaultAPIKey:      apiKey,
		modelEndpoints:     make(map[string]ModelEndpoint),
		MaxStep:            maxStep,
		StepExtendSize:     20,
		MaxHistory:         20,
		MaxContextTokens:   24000,
		WorkDir:            cwd,
		EnableFileMentions: true,
		EnablePromptCache:  os.Getenv("ENABLE_PROMPT_CACHE") == "1",
		TokenBudget:        tokenBudget,
		ToolTimeout:        60 * time.Second,
		MaxRunDuration:     maxRunDuration,
		ToolMaxRetries:     1,
		PermissionMode:     PermissionAsk,
		runMode:            ModeExecute,
		sessionAllowed:     make(map[string]bool),
		Messages: []Message{
			{
				Role:    "system",
				Message: systemPrompt,
			},
		},
		Client: &http.Client{
			Timeout: 120 * time.Second,
		},
		registry:     tool.NewToolRegistry(),
		EnableMemory: false,
		Metrics:      NewMetrics(),
		Checkpoints:  NewCheckpointManager(defaultMaxCheckpoints),
		ToolCache:    NewToolCache(defaultToolCacheTTL, defaultToolCacheMaxEntries),
		DryRun:       NewDryRunManager(),
		Events:       NewEventBus(),
	}
	ag.Tasks = ag.initTaskManager()
	// 美元成本核算：COST_TRACKING=1 或设置了任一 COST_*_USD 时启用；价目表从 ~/.flintway/pricing.json 覆盖
	costLimits := CostLimits{
		SoftLimitUSD: parseEnvFloat("COST_SOFT_LIMIT_USD"),
		HardLimitUSD: parseEnvFloat("COST_HARD_LIMIT_USD"),
		PerRunUSD:    parseEnvFloat("COST_PER_RUN_USD"),
	}
	if os.Getenv("COST_TRACKING") == "1" || costLimits.SoftLimitUSD > 0 || costLimits.HardLimitUSD > 0 || costLimits.PerRunUSD > 0 {
		tracker := NewCostTracker(costLimits)
		if p, err := LoadPricing(os.Getenv("PRICING_FILE")); err == nil {
			tracker.SetPricer(p)
		}
		ag.Cost = tracker
	}
	return ag
}

// parseEnvFloat 读取环境变量为非负 float64；缺失/非法返回 0。
func parseEnvFloat(key string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(key)), 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

// SetPermissionMode 切换权限模式（readonly / ask / fast / auto）。
func (a *Agent) SetPermissionMode(mode string) error {
	switch mode {
	case PermissionReadOnly, PermissionAsk, PermissionFast, PermissionAuto:
	default:
		return fmt.Errorf("无效权限模式: %s", mode)
	}
	a.permMu.Lock()
	a.PermissionMode = mode
	a.permMu.Unlock()
	return nil
}

// GetPermissionMode 返回当前权限模式。
func (a *Agent) GetPermissionMode() string {
	a.permMu.RLock()
	defer a.permMu.RUnlock()
	if a.PermissionMode == "" {
		return PermissionAsk
	}
	return a.PermissionMode
}

// AllowToolForSession 将指定工具加入当前会话的免确认白名单。
func (a *Agent) AllowToolForSession(name string) {
	if name == "" {
		return
	}
	a.permMu.Lock()
	if a.sessionAllowed == nil {
		a.sessionAllowed = make(map[string]bool)
	}
	a.sessionAllowed[name] = true
	a.permMu.Unlock()
}

// GrantFastL1ForSession 在当前会话一键放行全部 L1_ELEVATED 非高危操作（L2 极高危仍逐次审批）。
func (a *Agent) GrantFastL1ForSession() {
	a.AllowToolForSession(ScopeFastL1)
}

// IsFastL1Granted 返回当前会话是否已解锁“全部非高危(L1)放行”。
func (a *Agent) IsFastL1Granted() bool {
	return a.isSessionAllowed(ScopeFastL1)
}

func (a *Agent) isSessionAllowed(name string) bool {
	a.permMu.RLock()
	defer a.permMu.RUnlock()
	return a.sessionAllowed[name]
}

// ClearSessionAllowed 清空本会话已放行的工具白名单。
func (a *Agent) ClearSessionAllowed() {
	a.permMu.Lock()
	a.sessionAllowed = make(map[string]bool)
	a.permMu.Unlock()
}

// GetSessionAllowed 返回当前会话已放行的工具名列表。
func (a *Agent) GetSessionAllowed() []string {
	a.permMu.RLock()
	defer a.permMu.RUnlock()
	out := make([]string, 0, len(a.sessionAllowed))
	for k, v := range a.sessionAllowed {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// GetRiskyTools 返回当前受控的高风险工具列表。
func (a *Agent) GetRiskyTools() []string {
	src := defaultRiskyTools
	if a.riskyTools != nil {
		src = a.riskyTools
	}
	out := make([]string, 0, len(src))
	for k, v := range src {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// RollbackToUserTurn 回退到第 turnIndex（0-based）条用户消息之前，并返回该用户消息原文以便重新编辑。

func (a *Agent) EstimateContextTokens() int {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	return estimateMessagesTokens(a.Messages)
}

func (a *Agent) setSteps(steps []TaskStep) {
	cp := make([]TaskStep, len(steps))
	copy(cp, steps)
	a.stepsMu.Lock()
	a.CurrentSteps = cp
	a.stepsMu.Unlock()
	a.emitEvent(EventSteps, cp)
}

// GetSteps 返回当前任务步骤清单副本。
func (a *Agent) GetSteps() []TaskStep {
	a.stepsMu.RLock()
	defer a.stepsMu.RUnlock()
	cp := make([]TaskStep, len(a.CurrentSteps))
	copy(cp, a.CurrentSteps)
	return cp
}

// EvaluateToolRisk 返回某次工具调用的四级风控判定（供审批 UI 与执行层共享）。
func (a *Agent) EvaluateToolRisk(call ToolCall) PolicyDecision {
	var metaPtr *tool.ToolMetadata
	if a.registry != nil {
		if t, err := a.registry.GetTool(call.Function.Name); err == nil {
			if m, ok := tool.GetMetadata(t); ok {
				metaPtr = &m
			}
		}
	}
	return EvaluateToolPolicyWithMeta(a.WorkDir, call, metaPtr, a.riskyTools)
}

// AllowScopeForSession 将特定作用域（如 "run_command:go" 或 "write_file:workspace"）加入本会话免审批白名单。
func (a *Agent) AllowScopeForSession(scopeKey string) {
	a.AllowToolForSession(scopeKey)
}

// ClearSteps 清空当前任务步骤清单。
func (a *Agent) ClearSteps() {
	a.setSteps(nil)
}

// setTodo 原子替换当前待办清单并广播事件。
func (a *Agent) setTodo(items []TodoItem) {
	cp := make([]TodoItem, len(items))
	copy(cp, items)
	a.todoMu.Lock()
	a.currentTodo = cp
	a.todoMu.Unlock()
	a.emitEvent(EventTodo, cp)
}

// GetTodo 返回当前待办清单副本。
func (a *Agent) GetTodo() []TodoItem {
	a.todoMu.RLock()
	defer a.todoMu.RUnlock()
	cp := make([]TodoItem, len(a.currentTodo))
	copy(cp, a.currentTodo)
	return cp
}

// ClearTodo 清空当前待办清单。
func (a *Agent) ClearTodo() {
	a.setTodo(nil)
}

// InjectTodoReminder 以尾部 system 消息 upsert 当前待办清单；清单为空时移除提醒。
// 与经验/RAG 注入共用 upsertTailSystemMessage，保证历史前缀稳定。
