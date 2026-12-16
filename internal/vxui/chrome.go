package vxui

import (
	"fmt"
	"github.com/memcode-ai/memcode/catalog"
	"strconv"
	"strings"
	"time"

	"github.com/memcode-ai/vaxis/ui"

	"github.com/memcode-ai/memcode/internal/agent/runtime"
	"github.com/memcode-ai/memcode/internal/buildinfo"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/provider"
)

var spinFrames = []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")

// statusStripVisible reports whether the live status strip (spinner/clock + todo panel) should
// render. It's hidden while a question or approval card awaits the user: the turn is blocked on
// input, so a running "Thinking…" clock would mislead (it'd look like the model is computing when
// it's just waiting for an answer).
func (s *appState) statusStripVisible() bool {
	return s.pending == nil && s.askReq == nil
}

// modalUp reports whether a decision surface is awaiting the user: an approval card,
// an ask card, or the plan-ready selector. Background report-backs must not inject a
// turn while one is up — it would clobber the selector's pending state or race a card.
func (s *appState) modalUp() bool {
	return s.pending != nil || s.askReq != nil || s.planChoosing
}

// statusRow is the top line of the live region: a spinner + per-turn clock/tokens while busy,
// otherwise an idle marker (with a queued-count badge when input is waiting).
func (s *appState) statusRow() ui.Widget {
	if s.busy() {
		// Parked on a provider usage limit: no inference is running, so no
		// spinner and no Thinking clock — just when it resumes and how to stop.
		if sus, ok := s.w.sess.Suspended(); ok {
			return ui.RichText{Spans: []ui.TextSpan{
				{Text: "◌ Waiting for usage limit reset · resumes " + provider.FormatReset(sus.Until, time.Local, time.Now()) + " ", Style: s.sty.muted},
				{Text: "(esc to cancel)", Style: s.sty.dim},
			}}
		}
		frame := string(spinFrames[s.spin%len(spinFrames)])
		if s.busyOwner == runtime.OwnerAsync && s.asyncLabel != "" {
			// Not model work: name it, and leave out tokens and effort.
			return ui.RichText{Spans: []ui.TextSpan{
				{Text: frame + " " + s.asyncLabel + "… ", Style: s.sty.brand},
				{Text: fmt.Sprintf("(%s · esc to cancel)", s.turnElapsed().Round(time.Second)), Style: s.sty.muted},
			}}
		}
		meta := fmt.Sprintf("(%s", s.turnElapsed().Round(time.Second)) // LLM time, NOT time spent waiting on a HITL card
		// Per-turn tokens: the delta since this turn began (the footer carries the session total).
		if in, out := s.w.sess.Tokens(); in-s.turnIn0 > 0 || out-s.turnOut0 > 0 {
			meta += fmt.Sprintf(" · ↑%s ↓%s", fmtTokens(in-s.turnIn0), fmtTokens(out-s.turnOut0))
		}
		// Surface the reasoning depth the SERVING model is ACTUALLY using (honest + lane-aware):
		// GLM reasons at high/max, an Anthropic model shows its effort tier, a non-reasoning model
		// shows nothing — instead of the old always-"effort: off" that lied on the cheap lane.
		if lbl := s.w.sess.ReasoningDisplay(); lbl != "" {
			meta += " · " + lbl
		}
		meta += " · esc to interrupt)"
		label := "Thinking…"
		compacting := false
		if cs := s.w.sess.CompactionState(); cs.Phase == runtime.CompactionRunning {
			compacting = true
			if cs.TotalStages > 1 {
				label = fmt.Sprintf("Compacting context (%d/%d)…", cs.Stage, cs.TotalStages)
			} else {
				label = "Compacting context…"
			}
		} else if s.turnResearch || s.w.sess.Researching() {
			label = "Researching…"
		} else if s.w.sess.Planning() {
			label = "Planning…"
		}
		if s.w.sess.StreamIdle() >= 2*time.Minute {
			switch {
			case compacting:
				label = "Still compacting context…"
			case label == "Researching…":
				label = "Still researching…"
			case label == "Planning…":
				label = "Still planning…"
			default:
				label = "Still thinking…"
			}
		}
		return ui.RichText{Spans: []ui.TextSpan{
			{Text: frame + " " + label + " ", Style: s.sty.brand},
			{Text: meta, Style: s.sty.muted},
		}}
	}
	spans := []ui.TextSpan{{Text: "○ idle", Style: s.sty.dim}}
	// Background provider work (Bedrock sign-in, discovery, pricing) is
	// transient activity: it lives here, in the one activity row, and never in
	// the footer. It does not make the session busy, so input stays free.
	if bl, bad := provider.BedrockStatusLine(); bl != "" {
		if bad {
			spans = []ui.TextSpan{{Text: "⚠ " + bl, Style: s.sty.warn}}
		} else {
			spans = []ui.TextSpan{{Text: string(spinFrames[s.spin%len(spinFrames)]) + " " + bl + "…", Style: s.sty.info}}
		}
	}
	queuedCount := len(s.queued)
	if s.w != nil && s.w.sess != nil {
		queuedCount += len(s.w.sess.PlanDeferredTitles())
	}
	if queuedCount > 0 {
		spans = append(spans, ui.TextSpan{Text: fmt.Sprintf("  · %d queued", queuedCount), Style: s.sty.muted})
	}
	// Running background shells surface in the FOOTER only ("N shells") — one
	// quiet cockpit segment, not a status-row banner. /jobs has the detail.
	return ui.RichText{Spans: spans}
}

