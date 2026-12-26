package runtime

// enginehost.go is the coding session's side of the shared agent loop: what a
// terminal coding agent adds around model calls and tool batches.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/engine"
	"github.com/memcode-ai/memcode/engine/wire"
	"github.com/memcode-ai/memcode/internal/agent/plan"
	"github.com/memcode-ai/memcode/internal/events"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/sessionlog"
)

// chatHost drives a single-shot or interactive turn.
type chatHost struct {
	s          *Session
	sys        promptSpec
	startPhase plan.Phase
	turn       *engine.Turn

	committedOut    int  // output tokens from completed calls this turn (live ↓ counter)
	iterations      int  // set when finishing a plan counted further calls
	checkpointApply bool // the batch in flight belongs to an apply contract
}

var _ engine.Host = (*chatHost)(nil)

func (h *chatHost) Call(ctx context.Context, messages *[]wire.Message) (wire.Response, error) {
	s := h.s
	// A mid-turn EnterPlan flips planCtl.Active, but sys was captured at turn
	// start. Re-tag it so the rest of this turn composes the plan doctrine and
	// routes as a plan turn.
	if pol := s.analysisPolicy(ctx); pol != nil {
		if h.sys.mode != pol.Mode {
			h.sys = h.sys.withMode(pol.Mode)
		}
	}
	// Thinking depth is the user's choice (/effort), the same on every turn.
	eff := s.turnEffort
	// Thinking shares max_tokens, so deep effort gets the plan-sized ceiling.
	maxTok := mainMaxTokens
	if deepEffort(eff) {
		maxTok = planMaxTokens
	}
	resp, err := s.completeManaged(ctx, s.purpose, h.sys.request(wire.Request{
		Messages: *messages, Tools: s.toolDefsFor(ctx),
		Effort: eff, MaxTokens: maxTok,
	}), messages, h.committedOut, s.analysisPolicy(ctx) != nil, true) // suppress prose while gathering in analytical mode
	if err != nil {
		return resp, err
	}
	// The main conversation call's input size is the context fill the footer
	// shows. Classify and reflect calls must not set it.
	s.recordServed(func(v *servedState) { v.ctxTokens = resp.TotalInput() })
	h.committedOut += resp.OutputTokens
	if txt := strings.TrimSpace(resp.Text()); txt != "" {
		s.lastText = txt
		cp := txt
		s.latestText.Store(&cp)
	}
	return resp, nil
}

func (h *chatHost) Compact(ctx context.Context, messages *[]wire.Message) (string, bool) {
	return h.s.recoverContextOverflow(ctx, messages)
}

func (h *chatHost) Notify(e engine.Event) { h.s.notifyEngine(e) }

func (s *Session) notifyEngine(e engine.Event) {
	switch e.Kind {
	case engine.EventOverflowRecovered:
		s.printf("%s\n", metaStyle.Render("  ⊙ context overflow — "+e.Text+"; retrying"))
	case engine.EventToolLeak:
		s.printf("%s\n", metaStyle.Render(fmt.Sprintf("  ⓘ %q arrived as text, not a tool call — asking the model to re-issue it (round %d)", e.Name, e.Round)))
	}
}

