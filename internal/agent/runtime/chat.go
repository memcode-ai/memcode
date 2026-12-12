package runtime

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/focus"
	"github.com/memcode-ai/memcode/internal/agent/input"
	"github.com/memcode-ai/memcode/internal/agent/mood"
	"github.com/memcode-ai/memcode/internal/agent/plan"
	"github.com/memcode-ai/memcode/internal/agent/room"
	"github.com/memcode-ai/memcode/internal/events"
	"github.com/memcode-ai/memcode/internal/hooks"
	"github.com/memcode-ai/memcode/internal/objectives"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/scripts"
	"github.com/memcode-ai/memcode/internal/sessionlog"
	"github.com/memcode-ai/memcode/internal/skills"
	"github.com/memcode-ai/memcode/internal/structure"
	"github.com/memcode-ai/memcode/internal/todos"
	"github.com/memcode-ai/memcode/internal/wire"
)

// ChatState holds the evolving state of an interactive session — the system
// prompt, the running message history, and the queued follow-ups — so any
// front-end (the line-REPL below or the TUI) can pump input lines via Submit
// while the runtime owns routing and the agent loop.
type ChatState struct {
	sys                promptSpec
	messages           []wire.Message
	queued             []input.Bundle
	recoveredQueue     []string
	applyStarted       bool
	recoveredApply     bool
	recoveredExecution *executionSnapshot
	terminalApply      *plan.ApplySnapshot
	terminalExecution  *executionSnapshot
	applyOutcome       string
	snapshotSuspension *suspendedMarker
	checkpointPhase    string
	resumeErr          error
}

// TakeRecoveredQueue pops any intentionally queued items restored from a saved
// session snapshot so the front-end scheduler can re-enqueue them.
func (st *ChatState) TakeRecoveredQueue() []string {
	if st == nil || len(st.recoveredQueue) == 0 {
		return nil
	}
	out := st.recoveredQueue
	st.recoveredQueue = nil
	return out
}

// ResumeError reports why the last StartChat resume failed, if it did.
func (st *ChatState) ResumeError() error {
	if st == nil {
		return nil
	}
	return st.resumeErr
}

// AbortPausedApply exits an idle/paused approved-plan apply when the user
// explicitly starts a fresh plan or clears the session.
func (s *Session) AbortPausedApply() {
	s.CancelActiveExplores()
	if s.planCtl.IsApplying() {
		s.planCtl.ApplyDone()
	}
	if s.liveChat != nil {
		s.liveChat.applyStarted = false
		s.liveChat.recoveredApply = false
		s.liveChat.recoveredExecution = nil
	}
}

