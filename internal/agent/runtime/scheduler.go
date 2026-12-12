package runtime

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/memcode-ai/memcode/internal/sleep"
)

// Scheduler is the actor wrapper around schedState: ONE owner goroutine (run) holds the
// state and serializes every access through a command channel. Neither the TUI intake
// nor the executor mutates scheduler state directly — they only send commands and read
// replies — so there is no shared mutable state to race (the design constraint).
//
// Drivers:
//   - intake (TUI Update goroutine): Accept / Cancel / Snapshot — fast,
//     synchronous round-trips; they never block on execution.
//   - executor (TUI engine goroutine): on a "run" kick, TakeActive() → RunTransaction →
//     Finish; DrainSteers mid-run at the runLoop safe boundary. TakeActive is
//     NON-BLOCKING so the executor can keep selecting on its other inputs (sentinels).
//
// The actor owns the per-transaction context: TakeActive mints context.WithCancel and
// stores the cancel, so Cancel() is just a command and the executor never owns
// cancellation state.
type Scheduler struct {
	cmds  chan schedCmd
	obs   SchedulerObserver
	now   func() time.Time
	done  chan struct{} // closed when the actor goroutine exits, so send() can't hang post-teardown
	sleep atomic.Pointer[sleep.Controller]
}

// SchedulerObserver is notified (best-effort) when the active/queued set changes, so a
// front-end can render a quiet "(N queued)" indicator. The queue is runtime-managed;
// there is no user-facing queue-editing command in Phase 1.
type SchedulerObserver interface {
	SchedulerChanged(activeID string, queued []string)
}

type cmdKind int

const (
	cmdAccept cmdKind = iota
	cmdCancel
	cmdTake
	cmdFinish
	cmdDrain
	cmdStageSteers
	cmdMarkSteersDispatched
	cmdUnstageSteers
	cmdPendingSteers
	cmdSnapshot
	cmdPending
	cmdFold
	cmdSendNow
)

type schedCmd struct {
	kind   cmdKind
	line   string
	gate   GateInput
	ids    []string
	result TransactionResult
	reply  chan schedReply
}

type schedReply struct {
	decision Decision
	tx       *Transaction
	ctx      context.Context
	ok       bool
	steers   []string
	snap     []string
	activeID string
	active   string
	pending  []PendingFollowup
	folded   []string
}

// NewScheduler starts the actor goroutine; it runs until parent is cancelled. clock is
// injectable for tests — pass time.Now in production.
func NewScheduler(parent context.Context, obs SchedulerObserver, clock func() time.Time) *Scheduler {
	if clock == nil {
		clock = time.Now
	}
	s := &Scheduler{cmds: make(chan schedCmd), obs: obs, now: clock, done: make(chan struct{})}
	go s.run(parent)
	return s
}

// SetSleepController attaches a session-level sleep controller so active and
// promoted queued transactions hold one continuous sleep lease across turns.
func (s *Scheduler) SetSleepController(ctrl *sleep.Controller) {
	if s == nil {
		return
	}
	s.sleep.Store(ctrl)
}

