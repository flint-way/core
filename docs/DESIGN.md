# `flint-way/core` 功能设计与演进规划

## 1. 仓库定位

**`flint-way/core`** 是 Flintway 四仓体系的**纯引擎原语基座**。它只负责提供可上生产的智能体运行时能力，**严禁包含任何 HTTP、SSE、CLI、GUI 依赖**，也不绑定特定端的业务工具偏好。

---

## 2. 核心原语清单（Retained Primitives）

| 模块 | 职责 | 状态 |
| :--- | :--- | :--- |
| `types/` | 无环共享基础类型（`Message`、`ToolCall`、`Attachment`、`TaskStep`、`TodoItem`、`RunStatus`） | 已就绪 |
| `agent/` | 流式 ReAct 循环（`loop.go`）、Doom Loop / `A-B-A-B` 熔断、软着陆、`InteractionHandler`、stdio MCP、7 阶段 Hooks | 已就绪 |
| `agent/events/` | 统一事件总线 `EventBus`（17 种事件类型，panic 隔离） | 已就绪 |
| `agent/observability/` | 线程安全 `Metrics` 快照（缓存命中率、按模型美元分账）与脱敏 JSONL 轨迹 | 已就绪 |
| `agent/policy/` | 四级风险策略（`L0_SAFE` – `L3_FORBIDDEN`）与 `***MASKED***` 轮转 `audit.jsonl` | 已就绪 |
| `agent/model/` | 多模型路由器、熔断冷却故障转移、`Pricer` & 三闸门 `CostTracker` | 已就绪 |
| `sandbox/` | Dry-Run 暂存沙箱、`.flintway/verify.json` 事务回滚、时间旅行检查点与分叉 | 已就绪 |
| `memory/` | 双作用域 JSONL 经验库、三级渐进 `SKILL.md`、懒加载 RAG、分层 `AGENT.md` | 已就绪 |
| `multiagent/` | 最小权限专家角色规范、Kahn 环检测 DAG `run_pipeline`、`git worktree` 隔离 | 已就绪 |
| `replay/` | JSONL 轨迹反事实回放（`DiffReplays`）与策略回归回放 | 已就绪 |
| `tool/` | `Tool`、`MetadataProvider` 与 `Registry` 纯契约 | 已就绪 |

---

## 3. 架构减法与纯化（已完成）

原 `core/tool/builtin/` 中的具体业务工具（文件沙箱、Git、Shell、系统信息、HTTP、搜索）已从 `core` 彻底移除（历史版本保留于 Git 记录），`core` 仅保留 `tool.Tool`、`tool.MetadataProvider` 与 `tool.Registry` 纯契约，真正做到零业务偏见。

---

## 4. 路线图（Roadmap）

- **P0（已完成）**：
  - [x] 移除 `core/tool/builtin`，彻底纯化 `core` 为零业务工具内核。
  - [x] 统一多模态附件协议（`types.Attachment` 新增 `Kind`/`URL`/`Text`/`SizeBytes`/`Metadata`）。
- **P1（已完成核心原语）**：
  - [x] `memory.VectorStore` 可插拔向量存储接口 + `AddDocument` / `RemoveSource` 增量 RAG 索引。
  - [x] 新增 `core/scheduler` 纯 Go 轻量 Cron/间隔调度原语与 `EventSchedule` 事件。
  - [x] 新增主人模式立即抢占打断原语（`SetMasterMode`、`Preempt`、`SubmitInput`、`EventPreempt`，支持半截回复丢弃、过期队列清理与写操作原子保护）。
- **P2（已完成）**：
  - [x] 为 `agent/observability` 实现零依赖 OpenTelemetry OTLP/HTTP JSON 轨迹与推理过程导出桥（支持 `gen_ai.reasoning`、`gen_ai.chat`、`tool.*` 与 `flintway.run` 父子 Span 树及 `OTEL_EXPORTER_OTLP_*` 环境变量）。