// StartChat begins an interactive session: assigns a session id, loads
// remembered approvals, records the start event, and builds the system prompt.
// Pump input with Submit; finish with EndChat. When SetResume was called, the
// saved transcript is re-entered instead of minting a fresh session — the
// episodic log appends to the same session dir, so memory stays one thread.
func (s *Session) StartChat(ctx context.Context) *ChatState {
	// A multi-turn conversation, as opposed to a one-shot `memcode run`. Task
	// detection only applies here: "you keep asking me to do this" is a claim
	// about a person working with memcode over time, and a scripted invocation
	// is not that.
	s.conversational = true
	var resumedMsgs []wire.Message
	var recoveredApply bool
	var recoveredExecution *executionSnapshot
	var recoveredSteers, recoveredQueue []string
	var bannerText string
	if s.resumeID != "" && s.pinnedID != "" && s.resumeID != s.pinnedID {
		err := fmt.Errorf("cannot resume %s into pinned session %s", s.resumeID, s.pinnedID)
		s.resumeID = ""
		s.lastErr = err
		return &ChatState{resumeErr: err}
	}
	if s.planCtl.IsApplying() {
		s.planCtl.ApplyDone()
	}
	s.CancelActiveExplores()
	s.clearActiveWakeupSuspension()
	if s.resumeID != "" {
		if snapshot, err := loadTranscriptSnapshot(s.root, s.resumeID); err == nil {
			s.setSessionID(s.resumeID)
			msgs := reconcileUnmatchedToolUses(snapshot.Messages, snapshot.Execution)
			resumedMsgs = msgs
			recoveredSteers = append([]string(nil), snapshot.PendingSteers...)
			recoveredQueue = append([]string(nil), snapshot.PendingQueue...)
			if snapshot.Apply != nil {
				todoSum := "no checklist recorded"
				if snapshot.Execution != nil && len(snapshot.Execution.Todos) > 0 {
					todoSum = snapshot.Execution.Todos.Summary()
				}
				rev := strconv.Itoa(snapshot.Apply.Revision)
				switch snapshot.ApplyOutcome {
				case "", "blocked", "failed":
					recoveredApply = s.planCtl.RestoreApply(*snapshot.Apply)
					if recoveredApply {
						recoveredExecution = snapshot.Execution
						switch snapshot.ApplyOutcome {
						case "blocked":
							bannerText = fmt.Sprintf("↩ recovered %s — approved plan (rev %s) is paused (%s); reply to continue", s.resumeID, rev, todoSum)
						case "failed":
							bannerText = fmt.Sprintf("↩ recovered %s — approved plan (rev %s) stopped on an error (%s); send a message to reconcile and continue", s.resumeID, rev, todoSum)
						default:
							bannerText = fmt.Sprintf("↩ recovered %s — resuming approved plan (rev %s · %s)", s.resumeID, rev, todoSum)
						}
					}
				case "complete":
					bannerText = fmt.Sprintf("✓ recovered %s — previous approved plan (rev %s) is already complete", s.resumeID, rev)
				case "cancelled":
					bannerText = fmt.Sprintf("■ recovered %s — previous approved plan (rev %s) was cancelled", s.resumeID, rev)
				}
			}
			diskMarker, diskOK := loadSuspendedMarker(s.root, s.resumeID)
			m, ok := diskMarker, diskOK
			if snapshot.Version != 0 {
				ok = snapshot.Suspension != nil && snapshot.Suspension.SessionID == s.resumeID
				if ok {
					m = *snapshot.Suspension
				}
			}
			if ok && (snapshot.Apply == nil || snapshot.ApplyOutcome == "") {
				if hasOutstandingWork(msgs) || len(recoveredSteers) > 0 {
					s.pendingResume = &m // outstanding work parked on a usage limit
				} else {
					s.clearSuspendedMarkerFor(s.resumeID) // nothing left to do: no automatic call
				}
			} else if diskOK {
				s.clearSuspendedMarkerFor(s.resumeID)
			}
		} else {
			s.lastErr = fmt.Errorf("could not resume %s: %w", s.resumeID, err)
			s.resumeID = ""
			return &ChatState{resumeErr: s.lastErr}
		}
		s.resumeID = ""
	}
	// A caller-pinned id (SetSessionID) wins: use it verbatim so the gateway can
	// resume-or-create a stable per-conversation session. Otherwise mint a fresh id
	// for a brand-new or non-resumed chat — including the case where sessionID is
	// left over from a prior chat on this same Session (resumedMsgs == nil).
	switch {
	case s.pinnedID != "":
		s.setSessionID(s.pinnedID)
	case s.sessionID == "" || resumedMsgs == nil:
		s.setSessionID(newSessionID())
	}
	// Long-lived session scope: background jobs survive turns and die with the
	// session. Cancellable so EndChat can actually END it — the turn-boundary
	// transcript snapshot gates on this ctx, and without a real cancel a turn
	// finishing after teardown would still write into the workspace.
	s.bgCtx, s.bgCancel = context.WithCancel(ctx)
	s.approvals = s.loadApprovals(ctx)
	// Session-only grants, credential access, and outside-sandbox approvals never
	// persist across sessions or restarts.
	s.writes.clear()
	s.credGrants.clear()
	s.auth.reset()
	if recoveredApply {
		s.auth.recordPlan(s.planCtl.ApplyContract(), time.Now())
	}
	s.mu.Lock()
	s.outsideRules = nil
	s.editsAllowed = false
	s.mu.Unlock()
	s.todosMu.Lock()
	s.todos = nil // fresh session → fresh scratchpad
	if recoveredExecution != nil {
		s.todos = recoveredExecution.Todos
		s.lastUserText = recoveredExecution.Objective
	}
	restoredTodos := append(todos.List(nil), s.todos...)
	s.todosMu.Unlock()
	if s.observer != nil {
		s.observer.Todos(restoredTodos)
	}
	head := gitHead(ctx, s.root)
	s.headSHA = head // provenance stamp for every signal this session emits
	s.emit(ctx, events.KindAgentSessionStarted, map[string]any{
		"mode": string(s.mode), "model": s.model, "head_sha": head, "interactive": true,
		"resumed": resumedMsgs != nil})
	s.startSessionLog(head)                                 // open the append-only episodic log for this session
	s.skills = skills.DiscoverIn(s.root, s.extraSkillRoots) // own skills + Claude Code's installed plugin skills
	s.approvedSkills = loadApprovedSkills(s.root)           // skills the user said "don't ask again" for (persists across sessions)
	s.approvedWebsites = loadWebsitesApproval(s.root)       // ditto for websites mutating actions
	s.nudgedSkills = map[string]bool{}                      // per-session: a matched skill is nudged once, not every turn
	if list, err := scripts.List(s.root); err == nil {
		s.scripts = list // saved reusable command sequences (.memcode/scripts)
	}
	s.nudgedScripts = map[string]bool{} // per-session: a matched script is nudged once, not every turn
	s.connectMCP(ctx, true)             // connect .mcp.json servers (interactive: prompts + OAuth allowed)
	s.userMd = s.userInstructions(ctx)  // MEMCODE.md (or CLAUDE.md) — standing instructions, injected every turn (see runTurn)
	s.memoryMd = s.userMemory(ctx)      // durable memory (global + project memory.md) — facts, injected every turn
	sys := s.chatSpec(s.repoOverview(ctx))
	// Skills are NOT dumped into context — the prompt only POINTS at the skill dirs (a blurb
	// for every installed skill, ≈100+ with host plugins, would be wasted context == money).
	// The model greps/reads them on demand and loads one with the skill tool. See skills.Roots.
	if idx := s.capabilitiesIndex(); idx != "" { // deferred tools: one line each, turned on when needed
		sys = sys.withSession(idx)
	}
	if ptr := skillsPointer(skills.RootsIn(s.root, s.extraSkillRoots)); ptr != "" {
		sys = sys.withSession(ptr)
	}
	if ptr := scriptsPointer(s.scripts); ptr != "" {
		sys = sys.withSession(ptr)
	}
	if kp := knowledgePointer(s.root); kp != "" { // name the built-in knowledge packs (lead with detected stacks)
		sys = sys.withSession(kp)
	}
	if o := s.priorSessionOrientation(ctx); o != "" {
		sys = sys.withSession(o)
	}
	// Promote/demote standing preferences based on accumulated evidence. Silent:
	// the threshold (≥3 signals, ≥2 sessions, weighted score ≥ 2.0) is the gate.
	// Bounded: Reduce scans ≤5000 preference_signal events (idx_events_kind) and
	// materializes in a single tx. The user reviews via /preferences or by
	// editing .memcode/prefs/. No s.ask — safe in StartChat (see app.go:272).
	s.applyPreferencePromotions(ctx)
	// Inject confirmed standing preferences into the system prompt (top 5 by
	// weight, ≤10 lines). The model sees these as standing context.
	prefBlock, prefIDs := s.inlinePrefsTop(ctx)
	if prefBlock != "" {
		sys = sys.withSession(prefBlock)
	}
	// Same rigor for distilled failure lessons: promote what recurred across
	// sessions, then surface the top lessons as background DATA (never
	// instructions — the poisoning boundary). See internal/lessons.
	s.applyLessonPromotions(ctx)
	lessonBlock, lessonIDs := s.inlineLessonsTop()
	if lessonBlock != "" {
		sys = sys.withSession(lessonBlock)
	}
	// What memcode is doing, or has stopped doing, unattended. Injected as
	// context rather than presented as a card: the answer to "should I automate
	// this?" is rarely one of four buttons — it is "yes but monthly", "only the
	// CLI repo", "use the v3 path" — and every one of those is a sentence the
	// task tool already takes.
	if ab := s.inlineAutomations(ctx); ab != "" {
		sys = sys.withSession(ab)
	}
	// Record WHICH rules rode this session's prompt — the adherence judge may
	// only score rules the model actually saw. Dual-write like every signal:
	// SQLite event (queried by processOutcomes) + canonical session-log record.
	if len(prefIDs) > 0 || len(lessonIDs) > 0 {
		s.emit(ctx, events.KindContextInlined, map[string]any{
			"session_id": s.sessionID, "lesson_ids": lessonIDs, "pref_ids": prefIDs,
		})
		s.slog.Load().Append(sessionlog.Record{
			Kind: sessionlog.KindContextInlined, LessonIDs: lessonIDs, PrefIDs: prefIDs,
		})
	}
	// Post-session learning loop: distill lessons from finished sessions whose
	// git fate is now known (corrected/rejected), and judge rule adherence.
	// Async — startup never waits on it — but joinable: EndChat cancels and
	// waits, so its writes under the repo root never race whatever tears the
	// workspace down next.
	octx, ocancel := context.WithCancel(s.bgCtx)
	s.outcomeCancel = ocancel
	done := make(chan struct{})
	s.outcomeDone = done
	go func() { defer close(done); s.processOutcomes(octx) }()
	// User session_start hooks: whatever they print becomes standing context
	// (env facts, sprint notes — deterministic injection the user owns).
	if out := s.runSessionHooks(ctx, hooks.SessionStart); out != "" {
		sys = sys.withSession("Session-start hook context (user-configured):\n" + out)
	}
	s.enableCapabilitiesUsedIn(resumedMsgs) // a resumed history's deferred tool calls keep their tools declared
	st := &ChatState{sys: sys, messages: resumedMsgs, recoveredQueue: recoveredQueue, applyStarted: recoveredApply, recoveredApply: recoveredApply, recoveredExecution: recoveredExecution}
	if recoveredApply {
		st.snapshotSuspension = s.pendingResume
	}
	s.liveChat = st // wire so SetPin/SetVendor can strip thinking blocks on a model switch
	s.mu.Lock()
	s.spilledArtifacts = nil
	s.steeredHistory = nil
	s.relevantPaths = nil
	s.detachedJobIDs = nil
	s.recoveredSteers = recoveredSteers
	s.recoveryBanner = bannerText
	if recoveredExecution != nil {
		s.relevantPaths = append([]string(nil), recoveredExecution.RelevantPaths...)
		for _, dj := range recoveredExecution.DetachedJobs {
			if dj.ID != "" {
				s.detachedJobIDs = append(s.detachedJobIDs, dj.ID)
			}
		}
		for _, p := range recoveredExecution.Artifacts {
			if p != "" {
				s.spilledArtifacts = append(s.spilledArtifacts, spilledArtifact{Path: p})
			}
		}
		if recoveredExecution.CompactionSummary != "" {
			s.lastCompactSummary = recoveredExecution.CompactionSummary
		}
		if recoveredExecution.VerificationOutstanding {
			s.metrics.didEdit = true
			if s.metrics.lastEditSeq <= s.metrics.lastVerifyOKSeq {
				s.metrics.lastEditSeq = s.metrics.lastVerifyOKSeq + 1
			}
		}
	}
	s.mu.Unlock()
	s.lastCompactAfter = 0
	s.lastCompactProjected = 0
	s.refreshLiveProjection(resumedMsgs)
	if resumedMsgs != nil {
		if bannerText != "" {
			s.printf("  %s\n", bannerText)
		} else {
			s.printf("  ↩ resumed %s (%d messages)\n", s.sessionID, len(resumedMsgs))
		}
	}
	return st
}

