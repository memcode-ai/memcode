package vxui

import (
	"context"
	"encoding/json"
	stdruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/memcode-ai/vaxis/ui"

	"github.com/memcode-ai/memcode/internal/agent/runtime"
	"github.com/memcode-ai/memcode/internal/sleep"
)

// TestStatusStripHiddenWhilePrompting locks the fix for the misleading "Thinking… 51m" clock:
// the live status strip is suppressed whenever a question or approval card is awaiting the user,
// because the turn is blocked on input, not computing.
func TestStatusStripHiddenWhilePrompting(t *testing.T) {
	s := &appState{}
	if !s.statusStripVisible() {
		t.Fatal("status strip should show when nothing is awaiting the user")
	}
	s.pending = &runtime.ApprovalRequest{} // an approval card is up
	if s.statusStripVisible() {
		t.Fatal("status strip must be hidden while an approval card awaits the user")
	}
	s.pending = nil
	s.askReq = &runtime.AskRequest{} // an AskUserQuestion is up
	if s.statusStripVisible() {
		t.Fatal("status strip must be hidden while a question awaits the user")
	}
}

// cacheHitRate is the footer/status cache-hit % — read/(input+read+write), div-by-zero-safe.
func TestCacheHitRate(t *testing.T) {
	cases := []struct {
		in, read, write int
		want            float64
	}{
		{0, 0, 0, 0},             // nothing cached → 0, no divide-by-zero
		{50, 0, 0, 0},            // no cache reads → 0%
		{100, 0, 10000, 0},       // Anthropic cold-cache write → 0%
		{1, 2421, 0, 99.9587},    // Gemini/OpenAI warm cache
		{12, 93571, 15693, 85.6}, // Anthropic warm cache with cache_write in denominator
		{0, 100, 0, 100},         // fully cached
		{100, 100, 0, 50},        // half
	}
	for _, c := range cases {
		got := cacheHitRate(c.in, c.read, c.write)
		if got < c.want-0.05 || got > c.want+0.05 {
			t.Errorf("cacheHitRate(in=%d, read=%d, write=%d) = %.4f, want ~%.4f", c.in, c.read, c.write, got, c.want)
		}
	}
}

// ctxPercent is the footer context-fill % — tokens*100/window, div-by-zero-safe,
// deliberately unclamped above 100 (an honest overflow warning).
func TestCtxPercent(t *testing.T) {
	cases := []struct{ tokens, window, want int }{
		{0, 0, 0},               // window unknown → 0, no divide-by-zero
		{5000, 0, 0},            // window unknown even with tokens
		{0, 100000, 0},          // no call yet
		{34000, 100000, 34},     // ordinary fill
		{80000, 100000, 80},     // the warn threshold boundary
		{1200000, 1000000, 120}, // over the window → >100, unclamped
	}
	for _, c := range cases {
		if got := ctxPercent(c.tokens, c.window); got != c.want {
			t.Errorf("ctxPercent(tokens=%d, window=%d) = %d, want %d", c.tokens, c.window, got, c.want)
		}
	}
}

func TestFormatTurnEndLine(t *testing.T) {
	ts := time.Date(2026, 11, 29, 12, 46, 0, 0, time.Local)
	if got := formatTurnEndLine(2*time.Minute+34*time.Second, ts, "Gemini 4 Hydrogen", "medium effort"); got != "⇄ 2m 34s · 12:46 · gemini 4 hydrogen · medium effort" {
		t.Fatalf("got %q", got)
	}
	tsEvening := time.Date(2026, 11, 29, 22, 5, 0, 0, time.Local)
	if got := formatTurnEndLine(8*time.Second, tsEvening, "Sonnet 5", ""); got != "⇄ 8s · 22:05 · sonnet 5" {
		t.Fatalf("got %q", got)
	}
	if got := formatTurnEndLine(1*time.Hour+12*time.Minute+8*time.Second, ts, "Opus 5.5", "high effort"); got != "⇄ 1h 12m 8s · 12:46 · opus 5.5 · high effort" {
		t.Fatalf("got %q", got)
	}
}

