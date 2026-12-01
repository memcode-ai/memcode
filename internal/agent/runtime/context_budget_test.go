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
	"sync"
	"testing"

	"github.com/memcode-ai/memcode/internal/agent/compaction"
	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/config"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/wire"
)

func openTestStore(t *testing.T) store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func buildTurnsWithPayload(turns int, payloadBytes int) []wire.Message {
	blob := strings.Repeat("a", payloadBytes)
	var msgs []wire.Message
	for i := 0; i < turns; i++ {
		id := fmt.Sprintf("call_%d", i)
		msgs = append(msgs,
			wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: fmt.Sprintf("step %d request", i)}}},
			wire.Message{Role: "assistant", Blocks: []wire.Block{{Type: "tool_use", ID: id, Name: "bash", Input: json.RawMessage(`{"command":"echo step"}`)}}},
			wire.Message{Role: "user", Blocks: []wire.Block{{Type: "tool_result", ToolUseID: id, Content: blob}}},
			wire.Message{Role: "assistant", Blocks: []wire.Block{{Type: "text", Text: fmt.Sprintf("finished step %d", i)}}},
		)
	}
	return msgs
}

// 1. Validate thresholds + gradual context growth across <70%, 70-80%, 80-85%, 85-90%, >90%.
func TestGraduatedContextLadderAndConfigValidation(t *testing.T) {
	// Invalid configs rejected cleanly.
	if err := ValidateContextConfig(&config.ContextConfig{PrunePct: 85, CompactPct: 80}); err == nil {
		t.Fatal("inverted thresholds must fail validation")
	}
	if err := ValidateContextConfig(&config.ContextConfig{HardCapPct: 105}); err == nil {
		t.Fatal("out-of-range hard_cap_pct must fail validation")
	}
	if err := ValidateContextConfig(&config.ContextConfig{PrunePct: 70, CompactPct: 80, RequirePct: 85, HardCapPct: 90, MinGainPct: 15}); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	ctx := context.Background()
	st := openTestStore(t)
	root := t.TempDir()

	compactCalls := 0
	prov := &funcProvider{fn: func(_ context.Context, r wire.Request) (wire.Response, error) {
		if r.Mode == "compact" {
			compactCalls++
			return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: "Summary of earlier steps."}}}, nil
		}
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: "ok"}}}, nil
	}}

	s := newSess(st, prov, root, "sonnet", permissions.ModeAuto, io.Discard)
	s.sessionID = "sess_ladder"
	s.SetPin("sonnet", 20_000) // 20K window → ~16K effective input limit

	// <70% (~4K tokens): untouched, zero compaction, zero eviction.
	smallMsgs := buildTurnsWithPayload(2, 4_000) // ~2K tokens
	beforeTok := compaction.EstimateTokens(smallMsgs)
	req := wire.Request{Messages: smallMsgs, MaxTokens: 2048}
	if _, err := s.prepareRequestContext(ctx, llm.MainLoop, &req, &smallMsgs, true); err != nil {
		t.Fatalf("<70%% failed: %v", err)
	}
	if compaction.EstimateTokens(smallMsgs) != beforeTok || compactCalls != 0 {
		t.Fatalf("<70%% should leave messages untouched; compactCalls=%d", compactCalls)
	}

	// 70–80% (~12.5K tokens on 16K limit ≈ 78%): prunes stale tool outputs to disk without calling LLM compactor.
	pruneMsgs := buildTurnsWithPayload(12, 3_600) // 12 * ~900 = ~11K raw * 1.15 ≈ 12.6K (78%)
	reqPrune := wire.Request{Messages: pruneMsgs, MaxTokens: 2048}
	if _, err := s.prepareRequestContext(ctx, llm.MainLoop, &reqPrune, &pruneMsgs, true); err != nil {
		t.Fatalf("70-80%% prune failed: %v", err)
	}
	if compactCalls != 0 {
		t.Fatalf("70-80%% should prune without invoking compactor when pruning drops below 80%%, got %d", compactCalls)
	}

	// >=80% with non-evictable prose turns: triggers proactive compaction before provider dispatch.
	var proseTurns []wire.Message
	for i := 0; i < 12; i++ {
		proseTurns = append(proseTurns,
			wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: strings.Repeat("architecture detail ", 120)}}},
			wire.Message{Role: "assistant", Blocks: []wire.Block{{Type: "text", Text: strings.Repeat("verified module design ", 120)}}},
		)
	}
	reqCompact := wire.Request{Messages: proseTurns, MaxTokens: 2048}
	proj, err := s.prepareRequestContext(ctx, llm.MainLoop, &reqCompact, &proseTurns, true)
	if err != nil {
		t.Fatalf("80-85%% proactive compact failed: %v", err)
	}
	if compactCalls == 0 || proj.UtilizationPct >= 80 {
		t.Fatalf("expected proactive compaction to shrink below 80%%; compactCalls=%d pct=%d%%", compactCalls, proj.UtilizationPct)
	}
}

