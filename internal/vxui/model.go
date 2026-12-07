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
	byok     bool   // served by a vendor the user brought their own API key for
	source   string // the connected source this row binds to ("" = signed out: pin only)
	freeText bool   // the "type a model id" row (endpoint mode's fallback entry)
}

// Selector purposes: what a selection in the ONE model selector means. Every
// purpose produces an execution binding (model + source); only its scope
// differs — the session's own, or one advisor question / plan review.
const (
	pickSession     = ""
	pickAdvisor     = "advisor"
	pickPlanAdvisor = "plan-advisor"
	pickReview      = "review"
)

// modelSlash handles /model. No arg opens the selector; /model <model>
// [source] selects directly (the source may be omitted only when one
// connected source can serve the model).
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
// before that), then refreshes behind the open selector. Each row is one
// model on one connected source; a model several sources can serve appears
// once per source.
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
			s.SetState(func() {
				// Keep the highlighted row on the same model+source when the list changes.
				var keep modelEntry
				if s.modelSel < len(s.modelEntries) {
					keep = s.modelEntries[s.modelSel]
				}
				s.modelEntries, s.modelSel = fresh, 0
				for i, e := range fresh {
					if e.label == keep.label && e.source == keep.source {
						s.modelSel = i
					}
				}
			})
		})
	}()
}

// selectorEntries builds the ONE model list: one row per pinnable model,
// shown with the source it binds to (ServingSources[0], a subscription when
// one is attached). Other sources stay reachable with /model <model> <source>.
// Signed out, the session selector still lists models (pin only — the binding
// is made after sign-in), as it does on a provider without bindings; an
// advisor or review needs a source now, so unservable models are omitted for
// them.
func (s *appState) selectorEntries(pins []provider.PinnableModel, purpose string) []modelEntry {
	connected, bindable := s.w.sess.Connected(), s.w.sess.CanBind()
	entries := make([]modelEntry, 0, len(pins))
	for _, p := range pins {
		name := p.Name
		if name == "" {
			name = p.Label
		}
		base := modelEntry{label: p.Label, name: name, desc: p.Desc, group: p.Group, window: p.Window, byok: p.Byok}
		sources := s.w.sess.ServingSources(p.Label)
		if len(sources) == 0 {
			if purpose == pickSession && (!connected || !bindable) {
				entries = append(entries, base)
			}
			continue
		}
		base.source = sources[0]
		entries = append(entries, base)
	}
	return entries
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
// list (the config-curated allowlist when set, else GET {base}/models), every
// row on the endpoint source, plus the free-text row for endpoints that list
// nothing.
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
			entries = append(entries, modelEntry{label: id, name: id, window: ep.LimitsFor(id).ContextWindow, source: provider.SourceEndpoint})
		}
		entries = append(entries, modelEntry{freeText: true, source: provider.SourceEndpoint})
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
			for i, e := range sorted {
				if e.label != "" && e.label == cur {
					s.modelSel = i
				}
			}
			s.modelTyping = false
			s.modelInput = nil
			s.modelPicking = true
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
				s.applyPickedModel(modelEntry{label: id, name: id, window: provider.CatalogWindow(id), source: provider.SourceEndpoint})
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
	switch key.String() {
	case "Up":
		if s.modelSel > 0 {
			s.SetState(func() { s.modelSel-- })
		}
		return ui.EventHandled
	case "Down":
		if s.modelSel < n-1 {
			s.SetState(func() { s.modelSel++ })
		}
		return ui.EventHandled
	case "Enter":
		if n > 0 {
			e := s.modelEntries[s.modelSel]
			if e.freeText {
				s.SetState(func() {
					s.modelTyping = true
					s.modelInput = nil
				})
				return ui.EventHandled
			}
			s.SetState(func() { s.modelPicking = false })
			s.applyPickedModel(e)
		}
		return ui.EventHandled
	case "Escape":
		// Cancel: nothing is selected and nothing is changed, for any purpose.
		s.SetState(func() { s.modelPicking = false; s.modelPickPurpose = "" })
		return ui.EventHandled
	}
	return ui.EventIgnored
}

