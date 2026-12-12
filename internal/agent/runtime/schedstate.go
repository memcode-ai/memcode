package runtime

import (
	"fmt"
	"strings"
	"time"

	"github.com/memcode-ai/memcode/internal/agent/input"
)

// schedState is the synchronous, deterministic CORE of the transaction scheduler: it
// owns the active transaction and the FIFO queue, and implements the whole routing +
// lifecycle policy. It has NO goroutine and NO locks — the actor (scheduler.go)
// serializes every call. The clock is injected (callers pass `now`) so the behavior is
// fully deterministic and unit-testable without timers.
//
// THE INVARIANT: nothing in here touches ChatState.messages, and message delivery is
// strictly mutually exclusive:
//   - Related follow-ups (foldQueued) and explicit send-now (sendNow / sendQueued)
//     atomically transition DeliveryPending → DeliverySteerQueued and remove the
//     transaction from queue; drainSteers transitions it to terminal DeliverySteered.
//   - Unrelated follow-ups stay in queue in DeliveryPending and are NEVER surfaced
//     into the active model's conversation; promote transitions them to terminal
//     DeliveryPromoted after the active transaction completes.
type schedState struct {
	active *Transaction
	queue  []*Transaction
	last   time.Time // time of the last accept — for rapid-paste coalescing
	seq    int       // transaction id counter (deterministic)
}

// queueCoalesceWindow merges queued submissions arriving in a rapid burst (a multi-line
// paste the terminal delivers as several quick Enters) into ONE transaction.
const queueCoalesceWindow = 400 * time.Millisecond

// followupClassifyCap bounds how many queued items the safe-boundary follow-up classifier
// examines per tool iteration — each costs one (cheap, bounded) LLM call. The queue is
// almost always 0–1 deep; this just caps a pathological burst.
const followupClassifyCap = 4

// DecisionKind is what the scheduler did with an accepted line.
type DecisionKind int

const (
	DecisionStarted      DecisionKind = iota // started a transaction now (was idle)
	DecisionQueued                           // queued behind the active transaction
	DecisionCoalesced                        // merged into the previous queued item (rapid paste)
	DecisionSteered                          // folded into the active transaction as a steer
	DecisionAwaitVerdict                     // planning, unclassified — classify, then Accept again with the verdict (nothing mutated)
	DecisionPlanDeferred                     // classified separate — the frontend parks it (nothing mutated)
	DecisionBusyDeclined                     // an async op owns busy while idle — declined (nothing mutated, no ghost tx to cancel)
)

// Decision is the outcome of accept — for the UI to acknowledge.
type Decision struct {
	Kind DecisionKind
	Pos  int          // 1-based queue position (Queued / Coalesced)
	Tx   *Transaction // the started or queued transaction (nil for Steered)
}

// The synchronous input-routing rule lives in decideIntake (intake.go) — one pure
// decision core shared with the headless frontend. accept below maps its RouteActions
// onto this state's mutations. Abort (Esc/Ctrl-C) is a keypress, not a submitted line,
// so it is not routed here.

// pendingClassification returns the active task's text and immutable value snapshots of
// the queued transactions the background follow-up classifier hasn't examined yet,
// marking them examined in the SAME actor step (peek+mark is atomic, so a slow classify
// can't make the next tick re-pull the same item). Bounded by followupClassifyCap. Empty
// when idle or cancelling.
func (s *schedState) pendingClassification() (activeID, active string, items []PendingFollowup) {
	if s.active == nil || s.active.State != TxRunning {
		return "", "", nil
	}
	for _, tx := range s.queue {
		if !tx.classified && tx.Delivery == DeliveryPending {
			tx.classified = true
			items = append(items, PendingFollowup{ID: tx.ID, Text: tx.Text})
			if len(items) >= followupClassifyCap {
				break // bound one batch; the rest wait for the next tick
			}
		}
	}
	return s.active.ID, s.active.Text, items
}

