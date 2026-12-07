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
Saved `agent.delegated` / `agent.explore` model policies no longer redirect workers;
`agent.explore` still sets scout concurrency.

The one user-directed exception is **"Review with another model"** on the plan approval
card: the model the user names there runs that single critique on its own fork, bound
to its own credential source, and nothing else. (The `/advisor` second opinion is likewise an
explicit user action; the gateway chooses its model.)

## The execution binding

The first model call binds the pin to one credential source
(`wire.ExecutionBinding`, `provider.Binder`), and that snapshot is reused unchanged for
the rest of the session and copied into every fork:

| Field | Meaning |
|---|---|
| `model`, `wire_model` | The selected label and the exact id sent on the wire |
| `source` | `gateway`, `endpoint`, or an attached subscription/key (`claude-sub`, `codex`, `copilot`, `ownkey:<vendor>`, …) |
| `credential` | Which configured credential serves it: `source:<name>` for a refreshing subscription token, else a one-way key fingerprint. Never credential material |
| `account` | Only where the provider exposes one (Codex `ChatGPT-Account-Id`); not required elsewhere |
| `destination`, `capabilities` | The source's base URL, and the model's window/vision/PDF snapshot |

- **Default source.** `/model <model>` binds the ONE attached subscription/key of the
  model's vendor (attaching it was your consent that its models serve on it), else the
  base connection (the gateway, or the configured endpoint). Two attached sources of
  one vendor (Codex and Copilot) are ambiguous: the call is refused until you name one;
  list order never decides. API-key endpoints and exported keys bind by credential
  identity; no account id is needed.
- **Explicit source.** `/model <model> <source>` names the source (e.g. `copilot` instead of
  `codex`) and is persisted as `execution_binding` in the workspace config. On the next
  start it is restored only if the source still matches; otherwise every model call is
  refused until you choose again with `/model`. A different `/model` pick replaces it.
- **Enforcement.** Before dispatch, the provider re-resolves the bound source and compares
  its live identity (credential, account, destination, wire model) with the binding;
  the final connection checks the outbound request again. Any mismatch — a swapped key,
  a detached subscription, a changed model — is refused with zero requests sent.
  `/login` and `/logout` re-derive a default binding; an explicit one is never moved.
- **Side channels.** Web search/fetch ride the bound source (its own web tools, or the
  gateway when the binding *is* the gateway) or refuse; they never borrow other
  credentials. Web fetch then falls back to a plain local HTTP fetch.
- **Quota exhaustion stops the turn.** A subscription or key that hits its usage window
  is reported with its reset time; the turn is not reissued on memcode credits.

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
