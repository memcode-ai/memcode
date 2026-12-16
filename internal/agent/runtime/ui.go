package runtime

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/agent/input"
	"github.com/memcode-ai/memcode/internal/agent/jobs"
	"github.com/memcode-ai/memcode/internal/agent/ledger"
	"github.com/memcode-ai/memcode/internal/agent/mood"
	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/plan"
	"github.com/memcode-ai/memcode/internal/agent/room"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/objectives"
	"github.com/memcode-ai/memcode/internal/policy"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/runtimes"
	"github.com/memcode-ai/memcode/internal/sessionlog"
	"github.com/memcode-ai/memcode/internal/todos"
	"github.com/memcode-ai/memcode/internal/wire"
)

// UIObserver lets a front-end (the TUI) observe the interactive session's
// routing and lifecycle without scraping stdout. Every method is optional —
// the runtime nil-checks before calling — so a headless caller can ignore it.
// This is a tap on the existing event points in Submit, NOT a change to the
// agent loop itself.
type UIObserver interface {
	// Routed reports how a submitted line was classified.
	Routed(route input.Route, reason string)
	// QueueChanged reports the current queued-task texts (most-recent last).
	QueueChanged(items []string)
	// Busy reports whether a turn is actively running.
	Busy(busy bool)
	// Mood reports the running interaction-friction reading (for the TUI gauge).
	Mood(r mood.Reading)
	// Room reports the assessed room state (mode/intent/policy) for the TUI badge.
	Room(s room.State)
	// Todos reports the agent's current work-tracker checklist (the live region).
	Todos(list todos.List)
	// Tokens reports the running output-token count for the current turn (the ↓
	// counter): a live estimate between the API's usage events, snapped to the
	// authoritative value when it arrives.
	Tokens(output int)
	// Raw prints a block VERBATIM into scrollback — no markdown/prose processing,
	// internal whitespace and blank lines preserved exactly. Used by the `$`
	// direct-shell lane so command output is high-fidelity terminal output, not an
	// assistant-rendered artifact.
	Raw(text string)
	// AssistantText reports what the MODEL said, once per response, before any
	// rendering. This is the semantic channel: a protocol consumer deciding what
	// the assistant actually replied reads this, never the byte stream handed to
	// SetOutput, which carries ANSI, tool chrome and routing lines.
	AssistantText(text string)
	// Tool reports that a tool ran: its name, what it acted on, and how it
	// finished ("ok" | "warning" | "failed"). Fires for EVERY tool, including
	// the quiet tier the terminal declines to draw — whether a line appears in
	// scrollback is a rendering decision, and a client building its own tool UI
	// is asking a different question.
	Tool(name, target, status string)
}

// SetOutput redirects the session's RENDERED output to w — styled text, tool
// chrome, banners. The TUI points this at a writer that forwards bytes to the
// Bubble Tea program.
//
// This is presentation. It is not the assistant's words: see
// UIObserver.AssistantText for those.
func (s *Session) SetOutput(w io.Writer) { s.out = w }

// SetApprover replaces the approval callback. The TUI routes approvals through
// its own input instead of a separate os.Stdin reader. The callback receives a
// structured ApprovalRequest and returns a structured ApprovalDecision
// (allow / allow-with-edited-command / deny-with-reason / interrupt).
func (s *Session) SetApprover(fn func(context.Context, ApprovalRequest) ApprovalDecision) {
	s.approve = fn
}

// SetAsker replaces the human-in-the-loop question callback. The TUI routes
// ask_user questions through its own selector instead of stdin.
func (s *Session) SetAsker(fn func(context.Context, AskRequest) AskResponse) { s.ask = fn }

// SetObserver attaches a UIObserver (see above). Pass nil to detach.
func (s *Session) SetObserver(o UIObserver) { s.observer = o }

// All cost/token readouts come from the shared Ledger (the metered gateway), so
// they count EVERY model response — main loop, explore sub-agents, overview,
// classify, predict — automatically. The Ledger has its OWN mutex (held only
// briefly during record), independent of s.mu, so reading it from the TUI render
// path is safe: the printf/render deadlock was specifically s.mu held during
// printf, which the Ledger never touches.
//
// The aggregation logic and display types live in internal/agent/ledger; these
// are thin delegation wrappers so callers (vxui /cost, /status) compile unchanged.

