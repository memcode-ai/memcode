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

// TestRunFollowupClassifierSeparateStaysQueuedSilent verifies that an unrelated follow-up
// (related=false) stays strictly in the scheduler queue, is NOT folded as a steer, and
// produces no informational side-channel injection.
func TestRunFollowupClassifierSeparateStaysQueuedSilent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	prov := toolProvider{`{"items":[{"index":0,"related":false,"title":"Unrelated separate task"}]}`}
	s := newSess(st, prov, t.TempDir(), "sonnet", permissions.ModeAsk, io.Discard)

	sched := NewScheduler(ctx, nil, time.Now)
	kick := make(chan struct{}, 1)
	go s.RunFollowupClassifier(ctx, sched, kick)

	sched.Accept("active work", GateInput{})             // starts the active transaction
	sched.Accept("unrelated separate task", GateInput{}) // queues — the classifier will judge it
	kick <- struct{}{}

	time.Sleep(followupDebounce + 300*time.Millisecond)

	if steers := sched.DrainSteers(); len(steers) != 0 {
		t.Fatalf("a separate follow-up must not be folded as a steer, got %#v", steers)
	}
	if snap := sched.Snapshot(); len(snap) != 1 || snap[0] != "unrelated separate task" {
		t.Fatalf("separate follow-up must remain queued for promotion after Finish, got %#v", snap)
	}
}

// followupE2EProvider drives a full multi-turn Session + Scheduler + RunFollowupClassifier
// scenario to lock mutually exclusive delivery even when the classifier misclassifies a
// "don't do X" message as related=false alongside a related=true message.
type followupE2EProvider struct {
	mu          sync.Mutex
	verdictJSON string
	classified  chan struct{}
	mainReqs    []wire.Request
	mainStep    int
}

func (p *followupE2EProvider) Complete(_ context.Context, r wire.Request) (wire.Response, error) {
	if r.Mode == "followup_intent" {
		select {
		case <-p.classified:
		default:
			close(p.classified)
		}
		return wire.Response{StopReason: "tool_use", Blocks: []wire.Block{
			{Type: "tool_use", Name: "record_followups", ID: "c1", Input: json.RawMessage(p.verdictJSON)},
		}}, nil
	}
	if r.Mode != "chat" {
		// Side-channel classifiers (risk_refine, task_detect, outcome checks) use their own Mode.
		return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{{Type: "text", Text: "{}"}}}, nil
	}

	p.mu.Lock()
	step := p.mainStep
	p.mainStep++
	p.mainReqs = append(p.mainReqs, r)
	p.mu.Unlock()

	if step == 0 {
		// Pause Turn 1 across a read-only tool call until the background classifier finishes,
		// so runLoop hits its safe boundary right after classification.
		<-p.classified
		time.Sleep(50 * time.Millisecond)
		return wire.Response{StopReason: "tool_use", Blocks: []wire.Block{
			{Type: "tool_use", ID: "t1", Name: tools.ListDir, Input: json.RawMessage(`{"path":"."}`)},
		}}, nil
	}
	return wire.Response{StopReason: "end_turn", Blocks: []wire.Block{
		{Type: "text", Text: "completed step"},
	}}, nil
}

