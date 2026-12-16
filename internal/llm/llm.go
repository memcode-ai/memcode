// Package llm is the metered model-execution gateway: the ONE path every model
// call goes through. Calling a model directly via provider.Complete/Stream is
// banned (a guard test enforces it) — instead callers hold a *Runner and pass a
// Purpose, so token/cost accounting (and, later, latency, route metadata, cost
// guardrails, and learning metrics) is automatic and impossible to bypass.
//
// Architecture: provider (wire) → Runner (meters every call) → Ledger (one shared
// record) → /cost, /route, guardrails, learning. One Runner per top-level session;
// sub-agents share it, so their spend lands in the same Ledger with no manual
// rollup.
package llm

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/wire"
)

// Purpose labels WHY a model call was made, so cost/latency can be attributed per
// kind of work (and a future router can learn which purposes Haiku handles well).
type Purpose string

const (
	MainLoop   Purpose = "main_loop"  // the executive turn loop
	Reflect    Purpose = "reflect"    // plan-mode reflection gate
	Review     Purpose = "review"     // cross-model plan critic (a 2nd cheap model reviews the draft)
	Synth      Purpose = "synth"      // plan synthesis
	Explore    Purpose = "explore"    // read-only scout sub-agent
	Agent      Purpose = "agent"      // first-class delegated sub-agent (agent tool: any tier, read-only or mutating)
	Classify   Purpose = "classify"   // cheap routing/safety classifier
	Authorize  Purpose = "authorize"  // the shell authorization judge (did the user authorize this command?)
	Predict    Purpose = "predict"    // next-step prediction
	Learn      Purpose = "learn"      // claim/knowledge extraction
	Compact    Purpose = "compact"    // context compaction
	Shrinkwrap Purpose = "shrinkwrap" // one-time MEMCODE.md instruction compression (own concern, not compaction)
	Advisor    Purpose = "advisor"    // a user-requested second opinion on its own operation-scoped binding
	Web        Purpose = "web"        // server-side web search / fetch side call on the bound model
	Other      Purpose = "other"      // unlabelled — still counted
)

// Stat is an aggregate of usage + estimated cost (total or per-purpose).
type Stat struct {
	Calls                          int
	In, Out, CacheRead, CacheWrite int
	Reasoning                      int // subset of Out — never add it to Out again
	USD                            float64
	// Unpriced counts calls whose serving source had no authoritative price:
	// their tokens are in the totals, their dollars are NOT in USD.
	Unpriced int
}

func (s *Stat) add(r wire.Response, usd float64) {
	s.Calls++
	s.In += r.InputTokens
	s.Out += r.OutputTokens
	s.Reasoning += r.ReasoningTokens
	s.CacheRead += r.CacheReadTokens
	s.CacheWrite += r.CacheWriteTokens
	s.USD += usd
	if r.Unpriced {
		s.Unpriced++
	}
}

// TotalInput returns the total input tokens seen by the model across all
// disjoint categories: uncached input + cache reads + cache writes.
func (s Stat) TotalInput() int {
	return s.In + s.CacheRead + s.CacheWrite
}

// CacheUtilization returns the percentage (0-100) of TotalInput served from cache.
func (s Stat) CacheUtilization() float64 {
	return CacheUtilization(s.In, s.CacheRead, s.CacheWrite)
}

// CacheUtilization computes CacheRead / (In + CacheRead + CacheWrite) as a
// percentage (0-100), returning 0 when total input is zero.
func CacheUtilization(in, cacheRead, cacheWrite int) float64 {
	tot := in + cacheRead + cacheWrite
	if tot <= 0 {
		return 0
	}
	return float64(cacheRead) * 100 / float64(tot)
}

// BackendStat aggregates per serving backend (cheap | anthropic | openai |
// …) — where the tokens actually ran and what they cost. USD is the real token
// bill at the served model's rates: every backend is token-billed (the cheap
// lane + frontier APIs; the self-hosted/GPU-hours and counterfactual-savings
// era is gone).
type BackendStat struct {
	Calls      int
	In, Out    int
	CacheRead  int
	CacheWrite int
	USD        float64 // actual total at the served model's rate card
	LatencyMS  int64   // summed wall-clock; divide by Calls for the mean
	Reasons    map[string]int
	// per-component USD (so /cost can PROVE where the money went — input vs
	// cache-write vs cache-read vs output — instead of hand-waving).
	InUSD, OutUSD, CacheReadUSD, CacheWriteUSD float64
	// Unpriced: calls with no authoritative price (tokens counted, dollars not).
	// LongCtxPartial: calls over LongContextNotice input tokens priced from a
	// card whose long-context tier is unknown/unapplied — USD may be low.
	Unpriced, LongCtxPartial int
}