// Failed turns a model error into the line the user sees. Transient transport
// failures were already retried on the same call inside complete().
func (h *chatHost) Failed(ctx context.Context, err error) error {
	s := h.s
	if ctx.Err() != nil { // the user cancelled this turn
		s.printf("\n■ interrupted.\n")
		return nil
	}
	// Each of these needs the user. The turn stops, and the error is consumed so
	// it is not printed a second time as a raw "error:".
	stop := func(line string) error {
		s.turnFailed.Store(true)
		s.printf("\n■ %s\n", metaStyle.Render(line))
		return nil
	}
	var quotaExh *provider.ErrQuotaExhausted
	switch {
	case errors.Is(err, wire.ErrInsufficientCredit):
		return stop("Credits exhausted — add your own API keys with /apikeys, or manage your plan and credits at https://memcode.ai/account/billing")
	case errors.Is(err, wire.ErrSubscriptionRequired):
		return stop("Subscription required — choose a plan at https://memcode.ai/account/billing")
	case errors.Is(err, wire.ErrAccountLocked):
		// A billing lock never blocks the user's own keys.
		return stop("Balance negative — hosted models paused. Settle it at https://memcode.ai/account/billing, or keep working on your own keys with /apikeys")
	case errors.Is(err, wire.ErrByokKeyFailed):
		// The session is bound to that key: nothing reissues the turn on
		// memcode credits. Choosing credits is a new selection (/model).
		return stop("Your API key was rejected — fix or remove it with /apikeys")
	case errors.As(err, &quotaExh):
		// Reaching here means the limit could not be waited out. Never guess a
		// reset and never switch credentials.
		why := "execution stopped"
		if quotaExh.Suspendable() {
			why = "execution stopped: the provider kept refusing past its reported reset"
		}
		return stop(quotaExh.Notice(time.Local) + " — " + why)
	case errors.Is(err, wire.ErrUnauthorized):
		// Signed out: disconnect so the front-end's signed-out gate takes over.
		s.ClearCredentials()
		s.turnFailed.Store(true)
		s.printf("\n○ %s\n", metaStyle.Render("Signed out — your saved login is no longer valid. Run /login to reconnect."))
		return nil
	}
	return err
}

func (h *chatHost) Steer() (string, func([]wire.Message)) {
	return h.s.steerNote("  ↳ steering — received your update before finishing; continuing", h.s.conversational)
}

// steerNote stages anything the user added mid-turn. delivered records it once
// the engine has put the note in the conversation.
func (s *Session) steerNote(announce string, persist bool) (string, func([]wire.Message)) {
	steers := s.stageAvailableSteers()
	if len(steers) == 0 {
		return "", nil
	}
	s.recordSteerConstraint(steers)
	return buildSteerNote(steers), func(messages []wire.Message) {
		s.printf("%s\n", metaStyle.Render(announce))
		for _, st := range steers {
			s.slog.Load().Append(sessionlog.Record{Kind: sessionlog.KindUserMessage, Text: st})
		}
		if persist {
			_ = s.persistTranscript(&ChatState{messages: messages})
		}
	}
}

