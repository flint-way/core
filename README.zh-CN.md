<div align="center">
  <img src="docs/hero.svg" alt="flint-way/core — 可以随时打断的 Agent 内核" width="100%" />

  <h1>Agent 跑偏了，你只能干等它跑完？</h1>

  <p><strong>flint-way/core 是一个可以随时插话改向、敢让它动手、关机也不丢任务的 Go Agent 内核。</strong></p>
  <p>嵌进你的 CLI、桌面端或 Web 服务——界面归你，内核归它。</p>

  <p>
    <a href="README.md">English</a> · <strong>简体中文</strong> · <a href="docs/DESIGN.md">设计文档</a> · <a href="#快速开始">快速开始</a>
  </p>
</div>

---

## 做过 Agent 的人都踩过这些坑

- **它跑一半，你发现方向错了。** 只能等它跑完，或者杀掉重来——已经花掉的 token 和时间一起作废。
- **你不敢让它真正动手。** 写文件、跑命令、改配置……万一写一半崩了、改错了地方，谁来收拾？
- **进程一关，任务全丢。** 长任务跑到 80% 电脑重启，一切从头再来。
- **需求还没想清，它已经开干了。** 你只说了一句模糊的话，它自信地做了一个你不要的东西。
- **它永远在等你开口。** 任务完成了、数据变了、该提醒你了——它一声不吭。

通用框架解决的是「怎么调模型、怎么调工具」。上面这些，才是把 Agent 做成产品时真正疼的地方。

**core 就是为这五件事生的。**

## 为什么选 core

### 🖐️ 随时插话改向 —— 主人模式抢占

长任务执行中途，你一句话就能让它改向：流式生成在安全点取消，新指令立刻接管。更关键的是，**写工具执行中不会被打断**——不会留给你一个写了一半的文件。这是内核级的抢占语义，不是「取消 + 重开一个 run」的拼装。

### 🛡️ 敢让它动手 —— 四级风控 + 事务沙箱

工具按 L0–L3 分级：安全的直接跑，危险的先问你，禁区直接拦。写操作可以先 Dry-Run 预演，验证门禁不过就原子回滚；每一步都有脱敏审计日志。放手让它干，出了事能退回去。

### 💾 关机也不丢 —— DurableRun

Run 状态持久化在本地 SQLite 里。暂停、关进程、重启机器，回来精确续跑，阶段交接有 Milestone。你不用再守着终端等它跑完。

### 🧠 数据不出本机 —— 本地记忆

会话、经验库、RAG 全部在本机完成：纯 Go SQLite + FTS5，零 CGO，不依赖任何外部服务。它越用越懂你，而这些记忆只属于你。

### ❓ 先问清，再开干 —— 反问式人格

面对不熟悉的领域，用户往往不知道该决定什么。core 会先把模糊需求拆解成待定决策点，再一次一个问题逐个追问（带选项、术语说人话），问完输出一份具体的实施计划，你点头它才执行。新手也能把没接触过的事做对。

### 📣 它会主动找你 —— 主动唤醒

定时、事件、webhook、后台任务完成，都能唤醒一次 Agent 运行；结果经过打扰门控（去重、免打扰时段、频率上限）再投递给你。Agent 不再是被动应答的工具，而是会惦记事的搭档。

### 🔁 改策略先回放 —— eval / replay

声明式评测 + CI 门禁守住质量底线；历史运行可以反事实重放对比。新策略先回放验证，再上线，不靠感觉。

外加 **Actor 多 Agent 协同**（TaskBoard + Mailbox，子 Agent 可用 git worktree 隔离）和**稳定前缀上下文工程**（字节级稳定命中 Prompt Cache，长历史渐进压缩）——这些都是框架没有等价物、我们自己长出来的能力。

## 和另外两条路比一比