func (s *Scheduler) run(parent context.Context) {
	defer close(s.done) // unblock any send() waiting on a torn-down scheduler
	var st schedState
	var activeCancel context.CancelFunc
	var schedSleepCtx context.Context
	var schedSleepEnd func()
	dispatched := false // is the current active tx already handed to the executor?

	syncSleep := func() {
		if st.active != nil {
			if schedSleepEnd == nil {
				if ctrl := s.sleep.Load(); ctrl != nil {
					schedSleepCtx, schedSleepEnd = ctrl.BeginRootWork(parent, "scheduler")
				}
			}
		} else if schedSleepEnd != nil {
			schedSleepEnd()
			schedSleepEnd = nil
			schedSleepCtx = nil
		}
	}
	defer func() {
		if schedSleepEnd != nil {
			schedSleepEnd()
		}
	}()

	notify := func() {
		if s.obs != nil {
			s.obs.SchedulerChanged(st.activeID(), st.snapshot())
		}
	}

	for {
		select {
		case <-parent.Done():
			return
		case c := <-s.cmds:
			switch c.kind {
			case cmdAccept:
				dec := st.accept(c.line, c.gate, s.now())
				syncSleep()
				c.reply <- schedReply{decision: dec}
				notify()
			case cmdCancel:
				ok := st.cancel()
				if ok {
					if dispatched && activeCancel != nil {
						activeCancel() // a running turn — cancel its ctx; runLoop unwinds and calls Finish
					} else if !dispatched {
						// The active tx was cancelled in the window AFTER promotion but BEFORE the
						// executor took it: no turn is running it, so no Finish is coming. Finalize
						// it here (queue already discarded by cancel) so the slot can't wedge and a
						// later TakeActive can't run a cancelled tx.
						st.finish(TransactionResult{State: TxCancelled}, s.now())
						dispatched = false
					}
				}
				syncSleep()
				c.reply <- schedReply{ok: ok}
				notify()
			case cmdTake:
				// Non-blocking: hand the active, not-yet-dispatched tx to the executor with
				// a fresh cancellable ctx. Replies ok=false when there's nothing to run, OR
				// when the active tx isn't runnable (cancelled/terminal in the take window) —
				// without the State guard an Esc'd-but-not-yet-dispatched tx ran to completion.
				if st.active == nil || dispatched || st.active.State != TxRunning {
					c.reply <- schedReply{ok: false}
					break
				}
				syncSleep()
				baseCtx := parent
				if schedSleepCtx != nil {
					baseCtx = schedSleepCtx
				}
				ctx, cancel := context.WithCancel(baseCtx)
				activeCancel = cancel
				dispatched = true
				c.reply <- schedReply{tx: st.active, ctx: ctx, ok: true}
			case cmdFinish:
				if activeCancel != nil {
					activeCancel() // release the per-turn ctx (go vet lostcancel) — the turn is done
				}
				next := st.finish(c.result, s.now()) // mark terminal + promote the next (FIFO)
				activeCancel = nil
				dispatched = false
				syncSleep()
				c.reply <- schedReply{tx: next, ok: next != nil} // ok = a tx was promoted → kick the executor
				notify()
			case cmdDrain:
				steers := st.drainSteers()
				c.reply <- schedReply{steers: steers}
				if len(steers) > 0 {
					notify()
				}
			case cmdStageSteers:
				steers := st.stageSteers()
				c.reply <- schedReply{steers: steers}
				if len(steers) > 0 {
					notify()
				}
			case cmdMarkSteersDispatched:
				st.markSteersDispatched()
				c.reply <- schedReply{ok: true}
				notify()
			case cmdUnstageSteers:
				st.unstageSteers()
				c.reply <- schedReply{ok: true}
				notify()
			case cmdPendingSteers:
				c.reply <- schedReply{steers: st.pendingSteers()}
			case cmdPending:
				activeID, active, pending := st.pendingClassification()
				c.reply <- schedReply{activeID: activeID, active: active, pending: pending}
			case cmdFold:
				folded := st.foldQueued(c.line, c.ids) // c.line carries the expected active id
				c.reply <- schedReply{folded: folded}
				notify()
			case cmdSendNow:
				folded := st.sendQueued(c.ids...)
				c.reply <- schedReply{folded: folded}
				notify()
			case cmdSnapshot:
				c.reply <- schedReply{snap: st.snapshot()}
			}
		}
	}
}

func (s *Scheduler) send(c schedCmd) schedReply {
	c.reply = make(chan schedReply, 1)
	// Never block forever once the actor goroutine has exited (parent ctx cancelled): a late
	// Accept/Cancel/Snapshot in the teardown window returns a zero reply (a no-op) instead of
	// hanging — the same deadlock family as the historic p.Send-in-Update freeze.
	select {
	case s.cmds <- c:
	case <-s.done:
		return schedReply{}
	}
	select {
	case r := <-c.reply:
		return r
	case <-s.done:
		return schedReply{}
	}
}

// Accept routes one submitted line against the current state (intake; never blocks on
// execution). gate carries the non-scheduler context (plan phase/epoch, relevance
// verdict, busy owner) — GateInput{} is plain-chat behavior. Returns what the scheduler
// did, for the UI to acknowledge; the AwaitVerdict/PlanDeferred/BusyDeclined kinds
// mutated nothing and expect the frontend to act (classify / park / decline).
func (s *Scheduler) Accept(line string, gate GateInput) Decision {
	return s.send(schedCmd{kind: cmdAccept, line: line, gate: gate}).decision
}

