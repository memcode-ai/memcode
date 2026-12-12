package runtime

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	stdruntime "runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/sleep"
	"github.com/memcode-ai/memcode/internal/wire"
)

func attachFakeSleep(s *Session) *sleep.FakeInhibitor {
	fake := sleep.NewFakeInhibitor()
	s.ConfigureSleep(sleep.Options{
		Inhibitor:    fake,
		Power:        func() sleep.PowerSource { return sleep.PowerAC },
		Mode:         sleep.ModeAC,
		PollInterval: -1,
	})
	return fake
}

// TestSchedulerAndSessionPreserveSleepAcrossTaskTransitionsCompactionAndSubagents
// verifies that queued tasks, compaction, parallel tools, and subagents share a
// single session-level inhibitor with zero drop/re-acquire gaps.
func TestSchedulerAndSessionPreserveSleepAcrossTaskTransitionsCompactionAndSubagents(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st := openTestStore(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("beta"), 0o644); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	var sawActiveDuringLLM atomic.Bool
	var sess *Session
	prov := &funcProvider{fn: func(_ context.Context, r wire.Request) (wire.Response, error) {
		if sess.SleepInhibited() {
			sawActiveDuringLLM.Store(true)
		}
		n := calls.Add(1)
		// First call of turn 1 fans out 2 parallel explore subagents + 2 parallel file reads.
		if n == 1 {
			return wire.Response{
				StopReason: "tool_use",
				Blocks: []wire.Block{
					{Type: "tool_use", ID: "e1", Name: tools.Explore, Input: json.RawMessage(`{"question":"what is in a.txt?"}`)},
					{Type: "tool_use", ID: "e2", Name: tools.Explore, Input: json.RawMessage(`{"question":"what is in b.txt?"}`)},
					{Type: "tool_use", ID: "r1", Name: tools.ReadFile, Input: json.RawMessage(`{"path":"a.txt"}`)},
					{Type: "tool_use", ID: "r2", Name: tools.ReadFile, Input: json.RawMessage(`{"path":"b.txt"}`)},
				},
			}, nil
		}
		return wire.Response{
			StopReason: "end_turn",
			Blocks:     []wire.Block{{Type: "text", Text: "done step"}},
		}, nil
	}}

	sess = newSess(st, prov, root, "sonnet", permissions.ModeAuto, io.Discard)
	defer sess.CloseSleepInhibitor()
	fake := attachFakeSleep(sess)

	sched := NewScheduler(ctx, nil, time.Now)
	sched.SetSleepController(sess.SleepController())
	chat := sess.StartChat(ctx)
	defer sess.EndChat(ctx)

	// Submit task 1 -> starts immediately and acquires the ONE session assertion.
	d1 := sched.Accept("first task", GateInput{})
	if d1.Kind != DecisionStarted {
		t.Fatalf("d1 = %v, want DecisionStarted", d1.Kind)
	}
	if !sess.SleepInhibited() || fake.AcquireCount() != 1 {
		t.Fatalf("after Accept(task1): inhibited=%v acquires=%d", sess.SleepInhibited(), fake.AcquireCount())
	}

	// Queue task 2 explicitly (`>`) while task 1 is active so it stays queued behind tx1.
	d2 := sched.Accept(">second queued task", GateInput{})
	if d2.Kind != DecisionQueued {
		t.Fatalf("d2 = %v, want DecisionQueued", d2.Kind)
	}

	// Execute task 1 (which spawns 2 subagents + 2 parallel tools), then Finish -> promotes task 2.
	tx1, txCtx1, ok := sched.TakeActive()
	if !ok {
		t.Fatal("expected active tx1")
	}
	sess.RunTransaction(txCtx1, chat, tx1)
	if !sched.Finish(TransactionResult{State: TxCompleted}) {
		t.Fatal("expected Finish(tx1) to promote tx2")
	}

	// Assertion MUST still be continuously held across the tx1 -> tx2 boundary without releasing!
	if !sess.SleepInhibited() || fake.AcquireCount() != 1 || fake.ReleaseCount() != 0 {
		t.Fatalf("across tx1->tx2 transition: inhibited=%v acquires=%d releases=%d",
			sess.SleepInhibited(), fake.AcquireCount(), fake.ReleaseCount())
	}

	// Run manual /compact between turns while tx2 is promoted -> still preserved continuously.
	chat.messages = append(chat.messages,
		wire.Message{Role: "user", Blocks: []wire.Block{{Type: "text", Text: strings.Repeat("old context ", 200)}}},
		wire.Message{Role: "assistant", Blocks: []wire.Block{{Type: "text", Text: "ack"}}},
	)
	_ = sess.Compact(ctx, chat)

	// Execute task 2 and finish with empty queue -> assertion releases cleanly.
	tx2, txCtx2, ok := sched.TakeActive()
	if !ok {
		t.Fatal("expected active tx2")
	}
	sess.RunTransaction(txCtx2, chat, tx2)
	if sched.Finish(TransactionResult{State: TxCompleted}) {
		t.Fatal("expected empty queue after tx2")
	}

	if !sawActiveDuringLLM.Load() {
		t.Fatal("expected sleep inhibition to be active during LLM calls")
	}
	if sess.SleepInhibited() {
		t.Fatal("expected sleep inhibition released once queue drained")
	}
	if fake.AcquireCount() != 1 || fake.ReleaseCount() != 1 || fake.MaxConcurrent() != 1 {
		t.Fatalf("expected exactly 1 continuous assertion across tasks+subagents+compaction: acquires=%d releases=%d maxConc=%d",
			fake.AcquireCount(), fake.ReleaseCount(), fake.MaxConcurrent())
	}
}

