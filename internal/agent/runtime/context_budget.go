package runtime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/agent/compaction"
	"github.com/memcode-ai/memcode/internal/config"
	detachedjobs "github.com/memcode-ai/memcode/internal/jobs"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/statedir"
	"github.com/memcode-ai/memcode/internal/wire"
)

// ContextPolicy defines the graduated, model-aware context management ladder
// (expressed as percentages of the model's effective context budget).
type ContextPolicy struct {
	PrunePct        int // 70–80%: safely prune superseded/recoverable tool outputs (default 70)
	CompactPct      int // 80–85%: proactively compact at safe boundaries when hysteresis allows (default 80)
	RequirePct      int // 85–90%: require compaction before dispatching further requests (default 85)
	HardCapPct      int // >90%: spill oversized blocks and block requests that cannot fit (default 90)
	MinGainPct      int // minimum % reclaimed / regrown for proactive hysteresis (default 15)
	CompactorWindow int // optional explicit window override for llm.Compact (0 = target model catalog window)
}

// DefaultContextPolicy returns Memcode's baseline graduated context policy.
func DefaultContextPolicy() ContextPolicy {
	return ContextPolicy{
		PrunePct:   70,
		CompactPct: 80,
		RequirePct: 85,
		HardCapPct: 90,
		MinGainPct: 15,
	}
}

// ValidateContextConfig validates user-supplied context threshold and hysteresis
// overrides, rejecting out-of-range or inverted percentages.
func ValidateContextConfig(cfg *config.ContextConfig) error {
	if cfg == nil {
		return nil
	}
	checkPct := func(name string, v, lo, hi int) error {
		if v != 0 && (v < lo || v > hi) {
			return fmt.Errorf("context.%s (%d) must be between %d and %d", name, v, lo, hi)
		}
		return nil
	}
	if err := checkPct("prune_pct", cfg.PrunePct, 10, 95); err != nil {
		return err
	}
	if err := checkPct("compact_pct", cfg.CompactPct, 15, 95); err != nil {
		return err
	}
	if err := checkPct("require_pct", cfg.RequirePct, 20, 96); err != nil {
		return err
	}
	if err := checkPct("hard_cap_pct", cfg.HardCapPct, 25, 98); err != nil {
		return err
	}
	if err := checkPct("min_gain_pct", cfg.MinGainPct, 5, 50); err != nil {
		return err
	}
	p := DefaultContextPolicy()
	if cfg.PrunePct > 0 {
		p.PrunePct = cfg.PrunePct
	}
	if cfg.CompactPct > 0 {
		p.CompactPct = cfg.CompactPct
	}
	if cfg.RequirePct > 0 {
		p.RequirePct = cfg.RequirePct
	}
	if cfg.HardCapPct > 0 {
		p.HardCapPct = cfg.HardCapPct
	}
	if p.PrunePct > p.CompactPct || p.CompactPct > p.RequirePct || p.RequirePct > p.HardCapPct {
		return fmt.Errorf("context thresholds must be non-decreasing (prune=%d <= compact=%d <= require=%d <= hard_cap=%d)",
			p.PrunePct, p.CompactPct, p.RequirePct, p.HardCapPct)
	}
	return nil
}

// Normalize fills zero values from defaults and clamps ordering invariants.
func (p ContextPolicy) Normalize() ContextPolicy {
	def := DefaultContextPolicy()
	if p.PrunePct <= 0 {
		p.PrunePct = def.PrunePct
	}
	if p.CompactPct <= 0 {
		p.CompactPct = def.CompactPct
	}
	if p.RequirePct <= 0 {
		p.RequirePct = def.RequirePct
	}
	if p.HardCapPct <= 0 {
		p.HardCapPct = def.HardCapPct
	}
	if p.MinGainPct <= 0 {
		p.MinGainPct = def.MinGainPct
	}
	p.PrunePct = min(max(p.PrunePct, 10), 92)
	p.CompactPct = min(max(p.CompactPct, p.PrunePct), 94)
	p.RequirePct = min(max(p.RequirePct, p.CompactPct), 96)
	p.HardCapPct = min(max(p.HardCapPct, p.RequirePct), 98)
	p.MinGainPct = min(max(p.MinGainPct, 5), 50)
	return p
}

// SetContextConfig applies workspace/user configuration overrides for the
// graduated context policy.
func (s *Session) SetContextConfig(cfg *config.ContextConfig) {
	if cfg == nil {
		return
	}
	s.contextPolicy = ContextPolicy{
		PrunePct:   cfg.PrunePct,
		CompactPct: cfg.CompactPct,
		RequirePct: cfg.RequirePct,
		HardCapPct: cfg.HardCapPct,
		MinGainPct: cfg.MinGainPct,
	}.Normalize()
}

// SetContextPolicy overrides the session's graduated context policy directly.
func (s *Session) SetContextPolicy(p ContextPolicy) {
	s.contextPolicy = p.Normalize()
}

// SetQueueSnapshot wires a read-only view of pending scheduler requests so
// compaction's operational-state envelope preserves queued work.
func (s *Session) SetQueueSnapshot(fn func() []string) {
	s.queueSnapshot = fn
}

