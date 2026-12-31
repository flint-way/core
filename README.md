<div align="center">
  <img src="docs/hero.svg" alt="flint-way/core — the agent kernel you can interrupt" width="100%" />

  <h1>Your agent went off track. Now you just… wait?</h1>

  <p><strong>flint-way/core is a Go agent kernel you can interrupt mid-task, trust to actually do things, and shut down without losing work.</strong></p>
  <p>Embed it in your CLI, desktop app, or web service — you own the interface, it owns the runtime.</p>

  <p>
    <strong>English</strong> · <a href="README.zh-CN.md">简体中文</a> · <a href="docs/DESIGN.md">Design doc</a> · <a href="#quick-start">Quick start</a>
  </p>
</div>

---

## If you've built an agent, you've hit these walls

- **It's halfway through, and you realize it's heading the wrong way.** Your options: wait for it to finish, or kill it and burn the tokens and time already spent.
- **You don't dare let it actually do anything.** Write files, run commands, change config… what if it dies halfway through a write, or touches the wrong thing?
- **Close the process, lose the task.** A long job at 80%, the machine restarts, everything starts over.
- **It starts building before it understands.** You said one vague sentence; it confidently built the wrong thing.
- **It never speaks first.** The job finished, the data changed, you should have been told — silence.

Generic frameworks solve "how do I call a model and run tools." The list above is where agent products actually hurt.

**core exists for those five problems.**

## Why core

### 🖐️ Interrupt and redirect, anytime — Master Preemption

Mid-task, one message steers the agent somewhere new: streaming cancels at a safe point, your instruction takes over immediately. And critically, **a write tool in flight is never interrupted** — you never get a half-written file. This is kernel-level preemption semantics, not "cancel and start a new run" glued together.

### 🛡️ Safe to let it act — Risk control + transactional sandbox

Tools are graded L0–L3: safe ones just run, dangerous ones ask you first, forbidden ones are blocked. Writes can be dry-run staged, verified against gates, and atomically rolled back on failure; every step lands in a redacted audit log. Let it work. If it goes wrong, rewind.

### 💾 Survives shutdowns — DurableRun

Run state persists in local SQLite. Pause, kill the process, reboot the machine — resume exactly where it left off, with milestones for stage handoffs. Stop babysitting your terminal.

### 🧠 Your data stays home — Local memory

Sessions, an experience library, and RAG all run on-device: pure-Go SQLite + FTS5, zero CGO, no external service. It gets to know you over time, and that memory belongs to you alone.

### ❓ Ask first, then build — Interview persona

In unfamiliar territory, users don't know what needs deciding. core breaks a vague request into decision points, then asks one question at a time (with options, in plain language), and finishes with a concrete implementation plan. Nothing gets built until you approve the plan. Beginners get unfamiliar things right.

### 📣 It reaches out first — Proactive wake-up

Schedules, events, webhooks, and finished background jobs can wake an agent run; results pass a disturbance gate (dedupe, quiet hours, rate limits) before delivery. Your agent stops being a passive responder and starts being a partner that keeps track.

### 🔁 Replay before you ship — eval / replay

Declarative evals with CI gates hold the quality line; past runs can be replayed counterfactually and diffed. Validate a new policy against history instead of vibes.

Plus **Actor multi-agent coordination** (TaskBoard + Mailbox, git-worktree isolation for sub-agents) and **stable-prefix context engineering** (byte-stable prompts that hit the prompt cache, tiered compression for long histories) — capabilities frameworks don't have equivalents for, grown from our own scars.

## Compared with the other two paths