// priorSessionOrientation is the cold-start FOCUS digest — where the user's head is,
// derived from the current WORK BURST of prior sessions (focus.FromLog) plus durable
// objectives. It's auto-injected into the system prompt so the agent orients WITHOUT
// being asked — the numbered OPEN THREADS a status answer must account for. Empty
// when there's nothing to surface. Orientation, not truth — the agent still verifies
// against git/files. See package focus (the cognitive axis; room is the emotional one).
func (s *Session) priorSessionOrientation(ctx context.Context) string {
	st := s.focusNow(ctx)
	if st.Empty() {
		return ""
	}
	return s.redactor.Redact(focus.Render(st))
}

// focusNow computes the FocusState for the LIVE work arc — plus durable
// objectives. Thin wrapper over focus.FromLog, the ONE window+reducer shared
// with the memcode{session} tool, so cold-start orientation (here) and
// /predict grounding can never drift from what the tool reports. (Note:
// /overview does NOT consume this — it reads objectives directly.)
func (s *Session) focusNow(ctx context.Context) focus.State {
	var objs []objectives.Objective
	if cur, err := objectives.New(s.store).Current(ctx); err == nil {
		objs = cur
	}
	return focus.FromLog(s.root, s.sessionID, objs)
}

// Submit routes one raw input line and runs the resulting turn(s) to
// completion, draining any queued follow-ups. Output streams to the session
// writer; approvals go through the session approver. Blank lines are ignored.
func (s *Session) Submit(ctx context.Context, st *ChatState, line string) {
	if strings.TrimSpace(line) == "" {
		return
	}
	dec := input.Parse(line, s.root)
	// Caller-resolved media (gateway channel attachments) ride this turn's bundle
	// through the normal attachment path, then clear — next turns carry nothing.
	if len(s.taskAttachments) > 0 {
		dec.Bundle.Attachments = append(dec.Bundle.Attachments, s.taskAttachments...)
		s.taskAttachments = nil
	}
	// Did the user explicitly authorize changing tests/specs/behavior this turn? If so,
	// editing tests is the WORK; if not, weakening a test is gated as a self-heal cheat.
	s.testEditIntent = userIntendsTestChange(dec.Bundle.Text)
	s.lastUserText = dec.Bundle.Text // ground truth for the authorization judge
	s.auth.beginTurn(dec.Bundle.Text)

	// `$` direct-shell lane: run the command verbatim and stop. NOT an agent turn —
	// no model, no mood/room scoring, no objective steering. The user typed a command;
	// we run it (gated) and show its output.
	if dec.Route == input.Shell {
		s.runShell(ctx, dec.Bundle.Text)
		return
	}
	ctx, endSleep := s.BeginSleepWork(ctx, "submit")
	defer endSleep()

	// Read the interaction friction of this turn (deterministic, local). An
	// explicit interrupt is itself a friction signal, so nudge it up.
	reading := s.mood.Observe(mood.Score(dec.Bundle.Text), dec.Bundle.Text)
	if dec.Route == input.Interrupt {
		reading = s.mood.Bump(0.2, "interrupt")
	}
	// Message cadence: a quick corrective follow-up ("no, that's wrong" seconds
	// after the agent acted) is a strong "off track" cue → raise friction.
	corrective := dec.Route == input.Interrupt || reading.Frustration >= 0.4
	cad := s.cadence.Observe(dec.Bundle.Text, corrective)
	if cad.RapidCorrection {
		reading = s.mood.Bump(0.2, "rapid-correction")
	}

	s.emit(ctx, events.KindUserInputReceived, map[string]any{
		"route": string(dec.Route), "reason": dec.Reason, "attachments": len(dec.Bundle.Attachments),
		"mood": reading, "cadence": cad})

	// Reduce the event log + live reading into the room state, then act on it:
	// the assessed mode drives the permission policy and the per-turn guidance.
	s.room = room.Assess(reading, room.Gather(ctx, s.store, s.sessionID)) // current session only — no cross-session friction leak
	s.recordMood(ctx, dec.Bundle.Text, reading)
	// Every turn thinks at the session's effort, the level the user chose with
	// /effort (medium by default). Nothing judges or raises it per message.
	s.setTurnEffort(s.effortOverride)
	s.clearReasoning()

	// NOT dec.Route. The intake gate below deliberately ignores the parsed route
	// (input.Parse's default is Steer, which cannot stand in for user intent —
	// see the comment on gateRoute), so printing it announced a decision the
	// code then discarded. "↳ steer — default: refine active objective" on a
	// perfectly ordinary first prompt sent a real debugging session hunting the
	// intake gate for a failure that was in the protocol layer.
	if dec.Route != input.Steer {
		s.printf("  ↳ %s — %s\n", dec.Route, dec.Reason)
	}
	if s.observer != nil {
		s.observer.Routed(dec.Route, dec.Reason)
		s.observer.Mood(reading)
		s.observer.Room(s.room)
	}

	run := func(_ bool, b input.Bundle) {
		if s.Researching() {
			s.ExitPlan(ctx, false) // ordinary follow-up after research runs without research restrictions
		}
		if s.observer != nil {
			s.observer.Busy(true)
			defer s.observer.Busy(false)
		}
		s.runTurn(ctx, st, b)
		if !s.Analytical() {
			for _, text := range s.DrainPlanDeferred() {
				st.queued = append(st.queued, input.Bundle{Text: text})
			}
		}
	}

	switch dec.Route {
	case input.Interrupt:
		st.queued = nil
		s.credGrants.clear()
		s.auth.revokeAll("cancelled: the user interrupted the task", time.Now())
		s.CancelActiveExplores()
		if strings.TrimSpace(dec.Bundle.Text) == "" && len(dec.Bundle.Attachments) == 0 && s.planCtl.IsApplying() {
			st.terminalApply, st.applyOutcome = s.planCtl.SnapshotApply(), "cancelled"
			st.terminalExecution = s.snapshotExecution(st.messages)
			s.planCtl.ApplyDone()
			st.applyStarted = false
			st.recoveredApply, st.recoveredExecution = false, nil
			_ = s.persistTranscript(st)
		}
		s.emit(ctx, events.KindInputInterrupted, nil)
		s.printf("  cleared %s pending.\n", "all")
		s.notifyQueue(st)
		if strings.TrimSpace(dec.Bundle.Text) != "" || len(dec.Bundle.Attachments) > 0 {
			run(false, dec.Bundle) // run the corrective instruction now
		}
	case input.Queue:
		s.emit(ctx, events.KindInputQueued, nil)
		st.queued = append(st.queued, dec.Bundle)
		s.printf("  queued (%d pending).\n", len(st.queued))
		s.notifyQueue(st)
		return
	default: // steer / coalesce
		s.emit(ctx, events.KindInputSteered, nil)
		run(strings.HasPrefix(strings.TrimSpace(line), "+"), dec.Bundle)
	}

	for len(st.queued) > 0 {
		next := st.queued[0]
		st.queued = st.queued[1:]
		s.notifyQueue(st)
		s.printf("\n— queued: %s\n", next.Text)
		run(false, next)
	}
}

