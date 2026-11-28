# Picker catalog sources (lane 6)

All retrieved 2026-10-07. One line per source: what was taken, terms note. Scratch copies and build scripts live outside the repo in fable's workspace (`picker-catalog/`).

Conventions: prices are short-context list prices per million tokens; `plan_prices` are monthly-billing USD; `long_context` capability means a context window of 500K tokens or more; unknown is `null`.

## catalog.json

- https://ai.google.dev/gemini-api/docs/models — current Gemini lineup and status. Terms: Google docs, CC BY 4.0 text.
- https://ai.google.dev/gemini-api/docs/models/gemini-3.1-pro-preview — token limits, capabilities. Terms: Google docs.
- https://ai.google.dev/gemini-api/docs/models/gemini-3.8-flash — token limits, capabilities. Terms: Google docs.
- https://ai.google.dev/gemini-api/docs/pricing — Gemini API prices, intro pricing end date, grounding fees. Terms: Google docs.
- https://claude.com/pricing — plans, monthly prices, which models per plan, Fable rules, usage-limit wording. Terms: Anthropic marketing page.
- https://code.claude.com/docs/en/model-config — Claude Code aliases, defaults per plan, 1M context, auto-compact ~967K. Terms: Anthropic docs.
- https://community.openai.com/t/clarification-needed-gpt-6-astra-was-announced-for-all-chatgpt-plus-users-but-plus-access-is-currently-limited-to-work-codex/1395038 — Astra in Chat vs Work split for Plus. Terms: Community post, unverified; flagged in the offering note.
- https://developers.openai.com/api/docs/models/all — model status (current, deprecated). Terms: OpenAI docs.
- https://developers.openai.com/api/docs/models/gpt-5-codex — context window, max output, tools. Terms: OpenAI docs.
- https://developers.openai.com/api/docs/models/gpt-5.3-codex — context window, max output, tools. Terms: OpenAI docs.
- https://developers.openai.com/api/docs/models/gpt-5.5 — context window, max output, tools. Terms: OpenAI docs.
- https://developers.openai.com/api/docs/models/gpt-5.6-luna — context window, max output, tools. Terms: OpenAI docs.
- https://developers.openai.com/api/docs/models/gpt-5.6-sol — context window, max output, tools. Terms: OpenAI docs.
- https://developers.openai.com/api/docs/models/gpt-5.6-terra — context window, max output, tools. Terms: OpenAI docs.
- https://developers.openai.com/api/docs/models/gpt-6-astra — context window, max output, tools. Terms: OpenAI docs.
- https://developers.openai.com/api/docs/models/gpt-6-luna — context window, max output, tools. Terms: OpenAI docs.
- https://developers.openai.com/api/docs/models/gpt-6-sol — context window, max output, tools. Terms: OpenAI docs.
- https://developers.openai.com/api/docs/models/gpt-6.1-sol — context window, max output, tools. Terms: OpenAI docs.
- https://developers.openai.com/api/docs/pricing — API prices (standard, short context), batch, long-context rows. Terms: OpenAI docs.
- https://developers.openai.com/codex/models — which models run in Codex/Work/Chat, rollout and retirement notes. Terms: OpenAI docs.
- https://developers.openai.com/codex/pricing — ChatGPT/Codex plans and prices, messages per 5 hours, speed multipliers. Terms: OpenAI docs.
- https://docs.x.ai/build/overview — Grok Build CLI, API-key auth. Terms: xAI docs.
- https://docs.x.ai/developers/grok-4-7 — Grok 4.7 context, price, tools; Fast variant availability. Terms: xAI docs.
- https://docs.x.ai/developers/models — xAI API price table incl. >=200K tier. Terms: xAI docs.
- https://docs.x.ai/developers/pricing — Grok 4.7 Fast price (Cursor and Grok Build only). Terms: xAI docs.
- https://docs.x.ai/grok/faq — weekly usage pool across Chat/Imagine/Voice/Build. Terms: xAI docs.
- https://docs.x.ai/grok/overview — Grok app surfaces (web, iOS, Android). Terms: xAI docs.
- https://docs.z.ai/guides/overview/pricing — GLM-5.3 and GLM-5.3-Flash prices. Terms: Z.ai docs.
- https://gemini.google/subscriptions/ — Google AI plans, US prices, model access per plan. Terms: Google marketing page.
- https://github.com/google-gemini/gemini-cli/blob/main/docs/resources/quota-and-pricing.md — Gemini CLI daily request quotas per plan. Terms: Apache-2.0 docs.
- https://github.com/google-gemini/gemini-cli/blob/main/packages/core/src/config/models.ts — models Gemini CLI uses (3.8 Flash, 3.1 Pro preview). Terms: Apache-2.0 source.
- https://huggingface.co/ConwayResearch/Underdog-Woof-4B-1.1 — Woof identity and maker. Terms: HF model page.
- https://huggingface.co/Qwen/Qwen3.8-27B — Qwen3.8 27B identity (page returned 200, not read). Terms: HF model page.
- https://huggingface.co/poolside/Laguna-XS-2.1 — Laguna XS 2.1 identity and maker. Terms: HF model page.
- https://huggingface.co/prism-ml/Ternary-Bonsai-2-27B-gguf — Bonsai 2 identity and maker. Terms: HF model page.
- https://ollama.com/library/llama3.2 — llama3.2 tag exists (200, not read). Terms: Ollama library.
- https://ollama.com/library/qwen3.5 — qwen3.5 tag exists (200, not read). Terms: Ollama library.
- https://openai.com/index/gpt-6-astra — Astra availability by plan; footnote on GPT-5.6 Sol in Chat; eval tables (benchmarks.json). Terms: Vendor claims; quoted with citation.
- https://opencode.ai/docs/providers/ — OpenCode xAI auth (SuperGrok OAuth or API key). Terms: OpenCode docs.
- https://openrouter.ai/api/v1/models — ids (aliases), context where makers are silent, price cross-checks, OR listing dates for ambiguous_aliases. Terms: public keyless API; kept on the maintainer's call 2026-10-07. Maker pages stay the primary source for prices.
- https://platform.claude.com/docs/en/about-claude/models/overview — current Claude lineup, API ids, context, max output, prices. Terms: Anthropic docs; facts cited.
- https://platform.claude.com/docs/en/about-claude/pricing — API prices incl. legacy models, cache rates, web search/code exec/computer use tools. Terms: Anthropic docs.
- https://x.ai/pricing — Grok plans and prices; SuperGrok lists Grok 4.6. Terms: xAI marketing page; Lite and Heavy prices not readable.
- file://~/.local/bin/model-route — local routes: runtime, host, served model ids. Terms: Local, private.
- file://~/.zeroclaw/config.toml — model id strings only (no keys read). Terms: Local, private.

