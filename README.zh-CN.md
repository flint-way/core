<div align="center">
  <a href="https://github.com/flint-way/core">
    <img src="docs/hero.svg" alt="Flintway Core Hero Banner" width="100%" />
  </a>

  <p align="center">
    <strong>零端侧耦合的生产级 Go 多智能体内核 —— 流式 ReAct 循环、四级风控防火墙、事务性预演回滚、时间旅行检查点、反事实轨迹回放与 DAG 多智能体编排。</strong>
  </p>

  <p align="center">
    <a href="https://go.dev/"><img src="https://img.shields.io/badge/Go-1.27+-18181b?style=flat-square&logo=go&logoColor=white" alt="Go 1.27+" /></a>
    <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-f59e0b?style=flat-square" alt="MIT License" /></a>
    <a href="https://github.com/flint-way/core/stargazers"><img src="https://img.shields.io/github/stars/flint-way/core?style=flat-square&color=18181b&labelColor=27272a" alt="GitHub Stars" /></a>
    <a href="https://github.com/flint-way/core/issues"><img src="https://img.shields.io/github/issues/flint-way/core?style=flat-square&color=18181b&labelColor=27272a" alt="GitHub Issues" /></a>
    <img src="https://img.shields.io/badge/Host_Coupling-Zero_(Pure_Go)-10b981?style=flat-square" alt="Zero Host Coupling" />
  </p>

  <p align="center">
    <a href="README.md">English</a> | <strong>简体中文</strong>
  </p>

  <p align="center">
    <a href="#为什么选择-flintway-core">核心优势</a> ·
    <a href="#架构与执行流程">架构流程</a> ·
    <a href="#快速开始">快速开始</a> ·
    <a href="#包结构总览">包结构</a> ·
    <a href="#路线图">路线图</a>
  </p>
</div>

---

## Flintway 四仓生态

Flintway 采用彻底物理隔离的四仓架构，依赖严格单向——**`core` 永远不导入任何 HTTP、SSE、CLI 或 GUI 包**：

