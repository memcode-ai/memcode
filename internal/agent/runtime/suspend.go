package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/memcode-ai/memcode/internal/atomicfile"
	"github.com/memcode-ai/memcode/internal/events"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/statedir"
	"github.com/memcode-ai/memcode/internal/wire"
)

// suspend.go — usage-limit suspension. When the bound credential reports a
// usage window (or rate limit) with a reset time, execution does not fail and
// does not spin: the failed call appended nothing to the history and ran no
// tools, so the runtime prints one line, parks on a cancellable timer until
// the provider-reported reset, and re-issues the SAME call from the SAME
// state. Zero model calls while waiting, no polling, no other credential or
// model. Esc/Ctrl-C cancel the timer through the turn context.

// usageClock is the suspension clock (tests substitute a simulated one).
type usageClock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

var suspendClock usageClock = realClock{}

type funcClock struct {
	now   func() time.Time
	after func(time.Duration) <-chan time.Time
}

func (c funcClock) Now() time.Time                         { return c.now() }
func (c funcClock) After(d time.Duration) <-chan time.Time { return c.after(d) }

// SetUsageClock replaces the suspension clock and returns a restore func —
// for front-end tests that drive a suspension without real waits.
func SetUsageClock(now func() time.Time, after func(time.Duration) <-chan time.Time) (restore func()) {
	prev := suspendClock
	suspendClock = funcClock{now: now, after: after}
	return func() { suspendClock = prev }
}

// wakeCheck bounds one timer wait. The reset is an instant on the WALL clock,
// but Go timers run on the monotonic clock, which stops while the machine
// sleeps: a single long timer set before a laptop lid closes fires hours late.
// Waking at most this often and re-reading the wall clock makes the resume
// land at the real reset after sleep/wake. It reads the clock only — no
// provider call, no model call.
const wakeCheck = 30 * time.Second

// waitUntil blocks until the wall clock reaches until (plus grace), or ctx
// ends. Returns ctx.Err() on cancellation, including a cancel that lands at
// the same moment the timer fires.
func waitUntil(ctx context.Context, until time.Time) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		remaining := until.Sub(suspendClock.Now())
		if remaining <= 0 {
			return ctx.Err()
		}
		if remaining > wakeCheck {
			remaining = wakeCheck
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-suspendClock.After(remaining):
		}
	}
}

// resetGrace is added after a provider-reported reset: windows roll over on
// the provider's clock, and a request a hair early just re-hits the limit.
const resetGrace = 3 * time.Second

// maxStaleSuspensions bounds consecutive suspensions whose reset time does
// not move forward: a provider that keeps refusing past its own reset has no
// reliable reset time, and the runtime stops instead of retrying forever.
const maxStaleSuspensions = 3

// Suspension describes a parked execution for the UI.
type Suspension struct {
	Until  time.Time
	Notice string
}

type suspensionState struct{ cur atomic.Pointer[Suspension] }

// Suspended reports the active usage-limit suspension, if any — the status
// row shows it instead of "Thinking…" (no inference is running).
func (s *Session) Suspended() (Suspension, bool) {
	if p := s.suspension.cur.Load(); p != nil {
		return *p, true
	}
	return Suspension{}, false
}

// suspendable unwraps a usage-limit error that execution may wait out.
func suspendable(err error) (*provider.ErrQuotaExhausted, bool) {
	var exh *provider.ErrQuotaExhausted
	if errors.As(err, &exh) && exh.Suspendable() {
		return exh, true
	}
	return nil, false
}

// awaitUsageReset parks until exh.ResetAt (plus grace), cancellable by ctx.
// msgs is the history to persist while parked (main loop only) so closing
// memcode mid-wait loses nothing.
func (s *Session) awaitUsageReset(ctx context.Context, exh *provider.ErrQuotaExhausted, purpose llm.Purpose, msgs []wire.Message) error {
	now := suspendClock.Now()
	until := exh.ResetAt.Add(resetGrace)
	if until.Before(now.Add(resetGrace)) {
		until = now.Add(resetGrace) // a reset already in the past: one short grace, then retry
	}
	notice := exh.Notice(time.Local)
	if exh.FromGate {
		notice += " · shared with another agent on this credential"
	}
	main := purpose == llm.MainLoop && s.purpose == llm.MainLoop
	if main || s.suspension.cur.Load() == nil {
		s.printf("\n■ %s\n", notice)
	}
	s.suspension.cur.Store(&Suspension{Until: exh.ResetAt, Notice: notice})
	defer s.suspension.cur.Store(nil)
	s.emit(ctx, events.KindNote, map[string]any{
		"note": "usage_limit_suspended", "reset_at": exh.ResetAt.UTC().Format(time.RFC3339),
		"class": exh.Class.String(), "window": exh.Window, "source": exh.Source.Name, "from_gate": exh.FromGate,
	})
	if main {
		s.persistSuspended(msgs, exh.ResetAt, notice)
	}
	if err := waitUntil(ctx, until); err != nil {
		// The user cancelled the turn (Esc/Ctrl-C) while the session lives:
		// drop the auto-resume marker (the history stays resumable). A
		// shutdown (session/root context gone, SIGTERM) or a killed process
		// keeps it, so the next launch resumes the outstanding work.
		if main && s.sessionAlive() {
			s.clearActiveWakeupSuspension()
			s.clearSuspendedMarker()
		}
		return err
	}
	if main {
		marker := suspendedMarker{SessionID: s.sessionID, ResetAt: exh.ResetAt.UTC(), Notice: notice, SavedAt: time.Now().UTC()}
		s.setActiveWakeupSuspension(&marker)
	}
	s.printf("%s\n", metaStyle.Render("  ↻ usage limit reset — resuming where execution stopped"))
	s.emit(ctx, events.KindNote, map[string]any{"note": "usage_limit_resumed"})
	return nil
}

