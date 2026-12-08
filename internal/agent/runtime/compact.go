package runtime

// In-session context compaction (COMPACTION.md, the warm layer). memcode sends the
// full append-only history every turn; prompt caching makes that cheap but the
// window still fills, so a long session drifts off the cheap lane onto
// Anthropic at `context_over_lanes`. Compaction summarizes the OLDER turns into a
// dense block and keeps only the recent ones raw, so the prompt shrinks back under
// the lane budget — substrate-independent (it also saves a pure-Anthropic session
// from dying at the window). The cut mechanics + invariants live in the pure
// `compaction` package; this file owns the trigger, the (Anthropic) summarizer
// call, and persistence.

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/compaction"
	"github.com/memcode-ai/memcode/internal/events"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/sessionlog"
	"github.com/memcode-ai/memcode/internal/wire"
)

const (
	// windowFallbackPct sizes the PRE-LEARNING budget as a fraction of the
	// serving model's RAW catalog window (the learned lane capacity already
	// excludes the output reserve, so it gets the higher compactBudgetPct).
	// There are deliberately NO absolute token constants here — every prior
	// magic number (45K from the dead 64K lane, then 150K) aged into a silent
	// clip on models whose windows had grown 5-20x. Budgets are relative to
	// the window, the way Claude Code/Codex compact near the model's actual
	// window, or they rot.
	windowFallbackPct = 80
	// compactKeepRecent is how many of the most recent user turns stay RAW. The
	// summary covers everything older. ~the last 8 exchanges (COMPACTION.md).
	compactKeepRecent = 8
	// compactTimeout bounds the summarizer call — a long history can be a big
	// prompt, but compaction must never hang a turn; on timeout we degrade to the
	// full history (today's behaviour).
	// compactTimeout bounds the summarizer pass(es) — staged compaction across a
	// multi-hour transcript can take multiple calls, while still bounding hangs.
	compactTimeout = 180 * time.Second
	// compactMaxTokens gives the primary model room for reasoning + a thorough
	// structured handoff checkpoint on complex multi-hour tasks.
	compactMaxTokens = 12288
	// maxCompactionStages bounds multi-stage chronological summarization when
	// head exceeds a smaller compactor window.
	maxCompactionStages = 6
)

// CompactionPhase names the first-class lifecycle state of context compaction.
type CompactionPhase string

const (
	CompactionIdle      CompactionPhase = ""
	CompactionRunning   CompactionPhase = "running"
	CompactionCompleted CompactionPhase = "completed"
	CompactionCancelled CompactionPhase = "cancelled"
	CompactionFailed    CompactionPhase = "failed"
)

// CompactionStatus describes live or most-recent context compaction progress.
type CompactionStatus struct {
	Phase        CompactionPhase
	Stage        int
	TotalStages  int
	BeforeTokens int
	AfterTokens  int
	BeforePct    int
	AfterPct     int
}

// CompactionState returns a thread-safe snapshot of the session's compaction lifecycle.
func (s *Session) CompactionState() CompactionStatus {
	if s == nil {
		return CompactionStatus{}
	}
	s.dispMu.Lock()
	st := s.compactionStatus
	s.dispMu.Unlock()
	return st
}

// Compacting reports whether a context compaction pass is actively running.
func (s *Session) Compacting() bool {
	return s.CompactionState().Phase == CompactionRunning
}

// SetCompactionStateForTest sets the session's compaction status in UI tests.
func (s *Session) SetCompactionStateForTest(st CompactionStatus) { s.setCompactionStatus(st) }

func (s *Session) setCompactionStatus(st CompactionStatus) {
	s.dispMu.Lock()
	s.compactionStatus = st
	s.dispMu.Unlock()
}

