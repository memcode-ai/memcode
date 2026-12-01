package runtime

import (
	"context"
	"fmt"

	"github.com/memcode-ai/memcode/internal/config"
	"github.com/memcode-ai/memcode/internal/sleep"
)

func newDefaultSleepController() *sleep.Controller {
	mode, _, _ := config.PreventSleep(nil)
	return sleep.NewController(sleep.Options{Mode: mode})
}

func (s *Session) beginMonitorSleepLease(id int) func() {
	if s == nil || s.sleep == nil {
		return func() {}
	}
	_, end := s.sleep.BeginRootWork(context.Background(), fmt.Sprintf("monitor:%d", id))
	return end
}

// SleepController returns the session's shared sleep-prevention controller.
func (s *Session) SleepController() *sleep.Controller {
	if s == nil {
		return nil
	}
	return s.sleep
}

// SetSleepController replaces the session's sleep-prevention controller (used to
// share a parent session's controller across subagents and to inject fakes in tests).
func (s *Session) SetSleepController(ctrl *sleep.Controller) {
	if s == nil {
		return
	}
	if s.sleep != nil && s.sleep != ctrl {
		s.sleep.Close()
	}
	s.sleep = ctrl
	if s.bgJobs != nil {
		s.bgJobs.SetMonitorHook(s.beginMonitorSleepLease)
	}
}

// ConfigureSleep updates the session's shared sleep controller in-place (preserving
// Scheduler and TUI observer bindings). Used by tests to inject a FakeInhibitor.
func (s *Session) ConfigureSleep(opts sleep.Options) {
	if s == nil || s.sleep == nil {
		return
	}
	s.sleep.Configure(opts)
}

// SetPreventSleepMode updates the session's sleep-prevention mode ("ac"|"always"|"off").
func (s *Session) SetPreventSleepMode(mode sleep.Mode) {
	if s == nil || s.sleep == nil {
		return
	}
	s.sleep.SetMode(mode)
}

// PreventSleepMode reports the session's configured sleep-prevention mode.
func (s *Session) PreventSleepMode() sleep.Mode {
	if s == nil || s.sleep == nil {
		return sleep.ModeOff
	}
	return s.sleep.Mode()
}

// SleepInhibited reports whether idle system sleep prevention is actively held right now.
func (s *Session) SleepInhibited() bool {
	return s != nil && s.sleep != nil && s.sleep.Active()
}

// SetSleepChangeHook registers an observer invoked whenever SleepInhibited() transitions.
func (s *Session) SetSleepChangeHook(fn func(active bool)) {
	if s == nil || s.sleep == nil {
		return
	}
	s.sleep.SetOnChange(fn)
}

// BeginSleepWork starts a child work lease on the session's shared sleep controller.
func (s *Session) BeginSleepWork(ctx context.Context, kind string) (context.Context, func()) {
	if s == nil || s.sleep == nil {
		return ctx, func() {}
	}
	return s.sleep.BeginWork(ctx, kind)
}

// BeginSleepRootWork starts an independent root lease on the session's shared sleep controller.
func (s *Session) BeginSleepRootWork(ctx context.Context, kind string) (context.Context, func()) {
	if s == nil || s.sleep == nil {
		return ctx, func() {}
	}
	return s.sleep.BeginRootWork(ctx, kind)
}

// CloseSleepInhibitor permanently releases any active OS sleep assertion owned by this session.
func (s *Session) CloseSleepInhibitor() {
	if s == nil || s.sleep == nil {
		return
	}
	s.sleep.Close()
}

func (s *Session) beginUserWait(ctx context.Context) func() {
	if s == nil || s.sleep == nil {
		return func() {}
	}
	if !s.sleep.HasLease(ctx) {
		if p := s.activeTurnSleepCtx.Load(); p != nil {
			ctx = *p
		}
	}
	return s.sleep.BeginUserWait(ctx)
}

func (s *Session) callApprove(ctx context.Context, req ApprovalRequest) ApprovalDecision {
	endWait := s.beginUserWait(ctx)
	defer endWait()
	return s.approve(ctx, req)
}

func (s *Session) callAsk(ctx context.Context, req AskRequest) AskResponse {
	endWait := s.beginUserWait(ctx)
	defer endWait()
	return s.ask(ctx, req)
}