// TestMutuallyExclusiveFollowupDeliveryNoDuplicate reproduces the exact double-delivery
// scenario: during an active turn, one follow-up is classified related=true ("reasoning
// blocks should also render backticks") and another is classified related=false ("don't
// render the history on startup" — intentionally testing classifier inaccuracy too!).
//
// Invariants verified:
//  1. The related=true message is steered into Turn 1 at the safe boundary, removed from
//     the queue, and NEVER promoted as a subsequent turn.
//  2. The related=false message is NEVER injected into Turn 1's wire.Request messages
//     (not even as an informational FYI note), stays in the queue during Turn 1, and
//     runs as Turn 2's promoted transaction EXACTLY ONCE.
func TestMutuallyExclusiveFollowupDeliveryNoDuplicate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	const (
		relatedMsg   = "reasoning blocks / md should also properly render backticks"
		unrelatedMsg = "don't render the history on startup"
	)

	prov := &followupE2EProvider{
		verdictJSON: `{"items":[{"index":0,"related":true},{"index":1,"related":false}]}`,
		classified:  make(chan struct{}),
	}
	s := newSess(st, prov, t.TempDir(), "sonnet", permissions.ModeAuto, io.Discard)
	chat := s.StartChat(ctx)
	defer s.EndChat(ctx)

	sched := NewScheduler(ctx, nil, func() time.Time { return time.Now() })
	s.SetSteerDrain(sched.DrainSteers)
	kick := make(chan struct{}, 4)
	go s.RunFollowupClassifier(ctx, sched, kick)

	// Start Turn 1, then submit two mid-turn follow-ups spaced outside the coalesce window.
	sched.Accept("Add native LaTeX rendering to Markdown pipeline", GateInput{})
	time.Sleep(5 * time.Millisecond)
	sched.Accept(relatedMsg, GateInput{})
	time.Sleep(queueCoalesceWindow + 20*time.Millisecond)
	sched.Accept(unrelatedMsg, GateInput{})
	kick <- struct{}{}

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

	// Turn 1 and Turn 2 (unrelatedMsg) must be the ONLY executed transactions; relatedMsg
	// was steered into Turn 1 and removed from the queue, so it never ran as a transaction.
	if len(executedTxTexts) != 2 || executedTxTexts[0] != "Add native LaTeX rendering to Markdown pipeline" || executedTxTexts[1] != unrelatedMsg {
		t.Fatalf("executed transactions = %#v, want [Turn1, unrelatedMsg]", executedTxTexts)
	}

	prov.mu.Lock()
	defer prov.mu.Unlock()
	if len(prov.mainReqs) != 3 {
		t.Fatalf("expected 3 main LLM calls (Turn1 call1, Turn1 post-tool+steer call2, Turn2 call1), got %d", len(prov.mainReqs))
	}

	// Turn 1's second call (index 1, after the safe boundary) MUST contain relatedMsg as a
	// steer, and MUST NOT contain unrelatedMsg anywhere in its conversation messages.
	turn1Call2 := prov.mainReqs[1]
	sawRelatedInTurn1 := false
	for _, m := range turn1Call2.Messages {
		for _, b := range m.Blocks {
			if strings.Contains(b.Text, relatedMsg) {
				sawRelatedInTurn1 = true
			}
			if strings.Contains(b.Text, unrelatedMsg) {
				t.Fatalf("unrelated queued message leaked into active Turn 1's messages:\n%s", b.Text)
			}
		}
	}
	if !sawRelatedInTurn1 {
		t.Fatal("related follow-up was not steered into Turn 1 at the safe boundary")
	}

	// Turn 2's call (index 2) delivers unrelatedMsg as a user message exactly once.
	turn2Count := 0
	for _, m := range prov.mainReqs[2].Messages {
		if m.Role == "user" {
			for _, b := range m.Blocks {
				if b.Text == unrelatedMsg {
					turn2Count++
				}
			}
		}
	}
	if turn2Count != 1 {
		t.Fatalf("unrelated follow-up appeared %d times in Turn 2 history, want 1", turn2Count)
	}
}

// TestRunFollowupClassifierFailureNotesNothing locks the failure semantics: when the
// classify call yields no usable verdict, pending follow-ups remain untouched in the
// queue (not folded as steers) and run once as their own turns later.
func TestRunFollowupClassifierFailureNotesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	prov := toolProvider{`no verdict here`} // undecodable → errNoVerdict → ok=false
	s := newSess(st, prov, t.TempDir(), "sonnet", permissions.ModeAsk, io.Discard)

	sched := NewScheduler(ctx, nil, time.Now)
	kick := make(chan struct{}, 1)
	go s.RunFollowupClassifier(ctx, sched, kick)

	sched.Accept("active work", GateInput{})
	sched.Accept("some follow-up while it runs", GateInput{})
	kick <- struct{}{}

	// Cover the first classify AND the single delayed retry, then assert nothing folded.
	time.Sleep(2*followupDebounce + 500*time.Millisecond)
	if steers := sched.DrainSteers(); len(steers) != 0 {
		t.Fatalf("a failed classify must not fold steers, got %#v", steers)
	}
	if snap := sched.Snapshot(); len(snap) != 1 || snap[0] != "some follow-up while it runs" {
		t.Fatalf("the follow-up must stay queued to run as its own turn, got %#v", snap)
	}
}

// TestRunFollowupClassifierSkipsWhilePlanning: the background follow-up classifier must
// fully stand down while Planning() is true — that intake is owned by ClassifyPlanMessage/
// DeferWhilePlanning (planfollowup.go).
func TestRunFollowupClassifierSkipsWhilePlanning(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	prov := &capturingToolProvider{input: `{"items":[{"index":0,"related":true}]}`}
	s := newSess(st, prov, t.TempDir(), "sonnet", permissions.ModeAsk, io.Discard)
	enterPlanForTest(s, "")

	sched := NewScheduler(ctx, nil, time.Now)
	kick := make(chan struct{}, 1)
	go s.RunFollowupClassifier(ctx, sched, kick)

	sched.Accept("active work", GateInput{})
	sched.Accept("some message while planning", GateInput{})
	kick <- struct{}{}

	time.Sleep(followupDebounce + 200*time.Millisecond)
	if len(prov.last.Messages) != 0 {
		t.Fatal("classifier called provider while planning")
	}
	if steers := sched.DrainSteers(); len(steers) != 0 {
		t.Fatalf("classifier folded steer while planning: %#v", steers)
	}
}