// NativeCompactor is an optional capability a direct single-vendor provider can
// implement when server-side compaction (e.g. Anthropic compact-2026-01-12 / compact_20260112 or
// OpenAI /responses/compact) is available and portable for the session. Never
// assumed present on subscriptions, gateways, or compatible endpoints.
type NativeCompactor interface {
	CompactHistory(ctx context.Context, model string, head []wire.Message) (summary string, supported bool, err error)
}

// CompactionStrategy distills head messages into a checkpoint summary under the
// single Session compaction orchestrator.
type CompactionStrategy interface {
	Summarize(ctx context.Context, s *Session, head []wire.Message) (summary string, stages int, err error)
}

// SetCompactionStrategy overrides the compaction strategy (for testing or custom
// provider adapters) while keeping the single Session orchestrator.
func (s *Session) SetCompactionStrategy(strat CompactionStrategy) {
	s.compactStrategy = strat
}

type stagedCheckpointStrategy struct{}

func (stagedCheckpointStrategy) Summarize(ctx context.Context, s *Session, head []wire.Message) (string, int, error) {
	// Optional provider-native fast path when explicitly supported by the provider
	// and head fits in one window; falls back cleanly to universal staged handoff.
	if nc, ok := s.prov.(NativeCompactor); ok {
		model, _, win := s.resolveTargetWindow(ctx, llm.Compact)
		if win <= 0 || compaction.EstimateTokens(head) <= win*75/100 {
			if sum, supported, err := nc.CompactHistory(ctx, model, head); supported && err == nil && strings.TrimSpace(sum) != "" {
				return strings.TrimSpace(sum), 1, nil
			}
		}
	}

	// Stage budget reserves room for rolling prior-stage summary + doctrine + output.
	stageTokBudget := max(s.compactorInputBudget(ctx)*75/100, 768)
	chunks := compaction.PartitionForStagedSummary(head, stageTokBudget)
	if len(chunks) > maxCompactionStages {
		// Coalesce into maxCompactionStages contiguous chronological slices so a
		// pathological transcript cannot issue unbounded sequential LLM calls.
		merged := make([][]wire.Message, 0, maxCompactionStages)
		per := (len(chunks) + maxCompactionStages - 1) / maxCompactionStages
		for i := 0; i < len(chunks); i += per {
			end := min(i+per, len(chunks))
			var group []wire.Message
			for _, c := range chunks[i:end] {
				group = append(group, c...)
			}
			merged = append(merged, group)
		}
		chunks = merged
	}

	rolling := ""
	total := max(len(chunks), 1)
	for idx, chunk := range chunks {
		if err := ctx.Err(); err != nil {
			return "", idx, err
		}
		cur := s.CompactionState()
		cur.Phase = CompactionRunning
		cur.Stage = idx + 1
		cur.TotalStages = total
		s.setCompactionStatus(cur)

		req := s.buildStageCompactionRequest(ctx, rolling, chunk)
		resp, err := s.sideComplete(ctx, llm.Compact, req)
		if err != nil {
			return "", idx + 1, err
		}
		stepSum := strings.TrimSpace(resp.Text())
		if stepSum == "" {
			return "", idx + 1, fmt.Errorf("compactor returned empty summary at stage %d/%d", idx+1, total)
		}
		rolling = stepSum
	}
	return rolling, total, nil
}

func (s *Session) activeCompactionStrategy() CompactionStrategy {
	if s.compactStrategy != nil {
		return s.compactStrategy
	}
	return stagedCheckpointStrategy{}
}

// keepToolResults is how many of the most recent tool_result outputs stay
// verbatim when eviction runs, SCALED to the active budget: roughly one kept
// output per 10K tokens of budget, floored at the old constant (8) and capped
// at 32. The fixed keep counts (6 in-turn / 8 cross-turn) were the thrash
// mechanism: a task's working set (9-10 files) exceeded them, so every fresh
// read evicted a file still in use and the model re-read it — 13-14x per file
// in the measured audit session, each eviction also busting the prefix cache.
func keepToolResults(budget int) int {
	k := budget / 10_000
	if k < 8 {
		return 8
	}
	if k > 32 {
		return 32
	}
	return k
}

