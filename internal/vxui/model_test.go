package vxui

import (
	"strings"
	"testing"
)

// TestModelPickerRowsByokColumn locks the selector's byok tag: a trailing tag
// ONLY on models served by a vendor the user brought a key for — aligned as a
// straight column across rows, absent entirely when no entry is keyed.
func TestModelPickerRowsByokColumn(t *testing.T) {
	entries := []modelEntry{
		{label: "haiku", name: "Haiku 5", window: 1_000_000},
		{label: "sonnet", name: "Sonnet 5", desc: "Everyday Claude", window: 1_000_000, byok: true},
		{label: "terra", name: "GPT-5.6 Terra", desc: "Everyday OpenAI", window: 400_000},
		{label: "kimi-k3", name: "Kimi K3", desc: "Moonshot flagship", window: 1_000_000, byok: true},
	}
	rows := modelPickerRows(entries, "", "")
	if len(rows) != len(entries) {
		t.Fatalf("rows = %d, want %d", len(rows), len(entries))
	}
	for i, wantTag := range map[int]bool{0: false, 1: true, 2: false, 3: true} {
		if got := strings.HasSuffix(rows[i], "byok"); got != wantTag {
			t.Errorf("row %d byok tag = %v, want %v: %q", i, got, wantTag, rows[i])
		}
	}
	// The tag is a straight column: both byok rows end at the same width.
	if len(rows[1]) != len(rows[3]) {
		t.Errorf("byok column must align: %q (%d) vs %q (%d)", rows[1], len(rows[1]), rows[3], len(rows[3]))
	}

	// No keyed entries → no byok column anywhere (layout identical to pre-BYOK).
	for i := range entries {
		entries[i].byok = false
	}
	for _, row := range modelPickerRows(entries, "", "") {
		if strings.Contains(row, "byok") {
			t.Errorf("unkeyed picker must not render a byok tag: %q", row)
		}
	}
}

// TestEndpointPickerRows locks the endpoint-mode /model layout: no Automatic
// row (the endpoint has none — entries simply never include it), model ids as
// both name and pin value, the window column blank for uncataloged local
// models, and the trailing free-text row rendered as the typing entry.
func TestEndpointPickerRows(t *testing.T) {
	entries := []modelEntry{
		{label: "mistral:latest", name: "mistral:latest"},
		{label: "sonnet", name: "sonnet", window: 1_000_000},
		{freeText: true},
	}
	rows := modelPickerRows(entries, "mistral:latest", "")
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	for _, r := range rows {
		if strings.Contains(r, "Automatic") {
			t.Errorf("endpoint picker must have NO Automatic row: %q", r)
		}
	}
	if !strings.Contains(rows[0], "mistral:latest ✔") {
		t.Errorf("current endpoint model must carry the ✔: %q", rows[0])
	}
	// Uncataloged model: blank window column (no made-up number).
	if strings.Contains(rows[0], "K") || strings.Contains(rows[0], "M") {
		t.Errorf("uncataloged model must show no window: %q", rows[0])
	}
	// Cataloged id served locally still shows its real window.
	if !strings.Contains(rows[1], "1M") {
		t.Errorf("cataloged id must show its window: %q", rows[1])
	}
	if !strings.Contains(rows[2], "Type a model id…") {
		t.Errorf("free-text row missing: %q", rows[2])
	}
	if strings.Contains(rows[2], "✔") {
		t.Errorf("free-text row can never be current: %q", rows[2])
	}
}

// TestCostShowsUSD pins the /cost display rule: hosted always prices; a custom
// endpoint prices only cataloged models — uncataloged local ids show token
// counts, never a defaults-card fabrication.
func TestCostShowsUSD(t *testing.T) {
	if !costShowsUSD(false, "openhermes:latest") {
		t.Error("hosted sessions always show $ (the gateway meters for real)")
	}
	if costShowsUSD(true, "openhermes:latest") {
		t.Error("uncataloged endpoint model must hide $")
	}
	if !costShowsUSD(true, "sonnet") {
		t.Error("a cataloged id behind a local endpoint has a real rate card — show $")
	}
	if costShowsUSD(true, "") {
		t.Error("no model resolved yet must hide $ in endpoint mode")
	}
}