## benchmarks.json

- https://www.tbench.ai/leaderboard — Terminal-Bench 4.0 leaderboard (tbench.ai). Reuse: attribution. No site terms page found (tbench.ai/terms 404). Harness repo is Apache-2.0. Public leaderboard; my read is store and display with attribution and a link. Not legal advice.
- https://openai.com/index/gpt-6-astra — OpenAI, 'GPT-6 Astra: A new generation of intelligence' (eval tables). Reuse: attribution. Vendor-published claims, quoted as numbers with a citation. Terms of use page not read. OpenAI ran or quoted the non-OpenAI columns; see per-row notes. Treat as vendor claims.
- https://www.anthropic.com/news/claude-opus-5-5 — Anthropic, 'Claude Opus 5.5' announcement (benchmark table). Reuse: attribution. Vendor-published claims, quoted with citation. Terms not read. Some non-Anthropic columns are 'as reported by OpenAI' or run by Zapier/Artificial Analysis; see per-row notes.
- https://openrouter.ai/api/v1/models — OpenRouter models API `benchmarks` block (Design Arena Elo, Artificial Analysis indices). Reuse: attribution. Public, keyless API meant for programmatic use. Kept on the maintainer's call 2026-10-07. The numbers belong to Design Arena and Artificial Analysis; credit them when displayed (AA asks for attribution).

## Checked and skipped

- https://lmarena.ai/terms-of-service — LMArena. ToS forbids automated access and scraping and limits use to personal or internal business use. Skipped.
- https://artificialanalysis.ai/documentation — Artificial Analysis (direct). Free API needs a key and requires attribution; not called directly. AA indices come via OpenRouter and vendor posts.
- https://www.designarena.ai/ — Design Arena (direct). Terms page not found (404). Its Elo scores are used via the OpenRouter block instead.
- https://www.swebench.com/ — SWE-bench. MIT-licensed repo. Leaderboard page is client-rendered and the data file path I tried returned 404, so no scores read; not checked further.
- https://aider.chat/docs/leaderboards/ — Aider polyglot leaderboard. Apache-2.0, but newest entry is 2025-10-03; no current models. Skipped as stale.
- https://osworld-v2.xlang.ai/ — OSWorld / OSWorld 2.0 site. Site lists Opus 4.8 / GPT-5.5 era results only. OSWorld numbers here come from vendor posts.