type funcProvider struct {
	fn func(context.Context, wire.Request) (wire.Response, error)
}

func (p *funcProvider) Complete(ctx context.Context, r wire.Request) (wire.Response, error) {
	return p.fn(ctx, r)
}

// 2 & 3. Sudden large tool outputs + oversized individual messages + impossible window refusal.
func TestSuddenLargeToolOutputAndOversizedSingleMessage(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	root := t.TempDir()

	prov := &funcProvider{fn: func(_ context.Context, r wire.Request) (wire.Response, error) {
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: "Compacted summary."}}}, nil
	}}
	s := newSess(st, prov, root, "sonnet", permissions.ModeAuto, io.Discard)
	s.sessionID = "sess_burst"
	s.SetPin("sonnet", 24_000)

	// Previous call reported small usage (3,000 tokens), then a single tool result suddenly
	// appends 80KB (~20K+ tokens), pushing projected usage well past 90%!
	s.recordResponseCalibration(2800, 1000, wire.Response{InputTokens: 2000, CacheReadTokens: 1000})
	if got := s.ContextTokens(); got != 3000 {
		t.Fatalf("cached tokens must be included in ContextTokens: got %d, want 3000", got)
	}

	burstOutput := "HEADER_MARKER\n" + strings.Repeat("benchmark row output data\n", 3200) + "FOOTER_TRACEBACK_MARKER"
	msgs := []wire.Message{
		{Role: "user", Blocks: []wire.Block{{Type: "text", Text: "run holdout"}}},
		{Role: "assistant", Blocks: []wire.Block{{Type: "tool_use", ID: "b1", Name: "bash", Input: json.RawMessage(`{"command":"pytest"}`)}}},
		{Role: "user", Blocks: []wire.Block{{Type: "tool_result", ToolUseID: "b1", Content: burstOutput}}},
	}
	req := wire.Request{Messages: msgs, MaxTokens: 2048}
	proj, err := s.prepareRequestContext(ctx, llm.MainLoop, &req, &msgs, true)
	if err != nil {
		t.Fatalf("sudden large tool output should be spilled to fit budget, got err: %v", err)
	}
	if proj.UtilizationPct > 90 {
		t.Fatalf("projected utilization after spilling sudden burst = %d%%, want <= 90%%", proj.UtilizationPct)
	}
	artPath := compaction.ExtractArtifactPath(msgs[2].Blocks[0].Content)
	if artPath == "" {
		t.Fatalf("expected spilled artifact reference in tool_result, got: %q", msgs[2].Blocks[0].Content)
	}
	diskBytes, err := os.ReadFile(artPath)
	if err != nil || string(diskBytes) != burstOutput {
		t.Fatalf("spilled artifact on disk must match original byte-for-byte (err=%v, len=%d vs %d)", err, len(diskBytes), len(burstOutput))
	}

	// Oversized individual user message (>90% of window in 1 message) spills losslessly too.
	hugePaste := "SPEC_START\n" + strings.Repeat("requirement line in spec\n", 4000) + "SPEC_END"
	single := []wire.Message{{Role: "user", Blocks: []wire.Block{{Type: "text", Text: hugePaste}}}}
	reqSingle := wire.Request{Messages: single, MaxTokens: 2048}
	projSingle, err := s.prepareRequestContext(ctx, llm.MainLoop, &reqSingle, &single, true)
	if err != nil || projSingle.UtilizationPct > 90 {
		t.Fatalf("oversized single user message failed to fit: err=%v pct=%d%%", err, projSingle.UtilizationPct)
	}
	userArt := compaction.ExtractArtifactPath(single[0].Blocks[0].Text)
	if userArt == "" {
		t.Fatalf("oversized user message missing saved artifact path: %q", single[0].Blocks[0].Text)
	}

	// Irreducible system instructions exceeding a tiny window must be blocked BEFORE dispatch.
	sTiny := newSess(st, prov, root, "sonnet", permissions.ModeAuto, io.Discard)
	sTiny.SetPin("sonnet", 1_000)
	impossible := wire.Request{
		System:   strings.Repeat("mandatory system doctrine ", 400),
		Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{{Type: "text", Text: "hi"}}}},
	}
	if _, err := sTiny.prepareRequestContext(ctx, llm.MainLoop, &impossible, &impossible.Messages, true); !errors.Is(err, wire.ErrContextOverflow) {
		t.Fatalf("expected pre-dispatch ErrContextOverflow on irreducible prompt, got %v", err)
	}
}

