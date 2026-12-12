package runtime

import "time"

// A Transaction is memcode's first-class unit of work: one user intent, run start to
// finish by the executor (exactly one active at a time). It has identity, an explicit
// lifecycle state, in-flight steer events, and a result — so queueing, steering,
// cancellation, and (later) undo all hang off a single coherent object instead of being
// ad-hoc behaviors layered around a "turn". See COMPACTION.md's sibling design notes and
// the scheduler (schedstate.go / scheduler.go).

// TxState is the explicit lifecycle of a Transaction. Transitions are owned by the
// scheduler state core (schedState) and serialized by the actor; nothing mutates a
// transaction's state from two goroutines.
type TxState string

const (
	TxQueued     TxState = "queued"     // accepted while another was active; inert (no ChatState yet)
	TxRunning    TxState = "running"    // the active transaction; the only writer of ChatState
	TxCancelling TxState = "cancelling" // Esc/Ctrl-C requested; unwinding
	TxCompleted  TxState = "completed"  // finished normally (terminal)
	TxFailed     TxState = "failed"     // errored (terminal)
	TxCancelled  TxState = "cancelled"  // aborted before completion (terminal)
)

// terminal reports whether a state is post-execution (no further work).
func (s TxState) terminal() bool {
	switch s {
	case TxCompleted, TxFailed, TxCancelled:
		return true
	}
	return false
}

// DeliveryState tracks the authoritative, mutually exclusive delivery lifecycle
// of a message submitted to the scheduler. Every non-cancelled user submission
// terminates in either DeliverySteered (injected into the active transaction's
// conversation) OR DeliveryPromoted (run as its own transaction), never both.
type DeliveryState string

const (
	DeliveryPending     DeliveryState = "pending"      // queued behind active; inert (never shown to active model)
	DeliverySteerQueued DeliveryState = "steer_queued" // atomically removed from queue; buffered in active.steers
	DeliverySteerStaged DeliveryState = "steer_staged" // staged for request assembly; not yet dispatched to provider
	DeliverySteered     DeliveryState = "steered"      // dispatched in an active turn's provider request (terminal)
	DeliveryPromoted    DeliveryState = "promoted"     // promoted to active transaction to run once (terminal)
	DeliveryDiscarded   DeliveryState = "discarded"    // cancelled/aborted before delivery (terminal)
)

// PendingFollowup is an immutable value snapshot of a queued transaction handed
// to the asynchronous follow-up classifier (never a live *Transaction pointer).
type PendingFollowup struct {
	ID   string
	Text string
}

// SteerEvent is a mid-turn steer (`+input`, classifier-folded refinement, or
// explicit SendNow/SendQueued) buffered on the active transaction and folded
// into the SAME transaction at the next safe boundary in runLoop.
type SteerEvent struct {
	Text string
	At   time.Time
	tx   *Transaction
}

// TransactionResult is a transaction's outcome. v1 records only the terminal state and
// any error; the commented fields are the deliberate seam for Phase-3 undo (revert a
// completed transaction's edits via git/patch) — shaped now so it attaches cleanly later.
type TransactionResult struct {
	State TxState
	Err   string
	// FilesChanged []string // Phase 3 (undo)
	// Patch        string   // Phase 3 (undo)
}

// Transaction is the unit the scheduler manages. steers is unexported because it is
// mutated only through schedState (actor-serialized); everything else is read-only once
// the transaction is created, except the lifecycle fields the scheduler advances.
type Transaction struct {
	ID           string // "tx_<n>" — unique within a session, deterministic for tests
	Text         string // the user intent (paste-expanded, routing marker stripped)
	Research     bool   // request-scoped /research turn
	Internal     bool   // system/monitor/background-injected turn — never user authority or $ shell
	State        TxState
	Delivery     DeliveryState
	CreatedAt    time.Time
	StartedAt    time.Time
	EndedAt      time.Time
	steers       []SteerEvent
	stagedSteers []SteerEvent
	Result       TransactionResult

	// classified is set once the background follow-up classifier has snapshotted this
	// QUEUED transaction (related → atomically moved to active.steers; unrelated → left
	// inert in queue). Also prevents rapid-paste coalescing from mutating Text after a
	// snapshot was already taken. Mutated only via schedState.
	classified bool
}
