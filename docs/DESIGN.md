# `flint-way/core` v2 架构设计文档

> **状态**：已完成（Phase 1–5 全部落地并通过 `go vet ./...` 与 `go test ./... -count=1` 全量验收）  
> **适用范围**：`github.com/flint-way/core`（已保留 `NewAgent()` 薄封装，三端可平滑渐进升级）

---

## 1. 核心定位与演进原则

### 1.1 体系定位：`core` 是唯一内核真源

`flint-way/core` 是整个 Flintway 四仓体系（`core` / `cli` / `web` / `app`）的**唯一内核真源与纯 Go 智能体运行时底座**。所有端侧仓库仅围绕并依赖 `core` 做薄适配（工具注入、交互处理器、UI/CLI 渲染与配置装配），`core` 永远不反向服务或假设特定端侧形态。

### 1.2 v2 激进演进策略

- **零历史包袱**：项目尚未正式上线，v2 采用**激进重构策略**，直接将 `core` 重构至目标态架构，不保留冗余兼容层或过渡性胶水代码。
- **单向先行**：先完成 `core` 的全面重构与测试验收，`cli` / `web` / `app` 在 `core` 定稿并冻结契约后再统一适配升级。

### 1.3 不可违背的架构不变量

1. **零宿主耦合**：严禁导入任何 HTTP Server、SSE、WebSocket、CLI、TUI 或 GUI 框架；核心接口仅通过 `context.Context`、`EventBus` 与 `InteractionHandler` 与宿主交互。
2. **零业务工具偏见**：`core/tool` 仅提供 `Tool`、`MetadataProvider` 与 `Registry` 纯契约，不内置任何具体端侧业务工具（文件系统、Shell、HTTP 搜索等均由端侧或 MCP 注入）。
3. **安全与审批底线**：四级风控（`L0_SAFE` – `L3_FORBIDDEN`）与写操作事务边界不可绕过；`L2` 高危操作即使在 `auto` 模式下也必须强制人工确认且禁止会话记忆放行。

### 1.4 v1（P0–P2）已沉淀的可复用原语

v2 将保留并进一步模块化以下经验证的 v1 能力：
- 流式 ReAct 循环、Doom Loop 三振熔断、`A-B-A-B` 交替死循环检测、`MaxRunDuration` / `TokenBudget` 软着陆。
- 四级风控防火墙（`L0`–`L3`）与脱敏轮转审计日志。
- Dry-Run 预演暂存、`.flintway/verify.json` 验证与原子回滚（`CommitStagedVerified`）。
- 时间旅行检查点（自动快照、手动快照、`auto:before-restore`、分叉与 Diff）。
- 反事实轨迹回放（`DiffReplays`）与策略回归回放。
- 零依赖 OpenTelemetry OTLP/HTTP JSON 导出桥（`gen_ai.reasoning` / `gen_ai.chat` / `tool.*`）。
- 主人模式立即抢占打断原语（`SetMasterMode` / `Preempt` / `SubmitInput` / `EventPreempt`）。
- 纯 Go 轻量 Cron/间隔调度原语（`core/scheduler`）。

---

## 2. v2 包依赖拓扑

v2 采用严格无环分层架构：`types` 作为最底层共享类型层，向上依次为纯原语层、领域引擎层与顶层 `agent` 装配门面。