// reasoningRow is the latest thought or equation from the model's streamed reasoning
// summary, rendered through the shared Markdown/LaTeX pipeline. nil when idle or when
// the serving vendor streams no summary.
func (s *appState) reasoningRow() ui.Widget {
	if !s.busy() || (s.busyOwner == runtime.OwnerAsync && s.asyncLabel != "") {
		return nil
	}
	line := formatReasoningSnippet(s.w.sess.ReasoningTail(), s.width)
	if line == "" {
		return nil
	}
	if strings.IndexByte(line, '\n') >= 0 {
		line = strings.ReplaceAll(line, "\n", "\n    ")
	}
	// Wrapped in full, never clipped to one row. Keep uniform muted/dim foreground
	// color across all spans (never switching inline `code` or headings to bright
	// accent colors), while preserving bold, italic, underline, and strikethrough.
	parsed := parseANSISpans(line)
	spans := make([]ui.TextSpan, 0, len(parsed)+1)
	spans = append(spans, ui.TextSpan{Text: "  ↳ ", Style: s.sty.muted})
	for _, sp := range parsed {
		sp.Style.Foreground = s.sty.dim.Foreground
		sp.Style.Background = s.sty.dim.Background
		if sp.Style.UnderlineStyle != 0 {
			sp.Style.UnderlineColor = s.sty.dim.Foreground
		}
		spans = append(spans, sp)
	}
	return ui.RichText{Spans: spans, SoftWrap: true}
}

// subagentRows shows each running sub-agent live (Explore scouts, workers):
// label, elapsed time and tools used, with its question under it. Without
// these a long-running scout was invisible until it finished.
func (s *appState) subagentRows() []ui.Widget {
	if !s.busy() {
		return nil
	}
	subs := s.w.sess.RunningSubagents()
	if len(subs) == 0 {
		return nil
	}
	glyph := string(spinFrames[s.spin%len(spinFrames)])
	rows := make([]ui.Widget, 0, 2*len(subs))
	for _, a := range subs {
		detail := " · " + elapsedShort(a.Elapsed)
		if a.Tools > 0 {
			detail += fmt.Sprintf(" · %d tool%s", a.Tools, pluralS(a.Tools))
		}
		rows = append(rows, ui.RichText{Spans: []ui.TextSpan{
			{Text: "  " + glyph + " ", Style: s.sty.brand},
			{Text: a.Label, Style: s.sty.emph},
			{Text: detail, Style: s.sty.muted},
		}})
		if t := strings.Join(strings.Fields(a.Task), " "); t != "" {
			rows = append(rows, ui.RichText{Spans: []ui.TextSpan{
				{Text: "    ", Style: s.sty.dim},
				{Text: t, Style: s.sty.dim},
			}, SoftWrap: true, MaxLines: 2})
		}
	}
	return rows
}

