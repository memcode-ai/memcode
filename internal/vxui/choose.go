package vxui

import (
	"context"
	"errors"

	"github.com/memcode-ai/vaxis"
	"github.com/memcode-ai/vaxis/ui"

	"github.com/memcode-ai/memcode/internal/theme"
)

// choose.go — the TUI's selector as a standalone prompt for commands that run
// outside the TUI (`memcode auth`, the first-run wizard): the same card,
// option rows, styles and keys — ↑↓ move, Enter selects, Esc / Ctrl+C cancel.

// Choice is one row of a standalone selector.
type Choice struct {
	Label string
	Desc  string
}

// ErrChoiceCancelled: the user dismissed the selector (Esc / Ctrl+C).
// Nothing was chosen; callers must change nothing.
var ErrChoiceCancelled = errors.New("cancelled")

// Choose shows title over choices with initial preselected and blocks until
// the user selects (returning the index) or cancels (ErrChoiceCancelled).
func Choose(ctx context.Context, title string, choices []Choice, initial int) (int, error) {
	if len(choices) == 0 {
		return -1, errors.New("nothing to choose from")
	}
	if initial < 0 || initial >= len(choices) {
		initial = 0
	}
	res := &chooseResult{index: -1}
	root := &chooseWidget{title: title, choices: choices, initial: initial, res: res}
	if err := ui.Run(root, ui.WithDynamicPrimaryScreen(), ui.WithTheme(uiTheme(theme.Active().Palette)), ui.WithShortcuts(ui.ShortcutMap{})); err != nil {
		return -1, err
	}
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	if res.index < 0 {
		return -1, ErrChoiceCancelled
	}
	return res.index, nil
}

type chooseResult struct{ index int }

type chooseWidget struct {
	title   string
	choices []Choice
	initial int
	res     *chooseResult
}

func (w *chooseWidget) CreateState() ui.State {
	return &chooseState{w: w, sel: w.initial, sty: makeStyles(theme.Active().Palette)}
}

type chooseState struct {
	ui.StateBase
	w   *chooseWidget
	sel int
	sty uiStyles
}

// chooseStep applies one key to a selector: the new selection, and whether
// the selector is finished (chosen) or dismissed (cancelled).
func chooseStep(sel, n int, key string) (next int, chosen, cancelled bool) {
	switch key {
	case "Up", "k":
		if sel > 0 {
			sel--
		}
	case "Down", "j":
		if sel < n-1 {
			sel++
		}
	case "Enter":
		return sel, true, false
	case "Escape", "Ctrl+c":
		return sel, false, true
	}
	return sel, false, false
}

func (s *chooseState) HandleEvent(ctx ui.EventContext, ev ui.Event) ui.EventResult {
	key, ok := ev.(vaxis.Key)
	if !ok {
		return ui.EventIgnored
	}
	next, chosen, cancelled := chooseStep(s.sel, len(s.w.choices), key.String())
	switch {
	case chosen:
		s.w.res.index = next
		ctx.Quit()
	case cancelled:
		s.w.res.index = -1
		ctx.Quit()
	case next != s.sel:
		s.SetState(func() { s.sel = next })
	}
	return ui.EventHandled
}

func (s *chooseState) Build(ui.BuildContext) ui.Widget {
	opts := make([]choice, len(s.w.choices))
	for i, c := range s.w.choices {
		opts[i] = choice{label: c.Label, desc: c.Desc}
	}
	rows := []ui.Widget{ui.RichText{Spans: []ui.TextSpan{{Text: s.w.title, Style: s.sty.brand}}}, ui.SizedBox{Height: 1}}
	rows = append(rows, optionRows(s.sty, opts, s.sel, false)...)
	rows = append(rows, ui.SizedBox{Height: 1}, ui.RichText{Spans: []ui.TextSpan{{Text: "↑↓ select · Enter · Esc cancel", Style: s.sty.muted}}})
	return ui.Flex{Axis: ui.Vertical, MainAxisSize: ui.MainAxisSizeMin, CrossAxisAlignment: ui.CrossAxisStart, Children: rows}
}
