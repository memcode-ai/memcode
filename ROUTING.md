# memcode — Model selection (one pin per session)

> **North star (v0.29.0, the routing removal):** there is **exactly one model per
> session**, and the **user chose it**. Nothing inspects a task's difficulty, risk, or
> cost to pick a model on the user's behalf. The pin is authoritative: what it names is
> what serves, or the turn fails with a reason.
>
> Every model-backed call in a session — main loop, plumbing, compaction, workers,
> scouts, web search — runs on the selected model **and** the selected credential source,
> captured once as an **execution binding**, or fails before anything is sent. There is
> no utility model, no cross-model fallback, and no source or gateway fallback. Anything
> that influences *which model runs* based on *what the work looks like* is routing, and
> routing is gone.
>
> Design/decision record; the **code is the source of truth**
> (`internal/config/pin.go`, `internal/llm/{llm.go,resolve.go,recover.go}`,
> `internal/provider/binding.go`, and the shared catalog `models.json`).

> **History.** A semantic ladder chose a model per turn, first server-side (2026-06 to
> 2026-08-08), then ported into the CLI. v0.29.0 deleted it: model lanes, roles, tier triples,
> BYOK steering, the $0 fundability remap, and capability substitution all went at once.
> The removal is recorded in tombstone comments at each site rather than here. If you
> find `decideLane`, `ResolveModel`, `SteerResolvedModel`, `laneFor`, or a *live* claim
> that selection prefers a vendor, it is stale — `git log` has the old designs.

## Where the model comes from

The pin resolver settles this once, at session start (`config.ResolvePin`):

| Source | Persisted? | Notes |
|---|---|---|
| `--model` / the session override | **No** | This invocation's model, not a new preference |
| Workspace (the project's memcode config) | Yes | This repo's answer |
| User store | Yes | Adopted into the workspace on first use here |
| `default_model` (catalog) | **Seeds once**, then persisted | So only one run ever consults it |

Each step is consulted only when the one above it is empty, so a session that has a pin
never re-derives one. If the seed cannot be recorded to either store, the run still works
and says so: the next run would otherwise seed again, and `default_model` legitimately
changes as models are added and retired.

The pin is a catalog **label** (`sonnet`, `glm-5p2`), never a vendor id or an alias
resolved at call time.

## What the pin governs

Everything: the main loop, plan drafting, classifiers, shrinkwrap, compaction, delegated
workers, scouts, and model-backed web search/fetch. `/model` changes it mid-session.
There are no worker-model or fallback-model policies (`agent.delegated`,
`fallback_models` are retired); `agent.explore` only sets scout concurrency.

## Sources and execution bindings

A **source** is one authenticated provider connection: the memcode gateway, a configured
endpoint, or an attached subscription/key (`claude-sub`, `codex`, `copilot`,
`grok-sub`, `ownkey:<vendor>`). Credentials live inside the source.

An **execution binding** (`wire.ExecutionBinding`) associates one explicitly selected
model with one source, and every inference call carries one. The session has its own;
an advisor question or an alternate-model plan review gets a separate,
operation-scoped binding (`scope: advisor | review`) that the user selects for that
one operation and that never touches the session's.

| Field | Meaning |
|---|---|
| `model`, `wire_model` | The selected label and the exact id sent on the wire |
| `source` | `gateway`, `endpoint`, or an attached subscription/key |
| `credential` | Which credential the source holds: `source:<name>` for a refreshing subscription token, else a one-way key fingerprint. Never credential material |
| `account` | Only where the provider exposes one (Codex `ChatGPT-Account-Id`) |
| `destination`, `capabilities` | The source's base URL, and the model's window/vision/PDF snapshot |
| `billing` | Gateway only: who pays — `byok_only` (your key for that vendor) or `credits`; sent as `memcode_billing` with `memcode_binding`, enforced by the gateway |
| `scope` | `""` for the session, or the operation it authorizes |

- **One selector.** `/model`, `/advisor` and "Review with another model" open the same
  selector: one row per model **per source that can serve it**, showing the model, its
  provider and the source. Enter selects; Escape cancels and changes nothing. Typed
  forms: `/model <model> [source]`, `/advisor [model [source]] [question]`.
- **No preferences.** A model selected without a source binds only when exactly one
  connected source can serve it. A subscription plus the gateway, or Codex plus
  Copilot, is ambiguous and refused (`ErrAmbiguousSource`) until you choose; no order or
  priority ever decides.
- **Persistence.** The session binding is saved as `execution_binding` in the workspace
  config and restored on the next start only if the source still matches; otherwise every
  model call is refused until you choose again. A first start with no saved binding binds
  the remembered model only if one source can serve it, and saves that.
- **Enforcement.** Before dispatch, the provider re-resolves the bound source and compares
  its live identity (credential, account, destination, wire model) with the binding; the
  final connection checks the outbound request again. A swapped key, detached
  subscription or changed model is refused with zero requests sent. `/login` and
  `/logout` never move an existing binding.
- **On the wire.** The binding's identity is stamped on every outbound inference
  request; a guard in the HTTP transport (`provcore.Guard`) verifies destination,
  account header and the model the request actually names on **every** attempt —
  each SDK retry and each redirect hop — and refuses a mismatch before it is sent.
  Subscription credentials are identified by source and account, so token refresh is
  fine but a re-auth as a different account (Claude: Claude Code's account uuid; Codex:
  its account id) is refused rather than silently serving the binding.
- **Diagnostics (opt-in).** `MEMCODE_INFERENCE_DIAG=1` appends one JSON line per
  outbound inference request to `~/.memcode/diagnostics/inference.jsonl` (or set it to
  a file path): context id, scope, purpose, source, provider, selected model, wire
  model, the model actually sent, host and path, and whether it was sent or refused.
  Never headers, query strings, bodies or credentials.
- **Side channels.** Web search/fetch ride the bound source (its own web tools, on the
  bound model — never an adapter default — or the gateway when the binding *is* the
  gateway) or refuse. Web fetch then falls back to a
  plain local HTTP fetch.
- **Detached and scheduled work.** A background agent, a dispatch and an autonomy
  delegate are spawned with the parent's binding (`MEMCODE_BIND_MODEL` /
  `MEMCODE_BIND_SOURCE`); the child binds exactly that or refuses to start. An
  automation records one runtime and one model (a new one takes the creating session's
  binding); a run resolves exactly those or is blocked — there is no preference list,
  default model, or runtime fallback (`runtime.fallback` and multi-entry
  `runtime.allowed` are refused).
