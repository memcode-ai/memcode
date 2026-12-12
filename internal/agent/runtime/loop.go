package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/events"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/providers/provcore"
	"github.com/memcode-ai/memcode/internal/sessionlog"
	"github.com/memcode-ai/memcode/internal/statedir"
	"github.com/memcode-ai/memcode/internal/todos"
	"github.com/memcode-ai/memcode/internal/wire"
)

// maxOverflowRetries bounds the reactive compact-and-retry within a single turn, so
// a prompt that can't be shrunk below the window (e.g. one giant tool result) fails
// cleanly instead of spinning.
const maxOverflowRetries = 2

// maxStreamRetries bounds the per-call retry on a transient gateway stream cut, so a
// genuinely-down gateway fails cleanly instead of looping.
const maxStreamRetries = 3

// maxStallRounds bounds the empty-turn resume nudge so a genuinely stuck turn still ends.
const maxStallRounds = 2

// stallNudge resumes a turn that returned empty while work is still pending.
const stallNudge = "You returned an empty response, but there are still pending steps. Don't stop here — pick the next pending todo and do it now, using what you've already gathered. If you're blocked or the plan turns out to be wrong, say so explicitly (don't stall silently)."

// maxApplyContinuations bounds NO-PROGRESS apply continuations (todo state unchanged since
// the last one). Continuations with real progress reset the count — a long plan may pause
// for prose many times; only spinning without advancing terminates the run.
const maxApplyContinuations = 3

// applyContinue drives the next contract step after the model paused for prose mid-apply.
// Completion of an apply is runtime-owned state (see the contract-continuation branch in
// runLoop), so this is the loop's answer to a pause — not a behavioral rule for the model.
const applyContinue = "[Runtime continuation — not a user message.] The approved contract is unchanged. Carry out the next executable step; do not request plan approval again. If a specific step requires additional authorization or cannot proceed, mark that step blocked and report the dependency."

// todoSig fingerprints the todo list's progress state so apply continuations can tell
// advancing from spinning.
func todoSig(l todos.List) string {
	var b strings.Builder
	for _, it := range l {
		b.WriteString(it.Status)
		b.WriteByte(';')
	}
	return b.String()
}

// remainingWork classifies the unfinished todo items for the continuation
// gates. Only ACTIONABLE work (pending, or active with nothing running in the
// background for it) justifies driving the model on. Blocked items wait on the
// user; active items while a background job runs wait on that job — its
// completion is delivered as a wake-up turn, so the loop must go idle instead
// of re-prompting a model that has nothing to do but poll.
type remainingWork struct {
	actionable int // pending, or active with no background job running
	blocked    int // waiting on the user / an approval
	waiting    int // active while a background job runs
}

func classifyRemaining(l todos.List, runningJobs int) remainingWork {
	var r remainingWork
	for _, it := range l {
		switch it.Status {
		case todos.StatusDone, todos.StatusSkipped:
		case todos.StatusBlocked:
			r.blocked++
		case todos.StatusActive:
			if runningJobs > 0 {
				r.waiting++
			} else {
				r.actionable++
			}
		default:
			r.actionable++
		}
	}
	return r
}

// pendingTodos reports how many tracked todo items are not yet done/skipped — the signal
// that an empty turn mid-task is a STALL, not completion.
func pendingTodos(l todos.List) int {
	n := 0
	for _, it := range l {
		if it.Status != todos.StatusDone && it.Status != todos.StatusSkipped {
			n++
		}
	}
	return n
}

// planWrapUp is appended to the plan-mode system prompt once the research budget
// is spent: it forces the model to synthesize the plan from what it has.
// minPlanLen: a synthesis shorter than this isn't a plan — it's a stall stub (the
// model trying to 'check one more thing' with no tools). Triggers one regenerate.
const minPlanLen = 400

// planMaxTokens is the output budget for plan SYNTHESIS. The plan is the deliverable
// and "long, well-structured output is expected here" — and with adaptive thinking ON
// (EffortHigh) the thinking shares this budget, so the old 8192 truncated big plans
// mid-sentence (stop_reason=max_tokens). Synthesis is streamed, so a large cap is safe
// (no HTTP timeout); Opus tops out at 128K output. Generous on purpose.
const planMaxTokens = 32000

// mainMaxTokens is the output budget for ordinary (non-plan) turns. Left unset, the provider
// defaults to a tiny 4096 — and because adaptive thinking SHARES the output budget, a
// high-effort turn would spend the whole 4096 on HIDDEN reasoning and emit ZERO tool calls,
// so the turn "thinks hard and does nothing" even though it has every tool. (Plan synthesis
// already learned this — see planMaxTokens.) Reserve real room; a high-effort turn gets the
// full planMaxTokens since its thinking is the largest.
const mainMaxTokens = 16384

// buildSteerNote wraps drained mid-turn steer(s) in the instructional frame the model sees.
// Steers are, by definition, the RELATED case (the background classifier only folds a queued
// follow-up in as a steer when it judges it a refinement of the current task — see
// ClassifyFollowups/foldQueued) — so they belong folded together, not split into separate
// todo items; a todo per steer would be busywork for what's really one task. Several can
// still land in the SAME drain (an explicit `+message` alongside a batch the classifier just
// folded in one pass), so the note goes plural to name the count instead of describing a
// joined list as singular "it" — but the instruction stays "fold them all in", matching the
// singular case. (Genuinely SEPARATE/disparate requests are a different path entirely: they
// stay queued, not steered, and get tracked as their own todo — see RunFollowupClassifier.)
func (s *Session) hasPendingSteers() bool {
	if s.readOnly || s.purpose != llm.MainLoop {
		return false
	}
	s.mu.Lock()
	hasBuffered := len(s.recoveredSteers) > 0 || len(s.preStagedSteers) > 0
	s.mu.Unlock()
	if hasBuffered {
		return true
	}
	if s.pendingSteerSnap != nil {
		return len(s.pendingSteerSnap()) > 0
	}
	s.steerPeekMu.Lock()
	defer s.steerPeekMu.Unlock()
	s.mu.Lock()
	if len(s.recoveredSteers) > 0 || len(s.preStagedSteers) > 0 {
		s.mu.Unlock()
		return true
	}
	s.mu.Unlock()
	if s.steerStage != nil {
		if staged := s.steerStage(); len(staged) > 0 {
			s.mu.Lock()
			s.preStagedSteers = append(s.preStagedSteers, staged...)
			s.mu.Unlock()
			return true
		}
	} else if s.steerDrain != nil {
		if drained := s.steerDrain(); len(drained) > 0 {
			s.mu.Lock()
			s.recoveredSteers = append(s.recoveredSteers, drained...)
			s.mu.Unlock()
			return true
		}
	}
	return false
}

func (s *Session) stageAvailableSteers() []string {
	var out []string
	s.mu.Lock()
	if len(s.recoveredSteers) > 0 {
		out = append(out, s.recoveredSteers...)
		s.recoveredSteers = nil
	}
	if len(s.preStagedSteers) > 0 {
		out = append(out, s.preStagedSteers...)
		s.preStagedSteers = nil
	}
	s.mu.Unlock()
	if s.steerStage != nil {
		out = append(out, s.steerStage()...)
	} else if s.steerDrain != nil {
		out = append(out, s.steerDrain()...)
	}
	return out
}

func (s *Session) commitStagedSteers() {
	if s.steerDispatched != nil {
		s.steerDispatched()
	}
}

func (s *Session) rollbackStagedSteers(restoredRecovered []string) {
	if len(restoredRecovered) > 0 {
		s.mu.Lock()
		s.recoveredSteers = append(append([]string(nil), restoredRecovered...), s.recoveredSteers...)
		s.mu.Unlock()
	}
	if s.steerUnstage != nil {
		s.steerUnstage()
	}
}

func (s *Session) foldPendingSteers(messages *[]wire.Message, announce bool) []string {
	if messages == nil || s.purpose != llm.MainLoop {
		return nil
	}
	steers := s.stageAvailableSteers()
	if len(steers) == 0 {
		return nil
	}
	s.recordSteerConstraint(steers)
	note := buildSteerNote(steers)
	*messages = appendUserTurn(*messages, []wire.Block{{Type: "text", Text: note}})
	if announce {
		s.printf("%s\n", metaStyle.Render("  ↳ steering — folding your note into this task"))
	}
	for _, st := range steers {
		s.slog.Load().Append(sessionlog.Record{Kind: sessionlog.KindUserMessage, Text: st})
	}
	if s.conversational {
		_ = s.persistTranscript(&ChatState{messages: *messages})
	}
	return steers
}

func buildSteerNote(steers []string) string {
	if len(steers) > 1 {
		return fmt.Sprintf("[steering — the user added %d notes while you were working. They are "+
			"high-priority refinements of/additions to the CURRENT task, not new future turns. Fold "+
			"them all into what you are doing, and open your next message with one short line "+
			"acknowledging what changed before continuing.]\n", len(steers)) +
			strings.Join(steers, "\n")
	}
	return "[steering — the user added this while you were working. It is a high-priority " +
		"refinement of the CURRENT task, not a new task. Fold it into what you are doing, and " +
		"open your next message with one short line acknowledging what changed (e.g. \"Got it — " +
		"switching to X\") before continuing.]\n" + strings.Join(steers, "\n")
}

