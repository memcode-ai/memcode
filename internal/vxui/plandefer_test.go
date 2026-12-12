package vxui

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/memcode-ai/vaxis/ui"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/runtime"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/theme"
	"github.com/memcode-ai/memcode/internal/wire"
)

type countingPlanProvider struct {
	relevanceCalls atomic.Int32
}

func (p *countingPlanProvider) Complete(_ context.Context, r wire.Request) (wire.Response, error) {
	if r.Mode == "plan_followup_intent" || r.Mode == "followup_intent" {
		p.relevanceCalls.Add(1)
	}
	return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: "ACKTOKEN"}}}, nil
}

func newPlanGateRunnerWith(t *testing.T, prov provider.ModelProvider) (*appState, *runtime.Session, *recBackend, *ui.Runner) {
	t.Helper()
	theme.Set("aurora")
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	sess := runtime.New(st, llm.NewRunner(prov), t.TempDir(), "fake-model", permissions.ModeAuto, io.Discard)

	var as *appState
	root := &stateCapture{appWidget: appWidget{ctx: context.Background(), sess: sess, themeName: "aurora"}, state: &as}
	app := ui.NewApp(root, ui.WithDynamicPrimaryScreen(), ui.WithTheme(uiTheme(theme.Active().Palette)))
	be := &recBackend{ev: make(chan ui.Event)}
	runner := ui.NewRunner(app, be, nil)
	now := time.Now()
	runner.Start(now)
	_ = runner.HandleFrame(now)
	return as, sess, be, runner
}

func waitFor(t *testing.T, be *recBackend, runner *ui.Runner, now time.Time, cond func() bool) {
	t.Helper()
	for i := 0; i < 200 && !cond(); i++ {
		be.drain()
		_ = runner.HandleFrame(now)
		time.Sleep(10 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("condition never became true; scrollback=%q", be.recorded())
	}
}

// TestSubmitDuringPlanningRoutesDirectlyWithoutRelevanceGate verifies that normal
// user input during planning is delivered directly without a "checking relevance…"
// model call or deferring corrections.
func TestSubmitDuringPlanningRoutesDirectlyWithoutRelevanceGate(t *testing.T) {
	prov := &countingPlanProvider{}
	as, sess, be, runner := newPlanGateRunnerWith(t, prov)
	now := time.Now()
	sess.EnterPlan(context.Background(), runtime.WithTask("migrate the billing service"))

	as.submit("do not build a deterministic phrase matcher; keep recall model-driven")

	waitFor(t, be, runner, now, func() bool {
		return strings.Contains(be.recorded(), "ACKTOKEN") && !as.busy()
	})
	if strings.Contains(be.recorded(), "checking relevance") {
		t.Fatalf("must not emit relevance-gate banner: %q", be.recorded())
	}
	if got := prov.relevanceCalls.Load(); got != 0 {
		t.Fatalf("relevance classifier calls = %d, want 0", got)
	}
	if deferred := sess.DrainPlanDeferred(); len(deferred) != 0 {
		t.Fatalf("ordinary planning correction must never be deferred, got %v", deferred)
	}
}

// TestPlanExecuteDrainsDeferredAfterApply: /execute (planExecute) replays any explicitly
// parked items after the apply instruction.
func TestPlanExecuteDrainsDeferredAfterApply(t *testing.T) {
	prov := &countingPlanProvider{}
	as, sess, be, runner := newPlanGateRunnerWith(t, prov)
	now := time.Now()
	sess.EnterPlan(context.Background(), runtime.WithTask("migrate the billing service"))
	as.submit("draft the plan")
	waitFor(t, be, runner, now, func() bool { return sess.PlanPresentable() && !as.busy() })
	sess.DeferWhilePlanning("check on the CI job", "Check on the CI job")

	as.planExecute()

	if got := sess.DrainPlanDeferred(); len(got) != 0 {
		t.Fatalf("planExecute should have already drained the buffer, got %v", got)
	}
	waitFor(t, be, runner, now, func() bool {
		return !as.busy() && len(as.sched.Snapshot()) == 0
	})
}

func TestPlanCancelDrainsDeferred(t *testing.T) {
	prov := &countingPlanProvider{}
	as, sess, be, runner := newPlanGateRunnerWith(t, prov)
	now := time.Now()
	sess.EnterPlan(context.Background(), runtime.WithTask("migrate the billing service"))
	sess.DeferWhilePlanning("check on the CI job", "Check on the CI job")

	as.planCancel()

	if got := sess.DrainPlanDeferred(); len(got) != 0 {
		t.Fatalf("planCancel should have already drained the buffer, got %v", got)
	}
	waitFor(t, be, runner, now, func() bool {
		return strings.Contains(be.recorded(), "ACKTOKEN")
	})
}

func TestExplicitPlanExitBypassesRelevanceGate(t *testing.T) {
	prov := &countingPlanProvider{}
	as, sess, be, runner := newPlanGateRunnerWith(t, prov)
	sess.EnterPlan(context.Background(), runtime.WithTask("migrate billing"))
	as.submit("Fix the CLI. Leave plan mode and fix it ->\n[pasted #1 1.2KB]")
	waitFor(t, be, runner, time.Now(), func() bool {
		return !as.busy() && strings.Contains(be.recorded(), "ACKTOKEN")
	})
	if sess.Planning() || strings.Contains(be.recorded(), "checking relevance") || len(sess.PlanDeferredTitles()) != 0 {
		t.Fatalf("explicit exit must run outside plan mode: %q", be.recorded())
	}
}

func TestPlanExitIntent(t *testing.T) {
	_ = json.RawMessage(nil)
	for _, tc := range []struct{ input, work string }{
		{"leave plan mode and fix it", "fix it"},
		{"Fix the CLI. Leave plan mode and fix it ->\n[pasted #1 1.2KB]", "Fix the CLI. fix it ->\n[pasted #1 1.2KB]"},
		{"Please cancel plan mode.", ""},
	} {
		if got, ok := planExitIntent(tc.input); !ok || got != tc.work {
			t.Errorf("planExitIntent(%q) = %q, %v; want %q, true", tc.input, got, ok, tc.work)
		}
	}
	for _, input := range []string{`"leave plan mode"`, "how do I leave plan mode?", "leave plan mode on", "fix it\nleave plan mode"} {
		if _, ok := planExitIntent(input); ok {
			t.Errorf("unexpected exit for %q", input)
		}
	}
}

func TestPlanStartCarriesLeftoverDeferred(t *testing.T) {
	prov := &countingPlanProvider{}
	as, sess, be, runner := newPlanGateRunnerWith(t, prov)
	now := time.Now()
	sess.EnterPlan(context.Background(), runtime.WithTask("old task"))
	sess.DeferWhilePlanning("check on the CI job", "Check on the CI job")
	sess.ExitPlan(context.Background(), false)

	as.planStart("new task", false)

	got := sess.DrainPlanDeferred()
	if len(got) != 1 || got[0] != "check on the CI job" {
		t.Fatalf("leftover must be re-parked against the new plan, got %v", got)
	}
	waitFor(t, be, runner, now, func() bool { return !as.busy() })
}