// sessionAlive reports whether the session (not just the turn) is running.
func (s *Session) sessionAlive() bool { return s.bgCtx == nil || s.bgCtx.Err() == nil }

func (s *Session) setActiveWakeupSuspension(m *suspendedMarker) {
	s.mu.Lock()
	if m == nil {
		s.activeWakeupSuspension = nil
	} else {
		cp := *m
		s.activeWakeupSuspension = &cp
	}
	s.mu.Unlock()
}

func (s *Session) clearActiveWakeupSuspension() {
	s.mu.Lock()
	had := s.activeWakeupSuspension != nil
	s.activeWakeupSuspension = nil
	s.mu.Unlock()
	if had {
		s.clearSuspendedMarker()
	}
}

// ── persistence across restarts ────────────────────────────────────────────

const suspendedFile = "suspended.json"

type suspendedMarker struct {
	SessionID string    `json:"session_id"`
	ResetAt   time.Time `json:"reset_at"`
	Notice    string    `json:"notice"`
	SavedAt   time.Time `json:"saved_at"`
}

func suspendedPath(root, id string) string {
	return filepath.Join(statedir.For(root), "sessions", id, suspendedFile)
}

// persistSuspended snapshots the history (it ends on a complete
// tool_use/tool_result pair — the failed call appended nothing) and marks the
// session as suspended, so a restart can resume the outstanding work.
func (s *Session) persistSuspended(msgs []wire.Message, reset time.Time, notice string) {
	if s.sessionID == "" || len(msgs) == 0 {
		return
	}
	marker := suspendedMarker{SessionID: s.sessionID, ResetAt: reset.UTC(), Notice: notice, SavedAt: time.Now().UTC()}
	s.persistTranscript(&ChatState{messages: msgs, snapshotSuspension: &marker})
	b, err := json.Marshal(marker)
	if err != nil {
		return
	}
	p := suspendedPath(s.root, s.sessionID)
	if os.MkdirAll(filepath.Dir(p), 0o755) == nil {
		_ = atomicfile.WriteFile(p, b, 0o644)
	}
}

func (s *Session) clearSuspendedMarker() { s.clearSuspendedMarkerFor(s.sessionID) }

func (s *Session) clearSuspendedMarkerFor(id string) {
	if id != "" {
		_ = os.Remove(suspendedPath(s.root, id))
	}
}

// hasOutstandingWork reports whether a saved history still awaits the model:
// it ends on a user message (a request or tool results with no reply yet).
// A history that ends on an assistant reply has nothing to resume, so no
// automatic inference call is made for it.
func hasOutstandingWork(msgs []wire.Message) bool {
	return len(msgs) > 0 && msgs[len(msgs)-1].Role == "user"
}

func loadSuspendedMarker(root, id string) (suspendedMarker, bool) {
	b, err := os.ReadFile(suspendedPath(root, id))
	if err != nil {
		return suspendedMarker{}, false
	}
	var m suspendedMarker
	if json.Unmarshal(b, &m) != nil || m.ResetAt.IsZero() {
		return suspendedMarker{}, false
	}
	return m, true
}

// ResumeAfterLimitInstruction is the internal turn that continues work a
// previous process left suspended on a usage limit.
const ResumeAfterLimitInstruction = "The provider usage limit that paused this session has reset. Continue the outstanding work from exactly where it stopped: the history above already contains every completed tool call and result — do not repeat them. If nothing remains to do, say so briefly and stop."

// PendingLimitResume reports a usage-limit suspension a previous process left
// on the resumed session (set by StartChat). The front-end starts the
// ResumeAfterLimitInstruction turn; runTurn waits out the remaining time.
func (s *Session) PendingLimitResume() (Suspension, bool) {
	if s.pendingResume == nil {
		return Suspension{}, false
	}
	return Suspension{Until: s.pendingResume.ResetAt, Notice: s.pendingResume.Notice}, true
}

// awaitPendingResume waits out a suspension inherited from a previous
// process before the resume turn runs. Cancellable like any suspension.
func (s *Session) awaitPendingResume(ctx context.Context) error {
	m := s.pendingResume
	s.pendingResume = nil
	if m == nil {
		return nil
	}
	if !m.ResetAt.After(suspendClock.Now()) {
		if ctx.Err() != nil {
			if s.sessionAlive() {
				s.clearActiveWakeupSuspension()
				s.clearSuspendedMarker()
			}
			return ctx.Err()
		}
		s.setActiveWakeupSuspension(m)
		return nil
	}
	s.printf("\n■ %s\n", m.Notice)
	s.suspension.cur.Store(&Suspension{Until: m.ResetAt, Notice: m.Notice})
	defer s.suspension.cur.Store(nil)
	if err := waitUntil(ctx, m.ResetAt.Add(resetGrace)); err != nil {
		if s.sessionAlive() {
			s.clearActiveWakeupSuspension()
			s.clearSuspendedMarker() // the user chose to stop: don't auto-resume next launch
		}
		return err
	}
	s.setActiveWakeupSuspension(m)
	s.printf("%s\n", metaStyle.Render("  ↻ usage limit reset — resuming outstanding work"))
	return nil
}