| | Build it all yourself | Generic framework only | **flint-way/core** |
| :--- | :--- | :--- | :--- |
| Model protocols / MCP / tool calling | Your bugs to find | ✅ Provided | ✅ Self-built thin adapters; optional [Eino](https://github.com/cloudwego/eino) bridge (`-tags eino`) |
| Native OpenAI / Anthropic / Gemini | Three drivers to maintain | Depends | ✅ All three native: signature round-trip, prompt cache, structured output |
| Interrupt & redirect mid-task | Design preemption yourself | Mostly cancel-and-restart | ✅ Kernel-level, writes never interrupted |
| Risk approval + sandbox rollback | Build it | Rarely there | ✅ L0–L3 + dry-run + atomic rollback |
| Resume across processes | Build it | Partial checkpoints | ✅ DurableRun + local SQLite |
| Local memory | Build it | Usually an external service | ✅ SQLite + FTS5, zero CGO |
| Interview → implementation plan | Build it | Not a thing | ✅ `interview` package |
| Proactive wake-up & delivery | Build it | Not a thing | ✅ `proactive` package |
| Where your time goes | Reinventing wheels | Building the product layer | **Building your product** |

In one line: **the generic layer is self-built and lean, with Eino available as an optional adapter layer (`-tags eino`); the distinctive layer is what we learned the hard way.** The public API uses core's own types — hosts never see framework internals.

## Architecture

<img src="docs/architecture.svg" alt="flint-way/core layered architecture: host layer, distinctive layer, generic layer, outside world" width="100%" />

The layering rule is simple: use the framework where it exists (model protocols, MCP, ReAct orchestration), grow your own where it doesn't (preemption, risk control, durability, memory, proactivity). core runs no HTTP server and binds no UI — approvals, notifications, and option rendering are callbacks to the host, so one kernel serves CLI, desktop, and web.

## Quick start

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

	ans, err := ag.Run(context.Background(), "Use the echo tool to return hello unchanged.")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(ans)
}
```

Swap in `provider.NewAnthropic(...)` / `provider.NewGemini(...)` for the other two — all native protocols, all three via built-in thin HTTP adapters — zero vendor SDKs, so adding a model from any of the three protocols costs no SDK bloat. Or skip providers entirely and point `agent.WithEndpoint(baseURL, apiKey)` at any OpenAI-compatible gateway.

Dangerous actions ask you first — approval is just a callback:

```go
ag.SetInteractionHandler(agent.InteractionFuncs{
	OnConfirmTool: func(ctx context.Context, call agent.ToolCall) (bool, string) {
		fmt.Printf("Allow %s to run?\n", call.Function.Name)
		return true, ""
	},
})
```

## Who it's for — and who it isn't

**For you, if:**

- You're building a Go CLI / desktop / local-first agent product and want the kernel embedded in your program;
- Your agent does real work (writes files, runs commands) and you need risk control and rollback as a safety net;
- Your users are beginners who need the agent to clarify requirements and propose a plan before executing;
- You want memory on-device instead of wiring up another external service.

**Not for you, if:**

- You just need a thin wrapper over a model API — the official SDK is lighter;
- You want a hosted SaaS platform — core is a library, not a platform;
- Your stack isn't Go — core is imported as a Go library; there's no sidecar mode.

## Feature details

### Master-mode preemption

`SetMasterMode`, `Preempt`, and `SubmitInput` inject new input into a running agent; streaming cancels at safe points and write tools are never interrupted mid-flight. With `-tags eino`, the same semantics also map onto Eino `adk.TurnLoop`'s native `WithPreempt` (`agent.NewEinoTurnLoop`), and approvals/preemption cascade to sub-agents.

### Risk control & transactional sandbox

Tools graded `L0_SAFE`–`L3_FORBIDDEN`; threshold hits confirm synchronously via `InteractionHandler`; audit goes to a redacted, rotating `audit.jsonl`. Writes can be dry-run staged, `.flintway/verify.json` defines verification gates, failures roll back atomically, and checkpoints restore any historical state.

### DurableRun

The run state machine persists to SQLite; `Pause` / `Resume` continue precisely after restarts, `Milestone` marks stage handoffs, and `scheduler` provides timed wake-ups.

### Local memory & context engineering

Pure-Go SQLite (modernc, WAL + FTS5), no CGO. The experience library has a `draft → verified → deprecated` lifecycle, with lazy RAG and `SKILL.md` / `AGENT.md` support. The stable-prefix compiler keeps system prompts and tool definitions byte-stable for prompt-cache hits; long histories compress in tiers.

### Multi-agent coordination

`multiagent` provides dynamic Actors: `Coordinator` + SQLite-CAS `TaskBoard` + reactive `Mailbox` + `RoleSpec`, with git-worktree isolation for sub-agents. With `-tags eino`, Eino `ChatModelAgent` / AgentTool delegation is also available (`agent.NewEinoChatModelAgent`).

### eval & replay

Declarative evals with Outcome / Trajectory / LLM Judge and CI gates; `replay` runs counterfactual replays with `DiffReplays` comparison.

### Proactive wake-up (`proactive`)

Four trigger types (cron, events, webhooks, background-job completion) wake an agent run with memory and goal context; results pass the disturbance gate (empty filtering, dedupe, quiet hours, minimum interval, rate caps) and are delivered via callback. core couples to no notification channel.

### Interview persona (`interview`)

The model decomposes decision points, then asks one question at a time: 2–5 options plus free-form input, plain-language explanations, importance ordering, question budget, and a "just do it" escape hatch. It ends with a structured brief and an implementation plan (steps, scope, trade-offs, acceptance criteria); execution starts only after approval. Sessions persist and resume; briefs can be saved to memory.

## Packages

| Package | Responsibility |
| :--- | :--- |
| `agent` | Runtime shell: run loop, preemption queue, budgets & circuit breakers, DurableRun, middleware, optional Eino bridge (`-tags eino`) |
| `events` · `observability` · `policy` · `model` | Event bus, metrics & traces, L0–L3 audit, multi-model failover & cost accounting |
| `provider` | OpenAI / Anthropic / Gemini thin HTTP adapters (zero vendor SDKs; shared transport, per-vendor protocol sealed in one file each), unified streaming & error taxonomy |
| `tool` | Tool contract & registry, bidirectional Eino `InvokableTool` adaptation (optional, `-tags eino`) |
| `mcp` | MCP client: stdio + Streamable HTTP, discovery & calls |
| `multiagent` | Actor coordination: Coordinator, TaskBoard, Mailbox, RoleSpec, worktree isolation |
| `context` · `memory` | Stable-prefix compilation & compression, sessions & experience library, RAG, SKILL.md / AGENT.md |
| `store` · `store/sqlite` · `store/mem` | Storage interfaces, pure-Go SQLite implementation, in-memory implementation |
| `sandbox` · `replay` | Dry-run staging, verification gates & atomic rollback, checkpoints, counterfactual replay |
| `eval` · `scheduler` | Eval gates, cron scheduling |
| `proactive` | Proactive wake-up: triggers, disturbance gate, delivery callback |
| `interview` | Interview persona: decision decomposition, questioning, brief & implementation plan |
| `types` · `platform` | Shared domain types, cross-platform paths & config helpers |

## Design trade-offs

- **A library, zero host coupling.** The host wires up its own interaction layer; in return one kernel serves CLI, desktop, and web.
- **Framework for the generic, hand-grown for the distinctive.** The three vendor protocols are thin hand-written HTTP adapters instead of official SDKs: a little protocol upkeep in exchange for a dependency graph with no AWS/Google-auth/gRPC trees and a web wasm that stays lean.
- **Stable public API first.** Internals can change; host-facing types and signatures stay put, and Eino types don't leak into the main API surface.
- **Pure Go, no CGO.** Simple cross-compilation and distribution; a few dependencies fall back to stdlib implementations on newer Go, with no functional loss.
- **Permissive licensing.** core is MIT; dependencies are MIT / Apache / BSD.

## Development

```bash
go vet ./...
go test ./... -count=1
```

See the [design doc](docs/DESIGN.md) for architecture boundaries and conventions.

## License

[MIT](LICENSE)