func (s *Session) effectiveContextPolicy() ContextPolicy {
	p := s.contextPolicy.Normalize()
	if v := envInt("MEMCODE_CONTEXT_PRUNE_PCT"); v > 0 {
		p.PrunePct = v
	}
	if v := envInt("MEMCODE_CONTEXT_COMPACT_PCT"); v > 0 {
		p.CompactPct = v
	}
	if v := envInt("MEMCODE_CONTEXT_REQUIRE_PCT"); v > 0 {
		p.RequirePct = v
	}
	if v := envInt("MEMCODE_CONTEXT_HARD_CAP_PCT"); v > 0 {
		p.HardCapPct = v
	}
	if v := envInt("MEMCODE_CONTEXT_MIN_GAIN_PCT"); v > 0 {
		p.MinGainPct = v
	}
	return p.Normalize()
}

// spilledArtifact records a full tool output, subagent report, or oversized
// message block persisted on disk under the session directory.
type spilledArtifact struct {
	Path  string
	Kind  string
	Bytes int
}

func (s *Session) recordSpilledArtifact(path, kind string, nBytes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordSpilledArtifactLocked(path, kind, nBytes)
}

func (s *Session) recordSpilledArtifactLocked(path, kind string, nBytes int) {
	for _, a := range s.spilledArtifacts {
		if a.Path == path {
			return
		}
	}
	s.spilledArtifacts = append(s.spilledArtifacts, spilledArtifact{
		Path: path, Kind: kind, Bytes: nBytes,
	})
}

// ensureArtifactIndexLocked scans existing <sessionDir>/reports and /artifacts
// once per sessionID so resumed sessions never collide with or overwrite prior
// turns' persisted artifacts, and reloads existing references into memory.
// Caller must hold s.mu.
func (s *Session) ensureArtifactIndexLocked() {
	if s.sessionID == "" || s.root == "" || s.artifactInitSession == s.sessionID {
		return
	}
	s.artifactInitSession = s.sessionID
	sessBase := filepath.Join(statedir.For(s.root), "sessions", s.sessionID)
	scan := func(sub string, counter *int) {
		dir := filepath.Join(sessBase, sub)
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, ent := range entries {
			if ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
				continue
			}
			name := ent.Name()
			if dash := strings.IndexByte(name, '-'); dash > 0 {
				if seq, err := strconv.Atoi(name[:dash]); err == nil && seq > *counter {
					*counter = seq
				}
			}
			full := filepath.Join(dir, name)
			if info, err := ent.Info(); err == nil {
				s.recordSpilledArtifactLocked(full, sub, int(info.Size()))
			}
		}
	}
	scan("reports", &s.metrics.reportsSpilled)
	scan("artifacts", &s.metrics.artifactsSpilled)
	scan("monitors", &s.metrics.monitorsStarted)
}

// writeImmutableSessionFile writes data to an owner-only (0600) file inside an
// owner-only (0700) directory via temp-file + hard-link so existing files are
// never overwritten and readers never observe partial writes. On a filename
// collision, a random 4-byte suffix is inserted before the file extension.
func writeImmutableSessionFile(dir, baseName string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	_ = os.Chmod(dir, 0o700)

	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}

	target := filepath.Join(dir, baseName)
	if err := os.Link(tmpPath, target); err == nil {
		return target, nil
	} else if !os.IsExist(err) {
		return "", err
	}

	ext := filepath.Ext(baseName)
	stem := strings.TrimSuffix(baseName, ext)
	for range 8 {
		var rnd [4]byte
		_, _ = rand.Read(rnd[:])
		cand := filepath.Join(dir, fmt.Sprintf("%s-%s%s", stem, hex.EncodeToString(rnd[:]), ext))
		if err := os.Link(tmpPath, cand); err == nil {
			return cand, nil
		} else if !os.IsExist(err) {
			return "", err
		}
	}
	return "", fmt.Errorf("failed to allocate collision-free artifact path in %s", dir)
}

func (s *Session) nextArtifactSeq(isReport bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureArtifactIndexLocked()
	if isReport {
		s.metrics.reportsSpilled++
		return s.metrics.reportsSpilled
	}
	s.metrics.artifactsSpilled++
	return s.metrics.artifactsSpilled
}

func (s *Session) recordSteerConstraint(steers []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range steers {
		st = strings.TrimSpace(st)
		if st != "" {
			s.steeredHistory = append(s.steeredHistory, st)
			s.auth.addSteer(st) // the judge weighs the user's mid-task notes too
		}
	}
	if len(s.steeredHistory) > 20 {
		s.steeredHistory = s.steeredHistory[len(s.steeredHistory)-20:]
	}
}

// saveToolArtifact persists a non-read_file tool result verbatim under
// <sessionDir>/artifacts/ (mode 0700/0600, immutable) before eviction or
// compaction drops it from raw context, returning its absolute path on disk so
// effectful tools never have to be re-executed merely to inspect earlier output.
func (s *Session) saveToolArtifact(toolName, _ string, content string) string {
	if s.sessionID == "" || s.root == "" || strings.TrimSpace(content) == "" {
		return ""
	}
	if existing := compaction.ExtractArtifactPath(content); existing != "" {
		return existing
	}
	dir := filepath.Join(statedir.For(s.root), "sessions", s.sessionID, "artifacts")
	seq := s.nextArtifactSeq(false)
	kind := toolName
	if kind == "" {
		kind = "tool"
	}
	name := fmt.Sprintf("%03d-%s.txt", seq, sanitizeReportKind(kind))
	fullPath, err := writeImmutableSessionFile(dir, name, []byte(content))
	if err != nil {
		return ""
	}
	s.recordSpilledArtifact(fullPath, kind, len(content))
	return fullPath
}