// foldQueued atomically moves the named queued transactions into the active transaction
// as steers (FIFO, preserving queue order) and removes them from s.queue. Used by both
// the classifier (expectActive != "") and explicit send-now (expectActive == "").
// Ids no longer in the queue (already steered by SendNow, promoted by Finish, or dropped
// by Cancel) or not in DeliveryPending are skipped — duplicate delivery is impossible.
func (s *schedState) foldQueued(expectActive string, ids []string) []string {
	if s.active == nil || s.active.State != TxRunning || len(ids) == 0 {
		return nil
	}
	// The classifier judged these items RELATED to the task that was active when it
	// snapshotted. If the active tx has since changed (Finish promoted the next while
	// the classify call was in flight), folding them would steer an UNRELATED turn
	// with a refinement of the finished task — drop the fold (they remain queued or
	// already promoted to run once as their own turns).
	if expectActive != "" && s.active.ID != expectActive {
		return nil
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	prevTail := ""
	if len(s.queue) > 0 {
		prevTail = s.queue[len(s.queue)-1].ID
	}
	var folded []string
	kept := s.queue[:0]
	for _, tx := range s.queue {
		if want[tx.ID] && tx.Delivery == DeliveryPending {
			tx.Delivery = DeliverySteerQueued
			tx.State = TxCompleted // folded into the active turn; it has no independent run
			s.active.steers = append(s.active.steers, SteerEvent{Text: tx.Text, At: tx.CreatedAt, tx: tx})
			folded = append(folded, tx.Text)
			continue
		}
		kept = append(kept, tx)
	}
	s.queue = kept
	newTail := ""
	if len(s.queue) > 0 {
		newTail = s.queue[len(s.queue)-1].ID
	}
	if newTail != prevTail {
		s.last = time.Time{} // tail changed; never coalesce a new paste onto an older survivor
	}
	return folded
}

// sendQueued promotes the selected queued transaction(s) (or the entire queue when ids is
// empty) into steering on the active transaction and removes them from the queue.
func (s *schedState) sendQueued(ids ...string) []string {
	if s.active == nil || s.active.State != TxRunning || len(s.queue) == 0 {
		return nil
	}
	if len(ids) == 0 {
		ids = make([]string, len(s.queue))
		for i, tx := range s.queue {
			ids[i] = tx.ID
		}
	}
	return s.foldQueued("", ids)
}

// sendNow folds every queued transaction into the active one as steers, in queue order:
// the user's "send now", which doesn't wait for the classifier's verdict. Returns their
// texts (nil when idle or nothing is queued).
func (s *schedState) sendNow() []string {
	return s.sendQueued()
}

// stripMarker removes a single leading routing marker (`+`/`>`/`!`) so the stored
// transaction/steer text is the user's actual instruction, not the prefix.
func stripMarker(line string) string {
	l := strings.TrimSpace(line)
	if len(l) > 0 && (l[0] == '+' || l[0] == '>' || l[0] == '!') {
		return strings.TrimSpace(l[1:])
	}
	return l
}

func (s *schedState) newTx(text string, now time.Time, state TxState) *Transaction {
	s.seq++
	return &Transaction{ID: fmt.Sprintf("tx_%d", s.seq), Text: text, State: state, CreatedAt: now}
}

// accept routes one submitted line against the current state and returns what happened.
// The decision itself is decideIntake's (running here, ON the actor goroutine, against
// actor-owned state — no snapshot race); this maps its verdict to mutations. The three
// non-mutating outcomes (await-verdict / plan-deferred / busy-declined) mint NOTHING, so
// the old Accept-then-Cancel undo dance is gone.
func (s *schedState) accept(line string, gate GateInput, now time.Time) Decision {
	trimmed := strings.TrimSpace(line)
	route := input.Steer
	if gate.Internal || strings.HasPrefix(trimmed, ">") {
		route = input.Queue
	}
	action := decideIntake(route, gate, s.active != nil, len(s.queue), s.last, now)
	text := trimmed
	if !gate.Internal {
		text = stripMarker(line)
	}

	switch action {
	case ActAwaitVerdict:
		return Decision{Kind: DecisionAwaitVerdict}
	case ActDeferForPlan:
		return Decision{Kind: DecisionPlanDeferred}
	case ActRejectBusy:
		return Decision{Kind: DecisionBusyDeclined}

	case ActStartTurn:
		s.last = now
		tx := s.newTx(text, now, TxRunning)
		tx.Delivery = DeliveryPromoted
		tx.Research = gate.Research
		tx.Internal = gate.Internal
		tx.StartedAt = now
		s.active = tx
		return Decision{Kind: DecisionStarted, Tx: tx}

	case ActSteer:
		s.last = now
		if s.active != nil && s.active.State == TxRunning {
			stx := s.newTx(text, now, TxCompleted)
			stx.Delivery = DeliverySteerQueued
			s.active.steers = append(s.active.steers, SteerEvent{Text: text, At: now, tx: stx})
		}
		return Decision{Kind: DecisionSteered}

	case ActCoalesce:
		last := s.queue[len(s.queue)-1]
		if !last.classified && last.Delivery == DeliveryPending {
			s.last = now
			last.Text += "\n" + text
			return Decision{Kind: DecisionCoalesced, Pos: len(s.queue), Tx: last}
		}
		// Tail was already snapshotted for classification — never mutate a snapshotted Text;
		// mint a fresh queued transaction so both lines are classified cleanly without races.
		fallthrough

	default: // ActQueue
		s.last = now
		tx := s.newTx(text, now, TxQueued)
		tx.Delivery = DeliveryPending
		tx.Research = gate.Research
		tx.Internal = gate.Internal
		tx.classified = gate.Internal // system text is never follow-up-classified against the active task
		s.queue = append(s.queue, tx)
		return Decision{Kind: DecisionQueued, Pos: len(s.queue), Tx: tx}
	}
}

// cancel marks the active transaction cancelling (the actor invokes the real ctx cancel)
// and DISCARDS the queue and any undrained steers. Interrupt means STOP — not "abort this
// unit, then promote the next queued item and keep going."
func (s *schedState) cancel() bool {
	if s.active == nil {
		return false
	}
	s.active.State = TxCancelling
	for _, e := range s.active.stagedSteers {
		if e.tx != nil {
			e.tx.State = TxCancelled
			e.tx.Delivery = DeliveryDiscarded
		}
	}
	s.active.stagedSteers = nil
	for _, e := range s.active.steers {
		if e.tx != nil {
			e.tx.State = TxCancelled
			e.tx.Delivery = DeliveryDiscarded
		}
	}
	s.active.steers = nil
	for _, tx := range s.queue {
		tx.State = TxCancelled
		tx.Delivery = DeliveryDiscarded
	}
	s.queue = nil
	s.last = time.Time{} // a cancel is a coalesce boundary — the next paste starts fresh
	return true
}

// finish marks the active transaction terminal and promotes the next queued one to
// active (FIFO). Returns the newly-active transaction, or nil if the queue is empty.
func (s *schedState) finish(result TransactionResult, now time.Time) *Transaction {
	if s.active != nil {
		st := result.State
		if !st.terminal() {
			st = TxCompleted
		}
		if s.active.State == TxCancelling { // a cancel in flight wins
			st = TxCancelled
		}
		s.active.State = st
		result.State = st
		s.active.Result = result
		s.active.EndedAt = now
		if st == TxCancelled {
			for _, e := range s.active.stagedSteers {
				if e.tx != nil {
					e.tx.State = TxCancelled
					e.tx.Delivery = DeliveryDiscarded
				}
			}
			s.active.stagedSteers = nil
			for _, e := range s.active.steers {
				if e.tx != nil {
					e.tx.State = TxCancelled
					e.tx.Delivery = DeliveryDiscarded
				}
			}
			s.active.steers = nil
		} else if len(s.active.stagedSteers) > 0 || len(s.active.steers) > 0 {
			// Any steer buffered or staged right as the turn ended (never dispatched in a
			// provider request, so still DeliverySteerStaged or DeliverySteerQueued) is
			// returned to DeliveryPending at the FRONT of the queue in FIFO order.
			combined := make([]SteerEvent, 0, len(s.active.stagedSteers)+len(s.active.steers))
			combined = append(combined, s.active.stagedSteers...)
			combined = append(combined, s.active.steers...)
			requeued := make([]*Transaction, 0, len(combined))
			for _, e := range combined {
				if e.tx != nil && (e.tx.Delivery == DeliverySteerQueued || e.tx.Delivery == DeliverySteerStaged) {
					e.tx.Delivery = DeliveryPending
					e.tx.State = TxQueued
					e.tx.classified = true
					requeued = append(requeued, e.tx)
				} else if e.tx == nil {
					leftover := s.newTx(e.Text, now, TxQueued)
					leftover.Delivery = DeliveryPending
					leftover.classified = true
					requeued = append(requeued, leftover)
				}
			}
			s.active.stagedSteers = nil
			s.active.steers = nil
			if len(requeued) > 0 {
				s.queue = append(requeued, s.queue...)
			}
		}
	}
	s.last = time.Time{} // turn boundary — never coalesce a new paste into a pre-finish item
	s.active = s.promote(now)
	return s.active
}

// promote pops the next pending queued transaction into the active slot, transitioning
// its delivery state from DeliveryPending to terminal DeliveryPromoted.
func (s *schedState) promote(now time.Time) *Transaction {
	for len(s.queue) > 0 {
		next := s.queue[0]
		s.queue = s.queue[1:]
		if next.Delivery != DeliveryPending {
			continue
		}
		next.Delivery = DeliveryPromoted
		next.State = TxRunning
		next.StartedAt = now
		return next
	}
	return nil
}

// stageSteers moves buffered steers into stagedSteers (DeliverySteerStaged) for
// request assembly without marking them dispatched until a provider request runs.
func (s *schedState) stageSteers() []string {
	if s.active == nil || s.active.State != TxRunning || len(s.active.steers) == 0 {
		return nil
	}
	out := make([]string, len(s.active.steers))
	for i, e := range s.active.steers {
		out[i] = e.Text
		if e.tx != nil {
			e.tx.Delivery = DeliverySteerStaged
		}
		s.active.stagedSteers = append(s.active.stagedSteers, e)
	}
	s.active.steers = nil
	return out
}

// markSteersDispatched transitions staged steers to terminal DeliverySteered
// once a provider request carrying them has actually been dispatched.
func (s *schedState) markSteersDispatched() {
	if s.active == nil || len(s.active.stagedSteers) == 0 {
		return
	}
	for _, e := range s.active.stagedSteers {
		if e.tx != nil {
			e.tx.Delivery = DeliverySteered
		}
	}
	s.active.stagedSteers = nil
}

// unstageSteers moves staged steers back to buffered DeliverySteerQueued if
// request assembly aborted before reaching provider dispatch.
func (s *schedState) unstageSteers() {
	if s.active == nil || len(s.active.stagedSteers) == 0 {
		return
	}
	for _, e := range s.active.stagedSteers {
		if e.tx != nil && e.tx.Delivery == DeliverySteerStaged {
			e.tx.Delivery = DeliverySteerQueued
		}
	}
	s.active.steers = append(s.active.stagedSteers, s.active.steers...)
	s.active.stagedSteers = nil
}

// pendingSteers returns steers buffered or staged on the active transaction
// that have not yet been dispatched to a provider call.
func (s *schedState) pendingSteers() []string {
	if s.active == nil || s.active.State != TxRunning {
		return nil
	}
	n := len(s.active.stagedSteers) + len(s.active.steers)
	if n == 0 {
		return nil
	}
	out := make([]string, 0, n)
	for _, e := range s.active.stagedSteers {
		out = append(out, e.Text)
	}
	for _, e := range s.active.steers {
		out = append(out, e.Text)
	}
	return out
}

// drainSteers pops and returns the active transaction's pending steer texts (FIFO),
// marking each as terminal DeliverySteered (single-step convenience for unit tests).
func (s *schedState) drainSteers() []string {
	out := s.stageSteers()
	if len(out) > 0 {
		s.markSteersDispatched()
	}
	return out
}

// snapshot returns the queued transactions' texts in order (for `/queue`).
func (s *schedState) snapshot() []string {
	out := make([]string, len(s.queue))
	for i, tx := range s.queue {
		out[i] = tx.Text
	}
	return out
}

// activeID returns the active transaction's id, or "" when idle.
func (s *schedState) activeID() string {
	if s.active == nil {
		return ""
	}
	return s.active.ID
}