// runLoop drives the model↔tool loop on *messages until the model stops or the
// iteration cap is hit. Shared by single-shot Run and interactive Chat.
//
// Plan mode is special: research turns run on the cheap research model with their
// prose SUPPRESSED (the deliverable is the plan, not the "let me look at X"
// narration — tool/explore markers carry the UX). When research ends, the actual
// plan is produced by a DISTINCT call on the planner model with tools off (see
// synthesizePlan) — never by the research model just because it stopped calling
// tools.
func (s *Session) runLoop(ctx context.Context, sys promptSpec, messages *[]wire.Message) (iterations int, completed bool, err error) {
	ctx, endSleep := s.BeginSleepWork(ctx, "loop")
	defer endSleep()
	if s.purpose == llm.MainLoop {
		c := ctx
		prevSleepCtx := s.activeTurnSleepCtx.Swap(&c)
		defer s.activeTurnSleepCtx.Store(prevSleepCtx)
	}
	if !s.readOnly {
		stopCancel := context.AfterFunc(ctx, func() { _ = s.CancelActiveExplores() })
		defer stopCancel()
	}
	s.turnRunning.Store(true)
	defer s.turnRunning.Store(false)
	committedOut := 0       // output tokens from completed model calls this turn (live ↓ counter)
	s.turn = newTurnState() // fresh per-turn loop state (heal/stall rounds, gather, editedPaths, servedLine, interrupted)
	s.planCtl.BeginTurn()   // a presented plan goes back to Researching — no plan rendered YET this turn
	// The phase THIS turn started in. execute_plan moves the machine Presented→Applying
	// mid-loop; the break below fires ONLY on that Planning→Applying edge. The chained
	// APPLY turn starts with Phase()==Applying already (not Planning), so it is immune to
	// the break by construction — it must NOT bail after one tool batch.
	startPhase := s.planCtl.Phase()
	overflowRetries := 0 // reactive compact-and-retry budget (per turn)
	// FOCUS DECAY: entering a new turn, clear the previous turns' stale tool
	// dumps once the transcript is heavy — before they're re-sent another N times.
	s.evictOnTurnStart(messages)
	// Persist per-turn gather telemetry (mode/reads/re-reads) so an expensive turn is
	// diagnosable from data later (/analyze). Only when the turn actually gathered.
	// The same counts feed the cross-turn HOT set so the evictor stops thrashing
	// paths the session keeps re-reading.
	defer func() {
		if s.turn.gather != nil && s.turn.gather.total > 0 {
			mode, budget := s.gatherMode()
			if mode == "chat" && (startPhase.Planning() || isResearchTurn(ctx)) {
				// Completed /research exits research mode at synthesis end before this
				// defer runs; preserve its analytical gather attribution.
				mode, budget = "plan", planGatherBudget
			}
			sum := s.turn.gather.summary(mode, budget)
			if s.scope != "" { // scout sub-agents tag their scope so /analyze can attribute over-reads
				sum["scope"] = s.scope
			}
			s.emit(ctx, events.KindGatherSummary, sum)
			s.noteHotPaths(s.turn.gather.byTarget)
		}
	}()
	// No iteration or tool-call budget: the loop runs until the work is done,
	// the user stops it, an unrecoverable error or a needed decision ends it,
	// or a usage limit suspends it. Stalls are caught by evidence (loopguard.go).
	for iterations = 1; ; iterations++ {
		// A mid-turn EnterPlan flips planCtl.Active, but `sys` was captured at turn start
		// (pre-plan, Mode "exec"/"chat"). Re-tag it to "plan" so the REST of this turn both
		// composes the plan doctrine AND routes as a plan turn — without this the next call
		// goes out as a non-plan high-effort turn and the gateway escalates it to Opus. Done
		// once (after the swap sys.mode == "plan"); finishPlan/reflectGate then see it too.
		if pol := s.analysisPolicy(ctx); pol != nil {
			if sys.mode != pol.Mode {
				sys = sys.withMode(pol.Mode)
			}
		}
		// Thinking depth is the user's choice (/effort), the same on every turn
		// and in plan mode. Nothing raises it on its own: not a hard-looking
		// message, not a self-heal round, not planning. The model can still
		// adjust its own depth within a turn through the reasoning tool.
		eff := s.turnEffort
		// Budget the output so thinking (which shares max_tokens) can't starve the tool calls.
		// Deep effort = the largest hidden reasoning → give it the full plan-sized ceiling;
		// it's a CEILING, not a target, so the model still stops when done.
		maxTok := mainMaxTokens
		if deepEffort(eff) {
			maxTok = planMaxTokens
		}
		resp, err := s.completeManaged(ctx, s.purpose, sys.request(wire.Request{
			Messages: *messages, Tools: s.toolDefsFor(ctx),
			Effort: eff, MaxTokens: maxTok,
		}), messages, committedOut, s.analysisPolicy(ctx) != nil, true) // suppress prose while gathering in analytical mode
		if err != nil {
			if ctx.Err() != nil { // the user cancelled this turn
				s.printf("\n■ interrupted.\n")
				return iterations, false, nil
			}
			// Reactive overflow handling: the prompt overflowed the bound model's
			// window. Compact HARD at this safe boundary — the last model call didn't append
			// anything, so *messages still ends on a complete turn — and retry, including in
			// plan/research modes (proactive mid-turn eviction stays off there for cache
			// stability, but an actual window overflow must compact rather than crash).
			if errors.Is(err, wire.ErrContextOverflow) && overflowRetries < maxOverflowRetries {
				overflowRetries++
				if line, ok := s.recoverContextOverflow(ctx, messages); ok {
					s.printf("%s\n", metaStyle.Render("  ⊙ context overflow — "+line+"; retrying"))
					continue
				}
			}
			// Transient transport failures (a cut or silent stream) were already
			// retried on the SAME call inside complete(); retrying here as well
			// multiplied the attempts (and the minutes on "Thinking…").

			// Credits exhausted: a user-action error, not a transient one. Surface
			// a friendly message and stop the turn — no retry (buying credits is
			// not something the loop can fix). The gateway returned 402 with code
			// "insufficient_credits"; the client mapped it to the sentinel. The
			// error is CONSUMED (a return would double-print as a raw "error:").
			if errors.Is(err, wire.ErrInsufficientCredit) {
				s.turnFailed.Store(true)
				s.printf("\n■ %s\n", metaStyle.Render("Credits exhausted — add your own API keys with /apikeys, or manage your plan and credits at https://memcode.ai/account/billing"))
				return iterations, false, nil
			}
			// Subscription mandatory (2026-07-26): the gateway refuses every LLM
			// call for an unsubscribed org, BYOK included. User-action error —
			// consumed, no retry.
			if errors.Is(err, wire.ErrSubscriptionRequired) {
				s.turnFailed.Store(true)
				s.printf("\n■ %s\n", metaStyle.Render("Subscription required — choose a plan at https://memcode.ai/account/billing"))
				return iterations, false, nil
			}
			// Negative balance paused the hosted lane (2026-08-20: a billing
			// lock never blocks the user's own keys — the gateway keeps BYOK
			// serving via LimitToKeyed). Consumed, no retry.
			if errors.Is(err, wire.ErrAccountLocked) {
				s.turnFailed.Store(true)
				s.printf("\n■ %s\n", metaStyle.Render("Balance negative — hosted models paused. Settle it at https://memcode.ai/account/billing, or keep working on your own keys with /apikeys"))
				return iterations, false, nil
			}
			// The turn died on the user's OWN provider key. The session is bound
			// to that credential, so the turn stops: nothing reissues it on
			// memcode credits. Choosing credits is a new selection (/model).
			if errors.Is(err, wire.ErrByokKeyFailed) {
				s.turnFailed.Store(true)
				s.printf("\n■ %s\n", metaStyle.Render("Your API key was rejected — fix or remove it with /apikeys"))
				return iterations, false, nil
			}
			// A subscription/exported key hit its usage window. The turn stops:
			// the session is bound to that lane, and serving it on other
			// credentials (the gateway) would break the binding.
			// Reaching here means it could NOT be waited out: no reliable reset
			// time (spent credits, quota) or a reset that kept not arriving.
			// Stop and say so — never guess a reset, never switch credentials.
			var quotaExh *provider.ErrQuotaExhausted
			if errors.As(err, &quotaExh) {
				s.turnFailed.Store(true)
				why := "execution stopped"
				if quotaExh.Suspendable() {
					why = "execution stopped: the provider kept refusing past its reported reset"
				}
				s.printf("\n■ %s\n", metaStyle.Render(quotaExh.Notice(time.Local)+" — "+why))
				return iterations, false, nil
			}
			// Token rejected (401): the SESSION is signed out (expired or revoked
			// key). Disconnect the provider so the front-end's signed-out gate
			// takes over (no more doomed dispatches), and say what fixes it.
			// ONE friendly line — the error is consumed here (returning it would
			// double-print as a raw "error:" too).
			if errors.Is(err, wire.ErrUnauthorized) {
				s.ClearCredentials()
				s.turnFailed.Store(true)
				s.printf("\n○ %s\n", metaStyle.Render("Signed out — your saved login is no longer valid. Run /login to reconnect."))
				return iterations, false, nil
			}
			return iterations, false, err
		}
		// This is the MAIN conversation call (full message history) — its input size
		// is the current context fill, which the footer's "ctx N%" meter reads. Only
		// set it here, not on classify/reflect calls (their tiny prompts would make the
		// meter flicker).
		s.recordServed(func(v *servedState) { v.ctxTokens = resp.TotalInput() })
		committedOut += resp.OutputTokens
		if txt := strings.TrimSpace(resp.Text()); txt != "" {
			s.lastText = txt
			cp := txt
			s.latestText.Store(&cp)
		}
		uses := resp.ToolUses()
		// Tool-call-leak self-heal: a GLM-family model on streaming endpoints sometimes emits
		// its tool call as TEXT ("<tool_call>NAME<arg_key>…") instead of a parsed tool_use —
		// an upstream streaming-parser bug (vLLM #42400/#39757/#36857), worse near the context
		// limit. The loop then sees zero tool_uses and dead-ends. Detect it, show the model its
		// own failed turn, and ask it to re-issue a REAL call — bounded so a persistent leak
		// can't spin. (Mitigation; the cures are non-streamed tool turns + smaller context.)
		if len(uses) == 0 && s.turn.toolLeakRounds < maxToolLeakRounds {
			if name := detectLeakedToolCall(resp.Text()); name != "" {
				s.turn.toolLeakRounds++
				s.printf("%s\n", metaStyle.Render(fmt.Sprintf("  ⓘ %q arrived as text, not a tool call — asking the model to re-issue it (round %d)", name, s.turn.toolLeakRounds)))
				*messages = append(*messages, wire.Message{Role: "assistant", Blocks: resp.Blocks})
				*messages = append(*messages, wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: toolLeakNudge}}})
				continue
			}
		}
		if len(uses) == 0 {
			// Deliver any pending steering that arrived during the in-flight call
			// BEFORE finalizing an obsolete no-tool reply or plan synthesis.
			if steers := s.stageAvailableSteers(); len(steers) > 0 {
				s.recordSteerConstraint(steers)
				note := buildSteerNote(steers)
				*messages = append(*messages, wire.Message{Role: "assistant", Blocks: nonEmptyAssistant(resp.Blocks)})
				*messages = append(*messages, wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: note}}})
				s.printf("%s\n", metaStyle.Render("  ↳ steering — received your update before finishing; continuing"))
				for _, st := range steers {
					s.slog.Load().Append(sessionlog.Record{Kind: sessionlog.KindUserMessage, Text: st})
				}
				if s.conversational {
					_ = s.persistTranscript(&ChatState{messages: *messages})
				}
				continue
			}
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
							*messages = append(*messages, wire.Message{Role: "assistant", Blocks: nonEmptyAssistant(resp.Blocks)})
							*messages = append(*messages, wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: applyContinue}}})
							s.emit(ctx, events.KindNote, map[string]any{"note": "apply_continuation", "pending": pending})
							continue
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
					continue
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
						*messages = append(*messages, wire.Message{Role: "assistant", Blocks: nonEmptyAssistant(resp.Blocks)})
						*messages = append(*messages, wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: stallNudge}}})
						s.emit(ctx, events.KindNote, map[string]any{"note": "transaction_stalled_resume", "pending": pending})
						continue
					}
					s.printf("\n%s\n", metaStyle.Render("(the model returned an empty turn — nothing to show; try resending or rephrasing)"))
				}
				// Keep the final text answer in the conversation history. Without this,
				// a tool-less response (the common case — the agent just replies in prose)
				// vanished from history, so the NEXT turn saw the prior question as
				// unanswered and re-answered it (e.g. re-describing a pasted screenshot
				// when later asked to "kill the shell"). Tool turns already append at the
				// bottom of the loop; the final text turn must too.
				*messages = append(*messages, wire.Message{Role: "assistant", Blocks: nonEmptyAssistant(resp.Blocks)})
				s.recordTurn(resp.Text(), nil) // final assistant message → episodic log
				return iterations, true, nil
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
			refl := s.reflectGate(ctx, messages, &committedOut, pol.ReflectionMode)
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
				continue
			}
			return s.finishPlan(ctx, sys, messages, committedOut, iterations, refl, pol)
		}
		*messages = append(*messages, wire.Message{Role: "assistant", Blocks: resp.Blocks})
		// Read-only calls in this turn run concurrently; mutating ones stay serial.
		// (Hooked: user pre_tool_use hooks can veto a call — see hooks.go.)
		checkpointApply := s.conversational && s.planCtl.IsApplying()
		if err := s.beginApplyBatch(*messages, uses); err != nil {
			*messages = (*messages)[:len(*messages)-1]
			return iterations, false, fmt.Errorf("checkpoint before tool dispatch: %w", err)
		}
		batchStart := time.Now()
		results := s.executeBatchHooked(ctx, uses)
		bc := batchContext{dur: time.Since(batchStart), mutated: changedState(uses, results), now: time.Now()}
		*messages = append(*messages, wire.Message{Role: "user", Blocks: results})
		s.clearApplyBatch()
		if checkpointApply && s.turn.fatalErr == nil {
			if err := s.persistTranscript(&ChatState{messages: *messages}); err != nil {
				return iterations, false, fmt.Errorf("checkpoint after tool dispatch: %w", err)
			}
		}
		s.recordTurn(resp.Text(), uses) // episodic log: assistant text + meaningful actions

		// Stall evidence, not a call count: identical calls with identical
		// results (judged by elapsed time when each one waited), a repeating
		// failure, or a cycle with no new result — reset by any state change.
		switch verdict, why := s.turn.loops.observeCtx(uses, results, bc); verdict {
		case loopNudge:
			s.printf("%s\n", metaStyle.Render("  ⓘ possible loop — "+why+"; asking the model to change approach"))
			*messages = appendUserTurn(*messages, []wire.Block{{Type: "text", Text: loopNudgeText(why)}})
			s.emit(ctx, events.KindNote, map[string]any{"note": "loop_nudge", "why": why})
		case loopStop:
			s.turnFailed.Store(true)
			s.printf("\n■ %s\n", metaStyle.Render("stopped: "+why+" — this is a loop, not progress. Completed work is kept; resend with new direction to continue."))
			s.emit(ctx, events.KindNote, map[string]any{"note": "loop_stopped", "why": why})
			return iterations, false, nil
		}

		// A delegated worker hit a terminal failure — it cannot succeed on a retry,
		// so end the turn with the real cause instead of looping on it.
		if s.turn.fatalErr != nil {
			return iterations, false, s.turn.fatalErr
		}

		// execute_plan fired this batch: ExitPlan just flipped the state machine into the
		// apply phase (Active→false, Applying→true). END the plan turn NOW — the chained
		// apply turn (runTurn's Applying branch) is the SINGLE sanctioned execution, run
		// from a clean context on the apply contract. Without this break the loop continues
		// with Active=false, so it falls through to the NORMAL branch with mutating tools
		// unlocked, the model obeys execute_plan's "implement the steps now" result, and the
		// work runs HERE too — then AGAIN in the chained apply turn (the double-execution /
		// re-verify-after-execute bug). The tool-result already told the model what's next.
		// Gate on the start phase: the break is the Planning→Applying EDGE, not the apply
		// turn itself (which STARTS in Applying — it must NOT bail after one batch).
		if startPhase.Planning() && s.planCtl.IsApplying() {
			return iterations, true, nil
		}
		if s.hasStagedResume() {
			return iterations, true, nil
		}

		// SAFE BOUNDARY for mid-turn steering: tool_use/tool_result are now paired and the
		// next model call hasn't started. Stage buffered steers into *messages now; they
		// are marked dispatched only when completeOnce sends a provider request carrying them.
		s.foldPendingSteers(messages, true)

		// SAME safe boundary: results of background work this agent started (a report-back
		// agent or background shell finished mid-turn) join the running turn as runtime
		// events instead of waiting behind it in the user's input queue.
		if n := s.foldBackground(messages); n > 0 {
			s.printf("%s\n", metaStyle.Render(fmt.Sprintf("  ↳ background work finished — folding %d result(s) into this turn", n)))
		}

		// Keep the footer's live projected context utilization up to date immediately
		// after appending tool outputs, steers, and background results; pre-dispatch
		// pruning/compaction runs via completeManaged right before the next model call.
		s.refreshLiveProjection(*messages)

		// The user chose to stop this turn (interrupt from an approval prompt).
		if s.turn.interrupted {
			s.turn.interrupted = false
			s.printf("\n■ stopped this turn at your request.\n")
			return iterations, false, nil
		}
		// The user denied an action and typed a redirection: the denial (carrying
		// their feedback) is already in this batch's tool_results, so CONTINUE — the
		// next model call reads the feedback and responds, instead of the turn
		// terminating with it unread. Clear the one-shot flag.
		if s.turn.redirected {
			s.turn.redirected = false
		}
	}
}