type persistedStructuredToolResult struct {
	ToolName      string       `json:"tool_name"`
	ToolUseID     string       `json:"tool_use_id"`
	IsError       bool         `json:"is_error,omitempty"`
	Content       string       `json:"content,omitempty"`
	ContentBlocks []wire.Block `json:"content_blocks,omitempty"`
}

// saveStructuredToolArtifact preserves both flat text and structured ContentBlocks
// (images, PDFs, multi-part MCP results) as an immutable owner-only snapshot.
func (s *Session) saveStructuredToolArtifact(toolName, toolUseID string, bl wire.Block) string {
	if len(bl.ContentBlocks) == 0 {
		return s.saveToolArtifact(toolName, toolUseID, bl.Content)
	}
	if s.sessionID == "" || s.root == "" {
		return ""
	}
	if existing := compaction.ExtractArtifactPath(bl.Content); existing != "" {
		return existing
	}
	dir := filepath.Join(statedir.For(s.root), "sessions", s.sessionID, "artifacts")
	seq := s.nextArtifactSeq(false)
	kind := toolName
	if kind == "" {
		kind = "tool"
	}
	snap := persistedStructuredToolResult{
		ToolName:      kind,
		ToolUseID:     toolUseID,
		IsError:       bl.IsError,
		Content:       bl.Content,
		ContentBlocks: bl.ContentBlocks,
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return ""
	}
	name := fmt.Sprintf("%03d-%s.blocks.json", seq, sanitizeReportKind(kind))
	fullPath, err := writeImmutableSessionFile(dir, name, data)
	if err != nil {
		return ""
	}
	s.recordSpilledArtifact(fullPath, kind+"-blocks", len(data))
	return fullPath
}

func (s *Session) evictOpts() compaction.EvictOpts {
	return compaction.EvictOpts{
		Pinned:            s.pinnedPredicate(),
		SaveArtifact:      s.saveToolArtifact,
		SaveBlockArtifact: s.saveStructuredToolArtifact,
		PreserveIfUnsaved: true,
	}
}

// persistHeadToolResults saves non-trivial live tool results (both text and
// structured ContentBlocks) inside a message slice that is about to be
// summarized away so their original payloads remain accessible on disk.
func (s *Session) persistHeadToolResults(head []wire.Message) {
	if s.sessionID == "" || s.root == "" {
		return
	}
	calls := map[string]string{}
	for _, m := range head {
		for _, b := range m.Blocks {
			if b.Type == "tool_use" && b.ID != "" {
				calls[b.ID] = b.Name
			}
		}
	}
	for i := range head {
		for j := range head[i].Blocks {
			b := &head[i].Blocks[j]
			if b.Type != "tool_result" || strings.HasPrefix(b.Content, "[offloaded — ") {
				continue
			}
			if len(b.Content) < 256 && len(b.ContentBlocks) == 0 {
				continue
			}
			tName := calls[b.ToolUseID]
			if tName == "read_file" && len(b.ContentBlocks) == 0 {
				continue // plain workspace text read is already on disk
			}
			if compaction.ExtractArtifactPath(b.Content) == "" {
				if p := s.saveStructuredToolArtifact(tName, b.ToolUseID, *b); p != "" {
					if b.Content == "" {
						b.Content = "[saved at " + p + "]"
					} else {
						b.Content += "\n[saved at " + p + "]"
					}
				}
			}
		}
	}
}

// spillToolOutput saves oversized tool output losslessly to <sessionDir>/artifacts/
// (0700/0600, collision-free) and returns an inline head+tail digest with an
// explicit read_file reference. Falls back to plain truncation only when no
// session directory is active or writing fails.
func (s *Session) spillToolOutput(kind, text string, maxInline int) string {
	if len(text) <= maxInline {
		return text
	}
	if s.sessionID == "" || s.root == "" {
		return truncate(text, maxInline)
	}
	dir := filepath.Join(statedir.For(s.root), "sessions", s.sessionID, "artifacts")
	seq := s.nextArtifactSeq(false)
	name := fmt.Sprintf("%03d-%s.txt", seq, sanitizeReportKind(kind))
	fullPath, err := writeImmutableSessionFile(dir, name, []byte(text))
	if err != nil {
		return truncate(text, maxInline)
	}
	s.recordSpilledArtifact(fullPath, kind, len(text))

	headLen := maxInline * 3 / 4
	tailLen := maxInline - headLen
	headPart := cutAtLineBoundary(text, headLen, true)
	tailPart := cutAtLineBoundary(text, tailLen, false)
	omitted := max(len(text)-len(headPart)-len(tailPart), 0)
	return fmt.Sprintf("%s\n…(%s truncated inline — Full output saved to %s; call read_file with start_line/end_line to inspect any section)…\n%s",
		headPart, byteCount(omitted), fullPath, tailPart)
}