// TestSessionReleasesSleepWhileWaitingSolelyOnUserInput verifies that ask_user
// and approval prompts release sleep prevention when no other qualifying work is
// running, but keep sleep prevented if a concurrent tool or monitor is active.
func TestSessionReleasesSleepWhileWaitingSolelyOnUserInput(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	root := t.TempDir()

	var step atomic.Int32
	prov := &funcProvider{fn: func(_ context.Context, _ wire.Request) (wire.Response, error) {
		switch step.Add(1) {
		case 1:
			return wire.Response{
				StopReason: "tool_use",
				Blocks: []wire.Block{
					{Type: "tool_use", ID: "q1", Name: tools.AskUser, Input: json.RawMessage(`{"question":"Which option?","options":[{"label":"A"},{"label":"B"}]}`)},
				},
			}, nil
		case 2:
			return wire.Response{
				StopReason: "tool_use",
				Blocks: []wire.Block{
					{Type: "tool_use", ID: "e1", Name: tools.EditFile, Input: json.RawMessage(`{"path":"out.txt","old_string":"","new_string":"hi"}`)},
				},
			}, nil
		default:
			return wire.Response{
				StopReason: "end_turn",
				Blocks:     []wire.Block{{Type: "text", Text: "all done"}},
			}, nil
		}
	}}

	s := newSess(st, prov, root, "sonnet", permissions.ModeAsk, io.Discard)
	defer s.CloseSleepInhibitor()
	fake := attachFakeSleep(s)

	var activeDuringAsk, activeDuringApprove bool
	s.ask = func(_ context.Context, _ AskRequest) AskResponse {
		activeDuringAsk = s.SleepInhibited()
		return AskResponse{Answer: "A"}
	}
	s.approve = func(_ context.Context, _ ApprovalRequest) ApprovalDecision {
		activeDuringApprove = s.SleepInhibited()
		return ApprovalDecision{Allow: true}
	}

	if _, err := s.Run(ctx, "build feature"); err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	if activeDuringAsk {
		t.Fatal("sleep prevention must be released while blocked solely on ask_user")
	}
	if activeDuringApprove {
		t.Fatal("sleep prevention must be released while blocked solely on approval")
	}
	if s.SleepInhibited() {
		t.Fatal("sleep prevention must be released when Run completes")
	}
	// Run acquired before step 1 -> released at ask_user -> re-acquired after ask_user ->
	// released at approve -> re-acquired after approve -> released at Run completion = 3 cycles.
	if fake.AcquireCount() != 3 || fake.ReleaseCount() != 3 {
		t.Fatalf("expected 3 acquire/release cycles around 2 HITL prompts, got acquires=%d releases=%d",
			fake.AcquireCount(), fake.ReleaseCount())
	}
}

