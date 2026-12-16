package vxui

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/memcode-ai/vaxis"
	"github.com/memcode-ai/vaxis/ui"

	"github.com/memcode-ai/memcode/catalog"
	"github.com/memcode-ai/memcode/internal/agent/runtime"
	"github.com/memcode-ai/memcode/internal/config"
	"github.com/memcode-ai/memcode/internal/provider"
)

// modelEntry is one row of the /model picker: a concrete pinnable
// model, or (endpoint mode) the free-text entry row.
type modelEntry struct {
	label    string // the model label/id (the pin value)
	name     string // friendly display name ("Sonnet 5"); falls back to label
	desc     string // one-line description ("1M context · Efficient for routine tasks")
	group    string // model family/provider group ("Claude", "OpenAI", "Gemini", …)
	window   int
	byok     bool // served by a vendor the user brought their own API key for
	freeText bool // the "type a model id" row (endpoint mode's fallback entry)

	// provider is the EXECUTION provider shown for the row (who runs and bills
	// the request: Anthropic, OpenAI, Bedrock, …), distinct from group, the
	// model's manufacturer. srcs lists every connected source serving the
	// model (comma-joined; comparable) and src is the one the row is bound to:
	// the preferred source until the user cycles it with Tab.
	provider string
	srcs     string
	src      string
}

// Selector purposes: what a selection in the ONE model selector means. Rows are
// models, never credential sources: selecting one resolves the preferred
// source internally (subscription, then own key, then gateway) and makes an
// execution binding whose scope differs by purpose — the session's own, or
// one advisor question / plan review.
const (
	pickSession     = ""
	pickAdvisor     = "advisor"
	pickPlanAdvisor = "plan-advisor"
	pickReview      = "review"
)

// modelSlash handles /model. No arg opens the selector; /model <model>
// selects directly on the preferred source; /model <model> <source> is the
// advanced override that names the credential source explicitly.
func (s *appState) modelSlash(args string) {
	fields := strings.Fields(args)
	switch {
	case len(fields) == 0:
		s.openModelSelector(pickSession)
	case len(fields) > 2:
		s.sysln("usage: /model [model [source]]")
	default:
		source := ""
		if len(fields) == 2 {
			source = fields[1]
		}
		model := fields[0]
		if _, onEndpoint := s.w.sess.Endpoint(); !onEndpoint {
			model = strings.ToLower(model) // hosted labels; endpoint ids are case-significant
		}
		s.selectSessionModel(model, source, "", 0)
	}
}

// openModelSelector opens the shared selector for purpose at once from the
// cached model list (the boot fetch fills it; the embedded catalog stands in
// before that), then refreshes behind the open selector. Each model appears
// once.
func (s *appState) openModelSelector(purpose string) {
	cur := s.w.sess.Pin()
	s.SetState(func() { s.modelPickPurpose = purpose })
	if ep, ok := s.w.sess.Endpoint(); ok {
		s.openEndpointSelector(ep, cur, purpose)
		return
	}
	s.openModelPicker(s.selectorEntries(provider.CachedPins(), purpose), cur)
	go func() {
		ctx, cancel := context.WithTimeout(s.w.ctx, 10*time.Second)
		defer cancel()
		fresh := sortModelEntries(s.selectorEntries(provider.AvailablePins(ctx), purpose))
		s.rt.Dispatch(func() {
			if !s.modelPicking || s.modelTyping || s.modelPickPurpose != purpose || sameEntries(fresh, s.modelEntries) {
				return
			}
			s.SetState(func() { s.replaceModelEntries(fresh) })
		})
	}()
}

// selectorEntries builds the model list: one row per pinnable model that some
// connected source can serve. Which source serves it is resolved on selection,
// not shown here. Signed out, the session selector still lists every model
// (pin only — the binding is made after sign-in), as it does on a provider
// without bindings; an advisor or review needs a source now, so unservable
// models are omitted for them.
func (s *appState) selectorEntries(pins []provider.PinnableModel, purpose string) []modelEntry {
	connected, bindable := s.w.sess.Connected(), s.w.sess.CanBind()
	entries := make([]modelEntry, 0, len(pins))
	for _, p := range pins {
		name := p.Name
		if name == "" {
			name = p.Label
		}
		e := modelEntry{label: p.Label, name: name, desc: p.Desc, group: p.Group, window: p.Window, byok: p.Byok}
		srcs := s.w.sess.ServingSources(p.Label)
		if len(srcs) == 0 && (purpose != pickSession || (connected && bindable)) {
			continue
		}
		if len(srcs) > 0 {
			e.srcs, e.src = strings.Join(srcs, ","), srcs[0]
			e.provider = provider.ProviderLabel(srcs[0])
		}
		entries = append(entries, e)
	}
	return sortModelEntries(entries)
}