// unknown is one open question the executive surfaced while reflecting.
type unknown struct {
	Question   string      `json:"question"`
	Kind       string      `json:"kind"`        // tool_answerable | user_only | non_blocking
	Options    []AskOption `json:"options"`     // for user_only (label + optional description; tolerant of bare strings)
	NextAction string      `json:"next_action"` // for tool_answerable
}

// reflection is the executive's structured sufficiency judgment after research.
type reflection struct {
	Sufficient bool      `json:"sufficient"`
	Unknowns   []unknown `json:"unknowns"`
	Decision   string    `json:"decision"` // research_more | ask_user | synthesize
}

func (r reflection) wantsMoreResearch() bool {
	if r.Decision == "research_more" {
		return true
	}
	for _, u := range r.Unknowns {
		if u.Kind == "tool_answerable" {
			return true
		}
	}
	return false
}

// researchNudge turns the tool-answerable unknowns into a back-to-research prompt.
func (r reflection) researchNudge() string {
	var b strings.Builder
	b.WriteString("Not ready to plan yet — resolve these first (delegate to explore(), or use read/the inspect shell), then continue:\n")
	n := 0
	for _, u := range r.Unknowns {
		if u.Kind != "tool_answerable" {
			continue
		}
		n++
		if strings.TrimSpace(u.NextAction) != "" {
			fmt.Fprintf(&b, "- %s (try: %s)\n", u.Question, u.NextAction)
		} else {
			fmt.Fprintf(&b, "- %s\n", u.Question)
		}
	}
	if n == 0 {
		b.WriteString("- gather more detail on the areas you flagged as uncertain.\n")
	}
	return b.String()
}