```mermaid
flowchart LR
    T["types (无环共享基础类型)"]

    subgraph P["底层纯原语层"]
        direction TB
        TB["tool (纯契约与注册表)"]
        PR["provider (OpenAI / Anthropic / Gemini)"]
        MCP["mcp (stdio + Streamable HTTP)"]
        ST_SQL["store/sqlite (modernc.org/sqlite + FTS5)"]
        ST_MEM["store/mem (单测内存实现)"]
        PL["platform (路径边界与 OS 沙箱)"]
        SC["scheduler (Cron / 间隔调度)"]
    end

    subgraph D["领域引擎层"]
        direction TB
        EV["agent/events (EventBus)"]
        PO["agent/policy (L0-L3 风控与审计)"]
        OB["agent/observability (Metrics / Trace / OTLP)"]
        MD["agent/model (跨厂商路由与 CostTracker)"]
        CTX["context (上下文编译器与三级压缩)"]
        MM["memory (Session / RAG / Experience / Skills)"]
        SB["sandbox (Dry-Run / Verify / Checkpoint)"]
        MA["multiagent (Actor / TaskBoard / Mailbox)"]
        RP["replay (反事实与策略回放)"]
        EVL["eval (Outcome + Trajectory 评测)"]
    end

    AG["agent (私有状态 + New(opts...) + Middleware 链)"]

    T --> TB
    T --> PR
    T --> MCP
    T --> ST_SQL
    T --> ST_MEM
    T --> PL
    T --> SC

    T --> EV
    T --> PO
    T --> OB
    T --> MD
    T --> CTX
    T --> MM
    T --> SB
    T --> MA
    T --> RP
    T --> EVL

    PR --> MD
    MCP --> TB
    PL --> MM
    PL --> SB
    SC --> EV
    RP --> EVL
    MM --> EVL

    EV --> AG
    PO --> AG
    OB --> AG
    MD --> AG
    CTX --> AG
    MM --> AG
    SB --> AG
    MA --> AG
    RP --> AG
    EVL --> AG
    TB --> AG
    ST_SQL --> AG
```

---

## 3. 五大核心支柱详细设计

### 3.1 支柱 1：内核基建与扩展契约

#### 3.1.1 `Agent` 私有化重构与 `Option` 构建器

彻底收拢 v1 中暴露在 `Agent` 结构体上的 80+ 公开字段与零散的 `EnableXxx()` 装配方法，消除对全局环境变量的隐式读取：
- 所有内部状态（`messages`、`sessionAllowed`、`runCtrl`、`router`、`stores` 等）全部私有化，仅暴露受控方法与只读快照。
- 统一采用 `agent.New(opts ...Option) (*Agent, error)` 配合强类型 `Config` 结构装配。

```go
package agent

type Option func(*Config) error

type Config struct {
    WorkDir          string
    Model            string
    PermissionMode   string
    MaxStep          int64
    MaxRunDuration   time.Duration
    TokenBudget      int64
    EnablePromptCache bool
    Stores           StoreBundle
    Providers        []provider.Provider
    Interaction      InteractionHandler
    RunMiddlewares   []RunMiddleware
    ModelMiddlewares []ModelMiddleware
    ToolMiddlewares  []ToolMiddleware
}

func New(opts ...Option) (*Agent, error)
```

#### 3.1.2 三层 Go 原生 Middleware 链

在现有 7 阶段声明式外部脚本钩子 `hooks.json` 之外，新增进程内 Go 原生三层 Middleware 拦截链（洋葱模型），分别服务**编码扩展**与**声明式外部脚本**两种场景：

```go
// RunMiddleware 拦截一次完整的 Agent.Run / Resume 执行生命周期。
type RunNext func(ctx context.Context, req *RunRequest) (*RunResult, error)
type RunMiddleware func(next RunNext) RunNext

// ModelMiddleware 拦截每一次 LLM 流式/非流式调用（用于限流、脱敏、缓存观测、A/B 注入等）。
type ModelNext func(ctx context.Context, req *provider.Request) (provider.Stream, error)
type ModelMiddleware func(next ModelNext) ModelNext

// ToolMiddleware 拦截每一次工具调用（用于参数校验、Dry-Run 拦截、L0 缓存、风控审批、OTLP Span）。
type ToolNext func(ctx context.Context, call *types.ToolCall) (*types.ToolResult, error)
type ToolMiddleware func(next ToolNext) ToolMiddleware
```

#### 3.1.3 领域窄接口存储抽象与纯 Go SQLite 默认实现

将分散的 JSONL 文件读写统一抽象为领域窄接口，避免单一臃肿的大 Repository 接口：

```go
type StoreBundle struct {
    Sessions    SessionStore
    Runs        RunStore
    Checkpoints CheckpointStore
    Experiences ExperienceStore
    TaskBoard   TaskBoardStore
    Mailbox     MailboxStore
    Evals       EvalStore
    Audit       AuditSink
    Traces      TraceSink
}
```