// queuedRows lists runtime-scheduled requests waiting behind the active work (scheduler
// queue during a turn, and plan-deferred requests parked until a plan exits), derived
// directly from runtime state — never duplicated into the model's task checklist.
func (s *appState) queuedRows() []ui.Widget {
	var deferred []string
	if s.w != nil && s.w.sess != nil {
		deferred = s.w.sess.PlanDeferredTitles()
	}
	showSteers := s.busy() && len(s.pendingSteers) > 0
	showQueued := s.busy() && len(s.queued) > 0
	if !showSteers && !showQueued && len(deferred) == 0 {
		return nil
	}
	max := s.width - 6
	if max < 20 {
		max = 20
	}
	clipLine := func(q string) string {
		line := []rune(strings.Join(strings.Fields(q), " "))
		if len(line) > max {
			line = append(line[:max-1], '…')
		}
		return string(line)
	}
	var rows []ui.Widget
	if showSteers {
		for _, st := range s.pendingSteers {
			rows = append(rows, ui.RichText{Spans: []ui.TextSpan{
				{Text: "  ↳ ", Style: s.sty.muted},
				{Text: clipLine(st), Style: s.sty.dim},
			}})
		}
		rows = append(rows, s.hintRow("    steering at next safe boundary"))
	}
	if showQueued {
		for _, q := range s.queued {
			rows = append(rows, ui.RichText{Spans: []ui.TextSpan{
				{Text: "  ↳ ", Style: s.sty.muted},
				{Text: clipLine(q), Style: s.sty.dim},
			}})
		}
		rows = append(rows, s.hintRow("    queued (`>`) · ctrl+enter to send now"))
	}
	if len(deferred) > 0 {
		for _, d := range deferred {
			rows = append(rows, ui.RichText{Spans: []ui.TextSpan{
				{Text: "  ↳ ", Style: s.sty.muted},
				{Text: clipLine(d), Style: s.sty.dim},
			}})
		}
		rows = append(rows, s.hintRow("    queued to run after the plan"))
	}
	return append(rows, ui.SizedBox{Height: 1})
}

// composerRow draws the input line with a self-rendered block cursor (no hardware cursor).
func (s *appState) composerRow() ui.Widget {
	spans := []ui.TextSpan{{Text: composerPrompt, Style: s.sty.brand}}
	runes := []rune(s.composer)
	cur := s.cursor
	if cur < 0 {
		cur = 0
	}
	if cur > len(runes) {
		cur = len(runes)
	}
	cursorCh, after := " ", ""
	if cur < len(runes) {
		if runes[cur] == '\n' {
			// Cursor on a line break: draw a reverse-video space and keep the newline
			// in the trailing text, so the row still breaks AFTER the block cursor.
			cursorCh, after = " ", string(runes[cur:])
		} else {
			cursorCh = string(runes[cur])
			after = string(runes[cur+1:])
		}
	}
	// Always draw a block cursor (reverse video) — there is no hardware cursor (see HandleEvent).
	spans = append(spans,
		ui.TextSpan{Text: string(runes[:cur]), Style: s.sty.emph},
		ui.TextSpan{Text: cursorCh, Style: ui.Style{Attribute: ui.AttrReverse}},
		ui.TextSpan{Text: after, Style: s.sty.emph},
	)
	if len(runes) == 0 {
		spans = append(spans, ui.TextSpan{Text: composerPlaceholder, Style: s.sty.muted})
	}
	// SoftWrap so a long line wraps (and reflows on resize) instead of being stuck on
	// one row; the layout also breaks on embedded "\n", so multi-line input (Shift+Enter)
	// renders across rows with the block cursor placed correctly by the layout engine.
	return ui.RichText{Spans: spans, SoftWrap: true}
}

