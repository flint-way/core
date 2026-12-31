package agent

import (
	"fmt"
	mcpclient "github.com/flint-way/core/mcp"
	"github.com/flint-way/core/provider"
	"github.com/flint-way/core/store"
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
	// MaxHistory 历史条数硬上限（0 = 不限条数，由 Token 水位线治理攒批压缩）。
	MaxHistory int `json:"max_history"`
	// MaxContextTokens 显式攒批压缩触发水位（Token）；0 = 按模型窗口动态计算
	// （默认触发 70% / 目标 30%）。显式设置优先于动态窗口。
	MaxContextTokens int `json:"max_context_tokens"`
	// ModelContextWindow 显式模型上下文窗口（Token）；0 = 内置模型族表匹配，
	// 未知模型回退保守假设。仅在 MaxContextTokens 未显式设置时参与水位计算。
	ModelContextWindow int `json:"model_context_window,omitempty"`
	// CompactTriggerRatio / CompactTargetRatio 攒批压缩触发/目标水位比例
	// （占窗口；0 = 默认 0.70 / 0.30）。
	CompactTriggerRatio float64      `json:"compact_trigger_ratio,omitempty"`
	CompactTargetRatio  float64      `json:"compact_target_ratio,omitempty"`
	Profile             string       `json:"profile"`
	WorkDir             string       `json:"work_dir,omitempty"`
	AuditLogPath        string       `json:"-"`
	EnableFileMentions  bool         `json:"enable_file_mentions"`
	MemoryStore         *MemoryStore `json:"-"`
	CurrentSession      *Session     `json:"-"`
	EnableMemory        bool         `json:"enable_memory"`
	ragMu               sync.RWMutex
	RAGStore            *RAGStore `json:"-"`
	EnableRAG           bool      `json:"enable_rag"`
	AutoInjectRAG       bool      `json:"auto_inject_rag"`
	RAGDir              string    `json:"rag_dir"`
	Metrics             *Metrics  `json:"-"`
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

	// seenCalls 本轮已执行只读调用记录（防重复，见 dedup.go）。
	seenMu    sync.Mutex
	seenCalls *seenReadOnlyCalls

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
	// EnablePromptCache 是否附加 Prompt Cache 断点（稳定前缀 + 历史滚动断点）。
	EnablePromptCache bool `json:"enable_prompt_cache,omitempty"`
	// PromptCacheTTL Prompt Cache 断点 TTL（"" = 默认 "1h"；"5m" = 厂商默认短 TTL）。
	PromptCacheTTL string `json:"prompt_cache_ttl,omitempty"`

	// summaryCache 摘要哈希缓存：同一历史段重复压缩时复用已生成摘要，
	// 避免重复 LLM 调用且保证压缩后前缀文本稳定。
	summaryCache map[string]string
	// tokenEstimateScale 用真实 usage 校准后的估算缩放系数（0 = 未校准，按 1 计）。
	tokenEstimateScale float64
	// lastRequestEstimate 上一请求发送前的原始估算 Token，供 usage 反馈校准。
	lastRequestEstimate int

	// Events 统一事件总线（广播推理、工具、状态、队列、容灾与轨迹事件，保留各 On* 回调兼容）。
	Events *EventBus `json:"-"`

	// presenter 语义投影产生端桥（EnablePresenter 后非空，
	// 见 presenter_bridge.go）；presenterMu 只保护指针本身。
	presenterMu sync.Mutex
	presenter   *PresenterBridge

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
	remoteMCP  []mcpclient.Client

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
	// riskyMu 保护 riskyTools 的并发读写：SetRiskyTools（设置页）
	// 与工具执行/风控判定（loop 并发）可同时发生，无锁读写 map
	// 会触发 concurrent map read/write fatal。外部一律经快照访问。
	riskyMu    sync.RWMutex
	riskyTools map[string]bool

	// 权限与会话级白名单
	permMu         sync.RWMutex
	confirmMu      sync.Mutex
	PermissionMode string
	sessionAllowed map[string]bool

	// 中途插队引导队列（使用独立锁，避免阻塞在 runMu 上）
	queueMu       sync.Mutex
	queuedInputs  []QueuedInput
	queueSeq      atomic.Int64
	droppedQueued atomic.Int64 // 队列满被淘汰的排队项计数
	// subAgentsOrder 记录子 agent 结果插入序，供有界淘汰（FIFO）。
	subAgentsOrder []string

	// 运行态与中断/插话控制句柄（使用独立锁，绝不阻塞在 runMu 上）
	ctrlMu          sync.Mutex
	runCtrl         *runControl
	masterMode      bool
	masterPolicySet bool
	masterPolicy    MasterModePolicy

	otlpMu       sync.RWMutex
	otlpExporter *OTLPExporter

	// v2 存储束、原生多厂商 Provider 注册表与 Go 原生三层 Middleware 拦截链
	providers        *provider.Registry
	stores           store.Bundle
	mwMu             sync.RWMutex
	runMiddlewares   []RunMiddleware
	modelMiddlewares []ModelMiddleware
	toolMiddlewares  []ToolMiddleware

	// v2 持久化 Run 协作暂停信号表
	durablePauseMu sync.Mutex
	pausedRuns     map[string]bool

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
	// sessionMu 只保护 CurrentSession 指针本身的读写。不能复用 runMu：
	// CurrentSessionID 在 Run 内部（trace/audit/上下文管线）也会被调用，
	// 而 Run 全程持有 runMu，复用会自死锁；UI 并发轮询当前会话 ID 与
	// SwitchSession 写指针之间靠这把锁同步。
	sessionMu sync.RWMutex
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

// NewAgent 构造 Agent（已废弃，推荐使用 agent.New(opts...)）。
func NewAgent() *Agent {
	ag, _ := New(WithEnv())
	return ag
}

// Stores 返回当前 Agent 注入的领域存储束。
func (a *Agent) Stores() store.Bundle {
	return a.stores
}

// Providers 返回当前 Agent 的原生多厂商 Provider 注册表。
func (a *Agent) Providers() *provider.Registry {
	return a.providers
}

// UseRunMiddleware 运行期追加 Run 层拦截器。
func (a *Agent) UseRunMiddleware(mws ...RunMiddleware) {
	a.mwMu.Lock()
	a.runMiddlewares = append(a.runMiddlewares, mws...)
	a.mwMu.Unlock()
}

// UseModelMiddleware 运行期追加 Model 层拦截器。
func (a *Agent) UseModelMiddleware(mws ...ModelMiddleware) {
	a.mwMu.Lock()
	a.modelMiddlewares = append(a.modelMiddlewares, mws...)
	a.mwMu.Unlock()
}

// UseToolMiddleware 运行期追加 Tool 层拦截器。
func (a *Agent) UseToolMiddleware(mws ...ToolMiddleware) {
	a.mwMu.Lock()
	a.toolMiddlewares = append(a.toolMiddlewares, mws...)
	a.mwMu.Unlock()
}

func (a *Agent) getRunMiddlewares() []RunMiddleware {
	a.mwMu.RLock()
	defer a.mwMu.RUnlock()
	if len(a.runMiddlewares) == 0 {
		return nil
	}
	return append([]RunMiddleware(nil), a.runMiddlewares...)
}

func (a *Agent) getModelMiddlewares() []ModelMiddleware {
	a.mwMu.RLock()
	defer a.mwMu.RUnlock()
	if len(a.modelMiddlewares) == 0 {
		return nil
	}
	return append([]ModelMiddleware(nil), a.modelMiddlewares...)
}

func (a *Agent) getToolMiddlewares() []ToolMiddleware {
	a.mwMu.RLock()
	defer a.mwMu.RUnlock()
	if len(a.toolMiddlewares) == 0 {
		return nil
	}
	return append([]ToolMiddleware(nil), a.toolMiddlewares...)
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
	src := a.riskyToolsSnapshot()
	if src == nil {
		src = defaultRiskyTools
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
	return a.estimateContextTokens()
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
	return EvaluateToolPolicyWithMeta(a.WorkDir, call, metaPtr, a.riskyToolsSnapshot())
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