// LongContextNotice is the prompt size above which a card with an unapplied
// long-context tier is reported as a possible underestimate (the lowest
// threshold providers publish for such tiers is 128K).
const LongContextNotice = 128_000

// TotalInput returns the total input tokens for this backend: uncached + cache reads + cache writes.
func (b BackendStat) TotalInput() int {
	return b.In + b.CacheRead + b.CacheWrite
}

// CacheUtilization returns the percentage (0-100) of TotalInput served from cache.
func (b BackendStat) CacheUtilization() float64 {
	return CacheUtilization(b.In, b.CacheRead, b.CacheWrite)
}

// Ledger is the single, concurrency-safe record of all model usage for a run.
// Shared across a session and its sub-agents.
type Ledger struct {
	mu        sync.Mutex
	total     Stat
	byPurpose map[Purpose]Stat
	byBackend map[string]BackendStat
	sink      func(UsageRecord) // per-request record sink (usage.go); nil = none
}

func newLedger() *Ledger {
	return &Ledger{byPurpose: map[Purpose]Stat{}, byBackend: map[string]BackendStat{}}
}

func (l *Ledger) record(reqModel string, p Purpose, r wire.Response, latency time.Duration) float64 {
	if p == "" {
		p = Other
	}
	// Price what actually ran: resp.Model/Backend are the serving ground truth
	// (always the bound model; the outbound guard refuses anything else).
	model := r.Model
	if model == "" {
		model = reqModel // legacy providers that don't tag — price as requested
	}
	backend := r.Backend
	if backend == "" {
		backend = "unknown" // a test fake / degenerate response — never mis-bill a real vendor
	}

	// Actual token cost. Every backend is priced through the rate card — the
	// cheap lane included (the "$0, GPU-hours" premise died at the 2026-06-12
	// cutover to a hosted token API; pricing the lane at $0 hid a 3-7x
	// underreport of real session burn). ModelPricing matches the gateway's bare
	// sanitized ids ("glm-5p2") by family, so no vendor path is needed here.
	pr := catalog.ModelPricing(model)
	var cw1h int // 1h-TTL cache writes priced separately (only when the source gave a 1h rate)
	var cw1hRate float64
	usd := catalog.CostUSD(model, r.InputTokens, r.OutputTokens, r.CacheReadTokens, r.CacheWriteTokens)
	switch {
	case r.Unpriced:
		// No authoritative price from the serving source: report tokens, never
		// a catalog default dressed up as a bill.
		pr, usd = catalog.Pricing{}, 0
	case r.Rates != nil:
		rc := *r.Rates
		pr = catalog.Pricing{Input: rc.Input, Output: rc.Output, CacheRead: rc.CacheRead, CacheWrite: rc.CacheWrite}
		usd = rc.Cost(r.InputTokens, r.OutputTokens, r.CacheReadTokens, r.CacheWriteTokens, r.CacheWrite1hTokens)
		if rc.CacheWrite1h > 0 {
			cw1h, cw1hRate = min(r.CacheWrite1hTokens, r.CacheWriteTokens), rc.CacheWrite1h
		}
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.total.add(r, usd)
	s := l.byPurpose[p]
	s.add(r, usd)
	l.byPurpose[p] = s

	b := l.byBackend[backend]
	b.Calls++
	b.In += r.InputTokens
	b.Out += r.OutputTokens
	b.CacheRead += r.CacheReadTokens
	b.CacheWrite += r.CacheWriteTokens
	// per-component cost at the served model's rate card (proves the breakdown)
	b.InUSD += float64(r.InputTokens) * pr.Input / 1e6
	b.OutUSD += float64(r.OutputTokens) * pr.Output / 1e6
	b.CacheReadUSD += float64(r.CacheReadTokens) * pr.CacheRead / 1e6
	b.CacheWriteUSD += float64(r.CacheWriteTokens-cw1h) * pr.CacheWrite / 1e6
	b.CacheWriteUSD += float64(cw1h) * cw1hRate / 1e6
	b.USD += usd
	if r.Unpriced {
		b.Unpriced++
	}
	if r.Rates != nil && r.Rates.LongContextUnpriced && r.InputTokens+r.CacheReadTokens+r.CacheWriteTokens > LongContextNotice {
		b.LongCtxPartial++
	}
	b.LatencyMS += latency.Milliseconds()
	if r.FallbackReason != "" {
		if b.Reasons == nil {
			b.Reasons = map[string]int{}
		}
		b.Reasons[r.FallbackReason]++
	}
	l.byBackend[backend] = b
	return usd
}

// Total returns the aggregate usage + cost across every metered call.
func (l *Ledger) Total() Stat {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.total
}

// ByPurpose returns a snapshot of per-purpose usage (for /cost --by-purpose, /route,
// and learning).
func (l *Ledger) ByPurpose() map[Purpose]Stat {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[Purpose]Stat, len(l.byPurpose))
	for k, v := range l.byPurpose {
		out[k] = v
	}
	return out
}

