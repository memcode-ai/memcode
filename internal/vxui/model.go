package vxui

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/memcode-ai/vaxis"
	"github.com/memcode-ai/vaxis/ui"

	"github.com/memcode-ai/memcode/catalog"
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
}

// modelSlash handles the /model command. Endpoint mode routes to the endpoint
// picker (the endpoint serves exactly the model you name). Hosted: with no arg
// it opens the flat model picker (every model the gateway offers); with an arg
// it pins that label directly.
//
// There is no Automatic row and no vendor switch. Both were ways of NOT
// choosing a model, and the pin is the only model concept left.
func (s *appState) modelSlash(args string) {
	fields := strings.Fields(args)
	if len(fields) == 2 {
		if err := s.w.sess.SelectExecutionBinding(fields[0], fields[1]); err != nil {
			s.sysln("model selection failed: " + err.Error())
			return
		}
		if binding, ok := s.w.sess.ExplicitBinding(); ok {
			s.persistModel(func(cfg *config.Config) {
				cfg.ExecutionBinding = &binding
				cfg.PinnedModel, cfg.PinnedWindow = binding.Model, binding.Capabilities.ContextWindow
			})
		}
		s.sysln("model → " + fields[0] + " · source " + fields[1])
		return
	}
	if len(fields) > 2 {
		s.sysln("usage: /model [model [source]]")
		return
	}
	if ep, ok := s.w.sess.Endpoint(); ok {
		s.endpointModelSlash(ep, strings.TrimSpace(args))
		return
	}
	arg := strings.ToLower(strings.TrimSpace(args))
	if arg != "" {
		s.applyModelChoice(arg, "", 0)
		return
	}
	s.openPinPicker("")
}

// openPinPicker opens the hosted model picker at once from the cached list
// (the boot fetch fills it; the embedded catalog stands in before that), then
// refreshes from the gateway behind the open picker. Opening a menu is not a
// network round trip, and it never shows the busy "Thinking…" line.
func (s *appState) openPinPicker(purpose string) {
	cur := s.w.sess.Pin()
	s.SetState(func() { s.modelPickPurpose = purpose })
	s.openModelPicker(pinEntries(provider.CachedPins()), cur)
	go func() {
		ctx, cancel := context.WithTimeout(s.w.ctx, 10*time.Second)
		defer cancel()
		fresh := pinEntries(provider.AvailablePins(ctx))
		s.rt.Dispatch(func() {
			if !s.modelPicking || s.modelTyping || s.modelPickPurpose != purpose || sameEntries(fresh, s.modelEntries) {
				return
			}
			s.SetState(func() {
				// Keep the highlighted row on the same model when the list changes.
				label := ""
				if s.modelSel < len(s.modelEntries) {
					label = s.modelEntries[s.modelSel].label
				}
				s.modelEntries, s.modelSel = fresh, 0
				for i, e := range fresh {
					if e.label == label {
						s.modelSel = i
					}
				}
			})
		})
	}()
}

// pinEntries turns the gateway's pinnable models into picker rows, sorted from
// cheapest to most expensive by uncached input price then output price, with
// unknown-pricing models placed at the bottom.
func pinEntries(pins []provider.PinnableModel) []modelEntry {
	entries := make([]modelEntry, 0, len(pins))
	for _, p := range pins {
		name := p.Name
		if name == "" {
			name = p.Label
		}
		entries = append(entries, modelEntry{label: p.Label, name: name, desc: p.Desc, group: p.Group, window: p.Window, byok: p.Byok})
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

// endpointModelSlash is /model against a custom endpoint. There is no
// vendor switch — the endpoint is the serving authority and
// the CLI names one concrete model per session. A typed arg pins it verbatim
// (ids are case-significant); no arg opens the picker on the endpoint's model
// list — the config-curated allowlist when one is set, else GET {base}/models
// — plus the free-text row for endpoints that list nothing.
func (s *appState) endpointModelSlash(ep provider.Endpoint, arg string) {
	switch strings.ToLower(arg) {
	case "":
	case "auto", "automatic":
		s.sysln("a custom endpoint serves exactly the model you name (/model <id>, or /model to pick)")
		return
	default:
		s.applyEndpointModel(ep, arg)
		return
	}
	cur := s.w.sess.Pin()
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

// applyEndpointModel pins a concrete endpoint model for the whole session and
// remembers it per-endpoint in config (endpoints never touch the hosted
// pinned_model — the two namespaces must not mix). Window as declared for the
// endpoint or from the embedded catalog when known; the serve teaches it otherwise.
func (s *appState) applyEndpointModel(ep provider.Endpoint, model string) {
	win := ep.LimitsFor(model).ContextWindow
	s.w.sess.SetPin(model, win)
	binding, explicit := s.w.sess.ExplicitBinding() // kept only when re-picking its model
	s.persistModel(func(cfg *config.Config) {
		cfg.ExecutionBinding = nil
		if explicit {
			cfg.ExecutionBinding = &binding
		}
		cfg.RememberEndpointModel(ep, model)
	})
	msg := "model → " + model
	if w := fmtWindow(win); w != "" {
		msg += " · " + w + " context"
	}
	s.sysln(msg + " · endpoint " + ep.Name)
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
		s.w.sess.SetPin(model, ep.LimitsFor(model).ContextWindow)
		s.persistModel(func(cfg *config.Config) {
			cfg.ExecutionBinding = nil
			cfg.RememberEndpointModel(ep, model)
		})
		s.SetState(func() {})
		s.sysln("model → " + model + " (first listed by endpoint " + ep.Name + " — change with /model)")
	})
}

// applyModelChoice applies a /model selection: any label pins that model for the
// session, and is persisted so the next session starts on it. window is the pin's
// context window when known (picker rows carry it; typed args pass 0). display is
// the picker's friendly name ("Sonnet 5") when the choice came from the picker —
// empty for a typed arg, so the confirmation echoes back exactly what was typed.
func (s *appState) applyModelChoice(choice, display string, window int) {
	if choice == "" || choice == "auto" || choice == "automatic" {
		// Automatic is gone. Say so plainly rather than silently doing nothing,
		// because muscle memory and old docs will keep sending people here.
		s.sysln("Automatic routing was removed — /model picks one model for the session")
		return
	}
	// A concrete model label. A typed pin works even when the picker list
	// couldn't be fetched; selection validates it for real.
	s.w.sess.SetPin(choice, window)
	// Persist to BOTH stores: the workspace remembers what this repo runs on,
	// and the user level seeds the next NEW repo — "I use Opus" shouldn't have
	// to be re-said per checkout.
	binding, bound := s.w.sess.ExplicitBinding() // kept only when re-picking its model
	s.persistModel(func(cfg *config.Config) {
		if bound {
			cfg.ExecutionBinding = &binding
		} else {
			cfg.ExecutionBinding = nil
		}
		cfg.PinnedModel, cfg.PinnedWindow = choice, window
	})
	config.SaveUserPin(choice, window)
	// Picker selections carry a friendly name + context window — echo THAT (what the
	// user actually picked), not the bare gateway label, so the confirmation reads as
	// well as the picker row did. A typed arg has no display name; echo it verbatim.
	label := display
	if label == "" {
		label = choice
	}
	msg := "model → " + label
	if w := fmtWindow(window); w != "" {
		msg += " · " + w + " context"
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
				s.applyPickedModel(id, id, provider.CatalogWindow(id))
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
			if e.label == "" {
				s.applyModelChoice("auto", "", 0)
			} else {
				s.applyPickedModel(e.label, e.name, e.window)
			}
		}
		return ui.EventHandled
	case "Escape":
		s.SetState(func() { s.modelPicking = false })
		return ui.EventHandled
	}
	return ui.EventIgnored
}