- **默认本地存储（`core/store/sqlite`）**：基于纯 Go `modernc.org/sqlite`（**零 CGO**），默认开启 `WAL` 模式、外键约束与 `busy_timeout`，并启用 **FTS5 全文检索**支撑经验召回、会话检索与审计查询。`AuditSink` 与 `TraceSink` 写入 SQLite 的同时保留可选 JSONL 导出通道，方便外部工具消费。
- **测试实现（`core/store/mem`）**：提供纯内存并发安全实现，确保单元测试毫秒级无磁盘 IO 运行。

---

### 3.2 支柱 2：模型协议与工具生态（`core/provider` & `core/mcp`）

#### 3.2.1 零重型 SDK 的多厂商原生 HTTP/SSE 驱动

与主流大模型厂商原生协议保持一致，在 `core/provider` 中以纯 Go `net/http` 实现零重型第三方 SDK 依赖的统一驱动，内置三大原生协议适配器：
1. **OpenAI**：兼容 Responses API 与 Chat Completions API（含 `reasoning_effort`、`response_format: json_schema`、`prompt_cache_key`）。
2. **Anthropic**：原生 Messages API（含 `thinking` 思考块与签名、`cache_control: {"type": "ephemeral"}` 显式断点、原生 `tool_use` / `tool_result`）。
3. **Google Gemini**：原生 `generateContent` / `streamGenerateContent`（含 `thought` / `thoughtSignature`、Context Caching、`responseSchema`、多模态 `inlineData` / `fileData`）。

```go
package provider

type Provider interface {
    Name() string // "openai" | "anthropic" | "gemini" | custom
    Stream(ctx context.Context, req *Request) (Stream, error)
    Complete(ctx context.Context, req *Request) (*Response, error)
    Embed(ctx context.Context, texts []string) ([][]float32, error)
}

type Request struct {
    Model          string
    SystemBlocks   []ContentBlock   // 支持逐块标记 CacheControl 断点
    Messages       []types.Message
    Tools          []tool.ToolDefinition
    ResponseSchema *JSONSchema      // 原生 JSON Schema 强结构化输出
    Thinking       *ThinkingConfig  // 统一思考预算/强度配置
    MaxTokens      int
    Temperature    *float64
}

type StreamEvent struct {
    Type           EventType        // text_delta | reasoning_delta | tool_call_delta | usage | done | error
    Text           string
    Reasoning      string
    ReasoningSig   string           // 透传 Anthropic/Gemini 思考签名，保障多轮工具调用校验通过
    ToolCall       *types.ToolCall
    Usage          *types.Usage
    Err            error
}
```

#### 3.2.2 跨厂商故障转移与 `core/mcp` 远程协议升级

- **`agent/model.ModelRouter` 升级**：支持跨厂商健康度追踪与故障转移（例如 Anthropic 主模型触发 `429`/`529` 冷却时自动降级到 OpenAI 或 Gemini 同能力模型，并在协议层自动完成消息与思考块降级适配）。
- **`core/mcp` 升级**：在现有 `stdio` 子进程传输基础上，对齐最新 MCP 规范新增 **`Streamable HTTP (SSE)`** 远程传输驱动，支持 Bearer Token / OAuth 鉴权头注入、会话 ID（`Mcp-Session-Id`）维护、断线重连与运行时 `notifications/tools/list_changed` 工具列表热刷新。

---

### 3.3 支柱 3：上下文工程与极致长程自治（`core/context` + Durable Run + Phase/Milestone）

#### 3.3.1 分层上下文编译器与 Prompt Cache 稳定性

新增 `core/context` 包替代散落的拼接逻辑，将每次请求上下文严格划分为三个物理区段，保证静态前缀字节级稳定以最大化厂商 Prompt Cache 命中率：

1. **稳定前缀区（Prefix，带 `CacheControl` 断点）**：系统核心提示词 + 工具定义列表（按名称稳定排序）+ 分层 `AGENT.md` + 已启用 `SKILL.md` 摘要目录。
2. **历史消息区（History）**：经过三级渐进压缩裁剪后的规范化对话与工具轨迹（保持单调追加直到触发折叠阈值）。
3. **动态尾注区（Tail，不破坏前缀缓存）**：当前轮召回的 `verified` 经验、懒加载 RAG 片段、当前 `Milestone` 状态与 `Todo` 清单。