// reflectionTool is the forced structured-output contract for the executive
// reflection — the same forced-tool pattern every judge uses (a reasoning
// model on the planner lane rambles before prose JSON; a forced tool call
// can't). decodeForcedTool keeps the prose fallback for endpoints that
// ignore tool_choice.
var reflectionTool = wire.ToolDef{
	Name:        "record_reflection",
	Description: "Record the structured sufficiency judgment for the research done so far.",
	InputSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"sufficient": map[string]any{"type": "boolean"},
			"decision":   map[string]any{"type": "string", "enum": []string{"research_more", "ask_user", "synthesize"}},
			"unknowns": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"question":    map[string]any{"type": "string"},
						"kind":        map[string]any{"type": "string", "enum": []string{"tool_answerable", "user_only", "non_blocking"}},
						"next_action": map[string]any{"type": "string"},
					},
					"required": []string{"question", "kind"},
				},
			},
		},
		"required": []string{"sufficient", "decision"},
	},
}

// reflectGate runs the structured executive reflection. Best-effort: on any error or
// undecodable output it returns a "synthesize" decision so planning never stalls.
func (s *Session) reflectGate(ctx context.Context, messages *[]wire.Message, committedOut *int, reflectMode string) reflection {
	if reflectMode == "" {
		reflectMode = "reflect"
	}
	var resp wire.Response
	var err error
	for overflowRetries := 0; ; {
		resp, err = s.completeManaged(ctx, llm.Reflect, promptSpec{mode: reflectMode}.request(wire.Request{
			Messages: *messages, MaxTokens: 1024,
			Tools:      []wire.ToolDef{reflectionTool},
			ToolChoice: reflectionTool.Name,
		}), messages, *committedOut, true, true) // suppressed — internal reflection, not shown
		if err != nil && ctx.Err() == nil && errors.Is(err, wire.ErrContextOverflow) && overflowRetries < maxOverflowRetries {
			overflowRetries++
			if _, ok := s.recoverContextOverflow(ctx, messages); ok {
				continue
			}
		}
		break
	}
	if err != nil {
		return reflection{Decision: "synthesize"}
	}
	*committedOut += resp.OutputTokens
	var r reflection
	if !decodeForcedTool(resp, reflectionTool, &r) {
		return reflection{Decision: "synthesize"}
	}
	if len(r.Unknowns) > 6 {
		r.Unknowns = r.Unknowns[:6]
	}
	s.emit(ctx, events.KindPlanReflected, map[string]any{
		"sufficient": r.Sufficient, "decision": r.Decision, "unknowns": len(r.Unknowns)})
	return r
}

// planVerdict is the cross-model critic's structured judgment on a drafted plan. The
// reviewer must SHOW ITS WORK: Checked carries the load-bearing claims it actually verified
// against the code (with evidence), so an "ok" is grounded, not vibes. Routing still keys
// only on Verdict.
type planVerdict struct {
	Verdict  string `json:"verdict"`  // ok | revise | escalate
	Severity string `json:"severity"` // low | medium | high
	Summary  string `json:"summary"`  // one terse line: WHY this verdict — shown under the ⏺ ReviewPlan tool line
	Checked  []struct {
		Claim    string `json:"claim"`
		Status   string `json:"status"` // true | false | unverified
		Evidence string `json:"evidence"`
		File     string `json:"file"`
	} `json:"checked"`
	Issues []struct {
		Kind   string `json:"kind"`
		Detail string `json:"detail"`
	} `json:"issues"`
	Feedback string `json:"feedback"` // concrete fixes (for revise) / the core problem (for escalate)
}

// review kickoffs drive the two phases of the tooled review. The audit kickoff starts the
// read-only investigation loop; the verdict kickoff (tool-less) collects the strict-JSON verdict.
const (
	reviewAuditKickoff = "Sanity-check the plan above against the actual code — a FAST spot-check, not a full audit. " +
		"Pick only the 2-4 claims most likely to SINK the plan (the riskiest cited refs, or relied-upon state/lifecycle " +
		"assumptions) and confirm those with a couple of quick read_file/ripgrep calls each. Do NOT open every file or " +
		"re-derive the plan — this gates a build, so be quick. Then summarize just the few you checked as " +
		"claim → true/false → evidence (path:line)."
	reviewVerdictKickoff = "Now record your FINAL verdict by calling the record_verdict tool. Base it on the few claims " +
		"you spot-checked: if those held and nothing clearly broken surfaced, verdict \"ok\" — you do NOT need to have " +
		"verified everything. Keep \"summary\" to one terse line."
)

// recordVerdictTool is the structured-output channel for the review verdict: the verdict call
// FORCES this tool (ToolChoice), so the reviewer's decision arrives as schema-constrained tool_use
// input instead of best-effort prose-JSON. The schema mirrors planVerdict.
var recordVerdictTool = wire.ToolDef{
	Name:        "record_verdict",
	Description: "Record your final review verdict on the plan. Call this exactly once.",
	InputSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"verdict":  map[string]any{"type": "string", "enum": []string{"ok", "revise", "escalate"}, "description": "ok = sound; revise = fixable problem found; escalate = core approach wrong/unsafe"},
			"severity": map[string]any{"type": "string", "enum": []string{"low", "medium", "high"}},
			"summary":  map[string]any{"type": "string", "description": "a brief headline for the verdict (one line)"},
			"checked": map[string]any{"type": "array", "description": "the few load-bearing claims you spot-checked", "items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"claim":    map[string]any{"type": "string"},
					"status":   map[string]any{"type": "string", "enum": []string{"true", "false", "unverified"}},
					"evidence": map[string]any{"type": "string", "description": "path:line or symbol"},
					"file":     map[string]any{"type": "string"},
				},
			}},
			"issues": map[string]any{"type": "array", "description": "List EACH concrete problem as its OWN entry (several for a revise) — they're shown one per line. Don't cram multiple findings into one.", "items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"kind":   map[string]any{"type": "string"},
					"detail": map[string]any{"type": "string", "description": "one specific, file-cited finding, e.g. 'Step 10 passes cfg.Theme to tui.Run but Run's signature lacks it'"},
				},
			}},
			"feedback": map[string]any{"type": "string", "description": "concrete, directly-applicable fixes (for revise/escalate)"},
		},
		"required": []string{"verdict", "summary"},
	},
}

// parsePlanVerdict extracts the verdict via the shared decodeForcedTool (forced tool_use
// first, best-effort prose-JSON fallback). Returns ok=false when neither yields a verdict
// with a non-empty Verdict. The review call itself stays on sub.complete (it carries the
// audit transcript and the Review purpose) — only the decode is shared judge plumbing.
func parsePlanVerdict(resp wire.Response) (planVerdict, bool) {
	var v planVerdict
	if decodeForcedTool(resp, recordVerdictTool, &v) && v.Verdict != "" {
		return v, true
	}
	return planVerdict{}, false
}