func cutAtLineBoundary(s string, budget int, fromStart bool) string {
	if budget <= 0 {
		return ""
	}
	if len(s) <= budget {
		return s
	}
	if fromStart {
		sub := truncate(s, budget)
		sub = strings.TrimSuffix(sub, "\n…(truncated)")
		if i := strings.LastIndexByte(sub, '\n'); i > budget/2 {
			return sub[:i]
		}
		return sub
	}
	start := len(s) - budget
	for start < len(s) && (s[start]&0xC0) == 0x80 {
		start++ // align to UTF-8 rune boundary
	}
	sub := s[start:]
	if i := strings.IndexByte(sub, '\n'); i >= 0 && i < budget/2 {
		return sub[i+1:]
	}
	return sub
}

// ContextProjection describes the estimated/calibrated prompt usage of a pending
// request against the serving model's window and output-token semantics.
type ContextProjection struct {
	Model          string
	Vendor         string
	Window         int // total input (or shared) context window in tokens
	ReservedOutput int // tokens reserved for generation / thinking headroom
	EffectiveLimit int // usable input-token ceiling before hitting 100%
	RawReqTokens   int // uncalibrated heuristic tokens for ComposedForEstimate(req)
	RawMsgTokens   int // uncalibrated heuristic tokens for req.Messages
	ProjectedInput int // calibrated + safety-margined projected input tokens
	UtilizationPct int // ProjectedInput * 100 / EffectiveLimit
	WindowPct      int // ProjectedInput * 100 / Window
}

func (s *Session) resolveTargetWindow(ctx context.Context, p llm.Purpose) (model, vendor string, window int) {
	if p == llm.Compact && s.contextPolicy.CompactorWindow > 0 {
		return "compact-utility", "openai", s.contextPolicy.CompactorWindow
	}
	v := s.servedSnapshot()
	if s.runner != nil {
		model, vendor, window = s.runner.TargetModelWindow(ctx, p)
	}
	if p != llm.Compact && p != llm.Classify && p != llm.Authorize && p != llm.Shrinkwrap {
		if v.ctxWindow > 0 {
			window = v.ctxWindow
		} else if s.pin != "" && s.pinWindow > 0 && (model == "" || model == s.pin) {
			window = s.pinWindow
		}
	}
	if model == "" {
		if s.pin != "" {
			model = s.pin
		} else {
			model = s.model
		}
	}
	if vendor == "" && model != "" {
		vendor = catalog.ModelVendor(model)
	}
	if window <= 0 {
		window = s.ContextWindow()
	}
	return model, vendor, window
}

// computeOutputReserve accounts for provider-specific context-window and
// output-token semantics.
func computeOutputReserve(vendor string, window, requestedMaxTokens int) int {
	if window <= 0 {
		return 0
	}
	reqOut := requestedMaxTokens
	if reqOut <= 0 {
		reqOut = min(8192, window/10)
	}
	// Gemini models declare an independent input limit (e.g. 1M in, 64K out);
	// reserve a modest 4% safety buffer for tokenizer variance and reasoning state.
	if vendor == "gemini" {
		return max(window*4/100, min(reqOut/4, 16384))
	}
	// Shared-window backends (OpenAI, Anthropic, Grok, cheap/vLLM, custom endpoints):
	// reserve generation headroom up to 20% of the window (fitHostedOutputBudget /
	// fitEndpointLimits clamps oversized MaxTokens ceilings down to fit remaining room).
	return min(reqOut, max(window/5, 1024))
}

// ProjectRequestUsage calculates projected context usage from the actual request
// messages, composed system instructions, tool schemas, newly appended tool
// results, steering notes, reasoning/opaque state, reserved generation budget,
// provider calibration, and a token-estimation safety margin.
func (s *Session) ProjectRequestUsage(ctx context.Context, p llm.Purpose, req wire.Request) ContextProjection {
	model, vendor, window := s.resolveTargetWindow(ctx, p)
	composed := provider.ComposedForEstimate(req)
	rawReq := compaction.EstimateRequestTokens(composed)
	rawMsgs := compaction.EstimateTokens(composed.Messages)

	v := s.servedSnapshot()
	ratio := v.tokenRatio
	calibrated := ratio > 0 && v.anchorActual > 0 && v.anchorRaw > 0
	if ratio <= 0 {
		ratio = 1.0
	}
	safety := 1.15
	if calibrated {
		safety = 1.08
	}

	var projected int
	isMainConv := p != llm.Compact && p != llm.Classify && p != llm.Authorize && p != llm.Shrinkwrap
	if isMainConv && calibrated && rawMsgs >= v.anchorMsgRaw {
		delta := rawReq - v.anchorRaw
		if delta >= 0 {
			projected = v.anchorActual + int(float64(delta)*ratio*safety+0.999)
		} else {
			// Same or larger message history with fewer tools (e.g. reflectGate).
			projected = max(v.anchorActual-int(float64(-delta)*ratio), int(float64(rawReq)*ratio))
		}
	} else {
		projected = int(float64(rawReq)*ratio*safety + 0.999)
	}

	reserve := computeOutputReserve(vendor, window, req.MaxTokens)
	limit := max(window-reserve, 1)
	if isMainConv && v.inputBudget > 0 && v.inputBudget < limit {
		limit = v.inputBudget
	}
	if softCap := envInt("MEMCODE_CONTEXT_SOFT_CAP"); softCap > 0 && softCap < limit {
		limit = softCap
	}

	utilPct := 0
	if limit > 0 {
		utilPct = projected * 100 / limit
	}
	winPct := 0
	if window > 0 {
		winPct = projected * 100 / window
	}

	return ContextProjection{
		Model:          model,
		Vendor:         vendor,
		Window:         window,
		ReservedOutput: reserve,
		EffectiveLimit: limit,
		RawReqTokens:   rawReq,
		RawMsgTokens:   rawMsgs,
		ProjectedInput: projected,
		UtilizationPct: utilPct,
		WindowPct:      winPct,
	}
}