// CacheStats returns cumulative prompt-cache token counts (read ≈ 10% cost; write =
// tokens written to the cache). Shown under /debug.
func (s *Session) CacheStats() (read, write int) {
	return ledger.CacheStats(s.runner.Ledger())
}

// Tokens returns cumulative session token flow: total input the model saw (uncached
// + cache reads) and total output. Footer "↑in ↓out".
func (s *Session) Tokens() (in, out int) {
	in, out = ledger.Tokens(s.runner.Ledger())
	// Plus whatever the provider has reported for the call in flight, so the
	// counters move during a long call when the vendor exposes running usage.
	s.dispMu.Lock()
	in, out = in+s.inflightIn, out+s.inflightOut
	s.dispMu.Unlock()
	return in, out
}

// Spend returns the session's token breakdown and estimated cost in USD (priced per
// response under each call's model; rates are approximate). Powers /cost.
func (s *Session) Spend() (in, out, cacheRead, cacheWrite int, usd float64) {
	return ledger.Spend(s.runner.Ledger())
}

// SpendByBackend returns per-backend usage, busiest first. One entry ("anthropic")
// in a classic session; two once the hybrid router is live.
func (s *Session) SpendByBackend() []ledger.BackendSpend {
	return ledger.SpendByBackend(s.runner.Ledger())
}

// SpendByPurpose returns per-purpose usage, most expensive first — so /cost can show
// where the money actually went (e.g. explore scouts vs the main loop vs synthesis).
func (s *Session) SpendByPurpose() []ledger.PurposeSpend {
	return ledger.SpendByPurpose(s.runner.Ledger())
}

// ContextTokens returns the current or projected input prompt size of the active
// conversation (footer "ctx N%"). Cached input tokens still occupy context-window
// space and are NEVER subtracted.
func (s *Session) ContextTokens() int {
	v := s.servedSnapshot()
	if v.projectedTokens > 0 {
		return v.projectedTokens
	}
	return v.ctxTokens
}

// ContextWindow returns the input window (tokens) the meter measures against. It
// prefers the serving backend's REAL window when the gateway reported one (the lane's
// max_model_len — often far smaller than the model-name default), so the meter
// warns before a self-hosted overflow instead of reading a comfortable 14%.
// Falls back to the model's nominal window (Anthropic turns report none).
func (s *Session) ContextWindow() int {
	v := s.servedSnapshot()
	if v.ctxWindow > 0 { // the gateway stamps the served window on every lane now
		return v.ctxWindow
	}
	if s.pin != "" && s.pinWindow > 0 {
		return s.pinWindow // pinned but not yet served: the picker knew the window
	}
	return catalog.ContextWindow(s.model)
}

// SetMode changes the permission mode mid-session (e.g. via a `/mode` command).
func (s *Session) SetMode(m permissions.Mode) {
	s.modeMu.Lock()
	s.mode = m
	s.modeMu.Unlock()
}

// SetPersonality sets the agent's voice (a built-in key or free-text custom voice); empty
// clears it back to the default. Tone only — the gateway guards it from affecting behavior.
// "random" rolls a concrete voice ONCE per session, here — so the ready line can name what
// the roll selected and the session speaks with one voice (a fresh roll each launch keeps
// the chaos; a per-request re-roll made every reply a different character and nothing
// displayable). Re-picking random re-rolls.
func (s *Session) SetPersonality(p string) {
	s.personality = p
	if p == personalityRandom {
		s.personalityRoll = randomPersonality()
	}
}

// PersonalityResolved returns the concrete voice in effect ("" = default): the session's
// random roll when personality is "random", else the chosen voice. Display uses this;
// persistence keeps the literal choice.
func (s *Session) PersonalityResolved() string {
	if s.personality == personalityRandom {
		return s.personalityRoll
	}
	return s.personality
}

// SetExtraMile toggles "extra mile" mode: when on, a fact rides every turn and the gateway
// injects an above-and-beyond rule (edge cases + feature completeness) for planner/executor
// modes. ExtraMile reports the current state.
func (s *Session) SetExtraMile(on bool) { s.extraMile = on }
func (s *Session) ExtraMile() bool      { return s.extraMile }

// SetForceEscalate / SetForceFrontier are DELETED. They pinned a background
// agent's every request to a stronger TIER. Delegated and background workers run
// on the session's pinned model now — the one the user chose and is paying for.