// runTurn executes one user turn: compact at the safe boundary, append the user
// message, log it, and run the agent loop (plan-aware). Shared by the line-REPL Submit
// and the TUI transaction executor (RunTransaction).
func (s *Session) runTurn(ctx context.Context, st *ChatState, b input.Bundle) {
	if st.resumeErr != nil {
		s.lastErr = st.resumeErr
		s.turnFailed.Store(true)
		s.printf("%v\n", st.resumeErr)
		return
	}
	ctx, endSleep := s.BeginSleepWork(ctx, "turn")
	defer endSleep()
	// Turn boundary = resume boundary: snapshot the history when this turn ends
	// (idempotent on the recursive apply chain — the last write wins with the same
	// content). Gate on the SESSION context, not the turn ctx: under the scheduler
	// every turn has its own cancellable ctx, so an Esc (turn cancel) must STILL
	// snapshot — the partial turn is real history that --continue would otherwise
	// lose. Only a real session teardown (bgCtx done) skips the write.
	defer func() {
		if s.bgCtx.Err() == nil {
			s.persistTranscript(st)
		}
	}()
	// What the previous turn left behind, read before this turn resets it: the
	// task-boundary check below needs it.
	_, suspendedNow := s.Suspended()
	boundary := boundaryState{
		prevFailed:  s.turnFailed.Load() || s.lastErr != nil,
		openTodos:   pendingTodos(s.todosSnapshot()),
		runningJobs: s.RunningJobs(),
		suspended:   suspendedNow || s.pendingResume != nil || b.Text == ResumeAfterLimitInstruction,
		analytical:  s.planCtl.Analytical() || s.planCtl.IsApplying(),
	}
	s.lastErr = nil // fresh turn; set below if the loop returns a terminal error
	s.turnFailed.Store(false)
	// A session reopened while parked on a usage limit: wait out what is left
	// of the provider-reported reset (cancellable) before continuing.
	if b.Text == ResumeAfterLimitInstruction && !st.recoveredApply {
		if err := s.awaitPendingResume(ctx); err != nil {
			s.printf("\n■ interrupted.\n")
			return
		}
	}
	// Rewind point for this turn's edits (writes nothing unless a file is edited).
	s.curCkpt = s.ckpt.Begin(b.Text)
	// APPLY an approved plan: this is the /execute handoff. Run it as a clean, contract-
	// bound turn — drop the planning RESEARCH transcript (the plan is the contract, carried
	// in the apply doctrine, not the raw greps that produced it, which only tempt re-research
	// and balloon context). Execute on the SESSION model (Sonnet, the cheap default): the
	// expensive reasoning already happened ONCE when Opus wrote the plan — implementing a
	// clear plan (edit, build, test, fix) is exactly what the cheaper coder model is for, and
	// the CONTRACT (apply doctrine + clean context), not raw model strength, is what keeps it
	// on-plan. Opus owns the plan; Sonnet owns execution; Opus returns only on exceptions —
	// runLoop's self-repair path already escalates to Opus when execution gets STUCK (breaks
	// an edit), and the doctrine tells the model to STOP and ask if the plan itself is wrong.
	// Effort is OFF (no thinking): Opus already did the hard reasoning when it wrote the
	// plan, and Sonnet still reasons in its response without a thinking budget. Executing a
	// clear plan (edit/build/test/fix) is mechanical; the self-repair path escalates to
	// Opus+high only if a step actually gets stuck (breaks an edit). No thinking tax on the
	// cheap handoff.
	if s.planCtl.IsApplying() {
		freshApply := !st.recoveredApply && !st.applyStarted
		if freshApply {
			// Save the approval before the commit gate can block or the fresh
			// apply handoff replaces the planning history.
			s.persistTranscript(&ChatState{messages: st.messages, checkpointPhase: "armed"})
		}
		var rec recoveryReconciliation
		if st.recoveredApply {
			// The contract alone does not prove that prior operations completed or
			// that the current execution binding matches the original one.
			if st.recoveredExecution == nil || st.recoveredExecution.Binding == nil {
				s.lastErr = fmt.Errorf("recovered approved plan is paused: the original execution binding was not recorded")
				s.turnFailed.Store(true)
				s.printf("%v\n", s.lastErr)
				return
			}
			if err := s.RestoreExecutionBinding(*st.recoveredExecution.Binding); err != nil {
				s.lastErr = fmt.Errorf("recovered approved plan is paused: %w", err)
				s.turnFailed.Store(true)
				s.printf("%v\n", s.lastErr)
				return
			}
			rec = s.reconcileExecution(ctx, st.recoveredExecution)
			if rec.HardBlocker != "" {
				s.lastErr = fmt.Errorf("recovered approved plan is paused: %s", rec.HardBlocker)
				s.turnFailed.Store(true)
				s.printf("%v\n", s.lastErr)
				return
			}
			if st.snapshotSuspension != nil {
				s.pendingResume = st.snapshotSuspension
				if err := s.awaitPendingResume(ctx); err != nil {
					return
				}
				rec = s.reconcileExecution(ctx, st.recoveredExecution)
				if rec.HardBlocker != "" || (b.Text == ResumeAfterLimitInstruction && rec.NeedsAttention()) {
					s.clearActiveWakeupSuspension()
					s.lastErr = fmt.Errorf("recovered approved plan is paused: %s", rec.Summary())
					s.turnFailed.Store(true)
					s.printf("%v\n", s.lastErr)
					return
				}
			} else if b.Text == ResumeAfterLimitInstruction && rec.NeedsAttention() {
				s.clearActiveWakeupSuspension()
				s.lastErr = fmt.Errorf("recovered approved plan is paused: %s", rec.Summary())
				s.turnFailed.Store(true)
				s.printf("%v\n", s.lastErr)
				return
			}
		}
		// A large work block is about to start (an approved plan). If the tree has
		// uncommitted changes, offer to commit first so the plan's edits land on a
		// clean base and can be reviewed/reverted on their own — the user may have
		// unrelated in-flight work they don't want tangled with the agent's. Aborts
		// the apply if they choose to commit first; remembered choice skips it.
		if freshApply && !s.commitGateOK(ctx) {
			st.terminalApply, st.applyOutcome = s.planCtl.SnapshotApply(), "cancelled"
			s.planCtl.ApplyAborted()
			st.applyStarted = false
			return
		}
		wasRecovered := st.recoveredApply
		st.terminalApply, st.terminalExecution, st.applyOutcome = nil, nil, ""
		if freshApply {
			st.messages = st.messages[:0]
			st.messages = append(st.messages, wire.Message{Role: "user", Blocks: s.userBlocks(ctx, b)})
			if !b.Internal && b.Text != applyExecuteInstruction {
				s.logUser(b)
			}
		} else if b.Text != ResumeAfterLimitInstruction {
			ub := s.userBlocks(ctx, b)
			if wasRecovered && rec.NeedsAttention() {
				s.printf("  ⚠ recovery reconciliation: %s\n", rec.Summary())
				ub = append(ub, wire.TextBlock(rec.PromptNote(s.sessionID, s.planCtl.Revision(), s.todosSnapshot())))
			}
			st.messages = appendUserTurn(st.messages, ub)
			if !b.Internal && b.Text != applyExecuteInstruction {
				s.logUser(b)
			}
		} else {
			st.messages = appendUserTurn(st.messages, []wire.Block{wire.TextBlock(ResumeAfterLimitInstruction)})
		}
		st.applyStarted = true
		st.recoveredApply, st.recoveredExecution = false, nil
		previousSuspension := st.snapshotSuspension
		st.snapshotSuspension = nil
		if err := s.persistTranscript(st); err != nil {
			st.snapshotSuspension = previousSuspension
			st.terminalApply, st.applyOutcome = s.planCtl.SnapshotApply(), "failed"
			s.planCtl.ApplyDone()
			st.applyStarted = false
			s.lastErr = fmt.Errorf("checkpoint before approved execution: %w", err)
			s.turnFailed.Store(true)
			s.printTurnError(ctx, s.lastErr)
			return
		}
		s.setTurnEffort(wire.EffortOff) // Opus already thought; execution is mechanical (escalates if stuck)
		sys := s.applySpec(s.planCtl.ApplyContract())
		_, complete, err := s.runLoop(ctx, s.roomSpec(sys), &st.messages)
		if !s.sessionAlive() {
			// Process/session shutting down: keep the last durable in-turn
			// checkpoint intact so the next launch recovers the unfinished apply.
			return
		}
		rem := classifyRemaining(s.todosSnapshot(), s.RunningJobs())
		st.terminalExecution = s.snapshotExecution(st.messages)
		switch {
		case ctx.Err() != nil:
			s.CancelActiveExplores()
			st.terminalApply = s.planCtl.SnapshotApply()
			st.applyOutcome = "cancelled"
			s.planCtl.ApplyDone()
			st.applyStarted = false
		case err != nil || s.turnFailed.Load():
			st.applyOutcome = "failed"
			st.terminalExecution.Phase = "applying"
		case complete && rem.actionable == 0 && rem.blocked == 0 && rem.waiting == 0:
			s.CancelActiveExplores()
			st.terminalApply = s.planCtl.SnapshotApply()
			st.applyOutcome = "complete"
			s.planCtl.ApplyDone()
			st.applyStarted = false
		default:
			st.applyOutcome = "blocked"
			st.terminalExecution.Phase = "applying"
		}
		if err != nil {
			s.lastErr = err
			s.turnFailed.Store(true)
			s.printTurnError(ctx, err)
		}
		return
	}
	// A finished checklist clears once the user moves on. If every prior todo is done or
	// skipped, this fresh turn is a new unit of work — drop the completed list so it doesn't
	// linger (the live panel clears via the observer). A list with ANY pending item is left
	// intact (the task is still in flight). New-chapter commands (/plan, /yolo, /clear) clear
	// it up front separately (EnterPlan / clearSession).
	s.todosMu.Lock()
	if len(s.todos) > 0 && pendingTodos(s.todos) == 0 {
		s.todos = nil
		s.todosMu.Unlock()
		if s.observer != nil {
			s.observer.Todos(nil)
		}
	} else {
		s.todosMu.Unlock()
	}
	// Review any project-scoped MCP servers held back at connect time: prompt to approve, then
	// connect the approved ones for the rest of the session. Runs at most once (clears pending).
	s.reviewPendingMCP(ctx)
	// Safe boundary: shrink the history BEFORE assembling this turn, so a smaller prompt
	// is what gets routed (keeping the turn on the cheap lane instead of spilling on
	// context_over_lanes). No-op until the session is long.
	s.compactIfNeeded(ctx, st)
	// Task boundary: a new, independent request after a finished task stops
	// carrying that task's tool outputs (deterministic; no model call).
	userBlocks := s.userBlocks(ctx, b)
	if res, ok := s.evictAtTaskBoundary(&st.messages, b.Text, boundary); ok {
		userBlocks = append(userBlocks, wire.TextBlock(boundaryNote(res)))
		s.printf("%s\n", metaStyle.Render(fmt.Sprintf(
			"  ⊙ new task: moved %d earlier tool output(s) out of context (~%dK → ~%dK tokens; re-readable)",
			res.Evicted, res.TokensBefore/1000, res.TokensAfter/1000)))
	}
	st.messages = appendUserTurn(st.messages, userBlocks)
	if !b.Internal && b.Text != ResumeAfterLimitInstruction && b.Text != applyExecuteInstruction {
		s.logUser(b) // episodic memory: what the user actually asked, in order
	}
	// In plan mode the system prompt and tools are research-only; otherwise the room's
	// mode shapes strategy this turn (repair/explain/explore/…).
	base := st.sys
	if s.planCtl.Analytical() {
		ov := st.sys.facts["overview"]
		if ov == "" {
			ov = s.repoOverview(ctx)
		}
		base = s.planSpec(ov)
		if l, ok := st.sys.facts["layout"]; ok {
			base = base.withFact("layout", l)
		}
	}
	// Refresh the personality fact per turn. The chat spec is built once at StartChat and
	// cached, so without this a mid-session /personality change never takes effect and
	// "random" freezes to one voice. withFact copies the facts map (cached spec untouched);
	// an empty value is fine — the gateway treats "" as "no voice".
	base = base.withFact("personality", s.personalityFact())
	if s.extraMile { // refresh per-turn too (cached spec) so a mid-session /extramile toggle lands
		base = base.withFact("extramile", "on")
	}
	if s.userMd != "" { // user's MEMCODE.md rides every turn (chat + plan), as standing doctrine
		base = base.withSession(s.userMd)
	}
	if s.memoryMd != "" { // durable memory (global + project) rides every turn as background facts
		base = base.withSession(s.memoryMd)
	}
	if s.chatReadOnly { // the Shift+Tab / /mode "Read Only" stop: investigate freely, mutate nothing
		base = base.withSession("You are in a READ ONLY session: edit_file/apply_patch, bash (any mutating command), todo, artifact publish/update/delete, dispatch, and agent are all UNAVAILABLE this turn — they will be denied if called. You can still investigate/search/browse/reason and answer questions. You can draft and approve a plan via /plan, and the user can switch permission mode explicitly (/mode or Shift+Tab) when ready to execute.")
	}
	if blk := supplementalBlock(s.supplemental); blk != "" { // caller-supplied context (agent runtime); empty for CLI
		base = base.withSession(blk)
	}
	s.prefetchCapabilities(b.Text)                  // request names a deferred capability → its tool is on for this turn and after
	if nudge := s.skillNudge(b.Text); nudge != "" { // request names an installed skill → point right at it
		base = base.withExtra(nudge)
	}
	if nudge := s.scriptNudge(b.Text); nudge != "" { // request names a saved script → point right at it
		base = base.withExtra(nudge)
	}
	if pol := s.analysisPolicy(ctx); pol != nil {
		base = base.withMode(pol.Mode)
		if sp, err := s.ScratchpadDir(); err == nil {
			base = base.withExtra("[scratchpad: " + sp + "]")
		}
	} else {
		base = s.roomSpec(base)
	}
	if _, _, err := s.runLoop(ctx, base, &st.messages); err != nil {
		s.lastErr = err
		s.turnFailed.Store(true)
		s.printTurnError(ctx, err)
	}
	if targetID := s.takeStagedResume(); targetID != "" {
		if s.switchIntoSavedSession(ctx, st, targetID) && !s.chatReadOnly {
			s.runTurn(ctx, st, b)
		}
		return
	}
	// The model called execute_plan this turn (the user told it to go): the state machine is now in
	// the apply phase — run it immediately, chaining into runTurn's Applying branch above, so a
	// "execute" reply actually EXECUTES rather than ending on a re-proposed plan.
	if s.planCtl.IsApplying() && !s.chatReadOnly {
		s.runTurn(ctx, st, input.Bundle{Text: applyExecuteInstruction, Internal: true})
		return
	}
	if s.planCtl.Planning() {
		s.notePlanTurn(ctx) // record plan_proposed / plan_revised
	}
}