// 4. Context growth during reflection (reflectGate).
func TestReflectionCompactsBeforeDispatchWhenOverBudget(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	root := t.TempDir()

	var reflectPromptToks int
	compacted := false
	prov := &funcProvider{fn: func(_ context.Context, r wire.Request) (wire.Response, error) {
		if r.Mode == "compact" {
			compacted = true
			return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: "Research findings summary."}}}, nil
		}
		if r.Mode == "reflect_research" || r.Mode == "reflect" {
			reflectPromptToks = compaction.EstimateRequestTokens(provider.ComposedForEstimate(r))
			return wire.Response{StopReason: "tool_use", Blocks: []wire.Block{
				{Type: "tool_use", ID: "r1", Name: "record_reflection", Input: json.RawMessage(`{"sufficient":true,"decision":"synthesize"}`)},
			}}, nil
		}
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: "ok"}}}, nil
	}}

	s := newSess(st, prov, root, "sonnet", permissions.ModeAsk, io.Discard)
	s.sessionID = "sess_reflect"
	s.EnterResearch(ctx, "analyze CLU architecture")
	s.SetPin("sonnet", 16_000)

	// Prose-heavy research history (>85% of 16K window even after tool pruning) forces
	// reflectGate to compact before dispatching the reflection request.
	var msgs []wire.Message
	for i := 0; i < 8; i++ {
		msgs = append(msgs,
			wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: strings.Repeat("research question segment ", 120)}}},
			wire.Message{Role: "assistant", Blocks: []wire.Block{{Type: "text", Text: strings.Repeat("synthesized subsystem finding ", 140)}}},
		)
	}
	committed := 0
	refl := s.reflectGate(ctx, &msgs, &committed, "reflect_research")
	if refl.Decision != "synthesize" {
		t.Fatalf("reflect decision = %q, want synthesize", refl.Decision)
	}
	if !compacted || reflectPromptToks <= 0 || reflectPromptToks > 13_000 {
		t.Fatalf("reflectGate did not compact over-budget research before dispatch: compacted=%v reflectPromptToks=%d", compacted, reflectPromptToks)
	}
}