// SetToolPolicy restricts the session to the given toolsets/tools (allow;
// empty = all) minus disabled ones (deny wins) — the gateway applies an
// agent's configured policy here. Unknown entries are reported, not silently
// dropped.
func (s *Session) SetToolPolicy(allow, deny []string) (unknown []string) {
	s.toolPolicy, unknown = tools.NewPolicy(allow, deny)
	return unknown
}

// SetBrowserHeadless makes the lazily-launched Chrome run headless — required
// for gateway/service children with no desktop session.
func (s *Session) SetBrowserHeadless(on bool) { s.browserHeadless = on }

// SetNoApprover marks this session as having no human to answer approval
// prompts (a detached job child). Tools whose every use would be denied (e.g.
// browser_eval at Dangerous outside allow-all) are then not advertised at all
// — a tool that can never run must not be offered.
func (s *Session) SetNoApprover(on bool) { s.noApprover = on }

// SetReadOnly puts the session in explorer mode: the read-only tool whitelist,
// no edit_file and no bash. This is a CAPABILITY restriction, not a permission
// one, and that distinction is the point — the permission gate can be argued
// past (the authorization judge downgrades a prompt to an allow when the
// request plainly asked for the action), but a tool the session was never given
// cannot be reached at all.
func (s *Session) SetReadOnly(on bool) { s.readOnly = on }

// SetReadOnlyChat toggles the main session's ambient Read Only state (the
// Shift+Tab / `/mode` 4th stop): a hard "nothing may mutate" guarantee for as
// long as it's on. Session-scoped only — never persisted, never written to
// config. Distinct from SetReadOnly (a one-shot sub-agent capability gate);
// this is the main interactive session's own switch.
func (s *Session) SetReadOnlyChat(on bool) { s.chatReadOnly = on }

// ReadOnlyChat reports whether the main session is currently in Read Only.
func (s *Session) ReadOnlyChat() bool { return s.chatReadOnly }

// ExitReadOnlyForExecution is the ONLY place Read Only is lifted to let real writes
// through. Called by every path that reaches the apply phase — the plan selector's
// explicit mode choice, /yolo's auto-execute, and executePlanTool's typed "execute" —
// so they can't drift into subtly different exits. A session-only transition
// (like a one-off --auto/--allow-all flag, not a remembered Shift+Tab/`/mode` choice):
// it does NOT persist. Returns false (no-op) when the session wasn't read-only.
func (s *Session) ExitReadOnlyForExecution(mode permissions.Mode) bool {
	if !s.chatReadOnly {
		return false
	}
	s.chatReadOnly = false
	s.SetMode(mode)
	return true
}

// SetDenyCommands installs the run's capability ceiling: shell command patterns
// it may never execute, whatever their risk and whoever approves them. Matched
// against the parsed AST, so wrappers and compounds cannot smuggle one past.
func (s *Session) SetDenyCommands(patterns []string) { s.denyCommands = patterns }

// SetRuntimeAuth injects the machine's runtime authorizations, used when a
// newly created task is trial-run. Kept as an injection because the engine must
// not read the gateway's configuration itself.
func (s *Session) SetRuntimeAuth(f func() runtimes.Authorizations) { s.runtimeAuth = f }

// SetEffortOverride sets the session's thinking effort from /effort (or a
// remembered config value): low, medium, high, xhigh or max on memcode's
// universal scale, "default" for the vendor's own default, or "off" (agents
// pinned to no thinking). The legacy "auto" and anything unrecognized become
// medium, memcode's default; there is no per-turn auto-selection any more.
func (s *Session) SetEffortOverride(level string) {
	s.effortOverride = ParseEffort(level)
}

// ParseEffort maps a user-facing effort name onto the wire level, medium for
// anything it doesn't recognize (including the retired "auto").
func ParseEffort(level string) wire.Effort {
	switch e := wire.Effort(strings.ToLower(strings.TrimSpace(level))); e {
	case wire.EffortLow, wire.EffortMedium, wire.EffortHigh, wire.EffortXhigh, wire.EffortMax, wire.EffortDefault:
		return e
	case "off":
		return wire.EffortOff
	}
	return wire.EffortMedium
}

// EffortOverride reports the session's chosen effort by name ("off" for none).
func (s *Session) EffortOverride() string {
	if s.effortOverride == wire.EffortOff {
		return "off"
	}
	return string(s.effortOverride)
}

