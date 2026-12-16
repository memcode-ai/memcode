package runtime

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/memcode-ai/memcode/internal/agent/permissions"
	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/wire"
)

type bindingProvider struct {
	recordingProv
	binding wire.ExecutionBinding
	err     error
}

func (p *bindingProvider) ServingSources(string) []string { return []string{p.binding.Source} }

func (p *bindingProvider) DefaultExecutionBinding(model string) (wire.ExecutionBinding, error) {
	return p.NewExecutionBinding(model, p.binding.Source)
}

func (p *bindingProvider) NewExecutionBinding(model, lane string) (wire.ExecutionBinding, error) {
	if p.err != nil {
		return wire.ExecutionBinding{}, p.err
	}
	b := p.binding
	b.ContextID = "new-context"
	return b, nil
}

func TestRestoreExecutionBindingChecksAccountAndPreservesSelection(t *testing.T) {
	b := wire.ExecutionBinding{ContextID: "saved-context", Model: "sol", Provider: "openai", Source: "codex", Account: "account", WireModel: "wire", Destination: "https://example.invalid"}
	p := &bindingProvider{binding: b}
	s := New(nil, llm.NewRunner(p), t.TempDir(), "sol", permissions.ModeAuto, io.Discard)
	if err := s.RestoreExecutionBinding(b); err != nil {
		t.Fatal(err)
	}
	got, ok := s.ExecutionBinding()
	if !ok || got != b {
		t.Fatalf("restored binding = %+v", got)
	}
	p.binding.Account = "another-account"
	if err := s.RestoreExecutionBinding(b); err == nil {
		t.Fatal("account switch must fail")
	}
	got, ok = s.ExecutionBinding()
	if !ok || got != b {
		t.Fatal("failed restore must not replace existing selection")
	}
	p.err = errors.New("source unavailable")
	if err := s.SelectExecutionBinding("sol", "codex"); err == nil {
		t.Fatal("unavailable source must fail")
	}
	got, ok = s.ExecutionBinding()
	if !ok || got != b {
		t.Fatal("failed selection must not replace existing binding")
	}
}

// A saved lane selection that no longer matches refuses turns (no active
// binding to keep) instead of silently continuing on another lane; choosing a
// model again clears it.
func TestFailedRestoreRefusesUntilReselected(t *testing.T) {
	b := wire.ExecutionBinding{ContextID: "saved-context", Model: "sol", Provider: "openai", Source: "codex", WireModel: "wire", Destination: "https://example.invalid"}
	p := &bindingProvider{binding: b, err: errors.New("source detached")}
	runner := llm.NewRunner(p)
	s := New(nil, runner, t.TempDir(), "sol", permissions.ModeAuto, io.Discard)
	s.SetPin("sol", 0)
	if err := s.RestoreExecutionBinding(b); err == nil {
		t.Fatal("restore against a detached source must fail")
	}
	if _, err := runner.Complete(t.Context(), llm.MainLoop, wire.Request{Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("hi")}}}}); err == nil {
		t.Fatal("turn accepted after a failed restore")
	}
	if len(p.models) != 0 {
		t.Fatalf("refused turn reached the provider: %v", p.models)
	}
	// The source is attached again and the user selects the model again.
	p.err = nil
	s.SetPin("sol", 0)
	if _, err := runner.Complete(t.Context(), llm.MainLoop, wire.Request{Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("hi")}}}}); err != nil {
		t.Fatalf("after reselecting: %v", err)
	}
}

// Picking a different model in /model while bound is an explicit selection:
// it must take effect (it used to be silently ignored).
func TestModelPickerReplacesBinding(t *testing.T) {
	b := wire.ExecutionBinding{ContextID: "c", Model: "sol", Provider: "openai", Source: "codex", WireModel: "wire", Destination: "https://example.invalid"}
	p := &bindingProvider{binding: b}
	s := New(nil, llm.NewRunner(p), t.TempDir(), "sol", permissions.ModeAuto, io.Discard)
	if err := s.SelectExecutionBinding("sol", "codex"); err != nil {
		t.Fatal(err)
	}
	s.SetPin("opus", 0)
	if s.Pin() != "opus" {
		t.Fatalf("pin = %q, want opus", s.Pin())
	}
	if got, ok := s.ExecutionBinding(); ok && got.Model != "opus" {
		t.Fatalf("binding still serves %q after selecting opus", got.Model)
	}
}