// Cancel aborts the active transaction (Esc/Ctrl-C): marks it cancelling, cancels its
// context, and DISCARDS the queue — interrupt means STOP, not advance to the next queued
// item. Reports whether there was an active transaction.
func (s *Scheduler) Cancel() bool { return s.send(schedCmd{kind: cmdCancel}).ok }

// TakeActive hands the active, not-yet-running transaction to the executor with its
// cancellable context. NON-BLOCKING: returns (nil, nil, false) when nothing is ready, so
// the executor stays free to handle its other inputs. The executor calls this on a "run"
// kick (after Accept reported Started, or after Finish promoted the next).
func (s *Scheduler) TakeActive() (*Transaction, context.Context, bool) {
	r := s.send(schedCmd{kind: cmdTake})
	return r.tx, r.ctx, r.ok
}

// Finish marks the active transaction terminal and promotes the next queued one (FIFO).
// Returns true when a transaction was promoted — the executor should kick itself to run it.
func (s *Scheduler) Finish(result TransactionResult) (promoted bool) {
	return s.send(schedCmd{kind: cmdFinish, result: result}).ok
}

// DrainSteers returns and clears the active transaction's pending steers — called at the
// runLoop safe boundary to fold `+input` into the active turn.
func (s *Scheduler) DrainSteers() []string { return s.send(schedCmd{kind: cmdDrain}).steers }

// StageSteers moves buffered steers into DeliverySteerStaged for request assembly
// without marking them dispatched until MarkSteersDispatched is called.
func (s *Scheduler) StageSteers() []string { return s.send(schedCmd{kind: cmdStageSteers}).steers }

// MarkSteersDispatched marks staged steers as DeliverySteered once a provider
// request carrying them has been dispatched.
func (s *Scheduler) MarkSteersDispatched() { _ = s.send(schedCmd{kind: cmdMarkSteersDispatched}) }

// UnstageSteers returns staged steers to buffered DeliverySteerQueued if request
// assembly failed before provider dispatch.
func (s *Scheduler) UnstageSteers() { _ = s.send(schedCmd{kind: cmdUnstageSteers}) }

// PendingSteers returns steers buffered or staged on the active transaction that
// have not yet been dispatched in a provider request.
func (s *Scheduler) PendingSteers() []string { return s.send(schedCmd{kind: cmdPendingSteers}).steers }

// PendingClassification returns the active task's text and immutable value snapshots of
// the queued transactions the background follow-up classifier hasn't examined yet
// (atomically marking them examined). The classifier runs off the actor goroutine, then
// calls FoldQueued with the ids it judged related to the active task.
func (s *Scheduler) PendingClassification() (activeID, active string, items []PendingFollowup) {
	r := s.send(schedCmd{kind: cmdPending})
	return r.activeID, r.active, r.pending
}

// FoldQueued atomically promotes the named queued transactions into the active transaction
// as steers (the classifier's "related" verdict), removing them from the queue, and returns
// their folded texts. expectActive is the active-tx id the classifier judged against — the
// fold is dropped if the active tx changed since (so a refinement of a finished task can't
// steer an unrelated running turn).
func (s *Scheduler) FoldQueued(expectActive string, ids []string) []string {
	return s.send(schedCmd{kind: cmdFold, line: expectActive, ids: ids}).folded
}

// SendQueued promotes the selected queued transaction(s) by ID (or every queued message
// when no IDs are supplied) into steering on the running turn and removes them from the
// queue. Returns the folded texts.
func (s *Scheduler) SendQueued(ids ...string) []string {
	return s.send(schedCmd{kind: cmdSendNow, ids: ids}).folded
}

// SendNow folds everything queued into the running turn (it lands at the next safe
// boundary) instead of waiting for the turn to finish. Returns the folded texts.
func (s *Scheduler) SendNow() []string { return s.SendQueued() }

// Snapshot returns the queued transactions' texts (for a quiet UI indicator).
func (s *Scheduler) Snapshot() []string { return s.send(schedCmd{kind: cmdSnapshot}).snap }
