# Inference efficiency audit

Date: 2026-12-08. Scope: how memcode spends input and output tokens: accounting,
prompt assembly, caching per provider, eviction and compaction, explore and
workers, tools, retrieval, and the agent loop. Measurements first, then fixes.
Structural changes are proposed here and not built.

Sources checked during the audit (2026-12-07/08):
- Anthropic compaction docs (platform.claude.com/docs/en/build-with-claude/compaction):
  beta header `compact-2026-01-12`, edit `compact_20260112`, default trigger 150K
  input tokens, minimum 50K.
- Anthropic context editing (`clear_tool_uses_20250919`).
- OpenAI Responses `prompt_cache_key`, `/responses/compact`,
  `context_management.compact_threshold`.
- Codex CLI behaviour (third-party reports quoting `codex-rs/core/src/client.rs`): one
  `prompt_cache_key` per conversation tree, shared by sub-agents; the ChatGPT backend
  routes cache affinity on the `session-id` header. Not read from upstream source.
- OpenRouter usage accounting: `prompt_tokens_details.cache_write_tokens`.
- Gemini: 3.x models reject text parts beside `functionResponse` parts in the final
  turn (GitHub reports; no official rule found).
- arXiv 2602.11988: repository overview files don't raise task success and add over
  20% cost.

## Status at a glance

**Verified (live, provider-reported):**
- Anthropic placement with the session/per-turn split: −10% input-equivalent per request.
- Codex `session-id` header + `prompt_cache_key`: −36% per request.
- Task-boundary eviction: −48% input per request after the boundary; it survived a real
  usage-limit suspension.
- Accounting: per-request records sum to the ledger (tests). Retried and failed attempts
  are now visible: the live runs recorded 403 retries and limit errors with zero usage.
- Permissions: contained local work in Auto makes zero judge calls and zero prompts (live
  session and a replay of 5,041 recorded calls); see "Permissions: contain by default".

**Implemented, verified by tests only:**
- Anthropic schema determinism.
- Gemini/Anthropic side-call usage.
- Compat and gateway cache-write reporting.
- The gateway's Anthropic fixes and session system message (not deployed).
- Apply continuation pausing on blocked or waiting steps.
- Mid-stream terminal gateway errors.

**Proposed or open:**
- Codex-path history caching.
- Summarizing a finished task's tool-call inputs.
- A read registry shared between parent and scouts.
- Gemini placement.
- Native compaction (not recommended yet).
- Gateway OpenAI access to `gpt-6.2-sol`.
- Network allowlisting inside the bash sandbox (a domain proxy).

## How the numbers were taken

| Source | What it measures | Exact or estimated |
|---|---|---|
| `internal/agent/runtime/context_sizes_test.go` | bytes per request component through the real doctrine composer, tool registry and each provider's real encoder | bytes exact, tokens ≈ bytes/4 |
| `internal/agent/runtime/context_fixtures_test.go` | what the next request carries after an unrelated task, and after suspend/restart | bytes exact (scripted provider) |
| `tools/usagereport` | per-session requests, input, cache, re-reads, re-runs | exact from `usage.jsonl`; **reconstructed** for sessions recorded before it existed |
| `scripts/bench-drive.py`, `claude -p`, `codex exec` | live A/B runs and the cross-harness explore task (2 runs each; see Live verification) | exact, provider-reported |
| `scripts/efficiency-live.sh` | the full 3-task × 3-run set | not run: the small set answered the open questions, and the Claude quota was exhausted |

Re-run: `go test ./internal/agent/runtime -run 'TestContextSizes|TestFixture' -v`,
`go run ./tools/usagereport -root . -n 12`.

## Measurements

### Request composition (chat mode, 2026-12-07)

| Component | Bytes | ≈Tokens |
|---|---:|---:|
| Stable doctrine (cached) | 20,626 | 5,157 |
| Layout | 64 | 16 |
| Volatile (with 4 KB MEMCODE.md + 1.8 KB memory fixtures) | 6,884 | 1,721 |
| Tool schemas (31 tools) | 26,712 | 6,678 |
| History, 8 tool rounds of 4 KB results | 36,816 | 9,204 |

Other modes: plan 11.7 KB doctrine + 20.1 KB tools (26); exec 18.5 KB; apply 14.0 KB;
explore scout 1.35 KB doctrine + 13.1 KB tools (16). Every main request therefore starts
at roughly 13K tokens before any history. Provider bodies are within 1.03× of the
content they carry.

### Volatile-block placement (the cache question)

