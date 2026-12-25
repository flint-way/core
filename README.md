# Flintway Core (`github.com/flint-way/core`)

Zero-coupling Go multi-agent kernel powering Flintway. Exposes pure Go APIs, structured results, `EventBus`, and `InteractionHandler` without any dependency on HTTP, SSE, CLI, or GUI layers.

## Install

```bash
go get github.com/flint-way/core
```

## Packages

| Package | Purpose |
| :--- | :--- |
| `types` | Acyclic shared domain types (`Message`, `ToolCall`, `Attachment`, `TaskStep`, `TodoItem`, `RunStatus`) |
| `agent` | ReAct execution loop (`loop.go`, `lifecycle.go`, `exec.go`), `InteractionHandler`, MCP, Hooks, context pipeline |
| `agent/events` | Unified `EventBus` (17 event types with panic isolation) |
| `agent/observability` | Thread-safe metrics snapshot & redacted JSONL trace recorder |
| `agent/policy` | Four-tier risk control (`L0_SAFE` – `L3_FORBIDDEN`) & redacted `audit.jsonl` |
| `agent/model` | Multi-model router, circuit-breaker failover, pricing & cost gates |
| `sandbox` | Dry-run staging, `.flintway/verify.json` transactional commit/rollback, checkpoints, L0 cache |
| `memory` | Session persistence, lazy RAG (Embedding / TF-IDF), experience store, `SKILL.md`, `AGENT.md` |
| `multiagent` | Role specs, Kahn-checked DAG pipeline, `git worktree` isolation |
| `replay` | Counterfactual trace replay (`DiffReplays`) & policy regression replay |
| `tool` / `tool/builtin` | Tool registry, metadata, file sandbox, code search, git, HTTP SSRF guard, command runner |
| `platform` | Cross-platform path & OS command sandbox helpers |

## Test

```bash
go vet ./...
go test ./... -count=1
```