// Personality returns the chosen voice ("" = default).
func (s *Session) Personality() string { return s.personality }

// SetModel changes the model mid-session (e.g. via a `/model` command).
func (s *Session) SetModel(model string) { s.model = model }

// SetVendor / Vendor are DELETED. They carried a per-session "strong-tier
// vendor" that the Automatic ladder resolved a tier WITHIN. The model names its
// own vendor now, and nothing chooses one on the user's behalf.

// SetPin pins a concrete model for the session (the /model picker's choice): the
// gateway serves this model for every real request; invisible plumbing (classify/
// compact) stays on the pinned model. label is the gateway's sanitized short name
// ("sonnet", "glm-5p2"); "" = Automatic. window is the pin's context window from
// the picker list (0 = unknown → the SDK catalog sizes the meter). A pin change
// invalidates the learned lane budget/window — the next serve re-teaches them.
//
// A pin change also drops thinking/redacted_thinking blocks from the live chat
// history (if a ChatState is attached via StartChat): those blocks are
// provider-specific — Anthropic validates signatures it issued, and a different
// model (even another Anthropic tier) can't vouch for them. Replaying foreign
// thinking produces "thinking blocks in the latest assistant message cannot be
// modified" (a hard 400). Text and tool blocks are provider-neutral and stay.
//
// Choosing a model is an explicit selection: a different model replaces the
// execution binding (the next request binds it once, to the source its
// credentials serve it on); re-choosing the bound model keeps the binding.
func (s *Session) SetPin(label string, window int) {
	s.selGen.Add(1)
	if s.runner != nil {
		if b, ok := s.runner.ExecutionBinding(); ok && label == b.Model && window <= 0 {
			window = b.Capabilities.ContextWindow
		}
	}
	s.pin = label
	s.pinWindow = window
	if label != "" {
		s.model = label
		s.planCtl.UpdateSavedModel(label)
	}
	if s.runner != nil {
		s.runner.SetPin(label)
	}
	s.resetServedBudget()
	s.stripThinkingFromLiveChat()
	if s.liveChat != nil {
		s.refreshLiveProjection(s.liveChat.messages)
	}
}

// SelectExecutionBinding is the session's model selection: the model on the
// named source ("" = the only source that can serve it; several is an error
// naming them). A failed selection leaves the current execution unchanged.
func (s *Session) SelectExecutionBinding(model, source string) error {
	b, err := s.OperationBinding(model, source, "")
	if err != nil {
		return err
	}
	if err := s.runner.SetExecutionBinding(b); err != nil {
		return err
	}
	s.SetPin(b.Model, b.Capabilities.ContextWindow)
	return nil
}

// ExecutionBinding returns the session's binding snapshot, if established.
func (s *Session) ExecutionBinding() (wire.ExecutionBinding, bool) {
	return s.runner.ExecutionBinding()
}

// ServingSources lists the connected sources that can serve model — the
// selector's rows. Empty for providers that cannot bind (test fakes).
func (s *Session) ServingSources(model string) []string {
	if b, ok := s.prov.(provider.Binder); ok {
		return b.ServingSources(model)
	}
	return nil
}

// RestoreExecutionBinding validates a persisted selection against the current
// source before restoring its original execution context. On failure an active
// binding is kept; with none active the session refuses inference until the
// user selects again, so a saved source selection never continues on another source.
func (s *Session) RestoreExecutionBinding(saved wire.ExecutionBinding) (err error) {
	defer func() {
		if err == nil || s.runner == nil {
			return
		}
		if _, active := s.runner.ExecutionBinding(); !active {
			s.runner.RefuseUntilSelected(fmt.Errorf("saved model/source selection (%s on %s) is unavailable: %w", saved.Model, saved.Source, err))
		}
	}()
	selector, ok := s.prov.(interface {
		NewExecutionBinding(string, string) (wire.ExecutionBinding, error)
	})
	if !ok {
		return fmt.Errorf("this provider cannot restore an execution binding")
	}
	if err := saved.Validate(); err != nil {
		return err
	}
	current, err := selector.NewExecutionBinding(saved.Model, saved.Source)
	if err != nil {
		return err
	}
	current.ContextID = saved.ContextID
	if current != saved {
		return fmt.Errorf("saved execution binding no longer matches the selected model, source, credential or destination; select again with /model <model> <source>")
	}
	if err := s.runner.SetExecutionBinding(saved); err != nil {
		return err
	}
	s.SetPin(saved.Model, saved.Capabilities.ContextWindow)
	return nil
}

