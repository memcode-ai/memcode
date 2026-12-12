package runtime

import (
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/input"
	"github.com/memcode-ai/memcode/internal/agent/plan"
)

// TestDecideIntake pins the deterministic intake contract: ordinary input starts
// when idle and steers when active (both in chat/apply and during planning) with
// zero LLM relevance-gate latency; explicit `>` queueing and Internal system
// follow-ups stay queued behind the active transaction.
func TestDecideIntake(t *testing.T) {
	base := t0
	recent := base.Add(100 * time.Millisecond) // inside queueCoalesceWindow
	later := base.Add(5 * time.Second)         // outside it

	planning := func(v PlanVerdict, submitEpoch, curEpoch int) GateInput {
		return GateInput{Phase: plan.Researching, Verdict: v, PlanEpoch: submitEpoch, CurrentEpoch: curEpoch}
	}

	cases := []struct {
		name       string
		route      input.Route
		g          GateInput
		hasActive  bool
		queueDepth int
		last, now  time.Time
		want       RouteAction
	}{
		// Ordinary chat & steering.
		{"idle steer starts", input.Steer, GateInput{}, false, 0, base, later, ActStartTurn},
		{"idle queue starts", input.Queue, GateInput{}, false, 0, base, later, ActStartTurn},
		{"active steer steers immediately", input.Steer, GateInput{}, true, 0, base, later, ActSteer},
		{"active explicit queue queues", input.Queue, GateInput{}, true, 0, base, later, ActQueue},
		{"rapid explicit queue burst coalesces", input.Queue, GateInput{}, true, 1, base, recent, ActCoalesce},
		{"internal burst never coalesces", input.Queue, GateInput{Internal: true}, true, 1, base, recent, ActQueue},
		{"slow explicit queue stays separate", input.Queue, GateInput{}, true, 1, base, later, ActQueue},

		// Planning: no relevance gate on ordinary input — starts when idle, steers when active.
		{"planning idle starts without relevance gate", input.Steer, planning(VerdictNone, 0, 3), false, 0, base, later, ActStartTurn},
		{"planning active steers without relevance gate", input.Steer, planning(VerdictNone, 0, 3), true, 0, base, later, ActSteer},
		{"planning explicit queue queues", input.Queue, planning(VerdictNone, 0, 3), true, 0, base, later, ActQueue},
		{"planning explicit separate verdict defers", input.Queue, planning(VerdictSeparate, 3, 3), false, 0, base, later, ActDeferForPlan},
		{"stale separate verdict ignored", input.Queue, planning(VerdictSeparate, 2, 3), false, 0, base, later, ActStartTurn},

		// Busy-collision: an async op owns the surface while the scheduler is idle.
		{"idle + async busy declines", input.Steer, GateInput{Busy: OwnerAsync}, false, 0, base, later, ActRejectBusy},
		{"active + async busy still steers", input.Steer, GateInput{Busy: OwnerAsync}, true, 0, base, later, ActSteer},
		{"idle + turn busy starts", input.Steer, GateInput{Busy: OwnerTurn}, false, 0, base, later, ActStartTurn},
	}
	for _, c := range cases {
		if got := decideIntake(c.route, c.g, c.hasActive, c.queueDepth, c.last, c.now); got != c.want {
			t.Errorf("%s: decideIntake = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestAcceptGateOutcomesMutateNothing(t *testing.T) {
	var s schedState

	d := s.accept(">muse", GateInput{Phase: plan.Researching, Verdict: VerdictSeparate}, t0)
	if d.Kind != DecisionPlanDeferred || s.active != nil || len(s.queue) != 0 {
		t.Fatalf("defer must mutate nothing: %+v", d)
	}
	d = s.accept("hi", GateInput{Busy: OwnerAsync}, t0)
	if d.Kind != DecisionBusyDeclined || s.active != nil || len(s.queue) != 0 {
		t.Fatalf("decline must mutate nothing: %+v", d)
	}
	// Ordinary input while planning starts immediately without awaiting a classifier.
	d = s.accept("do it", GateInput{Phase: plan.Researching}, t0)
	if d.Kind != DecisionStarted || s.active == nil {
		t.Fatalf("planning input must start without relevance gate: %+v", d)
	}
	// Ordinary input while planning is active steers directly.
	d2 := s.accept("actually keep recall model-driven", GateInput{Phase: plan.Researching}, at(1000))
	if d2.Kind != DecisionSteered || len(s.pendingSteers()) != 1 {
		t.Fatalf("active planning input must steer directly: %+v steers=%v", d2, s.pendingSteers())
	}
}

// TestInternalAcceptSkipsFollowupClassification: system-generated accepts (the
// apply instruction, deferred replays) are pre-marked classified so the
// background follow-up classifier never judges them against the active task.
func TestInternalAcceptSkipsFollowupClassification(t *testing.T) {
	var s schedState
	s.accept("the active task", GateInput{}, t0)
	s.accept("Begin implementing the approved plan now, working its steps in order.", GateInput{Internal: true}, at(1000))
	s.accept(">a real user queued follow-up", GateInput{}, at(6000))

	_, _, items := s.pendingClassification()
	if len(items) != 1 || items[0].Text != "a real user queued follow-up" {
		t.Fatalf("only the explicit queued user follow-up may reach pendingClassification, got %+v", items)
	}
}

// TestPlanDrainSinkPolicy pins the one drain policy the three hand-rolled
// loops used to encode separately.
func TestPlanDrainSinkPolicy(t *testing.T) {
	if PlanDrainSink(ExitExecute) != SinkQueueBehind {
		t.Error("execute → queue behind the apply")
	}
	if PlanDrainSink(ExitCancel) != SinkStartNow {
		t.Error("cancel → start now")
	}
	if PlanDrainSink(ExitNewPlan) != SinkCarryForward {
		t.Error("new plan → carry forward")
	}
}
