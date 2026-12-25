# Eyrie Model Picker: example prompts (draft 1, 2026-10-06)

Test set for the picker. Each row is what a user would type into
"I want to ___ using ___, and my priority is ___", plus the answer a good
picker should give. "Expected" comes from an early reviewer's remarks in the
team call (screenshots Dan shared 2026-10-06), labelled as his view; it is
practitioner opinion, not measurement. Rows marked (fable) are my
additions to cover cases the call did not; expected answers there are my
guesses and need Dan's or Patrick's grading.

Nessie (Patrick's systems-engineering material) not read yet: the app was
unresponsive 2026-10-06 22:00. Add rows from it later.

## What Patrick said (source notes)

- Tightly scoped coding job with a clear spec (VMAT-style epics/stories,
  "what you're building and why"): Grok 4.7 / 4.7 Fast. Follows the spec
  and executes. Also his choice for coding sub-agents.
- Astra: very deterministic, fast; good for deterministic research,
  understanding, programmatic reasoning. Small context: compacts often,
  sometimes once or twice between two prompts, so context gets lost. Bad
  for long conversations. "Tries to think too much" and sometimes rewrites
  the constraints you set because it decides they are wrong.
- Opus 5.5: overall design, UI/UX, visuals. "Great daily driver." Ben:
  "Opus for basically everything else." Patrick: as a blanket answer,
  that is a great answer.
- Agentic work needing strong computer use: GPT-6.1 Sol in Codex ("Codex
  has the best computer use"). BUT later in the same call he and Ben say
  Astra is "amazing" for computer use / driving apps on your machine.
  Conflict kept on purpose: the picker must show disagreement, not hide it.
- Staying current is his open problem: "I have to figure out the current
  part because obviously models change."

## Rows

| # | I want to... | using | priority | Expected pick | Why / what the picker must show |
|---|---|---|---|---|---|
| 1 | Implement a feature from a written spec with epics and stories, in an existing repo | CLI | quality | Grok 4.7 (CLI/API) | Patrick: follows tight specs; Astra may rewrite constraints. Alternative: Opus 5.5 in Claude Code. |
| 2 | Run several coding sub-agents on small, well-defined tickets in parallel | CLI | price | Grok 4.7 Fast | Patrick uses it for sub-agents. Show per-task cost estimate. |
| 3 | Design the UI for a new landing page and get mockups | web | quality | Opus 5.5 (claude.ai) | Patrick: design, UI/UX, visuals. |
| 4 | Have an agent fill in a form across three desktop apps on my Mac | desktop | quality | GPT-6.1 Sol (Codex) vs Astra | Conflicting team notes. Picker shows both, says the evidence disagrees, offers a quick trial. |
| 5 | Work through a tricky algorithm / programmatic reasoning problem in one or two prompts | any | quality | Astra | Patrick: better at programmatic reasoning; fine because the session is short. |
| 6 | Talk through a long research project over a two-hour session, keeping all earlier context | web | quality | Opus 5.5 | Astra compacts too often for long sessions; picker must say why Astra is ruled down. |
| 7 | Understand an unfamiliar codebase and summarise how a subsystem works | any | speed | Astra | Deterministic understanding, fast. Note: keep the session short. |
| 8 | Just pick a daily driver for everything | any | quality | Opus 5.5 | Ben's and Patrick's blanket answer. |
| 9 | Rewrite a sensitive student-records document without it leaving my laptop | on my machine | privacy | local model (Qwen 3.5 via Ollama, installed) | (fable) Only local options qualify; llmfit says what fits 16 GB. Quality gap stated plainly. |
| 10 | Summarise 40 PDFs of primary sources for a history unit | web | price | (fable) needs grading | Long input; tests context limits and per-document cost. |
| 11 | Write a BrainLift from my notes in Patrick's format | desktop | quality | (fable) Opus 5.5 | Writing quality; tests whether the picker asks for the format. |
| 12 | Answer a learning scientist's question: which model should my students use for essay feedback? | web | price | (fable) needs grading | Sarah's framing: non-technical asker. Picker must avoid jargon and name the consumer product (ChatGPT / Claude / Gemini plan), not an API. |
| 13 | Review a pull request for bugs before I merge it | CLI | quality | (fable) needs grading | Tests a task type Patrick did not cover; picker should label its basis as its own judgement. |
| 14 | Generate 500 short quiz questions from a textbook chapter | any | price | (fable) cheap fast model | Bulk, low judgement. Tests that "price" actually changes the answer. |
| 15 | (full prompt pasted) A two-page agent prompt for a multi-step research-and-write job | CLI | quality | (fable) needs grading | Tests full-prompt mode: picker must infer the task type from a long prompt. |

## What each answer should contain

- Top pick: model + surface (e.g. "Opus 5.5 in claude.ai") + ready / needs
  setup / not available to you.
- Why, in one or two sentences.
- Basis for each claim, labelled: team note (who, when), benchmark (which,
  date), or the picker's own judgement.
- One alternative when the tradeoff is real, and what you give up.
- Ruled out, with the reason (surface, subscription, context, privacy).