func TestStatusRowModeLabel(t *testing.T) {
	st, _, _, _ := newRecRunnerCapture(t)
	st.setBusy(runtime.OwnerTurn)
	defer st.setBusy(runtime.OwnerNone)

	rowText := func() string {
		rt := st.statusRow().(ui.RichText)
		var b strings.Builder
		for _, sp := range rt.Spans {
			b.WriteString(sp.Text)
		}
		return b.String()
	}

	if got := rowText(); !strings.Contains(got, "Thinking…") {
		t.Fatalf("normal turn status = %q, want Thinking…", got)
	}

	st.turnResearch = true
	if got := rowText(); !strings.Contains(got, "Researching…") || strings.Contains(got, "Thinking…") {
		t.Fatalf("research turn status = %q, want Researching…", got)
	}
	st.turnResearch = false

	st.w.sess.EnterPlan(context.Background(), runtime.WithTask("test"))
	if got := st.modeLabel(); got != "plan" {
		t.Fatalf("modeLabel in plan mode = %q, want plan", got)
	}
	if got := rowText(); !strings.Contains(got, "Planning…") || strings.Contains(got, "Thinking…") {
		t.Fatalf("plan turn status = %q, want Planning…", got)
	}

	st.w.sess.SetCompactionStateForTest(runtime.CompactionStatus{Phase: runtime.CompactionRunning, Stage: 1, TotalStages: 1})
	if got := rowText(); !strings.Contains(got, "Compacting context…") {
		t.Fatalf("single-stage compacting status = %q, want Compacting context…", got)
	}
	st.w.sess.SetCompactionStateForTest(runtime.CompactionStatus{Phase: runtime.CompactionRunning, Stage: 2, TotalStages: 3})
	if got := rowText(); !strings.Contains(got, "Compacting context (2/3)…") {
		t.Fatalf("multi-stage compacting status = %q, want Compacting context (2/3)…", got)
	}
	st.w.sess.SetCompactionStateForTest(runtime.CompactionStatus{Phase: runtime.CompactionCompleted})
	st.w.sess.ExitPlan(context.Background(), false)

	st.w.sess.EnterResearch(context.Background(), "investigate latency")
	defer st.w.sess.ExitPlan(context.Background(), false)
	if got := st.modeLabel(); got != "research" {
		t.Fatalf("modeLabel in research mode = %q, want research", got)
	}
	if got := rowText(); !strings.Contains(got, "Researching…") || strings.Contains(got, "Thinking…") {
		t.Fatalf("research mode status (even on continuation without turnResearch flag) = %q, want Researching…", got)
	}
	st.w.sess.SetStreamIdleForTest(2*time.Minute + time.Second)
	if got := rowText(); !strings.Contains(got, "Still researching…") {
		t.Fatalf("research mode status after >2m stream silence = %q, want Still researching…", got)
	}
	st.w.sess.SetStreamIdleForTest(0)
	if got := rowText(); !strings.Contains(got, "Researching…") || strings.Contains(got, "Still researching…") {
		t.Fatalf("research mode status after stream activity resumes = %q, want Researching…", got)
	}
}

func TestQueuedRowsDeriveDirectlyFromRuntimeState(t *testing.T) {
	st, _, _, _ := newRecRunnerCapture(t)
	st.width = 100

	renderQueued := func() string {
		var b strings.Builder
		for _, w := range st.queuedRows() {
			if rt, ok := w.(ui.RichText); ok {
				for _, sp := range rt.Spans {
					b.WriteString(sp.Text)
				}
				b.WriteByte('\n')
			}
		}
		return b.String()
	}

	// Scheduler-queued requests render during a busy turn without touching st.todos.
	st.setBusy(runtime.OwnerTurn)
	st.queued = []string{"fix the spinner label"}
	if got := renderQueued(); !strings.Contains(got, "fix the spinner label") || !strings.Contains(got, "ctrl+enter to send now") {
		t.Fatalf("queuedRows(busy) = %q", got)
	}
	if len(st.todos) != 0 {
		t.Fatalf("queued requests must not pollute st.todos, got %+v", st.todos)
	}

	// Once drained/idle, queuedRows disappears cleanly.
	st.queued = nil
	st.setBusy(runtime.OwnerNone)
	if got := st.queuedRows(); len(got) != 0 {
		t.Fatalf("expected no queuedRows when idle and empty, got %d", len(got))
	}

	// Plan-deferred requests render directly from session.PlanDeferredTitles() without touching st.todos.
	st.w.sess.DeferWhilePlanning("check on the CI job", "Check on the CI job")
	if got := renderQueued(); !strings.Contains(got, "Check on the CI job") || !strings.Contains(got, "queued to run after the plan") {
		t.Fatalf("queuedRows(planDeferred) = %q", got)
	}
	if len(st.todos) != 0 {
		t.Fatalf("plan-deferred requests must not pollute st.todos, got %+v", st.todos)
	}
	st.w.sess.DrainPlanDeferred()
	if got := st.queuedRows(); len(got) != 0 {
		t.Fatalf("expected no queuedRows after DrainPlanDeferred, got %d", len(got))
	}
}

