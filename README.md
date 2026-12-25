<p align="center">
  <img src="docs/brand.svg" width="64" height="64" alt="Flintway Logo" />
</p>

<h1 align="center">Flintway Core</h1>

<p align="center">
  <strong>Zero-coupling Go multi-agent kernel — ReAct loop, risk policy, transactional dry-run, time-travel checkpoints, trace replay & DAG multi-agent orchestration.</strong>
</p>

---

## Flintway Ecosystem

| Repository | Role | Link |
| :--- | :--- | :--- |
| **`flint-way/core`** | Pure Go agent kernel & SDK (this repo) | [github.com/flint-way/core](https://github.com/flint-way/core) |
| **`flint-way/cli`** | Standalone terminal REPL & single-shot CLI | [github.com/flint-way/cli](https://github.com/flint-way/cli) |
| **`flint-way/web`** | Sandboxed Web workspace & REST/SSE server | [github.com/flint-way/web](https://github.com/flint-way/web) |
| **`flint-way/app`** | Native Wails v3 desktop application | [github.com/flint-way/app](https://github.com/flint-way/app) |

---

## Why `flint-way/core`

- **Zero Host Coupling**: No HTTP, SSE, CLI, or GUI dependencies. Exposes pure Go APIs, structured outputs, a panic-isolated `EventBus` (17 event types), and a concurrency-safe `InteractionHandler`.
- **Resilient ReAct Engine**: OpenAI-compatible streaming loop with unbounded steps by default (`MAX_STEP=0`), Doom Loop & A-B-A-B alternation circuit breakers, soft-landing summaries, per-tool `recover()`, and multi-model cooldown failover (`429` / `5xx` / `402` / `404`).
- **Four-Tier Risk Policy & Audit**: `L0_SAFE` → `L3_FORBIDDEN` tiers, `readonly` / `ask` / `fast` / `auto` modes (`L2` still requires explicit approval even in `auto`), and `***MASKED***` rotating `audit.jsonl`.
- **Transactional Dry-Run & Verification**: Stage writes in dry-run mode, inspect diffs, and commit via `CommitStagedVerified` with `.flintway/verify.json` — automatically rolling back all files on verification failure.
- **Time-Travel & Counterfactual Replay**: Auto checkpoints per turn, branchable sessions, checkpoint diffs, JSONL trace replay (`DiffReplays`), and isolated `git worktree` execution.
- **Multi-Agent & Memory**: `researcher` / `coder` / `reviewer` / `auditor` role specs, Kahn-checked DAG `run_pipeline`, dual-scope experience store, 3-level progressive `SKILL.md`, lazy RAG (Embedding ↔ TF-IDF fallback), stdio MCP, and 7-stage `hooks.json`.

---

## Installation

```bash
go get github.com/flint-way/core
```

## Quick Start

```go
package main

import (
	"context"
	"fmt"

	"github.com/flint-way/core/agent"
	"github.com/flint-way/core/tool/builtin"
)

func main() {
	ag := agent.NewAgent()
	defer ag.Close()

	sb := builtin.NewFileSandbox(".")
	_ = ag.Register(&builtin.ListDir{FileSandbox: sb})
	_ = ag.Register(&builtin.ReadFile{FileSandbox: sb})

	ag.Subscribe(func(ev agent.Event) {
		if ev.Type == agent.EventContentDelta {
			fmt.Print(ev.Text)
		}
	})

	ans, err := ag.Run(context.Background(), "Summarize the directory structure.")
	fmt.Println("\nDone:", ans, err)
}
```

## Package Map

| Package | Responsibility |
| :--- | :--- |
| `types` | Acyclic shared domain types (`Message`, `ToolCall`, `Attachment`, `TaskStep`, `TodoItem`, `RunStatus`) |
| `agent` | Thin `Agent` facade, ReAct `loop.go` / `lifecycle.go`, `exec.go`, `InteractionHandler`, MCP, Hooks, context pipeline |
| `agent/events` | Unified `EventBus` (17 event types with panic isolation) |
| `agent/observability` | Thread-safe metrics snapshot (cache hit rate, per-model USD cost) & redacted JSONL trace recorder |
| `agent/policy` | Four-tier risk control (`L0_SAFE` – `L3_FORBIDDEN`) & redacted rotating `audit.jsonl` |
| `agent/model` | Multi-model router, circuit-breaker failover, `Pricer` & 3-gate `CostTracker` |
| `sandbox` | Dry-run staging, `.flintway/verify.json` transactional commit/rollback, checkpoints, L0 read-only cache |
| `memory` | Session persistence, lazy RAG (Embedding ↔ TF-IDF), experience store, `SKILL.md`, `AGENT.md` |
| `multiagent` | Role specs, Kahn-checked DAG pipeline, `git worktree` isolation |
| `replay` | Counterfactual trace replay (`DiffReplays`) & policy regression replay |
| `tool` / `tool/builtin` | Tool `Registry`, `MetadataProvider`, file sandbox, code search, git, HTTP SSRF guard, command runner |
| `platform` | Cross-platform `~/.flintway` config dir (`ConfigDir`), path & OS sandbox helpers |

## Verification

```bash
go vet ./...
go test ./... -count=1
```