// earlyEvictTrigger is the transcript size that arms cross-turn eviction at a
// new user turn (the Anthropic context-editing posture: clear stale tool
// results long before the emergency threshold). Scaled to the active budget —
// just under half of it, preserving the historical 20K/45K ratio.
func (s *Session) earlyEvictTrigger() int { return s.compactBudget() / 2 }

// hotPathsCap bounds the pinned working set — pins protect a re-read working
// set from thrash, but an unbounded pin set would quietly defeat the budget.
const hotPathsCap = 12

// noteHotPaths folds one turn's per-target gather counts into the session's
// HOT set: any read_file path read ≥2 times in a turn is hot (a re-read is the
// direct signal the evictor discarded something still in use). Existing scores
// decay by half each turn so stale pins expire; the set is capped at
// hotPathsCap (coldest evicted first). Called from runLoop's telemetry defer.
func (s *Session) noteHotPaths(byTarget map[string]int) {
	if s.hotPaths == nil {
		s.hotPaths = map[string]int{}
	}
	for p, v := range s.hotPaths { // decay: a path stops being hot ~2 turns after re-reads stop
		if v /= 2; v <= 0 {
			delete(s.hotPaths, p)
		} else {
			s.hotPaths[p] = v
		}
	}
	for target, n := range byTarget {
		p, ok := strings.CutPrefix(target, "read:")
		if !ok || p == "" || n < 2 {
			continue
		}
		s.hotPaths[p] += n
	}
	for len(s.hotPaths) > hotPathsCap { // cap: drop the coldest
		coldest, min := "", 0
		for p, v := range s.hotPaths {
			if coldest == "" || v < min {
				coldest, min = p, v
			}
		}
		delete(s.hotPaths, coldest)
	}
}

// pinnedPredicate returns the evictor's hot-path test, or nil when nothing is
// hot (the common case — zero overhead).
func (s *Session) pinnedPredicate() func(string) bool {
	if len(s.hotPaths) == 0 {
		return nil
	}
	hp := s.hotPaths
	return func(path string) bool { return hp[path] >= 2 }
}

// evictOnTurnStart clears stale tool-result payloads at the start of a new user
// turn once the transcript is past earlyEvictTrigger. Deterministic, no model
// call, adjacency-safe (payload→pointer swap only). No-op in plan mode (research
// stays raw for synthesis; see offloadResearchForSynthesis).
func (s *Session) evictOnTurnStart(messages *[]wire.Message) {
	if s.planCtl.Analytical() || compaction.EstimateTokens(*messages) <= s.earlyEvictTrigger() {
		return
	}
	if n := compaction.EvictStaleToolResultsOpts(*messages, keepToolResults(s.compactBudget()), s.evictOpts()); n > 0 {
		s.invalidateBudgetAnchor()
		s.refreshLiveProjection(*messages)
		s.printf("%s\n", metaStyle.Render(fmt.Sprintf("  ⊙ cleared %d stale tool output(s) from earlier turns (re-readable on demand)", n)))
	}
}

// manageInTurnContext enforces the session's graduated context budget on *messages
// at a safe tool-loop boundary.
func (s *Session) manageInTurnContext(ctx context.Context, messages *[]wire.Message) {
	req := wire.Request{Messages: *messages, Tools: s.toolDefsFor(ctx)}
	_, _ = s.prepareRequestContext(ctx, s.purpose, &req, messages, true)
}

// compactWouldHelp is the compaction BACK-OFF: when the last pass could not get
// under budget (an irreducibly large recent working set), re-summarizing the
// same history every boundary just burns a summarizer call and rewrites the
// prefix (cache bust) for a near-identical result — the measured "3 compactions
// in 8 minutes" signature. Re-compact only after ≥20% real growth past the last
// pass's result. Manual /compact resets the baseline (the user asked).
func (s *Session) compactWouldHelp(est int) bool {
	return s.lastCompactAfter == 0 || est >= s.lastCompactAfter*120/100
}