// Detached children (background agents, dispatches) are handed the session's
// exact binding; an operation binding never leaks into them.
func TestChildBindingEnvIsTheSessionBinding(t *testing.T) {
	b := wire.ExecutionBinding{ContextID: "c", Model: "sol", Provider: "openai", Source: "codex", WireModel: "wire", Destination: "https://example.invalid"}
	p := &bindingProvider{binding: b}
	s := New(nil, llm.NewRunner(p), t.TempDir(), "sol", permissions.ModeAuto, io.Discard)
	if err := s.SelectExecutionBinding("sol", "codex"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OperationBinding("opus", "claude-sub", ScopeAdvisor); err != nil {
		t.Fatal(err)
	}
	env, err := s.ChildBindingEnv()
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(env, " ")
	if got != "MEMCODE_BIND_MODEL=sol MEMCODE_BIND_SOURCE=codex MEMCODE_BIND_ACCOUNT= MEMCODE_BIND_CREDENTIAL= MEMCODE_BIND_WIRE_MODEL=wire MEMCODE_BIND_DESTINATION=https://example.invalid" {
		t.Fatalf("child env = %q", got)
	}
}

func laterFixture(t *testing.T) (*Session, *llm.Runner, wire.ExecutionBinding) {
	t.Helper()
	b := wire.ExecutionBinding{ContextID: "saved-context", Model: "sol", Provider: "openai", Source: "bedrock:dev", Account: "111111111111", WireModel: "wire", Destination: "https://example.invalid"}
	p := &bindingProvider{binding: b}
	runner := llm.NewRunner(p)
	return New(nil, runner, t.TempDir(), "sol", permissions.ModeAuto, io.Discard), runner, b
}

// The saved binding of a source that is still loading is restored when it
// becomes ready; until then turns are refused (never run elsewhere).
func TestRestoreLaterRestoresWhenReady(t *testing.T) {
	s, runner, b := laterFixture(t)
	ready, done := make(chan struct{}), make(chan error, 1)
	s.RestoreExecutionBindingLater(t.Context(), b, func(context.Context) error { <-ready; return nil }, func(err error) { done <- err })
	if _, err := runner.Complete(t.Context(), llm.MainLoop, wire.Request{Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("hi")}}}}); err == nil {
		t.Fatal("a turn ran while the saved source was still loading")
	}
	close(ready)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got, ok := s.ExecutionBinding(); !ok || got != b {
		t.Fatalf("binding not restored: %+v", got)
	}
}

// A model the user chose while the catalog was loading is never overwritten
// by the late restore (which would silently switch the payer back).
func TestRestoreLaterNeverOverridesNewerSelection(t *testing.T) {
	s, _, b := laterFixture(t)
	ready, done := make(chan struct{}), make(chan error, 1)
	s.RestoreExecutionBindingLater(t.Context(), b, func(context.Context) error { <-ready; return nil }, func(err error) { done <- err })
	s.SetPin("other-model", 0) // the user picked something else meanwhile
	close(ready)
	if err := <-done; err == nil {
		t.Fatal("restore reported success over a newer selection")
	}
	if got, ok := s.ExecutionBinding(); ok && got == b {
		t.Fatal("late restore replaced the user's newer selection")
	}
	if s.Pin() != "other-model" {
		t.Fatalf("pin changed to %q", s.Pin())
	}
}

// A source that never becomes ready leaves the session refusing turns.
func TestRestoreLaterFailureRefuses(t *testing.T) {
	s, runner, b := laterFixture(t)
	done := make(chan error, 1)
	s.RestoreExecutionBindingLater(t.Context(), b, func(context.Context) error { return errors.New("sign-in failed") }, func(err error) { done <- err })
	if err := <-done; err == nil {
		t.Fatal("expected failure")
	}
	if _, err := runner.Complete(t.Context(), llm.MainLoop, wire.Request{Messages: []wire.Message{{Role: "user", Blocks: []wire.Block{wire.TextBlock("hi")}}}}); err == nil {
		t.Fatal("turn ran after the saved source failed to load")
	}
}