// TestModelPickerRowsNonASCIIAlignment: column widths and pads must both be
// rune-based — a byte-measured width for a non-ASCII name ("ministral-3b-instruct"
// is fine, "übermodel-α" is not) over-padded and sheared every column to its
// right. Lock that the price/window columns end at the same rune offset on
// ASCII and non-ASCII rows alike.
func TestModelPickerRowsNonASCIIAlignment(t *testing.T) {
	entries := []modelEntry{
		{label: "sonnet", name: "plain-model-xxxxxxxxxxxxxx", desc: "ascii row", window: 1_000_000, source: "gateway"},
		{label: "sonnet", name: "übermodel-αβγ-xxxxxxxxxxxxx", desc: "unicode row", window: 500_000, source: "claude-sub"},
	}
	rows := modelPickerRows(entries, "", "")
	if len([]rune(rows[0])) != len([]rune(rows[1])) {
		t.Fatalf("window column sheared across ASCII vs non-ASCII rows:\n%s (%d runes)\n%s (%d runes)",
			rows[0], len([]rune(rows[0])), rows[1], len([]rune(rows[1])))
	}
	if strings.Contains(rows[0], "ascii row") || strings.Contains(rows[1], "unicode row") {
		t.Fatalf("generic marketing descriptions must be replaced by price columns:\n%s\n%s", rows[0], rows[1])
	}
}

func TestModelPickerSortAndPricingColumns(t *testing.T) {
	entries := []modelEntry{
		{label: "unknown-local", name: "Unknown Local", window: 128_000},
		{label: "opus", name: "Opus 5.5", desc: "Marketing blurb", window: 1_000_000},
		{label: "astra", name: "GPT-6.2 Astra", desc: "Marketing blurb", window: 1_050_000},
		{label: "sonnet", name: "Sonnet 5.5", desc: "Marketing blurb", window: 1_000_000},
		{label: "luna", name: "GPT-6 Luna", desc: "Marketing blurb", window: 1_050_000},
		{label: "haiku", name: "Haiku 5.5", desc: "Marketing blurb", window: 1_000_000},
		{label: "terra", name: "GPT-6.1 Terra", desc: "Marketing blurb", window: 1_050_000},
		{freeText: true},
	}
	sorted := sortModelEntries(entries)
	// Grouped by family (Claude first, then OpenAI), cheapest to most expensive within each family,
	// unknown pricing at the bottom, freeText last.
	wantOrder := []string{"haiku", "sonnet", "opus", "luna", "terra", "astra", "unknown-local", ""}
	for i, want := range wantOrder {
		if sorted[i].label != want {
			t.Fatalf("sorted[%d].label = %q, want %q (full=%+v)", i, sorted[i].label, want, sorted)
		}
	}

	hdr := modelPickerHeader(sorted)
	for _, col := range []string{"Model", "Input", "Cache", "Output", "Context"} {
		if !strings.Contains(hdr, col) {
			t.Errorf("header %q missing column %q", hdr, col)
		}
	}

	rows := modelPickerRows(sorted, "sonnet", "")
	if !strings.Contains(rows[1], "Sonnet 5.5 ✔") {
		t.Errorf("current selection indicator missing on sonnet row: %q", rows[1])
	}
	for _, r := range rows[:6] {
		if !strings.Contains(r, "$") || strings.Contains(r, "Marketing blurb") {
			t.Errorf("expected $ pricing and no marketing description in row: %q", r)
		}
	}
}

// One model several sources can serve is one row per source, each naming the
// model's provider and the source it binds to; the ✔ marks only the session's
// bound source.
func TestSelectorRowsShowProviderAndSource(t *testing.T) {
	entries := []modelEntry{
		{label: "opus", name: "Opus 5.5", window: 1_000_000, source: "gateway"},
		{label: "opus", name: "Opus 5.5", window: 1_000_000, source: "claude-sub"},
		{label: "terra", name: "GPT-6.1 Terra", window: 1_050_000, source: "codex"},
	}
	hdr := modelPickerHeader(entries)
	for _, col := range []string{"Model", "Provider", "Source"} {
		if !strings.Contains(hdr, col) {
			t.Errorf("header %q missing %q", hdr, col)
		}
	}
	rows := modelPickerRows(entries, "opus", "claude-sub")
	if !strings.Contains(rows[0], "anthropic") || !strings.Contains(rows[0], "gateway") || strings.Contains(rows[0], "✔") {
		t.Errorf("gateway opus row = %q, want provider+source and no ✔", rows[0])
	}
	if !strings.Contains(rows[1], "claude-sub") || !strings.Contains(rows[1], "✔") {
		t.Errorf("bound opus row = %q, want claude-sub ✔", rows[1])
	}
	if !strings.Contains(rows[2], "openai") || !strings.Contains(rows[2], "codex") {
		t.Errorf("terra row = %q", rows[2])
	}
	// Signed out (no sources): no provider/source columns at all.
	for _, r := range modelPickerRows([]modelEntry{{label: "opus", name: "Opus 5.5"}}, "", "") {
		if strings.Contains(r, "gateway") {
			t.Errorf("sourceless row grew a source: %q", r)
		}
	}
}