// Finish handles a reply with no tool calls: the apply contract, the broken-edit
// check, the stall nudge, or planning reflection.
func (h *chatHost) Finish(ctx context.Context, messages *[]wire.Message, resp wire.Response) (again, completed bool, err error) {
	s := h.s
	if s.analysisPolicy(ctx) == nil {
		// CONTRACT CONTINUATION (apply): an approved plan's completion is a STATE the
		// runtime owns — every contract step done, or an explicit stop put to the user
		// via ask_user — never an inference from the model pausing for prose. A no-tool
		// response mid-contract is just a pause: the loop keeps driving the next
		// pending step. Progress-bounded, not round-bounded: a continuation that
		// doesn't change the todo state counts toward maxApplyContinuations (so a
		// model that can't advance still terminates); real progress resets the bound.
		if s.planCtl.IsApplying() {
			cur := s.todosSnapshot() // todos are mutated cross-thread (DeferWhilePlanning)
			rem := classifyRemaining(cur, s.RunningJobs())
			if rem.actionable == 0 && rem.blocked+rem.waiting > 0 {
				// Nothing the model can do now: the rest waits on the user or on
				// background work that wakes the session when it finishes. Go idle.
				s.printf("%s\n", metaStyle.Render(fmt.Sprintf(
					"  ⓘ plan paused: %d step(s) awaiting you, %d awaiting background work", rem.blocked, rem.waiting)))
				s.emit(ctx, events.KindNote, map[string]any{"note": "apply_paused", "blocked": rem.blocked, "waiting": rem.waiting})
			}
			if pending := rem.actionable; pending > 0 {
				if sig := todoSig(cur); sig != s.turn.lastTodoSig {
					s.turn.lastTodoSig, s.turn.applyConts = sig, 0
				}
				if s.turn.applyConts < maxApplyContinuations {
					s.turn.applyConts++
					s.printf("%s\n", metaStyle.Render(fmt.Sprintf("  ⓘ %d plan step(s) pending — continuing", pending)))
					*messages = append(*messages, wire.Message{Role: "assistant", Blocks: engine.NonEmptyAssistant(resp.Blocks)})
					*messages = append(*messages, wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: applyContinue}}})
					s.emit(ctx, events.KindNote, map[string]any{"note": "apply_continuation", "pending": pending})
					return true, false, nil
				}
				s.printf("%s\n", metaStyle.Render(fmt.Sprintf("  ⚠ apply ended with %d step(s) still pending — the model stopped advancing", pending)))
			}
		}
		// COMPLETION GATE: don't let the agent declare done on top of a file it
		// broke. If anything it edited no longer parses, nudge it to fix forward
		// and keep looping. Bounded (healRounds) so an unfixable error can't spin.
		if nudge := s.brokenEditNudge(); nudge != "" && s.turn.healRounds < maxHealRounds {
			if s.turn.healRounds == 0 {
				s.turn.firstBreak = nudge // the failure evidence, before repair rewrites it
			}
			s.turn.healRounds++
			s.printf("%s\n", metaStyle.Render(fmt.Sprintf("  ⓘ self-check — an edited file doesn't parse; fixing before finishing (round %d)", s.turn.healRounds)))
			*messages = append(*messages, wire.Message{Role: "assistant", Blocks: resp.Blocks})
			*messages = append(*messages, wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: nudge}}})
			return true, false, nil
		} else if nudge == "" && s.turn.healRounds > 0 && !s.turn.lessonDone {
			// The agent broke its own edits and REPAIRED them this turn — the
			// one moment failure and fix are both known. Distill the strategy
			// lesson (async; the turn doesn't wait on it).
			s.turn.lessonDone = true
			s.distillLesson(resp.Text())
		}
		// The turn is finishing. Note, asynchronously and invisibly, whether
		// the work it did looks like a standing job — evidence only; nothing
		// is shown and nothing is asked, because a turn belongs to the thing
		// the user actually requested.
		s.noteTaskShape(s.lastUserText, resp.Text())
		// A no-tools, no-TEXT response must NOT silently end the turn (the "sat on
		// idle" hang): surface it so the user sees something happened and can resend,
		// instead of an empty turn that looks like a freeze.
		if strings.TrimSpace(resp.Text()) == "" {
			// STALL net: an empty turn while todos remain is not "done" — it's a stall
			// (the model degraded, often after over-gathering — the SDK-migration
			// failure). Nudge it to resume the next pending step rather than silently
			// completing with work unfinished. Bounded so a truly stuck turn still ends.
			if pending := classifyRemaining(s.todosSnapshot(), s.RunningJobs()).actionable; pending > 0 && s.turn.stallRounds < maxStallRounds {
				s.turn.stallRounds++
				s.printf("%s\n", metaStyle.Render(fmt.Sprintf("  ⓘ stalled with %d task(s) pending — resuming (round %d)", pending, s.turn.stallRounds)))
				// resp.Blocks is EMPTY on the stall path (no text, no tools). Appending an
				// empty assistant message poisons history — the API rejects a message with
				// no content on the NEXT turn (400). Use a placeholder so alternation holds.
				*messages = append(*messages, wire.Message{Role: "assistant", Blocks: engine.NonEmptyAssistant(resp.Blocks)})
				*messages = append(*messages, wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: stallNudge}}})
				s.emit(ctx, events.KindNote, map[string]any{"note": "transaction_stalled_resume", "pending": pending})
				return true, false, nil
			}
			s.printf("\n%s\n", metaStyle.Render("(the model returned an empty turn — nothing to show; try resending or rephrasing)"))
		}
		// Keep the final text answer in the conversation history. Without this,
		// a tool-less response (the common case — the agent just replies in prose)
		// vanished from history, so the NEXT turn saw the prior question as
		// unanswered and re-answered it (e.g. re-describing a pasted screenshot
		// when later asked to "kill the shell"). Tool turns already append at the
		// bottom of the loop; the final text turn must too.
		*messages = append(*messages, wire.Message{Role: "assistant", Blocks: engine.NonEmptyAssistant(resp.Blocks)})
		s.recordTurn(resp.Text(), nil) // final assistant message → episodic log
		return false, true, nil
	}
	// EXECUTIVE REFLECTION: the planner stopped — does it actually have enough?
	// Structured triage of the remaining unknowns decides: research more
	// (tool-answerable), ask the user (user-only), or synthesize. Honor the model's
	// OWN verdict: as long as it says it needs more research, let it — a big task
	// legitimately wants many rounds, and forcing synthesis early just yields a plan
	// it can't write. No round cap: research ends when the reflection judges the
	// evidence sufficient; a model that only repeats itself is stopped by the
	// loop guard, never by a counter.
	pol := s.analysisPolicy(ctx)
	if pol.Mode == "research" {
		s.toolLine(true, "Reflect", "research", "", false)
		s.toolResult([]string{"Reviewing evidence and conclusions"})
	}
	refl := s.reflectGate(ctx, messages, &h.committedOut, pol.ReflectionMode)
	if refl.wantsMoreResearch() {
		var round int
		var msg string
		if s.planCtl.Planning() {
			round = s.planCtl.NoteReflect()
			msg = fmt.Sprintf("  ⓘ reflecting — gathering more before planning (round %d)", round)
		} else {
			s.turn.researchReflectRounds++
			round = s.turn.researchReflectRounds
			msg = fmt.Sprintf("  ⓘ reflecting — gathering more evidence (round %d)", round)
		}
		s.printf("%s\n", metaStyle.Render(msg))
		*messages = append(*messages, wire.Message{Role: "assistant", Blocks: resp.Blocks})
		*messages = append(*messages, wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: refl.researchNudge()}}})
		return true, false, nil
	}
	n, completed, err := s.finishPlan(ctx, h.sys, messages, h.committedOut, h.turn.Iteration, refl, pol)
	h.iterations = n
	return false, completed, err
}