func (s *Session) switchIntoSavedSession(ctx context.Context, st *ChatState, targetID string) bool {
	snapshot, err := loadTranscriptSnapshot(s.root, targetID)
	if err != nil {
		s.lastErr = fmt.Errorf("could not resume %s: %w", targetID, err)
		s.turnFailed.Store(true)
		s.printf("%v\n", s.lastErr)
		return false
	}
	s.endSessionLog()
	if s.planCtl.IsApplying() {
		s.planCtl.ApplyDone()
	}
	s.CancelActiveExplores()
	s.clearActiveWakeupSuspension()
	s.setSessionID(targetID)
	s.startSessionLog(s.headSHA)

	s.writes.clear()
	s.credGrants.clear()
	s.auth.reset()
	s.mu.Lock()
	s.outsideRules = nil
	s.editsAllowed = false
	s.spilledArtifacts = nil
	s.relevantPaths = nil
	s.detachedJobIDs = nil
	s.recoveredSteers = append([]string(nil), snapshot.PendingSteers...)
	s.mu.Unlock()

	msgs := reconcileUnmatchedToolUses(snapshot.Messages, snapshot.Execution)
	var recoveredApply bool
	var recoveredExecution *executionSnapshot
	var banner string
	alreadyTerminal := false
	if snapshot.Apply != nil {
		todoSum := "no checklist recorded"
		if snapshot.Execution != nil && len(snapshot.Execution.Todos) > 0 {
			todoSum = snapshot.Execution.Todos.Summary()
		}
		rev := strconv.Itoa(snapshot.Apply.Revision)
		switch snapshot.ApplyOutcome {
		case "", "blocked", "failed":
			recoveredApply = s.planCtl.RestoreApply(*snapshot.Apply)
			if recoveredApply {
				recoveredExecution = snapshot.Execution
				s.auth.recordPlan(s.planCtl.ApplyContract(), time.Now())
				banner = fmt.Sprintf("↩ recovered %s — resuming approved plan (rev %s · %s)", targetID, rev, todoSum)
			}
		case "complete":
			alreadyTerminal = true
			banner = fmt.Sprintf("✓ recovered %s — previous approved plan (rev %s) is already complete", targetID, rev)
		case "cancelled":
			alreadyTerminal = true
			banner = fmt.Sprintf("■ recovered %s — previous approved plan (rev %s) was cancelled", targetID, rev)
		}
	}
	s.todosMu.Lock()
	s.todos = nil
	if recoveredExecution != nil {
		s.todos = recoveredExecution.Todos
		s.lastUserText = recoveredExecution.Objective
	}
	restoredTodos := append(todos.List(nil), s.todos...)
	s.todosMu.Unlock()
	if s.observer != nil {
		s.observer.Todos(restoredTodos)
	}
	if recoveredExecution != nil {
		s.mu.Lock()
		s.relevantPaths = append([]string(nil), recoveredExecution.RelevantPaths...)
		for _, dj := range recoveredExecution.DetachedJobs {
			if dj.ID != "" {
				s.detachedJobIDs = append(s.detachedJobIDs, dj.ID)
			}
		}
		for _, p := range recoveredExecution.Artifacts {
			if p != "" {
				s.spilledArtifacts = append(s.spilledArtifacts, spilledArtifact{Path: p})
			}
		}
		if recoveredExecution.CompactionSummary != "" {
			s.lastCompactSummary = recoveredExecution.CompactionSummary
		}
		if recoveredExecution.VerificationOutstanding {
			s.metrics.didEdit = true
			if s.metrics.lastEditSeq <= s.metrics.lastVerifyOKSeq {
				s.metrics.lastEditSeq = s.metrics.lastVerifyOKSeq + 1
			}
		}
		s.mu.Unlock()
	}
	s.enableCapabilitiesUsedIn(msgs)
	st.messages = msgs
	st.applyStarted = recoveredApply
	st.recoveredApply = recoveredApply
	st.recoveredExecution = recoveredExecution
	st.terminalApply, st.terminalExecution, st.applyOutcome = nil, nil, ""
	st.snapshotSuspension = nil
	if snapshot.Suspension != nil && snapshot.Suspension.SessionID == targetID && (snapshot.Apply == nil || snapshot.ApplyOutcome == "") {
		cp := *snapshot.Suspension
		st.snapshotSuspension = &cp
	}
	s.refreshLiveProjection(st.messages)
	if banner != "" {
		s.printf("  %s\n", banner)
	} else {
		s.printf("  ↩ resumed %s (%d messages)\n", targetID, len(st.messages))
	}
	return !alreadyTerminal
}

