<div align="center">
  <img src="docs/hero.svg" alt="flintway core" width="100%" />

  <p>
    <strong>零端侧耦合的生产级 Go 多智能体内核 —— 原生多厂商流式 ReAct、纯 Go SQLite+FTS5、四级风控防火墙、持久化长程自治与动态 Actor 协同。</strong>
  </p>

  <p>
    <a href="README.md">English</a> · <strong>简体中文</strong> · <a href="docs/DESIGN.md">设计文档</a>
  </p>
</div>

## 快速开始

需要 Go 1.27+。

```bash
go get github.com/flint-way/core
```

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/flint-way/core/agent"
	"github.com/flint-way/core/provider"
	"github.com/flint-way/core/store/sqlite"
	"github.com/flint-way/core/tool"
)

type echoTool struct{}

func (e *echoTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{Name: "echo", Description: "Echo input"}
}
func (e *echoTool) Execute(_ context.Context, arg string) (string, error) { return arg, nil }

func main() {
	st, err := sqlite.Open("./flintway.db")
	if err != nil {
		log.Fatal(err)
	}

	ag, err := agent.New(
		agent.WithModel("your_default_model"),
		agent.WithProviders(provider.NewOpenAI(provider.OpenAIConfig{
			BaseURL: "<your-openai-compatible-endpoint>",
			APIKey:  "sk-xxx",
		})),
		agent.WithStores(st.Bundle()),
		agent.WithTools(&echoTool{}),
		agent.WithPromptCache(true),
	)
	if err != nil {
		log.Fatal(err)
	}
	defer ag.Close()

	ag.Subscribe(func(ev agent.Event) {
		if ev.Type == agent.EventContentDelta {
			fmt.Print(ev.Text)
		}
	})

	ans, err := ag.Run(context.Background(), "请总结当前仓库的包结构与职责。")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("\n完成:", ans)
}
```

通过 `InteractionHandler` 接入并发安全的宿主审批：

```go
ag.SetInteractionHandler(agent.InteractionFuncs{
	ConfirmTool: func(ctx context.Context, req agent.ToolConfirmRequest) (agent.ConfirmDecision, error) {
		fmt.Printf("[%s] 是否允许执行 %s？（作用域: %s）\n", req.RiskTier, req.ToolName, req.ScopeKey)
		return agent.ConfirmDecision{Allowed: true}, nil
	},
})
```

## 核心能力

| 能力 | 说明 |
| :--- | :--- |
| **多厂商 ReAct 推理引擎** | 原生 OpenAI / Anthropic / Gemini HTTP/SSE 驱动（支持思考签名透传、Prompt Cache、JSON Schema 结构化输出）、默认不限步数、Doom Loop / `A-B-A-B` 熔断及 `Run`/`Model`/`Tool` 三层拦截链。 |
| **主人模式实时抢占** | 内置 `SetMasterMode`、`Preempt`、`SubmitInput`、`EventPreempt` 与写安全取消隔离，允许宿主在执行中途随时插话改向而不破坏本地文件。 |
| **四级风控与事务沙箱** | `L0_SAFE`–`L3_FORBIDDEN` 分级审批、同步 `InteractionHandler`、脱敏轮转 `audit.jsonl`、Dry-Run 预演暂存与 `.flintway/verify.json` 原子回滚，以及时间旅行检查点。 |
| **纯 Go 持久化与长程自治** | 纯 Go SQLite（`modernc.org/sqlite`，WAL + FTS5）与内存单测实现；持久化 `Run` 状态机支持跨进程 `Pause`/`Resume` 精确续跑、`Milestone` 阶段交接与 `scheduler` 定时唤醒。 |
| **上下文工程与 MCP** | 字节级稳定前缀编译器（保障 Prompt Cache 命中）配合 Tier 1–3 三级渐进压缩、懒加载 RAG / `SKILL.md` / `AGENT.md`，以及统一 `stdio` + Streamable HTTP (SSE) MCP 客户端。 |
| **动态 Actor 多智能体** | `Coordinator` + SQLite CAS `TaskBoard` + 无轮询响应式 `Mailbox`，支持可扩展 `RoleSpec`、`git worktree` 隔离以及审批与抢占级联透传。 |
| **评测与受控自进化** | 声明式 `eval` 引擎（Outcome / Trajectory / LLM Judge / CI 门禁）、反事实 `replay`（`DiffReplays`），以及 `draft → verified → deprecated` 经验生命周期。 |

## 包结构

| 子包 | 核心职责 |
| :--- | :--- |
| `types` | 无环共享领域类型（`Message`、`ToolCall`、`Attachment`、`RunStatus`、`QueuedInput`） |
| `agent` | `agent.New(opts...)`、`Run`/`Model`/`ToolMiddleware`、`DurableRun` 与 `Milestone` 编排 |
| `agent/events` · `observability` · `policy` · `model` | 类型化 `EventBus`（17 种事件）、`Metrics`/OTLP/轨迹、L0–L3 风控与审计、多模型故障转移与 `CostTracker` |
| `provider` | 零重型 SDK 的原生 OpenAI / Anthropic / Gemini HTTP/SSE 驱动 |
| `store` · `store/sqlite` · `store/mem` | 10 个领域窄接口、纯 Go SQLite（WAL + FTS5）默认实现与内存单测实现 |
| `context` · `memory` | 分层前缀/压缩编译器、会话存储、懒加载 RAG（`VectorStore` + TF-IDF）、经验库、`SKILL.md`、`AGENT.md` |
| `sandbox` · `replay` | Dry-Run 暂存、`.flintway/verify.json` 原子提交回滚、时间旅行检查点、L0 只读缓存与 `DiffReplays` |
| `multiagent` · `eval` · `scheduler` | 动态 Actor 内核（`TaskBoard`、`Mailbox`、`Coordinator`、`git worktree`）、评测门禁与纯 Go Cron 调度器 |
| `mcp` · `tool` · `platform` | 统一 MCP 客户端（`stdio` + Streamable HTTP）、纯 `Tool`/`Registry` 契约与跨平台配置/路径辅助 |

完整架构边界与设计约定见 [设计文档](docs/DESIGN.md)。

## 开发与验证

`core` 严格保持零 HTTP 服务端、SSE、CLI 或 GUI 端侧耦合。

```bash
go vet ./...
go test ./... -count=1
```

## 开源协议

[MIT](LICENSE)