// reviewWithTools runs the cross-model plan critic as a BOUNDED, read-only AUDIT: a forked
// sub-session (the reviewer model — DeepSeek — via purpose=review) gets file-read/grep/diff
// tools and VERIFIES the plan's load-bearing claims against the real code, then emits a
// strict-JSON verdict in a tool-less call (so the gateway forces clean JSON). Best-effort:
// any spawn/loop/parse error proceeds as {Verdict:"ok"} (a broken reviewer NEVER blocks
// planning) but is recorded as review_status=skipped so telemetry can tell "passed" from
// "did not run". Returns the verdict and the reviewer's served label (for the tool line).
// messages must end with the drafted plan so the reviewer can see it.
func (s *Session) reviewWithTools(ctx context.Context, messages []wire.Message, b wire.ExecutionBinding) (planVerdict, string) {
	// The plan thread was produced on the SESSION's model. Its tool_use/
	// tool_result plumbing means nothing to a reviewer on a different vendor,
	// and replaying another backend's tool calls into Anthropic trips its strict
	// tool_use→tool_result validation ("tool_use ids without tool_result" →
	// 400/502). The reviewer audits the plan against the CODE with its OWN
	// read-only tools, so hand it a clean natural-language transcript (task +
	// reasoning + plan), not the planner's tool calls.
	messages = stripToolBlocks(messages)
	// The review runs on an EPHEMERAL fork bound to the model and credential
	// source the user selected for it. It never touches the session pin, the
	// session binding or either persisted store, and it dies with this call.
	if b.Scope != ScopeReview {
		s.emit(ctx, events.KindPlanReviewed, map[string]any{"review_status": "skipped", "skip_reason": "no review binding"})
		return planVerdict{Verdict: "ok", Summary: "review unavailable — it needs its own selected model and source"}, ""
	}
	forked, err := s.runner.ForkWithBinding(b)
	if err != nil {
		s.emit(ctx, events.KindPlanReviewed, map[string]any{"review_status": "skipped", "skip_reason": err.Error()})
		return planVerdict{Verdict: "ok", Summary: "review unavailable — " + err.Error()}, ""
	}
	model := b.Model
	sub := New(s.store, forked, s.root, model, permissions.ModeAsk, io.Discard)
	sub.readOnly = true      // gates tools to the read-only whitelist (no edits, no bash)
	sub.purpose = llm.Review // selects the review budget/tool whitelist

	skip := func(reason string) (planVerdict, string) {
		s.emit(ctx, events.KindPlanReviewed, map[string]any{"review_status": "skipped", "skip_reason": reason})
		// Surface the skip in the UI too (a ⎿ line) so it's never mistaken for a real "ok".
		return planVerdict{Verdict: "ok", Summary: "review unavailable — " + reason}, sub.ServedBy()
	}

	// Phase 1 — audit: investigate the plan against the code with read-only tools.
	auditMsgs := append(append([]wire.Message{}, messages...),
		wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: reviewAuditKickoff}}})
	if _, _, err := sub.runLoop(ctx, promptSpec{mode: "plan_review", facts: sub.baseFacts()}, &auditMsgs); err != nil {
		if ctx.Err() != nil {
			return planVerdict{Verdict: "ok"}, sub.ServedBy() // turn cancelled — silently accept, not a review failure
		}
		return skip("audit loop: " + err.Error())
	}

	// Phase 2 — verdict: FORCE the record_verdict tool so the JSON comes back structured
	// (schema-constrained tool_use input), reliable on Anthropic AND the cheap lane — instead
	// of best-effort prose-JSON, which a non-json_object model (e.g. Haiku) couldn't guarantee.
	auditMsgs = append(auditMsgs, wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: reviewVerdictKickoff}}})
	resp, err := sub.completeManaged(ctx, llm.Review, promptSpec{mode: "review", facts: sub.baseFacts()}.request(wire.Request{
		Messages: auditMsgs, Tools: []wire.ToolDef{recordVerdictTool}, ToolChoice: recordVerdictTool.Name,
	}), &auditMsgs, 0, true, true)
	if err != nil {
		if ctx.Err() != nil {
			return planVerdict{Verdict: "ok"}, sub.ServedBy()
		}
		return skip("verdict call: " + err.Error())
	}
	v, ok := parsePlanVerdict(resp)
	if !ok {
		return skip("unparseable verdict")
	}
	verified, refuted := 0, 0
	for _, c := range v.Checked {
		switch c.Status {
		case "true":
			verified++
		case "false":
			refuted++
		}
	}
	s.emit(ctx, events.KindPlanReviewed, map[string]any{
		"review_status": "ran", "verdict": v.Verdict, "severity": v.Severity,
		"checked": len(v.Checked), "verified": verified, "refuted": refuted,
	})
	return v, sub.ServedBy()
}

// stripToolBlocks returns a clean natural-language transcript: tool_use, tool_result, and
// thinking/redacted_thinking blocks are dropped, messages left empty are removed, and runs
// of same-role messages (which appear once the tool turns are gone) are merged so the thread
// still alternates. Used when handing a conversation to a DIFFERENT model than the one that
// produced it — another backend's tool ids/plumbing and reasoning scratch don't transfer,
// and replaying an unpaired tool_use into Anthropic is a hard 400 ("tool_use ids were found
// without tool_result blocks immediately after").
func stripToolBlocks(msgs []wire.Message) []wire.Message {
	out := make([]wire.Message, 0, len(msgs))
	for _, m := range msgs {
		var kept []wire.Block
		for _, b := range m.Blocks {
			switch b.Type {
			case "tool_use", "tool_result", "thinking", "redacted_thinking":
				// drop — the producing model's plumbing/scratch, meaningless to another model
			default:
				kept = append(kept, b)
			}
		}
		if len(kept) == 0 {
			continue
		}
		// Stripping tool turns leaves runs of same-role messages; Anthropic requires the
		// roles to alternate, so fold a same-role message into the previous one.
		if n := len(out); n > 0 && out[n-1].Role == m.Role {
			out[n-1].Blocks = append(out[n-1].Blocks, kept...)
			continue
		}
		m.Blocks = kept
		out = append(out, m)
	}
	return out
}

// finishPlan is the plan-mode tail: ask the user-only forks (HITL), fold those answers
// plus any non-blocking risks into the synthesis system prompt, then synthesize the
// plan on the planner model. Forks are resolved BEFORE synthesis, never re-raised.
// Under yolo, HITL questions are auto-resolved as assumptions instead of asking.
func (s *Session) finishPlan(ctx context.Context, sys promptSpec, messages *[]wire.Message, committedOut, iterations int, refl reflection, pol *AnalysisPolicy) (int, bool, error) {
	var decisions string
	if pol != nil && !pol.AskBeforeSynthesis {
		decisions = researchUncertaintiesNote(refl)
	} else if s.planCtl.Yolo() {
		decisions = s.autoResolveUnknowns(ctx, refl)
	} else {
		decisions = s.askUserOnly(ctx, refl)
	}
	if ctx.Err() != nil {
		s.printf("\n■ interrupted.\n")
		return iterations, false, nil
	}
	return s.synthesizePlan(ctx, sys.withExtra(decisions), messages, committedOut, iterations)
}

func researchUncertaintiesNote(refl reflection) string {
	var b strings.Builder
	var wrote bool
	for _, u := range refl.Unknowns {
		q := strings.TrimSpace(u.Question)
		if q == "" || (u.Kind != "user_only" && u.Kind != "non_blocking") {
			continue
		}
		if !wrote {
			b.WriteString("\n\n[Remaining uncertainties / trade-offs — report these honestly in your findings rather than making plan assumptions or asking implementation-decision questions]:\n")
			wrote = true
		}
		fmt.Fprintf(&b, "- %s\n", q)
	}
	return b.String()
}

// askUserOnly drives an ask card for each user-only unknown (HITL) and returns a block
// for the synthesis system prompt: the answered decisions (build ON them) plus the
// non-blocking unknowns (note as risks). Skipped questions stay as open questions.
func (s *Session) askUserOnly(ctx context.Context, refl reflection) string {
	var b strings.Builder
	var asked bool
	if s.ask != nil {
		for _, u := range refl.Unknowns {
			if ctx.Err() != nil { // turn cancelled mid-questions — stop asking
				break
			}
			if u.Kind != "user_only" || strings.TrimSpace(u.Question) == "" {
				continue
			}
			if !asked {
				b.WriteString("\n\n[The user was asked these load-bearing decisions before planning — build the plan" +
					" ON the answers; do NOT re-raise them as open questions or ask again at the end. SKIPPED items" +
					" stay as explicit open questions]:\n")
				asked = true
			}
			resp := s.callAsk(ctx, AskRequest{Question: u.Question, Options: pruneEscapeOptions(u.Options)})
			ans := strings.TrimSpace(resp.Answer)
			if ans == "" {
				fmt.Fprintf(&b, "- %s → (skipped by the user — keep as an explicit open question)\n", u.Question)
				continue
			}
			s.emit(ctx, events.KindUserNote, map[string]any{"question": u.Question, "answer": ans})
			s.toolLine(true, "AskUser", u.Question, "", false)
			s.printf("%s\n", metaStyle.Render("  ⎿ "+clip(ans, 2000))) // echo the user's answer generously (model gets it in full)
			fmt.Fprintf(&b, "- %s → %s\n", u.Question, ans)
		}
	}
	var risks bool
	for _, u := range refl.Unknowns {
		if u.Kind != "non_blocking" || strings.TrimSpace(u.Question) == "" {
			continue
		}
		if !risks {
			b.WriteString("\n[Minor open questions to note under Risks — do NOT ask the user]:\n")
			risks = true
		}
		fmt.Fprintf(&b, "- %s\n", u.Question)
	}
	return b.String()
}