func (s *Session) recordResponseCalibration(rawReq, rawMsgs int, resp wire.Response) {
	actual := resp.TotalInput() // InputTokens + CacheReadTokens + CacheWriteTokens (cache-inclusive!)
	if actual <= 0 {
		return
	}
	s.recordServed(func(v *servedState) {
		v.ctxTokens = actual
		v.projectedTokens = actual
		v.anchorActual = actual
		v.anchorRaw = rawReq
		v.anchorMsgRaw = rawMsgs
		if rawReq > 0 {
			observed := float64(actual) / float64(rawReq)
			if observed < 0.85 {
				observed = 0.85
			}
			if observed > 3.2 {
				observed = 3.2
			}
			if v.tokenRatio <= 0 {
				v.tokenRatio = observed
			} else {
				v.tokenRatio = v.tokenRatio*0.4 + observed*0.6
			}
		}
	})
}

func (s *Session) invalidateBudgetAnchor() {
	s.recordServed(func(v *servedState) {
		v.anchorActual = 0
		v.anchorRaw = 0
		v.anchorMsgRaw = 0
	})
}

func (s *Session) refreshLiveProjection(messages []wire.Message) {
	if len(messages) == 0 {
		s.recordServed(func(v *servedState) {
			v.projectedTokens = 0
			v.ctxTokens = 0
			v.anchorActual = 0
			v.anchorRaw = 0
			v.anchorMsgRaw = 0
		})
		return
	}
	rawMsgs := compaction.EstimateTokens(messages)
	s.recordServed(func(v *servedState) {
		ratio := v.tokenRatio
		if ratio <= 0 {
			ratio = 1.0
		}
		if v.anchorActual > 0 && rawMsgs >= v.anchorMsgRaw {
			delta := rawMsgs - v.anchorMsgRaw
			v.projectedTokens = v.anchorActual + int(float64(delta)*ratio*1.08+0.999)
		} else {
			v.projectedTokens = int(float64(rawMsgs)*ratio*1.12 + 0.999)
		}
	})
}