// 5, 6 & 9. Repeated intra-turn compaction during a single long-running autonomous task
// with mid-turn steering, subagent reports, effectful bash outputs, todos, authorization,
// and a smaller utility-model context window.
func TestRepeatedIntraTurnCompactionPreservesStateArtifactsAndFitsUtilityWindow(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	root := t.TempDir()

	const utilityWindow = 14_000 // utility model window smaller than the 28K main window!
	var mu sync.Mutex
	compactCalls := 0
	maxCompactReqTok := 0
	mainStep := 0

	prov := &funcProvider{fn: func(_ context.Context, r wire.Request) (wire.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		if r.Mode == "compact" {
			compactCalls++
			tok := compaction.EstimateRequestTokens(provider.ComposedForEstimate(r))
			if tok > maxCompactReqTok {
				maxCompactReqTok = tok
			}
			// Enforce smaller utility-model window strictly!
			if tok+r.MaxTokens > utilityWindow {
				return wire.Response{}, fmt.Errorf("compactor overflow: %d + %d > %d: %w", tok, r.MaxTokens, utilityWindow, wire.ErrContextOverflow)
			}
			// Deliberately return a minimal summary so operational state MUST come from
			// the runtime's authoritative envelope, not LLM memory!
			return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: fmt.Sprintf("Minimal summary #%d.", compactCalls)}}}, nil
		}
		if r.Mode != "chat" {
			return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: "{}"}}}, nil
		}
		mainStep++
		if mainStep <= 8 {
			return wire.Response{
				StopReason: "tool_use",
				Blocks: []wire.Block{{
					Type:      "tool_use",
					ID:        fmt.Sprintf("step_%d", mainStep),
					Name:      tools.ListDir,
					Input:     json.RawMessage(`{"path":"."}`),
					Signature: strings.Repeat("sig", 2800), // simulate large Gemini thoughtSignature (~3.2K tok/step)
				}},
			}, nil
		}
		// Final step: verify the compacted prompt carries authoritative operational state!
		joined := ""
		for _, m := range r.Messages {
			for _, b := range m.Blocks {
				joined += b.Text + "\n" + b.Content + "\n"
			}
		}
		for _, mustHave := range []string{
			"AUTHORITATIVE OPERATIONAL STATE",
			"Complete general CLU holdout",
			"never drop property predicates",
			"001-agent.md",
			"permission_mode=read-only",
		} {
			if !strings.Contains(joined, mustHave) {
				return wire.Response{}, fmt.Errorf("post-compaction context missing %q", mustHave)
			}
		}
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: "All 520 holdout items verified."}}}, nil
	}}

	// Create a file in root so ListDir returns sizable output each iteration.
	for i := 0; i < 15; i++ {
		_ = os.WriteFile(filepath.Join(root, fmt.Sprintf("domain_%02d_long_module_name.py", i)), []byte("x = 1\n"), 0o644)
	}

	s := newSess(st, prov, root, "gemini-pro", permissions.ModeAuto, io.Discard)
	s.sessionID = "sess_marathon"
	s.SetPin("gemini-pro", 28_000) // 28K main window (~9K tools+sys, leaving ~15K for messages)
	pol := DefaultContextPolicy()
	pol.CompactorWindow = utilityWindow // 14K utility model window < 28K main window!
	s.SetContextPolicy(pol)
	s.chatReadOnly = true // authorization boundary to preserve across compactions
	s.lastUserText = "Complete general CLU holdout"
	s.applyTodoAction("create", wireToTodos([]tools.TodoItemWire{
		{Title: "Freeze SHA-256 hashes", Status: "done"},
		{Title: "Complete general CLU holdout", Status: "active"},
	}), tools.TodoInput{})

	// Spill a subagent report up front (001-agent.md) and wire a mid-turn steer on step 2.
	subReport := strings.Repeat("subagent benchmark audit line\n", 800)
	spilledDigest := s.spillReport("agent", subReport)
	steeredOnce := false
	s.SetSteerDrain(func() []string {
		if !steeredOnce {
			steeredOnce = true
			return []string{"never drop property predicates"}
		}
		return nil
	})

	// Also cap compactor's effective budget so buildBoundedCompactionRequest bounds transcript
	// strictly inside utilityWindow (14K).
	s.recordServed(func(v *servedState) { v.inputBudget = 24_000 })
	t.Setenv("MEMCODE_CONTEXT_SOFT_CAP", "24000")

	msgs := []wire.Message{
		{Role: "user", Blocks: []wire.Block{{Type: "text", Text: "Complete general CLU holdout"}}},
		{Role: "assistant", Blocks: []wire.Block{{Type: "tool_use", ID: "init_agent", Name: "agent", Input: json.RawMessage(`{"task":"audit"}`)}}},
		{Role: "user", Blocks: []wire.Block{{Type: "tool_result", ToolUseID: "init_agent", Content: spilledDigest}}},
	}

	_, completed, err := s.runLoop(ctx, promptSpec{mode: "chat"}, &msgs)
	if err != nil || !completed {
		t.Fatalf("marathon single-turn loop failed: completed=%v err=%v", completed, err)
	}
	if compactCalls < 2 {
		t.Fatalf("expected >= 2 repeated intra-turn compactions, got %d", compactCalls)
	}

	// Also verify a huge 60K-token head shrinks cleanly inside an 8K utility model's
	// effective budget (including composed compact system instructions + reserved output).
	polSmall := DefaultContextPolicy()
	polSmall.CompactorWindow = 8_000
	s.SetContextPolicy(polSmall)
	hugeHead := buildTurnsWithPayload(25, 4_000)
	s.persistHeadToolResults(hugeHead)
	creq := s.buildBoundedCompactionRequest(ctx, hugeHead)
	cproj := s.ProjectRequestUsage(ctx, llm.Compact, creq)
	if cproj.ProjectedInput > cproj.EffectiveLimit {
		t.Fatalf("bounded compaction request (%d projected) exceeded 8K utility EffectiveLimit (%d)",
			cproj.ProjectedInput, cproj.EffectiveLimit)
	}
}