// applyPickedModel applies a selector row for the purpose it was opened for.
// The purpose is consumed either way so a later /model never inherits it.
func (s *appState) applyPickedModel(e modelEntry) {
	purpose := s.modelPickPurpose
	s.SetState(func() { s.modelPickPurpose = "" })
	switch purpose {
	case pickAdvisor:
		s.adviseWith(e.label, e.source, s.advisorQuestion)
	case pickPlanAdvisor:
		s.planAdviseWith(e.label, e.source)
	case pickReview:
		s.planReviewWithModel(e.label, e.source, e.name)
	default:
		s.selectSessionModel(e.label, e.source, e.name, e.window)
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
	hdr := modelPickerHeader(s.modelEntries)
	titlePad := (2 + modelPickerNameWidth(s.modelEntries) + 3) - utf8.RuneCountInString(title)
	if titlePad < 2 {
		titlePad = 2
	}
	rows = append(rows,
		ui.RichText{Spans: []ui.TextSpan{
			{Text: title, Style: s.sty.brand},
			{Text: strings.Repeat(" ", titlePad) + "USD / MTok", Style: s.sty.muted},
		}},
		ui.SizedBox{Height: 1},
		ui.RichText{Spans: []ui.TextSpan{{Text: hdr, Style: s.sty.muted}}},
	)
	opts := make([]choice, 0, len(s.modelEntries))
	origSource := ""
	if b, ok := s.w.sess.ExecutionBinding(); ok {
		origSource = b.Source
	}
	for _, row := range modelPickerRows(s.modelEntries, s.modelOrig, origSource) {
		opts = append(opts, choice{label: row})
	}
	rows = append(rows, s.optionList(opts, s.modelSel, false)...)
	rows = append(rows, ui.SizedBox{Height: 1}, s.hintRow("↑↓ select · Enter · Esc cancel"))
	return s.card(rows...)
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

// entryProvider names the provider a row's model belongs to.
func entryProvider(e modelEntry) string {
	if e.source == provider.SourceEndpoint {
		return "endpoint"
	}
	if v := catalog.ModelVendor(e.label); v != "" {
		return v
	}
	return e.group
}

// showsSources reports whether the rows carry sources (always, once any
// source is connected): the selector then shows Provider and Source columns.
func showsSources(entries []modelEntry) bool {
	for _, e := range entries {
		if e.source != "" {
			return true
		}
	}
	return false
}

func modelPickerCols(entries []modelEntry) (nameW, provW, srcW, inW, cacheW, outW, winW int) {
	rlen := utf8.RuneCountInString
	nameW = rlen("Model")
	provW = rlen("Provider")
	srcW = rlen("Source")
	inW = rlen("Input")
	cacheW = rlen("Cache")
	outW = rlen("Output")
	winW = rlen("Context")
	for _, e := range entries {
		n := e.name
		if e.freeText {
			n = "Type a model id…"
		}
		if w := rlen(n); w > nameW {
			nameW = w
		}
		if w := rlen(entryProvider(e)); w > provW {
			provW = w
		}
		if w := rlen(e.source); w > srcW {
			srcW = w
		}
		if p, ok := catalog.LookupModelPricing(e.label); ok {
			if w := rlen(fmtPrice(p.Input)); w > inW {
				inW = w
			}
			if w := rlen(fmtPrice(p.CacheRead)); w > cacheW {
				cacheW = w
			}
			if w := rlen(fmtPrice(p.Output)); w > outW {
				outW = w
			}
		}
		if w := rlen(fmtWindow(e.window)); w > winW {
			winW = w
		}
	}
	nameW += 2 // room for " ✔"
	return nameW, provW, srcW, inW, cacheW, outW, winW
}

func modelPickerNameWidth(entries []modelEntry) int {
	nameW, _, _, _, _, _, _ := modelPickerCols(entries)
	return nameW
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

func modelPickerHeader(entries []modelEntry) string {
	nameW, provW, srcW, inW, cacheW, outW, winW := modelPickerCols(entries)
	// optionList prefixes every row with 2 columns ("  " or "❯ "), so "Model" spans 2+nameW.
	h := padRightRunes("Model", 2+nameW)
	if showsSources(entries) {
		h += "   " + padRightRunes("Provider", provW) + "   " + padRightRunes("Source", srcW)
	}
	return h +
		"   " + padLeftRunes("Input", inW) +
		"   " + padLeftRunes("Cache", cacheW) +
		"   " + padLeftRunes("Output", outW) +
		"   " + padLeftRunes("Context", winW)
}

// modelPickerRows lays out the selector rows in aligned columns: friendly name
// (✔ marks the session's model on its bound source), provider and source,
// Input / Cache / Output prices per MTok, Context window, and a trailing byok
// tag when served on the user's own API key.
func modelPickerRows(entries []modelEntry, orig, origSource string) []string {
	const freeTextName = "Type a model id…"
	nameW, provW, srcW, inW, cacheW, outW, winW := modelPickerCols(entries)
	withSources := showsSources(entries)
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.freeText {
			out = append(out, freeTextName)
			continue
		}
		name := e.name
		if e.label == orig && (origSource == "" || e.source == "" || e.source == origSource) {
			name += " ✔"
		}
		row := padRightRunes(name, nameW)
		if withSources {
			row += "   " + padRightRunes(entryProvider(e), provW) + "   " + padRightRunes(e.source, srcW)
		}
		inStr, cacheStr, outStr := "-", "-", "-"
		if p, ok := catalog.LookupModelPricing(e.label); ok {
			inStr = fmtPrice(p.Input)
			cacheStr = fmtPrice(p.CacheRead)
			outStr = fmtPrice(p.Output)
		}
		w := fmtWindow(e.window)
		winCell := ""
		if w != "" || e.byok {
			winCell = padLeftRunes(w, winW)
		}
		row += "   " + padLeftRunes(inStr, inW) +
			"   " + padLeftRunes(cacheStr, cacheW) +
			"   " + padLeftRunes(outStr, outW)
		if winCell != "" {
			row += "   " + winCell
		}
		if e.byok {
			row += "  byok"
		}
		out = append(out, strings.TrimRight(row, " "))
	}
	return out
}