// footerRow is the bottom cockpit: build · branch · git stat · session tokens · provider · model · mode.
func (s *appState) footerRow() ui.Widget {
	model := s.w.sess.DisplayModel()
	if model == "" {
		model = s.w.sess.Model()
	}
	spans := []ui.TextSpan{{Text: "memcode", Style: s.sty.brand}}
	sep := ui.TextSpan{Text: " · ", Style: s.sty.muted}
	add := func(text string, st ui.Style) {
		if text == "" {
			return
		}
		spans = append(spans, sep, ui.TextSpan{Text: text, Style: st})
	}
	add(buildinfo.Compact(), s.sty.muted)
	add(s.branch, s.sty.muted)
	add(gitStatText(s.gstat), s.sty.muted)
	if in, out := s.w.sess.Tokens(); in > 0 || out > 0 {
		add(fmt.Sprintf("↑%s ↓%s", fmtTokens(in), fmtTokens(out)), s.sty.muted)
		// Cache-hit pulse: glyph + % of prompt tokens served from cache. Conditional (only when
		// caching is actually happening) and muted, so it's a quiet signal, not a fixture.
		if uncachedIn, _, cr, cw, _ := s.w.sess.Spend(); cr > 0 {
			add(fmt.Sprintf("%s %.1f%%", cacheGlyph, cacheHitRate(uncachedIn, cr, cw)), s.sty.muted)
		}
	}
	// Context-window fill of the latest MAIN call. Hidden until the first main call
	// reports (and while the serving window is unknown), muted like the other
	// instruments; warns at ≥80%. Deliberately unclamped — >100% is overflow about to
	// happen, the honest reading. Precision lives in /debug (context N/N), not here.
	if ct, win := s.w.sess.ContextTokens(), s.w.sess.ContextWindow(); ct > 0 && win > 0 {
		pct := ctxPercent(ct, win)
		st := s.sty.muted
		if pct >= 85 {
			st = s.sty.danger
		} else if pct >= 70 {
			st = s.sty.warn
		}
		add(fmt.Sprintf("ctx %d%%", pct), st)
	}
	// The model's real name. The provider word only appears when it adds
	// something: a subscription or exported key, or a custom endpoint, never a
	// plain repeat of the vendor the name already implies.
	// Lowercase like every other footer segment: "gemini 4 carbon".
	modelText := strings.ToLower(provider.DisplayName(model))
	if pl := s.w.sess.ProviderLabel(); pl != "" {
		if cm, ok := catalog.LookupModel(model); !ok || pl != cm.Vendor {
			modelText = pl + " · " + modelText
		}
	}
	add(modelText, s.sty.muted)
	if lbl := s.w.sess.ReasoningDisplay(); lbl != "" {
		add(lbl, s.sty.muted)
	}
	// The last turn served on the user's OWN provider key (zero credit debit).
	// Strictly per-turn: the session clears the flag on every non-BYOK response.
	if s.w.sess.ServedByok() {
		add("byok", s.sty.muted)
	}
	// Live dispatched sub-agent count (from /dispatch or the dispatch tool). Gated on
	// >0 so idle stays clean — like the cache % and token segments. Distinct from the
	// /jobs shell count (these are detached agent processes, not in-session shells).
	if n := s.agents; n > 0 {
		add(fmt.Sprintf("%d agent%s", n, pluralS(n)), s.sty.info)
	}
	// Live in-session background shells (bash background:true, `$ cmd &`, promoted
	// foreground commands). Same gating as agents: idle stays clean. The segment
	// carries a live spinner (animated by the shell ticker even while idle) so a
	// running shell reads as WORKING, not as a stale count.
	if sh := s.w.sess.RunningShells(); len(sh) > 0 {
		frame := string(spinFrames[s.spin%len(spinFrames)])
		add(fmt.Sprintf("%s %d shell%s", frame, len(sh), pluralS(len(sh))), s.sty.info)
	}
	// Live in-session event monitors — distinct from background shells so the user
	// sees active watches separately in the footer.
	if mons := s.w.sess.RunningMonitors(); len(mons) > 0 {
		frame := string(spinFrames[s.spin%len(spinFrames)])
		add(fmt.Sprintf("%s %d monitor%s", frame, len(mons), pluralS(len(mons))), s.sty.info)
	}
	// Website builds the session is watching: the same live spinner, with the
	// site and how long it has been building (or a count when several are).
	if b := s.w.sess.RunningSiteBuilds(); len(b) > 0 {
		frame := string(spinFrames[s.spin%len(spinFrames)])
		label := fmt.Sprintf("%s building %s %s", frame, b[0].Slug, elapsedShort(time.Since(b[0].Started)))
		if len(b) > 1 {
			label = fmt.Sprintf("%s %d site builds", frame, len(b))
		}
		add(label, s.sty.info)
	}
	// Minimal sleep-prevention indicator: shown only while an OS idle-sleep
	// assertion is actively held (never when idle, disabled, unsupported, on
	// battery in AC-only mode, or waiting solely on user input).
	if s.w.sess.SleepInhibited() {
		add("awake", s.sty.muted)
	}
	// Plan mode is a distinct state from the permission mode (auto/allow-all/ask) — and so is
	// the ambient Read Only stop — and both override the segment when active (modeLabel wins
	// in that order), otherwise the footer reads "auto" while you're actually planning/read-only.
	mode := s.modeLabel()
	add(mode, s.sty.modeStyle(mode))
	return ui.RichText{Spans: spans}
}