| 仓库 | 定位 | 仓库地址 |
| :--- | :--- | :--- |
| **`flint-way/core`** | 纯 Go 多智能体内核与 SDK（**本仓库**） | [github.com/flint-way/core](https://github.com/flint-way/core) |
| **`flint-way/cli`** | 独立纯终端 REPL 与自动化 CLI | [github.com/flint-way/cli](https://github.com/flint-way/cli) |
| **`flint-way/web`** | 沙箱隔离 Web 工作台与 REST/SSE 服务 | [github.com/flint-way/web](https://github.com/flint-way/web) |
| **`flint-way/app`** | Wails v3 原生桌面工作站 | [github.com/flint-way/app](https://github.com/flint-way/app) |

---

## 为什么选择 Flintway Core

市面上大多数自研 Agent 框架止步于百行 `for` 循环，而 **`flint-way/core`** 直接交付了可上生产的风控、容灾与可观测基础设施：

| 维度 | Flintway Core | 常见自研 Agent |
| :--- | :--- | :--- |
| **推理内核** | OpenAI 兼容流式 ReAct，默认**不限步数**（`MAX_STEP=0`）、Doom Loop 三振熔断、`A-B-A-B` 交替死循环检测、`MaxRunDuration` / `TokenBudget` 软着陆 | 写死 10 步上限，长任务直接截断 |
| **韧性容灾** | 主循环与每个工具独立 `recover()`；L0 只读工具退避重试；多模型 `429`/`5xx`/`402`/`404` 自动冷却熔断与故障转移；模型不支持图片时自动降级纯文本重试 | 一处 panic 整个会话崩 |
| **风控防火墙** | 四级风险 `L0_SAFE` → `L3_FORBIDDEN` + 四种权限模式（`readonly` / `ask` / `fast` / `auto`）；**`L2` 在 `auto` 模式下仍强制人工审批且禁止记住**；`audit.jsonl` 自动 `***MASKED***` 脱敏轮转 | 一个 `--dangerously-skip-permissions` 了事 |
| **事务性写入** | Dry-Run 预演暂存 → Diff 审阅 → `CommitStagedVerified` 执行 `.flintway/verify.json`（如 `go test ./...`），**失败自动原子回滚全部文件**并把报错回灌模型自修 | 改坏了让用户自己 `git checkout .` |
| **时间旅行** | 每轮自动检查点、手动快照（回退前自动建 `auto:before-restore`）、任意检查点分叉独立会话、检查点 Diff（消息/轮次/工具/Token） | 无 |
| **反事实回放** | 从 JSONL 轨迹提取原任务重新真跑，支持替换模型/提示词/工具集与 `git worktree` 隔离；`DiffReplays` 自动对比分叉点、文件集合、Δsteps / Δtokens / Δcost 与答案相似度 | 无 |
| **多智能体** | `researcher` / `coder` / `reviewer` / `auditor` 最小权限角色团（禁递归派发），`git worktree` 隔离分支；Kahn 环检测 DAG `run_pipeline` + `review_by` 打回自动返工 | 一个 prompt 里写“你现在是三个专家” |
| **记忆与扩展** | 双作用域 JSONL 经验库 + 运行前自动召回、三级渐进 `SKILL.md`、懒加载本地 RAG（Embedding ↔ TF-IDF 自动降级）、stdio MCP 与 7 阶段 `hooks.json` | 往系统提示词里硬塞 `memory.txt` |

---

## 架构与执行流程

### 1. 推理循环、风控防火墙与事务提交闭环

```mermaid
flowchart TD
    U["用户输入或任务指令"] --> CTX["上下文管线 (AGENT.md + Skills + 经验召回 + 懒加载 RAG)"]
    CTX --> LLM["多模型路由与熔断故障转移 (429 / 5xx 冷却)"]
    LLM -->|流式内容与事件| BUS["EventBus (17 种事件类型)"]
    LLM -->|工具调用| DISP["工具调度器 + L0 只读缓存"]
    DISP --> POL{"风控防火墙 (L0-L3)"}
    POL -->|"L0_SAFE 或已授权"| EXEC["工具执行 + recover() 隔离"]
    POL -->|"需 L1/L2 审批"| IH["InteractionHandler (宿主同步决策)"]
    IH -->|允许| EXEC
    IH -->|拒绝| LLM
    EXEC -->|开启 Dry-Run| DR["预演暂存 Diff 沙箱"]
    DR --> VER{"CommitStagedVerified (.flintway/verify.json)"}
    VER -->|通过| CP["自动检查点 + JSONL 轨迹 + 审计落盘"]
    VER -->|失败| RB["原子回滚全部文件 + 报错回灌模型"]
    RB --> LLM
    EXEC -->|直写模式| CP
    CP --> LLM
```

### 2. 零耦合包依赖拓扑

```mermaid
flowchart LR
    T["types (无环共享基础类型)"] --> EV["agent/events"]
    T --> OB["agent/observability"]
    T --> PO["agent/policy"]
    T --> MD["agent/model"]
    T --> SB["sandbox"]
    T --> MM["memory"]
    T --> MA["multiagent"]
    T --> RP["replay"]
    T --> SC["scheduler"]
    T --> TB["tool (纯契约与注册表)"]
    PL["platform"] --> MM
    EV --> AG["agent (薄门面公开 API)"]
    OB --> AG
    PO --> AG
    MD --> AG
    SB --> AG
    MM --> AG
    MA --> AG
    RP --> AG
    SC --> EV
    TB --> AG
```

---

## 快速开始

```bash
go get github.com/flint-way/core
```

### 示例 1：最小流式 ReAct Agent

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/flint-way/core/agent"
	"github.com/flint-way/core/tool"
)

type echoTool struct{}

func (e *echoTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{Name: "echo", Description: "Echo input"}
}
func (e *echoTool) Execute(_ context.Context, arg string) (string, error) { return arg, nil }

func main() {
	ag := agent.NewAgent()
	defer ag.Close()

	// 按需注册任意实现 tool.Tool 接口的端侧或自定义工具
	_ = ag.Register(&echoTool{})

	// 订阅统一 EventBus
	ag.Subscribe(func(ev agent.Event) {
		switch ev.Type {
		case agent.EventContentDelta:
			fmt.Print(ev.Text)
		case agent.EventToolCallStart:
			fmt.Printf("\n[tool] %s\n", ev.ToolName)
		}
	})

	ans, err := ag.Run(context.Background(), "请总结当前仓库的包结构与职责。")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("\n完成:", ans)
}
```

### 示例 2：并发安全的宿主审批接入（`InteractionHandler`）

```go
ag.SetInteractionHandler(agent.InteractionFuncs{
	ConfirmTool: func(ctx context.Context, req agent.ToolConfirmRequest) (agent.ConfirmDecision, error) {
		fmt.Printf("[%s] 是否允许执行 %s？（作用域: %s）\n", req.RiskTier, req.ToolName, req.ScopeKey)
		return agent.ConfirmDecision{Allowed: true, RememberSession: false}, nil
	},
})
```

---

## 包结构总览

<details>
<summary><strong>点击展开全部 12 个核心子包与职责说明</strong></summary>

| 子包 | 核心职责 |
| :--- | :--- |
| `types` | 无环共享领域类型（`Message`、`ToolCall`、`Attachment`、`TaskStep`、`TodoItem`、`RunStatus`、`QueuedInput`） |
| `agent` | `Agent` 薄门面、ReAct `loop.go` / `lifecycle.go`、`exec.go`、`request.go`、`InteractionHandler`、MCP、Hooks、上下文管线 |
| `agent/events` | 统一事件总线 `EventBus`（17 种事件类型，支持 panic 隔离） |
| `agent/observability` | 线程安全 `Metrics` 快照（Prompt Cache 命中率、按模型美元分账）与脱敏 JSONL 轨迹记录 |
| `agent/policy` | 四级风控（`L0_SAFE` – `L3_FORBIDDEN`）、写工具真源 `IsFSWriteTool`、脱敏轮转 `audit.jsonl` |
| `agent/model` | 多模型路由、熔断冷却故障转移、`Pricer` 价目与三闸门 `CostTracker`（soft / hard / per-run） |
| `sandbox` | 预演暂存、`.flintway/verify.json` 事务性提交回滚、时间旅行检查点与分叉、L0 只读缓存 |
| `memory` | 会话持久化、懒加载 RAG（`VectorStore` 适配器 + 增量索引 + TF-IDF）、双作用域经验库、三级渐进 `SKILL.md`、分层 `AGENT.md` |
| `multiagent` | 角色规范（`researcher` / `coder` / `reviewer` / `auditor`）、Kahn 环检测 DAG `run_pipeline`、`git worktree` 隔离 |
| `replay` | 反事实轨迹回放（`DiffReplays`）与策略回归回放 |
| `scheduler` | 纯 Go 轻量 Cron/间隔调度原语（支持 `@every` 与 5 段 Cron、JSON 持久化、panic 隔离） |
| `tool` | `Tool`、`MetadataProvider` 与 `Registry` 纯契约（零具体业务工具绑定） |
| `platform` | 跨平台 `~/.flintway` 配置目录（`ConfigDir`）、路径边界检查与 OS 命令沙箱辅助 |

</details>

---

## 测试与验证

```bash
go vet ./...
go test ./... -count=1
```

## 路线图

- [x] 默认不限步流式 ReAct 循环 + Doom Loop / `A-B-A-B` 熔断器
- [x] 四级风控策略（`L0`–`L3`）、`InteractionHandler` 与脱敏 `audit.jsonl`
- [x] Dry-Run 预演暂存 + `.flintway/verify.json` 原子回滚
- [x] 时间旅行检查点、反事实 `DiffReplays` 与 DAG 多智能体流水线
- [x] 基座纯化完成（移除 `core/tool/builtin`；新增统一多模态 `Attachment`、可插拔 `VectorStore` 与 `core/scheduler`）
- [x] 主人模式立即抢占原语（`SetMasterMode`、`Preempt`、`SubmitInput`、`EventPreempt` 与写安全隔离）
- [x] OpenTelemetry OTLP/HTTP 轨迹与推理过程导出桥（`observability.OTLPExporter`、`Agent.EnableOTLP`、`gen_ai.reasoning` Span）

## 参与贡献

欢迎提交 Issue 与 Pull Request！请务必保持 `core` 零 HTTP / SSE / CLI / GUI 耦合，并在提交前跑通 `go test ./... -count=1`。

## 开源协议

基于 [MIT License](LICENSE) 开源。

## Star History

<a href="https://star-history.com/#flint-way/core&Date">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=flint-way/core&type=Date&theme=dark" />
    <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/svg?repos=flint-way/core&type=Date" />
    <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=flint-way/core&type=Date" />
  </picture>
</a>