// offloadResearchForSynthesis elides stale research tool-output ONCE, right before plan synthesis —
// the single place plan mode prunes (the research loop itself stays raw; see manageInTurnContext's
// plan-mode no-op). Older tool_results become typed, re-fetchable pointers (lossless), so the
// synthesis call — and every draft/review iteration that re-sends *messages after it — stops dragging
// the entire raw research transcript. The findings the plan is built from live in the prose, which is
// untouched. Keep-count scales with the budget like every other eviction site.
func (s *Session) offloadResearchForSynthesis(messages *[]wire.Message) {
	if compaction.EvictStaleToolResultsOpts(*messages, keepToolResults(s.compactBudget()), s.evictOpts()) > 0 {
		s.invalidateBudgetAnchor()
		s.refreshLiveProjection(*messages)
	}
}

// compactBudgetPct is the fraction of the cheap lane's input budget that compaction
// aims under, leaving headroom so a compacted prompt sits comfortably inside the lane
// (not right at its edge, where the next turn's growth would spill it again).
const compactBudgetPct = 85

// compactBudget is the active token budget; 0 disables compaction. Precedence:
// MEMCODE_COMPACT_BUDGET (explicit override / "off") → the learned lane
// capacity × 85% — the WHOLE window, minus headroom, is the budget: context
// pressure (evictions, compactions, the cache busts and re-reads they cause)
// is the expensive failure, and resident tokens ride cheaply as cache reads
// ($0.26/M on the cheap lane ≈ $0.26/iteration even at a full 1M). An optional
// MEMCODE_CONTEXT_SOFT_CAP lowers the ceiling for cost-capped setups; there is
// deliberately no built-in clip. Static default before any lane turn has
// revealed the capacity.
func (s *Session) compactBudget() int {
	switch v := strings.TrimSpace(os.Getenv("MEMCODE_COMPACT_BUDGET")); v {
	case "":
		if b := s.servedSnapshot().inputBudget; b > 0 {
			if cap := envInt("MEMCODE_CONTEXT_SOFT_CAP"); cap > 0 && cap < b {
				b = cap
			}
			return b * compactBudgetPct / 100
		}
		return s.windowFallbackBudget()
	case "off", "0":
		return 0
	default:
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
		return s.windowFallbackBudget()
	}
}

// windowFallbackBudget is the pre-learning budget: a fraction of the serving
// model's real catalog window (ContextWindow prefers the gateway-reported
// serving window, else the model's catalog size — never an absolute number).
func (s *Session) windowFallbackBudget() int {
	b := s.ContextWindow() * windowFallbackPct / 100
	if cap := envInt("MEMCODE_CONTEXT_SOFT_CAP"); cap > 0 && cap < b {
		b = cap
	}
	return b
}