// cacheGlyph marks cached tokens — "latent/cached" (U+25CC). Cache is the ONLY footer/status
// metric that carries a glyph (↑↓ stay glyphless). If a target font tofu-boxes it, swap to "~".
const cacheGlyph = "◌"

// pluralS returns "s" when n != 1, "" otherwise — for compact pluralization in the footer.
func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// cacheHitRate is the percent of total prompt tokens served from cache:
// read/(input+read+write), delegating to llm.CacheUtilization.
// 0 when nothing's been cached — callers gate the display on read>0.
func cacheHitRate(input, read, write int) float64 {
	return llm.CacheUtilization(input, read, write)
}

// ctxPercent is the context-window fill percent — tokens*100/window, div-by-zero-safe.
// Unclamped: >100 means the next call will overflow, which is exactly when to say so.
func ctxPercent(tokens, window int) int {
	if window <= 0 {
		return 0
	}
	return tokens * 100 / window
}

// fmtTokens renders a token count compactly (1234 → "1.2k", 1_200_000 → "1.2M").
func fmtTokens(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return strconv.Itoa(n)
}

// gitStatText renders the working-tree cockpit instrument: "clean", or
// "git N✎ +A/-R staged N✎ +A/-R" — matching the old TUI's gitStatBadge text.
func gitStatText(g runtime.GitStat) string {
	if g.Clean() {
		return "clean"
	}
	var parts []string
	if g.Files > 0 {
		parts = append(parts, fmt.Sprintf("git %d✎ +%s/-%s", g.Files, fmtTokens(g.Added), fmtTokens(g.Removed)))
	}
	if g.StagedFiles > 0 {
		parts = append(parts, fmt.Sprintf("staged %d✎ +%s/-%s", g.StagedFiles, fmtTokens(g.StagedAdded), fmtTokens(g.StagedRemoved)))
	}
	return strings.Join(parts, " ")
}