| | 从零自己写 | 只用通用框架 | **flint-way/core** |
| :--- | :--- | :--- | :--- |
| 模型协议 / MCP / 工具调用 | 自己踩坑 | ✅ 框架提供 | ✅ 自研薄适配层；[Eino](https://github.com/cloudwego/eino) 为可选适配层（`-tags eino`） |
| OpenAI / Anthropic / Gemini 原生协议 | 三套驱动自己维护 | 视框架而定 | ✅ 三家原生，签名回传、Prompt Cache、结构化输出 |
| 中途插话改向 | 自己设计抢占语义 | 多为取消重开 | ✅ 内核级抢占，写工具不中断 |
| 风控审批 + 沙箱回滚 | 自己造 | 基本没有 | ✅ L0–L3 + Dry-Run + 原子回滚 |
| 跨进程续跑 | 自己造 | 部分有 checkpoint | ✅ DurableRun + 本地 SQLite |
| 本地记忆 | 自己造 | 通常外接服务 | ✅ SQLite + FTS5，零 CGO |
| 反问摸底 + 实施计划 | 自己造 | 没有 | ✅ interview 包 |
| 主动唤醒与投递 | 自己造 | 没有 | ✅ proactive 包 |
| 你的精力花在哪 | 造轮子 | 补产品层 | **做你的产品** |

一句话：**通用层自研精简，Eino 作为可选适配层（`-tags eino`），特色层是我们自己踩坑踩出来的。** 对外 API 是 core 自有类型，宿主不需要感知框架细节。

## 架构

<img src="docs/architecture.zh-CN.svg" alt="flint-way/core 分层架构：宿主层、特色层、通用层、外部世界" width="100%" />

分层原则很简单：能用框架的用框架（模型协议、MCP、ReAct 编排），框架没有的自己长（抢占、风控、持久化、记忆、主动性）。core 不起 HTTP 服务、不绑 UI——审批、通知、选项渲染都以回调交给宿主，所以同一内核能复用于 CLI、桌面和 Web。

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
	"os"

	"github.com/flint-way/core/agent"
	"github.com/flint-way/core/provider"
	"github.com/flint-way/core/store/sqlite"
	"github.com/flint-way/core/tool"
)

type echoTool struct{}

func (e *echoTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{Name: "echo", Description: "Echo the input back"}
}
func (e *echoTool) Execute(_ context.Context, arg string) (string, error) { return arg, nil }

