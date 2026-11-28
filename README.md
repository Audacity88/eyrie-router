# Eyrie

**A local-first control plane that routes AI work to the right model, agent, or coding harness, and keeps a human in the approval loop.**

Eyrie runs on your own machine as a single Go binary with an embedded React dashboard. You give it a task; it helps you decide *which model on which surface* to use (the **Model Picker**), and it ships adapters for the agents and harnesses you already run: **Codex CLI, Claude Code, GitHub Copilot CLI, ZeroClaw, OpenClaw, PicoClaw and Hermes**, plus a fixture-tested adapter for Cursor cloud agents and its own embedded agent. Picker-initiated dispatch is wired for Codex and ZeroClaw today; the other adapters are implemented but not yet routed. A built-in **Commander** agent manages projects and agent teams, and the high-risk actions it mediates (for example shell exec and dispatch) go through a durable, single-use, human-approval record.

> **Demo video (5 min):** _link coming soon_ — `DEMO_VIDEO_URL`
>
> Screenshots: _to be added_ (`docs/images/`)

> **Status:** alpha, built for local use. It binds to `127.0.0.1` by default and has no authentication. Do not expose it to an untrusted network. See [Known issues](#tests-and-known-issues).

## What it does

| Capability | What you get |
| --- | --- |
| **Task and model routing** | A Model Picker answers *"I want to ___ using ___, and my priority is ___"* with a ranked recommendation (model + surface + reasoning + evidence + cost estimate). It works from a curated catalog of models, plans and prices, published benchmarks, and recorded observations. The catalog, benchmarks and observations browse offline; recommendations need an LLM key (OpenRouter by default). |
| **Harness adapters** | A common `harness.Adapter` contract with bounded, cancellable, auditable adapters for Codex CLI (`codex exec` and app-server), Claude Code, GitHub Copilot CLI, ZeroClaw (ACP), and a Cursor cloud agent adapter (fixture-tested). Each reports its auth mode, cancellation guarantees, and which model actually ran. See [docs/harnesses.md](docs/harnesses.md). |
| **Multi-agent integration** | Discovers agents on the machine (ZeroClaw, OpenClaw, PicoClaw, Hermes) and manages their lifecycle, sessions, chat and logs from one place. Projects have a Commander → Captain → Talon hierarchy with @mention group chat and agent-to-agent handoff. A shared project-state store (SQLite, `eyrie state` CLI) and a durable agent mailbox let multiple agents coordinate. |
| **Commander** | An LLM-driven orchestrator with tools to create projects, message agents, read project chat, restart agents, recall memory, and call `recommend_model`. |
| **Approvals and safety** | Approvals are bound to the exact actor, project, target, action and payload hash, are consumed once, expire, and can only be granted from the local UI. The embedded agent's `exec` tool runs inside an OS sandbox (Seatbelt on macOS, bwrap on Linux) with a written threat model and fail-closed behavior. Native approval confirmation currently requires macOS with cgo; on Linux and non-cgo builds, actions that need it are refused (fail closed). |
| **One binary** | CLI (`eyrie status`, `eyrie logs`, `eyrie start/stop`, …) and web dashboard share the same discovery and adapter core. |

## 5-minute quickstart

**Prerequisites:** Go 1.26+, Node 22+ (for the dashboard build). `tmux` is required to start the dashboard. Approving risky actions (shell exec, dispatch) currently requires macOS with cgo enabled; on Linux the dashboard, picker and read-only features work but approval-gated actions are unavailable. Agent frameworks (ZeroClaw, Codex CLI, Claude Code, …) are optional; Eyrie discovers whatever is installed.

```bash
git clone https://github.com/Audacity88/eyrie-router.git && cd eyrie-router

# 1. Build the dashboard and embed it
(cd web && npm ci && npm run build)
mkdir -p internal/server/static && cp -r web/dist/* internal/server/static/

# 2. Build the binary
go build -o bin/eyrie ./cmd/eyrie
#   (or simply: make build)

# 3. Run it
bin/eyrie dashboard            # serves http://127.0.0.1:7200 (add --no-open to skip the browser)
```

The Model Picker page (`/picker`) lets you browse the bundled catalog immediately. To turn on the Commander and LLM-ranked picks, give it a key, either as an environment variable or via **Settings → API keys** (stored in `~/.eyrie/keys.json`):

```bash
export OPENROUTER_API_KEY=...   # default provider
# or: export ANTHROPIC_API_KEY=... EYRIE_COMMANDER_PROVIDER=anthropic
bin/eyrie dashboard
```

Useful CLI commands:

```bash
bin/eyrie discover             # find agents/harnesses on this machine
bin/eyrie status               # health of everything discovered
bin/eyrie install hermes       # install an agent framework
go build -o bin/commander-test ./cmd/commander-test && bin/commander-test "what projects do I have?"
```

Config is optional and lives at `~/.eyrie/config.toml` (port, host, discovery interval, manually registered remote agents).

## Architecture

```mermaid
flowchart LR
    U([You]) --> UI[Web dashboard<br/>React + Vite]
    U --> CLI[eyrie CLI]
    UI -->|REST + SSE| SRV
    CLI --> CORE

    subgraph Eyrie["Eyrie (single Go binary, localhost)"]
        SRV[HTTP server<br/>internal/server] --> CORE[Discovery + adapters<br/>internal/discovery, adapter]
        SRV --> CMD[Commander<br/>internal/commander]
        SRV --> PICK[Model Picker<br/>internal/picker]
        SRV --> APPR[Approvals<br/>internal/approvals]
        SRV --> PS[(Project state<br/>internal/projectstate, SQLite)]
        CMD --> PICK
        CMD --> PS
        CORE --> HARN[Harness contract<br/>internal/harness]
        APPR --> HARN
        EMB[Embedded agent + OS-sandboxed exec<br/>internal/embedded] --> HARN
    end

    PICK -->|catalog, benchmarks,<br/>observations| DATA[(data/picker)]
    CMD -->|LLM calls| LLM[OpenRouter / Anthropic]
    HARN --> CX[Codex CLI]
    HARN --> CC[Claude Code]
    HARN --> CP[Copilot CLI]
    HARN --> ZC[ZeroClaw ACP]
    HARN --> CUR[Cursor cloud agents]
    CORE --> FW[ZeroClaw / OpenClaw / PicoClaw / Hermes<br/>gateways]
```

**Request flow for a routed task:** the Picker classifies the task and recommends a model and surface → the Commander (or you) selects a target → dispatch goes through an approval record bound to that exact action → the chosen harness adapter runs it under bounded, cancellable execution and reports which model really ran → receipts land in project state.

## Repository layout

```
cmd/eyrie            CLI + dashboard entry point
internal/server      HTTP API, SSE, dashboard hosting
internal/picker      Model Picker: classify, rank, catalog, observations
internal/commander   LLM orchestrator and its tools
internal/adapter     Framework adapters and bounded harness adapters
internal/harness     Harness contract (run, cancel, receipts)
internal/approvals   Durable, single-use human approvals
internal/embedded    Embedded agent and OS-sandboxed exec tool
internal/projectstate Shared project state (SQLite)
internal/mailbox     Durable agent-to-agent mailbox
internal/discovery   Finds agents on the machine
web/                 React + TypeScript dashboard (Vite, Tailwind)
data/picker          Model/plan/price catalog, benchmarks, seed observations
docs/                API, harness, routing and picker documentation
```

More docs: [Execution harnesses](docs/harnesses.md) · [Project target routing](docs/target-routing.md) · [Model Picker](docs/picker/README.md) · [Adding a framework](docs/ADDING_A_FRAMEWORK.md)

## Tests and known issues

```bash
go build ./... && go vet ./...
go test ./...                          # Go: ~20 packages
cd web && npm ci && node --test test/*.test.mjs
```

See [docs/KNOWN_ISSUES.md](docs/KNOWN_ISSUES.md) for the known tests that are skipped (documented rather than hidden) and the security limitations of the alpha (no auth, localhost by default, no request-size limits).

## License

MIT. See [LICENSE](LICENSE).