// 7 & 8. Hysteresis prevents back-to-back compaction thrash + model switch to smaller window.
func TestHysteresisAntiThrashAndSmallerWindowModelSwitch(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	root := t.TempDir()

	compactCount := 0
	prov := &funcProvider{fn: func(_ context.Context, r wire.Request) (wire.Response, error) {
		if r.Mode == "compact" {
			compactCount++
			// Return a summary nearly as large as the kept budget to test hysteresis anti-thrash.
			return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: strings.Repeat("dense summary ", 450)}}}, nil
		}
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: "ok"}}}, nil
	}}

	s := newSess(st, prov, root, "gemini-pro", permissions.ModeAuto, io.Discard)
	s.sessionID = "sess_hyst"
	chat := s.StartChat(ctx)
	defer s.EndChat(ctx)

	// Start on a 1,000,000-token model with ~18,000 tokens of conversation (~1.8% utilization).
	s.SetPin("gemini-pro", 1_000_000)
	for i := 0; i < 10; i++ {
		chat.messages = append(chat.messages,
			wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: strings.Repeat("design requirement prose ", 140)}}},
			wire.Message{Role: "assistant", Blocks: []wire.Block{{Type: "text", Text: strings.Repeat("implementation analysis ", 140)}}},
		)
	}
	s.refreshLiveProjection(chat.messages)
	largeWinPct := s.ContextTokens() * 100 / s.ContextWindow()
	if largeWinPct >= 10 {
		t.Fatalf("expected <10%% on 1M window, got %d%%", largeWinPct)
	}

	// Switch /model to a smaller 20,000-token window! Footer window + % must immediately reflect 20K,
	// and prepareRequestContext must compact BEFORE sending to the smaller model.
	s.SetPin("sonnet", 20_000)
	if got := s.ContextWindow(); got != 20_000 {
		t.Fatalf("ContextWindow after SetPin = %d, want 20000", got)
	}
	smallWinPct := s.ContextTokens() * 100 / s.ContextWindow()
	if smallWinPct < 70 {
		t.Fatalf("expected footer utilization to jump >=70%% on 20K model switch, got %d%%", smallWinPct)
	}

	req := wire.Request{Messages: chat.messages, MaxTokens: 2048}
	if _, err := s.prepareRequestContext(ctx, llm.MainLoop, &req, &chat.messages, true); err != nil {
		t.Fatalf("pre-dispatch after switching to smaller model failed: %v", err)
	}
	if compactCount != 1 {
		t.Fatalf("expected 1 compaction after model switch, got %d", compactCount)
	}

	// Simulate an adjacent iteration landing at ~82% (in 80-85% proactive band) with <15% growth:
	// hysteresis MUST suppress a redundant back-to-back compaction!
	s.lastCompactAfter = compaction.EstimateTokens(chat.messages)
	s.lastCompactProjected = 13_200 // 82% of 16K limit
	if s.hysteresisAllowsProactive(chat.messages, ContextProjection{
		RawMsgTokens:   s.lastCompactAfter + 100,
		ProjectedInput: 13_400,
		EffectiveLimit: 16_000,
		UtilizationPct: 83,
	}, s.effectiveContextPolicy()) {
		t.Fatal("hysteresis failed: allowed back-to-back proactive compaction without 15% regrowth")
	}
}

