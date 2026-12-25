<div align="center">
  <img src="docs/hero.svg" alt="flintway core" width="100%" />

  <p>
    <strong>A zero-coupling Go multi-agent kernel — native multi-provider streaming ReAct, pure-Go SQLite+FTS5, 4-tier policy firewall, durable runs, and dynamic Actor orchestration.</strong>
  </p>

  <p>
    <strong>English</strong> · <a href="README.zh-CN.md">简体中文</a> · <a href="docs/DESIGN.md">Design</a>
  </p>
</div>

## Quick Start

Requires Go 1.27+.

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

	ans, err := ag.Run(context.Background(), "Summarize the packages in this repository.")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("\nFinal:", ans)
}
```

Wire synchronous host approvals via `InteractionHandler`:

```go
ag.SetInteractionHandler(agent.InteractionFuncs{
	ConfirmTool: func(ctx context.Context, req agent.ToolConfirmRequest) (agent.ConfirmDecision, error) {
		fmt.Printf("[%s] Allow %s? (scope: %s)\n", req.RiskTier, req.ToolName, req.ScopeKey)
		return agent.ConfirmDecision{Allowed: true}, nil
	},
})
```

## Capabilities

| Capability | Details |
| :--- | :--- |
| **Multi-Provider ReAct Engine** | Native HTTP/SSE drivers for OpenAI, Anthropic, and Gemini (thinking signature passthrough, Prompt Cache, JSON Schema output), unbounded steps, Doom Loop / `A-B-A-B` breakers, and `Run`/`Model`/`Tool` middleware chains. |
| **Master Mode Preemption** | Mid-run barge-in primitives (`SetMasterMode`, `Preempt`, `SubmitInput`, `EventPreempt`) with write-safe cancellation so hosts can redirect active runs without corrupting files. |
| **Policy & Transactional Sandbox** | 4-tier risk firewall (`L0_SAFE`–`L3_FORBIDDEN`), synchronous `InteractionHandler` approvals, redacted `audit.jsonl`, Dry-Run staging with `.flintway/verify.json` atomic rollback, and time-travel checkpoints. |
| **Pure-Go Persistence & Durable Runs** | Pure-Go SQLite (`modernc.org/sqlite`, WAL + FTS5) and in-memory test bundle; durable `Run` state machine with cross-process `Pause`/`Resume`, `Milestone` handoffs, and `scheduler` wakeup. |
| **Context Engineering & MCP** | Byte-stable prefix compiler for Prompt Cache with Tier 1–3 progressive compaction, lazy RAG / `SKILL.md` / `AGENT.md`, and unified `stdio` + Streamable HTTP (SSE) MCP client. |
| **Dynamic Actor Multi-Agent** | `Coordinator` + SQLite CAS `TaskBoard` + reactive non-polling `Mailbox`, extensible `RoleSpec`, `git worktree` isolation, and approval/preempt passthrough. |
| **Eval & Self-Evolution** | Declarative `eval` harness (Outcome, Trajectory, LLM Judge, CI Gate), counterfactual `replay` (`DiffReplays`), and `draft → verified → deprecated` experience lifecycle. |

## Packages

| Package | Responsibility |
| :--- | :--- |
| `types` | Acyclic shared domain types (`Message`, `ToolCall`, `Attachment`, `RunStatus`, `QueuedInput`) |
| `agent` | `agent.New(opts...)`, `Run`/`Model`/`ToolMiddleware`, `DurableRun`, and `Milestone` orchestration |
| `agent/events` · `observability` · `policy` · `model` | Typed `EventBus` (17 events), `Metrics`/OTLP/traces, L0–L3 firewall & audit, multi-model failover & `CostTracker` |
| `provider` | Native OpenAI, Anthropic, and Gemini HTTP/SSE drivers |
| `store` · `store/sqlite` · `store/mem` | 10 domain store interfaces, pure-Go SQLite (WAL + FTS5) default, and in-memory test store |
| `context` · `memory` | Layered prefix/compaction compiler, session storage, lazy RAG (`VectorStore` + TF-IDF), experiences, `SKILL.md`, `AGENT.md` |
| `sandbox` · `replay` | Dry-Run staging, `.flintway/verify.json` atomic commit/rollback, checkpoints, L0 read cache, and `DiffReplays` |
| `multiagent` · `eval` · `scheduler` | Dynamic Actor kernel (`TaskBoard`, `Mailbox`, `Coordinator`, `git worktree`), eval harness, and pure-Go cron scheduler |
| `mcp` · `tool` · `platform` | Unified MCP client (`stdio` + Streamable HTTP), pure `Tool`/`Registry` contracts, and cross-platform config/path helpers |

See [Design](docs/DESIGN.md) for architecture boundaries and invariants.

## Development

`core` is strictly free of HTTP server, SSE, CLI, or GUI host dependencies.

```bash
go vet ./...
go test ./... -count=1
```

## License

[MIT](LICENSE)