// autoResolveUnknowns replaces askUserOnly under yolo: instead of raising HITL
// questions, each user-only unknown is folded into the synthesis prompt as an
// auto-resolved assumption (no human available — make the recommended call). Tool-
// answerable unknowns were already resolved by the reflect gate's research loop;
// non-blocking unknowns are noted as risks, just like askUserOnly does. Coerces
// Decision=="ask_user" to "synthesize" defensively so no path accidentally re-prompts.
func (s *Session) autoResolveUnknowns(ctx context.Context, refl reflection) string {
	// Defensive: under yolo, ask_user makes no sense — coerce to synthesize.
	if refl.Decision == "ask_user" {
		refl.Decision = "synthesize"
	}
	s.emit(ctx, events.KindPlanReflected, map[string]any{"yolo": true, "decision": refl.Decision, "unknowns": len(refl.Unknowns)})

	var b strings.Builder
	var assumptions bool
	for _, u := range refl.Unknowns {
		if u.Kind != "user_only" || strings.TrimSpace(u.Question) == "" {
			continue
		}
		if !assumptions {
			b.WriteString("\n\n[No human available for these load-bearing decisions — make the recommended call" +
				" and state the assumption explicitly in the plan; do NOT re-raise them as open questions]:\n")
			assumptions = true
		}
		fmt.Fprintf(&b, "- %s → (no human available — make the recommended call and state the assumption)\n", u.Question)
	}
	var risks bool
	for _, u := range refl.Unknowns {
		if u.Kind != "non_blocking" || strings.TrimSpace(u.Question) == "" {
			continue
		}
		if !risks {
			b.WriteString("\n[Minor open questions to note under Risks — do NOT ask the user]:\n")
			risks = true
		}
		fmt.Fprintf(&b, "- %s\n", u.Question)
	}
	return b.String()
}

// synthesizePlan produces the final plan as a streamed call on the planner (reasoning)
// model, over the accumulated research history. Crucially it KEEPS ITS TOOLS: the planner
// often wants a final targeted read before it can write the plan, and a tool-less synthesis
// turned that need into a stall ("let me check one more thing" → short output → escalate to
// Opus, every time on a big task — you can't tell a model to plan while denying it the tools
// it says it needs). So this is a tool-enabled continuation: if the model does a final read,
// let it (execute + loop); when it returns prose with no tool call, that prose IS the plan.
// No round cap: it ends when the model writes the plan; the loop guard stops a stall.
func (s *Session) synthesizePlan(ctx context.Context, sys promptSpec, messages *[]wire.Message, committedOut, iterations int) (int, bool, error) {
	// Research is done — offload its stale raw tool-output to re-fetchable pointers before synthesis,
	// so the synthesis call (and every draft/review iteration that re-sends *messages) reasons over
	// the findings (in the prose) instead of dragging every grep/read/test dump from every round.
	s.offloadResearchForSynthesis(messages)
	// Initial draft: the planner writes the plan, free to take a final read OR ask a clarifying
	// question first (draftPlan keeps its tools). The reviewer-triggered revisions below reuse the
	// SAME primitive, so a revision can ALSO ask the user — not only auto-revise.
	resp, plan, err := s.draftPlan(ctx, sys, messages, &committedOut, &iterations)
	if err != nil {
		if ctx.Err() != nil {
			s.printf("\n■ interrupted.\n")
			return iterations, false, nil
		}
		return iterations, false, err
	}
	// Backstop: if the model produced nothing usable even WITH tools (rare — genuine
	// runaway, or a truly hard plan), retry synthesis once with a forcing nudge. This
	// used to escalate to a stronger tier; it is a RETRY on the same pinned model now,
	// which is the only honest thing left to do — and still worth doing, since the
	// failure it catches is an empty draft, not a too-weak one.
	if len(plan) < minPlanLen && ctx.Err() == nil {
		emptyMsg := "(plan came back empty — retrying synthesis…)"
		if pol := s.analysisPolicy(ctx); pol != nil && pol.Mode == "research" {
			emptyMsg = "(research came back empty — retrying synthesis…)"
		}
		s.printf("\n%s\n", metaStyle.Render(emptyMsg))
		resp3, err3 := s.completeManaged(ctx, llm.Synth, sys.withFact("nudge", "force").request(wire.Request{
			Messages: *messages, Tools: nil, Effort: s.effortOverride, MaxTokens: planMaxTokens,
		}), messages, committedOut, false, true)
		if err3 == nil {
			if t := strings.TrimSpace(resp3.Text()); len(t) > len(plan) {
				resp, plan = resp3, t
			}
		}
	}
	if plan != "" {
		s.lastText = plan
	}
	// The AUTOMATIC cross-model plan review lived here and is DELETED.
	// It ran a second, different model over every drafted plan because
	// Automatic could put planning on a cheap one, making an independent
	// stronger check worth its cost. With the user's own pinned model drafting,
	// that justification is gone — and the replacement is NOT mandatory
	// same-model review, which would just be the plan grading its own homework.
	// Review is now an explicit choice on the approval card ("Review with
	// another model"), which runs one critique on a model the user names.
	// Backstop: if even planMaxTokens wasn't enough, the plan is cut mid-sentence — say
	// so plainly instead of leaving a silently-truncated artifact (what "• **Adaptive-th"
	// looked like before the cap bump).
	if resp.StopReason == "max_tokens" {
		if pol := s.analysisPolicy(ctx); pol == nil || pol.ExecutionApproval {
			s.printf("\n%s\n", metaStyle.Render("(plan hit the output cap and may be truncated — /revise \"continue the plan\" to finish it)"))
		}
	}
	*messages = append(*messages, wire.Message{Role: "assistant", Blocks: resp.Blocks})
	// A plan actually landed (not interrupted before synthesis) — Present moves the machine
	// to Presented so the TUI raises the approval selector. An empty synthesis presents
	// nothing (phase stays Researching) so no "Execute" selector appears over a plan that
	// isn't actually ready. The pin guard
	// (only a plan-SHAPED synthesis replaces the contract — the clobber bug) lives inside
	// Present; Effects.SavePlan fires the durable copy only when the pin was replaced.
	if pol := s.analysisPolicy(ctx); plan != "" {
		if pol == nil || pol.ExecutionApproval {
			eff, _ := s.planCtl.Present(plan)
			s.applyPlanEffects(ctx, eff)
		} else if s.planCtl.Researching() {
			// Research has no approval selector: once synthesis lands, the run is
			// complete — exit research mode so the footer badge clears and subsequent
			// turns run and compact normally. (Interrupted/errored runs return before
			// here and stay in research mode so "continue" keeps research policy.)
			s.ExitPlan(ctx, false)
		}
	}
	return iterations, true, nil
}

// draftPlan runs the planner with its FULL toolset until it returns prose — that prose is the
// plan draft. Each iteration the model may take a final targeted read, investigate (grep,
// explore, web-search), OR ask the user a clarifying question (executeBatch routes ask_user
// through the HITL gate) before writing. It is the single primitive behind BOTH the initial
// synthesis and a reviewer-triggered revision, so a "revise" verdict that genuinely needs
// investigation or a user decision is resolved by doing that work — never neutered to a
// one-shot regeneration that dead-ends. committedOut and iterations advance in place (bounded
// by the loop's runaway guard); hint, when non-nil, forces a routing path (e.g. escalation).
// Returns the final response and its trimmed text ("" if the bound was hit before prose landed).
func isStreamRetryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return errors.Is(err, wire.ErrStreamIncomplete) || strings.Contains(err.Error(), "stream stalled")
}

// completeOnce runs one model call with the bounded same-call stream retry:
// an incomplete stream (dropped connection) retries up to maxStreamRetries; a
// stalled (silent) stream retries ONCE — the adapter's first-event and idle
// timeouts already spent minutes on it, and nested layers must not multiply.
func (s *Session) completeOnce(ctx context.Context, purpose llm.Purpose, req wire.Request) (wire.Response, error) {
	var resp wire.Response
	var err error
	for streamRetries, stallRetries := 0, 0; ; {
		if ctx.Err() == nil && (purpose == llm.MainLoop || purpose == llm.Synth) && s.purpose == llm.MainLoop {
			s.commitStagedSteers()
		}
		s.beginCall()
		resp, err = s.runner.Stream(ctx, purpose, req, wire.StreamHandler{
			Reasoning: s.onReasoning,
			Usage:     s.onCallUsage,
		})
		s.endCall()
		s.traceWire(purpose, req, resp, err) // env-gated (MEMCODE_TRACE) end-to-end wire capture
		if err != nil && ctx.Err() == nil && isStreamRetryable(err) && streamRetries < maxStreamRetries {
			if isStall(err) {
				if stallRetries >= maxStallRetries {
					return resp, err
				}
				stallRetries++
			}
			streamRetries++
			s.emit(ctx, events.KindNote, map[string]any{
				"note":    "stream_incomplete_retry",
				"purpose": string(purpose),
				"attempt": streamRetries,
				"max":     maxStreamRetries,
				"error":   err.Error(),
			})
			select {
			case <-ctx.Done():
				return resp, ctx.Err()
			case <-time.After(streamRetryBackoff(streamRetries)):
				continue
			}
		}
		return resp, err
	}
}

// maxStallRetries bounds same-call retries of a SILENT stream.
const maxStallRetries = 1

func isStall(err error) bool {
	var st *provcore.StreamStallError
	return errors.As(err, &st) || strings.Contains(err.Error(), "stream stalled")
}