// prepareRequestContext enforces the shared graduated context-budget policy
// across every conversation/agent invocation before dispatching to the provider.
func (s *Session) prepareRequestContext(
	ctx context.Context,
	purpose llm.Purpose,
	req *wire.Request,
	messages *[]wire.Message,
	safeBoundary bool,
) (ContextProjection, error) {
	if messages != nil {
		req.Messages = *messages
	}
	proj := s.ProjectRequestUsage(ctx, purpose, *req)
	if proj.Window <= 0 {
		return proj, nil
	}
	s.recordServed(func(v *servedState) {
		v.projectedTokens = proj.ProjectedInput
	})

	// Explicit opt-out of proactive compaction ("MEMCODE_COMPACT_BUDGET=off"):
	// still enforce the hard physical window gate so doomed >100% calls don't fly.
	if s.compactBudget() == 0 {
		if proj.ProjectedInput > proj.Window {
			return proj, fmt.Errorf("projected prompt (%d tokens) exceeds %s's %d-token window: %w",
				proj.ProjectedInput, proj.Model, proj.Window, wire.ErrContextOverflow)
		}
		return proj, nil
	}

	if messages == nil || len(*messages) == 0 {
		return proj, nil
	}

	pol := s.effectiveContextPolicy()
	reproject := func() {
		s.invalidateBudgetAnchor()
		req.Messages = *messages
		proj = s.ProjectRequestUsage(ctx, purpose, *req)
		s.recordServed(func(v *servedState) {
			v.projectedTokens = proj.ProjectedInput
		})
	}

	// Band 0 (< PrunePct, default <70%): normal operation — keep prefix untouched for cache hits.
	if proj.UtilizationPct < pol.PrunePct {
		return proj, nil
	}

	// Band 1 (70–80%): safely prune redundant/superseded or externally-recoverable tool results.
	// In analytical mode (plan/research), keep gathering raw below RequirePct to preserve the
	// prompt cache unless usage enters the mandatory >=85% zone.
	if !s.planCtl.Analytical() || proj.UtilizationPct >= pol.RequirePct {
		spilled := s.spillLargeInlineBlocks(*messages, 24*1024, false)
		evicted := compaction.EvictStaleToolResultsOpts(*messages, keepToolResults(proj.EffectiveLimit), s.evictOpts())
		if spilled > 0 || evicted > 0 {
			s.printf("%s\n", metaStyle.Render(fmt.Sprintf(
				"  ⊙ pruned %d recoverable tool output(s) at %d%% context", spilled+evicted, proj.UtilizationPct)))
			reproject()
		}
	}

	if proj.UtilizationPct < pol.CompactPct {
		return proj, nil
	}

	// Band 2 (80–85%): proactive compaction at a safe boundary, gated by hysteresis and
	// minimum recovered-context target so adjacent iterations never thrash.
	targetTailTok := max(proj.EffectiveLimit*55/100, 1024)
	if proj.UtilizationPct < pol.RequirePct {
		if safeBoundary && !s.planCtl.Analytical() && s.hysteresisAllowsProactive(*messages, proj, pol) {
			keep := chooseOptimalKeepTurns(*messages, compactKeepRecent, targetTailTok)
			if line, ok := s.compactMessages(ctx, messages, keep, false); ok {
				s.printf("%s\n", metaStyle.Render("  "+line))
				reproject()
			}
		}
		return proj, nil
	}

	// Band 3 (85–90%+) & Band 4 (>90%): REQUIRED compaction before further model requests.
	// Applies across ALL modes (normal, reflection, research, planning, synthesis, subagents,
	// and stall/apply continuations).
	spilled := s.spillLargeInlineBlocks(*messages, 12*1024, false)
	evicted := compaction.EvictStaleToolResultsOpts(*messages, max(keepToolResults(proj.EffectiveLimit)/3, 4), s.evictOpts())
	if spilled > 0 || evicted > 0 {
		reproject()
	}

	if proj.UtilizationPct >= pol.CompactPct && compaction.CountTurns(*messages) > 1 {
		keep := chooseOptimalKeepTurns(*messages, compactKeepRecent, targetTailTok)
		if line, ok := s.compactMessages(ctx, messages, keep, false); ok {
			s.printf("%s\n", metaStyle.Render("  "+line))
			reproject()
		}
	}

	// Single marathon turn (CountTurns <= 1) still >= RequirePct: compact intra-turn
	// completed tool steps in a single pass sized to land under targetTailTok.
	if proj.UtilizationPct >= pol.RequirePct {
		if steps, ok := chooseOptimalIntraSteps(*messages, targetTailTok); ok {
			if line, compacted := s.compactIntraTurnMessages(ctx, messages, steps); compacted {
				s.printf("%s\n", metaStyle.Render("  "+line))
				reproject()
			}
		}
	}

	// Band 4 (> HardCapPct, default >90%): spill oversized individual user/tool blocks to
	// lossless session artifacts on disk so a single giant message or output still fits.
	if proj.UtilizationPct > pol.HardCapPct {
		maxBlockBytes := max(proj.EffectiveLimit/2, 4096) // ~12.5% of token budget inline per block
		if n := s.spillLargeInlineBlocks(*messages, maxBlockBytes, true); n > 0 {
			reproject()
		}
		if n := compaction.EvictStaleToolResultsOpts(*messages, 2, s.evictOpts()); n > 0 {
			reproject()
		}
	}

	// Clamp optimistic MaxTokens ceilings on shared-window models when room is tight.
	if proj.Vendor != "gemini" && req.MaxTokens > 0 && proj.ProjectedInput+req.MaxTokens > proj.Window {
		if room := proj.Window - proj.ProjectedInput; room >= 1024 && room < req.MaxTokens {
			req.MaxTokens = room
			proj = s.ProjectRequestUsage(ctx, purpose, *req)
		}
	}

	// Hard pre-dispatch gate: refuse requests that still cannot physically fit in the window.
	hardTokenCeiling := max(proj.EffectiveLimit, proj.Window*pol.HardCapPct/100)
	if proj.ProjectedInput > proj.Window || proj.ProjectedInput > hardTokenCeiling {
		return proj, fmt.Errorf("projected context (%d tokens, %d%%) exceeds %s's safe budget (%d tokens of %d window): %w",
			proj.ProjectedInput, proj.WindowPct, proj.Model, hardTokenCeiling, proj.Window, wire.ErrContextOverflow)
	}
	return proj, nil
}

// chooseOptimalKeepTurns selects the largest keepRecent (<= maxKeep) whose raw
// kept tail fits within targetTailTokens so compaction succeeds in a single pass.
func chooseOptimalKeepTurns(messages []wire.Message, maxKeep, targetTailTokens int) int {
	turns := compaction.CountTurns(messages)
	if turns <= 1 {
		return 1
	}
	start := min(maxKeep, turns-1)
	for keep := start; keep >= 1; keep-- {
		if _, tail, ok := compaction.Plan(messages, keep); ok {
			if compaction.EstimateTokens(tail) <= targetTailTokens {
				return keep
			}
		}
	}
	return 1
}

func chooseOptimalIntraSteps(messages []wire.Message, targetTailTokens int) (int, bool) {
	for _, steps := range []int{8, 4, 2, 1} {
		if _, tail, ok := compaction.PlanIntraTurn(messages, steps); ok {
			if steps == 1 || compaction.EstimateTokens(tail) <= targetTailTokens {
				return steps, true
			}
		}
	}
	return 0, false
}

// hysteresisAllowsProactive prevents adjacent-iteration compaction thrash in the
// 80–85% band: requires both meaningful growth past the last compaction baseline
// AND a recoverable head large enough (>= MinGainPct) to justify rewriting prefix.
func (s *Session) hysteresisAllowsProactive(messages []wire.Message, proj ContextProjection, pol ContextPolicy) bool {
	if s.lastCompactAfter > 0 {
		minRegrowth := s.lastCompactAfter * (100 + pol.MinGainPct) / 100
		if proj.RawMsgTokens < minRegrowth && proj.ProjectedInput < s.lastCompactProjected*(100+pol.MinGainPct)/100 {
			return false
		}
	}
	targetTail := max(proj.EffectiveLimit*55/100, 1024)
	keep := chooseOptimalKeepTurns(messages, compactKeepRecent, targetTail)
	head, _, ok := compaction.Plan(messages, keep)
	if !ok {
		return false
	}
	headTok := compaction.EstimateTokens(head)
	totalMsgTok := max(compaction.EstimateTokens(messages), 1)
	return headTok*100/totalMsgTok >= pol.MinGainPct
}

