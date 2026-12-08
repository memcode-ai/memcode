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

## How the numbers were taken

| Source | What it measures | Exact or estimated |
|---|---|---|
| `internal/agent/runtime/context_sizes_test.go` | bytes per request component through the real doctrine composer, tool registry and each provider's real encoder | bytes exact, tokens ≈ bytes/4 |
| `internal/agent/runtime/context_fixtures_test.go` | what the next request carries after an unrelated task, and after suspend/restart | bytes exact (scripted provider) |
| `tools/usagereport` | per-session requests, input, cache, re-reads, re-runs | exact from `usage.jsonl`; **reconstructed** for sessions recorded before it existed |
| `scripts/efficiency-live.sh` | the 3-task × 3-run live set across memcode, Claude Code and Codex | **not run yet** (see Open items) |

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
| Caching: Anthropic | **incorrect → fixed** | defects 10–11; 1h breakpoints on doctrine and tools are right |
| Caching: OpenAI / Codex | **opportunity → fixed** | placement was right; cache key added (effect unmeasured live) |
| Caching: Gemini | **inefficient** | volatile merged into the system instruction; no safe move found yet |
| Caching: compat / gateway | **insufficient evidence** | the gateway places its own breakpoints (other repo); measurable only via `usage.jsonl` going forward |
| Eviction and compaction | **inefficient** | finished tasks ride along word for word until 50% / 80–85%; two triggers on different scales (below) |
| Explore and workers | **opportunity** | fresh context and spill-to-disk are right; no shared read registry, so re-reads are counted but not prevented |
| Tools | **keep** | 31 schemas (6.7K tokens) cached at 1h; deferred capabilities stay hidden |
| Retrieval (code_query, repo_map, LSP, ripgrep) | **insufficient evidence** | the Aider repo-map comparison needs the live explore task; no vector DB without a measured gain |
| Agent loop | **opportunity** | 12–84 main requests per user turn in heavy sessions; each re-sends the full history (cached where placement allows) |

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
2. **Done:** Anthropic volatile placement and schema determinism (10–11). This is the
   largest per-request saving on the most-used source.
3. **Proposed, needs approval: task-boundary eviction** (design below). Targets the
   biggest measured waste: tens of thousands of tokens of finished-task output on every
   request of the next task.
4. **Done, unmeasured:** OpenAI/Codex cache key (12).
5. **Proposed:** a read registry shared between parent and scouts (return "unchanged
   since <request>, see artifact X" for a repeat read of an unchanged file). Needs the
   live re-read numbers first.
6. **Proposed:** Gemini volatile placement. Options: carry it inside the first
   `functionResponse` of the final turn, or accept the cost. Needs a Gemini 3.x live probe.
7. **Deferred:** merging the compaction triggers (see above).

## Proposed: task-boundary eviction (plan step 16, for approval)

**Problem.** A new request after a finished task carries that task's tool output word for
word (fixture: 41K tokens; selector fix: ~200K inherited).

**Rule.** At the start of a user turn, if the previous task is finished (todo list
empty or all done, no running background job or monitor, last turn ended `end_turn`
without an error), replace *every* tool result from before this turn with its artifact
pointer. Use the existing `EvictStaleToolResultsOpts` + artifact spill with keep = 0 for
pre-boundary turns. No model call is made. User and assistant prose, decisions, and the
tool calls themselves stay word for word, so the model still sees what was done and can
re-read anything through the pointer.

**Cost and trade-off.** It rewrites the history prefix once at the boundary: one cache
write of the remaining (much smaller) history instead of reads of the larger one.
- Break-even on Anthropic: evicting E tokens of a history H saves 0.1·E per later request
  and costs one write of (H−E) at 1.25 instead of a read at 0.1.
- For the fixture (E≈41K, H≈45K): saves ~4.1K input-equivalent per request and costs
  ~4.6K once. It pays back on the second request of the new task.
- For the selector case (E≈150K): it pays back on the first.

It must **not** fire mid-task (open todos), in plan or apply mode, or when the new
message refers back ("also…", "now run the tests", a follow-up within the same todo list).
A misjudged boundary costs one pointer re-read, not lost information.

**Measure.** The unrelated-tasks fixture asserts task B carries < 5 KB of task-A results,
and `usage.jsonl` shows cumulative input before and after on the live set.

**Not built.** Waiting for approval.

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

## Open items

- **Live set not run.** `scripts/efficiency-live.sh` is ready. It costs real
  subscription usage and hours of wall time, and the Codex CLI isn't installed on this
  machine. Without it there are no correctness or spread numbers, no cross-harness
  comparison, no before/after cache-read measurement for fixes 10–12, and no Aider
  repo-map comparison.
- Cached tokens against Claude and Codex subscription limits: neither vendor documents
  how they count. This report doesn't assume cached tokens are free.
- Gateway-routed Anthropic traffic: breakpoints are placed in the gateway repository.
  From here it's measurable only via `usage.jsonl` cache splits.
- Anthropic `message_delta` on native web-search turns: the fix takes the larger of
  start/delta counts, so it is safe either way. A recorded live fixture would confirm
  that the delta carries growing input.