- **Gateway enforcement.** Every gateway request — turns and web search/fetch — carries
  the binding claim (`memcode_binding`: context id, model label, source, payer and the
  one-way fingerprint of the token it authenticates with) and `memcode_billing`. The
  gateway refuses any mismatch: a different model (`binding_model_mismatch`), a payer
  other than the bound `byok_only`/`credits` (`binding_payer_mismatch`), another
  credential (`403 binding_identity_mismatch`), a malformed claim (`binding_invalid`).
  A `byok_only` side channel runs on the user's own key or refuses — never credits.
  `/v1/advisor`, which answered on a model the gateway chose, is retired (410). A BYOK
  key failure stops the turn — there is no "retry on credits" card.
- **Retired model names refuse.** A retired label (catalog `aliases`) is never served
  as its replacement, client- or gateway-side: binding it, or sending it to the gateway,
  fails naming the replacement to select (`model_retired`).
- **Unattended runs bind explicitly.** Autonomy wakes run on the agent's
  `agents.<id>.model` / `source` in `gateway.yaml`, else the user's selected model on its
  single serving source; with no selection they refuse. A selected subscription that
  does not resolve is never replaced by an exported API key, and no source has a default
  model.
- **Usage limits suspend, then resume on the same binding.** See
  [Usage limits and suspension](#usage-limits-and-suspension). Nothing reissues a
  limited call on other credentials, models or payers.

## Capability gaps refuse, they do not substitute

Pasting a screenshot at a model without vision, a PDF at a model without document input,
or a prompt past the window is a **visible refusal that names the fix**
(`capabilityCheck`). This used to substitute a capable model silently, which moved the
turn onto a model the user never chose and never saw. That was routing wearing a
different hat.

## Failures retry the same model only

On an infrastructure-class failure (5xx, transport, timeout, 429) with nothing emitted,
the Runner retries the **same call on the same model and source** after a backoff
(`internal/llm/recover.go`), and surfaces the error naming the model when the retries are
spent. The catalog's per-model `fallback` chains are no longer walked by the CLI.

Errors with their own policy never retry: billing/entitlement, BYOK key failures,
auth/sign-out, requests we malformed (4xx), usage windows / credit and quota walls (see
below), and context overflow (compaction handles it, then retries).

Retries are bounded per layer and do not multiply: the SDKs' own retries are off; the
adapter retries only transient classes (rate limit, overload, transport) with a
Retry-After of at most 60s; a silent stream (`StreamStallError`, after the 3-minute
first-event or 5-minute inactivity bound) gets exactly one same-call retry in the
runtime and none in the adapter or the Runner.

## Usage limits and suspension

Provider failures are classified once (`provcore.Classify`, `internal/providers/provcore/limits.go`)
into: temporary rate limit, subscription usage limit, exhausted credits, insufficient
quota, auth, overload, timeout, permanent. Structured metadata wins over prose:

- **Codex / OpenAI:** body `usage_limit_reached` with `resets_at` (epoch s) or
  `resets_in_seconds` and `limit_window_minutes`; the `x-codex-{primary,secondary}-*`
  window headers (`used-percent`, `reset-at`, `reset-after-seconds`, `window-minutes`)
  and `x-codex-credits-*`; `insufficient_quota`; SSE `error`/`response.failed` events.
- **Anthropic / Claude:** `anthropic-ratelimit-unified-status: rejected` with
  `-representative-claim` (`five_hour`, `seven_day`, `seven_day_<model>`), `-reset`,
  the per-window `-5h-reset`/`-7d-reset`, overage status; `retry-after`; `error.type`.
- Prose (`"You've hit your limit"`, `usage_limit_reached`, `credit balance is too low`) is
  only the fallback.

A bound source's limit becomes `provider.ErrQuotaExhausted` carrying the class, window,
reset time and credits note. When the provider reported a reset, the runtime
(`agent/runtime/suspend.go`) prints one line —
`■ You've hit your 5-hour limit · resets 3:40pm (Asia/Saigon) · out of usage credits` —
the status row switches from "Thinking…" to the reset time, and the call parks on a
cancellable timer (zero model calls, no polling). At the reset it re-issues the same call
from the same history: completed tool calls are never repeated. A later refusal's reset
is honored; a reset that stops moving forward (3 times) or a limit with no reset time
stops the turn with the notice — memcode never invents a reset. Esc cancels the wait.

The usage gate (`provider/usagegate.go`) publishes a known reset per bound credential
(source + credential + account; model-scoped windows add the model), in memory and under
`~/.memcode/usage-limits/`, so sub-agents, other sessions and daemon jobs on the same
credential wait locally instead of re-hitting the provider. While suspended, the history
and a `suspended.json` marker are saved in the session directory; reopening the session
(`--continue`, `/resume`) waits out the remainder and continues the outstanding work.

## Execution has no cumulative call limit

There is no tool-call or iteration cap on chat, auto, allow-all, plan execution,
sub-agents or jobs: work runs until it is complete, the user interrupts, an unrecoverable
error or a needed decision stops it, or a usage limit suspends it. Pathological loops are
detected by evidence (`agent/runtime/loopguard.go`): the identical call returning the
identical result 6 times, the identical failing call 4 times, or 40 batches that only
cycle through already-seen (call, result) pairs. The first detection nudges the model;
the second stops the turn. The guard is context-aware: a successful edit or patch resets
the evidence (test → fix → test is verification, not a loop), and identical checks that
each took real time (≥5s: polling, builds, test runs, CI watches) are judged by wall-clock
time with no change — nudged after 30 minutes, stopped after a further 2 hours — rather
than by count. Plan/research rounds and the plan reviewer have no budget either: research
ends when the reflection judges the evidence sufficient, the reviewer when it records a
verdict. The only execution budget is an explicit, user-approved one (the gateway
personal agent's delegation policy `max_actions_per_period`). Context compaction is
unrelated and unchanged.

## The gateway serves; it does not choose

The gateway is a **metered serving endpoint**, deployed separately from this repo.

- **Strict label gate.** `model` must be a live, servable catalog label. Vendor ids,
  `auto`, and typos are `400 unknown_model`; retired names are `400 model_retired`.
- **Typed errors, no absorbs.** `413 context_overflow`, `400 model_capability`,
  `422 byok_key_failed`, `402 insufficient_credits` / `subscription_required` /
  `account_locked`, `400 upstream_request_invalid` for a provider 4xx we caused, `502`
  for genuine upstream trouble. It never reroutes a request to a different model in
  either direction.
- **Enforcement stays server-side.** Auth, entitlement, BYOK key injection, metering,
  rate limits. The client stops doomed requests early as a courtesy; the gateway is what
  actually holds the line.
- **The control plane.** `GET /v1/models` serves every fact selection reads: labels,
  vendor identity, capabilities, windows, BYOK coverage, credits state. Anything new the
  client needs gets added there explicitly, never smuggled back into gateway routing.

## Legacy (unbound) clients: the migration policy

Every memcode CLI released before execution bindings, and every third-party
OpenAI-compatible client, sends requests WITHOUT `memcode_binding`. They are served
only during an announced migration window (`gateway/internal/server/binding.go`):

- Allowed while `MEMCODE_ALLOW_UNBOUND` is on (default on). Every unbound response
  carries `Deprecation: true`, `Sunset: Mon, 01 Mar 2027` and a deprecation link.
- The legacy payer lanes `""` / `byok_preferred` (the user's key when on file, else
  credits) exist only on this path. A bound request can never use them, and nothing on
  the legacy path relaxes a bound request's validation.
- Retired model names (aliases) are refused for everyone, legacy included — CLIs up to
  v0.50.0 that still send `gpt-oss-120b` for helper calls get `model_retired` naming
  `haiku`.
- `/v1/advisor` answers 410. The `vllm` backend tag is still accepted client-side for a
  gateway that has not been redeployed.

Removal: release the binding CLI; once unbound memcode traffic is zero for 30 days (or at
the sunset), set `MEMCODE_ALLOW_UNBOUND=0` (unbound → `400 binding_required` naming the
upgrade); then delete the unbound branch, the `byok_preferred` lane and the `vllm` tag,
and unmount `/v1/advisor` one release later.

## Endpoint and local backends

With `MEMCODE_ENDPOINT_URL` (or Ollama, LM Studio, any OpenAI-compatible server), the
endpoint's configured model is the session model and the pin chain is not consulted. The
same one-model-per-session rule holds; it is simply the endpoint that names it.

## The rule, restated

> The selected model, on the selected credential source, serves every call — or the call
> fails before it is sent.

If a change would let memcode run a turn on a model the user did not choose, because of
something about the *task*, it is reintroducing routing.