func TestFooterDisplaysMonitorsSeparatelyFromShells(t *testing.T) {
	if stdruntime.GOOS == "windows" {
		t.Skip("unix shell fixture")
	}
	t.Setenv("MEMCODE_SANDBOX", "0")
	st, _, _, _ := newRecRunnerCapture(t)
	st.width = 120
	defer st.w.sess.KillAllJobs()

	// Start 1 background shell and 2 monitors via tools.
	_ = st.w.sess.RunShellLine(context.Background(), "$ sleep 30 &")
	for _, desc := range []string{"Watch CI", "Watch logs"} {
		raw, _ := json.Marshal(map[string]any{
			"command":     "sleep 30",
			"description": desc,
		})
		_ = st.w.sess.MonitorForTest(context.Background(), raw)
	}

	rt := st.footerRow().(ui.RichText)
	var b strings.Builder
	for _, sp := range rt.Spans {
		b.WriteString(sp.Text)
	}
	footer := b.String()
	if !strings.Contains(footer, "1 shell") || !strings.Contains(footer, "2 monitors") {
		t.Fatalf("footer must display shells and monitors separately, got: %q", footer)
	}
}

func TestFooterAwakeIndicatorReflectsSleepInhibitionState(t *testing.T) {
	st, _, _, _ := newRecRunnerCapture(t)
	st.width = 120
	defer st.w.sess.CloseSleepInhibitor()

	fake := sleep.NewFakeInhibitor()
	power := sleep.PowerAC
	st.w.sess.ConfigureSleep(sleep.Options{
		Inhibitor:    fake,
		Power:        func() sleep.PowerSource { return power },
		Mode:         sleep.ModeAC,
		PollInterval: -1,
	})

	renderFooter := func() string {
		rt := st.footerRow().(ui.RichText)
		var b strings.Builder
		for _, sp := range rt.Spans {
			b.WriteString(sp.Text)
		}
		return b.String()
	}

	// Idle: no "awake" indicator.
	if got := renderFooter(); strings.Contains(got, "awake") {
		t.Fatalf("idle footer must not show awake indicator: %q", got)
	}

	// Active work on AC: shows "awake".
	workCtx, endWork := st.w.sess.BeginSleepWork(context.Background(), "turn")
	if got := renderFooter(); !strings.Contains(got, " · awake · ") {
		t.Fatalf("active footer must show minimal 'awake' segment: %q", got)
	}

	// Waiting on user input: indicator disappears immediately.
	endWait := st.w.sess.SleepController().BeginUserWait(workCtx)
	if got := renderFooter(); strings.Contains(got, "awake") {
		t.Fatalf("footer must hide 'awake' while waiting solely on user input: %q", got)
	}
	endWait()
	if got := renderFooter(); !strings.Contains(got, " · awake · ") {
		t.Fatalf("footer must restore 'awake' when work resumes: %q", got)
	}

	// Battery in default AC mode: indicator disappears.
	power = sleep.PowerBattery
	st.w.sess.SleepController().RefreshPower()
	if got := renderFooter(); strings.Contains(got, "awake") {
		t.Fatalf("footer must hide 'awake' on battery in AC mode: %q", got)
	}

	endWork()
}