// RestoreExecutionBindingLater restores saved once ready returns (a source
// still loading its model catalog in the background, e.g. a Bedrock
// connection with no cache yet), without holding up start-up. Until then
// every inference call is refused with a "still loading" reason — never run
// on anything else — and the restore itself is fully validated as usual.
// onDone reports the outcome (nil = restored).
func (s *Session) RestoreExecutionBindingLater(ctx context.Context, saved wire.ExecutionBinding, ready func(context.Context) error, onDone func(error)) {
	if s.runner != nil {
		s.runner.RefuseUntilSelected(fmt.Errorf("%s is still loading its model catalog; your saved selection (%s) is restored automatically when it finishes", saved.Source, saved.Model))
	}
	gen := s.selGen.Load()
	go func() {
		err := ready(ctx)
		if err == nil && s.selGen.Load() != gen {
			// The user chose a model while the catalog loaded: their newer
			// choice stands; never flip back to the saved source (and payer).
			err = fmt.Errorf("a newer model selection was made; the saved %s selection was not restored", saved.Source)
		} else if err == nil {
			err = s.RestoreExecutionBinding(saved)
		} else if s.runner != nil && s.selGen.Load() == gen {
			s.runner.RefuseUntilSelected(fmt.Errorf("saved model/source selection (%s on %s) is unavailable: %w", saved.Model, saved.Source, err))
		}
		if onDone != nil {
			onDone(err)
		}
	}()
}

// Pin returns the pinned model label ("" = Automatic).
func (s *Session) Pin() string { return s.pin }

// stripThinkingFromLiveChat drops thinking/redacted_thinking blocks from every
// assistant message in the live chat history. Thinking blocks are provider-specific:
// Anthropic validates the signature it issued against the original response, so a
// thinking block from a DIFFERENT model (even another Anthropic tier) replayed on
// the next turn is a "modified" block → hard 400. Text and tool blocks are
// provider-neutral and stay. No-op when no interactive ChatState is attached
// (headless Run/Answer build ephemeral histories and never switch models mid-flight).
func (s *Session) stripThinkingFromLiveChat() {
	st := s.liveChat
	if st == nil {
		return
	}
	changed := false
	for i := range st.messages {
		if st.messages[i].Role != "assistant" {
			continue
		}
		var kept []wire.Block
		for _, b := range st.messages[i].Blocks {
			switch b.Type {
			case "thinking", "redacted_thinking":
				changed = true // drop — provider-specific scratch, not portable across models
			default:
				kept = append(kept, b)
			}
		}
		st.messages[i].Blocks = kept
	}
	_ = changed // no user-facing notice — the switch line already announces the model change
}

// SetPolicy installs the resolved policy layers for this session. Called once
// at the cmd boundary, where the workspace and user files are loaded.
func (s *Session) SetPolicy(r *policy.Resolver) {
	if r != nil {
		if r.Session == nil {
			r.Session = policy.Set{}
		}
		s.policy = r
	}
}

// PlanPolicyOverride reports policy the user attached to the plan currently in
// flight, nil when none. It lives on the plan controller and dies with the plan.
func (s *Session) PlanPolicyOverride(target string) map[string]any {
	if s.planCtl == nil {
		return nil
	}
	return s.planCtl.PolicyOverride(target)
}

// Policy exposes the resolver so callers at a decision point can read it, and
// so the /policy view and the policy tool can show and mutate the session layer.
func (s *Session) Policy() *policy.Resolver { return s.policy }

// Planning reports whether the session is currently in plan mode.
func (s *Session) Planning() bool { return s.planCtl.Planning() }

// IsApplying reports whether an approved plan contract is currently active.
func (s *Session) IsApplying() bool { return s.planCtl.IsApplying() }

// Researching reports whether the session is currently in research mode.
func (s *Session) Researching() bool { return s.planCtl.Researching() }

// Analytical reports whether the session is in any analytical mode ("plan" or "research").
func (s *Session) Analytical() bool { return s.planCtl.Analytical() }