// applyPickedModel applies a picker selection on the ACTIVE backend: endpoint
// mode pins + remembers per-endpoint; hosted keeps the existing pin flow.
func (s *appState) applyPickedModel(label, display string, window int) {
	// A picker opened FOR a review is answering a different question ("which
	// model should critique this plan?"), so the selection must not become the
	// session's model. Consume the purpose either way so a later /model can
	// never inherit it.
	if purpose := s.modelPickPurpose; purpose != "" {
		s.SetState(func() { s.modelPickPurpose = "" })
		if purpose == "review" {
			s.planReviewWithModel(label, display)
			return
		}
	}
	if ep, ok := s.w.sess.Endpoint(); ok {
		s.applyEndpointModel(ep, label)
		return
	}
	s.applyModelChoice(label, display, window)
}

// openModelPickerFor opens the normal model picker for a purpose other than
// pinning — currently only "review". The rows are identical; only what the
// selection means differs.
func (s *appState) openModelPickerFor(purpose string) {
	s.openPinPicker(purpose)
}

// modelPickerView renders the flat model picker sorted by price, with aligned
// Input / Cache / Output (USD / MTok) and Context columns. Endpoint mode titles
// the card with the endpoint and swaps to the id-entry stage while typing.
func (s *appState) modelPickerView() ui.Widget {
	title := "Select a model"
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
	for _, row := range modelPickerRows(s.modelEntries, s.modelOrig) {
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

func modelPickerCols(entries []modelEntry) (nameW, inW, cacheW, outW, winW int) {
	rlen := utf8.RuneCountInString
	nameW = rlen("Model")
	inW = rlen("Input")
	cacheW = rlen("Cache")
	outW = rlen("Output")
	winW = rlen("Context")
	for _, e := range entries {
		n := e.name
		if e.freeText {
			n = "Type a model id…"
		} else if e.label == "" {
			n = "Automatic (recommended)"
		}
		if w := rlen(n); w > nameW {
			nameW = w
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
	return nameW, inW, cacheW, outW, winW
}

func modelPickerNameWidth(entries []modelEntry) int {
	nameW, _, _, _, _ := modelPickerCols(entries)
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
	nameW, inW, cacheW, outW, winW := modelPickerCols(entries)
	// optionList prefixes every row with 2 columns ("  " or "❯ "), so "Model" spans 2+nameW.
	return padRightRunes("Model", 2+nameW) +
		"   " + padLeftRunes("Input", inW) +
		"   " + padLeftRunes("Cache", cacheW) +
		"   " + padLeftRunes("Output", outW) +
		"   " + padLeftRunes("Context", winW)
}

// modelPickerRows lays out the picker rows in aligned columns: friendly name
// (✔ marks the active choice), Input / Cache / Output prices per MTok, Context
// window, and a trailing byok tag when served on the user's own API key.
func modelPickerRows(entries []modelEntry, orig string) []string {
	const autoName = "Automatic (recommended)"
	const freeTextName = "Type a model id…"
	nameW, inW, cacheW, outW, winW := modelPickerCols(entries)
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.freeText {
			out = append(out, freeTextName)
			continue
		}
		if e.label == "" {
			name := autoName
			if orig == "" {
				name += " ✔"
			}
			out = append(out, name)
			continue
		}
		name := e.name
		if e.label == orig {
			name += " ✔"
		}
		name = padRightRunes(name, nameW)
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
		row := name +
			"   " + padLeftRunes(inStr, inW) +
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
