package vxui

import (
	"fmt"

	"github.com/memcode-ai/vaxis"
)

// maxPickerRows caps every scrolling picker: however many entries a catalog
// holds, no more than this many rows are ever drawn (fewer on short
// terminals), so a picker can never push its content into scrollback.
const maxPickerRows = 10

// pickerRowBudget is the terminal height a picker's card needs besides its
// list rows: status row, input, footer, card border, title, column header,
// search line and hint.
const pickerRowBudget = 13

// pickerRows is how many list rows fit a terminal of the given height
// (0 = unknown → the cap).
func pickerRows(height int) int {
	if height <= 0 {
		return maxPickerRows
	}
	return max(3, min(maxPickerRows, height-pickerRowBudget))
}

// listNav is the reusable state and keyboard handling of a scrolling,
// searchable list: a selection index into the VISIBLE (filtered) rows, the
// first row of the viewport, and the search text. Callers own the items and
// the filtering; listNav only moves, windows and reports a position, so any
// picker with a large catalog can share the same behavior.
type listNav struct {
	sel, top int
	filter   string
}

// reset puts the selection and viewport at the first row and clears nothing
// else; used when the filter or the underlying rows change.
func (l *listNav) reset() { l.sel, l.top = 0, 0 }

// clear drops the search and returns to the first row.
func (l *listNav) clear() { l.filter, l.sel, l.top = "", 0, 0 }

// clamp keeps sel inside [0,n) and the viewport on it for a window of rows.
func (l *listNav) clamp(n, rows int) {
	l.sel = max(0, min(l.sel, n-1))
	if l.sel < l.top {
		l.top = l.sel
	}
	if l.sel >= l.top+rows {
		l.top = l.sel - rows + 1
	}
	l.top = max(0, min(l.top, max(0, n-rows)))
}

// window is the half-open range of visible rows to draw. It never mutates, so
// a terminal resize between key presses cannot leave the selection off-screen.
func (l listNav) window(n, rows int) (top, end int) {
	l.clamp(n, rows)
	return l.top, min(n, l.top+rows)
}

// position is the "12 of 48" indicator (empty when nothing matches).
func (l listNav) position(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d of %d", min(l.sel, n-1)+1, n)
}

// key applies navigation and search editing for n visible rows and a viewport
// of rows lines. It reports whether the key was consumed and whether the
// search text changed (callers then recompute their visible rows). Enter,
// Escape and Tab are the caller's.
func (l *listNav) key(k vaxis.Key, n, rows int) (handled, filterChanged bool) {
	move := func(to int) {
		if n > 0 {
			l.sel = max(0, min(n-1, to))
			l.clamp(n, rows)
		}
	}
	switch k.String() {
	case "Up":
		move(l.sel - 1)
	case "Down":
		move(l.sel + 1)
	case "Page_Up":
		move(l.sel - rows)
	case "Page_Down":
		move(l.sel + rows)
	case "Home":
		move(0)
	case "End":
		move(n - 1)
	case "Backspace", "BackSpace":
		if r := []rune(l.filter); len(r) > 0 {
			l.filter = string(r[:len(r)-1])
			l.reset()
			return true, true
		}
	default:
		if k.Text != "" && k.Modifiers&(vaxis.ModCtrl|vaxis.ModAlt) == 0 {
			l.filter += k.Text
			l.reset()
			return true, true
		}
		return false, false
	}
	return true, false
}