#### 3.3.2 分层 Token 预算与三级渐进压缩

当历史区 Token 占用触及预算水位线时，按以下三级阶梯自动压缩，而非粗暴截断：
- **Tier 1（大输出落盘引用）**：超出阈值的单次工具输出写入 `ScratchDir` 并替换为文件路径 + 头尾摘要。
- **Tier 2（旧轮次工具细节折叠）**：保留近 $N$ 轮完整工具入参/出参，将更早轮次的成功只读工具调用折叠为单行操作摘要（保留失败报错与写操作路径）。
- **Tier 3（结构化摘要归档）**：触发结构化增量摘要器，生成含「已完成目标 / 关键文件变更 / 未决风险 / 下一步」的结构化摘要块替代旧历史段，原消息仍完整保留在 SQLite 与 Checkpoint 中供时间旅行恢复。

#### 3.3.3 SQLite 持久化 Run 状态机

将单次内存态 `Run` 升级为可跨进程挂起与恢复的**持久化状态机**。每次步骤边界、工具调用前后、审批挂起前均原子落库至 `runs` 表：

```mermaid
stateDiagram-v2
    [*] --> Pending: CreateRun
    Pending --> Running: Start / AcquireLease
    Running --> WaitingApproval: 触发 L1/L2 审批
    WaitingApproval --> Running: 收到 ConfirmDecision
    Running --> WaitingInput: 触发 AskUser
    WaitingInput --> Running: 收到用户回答
    Running --> Paused: 收到 Pause / 进程优雅退出
    Paused --> Running: Resume(RunID)
    Running --> Scheduled: 进入等待定时唤醒 / 下阶段调度
    Scheduled --> Running: Scheduler 触发唤醒
    Running --> Completed: 全部 Milestone 完成且无阻塞
    Running --> Failed: 不可恢复错误 / 触及硬预算 / 验证失败
    Running --> Cancelled: Master Preempt / Cancel
    WaitingApproval --> Cancelled: Cancel
    WaitingInput --> Cancelled: Cancel
    Paused --> Cancelled: Cancel
    Scheduled --> Cancelled: Cancel
```

**精确续跑语义**：`Resume(ctx, runID)` 从 SQLite 加载 `StepIndex`、精确消息切片、未完成的 `PendingToolCall`、输入队列（`QueuedInputs`）、剩余 Token/时间预算以及 `DryRun` 暂存快照，直接从断点继续执行，不丢失任何中间工具上下文。

#### 3.3.4 显式子任务阶段图（Phase / Milestone）与 Scheduler 联动

面向跨小时/跨天的极致长程自治任务，引入显式 `Milestone` 阶段控制器：

```go
type Milestone struct {
    ID            string
    RunID         string
    Seq           int
    Title         string
    Goal          string
    Preconditions []string         // 前置依赖 Milestone ID
    ExitCriteria  []string         // 退出断言描述或验证命令
    MaxSteps      int64
    MaxCostUSD    float64
    Status        MilestoneStatus  // pending | active | completed | failed | skipped
    Handoff       *HandoffSummary  // 阶段结束生成的结构化交接单（传给下一阶段）
}
```

- 每个 Milestone 完成后自动生成结构化 `HandoffSummary` 并触发自动检查点；下一阶段仅加载核心前缀 + 上一阶段 `HandoffSummary`，大幅降低长程任务的上下文腐化。
- **与 `core/scheduler` 联动**：支持长程任务显式进入 `Scheduled` 状态（例如「等待外部构建/CI/定时器 30 分钟后继续验收」或周期性巡检目标），由 `scheduler` 在触发时刻通过 `Resume(runID)` 自动唤醒继续执行。

---

### 3.4 支柱 4：多智能体纯动态 Actor 协同（`core/multiagent`）

**架构裁决**：彻底废弃静态 DAG 流水线（移除 `run_pipeline` 与 `ValidatePipelineDAG`），统一升级为 **Coordinator + SQLite 共享任务板（TaskBoard）+ 点对点异步消息总线（Mailbox）** 的纯动态 Actor 协同模型。

#### 3.4.1 可扩展角色体系与 `git worktree` 隔离

