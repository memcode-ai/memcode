# Context compaction — BUILT 2026-06-10

Status: **SHIPPED (CLI), 2026-06-10.** Auto-compaction + manual `/compact` are
live. memcode used to send the FULL append-only `ChatState.messages` every turn;
now, at a safe turn boundary, when the estimated prompt exceeds the budget, the
older turns are summarized into a warm block and only the last ~8 turns stay raw.

**The budget is window-RELATIVE and graduated, never a magic constant.** Every
conversation call passes through a shared pre-dispatch context gate
(`internal/agent/runtime/context_budget.go`) that projects full request usage
(composed system instructions, tool schemas fingerprinted by full definition,
messages, newly appended tool results, steering notes, reasoning/signature
blocks, provider-calibrated token ratios, reserved output budget, and safety
margin) against the serving model's effective context budget:

- **< 70%** (`prune_pct`): normal operation; message prefix untouched for prompt-cache hits.
  One exception: at a new user turn, once the transcript passes about half of the
  compaction budget (`earlyEvictTrigger`), stale tool results beyond the newest 8–32
  are replaced by artifact pointers (cross-turn early eviction).
- **70–80%**: safely prune superseded duplicate reads and offload recoverable tool outputs to persistent session artifacts.
- **80–85%** (`compact_pct`): proactively compact at safe boundaries when hysteresis (`min_gain_pct`, default 15%) confirms real regrowth and recoverable head tokens.
- **85–90%** (`require_pct`): mandatory compaction before further model requests across chat, reflection, research, planning, synthesis, continuations, and subagents (including verified ID-complete intra-turn compaction `PlanIntraTurn` for marathon single-turn runs).
- **> 90%** (`hard_cap_pct`): spill oversized individual blocks to lossless session artifacts and block requests that cannot fit before provider dispatch, keeping reactive `ErrContextOverflow` recovery strictly as an emergency fallback.

