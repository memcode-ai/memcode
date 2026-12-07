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
- **Gateway enforcement.** A request carrying `memcode_binding` must name its payer
  (`byok_only` or `credits`) or the gateway refuses it; it serves exactly the requested
  model. Gateway web search/fetch run on exactly the requested model's vendor and
  model, or refuse (no default-vendor fallback); `/v1/advisor`, which answered on a
  model the gateway chose, is retired (410). A BYOK key failure stops the turn — there
  is no "retry on credits" card; switching payer is a new selection.
- **Quota exhaustion stops the turn.** A subscription or key at its usage window is
  reported with its reset time; nothing reissues it on other credentials.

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
auth/sign-out, requests we malformed (4xx), and context overflow (compaction handles it,
then retries).

## The gateway serves; it does not choose

The gateway is a **metered serving endpoint**, deployed separately from this repo.

- **Strict label gate.** `model` must be a servable catalog label. Vendor ids, aliases,
  `auto`, and typos are `400 unknown_model`.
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

## Endpoint and local backends

With `MEMCODE_ENDPOINT_URL` (or Ollama, LM Studio, any OpenAI-compatible server), the
endpoint's configured model is the session model and the pin chain is not consulted. The
same one-model-per-session rule holds; it is simply the endpoint that names it.

## The rule, restated

> The selected model, on the selected credential source, serves every call — or the call
> fails before it is sent.

If a change would let memcode run a turn on a model the user did not choose, because of
something about the *task*, it is reintroducing routing.