- **可扩展 `RoleSpec`**：不再硬编码仅限 4 个角色，改为可注册的 `RoleSpec`（描述系统提示词、工具白名单/黑名单、最大嵌套深度、默认模型档位、是否启用 `worktree` 隔离），内置 `researcher`、`coder`、`reviewer`、`auditor`、`coordinator` 作为默认预设。
- **写隔离保障**：并行修改文件的 Actor 自动分配独立 `git worktree` 分支，合并前支持由 `reviewer` Actor 审阅并触发 `.flintway/verify.json` 验证。

#### 3.4.2 核心协同原语（`TaskBoard`、`Mailbox`、`AgentCoordinator`）

```go
package multiagent

type TaskBoard interface {
    CreateTask(ctx context.Context, task *BoardTask) error
    ClaimTask(ctx context.Context, taskID, ownerAgentID string) error // 基于 SQLite 原子 CAS 抢占
    UpdateStatus(ctx context.Context, taskID string, status BoardTaskStatus, artifact string) error
    ListTasks(ctx context.Context, rootRunID string) ([]*BoardTask, error)
}

type Mailbox interface {
    Send(ctx context.Context, msg *AgentMessage) error
    Subscribe(agentID string) <-chan *AgentMessage // 响应式唤醒，严禁轮询
    Ack(ctx context.Context, messageID string) error
}

type AgentCoordinator interface {
    Spawn(ctx context.Context, spec SpawnSpec) (agentID string, err error)
    DispatchMessage(ctx context.Context, toAgentID string, payload string) error
    WaitOrYield(ctx context.Context, rootRunID string) error
    Kill(ctx context.Context, agentID string) error
}
```

#### 3.4.3 全链路风控审批与抢占级联透传

- **审批透传**：任意子 Actor 触发 `L1` / `L2` 高风险工具时，通过携带 `AgentID`、`Role`、`ParentRunID` 的 `ToolConfirmRequest` 统一路由至顶层宿主 `InteractionHandler`，杜绝子代理后台静默越权或阻塞死锁。
- **抢占级联**：顶层触发主人模式 `Preempt` 或 `Cancel` 时，通过 `context` 与控制句柄级联下发至所有活跃子 Actor；若某子 Actor 正处于写文件/事务提交临界区，等待其完成当前原子提交或触发回滚后再安全退出。

---

### 3.5 支柱 5：评测驱动的受控自进化（`core/eval` + Experience Lifecycle）

#### 3.5.1 `core/eval` 声明式评测引擎

新增 `core/eval` 包，底层复用 `core/replay` 的隔离工作区（`git worktree`）与反事实重跑能力，建立「结果 + 轨迹」双维度评测体系：

```go
package eval

type EvalCase struct {
    ID               string
    Task             string
    FixtureDir       string
    OutcomeAsserts   []OutcomeAssertion    // 文件存在/正则匹配/命令退出码/JSON Schema 校验
    TrajectoryAsserts []TrajectoryAssertion // 必经工具、禁用工具、最大步数、最高成本、无 Doom Loop
    JudgePrompt      string                // 可选：LLM-as-a-Judge 评分标准
}

type EvalReport struct {
    SuiteID     string
    PassRate    float64
    TotalTokens int64
    TotalCost   float64
    Results     []EvalCaseResult
}
```

支持通过确定性阈值（如 `PassRate == 1.0`、无新增成本退化）作为 **CI 回归门禁**。

#### 3.5.2 经验生命周期状态机（`draft → verified → deprecated`）

彻底解决自动经验写入导致「错误偏见自我强化（Prompt Pollution）」的问题：

```mermaid
stateDiagram-v2
    [*] --> Draft: 失败轨迹自动蒸馏 / 人工纠错提取
    Draft --> Verified: 回放验证正收益 (Eval 通过) / 人工显式确认
    Draft --> Deprecated: 回放无收益或引发退化
    Verified --> Deprecated: 连续负反馈衰减 / TTL 过期 / 人工废弃
    Deprecated --> [*]
```

