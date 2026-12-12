package runtime

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/agent/tools"
	"github.com/memcode-ai/memcode/internal/store"
	"github.com/memcode-ai/memcode/internal/wire"
)

func TestExplicitQueueStaysQueuedWhileOrdinaryInputSteers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sched := NewScheduler(ctx, nil, time.Now)

	sched.Accept("active work", GateInput{})
	sched.Accept("ordinary correction steers now", GateInput{})
	sched.Accept(">explicit queued follow-up", GateInput{})

	if steers := sched.StageSteers(); len(steers) != 1 || steers[0] != "ordinary correction steers now" {
		t.Fatalf("expected ordinary input staged as steer, got %#v", steers)
	}
	if snap := sched.Snapshot(); len(snap) != 1 || snap[0] != "explicit queued follow-up" {
		t.Fatalf("explicit > item must remain queued for promotion after Finish, got %#v", snap)
	}
	sched.MarkSteersDispatched()
	if pending := sched.PendingSteers(); len(pending) != 0 {
		t.Fatalf("expected 0 pending steers after dispatch, got %#v", pending)
	}
}

type directSteerE2EProvider struct {
	mu       sync.Mutex
	onFirst  func()
	mainReqs []wire.Request
	mainStep int
}

func (p *directSteerE2EProvider) Complete(_ context.Context, r wire.Request) (wire.Response, error) {
	if r.Mode != "chat" {
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: "{}"}}}, nil
	}
	p.mu.Lock()
	step := p.mainStep
	p.mainStep++
	p.mainReqs = append(p.mainReqs, r)
	p.mu.Unlock()

	if step == 0 {
		if p.onFirst != nil {
			p.onFirst()
		}
		return wire.Response{StopReason: "tool_use", Blocks: []wire.Block{
			{Type: "tool_use", ID: "t1", Name: tools.ListDir, Input: json.RawMessage(`{"path":"."}`)},
		}}, nil
	}
	return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{
		{Type: "text", Text: "completed step"},
	}}, nil
}

// TestDirectSteeringAndExplicitQueueDeliveryNoDuplicate verifies:
//  1. Ordinary mid-turn input steers Turn 1 directly without any relevance-classifier call.
//  2. Explicit `> ...` stays queued out of Turn 1's requests and runs once as Turn 2.
func TestDirectSteeringAndExplicitQueueDeliveryNoDuplicate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	const (
		steerMsg  = "reasoning blocks should also render backticks"
		queuedMsg = "don't render the history on startup"
	)

	sched := NewScheduler(ctx, nil, time.Now)
	prov := &directSteerE2EProvider{
		onFirst: func() {
			sched.Accept(steerMsg, GateInput{})
			sched.Accept(">"+queuedMsg, GateInput{})
		},
	}
	s := newSess(st, prov, t.TempDir(), "sonnet", permissions.ModeAuto, io.Discard)
	chat := s.StartChat(ctx)
	defer s.EndChat(ctx)
	s.SetSteerStage(sched.StageSteers, sched.MarkSteersDispatched, sched.UnstageSteers)

	sched.Accept("Add native LaTeX rendering to Markdown pipeline", GateInput{})

	var executedTxTexts []string
	for {
		tx, turnCtx, ok := sched.TakeActive()
		if !ok {
			break
		}
		executedTxTexts = append(executedTxTexts, tx.Text)
		s.RunTransaction(turnCtx, chat, tx)
		if !sched.Finish(TransactionResult{State: TxCompleted}) {
			break
		}
	}

	if len(executedTxTexts) != 2 || executedTxTexts[0] != "Add native LaTeX rendering to Markdown pipeline" || executedTxTexts[1] != queuedMsg {
		t.Fatalf("executed transactions = %#v, want [Turn1, queuedMsg]", executedTxTexts)
	}

	prov.mu.Lock()
	defer prov.mu.Unlock()
	if len(prov.mainReqs) != 3 {
		t.Fatalf("expected 3 main LLM calls, got %d", len(prov.mainReqs))
	}
	turn1Call2 := prov.mainReqs[1]
	sawSteer := false
	for _, m := range turn1Call2.Messages {
		for _, b := range m.Blocks {
			if strings.Contains(b.Text, steerMsg) {
				sawSteer = true
			}
			if strings.Contains(b.Text, queuedMsg) {
				t.Fatalf("queued message leaked into active Turn 1:\n%s", b.Text)
			}
		}
	}
	if !sawSteer {
		t.Fatal("ordinary mid-turn steer was not delivered at the safe boundary")
	}
}