// ByBackend returns a snapshot of per-backend usage — who actually served the
// session's calls, at what latency, and what the per-token bill would have been
// (for /cost backends and the GPU-economics decision).
func (l *Ledger) ByBackend() map[string]BackendStat {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]BackendStat, len(l.byBackend))
	for k, v := range l.byBackend {
		// clone the reasons map so callers can't race the ledger's copy
		if v.Reasons != nil {
			r := make(map[string]int, len(v.Reasons))
			for rk, rv := range v.Reasons {
				r[rk] = rv
			}
			v.Reasons = r
		}
		out[k] = v
	}
	return out
}

// ModelRunner is the ONLY interface a model consumer should depend on. Every call
// carries a Purpose and is metered. (Consumers take this, never provider.ModelProvider.)
type ModelRunner interface {
	Complete(ctx context.Context, p Purpose, req wire.Request) (wire.Response, error)
	Stream(ctx context.Context, p Purpose, req wire.Request, h wire.StreamHandler) (wire.Response, error)
	Ledger() *Ledger
}

// Runner is the metered model-policy gateway over a provider.ModelProvider.
// Since the all-policy-client-side migration it is also THE routing authority:
// every call's model is the pin, bound to one credential source (binding.go),
// with capability checks over the /v1/models control plane (resolve.go), and
// failed calls retry the same model here (recover.go). The backend — gateway,
// Ollama, anything OpenAI-compatible — just serves the bound model.
type Runner struct {
	prov    provider.ModelProvider
	ledger  *Ledger
	sel     *selection // control-plane snapshot + selection policy (forks share it)
	session string     // this Session's id — stamped onto every request (the wire `user` field)
	pin     string     // the session's model (the pin resolver settles it at start)
	// mu guards the binding state below.
	mu      sync.Mutex
	binding *wire.ExecutionBinding // immutable snapshot for this execution
	bindErr error                  // a persisted binding could not be honored
	// retryNotify, when set, is told before each same-model retry (attempt,
	// cause, wait), so the user sees the model being retried.
	retryNotify func(attempt int, err error, delay time.Duration)
	// own records ONLY the calls made through this Runner (the shared ledger
	// records everyone's). A session's persisted totals come from here, so a
	// sub-agent's spend is counted once — by the sub-agent — instead of every
	// session re-reporting the shared cumulative ledger.
	own *Ledger
	// agentID / parentAgentID identify this Runner's agent and the agent that
	// forked it, on every per-request usage record.
	agentID, parentAgentID string
}

// SetRetryNotify registers the callback runWithRecovery calls before each
// same-model retry.
func (r *Runner) SetRetryNotify(fn func(attempt int, err error, delay time.Duration)) {
	r.retryNotify = fn
}

// SetSession ties this Runner to a Session id so every call carries it on the wire
// (X-Memcode-Session). Called when the owning Session gets its id; forks set their own.
func (r *Runner) SetSession(id string) { r.session = id }

// SetVendor is DELETED with the ladder: a "strong-tier vendor" only meant
// anything while something resolved a TIER within it.

