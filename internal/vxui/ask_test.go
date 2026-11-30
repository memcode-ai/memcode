package vxui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/internal/agent/runtime"
	"github.com/memcode-ai/memcode/internal/theme"
	"github.com/memcode-ai/vaxis/ui"
)

// TestAskCardBuilds covers the clarifying-question card and the shared optionList primitive:
// a label row per option plus a muted description row when one is set.
func TestAskCardBuilds(t *testing.T) {
	theme.Set("aurora")
	s := &appState{sty: makeStyles(theme.Active().Palette)}
	s.askReq = &runtime.AskRequest{
		Question: "Which auth provider?",
		Options:  []runtime.AskOption{{Label: "Auth0", Description: "hosted, quick to wire"}, {Label: "Clerk"}},
	}
	if w := s.askCard(); w == nil {
		t.Fatal("askCard returned nil")
	}
	// 2 options, one with a description → 3 rows (2 labels + 1 desc).
	if rows := s.optionList([]choice{{label: "Auth0", desc: "hosted"}, {label: "Clerk"}}, 0, true); len(rows) != 3 {
		t.Fatalf("optionList rows = %d, want 3 (2 labels + 1 desc line)", len(rows))
	}
}

func TestAskCardEmptyOptionsHint(t *testing.T) {
	theme.Set("aurora")
	s := &appState{sty: makeStyles(theme.Active().Palette)}
	s.askReq = &runtime.AskRequest{Question: "Proceed?", Options: nil}
	got := askWidgetText(s.askCard())
	if strings.Contains(got, "↑↓ select") {
		t.Errorf("empty-options askCard should not show '↑↓ select', got %q", got)
	}
	if !strings.Contains(got, "Enter to submit") {
		t.Errorf("empty-options askCard should show 'Enter to submit', got %q", got)
	}

	s.askReq = &runtime.AskRequest{
		Question: "Pick one",
		Options:  []runtime.AskOption{{Label: "A"}, {Label: "B"}},
	}
	got2 := askWidgetText(s.askCard())
	if !strings.Contains(got2, "↑↓ select") {
		t.Errorf("non-empty-options askCard should show '↑↓ select', got %q", got2)
	}
}

func askWidgetText(w ui.Widget) string {
	return fmt.Sprintf("%+v", w)
}