// envInt reads a positive integer env var (0 when unset/invalid).
func envInt(name string) int {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// compactIfNeeded compacts the running history when its estimated size exceeds the
// budget, at a safe turn boundary BEFORE the next turn is assembled (so the smaller
// prompt is what gets routed — keeping the turn on the cheap lane). Mid-session plan
// and research continuations (HasStartedTurn) are exempt so in-flight analytical
// context stays raw for synthesis, while a brand-new /plan or /research compacts
// oversized finished history before turn 1 begins. Best-effort — any failure leaves
// the history untouched.
func (s *Session) compactIfNeeded(ctx context.Context, st *ChatState) {
	if (s.planCtl.Analytical() && s.planCtl.HasStartedTurn()) || s.compactBudget() <= 0 {
		return
	}
	est := compaction.EstimateTokens(st.messages)
	if est <= s.compactBudget() || !s.compactWouldHelp(est) {
		return
	}
	keep := compactKeepRecent
	if n := compaction.CountTurns(st.messages); n > 1 && n <= keep {
		// Fewer than compactKeepRecent giant turns (e.g. multi-hundred-K research
		// runs) already crossed the window budget: keep the latest turn verbatim
		// and summarize the older ones instead of skipping compaction altogether.
		keep = 1
	}
	if line, ok := s.compactMessages(ctx, &st.messages, keep, false); ok {
		s.printf("%s\n", metaStyle.Render("  "+line))
	}
}

// Compact is the manual /compact entry point: force a compaction now and return a
// one-line result for the front-end to print (success line, or why it was a no-op).
func (s *Session) Compact(ctx context.Context, st *ChatState) string {
	if s.turnRunning.Load() {
		return "busy — wait for the current turn to finish before compacting."
	}
	s.lastCompactAfter = 0 // the user asked — reset the back-off baseline
	s.lastCompactProjected = 0
	line, ok := s.compact(ctx, st, true)
	if ok {
		s.invalidateBudgetAnchor()
		s.refreshLiveProjection(st.messages)
	}
	return line
}

// compact summarizes the older turns of st.messages, keeping the recent turns raw.
func (s *Session) compact(ctx context.Context, st *ChatState, manual bool) (string, bool) {
	return s.compactMessages(ctx, &st.messages, compactKeepRecent, manual)
}

// compactKeepRecentOnOverflow is the AGGRESSIVE keep-count used by the reactive
// overflow path (loop.go): a turn that overflowed even Anthropic's window must shrink
// hard, so keep far fewer recent turns than the proactive budget trigger does.
const compactKeepRecentOnOverflow = 2

// recoverContextOverflow shrinks *messages after a real wire.ErrContextOverflow
// in any mode (chat, plan, or research). It first offloads stale raw tool_result
// payloads (which rescues a single tool-heavy turn even when there is only 1
// user turn), then summarizes older completed turns — dropping keepRecent to 1
// when ≤2 huge turns already overflowed so the active turn stays raw while prior
// turns compact.
func (s *Session) recoverContextOverflow(ctx context.Context, messages *[]wire.Message) (string, bool) {
	before := compaction.EstimateTokens(*messages)
	spilled := s.spillLargeInlineBlocks(*messages, 8*1024, true)
	evicted := compaction.EvictStaleToolResultsOpts(*messages, 4, s.evictOpts())
	keep := compactKeepRecentOnOverflow
	if compaction.CountTurns(*messages) <= keep {
		keep = 1
	}
	line, compacted := s.compactMessages(ctx, messages, keep, false)
	if !compacted {
		line, compacted = s.compactIntraTurnMessages(ctx, messages, 2)
	}
	s.invalidateBudgetAnchor()
	s.refreshLiveProjection(*messages)
	offloaded := spilled + evicted
	if compacted {
		if offloaded > 0 {
			return fmt.Sprintf("offloaded %d tool output(s), %s", offloaded, line), true
		}
		return line, true
	}
	if offloaded > 0 && compaction.EstimateTokens(*messages) < before {
		return fmt.Sprintf("offloaded %d stale tool output(s)", offloaded), true
	}
	return "", false
}

// compactMessages summarizes the older turns of a message slice into a single warm
// block plus the authoritative operational-state envelope, keeping the last
// keepRecent turns raw.
func (s *Session) compactMessages(ctx context.Context, messages *[]wire.Message, keepRecent int, manual bool) (string, bool) {
	head, tail, ok := compaction.Plan(*messages, keepRecent)
	if !ok {
		return "nothing to compact yet — the conversation is still short.", false
	}
	return s.executeCompaction(ctx, messages, head, tail, compaction.CountTurns(head), manual, false)
}

// compactIntraTurnMessages compacts completed earlier tool steps inside a single
// marathon autonomous turn when CountTurns <= 1, verified by exact tool_use /
// tool_result ID completeness.
func (s *Session) compactIntraTurnMessages(ctx context.Context, messages *[]wire.Message, keepSteps int) (string, bool) {
	head, tail, ok := compaction.PlanIntraTurn(*messages, keepSteps)
	if !ok {
		return "", false
	}
	return s.executeCompaction(ctx, messages, head, tail, len(head)/2, false, true)
}

func (s *Session) executeCompaction(
	ctx context.Context,
	messages *[]wire.Message,
	head, tail []wire.Message,
	unitCount int,
	manual bool,
	intraTurn bool,
) (string, bool) {
	ctx, endSleep := s.BeginSleepWork(ctx, "compaction")
	defer endSleep()
	s.compactMu.Lock()
	defer s.compactMu.Unlock()

	if err := ctx.Err(); err != nil {
		s.setCompactionStatus(CompactionStatus{Phase: CompactionCancelled})
		return "compaction cancelled.", false
	}

	// Work strictly on deep-cloned slices so *messages is NEVER mutated in-flight;
	// on cancellation, provider error, or validation failure the caller's original
	// recoverable history remains 100% intact with zero replayed effects.
	headCopy := compaction.CloneMessages(head)
	tailCopy := compaction.CloneMessages(tail)

	win := s.ContextWindow()
	beforeRaw := compaction.EstimateTokens(*messages)
	beforeCtx := max(s.ContextTokens(), beforeRaw)
	beforePct := 0
	if win > 0 {
		beforePct = beforeCtx * 100 / win
	}

	s.setCompactionStatus(CompactionStatus{
		Phase:        CompactionRunning,
		Stage:        1,
		TotalStages:  1,
		BeforeTokens: beforeCtx,
		BeforePct:    beforePct,
	})

	// Persist live non-read_file tool outputs (text + structured ContentBlocks) in
	// headCopy to immutable 0600 artifacts on disk before summarizing.
	s.persistHeadToolResults(headCopy)

	cctx, cancel := context.WithTimeout(ctx, compactTimeout)
	defer cancel()

	summary, stages, err := s.activeCompactionStrategy().Summarize(cctx, s, headCopy)
	if err != nil {
		if ctx.Err() != nil {
			s.setCompactionStatus(CompactionStatus{
				Phase: CompactionCancelled, BeforeTokens: beforeCtx, BeforePct: beforePct,
			})
			return "compaction cancelled.", false
		}
		s.setCompactionStatus(CompactionStatus{
			Phase: CompactionFailed, BeforeTokens: beforeCtx, BeforePct: beforePct,
		})
		return "compaction failed (keeping full history): " + err.Error(), false
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		s.setCompactionStatus(CompactionStatus{
			Phase: CompactionFailed, BeforeTokens: beforeCtx, BeforePct: beforePct,
		})
		return "compaction produced no summary — leaving history as-is.", false
	}

	stateBlock := s.operationalStateEnvelope()
	candidate := newCompactedHistoryWithState(summary, stateBlock, tailCopy)
	if vErr := compaction.ValidateHistory(candidate); vErr != nil {
		s.setCompactionStatus(CompactionStatus{
			Phase: CompactionFailed, BeforeTokens: beforeCtx, BeforePct: beforePct,
		})
		return "compaction validation failed (keeping full history): " + vErr.Error(), false
	}
	if ctx.Err() != nil {
		s.setCompactionStatus(CompactionStatus{
			Phase: CompactionCancelled, BeforeTokens: beforeCtx, BeforePct: beforePct,
		})
		return "compaction cancelled.", false
	}

	// Atomic installation of validated compacted history.
	*messages = candidate
	s.compactionSeq.Add(1)

	afterRaw := compaction.EstimateTokens(*messages)
	s.invalidateBudgetAnchor()
	s.refreshLiveProjection(*messages)
	afterCtx := max(s.ContextTokens(), afterRaw)
	afterPct := 0
	if win > 0 {
		afterPct = afterCtx * 100 / win
	}

	s.setCompactionStatus(CompactionStatus{
		Phase:        CompactionCompleted,
		Stage:        stages,
		TotalStages:  stages,
		BeforeTokens: beforeCtx,
		AfterTokens:  afterCtx,
		BeforePct:    beforePct,
		AfterPct:     afterPct,
	})

	s.lastCompactSummary = summary
	s.lastCompactAfter = afterRaw
	s.lastCompactProjected = afterCtx
	s.logCompaction(summary)
	s.emit(ctx, events.KindContextCompacted, map[string]any{
		"raw_history_tokens":       beforeRaw,
		"summary_tokens":           estimateTokens(len(summary)),
		"compacted_turns":          unitCount,
		"stages":                   stages,
		"context_before_tokens":    beforeCtx,
		"context_after_compaction": afterRaw,
		"before_pct":               beforePct,
		"after_pct":                afterPct,
		"intra_turn":               intraTurn,
		"ineffective":              afterRaw > s.compactBudget(),
		"manual":                   manual,
	})
	unitLabel := "turn(s)"
	if intraTurn {
		unitLabel = "step(s)"
	}
	stageNote := ""
	if stages > 1 {
		stageNote = fmt.Sprintf(", %d stages", stages)
	}
	pctNote := ""
	if win > 0 && beforePct > 0 {
		pctNote = fmt.Sprintf(" · %d%% → %d%% ctx", beforePct, afterPct)
	}
	return fmt.Sprintf("⊙ compacted context — summarized %d earlier %s%s (≈%s → ≈%s tokens%s)",
		max(unitCount, 1), unitLabel, stageNote, kTokens(beforeCtx), kTokens(afterCtx), pctNote), true
}

const compactedMarker = "[Earlier conversation compacted to the summary below to save context. " +
	"Authoritative operational state (active task, todos, steering constraints, subagents, scratchpad, " +
	"and saved tool/report artifact paths on disk) is attached directly below by the runtime. " +
	"Use read_file(path, start_line, end_line) to inspect saved artifacts or workspace files — NEVER " +
	"re-run an effectful command merely to recover earlier output, and retrieve earlier session notes " +
	"with memcode{command:\"session\", target:\"search\", query:\"…\"} if needed.]"

func newCompactedHistoryWithState(summary, stateBlock string, tail []wire.Message) []wire.Message {
	body := compactedMarker
	if strings.TrimSpace(stateBlock) != "" {
		body += "\n\n" + stateBlock
	}
	body += "\n\n" + summary
	if len(tail) > 0 && tail[0].Role == "assistant" {
		// Intra-turn cut: tail begins at a closed assistant step, so a single user
		// summary message preserves strict user → assistant role alternation.
		out := make([]wire.Message, 0, len(tail)+1)
		out = append(out, wire.Message{
			Role:   "user",
			Blocks: []wire.Block{{Type: "text", Text: body + "\n\nContinue the active task from the preserved steps below:"}},
		})
		return append(out, tail...)
	}
	out := make([]wire.Message, 0, len(tail)+2)
	out = append(out,
		wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: body}}},
		wire.Message{Role: "assistant", Blocks: []wire.Block{{Type: "text", Text: "Understood — I'll continue from that summary and operational state."}}},
	)
	return append(out, tail...)
}

// logCompaction records the warm summary in the episodic log so /recap, recall, and
// a later session can see it (COMPACTION.md hard rule #3).
func (s *Session) logCompaction(summary string) {
	if s.slog.Load() == nil {
		return
	}
	s.slog.Load().Append(sessionlog.Record{Kind: sessionlog.KindCompaction, Text: s.redactor.Redact(summary)})
}

// kTokens renders an estimated token count compactly ("1.2k", "850").
func kTokens(n int) string {
	if n < 1000 {
		return strconv.Itoa(n)
	}
	return fmt.Sprintf("%.1fk", float64(n)/1000)
}