// PlanPhaseEpoch returns the plan machine's phase and session epoch atomically —
// the pair the intake gate stamps on a submission so an async relevance verdict
// can be staleness-checked when it lands.
func (s *Session) PlanPhaseEpoch() (plan.Phase, int) { return s.planCtl.PhaseEpoch() }

// PlanPresentable reports whether the most recent plan turn actually rendered a plan to
// approve. The TUI gates the "Plan ready" approval selector on this so an interrupted plan
// turn (Ctrl-C on a clarifying question) never raises a selector with no plan behind it.
func (s *Session) PlanPresentable() bool { return s.planCtl.Presentable() }

// PlanYolo reports whether the current plan was started with /yolo — suppress HITL
// questions during planning and auto-execute the plan without showing the selector.
func (s *Session) PlanYolo() bool { return s.planCtl.Yolo() }

// PlanOpt is a functional option for EnterPlan — an alias for plan.Opt so existing
// callers (WithYolo) compile unchanged.
type PlanOpt = plan.Opt

// WithYolo suppresses human-in-the-loop questions during planning and auto-resolves
// them with the model's recommended choice. The TUI also auto-executes the plan
// without showing the approval selector. Alias for plan.WithYolo.
func WithYolo() PlanOpt { return plan.WithYolo() }

// WithTask anchors this plan session to the task text that started it — the message the
// user typed, or the /plan argument. Alias for plan.WithTask.
func WithTask(task string) PlanOpt { return plan.WithTask(task) }

// applyPlanEffects performs what a plan-machine transition asked for — the ONE
// interpreter of plan.Effects. The machine itself never touches the session,
// the observer, the event log, or the disk (its lock is released before this
// runs, so effects can safely reach printf/observer without the old deadlock).
func (s *Session) applyPlanEffects(ctx context.Context, eff plan.Effects) {
	if eff.ClearTodos && s.observer != nil {
		s.observer.Todos(nil)
	}
	if eff.SetModel != "" {
		s.SetModel(eff.SetModel)
	}
	if eff.SavePlan != "" {
		s.savePlan(eff.SavePlan) // durable ~/.memcode/plans copy; feeds the slug back via RecordSaveSlug
	}
	if eff.Emit != "" {
		s.emit(ctx, eff.Emit, eff.EmitPayload)
	}
}

// EnterPlan switches the session into plan mode: research-only tools, the
// reasoning model, and the planning system prompt. Records plan_started.
// Delegates to the plan.Controller machine; already planning/applying → no-op
// returning false so callers only announce real transitions.
func (s *Session) EnterPlan(ctx context.Context, opts ...PlanOpt) bool {
	if s.planCtl.Researching() {
		s.ExitPlan(ctx, false)
	}
	if s.planCtl.InFlow() {
		return false // the machine would refuse anyway; bail before wiping session-side state
	}
	// The commit-gate one-shot lives IN the machine now — Enter clears it structurally
	// (the stale-latch reset that used to live here as a remember-to-do line).
	// A fresh plan can't inherit a prior plan's parked-but-undrained deferred messages
	// either. Last-resort wipe only: the TUI's planStart captures leftovers BEFORE calling
	// here and re-parks them against the new plan (so a late classify verdict that missed
	// its plan's drain still runs at the new plan's exit), and the headless chat path
	// drains synchronously after every turn that leaves planning — this nil catches what
	// neither could (panic recovery mid-session), where silently replaying stale text
	// into the NEW plan would be worse.
	s.CancelActiveExplores()
	s.planDeferredMu.Lock()
	s.planDeferred = nil
	s.planDeferredMu.Unlock()
	s.applyPlanEffects(ctx, s.planCtl.Enter(s.model, opts...))
	return s.planCtl.Planning()
}

// EnterResearch switches the session into research mode on the shared analytical
// lifecycle controller (plan.Controller with mode="research"). Returns true only
// when research mode actually started.
func (s *Session) EnterResearch(ctx context.Context, topic string) bool {
	if s.planCtl.Analytical() {
		s.ExitPlan(ctx, false)
	}
	if s.planCtl.InFlow() {
		return false
	}
	s.CancelActiveExplores()
	s.planDeferredMu.Lock()
	s.planDeferred = nil
	s.planDeferredMu.Unlock()
	s.applyPlanEffects(ctx, s.planCtl.Enter(s.model, plan.WithMode("research"), WithTask(topic)))
	return s.planCtl.Researching()
}