// applyExecuteInstruction is the user-message the chained apply turn runs on after execute_plan —
// the plan itself is the contract (carried in the apply doctrine via planCtl.ApplyText).
const applyExecuteInstruction = "Begin implementing the approved plan now, working its steps in order."

// scoreTurn reads the interaction friction for one turn's text and sets the per-turn
// policy (room mode, thinking effort, model, high-risk). Route-agnostic — the scheduler
// already decided queue/steer/start — so it's the scorer for transaction execution.
func (s *Session) scoreTurn(ctx context.Context, text string) {
	s.testEditIntent = userIntendsTestChange(text)
	s.lastUserText = text
	s.auth.beginTurn(text)
	reading := s.mood.Observe(mood.Score(text), text)
	cad := s.cadence.Observe(text, reading.Frustration >= 0.4)
	if cad.RapidCorrection {
		reading = s.mood.Bump(0.2, "rapid-correction")
	}
	s.emit(ctx, events.KindUserInputReceived, map[string]any{"mood": reading, "cadence": cad})
	s.room = room.Assess(reading, room.Gather(ctx, s.store, s.sessionID))
	s.recordMood(ctx, text, reading)
	// Every turn thinks at the session's effort (see Submit).
	s.setTurnEffort(s.effortOverride)
	s.clearReasoning()
	if s.observer != nil {
		s.observer.Mood(reading)
		s.observer.Room(s.room)
	}
}

