<div align="center">
  <a href="https://github.com/flint-way/core">
    <img src="docs/hero.svg" alt="Flintway Core Hero Banner" width="100%" />
  </a>

  <p align="center">
    <strong>A zero-coupling, production-grade Go multi-agent kernel — ReAct loop, 4-tier policy firewall, transactional dry-run rollback, time-travel checkpoints, counterfactual trace replay, and DAG multi-agent orchestration.</strong>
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
| **Reasoning Loop** | OpenAI-compatible streaming ReAct, unbounded steps by default (`MAX_STEP=0`), Doom Loop & `A-B-A-B` alternation circuit breakers, soft-landing summaries (`MaxRunDuration` / `TokenBudget`) | Hardcoded 10-step limit; silent truncation or infinite spin |
| **Resilience** | Independent `recover()` in loop & every tool; L0 read-only backoff retries; multi-model cooldown failover (`429`/`5xx`/`402`/`404`); automatic text fallback when a model rejects images | Single panic crashes the entire session |
| **Policy Firewall** | Four-tier risk control (`L0_SAFE` → `L3_FORBIDDEN`) + 4 permission modes (`readonly` / `ask` / `fast` / `auto`); `L2` still requires explicit human approval in `auto`; `***MASKED***` rotating `audit.jsonl` | `--dangerously-skip-permissions` |
| **Transactional Writes** | Dry-Run staging → diff inspection → `CommitStagedVerified` running project `.flintway/verify.json` (e.g., `go test ./...`), **rolling back all files on failure** and feeding errors back to the model | Manual `git checkout .` after broken edits |
| **Time-Travel** | Automatic per-turn checkpoints, manual snapshots (`auto:before-restore` safety backup), session branching, and checkpoint diffs (messages, turns, tools, tokens) | None |
| **Counterfactual Replay** | Re-run real tasks from JSONL traces with swapped model, prompt, tools, or `git worktree` isolation; `DiffReplays` compares tool divergence, file sets, Δtokens, Δcost, and answer similarity | None |
| **Multi-Agent** | Least-privilege `researcher` / `coder` / `reviewer` / `auditor` roles (no recursive dispatch), `git worktree` branch isolation, and Kahn-checked DAG `run_pipeline` with automatic `review_by` rework | Single prompt pretending to be "three experts" |
| **Memory & Extensions** | Dual-scope JSONL experience store with pre-run recall, 3-level progressive `SKILL.md`, lazy RAG (Embedding ↔ TF-IDF fallback), stdio MCP, and 7-stage `hooks.json` | Dumping a raw `memory.txt` into the system prompt |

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

### Example 1: Minimal Streaming ReAct Agent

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

	// Register any custom or client-provided tool implementing tool.Tool
	_ = ag.Register(&echoTool{})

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
| `agent` | Thin `Agent` facade, ReAct `loop.go` / `lifecycle.go`, `exec.go`, `request.go`, `InteractionHandler`, MCP, Hooks, context pipeline |
| `agent/events` | Unified `EventBus` (17 typed events with panic isolation) |
| `agent/observability` | Thread-safe `Metrics` snapshot (Prompt Cache hit rate, per-model USD accounting) & redacted JSONL trace recorder |
| `agent/policy` | Four-tier risk control (`L0_SAFE` – `L3_FORBIDDEN`), single-source `IsFSWriteTool`, and `***MASKED***` rotating `audit.jsonl` |
| `agent/model` | Multi-model router, circuit-breaker cooldown failover, `Pricer`, and 3-gate `CostTracker` (soft / hard / per-run) |
| `sandbox` | Dry-run staging, `.flintway/verify.json` transactional commit/rollback, time-travel checkpoints, and L0 read-only cache |
| `memory` | Session persistence, lazy RAG (`VectorStore` + incremental indexing + TF-IDF), experience store, `SKILL.md`, `AGENT.md` |
| `multiagent` | Role specs (`researcher`, `coder`, `reviewer`, `auditor`), Kahn-checked DAG `run_pipeline`, `git worktree` isolation |
| `replay` | Counterfactual trace replay (`DiffReplays`) and policy regression replay |
| `scheduler` | Pure Go cron/interval scheduling primitive (`@every`, 5-field cron, JSON persistence, panic isolation) |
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
- [x] OpenTelemetry OTLP/HTTP trace & reasoning exporter (`observability.OTLPExporter`, `Agent.EnableOTLP`, `gen_ai.reasoning` spans)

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