// ExitPlan leaves plan or research mode, restoring the prior model. approved distinguishes
// an /execute handoff (Approve: pins the contract, arms the apply turn) from a
// /cancel (Cancel: abandon); either way the lifecycle event is recorded.
func (s *Session) ExitPlan(ctx context.Context, approved bool) {
	if !s.planCtl.Analytical() {
		return
	}
	s.CancelActiveExplores()
	wasResearch := s.planCtl.Researching()
	task := strings.TrimSpace(s.planCtl.Slug())
	if task == "" {
		task = strings.TrimSpace(s.lastUserText)
	}
	var eff plan.Effects
	if approved && !wasResearch {
		var out plan.ApproveOutcome
		eff, out = s.planCtl.Approve(s.lastText)
		if out.Armed {
			// The approval authorizes the plan's steps: the judge may allow
			// what it covers during apply instead of prompting for each.
			s.auth.recordPlan(out.Contract, time.Now())
		}
	} else {
		eff = s.planCtl.Cancel() // clears the commit-gate one-shot structurally
	}
	s.applyPlanEffects(ctx, eff)
	// A cancelled plan is ABANDONED WORK, not erased work: without an episodic
	// record the focus reducer never learns the arc stopped mid-flight, and the
	// next session's orientation forgets the biggest open thread.
	if !wasResearch && !approved && task != "" {
		s.slog.Load().Append(sessionlog.Record{Kind: sessionlog.KindPlanCancelled, Text: s.redactor.Redact(task)})
	}
}

// notePlanTurn records a proposed/revised plan after a planning turn that
// produced output, advancing the revision counter for the memory trail.
func (s *Session) notePlanTurn(ctx context.Context) {
	s.applyPlanEffects(ctx, s.planCtl.NotePlanTurn(strings.TrimSpace(s.lastText) != ""))
}

// SessionID returns the current session id (set by Run/StartChat).
func (s *Session) SessionID() string { return s.sessionID }

// RunningShells snapshots this session's background shells that are still
// running — the live surface behind the footer "N shells" segment and the
// idle-row indicator. In-memory and mutex-cheap, so the TUI may call it on
// the render path (unlike the agent count, which polls the filesystem).
func (s *Session) RunningShells() []jobs.View {
	var out []jobs.View
	for _, v := range s.bgJobs.List() {
		if v.Status == jobs.Running {
			out = append(out, v)
		}
	}
	return out
}

// Model returns the active model id.
func (s *Session) Model() string { return s.model }

// ServingModel returns the model that ACTUALLY served the last main call — which differs
// from Model() when a turn escalates (e.g. an apply turn runs on Opus while the session
// default is Sonnet). The footer uses this so it reflects reality, not the static default.
func (s *Session) ServingModel() string {
	if m := s.servedSnapshot().model; m != "" {
		return m
	}
	if s.pin != "" {
		return s.pin
	}
	// Before any turn has served, prefer the gateway's everyday (cheap-lane) model if we
	// learned it at startup — so the banner/footer don't claim the bootstrap identity.
	if d := s.servingDefaultSnapshot(); d != "" {
		return d
	}
	return s.model
}

// DisplayModel is what the cockpit (footer/banner//status) shows as THE model:
// the /model pin when one is set — the user picked it, so that's the identity,
// even before the first pinned turn serves (ServingModel would still show the
// pre-pin lane) — else the served/default model. The ⇄ line keeps reporting
// per-turn serving reality (absorbs included).
func (s *Session) DisplayModel() string {
	if s.pin != "" {
		return s.pin
	}
	return s.ServingModel()
}

// ProviderLabel names WHO serves the session — the footer's "provider ·
// model" word before the model name. It reads the execution binding (the one
// source every call rides), so it is right from the first frame and right
// after a /model switch. A subscription (claude-sub/codex/copilot/grok-sub)
// reads "claude" / "codex" / "github" / "grok" via ServingLabel; an exported
// key names its vendor plain (the footer's separate "byok" segment already
// says whose key it was); a custom endpoint shows its name; the gateway shows
// the model's catalog vendor. "" only when nothing resolves.
func (s *Session) ProviderLabel() string {
	if s.runner != nil {
		if b, ok, err := s.runner.Binding(); err == nil && ok {
			if l := bindingSourceLabel(b); l != "" {
				return l
			}
		}
	}
	if ep, ok := s.Endpoint(); ok && ep.Name != "" {
		return provider.ServingLabel(ep.Name)
	}
	if cm, ok := catalog.LookupModel(s.DisplayModel()); ok && cm.Vendor != "" {
		return cm.Vendor
	}
	return ""
}