// spillLargeInlineBlocks persists oversized inline tool_result payloads (and, when
// includeUserText is true at >90% emergency pressure, oversized raw user pastes)
// to lossless files under <sessionDir>/artifacts/, replacing inline payloads with
// a head+tail preview plus a read_file reference.
func (s *Session) spillLargeInlineBlocks(messages []wire.Message, maxBytes int, includeUserText bool) int {
	if maxBytes < 2048 || s.sessionID == "" || s.root == "" {
		return 0
	}
	spilled := 0
	for mi := range messages {
		for bi := range messages[mi].Blocks {
			b := &messages[mi].Blocks[bi]
			if b.Type == "tool_result" && len(b.Content) > maxBytes && !strings.HasPrefix(b.Content, "[offloaded — ") && compaction.ExtractArtifactPath(b.Content) == "" {
				b.Content = s.spillToolOutput("tool-result", b.Content, maxBytes/2)
				b.ContentBlocks = nil
				spilled++
				continue
			}
			if includeUserText && messages[mi].Role == "user" && b.Type == "text" && len(b.Text) > maxBytes &&
				!strings.HasPrefix(b.Text, compactedMarker) && compaction.ExtractArtifactPath(b.Text) == "" {
				b.Text = s.spillToolOutput("user-input", b.Text, maxBytes/2)
				spilled++
			}
		}
	}
	return spilled
}

// buildBoundedCompactionRequest constructs a single-stage compactor wire.Request
// (with optional rolling summary from prior stages) and iteratively verifies the
// FULL request (composed compact system instructions + transcript + reserved
// output) against the target compactor model's effective context budget.
func (s *Session) buildBoundedCompactionRequest(ctx context.Context, head []wire.Message) wire.Request {
	return s.buildStageCompactionRequest(ctx, "", head)
}

func (s *Session) compactorMaxOutput(ctx context.Context) int {
	_, _, win := s.resolveTargetWindow(ctx, llm.Compact)
	if win <= 0 {
		return compactMaxTokens
	}
	return min(compactMaxTokens, max(win/4, 1024))
}

func (s *Session) buildStageCompactionRequest(ctx context.Context, priorSummary string, stage []wire.Message) wire.Request {
	eff := s.compactorEffort()
	maxOut := s.compactorMaxOutput(ctx)
	budget := s.compactorInputBudget(ctx)
	prefix := ""
	if strings.TrimSpace(priorSummary) != "" {
		prefix = "[Prior checkpoint summary of earlier chronological stages — merge and carry forward all still-relevant facts, constraints, decisions, verification results, and artifact paths]:\n" +
			strings.TrimSpace(priorSummary) + "\n\n[Next chronological transcript segment]:\n"
		budget = max(budget-compaction.EstimateTextTokens(prefix)-128, 256)
	}
	for range 5 {
		transcript := prefix + s.redactor.Redact(compaction.RenderBounded(stage, budget))
		req := wire.Request{
			Mode:      "compact",
			Effort:    eff,
			MaxTokens: maxOut,
			Messages:  []wire.Message{{Role: "user", Blocks: []wire.Block{{Type: "text", Text: transcript}}}},
		}
		proj := s.ProjectRequestUsage(ctx, llm.Compact, req)
		if proj.Window <= 0 || proj.ProjectedInput <= proj.EffectiveLimit {
			return req
		}
		excess := proj.ProjectedInput - proj.EffectiveLimit
		next := budget - excess - max(proj.EffectiveLimit/20, 256)
		if next < 256 {
			budget = 256
			transcript = prefix + s.redactor.Redact(compaction.RenderBounded(stage, budget))
			req.Messages = []wire.Message{{Role: "user", Blocks: []wire.Block{{Type: "text", Text: transcript}}}}
			return req
		}
		budget = next
	}
	transcript := prefix + s.redactor.Redact(compaction.RenderBounded(stage, max(budget, 256)))
	return wire.Request{
		Mode:      "compact",
		Effort:    eff,
		MaxTokens: maxOut,
		Messages:  []wire.Message{{Role: "user", Blocks: []wire.Block{{Type: "text", Text: transcript}}}},
	}
}

func (s *Session) compactorEffort() wire.Effort {
	switch s.effortOverride {
	case wire.EffortOff, wire.EffortLow:
		return wire.EffortLow
	default:
		return wire.EffortMedium
	}
}

func (s *Session) compactorInputBudget(ctx context.Context) int {
	_, _, win := s.resolveTargetWindow(ctx, llm.Compact)
	if win <= 0 {
		return 64_000
	}
	maxOut := min(compactMaxTokens, max(win/4, 1024))
	budget := win*70/100 - maxOut - 1024
	if budget < 2048 {
		budget = max(win/2, 512)
	}
	return budget
}

