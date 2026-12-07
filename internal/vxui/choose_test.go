package vxui

import (
	"testing"

	"github.com/memcode-ai/vaxis/ui/uitest"
)

// The standalone selector uses the TUI's keys: ↑↓ move within bounds, Enter
// chooses, Esc and Ctrl+C cancel.
func TestChooseStep(t *testing.T) {
	for _, tc := range []struct {
		sel       int
		key       string
		want      int
		chosen    bool
		cancelled bool
	}{
		{0, "Down", 1, false, false},
		{2, "Down", 2, false, false},
		{1, "Up", 0, false, false},
		{0, "Up", 0, false, false},
		{1, "Enter", 1, true, false},
		{1, "Escape", 1, false, true},
		{1, "Ctrl+c", 1, false, true},
		{1, "x", 1, false, false},
	} {
		got, chosen, cancelled := chooseStep(tc.sel, 3, tc.key)
		if got != tc.want || chosen != tc.chosen || cancelled != tc.cancelled {
			t.Errorf("chooseStep(%d, %q) = %d,%v,%v; want %d,%v,%v", tc.sel, tc.key, got, chosen, cancelled, tc.want, tc.chosen, tc.cancelled)
		}
	}
}

// It renders the title, every choice with the ❯ marker on the selection, and
// the key hint — the same card the TUI's selectors use.
func TestChooseRenders(t *testing.T) {
	w := &chooseWidget{title: "How should memcode sign in?", choices: []Choice{{Label: "Use Claude"}, {Label: "Use Codex"}}, initial: 1, res: &chooseResult{index: -1}}
	app := uitest.New(w)
	app.Pump(80, 12)
	for _, want := range []string{"How should memcode sign in?", "Use Claude", "❯ Use Codex", "Esc cancel"} {
		if !app.Contains(want) {
			t.Fatalf("missing %q:\n%s", want, app.Text())
		}
	}
}
