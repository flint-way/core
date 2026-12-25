<div align="center">
  <a href="https://github.com/flint-way/core">
    <img src="docs/hero.svg" alt="Flintway Core Hero Banner" width="100%" />
  </a>

  <p align="center">
    <strong>A zero-coupling, production-grade Go multi-agent kernel — native multi-provider streaming ReAct, pure Go SQLite+FTS5, 4-tier policy firewall, durable cross-process resume, dynamic Actor orchestration, and eval-driven self-evolution.</strong>
  </p>

  <p align="center">
    <a href="https://go.dev/"><img src="https://img.shields.io/badge/Go-1.27+-18181b?style=flat-square&logo=go&logoColor=white" alt="Go 1.27+" /></a>
    <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-f59e0b?style=flat-square" alt="MIT License" /></a>
    <a href="https://github.com/flint-way/core/stargazers"><img src="https://img.shields.io/github/stars/flint-way/core?style=flat-square&color=18181b&labelColor=27272a" alt="GitHub Stars" /></a>
    <a href="https://github.com/flint-way/core/issues"><img src="https://img.shields.io/github/issues/flint-way/core?style=flat-square&color=18181b&labelColor=27272a" alt="GitHub Issues" /></a>
    <img src="https://img.shields.io/badge/Host_Coupling-Zero_(Pure_Go)-10b981?style=flat-square" alt="Zero Host Coupling" />
  </p>

  <p align="center">
    <strong>English</strong> | <a href="README.zh-CN.md">简体中文</a>
  </p>

  <p align="center">
    <a href="#why-flintway-core">Why Flintway Core</a> ·
    <a href="#architecture--execution-flow">Architecture</a> ·
    <a href="#quick-start">Quick Start</a> ·
    <a href="#package-map">Packages</a> ·
    <a href="#roadmap">Roadmap</a>
  </p>
</div>

---

## Flintway Ecosystem

Flintway is cleanly split into four independent repositories with strict unidirectional dependencies — **`core` never imports HTTP, SSE, CLI, or GUI packages**:

