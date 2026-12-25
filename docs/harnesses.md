# Execution harnesses

These are implementations of `internal/harness.Adapter`, distinct from
interactive framework provisioning. Capabilities below describe the current
code; an adapter's presence does not register a dispatch route.

| Harness | Adapter file | Name() | Authentication | Cancellation | Model reporting | Reference |
| --- | --- | --- | --- | --- | --- | --- |
| Codex exec | `internal/adapter/codex_exec.go` | `codex-exec` | Existing persisted Codex home and configured provider; no credential validity probe | Owned worker stop, tree cleanup, reaping, and containment confirmation | Optional streamed model; reported mismatch fails | [Runtime direction](codex-runtime-direction.md) |
| Claude Code | `internal/adapter/claude_exec.go` | `claude-code` | Explicit Anthropic API-key mechanism; parent key presence required | Immediate owned-worker stop and descendant confirmation | Init, message, and model-usage evidence; dated configured model required | [Bounded adapter](claude-code-bounded-adapter.md) |
| ZeroClaw ACP | `internal/adapter/zeroclaw_acp_execution.go` | `zeroclaw-acp` | Explicit local daemon socket and pinned target; connection-owned session | Cancels the connection-owned turn; Wait requires completion evidence | Session confirms exact model and workspace; turn completion retains reported model | [Execution contract](reports/2026-10-10-h-zc-execution-contract.md) |
| Cursor cloud | `internal/cursorcloud/adapter.go` | `cursor-cloud` | Fixture-only injected Exchange, no credential field or live HTTP client | Fixture cancel RPC followed by terminal GET confirmation | Exact fixture model must appear in model list; terminal Result does not claim an actual model | [Fixture implementation](spikes/cursor-cloud/H-CUR1-HANDOFF.md) |
| GitHub Copilot CLI | `internal/adapter/copilot_exec.go` | `copilot` | Scrubbed env; gh status or Darwin keychain metadata probe | Group TERM, up to five seconds, group KILL, then owned descendant cleanup | Model-call, tools-updated, and assistant-message events; mismatch fails | [Bounded adapter](copilot-cli-adapter.md) |

Copilot has no route, picker dispatch, Nessie ingestion, or automatic use.
Its default available-tool list is empty. [Adding a framework](ADDING_A_FRAMEWORK.md)
describes the separate registration work required for an interactive framework.
