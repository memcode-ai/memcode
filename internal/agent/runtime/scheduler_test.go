package runtime

import (
	"context"
	"testing"
	"time"
)

// The actor is a thin serializer over schedState (exhaustively tested elsewhere); these
// verify the channel plumbing: Accept → TakeActive hands off with a context, a second
// take finds nothing, queue + Finish promotes FIFO, and Cancel preserves the queue.
func TestSchedulerActorFlow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewScheduler(ctx, nil, func() time.Time { return t0 })

	if d := s.Accept("first", GateInput{}); d.Kind != DecisionStarted {
		t.Fatalf("first (idle) should start, got %d", d.Kind)
	}
	tx, tctx, ok := s.TakeActive()
	if !ok || tx == nil || tx.Text != "first" || tctx == nil {
		t.Fatalf("TakeActive should hand 'first' with a ctx, got ok=%v tx=%+v ctx=%v", ok, tx, tctx)
	}
	if _, _, ok := s.TakeActive(); ok {
		t.Fatal("a dispatched active tx must not be handed out twice")
	}
	if d := s.Accept("steer note", GateInput{}); d.Kind != DecisionSteered {
		t.Fatalf("unprefixed busy input should steer, got %d", d.Kind)
	}
	_ = s.DrainSteers()
	if d := s.Accept(">second", GateInput{}); d.Kind != DecisionQueued {
		t.Fatalf("explicit >second (busy) should queue, got %d", d.Kind)
	}
	if promoted := s.Finish(TransactionResult{State: TxCompleted}); !promoted {
		t.Fatal("finish should promote the queued 'second'")
	}
	tx2, _, ok := s.TakeActive()
	if !ok || tx2.Text != "second" {
		t.Fatalf("should take 'second' after promotion, got ok=%v tx=%+v", ok, tx2)
	}
	if promoted := s.Finish(TransactionResult{State: TxCompleted}); promoted {
		t.Fatal("empty queue → finish promotes nothing")
	}
	if _, _, ok := s.TakeActive(); ok {
		t.Fatal("idle scheduler should have nothing to take")
	}
}

func TestSchedulerCancelDiscardsQueue(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewScheduler(ctx, nil, func() time.Time { return t0 })

	s.Accept("active", GateInput{})
	tx, tctx, _ := s.TakeActive()
	if tx == nil {
		t.Fatal("expected an active tx")
	}
	s.Accept(">queued one", GateInput{})
	if !s.Cancel() {
		t.Fatal("cancel should report it acted")
	}
	if tctx.Err() == nil {
		t.Fatal("cancel must cancel the active transaction's context")
	}
	// Interrupt = STOP: the queue is dropped, so the cancelled turn can't promote a
	// follow-up and keep going.
	if snap := s.Snapshot(); len(snap) != 0 {
		t.Fatalf("cancel must discard the queue, got %#v", snap)
	}
	if promoted := s.Finish(TransactionResult{State: TxCancelled}); promoted {
		t.Fatal("finish after cancel must not promote a queued follow-up")
	}
}

// TestSchedulerConcurrentDeliveryExclusivity hammers the Scheduler actor from concurrent
// producer, classifier, manual send-now, and executor goroutines under -race, verifying
// that every submitted message is delivered AT MOST ONCE and EXACTLY ONCE (either via
// DrainSteers into an active turn OR via TakeActive as its own promoted transaction).
func TestSchedulerConcurrentDeliveryExclusivity(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var clockNs int64
	clock := func() time.Time {
		clockNs += int64(time.Second) // keep submissions outside coalesce window so each has distinct text
		return t0.Add(time.Duration(clockNs))
	}
	s := NewScheduler(ctx, nil, clock)

	const total = 60
	delivered := make(chan string, total*2)
	doneExec := make(chan struct{})

	// Executor loop: takes active transactions, drains steers mid-turn, finishes, and repeats.
	go func() {
		defer close(doneExec)
		seen := 0
		for seen < total {
			tx, _, ok := s.TakeActive()
			if !ok {
				time.Sleep(time.Millisecond)
				continue
			}
			delivered <- tx.Text
			seen++
			time.Sleep(2 * time.Millisecond)
			for _, st := range s.DrainSteers() {
				delivered <- st
				seen++
			}
			s.Finish(TransactionResult{State: TxCompleted})
		}
	}()

	// Async classifier + occasional manual SendQueued racing against execution.
	stopClassify := make(chan struct{})
	go func() {
		i := 0
		for {
			select {
			case <-stopClassify:
				return
			default:
				activeID, _, pending := s.PendingClassification()
				if len(pending) > 0 {
					var foldIDs []string
					for j, p := range pending {
						if (i+j)%2 == 0 {
							foldIDs = append(foldIDs, p.ID)
						}
					}
					if i%3 == 0 {
						s.SendQueued(pending[0].ID)
					}
					if len(foldIDs) > 0 {
						s.FoldQueued(activeID, foldIDs)
					}
					i++
				}
				time.Sleep(time.Millisecond)
			}
		}
	}()

	var want []string
	for i := 0; i < total; i++ {
		msg := "msg_" + time.Duration(i+1).String()
		want = append(want, msg)
		s.Accept(msg, GateInput{})
		if i%4 == 0 {
			time.Sleep(time.Millisecond)
		}
	}

	<-doneExec
	close(stopClassify)

	counts := map[string]int{}
	for len(delivered) > 0 {
		counts[<-delivered]++
	}
	for _, msg := range want {
		if c := counts[msg]; c != 1 {
			t.Fatalf("message %q delivered %d times, want exactly 1", msg, c)
		}
	}
}