| Repository | Role | Repository |
| :--- | :--- | :--- |
| **`flint-way/core`** | Pure Go agent kernel & SDK (**this repo**) | [github.com/flint-way/core](https://github.com/flint-way/core) |
| **`flint-way/cli`** | Standalone terminal REPL & single-shot CLI | [github.com/flint-way/cli](https://github.com/flint-way/cli) |
| **`flint-way/web`** | Sandboxed Web workspace & REST/SSE server | [github.com/flint-way/web](https://github.com/flint-way/web) |
| **`flint-way/app`** | Native Wails v3 desktop application | [github.com/flint-way/app](https://github.com/flint-way/app) |

---

## Why Flintway Core

Most "DIY Go agent frameworks" stop at a 100-line `for` loop. **`flint-way/core`** ships the safety, observability, and recovery primitives required to run autonomous agents in real repositories:

| Capability | Flintway Core | Typical DIY Agent |
| :--- | :--- | :--- |
| **Reasoning & Providers** | Native **OpenAI / Anthropic / Gemini** HTTP/SSE drivers (thinking signature passthrough & JSON Schema structured output), unbounded steps, Doom Loop / `A-B-A-B` breakers, `Run/Model/ToolMiddleware` | Hardcoded 10-step limit & single gateway |
| **Durability & Persistence** | Pure Go **SQLite (`modernc.org/sqlite`, WAL+FTS5)** + in-memory test bundle; Durable `Run` state machine with cross-process `Pause/Resume`, `Milestone` handoffs, and `scheduler` wakeup | Scattered JSON files or ephemeral memory |
| **Context Engineering** | `core/context` layered compiler: byte-stable prefix for Prompt Cache + Tier 1 spill → Tier 2 fold → Tier 3 structured summary | Naive message truncation |
| **Multi-Agent Actors** | Dynamic Actor orchestration (`Coordinator` + SQLite CAS `TaskBoard` + reactive non-polling `Mailbox`), extensible `RoleSpec`, `git worktree` isolation, approval & preempt passthrough | Static flows or single-prompt roleplay |
| **Eval & Self-Evolution** | `core/eval` (Outcome + Trajectory + LLM Judge + CI Gate); `draft → verified → deprecated` experience lifecycle preventing prompt pollution | No regression gate or unverified auto-memory |

---

## Architecture & Execution Flow

### 1. Execution, Policy Firewall & Transactional Commit Flow

```mermaid
flowchart TD
    U["User Input or Prompt"] --> CTX["Context Pipeline (AGENT.md + Skills + Experience + Lazy RAG)"]
    CTX --> LLM["Multi-Model Router & Failover (429 / 5xx Cooldown)"]
    LLM -->|Stream Content| BUS["EventBus (17 Typed Events)"]
    LLM -->|Tool Calls| DISP["Tool Dispatcher + L0 Read Cache"]
    DISP --> POL{"Policy Firewall (L0-L3)"}
    POL -->|"L0_SAFE or Permitted"| EXEC["Tool Execution + recover()"]
    POL -->|"L1/L2 Approval Required"| IH["InteractionHandler (Sync Host Decision)"]
    IH -->|Approved| EXEC
    IH -->|Denied| LLM
    EXEC -->|Dry-Run Enabled| DR["Staged Diff Sandbox"]
    DR --> VER{"CommitStagedVerified (.flintway/verify.json)"}
    VER -->|Pass| CP["Auto Checkpoint + JSONL Trace + Audit"]
    VER -->|Fail| RB["Atomic Rollback + Error Feedback to Model"]
    RB --> LLM
    EXEC -->|Direct Mode| CP
    CP --> LLM
```

### 2. Zero-Coupling Package Dependency Graph

```mermaid
flowchart LR
    T["types (Shared Domain Types)"] --> EV["agent/events"]
    T --> OB["agent/observability"]
    T --> PO["agent/policy"]
    T --> MD["agent/model"]
    T --> SB["sandbox"]
    T --> MM["memory"]
    T --> MA["multiagent"]
    T --> RP["replay"]
    T --> SC["scheduler"]
    T --> TB["tool (Contracts & Registry)"]
    PL["platform"] --> MM
    EV --> AG["agent (Thin Public Facade)"]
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

## Quick Start

```bash
go get github.com/flint-way/core
```

### Example 1: v2 Option Builder + Native Provider + SQLite Store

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
		agent.WithModel("claude-sonnet-4"),
		agent.WithProviders(provider.NewAnthropic(provider.AnthropicConfig{APIKey: "YOUR_KEY"})),
		agent.WithStores(st.Bundle()),
		agent.WithTools(&echoTool{}),
		agent.WithPromptCache(true),
	)
	if err != nil {
		log.Fatal(err)
	}
	defer ag.Close()

	// Subscribe to unified EventBus
	ag.Subscribe(func(ev agent.Event) {
		switch ev.Type {
		case agent.EventContentDelta:
			fmt.Print(ev.Text)
		case agent.EventToolCallStart:
			fmt.Printf("\n[tool] %s\n", ev.ToolName)
		}
	})

	ans, err := ag.Run(context.Background(), "Summarize the packages in this repository.")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("\nFinal:", ans)
}
```

### Example 2: Concurrency-Safe Approval (`InteractionHandler`)

```go
ag.SetInteractionHandler(agent.InteractionFuncs{
	ConfirmTool: func(ctx context.Context, req agent.ToolConfirmRequest) (agent.ConfirmDecision, error) {
		fmt.Printf("[%s] Allow %s? (scope: %s)\n", req.RiskTier, req.ToolName, req.ScopeKey)
		return agent.ConfirmDecision{Allowed: true, RememberSession: false}, nil
	},
})
```

---

## Package Map

<details>
<summary><strong>Click to expand all 12 core packages &amp; key contracts</strong></summary>

| Package | Responsibility |
| :--- | :--- |
| `types` | Acyclic shared domain types (`Message`, `ToolCall`, `Attachment`, `TaskStep`, `TodoItem`, `RunStatus`, `QueuedInput`) |
| `store` / `store/sqlite` / `store/mem` | 10 narrow domain store interfaces, pure Go SQLite (`modernc.org/sqlite` + WAL + FTS5) default, and in-memory test store |
| `provider` | Zero-SDK native OpenAI / Anthropic / Gemini HTTP/SSE drivers (thinking signatures, Prompt Cache, JSON Schema output) |
| `mcp` | Unified MCP client (`stdio` subprocess + `Streamable HTTP (SSE)` with Bearer auth, `404` auto-reconnect, tool refresh) |
| `context` | Layered context compiler (byte-stable prefix caching + Tier 1–3 progressive compaction) |
| `agent` | `agent.New(opts...)`, `Run/Model/ToolMiddleware` chains, `DurableRun` state machine & `Milestone` orchestration |
| `agent/events` | Unified `EventBus` (17 typed events with panic isolation) |
| `agent/observability` | Thread-safe `Metrics` snapshot, redacted trace recorder, and zero-dep OTLP/HTTP exporter |
| `agent/policy` | Four-tier risk control (`L0_SAFE` – `L3_FORBIDDEN`), single-source `IsFSWriteTool`, and rotating audit log |
| `agent/model` | Cross-provider model router, circuit-breaker cooldown failover, `Pricer`, and 3-gate `CostTracker` |
| `sandbox` | Dry-run staging, `.flintway/verify.json` transactional commit/rollback, time-travel checkpoints, and L0 read-only cache |
| `memory` | Session persistence, lazy RAG (`VectorStore` + incremental indexing + TF-IDF), experience store, `SKILL.md`, `AGENT.md` |
| `multiagent` | Dynamic Actor kernel (extensible `RoleSpec`, SQLite CAS `TaskBoard`, reactive `Mailbox`, `Coordinator`, `git worktree`) |
| `eval` | Declarative evaluation harness (Outcome + Trajectory + LLM Judge + CI Gate) & `draft → verified → deprecated` evolution |
| `replay` | Counterfactual trace replay (`DiffReplays`) and policy regression replay |
| `scheduler` | Pure Go cron/interval scheduling primitive (`@every`, 5-field cron, JSON persistence, DurableRun wakeup) |
| `tool` | Pure `Tool`, `MetadataProvider`, and `Registry` contracts (zero concrete business tools) |
| `platform` | Cross-platform `~/.flintway` config dir (`ConfigDir`), path boundary guards, and OS command sandbox helpers |

</details>

---

## Verification

```bash
go vet ./...
go test ./... -count=1
```

## Roadmap

- [x] Unbounded streaming ReAct loop + Doom Loop & `A-B-A-B` circuit breakers
- [x] 4-tier Risk Policy (`L0`–`L3`), `InteractionHandler`, and redacted `audit.jsonl`
- [x] Dry-Run staging + `.flintway/verify.json` atomic rollback
- [x] Time-Travel checkpoints, counterfactual `DiffReplays`, and DAG multi-agent pipelines
- [x] Pure kernel purification (`core/tool/builtin` decoupled; unified multimodal `Attachment`, pluggable `VectorStore`, and `core/scheduler`)
- [x] Master Mode immediate barge-in (`SetMasterMode`, `Preempt`, `SubmitInput`, `EventPreempt`, write-safe cancellation)
- [x] **v2 Phase 1**: `agent.New(opts...)`, 3-layer `Middleware` chains, `core/store/sqlite` (WAL + FTS5) & `core/store/mem`
- [x] **v2 Phase 2**: Native OpenAI / Anthropic / Gemini `core/provider` drivers, cross-provider failover & `core/mcp` Streamable HTTP (SSE)
- [x] **v2 Phase 3**: `core/context` layered compiler (Tier 1–3 compaction), `DurableRun` cross-process resume, `Milestone` & `scheduler` wakeup
- [x] **v2 Phase 4**: Dynamic Actor orchestration (`TaskBoard` CAS + reactive `Mailbox` + extensible `RoleSpec` + approval/preempt passthrough)
- [x] **v2 Phase 5**: `core/eval` harness (Outcome + Trajectory + CI Gate) & `draft → verified → deprecated` controlled self-evolution

## Contributing

Issues and Pull Requests are welcome! Please keep `core` 100% free of HTTP, SSE, CLI, or GUI dependencies and run `go test ./... -count=1` before submitting.

## License

Licensed under the [MIT License](LICENSE).

## Star History

<a href="https://star-history.com/#flint-way/core&Date">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=flint-way/core&type=Date&theme=dark" />
    <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/svg?repos=flint-way/core&type=Date" />
    <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=flint-way/core&type=Date" />
  </picture>
</a>