- **默认隔离**：自动蒸馏产生的经验默认标记为 `draft`，**严禁自动注入生产上下文尾注区**。
- **受控晋升**：仅当该经验在对应失败用例的 `eval`/`replay` 重跑中证明能提升成功率（或经宿主人工确认），才晋升为 `verified` 进入在线召回池。
- **退化淘汰**：在线跟踪 `verified` 经验的引用次数与后续任务成败比，触发负反馈阈值或过期后自动降级为 `deprecated`。

---

## 4. SQLite 核心表结构设计（`core/store/sqlite`）

所有本地持久化数据统一收口于单一 SQLite 数据库（默认 `~/.flintway/flintway.db`，开启 `WAL` + `FTS5`）：

| 表名 | 所属领域 | 核心字段与索引说明 |
| :--- | :--- | :--- |
| `sessions` | 会话管理 | `id (PK)`, `title`, `work_dir`, `model`, `summary`, `created_at`, `updated_at` |
| `messages` | 会话消息 | `id (PK)`, `session_id (IDX)`, `seq`, `role`, `content_json`, `reasoning`, `tool_calls_json`, `token_count`, `created_at` |
| `runs` | 持久化状态机 | `id (PK)`, `session_id (IDX)`, `parent_run_id`, `status`, `step_index`, `pending_tool_json`, `queued_inputs_json`, `dryrun_snapshot_json`, `budget_used_json`, `lease_until`, `updated_at` |
| `milestones` | 长程阶段图 | `id (PK)`, `run_id (IDX)`, `seq`, `title`, `goal`, `preconditions_json`, `exit_criteria_json`, `status`, `handoff_json` |
| `checkpoints` | 时间旅行 | `id (PK)`, `session_id (IDX)`, `run_id`, `label`, `msg_seq`, `metrics_json`, `created_at` |
| `experiences` | 经验库 | `id (PK)`, `scope (global/project)`, `category`, `status (draft/verified/deprecated)`, `title`, `content`, `tags_json`, `hit_count`, `fail_count`, `expires_at`, `updated_at` |
| `experiences_fts` | 经验全文检索 | `FTS5` 虚表（索引 `title`, `content`, `tags`），加速中文/英文混合经验召回 |
| `task_board` | Actor 任务板 | `id (PK)`, `root_run_id (IDX)`, `title`, `description`, `status`, `owner_agent_id`, `deps_json`, `artifact`, `version (乐观锁)` |
| `agent_messages` | Actor Mailbox | `id (PK)`, `root_run_id (IDX)`, `from_agent`, `to_agent (IDX)`, `kind`, `payload`, `acked_at`, `created_at` |
| `eval_runs` / `eval_results` | 评测引擎 | 套件批次元数据、单用例 `passed`、断言明细、`tokens`、`cost_usd`、`replay_id` |
| `audit_logs` / `audit_logs_fts` | 安全审计 | `id (PK)`, `run_id`, `agent_id`, `tool_name`, `risk_tier`, `decision`, `args_masked`, `created_at`（支持 `FTS5` 检索与可选 JSONL 导出） |
| `traces` | 运行轨迹 | `id (PK)`, `run_id (IDX)`, `step`, `event_type`, `payload_json`, `created_at`（支持按 `run_id` 导出 JSONL 供 `replay` 消费） |

---

## 5. 分阶段实施路线图与验收标准

> **实施纪律**：全程仅在 `core/` 内推进，每完成一个 Phase 必须全量通过 `go vet ./...` 与 `go test ./... -count=1` 才可进入下一阶段；全部 5 个 Phase 完成后再启动 `cli` / `web` / `app` 三端适配。