// TestPendingSteerDeliveredBeforeObsoleteNoToolReply verifies that a correction
// arriving while a tool-less reply is in flight prevents finalizing the obsolete
// reply and runs one more call carrying the correction.
func TestPendingSteerDeliveredBeforeObsoleteNoToolReply(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sched := NewScheduler(ctx, nil, time.Now)
	var mainReqs []wire.Request
	prov := provFunc(func(r wire.Request) wire.Response {
		if r.Mode != "chat" {
			return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("{}")}}
		}
		mainReqs = append(mainReqs, r)
		if len(mainReqs) == 1 {
			sched.Accept("Wait — use model-driven tools, not phrase matching", GateInput{})
			return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("Obsolete draft answer")}}
		}
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("Updated answer honoring correction")}}
	})
	s := newSess(st, prov, t.TempDir(), "sonnet", permissions.ModeAuto, io.Discard)
	chat := s.StartChat(ctx)
	defer s.EndChat(ctx)
	s.SetSteerStage(sched.StageSteers, sched.MarkSteersDispatched, sched.UnstageSteers)

	sched.Accept("Design continuation", GateInput{})
	tx, turnCtx, ok := sched.TakeActive()
	if !ok {
		t.Fatal("expected active tx")
	}
	s.RunTransaction(turnCtx, chat, tx)
	sched.Finish(TransactionResult{State: TxCompleted})

	if len(mainReqs) != 2 {
		t.Fatalf("expected 2 calls (obsolete reply intercepted by steer), got %d", len(mainReqs))
	}
	found := false
	for _, m := range mainReqs[1].Messages {
		for _, b := range m.Blocks {
			if strings.Contains(b.Text, "use model-driven tools") {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("second request did not include the steer that arrived during the no-tool call")
	}
}

// TestPendingSteeringPersistedAndRecoveredAcrossRestart verifies that buffered
// steering saved before restart is folded into the first resumed request.
func TestPendingSteeringPersistedAndRecoveredAcrossRestart(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sched := NewScheduler(ctx, nil, time.Now)
	s1 := newSess(st, captureProviderNil{}, root, "sonnet", permissions.ModeAsk, io.Discard)
	s1.SetPendingSteersSnapshot(sched.PendingSteers)
	s1.SetQueueSnapshot(sched.Snapshot)
	chat1 := s1.StartChat(ctx)
	id := s1.SessionID()
	chat1.messages = []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("initial task")}}}
	sched.Accept("initial task", GateInput{})
	sched.Accept("persisted correction across restart", GateInput{})
	sched.Accept(">queued chore after restart", GateInput{})
	s1.PersistPendingInputs(chat1)
	s1.EndChat(ctx)

	var captured []wire.Request
	prov2 := provFunc(func(r wire.Request) wire.Response {
		if r.Mode == "chat" {
			captured = append(captured, r)
		}
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{wire.TextBlock("done")}}
	})
	s2 := newSess(st, prov2, root, "sonnet", permissions.ModeAsk, io.Discard)
	s2.SetResume(id)
	chat2 := s2.StartChat(ctx)
	defer s2.EndChat(ctx)

	if rq := chat2.TakeRecoveredQueue(); len(rq) != 1 || rq[0] != "queued chore after restart" {
		t.Fatalf("recoveredQueue = %#v", rq)
	}
	s2.Submit(ctx, chat2, "continue")
	if len(captured) != 1 {
		t.Fatalf("captured = %d, want 1", len(captured))
	}
	found := false
	for _, m := range captured[0].Messages {
		for _, b := range m.Blocks {
			if strings.Contains(b.Text, "persisted correction across restart") {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("recovered first request omitted persisted steer: %+v", captured[0].Messages)
	}
}
