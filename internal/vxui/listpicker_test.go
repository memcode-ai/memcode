package vxui

import (
	"fmt"
	"testing"

	"github.com/memcode-ai/vaxis"
)

func k(name string) vaxis.Key {
	switch name {
	case "Up":
		return vaxis.Key{Keycode: vaxis.KeyUp}
	case "Down":
		return vaxis.Key{Keycode: vaxis.KeyDown}
	case "Page_Up":
		return vaxis.Key{Keycode: vaxis.KeyPgUp}
	case "Page_Down":
		return vaxis.Key{Keycode: vaxis.KeyPgDown}
	case "Home":
		return vaxis.Key{Keycode: vaxis.KeyHome}
	case "End":
		return vaxis.Key{Keycode: vaxis.KeyEnd}
	}
	return vaxis.Key{Keycode: rune(name[0]), Text: name}
}

func TestPickerRowsCapAndSmallTerminals(t *testing.T) {
	for h, want := range map[int]int{0: 10, 60: 10, 24: 10, 20: 7, 16: 3, 5: 3} {
		if got := pickerRows(h); got != want {
			t.Errorf("pickerRows(%d)=%d want %d", h, got, want)
		}
	}
}

func TestListNavHundredsOfRows(t *testing.T) {
	const n, rows = 600, 10
	var l listNav
	for i := 0; i < 25; i++ {
		l.key(k("Down"), n, rows)
		top, end := l.window(n, rows)
		if end-top > rows || l.sel < top || l.sel >= end {
			t.Fatalf("step %d: sel=%d window=[%d,%d)", i, l.sel, top, end)
		}
	}
	if l.position(n) != "26 of 600" {
		t.Fatalf("position = %q", l.position(n))
	}
	l.key(k("Page_Down"), n, rows)
	if l.sel != 35 {
		t.Fatalf("page down sel=%d", l.sel)
	}
	l.key(k("End"), n, rows)
	if top, end := l.window(n, rows); l.sel != n-1 || end != n || end-top != rows {
		t.Fatalf("end: sel=%d [%d,%d)", l.sel, top, end)
	}
	l.key(k("Page_Up"), n, rows)
	l.key(k("Home"), n, rows)
	if l.sel != 0 || l.top != 0 {
		t.Fatalf("home: %+v", l)
	}
	l.key(k("Up"), n, rows) // clamps at the first row
	if l.sel != 0 {
		t.Fatal("moved above first row")
	}
}

func TestListNavResizeKeepsSelectionVisible(t *testing.T) {
	l := listNav{sel: 40, top: 31}
	for _, rows := range []int{10, 3, 7, 10} {
		top, end := l.window(100, rows)
		if l.sel < top || l.sel >= end || end-top != rows {
			t.Fatalf("rows=%d window [%d,%d) sel=%d", rows, top, end, l.sel)
		}
	}
}

func TestListNavTypingResetsToFirstMatch(t *testing.T) {
	l := listNav{sel: 30, top: 25}
	h, changed := l.key(k("o"), 100, 10)
	if !h || !changed || l.filter != "o" || l.sel != 0 || l.top != 0 {
		t.Fatalf("%+v %v %v", l, h, changed)
	}
	l.key(vaxis.Key{Keycode: vaxis.KeyBackspace}, 100, 10)
	if l.filter != "" {
		t.Fatalf("backspace left %q", l.filter)
	}
}

// Discovery results arriving while the picker is open must not move the
// highlighted model, whichever rows appear or vanish around it.
func TestModelSelectorStableAsDiscoveryArrives(t *testing.T) {
	mk := func(ids ...int) []modelEntry {
		var es []modelEntry
		for _, i := range ids {
			es = append(es, modelEntry{label: fmt.Sprintf("m-%03d", i), name: fmt.Sprintf("Model %03d", i), provider: "Bedrock"})
		}
		return es
	}
	st := &appState{height: 24}
	var first []int
	for i := 0; i < 300; i += 2 {
		first = append(first, i)
	}
	st.modelEntries = mk(first...)
	st.modelNav.sel = 50 // "m-100"
	st.clampModelTop(len(st.visibleModels()))
	cur := func() string { vis := st.visibleModels(); return st.modelEntries[vis[st.modelNav.sel]].label }
	if cur() != "m-100" {
		t.Fatalf("setup: %s", cur())
	}
	// more models appear before, after, and around it
	var more []int
	for i := 0; i < 400; i++ {
		more = append(more, i)
	}
	st.replaceModelEntries(mk(more...))
	if cur() != "m-100" {
		t.Fatalf("after growth highlighted %s", cur())
	}
	if top, end := st.modelNav.window(len(st.visibleModels()), st.modelListRows()); st.modelNav.sel < top || st.modelNav.sel >= end {
		t.Fatalf("selection scrolled out of view: %d [%d,%d)", st.modelNav.sel, top, end)
	}
	// the highlighted model disappears (access narrowed): the cursor stays in range, near where it was
	st.replaceModelEntries(mk(more[:50]...))
	if st.modelNav.sel >= len(st.visibleModels()) {
		t.Fatalf("selection past the end: %d", st.modelNav.sel)
	}
	// narrowing with a search active keeps working
	st.modelNav.filter = "m-04"
	st.replaceModelEntries(mk(more...))
	if v := st.visibleModels(); len(v) != 10 {
		t.Fatalf("filtered rows = %d", len(v))
	}
}