func entryFamily(e modelEntry) string {
	if e.group != "" {
		return e.group
	}
	if m, ok := catalog.LookupModel(e.label); ok {
		if m.Group != "" {
			return m.Group
		}
		if m.Vendor != "" {
			return m.Vendor
		}
	}
	return ""
}

// sortModelEntries groups models by their provider/family (preserving first-seen
// family order) and orders models within each family from cheapest to most
// expensive (primary: uncached input price, secondary: output price), with
// unknown-pricing models placed at the bottom (and any endpoint freeText row last).
func sortModelEntries(entries []modelEntry) []modelEntry {
	out := append([]modelEntry(nil), entries...)
	familyRank := make(map[string]int, len(out))
	for _, e := range out {
		if e.freeText || e.label == "" {
			continue
		}
		if _, ok := catalog.LookupModelPricing(e.label); !ok {
			continue
		}
		fam := entryFamily(e)
		if _, seen := familyRank[fam]; !seen {
			familyRank[fam] = len(familyRank)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.freeText != b.freeText {
			return !a.freeText
		}
		if (a.label == "") != (b.label == "") {
			return a.label == ""
		}
		pa, oka := catalog.LookupModelPricing(a.label)
		pb, okb := catalog.LookupModelPricing(b.label)
		if oka != okb {
			return oka // known pricing before unknown pricing
		}
		if !oka {
			return false
		}
		fa, fb := entryFamily(a), entryFamily(b)
		if fa != fb {
			return familyRank[fa] < familyRank[fb]
		}
		if pa.Input != pb.Input {
			return pa.Input < pb.Input
		}
		if pa.Output != pb.Output {
			return pa.Output < pb.Output
		}
		return pa.CacheRead < pb.CacheRead
	})
	return out
}