| Provider | Before | After this audit |
|---|---|---|
| Anthropic (API key and Claude subscription) | in `system`, ahead of the history | **after the history breakpoint** |
| OpenAI / Codex | after the history | unchanged |
| Gemini | merged into `systemInstruction` | unchanged (see Open items) |
| Compat (memcode gateway, custom endpoints) | second system message, ahead of the history | unchanged (gateway contract) |

When the volatile block sits ahead of the history, any change to it (room mode, a skill or
script nudge, the date, a MEMCODE.md edit) makes the whole cached history a cache write
(1.25× input on Anthropic) instead of a read (0.1×). On a 100K-token history that's
about 125K input-equivalent tokens per change instead of 10K.

### Existing sessions (reconstructed, 12 most recent)

These sessions predate `usage.jsonl`. Sizes are reconstructed as bytes/4 of each request's
prefix plus a 13K fixed overhead. Encrypted thinking signatures count as text, so
reconstruction **overstates** thinking-heavy sessions. `messages.json` covers only the
segment after the last compaction. The cache split is unknown.

| Session | User turns | Main requests | Req/turn | Avg input | Peak input | Cumulative input | Re-reads (gather) | Test re-runs, no edit |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| sess_130f353a (selector fix, then this audit) | 5 | 194 | 38.8 | 104K | 229K | 20.2M | 39 | 25* |
| sess_1341f2d1 | 7 | 418 | 59.7 | 179K | 329K | 75.0M | 56 | 83* |
| sess_6a600420 | 5 | 418 | 83.6 | 182K | 348K | 75.9M | 8 | 73* |
| sess_c3c2b64e | 15 | 364 | 24.3 | 403K | 872K | 146.7M | 131 | 9 |
| sess_104dd7f7 | 23 | 278 | 12.1 | 348K | 694K | 96.8M | 109 | 32 |
| sess_c3a5736e | 2 | 94 | 47.0 | 355K | 473K | 33.3M | 31 | 11 |
| sess_7e1f51a5 | 6 | 69 | 11.5 | 51K | 105K | 3.5M | 197 | 0 |
| sess_360a51b2 | 4 | 73 | 18.3 | 174K | 269K | 12.7M | 41 | 0 |
| sess_5327594f | 15 | 62 | 4.1 | 43K | 64K | 2.7M | 2 | 0 |
| sess_018370be | 6 | 48 | 8.0 | 55K | 92K | 2.6M | 32 | 5 |