// TestQualifyingMonitorsHoldSleepWhileUnboundedShellsDoNot verifies that bounded
// monitors hold sleep prevention (even while foreground waits on user input or
// sits idle) and release on completion/cancel, whereas detached background shells
// (`$ cmd &`) do not hold sleep open indefinitely.
func TestQualifyingMonitorsHoldSleepWhileUnboundedShellsDoNot(t *testing.T) {
	if stdruntime.GOOS == "windows" {
		t.Skip("unix shell fixture")
	}
	t.Setenv("MEMCODE_SANDBOX", "0")

	ctx := context.Background()
	st := openTestStore(t)
	root := t.TempDir()
	s := newSess(st, &captureProvider{}, root, "sonnet", permissions.ModeAuto, io.Discard)
	defer s.CloseSleepInhibitor()
	chat := s.StartChat(ctx)
	defer s.EndChat(ctx)
	_ = chat
	fake := attachFakeSleep(s)

	// 1. Detached background shell (`$ sleep 30 &`) must NOT hold sleep indefinitely.
	_ = s.RunShellLine(ctx, "$ sleep 30 &")
	if s.SleepInhibited() || fake.AcquireCount() != 0 {
		t.Fatalf("unbounded background shell must not hold sleep inhibitor: inhibited=%v acquires=%d",
			s.SleepInhibited(), fake.AcquireCount())
	}

	// 2. Qualifying bounded monitor DOES hold sleep while idle in the background.
	raw, _ := json.Marshal(map[string]any{
		"command":     "sleep 30",
		"description": "Watch CI pipeline",
		"timeout_ms":  60000,
	})
	out := s.MonitorForTest(ctx, raw)
	if !strings.Contains(out, "started monitor m1") {
		t.Fatalf("unexpected monitor start output: %q", out)
	}
	if !s.SleepInhibited() || fake.AcquireCount() != 1 {
		t.Fatalf("running monitor must hold sleep inhibitor: inhibited=%v acquires=%d",
			s.SleepInhibited(), fake.AcquireCount())
	}

	// 3. Even if a foreground prompt blocks on user input while the monitor runs,
	// sleep stays inhibited until the monitor is stopped.
	turnCtx, endTurn := s.BeginSleepWork(ctx, "turn")
	endWait := s.beginUserWait(turnCtx)
	if !s.SleepInhibited() {
		t.Fatal("sleep must remain inhibited while monitor m1 is active despite foreground user wait")
	}

	// 4. Stopping monitor m1 while foreground still waits solely on user input releases immediately.
	_ = s.KillJobArg("m1")
	if s.SleepInhibited() {
		t.Fatal("stopping the lone active monitor while waiting on user input must release sleep")
	}
	endWait()
	endTurn()
	if s.SleepInhibited() {
		t.Fatal("expected idle after turn ended")
	}

	// 5. Finite monitor natural exit -> DrainMonitorReports handoff into Scheduler turn
	// preserves the sleep assertion continuously with zero gap, then releases.
	schedCtx, schedCancel := context.WithCancel(ctx)
	defer schedCancel()
	sched := NewScheduler(schedCtx, nil, time.Now)
	sched.SetSleepController(s.SleepController())

	acquiresBefore := fake.AcquireCount()
	rawFinite, _ := json.Marshal(map[string]any{
		"command":     "echo deploy-ready",
		"description": "Watch deploy",
		"timeout_ms":  10000,
	})
	if out2 := s.MonitorForTest(ctx, rawFinite); !strings.Contains(out2, "started monitor") {
		t.Fatalf("unexpected finite monitor start: %q", out2)
	}
	deadline := time.Now().Add(3 * time.Second)
	for !s.HasPendingMonitorReports() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !s.HasPendingMonitorReports() {
		t.Fatal("expected finite monitor to buffer report")
	}
	// Wait until terminal state is recorded too.
	for len(s.RunningMonitors()) > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !s.SleepInhibited() {
		t.Fatal("monitor handoff grace must keep sleep inhibited until terminal batch drains")
	}

	_, endHandoff := s.BeginSleepRootWork(ctx, "monitor-handoff")
	reports := s.DrainMonitorReports()
	if len(reports) == 0 || !reports[0].Done {
		endHandoff()
		t.Fatalf("expected terminal monitor report, got %+v", reports)
	}
	sched.Accept(reports[0].PromptText, GateInput{Internal: true})
	endHandoff()

	if !s.SleepInhibited() || fake.AcquireCount() != acquiresBefore+1 {
		t.Fatalf("expected 1 continuous acquire across monitor exit -> scheduler wakeup: inhibited=%v acquiresDelta=%d",
			s.SleepInhibited(), fake.AcquireCount()-acquiresBefore)
	}
	tx, txCtx, ok := sched.TakeActive()
	if !ok {
		t.Fatal("expected active wakeup tx")
	}
	s.RunTransaction(txCtx, chat, tx)
	sched.Finish(TransactionResult{State: TxCompleted})
	if s.SleepInhibited() {
		t.Fatal("expected sleep released after wakeup turn completed")
	}
}

// TestSchedulerCancelReleasesSleepImmediately verifies cancellation cleans up the lease.
func TestSchedulerCancelReleasesSleepImmediately(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st := openTestStore(t)
	s := newSess(st, &captureProvider{}, t.TempDir(), "sonnet", permissions.ModeAuto, io.Discard)
	defer s.CloseSleepInhibitor()
	fake := attachFakeSleep(s)

	sched := NewScheduler(ctx, nil, time.Now)
	sched.SetSleepController(s.SleepController())

	sched.Accept("long overnight job", GateInput{})
	sched.Accept(">second job", GateInput{})
	if !s.SleepInhibited() {
		t.Fatal("expected inhibited after Accept")
	}
	if !sched.Cancel() {
		t.Fatal("expected Cancel to return true")
	}
	if s.SleepInhibited() || fake.ReleaseCount() != 1 {
		t.Fatalf("Cancel must release sleep immediately: inhibited=%v releases=%d", s.SleepInhibited(), fake.ReleaseCount())
	}
}
