# Eyrie Router

**Vendor-neutral local execution and model-routing backend for AI coding agents — with the Model Picker at its heart.**

Eyrie takes a task, ranks the best model and harness to run it on using public benchmarks, pricing, context windows, and local runtime availability, and executes the task through local CLI agents (Codex CLI, Claude Code, ZeroClaw, Copilot CLI, or OpenAI-compatible endpoints) while owning process lifecycle, file boundaries, saved state, and human-in-the-loop approvals.

Built in Go (single binary + embedded React/TypeScript web UI) to avoid vendor and IDE model-routing lock-in.

---

## Why Eyrie?

Most AI coding tools lock you into one provider's model router and one harness. Eyrie separates **deciding where a task should run** from **running it safely**:

- **Model Picker (`/picker`):** Classifies a task, filters models by surface (CLI, API, web app, local runtime), budget, plans, and context needs, and ranks concrete `(model, harness)` offerings with cited evidence from public benchmarks (`data/picker/benchmarks.json`), catalog pricing (`data/picker/catalog.json`), and 14 scrubbed seed opinions (`data/picker/observations.seed.jsonl`).
- **Vendor-neutral execution:** Launches and supervises local coding harnesses (Codex CLI, Claude Code, ZeroClaw, Copilot CLI, and OpenAI-compatible servers) behind one uniform adapter contract.
- **Process lifecycle & safety:** Enforces process-group cleanup, workspace boundaries, approval gates for sensitive operations, and SQLite-backed project/run state.
- **Single-binary local server:** Runs on `127.0.0.1:7200` with a React dashboard and REST/WebSocket API.

---

## Architecture Overview

```
┌──────────────────────────────────────────────────────────┐
│                 React / TypeScript Web UI                │
│         Dashboard (/)  ·  Model Picker (/picker)         │
└────────────────────────────┬─────────────────────────────┘
                             │ HTTP / WebSocket (127.0.0.1:7200)
┌────────────────────────────▼─────────────────────────────┐
│                   Eyrie Go Server                        │
│                                                          │
│  ┌──────────────────────┐    ┌────────────────────────┐  │
│  │   Model Picker       │    │   Execution & Safety   │  │
│  │  • Catalog & Pricing │    │  • Harness Adapters    │  │
│  │  • Public Benchmarks │    │  • Process Lifecycle   │  │
│  │  • Seed Opinions     │    │  • Approval Gates      │  │
│  │  • Citation Validator│    │  • SQLite Run State    │  │
│  └──────────┬───────────┘    └───────────┬────────────┘  │
└─────────────┼────────────────────────────┼───────────────┘
              │                            │
              ▼                            ▼
  OpenRouter / Anthropic /       Codex CLI · Claude Code ·
  OpenAI-compatible APIs         ZeroClaw · Local Runtimes
```

---

## Quickstart

### Prerequisites
- **Go 1.26+** (backend & CLI)
- **Node.js 22+** (optional, only needed to build or run the React frontend)
- **API key** for the Model Picker ranker: [OpenRouter](https://openrouter.ai/), [Anthropic](https://console.anthropic.com/), or any OpenAI-compatible endpoint.

### 1. Build & Run Locally

```bash
# Build frontend assets (optional if using API-only or Vite dev server)
cd web && npm install && npm run build && cd ..
mkdir -p internal/server/static && cp -r web/dist/* internal/server/static/

# Build the Go binary
go build -o bin/eyrie ./cmd/eyrie

# Start with OpenRouter (default provider)
export OPENROUTER_API_KEY="your-key-here"
./bin/eyrie serve --port 7200
```

#### Using Anthropic or any OpenAI-compatible provider instead

```bash
# Anthropic
export EYRIE_COMMANDER_PROVIDER=anthropic
export ANTHROPIC_API_KEY="your-key-here"
./bin/eyrie serve --port 7200

# Any OpenAI-compatible endpoint (OpenAI, xAI, Ollama, vLLM, etc.)
export EYRIE_COMMANDER_PROVIDER=openai-compatible
export EYRIE_PICKER_BASE_URL="https://api.openai.com/v1"
export EYRIE_PICKER_API_KEY="your-key-here"
export EYRIE_PICKER_MODEL="gpt-4o-mini"
./bin/eyrie serve --port 7200
```

### 2. Try the Model Picker

1. Open `http://127.0.0.1:7200/picker` in your browser.
2. Enter a task, e.g. *"Review a small React component for accessibility issues"* or *"Refactor a Go HTTP handler and add table-driven unit tests"*.
3. Choose a priority (`balanced`, `quality`, `cost`, `speed`) and optional surface/plan filters.
4. Inspect the ranked `(model, harness)` recommendations, tied alternatives, and evidence badges backed by `data/picker/`.

Or call the API directly:

```bash
curl -s http://127.0.0.1:7200/api/picker/catalog | jq '.offerings | length'

curl -s -X POST http://127.0.0.1:7200/api/picker/recommend \
  -H 'Content-Type: application/json' \
  -d '{"task": "Review a small React component for accessibility", "priority": "balanced"}' | jq .
```

---

## Repository Layout

| Path | What lives here |
| --- | --- |
| `cmd/eyrie/` | CLI and HTTP server entrypoint |
| `internal/picker/` | Model Picker engine: catalog loader, benchmark join, filtering, ranker prompt & citation validator, local runtime discovery |
| `internal/adapter/` | Harness adapters (Codex CLI, Claude Code, ZeroClaw, Copilot CLI) and process-group lifecycle management |
| `internal/approvals/` | Approval policies and gating for sensitive actions |
| `internal/server/` | HTTP/WebSocket API handlers and embedded web UI server |
| `internal/projectstate/` | SQLite-backed project, session, and work-item persistence |
| `data/picker/` | Public model catalog (`catalog.json`), benchmark table (`benchmarks.json`), local open-weight candidates (`local-candidates.json`), and 14 scrubbed seed opinions (`observations.seed.jsonl`) |
| `web/` | React + TypeScript + Vite dashboard and Model Picker UI |
| `docs/` | API reference (`docs/eyrie-api.md`), harness guide (`docs/harnesses.md`), and Model Picker schemas (`docs/picker/`) |
| `scripts/audit_public_repo.py` | Zero-dependency privacy, secret, and repo-hygiene audit script |

---

## Running Tests & Privacy Audit

```bash
# Ensure static embed placeholder exists if web/ has not been built yet
mkdir -p internal/server/static && test -f internal/server/static/index.html || echo '<!doctype html>' > internal/server/static/index.html

# Run Go tests
go test ./internal/picker/... ./internal/config/... ./internal/registry/... ./internal/approvals/... ./internal/fileutil/... ./internal/gitsafe/...

# Run the public-repo privacy & hygiene audit
python3 scripts/audit_public_repo.py
```

---

## License

MIT License — Copyright (c) 2026 Dan Gilles. See [LICENSE](LICENSE).