// streamRetryBackoff returns the wait before retry attempt (1-based). Overridable in tests.
var streamRetryBackoff = func(attempt int) time.Duration {
	return time.Duration(attempt*2) * time.Second
}

func (s *Session) draftPlan(ctx context.Context, sys promptSpec, messages *[]wire.Message, committedOut, iterations *int) (wire.Response, string, error) {
	if !s.readOnly {
		stopCancel := context.AfterFunc(ctx, func() { _ = s.CancelActiveExplores() })
		defer stopCancel()
	}
	var resp wire.Response
	overflowRetries := 0
	// No routing hint rides this call any more. It used to carry the turn's risk
	// signal so the plan-WRITING call landed on the same tier as the research
	// loop — a real inversion bug when it didn't. Both now run on the pinned
	// model, which is the same model either way, so there is nothing to keep in
	// sync.
	for ; ; (*iterations)++ {
		req := wire.Request{Messages: *messages, Tools: s.toolDefsFor(ctx), Effort: s.effortOverride, MaxTokens: planMaxTokens}
		var err error
		resp, err = s.completeManaged(ctx, llm.Synth, sys.withFact("nudge", "wrapup").request(req), messages, *committedOut, false, true) // stream
		if err != nil {
			if ctx.Err() == nil && errors.Is(err, wire.ErrContextOverflow) && overflowRetries < maxOverflowRetries {
				overflowRetries++
				if line, ok := s.recoverContextOverflow(ctx, messages); ok {
					s.printf("%s\n", metaStyle.Render("  ⊙ context overflow — "+line+"; retrying"))
					continue
				}
			}
			return resp, "", err
		}
		*committedOut += resp.OutputTokens
		uses := resp.ToolUses()
		if len(uses) == 0 {
			if steers := s.stageAvailableSteers(); len(steers) > 0 {
				s.recordSteerConstraint(steers)
				note := buildSteerNote(steers)
				*messages = append(*messages, wire.Message{Role: "assistant", Blocks: nonEmptyAssistant(resp.Blocks)})
				*messages = append(*messages, wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: note}}})
				s.printf("%s\n", metaStyle.Render("  ↳ steering — updating plan with your latest instructions"))
				for _, st := range steers {
					s.slog.Load().Append(sessionlog.Record{Kind: sessionlog.KindUserMessage, Text: st})
				}
				continue
			}
			return resp, strings.TrimSpace(resp.Text()), nil // prose, no tool call → this is the plan
		}
		// A final read, an investigation, or a clarifying ask_user — execute and loop rather than
		// forcing a stall (the model said it needs this before it can write/revise the plan).
		*messages = append(*messages, wire.Message{Role: "assistant", Blocks: resp.Blocks})
		batchStart := time.Now()
		results := s.executeBatchHooked(ctx, uses)
		bc := batchContext{dur: time.Since(batchStart), mutated: changedState(uses, results), now: time.Now()}
		*messages = append(*messages, wire.Message{Role: "user", Blocks: results})
		s.recordTurn(resp.Text(), uses)
		if n := s.foldBackground(messages); n > 0 {
			s.printf("%s\n", metaStyle.Render(fmt.Sprintf("  ↳ background work finished — folding %d result(s) into plan", n)))
		}
		switch verdict, why := s.turn.loops.observeCtx(uses, results, bc); verdict {
		case loopNudge:
			*messages = appendUserTurn(*messages, []wire.Block{{Type: "text", Text: loopNudgeText(why)}})
		case loopStop:
			s.turnFailed.Store(true)
			return resp, "", fmt.Errorf("stopped while writing the plan: %s — a loop, not progress", why)
		}

		// A delegated worker hit a terminal failure — it cannot succeed on a retry,
		// so end the turn with the real cause instead of looping on it.
		if s.turn.fatalErr != nil {
			return resp, "", s.turn.fatalErr
		}
	}
}

// completeManaged runs the shared pre-dispatch context-budget check over req +
// *messages before invoking complete(), and calibrates the session's token
// projection against the provider's returned TotalInput() (cache-inclusive).
func (s *Session) completeManaged(
	ctx context.Context,
	purpose llm.Purpose,
	req wire.Request,
	messages *[]wire.Message,
	committedOut int,
	suppressText bool,
	safeBoundary bool,
) (wire.Response, error) {
	var snapshotBefore []wire.Message
	var hadPreSteers bool
	var recoveredBefore []string
	if messages != nil && (purpose == llm.MainLoop || purpose == llm.Synth) && s.purpose == llm.MainLoop {
		s.mu.Lock()
		recoveredBefore = append([]string(nil), s.recoveredSteers...)
		s.mu.Unlock()
		snapshotBefore = append([]wire.Message(nil), (*messages)...)
		if steers := s.foldPendingSteers(messages, true); len(steers) > 0 {
			hadPreSteers = true
			req.Messages = *messages
		}
	}
	seqBefore := s.compactionSeq.Load()
	proj, err := s.prepareRequestContext(ctx, purpose, &req, messages, safeBoundary)
	if err != nil {
		if hadPreSteers && messages != nil {
			*messages = snapshotBefore
			s.rollbackStagedSteers(recoveredBefore)
		}
		return wire.Response{}, err
	}
	// If compaction ran while preparing this call and the user submitted a steer
	// during the compaction window, fold it in right now so it lands on this call.
	if messages != nil && s.compactionSeq.Load() != seqBefore && (purpose == llm.MainLoop || purpose == llm.Synth) && s.purpose == llm.MainLoop {
		if steers := s.foldPendingSteers(messages, true); len(steers) > 0 {
			req.Messages = *messages
			proj = s.ProjectRequestUsage(ctx, purpose, req)
		}
	}
	resp, err := s.completeWithMessages(ctx, purpose, req, messages, committedOut, suppressText)
	if err == nil && resp.TotalInput() > 0 {
		s.recordResponseCalibration(proj.RawReqTokens, proj.RawMsgTokens, resp)
	}
	return resp, err
}

func (s *Session) complete(ctx context.Context, purpose llm.Purpose, req wire.Request, committedOut int, suppressText bool) (wire.Response, error) {
	return s.completeWithMessages(ctx, purpose, req, nil, committedOut, suppressText)
}