// Execute checkpoints an apply batch, then runs it. Read-only calls run
// concurrently and mutating ones serially; user pre_tool_use hooks can veto.
func (h *chatHost) Execute(ctx context.Context, messages []wire.Message, uses []wire.Block) ([]wire.Block, bool, error) {
	s := h.s
	h.checkpointApply = s.conversational && s.planCtl.IsApplying()
	if err := s.beginApplyBatch(messages, uses); err != nil {
		return nil, false, fmt.Errorf("checkpoint before tool dispatch: %w", err)
	}
	results := s.executeBatchHooked(ctx, uses)
	return results, changedState(uses, results), nil
}

func (h *chatHost) Executed(_ context.Context, messages []wire.Message, resp wire.Response) error {
	s := h.s
	s.clearApplyBatch()
	if h.checkpointApply && s.turn.fatalErr == nil {
		if err := s.persistTranscript(&ChatState{messages: messages}); err != nil {
			return fmt.Errorf("checkpoint after tool dispatch: %w", err)
		}
	}
	s.recordTurn(resp.Text(), resp.ToolUses()) // episodic log: assistant text + meaningful actions
	return nil
}

func (h *chatHost) Stalled(why string, stop bool) error {
	s := h.s
	if !stop {
		s.printf("%s\n", metaStyle.Render("  ⓘ possible loop — "+why+"; asking the model to change approach"))
		s.emit(context.Background(), events.KindNote, map[string]any{"note": "loop_nudge", "why": why})
		return nil
	}
	s.turnFailed.Store(true)
	s.printf("\n■ %s\n", metaStyle.Render("stopped: "+why+" — this is a loop, not progress. Completed work is kept; resend with new direction to continue."))
	s.emit(context.Background(), events.KindNote, map[string]any{"note": "loop_stopped", "why": why})
	return nil
}