// RunTransaction executes one scheduled transaction as a turn — the TUI executor's entry
// point. The scheduler already routed (this is an active, promoted transaction), so this
// just scores and runs. A `$`-prefixed transaction takes the direct-shell lane. Steers
// submitted into this transaction while it runs are folded in by runLoop (SetSteerDrain).
func (s *Session) RunTransaction(ctx context.Context, st *ChatState, tx *Transaction) {
	ctx, endSleep := s.BeginSleepWork(ctx, "transaction")
	defer endSleep()
	// A transaction is cancelled only by the user (Esc, Ctrl+C, leaving plan
	// mode). Cancelling the task ends the authorizations given for it; a
	// session teardown (bgCtx done) is not a user cancellation.
	defer func() {
		if errors.Is(ctx.Err(), context.Canceled) && (s.bgCtx == nil || s.bgCtx.Err() == nil) {
			s.credGrants.clear()
			s.auth.revokeAll("cancelled: the user stopped the task", time.Now())
		}
	}()
	if s.observer != nil {
		s.observer.Busy(true)
		defer s.observer.Busy(false)
	}
	if tx.Internal {
		// System-injected wakeup (monitor event, finished background shell/agent, or
		// internal apply kickoff): NEVER parse $ shell commands or @file attachments
		// from untrusted external output, and NEVER overwrite s.lastUserText or grant
		// testEditIntent authorization unless this is the internal apply kickoff.
		if tx.Text != applyExecuteInstruction {
			s.testEditIntent = false
		}
		s.setTurnEffort(s.effortOverride)
		s.clearReasoning()
		s.runTurn(ctx, st, input.Bundle{Text: tx.Text, Internal: true})
		return
	}
	dec := input.Parse(tx.Text, s.root) // for attachments + the `$` shell lane; routing is the scheduler's
	if dec.Route == input.Shell {
		s.runShell(ctx, dec.Bundle.Text)
		return
	}
	if tx.Research {
		ctx = withResearchTurn(ctx)
		if !s.Researching() {
			s.EnterResearch(ctx, dec.Bundle.Text)
		}
	}
	s.scoreTurn(ctx, dec.Bundle.Text)
	s.runTurn(ctx, st, dec.Bundle)
}