func main() {
	st, err := sqlite.Open("./flintway.db")
	if err != nil {
		log.Fatal(err)
	}

	ag, err := agent.New(
		agent.WithModel("gpt-5"),
		agent.WithProviders(provider.NewOpenAI(provider.OpenAIConfig{
			APIKey: os.Getenv("OPENAI_API_KEY"),
		})),
		agent.WithStores(st.Bundle()),
		agent.WithTools(&echoTool{}),
	)
	if err != nil {
		log.Fatal(err)
	}
	defer ag.Close()

	ans, err := ag.Run(context.Background(), "用 echo 工具把 hello 原样返回。")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(ans)
}
```

换 Anthropic / Gemini 只需换成 `provider.NewAnthropic(...)` / `provider.NewGemini(...)`；三家都是原生协议，且全部走自研薄 HTTP 适配层——零厂商 SDK，添加任意一家协议的模型都不背 SDK 体积。也可以不注册 provider，用 `agent.WithEndpoint(baseURL, apiKey)` 接任何 OpenAI 兼容网关。

危险操作先问你——审批就是一个回调：

```go
ag.SetInteractionHandler(agent.InteractionFuncs{
	OnConfirmTool: func(ctx context.Context, call agent.ToolCall) (bool, string) {
		fmt.Printf("是否允许执行 %s？\n", call.Function.Name)
		return true, ""
	},
})
```

## 适合谁，不适合谁

**适合你，如果：**

- 你在用 Go 做 CLI / 桌面 / 本地优先的 Agent 产品，想把内核嵌进自己的程序；
- 你的 Agent 要真正动手干活（写文件、跑命令），你需要风控和回滚兜底；
- 你的用户是新手，需要 Agent 先问清需求、给出计划再执行；
- 你在意数据留在本机，不想为记忆再接一套外部服务。

**不适合你，如果：**

- 你只需要一个调模型 API 的薄封装——直接用官方 SDK 更轻；
- 你想要开箱即用的 SaaS 平台或托管服务——core 是库，不是平台；
- 你的栈不在 Go 里——core 以 Go 库形态被 import，没有边车进程模式。

## 特性详解

### 主人模式实时抢占

`SetMasterMode`、`Preempt`、`SubmitInput` 把新输入注入运行中的 Agent，流式生成在安全点取消，写工具执行中不中断。加 `-tags eino` 时抢占驱动也可映射到 Eino `adk.TurnLoop` 的原生 `WithPreempt`（`agent.NewEinoTurnLoop`），两种驱动语义对齐，审批与抢占可级联到子 Agent。

### 四级风控与事务沙箱

工具按 `L0_SAFE`–`L3_FORBIDDEN` 分级，命中阈值经 `InteractionHandler` 同步确认；审计写入脱敏轮转的 `audit.jsonl`。写操作可 Dry-Run 暂存预演，`.flintway/verify.json` 定义验证门禁，失败原子回滚，检查点可回退到任意历史状态。

### DurableRun 跨进程续跑

Run 状态机持久化到 SQLite，进程重启后 `Pause` / `Resume` 精确续跑，`Milestone` 做阶段交接，`scheduler` 提供定时唤醒。

### 本地记忆与上下文工程

纯 Go SQLite（modernc，WAL + FTS5），无 CGO。经验库有 `draft → verified → deprecated` 生命周期，支持懒加载 RAG、`SKILL.md` / `AGENT.md`。稳定前缀编译器保证系统提示与工具定义字节级稳定以命中 Prompt Cache，历史过长时 Tier 1–3 渐进压缩。

### 多 Agent 协同

`multiagent` 提供动态 Actor：`Coordinator` + SQLite CAS `TaskBoard` + 响应式 `Mailbox` + `RoleSpec`，子 Agent 可用 git worktree 隔离。加 `-tags eino` 时编排也可直接用 Eino `ChatModelAgent` / AgentTool 委派（`agent.NewEinoChatModelAgent`）。

### eval 与 replay

声明式评测支持 Outcome / Trajectory / LLM Judge 与 CI 门禁；`replay` 做反事实重放并 `DiffReplays` 对比。

### 主动唤醒（proactive）

四类触发源（cron、事件、webhook、后台任务完成）唤醒 Agent run，可带记忆与目标上下文；结果经打扰门控（空结果过滤、去重、免打扰时段、最小间隔、频率上限）后通过投递回调交给宿主。core 不耦合通知渠道。

### 反问式需求摸底（interview）

模型先拆解决策点，再一次一个问题追问：每题 2–5 个选项并允许自由补充，术语通俗解释，按重要性排序并控制数量，随时可「直接做」跳过。问完汇总结构化需求单并生成实施计划（步骤、范围、取舍、验收方式），确认后才执行；会话可持久化续问，需求单可沉淀到记忆。

## 包结构

| 包 | 职责 |
| :--- | :--- |
| `agent` | 运行时外壳：Run 循环、抢占队列、预算与熔断、DurableRun、中间件链、可选 Eino 桥接（`-tags eino`） |
| `events` · `observability` · `policy` · `model` | 事件总线、指标与轨迹、L0–L3 风控审计、多模型故障转移与成本统计 |
| `provider` | OpenAI / Anthropic / Gemini 自研薄 HTTP 适配层（零厂商 SDK；共享传输层，每家协议封在一个文件里），统一流式事件与错误分类 |
| `tool` | 工具契约与注册表，及与 Eino `InvokableTool` 的双向适配（可选，`-tags eino`） |
| `mcp` | MCP 客户端：stdio + Streamable HTTP，工具发现与调用 |
| `multiagent` | Actor 协同：Coordinator、TaskBoard、Mailbox、RoleSpec、worktree 隔离 |
| `context` · `memory` | 稳定前缀编译与压缩、会话与经验库、RAG、SKILL.md / AGENT.md |
| `store` · `store/sqlite` · `store/mem` | 领域存储接口、纯 Go SQLite 实现、内存实现 |
| `sandbox` · `replay` | Dry-Run 暂存、验证门禁与原子回滚、检查点、反事实重放 |
| `eval` · `scheduler` | 评测门禁、Cron 调度 |
| `proactive` | 主动唤醒：触发源、打扰门控、投递回调 |
| `interview` | 反问式需求摸底：决策点拆解、追问、需求单与实施计划 |
| `types` · `platform` | 共享领域类型、跨平台路径与配置辅助 |

## 设计取舍

- **库形态，零端侧耦合。** 代价是宿主自己接一层交互，收益是同一内核复用于 CLI、桌面与 Web。
- **通用层用框架，特色层自研。** 三家厂商协议不用官方 SDK，而是自研薄 HTTP 适配层：多一点协议维护，换来依赖图里没有 AWS/Google auth/gRPC 依赖树，web wasm 也保持轻量。
- **对外 API 稳定优先。** 内部实现可换，宿主面对的类型与签名尽量不变，Eino 类型不泄漏到主 API 面。
- **纯 Go，无 CGO。** 交叉编译与分发简单；个别依赖在新版 Go 上自动回退标准库实现，功能不受影响。
- **许可证宽松。** core 为 MIT，依赖均为 MIT / Apache / BSD。

## 开发

```bash
go vet ./...
go test ./... -count=1
```

完整架构边界与设计约定见[设计文档](docs/DESIGN.md)。

## 许可证

[MIT](LICENSE)