// 10. Emergency provider context-overflow recovery fallback + no cached-token double counting.
func TestProviderContextOverflowFallbackAndNoCacheDoubleCount(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	root := t.TempDir()

	mainAttempts := 0
	prov := &funcProvider{fn: func(_ context.Context, r wire.Request) (wire.Response, error) {
		if r.Mode == "compact" {
			return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: "Emergency summary."}}}, nil
		}
		if r.Mode != "chat" {
			return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: "{}"}}}, nil
		}
		mainAttempts++
		if mainAttempts == 1 {
			// Provider unexpectedly rejects despite pre-dispatch thinking it fits.
			return wire.Response{}, fmt.Errorf("provider upstream limit: %w", wire.ErrContextOverflow)
		}
		return wire.Response{
			StopReason:       "end_turn",
			Blocks:           []wire.Block{{Type: "text", Text: "Recovered after provider overflow."}},
			InputTokens:      2000, // uncached
			CacheReadTokens:  5000, // cached read
			CacheWriteTokens: 1000, // cached write → TotalInput = 8000
			OutputTokens:     300,
		}, nil
	}}

	s := newSess(st, prov, root, "sonnet", permissions.ModeAuto, io.Discard)
	s.sessionID = "sess_fallback"
	s.SetPin("sonnet", 200_000)

	msgs := buildTurnsWithPayload(4, 2_000)
	_, ok, err := s.runLoop(ctx, promptSpec{mode: "chat"}, &msgs)
	if err != nil || !ok || mainAttempts != 2 {
		t.Fatalf("emergency overflow fallback failed: ok=%v err=%v attempts=%d", ok, err, mainAttempts)
	}

	// ContextTokens must equal full TotalInput (2000 + 5000 + 1000 = 8000, cache-inclusive),
	// and Spend() / Tokens() must NOT double-count cached tokens!
	if got := s.ContextTokens(); got != 8000 {
		t.Fatalf("ContextTokens() = %d, want 8000 (cache-inclusive)", got)
	}
	uncached, out, cr, cw, _ := s.Spend()
	if uncached < 2000 || cr != 5000 || cw != 1000 || out < 300 {
		t.Fatalf("Spend() breakdown wrong: in=%d out=%d cr=%d cw=%d", uncached, out, cr, cw)
	}
	totIn, _ := s.Tokens()
	if totIn != uncached+cr+cw {
		t.Fatalf("Tokens() double-counted cache: totIn=%d != uncached(%d)+cr(%d)+cw(%d)", totIn, uncached, cr, cw)
	}
}