\* The test re-run heuristic counts edits only through `edit_file`/`apply_patch`. Edits
made through `bash` (scripted rewrites, as in this audit's own session) are invisible to
it, so these counts are upper bounds.

What the table shows:
- **Cumulative input is driven by request count × history size, not by any single
  component.** sess_130f353a averaged 104K tokens per request over 194 requests. The 13K
  fixed overhead is about 12% of that; the rest is history.
- **History is carried across unrelated tasks.** The selector fix inherited ~200K tokens
  of earlier work in the same session. The fixture below reproduces this.
- **Re-reads are common.** gather_summary records 8–197 repeated reads per session.
  Explore scouts don't share a read registry with the parent, so these aren't prevented,
  only counted.
- Explore and agent calls: 0–5 per session. No session re-read a file named in an explore
  report (within the post-compaction transcript window).

### Fixtures

- **Unrelated tasks:** task A reads six ~14 KB files and finishes. Task B, an unrelated
  one-line question, carries **165,792 bytes (~41K tokens) of A's tool output** on its
  first request. No trigger fires: early eviction arms at ~50% of the compaction budget,
  then keeps the newest 8–32 tool results.
- **Suspend/restart:** the first request after a resume re-sends the whole saved history
  (166 KB). It is a cache hit only if the restart lands within the cache TTL with
  byte-identical system and tools.

## Defects found and fixed (this audit)

Accounting:
1. **Persisted totals multiplied by the number of sub-agents.** Each child session wrote
   the shared cumulative ledger into its finish event, and the persisted summary summed
   them. Now each session reports only its own calls (`usage_scope: "own"`), and legacy
   scout events are skipped.
2. **Retries lost usage.** `runWithRecovery` and `provcore.StreamWithRetry` dropped the
   billed partial usage of retried attempts. Every attempt is now metered once.
3. **OpenAI `response.failed` metered 0.** Its usage is now read.
4. **Anthropic input and cache counts were frozen at `message_start`.** They now refresh
   from `message_delta` (cumulative), so server-tool turns are counted fully.
5. **Gemini side calls** dropped thinking, cache and grounding-prompt tokens.
   **Anthropic side calls** dropped cache and thinking tokens.
6. **Compat** folded cache writes into input. They are now split out when the server
   reports `cache_write_tokens`.
7. **Web search/fetch on attached sources** was never metered. It now meters under the
   `web` purpose.
8. **Attribution:** explore scouts were recorded as `main_loop`. Reasoning tokens weren't
   stored; they're now stored as a subset of output and never added to it.
9. **No per-request history.** `sessions/<id>/usage.jsonl` now records one line per
   attempt (ids, purpose, model, source, token split, latency, TTFT, attempt, status).

Caching:
10. **Anthropic volatile block ahead of the history.** Moved after the history breakpoint.
11. **Anthropic tool schemas with ≥2 extra keywords serialized in random order** (5
    distinct orderings in 200 marshals). Every reordering was a full cache miss. They are
    now key-sorted.
12. **OpenAI sent no `prompt_cache_key`.** It now sends the session id. Codex also gets
    the `session-id` header its backend routes on.

Other: synchronous workers now record `parent_session_id`. The `agent` and `reasoning`
tool descriptions no longer advertise a deleted strong tier.

## Ratings

Categories: **keep** (efficient), **opportunity** (correct with measurable
opportunities), **inefficient**, **incorrect**, **insufficient evidence**.

| Component | Rating | Basis |
|---|---|---|
| Accounting | **incorrect → fixed** | defects 1–9 above; ledger design (one shared record, metered gateway) is sound |
| Prompt assembly | **keep** | stable/volatile split; skills and deferred capabilities load on demand; 13K fixed overhead is ~12% of an average request |
| Caching: Anthropic | **incorrect → fixed** | defects 10–11; −10% per request live; 1h breakpoints on doctrine and tools are right |
| Caching: OpenAI / Codex | **opportunity → fixed** | placement was right; cache key + session-id header: −36% per request live; history past 9.6K still uncached |
| Caching: Gemini | **inefficient** | volatile merged into the system instruction; no safe move found yet |
| Caching: compat / gateway | **incorrect → fixed (not deployed)** | the gateway's Anthropic fork had the CLI's faults; cache writes were invisible to the client (see Gateway) |
| Eviction and compaction | **inefficient → partly fixed** | finished tasks' tool output now leaves at the task boundary; tool-call inputs and reasoning state still grow (see composition); two triggers on different scales (below) |
| Explore and workers | **opportunity** | fresh context and spill-to-disk are right; no shared read registry, so re-reads are counted but not prevented |
| Tools | **keep** | 31 schemas (6.7K tokens) cached at 1h; deferred capabilities stay hidden |
| Retrieval (code_query, repo_map, LSP, ripgrep) | **insufficient evidence** | the Aider repo-map comparison needs the live explore task; no vector DB without a measured gain |
| Agent loop | **opportunity; continuation bug fixed** | 12–84 main requests per user turn in heavy sessions; each re-sends the full history (cached where placement allows) |

### Compaction triggers (plan step 15)

- The turn-boundary trigger (`compactIfNeeded`) compares the **uncalibrated
  messages-only** estimate with 80% of the window.
- The ladder (`prepareRequestContext`) compares the **calibrated full-request** projection
  (system + tools + messages, provider-anchored ratio) with `compact_pct`.

On a 200K window with a calibration ratio near 1.0, the ladder reaches 80% about 13K
tokens of history earlier than the boundary trigger, so they don't fight; the boundary
trigger is effectively a backstop. If the heuristic overestimates (ratio < 1), the
boundary trigger compacts *before* the calibrated ladder would. That is premature lossy
summarization. No fixture shows them thrashing, so per the plan they were **not
merged**. The per-request `usage.jsonl` now records real calibration data. Revisit with it.

## Ranked changes

1. **Done:** accounting fixes 1–9. Every later number depends on them.
2. **Done, verified live:** Anthropic placement, revised to keep session context cached
   and trail only per-turn facts (−10% per request). Schema determinism (11) is verified
   by test only; no live run produced a reordering to compare against.
3. **Done, verified live:** task-boundary eviction (−48% input per request after the
   boundary).
4. **Done, verified live:** OpenAI/Codex cache key and `session-id` header (−36% per
   request). History caching on that path is still open.
5. **Proposed:** a read registry shared between parent and scouts (return "unchanged
   since <request>, see artifact X" for a repeat read of an unchanged file). Needs the
   live re-read numbers first.
6. **Proposed:** Gemini volatile placement. Options: carry it inside the first
   `functionResponse` of the final turn, or accept the cost. Needs a Gemini 3.x live probe.
7. **Deferred:** merging the compaction triggers (see above).

## Task-boundary eviction (built 2026-12-08, `taskboundary.go`)

**Problem.** A new request after a finished task carried that task's tool output word
for word (fixture: 41K tokens; the selector fix inherited ~200K).

**What runs.** At the start of a user turn, before the new message is appended, all of
these must hold:
- the history ends on the assistant's final text, with no open tool call;
- the previous turn didn't fail;
- no todo is pending, active or blocked;
- no background job is running;
- no usage-limit suspension is pending or active;
- the session isn't in plan, research or apply mode;
- the message reads as independent: at least five words, no continuation opener, no
  back-reference, and no file or identifier the earlier tool calls touched;
- at least 4K tokens of tool output are still inline.

When they do:
1. The full transcript is archived (`sessions/<id>/history/NNN-task-boundary.json`).
2. Every earlier tool result becomes a pointer, using the existing
   `EvictStaleToolResultsOpts` with keep = 0. Non-read outputs are saved as artifacts,
   and reads point at the file.
3. The new turn gets a one-line note naming the archive.

There is no model call. Prose, decisions and tool calls stay word for word, and
`tool_use`/`tool_result` pairs are untouched (`ValidateHistory` passes).

**Measured (fixtures, scripted provider):**

| | Before | After |
|---|---:|---:|
| Task B first request, tool-result bytes carried from task A | 165,792 | 546 |
| Task B first request, history bytes | 165,994 | 1,287 |
| Archive holds every original output | n/a | 6/6 |
| Continuations, corrections, a file A touched, "go ahead", open todo | carried | still carried (no eviction) |
| Restart after eviction | n/a | pointers persist; nothing re-inflates |
| Pending or active usage-limit suspension, plan/apply, failed turn, running job | n/a | never fires |

**Cache effect (computed):** the eviction rewrites the history from the first pointer
onward, a one-time cache write of the *remaining* history (here ~1.3 KB) instead of
reads of ~41K tokens on every request of the new task. Doctrine and tools stay cached
because they come first. Retrieval overhead is the size of whatever the model chooses to
re-read through a pointer, about 150 bytes of pointer per evicted result otherwise.
Real-session savings are reported in the live section below.

## What long sessions are made of

Byte composition of the 12 recent saved transcripts (`tools/usagereport`, 11.1 MB in
total; post-compaction segments):

| Kind | Share | Range per session |
|---|---:|---|
| Tool results still inline | 55.9% | 5–93% |
| Tool-call inputs (mostly `edit_file`/`apply_patch` payloads, bash scripts) | 22.3% | 1–36% |
| Opaque reasoning state (thinking signatures, redacted thinking) | 12.2% | 0–38% |
| Offloaded pointers | 3.3% | 0–11% |
| Thinking text | 2.9% | 0–10% |
| User prose | 2.1% | |
| Assistant prose | 1.3% | |

What this shows:
- **Removing tool outputs does not fully solve growth.** In the three thinking-heavy
  Anthropic sessions, tool *results* were only 5–20%. Tool-call inputs (34–36%) and
  reasoning state (34–38%) dominate.
- **Prose is negligible** (≤ 10%, usually ~3%). It is not worth summarizing for size.
- **Open:** whether replayed thinking signatures count as billed input. Anthropic has
  historically dropped earlier turns' thinking from context. The bytes ride on the wire
  either way. `usage.jsonl` provider-reported input versus the byte estimate on live
  sessions will settle it.
- **Proposed, not built:** at a task boundary, also replace large `edit_file`/`apply_patch`
  inputs of the finished task with a one-line summary ("edited X: +N/−M lines; diff in
  artifact"). This edits assistant messages, so it is restricted to turns whose thinking
  blocks Anthropic no longer requires byte-exact (not the latest assistant turn). It needs
  a provider probe before it ships.

## Tool schemas and doctrine (initial ~13K tokens)

- **31 tools, 26.7 KB (~6.7K tokens).** In the 12 sessions' post-compaction transcripts
  (2,640 calls), these were never called: trace, policy, preference_signal, dispatch,
  github, knowledge, code_nav, repo_map, agent. Together that is 8.4 KB (~2.1K tokens,
  31% of the schema bytes).
- **Deferring them is not worth it.** Tools sit at the front of the cached prefix under a
  1h breakpoint.
  - Deferring the nine saves ~2.1K tokens at cache-read price (~210 input-equivalent)
    per request, about 41K per 194-request session, or **0.2%** of that session's 20.2M
    cumulative input.
  - Turning a deferred tool on mid-session changes the tool list, which **invalidates the
    whole cache, history included**. One activation on a 100K-token history costs about
    125K input-equivalent, more than 600 requests' savings.
  - `preference_signal` and `policy` must also fire on the user's words without a
    discovery step.
  - The four already-deferred capabilities (artifact, websites, task, script) fit the
    pattern where deferral pays: large and rarely enabled. **No change.**
- **Doctrine (19.3 KB stable):** no duplicated sentences (≥ 50 characters) across the
  stable doctrine and all tool descriptions. **No change.**

## Execution continuation (why a finished plan kept going)

**Observed in this audit's own session.** After the completion report (17/19 steps
done), the runtime logged `apply_continuation` with `pending=2` at 00:46:49. Step 11 was
`blocked` (it needed your approval) and step 19 was `active`, waiting on a background
host-suite run. The apply gate counted every not-done, not-skipped item as pending, so it
re-prompted the model ("Steps from the approved plan are still pending…"). The model had
nothing actionable and reasoned and polled (a `sleep 120` that was itself promoted to a
background shell) until the run finished.

**Fix (`7f9514d6`).** Remaining items are classified before continuing:
- **actionable:** pending, or active with no background job running;
- **awaiting the user:** blocked;
- **awaiting background work:** active while a job runs.

The loop drives only actionable work. Otherwise it ends the turn with "plan paused: N
step(s) awaiting you, M awaiting background work". Background completion already wakes
the session as a new turn, with no polling. The empty-turn stall nudge uses the same
rule. Completed plans end as before.

**Not changed.** A running background *server* counts as "background work", so an
active step with only a dev server running also pauses. That is the safe direction
(idle, not spinning).

## Gateway (memcode.ai, `gateway-cloud`)

**How it works today:**
- **Volatile convention:** the first system message is stable and later ones are joined
  into the volatile half (`gateway/internal/compat/translate.go`). The gateway serves
  Anthropic through its **own fork** of the Anthropic adapter
  (`gateway-cloud/internal/providers/anthropic`), which had the same faults as the CLI's:
  - volatile in `system` ahead of the history;
  - random-order tool schemas;
  - input and cache counts frozen at `message_start`;
  - volatile silently dropped when the stable half was empty.
- **Breakpoints:** 1h on the stable system block and on the last tool, 5m on the last
  message block. If the last block is a thinking block, its breakpoint is removed and not
  moved (noted, not changed).
- **Usage:** `UsageFrom` reported cache *reads* only. Cache writes were folded into
  `prompt_tokens` with no way for the client to tell them from uncached input, and
  `prompt_tokens_details` was omitted entirely on a cold, write-only request. Reasoning
  tokens weren't reported.

**Changed (memcode.ai `78d9544c`, `a22edad0`; not deployed):**
- The CLI's Anthropic fixes, ported to the gateway upstream.
- `prompt_tokens_details.cache_write_tokens` and
  `completion_tokens_details.reasoning_tokens` in the compat usage. The CLI already
  parses both.

The compat wire convention itself is unchanged: the gateway now places the volatile half
cache-safely on its side, so no contract change is needed.

**Not changed:** the gateway's OpenAI upstream already puts volatile after the history,
and it sends no `prompt_cache_key`. That waits on the live Codex A/B below. Gemini
upstream is unchanged, as in the CLI.

## Live verification (2026-12-08)

Driven with `scripts/bench-drive.py` (memcode over stream-json), `claude -p`, and
`codex exec` 0.174.0. Every run starts in a fresh worktree at the same commit. Numbers
are provider-reported (`usage.jsonl`, Claude Code's JSON usage, Codex `turn.completed`).
"Input-equivalent" = cache read × 0.1 + cache write × 1.25 + uncached (Anthropic
pricing ratios). It describes relative cost, not subscription-quota accounting, which
neither vendor documents.

### Anthropic cache placement (Claude subscription, sonnet, 4-turn session, 2 runs each)

The workload: explain a function, list the flags, a frustrated correction (a room-mode
change, so the volatile block changes), then a one-line edit.

| Build | Requests | Cache read | Cache write | Uncached | Input-eq. per request | Turns OK |
|---|---:|---:|---:|---:|---:|---|
| before (volatile in `system`) | 15 / 14 | 221.8K / 203.2K | 19.6K / 17.8K | 147 / 145 | **3,120 / 3,053** | 4/4, 4/4 |
| all volatile after history | 13 / 15 | 175.8K / 219.6K | 12.5K / 12.8K | 8.5K / 10.0K | **3,201 / 3,197** (+3%) | 4/4, 4/4 |
| session context in prefix, per-turn facts after history | 14 / 14 | 205.5K / 207.4K | 13.6K / 14.2K | 807 / 807 | **2,741 / 2,805** (−10%) | 4/4, 4/4 |

- **Before:** the room change at turn 3 re-wrote the history (4.1K cache write).
- **Moving the whole volatile block after the history** removed that rewrite. But
  ~900 tokens of session-stable context (MEMCODE.md, memory, pointers) then went uncached
  on *every* request, which cost more than it saved. Its commit (`1a98fd77`) was
  therefore **reconsidered**.
- **The split (`0f675725`)** keeps session context in the cached prefix and trails only
  the ~60-token per-turn facts. **Verified: −10% input-equivalent per request.** Every
  run produced the same one-line diff.

The saving grows with history size: on a 100K history, each volatile change used to
cost ~115K input-equivalent.

### Task-boundary eviction (Claude subscription, sonnet, 3-turn session, 2 runs each)

The workload: read four files and summarize them (task A), then two unrelated
requests (a haiku, then Go test-naming tips). The control build is identical except
that the boundary is switched off.

| Build | Input per request after task A | Total input-eq. | Answers correct |
|---|---|---:|---|
| boundary off | 39,332 → 39,389 / 39,060 → 39,116 | 63,610 / 71,037 | 3/3, 3/3 |
| boundary on | 20,526 → 20,584 (run 2) | **46,307** (run 2) | 3/3, 3/3 |

- **Verified on run 2: −48% input per request after the boundary, and −27% to −35%
  total input-equivalent across the three turns.** The boundary's own cache rewrite cost
  2,092 cache-write tokens (the history from the first pointer on), paid back by the
  first request.
- No retrieval was needed: both later tasks were independent and nothing was re-read.
  The archive and pointers were written as designed.
- **Run 1 hit the Claude subscription's 5-hour limit mid-session** ("out of usage
  credits", resets 11:40). memcode suspended and resumed ~2.8h later on its own and
  finished the turn with the boundary already applied (20.4K history). That is a live
  check of eviction surviving a usage-limit suspension. Its numbers are excluded from
  the comparison: the cache had expired, so the 20.4K write isn't the boundary's cost.
  This benchmark consumed the subscription's 5-hour quota, so no further Claude runs
  were made.

### OpenAI/Codex cache key (Codex subscription, gpt-6.2-sol, same 4-turn workload, 2 runs each)

| Build | Requests | Cache read | Uncached | Hit rate | Input-eq. per request | Turns OK |
|---|---:|---:|---:|---:|---:|---|
| before (no key, no `session-id` header) | 19 / 21 | 73.6K / 81.5K | 193K / 287K | 27.6% / 22.1% | **10,558 / 14,061** | 4/4, 4/4 |
| `prompt_cache_key` + `session-id` header | 21 / 20 | 152.2K / 148.2K | 148K / 141K | 50.6% / 51.3% | **7,789 / 7,785** | 4/4, 4/4 |

**Verified: −36% input-equivalent per request** (cache read at 0.1×). Before the change,
most requests read only 4,224 cached tokens: the backend routed them to a host without
the prefix. With the header they read 9,600, consistently.

**Still open:** cached reads plateau at 9,600 tokens while the history grows, so the
history itself is never a cache hit on this path. The Codex CLI reaches ~89% on its own
backend, so something past the first ~9.6K tokens differs between consecutive memcode
requests. It hasn't been found yet (listed under Open items). Every run produced the same
one-line diff.

### Cross-harness, explore-only task (2 runs each)

The task: explain how token usage travels from the provider adapter to `usage.jsonl`,
naming every function. Correctness = the answer names all seven key functions.

| Harness (model) | Correct | Wall | Requests / turns | Cumulative input | Cached | Uncached | Cache write | Output |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| memcode (sonnet, claude-sub) | 7/7, 7/7 | 31s / 35s | 10 / 9 | 252K / 222K | 215K / 177K | 7.9K / 7.0K | 29K / 38K | 3.7K / 3.7K |
| Claude Code 2.1.339 (sonnet) | 7/7, 7/7 | 23s / 28s | 7 / 12 turns | 232K / 360K | 204K / 327K | 14 / 20 | 29K / 33K | 2.5K / 3.0K |
| Codex 0.174.0 (gpt-6.2-sol) | 7/7, 7/7 | 167s / 132s | 1 turn, 16 / 14 commands | 1,184K / 1,005K | 1,055K / 924K | 129K / 80K | n/a | 4.5K / 3.7K (reasoning 530 / 349) |

memcode ran the build *before* the session split, so its uncached figure includes the
~900-token volatile tail fixed since. The spread between Claude Code's two runs (232K vs
360K) is larger than the gap between memcode and Claude Code. With two runs, these
numbers are indicative only.

**Not compared yet:** memcode on gpt-6.2-sol. Without an explicit source, memcode routed
`sol` to the **gateway**, whose OpenAI project returns 403 "does not have access to
model `gpt-6.2-sol`". This is a gateway configuration issue, reported and not changed
here. The benchmark therefore attaches the Codex subscription for its own processes only
(`MEMCODE_CREDENTIALS=claude,codex` in the process environment; the user's saved
configuration is untouched).

That run also exposed a bug: the gateway's terminal verdict arrived **mid-stream** and
was retried twice, three identical 403s per turn. **Fixed** in `f2ffda5d`: mid-stream
`upstream_request_invalid` / `model_capability` are now typed 400s, terminal at once.

## Native provider compaction (plan step 17, recommendation only)

| Source | Available | Notes |
|---|---|---|
| Anthropic API key | yes, beta `compact-2026-01-12` / `compact_20260112` | the compaction block must round-trip verbatim; top-level usage excludes the compaction pass (sum the iterations); opaque, so a mid-session `/model` switch across vendors loses it |
| Claude subscription | **unconfirmed** | the OAuth path sends Claude Code's identity; whether the beta is honoured there is untested |
| OpenAI API key | yes, `/responses/compact` and `context_management.compact_threshold` | output is encrypted items; same vendor lock |
| Codex subscription | **unconfirmed** | Codex CLI compacts server-side at ~90% of the window, so the backend likely supports it, but memcode hasn't probed it |
| Gemini, compat, gateway | no native equivalent used | portable staged compaction stays |

**Recommendation:** don't adopt yet. Task-boundary eviction attacks the measured waste
without vendor lock or opaque state. If native compaction is revisited, wire it behind
the existing `NativeCompactor` seam for API-key sources only, after a live probe per
source. (The code comment previously named the Anthropic beta `compact-2026-09-04`; the
current docs say `compact-2026-01-12`.)

## Permissions: contain by default (built 2026-12-08, `docs/PERMISSIONS.md`)

Routine commands were prompting or going to the authorization judge for three
reasons:

- they needed `outside_sandbox` to read this project's own memcode state;
- "don't ask again" saved rules that couldn't match (a path-invoked `ab.sh`
  saved as `ab.sh *`);
- a compound command was matched on one part only.

Now:

- the default bash policy is Workspace containment;
- in Auto, a contained command whose effects are all local runs with no judge
  call and no prompt;
- remembered rules are per part and canonical, and are verified before "won't
  ask again" is printed.

### Replay of recorded sessions (`tools/permreport`)

5,041 bash and monitor calls from 119 sessions (last 30 days) were replayed
through the gate before (`d350bee6`) and after (`6f020374`) with the same
harness:

- a fake judge that always answers "ask";
- an approver that always approves with "don't ask again";
- saved rules loaded at session start.

| | before | after | after, own-state reads sandboxed* |
|---|---|---|---|
| prompts (all modes) | 41 | 35 | 33 |
| identical command re-prompted after "don't ask again" | 0 | 0 | 0 |
| same-head re-prompts (loose) | 12 | 11 | 11 |
| judge calls (all modes) | 126 | 118 | 114 |
| Auto: prompts | 8 | 8 | 8 |
| Auto: judge calls | 95 | 93 | 91 |
| Auto: judge calls for local work | most of 95 | **0** | **0** |
| Ask: prompts | 33 | 27 | 25 |
| LLM risk-refinement calls | 0 | 0 | 0 |

\* 33 of the 119 recorded `outside_sandbox` runs only read memcode's state for
the project; the shield now allows that, so these runs stay sandboxed.

After the change, Auto's judge calls come from three causes: outside-sandbox
runs (49), `git push` (38), and privilege (4). `git push` is newly judged
because it's tagged `vcsRemote`; before, it auto-ran as Medium. Of the
remaining outside-sandbox runs, 45 really do need to leave the sandbox: the
host test suite and bench runs that start memcode, which can't nest Seatbelt.
The remaining Auto prompts are all catastrophic. The loose same-head
re-prompts are different compounds that share a risk head (an approved
`python3 …` followed by a `python3 … | paste | awk`). They aren't repeats of
an approved command.

The first baseline measured 47 prompts and 175 judge calls. That run didn't load
saved rules at session start, which inflated it. The table above uses the
corrected harness on both sides.

### Review follow-up (same replay, after the scoping fixes)

Outside-sandbox approvals no longer persist, and saved rules no longer cover
outside runs. The replay rose to 42 prompts and 151 judge calls (Auto: 10
prompts, all catastrophic; 121 judge calls, of which 78 are outside-sandbox
runs and 0 are local work). The rise is approvals for unconfined runs that
before carried over silently: a sandboxed `go *` rule covering an unconfined
`go test`, and outside approvals from earlier sessions covering later ones.
The replay's judge answers "ask" for everything. In real use a standing
authorization lets the judge allow such runs with no prompt. The recorded host
and bench workload (26 outside runs) came from a single session.

### Live Auto session (sonnet, `memcode 0.56.24-dev+6f020374`, scratch Go repo)

`ls`, `python3 -c`, `sqlite3` on this project's `state.db` (auto `-readonly`), a
generated `gen.sh`, `go build`, `go test`, the built binary: all ran with no
prompt. The session made **0** classify or authorize calls, only 8 main-loop
requests. Every `permission_decision` note reads `sandboxed` / `execLocal`.
`touch ~/x` failed with "Operation not permitted", wasn't retried, and the
file doesn't exist.

### Judge cost (recorded usage, all projects)

The 56 recorded `classify` requests (97,574 tokens, 2.3 s average) are 2.7% of
the input+output tokens of all requests and about 19% of inference wall time.
Before this change they mixed the authorization judge with the routing judges.
The judge is now metered as its own purpose (`authorize`), and `usagereport`
reports its calls, tokens and latency separately.

### Claude Code and Codex (checked 2026-12-08)

| | Claude Code | Codex CLI | memcode |
|---|---|---|---|
| Writable by default | cwd (+ `allowWrite`) | cwd, `/tmp`, `$TMPDIR` (+ `writable_roots`) | each repo root + its git common dir, `/tmp`, `$TMPDIR`, verified toolchain stores, a private build cache (+ `allow_write` grants) |
| Stored credentials | readable unless denied by `denyRead` | readable | hidden by catalog (files, agent sockets, secret env vars); lifted per command by class |
| Protected inside writable | `.claude` settings, `.mcp.json`, shell rc files, `.git` hooks and config | all of `.git` (incl. worktree gitdirs), `.codex`, `.agents` | `.git/hooks`, `.git/config` (per-command/session grant), shell rc files; `~/.memcode` write-denied |
| Sandboxed commands run unasked | only with `autoAllowBashIfSandboxed` (default **false** since 2.1.325) | per `approval_policy` (`on-request` / `never`) | Auto: yes when every effect is local; deny, ask and catastrophic still apply |
| Needs more | per-path `allowWrite`, per-domain network prompts | `--add-dir`, escalated run with approval | `allow_write` prompt (stays sandboxed); `outside_sandbox` approvals session-only, digest-bound |
| Network | proxy, domain allowlist | off in workspace-write | **on**: not complete containment; proxy designed, not built |

Sources: code.claude.com/docs/en/sandboxing, developers.openai.com/codex/config-reference,
openai/codex#15505.

## Open items

- **Permissions: network inside the sandbox.** Workspace commands keep the
  network and can read non-shielded credentials; contained auto-allow catches
  egress only by static tagging. Options and the recommended order are in
  `docs/PERMISSIONS.md` ("Known gaps").

- **Codex path history caching.** Cache reads stop at 9,600 tokens. Find what changes
  in the request after that prefix (reasoning-item round-trip, item ids, or the trailing
  volatile message), using a captured request pair from the live run.
- **Gateway OpenAI project:** it lacks access to `gpt-6.2-sol` (403), so `sol` through
  the gateway fails for signed-in users who have no attached Codex source.

- **Full live set not run** (only the reduced set above), so there is no Aider repo-map
  comparison and no feature-task cross-harness numbers. Expand it only if a decision
  needs it.
- Cached tokens against Claude and Codex subscription limits: neither vendor documents
  how they count. This report doesn't assume cached tokens are free.
- Gateway-routed Anthropic traffic: breakpoints are placed in the gateway repository.
  From here it's measurable only via `usage.jsonl` cache splits.
- Anthropic `message_delta` on native web-search turns: the fix takes the larger of
  start/delta counts, so it is safe either way. A recorded live fixture would confirm
  that the delta carries growing input.