| 阶段 | 核心内容与交付物 | 依赖 | 状态 / 验收门禁 |
| :--- | :--- | :--- | :--- |
| **Phase 1：底座重构** | `Agent` 私有化 + `agent.New(opts...)` + `Config` 去环境变量；`Run/Model/ToolMiddleware` 三层拦截链；领域 `StoreBundle` 窄接口；`core/store/sqlite`（`modernc.org/sqlite` + WAL + FTS5）与 `core/store/mem` | 无 | **已完成** — `store/mem`、`store/sqlite`、`agent` 验收全绿 |
| **Phase 2：模型与工具生态** | 新建 `core/provider`（OpenAI / Anthropic / Gemini 原生 HTTP/SSE 驱动、`ReasoningSig`、`CacheControl`、`ResponseSchema`）；`ModelRouter` 跨厂商故障转移；`core/mcp` 支持 `Streamable HTTP (SSE)` 与工具热刷新 | Phase 1 | **已完成** — `provider`、`mcp`、`agent` 跨厂商故障转移全绿 |
| **Phase 3：上下文与长程自治** | 新建 `core/context`（前缀缓存保护 + Tier 1–3 渐进压缩）；`Run` 持久化状态机（`WaitingApproval`/`Paused`/`Scheduled` + `Resume(runID)`）；`Milestone` 阶段图 + `scheduler` 定时唤醒续跑 | Phase 1, 2 | **已完成** — `context`、`agent` 跨进程续跑与定时唤醒全绿 |
| **Phase 4：纯动态多智能体** | 移除静态 DAG（`run_pipeline`）；落地 `TaskBoard`（SQLite CAS 抢占）、`Mailbox`（响应式无轮询唤醒）、可扩展 `RoleSpec` 与 `git worktree` 隔离；子代理 `L1/L2` 审批与主人模式 `Preempt` 级联透传 | Phase 1, 3 | **已完成** — `multiagent`、`agent` 动态协同与级联抢占全绿 |
| **Phase 5：评测与自进化闭环** | 新建 `core/eval`（`Outcome` + `Trajectory` + `LLM Judge` + CI 门禁）；打通失败轨迹自动蒸馏 `draft` → `eval`/`replay` 验证晋升 `verified` → 负反馈自动 `deprecated` 全闭环 | Phase 3, 4 | **已完成** — `eval` 基准套件与自进化生命周期全绿 |

---

## 6. 端侧适配影响评估与迁移指南

### 6.1 三端改动量评估

由于 `core` 保留了 `NewAgent()`（内部薄封装 `New(WithEnv())`），**`web` 与 `app` 两端无任何编译破坏性变更**，可按需渐进接入 v2 新能力：

| 端侧仓库 | 破坏性改动 | 影响范围说明 |
| :--- | :--- | :--- |
| **`flint-way/web`** | **零破坏** | 未使用已移除的 `PipelineNode` / `RunPipeline`，可直接编译；仅在接入 `sqlite.Open` / `agent.New` / `provider` 时按需调整 `internal/runtime/runtime.go` |
| **`flint-way/app`** | **零破坏** | 未使用已移除的 `PipelineNode` / `RunPipeline`，可直接编译；同上按需在 `internal/runtime/runtime.go` 升级装配方式 |
| **`flint-way/cli`** | **极小（3 个文件）** | 仅 `cli/internal/cli/bridge.go`、`commands_model.go`、`commands_workflow.go` 引用了已废弃的 `Pipeline` / `run_pipeline`，需清理或切换为 `multiagent.Coordinator` + `TaskBoard` |

### 6.2 推荐迁移方式（从 v1 到 v2）

```go
st, err := sqlite.Open(filepath.Join(cfgDir, "flintway.db"))
if err != nil {
    return err
}

ag, err := agent.New(
    agent.WithWorkDir(workDir),
    agent.WithModel("claude-sonnet-4"),
    agent.WithAvailableModels("claude-sonnet-4", "gpt-5"),
    agent.WithProviders(
        provider.NewAnthropic(provider.AnthropicConfig{APIKey: antKey}),
        provider.NewOpenAI(provider.OpenAIConfig{APIKey: oaiKey}),
    ),
    agent.WithStores(st.Bundle()),
    agent.WithPromptCache(true),
    agent.WithPermissionMode(agent.PermissionAsk),
)
if err != nil {
    return err
}
defer ag.Close() // 自动释放 MCP 连接与 SQLite Bundle
```

- **远程 MCP 接入**：`ag.EnableRemoteMCP(ctx, mcp.HTTPConfig{Endpoint: url, BearerToken: tok})`
- **长程任务断点续跑**：`ag.StartDurableRun(ctx, opts)` / `ag.PauseRun(ctx, runID)` / `ag.ResumeRun(ctx, runID)`
- **纯动态多智能体**：使用 `multiagent.NewTaskBoard` + `multiagent.NewMailbox` + `multiagent.NewCoordinator` 替代原 `RunPipeline`