func sameEntries(a, b []modelEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// openEndpointSelector is the selector against a custom endpoint: its model
// list (the config-curated allowlist when set, else GET {base}/models), plus
// the free-text row for endpoints that list nothing.
func (s *appState) openEndpointSelector(ep provider.Endpoint, cur, purpose string) {
	s.runAsyncAs("loading models", func(ctx context.Context) string {
		ids := ep.Models // the user's curated list is authoritative when present
		if len(ids) == 0 {
			ids = provider.EndpointModels(ctx, ep)
		}
		entries := make([]modelEntry, 0, len(ids)+1)
		for _, id := range ids {
			// Window as declared for the endpoint, else from the embedded
			// catalog when the id is known, blank otherwise — never a made-up
			// number for a local model.
			entries = append(entries, modelEntry{label: id, name: id, window: ep.LimitsFor(id).ContextWindow})
		}
		entries = append(entries, modelEntry{freeText: true})
		s.openModelPicker(entries, cur)
		return ""
	})
}

// openModelPicker opens the modal over the given rows on the UI thread,
// sorting models by price and preselecting the current choice.
func (s *appState) openModelPicker(entries []modelEntry, cur string) {
	sorted := sortModelEntries(entries)
	s.rt.Dispatch(func() {
		s.SetState(func() {
			s.modelEntries = sorted
			s.modelOrig = cur
			s.modelSel = 0
			s.modelTyping = false
			s.modelInput = nil
			s.modelFilter, s.modelTop = "", 0
			s.modelPicking = true
			if i := s.visibleIndexOf(cur); i >= 0 {
				s.modelSel = i
			}
			s.clampModelTop(len(s.visibleModels()))
		})
	})
}

// resolveEndpointModel is the endpoint-mode boot resolver: when no model is
// configured anywhere (no remembered choice, no MEMCODE_ENDPOINT_MODEL, no
// curated list), ask the endpoint what it serves and adopt the first listed
// model, persisting it as the endpoint's last-model so the next launch skips
// the fetch. Quiet no-op when a model is already set; a listing-less endpoint
// gets a one-line nudge to /model instead of a doomed first turn.
func (s *appState) resolveEndpointModel() {
	ep, ok := s.w.sess.Endpoint()
	if !ok || s.w.sess.Pin() != "" {
		return
	}
	fctx, cancel := context.WithTimeout(s.w.ctx, 5*time.Second)
	defer cancel()
	ids := provider.EndpointModels(fctx, ep)
	if len(ids) == 0 {
		s.rt.Dispatch(func() {
			s.sysln("○ endpoint " + ep.Name + " listed no models — name one with /model <id> (or set " + provider.EnvEndpointModel + ")")
		})
		return
	}
	model := ids[0]
	s.rt.Dispatch(func() {
		// Re-check on the UI thread: a /model typed during the fetch wins.
		if s.w.sess.Pin() != "" {
			return
		}
		s.selectSessionModel(model, provider.SourceEndpoint, "", ep.LimitsFor(model).ContextWindow)
	})
}

// selectSessionModel applies a session model selection — from the selector or
// typed — as the session's execution binding (model + source), and persists
// it so the next session restores exactly that. Signed out (nothing can bind
// yet), the model is remembered and binds after /login. window/display come
// from a selector row; typed args pass 0/"".
func (s *appState) selectSessionModel(model, source, display string, window int) {
	if model == "" || model == "auto" || model == "automatic" {
		// Automatic is gone. Say so plainly rather than silently doing nothing,
		// because muscle memory and old docs will keep sending people here.
		s.sysln("Automatic routing was removed — /model picks one model for the session")
		return
	}
	ep, onEndpoint := s.w.sess.Endpoint()
	err := s.w.sess.SelectExecutionBinding(model, source)
	switch {
	case err == nil:
	case (errors.Is(err, provider.ErrNotLoggedIn) || errors.Is(err, runtime.ErrCannotBind)) && source == "" && !onEndpoint,
		errors.Is(err, runtime.ErrCannotBind) && onEndpoint:
		s.w.sess.SetPin(model, window) // binds once a source is connected
	default:
		s.sysln("model selection failed: " + err.Error())
		return
	}
	b, bound := s.w.sess.ExecutionBinding()
	if bound && window <= 0 {
		window = b.Capabilities.ContextWindow
	}
	s.persistModel(func(cfg *config.Config) {
		cfg.ExecutionBinding = nil
		if bound {
			cfg.ExecutionBinding = &b
		}
		if onEndpoint {
			// Endpoint ids never touch the hosted pinned_model — the two
			// namespaces must not mix.
			cfg.RememberEndpointModel(ep, model)
		} else {
			cfg.PinnedModel, cfg.PinnedWindow = model, window
		}
	})
	if !onEndpoint {
		// The user level seeds the next NEW repo — "I use Opus" shouldn't
		// have to be re-said per checkout.
		config.SaveUserPin(model, window)
	}
	label := display
	if label == "" {
		label = model
	}
	msg := "model → " + label
	if w := fmtWindow(window); w != "" {
		msg += " · " + w + " context"
	}
	if bound {
		msg += " · " + b.Source
	} else {
		msg += " · binds after sign-in"
	}
	s.sysln(msg)
}

// fmtWindow renders a context window compactly for the picker column: 1M, 500K.
// "" for unknown (the Automatic row).
func fmtWindow(w int) string {
	switch {
	case w >= 1_000_000:
		return fmt.Sprintf("%dM", w/1_000_000)
	case w > 0:
		return fmt.Sprintf("%dK", w/1_000)
	}
	return ""
}

// persistModel applies a mutation to the on-disk config so /model choices survive
// across sessions. Serialized through updateConfig — resolveEndpointModel calls
// this off the UI thread.
func (s *appState) persistModel(mut func(*config.Config)) {
	s.updateConfig(mut)
}

// handleModelKey handles the model picker's keyboard: ↑↓ move, Enter apply +
// close, Esc cancel. Selecting the free-text row (endpoint mode) opens an
// inline id-entry stage (the apikeys entry idiom — the composer is never
// borrowed by a modal): type + Backspace edit, Enter applies, Esc returns to
// the list.
func (s *appState) handleModelKey(key vaxis.Key) ui.EventResult {
	n := len(s.modelEntries)
	if s.modelTyping {
		switch key.String() {
		case "Enter":
			id := strings.TrimSpace(string(s.modelInput))
			s.SetState(func() {
				s.modelTyping = false
				s.modelInput = nil
				s.modelPicking = id == "" // empty submit stays in the picker
			})
			if id != "" {
				s.applyPickedModel(modelEntry{label: id, name: id, window: provider.CatalogWindow(id)})
			}
			return ui.EventHandled
		case "Escape":
			s.SetState(func() {
				s.modelTyping = false
				s.modelInput = nil
			})
			return ui.EventHandled
		case "Backspace", "BackSpace": // vaxis names it with a capital S; accept both
			s.SetState(func() {
				if n := len(s.modelInput); n > 0 {
					s.modelInput = s.modelInput[:n-1]
				}
			})
			return ui.EventHandled
		}
		if key.Text != "" && key.Modifiers&(vaxis.ModCtrl|vaxis.ModAlt) == 0 {
			s.SetState(func() { s.modelInput = append(s.modelInput, []rune(key.Text)...) })
		}
		return ui.EventHandled // modal: swallow everything else
	}
	vis := s.visibleModels()
	n = len(vis)
	page := s.modelListRows()
	move := func(to int) ui.EventResult {
		if n == 0 {
			return ui.EventHandled
		}
		to = max(0, min(n-1, to))
		s.SetState(func() { s.modelSel = to; s.clampModelTop(n) })
		return ui.EventHandled
	}
	switch key.String() {
	case "Up":
		return move(s.modelSel - 1)
	case "Down":
		return move(s.modelSel + 1)
	case "Page_Up":
		return move(s.modelSel - page)
	case "Page_Down":
		return move(s.modelSel + page)
	case "Home":
		return move(0)
	case "End":
		return move(n - 1)
	case "Tab":
		// Cycle the highlighted model through the providers that serve it.
		if n > 0 {
			idx := vis[min(s.modelSel, n-1)]
			e := s.modelEntries[idx]
			if parts := strings.Split(e.srcs, ","); len(parts) > 1 {
				next := parts[0]
				for i, p := range parts {
					if p == e.src {
						next = parts[(i+1)%len(parts)]
					}
				}
				s.SetState(func() {
					es := append([]modelEntry(nil), s.modelEntries...)
					es[idx].src, es[idx].provider = next, provider.ProviderLabel(next)
					s.modelEntries = es
				})
			}
		}
		return ui.EventHandled
	case "Backspace", "BackSpace":
		if s.modelFilter != "" {
			s.SetState(func() {
				r := []rune(s.modelFilter)
				s.modelFilter = string(r[:len(r)-1])
				s.modelSel, s.modelTop = 0, 0
			})
		}
		return ui.EventHandled
	case "Enter":
		if n > 0 {
			e := s.modelEntries[vis[min(s.modelSel, n-1)]]
			if e.freeText {
				s.SetState(func() {
					s.modelTyping = true
					s.modelInput = nil
				})
				return ui.EventHandled
			}
			s.SetState(func() { s.modelPicking = false; s.modelFilter, s.modelTop = "", 0 })
			s.applyPickedModel(e)
		}
		return ui.EventHandled
	case "Escape":
		// A search is cleared first; a second Escape cancels. Cancelling
		// selects nothing and changes nothing, for any purpose.
		if s.modelFilter != "" {
			s.SetState(func() { s.modelFilter, s.modelSel, s.modelTop = "", 0, 0 })
			return ui.EventHandled
		}
		s.SetState(func() { s.modelPicking = false; s.modelPickPurpose = ""; s.modelTop = 0 })
		return ui.EventHandled
	}
	// Anything printable searches model names, providers and makers.
	if key.Text != "" && key.Modifiers&(vaxis.ModCtrl|vaxis.ModAlt) == 0 {
		s.SetState(func() { s.modelFilter += key.Text; s.modelSel, s.modelTop = 0, 0 })
		return ui.EventHandled
	}
	return ui.EventIgnored
}

// applyPickedModel applies a selector row for the purpose it was opened for.
// The purpose is consumed either way so a later /model never inherits it.
func (s *appState) applyPickedModel(e modelEntry) {
	purpose := s.modelPickPurpose
	s.SetState(func() { s.modelPickPurpose = "" })
	// The row's provider is the one the model binds to. Only a provider the
	// user cycled to (Tab) is named explicitly; otherwise resolution is the
	// usual subscription-first default, which is what the row already showed.
	source := ""
	if first, _, _ := strings.Cut(e.srcs, ","); e.src != "" && e.src != first {
		source = e.src
	}
	switch purpose {
	case pickAdvisor:
		s.adviseWith(e.label, source, s.advisorQuestion)
	case pickPlanAdvisor:
		s.planAdviseWith(e.label, source)
	case pickReview:
		s.planReviewWithModel(e.label, source, e.name)
	default:
		s.selectSessionModel(e.label, source, e.name, e.window)
	}
}

// modelPickerView renders the flat model picker sorted by price, with aligned
// Input / Cache / Output (USD / MTok) and Context columns. Endpoint mode titles
// the card with the endpoint and swaps to the id-entry stage while typing.
func (s *appState) modelPickerView() ui.Widget {
	title := "Select a model"
	switch s.modelPickPurpose {
	case pickAdvisor, pickPlanAdvisor:
		title = "Select the advisor's model"
	case pickReview:
		title = "Select the reviewer's model"
	}
	if ep, ok := s.w.sess.Endpoint(); ok {
		title += " — endpoint " + ep.Name
	}
	var rows []ui.Widget
	if s.modelTyping {
		rows = append(rows,
			ui.RichText{Spans: []ui.TextSpan{{Text: title, Style: s.sty.brand}}},
			ui.RichText{Spans: []ui.TextSpan{
				{Text: "  model id: ", Style: s.sty.muted},
				{Text: string(s.modelInput), Style: s.sty.emph},
				{Text: " ", Style: ui.Style{Attribute: ui.AttrReverse}}, // block cursor
			}},
			s.hintRow("Enter apply · Esc back to the list"),
		)
		return s.card(rows...)
	}
	vis := s.visibleModels()
	shown := make([]modelEntry, len(vis))
	for i, idx := range vis {
		shown[i] = s.modelEntries[idx]
	}
	lay := modelPickerLayout(s.modelEntries, s.width) // widths from the whole catalog: stable while searching
	// The header and search line stay put; only the bounded list scrolls.
	rows = append(rows,
		ui.RichText{Spans: []ui.TextSpan{
			{Text: title, Style: s.sty.brand},
			{Text: "   USD / MTok", Style: s.sty.muted},
		}},
		ui.RichText{Spans: []ui.TextSpan{{Text: lay.header(), Style: s.sty.muted}}},
	)
	list := s.modelListRows()
	top := min(s.modelTop, max(0, len(vis)-list))
	end := min(len(vis), top+list)
	opts := make([]choice, 0, list)
	for _, row := range modelPickerRowsLayout(shown[top:end], s.modelOrig, lay) {
		opts = append(opts, choice{label: row})
	}
	rows = append(rows, s.optionList(opts, s.modelSel-top, false)...)
	if len(vis) == 0 {
		rows = append(rows, ui.RichText{Spans: []ui.TextSpan{{Text: "  no model matches “" + s.modelFilter + "”", Style: s.sty.muted}}})
	}
	search := "search: " + s.modelFilter + "▏"
	if s.modelFilter == "" {
		search = "type to search models and providers"
	}
	pos := ""
	if len(vis) > 0 {
		pos = fmt.Sprintf(" · %d–%d of %d", top+1, end, len(vis))
		if len(vis) != len(s.modelEntries) {
			pos += fmt.Sprintf(" (%d total)", len(s.modelEntries))
		}
	}
	esc := "cancel"
	if s.modelFilter != "" {
		esc = "clear"
	}
	hint := "↑↓ PgUp/PgDn · Enter · Esc " + esc
	if e, ok := s.selectedModelEntry(vis); ok && strings.Contains(e.srcs, ",") {
		hint += " · Tab provider"
	}
	rows = append(rows,
		ui.RichText{Spans: []ui.TextSpan{{Text: search + pos, Style: s.sty.muted}}},
		s.hintRow(hint),
	)
	return s.card(rows...)
}

// modelListRows is how many model rows the selector shows at once: bounded by
// the terminal height (minus the status row, input, footer and the card's own
// title / header / search / hint lines), never the whole catalog.
func (s *appState) modelListRows() int {
	if s.height <= 0 {
		return 12
	}
	return max(3, min(30, s.height-12))
}

// visibleModels returns the indexes (into modelEntries) of the rows matching
// the search, in order. The free-text row always stays.
func (s *appState) visibleModels() []int {
	out := make([]int, 0, len(s.modelEntries))
	q := strings.ToLower(strings.TrimSpace(s.modelFilter))
	for i, e := range s.modelEntries {
		if q == "" || e.freeText || modelMatches(e, q) {
			out = append(out, i)
		}
	}
	return out
}

// modelMatches: every whitespace-separated term must appear in the model's
// name, id, execution provider or maker.
func modelMatches(e modelEntry, q string) bool {
	hay := strings.ToLower(e.name + " " + e.label + " " + e.provider + " " + e.group)
	for _, term := range strings.Fields(q) {
		if !strings.Contains(hay, term) {
			return false
		}
	}
	return true
}

func (s *appState) selectedModelEntry(vis []int) (modelEntry, bool) {
	if s.modelSel < 0 || s.modelSel >= len(vis) {
		return modelEntry{}, false
	}
	return s.modelEntries[vis[s.modelSel]], true
}

// visibleIndexOf is the position of model label among the visible rows (-1).
func (s *appState) visibleIndexOf(label string) int {
	if label == "" {
		return -1
	}
	for i, idx := range s.visibleModels() {
		if s.modelEntries[idx].label == label {
			return i
		}
	}
	return -1
}

// clampModelTop keeps the highlighted row inside the visible window.
func (s *appState) clampModelTop(n int) {
	list := s.modelListRows()
	if s.modelSel < s.modelTop {
		s.modelTop = s.modelSel
	}
	if s.modelSel >= s.modelTop+list {
		s.modelTop = s.modelSel - list + 1
	}
	s.modelTop = max(0, min(s.modelTop, max(0, n-list)))
}

// replaceModelEntries swaps the rows in one step (background discovery
// finished) and keeps the highlighted model highlighted when it still exists.
func (s *appState) replaceModelEntries(fresh []modelEntry) {
	label := ""
	if vis := s.visibleModels(); s.modelSel < len(vis) {
		label = s.modelEntries[vis[s.modelSel]].label
	}
	s.modelEntries = fresh
	s.modelSel = 0
	if i := s.visibleIndexOf(label); i >= 0 {
		s.modelSel = i
	}
	s.clampModelTop(len(s.visibleModels()))
}

// fmtPrice formats a per-MTok USD rate ($0.10, $0.025, $15.00), keeping at least
// 2 decimal places and up to 4 when sub-cent digits are non-zero.
func fmtPrice(v float64) string {
	if v <= 0 {
		return "-"
	}
	s := fmt.Sprintf("%.4f", v)
	s = strings.TrimRight(s, "0")
	if parts := strings.SplitN(s, ".", 2); len(parts) == 2 && len(parts[1]) < 2 {
		s = fmt.Sprintf("%.2f", v)
	}
	return "$" + s
}

func padLeftRunes(s string, w int) string {
	if pad := w - utf8.RuneCountInString(s); pad > 0 {
		return strings.Repeat(" ", pad) + s
	}
	return s
}

func padRightRunes(s string, w int) string {
	if pad := w - utf8.RuneCountInString(s); pad > 0 {
		return s + strings.Repeat(" ", pad)
	}
	return s
}

// modelLayout is the selector's column plan for one terminal width. Natural
// widths come from the rows; when the terminal is too narrow, optional columns
// drop in a fixed order (Maker, Cache, Context) and then Model / Provider
// shrink with an ellipsis — the row never wraps and never overflows.
type modelLayout struct {
	nameW, provW, makerW, inW, cacheW, outW, winW int
	showProv, showMaker, showCache, showWin       bool
	byok                                          bool
}

func truncRunes(s string, w int) string {
	if w <= 0 || utf8.RuneCountInString(s) <= w {
		return s
	}
	if w == 1 {
		return "…"
	}
	return string([]rune(s)[:w-1]) + "…"
}

func modelPickerLayout(entries []modelEntry, width int) modelLayout {
	rlen := utf8.RuneCountInString
	l := modelLayout{nameW: rlen("Model"), provW: rlen("Provider"), makerW: rlen("Maker"),
		inW: rlen("Input"), cacheW: rlen("Cache"), outW: rlen("Output"), winW: rlen("Context"), showCache: true, showWin: true}
	for _, e := range entries {
		n := e.name
		if e.freeText {
			n = "Type a model id…"
		}
		l.nameW = max(l.nameW, rlen(n))
		if e.provider != "" {
			l.showProv = true
			l.provW = max(l.provW, rlen(e.provider))
		}
		if e.group != "" && !strings.EqualFold(e.group, e.provider) {
			l.showMaker = true
			l.makerW = max(l.makerW, rlen(e.group))
		}
		if e.byok {
			l.byok = true
		}
		if p, ok := catalog.LookupModelPricing(e.label); ok {
			l.inW = max(l.inW, rlen(fmtPrice(p.Input)))
			l.cacheW = max(l.cacheW, rlen(fmtPrice(p.CacheRead)))
			l.outW = max(l.outW, rlen(fmtPrice(p.Output)))
		}
		l.winW = max(l.winW, rlen(fmtWindow(e.window)))
	}
	l.nameW += 2 // room for " ✔"
	if width <= 0 {
		return l
	}
	budget := width - 2 // the ❯ marker column
	for l.total() > budget {
		switch {
		case l.showMaker:
			l.showMaker = false
		case l.showCache:
			l.showCache = false
		case l.showWin:
			l.showWin = false
		case l.nameW > 16 && l.nameW >= l.provW:
			l.nameW--
		case l.showProv && l.provW > 8:
			l.provW--
		case l.nameW > 10:
			l.nameW--
		default:
			return l
		}
	}
	return l
}

func (l modelLayout) total() int {
	t := l.nameW + 3 + l.inW + 3 + l.outW
	if l.showProv {
		t += 3 + l.provW
	}
	if l.showMaker {
		t += 3 + l.makerW
	}
	if l.showCache {
		t += 3 + l.cacheW
	}
	if l.showWin {
		t += 3 + l.winW
	}
	if l.byok {
		t += 6
	}
	return t
}

func (l modelLayout) header() string {
	// optionList prefixes every row with 2 columns ("  " or "❯ "), so "Model" spans 2+nameW.
	h := padRightRunes("Model", 2+l.nameW)
	if l.showProv {
		h += "   " + padRightRunes("Provider", l.provW)
	}
	if l.showMaker {
		h += "   " + padRightRunes("Maker", l.makerW)
	}
	h += "   " + padLeftRunes("Input", l.inW)
	if l.showCache {
		h += "   " + padLeftRunes("Cache", l.cacheW)
	}
	h += "   " + padLeftRunes("Output", l.outW)
	if l.showWin {
		h += "   " + padLeftRunes("Context", l.winW)
	}
	return strings.TrimRight(h, " ")
}

func modelPickerHeader(entries []modelEntry) string {
	return modelPickerLayout(entries, 0).header()
}

// modelPickerRows lays out the selector rows in aligned columns: friendly name
// (✔ marks the session's model), the EXECUTION provider that will run it, the
// maker when different, Input / Cache / Output prices per MTok (a dash when
// unknown — never zero), Context window, and a trailing byok tag when served
// on the user's own API key.
func modelPickerRows(entries []modelEntry, orig string) []string {
	return modelPickerRowsLayout(entries, orig, modelPickerLayout(entries, 0))
}

func modelPickerRowsLayout(entries []modelEntry, orig string, l modelLayout) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.freeText {
			out = append(out, "Type a model id…")
			continue
		}
		name := e.name
		if e.label == orig {
			name = truncRunes(name, l.nameW-2) + " ✔"
		}
		name = padRightRunes(truncRunes(name, l.nameW), l.nameW)
		inStr, cacheStr, outStr := "-", "-", "-"
		if p, ok := catalog.LookupModelPricing(e.label); ok {
			inStr, cacheStr, outStr = fmtPrice(p.Input), fmtPrice(p.CacheRead), fmtPrice(p.Output)
		}
		row := name
		if l.showProv {
			row += "   " + padRightRunes(truncRunes(e.provider, l.provW), l.provW)
		}
		if l.showMaker {
			mk := e.group
			if strings.EqualFold(mk, e.provider) {
				mk = ""
			}
			row += "   " + padRightRunes(truncRunes(mk, l.makerW), l.makerW)
		}
		row += "   " + padLeftRunes(inStr, l.inW)
		if l.showCache {
			row += "   " + padLeftRunes(cacheStr, l.cacheW)
		}
		row += "   " + padLeftRunes(outStr, l.outW)
		if l.showWin {
			if w := fmtWindow(e.window); w != "" || e.byok {
				row += "   " + padLeftRunes(w, l.winW)
			}
		}
		if e.byok {
			row += "  byok"
		}
		out = append(out, strings.TrimRight(row, " "))
	}
	return out
}