// operationalStateEnvelope renders the session's authoritative runtime state into
// a compact, deterministic block attached to compacted history so operational
// truth never depends on the summarizer model remembering it.
func (s *Session) operationalStateEnvelope() string {
	var b strings.Builder
	b.WriteString("[AUTHORITATIVE OPERATIONAL STATE — maintained by runtime]:\n")

	// 1. Active logical task
	task := ""
	if s.planCtl != nil {
		t, _ := s.planCtl.Snapshot()
		task = strings.TrimSpace(t)
	}
	if task == "" {
		task = strings.TrimSpace(s.lastUserText)
	}
	if task != "" {
		fmt.Fprintf(&b, "- Active task: %s\n", clip(task, 320))
	}

	// 2. Analytical mode & reasoning effort
	modeName := "chat"
	if s.planCtl != nil {
		if s.planCtl.Researching() {
			modeName = "research"
		} else if s.planCtl.Planning() {
			modeName = "plan"
		} else if s.planCtl.IsApplying() {
			modeName = "plan_apply"
		}
	}
	eff := s.ThinkingEffort()
	if eff == "" {
		eff = "off"
	}
	fmt.Fprintf(&b, "- Execution state: mode=%s · reasoning_effort=%s (session_default=%s)\n",
		modeName, eff, s.EffortOverride())

	// 3. Authorization boundaries
	perm := string(s.effectiveMode())
	if s.chatReadOnly || s.readOnly {
		perm = "read-only"
	}
	authLine := fmt.Sprintf("- Authorization: permission_mode=%s", perm)
	if len(s.denyCommands) > 0 {
		authLine += fmt.Sprintf(" · denied_commands=%s", strings.Join(s.denyCommands, ","))
	}
	b.WriteString(authLine + "\n")

	// 4. Scratchpad path (when analytical)
	if s.planCtl != nil && s.planCtl.Analytical() {
		if sp, err := s.ScratchpadDir(); err == nil && sp != "" {
			fmt.Fprintf(&b, "- Scratchpad directory: %s\n", sp)
		}
	}

	// 5. Structured todos and their lifecycle
	if list := s.todosSnapshot(); len(list) > 0 {
		b.WriteString("- Task checklist (" + list.Summary() + "):\n")
		for i, it := range list {
			line := fmt.Sprintf("  %d. [%s] %s", i+1, it.Status, it.Title)
			if strings.TrimSpace(it.Detail) != "" {
				line += " — " + clip(it.Detail, 120)
			}
			b.WriteString(line + "\n")
		}
	}

	// 6. User steering & constraints
	s.mu.Lock()
	steers := append([]string(nil), s.steeredHistory...)
	arts := append([]spilledArtifact(nil), s.spilledArtifacts...)
	s.mu.Unlock()
	if len(steers) > 0 {
		b.WriteString("- Active user steering / constraints:\n")
		start := max(len(steers)-6, 0)
		for _, st := range steers[start:] {
			fmt.Fprintf(&b, "  • %s\n", clip(st, 220))
		}
	}

	// 7. Completed and outstanding subagent / background jobs
	if subs := s.RunningSubagents(); len(subs) > 0 {
		b.WriteString("- Active in-process subagents:\n")
		for _, sub := range subs {
			fmt.Fprintf(&b, "  • %s (%d tools) — %s\n", sub.Label, sub.Tools, clip(sub.Task, 100))
		}
	}
	if s.root != "" {
		if jlist, err := detachedjobs.List(s.root); err == nil && len(jlist) > 0 {
			b.WriteString("- Subagent / detached jobs:\n")
			start := max(len(jlist)-8, 0)
			for _, j := range jlist[start:] {
				fmt.Fprintf(&b, "  • %s [%s] %s\n", j.ID, j.Status, clip(j.Task, 100))
			}
		}
	}
	if shells := s.RunningShells(); len(shells) > 0 {
		labels := make([]string, 0, len(shells))
		for _, sh := range shells {
			labels = append(labels, fmt.Sprintf("#%d (%s)", sh.ID, clip(sh.Command, 60)))
		}
		fmt.Fprintf(&b, "- Running background shells: %s\n", strings.Join(labels, ", "))
	}
	if mons := s.bgJobs.ListMonitors(); len(mons) > 0 {
		b.WriteString("- Event monitors (already-drained events will NOT re-fire; inspect log via read_file):\n")
		limit := min(len(mons), 8)
		for _, m := range mons[:limit] {
			line := fmt.Sprintf("  • id=%d [%s] %s (events=%d)", m.ID, m.Status, clip(m.Description, 60), m.EventsTotal)
			if m.LogPath != "" {
				line += " · log=" + m.LogPath
			}
			b.WriteString(line + "\n")
		}
	}

	// 8. Saved artifact & report references on disk
	if len(arts) > 0 {
		b.WriteString("- Saved tool/subagent artifacts on disk (use read_file with start_line/end_line — do NOT guess paths):\n")
		start := max(len(arts)-12, 0)
		for _, a := range arts[start:] {
			fmt.Fprintf(&b, "  • %s (%s, %s)\n", a.Path, a.Kind, byteCount(a.Bytes))
		}
	}

	// 9. Pending queued / deferred requests
	var queued []string
	if s.queueSnapshot != nil {
		queued = append(queued, s.queueSnapshot()...)
	}
	queued = append(queued, s.PlanDeferredTitles()...)
	if len(queued) > 0 {
		b.WriteString("- Pending queued requests (will run after this turn — do NOT execute early):\n")
		for _, q := range queued {
			fmt.Fprintf(&b, "  • %s\n", clip(q, 120))
		}
	}

	return strings.TrimRight(b.String(), "\n")
}