// bindingSourceLabel renders a binding's credential source for the footer.
func bindingSourceLabel(b wire.ExecutionBinding) string {
	switch b.Source {
	case provider.SourceGateway:
		if v := catalog.ModelVendor(b.Model); v != "" {
			return v
		}
		return ""
	case provider.SourceEndpoint:
		return provider.ServingLabel(strings.TrimPrefix(b.Provider, "endpoint:"))
	}
	if v, kind, ok := provider.BackendSource(b.Source); ok && v != "" {
		if kind == "ownkey" {
			return v
		}
		return provider.ServingLabel(b.Source)
	}
	return ""
}

// ServedByok reports whether the LAST main call served on the user's own
// provider key — the footer's per-turn byok segment. Strictly last-turn state:
// recordServed writes it unconditionally, so a non-BYOK turn clears it.
func (s *Session) ServedByok() bool {
	return s.servedSnapshot().byok
}

// ServedBy returns a compact label for WHO served the last call — the cheap-lane model's
// short name (e.g. "glm-5p1") when the cheap lane served it, else the model short name
// ("sonnet"/"haiku"). Used to tag a scout's Explore marker so you can see, per fan-out,
// whether it hit the cheap lane or fell back to Anthropic. "" if nothing served yet.
func (s *Session) ServedBy() string {
	v := s.servedSnapshot() // one snapshot — don't re-enter ServingModel (a second lock/snapshot)
	if isCheapLane(v.backend) && v.pool != "" {
		return v.pool
	}
	if v.backend == "" {
		return ""
	}
	m := v.model
	if m == "" {
		m = s.model
	}
	return provider.ShortModel(m)
}

// ThinkingEffort returns the current turn's thinking-effort label for the status line
// ("low"/"medium"/"high"/…), or "" when thinking is off (so the spinner shows it only
// while the model is actually thinking).
func (s *Session) ThinkingEffort() string {
	s.dispMu.Lock()
	e := s.turnEffort
	s.dispMu.Unlock()
	if e == wire.EffortOff {
		return ""
	}
	return string(e)
}

// ReasoningDisplay describes the effort the next call actually runs at, for
// the status line and footer: "medium effort", "default effort", or, when the
// model lacks the chosen level, "max effort, runs as xhigh". "" when the model
// doesn't think (no declared levels and not a reasoning model) or effort is off.
func (s *Session) ReasoningDisplay() string {
	model := s.DisplayModel()
	if model == "" {
		model = s.ServingModel()
	}
	e := wire.Effort(s.ThinkingEffort())
	if e == wire.EffortOff {
		e = s.effortOverride
	}
	return EffortLabel(model, e)
}

// EffortLabel is the pure model+effort description behind ReasoningDisplay and
// the served-by line. Equal labels on different vendors are not equal budgets,
// so it only ever names the native level the model runs, never a translation.
func EffortLabel(model string, e wire.Effort) string {
	if e == wire.EffortOff {
		return ""
	}
	cm, known := catalog.LookupModel(model)
	if known && len(cm.Efforts) == 0 && !cm.Reasoning {
		return "" // a non-reasoning model: nothing to show
	}
	if e == wire.EffortDefault {
		return "default effort"
	}
	if got := catalog.ResolveEffort(model, string(e)); got != string(e) {
		return string(e) + " effort, runs as " + got
	}
	return string(e) + " effort"
}

// Mode returns the active permission mode.
func (s *Session) Mode() permissions.Mode {
	s.modeMu.RLock()
	defer s.modeMu.RUnlock()
	return s.mode
}

// Root returns the project root.
func (s *Session) Root() string { return s.root }

// AddObjective records a human-authored goal for this project (the `/goal`
// command). Objectives are never inferred; this is the user asserting one.
func (s *Session) AddObjective(ctx context.Context, title string) (string, error) {
	o, err := objectives.New(s.store).Add(ctx, title, 0, "")
	if err != nil {
		return "", err
	}
	return o.ID, nil
}