A second, older trigger also runs at the start of each user turn
(`compactIfNeeded`): it compares the **uncalibrated, messages-only** estimate against
`compactBudget()` (80% of the window, or of the serving lane's input budget), with a
back-off that requires 20% regrowth since the last compaction. The ladder above uses the
calibrated full-request projection, so on a calibration ratio near 1 the ladder fires
first and this trigger is a backstop. See docs/EFFICIENCY_AUDIT.md for why they aren't
merged yet.

**Task boundary** (`taskboundary.go`): when a new user turn starts after the previous
task finished, its tool outputs are moved out of context before the new message is
appended. This is deterministic and makes no model call. The previous task counts as
finished when:
- the last message is the assistant's final text;
- the turn didn't fail;
- no todo is open;
- no background job is running;
- no usage-limit suspension is pending;
- the session isn't in plan, research or apply mode.

The new message must also read as independent: no continuation opener ("also", "no,",
"go ahead", …), no back-reference ("it", "that", "the test", …), at least five words, and
no file or identifier that the earlier tool calls touched. The pass runs only when at
least 4K tokens of tool output are inline.

Before anything is replaced, the full transcript is archived to
`sessions/<id>/history/NNN-task-boundary.json`. Non-read outputs are saved as artifacts,
and read outputs point at their file. Prose, decisions and tool calls stay word for word,
and the new turn gets a one-line note naming the archive.

Thresholds are configurable via `config.json` (`context`) and `MEMCODE_CONTEXT_*`
env vars; `MEMCODE_COMPACT_BUDGET` (`off` disables proactive compaction) and
`MEMCODE_CONTEXT_SOFT_CAP` remain supported:

```json
{
  "context": {
    "prune_pct": 70,
    "compact_pct": 80,
    "require_pct": 85,
    "hard_cap_pct": 90,
    "min_gain_pct": 15
  }
}
```

Environment variable overrides (validated and clamped to safe non-decreasing bounds):
- `MEMCODE_CONTEXT_PRUNE_PCT` (default `70`)
- `MEMCODE_CONTEXT_COMPACT_PCT` (default `80`)
- `MEMCODE_CONTEXT_REQUIRE_PCT` (default `85`)
- `MEMCODE_CONTEXT_HARD_CAP_PCT` (default `90`)
- `MEMCODE_CONTEXT_MIN_GAIN_PCT` (default `15`)
- `MEMCODE_CONTEXT_SOFT_CAP` (optional token ceiling lowering the effective budget)
- `MEMCODE_COMPACT_BUDGET` (`off` / `0` disables proactive compaction while retaining the hard physical window gate; positive integer sets a soft pre-turn compaction threshold)

## Compaction lifecycle, model selection, staged handoff & artifacts

- **Model selection, reasoning & output budget**: `llm.Compact` runs on the session's
  **pinned primary model** (not the lightweight classifier utility model) with
  `EffortMedium` (`EffortLow` when the session uses low/off) and a `12,288`-token
  output ceiling (scaled safely on small custom windows) so multi-hour autonomous
  tasks retain architectural decisions, verification status, and constraints.
- **First-class `CompactionPhase` lifecycle**: `Session.CompactionState()` tracks
  `running` → `completed` | `cancelled` | `failed` (`Stage`, `TotalStages`,
  `BeforeTokens`, `AfterTokens`, `BeforePct`, `AfterPct`). While running, the TUI
  status row renders `"Compacting context…"` (or `"Compacting context (k/N)…"`
  during multi-stage runs) while keeping the active transaction, mid-turn steering
  drain, and `Esc` cancellation active; manual `/compact` refuses concurrently
  while a foreground turn owns the conversation. Candidate history is built on a
  deep clone, validated via `compaction.ValidateHistory` (role order + closed
  `tool_use`↔`tool_result` IDs), and installed atomically — leaving the original
  context untouched on cancellation or error. Completion emits before/after tokens
  and `ctx %`.
- **Staged chronological summarization**: when `head` exceeds the compactor model's
  verified effective input budget (`ProjectRequestUsage`), `stagedCheckpointStrategy`
  partitions `head` chronologically (`PartitionForStagedSummary`, up to 6 stages)
  and carries rolling stage summaries forward rather than dropping middle turns.
- **Immutable `0600` artifact & structured payload preservation**: oversized,
  evicted, or compacted non-`read_file` tool outputs (both flat text and structured
  `ContentBlocks` such as images/PDFs/MCP blocks) are written via temp-file +
  hard-link with `0600` file permissions inside `0700` session directories
  (`sessions/<id>/artifacts/` and `reports/`), indexed on resume so prior `001-*`
  files are never overwritten. If persistence fails (`PreserveIfUnsaved`), inline
  payloads remain in memory rather than discarding the only recoverable copy.
- **Provider-native compaction status (`NativeCompactor` seam vs adapters)**:
  `NativeCompactor` (`internal/agent/runtime/compact.go`) defines the extension
  interface under the single `Session` orchestrator, with automatic fallback to
  `stagedCheckpointStrategy`. **Live Anthropic (beta `compact-2026-01-12`, edit `compact_20260112`) and OpenAI
  (`/responses/compact`) provider adapters do NOT currently implement
  `NativeCompactor`** — their server-returned compaction blocks/encrypted items are
  vendor-opaque (breaking mid-session `/model` switches across vendors and
  unsupported on several gateway/subscription/compatible transports), so all
  production providers currently execute the portable `stagedCheckpointStrategy`.

## Where it lives (built)

- `internal/agent/compaction/` — PURE core: `EstimateTokens`, `EstimateRequestTokens`,
  `Plan` (user-turn split), `PlanIntraTurn` (ID-verified closed tool-step split),
  `Render` / `RenderBounded` (compactor-budget-bounded transcript preserving saved
  artifact references), `EvictStaleToolResultsOpts`, `CountTurns`.
- `internal/agent/runtime/context_budget.go` & `compact.go` — shared pre-dispatch
  `prepareRequestContext` projector + graduated ladder, provider `TotalInput()`
  calibration (cache-inclusive without downstream double-counting), lossless
  session artifact persistence (`sessions/<id>/artifacts/` and `reports/` so
  effectful tools never need re-running to inspect compacted output), compactor
  request budget verification, and deterministic `[AUTHORITATIVE OPERATIONAL STATE]`
  attachment preserving active task, todos, steering, subagents, scratchpad,
  authorization, and queued requests independently of the LLM summary.
- `compact` mode + `compactDoctrine` in `internal/doctrine/prompts.go` (the
  compactor prompt is composed client-side by the doctrine composer, like every
  other mode).
- TUI: `/compact` slash command (`internal/vxui`).
- `events.KindContextCompacted`, `sessionlog.KindCompaction`.

## Cold-layer recall (the post-compaction "where did that go?" question)

Compaction NEVER touches the cold layer: `sessions/<id>/events.jsonl` in the project's state folder
keeps growing append-only, so the full history survives on disk. The synthetic
summary turn signposts this — it tells the agent that raw older turns are
retrievable via `memcode{command:"session", target:"search", query:"…"}` (the
same shape as reading a code file it doesn't have in context). **Known gap
(deferred 2026-06-10):** raw tool OUTPUT is not in the canonical log (the "not a
stdout landfill" doctrine), so exact older tool output isn't recoverable beyond
what the summary captured.

### Forward path — selective EVIDENCE capture (backlog, NOT full stdout)

The decision (Tim, 2026-06-10): do **not** persist raw tool output — huge noisy
logs, secret-leak surface, junk search hits, and it would make compaction less
valuable (a stdout landfill). Instead, when dogfooding proves a real recall miss,
add a fourth, curated layer:

```
hot      = recent raw turns
warm     = compacted session summary
cold     = searchable durable memory (asks / answers / decisions / commits / $-output)
evidence = optional CURATED snippets (later)
```

`evidence` = compact records written ONLY when the agent used an output to make a
decision — decision-relevant snippets, capped + redacted + searchable, kept
SEPARATE from the canonical asks/answers/decisions log. Shape:

```json
{ "kind": "evidence", "source": "test", "command": "go test ./...",
  "summary": "provider tests failed due to undefined LaneRole",
  "snippets": ["undefined: LaneRole", "internal/provider/lane.go:42"],
  "paths": ["internal/provider/lane.go"] }
```

Gate: build this only if dogfooding shows the warm summary + cold search actually
fail to recall something load-bearing. Until then, ship as-is.

## Original design notes (for reference)

memcode sends the FULL append-only `ChatState.messages` every turn — no
compaction. Prompt caching makes resends cheap but the window still fills, so long
sessions drift off the cheap lane to Anthropic. It pays off on any backend (a long
Anthropic-only session also dies at its window limit without it).

## Three layers

```
hot    recent raw turns + current task + active file/tool context  (kept verbatim)
warm   structured session summary (compacted older turns)          (BUILD THIS)
cold   episodic session log (sessions/ in project state) — durable recall (exists)
```

The model sees: doctrine + current objective + warm summary + retrieved memories
+ recent raw turns + current context pack + user request. NOT the whole transcript.

## Trigger (start simple)

Compact at a safe boundary (before accepting a new user turn) when the estimated
prompt approaches the **active model's window** (leave output/tool headroom). The
cheap lane (glm-5p1) is 202K and Anthropic is 1M, so spilling is rare — but a long
session still compacts to stay cheap and fast. Coarse is fine.

## What gets compacted

- Keep the **last ~6–10 exchanges raw**.
- Summarize older turns into a structured block: objective · current plan · files
  inspected · files modified · key decisions · rejected approaches · constraints ·
  failing tests/errors · open questions · session user-preferences.
- **Tool outputs compact most aggressively** — raw grep/test/build output bloats fast.

## Hard rules

1. **The compactor rides the session's primary pinned model (with medium reasoning
   effort and a 12K output ceiling).** Multi-hour autonomous runs accumulate subtle
   architectural invariants, verification states, and rejected approaches that a
   tiny classifier flash model drops; compaction runs rarely (<1% of calls), so
   checkpoint fidelity wins over saving a few cents.
2. **Staged chronological handoff over lossy clipping.** When `head` exceeds a
   compactor's effective window, `stagedCheckpointStrategy` partitions `head`
   chronologically into verified window-fitting stages rather than dropping middle
   turns. An optional `NativeCompactor` seam supports server-native compaction
   where portable while keeping one `Session` orchestrator.
3. **First-class `CompactionPhase` lifecycle & atomic swap.** Live status reports
   `"Compacting context…"` (or stage progress) while preserving the active
   transaction, mid-turn steering, and `Esc` cancellation; candidate history is
   validated (`ValidateHistory`) on a deep clone and installed atomically, leaving
   original history untouched on failure or cancellation.
4. **Tool-use adjacency and lossless `0600` artifacts are sacred.** Never split a
   `tool_use` from its `tool_result`. Non-`read_file` outputs (text and structured
   `ContentBlocks`) are persisted as immutable `0600` files in `0700` session dirs
   with resume-safe sequence indexing, and inline payloads are retained if
   persistence fails.

## Surface + telemetry

- Manual `/compact` command.
- `/context` shows the window fill (latest provider-reported input), the estimated
  composition of the next request, cached vs uncached input, request counts, and the
  compaction / artifact-eviction history; `--detail` reads `sessions/<id>/usage.jsonl`.
- Telemetry: `raw_history_tokens`, `summary_tokens`, `compacted_turns`,
  `context_after_compaction`.

## Tests (the point of doing it carefully)

- Old turns are removed from the assembled prompt, but their FACTS survive in the
  summary.
- No tool_use/tool_result adjacency is ever broken by compaction.
- Compaction only fires at safe boundaries.

## Sequence

Compaction is **substrate-independent** — it shrinks the prompt regardless of which backend
serves the turn (Fireworks or Anthropic). It is a permanent part of the runtime, not gated on
any inference rollout.