// RunShellLine runs a `$`/`>` shell-lane line IMMEDIATELY, outside the turn scheduler — it's a
// LOCAL capture action (a command the user typed by hand), not an agent turn, so it must never
// queue behind an active turn. Reports whether the line was actually a shell route (false → the
// caller routes it normally through the scheduler). Safe to call concurrently with a running turn:
// the front-end owns its own busy/spinner state (the observer's Busy is a no-op) and command output
// is marshalled onto the UI thread, so a hand-run `$ git status` interleaves cleanly mid-turn.
func (s *Session) RunShellLine(ctx context.Context, line string) bool {
	dec := input.Parse(line, s.root)
	if dec.Route != input.Shell {
		return false
	}
	s.runShell(ctx, dec.Bundle.Text)
	return true
}

// EndChat records the session-finished event and closes the episodic log.
// Idempotent enough for one call.
func (s *Session) EndChat(ctx context.Context) {
	s.CancelActiveExplores()
	if s.bgCancel != nil {
		s.bgCancel() // end the session scope: no further turn-boundary writes
		s.bgCancel = nil
	}
	if s.outcomeCancel != nil {
		s.outcomeCancel() // in-flight LLM judge calls abort on the cancel
		select {
		case <-s.outcomeDone:
		case <-time.After(3 * time.Second): // bounded: never let learning stall a quit
		}
		s.outcomeCancel = nil
		s.outcomeDone = nil
	}
	// Turn-boundary background work (task-shape classification). bgCancel above
	// already aborts its in-flight calls; this waits for the goroutines to have
	// actually exited, bounded so learning never stalls a quit.
	waited := make(chan struct{})
	go func() { s.bgWork.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(3 * time.Second):
	}
	s.runSessionHooks(ctx, hooks.SessionEnd) // fire-and-forget (bounded by the per-hook timeout)
	s.KillAllJobs()                          // reap background jobs so nothing (dev servers, watchers) orphans
	if s.sleep != nil {
		s.sleep.ReleaseAll() // guarantee sleep assertion is dropped when chat ends
	}
	s.closeMCP()     // tear down MCP server connections (subprocesses / HTTP sessions)
	s.lspMgr.Close() // shut down resident language servers (nil-safe)
	s.emitSessionFinished(ctx, map[string]any{"interactive": true})
	s.endSessionLog()
}

// recordMood persists a high-friction or strong-memory-weight turn as a
// frustration event. The value is NOT "the user was angry" — it's the user's
// DIRECTION captured with its intensity, so a forceful instruction ("do NOT add
// a paid vendor") is recalled and weighted as stronger doctrine later.
func (s *Session) recordMood(ctx context.Context, text string, r mood.Reading) {
	if strings.TrimSpace(text) == "" {
		return
	}
	if r.Frustration < 0.6 && s.room.Policy.MemoryWeight != "strong" {
		return
	}
	s.emit(ctx, events.KindFrustration, map[string]any{
		"text": text, "frustration": r.Frustration, "intensity": r.Intensity,
		"state": string(r.State), "signals": r.Signals, "weight": s.room.Policy.MemoryWeight,
	})
}

// notifyQueue pushes the current queue contents to the observer, if any.
func (s *Session) notifyQueue(st *ChatState) {
	if s.observer == nil {
		return
	}
	items := make([]string, len(st.queued))
	for i, b := range st.queued {
		items[i] = b.Text
	}
	s.observer.QueueChanged(items)
}

// Chat runs the line-REPL interactive session: streamed stdin with time-based
// coalescing and routing, multimodal attachments, persisted events. The TUI
// drives the same StartChat/Submit/EndChat seams without owning stdin.
func (s *Session) Chat(ctx context.Context) error {
	st := s.StartChat(ctx)
	s.printf("memcode · interactive (%s mode) · %s\n", s.mode, s.model)
	s.printf("Type a request; drag files/screenshots in. `> ` queues, `! ` interrupts. Ctrl-D to exit.\n\n")

	lines := streamLines(ctx)
	for {
		s.printf("\n› ")
		line, ok := coalesce(lines, coalesceWindow)
		if !ok {
			break // EOF
		}
		s.Submit(ctx, st, line)
	}
	s.EndChat(ctx)
	s.printf("\nbye.\n")
	return nil
}

func (s *Session) repoOverview(ctx context.Context) string {
	topo, err := structure.Load(ctx, s.store)
	if err != nil || len(topo.Subsystems) == 0 {
		return "(no repo model yet — run `memcode init`)"
	}
	names := make([]string, 0, len(topo.Subsystems))
	for _, sub := range topo.Subsystems {
		names = append(names, sub.Key)
	}
	return "Subsystems: " + strings.Join(names, ", ")
}

// streamLines reads stdin lines into a channel so the loop can coalesce by time.
func streamLines(ctx context.Context) <-chan string {
	ch := make(chan string)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			select {
			case ch <- sc.Text():
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch
}

// coalesce returns the first line, merged with any further lines that arrive
// within window of each other (rapid typing = one thought).
func coalesce(ch <-chan string, window time.Duration) (string, bool) {
	first, ok := <-ch
	if !ok {
		return "", false
	}
	parts := []string{first}
	timer := time.NewTimer(window)
	defer timer.Stop()
	for {
		select {
		case l, ok := <-ch:
			if !ok {
				return strings.Join(parts, " "), true
			}
			parts = append(parts, l)
			if !timer.Stop() {
				<-timer.C
			}
			timer.Reset(window)
		case <-timer.C:
			return strings.Join(parts, " "), true
		}
	}
}

// printTurnError shows a turn's terminal error the way a person reads it — the
// status in plain words plus the provider's own message (provider.FriendlyError)
// — instead of the SDK's raw request line and JSON body. The raw text still
// lands in the session log so nothing is lost for debugging.
func (s *Session) printTurnError(ctx context.Context, err error) {
	msg := provider.FriendlyError(err)
	if raw := err.Error(); raw != msg {
		s.emit(ctx, events.KindNote, map[string]any{"note": "turn_error", "raw": raw})
	}
	s.printf("\n■ %s\n", msg)
}

// appendUserTurn adds a user turn. A history that already ends on a user
// message (a turn interrupted or suspended right after its tool results) gets
// the new blocks merged into it, so roles keep alternating for providers that
// require it.
func appendUserTurn(msgs []wire.Message, blocks []wire.Block) []wire.Message {
	if n := len(msgs); n > 0 && msgs[n-1].Role == "user" {
		merged := append(append([]wire.Block(nil), msgs[n-1].Blocks...), blocks...)
		msgs[n-1] = wire.Message{Role: "user", Blocks: merged}
		return msgs
	}
	return append(msgs, wire.Message{Role: "user", Blocks: blocks})
}

// LastTurnFailed reports whether the last turn ended on an error — returned
// or consumed as a one-line notice (credits, auth, an unwaitable usage
// limit). The TUI finishes such a transaction as TxFailed.
func (s *Session) LastTurnFailed() bool { return s.turnFailed.Load() }