func (s *Session) completeWithMessages(ctx context.Context, purpose llm.Purpose, req wire.Request, messages *[]wire.Message, committedOut int, suppressText bool) (wire.Response, error) {
	// memcode does NOT stream model output. It's an agentic CLI — most turns are tool calls,
	// not prose, so live token-by-token display is low value; and streaming GLM-family tool
	// calls trips an upstream streaming tool-call PARSER bug (vLLM #42400/#39757/#36857, worse
	// near the context limit) that leaks the call as TEXT and dead-ends the turn. One COMPLETE
	// response → the whole tool call is assembled server-side (no chunk-boundary truncation),
	// and scrollback rendering stays simple (only ever whole lines, never a partial delta).
	// Streamed for the side channels only: reasoning summaries and the vendor's
	// running usage reach the status line while the call works, so a long think
	// is visibly alive. Reply text is NOT streamed (no Text handler): it still
	// renders as one block when the call finishes, and with no text emitted a
	// same-model retry stays safe.
	var resp wire.Response
	var err error
	// USAGE-LIMIT SUSPENSION: a bound credential at its usage window (with a
	// provider-reported reset) parks this call on a cancellable timer and then
	// re-issues the SAME call from the SAME history — the failed call appended
	// nothing and ran no tools, so nothing is repeated. Each new refusal's
	// reset time is honored; one that stops moving forward is treated as
	// unreliable and surfaces after maxStaleSuspensions (see suspend.go).
	var lastReset time.Time
	stale := 0
	for {
		resp, err = s.completeOnce(ctx, purpose, req)
		exh, ok := suspendable(err)
		if !ok || ctx.Err() != nil {
			break
		}
		if !exh.ResetAt.After(lastReset) {
			stale++
		} else {
			stale = 0
		}
		lastReset = exh.ResetAt
		if stale >= maxStaleSuspensions {
			break
		}
		if werr := s.awaitUsageReset(ctx, exh, purpose, req.Messages); werr != nil {
			err = werr
			break
		}
		if (purpose == llm.MainLoop || purpose == llm.Synth) && s.purpose == llm.MainLoop {
			if steers := s.stageAvailableSteers(); len(steers) > 0 {
				s.recordSteerConstraint(steers)
				note := buildSteerNote(steers)
				req.Messages = appendUserTurn(req.Messages, []wire.Block{{Type: "text", Text: note}})
				if messages != nil {
					*messages = appendUserTurn(*messages, []wire.Block{{Type: "text", Text: note}})
					if s.conversational {
						_ = s.persistTranscript(&ChatState{messages: *messages})
					}
				}
				s.printf("%s\n", metaStyle.Render("  ↳ steering — folding your note into resumed request"))
				for _, st := range steers {
					s.slog.Load().Append(sessionlog.Record{Kind: sessionlog.KindUserMessage, Text: st})
				}
			}
		}
	}
	if err != nil && resp.Model != "" {
		s.recordServed(func(v *servedState) {
			if v.model == "" {
				v.model = resp.Model
			}
		})
	}
	if err != nil && ctx.Err() != nil && s.sessionAlive() && purpose == llm.MainLoop && s.purpose == llm.MainLoop {
		s.clearActiveWakeupSuspension()
	}
	if err == nil {
		if purpose == llm.MainLoop && s.purpose == llm.MainLoop {
			s.clearActiveWakeupSuspension()
		}
		s.notifyTokens(committedOut + resp.OutputTokens) // snap the ↓ estimate to the real count
		if !suppressText {
			if txt := strings.TrimSpace(resp.Text()); txt != "" {
				// The SEMANTIC channel first, then the rendered one. A protocol
				// consumer gets the model's words here; s.printf below is the
				// presentation of the same thing and carries styling with it.
				if s.turn != nil {
					s.turn.assistantText, s.turn.spoke = txt, true
				}
				if s.observer != nil {
					s.observer.AssistantText(txt)
				}
				s.printf("\n%s\n\n", txt) // the reply as ONE block (→ absorb → wrapScrollback)
			}
		}
	}
	// Backend visibility: the gateway tags every response with who served it
	// (cheap | anthropic | …) + the model. Surface it after EVERY reply, every build — it
	// was dev-only AND only-on-change, so a steady session never showed who served it,
	// which is exactly the routing signal you want to see. AFTER the reply's terminator
	// so it never glues onto streamed text. Glyph ⇄ (a routing line), NOT ● — the TUI
	// rolls standalone ● lines into the spinner (isNoise), which once ate this line.
	if err == nil && resp.Backend != "" {
		s.recordServed(func(v *servedState) {
			v.backend = resp.Backend
			v.pool = resp.Pool               // the cheap-lane model's short name (e.g. glm-5p1); "" on Anthropic
			v.model = resp.Model             // the footer should show what ACTUALLY served, not the session default
			v.byok = resp.BYOK               // UNCONDITIONAL: a non-BYOK turn clears the footer's byok segment — nothing sticky
			v.ctxWindow = resp.ContextWindow // real serving window (cheap lane); 0 on Anthropic ⇒ meter uses model default
			// Learn the input budget (smallest seen) from the session's HOME lane only:
			// the cheap lane under Automatic, or whatever lane a /model pin rides. An
			// Automatic escalation must NOT teach the budget — a grok absorb's 460K
			// would permanently throttle a session whose everyday lane fits 960K
			// (min-seen never rises; SetPin resets it when the home lane changes).
			if resp.InputBudget > 0 && resp.FallbackReason == "" &&
				(isCheapLane(resp.Backend) || s.pin != "") &&
				(v.inputBudget == 0 || resp.InputBudget < v.inputBudget) {
				v.inputBudget = resp.InputBudget
			}
		})
		// Cross-family serving hygiene: if a different model served this turn
		// than the last one, the prior turn's thinking blocks are no longer
		// replayable (Anthropic signature-validates them per model; other
		// vendors reject the block type entirely). Strip them from the live
		// history before the next turn is assembled.
		if resp.Model != "" && s.lastServedModel != "" && resp.Model != s.lastServedModel {
			s.stripThinkingFromLiveChat()
		}
		if resp.Model != "" {
			s.lastServedModel = resp.Model
		}
		// Just the model name — it already implies the backend (glm-5p2 = cheap lane, opus =
		// Anthropic). The cheap lane tags a short Pool label; Anthropic has none, so fall back to
		// the short model id.
		// The model's real name (gemini 4 carbon, opus 5.5), not the catalog's
		// generic label.
		name := strings.ToLower(provider.DisplayName(resp.Model)) // lowercase, like the rest of the chrome
		if name == "" {
			name = resp.Pool
		}
		line := "⇄ " + name
		// Say WHOSE credential served the turn when it isn't the default gateway
		// ("via claude" / "via your anthropic key" / custom endpoint), omitting
		// redundant "via memcode".
		if v := provider.BackendServingLabel(resp.Backend); v != "" {
			line += " via " + v
		} else if ep, ok := s.Endpoint(); ok && ep.Name != "" {
			line += " via " + provider.ServingLabel(ep.Name)
		}
		// Why this turn isn't on the pool — the dogfooding instrument for the 80/20 flip.
		// "thinking"/"planner"/"vision" = deterministic policy; "escalate:<reason>" = a
		// routing_hint; "cheap_lane_error"/"cheap_lane_overflow"/… = a real fallback. A drift back toward
		// Anthropic shows up here turn-by-turn (and aggregated in /cost by-backend).
		if resp.FallbackReason != "" {
			line += " · " + resp.FallbackReason
		}
		// The CLI's own escalation HINT for this turn (high_risk_surface / user_friction_elevated
		// / user_friction_high / room_repair / self_heal / plan_review_escalate), surfaced so an
		// unexpected escalation is legible —
		// e.g. a read-only plan that merely MENTIONS "rm -rf" trips high_risk_surface. The
		// gateway weighs the hint; in plan mode it ignores mood/friction hints but DOES escalate
		// the executive on high_risk_surface and on the reviewer's verdict (resolve.go), so this
		// is the thing to read when a plan turn lands somewhere you didn't expect.
		// Room/friction hints (user_friction_*) are internal interaction state — not surfaced
		// (Tim: "don't show the room stuff"). Genuine routing reasons (self_heal, escalate,
		// high_risk_surface) STILL show, so an unexpected escalation stays legible.
		// Thinking EFFORT (also shown live on the spinner): the level this turn
		// asked for, and the native level the model ran when it lacks that one.
		if lbl := EffortLabel(resp.Model, req.Effort); lbl != "" {
			line += " · " + lbl
		}
		// Interactive TUI emits the combined turn-end line (duration · timestamp · model · effort)
		// once per turn in vxui; headless Run() still prints the routing line here.
		if s.liveChat == nil && line != s.turn.servedLine {
			s.turn.servedLine = line
			s.printf("%s\n", metaStyle.Render(line))
		}
	}
	if err == nil {
		s.captureToolCallLeak(ctx, purpose, req, resp)
	}
	return resp, err
}

// leaksToolCallText reports whether model output contains MiniMax's tool-call special-token
// envelope leaking as plain text (the recurring M-series quirk). Keyed on the minimax marker
// specifically (NOT a bare <invoke>/<tool_call>, which appear legitimately in memcode's own
// source) so it doesn't false-positive while editing this repo.
func leaksToolCallText(s string) bool {
	l := strings.ToLower(s)
	return strings.Contains(l, "minimax[>") || strings.Contains(l, "<minimax:tool_call")
}

// nonEmptyAssistant guarantees an assistant message has renderable content: an empty
// or all-blank-text block set (the stall / empty-turn case) is replaced with a single
// placeholder text block. A message with no content is rejected by the provider API on
// the NEXT turn ("all messages must have non-empty content"), so an empty assistant
// turn left in history would 400 the whole rest of the conversation.
func nonEmptyAssistant(blocks []wire.Block) []wire.Block {
	for _, b := range blocks {
		if b.Type != "text" || strings.TrimSpace(b.Text) != "" {
			return blocks // has a tool_use/thinking block or real text
		}
	}
	return []wire.Block{{Type: "text", Text: "(no output)"}}
}

// captureToolCallLeak writes a LOCAL diagnostic when a response leaks tool-call markup as text.
// It records the EXACT request we sent — the full message history, mode, facts, purpose, tools
// offered — next to the leaked output, so we can inspect whether the trigger is OUR request
// shape or the model, instead of guessing. Local file (.memcode/diagnostics/) so it's always
// findable with no cloud/log-size limits; best-effort, never blocks a turn.
func (s *Session) captureToolCallLeak(ctx context.Context, purpose llm.Purpose, req wire.Request, resp wire.Response) {
	// A full copy of the conversation is written only when wire tracing is on:
	// by default memcode doesn't keep extra copies of what it sent.
	if os.Getenv("MEMCODE_TRACE") == "" {
		return
	}
	text := resp.Text()
	if !leaksToolCallText(text) {
		return
	}
	rec := map[string]any{
		"at":            time.Now().UTC().Format(time.RFC3339Nano),
		"served_model":  resp.Model,
		"backend":       resp.Backend,
		"purpose":       string(purpose),
		"mode":          req.Mode,
		"effort":        string(req.Effort),
		"facts":         req.Facts,
		"tools_offered": len(req.Tools),
		"messages":      req.Messages, // the FULL conversation history we sent — the thing to inspect
		"leaked_output": text,
	}
	dir := filepath.Join(statedir.For(s.root), "diagnostics")
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return
	}
	path := filepath.Join(dir, fmt.Sprintf("toolcall-leak-%d.json", time.Now().UnixNano()))
	if os.WriteFile(path, []byte(s.redactor.Redact(string(b))), 0o600) != nil {
		return
	}
	s.emit(ctx, events.KindNote, map[string]any{"note": "toolcall_leak_captured", "path": path})
	s.printf("%s\n", metaStyle.Render("  ⚠ captured a tool-call leak → "+path))
}

func (s *Session) notifyTokens(out int) {
	if s.observer != nil {
		s.observer.Tokens(out)
	}
}

// estimateTokens is a rough chars→tokens heuristic for the live counter (~4
// chars/token for English/code); the real count replaces it when usage arrives.
func estimateTokens(chars int) int {
	if chars <= 0 {
		return 0
	}
	return chars / 4
}