// SetPin ties this Runner to the session's model — the label every real request
// serves on. The pin resolver settles it once at session start; nothing else
// changes it mid-session except an explicit /model. Selecting a DIFFERENT model
// is an explicit selection: it drops the old binding, and the next request binds
// the new model once. Re-selecting the bound model keeps its binding. Either
// way a pending restore failure is cleared — the user has chosen again.
func (r *Runner) SetPin(label string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.binding != nil && r.binding.Model != label {
		r.binding = nil
	}
	r.bindErr = nil
	r.pin = label
}

// SetExecutionBinding installs a copy of an explicitly selected binding.
func (r *Runner) SetExecutionBinding(b wire.ExecutionBinding) error {
	if err := b.Validate(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	copy := b
	r.binding, r.bindErr = &copy, nil
	r.pin = b.Model
	return nil
}

// RefuseUntilSelected makes every inference call fail with err until the user
// selects a model again (SetPin / SetExecutionBinding). Used when a persisted
// binding can no longer be honored: the session must not silently continue on
// a different credential source.
func (r *Runner) RefuseUntilSelected(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.binding, r.bindErr = nil, err
}

// ExecutionBinding returns a copy, so callers cannot mutate the runner's binding.
func (r *Runner) ExecutionBinding() (wire.ExecutionBinding, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.binding == nil {
		return wire.ExecutionBinding{}, false
	}
	return *r.binding, true
}

// ensureBinding returns the binding every request of this execution rides.
// Providers that can bind (the production lazy provider and plain connections)
// get one derived ONCE from the pin and then reused unchanged; test fakes
// without the capability stay unbound.
func (r *Runner) ensureBinding() (*wire.ExecutionBinding, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.bindErr != nil {
		return nil, r.bindErr
	}
	if r.binding != nil {
		copy := *r.binding
		return &copy, nil
	}
	binder, ok := r.prov.(provider.Binder)
	if !ok {
		return nil, nil
	}
	b, err := binder.DefaultExecutionBinding(r.pin)
	if err != nil {
		return nil, err
	}
	r.binding = &b
	if r.pin == "" {
		r.pin = b.Model // an endpoint's configured model, now explicit
	}
	copy := b
	return &copy, nil
}

// Binding returns the execution binding requests on this runner ride,
// deriving it if needed. ok=false (with nil error) for providers that cannot
// bind (test fakes).
func (r *Runner) Binding() (wire.ExecutionBinding, bool, error) {
	b, err := r.ensureBinding()
	if err != nil || b == nil {
		return wire.ExecutionBinding{}, false, err
	}
	return *b, true, nil
}

// ForkWithBinding returns a fork bound to an operation-scoped binding the USER
// selected for one operation (an advisor question, "review with another
// model"). It is not a model authority: the binding was chosen explicitly,
// model AND credential source, and the fork serves exactly it for its
// lifetime. The parent's pin, binding and stores are untouched.
func (r *Runner) ForkWithBinding(b wire.ExecutionBinding) (*Runner, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	f := r.Fork()
	f.mu.Lock()
	defer f.mu.Unlock()
	copy := b
	f.binding, f.bindErr = &copy, nil
	f.pin = b.Model
	return f, nil
}

// NewRunner wraps a provider with a fresh ledger. Construct ONE at the top level
// (the cmd boundary) and thread it everywhere — sub-agents share it.
func NewRunner(prov provider.ModelProvider) *Runner {
	return &Runner{prov: prov, ledger: newLedger(), sel: newSelection(), own: newLedger(), agentID: newAgentID()}
}

// OwnLedger is the record of the calls made through THIS Runner only — not its
// forks', not its parent's. Ledger() is the shared, session-wide record.
func (r *Runner) OwnLedger() *Ledger {
	if r.own == nil {
		r.own = newLedger()
	}
	return r.own
}

// IsFork reports whether this Runner was forked from another (a sub-agent's).
func (r *Runner) IsFork() bool { return r.parentAgentID != "" }

// AgentID is this Runner's agent id, as stamped on its usage records.
func (r *Runner) AgentID() string { return r.agentID }

// Ledger exposes the shared usage record.
func (r *Runner) Ledger() *Ledger { return r.ledger }

// InvalidateModels drops the control-plane snapshot so the next call refetches
// — call after /login, /apikeys mutations, or anything else that changes the
// org's keys/credits/roles. (Billing-class errors invalidate automatically.)
func (r *Runner) InvalidateModels() { r.sel.Invalidate() }

// Fork returns a NEW Runner that shares this one's Ledger, selection state,
// and provider connection but is otherwise its own object. Sub-agents Fork the
// parent's runner instead of sharing the pointer — so what's shared across the
// main loop and its scouts is passive (the Ledger, the control-plane
// snapshot), never an executor with per-context state. The pin is inherited:
// /model pins the whole session, sub-agents included.
func (r *Runner) Fork() *Runner {
	r.mu.Lock()
	defer r.mu.Unlock()
	f := &Runner{prov: r.prov, ledger: r.ledger, sel: r.sel, pin: r.pin, retryNotify: r.retryNotify,
		bindErr: r.bindErr, own: newLedger(), agentID: newAgentID(), parentAgentID: r.agentID,
		session: r.session}
	if r.binding != nil {
		copy := *r.binding // the child serves the parent's exact binding
		f.binding = &copy
	}
	return f
}

// Provider returns the wrapped provider — ONLY for capability assertions that aren't
// model calls (e.g. provider.WebSearcher / WebFetcher detection, doctor checks).
// Never use it to call Complete/Stream directly; that bypasses metering.
func (r *Runner) Provider() provider.ModelProvider { return r.prov }

// hostedPolicy reports whether CLI-side selection drives this provider: true
// for the hosted gateway (a backend that serves exactly what's asked, with
// the /v1/models control plane behind it). False for endpoint mode (the
// session model IS the selection — no roles, no steering) and for test fakes
// (no Endpointer capability), which keep the legacy pass-through stamping.
func (r *Runner) hostedPolicy() bool {
	ep, ok := r.prov.(provider.Endpointer)
	if !ok {
		return false
	}
	_, onEndpoint := ep.Endpoint()
	return !onEndpoint
}

// TargetModelWindow resolves the target model label, vendor, and input context
// window for a given Purpose (e.g. MainLoop vs Compact) without making a model
// call, so callers can size compaction and pre-dispatch budgets accurately.
func (r *Runner) TargetModelWindow(ctx context.Context, p Purpose) (label, vendor string, window int) {
	if r == nil {
		return "", "", 0
	}
	if b, ok := r.ExecutionBinding(); ok {
		// Every purpose serves the bound model; size against its snapshot.
		window = b.Capabilities.ContextWindow
		if window <= 0 {
			window = catalog.ContextWindow(b.Model)
		}
		vendor = catalog.ModelVendor(b.Model)
		if vendor == "" {
			vendor = b.Provider
		}
		return b.Model, vendor, window
	}
	if !r.hostedPolicy() {
		label = r.pin
		vendor = catalog.ModelVendor(label)
		if ep, ok := r.prov.(provider.Endpointer); ok {
			if e, on := ep.Endpoint(); on {
				if w := e.LimitsFor(label).ContextWindow; w > 0 {
					return label, vendor, w
				}
			}
		}
		if label != "" {
			window = catalog.ContextWindow(label)
		}
		return label, vendor, window
	}
	info := r.sel.models(ctx)
	res := resolveHosted(wire.Intent{Purpose: string(p), Pin: r.pin}, wire.Request{}, info)
	if res.label == "" {
		res.label = r.pin
	}
	f := resolveModelFact(res.label, info)
	win := f.Window
	if win <= 0 && res.label != "" {
		win = catalog.ContextWindow(res.label)
	}
	v := f.Vendor
	if v == "" {
		v = catalog.ModelVendor(res.label)
	}
	return res.label, v, win
}

// prepare stamps the per-call wire fields and — on the hosted backend — runs
// the selection policy: purpose + pin → concrete label. The chosen label rides
// req.Pin; the transport puts it in the wire `model`.
func (r *Runner) prepare(ctx context.Context, p Purpose, req *wire.Request) (resolved, provider.ModelsInfo, bool, error) {
	req.Purpose, req.Session = string(p), r.session
	b, err := r.ensureBinding()
	if err != nil {
		return resolved{}, provider.ModelsInfo{}, false, err
	}
	pin := r.pin
	if b != nil {
		pin = b.Model // the bound model, even if a selection races this call
		req.Binding = b
		if req.Model != "" && req.Model != b.WireModel {
			return resolved{}, provider.ModelsInfo{}, false, fmt.Errorf("request does not match execution binding (model %s on %s)", b.Model, b.Source)
		}
	}
	if !r.hostedPolicy() {
		req.Pin = pin // endpoint mode / test fakes: session model or raw pass-through
		req.Effort = resolveEffort(req.Pin, req.Effort)
		dropEmptyAssistant(req)
		if ep, ok := r.prov.(provider.Endpointer); ok {
			if e, on := ep.Endpoint(); on {
				if err := fitEndpointLimits(req, e.LimitsFor(req.Pin)); err != nil {
					return resolved{}, provider.ModelsInfo{}, false, err
				}
			}
		}
		return resolved{}, provider.ModelsInfo{}, false, nil
	}
	info := r.sel.models(ctx)
	it := wire.Intent{Purpose: string(p), Mode: req.Mode, Reasoning: req.Effort, Pin: pin}
	res := resolveHosted(it, *req, info)
	if res.err != nil {
		return res, info, true, res.err
	}
	req.Pin = res.label
	req.Effort = resolveEffort(res.label, req.Effort)
	scrubForeignThinking(req, res.label)
	dropEmptyAssistant(req)
	fitHostedOutputBudget(req, res.label, info)
	return res, info, true, nil
}

// fitHostedOutputBudget clamps req.MaxTokens on shared-window vendors when the
// requested output ceiling plus estimated input would exceed the model's window,
// and enforces the model's catalog max_output ceiling when declared.
func fitHostedOutputBudget(req *wire.Request, label string, info provider.ModelsInfo) {
	if maxOut := catalog.MaxOutputTokens(label); maxOut > 0 && req.MaxTokens > maxOut {
		req.MaxTokens = maxOut
	}
	f := resolveModelFact(label, info)
	if f.Window <= 0 || req.MaxTokens <= 0 {
		return
	}
	vendor := f.Vendor
	if vendor == "" {
		vendor = catalog.ModelVendor(label)
	}
	// Gemini declares separate input and output windows (e.g. 1M in, 64K out).
	if vendor == "gemini" {
		return
	}
	est := estimateTokens(*req)
	room := f.Window - est
	if room >= 1024 && req.MaxTokens > room {
		req.MaxTokens = room
	}
}

// resolveEffort maps the request's effort onto the closest level the serving
// model supports (catalog.ResolveEffort), so what goes on the wire is a level
// the model takes natively. Off and default pass through.
func resolveEffort(model string, e wire.Effort) wire.Effort {
	return wire.Effort(catalog.ResolveEffort(model, string(e)))
}

// fitEndpointLimits fits a request inside a custom endpoint's declared
// limits before it is sent: the output budget drops to the endpoint's maximum
// output and to whatever room the window leaves after the instructions, tool
// schemas and history. A request with no room left is a context overflow,
// which the loop answers by compacting and retrying; a server would only
// reject it.
func fitEndpointLimits(req *wire.Request, l provider.Limits) error {
	if l.MaxOutput > 0 && (req.MaxTokens == 0 || req.MaxTokens > l.MaxOutput) {
		req.MaxTokens = l.MaxOutput
	}
	if l.ContextWindow <= 0 {
		return nil
	}
	// Measure what will actually be sent: the transport composes the doctrine
	// into the system prompt after this point.
	est := estimateTokens(provider.ComposedForEstimate(*req))
	room := l.ContextWindow - est
	if room <= 0 {
		return fmt.Errorf("request is about %d tokens, past the endpoint's %d-token window: %w",
			est, l.ContextWindow, wire.ErrContextOverflow)
	}
	if req.MaxTokens == 0 || req.MaxTokens > room {
		req.MaxTokens = room
	}
	return nil
}

// delegateDoctrine is DELETED. It told the cheap Automatic coding lane it was
// "the fast coding lane" and should hand prose and open-ended reasoning to a
// stronger model via agent{tier:"strong"}. There is no cheap lane to warn and
// no strong tier to hand off to: the session runs on the model the user picked.

// meter records one ATTEMPT's usage. The policy, in full:
//
//   - Success always meters.
//   - A FAILED attempt (error, mid-stream cut, cancellation) meters exactly
//     when its response carries vendor-REPORTED usage (hasUsage). The native
//     adapters return the usage the vendor already reported alongside the
//     error — Anthropic's message_start/message_delta counts, a Responses
//     response.failed/incomplete usage object, Converse's metadata event — so
//     a cancelled or mid-stream-cut turn is billed for what it consumed.
//     Adapters never estimate: an attempt the vendor reported nothing for
//     carries zero usage and is not metered (a record with no tokens would
//     be noise, and a guessed count would be a fabricated bill).
//   - Every attempt is metered at most once. The Runner's same-model retries
//     (runWithRecovery) meter each attempt's own response; a transport's
//     inner retries (provcore.StreamWithRetry) fold the usage reported by
//     the attempts they discarded into the response they finally return, so
//     those tokens reach this meter once, inside that response, and never as
//     a separate record.
func (r *Runner) meter(m attemptMeta, resp wire.Response, err error) {
	var usd float64
	if err == nil || hasUsage(resp) {
		lat := time.Since(m.start)
		usd = r.ledger.record(m.reqModel, m.purpose, resp, lat)
		r.OwnLedger().record(m.reqModel, m.purpose, resp, lat)
	}
	if sink := r.ledger.usageSink(); sink != nil {
		sink(r.buildRecord(m, resp, err, usd))
	}
}

// hasUsage reports whether a response carries any vendor-reported billed
// usage: tokens, or native web searches (each a per-request fee).
func hasUsage(resp wire.Response) bool {
	return resp.InputTokens > 0 || resp.OutputTokens > 0 ||
		resp.CacheReadTokens > 0 || resp.CacheWriteTokens > 0 || resp.SearchCount > 0
}

// Complete runs a non-streamed call — selection, same-model recovery, and
// metering (usage, cost, latency, backend).
func (r *Runner) Complete(ctx context.Context, p Purpose, req wire.Request) (wire.Response, error) {
	res, _, active, err := r.prepare(ctx, p, &req)
	if err != nil {
		return wire.Response{}, err
	}
	if !active {
		m := attemptMeta{purpose: p, mode: req.Mode, reqModel: req.Model, attempt: 1, start: time.Now()}
		resp, err := r.prov.Complete(ctx, req)
		r.meter(m, resp, err)
		return resp, err
	}
	return r.runWithRecovery(ctx, p, req, res,
		func() bool { return false }, // Complete is atomic: a failed call emitted nothing
		func(rq wire.Request, _ *attemptMeta) (wire.Response, error) { return r.prov.Complete(ctx, rq) })
}

// firstDelta wraps a stream handler so the first text or reasoning delta
// stamps the attempt's time-to-first-token. Nil callbacks stay nil — a
// transport may key behavior on their presence.
func firstDelta(h wire.StreamHandler, m func() *attemptMeta) wire.StreamHandler {
	mark := func() {
		if a := m(); a != nil && a.ttft == 0 {
			a.ttft = time.Since(a.start)
		}
	}
	if h.Text != nil {
		orig := h.Text
		h.Text = func(d string) { mark(); orig(d) }
	}
	if h.Reasoning != nil {
		orig := h.Reasoning
		h.Reasoning = func(d string) { mark(); orig(d) }
	}
	return h
}

// Stream runs a streamed call (live deltas via h) with the same selection +
// recovery; the emitted-output guard stops same-model retries the moment any
// delta reached the user. Falls back to Complete if the provider can't stream.
func (r *Runner) Stream(ctx context.Context, p Purpose, req wire.Request, h wire.StreamHandler) (wire.Response, error) {
	s, ok := r.prov.(provider.Streamer)
	if !ok {
		return r.Complete(ctx, p, req)
	}
	res, _, active, err := r.prepare(ctx, p, &req)
	if err != nil {
		return wire.Response{}, err
	}
	var cur *attemptMeta
	var emitted bool
	userText := h.Text
	wrapped := h
	if userText != nil {
		wrapped.Text = func(d string) { emitted = true; userText(d) }
	}
	wrapped = firstDelta(wrapped, func() *attemptMeta { return cur })
	if !active {
		m := attemptMeta{purpose: p, mode: req.Mode, reqModel: req.Model, attempt: 1, start: time.Now()}
		cur = &m
		resp, err := s.Stream(ctx, req, wrapped)
		r.meter(m, resp, err)
		return resp, err
	}
	return r.runWithRecovery(ctx, p, req, res,
		func() bool { return emitted },
		func(rq wire.Request, m *attemptMeta) (wire.Response, error) {
			cur = m
			return s.Stream(ctx, rq, wrapped)
		})
}