// Continue runs at the safe boundary between a finished batch and the next
// model call, where every tool_use has its tool_result.
func (h *chatHost) Continue(ctx context.Context, messages *[]wire.Message) (done, completed bool, err error) {
	s := h.s
	// A delegated worker hit a terminal failure: it cannot succeed on a retry.
	if s.turn.fatalErr != nil {
		return true, false, s.turn.fatalErr
	}
	// execute_plan fired in this batch. End the plan turn now: the chained apply
	// turn is the one sanctioned execution, and continuing here would run the
	// work twice. The apply turn itself STARTS in Applying, so only the
	// Planning→Applying edge ends a turn.
	if h.startPhase.Planning() && s.planCtl.IsApplying() {
		return true, true, nil
	}
	if s.hasStagedResume() {
		return true, true, nil
	}
	// Buffered steers, then results of background work that finished mid-turn,
	// join this turn instead of waiting behind it.
	s.foldPendingSteers(messages, true)
	if n := s.foldBackground(messages); n > 0 {
		s.printf("%s\n", metaStyle.Render(fmt.Sprintf("  ↳ background work finished — folding %d result(s) into this turn", n)))
	}
	// Keep the footer's context meter current after appending all of that.
	s.refreshLiveProjection(*messages)
	// The user chose to stop this turn from an approval prompt.
	if s.turn.interrupted {
		s.turn.interrupted = false
		s.printf("\n■ stopped this turn at your request.\n")
		return true, false, nil
	}
	// A denial with a redirection is already in the tool results: carry on so the
	// model reads it.
	s.turn.redirected = false
	return false, false, nil
}

// draftHost writes a plan: it researches as needed and ends on the first reply
// that is prose, which is the plan.
type draftHost struct {
	s            *Session
	sys          promptSpec
	committedOut *int

	resp wire.Response
	plan string
}

var _ engine.Host = (*draftHost)(nil)

func (h *draftHost) Call(ctx context.Context, messages *[]wire.Message) (wire.Response, error) {
	s := h.s
	req := wire.Request{Messages: *messages, Tools: s.toolDefsFor(ctx), Effort: s.effortOverride, MaxTokens: planMaxTokens}
	resp, err := s.completeManaged(ctx, llm.Synth, h.sys.withFact("nudge", "wrapup").request(req), messages, *h.committedOut, false, true)
	h.resp = resp
	if err == nil {
		*h.committedOut += resp.OutputTokens
	}
	return resp, err
}

func (h *draftHost) Compact(ctx context.Context, messages *[]wire.Message) (string, bool) {
	return h.s.recoverContextOverflow(ctx, messages)
}

func (h *draftHost) Notify(e engine.Event) { h.s.notifyEngine(e) }

func (h *draftHost) Failed(_ context.Context, err error) error { return err }

func (h *draftHost) Steer() (string, func([]wire.Message)) {
	return h.s.steerNote("  ↳ steering — updating plan with your latest instructions", false)
}

func (h *draftHost) Finish(_ context.Context, _ *[]wire.Message, resp wire.Response) (bool, bool, error) {
	h.plan = strings.TrimSpace(resp.Text())
	return false, true, nil
}

// Execute runs a final read, an investigation or a clarifying question the model
// needs before it can write the plan.
func (h *draftHost) Execute(ctx context.Context, _ []wire.Message, uses []wire.Block) ([]wire.Block, bool, error) {
	results := h.s.executeBatchHooked(ctx, uses)
	return results, changedState(uses, results), nil
}

func (h *draftHost) Executed(_ context.Context, _ []wire.Message, resp wire.Response) error {
	h.s.recordTurn(resp.Text(), resp.ToolUses())
	return nil
}

func (h *draftHost) Stalled(why string, stop bool) error {
	if !stop {
		return nil
	}
	h.s.turnFailed.Store(true)
	return fmt.Errorf("stopped while writing the plan: %s — a loop, not progress", why)
}

func (h *draftHost) Continue(_ context.Context, messages *[]wire.Message) (bool, bool, error) {
	s := h.s
	if n := s.foldBackground(messages); n > 0 {
		s.printf("%s\n", metaStyle.Render(fmt.Sprintf("  ↳ background work finished — folding %d result(s) into plan", n)))
	}
	if s.turn.fatalErr != nil {
		return true, false, s.turn.fatalErr
	}
	return false, false, nil
}
